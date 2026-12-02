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
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func setChatReactionsExperiment(t *testing.T, srv *Server, enabled bool) {
	t.Helper()
	fake := newFakeHubSettingStore()
	fake.seed("experiments", json.RawMessage(fmt.Sprintf(`{"overrides":{%q:%t}}`, experiments.ChatReactions, enabled)))
	ops := NewOperationalSettings(fake, emptyKoanf(), emptyKoanf())
	_, err := ops.Refresh(context.Background())
	require.NoError(t, err)
	srv.SetOperationalSettings(ops)
}

type reactionTestFixture struct {
	srv      *Server
	s        store.Store
	wcs      WebChatStore
	db       *sql.DB
	alice    *store.User // project owner (has project.chat_post)
	bob      *store.User // outsider initially
	viewer   *store.User // read-only project member (project.read, no project.chat_post)
	project  *store.Project
	topicID  string
	conv     *store.Conversation
	targetID string
}

func setupReactionTest(t *testing.T) *reactionTestFixture {
	t.Helper()
	ctx := context.Background()
	srv, s, alice, bob, project := setupDemoPolicyTest(t)

	type dbProvider interface {
		DB() *sql.DB
	}
	p, ok := s.(dbProvider)
	require.True(t, ok)
	wcs := NewWebChatStore(p.DB(), "sqlite")
	require.NoError(t, wcs.Init())
	srv.SetWebChatStore(wcs)

	// Create a read-only member (built-in project-viewer role: project.read only, no project.chat_post).
	viewer := &store.User{
		ID:          api.NewUUID(),
		Email:       "viewer@test.com",
		DisplayName: "Read Only Viewer",
		Role:        store.UserRoleMember,
		Status:      "active",
		Created:     time.Now().UTC(),
	}
	require.NoError(t, s.CreateUser(ctx, viewer))
	viewerRole, err := s.GetRoleDefinitionByName(ctx, store.ProjectRoleViewer, store.RoleScopeProject)
	require.NoError(t, err)
	_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: viewerRole.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      viewer.ID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          project.ID,
		CreatedBy:        "test",
	})
	require.NoError(t, err)

	// Create a native group conversation linked to a live webchat_topic.
	topicID := api.NewUUID()
	convID := api.NewUUID()
	baseTime := time.Date(2026, 11, 15, 10, 0, 0, 0, time.UTC)
	extRef, err := messaging.ThreadConversationExternalRef(project.ID, topicID)
	require.NoError(t, err)
	conv := &store.Conversation{
		ID:             convID,
		ProjectID:      &project.ID,
		Kind:           "group",
		Surface:        "native",
		ExternalRef:    extRef,
		DisplayName:    "general",
		LastActivityAt: baseTime,
	}
	require.NoError(t, s.CreateConversation(ctx, conv))
	require.NoError(t, wcs.CreateTopic(ctx, WebChatTopic{
		ID:             topicID,
		ProjectID:      project.ID,
		Name:           "general",
		ConversationID: convID,
		CreatedBy:      alice.ID,
		CreatedAt:      baseTime,
		LastActivityAt: baseTime,
	}))

	target := &store.Message{
		ID:             api.NewUUID(),
		ProjectID:      project.ID,
		Sender:         "user:" + alice.Email,
		SenderID:       alice.ID,
		Recipient:      "thread:" + topicID,
		Msg:            "Plan: migrate the reactions subsystem cleanly across SQLite and Postgres.",
		Type:           messages.TypeChat,
		DispatchState:  store.MessageDispatchNoRecipient,
		Channel:        "web",
		ConversationID: convID,
		CreatedAt:      baseTime,
	}
	require.NoError(t, s.CreateMessage(ctx, target))
	require.NoError(t, wcs.TouchTopicActivity(ctx, topicID, target.ID))

	return &reactionTestFixture{
		srv:      srv,
		s:        s,
		wcs:      wcs,
		db:       p.DB(),
		alice:    alice,
		bob:      bob,
		viewer:   viewer,
		project:  project,
		topicID:  topicID,
		conv:     conv,
		targetID: target.ID,
	}
}

