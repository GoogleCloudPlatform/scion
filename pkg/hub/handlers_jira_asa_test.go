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
	"errors"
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
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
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
	// Optional hook invoked on /oauth/token before responding so concurrency
	// tests can pause a request mid-flight while a competing request commits.
	onMint func()
	// Optional per-client_secret mint handler override (returns HTTP status and
	// optional OAuth error code when non-zero).
	onMintSecret func(clientSecret string) (status int, oauthErr string)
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
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/oauth/token":
			var formBody struct {
				ClientSecret string `json:"client_secret"`
			}
			_ = json.NewDecoder(r.Body).Decode(&formBody)
			f.mu.Lock()
			f.mintCalls++
			hook := f.onMint
			secretHook := f.onMintSecret
			f.mu.Unlock()
			if hook != nil {
				hook()
			}
			if secretHook != nil {
				if st, oerr := secretHook(formBody.ClientSecret); st != 0 {
					w.Header().Set("Content-Type", "application/json")
					if st != http.StatusOK {
						w.WriteHeader(st)
						_ = json.NewEncoder(w).Encode(map[string]any{
							"error":             oerr,
							"error_description": "rejected by fake atlassian",
						})
						return
					}
					f.mu.Lock()
					tok, sc := f.accessToken, f.scopes
					f.mu.Unlock()
					_ = json.NewEncoder(w).Encode(map[string]any{
						"access_token": tok,
						"token_type":   "Bearer",
						"expires_in":   3600,
						"scope":        sc,
					})
					return
				}
			}
			f.mu.Lock()
			defer f.mu.Unlock()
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
			f.mu.Lock()
			defer f.mu.Unlock()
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
			f.mu.Lock()
			defer f.mu.Unlock()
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
	tok, cred, err := srv.GetAgentTokenService().SignAgentToken(AgentTokenGrant{
		AgentID:   agent.ID,
		ProjectID: proj.ID,
		Scopes:    []AgentTokenScope{ScopeAgentStatusUpdate},
	}, "run-jira-asa-1")
	require.NoError(t, err)
	require.NoError(t, s.CreateAgentCredential(ctx, cred))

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

	super := hubConfigTokenUser(t, s, "jira-asa-session-only-super", store.SystemRoleSuperAdmin)
	readKey := mintHubConfigToken(t, srv, super, hubBoundary(), "hub_jira:read")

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

	// PUT optimistic concurrency: missing updated returns 422 updated_required
	// (If-Unmodified-Since is not accepted), and stale updated returns 409 version_conflict.
	stale := created.Updated.Add(-1 * time.Minute)
	missingUpdRec := doJiraASAAdminReq(t, srv, http.MethodPut, "/api/v1/jira/service-accounts/"+created.ID, map[string]any{
		"name": "eng-renamed",
	}, [2]string{"If-Unmodified-Since", created.Updated.Format(time.RFC3339Nano)})
	require.Equal(t, http.StatusUnprocessableEntity, missingUpdRec.Code, missingUpdRec.Body.String())
	assert.Contains(t, missingUpdRec.Body.String(), ErrCodeJiraASAUpdatedRequired)

	conflictRec := doJiraASAAdminReq(t, srv, http.MethodPut, "/api/v1/jira/service-accounts/"+created.ID, map[string]any{
		"name":    "eng-renamed",
		"updated": stale,
	})
	require.Equal(t, http.StatusConflict, conflictRec.Code, conflictRec.Body.String())
	assert.Contains(t, conflictRec.Body.String(), ErrCodeJiraASAVersionConflict)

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
	storedSecretAfterMismatch, err := srv.loadJiraASAClientSecret(ctx, created.ID)
	require.NoError(t, err)
	assert.Equal(t, clientSecret1, storedSecretAfterMismatch, "account_id mismatch must leave stored client_secret unchanged")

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

