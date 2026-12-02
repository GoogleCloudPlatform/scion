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
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/entc"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/mcpserver"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/google/uuid"
	"github.com/knadh/koanf/v2"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type recordingWorkloadDispatcher struct {
	hub.AgentDispatcher
	mu   sync.Mutex
	msgs []*messages.StructuredMessage
}

func (d *recordingWorkloadDispatcher) DispatchAgentMessage(_ context.Context, _ *store.Agent, _ string, _ bool, sm *messages.StructuredMessage) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.msgs = append(d.msgs, sm)
	return nil
}

func (d *recordingWorkloadDispatcher) lastMessage() *messages.StructuredMessage {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.msgs) == 0 {
		return nil
	}
	return d.msgs[len(d.msgs)-1]
}

type workloadTestFixture struct {
	hubSrv           *hub.Server
	st               *entadapter.CompositeStore
	dispatcher       *recordingWorkloadDispatcher
	mcpEndpoint      string
	adminJWT         string
	ownerJWT         string
	agentClient      hubclient.Client
	projID           string
	agent            *store.Agent
	issuerURL        string
	peerHubIssuerURL string
	signSAJWT        func(sub, email string) string
	signPeerAgentJWT func(agentID, projectID, agentName, rootUser string) string
	setExperiments   func(projectVisitors, mcpEnabled bool)
}

