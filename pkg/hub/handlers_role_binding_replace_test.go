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

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func replaceTestSession(userID, email string) UserIdentity {
	return NewAuthenticatedUser(userID, email, email, "member", "session")
}

func doReplaceSessionRequest(t *testing.T, srv *Server, user UserIdentity, method, path string, body interface{}) *httptest.ResponseRecorder {
	t.Helper()
	var bodyBytes []byte
	if body != nil {
		var err error
		bodyBytes, err = json.Marshal(body)
		require.NoError(t, err)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(bodyBytes))
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	ctx := contextWithIdentity(req.Context(), user)
	ctx = contextWithCredentialContext(ctx, CredentialContext{Kind: CredentialKindInteractive})
	req = req.WithContext(ctx)
	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, req)
	return rec
}

func replaceTestSuperAdmin(t *testing.T, s store.Store, name, email string) UserIdentity {
	t.Helper()
	id := tid(name)
	createTestUserWithRole(t, s, id, email, "admin", store.SystemRoleSuperAdmin)
	return NewAuthenticatedUser(id, email, email, "admin", "session")
}

func replaceTestUserWithSystemRole(t *testing.T, s store.Store, name, email, roleName string, perms []string) (UserIdentity, *store.RoleDefinition) {
	t.Helper()
	ctx := context.Background()
	id := tid(name)
	require.NoError(t, s.CreateUser(ctx, &store.User{
		ID:          id,
		Email:       email,
		DisplayName: email,
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
	}))
	now := time.Now().UTC()
	rd, err := s.CreateRoleDefinition(ctx, &store.RoleDefinition{
		ID:          tid("rd-" + roleName),
		Name:        roleName,
		Description: "test role " + roleName,
		ScopeType:   store.RoleScopeSystem,
		Permissions: perms,
		CreatedAt:   now,
		UpdatedAt:   now,
	})
	require.NoError(t, err)
	_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: rd.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      id,
		ScopeType:        store.RoleScopeSystem,
		CreatedBy:        "system",
	})
	require.NoError(t, err)
	return replaceTestSession(id, email), rd
}