func TestJiraASAAPI_ConcurrentPutAgainstDeleteLeavesNoOrphanSecrets(t *testing.T) {
	srv, _ := testServer(t)
	setExperimentOverrides(t, srv, map[string]bool{experiments.JiraIntegration: true})
	fake, ts := newFakeAtlassianServer(t)
	configureJiraTestSite(srv, ts)

	rec := doJiraASAAdminReq(t, srv, http.MethodPost, "/api/v1/jira/service-accounts", map[string]any{
		"name":          "eng-del-race",
		"client_id":     "cid-race",
		"client_secret": "initial-secret-1",
		"mcp_api_key":   "initial-mcp-1",
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var created JiraServiceAccountResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created))

	mintEntered := make(chan struct{})
	mintRelease := make(chan struct{})
	fake.mu.Lock()
	fake.onMint = func() {
		close(mintEntered)
		<-mintRelease
	}
	fake.mu.Unlock()

	putDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		putDone <- doJiraASAAdminReq(t, srv, http.MethodPut, "/api/v1/jira/service-accounts/"+created.ID, map[string]any{
			"client_secret": "rotated-secret-after-delete",
			"mcp_api_key":   "rotated-mcp-after-delete",
			"updated":       created.Updated,
		})
	}()

	// Wait until PUT has loaded the row and is blocked in Atlassian mint.
	<-mintEntered

	// Commit DELETE while PUT is in flight.
	delRec := doJiraASAAdminReq(t, srv, http.MethodDelete, "/api/v1/jira/service-accounts/"+created.ID, nil)
	require.Equal(t, http.StatusNoContent, delRec.Code, delRec.Body.String())

	// Release PUT; it must re-check under the lock, return 404, and write no secrets.
	close(mintRelease)
	putRec := <-putDone
	assert.Equal(t, http.StatusNotFound, putRec.Code, putRec.Body.String())

	ctx := context.Background()
	assert.False(t, srv.HasJiraASASecret(ctx, created.ID, JiraASASecretFieldClientSecret))
	assert.False(t, srv.HasJiraASASecret(ctx, created.ID, JiraASASecretFieldMCPAPIKey))
	assert.False(t, srv.HasJiraASASecret(ctx, created.ID, JiraASASecretFieldMCPReadAPIKey))
}

func TestJiraASAAPI_ConcurrentPutConflictLeavesLoserSecretsUnapplied(t *testing.T) {
	srv, _ := testServer(t)
	setExperimentOverrides(t, srv, map[string]bool{experiments.JiraIntegration: true})
	fake, ts := newFakeAtlassianServer(t)
	configureJiraTestSite(srv, ts)

	rec := doJiraASAAdminReq(t, srv, http.MethodPost, "/api/v1/jira/service-accounts", map[string]any{
		"name":          "eng-put-race",
		"client_id":     "cid-put-race",
		"client_secret": "original-secret",
		"mcp_api_key":   "original-mcp",
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var created JiraServiceAccountResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created))

	mintEntered := make(chan struct{})
	mintRelease := make(chan struct{})
	fake.mu.Lock()
	fake.onMint = func() {
		close(mintEntered)
		<-mintRelease
	}
	fake.mu.Unlock()

	// Loser PUT rotates client_secret and clears mcp_api_key; blocks on Atlassian mint.
	loserDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		loserDone <- doJiraASAAdminReq(t, srv, http.MethodPut, "/api/v1/jira/service-accounts/"+created.ID, map[string]any{
			"client_secret":     "loser-rotated-secret",
			"clear_mcp_api_key": true,
			"updated":           created.Updated,
		})
	}()

	<-mintEntered

	// Winner PUT updates name and rotates mcp_api_key without OAuth call.
	winRec := doJiraASAAdminReq(t, srv, http.MethodPut, "/api/v1/jira/service-accounts/"+created.ID, map[string]any{
		"name":        "eng-put-winner",
		"mcp_api_key": "winner-mcp-key",
		"updated":     created.Updated,
	})
	require.Equal(t, http.StatusOK, winRec.Code, winRec.Body.String())

	// Release loser PUT; it must fail with 409 version_conflict without touching secrets.
	close(mintRelease)
	loserRec := <-loserDone
	require.Equal(t, http.StatusConflict, loserRec.Code, loserRec.Body.String())
	assert.Contains(t, loserRec.Body.String(), ErrCodeJiraASAVersionConflict)

	ctx := context.Background()
	gotClientSecret, err := srv.loadJiraASAClientSecret(ctx, created.ID)
	require.NoError(t, err)
	assert.Equal(t, "original-secret", gotClientSecret, "losing PUT must not overwrite client_secret")

	gotMCPKey, err := srv.loadJiraASAMCPKey(ctx, created.ID, JiraASASecretFieldMCPAPIKey)
	require.NoError(t, err)
	assert.Equal(t, "winner-mcp-key", gotMCPKey, "losing PUT must not clear winner's mcp_api_key")
}

