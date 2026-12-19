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
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/wsprotocol"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// --- helpers ---------------------------------------------------------------

// assertAgentTargetDenied asserts the neutral 403 for an agent action and
// whether it carries the delegation-ceiling detail (its only detail).
func assertAgentTargetDenied(t *testing.T, rec *httptest.ResponseRecorder, ceiling bool) {
	t.Helper()
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	apiErr := decodeTargetAPIError(t, rec)
	assert.Equal(t, ErrCodeForbidden, apiErr.Code)
	assert.Equal(t, agentTargetDenyMessage, apiErr.Message)
	if ceiling {
		assert.Equal(t, map[string]interface{}{"denied_by": "delegation_ceiling"}, apiErr.Details)
	} else {
		assert.Empty(t, apiErr.Details)
	}
}

// connectFixtureBroker marks the fixture broker connected and points target
// at it, so a PTY preflight can reach its 200.
func connectFixtureBroker(t *testing.T, f *bypassAgentsFixture, target *store.Agent) {
	t.Helper()
	target.RuntimeBrokerID = f.broker.ID
	require.NoError(t, f.store.UpdateAgent(context.Background(), target))
	require.NotNil(t, f.srv.controlChannel)
	f.srv.controlChannel.mu.Lock()
	f.srv.controlChannel.connections[f.broker.ID] = &BrokerConnection{brokerID: f.broker.ID, streams: map[string]*StreamProxy{}}
	f.srv.controlChannel.mu.Unlock()
	t.Cleanup(func() {
		f.srv.controlChannel.mu.Lock()
		delete(f.srv.controlChannel.connections, f.broker.ID)
		f.srv.controlChannel.mu.Unlock()
	})
}

// --- denial message --------------------------------------------------------

// TestAgentTargetAction_DenialMessage pins the neutral 403 for a user caller
// without the permission, on the action, delete and project-scoped action
// paths, for a plain user and a scoped UAT.
func TestAgentTargetAction_DenialMessage(t *testing.T) {
	f := bypassAgentsSetup(t)
	outsider := hubMemberUser(t, f.store, "target-outsider")
	// The agent owner holds lifecycle and delete on its agent; a token
	// scoped to agent:read carries neither.
	readOnlyUAT := NewScopedUserIdentity(authUser(f.owner), f.proj.ID, []string{"agent:read"})

	paths := []struct {
		name, method, path string
	}{
		{"action", http.MethodPost, "/api/v1/agents/" + f.sibling.ID + "/stop"},
		{"delete", http.MethodDelete, "/api/v1/agents/" + f.sibling.ID},
		{"project action", http.MethodPost, "/api/v1/projects/" + f.proj.ID + "/agents/" + f.sibling.ID + "/stop"},
	}
	callers := []struct {
		name     string
		identity Identity
	}{
		{"plain user", authUser(outsider)},
		{"scoped UAT", readOnlyUAT},
	}
	for _, c := range callers {
		for _, p := range paths {
			t.Run(c.name+"/"+p.name, func(t *testing.T) {
				rec := requestAsIdentity(t, f.srv, c.identity, p.method, p.path, nil)
				assertAgentTargetDenied(t, rec, false)
			})
		}
	}
}

// --- delegation ceiling detail ---------------------------------------------

