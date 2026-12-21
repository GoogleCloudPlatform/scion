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
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type callerAwareDelegateDeps struct {
	testDelegateDeps
	caller       principal.Identity
	ownerAuthzFn func(ctx context.Context, owner *store.User, target *store.Agent) (bool, string)
}

func (d *callerAwareDelegateDeps) CallerIdentity(_ context.Context) principal.Identity {
	return d.caller
}

func (d *callerAwareDelegateDeps) AuthorizeOwnerStandingForAgent(ctx context.Context, owner *store.User, target *store.Agent) (bool, string) {
	if d.ownerAuthzFn != nil {
		return d.ownerAuthzFn(ctx, owner, target)
	}
	return true, ""
}

func TestSendMessage_DeliveryEnvelopeContainsConversationAndParentID(t *testing.T) {
	ctx := context.Background()
	st := newTestDelegateStore(t)

	aliceID := uuid.NewString()
	_, _, agentA := seedUserProjectAgent(t, st, aliceID, "proj-alpha", "build-alpha")

	var delivered *messages.StructuredMessage
	deps := &testDelegateDeps{
		st:           st,
		experimentOn: true,
		allowSend:    true,
		dispatchFn: func(_ context.Context, _ *store.Message, _ *store.Agent, msg *messages.StructuredMessage) error {
			cp := *msg
			delivered = &cp
			return nil
		},
	}
	h := NewHandlers(deps)
	alice := newTestUser(aliceID, "member")

	res, err := h.SendMessage(ctx, SendInput{
		Caller:    alice,
		AgentID:   agentA.ID,
		Message:   "report test status",
		RequestID: "req-env-1",
	})
	require.NoError(t, err)
	require.NotNil(t, delivered)
	require.NotEmpty(t, delivered.DeliveryText, "delegate dispatch must render canonical DeliveryText")

	// Verify both parent message ID and usable conversation.id appear in the delivered envelope.
	assert.Contains(t, delivered.DeliveryText, res.MessageID)
	assert.Contains(t, delivered.DeliveryText, res.ConversationID)
	assert.True(t, strings.Contains(delivered.DeliveryText, `"conversation"`), "delivered envelope must include conversation object")
}

