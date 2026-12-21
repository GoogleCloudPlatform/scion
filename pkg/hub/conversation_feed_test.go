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
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/eventfeed"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
)

func watchTestUser(t *testing.T, s store.Store, projectID, projectRole string) *store.User {
	t.Helper()
	ctx := context.Background()
	id := uuid.NewString()
	email := id + "@test.com"
	if projectID != "" {
		createTestUserWithProjectRole(t, s, id, email, projectID, projectRole)
	} else {
		require.NoError(t, s.CreateUser(ctx, &store.User{
			ID:          id,
			Email:       email,
			DisplayName: "User",
			Role:        store.UserRoleMember,
			Status:      "active",
		}))
	}
	ensureHubMembership(ctx, s, id)
	u, err := s.GetUser(ctx, id)
	require.NoError(t, err)
	return u
}

func watchTestDirectConv(t *testing.T, s store.Store, kindA, idA, kindB, idB string) *store.Conversation {
	t.Helper()
	extRef, err := messages.DMConversationKey(kindA, idA, kindB, idB)
	require.NoError(t, err)
	now := time.Now().UTC()
	conv := &store.Conversation{
		ID:             uuid.NewString(),
		Kind:           "direct",
		Surface:        "native",
		ExternalRef:    extRef,
		DriftState:     "active",
		LastActivityAt: now,
		CreatedAt:      now,
	}
	require.NoError(t, s.CreateConversation(context.Background(), conv))
	return conv
}

func watchTestGroupConv(t *testing.T, s store.Store, projectID string) *store.Conversation {
	t.Helper()
	now := time.Now().UTC()
	conv := &store.Conversation{
		ID:             uuid.NewString(),
		Kind:           "group",
		Surface:        "native",
		DisplayName:    "watch-group-" + uuid.NewString()[:8],
		DriftState:     "active",
		LastActivityAt: now,
		CreatedAt:      now,
	}
	if projectID != "" {
		conv.ProjectID = &projectID
	}
	require.NoError(t, s.CreateConversation(context.Background(), conv))
	return conv
}

func callBearer(t *testing.T, srv *Server, token, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

// Criterion 12: Authz parity between GET /api/v1/conversations/{id}/messages
// and GET /api/v1/conversations/{id}/watch across DM key, cross-project gate,
// group project read, UAT scopes, and refused credentials (delegated & federation).
func TestConversationWatch_AuthzParity(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	projA := uuid.NewString()
	projB := uuid.NewString()
	require.NoError(t, s.CreateProject(ctx, &store.Project{ID: projA, Name: "Proj A", Slug: "proj-a-" + projA[:8]}))
	require.NoError(t, s.CreateProject(ctx, &store.Project{ID: projB, Name: "Proj B", Slug: "proj-b-" + projB[:8]}))

	memberA := watchTestUser(t, s, projA, store.ProjectRoleMember)
	outsider := watchTestUser(t, s, "", "")

	agentA := &store.Agent{ID: uuid.NewString(), Slug: "agent-a", Name: "Agent A", ProjectID: projA, Phase: string(state.PhaseRunning)}
	agentB := &store.Agent{ID: uuid.NewString(), Slug: "agent-b", Name: "Agent B", ProjectID: projB, Phase: string(state.PhaseRunning)}
	require.NoError(t, s.CreateAgent(ctx, agentA))
	require.NoError(t, s.CreateAgent(ctx, agentB))

	dmUserAgent := watchTestDirectConv(t, s, "user", memberA.ID, "agent", agentA.ID)
	dmCrossProj := watchTestDirectConv(t, s, "agent", agentA.ID, "agent", agentB.ID)
	groupA := watchTestGroupConv(t, s, projA)

	assertParity := func(name string, wantStatus int, call func(path string) *httptest.ResponseRecorder, convID string) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			msgRec := call("/api/v1/conversations/" + convID + "/messages")
			watchRec := call("/api/v1/conversations/" + convID + "/watch?wait=0")
			assert.Equal(t, wantStatus, msgRec.Code, "/messages body: %s", msgRec.Body.String())
			assert.Equal(t, msgRec.Code, watchRec.Code, "/watch body: %s", watchRec.Body.String())
		})
	}

	// 1. DM canonical key (session user)
	assertParity("dm participant user allowed", http.StatusOK, func(p string) *httptest.ResponseRecorder {
		return doRequestAsUser(t, srv, memberA, http.MethodGet, p, nil)
	}, dmUserAgent.ID)
	assertParity("dm outsider user denied", http.StatusForbidden, func(p string) *httptest.ResponseRecorder {
		return doRequestAsUser(t, srv, outsider, http.MethodGet, p, nil)
	}, dmUserAgent.ID)

	// 2. Group project read (session user)
	assertParity("group project member allowed", http.StatusOK, func(p string) *httptest.ResponseRecorder {
		return doRequestAsUser(t, srv, memberA, http.MethodGet, p, nil)
	}, groupA.ID)
	assertParity("group outsider denied", http.StatusForbidden, func(p string) *httptest.ResponseRecorder {
		return doRequestAsUser(t, srv, outsider, http.MethodGet, p, nil)
	}, groupA.ID)

	// 3. Cross-project agent DM read gate (hub cross-project disabled by default)
	assertParity("cross-project agent DM denied", http.StatusForbidden, func(p string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, p, nil)
		req = req.WithContext(agentContextWithScopes(agentA.ID, projA, []AgentTokenScope{ScopeProjectRead}))
		rec := httptest.NewRecorder()
		srv.handleConversationRoutes(rec, req)
		return rec
	}, dmCrossProj.ID)

	// 4. UAT scopes: DM needs inbox:read + agent:read inside peer agent's project;
	// group needs project:read.
	tokDMOK := mintHubConfigToken(t, srv, memberA.ID, projectBoundary(projA), "inbox:read", "agent:read")
	tokDMNoAgent := mintHubConfigToken(t, srv, memberA.ID, projectBoundary(projA), "inbox:read")
	tokGroupOK := mintHubConfigToken(t, srv, memberA.ID, projectBoundary(projA), "project:read")

	assertParity("UAT DM inbox:read+agent:read allowed", http.StatusOK, func(p string) *httptest.ResponseRecorder {
		return callBearer(t, srv, tokDMOK, p)
	}, dmUserAgent.ID)
	assertParity("UAT DM inbox:read without agent:read denied", http.StatusForbidden, func(p string) *httptest.ResponseRecorder {
		return callBearer(t, srv, tokDMNoAgent, p)
	}, dmUserAgent.ID)
	assertParity("UAT DM project:read only denied", http.StatusForbidden, func(p string) *httptest.ResponseRecorder {
		return callBearer(t, srv, tokGroupOK, p)
	}, dmUserAgent.ID)
	assertParity("UAT group project:read allowed", http.StatusOK, func(p string) *httptest.ResponseRecorder {
		return callBearer(t, srv, tokGroupOK, p)
	}, groupA.ID)

	// 5. Refused credentials: delegated agent token & federation token.
	assertParity("delegated agent credential refused", http.StatusForbidden, func(p string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, p, nil)
		reqCtx := agentContextWithScopes(agentA.ID, projA, []AgentTokenScope{ScopeProjectRead})
		reqCtx = contextWithCredentialContext(reqCtx, CredentialContext{Kind: CredentialKind(AuthTypeAgentDelegation), Type: "agent"})
		req = req.WithContext(reqCtx)
		rec := httptest.NewRecorder()
		srv.handleConversationRoutes(rec, req)
		return rec
	}, dmUserAgent.ID)

	assertParity("federation credential refused", http.StatusForbidden, func(p string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, p, nil)
		reqCtx := contextWithIdentity(req.Context(), NewAuthenticatedUser(memberA.ID, memberA.Email, memberA.DisplayName, memberA.Role, "federation"))
		reqCtx = contextWithCredentialContext(reqCtx, CredentialContext{Kind: CredentialKindFederation, Type: "user"})
		req = req.WithContext(reqCtx)
		rec := httptest.NewRecorder()
		srv.handleConversationRoutes(rec, req)
		return rec
	}, dmUserAgent.ID)
}

// Criterion 13: Experiment off returns 404; wait is clamped to 55s; a wait
// longer than Server.WriteTimeout (5s with a 6s wait) completes with 200 OK.
func TestConversationWatch_ExperimentWaitClampAndWriteDeadline(t *testing.T) {
	// Wait clamping unit checks.
	d, err := parseWatchWait("120s")
	require.NoError(t, err)
	assert.Equal(t, 55*time.Second, d)

	d, err = parseWatchWait("999")
	require.NoError(t, err)
	assert.Equal(t, 55*time.Second, d)

	d, err = parseWatchWait("")
	require.NoError(t, err)
	assert.Equal(t, 30*time.Second, d)

	_, err = parseWatchWait("-1s")
	assert.Error(t, err)

	srv, s := testServer(t)
	ctx := context.Background()
	projID := uuid.NewString()
	require.NoError(t, s.CreateProject(ctx, &store.Project{ID: projID, Name: "P", Slug: "p-" + projID[:8]}))
	user := watchTestUser(t, s, projID, store.ProjectRoleMember)
	conv := watchTestGroupConv(t, s, projID)

	// Experiment off -> 404.
	offReg, regErr := experiments.NewRegistry([]experiments.Experiment{
		testExperiment(experiments.ConversationWatch, false, experiments.LayerServer),
	}, nil)
	require.NoError(t, regErr)
	srv.setExperimentRegistry(offReg)
	recOff := doRequestAsUser(t, srv, user, http.MethodGet, "/api/v1/conversations/"+conv.ID+"/watch?wait=0", nil)
	assert.Equal(t, http.StatusNotFound, recOff.Code)

	// Restore default registry (hub.conversation_watch default true).
	srv.setExperimentRegistry(nil)

	// Real HTTP server with WriteTimeout=5s handling a 6s watch wait -> 200 OK.
	tok := mintHubConfigToken(t, srv, user.ID, projectBoundary(projID), "project:read")
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	httpSrv := &http.Server{
		Handler:      srv.Handler(),
		WriteTimeout: 5 * time.Second,
	}
	go func() { _ = httpSrv.Serve(ln) }()
	t.Cleanup(func() { _ = httpSrv.Close() })

	client := &http.Client{Timeout: 15 * time.Second}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+ln.Addr().String()+"/api/v1/conversations/"+conv.ID+"/watch?wait=6s", nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+tok)

	resp, err := client.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "no-store", resp.Header.Get("Cache-Control"))
	assert.Equal(t, "no", resp.Header.Get("X-Accel-Buffering"))

	var body conversationWatchResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&body))
	assert.True(t, body.TimedOut)
	assert.Empty(t, body.Events)
	assert.NotEmpty(t, body.NextCursor)
}

