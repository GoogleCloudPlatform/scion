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
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/eventfeed"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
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
	var ident Identity
	if bearer == "" && user != nil {
		ident = NewAuthenticatedUser(user.ID, user.Email, user.DisplayName, user.Role, string(ClientTypeWeb))
	}
	return startUserMessagesSSEWithIdentity(t, srv, ctx, bearer, ident)
}

func startUserMessagesSSEWithIdentity(t *testing.T, srv *Server, ctx context.Context, bearer string, ident Identity) (*http.Response, <-chan userStreamSSEFrame, func()) {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if bearer == "" && ident != nil {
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

	groupConvA := &store.Conversation{
		ID:          tid("conv-group-a"),
		Kind:        "group",
		Surface:     "native",
		ExternalRef: "thread:" + f.projA + ":t1",
		ProjectID:   &f.projA,
	}
	require.NoError(t, f.s.CreateConversation(ctx, groupConvA))
	dmConvA := &store.Conversation{
		ID:          tid("conv-dm-a"),
		Kind:        "direct",
		Surface:     "native",
		ExternalRef: "dm:agent:" + f.agentA.ID + ":user:" + f.member,
		ProjectID:   &f.projA,
	}
	require.NoError(t, f.s.CreateConversation(ctx, dmConvA))
	dmConvB := &store.Conversation{
		ID:          tid("conv-dm-b"),
		Kind:        "direct",
		Surface:     "native",
		ExternalRef: "dm:agent:" + f.agentB.ID + ":user:" + f.member,
		ProjectID:   &f.projB,
	}
	require.NoError(t, f.s.CreateConversation(ctx, dmConvB))

	tokProjA := f.mint(t, f.member, projectBoundary(f.projA), "inbox:read", "project:read", "agent:read")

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
		ConversationID:  groupConvA.ID,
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
		ConversationID:  dmConvB.ID,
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
		ConversationID:  groupConvA.ID,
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
		ConversationID:  dmConvA.ID,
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
		ConversationID:  dmConvA.ID,
		ConversationSeq: 4,
		CreatedAt:       now,
	}, nil, nil)

	f1, ok := waitUserSSEFrame(t, frames, 5*time.Second)
	require.True(t, ok)
	assert.Equal(t, "message", f1.Event)
	var ev1 UserMessageEvent
	require.NoError(t, json.Unmarshal([]byte(f1.Data), &ev1))
	assert.Equal(t, "msg-group-1", ev1.ID)
	assert.Equal(t, groupConvA.ID, ev1.ConversationID)
	assert.Equal(t, string(eventfeed.EncodeCursor(groupConvA.ID, 7)), ev1.Cursor)
	assert.Nil(t, ev1.Metadata, "UAT stream must strip session-only artifact metadata")

	f2, ok := waitUserSSEFrame(t, frames, 5*time.Second)
	require.True(t, ok)
	assert.Equal(t, "message", f2.Event)
	var ev2 UserMessageEvent
	require.NoError(t, json.Unmarshal([]byte(f2.Data), &ev2))
	assert.Equal(t, "msg-dm-1", ev2.ID)
	assert.Equal(t, dmConvA.ID, ev2.ConversationID)
	assert.Equal(t, string(eventfeed.EncodeCursor(dmConvA.ID, 3)), ev2.Cursor)

	f3, ok := waitUserSSEFrame(t, frames, 5*time.Second)
	require.True(t, ok)
	assert.Equal(t, "message", f3.Event)
	var ev3 UserMessageEvent
	require.NoError(t, json.Unmarshal([]byte(f3.Data), &ev3))
	assert.Equal(t, "msg-dm-2", ev3.ID)
	assert.Equal(t, string(eventfeed.EncodeCursor(dmConvA.ID, 4)), ev3.Cursor)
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

// TestUserMeMessagesStream_ProjectReadFilter verifies O2: for both a
// hub-boundary UAT and an interactive session, messages in a project the caller
// cannot read are filtered out while messages in a readable project are
// delivered.
func TestUserMeMessagesStream_ProjectReadFilter(t *testing.T) {
	for _, mode := range []string{"hub_uat", "session"} {
		t.Run(mode, func(t *testing.T) {
			f := newChatFixture(t)
			ctx := context.Background()
			setExperimentOverrides(t, f.srv, map[string]bool{experiments.MCPServer: true})

			ep := NewChannelEventPublisher()
			t.Cleanup(ep.Close)
			f.srv.SetEventPublisher(ep)

			memberUser, err := f.s.GetUser(ctx, f.member)
			require.NoError(t, err)
			// f.member is a member of f.projA, NOT f.projB.

			dmConvA := &store.Conversation{
				ID:          tid("conv-proj-a-" + mode),
				Kind:        "direct",
				Surface:     "native",
				ExternalRef: "dm:agent:" + f.agentA.ID + ":user:" + f.member,
				ProjectID:   &f.projA,
			}
			require.NoError(t, f.s.CreateConversation(ctx, dmConvA))
			dmConvB := &store.Conversation{
				ID:          tid("conv-proj-b-" + mode),
				Kind:        "direct",
				Surface:     "native",
				ExternalRef: "dm:agent:" + f.agentB.ID + ":user:" + f.member,
				ProjectID:   &f.projB,
			}
			require.NoError(t, f.s.CreateConversation(ctx, dmConvB))

			var bearer string
			var sessUser *store.User
			if mode == "hub_uat" {
				bearer = f.mint(t, f.member, hubBoundary(), "inbox:read", "agent:read", "project:read")
			} else {
				sessUser = memberUser
			}

			sCtx, sCancel := context.WithCancel(ctx)
			defer sCancel()
			resp, frames, cleanup := startUserMessagesSSE(t, f.srv, sCtx, bearer, sessUser)
			defer cleanup()
			require.Equal(t, http.StatusOK, resp.StatusCode)

			now := time.Now().UTC()

			// Publish a message in unreadable f.projB -> must NOT be delivered.
			ep.PublishUserMessage(ctx, &store.Message{
				ID:              "msg-unreadable-proj",
				ProjectID:       f.projB,
				Sender:          "agent:" + f.agentB.Slug,
				SenderID:        f.agentB.ID,
				Recipient:       "user:" + f.member,
				RecipientID:     f.member,
				AgentID:         f.agentB.ID,
				Msg:             "secret from unreadable project",
				Type:            "instruction",
				ConversationID:  dmConvB.ID,
				ConversationSeq: 1,
				CreatedAt:       now,
			}, nil, nil)

			// Publish a message in readable f.projA -> MUST be delivered.
			ep.PublishUserMessage(ctx, &store.Message{
				ID:              "msg-readable-proj",
				ProjectID:       f.projA,
				Sender:          "agent:" + f.agentA.Slug,
				SenderID:        f.agentA.ID,
				Recipient:       "user:" + f.member,
				RecipientID:     f.member,
				AgentID:         f.agentA.ID,
				Msg:             "allowed from readable project",
				Type:            "instruction",
				ConversationID:  dmConvA.ID,
				ConversationSeq: 2,
				CreatedAt:       now,
			}, nil, nil)

			fr, ok := waitUserSSEFrame(t, frames, 5*time.Second)
			require.True(t, ok)
			assert.Equal(t, "message", fr.Event)
			var ev UserMessageEvent
			require.NoError(t, json.Unmarshal([]byte(fr.Data), &ev))
			assert.Equal(t, "msg-readable-proj", ev.ID)
			assert.Equal(t, f.projA, ev.ProjectID)
		})
	}
}