func newWorkloadTestFixture(t *testing.T, ctx context.Context) *workloadTestFixture {
	t.Helper()

	const (
		issuerURL        = "https://sa-mcp-workload.example.com"
		peerHubIssuerURL = "https://peer-hub-mcp-workload.example.com"
		audience         = "https://hub-mcp-workload.example.com"
		kid              = "mcp-workload-key-1"
	)
	privKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey: %v", err)
	}
	jwksData, err := json.Marshal(jose.JSONWebKeySet{
		Keys: []jose.JSONWebKey{{
			Key:       &privKey.PublicKey,
			KeyID:     kid,
			Algorithm: string(jose.RS256),
			Use:       "sig",
		}},
	})
	if err != nil {
		t.Fatalf("marshal JWKS: %v", err)
	}
	jwksSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(jwksData)
	}))
	t.Cleanup(jwksSrv.Close)

	signSAJWT := func(sub, email string) string {
		t.Helper()
		signer, err := jose.NewSigner(
			jose.SigningKey{Algorithm: jose.RS256, Key: privKey},
			(&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", kid),
		)
		if err != nil {
			t.Fatalf("NewSigner: %v", err)
		}
		now := time.Now()
		claims := map[string]any{
			"iss": issuerURL,
			"sub": sub,
			"aud": audience,
			"iat": jwt.NewNumericDate(now.Add(-time.Minute)),
			"nbf": jwt.NewNumericDate(now.Add(-time.Minute)),
			"exp": jwt.NewNumericDate(now.Add(5 * time.Minute)),
		}
		if email != "" {
			claims["email"] = email
			claims["email_verified"] = true
		}
		raw, err := jwt.Signed(signer).Claims(claims).Serialize()
		if err != nil {
			t.Fatalf("Sign JWT: %v", err)
		}
		return raw
	}

	signPeerAgentJWT := func(agentID, projectID, agentName, rootUser string) string {
		t.Helper()
		signer, err := jose.NewSigner(
			jose.SigningKey{Algorithm: jose.RS256, Key: privKey},
			(&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", kid),
		)
		if err != nil {
			t.Fatalf("NewSigner: %v", err)
		}
		now := time.Now()
		claims := map[string]any{
			"iss":              peerHubIssuerURL,
			"sub":              agentID,
			"aud":              audience,
			"iat":              jwt.NewNumericDate(now.Add(-time.Minute)),
			"nbf":              jwt.NewNumericDate(now.Add(-time.Minute)),
			"exp":              jwt.NewNumericDate(now.Add(5 * time.Minute)),
			"scion_token_kind": "agent",
			"project_id":       projectID,
			"agent_name":       agentName,
			"root_user":        rootUser,
			"ancestry":         []string{rootUser},
		}
		raw, err := jwt.Signed(signer).Claims(claims).Serialize()
		if err != nil {
			t.Fatalf("Sign peer agent JWT: %v", err)
		}
		return raw
	}

	dbPath := filepath.Join(t.TempDir(), "hub-workload.db")
	entClient, err := entc.OpenSQLite(dbPath, entc.PoolConfig{MaxOpenConns: 1})
	if err != nil {
		t.Fatalf("entc.OpenSQLite: %v", err)
	}
	if err := entc.AutoMigrate(ctx, entClient); err != nil {
		t.Fatalf("entc.AutoMigrate: %v", err)
	}
	st := entadapter.NewCompositeStore(entClient)
	t.Cleanup(func() { _ = st.Close() })

	hubSrv, err := hub.New(hub.ServerConfig{
		Host:        "127.0.0.1",
		Port:        0,
		HubEndpoint: audience,
		Mode:        "dev",
		Federation: config.FederationConfig{
			Enabled: true,
			TrustedIssuers: []config.TrustedIssuerConfig{
				{
					IssuerURL:        issuerURL,
					IssuerType:       "service_account",
					JWKSURL:          jwksSrv.URL,
					ExpectedAudience: audience,
				},
				{
					IssuerURL:        peerHubIssuerURL,
					IssuerType:       "hub",
					JWKSURL:          jwksSrv.URL,
					ExpectedAudience: audience,
				},
			},
		},
	}, st)
	if err != nil {
		t.Fatalf("hub.New: %v", err)
	}
	dispatcher := &recordingWorkloadDispatcher{}
	hubSrv.SetDispatcher(dispatcher)
	ep := hub.NewChannelEventPublisher()
	t.Cleanup(ep.Close)
	hubSrv.SetEventPublisher(ep)
	ops := hub.NewOperationalSettings(st, koanf.New("."), koanf.New("."))
	hubSrv.SetOperationalSettings(ops)

	var expRev int64
	setExperiments := func(projectVisitors, mcpEnabled bool) {
		t.Helper()
		raw, err := json.Marshal(map[string]any{
			"overrides": map[string]bool{
				experiments.FederationProjectVisitors: projectVisitors,
				experiments.MCPServer:                 mcpEnabled,
			},
		})
		if err != nil {
			t.Fatalf("marshal experiments: %v", err)
		}
		expRev, err = ops.Update(ctx, "experiments", raw, "test", expRev, "managed")
		if err != nil {
			t.Fatalf("ops.Update(experiments): %v", err)
		}
	}
	setExperiments(true, true)

	// Hub admin user (for POST /api/v1/admin/federated-workloads and PATCH /api/v1/users/{id}).
	adminUser := &store.User{
		ID:          uuid.NewString(),
		Email:       "admin@example.com",
		DisplayName: "Hub Admin",
		Role:        store.UserRoleAdmin,
		Status:      store.UserStatusActive,
	}
	if err := st.CreateUser(ctx, adminUser); err != nil {
		t.Fatalf("CreateUser(admin): %v", err)
	}
	hubAdminRole, err := st.GetRoleDefinitionByName(ctx, "super-admin", store.RoleScopeSystem)
	if err != nil {
		t.Fatalf("GetRoleDefinitionByName(super-admin): %v", err)
	}
	if _, err := st.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               uuid.NewString(),
		PrincipalType:    "user",
		PrincipalID:      adminUser.ID,
		RoleDefinitionID: hubAdminRole.ID,
		ScopeType:        store.RoleScopeSystem,
		CreatedBy:        store.SystemReconcileCreatedBy,
	}); err != nil {
		t.Fatalf("CreateRoleBinding(hub-admin): %v", err)
	}
	adminJWT, _, err := hubSrv.GetUserTokenService().MintAccessToken(hub.UserTokenSubject{
		UserID:      adminUser.ID,
		Email:       adminUser.Email,
		DisplayName: adminUser.DisplayName,
		Role:        adminUser.Role,
		ClientType:  hub.ClientTypeWeb,
	})
	if err != nil {
		t.Fatalf("MintAccessToken(admin): %v", err)
	}

	// Project owner user.
	owner := &store.User{
		ID:          uuid.NewString(),
		Email:       "owner@example.com",
		DisplayName: "Owner",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
	}
	if err := st.CreateUser(ctx, owner); err != nil {
		t.Fatalf("CreateUser(owner): %v", err)
	}
	hubMemberRole, err := st.GetRoleDefinitionByName(ctx, "hub-member", store.RoleScopeSystem)
	if err != nil {
		t.Fatalf("GetRoleDefinitionByName(hub-member): %v", err)
	}
	if _, err := st.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               uuid.NewString(),
		PrincipalType:    "user",
		PrincipalID:      owner.ID,
		RoleDefinitionID: hubMemberRole.ID,
		ScopeType:        store.RoleScopeSystem,
		CreatedBy:        owner.ID,
	}); err != nil {
		t.Fatalf("CreateRoleBinding(hub-member): %v", err)
	}
	ownerJWT, _, err := hubSrv.GetUserTokenService().MintAccessToken(hub.UserTokenSubject{
		UserID:      owner.ID,
		Email:       owner.Email,
		DisplayName: owner.DisplayName,
		Role:        owner.Role,
		ClientType:  hub.ClientTypeWeb,
	})
	if err != nil {
		t.Fatalf("MintAccessToken(owner): %v", err)
	}

	inProcClient := func(opt hubclient.Option) hubclient.Client {
		hc := &http.Client{
			Transport: &mcpserver.InProcessTransport{Handler: hubSrv.Handler()},
		}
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

	ownerHubClient := inProcClient(hubclient.WithBearerToken(ownerJWT))
	proj, err := ownerHubClient.Projects().Create(ctx, &hubclient.CreateProjectRequest{
		Name: "Workload MCP Project",
		Slug: "workload-mcp",
	})
	if err != nil {
		t.Fatalf("Projects.Create: %v", err)
	}

	agent := &store.Agent{
		ID:              uuid.NewString(),
		Slug:            "echo-wl",
		Name:            "echo-wl",
		ProjectID:       proj.ID,
		OwnerID:         owner.ID,
		CreatedBy:       owner.ID,
		RuntimeBrokerID: uuid.NewString(),
		Phase:           "running",
		MessageMode:     "project",
		RunID:           "run-wl-1",
	}
	if err := st.CreateAgent(ctx, agent); err != nil {
		t.Fatalf("CreateAgent: %v", err)
	}
	agentToken, agentCred, err := hubSrv.SignAgentToken(hub.AgentTokenGrant{
		AgentID:   agent.ID,
		ProjectID: proj.ID,
		Ancestry:  []string{owner.ID},
		Scopes:    []hub.AgentTokenScope{hub.ScopeAgentStatusUpdate, hub.ScopeProjectRead},
	}, "run-wl-1")
	if err != nil {
		t.Fatalf("SignAgentToken: %v", err)
	}
	if err := st.CreateAgentCredential(ctx, agentCred); err != nil {
		t.Fatalf("CreateAgentCredential: %v", err)
	}
	agentClient := inProcClient(hubclient.WithAgentToken(agentToken))

	// Embedded MCP server.
	backend := mcpserver.NewBackend(mcpserver.BackendOptions{
		HubBaseURL: "http://in-process",
		Transport:  &mcpserver.InProcessTransport{Handler: hubSrv.Handler()},
		Version:    "workload-integration-test",
		ExperimentChecker: func(_ context.Context, _ mcpserver.Credential, name string) (bool, error) {
			return hubSrv.ExperimentEnabled(name), nil
		},
		DisableTransportAuth: true,
	})
	mcpSrv, err := mcpserver.New(mcpserver.Options{
		Version:    "workload-integration-test",
		Backend:    backend,
		StreamWait: 2 * time.Second,
	})
	if err != nil {
		t.Fatalf("mcpserver.New: %v", err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	srvCtx, srvCancel := context.WithCancel(ctx)
	srvDone := make(chan error, 1)
	go func() { srvDone <- mcpSrv.Serve(srvCtx, ln) }()
	t.Cleanup(func() {
		srvCancel()
		if err := <-srvDone; err != nil {
			t.Errorf("Serve shutdown error: %v", err)
		}
	})

	return &workloadTestFixture{
		hubSrv:           hubSrv,
		st:               st,
		dispatcher:       dispatcher,
		mcpEndpoint:      "http://" + ln.Addr().String() + "/mcp",
		adminJWT:         adminJWT,
		ownerJWT:         ownerJWT,
		agentClient:      agentClient,
		projID:           proj.ID,
		agent:            agent,
		issuerURL:        issuerURL,
		peerHubIssuerURL: peerHubIssuerURL,
		signSAJWT:        signSAJWT,
		signPeerAgentJWT: signPeerAgentJWT,
		setExperiments:   setExperiments,
	}
}

func (f *workloadTestFixture) hubDo(t *testing.T, method, path, bearer, fedToken string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		reader = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, reader)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if fedToken != "" {
		req.Header.Set("X-Scion-Federation-Token", fedToken)
	}
	rec := httptest.NewRecorder()
	f.hubSrv.Handler().ServeHTTP(rec, req)
	return rec
}

func (f *workloadTestFixture) registerAndGrantWorkload(t *testing.T, sub, displayName string) string {
	t.Helper()
	return f.registerAndGrantWorkloadForIssuer(t, f.issuerURL, sub, displayName, "service")
}

func (f *workloadTestFixture) registerAndGrantWorkloadForIssuer(t *testing.T, issuerURL, sub, displayName, wantClass string) string {
	t.Helper()
	regRec := f.hubDo(t, http.MethodPost, "/api/v1/admin/federated-workloads", f.adminJWT, "", map[string]string{
		"issuer":       issuerURL,
		"subject":      sub,
		"display_name": displayName,
	})
	if regRec.Code != http.StatusCreated {
		t.Fatalf("register workload status=%d body=%s", regRec.Code, regRec.Body.String())
	}
	var regResp struct {
		ID    string `json:"id"`
		Class string `json:"class"`
	}
	if err := json.Unmarshal(regRec.Body.Bytes(), &regResp); err != nil {
		t.Fatalf("unmarshal register resp: %v", err)
	}
	if wantClass != "" && regResp.Class != wantClass {
		t.Fatalf("register workload class=%q, want %q", regResp.Class, wantClass)
	}

	grantRec := f.hubDo(t, http.MethodPost, "/api/v1/projects/"+f.projID+"/visitors", f.ownerJWT, "", map[string]string{
		"issuer":  issuerURL,
		"subject": sub,
	})
	if grantRec.Code != http.StatusCreated {
		t.Fatalf("grant workload status=%d body=%s", grantRec.Code, grantRec.Body.String())
	}
	if strings.Contains(grantRec.Body.String(), "fed+wl-") {
		t.Fatalf("grant response leaked workload marker: %s", grantRec.Body.String())
	}
	return regResp.ID
}

func (f *workloadTestFixture) connectMCP(t *testing.T, ctx context.Context, fedToken string) *mcp.ClientSession {
	t.Helper()
	mcpClient := mcp.NewClient(&mcp.Implementation{Name: "workload-client", Version: "1.0"}, nil)
	hc := &http.Client{
		Transport: &headerRoundTripper{
			base:    &http.Transport{DisableKeepAlives: true},
			headers: map[string]string{mcpserver.HeaderFederationToken: fedToken},
		},
	}
	sess, err := mcpClient.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:   f.mcpEndpoint,
		HTTPClient: hc,
	}, nil)
	if err != nil {
		t.Fatalf("workload MCP Connect failed: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	return sess
}

func (f *workloadTestFixture) openEventsStream(t *testing.T, ctx context.Context, fedToken, convID, cursor string) (*http.Response, <-chan intSSEFrame) {
	t.Helper()
	params := map[string]any{
		"name": mcpserver.EventNameConversationMessageCreated,
		"arguments": map[string]any{
			"conversation_id": convID,
			"filter":          "others",
		},
	}
	if cursor != "" {
		params["cursor"] = cursor
	}
	bodyBytes, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "events/stream",
		"params":  params,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, f.mcpEndpoint, strings.NewReader(string(bodyBytes)))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set(mcpserver.HeaderFederationToken, fedToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Mcp-Method", "events/stream")
	req.Header.Set("Mcp-Name", mcpserver.EventNameConversationMessageCreated)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST events/stream: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		t.Fatalf("events/stream status = %d, body = %s", resp.StatusCode, string(b))
	}
	return resp, startStreamReader(resp.Body)
}