func TestChatReactions_AddRemoveIdempotentAndEnrichment(t *testing.T) {
	ctx := context.Background()
	f := setupReactionTest(t)

	// Make bob a project member with chat_post so two humans can react.
	memberRole, err := f.s.GetRoleDefinitionByName(ctx, store.ProjectRoleMember, store.RoleScopeProject)
	require.NoError(t, err)
	_, err = f.s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: memberRole.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      f.bob.ID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          f.project.ID,
		CreatedBy:        "test",
	})
	require.NoError(t, err)

	putPath := func(emoji string) string {
		return "/api/v1/conversations/" + f.conv.ID + "/messages/" + f.targetID + "/reactions/" + url.PathEscape(emoji)
	}

	// 1. Experiment OFF -> 404 experiment_disabled, no enrichment, no rows minted.
	setChatReactionsExperiment(t, f.srv, false)
	rec := doRequestAsUser(t, f.srv, f.alice, http.MethodPut, putPath("👍"), nil)
	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Contains(t, rec.Body.String(), "experiment_disabled")

	rec = doRequestAsUser(t, f.srv, f.alice, http.MethodDelete, putPath("+1"), nil)
	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Contains(t, rec.Body.String(), "experiment_disabled")

	// Enable web.chat_reactions.
	setChatReactionsExperiment(t, f.srv, true)

	// Record baseline activity & topic last_message_id before reacting.
	convBefore, err := f.s.GetConversation(ctx, f.conv.ID)
	require.NoError(t, err)
	topicBefore, err := f.wcs.GetTopic(ctx, f.topicID)
	require.NoError(t, err)

	// 2. Alice adds 👍 using glyph.
	rec = doRequestAsUser(t, f.srv, f.alice, http.MethodPut, putPath("👍"), nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var addResp reactionChangeResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &addResp))
	assert.True(t, addResp.Changed)
	assert.NotEmpty(t, addResp.HistoryMessageID)
	assert.Equal(t, int64(1), addResp.Reactions.Rev)
	assert.NotNil(t, addResp.Pushed)
	assert.Empty(t, addResp.Pushed)
	require.Len(t, addResp.Reactions.Items, 1)
	assert.Equal(t, "👍", addResp.Reactions.Items[0].Emoji)
	assert.Equal(t, "+1", addResp.Reactions.Items[0].Name)
	assert.Equal(t, 1, addResp.Reactions.Items[0].Count)
	assert.True(t, addResp.Reactions.Items[0].Mine)
	assert.Equal(t, "Alice", addResp.Reactions.Items[0].Actors[0].Name)

	// 3. Idempotent PUT by Alice using shortcode "+1" -> changed=false, rev=1, no history row.
	rec = doRequestAsUser(t, f.srv, f.alice, http.MethodPut, putPath("+1"), nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var dupResp reactionChangeResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &dupResp))
	assert.False(t, dupResp.Changed)
	assert.Empty(t, dupResp.HistoryMessageID)
	assert.Equal(t, int64(1), dupResp.Reactions.Rev)

	// 4. Bob adds 👍 using shortcode "+1" and 👀 using "eyes".
	rec = doRequestAsUser(t, f.srv, f.bob, http.MethodPut, putPath("+1"), nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var bobAdd reactionChangeResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &bobAdd))
	assert.True(t, bobAdd.Changed)
	assert.Equal(t, int64(2), bobAdd.Reactions.Rev)
	assert.Equal(t, 2, bobAdd.Reactions.Items[0].Count)
	assert.True(t, bobAdd.Reactions.Items[0].Mine)

	rec = doRequestAsUser(t, f.srv, f.bob, http.MethodPut, putPath("eyes"), nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// 5. Verify last_activity_at and topic last_message_id are unchanged (§9 AC5).
	convAfter, err := f.s.GetConversation(ctx, f.conv.ID)
	require.NoError(t, err)
	assert.True(t, convAfter.LastActivityAt.Equal(convBefore.LastActivityAt), "last_activity_at must not change")
	topicAfter, err := f.wcs.GetTopic(ctx, f.topicID)
	require.NoError(t, err)
	assert.Equal(t, topicBefore.LastMessageID, topicAfter.LastMessageID, "topic last_message_id must not change")

	// 6. Canonical list route includes TypeReaction history rows + reactionEvent AND target reactions.
	rec = doRequestAsUser(t, f.srv, f.alice, http.MethodGet, "/api/v1/conversations/"+f.conv.ID+"/messages", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var convList store.ListResult[store.Message]
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &convList))
	// 1 original + 3 effective reaction adds = 4 messages.
	require.Len(t, convList.Items, 4)
	var sawTarget, sawHistory bool
	for _, m := range convList.Items {
		if m.ID == f.targetID {
			sawTarget = true
			require.NotNil(t, m.Reactions)
			assert.Equal(t, int64(3), m.Reactions.Rev)
			require.Len(t, m.Reactions.Items, 2)
			assert.Equal(t, "👍", m.Reactions.Items[0].Emoji)
			assert.Equal(t, 2, m.Reactions.Items[0].Count)
			assert.True(t, m.Reactions.Items[0].Mine)
			assert.Equal(t, "👀", m.Reactions.Items[1].Emoji)
			assert.False(t, m.Reactions.Items[1].Mine)
		}
		if m.ID == addResp.HistoryMessageID {
			sawHistory = true
			assert.Equal(t, messages.TypeReaction, m.Type)
			require.NotNil(t, m.ReactionEvent)
			assert.Equal(t, "add", m.ReactionEvent.Op)
			assert.Equal(t, "👍", m.ReactionEvent.Emoji)
			assert.Equal(t, "+1", m.ReactionEvent.Name)
			assert.Equal(t, f.targetID, m.ReactionEvent.TargetMessageID)
			assert.Equal(t, "user:"+f.alice.Email, m.ReactionEvent.TargetSender)
			assert.Contains(t, m.ReactionEvent.TargetExcerpt, "Plan: migrate")
		}
	}
	assert.True(t, sawTarget)
	assert.True(t, sawHistory)

	// 7. Canonical single-message get enriches reactionEvent.
	rec = doRequestAsUser(t, f.srv, f.alice, http.MethodGet, "/api/v1/conversations/"+f.conv.ID+"/messages/"+addResp.HistoryMessageID, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var singleMsg store.Message
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &singleMsg))
	require.NotNil(t, singleMsg.ReactionEvent)
	assert.Equal(t, f.targetID, singleMsg.ReactionEvent.TargetMessageID)

	// 8. Web chat history EXCLUDES TypeReaction rows, includes reactions on target,
	// and exposes "react" in _capabilities for poster vs omits for read-only viewer.
	rec = doRequestAsUser(t, f.srv, f.alice, http.MethodGet, "/api/v1/chat/conversations/"+f.topicID+"/messages", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var webHist chatHistoryResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &webHist))
	require.Len(t, webHist.Messages, 1, "web history must exclude TypeReaction rows")
	assert.Equal(t, f.targetID, webHist.Messages[0].ID)
	require.NotNil(t, webHist.Messages[0].Reactions)
	assert.Equal(t, int64(3), webHist.Messages[0].Reactions.Rev)
	require.NotNil(t, webHist.Capabilities)
	assert.True(t, webHist.Capabilities.Can(ChatActionReact))

	rec = doRequestAsUser(t, f.srv, f.viewer, http.MethodGet, "/api/v1/chat/conversations/"+f.topicID+"/messages", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var viewerHist chatHistoryResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &viewerHist))
	require.NotNil(t, viewerHist.Capabilities)
	assert.False(t, viewerHist.Capabilities.Can(ChatActionReact))
	assert.Equal(t, ChatReasonReadOnly, viewerHist.Capabilities.Reason)

	// 9. Alice removes 👍 -> changed=true, rev=4, op=remove history row minted;
	// second DELETE is idempotent no-op with rev still 4.
	rec = doRequestAsUser(t, f.srv, f.alice, http.MethodDelete, putPath("+1"), nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var remResp reactionChangeResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &remResp))
	assert.True(t, remResp.Changed)
	assert.NotEmpty(t, remResp.HistoryMessageID)
	assert.Equal(t, int64(4), remResp.Reactions.Rev)
	assert.Equal(t, 1, remResp.Reactions.Items[0].Count)
	assert.False(t, remResp.Reactions.Items[0].Mine)

	rec = doRequestAsUser(t, f.srv, f.alice, http.MethodDelete, putPath("+1"), nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var remDup reactionChangeResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &remDup))
	assert.False(t, remDup.Changed)
	assert.Empty(t, remDup.HistoryMessageID)
	assert.Equal(t, int64(4), remDup.Reactions.Rev)

	// 9b. Hub-minted reaction history rows cannot be edited or soft-deleted
	// through the chat edit/delete routes; ordinary messages by the same user
	// remain editable (positive control).
	histBefore, err := f.s.GetMessage(ctx, addResp.HistoryMessageID)
	require.NoError(t, err)
	rec = doRequestAsUser(t, f.srv, f.alice, http.MethodPut,
		"/api/v1/chat/conversations/"+f.topicID+"/messages/"+addResp.HistoryMessageID,
		map[string]string{"content": "forged approval text"})
	assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "invalid_target")

	rec = doRequestAsUser(t, f.srv, f.alice, http.MethodDelete,
		"/api/v1/chat/conversations/"+f.topicID+"/messages/"+addResp.HistoryMessageID, nil)
	assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "invalid_target")

	histAfter, err := f.s.GetMessage(ctx, addResp.HistoryMessageID)
	require.NoError(t, err)
	assert.Equal(t, histBefore.Msg, histAfter.Msg, "reaction history row body must remain unchanged")
	histExt, err := f.wcs.GetMessageExt(ctx, addResp.HistoryMessageID)
	require.NoError(t, err)
	assert.True(t, histExt == nil || histExt.DeletedAt == nil, "reaction history row must not be soft-deleted")

	// Positive control: Alice can still edit her ordinary message.
	rec = doRequestAsUser(t, f.srv, f.alice, http.MethodPut,
		"/api/v1/chat/conversations/"+f.topicID+"/messages/"+f.targetID,
		map[string]string{"content": "Plan: migrate the reactions subsystem cleanly across SQLite and Postgres (updated)."})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// 9c. Removing the last remaining reactions on a message keeps reactions
	// non-nil with {rev, items: []} on both canonical and web history reads so
	// clients can clear stale chips, while a never-reacted message omits it.
	unreacted := &store.Message{
		ID:             api.NewUUID(),
		ProjectID:      f.project.ID,
		Sender:         "user:" + f.alice.Email,
		SenderID:       f.alice.ID,
		Recipient:      "thread:" + f.topicID,
		Msg:            "never reacted",
		Type:           messages.TypeChat,
		DispatchState:  store.MessageDispatchNoRecipient,
		Channel:        "web",
		ConversationID: f.conv.ID,
		CreatedAt:      time.Now().UTC(),
	}
	require.NoError(t, f.s.CreateMessage(ctx, unreacted))

	rec = doRequestAsUser(t, f.srv, f.bob, http.MethodDelete, putPath("+1"), nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	rec = doRequestAsUser(t, f.srv, f.bob, http.MethodDelete, putPath("eyes"), nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	rec = doRequestAsUser(t, f.srv, f.alice, http.MethodGet, "/api/v1/conversations/"+f.conv.ID+"/messages/"+f.targetID, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var clearedTarget store.Message
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &clearedTarget))
	require.NotNil(t, clearedTarget.Reactions, "cleared target must still carry rev and empty items")
	assert.Equal(t, int64(6), clearedTarget.Reactions.Rev)
	assert.Empty(t, clearedTarget.Reactions.Items)

	rec = doRequestAsUser(t, f.srv, f.alice, http.MethodGet, "/api/v1/chat/conversations/"+f.topicID+"/messages", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var histCleared chatHistoryResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &histCleared))
	for _, m := range histCleared.Messages {
		if m.ID == f.targetID {
			require.NotNil(t, m.Reactions)
			assert.Equal(t, int64(6), m.Reactions.Rev)
			assert.Empty(t, m.Reactions.Items)
		}
		if m.ID == unreacted.ID {
			assert.Nil(t, m.Reactions, "never-reacted message must omit reactions")
		}
	}

	// Re-add one reaction before testing soft-delete clearing + rev bump.
	rec = doRequestAsUser(t, f.srv, f.bob, http.MethodPut, putPath("eyes"), nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// 10. Soft-delete clears current reactions atomically and bumps rev,
	// while preserving history rows and omitting deleted target excerpt on subsequent reads.
	rec = doRequestAsUser(t, f.srv, f.alice, http.MethodDelete, "/api/v1/chat/conversations/"+f.topicID+"/messages/"+f.targetID, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	detail, err := messageReactionStoreFrom(f.wcs).GetMessageReactionDetail(ctx, f.targetID, "user", f.alice.ID)
	require.NoError(t, err)
	assert.Empty(t, detail.Items)
	assert.Equal(t, int64(8), detail.Rev)

	rec = doRequestAsUser(t, f.srv, f.alice, http.MethodGet, "/api/v1/conversations/"+f.conv.ID+"/messages/"+addResp.HistoryMessageID, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var afterDelHist store.Message
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &afterDelHist))
	require.NotNil(t, afterDelHist.ReactionEvent)
	assert.Empty(t, afterDelHist.ReactionEvent.TargetExcerpt, "deleted target excerpt must not leak")
	assert.Empty(t, afterDelHist.ReactionEvent.TargetSender)

	// 11. Turning experiment off omits reactions and reactionEvent on reads.
	setChatReactionsExperiment(t, f.srv, false)
	rec = doRequestAsUser(t, f.srv, f.alice, http.MethodGet, "/api/v1/conversations/"+f.conv.ID+"/messages/"+addResp.HistoryMessageID, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var offMsg store.Message
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &offMsg))
	assert.Nil(t, offMsg.Reactions)
	assert.Nil(t, offMsg.ReactionEvent)
}

