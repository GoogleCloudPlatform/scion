// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

//go:build !no_sqlite

package delegate

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

func (e *recallEnv) seedOutbound(conv string, agent *store.Agent, body, dispatchState string, at time.Time, msgProject string, del *store.PersonalDelegate) string {
	e.t.Helper()
	if del == nil {
		del = e.del
	}
	proj := agent.ProjectID
	if msgProject != "" {
		proj = msgProject
	}
	id := uuid.NewString()
	var dispatchedAt *time.Time
	if dispatchState == store.MessageDispatchDispatched || dispatchState == store.MessageDispatchDelivered {
		d := at
		dispatchedAt = &d
	}
	require.NoError(e.t, e.st.CreateMessage(context.Background(), &store.Message{
		ID:             id,
		ProjectID:      proj,
		ConversationID: conv,
		Sender:         PrincipalKind + ":" + del.ID,
		SenderID:       del.ID,
		Recipient:      "agent:" + agent.Slug,
		RecipientID:    agent.ID,
		Msg:            body,
		Type:           messages.TypeInstruction,
		AgentID:        agent.ID,
		DispatchState:  dispatchState,
		DispatchedAt:   dispatchedAt,
		CreatedAt:      at,
	}))
	return id
}

func TestReadRecall_SentAllDeliveryStatesAndNewestFirst(t *testing.T) {
	e := newRecallEnv(t)
	conv := uuid.NewString()
	now := time.Now().UTC().Truncate(time.Microsecond)

	e.seedOutbound(conv, e.designer, "Draft the intro by three.", store.MessageDispatchDelivered, now.Add(-4*time.Hour), "", nil)
	e.seedOutbound(conv, e.designer, "Retry the export.", store.MessageDispatchFailed, now.Add(-3*time.Hour), "", nil)
	e.seedOutbound(conv, e.designer, "Check staging logs.", store.MessageDispatchPending, now.Add(-2*time.Hour), "", nil)
	e.seedOutbound(conv, e.designer, "Ping ops if blocked.", store.MessageDispatchPartial, now.Add(-1*time.Hour), "", nil)
	e.seedOutbound(conv, e.designer, "No receipt recorded.", store.MessageDispatchNotApplicable, now.Add(-30*time.Minute), "", nil)

	got, err := e.read(recall.FactRequest{Kind: recall.KindSent, TargetHint: "designer", Limit: 5})
	require.NoError(t, err)
	require.Equal(t, recall.StatusOK, got.Status)
	require.Len(t, got.Facts, 5)

	// Newest first with exact delivery states.
	assert.Equal(t, recall.FactSent, got.Facts[0].Kind)
	assert.Equal(t, "you", got.Facts[0].Speaker)
	assert.Equal(t, "designer", got.Facts[0].Recipient)
	assert.Equal(t, "alpha", got.Facts[0].Project)
	assert.Equal(t, recall.DeliveryUnknownNoReceipt, got.Facts[0].Delivery)
	assert.Equal(t, "No receipt recorded.", got.Facts[0].QuotedText)

	assert.Equal(t, recall.DeliveryUnknownNoReceipt, got.Facts[1].Delivery)
	assert.Equal(t, "Ping ops if blocked.", got.Facts[1].QuotedText)

	assert.Equal(t, recall.DeliveryPending, got.Facts[2].Delivery)
	assert.Equal(t, "Check staging logs.", got.Facts[2].QuotedText)

	assert.Equal(t, recall.DeliveryFailed, got.Facts[3].Delivery)
	assert.Equal(t, "Retry the export.", got.Facts[3].QuotedText)

	assert.Equal(t, recall.DeliverySent, got.Facts[4].Delivery)
	assert.Equal(t, "Draft the intro by three.", got.Facts[4].QuotedText)
	assert.Equal(t, []string{"by three"}, got.Facts[4].Mentions)

	// Empty dispatch_state also maps to unknown_no_receipt (never "sent").
	assert.Equal(t, recall.DeliveryUnknownNoReceipt, recallDeliveryState(store.Message{Type: messages.TypeInstruction, DispatchState: ""}))
	assert.Equal(t, recall.DeliveryUnknownNoReceipt, recallDeliveryState(store.Message{Type: messages.TypeInstruction, DispatchState: store.MessageDispatchNotApplicable}))
}