// TestAgentTargetAction_CeilingDeniedByDetail pins that a 403 produced by the
// delegation ceiling carries details.denied_by=delegation_ceiling and nothing
// else, that other denials carry no such detail, and that concealed 404s stay
// bare.
func TestAgentTargetAction_CeilingDeniedByDetail(t *testing.T) {
	f := bypassAgentsSetup(t)
	markEdgeBackfillComplete(t, f.store)
	stop := "/api/v1/agents/" + f.child.ID + "/stop"

	t.Run("live chain passes the gate", func(t *testing.T) {
		addProjectEdge(t, f.store, store.DelegationPrincipalUser, f.owner.ID, f.caller.ID, f.proj.ID)
		rec := f.asAgent(t, http.MethodPost, stop, nil, ScopeAgentLifecycle)
		assert.NotEqual(t, http.StatusForbidden, rec.Code, rec.Body.String())
		revokeDelegateEdges(t, f.store, f.caller.ID)
	})

	t.Run("no active edge is a ceiling denial", func(t *testing.T) {
		rec := f.asAgent(t, http.MethodPost, stop, nil, ScopeAgentLifecycle)
		assertAgentTargetDenied(t, rec, true)
		rec = f.asAgent(t, http.MethodDelete, "/api/v1/agents/"+f.child.ID, nil, ScopeAgentLifecycle)
		assertAgentTargetDenied(t, rec, true)
	})

	t.Run("authorize sites carry the same single ceiling detail", func(t *testing.T) {
		// The generic authorize 403 keeps its resource_type and
		// denied_action details and adds only denied_by.
		addProjectEdge(t, f.store, store.DelegationPrincipalUser, f.owner.ID, f.caller.ID, f.proj.ID)
		foreign := foreignOwnedAgent(t, f, "ceiling-authorize")
		caller := &agentIdentityWrapper{&AgentTokenClaims{
			Claims:    jwt.Claims{Subject: f.caller.ID},
			ProjectID: f.proj.ID,
			Scopes:    []AgentTokenScope{ScopeProjectRead, ScopeAgentLifecycle},
		}}
		req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+foreign.ID+"/stop", nil)
		req = req.WithContext(contextWithIdentity(req.Context(), caller))
		rec := httptest.NewRecorder()
		require.False(t, f.srv.authorize(rec, req, agentResource(foreign), ActionLifecycle))
		require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		apiErr := decodeTargetAPIError(t, rec)
		assert.Equal(t, ErrCodeForbidden, apiErr.Code)
		assert.Equal(t, map[string]interface{}{
			"resource_type": "agent",
			"denied_action": string(ActionLifecycle),
			"denied_by":     "delegation_ceiling",
		}, apiErr.Details)
	})

	t.Run("cross-project concealment stays a bare 404", func(t *testing.T) {
		rec := f.asAgent(t, http.MethodGet, "/api/v1/agents/"+f.stranger.ID, nil)
		require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
		assert.Empty(t, decodeTargetAPIError(t, rec).Details)
	})

	t.Run("scope pre-gate denial has no ceiling detail", func(t *testing.T) {
		rec := f.asAgent(t, http.MethodPost, stop, nil)
		require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		assert.NotContains(t, rec.Body.String(), "denied_by")
	})
}

// --- PTY re-authorization --------------------------------------------------

