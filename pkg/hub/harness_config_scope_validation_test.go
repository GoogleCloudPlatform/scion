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
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// TestCreateHarnessConfig_ScopeValidation verifies that createHarnessConfig
// accepts only the canonical scopes ("", "global", "project", "user") and
// rejects anything else — including the removed legacy "grove" scope and
// arbitrary garbage — with 400 instead of silently storing it and flattening
// its storage path.
func TestCreateHarnessConfig_ScopeValidation(t *testing.T) {
	srv, _ := testServer(t)

	valid := []struct {
		name    string
		scope   string
		scopeID string
	}{
		{"empty defaults to global", "", ""},
		{"global", store.HarnessConfigScopeGlobal, ""},
		{"project", store.HarnessConfigScopeProject, tid("hc-scope-validation-project")},
		{"user", store.HarnessConfigScopeUser, ""},
	}
	for _, tt := range valid {
		t.Run("accepts/"+tt.name, func(t *testing.T) {
			body := CreateHarnessConfigRequest{
				Name:    "hc-" + tt.name,
				Harness: "claude",
				Scope:   tt.scope,
				ScopeID: tt.scopeID,
			}
			rec := doRequest(t, srv, http.MethodPost, "/api/v1/harness-configs", body)
			require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())
		})
	}

	invalid := []string{"grove", "bogus"}
	for _, scope := range invalid {
		t.Run("rejects/"+scope, func(t *testing.T) {
			body := CreateHarnessConfigRequest{
				Name:    "hc-invalid-" + scope,
				Harness: "claude",
				Scope:   scope,
			}
			rec := doRequest(t, srv, http.MethodPost, "/api/v1/harness-configs", body)
			assert.Equal(t, http.StatusBadRequest, rec.Code, "body: %s", rec.Body.String())
			assert.Contains(t, rec.Body.String(), "invalid scope", "body: %s", rec.Body.String())
		})
	}
}

// TestCreateHarnessConfig_RejectsGroveScopeCollision verifies the rejection
// for two different projects POSTing a harness config with the removed
// "grove" scope: ResourceStoragePath has no arm for "grove", so a stored
// "grove" scope would fall through to the flattened default path shared by
// every project. Both requests are rejected with 400, and neither harness
// config is stored.
func TestCreateHarnessConfig_RejectsGroveScopeCollision(t *testing.T) {
	srv, s := testServer(t)

	projA := tid("hc-collision-project-a")
	projB := tid("hc-collision-project-b")

	for _, projectID := range []string{projA, projB} {
		body := CreateHarnessConfigRequest{
			Name:    "shared-hc",
			Harness: "claude",
			Scope:   "grove",
			ScopeID: projectID,
		}
		rec := doRequest(t, srv, http.MethodPost, "/api/v1/harness-configs", body)
		assert.Equal(t, http.StatusBadRequest, rec.Code, "body: %s", rec.Body.String())
		assert.Contains(t, rec.Body.String(), "invalid scope", "body: %s", rec.Body.String())
	}

	result, err := s.ListHarnessConfigs(t.Context(), store.HarnessConfigFilter{}, store.ListOptions{})
	require.NoError(t, err)
	assert.Empty(t, result.Items, "no harness config should have been stored for either project")
}

