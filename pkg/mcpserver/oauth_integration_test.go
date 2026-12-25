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
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/entc"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/mcpserver"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/google/uuid"
	"github.com/knadh/koanf/v2"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
)

func newOAuthIntegrationStack(t *testing.T, publicURL string, staticClients []config.MCPOAuthStaticClientConfig) (*hub.Server, *mcpserver.Server, store.Store, *hub.OperationalSettings) {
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

	hubSrv, err := hub.New(hub.ServerConfig{
		Host:                  "127.0.0.1",
		Port:                  0,
		HubID:                 "oauth-integration-hub",
		HubEndpoint:           "https://hub.example.com",
		AdminEmails:           []string{"alice@example.com"},
		MCPPublicURL:          publicURL,
		MCPPath:               "/mcp",
		MCPOAuthStaticClients: staticClients,
	}, st)
	if err != nil {
		t.Fatalf("hub.New: %v", err)
	}
	ep := hub.NewChannelEventPublisher()
	t.Cleanup(ep.Close)
	t.Cleanup(func() { _ = hubSrv.Shutdown(context.Background()) })
	hubSrv.SetEventPublisher(ep)
	hubSrv.SetDispatcher(&noopMessageDispatcher{})

	ops := hub.NewOperationalSettings(st, koanf.New("."), koanf.New("."))
	if _, err := ops.Refresh(ctx); err != nil {
		t.Fatalf("ops.Refresh: %v", err)
	}
	hubSrv.SetOperationalSettings(ops)

	backend := mcpserver.NewBackend(mcpserver.BackendOptions{
		Transport: &mcpserver.InProcessTransport{Handler: hubSrv.Handler()},
		ExperimentChecker: func(_ context.Context, _ mcpserver.Credential, name string) (bool, error) {
			return hubSrv.ExperimentEnabled(name), nil
		},
		DisableTransportAuth: true,
	})
	mcpSrv, err := mcpserver.New(mcpserver.Options{
		Path:      "/mcp",
		PublicURL: publicURL,
		Backend:   backend,
	})
	if err != nil {
		t.Fatalf("mcpserver.New: %v", err)
	}
	return hubSrv, mcpSrv, st, ops
}

func setExperiments(t *testing.T, st store.Store, ops *hub.OperationalSettings, vals map[string]bool) {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"overrides": vals})
	if err != nil {
		t.Fatalf("marshal overrides: %v", err)
	}
	if _, err := st.UpsertHubSetting(context.Background(), "experiments", raw, "test", -1, "seeded"); err != nil {
		t.Fatalf("UpsertHubSetting: %v", err)
	}
	if _, err := ops.Refresh(context.Background()); err != nil {
		t.Fatalf("ops.Refresh: %v", err)
	}
}