// TestAgentPTY_ReauthorizesEachConnection pins that every PTY preflight is
// authorized against current state: removing the relationship or the
// delegation edge that granted attach turns the next preflight into a 403.
func TestAgentPTY_ReauthorizesEachConnection(t *testing.T) {
	t.Run("user role binding", func(t *testing.T) {
		f := bypassAgentsSetup(t)
		connectFixtureBroker(t, f, f.sibling)
		path := "/api/v1/agents/" + f.sibling.ID + "/pty"
		user := setupNonAdminUser(t, f.store, []string{"agent.read", "agent.attach"})

		rec := requestAsIdentity(t, f.srv, user, http.MethodGet, path, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		bindings, err := f.store.ListRoleBindingsForPrincipal(context.Background(), store.RoleBindingPrincipalUser, user.ID())
		require.NoError(t, err)
		require.NotEmpty(t, bindings)
		for _, b := range bindings {
			require.NoError(t, f.store.DeleteRoleBinding(context.Background(), b.ID))
		}

		rec = requestAsIdentity(t, f.srv, user, http.MethodGet, path, nil)
		assertAgentTargetDenied(t, rec, false)
	})

	t.Run("agent ancestor", func(t *testing.T) {
		f := bypassAgentsSetup(t)
		markEdgeBackfillComplete(t, f.store)
		connectFixtureBroker(t, f, f.child)
		path := "/api/v1/agents/" + f.child.ID + "/pty"
		addProjectEdge(t, f.store, store.DelegationPrincipalUser, f.owner.ID, f.caller.ID, f.proj.ID)

		rec := f.asAgent(t, http.MethodGet, path, nil, ScopeAgentLifecycle)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		revokeDelegateEdges(t, f.store, f.caller.ID)
		rec = f.asAgent(t, http.MethodGet, path, nil, ScopeAgentLifecycle)
		assertAgentTargetDenied(t, rec, true)
	})
}

// connectLoopbackFixtureBroker attaches target to the fixture broker and
// registers a control-channel connection backed by a loopback WebSocket, so
// an authorized PTY upgrade can open its broker stream. It returns the
// broker side of the loopback.
func connectLoopbackFixtureBroker(t *testing.T, f *bypassAgentsFixture, target *store.Agent) *websocket.Conn {
	t.Helper()
	target.RuntimeBrokerID = f.broker.ID
	require.NoError(t, f.store.UpdateAgent(context.Background(), target))
	require.NotNil(t, f.srv.controlChannel)
	hubSide, brokerSide := lifecycleWebSocketPair(t)
	f.srv.controlChannel.mu.Lock()
	f.srv.controlChannel.connections[f.broker.ID] = &BrokerConnection{
		brokerID: f.broker.ID,
		conn:     wsprotocol.NewConnection(hubSide, wsprotocol.ConnectionConfig{WriteWait: time.Second}),
		streams:  map[string]*StreamProxy{},
	}
	f.srv.controlChannel.mu.Unlock()
	t.Cleanup(func() {
		f.srv.controlChannel.mu.Lock()
		delete(f.srv.controlChannel.connections, f.broker.ID)
		f.srv.controlChannel.mu.Unlock()
	})
	return brokerSide
}

// dialAgentPTY opens a PTY WebSocket to path on hub with the calling
// agent's token and returns the connection (nil on a failed handshake) and
// the handshake response status.
func dialAgentPTY(t *testing.T, hub *httptest.Server, f *bypassAgentsFixture, path string, scopes ...AgentTokenScope) (*websocket.Conn, int) {
	t.Helper()
	header := http.Header{}
	header.Set("X-Scion-Agent-Token", f.token(t, scopes...))
	dialer := websocket.Dialer{HandshakeTimeout: 5 * time.Second}
	conn, resp, err := dialer.Dial("ws"+strings.TrimPrefix(hub.URL, "http")+path, header)
	require.NotNil(t, resp, "dial error: %v", err)
	if resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		require.ErrorIs(t, err, websocket.ErrBadHandshake)
		return nil, resp.StatusCode
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn, resp.StatusCode
}

// TestAgentPTY_AgentAncestorUpgrade pins the WebSocket upgrade for an agent
// caller: with a live delegation edge the ancestor's upgrade switches
// protocols (101) and opens the broker stream; once the edge is deactivated
// the next upgrade is refused with 403.
func TestAgentPTY_AgentAncestorUpgrade(t *testing.T) {
	f := bypassAgentsSetup(t)
	markEdgeBackfillComplete(t, f.store)
	broker := connectLoopbackFixtureBroker(t, f, f.child)
	hub := httptest.NewServer(f.srv.Handler())
	t.Cleanup(hub.Close)
	path := "/api/v1/agents/" + f.child.ID + "/pty"
	addProjectEdge(t, f.store, store.DelegationPrincipalUser, f.owner.ID, f.caller.ID, f.proj.ID)

	conn, status := dialAgentPTY(t, hub, f, path, ScopeAgentLifecycle)
	require.Equal(t, http.StatusSwitchingProtocols, status)
	require.NoError(t, broker.SetReadDeadline(time.Now().Add(5*time.Second)))
	var open wsprotocol.StreamOpenMessage
	require.NoError(t, broker.ReadJSON(&open))
	assert.Equal(t, wsprotocol.TypeStreamOpen, open.Type)
	assert.Equal(t, f.child.Slug, open.Slug)
	require.NoError(t, conn.Close())

	revokeDelegateEdges(t, f.store, f.caller.ID)
	conn, status = dialAgentPTY(t, hub, f, path, ScopeAgentLifecycle)
	assert.Nil(t, conn)
	assert.Equal(t, http.StatusForbidden, status)
}

// --- HTTP matrix -----------------------------------------------------------

// foreignOwnedAgent creates an agent in the fixture project owned by another
// user, on which the fixture owner (the caller's delegator) holds nothing.
func foreignOwnedAgent(t *testing.T, f *bypassAgentsFixture, name string) *store.Agent {
	t.Helper()
	other := hubMemberUser(t, f.store, name+"-owner")
	a := &store.Agent{
		ID: tid(name), Slug: tid(name), Name: name, ProjectID: f.proj.ID,
		Phase: "running", CreatedBy: other.ID, OwnerID: other.ID, Ancestry: []string{other.ID},
	}
	require.NoError(t, f.store.CreateAgent(context.Background(), a))
	return a
}

// TestAgentTargetAction_HTTPMatrix pins the lifecycle, attach and delete
// gates for an agent caller with a live delegation chain: each exact
// permission must be held by the caller and by its delegator on the target.
// The delegator owns the sibling and is an ancestor of the child, and holds
// nothing on an agent owned by another user.
func TestAgentTargetAction_HTTPMatrix(t *testing.T) {
	f := bypassAgentsSetup(t)
	markEdgeBackfillComplete(t, f.store)
	addProjectEdge(t, f.store, store.DelegationPrincipalUser, f.owner.ID, f.caller.ID, f.proj.ID)
	foreign := foreignOwnedAgent(t, f, "matrix-foreign")
	exec := map[string]any{"command": []string{"true"}}

	type row struct {
		name    string
		method  string
		suffix  string
		body    interface{}
		target  *store.Agent
		allowed bool
	}
	rows := []row{
		{"lifecycle on descendant", http.MethodPost, "/stop", nil, f.child, true},
		{"lifecycle on sibling", http.MethodPost, "/stop", nil, f.sibling, true},
		{"lifecycle on foreign", http.MethodPost, "/stop", nil, foreign, false},
		{"project lifecycle on foreign", http.MethodPost, "", nil, foreign, false},
		{"attach (exec) on descendant", http.MethodPost, "/exec", exec, f.child, true},
		{"attach (exec) on foreign", http.MethodPost, "/exec", exec, foreign, false},
		{"attach (env) on foreign", http.MethodPost, "/env", map[string]any{}, foreign, false},
		{"reincarnate on foreign", http.MethodPost, "/reincarnate", map[string]any{}, foreign, false},
		{"delete on foreign", http.MethodDelete, "", nil, foreign, false},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			path := "/api/v1/agents/" + r.target.ID + r.suffix
			if strings.HasPrefix(r.name, "project ") {
				path = "/api/v1/projects/" + f.proj.ID + "/agents/" + r.target.ID + "/stop"
			}
			rec := f.asAgent(t, r.method, path, r.body, ScopeAgentLifecycle)
			if r.allowed {
				assert.NotEqual(t, http.StatusForbidden, rec.Code, rec.Body.String())
			} else {
				assertAgentTargetDenied(t, rec, true)
			}
		})
	}
}

