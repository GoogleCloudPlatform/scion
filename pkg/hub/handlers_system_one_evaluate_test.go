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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func setEvalExperimentOverrides(t *testing.T, srv *Server, overrides map[string]bool) {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"overrides": overrides})
	require.NoError(t, err)
	ops := srv.GetOperationalSettings()
	require.NotNil(t, ops)
	_, err = ops.Update(
		context.Background(),
		"experiments",
		json.RawMessage(raw),
		"test-admin",
		ops.SectionRevision("experiments"),
		"managed",
	)
	require.NoError(t, err)
}

func bindEvalProjectRole(t *testing.T, s store.Store, userID, projectID, roleName string) {
	t.Helper()
	ctx := context.Background()
	role, err := s.GetRoleDefinitionByName(ctx, roleName, store.RoleScopeProject)
	require.NoError(t, err)
	_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               api.NewUUID(),
		RoleDefinitionID: role.ID,
		PrincipalType:    "user",
		PrincipalID:      userID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          projectID,
	})
	require.NoError(t, err)
}

func mintEvalUAT(t *testing.T, srv *Server, user *store.User, boundary TokenBoundary, scopes ...string) string {
	t.Helper()
	ident := NewAuthenticatedUser(user.ID, user.Email, user.DisplayName, user.Role, string(ClientTypeAPI))
	ctx := contextWithIdentity(context.Background(), ident)
	ctx = contextWithCredentialContext(ctx, CredentialContext{Kind: CredentialKindInteractive, ID: "eval-test-session"})
	key, _, err := srv.uatService.CreateTokenWithParams(ctx, CreateTokenParams{
		UserID:   user.ID,
		Name:     "eval-" + api.NewUUID()[:8],
		Boundary: boundary,
		Scopes:   scopes,
	})
	require.NoError(t, err)
	return key
}

func doEvalBearerReq(t *testing.T, srv *Server, method, path, token string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		require.NoError(t, json.NewEncoder(&buf).Encode(body))
	}
	req := httptest.NewRequest(method, path, &buf)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func doEvalIdentityReq(t *testing.T, srv *Server, ident Identity, cc CredentialContext, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		require.NoError(t, json.NewEncoder(&buf).Encode(body))
	}
	req := httptest.NewRequest(method, path, &buf)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	ctx := contextWithIdentity(req.Context(), ident)
	ctx = contextWithCredentialContext(ctx, cc)
	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, req.WithContext(ctx))
	return rec
}