// Criterion 14 & 17: Any CreateMessage path wakes a waiting poll via
// feedNotifier + feedWaker without double-publishing user.<id>.message, and
// after_message returns replies already committed before watch started.
func TestConversationWatch_CreateMessageWakesPoll(t *testing.T) {
	srv, s := testServer(t)
	ep := NewChannelEventPublisher()
	t.Cleanup(ep.Close)
	srv.SetEventPublisher(ep)

	ctx := context.Background()
	projID := uuid.NewString()
	require.NoError(t, s.CreateProject(ctx, &store.Project{ID: projID, Name: "P", Slug: "p-" + projID[:8]}))
	user := watchTestUser(t, s, projID, store.ProjectRoleMember)
	agent := &store.Agent{ID: uuid.NewString(), Slug: "a1", Name: "Agent 1", ProjectID: projID, Phase: string(state.PhaseRunning)}
	require.NoError(t, s.CreateAgent(ctx, agent))
	dm := watchTestDirectConv(t, s, "user", user.ID, "agent", agent.ID)

	// Send initial user message (seq 1).
	sent := &store.Message{
		ID:             uuid.NewString(),
		ProjectID:      projID,
		ConversationID: dm.ID,
		Sender:         "user:" + user.Email,
		SenderID:       user.ID,
		Recipient:      "agent:" + agent.Slug,
		RecipientID:    agent.ID,
		Msg:            "do X",
		Type:           "instruction",
		DispatchState:  store.MessageDispatchDispatched,
	}
	require.NoError(t, s.CreateMessage(ctx, sent))

	// Subscribe to user.<id>.message to prove feedNotifier does NOT double-publish.
	userMsgCh, unsubUser := ep.Subscribe("user." + user.ID + ".message")
	defer unsubUser()

	// Start waiting watch poll in background.
	resCh := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		rec := doRequestAsUser(t, srv, user, http.MethodGet,
			"/api/v1/conversations/"+dm.ID+"/watch?after_message="+sent.ID+"&wait=5s", nil)
		resCh <- rec
	}()

	time.Sleep(50 * time.Millisecond)

	// Persist reply via store.CreateMessage directly (covers all writer paths,
	// including scheduled/held messages).
	reply := &store.Message{
		ID:             uuid.NewString(),
		ProjectID:      projID,
		ConversationID: dm.ID,
		Sender:         "agent:" + agent.Slug,
		SenderID:       agent.ID,
		Recipient:      "user:" + user.Email,
		RecipientID:    user.ID,
		Msg:            "done X",
		Type:           "instruction",
		DispatchState:  store.MessageDispatchDispatched,
	}
	start := time.Now()
	require.NoError(t, s.CreateMessage(ctx, reply))

	select {
	case rec := <-resCh:
		assert.Less(t, time.Since(start), time.Second, "wakeup should deliver in < 1s")
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var body conversationWatchResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
		require.Len(t, body.Events, 1)
		assert.Equal(t, "msg:"+reply.ID, body.Events[0].EventID)
		assert.Equal(t, "done X", body.Events[0].Data.Msg)
		assert.False(t, body.TimedOut)
	case <-time.After(3 * time.Second):
		t.Fatal("watch poll did not wake up after CreateMessage")
	}

	// Verify feedNotifier did NOT publish to user.<id>.message.
	select {
	case evt := <-userMsgCh:
		t.Fatalf("unexpected double-publish on %s", evt.Subject)
	default:
	}

	// Criterion 17: after_message returns reply already committed before watch started.
	recImmediate := doRequestAsUser(t, srv, user, http.MethodGet,
		"/api/v1/conversations/"+dm.ID+"/watch?after_message="+sent.ID+"&wait=0", nil)
	require.Equal(t, http.StatusOK, recImmediate.Code)
	var immBody conversationWatchResponse
	require.NoError(t, json.Unmarshal(recImmediate.Body.Bytes(), &immBody))
	require.Len(t, immBody.Events, 1)
	assert.Equal(t, "msg:"+reply.ID, immBody.Events[0].EventID)

	// 400 invalid_cursor and 410 cursor_expired.
	recBad := doRequestAsUser(t, srv, user, http.MethodGet,
		"/api/v1/conversations/"+dm.ID+"/watch?cursor=not-valid&wait=0", nil)
	assert.Equal(t, http.StatusBadRequest, recBad.Code)

	futureCursor := eventfeed.EncodeCursor(dm.ID, 999)
	recExp := doRequestAsUser(t, srv, user, http.MethodGet,
		"/api/v1/conversations/"+dm.ID+"/watch?cursor="+string(futureCursor)+"&wait=0", nil)
	assert.Equal(t, http.StatusGone, recExp.Code)
}

// Regression test: PromoteDM moving messages from a DM conversation into a new
// topic conversation must re-sequence conversation_seq and update the target
// conversation's last_message_seq so subsequent CreateMessage calls never
// collide on the (conversation_id, conversation_seq) unique index.
func TestPromoteDM_ReallocatesConversationSeqWithoutCollision(t *testing.T) {
	_, s := testServer(t)
	cs, ok := s.(*entadapter.CompositeStore)
	require.True(t, ok, "testServer store must be *entadapter.CompositeStore")
	wcs := NewWebChatStore(cs.DB(), "sqlite")
	require.NoError(t, wcs.Init())

	ctx := context.Background()
	projID := uuid.NewString()
	require.NoError(t, s.CreateProject(ctx, &store.Project{ID: projID, Name: "P", Slug: "p-" + projID[:8]}))
	user := watchTestUser(t, s, projID, store.ProjectRoleMember)
	agent := &store.Agent{ID: uuid.NewString(), Slug: "a1", Name: "Agent 1", ProjectID: projID, Phase: string(state.PhaseRunning)}
	require.NoError(t, s.CreateAgent(ctx, agent))
	dm := watchTestDirectConv(t, s, "user", user.ID, "agent", agent.ID)

	m1 := &store.Message{
		ID:             uuid.NewString(),
		ProjectID:      projID,
		ConversationID: dm.ID,
		Channel:        "web",
		Sender:         "user:" + user.Email,
		SenderID:       user.ID,
		Recipient:      "agent:" + agent.Slug,
		RecipientID:    agent.ID,
		Msg:            "first DM msg",
		Type:           "chat",
		DispatchState:  store.MessageDispatchDispatched,
	}
	require.NoError(t, s.CreateMessage(ctx, m1))
	m2 := &store.Message{
		ID:             uuid.NewString(),
		ProjectID:      projID,
		ConversationID: dm.ID,
		Channel:        "web",
		Sender:         "agent:" + agent.Slug,
		SenderID:       agent.ID,
		Recipient:      "user:" + user.Email,
		RecipientID:    user.ID,
		Msg:            "second DM msg",
		Type:           "chat",
		DispatchState:  store.MessageDispatchDispatched,
	}
	require.NoError(t, s.CreateMessage(ctx, m2))

	now := time.Now().UTC()
	topic, err := wcs.PromoteDM(ctx, WebChatTopic{
		ID:             uuid.NewString(),
		ProjectID:      projID,
		Name:           "promoted-topic",
		CreatedBy:      user.ID,
		CreatedAt:      now,
		LastActivityAt: now,
	}, PromoteKeys{
		DMKey:                dm.ExternalRef,
		DirectConversationID: dm.ID,
	})
	require.NoError(t, err)
	require.NotEmpty(t, topic.ConversationID)

	head, err := s.ConversationHeadSeq(ctx, topic.ConversationID)
	require.NoError(t, err)
	assert.Equal(t, int64(2), head)

	// Next CreateMessage in the promoted topic must succeed with seq 3 (no unique collision).
	m3 := &store.Message{
		ID:             uuid.NewString(),
		ProjectID:      projID,
		ConversationID: topic.ConversationID,
		Channel:        "web",
		Sender:         "user:" + user.Email,
		SenderID:       user.ID,
		Recipient:      "agent:" + agent.Slug,
		RecipientID:    agent.ID,
		Msg:            "after promote",
		Type:           "chat",
		DispatchState:  store.MessageDispatchDispatched,
	}
	require.NoError(t, s.CreateMessage(ctx, m3))
	assert.Equal(t, int64(3), m3.ConversationSeq)

	page, err := s.ListConversationFeed(ctx, store.ConversationFeedQuery{
		ConversationID: topic.ConversationID,
		AfterSeq:       0,
		Filter:         store.ConversationFeedFilterAll,
	})
	require.NoError(t, err)
	require.Len(t, page.Messages, 3)
	assert.Equal(t, []string{m1.ID, m2.ID, m3.ID}, []string{
		page.Messages[0].ID, page.Messages[1].ID, page.Messages[2].ID,
	})
}

// Regression test (O1): CreateMessage inside store.WithTx wakes a waiting poll
// after Commit, and does NOT wake if the transaction rolls back.
func TestConversationWatch_WithTxCreateMessageWakesPoll(t *testing.T) {
	srv, s := testServer(t)
	ep := NewChannelEventPublisher()
	t.Cleanup(ep.Close)
	srv.SetEventPublisher(ep)

	ctx := context.Background()
	projID := uuid.NewString()
	require.NoError(t, s.CreateProject(ctx, &store.Project{ID: projID, Name: "P", Slug: "p-" + projID[:8]}))
	user := watchTestUser(t, s, projID, store.ProjectRoleMember)
	conv := watchTestGroupConv(t, s, projID)

	// Subscribe directly to verify rollback does NOT publish.
	wakeCh, unsub := ep.Subscribe("conversation." + conv.ID + ".message")
	defer unsub()

	rollbackErr := assert.AnError
	err := s.WithTx(ctx, func(tx store.Store) error {
		if cErr := tx.CreateMessage(ctx, &store.Message{
			ID:             uuid.NewString(),
			ProjectID:      projID,
			ConversationID: conv.ID,
			Sender:         "agent:a",
			SenderID:       "a1",
			Recipient:      "user:" + user.Email,
			RecipientID:    user.ID,
			Msg:            "rolled back",
			Type:           "chat",
			DispatchState:  store.MessageDispatchDispatched,
		}); cErr != nil {
			return cErr
		}
		return rollbackErr
	})
	require.ErrorIs(t, err, rollbackErr)
	select {
	case evt := <-wakeCh:
		t.Fatalf("rolled-back tx must not publish wakeup, got %s", evt.Subject)
	default:
	}

	// Start a waiting watch poll, then commit a message inside WithTx.
	resCh := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		resCh <- doRequestAsUser(t, srv, user, http.MethodGet,
			"/api/v1/conversations/"+conv.ID+"/watch?start=head&wait=5s", nil)
	}()
	time.Sleep(50 * time.Millisecond)

	txMsg := &store.Message{
		ID:             uuid.NewString(),
		ProjectID:      projID,
		ConversationID: conv.ID,
		Sender:         "agent:a",
		SenderID:       "a1",
		Recipient:      "user:" + user.Email,
		RecipientID:    user.ID,
		Msg:            "committed in tx",
		Type:           "chat",
		DispatchState:  store.MessageDispatchDispatched,
	}
	start := time.Now()
	require.NoError(t, s.WithTx(ctx, func(tx store.Store) error {
		return tx.CreateMessage(ctx, txMsg)
	}))

	select {
	case rec := <-resCh:
		assert.Less(t, time.Since(start), time.Second, "WithTx commit must wake poll promptly")
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var body conversationWatchResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
		require.Len(t, body.Events, 1)
		assert.Equal(t, "msg:"+txMsg.ID, body.Events[0].EventID)
	case <-time.After(3 * time.Second):
		t.Fatal("watch poll did not wake after WithTx CreateMessage commit")
	}
}