// TestUserMeMessagesStream_VisitorOwnDMAndRevocation verifies P5 visitor
// admission on GET /api/v1/users/me/messages/stream:
//   - refused when either federation.project_visitors or hub.mcp_server is off;
//   - delivers only messages in the visitor's own DM with an agent in a granted project;
//   - filters out group messages, another user's DM, and foreign-project agent DMs;
//   - ends the stream when the visitor's grant is revoked.
func TestUserMeMessagesStream_VisitorOwnDMAndRevocation(t *testing.T) {
	f := newChatFixture(t)
	ctx := context.Background()

	ep := NewChannelEventPublisher()
	t.Cleanup(ep.Close)
	f.srv.SetEventPublisher(ep)

	// Make agents messageable by project visitors (MessageMode = "project").
	f.agentA.MessageMode = "project"
	require.NoError(t, f.s.UpdateAgent(ctx, f.agentA))
	f.agentB.MessageMode = "project"
	require.NoError(t, f.s.UpdateAgent(ctx, f.agentB))

	// Create a federated visitor user with a project-visitor grant on f.projA ONLY.
	visitorID := tid("inbox-visitor-user")
	visitorIssuer := "https://issuer.test"
	visitorEmail := "visitor-inbox@external.test"
	require.NoError(t, f.s.CreateFederatedUser(ctx, &store.User{
		ID:             visitorID,
		DisplayName:    "External Visitor",
		Role:           store.UserRoleViewer,
		Status:         store.UserStatusPending,
		Kind:           store.UserKindFederated,
		HomeIssuer:     &visitorIssuer,
		FederatedEmail: &visitorEmail,
	}))
	_, err := f.s.LinkFederatedIdentity(ctx, visitorID, visitorIssuer, "sub-inbox-v", visitorEmail)
	require.NoError(t, err)
	visitorUser, err := f.s.GetUser(ctx, visitorID)
	require.NoError(t, err)
	visitorUser.Status = store.UserStatusActive
	require.NoError(t, f.s.UpdateUser(ctx, visitorUser))
	visitorRole, err := f.s.GetRoleDefinitionByName(ctx, store.ProjectRoleVisitor, store.RoleScopeProject)
	require.NoError(t, err)
	visitorGrant, err := f.s.CreateVisitorRoleBinding(ctx, &store.RoleBinding{
		ID:               tid("visitor-grant-projA"),
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      visitorID,
		RoleDefinitionID: visitorRole.ID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          f.projA,
		CreatedBy:        f.member,
	})
	require.NoError(t, err)

	visitor := NewVisitorIdentity(visitorID, "https://issuer.test", "sub-inbox-v", "visitor-inbox@external.test", "External Visitor")

	// 1. Either experiment off -> refused (404 when hub.mcp_server off, 403 when federation.project_visitors off).
	setExperimentOverrides(t, f.srv, map[string]bool{
		experiments.MCPServer:                 false,
		experiments.FederationProjectVisitors: true,
	})
	assert.Equal(t, http.StatusNotFound, requestAsIdentity(t, f.srv, visitor, http.MethodGet, userMeMessagesStreamPath, nil).Code)

	setExperimentOverrides(t, f.srv, map[string]bool{
		experiments.MCPServer:                 true,
		experiments.FederationProjectVisitors: false,
	})
	assert.Equal(t, http.StatusForbidden, requestAsIdentity(t, f.srv, visitor, http.MethodGet, userMeMessagesStreamPath, nil).Code)

	// Enable both experiments.
	setExperimentOverrides(t, f.srv, map[string]bool{
		experiments.MCPServer:                 true,
		experiments.FederationProjectVisitors: true,
	})

	// Create conversations in the store:
	// (a) Visitor's own DM with agentA (in granted projA) -> ALLOWED.
	ownDMKey := "dm:agent:" + f.agentA.ID + ":user:" + visitorID
	ownDMConv := &store.Conversation{
		ID:          tid("conv-visitor-own-dm"),
		Kind:        "direct",
		Surface:     "native",
		ExternalRef: ownDMKey,
		ProjectID:   &f.projA,
	}
	require.NoError(t, f.s.CreateConversation(ctx, ownDMConv))

	// (b) Visitor's DM with agentB (in ungranted projB) -> REFUSED.
	foreignDMKey := "dm:agent:" + f.agentB.ID + ":user:" + visitorID
	foreignDMConv := &store.Conversation{
		ID:          tid("conv-visitor-foreign-dm"),
		Kind:        "direct",
		Surface:     "native",
		ExternalRef: foreignDMKey,
		ProjectID:   &f.projB,
	}
	require.NoError(t, f.s.CreateConversation(ctx, foreignDMConv))

	// (c) Another user's DM with agentA -> REFUSED.
	otherDMKey := "dm:agent:" + f.agentA.ID + ":user:" + f.member
	otherDMConv := &store.Conversation{
		ID:          tid("conv-other-user-dm"),
		Kind:        "direct",
		Surface:     "native",
		ExternalRef: otherDMKey,
		ProjectID:   &f.projA,
	}
	require.NoError(t, f.s.CreateConversation(ctx, otherDMConv))

	// (d) Group conversation in projA -> REFUSED.
	groupConv := &store.Conversation{
		ID:          tid("conv-projA-group"),
		Kind:        "group",
		Surface:     "native",
		ExternalRef: "thread:" + f.projA + ":topic-1",
		ProjectID:   &f.projA,
	}
	require.NoError(t, f.s.CreateConversation(ctx, groupConv))

	// Sanity-check visitor DM authorization helpers directly so any denial reason is surfaced.
	matchedConv, matchedAgent, matchErr := f.srv.matchVisitorOwnDMConversation(ctx, visitor, ownDMConv.ID)
	require.NoError(t, matchErr, "matchVisitorOwnDMConversation failed")
	allowedMsg, denyReason, _ := f.srv.authorizeAgentMessage(ctx, visitor, matchedAgent, false)
	require.True(t, allowedMsg, "authorizeAgentMessage denied: %s", denyReason)
	require.True(t, authorizeDMRead(matchedConv, visitor.Type(), visitor.ID()), "authorizeDMRead denied")

	// 2. Open stream as visitor.
	sCtx, sCancel := context.WithCancel(ctx)
	defer sCancel()
	resp, frames, cleanup := startUserMessagesSSEWithIdentity(t, f.srv, sCtx, "", visitor)
	defer cleanup()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	now := time.Now().UTC()

	// Publish group message -> must NOT be delivered.
	ep.PublishChatMemberMessage(ctx, &store.Message{
		ID:              "v-msg-group",
		ProjectID:       f.projA,
		Sender:          "agent:" + f.agentA.Slug,
		SenderID:        f.agentA.ID,
		Recipient:       "thread:topic-1",
		Msg:             "group msg",
		Type:            "instruction",
		ConversationID:  groupConv.ID,
		ConversationSeq: 1,
		CreatedAt:       now,
	}, nil, nil, []string{visitorID})

	// Publish foreign-project DM -> must NOT be delivered.
	ep.PublishUserMessage(ctx, &store.Message{
		ID:              "v-msg-foreign-dm",
		ProjectID:       f.projB,
		Sender:          "agent:" + f.agentB.Slug,
		SenderID:        f.agentB.ID,
		Recipient:       "user:" + visitorID,
		RecipientID:     visitorID,
		AgentID:         f.agentB.ID,
		Msg:             "foreign project dm",
		Type:            "instruction",
		ConversationID:  foreignDMConv.ID,
		ConversationSeq: 1,
		CreatedAt:       now,
	}, nil, nil)

	// Publish another user's DM addressed to visitorID (crafted/stale) -> must NOT be delivered.
	ep.PublishUserMessage(ctx, &store.Message{
		ID:              "v-msg-other-dm",
		ProjectID:       f.projA,
		Sender:          "agent:" + f.agentA.Slug,
		SenderID:        f.agentA.ID,
		Recipient:       "user:" + visitorID,
		RecipientID:     visitorID,
		AgentID:         f.agentA.ID,
		Msg:             "other user dm",
		Type:            "instruction",
		ConversationID:  otherDMConv.ID,
		ConversationSeq: 1,
		CreatedAt:       now,
	}, nil, nil)

	// Publish visitor's own DM in granted projA -> MUST be delivered!
	ep.PublishUserMessage(ctx, &store.Message{
		ID:              "v-msg-own-dm",
		ProjectID:       f.projA,
		Sender:          "agent:" + f.agentA.Slug,
		SenderID:        f.agentA.ID,
		Recipient:       "user:" + visitorID,
		RecipientID:     visitorID,
		AgentID:         f.agentA.ID,
		Msg:             "hello visitor",
		Type:            "instruction",
		Channel:         "web",
		ThreadID:        ownDMKey,
		ConversationID:  ownDMConv.ID,
		ConversationSeq: 5,
		CreatedAt:       now,
	}, nil, []artifacts.MessageRef{{ArtifactID: "art-v", Seq: 1}})

	fr, ok := waitUserSSEFrame(t, frames, 5*time.Second)
	require.True(t, ok)
	assert.Equal(t, "message", fr.Event)
	var ev UserMessageEvent
	require.NoError(t, json.Unmarshal([]byte(fr.Data), &ev))
	assert.Equal(t, "v-msg-own-dm", ev.ID)
	assert.Equal(t, ownDMConv.ID, ev.ConversationID)
	assert.Equal(t, string(eventfeed.EncodeCursor(ownDMConv.ID, 5)), ev.Cursor)
	assert.Nil(t, ev.Metadata, "visitor stream must strip session-only artifact metadata")

	// 3. Revoke visitor's grant and publish membershipChanged -> stream ends with event: error.
	require.NoError(t, f.s.DeleteRoleBinding(ctx, visitorGrant.ID))
	f.srv.publishMembershipChanged(visitorID, f.projA)

	closedFrames := waitUserSSEClosed(t, frames, 3*time.Second)
	require.NotEmpty(t, closedFrames)
	assert.Equal(t, "error", closedFrames[len(closedFrames)-1].Event)
}

