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
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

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
	bindProjectRole(t, s, member.ID, proj.ID, store.ProjectRoleMember)
	bindProjectRole(t, s, viewer.ID, proj.ID, store.ProjectRoleViewer)

	otherProj := &store.Project{
		ID:      api.NewUUID(),
		Name:    "S1a Other Project",
		Slug:    "s1a-other-proj",
		OwnerID: member.ID,
	}
	require.NoError(t, s.CreateProject(ctx, otherProj))
	bindProjectRole(t, s, member.ID, otherProj.ID, store.ProjectRoleMember)

	path := "/api/v1/projects/" + proj.ID + "/system-one/evaluations"
	memberIdent := NewAuthenticatedUser(member.ID, member.Email, member.DisplayName, member.Role, "api")
	viewerIdent := NewAuthenticatedUser(viewer.ID, viewer.Email, viewer.DisplayName, viewer.Role, "api")

	// 1. Default off -> 404 for both POST and GET.
	rec := doRequestAsUser(t, srv, memberIdent, http.MethodPost, path, map[string]any{})
	assert.Equal(t, http.StatusNotFound, rec.Code)
	rec = doRequestAsUser(t, srv, memberIdent, http.MethodGet, path, nil)
	assert.Equal(t, http.StatusNotFound, rec.Code)

	// 2. Only hub.system_one enabled -> still 404.
	setExperimentEnabled(t, srv, experiments.SystemOne, true)
	rec = doRequestAsUser(t, srv, memberIdent, http.MethodPost, path, map[string]any{})
	assert.Equal(t, http.StatusNotFound, rec.Code)

	// 3. Only hub.system_one_evaluate enabled -> still 404.
	setExperimentEnabled(t, srv, experiments.SystemOne, false)
	setExperimentEnabled(t, srv, experiments.SystemOneEvaluate, true)
	rec = doRequestAsUser(t, srv, memberIdent, http.MethodPost, path, map[string]any{})
	assert.Equal(t, http.StatusNotFound, rec.Code)

	// 4. Both enabled -> method dispatch + authz active.
	setExperimentEnabled(t, srv, experiments.SystemOne, true)

	// 4a. Non-POST -> 405.
	rec = doRequestAsUser(t, srv, memberIdent, http.MethodGet, path, nil)
	assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)

	// 4b. Unauthenticated -> 401.
	rec = doRequestNoAuth(t, srv, http.MethodPost, path, map[string]any{})
	assert.Equal(t, http.StatusUnauthorized, rec.Code)

	// 4c. Viewer lacks system_one.evaluate -> 403.
	rec = doRequestAsUser(t, srv, viewerIdent, http.MethodPost, path, map[string]any{})
	assert.Equal(t, http.StatusForbidden, rec.Code)

	// 4d. Member with session JWT holds system_one.evaluate -> passes authz (501 stub).
	rec = doRequestAsUser(t, srv, memberIdent, http.MethodPost, path, map[string]any{})
	assert.Equal(t, http.StatusNotImplemented, rec.Code)

	// 4e. Scoped UAT: with system_one:evaluate on project boundary -> 501; without -> 403; wrong project -> 404/403.
	uatWithScope := projectOpsMint(t, srv, member.ID, projectBoundary(proj.ID), "system_one:evaluate")
	rec = doRequestWithBearer(t, srv, uatWithScope, http.MethodPost, path, map[string]any{})
	assert.Equal(t, http.StatusNotImplemented, rec.Code)

	uatHubWithScope := projectOpsMint(t, srv, member.ID, hubBoundary(), "system_one:evaluate")
	rec = doRequestWithBearer(t, srv, uatHubWithScope, http.MethodPost, path, map[string]any{})
	assert.Equal(t, http.StatusNotImplemented, rec.Code)

	uatNoScope := projectOpsMint(t, srv, member.ID, projectBoundary(proj.ID), "project:read")
	rec = doRequestWithBearer(t, srv, uatNoScope, http.MethodPost, path, map[string]any{})
	assert.Equal(t, http.StatusForbidden, rec.Code)

	uatOtherProj := projectOpsMint(t, srv, member.ID, projectBoundary(otherProj.ID), "system_one:evaluate")
	rec = doRequestWithBearer(t, srv, uatOtherProj, http.MethodPost, path, map[string]any{})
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
			agentIdent := &agentIdentityWrapper{claims: &AgentTokenClaims{
				ProjectID: tc.projID,
				Scopes:    ScopesForRole(tc.role),
			}}
			agentIdent.claims.Subject = agentID
			rec := doRequestWithIdentity(t, srv, agentIdent, http.MethodPost, path, map[string]any{})
			assert.Equal(t, tc.wantCode, rec.Code)
		})
	}
}