// Table test covering every Identity.Type() value in the Hub (design §4.3.1,
// §10 AC6): user-like identities (user, dev, federated_user, visitor) normalize
// to "user"; federated_agent and federated_service are intentionally NOT mapped.
func TestNormalizeFeedPrincipalKind(t *testing.T) {
	cases := []struct {
		identityType string
		want         string
	}{
		{identityType: "user", want: "user"},
		{identityType: "dev", want: "user"},
		{identityType: "federated_user", want: "user"},
		{identityType: "visitor", want: "user"},
		{identityType: "agent", want: "agent"},
		{identityType: "agent_delegated", want: "agent_delegated"},
		{identityType: "broker", want: "broker"},
		{identityType: "federated_agent", want: "federated_agent"},
		{identityType: "federated_service", want: "federated_service"},
		{identityType: "", want: ""},
	}
	for _, tc := range cases {
		t.Run("type="+tc.identityType, func(t *testing.T) {
			assert.Equal(t, tc.want, normalizeFeedPrincipalKind(tc.identityType))
		})
	}
}

// Phase 3 item 2: start=beginning replays retained history from seq 1, respects
// filter and limit pagination, and cursor/after_message take precedence.
func TestConversationWatch_StartBeginning(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	projID := uuid.NewString()
	require.NoError(t, s.CreateProject(ctx, &store.Project{ID: projID, Name: "P", Slug: "p-" + projID[:8]}))
	user := watchTestUser(t, s, projID, store.ProjectRoleMember)
	otherUser := watchTestUser(t, s, projID, store.ProjectRoleMember)
	agent := &store.Agent{ID: uuid.NewString(), Slug: "a1", Name: "Agent 1", ProjectID: projID, Phase: string(state.PhaseRunning)}
	require.NoError(t, s.CreateAgent(ctx, agent))
	group := watchTestGroupConv(t, s, projID)

	createMsg := func(sender, senderID, recipient, recipientID, body string) *store.Message {
		m := &store.Message{
			ID:             uuid.NewString(),
			ProjectID:      projID,
			ConversationID: group.ID,
			Sender:         sender,
			SenderID:       senderID,
			Recipient:      recipient,
			RecipientID:    recipientID,
			Msg:            body,
			Type:           "chat",
			DispatchState:  store.MessageDispatchDispatched,
		}
		require.NoError(t, s.CreateMessage(ctx, m))
		return m
	}

	// seq 1: caller's own message
	m1 := createMsg("user:"+user.Email, user.ID, "group:g", group.ID, "from-self")
	// seq 2: agent reply to group (not explicitly addressed to user)
	m2 := createMsg("agent:"+agent.Slug, agent.ID, "group:g", group.ID, "from-agent-group")
	// seq 3: agent reply explicitly addressed to user
	m3 := createMsg("agent:"+agent.Slug, agent.ID, "user:"+user.Email, user.ID, "from-agent-to-user")
	// seq 4: other user message
	m4 := createMsg("user:"+otherUser.Email, otherUser.ID, "group:g", group.ID, "from-other-user")

	watchJSON := func(query string) conversationWatchResponse {
		t.Helper()
		rec := doRequestAsUser(t, srv, user, http.MethodGet, "/api/v1/conversations/"+group.ID+"/watch?"+query, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var body conversationWatchResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
		return body
	}

	// start=beginning with default filter (others): replays seq 2, 3, 4 (excludes caller's own m1).
	others := watchJSON("start=beginning&wait=0")
	require.Len(t, others.Events, 3)
	assert.Equal(t, []string{"msg:" + m2.ID, "msg:" + m3.ID, "msg:" + m4.ID}, []string{
		others.Events[0].EventID, others.Events[1].EventID, others.Events[2].EventID,
	})
	assert.False(t, others.HasMore)
	assert.False(t, others.TimedOut)
	assert.Equal(t, eventfeed.EncodeCursor(group.ID, 4), others.NextCursor)

	// start=beginning with filter=all: replays all 4 messages from seq 1.
	all := watchJSON("start=beginning&filter=all&wait=0")
	require.Len(t, all.Events, 4)
	assert.Equal(t, "msg:"+m1.ID, all.Events[0].EventID)
	assert.Equal(t, "msg:"+m4.ID, all.Events[3].EventID)

	// start=beginning with filter=addressed: replays only m3.
	addr := watchJSON("start=beginning&filter=addressed&wait=0")
	require.Len(t, addr.Events, 1)
	assert.Equal(t, "msg:"+m3.ID, addr.Events[0].EventID)
	assert.Equal(t, eventfeed.EncodeCursor(group.ID, 4), addr.NextCursor)

	// Pagination with start=beginning&limit=2, then resume with returned cursor.
	page1 := watchJSON("start=beginning&filter=all&limit=2&wait=0")
	require.Len(t, page1.Events, 2)
	assert.True(t, page1.HasMore)
	assert.Equal(t, []string{"msg:" + m1.ID, "msg:" + m2.ID}, []string{page1.Events[0].EventID, page1.Events[1].EventID})

	// Cursor wins over start=beginning.
	page2 := watchJSON("start=beginning&filter=all&cursor=" + string(page1.NextCursor) + "&wait=0")
	require.Len(t, page2.Events, 2)
	assert.False(t, page2.HasMore)
	assert.Equal(t, []string{"msg:" + m3.ID, "msg:" + m4.ID}, []string{page2.Events[0].EventID, page2.Events[1].EventID})

	// after_message wins over start=beginning.
	afterM2 := watchJSON("start=beginning&filter=all&after_message=" + m2.ID + "&wait=0")
	require.Len(t, afterM2.Events, 2)
	assert.Equal(t, []string{"msg:" + m3.ID, "msg:" + m4.ID}, []string{afterM2.Events[0].EventID, afterM2.Events[1].EventID})
}

func TestConversationWatch_StartTail(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	projID := uuid.NewString()
	require.NoError(t, s.CreateProject(ctx, &store.Project{ID: projID, Name: "P", Slug: "p-" + projID[:8]}))
	user := watchTestUser(t, s, projID, store.ProjectRoleMember)
	agent := &store.Agent{ID: uuid.NewString(), Slug: "a1", Name: "Agent 1", ProjectID: projID, Phase: string(state.PhaseRunning)}
	require.NoError(t, s.CreateAgent(ctx, agent))
	group := watchTestGroupConv(t, s, projID)

	createMsg := func(sender, senderID, body string) *store.Message {
		m := &store.Message{
			ID:             uuid.NewString(),
			ProjectID:      projID,
			ConversationID: group.ID,
			Sender:         sender,
			SenderID:       senderID,
			Recipient:      "group:g",
			RecipientID:    group.ID,
			Msg:            body,
			Type:           "chat",
			DispatchState:  store.MessageDispatchDispatched,
		}
		require.NoError(t, s.CreateMessage(ctx, m))
		return m
	}

	m1 := createMsg("agent:"+agent.Slug, agent.ID, "one")
	m2 := createMsg("agent:"+agent.Slug, agent.ID, "two")
	m3 := createMsg("user:"+user.Email, user.ID, "three-self")
	m4 := createMsg("agent:"+agent.Slug, agent.ID, "four")
	m5 := createMsg("agent:"+agent.Slug, agent.ID, "five")

	watchJSON := func(query string) conversationWatchResponse {
		t.Helper()
		rec := doRequestAsUser(t, srv, user, http.MethodGet, "/api/v1/conversations/"+group.ID+"/watch?"+query, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var body conversationWatchResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
		return body
	}

	// head > limit with filter=all returns the last 2 messages in ascending order.
	tail2 := watchJSON("start=tail&filter=all&limit=2&wait=0")
	require.Len(t, tail2.Events, 2)
	assert.Equal(t, []string{"msg:" + m4.ID, "msg:" + m5.ID}, []string{tail2.Events[0].EventID, tail2.Events[1].EventID})
	assert.False(t, tail2.HasMore)
	assert.False(t, tail2.TimedOut)
	assert.Equal(t, eventfeed.EncodeCursor(group.ID, 5), tail2.NextCursor)

	// head > limit with default filter=others excludes caller's own m3 from the last 3 seqs.
	tailOthers := watchJSON("start=tail&limit=3&wait=0")
	require.Len(t, tailOthers.Events, 2)
	assert.Equal(t, []string{"msg:" + m4.ID, "msg:" + m5.ID}, []string{tailOthers.Events[0].EventID, tailOthers.Events[1].EventID})
	assert.Equal(t, eventfeed.EncodeCursor(group.ID, 5), tailOthers.NextCursor)

	// head < limit returns all retained messages.
	tailAll := watchJSON("start=tail&filter=all&limit=10&wait=0")
	require.Len(t, tailAll.Events, 5)
	assert.Equal(t, "msg:"+m1.ID, tailAll.Events[0].EventID)
	assert.Equal(t, "msg:"+m2.ID, tailAll.Events[1].EventID)
	assert.Equal(t, "msg:"+m5.ID, tailAll.Events[4].EventID)

	// Explicit cursor takes precedence over start=tail.
	afterM2 := watchJSON("start=tail&filter=all&limit=2&cursor=" + string(eventfeed.EncodeCursor(group.ID, 2)) + "&wait=0")
	require.Len(t, afterM2.Events, 2)
	assert.True(t, afterM2.HasMore)
	assert.Equal(t, []string{"msg:" + m3.ID, "msg:" + m4.ID}, []string{afterM2.Events[0].EventID, afterM2.Events[1].EventID})
}

// Phase 3 item 3: Membership revocation ends an in-flight watch poll early with
// 200 OK (empty events, current cursor), and the next poll gets 403 Forbidden
// (design §3.5 "Revalidation").
func TestConversationWatch_MembershipRevocationEarlyReturn(t *testing.T) {
	srv, s := testServer(t)
	ep := NewChannelEventPublisher()
	t.Cleanup(ep.Close)
	srv.SetEventPublisher(ep)

	ctx := context.Background()
	projID := uuid.NewString()
	require.NoError(t, s.CreateProject(ctx, &store.Project{ID: projID, Name: "P", Slug: "p-" + projID[:8]}))
	member := watchTestUser(t, s, projID, store.ProjectRoleMember)
	group := watchTestGroupConv(t, s, projID)

	// Seed one message so current cursor is non-zero (seq 1).
	seed := &store.Message{
		ID:             uuid.NewString(),
		ProjectID:      projID,
		ConversationID: group.ID,
		Sender:         "agent:a1",
		SenderID:       "a1",
		Recipient:      "group:g",
		RecipientID:    group.ID,
		Msg:            "seed",
		Type:           "chat",
		DispatchState:  store.MessageDispatchDispatched,
	}
	require.NoError(t, s.CreateMessage(ctx, seed))

	resCh := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		resCh <- doRequestAsUser(t, srv, member, http.MethodGet,
			"/api/v1/conversations/"+group.ID+"/watch?start=head&wait=5s", nil)
	}()

	time.Sleep(50 * time.Millisecond)

	// Revoke project membership and publish membership-changed event.
	bindings, err := s.ListRoleBindingsForPrincipal(ctx, store.RoleBindingPrincipalUser, member.ID)
	require.NoError(t, err)
	for _, b := range bindings {
		if b.ScopeType == "project" && b.ScopeID == projID {
			require.NoError(t, s.DeleteRoleBinding(ctx, b.ID))
		}
	}
	start := time.Now()
	srv.publishMembershipChanged(member.ID, projID)

	var firstBody conversationWatchResponse
	select {
	case rec := <-resCh:
		assert.Less(t, time.Since(start), time.Second, "membership revocation must end poll early")
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &firstBody))
		assert.Empty(t, firstBody.Events)
		assert.False(t, firstBody.TimedOut)
		assert.Equal(t, int64(1000), firstBody.RetryAfterMs)
		assert.Equal(t, eventfeed.EncodeCursor(group.ID, 1), firstBody.NextCursor)
	case <-time.After(3 * time.Second):
		t.Fatal("watch poll did not return early after membership revocation")
	}

	// Next poll with the returned cursor is re-authorized and gets 403.
	nextRec := doRequestAsUser(t, srv, member, http.MethodGet,
		"/api/v1/conversations/"+group.ID+"/watch?cursor="+string(firstBody.NextCursor)+"&wait=0", nil)
	assert.Equal(t, http.StatusForbidden, nextRec.Code, nextRec.Body.String())
}

