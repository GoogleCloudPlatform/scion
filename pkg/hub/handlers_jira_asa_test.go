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
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/authzop"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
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
	return doJiraASAAdminReqWithCtx(t, context.Background(), srv, method, path, body, headers...)
}

func doJiraASAAdminReqWithCtx(t *testing.T, ctx context.Context, srv *Server, method, path string, body any, headers ...[2]string) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		require.NoError(t, json.NewEncoder(&buf).Encode(body))
	}
	req := httptest.NewRequest(method, path, &buf).WithContext(ctx)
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
	srv, s := testServer(t)
	ctx := context.Background()
	seeded := &store.JiraServiceAccount{
		ID:        uuid.New().String(),
		Name:      "seeded-exp-off",
		ClientID:  "cid-exp-off",
		AccountID: "712020:exp-off",
		Status:    store.JiraServiceAccountStatus{State: store.JiraASAStateOK},
	}
	require.NoError(t, s.CreateJiraServiceAccount(ctx, seeded))
	id := seeded.ID

	for _, tc := range []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodGet, "/api/v1/jira/service-accounts", nil},
		{http.MethodPost, "/api/v1/jira/service-accounts", map[string]any{"name": "a", "client_id": "c", "client_secret": "s"}},
		{http.MethodPut, "/api/v1/jira/service-accounts/" + id, map[string]any{"name": "b", "updated": seeded.Updated}},
		{http.MethodDelete, "/api/v1/jira/service-accounts/" + id, nil},
		{http.MethodPost, "/api/v1/jira/service-accounts/" + id + "/verify", nil},
	} {
		rec := doJiraASAAdminReq(t, srv, tc.method, tc.path, tc.body)
		assert.Equal(t, http.StatusNotFound, rec.Code, "%s %s should return 404 when hub.jira_integration is off", tc.method, tc.path)
	}

	// Confirm the experiment gate blocked DELETE rather than deleting the seeded row.
	got, err := s.GetJiraServiceAccount(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, "seeded-exp-off", got.Name)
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
	t.Run("OAuth-changing PUT interleaving with verify between probes and lock ends ok with strictly increasing checked_at", func(t *testing.T) {
		srv, _ := testServer(t)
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

		const (
			oldSecret = "old-revoked-secret"
			newSecret = "new-working-secret"
		)

		rec := doJiraASAAdminReq(t, srv, http.MethodPost, "/api/v1/jira/service-accounts", map[string]any{
			"name":          "eng-status-race",
			"client_id":     "cid-status",
			"client_secret": oldSecret,
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var created JiraServiceAccountResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created))

		putProbeEntered := make(chan struct{})
		putProbeRelease := make(chan struct{})
		fake.mu.Lock()
		fake.onMintSecret = func(clientSecret string) (int, string) {
			if clientSecret == newSecret {
				close(putProbeEntered)
				<-putProbeRelease
				return http.StatusOK, ""
			}
			// Verify probing the old secret fails with 401.
			return http.StatusUnauthorized, "invalid_client"
		}
		fake.displayName = "Refreshed After Interleaved Verify"
		fake.scopes = "read:jira-work write:jira-work"
		fake.mu.Unlock()

		putDone := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			putDone <- doJiraASAAdminReq(t, srv, http.MethodPut, "/api/v1/jira/service-accounts/"+created.ID, map[string]any{
				"client_secret": newSecret,
				"updated":       created.Updated,
			})
		}()

		<-putProbeEntered

		// Run verify between PUT's probe and PUT's lock acquisition, recording
		// auth_failed at t2 (> t1) without changing the row's Updated timestamp.
		clockMu.Lock()
		now = t2
		clockMu.Unlock()
		verRec := doJiraASAAdminReq(t, srv, http.MethodPost, "/api/v1/jira/service-accounts/"+created.ID+"/verify", nil)
		require.Equal(t, http.StatusOK, verRec.Code, verRec.Body.String())
		var verResp JiraServiceAccountResponse
		require.NoError(t, json.Unmarshal(verRec.Body.Bytes(), &verResp))
		require.Equal(t, store.JiraASAStateAuthFailed, verResp.Status.State)
		require.NotNil(t, verResp.Status.CheckedAt)
		require.True(t, verResp.Status.CheckedAt.Equal(t2))

		// Set PUT's local clock behind t2 (t1 < t2) and release PUT so it acquires
		// the lock after verify committed auth_failed at t2.
		clockMu.Lock()
		now = t1
		clockMu.Unlock()
		close(putProbeRelease)

		putRec := <-putDone
		require.Equal(t, http.StatusOK, putRec.Code, putRec.Body.String())
		var resp JiraServiceAccountResponse
		require.NoError(t, json.Unmarshal(putRec.Body.Bytes(), &resp))
		assert.Equal(t, store.JiraASAStateOK, resp.Status.State, "PUT with freshly verified credentials must end ok")
		assert.Empty(t, resp.Status.LastErrorCode)
		assert.Equal(t, "Refreshed After Interleaved Verify", resp.DisplayName)
		assert.Equal(t, []string{"read:jira-work", "write:jira-work"}, resp.GrantedScopes)
		require.NotNil(t, resp.Status.CheckedAt)
		assert.True(t, resp.Status.CheckedAt.After(t2), "checked_at must bump past interleaved verify's checked_at")

		// Confirm persisted state matches.
		listRec := doJiraASAAdminReq(t, srv, http.MethodGet, "/api/v1/jira/service-accounts", nil)
		require.Equal(t, http.StatusOK, listRec.Code)
		var listed JiraServiceAccountListResponse
		require.NoError(t, json.Unmarshal(listRec.Body.Bytes(), &listed))
		require.Len(t, listed.ServiceAccounts, 1)
		assert.Equal(t, store.JiraASAStateOK, listed.ServiceAccounts[0].Status.State)
		require.NotNil(t, listed.ServiceAccounts[0].Status.CheckedAt)
		assert.True(t, listed.ServiceAccounts[0].Status.CheckedAt.After(t2))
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
	mu               sync.Mutex
	failGetKey       string
	failErr          error
	failGetFn        func(name string) error
	failSetFn        func(name string) error
	failDeleteFn     func(name string) error
	afterSetErrFn    func(ctx context.Context, name string) error
	afterDeleteErrFn func(ctx context.Context, name string) error
	onAfterSet       func(name string)
	onAfterDelete    func(name string)
	setCalls         int
	delCalls         int
}

func (f *failingGetSecretBackend) Get(ctx context.Context, name, scope, scopeID string) (*secret.SecretWithValue, error) {
	f.mu.Lock()
	failKey, failErr, failFn := f.failGetKey, f.failErr, f.failGetFn
	f.mu.Unlock()
	if failKey != "" && name == failKey {
		return nil, failErr
	}
	if failFn != nil {
		if err := failFn(name); err != nil {
			return nil, err
		}
	}
	return f.SecretBackend.Get(ctx, name, scope, scopeID)
}

func (f *failingGetSecretBackend) Set(ctx context.Context, input *secret.SetSecretInput) (bool, *secret.SecretMeta, error) {
	f.mu.Lock()
	f.setCalls++
	failFn, afterErrFn, afterFn := f.failSetFn, f.afterSetErrFn, f.onAfterSet
	f.mu.Unlock()
	if failFn != nil {
		if err := failFn(input.Name); err != nil {
			return false, nil, err
		}
	}
	created, meta, err := f.SecretBackend.Set(ctx, input)
	if err == nil && afterErrFn != nil {
		if postErr := afterErrFn(ctx, input.Name); postErr != nil {
			return created, meta, postErr
		}
	}
	if err == nil && afterFn != nil {
		afterFn(input.Name)
	}
	return created, meta, err
}

