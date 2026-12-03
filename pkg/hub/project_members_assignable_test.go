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
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// =============================================================================
// GET …/members/assignable-roles and MembershipCapabilities.canManageCustomRoles
// (ptone/scion#2529 P2).
// =============================================================================

func assignableRolesPath(projectID string) string {
	return "/api/v1/projects/" + projectID + "/members/assignable-roles"
}

func getAssignableRoles(t *testing.T, f *mmrFixture, actor *store.User) map[string]AssignableProjectRole {
	t.Helper()
	rec := doRequestAsUser(t, f.srv, actor, http.MethodGet, assignableRolesPath(f.projectID), nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var body listAssignableRolesResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	byID := make(map[string]AssignableProjectRole, len(body.Items))
	for _, it := range body.Items {
		byID[it.ID] = it
	}
	require.Len(t, byID, len(body.Items), "no role is listed twice")
	return byID
}

// asgJSONNormalize round-trips v through JSON so maps built with different
// Go types compare equal when their JSON is equal.
func asgJSONNormalize(t *testing.T, v interface{}) interface{} {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	var out interface{}
	require.NoError(t, json.Unmarshal(b, &out))
	return out
}

func TestAssignableRoles_Owner(t *testing.T) {
	f := setupMMRFixture(t)
	roles := getAssignableRoles(t, f, f.owner)

	for _, rd := range []*store.RoleDefinition{f.ownerRD, f.adminRD, f.memberRD} {
		r, ok := roles[rd.ID]
		require.True(t, ok, "built-in %s listed", rd.Name)
		assert.Equal(t, roleKindBuiltIn, r.RoleKind)
		assert.True(t, r.Grantable, "owner can grant built-in %s: %+v", rd.Name, r)
		assert.Empty(t, r.Reason)
		assert.Empty(t, r.DenialCode)
	}

	within := roles[f.withinCeiling.ID]
	assert.Equal(t, roleKindCustom, within.RoleKind)
	assert.True(t, within.Grantable, "within-ceiling custom role grantable for owner: %+v", within)

	beyond := roles[f.beyondCeiling.ID]
	assert.False(t, beyond.Grantable)
	assert.Equal(t, ErrCodeTargetRoleProtected, beyond.DenialCode)
	assert.Contains(t, beyond.Reason, "agent.attach", "beyond-ceiling reason names the missing permission")
	assert.Equal(t, f.beyondCeiling.ID, beyond.Details["roleDefinitionId"])

	rb := roles[f.roleBindingCustom.ID]
	assert.False(t, rb.Grantable, "a role_binding.*-bearing custom role is never grantable")
	assert.Equal(t, ErrCodeRoleAssignmentForbidden, rb.DenialCode)
	assert.Contains(t, rb.Reason, "role_binding.")
	assert.Equal(t, f.roleBindingCustom.ID, rb.Details["roleDefinitionId"])
}

func TestAssignableRoles_Admin(t *testing.T) {
	f := setupMMRFixture(t)
	roles := getAssignableRoles(t, f, f.admin)

	assert.True(t, roles[f.memberRD.ID].Grantable, "admin can grant member: %+v", roles[f.memberRD.ID])
	for _, rd := range []*store.RoleDefinition{f.ownerRD, f.adminRD} {
		r := roles[rd.ID]
		assert.False(t, r.Grantable, "admin cannot grant %s", rd.Name)
		assert.Equal(t, ErrCodeTargetRoleProtected, r.DenialCode)
		assert.NotEmpty(t, r.Reason)
	}

	// Custom roles are refused on authority, and the refusal is keyed on
	// details.requiredPermission, not on reason text.
	for _, rd := range []*store.RoleDefinition{f.withinCeiling, f.beyondCeiling} {
		r := roles[rd.ID]
		assert.False(t, r.Grantable, "admin cannot grant custom %s", rd.Name)
		assert.Equal(t, ErrCodeRoleAssignmentForbidden, r.DenialCode)
		assert.Equal(t, PermRoleBindingCreate, r.Details["requiredPermission"])
		assert.NotEmpty(t, r.Reason)
	}
	// The structural role_binding.* refusal precedes authority, as on the PUT.
	rb := roles[f.roleBindingCustom.ID]
	assert.False(t, rb.Grantable)
	assert.Contains(t, rb.Reason, "role_binding.")
	assert.Nil(t, rb.Details["requiredPermission"])
}

func TestAssignableRoles_AdminWithHubRoleBindingStillRefusedCustom(t *testing.T) {
	f := setupMMRFixture(t)
	mmrSeedHubAdmin(t, f.store, f.admin.ID)
	roles := getAssignableRoles(t, f, f.admin)
	r := roles[f.withinCeiling.ID]
	assert.False(t, r.Grantable, "the hub fallback applies only to actors with no project role")
	assert.Equal(t, PermRoleBindingCreate, r.Details["requiredPermission"])
}

func TestAssignableRoles_MemberWithoutManageForbidden(t *testing.T) {
	f := setupMMRFixture(t)
	rec := doRequestAsUser(t, f.srv, f.member, http.MethodGet, assignableRolesPath(f.projectID), nil)
	assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
}

func TestAssignableRoles_MethodNotAllowed(t *testing.T) {
	f := setupMMRFixture(t)
	rec := doRequestAsUser(t, f.srv, f.owner, http.MethodPost, assignableRolesPath(f.projectID), map[string]string{})
	assert.Equal(t, http.StatusMethodNotAllowed, rec.Code, rec.Body.String())
}

func TestAssignableRoles_SystemRolesNeverListedAndOrdered(t *testing.T) {
	f := setupMMRFixture(t)
	ctx := context.Background()
	rec := doRequestAsUser(t, f.srv, f.owner, http.MethodGet, assignableRolesPath(f.projectID), nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var body listAssignableRolesResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))

	all, err := f.store.ListRoleDefinitions(ctx)
	require.NoError(t, err)
	projectRoles := 0
	for _, rd := range all {
		if rd.ScopeType == store.RoleScopeProject && rd.ConfersProjectMembership() {
			projectRoles++
		}
	}
	require.Len(t, body.Items, projectRoles, "every project-scoped role that confers membership is listed")
	for _, it := range body.Items {
		rd, err := f.store.GetRoleDefinition(ctx, it.ID)
		require.NoError(t, err)
		assert.Equal(t, store.RoleScopeProject, rd.ScopeType, "system role %s must not be listed", rd.Name)
	}

	// Built-ins first, in tier order (project-viewer last, ptone/scion#5519);
	// then custom roles by name.
	require.GreaterOrEqual(t, len(body.Items), 4)
	assert.Equal(t, store.ProjectRoleOwner, body.Items[0].Name)
	assert.Equal(t, store.ProjectRoleAdmin, body.Items[1].Name)
	assert.Equal(t, store.ProjectRoleMember, body.Items[2].Name)
	assert.Equal(t, store.ProjectRoleViewer, body.Items[3].Name)
	assert.Equal(t, roleKindBuiltIn, body.Items[3].RoleKind)
	for i := 5; i < len(body.Items); i++ {
		assert.Equal(t, roleKindCustom, body.Items[i].RoleKind)
		assert.LessOrEqual(t, body.Items[i-1].Name, body.Items[i].Name)
	}
}

