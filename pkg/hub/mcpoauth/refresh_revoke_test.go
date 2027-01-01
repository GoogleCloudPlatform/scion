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
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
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
	"github.com/modelcontextprotocol/go-sdk/oauthex"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type recordedAuditEvent struct {
	eventType string
	details   map[string]any
}

type threadSafeFakeDeps struct {
	mu            sync.Mutex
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
	auditRecords  []recordedAuditEvent
}

func (f *threadSafeFakeDeps) Store() store.Store { return f.st }
func (f *threadSafeFakeDeps) ExperimentEnabled(name string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.exps[name]
}
func (f *threadSafeFakeDeps) MCPListenerEnabled() bool { return true }
func (f *threadSafeFakeDeps) MCPPublicURL() string     { return f.mcpPublicURL }
func (f *threadSafeFakeDeps) MCPPath() string          { return f.mcpPath }
func (f *threadSafeFakeDeps) WebPublicURL() string     { return f.webPublicURL }
func (f *threadSafeFakeDeps) StaticClients() []config.MCPOAuthStaticClientConfig {
	return f.staticClients
}
func (f *threadSafeFakeDeps) ClientIP(*http.Request) string          { return "" }
func (f *threadSafeFakeDeps) HasActiveWebSession(*http.Request) bool { return f.activeSession }
func (f *threadSafeFakeDeps) InteractiveHumanCaller(*http.Request) (principal.UserIdentity, error) {
	return f.caller, f.callerErr
}
func (f *threadSafeFakeDeps) IsReservedIdentity(email string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reservedEmail[email]
}
func (f *threadSafeFakeDeps) CanAccessProject(context.Context, principal.UserIdentity, string) (bool, error) {
	return f.canAccessProj, nil
}
func (f *threadSafeFakeDeps) EmitAuditEvent(_ context.Context, eventType string, _ string, details map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.auditEvents = append(f.auditEvents, eventType)
	copied := make(map[string]any, len(details))
	for k, v := range details {
		copied[k] = v
	}
	f.auditRecords = append(f.auditRecords, recordedAuditEvent{eventType: eventType, details: copied})
}
func (f *threadSafeFakeDeps) records() []recordedAuditEvent {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]recordedAuditEvent, len(f.auditRecords))
	copy(out, f.auditRecords)
	return out
}
func (f *threadSafeFakeDeps) Now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now
}
func (f *threadSafeFakeDeps) setNow(t time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.now = t
}
func (f *threadSafeFakeDeps) events() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.auditEvents))
	copy(out, f.auditEvents)
	return out
}