func (f *failingGetSecretBackend) Delete(ctx context.Context, name, scope, scopeID string) error {
	f.mu.Lock()
	f.delCalls++
	failFn, afterErrFn, afterFn := f.failDeleteFn, f.afterDeleteErrFn, f.onAfterDelete
	f.mu.Unlock()
	if failFn != nil {
		if err := failFn(name); err != nil {
			return err
		}
	}
	err := f.SecretBackend.Delete(ctx, name, scope, scopeID)
	if err == nil && afterErrFn != nil {
		if postErr := afterErrFn(ctx, name); postErr != nil {
			return postErr
		}
	}
	if err == nil && afterFn != nil {
		afterFn(name)
	}
	return err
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

func TestJiraASAAPI_VerifySecretBackendErrorMarksUnverified(t *testing.T) {
	srv, s := testServer(t)
	setExperimentOverrides(t, srv, map[string]bool{experiments.JiraIntegration: true})
	_, ts := newFakeAtlassianServer(t)
	configureJiraTestSite(srv, ts)

	localBackend := secret.NewLocalBackendWithCipher(s, srv.hubID, srv.cipher)
	fb := &failingGetSecretBackend{SecretBackend: localBackend}
	srv.SetSecretBackend(fb)

	rec := doJiraASAAdminReq(t, srv, http.MethodPost, "/api/v1/jira/service-accounts", map[string]any{
		"name":          "eng-verify-secret-err",
		"client_id":     "cid-verify-secret-err",
		"client_secret": "original-secret",
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var created JiraServiceAccountResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created))

	secretKey := JiraASASecretKey(created.ID, JiraASASecretFieldClientSecret)

	// Transient secret backend error must mark the ASA unverified with secret_backend_error, NOT auth_failed.
	fb.mu.Lock()
	fb.failGetKey = secretKey
	fb.failErr = errors.New("kms temporarily unavailable")
	fb.mu.Unlock()

	verRec := doJiraASAAdminReq(t, srv, http.MethodPost, "/api/v1/jira/service-accounts/"+created.ID+"/verify", nil)
	require.Equal(t, http.StatusOK, verRec.Code, verRec.Body.String())
	var verified JiraServiceAccountResponse
	require.NoError(t, json.Unmarshal(verRec.Body.Bytes(), &verified))
	assert.Equal(t, store.JiraASAStateUnverified, verified.Status.State, "secret backend error must mark ASA unverified, not auth_failed")
	assert.Equal(t, ErrCodeJiraASASecretBackendError, verified.Status.LastErrorCode)

	// Missing secret (store.ErrNotFound) still marks auth_failed with asa_auth_failed.
	fb.mu.Lock()
	fb.failGetKey = secretKey
	fb.failErr = store.ErrNotFound
	fb.mu.Unlock()

	verRec2 := doJiraASAAdminReq(t, srv, http.MethodPost, "/api/v1/jira/service-accounts/"+created.ID+"/verify", nil)
	require.Equal(t, http.StatusOK, verRec2.Code, verRec2.Body.String())
	var verified2 JiraServiceAccountResponse
	require.NoError(t, json.Unmarshal(verRec2.Body.Bytes(), &verified2))
	assert.Equal(t, store.JiraASAStateAuthFailed, verified2.Status.State)
	assert.Equal(t, jiraapp.ErrCodeASAAuthFailed, verified2.Status.LastErrorCode)
}

func TestJiraASAAPI_CredentialCommitFailureMatrix(t *testing.T) {
	type matrixEnv struct {
		srv    *Server
		s      store.Store
		hooks  *hubstorefakes.HookStore
		fb     *failingGetSecretBackend
		asaID  string
		asaUpd time.Time
		cancel context.CancelFunc
	}

	assertSecretKeys := func(t *testing.T, srv *Server, s store.Store, want map[string]string) {
		t.Helper()
		ctx := context.Background()
		list, err := s.ListSecrets(ctx, store.SecretFilter{Scope: store.ScopeHub, ScopeID: srv.hubID})
		require.NoError(t, err)
		got := map[string]string{}
		for _, sec := range list {
			if !strings.HasPrefix(sec.Key, "jira.asa.") {
				continue
			}
			sv, getErr := srv.secretBackend.Get(ctx, sec.Key, store.ScopeHub, srv.hubID)
			require.NoError(t, getErr)
			got[sec.Key] = sv.Value
		}
		assert.Equal(t, want, got, "stored jira.asa.* secrets mismatch")
	}

	newMatrixEnv := func(t *testing.T) *matrixEnv {
		t.Helper()
		var hooks *hubstorefakes.HookStore
		srv, s, _, _ := testServerWithStoreFault(t, func(inner store.Store, _ *storeFaultSwitch) *hubstorefakes.HookStore {
			hooks = &hubstorefakes.HookStore{Store: inner}
			return hooks
		})
		setExperimentOverrides(t, srv, map[string]bool{experiments.JiraIntegration: true})
		_, ts := newFakeAtlassianServer(t)
		configureJiraTestSite(srv, ts)

		localBackend := secret.NewLocalBackendWithCipher(s, srv.hubID, srv.cipher)
		fb := &failingGetSecretBackend{SecretBackend: localBackend}
		srv.SetSecretBackend(fb)

		return &matrixEnv{srv: srv, s: s, hooks: hooks, fb: fb}
	}

	seedASA := func(t *testing.T, env *matrixEnv, withMCP bool) {
		t.Helper()
		payload := map[string]any{
			"name":          "eng-matrix",
			"client_id":     "cid-matrix",
			"client_secret": "orig-client-secret",
		}
		if withMCP {
			payload["mcp_api_key"] = "orig-mcp-key"
		}
		rec := doJiraASAAdminReq(t, env.srv, http.MethodPost, "/api/v1/jira/service-accounts", payload)
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var created JiraServiceAccountResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created))
		env.asaID = created.ID
		env.asaUpd = created.Updated
	}

	cases := []struct {
		name          string
		seed          bool
		seedMCP       bool
		commitTimeout time.Duration
		setup         func(t *testing.T, env *matrixEnv) (method, path string, body any)
		wantStatus    int
		wantErrSub    string
		verify        func(t *testing.T, env *matrixEnv, rec *httptest.ResponseRecorder)
	}{
		// --- POST ---
		{
			name: "post_secret_error_step1_client_secret",
			setup: func(t *testing.T, env *matrixEnv) (string, string, any) {
				env.fb.failSetFn = func(name string) error {
					if strings.HasSuffix(name, "."+JiraASASecretFieldClientSecret) {
						return errors.New("backend write failed")
					}
					return nil
				}
				return http.MethodPost, "/api/v1/jira/service-accounts", map[string]any{
					"name": "eng-post-1", "client_id": "cid-1", "client_secret": "s1", "mcp_api_key": "m1",
				}
			},
			wantStatus: http.StatusInternalServerError,
			verify: func(t *testing.T, env *matrixEnv, _ *httptest.ResponseRecorder) {
				rows, err := env.s.ListJiraServiceAccounts(context.Background())
				require.NoError(t, err)
				assert.Empty(t, rows)
				assertSecretKeys(t, env.srv, env.s, map[string]string{})
			},
		},
		{
			name: "post_secret_error_step2_mcp_api_key",
			setup: func(t *testing.T, env *matrixEnv) (string, string, any) {
				env.fb.failSetFn = func(name string) error {
					if strings.HasSuffix(name, "."+JiraASASecretFieldMCPAPIKey) {
						return errors.New("backend write failed on mcp key")
					}
					return nil
				}
				return http.MethodPost, "/api/v1/jira/service-accounts", map[string]any{
					"name": "eng-post-2", "client_id": "cid-2", "client_secret": "s2", "mcp_api_key": "m2",
				}
			},
			wantStatus: http.StatusInternalServerError,
			verify: func(t *testing.T, env *matrixEnv, _ *httptest.ResponseRecorder) {
				rows, err := env.s.ListJiraServiceAccounts(context.Background())
				require.NoError(t, err)
				assert.Empty(t, rows)
				assertSecretKeys(t, env.srv, env.s, map[string]string{})
			},
		},
		{
			name: "post_ctx_cancel_after_client_secret",
			setup: func(t *testing.T, env *matrixEnv) (string, string, any) {
				env.fb.onAfterSet = func(name string) {
					if strings.HasSuffix(name, "."+JiraASASecretFieldClientSecret) {
						env.cancel()
					}
				}
				return http.MethodPost, "/api/v1/jira/service-accounts", map[string]any{
					"name": "eng-post-cancel", "client_id": "cid-c", "client_secret": "sc", "mcp_api_key": "mc",
				}
			},
			wantStatus: http.StatusCreated,
			verify: func(t *testing.T, env *matrixEnv, rec *httptest.ResponseRecorder) {
				var resp JiraServiceAccountResponse
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
				assert.True(t, resp.MCPKeyPresent)
				assertSecretKeys(t, env.srv, env.s, map[string]string{
					JiraASASecretKey(resp.ID, JiraASASecretFieldClientSecret): "sc",
					JiraASASecretKey(resp.ID, JiraASASecretFieldMCPAPIKey):    "mc",
				})
			},
		},
		{
			name: "post_ctx_cancel_after_client_secret_and_row_conflict_name",
			setup: func(t *testing.T, env *matrixEnv) (string, string, any) {
				env.fb.onAfterSet = func(name string) {
					if strings.HasSuffix(name, "."+JiraASASecretFieldClientSecret) {
						env.cancel()
					}
				}
				env.hooks.OnCreateJiraServiceAccount = func(_ context.Context, _ *store.JiraServiceAccount) error {
					return store.ErrJiraServiceAccountNameConflict
				}
				return http.MethodPost, "/api/v1/jira/service-accounts", map[string]any{
					"name": "eng-post-cancel-conflict", "client_id": "cid-cc", "client_secret": "scc", "mcp_api_key": "mcc",
				}
			},
			wantStatus: http.StatusConflict,
			wantErrSub: ErrCodeJiraASANameConflict,
			verify: func(t *testing.T, env *matrixEnv, _ *httptest.ResponseRecorder) {
				rows, err := env.s.ListJiraServiceAccounts(context.Background())
				require.NoError(t, err)
				assert.Empty(t, rows)
				assertSecretKeys(t, env.srv, env.s, map[string]string{})
			},
		},
		{
			name: "post_row_conflict_name",
			setup: func(t *testing.T, env *matrixEnv) (string, string, any) {
				env.hooks.OnCreateJiraServiceAccount = func(_ context.Context, _ *store.JiraServiceAccount) error {
					return store.ErrJiraServiceAccountNameConflict
				}
				return http.MethodPost, "/api/v1/jira/service-accounts", map[string]any{
					"name": "eng-post-nc", "client_id": "cid-nc", "client_secret": "snc", "mcp_api_key": "mnc",
				}
			},
			wantStatus: http.StatusConflict,
			wantErrSub: ErrCodeJiraASANameConflict,
			verify: func(t *testing.T, env *matrixEnv, _ *httptest.ResponseRecorder) {
				rows, err := env.s.ListJiraServiceAccounts(context.Background())
				require.NoError(t, err)
				assert.Empty(t, rows)
				assertSecretKeys(t, env.srv, env.s, map[string]string{})
			},
		},
		{
			name: "post_row_conflict_account_id",
			setup: func(t *testing.T, env *matrixEnv) (string, string, any) {
				env.hooks.OnCreateJiraServiceAccount = func(_ context.Context, _ *store.JiraServiceAccount) error {
					return store.ErrJiraServiceAccountAccountIDConflict
				}
				return http.MethodPost, "/api/v1/jira/service-accounts", map[string]any{
					"name": "eng-post-ac", "client_id": "cid-ac", "client_secret": "sac", "mcp_api_key": "mac",
				}
			},
			wantStatus: http.StatusConflict,
			wantErrSub: ErrCodeJiraASAAccountIDConflict,
			verify: func(t *testing.T, env *matrixEnv, _ *httptest.ResponseRecorder) {
				rows, err := env.s.ListJiraServiceAccounts(context.Background())
				require.NoError(t, err)
				assert.Empty(t, rows)
				assertSecretKeys(t, env.srv, env.s, map[string]string{})
			},
		},
		{
			name: "post_row_error_and_compensation_delete_fails",
			setup: func(t *testing.T, env *matrixEnv) (string, string, any) {
				env.hooks.OnCreateJiraServiceAccount = func(_ context.Context, _ *store.JiraServiceAccount) error {
					return errors.New("db insert failed")
				}
				env.fb.failDeleteFn = func(_ string) error {
					return errors.New("backend delete failed during compensation")
				}
				return http.MethodPost, "/api/v1/jira/service-accounts", map[string]any{
					"name": "eng-post-comp", "client_id": "cid-comp", "client_secret": "scomp",
				}
			},
			wantStatus: http.StatusInternalServerError,
			verify: func(t *testing.T, env *matrixEnv, _ *httptest.ResponseRecorder) {
				// Residual case: primary error returned, no row created; compensation failure is logged.
				rows, err := env.s.ListJiraServiceAccounts(context.Background())
				require.NoError(t, err)
				assert.Empty(t, rows)
			},
		},

		// --- PUT: set key ---
		{
			name: "put_set_key_secret_error",
			seed: true,
			setup: func(t *testing.T, env *matrixEnv) (string, string, any) {
				env.fb.failSetFn = func(name string) error {
					if strings.HasSuffix(name, "."+JiraASASecretFieldMCPAPIKey) {
						return errors.New("mcp key set failed")
					}
					return nil
				}
				return http.MethodPut, "/api/v1/jira/service-accounts/" + env.asaID, map[string]any{
					"mcp_api_key": "new-mcp-key", "updated": env.asaUpd,
				}
			},
			wantStatus: http.StatusInternalServerError,
			verify: func(t *testing.T, env *matrixEnv, _ *httptest.ResponseRecorder) {
				row, err := env.s.GetJiraServiceAccount(context.Background(), env.asaID)
				require.NoError(t, err)
				assert.False(t, row.MCPKeyPresent)
				assertSecretKeys(t, env.srv, env.s, map[string]string{
					JiraASASecretKey(env.asaID, JiraASASecretFieldClientSecret): "orig-client-secret",
				})
			},
		},
		{
			name: "put_set_key_ctx_cancel_after_set",
			seed: true,
			setup: func(t *testing.T, env *matrixEnv) (string, string, any) {
				env.fb.onAfterSet = func(name string) {
					if strings.HasSuffix(name, "."+JiraASASecretFieldMCPAPIKey) {
						env.cancel()
					}
				}
				return http.MethodPut, "/api/v1/jira/service-accounts/" + env.asaID, map[string]any{
					"mcp_api_key": "new-mcp-key", "updated": env.asaUpd,
				}
			},
			wantStatus: http.StatusOK,
			verify: func(t *testing.T, env *matrixEnv, _ *httptest.ResponseRecorder) {
				row, err := env.s.GetJiraServiceAccount(context.Background(), env.asaID)
				require.NoError(t, err)
				assert.True(t, row.MCPKeyPresent)
				assertSecretKeys(t, env.srv, env.s, map[string]string{
					JiraASASecretKey(env.asaID, JiraASASecretFieldClientSecret): "orig-client-secret",
					JiraASASecretKey(env.asaID, JiraASASecretFieldMCPAPIKey):    "new-mcp-key",
				})
			},
		},
		{
			name: "put_set_key_row_version_conflict",
			seed: true,
			setup: func(t *testing.T, env *matrixEnv) (string, string, any) {
				env.hooks.OnUpdateJiraServiceAccount = func(_ context.Context, _ *store.JiraServiceAccount, _ time.Time) error {
					return store.ErrVersionConflict
				}
				return http.MethodPut, "/api/v1/jira/service-accounts/" + env.asaID, map[string]any{
					"mcp_api_key": "new-mcp-key", "updated": env.asaUpd,
				}
			},
			wantStatus: http.StatusConflict,
			wantErrSub: ErrCodeJiraASAVersionConflict,
			verify: func(t *testing.T, env *matrixEnv, _ *httptest.ResponseRecorder) {
				row, err := env.s.GetJiraServiceAccount(context.Background(), env.asaID)
				require.NoError(t, err)
				assert.False(t, row.MCPKeyPresent)
				assertSecretKeys(t, env.srv, env.s, map[string]string{
					JiraASASecretKey(env.asaID, JiraASASecretFieldClientSecret): "orig-client-secret",
				})
			},
		},
		{
			name: "put_set_key_row_not_found",
			seed: true,
			setup: func(t *testing.T, env *matrixEnv) (string, string, any) {
				env.hooks.OnUpdateJiraServiceAccount = func(_ context.Context, _ *store.JiraServiceAccount, _ time.Time) error {
					return store.ErrNotFound
				}
				return http.MethodPut, "/api/v1/jira/service-accounts/" + env.asaID, map[string]any{
					"mcp_api_key": "new-mcp-key", "updated": env.asaUpd,
				}
			},
			wantStatus: http.StatusNotFound,
			verify: func(t *testing.T, env *matrixEnv, _ *httptest.ResponseRecorder) {
				assertSecretKeys(t, env.srv, env.s, map[string]string{})
			},
		},

		// --- PUT: rotate client_secret (+ set mcp_api_key) ---
		{
			name: "put_rotate_secret_error_step2",
			seed: true,
			setup: func(t *testing.T, env *matrixEnv) (string, string, any) {
				env.fb.failSetFn = func(name string) error {
					if strings.HasSuffix(name, "."+JiraASASecretFieldMCPAPIKey) {
						return errors.New("step2 write failed")
					}
					return nil
				}
				return http.MethodPut, "/api/v1/jira/service-accounts/" + env.asaID, map[string]any{
					"client_secret": "rotated-secret", "mcp_api_key": "new-mcp-key", "updated": env.asaUpd,
				}
			},
			wantStatus: http.StatusInternalServerError,
			verify: func(t *testing.T, env *matrixEnv, _ *httptest.ResponseRecorder) {
				row, err := env.s.GetJiraServiceAccount(context.Background(), env.asaID)
				require.NoError(t, err)
				assert.False(t, row.MCPKeyPresent)
				assertSecretKeys(t, env.srv, env.s, map[string]string{
					JiraASASecretKey(env.asaID, JiraASASecretFieldClientSecret): "orig-client-secret",
				})
			},
		},
		{
			name: "put_rotate_ctx_cancel_after_client_secret",
			seed: true,
			setup: func(t *testing.T, env *matrixEnv) (string, string, any) {
				env.fb.onAfterSet = func(name string) {
					if strings.HasSuffix(name, "."+JiraASASecretFieldClientSecret) {
						env.cancel()
					}
				}
				return http.MethodPut, "/api/v1/jira/service-accounts/" + env.asaID, map[string]any{
					"client_secret": "rotated-secret", "mcp_api_key": "new-mcp-key", "updated": env.asaUpd,
				}
			},
			wantStatus: http.StatusOK,
			verify: func(t *testing.T, env *matrixEnv, _ *httptest.ResponseRecorder) {
				row, err := env.s.GetJiraServiceAccount(context.Background(), env.asaID)
				require.NoError(t, err)
				assert.True(t, row.MCPKeyPresent)
				assertSecretKeys(t, env.srv, env.s, map[string]string{
					JiraASASecretKey(env.asaID, JiraASASecretFieldClientSecret): "rotated-secret",
					JiraASASecretKey(env.asaID, JiraASASecretFieldMCPAPIKey):    "new-mcp-key",
				})
			},
		},
		{
			name: "put_rotate_row_version_conflict",
			seed: true,
			setup: func(t *testing.T, env *matrixEnv) (string, string, any) {
				env.hooks.OnUpdateJiraServiceAccount = func(_ context.Context, _ *store.JiraServiceAccount, _ time.Time) error {
					return store.ErrVersionConflict
				}
				return http.MethodPut, "/api/v1/jira/service-accounts/" + env.asaID, map[string]any{
					"client_secret": "rotated-secret", "mcp_api_key": "new-mcp-key", "updated": env.asaUpd,
				}
			},
			wantStatus: http.StatusConflict,
			wantErrSub: ErrCodeJiraASAVersionConflict,
			verify: func(t *testing.T, env *matrixEnv, _ *httptest.ResponseRecorder) {
				row, err := env.s.GetJiraServiceAccount(context.Background(), env.asaID)
				require.NoError(t, err)
				assert.False(t, row.MCPKeyPresent)
				assertSecretKeys(t, env.srv, env.s, map[string]string{
					JiraASASecretKey(env.asaID, JiraASASecretFieldClientSecret): "orig-client-secret",
				})
			},
		},
		{
			name: "put_rotate_row_not_found",
			seed: true,
			setup: func(t *testing.T, env *matrixEnv) (string, string, any) {
				env.hooks.OnUpdateJiraServiceAccount = func(_ context.Context, _ *store.JiraServiceAccount, _ time.Time) error {
					return store.ErrNotFound
				}
				return http.MethodPut, "/api/v1/jira/service-accounts/" + env.asaID, map[string]any{
					"client_secret": "rotated-secret", "updated": env.asaUpd,
				}
			},
			wantStatus: http.StatusNotFound,
			verify: func(t *testing.T, env *matrixEnv, _ *httptest.ResponseRecorder) {
				assertSecretKeys(t, env.srv, env.s, map[string]string{})
			},
		},
		{
			name: "put_rotate_secret_error_step2_and_compensation_restore_fails",
			seed: true,
			setup: func(t *testing.T, env *matrixEnv) (string, string, any) {
				clientSecretSetCount := 0
				env.fb.failSetFn = func(name string) error {
					if strings.HasSuffix(name, "."+JiraASASecretFieldMCPAPIKey) {
						return errors.New("step2 write failed")
					}
					if strings.HasSuffix(name, "."+JiraASASecretFieldClientSecret) {
						clientSecretSetCount++
						if clientSecretSetCount > 1 {
							return errors.New("compensation restore failed")
						}
					}
					return nil
				}
				return http.MethodPut, "/api/v1/jira/service-accounts/" + env.asaID, map[string]any{
					"client_secret": "rotated-secret", "mcp_api_key": "new-mcp-key", "updated": env.asaUpd,
				}
			},
			wantStatus: http.StatusInternalServerError,
			verify: func(t *testing.T, env *matrixEnv, _ *httptest.ResponseRecorder) {
				// Residual case: primary error returned, row unchanged; compensation failure is logged.
				row, err := env.s.GetJiraServiceAccount(context.Background(), env.asaID)
				require.NoError(t, err)
				assert.False(t, row.MCPKeyPresent)
			},
		},

		// --- PUT: clear key ---
		{
			name:    "put_clear_key_secret_error",
			seed:    true,
			seedMCP: true,
			setup: func(t *testing.T, env *matrixEnv) (string, string, any) {
				env.fb.failDeleteFn = func(name string) error {
					if strings.HasSuffix(name, "."+JiraASASecretFieldMCPAPIKey) {
						return errors.New("mcp key delete failed")
					}
					return nil
				}
				return http.MethodPut, "/api/v1/jira/service-accounts/" + env.asaID, map[string]any{
					"clear_mcp_api_key": true, "updated": env.asaUpd,
				}
			},
			wantStatus: http.StatusInternalServerError,
			verify: func(t *testing.T, env *matrixEnv, _ *httptest.ResponseRecorder) {
				row, err := env.s.GetJiraServiceAccount(context.Background(), env.asaID)
				require.NoError(t, err)
				assert.True(t, row.MCPKeyPresent)
				assertSecretKeys(t, env.srv, env.s, map[string]string{
					JiraASASecretKey(env.asaID, JiraASASecretFieldClientSecret): "orig-client-secret",
					JiraASASecretKey(env.asaID, JiraASASecretFieldMCPAPIKey):    "orig-mcp-key",
				})
			},
		},
		{
			name:    "put_clear_key_ctx_cancel_after_delete",
			seed:    true,
			seedMCP: true,
			setup: func(t *testing.T, env *matrixEnv) (string, string, any) {
				env.fb.onAfterDelete = func(name string) {
					if strings.HasSuffix(name, "."+JiraASASecretFieldMCPAPIKey) {
						env.cancel()
					}
				}
				return http.MethodPut, "/api/v1/jira/service-accounts/" + env.asaID, map[string]any{
					"clear_mcp_api_key": true, "updated": env.asaUpd,
				}
			},
			wantStatus: http.StatusOK,
			verify: func(t *testing.T, env *matrixEnv, _ *httptest.ResponseRecorder) {
				row, err := env.s.GetJiraServiceAccount(context.Background(), env.asaID)
				require.NoError(t, err)
				assert.False(t, row.MCPKeyPresent)
				assertSecretKeys(t, env.srv, env.s, map[string]string{
					JiraASASecretKey(env.asaID, JiraASASecretFieldClientSecret): "orig-client-secret",
				})
			},
		},
		{
			name:    "put_clear_key_row_version_conflict",
			seed:    true,
			seedMCP: true,
			setup: func(t *testing.T, env *matrixEnv) (string, string, any) {
				env.hooks.OnUpdateJiraServiceAccount = func(_ context.Context, _ *store.JiraServiceAccount, _ time.Time) error {
					return store.ErrVersionConflict
				}
				return http.MethodPut, "/api/v1/jira/service-accounts/" + env.asaID, map[string]any{
					"clear_mcp_api_key": true, "updated": env.asaUpd,
				}
			},
			wantStatus: http.StatusConflict,
			wantErrSub: ErrCodeJiraASAVersionConflict,
			verify: func(t *testing.T, env *matrixEnv, _ *httptest.ResponseRecorder) {
				row, err := env.s.GetJiraServiceAccount(context.Background(), env.asaID)
				require.NoError(t, err)
				assert.True(t, row.MCPKeyPresent)
				assertSecretKeys(t, env.srv, env.s, map[string]string{
					JiraASASecretKey(env.asaID, JiraASASecretFieldClientSecret): "orig-client-secret",
					JiraASASecretKey(env.asaID, JiraASASecretFieldMCPAPIKey):    "orig-mcp-key",
				})
			},
		},
		{
			name:    "put_clear_key_row_not_found",
			seed:    true,
			seedMCP: true,
			setup: func(t *testing.T, env *matrixEnv) (string, string, any) {
				env.hooks.OnUpdateJiraServiceAccount = func(_ context.Context, _ *store.JiraServiceAccount, _ time.Time) error {
					return store.ErrNotFound
				}
				return http.MethodPut, "/api/v1/jira/service-accounts/" + env.asaID, map[string]any{
					"clear_mcp_api_key": true, "updated": env.asaUpd,
				}
			},
			wantStatus: http.StatusNotFound,
			verify: func(t *testing.T, env *matrixEnv, _ *httptest.ResponseRecorder) {
				assertSecretKeys(t, env.srv, env.s, map[string]string{})
			},
		},

		// --- PUT: rename-only ---
		{
			name: "put_rename_row_name_conflict",
			seed: true,
			setup: func(t *testing.T, env *matrixEnv) (string, string, any) {
				env.hooks.OnUpdateJiraServiceAccount = func(_ context.Context, _ *store.JiraServiceAccount, _ time.Time) error {
					return store.ErrJiraServiceAccountNameConflict
				}
				return http.MethodPut, "/api/v1/jira/service-accounts/" + env.asaID, map[string]any{
					"name": "eng-renamed", "updated": env.asaUpd,
				}
			},
			wantStatus: http.StatusConflict,
			wantErrSub: ErrCodeJiraASANameConflict,
			verify: func(t *testing.T, env *matrixEnv, _ *httptest.ResponseRecorder) {
				row, err := env.s.GetJiraServiceAccount(context.Background(), env.asaID)
				require.NoError(t, err)
				assert.Equal(t, "eng-matrix", row.Name)
				assertSecretKeys(t, env.srv, env.s, map[string]string{
					JiraASASecretKey(env.asaID, JiraASASecretFieldClientSecret): "orig-client-secret",
				})
			},
		},
		{
			name: "put_rename_row_not_found",
			seed: true,
			setup: func(t *testing.T, env *matrixEnv) (string, string, any) {
				env.hooks.OnUpdateJiraServiceAccount = func(_ context.Context, _ *store.JiraServiceAccount, _ time.Time) error {
					return store.ErrNotFound
				}
				return http.MethodPut, "/api/v1/jira/service-accounts/" + env.asaID, map[string]any{
					"name": "eng-renamed", "updated": env.asaUpd,
				}
			},
			wantStatus: http.StatusNotFound,
			verify: func(t *testing.T, env *matrixEnv, _ *httptest.ResponseRecorder) {
				assertSecretKeys(t, env.srv, env.s, map[string]string{})
			},
		},

		// --- DELETE (row-first, sweep-after, R1) ---
		{
			name:    "delete_secret_error_after_row_delete_and_orphan_sweep_retry_succeeds",
			seed:    true,
			seedMCP: true,
			setup: func(t *testing.T, env *matrixEnv) (string, string, any) {
				env.fb.failDeleteFn = func(name string) error {
					if strings.HasSuffix(name, "."+JiraASASecretFieldMCPAPIKey) {
						return errors.New("secret delete unavailable")
					}
					return nil
				}
				return http.MethodDelete, "/api/v1/jira/service-accounts/" + env.asaID, nil
			},
			wantStatus: http.StatusInternalServerError,
			verify: func(t *testing.T, env *matrixEnv, rec *httptest.ResponseRecorder) {
				// rev2-O2: 500 body includes asa_id so an operator can retry orphan sweep.
				assert.Contains(t, rec.Body.String(), env.asaID)
				// Row is already gone (no link can attach); retrying DELETE runs
				// the rowMissing orphan sweep (404) and cleans all residual secrets.
				_, err := env.s.GetJiraServiceAccount(context.Background(), env.asaID)
				assert.ErrorIs(t, err, store.ErrNotFound)

				env.fb.mu.Lock()
				env.fb.failDeleteFn = nil
				env.fb.mu.Unlock()
				retryRec := doJiraASAAdminReq(t, env.srv, http.MethodDelete, "/api/v1/jira/service-accounts/"+env.asaID, nil)
				require.Equal(t, http.StatusNotFound, retryRec.Code, retryRec.Body.String())
				assertSecretKeys(t, env.srv, env.s, map[string]string{})
			},
		},
		{
			name:    "delete_ctx_cancel_after_first_secret_delete",
			seed:    true,
			seedMCP: true,
			setup: func(t *testing.T, env *matrixEnv) (string, string, any) {
				env.fb.onAfterDelete = func(name string) {
					if strings.HasSuffix(name, "."+JiraASASecretFieldClientSecret) {
						env.cancel()
					}
				}
				return http.MethodDelete, "/api/v1/jira/service-accounts/" + env.asaID, nil
			},
			wantStatus: http.StatusNoContent,
			verify: func(t *testing.T, env *matrixEnv, _ *httptest.ResponseRecorder) {
				rows, err := env.s.ListJiraServiceAccounts(context.Background())
				require.NoError(t, err)
				assert.Empty(t, rows)
				assertSecretKeys(t, env.srv, env.s, map[string]string{})
			},
		},
		{
			name: "delete_row_not_found_sweeps_orphan_secrets",
			setup: func(t *testing.T, env *matrixEnv) (string, string, any) {
				orphanID := uuid.New().String()
				require.NoError(t, env.srv.SetJiraASASecret(context.Background(), orphanID, JiraASASecretFieldClientSecret, "orphan-secret", "admin"))
				require.NoError(t, env.srv.SetJiraASASecret(context.Background(), orphanID, JiraASASecretFieldMCPAPIKey, "orphan-mcp", "admin"))
				return http.MethodDelete, "/api/v1/jira/service-accounts/" + orphanID, nil
			},
			wantStatus: http.StatusNotFound,
			verify: func(t *testing.T, env *matrixEnv, _ *httptest.ResponseRecorder) {
				assertSecretKeys(t, env.srv, env.s, map[string]string{})
			},
		},
		{
			name:    "delete_row_delete_error_preserves_row_and_secrets_and_retry_succeeds",
			seed:    true,
			seedMCP: true,
			setup: func(t *testing.T, env *matrixEnv) (string, string, any) {
				env.hooks.OnDeleteJiraServiceAccount = func(_ context.Context, _ string) error {
					return errors.New("db delete failed")
				}
				return http.MethodDelete, "/api/v1/jira/service-accounts/" + env.asaID, nil
			},
			wantStatus: http.StatusInternalServerError,
			verify: func(t *testing.T, env *matrixEnv, _ *httptest.ResponseRecorder) {
				// Row-first invariant: DB delete failed, so BOTH row and secrets remain intact.
				_, err := env.s.GetJiraServiceAccount(context.Background(), env.asaID)
				require.NoError(t, err)
				assertSecretKeys(t, env.srv, env.s, map[string]string{
					JiraASASecretKey(env.asaID, JiraASASecretFieldClientSecret): "orig-client-secret",
					JiraASASecretKey(env.asaID, JiraASASecretFieldMCPAPIKey):    "orig-mcp-key",
				})

				env.hooks.OnDeleteJiraServiceAccount = nil
				retryRec := doJiraASAAdminReq(t, env.srv, http.MethodDelete, "/api/v1/jira/service-accounts/"+env.asaID, nil)
				require.Equal(t, http.StatusNoContent, retryRec.Code, retryRec.Body.String())
				rows, err := env.s.ListJiraServiceAccounts(context.Background())
				require.NoError(t, err)
				assert.Empty(t, rows)
				assertSecretKeys(t, env.srv, env.s, map[string]string{})
			},
		},
		{
			name:    "delete_assign_race_before_row_delete_non_force_preserves_row_and_secrets",
			seed:    true,
			seedMCP: true,
			setup: func(t *testing.T, env *matrixEnv) (string, string, any) {
				proj := &store.Project{ID: uuid.New().String(), Name: "RaceNonForce", Slug: "race-non-force"}
				require.NoError(t, env.s.CreateProject(context.Background(), proj))
				var raced bool
				env.hooks.OnDeleteJiraServiceAccount = func(ctx context.Context, id string) error {
					if !raced {
						raced = true
						// Simulate AssignLink landing between pre-check and DeleteJiraServiceAccount.
						_, err := env.srv.JiraLinkService().AssignLink(ctx, jiraapp.AssignLinkInput{
							ProjectID:        proj.ID,
							ServiceAccountID: id,
							AccessLevel:      store.JiraAccessLevelRead,
						})
						require.NoError(t, err)
					}
					return env.hooks.Store.DeleteJiraServiceAccount(ctx, id)
				}
				return http.MethodDelete, "/api/v1/jira/service-accounts/" + env.asaID, nil
			},
			wantStatus: http.StatusConflict,
			wantErrSub: ErrCodeJiraASAInUse,
			verify: func(t *testing.T, env *matrixEnv, _ *httptest.ResponseRecorder) {
				// R1 invariant: row, link, AND all secrets remain intact (no half-deleted ASA).
				_, err := env.s.GetJiraServiceAccount(context.Background(), env.asaID)
				require.NoError(t, err)
				links, err := env.s.ListJiraProjectLinksByASA(context.Background(), env.asaID)
				require.NoError(t, err)
				assert.Len(t, links, 1)
				assertSecretKeys(t, env.srv, env.s, map[string]string{
					JiraASASecretKey(env.asaID, JiraASASecretFieldClientSecret): "orig-client-secret",
					JiraASASecretKey(env.asaID, JiraASASecretFieldMCPAPIKey):    "orig-mcp-key",
				})
			},
		},
		{
			name:    "delete_assign_race_before_row_delete_force_deletes_all",
			seed:    true,
			seedMCP: true,
			setup: func(t *testing.T, env *matrixEnv) (string, string, any) {
				proj := &store.Project{ID: uuid.New().String(), Name: "RaceForce", Slug: "race-force"}
				require.NoError(t, env.s.CreateProject(context.Background(), proj))
				var raced bool
				env.hooks.OnForceDeleteJiraServiceAccount = func(ctx context.Context, id string) ([]string, error) {
					if !raced {
						raced = true
						_, err := env.srv.JiraLinkService().AssignLink(ctx, jiraapp.AssignLinkInput{
							ProjectID:        proj.ID,
							ServiceAccountID: id,
							AccessLevel:      store.JiraAccessLevelRead,
						})
						require.NoError(t, err)
					}
					return env.hooks.Store.ForceDeleteJiraServiceAccount(ctx, id)
				}
				return http.MethodDelete, "/api/v1/jira/service-accounts/" + env.asaID + "?force=true", nil
			},
			wantStatus: http.StatusNoContent,
			verify: func(t *testing.T, env *matrixEnv, _ *httptest.ResponseRecorder) {
				rows, err := env.s.ListJiraServiceAccounts(context.Background())
				require.NoError(t, err)
				assert.Empty(t, rows)
				links, err := env.s.ListJiraProjectLinks(context.Background())
				require.NoError(t, err)
				assert.Empty(t, links)
				assertSecretKeys(t, env.srv, env.s, map[string]string{})
			},
		},
		{
			name:    "delete_force_secret_error_after_row_delete_and_orphan_sweep_retry_succeeds",
			seed:    true,
			seedMCP: true,
			setup: func(t *testing.T, env *matrixEnv) (string, string, any) {
				proj := &store.Project{ID: uuid.New().String(), Name: "ForceMatrix1", Slug: "force-matrix-1"}
				require.NoError(t, env.s.CreateProject(context.Background(), proj))
				require.NoError(t, env.s.CreateJiraProjectLink(context.Background(), &store.JiraProjectLink{
					ProjectID:        proj.ID,
					ServiceAccountID: env.asaID,
					AccessLevel:      store.JiraAccessLevelReadWrite,
				}))
				_, err := env.s.MutateJiraProjectLink(context.Background(), proj.ID, store.JiraProjectLinkMutation{
					Kind:                     store.JiraLinkMutationBind,
					ExpectedServiceAccountID: env.asaID,
					Binding: &store.JiraProjectBinding{
						ProjectID: proj.ID, CloudID: "cloud-1", JiraProjectID: "10001", JiraProjectKey: "ENG",
						VerifiedServiceAccountID: env.asaID,
					},
				})
				require.NoError(t, err)
				env.fb.failDeleteFn = func(name string) error {
					if strings.HasSuffix(name, "."+JiraASASecretFieldMCPAPIKey) {
						return errors.New("secret delete unavailable")
					}
					return nil
				}
				return http.MethodDelete, "/api/v1/jira/service-accounts/" + env.asaID + "?force=true", nil
			},
			wantStatus: http.StatusInternalServerError,
			verify: func(t *testing.T, env *matrixEnv, rec *httptest.ResponseRecorder) {
				// rev2-O2: 500 body includes asa_id so an operator can retry orphan sweep.
				assert.Contains(t, rec.Body.String(), env.asaID)
				// Row and links are atomically gone; retrying DELETE hits rowMissing (404)
				// and sweeps any leftover orphan secrets cleanly.
				_, err := env.s.GetJiraServiceAccount(context.Background(), env.asaID)
				assert.ErrorIs(t, err, store.ErrNotFound)
				links, err := env.s.ListJiraProjectLinks(context.Background())
				require.NoError(t, err)
				assert.Empty(t, links)

				env.fb.mu.Lock()
				env.fb.failDeleteFn = nil
				env.fb.mu.Unlock()
				retryRec := doJiraASAAdminReq(t, env.srv, http.MethodDelete, "/api/v1/jira/service-accounts/"+env.asaID+"?force=true", nil)
				require.Equal(t, http.StatusNotFound, retryRec.Code, retryRec.Body.String())
				assertSecretKeys(t, env.srv, env.s, map[string]string{})
			},
		},
		{
			name:    "delete_force_ctx_cancel_after_first_secret_delete",
			seed:    true,
			seedMCP: true,
			setup: func(t *testing.T, env *matrixEnv) (string, string, any) {
				proj := &store.Project{ID: uuid.New().String(), Name: "ForceMatrix2", Slug: "force-matrix-2"}
				require.NoError(t, env.s.CreateProject(context.Background(), proj))
				require.NoError(t, env.s.CreateJiraProjectLink(context.Background(), &store.JiraProjectLink{
					ProjectID:        proj.ID,
					ServiceAccountID: env.asaID,
					AccessLevel:      store.JiraAccessLevelRead,
				}))
				_, err := env.s.MutateJiraProjectLink(context.Background(), proj.ID, store.JiraProjectLinkMutation{
					Kind:                     store.JiraLinkMutationBind,
					ExpectedServiceAccountID: env.asaID,
					Binding: &store.JiraProjectBinding{
						ProjectID: proj.ID, CloudID: "cloud-1", JiraProjectID: "10002", JiraProjectKey: "OPS",
						VerifiedServiceAccountID: env.asaID,
					},
				})
				require.NoError(t, err)
				env.fb.onAfterDelete = func(name string) {
					if strings.HasSuffix(name, "."+JiraASASecretFieldClientSecret) {
						env.cancel()
					}
				}
				return http.MethodDelete, "/api/v1/jira/service-accounts/" + env.asaID + "?force=true", nil
			},
			wantStatus: http.StatusNoContent,
			verify: func(t *testing.T, env *matrixEnv, _ *httptest.ResponseRecorder) {
				rows, err := env.s.ListJiraServiceAccounts(context.Background())
				require.NoError(t, err)
				assert.Empty(t, rows)
				links, err := env.s.ListJiraProjectLinks(context.Background())
				require.NoError(t, err)
				assert.Empty(t, links)
				bindings, err := env.s.ListAllJiraProjectBindings(context.Background())
				require.NoError(t, err)
				assert.Empty(t, bindings)
				assertSecretKeys(t, env.srv, env.s, map[string]string{})
			},
		},
		{
			name:    "delete_force_row_delete_error_preserves_row_links_and_secrets_and_retry_succeeds",
			seed:    true,
			seedMCP: true,
			setup: func(t *testing.T, env *matrixEnv) (string, string, any) {
				proj := &store.Project{ID: uuid.New().String(), Name: "ForceMatrix3", Slug: "force-matrix-3"}
				require.NoError(t, env.s.CreateProject(context.Background(), proj))
				require.NoError(t, env.s.CreateJiraProjectLink(context.Background(), &store.JiraProjectLink{
					ProjectID:        proj.ID,
					ServiceAccountID: env.asaID,
					AccessLevel:      store.JiraAccessLevelRead,
				}))
				env.hooks.OnForceDeleteJiraServiceAccount = func(_ context.Context, _ string) ([]string, error) {
					return nil, errors.New("db force delete failed")
				}
				return http.MethodDelete, "/api/v1/jira/service-accounts/" + env.asaID + "?force=true", nil
			},
			wantStatus: http.StatusInternalServerError,
			verify: func(t *testing.T, env *matrixEnv, _ *httptest.ResponseRecorder) {
				// Row-first invariant: ForceDelete failed, so row, link, AND secrets all remain intact.
				_, err := env.s.GetJiraServiceAccount(context.Background(), env.asaID)
				require.NoError(t, err)
				links, err := env.s.ListJiraProjectLinks(context.Background())
				require.NoError(t, err)
				assert.Len(t, links, 1)
				assertSecretKeys(t, env.srv, env.s, map[string]string{
					JiraASASecretKey(env.asaID, JiraASASecretFieldClientSecret): "orig-client-secret",
					JiraASASecretKey(env.asaID, JiraASASecretFieldMCPAPIKey):    "orig-mcp-key",
				})

				env.hooks.OnForceDeleteJiraServiceAccount = nil
				retryRec := doJiraASAAdminReq(t, env.srv, http.MethodDelete, "/api/v1/jira/service-accounts/"+env.asaID+"?force=true", nil)
				require.Equal(t, http.StatusNoContent, retryRec.Code, retryRec.Body.String())
				rows, err := env.s.ListJiraServiceAccounts(context.Background())
				require.NoError(t, err)
				assert.Empty(t, rows)
				links, err = env.s.ListJiraProjectLinks(context.Background())
				require.NoError(t, err)
				assert.Empty(t, links)
				assertSecretKeys(t, env.srv, env.s, map[string]string{})
			},
		},
		// --- Commit-context deadline expiry & persist-then-error cells ---
		{
			name:          "post_commit_deadline_at_row",
			commitTimeout: 50 * time.Millisecond,
			setup: func(t *testing.T, env *matrixEnv) (string, string, any) {
				env.hooks.OnCreateJiraServiceAccount = func(ctx context.Context, _ *store.JiraServiceAccount) error {
					<-ctx.Done()
					return ctx.Err()
				}
				return http.MethodPost, "/api/v1/jira/service-accounts", map[string]any{
					"name": "eng-post-dl-row", "client_id": "cid-dl-1", "client_secret": "s-dl-1", "mcp_api_key": "m-dl-1",
				}
			},
			wantStatus: http.StatusInternalServerError,
			verify: func(t *testing.T, env *matrixEnv, _ *httptest.ResponseRecorder) {
				rows, err := env.s.ListJiraServiceAccounts(context.Background())
				require.NoError(t, err)
				assert.Empty(t, rows)
				assertSecretKeys(t, env.srv, env.s, map[string]string{})
			},
		},
		{
			name:          "post_commit_deadline_at_secret_step2",
			commitTimeout: 50 * time.Millisecond,
			setup: func(t *testing.T, env *matrixEnv) (string, string, any) {
				env.fb.afterSetErrFn = func(ctx context.Context, name string) error {
					if strings.HasSuffix(name, "."+JiraASASecretFieldMCPAPIKey) {
						<-ctx.Done()
						return ctx.Err()
					}
					return nil
				}
				return http.MethodPost, "/api/v1/jira/service-accounts", map[string]any{
					"name": "eng-post-dl-sec", "client_id": "cid-dl-2", "client_secret": "s-dl-2", "mcp_api_key": "m-dl-2",
				}
			},
			wantStatus: http.StatusInternalServerError,
			verify: func(t *testing.T, env *matrixEnv, _ *httptest.ResponseRecorder) {
				rows, err := env.s.ListJiraServiceAccounts(context.Background())
				require.NoError(t, err)
				assert.Empty(t, rows)
				assertSecretKeys(t, env.srv, env.s, map[string]string{})
			},
		},
		{
			name:          "put_set_key_commit_deadline_at_row",
			seed:          true,
			commitTimeout: 50 * time.Millisecond,
			setup: func(t *testing.T, env *matrixEnv) (string, string, any) {
				env.hooks.OnUpdateJiraServiceAccount = func(ctx context.Context, _ *store.JiraServiceAccount, _ time.Time) error {
					<-ctx.Done()
					return ctx.Err()
				}
				return http.MethodPut, "/api/v1/jira/service-accounts/" + env.asaID, map[string]any{
					"mcp_api_key": "new-mcp-dl", "updated": env.asaUpd,
				}
			},
			wantStatus: http.StatusInternalServerError,
			verify: func(t *testing.T, env *matrixEnv, _ *httptest.ResponseRecorder) {
				row, err := env.s.GetJiraServiceAccount(context.Background(), env.asaID)
				require.NoError(t, err)
				assert.False(t, row.MCPKeyPresent)
				assertSecretKeys(t, env.srv, env.s, map[string]string{
					JiraASASecretKey(env.asaID, JiraASASecretFieldClientSecret): "orig-client-secret",
				})
			},
		},
		{
			name:          "put_rotate_client_id_and_secret_commit_deadline_at_row",
			seed:          true,
			commitTimeout: 50 * time.Millisecond,
			setup: func(t *testing.T, env *matrixEnv) (string, string, any) {
				env.hooks.OnUpdateJiraServiceAccount = func(ctx context.Context, _ *store.JiraServiceAccount, _ time.Time) error {
					<-ctx.Done()
					return ctx.Err()
				}
				return http.MethodPut, "/api/v1/jira/service-accounts/" + env.asaID, map[string]any{
					"client_id":     "cid-rotated-dl",
					"client_secret": "rotated-secret-dl",
					"mcp_api_key":   "new-mcp-dl",
					"updated":       env.asaUpd,
				}
			},
			wantStatus: http.StatusInternalServerError,
			verify: func(t *testing.T, env *matrixEnv, _ *httptest.ResponseRecorder) {
				row, err := env.s.GetJiraServiceAccount(context.Background(), env.asaID)
				require.NoError(t, err)
				assert.Equal(t, "cid-matrix", row.ClientID)
				assert.False(t, row.MCPKeyPresent)
				assertSecretKeys(t, env.srv, env.s, map[string]string{
					JiraASASecretKey(env.asaID, JiraASASecretFieldClientSecret): "orig-client-secret",
				})
			},
		},
		{
			name:          "put_clear_key_commit_deadline_at_row",
			seed:          true,
			seedMCP:       true,
			commitTimeout: 50 * time.Millisecond,
			setup: func(t *testing.T, env *matrixEnv) (string, string, any) {
				env.hooks.OnUpdateJiraServiceAccount = func(ctx context.Context, _ *store.JiraServiceAccount, _ time.Time) error {
					<-ctx.Done()
					return ctx.Err()
				}
				return http.MethodPut, "/api/v1/jira/service-accounts/" + env.asaID, map[string]any{
					"clear_mcp_api_key": true, "updated": env.asaUpd,
				}
			},
			wantStatus: http.StatusInternalServerError,
			verify: func(t *testing.T, env *matrixEnv, _ *httptest.ResponseRecorder) {
				row, err := env.s.GetJiraServiceAccount(context.Background(), env.asaID)
				require.NoError(t, err)
				assert.True(t, row.MCPKeyPresent)
				assertSecretKeys(t, env.srv, env.s, map[string]string{
					JiraASASecretKey(env.asaID, JiraASASecretFieldClientSecret): "orig-client-secret",
					JiraASASecretKey(env.asaID, JiraASASecretFieldMCPAPIKey):    "orig-mcp-key",
				})
			},
		},
		{
			name:          "put_set_key_persist_then_deadline_at_secret",
			seed:          true,
			commitTimeout: 50 * time.Millisecond,
			setup: func(t *testing.T, env *matrixEnv) (string, string, any) {
				var tripped bool
				env.fb.afterSetErrFn = func(ctx context.Context, name string) error {
					if !tripped && strings.HasSuffix(name, "."+JiraASASecretFieldMCPAPIKey) {
						tripped = true
						<-ctx.Done()
						return ctx.Err()
					}
					return nil
				}
				return http.MethodPut, "/api/v1/jira/service-accounts/" + env.asaID, map[string]any{
					"mcp_api_key": "persisted-then-timed-out", "updated": env.asaUpd,
				}
			},
			wantStatus: http.StatusInternalServerError,
			verify: func(t *testing.T, env *matrixEnv, _ *httptest.ResponseRecorder) {
				row, err := env.s.GetJiraServiceAccount(context.Background(), env.asaID)
				require.NoError(t, err)
				assert.False(t, row.MCPKeyPresent)
				assertSecretKeys(t, env.srv, env.s, map[string]string{
					JiraASASecretKey(env.asaID, JiraASASecretFieldClientSecret): "orig-client-secret",
				})
			},
		},
		{
			name:          "put_clear_key_persist_then_deadline_at_secret",
			seed:          true,
			seedMCP:       true,
			commitTimeout: 50 * time.Millisecond,
			setup: func(t *testing.T, env *matrixEnv) (string, string, any) {
				var tripped bool
				env.fb.afterDeleteErrFn = func(ctx context.Context, name string) error {
					if !tripped && strings.HasSuffix(name, "."+JiraASASecretFieldMCPAPIKey) {
						tripped = true
						<-ctx.Done()
						return ctx.Err()
					}
					return nil
				}
				return http.MethodPut, "/api/v1/jira/service-accounts/" + env.asaID, map[string]any{
					"clear_mcp_api_key": true, "updated": env.asaUpd,
				}
			},
			wantStatus: http.StatusInternalServerError,
			verify: func(t *testing.T, env *matrixEnv, _ *httptest.ResponseRecorder) {
				row, err := env.s.GetJiraServiceAccount(context.Background(), env.asaID)
				require.NoError(t, err)
				assert.True(t, row.MCPKeyPresent)
				assertSecretKeys(t, env.srv, env.s, map[string]string{
					JiraASASecretKey(env.asaID, JiraASASecretFieldClientSecret): "orig-client-secret",
					JiraASASecretKey(env.asaID, JiraASASecretFieldMCPAPIKey):    "orig-mcp-key",
				})
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newMatrixEnv(t)
			if tc.seed {
				seedASA(t, env, tc.seedMCP)
			}
			if tc.commitTimeout > 0 {
				origTimeout := jiraASACommitTimeout
				jiraASACommitTimeout = tc.commitTimeout
				t.Cleanup(func() { jiraASACommitTimeout = origTimeout })
			}
			reqCtx, cancel := context.WithCancel(context.Background())
			defer cancel()
			env.cancel = cancel

			method, path, body := tc.setup(t, env)
			rec := doJiraASAAdminReqWithCtx(t, reqCtx, env.srv, method, path, body)
			require.Equal(t, tc.wantStatus, rec.Code, rec.Body.String())
			if tc.wantErrSub != "" {
				assert.Contains(t, rec.Body.String(), tc.wantErrSub)
			}
			tc.verify(t, env, rec)
		})
	}
}