// TestUserMeMessagesStream_VisitorSuspensionEndsStream verifies that suspending
// a project visitor while their inbox stream is open ends the stream with an
// error frame on the next authorization re-check tick.
func TestUserMeMessagesStream_VisitorSuspensionEndsStream(t *testing.T) {
	origRecheck := userMessagesStreamExpRecheck
	userMessagesStreamExpRecheck = 40 * time.Millisecond
	t.Cleanup(func() { userMessagesStreamExpRecheck = origRecheck })

	f := newChatFixture(t)
	ctx := context.Background()
	setExperimentOverrides(t, f.srv, map[string]bool{
		experiments.MCPServer:                 true,
		experiments.FederationProjectVisitors: true,
	})

	ep := NewChannelEventPublisher()
	t.Cleanup(ep.Close)
	f.srv.SetEventPublisher(ep)

	visitorID := tid("inbox-visitor-suspend")
	visitorIssuer := "https://issuer.test"
	visitorEmail := "visitor-suspend@external.test"
	require.NoError(t, f.s.CreateFederatedUser(ctx, &store.User{
		ID:             visitorID,
		DisplayName:    "External Visitor Suspend",
		Role:           store.UserRoleViewer,
		Status:         store.UserStatusPending,
		Kind:           store.UserKindFederated,
		HomeIssuer:     &visitorIssuer,
		FederatedEmail: &visitorEmail,
	}))
	_, err := f.s.LinkFederatedIdentity(ctx, visitorID, visitorIssuer, "sub-inbox-suspend", visitorEmail)
	require.NoError(t, err)
	visitorUser, err := f.s.GetUser(ctx, visitorID)
	require.NoError(t, err)
	visitorUser.Status = store.UserStatusActive
	require.NoError(t, f.s.UpdateUser(ctx, visitorUser))
	visitorRole, err := f.s.GetRoleDefinitionByName(ctx, store.ProjectRoleVisitor, store.RoleScopeProject)
	require.NoError(t, err)
	_, err = f.s.CreateVisitorRoleBinding(ctx, &store.RoleBinding{
		ID:               tid("visitor-grant-suspend"),
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      visitorID,
		RoleDefinitionID: visitorRole.ID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          f.projA,
		CreatedBy:        f.member,
	})
	require.NoError(t, err)

	visitor := NewVisitorIdentity(visitorID, visitorIssuer, "sub-inbox-suspend", visitorEmail, "External Visitor Suspend")

	sCtx, sCancel := context.WithCancel(ctx)
	defer sCancel()
	resp, frames, cleanup := startUserMessagesSSEWithIdentity(t, f.srv, sCtx, "", visitor)
	defer cleanup()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	// Suspend the visitor user; the next expRecheck tick must terminate the stream.
	visitorUser.Status = store.UserStatusSuspended
	require.NoError(t, f.s.UpdateUser(ctx, visitorUser))

	closedFrames := waitUserSSEClosed(t, frames, 3*time.Second)
	require.NotEmpty(t, closedFrames)
	assert.Equal(t, "error", closedFrames[len(closedFrames)-1].Event)
}