func setupOAuthTestFixture(t *testing.T, scope string) (*mcpoauth.Service, *threadSafeFakeDeps, *entadapter.CompositeStore, *store.User, mcpoauth.TokenResponse) {
	t.Helper()
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)

	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	user := &store.User{
		ID:          uuid.NewString(),
		Email:       "alice-" + uuid.NewString()[:8] + "@example.com",
		DisplayName: "Alice",
		Role:        store.UserRoleMember,
		Status:      "active",
		Kind:        store.UserKindHuman,
	}
	require.NoError(t, cs.CreateUser(ctx, user))

	deps := &threadSafeFakeDeps{
		st: cs,
		exps: map[string]bool{
			experiments.MCPServer: true,
			experiments.MCPOAuth:  true,
		},
		mcpPublicURL: "https://mcp.example.com/mcp",
		mcpPath:      "/mcp",
		webPublicURL: "https://hub.example.com",
		staticClients: []config.MCPOAuthStaticClientConfig{
			{
				ClientID:     "client-a",
				ClientName:   "Client A",
				RedirectURIs: []string{"http://127.0.0.1/callback"},
			},
			{
				ClientID:     "client-b",
				ClientName:   "Client B",
				RedirectURIs: []string{"http://127.0.0.1/callback"},
			},
		},
		activeSession: true,
		caller:        principal.NewAuthenticatedUser(user.ID, user.Email, user.DisplayName, user.Role, "web"),
		reservedEmail: map[string]bool{},
		canAccessProj: true,
		now:           now,
	}
	svc := mcpoauth.New(deps)

	verifier := "abcdefghijklmnopqrstuvwxyz0123456789-._~ABCD"
	challenge := pkceS256(verifier)
	redirectURI := "http://127.0.0.1:49200/callback"

	q := url.Values{
		"response_type":         {"code"},
		"client_id":             {"client-a"},
		"redirect_uri":          {redirectURI},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"resource":              {"https://mcp.example.com/mcp"},
		"scope":                 {scope},
		"state":                 {"st-1"},
	}
	authRec := httptest.NewRecorder()
	svc.HandleAuthorize(authRec, httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+q.Encode(), nil))
	require.Equal(t, http.StatusFound, authRec.Code)
	loc := authRec.Header().Get("Location")
	require.True(t, strings.HasPrefix(loc, "/oauth/consent/"))
	reqID := strings.TrimPrefix(loc, "/oauth/consent/")

	approveBody, _ := json.Marshal(map[string]string{
		"decision":      "approve",
		"boundary_kind": string(permissions.BoundaryKindHub),
	})
	consentReq := httptest.NewRequest(http.MethodPost, "/api/v1/oauth/consent/"+reqID, bytes.NewReader(approveBody))
	consentReq.Header.Set("Content-Type", "application/json")
	consentRec := httptest.NewRecorder()
	svc.HandleConsent(consentRec, consentReq, reqID)
	require.Equal(t, http.StatusOK, consentRec.Code)
	var consentResp struct {
		RedirectURL string `json:"redirect_url"`
	}
	require.NoError(t, json.Unmarshal(consentRec.Body.Bytes(), &consentResp))
	u, err := url.Parse(consentResp.RedirectURL)
	require.NoError(t, err)
	code := u.Query().Get("code")
	require.NotEmpty(t, code)

	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"client_id":     {"client-a"},
		"redirect_uri":  {redirectURI},
		"code_verifier": {verifier},
		"resource":      {"https://mcp.example.com/mcp"},
	}
	tokReq := httptest.NewRequest(http.MethodPost, "/api/v1/mcp-oauth/token", strings.NewReader(form.Encode()))
	tokReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	tokRec := httptest.NewRecorder()
	svc.HandleToken(tokRec, tokReq)
	require.Equal(t, http.StatusOK, tokRec.Code, tokRec.Body.String())

	var tokResp mcpoauth.TokenResponse
	require.NoError(t, json.Unmarshal(tokRec.Body.Bytes(), &tokResp))
	require.True(t, strings.HasPrefix(tokResp.AccessToken, store.MCPOAuthAccessTokenPrefix))
	require.True(t, strings.HasPrefix(tokResp.RefreshToken, store.MCPOAuthRefreshTokenPrefix))
	return svc, deps, cs, user, tokResp
}

func postForm(handler http.HandlerFunc, target string, form url.Values) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, target, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	handler(rec, req)
	return rec
}

func TestAuthorizationServerMetadata_AdvertisesRefreshAndRevoke(t *testing.T) {
	svc, _, _, _, _ := setupOAuthTestFixture(t, mcpoauth.ScopeMessaging)

	rec := httptest.NewRecorder()
	svc.HandleAuthorizationServerMetadata(rec, httptest.NewRequest(http.MethodGet, "/.well-known/oauth-authorization-server", nil))
	require.Equal(t, http.StatusOK, rec.Code)

	var meta oauthex.AuthServerMeta
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &meta))
	assert.Contains(t, meta.GrantTypesSupported, "authorization_code")
	assert.Contains(t, meta.GrantTypesSupported, "refresh_token")
	assert.Equal(t, "https://mcp.example.com/oauth/revoke", meta.RevocationEndpoint)
	assert.Equal(t, []string{"none"}, meta.RevocationEndpointAuthMethodsSupported)
}

