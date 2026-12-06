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

	projA := api.NewUUID()
	projB := api.NewUUID()
	require.NoError(t, s.CreateProject(ctx, &store.Project{ID: projA, Name: "Delivery A", Slug: "delivery-a-" + projA[:8]}))
	require.NoError(t, s.CreateProject(ctx, &store.Project{ID: projB, Name: "Delivery B", Slug: "delivery-b-" + projB[:8]}))

	senderID := api.NewUUID()
	createTestUserWithProjectRole(t, s, senderID, "sender@example.com", projA, store.ProjectRoleOwner)
	createTestUserWithProjectRole(t, s, senderID, "sender@example.com", projB, store.ProjectRoleOwner)
	ensureHubMembership(ctx, s, senderID)
	senderUser, err := s.GetUser(ctx, senderID)
	require.NoError(t, err)

	readerID := api.NewUUID()
	createTestUserWithProjectRole(t, s, readerID, "reader@example.com", projA, store.ProjectRoleMember)
	createTestUserWithProjectRole(t, s, readerID, "reader@example.com", projB, store.ProjectRoleMember)
	ensureHubMembership(ctx, s, readerID)
	readerUser, err := s.GetUser(ctx, readerID)
	require.NoError(t, err)

	otherID := api.NewUUID()
	createTestUserWithProjectRole(t, s, otherID, "other@example.com", projB, store.ProjectRoleMember)
	ensureHubMembership(ctx, s, otherID)
	otherUser, err := s.GetUser(ctx, otherID)
	require.NoError(t, err)

	senderAgent := setupBrokerTestAgent(t, s, projA, "sender-agent", "running")
	recipAgent := setupBrokerTestAgent(t, s, projA, "recip-agent", "running")
	otherAgent := setupBrokerTestAgent(t, s, projB, "other-agent", "running")

	// Group conversation in projA: readerUser is a project member (neither sender nor recipient).
	groupConv := &store.Conversation{
		ID:             api.NewUUID(),
		Kind:           "group",
		Surface:        "native",
		ProjectID:      &projA,
		DisplayName:    "delivery-test-group",
		DriftState:     "active",
		CreatedAt:      time.Now().UTC(),
		LastActivityAt: time.Now().UTC(),
	}
	require.NoError(t, s.CreateConversation(ctx, groupConv))

	// Direct conversation between senderUser and recipAgent (DM party check).
	dmKey, err := messages.DMConversationKey("user", senderUser.ID, "agent", recipAgent.ID)
	require.NoError(t, err)
	dmConv := &store.Conversation{
		ID:             api.NewUUID(),
		Kind:           "direct",
		Surface:        "native",
		ExternalRef:    dmKey,
		DisplayName:    "dm-sender-recip",
		DriftState:     "active",
		CreatedAt:      time.Now().UTC(),
		LastActivityAt: time.Now().UTC(),
	}
	require.NoError(t, s.CreateConversation(ctx, dmConv))

	// Message 1: sent by senderUser to recipAgent in groupConv.
	msgUserSentID := api.NewUUID()
	require.NoError(t, s.CreateMessage(ctx, &store.Message{
		ID:             msgUserSentID,
		ProjectID:      projA,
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
		ProjectID:     projA,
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

	// Message 3: third-party system row inside senderUser <-> recipAgent DM conversation.
	msgDMThirdPartyID := api.NewUUID()
	require.NoError(t, s.CreateMessage(ctx, &store.Message{
		ID:             msgDMThirdPartyID,
		ProjectID:      projA,
		ConversationID: dmConv.ID,
		Sender:         "system:scheduler",
		SenderID:       "",
		Recipient:      "agent:" + recipAgent.Slug,
		RecipientID:    recipAgent.ID,
		Msg:            "dm scheduled notice",
		Type:           messages.TypeInstruction,
		AgentID:        recipAgent.ID,
		CreatedAt:      time.Now().UTC(),
		DispatchState:  store.MessageDispatchDispatched,
	}))

	callWithBearer := func(bearer, msgID string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/messages/"+msgID+"/delivery", nil)
		req.Header.Set("Authorization", "Bearer "+bearer)
		rr := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rr, req)
		return rr
	}

	callAsAgent := func(a *store.Agent, msgID string) *httptest.ResponseRecorder {
		tok, ac, err := srv.agentTokenService.SignAgentToken(AgentTokenGrant{
			AgentID:   a.ID,
			ProjectID: a.ProjectID,
			Scopes:    []AgentTokenScope{ScopeAgentStatusUpdate},
		}, "")
		require.NoError(t, err)
		require.NoError(t, s.CreateAgentCredential(ctx, ac))
		return callWithBearer(tok, msgID)
	}

	// 1. Experiment disabled (default) -> 404 even for the sender (through full mux).
	rr := doRequestAsUser(t, srv, senderUser, http.MethodGet, "/api/v1/messages/"+msgUserSentID+"/delivery", nil)
	assert.Equal(t, http.StatusNotFound, rr.Code, "endpoint must return 404 when experiment is off")

	// Enable experiment.
	setExperimentOverrides(t, srv, map[string]bool{experiments.MessageDeliveryStatus: true})

	// 2. User sender via session -> 200 with body-free projection.
	rr = doRequestAsUser(t, srv, senderUser, http.MethodGet, "/api/v1/messages/"+msgUserSentID+"/delivery", nil)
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

	// 3. Agent sender via real agent JWT -> 200 (agent tokens allowed through full mux).
	rr = callAsAgent(senderAgent, msgAgentSentID)
	require.Equal(t, http.StatusOK, rr.Code, "body: %s", rr.Body.String())
	assert.NotContains(t, rr.Body.String(), "agent-to-agent secret body")

	// 4. Recipient agent via real agent JWT -> 200.
	rr = callAsAgent(recipAgent, msgUserSentID)
	assert.Equal(t, http.StatusOK, rr.Code)

	// 5. Real group conversation reader (project member, neither sender nor recipient) -> 200 (unconditional).
	rr = doRequestAsUser(t, srv, readerUser, http.MethodGet, "/api/v1/messages/"+msgUserSentID+"/delivery", nil)
	assert.Equal(t, http.StatusOK, rr.Code, "conversation reader must be authorized; body: %s", rr.Body.String())

	// 6. DM party reading a third-party message in their DM conversation -> 200.
	rr = doRequestAsUser(t, srv, senderUser, http.MethodGet, "/api/v1/messages/"+msgDMThirdPartyID+"/delivery", nil)
	assert.Equal(t, http.StatusOK, rr.Code, "DM party must be authorized; body: %s", rr.Body.String())

	// 7. Scoped UATs (through full mux):
	//    a) project:read-only token for sender -> 404 (missing inbox:read)
	projReadOnlyKey := mintHubConfigToken(t, srv, senderUser.ID, hubBoundary(), "project:read")
	rr = callWithBearer(projReadOnlyKey, msgUserSentID)
	assert.Equal(t, http.StatusNotFound, rr.Code, "project:read-only token must get 404")

	//    b) project-boundary inbox:read token for another project (projB) -> 404
	otherProjInboxKey := mintHubConfigToken(t, srv, senderUser.ID, projectBoundary(projB), "inbox:read")
	rr = callWithBearer(otherProjInboxKey, msgUserSentID)
	assert.Equal(t, http.StatusNotFound, rr.Code, "inbox:read token bounded to another project must get 404")

	//    c) inbox:read token for projA -> 200
	projAInboxKey := mintHubConfigToken(t, srv, senderUser.ID, projectBoundary(projA), "inbox:read")
	rr = callWithBearer(projAInboxKey, msgUserSentID)
	assert.Equal(t, http.StatusOK, rr.Code, "inbox:read token for matching project must get 200; body: %s", rr.Body.String())

	//    d) non-participant conversation reader with inbox:read token bounded to another project (projB) -> 404
	readerOtherProjKey := mintHubConfigToken(t, srv, readerUser.ID, projectBoundary(projB), "inbox:read")
	rr = callWithBearer(readerOtherProjKey, msgUserSentID)
	assert.Equal(t, http.StatusNotFound, rr.Code, "non-participant reader with wrong-project inbox:read token must get 404")

	// 8. Unrelated user -> 404 (not 403).
	rr = doRequestAsUser(t, srv, otherUser, http.MethodGet, "/api/v1/messages/"+msgUserSentID+"/delivery", nil)
	assert.Equal(t, http.StatusNotFound, rr.Code)

	// 9. Unrelated agent -> 404 (not 403).
	rr = callAsAgent(otherAgent, msgAgentSentID)
	assert.Equal(t, http.StatusNotFound, rr.Code)

	// 10. Missing message ID -> 404.
	rr = doRequestAsUser(t, srv, senderUser, http.MethodGet, "/api/v1/messages/"+api.NewUUID()+"/delivery", nil)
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
		req = req.WithContext(contextWithBrokerIdentity(req.Context(), NewBrokerIdentity(target.RuntimeBrokerID)))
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

	t.Run("not_ready hold refused fails row with human-readable reason", func(t *testing.T) {
		// A row already in partial cannot be held by HoldMessageAwaitingSession
		// (only pending|dispatched are holdable), so it falls through to
		// FailUndeliveredMessage and must get a human-readable reason instead
		// of the bare wire token "not_ready".
		id := makeMsg(store.MessageDispatchPartial)
		raw := `{"failures":[{"messageId":"` + id + `","agentId":"` + target.ID + `","code":"awaiting_session","reason":"not_ready"}]}`
		rr, resp := postRaw(raw)
		require.Equal(t, http.StatusOK, rr.Code)
		assert.Equal(t, 1, resp.Marked)

		got, err := s.GetMessage(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, store.MessageDispatchFailed, got.DispatchState)
		require.NotNil(t, got.DispatchFailureReason)
		assert.Equal(t, "agent harness did not become ready", *got.DispatchFailureReason)
	})

	t.Run("unknown delivery outcome is ignored", func(t *testing.T) {
		id := makeMsg(store.MessageDispatchDispatched)
		raw := `{"failures":[],"deliveries":[{"messageId":"` + id + `","agentId":"` + target.ID + `","outcome":"not_ready_timeout","stage":"ready","verified":false,"attempts":1}]}`
		rr, resp := postRaw(raw)
		require.Equal(t, http.StatusOK, rr.Code)
		assert.Equal(t, 0, resp.Delivered)

		got, err := s.GetMessage(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, store.MessageDispatchDispatched, got.DispatchState)
		assert.Nil(t, got.DeliveredAt)
	})
}

func TestMessageDeliveryStatus_DeferredAndNotApplicable(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	projID := api.NewUUID()
	require.NoError(t, s.CreateProject(ctx, &store.Project{ID: projID, Name: "Deferred Delivery", Slug: "def-del-" + projID[:8]}))

	senderID := api.NewUUID()
	createTestUserWithProjectRole(t, s, senderID, "sender-def@example.com", projID, store.ProjectRoleOwner)
	ensureHubMembership(ctx, s, senderID)
	senderUser, err := s.GetUser(ctx, senderID)
	require.NoError(t, err)

	recipAgent := setupBrokerTestAgent(t, s, projID, "reinc-agent", "running")
	setExperimentOverrides(t, srv, map[string]bool{experiments.MessageDeliveryStatus: true})

	for _, tc := range []struct {
		name          string
		msgType       string
		dispatchState string
		wantStatus    string
	}{
		{
			name:          "deferred",
			msgType:       messages.TypeInstruction,
			dispatchState: store.MessageDispatchDeferred,
			wantStatus:    store.DeliveryStatusDeferred,
		},
		{
			name:          "not_applicable",
			msgType:       messages.TypeDecisionResponse,
			dispatchState: store.MessageDispatchNotApplicable,
			wantStatus:    store.DeliveryStatusNotApplicable,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msgID := api.NewUUID()
			require.NoError(t, s.CreateMessage(ctx, &store.Message{
				ID:            msgID,
				ProjectID:     projID,
				Sender:        "user:" + senderUser.Email,
				SenderID:      senderUser.ID,
				Recipient:     "agent:" + recipAgent.Slug,
				RecipientID:   recipAgent.ID,
				Msg:           "body-" + tc.name,
				Type:          tc.msgType,
				AgentID:       recipAgent.ID,
				CreatedAt:     time.Now().UTC(),
				DispatchState: tc.dispatchState,
			}))

			// Store GetMessage derives deliveryStatus directly.
			stored, err := s.GetMessage(ctx, msgID)
			require.NoError(t, err)
			assert.Equal(t, tc.wantStatus, stored.DeliveryStatus)

			// GET /api/v1/messages/{id}/delivery returns the derived deliveryStatus.
			rr := doRequestAsUser(t, srv, senderUser, http.MethodGet, "/api/v1/messages/"+msgID+"/delivery", nil)
			require.Equal(t, http.StatusOK, rr.Code, "body: %s", rr.Body.String())
			var got messageDeliveryStatusResponse
			require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &got))
			assert.Equal(t, tc.wantStatus, got.DeliveryStatus)
			assert.Equal(t, tc.dispatchState, got.DispatchState)
			assert.False(t, got.Held)
		})
	}
}