// Phase 3 item 4: Server shutdown (BeginShutdown) ends an in-flight watch poll
// early with 200 OK (empty events, current cursor) instead of an empty body
// (design §3.6 "Shutdown").
func TestConversationWatch_ShutdownDrainEarlyReturn(t *testing.T) {
	srv, s := testServer(t)
	ep := NewChannelEventPublisher()
	t.Cleanup(ep.Close)
	srv.SetEventPublisher(ep)

	ctx := context.Background()
	projID := uuid.NewString()
	require.NoError(t, s.CreateProject(ctx, &store.Project{ID: projID, Name: "P", Slug: "p-" + projID[:8]}))
	user := watchTestUser(t, s, projID, store.ProjectRoleMember)
	group := watchTestGroupConv(t, s, projID)

	seed := &store.Message{
		ID:             uuid.NewString(),
		ProjectID:      projID,
		ConversationID: group.ID,
		Sender:         "agent:a1",
		SenderID:       "a1",
		Recipient:      "group:g",
		RecipientID:    group.ID,
		Msg:            "seed",
		Type:           "chat",
		DispatchState:  store.MessageDispatchDispatched,
	}
	require.NoError(t, s.CreateMessage(ctx, seed))

	resCh := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		resCh <- doRequestAsUser(t, srv, user, http.MethodGet,
			"/api/v1/conversations/"+group.ID+"/watch?start=head&wait=5s", nil)
	}()

	time.Sleep(50 * time.Millisecond)

	start := time.Now()
	srv.BeginShutdown()

	select {
	case rec := <-resCh:
		assert.Less(t, time.Since(start), time.Second, "BeginShutdown must end poll early")
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var body conversationWatchResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
		assert.Empty(t, body.Events)
		assert.False(t, body.TimedOut)
		assert.Equal(t, int64(1000), body.RetryAfterMs)
		assert.Equal(t, eventfeed.EncodeCursor(group.ID, 1), body.NextCursor)
	case <-time.After(3 * time.Second):
		t.Fatal("watch poll did not return early on BeginShutdown")
	}
}

// Phase 3 item 1 (Q-B): Pins current group filter=addressed behavior both
// through the real group send handler (an @user body mention creates no
// user-principal message_addressees row and is omitted by filter=addressed)
// and at the feed filter level (explicit recipient and message_addressees rows
// match, while filter=others delivers the body mention).
func TestConversationWatch_GroupFilterAddressed_QB(t *testing.T) {
	srv, s := testServer(t)
	cs, ok := s.(*entadapter.CompositeStore)
	require.True(t, ok, "testServer store must be *entadapter.CompositeStore")
	wcs := NewWebChatStore(cs.DB(), "sqlite")
	require.NoError(t, wcs.Init())
	srv.SetWebChatStore(wcs)

	ctx := context.Background()

	projID := uuid.NewString()
	require.NoError(t, s.CreateProject(ctx, &store.Project{ID: projID, Name: "P", Slug: "p-" + projID[:8]}))
	user := watchTestUser(t, s, projID, store.ProjectRoleMember)
	senderUser := watchTestUser(t, s, projID, store.ProjectRoleMember)
	agent := &store.Agent{ID: uuid.NewString(), Slug: "a1", Name: "Agent 1", ProjectID: projID, Phase: string(state.PhaseRunning)}
	require.NoError(t, s.CreateAgent(ctx, agent))

	now := time.Now().UTC()
	topicID := uuid.NewString()
	require.NoError(t, wcs.CreateTopic(ctx, WebChatTopic{
		ID:             topicID,
		ProjectID:      projID,
		Name:           "qb-group-thread",
		CreatedBy:      senderUser.ID,
		CreatedAt:      now,
		LastActivityAt: now,
	}))
	topic, err := wcs.GetTopic(ctx, topicID)
	require.NoError(t, err)
	require.NotNil(t, topic)
	require.NotEmpty(t, topic.ConversationID)

	// 1. Real group send handler with an @user body mention: verify no
	// user-principal message_addressees row is written and filter=addressed omits it.
	postRec := doRequestAsUser(t, srv, senderUser, http.MethodPost,
		"/api/v1/chat/conversations/"+topic.ID+"/messages",
		map[string]string{"content": "Hey @" + user.Email + ", check this out"})
	require.Equal(t, http.StatusCreated, postRec.Code, postRec.Body.String())
	var postResp chatMessageResponse
	require.NoError(t, json.Unmarshal(postRec.Body.Bytes(), &postResp))
	require.NotEmpty(t, postResp.ID)

	addressees, err := s.ListAddressees(ctx, postResp.ID)
	require.NoError(t, err)
	for _, a := range addressees {
		assert.NotEqual(t, "user", a.PrincipalKind,
			"group body @-mention must not create a user-principal message_addressees row")
	}

	// 2. Explicit user recipient.
	explicitRecip := &store.Message{
		ID:             uuid.NewString(),
		ProjectID:      projID,
		ConversationID: topic.ConversationID,
		Sender:         "agent:" + agent.Slug,
		SenderID:       agent.ID,
		Recipient:      "user:" + user.Email,
		RecipientID:    user.ID,
		Msg:            "Direct reply in group",
		Type:           "chat",
		DispatchState:  store.MessageDispatchDispatched,
	}
	require.NoError(t, s.CreateMessage(ctx, explicitRecip))

	// 3. Explicit message_addressees row for (user, user.ID).
	addresseeRowMsg := &store.Message{
		ID:             uuid.NewString(),
		ProjectID:      projID,
		ConversationID: topic.ConversationID,
		Sender:         "agent:" + agent.Slug,
		SenderID:       agent.ID,
		Recipient:      "group:g",
		RecipientID:    topic.ConversationID,
		Msg:            "Addressed via message_addressees",
		Type:           "chat",
		DispatchState:  store.MessageDispatchDispatched,
	}
	require.NoError(t, s.CreateMessage(ctx, addresseeRowMsg))
	require.NoError(t, s.AddAddressee(ctx, &store.MessageAddressee{
		ID:            uuid.NewString(),
		MessageID:     addresseeRowMsg.ID,
		PrincipalKind: "user",
		PrincipalID:   user.ID,
		Via:           "explicit",
		DeliveryState: "delivered",
	}))

	// filter=addressed matches explicit recipient + message_addressees, NOT the
	// real group-handler body @-mention.
	recAddr := doRequestAsUser(t, srv, user, http.MethodGet,
		"/api/v1/conversations/"+topic.ConversationID+"/watch?start=beginning&filter=addressed&wait=0", nil)
	require.Equal(t, http.StatusOK, recAddr.Code, recAddr.Body.String())
	var addrBody conversationWatchResponse
	require.NoError(t, json.Unmarshal(recAddr.Body.Bytes(), &addrBody))
	require.Len(t, addrBody.Events, 2)
	assert.Equal(t, []string{"msg:" + explicitRecip.ID, "msg:" + addresseeRowMsg.ID}, []string{
		addrBody.Events[0].EventID, addrBody.Events[1].EventID,
	})

	// filter=others (recommended for group threads) delivers all three, including the body @-mention.
	recOthers := doRequestAsUser(t, srv, user, http.MethodGet,
		"/api/v1/conversations/"+topic.ConversationID+"/watch?start=beginning&filter=others&wait=0", nil)
	require.Equal(t, http.StatusOK, recOthers.Code, recOthers.Body.String())
	var othersBody conversationWatchResponse
	require.NoError(t, json.Unmarshal(recOthers.Body.Bytes(), &othersBody))
	require.Len(t, othersBody.Events, 3)
	assert.Equal(t, "msg:"+postResp.ID, othersBody.Events[0].EventID)
}