func TestReadRecall_SentAuthorizationIsolationAndExpiry(t *testing.T) {
	e := newRecallEnv(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)
	conv := uuid.NewString()

	// Another user's delegate sends to the same agent — Alice must NEVER see Bob's outbound body.
	bobID := uuid.NewString()
	require.NoError(t, e.st.CreateUser(ctx, &store.User{
		ID: bobID, Email: "bob@example.com", DisplayName: "Bob", Role: "member", Status: store.UserStatusActive,
	}))
	bobDel, err := e.st.GetOrCreatePersonalDelegate(ctx, bobID)
	require.NoError(t, err)
	e.seedOutbound(conv, e.designer, "BOB-PRIVATE-OUTBOUND-SECRET", store.MessageDispatchDispatched, now.Add(-10*time.Minute), "", bobDel)

	// Cross-project message addressed to designer but tagged with another project.
	otherProj, _ := e.agentIn("beta", "other")
	e.seedOutbound(conv, e.designer, "WRONG-PROJECT-SECRET", store.MessageDispatchDispatched, now.Add(-15*time.Minute), otherProj.ID, e.del)

	// Outbound message without ConversationID fails closed in both recallSentFor
	// and recentSentCandidates (SEC-3).
	e.seedOutbound("", e.designer, "NO-CONV-ID-SECRET", store.MessageDispatchDispatched, now.Add(-12*time.Minute), "", e.del)

	// Expired message (8 days old, M22).
	e.seedOutbound(conv, e.designer, "OLD-EXPIRED-OUTBOUND", store.MessageDispatchDispatched, now.Add(-8*24*time.Hour), "", e.del)

	// None of the four should be visible; result is empty with window_limited.
	got, err := e.read(recall.FactRequest{Kind: recall.KindSent, TargetHint: "designer", Limit: 5})
	require.NoError(t, err)
	assert.Equal(t, recall.StatusEmpty, got.Status)
	assert.Empty(t, got.Facts)
	assert.Contains(t, got.Notes, recall.WindowLimitedNote)

	// Unscoped sent query must not surface candidates from no-conv/wrong-project rows.
	unscoped, err := e.read(recall.FactRequest{Kind: recall.KindSent, Limit: 5})
	require.NoError(t, err)
	assert.Equal(t, recall.StatusEmpty, unscoped.Status)
	assert.Empty(t, unscoped.Candidates)

	// Add a valid in-window outbound message for Alice.
	e.seedOutbound(conv, e.designer, "Alice legitimate ask.", store.MessageDispatchDispatched, now.Add(-5*time.Minute), "", e.del)
	got, err = e.read(recall.FactRequest{Kind: recall.KindSent, TargetHint: "designer", Limit: 5})
	require.NoError(t, err)
	require.Equal(t, recall.StatusOK, got.Status)
	require.Len(t, got.Facts, 1)
	assert.Equal(t, "Alice legitimate ask.", got.Facts[0].QuotedText)

	// Revoked agent -> indistinguishable from empty/unknown.
	e.denied[e.designer.ID] = true
	revoked, err := e.read(recall.FactRequest{Kind: recall.KindSent, TargetHint: "designer", Limit: 5})
	require.NoError(t, err)
	unknown, err := e.read(recall.FactRequest{Kind: recall.KindSent, TargetHint: "no-such-agent", Limit: 5})
	require.NoError(t, err)
	assert.Equal(t, recall.StatusEmpty, revoked.Status)
	assert.Empty(t, revoked.Facts)
	assert.Equal(t, unknown.Status, revoked.Status)
	assert.Equal(t, unknown.Notes, revoked.Notes)
	delete(e.denied, e.designer.ID)

	// Deleted agent -> empty, no leakage.
	require.NoError(t, e.st.DeleteAgent(ctx, e.designer.ID))
	deleted, err := e.read(recall.FactRequest{Kind: recall.KindSent, TargetHint: "designer", Limit: 5})
	require.NoError(t, err)
	assert.Equal(t, recall.StatusEmpty, deleted.Status)
	assert.Empty(t, deleted.Facts)
}

