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

package mcpoauth_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/mcpoauth"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeDeps struct {
	st            store.Store
	exps          map[string]bool
	mcpPublicURL  string
	mcpPath       string
	webPublicURL  string
	staticClients []config.MCPOAuthStaticClientConfig
	activeSession bool
	caller        principal.UserIdentity
	callerErr     error
	reservedEmail map[string]bool
	canAccessProj bool
	now           time.Time
	auditEvents   []string
	auditRecords  []auditRecord
}

type auditRecord struct {
	EventType string
	Details   map[string]any
}

func (f *fakeDeps) Store() store.Store                                 { return f.st }
func (f *fakeDeps) ExperimentEnabled(name string) bool                 { return f.exps[name] }
func (f *fakeDeps) MCPListenerEnabled() bool                           { return true }
func (f *fakeDeps) MCPPublicURL() string                               { return f.mcpPublicURL }
func (f *fakeDeps) MCPPath() string                                    { return f.mcpPath }
func (f *fakeDeps) WebPublicURL() string                               { return f.webPublicURL }
func (f *fakeDeps) StaticClients() []config.MCPOAuthStaticClientConfig { return f.staticClients }
func (f *fakeDeps) HasActiveWebSession(*http.Request) bool             { return f.activeSession }
func (f *fakeDeps) InteractiveHumanCaller(*http.Request) (principal.UserIdentity, error) {
	return f.caller, f.callerErr
}
func (f *fakeDeps) IsReservedIdentity(email string) bool { return f.reservedEmail[email] }
func (f *fakeDeps) CanAccessProject(context.Context, principal.UserIdentity, string) (bool, error) {
	return f.canAccessProj, nil
}
func (f *fakeDeps) EmitAuditEvent(_ context.Context, eventType string, _ string, details map[string]any) {
	f.auditEvents = append(f.auditEvents, eventType)
	f.auditRecords = append(f.auditRecords, auditRecord{EventType: eventType, Details: details})
}
func (f *fakeDeps) ClientIP(*http.Request) string { return "" }
func (f *fakeDeps) Now() time.Time                { return f.now }