func oauthPKCES256(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func TestMCPOAuth_EndToEndVerticalSlice(t *testing.T) {
	ctx := context.Background()
	const publicURL = "https://mcp.example.com/mcp"
	const clientID = "scion-mcp-e2e"
	const redirectURI = "http://127.0.0.1:41234/callback"

	hubSrv, mcpSrv, st, ops := newOAuthIntegrationStack(t, publicURL, []config.MCPOAuthStaticClientConfig{
		{
			ClientID:     clientID,
			ClientName:   "E2E MCP Client",
			RedirectURIs: []string{"http://127.0.0.1/callback"},
		},
	})

	// Seed an active human user, a project, membership, and an agent.
	userID := uuid.NewString()
	if err := st.CreateUser(ctx, &store.User{
		ID:          userID,
		Email:       "alice@example.com",
		DisplayName: "Alice",
		Role:        store.UserRoleAdmin,
		Status:      "active",
		Kind:        store.UserKindHuman,
	}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	// Add Alice to hub-members group so she can create projects and own them.
	if grp, err := st.GetGroupBySlug(ctx, "hub-members"); err == nil && grp != nil {
		_ = st.AddGroupMember(ctx, &store.GroupMember{
			GroupID:    grp.ID,
			MemberType: "user",
			MemberID:   userID,
			Role:       store.GroupMemberRoleMember,
		})
	}
	userJWT, _, err := hubSrv.GetUserTokenService().MintAccessToken(hub.UserTokenSubject{
		UserID:      userID,
		Email:       "alice@example.com",
		DisplayName: "Alice",
		Role:        store.UserRoleAdmin,
		ClientType:  hub.ClientTypeWeb,
	})
	if err != nil {
		t.Fatalf("MintAccessToken: %v", err)
	}

	// Create the project through the Hub REST API so Alice gets a real project-owner role binding.
	createProjReq := httptest.NewRequest(http.MethodPost, "/api/v1/projects", strings.NewReader(`{"name":"Alpha"}`))
	createProjReq.Header.Set("Authorization", "Bearer "+userJWT)
	createProjReq.Header.Set("Content-Type", "application/json")
	createProjRec := httptest.NewRecorder()
	hubSrv.Handler().ServeHTTP(createProjRec, createProjReq)
	if createProjRec.Code != http.StatusCreated {
		t.Fatalf("POST /api/v1/projects: expected 201, got %d: %s", createProjRec.Code, createProjRec.Body.String())
	}
	var createdProj struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(createProjRec.Body.Bytes(), &createdProj); err != nil || createdProj.ID == "" {
		t.Fatalf("unmarshal created project: %v (%s)", err, createProjRec.Body.String())
	}
	projID := createdProj.ID
	if err := st.CreateAgent(ctx, &store.Agent{
		ID:        uuid.NewString(),
		ProjectID: projID,
		Slug:      "worker-1",
		Name:      "Worker 1",
		Phase:     "running",
	}); err != nil {
		t.Fatalf("CreateAgent: %v", err)
	}

	// 0. Experiment off: fail closed (404 on PRM/AS/token, no resource_metadata in 401).
	setExperiments(t, st, ops, map[string]bool{
		experiments.MCPServer: true,
		experiments.MCPOAuth:  false,
	})
	rec := httptest.NewRecorder()
	mcpSrv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/.well-known/oauth-protected-resource", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 when hub.mcp_oauth is off, got %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	mcpSrv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{}`)))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on unauthenticated /mcp, got %d", rec.Code)
	}
	if strings.Contains(rec.Header().Get("WWW-Authenticate"), "resource_metadata") {
		t.Fatalf("expected no resource_metadata when hub.mcp_oauth is off, got %q", rec.Header().Get("WWW-Authenticate"))
	}

	// Enable both hub.mcp_server and hub.mcp_oauth.
	setExperiments(t, st, ops, map[string]bool{
		experiments.MCPServer: true,
		experiments.MCPOAuth:  true,
	})

	// 1. Unauthenticated POST /mcp returns 401 with RFC 9728 resource_metadata.
	rec = httptest.NewRecorder()
	mcpSrv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{}`)))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec.Code)
	}
	challenges, err := oauthex.ParseWWWAuthenticate([]string{rec.Header().Get("WWW-Authenticate")})
	if err != nil || len(challenges) == 0 {
		t.Fatalf("ParseWWWAuthenticate failed (%v): %q", err, rec.Header().Get("WWW-Authenticate"))
	}
	prmURL := challenges[0].Params["resource_metadata"]
	if prmURL != "https://mcp.example.com/.well-known/oauth-protected-resource/mcp" {
		t.Fatalf("unexpected resource_metadata URL: %q", prmURL)
	}

	// 2. Fetch PRM (both root and path-scoped).
	for _, p := range []string{"/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource/mcp"} {
		rec = httptest.NewRecorder()
		mcpSrv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: expected 200, got %d: %s", p, rec.Code, rec.Body.String())
		}
		var prm oauthex.ProtectedResourceMetadata
		if err := json.Unmarshal(rec.Body.Bytes(), &prm); err != nil {
			t.Fatalf("unmarshal PRM: %v", err)
		}
		if prm.Resource != publicURL || len(prm.AuthorizationServers) != 1 || prm.AuthorizationServers[0] != "https://mcp.example.com" {
			t.Fatalf("unexpected PRM: %+v", prm)
		}
	}

	// 3. Fetch AS metadata.
	rec = httptest.NewRecorder()
	mcpSrv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/.well-known/oauth-authorization-server", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET AS metadata: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var asMeta oauthex.AuthServerMeta
	if err := json.Unmarshal(rec.Body.Bytes(), &asMeta); err != nil {
		t.Fatalf("unmarshal AS metadata: %v", err)
	}
	if asMeta.Issuer != "https://mcp.example.com" ||
		asMeta.AuthorizationEndpoint != "https://hub.example.com/oauth/authorize" ||
		asMeta.TokenEndpoint != "https://mcp.example.com/oauth/token" {
		t.Fatalf("unexpected AS metadata: %+v", asMeta)
	}

	// 4. GET /oauth/authorize on Hub (unauthenticated -> redirects to /auth/login?returnTo=/oauth/consent/<id>).
	verifier := "abcdefghijklmnopqrstuvwxyz0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	challenge := oauthPKCES256(verifier)
	authzQ := url.Values{
		"response_type":         {"code"},
		"client_id":             {clientID},
		"redirect_uri":          {redirectURI},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"resource":              {publicURL},
		"scope":                 {"mcp:messaging"},
		"state":                 {"e2e-state"},
	}
	rec = httptest.NewRecorder()
	hubSrv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+authzQ.Encode(), nil))
	if rec.Code != http.StatusFound {
		t.Fatalf("GET /oauth/authorize: expected 302, got %d: %s", rec.Code, rec.Body.String())
	}
	loginLoc, err := url.Parse(rec.Header().Get("Location"))
	if err != nil || loginLoc.Path != "/auth/login" {
		t.Fatalf("expected /auth/login redirect, got %q", rec.Header().Get("Location"))
	}
	returnTo := loginLoc.Query().Get("returnTo")
	if !strings.HasPrefix(returnTo, "/oauth/consent/") {
		t.Fatalf("expected returnTo=/oauth/consent/<id>, got %q", returnTo)
	}
	consentID := strings.TrimPrefix(returnTo, "/oauth/consent/")

	// 5. GET & POST /api/v1/oauth/consent/{id} as authenticated human user.
	getConsentReq := httptest.NewRequest(http.MethodGet, "/api/v1/oauth/consent/"+consentID, nil)
	getConsentReq.Header.Set("Authorization", "Bearer "+userJWT)
	rec = httptest.NewRecorder()
	hubSrv.Handler().ServeHTTP(rec, getConsentReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET consent: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	approveBody := `{"decision":"approve","boundary_kind":"project","project_id":"` + projID + `"}`
	postConsentReq := httptest.NewRequest(http.MethodPost, "/api/v1/oauth/consent/"+consentID, strings.NewReader(approveBody))
	postConsentReq.Header.Set("Authorization", "Bearer "+userJWT)
	postConsentReq.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	hubSrv.Handler().ServeHTTP(rec, postConsentReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST consent: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var consentResp struct {
		RedirectURL string `json:"redirect_url"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &consentResp); err != nil {
		t.Fatalf("unmarshal consent response: %v", err)
	}
	cbURL, err := url.Parse(consentResp.RedirectURL)
	if err != nil {
		t.Fatalf("parse redirect_url: %v", err)
	}
	authCode := cbURL.Query().Get("code")
	if authCode == "" || cbURL.Query().Get("state") != "e2e-state" {
		t.Fatalf("unexpected callback URL: %q", consentResp.RedirectURL)
	}

	// 6. POST /oauth/token on MCP listener (proxied to Hub).
	tokForm := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {authCode},
		"client_id":     {clientID},
		"redirect_uri":  {redirectURI},
		"code_verifier": {verifier},
		"resource":      {publicURL},
	}
	tokReq := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(tokForm.Encode()))
	tokReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	mcpSrv.Handler().ServeHTTP(rec, tokReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /oauth/token: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var tokResp struct {
		AccessToken string `json:"access_token"`
		TokenType   string `json:"token_type"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &tokResp); err != nil {
		t.Fatalf("unmarshal token response: %v", err)
	}
	if !strings.HasPrefix(tokResp.AccessToken, store.MCPOAuthAccessTokenPrefix) || tokResp.TokenType != "Bearer" || tokResp.ExpiresIn != 3600 {
		t.Fatalf("unexpected token response: %+v", tokResp)
	}

	// 7. Call POST /mcp tool list_agents using the minted scion_oat_* access token!
	rpcBody := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_agents","arguments":{"project":"` + projID + `"}}}`
	mcpReq := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(rpcBody))
	mcpReq.Header.Set("Authorization", "Bearer "+tokResp.AccessToken)
	mcpReq.Header.Set("Content-Type", "application/json")
	mcpReq.Header.Set("Accept", "application/json, text/event-stream")
	rec = httptest.NewRecorder()
	mcpSrv.Handler().ServeHTTP(rec, mcpReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /mcp list_agents: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	respBytes, _ := io.ReadAll(rec.Body)
	if !strings.Contains(string(respBytes), "worker-1") {
		t.Fatalf("expected worker-1 in list_agents tool output, got: %s", string(respBytes))
	}

	// 8. Negative: RFC 8707 resource mismatch at frontDoor (second MCP server with a different PublicURL).
	otherBackend := mcpserver.NewBackend(mcpserver.BackendOptions{
		Transport: &mcpserver.InProcessTransport{Handler: hubSrv.Handler()},
		ExperimentChecker: func(_ context.Context, _ mcpserver.Credential, name string) (bool, error) {
			return hubSrv.ExperimentEnabled(name), nil
		},
		DisableTransportAuth: true,
	})
	otherMCP, err := mcpserver.New(mcpserver.Options{
		Path:      "/mcp",
		PublicURL: "https://other-mcp.example.com/mcp",
		Backend:   otherBackend,
	})
	if err != nil {
		t.Fatalf("mcpserver.New other: %v", err)
	}
	mismatchReq := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(rpcBody))
	mismatchReq.Header.Set("Authorization", "Bearer "+tokResp.AccessToken)
	mismatchReq.Header.Set("Content-Type", "application/json")
	mismatchReq.Header.Set("Accept", "application/json, text/event-stream")
	rec = httptest.NewRecorder()
	otherMCP.Handler().ServeHTTP(rec, mismatchReq)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on RFC 8707 resource mismatch, got %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Header().Get("WWW-Authenticate"), `error="invalid_token"`) {
		t.Fatalf("expected invalid_token in WWW-Authenticate, got %q", rec.Header().Get("WWW-Authenticate"))
	}

	// 9. Negative: Auth code replay revokes the grant and invalidates the already-issued access token.
	replayReq := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(tokForm.Encode()))
	replayReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	mcpSrv.Handler().ServeHTTP(rec, replayReq)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid_grant") {
		t.Fatalf("expected 400 invalid_grant on code replay, got %d: %s", rec.Code, rec.Body.String())
	}

	// Verify Hub directly rejects the revoked access token (bypassing MCP principal cache).
	meReq := httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
	meReq.Header.Set("Authorization", "Bearer "+tokResp.AccessToken)
	rec = httptest.NewRecorder()
	hubSrv.Handler().ServeHTTP(rec, meReq)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 after replay-triggered grant revocation, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestMCPOAuth_NegativeSecurityCases(t *testing.T) {
	ctx := context.Background()
	const publicURL = "https://mcp.example.com/mcp"
	const clientID = "scion-mcp-neg"
	const redirectURI = "http://127.0.0.1:41235/callback"

	hubSrv, _, st, ops := newOAuthIntegrationStack(t, publicURL, []config.MCPOAuthStaticClientConfig{
		{
			ClientID:     clientID,
			ClientName:   "Negative Test Client",
			RedirectURIs: []string{"http://127.0.0.1/callback"},
		},
	})
	setExperiments(t, st, ops, map[string]bool{
		experiments.MCPServer: true,
		experiments.MCPOAuth:  true,
	})

	// 1. Open-redirect refusal on invalid client_id and unregistered redirect_uri.
	for _, rawURL := range []string{
		"/oauth/authorize?client_id=bogus&redirect_uri=https://evil.example/cb",
		"/oauth/authorize?client_id=" + clientID + "&redirect_uri=https://evil.example/cb",
	} {
		rec := httptest.NewRecorder()
		hubSrv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, rawURL, nil))
		if rec.Code != http.StatusBadRequest || rec.Header().Get("Location") != "" {
			t.Fatalf("%s: expected 400 with no Location, got %d Location=%q", rawURL, rec.Code, rec.Header().Get("Location"))
		}
	}

	// 2. Missing/plain PKCE and wrong resource redirect with protocol errors (never issue consent).
	verifier := "abcdefghijklmnopqrstuvwxyz0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	challenge := oauthPKCES256(verifier)
	for _, tc := range []struct {
		name      string
		q         url.Values
		wantError string
	}{
		{
			name: "plain_pkce",
			q: url.Values{
				"response_type": {"code"}, "client_id": {clientID}, "redirect_uri": {redirectURI},
				"code_challenge": {challenge}, "code_challenge_method": {"plain"}, "resource": {publicURL},
			},
			wantError: "error=invalid_request",
		},
		{
			name: "missing_pkce",
			q: url.Values{
				"response_type": {"code"}, "client_id": {clientID}, "redirect_uri": {redirectURI},
				"resource": {publicURL},
			},
			wantError: "error=invalid_request",
		},
		{
			name: "wrong_resource",
			q: url.Values{
				"response_type": {"code"}, "client_id": {clientID}, "redirect_uri": {redirectURI},
				"code_challenge": {challenge}, "code_challenge_method": {"S256"}, "resource": {"https://wrong.example.com/mcp"},
			},
			wantError: "error=invalid_target",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			hubSrv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+tc.q.Encode(), nil))
			if rec.Code != http.StatusFound || !strings.Contains(rec.Header().Get("Location"), tc.wantError) {
				t.Fatalf("expected 302 containing %q, got %d Location=%q", tc.wantError, rec.Code, rec.Header().Get("Location"))
			}
		})
	}

	// 3. Create a valid auth request, then verify non-human / reserved identity is rejected at consent.
	validQ := url.Values{
		"response_type": {"code"}, "client_id": {clientID}, "redirect_uri": {redirectURI},
		"code_challenge": {challenge}, "code_challenge_method": {"S256"}, "resource": {publicURL},
	}
	rec := httptest.NewRecorder()
	hubSrv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+validQ.Encode(), nil))
	if rec.Code != http.StatusFound {
		t.Fatalf("expected 302, got %d", rec.Code)
	}
	loginLoc, _ := url.Parse(rec.Header().Get("Location"))
	consentID := strings.TrimPrefix(loginLoc.Query().Get("returnTo"), "/oauth/consent/")

	// Reserved test-identity email must be rejected at consent.
	reservedEmail := "bot@" + store.TestFixtureEmailDomain
	reservedID := uuid.NewString()
	botJWT, _, err := hubSrv.GetUserTokenService().MintAccessToken(hub.UserTokenSubject{
		UserID:      reservedID,
		Email:       reservedEmail,
		DisplayName: "Reserved Test Bot",
		Role:        store.UserRoleMember,
		ClientType:  hub.ClientTypeWeb,
	})
	if err != nil {
		t.Fatalf("MintAccessToken bot: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/oauth/consent/"+consentID, strings.NewReader(`{"decision":"approve","boundary_kind":"hub"}`))
	req.Header.Set("Authorization", "Bearer "+botJWT)
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	hubSrv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden && rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401/403 for reserved identity at consent, got %d: %s", rec.Code, rec.Body.String())
	}

	// Suspended user must also be rejected at consent.
	suspID := uuid.NewString()
	if err := st.CreateUser(ctx, &store.User{
		ID:          suspID,
		Email:       "suspended@example.com",
		DisplayName: "Suspended User",
		Role:        store.UserRoleMember,
		Status:      "suspended",
		Kind:        store.UserKindHuman,
	}); err != nil {
		t.Fatalf("CreateUser suspended: %v", err)
	}
	suspJWT, _, err := hubSrv.GetUserTokenService().MintAccessToken(hub.UserTokenSubject{
		UserID:      suspID,
		Email:       "suspended@example.com",
		DisplayName: "Suspended User",
		Role:        store.UserRoleMember,
		ClientType:  hub.ClientTypeWeb,
	})
	if err != nil {
		t.Fatalf("MintAccessToken suspended: %v", err)
	}
	req2 := httptest.NewRequest(http.MethodPost, "/api/v1/oauth/consent/"+consentID, strings.NewReader(`{"decision":"approve","boundary_kind":"hub"}`))
	req2.Header.Set("Authorization", "Bearer "+suspJWT)
	req2.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	hubSrv.Handler().ServeHTTP(rec, req2)
	if rec.Code != http.StatusForbidden && rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401/403 for suspended user at consent, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestMCPOAuth_DCR_EndToEndFlow(t *testing.T) {
	ctx := context.Background()
	const publicURL = "https://mcp.example.com/mcp"

	hubSrv, mcpSrv, st, ops := newOAuthIntegrationStack(t, publicURL, nil)

	userID := uuid.NewString()
	if err := st.CreateUser(ctx, &store.User{
		ID:          userID,
		Email:       "alice@example.com",
		DisplayName: "Alice",
		Role:        store.UserRoleAdmin,
		Status:      "active",
		Kind:        store.UserKindHuman,
	}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	userJWT, _, err := hubSrv.GetUserTokenService().MintAccessToken(hub.UserTokenSubject{
		UserID:      userID,
		Email:       "alice@example.com",
		DisplayName: "Alice",
		Role:        store.UserRoleAdmin,
		ClientType:  hub.ClientTypeWeb,
	})
	if err != nil {
		t.Fatalf("MintAccessToken: %v", err)
	}

	// Experiment off: POST /oauth/register fails closed with 404.
	setExperiments(t, st, ops, map[string]bool{
		experiments.MCPServer: true,
		experiments.MCPOAuth:  false,
	})
	dcrPayload := `{"client_name":"Dynamic MCP Client","redirect_uris":["http://127.0.0.1/callback"],"token_endpoint_auth_method":"none"}`
	dcrReqOff := httptest.NewRequest(http.MethodPost, "/oauth/register", strings.NewReader(dcrPayload))
	dcrReqOff.Header.Set("Content-Type", "application/json")
	dcrReqOff.RemoteAddr = "198.51.100.42:55555"
	rec := httptest.NewRecorder()
	mcpSrv.Handler().ServeHTTP(rec, dcrReqOff)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("POST /oauth/register (exp off): expected 404, got %d: %s", rec.Code, rec.Body.String())
	}

	// Enable both hub.mcp_server and hub.mcp_oauth.
	setExperiments(t, st, ops, map[string]bool{
		experiments.MCPServer: true,
		experiments.MCPOAuth:  true,
	})

	// 1. AS metadata advertises CIMD and registration_endpoint.
	rec = httptest.NewRecorder()
	mcpSrv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/.well-known/oauth-authorization-server", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET AS metadata: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var asMeta oauthex.AuthServerMeta
	if err := json.Unmarshal(rec.Body.Bytes(), &asMeta); err != nil {
		t.Fatalf("unmarshal AS metadata: %v", err)
	}
	if !asMeta.ClientIDMetadataDocumentSupported {
		t.Fatalf("expected client_id_metadata_document_supported=true in AS metadata")
	}
	if asMeta.RegistrationEndpoint != "https://mcp.example.com/oauth/register" {
		t.Fatalf("registration_endpoint = %q, want %q", asMeta.RegistrationEndpoint, "https://mcp.example.com/oauth/register")
	}

	// 2. Dynamic Client Registration via MCP listener proxy.
	dcrReq := httptest.NewRequest(http.MethodPost, "/oauth/register", strings.NewReader(dcrPayload))
	dcrReq.Header.Set("Content-Type", "application/json")
	dcrReq.RemoteAddr = "198.51.100.42:55555"
	rec = httptest.NewRecorder()
	mcpSrv.Handler().ServeHTTP(rec, dcrReq)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /oauth/register: expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	var regResp oauthex.ClientRegistrationResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &regResp); err != nil {
		t.Fatalf("unmarshal DCR response: %v", err)
	}
	if !strings.HasPrefix(regResp.ClientID, store.MCPOAuthDCRClientPrefix) {
		t.Fatalf("expected scion_dcr_ client_id, got %q", regResp.ClientID)
	}

	// 3. GET /oauth/authorize using DCR client_id + RFC 8252 ephemeral loopback port.
	const redirectURI = "http://127.0.0.1:54321/callback"
	verifier := "dcr-e2e-verifier-0123456789abcdefghijklmnopqrstuvwxyz"
	challenge := oauthPKCES256(verifier)
	authzQ := url.Values{
		"response_type":         {"code"},
		"client_id":             {regResp.ClientID},
		"redirect_uri":          {redirectURI},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"resource":              {publicURL},
		"scope":                 {"mcp:messaging"},
		"state":                 {"dcr-state"},
	}
	rec = httptest.NewRecorder()
	hubSrv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+authzQ.Encode(), nil))
	if rec.Code != http.StatusFound {
		t.Fatalf("GET /oauth/authorize: expected 302, got %d: %s", rec.Code, rec.Body.String())
	}
	loginLoc, err := url.Parse(rec.Header().Get("Location"))
	if err != nil || !strings.HasPrefix(loginLoc.Query().Get("returnTo"), "/oauth/consent/") {
		t.Fatalf("unexpected authorize redirect: %q", rec.Header().Get("Location"))
	}
	consentID := strings.TrimPrefix(loginLoc.Query().Get("returnTo"), "/oauth/consent/")

	// 4. Approve consent.
	approveReq := httptest.NewRequest(http.MethodPost, "/api/v1/oauth/consent/"+consentID, strings.NewReader(`{"decision":"approve","boundary_kind":"hub"}`))
	approveReq.Header.Set("Authorization", "Bearer "+userJWT)
	approveReq.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	hubSrv.Handler().ServeHTTP(rec, approveReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST consent: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var consentResp struct {
		RedirectURL string `json:"redirect_url"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &consentResp); err != nil {
		t.Fatalf("unmarshal consent response: %v", err)
	}
	cbURL, err := url.Parse(consentResp.RedirectURL)
	if err != nil {
		t.Fatalf("parse redirect_url: %v", err)
	}
	authCode := cbURL.Query().Get("code")
	if authCode == "" {
		t.Fatalf("missing code in redirect_url %q", consentResp.RedirectURL)
	}

	// 5. Exchange code at POST /oauth/token via MCP listener.
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {authCode},
		"client_id":     {regResp.ClientID},
		"redirect_uri":  {redirectURI},
		"code_verifier": {verifier},
		"resource":      {publicURL},
	}
	tokReq := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(form.Encode()))
	tokReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	mcpSrv.Handler().ServeHTTP(rec, tokReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /oauth/token: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var tokResp struct {
		AccessToken string `json:"access_token"`
		TokenType   string `json:"token_type"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &tokResp); err != nil {
		t.Fatalf("unmarshal token response: %v", err)
	}
	if !strings.HasPrefix(tokResp.AccessToken, store.MCPOAuthAccessTokenPrefix) {
		t.Fatalf("expected scion_oat_ access token, got %q", tokResp.AccessToken)
	}

	// 6. Call POST /mcp (initialize) using the minted scion_oat_* token.
	initBody := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"dcr-e2e","version":"1.0"}}}`
	mcpReq := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader([]byte(initBody)))
	mcpReq.Header.Set("Authorization", "Bearer "+tokResp.AccessToken)
	mcpReq.Header.Set("Content-Type", "application/json")
	mcpReq.Header.Set("Accept", "application/json, text/event-stream")
	rec = httptest.NewRecorder()
	mcpSrv.Handler().ServeHTTP(rec, mcpReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /mcp initialize with DCR OAuth token: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"serverInfo"`) {
		t.Fatalf("expected MCP initialize result, got: %s", rec.Body.String())
	}
}

