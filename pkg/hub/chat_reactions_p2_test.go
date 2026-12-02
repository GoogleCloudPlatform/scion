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
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func setP2ReactionsExperiment(t *testing.T, srv *Server, enabled bool) {
	t.Helper()
	fake := newFakeHubSettingStore()
	fake.seed("experiments", json.RawMessage(fmt.Sprintf(`{"overrides":{%q:%t}}`, experiments.ChatReactions, enabled)))
	ops := NewOperationalSettings(fake, emptyKoanf(), emptyKoanf())
	_, err := ops.Refresh(context.Background())
	require.NoError(t, err)
	srv.SetOperationalSettings(ops)
}

type p2ReactionFixture struct {
	srv     *Server
	s       store.Store
	wcs     WebChatStore
	db      *sql.DB
	alice   *store.User
	bob     *store.User
	viewer  *store.User
	project *store.Project
	topicID string
	conv    *store.Conversation
	msgID   string
}

func setupP2ReactionFixture(t *testing.T, enableExperiment bool) *p2ReactionFixture {
	t.Helper()
	ctx := context.Background()
	srv, s, alice, bob, project := setupDemoPolicyTest(t)

	type dbProvider interface {
		DB() *sql.DB
	}
	p, ok := s.(dbProvider)
	require.True(t, ok)
	db := p.DB()
	wcs := NewWebChatStore(db, "sqlite")
	require.NoError(t, wcs.Init())
	srv.SetWebChatStore(wcs)
	setP2ReactionsExperiment(t, srv, enableExperiment)

	viewer := &store.User{
		ID:          api.NewUUID(),
		Email:       "p2-viewer@test.com",
		DisplayName: "P2 Viewer",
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

	// Create a second general topic so topicID is never the last active thread
	// when a test deletes topicID.
	generalID := api.NewUUID()
	generalConvID := api.NewUUID()
	baseTime := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	genExtRef, err := messaging.ThreadConversationExternalRef(project.ID, generalID)
	require.NoError(t, err)
	require.NoError(t, s.CreateConversation(ctx, &store.Conversation{
		ID:             generalConvID,
		ProjectID:      &project.ID,
		Kind:           "group",
		Surface:        "native",
		ExternalRef:    genExtRef,
		DisplayName:    "General",
		DriftState:     "active",
		LastActivityAt: baseTime,
		CreatedAt:      baseTime,
	}))
	require.NoError(t, wcs.CreateTopic(ctx, WebChatTopic{
		ID:             generalID,
		ProjectID:      project.ID,
		Name:           "General",
		IsGeneral:      true,
		ConversationID: generalConvID,
		CreatedBy:      alice.ID,
		CreatedAt:      baseTime,
	}))

	topicID := api.NewUUID()
	convID := api.NewUUID()
	extRef, err := messaging.ThreadConversationExternalRef(project.ID, topicID)
	require.NoError(t, err)
	conv := &store.Conversation{
		ID:             convID,
		ProjectID:      &project.ID,
		Kind:           "group",
		Surface:        "native",
		ExternalRef:    extRef,
		DisplayName:    "P2 Reactions Thread",
		DriftState:     "active",
		LastActivityAt: baseTime,
		CreatedAt:      baseTime,
	}
	require.NoError(t, s.CreateConversation(ctx, conv))
	require.NoError(t, wcs.CreateTopic(ctx, WebChatTopic{
		ID:             topicID,
		ProjectID:      project.ID,
		Name:           "P2 Reactions Thread",
		ConversationID: convID,
		CreatedBy:      alice.ID,
		CreatedAt:      baseTime,
	}))

	msg := &store.Message{
		ID:             api.NewUUID(),
		ProjectID:      project.ID,
		Sender:         "user:" + alice.Email,
		SenderID:       alice.ID,
		Recipient:      "thread:" + topicID,
		Msg:            "Hello P2",
		Type:           messages.TypeChat,
		Channel:        "web",
		ThreadID:       topicID,
		ConversationID: convID,
		DispatchState:  store.MessageDispatchNoRecipient,
		CreatedAt:      baseTime.Add(time.Second),
	}
	require.NoError(t, s.CreateMessage(ctx, msg))

	return &p2ReactionFixture{
		srv:     srv,
		s:       s,
		wcs:     wcs,
		db:      db,
		alice:   alice,
		bob:     bob,
		viewer:  viewer,
		project: project,
		topicID: topicID,
		conv:    conv,
		msgID:   msg.ID,
	}
}

func (f *p2ReactionFixture) doAsUser(t *testing.T, u *store.User, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	return doRequestAsUser(t, f.srv, u, method, path, body)
}

func (f *p2ReactionFixture) countSQL(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	require.NoError(t, f.db.QueryRow(query, args...).Scan(&n), query)
	return n
}

func p2DecodeErrorCode(t *testing.T, body []byte) string {
	t.Helper()
	var env struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(body, &env), "body: %s", string(body))
	return env.Error.Code
}