// AT1 (service class) and AT1b (peer-hub agent class): a registered and granted
// workload sends a message through MCP send_message, verifies /api/v1/auth/me
// kind=visitor, receives agent replies via wait_for_messages and events/stream,
// and stamps workload sender metadata with no marker leak.
func TestIntegration_WorkloadSendAndWatchOwnDM(t *testing.T) {
	type tc struct {
		name            string
		wantClass       string
		displayName     string
		wantDisplayPart string
		setup           func(t *testing.T, f *workloadTestFixture) (workloadID, token string)
	}

	cases := []tc{
		{
			name:            "service",
			wantClass:       "service",
			displayName:     "Deploy SA",
			wantDisplayPart: "Deploy SA (workload via sa-mcp-workload.example.com)",
			setup: func(t *testing.T, f *workloadTestFixture) (string, string) {
				const sub = "112233445566778899001"
				id := f.registerAndGrantWorkloadForIssuer(t, f.issuerURL, sub, "Deploy SA", "service")
				return id, f.signSAJWT(sub, "deploy@proj.iam.gserviceaccount.com")
			},
		},
		{
			name:            "agent",
			wantClass:       "agent",
			displayName:     "Peer Agent",
			wantDisplayPart: "Peer Agent (workload via peer-hub-mcp-workload.example.com)",
			setup: func(t *testing.T, f *workloadTestFixture) (string, string) {
				const peerAgentID = "peer-agent-id-42"
				id := f.registerAndGrantWorkloadForIssuer(t, f.peerHubIssuerURL, peerAgentID, "Peer Agent", "agent")
				return id, f.signPeerAgentJWT(peerAgentID, "remote-proj-1", "remote-worker", "remote-user-1")
			},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()

			f := newWorkloadTestFixture(t, ctx)
			workloadID, fedToken := c.setup(t, f)

			// /api/v1/auth/me reports principalKind "visitor".
			meRec := f.hubDo(t, http.MethodGet, "/api/v1/auth/me", "", fedToken, nil)
			if meRec.Code != http.StatusOK {
				t.Fatalf("/api/v1/auth/me status=%d body=%s", meRec.Code, meRec.Body.String())
			}
			var meResp struct {
				PrincipalKind string `json:"principalKind"`
				ID            string `json:"id"`
			}
			if err := json.Unmarshal(meRec.Body.Bytes(), &meResp); err != nil {
				t.Fatalf("unmarshal /me: %v", err)
			}
			if meResp.PrincipalKind != "visitor" || meResp.ID != workloadID {
				t.Fatalf("/api/v1/auth/me = %+v, want principalKind=visitor id=%s", meResp, workloadID)
			}

			sess := f.connectMCP(t, ctx, fedToken)

			// send_message lands in canonical DM dm:user:<workloadID>:agent:<agentID>.
			sendRes, err := sess.CallTool(ctx, &mcp.CallToolParams{
				Name: "send_message",
				Arguments: map[string]any{
					"project": f.projID,
					"agent":   f.agent.Slug,
					"text":    "hello from " + c.name + " workload",
				},
			})
			if err != nil || sendRes.IsError {
				t.Fatalf("send_message failed: err=%v res=%+v", err, sendRes)
			}
			var sendOut mcpserver.SendResult
			if err := json.Unmarshal([]byte(sendRes.Content[0].(*mcp.TextContent).Text), &sendOut); err != nil {
				t.Fatalf("unmarshal sendOut: %v", err)
			}
			wantDMKey, err := messages.DMConversationKey("agent", f.agent.ID, "user", workloadID)
			if err != nil {
				t.Fatalf("DMConversationKey: %v", err)
			}
			conv, err := f.st.GetConversation(ctx, sendOut.ConversationID)
			if err != nil {
				t.Fatalf("GetConversation: %v", err)
			}
			if conv.Kind != "direct" || conv.ExternalRef != wantDMKey {
				t.Fatalf("conversation = (kind=%s, ref=%s), want (direct, %s)", conv.Kind, conv.ExternalRef, wantDMKey)
			}

			// Verify delivered message carries sender_workload and display, never marker.
			dispatched := f.dispatcher.lastMessage()
			if dispatched == nil {
				t.Fatal("expected dispatched StructuredMessage")
			}
			if dispatched.Metadata[messages.MetadataSenderWorkload] != c.wantClass {
				t.Fatalf("sender_workload = %q, want %s", dispatched.Metadata[messages.MetadataSenderWorkload], c.wantClass)
			}
			if dispatched.Metadata[messages.MetadataSenderVisitor] != "true" {
				t.Fatalf("sender_visitor = %q, want true", dispatched.Metadata[messages.MetadataSenderVisitor])
			}
			if dispatched.Metadata[messages.MetadataSenderDisplay] != c.wantDisplayPart {
				t.Fatalf("sender_display = %q, want %q", dispatched.Metadata[messages.MetadataSenderDisplay], c.wantDisplayPart)
			}
			if _, hasEmail := dispatched.Metadata[messages.MetadataSenderEmail]; hasEmail {
				t.Fatalf("sender_email should be unset for workload, got %q", dispatched.Metadata[messages.MetadataSenderEmail])
			}
			if strings.Contains(dispatched.DeliveryText, "fed+wl-") {
				t.Fatalf("DeliveryText leaked workload marker: %s", dispatched.DeliveryText)
			}

			// Agent replies into the DM; wait_for_messages returns it.
			if _, err := f.agentClient.Agents().SendOutboundMessage(ctx, f.agent.ID, &hubclient.OutboundMessageRequest{
				Recipient:      "user:" + workloadID,
				ConversationID: sendOut.ConversationID,
				Msg:            "ack from agent 1",
				Type:           messages.TypeReply,
			}); err != nil {
				t.Fatalf("agent reply 1: %v", err)
			}

			waitRes, err := sess.CallTool(ctx, &mcp.CallToolParams{
				Name: "wait_for_messages",
				Arguments: map[string]any{
					"conversation_id": sendOut.ConversationID,
					"cursor":          sendOut.Cursor,
					"timeout_seconds": 5,
				},
			})
			if err != nil || waitRes.IsError {
				t.Fatalf("wait_for_messages failed: err=%v res=%+v", err, waitRes)
			}
			var waitOut struct {
				Messages   []mcpserver.MessageDTO `json:"messages"`
				NextCursor string                 `json:"next_cursor"`
				TimedOut   bool                   `json:"timed_out"`
			}
			if err := json.Unmarshal([]byte(waitRes.Content[0].(*mcp.TextContent).Text), &waitOut); err != nil {
				t.Fatalf("unmarshal waitOut: %v", err)
			}
			if len(waitOut.Messages) != 1 || waitOut.Messages[0].Text != "ack from agent 1" {
				t.Fatalf("wait_for_messages = %+v, want 'ack from agent 1'", waitOut.Messages)
			}

			// events/stream over the same conversation receives the agent's second reply.
			streamCtx, streamCancel := context.WithCancel(ctx)
			defer streamCancel()
			resp, sr := f.openEventsStream(t, streamCtx, fedToken, sendOut.ConversationID, waitOut.NextCursor)
			defer func() { _ = resp.Body.Close() }()

			first := readNonHeartbeatIntSSEFrame(t, sr, 5*time.Second, "active")
			if first.Method != "notifications/events/active" {
				t.Fatalf("expected active notification, got %+v", first)
			}

			if _, err := f.agentClient.Agents().SendOutboundMessage(ctx, f.agent.ID, &hubclient.OutboundMessageRequest{
				Recipient:      "user:" + workloadID,
				ConversationID: sendOut.ConversationID,
				Msg:            "ack from agent 2",
				Type:           messages.TypeReply,
			}); err != nil {
				t.Fatalf("agent reply 2: %v", err)
			}

			ev := readNonHeartbeatIntSSEFrame(t, sr, 5*time.Second, "event")
			if ev.Method != "notifications/events/event" {
				t.Fatalf("expected event notification, got %+v", ev)
			}
			if !strings.Contains(string(ev.Params), "ack from agent 2") {
				t.Fatalf("event params did not contain reply 2: %s", string(ev.Params))
			}
		})
	}
}

