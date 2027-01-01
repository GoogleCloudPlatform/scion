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
	"os"
	"path/filepath"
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

type jiraLinksFakeAtlassian struct {
	mu          sync.Mutex
	tokensByCID map[string]string            // client_id -> access_token
	scopesByCID map[string]string            // client_id -> granted_scopes
	projects    map[string]map[string]string // access_token -> (keyOrID -> `{"id":"...","key":"..."}`)
	projectHits int
	myselfHits  int
}

func newJiraLinksFakeAtlassian(t *testing.T) (*jiraLinksFakeAtlassian, *httptest.Server) {
	t.Helper()
	f := &jiraLinksFakeAtlassian{
		tokensByCID: map[string]string{
			"cid-rw": "tok-rw",
			"cid-ro": "tok-ro",
		},
		scopesByCID: map[string]string{
			"cid-rw": "read:jira-work write:jira-work read:jira-user",
			"cid-ro": "read:jira-work read:jira-user",
		},
		projects: map[string]map[string]string{
			"tok-rw": {
				"ENG":   `{"id":"10001","key":"ENG","name":"Engineering"}`,
				"10001": `{"id":"10001","key":"ENG","name":"Engineering"}`,
				"OPS":   `{"id":"10002","key":"OPS","name":"Operations"}`,
				"10002": `{"id":"10002","key":"OPS","name":"Operations"}`,
			},
			"tok-ro": {
				"ENG":   `{"id":"10001","key":"ENG","name":"Engineering"}`,
				"10001": `{"id":"10001","key":"ENG","name":"Engineering"}`,
				// OPS is intentionally invisible to cid-ro to exercise binding_lost / jira_project_not_visible
			},
		},
	}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()

		switch {
		case r.URL.Path == "/oauth/token":
			var body struct {
				ClientID     string `json:"client_id"`
				ClientSecret string `json:"client_secret"`
				Scope        string `json:"scope"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			tok, ok := f.tokensByCID[body.ClientID]
			if !ok {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":"invalid_client"}`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": tok,
				"token_type":   "Bearer",
				"expires_in":   3600,
				"scope":        f.scopesByCID[body.ClientID],
			})

		case strings.HasSuffix(r.URL.Path, "/rest/api/3/myself"):
			f.myselfHits++
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"accountId":"712020:asa-1","displayName":"Scion ASA"}`))

		case strings.Contains(r.URL.Path, "/rest/api/3/project/"):
			f.projectHits++
			auth := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			keyOrID := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
			if byKey, ok := f.projects[auth]; ok {
				if payload, found := byKey[keyOrID]; found {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(payload))
					return
				}
			}
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"errorMessages":["No project could be found"]}`))

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(ts.Close)
	return f, ts
}

func jiraLinksRedirectClient(ts *httptest.Server) *http.Client {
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

func bindProjectRoleForJiraTest(t *testing.T, s store.Store, userID, projectID, roleName string) {
	t.Helper()
	ctx := context.Background()
	rd, err := s.GetRoleDefinitionByName(ctx, roleName, store.RoleScopeProject)
	require.NoError(t, err)
	_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               uuid.New().String(),
		RoleDefinitionID: rd.ID,
		PrincipalType:    "user",
		PrincipalID:      userID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          projectID,
		CreatedBy:        "test",
	})
	require.NoError(t, err)
}

func doJiraLinkReqAsInteractiveUser(t *testing.T, srv *Server, user *store.User, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		require.NoError(t, json.NewEncoder(&buf).Encode(body))
	}
	req := httptest.NewRequest(method, path, &buf)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	authUser := NewAuthenticatedUser(user.ID, user.Email, user.DisplayName, user.Role, "api")
	ctx := contextWithCredentialContext(
		contextWithIdentity(req.Context(), authUser),
		CredentialContext{Kind: CredentialKindInteractive},
	)
	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, req.WithContext(ctx))
	return rec
}

func seedJiraLinksFixture(t *testing.T, srv *Server, s store.Store) (cloudID string, asaRW, asaRO *store.JiraServiceAccount, projA, projB *store.Project) {
	t.Helper()
	ctx := context.Background()
	setExperimentOverrides(t, srv, map[string]bool{experiments.JiraIntegration: true})

	cloudID = "11111111-2222-3333-4444-555555555555"
	srv.mu.Lock()
	srv.config.JiraConfig = JiraServerConfig{
		SiteURL:         "https://acme.atlassian.net",
		CloudID:         cloudID,
		WebhooksEnabled: true,
		MCPEnabled:      true,
	}
	srv.mu.Unlock()

	now := time.Now().UTC().Truncate(time.Microsecond)
	asaRW = &store.JiraServiceAccount{
		ID:                uuid.New().String(),
		Name:              "eng-rw",
		ClientID:          "cid-rw",
		AccountID:         "712020:asa-rw",
		DisplayName:       "Scion Eng RW",
		GrantedScopes:     []string{"read:jira-work", "write:jira-work", "read:jira-user"},
		MCPKeyPresent:     true,
		MCPReadKeyPresent: true,
		Status:            store.JiraServiceAccountStatus{State: store.JiraASAStateOK, CheckedAt: &now},
		Created:           now,
		Updated:           now,
	}
	require.NoError(t, s.CreateJiraServiceAccount(ctx, asaRW))
	require.NoError(t, srv.SetJiraASASecret(ctx, asaRW.ID, JiraASASecretFieldClientSecret, "super-secret-rw-value", "admin"))

	asaRO = &store.JiraServiceAccount{
		ID:            uuid.New().String(),
		Name:          "eng-ro",
		ClientID:      "cid-ro",
		AccountID:     "712020:asa-ro",
		DisplayName:   "Scion Eng RO",
		GrantedScopes: []string{"read:jira-work", "read:jira-user"},
		Status:        store.JiraServiceAccountStatus{State: store.JiraASAStateOK, CheckedAt: &now},
		Created:       now,
		Updated:       now,
	}
	require.NoError(t, s.CreateJiraServiceAccount(ctx, asaRO))
	require.NoError(t, srv.SetJiraASASecret(ctx, asaRO.ID, JiraASASecretFieldClientSecret, "super-secret-ro-value", "admin"))

	projA = &store.Project{ID: uuid.New().String(), Name: "Alpha Project", Slug: "alpha-project"}
	projB = &store.Project{ID: uuid.New().String(), Name: "Beta Project", Slug: "beta-project"}
	require.NoError(t, s.CreateProject(ctx, projA))
	require.NoError(t, s.CreateProject(ctx, projB))
	return cloudID, asaRW, asaRO, projA, projB
}

func TestJiraLinksAPI_ExperimentOffReturns404(t *testing.T) {
	srv, s := testServer(t)
	// hub.jira_integration defaults to off.
	proj := &store.Project{ID: uuid.New().String(), Name: "ExpOff Proj", Slug: "expoff-proj"}
	require.NoError(t, s.CreateProject(context.Background(), proj))

	for _, tc := range []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodDelete, "/api/v1/jira", nil},
		{http.MethodGet, "/api/v1/jira/links", nil},
		{http.MethodGet, "/api/v1/projects/" + proj.ID + "/jira", nil},
		{http.MethodPut, "/api/v1/projects/" + proj.ID + "/jira", map[string]any{"service_account_id": uuid.New().String(), "access_level": "read"}},
		{http.MethodDelete, "/api/v1/projects/" + proj.ID + "/jira", nil},
		{http.MethodPost, "/api/v1/projects/" + proj.ID + "/jira/bindings", map[string]any{"jira_project_key": "ENG"}},
		{http.MethodDelete, "/api/v1/projects/" + proj.ID + "/jira/bindings/10001", nil},
		{http.MethodPost, "/api/v1/projects/" + proj.ID + "/jira/verify", nil},
	} {
		rec := doJiraAdminReq(t, srv, tc.method, tc.path, tc.body)
		assert.Equal(t, http.StatusNotFound, rec.Code, "%s %s should return 404 when hub.jira_integration is off", tc.method, tc.path)
	}
}