func TestRefreshRotation_HappyPathAndScopeDownscoping(t *testing.T) {
	ctx := context.Background()
	svc, deps, _, _, initial := setupOAuthTestFixture(t, mcpoauth.ScopeMessaging)

	// Happy path refresh (preserving grant scopes).
	deps.setNow(deps.Now().Add(30 * time.Minute))
	rec := postForm(svc.HandleToken, "/api/v1/mcp-oauth/token", url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {initial.RefreshToken},
		"client_id":     {"client-a"},
		"resource":      {"https://mcp.example.com/mcp"},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
	assert.Equal(t, "no-cache", rec.Header().Get("Pragma"))

	var refreshed mcpoauth.TokenResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &refreshed))
	assert.True(t, strings.HasPrefix(refreshed.AccessToken, store.MCPOAuthAccessTokenPrefix))
	assert.True(t, strings.HasPrefix(refreshed.RefreshToken, store.MCPOAuthRefreshTokenPrefix))
	assert.NotEqual(t, initial.AccessToken, refreshed.AccessToken)
	assert.NotEqual(t, initial.RefreshToken, refreshed.RefreshToken)
	assert.Equal(t, mcpoauth.ScopeMessaging, refreshed.Scope)

	ident, err := svc.ValidateAccessToken(ctx, refreshed.AccessToken)
	require.NoError(t, err)
	assert.True(t, ident.Ceiling().Allows("inbox.write"))
	assert.True(t, ident.Ceiling().Allows("agent.message"))

	// Down-scope from mcp:messaging to mcp:messaging:read.
	deps.setNow(deps.Now().Add(10 * time.Minute))
	rec2 := postForm(svc.HandleToken, "/api/v1/mcp-oauth/token", url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {refreshed.RefreshToken},
		"client_id":     {"client-a"},
		"scope":         {mcpoauth.ScopeMessagingRead},
	})
	require.Equal(t, http.StatusOK, rec2.Code, rec2.Body.String())

	var downscoped mcpoauth.TokenResponse
	require.NoError(t, json.Unmarshal(rec2.Body.Bytes(), &downscoped))
	assert.Equal(t, mcpoauth.ScopeMessagingRead, downscoped.Scope)

	readIdent, err := svc.ValidateAccessToken(ctx, downscoped.AccessToken)
	require.NoError(t, err)
	assert.Equal(t, permissions.CeilingVersionV1, readIdent.Ceiling().Version)
	assert.True(t, readIdent.Ceiling().Allows("inbox.read"))
	assert.False(t, readIdent.Ceiling().Allows("inbox.write"))
	assert.False(t, readIdent.Ceiling().Allows("agent.message"))
}

func TestRefreshRotation_RejectsScopeUpscoping(t *testing.T) {
	svc, _, _, _, initial := setupOAuthTestFixture(t, mcpoauth.ScopeMessagingRead)

	// Up-scoping from mcp:messaging:read to mcp:messaging must fail with invalid_scope.
	rec := postForm(svc.HandleToken, "/api/v1/mcp-oauth/token", url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {initial.RefreshToken},
		"client_id":     {"client-a"},
		"scope":         {mcpoauth.ScopeMessaging},
	})
	require.Equal(t, http.StatusBadRequest, rec.Code)
	var errBody map[string]string
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errBody))
	assert.Equal(t, "invalid_scope", errBody["error"])

	// Unknown scope must fail with invalid_scope.
	rec2 := postForm(svc.HandleToken, "/api/v1/mcp-oauth/token", url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {initial.RefreshToken},
		"client_id":     {"client-a"},
		"scope":         {"mcp:admin"},
	})
	require.Equal(t, http.StatusBadRequest, rec2.Code)
	require.NoError(t, json.Unmarshal(rec2.Body.Bytes(), &errBody))
	assert.Equal(t, "invalid_scope", errBody["error"])
}

