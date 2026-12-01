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
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestP5e_PreP5eFixture_ListStarPaginateSearchAndSSEPrivacy verifies that a
// pre-P5e fixture DB (rows with legacy messages.thread_id populated alongside
// conversation_id) continues to list, star, paginate, and search correctly,
// and that SSE DM privacy holds strictly via conversation kind/participants
// (independent of msg.ThreadID).
func TestP5e_PreP5eFixture_ListStarPaginateSearchAndSSEPrivacy(t *testing.T) {
	srv, s, _, proj, _ := setupSendTest(t)
	dbProvider, ok := s.(interface{ DB() *sql.DB })
	require.True(t, ok, "store must expose DB() *sql.DB")
	wcs := NewWebChatStore(dbProvider.DB(), "sqlite")
	require.NoError(t, wcs.Init())
	srv.SetWebChatStore(wcs)
	ctx := context.Background()

	alice := &store.User{ID: uuid.NewString(), Email: "alice@example.com", DisplayName: "Alice", Role: "member"}
	bob := &store.User{ID: uuid.NewString(), Email: "bob@example.com", DisplayName: "Bob", Role: "member"}
	require.NoError(t, s.CreateUser(ctx, alice))
	require.NoError(t, s.CreateUser(ctx, bob))

	agent := &store.Agent{ID: uuid.NewString(), Name: "bot", Slug: "bot", ProjectID: proj.ID, Phase: "running"}
	require.NoError(t, s.CreateAgent(ctx, agent))

	// Create a native topic and a native DM conversation.
	topicID := uuid.NewString()
	topicConvID := testEnsureConvForKey(t, s, proj.ID, topicID)
	now := time.Now().UTC().Truncate(time.Second)
	require.NoError(t, wcs.CreateTopic(ctx, WebChatTopic{
		ID:             topicID,
		ProjectID:      proj.ID,
		Name:           "legacy-topic",
		CreatedBy:      alice.ID,
		ConversationID: topicConvID,
		CreatedAt:      now,
		LastActivityAt: now,
	}))

	dmKey, err := messages.DMConversationKey("agent", agent.ID, "user", alice.ID)
	require.NoError(t, err)
	dmConvID := testEnsureConvForKey(t, s, proj.ID, dmKey)
	require.NoError(t, s.EnsureParticipant(ctx, &store.ConversationParticipant{
		ConversationID: dmConvID, PrincipalKind: "user", PrincipalID: alice.ID, Role: "member",
	}))

	// Seed 3 topic messages and 1 DM message, then stamp legacy messages.thread_id
	// via SQL to simulate a pre-P5e DB.
	var topicMsgIDs []string
	for i := 0; i < 3; i++ {
		mid := uuid.NewString()
		topicMsgIDs = append(topicMsgIDs, mid)
		require.NoError(t, s.CreateMessage(ctx, &store.Message{
			ID:             mid,
			ProjectID:      proj.ID,
			Sender:         "user:alice@example.com",
			SenderID:       alice.ID,
			Recipient:      "thread:" + topicID,
			RecipientID:    topicID,
			Msg:            "pre-p5e topic needle #" + string(rune('a'+i)),
			Type:           "chat",
			Channel:        "web",
			ConversationID: topicConvID,
			DispatchState:  store.MessageDispatchDispatched,
			CreatedAt:      now.Add(time.Duration(i) * time.Second),
		}))
		testSetLegacyMessageThreadID(t, s, mid, topicID)
	}

	dmMsgID := uuid.NewString()
	require.NoError(t, s.CreateMessage(ctx, &store.Message{
		ID:             dmMsgID,
		ProjectID:      proj.ID,
		Sender:         "user:alice@example.com",
		SenderID:       alice.ID,
		Recipient:      "agent:" + agent.Slug,
		RecipientID:    agent.ID,
		AgentID:        agent.ID,
		Msg:            "pre-p5e dm secret",
		Type:           "chat",
		Channel:        "web",
		ConversationID: dmConvID,
		DispatchState:  store.MessageDispatchDispatched,
		CreatedAt:      now.Add(5 * time.Second),
	}))
	testSetLegacyMessageThreadID(t, s, dmMsgID, dmKey)

	// 1. List + paginate by ConversationID; verify JSON response has no threadId.
	page1, err := s.ListMessages(ctx, store.MessageFilter{ConversationID: topicConvID}, store.ListOptions{Limit: 2})
	require.NoError(t, err)
	require.Len(t, page1.Items, 2)
	require.NotEmpty(t, page1.NextCursor)
	rawJSON, err := json.Marshal(page1.Items[0])
	require.NoError(t, err)
	assert.NotContains(t, string(rawJSON), `"threadId"`, "store.Message JSON must omit retired threadId")

	page2, err := s.ListMessages(ctx, store.MessageFilter{ConversationID: topicConvID}, store.ListOptions{Limit: 2, Cursor: page1.NextCursor})
	require.NoError(t, err)
	require.Len(t, page2.Items, 1)

	// 2. Star a pre-P5e topic message and read it back.
	stars := messageStarStoreFrom(wcs)
	require.NotNil(t, stars)
	_, _, err = stars.AddMessageStar(ctx, alice.ID, StarTarget{
		MessageID: topicMsgIDs[0],
		ProjectID: proj.ID,
		Selector: StarSelector{
			ConversationKey: topicID,
			ConversationID:  topicConvID,
		},
	})
	require.NoError(t, err)
	gotStar, err := stars.GetMessageStar(ctx, alice.ID, topicMsgIDs[0])
	require.NoError(t, err)
	require.NotNil(t, gotStar)
	assert.Equal(t, topicID, gotStar.ConversationKey)

	// 3. Search finds pre-P5e topic messages and enforces DM privacy.
	results, _, err := wcs.SearchChatMessages(ctx, ChatSearchFilter{
		Query:               "pre-p5e",
		ProjectID:           proj.ID,
		DMParticipantUserID: bob.ID,
		ProjectIDs:          []string{proj.ID},
		Limit:               10,
	})
	require.NoError(t, err)
	require.Len(t, results, 3, "Bob should see the 3 topic messages and NOT Alice's DM")
	for _, r := range results {
		assert.NotEqual(t, dmMsgID, r.MessageID, "DM must not leak to non-participant in search")
	}

	// 4. SSE DM privacy: dmAllows keys on conversation kind + participants, not ThreadID.
	ws := &WebServer{store: s, authzService: srv.authzService}
	makeViewer := func(u *store.User) *sseMessageViewer {
		req := httptest.NewRequest(http.MethodGet, "/events", nil)
		req = req.WithContext(context.WithValue(req.Context(), webUserContextKey{}, &webSessionUser{
			UserID: u.ID, Email: u.Email, Name: u.DisplayName, Role: u.Role,
		}))
		return ws.newSSEMessageViewer(req)
	}
	aliceViewer := makeViewer(alice)
	bobViewer := makeViewer(bob)

	// DM event with empty ThreadID still enforces DM privacy via ConversationID.
	dmEvt := sseUserMessage{ConversationID: dmConvID, ThreadID: ""}
	assert.True(t, aliceViewer.dmAllows(dmEvt), "DM participant must be allowed")
	assert.False(t, bobViewer.dmAllows(dmEvt), "non-participant must be denied")

	// Topic event is allowed for Bob even if ThreadID were spoofed with a dm: prefix.
	topicEvt := sseUserMessage{ConversationID: topicConvID, ThreadID: "dm:agent:" + agent.ID + ":user:" + alice.ID}
	assert.True(t, bobViewer.dmAllows(topicEvt), "non-DM conversation must not be gated by ThreadID prefix")
}