func TestJiraASAAPI_PutDoesNotRevertNewerStatusOrDecreaseCheckedAt(t *testing.T) {
	t.Run("OAuth-changing PUT does not revert newer auth_failed status", func(t *testing.T) {
		srv, s := testServer(t)
		setExperimentOverrides(t, srv, map[string]bool{experiments.JiraIntegration: true})
		fake, ts := newFakeAtlassianServer(t)
		configureJiraTestSite(srv, ts)

		t0 := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
		t1 := t0.Add(5 * time.Minute)
		t2 := t0.Add(10 * time.Minute)
		var clockMu sync.Mutex
		now := t0
		srv.jiraNowFn = func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return now
		}

		rec := doJiraASAAdminReq(t, srv, http.MethodPost, "/api/v1/jira/service-accounts", map[string]any{
			"name":          "eng-status-race",
			"client_id":     "cid-status",
			"client_secret": "secret-1",
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var created JiraServiceAccountResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created))

		mintEntered := make(chan struct{})
		mintRelease := make(chan struct{})
		fake.mu.Lock()
		fake.onMint = func() {
			close(mintEntered)
			<-mintRelease
		}
		fake.mu.Unlock()

		putDone := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			putDone <- doJiraASAAdminReq(t, srv, http.MethodPut, "/api/v1/jira/service-accounts/"+created.ID, map[string]any{
				"client_secret": "secret-2",
				"updated":       created.Updated,
			})
		}()

		<-mintEntered

		// Simulate a concurrent status writer recording auth_failed at a newer checked_at (t2).
		applied, err := s.UpdateJiraServiceAccountStatus(context.Background(), created.ID, store.JiraServiceAccountStatusUpdate{
			Status: store.JiraServiceAccountStatus{
				State:         store.JiraASAStateAuthFailed,
				LastErrorCode: jiraapp.ErrCodeASAAuthFailed,
			},
			CheckedAt: t2,
		})
		require.NoError(t, err)
		require.True(t, applied)

		// Advance PUT's clock only to t1 (< t2) and release PUT.
		clockMu.Lock()
		now = t1
		clockMu.Unlock()
		close(mintRelease)

		putRec := <-putDone
		require.Equal(t, http.StatusOK, putRec.Code, putRec.Body.String())
		var resp JiraServiceAccountResponse
		require.NoError(t, json.Unmarshal(putRec.Body.Bytes(), &resp))
		assert.Equal(t, store.JiraASAStateAuthFailed, resp.Status.State, "PUT must not revert newer auth_failed status")
		require.NotNil(t, resp.Status.CheckedAt)
		assert.True(t, resp.Status.CheckedAt.Equal(t2), "checked_at must never decrease")
	})

	t.Run("rename-only PUT leaves concurrent status untouched", func(t *testing.T) {
		srv, s := testServer(t)
		setExperimentOverrides(t, srv, map[string]bool{experiments.JiraIntegration: true})
		_, ts := newFakeAtlassianServer(t)
		configureJiraTestSite(srv, ts)

		rec := doJiraASAAdminReq(t, srv, http.MethodPost, "/api/v1/jira/service-accounts", map[string]any{
			"name":          "eng-rename-only",
			"client_id":     "cid-rename",
			"client_secret": "secret-1",
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var created JiraServiceAccountResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created))

		newer := created.Status.CheckedAt.Add(2 * time.Minute)
		applied, err := s.UpdateJiraServiceAccountStatus(context.Background(), created.ID, store.JiraServiceAccountStatusUpdate{
			Status: store.JiraServiceAccountStatus{
				State:         store.JiraASAStateAuthFailed,
				LastErrorCode: jiraapp.ErrCodeASAAuthFailed,
			},
			CheckedAt: newer,
		})
		require.NoError(t, err)
		require.True(t, applied)

		updRec := doJiraASAAdminReq(t, srv, http.MethodPut, "/api/v1/jira/service-accounts/"+created.ID, map[string]any{
			"name":    "eng-renamed",
			"updated": created.Updated,
		})
		require.Equal(t, http.StatusOK, updRec.Code, updRec.Body.String())
		var resp JiraServiceAccountResponse
		require.NoError(t, json.Unmarshal(updRec.Body.Bytes(), &resp))
		assert.Equal(t, "eng-renamed", resp.Name)
		assert.Equal(t, store.JiraASAStateAuthFailed, resp.Status.State)
		require.NotNil(t, resp.Status.CheckedAt)
		assert.True(t, resp.Status.CheckedAt.Equal(newer))
	})
}