func TestChatReactions_AuthzAndErrors(t *testing.T) {
	ctx := context.Background()
	f := setupReactionTest(t)
	setChatReactionsExperiment(t, f.srv, true)

	reactPath := func(convID, msgID, emoji string) string {
		return "/api/v1/conversations/" + convID + "/messages/" + msgID + "/reactions/" + url.PathEscape(emoji)
	}

	// 1. Read-only member -> 403 with reason "read_only" (both PUT and DELETE).
	for _, method := range []string{http.MethodPut, http.MethodDelete} {
		rec := doRequestAsUser(t, f.srv, f.viewer, method, reactPath(f.conv.ID, f.targetID, "+1"), nil)
		assert.Equal(t, http.StatusForbidden, rec.Code, "%s: %s", method, rec.Body.String())
		assert.Equal(t, ChatReasonReadOnly, postDeniedReason(t, rec.Body.Bytes()), method)
	}

	// 2. Outsider (unreadable conversation) -> 404 Message not found (both PUT and DELETE).
	for _, method := range []string{http.MethodPut, http.MethodDelete} {
		rec := doRequestAsUser(t, f.srv, f.bob, method, reactPath(f.conv.ID, f.targetID, "+1"), nil)
		assert.Equal(t, http.StatusNotFound, rec.Code, "%s: %s", method, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "Message not found", method)
	}

	// 3. Nonexistent message -> 404 Message not found (even with invalid emoji).
	rec := doRequestAsUser(t, f.srv, f.alice, http.MethodPut, reactPath(f.conv.ID, api.NewUUID(), "+1"), nil)
	assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "Message not found")
	rec = doRequestAsUser(t, f.srv, f.alice, http.MethodPut, reactPath(f.conv.ID, api.NewUUID(), "🔥"), nil)
	assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "Message not found")

	// 4. Non-allowlisted emoji -> 400 invalid_emoji.
	for _, bad := range []string{"🔥", ":heart:", "not-an-emoji"} {
		rec = doRequestAsUser(t, f.srv, f.alice, http.MethodPut, reactPath(f.conv.ID, f.targetID, bad), nil)
		assert.Equal(t, http.StatusBadRequest, rec.Code, "emoji %q: %s", bad, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "invalid_emoji")
	}

	// 5. Reaction row as target -> 400 invalid_target.
	rec = doRequestAsUser(t, f.srv, f.alice, http.MethodPut, reactPath(f.conv.ID, f.targetID, "+1"), nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var addResp reactionChangeResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &addResp))
	rec = doRequestAsUser(t, f.srv, f.alice, http.MethodPut, reactPath(f.conv.ID, addResp.HistoryMessageID, "eyes"), nil)
	assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "invalid_target")

	// 6. Non-native surface -> 409 unsupported_surface.
	extConv := &store.Conversation{
		ID:          api.NewUUID(),
		ProjectID:   &f.project.ID,
		Kind:        "group",
		Surface:     "discord",
		ExternalRef: "discord-123",
	}
	require.NoError(t, f.s.CreateConversation(ctx, extConv))
	extMsg := &store.Message{
		ID:             api.NewUUID(),
		ProjectID:      f.project.ID,
		Sender:         "user:" + f.alice.Email,
		SenderID:       f.alice.ID,
		Recipient:      "thread:discord-123",
		Msg:            "external",
		Type:           messages.TypeChat,
		DispatchState:  store.MessageDispatchNoRecipient,
		Channel:        "discord",
		ConversationID: extConv.ID,
	}
	require.NoError(t, f.s.CreateMessage(ctx, extMsg))
	// Nonexistent message in a non-native conversation collapses to 404 before 409.
	rec = doRequestAsUser(t, f.srv, f.alice, http.MethodPut, reactPath(extConv.ID, api.NewUUID(), "+1"), nil)
	assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "Message not found")

	rec = doRequestAsUser(t, f.srv, f.alice, http.MethodPut, reactPath(extConv.ID, extMsg.ID, "+1"), nil)
	assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "unsupported_surface")

	// 7. Agent caller -> 403 Forbidden (both PUT and DELETE; P1a is human-only).
	agent := &store.Agent{
		ID:        api.NewUUID(),
		Slug:      "react-bot",
		Name:      "React Bot",
		ProjectID: f.project.ID,
		OwnerID:   f.alice.ID,
	}
	require.NoError(t, f.s.CreateAgent(ctx, agent))
	agentTok, err := f.srv.GenerateAgentToken(agent.ID, agent.ProjectID, nil, AgentRoleBaseline, nil)
	require.NoError(t, err)
	for _, method := range []string{http.MethodPut, http.MethodDelete} {
		agentReq := httptest.NewRequest(method, reactPath(f.conv.ID, f.targetID, "rocket"), nil)
		agentReq.Header.Set("Authorization", "Bearer "+agentTok)
		rec = httptest.NewRecorder()
		f.srv.Handler().ServeHTTP(rec, agentReq)
		assert.Equal(t, http.StatusForbidden, rec.Code, "%s: %s", method, rec.Body.String())
	}

	// 8. Scoped UATs: inbox:write on matching project succeeds; missing inbox:write or wrong project -> 403.
	otherProj := &store.Project{ID: api.NewUUID(), Name: "Other", Slug: "other-" + api.NewUUID()[:8]}
	require.NoError(t, f.s.CreateProject(ctx, otherProj))
	memberRole, err := f.s.GetRoleDefinitionByName(ctx, store.ProjectRoleMember, store.RoleScopeProject)
	require.NoError(t, err)
	_, err = f.s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: memberRole.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      f.alice.ID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          otherProj.ID,
		CreatedBy:        "test",
	})
	require.NoError(t, err)
	doAsUAT := func(method, projID string, scopes []string, emoji string) *httptest.ResponseRecorder {
		tok := mintHubConfigToken(t, f.srv, f.alice.ID, projectBoundary(projID), scopes...)
		req := httptest.NewRequest(method, reactPath(f.conv.ID, f.targetID, emoji), nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		w := httptest.NewRecorder()
		f.srv.Handler().ServeHTTP(w, req)
		return w
	}
	assert.Equal(t, http.StatusForbidden, doAsUAT(http.MethodPut, f.project.ID, []string{"inbox:read", "project:read"}, "rocket").Code)
	assert.Equal(t, http.StatusForbidden, doAsUAT(http.MethodDelete, f.project.ID, []string{"inbox:read", "project:read"}, "rocket").Code)
	assert.Equal(t, http.StatusForbidden, doAsUAT(http.MethodPut, otherProj.ID, []string{"inbox:write", "project:read"}, "rocket").Code)
	assert.Equal(t, http.StatusForbidden, doAsUAT(http.MethodDelete, otherProj.ID, []string{"inbox:write", "project:read"}, "rocket").Code)
	assert.Equal(t, http.StatusOK, doAsUAT(http.MethodPut, f.project.ID, []string{"inbox:write", "project:read"}, "rocket").Code)
	assert.Equal(t, http.StatusOK, doAsUAT(http.MethodDelete, f.project.ID, []string{"inbox:write", "project:read"}, "rocket").Code)

	// 9. Native DM: canonical participant succeeds; non-participant -> 404 Message not found (PUT and DELETE).
	dmKey, err := messages.DMConversationKey("user", f.alice.ID, "user", f.bob.ID)
	require.NoError(t, err)
	dmConv := &store.Conversation{
		ID:          api.NewUUID(),
		Kind:        "direct",
		Surface:     "native",
		ExternalRef: dmKey,
	}
	require.NoError(t, f.s.CreateConversation(ctx, dmConv))
	dmMsg := &store.Message{
		ID:             api.NewUUID(),
		ProjectID:      "00000000-0000-0000-0000-000000000000",
		Sender:         "user:" + f.alice.Email,
		SenderID:       f.alice.ID,
		Recipient:      dmKey,
		Msg:            "hi bob",
		Type:           messages.TypeChat,
		DispatchState:  store.MessageDispatchNoRecipient,
		Channel:        "web",
		ConversationID: dmConv.ID,
	}
	require.NoError(t, f.s.CreateMessage(ctx, dmMsg))
	rec = doRequestAsUser(t, f.srv, f.bob, http.MethodPut, reactPath(dmConv.ID, dmMsg.ID, "heart"), nil)
	assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	for _, method := range []string{http.MethodPut, http.MethodDelete} {
		rec = doRequestAsUser(t, f.srv, f.viewer, method, reactPath(dmConv.ID, dmMsg.ID, "heart"), nil)
		assert.Equal(t, http.StatusNotFound, rec.Code, "%s: %s", method, rec.Body.String())
		assert.True(t, strings.Contains(rec.Body.String(), "Message not found"), method)
	}

	// 10. Deleted message -> 404 Message not found.
	require.NoError(t, f.wcs.SetMessageDeleted(ctx, f.targetID, time.Now().UTC()))
	rec = doRequestAsUser(t, f.srv, f.alice, http.MethodPut, reactPath(f.conv.ID, f.targetID, "tada"), nil)
	assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "Message not found")

	// 11. Deleted conversation -> 404 Message not found.
	require.NoError(t, f.s.DeleteConversation(ctx, dmConv.ID))
	rec = doRequestAsUser(t, f.srv, f.alice, http.MethodPut, reactPath(dmConv.ID, dmMsg.ID, "tada"), nil)
	assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "Message not found")
}