func TestJiraASAAPI_DeleteEmitsMutationAudit(t *testing.T) {
	srv, s := testServer(t)
	setExperimentOverrides(t, srv, map[string]bool{experiments.JiraIntegration: true})
	_, ts := newFakeAtlassianServer(t)
	configureJiraTestSite(srv, ts)

	rec := doJiraASAAdminReq(t, srv, http.MethodPost, "/api/v1/jira/service-accounts", map[string]any{
		"name":          "eng-audit-del",
		"client_id":     "cid-audit-del",
		"client_secret": "secret-audit-del",
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var created JiraServiceAccountResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created))

	delRec := doJiraASAAdminReq(t, srv, http.MethodDelete, "/api/v1/jira/service-accounts/"+created.ID, nil)
	require.Equal(t, http.StatusNoContent, delRec.Code, delRec.Body.String())

	ctx := context.Background()
	var records []*store.MutationAuditRecord
	require.Eventually(t, func() bool {
		var err error
		records, _, err = s.ListMutationAudits(ctx, store.MutationAuditFilter{
			MutationType: "jira.service_account.delete",
		})
		return err == nil && len(records) == 1
	}, 2*time.Second, 20*time.Millisecond, "expected jira.service_account.delete mutation audit record")

	got := records[0]
	assert.Equal(t, "jira.service_account.delete", got.MutationType)
	assert.Equal(t, "jira_service_account", got.TargetType)
	assert.Equal(t, created.ID, got.TargetID)
	assert.NotEmpty(t, got.ActorPrincipalID)

	var before map[string]any
	require.NoError(t, json.Unmarshal([]byte(got.BeforeSummary), &before))
	assert.Equal(t, created.ID, before["asa_id"])
	assert.Equal(t, "eng-audit-del", before["asa_name"])
}