// TestProjectSystemOneEvaluate_StubAuthzAndExperimentGate pins the S1a
// foundation stub for POST /api/v1/projects/{id}/system-one/evaluations
// (ptone/scion#10138):
//   - 404 when either hub.system_one or hub.system_one_evaluate is off;
//   - 405 for non-POST methods when both experiments are on;
//   - 401 unauthenticated;
//   - 404 cross-project agent isolation;
//   - 403 for callers lacking system_one.evaluate (viewer, UAT without
//     system_one:evaluate, agent with readonly role);
//   - 501 (passes authz gate into stub) for session member, scoped UAT with
//     system_one:evaluate on project/hub boundary, and same-project baseline/full
//     agent.
func TestProjectSystemOneEvaluate_StubAuthzAndExperimentGate(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	member := &store.User{
		ID:          api.NewUUID(),
		Email:       "s1a-eval-member@example.com",
		DisplayName: "Eval Member",
		Role:        store.UserRoleMember,
		Status:      "active",
	}
	require.NoError(t, s.CreateUser(ctx, member))

	viewer := &store.User{
		ID:          api.NewUUID(),
		Email:       "s1a-eval-viewer@example.com",
		DisplayName: "Eval Viewer",
		Role:        store.UserRoleMember,
		Status:      "active",
	}
	require.NoError(t, s.CreateUser(ctx, viewer))

	proj := &store.Project{
		ID:      api.NewUUID(),
		Name:    "S1a Eval Project",
		Slug:    "s1a-eval-proj",
		OwnerID: member.ID,
	}
	require.NoError(t, s.CreateProject(ctx, proj))
	bindEvalProjectRole(t, s, member.ID, proj.ID, store.ProjectRoleMember)
	bindEvalProjectRole(t, s, viewer.ID, proj.ID, store.ProjectRoleViewer)

	otherProj := &store.Project{
		ID:      api.NewUUID(),
		Name:    "S1a Other Project",
		Slug:    "s1a-other-proj",
		OwnerID: member.ID,
	}
	require.NoError(t, s.CreateProject(ctx, otherProj))
	bindEvalProjectRole(t, s, member.ID, otherProj.ID, store.ProjectRoleMember)

	path := "/api/v1/projects/" + proj.ID + "/system-one/evaluations"

	// 1. Default off -> 404 for both POST and GET.
	rec := doRequestAsUser(t, srv, member, http.MethodPost, path, map[string]any{})
	assert.Equal(t, http.StatusNotFound, rec.Code)
	rec = doRequestAsUser(t, srv, member, http.MethodGet, path, nil)
	assert.Equal(t, http.StatusNotFound, rec.Code)

	// 2. Only hub.system_one enabled -> still 404.
	setEvalExperimentOverrides(t, srv, map[string]bool{
		experiments.SystemOne:         true,
		experiments.SystemOneEvaluate: false,
	})
	rec = doRequestAsUser(t, srv, member, http.MethodPost, path, map[string]any{})
	assert.Equal(t, http.StatusNotFound, rec.Code)

	// 3. Only hub.system_one_evaluate enabled -> still 404.
	setEvalExperimentOverrides(t, srv, map[string]bool{
		experiments.SystemOne:         false,
		experiments.SystemOneEvaluate: true,
	})
	rec = doRequestAsUser(t, srv, member, http.MethodPost, path, map[string]any{})
	assert.Equal(t, http.StatusNotFound, rec.Code)

	// 4. Both enabled -> method dispatch + authz active.
	setEvalExperimentOverrides(t, srv, map[string]bool{
		experiments.SystemOne:         true,
		experiments.SystemOneEvaluate: true,
	})

	// 4a. Non-POST -> 405.
	rec = doRequestAsUser(t, srv, member, http.MethodGet, path, nil)
	assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)

	// 4b. Unauthenticated -> 401.
	rec = doRequestNoAuth(t, srv, http.MethodPost, path, map[string]any{})
	assert.Equal(t, http.StatusUnauthorized, rec.Code)

	// 4c. Viewer lacks system_one.evaluate -> 403.
	rec = doRequestAsUser(t, srv, viewer, http.MethodPost, path, map[string]any{})
	assert.Equal(t, http.StatusForbidden, rec.Code)

	// 4d. Member with session JWT holds system_one.evaluate -> passes authz (501 stub).
	rec = doRequestAsUser(t, srv, member, http.MethodPost, path, map[string]any{})
	assert.Equal(t, http.StatusNotImplemented, rec.Code)

	// 4e. Scoped UAT: with system_one:evaluate on project/hub boundary -> 501; without -> 403; wrong project -> 403.
	uatWithScope := mintEvalUAT(t, srv, member, projectBoundary(proj.ID), "system_one:evaluate")
	rec = doEvalBearerReq(t, srv, http.MethodPost, path, uatWithScope, map[string]any{})
	assert.Equal(t, http.StatusNotImplemented, rec.Code)

	uatHubWithScope := mintEvalUAT(t, srv, member, hubBoundary(), "system_one:evaluate")
	rec = doEvalBearerReq(t, srv, http.MethodPost, path, uatHubWithScope, map[string]any{})
	assert.Equal(t, http.StatusNotImplemented, rec.Code)

	uatNoScope := mintEvalUAT(t, srv, member, projectBoundary(proj.ID), "project:read")
	rec = doEvalBearerReq(t, srv, http.MethodPost, path, uatNoScope, map[string]any{})
	assert.Equal(t, http.StatusForbidden, rec.Code)

	uatOtherProj := mintEvalUAT(t, srv, member, projectBoundary(otherProj.ID), "system_one:evaluate")
	rec = doEvalBearerReq(t, srv, http.MethodPost, path, uatOtherProj, map[string]any{})
	assert.Equal(t, http.StatusForbidden, rec.Code)

	// 4f. Agent JWTs:
	// - baseline & full in same project carry ScopeSystemOneEvaluate -> 501
	// - readonly in same project lacks ScopeSystemOneEvaluate -> 403
	// - baseline in other project -> 404 (project isolation)
	for _, tc := range []struct {
		name     string
		projID   string
		role     AgentRole
		wantCode int
	}{
		{name: "same_project_baseline", projID: proj.ID, role: AgentRoleBaseline, wantCode: http.StatusNotImplemented},
		{name: "same_project_full", projID: proj.ID, role: AgentRoleFull, wantCode: http.StatusNotImplemented},
		{name: "same_project_readonly", projID: proj.ID, role: AgentRoleReadOnly, wantCode: http.StatusForbidden},
		{name: "other_project_baseline", projID: otherProj.ID, role: AgentRoleBaseline, wantCode: http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			agentID := api.NewUUID()
			agentIdent := &agentIdentityWrapper{AgentTokenClaims: &AgentTokenClaims{
				ProjectID: tc.projID,
				Scopes:    ScopesForRole(tc.role),
			}}
			agentIdent.Subject = agentID
			rec := doEvalIdentityReq(t, srv, agentIdent, CredentialContext{
				Kind: CredentialKindAgentJWT,
				ID:   "ajwt-" + tc.name,
			}, http.MethodPost, path, map[string]any{})
			assert.Equal(t, tc.wantCode, rec.Code)
		})
	}
}