func TestAssignableRoles_IsReadOnly(t *testing.T) {
	f := setupMMRFixture(t)
	ctx := context.Background()
	before, err := f.store.ListRoleBindingsForScope(ctx, store.RoleScopeProject, f.projectID)
	require.NoError(t, err)
	auditBefore := len(mmrAuditRows(t, f.store, f.projectID))

	getAssignableRoles(t, f, f.owner)
	getAssignableRoles(t, f, f.admin)

	after, err := f.store.ListRoleBindingsForScope(ctx, store.RoleScopeProject, f.projectID)
	require.NoError(t, err)
	assert.Len(t, after, len(before))
	assert.Len(t, mmrAuditRows(t, f.store, f.projectID), auditBefore)
}

// TestAssignableRoles_HubAdminWithNoProjectRole: a plain hub admin (system
// hub-admin, no project role) does not hold project.manage, so the endpoint
// refuses it at the gate, as it refuses every project.manage-gated members
// endpoint. Its authority as computed by the service (the hub override)
// grants custom roles within its own ceiling and refuses roles beyond it.
func TestAssignableRoles_HubAdminWithNoProjectRole(t *testing.T) {
	f := setupMMRFixture(t)
	ctx := context.Background()
	hubAdmin := grpUser(t, f.store, t.Name()+"-hubadmin", "Hub Admin")
	mmrSeedHubAdmin(t, f.store, hubAdmin.ID)

	rec := doRequestAsUser(t, f.srv, hubAdmin, http.MethodGet, assignableRolesPath(f.projectID), nil)
	assert.Equal(t, http.StatusForbidden, rec.Code, "hub-admin lacks project.manage: %s", rec.Body.String())

	readOnly, err := f.store.CreateRoleDefinition(ctx, &store.RoleDefinition{
		Name: "asg-readonly-" + tid(t.Name())[:8], ScopeType: store.RoleScopeProject, Permissions: []string{"project.read"},
	})
	require.NoError(t, err)

	svcCtx := mmrServiceCtx(hubAdmin.ID, hubAdmin.Email)
	items, err := f.srv.membershipService.AssignableRoles(svcCtx, mmrServiceIdentity(hubAdmin.ID, hubAdmin.Email), f.projectID)
	require.NoError(t, err)
	byID := map[string]AssignableProjectRole{}
	for _, it := range items {
		byID[it.ID] = it
	}
	assert.True(t, byID[readOnly.ID].Grantable, "within the hub admin's own ceiling: %+v", byID[readOnly.ID])
	assert.False(t, byID[f.withinCeiling.ID].Grantable, "member permissions are beyond the hub admin's ceiling")
	assert.Equal(t, ErrCodeTargetRoleProtected, byID[f.withinCeiling.ID].DenialCode)
	assert.False(t, byID[f.memberRD.ID].Grantable, "the hub-admin ceiling does not cover built-in project roles")
	assert.Equal(t, ErrCodeTargetRoleProtected, byID[f.memberRD.ID].DenialCode)
	assert.False(t, byID[f.roleBindingCustom.ID].Grantable)
}

// TestAssignableRoles_HubOverrideOverHTTP: the hub fallback reached over
// HTTP by an actor with no built-in project role.
func TestAssignableRoles_HubOverrideOverHTTP(t *testing.T) {
	f := setupMMRFixture(t)
	actor, manager := asgHubOverrideActor(t, f)
	roles := getAssignableRoles(t, f, actor)
	assert.True(t, roles[manager.ID].Grantable, "hub override grants a custom role within the actor's ceiling: %+v", roles[manager.ID])
	assert.False(t, roles[f.roleBindingCustom.ID].Grantable)
}

func TestAssignableRoles_CredentialGateRefusesEverything(t *testing.T) {
	f := setupMMRFixture(t)
	// A context with the owner's identity but no credential kind: the PUT's
	// credential gate refuses it, so nothing is grantable.
	identity := mmrServiceIdentity(f.owner.ID, f.owner.Email)
	ctx := contextWithIdentity(context.Background(), identity)
	items, err := f.srv.membershipService.AssignableRoles(ctx, identity, f.projectID)
	require.NoError(t, err)
	require.NotEmpty(t, items)
	for _, it := range items {
		assert.False(t, it.Grantable, "%s", it.Name)
		assert.Equal(t, ErrCodeMembershipCredentialInsufficient, it.DenialCode)
	}
}

// -----------------------------------------------------------------------------
// Capabilities
// -----------------------------------------------------------------------------

func TestCapabilities_CanManageCustomRoles(t *testing.T) {
	f := setupMMRFixture(t)
	ctx := context.Background()
	svc := f.srv.membershipService

	assert.True(t, svc.ComputeCapabilities(ctx, f.owner.ID, f.projectID).CanManageCustomRoles, "direct owner")
	assert.False(t, svc.ComputeCapabilities(ctx, f.admin.ID, f.projectID).CanManageCustomRoles, "project admin")
	assert.False(t, svc.ComputeCapabilities(ctx, f.member.ID, f.projectID).CanManageCustomRoles, "project member")

	// A project admin who also holds hub role_binding.* is still refused:
	// the hub fallback applies only to actors with no project role.
	mmrSeedHubAdmin(t, f.store, f.admin.ID)
	assert.False(t, svc.ComputeCapabilities(ctx, f.admin.ID, f.projectID).CanManageCustomRoles, "project admin with hub role_binding.*")

	// Plain hub-admin (no project role, no project.manage) cannot reach any
	// members mutation endpoint, so CanManageCustomRoles is false.
	hubAdmin := grpUser(t, f.store, t.Name()+"-hubadmin", "Hub Admin")
	mmrSeedHubAdmin(t, f.store, hubAdmin.ID)
	hubAdminCtx := contextWithIdentity(ctx, mmrServiceIdentity(hubAdmin.ID, hubAdmin.Email))
	assert.False(t, svc.ComputeCapabilities(hubAdminCtx, hubAdmin.ID, f.projectID).CanManageCustomRoles, "plain hub admin without project.manage")

	// The no-project-role hub fallback with project.manage.
	hubOverride, _ := asgHubOverrideActor(t, f)
	hubOverrideCtx := contextWithIdentity(ctx, mmrServiceIdentity(hubOverride.ID, hubOverride.Email))
	assert.True(t, svc.ComputeCapabilities(hubOverrideCtx, hubOverride.ID, f.projectID).CanManageCustomRoles, "hub admin with project.manage and no project role")

	// A user with neither.
	nobody := grpUser(t, f.store, t.Name()+"-nobody", "Nobody")
	assert.False(t, svc.ComputeCapabilities(ctx, nobody.ID, f.projectID).CanManageCustomRoles)
}