func TestJiraLinksAPI_MutatingRoutesSessionOnly(t *testing.T) {
	srv, s := testServer(t)
	_, ts := newJiraLinksFakeAtlassian(t)
	srv.jiraHTTPClient = jiraLinksRedirectClient(ts)
	_, asaRW, _, projA, _ := seedJiraLinksFixture(t, srv, s)
	ctx := context.Background()

	// Seed a link so DELETE/verify/bind routes have a real target.
	rec := doJiraAdminReq(t, srv, http.MethodPut, "/api/v1/projects/"+projA.ID+"/jira", map[string]any{
		"service_account_id": asaRW.ID,
		"access_level":       "read_write",
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// 1. Scoped UATs (even for a super-admin) are refused on every mutating route with ReasonCredentialManagement.
	super := hubConfigTokenUser(t, s, "jira-a3-session-super", store.SystemRoleSuperAdmin)
	hubReadKey := mintHubConfigToken(t, srv, super, hubBoundary(), "hub_jira:read")
	projAdminKey := mintHubConfigToken(t, srv, super, hubBoundary(), "project:read", "project:update")

	// UAT with hub_jira:read IS admitted on GET /api/v1/jira/links.
	rec = doRequestWithToken(t, srv, hubReadKey, http.MethodGet, "/api/v1/jira/links", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// UAT with project:read IS admitted on GET /api/v1/projects/{id}/jira, with can_assign=false, can_bind=false.
	rec = doRequestWithToken(t, srv, projAdminKey, http.MethodGet, "/api/v1/projects/"+projA.ID+"/jira", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var uatRead jiraapp.ProjectJiraReadModel
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &uatRead))
	assert.False(t, uatRead.CanAssign)
	assert.False(t, uatRead.CanBind)

	mutatingCalls := []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodDelete, "/api/v1/jira", nil},
		{http.MethodPut, "/api/v1/projects/" + projA.ID + "/jira", map[string]any{"service_account_id": asaRW.ID, "access_level": "read"}},
		{http.MethodDelete, "/api/v1/projects/" + projA.ID + "/jira", nil},
		{http.MethodPost, "/api/v1/projects/" + projA.ID + "/jira/bindings", map[string]any{"jira_project_key": "ENG"}},
		{http.MethodDelete, "/api/v1/projects/" + projA.ID + "/jira/bindings/10001", nil},
		{http.MethodPost, "/api/v1/projects/" + projA.ID + "/jira/verify", nil},
	}

	for _, tc := range mutatingCalls {
		rec = doRequestWithToken(t, srv, projAdminKey, tc.method, tc.path, tc.body)
		requireSessionOnlyRefusal(t, rec, authzop.ReasonCredentialManagement, "UAT "+tc.method+" "+tc.path)
	}

	// 2. Agent identity is refused on GET /api/v1/jira/links and on every mutating route,
	//    but IS allowed on GET /api/v1/projects/{id}/jira.
	//    Grant broad project write scopes (including a synthetic project:update scope) so
	//    the agent refusal is pinned independently of scope/permission checks. Note:
	//    requireSessionCredentialFor and routePermissionDecision intentionally refuse
	//    non-user identities with plain 403 (no details.reason; pinned by
	//    TestSessionOnlyGate_AllowsInteractiveAndDevOnly), before project lookup or
	//    permission evaluation; the UAT leg above pins authzop.ReasonCredentialManagement.
	agent := &store.Agent{ID: uuid.New().String(), Name: "agent-jira-ro", Slug: "agent-jira-ro", ProjectID: projA.ID}
	require.NoError(t, s.CreateAgent(ctx, agent))
	agentToken, cred, err := srv.GetAgentTokenService().SignAgentToken(AgentTokenGrant{
		AgentID:   agent.ID,
		ProjectID: projA.ID,
		Scopes: []AgentTokenScope{
			ScopeAgentStatusUpdate,
			ScopeProjectRead,
			ScopeProjectArtifactWrite,
			ScopeProjectSkillWrite,
			ScopeProjectTemplateWrite,
			AgentTokenScope("project:update"),
		},
	}, "run-jira-a3")
	require.NoError(t, err)
	require.NoError(t, s.CreateAgentCredential(ctx, cred))

	rec = doRequestWithToken(t, srv, agentToken, http.MethodGet, "/api/v1/projects/"+projA.ID+"/jira", nil)
	require.Equal(t, http.StatusOK, rec.Code, "agent must be able to read project Jira model: %s", rec.Body.String())

	rec = doRequestWithToken(t, srv, agentToken, http.MethodGet, "/api/v1/jira/links", nil)
	assert.Equal(t, http.StatusForbidden, rec.Code, "agent must be refused on GET /api/v1/jira/links")

	for _, tc := range mutatingCalls {
		rec = doRequestWithToken(t, srv, agentToken, tc.method, tc.path, tc.body)
		assert.Equal(t, http.StatusForbidden, rec.Code, "agent must be refused on %s %s: %s", tc.method, tc.path, rec.Body.String())
		assert.Contains(t, rec.Body.String(), ErrCodeForbidden, "agent refusal on %s %s must carry forbidden error code", tc.method, tc.path)
	}

	// Prove the agent refusal on project-scoped mutating routes happens at the non-user /
	// session-only gate BEFORE project lookup or project.update permission evaluation:
	// a nonexistent project ID returns 403 (not 404).
	nonexistentProjCalls := []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodPut, "/api/v1/projects/nonexistent-proj-for-agent-gate/jira", map[string]any{"service_account_id": asaRW.ID, "access_level": "read"}},
		{http.MethodDelete, "/api/v1/projects/nonexistent-proj-for-agent-gate/jira", nil},
		{http.MethodPost, "/api/v1/projects/nonexistent-proj-for-agent-gate/jira/bindings", map[string]any{"jira_project_key": "ENG"}},
		{http.MethodDelete, "/api/v1/projects/nonexistent-proj-for-agent-gate/jira/bindings/10001", nil},
		{http.MethodPost, "/api/v1/projects/nonexistent-proj-for-agent-gate/jira/verify", nil},
	}
	for _, tc := range nonexistentProjCalls {
		rec = doRequestWithToken(t, srv, agentToken, tc.method, tc.path, tc.body)
		assert.Equal(t, http.StatusForbidden, rec.Code, "agent must be refused before project lookup on %s %s: %s", tc.method, tc.path, rec.Body.String())
	}

	// 3. Interactive project viewer vs project admin permissions.
	viewer := &store.User{ID: uuid.New().String(), Email: "viewer@example.com", DisplayName: "Viewer", Role: store.UserRoleMember, Status: store.UserStatusActive, Created: time.Now()}
	projAdmin := &store.User{ID: uuid.New().String(), Email: "projadmin@example.com", DisplayName: "ProjAdmin", Role: store.UserRoleMember, Status: store.UserStatusActive, Created: time.Now()}
	require.NoError(t, s.CreateUser(ctx, viewer))
	require.NoError(t, s.CreateUser(ctx, projAdmin))

	bindProjectRoleForJiraTest(t, s, viewer.ID, projA.ID, store.ProjectRoleViewer)
	bindProjectRoleForJiraTest(t, s, projAdmin.ID, projA.ID, store.ProjectRoleAdmin)

	// Project viewer can GET project Jira, cannot bind/unbind/verify/assign.
	rec = doJiraLinkReqAsInteractiveUser(t, srv, viewer, http.MethodGet, "/api/v1/projects/"+projA.ID+"/jira", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	for _, tc := range mutatingCalls {
		if tc.path == "/api/v1/jira" {
			continue
		}
		rec = doJiraLinkReqAsInteractiveUser(t, srv, viewer, tc.method, tc.path, tc.body)
		assert.Equal(t, http.StatusForbidden, rec.Code, "viewer must be refused on %s %s", tc.method, tc.path)
	}

	// Project admin cannot assign/unassign (requires hub.jira.update), CAN bind/verify/unbind.
	rec = doJiraLinkReqAsInteractiveUser(t, srv, projAdmin, http.MethodPut, "/api/v1/projects/"+projA.ID+"/jira", map[string]any{
		"service_account_id": asaRW.ID,
		"access_level":       "read",
	})
	assert.Equal(t, http.StatusForbidden, rec.Code, "project admin must be refused on PUT /projects/{id}/jira")

	rec = doJiraLinkReqAsInteractiveUser(t, srv, projAdmin, http.MethodDelete, "/api/v1/projects/"+projA.ID+"/jira", nil)
	assert.Equal(t, http.StatusForbidden, rec.Code, "project admin must be refused on DELETE /projects/{id}/jira")

	rec = doJiraLinkReqAsInteractiveUser(t, srv, projAdmin, http.MethodPost, "/api/v1/projects/"+projA.ID+"/jira/bindings", map[string]any{"jira_project_key": "ENG"})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

	rec = doJiraLinkReqAsInteractiveUser(t, srv, projAdmin, http.MethodPost, "/api/v1/projects/"+projA.ID+"/jira/verify", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	rec = doJiraLinkReqAsInteractiveUser(t, srv, projAdmin, http.MethodDelete, "/api/v1/projects/"+projA.ID+"/jira/bindings/10001", nil)
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
}

func TestJiraLinksAPI_ProjectReadModelAndSharedWith(t *testing.T) {
	srv, s := testServer(t)
	_, ts := newJiraLinksFakeAtlassian(t)
	srv.jiraHTTPClient = jiraLinksRedirectClient(ts)
	_, asaRW, _, projA, projB := seedJiraLinksFixture(t, srv, s)
	ctx := context.Background()

	projC := &store.Project{ID: uuid.New().String(), Name: "Gamma Secret Project", Slug: "gamma-secret"}
	require.NoError(t, s.CreateProject(ctx, projC))

	// Link all three projects to asaRW.
	for _, pid := range []string{projA.ID, projB.ID, projC.ID} {
		rec := doJiraAdminReq(t, srv, http.MethodPut, "/api/v1/projects/"+pid+"/jira", map[string]any{
			"service_account_id": asaRW.ID,
			"access_level":       "read_write",
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	}

	// User who can read projA and projB, but NOT projC.
	member := &store.User{ID: uuid.New().String(), Email: "member-ab@example.com", DisplayName: "Member AB", Role: store.UserRoleMember, Status: store.UserStatusActive, Created: time.Now()}
	require.NoError(t, s.CreateUser(ctx, member))
	for _, pid := range []string{projA.ID, projB.ID} {
		bindProjectRoleForJiraTest(t, s, member.ID, pid, store.ProjectRoleViewer)
	}

	rec := doJiraLinkReqAsInteractiveUser(t, srv, member, http.MethodGet, "/api/v1/projects/"+projA.ID+"/jira", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	rawBody := rec.Body.String()
	// Never expose client_id or secret values.
	assert.NotContains(t, rawBody, "cid-rw")
	assert.NotContains(t, rawBody, "super-secret-rw-value")
	assert.NotContains(t, rawBody, "Gamma Secret Project")

	var model jiraapp.ProjectJiraReadModel
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &model))
	assert.True(t, model.SiteConfigured)
	assert.True(t, model.CloudIDResolved)
	assert.True(t, model.Linked)
	assert.True(t, model.MCPAvailable)
	assert.True(t, model.EffectiveReady)
	assert.Equal(t, []string{"Beta Project"}, model.SharedWith)
	assert.Equal(t, 1, model.SharedWithHiddenCount)
	assert.False(t, model.CanAssign)
	assert.False(t, model.CanBind)

	// Hub admin sees both peer projects and has can_assign=true, can_bind=true.
	adminRec := doJiraAdminReq(t, srv, http.MethodGet, "/api/v1/projects/"+projA.ID+"/jira", nil)
	require.Equal(t, http.StatusOK, adminRec.Code)
	var adminModel jiraapp.ProjectJiraReadModel
	require.NoError(t, json.Unmarshal(adminRec.Body.Bytes(), &adminModel))
	assert.Equal(t, []string{"Beta Project", "Gamma Secret Project"}, adminModel.SharedWith)
	assert.Equal(t, 0, adminModel.SharedWithHiddenCount)
	assert.True(t, adminModel.CanAssign)
	assert.True(t, adminModel.CanBind)

	// Agent in projA can GET the read model; cannot see projB or projC names (hidden count = 2), can_assign=false, can_bind=false.
	agent := &store.Agent{ID: uuid.New().String(), Name: "agent-read-shared", Slug: "agent-read-shared", ProjectID: projA.ID}
	require.NoError(t, s.CreateAgent(ctx, agent))
	agentToken, cred, err := srv.GetAgentTokenService().SignAgentToken(AgentTokenGrant{
		AgentID:   agent.ID,
		ProjectID: projA.ID,
		Scopes:    []AgentTokenScope{ScopeAgentStatusUpdate, ScopeProjectRead},
	}, "run-jira-shared")
	require.NoError(t, err)
	require.NoError(t, s.CreateAgentCredential(ctx, cred))

	agentRec := doRequestWithToken(t, srv, agentToken, http.MethodGet, "/api/v1/projects/"+projA.ID+"/jira", nil)
	require.Equal(t, http.StatusOK, agentRec.Code, agentRec.Body.String())
	assert.NotContains(t, agentRec.Body.String(), "cid-rw")
	assert.NotContains(t, agentRec.Body.String(), "super-secret-rw-value")
	var agentModel jiraapp.ProjectJiraReadModel
	require.NoError(t, json.Unmarshal(agentRec.Body.Bytes(), &agentModel))
	assert.Empty(t, agentModel.SharedWith)
	assert.Equal(t, 2, agentModel.SharedWithHiddenCount)
	assert.False(t, agentModel.CanAssign)
	assert.False(t, agentModel.CanBind)
}

func TestJiraLinksAPI_AssignBindVerifyUnbindUnassign(t *testing.T) {
	srv, s := testServer(t)
	fake, ts := newJiraLinksFakeAtlassian(t)
	srv.jiraHTTPClient = jiraLinksRedirectClient(ts)
	_, asaRW, asaRO, projA, _ := seedJiraLinksFixture(t, srv, s)

	// 1. Bind before ASA is assigned -> 422 jira_link_not_assigned.
	rec := doJiraAdminReq(t, srv, http.MethodPost, "/api/v1/projects/"+projA.ID+"/jira/bindings", map[string]any{
		"jira_project_key": "ENG",
	})
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), jiraapp.ErrCodeLinkNotAssigned)

	// 2. Assign read_write on read-only ASA -> 422 access_level_not_allowed.
	rec = doJiraAdminReq(t, srv, http.MethodPut, "/api/v1/projects/"+projA.ID+"/jira", map[string]any{
		"service_account_id": asaRO.ID,
		"access_level":       "read_write",
	})
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), jiraapp.ErrCodeAccessLevelNotAllowed)

	// 3. Assign unknown body-supplied ASA -> 422 asa_not_found (distinct from missing path project's 404).
	rec = doJiraAdminReq(t, srv, http.MethodPut, "/api/v1/projects/"+projA.ID+"/jira", map[string]any{
		"service_account_id": uuid.New().String(),
		"access_level":       "read",
	})
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), jiraapp.ErrCodeASANotFound)

	rec = doJiraAdminReq(t, srv, http.MethodPut, "/api/v1/projects/project-does-not-exist/jira", map[string]any{
		"service_account_id": asaRO.ID,
		"access_level":       "read",
	})
	require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())

	// 4. First assign happy path (asaRW, read_write).
	rec = doJiraAdminReq(t, srv, http.MethodPut, "/api/v1/projects/"+projA.ID+"/jira", map[string]any{
		"service_account_id": asaRW.ID,
		"access_level":       "read_write",
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var assigned jiraapp.ProjectJiraReadModel
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &assigned))
	require.NotNil(t, assigned.Updated)
	assert.True(t, assigned.Linked)
	assert.Equal(t, "read_write", assigned.AccessLevel)

	// 5. OCC mismatch on update -> 409 version_conflict.
	staleUpdated := assigned.Updated.Add(-time.Minute)
	rec = doJiraAdminReq(t, srv, http.MethodPut, "/api/v1/projects/"+projA.ID+"/jira", map[string]any{
		"service_account_id": asaRW.ID,
		"access_level":       "read",
		"updated":            staleUpdated,
	})
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), ErrCodeJiraASAVersionConflict)

	// 6. Bind ENG (201 Created) and OPS (201 Created); duplicate ENG returns 200 OK with created=false.
	rec = doJiraAdminReq(t, srv, http.MethodPost, "/api/v1/projects/"+projA.ID+"/jira/bindings", map[string]any{
		"jira_project_key": "ENG",
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var bindResp JiraProjectBindingCreateResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &bindResp))
	assert.True(t, bindResp.Created)
	assert.Equal(t, "10001", bindResp.Binding.JiraProjectID)
	assert.Equal(t, "ENG", bindResp.Binding.JiraProjectKey)

	dupRec := doJiraAdminReq(t, srv, http.MethodPost, "/api/v1/projects/"+projA.ID+"/jira/bindings", map[string]any{
		"jira_project_key": "ENG",
	})
	require.Equal(t, http.StatusOK, dupRec.Code, dupRec.Body.String())
	var dupResp JiraProjectBindingCreateResponse
	require.NoError(t, json.Unmarshal(dupRec.Body.Bytes(), &dupResp))
	assert.False(t, dupResp.Created)
	assert.Equal(t, bindResp.Binding.ID, dupResp.Binding.ID)

	rec = doJiraAdminReq(t, srv, http.MethodPost, "/api/v1/projects/"+projA.ID+"/jira/bindings", map[string]any{
		"jira_project_key": "OPS",
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

	// 7. Bind invisible Jira project -> 422 jira_project_not_visible.
	rec = doJiraAdminReq(t, srv, http.MethodPost, "/api/v1/projects/"+projA.ID+"/jira/bindings", map[string]any{
		"jira_project_key": "SEC",
	})
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), jiraapp.ErrCodeProjectNotVisible)

	// 8. Binding writes bump link.updated: sending the pre-bind assigned.Updated must return 409 version_conflict.
	rec = doJiraAdminReq(t, srv, http.MethodPut, "/api/v1/projects/"+projA.ID+"/jira", map[string]any{
		"service_account_id": asaRO.ID,
		"access_level":       "read",
		"updated":            assigned.Updated,
	})
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), ErrCodeJiraASAVersionConflict)

	// Re-read link after binds to obtain the fresh updated timestamp, then reassign to asaRO
	// (cannot see OPS): keeps OPS binding with binding_lost in response!
	freshRec := doJiraAdminReq(t, srv, http.MethodGet, "/api/v1/projects/"+projA.ID+"/jira", nil)
	require.Equal(t, http.StatusOK, freshRec.Code, freshRec.Body.String())
	var postBind jiraapp.ProjectJiraReadModel
	require.NoError(t, json.Unmarshal(freshRec.Body.Bytes(), &postBind))
	require.NotNil(t, postBind.Updated)

	rec = doJiraAdminReq(t, srv, http.MethodPut, "/api/v1/projects/"+projA.ID+"/jira", map[string]any{
		"service_account_id": asaRO.ID,
		"access_level":       "read",
		"updated":            postBind.Updated,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var reassigned jiraapp.ProjectJiraReadModel
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &reassigned))
	require.NotNil(t, reassigned.Status)
	// Per §3.3 per-row proof model: ENG is ok under asaRO so link derives ok and
	// EffectiveReady is true; OPS failed proof under asaRO (stamped asaRW + last_error_code)
	// so OPS derives reproof_required with last_error_code=jira_project_not_visible.
	assert.Equal(t, jiraapp.DerivedLinkStateOK, reassigned.Status.State)
	assert.Equal(t, jiraapp.ErrCodeProjectNotVisible, reassigned.Status.Bindings["10002"])
	assert.True(t, reassigned.EffectiveReady)
	require.Len(t, reassigned.Bindings, 2)
	byReassignedID := map[string]jiraapp.ProjectBindingView{}
	for _, b := range reassigned.Bindings {
		byReassignedID[b.JiraProjectID] = b
	}
	assert.Equal(t, jiraapp.DerivedBindingStateOK, byReassignedID["10001"].State)
	assert.Equal(t, jiraapp.DerivedBindingStateReproofRequired, byReassignedID["10002"].State)
	assert.Equal(t, jiraapp.ErrCodeProjectNotVisible, byReassignedID["10002"].LastErrorCode)

	// 9. Verify re-proves bindings without calling /myself (does not re-verify ASA itself).
	fake.mu.Lock()
	myselfBefore := fake.myselfHits
	projectsBefore := fake.projectHits
	fake.mu.Unlock()

	rec = doJiraAdminReq(t, srv, http.MethodPost, "/api/v1/projects/"+projA.ID+"/jira/verify", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var verified jiraapp.ProjectJiraReadModel
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &verified))
	assert.Equal(t, jiraapp.DerivedLinkStateOK, verified.Status.State)
	assert.Equal(t, jiraapp.ErrCodeProjectNotVisible, verified.Status.Bindings["10002"])

	fake.mu.Lock()
	assert.Equal(t, myselfBefore, fake.myselfHits, "project verify must not re-verify ASA via /myself")
	assert.Greater(t, fake.projectHits, projectsBefore, "project verify must re-prove bindings")
	fake.mu.Unlock()

	// 10. Unbind failing OPS binding -> link state returns to ok.
	rec = doJiraAdminReq(t, srv, http.MethodDelete, "/api/v1/projects/"+projA.ID+"/jira/bindings/10002", nil)
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())

	getRec := doJiraAdminReq(t, srv, http.MethodGet, "/api/v1/projects/"+projA.ID+"/jira", nil)
	require.Equal(t, http.StatusOK, getRec.Code)
	var afterUnbind jiraapp.ProjectJiraReadModel
	require.NoError(t, json.Unmarshal(getRec.Body.Bytes(), &afterUnbind))
	assert.Equal(t, store.JiraLinkStateOK, afterUnbind.Status.State)
	assert.True(t, afterUnbind.EffectiveReady)
	assert.Len(t, afterUnbind.Bindings, 1)

	// 11. Unassign deletes link + bindings while ASA stays in pool.
	rec = doJiraAdminReq(t, srv, http.MethodDelete, "/api/v1/projects/"+projA.ID+"/jira", nil)
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())

	_, err := s.GetJiraServiceAccount(context.Background(), asaRO.ID)
	require.NoError(t, err, "ASA must remain in pool after project unassign")
	bindings, err := s.ListJiraProjectBindings(context.Background(), projA.ID)
	require.NoError(t, err)
	assert.Empty(t, bindings)
}

