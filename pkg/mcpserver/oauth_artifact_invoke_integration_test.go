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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/artifactapps"
	"github.com/GoogleCloudPlatform/scion/pkg/mcpserver"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMCPApps_Integration_OAuthInteractiveScopeEndToEnd(t *testing.T) {
	ctx := context.Background()
	const (
		publicURL         = "https://mcp.example.com/mcp"
		clientID          = "mcp-apps-oauth-interact-client"
		untrustedClientID = "mcp-apps-oauth-untrusted-static"
		redirectURI       = "http://127.0.0.1:41239/callback"
	)

	hubSrv, unverifiedMCPSrv, st, ops := newOAuthIntegrationStack(t, publicURL, []config.MCPOAuthStaticClientConfig{
		{
			ClientID:      clientID,
			ClientName:    "MCP Apps Interactive OAuth Host",
			RedirectURIs:  []string{"http://127.0.0.1/callback"},
			AllowedScopes: []string{"mcp:artifact:read", "mcp:artifact:invoke"},
		},
		{
			ClientID:      untrustedClientID,
			ClientName:    "Narrow Static Client (Preview Only)",
			RedirectURIs:  []string{"http://127.0.0.1/callback"},
			AllowedScopes: []string{"mcp:messaging", "mcp:artifact:read"},
		},
	})
	setHubExperiments(t, ctx, st, ops, map[string]bool{
		experiments.MCPServer:     true,
		experiments.MCPOAuth:      true,
		experiments.ArtifactsApps: true,
	})
	artStore := attachArtifactStoreForTest(t, hubSrv)

	projectID := uuid.NewString()
	otherProjectID := uuid.NewString()
	agentID := uuid.NewString()
	adaID := uuid.NewString()
	bobID := uuid.NewString()

	for _, p := range []*store.Project{
		{ID: projectID, Name: "Interactive App Project", Slug: "interact-proj-" + projectID[:8]},
		{ID: otherProjectID, Name: "Other Project", Slug: "other-proj-" + otherProjectID[:8]},
	} {
		if err := st.CreateProject(ctx, p); err != nil {
			t.Fatalf("CreateProject(%s): %v", p.Name, err)
		}
	}
	if err := st.CreateAgent(ctx, &store.Agent{
		ID:              agentID,
		Slug:            "status-owner",
		Name:            "Status Owner",
		ProjectID:       projectID,
		OwnerID:         adaID,
		CreatedBy:       adaID,
		RuntimeBrokerID: "broker-1",
		Phase:           "running",
		MessageMode:     store.MessageModeProject,
		RunID:           "run-1",
	}); err != nil {
		t.Fatalf("CreateAgent: %v", err)
	}
	for _, u := range []*store.User{
		{ID: adaID, Email: "ada-" + adaID[:8] + "@example.com", DisplayName: "Ada Lovelace", Role: store.UserRoleMember, Status: store.UserStatusActive, Kind: store.UserKindHuman},
		{ID: bobID, Email: "bob-" + bobID[:8] + "@example.com", DisplayName: "Bob Viewer", Role: store.UserRoleMember, Status: store.UserStatusActive, Kind: store.UserKindHuman},
	} {
		if err := st.CreateUser(ctx, u); err != nil {
			t.Fatalf("CreateUser(%s): %v", u.DisplayName, err)
		}
	}

	appRole, err := st.CreateRoleDefinition(ctx, &store.RoleDefinition{
		Name:        "app-oauth-invoker-" + projectID[:8],
		ScopeType:   store.RoleScopeProject,
		Permissions: []string{"project.read", "artifact.read", "artifact.app.invoke", "artifact.app.respond", "agent.read", "agent.message"},
	})
	if err != nil {
		t.Fatalf("CreateRoleDefinition: %v", err)
	}
	for _, uid := range []string{adaID, bobID} {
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
	if _, err := st.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: appRole.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      adaID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          otherProjectID,
		CreatedBy:        adaID,
	}); err != nil {
		t.Fatalf("CreateRoleBinding(otherProject): %v", err)
	}

	if err := st.CreateDelegationEdge(ctx, &store.DelegationEdge{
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
	}); err != nil {
		t.Fatalf("CreateDelegationEdge: %v", err)
	}
	if _, err := st.UpsertHubSetting(ctx, "migration_delegation_edge_backfill_v1", json.RawMessage(`{"completed":true}`), "test", -1, "seeded"); err != nil {
		t.Fatalf("UpsertHubSetting(backfill): %v", err)
	}
	if _, err := st.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: appRole.ID,
		PrincipalType:    store.RoleBindingPrincipalAgent,
		PrincipalID:      agentID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          projectID,
		CreatedBy:        adaID,
	}); err != nil {
		t.Fatalf("CreateRoleBinding(agent): %v", err)
	}

	transport := &countingAppTransport{
		placement:  artifactapps.TargetPlacement{AgentID: agentID, ProjectID: projectID, RunID: "run-1", BrokerID: "broker-1", Running: true, Compatible: true},
		dispatched: make(chan artifactapps.AppReferenceDelivery, 8),
	}
	hubSrv.SetArtifactAppTransport(transport)

	// Mint session JWTs strictly for the OAuth browser consent step.
	adaJWT, _, err := hubSrv.GetUserTokenService().MintAccessToken(hub.UserTokenSubject{
		UserID:      adaID,
		Email:       "ada-" + adaID[:8] + "@example.com",
		DisplayName: "Ada Lovelace",
		Role:        store.UserRoleMember,
		ClientType:  hub.ClientTypeCLI,
	})
	if err != nil {
		t.Fatalf("MintAccessToken(ada): %v", err)
	}
	bobJWT, _, err := hubSrv.GetUserTokenService().MintAccessToken(hub.UserTokenSubject{
		UserID:      bobID,
		Email:       "bob-" + bobID[:8] + "@example.com",
		DisplayName: "Bob Viewer",
		Role:        store.UserRoleMember,
		ClientType:  hub.ClientTypeCLI,
	})
	if err != nil {
		t.Fatalf("MintAccessToken(bob): %v", err)
	}

	// Mint owner agent JWT for real owner fetch + respond.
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

	// Publish v1 of an interactive artifact app with a declared zero-input action.
	now := time.Now().UTC()
	artID := uuid.NewString()
	verID := uuid.NewString()
	contractJSON := `{"schemaVersion":1,"entry":"index.html","actions":[{"name":"checkStatus","label":"Check status","mode":"typed","input":{},"output":{"receipt":{"kind":"string","type":"string","maxLength":2000}}}]}`

	if err := artStore.CreatePending(ctx, &artifacts.Artifact{
		ID:        artID,
		ScopeKind: artifacts.ScopeKindProject,
		ScopeRef:  projectID,
		OwnerKind: artifacts.PrincipalKindAgent,
		OwnerRef:  agentID,
		Title:     "OAuth Interactive Status App",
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
		SHA256:    strings.Repeat("d", 64),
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
		ManifestDigest: strings.Repeat("e", 64),
		ContractJSON:   contractJSON,
	}); err != nil {
		t.Fatalf("FinalizeVersionWithApp: %v", err)
	}

	// Construct an explicitly verified interactive host MCP server alongside the
	// default fail-closed (nil VerifyInteractiveHost) server from newOAuthIntegrationStack.
	verifiedBackend := mcpserver.NewBackend(mcpserver.BackendOptions{
		Transport: &mcpserver.InProcessTransport{Handler: hubSrv.Handler()},
		ExperimentChecker: func(_ context.Context, _ mcpserver.Credential, name string) (bool, error) {
			return hubSrv.ExperimentEnabled(name), nil
		},
		DisableTransportAuth: true,
	})
	mcpSrv, err := mcpserver.New(mcpserver.Options{
		Path:      "/mcp",
		PublicURL: publicURL,
		Backend:   verifiedBackend,
		VerifyInteractiveHost: func(_ context.Context, _ *mcp.CallToolRequest) bool {
			return true
		},
	})
	if err != nil {
		t.Fatalf("mcpserver.New(verified): %v", err)
	}

	unverifiedMCPHTTP := httptest.NewServer(unverifiedMCPSrv.Handler())
	t.Cleanup(unverifiedMCPHTTP.Close)

	mcpHTTP := httptest.NewServer(mcpSrv.Handler())
	t.Cleanup(mcpHTTP.Close)
	mcpEndpoint := mcpHTTP.URL + "/mcp"

	// 1. Unpaired mcp:artifact:invoke alone is rejected at /oauth/authorize with invalid_scope.
	unpairedQ := url.Values{
		"response_type":         {"code"},
		"client_id":             {clientID},
		"redirect_uri":          {redirectURI},
		"code_challenge":        {"E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"},
		"code_challenge_method": {"S256"},
		"resource":              {publicURL},
		"scope":                 {"mcp:artifact:invoke"},
		"state":                 {"s-unpaired"},
	}
	unpairedReq := httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+unpairedQ.Encode(), nil)
	unpairedReq.Header.Set("Authorization", "Bearer "+adaJWT)
	unpairedRec := httptest.NewRecorder()
	hubSrv.Handler().ServeHTTP(unpairedRec, unpairedReq)
	if unpairedRec.Code != http.StatusFound {
		t.Fatalf("unpaired invoke authorize: status=%d, want 302", unpairedRec.Code)
	}
	if u, _ := url.Parse(unpairedRec.Header().Get("Location")); u.Query().Get("error") != "invalid_scope" {
		t.Fatalf("unpaired invoke authorize redirect = %q, want error=invalid_scope", unpairedRec.Header().Get("Location"))
	}

	// 1b. Narrow static clients whose AllowedScopes omit mcp:artifact:invoke
	//     cannot obtain mcp:artifact:invoke and remain preview-only.
	untrustedQ := url.Values{
		"response_type":         {"code"},
		"client_id":             {untrustedClientID},
		"redirect_uri":          {redirectURI},
		"code_challenge":        {"E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"},
		"code_challenge_method": {"S256"},
		"resource":              {publicURL},
		"scope":                 {"mcp:artifact:read mcp:artifact:invoke"},
		"state":                 {"s-untrusted"},
	}
	untrustedReq := httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+untrustedQ.Encode(), nil)
	untrustedReq.Header.Set("Authorization", "Bearer "+adaJWT)
	untrustedRec := httptest.NewRecorder()
	hubSrv.Handler().ServeHTTP(untrustedRec, untrustedReq)
	if untrustedRec.Code != http.StatusFound {
		t.Fatalf("narrow static client authorize: status=%d, want 302", untrustedRec.Code)
	}
	if u, _ := url.Parse(untrustedRec.Header().Get("Location")); u.Query().Get("error") != "invalid_scope" {
		t.Fatalf("narrow static client authorize redirect = %q, want error=invalid_scope", untrustedRec.Header().Get("Location"))
	}

	// DCR registering with read+invoke retains both as its upper bound (registration alone grants no access).
	dcrBody := `{"client_name":"Dynamic DCR Host","redirect_uris":["http://127.0.0.1/callback"],"scope":"mcp:artifact:read mcp:artifact:invoke"}`
	dcrReq := httptest.NewRequest(http.MethodPost, "/oauth/register", strings.NewReader(dcrBody))
	dcrReq.Header.Set("Content-Type", "application/json")
	dcrRec := httptest.NewRecorder()
	mcpSrv.Handler().ServeHTTP(dcrRec, dcrReq)
	if dcrRec.Code != http.StatusCreated {
		t.Fatalf("DCR register status=%d, want 201: %s", dcrRec.Code, dcrRec.Body.String())
	}
	var dcrResp struct {
		ClientID string `json:"client_id"`
		Scope    string `json:"scope"`
	}
	if err := json.Unmarshal(dcrRec.Body.Bytes(), &dcrResp); err != nil {
		t.Fatalf("decode DCR response: %v", err)
	}
	if dcrResp.Scope != "mcp:artifact:read mcp:artifact:invoke" {
		t.Fatalf("DCR registered scope = %q, want %q", dcrResp.Scope, "mcp:artifact:read mcp:artifact:invoke")
	}

	// 2. Preview-only mcp:artifact:read: open_app works; app_load/app_action/app_recent_checks/app_wait get 403 insufficient_scope.
	previewTok := runOAuthFlowForTest(t, hubSrv, mcpSrv, adaJWT, clientID, redirectURI, publicURL, "mcp:artifact:read", "project", projectID)
	previewSess := connectIntegrationMCPClient(t, ctx, mcpEndpoint, previewTok.AccessToken, true)
	if openRes, err := previewSess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "open_app",
		Arguments: map[string]any{"artifact_id": artID},
	}); err != nil || openRes.IsError {
		t.Fatalf("preview-only open_app failed: err=%v res=%+v", err, openRes)
	}
	for i, toolName := range []string{"app_load", "app_action", "app_recent_checks", "app_wait"} {
		rec := postMCPJSONRPC(mcpSrv, previewTok.AccessToken, map[string]any{
			"jsonrpc": "2.0", "id": 10 + i, "method": "tools/call",
			"params": map[string]any{"name": toolName, "arguments": map[string]any{"artifact_id": artID}},
		})
		if rec.Code != http.StatusForbidden {
			t.Fatalf("preview-only %s: got HTTP %d, want 403", toolName, rec.Code)
		}
		if www := rec.Header().Get("WWW-Authenticate"); !strings.Contains(www, `error="insufficient_scope"`) || !strings.Contains(www, `scope="mcp:artifact:read mcp:artifact:invoke"`) {
			t.Fatalf("preview-only %s: unexpected WWW-Authenticate %q", toolName, www)
		}
	}
	// Direct Hub REST /app/load with preview-only token is also denied (403).
	directPreviewReq := httptest.NewRequest(http.MethodPost, "/api/v1/artifacts/"+artID+"/app/load", strings.NewReader(`{"seq":1,"mountId":"m-direct","surface":"web"}`))
	directPreviewReq.Header.Set("Authorization", "Bearer "+previewTok.AccessToken)
	directPreviewReq.Header.Set("Content-Type", "application/json")
	directPreviewRec := httptest.NewRecorder()
	hubSrv.Handler().ServeHTTP(directPreviewRec, directPreviewReq)
	if directPreviewRec.Code != http.StatusForbidden {
		t.Fatalf("direct Hub /app/load with preview-only token: got %d, want 403: %s", directPreviewRec.Code, directPreviewRec.Body.String())
	}

	// 3. Pair-only OAuth consent ("mcp:artifact:read mcp:artifact:invoke", NO mcp:messaging):
	//    Full end-to-end: open_app -> app_load -> app_action -> real owner fetch/respond -> app_wait -> remount -> app_recent_checks -> inspect!
	adaPairTok := runOAuthFlowForTest(t, hubSrv, mcpSrv, adaJWT, clientID, redirectURI, publicURL, "mcp:artifact:read mcp:artifact:invoke", "project", projectID)
	if adaPairTok.Scope != "mcp:artifact:read mcp:artifact:invoke" {
		t.Fatalf("pair-only token scope = %q, want %q", adaPairTok.Scope, "mcp:artifact:read mcp:artifact:invoke")
	}

	// Pair-only token MUST NOT have general messaging rights (MCP or direct Hub).
	for i, tc := range []struct {
		tool      string
		wantScope string
	}{
		{"send_message", "mcp:messaging"},
		{"list_agents", "mcp:messaging:read"},
		{"list_conversations", "mcp:messaging:read"},
		{"read_messages", "mcp:messaging:read"},
	} {
		rec := postMCPJSONRPC(mcpSrv, adaPairTok.AccessToken, map[string]any{
			"jsonrpc": "2.0", "id": 30 + i, "method": "tools/call",
			"params": map[string]any{"name": tc.tool, "arguments": map[string]any{}},
		})
		if rec.Code != http.StatusForbidden {
			t.Fatalf("pair-only %s: got HTTP %d, want 403", tc.tool, rec.Code)
		}
		if www := rec.Header().Get("WWW-Authenticate"); !strings.Contains(www, `error="insufficient_scope"`) || !strings.Contains(www, `scope="`+tc.wantScope+`"`) {
			t.Fatalf("pair-only %s: unexpected WWW-Authenticate %q", tc.tool, www)
		}
	}
	directMsgReq := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+agentID+"/message", strings.NewReader(`{"message":"hello"}`))
	directMsgReq.Header.Set("Authorization", "Bearer "+adaPairTok.AccessToken)
	directMsgReq.Header.Set("Content-Type", "application/json")
	directMsgRec := httptest.NewRecorder()
	hubSrv.Handler().ServeHTTP(directMsgRec, directMsgReq)
	if directMsgRec.Code != http.StatusForbidden {
		t.Fatalf("pair-only direct POST /api/v1/agents/{id}/message: got %d, want 403: %s", directMsgRec.Code, directMsgRec.Body.String())
	}

	// 3a. Delegated OAuth grant satisfies interactive eligibility even on the default
	//     MCP server with nil VerifyInteractiveHost (open_app emits interactiveEligible
	//     and app_load succeeds), while non-OAuth credentials (e.g., JWT) still fail closed.
	unverifiedAdaSess := connectIntegrationMCPClient(t, ctx, unverifiedMCPHTTP.URL+"/mcp", adaPairTok.AccessToken, true)
	unverifiedOpenRes, err := unverifiedAdaSess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "open_app",
		Arguments: map[string]any{"artifact_id": artID},
	})
	if err != nil || unverifiedOpenRes.IsError {
		t.Fatalf("default-server delegated OAuth open_app failed: err=%v res=%+v", err, unverifiedOpenRes)
	}
	if appMeta, ok := unverifiedOpenRes.Meta["scion/app"].(map[string]any); !ok || appMeta["interactiveEligible"] != true {
		t.Fatalf("default-server delegated OAuth open_app should emit interactiveEligible=true, got %+v", unverifiedOpenRes.Meta["scion/app"])
	}
	unverifiedLoadRes, err := unverifiedAdaSess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "app_load",
		Arguments: map[string]any{"artifact_id": artID, "mount_id": "mount-default-oauth", "seq": 1},
	})
	if err != nil || unverifiedLoadRes.IsError {
		t.Fatalf("default-server delegated OAuth app_load failed: err=%v res=%+v", err, unverifiedLoadRes)
	}

	// Non-OAuth credential (human JWT) on nil VerifyInteractiveHost still fails closed!
	nonOAuthSess := connectIntegrationMCPClient(t, ctx, unverifiedMCPHTTP.URL+"/mcp", adaJWT, true)
	nonOAuthOpenRes, err := nonOAuthSess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "open_app",
		Arguments: map[string]any{"artifact_id": artID},
	})
	if err != nil || nonOAuthOpenRes.IsError {
		t.Fatalf("non-OAuth open_app failed: err=%v res=%+v", err, nonOAuthOpenRes)
	}
	if appMeta, ok := nonOAuthOpenRes.Meta["scion/app"]; ok {
		t.Fatalf("non-OAuth open_app on nil VerifyInteractiveHost must withhold scion/app meta, got %+v", appMeta)
	}
	nonOAuthLoadRes, err := nonOAuthSess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "app_load",
		Arguments: map[string]any{"artifact_id": artID, "mount_id": "mount-non-oauth", "seq": 1},
	})
	if err != nil {
		t.Fatalf("non-OAuth app_load transport err: %v", err)
	}
	if !nonOAuthLoadRes.IsError {
		t.Fatalf("non-OAuth app_load succeeded with nil VerifyInteractiveHost, want IsError=true")
	}

	adaSess := connectIntegrationMCPClient(t, ctx, mcpEndpoint, adaPairTok.AccessToken, true)

	// open_app
	openRes, err := adaSess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "open_app",
		Arguments: map[string]any{"artifact_id": artID},
	})
	if err != nil || openRes.IsError {
		t.Fatalf("pair-only open_app failed: err=%v res=%+v", err, openRes)
	}

	// app_load
	loadRes, err := adaSess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "app_load",
		Arguments: map[string]any{"artifact_id": artID, "mount_id": "mount-oauth-1", "seq": 1},
	})
	if err != nil || loadRes.IsError {
		t.Fatalf("pair-only app_load failed: err=%v res=%+v", err, loadRes)
	}
	loadRaw, err := json.Marshal(loadRes.Meta["scion/app"])
	if err != nil {
		t.Fatalf("marshal app_load meta: %v", err)
	}
	var loaded mcpserver.AppLoadResult
	if err := json.Unmarshal(loadRaw, &loaded); err != nil {
		t.Fatalf("unmarshal app_load meta: %v", err)
	}
	if loaded.Binding == "" || !loaded.Enabled {
		t.Fatalf("unexpected app_load result: %+v", loaded)
	}

	// app_action
	actRes, err := adaSess.CallTool(ctx, &mcp.CallToolParams{
		Name: "app_action",
		Arguments: map[string]any{
			"artifact_id":  artID,
			"binding":      loaded.Binding,
			"mount_id":     "mount-oauth-1",
			"operation_id": uuid.NewString(),
			"action":       "checkStatus",
			"input":        map[string]any{},
		},
	})
	if err != nil || actRes.IsError {
		t.Fatalf("pair-only app_action failed: err=%v res=%+v", err, actRes)
	}
	actRaw, _ := json.Marshal(actRes.Meta["scion/app"])
	var created mcpserver.AppCreateRequestResult
	if err := json.Unmarshal(actRaw, &created); err != nil {
		t.Fatalf("unmarshal app_action meta: %v", err)
	}
	if created.ID == "" {
		t.Fatalf("expected non-empty request ID, got %+v", created)
	}

	// Run the real dispatcher to revalidate the OAuth snapshot and dispatch to the owner agent.
	if err := hubSrv.ArtifactAppDispatcher().DispatchTargetOnce(ctx, agentID); err != nil {
		t.Fatalf("DispatchTargetOnce(created): %v", err)
	}
	select {
	case del := <-transport.dispatched:
		if del.RequestID != created.ID {
			t.Fatalf("dispatched request ID = %q, want %q", del.RequestID, created.ID)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for dispatcher to deliver OAuth app request %s", created.ID)
	}
	if got := transport.count.Load(); got != 1 {
		t.Fatalf("transport dispatch count = %d, want 1", got)
	}

	// Real owner agent fetches the request (triggers deferred OAuth revalidation) and responds.
	ownerGetReq := httptest.NewRequest(http.MethodGet, "/api/v1/artifacts/"+artID+"/app/requests/"+created.ID, nil)
	ownerGetReq.Header.Set("X-Scion-Agent-Token", agentToken)
	ownerGetRec := httptest.NewRecorder()
	hubSrv.Handler().ServeHTTP(ownerGetRec, ownerGetReq)
	if ownerGetRec.Code != http.StatusOK {
		t.Fatalf("owner GET app request: got %d, want 200: %s", ownerGetRec.Code, ownerGetRec.Body.String())
	}

	const privateReceipt = "oauth-private-receipt-98765"
	respPayload, _ := json.Marshal(map[string]any{
		"result": map[string]any{"receipt": privateReceipt},
	})
	ownerRespReq := httptest.NewRequest(http.MethodPost, "/api/v1/artifacts/"+artID+"/app/requests/"+created.ID+"/response", bytes.NewReader(respPayload))
	ownerRespReq.Header.Set("X-Scion-Agent-Token", agentToken)
	ownerRespReq.Header.Set("Content-Type", "application/json")
	ownerRespRec := httptest.NewRecorder()
	hubSrv.Handler().ServeHTTP(ownerRespRec, ownerRespReq)
	if ownerRespRec.Code != http.StatusOK {
		t.Fatalf("owner POST response: got %d, want 200: %s", ownerRespRec.Code, ownerRespRec.Body.String())
	}

	// app_wait recovers the exact private result.
	waitRes, err := adaSess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "app_wait",
		Arguments: map[string]any{"artifact_id": artID, "request_id": created.ID, "after": 0},
	})
	if err != nil || waitRes.IsError {
		t.Fatalf("pair-only app_wait failed: err=%v res=%+v", err, waitRes)
	}
	waitRaw, _ := json.Marshal(waitRes.Meta["scion/app"])
	if !strings.Contains(string(waitRaw), privateReceipt) {
		t.Fatalf("app_wait meta missing private receipt %q: %s", privateReceipt, string(waitRaw))
	}

	// Remount -> app_recent_checks -> inspect with app_wait(after=0).
	recentRes, err := adaSess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "app_recent_checks",
		Arguments: map[string]any{"artifact_id": artID, "seq": 1},
	})
	if err != nil || recentRes.IsError {
		t.Fatalf("pair-only app_recent_checks failed: err=%v res=%+v", err, recentRes)
	}
	recentRaw, _ := json.Marshal(recentRes.Meta["scion/app"])
	var recent mcpserver.AppRecentChecksResult
	if err := json.Unmarshal(recentRaw, &recent); err != nil {
		t.Fatalf("unmarshal app_recent_checks: %v", err)
	}
	if len(recent.Requests) != 1 || recent.Requests[0].ID != created.ID {
		t.Fatalf("unexpected recent checks: %+v", recent)
	}

	// 4. Second viewer (Bob) with pair-only OAuth cannot inspect Ada's private request (HTTP 200 MCP IsError, NOT 403 insufficient_scope).
	bobPairTok := runOAuthFlowForTest(t, hubSrv, mcpSrv, bobJWT, clientID, redirectURI, publicURL, "mcp:artifact:read mcp:artifact:invoke", "project", projectID)
	bobSess := connectIntegrationMCPClient(t, ctx, mcpEndpoint, bobPairTok.AccessToken, true)
	bobRecentRes, err := bobSess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "app_recent_checks",
		Arguments: map[string]any{"artifact_id": artID, "seq": 1},
	})
	if err != nil || bobRecentRes.IsError {
		t.Fatalf("bob app_recent_checks failed: err=%v res=%+v", err, bobRecentRes)
	}
	bobRecentRaw, _ := json.Marshal(bobRecentRes.Meta["scion/app"])
	var bobRecent mcpserver.AppRecentChecksResult
	_ = json.Unmarshal(bobRecentRaw, &bobRecent)
	if len(bobRecent.Requests) != 0 {
		t.Fatalf("bob must see 0 of Ada's requests, got %+v", bobRecent)
	}
	bobWaitRec := postMCPJSONRPC(mcpSrv, bobPairTok.AccessToken, map[string]any{
		"jsonrpc": "2.0", "id": 50, "method": "tools/call",
		"params": map[string]any{"name": "app_wait", "arguments": map[string]any{"artifact_id": artID, "request_id": created.ID, "after": 0}},
	})
	if bobWaitRec.Code != http.StatusOK {
		t.Fatalf("bob app_wait on Ada's request must return HTTP 200 MCP isError (not 403 insufficient_scope), got %d: %s", bobWaitRec.Code, bobWaitRec.Body.String())
	}
	if strings.Contains(bobWaitRec.Body.String(), privateReceipt) {
		t.Fatalf("bob app_wait leaked Ada's private receipt")
	}

	// 5. Wrong project boundary token is denied on app_load.
	wrongProjTok := runOAuthFlowForTest(t, hubSrv, mcpSrv, adaJWT, clientID, redirectURI, publicURL, "mcp:artifact:read mcp:artifact:invoke", "project", otherProjectID)
	wrongProjSess := connectIntegrationMCPClient(t, ctx, mcpEndpoint, wrongProjTok.AccessToken, true)
	wrongProjLoad, err := wrongProjSess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "app_load",
		Arguments: map[string]any{"artifact_id": artID, "mount_id": "mount-wrong-proj", "seq": 1},
	})
	if err != nil {
		t.Fatalf("wrong-project app_load transport err: %v", err)
	}
	if !wrongProjLoad.IsError {
		t.Fatalf("wrong-project OAuth token succeeded on app_load, want IsError=true")
	}

	// 6. Withdrawal after admission before owner fetch:
	//    Submit a second action, refresh to get a new access token, revoke the ORIGINAL access token,
	//    and verify owner fetch cancels the queued request (refreshed token CANNOT substitute!).
	actRes2, err := adaSess.CallTool(ctx, &mcp.CallToolParams{
		Name: "app_action",
		Arguments: map[string]any{
			"artifact_id":  artID,
			"binding":      loaded.Binding,
			"mount_id":     "mount-oauth-1",
			"operation_id": uuid.NewString(),
			"action":       "checkStatus",
			"input":        map[string]any{},
		},
	})
	if err != nil || actRes2.IsError {
		t.Fatalf("second app_action failed: err=%v res=%+v", err, actRes2)
	}
	actRaw2, _ := json.Marshal(actRes2.Meta["scion/app"])
	var created2 mcpserver.AppCreateRequestResult
	_ = json.Unmarshal(actRaw2, &created2)

	// Refresh to obtain a new access token (grant remains active).
	refForm := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {adaPairTok.RefreshToken},
		"client_id":     {clientID},
	}
	refReq := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(refForm.Encode()))
	refReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	refRec := httptest.NewRecorder()
	mcpSrv.Handler().ServeHTTP(refRec, refReq)
	if refRec.Code != http.StatusOK {
		t.Fatalf("refresh_token failed: %d %s", refRec.Code, refRec.Body.String())
	}
	var refreshedTok oauthTokenBundle
	if err := json.Unmarshal(refRec.Body.Bytes(), &refreshedTok); err != nil {
		t.Fatalf("decode refreshed token: %v", err)
	}

	// Revoke ONLY the original access token via RFC 7009 /oauth/revoke BEFORE dispatch.
	revForm := url.Values{
		"token":           {adaPairTok.AccessToken},
		"client_id":       {clientID},
		"token_type_hint": {"access_token"},
	}
	revReq := httptest.NewRequest(http.MethodPost, "/oauth/revoke", strings.NewReader(revForm.Encode()))
	revReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	revRec := httptest.NewRecorder()
	mcpSrv.Handler().ServeHTTP(revRec, revReq)
	if revRec.Code != http.StatusOK {
		t.Fatalf("revoke original access token failed: %d %s", revRec.Code, revRec.Body.String())
	}

	// Run real dispatcher: MUST cancel created2 with authority_revoked and produce ZERO starts;
	// the refreshed access token CANNOT substitute for the original on queued work.
	if err := hubSrv.ArtifactAppDispatcher().DispatchTargetOnce(ctx, agentID); err != nil {
		t.Fatalf("DispatchTargetOnce(created2): %v", err)
	}
	if got := transport.count.Load(); got != 1 {
		t.Fatalf("revoked request dispatched: transport count = %d, want 1 (zero new starts)", got)
	}
	storedReq2, err := artStore.GetAppRequest(ctx, artID, created2.ID)
	if err != nil {
		t.Fatalf("GetAppRequest(created2): %v", err)
	}
	if storedReq2.State != artifacts.AppRequestStateCanceled || storedReq2.ErrorCode != artifacts.AppErrorAuthorityRevoked {
		t.Fatalf("created2 after revocation = (state=%q, error=%q), want (canceled, authority_revoked)", storedReq2.State, storedReq2.ErrorCode)
	}

	// The new refreshed token CAN still inspect the earlier completed request (created.ID) without reviving canceled work.
	refreshedSess := connectIntegrationMCPClient(t, ctx, mcpEndpoint, refreshedTok.AccessToken, true)
	inspectRes, err := refreshedSess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "app_wait",
		Arguments: map[string]any{"artifact_id": artID, "request_id": created.ID, "after": 0},
	})
	if err != nil || inspectRes.IsError {
		t.Fatalf("refreshed token inspect of completed request failed: err=%v res=%+v", err, inspectRes)
	}
	inspectRaw, _ := json.Marshal(inspectRes.Meta["scion/app"])
	if !strings.Contains(string(inspectRaw), privateReceipt) {
		t.Fatalf("refreshed token inspect missing private receipt: %s", string(inspectRaw))
	}

	// 7. Owner agent with MessageModeNone denies app_load even with mcp:artifact:read mcp:artifact:invoke.
	agentRec, err := st.GetAgent(ctx, agentID)
	if err != nil {
		t.Fatalf("GetAgent: %v", err)
	}
	agentRec.MessageMode = store.MessageModeNone
	if err := st.UpdateAgent(ctx, agentRec); err != nil {
		t.Fatalf("UpdateAgent(MessageModeNone): %v", err)
	}
	noneLoadRes, err := refreshedSess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "app_load",
		Arguments: map[string]any{"artifact_id": artID, "mount_id": "mount-none", "seq": 1},
	})
	if err != nil {
		t.Fatalf("MessageModeNone app_load transport err: %v", err)
	}
	if !noneLoadRes.IsError {
		t.Fatalf("app_load with owner MessageModeNone succeeded, want IsError=true")
	}
}

