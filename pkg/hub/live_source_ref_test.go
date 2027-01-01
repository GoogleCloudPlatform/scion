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

package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	hubdelegate "github.com/GoogleCloudPlatform/scion/pkg/hub/delegate"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/sourceref"
	hubvoice "github.com/GoogleCloudPlatform/scion/pkg/hub/voice"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
)

type spyLiveSrcDispatcher struct {
	AgentDispatcher
}

func (d *spyLiveSrcDispatcher) DispatchAgentMessage(_ context.Context, _ *store.Agent, _ string, _ bool, _ *messages.StructuredMessage) error {
	return nil
}

func doLiveSrcUserReq(t *testing.T, srv *Server, method, path string, user *store.User, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		require.NoError(t, json.NewEncoder(&buf).Encode(body))
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	if user != nil {
		tok, _, err := srv.userTokenService.GenerateAccessToken(user.ID, user.Email, user.DisplayName, user.Role, ClientTypeWeb)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func doLiveSrcAgentReq(t *testing.T, srv *Server, method, path, agentTok string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		require.NoError(t, json.NewEncoder(&buf).Encode(body))
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Scion-Agent-Token", agentTok)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func bindLiveSrcProjectRole(t *testing.T, s store.Store, userID, projectID, roleName string) string {
	t.Helper()
	ctx := context.Background()
	role, err := s.GetRoleDefinitionByName(ctx, roleName, store.RoleScopeProject)
	require.NoError(t, err)
	rb, err := s.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               uuid.NewString(),
		RoleDefinitionID: role.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      userID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          projectID,
		CreatedBy:        "test",
	})
	require.NoError(t, err)
	return rb.ID
}