func TestJiraASAAPI_VerifyTransientErrorMarksUnverifiedNotAuthFailed(t *testing.T) {
	srv, _ := testServer(t)
	setExperimentOverrides(t, srv, map[string]bool{experiments.JiraIntegration: true})
	fake, ts := newFakeAtlassianServer(t)
	configureJiraTestSite(srv, ts)

	rec := doJiraASAAdminReq(t, srv, http.MethodPost, "/api/v1/jira/service-accounts", map[string]any{
		"name":          "eng-transient",
		"client_id":     "cid-transient",
		"client_secret": "secret-1",
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var created JiraServiceAccountResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created))

	// Fake Atlassian returns 503 on both the initial attempt and retry.
	fake.mu.Lock()
	fake.mintStatus = http.StatusServiceUnavailable
	fake.mintErr = "temporarily_unavailable"
	fake.mu.Unlock()

	verRec := doJiraASAAdminReq(t, srv, http.MethodPost, "/api/v1/jira/service-accounts/"+created.ID+"/verify", nil)
	require.Equal(t, http.StatusOK, verRec.Code, verRec.Body.String())
	var verified JiraServiceAccountResponse
	require.NoError(t, json.Unmarshal(verRec.Body.Bytes(), &verified))
	assert.Equal(t, store.JiraASAStateUnverified, verified.Status.State, "transient 503 must not mark ASA auth_failed")
	assert.Equal(t, jiraapp.ErrCodeUpstreamError, verified.Status.LastErrorCode)
}

func TestJiraASAAPI_DeleteIdempotentlySweepsResidualSecretsOnMissingRow(t *testing.T) {
	srv, _ := testServer(t)
	setExperimentOverrides(t, srv, map[string]bool{experiments.JiraIntegration: true})

	ctx := context.Background()
	orphanID := uuid.New().String()
	require.NoError(t, srv.SetJiraASASecret(ctx, orphanID, JiraASASecretFieldClientSecret, "orphan-secret", "admin"))
	require.NoError(t, srv.SetJiraASASecret(ctx, orphanID, JiraASASecretFieldMCPAPIKey, "orphan-mcp", "admin"))
	require.True(t, srv.HasJiraASASecret(ctx, orphanID, JiraASASecretFieldClientSecret))

	delRec := doJiraASAAdminReq(t, srv, http.MethodDelete, "/api/v1/jira/service-accounts/"+orphanID, nil)
	assert.Equal(t, http.StatusNotFound, delRec.Code)
	assert.False(t, srv.HasJiraASASecret(ctx, orphanID, JiraASASecretFieldClientSecret))
	assert.False(t, srv.HasJiraASASecret(ctx, orphanID, JiraASASecretFieldMCPAPIKey))
}

func TestJiraASAAPI_CreateRowWriteFailureCleansUpSecrets(t *testing.T) {
	srv, s := testServer(t)
	setExperimentOverrides(t, srv, map[string]bool{experiments.JiraIntegration: true})
	fake, ts := newFakeAtlassianServer(t)
	configureJiraTestSite(srv, ts)

	mintEntered := make(chan struct{})
	mintRelease := make(chan struct{})
	fake.mu.Lock()
	fake.onMint = func() {
		close(mintEntered)
		<-mintRelease
	}
	fake.mu.Unlock()

	createDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		createDone <- doJiraASAAdminReq(t, srv, http.MethodPost, "/api/v1/jira/service-accounts", map[string]any{
			"name":             "eng-create-race",
			"client_id":        "cid-create-race",
			"client_secret":    "secret-to-cleanup",
			"mcp_api_key":      "mcp-to-cleanup",
			"mcp_read_api_key": "mcp-read-to-cleanup",
		})
	}()

	<-mintEntered

	// Insert a colliding name after the early pre-check so CreateJiraServiceAccount
	// fails AFTER the handler writes all three secrets.
	ctx := context.Background()
	require.NoError(t, s.CreateJiraServiceAccount(ctx, &store.JiraServiceAccount{
		Name:      "eng-create-race",
		ClientID:  "cid-other",
		AccountID: "712020:other-account",
		Status:    store.JiraServiceAccountStatus{State: store.JiraASAStateOK},
	}))

	close(mintRelease)
	createRec := <-createDone
	require.Equal(t, http.StatusConflict, createRec.Code, createRec.Body.String())
	assert.Contains(t, createRec.Body.String(), ErrCodeJiraASANameConflict)

	// Confirm zero jira.asa.* secrets remain in the hub scope.
	secrets, err := s.ListSecrets(ctx, store.SecretFilter{Scope: store.ScopeHub, ScopeID: srv.hubID})
	require.NoError(t, err)
	for _, sec := range secrets {
		assert.False(t, strings.HasPrefix(sec.Key, "jira.asa."), "unexpected leftover ASA secret %q", sec.Key)
	}
}