func TestJiraLinksAPI_AdminOverview(t *testing.T) {
	srv, s := testServer(t)
	_, ts := newJiraLinksFakeAtlassian(t)
	srv.jiraHTTPClient = jiraLinksRedirectClient(ts)
	_, asaRW, _, projA, projB := seedJiraLinksFixture(t, srv, s)

	// Empty overview initially.
	rec := doJiraAdminReq(t, srv, http.MethodGet, "/api/v1/jira/links", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var empty jiraapp.AdminLinksOverview
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &empty))
	assert.Equal(t, 0, empty.Total)
	assert.Empty(t, empty.Links)

	// Link projB and projA, bind ENG on projA.
	require.Equal(t, http.StatusOK, doJiraAdminReq(t, srv, http.MethodPut, "/api/v1/projects/"+projB.ID+"/jira", map[string]any{
		"service_account_id": asaRW.ID, "access_level": "read",
	}).Code)
	require.Equal(t, http.StatusOK, doJiraAdminReq(t, srv, http.MethodPut, "/api/v1/projects/"+projA.ID+"/jira", map[string]any{
		"service_account_id": asaRW.ID, "access_level": "read_write",
	}).Code)
	require.Equal(t, http.StatusCreated, doJiraAdminReq(t, srv, http.MethodPost, "/api/v1/projects/"+projA.ID+"/jira/bindings", map[string]any{
		"jira_project_key": "ENG",
	}).Code)

	rec = doJiraAdminReq(t, srv, http.MethodGet, "/api/v1/jira/links", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.NotContains(t, rec.Body.String(), "cid-rw")
	assert.NotContains(t, rec.Body.String(), "super-secret-rw-value")

	var overview jiraapp.AdminLinksOverview
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &overview))
	require.Equal(t, 2, overview.Total)
	assert.Equal(t, "Alpha Project", overview.Links[0].ProjectName)
	assert.Equal(t, "eng-rw", overview.Links[0].ServiceAccountName)
	assert.Equal(t, "read_write", overview.Links[0].AccessLevel)
	require.Len(t, overview.Links[0].Bindings, 1)
	assert.Equal(t, "ENG", overview.Links[0].Bindings[0].JiraProjectKey)
	assert.Equal(t, store.JiraLinkStateOK, overview.Links[0].Status.State)
	assert.NotNil(t, overview.Links[0].Status.CheckedAt)
	assert.Equal(t, "Beta Project", overview.Links[1].ProjectName)
}

