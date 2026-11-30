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
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/eventfeed"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const userMeMessagesStreamPath = "/api/v1/users/me/messages/stream"

type userStreamSSEFrame struct {
	Event string
	Data  string
}

func startUserMessagesSSE(t *testing.T, srv *Server, ctx context.Context, bearer string, user *store.User) (*http.Response, <-chan userStreamSSEFrame, func()) {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if bearer == "" && user != nil {
			ident := NewAuthenticatedUser(user.ID, user.Email, user.DisplayName, user.Role, string(ClientTypeWeb))
			r = r.WithContext(contextWithIdentity(r.Context(), ident))
			srv.mux.ServeHTTP(w, r)
			return
		}
		srv.Handler().ServeHTTP(w, r)
	}))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+userMeMessagesStreamPath, nil)
	require.NoError(t, err)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	if resp.StatusCode != http.StatusOK {
		return resp, nil, func() {
			_ = resp.Body.Close()
			ts.Close()
		}
	}

	frames := make(chan userStreamSSEFrame, 32)
	go func() {
		defer close(frames)
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		var eventType string
		var dataLines []string
		for sc.Scan() {
			line := sc.Text()
			if line == "" {
				if eventType != "" || len(dataLines) > 0 {
					frames <- userStreamSSEFrame{
						Event: eventType,
						Data:  strings.Join(dataLines, "\n"),
					}
					eventType = ""
					dataLines = nil
				}
				continue
			}
			if strings.HasPrefix(line, ":") {
				continue
			}
			field, val, _ := strings.Cut(line, ":")
			val = strings.TrimPrefix(val, " ")
			switch field {
			case "event":
				eventType = val
			case "data":
				dataLines = append(dataLines, val)
			}
		}
		if eventType != "" || len(dataLines) > 0 {
			frames <- userStreamSSEFrame{
				Event: eventType,
				Data:  strings.Join(dataLines, "\n"),
			}
		}
	}()
	return resp, frames, func() {
		_ = resp.Body.Close()
		ts.Close()
	}
}

func waitUserSSEFrame(t *testing.T, ch <-chan userStreamSSEFrame, timeout time.Duration) (userStreamSSEFrame, bool) {
	t.Helper()
	select {
	case f, ok := <-ch:
		return f, ok
	case <-time.After(timeout):
		t.Fatalf("timed out after %v waiting for SSE frame", timeout)
		return userStreamSSEFrame{}, false
	}
}

func waitUserSSEClosed(t *testing.T, ch <-chan userStreamSSEFrame, timeout time.Duration) []userStreamSSEFrame {
	t.Helper()
	deadline := time.After(timeout)
	var seen []userStreamSSEFrame
	for {
		select {
		case f, ok := <-ch:
			if !ok {
				return seen
			}
			seen = append(seen, f)
		case <-deadline:
			t.Fatalf("timed out after %v waiting for SSE stream to close (saw %v)", timeout, seen)
			return seen
		}
	}
}