func TestMCPApps_Integration_DynamicOAuthInvokeConsentMatrix(t *testing.T) {
	ctx := context.Background()
	const (
		publicURL   = "https://mcp.example.com/mcp"
		redirectURI = "http://127.0.0.1:41240/callback"
		allFour     = "mcp:messaging:read mcp:messaging mcp:artifact:read mcp:artifact:invoke"
		threeScopes = "mcp:messaging:read mcp:messaging mcp:artifact:read"
	)

	// Use the default MCP server with VerifyInteractiveHost == nil to prove
	// dynamic OAuth consent works end-to-end without static host verification.
	hubSrv, mcpSrv, st, ops := newOAuthIntegrationStack(t, publicURL, nil)
	setHubExperiments(t, ctx, st, ops, map[string]bool{
		experiments.MCPServer:     true,
		experiments.MCPOAuth:      true,
		experiments.ArtifactsApps: true,
	})
	artStore := attachArtifactStoreForTest(t, hubSrv)

	projectID := uuid.NewString()
	agentID := uuid.NewString()
	adaID := uuid.NewString()

	if err := st.CreateProject(ctx, &store.Project{ID: projectID, Name: "Dynamic OAuth Project", Slug: "dyn-oauth-" + projectID[:8]}); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	if err := st.CreateAgent(ctx, &store.Agent{
		ID:              agentID,
		Slug:            "dyn-owner",
		Name:            "Dynamic Owner",
		ProjectID:       projectID,
		OwnerID:         adaID,
		CreatedBy:       adaID,
		RuntimeBrokerID: "broker-1",
		Phase:           "running",
		MessageMode:     store.MessageModeProject,
		RunID:           "run-1",
	}); err != nil {
		t.Fatalf("CreateAgent: %v", err)
	}
	if err := st.CreateUser(ctx, &store.User{
		ID:          adaID,
		Email:       "ada-dyn-" + adaID[:8] + "@example.com",
		DisplayName: "Ada Dynamic",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
		Kind:        store.UserKindHuman,
	}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	appRole, err := st.CreateRoleDefinition(ctx, &store.RoleDefinition{
		Name:        "dyn-oauth-role-" + projectID[:8],
		ScopeType:   store.RoleScopeProject,
		Permissions: []string{"project.read", "project.list", "artifact.read", "artifact.app.invoke", "artifact.app.respond", "agent.read", "agent.list", "agent.message"},
	})
	if err != nil {
		t.Fatalf("CreateRoleDefinition: %v", err)
	}
	if _, err := st.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: appRole.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      adaID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          projectID,
		CreatedBy:        adaID,
	}); err != nil {
		t.Fatalf("CreateRoleBinding(user): %v", err)
	}
	if err := st.CreateDelegationEdge(ctx, &store.DelegationEdge{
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
	}); err != nil {
		t.Fatalf("CreateDelegationEdge: %v", err)
	}
	if _, err := st.UpsertHubSetting(ctx, "migration_delegation_edge_backfill_v1", json.RawMessage(`{"completed":true}`), "test", -1, "seeded"); err != nil {
		t.Fatalf("UpsertHubSetting(backfill): %v", err)
	}
	if _, err := st.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: appRole.ID,
		PrincipalType:    store.RoleBindingPrincipalAgent,
		PrincipalID:      agentID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          projectID,
		CreatedBy:        adaID,
	}); err != nil {
		t.Fatalf("CreateRoleBinding(agent): %v", err)
	}

	transport := &countingAppTransport{
		placement:  artifactapps.TargetPlacement{AgentID: agentID, ProjectID: projectID, RunID: "run-1", BrokerID: "broker-1", Running: true, Compatible: true},
		dispatched: make(chan artifactapps.AppReferenceDelivery, 16),
	}
	hubSrv.SetArtifactAppTransport(transport)

	adaJWT, _, err := hubSrv.GetUserTokenService().MintAccessToken(hub.UserTokenSubject{
		UserID:      adaID,
		Email:       "ada-dyn-" + adaID[:8] + "@example.com",
		DisplayName: "Ada Dynamic",
		Role:        store.UserRoleMember,
		ClientType:  hub.ClientTypeCLI,
	})
	if err != nil {
		t.Fatalf("MintAccessToken: %v", err)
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

	// Publish v1 of an interactive artifact app.
	now := time.Now().UTC()
	artID := uuid.NewString()
	verID := uuid.NewString()
	contractJSON := `{"schemaVersion":1,"entry":"index.html","actions":[{"name":"checkStatus","label":"Check status","mode":"typed","input":{},"output":{"receipt":{"kind":"string","type":"string","maxLength":2000}}}]}`
	if err := artStore.CreatePending(ctx, &artifacts.Artifact{
		ID:        artID,
		ScopeKind: artifacts.ScopeKindProject,
		ScopeRef:  projectID,
		OwnerKind: artifacts.PrincipalKindAgent,
		OwnerRef:  agentID,
		Title:     "Dynamic Consent Status App",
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
		SHA256:    strings.Repeat("a", 64),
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
		ManifestDigest: strings.Repeat("b", 64),
		ContractJSON:   contractJSON,
	}); err != nil {
		t.Fatalf("FinalizeVersionWithApp: %v", err)
	}

	mcpHTTP := httptest.NewServer(mcpSrv.Handler())
	t.Cleanup(mcpHTTP.Close)
	mcpEndpoint := mcpHTTP.URL + "/mcp"

	// 1. Both public discovery documents advertise all 4 scopes when hub.artifacts_apps is enabled.
	for _, path := range []string{"/.well-known/oauth-protected-resource/mcp", "/.well-known/oauth-authorization-server"} {
		rec := httptest.NewRecorder()
		mcpSrv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: got %d, want 200: %s", path, rec.Code, rec.Body.String())
		}
		var doc struct {
			ScopesSupported []string `json:"scopes_supported"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
			t.Fatalf("decode %s: %v", path, err)
		}
		if got := strings.Join(doc.ScopesSupported, " "); got != allFour {
			t.Fatalf("GET %s scopes_supported = %q, want %q", path, got, allFour)
		}
	}

	registerDCR := func(name, scope string) string {
		t.Helper()
		payload := map[string]any{
			"client_name":   name,
			"redirect_uris": []string{"http://127.0.0.1/callback"},
		}
		if scope != "" {
			payload["scope"] = scope
		}
		raw, _ := json.Marshal(payload)
		req := httptest.NewRequest(http.MethodPost, "/oauth/register", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		mcpSrv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("DCR %s: got %d, want 201: %s", name, rec.Code, rec.Body.String())
		}
		var resp struct {
			ClientID string `json:"client_id"`
			Scope    string `json:"scope"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode DCR %s: %v", name, err)
		}
		if resp.Scope != scope {
			t.Fatalf("DCR %s scope = %q, want %q", name, resp.Scope, scope)
		}
		return resp.ClientID
	}

	dcrAllID := registerDCR("DCR All 4 Scopes", allFour)
	dcrOmittedID := registerDCR("DCR Omitted Scope", "")
	dcrLegacyMsgID := registerDCR("DCR Legacy Messaging Only", "mcp:messaging")

	refreshToken := func(clientID, rt, scope string) (*httptest.ResponseRecorder, oauthTokenBundle) {
		t.Helper()
		form := url.Values{
			"grant_type":    {"refresh_token"},
			"refresh_token": {rt},
			"client_id":     {clientID},
		}
		if scope != "" {
			form.Set("scope", scope)
		}
		req := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		mcpSrv.Handler().ServeHTTP(rec, req)
		var out oauthTokenBundle
		if rec.Code == http.StatusOK {
			if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
				t.Fatalf("decode refresh response: %v", err)
			}
		}
		return rec, out
	}

	trueVal, falseVal := true, false

	// 2. Verify both DCR registrations (all-4 listed AND omitted scope) × both checkbox choices!
	for _, tc := range []struct {
		name     string
		clientID string
	}{
		{"DCR_all_4_scopes", dcrAllID},
		{"DCR_omitted_scope", dcrOmittedID},
	} {
		t.Run(tc.name+"/checked", func(t *testing.T) {
			tok := runOAuthFlowWithInvokeChoiceForTest(t, hubSrv, mcpSrv, adaJWT, tc.clientID, redirectURI, publicURL, allFour, "project", projectID, &trueVal)
			if tok.Scope != allFour {
				t.Fatalf("checked token scope = %q, want %q", tok.Scope, allFour)
			}

			sess := connectIntegrationMCPClient(t, ctx, mcpEndpoint, tok.AccessToken, true)

			// open_app emits interactiveEligible=true on default (nil VerifyInteractiveHost) server.
			openRes, err := sess.CallTool(ctx, &mcp.CallToolParams{
				Name:      "open_app",
				Arguments: map[string]any{"artifact_id": artID},
			})
			if err != nil || openRes.IsError {
				t.Fatalf("checked open_app failed: err=%v res=%+v", err, openRes)
			}
			if appMeta, ok := openRes.Meta["scion/app"].(map[string]any); !ok || appMeta["interactiveEligible"] != true {
				t.Fatalf("checked open_app missing interactiveEligible=true: %+v", openRes.Meta)
			}

			// app_load
			loadRes, err := sess.CallTool(ctx, &mcp.CallToolParams{
				Name:      "app_load",
				Arguments: map[string]any{"artifact_id": artID, "mount_id": "m-" + tc.name, "seq": 1},
			})
			if err != nil || loadRes.IsError {
				t.Fatalf("checked app_load failed: err=%v res=%+v", err, loadRes)
			}
			loadRaw, _ := json.Marshal(loadRes.Meta["scion/app"])
			var loaded mcpserver.AppLoadResult
			_ = json.Unmarshal(loadRaw, &loaded)
			if loaded.Binding == "" || !loaded.Enabled {
				t.Fatalf("unexpected app_load result: %+v", loaded)
			}

			// Dedicated surface check: MCP binding rejected on Web surface (and vice versa).
			webReqBody, _ := json.Marshal(map[string]any{
				"binding":     loaded.Binding,
				"mountId":     "m-" + tc.name,
				"operationId": uuid.NewString(),
				"action":      "checkStatus",
				"input":       map[string]any{},
			})
			webCrossReq := httptest.NewRequest(http.MethodPost, "/api/v1/artifacts/"+artID+"/app/requests", bytes.NewReader(webReqBody))
			webCrossReq.Header.Set("Authorization", "Bearer "+adaJWT)
			webCrossReq.Header.Set("Content-Type", "application/json")
			webCrossRec := httptest.NewRecorder()
			hubSrv.Handler().ServeHTTP(webCrossRec, webCrossReq)
			if webCrossRec.Code != http.StatusForbidden {
				t.Fatalf("MCP binding on Web route: got %d, want 403: %s", webCrossRec.Code, webCrossRec.Body.String())
			}

			// app_action -> dispatch -> real owner fetch + respond -> app_wait -> app_recent_checks
			actRes, err := sess.CallTool(ctx, &mcp.CallToolParams{
				Name: "app_action",
				Arguments: map[string]any{
					"artifact_id":  artID,
					"binding":      loaded.Binding,
					"mount_id":     "m-" + tc.name,
					"operation_id": uuid.NewString(),
					"action":       "checkStatus",
					"input":        map[string]any{},
				},
			})
			if err != nil || actRes.IsError {
				t.Fatalf("checked app_action failed: err=%v res=%+v", err, actRes)
			}
			actRaw, _ := json.Marshal(actRes.Meta["scion/app"])
			var created mcpserver.AppCreateRequestResult
			_ = json.Unmarshal(actRaw, &created)

			if err := hubSrv.ArtifactAppDispatcher().DispatchTargetOnce(ctx, agentID); err != nil {
				t.Fatalf("DispatchTargetOnce: %v", err)
			}
			select {
			case <-transport.dispatched:
			case <-time.After(2 * time.Second):
				t.Fatalf("timed out waiting for dispatch")
			}

			ownerGetReq := httptest.NewRequest(http.MethodGet, "/api/v1/artifacts/"+artID+"/app/requests/"+created.ID, nil)
			ownerGetReq.Header.Set("X-Scion-Agent-Token", agentToken)
			ownerGetRec := httptest.NewRecorder()
			hubSrv.Handler().ServeHTTP(ownerGetRec, ownerGetReq)
			if ownerGetRec.Code != http.StatusOK {
				t.Fatalf("owner GET request: got %d, want 200: %s", ownerGetRec.Code, ownerGetRec.Body.String())
			}

			receipt := "dyn-receipt-" + tc.name
			respBody, _ := json.Marshal(map[string]any{"result": map[string]any{"receipt": receipt}})
			ownerRespReq := httptest.NewRequest(http.MethodPost, "/api/v1/artifacts/"+artID+"/app/requests/"+created.ID+"/response", bytes.NewReader(respBody))
			ownerRespReq.Header.Set("X-Scion-Agent-Token", agentToken)
			ownerRespReq.Header.Set("Content-Type", "application/json")
			ownerRespRec := httptest.NewRecorder()
			hubSrv.Handler().ServeHTTP(ownerRespRec, ownerRespReq)
			if ownerRespRec.Code != http.StatusOK {
				t.Fatalf("owner POST response: got %d, want 200: %s", ownerRespRec.Code, ownerRespRec.Body.String())
			}

			waitRes, err := sess.CallTool(ctx, &mcp.CallToolParams{
				Name:      "app_wait",
				Arguments: map[string]any{"artifact_id": artID, "request_id": created.ID, "after": 0},
			})
			if err != nil || waitRes.IsError {
				t.Fatalf("checked app_wait failed: err=%v res=%+v", err, waitRes)
			}
			waitRaw, _ := json.Marshal(waitRes.Meta["scion/app"])
			if !strings.Contains(string(waitRaw), receipt) {
				t.Fatalf("checked app_wait missing receipt %q: %s", receipt, string(waitRaw))
			}

			recentRes, err := sess.CallTool(ctx, &mcp.CallToolParams{
				Name:      "app_recent_checks",
				Arguments: map[string]any{"artifact_id": artID, "seq": 1},
			})
			if err != nil || recentRes.IsError {
				t.Fatalf("checked app_recent_checks failed: err=%v res=%+v", err, recentRes)
			}

			// Refresh token preserves all 4 scopes and interactive tools keep working!
			refRec, refreshed := refreshToken(tc.clientID, tok.RefreshToken, "")
			if refRec.Code != http.StatusOK {
				t.Fatalf("checked refresh failed: %d %s", refRec.Code, refRec.Body.String())
			}
			if refreshed.Scope != allFour {
				t.Fatalf("checked refreshed scope = %q, want %q", refreshed.Scope, allFour)
			}
			refSess := connectIntegrationMCPClient(t, ctx, mcpEndpoint, refreshed.AccessToken, true)
			refLoad, err := refSess.CallTool(ctx, &mcp.CallToolParams{
				Name:      "app_load",
				Arguments: map[string]any{"artifact_id": artID, "mount_id": "m-ref-" + tc.name, "seq": 1},
			})
			if err != nil || refLoad.IsError {
				t.Fatalf("refreshed app_load failed: err=%v res=%+v", err, refLoad)
			}
			refWait, err := refSess.CallTool(ctx, &mcp.CallToolParams{
				Name:      "app_wait",
				Arguments: map[string]any{"artifact_id": artID, "request_id": created.ID, "after": 0},
			})
			if err != nil || refWait.IsError {
				t.Fatalf("refreshed app_wait failed: err=%v res=%+v", err, refWait)
			}
		})

		t.Run(tc.name+"/unchecked", func(t *testing.T) {
			tok := runOAuthFlowWithInvokeChoiceForTest(t, hubSrv, mcpSrv, adaJWT, tc.clientID, redirectURI, publicURL, allFour, "project", projectID, &falseVal)
			if tok.Scope != threeScopes {
				t.Fatalf("unchecked token scope = %q, want %q", tok.Scope, threeScopes)
			}

			sess := connectIntegrationMCPClient(t, ctx, mcpEndpoint, tok.AccessToken, true)

			// Messaging works.
			listRes, err := sess.CallTool(ctx, &mcp.CallToolParams{
				Name:      "list_agents",
				Arguments: map[string]any{"project": projectID},
			})
			if err != nil || listRes.IsError {
				t.Fatalf("unchecked list_agents failed: err=%v res=%+v", err, listRes)
			}

			// Preview open_app works and withholds interactiveEligible.
			openRes, err := sess.CallTool(ctx, &mcp.CallToolParams{
				Name:      "open_app",
				Arguments: map[string]any{"artifact_id": artID},
			})
			if err != nil || openRes.IsError {
				t.Fatalf("unchecked open_app failed: err=%v res=%+v", err, openRes)
			}
			if appMeta, ok := openRes.Meta["scion/app"]; ok {
				t.Fatalf("unchecked open_app must withhold interactiveEligible meta, got %+v", appMeta)
			}

			// All 4 interactive tools fail closed with 403 insufficient_scope.
			for i, toolName := range []string{"app_load", "app_action", "app_recent_checks", "app_wait"} {
				rec := postMCPJSONRPC(mcpSrv, tok.AccessToken, map[string]any{
					"jsonrpc": "2.0", "id": 100 + i, "method": "tools/call",
					"params": map[string]any{"name": toolName, "arguments": map[string]any{"artifact_id": artID}},
				})
				if rec.Code != http.StatusForbidden {
					t.Fatalf("unchecked %s: got HTTP %d, want 403: %s", toolName, rec.Code, rec.Body.String())
				}
				if www := rec.Header().Get("WWW-Authenticate"); !strings.Contains(www, `error="insufficient_scope"`) || !strings.Contains(www, `scope="mcp:artifact:read mcp:artifact:invoke"`) {
					t.Fatalf("unchecked %s: unexpected WWW-Authenticate %q", toolName, www)
				}
			}

			// Refresh omitting scope stays at 3 scopes (never widens back to invoke).
			refRec, refreshed := refreshToken(tc.clientID, tok.RefreshToken, "")
			if refRec.Code != http.StatusOK {
				t.Fatalf("unchecked refresh failed: %d %s", refRec.Code, refRec.Body.String())
			}
			if refreshed.Scope != threeScopes {
				t.Fatalf("unchecked refreshed scope = %q, want %q", refreshed.Scope, threeScopes)
			}

			// Refresh attempting to re-add mcp:artifact:invoke is rejected (frozen ceiling).
			upRec, _ := refreshToken(tc.clientID, refreshed.RefreshToken, allFour)
			if upRec.Code != http.StatusBadRequest {
				t.Fatalf("unchecked up-scope refresh: got HTTP %d, want 400: %s", upRec.Code, upRec.Body.String())
			}
		})
	}

	// 3. Old messaging-only DCR registration keeps working and cannot request invoke.
	legacyTok := runOAuthFlowWithInvokeChoiceForTest(t, hubSrv, mcpSrv, adaJWT, dcrLegacyMsgID, redirectURI, publicURL, "mcp:messaging", "project", projectID, nil)
	if legacyTok.Scope != "mcp:messaging" {
		t.Fatalf("legacy messaging token scope = %q, want mcp:messaging", legacyTok.Scope)
	}
	legacySess := connectIntegrationMCPClient(t, ctx, mcpEndpoint, legacyTok.AccessToken, true)
	if res, err := legacySess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "list_agents",
		Arguments: map[string]any{"project": projectID},
	}); err != nil || res.IsError {
		t.Fatalf("legacy messaging list_agents failed: err=%v res=%+v", err, res)
	}

	// 4. Initial challenge scope (preview-only mcp:artifact:read) vs later explicit step-up to all public scopes.
	initialPreviewTok := runOAuthFlowWithInvokeChoiceForTest(t, hubSrv, mcpSrv, adaJWT, dcrOmittedID, redirectURI, publicURL, "mcp:artifact:read", "project", projectID, nil)
	if initialPreviewTok.Scope != "mcp:artifact:read" {
		t.Fatalf("initial challenge scope = %q, want mcp:artifact:read", initialPreviewTok.Scope)
	}
	stepUpChallengeRec := postMCPJSONRPC(mcpSrv, initialPreviewTok.AccessToken, map[string]any{
		"jsonrpc": "2.0", "id": 200, "method": "tools/call",
		"params": map[string]any{"name": "app_load", "arguments": map[string]any{"artifact_id": artID, "mount_id": "m-stepup", "seq": 1}},
	})
	if stepUpChallengeRec.Code != http.StatusForbidden {
		t.Fatalf("preview-only app_load step-up challenge: got %d, want 403", stepUpChallengeRec.Code)
	}
	// Step-up authorization requesting the challenged pair succeeds when user approves invoke.
	steppedUpTok := runOAuthFlowWithInvokeChoiceForTest(t, hubSrv, mcpSrv, adaJWT, dcrOmittedID, redirectURI, publicURL, "mcp:artifact:read mcp:artifact:invoke", "project", projectID, &trueVal)
	if steppedUpTok.Scope != "mcp:artifact:read mcp:artifact:invoke" {
		t.Fatalf("stepped-up token scope = %q, want mcp:artifact:read mcp:artifact:invoke", steppedUpTok.Scope)
	}
	steppedUpSess := connectIntegrationMCPClient(t, ctx, mcpEndpoint, steppedUpTok.AccessToken, true)
	if loadRes, err := steppedUpSess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "app_load",
		Arguments: map[string]any{"artifact_id": artID, "mount_id": "m-stepup-ok", "seq": 1},
	}); err != nil || loadRes.IsError {
		t.Fatalf("stepped-up app_load failed: err=%v res=%+v", err, loadRes)
	}
}