// TestChatReactions_ExclusionPinning pins that hub-minted reaction rows newer
// than the last real message never become a DM's latest message, never flip a
// DM to unread, are never targeted by DM or thread mark-unread, and never
// distort recentThreadPosters.
func TestChatReactions_ExclusionPinning(t *testing.T) {
	ctx := context.Background()
	f := setupReactionTest(t)
	// Use timestamps strictly newer than f.targetID (created at time.Now().UTC()).
	base := time.Now().UTC().Add(time.Minute).Truncate(time.Second)

	// --- DM setup: dmV1 -> dmV2 -> dmRx (newest) ---
	dmKey, err := messages.DMConversationKey("user", f.alice.ID, "user", f.bob.ID)
	require.NoError(t, err)
	dmConv := &store.Conversation{
		ID:             api.NewUUID(),
		Kind:           "direct",
		Surface:        "native",
		ExternalRef:    dmKey,
		DriftState:     "active",
		LastActivityAt: base,
		CreatedAt:      base,
	}
	require.NoError(t, f.s.CreateConversation(ctx, dmConv))
	require.NoError(t, f.wcs.UpsertDM(ctx, WebChatDM{
		ConversationKey: dmKey,
		ParticipantID:   f.alice.ID,
		PeerID:          f.bob.ID,
		PeerKind:        "user",
	}))

	dmV1 := &store.Message{
		ID: api.NewUUID(), ProjectID: "00000000-0000-0000-0000-000000000000",
		Sender: "user:" + f.alice.Email, SenderID: f.alice.ID,
		Recipient: "user:" + f.bob.Email, RecipientID: f.bob.ID,
		Msg: "dm first", Type: messages.TypeChat, Channel: "web",
		ThreadID: dmKey, ConversationID: dmConv.ID,
		DispatchState: store.MessageDispatchDispatched, CreatedAt: base,
	}
	dmV2 := &store.Message{
		ID: api.NewUUID(), ProjectID: "00000000-0000-0000-0000-000000000000",
		Sender: "user:" + f.bob.Email, SenderID: f.bob.ID,
		Recipient: "user:" + f.alice.Email, RecipientID: f.alice.ID,
		Msg: "dm second", Type: messages.TypeChat, Channel: "web",
		ThreadID: dmKey, ConversationID: dmConv.ID,
		DispatchState: store.MessageDispatchDispatched, CreatedAt: base.Add(time.Second),
	}
	dmRx := &store.Message{
		ID: api.NewUUID(), ProjectID: "00000000-0000-0000-0000-000000000000",
		Sender: "user:" + f.bob.Email, SenderID: f.bob.ID,
		Recipient: "conversation:" + dmConv.ID,
		Msg:       "Bob reacted 👍 (+1)", Type: messages.TypeReaction, Channel: "web",
		ThreadID: dmKey, ConversationID: dmConv.ID,
		DispatchState: store.MessageDispatchNoRecipient, SkipConversationActivity: true,
		CreatedAt: base.Add(2 * time.Second),
	}
	for _, m := range []*store.Message{dmV1, dmV2, dmRx} {
		require.NoError(t, f.s.CreateMessage(ctx, m))
	}

	// Start read at dmV2 (the newest real message).
	require.NoError(t, f.wcs.SetReadState(ctx, f.alice.ID, dmKey, dmV2.ID))

	// DM list must report LastMessageID == dmV2 (not dmRx) and HasUnread == false.
	dmsRec := doRequestAsUser(t, f.srv, f.alice, http.MethodGet, "/api/v1/chat/dms", nil)
	require.Equal(t, http.StatusOK, dmsRec.Code, dmsRec.Body.String())
	var dmsBefore chatDMListResponse
	require.NoError(t, json.Unmarshal(dmsRec.Body.Bytes(), &dmsBefore))
	var dmEntry *chatDMEntry
	for i := range dmsBefore.DMs {
		if dmsBefore.DMs[i].ConversationKey == dmKey {
			dmEntry = &dmsBefore.DMs[i]
			break
		}
	}
	require.NotNil(t, dmEntry, "DM must appear in DM list")
	assert.Equal(t, dmV2.ID, dmEntry.LastMessageID, "DM list must exclude reaction row newer than dmV2")
	assert.False(t, dmEntry.HasUnread, "reaction row newer than dmV2 must not make DM unread")

	// Mark-unread on DM must set watermark to dmV1 (predecessor of dmV2, not dmV2).
	unreadDMRec := doRequestAsUser(t, f.srv, f.alice, http.MethodPost, "/api/v1/chat/conversations/"+url.PathEscape(dmKey)+"/unread", nil)
	require.Equal(t, http.StatusOK, unreadDMRec.Code, unreadDMRec.Body.String())
	dmRS, err := f.wcs.GetReadState(ctx, f.alice.ID, dmKey)
	require.NoError(t, err)
	require.NotNil(t, dmRS)
	assert.Equal(t, dmV1.ID, dmRS.LastReadMessageID, "DM mark-unread must exclude newer reaction row")

	// DM list now reports HasUnread == true.
	dmsAfterRec := doRequestAsUser(t, f.srv, f.alice, http.MethodGet, "/api/v1/chat/dms", nil)
	require.Equal(t, http.StatusOK, dmsAfterRec.Code)
	var dmsAfter chatDMListResponse
	require.NoError(t, json.Unmarshal(dmsAfterRec.Body.Bytes(), &dmsAfter))
	for i := range dmsAfter.DMs {
		if dmsAfter.DMs[i].ConversationKey == dmKey {
			assert.True(t, dmsAfter.DMs[i].HasUnread)
		}
	}

	// --- Thread setup: f.targetID (alice) -> threadAgentMsg (agent) -> threadRx (newest, human reaction) ---
	threadAgentMsg := &store.Message{
		ID: api.NewUUID(), ProjectID: f.project.ID,
		Sender: "agent:planner", SenderID: api.NewUUID(),
		Recipient: "thread:" + f.topicID, Msg: "Here is the plan",
		Type: messages.TypeChat, Channel: "web",
		ThreadID: f.topicID, ConversationID: f.conv.ID,
		DispatchState: store.MessageDispatchNoRecipient,
		CreatedAt:     base.Add(10 * time.Second),
	}
	threadRx := &store.Message{
		ID: api.NewUUID(), ProjectID: f.project.ID,
		Sender: "user:" + f.viewer.Email, SenderID: f.viewer.ID,
		Recipient: "conversation:" + f.conv.ID, Msg: "Viewer reacted 👍 (+1)",
		Type: messages.TypeReaction, Channel: "web",
		ThreadID: f.topicID, ConversationID: f.conv.ID,
		DispatchState: store.MessageDispatchNoRecipient, SkipConversationActivity: true,
		CreatedAt: base.Add(11 * time.Second),
	}
	require.NoError(t, f.s.CreateMessage(ctx, threadAgentMsg))
	require.NoError(t, f.s.CreateMessage(ctx, threadRx))

	// Thread mark-unread must set watermark to f.targetID (predecessor of threadAgentMsg, ignoring threadRx).
	require.NoError(t, f.wcs.SetReadState(ctx, f.alice.ID, f.topicID, threadAgentMsg.ID))
	unreadThreadRec := doRequestAsUser(t, f.srv, f.alice, http.MethodPost, "/api/v1/chat/conversations/"+f.topicID+"/unread", nil)
	require.Equal(t, http.StatusOK, unreadThreadRec.Code, unreadThreadRec.Body.String())
	threadRS, err := f.wcs.GetReadState(ctx, f.alice.ID, f.topicID)
	require.NoError(t, err)
	require.NotNil(t, threadRS)
	assert.Equal(t, f.targetID, threadRS.LastReadMessageID, "thread mark-unread must exclude newer reaction row")

	// Unmentioned-note scan (recentThreadPosters): threadRx is a human-authored
	// reaction row newer than threadAgentMsg, so without exclusion agentLast
	// would flip to false and viewer would appear in humans. With exclusion,
	// agentLast stays true and agentSlug is "planner".
	agentSlug, humans, agentLast, err := f.srv.recentThreadPosters(ctx, f.topicID, f.alice.ID)
	require.NoError(t, err)
	assert.Equal(t, "planner", agentSlug)
	assert.True(t, agentLast, "newer reaction row from another human must not defeat agentLast")
	assert.NotContains(t, humans, f.viewer.ID, "reaction row author must not be counted as a human thread poster")
}