func TestJiraSiteAPI_DeleteSite409Force(t *testing.T) {
	t.Run("db_opsettings_mode", func(t *testing.T) {
		srv, s := testServer(t)
		_, ts := newJiraLinksFakeAtlassian(t)
		srv.jiraHTTPClient = jiraLinksRedirectClient(ts)
		_, asaRW, _, projA, _ := seedJiraLinksFixture(t, srv, s)

		// Assign a link and bind ENG so disconnect derives site_mismatch on the read model.
		require.Equal(t, http.StatusOK, doJiraAdminReq(t, srv, http.MethodPut, "/api/v1/projects/"+projA.ID+"/jira", map[string]any{
			"service_account_id": asaRW.ID, "access_level": "read",
		}).Code)
		require.Equal(t, http.StatusCreated, doJiraAdminReq(t, srv, http.MethodPost, "/api/v1/projects/"+projA.ID+"/jira/bindings", map[string]any{
			"jira_project_key": "ENG",
		}).Code)

		// Invalid ?force returns 400.
		rec := doJiraAdminReq(t, srv, http.MethodDelete, "/api/v1/jira?force=notabool", nil)
		require.Equal(t, http.StatusBadRequest, rec.Code)

		// Without ?force=true -> 409 jira_site_has_links with linked_project_count and linked_projects.
		rec = doJiraAdminReq(t, srv, http.MethodDelete, "/api/v1/jira", nil)
		require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), ErrCodeJiraSiteHasLinks)
		assert.Contains(t, rec.Body.String(), "Alpha Project")

		// Site config is still intact.
		getRec := doJiraAdminReq(t, srv, http.MethodGet, "/api/v1/jira", nil)
		require.Equal(t, http.StatusOK, getRec.Code)
		var cfg JiraConfigResponse
		require.NoError(t, json.Unmarshal(getRec.Body.Bytes(), &cfg))
		assert.True(t, cfg.Configured)

		// With ?force=true -> 204 No Content, site cleared, link marked site_mismatch.
		rec = doJiraAdminReq(t, srv, http.MethodDelete, "/api/v1/jira?force=true", nil)
		require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())

		getRec = doJiraAdminReq(t, srv, http.MethodGet, "/api/v1/jira", nil)
		require.Equal(t, http.StatusOK, getRec.Code)
		var afterCfg JiraConfigResponse
		require.NoError(t, json.Unmarshal(getRec.Body.Bytes(), &afterCfg))
		assert.False(t, afterCfg.Configured)
		assert.Empty(t, afterCfg.SiteURL)
		assert.Empty(t, afterCfg.CloudID)
		assert.False(t, afterCfg.WebhooksEnabled)
		assert.False(t, afterCfg.MCPEnabled)

		// Read model derives site_mismatch on disconnect (never stored on link).
		rmRec := doJiraAdminReq(t, srv, http.MethodGet, "/api/v1/projects/"+projA.ID+"/jira", nil)
		require.Equal(t, http.StatusOK, rmRec.Code, rmRec.Body.String())
		var rm jiraapp.ProjectJiraReadModel
		require.NoError(t, json.Unmarshal(rmRec.Body.Bytes(), &rm))
		require.NotNil(t, rm.Status)
		assert.Equal(t, jiraapp.DerivedLinkStateSiteMismatch, rm.Status.State)
		assert.False(t, rm.EffectiveReady)
		require.Len(t, rm.Bindings, 1)
		assert.True(t, rm.Bindings[0].SiteMismatch)
	})

	t.Run("file_yaml_mode_without_links", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		require.NoError(t, os.MkdirAll(filepath.Join(home, ".scion"), 0o700))

		srv, _ := testServer(t)
		srv.SetOperationalSettings(nil)
		// Enable hub.jira_integration via the server's experiment registry without
		// creating OperationalSettings so the YAML fallback path runs.
		exp, ok := experiments.Default().Lookup(experiments.JiraIntegration)
		require.True(t, ok)
		exp.Default = true
		reg, err := experiments.NewRegistry([]experiments.Experiment{exp}, nil)
		require.NoError(t, err)
		srv.setExperimentRegistry(reg)
		srv.mu.Lock()
		srv.config.JiraConfig = JiraServerConfig{
			SiteURL:         "https://acme.atlassian.net",
			CloudID:         "11111111-2222-3333-4444-555555555555",
			WebhooksEnabled: true,
			MCPEnabled:      true,
		}
		srv.mu.Unlock()

		// Without links, DELETE /api/v1/jira succeeds without ?force=true and clears settings.yaml.
		rec := doJiraAdminReq(t, srv, http.MethodDelete, "/api/v1/jira", nil)
		require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())

		data, err := os.ReadFile(filepath.Join(home, ".scion", "settings.yaml"))
		require.NoError(t, err)
		assert.NotContains(t, string(data), "acme.atlassian.net")
		assert.NotContains(t, string(data), "11111111-2222-3333-4444-555555555555")
	})
}

