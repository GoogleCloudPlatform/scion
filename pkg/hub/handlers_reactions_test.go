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
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/eventbus"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/webchat"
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

	// 7. Agent with MessageModeNone -> 403 Forbidden (both PUT and DELETE).
	agent := &store.Agent{
		ID:          api.NewUUID(),
		Slug:        "react-bot-none",
		Name:        "React Bot None",
		ProjectID:   f.project.ID,
		OwnerID:     f.alice.ID,
		MessageMode: store.MessageModeNone,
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

func TestChatReactions_AgentReactors(t *testing.T) {
	ctx := context.Background()
	f := setupReactionTest(t)
	setChatReactionsExperiment(t, f.srv, true)

	reactPath := func(convID, msgID, emoji string) string {
		return "/api/v1/conversations/" + convID + "/messages/" + msgID + "/reactions/" + url.PathEscape(emoji)
	}
	doAsAgent := func(ag *store.Agent, method, path string) *httptest.ResponseRecorder {
		tok, err := f.srv.GenerateAgentToken(ag.ID, ag.ProjectID, nil, AgentRoleBaseline, nil)
		require.NoError(t, err)
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		f.srv.Handler().ServeHTTP(rec, req)
		return rec
	}

	// 1. Thread: agent with MessageModeProject in same project can PUT and DELETE.
	projAgent := &store.Agent{
		ID:          api.NewUUID(),
		Slug:        "code-reviewer",
		Name:        "Code Reviewer",
		ProjectID:   f.project.ID,
		OwnerID:     f.alice.ID,
		MessageMode: store.MessageModeProject,
	}
	require.NoError(t, f.s.CreateAgent(ctx, projAgent))

	rec := doAsAgent(projAgent, http.MethodPut, reactPath(f.conv.ID, f.targetID, "+1"))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var addResp reactionChangeResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &addResp))
	assert.True(t, addResp.Changed)
	require.Len(t, addResp.Reactions.Items, 1)
	assert.Equal(t, "👍", addResp.Reactions.Items[0].Emoji)
	assert.True(t, addResp.Reactions.Items[0].Mine)
	require.Len(t, addResp.Reactions.Items[0].Actors, 1)
	assert.Equal(t, "agent", addResp.Reactions.Items[0].Actors[0].Kind)
	assert.Equal(t, projAgent.ID, addResp.Reactions.Items[0].Actors[0].ID)
	assert.Equal(t, "Code Reviewer", addResp.Reactions.Items[0].Actors[0].Name)

	// Verify stored history row uses agent:<slug> snapshot.
	histMsg, err := f.s.GetMessage(ctx, addResp.HistoryMessageID)
	require.NoError(t, err)
	assert.Equal(t, "agent:code-reviewer", histMsg.Sender)
	assert.Equal(t, projAgent.ID, histMsg.SenderID)
	assert.Equal(t, messages.TypeReaction, histMsg.Type)

	// Agent removes its own reaction.
	rec = doAsAgent(projAgent, http.MethodDelete, reactPath(f.conv.ID, f.targetID, "+1"))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var rmResp reactionChangeResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &rmResp))
	assert.True(t, rmResp.Changed)
	assert.Empty(t, rmResp.Reactions.Items)

	// 2. Thread: narrow-mode agent (MessageModeOwner) allowed only when active participant.
	ownerAgentOut := &store.Agent{
		ID:          api.NewUUID(),
		Slug:        "owner-outsider",
		Name:        "Owner Outsider",
		ProjectID:   f.project.ID,
		OwnerID:     f.alice.ID,
		MessageMode: store.MessageModeOwner,
	}
	require.NoError(t, f.s.CreateAgent(ctx, ownerAgentOut))
	rec = doAsAgent(ownerAgentOut, http.MethodPut, reactPath(f.conv.ID, f.targetID, "eyes"))
	assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())

	ownerAgentIn := &store.Agent{
		ID:          api.NewUUID(),
		Slug:        "owner-member",
		Name:        "Owner Member",
		ProjectID:   f.project.ID,
		OwnerID:     f.alice.ID,
		MessageMode: store.MessageModeOwner,
	}
	require.NoError(t, f.s.CreateAgent(ctx, ownerAgentIn))
	require.NoError(t, f.s.AddParticipant(ctx, &store.ConversationParticipant{
		ID:             api.NewUUID(),
		ConversationID: f.conv.ID,
		PrincipalKind:  "agent",
		PrincipalID:    ownerAgentIn.ID,
		JoinedAt:       time.Now().UTC(),
	}))
	rec = doAsAgent(ownerAgentIn, http.MethodPut, reactPath(f.conv.ID, f.targetID, "eyes"))
	assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// 3. Thread: agent with MessageModeNone is refused (403); agent from another project gets 404.
	noneAgent := &store.Agent{
		ID:          api.NewUUID(),
		Slug:        "none-agent",
		Name:        "None Agent",
		ProjectID:   f.project.ID,
		OwnerID:     f.alice.ID,
		MessageMode: store.MessageModeNone,
	}
	require.NoError(t, f.s.CreateAgent(ctx, noneAgent))
	rec = doAsAgent(noneAgent, http.MethodPut, reactPath(f.conv.ID, f.targetID, "rocket"))
	assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())

	otherProj := &store.Project{ID: api.NewUUID(), Name: "OtherProj", Slug: "other-proj-" + api.NewUUID()[:8]}
	require.NoError(t, f.s.CreateProject(ctx, otherProj))
	otherAgent := &store.Agent{
		ID:          api.NewUUID(),
		Slug:        "other-proj-agent",
		Name:        "Other Proj Agent",
		ProjectID:   otherProj.ID,
		OwnerID:     f.alice.ID,
		MessageMode: store.MessageModeProject,
	}
	require.NoError(t, f.s.CreateAgent(ctx, otherAgent))
	rec = doAsAgent(otherAgent, http.MethodPut, reactPath(f.conv.ID, f.targetID, "rocket"))
	assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())

	// 4. DM: canonical agent participant can PUT and DELETE; non-participant agent gets 404.
	dmKey, err := messages.DMConversationKey("user", f.alice.ID, "agent", projAgent.ID)
	require.NoError(t, err)
	dmConv := &store.Conversation{
		ID:          api.NewUUID(),
		ProjectID:   &f.project.ID,
		Kind:        "direct",
		Surface:     "native",
		ExternalRef: dmKey,
	}
	require.NoError(t, f.s.CreateConversation(ctx, dmConv))
	dmMsg := &store.Message{
		ID:             api.NewUUID(),
		ProjectID:      f.project.ID,
		Sender:         "user:" + f.alice.Email,
		SenderID:       f.alice.ID,
		Recipient:      dmKey,
		Msg:            "hey reviewer",
		Type:           messages.TypeChat,
		DispatchState:  store.MessageDispatchNoRecipient,
		Channel:        "web",
		ConversationID: dmConv.ID,
	}
	require.NoError(t, f.s.CreateMessage(ctx, dmMsg))

	rec = doAsAgent(projAgent, http.MethodPut, reactPath(dmConv.ID, dmMsg.ID, "white_check_mark"))
	assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	rec = doAsAgent(projAgent, http.MethodDelete, reactPath(dmConv.ID, dmMsg.ID, "white_check_mark"))
	assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// Non-participant agent in same project gets 404 on DM.
	for _, method := range []string{http.MethodPut, http.MethodDelete} {
		rec = doAsAgent(ownerAgentIn, method, reactPath(dmConv.ID, dmMsg.ID, "white_check_mark"))
		assert.Equal(t, http.StatusNotFound, rec.Code, "%s: %s", method, rec.Body.String())
	}

	// 5. DM peer authorization (P1 security audit):
	// (a) Downgraded/read-only human member (f.viewer) in a DM with projAgent cannot react.
	viewerDMKey, err := messages.DMConversationKey("user", f.viewer.ID, "agent", projAgent.ID)
	require.NoError(t, err)
	viewerDMConv := &store.Conversation{
		ID:          api.NewUUID(),
		ProjectID:   &f.project.ID,
		Kind:        "direct",
		Surface:     "native",
		ExternalRef: viewerDMKey,
	}
	require.NoError(t, f.s.CreateConversation(ctx, viewerDMConv))
	viewerDMMsg := &store.Message{
		ID:             api.NewUUID(),
		ProjectID:      f.project.ID,
		Sender:         "agent:" + projAgent.Slug,
		SenderID:       projAgent.ID,
		Recipient:      viewerDMKey,
		Msg:            "hi viewer",
		Type:           messages.TypeChat,
		DispatchState:  store.MessageDispatchNoRecipient,
		Channel:        "web",
		ConversationID: viewerDMConv.ID,
	}
	require.NoError(t, f.s.CreateMessage(ctx, viewerDMMsg))
	for _, method := range []string{http.MethodPut, http.MethodDelete} {
		rec = doRequestAsUser(t, f.srv, f.viewer, method, reactPath(viewerDMConv.ID, viewerDMMsg.ID, "eyes"), nil)
		assert.Equal(t, http.StatusForbidden, rec.Code, "read-only viewer DM %s: %s", method, rec.Body.String())
	}

	// (b) Suspended peer user in a DM: both user and agent reactors are refused.
	suspendedUser := &store.User{
		ID:          api.NewUUID(),
		Email:       "suspended@test.com",
		DisplayName: "Suspended User",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusSuspended,
		Created:     time.Now().UTC(),
	}
	require.NoError(t, f.s.CreateUser(ctx, suspendedUser))

	suspUserDMKey, err := messages.DMConversationKey("user", f.alice.ID, "user", suspendedUser.ID)
	require.NoError(t, err)
	suspUserDMConv := &store.Conversation{
		ID:          api.NewUUID(),
		Kind:        "direct",
		Surface:     "native",
		ExternalRef: suspUserDMKey,
	}
	require.NoError(t, f.s.CreateConversation(ctx, suspUserDMConv))
	suspUserDMMsg := &store.Message{
		ID:             api.NewUUID(),
		ProjectID:      "00000000-0000-0000-0000-000000000000",
		Sender:         "user:" + f.alice.Email,
		SenderID:       f.alice.ID,
		Recipient:      suspUserDMKey,
		Msg:            "hi suspended",
		Type:           messages.TypeChat,
		DispatchState:  store.MessageDispatchNoRecipient,
		Channel:        "web",
		ConversationID: suspUserDMConv.ID,
	}
	require.NoError(t, f.s.CreateMessage(ctx, suspUserDMMsg))
	for _, method := range []string{http.MethodPut, http.MethodDelete} {
		rec = doRequestAsUser(t, f.srv, f.alice, method, reactPath(suspUserDMConv.ID, suspUserDMMsg.ID, "+1"), nil)
		assert.Equal(t, http.StatusNotFound, rec.Code, "user DM to suspended peer %s: %s", method, rec.Body.String())
	}

	suspAgentDMKey, err := messages.DMConversationKey("agent", projAgent.ID, "user", suspendedUser.ID)
	require.NoError(t, err)
	suspAgentDMConv := &store.Conversation{
		ID:          api.NewUUID(),
		ProjectID:   &f.project.ID,
		Kind:        "direct",
		Surface:     "native",
		ExternalRef: suspAgentDMKey,
	}
	require.NoError(t, f.s.CreateConversation(ctx, suspAgentDMConv))
	suspAgentDMMsg := &store.Message{
		ID:             api.NewUUID(),
		ProjectID:      f.project.ID,
		Sender:         "user:" + suspendedUser.Email,
		SenderID:       suspendedUser.ID,
		Recipient:      suspAgentDMKey,
		Msg:            "hi agent",
		Type:           messages.TypeChat,
		DispatchState:  store.MessageDispatchNoRecipient,
		Channel:        "web",
		ConversationID: suspAgentDMConv.ID,
	}
	require.NoError(t, f.s.CreateMessage(ctx, suspAgentDMMsg))
	for _, method := range []string{http.MethodPut, http.MethodDelete} {
		rec = doAsAgent(projAgent, method, reactPath(suspAgentDMConv.ID, suspAgentDMMsg.ID, "+1"))
		assert.Equal(t, http.StatusNotFound, rec.Code, "agent DM to suspended peer %s: %s", method, rec.Body.String())
	}

	// (c) Agent with MessageModeNone in an agent-user DM is refused (403).
	noneDMKey, err := messages.DMConversationKey("user", f.alice.ID, "agent", noneAgent.ID)
	require.NoError(t, err)
	noneDMConv := &store.Conversation{
		ID:          api.NewUUID(),
		ProjectID:   &f.project.ID,
		Kind:        "direct",
		Surface:     "native",
		ExternalRef: noneDMKey,
	}
	require.NoError(t, f.s.CreateConversation(ctx, noneDMConv))
	noneDMMsg := &store.Message{
		ID:             api.NewUUID(),
		ProjectID:      f.project.ID,
		Sender:         "user:" + f.alice.Email,
		SenderID:       f.alice.ID,
		Recipient:      noneDMKey,
		Msg:            "hi none agent",
		Type:           messages.TypeChat,
		DispatchState:  store.MessageDispatchNoRecipient,
		Channel:        "web",
		ConversationID: noneDMConv.ID,
	}
	require.NoError(t, f.s.CreateMessage(ctx, noneDMMsg))
	rec = doAsAgent(noneAgent, http.MethodPut, reactPath(noneDMConv.ID, noneDMMsg.ID, "+1"))
	assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
}