func TestReadRecall_LifecycleFreshStaleCompletedAndAuthz(t *testing.T) {
	e := newRecallEnv(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)

	// 1. Fresh running + working.
	require.NoError(t, e.st.UpdateAgentStatus(ctx, e.designer.ID, store.AgentStatusUpdate{
		Phase:    string(state.PhaseRunning),
		Activity: string(state.ActivityWorking),
	}))
	got, err := e.read(recall.FactRequest{Kind: recall.KindAgentStatus, TargetHint: "designer", Limit: 1})
	require.NoError(t, err)
	require.Equal(t, recall.StatusOK, got.Status)
	require.Len(t, got.Facts, 1)
	f := got.Facts[0]
	assert.Equal(t, recall.FactLifecycle, f.Kind)
	assert.Equal(t, "designer", f.Speaker)
	assert.Equal(t, "alpha", f.Project)
	require.NotNil(t, f.Lifecycle)
	assert.Equal(t, string(state.PhaseRunning), f.Lifecycle.Phase)
	assert.Equal(t, string(state.ActivityWorking), f.Lifecycle.Activity)
	assert.False(t, f.Lifecycle.Stale)
	assert.False(t, f.Lifecycle.ObservedAt.IsZero())

	// 2. Activity = completed -> wording rule ("marked completed in the Hub", never "finished the report").
	require.NoError(t, e.st.UpdateAgentStatus(ctx, e.designer.ID, store.AgentStatusUpdate{
		Phase:    string(state.PhaseRunning),
		Activity: string(state.ActivityCompleted),
	}))
	got, err = e.read(recall.FactRequest{Kind: recall.KindAgentStatus, TargetHint: "designer", Limit: 1})
	require.NoError(t, err)
	require.Len(t, got.Facts, 1)
	require.NotNil(t, got.Facts[0].Lifecycle)
	assert.Equal(t, string(state.ActivityCompleted), got.Facts[0].Lifecycle.Activity)
	assert.Contains(t, got.Facts[0].Lifecycle.Note, "marked completed in the Hub")
	assert.NotContains(t, strings.ToLower(got.Facts[0].Lifecycle.Note), "finished the report")

	// 3. Activity = offline or stalled -> Stale = true even with recent LastSeen.
	for _, act := range []state.Activity{state.ActivityOffline, state.ActivityStalled} {
		require.NoError(t, e.st.UpdateAgentStatus(ctx, e.designer.ID, store.AgentStatusUpdate{
			Phase:    string(state.PhaseRunning),
			Activity: string(act),
		}))
		got, err = e.read(recall.FactRequest{Kind: recall.KindAgentStatus, TargetHint: "designer", Limit: 1})
		require.NoError(t, err)
		require.Len(t, got.Facts, 1)
		assert.True(t, got.Facts[0].Lifecycle.Stale, "activity=%s must mark stale", act)
	}

	// 4. Stale by age (LastSeen > 5 min ago).
	_, staleAgent := e.agentIn("gamma", "stale-worker")
	staleAgent.Phase = string(state.PhaseRunning)
	staleAgent.Activity = string(state.ActivityWorking)
	staleAgent.LastSeen = now.Add(-10 * time.Minute)
	require.NoError(t, e.st.UpdateAgent(ctx, staleAgent))
	got, err = e.read(recall.FactRequest{Kind: recall.KindAgentStatus, TargetHint: "stale-worker", Limit: 1})
	require.NoError(t, err)
	require.Len(t, got.Facts, 1)
	assert.True(t, got.Facts[0].Lifecycle.Stale)

	// 5. EffectiveRestingPhase honored when Phase=error with LaunchResumePhase.
	deltaProj := &store.Project{ID: uuid.NewString(), Name: "delta", Slug: "delta"}
	require.NoError(t, e.st.CreateProject(ctx, deltaProj))
	restingAgent := &store.Agent{
		ID:          uuid.NewString(),
		Slug:        "resting-worker",
		Name:        "resting-worker",
		ProjectID:   deltaProj.ID,
		MessageMode: store.MessageModeDirect,
		Phase:       string(state.PhaseError),
		LastSeen:    now,
	}
	require.NoError(t, e.st.CreateAgent(ctx, restingAgent))
	origStore := e.deps.st
	e.deps.st = &resumePhaseOverlayStore{Store: origStore, agentID: restingAgent.ID, resumePhase: "suspended"}
	got, err = e.read(recall.FactRequest{Kind: recall.KindAgentStatus, TargetHint: "resting-worker", Limit: 1})
	e.deps.st = origStore
	require.NoError(t, err)
	require.Len(t, got.Facts, 1)
	assert.Equal(t, "suspended", got.Facts[0].Lifecycle.Phase)

	// 6. Unauthorized and deleted agents leak zero existence (indistinguishable from unknown).
	e.denied[e.designer.ID] = true
	revoked, err := e.read(recall.FactRequest{Kind: recall.KindAgentStatus, TargetHint: "designer", Limit: 1})
	require.NoError(t, err)
	unknown, err := e.read(recall.FactRequest{Kind: recall.KindAgentStatus, TargetHint: "ghost-agent", Limit: 1})
	require.NoError(t, err)
	assert.Equal(t, recall.StatusEmpty, revoked.Status)
	assert.Empty(t, revoked.Facts)
	assert.Equal(t, unknown.Status, revoked.Status)
	assert.Equal(t, unknown.Notes, revoked.Notes)
	delete(e.denied, e.designer.ID)

	_, delAgent := e.agentIn("epsilon", "gone-worker")
	require.NoError(t, e.st.DeleteAgent(ctx, delAgent.ID))
	deleted, err := e.read(recall.FactRequest{Kind: recall.KindAgentStatus, TargetHint: "gone-worker", Limit: 1})
	require.NoError(t, err)
	assert.Equal(t, recall.StatusEmpty, deleted.Status)
	assert.Empty(t, deleted.Facts)

	// 7. Caller with no personal delegate row can still query authorized agent_status.
	noDelUserID := uuid.NewString()
	require.NoError(t, e.st.CreateUser(ctx, &store.User{
		ID: noDelUserID, Email: "nodel@example.com", DisplayName: "NoDel", Role: "member", Status: store.UserStatusActive,
	}))
	noDelGot, err := e.h.ReadRecall(ctx, newTestUser(noDelUserID, "member"), recall.Query{
		Requests: []recall.FactRequest{{Kind: recall.KindAgentStatus, TargetHint: "designer", Limit: 1}},
	})
	require.NoError(t, err)
	require.Equal(t, recall.StatusOK, noDelGot.Status)
	require.Len(t, noDelGot.Facts, 1)
	assert.Equal(t, recall.FactLifecycle, noDelGot.Facts[0].Kind)

	// 8. Invalid Phase/Activity values are enum-normalized (SEC-4).
	e.deps.st = &invalidLifecycleOverlayStore{Store: origStore, agentID: e.designer.ID, phase: "bogus_phase", activity: "bogus_activity"}
	invGot, err := e.read(recall.FactRequest{Kind: recall.KindAgentStatus, TargetHint: "designer", Limit: 1})
	e.deps.st = origStore
	require.NoError(t, err)
	require.Equal(t, recall.StatusOK, invGot.Status)
	require.Len(t, invGot.Facts, 1)
	assert.Equal(t, "unknown", invGot.Facts[0].Lifecycle.Phase)
	assert.Equal(t, "", invGot.Facts[0].Lifecycle.Activity)
}