// Phase 3 item 7: DevUser (SCION_DEV_TOKEN, Type()=="dev") has /messages and
// /watch parity on a DM it participates in (user:<DevUserID>), is still denied
// on DMs it is not part of, and an agent with a colliding UUID == DevUserID is
// still denied (user/agent separation intact).
func TestConversationWatch_DevUserDMAuthzParity(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	projID := uuid.NewString()
	require.NoError(t, s.CreateProject(ctx, &store.Project{ID: projID, Name: "P", Slug: "p-" + projID[:8]}))
	otherUser := watchTestUser(t, s, projID, store.ProjectRoleMember)
	agentA := &store.Agent{ID: uuid.NewString(), Slug: "agent-a", Name: "Agent A", ProjectID: projID, Phase: string(state.PhaseRunning)}
	require.NoError(t, s.CreateAgent(ctx, agentA))

	// DM created by dev-auth user: authenticatedSender stores "user:<DevUserID>".
	dmDev := watchTestDirectConv(t, s, "user", DevUserID, "agent", agentA.ID)
	// DM belonging to another user (DevUser is NOT a participant).
	dmOther := watchTestDirectConv(t, s, "user", otherUser.ID, "agent", agentA.ID)

	// Seed one own message and one agent reply in dmDev.
	require.NoError(t, s.CreateMessage(ctx, &store.Message{
		ID:             uuid.NewString(),
		ProjectID:      projID,
		ConversationID: dmDev.ID,
		Sender:         "user:dev@localhost",
		SenderID:       DevUserID,
		Recipient:      "agent:" + agentA.Slug,
		RecipientID:    agentA.ID,
		Msg:            "dev prompt",
		Type:           "chat",
		DispatchState:  store.MessageDispatchDispatched,
	}))
	reply := &store.Message{
		ID:             uuid.NewString(),
		ProjectID:      projID,
		ConversationID: dmDev.ID,
		Sender:         "agent:" + agentA.Slug,
		SenderID:       agentA.ID,
		Recipient:      "user:dev@localhost",
		RecipientID:    DevUserID,
		Msg:            "agent reply to dev",
		Type:           "chat",
		DispatchState:  store.MessageDispatchDispatched,
	}
	require.NoError(t, s.CreateMessage(ctx, reply))

	dispatchConv := func(rec *httptest.ResponseRecorder, req *http.Request) {
		switch req.URL.Path {
		case "/api/v1/conversations":
			srv.handleListConversations(rec, req)
		case "/api/v1/conversations/resolve":
			srv.handleConversationResolve(rec, req)
		default:
			srv.handleConversationRoutes(rec, req)
		}
	}

	callAsDev := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		devIdent := NewDevUser(DevUserConfig{})
		reqCtx := contextWithIdentity(req.Context(), devIdent)
		reqCtx = contextWithCredentialContext(reqCtx, CredentialContext{Kind: CredentialKindDev, Type: "dev"})
		req = req.WithContext(reqCtx)
		rec := httptest.NewRecorder()
		dispatchConv(rec, req)
		return rec
	}

	// 1. DevUser on its own DM: /messages and /watch both 200 OK; watch delivers reply and filters own send.
	msgOwn := callAsDev("/api/v1/conversations/" + dmDev.ID + "/messages")
	watchOwn := callAsDev("/api/v1/conversations/" + dmDev.ID + "/watch?start=beginning&wait=0")
	assert.Equal(t, http.StatusOK, msgOwn.Code, msgOwn.Body.String())
	require.Equal(t, http.StatusOK, watchOwn.Code, watchOwn.Body.String())
	var body conversationWatchResponse
	require.NoError(t, json.Unmarshal(watchOwn.Body.Bytes(), &body))
	require.Len(t, body.Events, 1)
	assert.Equal(t, "msg:"+reply.ID, body.Events[0].EventID)

	// 2. DevUser on someone else's DM: both /messages and /watch return 403 Forbidden.
	msgOther := callAsDev("/api/v1/conversations/" + dmOther.ID + "/messages")
	watchOther := callAsDev("/api/v1/conversations/" + dmOther.ID + "/watch?wait=0")
	assert.Equal(t, http.StatusForbidden, msgOther.Code, msgOther.Body.String())
	assert.Equal(t, http.StatusForbidden, watchOther.Code, watchOther.Body.String())

	// 3. Agent with colliding UUID == DevUserID on user:<DevUserID> DM: still 403 Forbidden.
	callAsCollidingAgent := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req = req.WithContext(agentContextWithScopes(DevUserID, projID, []AgentTokenScope{ScopeProjectRead}))
		rec := httptest.NewRecorder()
		dispatchConv(rec, req)
		return rec
	}
	msgAgent := callAsCollidingAgent("/api/v1/conversations/" + dmDev.ID + "/messages")
	watchAgent := callAsCollidingAgent("/api/v1/conversations/" + dmDev.ID + "/watch?wait=0")
	assert.Equal(t, http.StatusForbidden, msgAgent.Code, msgAgent.Body.String())
	assert.Equal(t, http.StatusForbidden, watchAgent.Code, watchAgent.Body.String())

	// Add participant rows matching what DM creation writes (principal_kind="user" / "agent")
	// to test list and resolve consistency (R1).
	now := time.Now().UTC()
	for _, p := range []*store.ConversationParticipant{
		{ID: uuid.NewString(), ConversationID: dmDev.ID, PrincipalKind: "user", PrincipalID: DevUserID, Role: "member", JoinedAt: now},
		{ID: uuid.NewString(), ConversationID: dmDev.ID, PrincipalKind: "agent", PrincipalID: agentA.ID, Role: "member", JoinedAt: now},
		{ID: uuid.NewString(), ConversationID: dmOther.ID, PrincipalKind: "user", PrincipalID: otherUser.ID, Role: "member", JoinedAt: now},
		{ID: uuid.NewString(), ConversationID: dmOther.ID, PrincipalKind: "agent", PrincipalID: agentA.ID, Role: "member", JoinedAt: now},
	} {
		require.NoError(t, s.AddParticipant(ctx, p))
	}

	// 4. List conversations: DevUser sees own DM (with DMPeer labeled) and NOT dmOther.
	listDev := callAsDev("/api/v1/conversations")
	require.Equal(t, http.StatusOK, listDev.Code, listDev.Body.String())
	var listDevBody struct {
		Conversations []conversationResponse `json:"conversations"`
	}
	require.NoError(t, json.Unmarshal(listDev.Body.Bytes(), &listDevBody))
	require.Len(t, listDevBody.Conversations, 1)
	assert.Equal(t, dmDev.ID, listDevBody.Conversations[0].ID)
	require.NotNil(t, listDevBody.Conversations[0].DMPeer)
	assert.Equal(t, "agent", listDevBody.Conversations[0].DMPeer.Kind)
	assert.Equal(t, agentA.ID, listDevBody.Conversations[0].DMPeer.ID)

	// 5. List conversations: colliding-UUID agent does NOT see dmDev.
	listAgent := callAsCollidingAgent("/api/v1/conversations")
	require.Equal(t, http.StatusOK, listAgent.Code, listAgent.Body.String())
	var listAgentBody struct {
		Conversations []conversationResponse `json:"conversations"`
	}
	require.NoError(t, json.Unmarshal(listAgent.Body.Bytes(), &listAgentBody))
	assert.Empty(t, listAgentBody.Conversations)

	// 6. Resolve conv:<uuid>: DevUser resolves own DM (200), gets 404 on dmOther.
	resDevOwn := callAsDev("/api/v1/conversations/resolve?reference=conv:" + dmDev.ID)
	require.Equal(t, http.StatusOK, resDevOwn.Code, resDevOwn.Body.String())
	var resDevOwnBody conversationResolveResponse
	require.NoError(t, json.Unmarshal(resDevOwn.Body.Bytes(), &resDevOwnBody))
	assert.True(t, resDevOwnBody.Exists)
	require.NotNil(t, resDevOwnBody.Conversation)
	assert.Equal(t, dmDev.ID, resDevOwnBody.Conversation.ID)

	resDevOther := callAsDev("/api/v1/conversations/resolve?reference=conv:" + dmOther.ID)
	assert.Equal(t, http.StatusNotFound, resDevOther.Code, resDevOther.Body.String())

	// 7. Resolve @agent: DevUser resolves @agentA to dmDev.
	resDevAgent := callAsDev("/api/v1/conversations/resolve?reference=@" + agentA.Slug + "&project_id=" + projID)
	require.Equal(t, http.StatusOK, resDevAgent.Code, resDevAgent.Body.String())
	var resDevAgentBody conversationResolveResponse
	require.NoError(t, json.Unmarshal(resDevAgent.Body.Bytes(), &resDevAgentBody))
	assert.True(t, resDevAgentBody.Exists)
	require.NotNil(t, resDevAgentBody.Conversation)
	assert.Equal(t, dmDev.ID, resDevAgentBody.Conversation.ID)

	// 8. Resolve conv:<uuid>: colliding-UUID agent gets 404 on dmDev.
	resAgentOwn := callAsCollidingAgent("/api/v1/conversations/resolve?reference=conv:" + dmDev.ID)
	assert.Equal(t, http.StatusNotFound, resAgentOwn.Code, resAgentOwn.Body.String())
}