func TestJiraASAAPI_ClearFailingMCPKeyClearsMCPErrorCode(t *testing.T) {
	srv, _ := testServer(t)
	setExperimentOverrides(t, srv, map[string]bool{experiments.JiraIntegration: true})
	fake, ts := newFakeAtlassianServer(t)
	configureJiraTestSite(srv, ts)

	fake.mu.Lock()
	fake.mcpStatus["bad-rw-key"] = http.StatusUnauthorized
	fake.mcpStatus["good-ro-key"] = http.StatusOK
	fake.mu.Unlock()

	rec := doJiraASAAdminReq(t, srv, http.MethodPost, "/api/v1/jira/service-accounts", map[string]any{
		"name":             "eng-mcp-clear",
		"client_id":        "cid-mcp",
		"client_secret":    "secret-1",
		"mcp_api_key":      "bad-rw-key",
		"mcp_read_api_key": "good-ro-key",
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var created JiraServiceAccountResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created))
	require.NotNil(t, created.Status.MCPOK)
	assert.False(t, *created.Status.MCPOK)
	require.NotNil(t, created.Status.MCPReadOK)
	assert.True(t, *created.Status.MCPReadOK)
	assert.Equal(t, jiraapp.ErrCodeMCPAuthFailed, created.Status.MCPErrorCode)

	// Clearing the failing RW key while the passing RO key remains must clear mcp_error_code.
	updRec := doJiraASAAdminReq(t, srv, http.MethodPut, "/api/v1/jira/service-accounts/"+created.ID, map[string]any{
		"clear_mcp_api_key": true,
		"updated":           created.Updated,
	})
	require.Equal(t, http.StatusOK, updRec.Code, updRec.Body.String())
	var updated JiraServiceAccountResponse
	require.NoError(t, json.Unmarshal(updRec.Body.Bytes(), &updated))
	assert.False(t, updated.MCPKeyPresent)
	assert.True(t, updated.MCPReadKeyPresent)
	assert.Nil(t, updated.Status.MCPOK)
	require.NotNil(t, updated.Status.MCPReadOK)
	assert.True(t, *updated.Status.MCPReadOK)
	assert.Empty(t, updated.Status.MCPErrorCode, "clearing the failing MCP key must not leave a stale mcp_error_code")
}