func pkceS256(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func TestResolveCanonicalEndpoints(t *testing.T) {
	ep, ok := mcpoauth.ResolveCanonicalEndpoints("https://mcp.example.com/mcp", "/mcp", "https://hub.example.com")
	require.True(t, ok)
	assert.Equal(t, "https://mcp.example.com/mcp", ep.ResourceURL)
	assert.Equal(t, "https://mcp.example.com", ep.IssuerURL)
	assert.Equal(t, "https://mcp.example.com/.well-known/oauth-protected-resource/mcp", ep.PRMURL)
	assert.Equal(t, "https://hub.example.com/oauth/authorize", ep.AuthorizationEndpoint)
	assert.Equal(t, "https://mcp.example.com/oauth/token", ep.TokenEndpoint)

	// Loopback HTTP allowed
	ep, ok = mcpoauth.ResolveCanonicalEndpoints("http://127.0.0.1:9820/mcp", "/mcp", "http://127.0.0.1:8080")
	require.True(t, ok)
	assert.Equal(t, "http://127.0.0.1:9820/mcp", ep.ResourceURL)

	// Non-HTTPS outside loopback rejected (fail closed)
	_, ok = mcpoauth.ResolveCanonicalEndpoints("http://mcp.example.com/mcp", "/mcp", "https://hub.example.com")
	assert.False(t, ok)

	// Empty or fragment/userinfo rejected
	_, ok = mcpoauth.ResolveCanonicalEndpoints("", "/mcp", "https://hub.example.com")
	assert.False(t, ok)
	_, ok = mcpoauth.ResolveCanonicalEndpoints("https://user@mcp.example.com/mcp", "/mcp", "")
	assert.False(t, ok)
	_, ok = mcpoauth.ResolveCanonicalEndpoints("https://mcp.example.com/mcp#frag", "/mcp", "")
	assert.False(t, ok)
}

func TestValidateRedirectURI(t *testing.T) {
	registered := []string{
		"https://claude.ai/api/mcp/auth_callback",
		"http://127.0.0.1/callback",
		"http://localhost/callback",
		"http://[::1]/callback",
	}

	assert.True(t, mcpoauth.ValidateRedirectURI(registered, "https://claude.ai/api/mcp/auth_callback"))
	// RFC 8252 §7.3 loopback ephemeral ports
	assert.True(t, mcpoauth.ValidateRedirectURI(registered, "http://127.0.0.1:49152/callback"))
	assert.True(t, mcpoauth.ValidateRedirectURI(registered, "http://localhost:8976/callback"))
	assert.True(t, mcpoauth.ValidateRedirectURI(registered, "http://[::1]:55555/callback"))

	// Rejections
	assert.False(t, mcpoauth.ValidateRedirectURI(registered, "http://127.0.0.1:49152/other"))
	assert.False(t, mcpoauth.ValidateRedirectURI(registered, "http://evil.example/callback"))
	assert.False(t, mcpoauth.ValidateRedirectURI(registered, "https://claude.ai/api/mcp/auth_callback#frag"))
	assert.False(t, mcpoauth.ValidateRedirectURI(registered, "https://user@claude.ai/api/mcp/auth_callback"))
	assert.False(t, mcpoauth.ValidateRedirectURI([]string{"http://evil.example/cb"}, "http://evil.example/cb"))
}

func TestScopesAndCeiling(t *testing.T) {
	scopes, err := mcpoauth.ValidateAndNormalizeScopes("", nil)
	require.NoError(t, err)
	assert.Equal(t, []string{mcpoauth.ScopeMessaging}, scopes)

	scopes, err = mcpoauth.ValidateAndNormalizeScopes("mcp:messaging:read", nil)
	require.NoError(t, err)
	assert.Equal(t, []string{mcpoauth.ScopeMessagingRead}, scopes)

	ceiling, ok := mcpoauth.CeilingForScopes(scopes)
	require.True(t, ok)
	assert.Equal(t, permissions.CeilingVersionV1, ceiling.Version)
	assert.True(t, ceiling.Allows("inbox.read"))
	assert.False(t, ceiling.Allows("inbox.write"))
	assert.False(t, ceiling.Allows("agent.message"))

	_, err = mcpoauth.ValidateAndNormalizeScopes("mcp:unknown", nil)
	assert.Error(t, err)

	_, err = mcpoauth.ValidateAndNormalizeScopes("mcp:messaging", []string{mcpoauth.ScopeMessagingRead})
	assert.Error(t, err)
}

func TestService_AuthorizeConsentTokenAndReplayRevocation(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)

	userID := uuid.NewString()
	require.NoError(t, cs.CreateUser(ctx, &store.User{
		ID:          userID,
		Email:       "alice@example.com",
		DisplayName: "Alice",
		Role:        store.UserRoleMember,
		Status:      "active",
		Kind:        store.UserKindHuman,
	}))

	now := time.Now().UTC().Truncate(time.Microsecond)
	deps := &fakeDeps{
		st:           cs,
		exps:         map[string]bool{experiments.MCPServer: true, experiments.MCPOAuth: true},
		mcpPublicURL: "https://mcp.example.com/mcp",
		mcpPath:      "/mcp",
		webPublicURL: "https://hub.example.com",
		staticClients: []config.MCPOAuthStaticClientConfig{{
			ClientID:     "scion-mcp-test",
			ClientName:   "Scion Test Client",
			RedirectURIs: []string{"http://127.0.0.1/callback"},
		}},
		activeSession: true,
		caller:        principal.NewAuthenticatedUser(userID, "alice@example.com", "Alice", store.UserRoleMember, "session"),
		reservedEmail: map[string]bool{"reserved@test.local": true},
		canAccessProj: true,
		now:           now,
	}
	svc := mcpoauth.New(deps)

	// Open-redirect refusal on invalid client_id or redirect_uri (must NOT redirect)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/oauth/authorize?client_id=unknown&redirect_uri=https://evil.example/cb", nil)
	svc.HandleAuthorize(rec, req)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Empty(t, rec.Header().Get("Location"))

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/oauth/authorize?client_id=scion-mcp-test&redirect_uri=https://evil.example/cb", nil)
	svc.HandleAuthorize(rec, req)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Empty(t, rec.Header().Get("Location"))

	// Plain PKCE rejected with redirect error
	verifier := "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	challenge := pkceS256(verifier)
	rec = httptest.NewRecorder()
	q := url.Values{
		"response_type":         {"code"},
		"client_id":             {"scion-mcp-test"},
		"redirect_uri":          {"http://127.0.0.1:44444/callback"},
		"code_challenge":        {challenge},
		"code_challenge_method": {"plain"},
		"resource":              {"https://mcp.example.com/mcp"},
		"state":                 {"s1"},
	}
	svc.HandleAuthorize(rec, httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+q.Encode(), nil))
	assert.Equal(t, http.StatusFound, rec.Code)
	assert.Contains(t, rec.Header().Get("Location"), "error=invalid_request")

	// Valid authorize
	q.Set("code_challenge_method", "S256")
	rec = httptest.NewRecorder()
	svc.HandleAuthorize(rec, httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+q.Encode(), nil))
	require.Equal(t, http.StatusFound, rec.Code)
	loc := rec.Header().Get("Location")
	require.True(t, strings.HasPrefix(loc, "/oauth/consent/"))
	reqID := strings.TrimPrefix(loc, "/oauth/consent/")

	// Consent GET returns sanitized fields (no code_challenge)
	rec = httptest.NewRecorder()
	svc.HandleConsent(rec, httptest.NewRequest(http.MethodGet, "/api/v1/oauth/consent/"+reqID, nil), reqID)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.NotContains(t, rec.Body.String(), challenge)

	// Consent POST approve
	body, _ := json.Marshal(mcpoauth.ConsentDecisionRequest{Decision: "approve", BoundaryKind: "hub"})
	consentReq := httptest.NewRequest(http.MethodPost, "/api/v1/oauth/consent/"+reqID, bytes.NewReader(body))
	consentReq.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	svc.HandleConsent(rec, consentReq, reqID)
	require.Equal(t, http.StatusOK, rec.Code)
	var decisionResp mcpoauth.ConsentDecisionResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &decisionResp))
	parsedRedirect, err := url.Parse(decisionResp.RedirectURL)
	require.NoError(t, err)
	code := parsedRedirect.Query().Get("code")
	require.NotEmpty(t, code)
	assert.Equal(t, "s1", parsedRedirect.Query().Get("state"))

	// Token exchange
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"client_id":     {"scion-mcp-test"},
		"redirect_uri":  {"http://127.0.0.1:44444/callback"},
		"code_verifier": {verifier},
		"resource":      {"https://mcp.example.com/mcp"},
	}
	tokReq := httptest.NewRequest(http.MethodPost, "/api/v1/mcp-oauth/token", strings.NewReader(form.Encode()))
	tokReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	svc.HandleToken(rec, tokReq)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
	var tokResp mcpoauth.TokenResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &tokResp))
	require.True(t, strings.HasPrefix(tokResp.AccessToken, store.MCPOAuthAccessTokenPrefix))

	// Validate access token succeeds
	ident, err := svc.ValidateAccessToken(ctx, tokResp.AccessToken)
	require.NoError(t, err)
	assert.Equal(t, principal.CredentialKindOAuth, ident.CredentialKind())
	assert.Equal(t, "https://mcp.example.com/mcp", ident.OAuthResource())

	// Experiment off fails closed
	deps.exps[experiments.MCPOAuth] = false
	_, err = svc.ValidateAccessToken(ctx, tokResp.AccessToken)
	assert.ErrorIs(t, err, mcpoauth.ErrInvalidToken)
	deps.exps[experiments.MCPOAuth] = true

	// Replay of auth code must fail with invalid_grant AND revoke the grant + access token!
	tokReq2 := httptest.NewRequest(http.MethodPost, "/api/v1/mcp-oauth/token", strings.NewReader(form.Encode()))
	tokReq2.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	svc.HandleToken(rec, tokReq2)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, rec.Body.String(), "invalid_grant")
	assert.Contains(t, deps.auditEvents, "mcp_oauth.auth_code_replay")

	// Previously issued access token is now revoked!
	_, err = svc.ValidateAccessToken(ctx, tokResp.AccessToken)
	assert.ErrorIs(t, err, mcpoauth.ErrInvalidToken)
}

