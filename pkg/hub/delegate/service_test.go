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
	"encoding/json"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/sourceref"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

func newTestUser(id, role string) principal.Identity {
	return principal.NewAuthenticatedUser(id, id+"@example.com", id, role, "web")
}

type testDelegateDeps struct {
	st                 store.Store
	experimentOn       bool
	allowSend          bool
	authzFn            func(ctx context.Context, caller principal.Identity, target *store.Agent) (bool, string)
	projectScopeFn     func(ctx context.Context, caller principal.Identity) (ProjectListScope, error)
	dispatchFn         func(ctx context.Context, storeMsg *store.Message, target *store.Agent, msg *messages.StructuredMessage) error
	dispatchCount      atomic.Int32
	auditCount         atomic.Int32
	caller             principal.Identity
	stateChangedEvents []ReplyStateChangedEvent
}

func (d *testDelegateDeps) Store() store.Store                                  { return d.st }
func (d *testDelegateDeps) ExperimentEnabled(_ string) bool                     { return d.experimentOn }
func (d *testDelegateDeps) CallerIdentity(_ context.Context) principal.Identity { return d.caller }
func (d *testDelegateDeps) RequireSessionCredential(_ http.ResponseWriter, _ context.Context) bool {
	return true
}
func (d *testDelegateDeps) AllowHumanSend(_ http.ResponseWriter, _ string) bool { return d.allowSend }
func (d *testDelegateDeps) AllowHumanSendCheck(_ string) bool                   { return d.allowSend }
func (d *testDelegateDeps) AuthorizeCallerToAgent(ctx context.Context, caller principal.Identity, target *store.Agent) (bool, string) {
	if d.authzFn != nil {
		return d.authzFn(ctx, caller, target)
	}
	return true, ""
}
func (d *testDelegateDeps) AuthorizeOwnerStandingForAgent(_ context.Context, _ *store.User, _ *store.Agent) (bool, string) {
	return true, ""
}
func (d *testDelegateDeps) ResolveProjectListScope(ctx context.Context, caller principal.Identity) (ProjectListScope, error) {
	if d.projectScopeFn != nil {
		return d.projectScopeFn(ctx, caller)
	}
	return ProjectListScope{All: true}, nil
}
func (d *testDelegateDeps) DispatchToAgent(ctx context.Context, storeMsg *store.Message, target *store.Agent, msg *messages.StructuredMessage) error {
	d.dispatchCount.Add(1)
	if d.dispatchFn != nil {
		return d.dispatchFn(ctx, storeMsg, target, msg)
	}
	return nil
}
func (d *testDelegateDeps) RecordAudit(_ context.Context, _, _, _, _, _ string, _ map[string]any) {
	d.auditCount.Add(1)
}
func (d *testDelegateDeps) PublishReplyWake(_ string, _ ReplyWakeEvent) {}
func (d *testDelegateDeps) PublishReplyStateChanged(_ string, evt ReplyStateChangedEvent) {
	d.stateChangedEvents = append(d.stateChangedEvents, evt)
}
func (d *testDelegateDeps) ResolveAuthorizedSourceRef(_ context.Context, _ principal.Identity, _ *store.Message) (*sourceref.View, bool) {
	return nil, false
}

func newTestDelegateStore(t *testing.T) store.Store {
	t.Helper()
	client := enttest.NewClient(t)
	return entadapter.NewCompositeStore(client)
}

func seedUserProjectAgent(t *testing.T, st store.Store, userID, projSlug, agentSlug string) (*store.User, *store.Project, *store.Agent) {
	t.Helper()
	ctx := context.Background()
	u := &store.User{
		ID:          userID,
		Email:       userID + "@example.com",
		DisplayName: "User " + userID[:8],
		Status:      store.UserStatusActive,
		Role:        "member",
	}
	require.NoError(t, st.CreateUser(ctx, u))

	p := &store.Project{
		ID:   uuid.NewString(),
		Name: projSlug,
		Slug: projSlug,
	}
	require.NoError(t, st.CreateProject(ctx, p))

	ag := &store.Agent{
		ID:          uuid.NewString(),
		Slug:        agentSlug,
		Name:        agentSlug,
		ProjectID:   p.ID,
		MessageMode: store.MessageModeDirect,
	}
	require.NoError(t, st.CreateAgent(ctx, ag))
	return u, p, ag
}

