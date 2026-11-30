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

package mcpserver_test

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/mcpserver"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type inboxFixture struct {
	hubSrv        *hub.Server
	st            store.Store
	ops           *hub.OperationalSettings
	user          *store.User
	projID        string
	agent1        *store.Agent
	agent2        *store.Agent
	userHubClient hubclient.Client
	agent1Client  hubclient.Client
	agent2Client  hubclient.Client
	fullUAT       *hubclient.CreateTokenResponse
	mcpSrv        *mcpserver.Server
	endpoint      string
	stopMCP       func()
}

func setupInboxFixture(t *testing.T, mode mcpMode, streamWait time.Duration) *inboxFixture {
	t.Helper()
	ctx := context.Background()
	hubSrv, st, ops := newIntegrationHub(t)
	ep := hub.NewChannelEventPublisher()
	t.Cleanup(ep.Close)
	hubSrv.SetEventPublisher(ep)
	setMCPServerExperiment(t, ctx, st, ops, true)

	user := &store.User{
		ID:          uuid.NewString(),
		Email:       "inbox-alice@example.com",
		DisplayName: "Alice Inbox",
		Role:        store.UserRoleMember,
		Status:      "active",
	}
	if err := st.CreateUser(ctx, user); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	hubMemberRole, err := st.GetRoleDefinitionByName(ctx, "hub-member", store.RoleScopeSystem)
	if err != nil {
		t.Fatalf("GetRoleDefinitionByName(hub-member): %v", err)
	}
	if _, err := st.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               uuid.NewString(),
		PrincipalType:    "user",
		PrincipalID:      user.ID,
		RoleDefinitionID: hubMemberRole.ID,
		ScopeType:        store.RoleScopeSystem,
		CreatedBy:        user.ID,
	}); err != nil {
		t.Fatalf("CreateRoleBinding: %v", err)
	}

	inProcClient := func(opt hubclient.Option) hubclient.Client {
		hc := &http.Client{Transport: &mcpserver.InProcessTransport{Handler: hubSrv.Handler()}}
		cl, err := hubclient.New("http://in-process",
			hubclient.WithHTTPClient(hc),
			opt,
			hubclient.WithTransportAuth(nil, 0),
		)
		if err != nil {
			t.Fatalf("hubclient.New: %v", err)
		}
		return cl
	}

	userJWT, _, err := hubSrv.GetUserTokenService().MintAccessToken(hub.UserTokenSubject{
		UserID: user.ID, Email: user.Email, DisplayName: user.DisplayName, Role: user.Role, ClientType: hub.ClientTypeCLI,
	})
	if err != nil {
		t.Fatalf("MintAccessToken: %v", err)
	}
	userHubClient := inProcClient(hubclient.WithBearerToken(userJWT))

	proj, err := userHubClient.Projects().Create(ctx, &hubclient.CreateProjectRequest{
		Name: "Inbox Test Project",
		Slug: "inbox-test-" + uuid.NewString()[:8],
	})
	if err != nil {
		t.Fatalf("Projects.Create: %v", err)
	}

	makeAgent := func(slug string) (*store.Agent, hubclient.Client) {
		ag := &store.Agent{
			ID:              uuid.NewString(),
			Slug:            slug,
			Name:            slug,
			ProjectID:       proj.ID,
			OwnerID:         user.ID,
			CreatedBy:       user.ID,
			RuntimeBrokerID: uuid.NewString(),
			Phase:           "running",
			MessageMode:     "project",
			RunID:           "run-" + slug,
		}
		if err := st.CreateAgent(ctx, ag); err != nil {
			t.Fatalf("CreateAgent(%s): %v", slug, err)
		}
		tok, cred, err := hubSrv.SignAgentToken(hub.AgentTokenGrant{
			AgentID:   ag.ID,
			ProjectID: proj.ID,
			Ancestry:  []string{user.ID},
			Scopes:    []hub.AgentTokenScope{hub.ScopeAgentStatusUpdate, hub.ScopeProjectRead},
		}, ag.RunID)
		if err != nil {
			t.Fatalf("SignAgentToken(%s): %v", slug, err)
		}
		if err := st.CreateAgentCredential(ctx, cred); err != nil {
			t.Fatalf("CreateAgentCredential(%s): %v", slug, err)
		}
		return ag, inProcClient(hubclient.WithAgentToken(tok))
	}

	agent1, agent1Client := makeAgent("echo-1")
	agent2, agent2Client := makeAgent("echo-2")

	fullUAT, err := userHubClient.Tokens().Create(ctx, &hubclient.CreateTokenRequest{
		Name:      "mcp-p3b-uat",
		ProjectID: proj.ID,
		Scopes:    []string{"project:read", "agent:read", "agent:message", "inbox:read", "inbox:write"},
	})
	if err != nil {
		t.Fatalf("Tokens.Create: %v", err)
	}

	var backend mcpserver.HubBackend
	switch mode {
	case modeEmbedded:
		backend = mcpserver.NewBackend(mcpserver.BackendOptions{
			HubBaseURL: "http://in-process",
			Transport:  &mcpserver.InProcessTransport{Handler: hubSrv.Handler()},
			Version:    "p3b-embedded",
			ExperimentChecker: func(_ context.Context, _ mcpserver.Credential, name string) (bool, error) {
				return hubSrv.ExperimentEnabled(name), nil
			},
			DisableTransportAuth: true,
		})
	case modeStandalone:
		hubTS := httptest.NewServer(hubSrv.Handler())
		t.Cleanup(hubTS.Close)
		backend = mcpserver.NewBackend(mcpserver.BackendOptions{
			HubBaseURL:           hubTS.URL,
			Transport:            http.DefaultTransport,
			Version:              "p3b-standalone",
			ExperimentCacheTTL:   50 * time.Millisecond,
			DisableTransportAuth: true,
		})
	}

	mcpSrv, err := mcpserver.New(mcpserver.Options{
		Version:    "p3b-test",
		Backend:    backend,
		StreamWait: streamWait,
	})
	if err != nil {
		t.Fatalf("mcpserver.New: %v", err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	srvCtx, srvCancel := context.WithCancel(context.Background())
	srvDone := make(chan error, 1)
	go func() { srvDone <- mcpSrv.Serve(srvCtx, ln) }()

	stopped := false
	stopFn := func() {
		if stopped {
			return
		}
		stopped = true
		srvCancel()
		if err := <-srvDone; err != nil {
			t.Errorf("mcpSrv.Serve shutdown error: %v", err)
		}
	}
	t.Cleanup(stopFn)

	return &inboxFixture{
		hubSrv:        hubSrv,
		st:            st,
		ops:           ops,
		user:          user,
		projID:        proj.ID,
		agent1:        agent1,
		agent2:        agent2,
		userHubClient: userHubClient,
		agent1Client:  agent1Client,
		agent2Client:  agent2Client,
		fullUAT:       fullUAT,
		mcpSrv:        mcpSrv,
		endpoint:      "http://" + ln.Addr().String() + "/mcp",
		stopMCP:       stopFn,
	}
}

func (f *inboxFixture) openInboxStream(t *testing.T, ctx context.Context, token string) (*http.Response, <-chan intSSEFrame) {
	t.Helper()
	body := `{"jsonrpc":"2.0","id":"inbox-stream-1","method":"events/stream","params":{"name":"inbox.message.created"}}`
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, f.endpoint, strings.NewReader(body))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("events/stream POST: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("events/stream status = %d, want 200", resp.StatusCode)
	}
	return resp, startStreamReader(resp.Body)
}