func TestJiraASAAPI_NonCanonicalUUIDForms(t *testing.T) {
	srv, _ := testServer(t)
	setExperimentOverrides(t, srv, map[string]bool{experiments.JiraIntegration: true})
	fake, ts := newFakeAtlassianServer(t)
	configureJiraTestSite(srv, ts)
	ctx := context.Background()

	// Invalid non-UUID path ID returns 404 before touching the lock map.
	const badID = "not-a-valid-uuid"
	for _, tc := range []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodPut, "/api/v1/jira/service-accounts/" + badID, map[string]any{"name": "x", "updated": time.Now().UTC()}},
		{http.MethodDelete, "/api/v1/jira/service-accounts/" + badID, nil},
		{http.MethodPost, "/api/v1/jira/service-accounts/" + badID + "/verify", nil},
	} {
		rec := doJiraASAAdminReq(t, srv, tc.method, tc.path, tc.body)
		assert.Equal(t, http.StatusNotFound, rec.Code, "%s %s must return 404", tc.method, tc.path)
	}
	srv.jiraASALocksMu.Lock()
	_, leaked := srv.jiraASALocks[badID]
	srv.jiraASALocksMu.Unlock()
	assert.False(t, leaked, "non-UUID path id must not allocate a lock map entry")

	// DELETE with uppercase, braced, and urn:uuid forms must remove all canonical secrets.
	forms := []struct {
		label     string
		accountID string
		format    func(string) string
	}{
		{"uppercase", "712020:noncanon-1", func(id string) string { return strings.ToUpper(id) }},
		{"braced", "712020:noncanon-2", func(id string) string { return "{" + strings.ToUpper(id) + "}" }},
		{"urn_uuid", "712020:noncanon-3", func(id string) string { return "urn:uuid:" + strings.ToUpper(id) }},
	}

	for _, tc := range forms {
		t.Run(tc.label, func(t *testing.T) {
			fake.mu.Lock()
			fake.accountID = tc.accountID
			fake.mu.Unlock()

			rec := doJiraASAAdminReq(t, srv, http.MethodPost, "/api/v1/jira/service-accounts", map[string]any{
				"name":             "asa-" + tc.label,
				"client_id":        "cid-" + tc.label,
				"client_secret":    "secret-" + tc.label,
				"mcp_api_key":      "mcp-" + tc.label,
				"mcp_read_api_key": "mcp-ro-" + tc.label,
			})
			require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
			var created JiraServiceAccountResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created))
			rawID := tc.format(created.ID)

			// PUT and verify with non-canonical form succeed.
			updRec := doJiraASAAdminReq(t, srv, http.MethodPut, "/api/v1/jira/service-accounts/"+rawID, map[string]any{
				"name":    "asa-" + tc.label + "-v2",
				"updated": created.Updated,
			})
			require.Equal(t, http.StatusOK, updRec.Code, updRec.Body.String())

			verRec := doJiraASAAdminReq(t, srv, http.MethodPost, "/api/v1/jira/service-accounts/"+rawID+"/verify", nil)
			require.Equal(t, http.StatusOK, verRec.Code, verRec.Body.String())

			// DELETE with non-canonical form removes the row AND all canonical secrets.
			delRec := doJiraASAAdminReq(t, srv, http.MethodDelete, "/api/v1/jira/service-accounts/"+rawID, nil)
			require.Equal(t, http.StatusNoContent, delRec.Code, delRec.Body.String())
			assert.False(t, srv.HasJiraASASecret(ctx, created.ID, JiraASASecretFieldClientSecret))
			assert.False(t, srv.HasJiraASASecret(ctx, created.ID, JiraASASecretFieldMCPAPIKey))
			assert.False(t, srv.HasJiraASASecret(ctx, created.ID, JiraASASecretFieldMCPReadAPIKey))
		})
	}

	// Non-canonical DELETE and canonical PUT contend on the same canonical lock.
	fake.mu.Lock()
	fake.accountID = "712020:noncanon-race"
	fake.mu.Unlock()
	rec := doJiraASAAdminReq(t, srv, http.MethodPost, "/api/v1/jira/service-accounts", map[string]any{
		"name":          "asa-noncanon-race",
		"client_id":     "cid-noncanon-race",
		"client_secret": "secret-race",
		"mcp_api_key":   "mcp-race",
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var created JiraServiceAccountResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created))

	mintEntered := make(chan struct{})
	mintRelease := make(chan struct{})
	fake.mu.Lock()
	fake.onMint = func() {
		close(mintEntered)
		<-mintRelease
	}
	fake.mu.Unlock()

	putDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		putDone <- doJiraASAAdminReq(t, srv, http.MethodPut, "/api/v1/jira/service-accounts/"+created.ID, map[string]any{
			"client_secret": "secret-after-noncanon-del",
			"updated":       created.Updated,
		})
	}()
	<-mintEntered

	delRec := doJiraASAAdminReq(t, srv, http.MethodDelete, "/api/v1/jira/service-accounts/"+strings.ToUpper(created.ID), nil)
	require.Equal(t, http.StatusNoContent, delRec.Code, delRec.Body.String())

	close(mintRelease)
	putRec := <-putDone
	assert.Equal(t, http.StatusNotFound, putRec.Code, putRec.Body.String())
	assert.False(t, srv.HasJiraASASecret(ctx, created.ID, JiraASASecretFieldClientSecret))
	assert.False(t, srv.HasJiraASASecret(ctx, created.ID, JiraASASecretFieldMCPAPIKey))
}