func TestSendMessage_PersistentIdempotencyConcurrencyAndRestartReconcile(t *testing.T) {
	ctx := context.Background()
	st := newTestDelegateStore(t)

	aliceID := uuid.NewString()
	bobID := uuid.NewString()
	_, _, agentA := seedUserProjectAgent(t, st, aliceID, "proj-alpha", "build-alpha")
	_, _, agentB := seedUserProjectAgent(t, st, bobID, "proj-beta", "build-beta")

	deps := &testDelegateDeps{
		st:           st,
		experimentOn: true,
		allowSend:    true,
	}
	h := NewHandlers(deps)
	alice := newTestUser(aliceID, "member")
	bob := newTestUser(bobID, "member")

	// 1. Concurrent retries with the same (owner, requestID, target, body) ->
	//    exactly 1 winning creation and 1 dispatch.
	const workers = 6
	var wg sync.WaitGroup
	results := make([]*SendResult, workers)
	errs := make([]error, workers)
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx], errs[idx] = h.SendMessage(ctx, SendInput{
				Caller:    alice,
				AgentID:   agentA.ID,
				Message:   "check build status",
				RequestID: "req-shared-1",
			})
		}(i)
	}
	wg.Wait()

	var firstMsgID string
	for i := range workers {
		require.NoError(t, errs[i])
		require.NotNil(t, results[i])
		if firstMsgID == "" {
			firstMsgID = results[i].MessageID
		}
		assert.Equal(t, firstMsgID, results[i].MessageID)
	}
	assert.Equal(t, int32(1), deps.dispatchCount.Load(), "only the winning creation may dispatch")

	// 2. Conflicting reuse of the same requestID with a different body or target -> rejected.
	_, err := h.SendMessage(ctx, SendInput{
		Caller:    alice,
		AgentID:   agentA.ID,
		Message:   "different body",
		RequestID: "req-shared-1",
	})
	assert.ErrorIs(t, err, ErrRequestConflict)

	_, err = h.SendMessage(ctx, SendInput{
		Caller:    alice,
		AgentID:   agentB.ID,
		Message:   "check build status",
		RequestID: "req-shared-1",
	})
	assert.ErrorIs(t, err, ErrRequestConflict)

	// 3. Different owner using the same requestID succeeds independently (owner-scoped).
	bobRes, err := h.SendMessage(ctx, SendInput{
		Caller:    bob,
		AgentID:   agentB.ID,
		Message:   "bob message",
		RequestID: "req-shared-1",
	})
	require.NoError(t, err)
	assert.NotEqual(t, firstMsgID, bobRes.MessageID)
	assert.Equal(t, int32(2), deps.dispatchCount.Load())

	// 4. Fresh Handlers instance against the same DB (simulating restart) reconciles
	//    via both ReconcileSend and SendMessage retry with zero extra dispatches.
	freshDeps := &testDelegateDeps{
		st:           st,
		experimentOn: true,
		allowSend:    true,
	}
	freshH := NewHandlers(freshDeps)

	rec, err := freshH.ReconcileSend(ctx, alice, "req-shared-1")
	require.NoError(t, err)
	assert.Equal(t, firstMsgID, rec.MessageID)
	assert.Equal(t, "sent", rec.Status)
	assert.True(t, rec.Reconciled)

	retryRes, err := freshH.SendMessage(ctx, SendInput{
		Caller:    alice,
		AgentID:   agentA.ID,
		Message:   "check build status",
		RequestID: "req-shared-1",
	})
	require.NoError(t, err)
	assert.Equal(t, firstMsgID, retryRes.MessageID)
	assert.True(t, retryRes.Reconciled)
	assert.Equal(t, int32(0), freshDeps.dispatchCount.Load(), "reconciled retry must never re-dispatch")
}