func TestChatReactions_GetDetailRoute(t *testing.T) {
	ctx := context.Background()
	f := setupReactionTest(t)

	detailPath := "/api/v1/conversations/" + f.conv.ID + "/messages/" + f.targetID + "/reactions"
	reactPath := func(emoji string) string {
		return detailPath + "/" + url.PathEscape(emoji)
	}

	// Experiment off -> 404 experiment_disabled, unsupported method -> 405.
	setChatReactionsExperiment(t, f.srv, false)
	rec := doRequestAsUser(t, f.srv, f.alice, http.MethodGet, detailPath, nil)
	assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "experiment_disabled")

	rec = doRequestAsUser(t, f.srv, f.alice, http.MethodPost, detailPath, nil)
	assert.Equal(t, http.StatusMethodNotAllowed, rec.Code, rec.Body.String())

	// Enable experiment.
	setChatReactionsExperiment(t, f.srv, true)

	// Empty message returns rev=0, items=[].
	rec = doRequestAsUser(t, f.srv, f.alice, http.MethodGet, detailPath, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var emptyDetail store.MessageReactions
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &emptyDetail))
	assert.Equal(t, int64(0), emptyDetail.Rev)
	assert.NotNil(t, emptyDetail.Items)
	assert.Empty(t, emptyDetail.Items)

	// Add 12 distinct actors (1 user + 11 agents) on the same emoji to verify
	// GET detail returns all 12 actors uncapped (whereas summary caps at 10).
	rec = doRequestAsUser(t, f.srv, f.alice, http.MethodPut, reactPath("+1"), nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var lastAgent *store.Agent
	for i := 0; i < 11; i++ {
		ag := &store.Agent{
			ID:          api.NewUUID(),
			Slug:        fmt.Sprintf("detail-agent-%02d", i),
			Name:        fmt.Sprintf("Detail Agent %02d", i),
			ProjectID:   f.project.ID,
			OwnerID:     f.alice.ID,
			MessageMode: store.MessageModeProject,
		}
		require.NoError(t, f.s.CreateAgent(ctx, ag))
		tok, err := f.srv.GenerateAgentToken(ag.ID, ag.ProjectID, nil, AgentRoleBaseline, nil)
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPut, reactPath("+1"), nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		w := httptest.NewRecorder()
		f.srv.Handler().ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		lastAgent = ag
	}

	// User alice gets all 12 actors with mine=true and non-zero reactedAt.
	rec = doRequestAsUser(t, f.srv, f.alice, http.MethodGet, detailPath, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var detail store.MessageReactions
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &detail))
	assert.Equal(t, int64(12), detail.Rev)
	require.Len(t, detail.Items, 1)
	assert.Equal(t, "👍", detail.Items[0].Emoji)
	assert.Equal(t, "+1", detail.Items[0].Name)
	assert.Equal(t, 12, detail.Items[0].Count)
	assert.True(t, detail.Items[0].Mine)
	require.Len(t, detail.Items[0].Actors, 12)
	for _, a := range detail.Items[0].Actors {
		assert.False(t, a.ReactedAt.IsZero(), "actor %s missing reactedAt", a.ID)
		assert.NotEmpty(t, a.Name)
	}

	// Read-only member (project-viewer role, no project.chat_post) gets 200 OK on detail route (mine=false).
	rec = doRequestAsUser(t, f.srv, f.viewer, http.MethodGet, detailPath, nil)
	require.Equal(t, http.StatusOK, rec.Code, "read-only member must be allowed to read reaction detail: %s", rec.Body.String())
	var viewerDetail store.MessageReactions
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &viewerDetail))
	require.Len(t, viewerDetail.Items, 1)
	assert.False(t, viewerDetail.Items[0].Mine)
	assert.Len(t, viewerDetail.Items[0].Actors, 12)

	// Agent caller can read detail (mine=true for lastAgent).
	agTok, err := f.srv.GenerateAgentToken(lastAgent.ID, lastAgent.ProjectID, nil, AgentRoleBaseline, nil)
	require.NoError(t, err)
	agReq := httptest.NewRequest(http.MethodGet, detailPath, nil)
	agReq.Header.Set("Authorization", "Bearer "+agTok)
	rec = httptest.NewRecorder()
	f.srv.Handler().ServeHTTP(rec, agReq)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var agDetail store.MessageReactions
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &agDetail))
	require.Len(t, agDetail.Items, 1)
	assert.True(t, agDetail.Items[0].Mine)

	// Outsider is refused (403).
	rec = doRequestAsUser(t, f.srv, f.bob, http.MethodGet, detailPath, nil)
	assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())

	// Scoped UATs on a project group/thread require project:read within the matching
	// project boundary (matching authorizeConversationMessageRead / tokenMayReadConversation).
	otherProj := &store.Project{ID: api.NewUUID(), Name: "OtherDetail", Slug: "other-detail-" + api.NewUUID()[:8]}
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
	doAsUATOn := func(path string, boundary TokenBoundary, scopes []string) *httptest.ResponseRecorder {
		tok := mintHubConfigToken(t, f.srv, f.alice.ID, boundary, scopes...)
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		w := httptest.NewRecorder()
		f.srv.Handler().ServeHTTP(w, req)
		return w
	}
	assert.Equal(t, http.StatusOK, doAsUATOn(detailPath, projectBoundary(f.project.ID), []string{"project:read"}).Code)
	assert.Equal(t, http.StatusForbidden, doAsUATOn(detailPath, projectBoundary(f.project.ID), []string{"inbox:read"}).Code,
		"thread detail route requires project:read, not inbox:read")
	assert.Equal(t, http.StatusForbidden, doAsUATOn(detailPath, projectBoundary(f.project.ID), []string{"agent:read"}).Code)
	assert.Equal(t, http.StatusForbidden, doAsUATOn(detailPath, projectBoundary(otherProj.ID), []string{"project:read"}).Code)

	// Scoped UATs on a direct conversation require inbox:read (plus agent:read inside
	// the peer agent's project boundary for agent DMs, or hub boundary for user DMs).
	agentDMKey, err := messages.DMConversationKey("user", f.alice.ID, "agent", lastAgent.ID)
	require.NoError(t, err)
	agentDMConv := &store.Conversation{
		ID:          api.NewUUID(),
		Kind:        "direct",
		Surface:     "native",
		ExternalRef: agentDMKey,
	}
	require.NoError(t, f.s.CreateConversation(ctx, agentDMConv))
	agentDMMsg := &store.Message{
		ID:             api.NewUUID(),
		ProjectID:      f.project.ID,
		Sender:         "user:" + f.alice.Email,
		SenderID:       f.alice.ID,
		Recipient:      "agent:" + lastAgent.Slug,
		RecipientID:    lastAgent.ID,
		AgentID:        lastAgent.ID,
		Msg:            "direct hello",
		Type:           messages.TypeInstruction,
		Channel:        "web",
		ConversationID: agentDMConv.ID,
		ThreadID:       agentDMKey,
		DispatchState:  store.MessageDispatchDelivered,
	}
	require.NoError(t, f.s.CreateMessage(ctx, agentDMMsg))
	rec = doRequestAsUser(t, f.srv, f.alice, http.MethodPut,
		"/api/v1/conversations/"+agentDMConv.ID+"/messages/"+agentDMMsg.ID+"/reactions/+1", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	agentDMDetailPath := "/api/v1/conversations/" + agentDMConv.ID + "/messages/" + agentDMMsg.ID + "/reactions"
	assert.Equal(t, http.StatusOK,
		doAsUATOn(agentDMDetailPath, projectBoundary(f.project.ID), []string{"inbox:read", "agent:read"}).Code,
		"agent DM detail route must admit inbox:read + agent:read inside peer agent project boundary")
	assert.Equal(t, http.StatusForbidden,
		doAsUATOn(agentDMDetailPath, projectBoundary(f.project.ID), []string{"project:read", "agent:read"}).Code,
		"agent DM detail route must refuse UAT lacking inbox:read")
	assert.Equal(t, http.StatusForbidden,
		doAsUATOn(agentDMDetailPath, projectBoundary(otherProj.ID), []string{"inbox:read", "agent:read"}).Code,
		"agent DM detail route must refuse UAT outside peer agent project boundary")

	userDMKey, err := messages.DMConversationKey("user", f.alice.ID, "user", f.viewer.ID)
	require.NoError(t, err)
	userDMConv := &store.Conversation{
		ID:          api.NewUUID(),
		Kind:        "direct",
		Surface:     "native",
		ExternalRef: userDMKey,
	}
	require.NoError(t, f.s.CreateConversation(ctx, userDMConv))
	userDMMsg := &store.Message{
		ID:             api.NewUUID(),
		ProjectID:      "00000000-0000-0000-0000-000000000000",
		Sender:         "user:" + f.alice.Email,
		SenderID:       f.alice.ID,
		Recipient:      "user:" + f.viewer.Email,
		RecipientID:    f.viewer.ID,
		Msg:            "user direct hello",
		Type:           messages.TypeInstruction,
		Channel:        "web",
		ConversationID: userDMConv.ID,
		DispatchState:  store.MessageDispatchDelivered,
	}
	require.NoError(t, f.s.CreateMessage(ctx, userDMMsg))
	rec = doRequestAsUser(t, f.srv, f.alice, http.MethodPut,
		"/api/v1/conversations/"+userDMConv.ID+"/messages/"+userDMMsg.ID+"/reactions/eyes", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	userDMDetailPath := "/api/v1/conversations/" + userDMConv.ID + "/messages/" + userDMMsg.ID + "/reactions"
	assert.Equal(t, http.StatusOK,
		doAsUATOn(userDMDetailPath, TokenBoundary{Kind: BoundaryKindHub}, []string{"inbox:read"}).Code,
		"user DM detail route must admit hub-boundary UAT carrying inbox:read")
	assert.Equal(t, http.StatusForbidden,
		doAsUATOn(userDMDetailPath, TokenBoundary{Kind: BoundaryKindHub}, []string{"project:read"}).Code,
		"user DM detail route must refuse hub-boundary UAT lacking inbox:read")
	assert.Equal(t, http.StatusForbidden,
		doAsUATOn(userDMDetailPath, projectBoundary(f.project.ID), []string{"inbox:read"}).Code,
		"user DM detail route must refuse project-boundary UAT")
}

func TestChatReactions_AgentEditLockHazard(t *testing.T) {
	ctx := context.Background()
	f := setupReactionTest(t)
	setChatReactionsExperiment(t, f.srv, true)

	// Target message was sent by alice. Create an agent and have it react to
	// alice's message — this mints a TypeReaction row with Sender="agent:...".
	ag := &store.Agent{
		ID:          api.NewUUID(),
		Slug:        "lock-check-agent",
		Name:        "Lock Check Agent",
		ProjectID:   f.project.ID,
		OwnerID:     f.alice.ID,
		MessageMode: store.MessageModeProject,
	}
	require.NoError(t, f.s.CreateAgent(ctx, ag))
	tok, err := f.srv.GenerateAgentToken(ag.ID, ag.ProjectID, nil, AgentRoleBaseline, nil)
	require.NoError(t, err)

	reactReq := httptest.NewRequest(http.MethodPut,
		"/api/v1/conversations/"+f.conv.ID+"/messages/"+f.targetID+"/reactions/+1", nil)
	reactReq.Header.Set("Authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()
	f.srv.Handler().ServeHTTP(rec, reactReq)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	targetMsg, err := f.s.GetMessage(ctx, f.targetID)
	require.NoError(t, err)

	// Agent's reaction history row must NOT trigger hasAgentReplyAfter.
	assert.False(t, hasAgentReplyAfter(ctx, f.s, f.conv.ID, targetMsg.CreatedAt),
		"agent reaction history row must not lock human message edits")

	// Also verify a TypeReactionNotice row from an agent does not trigger it.
	noticeMsg := &store.Message{
		ID:             api.NewUUID(),
		ProjectID:      f.project.ID,
		Sender:         "agent:" + ag.Slug,
		SenderID:       ag.ID,
		Recipient:      "agent:" + ag.Slug,
		RecipientID:    ag.ID,
		Msg:            "notice",
		Type:           messages.TypeReactionNotice,
		DispatchState:  store.MessageDispatchPending,
		Channel:        "web",
		ConversationID: f.conv.ID,
		CreatedAt:      targetMsg.CreatedAt.Add(2 * time.Second),
	}
	require.NoError(t, f.s.CreateMessage(ctx, noticeMsg))
	assert.False(t, hasAgentReplyAfter(ctx, f.s, f.conv.ID, targetMsg.CreatedAt),
		"agent reaction-notice row must not lock human message edits")

	// Human can still edit the message via chat-v2 PUT.
	editRec := doRequestAsUser(t, f.srv, f.alice, http.MethodPut,
		"/api/v1/chat/conversations/"+f.topicID+"/messages/"+f.targetID,
		map[string]string{"content": "edited after agent reaction"})
	require.Equal(t, http.StatusOK, editRec.Code, editRec.Body.String())

	// recentThreadPosters must also ignore the agent's reaction/notice rows.
	agentSlug, _, agentLast, err := f.srv.recentThreadPosters(ctx, f.topicID, f.alice.ID)
	require.NoError(t, err)
	assert.Empty(t, agentSlug)
	assert.False(t, agentLast)

	// Once the agent sends an actual chat reply after the message, hasAgentReplyAfter returns true.
	replyMsg := &store.Message{
		ID:             api.NewUUID(),
		ProjectID:      f.project.ID,
		Sender:         "agent:" + ag.Slug,
		SenderID:       ag.ID,
		Recipient:      "thread:" + f.topicID,
		Msg:            "real agent reply",
		Type:           messages.TypeChat,
		DispatchState:  store.MessageDispatchNoRecipient,
		Channel:        "web",
		ConversationID: f.conv.ID,
		CreatedAt:      targetMsg.CreatedAt.Add(5 * time.Second),
	}
	require.NoError(t, f.s.CreateMessage(ctx, replyMsg))
	assert.True(t, hasAgentReplyAfter(ctx, f.s, f.conv.ID, targetMsg.CreatedAt),
		"real agent chat reply must lock human message edits")
}

func TestChatReactions_CanonicalEditedAt(t *testing.T) {
	ctx := context.Background()
	f := setupReactionTest(t)

	// Create a second, unedited message in the same conversation.
	uneditedID := api.NewUUID()
	require.NoError(t, f.s.CreateMessage(ctx, &store.Message{
		ID:             uneditedID,
		ProjectID:      f.project.ID,
		Sender:         "user:" + f.alice.Email,
		SenderID:       f.alice.ID,
		Recipient:      "thread:" + f.topicID,
		Msg:            "unedited message",
		Type:           messages.TypeChat,
		DispatchState:  store.MessageDispatchNoRecipient,
		Channel:        "web",
		ConversationID: f.conv.ID,
	}))

	// Edit f.targetID via the chat-v2 edit endpoint.
	editRec := doRequestAsUser(t, f.srv, f.alice, http.MethodPut,
		"/api/v1/chat/conversations/"+f.topicID+"/messages/"+f.targetID,
		map[string]string{"content": "updated plan"})
	require.Equal(t, http.StatusOK, editRec.Code, editRec.Body.String())

	// Canonical single-message GET exposes editedAt on the edited message and omits it on the unedited one.
	rec := doRequestAsUser(t, f.srv, f.alice, http.MethodGet,
		"/api/v1/conversations/"+f.conv.ID+"/messages/"+f.targetID, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var gotEdited store.Message
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &gotEdited))
	require.NotNil(t, gotEdited.EditedAt, "edited message must expose editedAt on canonical get")
	assert.False(t, gotEdited.EditedAt.IsZero())

	rec = doRequestAsUser(t, f.srv, f.alice, http.MethodGet,
		"/api/v1/conversations/"+f.conv.ID+"/messages/"+uneditedID, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var gotUnedited store.Message
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &gotUnedited))
	assert.Nil(t, gotUnedited.EditedAt, "unedited message must omit editedAt")

	// Canonical list GET exposes editedAt on the edited message and omits it on the unedited one.
	rec = doRequestAsUser(t, f.srv, f.alice, http.MethodGet,
		"/api/v1/conversations/"+f.conv.ID+"/messages", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var listResp store.ListResult[store.Message]
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &listResp))
	byID := make(map[string]store.Message, len(listResp.Items))
	for _, m := range listResp.Items {
		byID[m.ID] = m
	}
	require.NotNil(t, byID[f.targetID].EditedAt, "edited message must expose editedAt on canonical list")
	assert.Nil(t, byID[uneditedID].EditedAt, "unedited message must omit editedAt on canonical list")
}

