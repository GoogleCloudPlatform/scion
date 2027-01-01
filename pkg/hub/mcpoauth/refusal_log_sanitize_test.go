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

package mcpoauth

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
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type syncLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *syncLogBuffer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Reset()
}

func (b *syncLogBuffer) Records(t *testing.T) []map[string]any {
	t.Helper()
	raw := strings.TrimSpace(b.String())
	if raw == "" {
		return nil
	}
	lines := strings.Split(raw, "\n")
	out := make([]map[string]any, 0, len(lines))
	for _, line := range lines {
		var rec map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &rec), "log line should be valid JSON: %s", line)
		out = append(out, rec)
	}
	return out
}

type minimalDeps struct {
	exps               map[string]bool
	mcpPublicURL       string
	mcpListenerEnabled bool
	mcpPath            string
	webPublicURL       string
	staticClients      []config.MCPOAuthStaticClientConfig
	caller             principal.UserIdentity
	callerErr          error
	now                time.Time
}

func (d *minimalDeps) Store() store.Store                                 { return nil }
func (d *minimalDeps) ExperimentEnabled(name string) bool                 { return d.exps[name] }
func (d *minimalDeps) MCPListenerEnabled() bool                           { return d.mcpListenerEnabled }
func (d *minimalDeps) MCPPublicURL() string                               { return d.mcpPublicURL }
func (d *minimalDeps) MCPPath() string                                    { return d.mcpPath }
func (d *minimalDeps) WebPublicURL() string                               { return d.webPublicURL }
func (d *minimalDeps) StaticClients() []config.MCPOAuthStaticClientConfig { return d.staticClients }
func (d *minimalDeps) HasActiveWebSession(*http.Request) bool             { return true }
func (d *minimalDeps) InteractiveHumanCaller(*http.Request) (principal.UserIdentity, error) {
	return d.caller, d.callerErr
}
func (d *minimalDeps) IsReservedIdentity(string) bool { return false }
func (d *minimalDeps) CanAccessProject(context.Context, principal.UserIdentity, string) (bool, error) {
	return false, nil
}
func (d *minimalDeps) EmitAuditEvent(context.Context, string, string, map[string]any) {}
func (d *minimalDeps) ClientIP(*http.Request) string                                  { return "203.0.113.10" }
func (d *minimalDeps) Now() time.Time                                                 { return d.now }

func TestSanitizeClientID(t *testing.T) {
	assert.Equal(t, "", sanitizeClientID("   \n\t  "))
	assert.Equal(t, "claude-desktop", sanitizeClientID("claude-desktop"))
	assert.Equal(t, "client_injected", sanitizeClientID("client_\ninjected\r\t"))
	assert.Equal(t, "https://client.example.com/oauth/meta.json",
		sanitizeClientID("https://user:secret@client.example.com/oauth/meta.json?token=supersecret#frag"))
	assert.Equal(t, "[redacted]", sanitizeClientID("scion_oat_secretaccess123456"))
	assert.Equal(t, "[redacted]", sanitizeClientID("scion_ort_secretrefresh123456"))
	assert.Equal(t, "[redacted]", sanitizeClientID("scion_pat_secretpat123456"))
	assert.Equal(t, "[redacted]", sanitizeClientID("Bearer supersecrettoken"))

	longID := strings.Repeat("a", 200)
	got := sanitizeClientID(longID)
	assert.Len(t, []rune(got), maxLoggedClientIDLen)
	assert.True(t, strings.HasSuffix(got, "..."))
}