func TestResolveAuthorizedTarget_DeniedAmbiguousAndNoCrossProjectLeak(t *testing.T) {
	ctx := context.Background()
	st := newTestDelegateStore(t)

	aliceID := uuid.NewString()
	_, _, agRed := seedUserProjectAgent(t, st, aliceID, "red", "builder")
	_, pBlue, agBlue := seedUserProjectAgent(t, st, uuid.NewString(), "blue", "builder")
	_, _, agSecret := seedUserProjectAgent(t, st, uuid.NewString(), "secret-proj", "secret-agent")

	deps := &testDelegateDeps{
		st:           st,
		experimentOn: true,
		allowSend:    true,
		authzFn: func(_ context.Context, _ principal.Identity, target *store.Agent) (bool, string) {
			return target.ID == agRed.ID || target.ID == agBlue.ID, "denied"
		},
	}
	h := NewHandlers(deps)
	alice := newTestUser(aliceID, "member")

	// Ambiguous without project hint.
	res, err := h.ResolveAuthorizedTarget(ctx, alice, "builder", "")
	require.NoError(t, err)
	assert.True(t, res.Ambiguous)
	assert.Len(t, res.Candidates, 2)

	// Disambiguated with project hint.
	res, err = h.ResolveAuthorizedTarget(ctx, alice, "builder", pBlue.Slug)
	require.NoError(t, err)
	require.NotNil(t, res.Target)
	assert.Equal(t, agBlue.ID, res.Target.Agent.ID)

	// Unauthorized target fails closed identically to non-existent target (no existence leak).
	deniedExisting, err := h.ResolveAuthorizedTarget(ctx, alice, agSecret.Slug, "secret-proj")
	require.NoError(t, err)
	deniedMissing, err := h.ResolveAuthorizedTarget(ctx, alice, "no-such-agent", "no-such-proj")
	require.NoError(t, err)
	assert.True(t, deniedExisting.Denied)
	assert.True(t, deniedMissing.Denied)
	assert.Equal(t, deniedExisting.Reason, deniedMissing.Reason)
}

func TestListAuthorizedAgents_PaginatesBeyondFirstPage(t *testing.T) {
	ctx := context.Background()
	st := newTestDelegateStore(t)

	aliceID := uuid.NewString()
	_, proj, oldestAuthorized := seedUserProjectAgent(t, st, aliceID, "proj-paged", "oldest-authorized")

	// Seed an unauthorized agent also older than the 200-row first page, plus
	// 210 newer agents so oldestAuthorized falls past the first page boundary.
	oldestUnauthorized := &store.Agent{
		ID:          uuid.NewString(),
		Slug:        "oldest-unauthorized",
		Name:        "oldest-unauthorized",
		ProjectID:   proj.ID,
		MessageMode: store.MessageModeDirect,
	}
	require.NoError(t, st.CreateAgent(ctx, oldestUnauthorized))

	for i := range 210 {
		ag := &store.Agent{
			ID:          uuid.NewString(),
			Slug:        "filler-" + uuid.NewString()[:8],
			Name:        "filler",
			ProjectID:   proj.ID,
			MessageMode: store.MessageModeDirect,
		}
		if i%2 == 0 {
			ag.Slug = "filler-even-" + uuid.NewString()[:8]
		}
		require.NoError(t, st.CreateAgent(ctx, ag))
	}

	deps := &testDelegateDeps{
		st:           st,
		experimentOn: true,
		allowSend:    true,
		authzFn: func(_ context.Context, _ principal.Identity, target *store.Agent) (bool, string) {
			return target.ID == oldestAuthorized.ID, "denied"
		},
	}
	h := NewHandlers(deps)
	alice := newTestUser(aliceID, "member")

	listed, err := h.ListAuthorizedAgents(ctx, alice)
	require.NoError(t, err)
	require.Len(t, listed, 1)
	assert.Equal(t, oldestAuthorized.ID, listed[0].Agent.ID)

	resolved, err := h.ResolveAuthorizedTarget(ctx, alice, oldestAuthorized.Slug, proj.Slug)
	require.NoError(t, err)
	require.NotNil(t, resolved.Target)
	assert.Equal(t, oldestAuthorized.ID, resolved.Target.Agent.ID)

	denied, err := h.ResolveAuthorizedTarget(ctx, alice, oldestUnauthorized.Slug, proj.Slug)
	require.NoError(t, err)
	assert.True(t, denied.Denied)
	assert.Nil(t, denied.Target)
}

