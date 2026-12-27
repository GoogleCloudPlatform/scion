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
	"log/slog"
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
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type capturedLogBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *capturedLogBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *capturedLogBuf) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Reset()
}

func (b *capturedLogBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *capturedLogBuf) Records(t *testing.T) []map[string]any {
	t.Helper()
	raw := strings.TrimSpace(b.String())
	if raw == "" {
		return nil
	}
	lines := strings.Split(raw, "\n")
	out := make([]map[string]any, 0, len(lines))
	for _, line := range lines {
		var rec map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &rec), "invalid JSON log line: %s", line)
		out = append(out, rec)
	}
	return out
}

func newRefusalTestEnv(t *testing.T) (*mcpoauth.Service, *fakeDeps, *capturedLogBuf, *store.User) {
	t.Helper()
	client := enttest.NewClient(t)
	st := entadapter.NewCompositeStore(client)
	now := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)

	user := &store.User{
		ID:          uuid.NewString(),
		Email:       "alice@example.com",
		DisplayName: "Alice",
		Role:        "member",
		Status:      "active",
		Created:     now,
	}
	require.NoError(t, st.CreateUser(context.Background(), user))

	deps := &fakeDeps{
		st: st,
		exps: map[string]bool{
			experiments.MCPServer:     true,
			experiments.MCPOAuth:      true,
			experiments.ArtifactsApps: true,
		},
		mcpPublicURL: "https://mcp.example.com/mcp",
		mcpPath:      "/mcp",
		webPublicURL: "https://hub.example.com",
		staticClients: []config.MCPOAuthStaticClientConfig{
			{
				ClientID:     "client-alpha",
				ClientName:   "Client Alpha",
				RedirectURIs: []string{"https://client.example.com/callback"},
			},
		},
		activeSession: true,
		caller:        principal.NewAuthenticatedUser(user.ID, user.Email, user.DisplayName, user.Role, "web"),
		canAccessProj: true,
		now:           now,
	}

	logBuf := &capturedLogBuf{}
	logger := slog.New(slog.NewJSONHandler(logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	svc := mcpoauth.NewWithRuntime(deps, mcpoauth.NewRuntime(mcpoauth.WithLogger(logger)))
	return svc, deps, logBuf, user
}

func createAuthReqViaAuthorize(t *testing.T, svc *mcpoauth.Service, scope, verifier, state string) string {
	t.Helper()
	q := url.Values{
		"client_id":             {"client-alpha"},
		"redirect_uri":          {"https://client.example.com/callback"},
		"response_type":         {"code"},
		"code_challenge_method": {"S256"},
		"code_challenge":        {pkceS256(verifier)},
		"resource":              {"https://mcp.example.com/mcp"},
		"state":                 {state},
	}
	if scope != "" {
		q.Set("scope", scope)
	}
	req := httptest.NewRequest(http.MethodGet, "https://hub.example.com/oauth/authorize?"+q.Encode(), nil)
	rec := httptest.NewRecorder()
	svc.HandleAuthorize(rec, req)
	require.Equal(t, http.StatusFound, rec.Code)
	loc := rec.Header().Get("Location")
	require.True(t, strings.HasPrefix(loc, "/oauth/consent/"), "unexpected location: %s", loc)
	return strings.TrimPrefix(loc, "/oauth/consent/")
}

func TestConsentRefusalLogs(t *testing.T) {
	const (
		secretVerifier = "verifier-secret-0123456789abcdefghijklmnopqrstuvwxyz"
		secretState    = "consent-state-secret-887766"
	)

	t.Run("cross-site, content-type, invalid body, invalid decision, caller auth, not found", func(t *testing.T) {
		svc, deps, logBuf, _ := newRefusalTestEnv(t)

		check := func(name string, req *http.Request, reqID string, wantStatus int, wantErr string, wantReason mcpoauth.RefusalReason) {
			t.Helper()
			logBuf.Reset()
			rec := httptest.NewRecorder()
			svc.HandleConsent(rec, req, reqID)
			require.Equal(t, wantStatus, rec.Code, name)
			recs := logBuf.Records(t)
			require.Len(t, recs, 1, "%s: expected exactly one refusal log", name)
			assert.Equal(t, string(mcpoauth.RefusalEndpointConsent), recs[0][mcpoauth.AttrRefusalEndpoint], name)
			assert.Equal(t, wantErr, recs[0][mcpoauth.AttrRefusalOAuthError], name)
			assert.Equal(t, string(wantReason), recs[0][mcpoauth.AttrRefusalReason], name)
			assert.Equal(t, float64(wantStatus), recs[0][mcpoauth.AttrRefusalHTTPStatus], name)
		}

		// Cross-site POST
		req := httptest.NewRequest(http.MethodPost, "https://hub.example.com/api/v1/oauth/consent/req-1", strings.NewReader(`{"decision":"approve"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Sec-Fetch-Site", "cross-site")
		check("cross_site", req, "req-1", http.StatusForbidden, "access_denied", mcpoauth.RefusalReasonCrossSiteRequest)

		// Invalid content type
		req = httptest.NewRequest(http.MethodPost, "https://hub.example.com/api/v1/oauth/consent/req-1", strings.NewReader(`decision=approve`))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		check("content_type", req, "req-1", http.StatusUnsupportedMediaType, "invalid_request", mcpoauth.RefusalReasonInvalidContentType)

		// Caller unauthenticated on GET
		deps.callerErr = mcpoauth.ErrCallerUnauthenticated
		req = httptest.NewRequest(http.MethodGet, "https://hub.example.com/api/v1/oauth/consent/req-1", nil)
		check("unauthenticated", req, "req-1", http.StatusUnauthorized, "unauthorized", mcpoauth.RefusalReasonCallerUnauthenticated)

		// Caller forbidden on GET
		deps.callerErr = mcpoauth.ErrCallerForbidden
		req = httptest.NewRequest(http.MethodGet, "https://hub.example.com/api/v1/oauth/consent/req-1", nil)
		check("forbidden", req, "req-1", http.StatusForbidden, "access_denied", mcpoauth.RefusalReasonCallerForbidden)
		deps.callerErr = nil

		// Invalid JSON body
		req = httptest.NewRequest(http.MethodPost, "https://hub.example.com/api/v1/oauth/consent/req-1", strings.NewReader(`{not-json`))
		req.Header.Set("Content-Type", "application/json")
		check("invalid_body", req, "req-1", http.StatusBadRequest, "invalid_request", mcpoauth.RefusalReasonInvalidBody)

		// Invalid decision
		req = httptest.NewRequest(http.MethodPost, "https://hub.example.com/api/v1/oauth/consent/req-1", strings.NewReader(`{"decision":"maybe"}`))
		req.Header.Set("Content-Type", "application/json")
		check("invalid_decision", req, "req-1", http.StatusBadRequest, "invalid_request", mcpoauth.RefusalReasonInvalidDecision)

		// Auth request not found
		req = httptest.NewRequest(http.MethodGet, "https://hub.example.com/api/v1/oauth/consent/"+uuid.NewString(), nil)
		check("not_found", req, uuid.NewString(), http.StatusNotFound, "not_found", mcpoauth.RefusalReasonAuthRequestNotFound)
	})

	t.Run("user deny, expired, scope escalation, feature disabled, project denied", func(t *testing.T) {
		svc, deps, logBuf, _ := newRefusalTestEnv(t)

		// User denies consent
		reqID := createAuthReqViaAuthorize(t, svc, mcpoauth.ScopeMessagingRead, secretVerifier, secretState)
		logBuf.Reset()
		req := httptest.NewRequest(http.MethodPost, "https://hub.example.com/api/v1/oauth/consent/"+reqID, strings.NewReader(`{"decision":"deny"}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		svc.HandleConsent(rec, req, reqID)
		require.Equal(t, http.StatusOK, rec.Code)
		recs := logBuf.Records(t)
		require.Len(t, recs, 1)
		assert.Equal(t, "access_denied", recs[0][mcpoauth.AttrRefusalOAuthError])
		assert.Equal(t, string(mcpoauth.RefusalReasonUserDenied), recs[0][mcpoauth.AttrRefusalReason])
		assert.Equal(t, "client-alpha", recs[0][mcpoauth.AttrRefusalClientID])
		assert.NotContains(t, logBuf.String(), secretState)
		assert.NotContains(t, logBuf.String(), "https://client.example.com/callback")

		// Already consumed -> expired/used
		logBuf.Reset()
		req = httptest.NewRequest(http.MethodGet, "https://hub.example.com/api/v1/oauth/consent/"+reqID, nil)
		rec = httptest.NewRecorder()
		svc.HandleConsent(rec, req, reqID)
		require.Equal(t, http.StatusGone, rec.Code)
		recs = logBuf.Records(t)
		require.Len(t, recs, 1)
		assert.Equal(t, string(mcpoauth.RefusalReasonAuthRequestExpired), recs[0][mcpoauth.AttrRefusalReason])
		assert.Equal(t, "client-alpha", recs[0][mcpoauth.AttrRefusalClientID])

		// Scope escalation: approve_artifact_invoke=true when not requested
		reqID2 := createAuthReqViaAuthorize(t, svc, mcpoauth.ScopeArtifactRead, secretVerifier, secretState)
		logBuf.Reset()
		req = httptest.NewRequest(http.MethodPost, "https://hub.example.com/api/v1/oauth/consent/"+reqID2, strings.NewReader(`{"decision":"approve","approve_artifact_invoke":true}`))
		req.Header.Set("Content-Type", "application/json")
		rec = httptest.NewRecorder()
		svc.HandleConsent(rec, req, reqID2)
		require.Equal(t, http.StatusBadRequest, rec.Code)
		recs = logBuf.Records(t)
		require.Len(t, recs, 1)
		assert.Equal(t, "invalid_scope", recs[0][mcpoauth.AttrRefusalOAuthError])
		assert.Equal(t, string(mcpoauth.RefusalReasonScopeEscalation), recs[0][mcpoauth.AttrRefusalReason])
		assert.Equal(t, "client-alpha", recs[0][mcpoauth.AttrRefusalClientID])

		// Feature disabled between authorize and consent
		deps.exps[experiments.ArtifactsApps] = false
		logBuf.Reset()
		req = httptest.NewRequest(http.MethodPost, "https://hub.example.com/api/v1/oauth/consent/"+reqID2, strings.NewReader(`{"decision":"approve"}`))
		req.Header.Set("Content-Type", "application/json")
		rec = httptest.NewRecorder()
		svc.HandleConsent(rec, req, reqID2)
		require.Equal(t, http.StatusBadRequest, rec.Code)
		recs = logBuf.Records(t)
		require.Len(t, recs, 1)
		assert.Equal(t, "invalid_scope", recs[0][mcpoauth.AttrRefusalOAuthError])
		assert.Equal(t, string(mcpoauth.RefusalReasonFeatureDisabled), recs[0][mcpoauth.AttrRefusalReason])
		deps.exps[experiments.ArtifactsApps] = true

		// Project access denied
		deps.canAccessProj = false
		logBuf.Reset()
		req = httptest.NewRequest(http.MethodPost, "https://hub.example.com/api/v1/oauth/consent/"+reqID2,
			strings.NewReader(`{"decision":"approve","boundary_kind":"project","project_id":"`+uuid.NewString()+`"}`))
		req.Header.Set("Content-Type", "application/json")
		rec = httptest.NewRecorder()
		svc.HandleConsent(rec, req, reqID2)
		require.Equal(t, http.StatusForbidden, rec.Code)
		recs = logBuf.Records(t)
		require.Len(t, recs, 1)
		assert.Equal(t, "access_denied", recs[0][mcpoauth.AttrRefusalOAuthError])
		assert.Equal(t, string(mcpoauth.RefusalReasonProjectAccessDenied), recs[0][mcpoauth.AttrRefusalReason])
	})
}

func TestTokenRefusalLogs_AndNoSecretLeakage(t *testing.T) {
	const (
		secretVerifier = "pkce-verifier-secret-9876543210abcdefghijklmnopqrstuvwxyz"
		wrongVerifier  = "wrong-pkce-verifier-secret-000000000000000000000000000000"
		secretState    = "token-flow-state-secret-443322"
	)

	issueAuthCode := func(t *testing.T, svc *mcpoauth.Service, scope string) string {
		t.Helper()
		reqID := createAuthReqViaAuthorize(t, svc, scope, secretVerifier, secretState)
		req := httptest.NewRequest(http.MethodPost, "https://hub.example.com/api/v1/oauth/consent/"+reqID, strings.NewReader(`{"decision":"approve"}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		svc.HandleConsent(rec, req, reqID)
		require.Equal(t, http.StatusOK, rec.Code)
		var resp mcpoauth.ConsentDecisionResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		u, err := url.Parse(resp.RedirectURL)
		require.NoError(t, err)
		code := u.Query().Get("code")
		require.NotEmpty(t, code)
		return code
	}

	postToken := func(svc *mcpoauth.Service, form url.Values) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "https://mcp.example.com/oauth/token", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		svc.HandleToken(rec, req)
		return rec
	}

	t.Run("unsupported grant type and missing parameter", func(t *testing.T) {
		svc, _, logBuf, _ := newRefusalTestEnv(t)

		rec := postToken(svc, url.Values{"grant_type": {"client_credentials"}, "client_id": {"client-alpha"}})
		require.Equal(t, http.StatusBadRequest, rec.Code)
		recs := logBuf.Records(t)
		require.Len(t, recs, 1)
		assert.Equal(t, string(mcpoauth.RefusalEndpointToken), recs[0][mcpoauth.AttrRefusalEndpoint])
		assert.Equal(t, "unsupported_grant_type", recs[0][mcpoauth.AttrRefusalOAuthError])
		assert.Equal(t, string(mcpoauth.RefusalReasonUnsupportedGrantType), recs[0][mcpoauth.AttrRefusalReason])
		assert.Equal(t, "client-alpha", recs[0][mcpoauth.AttrRefusalClientID])

		logBuf.Reset()
		rec = postToken(svc, url.Values{"grant_type": {"authorization_code"}, "client_id": {"client-alpha"}})
		require.Equal(t, http.StatusBadRequest, rec.Code)
		recs = logBuf.Records(t)
		require.Len(t, recs, 1)
		assert.Equal(t, "invalid_request", recs[0][mcpoauth.AttrRefusalOAuthError])
		assert.Equal(t, string(mcpoauth.RefusalReasonMissingParameter), recs[0][mcpoauth.AttrRefusalReason])
	})

	t.Run("invalid auth code and pkce failure never log code or verifier", func(t *testing.T) {
		svc, _, logBuf, _ := newRefusalTestEnv(t)
		fakeCode := "secret-auth-code-never-log-me"

		rec := postToken(svc, url.Values{
			"grant_type":    {"authorization_code"},
			"code":          {fakeCode},
			"client_id":     {"client-alpha"},
			"redirect_uri":  {"https://client.example.com/callback"},
			"code_verifier": {secretVerifier},
			"resource":      {"https://mcp.example.com/mcp"},
		})
		require.Equal(t, http.StatusBadRequest, rec.Code)
		recs := logBuf.Records(t)
		require.Len(t, recs, 1)
		assert.Equal(t, "invalid_grant", recs[0][mcpoauth.AttrRefusalOAuthError])
		assert.Equal(t, string(mcpoauth.RefusalReasonInvalidAuthCode), recs[0][mcpoauth.AttrRefusalReason])
		assert.NotContains(t, logBuf.String(), fakeCode)
		assert.NotContains(t, logBuf.String(), secretVerifier)
		assert.NotContains(t, logBuf.String(), "https://client.example.com/callback")

		// Real code with wrong PKCE verifier
		realCode := issueAuthCode(t, svc, mcpoauth.ScopeMessagingRead)
		logBuf.Reset()
		rec = postToken(svc, url.Values{
			"grant_type":    {"authorization_code"},
			"code":          {realCode},
			"client_id":     {"client-alpha"},
			"redirect_uri":  {"https://client.example.com/callback"},
			"code_verifier": {wrongVerifier},
			"resource":      {"https://mcp.example.com/mcp"},
		})
		require.Equal(t, http.StatusBadRequest, rec.Code)
		recs = logBuf.Records(t)
		require.Len(t, recs, 1)
		assert.Equal(t, "invalid_grant", recs[0][mcpoauth.AttrRefusalOAuthError])
		assert.Equal(t, string(mcpoauth.RefusalReasonPKCEFailed), recs[0][mcpoauth.AttrRefusalReason])
		assert.Equal(t, "client-alpha", recs[0][mcpoauth.AttrRefusalClientID])
		assert.NotContains(t, logBuf.String(), realCode)
		assert.NotContains(t, logBuf.String(), wrongVerifier)
		assert.NotContains(t, logBuf.String(), secretVerifier)
		assert.NotContains(t, logBuf.String(), "https://client.example.com/callback")
	})

	t.Run("auth code replay and refresh token refusals never log tokens", func(t *testing.T) {
		svc, deps, logBuf, _ := newRefusalTestEnv(t)

		code := issueAuthCode(t, svc, mcpoauth.ScopeMessagingRead)
		logBuf.Reset()
		// First exchange succeeds (zero refusal logs).
		rec := postToken(svc, url.Values{
			"grant_type":    {"authorization_code"},
			"code":          {code},
			"client_id":     {"client-alpha"},
			"redirect_uri":  {"https://client.example.com/callback"},
			"code_verifier": {secretVerifier},
			"resource":      {"https://mcp.example.com/mcp"},
		})
		require.Equal(t, http.StatusOK, rec.Code)
		assert.Empty(t, logBuf.Records(t), "successful token exchange should not emit refusal logs")

		var tokResp mcpoauth.TokenResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &tokResp))
		require.NotEmpty(t, tokResp.AccessToken)
		require.NotEmpty(t, tokResp.RefreshToken)

		// Replay the same auth code -> auth_code_replay (revokes grant family).
		logBuf.Reset()
		rec = postToken(svc, url.Values{
			"grant_type":    {"authorization_code"},
			"code":          {code},
			"client_id":     {"client-alpha"},
			"redirect_uri":  {"https://client.example.com/callback"},
			"code_verifier": {secretVerifier},
			"resource":      {"https://mcp.example.com/mcp"},
		})
		require.Equal(t, http.StatusBadRequest, rec.Code)
		recs := logBuf.Records(t)
		require.Len(t, recs, 1)
		assert.Equal(t, "invalid_grant", recs[0][mcpoauth.AttrRefusalOAuthError])
		assert.Equal(t, string(mcpoauth.RefusalReasonAuthCodeReplay), recs[0][mcpoauth.AttrRefusalReason])
		assert.NotContains(t, logBuf.String(), code)
		assert.NotContains(t, logBuf.String(), secretVerifier)

		// Now mint a fresh grant for refresh token refusal cases.
		code2 := issueAuthCode(t, svc, mcpoauth.ScopeArtifactRead)
		rec = postToken(svc, url.Values{
			"grant_type":    {"authorization_code"},
			"code":          {code2},
			"client_id":     {"client-alpha"},
			"redirect_uri":  {"https://client.example.com/callback"},
			"code_verifier": {secretVerifier},
			"resource":      {"https://mcp.example.com/mcp"},
		})
		require.Equal(t, http.StatusOK, rec.Code)
		var tokResp2 mcpoauth.TokenResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &tokResp2))

		// Refresh with scope escalation
		logBuf.Reset()
		rec = postToken(svc, url.Values{
			"grant_type":    {"refresh_token"},
			"refresh_token": {tokResp2.RefreshToken},
			"client_id":     {"client-alpha"},
			"scope":         {mcpoauth.ScopeMessaging},
		})
		require.Equal(t, http.StatusBadRequest, rec.Code)
		recs = logBuf.Records(t)
		require.Len(t, recs, 1)
		assert.Equal(t, "invalid_scope", recs[0][mcpoauth.AttrRefusalOAuthError])
		assert.Equal(t, string(mcpoauth.RefusalReasonScopeEscalation), recs[0][mcpoauth.AttrRefusalReason])
		assert.Equal(t, "client-alpha", recs[0][mcpoauth.AttrRefusalClientID])
		assert.NotContains(t, logBuf.String(), tokResp2.RefreshToken)
		assert.NotContains(t, logBuf.String(), tokResp2.AccessToken)

		// Refresh when artifacts_apps feature is disabled
		deps.exps[experiments.ArtifactsApps] = false
		logBuf.Reset()
		rec = postToken(svc, url.Values{
			"grant_type":    {"refresh_token"},
			"refresh_token": {tokResp2.RefreshToken},
			"client_id":     {"client-alpha"},
		})
		require.Equal(t, http.StatusBadRequest, rec.Code)
		recs = logBuf.Records(t)
		require.Len(t, recs, 1)
		assert.Equal(t, "invalid_scope", recs[0][mcpoauth.AttrRefusalOAuthError])
		assert.Equal(t, string(mcpoauth.RefusalReasonFeatureDisabled), recs[0][mcpoauth.AttrRefusalReason])
		assert.NotContains(t, logBuf.String(), tokResp2.RefreshToken)
		deps.exps[experiments.ArtifactsApps] = true

		// Refresh with unknown refresh token
		fakeRefresh := store.MCPOAuthRefreshTokenPrefix + "secret-unknown-refresh-token"
		logBuf.Reset()
		rec = postToken(svc, url.Values{
			"grant_type":    {"refresh_token"},
			"refresh_token": {fakeRefresh},
			"client_id":     {"client-alpha"},
		})
		require.Equal(t, http.StatusBadRequest, rec.Code)
		recs = logBuf.Records(t)
		require.Len(t, recs, 1)
		assert.Equal(t, "invalid_grant", recs[0][mcpoauth.AttrRefusalOAuthError])
		assert.Equal(t, string(mcpoauth.RefusalReasonInvalidRefreshToken), recs[0][mcpoauth.AttrRefusalReason])
		assert.NotContains(t, logBuf.String(), fakeRefresh)
	})

	t.Run("hostile client_id sanitized on invalid refresh token and auth code", func(t *testing.T) {
		svc, _, logBuf, _ := newRefusalTestEnv(t)

		// Token-shaped client_id on invalid refresh token
		hostileTokenClientID := store.MCPOAuthRefreshTokenPrefix + "hostile-client-secret-999"
		fakeRefresh := store.MCPOAuthRefreshTokenPrefix + "unknown-refresh-token-value"
		rec := postToken(svc, url.Values{
			"grant_type":    {"refresh_token"},
			"refresh_token": {fakeRefresh},
			"client_id":     {hostileTokenClientID},
		})
		require.Equal(t, http.StatusBadRequest, rec.Code)
		recs := logBuf.Records(t)
		require.Len(t, recs, 1)
		assert.Equal(t, string(mcpoauth.RefusalEndpointToken), recs[0][mcpoauth.AttrRefusalEndpoint])
		assert.Equal(t, string(mcpoauth.RefusalReasonInvalidRefreshToken), recs[0][mcpoauth.AttrRefusalReason])
		assert.Equal(t, "[redacted]", recs[0][mcpoauth.AttrRefusalClientID])
		rawLog := strings.TrimSpace(logBuf.String())
		assert.Equal(t, 1, len(strings.Split(rawLog, "\n")))
		assert.NotContains(t, rawLog, hostileTokenClientID)
		assert.NotContains(t, rawLog, fakeRefresh)

		// Userinfo + query + control-char URL client_id on invalid auth code
		hostileURLClientID := "https://u:pw@x.example/m.json?token=url_secret_xyz#frag\ninjected=true"
		logBuf.Reset()
		rec = postToken(svc, url.Values{
			"grant_type":    {"authorization_code"},
			"code":          {"nonexistent-auth-code-secret"},
			"client_id":     {hostileURLClientID},
			"redirect_uri":  {"https://client.example.com/callback"},
			"code_verifier": {secretVerifier},
			"resource":      {"https://mcp.example.com/mcp"},
		})
		require.Equal(t, http.StatusBadRequest, rec.Code)
		recs = logBuf.Records(t)
		require.Len(t, recs, 1)
		assert.Equal(t, string(mcpoauth.RefusalEndpointToken), recs[0][mcpoauth.AttrRefusalEndpoint])
		assert.Equal(t, string(mcpoauth.RefusalReasonInvalidAuthCode), recs[0][mcpoauth.AttrRefusalReason])
		assert.Equal(t, "https://x.example/m.json", recs[0][mcpoauth.AttrRefusalClientID])
		rawLog = strings.TrimSpace(logBuf.String())
		assert.Equal(t, 1, len(strings.Split(rawLog, "\n")))
		assert.NotContains(t, rawLog, "u:pw")
		assert.NotContains(t, rawLog, "url_secret_xyz")
		assert.NotContains(t, rawLog, "injected=true")
		assert.NotContains(t, rawLog, "nonexistent-auth-code-secret")
		assert.NotContains(t, rawLog, secretVerifier)
	})
}
