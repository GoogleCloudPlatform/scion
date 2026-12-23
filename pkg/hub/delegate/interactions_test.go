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
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func TestHandleListInteractions_BoundsLookbackFiltersAndNoOutboundBody(t *testing.T) {
	ctx := context.Background()
	st := newTestDelegateStore(t)

	aliceID := uuid.NewString()
	_, projA, agentA := seedUserProjectAgent(t, st, aliceID, "proj-alpha", "agent-alpha")
	// Second user & agent for cross-user isolation checks.
	bobID := uuid.NewString()
	_, _, agentBob := seedUserProjectAgent(t, st, bobID, "proj-beta", "agent-beta")

	// Deleted agent in Alice's project.
	deletedAgent := &store.Agent{
		ID:          uuid.NewString(),
		Slug:        "agent-deleted",
		Name:        "agent-deleted",
		ProjectID:   projA.ID,
		MessageMode: store.MessageModeDirect,
	}
	require.NoError(t, st.CreateAgent(ctx, deletedAgent))

	alice := newTestUser(aliceID, "member")
	bob := newTestUser(bobID, "member")
	allowedAgents := map[string]bool{
		agentA.ID:       true,
		deletedAgent.ID: true,
	}

	deps := &callerAwareDelegateDeps{
		testDelegateDeps: testDelegateDeps{
			st:           st,
			experimentOn: true,
			allowSend:    true,
			authzFn: func(_ context.Context, caller principal.Identity, target *store.Agent) (bool, string) {
				if caller.ID() == aliceID {
					return allowedAgents[target.ID], "authz"
				}
				return target.ID == agentBob.ID, "authz"
			},
		},
		caller: alice,
	}
	h := NewHandlers(deps)

	// Experiment OFF -> 404.
	deps.experimentOn = false
	recOff := httptest.NewRecorder()
	h.HandleListInteractions(recOff, httptest.NewRequest(http.MethodGet, "/api/v1/delegate/interactions", nil))
	assert.Equal(t, http.StatusNotFound, recOff.Code)
	deps.experimentOn = true

	// Method not allowed -> 405.
	recPost := httptest.NewRecorder()
	h.HandleListInteractions(recPost, httptest.NewRequest(http.MethodPost, "/api/v1/delegate/interactions", nil))
	assert.Equal(t, http.StatusMethodNotAllowed, recPost.Code)

	// Invalid limit -> 400.
	recBadLimit := httptest.NewRecorder()
	h.HandleListInteractions(recBadLimit, httptest.NewRequest(http.MethodGet, "/api/v1/delegate/interactions?limit=0", nil))
	assert.Equal(t, http.StatusBadRequest, recBadLimit.Code)

	// No delegate yet -> 200 with empty arrays.
	recEmpty := httptest.NewRecorder()
	h.HandleListInteractions(recEmpty, httptest.NewRequest(http.MethodGet, "/api/v1/delegate/interactions", nil))
	require.Equal(t, http.StatusOK, recEmpty.Code)
	var emptyResp ListInteractionsResponse
	require.NoError(t, json.Unmarshal(recEmpty.Body.Bytes(), &emptyResp))
	assert.Empty(t, emptyResp.Dispatches)
	assert.Empty(t, emptyResp.CompletedReplies)

	delAlice, err := st.GetOrCreatePersonalDelegate(ctx, aliceID)
	require.NoError(t, err)
	delBob, err := st.GetOrCreatePersonalDelegate(ctx, bobID)
	require.NoError(t, err)

	convAlice := uuid.NewString()
	convBob := uuid.NewString()
	now := time.Now().UTC().Truncate(time.Microsecond)

	const secretOutboundBody = "SUPER-SECRET-OUTBOUND-PROMPT-NEVER-LEAK"

	seedDispatch := func(id string, delID string, convID string, target *store.Agent, state string, createdAt time.Time) string {
		if id == "" {
			id = uuid.NewString()
		}
		dispAt := createdAt
		require.NoError(t, st.CreateMessage(ctx, &store.Message{
			ID:             id,
			ProjectID:      target.ProjectID,
			ConversationID: convID,
			Sender:         PrincipalKind + ":" + delID,
			SenderID:       delID,
			Recipient:      "agent:" + target.Slug,
			RecipientID:    target.ID,
			Msg:            secretOutboundBody,
			Type:           messages.TypeInstruction,
			AgentID:        target.ID,
			DispatchState:  state,
			DispatchedAt:   &dispAt,
			CreatedAt:      createdAt,
		}))
		return id
	}

	seedReply := func(id string, delID, ownerID, convID string, sender *store.Agent, body, replyTo string, createdAt time.Time) (*store.DelegatePendingReply, string) {
		msgID := uuid.NewString()
		require.NoError(t, st.CreateMessage(ctx, &store.Message{
			ID:               msgID,
			ProjectID:        sender.ProjectID,
			ConversationID:   convID,
			Sender:           "agent:" + sender.Slug,
			SenderID:         sender.ID,
			Recipient:        PrincipalKind + ":" + delID,
			RecipientID:      delID,
			Msg:              body,
			Type:             messages.TypeInstruction,
			AgentID:          sender.ID,
			DispatchState:    store.MessageDispatchDispatched,
			ReplyToMessageID: replyTo,
			CreatedAt:        createdAt,
		}))
		rep := &store.DelegatePendingReply{
			ID:              id,
			DelegateID:      delID,
			OwnerUserID:     ownerID,
			ConversationID:  convID,
			MessageID:       msgID,
			SenderAgentID:   sender.ID,
			SenderAgentSlug: sender.Slug,
			ProjectID:       sender.ProjectID,
			CreatedAt:       createdAt,
		}
		require.NoError(t, st.EnqueueDelegateReply(ctx, rep, 200))
		return rep, msgID
	}

	// Seed 33 accepted dispatches for Alice (including a same-timestamp pair for ID tie-break),
	// plus unaccepted, >7d old, deleted-agent, and Bob's dispatch.
	sameTS := now.Add(-5 * time.Minute)
	lowDispID := "00000000-0000-4000-8000-000000000101"
	highDispID := "00000000-0000-4000-8000-000000000102"
	seedDispatch(lowDispID, delAlice.ID, convAlice, agentA, store.MessageDispatchDispatched, sameTS)
	seedDispatch(highDispID, delAlice.ID, convAlice, agentA, store.MessageDispatchDelivered, sameTS)
	newestDispID := seedDispatch("", delAlice.ID, convAlice, agentA, store.MessageDispatchDispatched, now.Add(-1*time.Minute))

	for i := 0; i < 30; i++ {
		seedDispatch("", delAlice.ID, convAlice, agentA, store.MessageDispatchDispatched, now.Add(-time.Duration(10+i)*time.Minute))
	}
	// Excluded dispatches:
	unacceptedDispID := seedDispatch("", delAlice.ID, convAlice, agentA, store.MessageDispatchFailed, now.Add(-30*time.Second))
	seedDispatch("", delAlice.ID, convAlice, agentA, store.MessageDispatchPending, now.Add(-25*time.Second))
	seedDispatch("", delAlice.ID, convAlice, agentA, store.MessageDispatchNoRecipient, now.Add(-20*time.Second))
	oldDispID := seedDispatch("", delAlice.ID, convAlice, agentA, store.MessageDispatchDispatched, now.Add(-8*24*time.Hour))
	deletedAgentDispID := seedDispatch("", delAlice.ID, convAlice, deletedAgent, store.MessageDispatchDispatched, now.Add(-15*time.Second))
	bobDispID := seedDispatch("", delBob.ID, convBob, agentBob, store.MessageDispatchDispatched, now.Add(-10*time.Second))

	// Seed 33 completed replies for Alice (with verified parent, standalone, and same-timestamp tie-break),
	// plus dismissed, completed->dismissed, legacy null ack_reason, revoked, pending, >7d old, deleted-agent, and Bob's reply.
	repLow, _ := seedReply("00000000-0000-4000-8000-000000000201", delAlice.ID, aliceID, convAlice, agentA, "reply tie low", lowDispID, sameTS)
	repHigh, _ := seedReply("00000000-0000-4000-8000-000000000202", delAlice.ID, aliceID, convAlice, agentA, "reply tie high", highDispID, sameTS)
	repNewest, _ := seedReply("", delAlice.ID, aliceID, convAlice, agentA, "newest completed reply", newestDispID, now.Add(-30*time.Second))
	require.NoError(t, st.AckDelegateReply(ctx, repLow.ID, now, store.DelegateReplyAckReasonCompleted))
	require.NoError(t, st.AckDelegateReply(ctx, repHigh.ID, now, store.DelegateReplyAckReasonCompleted))
	require.NoError(t, st.AckDelegateReply(ctx, repNewest.ID, now, store.DelegateReplyAckReasonCompleted))

	for i := 0; i < 30; i++ {
		r, _ := seedReply("", delAlice.ID, aliceID, convAlice, agentA, fmt.Sprintf("completed %d", i), "", now.Add(-time.Duration(10+i)*time.Minute))
		require.NoError(t, st.AckDelegateReply(ctx, r.ID, now, store.DelegateReplyAckReasonCompleted))
	}

	// Excluded replies:
	repDismissed, _ := seedReply("", delAlice.ID, aliceID, convAlice, agentA, "dismissed reply", newestDispID, now.Add(-20*time.Second))
	require.NoError(t, st.AckDelegateReply(ctx, repDismissed.ID, now, store.DelegateReplyAckReasonDismissed))

	// First completion is preserved even if a dismissal arrives later.
	repCompThenDismissed, _ := seedReply("", delAlice.ID, aliceID, convAlice, agentA, "completed then dismissed", newestDispID, now.Add(-19*time.Second))
	require.NoError(t, st.AckDelegateReply(ctx, repCompThenDismissed.ID, now, store.DelegateReplyAckReasonCompleted))
	require.NoError(t, st.AckDelegateReply(ctx, repCompThenDismissed.ID, now, store.DelegateReplyAckReasonDismissed))

	repLegacyNull, _ := seedReply("", delAlice.ID, aliceID, convAlice, agentA, "legacy null ack", newestDispID, now.Add(-18*time.Second))
	require.NoError(t, st.AckDelegateReply(ctx, repLegacyNull.ID, now, ""))

	repOldCompleted, _ := seedReply("", delAlice.ID, aliceID, convAlice, agentA, "old 8d completed", oldDispID, now.Add(-8*24*time.Hour))
	require.NoError(t, st.AckDelegateReply(ctx, repOldCompleted.ID, now, store.DelegateReplyAckReasonCompleted))

	repDeletedAgent, _ := seedReply("", delAlice.ID, aliceID, convAlice, deletedAgent, "deleted agent reply", deletedAgentDispID, now.Add(-17*time.Second))
	require.NoError(t, st.AckDelegateReply(ctx, repDeletedAgent.ID, now, store.DelegateReplyAckReasonCompleted))

	repBob, _ := seedReply("", delBob.ID, bobID, convBob, agentBob, "bob private reply", bobDispID, now.Add(-16*time.Second))
	require.NoError(t, st.AckDelegateReply(ctx, repBob.ID, now, store.DelegateReplyAckReasonCompleted))

	// Soft-delete deletedAgent now.
	require.NoError(t, st.DeleteAgent(ctx, deletedAgent.ID))

	// Also seed 35 pending replies to prove pending backlog is NOT truncated by the 30-item history cap.
	for i := 0; i < 35; i++ {
		_, _ = seedReply("", delAlice.ID, aliceID, convAlice, agentA, fmt.Sprintf("pending %d", i), newestDispID, now.Add(-time.Duration(i+1)*time.Second))
	}

	// Query default GET /api/v1/delegate/interactions.
	rec := httptest.NewRecorder()
	h.HandleListInteractions(rec, httptest.NewRequest(http.MethodGet, "/api/v1/delegate/interactions", nil))
	require.Equal(t, http.StatusOK, rec.Code)

	// Zero outbound body leaked anywhere in response JSON.
	assert.NotContains(t, rec.Body.String(), secretOutboundBody, "messages.msg outbound body must never be returned")
	assert.NotContains(t, rec.Body.String(), "bob private reply")
	assert.NotContains(t, rec.Body.String(), "dismissed reply")
	assert.Contains(t, rec.Body.String(), "completed then dismissed")
	assert.NotContains(t, rec.Body.String(), "legacy null ack")
	assert.NotContains(t, rec.Body.String(), "old 8d completed")
	assert.NotContains(t, rec.Body.String(), "deleted agent reply")

	var resp ListInteractionsResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, delAlice.ID, resp.DelegateID)
	require.Len(t, resp.Dispatches, DefaultMaxDelegateHistoryItems, "dispatches capped at 30")
	require.Len(t, resp.CompletedReplies, DefaultMaxDelegateHistoryItems, "completedReplies capped at 30 independently")

	// Dispatches: newest first with stable ID tie-break.
	assert.Equal(t, newestDispID, resp.Dispatches[0].MessageID)
	assert.Equal(t, highDispID, resp.Dispatches[1].MessageID)
	assert.Equal(t, lowDispID, resp.Dispatches[2].MessageID)
	assert.Equal(t, projA.Slug, resp.Dispatches[0].ProjectSlug)
	assert.Equal(t, agentA.Slug, resp.Dispatches[0].RecipientSlug)
	assert.True(t, resp.Dispatches[0].Accepted)
	for _, d := range resp.Dispatches {
		assert.NotEqual(t, unacceptedDispID, d.MessageID)
		assert.NotEqual(t, oldDispID, d.MessageID)
		assert.NotEqual(t, deletedAgentDispID, d.MessageID)
		assert.NotEqual(t, bobDispID, d.MessageID)
	}

	// Completed replies: newest first with stable ID tie-break + verified parent metadata.
	assert.Equal(t, repCompThenDismissed.ID, resp.CompletedReplies[0].ID)
	assert.Equal(t, store.DelegateReplyAckReasonCompleted, resp.CompletedReplies[0].AckReason)
	assert.Equal(t, repNewest.ID, resp.CompletedReplies[1].ID)
	assert.Equal(t, store.DelegateReplyAckReasonCompleted, resp.CompletedReplies[1].AckReason)
	assert.Equal(t, newestDispID, resp.CompletedReplies[1].ReplyToMessageID)
	require.NotNil(t, resp.CompletedReplies[1].Parent)
	assert.Equal(t, newestDispID, resp.CompletedReplies[1].Parent.MessageID)
	assert.Equal(t, repHigh.ID, resp.CompletedReplies[2].ID)
	assert.Equal(t, repLow.ID, resp.CompletedReplies[3].ID)

	// Hard max enforced when requesting limit > 30; smaller limit respected.
	recOver := httptest.NewRecorder()
	h.HandleListInteractions(recOver, httptest.NewRequest(http.MethodGet, "/api/v1/delegate/interactions?limit=100", nil))
	require.Equal(t, http.StatusOK, recOver.Code)
	var respOver ListInteractionsResponse
	require.NoError(t, json.Unmarshal(recOver.Body.Bytes(), &respOver))
	assert.Len(t, respOver.Dispatches, DefaultMaxDelegateHistoryItems)
	assert.Len(t, respOver.CompletedReplies, DefaultMaxDelegateHistoryItems)

	recSmall := httptest.NewRecorder()
	h.HandleListInteractions(recSmall, httptest.NewRequest(http.MethodGet, "/api/v1/delegate/interactions?limit=5", nil))
	require.Equal(t, http.StatusOK, recSmall.Code)
	var respSmall ListInteractionsResponse
	require.NoError(t, json.Unmarshal(recSmall.Body.Bytes(), &respSmall))
	assert.Len(t, respSmall.Dispatches, 5)
	assert.Len(t, respSmall.CompletedReplies, 5)

	// Pending backlog on GET /api/v1/delegate/replies is NOT truncated to 30.
	recPending := httptest.NewRecorder()
	h.HandleListReplies(recPending, httptest.NewRequest(http.MethodGet, "/api/v1/delegate/replies", nil))
	require.Equal(t, http.StatusOK, recPending.Code)
	var pendingResp ListRepliesResponse
	require.NoError(t, json.Unmarshal(recPending.Body.Bytes(), &pendingResp))
	assert.Len(t, pendingResp.Replies, 35, "pending backlog must never be truncated to the 30-item history cap")

	// Cross-user isolation: Bob sees only Bob's dispatch & completed reply, never Alice's.
	deps.caller = bob
	recBob := httptest.NewRecorder()
	h.HandleListInteractions(recBob, httptest.NewRequest(http.MethodGet, "/api/v1/delegate/interactions", nil))
	require.Equal(t, http.StatusOK, recBob.Code)
	var respBob ListInteractionsResponse
	require.NoError(t, json.Unmarshal(recBob.Body.Bytes(), &respBob))
	require.Len(t, respBob.Dispatches, 1)
	assert.Equal(t, bobDispID, respBob.Dispatches[0].MessageID)
	require.Len(t, respBob.CompletedReplies, 1)
	assert.Equal(t, repBob.ID, respBob.CompletedReplies[0].ID)

	// Revoked access for Alice hides all dispatches and completed replies.
	deps.caller = alice
	allowedAgents[agentA.ID] = false
	recRevoked := httptest.NewRecorder()
	h.HandleListInteractions(recRevoked, httptest.NewRequest(http.MethodGet, "/api/v1/delegate/interactions", nil))
	require.Equal(t, http.StatusOK, recRevoked.Code)
	var respRevoked ListInteractionsResponse
	require.NoError(t, json.Unmarshal(recRevoked.Body.Bytes(), &respRevoked))
	assert.Empty(t, respRevoked.Dispatches)
	assert.Empty(t, respRevoked.CompletedReplies)
}