// TestReadRecall_PerItemReauthzAndDeletedAfterListScan verifies that
// recallSentFor and recallLifecycleFor re-authorize and check DeletedAt per
// item even when the initial ListAuthorizedAgents scan saw the agent as
// allowed and live.
func TestReadRecall_PerItemReauthzAndDeletedAfterListScan(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Microsecond)
	conv := uuid.NewString()

	t.Run("LifecycleDeniedOnPerItemRecheck", func(t *testing.T) {
		e := newRecallEnv(t)
		require.NoError(t, e.st.UpdateAgentStatus(context.Background(), e.designer.ID, store.AgentStatusUpdate{
			Phase: string(state.PhaseRunning), Activity: string(state.ActivityWorking),
		}))
		calls := 0
		e.deps.authzFn = func(_ context.Context, _ principal.Identity, target *store.Agent) (bool, string) {
			if target.ID == e.designer.ID {
				calls++
				return calls == 1, "allow list scan, deny per-item recheck"
			}
			return true, "ok"
		}
		got, err := e.read(recall.FactRequest{Kind: recall.KindAgentStatus, TargetHint: "designer", Limit: 1})
		require.NoError(t, err)
		unknown, err := e.read(recall.FactRequest{Kind: recall.KindAgentStatus, TargetHint: "ghost-agent", Limit: 1})
		require.NoError(t, err)
		assert.GreaterOrEqual(t, calls, 2)
		assert.Equal(t, recall.StatusEmpty, got.Status)
		assert.Empty(t, got.Facts)
		assert.Equal(t, unknown.Status, got.Status)
		assert.Equal(t, unknown.Notes, got.Notes)
	})

	t.Run("SentDeniedOnPerItemRecheck", func(t *testing.T) {
		e := newRecallEnv(t)
		e.seedOutbound(conv, e.designer, "Check logs.", store.MessageDispatchDispatched, now.Add(-5*time.Minute), "", nil)
		calls := 0
		e.deps.authzFn = func(_ context.Context, _ principal.Identity, target *store.Agent) (bool, string) {
			if target.ID == e.designer.ID {
				calls++
				return calls == 1, "allow list scan, deny per-item recheck"
			}
			return true, "ok"
		}
		got, err := e.read(recall.FactRequest{Kind: recall.KindSent, TargetHint: "designer", Limit: 3})
		require.NoError(t, err)
		unknown, err := e.read(recall.FactRequest{Kind: recall.KindSent, TargetHint: "ghost-agent", Limit: 3})
		require.NoError(t, err)
		assert.GreaterOrEqual(t, calls, 2)
		assert.Equal(t, recall.StatusEmpty, got.Status)
		assert.Empty(t, got.Facts)
		assert.Equal(t, unknown.Status, got.Status)
		assert.Equal(t, unknown.Notes, got.Notes)
	})

	t.Run("DeletedBetweenListScanAndPerItemGetAgent", func(t *testing.T) {
		e := newRecallEnv(t)
		e.seedOutbound(conv, e.designer, "Check logs.", store.MessageDispatchDispatched, now.Add(-5*time.Minute), "", nil)
		require.NoError(t, e.st.UpdateAgentStatus(context.Background(), e.designer.ID, store.AgentStatusUpdate{
			Phase: string(state.PhaseRunning), Activity: string(state.ActivityWorking),
		}))
		// ListAgents returns the live agent, while GetAgent returns it soft-deleted.
		e.deps.st = &deletedOnGetAgentStore{Store: e.st, agentID: e.designer.ID, deletedAt: now}

		gotLifecycle, err := e.read(recall.FactRequest{Kind: recall.KindAgentStatus, TargetHint: "designer", Limit: 1})
		require.NoError(t, err)
		assert.Equal(t, recall.StatusEmpty, gotLifecycle.Status)
		assert.Empty(t, gotLifecycle.Facts)

		gotSent, err := e.read(recall.FactRequest{Kind: recall.KindSent, TargetHint: "designer", Limit: 3})
		require.NoError(t, err)
		assert.Equal(t, recall.StatusEmpty, gotSent.Status)
		assert.Empty(t, gotSent.Facts)
	})

	t.Run("CrossProjectOutboundRowReachesProjectCheck", func(t *testing.T) {
		e := newRecallEnv(t)
		otherProj, _ := e.agentIn("beta", "other")
		// Return a synthetic outbound message with a foreign ProjectID directly
		// from ListMessages so the test proves recallSentFor's ProjectID check
		// independently of store-level filtering.
		e.deps.st = &crossProjectListMessagesStore{
			Store: e.st,
			msg: store.Message{
				ID:             uuid.NewString(),
				ProjectID:      otherProj.ID,
				ConversationID: conv,
				Sender:         PrincipalKind + ":" + e.del.ID,
				SenderID:       e.del.ID,
				Recipient:      "agent:" + e.designer.Slug,
				RecipientID:    e.designer.ID,
				Msg:            "CROSS-PROJECT-LEAK",
				Type:           messages.TypeInstruction,
				AgentID:        e.designer.ID,
				DispatchState:  store.MessageDispatchDispatched,
				CreatedAt:      now.Add(-5 * time.Minute),
			},
		}
		got, err := e.read(recall.FactRequest{Kind: recall.KindSent, TargetHint: "designer", Limit: 3})
		require.NoError(t, err)
		assert.Equal(t, recall.StatusEmpty, got.Status)
		assert.Empty(t, got.Facts)
	})
}