// TestUserMeMessagesStream_TokenScopeParityAndCursorReconcile verifies R1:
//   - UAT scope parity with REST conversation reads (inbox:read alone refuses
//     agent DMs and project topics; inbox:read+agent:read delivers agent DMs
//     only; inbox:read+project:read delivers project topics only;
//     inbox:read+agent:read+project:read delivers both; project-boundary tokens
//     with all three selectors still receive nothing from another project);
//   - Every cursor delivered on the stream is accepted by GET
//     /api/v1/conversations/{id}/watch and /messages under the same token.
func TestUserMeMessagesStream_TokenScopeParityAndCursorReconcile(t *testing.T) {
	f := newChatFixture(t)
	ctx := context.Background()
	setExperimentOverrides(t, f.srv, map[string]bool{
		experiments.MCPServer:         true,
		experiments.ConversationWatch: true,
	})

	ep := NewChannelEventPublisher()
	t.Cleanup(ep.Close)
	f.srv.SetEventPublisher(ep)

	// Grant f.member access to projB as well so project-boundary filtering is
	// proven independently of project membership.
	memberUser, err := f.s.GetUser(ctx, f.member)
	require.NoError(t, err)
	createTestUserWithProjectRole(t, f.s, f.member, memberUser.Email, f.projB, store.ProjectRoleMember)

	// Create real conversations in the store:
	// 1. Agent DM in projA
	dmConvA := &store.Conversation{
		ID:          tid("parity-dm-a"),
		Kind:        "direct",
		Surface:     "native",
		ExternalRef: "dm:agent:" + f.agentA.ID + ":user:" + f.member,
		ProjectID:   &f.projA,
	}
	require.NoError(t, f.s.CreateConversation(ctx, dmConvA))

	// 2. Project topic in projA
	groupConvA := &store.Conversation{
		ID:          tid("parity-group-a"),
		Kind:        "group",
		Surface:     "native",
		ExternalRef: "thread:" + f.projA + ":parity-topic",
		ProjectID:   &f.projA,
	}
	require.NoError(t, f.s.CreateConversation(ctx, groupConvA))

	// 3. User-to-user DM (hub-boundary inbox:read only — matches REST)
	peerUserID := tid("parity-peer-user")
	createTestUserWithProjectRole(t, f.s, peerUserID, "peer-parity@test.local", f.projA, store.ProjectRoleMember)
	u1, u2 := f.member, peerUserID
	if u2 < u1 {
		u1, u2 = u2, u1
	}
	userDMConv := &store.Conversation{
		ID:          tid("parity-user-dm"),
		Kind:        "direct",
		Surface:     "native",
		ExternalRef: "dm:user:" + u1 + ":user:" + u2,
	}
	require.NoError(t, f.s.CreateConversation(ctx, userDMConv))

	// 4. Agent DM and topic in projB (foreign to projA-boundary token)
	dmConvB := &store.Conversation{
		ID:          tid("parity-dm-b"),
		Kind:        "direct",
		Surface:     "native",
		ExternalRef: "dm:agent:" + f.agentB.ID + ":user:" + f.member,
		ProjectID:   &f.projB,
	}
	require.NoError(t, f.s.CreateConversation(ctx, dmConvB))
	groupConvB := &store.Conversation{
		ID:          tid("parity-group-b"),
		Kind:        "group",
		Surface:     "native",
		ExternalRef: "thread:" + f.projB + ":parity-topic-b",
		ProjectID:   &f.projB,
	}
	require.NoError(t, f.s.CreateConversation(ctx, groupConvB))

	// Persist real messages in dmConvA and groupConvA so /watch cursor
	// reconciliation exercises real stored sequence numbers.
	dmMsg := &store.Message{
		ID:             tid("parity-msg-dm-a"),
		ProjectID:      f.projA,
		Sender:         "agent:" + f.agentA.Slug,
		SenderID:       f.agentA.ID,
		Recipient:      "user:" + f.member,
		RecipientID:    f.member,
		AgentID:        f.agentA.ID,
		Msg:            "agent dm in projA",
		Type:           "instruction",
		ConversationID: dmConvA.ID,
		CreatedAt:      time.Now().UTC(),
	}
	require.NoError(t, f.s.CreateMessage(ctx, dmMsg))

	groupMsg := &store.Message{
		ID:             tid("parity-msg-group-a"),
		ProjectID:      f.projA,
		Sender:         "agent:" + f.agentA.Slug,
		SenderID:       f.agentA.ID,
		Recipient:      "thread:parity-topic",
		Msg:            "topic msg in projA",
		Type:           "instruction",
		ConversationID: groupConvA.ID,
		CreatedAt:      time.Now().UTC(),
	}
	require.NoError(t, f.s.CreateMessage(ctx, groupMsg))

	restGetStatus := func(token, path string) int {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		f.srv.Handler().ServeHTTP(rec, req)
		return rec.Code
	}

	publishAll := func(prefix string) {
		now := time.Now().UTC()
		ep.PublishUserMessage(ctx, &store.Message{
			ID:              prefix + "-dm-b",
			ProjectID:       f.projB,
			Sender:          "agent:" + f.agentB.Slug,
			SenderID:        f.agentB.ID,
			Recipient:       "user:" + f.member,
			RecipientID:     f.member,
			AgentID:         f.agentB.ID,
			Msg:             "agent dm in projB",
			Type:            "instruction",
			ConversationID:  dmConvB.ID,
			ConversationSeq: 1,
			CreatedAt:       now,
		}, nil, nil)
		ep.PublishChatMemberMessage(ctx, &store.Message{
			ID:              prefix + "-group-b",
			ProjectID:       f.projB,
			Sender:          "agent:" + f.agentB.Slug,
			SenderID:        f.agentB.ID,
			Recipient:       "thread:parity-topic-b",
			Msg:             "topic msg in projB",
			Type:            "instruction",
			ConversationID:  groupConvB.ID,
			ConversationSeq: 1,
			CreatedAt:       now,
		}, nil, nil, []string{f.member})
		ep.PublishUserMessage(ctx, &store.Message{
			ID:              dmMsg.ID,
			ProjectID:       f.projA,
			Sender:          dmMsg.Sender,
			SenderID:        dmMsg.SenderID,
			Recipient:       dmMsg.Recipient,
			RecipientID:     dmMsg.RecipientID,
			AgentID:         dmMsg.AgentID,
			Msg:             dmMsg.Msg,
			Type:            dmMsg.Type,
			ConversationID:  dmConvA.ID,
			ConversationSeq: dmMsg.ConversationSeq,
			CreatedAt:       now,
		}, nil, nil)
		ep.PublishChatMemberMessage(ctx, &store.Message{
			ID:              groupMsg.ID,
			ProjectID:       f.projA,
			Sender:          groupMsg.Sender,
			SenderID:        groupMsg.SenderID,
			Recipient:       groupMsg.Recipient,
			Msg:             groupMsg.Msg,
			Type:            groupMsg.Type,
			ConversationID:  groupConvA.ID,
			ConversationSeq: groupMsg.ConversationSeq,
			CreatedAt:       now,
		}, nil, nil, []string{f.member})
		ep.PublishUserMessage(ctx, &store.Message{
			ID:              prefix + "-user-dm",
			Sender:          "user:" + peerUserID,
			SenderID:        peerUserID,
			Recipient:       "user:" + f.member,
			RecipientID:     f.member,
			Msg:             "user-to-user dm sentinel",
			Type:            "instruction",
			ConversationID:  userDMConv.ID,
			ConversationSeq: 1,
			CreatedAt:       now,
		}, nil, nil)
	}

	t.Run("hub_inbox_read_only_refuses_agent_dm_and_topic", func(t *testing.T) {
		tok := f.mint(t, f.member, hubBoundary(), "inbox:read")
		assert.Equal(t, http.StatusForbidden, restGetStatus(tok, "/api/v1/conversations/"+dmConvA.ID+"/messages"))
		assert.Equal(t, http.StatusForbidden, restGetStatus(tok, "/api/v1/conversations/"+groupConvA.ID+"/messages"))
		assert.Equal(t, http.StatusOK, restGetStatus(tok, "/api/v1/conversations/"+userDMConv.ID+"/messages"))

		sCtx, sCancel := context.WithCancel(ctx)
		defer sCancel()
		resp, frames, cleanup := startUserMessagesSSE(t, f.srv, sCtx, tok, nil)
		defer cleanup()
		require.Equal(t, http.StatusOK, resp.StatusCode)

		publishAll("c1")
		// Only the user-to-user DM sentinel must arrive; agent DMs and topics are refused.
		fr, ok := waitUserSSEFrame(t, frames, 5*time.Second)
		require.True(t, ok)
		var ev UserMessageEvent
		require.NoError(t, json.Unmarshal([]byte(fr.Data), &ev))
		assert.Equal(t, "c1-user-dm", ev.ID)
	})

	t.Run("hub_inbox_plus_agent_read_delivers_dm_not_topic", func(t *testing.T) {
		tok := f.mint(t, f.member, hubBoundary(), "inbox:read", "agent:read")
		assert.Equal(t, http.StatusOK, restGetStatus(tok, "/api/v1/conversations/"+dmConvA.ID+"/messages"))
		assert.Equal(t, http.StatusForbidden, restGetStatus(tok, "/api/v1/conversations/"+groupConvA.ID+"/messages"))

		sCtx, sCancel := context.WithCancel(ctx)
		defer sCancel()
		resp, frames, cleanup := startUserMessagesSSE(t, f.srv, sCtx, tok, nil)
		defer cleanup()
		require.Equal(t, http.StatusOK, resp.StatusCode)

		publishAll("c2")
		got := make([]string, 0, 3)
		for range 3 {
			fr, ok := waitUserSSEFrame(t, frames, 5*time.Second)
			require.True(t, ok)
			var ev UserMessageEvent
			require.NoError(t, json.Unmarshal([]byte(fr.Data), &ev))
			got = append(got, ev.ID)
		}
		assert.Equal(t, []string{"c2-dm-b", dmMsg.ID, "c2-user-dm"}, got)
	})

	t.Run("hub_inbox_plus_project_read_delivers_topic_not_agent_dm", func(t *testing.T) {
		tok := f.mint(t, f.member, hubBoundary(), "inbox:read", "project:read")
		assert.Equal(t, http.StatusForbidden, restGetStatus(tok, "/api/v1/conversations/"+dmConvA.ID+"/messages"))
		assert.Equal(t, http.StatusOK, restGetStatus(tok, "/api/v1/conversations/"+groupConvA.ID+"/messages"))

		sCtx, sCancel := context.WithCancel(ctx)
		defer sCancel()
		resp, frames, cleanup := startUserMessagesSSE(t, f.srv, sCtx, tok, nil)
		defer cleanup()
		require.Equal(t, http.StatusOK, resp.StatusCode)

		publishAll("c3")
		got := make([]string, 0, 3)
		for range 3 {
			fr, ok := waitUserSSEFrame(t, frames, 5*time.Second)
			require.True(t, ok)
			var ev UserMessageEvent
			require.NoError(t, json.Unmarshal([]byte(fr.Data), &ev))
			got = append(got, ev.ID)
		}
		assert.Equal(t, []string{"c3-group-b", groupMsg.ID, "c3-user-dm"}, got)
	})

	t.Run("hub_all_three_delivers_all_and_cursors_reconcile_via_watch", func(t *testing.T) {
		tok := f.mint(t, f.member, hubBoundary(), "inbox:read", "agent:read", "project:read")

		sCtx, sCancel := context.WithCancel(ctx)
		defer sCancel()
		resp, frames, cleanup := startUserMessagesSSE(t, f.srv, sCtx, tok, nil)
		defer cleanup()
		require.Equal(t, http.StatusOK, resp.StatusCode)

		publishAll("c4")
		events := make(map[string]UserMessageEvent, 5)
		for range 5 {
			fr, ok := waitUserSSEFrame(t, frames, 5*time.Second)
			require.True(t, ok)
			var ev UserMessageEvent
			require.NoError(t, json.Unmarshal([]byte(fr.Data), &ev))
			events[ev.ID] = ev
		}
		require.Contains(t, events, dmMsg.ID)
		require.Contains(t, events, groupMsg.ID)
		for _, id := range []string{dmMsg.ID, groupMsg.ID} {
			ev := events[id]
			require.NotEmpty(t, ev.Cursor, "delivered event %s must carry a cursor", id)
			watchURL := "/api/v1/conversations/" + ev.ConversationID + "/watch?wait=0&cursor=" + url.QueryEscape(ev.Cursor)
			assert.Equal(t, http.StatusOK, restGetStatus(tok, watchURL), "cursor from %s must reconcile via /watch", id)
			assert.Equal(t, http.StatusOK, restGetStatus(tok, "/api/v1/conversations/"+ev.ConversationID+"/messages"), "delivered event %s must be readable via /messages", id)
		}
	})

	t.Run("project_boundary_all_three_excludes_foreign_project_and_cursors_reconcile", func(t *testing.T) {
		tok := f.mint(t, f.member, projectBoundary(f.projA), "inbox:read", "agent:read", "project:read")
		assert.Equal(t, http.StatusForbidden, restGetStatus(tok, "/api/v1/conversations/"+dmConvB.ID+"/messages"))
		assert.Equal(t, http.StatusForbidden, restGetStatus(tok, "/api/v1/conversations/"+groupConvB.ID+"/messages"))
		assert.Equal(t, http.StatusForbidden, restGetStatus(tok, "/api/v1/conversations/"+userDMConv.ID+"/messages"))

		sCtx, sCancel := context.WithCancel(ctx)
		defer sCancel()
		resp, frames, cleanup := startUserMessagesSSE(t, f.srv, sCtx, tok, nil)
		defer cleanup()
		require.Equal(t, http.StatusOK, resp.StatusCode)

		publishAll("c5")
		ev1Frame, ok := waitUserSSEFrame(t, frames, 5*time.Second)
		require.True(t, ok)
		var ev1 UserMessageEvent
		require.NoError(t, json.Unmarshal([]byte(ev1Frame.Data), &ev1))

		ev2Frame, ok := waitUserSSEFrame(t, frames, 5*time.Second)
		require.True(t, ok)
		var ev2 UserMessageEvent
		require.NoError(t, json.Unmarshal([]byte(ev2Frame.Data), &ev2))

		assert.Equal(t, []string{dmMsg.ID, groupMsg.ID}, []string{ev1.ID, ev2.ID})
		for _, ev := range []UserMessageEvent{ev1, ev2} {
			require.NotEmpty(t, ev.Cursor)
			watchURL := "/api/v1/conversations/" + ev.ConversationID + "/watch?wait=0&cursor=" + url.QueryEscape(ev.Cursor)
			assert.Equal(t, http.StatusOK, restGetStatus(tok, watchURL))
			assert.Equal(t, http.StatusOK, restGetStatus(tok, "/api/v1/conversations/"+ev.ConversationID+"/messages"))
		}
	})
}