func TestJiraLinksAPI_MutationAuditsEmitted(t *testing.T) {
	srv, s := testServer(t)
	_, ts := newJiraLinksFakeAtlassian(t)
	srv.jiraHTTPClient = jiraLinksRedirectClient(ts)
	cloudID, asaRW, asaRO, projA, _ := seedJiraLinksFixture(t, srv, s)
	ctx := context.Background()

	// 1. Assign (PUT)
	rec := doJiraAdminReq(t, srv, http.MethodPut, "/api/v1/projects/"+projA.ID+"/jira", map[string]any{
		"service_account_id": asaRW.ID,
		"access_level":       "read_write",
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var assigned jiraapp.ProjectJiraReadModel
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &assigned))

	// 2. Bind (POST)
	rec = doJiraAdminReq(t, srv, http.MethodPost, "/api/v1/projects/"+projA.ID+"/jira/bindings", map[string]any{
		"jira_project_key": "ENG",
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

	// 3. Reassign (PUT): re-read updated after bind (bind bumps link.updated).
	freshRec := doJiraAdminReq(t, srv, http.MethodGet, "/api/v1/projects/"+projA.ID+"/jira", nil)
	require.Equal(t, http.StatusOK, freshRec.Code, freshRec.Body.String())
	var afterBind jiraapp.ProjectJiraReadModel
	require.NoError(t, json.Unmarshal(freshRec.Body.Bytes(), &afterBind))
	require.NotNil(t, afterBind.Updated)

	rec = doJiraAdminReq(t, srv, http.MethodPut, "/api/v1/projects/"+projA.ID+"/jira", map[string]any{
		"service_account_id": asaRO.ID,
		"access_level":       "read",
		"updated":            afterBind.Updated,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// 4. Unbind (DELETE)
	rec = doJiraAdminReq(t, srv, http.MethodDelete, "/api/v1/projects/"+projA.ID+"/jira/bindings/10001", nil)
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())

	// 5. Unassign (DELETE)
	rec = doJiraAdminReq(t, srv, http.MethodDelete, "/api/v1/projects/"+projA.ID+"/jira", nil)
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())

	// 6. Site disconnect (DELETE /api/v1/jira)
	rec = doJiraAdminReq(t, srv, http.MethodDelete, "/api/v1/jira", nil)
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())

	// Assert exactly 3 jira.project_link.assign records (assign, reassign, unassign).
	var assignAudits []*store.MutationAuditRecord
	require.Eventually(t, func() bool {
		var err error
		assignAudits, _, err = s.ListMutationAudits(ctx, store.MutationAuditFilter{
			MutationType: "jira.project_link.assign",
		})
		return err == nil && len(assignAudits) == 3
	}, 2*time.Second, 20*time.Millisecond, "expected 3 jira.project_link.assign audit records")

	assignActions := map[string]*store.MutationAuditRecord{}
	for _, r := range assignAudits {
		assert.Equal(t, "jira_project_link", r.TargetType)
		assert.Equal(t, projA.ID, r.TargetID)
		assert.NotEmpty(t, r.ActorPrincipalID)
		var after map[string]any
		require.NoError(t, json.Unmarshal([]byte(r.AfterSummary), &after))
		action, _ := after["action"].(string)
		assignActions[action] = r
	}
	require.Contains(t, assignActions, "assign")
	require.Contains(t, assignActions, "reassign")
	require.Contains(t, assignActions, "unassign")

	var reassignBefore, reassignAfter map[string]any
	require.NoError(t, json.Unmarshal([]byte(assignActions["reassign"].BeforeSummary), &reassignBefore))
	require.NoError(t, json.Unmarshal([]byte(assignActions["reassign"].AfterSummary), &reassignAfter))
	assert.Equal(t, asaRW.ID, reassignBefore["service_account_id"])
	assert.Equal(t, "read_write", reassignBefore["access_level"])
	assert.Equal(t, asaRO.ID, reassignAfter["service_account_id"])
	assert.Equal(t, "read", reassignAfter["access_level"])

	var unassignBefore map[string]any
	require.NoError(t, json.Unmarshal([]byte(assignActions["unassign"].BeforeSummary), &unassignBefore))
	assert.Equal(t, asaRO.ID, unassignBefore["service_account_id"])
	assert.Equal(t, "read", unassignBefore["access_level"])

	// Assert exactly 2 project.jira.binding.write records (bind, unbind).
	var bindingAudits []*store.MutationAuditRecord
	require.Eventually(t, func() bool {
		var err error
		bindingAudits, _, err = s.ListMutationAudits(ctx, store.MutationAuditFilter{
			MutationType: "project.jira.binding.write",
		})
		return err == nil && len(bindingAudits) == 2
	}, 2*time.Second, 20*time.Millisecond, "expected 2 project.jira.binding.write audit records")

	var sawBind, sawUnbind bool
	for _, r := range bindingAudits {
		assert.Equal(t, "jira_project_binding", r.TargetType)
		assert.Equal(t, projA.ID, r.TargetID)
		assert.NotEmpty(t, r.ActorPrincipalID)
		if r.AfterSummary != "" {
			var after map[string]any
			require.NoError(t, json.Unmarshal([]byte(r.AfterSummary), &after))
			if after["action"] == "bind" {
				sawBind = true
				assert.Equal(t, "10001", after["jira_project_id"])
				assert.Equal(t, "ENG", after["jira_project_key"])
				assert.Equal(t, true, after["created"])
			}
		}
		if r.BeforeSummary != "" {
			var before map[string]any
			require.NoError(t, json.Unmarshal([]byte(r.BeforeSummary), &before))
			if before["action"] == "unbind" {
				sawUnbind = true
				assert.Equal(t, "10001", before["jira_project_id"])
				assert.Equal(t, "ENG", before["jira_project_key"])
			}
		}
	}
	assert.True(t, sawBind, "expected bind audit record")
	assert.True(t, sawUnbind, "expected unbind audit record")

	// Assert exactly 1 jira.site.disconnect record.
	var disconnectAudits []*store.MutationAuditRecord
	require.Eventually(t, func() bool {
		var err error
		disconnectAudits, _, err = s.ListMutationAudits(ctx, store.MutationAuditFilter{
			MutationType: "jira.site.disconnect",
		})
		return err == nil && len(disconnectAudits) == 1
	}, 2*time.Second, 20*time.Millisecond, "expected 1 jira.site.disconnect audit record")

	var discBefore map[string]any
	require.NoError(t, json.Unmarshal([]byte(disconnectAudits[0].BeforeSummary), &discBefore))
	assert.Equal(t, "https://acme.atlassian.net", discBefore["site_url"])
	assert.Equal(t, cloudID, discBefore["cloud_id"])
}

func TestJiraLinksAPI_VerifyAllowsHubJiraAdminWithoutProjectUpdate(t *testing.T) {
	srv, s := testServer(t)
	_, ts := newJiraLinksFakeAtlassian(t)
	srv.jiraHTTPClient = jiraLinksRedirectClient(ts)
	_, asaRW, _, projA, _ := seedJiraLinksFixture(t, srv, s)
	ctx := context.Background()

	// Seed a link and binding on projA.
	require.Equal(t, http.StatusOK, doJiraAdminReq(t, srv, http.MethodPut, "/api/v1/projects/"+projA.ID+"/jira", map[string]any{
		"service_account_id": asaRW.ID,
		"access_level":       "read_write",
	}).Code)
	require.Equal(t, http.StatusCreated, doJiraAdminReq(t, srv, http.MethodPost, "/api/v1/projects/"+projA.ID+"/jira/bindings", map[string]any{
		"jira_project_key": "ENG",
	}).Code)

	// Create a user with a custom system role granting ONLY hub.jira.update (no project.update).
	jiraAdminRole, err := s.CreateRoleDefinition(ctx, &store.RoleDefinition{
		ID:          uuid.New().String(),
		Name:        "custom-jira-admin-only",
		ScopeType:   store.RoleScopeSystem,
		Permissions: []string{"hub.jira.update"},
	})
	require.NoError(t, err)

	jiraOnlyUser := &store.User{
		ID:          uuid.New().String(),
		Email:       "jira-only-admin@example.com",
		DisplayName: "Jira Only Admin",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
		Created:     time.Now(),
	}
	require.NoError(t, s.CreateUser(ctx, jiraOnlyUser))
	_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               uuid.New().String(),
		RoleDefinitionID: jiraAdminRole.ID,
		PrincipalType:    "user",
		PrincipalID:      jiraOnlyUser.ID,
		ScopeType:        store.RoleScopeSystem,
		CreatedBy:        "test",
	})
	require.NoError(t, err)
	// Give project-viewer (read-only) so GET /projects/{id}/jira succeeds without project.update.
	bindProjectRoleForJiraTest(t, s, jiraOnlyUser.ID, projA.ID, store.ProjectRoleViewer)

	// Confirm read model reports can_bind=true for this hub Jira admin.
	getRec := doJiraLinkReqAsInteractiveUser(t, srv, jiraOnlyUser, http.MethodGet, "/api/v1/projects/"+projA.ID+"/jira", nil)
	require.Equal(t, http.StatusOK, getRec.Code, getRec.Body.String())
	var model jiraapp.ProjectJiraReadModel
	require.NoError(t, json.Unmarshal(getRec.Body.Bytes(), &model))
	assert.True(t, model.CanBind, "hub.jira.update admin must have can_bind=true")

	// Confirm POST /api/v1/projects/{id}/jira/verify succeeds (200 OK) despite lacking project.update.
	verifyRec := doJiraLinkReqAsInteractiveUser(t, srv, jiraOnlyUser, http.MethodPost, "/api/v1/projects/"+projA.ID+"/jira/verify", nil)
	require.Equal(t, http.StatusOK, verifyRec.Code, "hub.jira.update admin must be allowed to verify: %s", verifyRec.Body.String())
}