func TestJiraASAAPI_VerifyMCPSecretBackendErrorRecordsErrorCode(t *testing.T) {
	srv, s := testServer(t)
	setExperimentOverrides(t, srv, map[string]bool{experiments.JiraIntegration: true})
	_, ts := newFakeAtlassianServer(t)
	configureJiraTestSite(srv, ts)

	localBackend := secret.NewLocalBackendWithCipher(s, srv.hubID, srv.cipher)
	fb := &failingGetSecretBackend{SecretBackend: localBackend}
	srv.SetSecretBackend(fb)

	rec := doJiraASAAdminReq(t, srv, http.MethodPost, "/api/v1/jira/service-accounts", map[string]any{
		"name":          "eng-verify-mcp-err",
		"client_id":     "cid-verify-mcp-err",
		"client_secret": "original-secret",
		"mcp_api_key":   "original-mcp-key",
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var created JiraServiceAccountResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created))
	require.True(t, created.MCPKeyPresent)

	// Inject a non-NotFound secret-backend error on mcp_api_key.
	fb.mu.Lock()
	fb.failGetKey = JiraASASecretKey(created.ID, JiraASASecretFieldMCPAPIKey)
	fb.failErr = errors.New("kms read timeout")
	fb.mu.Unlock()

	verRec := doJiraASAAdminReq(t, srv, http.MethodPost, "/api/v1/jira/service-accounts/"+created.ID+"/verify", nil)
	require.Equal(t, http.StatusOK, verRec.Code, verRec.Body.String())
	var verified JiraServiceAccountResponse
	require.NoError(t, json.Unmarshal(verRec.Body.Bytes(), &verified))
	assert.Equal(t, store.JiraASAStateOK, verified.Status.State)
	assert.True(t, verified.MCPKeyPresent, "verify must leave mcp_key_present untouched")
	require.NotNil(t, verified.Status.MCPOK, "secret backend error must not be treated as key absent")
	assert.False(t, *verified.Status.MCPOK)
	assert.Equal(t, ErrCodeJiraASASecretBackendError, verified.Status.MCPErrorCode)
}