// TestHandleHarnessConfigClone_ScopeValidation verifies the same up-front
// scope validation on the harness-config clone path: "", "global", "project"
// and "user" are all accepted (the clone authorization switch has an arm for
// each), while anything else — including the removed "grove" scope and
// arbitrary garbage — is rejected with 400, echoing the value, before it
// ever reaches the authorization switch.
func TestHandleHarnessConfigClone_ScopeValidation(t *testing.T) {
	srv, _ := testServer(t)

	// Create a source harness config to clone from.
	createBody := CreateHarnessConfigRequest{
		Name:    "clone-source",
		Harness: "claude",
		Scope:   store.HarnessConfigScopeGlobal,
	}
	createRec := doRequest(t, srv, http.MethodPost, "/api/v1/harness-configs", createBody)
	require.Equal(t, http.StatusCreated, createRec.Code, "body: %s", createRec.Body.String())
	var created CreateHarnessConfigResponse
	require.NoError(t, json.Unmarshal(createRec.Body.Bytes(), &created))
	require.NotNil(t, created.HarnessConfig)

	valid := []struct {
		name    string
		scope   string
		scopeID string
	}{
		{"empty defaults to source scope", "", ""},
		{"global", store.HarnessConfigScopeGlobal, ""},
		{"project", store.HarnessConfigScopeProject, tid("hc-scope-validation-clone-project")},
		{"user", store.HarnessConfigScopeUser, ""},
	}
	for _, tt := range valid {
		t.Run("accepts/"+tt.name, func(t *testing.T) {
			body := CloneTemplateRequest{
				Name:    "clone-" + tt.name,
				Scope:   tt.scope,
				ScopeID: tt.scopeID,
			}
			rec := doRequest(t, srv, http.MethodPost, "/api/v1/harness-configs/"+created.HarnessConfig.ID+"/clone", body)
			assert.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())
		})
	}

	invalid := []string{"grove", "bogus"}
	for _, scope := range invalid {
		t.Run("rejects/"+scope, func(t *testing.T) {
			body := CloneTemplateRequest{
				Name:  "clone-invalid-" + scope,
				Scope: scope,
			}
			rec := doRequest(t, srv, http.MethodPost, "/api/v1/harness-configs/"+created.HarnessConfig.ID+"/clone", body)
			assert.Equal(t, http.StatusBadRequest, rec.Code, "body: %s", rec.Body.String())
			assert.Contains(t, rec.Body.String(), "invalid scope", "body: %s", rec.Body.String())
		})
	}
}

// TestUpdateHarnessConfig_PreservesScopeAndOwnership verifies that
// updateHarnessConfig (PUT /api/v1/harness-configs/{id}) keeps the stored
// record's scope, scope ID, owner and storage location regardless of what
// the request body carries, the same way updateTemplateV2 does. A PUT is
// accepted (200) even when its body names a different scope, scope ID,
// owner, storage path, storage URI and storage bucket, and both the stored
// and the returned record keep the original values.
func TestUpdateHarnessConfig_PreservesScopeAndOwnership(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	hc := &store.HarnessConfig{
		ID:            tid("hc-update-preserve"),
		Slug:          "hc-update-preserve",
		Name:          "Update Preserve Test",
		Harness:       "claude",
		Scope:         store.HarnessConfigScopeProject,
		ScopeID:       tid("hc-scope-update-project"),
		OwnerID:       tid("hc-scope-update-owner"),
		StoragePath:   "harness-configs/original-path/",
		StorageURI:    "gs://original-bucket/harness-configs/original-path/",
		StorageBucket: "original-bucket",
		Status:        store.HarnessConfigStatusActive,
		Created:       time.Now(),
		Updated:       time.Now(),
	}
	require.NoError(t, s.CreateHarnessConfig(ctx, hc))

	body := store.HarnessConfig{
		Name:          "Updated Name",
		Slug:          hc.Slug,
		Harness:       hc.Harness,
		Scope:         store.HarnessConfigScopeUser,
		ScopeID:       tid("hc-scope-update-other-project"),
		OwnerID:       tid("hc-scope-update-other-owner"),
		StoragePath:   "harness-configs/attacker-path/",
		StorageURI:    "gs://attacker-bucket/harness-configs/attacker-path/",
		StorageBucket: "attacker-bucket",
		Status:        store.HarnessConfigStatusActive,
	}
	rec := doRequest(t, srv, http.MethodPut, "/api/v1/harness-configs/"+hc.ID, body)
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

	var returned store.HarnessConfig
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &returned))
	assert.Equal(t, hc.Scope, returned.Scope, "returned scope must be unchanged")
	assert.Equal(t, hc.ScopeID, returned.ScopeID, "returned scope ID must be unchanged")
	assert.Equal(t, hc.OwnerID, returned.OwnerID, "returned owner must be unchanged")
	assert.Equal(t, hc.StoragePath, returned.StoragePath, "returned storage path must be unchanged")
	assert.Equal(t, hc.StorageURI, returned.StorageURI, "returned storage URI must be unchanged")
	assert.Equal(t, hc.StorageBucket, returned.StorageBucket, "returned storage bucket must be unchanged")
	assert.Equal(t, "Updated Name", returned.Name)

	stored, err := s.GetHarnessConfig(ctx, hc.ID)
	require.NoError(t, err)
	assert.Equal(t, hc.Scope, stored.Scope, "stored scope must be unchanged")
	assert.Equal(t, hc.StoragePath, stored.StoragePath, "stored storage path must be unchanged")
	assert.Equal(t, hc.StorageURI, stored.StorageURI, "stored storage URI must be unchanged")
	assert.Equal(t, hc.StorageBucket, stored.StorageBucket, "stored storage bucket must be unchanged")
	assert.Equal(t, hc.ScopeID, stored.ScopeID, "stored scope ID must be unchanged")
	assert.Equal(t, hc.OwnerID, stored.OwnerID, "stored owner must be unchanged")
	assert.Equal(t, "Updated Name", stored.Name)
}