func TestReactionsSSE_RoutingChangedSoftDeleteAndNoReactionRowEvents(t *testing.T) {
	ctx := context.Background()
	f := setupReactionTest(t)
	setChatReactionsExperiment(t, f.srv, true)

	reactPath := func(convID, msgID, emoji string) string {
		return fmt.Sprintf("/api/v1/conversations/%s/messages/%s/reactions/%s", convID, msgID, url.PathEscape(emoji))
	}

	pub := NewChannelEventPublisher()
	t.Cleanup(pub.Close)
	f.srv.SetEventPublisher(pub)

	allCh, unsubAll := pub.Subscribe(">")
	defer unsubAll()

	drainEvents := func() []Event {
		var out []Event
		timeout := time.After(80 * time.Millisecond)
		for {
			select {
			case ev := <-allCh:
				out = append(out, ev)
			case <-timeout:
				return out
			}
		}
	}

	assertNoForbiddenSubjects := func(t *testing.T, evs []Event) {
		t.Helper()
		for _, ev := range evs {
			assert.NotContains(t, ev.Subject, ".inbox", "reaction must never publish to user inbox: %s", ev.Subject)
			assert.False(t, strings.HasSuffix(ev.Subject, ".chat.message"),
				"reaction history row must not publish chat.message: %s", ev.Subject)
			assert.False(t, strings.HasSuffix(ev.Subject, ".chat.dm"),
				"reaction history row must not publish chat.dm: %s", ev.Subject)
			assert.False(t, strings.HasSuffix(ev.Subject, ".user.message"),
				"reaction history row must not publish user.message: %s", ev.Subject)
			if strings.HasPrefix(ev.Subject, "user.") {
				assert.False(t, strings.HasSuffix(ev.Subject, ".message"),
					"reaction history row must not publish user.<id>.message: %s", ev.Subject)
			}
		}
	}

	// 1. Thread PUT add publishes project.<projectID>.chat.message.reactions after commit,
	//    with summary matching PUT response (without mine) and no chat.message.* row events.
	rec := doRequestAsUser(t, f.srv, f.alice, http.MethodPut, reactPath(f.conv.ID, f.targetID, "+1"), nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var putResp reactionChangeResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &putResp))
	require.True(t, putResp.Changed)

	evs := drainEvents()
	assertNoForbiddenSubjects(t, evs)
	var reactionEvts []Event
	for _, ev := range evs {
		if strings.HasSuffix(ev.Subject, ".chat.message.reactions") {
			reactionEvts = append(reactionEvts, ev)
		}
	}
	require.Len(t, reactionEvts, 1)
	assert.Equal(t, "project."+f.project.ID+".chat.message.reactions", reactionEvts[0].Subject)

	var ssePayload ChatMessageReactionsEvent
	require.NoError(t, json.Unmarshal(reactionEvts[0].Data, &ssePayload))
	assert.Equal(t, f.topicID, ssePayload.ConversationKey)
	assert.Equal(t, f.conv.ID, ssePayload.ConversationID)
	assert.Equal(t, f.targetID, ssePayload.MessageID)
	assert.Equal(t, putResp.Reactions.Rev, ssePayload.Rev)
	assert.Equal(t, "add", ssePayload.Op)
	assert.Equal(t, "👍", ssePayload.Emoji)
	require.NotNil(t, ssePayload.Actor)
	assert.Equal(t, "user", ssePayload.Actor.Kind)
	assert.Equal(t, f.alice.ID, ssePayload.Actor.ID)
	// SSE summary must agree with PUT response (with Mine stripped).
	assert.Equal(t, putResp.Reactions.WithoutMine(), ssePayload.Reactions)
	require.Len(t, ssePayload.Reactions.Items, 1)
	assert.False(t, ssePayload.Reactions.Items[0].Mine, "SSE payload must omit per-viewer mine")

	// History summary must also agree with PUT response & SSE payload for the same rev.
	histRec := doRequestAsUser(t, f.srv, f.alice, http.MethodGet,
		"/api/v1/chat/conversations/"+f.topicID+"/messages?limit=20", nil)
	require.Equal(t, http.StatusOK, histRec.Code, histRec.Body.String())
	var histResp struct {
		Messages []store.Message `json:"messages"`
	}
	require.NoError(t, json.Unmarshal(histRec.Body.Bytes(), &histResp))
	require.Len(t, histResp.Messages, 1)
	require.NotNil(t, histResp.Messages[0].Reactions)
	assert.Equal(t, putResp.Reactions, *histResp.Messages[0].Reactions)
	assert.Equal(t, histResp.Messages[0].Reactions.WithoutMine(), ssePayload.Reactions)

	// 2. Idempotent PUT add (changed=false) publishes NO chat.message.reactions event.
	rec = doRequestAsUser(t, f.srv, f.alice, http.MethodPut, reactPath(f.conv.ID, f.targetID, "+1"), nil)
	require.Equal(t, http.StatusOK, rec.Code)
	evs = drainEvents()
	assert.Empty(t, evs, "no-op PUT must publish no SSE events")

	// 3. Thread DELETE remove publishes op=remove with bumped rev and empty items;
	//    idempotent second DELETE publishes nothing.
	rec = doRequestAsUser(t, f.srv, f.alice, http.MethodDelete, reactPath(f.conv.ID, f.targetID, "+1"), nil)
	require.Equal(t, http.StatusOK, rec.Code)
	evs = drainEvents()
	assertNoForbiddenSubjects(t, evs)
	reactionEvts = nil
	for _, ev := range evs {
		if strings.HasSuffix(ev.Subject, ".chat.message.reactions") {
			reactionEvts = append(reactionEvts, ev)
		}
	}
	require.Len(t, reactionEvts, 1)
	require.NoError(t, json.Unmarshal(reactionEvts[0].Data, &ssePayload))
	assert.Equal(t, "remove", ssePayload.Op)
	assert.Equal(t, int64(2), ssePayload.Rev)
	assert.Empty(t, ssePayload.Reactions.Items)

	rec = doRequestAsUser(t, f.srv, f.alice, http.MethodDelete, reactPath(f.conv.ID, f.targetID, "+1"), nil)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Empty(t, drainEvents(), "no-op DELETE must publish no SSE events")

	// 4. Re-add a reaction on the thread message, then soft-delete it -> publishes op=clear with bumped rev.
	rec = doRequestAsUser(t, f.srv, f.alice, http.MethodPut, reactPath(f.conv.ID, f.targetID, "rocket"), nil)
	require.Equal(t, http.StatusOK, rec.Code)
	_ = drainEvents()

	delRec := doRequestAsUser(t, f.srv, f.alice, http.MethodDelete,
		"/api/v1/chat/conversations/"+f.topicID+"/messages/"+f.targetID, nil)
	require.Equal(t, http.StatusOK, delRec.Code, delRec.Body.String())
	evs = drainEvents()
	var gotDeleted, gotClear bool
	for _, ev := range evs {
		if ev.Subject == "project."+f.project.ID+".chat.message.deleted" {
			gotDeleted = true
		}
		if ev.Subject == "project."+f.project.ID+".chat.message.reactions" {
			gotClear = true
			var clearEvt ChatMessageReactionsEvent
			require.NoError(t, json.Unmarshal(ev.Data, &clearEvt))
			assert.Equal(t, "clear", clearEvt.Op)
			assert.Equal(t, int64(4), clearEvt.Rev)
			assert.Equal(t, f.targetID, clearEvt.MessageID)
			assert.Equal(t, f.conv.ID, clearEvt.ConversationID)
			assert.Empty(t, clearEvt.Reactions.Items)
		}
	}
	assert.True(t, gotDeleted, "soft delete must still publish chat.message.deleted")
	assert.True(t, gotClear, "soft delete of reacted message must publish op=clear")

	// Soft-deleting a message with NO reactions publishes chat.message.deleted and NO chat.message.reactions.
	noReactMsg := &store.Message{
		ID:             api.NewUUID(),
		ProjectID:      f.project.ID,
		Sender:         "user:" + f.alice.Email,
		SenderID:       f.alice.ID,
		Recipient:      "thread:" + f.topicID,
		Msg:            "unreacted msg",
		Type:           messages.TypeChat,
		DispatchState:  store.MessageDispatchNoRecipient,
		Channel:        "web",
		ConversationID: f.conv.ID,
		CreatedAt:      time.Now().UTC(),
	}
	require.NoError(t, f.s.CreateMessage(ctx, noReactMsg))
	_ = drainEvents()
	delRec = doRequestAsUser(t, f.srv, f.alice, http.MethodDelete,
		"/api/v1/chat/conversations/"+f.topicID+"/messages/"+noReactMsg.ID, nil)
	require.Equal(t, http.StatusOK, delRec.Code, delRec.Body.String())
	for _, ev := range drainEvents() {
		assert.NotContains(t, ev.Subject, "chat.message.reactions",
			"soft delete of unreacted message must not publish op=clear")
	}

	// 5. DM routing: publishes user.<participantID>.chat.message.reactions to both user participants
	//    (and never to non-participant viewer or project subjects), including op=clear on soft-delete.
	dmKey, err := messages.DMConversationKey("user", f.alice.ID, "user", f.bob.ID)
	require.NoError(t, err)
	dmConv := &store.Conversation{
		ID:          api.NewUUID(),
		Kind:        "direct",
		Surface:     "native",
		ExternalRef: dmKey,
	}
	require.NoError(t, f.s.CreateConversation(ctx, dmConv))
	require.NoError(t, f.wcs.UpsertDM(ctx, WebChatDM{
		ConversationKey: dmKey,
		PeerKind:        "user",
		PeerID:          f.bob.ID,
	}))
	dmMsg := &store.Message{
		ID:             api.NewUUID(),
		ProjectID:      "00000000-0000-0000-0000-000000000000",
		Sender:         "user:" + f.alice.Email,
		SenderID:       f.alice.ID,
		Recipient:      dmKey,
		Msg:            "hi bob in dm",
		Type:           messages.TypeChat,
		DispatchState:  store.MessageDispatchNoRecipient,
		Channel:        "web",
		ConversationID: dmConv.ID,
		CreatedAt:      time.Now().UTC(),
	}
	require.NoError(t, f.s.CreateMessage(ctx, dmMsg))
	_ = drainEvents()

	rec = doRequestAsUser(t, f.srv, f.bob, http.MethodPut, reactPath(dmConv.ID, dmMsg.ID, "heart"), nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	evs = drainEvents()
	assertNoForbiddenSubjects(t, evs)
	var dmSubjects []string
	for _, ev := range evs {
		if strings.HasSuffix(ev.Subject, ".chat.message.reactions") {
			dmSubjects = append(dmSubjects, ev.Subject)
		}
	}
	assert.ElementsMatch(t, []string{
		"user." + f.alice.ID + ".chat.message.reactions",
		"user." + f.bob.ID + ".chat.message.reactions",
	}, dmSubjects, "DM reaction must fan out to every user participant only")

	// Soft-delete the DM message -> op=clear fans out to both DM participants.
	delRec = doRequestAsUser(t, f.srv, f.alice, http.MethodDelete,
		"/api/v1/chat/conversations/"+url.PathEscape(dmKey)+"/messages/"+dmMsg.ID, nil)
	require.Equal(t, http.StatusOK, delRec.Code, delRec.Body.String())
	var dmClearSubjects []string
	for _, ev := range drainEvents() {
		if strings.HasSuffix(ev.Subject, ".chat.message.reactions") {
			dmClearSubjects = append(dmClearSubjects, ev.Subject)
			var clearEvt ChatMessageReactionsEvent
			require.NoError(t, json.Unmarshal(ev.Data, &clearEvt))
			assert.Equal(t, "clear", clearEvt.Op)
			assert.Equal(t, int64(2), clearEvt.Rev)
			assert.Empty(t, clearEvt.Reactions.Items)
		}
	}
	assert.ElementsMatch(t, []string{
		"user." + f.alice.ID + ".chat.message.reactions",
		"user." + f.bob.ID + ".chat.message.reactions",
	}, dmClearSubjects, "DM soft-delete op=clear must fan out to both DM participants")
}
