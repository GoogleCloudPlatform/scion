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

package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/authzop"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// roundTripFunc adapts a function to http.RoundTripper so tests can route
// https://*.atlassian.net requests to an httptest.Server without loosening
// production URL validation.
type jiraTestRoundTripper func(*http.Request) (*http.Response, error)

func (f jiraTestRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func jiraRedirectClientToTestServer(ts *httptest.Server) *http.Client {
	target, _ := url.Parse(ts.URL)
	base := ts.Client().Transport
	return &http.Client{
		Transport: jiraTestRoundTripper(func(req *http.Request) (*http.Response, error) {
			cloned := req.Clone(req.Context())
			cloned.URL.Scheme = target.Scheme
			cloned.URL.Host = target.Host
			cloned.Host = target.Host
			return base.RoundTrip(cloned)
		}),
	}
}

func doJiraAdminReq(t *testing.T, srv *Server, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		require.NoError(t, json.NewEncoder(&buf).Encode(body))
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Authorization", "Bearer "+testDevToken)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func TestJiraAPI_ExperimentOffReturns404(t *testing.T) {
	srv, _ := testServer(t)
	// hub.jira_integration defaults to off.

	for _, tc := range []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodGet, "/api/v1/jira", nil},
		{http.MethodPut, "/api/v1/jira", map[string]any{"site_url": "https://acme.atlassian.net"}},
		{http.MethodPost, "/api/v1/jira/webhook-secret/rotate", nil},
	} {
		rec := doJiraAdminReq(t, srv, tc.method, tc.path, tc.body)
		assert.Equal(t, http.StatusNotFound, rec.Code, "%s %s should return 404 when hub.jira_integration is off", tc.method, tc.path)
	}
}

func TestJiraAPI_AgentIdentityRefused(t *testing.T) {
	srv, s := testServer(t)
	setExperimentOverrides(t, srv, map[string]bool{experiments.JiraIntegration: true})

	ctx := context.Background()
	proj := &store.Project{ID: "10000000-0000-4000-8000-000000000001", Name: "Jira Agent Test", Slug: "jira-agent-test"}
	require.NoError(t, s.CreateProject(ctx, proj))
	agent := &store.Agent{ID: "10000000-0000-4000-8000-000000000002", Name: "agent-1", Slug: "agent-1", ProjectID: proj.ID}
	require.NoError(t, s.CreateAgent(ctx, agent))

	agentToken, cred, err := srv.GetAgentTokenService().SignAgentToken(AgentTokenGrant{
		AgentID:   agent.ID,
		ProjectID: proj.ID,
		Scopes:    []AgentTokenScope{ScopeAgentStatusUpdate},
	}, "run-jira-1")
	require.NoError(t, err)
	require.NoError(t, s.CreateAgentCredential(ctx, cred))

	for _, tc := range []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodGet, "/api/v1/jira", nil},
		{http.MethodPut, "/api/v1/jira", map[string]any{"site_url": "https://acme.atlassian.net"}},
		{http.MethodPost, "/api/v1/jira/webhook-secret/rotate", nil},
	} {
		var buf bytes.Buffer
		if tc.body != nil {
			require.NoError(t, json.NewEncoder(&buf).Encode(tc.body))
		}
		req := httptest.NewRequest(tc.method, tc.path, &buf)
		req.Header.Set("Authorization", "Bearer "+agentToken)
		if tc.body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		assert.Equal(t, http.StatusForbidden, rec.Code, "agent identity must be refused on %s %s", tc.method, tc.path)
	}
}