func TestJiraASAAPI_PutClientIDChangeSecretLoadErrorClassification(t *testing.T) {
	srv, s := testServer(t)
	setExperimentOverrides(t, srv, map[string]bool{experiments.JiraIntegration: true})
	_, ts := newFakeAtlassianServer(t)
	configureJiraTestSite(srv, ts)

	localBackend := secret.NewLocalBackendWithCipher(s, srv.hubID, srv.cipher)
	fb := &failingGetSecretBackend{SecretBackend: localBackend}
	srv.SetSecretBackend(fb)

	rec := doJiraASAAdminReq(t, srv, http.MethodPost, "/api/v1/jira/service-accounts", map[string]any{
		"name":          "eng-put-cid-err",
		"client_id":     "cid-original",
		"client_secret": "original-secret",
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var created JiraServiceAccountResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created))

	secretKey := JiraASASecretKey(created.ID, JiraASASecretFieldClientSecret)

	// Transient secret-backend error when loading existing client_secret -> 500 secret_backend_error.
	fb.mu.Lock()
	fb.failGetKey = secretKey
	fb.failErr = errors.New("kms unavailable")
	fb.mu.Unlock()

	updErrRec := doJiraASAAdminReq(t, srv, http.MethodPut, "/api/v1/jira/service-accounts/"+created.ID, map[string]any{
		"client_id": "cid-updated",
		"updated":   created.Updated,
	})
	require.Equal(t, http.StatusInternalServerError, updErrRec.Code, updErrRec.Body.String())
	assert.Contains(t, updErrRec.Body.String(), ErrCodeJiraASASecretBackendError)

	// Missing existing client_secret (store.ErrNotFound) -> 422 asa_auth_failed.
	fb.mu.Lock()
	fb.failGetKey = secretKey
	fb.failErr = store.ErrNotFound
	fb.mu.Unlock()

	updNotFoundRec := doJiraASAAdminReq(t, srv, http.MethodPut, "/api/v1/jira/service-accounts/"+created.ID, map[string]any{
		"client_id": "cid-updated",
		"updated":   created.Updated,
	})
	require.Equal(t, http.StatusUnprocessableEntity, updNotFoundRec.Code, updNotFoundRec.Body.String())
	assert.Contains(t, updNotFoundRec.Body.String(), jiraapp.ErrCodeASAAuthFailed)
}