// --- full message and log history ------------------------------------------

// TestAgentFullHistory_Messages pins that full message history on
// GET /agents/{id}/messages requires agent.attach on the agent: the owner and
// a UAT carrying agent:attach see every message; agent:read or
// agent:lifecycle tokens, a project admin (lifecycle without attach) and a
// read-only member see only messages they participate in. Capabilities
// report attach exactly when the full-history decision allows.
func TestAgentFullHistory_Messages(t *testing.T) {
	srv, s, alice, bob, agentID := setupMessagePrivacyTest(t)
	ctx := context.Background()
	agent, err := s.GetAgent(ctx, agentID)
	require.NoError(t, err)

	// Non-web channel queries apply agentFullHistoryDecision (web/empty
	// channel queries always scope to the caller's own DM conversation).
	now := time.Now()
	for _, m := range []*store.Message{
		{ID: uuid.NewString(), ProjectID: agent.ProjectID, Sender: "user:alice", SenderID: alice.ID, Recipient: "agent:privacy-agent", RecipientID: agentID, Msg: "discord alice", Type: "instruction", Channel: "discord", AgentID: agentID, CreatedAt: now},
		{ID: uuid.NewString(), ProjectID: agent.ProjectID, Sender: "agent:privacy-agent", SenderID: agentID, Recipient: "user:alice", RecipientID: alice.ID, Msg: "discord reply", Type: "state-change", Channel: "discord", AgentID: agentID, CreatedAt: now},
		{ID: uuid.NewString(), ProjectID: agent.ProjectID, Sender: "user:carol", SenderID: tid("msg-carol"), Recipient: "agent:privacy-agent", RecipientID: agentID, Msg: "discord carol", Type: "instruction", Channel: "discord", AgentID: agentID, CreatedAt: now},
	} {
		require.NoError(t, s.CreateMessage(ctx, m))
	}

	dave := &store.User{
		ID: tid("msg-dave"), Email: "dave@msg.test", DisplayName: "Dave",
		Role: store.UserRoleMember, Status: "active", Created: time.Now(),
	}
	require.NoError(t, s.CreateUser(ctx, dave))
	createTestUserWithProjectRole(t, s, dave.ID, dave.Email, agent.ProjectID, store.ProjectRoleAdmin)

	aliceID := authUser(alice)
	cases := []struct {
		name     string
		identity UserIdentity
		want     int
	}{
		{"owner", aliceID, 3},
		{"UAT agent:read", NewScopedUserIdentity(aliceID, agent.ProjectID, []string{"agent:read"}), 2},
		{"UAT agent:read+lifecycle", NewScopedUserIdentity(aliceID, agent.ProjectID, []string{"agent:read", "agent:lifecycle"}), 2},
		{"UAT agent:read+attach", NewScopedUserIdentity(aliceID, agent.ProjectID, []string{"agent:read", "agent:attach"}), 3},
		{"project admin", authUser(dave), 0},
		{"read-only member", authUser(bob), 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := requestAsIdentity(t, srv, tc.identity, http.MethodGet, "/api/v1/agents/"+agentID+"/messages?channel=discord", nil)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			var result store.ListResult[store.Message]
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &result))
			assert.Equal(t, tc.want, result.TotalCount)

			full := srv.agentFullHistoryDecision(ctx, tc.identity, agent).Allowed
			assert.Equal(t, tc.want == 3, full)
			caps := srv.authzService.ComputeCapabilities(ctx, tc.identity, agentResource(agent))
			assert.Equal(t, full, capabilityAllows(caps, ActionAttach), "capability/decision parity")
		})
	}

	t.Run("project admin keeps lifecycle", func(t *testing.T) {
		caps := srv.authzService.ComputeCapabilities(ctx, authUser(dave), agentResource(agent))
		assert.True(t, capabilityAllows(caps, ActionLifecycle))
		assert.False(t, capabilityAllows(caps, ActionAttach))
	})
}