type p5eFaultStore struct {
	store.Store
	onGetConversation func(ctx context.Context, id string) (*store.Conversation, error)
	onGetMessage      func(ctx context.Context, id string) (*store.Message, error)
}

func (f *p5eFaultStore) GetConversation(ctx context.Context, id string) (*store.Conversation, error) {
	if f.onGetConversation != nil {
		return f.onGetConversation(ctx, id)
	}
	return f.Store.GetConversation(ctx, id)
}

func (f *p5eFaultStore) GetMessage(ctx context.Context, id string) (*store.Message, error) {
	if f.onGetMessage != nil {
		return f.onGetMessage(ctx, id)
	}
	return f.Store.GetMessage(ctx, id)
}

// TestP5e_CommandRequestsInbox_RecipientFailsClosed verifies that
// commandRequestActionInboxKind.Recipient resolves chat keys via conversation_id
// and fails closed without memoising transient GetConversation or GetMessage errors.
func TestP5e_CommandRequestsInbox_RecipientFailsClosed(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	proj := &store.Project{ID: uuid.NewString(), Name: "CR Authz", Slug: "cr-authz-" + uuid.NewString()[:8]}
	require.NoError(t, s.CreateProject(ctx, proj))
	alice := &store.User{ID: uuid.NewString(), Email: "alice@example.com", DisplayName: "Alice", Role: "member"}
	require.NoError(t, s.CreateUser(ctx, alice))
	agent := &store.Agent{ID: uuid.NewString(), Name: "bot", Slug: "bot", ProjectID: proj.ID, Phase: "running"}
	require.NoError(t, s.CreateAgent(ctx, agent))

	dmKey, err := messages.DMConversationKey("agent", agent.ID, "user", alice.ID)
	require.NoError(t, err)
	dmConvID := testEnsureConvForKey(t, s, proj.ID, dmKey)

	msgID := uuid.NewString()
	require.NoError(t, s.CreateMessage(ctx, &store.Message{
		ID:             msgID,
		ProjectID:      proj.ID,
		Sender:         "agent:" + agent.Slug,
		SenderID:       agent.ID,
		Recipient:      "user:" + alice.Email,
		RecipientID:    alice.ID,
		AgentID:        agent.ID,
		Msg:            "run cmd",
		Type:           messages.TypeCommandRequest,
		Channel:        "web",
		ConversationID: dmConvID,
		DispatchState:  store.MessageDispatchDispatched,
		CreatedAt:      time.Now().UTC(),
	}))

	// 1. Transient GetConversation failure fails closed and is NOT memoised.
	t.Run("GetConversation transient error fails closed without memoisation", func(t *testing.T) {
		failConv := true
		faultErr := errors.New("transient conversation lookup error")
		origStore := srv.store
		srv.store = &p5eFaultStore{
			Store: s,
			onGetConversation: func(ctx context.Context, id string) (*store.Conversation, error) {
				if failConv && id == dmConvID {
					return nil, faultErr
				}
				return s.GetConversation(ctx, id)
			},
		}
		t.Cleanup(func() { srv.store = origStore })
		userIdent := NewAuthenticatedUser(alice.ID, alice.Email, alice.DisplayName, alice.Role, "web")
		sc, err := srv.newActionInboxScope(ctx, userIdent, scopeViewer)
		require.NoError(t, err)
		kind := &commandRequestActionInboxKind{srv: srv}
		cr := &store.CommandRequest{
			ID:             uuid.NewString(),
			ProjectID:      proj.ID,
			AgentID:        agent.ID,
			MessageID:      msgID,
			ConversationID: dmConvID,
			ApproverUserID: alice.ID,
		}
		row := actionInboxRow{MessageID: msgID, ChatKey: "", Raw: cr}

		assert.False(t, kind.Recipient(ctx, sc, row, true), "must fail closed on GetConversation error")

		failConv = false
		assert.True(t, kind.Recipient(ctx, sc, row, true), "transient failure must not be memoised; retry must succeed")
	})

	// 2. Transient GetMessage failure (when cr.ConversationID is empty) fails closed and is NOT memoised.
	t.Run("GetMessage transient error fails closed without memoisation", func(t *testing.T) {
		failMsg := true
		faultErr := errors.New("transient message lookup error")
		origStore := srv.store
		srv.store = &p5eFaultStore{
			Store: s,
			onGetMessage: func(ctx context.Context, id string) (*store.Message, error) {
				if failMsg && id == msgID {
					return nil, faultErr
				}
				return s.GetMessage(ctx, id)
			},
		}
		t.Cleanup(func() { srv.store = origStore })
		userIdent := NewAuthenticatedUser(alice.ID, alice.Email, alice.DisplayName, alice.Role, "web")
		sc, err := srv.newActionInboxScope(ctx, userIdent, scopeViewer)
		require.NoError(t, err)
		kind := &commandRequestActionInboxKind{srv: srv}
		cr := &store.CommandRequest{
			ID:             uuid.NewString(),
			ProjectID:      proj.ID,
			AgentID:        agent.ID,
			MessageID:      msgID,
			ConversationID: "",
			ApproverUserID: alice.ID,
		}
		row := actionInboxRow{MessageID: msgID, ChatKey: "", Raw: cr}

		assert.False(t, kind.Recipient(ctx, sc, row, true), "must fail closed on GetMessage error")

		failMsg = false
		assert.True(t, kind.Recipient(ctx, sc, row, true), "transient failure must not be memoised; retry must succeed")
	})
}