func TestJiraAPI_PutValidationAndNormalization(t *testing.T) {
	srv, _ := testServer(t)
	setExperimentOverrides(t, srv, map[string]bool{experiments.JiraIntegration: true})

	validUUID := "11111111-2222-3333-4444-555555555555"

	badCases := []struct {
		name string
		path string
		body map[string]any
	}{
		{"http site_url", "/api/v1/jira", map[string]any{"site_url": "http://acme.atlassian.net"}},
		{"non-atlassian host", "/api/v1/jira", map[string]any{"site_url": "https://jira.example.com"}},
		{"bare atlassian.net", "/api/v1/jira", map[string]any{"site_url": "https://atlassian.net"}},
		{"nested subdomain", "/api/v1/jira", map[string]any{"site_url": "https://a.b.atlassian.net"}},
		{"explicit port on site_url", "/api/v1/jira", map[string]any{"site_url": "https://acme.atlassian.net:8443"}},
		{"http mcp_url", "/api/v1/jira", map[string]any{"mcp_url": "http://mcp.atlassian.com/v2/mcp"}},
		{"http api_base_url", "/api/v1/jira", map[string]any{"api_base_url": "http://api.atlassian.com"}},
		{"http auth_url", "/api/v1/jira", map[string]any{"auth_url": "http://auth.atlassian.com"}},
		{"bad cloud_id UUID", "/api/v1/jira", map[string]any{"cloud_id": "not-a-uuid"}},
		{"bad force param", "/api/v1/jira?force=notabool", map[string]any{"mcp_enabled": true}},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			rec := doJiraAdminReq(t, srv, http.MethodPut, tc.path, tc.body)
			assert.Equal(t, http.StatusBadRequest, rec.Code, "body=%s", rec.Body.String())
		})
	}

	// Valid normalization + explicit cloud_id override + ?force=true
	rec := doJiraAdminReq(t, srv, http.MethodPut, "/api/v1/jira?force=true", map[string]any{
		"site_url":         "https://ACME.Atlassian.Net/jira/software/?tab=1#frag",
		"cloud_id":         strings.ToUpper(validUUID),
		"webhooks_enabled": true,
		"mcp_enabled":      true,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var resp JiraConfigResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, "https://acme.atlassian.net", resp.SiteURL)
	assert.Equal(t, validUUID, resp.CloudID)
	assert.True(t, resp.WebhooksEnabled)
	assert.True(t, resp.MCPEnabled)
	assert.Equal(t, opsettings.JiraDefaultMCPURL, resp.MCPURL)
	assert.Equal(t, opsettings.JiraDefaultAPIBaseURL, resp.APIBaseURL)
	assert.Equal(t, opsettings.JiraDefaultAuthURL, resp.AuthURL)
	assert.True(t, resp.Configured)
	assert.True(t, resp.Readiness.CloudIDResolved)
	assert.Empty(t, resp.CloudIDError)
	assert.True(t, strings.HasSuffix(resp.WebhookURL, "/api/v1/webhooks/jira"))
}