// TestUserMeMessagesStream_AuthAndExperiment pins inbox.messages.stream across
// experiment off/on, method checks, no-op publisher, unauthenticated callers,
// agents, visitors, UATs with/without inbox:read, and session callers.
func TestUserMeMessagesStream_AuthAndExperiment(t *testing.T) {
	f := newChatFixture(t)
	ctx := context.Background()

	memberUser, err := f.s.GetUser(ctx, f.member)
	require.NoError(t, err)

	// 1. Experiment off: GET -> 404, non-GET -> 405 before experiment gate.
	assert.Equal(t, http.StatusNotFound, doRequestAsUser(t, f.srv, memberUser, http.MethodGet, userMeMessagesStreamPath, nil).Code)
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch} {
		rec := doRequestAsUser(t, f.srv, memberUser, method, userMeMessagesStreamPath, nil)
		assert.Equal(t, http.StatusMethodNotAllowed, rec.Code, "method %s with flag off", method)
	}

	// Enable hub.mcp_server.
	setExperimentOverrides(t, f.srv, map[string]bool{experiments.MCPServer: true})

	// 2. No-op publisher -> 501.
	f.srv.events = noopEventPublisher{}
	assert.Equal(t, http.StatusNotImplemented, doRequestAsUser(t, f.srv, memberUser, http.MethodGet, userMeMessagesStreamPath, nil).Code)

	// Install real ChannelEventPublisher for streaming checks.
	ep := NewChannelEventPublisher()
	t.Cleanup(ep.Close)
	f.srv.SetEventPublisher(ep)

	// 3. Unauthenticated -> 401.
	unauthRec := httptest.NewRecorder()
	f.srv.Handler().ServeHTTP(unauthRec, httptest.NewRequest(http.MethodGet, userMeMessagesStreamPath, nil))
	assert.Equal(t, http.StatusUnauthorized, unauthRec.Code)

	// 4. Agent caller -> 403.
	agentReq := httptest.NewRequest(http.MethodGet, userMeMessagesStreamPath, nil)
	agentReq = agentReq.WithContext(agentCtx(agentReq.Context(), f.agentA))
	agentRec := httptest.NewRecorder()
	f.srv.mux.ServeHTTP(agentRec, agentReq)
	assert.Equal(t, http.StatusForbidden, agentRec.Code)

	// 5. Visitor caller -> 403.
	visitor := NewVisitorIdentity(tid("stream-visitor"), "https://issuer.test", "sub-v", "v@test.com", "Visitor")
	assert.Equal(t, http.StatusForbidden, requestAsIdentity(t, f.srv, visitor, http.MethodGet, userMeMessagesStreamPath, nil).Code)

	// 6. Federated user -> 403.
	fed := NewFederatedUserIdentity("https://issuer.test", "sub-fed", memberUser.Email, "Fed Member", "member", nil)
	assert.Equal(t, http.StatusForbidden, requestAsIdentity(t, f.srv, fed, http.MethodGet, userMeMessagesStreamPath, nil).Code)

	// 7. UAT without inbox:read -> 403.
	tokNoInbox := f.mint(t, f.member, projectBoundary(f.projA), "project:read", "agent:read")
	noInboxRec := f.call(t, tokNoInbox, http.MethodGet, userMeMessagesStreamPath, nil)
	assert.Equal(t, http.StatusForbidden, noInboxRec.Code)

	// 8. Project-boundary UAT with inbox:read -> 200 text/event-stream.
	tokProjA := f.mint(t, f.member, projectBoundary(f.projA), "inbox:read")
	sCtx, sCancel := context.WithCancel(ctx)
	resp, _, cleanup := startUserMessagesSSE(t, f.srv, sCtx, tokProjA, nil)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.True(t, strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream"))
	sCancel()
	cleanup()

	// 9. Hub-boundary UAT with inbox:read -> 200 text/event-stream.
	tokHub := f.mint(t, f.member, hubBoundary(), "inbox:read")
	hCtx, hCancel := context.WithCancel(ctx)
	hResp, _, hCleanup := startUserMessagesSSE(t, f.srv, hCtx, tokHub, nil)
	assert.Equal(t, http.StatusOK, hResp.StatusCode)
	hCancel()
	hCleanup()
}

