//go:build !no_sqlite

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

package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMessageDeliveryStatus_AuthzAndExperiment(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	projectID := setupBrokerTestProject(t, s)
	senderUser := &store.User{ID: api.NewUUID(), Email: "sender@example.com", DisplayName: "Sender", Role: store.UserRoleMember, Status: "active"}
	readerUser := &store.User{ID: api.NewUUID(), Email: "reader@example.com", DisplayName: "Reader", Role: store.UserRoleMember, Status: "active"}
	otherUser := &store.User{ID: api.NewUUID(), Email: "other@example.com", DisplayName: "Other", Role: store.UserRoleMember, Status: "active"}
	for _, u := range []*store.User{senderUser, readerUser, otherUser} {
		require.NoError(t, s.CreateUser(ctx, u))
	}

	// Grant readerUser membership in projectID so they can read group conversations in it.
	projGroup, err := s.GetGroupBySlug(ctx, "project:"+projectID+":members")
	if err == nil && projGroup != nil {
		require.NoError(t, s.AddGroupMember(ctx, &store.GroupMember{
			GroupID:    projGroup.ID,
			MemberType: store.GroupMemberTypeUser,
			MemberID:   readerUser.ID,
			Role:       store.GroupMemberRoleMember,
		}))
	}

	senderAgent := setupBrokerTestAgent(t, s, projectID, "sender-agent", "running")
	recipAgent := setupBrokerTestAgent(t, s, projectID, "recip-agent", "running")
	otherAgent := setupBrokerTestAgent(t, s, projectID, "other-agent", "running")

	// Create a group conversation in projectID so readerUser has conversation read access.
	groupConv := &store.Conversation{
		ID:        api.NewUUID(),
		Kind:      "group",
		ProjectID: &projectID,
		Title:     "delivery-test-group",
		CreatedBy: senderUser.ID,
		CreatedAt: time.Now().UTC(),
		UpdatedAt: time.Now().UTC(),
	}
	require.NoError(t, s.CreateConversation(ctx, groupConv))

	// Message 1: sent by senderUser to recipAgent in groupConv.
	msgUserSentID := api.NewUUID()
	require.NoError(t, s.CreateMessage(ctx, &store.Message{
		ID:             msgUserSentID,
		ProjectID:      projectID,
		ConversationID: groupConv.ID,
		Sender:         "user:" + senderUser.Email,
		SenderID:       senderUser.ID,
		Recipient:      "agent:" + recipAgent.Slug,
		RecipientID:    recipAgent.ID,
		Msg:            "secret body must not appear in delivery projection",
		Type:           messages.TypeInstruction,
		AgentID:        recipAgent.ID,
		CreatedAt:      time.Now().UTC(),
		DispatchState:  store.MessageDispatchDispatched,
	}))
	won, err := s.MarkMessageDelivered(ctx, msgUserSentID, `{"outcome":"delivered","stage":"confirm","verified":true,"verify":"hook:prompt-submit","attempts":1}`)
	require.NoError(t, err)
	require.True(t, won)

	// Message 2: sent by senderAgent to recipAgent (no group conversation).
	msgAgentSentID := api.NewUUID()
	require.NoError(t, s.CreateMessage(ctx, &store.Message{
		ID:            msgAgentSentID,
		ProjectID:     projectID,
		Sender:        "agent:" + senderAgent.Slug,
		SenderID:      senderAgent.ID,
		Recipient:     "agent:" + recipAgent.Slug,
		RecipientID:   recipAgent.ID,
		Msg:           "agent-to-agent secret body",
		Type:          messages.TypeInstruction,
		AgentID:       recipAgent.ID,
		CreatedAt:     time.Now().UTC(),
		DispatchState: store.MessageDispatchDispatched,
	}))

	doReqAsUser := func(u *store.User, msgID string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/messages/"+msgID+"/delivery", nil)
		req = req.WithContext(contextWithIdentity(req.Context(), NewAuthenticatedUser(u.ID, u.Email, u.DisplayName, u.Role, "jwt")))
		rr := httptest.NewRecorder()
		srv.handleMessageRoutes(rr, req)
		return rr
	}

	doReqAsAgent := func(a *store.Agent, msgID string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/messages/"+msgID+"/delivery", nil)
		req = req.WithContext(contextWithIdentity(req.Context(), &testAgentIdentity{
			id:        a.ID,
			projectID: a.ProjectID,
			scopes:    []AgentTokenScope{ScopeAgentStatusUpdate},
		}))
		rr := httptest.NewRecorder()
		srv.handleMessageRoutes(rr, req)
		return rr
	}

	// 1. Experiment disabled (default) -> 404 even for the sender.
	rr := doReqAsUser(senderUser, msgUserSentID)
	assert.Equal(t, http.StatusNotFound, rr.Code, "endpoint must return 404 when experiment is off")

	// Enable experiment.
	setExperimentOverrides(t, srv, map[string]bool{experiments.MessageDeliveryStatus: true})

	// 2. User sender -> 200 with body-free projection.
	rr = doReqAsUser(senderUser, msgUserSentID)
	require.Equal(t, http.StatusOK, rr.Code, "body: %s", rr.Body.String())
	assert.NotContains(t, rr.Body.String(), "secret body", "delivery endpoint must be body-free")
	var got messageDeliveryStatusResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &got))
	assert.Equal(t, msgUserSentID, got.ID)
	assert.Equal(t, groupConv.ID, got.ConversationID)
	assert.Equal(t, recipAgent.ID, got.RecipientID)
	assert.Equal(t, "agent", got.RecipientKind)
	assert.Equal(t, store.DeliveryStatusDelivered, got.DeliveryStatus)
	assert.Equal(t, store.MessageDispatchDelivered, got.DispatchState)
	require.NotNil(t, got.Verified)
	assert.True(t, *got.Verified)
	assert.NotNil(t, got.DeliveredAt)
	assert.False(t, got.Held)

	// 3. Agent sender -> 200 (agent tokens allowed).
	rr = doReqAsAgent(senderAgent, msgAgentSentID)
	require.Equal(t, http.StatusOK, rr.Code, "body: %s", rr.Body.String())
	assert.NotContains(t, rr.Body.String(), "agent-to-agent secret body")

	// 4. Recipient agent -> 200.
	rr = doReqAsAgent(recipAgent, msgUserSentID)
	assert.Equal(t, http.StatusOK, rr.Code)

	// 5. Group conversation reader (project member, neither sender nor recipient) -> 200.
	if projGroup != nil {
		rr = doReqAsUser(readerUser, msgUserSentID)
		assert.Equal(t, http.StatusOK, rr.Code, "conversation reader should be authorized")
	}

	// 6. Unrelated user -> 404 (not 403).
	rr = doReqAsUser(otherUser, msgUserSentID)
	assert.Equal(t, http.StatusNotFound, rr.Code)

	// 7. Unrelated agent -> 404 (not 403).
	rr = doReqAsAgent(otherAgent, msgAgentSentID)
	assert.Equal(t, http.StatusNotFound, rr.Code)

	// 8. Missing message ID -> 404.
	rr = doReqAsUser(senderUser, api.NewUUID())
	assert.Equal(t, http.StatusNotFound, rr.Code)
}