func TestListAuthorizedAgents_ScanCapExceededFailsClosed(t *testing.T) {
	ctx := context.Background()
	st := newTestDelegateStore(t)

	aliceID := uuid.NewString()
	_, proj, ag1 := seedUserProjectAgent(t, st, aliceID, "proj-cap", "builder")
	for range 5 {
		ag := &store.Agent{
			ID:          uuid.NewString(),
			Slug:        "extra-" + uuid.NewString()[:8],
			Name:        "extra",
			ProjectID:   proj.ID,
			MessageMode: store.MessageModeDirect,
		}
		require.NoError(t, st.CreateAgent(ctx, ag))
	}

	deps := &testDelegateDeps{
		st:           st,
		experimentOn: true,
		allowSend:    true,
	}
	h := NewHandlers(deps)
	h.agentPageSize = 2
	h.maxAgentScanRows = 4
	alice := newTestUser(aliceID, "member")

	listed, err := h.ListAuthorizedAgents(ctx, alice)
	assert.ErrorIs(t, err, ErrAuthorizedAgentScanTruncated)
	assert.Nil(t, listed)

	resolved, err := h.ResolveAuthorizedTarget(ctx, alice, ag1.Slug, proj.Slug)
	assert.ErrorIs(t, err, ErrAuthorizedAgentScanTruncated)
	assert.Nil(t, resolved)
	assert.Equal(t, int32(0), deps.dispatchCount.Load(), "truncated scan must fail closed with zero dispatch")
}

func TestSendMessage_StampsOnBehalfOfFromAuthenticatedOwner(t *testing.T) {
	ctx := context.Background()
	st := newTestDelegateStore(t)

	aliceID := uuid.NewString()
	_, _, agent := seedUserProjectAgent(t, st, aliceID, "proj-obo", "obo-agent")

	var dispatched *messages.StructuredMessage
	var dispatchedRow *store.Message
	deps := &testDelegateDeps{
		st:           st,
		experimentOn: true,
		allowSend:    true,
		dispatchFn: func(_ context.Context, row *store.Message, _ *store.Agent, msg *messages.StructuredMessage) error {
			dispatched, dispatchedRow = msg, row
			return nil
		},
	}
	h := NewHandlers(deps)
	alice := newTestUser(aliceID, "member")

	res, err := h.SendMessage(ctx, SendInput{
		Caller:  alice,
		AgentID: agent.ID,
		Message: "check the build",
		Metadata: map[string]string{
			messages.MetadataOnBehalfOf: "user:mallory@example.com",
			messages.MetadataSenderKind: "forged",
			"RE-to":                     "msg-1",
		},
	})
	require.NoError(t, err)

	want := "user:" + aliceID + "@example.com"

	// Live delivery: Hub-stamped alongside sender_kind; spoofed value replaced;
	// sender identity and the allowed RE-to key are unchanged.
	require.NotNil(t, dispatched)
	assert.Equal(t, want, dispatched.Metadata[messages.MetadataOnBehalfOf])
	assert.Equal(t, messages.SenderKindLiveAgent, dispatched.Metadata[messages.MetadataSenderKind])
	assert.Equal(t, "msg-1", dispatched.Metadata["RE-to"])
	assert.Equal(t, "delegate:"+res.DelegateID, dispatched.Sender)
	assert.Equal(t, res.DelegateID, dispatched.SenderID)
	assert.Equal(t, "check the build", dispatched.Msg)
	assert.Equal(t, want, dispatchedRow.OnBehalfOf)
	assert.NotContains(t, messages.FormatForDelivery(dispatched), "mallory")
	assert.Contains(t, messages.FormatForDelivery(dispatched), `"on_behalf_of": "`+want+`"`)

	// Later retrieval: the persisted row carries the same value.
	row, err := st.GetMessage(ctx, res.MessageID)
	require.NoError(t, err)
	assert.Equal(t, want, row.OnBehalfOf)
	assert.Equal(t, "delegate:"+res.DelegateID, row.Sender)
	assert.Equal(t, res.DelegateID, row.SenderID)
	assert.Equal(t, agent.ID, row.RecipientID)
}

func TestUserAddressName(t *testing.T) {
	u := &store.User{ID: "acct-1", Email: "x@corp.example", Kind: store.UserKindFederated}
	assert.Equal(t, "acct-1", u.AddressName())
	assert.Equal(t, "a@example.com", (&store.User{ID: "u", Email: "a@example.com"}).AddressName())
	assert.Equal(t, "u", (&store.User{ID: "u"}).AddressName())
}