// TestUserMeMessagesStream_VisitorGetUserErrorFailsClosed verifies security
// audit finding L2: when GetUser returns an error during an open visitor
// stream's re-check, stillAuthorized fails closed and ends the stream.
func TestUserMeMessagesStream_VisitorGetUserErrorFailsClosed(t *testing.T) {
	origRecheck := userMessagesStreamExpRecheck
	userMessagesStreamExpRecheck = 40 * time.Millisecond
	t.Cleanup(func() { userMessagesStreamExpRecheck = origRecheck })

	f := newChatFixture(t)
	ctx := context.Background()
	setExperimentOverrides(t, f.srv, map[string]bool{
		experiments.MCPServer:                 true,
		experiments.FederationProjectVisitors: true,
	})

	ep := NewChannelEventPublisher()
	t.Cleanup(ep.Close)
	f.srv.SetEventPublisher(ep)

	visitorID := tid("inbox-visitor-getuser-err")
	_, fault := installStoreFault(t, f.srv, func(inner store.Store, sw *storeFaultSwitch) *hubstorefakes.HookStore {
		return &hubstorefakes.HookStore{
			Store: inner,
			Fault: sw,
			OnGetUser: func(ctx context.Context, id string) (*store.User, error) {
				if id == visitorID {
					return nil, errors.New("injected store GetUser error")
				}
				return inner.GetUser(ctx, id)
			},
		}
	})

	visitorIssuer := "https://issuer.test"
	visitorEmail := "visitor-getuser-err@external.test"
	require.NoError(t, f.s.CreateFederatedUser(ctx, &store.User{
		ID:             visitorID,
		DisplayName:    "External Visitor GetUserErr",
		Role:           store.UserRoleViewer,
		Status:         store.UserStatusPending,
		Kind:           store.UserKindFederated,
		HomeIssuer:     &visitorIssuer,
		FederatedEmail: &visitorEmail,
	}))
	_, err := f.s.LinkFederatedIdentity(ctx, visitorID, visitorIssuer, "sub-inbox-getuser-err", visitorEmail)
	require.NoError(t, err)
	visitorUser, err := f.s.GetUser(ctx, visitorID)
	require.NoError(t, err)
	visitorUser.Status = store.UserStatusActive
	require.NoError(t, f.s.UpdateUser(ctx, visitorUser))
	visitorRole, err := f.s.GetRoleDefinitionByName(ctx, store.ProjectRoleVisitor, store.RoleScopeProject)
	require.NoError(t, err)
	_, err = f.s.CreateVisitorRoleBinding(ctx, &store.RoleBinding{
		ID:               tid("visitor-grant-getuser-err"),
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      visitorID,
		RoleDefinitionID: visitorRole.ID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          f.projA,
		CreatedBy:        f.member,
	})
	require.NoError(t, err)

	visitor := NewVisitorIdentity(visitorID, visitorIssuer, "sub-inbox-getuser-err", visitorEmail, "External Visitor GetUserErr")

	sCtx, sCancel := context.WithCancel(ctx)
	defer sCancel()
	resp, frames, cleanup := startUserMessagesSSEWithIdentity(t, f.srv, sCtx, "", visitor)
	defer cleanup()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	// Inject a GetUser error; the next expRecheck tick must fail closed and end the stream.
	fault.Arm()

	closedFrames := waitUserSSEClosed(t, frames, 3*time.Second)
	require.NotEmpty(t, closedFrames)
	assert.Equal(t, "error", closedFrames[len(closedFrames)-1].Event)
}