func TestValidateReplyParent_FailClosedMatrix(t *testing.T) {
	ctx := context.Background()
	st := newTestDelegateStore(t)

	aliceID := uuid.NewString()
	bobID := uuid.NewString()
	_, _, agentA := seedUserProjectAgent(t, st, aliceID, "proj-alpha", "builder-a")
	_, _, agentB := seedUserProjectAgent(t, st, bobID, "proj-beta", "builder-b")

	ownerAllowed := true
	deps := &callerAwareDelegateDeps{
		testDelegateDeps: testDelegateDeps{
			st:           st,
			experimentOn: true,
			allowSend:    true,
		},
		ownerAuthzFn: func(_ context.Context, _ *store.User, _ *store.Agent) (bool, string) {
			if !ownerAllowed {
				return false, "project access revoked"
			}
			return true, ""
		},
	}
	h := NewHandlers(deps)
	alice := newTestUser(aliceID, "member")
	bob := newTestUser(bobID, "member")

	// Send accepted outbound delegate message from Alice -> agentA.
	sendA, err := h.SendMessage(ctx, SendInput{
		Caller:    alice,
		AgentID:   agentA.ID,
		Message:   "run tests",
		RequestID: "req-valid-a",
	})
	require.NoError(t, err)

	// Send accepted outbound delegate message from Bob -> agentB.
	sendB, err := h.SendMessage(ctx, SendInput{
		Caller:    bob,
		AgentID:   agentB.ID,
		Message:   "bob task",
		RequestID: "req-valid-b",
	})
	require.NoError(t, err)

	delAlice, err := st.GetPersonalDelegate(ctx, sendA.DelegateID)
	require.NoError(t, err)

	// Persist an inbound agent reply in Alice's DM conversation to test wrong-direction rejection.
	inboundMsgID := uuid.NewString()
	require.NoError(t, st.CreateMessage(ctx, &store.Message{
		ID:             inboundMsgID,
		ProjectID:      agentA.ProjectID,
		ConversationID: sendA.ConversationID,
		Sender:         "agent:" + agentA.Slug,
		SenderID:       agentA.ID,
		Recipient:      "delegate:" + delAlice.ID,
		RecipientID:    delAlice.ID,
		Msg:            "prior reply",
		Type:           messages.TypeInstruction,
		AgentID:        agentA.ID,
		DispatchState:  store.MessageDispatchDispatched,
		CreatedAt:      time.Now().UTC(),
	}))

	// Persist a failed outbound delegate dispatch in Alice's DM conversation.
	failedMsgID := uuid.NewString()
	require.NoError(t, st.CreateMessage(ctx, &store.Message{
		ID:             failedMsgID,
		ProjectID:      agentA.ProjectID,
		ConversationID: sendA.ConversationID,
		Sender:         "delegate:" + delAlice.ID,
		SenderID:       delAlice.ID,
		Recipient:      "agent:" + agentA.Slug,
		RecipientID:    agentA.ID,
		Msg:            "failed send",
		Type:           messages.TypeInstruction,
		AgentID:        agentA.ID,
		DispatchState:  store.MessageDispatchFailed,
		CreatedAt:      time.Now().UTC(),
	}))

	// 1. Empty reply-to is allowed (standalone).
	require.NoError(t, h.ValidateReplyParent(ctx, delAlice, sendA.ConversationID, agentA, ""))
	// 2. Valid parent succeeds.
	require.NoError(t, h.ValidateReplyParent(ctx, delAlice, sendA.ConversationID, agentA, sendA.MessageID))
	// 3. Malformed UUID rejected with ErrInvalidReplyParent.
	assert.ErrorIs(t, h.ValidateReplyParent(ctx, delAlice, sendA.ConversationID, agentA, "not-a-uuid"), ErrInvalidReplyParent)
	// 4. Non-existent UUID rejected fail-closed.
	assert.ErrorIs(t, h.ValidateReplyParent(ctx, delAlice, sendA.ConversationID, agentA, uuid.NewString()), ErrReplyParentForbidden)
	// 5. Mismatched agent (agentB trying to cite agentA's parent).
	assert.ErrorIs(t, h.ValidateReplyParent(ctx, delAlice, sendA.ConversationID, agentB, sendA.MessageID), ErrReplyParentForbidden)
	// 6. Mismatched owner/conversation (agentA citing Bob's dispatch to agentB).
	assert.ErrorIs(t, h.ValidateReplyParent(ctx, delAlice, sendA.ConversationID, agentA, sendB.MessageID), ErrReplyParentForbidden)
	// 7. Mismatched conversation ID.
	assert.ErrorIs(t, h.ValidateReplyParent(ctx, delAlice, uuid.NewString(), agentA, sendA.MessageID), ErrReplyParentForbidden)
	// 8. Wrong direction (agent replying to its own inbound message).
	assert.ErrorIs(t, h.ValidateReplyParent(ctx, delAlice, sendA.ConversationID, agentA, inboundMsgID), ErrReplyParentForbidden)
	// 9. Failed outbound dispatch rejected.
	assert.ErrorIs(t, h.ValidateReplyParent(ctx, delAlice, sendA.ConversationID, agentA, failedMsgID), ErrReplyParentForbidden)
	// 10. Revoked project/owner access rejected.
	ownerAllowed = false
	assert.ErrorIs(t, h.ValidateReplyParent(ctx, delAlice, sendA.ConversationID, agentA, sendA.MessageID), ErrReplyParentForbidden)
}