func TestJiraAPI_CloudIDResolutionSuccessAndFailure(t *testing.T) {
	resolvedUUID := "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"

	t.Run("success", func(t *testing.T) {
		srv, _ := testServer(t)
		setExperimentOverrides(t, srv, map[string]bool{experiments.JiraIntegration: true})

		var hitPath string
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hitPath = r.URL.Path
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"cloudId":"` + resolvedUUID + `"}`))
		}))
		defer ts.Close()
		srv.jiraHTTPClient = jiraRedirectClientToTestServer(ts)

		rec := doJiraAdminReq(t, srv, http.MethodPut, "/api/v1/jira", map[string]any{
			"site_url": "https://acme.atlassian.net/",
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Equal(t, "/_edge/tenant_info", hitPath)

		var resp JiraConfigResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Equal(t, "https://acme.atlassian.net", resp.SiteURL)
		assert.Equal(t, resolvedUUID, resp.CloudID)
		assert.True(t, resp.Readiness.CloudIDResolved)
		assert.Empty(t, resp.CloudIDError)
	})

	t.Run("failure still saves site_url with cloud_id_error", func(t *testing.T) {
		srv, _ := testServer(t)
		setExperimentOverrides(t, srv, map[string]bool{experiments.JiraIntegration: true})

		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadGateway)
		}))
		defer ts.Close()
		srv.jiraHTTPClient = jiraRedirectClientToTestServer(ts)

		rec := doJiraAdminReq(t, srv, http.MethodPut, "/api/v1/jira", map[string]any{
			"site_url":    "https://broken.atlassian.net",
			"mcp_enabled": true,
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		var resp JiraConfigResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Equal(t, "https://broken.atlassian.net", resp.SiteURL)
		assert.Empty(t, resp.CloudID)
		assert.True(t, resp.MCPEnabled)
		assert.True(t, resp.Configured)
		assert.False(t, resp.Readiness.CloudIDResolved)
		assert.Contains(t, resp.CloudIDError, "HTTP 502")

		// Confirm GET reflects the saved state with unresolved cloud_id.
		getRec := doJiraAdminReq(t, srv, http.MethodGet, "/api/v1/jira", nil)
		require.Equal(t, http.StatusOK, getRec.Code)
		var getResp JiraConfigResponse
		require.NoError(t, json.Unmarshal(getRec.Body.Bytes(), &getResp))
		assert.Equal(t, "https://broken.atlassian.net", getResp.SiteURL)
		assert.Empty(t, getResp.CloudID)
		assert.False(t, getResp.Readiness.CloudIDResolved)
	})
}

func TestJiraAPI_RotateWebhookSecret(t *testing.T) {
	srv, s := testServer(t)
	setExperimentOverrides(t, srv, map[string]bool{experiments.JiraIntegration: true})

	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	srv.jiraNowFn = func() time.Time { return now }

	// Before rotation: webhook_secret_set is false.
	getRec := doJiraAdminReq(t, srv, http.MethodGet, "/api/v1/jira", nil)
	require.Equal(t, http.StatusOK, getRec.Code)
	var getResp JiraConfigResponse
	require.NoError(t, json.Unmarshal(getRec.Body.Bytes(), &getResp))
	assert.False(t, getResp.WebhookSecretSet)
	assert.Nil(t, getResp.PreviousSecretExpiresAt)

	// First rotation: generates secret1, no previous secret.
	rot1Rec := doJiraAdminReq(t, srv, http.MethodPost, "/api/v1/jira/webhook-secret/rotate", nil)
	require.Equal(t, http.StatusOK, rot1Rec.Code, rot1Rec.Body.String())
	assert.Equal(t, "no-store", rot1Rec.Header().Get("Cache-Control"))
	var rot1 JiraWebhookSecretRotateResponse
	require.NoError(t, json.Unmarshal(rot1Rec.Body.Bytes(), &rot1))
	require.NotEmpty(t, rot1.Secret)
	assert.Nil(t, rot1.PreviousSecretExpiresAt)

	// Verify stored as ScopeHub + SecretTypeInternal.
	secRow, err := s.GetSecret(context.Background(), JiraSecretWebhookSecret, store.ScopeHub, srv.HubID())
	require.NoError(t, err)
	assert.Equal(t, store.SecretTypeInternal, secRow.SecretType)

	// Second rotation: generates secret2, moves secret1 to _PREVIOUS with 24h expiry.
	rot2Rec := doJiraAdminReq(t, srv, http.MethodPost, "/api/v1/jira/webhook-secret/rotate", nil)
	require.Equal(t, http.StatusOK, rot2Rec.Code, rot2Rec.Body.String())
	var rot2 JiraWebhookSecretRotateResponse
	require.NoError(t, json.Unmarshal(rot2Rec.Body.Bytes(), &rot2))
	require.NotEmpty(t, rot2.Secret)
	assert.NotEqual(t, rot1.Secret, rot2.Secret)
	require.NotNil(t, rot2.PreviousSecretExpiresAt)
	assert.Equal(t, now.Add(24*time.Hour), *rot2.PreviousSecretExpiresAt)

	prevRow, err := s.GetSecret(context.Background(), JiraSecretWebhookSecretPrevious, store.ScopeHub, srv.HubID())
	require.NoError(t, err)
	assert.Equal(t, store.SecretTypeInternal, prevRow.SecretType)

	// GET /api/v1/jira reports webhook_secret_set=true and previous_secret_expires_at,
	// and NEVER leaks either secret value.
	getRec2 := doJiraAdminReq(t, srv, http.MethodGet, "/api/v1/jira", nil)
	require.Equal(t, http.StatusOK, getRec2.Code)
	assert.NotContains(t, getRec2.Body.String(), rot1.Secret)
	assert.NotContains(t, getRec2.Body.String(), rot2.Secret)
	var getResp2 JiraConfigResponse
	require.NoError(t, json.Unmarshal(getRec2.Body.Bytes(), &getResp2))
	assert.True(t, getResp2.WebhookSecretSet)
	require.NotNil(t, getResp2.PreviousSecretExpiresAt)
	assert.Equal(t, now.Add(24*time.Hour), *getResp2.PreviousSecretExpiresAt)

	// After 24h elapses, previous_secret_expires_at is omitted.
	now = now.Add(24*time.Hour + time.Second)
	getRec3 := doJiraAdminReq(t, srv, http.MethodGet, "/api/v1/jira", nil)
	require.Equal(t, http.StatusOK, getRec3.Code)
	var getResp3 JiraConfigResponse
	require.NoError(t, json.Unmarshal(getRec3.Body.Bytes(), &getResp3))
	assert.True(t, getResp3.WebhookSecretSet)
	assert.Nil(t, getResp3.PreviousSecretExpiresAt)
}

func TestJiraAPI_YAMLFallbackWhenOperationalSettingsNil(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	require.NoError(t, os.MkdirAll(filepath.Join(home, ".scion"), 0o700))

	srv, _ := testServer(t)
	srv.SetOperationalSettings(nil)
	// Enable hub.jira_integration via the server's experiment registry (without
	// creating an OperationalSettings service, so the YAML fallback path runs).
	exp, ok := experiments.Default().Lookup(experiments.JiraIntegration)
	require.True(t, ok)
	exp.Default = true
	reg, err := experiments.NewRegistry([]experiments.Experiment{exp}, nil)
	require.NoError(t, err)
	srv.setExperimentRegistry(reg)

	validUUID := "22222222-3333-4444-5555-666666666666"
	rec := doJiraAdminReq(t, srv, http.MethodPut, "/api/v1/jira", map[string]any{
		"site_url":         "https://yamltest.atlassian.net",
		"cloud_id":         validUUID,
		"webhooks_enabled": true,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	data, err := os.ReadFile(filepath.Join(home, ".scion", "settings.yaml"))
	require.NoError(t, err)
	content := string(data)
	assert.Contains(t, content, "yamltest.atlassian.net")
	assert.Contains(t, content, validUUID)
	assert.NotContains(t, content, "webhook_secret")
}

func TestJiraAPI_ServerConfigRejectsInvalidJiraSection(t *testing.T) {
	srv, _ := testServer(t)
	// Ensure DB-mode OperationalSettings is wired so PUT /api/v1/admin/server-config
	// exercises ops.Update -> opsettings.Validate("jira", ...).
	setExperimentOverrides(t, srv, map[string]bool{experiments.JiraIntegration: true})
	require.NotNil(t, srv.GetOperationalSettings())

	invalidBodies := []struct {
		name string
		jira map[string]any
	}{
		{"http link-local site_url", map[string]any{"site_url": "http://169.254.169.254"}},
		{"http site_url", map[string]any{"site_url": "http://acme.atlassian.net"}},
		{"non-atlassian host", map[string]any{"site_url": "https://jira.example.com"}},
		{"nested subdomain", map[string]any{"site_url": "https://a.b.atlassian.net"}},
		{"site_url with port", map[string]any{"site_url": "https://acme.atlassian.net:8443"}},
		{"site_url with userinfo", map[string]any{"site_url": "https://user:pass@acme.atlassian.net"}},
		{"non-UUID cloud_id", map[string]any{"cloud_id": "not-a-uuid"}},
		{"http mcp_url", map[string]any{"mcp_url": "http://mcp.atlassian.com/v2/mcp"}},
		{"ftp mcp_url", map[string]any{"mcp_url": "ftp://x"}},
		{"http api_base_url", map[string]any{"api_base_url": "http://10.0.0.1:8080"}},
		{"ftp api_base_url", map[string]any{"api_base_url": "ftp://api.atlassian.com"}},
		{"http auth_url", map[string]any{"auth_url": "http://127.0.0.1"}},
		{"ftp auth_url", map[string]any{"auth_url": "ftp://auth.atlassian.com"}},
		{"non-canonical site_url with path query fragment", map[string]any{"site_url": "HTTPS://ACME.atlassian.net/foo?x=1#y"}},
		{"non-canonical site_url with whitespace and slash", map[string]any{"site_url": " https://acme.atlassian.net/ "}},
		{"non-canonical mcp_url with slash and query", map[string]any{"mcp_url": "https://mcp.atlassian.com/v2/mcp/?q=1"}},
		{"non-canonical uppercase cloud_id", map[string]any{"cloud_id": "AAAAAAAA-BBBB-CCCC-DDDD-EEEEEEEEEEEE"}},
	}

	for _, tc := range invalidBodies {
		t.Run("db_reject_"+tc.name, func(t *testing.T) {
			rec := doJiraAdminReq(t, srv, http.MethodPut, "/api/v1/admin/server-config", map[string]any{
				"server": map[string]any{"jira": tc.jira},
			})
			assert.Equal(t, http.StatusUnprocessableEntity, rec.Code, "body=%s", rec.Body.String())
		})
	}

	// File-mode PUT /api/v1/admin/server-config must also reject invalid and
	// non-canonical values without writing them to settings.yaml, and accept a
	// valid canonical document.
	home := t.TempDir()
	t.Setenv("HOME", home)
	require.NoError(t, os.MkdirAll(filepath.Join(home, ".scion"), 0o700))

	fileSrv, _ := testServer(t)
	fileSrv.SetOperationalSettings(nil)
	for _, tc := range invalidBodies {
		t.Run("file_reject_"+tc.name, func(t *testing.T) {
			rec := doJiraAdminReq(t, fileSrv, http.MethodPut, "/api/v1/admin/server-config", map[string]any{
				"server": map[string]any{"jira": tc.jira},
			})
			assert.Equal(t, http.StatusUnprocessableEntity, rec.Code, "body=%s", rec.Body.String())
		})
	}
	settingsPath := filepath.Join(home, ".scion", "settings.yaml")
	if data, readErr := os.ReadFile(settingsPath); readErr == nil {
		assert.NotContains(t, string(data), "169.254.169.254")
		assert.NotContains(t, string(data), "HTTPS://ACME.atlassian.net/foo?x=1#y")
	}

	fileValidRec := doJiraAdminReq(t, fileSrv, http.MethodPut, "/api/v1/admin/server-config", map[string]any{
		"server": map[string]any{
			"jira": map[string]any{
				"site_url":         "https://acme.atlassian.net",
				"cloud_id":         "33333333-4444-5555-6666-777777777777",
				"webhooks_enabled": true,
				"mcp_enabled":      true,
				"mcp_url":          opsettings.JiraDefaultMCPURL,
				"api_base_url":     opsettings.JiraDefaultAPIBaseURL,
				"auth_url":         opsettings.JiraDefaultAuthURL,
			},
		},
	})
	require.Equal(t, http.StatusOK, fileValidRec.Code, fileValidRec.Body.String())

	// Valid normalized doc saves cleanly through server-config PUT.
	validUUID := "33333333-4444-5555-6666-777777777777"
	rec := doJiraAdminReq(t, srv, http.MethodPut, "/api/v1/admin/server-config", map[string]any{
		"server": map[string]any{
			"jira": map[string]any{
				"site_url":         "https://acme.atlassian.net",
				"cloud_id":         validUUID,
				"webhooks_enabled": true,
				"mcp_enabled":      true,
				"mcp_url":          opsettings.JiraDefaultMCPURL,
				"api_base_url":     opsettings.JiraDefaultAPIBaseURL,
				"auth_url":         opsettings.JiraDefaultAuthURL,
			},
		},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// Empty jira config (clearing / unconfigured site) also remains valid.
	emptyRec := doJiraAdminReq(t, srv, http.MethodPut, "/api/v1/admin/server-config", map[string]any{
		"server": map[string]any{
			"jira": map[string]any{},
		},
	})
	require.Equal(t, http.StatusOK, emptyRec.Code, emptyRec.Body.String())
}

func TestJiraAPI_NonInternalWebhookSecretIgnored(t *testing.T) {
	srv, s := testServer(t)
	setExperimentOverrides(t, srv, map[string]bool{experiments.JiraIntegration: true})

	// Seed a non-internal hub-scoped row under JIRA_WEBHOOK_SECRET (as if
	// created through a generic secret API before the first rotate).
	_, err := s.UpsertSecret(context.Background(), &store.Secret{
		ID:             "10000000-0000-4000-8000-000000000099",
		Key:            JiraSecretWebhookSecret,
		EncryptedValue: "not-an-internal-secret-value",
		Scope:          store.ScopeHub,
		ScopeID:        srv.HubID(),
		SecretType:     store.SecretTypeEnvironment,
		Version:        1,
	})
	require.NoError(t, err)

	// GET must treat the non-internal row as not set.
	getRec := doJiraAdminReq(t, srv, http.MethodGet, "/api/v1/jira", nil)
	require.Equal(t, http.StatusOK, getRec.Code)
	var getResp JiraConfigResponse
	require.NoError(t, json.Unmarshal(getRec.Body.Bytes(), &getResp))
	assert.False(t, getResp.WebhookSecretSet, "non-internal secret row must not count as webhook_secret_set")

	// Rotate must NOT copy the non-internal value into JIRA_WEBHOOK_SECRET_PREVIOUS,
	// and must replace JIRA_WEBHOOK_SECRET with a SecretTypeInternal row.
	rotRec := doJiraAdminReq(t, srv, http.MethodPost, "/api/v1/jira/webhook-secret/rotate", nil)
	require.Equal(t, http.StatusOK, rotRec.Code, rotRec.Body.String())
	var rotResp JiraWebhookSecretRotateResponse
	require.NoError(t, json.Unmarshal(rotRec.Body.Bytes(), &rotResp))
	require.NotEmpty(t, rotResp.Secret)
	assert.Nil(t, rotResp.PreviousSecretExpiresAt, "non-internal row must not be copied into _PREVIOUS")

	_, prevErr := s.GetSecret(context.Background(), JiraSecretWebhookSecretPrevious, store.ScopeHub, srv.HubID())
	assert.ErrorIs(t, prevErr, store.ErrNotFound)

	curRow, err := s.GetSecret(context.Background(), JiraSecretWebhookSecret, store.ScopeHub, srv.HubID())
	require.NoError(t, err)
	assert.Equal(t, store.SecretTypeInternal, curRow.SecretType)
}

func TestJiraAPI_TenantInfoRedirectRefused(t *testing.T) {
	resolvedUUID := "bbbbbbbb-cccc-dddd-eeee-ffffffffffff"

	for _, tc := range []struct {
		name      string
		location  string
		wantError string
	}{
		{"off-host redirect", "https://evil.example.com/resolved", "redirect off site host refused"},
		{"downgrade to http redirect", "http://acme.atlassian.net/resolved", "redirect to non-https scheme refused"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := testServer(t)
			setExperimentOverrides(t, srv, map[string]bool{experiments.JiraIntegration: true})

			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/_edge/tenant_info" {
					w.Header().Set("Location", tc.location)
					w.WriteHeader(http.StatusFound)
					return
				}
				// Redirect target serves a valid cloudId JSON payload so that
				// if CheckRedirect were disabled, resolution would succeed and
				// this test would fail.
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"cloudId":"` + resolvedUUID + `"}`))
			}))
			defer ts.Close()
			srv.jiraHTTPClient = jiraRedirectClientToTestServer(ts)

			rec := doJiraAdminReq(t, srv, http.MethodPut, "/api/v1/jira", map[string]any{
				"site_url": "https://acme.atlassian.net",
			})
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

			var resp JiraConfigResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
			assert.Equal(t, "https://acme.atlassian.net", resp.SiteURL)
			assert.Empty(t, resp.CloudID, "redirected lookup must not resolve cloud_id")
			assert.False(t, resp.Readiness.CloudIDResolved)
			assert.Contains(t, resp.CloudIDError, tc.wantError)
		})
	}
}

