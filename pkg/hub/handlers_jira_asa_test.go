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
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/authzop"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/jiraapp"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type jiraASATestRT func(*http.Request) (*http.Response, error)

func (f jiraASATestRT) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func jiraASARedirectClient(ts *httptest.Server) *http.Client {
	target, _ := url.Parse(ts.URL)
	base := ts.Client().Transport
	return &http.Client{
		Transport: jiraASATestRT(func(req *http.Request) (*http.Response, error) {
			cloned := req.Clone(req.Context())
			cloned.URL.Scheme = target.Scheme
			cloned.URL.Host = target.Host
			cloned.Host = target.Host
			return base.RoundTrip(cloned)
		}),
	}
}

func doJiraASAAdminReq(t *testing.T, srv *Server, method, path string, body any, headers ...[2]string) *httptest.ResponseRecorder {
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
	for _, h := range headers {
		req.Header.Set(h[0], h[1])
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

type fakeAtlassianServer struct {
	mu           sync.Mutex
	mintStatus   int
	mintErr      string
	accessToken  string
	scopes       string
	myselfStatus int
	accountID    string
	displayName  string
	mcpStatus    map[string]int
	mintCalls    int
	myselfCalls  int
	mcpCalls     int
}

func newFakeAtlassianServer(t *testing.T) (*fakeAtlassianServer, *httptest.Server) {
	t.Helper()
	f := &fakeAtlassianServer{
		mintStatus:   http.StatusOK,
		accessToken:  "minted-access-token-secret-xyz",
		scopes:       "read:jira-work write:jira-work read:jira-user",
		myselfStatus: http.StatusOK,
		accountID:    "712020:asa-eng-1",
		displayName:  "Scion Eng ASA",
		mcpStatus:    map[string]int{},
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()

		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/oauth/token":
			f.mintCalls++
			w.Header().Set("Content-Type", "application/json")
			if f.mintStatus != http.StatusOK {
				w.WriteHeader(f.mintStatus)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"error":             f.mintErr,
					"error_description": "rejected by fake atlassian",
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": f.accessToken,
				"token_type":   "Bearer",
				"expires_in":   3600,
				"scope":        f.scopes,
			})

		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/rest/api/3/myself"):
			f.myselfCalls++
			w.Header().Set("Content-Type", "application/json")
			if f.myselfStatus != http.StatusOK {
				w.WriteHeader(f.myselfStatus)
				_ = json.NewEncoder(w).Encode(map[string]any{"message": "unauthorized"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"accountId":   f.accountID,
				"displayName": f.displayName,
				"accountType": "app",
				"active":      true,
			})

		case r.Method == http.MethodPost && r.URL.Path == "/v2/mcp":
			f.mcpCalls++
			auth := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			status := http.StatusOK
			if code, ok := f.mcpStatus[auth]; ok {
				status = code
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			if status == http.StatusOK {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      1,
					"result":  map[string]any{"protocolVersion": "2025-03-26"},
				})
			}

		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(ts.Close)
	return f, ts
}

func configureJiraTestSite(srv *Server, ts *httptest.Server) {
	srv.mu.Lock()
	srv.config.JiraConfig = JiraServerConfig{
		SiteURL: "https://acme.atlassian.net",
		CloudID: "11111111-2222-3333-4444-555555555555",
	}
	srv.jiraHTTPClient = jiraASARedirectClient(ts)
	srv.mu.Unlock()
}

func TestJiraASAAPI_ExperimentOffReturns404(t *testing.T) {
	srv, _ := testServer(t)
	id := uuid.New().String()

	for _, tc := range []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodGet, "/api/v1/jira/service-accounts", nil},
		{http.MethodPost, "/api/v1/jira/service-accounts", map[string]any{"name": "a", "client_id": "c", "client_secret": "s"}},
		{http.MethodPut, "/api/v1/jira/service-accounts/" + id, map[string]any{"name": "b"}},
		{http.MethodDelete, "/api/v1/jira/service-accounts/" + id, nil},
		{http.MethodPost, "/api/v1/jira/service-accounts/" + id + "/verify", nil},
	} {
		rec := doJiraASAAdminReq(t, srv, tc.method, tc.path, tc.body)
		assert.Equal(t, http.StatusNotFound, rec.Code, "%s %s should return 404 when hub.jira_integration is off", tc.method, tc.path)
	}
}

