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
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/mcpoauth"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAuthCode_FailedVerificationBurnsGrant(t *testing.T) {
	const (
		validClientID    = "burn-test-client"
		validRedirectURI = "http://127.0.0.1:49200/callback"
		validResource    = "https://mcp.example.com/mcp"
		validVerifier    = "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	)
	validChallenge := pkceS256(validVerifier)

	cases := []struct {
		name   string
		mutate func(form url.Values)
	}{
		{
			name: "wrong_pkce_verifier",
			mutate: func(form url.Values) {
				form.Set("code_verifier", "zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz")
			},
		},
		{
			name: "mismatched_client_id",
			mutate: func(form url.Values) {
				form.Set("client_id", "wrong-client")
			},
		},
		{
			name: "mismatched_redirect_uri",
			mutate: func(form url.Values) {
				form.Set("redirect_uri", "http://127.0.0.1:49201/callback")
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			client := enttest.NewClient(t)
			cs := entadapter.NewCompositeStore(client)
			userID := uuid.NewString()
			require.NoError(t, cs.CreateUser(ctx, &store.User{
				ID:          userID,
				Email:       "alice@example.com",
				DisplayName: "Alice",
				Role:        "member",
				Status:      "active",
			}))

			deps := &fakeDeps{
				st:           cs,
				exps:         map[string]bool{experiments.MCPServer: true, experiments.MCPOAuth: true},
				mcpPublicURL: validResource,
				mcpPath:      "/mcp",
				webPublicURL: "https://hub.example.com",
				staticClients: []config.MCPOAuthStaticClientConfig{{
					ClientID:     validClientID,
					ClientName:   "Burn Test Client",
					RedirectURIs: []string{"http://127.0.0.1/callback"},
				}},
				activeSession: true,
				caller:        principal.NewAuthenticatedUser(userID, "alice@example.com", "Alice", "member", "session"),
				now:           time.Date(2026, 12, 18, 1, 0, 0, 0, time.UTC),
			}
			svc := mcpoauth.New(deps)

			// Authorize + approve consent to mint a fresh authorization code.
			authURL := "/oauth/authorize?" + url.Values{
				"response_type":         {"code"},
				"client_id":             {validClientID},
				"redirect_uri":          {validRedirectURI},
				"code_challenge":        {validChallenge},
				"code_challenge_method": {"S256"},
				"resource":              {validResource},
				"scope":                 {mcpoauth.ScopeMessaging},
				"state":                 {"st-burn"},
			}.Encode()
			recAuth := httptest.NewRecorder()
			svc.HandleAuthorize(recAuth, httptest.NewRequest(http.MethodGet, authURL, nil))
			require.Equal(t, http.StatusFound, recAuth.Code)
			reqID := strings.TrimPrefix(recAuth.Header().Get("Location"), "/oauth/consent/")

			postConsent := httptest.NewRequest(http.MethodPost, "/api/v1/oauth/consent/"+reqID,
				strings.NewReader(`{"decision":"approve","boundary_kind":"hub"}`))
			postConsent.Header.Set("Content-Type", "application/json")
			recConsent := httptest.NewRecorder()
			svc.HandleConsent(recConsent, postConsent, reqID)
			require.Equal(t, http.StatusOK, recConsent.Code)
			var decision mcpoauth.ConsentDecisionResponse
			require.NoError(t, json.Unmarshal(recConsent.Body.Bytes(), &decision))
			parsedRedirect, err := url.Parse(decision.RedirectURL)
			require.NoError(t, err)
			code := parsedRedirect.Query().Get("code")
			require.NotEmpty(t, code)

			// 1. First exchange with invalid parameter fails and burns the grant.
			badForm := url.Values{
				"grant_type":    {"authorization_code"},
				"code":          {code},
				"client_id":     {validClientID},
				"redirect_uri":  {validRedirectURI},
				"code_verifier": {validVerifier},
				"resource":      {validResource},
			}
			tc.mutate(badForm)
			recBad := postForm(svc.HandleToken, "/api/v1/mcp-oauth/token", badForm)
			require.Equal(t, http.StatusBadRequest, recBad.Code)
			var errResp map[string]string
			require.NoError(t, json.Unmarshal(recBad.Body.Bytes(), &errResp))
			assert.Equal(t, "invalid_grant", errResp["error"])

			assert.Contains(t, deps.auditEvents, "mcp_oauth.auth_code_verification_failed")

			// 2. Subsequent exchange with the exact VALID parameters must ALSO fail (grant was burned).
			goodForm := url.Values{
				"grant_type":    {"authorization_code"},
				"code":          {code},
				"client_id":     {validClientID},
				"redirect_uri":  {validRedirectURI},
				"code_verifier": {validVerifier},
				"resource":      {validResource},
			}
			recRetry := postForm(svc.HandleToken, "/api/v1/mcp-oauth/token", goodForm)
			require.Equal(t, http.StatusBadRequest, recRetry.Code)
			assert.NotContains(t, recRetry.Body.String(), store.MCPOAuthAccessTokenPrefix)
			var retryErr map[string]string
			require.NoError(t, json.Unmarshal(recRetry.Body.Bytes(), &retryErr))
			assert.Equal(t, "invalid_grant", retryErr["error"])
		})
	}
}