func TestHandleListReplies_BoundedOption2ParentMetadataAndRevocation(t *testing.T) {
	ctx := context.Background()
	st := newTestDelegateStore(t)

	aliceID := uuid.NewString()
	_, projA, agentA := seedUserProjectAgent(t, st, aliceID, "proj-alpha", "builder-a")
	alice := newTestUser(aliceID, "member")

	callerAllowed := true
	deps := &callerAwareDelegateDeps{
		testDelegateDeps: testDelegateDeps{
			st:           st,
			experimentOn: true,
			allowSend:    true,
			authzFn: func(_ context.Context, _ principal.Identity, _ *store.Agent) (bool, string) {
				return callerAllowed, ""
			},
		},
		caller: alice,
	}
	h := NewHandlers(deps)

	// Dispatch #1 and Dispatch #2 to the same agent.
	disp1, err := h.SendMessage(ctx, SendInput{Caller: alice, AgentID: agentA.ID, Message: "first ask", RequestID: "req-1"})
	require.NoError(t, err)
	disp2, err := h.SendMessage(ctx, SendInput{Caller: alice, AgentID: agentA.ID, Message: "second ask", RequestID: "req-2"})
	require.NoError(t, err)

	// Create an unaccepted (pending) parent message to verify unaccepted parents are omitted.
	unacceptedParentID := uuid.NewString()
	require.NoError(t, st.CreateMessage(ctx, &store.Message{
		ID:             unacceptedParentID,
		ProjectID:      agentA.ProjectID,
		ConversationID: disp1.ConversationID,
		Sender:         "delegate:" + disp1.DelegateID,
		SenderID:       disp1.DelegateID,
		Recipient:      "agent:" + agentA.Slug,
		RecipientID:    agentA.ID,
		Msg:            "still pending",
		Type:           messages.TypeInstruction,
		AgentID:        agentA.ID,
		DispatchState:  store.MessageDispatchPending,
		CreatedAt:      time.Now().UTC(),
	}))

	deliver := func(body, replyTo string) string {
		msgID := uuid.NewString()
		_, err := h.DeliverReply(ctx, DeliverReplyInput{
			DelegateID:     disp1.DelegateID,
			ConversationID: disp1.ConversationID,
			SenderAgent:    agentA,
			Message: &store.Message{
				ID:               msgID,
				ProjectID:        agentA.ProjectID,
				ConversationID:   disp1.ConversationID,
				Sender:           "agent:" + agentA.Slug,
				SenderID:         agentA.ID,
				Recipient:        "delegate:" + disp1.DelegateID,
				RecipientID:      disp1.DelegateID,
				Msg:              body,
				Type:             messages.TypeInstruction,
				AgentID:          agentA.ID,
				DispatchState:    store.MessageDispatchDispatched,
				ReplyToMessageID: replyTo,
				CreatedAt:        time.Now().UTC(),
			},
		})
		require.NoError(t, err)
		return msgID
	}

	// Reversed order + multi-reply + standalone + unaccepted parent.
	repFor2 := deliver("reply to 2 first", disp2.MessageID)
	repFor1a := deliver("reply to 1 part A", disp1.MessageID)
	repFor1b := deliver("reply to 1 part B", disp1.MessageID)
	repStandalone := deliver("standalone reply", "")
	repUnacceptedParent := deliver("reply to unaccepted", unacceptedParentID)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/delegate/replies", nil)
	rec := httptest.NewRecorder()
	h.HandleListReplies(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)

	var resp ListRepliesResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Len(t, resp.Replies, 5)

	byMsgID := make(map[string]PendingReplyView, len(resp.Replies))
	for _, r := range resp.Replies {
		byMsgID[r.MessageID] = r
	}

	// Reversed reply keeps disp2 parent metadata.
	v2 := byMsgID[repFor2]
	assert.Equal(t, disp2.MessageID, v2.ReplyToMessageID)
	assert.Equal(t, projA.Slug, v2.ProjectSlug)
	require.NotNil(t, v2.Parent)
	assert.Equal(t, disp2.MessageID, v2.Parent.MessageID)
	assert.Equal(t, agentA.Slug, v2.Parent.RecipientSlug)
	assert.Equal(t, projA.ID, v2.Parent.ProjectID)
	assert.Equal(t, projA.Slug, v2.Parent.ProjectSlug)
	assert.True(t, v2.Parent.Accepted)
	assert.False(t, v2.Parent.DispatchedAt.IsZero())

	// Multi-reply to disp1 keeps distinct message IDs and same parent metadata.
	assert.Equal(t, disp1.MessageID, byMsgID[repFor1a].ReplyToMessageID)
	assert.Equal(t, disp1.MessageID, byMsgID[repFor1b].ReplyToMessageID)
	require.NotNil(t, byMsgID[repFor1a].Parent)
	require.NotNil(t, byMsgID[repFor1b].Parent)
	assert.Equal(t, disp1.MessageID, byMsgID[repFor1a].Parent.MessageID)
	assert.Equal(t, disp1.MessageID, byMsgID[repFor1b].Parent.MessageID)

	// Standalone reply has no parent linkage.
	assert.Empty(t, byMsgID[repStandalone].ReplyToMessageID)
	assert.Nil(t, byMsgID[repStandalone].Parent)

	// Unaccepted parent is omitted so reply renders standalone.
	assert.Empty(t, byMsgID[repUnacceptedParent].ReplyToMessageID)
	assert.Nil(t, byMsgID[repUnacceptedParent].Parent)

	// Revoked access: GET /api/v1/delegate/replies returns empty list (never exposes revoked content).
	callerAllowed = false
	recRevoked := httptest.NewRecorder()
	h.HandleListReplies(recRevoked, httptest.NewRequest(http.MethodGet, "/api/v1/delegate/replies", nil))
	require.Equal(t, http.StatusOK, recRevoked.Code)
	var respRevoked ListRepliesResponse
	require.NoError(t, json.Unmarshal(recRevoked.Body.Bytes(), &respRevoked))
	assert.Empty(t, respRevoked.Replies)
}