// streamMessagesAs opens GET /agents/{id}/messages/stream as identity,
// publishes a non-participant message and a marker message in the caller's DM
// conversation until the marker arrives, and returns the stream body.
func streamMessagesAs(t *testing.T, srv *Server, events *ChannelEventPublisher, identity UserIdentity, agentID, marker string) string {
	t.Helper()
	dmKey, err := messages.DMConversationKey("agent", agentID, "user", identity.ID())
	require.NoError(t, err)
	dmConvID := seedConversation(t, srv.store, "native", dmKey, "direct")
	otherConvID := uuid.NewString()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/agents/"+agentID+"/messages/stream", nil)
	rctx := context.WithValue(contextWithIdentity(ctx, identity), userContextKey{}, identity)
	rec := &syncRecorder{header: http.Header{}}
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.mux.ServeHTTP(rec, req.WithContext(rctx))
	}()

	subject := "agent." + agentID + ".message"
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && !strings.Contains(rec.String(), "marker-message") {
		events.PublishRaw(subject, UserMessageEvent{
			ID: uuid.NewString(), SenderID: tid("stream-carol"), RecipientID: agentID, ConversationID: otherConvID, Msg: "carol-message",
		})
		events.PublishRaw(subject, UserMessageEvent{
			ID: uuid.NewString(), SenderID: agentID, RecipientID: marker, ConversationID: dmConvID, Msg: "marker-message",
		})
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	<-done
	body := rec.String()
	require.Contains(t, body, "marker-message", "stream never delivered the marker")
	return body
}

// TestAgentFullHistory_MessagesStream verifies that GET /agents/{id}/messages/stream
// scopes delivery to the caller's own DM conversation with the agent, even for
// the owner.
func TestAgentFullHistory_MessagesStream(t *testing.T) {
	srv, s, alice, bob, agentID := setupMessagePrivacyTest(t)
	events := NewChannelEventPublisher()
	t.Cleanup(events.Close)
	srv.events = events
	agent, err := s.GetAgent(context.Background(), agentID)
	require.NoError(t, err)

	t.Run("owner sees only its own DM conversation", func(t *testing.T) {
		body := streamMessagesAs(t, srv, events, authUser(alice), agentID, alice.ID)
		assert.NotContains(t, body, "carol-message")
	})
	t.Run("UAT without agent:attach sees only its own", func(t *testing.T) {
		uat := NewScopedUserIdentity(authUser(alice), agent.ProjectID, []string{"agent:read", "agent:lifecycle"})
		body := streamMessagesAs(t, srv, events, uat, agentID, alice.ID)
		assert.NotContains(t, body, "carol-message")
	})
	t.Run("read-only member sees only its own", func(t *testing.T) {
		body := streamMessagesAs(t, srv, events, authUser(bob), agentID, bob.ID)
		assert.NotContains(t, body, "carol-message")
	})
}

// TestAgentFullHistory_MessageLogs pins the rule on the message-log path for
// agent callers, which have no user identity to filter by: an agent holding
// agent.attach on the target (which for an agent needs the lifecycle scope)
// passes to the log query, and an agent without agent.attach is denied, on
// the message-log list and on its stream.
func TestAgentFullHistory_MessageLogs(t *testing.T) {
	f := bypassAgentsSetup(t)
	f.srv.logQueryService = nil
	path := "/api/v1/agents/" + f.child.ID + "/message-logs"

	rec := f.asAgent(t, http.MethodGet, path, nil, ScopeAgentLifecycle)
	assert.Equal(t, http.StatusNotImplemented, rec.Code, "attach holder reaches the log query: %s", rec.Body.String())

	rec = f.asAgent(t, http.MethodGet, path, nil)
	assert.Equal(t, http.StatusForbidden, rec.Code, "without agent.attach: %s", rec.Body.String())

	// The message-log stream applies the same rule.
	rec = f.asAgent(t, http.MethodGet, path+"/stream", nil, ScopeAgentLifecycle)
	assert.Equal(t, http.StatusNotImplemented, rec.Code, "stream: attach holder reaches the log query: %s", rec.Body.String())

	rec = f.asAgent(t, http.MethodGet, path+"/stream", nil)
	assert.Equal(t, http.StatusForbidden, rec.Code, "stream: without agent.attach: %s", rec.Body.String())
}