type p3bBearerTransport struct {
	base  http.RoundTripper
	token string
}

func (t *p3bBearerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.Header.Set("Authorization", "Bearer "+t.token)
	return t.base.RoundTrip(clone)
}

func (f *inboxFixture) connectMCP(t *testing.T, ctx context.Context, token string) *mcp.ClientSession {
	t.Helper()
	cl := mcp.NewClient(&mcp.Implementation{Name: "p3b-int-client", Version: "1.0"}, nil)
	if err := mcp.AddSendingCustomMethod[*mcpserver.EventsListParams, *mcpserver.EventsListResult](cl, "events/list"); err != nil {
		t.Fatalf("AddSendingCustomMethod(events/list): %v", err)
	}
	if err := mcp.AddSendingCustomMethod[*mcpserver.EventsPollParams, *mcpserver.EventsPollResult](cl, "events/poll"); err != nil {
		t.Fatalf("AddSendingCustomMethod(events/poll): %v", err)
	}
	hc := &http.Client{
		Transport: &p3bBearerTransport{base: http.DefaultTransport, token: token},
	}
	sess, err := cl.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:   f.endpoint,
		HTTPClient: hc,
	}, nil)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	return sess
}

func (f *inboxFixture) agentSendDM(t *testing.T, ctx context.Context, agentID string, agentClient hubclient.Client, text string) {
	t.Helper()
	if _, err := agentClient.Agents().SendOutboundMessage(ctx, agentID, &hubclient.OutboundMessageRequest{
		Recipient: "user:" + f.user.Email,
		Msg:       text,
		Type:      messages.TypeReply,
	}); err != nil {
		t.Fatalf("SendOutboundMessage(%q): %v", text, err)
	}
}