func TestOAuth21_RefreshRotationAndRevokeProxy(t *testing.T) {
	ctx := context.Background()
	publicURL := "https://mcp.example.com/mcp"
	staticClients := []config.MCPOAuthStaticClientConfig{
		{
			ClientID:     "p3-proxy-client",
			ClientName:   "P3 Proxy Client",
			RedirectURIs: []string{"http://127.0.0.1/callback"},
		},
	}

	hubSrv, mcpSrv, st, ops := newOAuthIntegrationStack(t, publicURL, staticClients)
	setExperiments(t, st, ops, map[string]bool{
		experiments.MCPServer: true,
		experiments.MCPOAuth:  true,
	})

	alice := &store.User{
		ID:          uuid.NewString(),
		Email:       "alice@example.com",
		DisplayName: "Alice",
		Role:        store.UserRoleAdmin,
		Status:      "active",
		Kind:        store.UserKindHuman,
	}
	if err := st.CreateUser(ctx, alice); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	aliceJWT, _, err := hubSrv.GetUserTokenService().MintAccessToken(hub.UserTokenSubject{
		UserID:      alice.ID,
		Email:       alice.Email,
		DisplayName: alice.DisplayName,
		Role:        alice.Role,
		ClientType:  hub.ClientTypeWeb,
	})
	if err != nil {
		t.Fatalf("MintAccessToken: %v", err)
	}

	// 1. Check AS metadata advertises refresh_token + revocation_endpoint via MCP listener.
	asRec := httptest.NewRecorder()
	mcpSrv.Handler().ServeHTTP(asRec, httptest.NewRequest(http.MethodGet, "/.well-known/oauth-authorization-server", nil))
	if asRec.Code != http.StatusOK {
		t.Fatalf("AS metadata expected 200, got %d: %s", asRec.Code, asRec.Body.String())
	}
	var asMeta oauthex.AuthServerMeta
	if err := json.Unmarshal(asRec.Body.Bytes(), &asMeta); err != nil {
		t.Fatalf("decode AS meta: %v", err)
	}
	if asMeta.RevocationEndpoint != "https://mcp.example.com/oauth/revoke" {
		t.Fatalf("unexpected revocation_endpoint %q", asMeta.RevocationEndpoint)
	}

	// 2. Authorize + Consent + Initial token exchange via MCP listener.
	verifier := "abcdefghijklmnopqrstuvwxyz0123456789-._~PROXY"
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	redirectURI := "http://127.0.0.1:49300/callback"

	authQ := url.Values{
		"response_type":         {"code"},
		"client_id":             {"p3-proxy-client"},
		"redirect_uri":          {redirectURI},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"resource":              {publicURL},
		"scope":                 {"mcp:messaging"},
		"state":                 {"st-p3"},
	}
	authReq := httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+authQ.Encode(), nil)
	authReq.Header.Set("Authorization", "Bearer "+aliceJWT)
	authRec := httptest.NewRecorder()
	hubSrv.Handler().ServeHTTP(authRec, authReq)
	if authRec.Code != http.StatusFound {
		t.Fatalf("authorize expected 302, got %d: %s", authRec.Code, authRec.Body.String())
	}
	consentID := strings.TrimPrefix(authRec.Header().Get("Location"), "/oauth/consent/")

	consentReq := httptest.NewRequest(http.MethodPost, "/api/v1/oauth/consent/"+consentID, strings.NewReader(`{"decision":"approve","boundary_kind":"hub"}`))
	consentReq.Header.Set("Authorization", "Bearer "+aliceJWT)
	consentReq.Header.Set("Content-Type", "application/json")
	consentRec := httptest.NewRecorder()
	hubSrv.Handler().ServeHTTP(consentRec, consentReq)
	if consentRec.Code != http.StatusOK {
		t.Fatalf("consent expected 200, got %d: %s", consentRec.Code, consentRec.Body.String())
	}
	var consentResp struct {
		RedirectURL string `json:"redirect_url"`
	}
	if err := json.Unmarshal(consentRec.Body.Bytes(), &consentResp); err != nil {
		t.Fatalf("decode consent: %v", err)
	}
	u, err := url.Parse(consentResp.RedirectURL)
	if err != nil {
		t.Fatalf("parse redirect: %v", err)
	}
	code := u.Query().Get("code")

	tokForm := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"client_id":     {"p3-proxy-client"},
		"redirect_uri":  {redirectURI},
		"code_verifier": {verifier},
		"resource":      {publicURL},
	}
	tokReq := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(tokForm.Encode()))
	tokReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	tokRec := httptest.NewRecorder()
	mcpSrv.Handler().ServeHTTP(tokRec, tokReq)
	if tokRec.Code != http.StatusOK {
		t.Fatalf("token exchange expected 200, got %d: %s", tokRec.Code, tokRec.Body.String())
	}
	var initial struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	if err := json.Unmarshal(tokRec.Body.Bytes(), &initial); err != nil {
		t.Fatalf("decode token response: %v", err)
	}
	if !strings.HasPrefix(initial.RefreshToken, store.MCPOAuthRefreshTokenPrefix) {
		t.Fatalf("expected scion_ort_ refresh token, got %q", initial.RefreshToken)
	}

	// 3. Refresh via MCP listener POST /oauth/token.
	refForm := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {initial.RefreshToken},
		"client_id":     {"p3-proxy-client"},
		"resource":      {publicURL},
	}
	refReq := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(refForm.Encode()))
	refReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	refRec := httptest.NewRecorder()
	mcpSrv.Handler().ServeHTTP(refRec, refReq)
	if refRec.Code != http.StatusOK {
		t.Fatalf("refresh expected 200, got %d: %s", refRec.Code, refRec.Body.String())
	}
	var refreshed struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	if err := json.Unmarshal(refRec.Body.Bytes(), &refreshed); err != nil {
		t.Fatalf("decode refresh response: %v", err)
	}

	// 4. Revoke refresh token via MCP listener POST /oauth/revoke.
	revForm := url.Values{
		"token":           {refreshed.RefreshToken},
		"token_type_hint": {"refresh_token"},
		"client_id":       {"p3-proxy-client"},
	}
	revReq := httptest.NewRequest(http.MethodPost, "/oauth/revoke", strings.NewReader(revForm.Encode()))
	revReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	revRec := httptest.NewRecorder()
	mcpSrv.Handler().ServeHTTP(revRec, revReq)
	if revRec.Code != http.StatusOK {
		t.Fatalf("revoke expected 200, got %d: %s", revRec.Code, revRec.Body.String())
	}
	if revRec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("expected Cache-Control: no-store on /oauth/revoke, got %q", revRec.Header().Get("Cache-Control"))
	}

	// 5. Revoked access token is now rejected at /mcp with 401.
	mcpReq := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	mcpReq.Header.Set("Authorization", "Bearer "+refreshed.AccessToken)
	mcpReq.Header.Set("Content-Type", "application/json")
	mcpRec := httptest.NewRecorder()
	mcpSrv.Handler().ServeHTTP(mcpRec, mcpReq)
	if mcpRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 after /oauth/revoke, got %d: %s", mcpRec.Code, mcpRec.Body.String())
	}
}