func TestCapabilities_HubRoleBindingOverride(t *testing.T) {
	f := setupMMRFixture(t)
	ctx := context.Background()

	getCapsHTTP := func(t *testing.T, actor *store.User, query string) *MembershipCapabilities {
		t.Helper()
		rec := doRequestAsUser(t, f.srv, actor, http.MethodGet, "/api/v1/projects/"+f.projectID+"/members"+query, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var resp listProjectMembersResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		require.NotNil(t, resp.Capabilities)
		return resp.Capabilities
	}

	assertAllFalse := func(t *testing.T, caps *MembershipCapabilities) {
		t.Helper()
		assert.False(t, caps.CanManageMembers)
		assert.False(t, caps.CanManageAdmins)
		assert.False(t, caps.CanManageOwners)
		assert.False(t, caps.CanAddMembers)
		assert.False(t, caps.CanEditMembers)
		assert.False(t, caps.CanRemoveMembers)
		assert.False(t, caps.CanManageCustomRoles)
		assert.False(t, caps.CanRemoveCustomRoles)
		assert.False(t, caps.CanTransfer)
		assert.Empty(t, caps.Actions)
	}

	grantProjectManage := func(t *testing.T, principalType, principalID string) *store.RoleDefinition {
		t.Helper()
		key := t.Name() + "-" + principalType + "-" + principalID
		rd, err := f.store.CreateRoleDefinition(ctx, &store.RoleDefinition{
			Name:        "caps-proj-mgr-" + tid(key)[:8],
			ScopeType:   store.RoleScopeProject,
			Permissions: []string{"project.read", "project.manage"},
		})
		require.NoError(t, err)
		_, err = f.store.CreateRoleBinding(ctx, &store.RoleBinding{
			ID:               tid("rb-proj-mgr-" + key),
			PrincipalType:    principalType,
			PrincipalID:      principalID,
			RoleDefinitionID: rd.ID,
			ScopeType:        store.RoleScopeProject,
			ScopeID:          f.projectID,
			CreatedBy:        "test",
		})
		require.NoError(t, err)
		return rd
	}

	grantSystemPerms := func(t *testing.T, principalType, principalID string, expiresAt *time.Time, perms ...string) string {
		t.Helper()
		key := t.Name() + "-" + principalType + "-" + principalID
		rd, err := f.store.CreateRoleDefinition(ctx, &store.RoleDefinition{
			ID:          tid("rd-sys-caps-" + key),
			Name:        "caps-sys-" + tid(key)[:8],
			ScopeType:   store.RoleScopeSystem,
			Permissions: perms,
		})
		require.NoError(t, err)
		rbID := tid("rb-sys-caps-" + key)
		_, err = f.store.CreateRoleBinding(ctx, &store.RoleBinding{
			ID:               rbID,
			PrincipalType:    principalType,
			PrincipalID:      principalID,
			RoleDefinitionID: rd.ID,
			ScopeType:        store.RoleScopeSystem,
			ExpiresAt:        expiresAt,
			CreatedBy:        "test",
		})
		require.NoError(t, err)
		return rbID
	}

	newSuperAdmin := func(t *testing.T, suffix string) *store.User {
		t.Helper()
		id := tid(t.Name() + "-" + suffix)
		createTestUserWithRole(t, f.store, id, id+"@test.com", "admin", store.SystemRoleSuperAdmin)
		ensureHubMembership(ctx, f.store, id)
		u, err := f.store.GetUser(ctx, id)
		require.NoError(t, err)
		return u
	}

	t.Run("plain hub-admin without project.manage gets all caps false matching HTTP 403s", func(t *testing.T) {
		hubAdmin := grpUser(t, f.store, t.Name()+"-hubadmin", "Hub Admin")
		mmrSeedHubAdmin(t, f.store, hubAdmin.ID)
		fresh := grpUser(t, f.store, t.Name()+"-fresh", "Fresh")

		assertAllFalse(t, getCapsHTTP(t, hubAdmin, ""))
		assertAllFalse(t, getCapsHTTP(t, hubAdmin, "?groupBy=principal"))

		// Every mutation endpoint and assignable-roles refuses plain hub-admin at project.manage.
		rec := doRequestAsUser(t, f.srv, hubAdmin, http.MethodGet, assignableRolesPath(f.projectID), nil)
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())

		rec = doRequestAsUser(t, f.srv, hubAdmin, http.MethodPut, mmrPrincipalPath(f.projectID, "user", fresh.ID),
			map[string]interface{}{"roleDefinitionIds": []string{f.memberRD.ID}})
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())

		rec = doRequestAsUser(t, f.srv, hubAdmin, http.MethodPut, mmrPrincipalPath(f.projectID, "user", f.member.ID),
			map[string]interface{}{"roleDefinitionIds": []string{f.adminRD.ID}})
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())

		rec = doRequestAsUser(t, f.srv, hubAdmin, http.MethodDelete, mmrPrincipalPath(f.projectID, "user", f.member.ID), nil)
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())

		rec = doRequestAsUser(t, f.srv, hubAdmin, http.MethodPost, "/api/v1/projects/"+f.projectID+"/transfer-ownership",
			map[string]string{"newOwnerId": f.admin.ID})
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	})

	t.Run("super-admin non-member gets full manage caps except transfer and HTTP mutations succeed", func(t *testing.T) {
		super := newSuperAdmin(t, "super")
		fresh := grpUser(t, f.store, t.Name()+"-fresh", "Fresh")

		caps := getCapsHTTP(t, super, "")
		assert.True(t, caps.CanManageMembers)
		assert.True(t, caps.CanManageAdmins)
		assert.True(t, caps.CanManageOwners)
		assert.True(t, caps.CanAddMembers)
		assert.True(t, caps.CanEditMembers)
		assert.True(t, caps.CanRemoveMembers)
		assert.True(t, caps.CanManageCustomRoles)
		assert.True(t, caps.CanRemoveCustomRoles)
		assert.False(t, caps.CanTransfer, "TransferOwnership requires direct project owner")
		assert.Equal(t, []string{"manage_members", "manage_admins", "manage_owners"}, caps.Actions)

		// Assignable-roles, add, edit, remove succeed over HTTP; transfer is refused.
		rec := doRequestAsUser(t, f.srv, super, http.MethodGet, assignableRolesPath(f.projectID), nil)
		assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		rec = doRequestAsUser(t, f.srv, super, http.MethodPut, mmrPrincipalPath(f.projectID, "user", fresh.ID),
			map[string]interface{}{"roleDefinitionIds": []string{f.memberRD.ID}})
		assert.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

		rec = doRequestAsUser(t, f.srv, super, http.MethodPut, mmrPrincipalPath(f.projectID, "user", fresh.ID),
			map[string]interface{}{"roleDefinitionIds": []string{f.adminRD.ID}})
		assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		rec = doRequestAsUser(t, f.srv, super, http.MethodDelete, mmrPrincipalPath(f.projectID, "user", fresh.ID), nil)
		assert.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())

		rec = doRequestAsUser(t, f.srv, super, http.MethodPost, "/api/v1/projects/"+f.projectID+"/transfer-ownership",
			map[string]string{"newOwnerId": f.admin.ID})
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	})

	t.Run("hub-admin with project.manage gets full manage caps except transfer", func(t *testing.T) {
		hubOverride, managerRD := asgHubOverrideActor(t, f)
		fresh := grpUser(t, f.store, t.Name()+"-fresh", "Fresh")

		caps := getCapsHTTP(t, hubOverride, "")
		assert.True(t, caps.CanManageMembers)
		assert.True(t, caps.CanManageAdmins)
		assert.True(t, caps.CanManageOwners)
		assert.True(t, caps.CanAddMembers)
		assert.True(t, caps.CanEditMembers)
		assert.True(t, caps.CanRemoveMembers)
		assert.True(t, caps.CanManageCustomRoles)
		assert.True(t, caps.CanRemoveCustomRoles)
		assert.False(t, caps.CanTransfer)
		assert.Equal(t, []string{"manage_members", "manage_admins", "manage_owners"}, caps.Actions)

		// Add within ceiling succeeds, remove succeeds, transfer is refused.
		rec := doRequestAsUser(t, f.srv, hubOverride, http.MethodGet, assignableRolesPath(f.projectID), nil)
		assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		rec = doRequestAsUser(t, f.srv, hubOverride, http.MethodPut, mmrPrincipalPath(f.projectID, "user", fresh.ID),
			map[string]interface{}{"roleDefinitionIds": []string{managerRD.ID}})
		assert.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

		rec = doRequestAsUser(t, f.srv, hubOverride, http.MethodDelete, mmrPrincipalPath(f.projectID, "user", fresh.ID), nil)
		assert.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())

		rec = doRequestAsUser(t, f.srv, hubOverride, http.MethodPost, "/api/v1/projects/"+f.projectID+"/transfer-ownership",
			map[string]string{"newOwnerId": f.admin.ID})
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	})

	t.Run("role_binding.create only with project.manage allows add only and refuses edit/remove/transfer", func(t *testing.T) {
		createOnly := grpUser(t, f.store, t.Name()+"-createonly", "Create Only")
		mgrRD := grantProjectManage(t, store.RoleBindingPrincipalUser, createOnly.ID)
		grantSystemPerms(t, store.RoleBindingPrincipalUser, createOnly.ID, nil, PermRoleBindingCreate)

		target := grpUser(t, f.store, t.Name()+"-target", "Target")
		existing := grpUser(t, f.store, t.Name()+"-existing", "Existing")
		grpBind(t, f.store, store.RoleBindingPrincipalUser, existing.ID, f.memberRD.ID, f.projectID)

		caps := getCapsHTTP(t, createOnly, "")
		assert.True(t, caps.CanManageMembers)
		assert.True(t, caps.CanManageAdmins)
		assert.True(t, caps.CanManageOwners)
		assert.True(t, caps.CanAddMembers)
		assert.False(t, caps.CanEditMembers, "built-in role change needs delete as well as create")
		assert.False(t, caps.CanRemoveMembers, "remove needs role_binding.delete")
		assert.True(t, caps.CanManageCustomRoles)
		assert.False(t, caps.CanRemoveCustomRoles)
		assert.False(t, caps.CanTransfer)

		// Offered actions succeed over HTTP.
		rec := doRequestAsUser(t, f.srv, createOnly, http.MethodGet, assignableRolesPath(f.projectID), nil)
		assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		rec = doRequestAsUser(t, f.srv, createOnly, http.MethodPut, mmrPrincipalPath(f.projectID, "user", target.ID),
			map[string]interface{}{"roleDefinitionIds": []string{mgrRD.ID}})
		assert.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

		// Hidden actions are refused over HTTP.
		rec = doRequestAsUser(t, f.srv, createOnly, http.MethodPut, mmrPrincipalPath(f.projectID, "user", existing.ID),
			map[string]interface{}{"roleDefinitionIds": []string{f.adminRD.ID}})
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())

		rec = doRequestAsUser(t, f.srv, createOnly, http.MethodDelete, mmrPrincipalPath(f.projectID, "user", existing.ID), nil)
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())

		rec = doRequestAsUser(t, f.srv, createOnly, http.MethodPost, "/api/v1/projects/"+f.projectID+"/transfer-ownership",
			map[string]string{"newOwnerId": f.admin.ID})
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	})

	t.Run("role_binding.delete only with project.manage allows remove only and refuses add/edit/transfer", func(t *testing.T) {
		delOnly := grpUser(t, f.store, t.Name()+"-delonly", "Delete Only")
		mgrRD := grantProjectManage(t, store.RoleBindingPrincipalUser, delOnly.ID)
		grantSystemPerms(t, store.RoleBindingPrincipalUser, delOnly.ID, nil, PermRoleBindingDelete)

		fresh := grpUser(t, f.store, t.Name()+"-fresh", "Fresh")
		existing := grpUser(t, f.store, t.Name()+"-existing", "Existing")
		grpBind(t, f.store, store.RoleBindingPrincipalUser, existing.ID, f.memberRD.ID, f.projectID)
		grpBind(t, f.store, store.RoleBindingPrincipalUser, existing.ID, f.withinCeiling.ID, f.projectID)

		caps := getCapsHTTP(t, delOnly, "")
		assert.True(t, caps.CanManageMembers)
		assert.True(t, caps.CanManageAdmins)
		assert.True(t, caps.CanManageOwners)
		assert.False(t, caps.CanAddMembers)
		assert.False(t, caps.CanEditMembers)
		assert.True(t, caps.CanRemoveMembers)
		assert.False(t, caps.CanManageCustomRoles)
		assert.True(t, caps.CanRemoveCustomRoles, "delete-only hub override can remove members holding custom roles")
		assert.False(t, caps.CanTransfer)

		// Hidden actions are refused over HTTP.
		rec := doRequestAsUser(t, f.srv, delOnly, http.MethodPut, mmrPrincipalPath(f.projectID, "user", fresh.ID),
			map[string]interface{}{"roleDefinitionIds": []string{mgrRD.ID}})
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())

		rec = doRequestAsUser(t, f.srv, delOnly, http.MethodPut, mmrPrincipalPath(f.projectID, "user", existing.ID),
			map[string]interface{}{"roleDefinitionIds": []string{f.adminRD.ID}})
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())

		rec = doRequestAsUser(t, f.srv, delOnly, http.MethodPost, "/api/v1/projects/"+f.projectID+"/transfer-ownership",
			map[string]string{"newOwnerId": f.admin.ID})
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())

		// Offered action (remove, even with custom role) succeeds over HTTP.
		rec = doRequestAsUser(t, f.srv, delOnly, http.MethodDelete, mmrPrincipalPath(f.projectID, "user", existing.ID), nil)
		assert.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
	})

	t.Run("role_binding.create and delete with project.manage allows add, edit and remove but not transfer", func(t *testing.T) {
		both := grpUser(t, f.store, t.Name()+"-both", "Create And Delete")
		mgrRD := grantProjectManage(t, store.RoleBindingPrincipalUser, both.ID)
		grantSystemPerms(t, store.RoleBindingPrincipalUser, both.ID, nil, PermRoleBindingCreate, PermRoleBindingDelete)

		secondCustom, err := f.store.CreateRoleDefinition(ctx, &store.RoleDefinition{
			Name:        "caps-custom-b-" + tid(t.Name())[:8],
			ScopeType:   store.RoleScopeProject,
			Permissions: []string{"project.read"},
		})
		require.NoError(t, err)
		target := grpUser(t, f.store, t.Name()+"-target", "Target")

		caps := getCapsHTTP(t, both, "")
		assert.True(t, caps.CanManageMembers)
		assert.True(t, caps.CanManageAdmins)
		assert.True(t, caps.CanManageOwners)
		assert.True(t, caps.CanAddMembers)
		assert.True(t, caps.CanEditMembers)
		assert.True(t, caps.CanRemoveMembers)
		assert.True(t, caps.CanManageCustomRoles)
		assert.True(t, caps.CanRemoveCustomRoles)
		assert.False(t, caps.CanTransfer)

		rec := doRequestAsUser(t, f.srv, both, http.MethodPut, mmrPrincipalPath(f.projectID, "user", target.ID),
			map[string]interface{}{"roleDefinitionIds": []string{mgrRD.ID}})
		assert.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

		rec = doRequestAsUser(t, f.srv, both, http.MethodPut, mmrPrincipalPath(f.projectID, "user", target.ID),
			map[string]interface{}{"roleDefinitionIds": []string{secondCustom.ID}})
		assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		rec = doRequestAsUser(t, f.srv, both, http.MethodDelete, mmrPrincipalPath(f.projectID, "user", target.ID), nil)
		assert.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())

		rec = doRequestAsUser(t, f.srv, both, http.MethodPost, "/api/v1/projects/"+f.projectID+"/transfer-ownership",
			map[string]string{"newOwnerId": f.admin.ID})
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	})

	t.Run("project.manage without role_binding.* gives all caps false", func(t *testing.T) {
		mgrOnly := grpUser(t, f.store, t.Name()+"-mgronly", "Manage Only")
		grantProjectManage(t, store.RoleBindingPrincipalUser, mgrOnly.ID)

		assertAllFalse(t, getCapsHTTP(t, mgrOnly, ""))
	})

	t.Run("project-role actors keep F2 invariant unchanged", func(t *testing.T) {
		// Direct project owner gets all capabilities including CanTransfer.
		ownerCaps := getCapsHTTP(t, f.owner, "")
		assert.True(t, ownerCaps.CanManageMembers)
		assert.True(t, ownerCaps.CanManageAdmins)
		assert.True(t, ownerCaps.CanManageOwners)
		assert.True(t, ownerCaps.CanAddMembers)
		assert.True(t, ownerCaps.CanEditMembers)
		assert.True(t, ownerCaps.CanRemoveMembers)
		assert.True(t, ownerCaps.CanManageCustomRoles)
		assert.True(t, ownerCaps.CanRemoveCustomRoles)
		assert.True(t, ownerCaps.CanTransfer)

		// Project admin with hub-admin stays admin-level (F2).
		projAdmin := grpUser(t, f.store, t.Name()+"-projadmin", "Project Admin")
		grpBind(t, f.store, store.RoleBindingPrincipalUser, projAdmin.ID, f.adminRD.ID, f.projectID)
		mmrSeedHubAdmin(t, f.store, projAdmin.ID)

		adminCaps := getCapsHTTP(t, projAdmin, "")
		assert.True(t, adminCaps.CanManageMembers)
		assert.False(t, adminCaps.CanManageAdmins)
		assert.False(t, adminCaps.CanManageOwners)
		assert.True(t, adminCaps.CanAddMembers)
		assert.True(t, adminCaps.CanEditMembers)
		assert.True(t, adminCaps.CanRemoveMembers)
		assert.False(t, adminCaps.CanManageCustomRoles)
		assert.False(t, adminCaps.CanRemoveCustomRoles)
		assert.False(t, adminCaps.CanTransfer)
		assert.Equal(t, []string{"manage_members"}, adminCaps.Actions)

		// Project member with hub-admin stays read-only (F2).
		projMember := grpUser(t, f.store, t.Name()+"-projmember", "Project Member")
		grpBind(t, f.store, store.RoleBindingPrincipalUser, projMember.ID, f.memberRD.ID, f.projectID)
		mmrSeedHubAdmin(t, f.store, projMember.ID)

		assertAllFalse(t, getCapsHTTP(t, projMember, ""))
	})

	t.Run("user access token does not receive hub override over HTTP", func(t *testing.T) {
		super := newSuperAdmin(t, "uat-super")
		fresh := grpUser(t, f.store, t.Name()+"-fresh", "Fresh")

		key, _, err := f.srv.uatService.CreateTokenWithParams(rs4MintContext(super.ID), CreateTokenParams{
			UserID:   super.ID,
			Name:     "caps-uat",
			Boundary: hubBoundary(),
			Scopes:   []string{"project:read", "project:manage"},
		})
		require.NoError(t, err)

		rec := doRequestWithUAT(t, f.srv, key, http.MethodGet, "/api/v1/projects/"+f.projectID+"/members", nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var resp listProjectMembersResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		require.NotNil(t, resp.Capabilities)
		assertAllFalse(t, resp.Capabilities)

		rec = doRequestWithUAT(t, f.srv, key, http.MethodPut, mmrPrincipalPath(f.projectID, "user", fresh.ID),
			map[string]interface{}{"roleDefinitionIds": []string{f.memberRD.ID}})
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())

		rec = doRequestWithUAT(t, f.srv, key, http.MethodDelete, mmrPrincipalPath(f.projectID, "user", f.member.ID), nil)
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	})

	t.Run("group-derived system binding with project.manage grants hub override over HTTP", func(t *testing.T) {
		grpUserActor := grpUser(t, f.store, t.Name()+"-grpactor", "Group Actor")
		g := &store.Group{
			ID:        tid("grp-hub-override"),
			Name:      "Hub Override Group " + tid("g")[:6],
			Slug:      "hub-override-" + tid("s")[:6],
			GroupType: store.GroupTypeExplicit,
		}
		require.NoError(t, f.store.CreateGroup(ctx, g))
		require.NoError(t, f.store.AddGroupMember(ctx, &store.GroupMember{
			GroupID:    g.ID,
			MemberType: store.GroupMemberTypeUser,
			MemberID:   grpUserActor.ID,
			Role:       store.GroupMemberRoleMember,
		}))
		grantProjectManage(t, store.RoleBindingPrincipalGroup, g.ID)
		grantSystemPerms(t, store.RoleBindingPrincipalGroup, g.ID, nil, PermRoleBindingCreate, PermRoleBindingDelete)

		removable := grpUser(t, f.store, t.Name()+"-removable", "Removable")
		grpBind(t, f.store, store.RoleBindingPrincipalUser, removable.ID, f.memberRD.ID, f.projectID)

		caps := getCapsHTTP(t, grpUserActor, "")
		assert.True(t, caps.CanManageMembers)
		assert.True(t, caps.CanManageAdmins)
		assert.True(t, caps.CanManageOwners)
		assert.True(t, caps.CanAddMembers)
		assert.True(t, caps.CanEditMembers)
		assert.True(t, caps.CanRemoveMembers)
		assert.True(t, caps.CanManageCustomRoles)
		assert.True(t, caps.CanRemoveCustomRoles)
		assert.False(t, caps.CanTransfer)

		rec := doRequestAsUser(t, f.srv, grpUserActor, http.MethodDelete, mmrPrincipalPath(f.projectID, "user", removable.ID), nil)
		assert.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
	})

	t.Run("expired and revoked system bindings give all caps false over HTTP", func(t *testing.T) {
		// Expired binding.
		expiredActor := grpUser(t, f.store, t.Name()+"-expired", "Expired Actor")
		grantProjectManage(t, store.RoleBindingPrincipalUser, expiredActor.ID)
		past := time.Now().Add(-time.Hour)
		grantSystemPerms(t, store.RoleBindingPrincipalUser, expiredActor.ID, &past, PermRoleBindingCreate, PermRoleBindingDelete)

		assertAllFalse(t, getCapsHTTP(t, expiredActor, ""))
		rec := doRequestAsUser(t, f.srv, expiredActor, http.MethodDelete, mmrPrincipalPath(f.projectID, "user", f.member.ID), nil)
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())

		// Revoked (deleted) binding.
		revokedActor := grpUser(t, f.store, t.Name()+"-revoked", "Revoked Actor")
		grantProjectManage(t, store.RoleBindingPrincipalUser, revokedActor.ID)
		rbID := grantSystemPerms(t, store.RoleBindingPrincipalUser, revokedActor.ID, nil, PermRoleBindingCreate, PermRoleBindingDelete)

		assert.True(t, getCapsHTTP(t, revokedActor, "").CanRemoveMembers, "active before revocation")
		require.NoError(t, f.store.DeleteRoleBinding(ctx, rbID))
		assertAllFalse(t, getCapsHTTP(t, revokedActor, ""))
		rec = doRequestAsUser(t, f.srv, revokedActor, http.MethodDelete, mmrPrincipalPath(f.projectID, "user", f.member.ID), nil)
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	})

	t.Run("store error on effective role lookup fails closed instead of triggering hub override", func(t *testing.T) {
		hubOverride, _ := asgHubOverrideActor(t, f)

		fault := &storeFaultSwitch{}
		fault.Arm()
		faultStore := &hubstorefakes.HookStore{
			Store: f.store,
			Fault: fault,
			OnListRoleBindingsForPrincipal: func(context.Context, string, string) ([]*store.RoleBinding, error) {
				return nil, errors.New("injected role binding lookup failure")
			},
		}
		faultSvc := NewProjectMembershipService(faultStore, f.srv.authzService, slog.Default())
		idCtx := contextWithIdentity(ctx, mmrServiceIdentity(hubOverride.ID, hubOverride.Email))
		assertAllFalse(t, faultSvc.ComputeCapabilities(idCtx, hubOverride.ID, f.projectID))
	})

	t.Run("last owner is still protected for super-admin hub override over HTTP", func(t *testing.T) {
		super := newSuperAdmin(t, "lastowner-super")
		secondOwner := grpUser(t, f.store, t.Name()+"-owner2", "Second Owner")

		caps := getCapsHTTP(t, super, "")
		assert.True(t, caps.CanManageOwners)
		assert.True(t, caps.CanRemoveMembers)

		// Removing the sole owner is refused with 409 last_owner.
		rec := doRequestAsUser(t, f.srv, super, http.MethodDelete, mmrPrincipalPath(f.projectID, "user", f.owner.ID), nil)
		assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())

		// Adding a second owner succeeds, after which removing the second owner succeeds.
		rec = doRequestAsUser(t, f.srv, super, http.MethodPut, mmrPrincipalPath(f.projectID, "user", secondOwner.ID),
			map[string]interface{}{"roleDefinitionIds": []string{f.ownerRD.ID}})
		assert.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

		rec = doRequestAsUser(t, f.srv, super, http.MethodDelete, mmrPrincipalPath(f.projectID, "user", secondOwner.ID), nil)
		assert.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
	})
}