func TestAuthorize_RateLimiting(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)

	deps := &fakeDeps{
		st:           cs,
		exps:         map[string]bool{experiments.MCPServer: true, experiments.MCPOAuth: true},
		mcpPublicURL: "https://mcp.example.com/mcp",
		mcpPath:      "/mcp",
		webPublicURL: "https://hub.example.com",
		staticClients: []config.MCPOAuthStaticClientConfig{{
			ClientID:     "rate-client",
			ClientName:   "Rate Client",
			RedirectURIs: []string{"https://app.example.com/cb"},
		}},
		now: time.Date(2026, 12, 18, 1, 0, 0, 0, time.UTC),
	}
	svc := mcpoauth.NewWithRuntime(deps, mcpoauth.NewRuntime(
		mcpoauth.WithAuthorizeRateLimit(10, 2, 100),
	))

	authPath := "/oauth/authorize?" + url.Values{
		"response_type":         {"code"},
		"client_id":             {"rate-client"},
		"redirect_uri":          {"https://app.example.com/cb"},
		"code_challenge":        {pkceS256("dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk")},
		"code_challenge_method": {"S256"},
		"resource":              {"https://mcp.example.com/mcp"},
		"scope":                 {mcpoauth.ScopeMessaging},
	}.Encode()

	doAuth := func(remoteAddr string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, authPath, nil)
		req.RemoteAddr = remoteAddr
		rec := httptest.NewRecorder()
		svc.HandleAuthorize(rec, req)
		return rec
	}

	// First 2 requests from 203.0.113.10 succeed.
	require.Equal(t, http.StatusFound, doAuth("203.0.113.10:12345").Code)
	require.Equal(t, http.StatusFound, doAuth("203.0.113.10:12346").Code)

	countBefore, err := client.MCPOAuthAuthRequest.Query().Count(ctx)
	require.NoError(t, err)
	require.Equal(t, 2, countBefore)

	// 3rd request from same IPv4 is rate-limited with 429 + Retry-After and creates no DB row.
	recLimited := doAuth("203.0.113.10:12347")
	require.Equal(t, http.StatusTooManyRequests, recLimited.Code)
	assert.NotEmpty(t, recLimited.Header().Get("Retry-After"))
	assert.Equal(t, "no-store", recLimited.Header().Get("Cache-Control"))
	assert.Equal(t, "no-cache", recLimited.Header().Get("Pragma"))
	assert.Empty(t, recLimited.Header().Get("Location"))

	countAfter, err := client.MCPOAuthAuthRequest.Query().Count(ctx)
	require.NoError(t, err)
	assert.Equal(t, 2, countAfter, "rate-limited /oauth/authorize must not persist auth request rows")

	// A different IPv4 address gets its own bucket and succeeds.
	require.Equal(t, http.StatusFound, doAuth("203.0.113.11:50000").Code)

	// Advancing the clock refills the original bucket.
	deps.now = deps.now.Add(10 * time.Second)
	require.Equal(t, http.StatusFound, doAuth("203.0.113.10:12348").Code)
}