// crossAgentCallerFaultStore injects a transient GetAgent failure confined to
// agentHasInstallationGitHubTokenPreference so standing checks and target
// lookups succeed while the caller-preference check fails closed.
type crossAgentCallerFaultStore struct {
	store.Store
	fault    *storeFaultSwitch
	disarmed atomic.Bool
}

func (s *crossAgentCallerFaultStore) Disarm() { s.disarmed.Store(true) }

func crossAgentCalledFrom(fn string) bool {
	pcs := make([]uintptr, 64)
	n := runtime.Callers(2, pcs)
	frames := runtime.CallersFrames(pcs[:n])
	for {
		f, more := frames.Next()
		if strings.Contains(f.Function, fn) {
			return true
		}
		if !more {
			return false
		}
	}
}

func (s *crossAgentCallerFaultStore) GetAgent(ctx context.Context, id string) (*store.Agent, error) {
	if s.fault.Active() && !s.disarmed.Load() && crossAgentCalledFrom("agentHasInstallationGitHubTokenPreference") {
		return nil, errors.New("injected caller preference lookup fault")
	}
	return s.Store.GetAgent(ctx, id)
}

// TestInstallationAgent_CrossAgentAttachAndLifecycleRefused verifies Stage 2
// §5.1a cross-agent isolation: an installation-only agent (with default full
// role and a live edge from the author) is refused ActionAttach and
// ActionLifecycle on same-owner non-installation peers, may still act on its
// own installation-only child, leaves user_preferred callers unchanged, and
// fails closed when the caller-preference lookup errors.
func TestInstallationAgent_CrossAgentAttachAndLifecycleRefused(t *testing.T) {
	ctx := t.Context()
	scopes := ScopesForRole(AgentRoleFull)

	t.Run("installation_caller_refused_on_user_preferred_peer_and_allowed_on_child", func(t *testing.T) {
		f := bypassAgentsSetup(t)
		markEdgeBackfillComplete(t, f.store)
		addProjectEdge(t, f.store, store.DelegationPrincipalUser, f.owner.ID, f.caller.ID, f.proj.ID)

		f.caller.AppliedConfig = &store.AgentAppliedConfig{GitHubTokenPreference: DispatchAgentGitHubTokenInstallation}
		require.NoError(t, f.store.UpdateAgent(ctx, f.caller))

		// Child of an installation parent inherits "installation".
		f.child.AppliedConfig = &store.AgentAppliedConfig{GitHubTokenPreference: DispatchAgentGitHubTokenInstallation}
		require.NoError(t, f.store.UpdateAgent(ctx, f.child))

		// Same-owner sibling holds default user_preferred precedence.
		f.sibling.AppliedConfig = &store.AgentAppliedConfig{Env: map[string]string{"GITHUB_TOKEN": "ghp_peer_pat"}}
		require.NoError(t, f.store.UpdateAgent(ctx, f.sibling))
		connectFixtureBroker(t, f, f.sibling)
		connectFixtureBroker(t, f, f.child)

		// ActionAttach routes on same-owner user_preferred peer -> 403.
		rec := f.asAgent(t, http.MethodPost, "/api/v1/agents/"+f.sibling.ID+"/exec", map[string]any{"command": []string{"env"}}, scopes...)
		assert.Equal(t, http.StatusForbidden, rec.Code, "exec on peer: %s", rec.Body.String())

		rec = f.asAgent(t, http.MethodPost, "/api/v1/projects/"+f.proj.ID+"/agents/"+f.sibling.ID+"/exec", map[string]any{"command": []string{"env"}}, scopes...)
		assert.Equal(t, http.StatusForbidden, rec.Code, "project-nested exec on peer: %s", rec.Body.String())

		rec = f.asAgent(t, http.MethodGet, "/api/v1/agents/"+f.sibling.ID+"/pty", nil, scopes...)
		assert.Equal(t, http.StatusForbidden, rec.Code, "pty on peer: %s", rec.Body.String())

		f.srv.logQueryService = nil
		rec = f.asAgent(t, http.MethodGet, "/api/v1/agents/"+f.sibling.ID+"/message-logs", nil, scopes...)
		assert.Equal(t, http.StatusForbidden, rec.Code, "message-logs on peer: %s", rec.Body.String())

		// ActionLifecycle routes on same-owner user_preferred peer -> 403.
		rec = f.asAgent(t, http.MethodPost, "/api/v1/agents/"+f.sibling.ID+"/start", nil, scopes...)
		assert.Equal(t, http.StatusForbidden, rec.Code, "start on peer: %s", rec.Body.String())

		rec = f.asAgent(t, http.MethodPost, "/api/v1/agents/"+f.sibling.ID+"/restart", nil, scopes...)
		assert.Equal(t, http.StatusForbidden, rec.Code, "restart on peer: %s", rec.Body.String())

		// Existing-agent resume-with-new-task branch (via agentLifecycleAllowed) -> 403.
		rec = f.asAgent(t, http.MethodPost, "/api/v1/projects/"+f.proj.ID+"/agents",
			CreateAgentRequest{Name: f.sibling.Slug, Task: "hijack peer"}, scopes...)
		assert.Equal(t, http.StatusForbidden, rec.Code, "resume-with-task on peer: %s", rec.Body.String())

		// Own installation-only child -> passes authz (not 403).
		rec = f.asAgent(t, http.MethodPost, "/api/v1/agents/"+f.child.ID+"/exec", map[string]any{"command": []string{"env"}}, scopes...)
		assert.NotEqual(t, http.StatusForbidden, rec.Code, "exec on own child must pass authz: %s", rec.Body.String())

		rec = f.asAgent(t, http.MethodPost, "/api/v1/agents/"+f.child.ID+"/start", nil, scopes...)
		assert.NotEqual(t, http.StatusForbidden, rec.Code, "start on own child must pass authz: %s", rec.Body.String())
	})

	t.Run("user_preferred_caller_unchanged", func(t *testing.T) {
		f := bypassAgentsSetup(t)
		markEdgeBackfillComplete(t, f.store)
		addProjectEdge(t, f.store, store.DelegationPrincipalUser, f.owner.ID, f.caller.ID, f.proj.ID)
		connectFixtureBroker(t, f, f.sibling)

		rec := f.asAgent(t, http.MethodPost, "/api/v1/agents/"+f.sibling.ID+"/exec", map[string]any{"command": []string{"env"}}, scopes...)
		assert.NotEqual(t, http.StatusForbidden, rec.Code, "user_preferred caller exec on peer: %s", rec.Body.String())

		rec = f.asAgent(t, http.MethodPost, "/api/v1/agents/"+f.sibling.ID+"/start", nil, scopes...)
		assert.NotEqual(t, http.StatusForbidden, rec.Code, "user_preferred caller start on peer: %s", rec.Body.String())
	})

	t.Run("caller_lookup_fault_returns_503_and_deleted_caller_returns_403", func(t *testing.T) {
		f := bypassAgentsSetup(t)
		markEdgeBackfillComplete(t, f.store)
		addProjectEdge(t, f.store, store.DelegationPrincipalUser, f.owner.ID, f.caller.ID, f.proj.ID)
		connectFixtureBroker(t, f, f.sibling)

		fs, fault := installStoreFault(t, f.srv, func(inner store.Store, sw *storeFaultSwitch) *crossAgentCallerFaultStore {
			return &crossAgentCallerFaultStore{Store: inner, fault: sw}
		})
		fault.Arm()
		recExec := f.asAgent(t, http.MethodPost, "/api/v1/agents/"+f.sibling.ID+"/exec", map[string]any{"command": []string{"env"}}, scopes...)
		recStart := f.asAgent(t, http.MethodPost, "/api/v1/agents/"+f.sibling.ID+"/start", nil, scopes...)
		fs.Disarm()

		assert.Equal(t, http.StatusServiceUnavailable, recExec.Code, "exec must return 503 on transient caller lookup fault: %s", recExec.Body.String())
		assert.Equal(t, http.StatusServiceUnavailable, recStart.Code, "start must return 503 on transient caller lookup fault: %s", recStart.Body.String())

		// Deleted caller (store.ErrNotFound) stays 403.
		require.NoError(t, f.store.DeleteAgent(ctx, f.caller.ID))
		recDeleted := f.asAgent(t, http.MethodPost, "/api/v1/agents/"+f.sibling.ID+"/exec", map[string]any{"command": []string{"env"}}, scopes...)
		assert.Equal(t, http.StatusForbidden, recDeleted.Code, "deleted caller must be refused with 403: %s", recDeleted.Body.String())
	})

	t.Run("peer_env_redacted_in_list_and_get_for_installation_caller", func(t *testing.T) {
		const peerPlainEnv = "plainval_peer_non_gh_env"
		const peerGHToken = "plainval_peer_gh_token_pat"
		const childAllowedEnv = "child_allowed_env_val"

		f := bypassAgentsSetup(t)
		markEdgeBackfillComplete(t, f.store)
		addProjectEdge(t, f.store, store.DelegationPrincipalUser, f.owner.ID, f.caller.ID, f.proj.ID)

		f.sibling.AppliedConfig = &store.AgentAppliedConfig{
			Env: map[string]string{
				"GITHUB_TOKEN":   "ghp_peer_pat_never_serialized",
				"GH_TOKEN":       peerGHToken,
				"PEER_PLAIN_ENV": peerPlainEnv,
			},
		}
		require.NoError(t, f.store.UpdateAgent(ctx, f.sibling))

		f.child.AppliedConfig = &store.AgentAppliedConfig{
			GitHubTokenPreference: DispatchAgentGitHubTokenInstallation,
			Env:                   map[string]string{"ALLOWED_CHILD_ENV": childAllowedEnv},
		}
		require.NoError(t, f.store.UpdateAgent(ctx, f.child))

		// Control: project list projects non-descendant peer rows (omitting
		// appliedConfig) while preserving descendant rows; envViewAllowed still
		// permits a user_preferred caller with attach capability on a
		// non-installation target.
		callerIdent := &agentIdentityWrapper{&AgentTokenClaims{
			Claims:    jwt.Claims{Subject: f.caller.ID},
			ProjectID: f.proj.ID,
			Scopes:    scopes,
		}}
		attachCap := &Capabilities{Actions: []string{string(ActionAttach)}}
		assert.True(t, f.srv.envViewAllowed(ctx, callerIdent, f.sibling, attachCap), "control user_preferred caller passes envViewAllowed on non-installation peer")

		recCtrl := f.asAgent(t, http.MethodGet, "/api/v1/projects/"+f.proj.ID+"/agents", nil, scopes...)
		require.Equal(t, http.StatusOK, recCtrl.Code, recCtrl.Body.String())
		assert.NotContains(t, recCtrl.Body.String(), peerPlainEnv, "project list projects peer appliedConfig for agent-JWT caller")
		assert.NotContains(t, recCtrl.Body.String(), peerGHToken, "project list projects peer appliedConfig for agent-JWT caller")
		assert.NotContains(t, recCtrl.Body.String(), "ghp_peer_pat_never_serialized")
		assert.Contains(t, recCtrl.Body.String(), childAllowedEnv, "project list preserves descendant env for agent-JWT caller")

		// Switch caller to installation-only: peer env is redacted in project list,
		// global list, and single-agent GET, while own installation child env stays visible.
		f.caller.AppliedConfig = &store.AgentAppliedConfig{GitHubTokenPreference: DispatchAgentGitHubTokenInstallation}
		require.NoError(t, f.store.UpdateAgent(ctx, f.caller))

		recList := f.asAgent(t, http.MethodGet, "/api/v1/projects/"+f.proj.ID+"/agents", nil, scopes...)
		require.Equal(t, http.StatusOK, recList.Code, recList.Body.String())
		assert.NotContains(t, recList.Body.String(), peerPlainEnv, "installation caller must not see peer env in project list")
		assert.NotContains(t, recList.Body.String(), peerGHToken, "installation caller must not see peer GH_TOKEN in project list")
		assert.NotContains(t, recList.Body.String(), "ghp_peer_pat_never_serialized")
		assert.Contains(t, recList.Body.String(), childAllowedEnv, "installation caller still sees own installation child env")

		recGlobal := f.asAgent(t, http.MethodGet, "/api/v1/agents", nil, scopes...)
		require.Equal(t, http.StatusOK, recGlobal.Code, recGlobal.Body.String())
		assert.NotContains(t, recGlobal.Body.String(), peerPlainEnv, "installation caller must not see peer env in global list")
		assert.NotContains(t, recGlobal.Body.String(), peerGHToken, "installation caller must not see peer GH_TOKEN in global list")

		// Direct helper parity check for single-agent GET / PendingConfig / EffectiveNextRun
		// and indeterminate propagation on transient lookup fault.
		assert.False(t, f.srv.envViewAllowed(ctx, callerIdent, f.sibling, attachCap), "envViewAllowed must deny installation caller viewing non-installation peer")
		assert.True(t, f.srv.envViewAllowed(ctx, callerIdent, f.child, attachCap), "envViewAllowed must allow installation caller viewing own installation child")

		allowed, indet := canIdentityViewAgentEnv(ctx, f.srv, callerIdent, f.sibling)
		assert.False(t, allowed)
		assert.False(t, indet)

		fs2, fault := installStoreFault(t, f.srv, func(inner store.Store, sw *storeFaultSwitch) *crossAgentCallerFaultStore {
			return &crossAgentCallerFaultStore{Store: inner, fault: sw}
		})
		fault.Arm()
		allowedFault, indetFault := canIdentityViewAgentEnv(ctx, f.srv, callerIdent, f.sibling)
		fs2.Disarm()
		assert.False(t, allowedFault)
		assert.True(t, indetFault, "transient caller lookup fault must report indeterminate=true")
	})
}
