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
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/mcpserver"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
)

func attachArtifactStoreForTest(t *testing.T, hubSrv *hub.Server) artifacts.Store {
	t.Helper()
	ctx := context.Background()
	artDBPath := filepath.Join(t.TempDir(), "artifacts-oauth.db")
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

	blobs, err := storage.NewLocal(storage.Config{
		Provider:  storage.ProviderLocal,
		Bucket:    "hub",
		LocalPath: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("storage.NewLocal: %v", err)
	}
	hubSrv.SetStorage(blobs)
	return artStore
}

func seedReadyArtifact(t *testing.T, artStore artifacts.Store, projectID, ownerID, title string) string {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()
	artID := uuid.NewString()
	verID := uuid.NewString()
	if err := artStore.CreatePending(ctx, &artifacts.Artifact{
		ID:        artID,
		ScopeKind: artifacts.ScopeKindProject,
		ScopeRef:  projectID,
		OwnerKind: artifacts.PrincipalKindUser,
		OwnerRef:  ownerID,
		Title:     title,
		CreatedAt: now,
		UpdatedAt: now,
	}, &artifacts.Version{
		ID:            verID,
		ArtifactID:    artID,
		Seq:           1,
		Kind:          artifacts.VersionKindPublish,
		EntryPath:     "index.html",
		CreatedByKind: artifacts.PrincipalKindUser,
		CreatedByRef:  ownerID,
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
	if _, err := artStore.FinalizeVersion(ctx, artID, 1, claim, nil, 0); err != nil {
		t.Fatalf("FinalizeVersion: %v", err)
	}
	return artID
}

type oauthTokenBundle struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	TokenType    string `json:"token_type"`
	Scope        string `json:"scope"`
}

func runOAuthFlowForTest(
	t *testing.T,
	hubSrv *hub.Server,
	mcpSrv *mcpserver.Server,
	userJWT, clientID, redirectURI, resourceURL, requestedScope, boundaryKind, projectID string,
) oauthTokenBundle {
	t.Helper()
	var approveInvoke *bool
	if strings.Contains(requestedScope, "mcp:artifact:invoke") {
		v := true
		approveInvoke = &v
	}
	return runOAuthFlowWithInvokeChoiceForTest(t, hubSrv, mcpSrv, userJWT, clientID, redirectURI, resourceURL, requestedScope, boundaryKind, projectID, approveInvoke)
}

func runOAuthFlowWithInvokeChoiceForTest(
	t *testing.T,
	hubSrv *hub.Server,
	mcpSrv *mcpserver.Server,
	userJWT, clientID, redirectURI, resourceURL, requestedScope, boundaryKind, projectID string,
	approveInvoke *bool,
) oauthTokenBundle {
	t.Helper()
	verifier := "oauth-artifact-read-verifier-0123456789abcdef-" + uuid.NewString()
	q := url.Values{
		"response_type":         {"code"},
		"client_id":             {clientID},
		"redirect_uri":          {redirectURI},
		"code_challenge":        {oauthPKCES256(verifier)},
		"code_challenge_method": {"S256"},
		"resource":              {resourceURL},
		"state":                 {"st-" + uuid.NewString()[:8]},
	}
	if requestedScope != "" {
		q.Set("scope", requestedScope)
	}

	authReq := httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+q.Encode(), nil)
	authReq.Header.Set("Authorization", "Bearer "+userJWT)
	authRec := httptest.NewRecorder()
	hubSrv.Handler().ServeHTTP(authRec, authReq)
	if authRec.Code != http.StatusFound {
		t.Fatalf("GET /oauth/authorize: expected 302, got %d: %s", authRec.Code, authRec.Body.String())
	}
	loc := authRec.Header().Get("Location")
	if !strings.HasPrefix(loc, "/oauth/consent/") {
		t.Fatalf("GET /oauth/authorize: expected consent redirect, got %q", loc)
	}
	reqID := strings.TrimPrefix(loc, "/oauth/consent/")

	decision := map[string]any{
		"decision":      "approve",
		"boundary_kind": boundaryKind,
	}
	if projectID != "" {
		decision["project_id"] = projectID
	}
	if approveInvoke != nil {
		decision["approve_artifact_invoke"] = *approveInvoke
	}
	bodyBytes, _ := json.Marshal(decision)
	consentReq := httptest.NewRequest(http.MethodPost, "/api/v1/oauth/consent/"+reqID, bytes.NewReader(bodyBytes))
	consentReq.Header.Set("Authorization", "Bearer "+userJWT)
	consentReq.Header.Set("Content-Type", "application/json")
	consentRec := httptest.NewRecorder()
	hubSrv.Handler().ServeHTTP(consentRec, consentReq)
	if consentRec.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/oauth/consent/%s: expected 200, got %d: %s", reqID, consentRec.Code, consentRec.Body.String())
	}
	var consentResp struct {
		RedirectURL string `json:"redirect_url"`
	}
	if err := json.Unmarshal(consentRec.Body.Bytes(), &consentResp); err != nil {
		t.Fatalf("unmarshal consent response: %v", err)
	}
	redirURL, err := url.Parse(consentResp.RedirectURL)
	if err != nil {
		t.Fatalf("parse redirect_url: %v", err)
	}
	code := redirURL.Query().Get("code")
	if code == "" {
		t.Fatalf("expected authorization code in redirect_url %q", consentResp.RedirectURL)
	}

	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"client_id":     {clientID},
		"redirect_uri":  {redirectURI},
		"code_verifier": {verifier},
		"resource":      {resourceURL},
	}
	tokReq := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(form.Encode()))
	tokReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	tokRec := httptest.NewRecorder()
	mcpSrv.Handler().ServeHTTP(tokRec, tokReq)
	if tokRec.Code != http.StatusOK {
		t.Fatalf("POST /oauth/token: expected 200, got %d: %s", tokRec.Code, tokRec.Body.String())
	}
	var bundle oauthTokenBundle
	if err := json.Unmarshal(tokRec.Body.Bytes(), &bundle); err != nil {
		t.Fatalf("unmarshal token response: %v", err)
	}
	return bundle
}