func TestRateLimiter_IPv6Prefix64Keying(t *testing.T) {
	t.Run("DCR shares bucket across same IPv6 /64", func(t *testing.T) {
		svc, _, _ := newDCRTestHarness(t, mcpoauth.WithDCRRateLimit(10, 2, 100))
		payload := []byte(`{"client_name":"IPv6 Client","redirect_uris":["https://app.example.com/cb"]}`)

		// Two distinct hosts in 2001:db8:abcd:1::/64 consume the shared burst of 2.
		require.Equal(t, http.StatusCreated, postDCR(svc, "[2001:db8:abcd:1::1]", "application/json", payload).Code)
		require.Equal(t, http.StatusCreated, postDCR(svc, "[2001:db8:abcd:1::2]", "application/json", payload).Code)

		// Third host in the same /64 is rate-limited.
		rec := postDCR(svc, "[2001:db8:abcd:1::dead:beef]", "application/json", payload)
		require.Equal(t, http.StatusTooManyRequests, rec.Code)
		assert.NotEmpty(t, rec.Header().Get("Retry-After"))

		// A host in a different /64 gets its own bucket.
		require.Equal(t, http.StatusCreated, postDCR(svc, "[2001:db8:abcd:2::1]", "application/json", payload).Code)

		// IPv4-mapped IPv6 shares bucket with its IPv4 address; a distinct IPv4 gets its own bucket.
		require.Equal(t, http.StatusCreated, postDCR(svc, "203.0.113.50", "application/json", payload).Code)
		require.Equal(t, http.StatusCreated, postDCR(svc, "[::ffff:203.0.113.50]", "application/json", payload).Code)
		require.Equal(t, http.StatusTooManyRequests, postDCR(svc, "203.0.113.50", "application/json", payload).Code)
		require.Equal(t, http.StatusCreated, postDCR(svc, "203.0.113.51", "application/json", payload).Code)
	})

	t.Run("authorize shares bucket across same IPv6 /64", func(t *testing.T) {
		client := enttest.NewClient(t)
		cs := entadapter.NewCompositeStore(client)
		deps := &fakeDeps{
			st:           cs,
			exps:         map[string]bool{experiments.MCPServer: true, experiments.MCPOAuth: true},
			mcpPublicURL: "https://mcp.example.com/mcp",
			mcpPath:      "/mcp",
			webPublicURL: "https://hub.example.com",
			staticClients: []config.MCPOAuthStaticClientConfig{{
				ClientID:     "ipv6-auth-client",
				ClientName:   "IPv6 Auth Client",
				RedirectURIs: []string{"https://app.example.com/cb"},
			}},
			now: time.Date(2026, 12, 18, 1, 0, 0, 0, time.UTC),
		}
		svc := mcpoauth.NewWithRuntime(deps, mcpoauth.NewRuntime(
			mcpoauth.WithAuthorizeRateLimit(10, 2, 100),
		))
		authPath := "/oauth/authorize?" + url.Values{
			"response_type":         {"code"},
			"client_id":             {"ipv6-auth-client"},
			"redirect_uri":          {"https://app.example.com/cb"},
			"code_challenge":        {pkceS256("dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk")},
			"code_challenge_method": {"S256"},
			"resource":              {"https://mcp.example.com/mcp"},
		}.Encode()

		doAuth := func(remoteAddr string) *httptest.ResponseRecorder {
			req := httptest.NewRequest(http.MethodGet, authPath, nil)
			req.RemoteAddr = remoteAddr
			rec := httptest.NewRecorder()
			svc.HandleAuthorize(rec, req)
			return rec
		}

		require.Equal(t, http.StatusFound, doAuth("[2001:db8:cafe:1::10]:40001").Code)
		require.Equal(t, http.StatusFound, doAuth("[2001:db8:cafe:1::20]:40002").Code)
		recLimited := doAuth("[2001:db8:cafe:1::30]:40003")
		require.Equal(t, http.StatusTooManyRequests, recLimited.Code)
		assert.NotEmpty(t, recLimited.Header().Get("Retry-After"))
		// Different /64 succeeds.
		require.Equal(t, http.StatusFound, doAuth("[2001:db8:cafe:2::10]:40004").Code)
	})
}