func TestConversationWatch_SSEMode(t *testing.T) {
	srv, s := testServer(t)
	ep := NewChannelEventPublisher()
	t.Cleanup(ep.Close)
	srv.SetEventPublisher(ep)
	ctx := context.Background()

	projID := uuid.NewString()
	require.NoError(t, s.CreateProject(ctx, &store.Project{ID: projID, Name: "SSE Proj", Slug: "sse-proj-" + projID[:8]}))
	member := watchTestUser(t, s, projID, store.ProjectRoleMember)
	outsider := watchTestUser(t, s, "", "")
	conv := watchTestGroupConv(t, s, projID)

	memberTok, _, err := srv.GetUserTokenService().MintAccessToken(UserTokenSubject{
		UserID: member.ID, Email: member.Email, DisplayName: member.DisplayName, Role: member.Role, ClientType: ClientTypeCLI,
	})
	require.NoError(t, err)
	outsiderTok, _, err := srv.GetUserTokenService().MintAccessToken(UserTokenSubject{
		UserID: outsider.ID, Email: outsider.Email, DisplayName: outsider.DisplayName, Role: outsider.Role, ClientType: ClientTypeCLI,
	})
	require.NoError(t, err)

	// 1. With hub.mcp_server OFF (default), Accept: text/event-stream falls back to JSON long-poll.
	reqOff := httptest.NewRequest(http.MethodGet, "/api/v1/conversations/"+conv.ID+"/watch?wait=0", nil)
	reqOff.Header.Set("Authorization", "Bearer "+memberTok)
	reqOff.Header.Set("Accept", "text/event-stream")
	recOff := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recOff, reqOff)
	require.Equal(t, http.StatusOK, recOff.Code, recOff.Body.String())
	assert.Contains(t, recOff.Header().Get("Content-Type"), "application/json")

	// Enable hub.mcp_server via override.
	setExperimentOverrides(t, srv, map[string]bool{experiments.MCPServer: true})

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 2. Authz, invalid cursor (400), and expired cursor (410) still return JSON errors before SSE headers.
	for _, tc := range []struct {
		name   string
		token  string
		query  string
		status int
	}{
		{"forbidden", outsiderTok, "?wait=1s", http.StatusForbidden},
		{"invalid cursor", memberTok, "?cursor=not-a-valid-cursor", http.StatusBadRequest},
		{"expired cursor", memberTok, "?cursor=" + string(eventfeed.EncodeCursor(conv.ID, 9999)), http.StatusGone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/conversations/"+conv.ID+"/watch"+tc.query, nil)
			require.NoError(t, err)
			req.Header.Set("Authorization", "Bearer "+tc.token)
			req.Header.Set("Accept", "text/event-stream")
			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			defer resp.Body.Close()
			assert.Equal(t, tc.status, resp.StatusCode)
			assert.Contains(t, resp.Header.Get("Content-Type"), "application/json")
		})
	}

	// 3. Open SSE stream: expect active, then message within 2s on doorbell, then heartbeat.
	streamCtx, cancelStream := context.WithTimeout(ctx, 10*time.Second)
	defer cancelStream()

	sseReq, err := http.NewRequestWithContext(streamCtx, http.MethodGet, ts.URL+"/api/v1/conversations/"+conv.ID+"/watch?wait=500ms&filter=all", nil)
	require.NoError(t, err)
	sseReq.Header.Set("Authorization", "Bearer "+memberTok)
	sseReq.Header.Set("Accept", "text/event-stream")
	sseResp, err := http.DefaultClient.Do(sseReq)
	require.NoError(t, err)
	defer sseResp.Body.Close()
	require.Equal(t, http.StatusOK, sseResp.StatusCode)
	assert.Contains(t, sseResp.Header.Get("Content-Type"), "text/event-stream")

	type sseFrame struct {
		event string
		id    string
		data  string
	}
	frames := make(chan sseFrame, 16)
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		buf := make([]byte, 4096)
		var pending string
		for {
			n, rErr := sseResp.Body.Read(buf)
			if n > 0 {
				pending += string(buf[:n])
				for {
					idx := -1
					for i := 0; i+1 < len(pending); i++ {
						if pending[i] == '\n' && pending[i+1] == '\n' {
							idx = i
							break
						}
					}
					if idx < 0 {
						break
					}
					raw := pending[:idx]
					pending = pending[idx+2:]
					var f sseFrame
					for _, line := range strings.Split(raw, "\n") {
						switch {
						case strings.HasPrefix(line, "event:"):
							f.event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
						case strings.HasPrefix(line, "id:"):
							f.id = strings.TrimSpace(strings.TrimPrefix(line, "id:"))
						case strings.HasPrefix(line, "data:"):
							f.data = strings.TrimSpace(strings.TrimPrefix(line, "data:"))
						}
					}
					if f.event != "" || f.data != "" {
						frames <- f
					}
				}
			}
			if rErr != nil {
				return
			}
		}
	}()

	// Expect active frame first.
	var activeFrame sseFrame
	select {
	case activeFrame = <-frames:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for SSE active frame")
	}
	assert.Equal(t, "active", activeFrame.event)
	assert.NotEmpty(t, activeFrame.id)

	// Post a message and verify doorbell delivery within 2s.
	msg1 := &store.Message{
		ID:             uuid.NewString(),
		ConversationID: conv.ID,
		ProjectID:      projID,
		Sender:         "agent:bot",
		SenderID:       uuid.NewString(),
		Recipient:      "user:" + member.Email,
		RecipientID:    member.ID,
		Msg:            "hello via sse",
		Type:           messages.TypeReply,
		CreatedAt:      time.Now().UTC(),
	}
	require.NoError(t, s.CreateMessage(ctx, msg1))
	require.NoError(t, (&feedNotifier{events: srv.getEventPublisher}).PublishUserMessage(ctx, msg1))

	var msgFrame sseFrame
	deadline := time.After(2 * time.Second)
	for {
		select {
		case f := <-frames:
			if f.event == "message" {
				msgFrame = f
			}
		case <-deadline:
			t.Fatal("timed out waiting for SSE message frame")
		}
		if msgFrame.event == "message" {
			break
		}
	}
	assert.NotEmpty(t, msgFrame.id)
	assert.Contains(t, msgFrame.data, "hello via sse")

	// Expect heartbeat frame after wait (clamped to 1s floor).
	var hbFrame sseFrame
	hbDeadline := time.After(3 * time.Second)
	for {
		select {
		case f := <-frames:
			if f.event == "heartbeat" {
				hbFrame = f
			}
		case <-hbDeadline:
			t.Fatal("timed out waiting for SSE heartbeat frame")
		}
		if hbFrame.event == "heartbeat" {
			break
		}
	}
	assert.Equal(t, msgFrame.id, hbFrame.id)
	cancelStream()
	<-readDone

	// 4. Last-Event-ID resume delivers only messages after msg1.
	msg2 := &store.Message{
		ID:             uuid.NewString(),
		ConversationID: conv.ID,
		ProjectID:      projID,
		Sender:         "agent:bot",
		SenderID:       uuid.NewString(),
		Recipient:      "user:" + member.Email,
		RecipientID:    member.ID,
		Msg:            "second message after resume",
		Type:           messages.TypeReply,
		CreatedAt:      time.Now().UTC(),
	}
	require.NoError(t, s.CreateMessage(ctx, msg2))

	resumeCtx, cancelResume := context.WithTimeout(ctx, 5*time.Second)
	defer cancelResume()
	resumeReq, err := http.NewRequestWithContext(resumeCtx, http.MethodGet, ts.URL+"/api/v1/conversations/"+conv.ID+"/watch?wait=500ms&filter=all", nil)
	require.NoError(t, err)
	resumeReq.Header.Set("Authorization", "Bearer "+memberTok)
	resumeReq.Header.Set("Accept", "text/event-stream")
	resumeReq.Header.Set("Last-Event-ID", msgFrame.id)
	resumeResp, err := http.DefaultClient.Do(resumeReq)
	require.NoError(t, err)
	defer resumeResp.Body.Close()
	require.Equal(t, http.StatusOK, resumeResp.StatusCode)

	buf := make([]byte, 8192)
	var collected string
	readUntil := time.Now().Add(2 * time.Second)
	for time.Now().Before(readUntil) && !strings.Contains(collected, "second message after resume") {
		n, rErr := resumeResp.Body.Read(buf)
		if n > 0 {
			collected += string(buf[:n])
		}
		if rErr != nil {
			break
		}
	}
	assert.Contains(t, collected, "second message after resume")
	assert.NotContains(t, collected, "hello via sse")
	cancelResume()

	// 4b. Last-Event-ID takes precedence over cursor, after_message, and start query params.
	precCtx, cancelPrec := context.WithTimeout(ctx, 5*time.Second)
	defer cancelPrec()
	precURL := fmt.Sprintf("%s/api/v1/conversations/%s/watch?cursor=%s&after_message=%s&start=head&wait=500ms&filter=all",
		ts.URL, conv.ID, activeFrame.id, msg1.ID)
	precReq, err := http.NewRequestWithContext(precCtx, http.MethodGet, precURL, nil)
	require.NoError(t, err)
	precReq.Header.Set("Authorization", "Bearer "+memberTok)
	precReq.Header.Set("Accept", "text/event-stream")
	precReq.Header.Set("Last-Event-ID", msgFrame.id)
	precResp, err := http.DefaultClient.Do(precReq)
	require.NoError(t, err)
	defer precResp.Body.Close()
	require.Equal(t, http.StatusOK, precResp.StatusCode)

	var precCollected string
	precUntil := time.Now().Add(2 * time.Second)
	for time.Now().Before(precUntil) && !strings.Contains(precCollected, "second message after resume") {
		n, rErr := precResp.Body.Read(buf)
		if n > 0 {
			precCollected += string(buf[:n])
		}
		if rErr != nil {
			break
		}
	}
	assert.Contains(t, precCollected, "second message after resume")
	assert.NotContains(t, precCollected, "hello via sse")
	cancelPrec()

	// 4c. Cursor with embedded newline is canonicalized via EncodeCursor before echoing in SSE id:.
	canonCtx, cancelCanon := context.WithTimeout(ctx, 5*time.Second)
	defer cancelCanon()
	mid := len(msgFrame.id) / 2
	dirtyCursor := msgFrame.id[:mid] + "%0A" + msgFrame.id[mid:]
	canonURL := fmt.Sprintf("%s/api/v1/conversations/%s/watch?cursor=%s&wait=500ms&filter=all", ts.URL, conv.ID, dirtyCursor)
	canonReq, err := http.NewRequestWithContext(canonCtx, http.MethodGet, canonURL, nil)
	require.NoError(t, err)
	canonReq.Header.Set("Authorization", "Bearer "+memberTok)
	canonReq.Header.Set("Accept", "text/event-stream")
	canonResp, err := http.DefaultClient.Do(canonReq)
	require.NoError(t, err)
	defer canonResp.Body.Close()
	require.Equal(t, http.StatusOK, canonResp.StatusCode)

	var canonCollected string
	canonUntil := time.Now().Add(2 * time.Second)
	for time.Now().Before(canonUntil) && !strings.Contains(canonCollected, "second message after resume") {
		n, rErr := canonResp.Body.Read(buf)
		if n > 0 {
			canonCollected += string(buf[:n])
		}
		if rErr != nil {
			break
		}
	}
	assert.Contains(t, canonCollected, "id: "+msgFrame.id+"\nevent: active\n")
	assert.Contains(t, canonCollected, `"cursor":"`+msgFrame.id+`"`)
	cancelCanon()

	// 5. Membership-change event naming the user closes an active 30s SSE stream promptly (<2s).
	memCtx, cancelMem := context.WithTimeout(ctx, 5*time.Second)
	defer cancelMem()
	memReq, err := http.NewRequestWithContext(memCtx, http.MethodGet, ts.URL+"/api/v1/conversations/"+conv.ID+"/watch?wait=30s&filter=all", nil)
	require.NoError(t, err)
	memReq.Header.Set("Authorization", "Bearer "+memberTok)
	memReq.Header.Set("Accept", "text/event-stream")
	memResp, err := http.DefaultClient.Do(memReq)
	require.NoError(t, err)
	defer memResp.Body.Close()
	require.Equal(t, http.StatusOK, memResp.StatusCode)

	// Read active frame so the SSE stream is parked in Watch.
	memBuf := make([]byte, 512)
	_, err = memResp.Body.Read(memBuf)
	require.NoError(t, err)

	srv.getEventPublisher().PublishRaw(membershipChangedSubjectFor(member.ID), membershipChangedEvent{UserID: member.ID})
	memClosed := make(chan struct{})
	go func() {
		defer close(memClosed)
		tmp := make([]byte, 512)
		for {
			if _, rErr := memResp.Body.Read(tmp); rErr != nil {
				return
			}
		}
	}()
	select {
	case <-memClosed:
	case <-time.After(2 * time.Second):
		t.Fatal("SSE stream did not close within 2s after membership.changed event")
	}
	cancelMem()

	// 5b. Disabling hub.mcp_server mid-stream closes an active SSE stream cleanly
	// on the next poll/heartbeat iteration with no error frame (P3 audit L3).
	expCtx, cancelExp := context.WithTimeout(ctx, 5*time.Second)
	defer cancelExp()
	expReq, err := http.NewRequestWithContext(expCtx, http.MethodGet, ts.URL+"/api/v1/conversations/"+conv.ID+"/watch?wait=1s&filter=all", nil)
	require.NoError(t, err)
	expReq.Header.Set("Authorization", "Bearer "+memberTok)
	expReq.Header.Set("Accept", "text/event-stream")
	expResp, err := http.DefaultClient.Do(expReq)
	require.NoError(t, err)
	defer expResp.Body.Close()
	require.Equal(t, http.StatusOK, expResp.StatusCode)

	expBuf := make([]byte, 512)
	_, err = expResp.Body.Read(expBuf)
	require.NoError(t, err)

	setExperimentOverrides(t, srv, map[string]bool{experiments.MCPServer: false})
	var expTail strings.Builder
	expClosed := make(chan struct{})
	go func() {
		defer close(expClosed)
		tmp := make([]byte, 512)
		for {
			n, rErr := expResp.Body.Read(tmp)
			if n > 0 {
				expTail.Write(tmp[:n])
			}
			if rErr != nil {
				return
			}
		}
	}()
	select {
	case <-expClosed:
	case <-time.After(3 * time.Second):
		t.Fatal("SSE stream did not close within 3s after hub.mcp_server was disabled")
	}
	assert.NotContains(t, expTail.String(), "event: error")
	cancelExp()
	setExperimentOverrides(t, srv, map[string]bool{experiments.MCPServer: true})

	// 6. BeginShutdown closes an active SSE stream cleanly.
	shutCtx, cancelShut := context.WithTimeout(ctx, 5*time.Second)
	defer cancelShut()
	shutReq, err := http.NewRequestWithContext(shutCtx, http.MethodGet, ts.URL+"/api/v1/conversations/"+conv.ID+"/watch?wait=30s&filter=all", nil)
	require.NoError(t, err)
	shutReq.Header.Set("Authorization", "Bearer "+memberTok)
	shutReq.Header.Set("Accept", "text/event-stream")
	shutResp, err := http.DefaultClient.Do(shutReq)
	require.NoError(t, err)
	defer shutResp.Body.Close()
	require.Equal(t, http.StatusOK, shutResp.StatusCode)

	// Wait for active frame so the stream is blocked in Watch.
	oneBuf := make([]byte, 512)
	_, err = shutResp.Body.Read(oneBuf)
	require.NoError(t, err)

	srv.BeginShutdown()
	drainDone := make(chan struct{})
	go func() {
		defer close(drainDone)
		tmp := make([]byte, 512)
		for {
			_, rErr := shutResp.Body.Read(tmp)
			if rErr != nil {
				return
			}
		}
	}()
	select {
	case <-drainDone:
	case <-time.After(3 * time.Second):
		t.Fatal("SSE stream did not close promptly on BeginShutdown")
	}
}