func TestStoredOrdinaryMessageHasNoOnBehalfOf(t *testing.T) {
	ctx := context.Background()
	st := newTestDelegateStore(t)
	uid := uuid.NewString()
	_, p, agent := seedUserProjectAgent(t, st, uid, "proj-ord", "ord-agent")

	msg := &store.Message{
		ID: uuid.NewString(), ProjectID: p.ID, Sender: "user:" + uid, SenderID: uid,
		Recipient: "agent:ord-agent", RecipientID: agent.ID, Msg: "hi",
		Type: messages.TypeInstruction, AgentID: agent.ID,
	}
	require.NoError(t, st.CreateMessage(ctx, msg))
	got, err := st.GetMessage(ctx, msg.ID)
	require.NoError(t, err)
	assert.Empty(t, got.OnBehalfOf)
}

func TestSendMessage_FederatedOwnerAddressUsesAccountID(t *testing.T) {
	ctx := context.Background()
	st := newTestDelegateStore(t)

	// A federated owner whose (synthetic) email must never be exposed.
	issuer, fedEmail := "https://hub-a.example.com", "alice@corp.example"
	fed := &store.User{DisplayName: "Visitor", Kind: store.UserKindFederated, Status: store.UserStatusActive, HomeIssuer: &issuer, FederatedEmail: &fedEmail}
	require.NoError(t, st.CreateFederatedUser(ctx, fed))
	ownerID := fed.ID
	_, _, agent := seedUserProjectAgent(t, st, uuid.NewString(), "proj-fed", "fed-agent")

	var dispatched *messages.StructuredMessage
	deps := &testDelegateDeps{st: st, experimentOn: true, allowSend: true,
		dispatchFn: func(_ context.Context, _ *store.Message, _ *store.Agent, msg *messages.StructuredMessage) error {
			dispatched = msg
			return nil
		}}
	res, err := NewHandlers(deps).SendMessage(ctx, SendInput{Caller: newTestUser(ownerID, "member"), AgentID: agent.ID, Message: "hello"})
	require.NoError(t, err)

	want := "user:" + ownerID
	require.NotNil(t, dispatched)
	assert.Equal(t, want, dispatched.Metadata[messages.MetadataOnBehalfOf])
	assert.NotContains(t, dispatched.Metadata[messages.MetadataOnBehalfOf], "@")
	row, err := st.GetMessage(ctx, res.MessageID)
	require.NoError(t, err)
	assert.Equal(t, want, row.OnBehalfOf)
}

func TestOnBehalfOf_LegacyNullRowOmittedAndNotInvented(t *testing.T) {
	ctx := context.Background()
	st := newTestDelegateStore(t)
	uid := uuid.NewString()
	_, p, agent := seedUserProjectAgent(t, st, uid, "proj-legacy", "legacy-agent")

	// A delegate-style row written without OnBehalfOf stores NULL, like every
	// row that predates the column.
	msg := &store.Message{
		ID: uuid.NewString(), ProjectID: p.ID, Sender: "delegate:old", SenderID: uuid.NewString(),
		Recipient: "agent:legacy-agent", RecipientID: agent.ID, Msg: "old", Type: messages.TypeInstruction, AgentID: agent.ID,
	}
	require.NoError(t, st.CreateMessage(ctx, msg))
	got, err := st.GetMessage(ctx, msg.ID)
	require.NoError(t, err)
	assert.Empty(t, got.OnBehalfOf)
	raw, err := json.Marshal(got)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "onBehalfOf")
}