func TestCIMD_ClientNameCapAndSanitization(t *testing.T) {
	cases := []struct {
		name      string
		clientID  string
		rawName   string
		checkName func(t *testing.T, got string)
	}{
		{
			name:     "strips control and bidi characters and collapses newlines",
			clientID: "https://clean.example.com/oauth/client.json",
			rawName:  "  Evil\x00\x1b[31m\u202eApp\u2066\nLine2\x7f  ",
			checkName: func(t *testing.T, got string) {
				assert.Equal(t, "Evil[31mApp Line2", got)
				assert.NotContains(t, got, "\x00")
				assert.NotContains(t, got, "\x1b")
				assert.NotContains(t, got, "\u202e")
				assert.NotContains(t, got, "\u2066")
				assert.NotContains(t, got, "\n")
			},
		},
		{
			name:     "caps multi-byte client_name at 200 runes",
			clientID: "https://long.example.com/oauth/client.json",
			rawName:  strings.Repeat("α", 250),
			checkName: func(t *testing.T, got string) {
				assert.Equal(t, 200, utf8.RuneCountInString(got))
				assert.Equal(t, strings.Repeat("α", 200), got)
			},
		},
		{
			name:     "control-only client_name falls back to client_id",
			clientID: "https://fallback.example.com/oauth/client.json",
			rawName:  "\x00\x07\u202e\u2066\r\n",
			checkName: func(t *testing.T, got string) {
				assert.Equal(t, "https://fallback.example.com/oauth/client.json", got)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			docBytes, err := json.Marshal(map[string]any{
				"client_id":                  tc.clientID,
				"client_name":                tc.rawName,
				"redirect_uris":              []string{"https://app.example.com/cb"},
				"token_endpoint_auth_method": "none",
			})
			require.NoError(t, err)

			rt := mcpoauth.NewRuntime(mcpoauth.WithCIMDTransport(roundTripFunc(func(_ *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(bytes.NewReader(docBytes)),
				}, nil
			})))
			deps := &fakeDeps{
				exps: map[string]bool{experiments.MCPServer: true, experiments.MCPOAuth: true},
				now:  time.Date(2026, 12, 18, 1, 0, 0, 0, time.UTC),
			}
			svc := mcpoauth.NewWithRuntime(deps, rt)

			resolved, ok := svc.ResolveClient(context.Background(), tc.clientID)
			require.True(t, ok)
			tc.checkName(t, resolved.ClientName)
		})
	}
}

type tokenFaultStore struct {
	store.Store
	getAuthCodeErr     error
	getRefreshTokenErr error
	getGrantErr        error
	getUserErr         error
	consumeCodeErr     error
	forceCodeCASLoss   bool
	rotateRefreshErr   error
	revokeFamilyErr    error
}

func (f *tokenFaultStore) GetMCPOAuthAuthCodeByHash(ctx context.Context, codeHash string) (*store.MCPOAuthAuthCode, error) {
	if f.getAuthCodeErr != nil {
		return nil, f.getAuthCodeErr
	}
	return f.Store.GetMCPOAuthAuthCodeByHash(ctx, codeHash)
}

func (f *tokenFaultStore) GetMCPOAuthRefreshTokenByHash(ctx context.Context, tokenHash string) (*store.MCPOAuthRefreshToken, error) {
	if f.getRefreshTokenErr != nil {
		return nil, f.getRefreshTokenErr
	}
	return f.Store.GetMCPOAuthRefreshTokenByHash(ctx, tokenHash)
}

func (f *tokenFaultStore) GetMCPOAuthGrant(ctx context.Context, id string) (*store.MCPOAuthGrant, error) {
	if f.getGrantErr != nil {
		return nil, f.getGrantErr
	}
	return f.Store.GetMCPOAuthGrant(ctx, id)
}

func (f *tokenFaultStore) GetUser(ctx context.Context, id string) (*store.User, error) {
	if f.getUserErr != nil {
		return nil, f.getUserErr
	}
	return f.Store.GetUser(ctx, id)
}

func (f *tokenFaultStore) ConsumeMCPOAuthAuthCodeAndMintTokens(ctx context.Context, codeID string, now time.Time, accessToken *store.MCPOAuthAccessToken, refreshToken *store.MCPOAuthRefreshToken) (bool, error) {
	if f.consumeCodeErr != nil {
		return false, f.consumeCodeErr
	}
	if f.forceCodeCASLoss {
		return false, nil
	}
	return f.Store.ConsumeMCPOAuthAuthCodeAndMintTokens(ctx, codeID, now, accessToken, refreshToken)
}