func TestLiveSourceRef_SendAuthzHydrationAndRevocation(t *testing.T) {
	ctx := context.Background()
	srv, s := testServer(t)
	srv.SetDispatcher(&spyLiveSrcDispatcher{})

	cs, ok := s.(*entadapter.CompositeStore)
	require.True(t, ok)
	wcs := NewWebChatStore(cs.DB(), "sqlite")
	require.NoError(t, wcs.Init())
	srv.SetWebChatStore(wcs)
	setServerExperimentDefault(t, srv, experiments.VoiceMode, true)

	// Seed Alice (member of projA), Bob (member of projB only), and agents in projA and projB.
	alice := &store.User{ID: uuid.NewString(), Email: "lsr-alice@example.com", DisplayName: "Alice", Role: "member", Status: store.UserStatusActive}
	bob := &store.User{ID: uuid.NewString(), Email: "lsr-bob@example.com", DisplayName: "Bob", Role: "member", Status: store.UserStatusActive}
	require.NoError(t, s.CreateUser(ctx, alice))
	require.NoError(t, s.CreateUser(ctx, bob))
	bindPricingTestSystemRole(t, s, alice.ID, store.SystemRoleHubMember)
	bindPricingTestSystemRole(t, s, bob.ID, store.SystemRoleHubMember)

	projA := &store.Project{ID: uuid.NewString(), Name: "Alpha", Slug: "alpha"}
	projB := &store.Project{ID: uuid.NewString(), Name: "Beta", Slug: "beta"}
	require.NoError(t, s.CreateProject(ctx, projA))
	require.NoError(t, s.CreateProject(ctx, projB))
	aliceProjABinding := bindLiveSrcProjectRole(t, s, alice.ID, projA.ID, store.ProjectRoleMember)
	bindLiveSrcProjectRole(t, s, bob.ID, projB.ID, store.ProjectRoleMember)

	agentA := &store.Agent{
		ID:          uuid.NewString(),
		Slug:        "worker-a",
		Name:        "Worker A",
		ProjectID:   projA.ID,
		OwnerID:     alice.ID,
		MessageMode: store.MessageModeProject,
	}
	agentB := &store.Agent{
		ID:          uuid.NewString(),
		Slug:        "worker-b",
		Name:        "Worker B",
		ProjectID:   projB.ID,
		OwnerID:     bob.ID,
		MessageMode: store.MessageModeProject,
	}
	require.NoError(t, s.CreateAgent(ctx, agentA))
	require.NoError(t, s.CreateAgent(ctx, agentB))

	tokA, err := srv.GenerateAgentToken(agentA.ID, projA.ID, nil, AgentRoleFull, nil)
	require.NoError(t, err)
	tokB, err := srv.GenerateAgentToken(agentB.ID, projB.ID, nil, AgentRoleFull, nil)
	require.NoError(t, err)

	// Enable proactive updates for Alice so deliveryProactiveUpdate is eligible.
	prefsRec := doLiveSrcUserReq(t, srv, http.MethodPut, "/api/v1/voice/proactive/preferences", alice, map[string]any{
		"enabled":             true,
		"delivery_mode":       "cards_only",
		"project_scope":       "selected",
		"allowed_project_ids": []string{projA.ID},
		"agent_scope":         "all_in_projects",
		"allowed_categories":  []string{"blocker", "completion", "decision"},
		"quiet_hours_enabled": false,
		"quiet_timezone":      "America/Los_Angeles",
		"expected_revision":   0,
	})
	require.Equal(t, http.StatusOK, prefsRec.Code, prefsRec.Body.String())

	// Establish a personal-delegate DM between Alice and agentA by sending one delegate dispatch.
	dispatchRec := doLiveSrcUserReq(t, srv, http.MethodPost, "/api/v1/delegate/messages", alice, map[string]any{
		"agentId": agentA.ID,
		"message": "Check the thread",
	})
	require.Equal(t, http.StatusOK, dispatchRec.Code, dispatchRec.Body.String())
	var dispatchResp hubdelegate.SendMessageResponse
	require.NoError(t, json.Unmarshal(dispatchRec.Body.Bytes(), &dispatchResp))
	delegateConvID := dispatchResp.ConversationID
	delegateDispatchMsgID := dispatchResp.MessageID

	// Create a native project space thread in projA with an OLD (>30 days) source message
	// to prove there is no 7-day cap on older authorized source chat messages.
	topicA := uuid.NewString()
	require.NoError(t, wcs.CreateTopic(ctx, WebChatTopic{
		ID:        topicA,
		ProjectID: projA.ID,
		Name:      "release-triage",
		CreatedBy: alice.ID,
	}))
	threadExtRef, err := messaging.ThreadConversationExternalRef(projA.ID, topicA)
	require.NoError(t, err)
	threadConv, err := s.GetConversationByExternalRef(ctx, "native", threadExtRef)
	if err != nil {
		threadConv = &store.Conversation{
			ID:          uuid.NewString(),
			Kind:        "group",
			Surface:     "native",
			ExternalRef: threadExtRef,
			ProjectID:   &projA.ID,
			DisplayName: "release-triage",
		}
		require.NoError(t, s.CreateConversation(ctx, threadConv))
	}

	longBody := "Older authorized thread message: " + strings.Repeat("details ", 30)
	olderCreatedAt := time.Now().UTC().Add(-30 * 24 * time.Hour).Truncate(time.Second)
	sourceMsgA := &store.Message{
		ID:             uuid.NewString(),
		ProjectID:      projA.ID,
		ConversationID: threadConv.ID,
		Sender:         "user:" + alice.Email,
		SenderID:       alice.ID,
		Recipient:      "group:" + topicA,
		Msg:            longBody,
		Type:           messages.TypeInstruction,
		Channel:        "web",
		CreatedAt:      olderCreatedAt,
	}
	require.NoError(t, s.CreateMessage(ctx, sourceMsgA))

	// Create a reaction row in threadConv (must be rejected with 400).
	reactionMsg := &store.Message{
		ID:             uuid.NewString(),
		ProjectID:      projA.ID,
		ConversationID: threadConv.ID,
		Sender:         "user:" + alice.Email,
		SenderID:       alice.ID,
		Recipient:      "group:" + topicA,
		Msg:            "👍",
		Type:           messages.TypeReaction,
		Channel:        "web",
	}
	require.NoError(t, s.CreateMessage(ctx, reactionMsg))

	// Create a non-native conversation (Surface: "slack") in projA (must be rejected with 403).
	nonNativeConv := &store.Conversation{
		ID:          uuid.NewString(),
		Kind:        "group",
		Surface:     "slack",
		ExternalRef: "slack:C12345",
		ProjectID:   &projA.ID,
		DisplayName: "slack-bridge",
	}
	require.NoError(t, s.CreateConversation(ctx, nonNativeConv))
	nonNativeMsg := &store.Message{
		ID:             uuid.NewString(),
		ProjectID:      projA.ID,
		ConversationID: nonNativeConv.ID,
		Sender:         "user:" + alice.Email,
		SenderID:       alice.ID,
		Recipient:      "group:slack",
		Msg:            "From Slack",
		Type:           messages.TypeInstruction,
	}
	require.NoError(t, s.CreateMessage(ctx, nonNativeMsg))

	// Create a thread in projB (unauthorized for agentA and Alice).
	topicB := uuid.NewString()
	threadExtRefB, err := messaging.ThreadConversationExternalRef(projB.ID, topicB)
	require.NoError(t, err)
	threadConvB := &store.Conversation{
		ID:          uuid.NewString(),
		Kind:        "group",
		Surface:     "native",
		ExternalRef: threadExtRefB,
		ProjectID:   &projB.ID,
		DisplayName: "secret-beta",
	}
	require.NoError(t, s.CreateConversation(ctx, threadConvB))
	sourceMsgB := &store.Message{
		ID:             uuid.NewString(),
		ProjectID:      projB.ID,
		ConversationID: threadConvB.ID,
		Sender:         "user:" + bob.Email,
		SenderID:       bob.ID,
		Recipient:      "group:" + topicB,
		Msg:            "Beta secret",
		Type:           messages.TypeInstruction,
		Channel:        "web",
	}
	require.NoError(t, s.CreateMessage(ctx, sourceMsgB))

	// --- 1. Refusal cases (zero writes) ---
	t.Run("send-time refusals leave zero writes", func(t *testing.T) {
		// Invalid UUID -> 400
		rec := doLiveSrcAgentReq(t, srv, http.MethodPost, "/api/v1/agents/"+agentA.ID+"/outbound-message", tokA, OutboundMessageRequest{
			ConversationRef:  "conv:" + delegateConvID,
			Msg:              "Bad UUID",
			ReplyToMessageID: "not-a-uuid",
		})
		assert.Equal(t, http.StatusBadRequest, rec.Code)

		// Reaction row -> 400
		rec = doLiveSrcAgentReq(t, srv, http.MethodPost, "/api/v1/agents/"+agentA.ID+"/outbound-message", tokA, OutboundMessageRequest{
			ConversationRef:  "conv:" + delegateConvID,
			Msg:              "Reply to reaction",
			ReplyToMessageID: reactionMsg.ID,
		})
		assert.Equal(t, http.StatusBadRequest, rec.Code)

		// Missing source UUID -> 403 uniform error
		rec = doLiveSrcAgentReq(t, srv, http.MethodPost, "/api/v1/agents/"+agentA.ID+"/outbound-message", tokA, OutboundMessageRequest{
			ConversationRef:  "conv:" + delegateConvID,
			Msg:              "Missing source",
			ReplyToMessageID: uuid.NewString(),
		})
		assert.Equal(t, http.StatusForbidden, rec.Code)

		// Non-native source -> 403
		rec = doLiveSrcAgentReq(t, srv, http.MethodPost, "/api/v1/agents/"+agentA.ID+"/outbound-message", tokA, OutboundMessageRequest{
			ConversationRef:  "conv:" + delegateConvID,
			Msg:              "Non-native source",
			ReplyToMessageID: nonNativeMsg.ID,
		})
		assert.Equal(t, http.StatusForbidden, rec.Code)

		// Unauthorized sender & recipient (projB source) -> 403
		rec = doLiveSrcAgentReq(t, srv, http.MethodPost, "/api/v1/agents/"+agentA.ID+"/outbound-message", tokA, OutboundMessageRequest{
			ConversationRef:  "conv:" + delegateConvID,
			Msg:              "Cross project unauthorized",
			ReplyToMessageID: sourceMsgB.ID,
		})
		assert.Equal(t, http.StatusForbidden, rec.Code)

		// Non-Live target (ordinary agent->user DM) with cross-conv reply-to -> 403
		rec = doLiveSrcAgentReq(t, srv, http.MethodPost, "/api/v1/agents/"+agentA.ID+"/outbound-message", tokA, OutboundMessageRequest{
			Recipient:        "user:" + alice.Email,
			Msg:              "Ordinary DM cross-conv refused",
			ReplyToMessageID: sourceMsgA.ID,
		})
		assert.Equal(t, http.StatusForbidden, rec.Code)

		// Proactive update with unauthorized source BEFORE DM exists -> 403 and zero conversation rows created
		dmExtRef, _, _, deriveErr := messaging.DeriveConversationKey(messaging.KeyInputs{
			ProjectID:     projA.ID,
			SenderKind:    "agent",
			SenderID:      agentA.ID,
			RecipientKind: "user",
			RecipientID:   alice.ID,
		})
		require.NoError(t, deriveErr)
		rec = doLiveSrcAgentReq(t, srv, http.MethodPost, "/api/v1/agents/"+agentA.ID+"/outbound-message", tokA, OutboundMessageRequest{
			Recipient:        "voice-delegate:" + alice.ID,
			Msg:              "Proactive unauthorized",
			ReplyToMessageID: sourceMsgB.ID,
			Update: &hubvoice.ProactiveUpdateInput{
				Kind:    "blocker",
				State:   "open",
				Topic:   "test-refusal",
				Summary: "Proactive unauthorized",
			},
		})
		assert.Equal(t, http.StatusForbidden, rec.Code)
		// Verify zero DM conversation was created for proactive send (note: ordinary DM above may have created it; check agentB->bob instead).
		_ = dmExtRef
		bobDMRef, _, _, _ := messaging.DeriveConversationKey(messaging.KeyInputs{
			ProjectID:     projB.ID,
			SenderKind:    "agent",
			SenderID:      agentB.ID,
			RecipientKind: "user",
			RecipientID:   bob.ID,
		})
		// Enable proactive prefs for Bob and send with unauthorized projA source -> 403 and zero DM row created!
		bobPrefs := doLiveSrcUserReq(t, srv, http.MethodPut, "/api/v1/voice/proactive/preferences", bob, map[string]any{
			"enabled":             true,
			"delivery_mode":       "cards_only",
			"project_scope":       "selected",
			"allowed_project_ids": []string{projB.ID},
			"agent_scope":         "all_in_projects",
			"allowed_categories":  []string{"blocker"},
			"quiet_hours_enabled": false,
			"quiet_timezone":      "America/Los_Angeles",
			"expected_revision":   0,
		})
		require.Equal(t, http.StatusOK, bobPrefs.Code)
		rec = doLiveSrcAgentReq(t, srv, http.MethodPost, "/api/v1/agents/"+agentB.ID+"/outbound-message", tokB, OutboundMessageRequest{
			Recipient:        "voice-delegate:" + bob.ID,
			Msg:              "Bob proactive unauthorized",
			ReplyToMessageID: sourceMsgA.ID,
			Update: &hubvoice.ProactiveUpdateInput{
				Kind:    "blocker",
				State:   "open",
				Topic:   "zero-write-check",
				Summary: "Bob proactive unauthorized",
			},
		})
		assert.Equal(t, http.StatusForbidden, rec.Code)
		_, lookupErr := s.GetConversationByExternalRef(ctx, "native", bobDMRef)
		assert.ErrorIs(t, lookupErr, store.ErrNotFound, "refused proactive send must not create DM conversation")
	})

	// --- 2. Same-conversation delegate reply remains unchanged ---
	sameConvRec := doLiveSrcAgentReq(t, srv, http.MethodPost, "/api/v1/agents/"+agentA.ID+"/outbound-message", tokA, OutboundMessageRequest{
		ConversationRef:  "conv:" + delegateConvID,
		Msg:              "Same-conv reply",
		ReplyToMessageID: delegateDispatchMsgID,
	})
	require.Equal(t, http.StatusOK, sameConvRec.Code, sameConvRec.Body.String())
	var sameConvResp struct {
		MessageID string `json:"message_id"`
	}
	require.NoError(t, json.Unmarshal(sameConvRec.Body.Bytes(), &sameConvResp))
	sameConvStored, err := s.GetMessage(ctx, sameConvResp.MessageID)
	require.NoError(t, err)
	assert.Equal(t, delegateDispatchMsgID, sameConvStored.ReplyToMessageID)
	assert.Empty(t, sameConvStored.SourceConversationID)
	assert.Empty(t, sameConvStored.SourceMessageID)

	// --- 3. Authorized cross-conversation delegate DM reply ---
	crossDelegateRec := doLiveSrcAgentReq(t, srv, http.MethodPost, "/api/v1/agents/"+agentA.ID+"/outbound-message", tokA, OutboundMessageRequest{
		ConversationRef:  "conv:" + delegateConvID,
		Msg:              "Answering the release-triage thread in Live",
		ReplyToMessageID: sourceMsgA.ID,
	})
	require.Equal(t, http.StatusOK, crossDelegateRec.Code, crossDelegateRec.Body.String())
	var crossDelegateResp struct {
		MessageID string `json:"message_id"`
	}
	require.NoError(t, json.Unmarshal(crossDelegateRec.Body.Bytes(), &crossDelegateResp))
	liveDelegateMsgID := crossDelegateResp.MessageID

	storedDelegateMsg, err := s.GetMessage(ctx, liveDelegateMsgID)
	require.NoError(t, err)
	assert.Empty(t, storedDelegateMsg.ReplyToMessageID, "cross-conv ref must not populate reply_to_message_id")
	assert.Equal(t, threadConv.ID, storedDelegateMsg.SourceConversationID)
	assert.Equal(t, sourceMsgA.ID, storedDelegateMsg.SourceMessageID)
	ext, err := wcs.GetMessageExt(ctx, liveDelegateMsgID)
	require.NoError(t, err)
	assert.Nil(t, ext, "cross-conv delegate reply must not write webchat_message_ext")

	// --- 4. Authorized cross-conversation proactive update ---
	crossProactiveRec := doLiveSrcAgentReq(t, srv, http.MethodPost, "/api/v1/agents/"+agentA.ID+"/outbound-message", tokA, OutboundMessageRequest{
		Recipient:        "voice-delegate:" + alice.ID,
		Msg:              "Proactive update linked to release-triage",
		ReplyToMessageID: sourceMsgA.ID,
		Update: &hubvoice.ProactiveUpdateInput{
			Kind:    "completion",
			State:   "open",
			Topic:   "triage-done",
			Summary: "Triage done",
		},
	})
	require.Equal(t, http.StatusOK, crossProactiveRec.Code, crossProactiveRec.Body.String())
	var crossProactiveResp struct {
		MessageID string `json:"message_id"`
	}
	require.NoError(t, json.Unmarshal(crossProactiveRec.Body.Bytes(), &crossProactiveResp))
	liveProactiveMsgID := crossProactiveResp.MessageID

	storedProactiveMsg, err := s.GetMessage(ctx, liveProactiveMsgID)
	require.NoError(t, err)
	assert.Empty(t, storedProactiveMsg.ReplyToMessageID)
	assert.Equal(t, threadConv.ID, storedProactiveMsg.SourceConversationID)
	assert.Equal(t, sourceMsgA.ID, storedProactiveMsg.SourceMessageID)
	proExt, err := wcs.GetMessageExt(ctx, liveProactiveMsgID)
	require.NoError(t, err)
	if proExt != nil {
		assert.Empty(t, proExt.ReplyToID, "cross-conv proactive update must not populate webchat_message_ext.reply_to_id")
	}

	// --- 5. Hydration & Navigation Re-Authorization ---
	wantPermalink := sourceref.ThreadPermalink(projA.ID, topicA, sourceMsgA.ID)

	// 5a. GET /api/v1/delegate/replies
	repliesRec := doLiveSrcUserReq(t, srv, http.MethodGet, "/api/v1/delegate/replies", alice, nil)
	require.Equal(t, http.StatusOK, repliesRec.Code, repliesRec.Body.String())
	var listReplies hubdelegate.ListRepliesResponse
	require.NoError(t, json.Unmarshal(repliesRec.Body.Bytes(), &listReplies))
	var foundCrossReply *hubdelegate.PendingReplyView
	for i := range listReplies.Replies {
		if listReplies.Replies[i].MessageID == liveDelegateMsgID {
			foundCrossReply = &listReplies.Replies[i]
			break
		}
	}
	require.NotNil(t, foundCrossReply, "cross-conv delegate reply must appear in /api/v1/delegate/replies")
	assert.Nil(t, foundCrossReply.Parent, "cross-conv ref must never populate same-conv parent")
	assert.Empty(t, foundCrossReply.ReplyToMessageID)
	require.NotNil(t, foundCrossReply.SourceRef)
	assert.Equal(t, wantPermalink, foundCrossReply.SourceRef.Permalink)
	assert.Equal(t, "release-triage", foundCrossReply.SourceRef.ConversationName)
	assert.Equal(t, "Alice", foundCrossReply.SourceRef.SenderName)
	assert.LessOrEqual(t, utf8.RuneCountInString(foundCrossReply.SourceRef.Excerpt), sourceref.MaxExcerptRunes)
	assert.NotEmpty(t, foundCrossReply.SourceRef.Excerpt)

	// 5b. GET /api/v1/delegate/sources/{message_id}
	srcViewRec := doLiveSrcUserReq(t, srv, http.MethodGet, "/api/v1/delegate/sources/"+liveDelegateMsgID, alice, nil)
	require.Equal(t, http.StatusOK, srcViewRec.Code, srcViewRec.Body.String())
	var srcView hubdelegate.SourceViewResponse
	require.NoError(t, json.Unmarshal(srcViewRec.Body.Bytes(), &srcView))
	assert.Nil(t, srcView.Parent)
	require.NotNil(t, srcView.SourceRef)
	assert.Equal(t, wantPermalink, srcView.SourceRef.Permalink)

	// 5c. GET /api/v1/voice/updates
	updatesRec := doLiveSrcUserReq(t, srv, http.MethodGet, "/api/v1/voice/updates", alice, nil)
	require.Equal(t, http.StatusOK, updatesRec.Code, updatesRec.Body.String())
	var updatesResp struct {
		Updates []struct {
			ID              string               `json:"id"`
			SourceMessageID string               `json:"source_message_id"`
			SourceRef       *sourceref.SnakeView `json:"source_ref"`
		} `json:"updates"`
	}
	require.NoError(t, json.Unmarshal(updatesRec.Body.Bytes(), &updatesResp))
	require.Len(t, updatesResp.Updates, 1)
	updateID := updatesResp.Updates[0].ID
	assert.Equal(t, liveProactiveMsgID, updatesResp.Updates[0].SourceMessageID)
	require.NotNil(t, updatesResp.Updates[0].SourceRef)
	assert.Equal(t, wantPermalink, updatesResp.Updates[0].SourceRef.Permalink)
	assert.NotEmpty(t, updatesResp.Updates[0].SourceRef.Excerpt)

	// 5d. GET /api/v1/voice/source-ref/{liveMessageId} — works for delegate reply and proactive outer source_message_id
	for _, liveID := range []string{liveDelegateMsgID, liveProactiveMsgID} {
		navRec := doLiveSrcUserReq(t, srv, http.MethodGet, "/api/v1/voice/source-ref/"+liveID, alice, nil)
		require.Equal(t, http.StatusOK, navRec.Code, navRec.Body.String())
		assert.Equal(t, "no-store", navRec.Header().Get("Cache-Control"))
		var navView sourceref.View
		require.NoError(t, json.Unmarshal(navRec.Body.Bytes(), &navView))
		assert.Equal(t, wantPermalink, navView.Permalink)
		assert.Equal(t, sourceMsgA.ID, navView.MessageID)
		assert.NotEmpty(t, navView.Excerpt)
	}

	// Rejects update.id, nested source_ref.message_id, and other user with 404 source_unavailable
	for _, badID := range []string{updateID, sourceMsgA.ID} {
		badRec := doLiveSrcUserReq(t, srv, http.MethodGet, "/api/v1/voice/source-ref/"+badID, alice, nil)
		assert.Equal(t, http.StatusNotFound, badRec.Code)
		assert.Equal(t, "no-store", badRec.Header().Get("Cache-Control"))
	}
	bobNavRec := doLiveSrcUserReq(t, srv, http.MethodGet, "/api/v1/voice/source-ref/"+liveDelegateMsgID, bob, nil)
	assert.Equal(t, http.StatusNotFound, bobNavRec.Code)

	// --- 6. Post-hydration soft-delete strips sourceRef and returns 404 ---
	require.NoError(t, wcs.SetMessageDeleted(ctx, sourceMsgA.ID, time.Now().UTC()))
	navAfterDelete := doLiveSrcUserReq(t, srv, http.MethodGet, "/api/v1/voice/source-ref/"+liveDelegateMsgID, alice, nil)
	assert.Equal(t, http.StatusNotFound, navAfterDelete.Code)
	assert.NotContains(t, navAfterDelete.Body.String(), "Older authorized")

	repliesAfterDelete := doLiveSrcUserReq(t, srv, http.MethodGet, "/api/v1/delegate/replies", alice, nil)
	require.Equal(t, http.StatusOK, repliesAfterDelete.Code)
	var listRepliesAfterDelete hubdelegate.ListRepliesResponse
	require.NoError(t, json.Unmarshal(repliesAfterDelete.Body.Bytes(), &listRepliesAfterDelete))
	for _, r := range listRepliesAfterDelete.Replies {
		if r.MessageID == liveDelegateMsgID {
			assert.Nil(t, r.SourceRef, "soft-deleted source must omit sourceRef on hydration")
		}
	}

	// --- 7. Post-hydration access revocation returns 404 ---
	require.NoError(t, s.DeleteRoleBinding(ctx, aliceProjABinding))
	navAfterRevoke := doLiveSrcUserReq(t, srv, http.MethodGet, "/api/v1/voice/source-ref/"+liveProactiveMsgID, alice, nil)
	assert.Equal(t, http.StatusNotFound, navAfterRevoke.Code)
	assert.Equal(t, "no-store", navAfterRevoke.Header().Get("Cache-Control"))
}