func TestAuthorizeRefusalLogs_NoSQLite(t *testing.T) {
	const (
		secretState     = "state-secret-9f8e7d6c5b4a"
		secretChallenge = "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"
		secretRedirect  = "https://app.example.com/cb?redirect_secret=xyz987"
	)

	newSvc := func(t *testing.T, exps map[string]bool, opts ...RuntimeOption) (*Service, *syncLogBuffer) {
		t.Helper()
		buf := &syncLogBuffer{}
		logger := slog.New(slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
		allOpts := append([]RuntimeOption{WithLogger(logger)}, opts...)
		deps := &minimalDeps{
			exps:         exps,
			mcpPublicURL: "https://mcp.example.com/mcp",
			mcpPath:      "/mcp",
			webPublicURL: "https://hub.example.com",
			staticClients: []config.MCPOAuthStaticClientConfig{
				{
					ClientID:      "test-client",
					ClientName:    "Test Client",
					RedirectURIs:  []string{"https://app.example.com/cb"},
					AllowedScopes: []string{ScopeMessagingRead, ScopeArtifactRead, ScopeArtifactInvoke},
				},
			},
			now: time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC),
		}
		return NewWithRuntime(deps, NewRuntime(allOpts...)), buf
	}

	baseExps := map[string]bool{
		experiments.MCPServer: true,
		experiments.MCPOAuth:  true,
	}

	cases := []struct {
		name           string
		exps           map[string]bool
		method         string
		query          url.Values
		wantStatus     int
		wantOAuthError string
		wantReason     RefusalReason
		wantClientID   string
		extraOpts      []RuntimeOption
	}{
		{
			name:           "feature disabled",
			exps:           map[string]bool{},
			method:         http.MethodGet,
			query:          url.Values{"client_id": {"test-client"}, "state": {secretState}},
			wantStatus:     http.StatusNotFound,
			wantOAuthError: "not_found",
			wantReason:     RefusalReasonFeatureDisabled,
		},
		{
			name:           "method not allowed",
			exps:           baseExps,
			method:         http.MethodPost,
			query:          url.Values{"client_id": {"test-client"}},
			wantStatus:     http.StatusMethodNotAllowed,
			wantOAuthError: "invalid_request",
			wantReason:     RefusalReasonMethodNotAllowed,
		},
		{
			name:           "unknown client",
			exps:           baseExps,
			method:         http.MethodGet,
			query:          url.Values{"client_id": {"unknown-client"}, "redirect_uri": {secretRedirect}, "state": {secretState}},
			wantStatus:     http.StatusBadRequest,
			wantOAuthError: "invalid_client",
			wantReason:     RefusalReasonUnknownClient,
			wantClientID:   "unknown-client",
		},
		{
			name:           "bad redirect uri",
			exps:           baseExps,
			method:         http.MethodGet,
			query:          url.Values{"client_id": {"test-client"}, "redirect_uri": {secretRedirect}, "state": {secretState}},
			wantStatus:     http.StatusBadRequest,
			wantOAuthError: "invalid_request",
			wantReason:     RefusalReasonBadRedirect,
			wantClientID:   "test-client",
		},
		{
			name:   "unsupported response type",
			exps:   baseExps,
			method: http.MethodGet,
			query: url.Values{
				"client_id":     {"test-client"},
				"redirect_uri":  {"https://app.example.com/cb"},
				"response_type": {"token"},
				"state":         {secretState},
			},
			wantStatus:     http.StatusFound,
			wantOAuthError: "unsupported_response_type",
			wantReason:     RefusalReasonUnsupportedResponseType,
			wantClientID:   "test-client",
		},
		{
			name:   "invalid pkce",
			exps:   baseExps,
			method: http.MethodGet,
			query: url.Values{
				"client_id":             {"test-client"},
				"redirect_uri":          {"https://app.example.com/cb"},
				"response_type":         {"code"},
				"code_challenge_method": {"plain"},
				"code_challenge":        {secretChallenge},
				"state":                 {secretState},
			},
			wantStatus:     http.StatusFound,
			wantOAuthError: "invalid_request",
			wantReason:     RefusalReasonInvalidPKCE,
			wantClientID:   "test-client",
		},
		{
			name:   "resource mismatch",
			exps:   baseExps,
			method: http.MethodGet,
			query: url.Values{
				"client_id":             {"test-client"},
				"redirect_uri":          {"https://app.example.com/cb"},
				"response_type":         {"code"},
				"code_challenge_method": {"S256"},
				"code_challenge":        {secretChallenge},
				"resource":              {"https://wrong.example.com/mcp"},
				"state":                 {secretState},
			},
			wantStatus:     http.StatusFound,
			wantOAuthError: "invalid_target",
			wantReason:     RefusalReasonResourceMismatch,
			wantClientID:   "test-client",
		},
		{
			name:   "unknown scope",
			exps:   baseExps,
			method: http.MethodGet,
			query: url.Values{
				"client_id":             {"test-client"},
				"redirect_uri":          {"https://app.example.com/cb"},
				"response_type":         {"code"},
				"code_challenge_method": {"S256"},
				"code_challenge":        {secretChallenge},
				"resource":              {"https://mcp.example.com/mcp"},
				"scope":                 {"mcp:unknown:scope"},
				"state":                 {secretState},
			},
			wantStatus:     http.StatusFound,
			wantOAuthError: "invalid_scope",
			wantReason:     RefusalReasonUnknownScope,
			wantClientID:   "test-client",
		},
		{
			name:   "feature disabled scope",
			exps:   baseExps,
			method: http.MethodGet,
			query: url.Values{
				"client_id":             {"test-client"},
				"redirect_uri":          {"https://app.example.com/cb"},
				"response_type":         {"code"},
				"code_challenge_method": {"S256"},
				"code_challenge":        {secretChallenge},
				"resource":              {"https://mcp.example.com/mcp"},
				"scope":                 {ScopeArtifactRead},
				"state":                 {secretState},
			},
			wantStatus:     http.StatusFound,
			wantOAuthError: "invalid_scope",
			wantReason:     RefusalReasonFeatureDisabled,
			wantClientID:   "test-client",
		},
		{
			name: "scope dependency",
			exps: map[string]bool{
				experiments.MCPServer:     true,
				experiments.MCPOAuth:      true,
				experiments.ArtifactsApps: true,
			},
			method: http.MethodGet,
			query: url.Values{
				"client_id":             {"test-client"},
				"redirect_uri":          {"https://app.example.com/cb"},
				"response_type":         {"code"},
				"code_challenge_method": {"S256"},
				"code_challenge":        {secretChallenge},
				"resource":              {"https://mcp.example.com/mcp"},
				"scope":                 {ScopeArtifactInvoke},
				"state":                 {secretState},
			},
			wantStatus:     http.StatusFound,
			wantOAuthError: "invalid_scope",
			wantReason:     RefusalReasonScopeDependency,
			wantClientID:   "test-client",
		},
		{
			name:   "ineligible client scope",
			exps:   baseExps,
			method: http.MethodGet,
			query: url.Values{
				"client_id":             {"test-client"},
				"redirect_uri":          {"https://app.example.com/cb"},
				"response_type":         {"code"},
				"code_challenge_method": {"S256"},
				"code_challenge":        {secretChallenge},
				"resource":              {"https://mcp.example.com/mcp"},
				"scope":                 {ScopeMessaging},
				"state":                 {secretState},
			},
			wantStatus:     http.StatusFound,
			wantOAuthError: "invalid_scope",
			wantReason:     RefusalReasonIneligibleClient,
			wantClientID:   "test-client",
		},
		{
			name:   "empty explicit scope",
			exps:   baseExps,
			method: http.MethodGet,
			query: url.Values{
				"client_id":             {"test-client"},
				"redirect_uri":          {"https://app.example.com/cb"},
				"response_type":         {"code"},
				"code_challenge_method": {"S256"},
				"code_challenge":        {secretChallenge},
				"resource":              {"https://mcp.example.com/mcp"},
				"scope":                 {"   "},
				"state":                 {secretState},
			},
			wantStatus:     http.StatusFound,
			wantOAuthError: "invalid_scope",
			wantReason:     RefusalReasonEmptyScope,
			wantClientID:   "test-client",
		},
		{
			name:   "store unavailable",
			exps:   baseExps,
			method: http.MethodGet,
			query: url.Values{
				"client_id":             {"test-client"},
				"redirect_uri":          {"https://app.example.com/cb"},
				"response_type":         {"code"},
				"code_challenge_method": {"S256"},
				"code_challenge":        {secretChallenge},
				"resource":              {"https://mcp.example.com/mcp"},
				"scope":                 {ScopeMessagingRead},
				"state":                 {secretState},
			},
			wantStatus:     http.StatusServiceUnavailable,
			wantOAuthError: "server_error",
			wantReason:     RefusalReasonStoreUnavailable,
			wantClientID:   "test-client",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc, buf := newSvc(t, tc.exps, tc.extraOpts...)
			req := httptest.NewRequest(tc.method, "https://hub.example.com/oauth/authorize?"+tc.query.Encode(), nil)
			rec := httptest.NewRecorder()
			svc.HandleAuthorize(rec, req)

			require.Equal(t, tc.wantStatus, rec.Code)
			recs := buf.Records(t)
			require.Len(t, recs, 1, "expected exactly one refusal log line")
			entry := recs[0]
			assert.Equal(t, "mcp oauth refusal", entry["msg"])
			assert.Equal(t, string(RefusalEndpointAuthorize), entry[AttrRefusalEndpoint])
			assert.Equal(t, tc.wantOAuthError, entry[AttrRefusalOAuthError])
			assert.Equal(t, string(tc.wantReason), entry[AttrRefusalReason])
			assert.Equal(t, float64(tc.wantStatus), entry[AttrRefusalHTTPStatus])
			if tc.wantClientID != "" {
				assert.Equal(t, tc.wantClientID, entry[AttrRefusalClientID])
			}

			rawLog := buf.String()
			assert.NotContains(t, rawLog, secretState)
			assert.NotContains(t, rawLog, secretChallenge)
			assert.NotContains(t, rawLog, secretRedirect)
			assert.NotContains(t, rawLog, "https://app.example.com/cb")
		})
	}
}