func TestJiraASAAPI_AssignedProjectsAndDeleteForce(t *testing.T) {
	srv, s := testServer(t)
	setExperimentOverrides(t, srv, map[string]bool{experiments.JiraIntegration: true})
	_, ts := newFakeAtlassianServer(t)
	configureJiraTestSite(srv, ts)

	rec := doJiraASAAdminReq(t, srv, http.MethodPost, "/api/v1/jira/service-accounts", map[string]any{
		"name":          "eng-linked",
		"client_id":     "cid-linked",
		"client_secret": "sec-linked",
		"mcp_api_key":   "mcp-linked",
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var created JiraServiceAccountResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created))

	ctx := context.Background()
	pB := &store.Project{ID: uuid.New().String(), Name: "Bravo", Slug: "bravo"}
	pA := &store.Project{ID: uuid.New().String(), Name: "Alpha", Slug: "alpha"}
	require.NoError(t, s.CreateProject(ctx, pB))
	require.NoError(t, s.CreateProject(ctx, pA))
	for _, p := range []*store.Project{pB, pA} {
		require.NoError(t, s.CreateJiraProjectLink(ctx, &store.JiraProjectLink{
			ProjectID:        p.ID,
			ServiceAccountID: created.ID,
			AccessLevel:      store.JiraAccessLevelReadWrite,
		}))
		_, err := s.MutateJiraProjectLink(ctx, p.ID, store.JiraProjectLinkMutation{
			Kind:                     store.JiraLinkMutationBind,
			ExpectedServiceAccountID: created.ID,
			Binding: &store.JiraProjectBinding{
				ProjectID:                p.ID,
				CloudID:                  "a1b2c3d4-0000-4000-8000-000000000001",
				JiraProjectID:            "10001",
				JiraProjectKey:           "ENG",
				VerifiedServiceAccountID: created.ID,
			},
		})
		require.NoError(t, err)
	}

	// GET list populates assigned_project_count and sorted assigned_projects.
	listRec := doJiraASAAdminReq(t, srv, http.MethodGet, "/api/v1/jira/service-accounts", nil)
	require.Equal(t, http.StatusOK, listRec.Code, listRec.Body.String())
	var listResp JiraServiceAccountListResponse
	require.NoError(t, json.Unmarshal(listRec.Body.Bytes(), &listResp))
	require.Len(t, listResp.ServiceAccounts, 1)
	assert.Equal(t, 2, listResp.ServiceAccounts[0].AssignedProjectCount)
	assert.Equal(t, []string{"Alpha", "Bravo"}, listResp.ServiceAccounts[0].AssignedProjects)

	// Verify response also populates assigned_projects.
	verifyRec := doJiraASAAdminReq(t, srv, http.MethodPost, "/api/v1/jira/service-accounts/"+created.ID+"/verify", nil)
	require.Equal(t, http.StatusOK, verifyRec.Code, verifyRec.Body.String())
	var verified JiraServiceAccountResponse
	require.NoError(t, json.Unmarshal(verifyRec.Body.Bytes(), &verified))
	assert.Equal(t, 2, verified.AssignedProjectCount)
	assert.Equal(t, []string{"Alpha", "Bravo"}, verified.AssignedProjects)

	// DELETE without ?force=true returns 409 asa_in_use listing assigned projects,
	// leaving ASA, links, bindings, and secrets untouched.
	delConflictRec := doJiraASAAdminReq(t, srv, http.MethodDelete, "/api/v1/jira/service-accounts/"+created.ID, nil)
	require.Equal(t, http.StatusConflict, delConflictRec.Code, delConflictRec.Body.String())
	assert.Contains(t, delConflictRec.Body.String(), ErrCodeJiraASAInUse)
	assert.Contains(t, delConflictRec.Body.String(), "Alpha")
	assert.Contains(t, delConflictRec.Body.String(), "Bravo")
	assert.True(t, srv.HasJiraASASecret(ctx, created.ID, JiraASASecretFieldClientSecret))
	_, err := s.GetJiraServiceAccount(ctx, created.ID)
	require.NoError(t, err)

	// Warm the minter cache so we can verify force-delete invalidates it.
	_, err = srv.JiraMinter().MintForASA(ctx, created.ID, jiraapp.AccessLevelRead)
	require.NoError(t, err)

	// DELETE with ?force=true atomically removes links + bindings + ASA + secrets.
	delForceRec := doJiraASAAdminReq(t, srv, http.MethodDelete, "/api/v1/jira/service-accounts/"+created.ID+"?force=true", nil)
	require.Equal(t, http.StatusNoContent, delForceRec.Code, delForceRec.Body.String())

	_, err = s.GetJiraServiceAccount(ctx, created.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)
	links, err := s.ListJiraProjectLinks(ctx)
	require.NoError(t, err)
	assert.Empty(t, links)
	bindings, err := s.ListAllJiraProjectBindings(ctx)
	require.NoError(t, err)
	assert.Empty(t, bindings)
	assert.False(t, srv.HasJiraASASecret(ctx, created.ID, JiraASASecretFieldClientSecret))
	assert.False(t, srv.HasJiraASASecret(ctx, created.ID, JiraASASecretFieldMCPAPIKey))

	// Minter cache was invalidated, so minting now fails (no cached token returned).
	_, err = srv.JiraMinter().MintForASA(ctx, created.ID, jiraapp.AccessLevelRead)
	require.Error(t, err)
}