func TestService_TokenEndpointNegativeCases(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)

	userID := uuid.NewString()
	require.NoError(t, cs.CreateUser(ctx, &store.User{
		ID:          userID,
		Email:       "bob@example.com",
		DisplayName: "Bob",
		Role:        store.UserRoleMember,
		Status:      "active",
		Kind:        store.UserKindHuman,
	}))

	const (
		validClientID    = "scion-mcp-neg-client"
		validRedirectURI = "http://127.0.0.1:44444/callback"
		validResource    = "https://mcp.example.com/mcp"
		validVerifier    = "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	)
	baseNow := time.Now().UTC().Truncate(time.Microsecond)

	newFixture := func() (*fakeDeps, *mcpoauth.Service) {
		deps := &fakeDeps{
			st:           cs,
			exps:         map[string]bool{experiments.MCPServer: true, experiments.MCPOAuth: true},
			mcpPublicURL: validResource,
			mcpPath:      "/mcp",
			webPublicURL: "https://hub.example.com",
			staticClients: []config.MCPOAuthStaticClientConfig{{
				ClientID:     validClientID,
				ClientName:   "Negative Test Client",
				RedirectURIs: []string{"http://127.0.0.1/callback"},
			}},
			activeSession: true,
			caller:        principal.NewAuthenticatedUser(userID, "bob@example.com", "Bob", store.UserRoleMember, "session"),
			canAccessProj: true,
			now:           baseNow,
		}
		return deps, mcpoauth.New(deps)
	}

	mintFreshCode := func(t *testing.T, svc *mcpoauth.Service) string {
		t.Helper()
		q := url.Values{
			"response_type":         {"code"},
			"client_id":             {validClientID},
			"redirect_uri":          {validRedirectURI},
			"code_challenge":        {pkceS256(validVerifier)},
			"code_challenge_method": {"S256"},
			"resource":              {validResource},
			"state":                 {"st-neg"},
		}
		rec := httptest.NewRecorder()
		svc.HandleAuthorize(rec, httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+q.Encode(), nil))
		require.Equal(t, http.StatusFound, rec.Code)
		loc := rec.Header().Get("Location")
		require.True(t, strings.HasPrefix(loc, "/oauth/consent/"))
		reqID := strings.TrimPrefix(loc, "/oauth/consent/")

		body, err := json.Marshal(mcpoauth.ConsentDecisionRequest{Decision: "approve", BoundaryKind: "hub"})
		require.NoError(t, err)
		consentReq := httptest.NewRequest(http.MethodPost, "/api/v1/oauth/consent/"+reqID, bytes.NewReader(body))
		consentReq.Header.Set("Content-Type", "application/json")
		rec = httptest.NewRecorder()
		svc.HandleConsent(rec, consentReq, reqID)
		require.Equal(t, http.StatusOK, rec.Code)

		var decisionResp mcpoauth.ConsentDecisionResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &decisionResp))
		parsed, err := url.Parse(decisionResp.RedirectURL)
		require.NoError(t, err)
		code := parsed.Query().Get("code")
		require.NotEmpty(t, code)
		return code
	}

	postToken := func(svc *mcpoauth.Service, form url.Values) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/mcp-oauth/token", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		svc.HandleToken(rec, req)
		return rec
	}

	// Control check: valid request mints a scion_oat_ token.
	t.Run("valid_control", func(t *testing.T) {
		_, svc := newFixture()
		code := mintFreshCode(t, svc)
		rec := postToken(svc, url.Values{
			"grant_type":    {"authorization_code"},
			"code":          {code},
			"client_id":     {validClientID},
			"redirect_uri":  {validRedirectURI},
			"code_verifier": {validVerifier},
			"resource":      {validResource},
		})
		require.Equal(t, http.StatusOK, rec.Code)
		assert.Contains(t, rec.Body.String(), store.MCPOAuthAccessTokenPrefix)
	})

	cases := []struct {
		name      string
		mutate    func(deps *fakeDeps, form url.Values)
		wantError string
	}{
		{
			name: "wrong_pkce_verifier",
			mutate: func(_ *fakeDeps, form url.Values) {
				form.Set("code_verifier", "zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz")
			},
			wantError: "invalid_grant",
		},
		{
			name: "malformed_pkce_verifier_too_short",
			mutate: func(_ *fakeDeps, form url.Values) {
				form.Set("code_verifier", "short-verifier")
			},
			wantError: "invalid_grant",
		},
		{
			name: "malformed_pkce_verifier_invalid_chars",
			mutate: func(_ *fakeDeps, form url.Values) {
				form.Set("code_verifier", "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOE!@#")
			},
			wantError: "invalid_grant",
		},
		{
			name: "missing_resource",
			mutate: func(_ *fakeDeps, form url.Values) {
				form.Del("resource")
			},
			wantError: "invalid_target",
		},
		{
			name: "mismatched_resource",
			mutate: func(_ *fakeDeps, form url.Values) {
				form.Set("resource", "https://other-mcp.example.com/mcp")
			},
			wantError: "invalid_target",
		},
		{
			name: "mismatched_client_id",
			mutate: func(_ *fakeDeps, form url.Values) {
				form.Set("client_id", "other-client-id")
			},
			wantError: "invalid_grant",
		},
		{
			name: "mismatched_redirect_uri_alternate_loopback_port",
			mutate: func(_ *fakeDeps, form url.Values) {
				form.Set("redirect_uri", "http://127.0.0.1:55555/callback")
			},
			wantError: "invalid_grant",
		},
		{
			name: "expired_auth_code",
			mutate: func(deps *fakeDeps, _ url.Values) {
				deps.now = baseNow.Add(61 * time.Second)
			},
			wantError: "invalid_grant",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			deps, svc := newFixture()
			code := mintFreshCode(t, svc)
			form := url.Values{
				"grant_type":    {"authorization_code"},
				"code":          {code},
				"client_id":     {validClientID},
				"redirect_uri":  {validRedirectURI},
				"code_verifier": {validVerifier},
				"resource":      {validResource},
			}
			tc.mutate(deps, form)

			rec := postToken(svc, form)
			assert.Equal(t, http.StatusBadRequest, rec.Code)
			assert.NotContains(t, rec.Body.String(), store.MCPOAuthAccessTokenPrefix)
			var errResp map[string]string
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
			assert.Equal(t, tc.wantError, errResp["error"])
		})
	}
}