func TestJiraASAAPI_InProcessLockWaitHonorsContext(t *testing.T) {
	srv, _ := testServer(t)
	id := uuid.New().String()

	// Hold the in-process semaphore for id.
	sem := srv.jiraASASemaphore(id)
	sem <- struct{}{}
	defer func() { <-sem }()

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := srv.acquireJiraASAMutationLock(ctx, id)
	elapsed := time.Since(start)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Less(t, elapsed, time.Second, "in-process lock wait must honor ctx deadline promptly")
}

func TestJiraASAAPI_VerifyOverlappingCredentialRotationDoesNotWriteStaleAuthFailed(t *testing.T) {
	srv, _ := testServer(t)
	setExperimentOverrides(t, srv, map[string]bool{experiments.JiraIntegration: true})
	fake, ts := newFakeAtlassianServer(t)
	configureJiraTestSite(srv, ts)

	const (
		oldSecret = "old-revoked-secret-1"
		newSecret = "new-working-secret-2"
	)

	rec := doJiraASAAdminReq(t, srv, http.MethodPost, "/api/v1/jira/service-accounts", map[string]any{
		"name":          "eng-verify-race",
		"client_id":     "cid-verify-race",
		"client_secret": oldSecret,
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var created JiraServiceAccountResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created))

	verifyEntered := make(chan struct{})
	verifyRelease := make(chan struct{})
	fake.mu.Lock()
	fake.onMintSecret = func(clientSecret string) (int, string) {
		if clientSecret == oldSecret {
			close(verifyEntered)
			<-verifyRelease
			return http.StatusUnauthorized, "invalid_client"
		}
		return http.StatusOK, ""
	}
	fake.mu.Unlock()

	verifyDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		verifyDone <- doJiraASAAdminReq(t, srv, http.MethodPost, "/api/v1/jira/service-accounts/"+created.ID+"/verify", nil)
	}()

	<-verifyEntered

	// Rotate to working credentials while verify is in flight with the old secret.
	updRec := doJiraASAAdminReq(t, srv, http.MethodPut, "/api/v1/jira/service-accounts/"+created.ID, map[string]any{
		"client_secret": newSecret,
		"updated":       created.Updated,
	})
	require.Equal(t, http.StatusOK, updRec.Code, updRec.Body.String())

	// Release verify; it must see that updated changed and NOT write stale auth_failed.
	close(verifyRelease)
	verRec := <-verifyDone
	require.Equal(t, http.StatusOK, verRec.Code, verRec.Body.String())
	var verResp JiraServiceAccountResponse
	require.NoError(t, json.Unmarshal(verRec.Body.Bytes(), &verResp))
	assert.Equal(t, store.JiraASAStateOK, verResp.Status.State)

	// Confirm persisted state is still ok.
	listRec := doJiraASAAdminReq(t, srv, http.MethodGet, "/api/v1/jira/service-accounts", nil)
	require.Equal(t, http.StatusOK, listRec.Code)
	var listed JiraServiceAccountListResponse
	require.NoError(t, json.Unmarshal(listRec.Body.Bytes(), &listed))
	require.Len(t, listed.ServiceAccounts, 1)
	assert.Equal(t, store.JiraASAStateOK, listed.ServiceAccounts[0].Status.State)
}

type failingGetSecretBackend struct {
	secret.SecretBackend
	failGetKey string
	failErr    error
	setCalls   int
	delCalls   int
}

func (f *failingGetSecretBackend) Get(ctx context.Context, name, scope, scopeID string) (*secret.SecretWithValue, error) {
	if name == f.failGetKey {
		return nil, f.failErr
	}
	return f.SecretBackend.Get(ctx, name, scope, scopeID)
}

func (f *failingGetSecretBackend) Set(ctx context.Context, input *secret.SetSecretInput) (bool, *secret.SecretMeta, error) {
	f.setCalls++
	return f.SecretBackend.Set(ctx, input)
}

func (f *failingGetSecretBackend) Delete(ctx context.Context, name, scope, scopeID string) error {
	f.delCalls++
	return f.SecretBackend.Delete(ctx, name, scope, scopeID)
}