func TestJiraSiteAPI_SiteChangeAndDisconnect409Force(t *testing.T) {
	srv, s := testServer(t)
	setExperimentOverrides(t, srv, map[string]bool{experiments.JiraIntegration: true})
	_, ts := newFakeAtlassianServer(t)
	configureJiraTestSite(srv, ts)

	ctx := context.Background()
	asa := &store.JiraServiceAccount{
		Name:          "site-asa",
		ClientID:      "cid-site",
		AccountID:     "712020:site",
		DisplayName:   "Site ASA",
		GrantedScopes: []string{"read:jira-work", "write:jira-work"},
		Status:        store.JiraServiceAccountStatus{State: store.JiraASAStateOK},
	}
	require.NoError(t, s.CreateJiraServiceAccount(ctx, asa))
	proj := &store.Project{ID: uuid.New().String(), Name: "LinkedProj", Slug: "linked-proj"}
	require.NoError(t, s.CreateProject(ctx, proj))
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	require.NoError(t, s.CreateJiraProjectLink(ctx, &store.JiraProjectLink{
		ProjectID:        proj.ID,
		ServiceAccountID: asa.ID,
		AccessLevel:      store.JiraAccessLevelReadWrite,
		Status:           store.JiraProjectLinkStatus{State: store.JiraLinkStateOK, CheckedAt: &now},
	}))
	_, err := s.MutateJiraProjectLink(ctx, proj.ID, store.JiraProjectLinkMutation{
		Kind:                     store.JiraLinkMutationBind,
		ExpectedServiceAccountID: asa.ID,
		Binding: &store.JiraProjectBinding{
			ProjectID:                proj.ID,
			CloudID:                  "11111111-2222-3333-4444-555555555555",
			JiraProjectID:            "10001",
			JiraProjectKey:           "ENG",
			VerifiedServiceAccountID: asa.ID,
		},
	})
	require.NoError(t, err)

	// 1. Non-site-changing PUT (toggling webhooks_enabled) succeeds without force
	// and leaves link status ok.
	rec := doJiraASAAdminReq(t, srv, http.MethodPut, "/api/v1/jira", map[string]any{
		"webhooks_enabled": true,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	rm1, err := srv.JiraLinkService().BuildProjectJiraReadModel(ctx, proj.ID, jiraapp.ProjectReadModelOptions{})
	require.NoError(t, err)
	assert.Equal(t, store.JiraLinkStateOK, rm1.Status.State)
	assert.True(t, rm1.EffectiveReady)

	// 2. Site change (new cloud_id) without ?force=true -> 409 jira_site_has_links.
	newCloudID := "b2c3d4e5-0000-4000-8000-000000000002"
	recConflict := doJiraASAAdminReq(t, srv, http.MethodPut, "/api/v1/jira", map[string]any{
		"site_url": "https://other.atlassian.net",
		"cloud_id": newCloudID,
	})
	require.Equal(t, http.StatusConflict, recConflict.Code, recConflict.Body.String())
	assert.Contains(t, recConflict.Body.String(), ErrCodeJiraSiteHasLinks)
	assert.Contains(t, recConflict.Body.String(), "LinkedProj")
	assert.Equal(t, "https://acme.atlassian.net", srv.effectiveJiraConfig().SiteURL)

	// 3. Site change with ?force=true persists config without mutating link rows;
	// read model derives site_mismatch for the old-cloud binding.
	recForce := doJiraASAAdminReq(t, srv, http.MethodPut, "/api/v1/jira?force=true", map[string]any{
		"site_url": "https://other.atlassian.net",
		"cloud_id": newCloudID,
	})
	require.Equal(t, http.StatusOK, recForce.Code, recForce.Body.String())
	assert.Equal(t, "https://other.atlassian.net", srv.effectiveJiraConfig().SiteURL)
	assert.Equal(t, newCloudID, srv.effectiveJiraConfig().CloudID)

	linkAfterForce, err := s.GetJiraProjectLink(ctx, proj.ID)
	require.NoError(t, err)
	assert.Equal(t, store.JiraLinkStateOK, linkAfterForce.Status.State, "site_mismatch is derived, never stored")

	rmAfterForce, err := srv.JiraLinkService().BuildProjectJiraReadModel(ctx, proj.ID, jiraapp.ProjectReadModelOptions{})
	require.NoError(t, err)
	assert.Equal(t, jiraapp.DerivedLinkStateSiteMismatch, rmAfterForce.Status.State)
	assert.False(t, rmAfterForce.EffectiveReady)
	require.Len(t, rmAfterForce.Bindings, 1)
	assert.True(t, rmAfterForce.Bindings[0].SiteMismatch)

	// 4. DisconnectJiraSite without force returns ErrJiraSiteHasLinks without clearing site.
	blocking, err := srv.DisconnectJiraSite(ctx, false, "admin@example.com")
	require.ErrorIs(t, err, ErrJiraSiteHasLinks)
	require.Len(t, blocking, 1)
	assert.Equal(t, "LinkedProj", blocking[0].Name)
	assert.Equal(t, "https://other.atlassian.net", srv.effectiveJiraConfig().SiteURL)

	// 5. DisconnectJiraSite with force clears site; read model derives site_mismatch.
	_, err = srv.DisconnectJiraSite(ctx, true, "admin@example.com")
	require.NoError(t, err)
	assert.Empty(t, srv.effectiveJiraConfig().SiteURL)
	assert.Empty(t, srv.effectiveJiraConfig().CloudID)

	rmAfterDisconnect, err := srv.JiraLinkService().BuildProjectJiraReadModel(ctx, proj.ID, jiraapp.ProjectReadModelOptions{})
	require.NoError(t, err)
	assert.Equal(t, jiraapp.DerivedLinkStateSiteMismatch, rmAfterDisconnect.Status.State)
	assert.False(t, rmAfterDisconnect.EffectiveReady)
	require.Len(t, rmAfterDisconnect.Bindings, 1)
	assert.True(t, rmAfterDisconnect.Bindings[0].SiteMismatch)
}

// R2 regression test: concurrent reassign between BindProject's access proof
// (under asaRW, which can see OPS) and MutateJiraProjectLink(Bind) must fail with
// 409 and leave OPS unbound under asaRO (which cannot see OPS).
func TestJiraLinksAPI_BindReassignRaceReturns409AndDoesNotBindInvisible(t *testing.T) {
	var hooks *hubstorefakes.HookStore
	srv, s, _, fault := testServerWithStoreFault(t, func(inner store.Store, _ *storeFaultSwitch) *hubstorefakes.HookStore {
		hooks = &hubstorefakes.HookStore{Store: inner}
		return hooks
	})
	setExperimentOverrides(t, srv, map[string]bool{experiments.JiraIntegration: true})

	// Fake Atlassian: cid-rw sees ENG & OPS; cid-ro sees ENG only.
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/oauth/token":
			var req struct {
				ClientID string `json:"client_id"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": "tok-" + req.ClientID,
				"expires_in":   3600,
				"scope":        "read:jira-work write:jira-work read:jira-user",
			})
		case "/ex/jira/11111111-2222-3333-4444-555555555555/rest/api/3/project/OPS",
			"/ex/jira/11111111-2222-3333-4444-555555555555/rest/api/3/project/10002":
			if r.Header.Get("Authorization") == "Bearer tok-cid-rw" {
				_, _ = w.Write([]byte(`{"id":"10002","key":"OPS","name":"Operations"}`))
				return
			}
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ts.Close()
	configureJiraTestSite(srv, ts)

	ctx := context.Background()
	asaRW := &store.JiraServiceAccount{
		Name: "asa-rw", ClientID: "cid-rw", AccountID: "712020:rw", DisplayName: "RW",
		GrantedScopes: []string{"read:jira-work", "write:jira-work"},
		Status:        store.JiraServiceAccountStatus{State: store.JiraASAStateOK},
	}
	asaRO := &store.JiraServiceAccount{
		Name: "asa-ro", ClientID: "cid-ro", AccountID: "712020:ro", DisplayName: "RO",
		GrantedScopes: []string{"read:jira-work"},
		Status:        store.JiraServiceAccountStatus{State: store.JiraASAStateOK},
	}
	require.NoError(t, s.CreateJiraServiceAccount(ctx, asaRW))
	require.NoError(t, s.CreateJiraServiceAccount(ctx, asaRO))
	require.NoError(t, srv.SetJiraASASecret(ctx, asaRW.ID, JiraASASecretFieldClientSecret, "sec-rw", "admin"))
	require.NoError(t, srv.SetJiraASASecret(ctx, asaRO.ID, JiraASASecretFieldClientSecret, "sec-ro", "admin"))

	proj := &store.Project{ID: uuid.New().String(), Name: "BindRace", Slug: "bind-race"}
	require.NoError(t, s.CreateProject(ctx, proj))
	_, err := srv.JiraLinkService().AssignLink(ctx, jiraapp.AssignLinkInput{
		ProjectID: proj.ID, ServiceAccountID: asaRW.ID, AccessLevel: store.JiraAccessLevelRead,
	})
	require.NoError(t, err)

	var raced bool
	hooks.OnMutateJiraProjectLink = func(c context.Context, projectID string, op store.JiraProjectLinkMutation) (*store.JiraProjectLinkMutationResult, error) {
		if !raced && op.Kind == store.JiraLinkMutationBind {
			raced = true
			_, assignErr := srv.JiraLinkService().AssignLink(c, jiraapp.AssignLinkInput{
				ProjectID: proj.ID, ServiceAccountID: asaRO.ID, AccessLevel: store.JiraAccessLevelRead,
			})
			require.NoError(t, assignErr)
		}
		return hooks.Store.MutateJiraProjectLink(c, projectID, op)
	}
	fault.Arm()

	rec := doJiraASAAdminReq(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/jira/bindings", map[string]any{
		"jira_project_key": "OPS",
	})
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())

	link, err := s.GetJiraProjectLink(ctx, proj.ID)
	require.NoError(t, err)
	assert.Equal(t, asaRO.ID, link.ServiceAccountID)
	bindings, err := s.ListJiraProjectBindings(ctx, proj.ID)
	require.NoError(t, err)
	assert.Empty(t, bindings, "OPS must not be bound under asaRO which cannot see it")
}

// R2 regression test: a VerifyProject started under ASA A that finishes after
// a concurrent reassign to ASA B must return 409 and must not overwrite B's
// binding_lost status with A's stale ok.
func TestJiraLinksAPI_VerifyReassignRaceReturns409AndPreservesNewASAStatus(t *testing.T) {
	var hooks *hubstorefakes.HookStore
	srv, s, _, fault := testServerWithStoreFault(t, func(inner store.Store, _ *storeFaultSwitch) *hubstorefakes.HookStore {
		hooks = &hubstorefakes.HookStore{Store: inner}
		return hooks
	})
	setExperimentOverrides(t, srv, map[string]bool{experiments.JiraIntegration: true})

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/oauth/token":
			var req struct {
				ClientID string `json:"client_id"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": "tok-" + req.ClientID,
				"expires_in":   3600,
				"scope":        "read:jira-work write:jira-work read:jira-user",
			})
		case "/ex/jira/11111111-2222-3333-4444-555555555555/rest/api/3/project/OPS",
			"/ex/jira/11111111-2222-3333-4444-555555555555/rest/api/3/project/10002":
			if r.Header.Get("Authorization") == "Bearer tok-cid-rw" {
				_, _ = w.Write([]byte(`{"id":"10002","key":"OPS","name":"Operations"}`))
				return
			}
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ts.Close()
	configureJiraTestSite(srv, ts)

	ctx := context.Background()
	asaRW := &store.JiraServiceAccount{
		Name: "asa-vrw", ClientID: "cid-rw", AccountID: "712020:vrw", DisplayName: "RW",
		GrantedScopes: []string{"read:jira-work", "write:jira-work"},
		Status:        store.JiraServiceAccountStatus{State: store.JiraASAStateOK},
	}
	asaRO := &store.JiraServiceAccount{
		Name: "asa-vro", ClientID: "cid-ro", AccountID: "712020:vro", DisplayName: "RO",
		GrantedScopes: []string{"read:jira-work"},
		Status:        store.JiraServiceAccountStatus{State: store.JiraASAStateOK},
	}
	require.NoError(t, s.CreateJiraServiceAccount(ctx, asaRW))
	require.NoError(t, s.CreateJiraServiceAccount(ctx, asaRO))
	require.NoError(t, srv.SetJiraASASecret(ctx, asaRW.ID, JiraASASecretFieldClientSecret, "sec-rw", "admin"))
	require.NoError(t, srv.SetJiraASASecret(ctx, asaRO.ID, JiraASASecretFieldClientSecret, "sec-ro", "admin"))

	proj := &store.Project{ID: uuid.New().String(), Name: "VerifyRace", Slug: "verify-race"}
	require.NoError(t, s.CreateProject(ctx, proj))
	_, err := srv.JiraLinkService().AssignLink(ctx, jiraapp.AssignLinkInput{
		ProjectID: proj.ID, ServiceAccountID: asaRW.ID, AccessLevel: store.JiraAccessLevelRead,
	})
	require.NoError(t, err)
	_, err = srv.JiraLinkService().BindProject(ctx, jiraapp.BindProjectInput{
		ProjectID: proj.ID, JiraProjectKey: "OPS",
	})
	require.NoError(t, err)

	// Reassign to asaRO right before VerifyProject's locked status write lands.
	var raced bool
	hooks.OnMutateJiraProjectLink = func(c context.Context, projectID string, op store.JiraProjectLinkMutation) (*store.JiraProjectLinkMutationResult, error) {
		if !raced && op.Kind == store.JiraLinkMutationVerify && op.ExpectedServiceAccountID == asaRW.ID {
			raced = true
			_, assignErr := srv.JiraLinkService().AssignLink(c, jiraapp.AssignLinkInput{
				ProjectID: proj.ID, ServiceAccountID: asaRO.ID, AccessLevel: store.JiraAccessLevelRead,
			})
			require.NoError(t, assignErr)
		}
		return hooks.Store.MutateJiraProjectLink(c, projectID, op)
	}
	fault.Arm()

	_, verifyErr := srv.JiraLinkService().VerifyProject(ctx, proj.ID)
	require.ErrorIs(t, verifyErr, store.ErrJiraLinkServiceAccountChanged)

	rm, err := srv.JiraLinkService().BuildProjectJiraReadModel(ctx, proj.ID, jiraapp.ProjectReadModelOptions{})
	require.NoError(t, err)
	assert.Equal(t, asaRO.ID, rm.ServiceAccount.ID)
	assert.Equal(t, jiraapp.DerivedLinkStateReproofRequired, rm.Status.State, "stale verify under asaRW must not overwrite asaRO's failed proof on OPS")
	assert.False(t, rm.EffectiveReady)
	require.Len(t, rm.Bindings, 1)
	assert.Equal(t, jiraapp.DerivedBindingStateReproofRequired, rm.Bindings[0].State)
	assert.Equal(t, jiraapp.ErrCodeProjectNotVisible, rm.Bindings[0].LastErrorCode)
}

// R2 residual regression test (rev-1 fixverify probe): a bind under the old ASA
// that lands during AssignLink's re-proof window must cause PUT /jira to return
// 409 rather than committing asaRO with an unproven OPS binding in state=ok.
func TestJiraLinksAPI_BindDuringReassignReproofReturns409(t *testing.T) {
	var hooks *hubstorefakes.HookStore
	srv, s, _, fault := testServerWithStoreFault(t, func(inner store.Store, _ *storeFaultSwitch) *hubstorefakes.HookStore {
		hooks = &hubstorefakes.HookStore{Store: inner}
		return hooks
	})
	setExperimentOverrides(t, srv, map[string]bool{experiments.JiraIntegration: true})

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/oauth/token":
			var req struct {
				ClientID string `json:"client_id"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": "tok-" + req.ClientID,
				"expires_in":   3600,
				"scope":        "read:jira-work write:jira-work read:jira-user",
			})
		case "/ex/jira/11111111-2222-3333-4444-555555555555/rest/api/3/project/ENG",
			"/ex/jira/11111111-2222-3333-4444-555555555555/rest/api/3/project/10001":
			_, _ = w.Write([]byte(`{"id":"10001","key":"ENG","name":"Engineering"}`))
		case "/ex/jira/11111111-2222-3333-4444-555555555555/rest/api/3/project/OPS",
			"/ex/jira/11111111-2222-3333-4444-555555555555/rest/api/3/project/10002":
			if r.Header.Get("Authorization") == "Bearer tok-cid-rw" {
				_, _ = w.Write([]byte(`{"id":"10002","key":"OPS","name":"Operations"}`))
				return
			}
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ts.Close()
	configureJiraTestSite(srv, ts)

	ctx := context.Background()
	asaRW := &store.JiraServiceAccount{
		Name: "asa-rrw", ClientID: "cid-rw", AccountID: "712020:rrw", DisplayName: "RW",
		GrantedScopes: []string{"read:jira-work", "write:jira-work"},
		Status:        store.JiraServiceAccountStatus{State: store.JiraASAStateOK},
	}
	asaRO := &store.JiraServiceAccount{
		Name: "asa-rro", ClientID: "cid-ro", AccountID: "712020:rro", DisplayName: "RO",
		GrantedScopes: []string{"read:jira-work"},
		Status:        store.JiraServiceAccountStatus{State: store.JiraASAStateOK},
	}
	require.NoError(t, s.CreateJiraServiceAccount(ctx, asaRW))
	require.NoError(t, s.CreateJiraServiceAccount(ctx, asaRO))
	require.NoError(t, srv.SetJiraASASecret(ctx, asaRW.ID, JiraASASecretFieldClientSecret, "sec-rw", "admin"))
	require.NoError(t, srv.SetJiraASASecret(ctx, asaRO.ID, JiraASASecretFieldClientSecret, "sec-ro", "admin"))

	proj := &store.Project{ID: uuid.New().String(), Name: "ReproofRace", Slug: "reproof-race"}
	require.NoError(t, s.CreateProject(ctx, proj))
	_, err := srv.JiraLinkService().AssignLink(ctx, jiraapp.AssignLinkInput{
		ProjectID: proj.ID, ServiceAccountID: asaRW.ID, AccessLevel: store.JiraAccessLevelRead,
	})
	require.NoError(t, err)
	_, err = srv.JiraLinkService().BindProject(ctx, jiraapp.BindProjectInput{
		ProjectID: proj.ID, JiraProjectKey: "ENG",
	})
	require.NoError(t, err)

	var raced bool
	hooks.OnListJiraProjectBindings = func(c context.Context, projectID string) ([]store.JiraProjectBinding, error) {
		out, lErr := hooks.Store.ListJiraProjectBindings(c, projectID)
		if !raced {
			raced = true
			_, bErr := srv.JiraLinkService().BindProject(c, jiraapp.BindProjectInput{
				ProjectID: proj.ID, JiraProjectKey: "OPS",
			})
			require.NoError(t, bErr)
		}
		return out, lErr
	}
	fault.Arm()

	rec := doJiraASAAdminReq(t, srv, http.MethodPut, "/api/v1/projects/"+proj.ID+"/jira", map[string]any{
		"service_account_id": asaRO.ID,
		"access_level":       store.JiraAccessLevelRead,
	})
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())

	link, err := s.GetJiraProjectLink(ctx, proj.ID)
	require.NoError(t, err)
	assert.Equal(t, asaRW.ID, link.ServiceAccountID, "aborted reassign must leave link on asaRW")
}

// Option B / rev3-R2 HTTP-level regression test:
// Forced site change leaves bindings derived site_mismatch (per-binding and link-level);
// re-binding a colliding numeric ID on the new cloud returns 200 updated=true and clears
// mismatch for that binding while keeping non-colliding old bindings flagged site_mismatch=true;
// a concurrent site change during bind returns 409 site_changed.
func TestJiraLinksAPI_ForceSiteChangeRebindUpdatedAndSiteChanged409(t *testing.T) {
	srv, s := testServer(t)
	setExperimentOverrides(t, srv, map[string]bool{experiments.JiraIntegration: true})

	var midProofSiteSwap func()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/oauth/token":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"tok-site","expires_in":3600,"scope":"read:jira-work"}`))
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/rest/api/3/project/ENG"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"10001","key":"ENG","name":"Engineering"}`))
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/rest/api/3/project/OPS"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"10002","key":"OPS","name":"Operations"}`))
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/rest/api/3/project/RACE"):
			if midProofSiteSwap != nil {
				fn := midProofSiteSwap
				midProofSiteSwap = nil
				fn()
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"10003","key":"RACE","name":"Race"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()
	configureJiraTestSite(srv, ts)

	ctx := context.Background()
	asa := &store.JiraServiceAccount{
		Name: "asa-site-rebind", ClientID: "cid-sr", AccountID: "712020:sr", DisplayName: "SR",
		GrantedScopes: []string{"read:jira-work"},
		Status:        store.JiraServiceAccountStatus{State: store.JiraASAStateOK},
	}
	require.NoError(t, s.CreateJiraServiceAccount(ctx, asa))
	require.NoError(t, srv.SetJiraASASecret(ctx, asa.ID, JiraASASecretFieldClientSecret, "sec-sr", "admin"))

	proj := &store.Project{ID: uuid.New().String(), Name: "SiteRebindProj", Slug: "site-rebind-proj"}
	require.NoError(t, s.CreateProject(ctx, proj))
	_, err := srv.JiraLinkService().AssignLink(ctx, jiraapp.AssignLinkInput{
		ProjectID: proj.ID, ServiceAccountID: asa.ID, AccessLevel: store.JiraAccessLevelRead,
	})
	require.NoError(t, err)

	// Bind ENG (10001) and OPS (10002) on cloud-1.
	for _, key := range []string{"ENG", "OPS"} {
		rec := doJiraASAAdminReq(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/jira/bindings", map[string]any{
			"jira_project_key": key,
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	}

	// Forced site change to cloud-2.
	cloud2 := "b2c3d4e5-0000-4000-8000-000000000002"
	recForce := doJiraASAAdminReq(t, srv, http.MethodPut, "/api/v1/jira?force=true", map[string]any{
		"site_url": "https://other.atlassian.net",
		"cloud_id": cloud2,
	})
	require.Equal(t, http.StatusOK, recForce.Code, recForce.Body.String())

	// GET /api/v1/jira/links derives site_mismatch on link and both bindings.
	ovRec := doJiraASAAdminReq(t, srv, http.MethodGet, "/api/v1/jira/links", nil)
	require.Equal(t, http.StatusOK, ovRec.Code, ovRec.Body.String())
	var ov jiraapp.AdminLinksOverview
	require.NoError(t, json.Unmarshal(ovRec.Body.Bytes(), &ov))
	require.Len(t, ov.Links, 1)
	assert.Equal(t, jiraapp.DerivedLinkStateSiteMismatch, ov.Links[0].Status.State)
	assert.False(t, ov.Links[0].EffectiveReady)
	require.Len(t, ov.Links[0].Bindings, 2)
	for _, b := range ov.Links[0].Bindings {
		assert.True(t, b.SiteMismatch)
	}

	// Re-bind ENG (colliding ID 10001 on cloud-2) -> 200 OK, created=false, updated=true.
	rebindRec := doJiraASAAdminReq(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/jira/bindings", map[string]any{
		"jira_project_key": "ENG",
	})
	require.Equal(t, http.StatusOK, rebindRec.Code, rebindRec.Body.String())
	var rebindResp JiraProjectBindingCreateResponse
	require.NoError(t, json.Unmarshal(rebindRec.Body.Bytes(), &rebindResp))
	assert.False(t, rebindResp.Created)
	assert.True(t, rebindResp.Updated)
	assert.Equal(t, cloud2, rebindResp.Binding.CloudID)
	assert.False(t, rebindResp.Binding.SiteMismatch)
	assert.Equal(t, store.JiraLinkStateOK, rebindResp.Status.State)

	// Project read model: ENG is current, OPS still flagged site_mismatch=true, link is ok & effective_ready=true.
	rmRec := doJiraASAAdminReq(t, srv, http.MethodGet, "/api/v1/projects/"+proj.ID+"/jira", nil)
	require.Equal(t, http.StatusOK, rmRec.Code, rmRec.Body.String())
	var rm jiraapp.ProjectJiraReadModel
	require.NoError(t, json.Unmarshal(rmRec.Body.Bytes(), &rm))
	assert.Equal(t, store.JiraLinkStateOK, rm.Status.State)
	assert.True(t, rm.EffectiveReady)
	byKey := map[string]jiraapp.ProjectBindingView{}
	for _, b := range rm.Bindings {
		byKey[b.JiraProjectKey] = b
	}
	assert.False(t, byKey["ENG"].SiteMismatch)
	assert.True(t, byKey["OPS"].SiteMismatch)

	// Site change mid-proof during bind -> 409 site_changed.
	cloud3 := "c3d4e5f6-0000-4000-8000-000000000003"
	midProofSiteSwap = func() {
		r := doJiraASAAdminReq(t, srv, http.MethodPut, "/api/v1/jira?force=true", map[string]any{
			"site_url": "https://third.atlassian.net",
			"cloud_id": cloud3,
		})
		require.Equal(t, http.StatusOK, r.Code, r.Body.String())
	}
	raceRec := doJiraASAAdminReq(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/jira/bindings", map[string]any{
		"jira_project_key": "RACE",
	})
	require.Equal(t, http.StatusConflict, raceRec.Code, raceRec.Body.String())
	assert.Contains(t, raceRec.Body.String(), "site_changed")
}