// ---------------------------------------------------------------------------
// P4b: Push of reaction notices to agents (AC6)
// ---------------------------------------------------------------------------

type dispatchedReactionNotice struct {
	AgentID   string
	AgentSlug string
	Msg       string
	SM        *messages.StructuredMessage
}

type reactionNoticeSpyDispatcher struct {
	noopDispatcher
	// srv, when set, makes take wait for background reaction-notice delivery
	// (notices are dispatched after the response).
	srv      *Server
	t        *testing.T
	mu       sync.Mutex
	messages []dispatchedReactionNotice
}

func (d *reactionNoticeSpyDispatcher) DispatchAgentMessage(_ context.Context, agent *store.Agent, msg string, _ bool, sm *messages.StructuredMessage) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	var cp *messages.StructuredMessage
	if sm != nil {
		c := *sm
		if sm.Metadata != nil {
			c.Metadata = make(map[string]string, len(sm.Metadata))
			for k, v := range sm.Metadata {
				c.Metadata[k] = v
			}
		}
		cp = &c
	}
	d.messages = append(d.messages, dispatchedReactionNotice{
		AgentID:   agent.ID,
		AgentSlug: agent.Slug,
		Msg:       msg,
		SM:        cp,
	})
	return nil
}

// waitReactionNoticeWork blocks until the server's background notice delivery
// is idle.
func waitReactionNoticeWork(t *testing.T, srv *Server) {
	t.Helper()
	require.Eventually(t, func() bool { return srv.autoWakeWork.runningCount() == 0 },
		10*time.Second, 5*time.Millisecond, "background reaction notice delivery did not finish")
}