func TestService_ConsentProjectBoundaryMembershipDenied(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)

	userID := uuid.NewString()
	require.NoError(t, cs.CreateUser(ctx, &store.User{
		ID:          userID,
		Email:       "nonmember@example.com",
		DisplayName: "Non Member",
		Role:        store.UserRoleMember,
		Status:      "active",
		Kind:        store.UserKindHuman,
	}))

	deps := &fakeDeps{
		st:           cs,
		exps:         map[string]bool{experiments.MCPServer: true, experiments.MCPOAuth: true},
		mcpPublicURL: "https://mcp.example.com/mcp",
		mcpPath:      "/mcp",
		webPublicURL: "https://hub.example.com",
		staticClients: []config.MCPOAuthStaticClientConfig{{
			ClientID:     "scion-mcp-proj-test",
			ClientName:   "Project Test Client",
			RedirectURIs: []string{"http://127.0.0.1/callback"},
		}},
		activeSession: true,
		caller:        principal.NewAuthenticatedUser(userID, "nonmember@example.com", "Non Member", store.UserRoleMember, "session"),
		canAccessProj: false,
		now:           time.Now().UTC().Truncate(time.Microsecond),
	}
	svc := mcpoauth.New(deps)

	q := url.Values{
		"response_type":         {"code"},
		"client_id":             {"scion-mcp-proj-test"},
		"redirect_uri":          {"http://127.0.0.1:44445/callback"},
		"code_challenge":        {pkceS256("dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk")},
		"code_challenge_method": {"S256"},
		"resource":              {"https://mcp.example.com/mcp"},
	}
	rec := httptest.NewRecorder()
	svc.HandleAuthorize(rec, httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+q.Encode(), nil))
	require.Equal(t, http.StatusFound, rec.Code)
	reqID := strings.TrimPrefix(rec.Header().Get("Location"), "/oauth/consent/")

	body, err := json.Marshal(mcpoauth.ConsentDecisionRequest{
		Decision:     "approve",
		BoundaryKind: "project",
		ProjectID:    uuid.NewString(),
	})
	require.NoError(t, err)
	consentReq := httptest.NewRequest(http.MethodPost, "/api/v1/oauth/consent/"+reqID, bytes.NewReader(body))
	consentReq.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	svc.HandleConsent(rec, consentReq, reqID)
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.NotContains(t, rec.Body.String(), "code=")
	assert.Contains(t, rec.Body.String(), "access_denied")
}