func TestRefreshRotation_NegativeSecurityChecks(t *testing.T) {
	ctx := context.Background()

	t.Run("wrong client_id", func(t *testing.T) {
		svc, _, _, _, initial := setupOAuthTestFixture(t, mcpoauth.ScopeMessaging)
		rec := postForm(svc.HandleToken, "/api/v1/mcp-oauth/token", url.Values{
			"grant_type":    {"refresh_token"},
			"refresh_token": {initial.RefreshToken},
			"client_id":     {"client-b"},
		})
		assert.Equal(t, http.StatusBadRequest, rec.Code)
		assert.Contains(t, rec.Body.String(), "invalid_grant")
	})

	t.Run("wrong resource", func(t *testing.T) {
		svc, _, _, _, initial := setupOAuthTestFixture(t, mcpoauth.ScopeMessaging)
		rec := postForm(svc.HandleToken, "/api/v1/mcp-oauth/token", url.Values{
			"grant_type":    {"refresh_token"},
			"refresh_token": {initial.RefreshToken},
			"client_id":     {"client-a"},
			"resource":      {"https://evil.example.com/mcp"},
		})
		assert.Equal(t, http.StatusBadRequest, rec.Code)
		assert.Contains(t, rec.Body.String(), "invalid_target")
	})

	t.Run("30-day idle expiry", func(t *testing.T) {
		svc, deps, _, _, initial := setupOAuthTestFixture(t, mcpoauth.ScopeMessaging)
		deps.setNow(deps.Now().Add(30 * 24 * time.Hour))
		rec := postForm(svc.HandleToken, "/api/v1/mcp-oauth/token", url.Values{
			"grant_type":    {"refresh_token"},
			"refresh_token": {initial.RefreshToken},
			"client_id":     {"client-a"},
		})
		assert.Equal(t, http.StatusBadRequest, rec.Code)
		assert.Contains(t, rec.Body.String(), "invalid_grant")
	})

	t.Run("90-day absolute lifetime cap", func(t *testing.T) {
		svc, deps, _, _, initial := setupOAuthTestFixture(t, mcpoauth.ScopeMessaging)
		currentRT := initial.RefreshToken
		// Refresh every 25 days: day 25, day 50, day 75 all succeed.
		for _, day := range []int{25, 50, 75} {
			deps.setNow(time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC).Add(time.Duration(day) * 24 * time.Hour))
			rec := postForm(svc.HandleToken, "/api/v1/mcp-oauth/token", url.Values{
				"grant_type":    {"refresh_token"},
				"refresh_token": {currentRT},
				"client_id":     {"client-a"},
			})
			require.Equal(t, http.StatusOK, rec.Code, "day %d: %s", day, rec.Body.String())
			var resp mcpoauth.TokenResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
			currentRT = resp.RefreshToken
		}
		// At day 90 (even though only 15 days since last refresh, < 30d idle TTL),
		// the 90-day absolute cap rejects refresh!
		deps.setNow(time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC).Add(90 * 24 * time.Hour))
		rec := postForm(svc.HandleToken, "/api/v1/mcp-oauth/token", url.Values{
			"grant_type":    {"refresh_token"},
			"refresh_token": {currentRT},
			"client_id":     {"client-a"},
		})
		assert.Equal(t, http.StatusBadRequest, rec.Code)
		assert.Contains(t, rec.Body.String(), "invalid_grant")
	})

	t.Run("suspended user", func(t *testing.T) {
		svc, _, cs, user, initial := setupOAuthTestFixture(t, mcpoauth.ScopeMessaging)
		user.Status = "suspended"
		require.NoError(t, cs.UpdateUser(ctx, user))
		rec := postForm(svc.HandleToken, "/api/v1/mcp-oauth/token", url.Values{
			"grant_type":    {"refresh_token"},
			"refresh_token": {initial.RefreshToken},
			"client_id":     {"client-a"},
		})
		assert.Equal(t, http.StatusBadRequest, rec.Code)
		assert.Contains(t, rec.Body.String(), "invalid_grant")
	})

	t.Run("reserved identity user", func(t *testing.T) {
		svc, deps, _, user, initial := setupOAuthTestFixture(t, mcpoauth.ScopeMessaging)
		deps.mu.Lock()
		deps.reservedEmail[user.Email] = true
		deps.mu.Unlock()
		rec := postForm(svc.HandleToken, "/api/v1/mcp-oauth/token", url.Values{
			"grant_type":    {"refresh_token"},
			"refresh_token": {initial.RefreshToken},
			"client_id":     {"client-a"},
		})
		assert.Equal(t, http.StatusBadRequest, rec.Code)
		assert.Contains(t, rec.Body.String(), "invalid_grant")
	})
}