// countingFeedStore wraps an eventfeed.Store to count Poll invocations
// (ConversationHeadSeq is called once per eventfeed.Feed.Poll).
type countingFeedStore struct {
	inner     eventfeed.Store
	headCalls atomic.Int64
}

func (c *countingFeedStore) ConversationHeadSeq(ctx context.Context, conversationID string) (int64, error) {
	c.headCalls.Add(1)
	return c.inner.ConversationHeadSeq(ctx, conversationID)
}

func (c *countingFeedStore) MessageConversationSeq(ctx context.Context, conversationID, messageID string) (int64, error) {
	return c.inner.MessageConversationSeq(ctx, conversationID, messageID)
}

func (c *countingFeedStore) ListConversationFeed(ctx context.Context, q store.ConversationFeedQuery) (store.ConversationFeedPage, error) {
	return c.inner.ListConversationFeed(ctx, q)
}

func TestConversationWatch_SSEWaitFloor(t *testing.T) {
	t.Run("clampSSEWatchWait unit cases", func(t *testing.T) {
		cases := []struct {
			name string
			in   time.Duration
			want time.Duration
		}{
			{"zero defaults to 30s", 0, defaultConversationWatchWait},
			{"negative defaults to 30s", -5 * time.Second, defaultConversationWatchWait},
			{"1ms clamped to 1s floor", time.Millisecond, minConversationWatchSSEWait},
			{"500ms clamped to 1s floor", 500 * time.Millisecond, minConversationWatchSSEWait},
			{"999ms clamped to 1s floor", 999 * time.Millisecond, minConversationWatchSSEWait},
			{"1s preserved", time.Second, time.Second},
			{"2s preserved", 2 * time.Second, 2 * time.Second},
			{"30s preserved", 30 * time.Second, 30 * time.Second},
			{"55s preserved", 55 * time.Second, 55 * time.Second},
			{"120s clamped to 55s ceiling", 120 * time.Second, eventfeed.DefaultMaxWait},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				assert.Equal(t, tc.want, clampSSEWatchWait(tc.in))
			})
		}
	})

	srv, s := testServer(t)
	ep := NewChannelEventPublisher()
	t.Cleanup(ep.Close)
	srv.SetEventPublisher(ep)
	ctx := context.Background()

	countingStore := &countingFeedStore{inner: s}
	srv.conversationFeed = eventfeed.NewFeed(countingStore, &feedWaker{events: srv.getEventPublisher})

	projID := uuid.NewString()
	require.NoError(t, s.CreateProject(ctx, &store.Project{ID: projID, Name: "SSE Floor Proj", Slug: "sse-floor-" + projID[:8]}))
	member := watchTestUser(t, s, projID, store.ProjectRoleMember)
	conv := watchTestGroupConv(t, s, projID)
	memberTok, _, err := srv.GetUserTokenService().MintAccessToken(UserTokenSubject{
		UserID: member.ID, Email: member.Email, DisplayName: member.DisplayName, Role: member.Role, ClientType: ClientTypeCLI,
	})
	require.NoError(t, err)

	setExperimentOverrides(t, srv, map[string]bool{experiments.MCPServer: true})

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	runSSEWindow := func(t *testing.T, query string, window time.Duration) (polls int64, heartbeats int) {
		t.Helper()
		countingStore.headCalls.Store(0)

		streamCtx, cancel := context.WithTimeout(ctx, window)
		defer cancel()

		req, reqErr := http.NewRequestWithContext(streamCtx, http.MethodGet, ts.URL+"/api/v1/conversations/"+conv.ID+"/watch"+query, nil)
		require.NoError(t, reqErr)
		req.Header.Set("Authorization", "Bearer "+memberTok)
		req.Header.Set("Accept", "text/event-stream")

		resp, doErr := http.DefaultClient.Do(req)
		require.NoError(t, doErr)
		defer resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Contains(t, resp.Header.Get("Content-Type"), "text/event-stream")

		buf := make([]byte, 4096)
		var body strings.Builder
		for {
			n, rErr := resp.Body.Read(buf)
			if n > 0 {
				body.Write(buf[:n])
			}
			if rErr != nil {
				break
			}
		}
		raw := body.String()
		assert.Contains(t, raw, "event: active\n")
		return countingStore.headCalls.Load(), strings.Count(raw, "event: heartbeat\n")
	}

	t.Run("wait=1ms is clamped to 1s floor", func(t *testing.T) {
		polls, heartbeats := runSSEWindow(t, "?wait=1ms&filter=all", 2500*time.Millisecond)
		// 1 initial immediate poll + at most 3 Watch iterations in 2.5s (not hundreds).
		assert.GreaterOrEqual(t, polls, int64(2), "expected initial poll plus at least one Watch poll")
		assert.LessOrEqual(t, polls, int64(5), "SSE /watch?wait=1ms polled too frequently: %d polls in 2.5s", polls)
		assert.GreaterOrEqual(t, heartbeats, 1, "expected at least one heartbeat over 2.5s at 1s floor")
		assert.LessOrEqual(t, heartbeats, 3, "SSE /watch?wait=1ms emitted too many heartbeats: %d in 2.5s", heartbeats)
	})

	t.Run("wait=0 uses 30s default rather than busy-looping", func(t *testing.T) {
		polls, heartbeats := runSSEWindow(t, "?wait=0&filter=all", 1500*time.Millisecond)
		// 1 initial immediate poll + 1 Watch iteration parked on 30s wait.
		assert.LessOrEqual(t, polls, int64(2), "SSE /watch?wait=0 polled too frequently: %d polls in 1.5s", polls)
		assert.Equal(t, 0, heartbeats, "SSE /watch?wait=0 should use 30s default and not heartbeat within 1.5s")
	})

	t.Run("normal wait=3s is unaffected", func(t *testing.T) {
		// Over 1.5s (1.5s below 3s, 0.5s above the 1s floor), wait=3s should not have heartbeated yet.
		pollsShort, hbShort := runSSEWindow(t, "?wait=3s&filter=all", 1500*time.Millisecond)
		assert.LessOrEqual(t, pollsShort, int64(2))
		assert.Equal(t, 0, hbShort, "wait=3s should not heartbeat within 1.5s")

		// Over 4.5s (1.5s margin above 3s and 1.5s below 6s), wait=3s should emit exactly 1 heartbeat.
		pollsLong, hbLong := runSSEWindow(t, "?wait=3s&filter=all", 4500*time.Millisecond)
		assert.LessOrEqual(t, pollsLong, int64(3))
		assert.Equal(t, 1, hbLong, "wait=3s should emit 1 heartbeat within 4.5s")
	})
}