func TestUserMeMessagesStream_DeliveryDedupAndBoundary(t *testing.T) {
	f := newChatFixture(t)
	ctx := context.Background()
	setExperimentOverrides(t, f.srv, map[string]bool{experiments.MCPServer: true})

	ep := NewChannelEventPublisher()
	t.Cleanup(ep.Close)
	f.srv.SetEventPublisher(ep)

	memberUser, err := f.s.GetUser(ctx, f.member)
	require.NoError(t, err)
	// Grant f.member access to projB too, so we can verify project-boundary UAT
	// filtering vs hub-wide delivery.
	createTestUserWithProjectRole(t, f.s, f.member, memberUser.Email, f.projB, store.ProjectRoleMember)

	tokProjA := f.mint(t, f.member, projectBoundary(f.projA), "inbox:read")

	sCtx, sCancel := context.WithCancel(ctx)
	defer sCancel()
	resp, frames, cleanup := startUserMessagesSSE(t, f.srv, sCtx, tokProjA, nil)
	defer cleanup()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	now := time.Now().UTC()

	// 1. Self-sent message should be skipped.
	ep.PublishChatMemberMessage(ctx, &store.Message{
		ID:              "msg-self",
		ProjectID:       f.projA,
		Sender:          "user:" + f.member,
		SenderID:        f.member,
		Recipient:       "thread:t1",
		Msg:             "my own message",
		Type:            "instruction",
		ConversationID:  "conv-1",
		ConversationSeq: 1,
		CreatedAt:       now,
	}, nil, nil, []string{f.member})

	// 2. Message in projB should be filtered out by the projA boundary UAT.
	ep.PublishChatMemberMessage(ctx, &store.Message{
		ID:              "msg-other-proj",
		ProjectID:       f.projB,
		Sender:          "agent:other",
		SenderID:        f.agentB.ID,
		Recipient:       "user:" + f.member,
		RecipientID:     f.member,
		Msg:             "other project msg",
		Type:            "instruction",
		ConversationID:  "conv-b",
		ConversationSeq: 1,
		CreatedAt:       now,
	}, nil, nil, []string{f.member})

	// 3. Group/topic message in projA with artifact refs (should strip Metadata for UAT)
	// and carry the per-conversation eventfeed cursor.
	ep.PublishChatMemberMessage(ctx, &store.Message{
		ID:              "msg-group-1",
		ProjectID:       f.projA,
		Sender:          "agent:" + f.agentA.Slug,
		SenderID:        f.agentA.ID,
		Recipient:       "thread:t1",
		Msg:             "hello group",
		Type:            "instruction",
		Channel:         "web",
		ConversationID:  "conv-group-1",
		ConversationSeq: 7,
		CreatedAt:       now,
	}, nil, []artifacts.MessageRef{{ArtifactID: "art-1", Seq: 1}}, []string{f.member})

	// 4. Web-channel DM message to the user (PublishUserMessage fires on BOTH
	// user.<id>.message and user.<id>.chat.dm) -> must be emitted ONCE.
	ep.PublishUserMessage(ctx, &store.Message{
		ID:              "msg-dm-1",
		ProjectID:       f.projA,
		Sender:          "agent:" + f.agentA.Slug,
		SenderID:        f.agentA.ID,
		Recipient:       "user:" + f.member,
		RecipientID:     f.member,
		AgentID:         f.agentA.ID,
		Msg:             "hello dm",
		Type:            "instruction",
		Channel:         "web",
		ThreadID:        "dm:agent:" + f.agentA.ID + ":user:" + f.member,
		ConversationID:  "conv-dm-1",
		ConversationSeq: 3,
		CreatedAt:       now,
	}, nil, nil)

	// 5. Follow-up message to prove msg-dm-1 was not duplicated.
	ep.PublishUserMessage(ctx, &store.Message{
		ID:              "msg-dm-2",
		ProjectID:       f.projA,
		Sender:          "agent:" + f.agentA.Slug,
		SenderID:        f.agentA.ID,
		Recipient:       "user:" + f.member,
		RecipientID:     f.member,
		AgentID:         f.agentA.ID,
		Msg:             "hello dm 2",
		Type:            "instruction",
		ConversationID:  "conv-dm-1",
		ConversationSeq: 4,
		CreatedAt:       now,
	}, nil, nil)

	f1, ok := waitUserSSEFrame(t, frames, 5*time.Second)
	require.True(t, ok)
	assert.Equal(t, "message", f1.Event)
	var ev1 UserMessageEvent
	require.NoError(t, json.Unmarshal([]byte(f1.Data), &ev1))
	assert.Equal(t, "msg-group-1", ev1.ID)
	assert.Equal(t, "conv-group-1", ev1.ConversationID)
	assert.Equal(t, string(eventfeed.EncodeCursor("conv-group-1", 7)), ev1.Cursor)
	assert.Nil(t, ev1.Metadata, "UAT stream must strip session-only artifact metadata")

	f2, ok := waitUserSSEFrame(t, frames, 5*time.Second)
	require.True(t, ok)
	assert.Equal(t, "message", f2.Event)
	var ev2 UserMessageEvent
	require.NoError(t, json.Unmarshal([]byte(f2.Data), &ev2))
	assert.Equal(t, "msg-dm-1", ev2.ID)
	assert.Equal(t, "conv-dm-1", ev2.ConversationID)
	assert.Equal(t, string(eventfeed.EncodeCursor("conv-dm-1", 3)), ev2.Cursor)

	f3, ok := waitUserSSEFrame(t, frames, 5*time.Second)
	require.True(t, ok)
	assert.Equal(t, "message", f3.Event)
	var ev3 UserMessageEvent
	require.NoError(t, json.Unmarshal([]byte(f3.Data), &ev3))
	assert.Equal(t, "msg-dm-2", ev3.ID)
	assert.Equal(t, string(eventfeed.EncodeCursor("conv-dm-1", 4)), ev3.Cursor)
}