func TestService_ConsentCSRFAndContentType(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)

	userID := uuid.NewString()
	require.NoError(t, cs.CreateUser(ctx, &store.User{
		ID:          userID,
		Email:       "csrf@example.com",
		DisplayName: "CSRF Tester",
		Role:        store.UserRoleMember,
		Status:      "active",
		Kind:        store.UserKindHuman,
	}))

	deps := &fakeDeps{
		st:           cs,
		exps:         map[string]bool{experiments.MCPServer: true, experiments.MCPOAuth: true},
		mcpPublicURL: "https://mcp.example.com/mcp",
		mcpPath:      "/mcp",
		webPublicURL: "https://hub.example.com",
		staticClients: []config.MCPOAuthStaticClientConfig{{
			ClientID:     "scion-mcp-csrf-test",
			ClientName:   "CSRF Test Client",
			RedirectURIs: []string{"http://127.0.0.1/callback"},
		}},
		activeSession: true,
		caller:        principal.NewAuthenticatedUser(userID, "csrf@example.com", "CSRF Tester", store.UserRoleMember, "session"),
		canAccessProj: true,
		now:           time.Now().UTC().Truncate(time.Microsecond),
	}
	svc := mcpoauth.New(deps)

	newAuthRequest := func(t *testing.T) string {
		t.Helper()
		q := url.Values{
			"response_type":         {"code"},
			"client_id":             {"scion-mcp-csrf-test"},
			"redirect_uri":          {"http://127.0.0.1:45555/callback"},
			"code_challenge":        {pkceS256("dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk")},
			"code_challenge_method": {"S256"},
			"resource":              {"https://mcp.example.com/mcp"},
		}
		rec := httptest.NewRecorder()
		svc.HandleAuthorize(rec, httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+q.Encode(), nil))
		require.Equal(t, http.StatusFound, rec.Code)
		loc := rec.Header().Get("Location")
		require.True(t, strings.HasPrefix(loc, "/oauth/consent/"))
		return strings.TrimPrefix(loc, "/oauth/consent/")
	}

	approveBody, err := json.Marshal(mcpoauth.ConsentDecisionRequest{Decision: "approve", BoundaryKind: "hub"})
	require.NoError(t, err)

	// Permitted controls first.
	t.Run("allowed_same_origin_json", func(t *testing.T) {
		reqID := newAuthRequest(t)
		req := httptest.NewRequest(http.MethodPost, "https://hub.example.com/api/v1/oauth/consent/"+reqID, bytes.NewReader(approveBody))
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		req.Header.Set("Origin", "https://hub.example.com")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		svc.HandleConsent(rec, req, reqID)
		require.Equal(t, http.StatusOK, rec.Code)
		var resp mcpoauth.ConsentDecisionResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Contains(t, resp.RedirectURL, "code=")
	})

	t.Run("allowed_headerless_json", func(t *testing.T) {
		reqID := newAuthRequest(t)
		req := httptest.NewRequest(http.MethodPost, "https://hub.example.com/api/v1/oauth/consent/"+reqID, bytes.NewReader(approveBody))
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
		rec := httptest.NewRecorder()
		svc.HandleConsent(rec, req, reqID)
		require.Equal(t, http.StatusOK, rec.Code)
		var resp mcpoauth.ConsentDecisionResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Contains(t, resp.RedirectURL, "code=")
	})

	// Rejected CSRF and Content-Type cases.
	rejectCases := []struct {
		name         string
		secFetchSite string
		origin       string
		contentType  string
		wantStatus   int
	}{
		{
			name:         "cross_site_sec_fetch_site",
			secFetchSite: "cross-site",
			origin:       "https://evil.example.com",
			contentType:  "application/json",
			wantStatus:   http.StatusForbidden,
		},
		{
			name:         "same_site_foreign_origin",
			secFetchSite: "same-site",
			origin:       "https://evil.example.com",
			contentType:  "application/json",
			wantStatus:   http.StatusForbidden,
		},
		{
			name:        "origin_null",
			origin:      "null",
			contentType: "application/json",
			wantStatus:  http.StatusForbidden,
		},
		{
			name:         "text_plain_content_type",
			secFetchSite: "same-origin",
			origin:       "https://hub.example.com",
			contentType:  "text/plain",
			wantStatus:   http.StatusUnsupportedMediaType,
		},
	}

	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			reqID := newAuthRequest(t)
			req := httptest.NewRequest(http.MethodPost, "https://hub.example.com/api/v1/oauth/consent/"+reqID, bytes.NewReader(approveBody))
			if tc.secFetchSite != "" {
				req.Header.Set("Sec-Fetch-Site", tc.secFetchSite)
			}
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			if tc.contentType != "" {
				req.Header.Set("Content-Type", tc.contentType)
			}
			rec := httptest.NewRecorder()
			svc.HandleConsent(rec, req, reqID)
			assert.Equal(t, tc.wantStatus, rec.Code)
			assert.NotContains(t, rec.Body.String(), "code=")

			// Auth request must remain unconsumed so no code was issued.
			stored, err := cs.GetMCPOAuthAuthRequest(ctx, reqID)
			require.NoError(t, err)
			assert.Nil(t, stored.ConsumedAt)
		})
	}
}