func TestCapabilities_CanManageCustomRolesOnFlatList(t *testing.T) {
	f := setupMMRFixture(t)
	for _, tc := range []struct {
		actor *store.User
		want  bool
	}{{f.owner, true}, {f.admin, false}} {
		rec := doRequestAsUser(t, f.srv, tc.actor, http.MethodGet, "/api/v1/projects/"+f.projectID+"/members", nil)
		require.Equal(t, http.StatusOK, rec.Code)
		var raw struct {
			Capabilities map[string]interface{} `json:"_capabilities"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &raw))
		assert.Equal(t, tc.want, raw.Capabilities["canManageCustomRoles"], "actor %s", tc.actor.ID)
	}
}

// -----------------------------------------------------------------------------
// Consistency: assignable-roles agrees with the PUT.
// -----------------------------------------------------------------------------

// TestAssignableRoles_ConsistentWithPut: for every fixture role and actor,
// a role reported grantable=true is accepted by a P1 PUT by the same actor
// creating it on a fresh user, and a role reported grantable=false is
// refused by that PUT with the reported denial code, writing nothing.
func TestAssignableRoles_ConsistentWithPut(t *testing.T) {
	f := setupMMRFixture(t)
	hubOverride, manager := asgHubOverrideActor(t, f)
	// No built-in project role and no hub authority: passes the
	// project.manage gate through a custom role only.
	customManager, customManagerRole := asgManagerActor(t, f, "custommanager", false)

	actors := []struct {
		name string
		user *store.User
	}{
		{"owner", f.owner},
		{"admin", f.admin},
		{"hub-override", hubOverride},
		{"custom-manager", customManager},
	}
	fixtureRoles := []*store.RoleDefinition{
		f.ownerRD, f.adminRD, f.memberRD,
		f.withinCeiling, f.beyondCeiling, f.roleBindingCustom, manager, customManagerRole,
	}

	sawGrantable, sawRefused := false, false
	for _, a := range actors {
		roles := getAssignableRoles(t, f, a.user)
		for _, rd := range fixtureRoles {
			t.Run(a.name+"/"+rd.Name, func(t *testing.T) {
				r, ok := roles[rd.ID]
				require.True(t, ok, "role %s listed", rd.Name)

				target := grpUser(t, f.store, t.Name()+"-target", "Target")
				rec := putMemberRoles(t, f.srv, a.user, f.projectID, "user", target.ID, []string{rd.ID}, &[]string{})
				bindings := mmrBindingsFor(t, f.store, "user", target.ID, f.projectID)

				if r.Grantable {
					sawGrantable = true
					assert.Equal(t, http.StatusCreated, rec.Code, "grantable=true must be accepted by the PUT: %s", rec.Body.String())
					require.Len(t, bindings, 1)
					assert.Equal(t, rd.ID, bindings[0].RoleDefinitionID)
					return
				}
				sawRefused = true
				assert.GreaterOrEqual(t, rec.Code, 400, "grantable=false must be refused by the PUT: %s", rec.Body.String())
				assert.Less(t, rec.Code, 500)
				var errBody ErrorResponse
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errBody))
				assert.Equal(t, r.DenialCode, errBody.Error.Code, "same denial code as the PUT (reason %q vs %q)", r.Reason, errBody.Error.Message)
				assert.Equal(t, r.Reason, errBody.Error.Message, "same reason as the PUT")
				assert.Equal(t, asgJSONNormalize(t, r.Details), asgJSONNormalize(t, errBody.Error.Details), "same details as the PUT")
				assert.Empty(t, bindings, "a refused PUT writes nothing")
			})
		}
	}
	assert.True(t, sawGrantable, "fixture exercises grantable roles")
	assert.True(t, sawRefused, "fixture exercises refused roles")
}

// TestInviteBatchPreflight_ConsistentWithPut: for every fixture actor and
// role, the batch invite preflight refuses a role exactly when a members
// PUT by the same actor creating it on a fresh invited user is refused,
// with the same denial code and details; when the preflight passes, the
// PUT is accepted. Beside TestAssignableRoles_ConsistentWithPut so drift
// between the batch and the PUT fails in one place.
func TestInviteBatchPreflight_ConsistentWithPut(t *testing.T) {
	f := setupMMRFixture(t)
	hubOverride, manager := asgHubOverrideActor(t, f)
	customManager, customManagerRole := asgManagerActor(t, f, "custommanager", false)

	actors := []struct {
		name string
		user *store.User
	}{
		{"owner", f.owner},
		{"admin", f.admin},
		{"hub-override", hubOverride},
		{"custom-manager", customManager},
	}
	fixtureRoles := []*store.RoleDefinition{
		f.ownerRD, f.adminRD, f.memberRD,
		f.withinCeiling, f.beyondCeiling, f.roleBindingCustom, manager, customManagerRole,
	}

	sawPass, sawRefused := false, false
	for _, a := range actors {
		// The context carries an interactive credential, as a request does.
		ctx := mmrServiceCtx(a.user.ID, a.user.Email)
		actor := mmrServiceIdentity(a.user.ID, a.user.Email)
		for _, rd := range fixtureRoles {
			t.Run(a.name+"/"+rd.Name, func(t *testing.T) {
				refusals, err := f.srv.inviteBatchPreflight(ctx, actor,
					[]inviteBatchProject{{ProjectID: f.projectID, RoleDefinitionIDs: []string{rd.ID}}})
				require.NoError(t, err)
				require.LessOrEqual(t, len(refusals), 1)

				target := newInvitedUser(t, f.store, tid(t.Name()+"-invited"), tid(t.Name()+"-invited")+"@example.com")
				rec := putMemberRoles(t, f.srv, a.user, f.projectID, "user", target.Email, []string{rd.ID}, &[]string{})
				bindings := mmrBindingsFor(t, f.store, "user", target.ID, f.projectID)

				if len(refusals) == 0 {
					sawPass = true
					assert.Equal(t, http.StatusCreated, rec.Code, "a preflight pass must match an accepted PUT: %s", rec.Body.String())
					require.Len(t, bindings, 1)
					assert.Equal(t, rd.ID, bindings[0].RoleDefinitionID)
					return
				}
				sawRefused = true
				r := refusals[0]
				assert.Equal(t, inviteBatchReasonRoleNotGrantable, r.Reason, "every fixture role is a listed project role")
				assert.GreaterOrEqual(t, rec.Code, 400, "a preflight refusal must match a refused PUT: %s", rec.Body.String())
				assert.Less(t, rec.Code, 500)
				var errBody ErrorResponse
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errBody))
				assert.Equal(t, r.DenialCode, errBody.Error.Code, "same denial code as the PUT")
				assert.Equal(t, asgJSONNormalize(t, r.Details), asgJSONNormalize(t, errBody.Error.Details), "same details as the PUT")
				assert.Empty(t, bindings, "a refused PUT writes nothing")
			})
		}
	}
	assert.True(t, sawPass, "fixture exercises passing roles")
	assert.True(t, sawRefused, "fixture exercises refused roles")
}

// TestAssignableRoles_CustomManagerWithNoProjectRole: an actor with no
// built-in project role and no hub role_binding.* authority, who passes the
// project.manage gate through a custom role, is refused every role. The
// structural role_binding.* refusal comes first, as on the PUT; every other
// role is refused because the actor has no project role.
func TestAssignableRoles_CustomManagerWithNoProjectRole(t *testing.T) {
	f := setupMMRFixture(t)
	actor, managerRole := asgManagerActor(t, f, "custommanager", false)
	roles := getAssignableRoles(t, f, actor)

	for _, rd := range []*store.RoleDefinition{f.ownerRD, f.adminRD, f.memberRD, f.withinCeiling, f.beyondCeiling, managerRole} {
		r := roles[rd.ID]
		assert.False(t, r.Grantable, "%s", rd.Name)
		assert.Equal(t, ErrCodeRoleAssignmentForbidden, r.DenialCode, "%s", rd.Name)
		assert.Equal(t, "actor has no project role", r.Reason, "%s", rd.Name)
		assert.Nil(t, r.Details, "%s", rd.Name)
	}
	rb := roles[f.roleBindingCustom.ID]
	assert.False(t, rb.Grantable)
	assert.Equal(t, ErrCodeRoleAssignmentForbidden, rb.DenialCode)
	assert.Contains(t, rb.Reason, "role_binding.", "the structural refusal precedes the no-project-role refusal")
	assert.Equal(t, f.roleBindingCustom.ID, rb.Details["roleDefinitionId"])
}

// TestAssignableRoles_AgentTokenGetsCredentialInsufficient: a non-user
// identity is refused with the members PUT's credential_insufficient code.
func TestAssignableRoles_AgentTokenGetsCredentialInsufficient(t *testing.T) {
	f := setupMMRFixture(t)
	ctx := context.Background()
	agentID := tid(t.Name() + "-agent")
	require.NoError(t, f.store.CreateAgent(ctx, &store.Agent{
		ID: agentID, Slug: agentID, Name: "asg-agent", ProjectID: f.projectID,
		Phase: "running", CreatedBy: f.owner.ID, OwnerID: f.owner.ID, Ancestry: []string{f.owner.ID},
	}))
	agentToken, err := f.srv.GenerateAgentToken(agentID, f.projectID, []string{f.owner.ID}, AgentRoleFull, nil)
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodGet, assignableRolesPath(f.projectID), nil)
	req.Header.Set("Authorization", "Bearer "+agentToken)
	rec := httptest.NewRecorder()
	f.srv.Handler().ServeHTTP(rec, req)

	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	var errBody ErrorResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errBody))
	assert.Equal(t, ErrCodeMembershipCredentialInsufficient, errBody.Error.Code)
}

// TestAssignableRoles_RoutingKeepsMemberAddressing: the literal
// members/assignable-roles segment does not shadow principal or binding-ID
// addressing.
func TestAssignableRoles_RoutingKeepsMemberAddressing(t *testing.T) {
	f := setupMMRFixture(t)
	ctx := context.Background()
	membersPath := "/api/v1/projects/" + f.projectID + "/members"

	// A principal literally named "assignable-roles" (a group with that
	// slug) is still addressed through members/principals/{type}/{id}.
	const literal = "assignable-roles"
	groupID := tid(t.Name() + "-group")
	require.NoError(t, f.store.CreateGroup(ctx, &store.Group{ID: groupID, Name: "literal", Slug: literal}))
	rec := putMemberRoles(t, f.srv, f.owner, f.projectID, "group", literal, []string{f.memberRD.ID}, &[]string{})
	require.Equal(t, http.StatusCreated, rec.Code, "principal handler: %s", rec.Body.String())
	bindings := mmrBindingsFor(t, f.store, "group", groupID, f.projectID)
	require.Len(t, bindings, 1)
	assert.Equal(t, f.memberRD.ID, bindings[0].RoleDefinitionID)

	// members/principals/user/assignable-roles reaches the principal
	// handler too: PUT is answered by it (no such user; never the
	// assignable-roles handler's GET-only 405), and GET gets the principal
	// handler's PUT/DELETE-only 405.
	rec = putMemberRoles(t, f.srv, f.owner, f.projectID, "user", literal, []string{f.memberRD.ID}, &[]string{})
	assert.NotEqual(t, http.StatusMethodNotAllowed, rec.Code, rec.Body.String())
	assert.GreaterOrEqual(t, rec.Code, 400, rec.Body.String())
	rec = doRequestAsUser(t, f.srv, f.owner, http.MethodGet, mmrPrincipalPath(f.projectID, "user", literal), nil)
	assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)
	assert.Equal(t, "PUT, DELETE", rec.Header().Get("Allow"), "principal handler")

	// ID addressing still works alongside the new route.
	byID := grpUser(t, f.store, t.Name()+"-byid", "By ID")
	rec = putMemberRoles(t, f.srv, f.owner, f.projectID, "user", byID.ID, []string{f.memberRD.ID}, &[]string{})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	assert.Len(t, mmrBindingsFor(t, f.store, "user", byID.ID, f.projectID), 1)

	// Email addressing still works alongside the new route.
	byEmail := grpUser(t, f.store, t.Name()+"-byemail", "By Email")
	rec = putMemberRoles(t, f.srv, f.owner, f.projectID, "user", byEmail.Email, []string{f.memberRD.ID}, &[]string{})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	assert.Len(t, mmrBindingsFor(t, f.store, "user", byEmail.ID, f.projectID), 1)

	// PATCH/DELETE members/assignable-roles are pinned to 405 (GET only) and
	// write nothing; they no longer reach the binding-ID handler.
	before, err := f.store.ListRoleBindingsForScope(ctx, store.RoleScopeProject, f.projectID)
	require.NoError(t, err)
	for _, method := range []string{http.MethodPatch, http.MethodDelete} {
		rec = doRequestAsUser(t, f.srv, f.owner, method, membersPath+"/assignable-roles", map[string]string{"role": store.ProjectRoleMember})
		assert.Equal(t, http.StatusMethodNotAllowed, rec.Code, "%s: %s", method, rec.Body.String())
		assert.Equal(t, http.MethodGet, rec.Header().Get("Allow"), method)
	}
	after, err := f.store.ListRoleBindingsForScope(ctx, store.RoleScopeProject, f.projectID)
	require.NoError(t, err)
	assert.Len(t, after, len(before))

	// A deeper path still falls to the binding-ID handler.
	rec = doRequestAsUser(t, f.srv, f.owner, http.MethodGet, membersPath+"/assignable-roles/x", nil)
	assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)
	assert.Equal(t, "PATCH, DELETE", rec.Header().Get("Allow"), "binding-ID handler")

	// A real binding ID is still addressable.
	rec = doRequestAsUser(t, f.srv, f.owner, http.MethodDelete, membersPath+"/"+bindings[0].ID, nil)
	assert.Less(t, rec.Code, 300, "binding-ID DELETE: %s", rec.Body.String())
	assert.Empty(t, mmrBindingsFor(t, f.store, "group", groupID, f.projectID))
}

// TestSetMemberRoles_MalformedUserPrincipalID400: a user principal addressed
// by something that is neither an email nor a well-formed user ID is a 400
// invalid_request on both PUT and DELETE. It used to reach the store and
// surface as a 500 (PUT) or a "no bindings" 404 (DELETE)
// (ptone/scion#2529, review r2 L-500). Nothing is written.
func TestSetMemberRoles_MalformedUserPrincipalID400(t *testing.T) {
	f := setupMMRFixture(t)
	const malformed = "not-a-uuid"

	rec := putMemberRoles(t, f.srv, f.owner, f.projectID, "user", malformed, []string{f.memberRD.ID}, nil)
	assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"code":"`+ErrCodeInvalidRequest+`"`)

	rec = deleteMemberRoles(t, f.srv, f.owner, f.projectID, "user", malformed)
	assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"code":"`+ErrCodeInvalidRequest+`"`)

	assert.Empty(t, mmrBindingsFor(t, f.store, "user", malformed, f.projectID))

	// Well-formed addressing is unaffected: a UUID with no bindings is
	// still DELETE's 404, and an unknown email still PUT's 400.
	rec = deleteMemberRoles(t, f.srv, f.owner, f.projectID, "user", tid(t.Name()+"-nobody"))
	assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	rec = putMemberRoles(t, f.srv, f.owner, f.projectID, "user", "nobody-l500@test.com", []string{f.memberRD.ID}, nil)
	assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
}

// TestSetMemberRoles_MalformedAgentPrincipalID400: an agent principal
// addressed by anything but a well-formed agent ID is a 400 invalid_request
// on both PUT and DELETE, the same as a malformed user ID. It used to reach
// the store and surface as a 500 (PUT) or a "no bindings" 404 (DELETE)
// (ptone/scion#2529). Nothing is written.
func TestSetMemberRoles_MalformedAgentPrincipalID400(t *testing.T) {
	f := setupMMRFixture(t)
	for _, malformed := range []string{"not-a-uuid", "agent@test.com"} {
		rec := putMemberRoles(t, f.srv, f.owner, f.projectID, "agent", malformed, []string{f.memberRD.ID}, nil)
		assert.Equal(t, http.StatusBadRequest, rec.Code, "PUT %s: %s", malformed, rec.Body.String())
		assert.Contains(t, rec.Body.String(), `"code":"`+ErrCodeInvalidRequest+`"`)

		rec = deleteMemberRoles(t, f.srv, f.owner, f.projectID, "agent", malformed)
		assert.Equal(t, http.StatusBadRequest, rec.Code, "DELETE %s: %s", malformed, rec.Body.String())
		assert.Contains(t, rec.Body.String(), `"code":"`+ErrCodeInvalidRequest+`"`)

		assert.Empty(t, mmrBindingsFor(t, f.store, "agent", malformed, f.projectID))
	}
}