func TestUserMeMessagesStream_RevocationMembershipExperimentAndLifecycle(t *testing.T) {
	origHB := userMessagesStreamHeartbeat
	origExp := userMessagesStreamExpRecheck
	origRecheck := streamCredentialRecheckInterval
	origMaxAge := userMessagesStreamMaxAge
	t.Cleanup(func() {
		userMessagesStreamHeartbeat = origHB
		userMessagesStreamExpRecheck = origExp
		streamCredentialRecheckInterval = origRecheck
		userMessagesStreamMaxAge = origMaxAge
	})

	t.Run("uat_revocation_ends_stream", func(t *testing.T) {
		userMessagesStreamHeartbeat = 30 * time.Second
		userMessagesStreamExpRecheck = 30 * time.Second
		streamCredentialRecheckInterval = 25 * time.Millisecond
		userMessagesStreamMaxAge = 10 * time.Minute

		f := newChatFixture(t)
		ctx := context.Background()
		setExperimentOverrides(t, f.srv, map[string]bool{experiments.MCPServer: true})
		ep := NewChannelEventPublisher()
		t.Cleanup(ep.Close)
		f.srv.SetEventPublisher(ep)

		tok := f.mint(t, f.member, projectBoundary(f.projA), "inbox:read")
		tokens, err := f.s.ListUserAccessTokens(ctx, f.member)
		require.NoError(t, err)
		require.NotEmpty(t, tokens)
		tokID := tokens[len(tokens)-1].ID

		sCtx, sCancel := context.WithCancel(ctx)
		defer sCancel()
		resp, frames, cleanup := startUserMessagesSSE(t, f.srv, sCtx, tok, nil)
		defer cleanup()
		require.Equal(t, http.StatusOK, resp.StatusCode)

		require.NoError(t, f.s.RevokeUserAccessToken(ctx, tokID))
		closedFrames := waitUserSSEClosed(t, frames, 3*time.Second)
		require.NotEmpty(t, closedFrames)
		assert.Equal(t, "error", closedFrames[len(closedFrames)-1].Event)
	})

	t.Run("membership_loss_ends_stream", func(t *testing.T) {
		userMessagesStreamHeartbeat = 30 * time.Second
		userMessagesStreamExpRecheck = 30 * time.Second
		streamCredentialRecheckInterval = 30 * time.Second
		userMessagesStreamMaxAge = 10 * time.Minute

		f := newChatFixture(t)
		ctx := context.Background()
		setExperimentOverrides(t, f.srv, map[string]bool{experiments.MCPServer: true})
		ep := NewChannelEventPublisher()
		t.Cleanup(ep.Close)
		f.srv.SetEventPublisher(ep)

		tok := f.mint(t, f.member, projectBoundary(f.projA), "inbox:read")

		sCtx, sCancel := context.WithCancel(ctx)
		defer sCancel()
		resp, frames, cleanup := startUserMessagesSSE(t, f.srv, sCtx, tok, nil)
		defer cleanup()
		require.Equal(t, http.StatusOK, resp.StatusCode)

		// Remove f.member from projA and publish membership-changed.
		bindings, err := f.s.ListRoleBindingsForPrincipal(ctx, "user", f.member)
		require.NoError(t, err)
		for _, b := range bindings {
			if b.ScopeType == store.RoleScopeProject && b.ScopeID == f.projA {
				require.NoError(t, f.s.DeleteRoleBinding(ctx, b.ID))
			}
		}
		f.srv.publishMembershipChanged(f.member, f.projA)

		closedFrames := waitUserSSEClosed(t, frames, 3*time.Second)
		require.NotEmpty(t, closedFrames)
		assert.Equal(t, "error", closedFrames[len(closedFrames)-1].Event)
	})

	t.Run("experiment_off_ends_stream", func(t *testing.T) {
		userMessagesStreamHeartbeat = 30 * time.Second
		userMessagesStreamExpRecheck = 25 * time.Millisecond
		streamCredentialRecheckInterval = 30 * time.Second
		userMessagesStreamMaxAge = 10 * time.Minute

		f := newChatFixture(t)
		ctx := context.Background()
		setExperimentOverrides(t, f.srv, map[string]bool{experiments.MCPServer: true})
		ep := NewChannelEventPublisher()
		t.Cleanup(ep.Close)
		f.srv.SetEventPublisher(ep)

		tok := f.mint(t, f.member, projectBoundary(f.projA), "inbox:read")

		sCtx, sCancel := context.WithCancel(ctx)
		defer sCancel()
		resp, frames, cleanup := startUserMessagesSSE(t, f.srv, sCtx, tok, nil)
		defer cleanup()
		require.Equal(t, http.StatusOK, resp.StatusCode)

		setExperimentOverrides(t, f.srv, map[string]bool{experiments.MCPServer: false})
		_ = waitUserSSEClosed(t, frames, 3*time.Second)
	})

	t.Run("heartbeat_and_max_age", func(t *testing.T) {
		userMessagesStreamHeartbeat = 25 * time.Millisecond
		userMessagesStreamExpRecheck = 30 * time.Second
		streamCredentialRecheckInterval = 30 * time.Second
		userMessagesStreamMaxAge = 90 * time.Millisecond

		f := newChatFixture(t)
		ctx := context.Background()
		setExperimentOverrides(t, f.srv, map[string]bool{experiments.MCPServer: true})
		ep := NewChannelEventPublisher()
		t.Cleanup(ep.Close)
		f.srv.SetEventPublisher(ep)

		memberUser, err := f.s.GetUser(ctx, f.member)
		require.NoError(t, err)

		sCtx, sCancel := context.WithCancel(ctx)
		defer sCancel()
		resp, frames, cleanup := startUserMessagesSSE(t, f.srv, sCtx, "", memberUser)
		defer cleanup()
		require.Equal(t, http.StatusOK, resp.StatusCode)

		closedFrames := waitUserSSEClosed(t, frames, 3*time.Second)
		var sawHeartbeat, sawTimeout bool
		for _, fr := range closedFrames {
			if fr.Event == "heartbeat" {
				sawHeartbeat = true
			}
			if fr.Event == "timeout" {
				sawTimeout = true
			}
		}
		assert.True(t, sawHeartbeat, "expected at least one heartbeat frame, got %v", closedFrames)
		assert.True(t, sawTimeout, "expected timeout frame on max stream age, got %v", closedFrames)
	})
}