func TestRefreshRotation_SequentialReuseRevokesGrantFamily(t *testing.T) {
	ctx := context.Background()
	svc, deps, _, _, initial := setupOAuthTestFixture(t, mcpoauth.ScopeMessaging)

	// Rotate rt1 -> rt2 + at2.
	rec1 := postForm(svc.HandleToken, "/api/v1/mcp-oauth/token", url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {initial.RefreshToken},
		"client_id":     {"client-a"},
	})
	require.Equal(t, http.StatusOK, rec1.Code)
	var rot mcpoauth.TokenResponse
	require.NoError(t, json.Unmarshal(rec1.Body.Bytes(), &rot))

	// Sanity check: at2 is valid before reuse.
	_, err := svc.ValidateAccessToken(ctx, rot.AccessToken)
	require.NoError(t, err)

	// Reuse rotated rt1 -> must return 400 invalid_grant and revoke entire grant family!
	recReuse := postForm(svc.HandleToken, "/api/v1/mcp-oauth/token", url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {initial.RefreshToken},
		"client_id":     {"client-a"},
	})
	require.Equal(t, http.StatusBadRequest, recReuse.Code)
	assert.Contains(t, recReuse.Body.String(), "invalid_grant")
	assert.Contains(t, deps.events(), "mcp_oauth.refresh_token_reuse")

	// Both initial access token and rotated access token must now be invalid.
	_, err = svc.ValidateAccessToken(ctx, initial.AccessToken)
	assert.ErrorIs(t, err, mcpoauth.ErrInvalidToken)
	_, err = svc.ValidateAccessToken(ctx, rot.AccessToken)
	assert.ErrorIs(t, err, mcpoauth.ErrInvalidToken)

	// Successor refresh token rt2 must also be revoked and rejected.
	recRT2 := postForm(svc.HandleToken, "/api/v1/mcp-oauth/token", url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {rot.RefreshToken},
		"client_id":     {"client-a"},
	})
	assert.Equal(t, http.StatusBadRequest, recRT2.Code)
	assert.Contains(t, recRT2.Body.String(), "invalid_grant")
}

func TestRefreshRotation_ConcurrentRaceAndReuseDetection(t *testing.T) {
	ctx := context.Background()
	svc, deps, _, _, initial := setupOAuthTestFixture(t, mcpoauth.ScopeMessaging)

	start := make(chan struct{})
	var wg sync.WaitGroup
	results := make([]*httptest.ResponseRecorder, 2)

	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			results[idx] = postForm(svc.HandleToken, "/api/v1/mcp-oauth/token", url.Values{
				"grant_type":    {"refresh_token"},
				"refresh_token": {initial.RefreshToken},
				"client_id":     {"client-a"},
			})
		}(i)
	}
	close(start)
	wg.Wait()

	var successes, failures int
	var winnerAccess, winnerRefresh string
	for _, rec := range results {
		switch rec.Code {
		case http.StatusOK:
			successes++
			var resp mcpoauth.TokenResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
			winnerAccess = resp.AccessToken
			winnerRefresh = resp.RefreshToken
		case http.StatusBadRequest:
			failures++
			assert.Contains(t, rec.Body.String(), "invalid_grant")
		default:
			t.Fatalf("unexpected status %d: %s", rec.Code, rec.Body.String())
		}
	}

	// Exactly one winner and one loser; the loser detects reuse and revokes the whole family.
	assert.Equal(t, 1, successes)
	assert.Equal(t, 1, failures)
	assert.Contains(t, deps.events(), "mcp_oauth.refresh_token_reuse")

	// After concurrent reuse, the entire grant family (including winner's tokens) must be revoked.
	_, err := svc.ValidateAccessToken(ctx, initial.AccessToken)
	assert.ErrorIs(t, err, mcpoauth.ErrInvalidToken)
	_, err = svc.ValidateAccessToken(ctx, winnerAccess)
	assert.ErrorIs(t, err, mcpoauth.ErrInvalidToken)

	recFollowup := postForm(svc.HandleToken, "/api/v1/mcp-oauth/token", url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {winnerRefresh},
		"client_id":     {"client-a"},
	})
	assert.Equal(t, http.StatusBadRequest, recFollowup.Code)
}