// AT2: an unregistered SA token is refused as a sender with today's exact
// reason string (and refused at the MCP front door), and a registered+granted
// SA token receives the same refusal when federation.project_visitors is off.
func TestIntegration_WorkloadUnlinkedRefused(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	f := newWorkloadTestFixture(t, ctx)

	assertRefused := func(t *testing.T, label, fedToken string) {
		t.Helper()
		// 1. MCP front door refuses raw federated_service at initialize (403 via /api/v1/auth/me).
		mcpClient := mcp.NewClient(&mcp.Implementation{Name: "unlinked-workload", Version: "1.0"}, nil)
		hc := &http.Client{
			Transport: &headerRoundTripper{
				base:    &http.Transport{DisableKeepAlives: true},
				headers: map[string]string{mcpserver.HeaderFederationToken: fedToken},
			},
		}
		sess, err := mcpClient.Connect(ctx, &mcp.StreamableClientTransport{
			Endpoint:   f.mcpEndpoint,
			HTTPClient: hc,
		}, nil)
		if err == nil {
			_ = sess.Close()
			t.Fatalf("%s: expected MCP Connect refusal for raw federated_service", label)
		}

		// 2. Hub messaging route refuses with 403 "Message delivery denied"
		// (authorizeMessage's exact reason string is verified in
		// TestAuthorizeMessage_RawWorkloadIdentityRefused in pkg/hub).
		msgRec := f.hubDo(t, http.MethodPost, "/api/v1/projects/"+f.projID+"/agents/"+f.agent.Slug+"/message", "", fedToken, map[string]any{
			"message": "should be refused",
		})
		if msgRec.Code != http.StatusForbidden {
			t.Fatalf("%s: Hub message status=%d, want 403 (body=%s)", label, msgRec.Code, msgRec.Body.String())
		}
		if !strings.Contains(msgRec.Body.String(), "Message delivery denied") {
			t.Fatalf("%s: Hub refusal = %s, want 'Message delivery denied'", label, msgRec.Body.String())
		}
	}

	// 1. Unregistered SA token and unregistered peer-hub agent token.
	unregToken := f.signSAJWT("unregistered-sub-999", "unreg@proj.iam.gserviceaccount.com")
	assertRefused(t, "unregistered_sa", unregToken)
	unregAgentToken := f.signPeerAgentJWT("unregistered-peer-agent-999", "remote-proj-1", "remote-worker", "remote-user-1")
	assertRefused(t, "unregistered_agent", unregAgentToken)

	// 2. Registered & granted SA and peer-hub agent tokens with federation.project_visitors off.
	const regSub = "registered-sub-off"
	const regAgentSub = "registered-peer-agent-off"
	f.registerAndGrantWorkload(t, regSub, "Off SA")
	f.registerAndGrantWorkloadForIssuer(t, f.peerHubIssuerURL, regAgentSub, "Off Peer Agent", "agent")
	f.setExperiments(false, true)

	regToken := f.signSAJWT(regSub, "off@proj.iam.gserviceaccount.com")
	assertRefused(t, "experiment_off_sa", regToken)
	regAgentToken := f.signPeerAgentJWT(regAgentSub, "remote-proj-1", "remote-worker", "remote-user-1")
	assertRefused(t, "experiment_off_agent", regAgentToken)
}