func (d *reactionNoticeSpyDispatcher) take() []dispatchedReactionNotice {
	if d.srv != nil {
		waitReactionNoticeWork(d.t, d.srv)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	out := append([]dispatchedReactionNotice(nil), d.messages...)
	d.messages = nil
	return out
}

func (d *reactionNoticeSpyDispatcher) noticesForType(msgType string) []dispatchedReactionNotice {
	all := d.take()
	var out []dispatchedReactionNotice
	for _, m := range all {
		if m.SM != nil && m.SM.Type == msgType {
			out = append(out, m)
		}
	}
	return out
}

func setReactionAndWatchExperiments(t *testing.T, srv *Server) {
	t.Helper()
	fake := newFakeHubSettingStore()
	fake.seed("experiments", json.RawMessage(fmt.Sprintf(`{"overrides":{%q:true,%q:true}}`,
		experiments.ChatReactions, experiments.ConversationWatch)))
	ops := NewOperationalSettings(fake, emptyKoanf(), emptyKoanf())
	_, err := ops.Refresh(context.Background())
	require.NoError(t, err)
	srv.SetOperationalSettings(ops)
}

func createRunningReactionAgent(t *testing.T, s store.Store, projectID, ownerID, slug, mode string) *store.Agent {
	t.Helper()
	ag := &store.Agent{
		ID:              api.NewUUID(),
		Slug:            slug,
		Name:            slug,
		ProjectID:       projectID,
		OwnerID:         ownerID,
		Phase:           string(state.PhaseRunning),
		RunID:           "run-" + slug,
		RuntimeBrokerID: "broker-test",
		MessageMode:     mode,
	}
	require.NoError(t, s.CreateAgent(context.Background(), ag))
	return ag
}

func TestChatReactions_PushRecipients_DMThreadsMentionsSelfAndUnauthorized(t *testing.T) {
	ctx := context.Background()
	f := setupReactionTest(t)
	setChatReactionsExperiment(t, f.srv, true)
	spy := &reactionNoticeSpyDispatcher{srv: f.srv, t: t}
	f.srv.SetDispatcher(spy)

	defaultAg := createRunningReactionAgent(t, f.s, f.project.ID, f.alice.ID, "default-bot", store.MessageModeProject)
	workerAg := createRunningReactionAgent(t, f.s, f.project.ID, f.alice.ID, "worker-bot", store.MessageModeProject)
	uninvolvedAg := createRunningReactionAgent(t, f.s, f.project.ID, f.alice.ID, "uninvolved-bot", store.MessageModeProject)
	unauthAg := createRunningReactionAgent(t, f.s, f.project.ID, f.alice.ID, "unauth-bot", store.MessageModeProject)

	// Set default-bot as the thread's default agent.
	defSlug := defaultAg.Slug
	defID := defaultAg.ID
	require.NoError(t, f.wcs.UpdateTopic(ctx, f.topicID, webchat.TopicUpdate{
		DefaultAgent:   &defSlug,
		DefaultAgentID: &defID,
	}))

	// 1. Thread message with NO lead-off @-mention -> default agent receives it and gets reaction notice.
	sendRec := doRequestAsUser(t, f.srv, f.alice, http.MethodPost,
		"/api/v1/chat/conversations/"+f.topicID+"/messages",
		map[string]any{"content": "please check the build status"})
	require.Equal(t, http.StatusCreated, sendRec.Code, sendRec.Body.String())
	var sendResp1 chatMessageResponse
	require.NoError(t, json.Unmarshal(sendRec.Body.Bytes(), &sendResp1))
	spy.take() // clear original send dispatches

	reactRec := doRequestAsUser(t, f.srv, f.alice, http.MethodPut,
		"/api/v1/conversations/"+f.conv.ID+"/messages/"+sendResp1.ID+"/reactions/+1", nil)
	require.Equal(t, http.StatusOK, reactRec.Code, reactRec.Body.String())
	var ch1 reactionChangeResponse
	require.NoError(t, json.Unmarshal(reactRec.Body.Bytes(), &ch1))
	require.True(t, ch1.Changed)
	require.Len(t, ch1.Pushed, 1)
	assert.Equal(t, defaultAg.Slug, ch1.Pushed[0].Agent)
	assert.Equal(t, store.MessageDispatchPending, ch1.Pushed[0].State, "pushed reports the state at response time")
	notices := spy.noticesForType(messages.TypeReactionNotice)
	require.Len(t, notices, 1)
	assert.Equal(t, defaultAg.ID, notices[0].AgentID)
	assert.Equal(t, "add", notices[0].SM.Metadata[messages.MetadataReactionOp])
	assert.Equal(t, "👍", notices[0].SM.Metadata[messages.MetadataReactionEmoji])
	assert.Equal(t, "+1", notices[0].SM.Metadata[messages.MetadataReactionName])
	assert.Equal(t, sendResp1.ID, notices[0].SM.Metadata[messages.MetadataReactionTargetID])
	assert.Equal(t, ch1.HistoryMessageID, notices[0].SM.Metadata[messages.MetadataReactionEventID])
	assert.Contains(t, notices[0].Msg, "please check the build status")

	// 2. Thread message LED BY @worker-bot -> worker-bot gets notice, default-bot is EXCLUDED (F2).
	sendRec2 := doRequestAsUser(t, f.srv, f.alice, http.MethodPost,
		"/api/v1/chat/conversations/"+f.topicID+"/messages",
		map[string]any{"content": "@worker-bot take this task"})
	require.Equal(t, http.StatusCreated, sendRec2.Code, sendRec2.Body.String())
	var sendResp2 chatMessageResponse
	require.NoError(t, json.Unmarshal(sendRec2.Body.Bytes(), &sendResp2))
	spy.take()

	reactRec2 := doRequestAsUser(t, f.srv, f.alice, http.MethodPut,
		"/api/v1/conversations/"+f.conv.ID+"/messages/"+sendResp2.ID+"/reactions/rocket", nil)
	require.Equal(t, http.StatusOK, reactRec2.Code, reactRec2.Body.String())
	notices = spy.noticesForType(messages.TypeReactionNotice)
	require.Len(t, notices, 1, "leading @mention must exclude default agent")
	assert.Equal(t, workerAg.ID, notices[0].AgentID)

	// 3. Direct DM: human sends DM to worker-bot -> reaction pushes to worker-bot only.
	dmKey, err := messages.DMConversationKey("user", f.alice.ID, "agent", workerAg.ID)
	require.NoError(t, err)
	dmSendRec := doRequestAsUser(t, f.srv, f.alice, http.MethodPost,
		"/api/v1/chat/conversations/"+dmKey+"/messages",
		map[string]any{"content": "direct dm hello"})
	require.Equal(t, http.StatusCreated, dmSendRec.Code, dmSendRec.Body.String())
	var dmSendResp chatMessageResponse
	require.NoError(t, json.Unmarshal(dmSendRec.Body.Bytes(), &dmSendResp))
	dmMsg, err := f.s.GetMessage(ctx, dmSendResp.ID)
	require.NoError(t, err)
	spy.take()

	dmReactRec := doRequestAsUser(t, f.srv, f.alice, http.MethodPut,
		"/api/v1/conversations/"+dmMsg.ConversationID+"/messages/"+dmMsg.ID+"/reactions/+1", nil)
	require.Equal(t, http.StatusOK, dmReactRec.Code, dmReactRec.Body.String())
	notices = spy.noticesForType(messages.TypeReactionNotice)
	require.Len(t, notices, 1)
	assert.Equal(t, workerAg.ID, notices[0].AgentID)

	// 4. Agent sender + mentioned agent (plus uninvolved agent excluded, plus reactor excluded).
	agentMsg := &store.Message{
		ID:             api.NewUUID(),
		ProjectID:      f.project.ID,
		Sender:         "agent:" + workerAg.Slug,
		SenderID:       workerAg.ID,
		Recipient:      "thread:" + f.topicID,
		Msg:            "Plan: @default-bot please review",
		Type:           messages.TypeChat,
		DispatchState:  store.MessageDispatchNoRecipient,
		Channel:        "web",
		ConversationID: f.conv.ID,
	}
	require.NoError(t, f.s.CreateMessage(ctx, agentMsg))
	rs := webchat.MessageReactionStoreFrom(f.wcs)
	require.NotNil(t, rs)
	require.NoError(t, rs.RecordMessageRecipients(ctx, agentMsg.ID, []webchat.MessageRecipient{
		{MessageID: agentMsg.ID, AgentID: defaultAg.ID, Via: "mention"},
	}))
	_ = uninvolvedAg // member of project, never got agentMsg

	// Human reacts -> both workerAg (sender) and defaultAg (mentioned) get notices; uninvolvedAg does not.
	reactRec4 := doRequestAsUser(t, f.srv, f.alice, http.MethodPut,
		"/api/v1/conversations/"+f.conv.ID+"/messages/"+agentMsg.ID+"/reactions/white_check_mark", nil)
	require.Equal(t, http.StatusOK, reactRec4.Code, reactRec4.Body.String())
	notices = spy.noticesForType(messages.TypeReactionNotice)
	require.Len(t, notices, 2)
	gotIDs := []string{notices[0].AgentID, notices[1].AgentID}
	assert.ElementsMatch(t, []string{workerAg.ID, defaultAg.ID}, gotIDs)
	for _, n := range notices {
		if n.AgentID == workerAg.ID {
			assert.Contains(t, n.Msg, "to your message")
		} else {
			assert.Contains(t, n.Msg, "to a message you received")
		}
	}

	// Reactor is NEVER a recipient: workerAg reacts to its own message -> only defaultAg gets a notice.
	workerTok, err := f.srv.GenerateAgentToken(workerAg.ID, workerAg.ProjectID, nil, AgentRoleBaseline, nil)
	require.NoError(t, err)
	selfReq := httptest.NewRequest(http.MethodPut,
		"/api/v1/conversations/"+f.conv.ID+"/messages/"+agentMsg.ID+"/reactions/eyes", nil)
	selfReq.Header.Set("Authorization", "Bearer "+workerTok)
	selfRec := httptest.NewRecorder()
	f.srv.Handler().ServeHTTP(selfRec, selfReq)
	require.Equal(t, http.StatusOK, selfRec.Code, selfRec.Body.String())
	notices = spy.noticesForType(messages.TypeReactionNotice)
	require.Len(t, notices, 1, "reactor must never receive its own reaction notice")
	assert.Equal(t, defaultAg.ID, notices[0].AgentID)

	// 5. Unauthorized recipient is skipped and reported in pushed[] as "unauthorized".
	// Downgrade unauthAg to MessageModeNone so alice cannot message it.
	unauthAg.MessageMode = store.MessageModeNone
	require.NoError(t, f.s.UpdateAgent(ctx, unauthAg))
	require.NoError(t, rs.RecordMessageRecipients(ctx, agentMsg.ID, []webchat.MessageRecipient{
		{MessageID: agentMsg.ID, AgentID: unauthAg.ID, Via: "mention"},
	}))
	reactRec5 := doRequestAsUser(t, f.srv, f.alice, http.MethodPut,
		"/api/v1/conversations/"+f.conv.ID+"/messages/"+agentMsg.ID+"/reactions/tada", nil)
	require.Equal(t, http.StatusOK, reactRec5.Code, reactRec5.Body.String())
	var ch5 reactionChangeResponse
	require.NoError(t, json.Unmarshal(reactRec5.Body.Bytes(), &ch5))
	foundUnauth := false
	for _, p := range ch5.Pushed {
		if p.Agent == unauthAg.Slug && p.State == "unauthorized" {
			foundUnauth = true
		}
	}
	assert.True(t, foundUnauth, "unauthorized recipient must be reported in pushed[] as unauthorized; got %+v", ch5.Pushed)
	notices = spy.noticesForType(messages.TypeReactionNotice)
	for _, n := range notices {
		assert.NotEqual(t, unauthAg.ID, n.AgentID, "unauthorized recipient must not receive a notice")
	}
}

func TestChatReactions_PushAddRemoveNoopAndFlapThrottle(t *testing.T) {
	ctx := context.Background()
	f := setupReactionTest(t)
	setChatReactionsExperiment(t, f.srv, true)
	spy := &reactionNoticeSpyDispatcher{srv: f.srv, t: t}
	f.srv.SetDispatcher(spy)

	ag := createRunningReactionAgent(t, f.s, f.project.ID, f.alice.ID, "throttle-bot", store.MessageModeProject)
	rs := webchat.MessageReactionStoreFrom(f.wcs)
	require.NotNil(t, rs)
	require.NoError(t, rs.RecordMessageRecipients(ctx, f.targetID, []webchat.MessageRecipient{
		{MessageID: f.targetID, AgentID: ag.ID, Via: "primary"},
	}))

	react := func(method, emoji string) reactionChangeResponse {
		t.Helper()
		rec := doRequestAsUser(t, f.srv, f.alice, method,
			"/api/v1/conversations/"+f.conv.ID+"/messages/"+f.targetID+"/reactions/"+emoji, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var out reactionChangeResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
		return out
	}

	// Add pushes (1/6).
	c1 := react(http.MethodPut, "+1")
	require.True(t, c1.Changed)
	notices := spy.noticesForType(messages.TypeReactionNotice)
	require.Len(t, notices, 1)
	assert.Equal(t, "add", notices[0].SM.Metadata[messages.MetadataReactionOp])

	// No-op add pushes nothing.
	cNoop := react(http.MethodPut, "+1")
	assert.False(t, cNoop.Changed)
	assert.Empty(t, cNoop.Pushed)
	assert.Empty(t, spy.noticesForType(messages.TypeReactionNotice))

	// Remove pushes (2/6).
	c2 := react(http.MethodDelete, "+1")
	require.True(t, c2.Changed)
	notices = spy.noticesForType(messages.TypeReactionNotice)
	require.Len(t, notices, 1)
	assert.Equal(t, "remove", notices[0].SM.Metadata[messages.MetadataReactionOp])
	assert.Contains(t, notices[0].Msg, "removed")

	// Changes 3..6 within 10 minutes all push.
	for _, step := range []struct{ method, emoji string }{
		{http.MethodPut, "rocket"},
		{http.MethodDelete, "rocket"},
		{http.MethodPut, "tada"},
		{http.MethodDelete, "tada"},
	} {
		ch := react(step.method, step.emoji)
		require.True(t, ch.Changed)
		require.Len(t, spy.noticesForType(messages.TypeReactionNotice), 1)
	}

	// 7th change within 10 minutes: mints history row but NO notice.
	c7 := react(http.MethodPut, "eyes")
	require.True(t, c7.Changed)
	assert.NotEmpty(t, c7.HistoryMessageID, "7th change must still mint history row")
	assert.Empty(t, spy.noticesForType(messages.TypeReactionNotice), "7th change must be throttled")
	require.Len(t, c7.Pushed, 1)
	assert.Equal(t, "throttled", c7.Pushed[0].State)
}

func TestChatReactions_HeldNoticeRedriveAndDeletedExcerptOmission(t *testing.T) {
	ctx := context.Background()
	f := setupReactionTest(t)
	setChatReactionsExperiment(t, f.srv, true)
	spy := &reactionNoticeSpyDispatcher{srv: f.srv, t: t}
	f.srv.SetDispatcher(spy)

	ag := createRunningReactionAgent(t, f.s, f.project.ID, f.alice.ID, "redrive-bot", store.MessageModeProject)
	_, err := f.db.Exec(`UPDATE agents SET run_id = ? WHERE id = ?`, ag.RunID, ag.ID)
	require.NoError(t, err)
	rs := webchat.MessageReactionStoreFrom(f.wcs)
	require.NotNil(t, rs)
	require.NoError(t, rs.RecordMessageRecipients(ctx, f.targetID, []webchat.MessageRecipient{
		{MessageID: f.targetID, AgentID: ag.ID, Via: "primary"},
	}))

	// Put the agent behind a real delivery hold (hold_kind=ready) so
	// holdOrDispatch queues incoming reaction notices into awaiting_session.
	seedHoldMsg := &store.Message{
		ID:             api.NewUUID(),
		ProjectID:      f.project.ID,
		Sender:         "user:" + f.alice.Email,
		SenderID:       f.alice.ID,
		Recipient:      "agent:" + ag.Slug,
		RecipientID:    ag.ID,
		AgentID:        ag.ID,
		Msg:            "initial message establishing delivery hold",
		Type:           messages.TypeInstruction,
		DispatchState:  store.MessageDispatchPending,
		Channel:        "web",
		ConversationID: f.conv.ID,
		CreatedAt:      time.Now().UTC().Add(-2 * time.Second),
	}
	require.NoError(t, f.s.CreateMessage(ctx, seedHoldMsg))
	heldSeed, err := f.srv.holdMessageAwaitingReady(ctx, ag, seedHoldMsg.ID, seedHoldMsg)
	require.NoError(t, err)
	require.True(t, heldSeed, "seed message must establish active delivery hold")

	// React (+1) while hold is active -> notice must be queued as awaiting_session, not dispatched yet.
	rec1 := doRequestAsUser(t, f.srv, f.alice, http.MethodPut,
		"/api/v1/conversations/"+f.conv.ID+"/messages/"+f.targetID+"/reactions/+1", nil)
	require.Equal(t, http.StatusOK, rec1.Code, rec1.Body.String())
	var ch1 reactionChangeResponse
	require.NoError(t, json.Unmarshal(rec1.Body.Bytes(), &ch1))
	require.Len(t, ch1.Pushed, 1)
	assert.Equal(t, store.MessageDispatchPending, ch1.Pushed[0].State)
	assert.Empty(t, spy.noticesForType(messages.TypeReactionNotice), "held notice must not dispatch before redrive")

	// Verify the persisted notice row is awaiting_session and carries no target content in stored Msg.
	allMsgs, err := f.s.ListMessages(ctx, store.MessageFilter{ConversationID: f.conv.ID}, store.ListOptions{Limit: 50})
	require.NoError(t, err)
	var notice1 *store.Message
	for i := range allMsgs.Items {
		if allMsgs.Items[i].Type == messages.TypeReactionNotice {
			cp := allMsgs.Items[i]
			notice1 = &cp
		}
	}
	require.NotNil(t, notice1)
	assert.Equal(t, store.MessageDispatchAwaitingSession, notice1.DispatchState)
	assert.Equal(t, ag.ID, notice1.RecipientID)
	assert.NotContains(t, notice1.Msg, "migrate the reactions subsystem", "stored notice body must not persist target content")

	// Agent becomes ready (running + idle) and the real redrive runner drains the held queue.
	require.NoError(t, f.s.UpdateAgentStatus(ctx, ag.ID, store.AgentStatusUpdate{
		Phase:    string(state.PhaseRunning),
		Activity: "idle",
	}))
	f.srv.redriveAgentHeldMessagesOnce(ctx, ag.ID)
	dispatched1 := spy.noticesForType(messages.TypeReactionNotice)
	require.Len(t, dispatched1, 1)
	assert.Equal(t, "add", dispatched1[0].SM.Metadata[messages.MetadataReactionOp])
	assert.Equal(t, f.targetID, dispatched1[0].SM.Metadata[messages.MetadataReactionTargetID])
	assert.Equal(t, ch1.HistoryMessageID, dispatched1[0].SM.Metadata[messages.MetadataReactionEventID])
	assert.Contains(t, dispatched1[0].SM.Msg, "Plan: migrate the reactions subsystem", "live target excerpt must be computed on redrive")
	assert.Contains(t, dispatched1[0].SM.DeliveryText, "reaction_target_id")

	// Second agent behind a fresh delivery hold (Activity="" so not ready yet):
	// react (rocket), then soft-delete the target BEFORE redrive -> excerpt must be omitted.
	ag2 := createRunningReactionAgent(t, f.s, f.project.ID, f.alice.ID, "redrive-bot-del", store.MessageModeProject)
	_, err = f.db.Exec(`UPDATE agents SET run_id = ? WHERE id = ?`, ag2.RunID, ag2.ID)
	require.NoError(t, err)
	require.NoError(t, rs.RecordMessageRecipients(ctx, f.targetID, []webchat.MessageRecipient{
		{MessageID: f.targetID, AgentID: ag2.ID, Via: "mention"},
	}))
	seedHoldMsg2 := &store.Message{
		ID:             api.NewUUID(),
		ProjectID:      f.project.ID,
		Sender:         "user:" + f.alice.Email,
		SenderID:       f.alice.ID,
		Recipient:      "agent:" + ag2.Slug,
		RecipientID:    ag2.ID,
		AgentID:        ag2.ID,
		Msg:            "second hold seed",
		Type:           messages.TypeInstruction,
		DispatchState:  store.MessageDispatchPending,
		Channel:        "web",
		ConversationID: f.conv.ID,
		CreatedAt:      time.Now().UTC(),
	}
	require.NoError(t, f.s.CreateMessage(ctx, seedHoldMsg2))
	heldSeed2, err := f.srv.holdMessageAwaitingReady(ctx, ag2, seedHoldMsg2.ID, seedHoldMsg2)
	require.NoError(t, err)
	require.True(t, heldSeed2)

	rec2 := doRequestAsUser(t, f.srv, f.alice, http.MethodPut,
		"/api/v1/conversations/"+f.conv.ID+"/messages/"+f.targetID+"/reactions/rocket", nil)
	require.Equal(t, http.StatusOK, rec2.Code, rec2.Body.String())
	// ag (no hold) gets live notice; ag2 (active hold) must NOT dispatch yet.
	for _, n := range spy.noticesForType(messages.TypeReactionNotice) {
		assert.NotEqual(t, ag2.ID, n.AgentID, "held ag2 notice must not dispatch before redrive")
	}

	starStore := webchat.MessageStarStoreFrom(f.wcs)
	require.NotNil(t, starStore)
	_, _, err = starStore.MarkMessageDeletedAndClearDependents(ctx, f.targetID, time.Now().UTC())
	require.NoError(t, err)

	require.NoError(t, f.s.UpdateAgentStatus(ctx, ag2.ID, store.AgentStatusUpdate{
		Phase:    string(state.PhaseRunning),
		Activity: "idle",
	}))
	f.srv.redriveAgentHeldMessagesOnce(ctx, ag2.ID)
	dispatched2 := spy.noticesForType(messages.TypeReactionNotice)
	require.Len(t, dispatched2, 1)
	assert.Equal(t, ag2.ID, dispatched2[0].AgentID)
	assert.Equal(t, f.targetID, dispatched2[0].SM.Metadata[messages.MetadataReactionTargetID])
	assert.Equal(t, "rocket", dispatched2[0].SM.Metadata[messages.MetadataReactionName])
	assert.NotContains(t, dispatched2[0].SM.Msg, "Plan: migrate the reactions subsystem", "deleted target excerpt must be omitted on redrive")
}

func TestChatReactions_NoticesExcludedFromCanonicalWatchAndWebHistory(t *testing.T) {
	ctx := context.Background()
	f := setupReactionTest(t)
	setReactionAndWatchExperiments(t, f.srv)
	spy := &reactionNoticeSpyDispatcher{srv: f.srv, t: t}
	f.srv.SetDispatcher(spy)

	ag := createRunningReactionAgent(t, f.s, f.project.ID, f.alice.ID, "filter-bot", store.MessageModeProject)
	rs := webchat.MessageReactionStoreFrom(f.wcs)
	require.NotNil(t, rs)
	require.NoError(t, rs.RecordMessageRecipients(ctx, f.targetID, []webchat.MessageRecipient{
		{MessageID: f.targetID, AgentID: ag.ID, Via: "primary"},
	}))

	// React -> mints 1 TypeReaction history row + 1 TypeReactionNotice row (delivered to ag).
	rec := doRequestAsUser(t, f.srv, f.alice, http.MethodPut,
		"/api/v1/conversations/"+f.conv.ID+"/messages/"+f.targetID+"/reactions/+1", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Len(t, spy.noticesForType(messages.TypeReactionNotice), 1, "notice must be delivered to recipient")

	// Locate the notice row ID in store.
	rawList, err := f.s.ListMessages(ctx, store.MessageFilter{ConversationID: f.conv.ID}, store.ListOptions{Limit: 50})
	require.NoError(t, err)
	var noticeID string
	for _, m := range rawList.Items {
		if m.Type == messages.TypeReactionNotice {
			noticeID = m.ID
		}
	}
	require.NotEmpty(t, noticeID)

	// 1. Canonical list: includes TypeReaction, excludes TypeReactionNotice.
	listRec := doRequestAsUser(t, f.srv, f.alice, http.MethodGet,
		"/api/v1/conversations/"+f.conv.ID+"/messages", nil)
	require.Equal(t, http.StatusOK, listRec.Code, listRec.Body.String())
	var listResp store.ListResult[store.Message]
	require.NoError(t, json.Unmarshal(listRec.Body.Bytes(), &listResp))
	hasHistory := false
	for _, m := range listResp.Items {
		assert.NotEqual(t, messages.TypeReactionNotice, m.Type, "canonical list must exclude notices")
		if m.Type == messages.TypeReaction {
			hasHistory = true
		}
	}
	assert.True(t, hasHistory, "canonical list must include TypeReaction history row")

	// 2. Canonical get and reactions detail on notice row -> 404.
	getRec := doRequestAsUser(t, f.srv, f.alice, http.MethodGet,
		"/api/v1/conversations/"+f.conv.ID+"/messages/"+noticeID, nil)
	assert.Equal(t, http.StatusNotFound, getRec.Code, "canonical get must exclude notices")
	detailRec := doRequestAsUser(t, f.srv, f.alice, http.MethodGet,
		"/api/v1/conversations/"+f.conv.ID+"/messages/"+noticeID+"/reactions", nil)
	assert.Equal(t, http.StatusNotFound, detailRec.Code, "reactions detail route must return 404 on notice rows")

	// 3. Watch feed: includes TypeReaction, excludes TypeReactionNotice.
	watchRec := doRequestAsUser(t, f.srv, f.alice, http.MethodGet,
		"/api/v1/conversations/"+f.conv.ID+"/watch?start=beginning&filter=all&wait=0s", nil)
	require.Equal(t, http.StatusOK, watchRec.Code, watchRec.Body.String())
	var watchResp conversationWatchResponse
	require.NoError(t, json.Unmarshal(watchRec.Body.Bytes(), &watchResp))
	watchHasHistory := false
	for _, ev := range watchResp.Events {
		require.NotNil(t, ev.Data)
		assert.NotEqual(t, messages.TypeReactionNotice, ev.Data.Type, "watch feed must exclude notices")
		if ev.Data.Type == messages.TypeReaction {
			watchHasHistory = true
		}
	}
	assert.True(t, watchHasHistory, "watch feed must include TypeReaction history row")

	// 4. Web chat history: excludes both TypeReaction and TypeReactionNotice.
	webRec := doRequestAsUser(t, f.srv, f.alice, http.MethodGet,
		"/api/v1/chat/conversations/"+f.topicID+"/messages", nil)
	require.Equal(t, http.StatusOK, webRec.Code, webRec.Body.String())
	var webHist chatHistoryResponse
	require.NoError(t, json.Unmarshal(webRec.Body.Bytes(), &webHist))
	require.Len(t, webHist.Messages, 1, "web history must exclude both reaction and notice rows")
	assert.Equal(t, f.targetID, webHist.Messages[0].ID)

	// 5. Web around-anchor on a TypeReactionNotice row -> 404 message_unavailable.
	aroundRec := doRequestAsUser(t, f.srv, f.alice, http.MethodGet,
		"/api/v1/chat/conversations/"+f.topicID+"/messages?around="+noticeID, nil)
	assert.Equal(t, http.StatusNotFound, aroundRec.Code, "web around-anchor must reject reaction notice rows")

	// 6. DM latest message and unread: a TypeReactionNotice row in a DM must
	// not become the DM's latest message or mark the DM unread.
	dmKey, err := messages.DMConversationKey("user", f.alice.ID, "agent", ag.ID)
	require.NoError(t, err)
	dmSendRec := doRequestAsUser(t, f.srv, f.alice, http.MethodPost,
		"/api/v1/chat/conversations/"+dmKey+"/messages",
		map[string]any{"content": "dm message before reaction"})
	require.Equal(t, http.StatusCreated, dmSendRec.Code, dmSendRec.Body.String())
	var dmSendResp chatMessageResponse
	require.NoError(t, json.Unmarshal(dmSendRec.Body.Bytes(), &dmSendResp))
	dmMsg, err := f.s.GetMessage(ctx, dmSendResp.ID)
	require.NoError(t, err)
	spy.take()

	// React to the DM message -> mints TypeReaction + TypeReactionNotice in the DM conversation.
	dmReactRec := doRequestAsUser(t, f.srv, f.alice, http.MethodPut,
		"/api/v1/conversations/"+dmMsg.ConversationID+"/messages/"+dmMsg.ID+"/reactions/+1", nil)
	require.Equal(t, http.StatusOK, dmReactRec.Code, dmReactRec.Body.String())
	require.Len(t, spy.noticesForType(messages.TypeReactionNotice), 1)

	// LatestMessagesByConversationIDs with nativeDMMessageScope must still point to dmMsg.ID.
	latestByConv, err := f.s.LatestMessagesByConversationIDs(ctx, []string{dmMsg.ConversationID}, nativeDMMessageScope)
	require.NoError(t, err)
	require.Contains(t, latestByConv, dmMsg.ConversationID)
	assert.Equal(t, dmMsg.ID, latestByConv[dmMsg.ConversationID].ID, "reaction notice must not become DM latest message")

	// conversationRecentMessages must return only dmMsg, never the reaction or notice rows.
	recentDM, err := f.srv.conversationRecentMessages(ctx, dmKey, true, f.wcs, 5)
	require.NoError(t, err)
	require.Len(t, recentDM, 1)
	assert.Equal(t, dmMsg.ID, recentDM[0].ID)

	// DM unread state: alice's read watermark was advanced on send; the reaction
	// notice must not advance webchat_dm.last_message_id or mark the DM unread.
	dms, err := f.wcs.ListDMs(ctx, f.alice.ID)
	require.NoError(t, err)
	for _, dm := range dms {
		if dm.ConversationKey == dmKey {
			assert.Equal(t, dmMsg.ID, dm.LastMessageID, "reaction notice must not advance DM last_message_id")
		}
	}
	readStates, err := f.wcs.GetReadStates(ctx, f.alice.ID, []string{dmKey})
	require.NoError(t, err)
	for _, rsState := range readStates {
		if rsState.ConversationKey == dmKey {
			assert.Equal(t, dmMsg.ID, rsState.LastReadMessageID)
		}
	}
}

type reactionWakeSpyDispatcher struct {
	wakeTrackingDispatcher
	store    store.Store
	mu       sync.Mutex
	messages []dispatchedReactionNotice
}

func (d *reactionWakeSpyDispatcher) DispatchAgentStart(ctx context.Context, agent *store.Agent, prompt string, cont bool) error {
	if err := d.wakeTrackingDispatcher.DispatchAgentStart(ctx, agent, prompt, cont); err != nil {
		return err
	}
	if d.store != nil && agent != nil {
		_ = d.store.UpdateAgentStatus(ctx, agent.ID, store.AgentStatusUpdate{
			Phase:    string(state.PhaseRunning),
			Activity: "idle",
		})
	}
	return nil
}

func (d *reactionWakeSpyDispatcher) DispatchAgentMessage(ctx context.Context, agent *store.Agent, msg string, interrupt bool, sm *messages.StructuredMessage) error {
	if err := d.wakeTrackingDispatcher.DispatchAgentMessage(ctx, agent, msg, interrupt, sm); err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	var cp *messages.StructuredMessage
	if sm != nil {
		c := *sm
		if sm.Metadata != nil {
			c.Metadata = make(map[string]string, len(sm.Metadata))
			for k, v := range sm.Metadata {
				c.Metadata[k] = v
			}
		}
		cp = &c
	}
	d.messages = append(d.messages, dispatchedReactionNotice{
		AgentID:   agent.ID,
		AgentSlug: agent.Slug,
		Msg:       msg,
		SM:        cp,
	})
	return nil
}

func (d *reactionWakeSpyDispatcher) notices() []dispatchedReactionNotice {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []dispatchedReactionNotice
	for _, m := range d.messages {
		if m.SM != nil && m.SM.Type == messages.TypeReactionNotice {
			out = append(out, m)
		}
	}
	return out
}

func TestChatReactions_PushAutoWakeTransitionsPendingToDispatched(t *testing.T) {
	for _, reason := range []state.SuspendReason{state.SuspendReasonIdle, state.SuspendReasonStalled} {
		t.Run(string(reason), func(t *testing.T) {
			ctx := context.Background()
			f := setupReactionTest(t)
			t.Cleanup(func() { f.srv.autoWakeWork.wg.Wait() })

			fake := newFakeHubSettingStore()
			fake.seed("experiments", json.RawMessage(fmt.Sprintf(`{"overrides":{%q:true,%q:true}}`,
				experiments.ChatReactions, experiments.IdleSuspend)))
			ops := NewOperationalSettings(fake, emptyKoanf(), emptyKoanf())
			_, err := ops.Refresh(ctx)
			require.NoError(t, err)
			f.srv.SetOperationalSettings(ops)

			disp := &reactionWakeSpyDispatcher{store: f.s}
			f.srv.SetDispatcher(disp)

			broker := &store.RuntimeBroker{
				ID:     api.NewUUID(),
				Name:   "Reaction Wake Broker",
				Slug:   "rx-wake-broker-" + api.NewUUID()[:8],
				Status: store.BrokerStatusOnline,
			}
			require.NoError(t, f.s.CreateRuntimeBroker(ctx, broker))
			require.NoError(t, f.s.AddProjectProvider(ctx, &store.ProjectProvider{
				ProjectID:  f.project.ID,
				BrokerID:   broker.ID,
				BrokerName: broker.Name,
				Status:     store.BrokerStatusOnline,
			}))

			ag := &store.Agent{
				ID:              api.NewUUID(),
				Slug:            "wake-bot-" + string(reason),
				Name:            "Wake Bot",
				ProjectID:       f.project.ID,
				OwnerID:         f.alice.ID,
				Phase:           string(state.PhaseRunning),
				RuntimeBrokerID: broker.ID,
				MessageMode:     store.MessageModeProject,
			}
			require.NoError(t, f.s.CreateAgent(ctx, ag))
			require.NoError(t, f.s.UpdateAgentStatus(ctx, ag.ID, store.AgentStatusUpdate{
				Phase:         string(state.PhaseSuspended),
				SuspendReason: string(reason),
			}))

			agentMsg := &store.Message{
				ID:             api.NewUUID(),
				ProjectID:      f.project.ID,
				Sender:         "agent:" + ag.Slug,
				SenderID:       ag.ID,
				Recipient:      "thread:" + f.topicID,
				Msg:            "Plan awaiting approval",
				Type:           messages.TypeChat,
				DispatchState:  store.MessageDispatchNoRecipient,
				Channel:        "web",
				ConversationID: f.conv.ID,
			}
			require.NoError(t, f.s.CreateMessage(ctx, agentMsg))

			rec := doRequestAsUser(t, f.srv, f.alice, http.MethodPut,
				"/api/v1/conversations/"+f.conv.ID+"/messages/"+agentMsg.ID+"/reactions/+1", nil)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

			// Drain the background auto-wake worker.
			f.srv.autoWakeWork.wg.Wait()

			assert.Equal(t, 1, len(disp.getStartCalls()), "suspended recipient must be auto-woken once")
			notices := disp.notices()
			require.Len(t, notices, 1, "exactly one reaction notice must be delivered after auto-wake")
			assert.Equal(t, ag.ID, notices[0].AgentID)

			// Verify the persisted notice row transitioned pending -> dispatched.
			allMsgs, err := f.s.ListMessages(ctx, store.MessageFilter{ConversationID: f.conv.ID}, store.ListOptions{Limit: 50})
			require.NoError(t, err)
			var noticeRow *store.Message
			for i := range allMsgs.Items {
				if allMsgs.Items[i].Type == messages.TypeReactionNotice {
					cp := allMsgs.Items[i]
					noticeRow = &cp
				}
			}
			require.NotNil(t, noticeRow)
			assert.Equal(t, store.MessageDispatchDispatched, noticeRow.DispatchState,
				"auto-woken reaction notice must transition pending -> dispatched after delivery")

			// Stuck-pending sweep with a future cutoff must NOT expire this delivered notice.
			expired, err := f.s.ExpireAndListStuckPendingMessages(ctx, time.Now().UTC().Add(time.Hour), store.MessageExpiredStuckPendingReason)
			require.NoError(t, err)
			assert.Empty(t, expired, "dispatched reaction notice must not be expired by stuck-pending sweep")
		})
	}
}

func TestChatReactions_PushRecipients_EndToEndSendPaths(t *testing.T) {
	ctx := context.Background()
	f := setupReactionTest(t)
	setChatReactionsExperiment(t, f.srv, true)
	spy := &reactionNoticeSpyDispatcher{srv: f.srv, t: t}
	f.srv.SetDispatcher(spy)

	senderAg := createRunningReactionAgent(t, f.s, f.project.ID, f.alice.ID, "sender-bot", store.MessageModeProject)
	workerAg := createRunningReactionAgent(t, f.s, f.project.ID, f.alice.ID, "worker-bot", store.MessageModeProject)
	defaultAg := createRunningReactionAgent(t, f.s, f.project.ID, f.alice.ID, "default-bot", store.MessageModeProject)
	uninvolvedAg := createRunningReactionAgent(t, f.s, f.project.ID, f.alice.ID, "bystander-bot", store.MessageModeProject)
	_ = uninvolvedAg

	defSlug := defaultAg.Slug
	defID := defaultAg.ID
	require.NoError(t, f.wcs.UpdateTopic(ctx, f.topicID, webchat.TopicUpdate{
		DefaultAgent:   &defSlug,
		DefaultAgentID: &defID,
	}))
	rs := webchat.MessageReactionStoreFrom(f.wcs)
	require.NotNil(t, rs)

	senderTok, err := f.srv.GenerateAgentToken(senderAg.ID, senderAg.ProjectID, nil, AgentRoleBaseline, nil)
	require.NoError(t, err)

	postOutbound := func(body map[string]any) string {
		t.Helper()
		raw, mErr := json.Marshal(body)
		require.NoError(t, mErr)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+senderAg.ID+"/outbound-message", strings.NewReader(string(raw)))
		req.Header.Set("Authorization", "Bearer "+senderTok)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		f.srv.Handler().ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var resp map[string]any
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		id, _ := resp["message_id"].(string)
		require.NotEmpty(t, id, "outbound-message must return message_id: %s", w.Body.String())
		return id
	}

	// 1. Agent thread post WITH a lead-off @mention -> worker-bot recorded (via=mention), default-bot excluded.
	msgLeadID := postOutbound(map[string]any{
		"conversation_ref": "conv:" + f.conv.ID,
		"msg":              "@worker-bot please review this patch",
	})
	spy.take()
	recips1, err := rs.ListMessageRecipients(ctx, msgLeadID)
	require.NoError(t, err)
	require.Len(t, recips1, 1, "agent thread post with lead-off @mention must record only mentioned agent")
	assert.Equal(t, workerAg.ID, recips1[0].AgentID)
	assert.Equal(t, "mention", recips1[0].Via)

	rec1 := doRequestAsUser(t, f.srv, f.alice, http.MethodPut,
		"/api/v1/conversations/"+f.conv.ID+"/messages/"+msgLeadID+"/reactions/+1", nil)
	require.Equal(t, http.StatusOK, rec1.Code, rec1.Body.String())
	notices := spy.noticesForType(messages.TypeReactionNotice)
	require.Len(t, notices, 2, "sender-bot + worker-bot must receive notices; default-bot excluded")
	assert.ElementsMatch(t, []string{senderAg.ID, workerAg.ID}, []string{notices[0].AgentID, notices[1].AgentID})

	// 2. Agent thread post WITHOUT a lead-off mention -> default-bot woken and recorded (via=default-agent).
	msgDefID := postOutbound(map[string]any{
		"conversation_ref": "conv:" + f.conv.ID,
		"msg":              "status update with no mentions",
	})
	spy.take()
	recips2, err := rs.ListMessageRecipients(ctx, msgDefID)
	require.NoError(t, err)
	require.Len(t, recips2, 1, "agent thread post without mentions must record default-agent")
	assert.Equal(t, defaultAg.ID, recips2[0].AgentID)
	assert.Equal(t, "default-agent", recips2[0].Via)

	rec2 := doRequestAsUser(t, f.srv, f.alice, http.MethodPut,
		"/api/v1/conversations/"+f.conv.ID+"/messages/"+msgDefID+"/reactions/rocket", nil)
	require.Equal(t, http.StatusOK, rec2.Code, rec2.Body.String())
	notices = spy.noticesForType(messages.TypeReactionNotice)
	require.Len(t, notices, 2, "sender-bot + default-bot must receive notices")
	assert.ElementsMatch(t, []string{senderAg.ID, defaultAg.ID}, []string{notices[0].AgentID, notices[1].AgentID})

	// 3. Human chat-v2 send with NON-lead-off @mention and default agent set -> BOTH default-bot and worker-bot recorded and notified.
	sendRec3 := doRequestAsUser(t, f.srv, f.alice, http.MethodPost,
		"/api/v1/chat/conversations/"+f.topicID+"/messages",
		map[string]any{"content": "hey team, loop in @worker-bot on this"})
	require.Equal(t, http.StatusCreated, sendRec3.Code, sendRec3.Body.String())
	var sendResp3 chatMessageResponse
	require.NoError(t, json.Unmarshal(sendRec3.Body.Bytes(), &sendResp3))
	spy.take()

	recips3, err := rs.ListMessageRecipients(ctx, sendResp3.ID)
	require.NoError(t, err)
	require.Len(t, recips3, 2, "non-lead-off human mention must record both default-agent and mention")
	recipByAgent3 := map[string]string{}
	for _, r := range recips3 {
		recipByAgent3[r.AgentID] = r.Via
	}
	assert.Equal(t, "default-agent", recipByAgent3[defaultAg.ID])
	assert.Equal(t, "mention", recipByAgent3[workerAg.ID])

	rec3 := doRequestAsUser(t, f.srv, f.alice, http.MethodPut,
		"/api/v1/conversations/"+f.conv.ID+"/messages/"+sendResp3.ID+"/reactions/tada", nil)
	require.Equal(t, http.StatusOK, rec3.Code, rec3.Body.String())
	notices = spy.noticesForType(messages.TypeReactionNotice)
	require.Len(t, notices, 2)
	assert.ElementsMatch(t, []string{defaultAg.ID, workerAg.ID}, []string{notices[0].AgentID, notices[1].AgentID})

	// 4. Agent-to-agent DM via ExecuteAgentDM -> peer recorded (via=direct) and notified when sender reacts.
	dmConvRes, err := messaging.ResolveOrCreateDMConversation(ctx, f.s, f.s, f.srv.messageLog, "agent", senderAg.ID, "agent", workerAg.ID)
	require.NoError(t, err)
	dmRes, dmErr := f.srv.ExecuteAgentDM(ctx, &AgentDMInput{
		SenderAgent:    senderAg,
		SenderIdentity: &storedAgentIdentity{agent: senderAg},
		TargetAgent:    workerAg,
		Msg:            "peer DM ping",
		Type:           messages.TypeInstruction,
		ConversationID: dmConvRes.ConversationID,
		ConvResult:     dmConvRes,
		ProjectID:      f.project.ID,
	})
	require.Nil(t, dmErr)
	require.NotEmpty(t, dmRes.MessageID)
	spy.take()

	recips4, err := rs.ListMessageRecipients(ctx, dmRes.MessageID)
	require.NoError(t, err)
	require.Len(t, recips4, 1)
	assert.Equal(t, workerAg.ID, recips4[0].AgentID)
	assert.Equal(t, "direct", recips4[0].Via)

	dmReactReq := httptest.NewRequest(http.MethodPut,
		"/api/v1/conversations/"+dmConvRes.ConversationID+"/messages/"+dmRes.MessageID+"/reactions/+1", nil)
	dmReactReq.Header.Set("Authorization", "Bearer "+senderTok)
	dmReactRec := httptest.NewRecorder()
	f.srv.Handler().ServeHTTP(dmReactRec, dmReactReq)
	require.Equal(t, http.StatusOK, dmReactRec.Code, dmReactRec.Body.String())
	notices = spy.noticesForType(messages.TypeReactionNotice)
	require.Len(t, notices, 1)
	assert.Equal(t, workerAg.ID, notices[0].AgentID)

	// 5. Direct POST /api/v1/agents/{id}/message with mentions -> primary (via=direct) and mention (via=mention) recorded and notified.
	directRec := doRequestAsUser(t, f.srv, f.alice, http.MethodPost,
		"/api/v1/agents/"+workerAg.ID+"/message",
		map[string]any{
			"message":  "direct ping @default-bot",
			"mentions": []string{defaultAg.Slug},
		})
	require.Equal(t, http.StatusOK, directRec.Code, directRec.Body.String())
	var directResp MessageDeliveryResponse
	require.NoError(t, json.Unmarshal(directRec.Body.Bytes(), &directResp))
	require.NotEmpty(t, directResp.MessageID)
	spy.take()

	recips5, err := rs.ListMessageRecipients(ctx, directResp.MessageID)
	require.NoError(t, err)
	require.Len(t, recips5, 2, "POST /agents/{id}/message with mentions must record both direct primary and mention")
	recipByAgent5 := map[string]string{}
	for _, r := range recips5 {
		recipByAgent5[r.AgentID] = r.Via
	}
	assert.Equal(t, "direct", recipByAgent5[workerAg.ID])
	assert.Equal(t, "mention", recipByAgent5[defaultAg.ID])

	directStored, err := f.s.GetMessage(ctx, directResp.MessageID)
	require.NoError(t, err)
	rec5 := doRequestAsUser(t, f.srv, f.alice, http.MethodPut,
		"/api/v1/conversations/"+directStored.ConversationID+"/messages/"+directStored.ID+"/reactions/eyes", nil)
	require.Equal(t, http.StatusOK, rec5.Code, rec5.Body.String())
	notices = spy.noticesForType(messages.TypeReactionNotice)
	require.Len(t, notices, 2)
	assert.ElementsMatch(t, []string{workerAg.ID, defaultAg.ID}, []string{notices[0].AgentID, notices[1].AgentID})
}

func TestChatReactions_NoticeFailureSkipsSenderWarnings(t *testing.T) {
	ctx := context.Background()
	f := setupReactionTest(t)

	agSender := createRunningReactionAgent(t, f.s, f.project.ID, f.alice.ID, "reactor-bot", store.MessageModeProject)
	agTarget := createRunningReactionAgent(t, f.s, f.project.ID, f.alice.ID, "target-bot", store.MessageModeProject)

	// Install a real ChannelEventPublisher before subscribing or constructing the
	// broker proxy so PublishUserMessage on the human-reactor branch actually emits
	// events rather than hitting noopEventPublisher.
	pub := NewChannelEventPublisher()
	t.Cleanup(pub.Close)
	f.srv.SetEventPublisher(pub)

	// Wire a real in-process event bus + recording dispatcher into MessageBrokerProxy
	// because publishDeliveryFailed / publishDeliveryUnconfirmed deliver warnings via
	// the dispatcher (dispatchMarkedAgentMessage), not the event bus.
	bus := eventbus.NewInProcessEventBus(slog.Default())
	t.Cleanup(func() { _ = bus.Close() })
	dispSpy := &reactionNoticeSpyDispatcher{srv: f.srv, t: t}
	f.srv.SetMessageBrokerProxy(NewMessageBrokerProxy(bus, f.s, pub, func() AgentDispatcher { return dispSpy }, slog.Default()))

	// Subscribe to the actual subject PublishUserMessage emits on for an agent-addressed
	// notice row (agent.<recipientID>.message) so any human-reactor failure rebroadcast
	// would be caught if the guard were absent.
	evCh, unsub := pub.Subscribe("agent." + agTarget.ID + ".message")
	defer unsub()

	agentNotice := &store.Message{
		ID:             api.NewUUID(),
		ProjectID:      f.project.ID,
		Sender:         "agent:" + agSender.Slug,
		SenderID:       agSender.ID,
		Recipient:      "agent:" + agTarget.Slug,
		RecipientID:    agTarget.ID,
		AgentID:        agTarget.ID,
		Msg:            "reactor-bot reacted 👍 (+1)",
		Type:           messages.TypeReactionNotice,
		DispatchState:  store.MessageDispatchFailed,
		Channel:        "web",
		ConversationID: f.conv.ID,
	}
	humanNotice := &store.Message{
		ID:             api.NewUUID(),
		ProjectID:      f.project.ID,
		Sender:         "user:" + f.alice.Email,
		SenderID:       f.alice.ID,
		Recipient:      "agent:" + agTarget.Slug,
		RecipientID:    agTarget.ID,
		AgentID:        agTarget.ID,
		Msg:            "Alice reacted 👍 (+1)",
		Type:           messages.TypeReactionNotice,
		DispatchState:  store.MessageDispatchFailed,
		Channel:        "web",
		ConversationID: f.conv.ID,
	}

	// Both helpers must be strict no-ops for TypeReactionNotice rows (no DELIVERY_FAILED / DELIVERY_UNCONFIRMED / SSE rebroadcast).
	f.srv.notifyStoredMessageSenderFailed(ctx, agTarget, agentNotice, "broker timeout")
	f.srv.notifyStoredMessageSenderUnconfirmed(ctx, agTarget, agentNotice)
	f.srv.notifyStoredMessageSenderFailed(ctx, agTarget, humanNotice, "broker timeout")
	f.srv.notifyStoredMessageSenderUnconfirmed(ctx, agTarget, humanNotice)

	assert.Empty(t, dispSpy.take(), "failed/unconfirmed TypeReactionNotice must not dispatch DELIVERY_FAILED or DELIVERY_UNCONFIRMED to agent reactor")

	select {
	case ev := <-evCh:
		t.Fatalf("unexpected agent message SSE event emitted for failed TypeReactionNotice: %+v", ev)
	default:
	}
}

func TestChatReactions_NoticesExcludedFromInteragentPanel(t *testing.T) {
	ctx := context.Background()
	f := setupReactionTest(t)
	setChatReactionsExperiment(t, f.srv, true)

	spy := &reactionNoticeSpyDispatcher{srv: f.srv, t: t}
	f.srv.SetDispatcher(spy)

	agA := createRunningReactionAgent(t, f.s, f.project.ID, f.alice.ID, "interagent-a", store.MessageModeProject)
	agB := createRunningReactionAgent(t, f.s, f.project.ID, f.alice.ID, "interagent-b", store.MessageModeProject)

	dmKey, err := messages.DMConversationKey("agent", agA.ID, "agent", agB.ID)
	require.NoError(t, err)
	dmConv := &store.Conversation{
		ID:          api.NewUUID(),
		Kind:        "direct",
		Surface:     "native",
		ExternalRef: dmKey,
	}
	require.NoError(t, f.s.CreateConversation(ctx, dmConv))

	// Real agent-to-agent message between agA and agB.
	dmMsg := &store.Message{
		ID:             api.NewUUID(),
		ProjectID:      f.project.ID,
		Sender:         "agent:" + agA.Slug,
		SenderID:       agA.ID,
		Recipient:      "agent:" + agB.Slug,
		RecipientID:    agB.ID,
		AgentID:        agB.ID,
		Msg:            "handoff ready",
		Type:           messages.TypeInstruction,
		Channel:        "web",
		ConversationID: dmConv.ID,
		DispatchState:  store.MessageDispatchDelivered,
	}
	require.NoError(t, f.s.CreateMessage(ctx, dmMsg))

	// agB reacts to agA's message, minting a TypeReactionNotice row with both
	// sender (agent:interagent-b) and recipient (agent:interagent-a) as agents.
	agBTok, err := f.srv.GenerateAgentToken(agB.ID, agB.ProjectID, nil, AgentRoleBaseline, nil)
	require.NoError(t, err)
	reactReq := httptest.NewRequest(http.MethodPut,
		"/api/v1/conversations/"+dmConv.ID+"/messages/"+dmMsg.ID+"/reactions/+1", nil)
	reactReq.Header.Set("Authorization", "Bearer "+agBTok)
	reactRec := httptest.NewRecorder()
	f.srv.Handler().ServeHTTP(reactRec, reactReq)
	require.Equal(t, http.StatusOK, reactRec.Code, reactRec.Body.String())

	// Confirm the notice row actually exists in storage.
	noticeList, err := f.s.ListMessages(ctx, store.MessageFilter{
		ConversationID: dmConv.ID,
		Type:           messages.TypeReactionNotice,
	}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, noticeList.Items, 1)
	noticeID := noticeList.Items[0].ID

	// Query the web inter-agent panel for agA (owned by alice).
	interagentKey := fmt.Sprintf("dm:agent:%s:user:%s", agA.ID, f.alice.ID)
	rec := doRequestAsUser(t, f.srv, f.alice, http.MethodGet,
		"/api/v1/chat/conversations/"+interagentKey+"/interagent", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var resp struct {
		Messages []struct {
			ID   string `json:"id"`
			Type string `json:"type"`
		} `json:"messages"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	var ids []string
	for _, m := range resp.Messages {
		ids = append(ids, m.ID)
		assert.NotEqual(t, messages.TypeReaction, m.Type)
		assert.NotEqual(t, messages.TypeReactionNotice, m.Type)
	}
	assert.Contains(t, ids, dmMsg.ID, "real inter-agent message must appear in inter-agent panel")
	assert.NotContains(t, ids, noticeID, "TypeReactionNotice must not appear in inter-agent panel")

	// Single-message inter-agent lookup for the notice ID must return 404.
	singleRec := doRequestAsUser(t, f.srv, f.alice, http.MethodGet,
		"/api/v1/chat/conversations/"+interagentKey+"/interagent?messageId="+noticeID, nil)
	assert.Equal(t, http.StatusNotFound, singleRec.Code, singleRec.Body.String())
}

func TestChatReactions_FallbackExcludesFailedAndNoRecipientTargets(t *testing.T) {
	ctx := context.Background()
	f := setupReactionTest(t)
	setChatReactionsExperiment(t, f.srv, true)

	spy := &reactionNoticeSpyDispatcher{srv: f.srv, t: t}
	f.srv.SetDispatcher(spy)

	ag := createRunningReactionAgent(t, f.s, f.project.ID, f.alice.ID, "fallback-target-bot", store.MessageModeProject)

	mkMsg := func(dispatchState, body string) *store.Message {
		m := &store.Message{
			ID:             api.NewUUID(),
			ProjectID:      f.project.ID,
			Sender:         "user:" + f.alice.Email,
			SenderID:       f.alice.ID,
			Recipient:      "agent:" + ag.Slug,
			RecipientID:    ag.ID,
			AgentID:        ag.ID,
			Msg:            body,
			Type:           messages.TypeInstruction,
			Channel:        "web",
			ConversationID: f.conv.ID,
			ThreadID:       f.topicID,
			DispatchState:  dispatchState,
		}
		require.NoError(t, f.s.CreateMessage(ctx, m))
		return m
	}

	failedMsg := mkMsg(store.MessageDispatchFailed, "unreachable override row")
	noRecipMsg := mkMsg(store.MessageDispatchNoRecipient, "unrouted row")
	deliveredMsg := mkMsg(store.MessageDispatchDelivered, "pre-feature delivered row")

	// Reacting to failed or no_recipient targets without recipient rows must not fall back to Recipient.
	for _, tc := range []struct {
		name string
		msg  *store.Message
	}{
		{"failed", failedMsg},
		{"no_recipient", noRecipMsg},
	} {
		spy.take()
		rec := doRequestAsUser(t, f.srv, f.alice, http.MethodPut,
			"/api/v1/conversations/"+f.conv.ID+"/messages/"+tc.msg.ID+"/reactions/+1", nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Empty(t, spy.noticesForType(messages.TypeReactionNotice),
			"%s target without recipient rows must not trigger fallback notice", tc.name)
	}

	// Control: a delivered target without recipient rows still uses the fallback.
	spy.take()
	rec := doRequestAsUser(t, f.srv, f.alice, http.MethodPut,
		"/api/v1/conversations/"+f.conv.ID+"/messages/"+deliveredMsg.ID+"/reactions/+1", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	notices := spy.noticesForType(messages.TypeReactionNotice)
	require.Len(t, notices, 1)
	assert.Equal(t, ag.ID, notices[0].AgentID)
}

func TestChatReactions_AgentReactorSSEAndRateLimit(t *testing.T) {
	ctx := context.Background()
	f := setupReactionTest(t)
	setChatReactionsExperiment(t, f.srv, true)

	// Install a real ChannelEventPublisher so SSE events from agent reactors are observed.
	pub := NewChannelEventPublisher()
	t.Cleanup(pub.Close)
	f.srv.SetEventPublisher(pub)

	allCh, unsubAll := pub.Subscribe(">")
	defer unsubAll()
	drainEvents := func() []Event {
		var out []Event
		for {
			select {
			case ev := <-allCh:
				out = append(out, ev)
			default:
				return out
			}
		}
	}

	ag := createRunningReactionAgent(t, f.s, f.project.ID, f.alice.ID, "sse-rl-agent", store.MessageModeProject)
	agTok, err := f.srv.GenerateAgentToken(ag.ID, ag.ProjectID, nil, AgentRoleBaseline, nil)
	require.NoError(t, err)

	doAsAgent := func(method, path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set("Authorization", "Bearer "+agTok)
		rec := httptest.NewRecorder()
		f.srv.Handler().ServeHTTP(rec, req)
		return rec
	}

	// 1. Agent reacts on a project thread: SSE event must carry actor.kind="agent" and actor.id=ag.ID.
	_ = drainEvents()
	threadReactPath := "/api/v1/conversations/" + f.conv.ID + "/messages/" + f.targetID + "/reactions/+1"
	rec := doAsAgent(http.MethodPut, threadReactPath)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	evs := drainEvents()
	var gotThreadEvt *ChatMessageReactionsEvent
	for _, ev := range evs {
		if ev.Subject == "project."+f.project.ID+".chat.message.reactions" {
			var parsed ChatMessageReactionsEvent
			require.NoError(t, json.Unmarshal(ev.Data, &parsed))
			gotThreadEvt = &parsed
		}
	}
	require.NotNil(t, gotThreadEvt, "expected live project chat.message.reactions SSE event for agent reactor")
	require.NotNil(t, gotThreadEvt.Actor)
	assert.Equal(t, "agent", gotThreadEvt.Actor.Kind)
	assert.Equal(t, ag.ID, gotThreadEvt.Actor.ID)
	assert.Equal(t, ag.Name, gotThreadEvt.Actor.Name)
	assert.Equal(t, "add", gotThreadEvt.Op)
	assert.Equal(t, "👍", gotThreadEvt.Emoji)
	require.Len(t, gotThreadEvt.Reactions.Items, 1)
	assert.False(t, gotThreadEvt.Reactions.Items[0].Mine, "SSE payload must omit per-viewer mine")

	// 2. Agent reacts on a user-agent DM: SSE event fans out to user.<alice>.chat.message.reactions
	//    with actor.kind="agent".
	dmKey, err := messages.DMConversationKey("user", f.alice.ID, "agent", ag.ID)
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
		ProjectID:      f.project.ID,
		Sender:         "user:" + f.alice.Email,
		SenderID:       f.alice.ID,
		Recipient:      "agent:" + ag.Slug,
		RecipientID:    ag.ID,
		AgentID:        ag.ID,
		Msg:            "check this dm",
		Type:           messages.TypeInstruction,
		Channel:        "web",
		ConversationID: dmConv.ID,
		ThreadID:       dmKey,
		DispatchState:  store.MessageDispatchDelivered,
	}
	require.NoError(t, f.s.CreateMessage(ctx, dmMsg))
	_ = drainEvents()
	rec = doAsAgent(http.MethodPut, "/api/v1/conversations/"+dmConv.ID+"/messages/"+dmMsg.ID+"/reactions/rocket")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var gotDMEvt *ChatMessageReactionsEvent
	for _, ev := range drainEvents() {
		if ev.Subject == "user."+f.alice.ID+".chat.message.reactions" {
			var parsed ChatMessageReactionsEvent
			require.NoError(t, json.Unmarshal(ev.Data, &parsed))
			gotDMEvt = &parsed
		}
	}
	require.NotNil(t, gotDMEvt, "expected live DM chat.message.reactions SSE event for agent reactor")
	require.NotNil(t, gotDMEvt.Actor)
	assert.Equal(t, "agent", gotDMEvt.Actor.Kind)
	assert.Equal(t, ag.ID, gotDMEvt.Actor.ID)

	// 3. Per-actor rate limit applies to agents too: freeze the clock, exhaust the
	//    60-write burst as the agent, assert 429 rate_limited with Retry-After, and
	//    confirm a human user retains an independent bucket.
	frozenNow := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	f.srv.reactionWriteLimiter = newReactionWriteLimiterWithClock(func() time.Time { return frozenNow })
	for i := 0; i < int(reactionWriteBurst); i++ {
		method := http.MethodPut
		if i%2 == 1 {
			method = http.MethodDelete
		}
		r := doAsAgent(method, threadReactPath)
		require.Equal(t, http.StatusOK, r.Code, "agent write %d should pass within burst: %s", i, r.Body.String())
	}
	limited := doAsAgent(http.MethodPut, threadReactPath)
	require.Equal(t, http.StatusTooManyRequests, limited.Code, limited.Body.String())
	assert.Contains(t, limited.Body.String(), ErrCodeRateLimited)
	assert.NotEmpty(t, limited.Header().Get("Retry-After"))

	// Human user alice uses a distinct ("user", alice.ID) bucket and is not throttled.
	humanRec := doRequestAsUser(t, f.srv, f.alice, http.MethodPut, threadReactPath, nil)
	assert.Equal(t, http.StatusOK, humanRec.Code, humanRec.Body.String())
}

func TestChatReactions_AgentDMAuthzAndAgentReactorNoticeFilter(t *testing.T) {
	ctx := context.Background()
	f := setupReactionTest(t)
	setChatReactionsExperiment(t, f.srv, true)

	spy := &reactionNoticeSpyDispatcher{srv: f.srv, t: t}
	f.srv.SetDispatcher(spy)

	doAsAgent := func(ag *store.Agent, method, path string) *httptest.ResponseRecorder {
		tok, err := f.srv.GenerateAgentToken(ag.ID, ag.ProjectID, nil, AgentRoleBaseline, nil)
		require.NoError(t, err)
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		f.srv.Handler().ServeHTTP(rec, req)
		return rec
	}

	// --- Part 1: Agent-to-agent DM peer authorization ---
	// Control (permitted): two project-mode agents share a canonical agent<->agent DM.
	projA := createRunningReactionAgent(t, f.s, f.project.ID, f.alice.ID, "dm-proj-a", store.MessageModeProject)
	projB := createRunningReactionAgent(t, f.s, f.project.ID, f.alice.ID, "dm-proj-b", store.MessageModeProject)
	okDMKey, err := messages.DMConversationKey("agent", projA.ID, "agent", projB.ID)
	require.NoError(t, err)
	okDMConv := &store.Conversation{
		ID:          api.NewUUID(),
		Kind:        "direct",
		Surface:     "native",
		ExternalRef: okDMKey,
	}
	require.NoError(t, f.s.CreateConversation(ctx, okDMConv))
	okDMMsg := &store.Message{
		ID:             api.NewUUID(),
		ProjectID:      f.project.ID,
		Sender:         "agent:" + projB.Slug,
		SenderID:       projB.ID,
		Recipient:      "agent:" + projA.Slug,
		RecipientID:    projA.ID,
		AgentID:        projA.ID,
		Msg:            "project dm message",
		Type:           messages.TypeInstruction,
		Channel:        "web",
		ConversationID: okDMConv.ID,
		ThreadID:       okDMKey,
		DispatchState:  store.MessageDispatchDelivered,
	}
	require.NoError(t, f.s.CreateMessage(ctx, okDMMsg))
	okReactPath := "/api/v1/conversations/" + okDMConv.ID + "/messages/" + okDMMsg.ID + "/reactions/+1"
	rec := doAsAgent(projA, http.MethodPut, okReactPath)
	require.Equal(t, http.StatusOK, rec.Code, "permitted agent<->agent DM PUT must succeed: %s", rec.Body.String())
	rec = doAsAgent(projA, http.MethodDelete, okReactPath)
	require.Equal(t, http.StatusOK, rec.Code, "permitted agent<->agent DM DELETE must succeed: %s", rec.Body.String())

	// Denied: two direct-mode agents with no parent edge share a canonical agent<->agent DM.
	directA := createRunningReactionAgent(t, f.s, f.project.ID, f.alice.ID, "dm-direct-a", store.MessageModeDirect)
	directB := createRunningReactionAgent(t, f.s, f.project.ID, f.alice.ID, "dm-direct-b", store.MessageModeDirect)
	deniedDMKey, err := messages.DMConversationKey("agent", directA.ID, "agent", directB.ID)
	require.NoError(t, err)
	deniedDMConv := &store.Conversation{
		ID:          api.NewUUID(),
		Kind:        "direct",
		Surface:     "native",
		ExternalRef: deniedDMKey,
	}
	require.NoError(t, f.s.CreateConversation(ctx, deniedDMConv))
	deniedDMMsg := &store.Message{
		ID:             api.NewUUID(),
		ProjectID:      f.project.ID,
		Sender:         "agent:" + directB.Slug,
		SenderID:       directB.ID,
		Recipient:      "agent:" + directA.Slug,
		RecipientID:    directA.ID,
		AgentID:        directA.ID,
		Msg:            "direct dm message",
		Type:           messages.TypeInstruction,
		Channel:        "web",
		ConversationID: deniedDMConv.ID,
		ThreadID:       deniedDMKey,
		DispatchState:  store.MessageDispatchDelivered,
	}
	require.NoError(t, f.s.CreateMessage(ctx, deniedDMMsg))
	deniedReactPath := "/api/v1/conversations/" + deniedDMConv.ID + "/messages/" + deniedDMMsg.ID + "/reactions/+1"
	for _, method := range []string{http.MethodPut, http.MethodDelete} {
		rec = doAsAgent(directA, method, deniedReactPath)
		require.Equal(t, http.StatusForbidden, rec.Code, "denied agent<->agent DM %s must return 403: %s", method, rec.Body.String())
		var errResp ErrorResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
		assert.Equal(t, ErrCodeMessageDenied, errResp.Error.Code)
		assert.Equal(t, "mode_direct_no_edge", errResp.Error.Details["reason"])
		assert.Equal(t, store.MessageModeDirect, errResp.Error.Details["senderMode"],
			"agent<->agent DM denial must report the agent's real senderMode")
		assert.Equal(t, store.MessageModeDirect, errResp.Error.Details["recipientMode"])
	}
	deniedHist, err := f.s.ListMessages(ctx, store.MessageFilter{
		ConversationID: deniedDMConv.ID,
		Type:           messages.TypeReaction,
	}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	assert.Empty(t, deniedHist.Items, "denied agent<->agent DM reaction must not mint any history row")

	// User-peer DM with MessageModeNone reports truthful senderMode="none" without a bogus recipientMode.
	noneAg := createRunningReactionAgent(t, f.s, f.project.ID, f.alice.ID, "dm-none-ag", store.MessageModeNone)
	userDMKey, err := messages.DMConversationKey("user", f.alice.ID, "agent", noneAg.ID)
	require.NoError(t, err)
	userDMConv := &store.Conversation{
		ID:          api.NewUUID(),
		Kind:        "direct",
		Surface:     "native",
		ExternalRef: userDMKey,
	}
	require.NoError(t, f.s.CreateConversation(ctx, userDMConv))
	userDMMsg := &store.Message{
		ID:             api.NewUUID(),
		ProjectID:      f.project.ID,
		Sender:         "user:" + f.alice.Email,
		SenderID:       f.alice.ID,
		Recipient:      "agent:" + noneAg.Slug,
		RecipientID:    noneAg.ID,
		AgentID:        noneAg.ID,
		Msg:            "hi disabled agent",
		Type:           messages.TypeInstruction,
		Channel:        "web",
		ConversationID: userDMConv.ID,
		ThreadID:       userDMKey,
		DispatchState:  store.MessageDispatchDelivered,
	}
	require.NoError(t, f.s.CreateMessage(ctx, userDMMsg))
	rec = doAsAgent(noneAg, http.MethodPut,
		"/api/v1/conversations/"+userDMConv.ID+"/messages/"+userDMMsg.ID+"/reactions/+1")
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	var noneErrResp ErrorResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &noneErrResp))
	assert.Equal(t, ErrCodeMessageDenied, noneErrResp.Error.Code)
	assert.Equal(t, store.MessageModeNone, noneErrResp.Error.Details["senderMode"])
	_, hasRecipMode := noneErrResp.Error.Details["recipientMode"]
	assert.False(t, hasRecipMode, "user-peer MessageModeNone denial must not report caller agent as recipientMode")

	// --- Part 2: Agent-reactor notice messaging-authz filter ---
	reactorAg := createRunningReactionAgent(t, f.s, f.project.ID, f.alice.ID, "notice-reactor", store.MessageModeProject)
	openSender := createRunningReactionAgent(t, f.s, f.project.ID, f.alice.ID, "notice-open-sender", store.MessageModeProject)
	closedSender := createRunningReactionAgent(t, f.s, f.project.ID, f.alice.ID, "notice-closed-sender", store.MessageModeDirect)

	// Control (permitted): reactorAg (project) reacts to openSender's (project) thread message -> notice dispatched.
	openMsg := &store.Message{
		ID:             api.NewUUID(),
		ProjectID:      f.project.ID,
		Sender:         "agent:" + openSender.Slug,
		SenderID:       openSender.ID,
		Recipient:      "thread:" + f.topicID,
		Msg:            "open sender thread post",
		Type:           messages.TypeChat,
		Channel:        "web",
		ConversationID: f.conv.ID,
		ThreadID:       f.topicID,
		DispatchState:  store.MessageDispatchNoRecipient,
	}
	require.NoError(t, f.s.CreateMessage(ctx, openMsg))
	spy.take()
	rec = doAsAgent(reactorAg, http.MethodPut,
		"/api/v1/conversations/"+f.conv.ID+"/messages/"+openMsg.ID+"/reactions/+1")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var openResp reactionChangeResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &openResp))
	require.Len(t, openResp.Pushed, 1)
	assert.Equal(t, openSender.Slug, openResp.Pushed[0].Agent)
	assert.Equal(t, store.MessageDispatchPending, openResp.Pushed[0].State)
	openNotices := spy.noticesForType(messages.TypeReactionNotice)
	require.Len(t, openNotices, 1)
	assert.Equal(t, openSender.ID, openNotices[0].AgentID)

	// Denied: reactorAg (project) reacts to closedSender's (direct, no parent edge) thread message -> unauthorized, no notice.
	closedMsg := &store.Message{
		ID:             api.NewUUID(),
		ProjectID:      f.project.ID,
		Sender:         "agent:" + closedSender.Slug,
		SenderID:       closedSender.ID,
		Recipient:      "thread:" + f.topicID,
		Msg:            "closed sender thread post",
		Type:           messages.TypeChat,
		Channel:        "web",
		ConversationID: f.conv.ID,
		ThreadID:       f.topicID,
		DispatchState:  store.MessageDispatchNoRecipient,
	}
	require.NoError(t, f.s.CreateMessage(ctx, closedMsg))
	spy.take()
	rec = doAsAgent(reactorAg, http.MethodPut,
		"/api/v1/conversations/"+f.conv.ID+"/messages/"+closedMsg.ID+"/reactions/+1")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var closedResp reactionChangeResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &closedResp))
	require.Len(t, closedResp.Pushed, 1)
	assert.Equal(t, closedSender.Slug, closedResp.Pushed[0].Agent)
	assert.Equal(t, "unauthorized", closedResp.Pushed[0].State)
	assert.Empty(t, spy.noticesForType(messages.TypeReactionNotice),
		"agent reactor must not dispatch reaction notice to an agent it may not message")
}

// reactionBlockingDispatcher blocks every message dispatch until release is
// closed (or the dispatch context ends), then fails it: a stand-in for
// recipients behind an unreachable broker.
type reactionBlockingDispatcher struct {
	noopDispatcher
	release chan struct{}
	started chan string
}

func (d *reactionBlockingDispatcher) DispatchAgentMessage(ctx context.Context, agent *store.Agent, _ string, _ bool, _ *messages.StructuredMessage) error {
	d.started <- agent.ID
	select {
	case <-d.release:
	case <-ctx.Done():
	}
	return errors.New("broker unreachable after deadline")
}

func TestChatReactions_WriteDoesNotWaitOnNoticeDelivery(t *testing.T) {
	ctx := context.Background()
	f := setupReactionTest(t)
	setChatReactionsExperiment(t, f.srv, true)
	pub := NewChannelEventPublisher()
	t.Cleanup(pub.Close)
	f.srv.SetEventPublisher(pub)
	evCh, unsub := pub.Subscribe(">")
	defer unsub()

	disp := &reactionBlockingDispatcher{release: make(chan struct{}), started: make(chan string, 8)}
	f.srv.SetDispatcher(disp)
	t.Cleanup(func() {
		select {
		case <-disp.release:
		default:
			close(disp.release)
		}
		waitReactionNoticeWork(t, f.srv)
	})

	ag1 := createRunningReactionAgent(t, f.s, f.project.ID, f.alice.ID, "slow-bot-1", store.MessageModeProject)
	ag2 := createRunningReactionAgent(t, f.s, f.project.ID, f.alice.ID, "slow-bot-2", store.MessageModeProject)
	target := &store.Message{
		ID:             api.NewUUID(),
		ProjectID:      f.project.ID,
		Sender:         "user:" + f.bob.Email,
		SenderID:       f.bob.ID,
		Recipient:      "thread:" + f.topicID,
		Msg:            "@slow-bot-1 @slow-bot-2 status?",
		Type:           messages.TypeChat,
		DispatchState:  store.MessageDispatchDispatched,
		Channel:        "web",
		ConversationID: f.conv.ID,
		ThreadID:       f.topicID,
	}
	require.NoError(t, f.s.CreateMessage(ctx, target))
	rs := webchat.MessageReactionStoreFrom(f.wcs)
	require.NotNil(t, rs)
	require.NoError(t, rs.RecordMessageRecipients(ctx, target.ID, []webchat.MessageRecipient{
		{MessageID: target.ID, AgentID: ag1.ID, Via: "mention"},
		{MessageID: target.ID, AgentID: ag2.ID, Via: "mention"},
	}))

	begin := time.Now()
	rec := doRequestAsUser(t, f.srv, f.alice, http.MethodPut,
		"/api/v1/conversations/"+f.conv.ID+"/messages/"+target.ID+"/reactions/+1", nil)
	elapsed := time.Since(begin)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Less(t, elapsed, 5*time.Second, "the write must not wait on notice delivery")

	var resp reactionChangeResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Len(t, resp.Pushed, 2)
	for _, p := range resp.Pushed {
		assert.Equal(t, store.MessageDispatchPending, p.State)
	}

	// The SSE update was published while delivery is still blocked.
	sawSSE := false
drain:
	for {
		select {
		case ev := <-evCh:
			if strings.HasSuffix(ev.Subject, ".chat.message.reactions") {
				sawSSE = true
			}
		default:
			break drain
		}
	}
	assert.True(t, sawSSE, "reactions SSE event must be published before notices are delivered")

	// Both deliveries run concurrently, and each row still settles.
	for i := 0; i < 2; i++ {
		select {
		case <-disp.started:
		case <-time.After(5 * time.Second):
			t.Fatal("notice delivery did not start in the background for every recipient")
		}
	}
	close(disp.release)
	waitReactionNoticeWork(t, f.srv)
	all, err := f.s.ListMessages(ctx, store.MessageFilter{ConversationID: f.conv.ID}, store.ListOptions{Limit: 100})
	require.NoError(t, err)
	notices := 0
	for _, m := range all.Items {
		if m.Type == messages.TypeReactionNotice {
			notices++
			assert.Equal(t, store.MessageDispatchFailed, m.DispatchState)
		}
	}
	assert.Equal(t, 2, notices)
}

func TestChatReactions_NoticeToStoppedOrSuspendedAgentIsRefused(t *testing.T) {
	ctx := context.Background()
	f := setupReactionTest(t)
	setChatReactionsExperiment(t, f.srv, true)
	spy := &reactionNoticeSpyDispatcher{srv: f.srv, t: t}
	f.srv.SetDispatcher(spy)

	for _, phase := range []state.Phase{state.PhaseStopped, state.PhaseSuspended} {
		t.Run(string(phase), func(t *testing.T) {
			ag := createRunningReactionAgent(t, f.s, f.project.ID, f.alice.ID, "gone-bot-"+string(phase), store.MessageModeProject)
			require.NoError(t, f.s.UpdateAgentStatus(ctx, ag.ID, store.AgentStatusUpdate{Phase: string(phase)}))
			target := &store.Message{
				ID:             api.NewUUID(),
				ProjectID:      f.project.ID,
				Sender:         "agent:" + ag.Slug,
				SenderID:       ag.ID,
				Recipient:      "thread:" + f.topicID,
				Msg:            "posted before stop",
				Type:           messages.TypeChat,
				DispatchState:  store.MessageDispatchNoRecipient,
				Channel:        "web",
				ConversationID: f.conv.ID,
			}
			require.NoError(t, f.s.CreateMessage(ctx, target))

			rec := doRequestAsUser(t, f.srv, f.alice, http.MethodPut,
				"/api/v1/conversations/"+f.conv.ID+"/messages/"+target.ID+"/reactions/+1", nil)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			var resp reactionChangeResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
			require.Len(t, resp.Pushed, 1)
			assert.Equal(t, store.MessageDispatchFailed, resp.Pushed[0].State)

			assert.Empty(t, spy.noticesForType(messages.TypeReactionNotice), "an unreachable agent must not be dispatched to")
			all, err := f.s.ListMessages(ctx, store.MessageFilter{ConversationID: f.conv.ID, AgentID: ag.ID}, store.ListOptions{Limit: 100})
			require.NoError(t, err)
			var row *store.Message
			for i := range all.Items {
				if all.Items[i].Type == messages.TypeReactionNotice {
					row = &all.Items[i]
				}
			}
			require.NotNil(t, row)
			assert.Equal(t, store.MessageDispatchFailed, row.DispatchState)
			require.NotNil(t, row.DispatchFailureReason)
			assert.Equal(t, agentUnreachableReason(string(phase)), *row.DispatchFailureReason)
		})
	}
}

func TestChatReactions_HistoryRowDeliveryEndpointReportsNoStatus(t *testing.T) {
	f := setupReactionTest(t)
	setExperimentOverrides(t, f.srv, map[string]bool{
		experiments.ChatReactions:         true,
		experiments.MessageDeliveryStatus: true,
	})

	rec := doRequestAsUser(t, f.srv, f.alice, http.MethodPut,
		"/api/v1/conversations/"+f.conv.ID+"/messages/"+f.targetID+"/reactions/+1", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var resp reactionChangeResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.NotEmpty(t, resp.HistoryMessageID)

	rr := doRequestAsUser(t, f.srv, f.alice, http.MethodGet, "/api/v1/messages/"+resp.HistoryMessageID+"/delivery", nil)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var got map[string]any
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &got))
	assert.Equal(t, store.MessageDispatchNoRecipient, got["dispatchState"])
	assert.Empty(t, got["deliveryStatus"], "a reaction history row must not report a failed delivery")
}