func TestAdminRoleBindingReplace_SystemScopeAndInvariants(t *testing.T) {
	ctx := context.Background()

	t.Run("system group hub-member replaced with custom system role atomically with audit and preserved window", func(t *testing.T) {
		srv, s := testServer(t)
		admin := replaceTestSuperAdmin(t, s, "sa-replace-1", "sa-replace-1@test.com")

		hubMemberRD, err := s.GetRoleDefinitionByName(ctx, store.SystemRoleHubMember, store.RoleScopeSystem)
		require.NoError(t, err)

		now := time.Now().UTC()
		customRD, err := s.CreateRoleDefinition(ctx, &store.RoleDefinition{
			ID:          tid("custom-member-rd"),
			Name:        "custom-member",
			Description: "Custom system member role",
			ScopeType:   store.RoleScopeSystem,
			Permissions: []string{"agent.read", "project.read"},
			CreatedAt:   now,
			UpdatedAt:   now,
		})
		require.NoError(t, err)

		grp := &store.Group{
			ID:        tid("grp-hub-members-test"),
			Name:      "Hub Members Test",
			Slug:      "hub-members-test",
			GroupType: store.GroupTypeExplicit,
		}
		require.NoError(t, s.CreateGroup(ctx, grp))

		notBefore := now.Add(-1 * time.Hour).Truncate(time.Second)
		expiresAt := now.Add(24 * time.Hour).Truncate(time.Second)
		existing, err := s.CreateRoleBinding(ctx, &store.RoleBinding{
			RoleDefinitionID: hubMemberRD.ID,
			PrincipalType:    store.RoleBindingPrincipalGroup,
			PrincipalID:      grp.ID,
			ScopeType:        store.RoleScopeSystem,
			ScopeID:          "",
			NotBefore:        &notBefore,
			ExpiresAt:        &expiresAt,
			CreatedBy:        admin.ID(),
		})
		require.NoError(t, err)

		rec := doReplaceSessionRequest(t, srv, admin, http.MethodPost, "/api/v1/admin/role-bindings/replace", map[string]interface{}{
			"existingBindingId":   existing.ID,
			"newRoleDefinitionId": customRD.ID,
			"principalType":       store.RoleBindingPrincipalGroup,
			"principalId":         grp.ID,
			"scopeType":           store.RoleScopeSystem,
			"scopeId":             "",
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		var created store.RoleBinding
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created))
		assert.NotEqual(t, existing.ID, created.ID)
		assert.Equal(t, customRD.ID, created.RoleDefinitionID)
		assert.Equal(t, store.RoleBindingPrincipalGroup, created.PrincipalType)
		assert.Equal(t, grp.ID, created.PrincipalID)
		assert.Equal(t, store.RoleScopeSystem, created.ScopeType)
		assert.Equal(t, "", created.ScopeID)
		require.NotNil(t, created.NotBefore)
		require.NotNil(t, created.ExpiresAt)
		assert.True(t, created.NotBefore.Equal(notBefore))
		assert.True(t, created.ExpiresAt.Equal(expiresAt))

		// Old binding is gone.
		_, err = s.GetRoleBinding(ctx, existing.ID)
		assert.ErrorIs(t, err, store.ErrNotFound)

		// Transactional audit record written.
		audits, _, err := s.ListMutationAudits(ctx, store.MutationAuditFilter{
			MutationType: "role_binding_replace",
			TargetID:     created.ID,
			Limit:        10,
		})
		require.NoError(t, err)
		require.Len(t, audits, 1)
		assert.Equal(t, "role_binding", audits[0].TargetType)
		assert.Equal(t, "allow", audits[0].CanDelegateResult)
		assert.Contains(t, audits[0].BeforeSummary, hubMemberRD.ID)
		assert.Contains(t, audits[0].AfterSummary, customRD.ID)
	})

	t.Run("validation: method not allowed, no-op, identity mismatch, scope mismatch, missing binding oracle", func(t *testing.T) {
		srv, s := testServer(t)
		admin := replaceTestSuperAdmin(t, s, "sa-val-1", "sa-val-1@test.com")
		unauth, _ := replaceTestUserWithSystemRole(t, s, "u-unauth", "u-unauth@test.com", "no-rb-perms", []string{"agent.read"})

		// GET not allowed.
		rec := doReplaceSessionRequest(t, srv, admin, http.MethodGet, "/api/v1/admin/role-bindings/replace", nil)
		assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)

		// Unauthorized caller with missing binding gets 403 (no existence oracle).
		rec = doReplaceSessionRequest(t, srv, unauth, http.MethodPost, "/api/v1/admin/role-bindings/replace", map[string]interface{}{
			"existingBindingId":   tid("does-not-exist"),
			"newRoleDefinitionId": tid("also-missing"),
		})
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())

		// Authorized admin with missing binding gets 404.
		rec = doReplaceSessionRequest(t, srv, admin, http.MethodPost, "/api/v1/admin/role-bindings/replace", map[string]interface{}{
			"existingBindingId":   tid("does-not-exist"),
			"newRoleDefinitionId": tid("also-missing"),
		})
		assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())

		// Setup an existing system binding.
		targetID := tid("target-val-user")
		require.NoError(t, s.CreateUser(ctx, &store.User{
			ID: targetID, Email: "target-val@test.com", DisplayName: "Target", Role: store.UserRoleMember, Status: store.UserStatusActive,
		}))
		hubViewerRD, err := s.GetRoleDefinitionByName(ctx, store.SystemRoleHubViewer, store.RoleScopeSystem)
		require.NoError(t, err)
		hubMemberRD, err := s.GetRoleDefinitionByName(ctx, store.SystemRoleHubMember, store.RoleScopeSystem)
		require.NoError(t, err)
		projMemberRD, err := s.GetRoleDefinitionByName(ctx, store.ProjectRoleMember, store.RoleScopeProject)
		require.NoError(t, err)

		existing, err := s.CreateRoleBinding(ctx, &store.RoleBinding{
			RoleDefinitionID: hubViewerRD.ID,
			PrincipalType:    store.RoleBindingPrincipalUser,
			PrincipalID:      targetID,
			ScopeType:        store.RoleScopeSystem,
			CreatedBy:        admin.ID(),
		})
		require.NoError(t, err)

		// No-op replacement rejected with 400.
		rec = doReplaceSessionRequest(t, srv, admin, http.MethodPost, "/api/v1/admin/role-bindings/replace", map[string]interface{}{
			"existingBindingId":   existing.ID,
			"newRoleDefinitionId": hubViewerRD.ID,
		})
		assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

		// Mismatched principalId rejected with 400.
		rec = doReplaceSessionRequest(t, srv, admin, http.MethodPost, "/api/v1/admin/role-bindings/replace", map[string]interface{}{
			"existingBindingId":   existing.ID,
			"newRoleDefinitionId": hubMemberRD.ID,
			"principalId":         tid("someone-else"),
		})
		assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

		// Scope mismatch (system binding -> project role) rejected with 400.
		rec = doReplaceSessionRequest(t, srv, admin, http.MethodPost, "/api/v1/admin/role-bindings/replace", map[string]interface{}{
			"existingBindingId":   existing.ID,
			"newRoleDefinitionId": projMemberRD.ID,
		})
		assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

		// Super-admin creation restriction -> 403.
		saRD, err := s.GetRoleDefinitionByName(ctx, store.SystemRoleSuperAdmin, store.RoleScopeSystem)
		require.NoError(t, err)
		rec = doReplaceSessionRequest(t, srv, admin, http.MethodPost, "/api/v1/admin/role-bindings/replace", map[string]interface{}{
			"existingBindingId":   existing.ID,
			"newRoleDefinitionId": saRD.ID,
		})
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	})

	t.Run("partial permissions, CanDelegate non-amplification, and UAT refusal at system scope", func(t *testing.T) {
		srv, s := testServer(t)
		admin := replaceTestSuperAdmin(t, s, "sa-authz-1", "sa-authz-1@test.com")
		createOnly, _ := replaceTestUserWithSystemRole(t, s, "u-create-only", "u-create-only@test.com", "rb-create-only", []string{"role_binding.create", "agent.read"})
		deleteOnly, _ := replaceTestUserWithSystemRole(t, s, "u-delete-only", "u-delete-only@test.com", "rb-delete-only", []string{"role_binding.delete", "agent.read"})
		bothLimited, _ := replaceTestUserWithSystemRole(t, s, "u-both-limited", "u-both-limited@test.com", "rb-both-limited", []string{"role_binding.create", "role_binding.delete", "agent.read"})

		now := time.Now().UTC()
		lowRD, err := s.CreateRoleDefinition(ctx, &store.RoleDefinition{
			ID: tid("rd-low-sys"), Name: "low-sys", ScopeType: store.RoleScopeSystem, Permissions: []string{"agent.read"}, CreatedAt: now, UpdatedAt: now,
		})
		require.NoError(t, err)
		highRD, err := s.CreateRoleDefinition(ctx, &store.RoleDefinition{
			ID: tid("rd-high-sys"), Name: "high-sys", ScopeType: store.RoleScopeSystem, Permissions: []string{"agent.read", "secret.read"}, CreatedAt: now, UpdatedAt: now,
		})
		require.NoError(t, err)
		lowRD2, err := s.CreateRoleDefinition(ctx, &store.RoleDefinition{
			ID: tid("rd-low-sys-2"), Name: "low-sys-2", ScopeType: store.RoleScopeSystem, Permissions: []string{"agent.read"}, CreatedAt: now, UpdatedAt: now,
		})
		require.NoError(t, err)

		targetID := tid("target-authz-u")
		require.NoError(t, s.CreateUser(ctx, &store.User{
			ID: targetID, Email: "target-authz@test.com", DisplayName: "Target", Role: store.UserRoleMember, Status: store.UserStatusActive,
		}))
		existing, err := s.CreateRoleBinding(ctx, &store.RoleBinding{
			RoleDefinitionID: lowRD.ID, PrincipalType: store.RoleBindingPrincipalUser, PrincipalID: targetID,
			ScopeType: store.RoleScopeSystem, CreatedBy: admin.ID(),
		})
		require.NoError(t, err)

		// Missing role_binding.delete -> 403.
		rec := doReplaceSessionRequest(t, srv, createOnly, http.MethodPost, "/api/v1/admin/role-bindings/replace", map[string]interface{}{
			"existingBindingId": existing.ID, "newRoleDefinitionId": lowRD2.ID,
		})
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())

		// Missing role_binding.create -> 403.
		rec = doReplaceSessionRequest(t, srv, deleteOnly, http.MethodPost, "/api/v1/admin/role-bindings/replace", map[string]interface{}{
			"existingBindingId": existing.ID, "newRoleDefinitionId": lowRD2.ID,
		})
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())

		// Has both role_binding.create & delete, but lacks secret.read -> CanDelegate refuses 403.
		rec = doReplaceSessionRequest(t, srv, bothLimited, http.MethodPost, "/api/v1/admin/role-bindings/replace", map[string]interface{}{
			"existingBindingId": existing.ID, "newRoleDefinitionId": highRD.ID,
		})
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())

		// Hub-boundary UAT carrying role_binding:create + role_binding:delete -> refused at system scope (403).
		uat := mintHubConfigToken(t, srv, admin.ID(), hubBoundary(), "role_binding:create", "role_binding:delete")
		rec = doRequestWithToken(t, srv, uat, http.MethodPost, "/api/v1/admin/role-bindings/replace", map[string]interface{}{
			"existingBindingId": existing.ID, "newRoleDefinitionId": lowRD2.ID,
		})
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())

		// Original binding is untouched.
		stillThere, err := s.GetRoleBinding(ctx, existing.ID)
		require.NoError(t, err)
		assert.Equal(t, lowRD.ID, stillThere.RoleDefinitionID)
	})

	t.Run("super-admin replacement guards: UAT refused, CanDelegate required, self-lockout, last-admin", func(t *testing.T) {
		srv, s := testServer(t)
		sa1 := replaceTestSuperAdmin(t, s, "sa-guard-1", "sa-guard-1@test.com")

		saRD, err := s.GetRoleDefinitionByName(ctx, store.SystemRoleSuperAdmin, store.RoleScopeSystem)
		require.NoError(t, err)
		hubViewerRD, err := s.GetRoleDefinitionByName(ctx, store.SystemRoleHubViewer, store.RoleScopeSystem)
		require.NoError(t, err)

		// Give hubAdmin role_binding.create/delete PLUS every permission of
		// hub-viewer so new-role CanDelegate on hub-viewer would succeed,
		// isolating the super-admin CanDelegate guard.
		hubAdminPerms := append([]string{"role_binding.create", "role_binding.delete"}, hubViewerRD.Permissions...)
		hubAdmin, _ := replaceTestUserWithSystemRole(t, s, "ha-guard-1", "ha-guard-1@test.com", "hub-admin-lite", hubAdminPerms)

		sa1Bindings, err := s.ListRoleBindingsForPrincipal(ctx, store.RoleBindingPrincipalUser, sa1.ID())
		require.NoError(t, err)
		var sa1Binding *store.RoleBinding
		for _, b := range sa1Bindings {
			if b.RoleDefinitionID == saRD.ID {
				sa1Binding = b
				break
			}
		}
		require.NotNil(t, sa1Binding)

		// UAT attempting to replace a super-admin binding -> 403 session-only denial.
		uat := mintHubConfigToken(t, srv, sa1.ID(), hubBoundary(), "role_binding:create", "role_binding:delete")
		rec := doRequestWithToken(t, srv, uat, http.MethodPost, "/api/v1/admin/role-bindings/replace", map[string]interface{}{
			"existingBindingId": sa1Binding.ID, "newRoleDefinitionId": hubViewerRD.ID,
		})
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "interactive session")

		// Non-super-admin (can delegate hub-viewer, lacks CanDelegate on super-admin) -> 403.
		rec = doReplaceSessionRequest(t, srv, hubAdmin, http.MethodPost, "/api/v1/admin/role-bindings/replace", map[string]interface{}{
			"existingBindingId": sa1Binding.ID, "newRoleDefinitionId": hubViewerRD.ID,
		})
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "insufficient authority to replace super-admin binding")

		// Self-lockout: sa1 replacing own super-admin binding -> 409 self_lockout.
		rec = doReplaceSessionRequest(t, srv, sa1, http.MethodPost, "/api/v1/admin/role-bindings/replace", map[string]interface{}{
			"existingBindingId": sa1Binding.ID, "newRoleDefinitionId": hubViewerRD.ID,
		})
		assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "self_lockout")

		// Last-admin protection: create sa2 active with a super-admin binding, suspend sa1 so sa2 is sole active
		// super-admin, and have sa3 (holding all super-admin permissions via a custom role) try to replace sa2's
		// binding -> 409 last_admin.
		sa2 := replaceTestSuperAdmin(t, s, "sa-guard-2", "sa-guard-2@test.com")
		sa2Bindings, err := s.ListRoleBindingsForPrincipal(ctx, store.RoleBindingPrincipalUser, sa2.ID())
		require.NoError(t, err)
		var sa2Binding *store.RoleBinding
		for _, b := range sa2Bindings {
			if b.RoleDefinitionID == saRD.ID {
				sa2Binding = b
				break
			}
		}
		require.NotNil(t, sa2Binding)

		sa1User, err := s.GetUser(ctx, sa1.ID())
		require.NoError(t, err)
		sa1User.Status = store.UserStatusSuspended
		require.NoError(t, s.UpdateUser(ctx, sa1User))

		// Also suspend any other seeded super-admin (such as DevUser) so sa2 is truly the sole active super-admin.
		sysBindings, err := s.ListRoleBindingsForScope(ctx, store.RoleScopeSystem, "")
		require.NoError(t, err)
		for _, b := range sysBindings {
			if b.RoleDefinitionID == saRD.ID && b.PrincipalType == store.RoleBindingPrincipalUser && b.PrincipalID != sa2.ID() && b.PrincipalID != sa1.ID() {
				if u, uErr := s.GetUser(ctx, b.PrincipalID); uErr == nil && u.Status == store.UserStatusActive {
					u.Status = store.UserStatusSuspended
					require.NoError(t, s.UpdateUser(ctx, u))
				}
			}
		}

		sa3, _ := replaceTestUserWithSystemRole(t, s, "sa-guard-3", "sa-guard-3@test.com", "custom-all-perms", saRD.Permissions)
		rec = doReplaceSessionRequest(t, srv, sa3, http.MethodPost, "/api/v1/admin/role-bindings/replace", map[string]interface{}{
			"existingBindingId": sa2Binding.ID, "newRoleDefinitionId": hubViewerRD.ID,
		})
		assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "last_admin")

		// Re-activate sa1: now sa1 can replace sa2's super-admin binding (2 active super-admins -> 1 left).
		sa1User.Status = store.UserStatusActive
		require.NoError(t, s.UpdateUser(ctx, sa1User))
		rec = doReplaceSessionRequest(t, srv, sa1, http.MethodPost, "/api/v1/admin/role-bindings/replace", map[string]interface{}{
			"existingBindingId": sa2Binding.ID, "newRoleDefinitionId": hubViewerRD.ID,
		})
		assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	})

	t.Run("constraint-admin lockout (CONSTRAINT_ADMIN_LOCKOUT) blocks downgrade", func(t *testing.T) {
		srv, s := testServer(t)
		admin := replaceTestSuperAdmin(t, s, "sa-lockout-1", "sa-lockout-1@test.com")

		now := time.Now().UTC()
		proj := &store.Project{ID: tid("proj-lockout-1"), Name: "Lockout Proj", Slug: "lockout-proj"}
		require.NoError(t, s.CreateProject(ctx, proj))

		caAdminRD, err := s.CreateRoleDefinition(ctx, &store.RoleDefinition{
			ID: tid("rd-proj-ca-admin"), Name: "proj-ca-admin", ScopeType: store.RoleScopeProject,
			Permissions: []string{"project.read", PermissionConstraintAdmin}, CreatedAt: now, UpdatedAt: now,
		})
		require.NoError(t, err)
		caViewerRD, err := s.CreateRoleDefinition(ctx, &store.RoleDefinition{
			ID: tid("rd-proj-ca-viewer"), Name: "proj-ca-viewer", ScopeType: store.RoleScopeProject,
			Permissions: []string{"project.read"}, CreatedAt: now, UpdatedAt: now,
		})
		require.NoError(t, err)

		holderID := tid("u-ca-holder")
		require.NoError(t, s.CreateUser(ctx, &store.User{
			ID: holderID, Email: "ca-holder@test.com", DisplayName: "CA Holder", Role: store.UserRoleMember, Status: store.UserStatusActive,
		}))
		caBinding, err := s.CreateRoleBinding(ctx, &store.RoleBinding{
			RoleDefinitionID: caAdminRD.ID, PrincipalType: store.RoleBindingPrincipalUser, PrincipalID: holderID,
			ScopeType: store.RoleScopeProject, ScopeID: proj.ID, CreatedBy: admin.ID(),
		})
		require.NoError(t, err)

		_, err = s.CreateAccessConstraint(ctx, &store.AccessConstraint{
			ID:                 tid("ac-lockout-1"),
			Name:               "Test Boundary",
			SubjectKind:        store.ConstraintSubjectAllPrincipals,
			ScopeType:          store.RoleScopeProject,
			ScopeID:            proj.ID,
			MaximumPermissions: []string{"project.read"},
			CreatedBy:          admin.ID(),
			CreatedAt:          now,
			UpdatedAt:          now,
		})
		require.NoError(t, err)

		// Replacing the sole project constraint-admin binding with a non-admin role -> 409 CONSTRAINT_ADMIN_LOCKOUT.
		rec := doReplaceSessionRequest(t, srv, admin, http.MethodPost, "/api/v1/admin/role-bindings/replace", map[string]interface{}{
			"existingBindingId": caBinding.ID, "newRoleDefinitionId": caViewerRD.ID,
		})
		assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), ErrCodeConstraintAdminLockout)

		// Old binding remains intact.
		_, err = s.GetRoleBinding(ctx, caBinding.ID)
		require.NoError(t, err)
	})

	t.Run("invited user built-in hub role refusal (409)", func(t *testing.T) {
		srv, s := testServer(t)
		admin := replaceTestSuperAdmin(t, s, "sa-inv-1", "sa-inv-1@test.com")

		now := time.Now().UTC()
		customRD, err := s.CreateRoleDefinition(ctx, &store.RoleDefinition{
			ID: tid("rd-custom-inv"), Name: "custom-inv", ScopeType: store.RoleScopeSystem,
			Permissions: []string{"agent.read"}, CreatedAt: now, UpdatedAt: now,
		})
		require.NoError(t, err)
		hubMemberRD, err := s.GetRoleDefinitionByName(ctx, store.SystemRoleHubMember, store.RoleScopeSystem)
		require.NoError(t, err)

		invitedID := tid("u-invited-replace")
		require.NoError(t, s.CreateUser(ctx, &store.User{
			ID: invitedID, Email: "invited-replace@test.com", DisplayName: "Invited", Role: store.UserRoleMember, Status: store.UserStatusInvited,
		}))
		existing, err := s.CreateRoleBinding(ctx, &store.RoleBinding{
			RoleDefinitionID: customRD.ID, PrincipalType: store.RoleBindingPrincipalUser, PrincipalID: invitedID,
			ScopeType: store.RoleScopeSystem, CreatedBy: admin.ID(),
		})
		require.NoError(t, err)

		rec := doReplaceSessionRequest(t, srv, admin, http.MethodPost, "/api/v1/admin/role-bindings/replace", map[string]interface{}{
			"existingBindingId": existing.ID, "newRoleDefinitionId": hubMemberRD.ID,
		})
		assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	})

	t.Run("custom project role replacement enqueues membership-loss checks and refuses mixed built-in/custom", func(t *testing.T) {
		srv, s := testServer(t)
		// Keep membership-loss checks pending so we can assert them deterministically.
		srv.membershipService.onMembershipLoss = nil
		admin := replaceTestSuperAdmin(t, s, "sa-cproj-1", "sa-cproj-1@test.com")
		now := time.Now().UTC()

		proj := &store.Project{ID: tid("proj-custom-rep"), Name: "Custom Rep Proj", Slug: "custom-rep-proj"}
		require.NoError(t, s.CreateProject(ctx, proj))

		c1, err := s.CreateRoleDefinition(ctx, &store.RoleDefinition{
			ID: tid("rd-cproj-1"), Name: "cproj-1", ScopeType: store.RoleScopeProject, Permissions: []string{"project.read"}, CreatedAt: now, UpdatedAt: now,
		})
		require.NoError(t, err)
		c2, err := s.CreateRoleDefinition(ctx, &store.RoleDefinition{
			ID: tid("rd-cproj-2"), Name: "cproj-2", ScopeType: store.RoleScopeProject, Permissions: []string{"project.read", "agent.read"}, CreatedAt: now, UpdatedAt: now,
		})
		require.NoError(t, err)
		projMemberRD, err := s.GetRoleDefinitionByName(ctx, store.ProjectRoleMember, store.RoleScopeProject)
		require.NoError(t, err)

		targetID := tid("u-cproj-target")
		require.NoError(t, s.CreateUser(ctx, &store.User{
			ID: targetID, Email: "cproj-target@test.com", DisplayName: "Target", Role: store.UserRoleMember, Status: store.UserStatusActive,
		}))

		customBinding, err := s.CreateRoleBinding(ctx, &store.RoleBinding{
			RoleDefinitionID: c1.ID, PrincipalType: store.RoleBindingPrincipalUser, PrincipalID: targetID,
			ScopeType: store.RoleScopeProject, ScopeID: proj.ID, CreatedBy: admin.ID(),
		})
		require.NoError(t, err)

		// Mixed custom -> built-in refused with 400.
		rec := doReplaceSessionRequest(t, srv, admin, http.MethodPost, "/api/v1/admin/role-bindings/replace", map[string]interface{}{
			"existingBindingId": customBinding.ID, "newRoleDefinitionId": projMemberRD.ID,
		})
		assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

		// Custom -> custom for user principal succeeds and enqueues MembershipLossCheck.
		rec = doReplaceSessionRequest(t, srv, admin, http.MethodPost, "/api/v1/admin/role-bindings/replace", map[string]interface{}{
			"existingBindingId": customBinding.ID, "newRoleDefinitionId": c2.ID,
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		requireCheck(t, s, targetID, store.MembershipLossTriggerMemberRoleChange)

		// Custom -> custom for group principal enqueues MembershipLossCheck for group member.
		grpMemberID := tid("u-cproj-grp-member")
		require.NoError(t, s.CreateUser(ctx, &store.User{
			ID: grpMemberID, Email: "cproj-grp-member@test.com", DisplayName: "Grp Member", Role: store.UserRoleMember, Status: store.UserStatusActive,
		}))
		grp := &store.Group{ID: tid("grp-cproj-rep"), Name: "Custom Proj Grp", Slug: "custom-proj-grp", GroupType: store.GroupTypeExplicit}
		require.NoError(t, s.CreateGroup(ctx, grp))
		require.NoError(t, s.AddGroupMember(ctx, &store.GroupMember{
			GroupID: grp.ID, MemberType: store.GroupMemberTypeUser, MemberID: grpMemberID, Role: store.GroupMemberRoleMember,
		}))
		grpCustomBinding, err := s.CreateRoleBinding(ctx, &store.RoleBinding{
			RoleDefinitionID: c1.ID, PrincipalType: store.RoleBindingPrincipalGroup, PrincipalID: grp.ID,
			ScopeType: store.RoleScopeProject, ScopeID: proj.ID, CreatedBy: admin.ID(),
		})
		require.NoError(t, err)
		rec = doReplaceSessionRequest(t, srv, admin, http.MethodPost, "/api/v1/admin/role-bindings/replace", map[string]interface{}{
			"existingBindingId": grpCustomBinding.ID, "newRoleDefinitionId": c2.ID,
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		requireCheck(t, s, grpMemberID, store.MembershipLossTriggerMemberRoleChange)

		// Mixed built-in -> custom refused with 400.
		builtInBinding, err := s.CreateRoleBinding(ctx, &store.RoleBinding{
			RoleDefinitionID: projMemberRD.ID, PrincipalType: store.RoleBindingPrincipalUser, PrincipalID: targetID,
			ScopeType: store.RoleScopeProject, ScopeID: proj.ID, CreatedBy: admin.ID(),
		})
		require.NoError(t, err)
		rec = doReplaceSessionRequest(t, srv, admin, http.MethodPost, "/api/v1/admin/role-bindings/replace", map[string]interface{}{
			"existingBindingId": builtInBinding.ID, "newRoleDefinitionId": c1.ID,
		})
		assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	})

	t.Run("hub-members group system binding refuses direct create/replace/delete with 409 managed_by_default_user_role", func(t *testing.T) {
		srv, s := testServer(t)
		admin := replaceTestSuperAdmin(t, s, "sa-hm-cat-1", "sa-hm-cat-1@test.com")
		now := time.Now().UTC()

		hubMembersGrp, err := s.GetGroupBySlug(ctx, "hub-members")
		require.NoError(t, err)
		bindings, err := s.ListRoleBindingsForPrincipal(ctx, store.RoleBindingPrincipalGroup, hubMembersGrp.ID)
		require.NoError(t, err)
		require.Len(t, bindings, 1)
		existing := bindings[0]

		safeRD, err := s.CreateRoleDefinition(ctx, &store.RoleDefinition{
			ID: tid("rd-hm-safe"), Name: "hm-safe-custom", ScopeType: store.RoleScopeSystem,
			Permissions: []string{"agent.read", "project.read", "skill.read", "template.list"}, CreatedAt: now, UpdatedAt: now,
		})
		require.NoError(t, err)

		// Replace on hub-members system binding -> 409 managed_by_default_user_role.
		rec := doReplaceSessionRequest(t, srv, admin, http.MethodPost, "/api/v1/admin/role-bindings/replace", map[string]interface{}{
			"existingBindingId": existing.ID, "newRoleDefinitionId": safeRD.ID,
		})
		assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), ErrCodeManagedByDefaultUserRole)
		assert.Contains(t, rec.Body.String(), "/admin/server-config")

		// Create on hub-members at system scope -> 409 managed_by_default_user_role.
		rec = doReplaceSessionRequest(t, srv, admin, http.MethodPost, "/api/v1/admin/role-bindings", map[string]interface{}{
			"roleDefinitionId": safeRD.ID,
			"principalType":    store.RoleBindingPrincipalGroup,
			"principalId":      hubMembersGrp.ID,
			"scopeType":        store.RoleScopeSystem,
		})
		assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), ErrCodeManagedByDefaultUserRole)

		// Delete on hub-members system binding -> 409 managed_by_default_user_role.
		rec = doReplaceSessionRequest(t, srv, admin, http.MethodDelete, "/api/v1/admin/role-bindings/"+existing.ID, nil)
		assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), ErrCodeManagedByDefaultUserRole)

		// Existing binding remains intact and is marked managedBy=default_user_role in GET list.
		_, err = s.GetRoleBinding(ctx, existing.ID)
		require.NoError(t, err)

		rec = doReplaceSessionRequest(t, srv, admin, http.MethodGet, "/api/v1/admin/role-bindings", nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var listResp listRoleBindingsResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &listResp))
		foundManaged := false
		for _, item := range listResp.Items {
			if item.ID == existing.ID {
				assert.Equal(t, "default_user_role", item.ManagedBy)
				foundManaged = true
			}
		}
		assert.True(t, foundManaged, "expected hub-members system binding in GET /api/v1/admin/role-bindings")
	})

	t.Run("partial validity window override preserves unspecified bound and validates resolved window", func(t *testing.T) {
		srv, s := testServer(t)
		admin := replaceTestSuperAdmin(t, s, "sa-win-1", "sa-win-1@test.com")
		now := time.Now().UTC().Truncate(time.Second)

		r1, err := s.CreateRoleDefinition(ctx, &store.RoleDefinition{
			ID: tid("rd-win-1"), Name: "win-1", ScopeType: store.RoleScopeSystem, Permissions: []string{"agent.read"}, CreatedAt: now, UpdatedAt: now,
		})
		require.NoError(t, err)
		r2, err := s.CreateRoleDefinition(ctx, &store.RoleDefinition{
			ID: tid("rd-win-2"), Name: "win-2", ScopeType: store.RoleScopeSystem, Permissions: []string{"project.read"}, CreatedAt: now, UpdatedAt: now,
		})
		require.NoError(t, err)

		targetID := tid("u-win-target")
		require.NoError(t, s.CreateUser(ctx, &store.User{
			ID: targetID, Email: "win-target@test.com", DisplayName: "Win Target", Role: store.UserRoleMember, Status: store.UserStatusActive,
		}))

		origNotBefore := now.Add(1 * time.Hour)
		origExpiresAt := now.Add(24 * time.Hour)
		b1, err := s.CreateRoleBinding(ctx, &store.RoleBinding{
			RoleDefinitionID: r1.ID, PrincipalType: store.RoleBindingPrincipalUser, PrincipalID: targetID,
			ScopeType: store.RoleScopeSystem, NotBefore: &origNotBefore, ExpiresAt: &origExpiresAt, CreatedBy: admin.ID(),
		})
		require.NoError(t, err)

		// Providing only notBefore >= existing.ExpiresAt must be rejected (400).
		badNotBefore := now.Add(48 * time.Hour)
		rec := doReplaceSessionRequest(t, srv, admin, http.MethodPost, "/api/v1/admin/role-bindings/replace", map[string]interface{}{
			"existingBindingId": b1.ID, "newRoleDefinitionId": r2.ID, "notBefore": badNotBefore,
		})
		assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

		// Providing only notBefore preserves existing.ExpiresAt (never clears it).
		newNotBefore := now.Add(2 * time.Hour)
		rec = doReplaceSessionRequest(t, srv, admin, http.MethodPost, "/api/v1/admin/role-bindings/replace", map[string]interface{}{
			"existingBindingId": b1.ID, "newRoleDefinitionId": r2.ID, "notBefore": newNotBefore,
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var b2 store.RoleBinding
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &b2))
		require.NotNil(t, b2.NotBefore)
		require.NotNil(t, b2.ExpiresAt)
		assert.True(t, b2.NotBefore.Equal(newNotBefore))
		assert.True(t, b2.ExpiresAt.Equal(origExpiresAt))

		// Providing only expiresAt preserves existing.NotBefore (never clears it).
		newExpiresAt := now.Add(48 * time.Hour)
		rec = doReplaceSessionRequest(t, srv, admin, http.MethodPost, "/api/v1/admin/role-bindings/replace", map[string]interface{}{
			"existingBindingId": b2.ID, "newRoleDefinitionId": r1.ID, "expiresAt": newExpiresAt,
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var b3 store.RoleBinding
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &b3))
		require.NotNil(t, b3.NotBefore)
		require.NotNil(t, b3.ExpiresAt)
		assert.True(t, b3.NotBefore.Equal(newNotBefore))
		assert.True(t, b3.ExpiresAt.Equal(newExpiresAt))
	})
}