// TestChatReactionsP2_RateLimit verifies the per-actor 60/min reaction write
// rate limiter on PUT/DELETE routes with an injectable clock, including 429
// rate_limited, Retry-After, refill, and (actorKind, actorID) key isolation.
func TestChatReactionsP2_RateLimit(t *testing.T) {
	f := setupP2ReactionFixture(t, true)

	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	f.srv.reactionWriteLimiter = newReactionWriteLimiterWithClock(func() time.Time { return now })

	putURL := fmt.Sprintf("/api/v1/conversations/%s/messages/%s/reactions/%s", f.conv.ID, f.msgID, url.PathEscape("+1"))
	delURL := putURL

	// First 60 writes (alternating PUT and DELETE) all succeed.
	for i := 0; i < 60; i++ {
		method := http.MethodPut
		if i%2 == 1 {
			method = http.MethodDelete
		}
		rec := f.doAsUser(t, f.alice, method, putURL, nil)
		require.Equal(t, http.StatusOK, rec.Code, "write %d should succeed: %s", i+1, rec.Body.String())
	}

	// 61st write (PUT) is rejected with 429 rate_limited and Retry-After >= 1.
	rec61 := f.doAsUser(t, f.alice, http.MethodPut, putURL, nil)
	require.Equal(t, http.StatusTooManyRequests, rec61.Code, rec61.Body.String())
	assert.Equal(t, ErrCodeRateLimited, p2DecodeErrorCode(t, rec61.Body.Bytes()))
	retrySecs, err := strconv.Atoi(rec61.Header().Get("Retry-After"))
	require.NoError(t, err)
	assert.GreaterOrEqual(t, retrySecs, 1)

	// DELETE is subject to the same bucket and also gets 429.
	recDel := f.doAsUser(t, f.alice, http.MethodDelete, delURL, nil)
	require.Equal(t, http.StatusTooManyRequests, recDel.Code, recDel.Body.String())
	assert.Equal(t, ErrCodeRateLimited, p2DecodeErrorCode(t, recDel.Body.Bytes()))

	// Actor-kind isolation: an agent with the same ID as alice has an
	// independent bucket and is still allowed.
	allowed, _ := f.srv.allowReactionWrite("agent", f.alice.ID)
	assert.True(t, allowed, "agent actor with same ID must not share user bucket")

	// Advance clock by 1s: 1 token refills, next write is blocked again.
	now = now.Add(time.Second)
	recRefill := f.doAsUser(t, f.alice, http.MethodPut, putURL, nil)
	require.Equal(t, http.StatusOK, recRefill.Code, recRefill.Body.String())

	recBlockedAgain := f.doAsUser(t, f.alice, http.MethodDelete, delURL, nil)
	require.Equal(t, http.StatusTooManyRequests, recBlockedAgain.Code)

	// Advance clock by 60s: full burst refills.
	now = now.Add(time.Minute)
	for i := 0; i < 60; i++ {
		rec := f.doAsUser(t, f.alice, http.MethodPut, putURL, nil)
		require.Equal(t, http.StatusOK, rec.Code, "post-refill write %d failed", i+1)
	}
	recAfterBurst := f.doAsUser(t, f.alice, http.MethodPut, putURL, nil)
	assert.Equal(t, http.StatusTooManyRequests, recAfterBurst.Code)
}