// AT3: revoking a linked workload's grant, suspending its account, or deleting
// its account terminates an open events/stream with forbidden and refuses the
// next send_message.
func TestIntegration_WorkloadRevocationMidStream(t *testing.T) {
	for _, mode := range []string{"grant_revoked", "account_suspended", "account_deleted"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()

			f := newWorkloadTestFixture(t, ctx)
			sub := "sub-revoke-" + mode
			workloadID := f.registerAndGrantWorkload(t, sub, "Revoke SA")
			saToken := f.signSAJWT(sub, "revoke@proj.iam.gserviceaccount.com")
			sess := f.connectMCP(t, ctx, saToken)

			// Start DM.
			sendRes, err := sess.CallTool(ctx, &mcp.CallToolParams{
				Name: "send_message",
				Arguments: map[string]any{
					"project": f.projID,
					"agent":   f.agent.Slug,
					"text":    "opening message",
				},
			})
			if err != nil || sendRes.IsError {
				t.Fatalf("initial send_message failed: err=%v res=%+v", err, sendRes)
			}
			var sendOut mcpserver.SendResult
			if err := json.Unmarshal([]byte(sendRes.Content[0].(*mcp.TextContent).Text), &sendOut); err != nil {
				t.Fatalf("unmarshal sendOut: %v", err)
			}

			// Open events/stream and wait for active.
			streamCtx, streamCancel := context.WithCancel(ctx)
			defer streamCancel()
			resp, sr := f.openEventsStream(t, streamCtx, saToken, sendOut.ConversationID, sendOut.Cursor)
			defer func() { _ = resp.Body.Close() }()

			first := readNonHeartbeatIntSSEFrame(t, sr, 5*time.Second, "active")
			if first.Method != "notifications/events/active" {
				t.Fatalf("expected active notification, got %+v", first)
			}

			// Trigger revocation, suspension, or deletion.
			switch mode {
			case "grant_revoked":
				delRec := f.hubDo(t, http.MethodDelete, "/api/v1/projects/"+f.projID+"/visitors/"+workloadID, f.ownerJWT, "", nil)
				if delRec.Code != http.StatusNoContent {
					t.Fatalf("revoke grant status=%d body=%s", delRec.Code, delRec.Body.String())
				}
			case "account_suspended":
				patchRec := f.hubDo(t, http.MethodPatch, "/api/v1/users/"+workloadID, f.adminJWT, "", map[string]string{
					"status": store.UserStatusSuspended,
				})
				if patchRec.Code != http.StatusOK {
					t.Fatalf("suspend account status=%d body=%s", patchRec.Code, patchRec.Body.String())
				}
			case "account_deleted":
				delRec := f.hubDo(t, http.MethodDelete, "/api/v1/users/"+workloadID+"?force=true", f.adminJWT, "", nil)
				if delRec.Code != http.StatusNoContent {
					t.Fatalf("delete account status=%d body=%s", delRec.Code, delRec.Body.String())
				}
			}

			// Stream must terminate with reason "forbidden" within recheck window.
			term := readNonHeartbeatIntSSEFrame(t, sr, 15*time.Second, "terminated")
			if term.Method != "notifications/events/terminated" {
				t.Fatalf("expected terminated notification, got %+v", term)
			}
			var p struct {
				Reason string `json:"reason"`
			}
			if err := json.Unmarshal(term.Params, &p); err != nil {
				t.Fatalf("unmarshal terminated: %v", err)
			}
			if p.Reason != "forbidden" {
				t.Fatalf("terminated reason = %q, want forbidden", p.Reason)
			}

			// Next send_message must be refused.
			afterRes, err := sess.CallTool(ctx, &mcp.CallToolParams{
				Name: "send_message",
				Arguments: map[string]any{
					"project": f.projID,
					"agent":   f.agent.Slug,
					"text":    "after revocation",
				},
			})
			if err == nil && !afterRes.IsError {
				t.Fatalf("expected send_message refusal after %s, got %+v", mode, afterRes)
			}
		})
	}
}