func TestJiraASAAPI_AgentIdentityRefused(t *testing.T) {
	srv, s := testServer(t)
	setExperimentOverrides(t, srv, map[string]bool{experiments.JiraIntegration: true})

	ctx := context.Background()
	proj := &store.Project{ID: uuid.New().String(), Name: "jira-asa-proj", Slug: "jira-asa-proj"}
	require.NoError(t, s.CreateProject(ctx, proj))
	agent := &store.Agent{ID: uuid.New().String(), Name: "jira-asa-agent", Slug: "jira-asa-agent", ProjectID: proj.ID, Phase: "running"}
	require.NoError(t, s.CreateAgent(ctx, agent))
	tok, err := srv.agentTokenService.GenerateAgentToken(agent.ID, proj.ID, []AgentTokenScope{ScopeAgentStatusUpdate}, nil)
	require.NoError(t, err)

	id := uuid.New().String()
	for _, tc := range []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodGet, "/api/v1/jira/service-accounts", nil},
		{http.MethodPost, "/api/v1/jira/service-accounts", map[string]any{"name": "a", "client_id": "c", "client_secret": "s"}},
		{http.MethodPut, "/api/v1/jira/service-accounts/" + id, map[string]any{"name": "b"}},
		{http.MethodDelete, "/api/v1/jira/service-accounts/" + id, nil},
		{http.MethodPost, "/api/v1/jira/service-accounts/" + id + "/verify", nil},
	} {
		rec := doRequestWithToken(t, srv, tok, tc.method, tc.path, tc.body)
		assert.Equal(t, http.StatusForbidden, rec.Code, "%s %s must refuse agent identity", tc.method, tc.path)
	}
}