func TestOnBehalfOf_SurvivesOwnerRename(t *testing.T) {
	ctx := context.Background()
	st := newTestDelegateStore(t)

	ownerID := uuid.NewString()
	_, _, agent := seedUserProjectAgent(t, st, ownerID, "proj-rename", "rename-agent")
	h := NewHandlers(&testDelegateDeps{st: st, experimentOn: true, allowSend: true})
	res, err := h.SendMessage(ctx, SendInput{Caller: newTestUser(ownerID, "member"), AgentID: agent.ID, Message: "before rename"})
	require.NoError(t, err)
	want := "user:" + ownerID + "@example.com"

	u, err := st.GetUser(ctx, ownerID)
	require.NoError(t, err)
	u.Email = "renamed@example.com"
	require.NoError(t, st.UpdateUser(ctx, u))

	// Catch-up/later retrieval returns the send-time snapshot, not the new address.
	row, err := st.GetMessage(ctx, res.MessageID)
	require.NoError(t, err)
	assert.Equal(t, want, row.OnBehalfOf)

	// A new send after the rename carries the new address; the old row is untouched.
	res2, err := h.SendMessage(ctx, SendInput{Caller: newTestUser(ownerID, "member"), AgentID: agent.ID, Message: "after rename"})
	require.NoError(t, err)
	row2, err := st.GetMessage(ctx, res2.MessageID)
	require.NoError(t, err)
	assert.Equal(t, "user:renamed@example.com", row2.OnBehalfOf)
	row, err = st.GetMessage(ctx, res.MessageID)
	require.NoError(t, err)
	assert.Equal(t, want, row.OnBehalfOf)
}

func TestResolveAuthorizedTarget_NonVoiceUnchanged_SubstringStillResolves(t *testing.T) {
	ctx := context.Background()
	st := newTestDelegateStore(t)

	aliceID := uuid.NewString()
	_, proj, ag := seedUserProjectAgent(t, st, aliceID, "atlas", "build-runner")
	deps := &testDelegateDeps{st: st, experimentOn: true, allowSend: true}
	h := NewHandlers(deps)
	alice := newTestUser(aliceID, "member")

	// Non-Voice callers preserve permissive unique-substring resolution.
	res, err := h.ResolveAuthorizedTarget(ctx, alice, "uild", proj.Slug)
	require.NoError(t, err)
	require.NotNil(t, res.Target)
	assert.Equal(t, ag.ID, res.Target.Agent.ID)
	assert.Equal(t, MatchKindSubstring, res.MatchKind)
	assert.NotEmpty(t, res.Fingerprint)
	assert.False(t, res.Denied)
	assert.False(t, res.Ambiguous)
}