func TestJiraAPI_MutatingRoutesSessionOnly(t *testing.T) {
	srv, s := testServer(t)
	setExperimentOverrides(t, srv, map[string]bool{experiments.JiraIntegration: true})

	super := hubConfigTokenUser(t, s, "jira-session-only-super", store.SystemRoleSuperAdmin)
	readKey := mintHubConfigToken(t, srv, super, hubBoundary(), "hub_jira:read")

	// Scoped UAT with hub_jira:read is admitted on GET /api/v1/jira.
	rec := doRequestWithToken(t, srv, readKey, http.MethodGet, "/api/v1/jira", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// Scoped UAT is refused with session-only ReasonCredentialManagement on PUT and rotate.
	rec = doRequestWithToken(t, srv, readKey, http.MethodPut, "/api/v1/jira", map[string]any{
		"site_url": "https://acme.atlassian.net",
		"cloud_id": "44444444-5555-6666-7777-888888888888",
	})
	requireSessionOnlyRefusal(t, rec, authzop.ReasonCredentialManagement, "PUT /api/v1/jira")

	rec = doRequestWithToken(t, srv, readKey, http.MethodPost, "/api/v1/jira/webhook-secret/rotate", nil)
	requireSessionOnlyRefusal(t, rec, authzop.ReasonCredentialManagement, "POST /api/v1/jira/webhook-secret/rotate")

	// Interactive session caller succeeds on PUT and rotate.
	rec = doJiraAdminReq(t, srv, http.MethodPut, "/api/v1/jira", map[string]any{
		"site_url": "https://acme.atlassian.net",
		"cloud_id": "44444444-5555-6666-7777-888888888888",
	})
	requireNoSessionOnlyRefusal(t, rec)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	rec = doJiraAdminReq(t, srv, http.MethodPost, "/api/v1/jira/webhook-secret/rotate", nil)
	requireNoSessionOnlyRefusal(t, rec)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
}

func TestJiraAPI_ServerConfigPartialPUTPreservesUnsentFields(t *testing.T) {
	srv, _ := testServer(t)
	setExperimentOverrides(t, srv, map[string]bool{experiments.JiraIntegration: true})
	require.NotNil(t, srv.GetOperationalSettings())

	validUUID := "55555555-6666-7777-8888-999999999999"
	seedRec := doJiraAdminReq(t, srv, http.MethodPut, "/api/v1/admin/server-config", map[string]any{
		"server": map[string]any{
			"jira": map[string]any{
				"site_url":         "https://acme.atlassian.net",
				"cloud_id":         validUUID,
				"webhooks_enabled": true,
				"mcp_enabled":      false,
				"mcp_url":          "https://mcp.atlassian.com/v2/mcp",
			},
		},
	})
	require.Equal(t, http.StatusOK, seedRec.Code, seedRec.Body.String())

	// Partial PUT touching only mcp_enabled must preserve all unsent fields.
	partRec := doJiraAdminReq(t, srv, http.MethodPut, "/api/v1/admin/server-config", map[string]any{
		"server": map[string]any{
			"jira": map[string]any{
				"mcp_enabled": true,
			},
		},
	})
	require.Equal(t, http.StatusOK, partRec.Code, partRec.Body.String())

	// Apply the updated operational settings snapshot (setExperimentOverrides
	// constructs ops without wiring SetOnChange) and verify both snapshot and GET.
	snap := srv.GetOperationalSettings().Snapshot()
	ApplySnapshot(srv, snap)

	getRec := doJiraAdminReq(t, srv, http.MethodGet, "/api/v1/jira", nil)
	require.Equal(t, http.StatusOK, getRec.Code, getRec.Body.String())
	var resp JiraConfigResponse
	require.NoError(t, json.Unmarshal(getRec.Body.Bytes(), &resp))
	assert.Equal(t, "https://acme.atlassian.net", resp.SiteURL)
	assert.Equal(t, validUUID, resp.CloudID)
	assert.True(t, resp.WebhooksEnabled, "unsent webhooks_enabled must be preserved")
	assert.True(t, resp.MCPEnabled, "sent mcp_enabled must be updated")
	assert.Equal(t, "https://mcp.atlassian.com/v2/mcp", resp.MCPURL)
}

func TestJiraAPI_PutNormalizesStoredValuesAndMapsInvalidStoredTo422(t *testing.T) {
	canonicalUUID := "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"

	cases := []struct {
		name     string
		initial  JiraServerConfig
		putBody  map[string]any
		wantSite string
		wantID   string
		wantMCP  string
	}{
		{
			name: "stored site_url trailing slash via CLI partial PUT",
			initial: JiraServerConfig{
				SiteURL: "https://acme.atlassian.net/",
				CloudID: canonicalUUID,
			},
			putBody:  map[string]any{"mcp_enabled": true},
			wantSite: "https://acme.atlassian.net",
			wantID:   canonicalUUID,
			wantMCP:  opsettings.JiraDefaultMCPURL,
		},
		{
			name: "stored site_url trailing slash via web PUT",
			initial: JiraServerConfig{
				SiteURL: "https://acme.atlassian.net/",
				CloudID: canonicalUUID,
			},
			putBody:  map[string]any{"site_url": "https://acme.atlassian.net/", "webhooks_enabled": true, "mcp_enabled": true},
			wantSite: "https://acme.atlassian.net",
			wantID:   canonicalUUID,
			wantMCP:  opsettings.JiraDefaultMCPURL,
		},
		{
			name: "stored mcp_url trailing slash via CLI partial PUT",
			initial: JiraServerConfig{
				SiteURL: "https://acme.atlassian.net",
				CloudID: canonicalUUID,
				MCPURL:  "https://mcp.atlassian.com/v2/mcp/",
			},
			putBody:  map[string]any{"webhooks_enabled": true},
			wantSite: "https://acme.atlassian.net",
			wantID:   canonicalUUID,
			wantMCP:  "https://mcp.atlassian.com/v2/mcp",
		},
		{
			name: "stored mcp_url trailing slash via web PUT",
			initial: JiraServerConfig{
				SiteURL: "https://acme.atlassian.net",
				CloudID: canonicalUUID,
				MCPURL:  "https://mcp.atlassian.com/v2/mcp/",
			},
			putBody:  map[string]any{"site_url": "https://acme.atlassian.net", "mcp_enabled": true, "webhooks_enabled": false},
			wantSite: "https://acme.atlassian.net",
			wantID:   canonicalUUID,
			wantMCP:  "https://mcp.atlassian.com/v2/mcp",
		},
		{
			name: "stored uppercase cloud_id via CLI partial PUT",
			initial: JiraServerConfig{
				SiteURL: "https://acme.atlassian.net",
				CloudID: strings.ToUpper(canonicalUUID),
			},
			putBody:  map[string]any{"mcp_enabled": true},
			wantSite: "https://acme.atlassian.net",
			wantID:   canonicalUUID,
			wantMCP:  opsettings.JiraDefaultMCPURL,
		},
		{
			name: "stored uppercase cloud_id via web PUT",
			initial: JiraServerConfig{
				SiteURL: "https://acme.atlassian.net",
				CloudID: strings.ToUpper(canonicalUUID),
			},
			putBody:  map[string]any{"site_url": "https://acme.atlassian.net", "webhooks_enabled": true, "mcp_enabled": false},
			wantSite: "https://acme.atlassian.net",
			wantID:   canonicalUUID,
			wantMCP:  opsettings.JiraDefaultMCPURL,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := testServer(t)
			setExperimentOverrides(t, srv, map[string]bool{experiments.JiraIntegration: true})
			srv.mu.Lock()
			srv.config.JiraConfig = tc.initial
			srv.mu.Unlock()

			rec := doJiraAdminReq(t, srv, http.MethodPut, "/api/v1/jira", tc.putBody)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

			var resp JiraConfigResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
			assert.Equal(t, tc.wantSite, resp.SiteURL)
			assert.Equal(t, tc.wantID, resp.CloudID)
			assert.Equal(t, tc.wantMCP, resp.MCPURL)
		})
	}

	t.Run("truly invalid http stored value returns 422 naming field", func(t *testing.T) {
		srv, _ := testServer(t)
		setExperimentOverrides(t, srv, map[string]bool{experiments.JiraIntegration: true})
		srv.mu.Lock()
		srv.config.JiraConfig = JiraServerConfig{
			SiteURL: "https://acme.atlassian.net",
			CloudID: canonicalUUID,
			AuthURL: "http://auth.atlassian.com",
		}
		srv.mu.Unlock()

		rec := doJiraAdminReq(t, srv, http.MethodPut, "/api/v1/jira", map[string]any{"mcp_enabled": true})
		require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "auth_url")
	})

	t.Run("file mode without OperationalSettings still enforces handler 422 guard naming field", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		srv, _ := testServer(t)
		srv.SetOperationalSettings(nil)
		require.Nil(t, srv.GetOperationalSettings(), "test must exercise file/YAML mode where handler guard is the only check")
		setExperimentOverrides(t, srv, map[string]bool{experiments.JiraIntegration: true})
		srv.mu.Lock()
		srv.config.JiraConfig = JiraServerConfig{
			SiteURL: "https://acme.atlassian.net",
			CloudID: canonicalUUID,
			AuthURL: "http://auth.atlassian.com",
		}
		srv.mu.Unlock()

		rec := doJiraAdminReq(t, srv, http.MethodPut, "/api/v1/jira", map[string]any{"mcp_enabled": true})
		require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())

		var errResp struct {
			Error struct {
				Code    string         `json:"code"`
				Message string         `json:"message"`
				Details map[string]any `json:"details"`
			} `json:"error"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
		assert.Equal(t, ErrCodeValidationError, errResp.Error.Code)
		assert.Equal(t, "auth_url", errResp.Error.Details["field"])

		// Verify in-memory config was not mutated when the 422 guard rejected the update.
		srv.mu.RLock()
		assert.False(t, srv.config.JiraConfig.MCPEnabled)
		srv.mu.RUnlock()
	})
}