func TestHandleRevoke_RFC7009(t *testing.T) {
	ctx := context.Background()

	t.Run("revoke access token leaves grant and refresh token active", func(t *testing.T) {
		svc, deps, _, _, initial := setupOAuthTestFixture(t, mcpoauth.ScopeMessaging)

		rec := postForm(svc.HandleRevoke, "/api/v1/mcp-oauth/revoke", url.Values{
			"token":           {initial.AccessToken},
			"token_type_hint": {"access_token"},
			"client_id":       {"client-a"},
		})
		require.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
		assert.Equal(t, "no-cache", rec.Header().Get("Pragma"))
		assert.Contains(t, deps.events(), "mcp_oauth.access_token_revoked")

		// Access token is now revoked.
		_, err := svc.ValidateAccessToken(ctx, initial.AccessToken)
		assert.ErrorIs(t, err, mcpoauth.ErrInvalidToken)

		// Refresh token still works because only the access token was revoked.
		recRefresh := postForm(svc.HandleToken, "/api/v1/mcp-oauth/token", url.Values{
			"grant_type":    {"refresh_token"},
			"refresh_token": {initial.RefreshToken},
			"client_id":     {"client-a"},
		})
		assert.Equal(t, http.StatusOK, recRefresh.Code)
	})

	t.Run("revoke refresh token revokes entire grant family", func(t *testing.T) {
		svc, deps, _, _, initial := setupOAuthTestFixture(t, mcpoauth.ScopeMessaging)

		rec := postForm(svc.HandleRevoke, "/api/v1/mcp-oauth/revoke", url.Values{
			"token":           {initial.RefreshToken},
			"token_type_hint": {"refresh_token"},
			"client_id":       {"client-a"},
		})
		require.Equal(t, http.StatusOK, rec.Code)
		assert.Contains(t, deps.events(), "mcp_oauth.grant_revoked_by_refresh_token")

		// Access token and refresh token must both be revoked.
		_, err := svc.ValidateAccessToken(ctx, initial.AccessToken)
		assert.ErrorIs(t, err, mcpoauth.ErrInvalidToken)

		recRefresh := postForm(svc.HandleToken, "/api/v1/mcp-oauth/token", url.Values{
			"grant_type":    {"refresh_token"},
			"refresh_token": {initial.RefreshToken},
			"client_id":     {"client-a"},
		})
		assert.Equal(t, http.StatusBadRequest, recRefresh.Code)
	})

	t.Run("unknown token returns 200 OK without oracle", func(t *testing.T) {
		svc, _, _, _, _ := setupOAuthTestFixture(t, mcpoauth.ScopeMessaging)
		rec := postForm(svc.HandleRevoke, "/api/v1/mcp-oauth/revoke", url.Values{
			"token":     {"scion_oat_nonexistent"},
			"client_id": {"client-a"},
		})
		assert.Equal(t, http.StatusOK, rec.Code)
	})

	t.Run("wrong client_id returns 200 OK without revoking token", func(t *testing.T) {
		svc, _, _, _, initial := setupOAuthTestFixture(t, mcpoauth.ScopeMessaging)

		// Attempt to revoke access token using client-b.
		recAT := postForm(svc.HandleRevoke, "/api/v1/mcp-oauth/revoke", url.Values{
			"token":     {initial.AccessToken},
			"client_id": {"client-b"},
		})
		require.Equal(t, http.StatusOK, recAT.Code)
		_, err := svc.ValidateAccessToken(ctx, initial.AccessToken)
		require.NoError(t, err, "wrong client_id must not revoke access token")

		// Attempt to revoke refresh token using client-b.
		recRT := postForm(svc.HandleRevoke, "/api/v1/mcp-oauth/revoke", url.Values{
			"token":     {initial.RefreshToken},
			"client_id": {"client-b"},
		})
		require.Equal(t, http.StatusOK, recRT.Code)
		recRefresh := postForm(svc.HandleToken, "/api/v1/mcp-oauth/token", url.Values{
			"grant_type":    {"refresh_token"},
			"refresh_token": {initial.RefreshToken},
			"client_id":     {"client-a"},
		})
		assert.Equal(t, http.StatusOK, recRefresh.Code, "wrong client_id must not revoke refresh token")
	})

	t.Run("experiment disabled returns 404", func(t *testing.T) {
		svc, deps, _, _, initial := setupOAuthTestFixture(t, mcpoauth.ScopeMessaging)
		deps.mu.Lock()
		deps.exps[experiments.MCPOAuth] = false
		deps.mu.Unlock()
		rec := postForm(svc.HandleRevoke, "/api/v1/mcp-oauth/revoke", url.Values{
			"token":     {initial.AccessToken},
			"client_id": {"client-a"},
		})
		assert.Equal(t, http.StatusNotFound, rec.Code)
	})
}