func TestReadRecall_CombinedKindsAndZeroWrites(t *testing.T) {
	e := newRecallEnv(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)
	conv := uuid.NewString()

	e.seedOutbound(conv, e.designer, "Please finish the draft.", store.MessageDispatchDispatched, now.Add(-20*time.Minute), "", e.del)
	e.reply(replySeed{conv: conv, agent: e.designer, body: "I expect it by three.", at: now.Add(-10 * time.Minute)})
	require.NoError(t, e.st.UpdateAgentStatus(ctx, e.designer.ID, store.AgentStatusUpdate{
		Phase:    string(state.PhaseRunning),
		Activity: string(state.ActivityWorking),
	}))

	// Wrap store with a recording write guard that fails the test if any write
	// method is called during ReadRecall.
	e.deps.st = &readOnlyRecallStore{Store: e.st, t: t}

	got, err := e.read(
		recall.FactRequest{Kind: recall.KindReplies, TargetHint: "designer", Limit: 3},
		recall.FactRequest{Kind: recall.KindSent, TargetHint: "designer", Limit: 3},
		recall.FactRequest{Kind: recall.KindAgentStatus, TargetHint: "designer", Limit: 1},
	)
	require.NoError(t, err)
	require.Equal(t, recall.StatusOK, got.Status)
	require.Len(t, got.Facts, 3)

	kinds := map[recall.FactKind]int{}
	for _, f := range got.Facts {
		kinds[f.Kind]++
	}
	assert.Equal(t, 1, kinds[recall.FactReply])
	assert.Equal(t, 1, kinds[recall.FactSent])
	assert.Equal(t, 1, kinds[recall.FactLifecycle])
}