func TestJiraASAAPI_SnapshotErrorAbortsBeforeMutatingSecrets(t *testing.T) {
	srv, s := testServer(t)
	setExperimentOverrides(t, srv, map[string]bool{experiments.JiraIntegration: true})
	_, ts := newFakeAtlassianServer(t)
	configureJiraTestSite(srv, ts)

	localBackend := secret.NewLocalBackendWithCipher(s, srv.hubID, srv.cipher)
	fb := &failingGetSecretBackend{SecretBackend: localBackend}
	srv.SetSecretBackend(fb)

	rec := doJiraASAAdminReq(t, srv, http.MethodPost, "/api/v1/jira/service-accounts", map[string]any{
		"name":          "eng-snap-err",
		"client_id":     "cid-snap",
		"client_secret": "original-secret",
		"mcp_api_key":   "original-mcp-key",
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var created JiraServiceAccountResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created))

	// Inject a transient backend error when snapshotting mcp_api_key.
	fb.failGetKey = JiraASASecretKey(created.ID, JiraASASecretFieldMCPAPIKey)
	fb.failErr = errors.New("secret backend unavailable")
	fb.setCalls = 0
	fb.delCalls = 0

	updRec := doJiraASAAdminReq(t, srv, http.MethodPut, "/api/v1/jira/service-accounts/"+created.ID, map[string]any{
		"client_secret": "new-secret",
		"mcp_api_key":   "new-mcp-key",
		"updated":       created.Updated,
	})
	require.Equal(t, http.StatusInternalServerError, updRec.Code, updRec.Body.String())
	assert.Equal(t, 0, fb.setCalls, "snapshot error must abort before writing any secret")
	assert.Equal(t, 0, fb.delCalls, "snapshot error must abort before deleting any secret")

	// Clear injected error and verify original secrets remain intact.
	fb.failGetKey = ""
	ctx := context.Background()
	gotClientSecret, err := srv.loadJiraASAClientSecret(ctx, created.ID)
	require.NoError(t, err)
	assert.Equal(t, "original-secret", gotClientSecret)
	gotMCP, err := srv.loadJiraASAMCPKey(ctx, created.ID, JiraASASecretFieldMCPAPIKey)
	require.NoError(t, err)
	assert.Equal(t, "original-mcp-key", gotMCP)
}

func TestJiraASAAPI_PutHandlesReplicaClockSkewAheadOfLocalClock(t *testing.T) {
	srv, _ := testServer(t)
	setExperimentOverrides(t, srv, map[string]bool{experiments.JiraIntegration: true})
	fake, ts := newFakeAtlassianServer(t)
	configureJiraTestSite(srv, ts)

	tLocal := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	tSkewedReplica := tLocal.Add(5 * time.Minute)
	var clockMu sync.Mutex
	now := tSkewedReplica
	srv.jiraNowFn = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}

	rec := doJiraASAAdminReq(t, srv, http.MethodPost, "/api/v1/jira/service-accounts", map[string]any{
		"name":          "eng-skew",
		"client_id":     "cid-skew",
		"client_secret": "secret-1",
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var created JiraServiceAccountResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created))

	// Local replica's clock is 5 minutes behind the replica that created the ASA.
	clockMu.Lock()
	now = tLocal
	clockMu.Unlock()
	fake.mu.Lock()
	fake.displayName = "Refreshed Under Skew"
	fake.scopes = "read:jira-work read:jira-user"
	fake.mu.Unlock()

	updRec := doJiraASAAdminReq(t, srv, http.MethodPut, "/api/v1/jira/service-accounts/"+created.ID, map[string]any{
		"client_secret": "secret-2",
		"updated":       created.Updated,
	})
	require.Equal(t, http.StatusOK, updRec.Code, updRec.Body.String())
	var updated JiraServiceAccountResponse
	require.NoError(t, json.Unmarshal(updRec.Body.Bytes(), &updated))
	assert.Equal(t, "Refreshed Under Skew", updated.DisplayName)
	assert.Equal(t, []string{"read:jira-work", "read:jira-user"}, updated.GrantedScopes)
	require.NotNil(t, updated.Status.CheckedAt)
	assert.True(t, updated.Status.CheckedAt.After(tSkewedReplica), "PUT checked_at must bump past pre-request stored checked_at under replica clock skew")
}