func TestHostileClientIDSanitizedInHandlerLogs_NoSQLite(t *testing.T) {
	newSvc := func(t *testing.T) (*Service, *syncLogBuffer) {
		t.Helper()
		buf := &syncLogBuffer{}
		logger := slog.New(slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
		deps := &minimalDeps{
			exps: map[string]bool{
				experiments.MCPServer: true,
				experiments.MCPOAuth:  true,
			},
			mcpPublicURL: "https://mcp.example.com/mcp",
			mcpPath:      "/mcp",
			webPublicURL: "https://hub.example.com",
			now:          time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC),
		}
		return NewWithRuntime(deps, NewRuntime(WithLogger(logger))), buf
	}

	hostileCases := []struct {
		name         string
		rawClientID  string
		wantClientID string
		forbidden    []string
	}{
		{
			name:         "refresh token shaped client_id",
			rawClientID:  "scion_ort_secretrefreshtoken999",
			wantClientID: "[redacted]",
			forbidden:    []string{"scion_ort_secretrefreshtoken999", "secretrefreshtoken999"},
		},
		{
			name:         "access token shaped client_id",
			rawClientID:  "scion_oat_secretaccesstoken888",
			wantClientID: "[redacted]",
			forbidden:    []string{"scion_oat_secretaccesstoken888", "secretaccesstoken888"},
		},
		{
			name:         "bearer token shaped client_id",
			rawClientID:  "Bearer secretbearertoken777",
			wantClientID: "[redacted]",
			forbidden:    []string{"secretbearertoken777"},
		},
		{
			name:         "url with userinfo query fragment and control chars",
			rawClientID:  "https://alice:hunter2@evil.example.com/meta.json?token=qs_secret_123#frag_secret\ninjected=1",
			wantClientID: "https://evil.example.com/meta.json",
			forbidden:    []string{"alice", "hunter2", "qs_secret_123", "frag_secret", "injected=1"},
		},
		{
			name:         "control characters stripped",
			rawClientID:  "hostile-client\ninjected=true\r\t",
			wantClientID: "hostile-clientinjected=true",
			forbidden:    []string{"\ninjected"},
		},
	}

	for _, tc := range hostileCases {
		t.Run("authorize/"+tc.name, func(t *testing.T) {
			svc, buf := newSvc(t)
			q := url.Values{
				"client_id":    {tc.rawClientID},
				"redirect_uri": {"https://app.example.com/cb"},
			}
			req := httptest.NewRequest(http.MethodGet, "https://hub.example.com/oauth/authorize?"+q.Encode(), nil)
			rec := httptest.NewRecorder()
			svc.HandleAuthorize(rec, req)

			require.Equal(t, http.StatusBadRequest, rec.Code)
			recs := buf.Records(t)
			require.Len(t, recs, 1, "expected exactly one log line")
			assert.Equal(t, string(RefusalEndpointAuthorize), recs[0][AttrRefusalEndpoint])
			assert.Equal(t, string(RefusalReasonUnknownClient), recs[0][AttrRefusalReason])
			assert.Equal(t, tc.wantClientID, recs[0][AttrRefusalClientID])

			rawLog := strings.TrimSpace(buf.String())
			assert.Equal(t, 1, len(strings.Split(rawLog, "\n")), "log output must be a single line")
			for _, f := range tc.forbidden {
				assert.NotContains(t, rawLog, f)
			}
		})

		t.Run("token_unsupported_grant/"+tc.name, func(t *testing.T) {
			svc, buf := newSvc(t)
			form := url.Values{
				"grant_type": {"client_credentials"},
				"client_id":  {tc.rawClientID},
			}
			req := httptest.NewRequest(http.MethodPost, "https://mcp.example.com/oauth/token", strings.NewReader(form.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			rec := httptest.NewRecorder()
			svc.HandleToken(rec, req)

			require.Equal(t, http.StatusBadRequest, rec.Code)
			recs := buf.Records(t)
			require.Len(t, recs, 1, "expected exactly one log line")
			assert.Equal(t, string(RefusalEndpointToken), recs[0][AttrRefusalEndpoint])
			assert.Equal(t, string(RefusalReasonUnsupportedGrantType), recs[0][AttrRefusalReason])
			assert.Equal(t, tc.wantClientID, recs[0][AttrRefusalClientID])

			rawLog := strings.TrimSpace(buf.String())
			assert.Equal(t, 1, len(strings.Split(rawLog, "\n")), "log output must be a single line")
			for _, f := range tc.forbidden {
				assert.NotContains(t, rawLog, f)
			}
		})
	}
}