func TestIntegration_P3b_InboxEventsAndCatchUp(t *testing.T) {
	for _, mode := range []mcpMode{modeEmbedded, modeStandalone} {
		t.Run(string(mode), func(t *testing.T) {
			testIntegrationP3bInboxEventsAndCatchUp(t, mode)
		})
	}
}

func testIntegrationP3bInboxEventsAndCatchUp(t *testing.T, mode mcpMode) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	f := setupInboxFixture(t, mode, 150*time.Millisecond)
	sess := f.connectMCP(t, ctx, f.fullUAT.Token)

	// 1. events/poll on inbox.message.created returns empty + cursor: null.
	pollRes, err := mcp.CallCustomMethod[*mcpserver.EventsPollParams, *mcpserver.EventsPollResult](ctx, sess, "events/poll", &mcpserver.EventsPollParams{
		Name: mcpserver.EventNameInboxMessageCreated,
	})
	if err != nil {
		t.Fatalf("events/poll(inbox): %v", err)
	}
	if pollRes.Cursor != nil || len(pollRes.Events) != 0 || pollRes.Truncated || pollRes.HasMore {
		t.Fatalf("unexpected inbox poll result: %+v", pollRes)
	}

	// 2. Open inbox.message.created stream and verify messages from TWO
	// different conversations (DM with agent1 and DM with agent2) both arrive.
	sCtx, sCancel := context.WithCancel(ctx)
	resp, frames := f.openInboxStream(t, sCtx, f.fullUAT.Token)

	fActive := readFrameTimeout(t, frames, 5*time.Second)
	if fActive.Method != "notifications/events/active" {
		t.Fatalf("first frame = %q, want notifications/events/active", fActive.Method)
	}

	// Agent 1 sends message 1 in DM 1.
	f.agentSendDM(t, ctx, f.agent1.ID, f.agent1Client, "dm1-msg-1")
	fEv1 := readFrameTimeout(t, frames, 5*time.Second)
	for fEv1.Method == "notifications/events/heartbeat" {
		fEv1 = readFrameTimeout(t, frames, 5*time.Second)
	}
	if fEv1.Method != "notifications/events/event" {
		t.Fatalf("expected event for dm1-msg-1, got %q (%s)", fEv1.Method, string(fEv1.Params))
	}
	var occ1 mcpserver.EventOccurrence
	if err := json.Unmarshal(fEv1.Params, &occ1); err != nil {
		t.Fatalf("unmarshal occ1: %v", err)
	}
	if occ1.Name != mcpserver.EventNameInboxMessageCreated || occ1.Data.Text != "dm1-msg-1" {
		t.Fatalf("unexpected occ1: %+v", occ1)
	}
	if occ1.Data.ConversationID == "" || occ1.Data.ConversationCursor == "" {
		t.Fatalf("occ1 missing conversation_id or conversation_cursor: %+v", occ1.Data)
	}
	conv1ID := occ1.Data.ConversationID
	conv1Cursor := occ1.Data.ConversationCursor

	// Agent 2 sends message 1 in DM 2 (a different conversation!).
	f.agentSendDM(t, ctx, f.agent2.ID, f.agent2Client, "dm2-msg-1")
	fEv2 := readFrameTimeout(t, frames, 5*time.Second)
	for fEv2.Method == "notifications/events/heartbeat" {
		fEv2 = readFrameTimeout(t, frames, 5*time.Second)
	}
	if fEv2.Method != "notifications/events/event" {
		t.Fatalf("expected event for dm2-msg-1, got %q", fEv2.Method)
	}
	var occ2 mcpserver.EventOccurrence
	if err := json.Unmarshal(fEv2.Params, &occ2); err != nil {
		t.Fatalf("unmarshal occ2: %v", err)
	}
	if occ2.Data.Text != "dm2-msg-1" || occ2.Data.ConversationID == "" || occ2.Data.ConversationID == conv1ID || occ2.Data.ConversationCursor == "" {
		t.Fatalf("unexpected occ2 (want distinct conversation_id + cursor): %+v", occ2.Data)
	}

	// 3. Disconnect the inbox stream, send messages while disconnected, and
	// catch up via read_messages and wait_for_messages using conv1Cursor with
	// zero message loss!
	sCancel()
	_ = resp.Body.Close()

	f.agentSendDM(t, ctx, f.agent1.ID, f.agent1Client, "dm1-msg-2-offline")
	f.agentSendDM(t, ctx, f.agent1.ID, f.agent1Client, "dm1-msg-3-offline")

	// Catch up via read_messages(conversation_id=conv1ID, cursor=conv1Cursor).
	readRes, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name: "read_messages",
		Arguments: map[string]any{
			"conversation_id": conv1ID,
			"cursor":          conv1Cursor,
		},
	})
	if err != nil || readRes.IsError {
		t.Fatalf("read_messages catch-up failed: err=%v res=%+v", err, readRes)
	}
	var readOut mcpserver.ReadMessagesOutput
	if err := json.Unmarshal([]byte(readRes.Content[0].(*mcp.TextContent).Text), &readOut); err != nil {
		t.Fatalf("decode read_messages: %v", err)
	}
	if len(readOut.Messages) != 2 || readOut.Messages[0].Text != "dm1-msg-2-offline" || readOut.Messages[1].Text != "dm1-msg-3-offline" {
		t.Fatalf("read_messages catch-up got %+v, want [dm1-msg-2-offline, dm1-msg-3-offline]", readOut.Messages)
	}

	// Catch up via wait_for_messages(conversation_id=conv1ID, cursor=readOut.NextCursor)
	// for a subsequent message sent after read_messages.
	f.agentSendDM(t, ctx, f.agent1.ID, f.agent1Client, "dm1-msg-4-wait")
	waitRes, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name: "wait_for_messages",
		Arguments: map[string]any{
			"conversation_id": conv1ID,
			"cursor":          readOut.NextCursor,
			"timeout_seconds": 5,
		},
	})
	if err != nil || waitRes.IsError {
		t.Fatalf("wait_for_messages catch-up failed: err=%v res=%+v", err, waitRes)
	}
	var waitOut mcpserver.WaitForMessagesOutput
	if err := json.Unmarshal([]byte(waitRes.Content[0].(*mcp.TextContent).Text), &waitOut); err != nil {
		t.Fatalf("decode wait_for_messages: %v", err)
	}
	if len(waitOut.Messages) != 1 || waitOut.Messages[0].Text != "dm1-msg-4-wait" {
		t.Fatalf("wait_for_messages catch-up got %+v, want [dm1-msg-4-wait]", waitOut.Messages)
	}
}