func TestMCPOAuth_GrantsAPI_SessionOnlyAndRevocation(t *testing.T) {
	ctx := context.Background()
	const publicURL = "https://mcp.example.com/mcp"
	const clientID = "scion-grants-e2e"
	const redirectURI = "http://127.0.0.1:41239/callback"

	hubSrv, mcpSrv, st, ops := newOAuthIntegrationStack(t, publicURL, []config.MCPOAuthStaticClientConfig{
		{
			ClientID:     clientID,
			ClientName:   "Grants E2E Client",
			RedirectURIs: []string{"http://127.0.0.1/callback"},
		},
	})
	setExperiments(t, st, ops, map[string]bool{
		experiments.MCPServer: true,
		experiments.MCPOAuth:  true,
	})

	aliceID := uuid.NewString()
	bobID := uuid.NewString()
	for _, u := range []*store.User{
		{ID: aliceID, Email: "alice@example.com", DisplayName: "Alice", Role: store.UserRoleAdmin, Status: "active", Kind: store.UserKindHuman},
		{ID: bobID, Email: "bob@example.com", DisplayName: "Bob", Role: store.UserRoleMember, Status: "active", Kind: store.UserKindHuman},
	} {
		if err := st.CreateUser(ctx, u); err != nil {
			t.Fatalf("CreateUser %s: %v", u.Email, err)
		}
	}

	aliceJWT, _, err := hubSrv.GetUserTokenService().MintAccessToken(hub.UserTokenSubject{
		UserID: aliceID, Email: "alice@example.com", DisplayName: "Alice", Role: store.UserRoleAdmin, ClientType: hub.ClientTypeWeb,
	})
	if err != nil {
		t.Fatalf("MintAccessToken alice: %v", err)
	}
	bobJWT, _, err := hubSrv.GetUserTokenService().MintAccessToken(hub.UserTokenSubject{
		UserID: bobID, Email: "bob@example.com", DisplayName: "Bob", Role: store.UserRoleMember, ClientType: hub.ClientTypeWeb,
	})
	if err != nil {
		t.Fatalf("MintAccessToken bob: %v", err)
	}

	// Mint an OAuth grant + scion_oat_* token for Alice through the real OAuth flow.
	verifier := "grants-e2e-verifier-012345678901234567890123456789012"
	authQ := url.Values{
		"response_type":         {"code"},
		"client_id":             {clientID},
		"redirect_uri":          {redirectURI},
		"code_challenge":        {oauthPKCES256(verifier)},
		"code_challenge_method": {"S256"},
		"resource":              {publicURL},
		"scope":                 {"mcp:messaging"},
	}
	authReq := httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+authQ.Encode(), nil)
	authReq.Header.Set("Authorization", "Bearer "+aliceJWT)
	rec := httptest.NewRecorder()
	hubSrv.Handler().ServeHTTP(rec, authReq)
	if rec.Code != http.StatusFound {
		t.Fatalf("authorize status = %d, want 302", rec.Code)
	}
	consentID := strings.TrimPrefix(rec.Header().Get("Location"), "/oauth/consent/")

	approveReq := httptest.NewRequest(http.MethodPost, "/api/v1/oauth/consent/"+consentID, strings.NewReader(`{"decision":"approve","boundary_kind":"hub"}`))
	approveReq.Header.Set("Authorization", "Bearer "+aliceJWT)
	approveReq.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	hubSrv.Handler().ServeHTTP(rec, approveReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("approve status = %d: %s", rec.Code, rec.Body.String())
	}
	var approveOut struct {
		RedirectURL string `json:"redirect_url"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &approveOut); err != nil {
		t.Fatalf("unmarshal approve: %v", err)
	}
	cbURL, _ := url.Parse(approveOut.RedirectURL)
	code := cbURL.Query().Get("code")

	tokForm := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {redirectURI},
		"client_id":     {clientID},
		"code_verifier": {verifier},
		"resource":      {publicURL},
	}
	tokReq := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(tokForm.Encode()))
	tokReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	mcpSrv.Handler().ServeHTTP(rec, tokReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("token status = %d: %s", rec.Code, rec.Body.String())
	}
	var tokResp struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &tokResp); err != nil {
		t.Fatalf("unmarshal token: %v", err)
	}
	oauthToken := tokResp.AccessToken

	// Add Alice to hub-members and create a project via Hub API so she gets a
	// project-owner binding and can mint a valid UAT (scion_pat_*).
	if grp, err := st.GetGroupBySlug(ctx, "hub-members"); err == nil && grp != nil {
		_ = st.AddGroupMember(ctx, &store.GroupMember{
			GroupID:    grp.ID,
			MemberType: "user",
			MemberID:   aliceID,
			Role:       store.GroupMemberRoleMember,
		})
	}
	createProjReq := httptest.NewRequest(http.MethodPost, "/api/v1/projects", strings.NewReader(`{"name":"Grants Test Project","slug":"grants-test-project"}`))
	createProjReq.Header.Set("Authorization", "Bearer "+aliceJWT)
	createProjReq.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	hubSrv.Handler().ServeHTTP(rec, createProjReq)
	if rec.Code != http.StatusCreated && rec.Code != http.StatusOK {
		t.Fatalf("create project status = %d: %s", rec.Code, rec.Body.String())
	}
	var projOut struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &projOut); err != nil {
		t.Fatalf("unmarshal project: %v", err)
	}
	uatBody := `{"name":"test-pat","boundary":{"kind":"project","projectId":"` + projOut.ID + `"},"scopes":["project:read"]}`
	uatReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/tokens", strings.NewReader(uatBody))
	uatReq.Header.Set("Authorization", "Bearer "+aliceJWT)
	uatReq.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	hubSrv.Handler().ServeHTTP(rec, uatReq)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create UAT status = %d: %s", rec.Code, rec.Body.String())
	}
	var uatResp struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &uatResp); err != nil {
		t.Fatalf("unmarshal UAT: %v", err)
	}

	// Create a valid recorded agent JWT to verify agent refusal (403, not 401).
	agentID := uuid.NewString()
	if err := st.CreateAgent(ctx, &store.Agent{
		ID:        agentID,
		Slug:      "grants-agent",
		Name:      "grants-agent",
		ProjectID: projOut.ID,
		Phase:     "running",
	}); err != nil {
		t.Fatalf("CreateAgent: %v", err)
	}
	agentToken, agentCred, err := hubSrv.GetAgentTokenService().SignAgentToken(hub.AgentTokenGrant{
		AgentID:   agentID,
		ProjectID: projOut.ID,
		Scopes:    []hub.AgentTokenScope{hub.ScopeAgentStatusUpdate},
	}, "run-1")
	if err != nil {
		t.Fatalf("SignAgentToken: %v", err)
	}
	if err := st.CreateAgentCredential(ctx, agentCred); err != nil {
		t.Fatalf("CreateAgentCredential: %v", err)
	}

	// 1. Non-session credentials (OAuth token, UAT, agent token) are refused on GET /api/v1/users/me/oauth-grants.
	for _, tc := range []struct {
		name  string
		token string
	}{
		{name: "oauth_access_token", token: oauthToken},
		{name: "uat_pat", token: uatResp.Token},
		{name: "agent_token", token: agentToken},
	} {
		t.Run("refuse_"+tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/api/v1/users/me/oauth-grants", nil)
			r.Header.Set("Authorization", "Bearer "+tc.token)
			rec := httptest.NewRecorder()
			hubSrv.Handler().ServeHTTP(rec, r)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("GET oauth-grants with %s: status = %d, want 403 (%s)", tc.name, rec.Code, rec.Body.String())
			}
		})
	}

	// 2. Interactive user JWT lists Alice's grant.
	listReq := httptest.NewRequest(http.MethodGet, "/api/v1/users/me/oauth-grants", nil)
	listReq.Header.Set("Authorization", "Bearer "+aliceJWT)
	rec = httptest.NewRecorder()
	hubSrv.Handler().ServeHTTP(rec, listReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET oauth-grants status = %d: %s", rec.Code, rec.Body.String())
	}
	var listResp struct {
		Grants []struct {
			ID         string `json:"id"`
			ClientID   string `json:"client_id"`
			ClientName string `json:"client_name"`
		} `json:"grants"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("unmarshal grants: %v", err)
	}
	if len(listResp.Grants) != 1 || listResp.Grants[0].ClientID != clientID {
		t.Fatalf("unexpected grants list: %+v", listResp.Grants)
	}
	grantID := listResp.Grants[0].ID

	// 3. Bob cannot delete Alice's grant (404).
	bobDel := httptest.NewRequest(http.MethodDelete, "/api/v1/users/me/oauth-grants/"+grantID, nil)
	bobDel.Header.Set("Authorization", "Bearer "+bobJWT)
	rec = httptest.NewRecorder()
	hubSrv.Handler().ServeHTTP(rec, bobDel)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("Bob DELETE Alice's grant status = %d, want 404", rec.Code)
	}

	// 4. Alice revokes her grant; subsequent MCP request with the scion_oat_* token fails with 401.
	aliceDel := httptest.NewRequest(http.MethodDelete, "/api/v1/users/me/oauth-grants/"+grantID, nil)
	aliceDel.Header.Set("Authorization", "Bearer "+aliceJWT)
	rec = httptest.NewRecorder()
	hubSrv.Handler().ServeHTTP(rec, aliceDel)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("Alice DELETE grant status = %d, want 204 (%s)", rec.Code, rec.Body.String())
	}

	// Verify /api/v1/auth/me immediately rejects the revoked scion_oat_* token.
	meReq := httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
	meReq.Header.Set("Authorization", "Bearer "+oauthToken)
	rec = httptest.NewRecorder()
	hubSrv.Handler().ServeHTTP(rec, meReq)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("revoked scion_oat_* on /api/v1/auth/me: status = %d, want 401", rec.Code)
	}
}