type faultInjectingOAuthStore struct {
	store.Store
	revokeAccessErr error
	revokeFamilyErr error
	forceCASLoss    bool
}

func (f *faultInjectingOAuthStore) RevokeMCPOAuthAccessToken(ctx context.Context, id string) error {
	if f.revokeAccessErr != nil {
		return f.revokeAccessErr
	}
	return f.Store.RevokeMCPOAuthAccessToken(ctx, id)
}

func (f *faultInjectingOAuthStore) RevokeMCPOAuthGrantFamily(ctx context.Context, grantID string, now time.Time) error {
	if f.revokeFamilyErr != nil {
		return f.revokeFamilyErr
	}
	return f.Store.RevokeMCPOAuthGrantFamily(ctx, grantID, now)
}

func (f *faultInjectingOAuthStore) RotateMCPOAuthRefreshToken(ctx context.Context, oldID string, now time.Time, newRT *store.MCPOAuthRefreshToken, newAT *store.MCPOAuthAccessToken) (bool, error) {
	if f.forceCASLoss {
		return false, nil
	}
	return f.Store.RotateMCPOAuthRefreshToken(ctx, oldID, now, newRT, newAT)
}

func TestRevocationStoreErrors_FailClosedWith503(t *testing.T) {
	dbErr := errors.New("transient database failure")

	t.Run("revoke access token store error returns 503 and emits no revoked audit", func(t *testing.T) {
		svc, deps, cs, _, initial := setupOAuthTestFixture(t, mcpoauth.ScopeMessaging)
		deps.st = &faultInjectingOAuthStore{Store: cs, revokeAccessErr: dbErr}

		rec := postForm(svc.HandleRevoke, "/api/v1/mcp-oauth/revoke", url.Values{
			"token":           {initial.AccessToken},
			"token_type_hint": {"access_token"},
			"client_id":       {"client-a"},
		})
		require.Equal(t, http.StatusServiceUnavailable, rec.Code)
		assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
		assert.Equal(t, "no-cache", rec.Header().Get("Pragma"))
		var errBody map[string]string
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errBody))
		assert.Equal(t, "server_error", errBody["error"])
		assert.NotContains(t, deps.events(), "mcp_oauth.access_token_revoked")

		// Unknown token and foreign client_id still return 200 OK.
		recUnknown := postForm(svc.HandleRevoke, "/api/v1/mcp-oauth/revoke", url.Values{
			"token":     {"scion_oat_unknown"},
			"client_id": {"client-a"},
		})
		assert.Equal(t, http.StatusOK, recUnknown.Code)

		recForeign := postForm(svc.HandleRevoke, "/api/v1/mcp-oauth/revoke", url.Values{
			"token":     {initial.AccessToken},
			"client_id": {"client-b"},
		})
		assert.Equal(t, http.StatusOK, recForeign.Code)
	})

	t.Run("revoke refresh token store error returns 503 and emits no revoked audit", func(t *testing.T) {
		svc, deps, cs, _, initial := setupOAuthTestFixture(t, mcpoauth.ScopeMessaging)
		deps.st = &faultInjectingOAuthStore{Store: cs, revokeFamilyErr: dbErr}

		rec := postForm(svc.HandleRevoke, "/api/v1/mcp-oauth/revoke", url.Values{
			"token":           {initial.RefreshToken},
			"token_type_hint": {"refresh_token"},
			"client_id":       {"client-a"},
		})
		require.Equal(t, http.StatusServiceUnavailable, rec.Code)
		assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
		assert.Equal(t, "no-cache", rec.Header().Get("Pragma"))
		var errBody map[string]string
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errBody))
		assert.Equal(t, "server_error", errBody["error"])
		assert.NotContains(t, deps.events(), "mcp_oauth.grant_revoked_by_refresh_token")

		// Foreign client_id still returns 200 OK.
		recForeign := postForm(svc.HandleRevoke, "/api/v1/mcp-oauth/revoke", url.Values{
			"token":     {initial.RefreshToken},
			"client_id": {"client-b"},
		})
		assert.Equal(t, http.StatusOK, recForeign.Code)
	})

	t.Run("sequential refresh reuse family revocation store error returns 503 and logs revoke_failed", func(t *testing.T) {
		svc, deps, cs, _, initial := setupOAuthTestFixture(t, mcpoauth.ScopeMessaging)

		// First rotate rt1 normally.
		rec1 := postForm(svc.HandleToken, "/api/v1/mcp-oauth/token", url.Values{
			"grant_type":    {"refresh_token"},
			"refresh_token": {initial.RefreshToken},
			"client_id":     {"client-a"},
		})
		require.Equal(t, http.StatusOK, rec1.Code)

		// Inject failure on RevokeMCPOAuthGrantFamily and replay rt1.
		deps.st = &faultInjectingOAuthStore{Store: cs, revokeFamilyErr: dbErr}
		recReuse := postForm(svc.HandleToken, "/api/v1/mcp-oauth/token", url.Values{
			"grant_type":    {"refresh_token"},
			"refresh_token": {initial.RefreshToken},
			"client_id":     {"client-a"},
		})
		require.Equal(t, http.StatusServiceUnavailable, recReuse.Code)
		var errBody map[string]string
		require.NoError(t, json.Unmarshal(recReuse.Body.Bytes(), &errBody))
		assert.Equal(t, "server_error", errBody["error"])

		var found bool
		for _, ev := range deps.records() {
			if ev.eventType == "mcp_oauth.refresh_token_reuse" {
				found = true
				assert.Equal(t, true, ev.details["revoke_failed"])
			}
		}
		assert.True(t, found, "expected mcp_oauth.refresh_token_reuse audit event with revoke_failed=true")
	})

	t.Run("concurrent CAS-loss family revocation store error returns 503 and logs revoke_failed", func(t *testing.T) {
		svc, deps, cs, _, initial := setupOAuthTestFixture(t, mcpoauth.ScopeMessaging)
		deps.st = &faultInjectingOAuthStore{Store: cs, forceCASLoss: true, revokeFamilyErr: dbErr}

		rec := postForm(svc.HandleToken, "/api/v1/mcp-oauth/token", url.Values{
			"grant_type":    {"refresh_token"},
			"refresh_token": {initial.RefreshToken},
			"client_id":     {"client-a"},
		})
		require.Equal(t, http.StatusServiceUnavailable, rec.Code)
		var errBody map[string]string
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errBody))
		assert.Equal(t, "server_error", errBody["error"])

		var found bool
		for _, ev := range deps.records() {
			if ev.eventType == "mcp_oauth.refresh_token_reuse" {
				found = true
				assert.Equal(t, true, ev.details["concurrent"])
				assert.Equal(t, true, ev.details["revoke_failed"])
			}
		}
		assert.True(t, found, "expected mcp_oauth.refresh_token_reuse audit event with concurrent=true and revoke_failed=true")
	})
}