func TestIntegration_P3b_InboxStreamTermination(t *testing.T) {
	t.Run("revocation", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		f := setupInboxFixture(t, modeEmbedded, 100*time.Millisecond)
		sCtx, sCancel := context.WithCancel(ctx)
		defer sCancel()

		resp, frames := f.openInboxStream(t, sCtx, f.fullUAT.Token)
		defer func() { _ = resp.Body.Close() }()
		_ = readFrameTimeout(t, frames, 5*time.Second) // active

		// Revoke the UAT and wait for notifications/events/terminated {reason: "unauthorized"}.
		if err := f.userHubClient.Tokens().Revoke(ctx, f.fullUAT.AccessToken.ID); err != nil {
			t.Fatalf("Tokens.Revoke: %v", err)
		}
		// Note: hub streamCredentialRecheckInterval is 15s by default, so we
		// trigger a membership-changed / or wait up to 20s for the recheck tick.
		term := waitTerminatedFrame(t, frames, 20*time.Second)
		if !strings.Contains(string(term.Params), `"unauthorized"`) {
			t.Fatalf("revocation terminated params = %s, want unauthorized", string(term.Params))
		}
	})

	t.Run("membership_loss", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		f := setupInboxFixture(t, modeEmbedded, 100*time.Millisecond)
		// Add a second user who is a project member (not owner) so we can remove them.
		bob := &store.User{
			ID:          uuid.NewString(),
			Email:       "inbox-bob@example.com",
			DisplayName: "Bob Member",
			Role:        store.UserRoleMember,
			Status:      "active",
		}
		if err := f.st.CreateUser(ctx, bob); err != nil {
			t.Fatalf("CreateUser(bob): %v", err)
		}
		projMemberRole, err := f.st.GetRoleDefinitionByName(ctx, "project-member", store.RoleScopeProject)
		if err != nil {
			t.Fatalf("GetRoleDefinitionByName(project-member): %v", err)
		}
		rb := &store.RoleBinding{
			ID:               uuid.NewString(),
			PrincipalType:    "user",
			PrincipalID:      bob.ID,
			RoleDefinitionID: projMemberRole.ID,
			ScopeType:        store.RoleScopeProject,
			ScopeID:          f.projID,
			CreatedBy:        f.user.ID,
		}
		if _, err := f.st.CreateRoleBinding(ctx, rb); err != nil {
			t.Fatalf("CreateRoleBinding(bob): %v", err)
		}
		bobJWT, _, err := f.hubSrv.GetUserTokenService().MintAccessToken(hub.UserTokenSubject{
			UserID: bob.ID, Email: bob.Email, DisplayName: bob.DisplayName, Role: bob.Role, ClientType: hub.ClientTypeCLI,
		})
		if err != nil {
			t.Fatalf("MintAccessToken(bob): %v", err)
		}
		bobHubClient, err := hubclient.New("http://in-process",
			hubclient.WithHTTPClient(&http.Client{Transport: &mcpserver.InProcessTransport{Handler: f.hubSrv.Handler()}}),
			hubclient.WithBearerToken(bobJWT),
			hubclient.WithTransportAuth(nil, 0),
		)
		if err != nil {
			t.Fatalf("hubclient.New(bob): %v", err)
		}
		bobUAT, err := bobHubClient.Tokens().Create(ctx, &hubclient.CreateTokenRequest{
			Name:      "bob-p3b-uat",
			ProjectID: f.projID,
			Scopes:    []string{"project:read", "inbox:read"},
		})
		if err != nil {
			t.Fatalf("Tokens.Create(bob): %v", err)
		}

		sCtx, sCancel := context.WithCancel(ctx)
		defer sCancel()
		resp, frames := f.openInboxStream(t, sCtx, bobUAT.Token)
		defer func() { _ = resp.Body.Close() }()
		_ = readFrameTimeout(t, frames, 5*time.Second) // active

		// Remove Bob's project role binding and wait for the Hub's stream
		// credential/membership re-check to end the stream -> forbidden.
		if err := f.st.DeleteRoleBinding(ctx, rb.ID); err != nil {
			t.Fatalf("DeleteRoleBinding(bob): %v", err)
		}

		term := waitTerminatedFrame(t, frames, 20*time.Second)
		if !strings.Contains(string(term.Params), `"forbidden"`) {
			t.Fatalf("membership loss terminated params = %s, want forbidden", string(term.Params))
		}
	})

	t.Run("experiment_disabled", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		f := setupInboxFixture(t, modeStandalone, 100*time.Millisecond)
		sCtx, sCancel := context.WithCancel(ctx)
		defer sCancel()

		resp, frames := f.openInboxStream(t, sCtx, f.fullUAT.Token)
		defer func() { _ = resp.Body.Close() }()
		_ = readFrameTimeout(t, frames, 5*time.Second) // active

		setMCPServerExperiment(t, ctx, f.st, f.ops, false)

		term := waitTerminatedFrame(t, frames, 5*time.Second)
		if !strings.Contains(string(term.Params), `"experiment_disabled"`) {
			t.Fatalf("experiment off terminated params = %s, want experiment_disabled", string(term.Params))
		}
	})
}

func readFrameTimeout(t *testing.T, ch <-chan intSSEFrame, timeout time.Duration) intSSEFrame {
	t.Helper()
	select {
	case fr, ok := <-ch:
		if !ok {
			t.Fatalf("SSE stream closed unexpectedly")
		}
		return fr
	case <-time.After(timeout):
		t.Fatalf("timed out after %v waiting for SSE frame", timeout)
		return intSSEFrame{}
	}
}

func waitTerminatedFrame(t *testing.T, ch <-chan intSSEFrame, timeout time.Duration) intSSEFrame {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case fr, ok := <-ch:
			if !ok {
				t.Fatalf("SSE stream closed before notifications/events/terminated")
			}
			if fr.Method == "notifications/events/terminated" {
				return fr
			}
		case <-deadline:
			t.Fatalf("timed out after %v waiting for notifications/events/terminated", timeout)
			return intSSEFrame{}
		}
	}
}