// TestP5e_HoldRedrive_LegacyThreadIDFallback verifies that enrichHeldWebMentions
// translates @mentions for both new-binary ChatV2Origin rows (using ConversationID,
// with NULL thread_id) and pre-P5e rows without ChatV2Origin (using the read-only
// LegacyThreadIDReader fallback).
func TestP5e_HoldRedrive_LegacyThreadIDFallback(t *testing.T) {
	srv, s, _, proj, _ := setupSendTest(t)
	ctx := context.Background()

	aliceID := uuid.NewString()
	bobID := uuid.NewString()
	createTestUserWithProjectRole(t, s, aliceID, "alice@example.com", proj.ID, store.ProjectRoleMember)
	createTestUserWithProjectRole(t, s, bobID, "bob@example.com", proj.ID, store.ProjectRoleMember)
	alice, err := s.GetUser(ctx, aliceID)
	require.NoError(t, err)
	alice.DisplayName = "Alice Smith"
	require.NoError(t, s.UpdateUser(ctx, alice))
	bob, err := s.GetUser(ctx, bobID)
	require.NoError(t, err)
	bob.DisplayName = "Bob Jones"
	require.NoError(t, s.UpdateUser(ctx, bob))

	agent := &store.Agent{ID: uuid.NewString(), Name: "bot", Slug: "bot", ProjectID: proj.ID, Phase: "running"}
	require.NoError(t, s.CreateAgent(ctx, agent))

	dmKey, err := messages.DMConversationKey("agent", agent.ID, "user", alice.ID)
	require.NoError(t, err)
	dmConvID := testEnsureConvForKey(t, s, proj.ID, dmKey)

	// New-binary row: ChatV2Origin=true, ConversationID set, thread_id NULL.
	newRow := &store.Message{
		ID:             uuid.NewString(),
		ProjectID:      proj.ID,
		Sender:         "user:" + alice.Email,
		SenderID:       alice.ID,
		Recipient:      "agent:" + agent.Slug,
		RecipientID:    agent.ID,
		AgentID:        agent.ID,
		Msg:            "hey @bob-jones please check",
		Type:           "instruction",
		Channel:        "web",
		ConversationID: dmConvID,
		ChatV2Origin:   true,
		DispatchState:  store.MessageDispatchPending,
		CreatedAt:      time.Now().UTC(),
	}
	require.NoError(t, s.CreateMessage(ctx, newRow))
	require.True(t, shouldTranslateHeldWebMentions(newRow))
	smNew := &messages.StructuredMessage{Msg: newRow.Msg}
	require.NoError(t, srv.enrichHeldWebMentions(ctx, newRow, smNew, newHeldWebMentionCache()))
	assert.Contains(t, smNew.Msg, "bob@example.com", "new-binary ChatV2Origin row must translate @mention without thread_id")

	// Pre-P5e row: ChatV2Origin=false, ConversationID empty, legacy thread_id set in DB.
	legacyRow := &store.Message{
		ID:            uuid.NewString(),
		ProjectID:     proj.ID,
		Sender:        "user:" + alice.Email,
		SenderID:      alice.ID,
		Recipient:     "agent:" + agent.Slug,
		RecipientID:   agent.ID,
		AgentID:       agent.ID,
		Msg:           "hey @bob-jones legacy check",
		Type:          "instruction",
		Channel:       "web",
		ChatV2Origin:  false,
		DispatchState: store.MessageDispatchPending,
		CreatedAt:     time.Now().UTC(),
	}
	require.NoError(t, s.CreateMessage(ctx, legacyRow))
	testSetLegacyMessageThreadID(t, s, legacyRow.ID, dmKey)

	require.True(t, shouldTranslateHeldWebMentions(legacyRow))
	smLegacy := &messages.StructuredMessage{Msg: legacyRow.Msg}
	require.NoError(t, srv.enrichHeldWebMentions(ctx, legacyRow, smLegacy, newHeldWebMentionCache()))
	assert.Contains(t, smLegacy.Msg, "bob@example.com", "pre-P5e row without ChatV2Origin must translate @mention via LegacyThreadIDReader")

	// Non-chat-v2 direct row: ChatV2Origin=false, thread_id NULL -> must NOT translate.
	directRow := &store.Message{
		ID:            uuid.NewString(),
		ProjectID:     proj.ID,
		Sender:        "user:" + alice.Email,
		SenderID:      alice.ID,
		Recipient:     "agent:" + agent.Slug,
		RecipientID:   agent.ID,
		AgentID:       agent.ID,
		Msg:           "hey @bob-jones verbatim",
		Type:          "instruction",
		Channel:       "web",
		ChatV2Origin:  false,
		DispatchState: store.MessageDispatchPending,
		CreatedAt:     time.Now().UTC(),
	}
	require.NoError(t, s.CreateMessage(ctx, directRow))
	smDirect := &messages.StructuredMessage{Msg: directRow.Msg}
	require.NoError(t, srv.enrichHeldWebMentions(ctx, directRow, smDirect, newHeldWebMentionCache()))
	assert.Equal(t, "hey @bob-jones verbatim", smDirect.Msg, "non-chat-v2 row with NULL thread_id must remain verbatim")
}