// TestCreateHarnessConfig_ProjectScopeRequiresScopeID verifies ptone/scion#6841
// (item 1): createHarnessConfig rejects scope="project" with an empty scopeId
// with 400 and stores nothing, both for hub admins and for project members.
func TestCreateHarnessConfig_ProjectScopeRequiresScopeID(t *testing.T) {
	srv, s, alice, _, _ := setupHarnessConfigScopeTest(t)

	body := CreateHarnessConfigRequest{
		Name:    "orphan-project-hc",
		Harness: "claude",
		Scope:   store.HarnessConfigScopeProject,
		ScopeID: "",
	}

	t.Run("admin", func(t *testing.T) {
		rec := doRequest(t, srv, http.MethodPost, "/api/v1/harness-configs", body)
		assert.Equal(t, http.StatusBadRequest, rec.Code, "body: %s", rec.Body.String())
		assert.Contains(t, rec.Body.String(), "scopeId", "body: %s", rec.Body.String())
	})

	t.Run("project_member", func(t *testing.T) {
		rec := doRequestAsUser(t, srv, alice, http.MethodPost, "/api/v1/harness-configs", body)
		assert.Equal(t, http.StatusBadRequest, rec.Code, "body: %s", rec.Body.String())
		assert.Contains(t, rec.Body.String(), "scopeId", "body: %s", rec.Body.String())
	})

	result, err := s.ListHarnessConfigs(t.Context(), store.HarnessConfigFilter{}, store.ListOptions{})
	require.NoError(t, err)
	assert.Empty(t, result.Items, "no harness config should be stored when project scopeId is missing")
}