func TestResolveAuthorizedTargetWithOptions_VoiceStrict(t *testing.T) {
	ctx := context.Background()
	st := newTestDelegateStore(t)

	aliceID := uuid.NewString()
	_, pAtlas, agBuildRed := seedUserProjectAgent(t, st, aliceID, "atlas-proj", "build-red")
	agBuildRed.Name = "Build Red"
	require.NoError(t, st.UpdateAgent(ctx, agBuildRed))

	agDeploy := &store.Agent{
		ID:          uuid.NewString(),
		Slug:        "deploy-bot",
		Name:        "Deploy Bot",
		ProjectID:   pAtlas.ID,
		MessageMode: store.MessageModeDirect,
	}
	require.NoError(t, st.CreateAgent(ctx, agDeploy))

	// Two projects with the same display name "Atlas" to verify project-name collision.
	pAtlasEast := &store.Project{ID: uuid.NewString(), Slug: "atlas-east", Name: "Atlas"}
	pAtlasWest := &store.Project{ID: uuid.NewString(), Slug: "atlas-west", Name: "Atlas"}
	require.NoError(t, st.CreateProject(ctx, pAtlasEast))
	require.NoError(t, st.CreateProject(ctx, pAtlasWest))

	agEast := &store.Agent{
		ID:          uuid.NewString(),
		Slug:        "ops-east",
		Name:        "Ops",
		ProjectID:   pAtlasEast.ID,
		MessageMode: store.MessageModeDirect,
	}
	agWest := &store.Agent{
		ID:          uuid.NewString(),
		Slug:        "ops-west",
		Name:        "Ops",
		ProjectID:   pAtlasWest.ID,
		MessageMode: store.MessageModeDirect,
	}
	require.NoError(t, st.CreateAgent(ctx, agEast))
	require.NoError(t, st.CreateAgent(ctx, agWest))

	// Spoken separator collision: "qa-check" vs "qa_check" in the same project.
	agQADash := &store.Agent{
		ID:          uuid.NewString(),
		Slug:        "qa-check",
		Name:        "qa-check",
		ProjectID:   pAtlas.ID,
		MessageMode: store.MessageModeDirect,
	}
	agQAUnderscore := &store.Agent{
		ID:          uuid.NewString(),
		Slug:        "qa_check",
		Name:        "qa_check",
		ProjectID:   pAtlas.ID,
		MessageMode: store.MessageModeDirect,
	}
	require.NoError(t, st.CreateAgent(ctx, agQADash))
	require.NoError(t, st.CreateAgent(ctx, agQAUnderscore))

	allowedIDs := map[string]bool{
		agBuildRed.ID:     true,
		agDeploy.ID:       true,
		agEast.ID:         true,
		agWest.ID:         true,
		agQADash.ID:       true,
		agQAUnderscore.ID: true,
	}
	deps := &testDelegateDeps{
		st:           st,
		experimentOn: true,
		allowSend:    true,
		authzFn: func(_ context.Context, _ principal.Identity, target *store.Agent) (bool, string) {
			return allowedIDs[target.ID], "denied"
		},
	}
	h := NewHandlers(deps)
	alice := newTestUser(aliceID, "member")
	voiceOpts := ResolveOptions{Voice: true}

	// Exact spoken-normalized match ("build red" -> "build-red", "atlas proj" -> "atlas-proj").
	res, err := h.ResolveAuthorizedTargetWithOptions(ctx, alice, "build red", "atlas proj", voiceOpts)
	require.NoError(t, err)
	require.NotNil(t, res.Target)
	assert.Equal(t, agBuildRed.ID, res.Target.Agent.ID)
	assert.Equal(t, MatchKindExact, res.MatchKind)
	assert.Equal(t, TargetFingerprint(*res.Target), res.Fingerprint)

	// Whole-token contiguous match ("deploy" -> "deploy-bot").
	res, err = h.ResolveAuthorizedTargetWithOptions(ctx, alice, "deploy", pAtlas.Slug, voiceOpts)
	require.NoError(t, err)
	require.NotNil(t, res.Target)
	assert.Equal(t, agDeploy.ID, res.Target.Agent.ID)
	assert.Equal(t, MatchKindToken, res.MatchKind)

	// Substring-only match in Voice mode returns Candidates only, never Target.
	res, err = h.ResolveAuthorizedTargetWithOptions(ctx, alice, "epl", pAtlas.Slug, voiceOpts)
	require.NoError(t, err)
	assert.Nil(t, res.Target, "substring-only match must never populate Target in voice mode")
	assert.False(t, res.Denied)
	assert.False(t, res.Ambiguous)
	assert.Equal(t, MatchKindSubstring, res.MatchKind)
	require.Len(t, res.Candidates, 1)
	assert.Equal(t, agDeploy.ID, res.Candidates[0].Agent.ID)

	// Cross-project spoken-name collision ("Ops" in Atlas East & Atlas West) -> Ambiguous.
	res, err = h.ResolveAuthorizedTargetWithOptions(ctx, alice, "ops", "", voiceOpts)
	require.NoError(t, err)
	assert.Nil(t, res.Target)
	assert.True(t, res.Ambiguous)
	assert.Len(t, res.Candidates, 2)

	// Project display-name collision ("Atlas" matches both atlas-east & atlas-west) -> Ambiguous.
	res, err = h.ResolveAuthorizedTargetWithOptions(ctx, alice, "ops", "Atlas", voiceOpts)
	require.NoError(t, err)
	assert.Nil(t, res.Target)
	assert.True(t, res.Ambiguous)
	assert.Len(t, res.Candidates, 2)

	// Disambiguated by unique project slug -> Exact.
	res, err = h.ResolveAuthorizedTargetWithOptions(ctx, alice, "ops", "atlas-west", voiceOpts)
	require.NoError(t, err)
	require.NotNil(t, res.Target)
	assert.Equal(t, agWest.ID, res.Target.Agent.ID)

	// Spoken separator collision ("qa check" matches both qa-check and qa_check) -> Ambiguous.
	res, err = h.ResolveAuthorizedTargetWithOptions(ctx, alice, "qa check", pAtlas.Slug, voiceOpts)
	require.NoError(t, err)
	assert.Nil(t, res.Target)
	assert.True(t, res.Ambiguous)
	assert.Len(t, res.Candidates, 2)

	// Live revocation: revoking access immediately denies resolution with identical reason to missing.
	allowedIDs[agDeploy.ID] = false
	revokedRes, err := h.ResolveAuthorizedTargetWithOptions(ctx, alice, agDeploy.Slug, pAtlas.Slug, voiceOpts)
	require.NoError(t, err)
	missingRes, err := h.ResolveAuthorizedTargetWithOptions(ctx, alice, "no-such-agent", pAtlas.Slug, voiceOpts)
	require.NoError(t, err)
	assert.True(t, revokedRes.Denied)
	assert.Nil(t, revokedRes.Target)
	assert.Equal(t, missingRes.Reason, revokedRes.Reason)
}