// AT4 (P7.3 / D4): a CI OIDC token with no email claim and a GitHub-style
// subject ("repo:o/r:ref:refs/heads/main"), once registered and granted,
// passes the full AT1 flow (auth/me, send_message, wait_for_messages,
// events/stream, sender metadata, no marker leak).
func TestIntegration_WorkloadCI_NoEmailPath(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	f := newWorkloadTestFixture(t, ctx)
	const sub = "repo:o/r:ref:refs/heads/main"
	workloadID := f.registerAndGrantWorkload(t, sub, "deploy (o/r@main)")
	ciToken := f.signSAJWT(sub, "")

	// /api/v1/auth/me reports principalKind "visitor" and omits email.
	meRec := f.hubDo(t, http.MethodGet, "/api/v1/auth/me", "", ciToken, nil)
	if meRec.Code != http.StatusOK {
		t.Fatalf("/api/v1/auth/me status=%d body=%s", meRec.Code, meRec.Body.String())
	}
	if strings.Contains(meRec.Body.String(), "fed+wl-") {
		t.Fatalf("/api/v1/auth/me leaked workload marker: %s", meRec.Body.String())
	}
	var meResp struct {
		PrincipalKind string `json:"principalKind"`
		ID            string `json:"id"`
	}
	if err := json.Unmarshal(meRec.Body.Bytes(), &meResp); err != nil {
		t.Fatalf("unmarshal /me: %v", err)
	}
	if meResp.PrincipalKind != "visitor" || meResp.ID != workloadID {
		t.Fatalf("/api/v1/auth/me = %+v, want principalKind=visitor id=%s", meResp, workloadID)
	}

	sess := f.connectMCP(t, ctx, ciToken)

	// send_message lands in canonical DM dm:user:<workloadID>:agent:<agentID>.
	sendRes, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name: "send_message",
		Arguments: map[string]any{
			"project": f.projID,
			"agent":   f.agent.Slug,
			"text":    "hello from CI OIDC workflow",
		},
	})
	if err != nil || sendRes.IsError {
		t.Fatalf("send_message failed: err=%v res=%+v", err, sendRes)
	}
	var sendOut mcpserver.SendResult
	if err := json.Unmarshal([]byte(sendRes.Content[0].(*mcp.TextContent).Text), &sendOut); err != nil {
		t.Fatalf("unmarshal sendOut: %v", err)
	}
	wantDMKey, err := messages.DMConversationKey("agent", f.agent.ID, "user", workloadID)
	if err != nil {
		t.Fatalf("DMConversationKey: %v", err)
	}
	conv, err := f.st.GetConversation(ctx, sendOut.ConversationID)
	if err != nil {
		t.Fatalf("GetConversation: %v", err)
	}
	if conv.Kind != "direct" || conv.ExternalRef != wantDMKey {
		t.Fatalf("conversation = (kind=%s, ref=%s), want (direct, %s)", conv.Kind, conv.ExternalRef, wantDMKey)
	}

	// Verify delivered message carries sender_workload and display, no email, no marker.
	dispatched := f.dispatcher.lastMessage()
	if dispatched == nil {
		t.Fatal("expected dispatched StructuredMessage")
	}
	if dispatched.Metadata[messages.MetadataSenderWorkload] != "service" {
		t.Fatalf("sender_workload = %q, want service", dispatched.Metadata[messages.MetadataSenderWorkload])
	}
	if dispatched.Metadata[messages.MetadataSenderVisitor] != "true" {
		t.Fatalf("sender_visitor = %q, want true", dispatched.Metadata[messages.MetadataSenderVisitor])
	}
	if !strings.Contains(dispatched.Metadata[messages.MetadataSenderDisplay], "deploy (o/r@main) (workload via ") {
		t.Fatalf("sender_display = %q", dispatched.Metadata[messages.MetadataSenderDisplay])
	}
	if _, hasEmail := dispatched.Metadata[messages.MetadataSenderEmail]; hasEmail {
		t.Fatalf("sender_email should be unset for workload, got %q", dispatched.Metadata[messages.MetadataSenderEmail])
	}
	if strings.Contains(dispatched.DeliveryText, "fed+wl-") {
		t.Fatalf("DeliveryText leaked workload marker: %s", dispatched.DeliveryText)
	}

	// Agent replies into the DM; wait_for_messages returns it.
	if _, err := f.agentClient.Agents().SendOutboundMessage(ctx, f.agent.ID, &hubclient.OutboundMessageRequest{
		Recipient:      "user:" + workloadID,
		ConversationID: sendOut.ConversationID,
		Msg:            "ack to CI 1",
		Type:           messages.TypeReply,
	}); err != nil {
		t.Fatalf("agent reply 1: %v", err)
	}

	waitRes, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name: "wait_for_messages",
		Arguments: map[string]any{
			"conversation_id": sendOut.ConversationID,
			"cursor":          sendOut.Cursor,
			"timeout_seconds": 5,
		},
	})
	if err != nil || waitRes.IsError {
		t.Fatalf("wait_for_messages failed: err=%v res=%+v", err, waitRes)
	}
	var waitOut struct {
		Messages   []mcpserver.MessageDTO `json:"messages"`
		NextCursor string                 `json:"next_cursor"`
		TimedOut   bool                   `json:"timed_out"`
	}
	if err := json.Unmarshal([]byte(waitRes.Content[0].(*mcp.TextContent).Text), &waitOut); err != nil {
		t.Fatalf("unmarshal waitOut: %v", err)
	}
	if len(waitOut.Messages) != 1 || waitOut.Messages[0].Text != "ack to CI 1" {
		t.Fatalf("wait_for_messages = %+v, want 1 message 'ack to CI 1'", waitOut.Messages)
	}

	// events/stream delivers a subsequent agent reply.
	streamCtx, streamCancel := context.WithCancel(ctx)
	defer streamCancel()
	resp, sr := f.openEventsStream(t, streamCtx, ciToken, sendOut.ConversationID, waitOut.NextCursor)
	defer func() { _ = resp.Body.Close() }()

	first := readNonHeartbeatIntSSEFrame(t, sr, 5*time.Second, "active")
	if first.Method != "notifications/events/active" {
		t.Fatalf("expected active notification, got %+v", first)
	}
	if _, err := f.agentClient.Agents().SendOutboundMessage(ctx, f.agent.ID, &hubclient.OutboundMessageRequest{
		Recipient:      "user:" + workloadID,
		ConversationID: sendOut.ConversationID,
		Msg:            "ack to CI 2",
		Type:           messages.TypeReply,
	}); err != nil {
		t.Fatalf("agent reply 2: %v", err)
	}
	ev := readNonHeartbeatIntSSEFrame(t, sr, 10*time.Second, "event")
	if ev.Method != "notifications/events/event" || !strings.Contains(string(ev.Params), "ack to CI 2") {
		t.Fatalf("unexpected SSE event frame: %+v", ev)
	}
}