// TestConversationWatch_ExcludesFanoutCopies_RealProducers verifies through the
// real message producers that GET /api/v1/conversations/{id}/watch hides only
// fanout_copy=true duplicate rows (group @mention fan-out and default-agent
// wake copies) while keeping sole-copy TypeMention rows (shell-primary promoted
// posts, separate-DM fallback mentions, and unpersisted-primary fail-open
// mentions) visible — matching GET /api/v1/conversations/{id}/messages
// (ptone/scion#10839).
func TestConversationWatch_ExcludesFanoutCopies_RealProducers(t *testing.T) {
	watchConv := func(t *testing.T, srv *Server, reqCtx context.Context, convID, query string) conversationWatchResponse {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/conversations/"+convID+"/watch"+query, nil).WithContext(reqCtx)
		rr := httptest.NewRecorder()
		srv.handleConvWatch(rr, req, convID)
		require.Equal(t, http.StatusOK, rr.Code, "watch body: %s", rr.Body.String())
		var res conversationWatchResponse
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &res))
		return res
	}

	setupWebChat := func(t *testing.T) (*Server, store.Store, *store.Project, *store.Agent, *store.Agent, *store.Agent, UserIdentity) {
		t.Helper()
		srv, s := testServer(t)
		ctx := context.Background()
		seedRoleDefinitions(ctx, s)
		srv.SetDispatcher(&recordingDispatcher{})

		project := &store.Project{
			ID:      api.NewUUID(),
			Slug:    "watch-fanout-" + api.NewUUID()[:8],
			Name:    "watch-fanout",
			Created: time.Now(),
			Updated: time.Now(),
		}
		require.NoError(t, s.CreateProject(ctx, project))

		shell := &store.Agent{
			ID:            api.NewUUID(),
			Slug:          "watch-shell",
			Name:          "watch-shell",
			ProjectID:     project.ID,
			Phase:         string(state.PhaseRunning),
			HarnessConfig: config.ShellHarnessConfigName,
		}
		agentA := &store.Agent{
			ID:        api.NewUUID(),
			Slug:      "watch-agent-a",
			Name:      "watch-agent-a",
			ProjectID: project.ID,
			Phase:     string(state.PhaseRunning),
		}
		agentB := &store.Agent{
			ID:        api.NewUUID(),
			Slug:      "watch-agent-b",
			Name:      "watch-agent-b",
			ProjectID: project.ID,
			Phase:     string(state.PhaseRunning),
		}
		for _, a := range []*store.Agent{shell, agentA, agentB} {
			require.NoError(t, s.CreateAgent(ctx, a))
		}

		userID := api.NewUUID()
		owner := NewAuthenticatedUser(userID, "watch-owner@test.com", "Owner", "member", "web")
		require.NoError(t, s.CreateUser(ctx, &store.User{ID: userID, Email: "watch-owner@test.com", DisplayName: "Owner"}))
		ensureHubMembership(ctx, s, userID)
		srv.seedProjectCreatorMembership(ctx, project)
		require.NoError(t, srv.createProjectOwnerRoleBinding(ctx, project.ID, userID))
		return srv, s, project, shell, agentA, agentB, owner
	}

	t.Run("group_mention_and_default_wake_hidden_in_watch", func(t *testing.T) {
		srv, s, project, sender, _, bystander, _, dispatcher := mentionFanoutSetup(t)
		ctx := context.Background()
		wireWebBrokerForMentionTests(t, srv, s, project.ID, dispatcher)

		groupConv := &store.Conversation{
			ID:             api.NewUUID(),
			Surface:        "native",
			Kind:           "group",
			ExternalRef:    "",
			ProjectID:      &project.ID,
			DefaultAgentID: &bystander.ID,
		}
		require.NoError(t, s.CreateConversation(ctx, groupConv))
		addConvParticipant(t, s, groupConv.ID, "agent", sender.ID)
		addConvParticipant(t, s, groupConv.ID, "agent", bystander.ID)

		postOutbound := func(bodyText string) {
			t.Helper()
			payload, err := json.Marshal(OutboundMessageRequest{
				ConversationRef: "conv:" + groupConv.ID,
				Msg:             bodyText,
				Type:            messages.TypeInstruction,
			})
			require.NoError(t, err)
			req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+sender.ID+"/outbound-message", bytes.NewReader(payload))
			req.Header.Set("Content-Type", "application/json")
			req = req.WithContext(agentCtx(ctx, sender))
			rr := httptest.NewRecorder()
			srv.handleAgentOutboundMessage(rr, req, sender.ID)
			require.Equal(t, http.StatusOK, rr.Code, "outbound failed: %s", rr.Body.String())
		}

		// Post 1: explicit @mention fan-out copy in same group conversation.
		postOutbound("hello group @" + bystander.Slug)
		// Post 2: no @mention, triggers default-agent wake copy in same group conversation.
		postOutbound("group status update for default agent")

		// Raw store has 4 rows: 2 primaries + 1 mention copy + 1 default-agent wake copy.
		raw, err := s.ListMessages(ctx, store.MessageFilter{ConversationID: groupConv.ID}, store.ListOptions{Limit: 10})
		require.NoError(t, err)
		require.Equal(t, 4, raw.TotalCount)

		grantAgentProjectAccess(t, s, bystander.ID, project.ID)
		bctx := agentContextWithScopes(bystander.ID, project.ID, []AgentTokenScope{ScopeProjectRead})

		// Watch with filter=all returns only the 2 primaries (no fan-out duplicates).
		allRes := watchConv(t, srv, bctx, groupConv.ID, "?start=beginning&filter=all&wait=0")
		require.Len(t, allRes.Events, 2)
		assert.False(t, allRes.Truncated)
		assert.Equal(t, "hello group @"+bystander.Slug, allRes.Events[0].Data.Msg)
		assert.Equal(t, "group status update for default agent", allRes.Events[1].Data.Msg)
		for _, ev := range allRes.Events {
			assert.NotEqual(t, messages.TypeMention, ev.Data.Type)
		}

		// Watch with filter=others returns the same 2 primaries for bystander.
		othersRes := watchConv(t, srv, bctx, groupConv.ID, "?start=beginning&filter=others&wait=0")
		require.Len(t, othersRes.Events, 2)
		assert.Equal(t, allRes.Events[0].EventID, othersRes.Events[0].EventID)
		assert.Equal(t, allRes.Events[1].EventID, othersRes.Events[1].EventID)

		// Watch with filter=addressed returns both fan-out copies addressed to
		// bystander (the @mention copy and the default-agent wake copy), because
		// the group primaries are addressed to the conversation, not to bystander.
		addrRes := watchConv(t, srv, bctx, groupConv.ID, "?start=beginning&filter=addressed&wait=0")
		require.Len(t, addrRes.Events, 2)
		assert.False(t, addrRes.Truncated)
		assert.False(t, addrRes.HasMore)
		assert.Equal(t, "hello group @"+bystander.Slug, addrRes.Events[0].Data.Msg)
		assert.Equal(t, "group status update for default agent", addrRes.Events[1].Data.Msg)
		for i, ev := range addrRes.Events {
			assert.Equal(t, messages.TypeMention, ev.Data.Type)
			assert.Equal(t, "agent:"+bystander.Slug, ev.Data.Recipient)
			assert.NotEqual(t, allRes.Events[i].Data.ID, ev.Data.ID)
		}

		// Parity check: /messages returns the exact same 2 message IDs (in DESC order).
		msgReq := httptest.NewRequest(http.MethodGet, "/api/v1/conversations/"+groupConv.ID+"/messages", nil).WithContext(bctx)
		msgRR := httptest.NewRecorder()
		srv.handleConvListMessages(msgRR, msgReq, groupConv.ID)
		require.Equal(t, http.StatusOK, msgRR.Code, msgRR.Body.String())
		var msgList struct {
			Items []store.Message `json:"items"`
		}
		require.NoError(t, json.Unmarshal(msgRR.Body.Bytes(), &msgList))
		require.Len(t, msgList.Items, 2)
		assert.Equal(t, []string{allRes.Events[1].Data.ID, allRes.Events[0].Data.ID},
			[]string{msgList.Items[0].ID, msgList.Items[1].ID})
	})

	t.Run("shell_primary_group_post_visible_once_in_watch", func(t *testing.T) {
		srv, s, project, shell, agentA, agentB, owner := setupWebChat(t)
		ctx := context.Background()
		octx := contextWithIdentity(ctx, owner)
		base := time.Date(2026, 6, 15, 13, 0, 0, 0, time.UTC)

		// Single non-shell agent after shell primary: [shell, agentA] -> sole promoted TypeMention.
		rr1 := httptest.NewRecorder()
		msgID1 := writeChatSendOutcome(rr1)(srv.sendAgentRouted(octx, "topic:"+project.ID, project.ID, owner,
			"hello @watch-shell @watch-agent-a", "watch-owner@test.com", []*store.Agent{shell, agentA}, nil, nil, nil, base, "", nil, chatSendOptions{}))
		require.NotEmpty(t, msgID1, "send1 failed: %d %s", rr1.Code, rr1.Body.String())

		// Multiple non-shell agents after shell primary: [shell, agentA, agentB] -> promoted primary + fanout copy for agentB.
		rr2 := httptest.NewRecorder()
		msgID2 := writeChatSendOutcome(rr2)(srv.sendAgentRouted(octx, "topic:"+project.ID, project.ID, owner,
			"hello @watch-shell @watch-agent-a @watch-agent-b", "watch-owner@test.com", []*store.Agent{shell, agentA, agentB}, nil, nil, nil, base.Add(time.Second), "", nil, chatSendOptions{}))
		require.NotEmpty(t, msgID2, "send2 failed: %d %s", rr2.Code, rr2.Body.String())

		row1, err := s.GetMessage(ctx, msgID1)
		require.NoError(t, err)
		require.Equal(t, messages.TypeMention, row1.Type)
		require.False(t, row1.FanoutCopy)

		// Raw store has 3 non-system rows: promoted primary1 + promoted primary2 + fan-out copy for agentB
		// (plus participant-added system entries for agentA and agentB).
		raw, err := s.ListMessages(ctx, store.MessageFilter{ConversationID: row1.ConversationID}, store.ListOptions{Limit: 10})
		require.NoError(t, err)
		var nonSystemRaw int
		for _, m := range raw.Items {
			if m.Type != messages.TypeSystem {
				nonSystemRaw++
			}
		}
		require.Equal(t, 3, nonSystemRaw)

		// Watch shows both promoted TypeMention primaries once each (2 non-system events, not 0 and not 3).
		res := watchConv(t, srv, octx, row1.ConversationID, "?start=beginning&filter=all&wait=0")
		var watchNonSystemIDs []string
		for _, ev := range res.Events {
			if ev.Data.Type != messages.TypeSystem {
				watchNonSystemIDs = append(watchNonSystemIDs, ev.Data.ID)
			}
		}
		require.Len(t, watchNonSystemIDs, 2)
		assert.Equal(t, []string{msgID1, msgID2}, watchNonSystemIDs)
	})

	t.Run("dm_fallback_sole_copy_visible_in_watch", func(t *testing.T) {
		srv, s, project, _, agentA, agentB, owner := setupWebChat(t)
		ctx := context.Background()
		octx := contextWithIdentity(ctx, owner)

		// Empty key routes primary (agentA) and mention (agentB) into separate DM conversations;
		// agentB's mention is the sole row in its DM conversation (FanoutCopy=false) and must stay visible.
		rr := httptest.NewRecorder()
		msgID := writeChatSendOutcome(rr)(srv.sendAgentRouted(octx, "", project.ID, owner,
			"direct ping @watch-agent-a and @watch-agent-b", "watch-owner@test.com", []*store.Agent{agentA, agentB}, nil, nil, nil, time.Now(), "", nil, chatSendOptions{}))
		require.NotEmpty(t, msgID, "send failed: %d %s", rr.Code, rr.Body.String())

		primary, err := s.GetMessage(ctx, msgID)
		require.NoError(t, err)
		dmB, err := messaging.ResolveOrCreateDMConversation(ctx, s, s, srv.messageLog, "user", owner.ID(), "agent", agentB.ID)
		require.NoError(t, err)
		require.NotEqual(t, primary.ConversationID, dmB.ConversationID)

		grantAgentProjectAccess(t, s, agentB.ID, project.ID)
		bctx := agentContextWithScopes(agentB.ID, project.ID, []AgentTokenScope{ScopeProjectRead})

		res := watchConv(t, srv, bctx, dmB.ConversationID, "?start=beginning&filter=all&wait=0")
		require.Len(t, res.Events, 1)
		assert.Equal(t, messages.TypeMention, res.Events[0].Data.Type)
		assert.Contains(t, res.Events[0].Data.Msg, "direct ping")
	})

	t.Run("unpersisted_primary_mention_fails_open_in_watch", func(t *testing.T) {
		srv, s, project, sender, _, bystander, _, _ := mentionFanoutSetup(t)
		ctx := context.Background()

		groupConv := &store.Conversation{
			ID:          api.NewUUID(),
			Surface:     "native",
			Kind:        "group",
			ExternalRef: "native:topic:watch-unpersisted-" + project.ID,
			ProjectID:   &project.ID,
		}
		require.NoError(t, s.CreateConversation(ctx, groupConv))
		addConvParticipant(t, s, groupConv.ID, "agent", sender.ID)
		addConvParticipant(t, s, groupConv.ID, "agent", bystander.ID)

		parentConvRes := &messaging.ConversationResult{
			ConversationID: groupConv.ID,
			Surface:        groupConv.Surface,
			Kind:           groupConv.Kind,
			ExternalRef:    groupConv.ExternalRef,
		}

		outcomes := srv.fanOutAgentMentions(ctx, agentMentionFanoutInput{
			Sender:             sender,
			SenderIdent:        GetAgentIdentityFromContext(agentCtx(ctx, sender)),
			Msg:                "unpersisted primary @" + bystander.Slug,
			Type:               messages.TypeInstruction,
			ParentMessageID:    api.NewUUID(),
			PrimaryPersisted:   false,
			ParentConv:         parentConvRes,
			ParentConvVerified: true,
		})
		require.Len(t, outcomes, 1)
		require.Equal(t, "delivered", outcomes[0].Status)

		grantAgentProjectAccess(t, s, bystander.ID, project.ID)
		bctx := agentContextWithScopes(bystander.ID, project.ID, []AgentTokenScope{ScopeProjectRead})

		res := watchConv(t, srv, bctx, groupConv.ID, "?start=beginning&filter=all&wait=0")
		require.Len(t, res.Events, 1)
		assert.Equal(t, messages.TypeMention, res.Events[0].Data.Type)
		assert.Equal(t, "unpersisted primary @"+bystander.Slug, res.Events[0].Data.Msg)
	})
}