// TestHandleHarnessConfigClone_ProjectScopeDefaultAndAuthz verifies ptone/scion#6841
// (item 2): omitting scopeId when cloning a project-scoped harness config defaults
// scopeId to source.ScopeID so project members can clone within their project,
// while preserving authorization boundaries for explicit scopeId, req.ProjectID
// fallback ordering, viewers/non-members, global/user sources, and empty source
// scopeId.
func TestHandleHarnessConfigClone_ProjectScopeDefaultAndAuthz(t *testing.T) {
	srv, s, alice, carol, projectA := setupHarnessConfigScopeTest(t)
	ctx := context.Background()

	bindProjectRole := func(t *testing.T, userID, projectID, roleName string) {
		t.Helper()
		rd, err := s.GetRoleDefinitionByName(ctx, roleName, store.RoleScopeProject)
		require.NoError(t, err)
		_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
			RoleDefinitionID: rd.ID,
			PrincipalType:    store.RoleBindingPrincipalUser,
			PrincipalID:      userID,
			ScopeType:        store.RoleScopeProject,
			ScopeID:          projectID,
			CreatedBy:        "test",
		})
		require.NoError(t, err)
	}

	// Second project where only dualMember (not alice) has membership.
	projectB := &store.Project{
		ID: tid("hc-clone-project-b"), Name: "Project B", Slug: "hc-clone-project-b",
		OwnerID: carol.ID, CreatedBy: carol.ID, Created: time.Now(), Updated: time.Now(),
	}
	require.NoError(t, s.CreateProject(ctx, projectB))
	srv.seedProjectCreatorMembership(ctx, projectB)

	// projectMember has project-member role on projectA only.
	projectMember := createNamedTestUser(t, s, "hc-clone-member", store.UserRoleMember)
	ensureHubMembership(ctx, s, projectMember.ID)
	bindProjectRole(t, projectMember.ID, projectA.ID, store.ProjectRoleMember)

	// projectReader has harness_config.read on projectA (can read source, cannot create).
	projectReader := createNamedTestUser(t, s, "hc-clone-reader", store.UserRoleMember)
	ensureHubMembership(ctx, s, projectReader.ID)
	readOnlyRole, err := s.CreateRoleDefinition(ctx, &store.RoleDefinition{
		Name:        "hc-clone-read-only-test",
		Description: "Read-only harness_config permission for clone authz test",
		ScopeType:   store.RoleScopeProject,
		Permissions: []string{"harness_config.read"},
	})
	require.NoError(t, err)
	_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: readOnlyRole.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      projectReader.ID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          projectA.ID,
		CreatedBy:        "test",
	})
	require.NoError(t, err)

	// dualMember has project-member role on both projectA and projectB.
	dualMember := createNamedTestUser(t, s, "hc-clone-dual", store.UserRoleMember)
	ensureHubMembership(ctx, s, dualMember.ID)
	bindProjectRole(t, dualMember.ID, projectA.ID, store.ProjectRoleMember)
	bindProjectRole(t, dualMember.ID, projectB.ID, store.ProjectRoleMember)

	projSource := createAuthzTestHarnessConfig(t, s, "proj-a-source", store.HarnessConfigScopeProject, projectA.ID, alice.ID)
	globalSource := createAuthzTestHarnessConfig(t, s, "global-source", store.HarnessConfigScopeGlobal, "", alice.ID)
	userSource := createAuthzTestHarnessConfig(t, s, "user-source", store.HarnessConfigScopeUser, alice.ID, alice.ID)
	emptyScopeIDSource := createAuthzTestHarnessConfig(t, s, "empty-scopeid-source", store.HarnessConfigScopeProject, "", alice.ID)

	t.Run("project_member_omits_scope_and_scopeId_defaults_to_source", func(t *testing.T) {
		rec := doRequestAsUser(t, srv, projectMember, http.MethodPost,
			"/api/v1/harness-configs/"+projSource.ID+"/clone",
			CloneTemplateRequest{Name: "member-default-clone"})
		require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())

		var clone store.HarnessConfig
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &clone))
		assert.Equal(t, store.HarnessConfigScopeProject, clone.Scope)
		assert.Equal(t, projectA.ID, clone.ScopeID)

		stored, err := s.GetHarnessConfig(ctx, clone.ID)
		require.NoError(t, err)
		assert.Equal(t, projectA.ID, stored.ScopeID)
	})

	t.Run("project_member_explicit_project_scope_omits_scopeId_defaults_to_source", func(t *testing.T) {
		rec := doRequestAsUser(t, srv, projectMember, http.MethodPost,
			"/api/v1/harness-configs/"+projSource.ID+"/clone",
			CloneTemplateRequest{Name: "member-explicit-scope-clone", Scope: store.HarnessConfigScopeProject})
		require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())

		var clone store.HarnessConfig
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &clone))
		assert.Equal(t, store.HarnessConfigScopeProject, clone.Scope)
		assert.Equal(t, projectA.ID, clone.ScopeID)
	})

	t.Run("project_reader_omits_scopeId_forbidden", func(t *testing.T) {
		rec := doRequestAsUser(t, srv, projectReader, http.MethodPost,
			"/api/v1/harness-configs/"+projSource.ID+"/clone",
			CloneTemplateRequest{Name: "reader-clone-attempt"})
		assert.Equal(t, http.StatusForbidden, rec.Code, "reader can read source but must be forbidden from creating in project; body: %s", rec.Body.String())
		_, err := s.GetHarnessConfigBySlug(ctx, "reader-clone-attempt", store.HarnessConfigScopeProject, projectA.ID)
		assert.ErrorIs(t, err, store.ErrNotFound)
	})

	t.Run("non_member_direct_clone_omits_scopeId_forbidden", func(t *testing.T) {
		// Direct handler call bypasses the route-level read gate to verify
		// handleHarnessConfigClone's own destination-scope authorization
		// against source.ScopeID for a non-member of projectA.
		payload, err := json.Marshal(CloneTemplateRequest{Name: "nonmember-direct-clone"})
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/harness-configs/"+projSource.ID+"/clone", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(contextWithIdentity(req.Context(), NewAuthenticatedUser(carol.ID, carol.Email, carol.DisplayName, carol.Role, "user")))
		rec := httptest.NewRecorder()
		srv.handleHarnessConfigClone(rec, req, projSource)
		assert.Equal(t, http.StatusForbidden, rec.Code, "non-member must be forbidden when cloning into projectA; body: %s", rec.Body.String())
	})

	t.Run("explicit_scopeId_cross_project_unauthorized_forbidden", func(t *testing.T) {
		// projectMember belongs to projectA (can read source), NOT projectB.
		// Explicit scopeId=projectB must be authorized against projectB, not source.ScopeID.
		rec := doRequestAsUser(t, srv, projectMember, http.MethodPost,
			"/api/v1/harness-configs/"+projSource.ID+"/clone",
			CloneTemplateRequest{
				Name:    "cross-proj-denied",
				Scope:   store.HarnessConfigScopeProject,
				ScopeID: projectB.ID,
			})
		assert.Equal(t, http.StatusForbidden, rec.Code, "explicit scopeId must authorize against target project, not source; body: %s", rec.Body.String())
		_, err := s.GetHarnessConfigBySlug(ctx, "cross-proj-denied", store.HarnessConfigScopeProject, projectB.ID)
		assert.ErrorIs(t, err, store.ErrNotFound)
	})

	t.Run("explicit_scopeId_cross_project_authorized_succeeds", func(t *testing.T) {
		// dualMember belongs to both projectA and projectB.
		rec := doRequestAsUser(t, srv, dualMember, http.MethodPost,
			"/api/v1/harness-configs/"+projSource.ID+"/clone",
			CloneTemplateRequest{
				Name:    "cross-proj-allowed",
				Scope:   store.HarnessConfigScopeProject,
				ScopeID: projectB.ID,
			})
		require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())
		var clone store.HarnessConfig
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &clone))
		assert.Equal(t, store.HarnessConfigScopeProject, clone.Scope)
		assert.Equal(t, projectB.ID, clone.ScopeID)
	})

	t.Run("projectId_fallback_takes_precedence_over_source_scopeId", func(t *testing.T) {
		// Authorized for projectB: req.ProjectID wins over source.ScopeID (projectA).
		rec := doRequestAsUser(t, srv, dualMember, http.MethodPost,
			"/api/v1/harness-configs/"+projSource.ID+"/clone",
			CloneTemplateRequest{
				Name:      "projectid-fallback-allowed",
				ProjectID: projectB.ID,
			})
		require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())
		var clone store.HarnessConfig
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &clone))
		assert.Equal(t, projectB.ID, clone.ScopeID)

		// Unauthorized for projectB: req.ProjectID is authorized against projectB, not source.ScopeID.
		deniedRec := doRequestAsUser(t, srv, projectMember, http.MethodPost,
			"/api/v1/harness-configs/"+projSource.ID+"/clone",
			CloneTemplateRequest{
				Name:      "projectid-fallback-denied",
				ProjectID: projectB.ID,
			})
		assert.Equal(t, http.StatusForbidden, deniedRec.Code, "body: %s", deniedRec.Body.String())
	})

	t.Run("scopeId_takes_precedence_over_projectId", func(t *testing.T) {
		rec := doRequestAsUser(t, srv, dualMember, http.MethodPost,
			"/api/v1/harness-configs/"+projSource.ID+"/clone",
			CloneTemplateRequest{
				Name:      "scopeid-beats-projectid",
				ScopeID:   projectA.ID,
				ProjectID: projectB.ID,
			})
		require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())
		var clone store.HarnessConfig
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &clone))
		assert.Equal(t, projectA.ID, clone.ScopeID)
	})

	t.Run("global_scope_clone_from_project_source_does_not_inherit_scopeId", func(t *testing.T) {
		// Member cannot escalate project source to global scope.
		memberRec := doRequestAsUser(t, srv, projectMember, http.MethodPost,
			"/api/v1/harness-configs/"+projSource.ID+"/clone",
			CloneTemplateRequest{
				Name:  "member-to-global",
				Scope: store.HarnessConfigScopeGlobal,
			})
		assert.Equal(t, http.StatusForbidden, memberRec.Code, "body: %s", memberRec.Body.String())

		// Admin cloning project source to global scope must not inherit source.ScopeID.
		adminRec := doRequest(t, srv, http.MethodPost,
			"/api/v1/harness-configs/"+projSource.ID+"/clone",
			CloneTemplateRequest{
				Name:  "admin-to-global",
				Scope: store.HarnessConfigScopeGlobal,
			})
		require.Equal(t, http.StatusCreated, adminRec.Code, "body: %s", adminRec.Body.String())
		var clone store.HarnessConfig
		require.NoError(t, json.Unmarshal(adminRec.Body.Bytes(), &clone))
		assert.Equal(t, store.HarnessConfigScopeGlobal, clone.Scope)
		assert.Empty(t, clone.ScopeID, "global clone must not inherit source project scopeId")
	})

	t.Run("global_source_cloned_to_project_without_scopeId_returns_400", func(t *testing.T) {
		rec := doRequest(t, srv, http.MethodPost,
			"/api/v1/harness-configs/"+globalSource.ID+"/clone",
			CloneTemplateRequest{
				Name:  "global-to-project-missing-id",
				Scope: store.HarnessConfigScopeProject,
			})
		assert.Equal(t, http.StatusBadRequest, rec.Code, "body: %s", rec.Body.String())
		assert.Contains(t, rec.Body.String(), "scopeId")
	})

	t.Run("user_source_cloned_to_project_without_scopeId_returns_400", func(t *testing.T) {
		// Must not inherit userSource.ScopeID (alice.ID) as a project scopeId.
		rec := doRequestAsUser(t, srv, alice, http.MethodPost,
			"/api/v1/harness-configs/"+userSource.ID+"/clone",
			CloneTemplateRequest{
				Name:  "user-to-project-missing-id",
				Scope: store.HarnessConfigScopeProject,
			})
		assert.Equal(t, http.StatusBadRequest, rec.Code, "body: %s", rec.Body.String())
		assert.Contains(t, rec.Body.String(), "scopeId")
	})

	t.Run("empty_source_scopeId_without_request_scopeId_returns_400", func(t *testing.T) {
		rec := doRequest(t, srv, http.MethodPost,
			"/api/v1/harness-configs/"+emptyScopeIDSource.ID+"/clone",
			CloneTemplateRequest{Name: "empty-source-scopeid-clone"})
		assert.Equal(t, http.StatusBadRequest, rec.Code, "body: %s", rec.Body.String())
		assert.Contains(t, rec.Body.String(), "scopeId")
	})
}