func TestService_AuthorizeResourceValidation(t *testing.T) {
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)

	deps := &fakeDeps{
		st:           cs,
		exps:         map[string]bool{experiments.MCPServer: true, experiments.MCPOAuth: true},
		mcpPublicURL: "https://mcp.example.com/mcp",
		mcpPath:      "/mcp",
		webPublicURL: "https://hub.example.com",
		staticClients: []config.MCPOAuthStaticClientConfig{{
			ClientID:     "scion-mcp-res-test",
			ClientName:   "Resource Test Client",
			RedirectURIs: []string{"http://127.0.0.1/callback"},
		}},
		activeSession: true,
		now:           time.Now().UTC().Truncate(time.Microsecond),
	}
	svc := mcpoauth.New(deps)

	cases := []struct {
		name     string
		resource string
		omit     bool
	}{
		{name: "missing_resource", omit: true},
		{name: "mismatched_resource", resource: "https://other.example.com/mcp"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			q := url.Values{
				"response_type":         {"code"},
				"client_id":             {"scion-mcp-res-test"},
				"redirect_uri":          {"http://127.0.0.1:46666/callback"},
				"code_challenge":        {pkceS256("dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk")},
				"code_challenge_method": {"S256"},
				"state":                 {"preserve-me-123"},
			}
			if !tc.omit {
				q.Set("resource", tc.resource)
			}
			rec := httptest.NewRecorder()
			svc.HandleAuthorize(rec, httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+q.Encode(), nil))
			require.Equal(t, http.StatusFound, rec.Code)

			loc, err := url.Parse(rec.Header().Get("Location"))
			require.NoError(t, err)
			assert.Equal(t, "127.0.0.1:46666", loc.Host)
			assert.Equal(t, "/callback", loc.Path)
			assert.Equal(t, "invalid_target", loc.Query().Get("error"))
			assert.Equal(t, "preserve-me-123", loc.Query().Get("state"))
		})
	}
}