// TestUserMeMessagesStream_ArtifactAttachmentStripping verifies security audit
// finding L1: a session-only artifact attachment (whose AttachmentRef.artifact
// flag is unexported and lost across event-bus JSON decoding) is stripped for
// token callers and visitors while kept for interactive sessions.
func TestUserMeMessagesStream_ArtifactAttachmentStripping(t *testing.T) {
	f := newChatFixture(t)
	ctx := context.Background()
	setExperimentOverrides(t, f.srv, map[string]bool{
		experiments.MCPServer:                 true,
		experiments.FederationProjectVisitors: true,
	})

	ep := NewChannelEventPublisher()
	t.Cleanup(ep.Close)
	f.srv.SetEventPublisher(ep)

	f.agentA.MessageMode = "project"
	require.NoError(t, f.s.UpdateAgent(ctx, f.agentA))

	memberUser, err := f.s.GetUser(ctx, f.member)
	require.NoError(t, err)

	groupConv := &store.Conversation{
		ID:          tid("att-strip-group"),
		Kind:        "group",
		Surface:     "native",
		ExternalRef: "thread:" + f.projA + ":att-strip",
		ProjectID:   &f.projA,
	}
	require.NoError(t, f.s.CreateConversation(ctx, groupConv))

	visitorID := tid("att-strip-visitor")
	visitorIssuer := "https://issuer.test"
	visitorEmail := "visitor-att-strip@external.test"
	require.NoError(t, f.s.CreateFederatedUser(ctx, &store.User{
		ID:             visitorID,
		DisplayName:    "Visitor AttStrip",
		Role:           store.UserRoleViewer,
		Status:         store.UserStatusPending,
		Kind:           store.UserKindFederated,
		HomeIssuer:     &visitorIssuer,
		FederatedEmail: &visitorEmail,
	}))
	_, err = f.s.LinkFederatedIdentity(ctx, visitorID, visitorIssuer, "sub-att-strip", visitorEmail)
	require.NoError(t, err)
	visitorUser, err := f.s.GetUser(ctx, visitorID)
	require.NoError(t, err)
	visitorUser.Status = store.UserStatusActive
	require.NoError(t, f.s.UpdateUser(ctx, visitorUser))
	visitorRole, err := f.s.GetRoleDefinitionByName(ctx, store.ProjectRoleVisitor, store.RoleScopeProject)
	require.NoError(t, err)
	_, err = f.s.CreateVisitorRoleBinding(ctx, &store.RoleBinding{
		ID:               tid("visitor-grant-att-strip"),
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      visitorID,
		RoleDefinitionID: visitorRole.ID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          f.projA,
		CreatedBy:        f.member,
	})
	require.NoError(t, err)

	visitorDMKey := "dm:agent:" + f.agentA.ID + ":user:" + visitorID
	visitorDMConv := &store.Conversation{
		ID:          tid("att-strip-visitor-dm"),
		Kind:        "direct",
		Surface:     "native",
		ExternalRef: visitorDMKey,
		ProjectID:   &f.projA,
	}
	require.NoError(t, f.s.CreateConversation(ctx, visitorDMConv))

	artifactRef := newArtifactAttachmentRef(artifacts.AttachmentInfo{
		ID:        "att-artifact-session-only",
		Name:      "secret-report.pdf",
		MediaType: "application/pdf",
		Size:      512,
	})

	// 1. Session caller keeps the artifact attachment.
	t.Run("session_keeps_artifact_attachment", func(t *testing.T) {
		sCtx, sCancel := context.WithCancel(ctx)
		defer sCancel()
		resp, frames, cleanup := startUserMessagesSSE(t, f.srv, sCtx, "", memberUser)
		defer cleanup()
		require.Equal(t, http.StatusOK, resp.StatusCode)

		ep.PublishChatMemberMessage(ctx, &store.Message{
			ID:              "msg-att-session",
			ProjectID:       f.projA,
			Sender:          "agent:" + f.agentA.Slug,
			SenderID:        f.agentA.ID,
			Recipient:       "thread:att-strip",
			Msg:             "with artifact",
			Type:            "instruction",
			ConversationID:  groupConv.ID,
			ConversationSeq: 1,
			CreatedAt:       time.Now().UTC(),
		}, []AttachmentRef{artifactRef}, nil, []string{f.member})

		fr, ok := waitUserSSEFrame(t, frames, 5*time.Second)
		require.True(t, ok)
		var ev UserMessageEvent
		require.NoError(t, json.Unmarshal([]byte(fr.Data), &ev))
		require.Len(t, ev.Attachments, 1)
		assert.Equal(t, artifactRef.ID, ev.Attachments[0].ID)
	})

	// 2. Token caller drops an unbound artifact attachment not returned by REST stores.
	t.Run("token_drops_unbound_artifact_attachment", func(t *testing.T) {
		tok := f.mint(t, f.member, hubBoundary(), "inbox:read", "project:read", "agent:read")
		sCtx, sCancel := context.WithCancel(ctx)
		defer sCancel()
		resp, frames, cleanup := startUserMessagesSSE(t, f.srv, sCtx, tok, nil)
		defer cleanup()
		require.Equal(t, http.StatusOK, resp.StatusCode)

		ep.PublishChatMemberMessage(ctx, &store.Message{
			ID:              "msg-att-token",
			ProjectID:       f.projA,
			Sender:          "agent:" + f.agentA.Slug,
			SenderID:        f.agentA.ID,
			Recipient:       "thread:att-strip",
			Msg:             "with artifact",
			Type:            "instruction",
			ConversationID:  groupConv.ID,
			ConversationSeq: 2,
			CreatedAt:       time.Now().UTC(),
		}, []AttachmentRef{artifactRef}, nil, []string{f.member})

		fr, ok := waitUserSSEFrame(t, frames, 5*time.Second)
		require.True(t, ok)
		var ev UserMessageEvent
		require.NoError(t, json.Unmarshal([]byte(fr.Data), &ev))
		assert.Empty(t, ev.Attachments, "unbound artifact attachment must be dropped for UAT callers")
	})

	// 3. Token caller keeps a linked AttachmentStore attachment (REST parity)
	// while dropping an unbound artifact ref (kills the payload.Attachments = nil mutant).
	t.Run("token_keeps_linked_store_attachment_and_drops_unbound_artifact", func(t *testing.T) {
		msgID := "msg-att-token-both"
		legacy := AttachmentMeta{
			ID:         "att-legacy-linked",
			Filename:   "legacy.txt",
			MimeType:   "text/plain",
			Size:       6,
			UploadedBy: f.member,
			ProjectID:  f.projA,
			CreatedAt:  time.Now().UTC(),
		}
		require.NoError(t, f.wcs.CreateAttachment(ctx, legacy))
		require.NoError(t, f.wcs.LinkAttachmentToMessage(ctx, msgID, legacy.ID))

		tok := f.mint(t, f.member, hubBoundary(), "inbox:read", "project:read", "agent:read")
		sCtx, sCancel := context.WithCancel(ctx)
		defer sCancel()
		resp, frames, cleanup := startUserMessagesSSE(t, f.srv, sCtx, tok, nil)
		defer cleanup()
		require.Equal(t, http.StatusOK, resp.StatusCode)

		ep.PublishChatMemberMessage(ctx, &store.Message{
			ID:              msgID,
			ProjectID:       f.projA,
			Sender:          "agent:" + f.agentA.Slug,
			SenderID:        f.agentA.ID,
			Recipient:       "thread:att-strip",
			Msg:             "with both",
			Type:            "instruction",
			ConversationID:  groupConv.ID,
			ConversationSeq: 3,
			CreatedAt:       time.Now().UTC(),
		}, []AttachmentRef{
			{ID: legacy.ID, Name: legacy.Filename, MimeType: legacy.MimeType, Size: legacy.Size},
			artifactRef,
		}, nil, []string{f.member})

		fr, ok := waitUserSSEFrame(t, frames, 5*time.Second)
		require.True(t, ok)
		var ev UserMessageEvent
		require.NoError(t, json.Unmarshal([]byte(fr.Data), &ev))
		require.Len(t, ev.Attachments, 1, "token stream must keep the linked AttachmentStore attachment only")
		assert.Equal(t, legacy.ID, ev.Attachments[0].ID)
		assert.Equal(t, legacy.Filename, ev.Attachments[0].Name)
		assert.Equal(t, legacy.MimeType, ev.Attachments[0].MimeType)
	})

	// 4. Visitor caller strips the artifact attachment even when the chat.dm
	// payload arrives directly (not shadowed by user.<id>.message).
	t.Run("visitor_strips_artifact_attachment", func(t *testing.T) {
		visitor := NewVisitorIdentity(visitorID, visitorIssuer, "sub-att-strip", visitorEmail, "Visitor AttStrip")
		sCtx, sCancel := context.WithCancel(ctx)
		defer sCancel()
		resp, frames, cleanup := startUserMessagesSSEWithIdentity(t, f.srv, sCtx, "", visitor)
		defer cleanup()
		require.Equal(t, http.StatusOK, resp.StatusCode)

		chatEvt := userMessageEvent(&store.Message{
			ID:              "msg-att-visitor",
			ProjectID:       f.projA,
			Sender:          "agent:" + f.agentA.Slug,
			SenderID:        f.agentA.ID,
			Recipient:       "user:" + visitorID,
			RecipientID:     visitorID,
			AgentID:         f.agentA.ID,
			Msg:             "with artifact for visitor",
			Type:            "instruction",
			Channel:         "web",
			ThreadID:        visitorDMKey,
			ConversationID:  visitorDMConv.ID,
			ConversationSeq: 1,
			CreatedAt:       time.Now().UTC(),
		}, []AttachmentRef{artifactRef})
		ep.publish("user."+visitorID+".chat.dm", chatEvt)

		fr, ok := waitUserSSEFrame(t, frames, 5*time.Second)
		require.True(t, ok)
		var ev UserMessageEvent
		require.NoError(t, json.Unmarshal([]byte(fr.Data), &ev))
		assert.Empty(t, ev.Attachments, "artifact attachment must be stripped for visitor callers")
	})
}
