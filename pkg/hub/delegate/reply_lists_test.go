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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

func TestHandleBulkDismissAndClearPlayed(t *testing.T) {
	ctx := context.Background()
	st := newTestDelegateStore(t)

	aliceID := uuid.NewString()
	bobID := uuid.NewString()
	_, projA, agentA := seedUserProjectAgent(t, st, aliceID, "proj-a", "agent-a")
	_, _, agentBob := seedUserProjectAgent(t, st, bobID, "proj-b", "agent-b")

	delAlice, err := st.GetOrCreatePersonalDelegate(ctx, aliceID)
	require.NoError(t, err)
	delBob, err := st.GetOrCreatePersonalDelegate(ctx, bobID)
	require.NoError(t, err)

	convAlice := uuid.NewString()
	convBob := uuid.NewString()

	deps := &testDelegateDeps{
		st:           st,
		experimentOn: true,
		caller:       newTestUser(aliceID, "member"),
		authzFn: func(_ context.Context, _ principal.Identity, target *store.Agent) (bool, string) {
			return target.ID == agentA.ID, ""
		},
	}
	h := NewHandlers(deps)

	now := time.Now().UTC().Truncate(time.Microsecond)
	seedReply := func(delID, ownerID, convID string, ag *store.Agent, body string, createdAt time.Time) (*store.DelegatePendingReply, *store.Message) {
		msgID := uuid.NewString()
		m := &store.Message{
			ID:             msgID,
			ConversationID: convID,
			ProjectID:      ag.ProjectID,
			Sender:         "agent:" + ag.Slug,
			SenderID:       ag.ID,
			Recipient:      PrincipalKind + ":" + delID,
			RecipientID:    delID,
			Msg:            body,
			Type:           "instruction",
			CreatedAt:      createdAt,
		}
		require.NoError(t, st.CreateMessage(ctx, m))
		rep := &store.DelegatePendingReply{
			DelegateID:      delID,
			OwnerUserID:     ownerID,
			ConversationID:  convID,
			MessageID:       msgID,
			SenderAgentID:   ag.ID,
			SenderAgentSlug: ag.Slug,
			ProjectID:       ag.ProjectID,
			CreatedAt:       createdAt,
		}
		require.NoError(t, st.EnqueueDelegateReply(ctx, rep, 100))
		return rep, m
	}

	r1, m1 := seedReply(delAlice.ID, aliceID, convAlice, agentA, "reply 1", now.Add(-5*time.Minute))
	r2, m2 := seedReply(delAlice.ID, aliceID, convAlice, agentA, "reply 2", now.Add(-4*time.Minute))
	r3, _ := seedReply(delAlice.ID, aliceID, convAlice, agentA, "reply 3", now.Add(-3*time.Minute))
	rBob, _ := seedReply(delBob.ID, bobID, convBob, agentBob, "bob reply", now.Add(-3*time.Minute))

	// 1. GET /api/v1/delegate/replies returns revision + total_pending_count + created_revision.
	listRec := httptest.NewRecorder()
	h.HandleListReplies(listRec, httptest.NewRequest(http.MethodGet, "/api/v1/delegate/replies", nil))
	require.Equal(t, http.StatusOK, listRec.Code)
	var listResp ListRepliesResponse
	require.NoError(t, json.Unmarshal(listRec.Body.Bytes(), &listResp))
	assert.Equal(t, 3, listResp.TotalPendingCount)
	assert.Equal(t, r3.CreatedRevision, listResp.Revision)
	require.Len(t, listResp.Replies, 3)
	assert.Equal(t, r1.CreatedRevision, listResp.Replies[0].CreatedRevision)

	// 2. Single ack completed sets first_completed_at, publishes state change, and subsequent dismiss returns already_completed.
	ackBody, _ := json.Marshal(AckReplyRequest{Action: store.DelegateReplyStateAcknowledged, Reason: store.DelegateReplyAckReasonCompleted})
	ackRec := httptest.NewRecorder()
	h.HandleReplySubroute(ackRec, httptest.NewRequest(http.MethodPost, "/api/v1/delegate/replies/"+r2.ID+"/ack", bytes.NewReader(ackBody)))
	require.Equal(t, http.StatusOK, ackRec.Code)
	var ackResp AckReplyResponse
	require.NoError(t, json.Unmarshal(ackRec.Body.Bytes(), &ackResp))
	assert.Equal(t, string(store.DelegateReplyAckOutcomeCompleted), ackResp.Outcome)
	assert.Equal(t, m2.ID, ackResp.MessageID)
	require.NotNil(t, ackResp.FirstCompletedAt)
	assert.Greater(t, ackResp.Revision, listResp.Revision)
	require.Len(t, deps.stateChangedEvents, 1)
	assert.Equal(t, ReplyStateChangeCompleted, deps.stateChangedEvents[0].Kind)

	dismissBody, _ := json.Marshal(AckReplyRequest{Action: store.DelegateReplyStateAcknowledged, Reason: store.DelegateReplyAckReasonDismissed})
	ackRec2 := httptest.NewRecorder()
	h.HandleReplySubroute(ackRec2, httptest.NewRequest(http.MethodPost, "/api/v1/delegate/replies/"+r2.ID+"/ack", bytes.NewReader(dismissBody)))
	require.Equal(t, http.StatusOK, ackRec2.Code)
	var ackResp2 AckReplyResponse
	require.NoError(t, json.Unmarshal(ackRec2.Body.Bytes(), &ackResp2))
	assert.Equal(t, string(store.DelegateReplyAckOutcomeAlreadyCompleted), ackResp2.Outcome)
	require.NotNil(t, ackResp2.FirstCompletedAt)
	assert.True(t, ackResp2.FirstCompletedAt.Equal(*ackResp.FirstCompletedAt))

	// Cross-user single ack returns 404.
	crossRec := httptest.NewRecorder()
	h.HandleReplySubroute(crossRec, httptest.NewRequest(http.MethodPost, "/api/v1/delegate/replies/"+rBob.ID+"/ack", bytes.NewReader(dismissBody)))
	assert.Equal(t, http.StatusNotFound, crossRec.Code)

	// 3. Fresh arrival r4 AFTER snapshot revision listResp.Revision.
	r4, _ := seedReply(delAlice.ID, aliceID, convAlice, agentA, "reply 4 fresh", now.Add(-1*time.Minute))

	// 4. POST /api/v1/delegate/replies/bulk-dismiss at listResp.Revision.
	bulkReq, _ := json.Marshal(BulkDismissRepliesRequest{
		ActionID:      "act-1",
		Mode:          "snapshot",
		AsOfRevision:  listResp.Revision,
		KnownReplyIDs: []string{r1.ID, r2.ID, rBob.ID},
	})
	bulkRec := httptest.NewRecorder()
	h.HandleBulkDismissReplies(bulkRec, httptest.NewRequest(http.MethodPost, "/api/v1/delegate/replies/bulk-dismiss", bytes.NewReader(bulkReq)))
	require.Equal(t, http.StatusOK, bulkRec.Code)
	var bulkResp BulkDismissRepliesResponse
	require.NoError(t, json.Unmarshal(bulkRec.Body.Bytes(), &bulkResp))
	assert.Equal(t, "act-1", bulkResp.ActionID)
	assert.ElementsMatch(t, []string{r1.ID, r3.ID}, bulkResp.DismissedIDs)
	assert.Equal(t, []string{r2.ID}, bulkResp.AlreadyCompletedIDs)
	assert.Equal(t, []string{m2.ID}, bulkResp.AlreadyCompletedMessageIDs)
	assert.Empty(t, bulkResp.UnconfirmedIDs)
	assert.Greater(t, bulkResp.Revision, r4.CreatedRevision)
	require.Len(t, deps.stateChangedEvents, 2)
	assert.Equal(t, ReplyStateChangeBulkDismissed, deps.stateChangedEvents[1].Kind)

	// Verify r4 is the only pending reply left for Alice, and Bob's reply is untouched.
	listRec2 := httptest.NewRecorder()
	h.HandleListReplies(listRec2, httptest.NewRequest(http.MethodGet, "/api/v1/delegate/replies", nil))
	require.Equal(t, http.StatusOK, listRec2.Code)
	var listResp2 ListRepliesResponse
	require.NoError(t, json.Unmarshal(listRec2.Body.Bytes(), &listResp2))
	assert.Equal(t, 1, listResp2.TotalPendingCount)
	require.Len(t, listResp2.Replies, 1)
	assert.Equal(t, r4.ID, listResp2.Replies[0].ID)

	bobRepGot, err := st.GetDelegatePendingReply(ctx, rBob.ID)
	require.NoError(t, err)
	assert.Equal(t, store.DelegateReplyStatePending, bobRepGot.State)

	// 5. GET /api/v1/delegate/interactions shows r2 with first_completed_at and revision.
	intRec := httptest.NewRecorder()
	h.HandleListInteractions(intRec, httptest.NewRequest(http.MethodGet, "/api/v1/delegate/interactions", nil))
	require.Equal(t, http.StatusOK, intRec.Code)
	var intResp ListInteractionsResponse
	require.NoError(t, json.Unmarshal(intRec.Body.Bytes(), &intResp))
	assert.Equal(t, bulkResp.Revision, intResp.Revision)
	require.Len(t, intResp.CompletedReplies, 1)
	assert.Equal(t, r2.ID, intResp.CompletedReplies[0].ID)
	require.NotNil(t, intResp.CompletedReplies[0].FirstCompletedAt)

	// 6. POST /api/v1/delegate/interactions/clear-played clears r2 from Voice history,
	//    preserves messages row, preserves pending r4, and preserves Recall HeardPlayed.
	clearReq, _ := json.Marshal(ClearPlayedRepliesRequest{
		ActionID:     "clr-1",
		Mode:         "snapshot",
		AsOfRevision: intResp.Revision,
	})
	clearRec := httptest.NewRecorder()
	h.HandleClearPlayedReplies(clearRec, httptest.NewRequest(http.MethodPost, "/api/v1/delegate/interactions/clear-played", bytes.NewReader(clearReq)))
	require.Equal(t, http.StatusOK, clearRec.Code)
	var clearResp ClearPlayedRepliesResponse
	require.NoError(t, json.Unmarshal(clearRec.Body.Bytes(), &clearResp))
	assert.Equal(t, []string{r2.ID}, clearResp.ClearedIDs)
	assert.Equal(t, []string{m2.ID}, clearResp.ClearedMessageIDs)
	require.Len(t, deps.stateChangedEvents, 3)
	assert.Equal(t, ReplyStateChangePlayedCleared, deps.stateChangedEvents[2].Kind)

	// Interactions now has 0 completed replies.
	intRec2 := httptest.NewRecorder()
	h.HandleListInteractions(intRec2, httptest.NewRequest(http.MethodGet, "/api/v1/delegate/interactions", nil))
	require.Equal(t, http.StatusOK, intRec2.Code)
	var intResp2 ListInteractionsResponse
	require.NoError(t, json.Unmarshal(intRec2.Body.Bytes(), &intResp2))
	assert.Empty(t, intResp2.CompletedReplies)
	assert.Equal(t, clearResp.Revision, intResp2.Revision)

	// Original message m2 and m1 still exist in messages table.
	gotM2, err := st.GetMessage(ctx, m2.ID)
	require.NoError(t, err)
	assert.Equal(t, "reply 2", gotM2.Msg)
	gotM1, err := st.GetMessage(ctx, m1.ID)
	require.NoError(t, err)
	assert.Equal(t, "reply 1", gotM1.Msg)

	// Recall heardState still reports HeardPlayed for r2 even after voice_history_cleared_at is set.
	r2Got, err := st.GetDelegatePendingReply(ctx, r2.ID)
	require.NoError(t, err)
	require.NotNil(t, r2Got.VoiceHistoryClearedAt)
	assert.Equal(t, recall.HeardPlayed, heardState(*r2Got, now))

	// 7. Empty dispatch wrapper exclusion after ClearPlayed vs unanswered & still-pending dispatches.
	seedDispatch := func(body string, at time.Time) *store.Message {
		d := &store.Message{
			ID:             uuid.NewString(),
			ConversationID: convAlice,
			ProjectID:      projA.ID,
			Sender:         PrincipalKind + ":" + delAlice.ID,
			SenderID:       delAlice.ID,
			Recipient:      "agent:" + agentA.Slug,
			RecipientID:    agentA.ID,
			Msg:            body,
			Type:           "instruction",
			DispatchState:  store.MessageDispatchDispatched,
			CreatedAt:      at,
		}
		require.NoError(t, st.CreateMessage(ctx, d))
		return d
	}
	dispCleared := seedDispatch("dispatch whose only reply is cleared", now.Add(-20*time.Second))
	dispWithPending := seedDispatch("dispatch with cleared + pending sibling", now.Add(-15*time.Second))
	dispUnanswered := seedDispatch("dispatch never answered", now.Add(-10*time.Second))

	seedLinkedReply := func(parentID, body string, at time.Time) *store.DelegatePendingReply {
		msgID := uuid.NewString()
		m := &store.Message{
			ID:               msgID,
			ConversationID:   convAlice,
			ProjectID:        projA.ID,
			Sender:           "agent:" + agentA.Slug,
			SenderID:         agentA.ID,
			Recipient:        PrincipalKind + ":" + delAlice.ID,
			RecipientID:      delAlice.ID,
			ReplyToMessageID: parentID,
			Msg:              body,
			Type:             "instruction",
			CreatedAt:        at,
		}
		require.NoError(t, st.CreateMessage(ctx, m))
		rep := &store.DelegatePendingReply{
			DelegateID:      delAlice.ID,
			OwnerUserID:     aliceID,
			ConversationID:  convAlice,
			MessageID:       msgID,
			SenderAgentID:   agentA.ID,
			SenderAgentSlug: agentA.Slug,
			ProjectID:       projA.ID,
			CreatedAt:       at,
		}
		require.NoError(t, st.EnqueueDelegateReply(ctx, rep, 100))
		return rep
	}

	repForCleared := seedLinkedReply(dispCleared.ID, "completed then cleared", now.Add(-19*time.Second))
	repSibCleared := seedLinkedReply(dispWithPending.ID, "sibling cleared", now.Add(-14*time.Second))
	_ = seedLinkedReply(dispWithPending.ID, "sibling still pending", now.Add(-13*time.Second))

	require.NoError(t, st.AckDelegateReply(ctx, repForCleared.ID, now, store.DelegateReplyAckReasonCompleted))
	require.NoError(t, st.AckDelegateReply(ctx, repSibCleared.ID, now, store.DelegateReplyAckReasonCompleted))

	// Clear both completed replies using whitespace-padded explicit UUIDs (tests normalization too).
	clearWrapReq, _ := json.Marshal(ClearPlayedRepliesRequest{
		ActionID: "clr-wrap",
		Mode:     "explicit_ids",
		ReplyIDs: []string{"  " + repForCleared.ID + "  ", "\t" + repSibCleared.ID + "\n"},
	})
	clearWrapRec := httptest.NewRecorder()
	h.HandleClearPlayedReplies(clearWrapRec, httptest.NewRequest(http.MethodPost, "/api/v1/delegate/interactions/clear-played", bytes.NewReader(clearWrapReq)))
	require.Equal(t, http.StatusOK, clearWrapRec.Code)

	// GET /api/v1/delegate/interactions must exclude dispCleared, but preserve dispWithPending and dispUnanswered.
	intWrapRec := httptest.NewRecorder()
	h.HandleListInteractions(intWrapRec, httptest.NewRequest(http.MethodGet, "/api/v1/delegate/interactions", nil))
	require.Equal(t, http.StatusOK, intWrapRec.Code)
	var intWrapResp ListInteractionsResponse
	require.NoError(t, json.Unmarshal(intWrapRec.Body.Bytes(), &intWrapResp))
	dispIDs := make([]string, 0, len(intWrapResp.Dispatches))
	for _, d := range intWrapResp.Dispatches {
		dispIDs = append(dispIDs, d.MessageID)
	}
	assert.NotContains(t, dispIDs, dispCleared.ID, "empty dispatch wrapper whose replies were all cleared must be hidden")
	assert.Contains(t, dispIDs, dispWithPending.ID, "dispatch with a still-pending sibling reply must remain visible")
	assert.Contains(t, dispIDs, dispUnanswered.ID, "unanswered dispatch must remain visible")
	_ = projA
}