// TestJiraLinksAPI_PreviousSiteBindingConflictAndSameKeyReproof verifies rev5-O2
// at the HTTP handler layer: ABC=10000 on site A -> forced switch to site B ->
// bind XYZ=10000 returns 409 previous_site_binding_conflict naming ABC and
// cloud A while leaving ABC untouched; same-key ABC=10000 returns 200 updated.
func TestJiraLinksAPI_PreviousSiteBindingConflictAndSameKeyReproof(t *testing.T) {
	srv, s := testServer(t)
	fa, ts := newJiraLinksFakeAtlassian(t)
	srv.jiraHTTPClient = jiraLinksRedirectClient(ts)
	cloudA, asaRW, _, projA, _ := seedJiraLinksFixture(t, srv, s)

	// Add ABC=10000 on site A.
	fa.mu.Lock()
	fa.projects["tok-rw"]["ABC"] = `{"id":"10000","key":"ABC","name":"Alpha"}`
	fa.projects["tok-rw"]["10000"] = `{"id":"10000","key":"ABC","name":"Alpha"}`
	fa.mu.Unlock()

	require.Equal(t, http.StatusOK, doJiraAdminReq(t, srv, http.MethodPut, "/api/v1/projects/"+projA.ID+"/jira", map[string]any{
		"service_account_id": asaRW.ID,
		"access_level":       "read_write",
	}).Code)
	require.Equal(t, http.StatusCreated, doJiraAdminReq(t, srv, http.MethodPost, "/api/v1/projects/"+projA.ID+"/jira/bindings", map[string]any{
		"jira_project_key": "ABC",
	}).Code)

	// Force-switch site to cloud-B.
	const cloudB = "22222222-2222-2222-2222-222222222222"
	rec := doJiraAdminReq(t, srv, http.MethodPut, "/api/v1/jira?force=true", map[string]any{
		"site_url": "https://beta.atlassian.net",
		"cloud_id": cloudB,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// Site B has XYZ with colliding numeric id 10000.
	fa.mu.Lock()
	fa.projects["tok-rw"]["XYZ"] = `{"id":"10000","key":"XYZ","name":"Xray"}`
	fa.mu.Unlock()

	time.Sleep(2 * time.Millisecond)
	conflictRec := doJiraAdminReq(t, srv, http.MethodPost, "/api/v1/projects/"+projA.ID+"/jira/bindings", map[string]any{
		"jira_project_key": "XYZ",
	})
	require.Equal(t, http.StatusConflict, conflictRec.Code, conflictRec.Body.String())

	var errResp struct {
		Error struct {
			Code    string         `json:"code"`
			Message string         `json:"message"`
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(conflictRec.Body.Bytes(), &errResp))
	assert.Equal(t, "previous_site_binding_conflict", errResp.Error.Code)
	assert.Contains(t, errResp.Error.Message, "ABC")
	assert.Contains(t, errResp.Error.Message, "XYZ")
	assert.Equal(t, "ABC", errResp.Error.Details["existing_jira_project_key"])
	assert.Equal(t, "ABC", errResp.Error.Details["jira_project_key"])
	assert.Equal(t, cloudA, errResp.Error.Details["cloud_id"])
	assert.Equal(t, "10000", errResp.Error.Details["jira_project_id"])
	assert.Equal(t, "XYZ", errResp.Error.Details["requested_jira_project_key"])

	// ABC row must be untouched on cloudA.
	getRec := doJiraAdminReq(t, srv, http.MethodGet, "/api/v1/projects/"+projA.ID+"/jira", nil)
	require.Equal(t, http.StatusOK, getRec.Code, getRec.Body.String())
	var model jiraapp.ProjectJiraReadModel
	require.NoError(t, json.Unmarshal(getRec.Body.Bytes(), &model))
	require.Len(t, model.Bindings, 1)
	assert.Equal(t, "ABC", model.Bindings[0].JiraProjectKey)
	assert.Equal(t, cloudA, model.Bindings[0].CloudID)
	assert.Equal(t, jiraapp.DerivedBindingStateSiteMismatch, model.Bindings[0].State)

	// Same-key ABC=10000 on site B still returns 200 OK with updated=true.
	time.Sleep(2 * time.Millisecond)
	rebindRec := doJiraAdminReq(t, srv, http.MethodPost, "/api/v1/projects/"+projA.ID+"/jira/bindings", map[string]any{
		"jira_project_key": "ABC",
	})
	require.Equal(t, http.StatusOK, rebindRec.Code, rebindRec.Body.String())
	var rebindResp map[string]any
	require.NoError(t, json.Unmarshal(rebindRec.Body.Bytes(), &rebindResp))
	assert.Equal(t, false, rebindResp["created"])
	assert.Equal(t, true, rebindResp["updated"])
}

type jiraDisconnectFaultSecretBackend struct {
	secret.SecretBackend
	mu           sync.Mutex
	failDeleteFn func(name string) error
	deleteCalls  []string
}

func (f *jiraDisconnectFaultSecretBackend) Delete(ctx context.Context, name, scope, scopeID string) error {
	f.mu.Lock()
	f.deleteCalls = append(f.deleteCalls, name)
	fn := f.failDeleteFn
	f.mu.Unlock()
	if fn != nil {
		if err := fn(name); err != nil {
			return err
		}
	}
	return f.SecretBackend.Delete(ctx, name, scope, scopeID)
}

func TestJiraLinksAPI_SiteDisconnectCleansUpWebhookSecrets(t *testing.T) {
	rotateTwice := func(t *testing.T, srv *Server) (firstSecret, secondSecret string) {
		t.Helper()
		rot1 := doJiraAdminReq(t, srv, http.MethodPost, "/api/v1/jira/webhook-secret/rotate", nil)
		require.Equal(t, http.StatusOK, rot1.Code, rot1.Body.String())
		var r1 JiraWebhookSecretRotateResponse
		require.NoError(t, json.Unmarshal(rot1.Body.Bytes(), &r1))
		require.NotEmpty(t, r1.Secret)

		rot2 := doJiraAdminReq(t, srv, http.MethodPost, "/api/v1/jira/webhook-secret/rotate", nil)
		require.Equal(t, http.StatusOK, rot2.Code, rot2.Body.String())
		var r2 JiraWebhookSecretRotateResponse
		require.NoError(t, json.Unmarshal(rot2.Body.Bytes(), &r2))
		require.NotEmpty(t, r2.Secret)
		require.NotNil(t, r2.PreviousSecretExpiresAt)
		return r1.Secret, r2.Secret
	}

	assertSecretsDeleted := func(t *testing.T, srv *Server, s store.Store) {
		t.Helper()
		ctx := context.Background()
		_, err := s.GetSecret(ctx, JiraSecretWebhookSecret, store.ScopeHub, srv.HubID())
		assert.ErrorIs(t, err, store.ErrNotFound, "JIRA_WEBHOOK_SECRET should be deleted")
		_, err = s.GetSecret(ctx, JiraSecretWebhookSecretPrevious, store.ScopeHub, srv.HubID())
		assert.ErrorIs(t, err, store.ErrNotFound, "JIRA_WEBHOOK_SECRET_PREVIOUS should be deleted")

		getRec := doJiraAdminReq(t, srv, http.MethodGet, "/api/v1/jira", nil)
		require.Equal(t, http.StatusOK, getRec.Code, getRec.Body.String())
		var cfg JiraConfigResponse
		require.NoError(t, json.Unmarshal(getRec.Body.Bytes(), &cfg))
		assert.False(t, cfg.Configured)
		assert.False(t, cfg.WebhookSecretSet)
		assert.Nil(t, cfg.PreviousSecretExpiresAt)
	}

	for _, withBackend := range []bool{true, false} {
		mode := "store_fallback"
		if withBackend {
			mode = "secret_backend"
		}
		t.Run("both_secrets_present_"+mode, func(t *testing.T) {
			srv, s := testServer(t)
			if withBackend {
				srv.SetSecretBackend(secret.NewLocalBackendWithCipher(s, srv.HubID(), srv.cipher))
			} else {
				srv.SetSecretBackend(nil)
			}
			_, ts := newJiraLinksFakeAtlassian(t)
			srv.jiraHTTPClient = jiraLinksRedirectClient(ts)
			seedJiraLinksFixture(t, srv, s)

			rotateTwice(t, srv)

			rec := doJiraAdminReq(t, srv, http.MethodDelete, "/api/v1/jira", nil)
			require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
			assertSecretsDeleted(t, srv, s)
		})
	}

	t.Run("only_current_secret_present", func(t *testing.T) {
		srv, s := testServer(t)
		srv.SetSecretBackend(secret.NewLocalBackendWithCipher(s, srv.HubID(), srv.cipher))
		_, ts := newJiraLinksFakeAtlassian(t)
		srv.jiraHTTPClient = jiraLinksRedirectClient(ts)
		seedJiraLinksFixture(t, srv, s)

		rot := doJiraAdminReq(t, srv, http.MethodPost, "/api/v1/jira/webhook-secret/rotate", nil)
		require.Equal(t, http.StatusOK, rot.Code, rot.Body.String())

		ctx := context.Background()
		_, err := s.GetSecret(ctx, JiraSecretWebhookSecret, store.ScopeHub, srv.HubID())
		require.NoError(t, err)
		_, err = s.GetSecret(ctx, JiraSecretWebhookSecretPrevious, store.ScopeHub, srv.HubID())
		require.ErrorIs(t, err, store.ErrNotFound)

		rec := doJiraAdminReq(t, srv, http.MethodDelete, "/api/v1/jira", nil)
		require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
		assertSecretsDeleted(t, srv, s)
	})

	t.Run("neither_secret_present", func(t *testing.T) {
		srv, s := testServer(t)
		srv.SetSecretBackend(secret.NewLocalBackendWithCipher(s, srv.HubID(), srv.cipher))
		_, ts := newJiraLinksFakeAtlassian(t)
		srv.jiraHTTPClient = jiraLinksRedirectClient(ts)
		seedJiraLinksFixture(t, srv, s)

		rec := doJiraAdminReq(t, srv, http.MethodDelete, "/api/v1/jira", nil)
		require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
		assertSecretsDeleted(t, srv, s)
	})

	t.Run("non_force_conflict_preserves_secrets_and_force_deletes_them", func(t *testing.T) {
		srv, s := testServer(t)
		srv.SetSecretBackend(secret.NewLocalBackendWithCipher(s, srv.HubID(), srv.cipher))
		_, ts := newJiraLinksFakeAtlassian(t)
		srv.jiraHTTPClient = jiraLinksRedirectClient(ts)
		_, asaRW, _, projA, _ := seedJiraLinksFixture(t, srv, s)
		ctx := context.Background()

		rotateTwice(t, srv)

		// Link projA so non-force DELETE /api/v1/jira is refused with 409.
		assignRec := doJiraAdminReq(t, srv, http.MethodPut, "/api/v1/projects/"+projA.ID+"/jira", map[string]any{
			"service_account_id": asaRW.ID,
			"access_level":       "read_write",
		})
		require.Equal(t, http.StatusOK, assignRec.Code, assignRec.Body.String())

		// Without ?force=true -> 409 jira_site_has_links, secrets must remain intact.
		rec := doJiraAdminReq(t, srv, http.MethodDelete, "/api/v1/jira", nil)
		require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), ErrCodeJiraSiteHasLinks)

		_, err := s.GetSecret(ctx, JiraSecretWebhookSecret, store.ScopeHub, srv.HubID())
		require.NoError(t, err, "409 conflict must not delete JIRA_WEBHOOK_SECRET")
		_, err = s.GetSecret(ctx, JiraSecretWebhookSecretPrevious, store.ScopeHub, srv.HubID())
		require.NoError(t, err, "409 conflict must not delete JIRA_WEBHOOK_SECRET_PREVIOUS")

		// With ?force=true -> 204 No Content, site disconnected and both secrets deleted.
		rec = doJiraAdminReq(t, srv, http.MethodDelete, "/api/v1/jira?force=true", nil)
		require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
		assertSecretsDeleted(t, srv, s)
	})

	t.Run("delete_error_surfaces_500_attempts_both_and_retry_recovers", func(t *testing.T) {
		srv, s := testServer(t)
		fb := &jiraDisconnectFaultSecretBackend{
			SecretBackend: secret.NewLocalBackendWithCipher(s, srv.HubID(), srv.cipher),
		}
		srv.SetSecretBackend(fb)
		_, ts := newJiraLinksFakeAtlassian(t)
		srv.jiraHTTPClient = jiraLinksRedirectClient(ts)
		seedJiraLinksFixture(t, srv, s)
		ctx := context.Background()

		prevVal, curVal := rotateTwice(t, srv)

		fb.mu.Lock()
		fb.failDeleteFn = func(name string) error {
			if name == JiraSecretWebhookSecret {
				return errors.New("simulated secret backend outage")
			}
			return nil
		}
		fb.mu.Unlock()

		// First DELETE disconnects the site, deletes _PREVIOUS, and returns 500
		// because deleting JIRA_WEBHOOK_SECRET failed.
		rec := doJiraAdminReq(t, srv, http.MethodDelete, "/api/v1/jira", nil)
		require.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
		assert.NotContains(t, rec.Body.String(), prevVal, "response must not leak previous secret")
		assert.NotContains(t, rec.Body.String(), curVal, "response must not leak current secret")

		// Site config is disconnected, _PREVIOUS is deleted, current secret still remains.
		getRec := doJiraAdminReq(t, srv, http.MethodGet, "/api/v1/jira", nil)
		require.Equal(t, http.StatusOK, getRec.Code, getRec.Body.String())
		var cfg JiraConfigResponse
		require.NoError(t, json.Unmarshal(getRec.Body.Bytes(), &cfg))
		assert.False(t, cfg.Configured)
		assert.True(t, cfg.WebhookSecretSet)
		assert.Nil(t, cfg.PreviousSecretExpiresAt)

		_, err := s.GetSecret(ctx, JiraSecretWebhookSecretPrevious, store.ScopeHub, srv.HubID())
		assert.ErrorIs(t, err, store.ErrNotFound, "second secret should still be deleted when first fails")
		_, err = s.GetSecret(ctx, JiraSecretWebhookSecret, store.ScopeHub, srv.HubID())
		require.NoError(t, err, "failed secret should still exist until retry")

		// Mutation audit for the site disconnect must still be emitted.
		require.Eventually(t, func() bool {
			audits, _, listErr := s.ListMutationAudits(ctx, store.MutationAuditFilter{
				MutationType: "jira.site.disconnect",
			})
			return listErr == nil && len(audits) == 1
		}, 2*time.Second, 20*time.Millisecond, "expected jira.site.disconnect audit record")

		// Clear fault and retry DELETE /api/v1/jira -> idempotent 204 cleanup.
		fb.mu.Lock()
		fb.failDeleteFn = nil
		fb.mu.Unlock()

		retryRec := doJiraAdminReq(t, srv, http.MethodDelete, "/api/v1/jira", nil)
		require.Equal(t, http.StatusNoContent, retryRec.Code, retryRec.Body.String())
		assertSecretsDeleted(t, srv, s)
	})

	t.Run("force_delete_error_instructs_force_retry_and_recovers", func(t *testing.T) {
		srv, s := testServer(t)
		fb := &jiraDisconnectFaultSecretBackend{
			SecretBackend: secret.NewLocalBackendWithCipher(s, srv.HubID(), srv.cipher),
		}
		srv.SetSecretBackend(fb)
		_, ts := newJiraLinksFakeAtlassian(t)
		srv.jiraHTTPClient = jiraLinksRedirectClient(ts)
		_, asaRW, _, projA, _ := seedJiraLinksFixture(t, srv, s)
		ctx := context.Background()

		// Link projA so disconnecting (and retrying after a failed sweep) requires ?force=true.
		assignRec := doJiraAdminReq(t, srv, http.MethodPut, "/api/v1/projects/"+projA.ID+"/jira", map[string]any{
			"service_account_id": asaRW.ID,
			"access_level":       "read_write",
		})
		require.Equal(t, http.StatusOK, assignRec.Code, assignRec.Body.String())

		prevVal, curVal := rotateTwice(t, srv)

		fb.mu.Lock()
		fb.failDeleteFn = func(name string) error {
			if name == JiraSecretWebhookSecret {
				return errors.New("simulated secret backend outage")
			}
			return nil
		}
		fb.mu.Unlock()

		// Forced disconnect succeeds on config but fails secret cleanup -> 500
		// instructing the operator to retry with ?force=true.
		rec := doJiraAdminReq(t, srv, http.MethodDelete, "/api/v1/jira?force=true", nil)
		require.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "DELETE /api/v1/jira?force=true")
		assert.NotContains(t, rec.Body.String(), prevVal, "response must not leak previous secret")
		assert.NotContains(t, rec.Body.String(), curVal, "response must not leak current secret")

		_, err := s.GetSecret(ctx, JiraSecretWebhookSecretPrevious, store.ScopeHub, srv.HubID())
		assert.ErrorIs(t, err, store.ErrNotFound, "second secret should still be deleted when first fails")
		_, err = s.GetSecret(ctx, JiraSecretWebhookSecret, store.ScopeHub, srv.HubID())
		require.NoError(t, err, "failed secret should still exist until retry")

		// Clear fault and follow the returned ?force=true retry instruction -> 204 and clean.
		fb.mu.Lock()
		fb.failDeleteFn = nil
		fb.mu.Unlock()

		retryRec := doJiraAdminReq(t, srv, http.MethodDelete, "/api/v1/jira?force=true", nil)
		require.Equal(t, http.StatusNoContent, retryRec.Code, retryRec.Body.String())
		assertSecretsDeleted(t, srv, s)
	})

	t.Run("non_internal_user_secret_preserved", func(t *testing.T) {
		srv, s := testServer(t)
		srv.SetSecretBackend(secret.NewLocalBackendWithCipher(s, srv.HubID(), srv.cipher))
		_, ts := newJiraLinksFakeAtlassian(t)
		srv.jiraHTTPClient = jiraLinksRedirectClient(ts)
		seedJiraLinksFixture(t, srv, s)
		ctx := context.Background()

		_, err := s.UpsertSecret(ctx, &store.Secret{
			ID:             "10000000-0000-4000-8000-000000000101",
			Key:            JiraSecretWebhookSecret,
			EncryptedValue: "user-managed-env-value",
			Scope:          store.ScopeHub,
			ScopeID:        srv.HubID(),
			SecretType:     store.SecretTypeEnvironment,
			Version:        1,
		})
		require.NoError(t, err)

		rec := doJiraAdminReq(t, srv, http.MethodDelete, "/api/v1/jira", nil)
		require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())

		stillThere, err := s.GetSecret(ctx, JiraSecretWebhookSecret, store.ScopeHub, srv.HubID())
		require.NoError(t, err, "non-internal hub secret must not be deleted on site disconnect")
		assert.Equal(t, store.SecretTypeEnvironment, stillThere.SecretType)
	})
}