// TestJiraSiteAPI_ConcurrentSiteChangePreventsStaleToggleRevert reproduces
// rev5-O1: a forced site change (A -> B) committing between a non-site toggle
// PUT's read (base A, rev R1) and its persist must fail the toggle PUT with
// 409 version_conflict instead of silently reverting the site back to A.
func TestJiraSiteAPI_ConcurrentSiteChangePreventsStaleToggleRevert(t *testing.T) {
	var hooks *hubstorefakes.HookStore
	srv, s, _, fault := testServerWithStoreFault(t, func(inner store.Store, flt *storeFaultSwitch) *hubstorefakes.HookStore {
		hooks = &hubstorefakes.HookStore{Store: inner, Fault: flt}
		return hooks
	})
	ctx := context.Background()
	rawExp, err := json.Marshal(map[string]any{"overrides": map[string]bool{experiments.JiraIntegration: true}})
	require.NoError(t, err)
	_, err = s.UpsertHubSetting(ctx, "experiments", rawExp, "test", -1, "managed")
	require.NoError(t, err)
	ops := NewOperationalSettings(hooks, emptyKoanf(), emptyKoanf())
	_, err = ops.Refresh(ctx)
	require.NoError(t, err)
	srv.SetOperationalSettings(ops)

	const (
		cloudA = "a1111111-1111-4111-8111-111111111111"
		cloudB = "b2222222-2222-4222-8222-222222222222"
	)

	// Persist initial site A (mcp_enabled=true).
	initRec := doJiraASAAdminReq(t, srv, http.MethodPut, "/api/v1/jira", map[string]any{
		"site_url":    "https://site-a.atlassian.net",
		"cloud_id":    cloudA,
		"mcp_enabled": true,
	})
	require.Equal(t, http.StatusOK, initRec.Code, initRec.Body.String())

	// Seed a linked project so a site change without ?force=true would be 409.
	asa := &store.JiraServiceAccount{
		Name: "asa-r5o1", ClientID: "cid-r5o1", AccountID: "712020:r5o1", DisplayName: "R5O1",
		GrantedScopes: []string{"read:jira-work"},
		Status:        store.JiraServiceAccountStatus{State: store.JiraASAStateOK},
	}
	require.NoError(t, s.CreateJiraServiceAccount(ctx, asa))
	proj := &store.Project{ID: uuid.New().String(), Name: "R5O1Proj", Slug: "r5o1-proj"}
	require.NoError(t, s.CreateProject(ctx, proj))
	require.NoError(t, s.CreateJiraProjectLink(ctx, &store.JiraProjectLink{
		ProjectID: proj.ID, ServiceAccountID: asa.ID, AccessLevel: store.JiraAccessLevelRead,
	}))

	// Intercept the toggle-PUT's UpsertHubSetting("jira"): before it executes,
	// commit a forced A -> B site change so the toggle-PUT's base revision is stale.
	var injected atomic.Bool
	hooks.OnUpsertHubSetting = func(hCtx context.Context, section string, value json.RawMessage, updatedBy string, expectedRevision int64, origin string) (*store.HubSetting, error) {
		if section == "jira" && injected.CompareAndSwap(false, true) {
			forceRec := doJiraASAAdminReq(t, srv, http.MethodPut, "/api/v1/jira?force=true", map[string]any{
				"site_url": "https://site-b.atlassian.net",
				"cloud_id": cloudB,
			})
			require.Equal(t, http.StatusOK, forceRec.Code, "forced site change A->B must succeed: %s", forceRec.Body.String())
		}
		return hooks.Store.UpsertHubSetting(hCtx, section, value, updatedBy, expectedRevision, origin)
	}
	fault.Arm()

	toggleRec := doJiraASAAdminReq(t, srv, http.MethodPut, "/api/v1/jira", map[string]any{
		"mcp_enabled": false,
	})
	require.Equal(t, http.StatusConflict, toggleRec.Code, "stale toggle PUT must fail with 409 version_conflict: %s", toggleRec.Body.String())
	assert.Contains(t, toggleRec.Body.String(), ErrCodeJiraASAVersionConflict)

	// Site must remain at B (not reverted to A).
	cfg := srv.authoritativeJiraConfig(ctx)
	assert.Equal(t, "https://site-b.atlassian.net", cfg.SiteURL)
	assert.Equal(t, cloudB, cfg.CloudID)
}
