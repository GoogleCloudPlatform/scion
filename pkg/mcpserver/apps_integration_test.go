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
	"database/sql"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/entc"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/artifactapps"
	"github.com/GoogleCloudPlatform/scion/pkg/mcpserver"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/google/uuid"
	"github.com/knadh/koanf/v2"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	_ "modernc.org/sqlite"
)

type integrationAppTransport struct {
	placement  artifactapps.TargetPlacement
	dispatched chan artifactapps.AppReferenceDelivery
}

func (r *integrationAppTransport) ResolveTarget(_ context.Context, projectID, agentID string) (artifactapps.TargetPlacement, error) {
	p := r.placement
	if p.ProjectID == "" {
		p.ProjectID = projectID
	}
	if p.AgentID == "" {
		p.AgentID = agentID
	}
	return p, nil
}

func (r *integrationAppTransport) DispatchReference(_ context.Context, ref artifactapps.AppReferenceDelivery) (artifactapps.DeliveryOutcome, error) {
	select {
	case r.dispatched <- ref:
	default:
	}
	return artifactapps.DeliveryOutcome{Kind: artifactapps.DeliveryAccepted}, nil
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func setHubExperiments(t *testing.T, ctx context.Context, st store.Store, ops *hub.OperationalSettings, overrides map[string]bool) {
	t.Helper()
	doc, err := json.Marshal(map[string]any{"overrides": overrides})
	if err != nil {
		t.Fatalf("marshal experiments: %v", err)
	}
	if _, err := st.UpsertHubSetting(ctx, "experiments", doc, "test", -1, "seeded"); err != nil {
		t.Fatalf("UpsertHubSetting(experiments): %v", err)
	}
	if _, err := ops.Refresh(ctx); err != nil {
		t.Fatalf("ops.Refresh: %v", err)
	}
}

func connectIntegrationMCPClient(t *testing.T, ctx context.Context, endpoint, bearer string, withUICap bool) *mcp.ClientSession {
	t.Helper()
	var clientOpts *mcp.ClientOptions
	if withUICap {
		caps := &mcp.ClientCapabilities{}
		caps.AddExtension(mcpserver.MCPAppsExtensionID, map[string]any{
			"mimeTypes": []string{mcpserver.MCPAppMIMEType},
		})
		clientOpts = &mcp.ClientOptions{Capabilities: caps}
	}
	cl := mcp.NewClient(&mcp.Implementation{Name: "mcp-apps-integration-client", Version: "1.0.0"}, clientOpts)
	hc := &http.Client{
		Transport: &headerRoundTripper{
			base:    http.DefaultTransport,
			headers: map[string]string{"Authorization": "Bearer " + bearer},
		},
	}
	sess, err := cl.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:   endpoint,
		HTTPClient: hc,
	}, nil)
	if err != nil {
		t.Fatalf("Connect(%s): %v", endpoint, err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	return sess
}

func newAppIntegrationHub(t *testing.T) (*hub.Server, store.Store, *hub.OperationalSettings) {
	t.Helper()
	ctx := context.Background()

	dbPath := filepath.Join(t.TempDir(), "hub.db")
	entClient, err := entc.OpenSQLite(dbPath, entc.PoolConfig{MaxOpenConns: 1})
	if err != nil {
		t.Fatalf("entc.OpenSQLite: %v", err)
	}
	if err := entc.AutoMigrate(ctx, entClient); err != nil {
		t.Fatalf("entc.AutoMigrate: %v", err)
	}
	st := entadapter.NewCompositeStore(entClient)
	t.Cleanup(func() { _ = st.Close() })

	srv, err := hub.New(hub.ServerConfig{
		Host:  "127.0.0.1",
		Port:  0,
		HubID: "mcp-apps-test-hub",
	}, st)
	if err != nil {
		t.Fatalf("hub.New: %v", err)
	}
	ep := hub.NewChannelEventPublisher()
	t.Cleanup(ep.Close)
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
	srv.SetEventPublisher(ep)
	srv.SetDispatcher(&noopMessageDispatcher{})

	ops := hub.NewOperationalSettings(st, koanf.New("."), koanf.New("."))
	if _, err := ops.Refresh(ctx); err != nil {
		t.Fatalf("ops.Refresh: %v", err)
	}
	srv.SetOperationalSettings(ops)
	return srv, st, ops
}

func TestMCPApps_Integration_EndToEndTwoViewersAndStatelessReplicas(t *testing.T) {
	ctx := context.Background()
	hubSrv, st, ops := newAppIntegrationHub(t)

	// Enable both hub.mcp_server and hub.artifacts_apps on the real Hub.
	setHubExperiments(t, ctx, st, ops, map[string]bool{
		experiments.MCPServer:     true,
		experiments.ArtifactsApps: true,
	})

	// Attach a real SQLite artifact store to the Hub.
	artDBPath := filepath.Join(t.TempDir(), "artifacts-mcp-apps.db")
	artDB, err := sql.Open("sqlite", "file:"+artDBPath+"?_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	artDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = artDB.Close() })

	artStore := artifacts.NewStore(artDB, "sqlite")
	if err := artStore.Init(ctx); err != nil {
		t.Fatalf("artStore.Init: %v", err)
	}
	hubSrv.SetArtifactStore(artStore)

	blobs, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, Bucket: "hub", LocalPath: t.TempDir()})
	if err != nil {
		t.Fatalf("storage.NewLocal: %v", err)
	}
	hubSrv.SetStorage(blobs)

	// Provision project, owning agent (analyst), and two distinct human viewers (Ada and Bo).
	projectID := uuid.NewString()
	agentID := uuid.NewString()
	adaID := uuid.NewString()
	boID := uuid.NewString()

	if err := st.CreateProject(ctx, &store.Project{
		ID:   projectID,
		Name: "Q4 Variance Project",
		Slug: "q4-variance-" + projectID[:8],
	}); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	if err := st.CreateAgent(ctx, &store.Agent{
		ID:              agentID,
		Slug:            "analyst",
		Name:            "analyst",
		ProjectID:       projectID,
		OwnerID:         adaID,
		CreatedBy:       adaID,
		RuntimeBrokerID: "broker-1",
		Phase:           "running",
		MessageMode:     "project",
		RunID:           "run-1",
	}); err != nil {
		t.Fatalf("CreateAgent: %v", err)
	}
	for _, u := range []*store.User{
		{ID: adaID, Email: "ada-" + adaID[:8] + "@example.com", DisplayName: "Ada Lovelace", Role: store.UserRoleMember, Status: store.UserStatusActive},
		{ID: boID, Email: "bo-" + boID[:8] + "@example.com", DisplayName: "Bo Reviewer", Role: store.UserRoleMember, Status: store.UserStatusActive},
	} {
		if err := st.CreateUser(ctx, u); err != nil {
			t.Fatalf("CreateUser(%s): %v", u.DisplayName, err)
		}
	}

	appRole, err := st.CreateRoleDefinition(ctx, &store.RoleDefinition{
		Name:        "app-invoker-" + projectID[:8],
		ScopeType:   store.RoleScopeProject,
		Permissions: []string{"artifact.read", "artifact.app.invoke", "artifact.app.respond", "agent.read", "agent.message"},
	})
	if err != nil {
		t.Fatalf("CreateRoleDefinition: %v", err)
	}
	for _, uid := range []string{adaID, boID} {
		if _, err := st.CreateRoleBinding(ctx, &store.RoleBinding{
			RoleDefinitionID: appRole.ID,
			PrincipalType:    store.RoleBindingPrincipalUser,
			PrincipalID:      uid,
			ScopeType:        store.RoleScopeProject,
			ScopeID:          projectID,
			CreatedBy:        adaID,
		}); err != nil {
			t.Fatalf("CreateRoleBinding(%s): %v", uid, err)
		}
	}

	// Record live delegation edge from Ada -> analyst so the Hub authorizes the
	// owning agent's artifact.read and artifact.app.respond calls.
	edge := &store.DelegationEdge{
		DelegatorType: store.DelegationPrincipalUser,
		DelegatorID:   adaID,
		DelegateType:  store.DelegationPrincipalAgent,
		DelegateID:    agentID,
		ScopeType:     store.RoleScopeProject,
		ScopeID:       projectID,
		Role:          string(hub.AgentRoleFull),
		Active:        true,
		EffectCeiling: store.EffectCeiling{Kind: store.EffectCeilingPrincipal},
		AuthorityProvenance: store.AuthorityProvenance{
			ProvenanceVersion:    store.ProvenanceVersionV1,
			SourceCredentialKind: store.SourceCredentialSession,
		},
	}
	if err := st.CreateDelegationEdge(ctx, edge); err != nil {
		t.Fatalf("CreateDelegationEdge: %v", err)
	}
	if _, err := st.UpsertHubSetting(ctx, "migration_delegation_edge_backfill_v1", json.RawMessage(`{"completed":true}`), "test", -1, "seeded"); err != nil {
		t.Fatalf("UpsertHubSetting(backfill): %v", err)
	}

	// Mint authenticated user JWTs for Ada and Bo, plus an agent token for analyst.
	adaJWT, _, err := hubSrv.GetUserTokenService().MintAccessToken(hub.UserTokenSubject{
		UserID:      adaID,
		Email:       "ada-" + adaID[:8] + "@example.com",
		DisplayName: "Ada Lovelace",
		Role:        store.UserRoleMember,
		ClientType:  hub.ClientTypeCLI,
	})
	if err != nil {
		t.Fatalf("MintAccessToken(Ada): %v", err)
	}
	boJWT, _, err := hubSrv.GetUserTokenService().MintAccessToken(hub.UserTokenSubject{
		UserID:      boID,
		Email:       "bo-" + boID[:8] + "@example.com",
		DisplayName: "Bo Reviewer",
		Role:        store.UserRoleMember,
		ClientType:  hub.ClientTypeCLI,
	})
	if err != nil {
		t.Fatalf("MintAccessToken(Bo): %v", err)
	}
	agentToken, agentCred, err := hubSrv.SignAgentToken(hub.AgentTokenGrant{
		AgentID:   agentID,
		ProjectID: projectID,
		Ancestry:  []string{adaID},
		Scopes: []hub.AgentTokenScope{
			hub.ScopeProjectRead,
			hub.ScopeProjectArtifactRead,
			hub.ScopeProjectArtifactAppRespond,
		},
	}, "run-1")
	if err != nil {
		t.Fatalf("SignAgentToken: %v", err)
	}
	if err := st.CreateAgentCredential(ctx, agentCred); err != nil {
		t.Fatalf("CreateAgentCredential: %v", err)
	}
	// Grant agent role permissions for artifact.read and artifact.app.respond in project.
	agentRole, err := st.CreateRoleDefinition(ctx, &store.RoleDefinition{
		Name:        "app-responder-" + projectID[:8],
		ScopeType:   store.RoleScopeProject,
		Permissions: []string{"artifact.read", "artifact.app.respond"},
	})
	if err != nil {
		t.Fatalf("CreateRoleDefinition(agent): %v", err)
	}
	if _, err := st.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: agentRole.ID,
		PrincipalType:    store.RoleBindingPrincipalAgent,
		PrincipalID:      agentID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          projectID,
		CreatedBy:        adaID,
	}); err != nil {
		t.Fatalf("CreateRoleBinding(agent): %v", err)
	}

	// Publish the Q4 Variance Dashboard interactive app version via the real artifact store.
	now := time.Now().UTC()
	artID := uuid.NewString()
	verID := uuid.NewString()
	contractJSON := `{"schemaVersion":1,"entry":"index.html","actions":[{"name":"explainVariance","label":"Explain variance","mode":"typed","input":{"quarter":{"kind":"enum","enum":["Q1","Q2","Q3","Q4"]}},"output":{"explanation":{"kind":"string","type":"string","maxLength":2000}}}]}`

	if err := artStore.CreatePending(ctx, &artifacts.Artifact{
		ID:        artID,
		ScopeKind: artifacts.ScopeKindProject,
		ScopeRef:  projectID,
		OwnerKind: artifacts.PrincipalKindAgent,
		OwnerRef:  agentID,
		Title:     "Q4 Variance Dashboard",
		CreatedAt: now,
		UpdatedAt: now,
	}, &artifacts.Version{
		ID:            verID,
		ArtifactID:    artID,
		Seq:           1,
		Kind:          artifacts.VersionKindPublish,
		EntryPath:     "index.html",
		CreatedByKind: artifacts.PrincipalKindAgent,
		CreatedByRef:  agentID,
		CreatedAt:     now,
		State:         artifacts.VersionStatePending,
	}, []artifacts.File{{
		VersionID: verID,
		Path:      "index.html",
		Size:      24,
		SHA256:    strings.Repeat("b", 64),
		MediaType: "text/html",
		Origin:    artifacts.FileOriginUpload,
	}}, nil); err != nil {
		t.Fatalf("CreatePending: %v", err)
	}
	claim, err := artStore.ClaimFinalize(ctx, artID, 1, now.Add(-time.Hour))
	if err != nil {
		t.Fatalf("ClaimFinalize: %v", err)
	}
	if _, _, err := artStore.FinalizeVersionWithApp(ctx, artID, 1, claim, nil, 0, &artifacts.AppVersionDecl{
		ProjectID:      projectID,
		OwnerAgentID:   agentID,
		ManifestDigest: "sha256-q4-variance-v1",
		ContractJSON:   contractJSON,
	}); err != nil {
		t.Fatalf("FinalizeVersionWithApp: %v", err)
	}

	// Configure a mock app reference transport on the Hub so the owning agent is
	// recognized as running and compatible without external broker infrastructure.
	transport := &integrationAppTransport{
		placement: artifactapps.TargetPlacement{
			ProjectID:  projectID,
			AgentID:    agentID,
			BrokerID:   "broker-1",
			RunID:      "run-1",
			Running:    true,
			Compatible: true,
		},
		dispatched: make(chan artifactapps.AppReferenceDelivery, 4),
	}
	hubSrv.SetArtifactAppTransport(transport)

	// Start TWO stateless MCP server replicas pointing at the same Hub.
	var logBuf lockedBuffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	ep1, _, cleanup1 := startMCPServerForModeWithOpts(t, ctx, modeEmbedded, hubSrv, nil, func(o *mcpserver.Options) {
		o.PublicURL = "https://scion.example.com/mcp"
		o.WebBaseURL = "https://scion.example.com"
		o.Logger = logger
		o.VerifyInteractiveHost = func(_ context.Context, _ *mcp.CallToolRequest) bool { return true }
	})
	t.Cleanup(cleanup1)

	ep2, _, cleanup2 := startMCPServerForModeWithOpts(t, ctx, modeEmbedded, hubSrv, nil, func(o *mcpserver.Options) {
		o.PublicURL = "https://scion.example.com/mcp"
		o.WebBaseURL = "https://scion.example.com"
		o.Logger = logger
		o.VerifyInteractiveHost = func(_ context.Context, _ *mcp.CallToolRequest) bool { return true }
	})
	t.Cleanup(cleanup2)

	// --- Check 1: Two distinct viewers (Ada & Bo) share identical cached ui://scion/app-shell bytes ---
	sessAda1 := connectIntegrationMCPClient(t, ctx, ep1, adaJWT, true)
	sessBo1 := connectIntegrationMCPClient(t, ctx, ep1, boJWT, true)

	shellAda, err := sessAda1.ReadResource(ctx, &mcp.ReadResourceParams{URI: mcpserver.MCPAppShellResourceURI})
	if err != nil {
		t.Fatalf("Ada ReadResource(app-shell): %v", err)
	}
	shellBo, err := sessBo1.ReadResource(ctx, &mcp.ReadResourceParams{URI: mcpserver.MCPAppShellResourceURI})
	if err != nil {
		t.Fatalf("Bo ReadResource(app-shell): %v", err)
	}
	if shellAda.Contents[0].Text != shellBo.Contents[0].Text {
		t.Fatal("cached ui://scion/app-shell bytes differed between Ada and Bo")
	}
	for _, secret := range []string{adaJWT, boJWT, adaID, boID, "Ada Lovelace", "Bo Reviewer", "ab1.", "/api/v1/artifacts/view/"} {
		if strings.Contains(shellAda.Contents[0].Text, secret) {
			t.Fatalf("ui://scion/app-shell leaked %q", secret)
		}
	}

	// --- Check 2: open_app fallback when host UI capability is absent ---
	sessAdaNoUI := connectIntegrationMCPClient(t, ctx, ep1, adaJWT, false)
	openRes, err := sessAdaNoUI.CallTool(ctx, &mcp.CallToolParams{
		Name:      "open_app",
		Arguments: map[string]any{"artifact_id": artID},
	})
	if err != nil {
		t.Fatalf("open_app(no-ui): %v", err)
	}
	if openRes.IsError {
		t.Fatalf("open_app(no-ui) returned IsError: %+v", openRes.Content)
	}
	wantWebURL := "https://scion.example.com/projects/" + projectID + "/artifacts/" + artID + "/v/1"
	openText := openRes.Content[0].(*mcp.TextContent).Text
	if !strings.Contains(openText, wantWebURL) {
		t.Fatalf("open_app fallback missing authenticated web URL %q: %s", wantWebURL, openText)
	}
	if strings.Contains(openText, "/api/v1/artifacts/view/") || strings.Contains(openText, "ab1.") || strings.Contains(openText, adaJWT) {
		t.Fatalf("open_app text leaked restricted data: %s", openText)
	}

	// --- Check 3: Stateless multi-replica app_load (replica 1) -> app_action (replica 2) -> owner respond -> app_wait (replica 2) ---
	mountID := "mcp-mount-ada-1"
	loadRes, err := sessAda1.CallTool(ctx, &mcp.CallToolParams{
		Name: "app_load",
		Arguments: map[string]any{
			"artifact_id": artID,
			"mount_id":    mountID,
		},
	})
	if err != nil {
		t.Fatalf("app_load: %v", err)
	}
	if loadRes.IsError {
		t.Fatalf("app_load returned IsError: %+v", loadRes.Content)
	}
	metaLoadJSON, err := json.Marshal(loadRes.Meta["scion/app"])
	if err != nil {
		t.Fatalf("marshal app_load _meta: %v", err)
	}
	var loaded mcpserver.AppLoadResult
	if err := json.Unmarshal(metaLoadJSON, &loaded); err != nil {
		t.Fatalf("unmarshal AppLoadResult: %v", err)
	}
	if !loaded.Enabled || !strings.HasPrefix(loaded.Binding, "ab1.") {
		t.Fatalf("unexpected AppLoadResult: enabled=%v bindingPrefix=%v", loaded.Enabled, strings.HasPrefix(loaded.Binding, "ab1."))
	}
	// Verify binding is NEVER in model-visible Content or StructuredContent.
	loadText := loadRes.Content[0].(*mcp.TextContent).Text
	loadSC, _ := json.Marshal(loadRes.StructuredContent)
	if strings.Contains(loadText, loaded.Binding) || strings.Contains(string(loadSC), loaded.Binding) {
		t.Fatal("app_load leaked signed binding into model-visible Content or StructuredContent")
	}

	// Connect Ada on REPLICA 2 to prove stateless cross-replica operation.
	sessAda2 := connectIntegrationMCPClient(t, ctx, ep2, adaJWT, true)
	opID := uuid.NewString()
	actionRes, err := sessAda2.CallTool(ctx, &mcp.CallToolParams{
		Name: "app_action",
		Arguments: map[string]any{
			"artifact_id":  artID,
			"binding":      loaded.Binding,
			"mount_id":     mountID,
			"operation_id": opID,
			"action":       "explainVariance",
			"input":        map[string]any{"quarter": "Q4"},
		},
	})
	if err != nil {
		t.Fatalf("app_action on replica 2: %v", err)
	}
	if actionRes.IsError {
		t.Fatalf("app_action on replica 2 returned IsError: %+v", actionRes.Content)
	}
	actionSC, _ := json.Marshal(actionRes.StructuredContent)
	var actionSummary mcpserver.AppActionToolSummary
	if err := json.Unmarshal(actionSC, &actionSummary); err != nil {
		t.Fatalf("unmarshal AppActionToolSummary: %v", err)
	}
	if actionSummary.RequestID == "" || actionSummary.State != "queued" {
		t.Fatalf("unexpected app_action summary: %+v", actionSummary)
	}

	// Claim and deliver the request via the store/agent API, then have the owning agent
	// fetch and respond with a private explanation.
	claimed, err := artStore.ClaimNextAppRequest(ctx, agentID, "run-1", "broker-1", 30*time.Second, time.Now().UTC())
	if err != nil || claimed == nil || claimed.ID != actionSummary.RequestID {
		t.Fatalf("ClaimNextAppRequest: claimed=%+v err=%v", claimed, err)
	}
	// Owning agent fetches the request (transitions claimed -> sent).
	fetchReq := httptest.NewRequest(http.MethodGet, "/api/v1/artifacts/"+artID+"/app/requests/"+actionSummary.RequestID, nil)
	fetchReq.Header.Set("X-Scion-Agent-Token", agentToken)
	fetchRec := httptest.NewRecorder()
	hubSrv.Handler().ServeHTTP(fetchRec, fetchReq)
	if fetchRec.Code != http.StatusOK {
		t.Fatalf("agent fetch status=%d body=%s", fetchRec.Code, fetchRec.Body.String())
	}

	privateExplanation := "Q4 actual was 120 seats vs plan 100 seats (+20 seats due to enterprise expansion)."
	respBody, _ := json.Marshal(map[string]any{
		"result": map[string]any{"explanation": privateExplanation},
	})
	respReq := httptest.NewRequest(http.MethodPost, "/api/v1/artifacts/"+artID+"/app/requests/"+actionSummary.RequestID+"/response", bytes.NewReader(respBody))
	respReq.Header.Set("X-Scion-Agent-Token", agentToken)
	respReq.Header.Set("Content-Type", "application/json")
	respRec := httptest.NewRecorder()
	hubSrv.Handler().ServeHTTP(respRec, respReq)
	if respRec.Code != http.StatusOK {
		t.Fatalf("agent respond status=%d body=%s", respRec.Code, respRec.Body.String())
	}

	// Ada calls app_wait on REPLICA 2 and receives the private result in _meta ONLY.
	waitRes, err := sessAda2.CallTool(ctx, &mcp.CallToolParams{
		Name: "app_wait",
		Arguments: map[string]any{
			"artifact_id": artID,
			"request_id":  actionSummary.RequestID,
			"after":       actionSummary.Revision,
		},
	})
	if err != nil {
		t.Fatalf("app_wait on replica 2: %v", err)
	}
	if waitRes.IsError {
		t.Fatalf("app_wait returned IsError: %+v", waitRes.Content)
	}
	waitText := waitRes.Content[0].(*mcp.TextContent).Text
	waitSC, _ := json.Marshal(waitRes.StructuredContent)
	if strings.Contains(waitText, privateExplanation) || strings.Contains(string(waitSC), privateExplanation) {
		t.Fatal("app_wait leaked private explanation into model-visible Content or StructuredContent")
	}
	metaWaitJSON, _ := json.Marshal(waitRes.Meta["scion/app"])
	if !strings.Contains(string(metaWaitJSON), privateExplanation) {
		t.Fatalf("app_wait missing private explanation in _meta[scion/app]: %s", string(metaWaitJSON))
	}

	// --- Check 4: Negative security checks ---
	// 4a. Wrong viewer (Bo) attempting to use Ada's signed binding -> rejected by Hub (403 invalid_binding).
	boActionRes, err := sessBo1.CallTool(ctx, &mcp.CallToolParams{
		Name: "app_action",
		Arguments: map[string]any{
			"artifact_id":  artID,
			"binding":      loaded.Binding,
			"mount_id":     mountID,
			"operation_id": uuid.NewString(),
			"action":       "explainVariance",
			"input":        map[string]any{"quarter": "Q4"},
		},
	})
	if err != nil {
		t.Fatalf("Bo app_action transport err: %v", err)
	}
	if !boActionRes.IsError {
		t.Fatal("Bo succeeded using Ada's signed binding, want rejection (IsError=true)")
	}

	// 4b. Bo attempting app_wait on Ada's private request -> rejected (404 not found).
	boWaitRes, err := sessBo1.CallTool(ctx, &mcp.CallToolParams{
		Name: "app_wait",
		Arguments: map[string]any{
			"artifact_id": artID,
			"request_id":  actionSummary.RequestID,
			"after":       0,
		},
	})
	if err != nil {
		t.Fatalf("Bo app_wait transport err: %v", err)
	}
	if !boWaitRes.IsError {
		t.Fatal("Bo read Ada's private app request via app_wait, want rejection")
	}

	// 4c. Tampered binding -> rejected by Hub.
	tamperedRes, err := sessAda2.CallTool(ctx, &mcp.CallToolParams{
		Name: "app_action",
		Arguments: map[string]any{
			"artifact_id":  artID,
			"binding":      loaded.Binding + "tampered",
			"mount_id":     mountID,
			"operation_id": uuid.NewString(),
			"action":       "explainVariance",
			"input":        map[string]any{"quarter": "Q4"},
		},
	})
	if err != nil {
		t.Fatalf("tampered app_action transport err: %v", err)
	}
	if !tamperedRes.IsError {
		t.Fatal("tampered binding accepted, want rejection")
	}

	// 4d. Expired / invalid credential -> rejected at MCP HTTP front door with 401.
	badReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, ep2, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	badReq.Header.Set("Authorization", "Bearer scion_pat_expired_or_invalid")
	badReq.Header.Set("Content-Type", "application/json")
	badReq.Header.Set("Accept", "application/json, text/event-stream")
	badResp, err := http.DefaultClient.Do(badReq)
	if err != nil {
		t.Fatalf("bad cred request: %v", err)
	}
	_ = badResp.Body.Close()
	if badResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expired/invalid credential status = %d, want 401", badResp.StatusCode)
	}

	// --- Check 5: Zero app data leaked into MCP conversation resources or audit logs ---
	convRes, err := sessAda1.CallTool(ctx, &mcp.CallToolParams{
		Name:      "list_conversations",
		Arguments: map[string]any{"project": projectID},
	})
	if err != nil {
		t.Fatalf("list_conversations: %v", err)
	}
	convText := convRes.Content[0].(*mcp.TextContent).Text
	if strings.Contains(convText, privateExplanation) || strings.Contains(convText, actionSummary.RequestID) {
		t.Fatal("private app request/result leaked into MCP list_conversations")
	}

	logs := logBuf.String()
	for _, secret := range []string{adaJWT, boJWT, loaded.Binding, privateExplanation} {
		if strings.Contains(logs, secret) {
			t.Fatalf("sensitive value %q leaked into MCP audit logs", secret)
		}
	}

	// --- Check 6: Disabling hub.artifacts_apps immediately refuses app tools and hides them ---
	setHubExperiments(t, ctx, st, ops, map[string]bool{
		experiments.MCPServer:     true,
		experiments.ArtifactsApps: false,
	})
	if _, err := sessAda1.CallTool(ctx, &mcp.CallToolParams{
		Name:      "open_app",
		Arguments: map[string]any{"artifact_id": artID},
	}); err == nil {
		t.Fatal("open_app succeeded after disabling hub.artifacts_apps, want error")
	}
	toolsAfterDisable, err := sessAda1.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools after disable: %v", err)
	}
	if len(toolsAfterDisable.Tools) != 5 {
		t.Fatalf("ListTools after disabling hub.artifacts_apps = %d, want 5", len(toolsAfterDisable.Tools))
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func connectIntegrationMCPClientWithHeader(t *testing.T, ctx context.Context, endpoint, headerName, headerVal string, withUICap bool) *mcp.ClientSession {
	t.Helper()
	var clientOpts *mcp.ClientOptions
	if withUICap {
		caps := &mcp.ClientCapabilities{}
		caps.AddExtension(mcpserver.MCPAppsExtensionID, map[string]any{
			"mimeTypes": []string{mcpserver.MCPAppMIMEType},
		})
		clientOpts = &mcp.ClientOptions{Capabilities: caps}
	}
	cl := mcp.NewClient(&mcp.Implementation{Name: "mcp-apps-standalone-client", Version: "1.0.0"}, clientOpts)
	hc := &http.Client{
		Transport: &headerRoundTripper{
			base:    http.DefaultTransport,
			headers: map[string]string{headerName: headerVal},
		},
	}
	sess, err := cl.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:   endpoint,
		HTTPClient: hc,
	}, nil)
	if err != nil {
		t.Fatalf("Connect(%s): %v", endpoint, err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	return sess
}

func sortedToolNames(t *testing.T, ctx context.Context, sess *mcp.ClientSession) []string {
	t.Helper()
	res, err := sess.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	names := make([]string, 0, len(res.Tools))
	for _, tool := range res.Tools {
		names = append(names, tool.Name)
	}
	slices.Sort(names)
	return names
}

func sortedResourceURIs(t *testing.T, ctx context.Context, sess *mcp.ClientSession) []string {
	t.Helper()
	res, err := sess.ListResources(ctx, nil)
	if err != nil {
		t.Fatalf("ListResources: %v", err)
	}
	uris := make([]string, 0, len(res.Resources))
	for _, r := range res.Resources {
		uris = append(uris, r.URI)
	}
	slices.Sort(uris)
	return uris
}

func TestMCPApps_Standalone_ExperimentAllowlistAndVisibility(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	const (
		issuerURL = "https://idp-mcp-apps-standalone.example.com"
		audience  = "https://hub-mcp-apps-standalone.example.com"
		kid       = "mcp-apps-standalone-kid-1"
	)

	privKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey: %v", err)
	}
	jwk := jose.JSONWebKey{Key: &privKey.PublicKey, KeyID: kid, Algorithm: string(jose.RS256), Use: "sig"}
	jwksBytes, err := json.Marshal(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{jwk}})
	if err != nil {
		t.Fatalf("marshal jwks: %v", err)
	}
	jwksTS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(jwksBytes)
	}))
	defer jwksTS.Close()

	dbPath := filepath.Join(t.TempDir(), "hub-standalone-apps.db")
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
		Host:  "127.0.0.1",
		Port:  0,
		HubID: "mcp-apps-standalone-hub",
		Federation: config.FederationConfig{
			Enabled: true,
			TrustedIssuers: []config.TrustedIssuerConfig{
				{
					IssuerURL:          issuerURL,
					IssuerType:         "user",
					JWKSURL:            jwksTS.URL,
					ExpectedAudience:   audience,
					AllowVisitorGrants: true,
				},
			},
		},
	}, st)
	if err != nil {
		t.Fatalf("hub.New: %v", err)
	}
	t.Cleanup(func() { _ = hubSrv.Shutdown(context.Background()) })

	ops := hub.NewOperationalSettings(st, koanf.New("."), koanf.New("."))
	if _, err := ops.Refresh(ctx); err != nil {
		t.Fatalf("ops.Refresh: %v", err)
	}
	hubSrv.SetOperationalSettings(ops)

	// Provision a regular authenticated user.
	userID := uuid.NewString()
	userEmail := "standalone-" + userID[:8] + "@example.com"
	if err := st.CreateUser(ctx, &store.User{
		ID:          userID,
		Email:       userEmail,
		DisplayName: "Standalone User",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
	}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	userJWT, _, err := hubSrv.GetUserTokenService().MintAccessToken(hub.UserTokenSubject{
		UserID:      userID,
		Email:       userEmail,
		DisplayName: "Standalone User",
		Role:        store.UserRoleMember,
		ClientType:  hub.ClientTypeCLI,
	})
	if err != nil {
		t.Fatalf("MintAccessToken: %v", err)
	}

	// Provision a linked federated visitor.
	iss := issuerURL
	visitorEmail := "visitor-apps@corp.example.com"
	fedUser := &store.User{
		DisplayName:    "Apps Visitor",
		Kind:           store.UserKindFederated,
		Status:         store.UserStatusActive,
		HomeIssuer:     &iss,
		FederatedEmail: &visitorEmail,
	}
	if err := st.CreateFederatedUser(ctx, fedUser); err != nil {
		t.Fatalf("CreateFederatedUser: %v", err)
	}
	if _, err := st.LinkFederatedIdentity(ctx, fedUser.ID, issuerURL, "sub-apps-visitor", visitorEmail); err != nil {
		t.Fatalf("LinkFederatedIdentity: %v", err)
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: privKey}, (&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", kid))
	if err != nil {
		t.Fatalf("jose.NewSigner: %v", err)
	}
	now := time.Now()
	visitorJWT, err := jwt.Signed(signer).Claims(map[string]any{
		"iss":            issuerURL,
		"sub":            "sub-apps-visitor",
		"aud":            audience,
		"iat":            now.Unix(),
		"exp":            now.Add(time.Hour).Unix(),
		"email":          visitorEmail,
		"email_verified": true,
		"name":           "Apps Visitor",
	}).Serialize()
	if err != nil {
		t.Fatalf("sign visitor JWT: %v", err)
	}

	setHubExperiments(t, ctx, st, ops, map[string]bool{
		experiments.FederationProjectVisitors: true,
		experiments.MCPServer:                 true,
		experiments.ArtifactsApps:             true,
	})

	standaloneEP, _, stopStandalone := startMCPServerForModeWithOpts(t, ctx, modeStandalone, hubSrv, nil, nil)
	defer stopStandalone()

	embeddedEP, _, stopEmbedded := startMCPServerForModeWithOpts(t, ctx, modeEmbedded, hubSrv, nil, nil)
	defer stopEmbedded()

	t.Run("both_enabled_exposes_open_app_and_shell_resource", func(t *testing.T) {
		sess := connectIntegrationMCPClient(t, ctx, standaloneEP, userJWT, true)

		tools := sortedToolNames(t, ctx, sess)
		if !slices.Contains(tools, "find_app") {
			t.Fatalf("standalone ListTools missing find_app when hub.artifacts_apps is enabled; got %v", tools)
		}
		if !slices.Contains(tools, "open_app") {
			t.Fatalf("standalone ListTools missing open_app when hub.artifacts_apps is enabled; got %v", tools)
		}
		if !slices.Contains(tools, "open_app_in_panel") {
			t.Fatalf("standalone ListTools missing open_app_in_panel when hub.artifacts_apps is enabled; got %v", tools)
		}
		if !slices.Contains(tools, "open_app_fullscreen") {
			t.Fatalf("standalone ListTools missing open_app_fullscreen when hub.artifacts_apps is enabled; got %v", tools)
		}
		if !slices.Contains(tools, "scion_apps") {
			t.Fatalf("standalone ListTools missing scion_apps when hub.artifacts_apps is enabled; got %v", tools)
		}
		if !slices.Contains(tools, "app_select") {
			t.Fatalf("standalone ListTools missing app_select when hub.artifacts_apps is enabled; got %v", tools)
		}
		if !slices.Contains(tools, "app_recent_checks") {
			t.Fatalf("standalone ListTools missing app_recent_checks when hub.artifacts_apps is enabled; got %v", tools)
		}
		if len(tools) != 15 {
			t.Fatalf("standalone ListTools count = %d (%v), want 15", len(tools), tools)
		}

		resources := sortedResourceURIs(t, ctx, sess)
		if !slices.Contains(resources, mcpserver.MCPAppShellResourceURI) {
			t.Fatalf("standalone ListResources missing %s; got %v", mcpserver.MCPAppShellResourceURI, resources)
		}

		shellRes, err := sess.ReadResource(ctx, &mcp.ReadResourceParams{URI: mcpserver.MCPAppShellResourceURI})
		if err != nil {
			t.Fatalf("ReadResource(%s): %v", mcpserver.MCPAppShellResourceURI, err)
		}
		if len(shellRes.Contents) != 1 || shellRes.Contents[0].MIMEType != mcpserver.MCPAppMIMEType {
			t.Fatalf("unexpected shell resource contents: %+v", shellRes.Contents)
		}
	})

	t.Run("artifacts_apps_off_hides_app_tools_and_shell", func(t *testing.T) {
		setHubExperiments(t, ctx, st, ops, map[string]bool{
			experiments.FederationProjectVisitors: true,
			experiments.MCPServer:                 true,
			experiments.ArtifactsApps:             false,
		})
		t.Cleanup(func() {
			setHubExperiments(t, ctx, st, ops, map[string]bool{
				experiments.FederationProjectVisitors: true,
				experiments.MCPServer:                 true,
				experiments.ArtifactsApps:             true,
			})
			time.Sleep(15 * time.Millisecond)
		})
		// Wait past the 5ms standalone ExperimentCacheTTL.
		time.Sleep(15 * time.Millisecond)

		sess := connectIntegrationMCPClient(t, ctx, standaloneEP, userJWT, true)

		tools := sortedToolNames(t, ctx, sess)
		if slices.Contains(tools, "find_app") {
			t.Fatalf("standalone ListTools exposed find_app when hub.artifacts_apps is off; got %v", tools)
		}
		if slices.Contains(tools, "open_app") {
			t.Fatalf("standalone ListTools exposed open_app when hub.artifacts_apps is off; got %v", tools)
		}
		if len(tools) != 5 {
			t.Fatalf("standalone ListTools count = %d (%v), want 5", len(tools), tools)
		}

		resources := sortedResourceURIs(t, ctx, sess)
		if slices.Contains(resources, mcpserver.MCPAppShellResourceURI) {
			t.Fatalf("standalone ListResources exposed %s when hub.artifacts_apps is off; got %v", mcpserver.MCPAppShellResourceURI, resources)
		}

		if _, err := sess.ReadResource(ctx, &mcp.ReadResourceParams{URI: mcpserver.MCPAppShellResourceURI}); err == nil {
			t.Fatalf("ReadResource(%s) succeeded while hub.artifacts_apps is off, want error", mcpserver.MCPAppShellResourceURI)
		}
		if _, err := sess.CallTool(ctx, &mcp.CallToolParams{
			Name:      "open_app",
			Arguments: map[string]any{"artifact_id": uuid.NewString()},
		}); err == nil {
			t.Fatal("CallTool(open_app) succeeded while hub.artifacts_apps is off, want error")
		}
	})

	t.Run("lookup_error_fails_closed", func(t *testing.T) {
		errEP, _, stopErr := startMCPServerForModeWithOpts(t, ctx, modeStandalone, hubSrv, func(base http.RoundTripper) http.RoundTripper {
			return roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/api/v1/experiments" && r.URL.Query().Get("name") == experiments.ArtifactsApps {
					return &http.Response{
						StatusCode: http.StatusInternalServerError,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       http.NoBody,
						Request:    r,
					}, nil
				}
				return base.RoundTrip(r)
			})
		}, nil)
		defer stopErr()

		sess := connectIntegrationMCPClient(t, ctx, errEP, userJWT, true)

		tools := sortedToolNames(t, ctx, sess)
		if slices.Contains(tools, "find_app") {
			t.Fatalf("standalone ListTools exposed find_app when hub.artifacts_apps is off; got %v", tools)
		}
		if slices.Contains(tools, "open_app") {
			t.Fatalf("standalone ListTools exposed open_app when lookup errored; got %v", tools)
		}
		if len(tools) != 5 {
			t.Fatalf("standalone ListTools count = %d (%v), want 5", len(tools), tools)
		}

		resources := sortedResourceURIs(t, ctx, sess)
		if slices.Contains(resources, mcpserver.MCPAppShellResourceURI) {
			t.Fatalf("standalone ListResources exposed %s when lookup errored; got %v", mcpserver.MCPAppShellResourceURI, resources)
		}
		if _, err := sess.ReadResource(ctx, &mcp.ReadResourceParams{URI: mcpserver.MCPAppShellResourceURI}); err == nil {
			t.Fatalf("ReadResource(%s) succeeded when lookup errored, want error", mcpserver.MCPAppShellResourceURI)
		}
		if _, err := sess.CallTool(ctx, &mcp.CallToolParams{
			Name:      "open_app",
			Arguments: map[string]any{"artifact_id": uuid.NewString()},
		}); err == nil {
			t.Fatal("CallTool(open_app) succeeded when lookup errored, want error")
		}
	})

	t.Run("unknown_experiment_name_denied_with_400", func(t *testing.T) {
		callers := []struct {
			name   string
			header string
			value  string
		}{
			{"user", "Authorization", "Bearer " + userJWT},
			{"visitor", mcpserver.HeaderFederationToken, visitorJWT},
		}
		for _, c := range callers {
			for _, badName := range []string{"hub.unknown_experiment", "hub.conduit"} {
				req := httptest.NewRequest(http.MethodGet, "/api/v1/experiments?name="+badName, nil)
				req.Header.Set(c.header, c.value)
				rec := httptest.NewRecorder()
				hubSrv.Handler().ServeHTTP(rec, req)
				if rec.Code != http.StatusBadRequest {
					t.Errorf("%s ?name=%s: status = %d, want 400 (body=%s)", c.name, badName, rec.Code, rec.Body.String())
				}
			}
		}

		// Bare GET /api/v1/experiments remains 403 for visitors.
		req := httptest.NewRequest(http.MethodGet, "/api/v1/experiments", nil)
		req.Header.Set(mcpserver.HeaderFederationToken, visitorJWT)
		rec := httptest.NewRecorder()
		hubSrv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("visitor bare GET /api/v1/experiments status = %d, want 403 (body=%s)", rec.Code, rec.Body.String())
		}
	})

	t.Run("visitor_visibility_unchanged_between_embedded_and_standalone", func(t *testing.T) {
		for _, appsOn := range []bool{true, false} {
			setHubExperiments(t, ctx, st, ops, map[string]bool{
				experiments.FederationProjectVisitors: true,
				experiments.MCPServer:                 true,
				experiments.ArtifactsApps:             appsOn,
			})
			time.Sleep(15 * time.Millisecond)

			embSess := connectIntegrationMCPClientWithHeader(t, ctx, embeddedEP, mcpserver.HeaderFederationToken, visitorJWT, true)
			stdSess := connectIntegrationMCPClientWithHeader(t, ctx, standaloneEP, mcpserver.HeaderFederationToken, visitorJWT, true)

			embTools := sortedToolNames(t, ctx, embSess)
			stdTools := sortedToolNames(t, ctx, stdSess)
			if !slices.Equal(embTools, stdTools) {
				t.Fatalf("appsOn=%v: visitor tools mismatch: embedded=%v standalone=%v", appsOn, embTools, stdTools)
			}

			embResources := sortedResourceURIs(t, ctx, embSess)
			stdResources := sortedResourceURIs(t, ctx, stdSess)
			if !slices.Equal(embResources, stdResources) {
				t.Fatalf("appsOn=%v: visitor resources mismatch: embedded=%v standalone=%v", appsOn, embResources, stdResources)
			}
		}
	})
}
