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

			var bearer string
			var sessUser *store.User
			if mode == "hub_uat" {
				bearer = f.mint(t, f.member, hubBoundary(), "inbox:read")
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
				ConversationID:  "conv-proj-b",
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
				ConversationID:  "conv-proj-a",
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