// TestChatReactionsP2_CleanupOnDelete exercises the hub cleanup wiring for
// conversation delete (topic and DM), user delete, and project delete.
func TestChatReactionsP2_CleanupOnDelete(t *testing.T) {
	ctx := context.Background()

	t.Run("topic delete", func(t *testing.T) {
		f := setupP2ReactionFixture(t, true)
		putURL := fmt.Sprintf("/api/v1/conversations/%s/messages/%s/reactions/%s", f.conv.ID, f.msgID, url.PathEscape("👍"))
		rec := f.doAsUser(t, f.alice, http.MethodPut, putURL, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		_, err := f.db.Exec(`INSERT INTO webchat_message_recipient (message_id, agent_id, via) VALUES (?, 'agent-1', 'primary')`, f.msgID)
		require.NoError(t, err)

		require.Equal(t, 1, f.countSQL(t, `SELECT COUNT(*) FROM webchat_message_reaction WHERE message_id = ?`, f.msgID))
		require.Equal(t, 1, f.countSQL(t, `SELECT COUNT(*) FROM webchat_message_reaction_rev WHERE message_id = ?`, f.msgID))
		require.Equal(t, 1, f.countSQL(t, `SELECT COUNT(*) FROM webchat_reaction_event WHERE target_message_id = ?`, f.msgID))
		require.Equal(t, 1, f.countSQL(t, `SELECT COUNT(*) FROM webchat_message_recipient WHERE message_id = ?`, f.msgID))

		delRec := f.doAsUser(t, f.alice, http.MethodDelete, "/api/v1/chat/topics/"+f.topicID, nil)
		require.Equal(t, http.StatusOK, delRec.Code, delRec.Body.String())

		assert.Equal(t, 0, f.countSQL(t, `SELECT COUNT(*) FROM webchat_message_reaction WHERE message_id = ?`, f.msgID))
		assert.Equal(t, 0, f.countSQL(t, `SELECT COUNT(*) FROM webchat_message_reaction_rev WHERE message_id = ?`, f.msgID))
		assert.Equal(t, 0, f.countSQL(t, `SELECT COUNT(*) FROM webchat_reaction_event WHERE target_message_id = ?`, f.msgID))
		assert.Equal(t, 0, f.countSQL(t, `SELECT COUNT(*) FROM webchat_message_recipient WHERE message_id = ?`, f.msgID))
	})

	t.Run("dm delete", func(t *testing.T) {
		f := setupP2ReactionFixture(t, true)
		fake := newFakeHubSettingStore()
		fake.seed("experiments", json.RawMessage(fmt.Sprintf(`{"overrides":{%q:true,%q:true}}`,
			experiments.ChatReactions, experiments.ConversationLifecycle)))
		ops := NewOperationalSettings(fake, emptyKoanf(), emptyKoanf())
		_, err := ops.Refresh(ctx)
		require.NoError(t, err)
		f.srv.SetOperationalSettings(ops)
		dmKey, err := messages.DMConversationKey("user", f.alice.ID, "user", f.bob.ID)
		require.NoError(t, err)
		dmConv := &store.Conversation{
			ID:             api.NewUUID(),
			Kind:           "direct",
			Surface:        "native",
			ExternalRef:    dmKey,
			DriftState:     "active",
			LastActivityAt: time.Now().UTC(),
			CreatedAt:      time.Now().UTC(),
		}
		require.NoError(t, f.s.CreateConversation(ctx, dmConv))
		require.NoError(t, f.wcs.UpsertDM(ctx, WebChatDM{ConversationKey: dmKey, ParticipantID: f.alice.ID, PeerID: f.bob.ID, PeerKind: "user"}))
		dmMsg := &store.Message{
			ID:             api.NewUUID(),
			ProjectID:      uuid.Nil.String(),
			Sender:         "user:" + f.alice.Email,
			SenderID:       f.alice.ID,
			Recipient:      "user:" + f.bob.Email,
			RecipientID:    f.bob.ID,
			Msg:            "dm hello",
			Type:           messages.TypeChat,
			Channel:        "web",
			ThreadID:       dmKey,
			ConversationID: dmConv.ID,
			DispatchState:  store.MessageDispatchDispatched,
			CreatedAt:      time.Now().UTC(),
		}
		require.NoError(t, f.s.CreateMessage(ctx, dmMsg))

		putURL := fmt.Sprintf("/api/v1/conversations/%s/messages/%s/reactions/%s", dmConv.ID, dmMsg.ID, url.PathEscape("🚀"))
		rec := f.doAsUser(t, f.alice, http.MethodPut, putURL, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		_, err = f.db.Exec(`INSERT INTO webchat_message_recipient (message_id, agent_id, via) VALUES (?, 'agent-dm', 'direct')`, dmMsg.ID)
		require.NoError(t, err)

		delRec := f.doAsUser(t, f.alice, http.MethodDelete, "/api/v1/conversations/"+dmConv.ID, nil)
		require.Equal(t, http.StatusNoContent, delRec.Code, delRec.Body.String())

		assert.Equal(t, 0, f.countSQL(t, `SELECT COUNT(*) FROM webchat_message_reaction WHERE message_id = ?`, dmMsg.ID))
		assert.Equal(t, 0, f.countSQL(t, `SELECT COUNT(*) FROM webchat_message_reaction_rev WHERE message_id = ?`, dmMsg.ID))
		assert.Equal(t, 0, f.countSQL(t, `SELECT COUNT(*) FROM webchat_reaction_event WHERE target_message_id = ?`, dmMsg.ID))
		assert.Equal(t, 0, f.countSQL(t, `SELECT COUNT(*) FROM webchat_message_recipient WHERE message_id = ?`, dmMsg.ID))
	})

	t.Run("user delete removes user reactions only", func(t *testing.T) {
		f := setupP2ReactionFixture(t, true)
		putURL := fmt.Sprintf("/api/v1/conversations/%s/messages/%s/reactions/%s", f.conv.ID, f.msgID, url.PathEscape("👍"))
		rec := f.doAsUser(t, f.alice, http.MethodPut, putURL, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var putResp reactionChangeResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &putResp))
		require.NotEmpty(t, putResp.HistoryMessageID)

		// Also seed an agent reaction with the exact same actor_id as alice.
		_, err := f.db.Exec(`INSERT INTO webchat_message_reaction (message_id, emoji, actor_kind, actor_id, actor_ref, conversation_key, conversation_id, project_id, reacted_at) VALUES (?, '👀', 'agent', ?, 'agent:same-id', ?, ?, ?, ?)`,
			f.msgID, f.alice.ID, f.topicID, f.conv.ID, f.project.ID, time.Now().UTC().Format(time.RFC3339Nano))
		require.NoError(t, err)

		f.srv.removeUserScopedData(ctx, f.alice.ID)

		assert.Equal(t, 0, f.countSQL(t, `SELECT COUNT(*) FROM webchat_message_reaction WHERE actor_kind = 'user' AND actor_id = ?`, f.alice.ID))
		assert.Equal(t, 1, f.countSQL(t, `SELECT COUNT(*) FROM webchat_reaction_event WHERE message_id = ?`, putResp.HistoryMessageID),
			"reaction event row must survive user delete while its history message survives")
		assert.Equal(t, 1, f.countSQL(t, `SELECT COUNT(*) FROM webchat_message_reaction WHERE actor_kind = 'agent' AND actor_id = ?`, f.alice.ID))
		assert.Equal(t, 1, f.countSQL(t, `SELECT COUNT(*) FROM webchat_message_reaction_rev WHERE message_id = ?`, f.msgID))

		// Surviving TypeReaction history row must still carry reactionEvent enrichment.
		histRec := f.doAsUser(t, f.viewer, http.MethodGet, "/api/v1/conversations/"+f.conv.ID+"/messages", nil)
		require.Equal(t, http.StatusOK, histRec.Code, histRec.Body.String())
		var histResp store.ListResult[store.Message]
		require.NoError(t, json.Unmarshal(histRec.Body.Bytes(), &histResp))
		var found *store.Message
		for i := range histResp.Items {
			if histResp.Items[i].ID == putResp.HistoryMessageID {
				found = &histResp.Items[i]
				break
			}
		}
		require.NotNil(t, found, "history row must survive user delete")
		require.NotNil(t, found.ReactionEvent, "surviving history row must retain reactionEvent enrichment after user delete")
		assert.Equal(t, "add", found.ReactionEvent.Op)
		assert.Equal(t, "👍", found.ReactionEvent.Emoji)
		assert.Equal(t, "+1", found.ReactionEvent.Name)
		assert.Equal(t, f.msgID, found.ReactionEvent.TargetMessageID)
	})

	t.Run("project delete", func(t *testing.T) {
		f := setupP2ReactionFixture(t, true)
		putURL := fmt.Sprintf("/api/v1/conversations/%s/messages/%s/reactions/%s", f.conv.ID, f.msgID, url.PathEscape("🎉"))
		rec := f.doAsUser(t, f.alice, http.MethodPut, putURL, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		_, err := f.db.Exec(`INSERT INTO webchat_message_recipient (message_id, agent_id, via) VALUES (?, 'agent-proj', 'primary')`, f.msgID)
		require.NoError(t, err)

		f.srv.deleteMessageReactionsOfProject(ctx, f.project.ID)

		assert.Equal(t, 0, f.countSQL(t, `SELECT COUNT(*) FROM webchat_message_reaction WHERE project_id = ?`, f.project.ID))
		assert.Equal(t, 0, f.countSQL(t, `SELECT COUNT(*) FROM webchat_message_reaction_rev WHERE message_id = ?`, f.msgID))
		assert.Equal(t, 0, f.countSQL(t, `SELECT COUNT(*) FROM webchat_reaction_event WHERE target_message_id = ?`, f.msgID))
		assert.Equal(t, 0, f.countSQL(t, `SELECT COUNT(*) FROM webchat_message_recipient WHERE message_id = ?`, f.msgID))
	})
}

// TestChatReactionsP2_ExclusionPinning pins reaction-row exclusion in:
//   - DM list unread/last-message (nativeDMMessageScope / LatestMessagesByConversationIDs)
//   - mark-unread targeting (both DM and thread)
//   - ?around=<reactionRowId> (404 message_unavailable, both DM and thread)
//   - unmentioned-note scan (recentThreadPosters)
//
// In every case, a reaction row newer than the last real message must be
// defeated.
func TestChatReactionsP2_ExclusionPinning(t *testing.T) {
	ctx := context.Background()
	f := setupP2ReactionFixture(t, true)
	base := time.Date(2026, 12, 1, 11, 0, 0, 0, time.UTC)

	// --- DM setup: visible1 -> visible2 -> reactionRow (newest) ---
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
	require.NoError(t, f.wcs.UpsertDM(ctx, WebChatDM{ConversationKey: dmKey, ParticipantID: f.alice.ID, PeerID: f.bob.ID, PeerKind: "user"}))

	dmV1 := &store.Message{
		ID: api.NewUUID(), ProjectID: uuid.Nil.String(), Sender: "user:" + f.alice.Email, SenderID: f.alice.ID,
		Recipient: "user:" + f.bob.Email, RecipientID: f.bob.ID, Msg: "dm first", Type: messages.TypeChat,
		Channel: "web", ThreadID: dmKey, ConversationID: dmConv.ID, DispatchState: store.MessageDispatchDispatched,
		CreatedAt: base,
	}
	dmV2 := &store.Message{
		ID: api.NewUUID(), ProjectID: uuid.Nil.String(), Sender: "user:" + f.bob.Email, SenderID: f.bob.ID,
		Recipient: "user:" + f.alice.Email, RecipientID: f.alice.ID, Msg: "dm second", Type: messages.TypeChat,
		Channel: "web", ThreadID: dmKey, ConversationID: dmConv.ID, DispatchState: store.MessageDispatchDispatched,
		CreatedAt: base.Add(time.Second),
	}
	dmRx := &store.Message{
		ID: api.NewUUID(), ProjectID: uuid.Nil.String(), Sender: "user:" + f.bob.Email, SenderID: f.bob.ID,
		Recipient: "conversation:" + dmConv.ID, Msg: "Bob reacted 👍 (+1)", Type: messages.TypeReaction,
		Channel: "web", ThreadID: dmKey, ConversationID: dmConv.ID, DispatchState: store.MessageDispatchNoRecipient,
		SkipConversationActivity: true, CreatedAt: base.Add(2 * time.Second),
	}
	for _, m := range []*store.Message{dmV1, dmV2, dmRx} {
		require.NoError(t, f.s.CreateMessage(ctx, m))
	}

	// Start read at dmV2 (the newest real message).
	require.NoError(t, f.wcs.SetReadState(ctx, f.alice.ID, dmKey, dmV2.ID))

	// DM list must report LastMessageID == dmV2 (not dmRx) and HasUnread == false.
	dmsRec := f.doAsUser(t, f.alice, http.MethodGet, "/api/v1/chat/dms", nil)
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
	unreadDMRec := f.doAsUser(t, f.alice, http.MethodPost, "/api/v1/chat/conversations/"+url.PathEscape(dmKey)+"/unread", nil)
	require.Equal(t, http.StatusOK, unreadDMRec.Code, unreadDMRec.Body.String())
	dmRS, err := f.wcs.GetReadState(ctx, f.alice.ID, dmKey)
	require.NoError(t, err)
	require.NotNil(t, dmRS)
	assert.Equal(t, dmV1.ID, dmRS.LastReadMessageID, "DM mark-unread must exclude newer reaction row")

	// DM list now reports HasUnread == true.
	dmsAfterRec := f.doAsUser(t, f.alice, http.MethodGet, "/api/v1/chat/dms", nil)
	require.Equal(t, http.StatusOK, dmsAfterRec.Code)
	var dmsAfter chatDMListResponse
	require.NoError(t, json.Unmarshal(dmsAfterRec.Body.Bytes(), &dmsAfter))
	for i := range dmsAfter.DMs {
		if dmsAfter.DMs[i].ConversationKey == dmKey {
			assert.True(t, dmsAfter.DMs[i].HasUnread)
		}
	}

	// ?around=<dmRx.ID> returns 404 message_unavailable.
	aroundDMRec := f.doAsUser(t, f.alice, http.MethodGet, "/api/v1/chat/conversations/"+url.PathEscape(dmKey)+"/messages?around="+dmRx.ID, nil)
	require.Equal(t, http.StatusNotFound, aroundDMRec.Code, aroundDMRec.Body.String())
	assert.Equal(t, errCodeMessageUnavailable, p2DecodeErrorCode(t, aroundDMRec.Body.Bytes()))

	// --- Thread setup: f.msgID (alice) -> threadAgentMsg (agent) -> threadRx (newest, human reaction) ---
	threadAgentMsg := &store.Message{
		ID: api.NewUUID(), ProjectID: f.project.ID, Sender: "agent:planner", SenderID: api.NewUUID(),
		Recipient: "thread:" + f.topicID, Msg: "Here is the plan", Type: messages.TypeChat,
		Channel: "web", ThreadID: f.topicID, ConversationID: f.conv.ID, DispatchState: store.MessageDispatchNoRecipient,
		CreatedAt: base.Add(10 * time.Second),
	}
	threadRx := &store.Message{
		ID: api.NewUUID(), ProjectID: f.project.ID, Sender: "user:" + f.viewer.Email, SenderID: f.viewer.ID,
		Recipient: "conversation:" + f.conv.ID, Msg: "P2 Viewer reacted 👍 (+1)", Type: messages.TypeReaction,
		Channel: "web", ThreadID: f.topicID, ConversationID: f.conv.ID, DispatchState: store.MessageDispatchNoRecipient,
		SkipConversationActivity: true, CreatedAt: base.Add(11 * time.Second),
	}
	require.NoError(t, f.s.CreateMessage(ctx, threadAgentMsg))
	require.NoError(t, f.s.CreateMessage(ctx, threadRx))

	// Thread mark-unread must set watermark to f.msgID (predecessor of threadAgentMsg, ignoring threadRx).
	require.NoError(t, f.wcs.SetReadState(ctx, f.alice.ID, f.topicID, threadAgentMsg.ID))
	unreadThreadRec := f.doAsUser(t, f.alice, http.MethodPost, "/api/v1/chat/conversations/"+f.topicID+"/unread", nil)
	require.Equal(t, http.StatusOK, unreadThreadRec.Code, unreadThreadRec.Body.String())
	threadRS, err := f.wcs.GetReadState(ctx, f.alice.ID, f.topicID)
	require.NoError(t, err)
	require.NotNil(t, threadRS)
	assert.Equal(t, f.msgID, threadRS.LastReadMessageID, "thread mark-unread must exclude newer reaction row")

	// ?around=<threadRx.ID> returns 404 message_unavailable.
	aroundThreadRec := f.doAsUser(t, f.alice, http.MethodGet, "/api/v1/chat/conversations/"+f.topicID+"/messages?around="+threadRx.ID, nil)
	require.Equal(t, http.StatusNotFound, aroundThreadRec.Code, aroundThreadRec.Body.String())
	assert.Equal(t, errCodeMessageUnavailable, p2DecodeErrorCode(t, aroundThreadRec.Body.Bytes()))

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

// TestChatReactionsP2_RejectStarAndReplyToReactionRows verifies that starring
// or replying to a TypeReaction or TypeReactionNotice row is rejected with
// 400 invalid_target, without leaking cross-conversation existence.
func TestChatReactionsP2_RejectStarAndReplyToReactionRows(t *testing.T) {
	ctx := context.Background()
	f := setupP2ReactionFixture(t, true)
	base := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

	rxRow := &store.Message{
		ID: api.NewUUID(), ProjectID: f.project.ID, Sender: "user:" + f.alice.Email, SenderID: f.alice.ID,
		Recipient: "conversation:" + f.conv.ID, Msg: "Alice reacted 👍 (+1)", Type: messages.TypeReaction,
		Channel: "web", ThreadID: f.topicID, ConversationID: f.conv.ID, DispatchState: store.MessageDispatchNoRecipient,
		SkipConversationActivity: true, CreatedAt: base,
	}
	noticeRow := &store.Message{
		ID: api.NewUUID(), ProjectID: f.project.ID, Sender: "user:" + f.alice.Email, SenderID: f.alice.ID,
		Recipient: "agent:planner", RecipientID: api.NewUUID(), Msg: "Alice reacted 👍 (+1)", Type: messages.TypeReactionNotice,
		Channel: "web", ThreadID: f.topicID, ConversationID: f.conv.ID, DispatchState: store.MessageDispatchPending,
		SkipConversationActivity: true, CreatedAt: base.Add(time.Second),
	}
	require.NoError(t, f.s.CreateMessage(ctx, rxRow))
	require.NoError(t, f.s.CreateMessage(ctx, noticeRow))

	// Reject starring both TypeReaction and TypeReactionNotice with 400 invalid_target.
	for _, target := range []*store.Message{rxRow, noticeRow} {
		rec := f.doAsUser(t, f.alice, http.MethodPut, "/api/v1/chat/stars/"+target.ID, map[string]string{
			"conversationKey": f.topicID,
		})
		require.Equal(t, http.StatusBadRequest, rec.Code, "star %s: %s", target.Type, rec.Body.String())
		assert.Equal(t, "invalid_target", p2DecodeErrorCode(t, rec.Body.Bytes()))
	}

	// Cross-conversation star targeting a reaction row in another conversation
	// must still return 404 (not 400 invalid_target).
	dmKey, err := messages.DMConversationKey("user", f.alice.ID, "user", f.bob.ID)
	require.NoError(t, err)
	dmConv := &store.Conversation{
		ID: api.NewUUID(), Kind: "direct", Surface: "native", ExternalRef: dmKey,
		DriftState: "active", LastActivityAt: base, CreatedAt: base,
	}
	require.NoError(t, f.s.CreateConversation(ctx, dmConv))
	require.NoError(t, f.wcs.UpsertDM(ctx, WebChatDM{ConversationKey: dmKey, ParticipantID: f.alice.ID, PeerID: f.bob.ID, PeerKind: "user"}))

	crossRec := f.doAsUser(t, f.alice, http.MethodPut, "/api/v1/chat/stars/"+rxRow.ID, map[string]string{
		"conversationKey": dmKey,
	})
	assert.Equal(t, http.StatusNotFound, crossRec.Code, crossRec.Body.String())

	// Reject replying to both TypeReaction and TypeReactionNotice in a thread with 400 invalid_target.
	for _, target := range []*store.Message{rxRow, noticeRow} {
		rec := f.doAsUser(t, f.alice, http.MethodPost, "/api/v1/chat/conversations/"+f.topicID+"/messages", map[string]any{
			"content":     "replying to reaction",
			"reply_to_id": target.ID,
		})
		require.Equal(t, http.StatusBadRequest, rec.Code, "reply %s: %s", target.Type, rec.Body.String())
		assert.Equal(t, "invalid_target", p2DecodeErrorCode(t, rec.Body.Bytes()))
	}

	// Reject replying to a TypeReaction row in a DM with 400 invalid_target.
	dmRx := &store.Message{
		ID: api.NewUUID(), ProjectID: uuid.Nil.String(), Sender: "user:" + f.bob.Email, SenderID: f.bob.ID,
		Recipient: "conversation:" + dmConv.ID, Msg: "Bob reacted 👍 (+1)", Type: messages.TypeReaction,
		Channel: "web", ThreadID: dmKey, ConversationID: dmConv.ID, DispatchState: store.MessageDispatchNoRecipient,
		SkipConversationActivity: true, CreatedAt: base.Add(2 * time.Second),
	}
	require.NoError(t, f.s.CreateMessage(ctx, dmRx))
	dmReplyRec := f.doAsUser(t, f.alice, http.MethodPost, "/api/v1/chat/conversations/"+url.PathEscape(dmKey)+"/messages", map[string]any{
		"content":     "replying in dm",
		"reply_to_id": dmRx.ID,
	})
	require.Equal(t, http.StatusBadRequest, dmReplyRec.Code, dmReplyRec.Body.String())
	assert.Equal(t, "invalid_target", p2DecodeErrorCode(t, dmReplyRec.Body.Bytes()))
}

// TestChatReactionsP2_CapabilitiesOmitReactWhenExperimentOff verifies that
// _capabilities.actions omits "react" when web.chat_reactions is off, and
// includes it when on (for members, still omitted for read-only viewers).
func TestChatReactionsP2_CapabilitiesOmitReactWhenExperimentOff(t *testing.T) {
	f := setupP2ReactionFixture(t, false)

	// Experiment OFF: even the project owner does not see "react".
	recOff := f.doAsUser(t, f.alice, http.MethodGet, "/api/v1/chat/conversations/"+f.topicID+"/messages", nil)
	require.Equal(t, http.StatusOK, recOff.Code, recOff.Body.String())
	var histOff struct {
		Capabilities *ChatAccess `json:"_capabilities"`
	}
	require.NoError(t, json.Unmarshal(recOff.Body.Bytes(), &histOff))
	require.NotNil(t, histOff.Capabilities)
	assert.True(t, histOff.Capabilities.Can(ChatActionPost))
	assert.False(t, histOff.Capabilities.Can(ChatActionReact), "react capability must be omitted when web.chat_reactions is off")

	// Experiment ON: owner sees "react", read-only viewer still does not.
	setP2ReactionsExperiment(t, f.srv, true)
	recOn := f.doAsUser(t, f.alice, http.MethodGet, "/api/v1/chat/conversations/"+f.topicID+"/messages", nil)
	require.Equal(t, http.StatusOK, recOn.Code, recOn.Body.String())
	var histOn struct {
		Capabilities *ChatAccess `json:"_capabilities"`
	}
	require.NoError(t, json.Unmarshal(recOn.Body.Bytes(), &histOn))
	require.NotNil(t, histOn.Capabilities)
	assert.True(t, histOn.Capabilities.Can(ChatActionReact), "react capability must be present when web.chat_reactions is on")

	recViewer := f.doAsUser(t, f.viewer, http.MethodGet, "/api/v1/chat/conversations/"+f.topicID+"/messages", nil)
	require.Equal(t, http.StatusOK, recViewer.Code, recViewer.Body.String())
	var histViewer struct {
		Capabilities *ChatAccess `json:"_capabilities"`
	}
	require.NoError(t, json.Unmarshal(recViewer.Body.Bytes(), &histViewer))
	require.NotNil(t, histViewer.Capabilities)
	assert.False(t, histViewer.Capabilities.Can(ChatActionReact))
	assert.Equal(t, ChatReasonReadOnly, histViewer.Capabilities.Reason)
}

// TestChatReactionsP2_StarGuardFailsClosedOnLookupError verifies that a
// transient GetMessage failure during PUT /api/v1/chat/stars/{id} fails closed
// with 500 instead of skipping the reaction-row guard and starring the row.
func TestChatReactionsP2_StarGuardFailsClosedOnLookupError(t *testing.T) {
	ctx := context.Background()
	errInjected := errors.New("injected GetMessage lookup failure")
	srv, rawStore, _, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
		return &hubstorefakes.HookStore{
			Store: inner,
			Fault: f,
			OnGetMessage: func(_ context.Context, _ string) (*store.Message, error) {
				return nil, errInjected
			},
		}
	})

	type dbProvider interface {
		DB() *sql.DB
	}
	p, ok := rawStore.(dbProvider)
	require.True(t, ok)
	db := p.DB()
	wcs := NewWebChatStore(db, "sqlite")
	require.NoError(t, wcs.Init())
	srv.SetWebChatStore(wcs)

	alice := &store.User{
		ID:          api.NewUUID(),
		Email:       "star-fault-alice@test.com",
		DisplayName: "Star Fault Alice",
		Role:        store.UserRoleAdmin,
		Status:      "active",
		Created:     time.Now().UTC(),
	}
	require.NoError(t, rawStore.CreateUser(ctx, alice))

	proj := &store.Project{
		ID:        api.NewUUID(),
		Name:      "Star Fault Project",
		Slug:      "star-fault-project",
		CreatedBy: alice.ID,
		Created:   time.Now().UTC(),
		Updated:   time.Now().UTC(),
	}
	require.NoError(t, rawStore.CreateProject(ctx, proj))
	ownerRole, err := rawStore.GetRoleDefinitionByName(ctx, store.ProjectRoleOwner, store.RoleScopeProject)
	require.NoError(t, err)
	_, err = rawStore.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: ownerRole.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      alice.ID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          proj.ID,
		CreatedBy:        "test",
	})
	require.NoError(t, err)

	topicID := api.NewUUID()
	convID := api.NewUUID()
	base := time.Date(2026, 12, 2, 4, 0, 0, 0, time.UTC)
	extRef, err := messaging.ThreadConversationExternalRef(proj.ID, topicID)
	require.NoError(t, err)
	require.NoError(t, rawStore.CreateConversation(ctx, &store.Conversation{
		ID: convID, ProjectID: &proj.ID, Kind: "group", Surface: "native",
		ExternalRef: extRef, DisplayName: "Star Fault Thread", DriftState: "active",
		LastActivityAt: base, CreatedAt: base,
	}))
	require.NoError(t, wcs.CreateTopic(ctx, WebChatTopic{
		ID: topicID, ProjectID: proj.ID, Name: "Star Fault Thread",
		ConversationID: convID, CreatedBy: alice.ID, CreatedAt: base,
	}))

	rxRow := &store.Message{
		ID: api.NewUUID(), ProjectID: proj.ID, Sender: "user:" + alice.Email, SenderID: alice.ID,
		Recipient: "conversation:" + convID, Msg: "Alice reacted 👍 (+1)", Type: messages.TypeReaction,
		Channel: "web", ThreadID: topicID, ConversationID: convID, DispatchState: store.MessageDispatchNoRecipient,
		SkipConversationActivity: true, CreatedAt: base.Add(time.Second),
	}
	require.NoError(t, rawStore.CreateMessage(ctx, rxRow))

	fault.Arm()
	rec := doRequestAsUser(t, srv, alice, http.MethodPut, "/api/v1/chat/stars/"+rxRow.ID, map[string]string{
		"conversationKey": topicID,
	})
	require.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
	assert.Equal(t, ErrCodeInternalError, p2DecodeErrorCode(t, rec.Body.Bytes()))

	var starCount int
	require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM webchat_message_star WHERE message_id = ?`, rxRow.ID).Scan(&starCount))
	assert.Equal(t, 0, starCount, "reaction row must not be starred when GetMessage fails")
}