func (f *tokenFaultStore) RotateMCPOAuthRefreshToken(ctx context.Context, oldID string, now time.Time, newRT *store.MCPOAuthRefreshToken, newAT *store.MCPOAuthAccessToken) (bool, error) {
	if f.rotateRefreshErr != nil {
		return false, f.rotateRefreshErr
	}
	return f.Store.RotateMCPOAuthRefreshToken(ctx, oldID, now, newRT, newAT)
}

func (f *tokenFaultStore) RevokeMCPOAuthGrantFamily(ctx context.Context, grantID string, now time.Time) error {
	if f.revokeFamilyErr != nil {
		return f.revokeFamilyErr
	}
	return f.Store.RevokeMCPOAuthGrantFamily(ctx, grantID, now)
}

func TestTokenEndpoint_TransientStoreErrorsReturn503(t *testing.T) {
	dbErr := errors.New("transient database connection reset")
	const (
		validClientID    = "fault-client"
		validRedirectURI = "http://127.0.0.1:49300/callback"
		validResource    = "https://mcp.example.com/mcp"
		validVerifier    = "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	)

	mintCodeFixture := func(t *testing.T) (*mcpoauth.Service, *fakeDeps, store.Store, string) {
		t.Helper()
		ctx := context.Background()
		client := enttest.NewClient(t)
		cs := entadapter.NewCompositeStore(client)
		userID := uuid.NewString()
		require.NoError(t, cs.CreateUser(ctx, &store.User{
			ID:          userID,
			Email:       "fault@example.com",
			DisplayName: "Fault User",
			Role:        "member",
			Status:      "active",
		}))
		deps := &fakeDeps{
			st:           cs,
			exps:         map[string]bool{experiments.MCPServer: true, experiments.MCPOAuth: true},
			mcpPublicURL: validResource,
			mcpPath:      "/mcp",
			webPublicURL: "https://hub.example.com",
			staticClients: []config.MCPOAuthStaticClientConfig{{
				ClientID:     validClientID,
				ClientName:   "Fault Client",
				RedirectURIs: []string{"http://127.0.0.1/callback"},
			}},
			activeSession: true,
			caller:        principal.NewAuthenticatedUser(userID, "fault@example.com", "Fault User", "member", "session"),
			now:           time.Date(2026, 12, 18, 2, 0, 0, 0, time.UTC),
		}
		svc := mcpoauth.New(deps)

		authURL := "/oauth/authorize?" + url.Values{
			"response_type":         {"code"},
			"client_id":             {validClientID},
			"redirect_uri":          {validRedirectURI},
			"code_challenge":        {pkceS256(validVerifier)},
			"code_challenge_method": {"S256"},
			"resource":              {validResource},
			"scope":                 {mcpoauth.ScopeMessaging},
		}.Encode()
		recAuth := httptest.NewRecorder()
		svc.HandleAuthorize(recAuth, httptest.NewRequest(http.MethodGet, authURL, nil))
		require.Equal(t, http.StatusFound, recAuth.Code)
		reqID := strings.TrimPrefix(recAuth.Header().Get("Location"), "/oauth/consent/")

		postConsent := httptest.NewRequest(http.MethodPost, "/api/v1/oauth/consent/"+reqID,
			strings.NewReader(`{"decision":"approve","boundary_kind":"hub"}`))
		postConsent.Header.Set("Content-Type", "application/json")
		recConsent := httptest.NewRecorder()
		svc.HandleConsent(recConsent, postConsent, reqID)
		require.Equal(t, http.StatusOK, recConsent.Code)
		var decision mcpoauth.ConsentDecisionResponse
		require.NoError(t, json.Unmarshal(recConsent.Body.Bytes(), &decision))
		parsed, err := url.Parse(decision.RedirectURL)
		require.NoError(t, err)
		code := parsed.Query().Get("code")
		require.NotEmpty(t, code)
		return svc, deps, cs, code
	}

	assert503ServerError := func(t *testing.T, rec *httptest.ResponseRecorder) {
		t.Helper()
		require.Equal(t, http.StatusServiceUnavailable, rec.Code)
		assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
		assert.Equal(t, "no-cache", rec.Header().Get("Pragma"))
		var body map[string]string
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
		assert.Equal(t, "server_error", body["error"])
	}

	// Authorization code grant transient store errors:
	authCodeCases := []struct {
		name  string
		fault func(cs store.Store) store.Store
	}{
		{"GetMCPOAuthAuthCodeByHash", func(cs store.Store) store.Store { return &tokenFaultStore{Store: cs, getAuthCodeErr: dbErr} }},
		{"GetMCPOAuthGrant", func(cs store.Store) store.Store { return &tokenFaultStore{Store: cs, getGrantErr: dbErr} }},
		{"GetUser", func(cs store.Store) store.Store { return &tokenFaultStore{Store: cs, getUserErr: dbErr} }},
		{"ConsumeMCPOAuthAuthCodeAndMintTokens", func(cs store.Store) store.Store { return &tokenFaultStore{Store: cs, consumeCodeErr: dbErr} }},
		{"ConcurrentReplay_RevokeFamily", func(cs store.Store) store.Store {
			return &tokenFaultStore{Store: cs, forceCodeCASLoss: true, revokeFamilyErr: dbErr}
		}},
	}
	for _, tc := range authCodeCases {
		t.Run("auth_code/"+tc.name, func(t *testing.T) {
			svc, deps, cs, code := mintCodeFixture(t)
			deps.st = tc.fault(cs)

			rec := postForm(svc.HandleToken, "/api/v1/mcp-oauth/token", url.Values{
				"grant_type":    {"authorization_code"},
				"code":          {code},
				"client_id":     {validClientID},
				"redirect_uri":  {validRedirectURI},
				"code_verifier": {validVerifier},
				"resource":      {validResource},
			})
			assert503ServerError(t, rec)
		})
	}

	t.Run("auth_code/SequentialReplay_RevokeFamily", func(t *testing.T) {
		svc, deps, cs, code := mintCodeFixture(t)
		form := url.Values{
			"grant_type":    {"authorization_code"},
			"code":          {code},
			"client_id":     {validClientID},
			"redirect_uri":  {validRedirectURI},
			"code_verifier": {validVerifier},
			"resource":      {validResource},
		}
		require.Equal(t, http.StatusOK, postForm(svc.HandleToken, "/api/v1/mcp-oauth/token", form).Code)

		deps.st = &tokenFaultStore{Store: cs, revokeFamilyErr: dbErr}
		recReplay := postForm(svc.HandleToken, "/api/v1/mcp-oauth/token", form)
		assert503ServerError(t, recReplay)
		assert.Contains(t, deps.auditEvents, "mcp_oauth.auth_code_replay")
	})

	t.Run("auth_code/PKCEFailure_RevokeFamily", func(t *testing.T) {
		svc, deps, cs, code := mintCodeFixture(t)
		deps.st = &tokenFaultStore{Store: cs, revokeFamilyErr: dbErr}
		rec := postForm(svc.HandleToken, "/api/v1/mcp-oauth/token", url.Values{
			"grant_type":    {"authorization_code"},
			"code":          {code},
			"client_id":     {validClientID},
			"redirect_uri":  {validRedirectURI},
			"code_verifier": {"zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz"},
			"resource":      {validResource},
		})
		assert503ServerError(t, rec)
	})

	// Refresh token grant transient store errors:
	refreshCases := []struct {
		name  string
		fault func(cs store.Store) store.Store
	}{
		{"GetMCPOAuthRefreshTokenByHash", func(cs store.Store) store.Store { return &tokenFaultStore{Store: cs, getRefreshTokenErr: dbErr} }},
		{"GetMCPOAuthGrant", func(cs store.Store) store.Store { return &tokenFaultStore{Store: cs, getGrantErr: dbErr} }},
		{"GetUser", func(cs store.Store) store.Store { return &tokenFaultStore{Store: cs, getUserErr: dbErr} }},
		{"RotateMCPOAuthRefreshToken", func(cs store.Store) store.Store { return &tokenFaultStore{Store: cs, rotateRefreshErr: dbErr} }},
	}
	for _, tc := range refreshCases {
		t.Run("refresh_token/"+tc.name, func(t *testing.T) {
			svc, deps, cs, _, initial := setupOAuthTestFixture(t, mcpoauth.ScopeMessaging)
			deps.st = tc.fault(cs)

			rec := postForm(svc.HandleToken, "/api/v1/mcp-oauth/token", url.Values{
				"grant_type":    {"refresh_token"},
				"refresh_token": {initial.RefreshToken},
				"client_id":     {"client-a"},
			})
			assert503ServerError(t, rec)
		})
	}
}

func TestConsentCSRF_SchemeEnforcement(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)
	userID := uuid.NewString()
	require.NoError(t, cs.CreateUser(ctx, &store.User{
		ID:          userID,
		Email:       "csrf@example.com",
		DisplayName: "CSRF User",
		Role:        "member",
		Status:      "active",
	}))
	now := time.Date(2026, 12, 18, 2, 0, 0, 0, time.UTC)
	deps := &fakeDeps{
		st:           cs,
		exps:         map[string]bool{experiments.MCPServer: true, experiments.MCPOAuth: true},
		mcpPublicURL: "https://mcp.example.com/mcp",
		mcpPath:      "/mcp",
		webPublicURL: "https://hub.example.com",
		staticClients: []config.MCPOAuthStaticClientConfig{{
			ClientID:     "client-a",
			ClientName:   "Client A",
			RedirectURIs: []string{"https://app.example.com/cb"},
		}},
		activeSession: true,
		caller:        principal.NewAuthenticatedUser(userID, "csrf@example.com", "CSRF User", "member", "session"),
		now:           now,
	}
	svc := mcpoauth.New(deps)

	makePendingReq := func(t *testing.T) string {
		t.Helper()
		id := uuid.NewString()
		require.NoError(t, cs.CreateMCPOAuthAuthRequest(ctx, &store.MCPOAuthAuthRequest{
			ID:            id,
			ClientID:      "client-a",
			ClientName:    "Client A",
			ClientKind:    store.MCPOAuthClientKindStatic,
			RedirectURI:   "https://app.example.com/cb",
			CodeChallenge: pkceS256("dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"),
			Resource:      "https://mcp.example.com/mcp",
			Scopes:        []string{mcpoauth.ScopeMessaging},
			ExpiresAt:     now.Add(10 * time.Minute),
			CreatedAt:     now,
		}))
		return id
	}

	t.Run("http origin rejected against TLS https request on same-site", func(t *testing.T) {
		reqID := makePendingReq(t)
		req := httptest.NewRequest(http.MethodPost, "https://hub.example.com/api/v1/oauth/consent/"+reqID,
			strings.NewReader(`{"decision":"approve","boundary_kind":"hub"}`))
		req.Host = "hub.example.com"
		req.TLS = &tls.ConnectionState{}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Sec-Fetch-Site", "same-site")
		req.Header.Set("Origin", "http://hub.example.com")

		rec := httptest.NewRecorder()
		svc.HandleConsent(rec, req, reqID)
		assert.Equal(t, http.StatusForbidden, rec.Code)
	})

	t.Run("http origin rejected against X-Forwarded-Proto https request", func(t *testing.T) {
		reqID := makePendingReq(t)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/oauth/consent/"+reqID,
			strings.NewReader(`{"decision":"approve","boundary_kind":"hub"}`))
		req.Host = "hub.example.com"
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Forwarded-Proto", "https")
		req.Header.Set("Sec-Fetch-Site", "same-site")
		req.Header.Set("Origin", "http://hub.example.com:80")

		rec := httptest.NewRecorder()
		svc.HandleConsent(rec, req, reqID)
		assert.Equal(t, http.StatusForbidden, rec.Code)
	})

	t.Run("https origin accepted against TLS https request", func(t *testing.T) {
		reqID := makePendingReq(t)
		req := httptest.NewRequest(http.MethodPost, "https://hub.example.com/api/v1/oauth/consent/"+reqID,
			strings.NewReader(`{"decision":"approve","boundary_kind":"hub"}`))
		req.Host = "hub.example.com"
		req.TLS = &tls.ConnectionState{}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		req.Header.Set("Origin", "https://hub.example.com")

		rec := httptest.NewRecorder()
		svc.HandleConsent(rec, req, reqID)
		assert.Equal(t, http.StatusOK, rec.Code)
	})
}