type resumePhaseOverlayStore struct {
	store.Store
	agentID     string
	resumePhase string
}

func (s *resumePhaseOverlayStore) GetAgent(ctx context.Context, id string) (*store.Agent, error) {
	ag, err := s.Store.GetAgent(ctx, id)
	if err == nil && ag != nil && ag.ID == s.agentID {
		cp := *ag
		cp.LaunchResumePhase = s.resumePhase
		return &cp, nil
	}
	return ag, err
}

type invalidLifecycleOverlayStore struct {
	store.Store
	agentID  string
	phase    string
	activity string
}

func (s *invalidLifecycleOverlayStore) GetAgent(ctx context.Context, id string) (*store.Agent, error) {
	ag, err := s.Store.GetAgent(ctx, id)
	if err == nil && ag != nil && ag.ID == s.agentID {
		cp := *ag
		cp.Phase = s.phase
		cp.Activity = s.activity
		return &cp, nil
	}
	return ag, err
}

type deletedOnGetAgentStore struct {
	store.Store
	agentID   string
	deletedAt time.Time
}

func (s *deletedOnGetAgentStore) GetAgent(ctx context.Context, id string) (*store.Agent, error) {
	ag, err := s.Store.GetAgent(ctx, id)
	if err == nil && ag != nil && ag.ID == s.agentID {
		cp := *ag
		cp.DeletedAt = s.deletedAt
		return &cp, nil
	}
	return ag, err
}

type crossProjectListMessagesStore struct {
	store.Store
	msg store.Message
}

func (s *crossProjectListMessagesStore) ListMessages(_ context.Context, _ store.MessageFilter, _ store.ListOptions) (*store.ListResult[store.Message], error) {
	return &store.ListResult[store.Message]{Items: []store.Message{s.msg}}, nil
}

type readOnlyRecallStore struct {
	store.Store
	t *testing.T
}

func (s *readOnlyRecallStore) CreateMessage(context.Context, *store.Message) error {
	s.t.Fatal("ReadRecall must not call CreateMessage")
	return nil
}

func (s *readOnlyRecallStore) UpdateAgent(context.Context, *store.Agent) error {
	s.t.Fatal("ReadRecall must not call UpdateAgent")
	return nil
}

func (s *readOnlyRecallStore) UpdateAgentStatus(context.Context, string, store.AgentStatusUpdate) error {
	s.t.Fatal("ReadRecall must not call UpdateAgentStatus")
	return nil
}

func (s *readOnlyRecallStore) AckDelegateReply(context.Context, string, time.Time, string) error {
	s.t.Fatal("ReadRecall must not call AckDelegateReply")
	return nil
}

func (s *readOnlyRecallStore) MarkDelegateReplyPresented(context.Context, string, time.Time) error {
	s.t.Fatal("ReadRecall must not call MarkDelegateReplyPresented")
	return nil
}

func (s *readOnlyRecallStore) EnqueueDelegateReply(context.Context, *store.DelegatePendingReply, int) error {
	s.t.Fatal("ReadRecall must not call EnqueueDelegateReply")
	return nil
}