func TestBrokerMessageDeliveryOutcomeMapping_AndUnknownFields(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	projectID := setupBrokerTestProject(t, s)
	target := setupBrokerTestAgent(t, s, projectID, "outcome-target", "running")

	makeMsg := func(state string) string {
		id := api.NewUUID()
		require.NoError(t, s.CreateMessage(ctx, &store.Message{
			ID:            id,
			ProjectID:     projectID,
			Sender:        "user:alice@example.com",
			SenderID:      api.NewUUID(),
			Recipient:     "agent:" + target.Slug,
			RecipientID:   target.ID,
			Msg:           "hello",
			Type:          messages.TypeInstruction,
			AgentID:       target.ID,
			CreatedAt:     time.Now().UTC(),
			DispatchState: state,
		}))
		return id
	}

	postRaw := func(rawBody string) (*httptest.ResponseRecorder, messageDeliveryFailuresResponse) {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/runtime-brokers/"+target.RuntimeBrokerID+"/message-failures", bytes.NewBufferString(rawBody))
		req = req.WithContext(contextWithBrokerIdentity(req.Context(), &testBrokerIdentity{brokerID: target.RuntimeBrokerID}))
		rr := httptest.NewRecorder()
		srv.handleBrokerMessageFailures(rr, req, target.RuntimeBrokerID)
		var resp messageDeliveryFailuresResponse
		_ = json.Unmarshal(rr.Body.Bytes(), &resp)
		return rr, resp
	}

	t.Run("delivered with verified outcome and unknown fields ignored (open question 6.4)", func(t *testing.T) {
		id := makeMsg(store.MessageDispatchDispatched)
		raw := `{"failures":[],"deliveries":[{"messageId":"` + id + `","agentId":"` + target.ID + `","outcome":"delivered","stage":"confirm","verified":true,"verify":"hook:prompt-submit","attempts":1,"futureField":"ignored","extraNested":{"a":1}}]}`
		rr, resp := postRaw(raw)
		require.Equal(t, http.StatusOK, rr.Code, "body: %s", rr.Body.String())
		assert.Equal(t, 1, resp.Delivered)

		got, err := s.GetMessage(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, store.MessageDispatchDelivered, got.DispatchState)
		assert.Equal(t, store.DeliveryStatusDelivered, got.DeliveryStatus)
		require.NotNil(t, got.DeliveredAt)
		require.NotNil(t, got.DeliveryOutcome)
		require.NotNil(t, got.DeliveryOutcome.Verified)
		assert.True(t, *got.DeliveryOutcome.Verified)
		assert.Equal(t, "hook:prompt-submit", got.DeliveryOutcome.Verify)
	})

	t.Run("unconfirmed outcome transitions to partial without delivered_at", func(t *testing.T) {
		id := makeMsg(store.MessageDispatchDispatched)
		raw := `{"failures":[],"deliveries":[{"messageId":"` + id + `","agentId":"` + target.ID + `","outcome":"unconfirmed","stage":"confirm","verified":false,"attempts":2}]}`
		rr, resp := postRaw(raw)
		require.Equal(t, http.StatusOK, rr.Code)
		assert.Equal(t, 1, resp.Delivered)

		got, err := s.GetMessage(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, store.MessageDispatchPartial, got.DispatchState)
		assert.Equal(t, store.DeliveryStatusUnconfirmed, got.DeliveryStatus)
		assert.Nil(t, got.DeliveredAt)
		require.NotNil(t, got.DeliveryOutcome)
		assert.Equal(t, 2, got.DeliveryOutcome.Attempts)
	})

	t.Run("not_ready_timeout holds row in awaiting_session", func(t *testing.T) {
		id := makeMsg(store.MessageDispatchDispatched)
		raw := `{"failures":[{"messageId":"` + id + `","agentId":"` + target.ID + `","code":"awaiting_session","reason":"not_ready"}]}`
		rr, resp := postRaw(raw)
		require.Equal(t, http.StatusOK, rr.Code)
		assert.Equal(t, 1, resp.Held)

		got, err := s.GetMessage(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, store.MessageDispatchAwaitingSession, got.DispatchState)
		assert.Equal(t, store.DeliveryStatusAccepted, got.DeliveryStatus)
		require.NotNil(t, got.DeliveryOutcome)
		assert.Equal(t, "not_ready", got.DeliveryOutcome.Outcome)
	})
}