func TestAdminRoleBindingReplace_ProjectBuiltIn(t *testing.T) {
	ctx := context.Background()
	srv, s := testServer(t)

	proj := &store.Project{ID: tid("proj-builtin-rep"), Name: "BuiltIn Rep", Slug: "builtin-rep"}
	require.NoError(t, s.CreateProject(ctx, proj))
	otherProj := &store.Project{ID: tid("proj-builtin-other"), Name: "Other Proj", Slug: "other-proj"}
	require.NoError(t, s.CreateProject(ctx, otherProj))

	ownerRD, err := s.GetRoleDefinitionByName(ctx, store.ProjectRoleOwner, store.RoleScopeProject)
	require.NoError(t, err)
	adminRD, err := s.GetRoleDefinitionByName(ctx, store.ProjectRoleAdmin, store.RoleScopeProject)
	require.NoError(t, err)
	memberRD, err := s.GetRoleDefinitionByName(ctx, store.ProjectRoleMember, store.RoleScopeProject)
	require.NoError(t, err)

	// Project owner with NO hub-level role_binding.* permissions.
	ownerID := tid("u-proj-owner-rep")
	require.NoError(t, s.CreateUser(ctx, &store.User{
		ID: ownerID, Email: "owner-rep@test.com", DisplayName: "Owner", Role: store.UserRoleMember, Status: store.UserStatusActive,
	}))
	ownerBinding, err := s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: ownerRD.ID, PrincipalType: store.RoleBindingPrincipalUser, PrincipalID: ownerID,
		ScopeType: store.RoleScopeProject, ScopeID: proj.ID, CreatedBy: "system",
	})
	require.NoError(t, err)
	ownerSession := replaceTestSession(ownerID, "owner-rep@test.com")

	// Target member in the project.
	memberID := tid("u-proj-member-rep")
	require.NoError(t, s.CreateUser(ctx, &store.User{
		ID: memberID, Email: "member-rep@test.com", DisplayName: "Member", Role: store.UserRoleMember, Status: store.UserStatusActive,
	}))
	memberBinding, err := s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: memberRD.ID, PrincipalType: store.RoleBindingPrincipalUser, PrincipalID: memberID,
		ScopeType: store.RoleScopeProject, ScopeID: proj.ID, CreatedBy: ownerID,
	})
	require.NoError(t, err)

	// 1. Project owner replaces member -> admin (D4 delete-before-create succeeds!).
	rec := doReplaceSessionRequest(t, srv, ownerSession, http.MethodPost, "/api/v1/admin/role-bindings/replace", map[string]interface{}{
		"existingBindingId":   memberBinding.ID,
		"newRoleDefinitionId": adminRD.ID,
		"principalType":       store.RoleBindingPrincipalUser,
		"principalId":         memberID,
		"scopeType":           store.RoleScopeProject,
		"scopeId":             proj.ID,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var promoted store.RoleBinding
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &promoted))
	assert.Equal(t, adminRD.ID, promoted.RoleDefinitionID)
	_, err = s.GetRoleBinding(ctx, memberBinding.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)

	// 2. Last-owner guard: owner cannot demote sole active project-owner -> 409 last_owner.
	rec = doReplaceSessionRequest(t, srv, ownerSession, http.MethodPost, "/api/v1/admin/role-bindings/replace", map[string]interface{}{
		"existingBindingId":   ownerBinding.ID,
		"newRoleDefinitionId": memberRD.ID,
	})
	assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "last_owner")

	// 3. Direct-user-only project-owner: group member cannot be promoted to project-owner -> 400.
	grp := &store.Group{ID: tid("grp-proj-rep"), Name: "Proj Grp", Slug: "proj-grp-rep", GroupType: store.GroupTypeExplicit}
	require.NoError(t, s.CreateGroup(ctx, grp))
	grpBinding, err := s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: memberRD.ID, PrincipalType: store.RoleBindingPrincipalGroup, PrincipalID: grp.ID,
		ScopeType: store.RoleScopeProject, ScopeID: proj.ID, CreatedBy: ownerID,
	})
	require.NoError(t, err)
	rec = doReplaceSessionRequest(t, srv, ownerSession, http.MethodPost, "/api/v1/admin/role-bindings/replace", map[string]interface{}{
		"existingBindingId":   grpBinding.ID,
		"newRoleDefinitionId": ownerRD.ID,
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

	// 4. Project-boundary UAT without project:manage -> 403.
	noManageUAT := mintHubConfigToken(t, srv, ownerID, projectBoundary(proj.ID), "project:read")
	rec = doRequestWithToken(t, srv, noManageUAT, http.MethodPost, "/api/v1/admin/role-bindings/replace", map[string]interface{}{
		"existingBindingId":   promoted.ID,
		"newRoleDefinitionId": memberRD.ID,
	})
	assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())

	// 5. Project-boundary UAT on another project -> 403.
	_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: ownerRD.ID, PrincipalType: store.RoleBindingPrincipalUser, PrincipalID: ownerID,
		ScopeType: store.RoleScopeProject, ScopeID: otherProj.ID, CreatedBy: "system",
	})
	require.NoError(t, err)
	wrongProjUAT := mintHubConfigToken(t, srv, ownerID, projectBoundary(otherProj.ID), "project:manage")
	rec = doRequestWithToken(t, srv, wrongProjUAT, http.MethodPost, "/api/v1/admin/role-bindings/replace", map[string]interface{}{
		"existingBindingId":   promoted.ID,
		"newRoleDefinitionId": memberRD.ID,
	})
	assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())

	// 6. Project-boundary UAT with project:manage demotes admin -> member -> 200 OK.
	manageUAT := mintHubConfigToken(t, srv, ownerID, projectBoundary(proj.ID), "project:manage")
	rec = doRequestWithToken(t, srv, manageUAT, http.MethodPost, "/api/v1/admin/role-bindings/replace", map[string]interface{}{
		"existingBindingId":   promoted.ID,
		"newRoleDefinitionId": memberRD.ID,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var demoted store.RoleBinding
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &demoted))
	assert.Equal(t, memberRD.ID, demoted.RoleDefinitionID)

	// 7. Hub super-admin session (no project role) can replace via hub override -> 200 OK.
	hubAdmin := replaceTestSuperAdmin(t, s, "sa-proj-override", "sa-proj-override@test.com")
	rec = doReplaceSessionRequest(t, srv, hubAdmin, http.MethodPost, "/api/v1/admin/role-bindings/replace", map[string]interface{}{
		"existingBindingId":   demoted.ID,
		"newRoleDefinitionId": adminRD.ID,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
}