func TestJiraASAAPI_MutatingRoutesSessionOnly(t *testing.T) {
	srv, s := testServer(t)
	setExperimentOverrides(t, srv, map[string]bool{experiments.JiraIntegration: true})
	_, ts := newFakeAtlassianServer(t)
	configureJiraTestSite(srv, ts)

	ctx := context.Background()
	admin := &store.User{
		ID:          "user-jira-asa-admin",
		Email:       "jira-asa-admin@example.com",
		DisplayName: "Jira ASA Admin",
		Role:        store.UserRoleAdmin,
		Status:      "active",
	}
	require.NoError(t, s.CreateUser(ctx, admin))
	_, readKey, err := srv.userTokenService.CreateToken(ctx, admin.ID, "jira-read-uat", "", []string{"hub_jira:read"}, nil)
	require.NoError(t, err)

	// Scoped UAT with hub_jira:read is admitted on GET /api/v1/jira/service-accounts.
	rec := doRequestWithToken(t, srv, readKey, http.MethodGet, "/api/v1/jira/service-accounts", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// Every mutating ASA route must refuse non-session tokens with ReasonCredentialManagement.
	id := uuid.New().String()
	for _, tc := range []struct {
		method string
		path   string
		body   any
		label  string
	}{
		{http.MethodPost, "/api/v1/jira/service-accounts", map[string]any{"name": "a", "client_id": "c", "client_secret": "s"}, "POST /api/v1/jira/service-accounts"},
		{http.MethodPut, "/api/v1/jira/service-accounts/" + id, map[string]any{"name": "b"}, "PUT /api/v1/jira/service-accounts/{id}"},
		{http.MethodDelete, "/api/v1/jira/service-accounts/" + id, nil, "DELETE /api/v1/jira/service-accounts/{id}"},
		{http.MethodPost, "/api/v1/jira/service-accounts/" + id + "/verify", nil, "POST /api/v1/jira/service-accounts/{id}/verify"},
	} {
		rec := doRequestWithToken(t, srv, readKey, tc.method, tc.path, tc.body)
		requireSessionOnlyRefusal(t, rec, authzop.ReasonCredentialManagement, tc.label)
	}
}

func TestJiraASAAPI_CRUDAndVerify(t *testing.T) {
	srv, _ := testServer(t)
	setExperimentOverrides(t, srv, map[string]bool{experiments.JiraIntegration: true})
	fake, ts := newFakeAtlassianServer(t)

	// Without a configured Jira site cloud_id, POST fails with 422 jira_site_not_configured.
	rec := doJiraASAAdminReq(t, srv, http.MethodPost, "/api/v1/jira/service-accounts", map[string]any{
		"name":          "eng-agents",
		"client_id":     "cid-eng",
		"client_secret": "super-secret-oauth-1",
	})
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), ErrCodeJiraSiteNotConfigured)

	configureJiraTestSite(srv, ts)

	// Mint failure returns 422 asa_auth_failed and writes no secrets or rows.
	fake.mu.Lock()
	fake.mintStatus = http.StatusUnauthorized
	fake.mintErr = "invalid_client"
	fake.mu.Unlock()

	rec = doJiraASAAdminReq(t, srv, http.MethodPost, "/api/v1/jira/service-accounts", map[string]any{
		"name":          "bad-asa",
		"client_id":     "cid-bad",
		"client_secret": "wrong-secret-value-999",
	})
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), jiraapp.ErrCodeASAAuthFailed)
	assert.NotContains(t, rec.Body.String(), "wrong-secret-value-999")

	// Happy path POST with both MCP keys; read key fails MCP probe with 401 (non-blocking).
	const (
		clientSecret1 = "oauth-client-secret-value-111"
		mcpKey1       = "mcp-rw-api-key-value-222"
		mcpReadKey1   = "mcp-ro-api-key-value-333"
	)
	fake.mu.Lock()
	fake.mintStatus = http.StatusOK
	fake.mintErr = ""
	fake.mcpStatus[mcpKey1] = http.StatusOK
	fake.mcpStatus[mcpReadKey1] = http.StatusUnauthorized
	fake.mu.Unlock()

	rec = doJiraASAAdminReq(t, srv, http.MethodPost, "/api/v1/jira/service-accounts", map[string]any{
		"name":             "eng-agents",
		"client_id":        "cid-eng",
		"client_secret":    clientSecret1,
		"mcp_api_key":      mcpKey1,
		"mcp_read_api_key": mcpReadKey1,
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	rawCreate := rec.Body.String()
	for _, secret := range []string{clientSecret1, mcpKey1, mcpReadKey1, fake.accessToken} {
		assert.NotContains(t, rawCreate, secret, "create response must never leak secret")
	}

	var created JiraServiceAccountResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created))
	assert.NotEmpty(t, created.ID)
	assert.Equal(t, "eng-agents", created.Name)
	assert.Equal(t, "cid-eng", created.ClientID)
	assert.Equal(t, "712020:asa-eng-1", created.AccountID)
	assert.Equal(t, "Scion Eng ASA", created.DisplayName)
	assert.Equal(t, []string{"read:jira-work", "write:jira-work", "read:jira-user"}, created.GrantedScopes)
	assert.True(t, created.MCPKeyPresent)
	assert.True(t, created.MCPReadKeyPresent)
	require.NotNil(t, created.MCPKeySetAt)
	require.NotNil(t, created.MCPReadKeySetAt)
	assert.Equal(t, store.JiraASAStateOK, created.Status.State)
	require.NotNil(t, created.Status.MCPOK)
	assert.True(t, *created.Status.MCPOK)
	require.NotNil(t, created.Status.MCPReadOK)
	assert.False(t, *created.Status.MCPReadOK)
	assert.Equal(t, jiraapp.ErrCodeMCPAuthFailed, created.Status.MCPErrorCode)
	assert.Equal(t, 0, created.AssignedProjectCount)
	assert.Empty(t, created.AssignedProjects)

	ctx := context.Background()
	assert.True(t, srv.HasJiraASASecret(ctx, created.ID, JiraASASecretFieldClientSecret))
	assert.True(t, srv.HasJiraASASecret(ctx, created.ID, JiraASASecretFieldMCPAPIKey))
	assert.True(t, srv.HasJiraASASecret(ctx, created.ID, JiraASASecretFieldMCPReadAPIKey))

	// GET list never leaks secrets and returns stable empty assigned_projects.
	listRec := doJiraASAAdminReq(t, srv, http.MethodGet, "/api/v1/jira/service-accounts", nil)
	require.Equal(t, http.StatusOK, listRec.Code, listRec.Body.String())
	for _, secret := range []string{clientSecret1, mcpKey1, mcpReadKey1, fake.accessToken} {
		assert.NotContains(t, listRec.Body.String(), secret)
	}
	var listed JiraServiceAccountListResponse
	require.NoError(t, json.Unmarshal(listRec.Body.Bytes(), &listed))
	require.Equal(t, 1, listed.Total)
	require.Len(t, listed.ServiceAccounts, 1)
	assert.Equal(t, created.ID, listed.ServiceAccounts[0].ID)

	// Duplicate name -> 409 asa_name_conflict.
	dupNameRec := doJiraASAAdminReq(t, srv, http.MethodPost, "/api/v1/jira/service-accounts", map[string]any{
		"name":          "eng-agents",
		"client_id":     "cid-other",
		"client_secret": "other-secret",
	})
	require.Equal(t, http.StatusConflict, dupNameRec.Code, dupNameRec.Body.String())
	assert.Contains(t, dupNameRec.Body.String(), ErrCodeJiraASANameConflict)

	// Duplicate account_id -> 409 asa_account_id_conflict.
	dupAcctRec := doJiraASAAdminReq(t, srv, http.MethodPost, "/api/v1/jira/service-accounts", map[string]any{
		"name":          "eng-agents-2",
		"client_id":     "cid-other",
		"client_secret": "other-secret",
	})
	require.Equal(t, http.StatusConflict, dupAcctRec.Code, dupAcctRec.Body.String())
	assert.Contains(t, dupAcctRec.Body.String(), ErrCodeJiraASAAccountIDConflict)

	// PUT optimistic concurrency conflict via body.updated and If-Unmodified-Since.
	stale := created.Updated.Add(-1 * time.Minute)
	conflictRec := doJiraASAAdminReq(t, srv, http.MethodPut, "/api/v1/jira/service-accounts/"+created.ID, map[string]any{
		"name":    "eng-renamed",
		"updated": stale,
	})
	require.Equal(t, http.StatusConflict, conflictRec.Code, conflictRec.Body.String())
	assert.Contains(t, conflictRec.Body.String(), ErrCodeJiraASAVersionConflict)

	hdrConflictRec := doJiraASAAdminReq(t, srv, http.MethodPut, "/api/v1/jira/service-accounts/"+created.ID, map[string]any{
		"name": "eng-renamed",
	}, [2]string{"If-Unmodified-Since", stale.Format(time.RFC3339Nano)})
	require.Equal(t, http.StatusConflict, hdrConflictRec.Code, hdrConflictRec.Body.String())
	assert.Contains(t, hdrConflictRec.Body.String(), ErrCodeJiraASAVersionConflict)

	// PUT with credentials belonging to a different account_id -> 409 asa_account_id_mismatch.
	fake.mu.Lock()
	fake.accountID = "712020:different-asa-99"
	fake.mu.Unlock()
	mismatchRec := doJiraASAAdminReq(t, srv, http.MethodPut, "/api/v1/jira/service-accounts/"+created.ID, map[string]any{
		"client_secret": "different-asa-secret",
		"updated":       created.Updated,
	})
	require.Equal(t, http.StatusConflict, mismatchRec.Code, mismatchRec.Body.String())
	assert.Contains(t, mismatchRec.Body.String(), ErrCodeJiraASAAccountIDMismatch)

	// PUT rename + rotate client_secret + clear mcp_read_api_key.
	fake.mu.Lock()
	fake.accountID = "712020:asa-eng-1"
	fake.displayName = "Scion Eng ASA v2"
	fake.scopes = "read:jira-work read:jira-user"
	fake.mu.Unlock()

	const clientSecret2 = "oauth-client-secret-rotated-444"
	updRec := doJiraASAAdminReq(t, srv, http.MethodPut, "/api/v1/jira/service-accounts/"+created.ID, map[string]any{
		"name":                   "eng-agents-v2",
		"client_secret":          clientSecret2,
		"clear_mcp_read_api_key": true,
		"updated":                created.Updated,
	})
	require.Equal(t, http.StatusOK, updRec.Code, updRec.Body.String())
	assert.NotContains(t, updRec.Body.String(), clientSecret2)
	var updated JiraServiceAccountResponse
	require.NoError(t, json.Unmarshal(updRec.Body.Bytes(), &updated))
	assert.Equal(t, "eng-agents-v2", updated.Name)
	assert.Equal(t, "Scion Eng ASA v2", updated.DisplayName)
	assert.Equal(t, []string{"read:jira-work", "read:jira-user"}, updated.GrantedScopes)
	assert.True(t, updated.MCPKeyPresent)
	assert.False(t, updated.MCPReadKeyPresent)
	assert.Nil(t, updated.MCPReadKeySetAt)
	assert.Nil(t, updated.Status.MCPReadOK)
	assert.False(t, srv.HasJiraASASecret(ctx, created.ID, JiraASASecretFieldMCPReadAPIKey))
	assert.True(t, updated.Updated.After(created.Updated))

	// POST /verify refreshes status/display_name/scopes without changing updated.
	fake.mu.Lock()
	fake.displayName = "Scion Eng ASA Verified"
	fake.scopes = "read:jira-work write:jira-work read:jira-user"
	fake.mu.Unlock()

	verRec := doJiraASAAdminReq(t, srv, http.MethodPost, "/api/v1/jira/service-accounts/"+created.ID+"/verify", nil)
	require.Equal(t, http.StatusOK, verRec.Code, verRec.Body.String())
	var verified JiraServiceAccountResponse
	require.NoError(t, json.Unmarshal(verRec.Body.Bytes(), &verified))
	assert.Equal(t, store.JiraASAStateOK, verified.Status.State)
	assert.Equal(t, "Scion Eng ASA Verified", verified.DisplayName)
	assert.Equal(t, []string{"read:jira-work", "write:jira-work", "read:jira-user"}, verified.GrantedScopes)
	assert.True(t, verified.Updated.Equal(updated.Updated), "verify must preserve updated timestamp")

	// POST /verify when Atlassian returns a different account_id -> status auth_failed, account_id NOT re-pointed.
	fake.mu.Lock()
	fake.accountID = "712020:hijacked-other-account"
	fake.mu.Unlock()

	verMismatchRec := doJiraASAAdminReq(t, srv, http.MethodPost, "/api/v1/jira/service-accounts/"+created.ID+"/verify", nil)
	require.Equal(t, http.StatusOK, verMismatchRec.Code, verMismatchRec.Body.String())
	var verMismatch JiraServiceAccountResponse
	require.NoError(t, json.Unmarshal(verMismatchRec.Body.Bytes(), &verMismatch))
	assert.Equal(t, store.JiraASAStateAuthFailed, verMismatch.Status.State)
	assert.Equal(t, ErrCodeJiraASAAccountIDMismatch, verMismatch.Status.LastErrorCode)
	assert.Equal(t, "712020:asa-eng-1", verMismatch.AccountID, "verify must not silently re-point account_id")

	// DELETE invalid force param -> 400.
	badDelRec := doJiraASAAdminReq(t, srv, http.MethodDelete, "/api/v1/jira/service-accounts/"+created.ID+"?force=notabool", nil)
	assert.Equal(t, http.StatusBadRequest, badDelRec.Code)

	// DELETE removes row and all hub-scoped secrets.
	delRec := doJiraASAAdminReq(t, srv, http.MethodDelete, "/api/v1/jira/service-accounts/"+created.ID+"?force=true", nil)
	require.Equal(t, http.StatusNoContent, delRec.Code, delRec.Body.String())
	assert.False(t, srv.HasJiraASASecret(ctx, created.ID, JiraASASecretFieldClientSecret))
	assert.False(t, srv.HasJiraASASecret(ctx, created.ID, JiraASASecretFieldMCPAPIKey))
	assert.False(t, srv.HasJiraASASecret(ctx, created.ID, JiraASASecretFieldMCPReadAPIKey))

	// Deleting again returns 404.
	delAgainRec := doJiraASAAdminReq(t, srv, http.MethodDelete, "/api/v1/jira/service-accounts/"+created.ID, nil)
	assert.Equal(t, http.StatusNotFound, delAgainRec.Code)
}