func TestVerifyPinnedTarget_ValidRevokedDeletedAndStale(t *testing.T) {
	ctx := context.Background()
	st := newTestDelegateStore(t)

	aliceID := uuid.NewString()
	_, proj, ag := seedUserProjectAgent(t, st, aliceID, "proj-pin", "pinned-agent")
	ag.Name = "Pinned Agent"
	require.NoError(t, st.UpdateAgent(ctx, ag))

	allow := true
	deps := &testDelegateDeps{
		st:           st,
		experimentOn: true,
		allowSend:    true,
		authzFn: func(_ context.Context, _ principal.Identity, _ *store.Agent) (bool, string) {
			return allow, "denied"
		},
	}
	h := NewHandlers(deps)
	alice := newTestUser(aliceID, "member")

	resolved, err := h.ResolveAuthorizedTargetWithOptions(ctx, alice, ag.Slug, proj.Slug, ResolveOptions{Voice: true})
	require.NoError(t, err)
	require.NotNil(t, resolved.Target)
	fp := resolved.Fingerprint
	require.NotEmpty(t, fp)

	// Valid pinned verification.
	pinned, err := h.VerifyPinnedTarget(ctx, alice, ag.ID, fp)
	require.NoError(t, err)
	require.NotNil(t, pinned.Target)
	assert.Equal(t, ag.ID, pinned.Target.Agent.ID)
	assert.Equal(t, fp, pinned.Fingerprint)
	assert.False(t, pinned.Denied)
	assert.False(t, pinned.StaleDestination)

	// Rename agent -> fingerprint mismatch -> StaleDestination.
	ag.Name = "Renamed Agent"
	require.NoError(t, st.UpdateAgent(ctx, ag))
	stale, err := h.VerifyPinnedTarget(ctx, alice, ag.ID, fp)
	require.NoError(t, err)
	assert.Nil(t, stale.Target)
	assert.True(t, stale.Denied)
	assert.True(t, stale.StaleDestination)

	// Revoked access -> Denied, identical reason to non-existent (no existence leak).
	allow = false
	revoked, err := h.VerifyPinnedTarget(ctx, alice, ag.ID, fp)
	require.NoError(t, err)
	missing, err := h.VerifyPinnedTarget(ctx, alice, "nonexistent-id", fp)
	require.NoError(t, err)
	assert.Nil(t, revoked.Target)
	assert.True(t, revoked.Denied)
	assert.False(t, revoked.StaleDestination)
	assert.Equal(t, missing.Reason, revoked.Reason)

	// Empty fingerprint must fail closed with the same generic reason (SEC-1).
	allow = true
	emptyFP, err := h.VerifyPinnedTarget(ctx, alice, ag.ID, "")
	require.NoError(t, err)
	assert.Nil(t, emptyFP.Target)
	assert.True(t, emptyFP.Denied)
	assert.False(t, emptyFP.StaleDestination)
	assert.Equal(t, missing.Reason, emptyFP.Reason)

	// Read-only LookupAuthorizedAgent returns the live Target and Fingerprint.
	lookedUp, err := h.LookupAuthorizedAgent(ctx, alice, ag.ID)
	require.NoError(t, err)
	require.NotNil(t, lookedUp.Target)
	assert.Equal(t, ag.ID, lookedUp.Target.Agent.ID)
	assert.NotEmpty(t, lookedUp.Fingerprint)
	assert.False(t, lookedUp.Denied)

	allow = false
	deniedLookup, err := h.LookupAuthorizedAgent(ctx, alice, ag.ID)
	require.NoError(t, err)
	assert.Nil(t, deniedLookup.Target)
	assert.True(t, deniedLookup.Denied)
	assert.Equal(t, missing.Reason, deniedLookup.Reason)
}