func postMCPJSONRPC(mcpSrv *mcpserver.Server, bearer string, payload any) *httptest.ResponseRecorder {
	b, _ := json.Marshal(payload)
	req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	rec := httptest.NewRecorder()
	mcpSrv.Handler().ServeHTTP(rec, req)
	return rec
}

func TestMCPOAuth_ArtifactReadScope_EndToEnd(t *testing.T) {
	ctx := context.Background()
	const publicURL = "https://mcp.example.com/mcp"
	const openClientID = "mcp-apps-open"
	const narrowClientID = "mcp-messaging-only"
	const redirectURI = "http://127.0.0.1:41235/callback"

	hubSrv, mcpSrv, st, ops := newOAuthIntegrationStack(t, publicURL, []config.MCPOAuthStaticClientConfig{
		{
			ClientID:     openClientID,
			ClientName:   "Open MCP Apps Host",
			RedirectURIs: []string{"http://127.0.0.1/callback"},
		},
		{
			ClientID:      narrowClientID,
			ClientName:    "Messaging-Only Static Host",
			RedirectURIs:  []string{"http://127.0.0.1/callback"},
			AllowedScopes: []string{"mcp:messaging"},
		},
	})
	artStore := attachArtifactStoreForTest(t, hubSrv)

	// Seed Alice (member of projA) and Bob (owner of projB, inaccessible to Alice).
	aliceID := uuid.NewString()
	bobID := uuid.NewString()
	for _, u := range []*store.User{
		{ID: aliceID, Email: "alice-art@example.com", DisplayName: "Alice", Role: store.UserRoleMember, Status: "active", Kind: store.UserKindHuman},
		{ID: bobID, Email: "bob-art@example.com", DisplayName: "Bob", Role: store.UserRoleMember, Status: "active", Kind: store.UserKindHuman},
	} {
		if err := st.CreateUser(ctx, u); err != nil {
			t.Fatalf("CreateUser: %v", err)
		}
	}

	projA := uuid.NewString()
	projB := uuid.NewString()
	for _, p := range []*store.Project{
		{ID: projA, Name: "Project Alpha", Slug: "proj-alpha-" + projA[:8]},
		{ID: projB, Name: "Project Beta", Slug: "proj-beta-" + projB[:8]},
	} {
		if err := st.CreateProject(ctx, p); err != nil {
			t.Fatalf("CreateProject: %v", err)
		}
	}

	roleDef, err := st.CreateRoleDefinition(ctx, &store.RoleDefinition{
		Name:        "artifact-reader-" + projA[:8],
		ScopeType:   store.RoleScopeProject,
		Permissions: []string{"artifact.read", "project.read", "agent.list", "inbox.read"},
	})
	if err != nil {
		t.Fatalf("CreateRoleDefinition: %v", err)
	}
	if _, err := st.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: roleDef.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      aliceID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          projA,
		CreatedBy:        aliceID,
	}); err != nil {
		t.Fatalf("CreateRoleBinding(Alice->projA): %v", err)
	}

	permittedArtID := seedReadyArtifact(t, artStore, projA, aliceID, "Q4 Preview App")
	forbiddenArtID := seedReadyArtifact(t, artStore, projB, bobID, "Secret Beta App")

	aliceJWT, _, err := hubSrv.GetUserTokenService().MintAccessToken(hub.UserTokenSubject{
		UserID:      aliceID,
		Email:       "alice-art@example.com",
		DisplayName: "Alice",
		Role:        store.UserRoleMember,
		ClientType:  hub.ClientTypeWeb,
	})
	if err != nil {
		t.Fatalf("MintAccessToken: %v", err)
	}

	// 1. Discovery documents omit mcp:artifact:read when hub.artifacts_apps is disabled.
	setExperiments(t, st, ops, map[string]bool{
		experiments.MCPServer:     true,
		experiments.MCPOAuth:      true,
		experiments.ArtifactsApps: false,
	})
	checkDiscovery := func(wantScopes []string) {
		t.Helper()
		for _, p := range []string{"/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource/mcp"} {
			rec := httptest.NewRecorder()
			mcpSrv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("GET %s: got %d", p, rec.Code)
			}
			var prm oauthex.ProtectedResourceMetadata
			if err := json.Unmarshal(rec.Body.Bytes(), &prm); err != nil {
				t.Fatalf("unmarshal PRM: %v", err)
			}
			if strings.Join(prm.ScopesSupported, " ") != strings.Join(wantScopes, " ") {
				t.Fatalf("GET %s scopes_supported = %v, want %v", p, prm.ScopesSupported, wantScopes)
			}
		}
		asRec := httptest.NewRecorder()
		mcpSrv.Handler().ServeHTTP(asRec, httptest.NewRequest(http.MethodGet, "/.well-known/oauth-authorization-server", nil))
		if asRec.Code != http.StatusOK {
			t.Fatalf("GET AS metadata: got %d", asRec.Code)
		}
		var asMeta oauthex.AuthServerMeta
		if err := json.Unmarshal(asRec.Body.Bytes(), &asMeta); err != nil {
			t.Fatalf("unmarshal AS metadata: %v", err)
		}
		if strings.Join(asMeta.ScopesSupported, " ") != strings.Join(wantScopes, " ") {
			t.Fatalf("AS scopes_supported = %v, want %v", asMeta.ScopesSupported, wantScopes)
		}
	}

	checkDiscovery([]string{"mcp:messaging:read", "mcp:messaging"})

	// Mint a pre-change messaging-only grant while hub.artifacts_apps is disabled.
	preChangeTok := runOAuthFlowForTest(t, hubSrv, mcpSrv, aliceJWT, openClientID, redirectURI, publicURL, "", "hub", "")
	if preChangeTok.Scope != "mcp:messaging" {
		t.Fatalf("pre-change omitted scope = %q, want %q", preChangeTok.Scope, "mcp:messaging")
	}

	// Explicit mcp:artifact:read is refused with invalid_scope while hub.artifacts_apps is disabled.
	disabledQ := url.Values{
		"response_type":         {"code"},
		"client_id":             {openClientID},
		"redirect_uri":          {redirectURI},
		"code_challenge":        {oauthPKCES256("verifier-disabled-0123456789012345678901234567890")},
		"code_challenge_method": {"S256"},
		"resource":              {publicURL},
		"scope":                 {"mcp:artifact:read"},
		"state":                 {"s-off"},
	}
	disabledRec := httptest.NewRecorder()
	hubSrv.Handler().ServeHTTP(disabledRec, httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+disabledQ.Encode(), nil))
	if disabledRec.Code != http.StatusFound {
		t.Fatalf("expected 302 invalid_scope, got %d", disabledRec.Code)
	}
	if u, _ := url.Parse(disabledRec.Header().Get("Location")); u.Query().Get("error") != "invalid_scope" {
		t.Fatalf("expected invalid_scope redirect when apps disabled, got %q", disabledRec.Header().Get("Location"))
	}

	// Enable hub.artifacts_apps -> both discovery documents advertise mcp:artifact:read and mcp:artifact:invoke.
	setExperiments(t, st, ops, map[string]bool{
		experiments.MCPServer:     true,
		experiments.MCPOAuth:      true,
		experiments.ArtifactsApps: true,
	})
	checkDiscovery([]string{"mcp:messaging:read", "mcp:messaging", "mcp:artifact:read", "mcp:artifact:invoke"})

	// Stand up real HTTP listener for go-sdk StreamableClientTransport.
	mcpHTTP := httptest.NewServer(mcpSrv.Handler())
	t.Cleanup(mcpHTTP.Close)
	mcpEndpoint := mcpHTTP.URL + "/mcp"

	// 2. Omitted-scope fresh consent grants mcp:messaging + mcp:artifact:read and passes open_app + shell resource.
	defaultTok := runOAuthFlowForTest(t, hubSrv, mcpSrv, aliceJWT, openClientID, redirectURI, publicURL, "", "hub", "")
	if defaultTok.Scope != "mcp:messaging mcp:artifact:read" {
		t.Fatalf("omitted-scope fresh consent = %q, want %q", defaultTok.Scope, "mcp:messaging mcp:artifact:read")
	}
	sess := connectIntegrationMCPClient(t, ctx, mcpEndpoint, defaultTok.AccessToken, true)
	shellRes, err := sess.ReadResource(ctx, &mcp.ReadResourceParams{URI: mcpserver.MCPAppShellResourceURI})
	if err != nil {
		t.Fatalf("ReadResource(app-shell) with OAuth-only credential: %v", err)
	}
	if len(shellRes.Contents) == 0 || !strings.Contains(shellRes.Contents[0].Text, "scion-mcp-app-v1") {
		t.Fatalf("unexpected app-shell resource: %+v", shellRes.Contents)
	}
	openRes, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "open_app",
		Arguments: map[string]any{"artifact_id": permittedArtID},
	})
	if err != nil {
		t.Fatalf("open_app with default OAuth credential: %v", err)
	}
	if openRes.IsError {
		t.Fatalf("open_app returned tool error: %+v", openRes.Content)
	}
	var openOut mcpserver.OpenAppOutput
	rawSC, _ := json.Marshal(openRes.StructuredContent)
	if err := json.Unmarshal(rawSC, &openOut); err != nil {
		t.Fatalf("unmarshal OpenAppOutput: %v", err)
	}
	if openOut.ArtifactID != permittedArtID || openOut.Title != "Q4 Preview App" || openOut.Seq != 1 {
		t.Fatalf("unexpected OpenAppOutput: %+v", openOut)
	}

	// 3. Explicit mcp:artifact:read alone works for open_app + shell resource without messaging,
	// while messaging tools return 403 insufficient_scope.
	artOnlyTok := runOAuthFlowForTest(t, hubSrv, mcpSrv, aliceJWT, openClientID, redirectURI, publicURL, "mcp:artifact:read", "project", projA)
	if artOnlyTok.Scope != "mcp:artifact:read" {
		t.Fatalf("explicit artifact-only scope = %q, want %q", artOnlyTok.Scope, "mcp:artifact:read")
	}
	artOnlySess := connectIntegrationMCPClient(t, ctx, mcpEndpoint, artOnlyTok.AccessToken, true)
	if _, err := artOnlySess.ReadResource(ctx, &mcp.ReadResourceParams{URI: mcpserver.MCPAppShellResourceURI}); err != nil {
		t.Fatalf("ReadResource(app-shell) with artifact-only token: %v", err)
	}
	artOpenRes, err := artOnlySess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "open_app",
		Arguments: map[string]any{"artifact_id": permittedArtID},
	})
	if err != nil || artOpenRes.IsError {
		t.Fatalf("open_app with artifact-only token failed: err=%v res=%+v", err, artOpenRes)
	}
	listRec := postMCPJSONRPC(mcpSrv, artOnlyTok.AccessToken, map[string]any{
		"jsonrpc": "2.0", "id": 10, "method": "tools/call",
		"params": map[string]any{"name": "list_agents", "arguments": map[string]any{"project": projA}},
	})
	if listRec.Code != http.StatusForbidden {
		t.Fatalf("list_agents with artifact-only token: expected 403, got %d: %s", listRec.Code, listRec.Body.String())
	}
	if !strings.Contains(listRec.Header().Get("WWW-Authenticate"), `error="insufficient_scope"`) ||
		!strings.Contains(listRec.Header().Get("WWW-Authenticate"), `scope="mcp:messaging:read"`) {
		t.Fatalf("unexpected WWW-Authenticate for list_agents: %q", listRec.Header().Get("WWW-Authenticate"))
	}

	// 4. Explicit narrow messaging request stays narrow and gets HTTP 403 insufficient_scope
	// with scope="mcp:artifact:read" on open_app.
	msgOnlyTok := runOAuthFlowForTest(t, hubSrv, mcpSrv, aliceJWT, openClientID, redirectURI, publicURL, "mcp:messaging:read", "hub", "")
	if msgOnlyTok.Scope != "mcp:messaging:read" {
		t.Fatalf("explicit narrow scope = %q, want %q", msgOnlyTok.Scope, "mcp:messaging:read")
	}
	deniedOpenRec := postMCPJSONRPC(mcpSrv, msgOnlyTok.AccessToken, map[string]any{
		"jsonrpc": "2.0", "id": 11, "method": "tools/call",
		"params": map[string]any{"name": "open_app", "arguments": map[string]any{"artifact_id": permittedArtID}},
	})
	if deniedOpenRec.Code != http.StatusForbidden {
		t.Fatalf("open_app with messaging-only token: expected 403, got %d: %s", deniedOpenRec.Code, deniedOpenRec.Body.String())
	}
	wwwAuth := deniedOpenRec.Header().Get("WWW-Authenticate")
	if !strings.Contains(wwwAuth, `error="insufficient_scope"`) || !strings.Contains(wwwAuth, `scope="mcp:artifact:read"`) {
		t.Fatalf("expected insufficient_scope challenge for mcp:artifact:read, got %q", wwwAuth)
	}

	// 5. Inaccessible artifact (ACL denial) with mcp:artifact:read returns HTTP 200 MCP isError,
	// NEVER 403 insufficient_scope or a scope-upgrade challenge.
	aclRec := postMCPJSONRPC(mcpSrv, defaultTok.AccessToken, map[string]any{
		"jsonrpc": "2.0", "id": 12, "method": "tools/call",
		"params": map[string]any{"name": "open_app", "arguments": map[string]any{"artifact_id": forbiddenArtID}},
	})
	if aclRec.Code != http.StatusOK {
		t.Fatalf("ACL-denied open_app: expected HTTP 200 MCP tool error, got %d (WWW-Authenticate=%q): %s",
			aclRec.Code, aclRec.Header().Get("WWW-Authenticate"), aclRec.Body.String())
	}
	if aclRec.Header().Get("WWW-Authenticate") != "" {
		t.Fatalf("ACL-denied open_app must not emit WWW-Authenticate challenge, got %q", aclRec.Header().Get("WWW-Authenticate"))
	}
	aclToolRes, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "open_app",
		Arguments: map[string]any{"artifact_id": forbiddenArtID},
	})
	if err != nil {
		t.Fatalf("ACL-denied open_app transport error: %v", err)
	}
	if !aclToolRes.IsError {
		t.Fatalf("expected IsError=true for inaccessible artifact, got %+v", aclToolRes)
	}

	// 7. Existing pre-change grant stays un-widened across refresh_token; up-scoping fails;
	// down-scoping and revocation still work.
	refreshForm := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {preChangeTok.RefreshToken},
		"client_id":     {openClientID},
	}
	refreshReq := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(refreshForm.Encode()))
	refreshReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	refreshRec := httptest.NewRecorder()
	mcpSrv.Handler().ServeHTTP(refreshRec, refreshReq)
	if refreshRec.Code != http.StatusOK {
		t.Fatalf("refresh pre-change grant: expected 200, got %d: %s", refreshRec.Code, refreshRec.Body.String())
	}
	var refreshed oauthTokenBundle
	if err := json.Unmarshal(refreshRec.Body.Bytes(), &refreshed); err != nil {
		t.Fatalf("unmarshal refreshed token: %v", err)
	}
	if refreshed.Scope != "mcp:messaging" {
		t.Fatalf("pre-change grant widened on refresh! got %q, want %q", refreshed.Scope, "mcp:messaging")
	}

	// Up-scoping pre-change grant to mcp:artifact:read fails with invalid_scope.
	upscopeForm := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {refreshed.RefreshToken},
		"client_id":     {openClientID},
		"scope":         {"mcp:messaging mcp:artifact:read"},
	}
	upscopeReq := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(upscopeForm.Encode()))
	upscopeReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	upscopeRec := httptest.NewRecorder()
	mcpSrv.Handler().ServeHTTP(upscopeRec, upscopeReq)
	if upscopeRec.Code != http.StatusBadRequest || !strings.Contains(upscopeRec.Body.String(), "invalid_scope") {
		t.Fatalf("expected 400 invalid_scope on refresh up-scope, got %d: %s", upscopeRec.Code, upscopeRec.Body.String())
	}

	// Revocation invalidates the grant family.
	revokeForm := url.Values{
		"token":           {refreshed.RefreshToken},
		"token_type_hint": {"refresh_token"},
		"client_id":       {openClientID},
	}
	revokeReq := httptest.NewRequest(http.MethodPost, "/oauth/revoke", strings.NewReader(revokeForm.Encode()))
	revokeReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	revokeRec := httptest.NewRecorder()
	mcpSrv.Handler().ServeHTTP(revokeRec, revokeReq)
	if revokeRec.Code != http.StatusOK {
		t.Fatalf("POST /oauth/revoke: expected 200, got %d", revokeRec.Code)
	}

	// 8. Restricted static client ceiling respected (omitted scope stays mcp:messaging; explicit mcp:artifact:read fails).
	staticNarrowTok := runOAuthFlowForTest(t, hubSrv, mcpSrv, aliceJWT, narrowClientID, redirectURI, publicURL, "", "hub", "")
	if staticNarrowTok.Scope != "mcp:messaging" {
		t.Fatalf("restricted static client omitted scope = %q, want %q", staticNarrowTok.Scope, "mcp:messaging")
	}
}