type failingGetReplyStore struct {
	store.Store
	err error
}

func (f *failingGetReplyStore) GetDelegatePendingReply(_ context.Context, _ string) (*store.DelegatePendingReply, error) {
	return nil, f.err
}

func TestHandleBulkDismissAndClearPlayed_SurfacesStoreLookupErrors(t *testing.T) {
	ctx := context.Background()
	st := newTestDelegateStore(t)

	aliceID := uuid.NewString()
	seedUserProjectAgent(t, st, aliceID, "proj-err", "agent-err")
	_, err := st.GetOrCreatePersonalDelegate(ctx, aliceID)
	require.NoError(t, err)

	faultSt := &failingGetReplyStore{Store: st, err: errors.New("db unavailable")}
	deps := &testDelegateDeps{
		st:           faultSt,
		experimentOn: true,
		caller:       newTestUser(aliceID, "member"),
	}
	h := NewHandlers(deps)

	missingID := uuid.NewString()
	bulkReq, _ := json.Marshal(BulkDismissRepliesRequest{
		Mode:     "explicit_ids",
		ReplyIDs: []string{missingID},
	})
	bulkRec := httptest.NewRecorder()
	h.HandleBulkDismissReplies(bulkRec, httptest.NewRequest(http.MethodPost, "/api/v1/delegate/replies/bulk-dismiss", bytes.NewReader(bulkReq)))
	assert.Equal(t, http.StatusInternalServerError, bulkRec.Code)

	clearReq, _ := json.Marshal(ClearPlayedRepliesRequest{
		Mode:     "explicit_ids",
		ReplyIDs: []string{missingID},
	})
	clearRec := httptest.NewRecorder()
	h.HandleClearPlayedReplies(clearRec, httptest.NewRequest(http.MethodPost, "/api/v1/delegate/interactions/clear-played", bytes.NewReader(clearReq)))
	assert.Equal(t, http.StatusInternalServerError, clearRec.Code)

	// store.ErrNotFound remains silently skipped (200 OK, no existence oracle).
	faultSt.err = store.ErrNotFound
	bulkRecNotFound := httptest.NewRecorder()
	h.HandleBulkDismissReplies(bulkRecNotFound, httptest.NewRequest(http.MethodPost, "/api/v1/delegate/replies/bulk-dismiss", bytes.NewReader(bulkReq)))
	assert.Equal(t, http.StatusOK, bulkRecNotFound.Code)

	clearRecNotFound := httptest.NewRecorder()
	h.HandleClearPlayedReplies(clearRecNotFound, httptest.NewRequest(http.MethodPost, "/api/v1/delegate/interactions/clear-played", bytes.NewReader(clearReq)))
	assert.Equal(t, http.StatusOK, clearRecNotFound.Code)
}
