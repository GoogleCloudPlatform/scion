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

// Tests for PG1: Curated built-in role definitions, deterministic
// reconciliation, and hub-member RoleBinding seeding.

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/ent/roledefinition"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func permissionIDsByActions(actions ...string) []string {
	actionSet := make(map[string]bool, len(actions))
	for _, action := range actions {
		actionSet[action] = true
	}

	var ids []string
	for _, permission := range permissions.Registry {
		if actionSet[permission.Action] {
			ids = append(ids, permission.ID)
		}
	}
	return ids
}

// =============================================================================
// Curated role permission tests
// =============================================================================

// TestBuiltInRoles_HubMemberExcludesCrossProjectPermissions verifies that the
// hub-member role does NOT contain project.list, project.read, agent.list, or
// agent.read at system scope. This is the CRITICAL security fix for the cross-
// project visibility vulnerability documented in the design doc.
func TestBuiltInRoles_HubMemberExcludesCrossProjectPermissions(t *testing.T) {
	memberPerms := hubMemberPermissionIDs()
	permSet := make(map[string]bool, len(memberPerms))
	for _, p := range memberPerms {
		permSet[p] = true
	}

	// These MUST NOT be present in the hub-member role
	crossProjectPerms := []string{
		"project.list",
		"project.read",
		"agent.list",
		"agent.read",
	}
	for _, p := range crossProjectPerms {
		assert.False(t, permSet[p],
			"hub-member role MUST NOT contain %s (cross-project visibility risk)", p)
	}
}

// TestBuiltInRoles_HubViewerExcludesCrossProjectPermissions verifies the same
// for hub-viewer.
func TestBuiltInRoles_HubViewerExcludesCrossProjectPermissions(t *testing.T) {
	viewerPerms := hubViewerPermissionIDs()
	permSet := make(map[string]bool, len(viewerPerms))
	for _, p := range viewerPerms {
		permSet[p] = true
	}

	crossProjectPerms := []string{
		"project.list",
		"project.read",
		"agent.list",
		"agent.read",
	}
	for _, p := range crossProjectPerms {
		assert.False(t, permSet[p],
			"hub-viewer role MUST NOT contain %s (cross-project visibility risk)", p)
	}
}

// TestBuiltInRoles_HubMemberContainsExpectedPermissions verifies that the
// curated hub-member role includes the permissions that replace the ~13 seeded
// policies (per-type read + project create).
func TestBuiltInRoles_HubMemberContainsExpectedPermissions(t *testing.T) {
	memberPerms := hubMemberPermissionIDs()
	permSet := make(map[string]bool, len(memberPerms))
	for _, p := range memberPerms {
		permSet[p] = true
	}

	// These MUST be present (replacing the old per-type read policies)
	expected := []string{
		"user.read",
		"group.read", "group.list",
		"template.read", "template.list",
		"harness_config.read", "harness_config.list",
		"broker.read", "broker.list",
		"gcp_service_account.read", "gcp_service_account.list",
		// OBS-5: policy.read and policy.list removed — Policy API returns 410 Gone.
		"skill.read", "skill.list",
		"quota.read",
		"role.read",
		// S1: role_binding.read removed — project members use project-scoped endpoint.
		"hub.settings.read",
		// project.create (replacing hub-member-create-projects policy)
		"project.create",
		// Self-scoped permissions on the holder's own records.
		"inbox.read", "inbox.write", "user_skill_injection.update",
	}
	for _, p := range expected {
		assert.True(t, permSet[p],
			"hub-member role MUST contain %s", p)
	}
}

// TestBuiltInRoles_AllPermissionsExistInRegistry verifies that every permission
// ID in every built-in role exists in the canonical permissions registry.
func TestBuiltInRoles_AllPermissionsExistInRegistry(t *testing.T) {
	registrySet := make(map[string]bool, len(permissions.Registry))
	for _, p := range permissions.Registry {
		registrySet[p.ID] = true
	}

	for _, role := range BuiltInRoles() {
		for _, perm := range role.Permissions {
			assert.True(t, registrySet[perm],
				"role %q contains permission %q which is not in the registry",
				role.Name, perm)
		}
	}
}

// TestBuiltInRoles_HubMemberAndViewerAreCurated verifies that hub-member and
// hub-viewer have fewer permissions than a naive "all read+list" derivation
// would produce, confirming they use curated lists rather than dynamic
// registry scanning.
func TestBuiltInRoles_HubMemberAndViewerAreCurated(t *testing.T) {
	hubMemberPerms := hubMemberPermissionIDs()
	hubViewerPerms := hubViewerPermissionIDs()

	// Count: hub-member should have a fixed, known count (not all read+list perms)
	allReadListPerms := permissionIDsByActions("read", "list")
	assert.Less(t, len(hubMemberPerms), len(allReadListPerms),
		"hub-member should have FEWER permissions than all read+list perms "+
			"(curated, not derived from action class)")
	assert.Less(t, len(hubViewerPerms), len(allReadListPerms),
		"hub-viewer should have FEWER permissions than all read+list perms")
}

// TestBuiltInRoles_SuperAdminHasAllPermissions verifies that super-admin
// contains every permission in the registry (by design) except the Reserved
// rows, which no role may hold.
func TestBuiltInRoles_SuperAdminHasAllPermissions(t *testing.T) {
	var superAdminPerms []string
	for _, role := range BuiltInRoles() {
		if role.Name == store.SystemRoleSuperAdmin {
			superAdminPerms = role.Permissions
			break
		}
	}
	require.NotNil(t, superAdminPerms, "super-admin role must exist")

	// Should include every registry permission
	registryIDs := allPermissionIDs()
	assert.Equal(t, len(registryIDs), len(superAdminPerms),
		"super-admin must have ALL registry permissions")
}

// TestBuiltInRoles_HubAdminConstraintPermissions verifies that hub-admin holds
// both access_constraint.read and access_constraint.admin, making access
// constraint management operator-complete without requiring super-admin.
func TestBuiltInRoles_HubAdminConstraintPermissions(t *testing.T) {
	adminPerms := hubAdminPermissionIDs()
	permSet := make(map[string]bool, len(adminPerms))
	for _, p := range adminPerms {
		permSet[p] = true
	}

	assert.True(t, permSet["access_constraint.read"],
		"hub-admin must include access_constraint.read")
	assert.True(t, permSet["access_constraint.admin"],
		"hub-admin must include access_constraint.admin for operator-complete access constraint management")
}

// TestBuiltInRoles_HubAdminRevision pins the hub-admin revision and its
// latest additions: revision 20 adds project.manage_pre_start_hooks
// (ptone/scion#9355), revision 19 adds project.manage_system_one_instances
// (ptone/scion#8045), revision 18 adds webhook_endpoint.send
// (ptone/scion#8061), revision 17 adds webhook_endpoint.update
// (ptone/scion#8060), revision 16 adds broker.manage (ptone/scion#7829),
// revision 15 adds project.manage_message_policies and
// project.read_message_policies (ptone/scion#8047), revision 14 adds trigger.*
// and webhook_endpoint.* (ptone/scion#8028), revision 13 adds
// system_one_instance.{read,create,delete,execute}
// (ptone/scion#8044), revision 12 adds template.create_global,
// template.update_global, and template.delete_global while keeping plain
// template.* out (ptone/scion#1713), revision 11 adds skill.update_global and
// skill.delete_global (ptone/scion#1713), revision 10 adds
// agent.delegation.revoke_all (ptone/scion#2132), revision 9
// project.chat_post (ptone/scion#5518), revision 8 project.manage_visitors
// (ptone/scion#4603).
func TestBuiltInRoles_HubAdminRevision(t *testing.T) {
	admin := builtInRoleByName(t, store.SystemRoleHubAdmin)
	assert.Equal(t, 27, admin.Revision)
	assert.Contains(t, admin.Permissions, "project.test_message_policies")
	assert.Contains(t, admin.Permissions, "trigger.chat_manage")
	assert.Contains(t, admin.Permissions, "trigger.react_as_agent")
	assert.Contains(t, admin.Permissions, "system_one_instance.update")
	assert.Contains(t, admin.Permissions, "project.trajectory.force_delete")
	assert.Contains(t, admin.Permissions, "system_one.evaluate")
	assert.Contains(t, admin.Permissions, "project.trajectory.read")
	assert.Contains(t, admin.Permissions, "project.manage_system_one_instances")
	assert.Contains(t, admin.Permissions, "broker.manage")
	assert.NotContains(t, admin.Permissions, "broker.update")
	assert.NotContains(t, admin.Permissions, "broker.delete")
	assert.NotContains(t, admin.Permissions, "broker.auto_provide")
	assert.Contains(t, admin.Permissions, "project.manage_message_policies")
	assert.Contains(t, admin.Permissions, "project.read_message_policies")
	assert.Contains(t, admin.Permissions, "project.manage_pre_start_hooks")
	assert.Contains(t, admin.Permissions, "trigger.read")
	assert.Contains(t, admin.Permissions, "trigger.list")
	assert.Contains(t, admin.Permissions, "trigger.create")
	assert.Contains(t, admin.Permissions, "trigger.delete")
	assert.Contains(t, admin.Permissions, "trigger.update")
	assert.Contains(t, admin.Permissions, "webhook_endpoint.read")
	assert.Contains(t, admin.Permissions, "webhook_endpoint.list")
	assert.Contains(t, admin.Permissions, "webhook_endpoint.create")
	assert.Contains(t, admin.Permissions, "webhook_endpoint.update")
	assert.Contains(t, admin.Permissions, "webhook_endpoint.send")
	assert.Contains(t, admin.Permissions, "webhook_endpoint.delete")
	assert.Contains(t, admin.Permissions, "system_one_instance.read")
	assert.Contains(t, admin.Permissions, "system_one_instance.create")
	assert.Contains(t, admin.Permissions, "system_one_instance.delete")
	assert.Contains(t, admin.Permissions, "system_one_instance.execute")
	assert.Contains(t, admin.Permissions, "template.create_global")
	assert.Contains(t, admin.Permissions, "template.update_global")
	assert.Contains(t, admin.Permissions, "template.delete_global")
	assert.NotContains(t, admin.Permissions, "template.create")
	assert.NotContains(t, admin.Permissions, "template.update")
	assert.NotContains(t, admin.Permissions, "template.delete")
	assert.Contains(t, admin.Permissions, "skill.update_global")
	assert.Contains(t, admin.Permissions, "skill.delete_global")
	assert.Contains(t, admin.Permissions, "agent.delegation.revoke_all")
	assert.Contains(t, admin.Permissions, "project.manage_visitors")
	assert.Contains(t, admin.Permissions, "project.chat_post")
}

// TestBuiltInRoles_ProjectMemberPermissions verifies that the curated
// project-member role contains expected permissions and excludes permissions
// that should be reserved for higher roles or are meaningless in project scope.
func TestBuiltInRoles_ProjectMemberPermissions(t *testing.T) {
	memberPerms := projectMemberCuratedPermissionIDs()
	permSet := make(map[string]bool, len(memberPerms))
	for _, p := range memberPerms {
		permSet[p] = true
	}

	// Project members MUST have basic operational permissions.
	expected := []string{
		"agent.create",
		"agent.read",
		"agent.list",
		"project.read",
		"project.list",
	}
	for _, p := range expected {
		assert.True(t, permSet[p],
			"project-member role MUST contain %s", p)
	}

	// Project members MUST NOT have destructive, administrative, or
	// hub-level permissions.
	excluded := []string{
		"agent.delete",
		"agent.message", // R3: messaging requires owner/admin or ancestry
		"agent.update",
		"agent.set_message_mode",
		"agent.stop_all", // R2: bulk stop is administrative
		"project.create", // R2: hub-level, meaningless in project scope
		"project.delete",
		"project.manage",
		"project.update",
		"skill.create", // R2: skill creation is admin/owner action
	}
	for _, p := range excluded {
		assert.False(t, permSet[p],
			"project-member role MUST NOT contain %s (reserved for admin/owner or hub-level)", p)
	}
}

// =============================================================================
// Deterministic reconciliation tests
// =============================================================================

// TestReconcileBuiltInRoles_CreatesNewRoles verifies that reconciliation
// creates role definitions that don't exist yet.
func TestReconcileBuiltInRoles_CreatesNewRoles(t *testing.T) {
	_, s := testServer(t)
	ctx := context.Background()

	// testServer's New() already calls reconcileBuiltInRoles, so all roles
	// should exist. Verify they do.
	for _, role := range BuiltInRoles() {
		rd, err := s.GetRoleDefinitionByName(ctx, role.Name, role.ScopeType)
		require.NoError(t, err, "role %s should exist after reconciliation", role.Name)
		assert.True(t, rd.System, "role %s should be marked as system", role.Name)
		assert.Equal(t, len(role.Permissions), len(rd.Permissions),
			"role %s should have the correct number of permissions", role.Name)
	}
}

// TestReconcileBuiltInRoles_Idempotent verifies that running reconciliation
// twice produces the same result (same code = same permissions).
func TestReconcileBuiltInRoles_Idempotent(t *testing.T) {
	_, s := testServer(t)
	ctx := context.Background()

	// Record current permissions for each role
	beforePerms := make(map[string][]string)
	for _, role := range BuiltInRoles() {
		rd, err := s.GetRoleDefinitionByName(ctx, role.Name, role.ScopeType)
		require.NoError(t, err)
		beforePerms[role.Name] = rd.Permissions
	}

	// Run reconciliation again
	reconcileBuiltInRoles(ctx, s)

	// Permissions should be unchanged
	for _, role := range BuiltInRoles() {
		rd, err := s.GetRoleDefinitionByName(ctx, role.Name, role.ScopeType)
		require.NoError(t, err)
		assert.Equal(t, beforePerms[role.Name], rd.Permissions,
			"role %s permissions should be unchanged after idempotent reconciliation",
			role.Name)
	}
}

// TestReconcileBuiltInRoles_UpdatesOnRevisionBump verifies that when the code
// revision is higher than the stored revision, permissions are updated.
func TestReconcileBuiltInRoles_UpdatesOnRevisionBump(t *testing.T) {
	_, s := testServer(t)
	ctx := context.Background()

	// Manually set the hub-member role to a stale permission set
	rd, err := s.GetRoleDefinitionByName(ctx, store.SystemRoleHubMember, store.RoleScopeSystem)
	require.NoError(t, err)

	stalePerms := []string{"user.read"} // intentionally incomplete
	require.NoError(t, s.UpdateSystemRoleDefinitionPermissions(ctx, rd.ID, stalePerms))

	// Verify it's stale
	rd, err = s.GetRoleDefinitionByName(ctx, store.SystemRoleHubMember, store.RoleScopeSystem)
	require.NoError(t, err)
	assert.Equal(t, stalePerms, rd.Permissions)

	// Reset the stored revision to 0 to simulate a pre-existing deployment
	revJSON, _ := json.Marshal(0)
	_, _ = s.UpsertHubSetting(ctx, builtInRoleRevisionKey(store.SystemRoleHubMember),
		revJSON, "system", -1, "seeded")

	// Run reconciliation — it should detect the lower revision and update
	reconcileBuiltInRoles(ctx, s)

	// Permissions should now match the code-declared set
	rd, err = s.GetRoleDefinitionByName(ctx, store.SystemRoleHubMember, store.RoleScopeSystem)
	require.NoError(t, err)
	expectedPerms := hubMemberPermissionIDs()
	assert.Equal(t, len(expectedPerms), len(rd.Permissions),
		"hub-member permissions should be updated to match code-declared set")
}

// TestReconcileBuiltInRoles_DoesNotDowngrade verifies that reconciliation does
// not downgrade permissions when the stored revision is already at or above the
// code revision.
func TestReconcileBuiltInRoles_DoesNotDowngrade(t *testing.T) {
	_, s := testServer(t)
	ctx := context.Background()

	rd, err := s.GetRoleDefinitionByName(ctx, store.SystemRoleHubMember, store.RoleScopeSystem)
	require.NoError(t, err)
	originalPerms := rd.Permissions

	// Set a higher revision than the code declares
	revJSON, _ := json.Marshal(999)
	_, _ = s.UpsertHubSetting(ctx, builtInRoleRevisionKey(store.SystemRoleHubMember),
		revJSON, "system", -1, "seeded")

	// Manually add an extra permission
	extraPerms := append([]string{}, originalPerms...)
	extraPerms = append(extraPerms, "agent.read")
	require.NoError(t, s.UpdateSystemRoleDefinitionPermissions(ctx, rd.ID, extraPerms))

	// Run reconciliation — it should NOT touch the permissions
	reconcileBuiltInRoles(ctx, s)

	rd, err = s.GetRoleDefinitionByName(ctx, store.SystemRoleHubMember, store.RoleScopeSystem)
	require.NoError(t, err)
	assert.Equal(t, len(extraPerms), len(rd.Permissions),
		"permissions should not be modified when stored revision >= code revision")
}

// captureRoleWarnLogs routes slog output to a goroutine-safe buffer
// (lockedBuffer) for the role revision warning tests.
func captureRoleWarnLogs(t *testing.T) *lockedBuffer {
	t.Helper()
	buf := &lockedBuffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return buf
}

func builtInRoleByName(t *testing.T, name string) BuiltInRole {
	t.Helper()
	for _, r := range BuiltInRoles() {
		if r.Name == name {
			return r
		}
	}
	t.Fatalf("no built-in role %q", name)
	return BuiltInRole{}
}

// A stored revision newer than the build's (a newer build started on this
// database) logs one warning naming the role, its stored revision and the
// build's revision, and that a binary rollback is unsupported
// (ptone/scion#4233).
func TestReconcileBuiltInRoles_WarnsWhenStoredRevisionNewer(t *testing.T) {
	_, s := testServer(t)
	ctx := context.Background()
	member := builtInRoleByName(t, store.SystemRoleHubMember)
	admin := builtInRoleByName(t, store.SystemRoleHubAdmin)
	recordBuiltInRoleMarker(ctx, s, member.Name, builtInRoleMarker{Revision: member.Revision + 5, PermHash: "newer"})
	recordBuiltInRoleMarker(ctx, s, admin.Name, builtInRoleMarker{Revision: admin.Revision + 1, PermHash: "newer"})

	logs := captureRoleWarnLogs(t)
	reconcileBuiltInRoles(ctx, s)

	out := logs.String()
	assert.Equal(t, 1, strings.Count(out, storedRoleRevisionsNewerMessage), "exactly one warning per reconcile:\n%s", out)
	assert.Contains(t, out, "level=WARN")
	assert.Contains(t, out, "a binary rollback")
	assert.Contains(t, out, "unsupported")
	assert.Contains(t, out, fmt.Sprintf("%s (stored revision %d, this build's revision %d)", member.Name, member.Revision+5, member.Revision))
	assert.Contains(t, out, fmt.Sprintf("%s (stored revision %d, this build's revision %d)", admin.Name, admin.Revision+1, admin.Revision))
	assert.Contains(t, out, "count=2")
	for _, r := range BuiltInRoles() {
		if r.Name != member.Name && r.Name != admin.Name {
			assert.NotContains(t, out, r.Name+" (stored revision", "role %s is not newer", r.Name)
		}
	}
}

// Equal or older stored revisions log no warning.
func TestReconcileBuiltInRoles_NoWarningWhenStoredRevisionEqualOrOlder(t *testing.T) {
	_, s := testServer(t)
	ctx := context.Background()
	member := builtInRoleByName(t, store.SystemRoleHubMember)

	t.Run("equal", func(t *testing.T) {
		// testServer already reconciled: every stored revision equals the build's.
		logs := captureRoleWarnLogs(t)
		reconcileBuiltInRoles(ctx, s)
		assert.NotContains(t, logs.String(), storedRoleRevisionsNewerMessage)
	})

	t.Run("older", func(t *testing.T) {
		recordBuiltInRoleMarker(ctx, s, member.Name, builtInRoleMarker{Revision: member.Revision - 1, PermHash: "older"})
		logs := captureRoleWarnLogs(t)
		reconcileBuiltInRoles(ctx, s)
		assert.NotContains(t, logs.String(), storedRoleRevisionsNewerMessage)
		assert.Equal(t, member.Revision, getAppliedBuiltInRoleMarker(ctx, s, member.Name).Revision, "an older stored revision is reconciled up")
	})
}

// TestReconcileBuiltInRoles_RevisionTracking verifies that revision tracking
// via hub settings works correctly.
func TestReconcileBuiltInRoles_RevisionTracking(t *testing.T) {
	_, s := testServer(t)
	ctx := context.Background()

	// After initial reconciliation, marker should be stored with revision and hash.
	for _, role := range BuiltInRoles() {
		marker := getAppliedBuiltInRoleMarker(ctx, s, role.Name)
		assert.Equal(t, role.Revision, marker.Revision,
			"role %s should have revision %d after reconciliation", role.Name, role.Revision)
		assert.Equal(t, permListHash(role.Permissions), marker.PermHash,
			"role %s should have matching perm hash after reconciliation", role.Name)
	}
}

// TestReconcileBuiltInRole_PermHashChangeTriggersUpdate verifies that when
// the permission list changes at the same revision, reconciliation still
// fires and updates the role definition. This is the R-6 fix: dynamic
// permission lists (super-admin, agent roles) must converge even when the
// code revision is unchanged.
func TestReconcileBuiltInRole_PermHashChangeTriggersUpdate(t *testing.T) {
	_, s := testServer(t)
	ctx := context.Background()

	// Pick the hub-member role for a controlled test.
	roleName := store.SystemRoleHubMember

	// Fetch the current role definition.
	rd, err := s.GetRoleDefinitionByName(ctx, roleName, store.RoleScopeSystem)
	require.NoError(t, err)
	originalPerms := rd.Permissions

	// Simulate a prior reconciliation that recorded the SAME revision but a
	// DIFFERENT permission hash (as if the permission list had been different
	// in a previous code version).
	staleMarker := builtInRoleMarker{
		Revision: 1,
		PermHash: "stale_hash_does_not_match",
	}
	recordBuiltInRoleMarker(ctx, s, roleName, staleMarker)

	// Strip a permission from the DB to verify reconciliation restores it.
	require.Greater(t, len(originalPerms), 1, "precondition: role must have >1 permission")
	strippedPerms := originalPerms[:len(originalPerms)-1]
	require.NoError(t, s.UpdateSystemRoleDefinitionPermissions(ctx, rd.ID, strippedPerms))

	// Verify precondition: permission is missing.
	rd2, err := s.GetRoleDefinitionByName(ctx, roleName, store.RoleScopeSystem)
	require.NoError(t, err)
	require.Equal(t, len(strippedPerms), len(rd2.Permissions),
		"precondition: permission should be stripped")

	// Run reconciliation — should trigger because permHash doesn't match.
	reconcileBuiltInRoles(ctx, s)

	// Verify permissions were restored.
	rd3, err := s.GetRoleDefinitionByName(ctx, roleName, store.RoleScopeSystem)
	require.NoError(t, err)
	assert.ElementsMatch(t, hubMemberPermissionIDs(), rd3.Permissions,
		"reconciliation should restore the full permission list when hash changes")

	// Verify the marker was updated with the correct hash.
	marker := getAppliedBuiltInRoleMarker(ctx, s, roleName)
	assert.Equal(t, permListHash(hubMemberPermissionIDs()), marker.PermHash,
		"marker should have the updated perm hash")
}

// TestReconcileBuiltInRole_LegacyIntegerMarkerTriggersReconciliation verifies
// that a legacy integer-only revision marker (pre-R-6) triggers reconciliation
// because it has an empty PermHash, which never matches.
func TestReconcileBuiltInRole_LegacyIntegerMarkerTriggersReconciliation(t *testing.T) {
	_, s := testServer(t)
	ctx := context.Background()

	roleName := store.SystemRoleHubMember

	// Write a legacy integer marker (simulating a pre-R-6 deployment).
	revJSON, _ := json.Marshal(1)
	_, err := s.UpsertHubSetting(ctx, builtInRoleRevisionKey(roleName),
		revJSON, "system", -1, "seeded")
	require.NoError(t, err)

	// Verify the legacy marker parses correctly.
	marker := getAppliedBuiltInRoleMarker(ctx, s, roleName)
	assert.Equal(t, 1, marker.Revision)
	assert.Empty(t, marker.PermHash, "legacy marker should have empty PermHash")

	// Run reconciliation — should trigger because PermHash is empty.
	reconcileBuiltInRoles(ctx, s)

	// After reconciliation, marker should now have the hash and the
	// current revision (hub-member is at revision 5 after dropping the
	// Reserved user.list).
	updatedMarker := getAppliedBuiltInRoleMarker(ctx, s, roleName)
	assert.Equal(t, 5, updatedMarker.Revision)
	assert.NotEmpty(t, updatedMarker.PermHash, "marker should have PermHash after reconciliation")
	assert.Equal(t, permListHash(hubMemberPermissionIDs()), updatedMarker.PermHash)
}

// =============================================================================
// Hub-member RoleBinding seeding tests
// =============================================================================

// TestSeedDefaultGroupsAndBindings_CreatesHubMemberBinding verifies that
// startup seeding creates a system-scoped RoleBinding of the hub-member role
// to the hub-members group.
func TestSeedDefaultGroupsAndBindings_CreatesHubMemberBinding(t *testing.T) {
	_, s := testServer(t)
	ctx := context.Background()

	// The hub-members group should exist
	group, err := s.GetGroupBySlug(ctx, "hub-members")
	require.NoError(t, err)

	// There should be a RoleBinding for the hub-members group
	bindings, err := s.ListRoleBindingsForPrincipal(ctx,
		store.RoleBindingPrincipalGroup, group.ID)
	require.NoError(t, err)

	// Find the hub-member binding
	rd, err := s.GetRoleDefinitionByName(ctx, store.SystemRoleHubMember, store.RoleScopeSystem)
	require.NoError(t, err)

	var found bool
	for _, b := range bindings {
		if b.RoleDefinitionID == rd.ID && b.ScopeType == store.RoleScopeSystem {
			found = true
			assert.Equal(t, store.RoleBindingPrincipalGroup, b.PrincipalType)
			assert.Equal(t, group.ID, b.PrincipalID)
			assert.Equal(t, store.SystemReconcileCreatedBy, b.CreatedBy)
			break
		}
	}
	assert.True(t, found,
		"hub-members group should have a system-scoped hub-member role binding")
}

// TestSeedDefaultGroupsAndBindings_Idempotent verifies that seeding the hub-member
// binding twice does not create duplicates.
func TestSeedDefaultGroupsAndBindings_Idempotent(t *testing.T) {
	_, s := testServer(t)
	ctx := context.Background()

	group, err := s.GetGroupBySlug(ctx, "hub-members")
	require.NoError(t, err)

	// Count bindings before
	bindingsBefore, err := s.ListRoleBindingsForPrincipal(ctx,
		store.RoleBindingPrincipalGroup, group.ID)
	require.NoError(t, err)

	// Seed again
	seedDefaultGroupsAndBindings(ctx, s)

	// Count bindings after — should be the same
	bindingsAfter, err := s.ListRoleBindingsForPrincipal(ctx,
		store.RoleBindingPrincipalGroup, group.ID)
	require.NoError(t, err)

	assert.Equal(t, len(bindingsBefore), len(bindingsAfter),
		"seeding again should not create duplicate bindings")
}

// =============================================================================
// Startup backfill of hub role grants (design §5.C, §5.D)
// =============================================================================

// TestBackfill_RemovesStaleHubViewerBinding verifies that the startup
// backfill removes hub-viewer bindings from members and admins (left behind
// by older role changes) while keeping their own grants.
func TestBackfill_RemovesStaleHubViewerBinding(t *testing.T) {
	_, s := testServer(t)
	ctx := context.Background()

	member := setupHubRoleGrantState(t, s, "bf-stale-member", store.UserRoleMember)
	createSystemBinding(t, s, member.ID, store.SystemRoleHubViewer, store.SystemBackfillCreatedBy)
	admin := setupHubRoleGrantState(t, s, "bf-stale-admin", store.UserRoleAdmin)
	createSystemBinding(t, s, admin.ID, store.SystemRoleHubViewer, store.SystemBackfillCreatedBy)

	require.NoError(t, BackfillRoleBindings(ctx, s))

	assert.Equal(t, hubRoleGrantState{InHubMembers: true}, observeHubRoleGrants(t, s, member.ID),
		"member keeps hub-members and loses the stale hub-viewer binding")
	assert.Equal(t, hubRoleGrantState{InHubMembers: true, SuperAdminBinding: 1}, observeHubRoleGrants(t, s, admin.ID),
		"admin keeps super-admin and hub-members and loses the stale hub-viewer binding")
}

// TestBackfill_ViewerGetsBindingAndLeavesHubMembers verifies that a viewer
// left in hub-members by older code is removed from it and gets the
// hub-viewer binding (the job reconcileViewerHubMemberships used to do).
func TestBackfill_ViewerGetsBindingAndLeavesHubMembers(t *testing.T) {
	_, s := testServer(t)
	ctx := context.Background()

	viewer := setupHubRoleGrantState(t, s, "bf-viewer", "none")
	viewer.Role = store.UserRoleViewer
	require.NoError(t, s.UpdateUser(ctx, viewer))
	require.NoError(t, ensureHubMembershipTx(ctx, s, viewer.ID))

	require.NoError(t, BackfillRoleBindings(ctx, s))

	assert.Equal(t, hubRoleGrantState{HubViewerBindings: 1}, observeHubRoleGrants(t, s, viewer.ID))
}

// TestBackfill_GrantsFollowRole verifies the backfill result for each role
// starting from no grants, and that a second run changes nothing.
func TestBackfill_GrantsFollowRole(t *testing.T) {
	_, s := testServer(t)
	ctx := context.Background()

	users := map[string]*store.User{}
	for _, role := range []string{store.UserRoleMember, store.UserRoleViewer, store.UserRoleAdmin} {
		u := setupHubRoleGrantState(t, s, "bf-none-"+role, "none")
		u.Role = role
		require.NoError(t, s.UpdateUser(ctx, u))
		users[role] = u
	}
	want := map[string]hubRoleGrantState{
		store.UserRoleMember: {InHubMembers: true},
		store.UserRoleViewer: {HubViewerBindings: 1},
		store.UserRoleAdmin:  {SuperAdminBinding: 1},
	}

	for run := 1; run <= 2; run++ {
		require.NoError(t, BackfillRoleBindings(ctx, s))
		for role, u := range users {
			assert.Equal(t, want[role], observeHubRoleGrants(t, s, u.ID), "run %d, role %s", run, role)
		}
	}
}

// TestBackfill_SkipsInvitedUsers verifies that pending invites get no hub
// grants at startup: their stored role is a placeholder until first sign-in.
func TestBackfill_SkipsInvitedUsers(t *testing.T) {
	_, s := testServer(t)
	ctx := context.Background()

	for _, role := range []string{store.UserRoleMember, store.UserRoleViewer, store.UserRoleAdmin} {
		u := &store.User{
			ID:     tid("bf-invited-" + role),
			Email:  "bf-invited-" + role + "@example.com",
			Role:   role,
			Status: store.UserStatusInvited,
		}
		require.NoError(t, s.CreateUser(ctx, u))

		require.NoError(t, BackfillRoleBindings(ctx, s))

		assert.Equal(t, hubRoleGrantState{}, observeHubRoleGrants(t, s, u.ID),
			"invited %s placeholder must get no hub grants", role)
	}
}

// =============================================================================
// Startup super-admin reconciliation: demotion follows default_user_role and
// hub role grants are synced (design §5 D2)
// =============================================================================

// setupReconcileDemotion creates an anchor admin who stays in admin_emails
// (so the effect guard allows demotions) and a config-granted admin who was
// removed from admin_emails and is also in hub-members.
func setupReconcileDemotion(t *testing.T, s store.Store) (anchor, demoted *store.User) {
	t.Helper()
	anchor = setupHubRoleGrantState(t, s, "rc-anchor", store.UserRoleAdmin)
	demoted = setupHubRoleGrantState(t, s, "rc-demoted", "none")
	demoted.Role = store.UserRoleAdmin
	require.NoError(t, s.UpdateUser(context.Background(), demoted))
	createSystemBinding(t, s, demoted.ID, store.SystemRoleSuperAdmin, store.SystemReconcileCreatedBy)
	require.NoError(t, ensureHubMembershipTx(context.Background(), s, demoted.ID))
	return anchor, demoted
}

func TestReconcileSuperAdmin_DemotesToViewerDefault(t *testing.T) {
	_, s := testServer(t)
	ctx := context.Background()
	anchor, demoted := setupReconcileDemotion(t, s)

	safe, err := ReconcileSuperAdminBindings(ctx, s, []string{anchor.Email}, store.UserRoleViewer)
	require.NoError(t, err)
	assert.True(t, safe)

	u, err := s.GetUser(ctx, demoted.ID)
	require.NoError(t, err)
	assert.Equal(t, store.UserRoleViewer, u.Role)
	assert.Equal(t, hubRoleGrantState{HubViewerBindings: 1}, observeHubRoleGrants(t, s, demoted.ID),
		"demoted viewer: hub-viewer binding, no hub-members, no super-admin")
}

// TestNew_ReconcileDemotesToConfiguredDefaultRole pins the server.go wiring:
// New must hand ServerConfig.DefaultUserRole to the startup reconciler, so a
// config admin removed from admin_emails restarts as a viewer (with viewer
// grants) when default_user_role is viewer.
func TestNew_ReconcileDemotesToConfiguredDefaultRole(t *testing.T) {
	_, s := testServer(t)
	anchor, demoted := setupReconcileDemotion(t, s)

	cfg := DefaultServerConfig()
	cfg.AdminEmails = []string{anchor.Email}
	cfg.DefaultUserRole = store.UserRoleViewer
	_, err := newTestHubServer(t, cfg, s)
	require.NoError(t, err)

	u, err := s.GetUser(context.Background(), demoted.ID)
	require.NoError(t, err)
	assert.Equal(t, store.UserRoleViewer, u.Role)
	assert.Equal(t, hubRoleGrantState{HubViewerBindings: 1}, observeHubRoleGrants(t, s, demoted.ID))
}

func TestReconcileSuperAdmin_EmptyDefaultDemotesToMember(t *testing.T) {
	_, s := testServer(t)
	ctx := context.Background()
	anchor, demoted := setupReconcileDemotion(t, s)
	// A stale hub-viewer binding must also go when the user becomes a member.
	createSystemBinding(t, s, demoted.ID, store.SystemRoleHubViewer, store.SystemBackfillCreatedBy)

	_, err := ReconcileSuperAdminBindings(ctx, s, []string{anchor.Email}, "")
	require.NoError(t, err)

	u, err := s.GetUser(ctx, demoted.ID)
	require.NoError(t, err)
	assert.Equal(t, store.UserRoleMember, u.Role)
	assert.Equal(t, hubRoleGrantState{InHubMembers: true}, observeHubRoleGrants(t, s, demoted.ID))
}

func TestReconcileSuperAdmin_UIPromotedAdminNotDemoted(t *testing.T) {
	_, s := testServer(t)
	ctx := context.Background()
	anchor := setupHubRoleGrantState(t, s, "rc-anchor-ui", store.UserRoleAdmin)
	ui := setupHubRoleGrantState(t, s, "rc-ui-admin", "none")
	ui.Role = store.UserRoleAdmin
	require.NoError(t, s.UpdateUser(ctx, ui))
	createSystemBinding(t, s, ui.ID, store.SystemRoleSuperAdmin, store.AdminAPICreatedBy)

	_, err := ReconcileSuperAdminBindings(ctx, s, []string{anchor.Email}, store.UserRoleViewer)
	require.NoError(t, err)

	u, err := s.GetUser(ctx, ui.ID)
	require.NoError(t, err)
	assert.Equal(t, store.UserRoleAdmin, u.Role)
	assert.Equal(t, hubRoleGrantState{SuperAdminBinding: 1}, observeHubRoleGrants(t, s, ui.ID),
		"UI-promoted admin keeps role and grants are untouched")
}

func TestReconcileSuperAdmin_PromotionRemovesHubViewerBinding(t *testing.T) {
	_, s := testServer(t)
	ctx := context.Background()
	viewer := setupHubRoleGrantState(t, s, "rc-promoted", "none")
	viewer.Role = store.UserRoleViewer
	require.NoError(t, s.UpdateUser(ctx, viewer))
	require.NoError(t, syncHubRoleGrants(ctx, s, viewer.ID, store.UserRoleViewer, store.SystemBackfillCreatedBy))

	_, err := ReconcileSuperAdminBindings(ctx, s, []string{viewer.Email}, store.UserRoleViewer)
	require.NoError(t, err)

	u, err := s.GetUser(ctx, viewer.ID)
	require.NoError(t, err)
	assert.Equal(t, store.UserRoleAdmin, u.Role)
	assert.Equal(t, hubRoleGrantState{SuperAdminBinding: 1}, observeHubRoleGrants(t, s, viewer.ID))
}

func TestReconcileSuperAdmin_InvitedAdminDemotedGetsNoGrants(t *testing.T) {
	_, s := testServer(t)
	ctx := context.Background()
	anchor := setupHubRoleGrantState(t, s, "rc-anchor-inv", store.UserRoleAdmin)
	inv := &store.User{
		ID:     tid("rc-invited-admin"),
		Email:  "rc-invited-admin@example.com",
		Role:   store.UserRoleAdmin,
		Status: store.UserStatusInvited,
	}
	require.NoError(t, s.CreateUser(ctx, inv))

	_, err := ReconcileSuperAdminBindings(ctx, s, []string{anchor.Email}, store.UserRoleMember)
	require.NoError(t, err)

	assert.Equal(t, hubRoleGrantState{}, observeHubRoleGrants(t, s, inv.ID),
		"invited placeholder must get no hub grants from the reconciler")
}

// =============================================================================
// Cross-project visibility regression tests (with reconciled roles)
// =============================================================================

// TestPG1_CrossProjectVisibilityFixed verifies that after PG1 curates the
// hub-member role, the cross-project visibility vulnerability is closed.
// This is the counterpart to TestGolden_CrossProjectVisibilityRegression.
func TestPG1_CrossProjectVisibilityFixed(t *testing.T) {
	_, s := testServer(t)
	ctx := context.Background()

	// The hub-member role should NOT contain project.list or agent.list
	rd, err := s.GetRoleDefinitionByName(ctx, store.SystemRoleHubMember, store.RoleScopeSystem)
	require.NoError(t, err)

	permSet := make(map[string]bool, len(rd.Permissions))
	for _, p := range rd.Permissions {
		permSet[p] = true
	}

	assert.False(t, permSet["project.list"],
		"hub-member role in store MUST NOT contain project.list")
	assert.False(t, permSet["project.read"],
		"hub-member role in store MUST NOT contain project.read")
	assert.False(t, permSet["agent.list"],
		"hub-member role in store MUST NOT contain agent.list")
	assert.False(t, permSet["agent.read"],
		"hub-member role in store MUST NOT contain agent.read")
}

// TestPG1_HubMemberRoleBindingDecision verifies that the role binding for the
// hub-members group grants the curated permissions but NOT cross-project ones.
func TestPG1_HubMemberRoleBindingDecision(t *testing.T) {
	authz, s := authzTestSetup(t)
	ctx := context.Background()

	// Create a hub member user with a role binding
	userID := tid("pg1-member-test")
	createTestUserWithRole(t, s, userID, "pg1-member@test.com", "member", store.SystemRoleHubMember)

	user := NewAuthenticatedUser(userID, "pg1-member@test.com", "PG1 Member", "member", "api")

	// Should be able to read users (directory access via hub-member role)
	userReadReq := AuthzRequest{
		Principal:  principalContextForIdentity(user),
		Credential: credentialContextForIdentity(user),
		Resource:   Resource{Type: "user", ID: "some-user"},
		Action:     ActionRead,
		Permission: "user.read",
	}
	decision := authz.Decide(ctx, userReadReq)
	assert.True(t, decision.Allowed,
		"hub-member should be able to read users via role binding")

	// Should NOT be able to list all projects (cross-project visibility fix)
	projectListReq := AuthzRequest{
		Principal:  principalContextForIdentity(user),
		Credential: credentialContextForIdentity(user),
		Resource:   Resource{Type: "project", ID: "hub"},
		Action:     ActionList,
		Permission: "project.list",
	}
	decision = authz.Decide(ctx, projectListReq)
	assert.False(t, decision.Allowed,
		"hub-member should NOT be able to list all projects (PG1 fix)")

	// Should NOT be able to list all agents
	agentListReq := AuthzRequest{
		Principal:  principalContextForIdentity(user),
		Credential: credentialContextForIdentity(user),
		Resource:   Resource{Type: "agent", ID: "hub"},
		Action:     ActionList,
		Permission: "agent.list",
	}
	decision = authz.Decide(ctx, agentListReq)
	assert.False(t, decision.Allowed,
		"hub-member should NOT be able to list all agents (PG1 fix)")
}

// =============================================================================
// R2: Project-role permission cleanup tests
// =============================================================================

// agentSelfPermissions returns the set of agent-self credential permissions
// that should NOT appear in any project-scoped role intended for human users.
// These permissions are for agent identities acting on their own behalf.
func agentSelfPermissions() []string {
	return []string{
		"agent.status_update",
		"agent.log_append",
		"agent.token_refresh",
		"agent.identity_token",
		"agent.port_forward",
		"agent.notify",
	}
}

// hubLevelProjectPermissions returns permissions that target hub-level
// operations and are meaningless in a project-scoped role binding.
func hubLevelProjectPermissions() []string {
	return []string{
		"project.create",   // creates new projects at hub scope
		"project.clone",    // enforced against Resource{ID: "hub"}
		"project.register", // registers/creates projects from external sources
	}
}

// TestR2_ProjectOwnerExcludesAgentSelfPermissions verifies that project-owner
// does NOT contain agent-self credential permissions (status_update, log_append,
// token_refresh, identity_token, port_forward, notify). These belong to agent
// identities, not human project administrators.
func TestR2_ProjectOwnerExcludesAgentSelfPermissions(t *testing.T) {
	ownerPerms := projectOwnerPermissionIDs()
	permSet := make(map[string]bool, len(ownerPerms))
	for _, p := range ownerPerms {
		permSet[p] = true
	}

	for _, p := range agentSelfPermissions() {
		assert.False(t, permSet[p],
			"project-owner MUST NOT contain agent-self permission %s", p)
	}
}

// TestR2_ProjectAdminExcludesAgentSelfPermissions verifies the same for
// project-admin.
func TestR2_ProjectAdminExcludesAgentSelfPermissions(t *testing.T) {
	adminPerms := projectAdminPermissionIDs()
	permSet := make(map[string]bool, len(adminPerms))
	for _, p := range adminPerms {
		permSet[p] = true
	}

	for _, p := range agentSelfPermissions() {
		assert.False(t, permSet[p],
			"project-admin MUST NOT contain agent-self permission %s", p)
	}
}

// TestR2_ProjectScopedRolesExcludeHubLevelPermissions verifies that all three
// project-scoped built-in roles exclude hub-level operations (project.create,
// project.clone, project.register). These are enforced at hub scope and are
// meaningless/misleading in a role bound to one existing project.
func TestR2_ProjectScopedRolesExcludeHubLevelPermissions(t *testing.T) {
	roles := map[string][]string{
		"project-owner":  projectOwnerPermissionIDs(),
		"project-admin":  projectAdminPermissionIDs(),
		"project-member": projectMemberCuratedPermissionIDs(),
	}

	for roleName, perms := range roles {
		permSet := make(map[string]bool, len(perms))
		for _, p := range perms {
			permSet[p] = true
		}
		for _, p := range hubLevelProjectPermissions() {
			assert.False(t, permSet[p],
				"%s MUST NOT contain hub-level permission %s", roleName, p)
		}
	}
}

// TestR2_ProjectOwnerRetainsHumanAgentManagement verifies that project-owner
// still contains legitimate human control-plane permissions over agent
// resources.
func TestR2_ProjectOwnerRetainsHumanAgentManagement(t *testing.T) {
	ownerPerms := projectOwnerPermissionIDs()
	permSet := make(map[string]bool, len(ownerPerms))
	for _, p := range ownerPerms {
		permSet[p] = true
	}

	// Human agent-management permissions that MUST remain.
	humanAgentPerms := []string{
		"agent.create",
		"agent.delete",
		"agent.lifecycle",
		"agent.list",
		"agent.message",
		"agent.read",
		"agent.set_message_mode",
		"agent.stop_all",
		"agent.update",
	}
	for _, p := range humanAgentPerms {
		assert.True(t, permSet[p],
			"project-owner MUST retain human agent-management permission %s", p)
	}

	// R3: attach to another member's agent would expose
	// that member's user-scoped secrets. Owners reach their own agents via
	// relationship grants instead.
	assert.False(t, permSet["agent.attach"],
		"project-owner must NOT carry agent.attach (cross-member secret exposure)")
	// R5: forwarded ports are reachable project-wide.
	assert.True(t, permSet["agent.port_access"], "project-owner must carry agent.port_access")
}

// TestR2_ProjectMemberExcludesStopAllAndSkillCreate verifies the explicit
// user-requested removals from project-member.
func TestR2_ProjectMemberExcludesStopAllAndSkillCreate(t *testing.T) {
	memberPerms := projectMemberCuratedPermissionIDs()
	permSet := make(map[string]bool, len(memberPerms))
	for _, p := range memberPerms {
		permSet[p] = true
	}

	assert.False(t, permSet["agent.stop_all"],
		"project-member MUST NOT contain agent.stop_all (bulk stop is admin-level)")
	assert.False(t, permSet["skill.create"],
		"project-member MUST NOT contain skill.create (skill creation is admin/owner)")
}

// TestProjectRoleExactPermissionSets verifies the current exact permission sets
// for each project-scoped role. This is a regression guard: any
// permission addition or removal must be deliberate and reflected here.
func TestProjectRoleExactPermissionSets(t *testing.T) {
	tests := []struct {
		name  string
		perms []string
		want  []string
	}{
		{
			name:  "project-owner",
			perms: projectOwnerPermissionIDs(),
			want: []string{
				"artifact.create", "artifact.read", "artifact.request_review", "artifact.steward",
				"agent.create", "agent.delete", "agent.lifecycle", "agent.list",
				"agent.message", "agent.port_access", "agent.read",
				"agent.set_message_mode", "agent.stop_all", "agent.update",
				"agent.delegation.credential.revoke", "agent.delegation.list",
				"agent.delegation.read", "agent.delegation.revoke",
				"gcp_service_account.assign",
				"github_trigger.comment", "github_trigger.configure",
				"harness_config.create", "harness_config.delete",
				"harness_config.list", "harness_config.read", "harness_config.update",
				"project.chat_post", "project.delete", "project.list", "project.manage", "project.manage_message_policies", "project.manage_system_one_instances", "project.manage_visitors",
				"project.read", "project.read_message_policies", "project.secret_read", "project.set_messaging_policy", "project.test_message_policies", "project.trajectory.force_delete", "project.trajectory.read", "project.update",
				"scheduled_event.create", "scheduled_event.delete",
				"scheduled_event.list", "scheduled_event.read", "scheduled_event.update",
				"skill.create", "skill.delete", "skill.list", "skill.read",
				"skill.register", "skill.update",
				"system_one.evaluate",
				"template.create", "template.delete", "template.list",
				"template.read", "template.update",
				"trigger.chat_manage", "trigger.create", "trigger.delete", "trigger.list",
				"trigger.react_as_agent", "trigger.read", "trigger.update",
				"webhook_endpoint.create", "webhook_endpoint.delete",
				"webhook_endpoint.list", "webhook_endpoint.read",
				"webhook_endpoint.send", "webhook_endpoint.update",
			},
		},
		{
			name:  "project-admin",
			perms: projectAdminPermissionIDs(),
			want: []string{
				"artifact.create", "artifact.read", "artifact.request_review",
				"agent.create", "agent.lifecycle", "agent.list",
				"agent.message", "agent.port_access", "agent.read",
				"agent.stop_all", "agent.update",
				"agent.delegation.credential.revoke", "agent.delegation.list",
				"agent.delegation.read", "agent.delegation.revoke",
				"gcp_service_account.assign",
				"github_trigger.comment", "github_trigger.configure",
				"harness_config.create",
				"harness_config.list", "harness_config.read", "harness_config.update",
				"project.chat_post", "project.list", "project.manage", "project.manage_message_policies", "project.manage_system_one_instances", "project.manage_visitors",
				"project.read", "project.read_message_policies", "project.secret_read", "project.test_message_policies", "project.trajectory.force_delete", "project.trajectory.read", "project.update",
				"scheduled_event.create",
				"scheduled_event.list", "scheduled_event.read", "scheduled_event.update",
				"skill.create", "skill.list", "skill.read",
				"skill.register", "skill.update",
				"system_one.evaluate",
				"template.create", "template.list",
				"template.read", "template.update",
				"trigger.chat_manage", "trigger.create", "trigger.list", "trigger.react_as_agent", "trigger.read", "trigger.update",
				"webhook_endpoint.create", "webhook_endpoint.list", "webhook_endpoint.read",
				"webhook_endpoint.send", "webhook_endpoint.update",
			},
		},
		{
			name:  "project-member",
			perms: projectMemberCuratedPermissionIDs(),
			want: []string{
				"artifact.create", "artifact.read", "artifact.request_review",
				"agent.create", "agent.list", "agent.read",
				"gcp_service_account.assign",
				"github_trigger.comment",
				"harness_config.create", "harness_config.list", "harness_config.read",
				"project.chat_post", "project.list", "project.read", "project.read_message_policies", "project.test_message_policies",
				"scheduled_event.create", "scheduled_event.list", "scheduled_event.read",
				"skill.list", "skill.read",
				"system_one.evaluate",
				"template.create", "template.list", "template.read",
				"trigger.create", "trigger.list", "trigger.read",
				"webhook_endpoint.create", "webhook_endpoint.list", "webhook_endpoint.read",
				"webhook_endpoint.send",
			},
		},
		{
			name:  "project-visitor",
			perms: projectVisitorPermissionIDs(),
			want:  []string{"agent.list", "agent.message", "agent.read"},
		},
		{
			// project-viewer (ptone/scion#5519): reads; no
			// project.chat_post, agent.create or agent.message.
			name:  "project-viewer",
			perms: projectViewerPermissionIDs(),
			want:  []string{"agent.list", "agent.read", "project.list", "project.read", "project.read_message_policies"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.ElementsMatch(t, tt.want, tt.perms,
				"%s exact permission set mismatch", tt.name)
		})
	}
}

// TestProjectRoleRevisions verifies the current revision of each project role.
func TestProjectRoleRevisions(t *testing.T) {
	wantRevisions := map[string]int{
		store.ProjectRoleOwner:   24,
		store.ProjectRoleAdmin:   22,
		store.ProjectRoleMember:  13,
		store.ProjectRoleVisitor: 1,
		store.ProjectRoleViewer:  2,
	}
	for _, role := range BuiltInRoles() {
		if role.ScopeType != store.RoleScopeProject {
			continue
		}
		assert.Equal(t, wantRevisions[role.Name], role.Revision,
			"project-scoped role %s revision mismatch", role.Name)
	}
}

// TestProjectRoleReconciliationConverges verifies that startup
// reconciliation updates existing project-scoped role definitions to the
// current permission sets and revisions.
func TestProjectRoleReconciliationConverges(t *testing.T) {
	_, s := testServer(t)
	ctx := context.Background()

	projectRoles := []struct {
		name        string
		revision    int
		permissions func() []string
	}{
		{store.ProjectRoleOwner, 24, projectOwnerPermissionIDs},
		{store.ProjectRoleAdmin, 22, projectAdminPermissionIDs},
		{store.ProjectRoleMember, 13, projectMemberCuratedPermissionIDs},
		{store.ProjectRoleVisitor, 1, projectVisitorPermissionIDs},
		{store.ProjectRoleViewer, 2, projectViewerPermissionIDs},
	}

	for _, pr := range projectRoles {
		rd, err := s.GetRoleDefinitionByName(ctx, pr.name, store.RoleScopeProject)
		require.NoError(t, err, "role %s should exist after reconciliation", pr.name)

		expectedPerms := pr.permissions()
		assert.ElementsMatch(t, expectedPerms, rd.Permissions,
			"role %s in store should match its code-declared permission set", pr.name)

		// Verify revision marker was recorded
		marker := getAppliedBuiltInRoleMarker(ctx, s, pr.name)
		assert.Equal(t, pr.revision, marker.Revision,
			"role %s revision marker mismatch", pr.name)
		assert.Equal(t, permListHash(expectedPerms), marker.PermHash,
			"role %s perm hash should match", pr.name)
	}
}

// TestProjectRoleReconciliationUpdatesStaleMember verifies that running
// reconciliation against a store with the original project-member permissions
// converges it to the current curated set.
func TestProjectRoleReconciliationUpdatesStaleMember(t *testing.T) {
	_, s := testServer(t)
	ctx := context.Background()

	// Simulate a pre-R2 project-member with the old permissions (including
	// agent.stop_all, skill.create, project.create).
	rd, err := s.GetRoleDefinitionByName(ctx, store.ProjectRoleMember, store.RoleScopeProject)
	require.NoError(t, err)

	stalePerms := []string{
		"agent.create", "agent.list", "agent.message", "agent.read",
		"agent.stop_all", // should be removed by R2
		"harness_config.create", "harness_config.list", "harness_config.read",
		"project.create", // should be removed by R2
		"project.list", "project.read",
		"scheduled_event.create", "scheduled_event.list", "scheduled_event.read",
		"skill.create", // should be removed by R2
		"skill.list", "skill.read",
		"template.create", "template.list", "template.read",
	}
	require.NoError(t, s.UpdateSystemRoleDefinitionPermissions(ctx, rd.ID, stalePerms))

	// Reset the marker to revision 1 (pre-R2)
	staleMarker := builtInRoleMarker{Revision: 1, PermHash: permListHash(stalePerms)}
	recordBuiltInRoleMarker(ctx, s, store.ProjectRoleMember, staleMarker)

	// Run reconciliation
	reconcileBuiltInRoles(ctx, s)

	// Verify convergence
	rd, err = s.GetRoleDefinitionByName(ctx, store.ProjectRoleMember, store.RoleScopeProject)
	require.NoError(t, err)

	expectedPerms := projectMemberCuratedPermissionIDs()
	assert.ElementsMatch(t, expectedPerms, rd.Permissions,
		"project-member should converge to the current permission set after reconciliation")

	// Verify the removed permissions are gone
	permSet := make(map[string]bool, len(rd.Permissions))
	for _, p := range rd.Permissions {
		permSet[p] = true
	}
	assert.False(t, permSet["agent.stop_all"], "agent.stop_all should be removed after convergence")
	assert.False(t, permSet["agent.message"], "agent.message should be removed after convergence")
	assert.False(t, permSet["skill.create"], "skill.create should be removed after convergence")
	assert.False(t, permSet["project.create"], "project.create should be removed after convergence")
}

// TestR2_ProjectOwnerDelegationCeiling verifies that a project-owner can
// delegate (assign) the project-admin and project-member roles, and that the
// delegation ceiling correctly reflects the R2 cleanup — removed permissions
// cannot be delegated.
func TestR2_ProjectOwnerDelegationCeiling(t *testing.T) {
	authz, s := authzTestSetup(t)
	ctx := context.Background()

	projectID := tid("r2-delegation-project")
	userID := tid("r2-delegation-owner")
	createDelegateTestProject(t, s, projectID, "r2-test", userID)
	createTestUserWithProjectRole(t, s, userID, "owner@test.com", projectID, store.ProjectRoleOwner)

	user := NewAuthenticatedUser(userID, "owner@test.com", "Owner", "member", "api")

	// Owner should be able to delegate project-admin
	adminRD, err := s.GetRoleDefinitionByName(ctx, store.ProjectRoleAdmin, store.RoleScopeProject)
	require.NoError(t, err)

	decision := authz.CanDelegate(ctx, user, GrantDescriptor{
		Type:             GrantTypeRoleBinding,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          projectID,
		RoleDefinitionID: adminRD.ID,
	})
	assert.True(t, decision.Allowed,
		"project-owner should be able to delegate project-admin (subset of owner perms)")

	// Owner should be able to delegate project-member
	memberRD, err := s.GetRoleDefinitionByName(ctx, store.ProjectRoleMember, store.RoleScopeProject)
	require.NoError(t, err)

	decision = authz.CanDelegate(ctx, user, GrantDescriptor{
		Type:             GrantTypeRoleBinding,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          projectID,
		RoleDefinitionID: memberRD.ID,
	})
	assert.True(t, decision.Allowed,
		"project-owner should be able to delegate project-member")
}

// TestR2_ProjectAdminCannotDelegateRemovedPermissions verifies that a
// project-admin cannot delegate a custom role containing permissions that were
// removed from project-admin in R2 (e.g. agent-self permissions).
func TestR2_ProjectAdminCannotDelegateRemovedPermissions(t *testing.T) {
	authz, s := authzTestSetup(t)
	ctx := context.Background()

	projectID := tid("r2-admin-ceiling-project")
	userID := tid("r2-admin-ceiling-user")
	createDelegateTestProject(t, s, projectID, "r2-admin-test", userID)
	createTestUserWithProjectRole(t, s, userID, "admin@test.com", projectID, store.ProjectRoleAdmin)

	user := NewAuthenticatedUser(userID, "admin@test.com", "Admin", "member", "api")

	// A custom role containing agent-self permissions should fail delegation
	// because project-admin no longer holds those permissions.
	decision := authz.CanDelegate(ctx, user, GrantDescriptor{
		Type:            GrantTypeRoleBinding,
		ScopeType:       store.RoleScopeProject,
		ScopeID:         projectID,
		RolePermissions: []string{"agent.status_update", "agent.log_append"},
	})
	assert.False(t, decision.Allowed,
		"project-admin should NOT be able to delegate agent-self permissions (removed in R2)")
}

// TestR2_EffectiveGrantsProjectMember verifies that a project-member user
// gets the correct effective grants after R2 cleanup — specifically, that
// removed permissions do NOT produce positive authorization decisions.
func TestR2_EffectiveGrantsProjectMember(t *testing.T) {
	authz, s := authzTestSetup(t)
	ctx := context.Background()

	projectID := tid("r2-grants-project")
	userID := tid("r2-grants-member")
	createDelegateTestProject(t, s, projectID, "r2-grants-test", userID)
	createTestUserWithProjectRole(t, s, userID, "member@test.com", projectID, store.ProjectRoleMember)

	user := NewAuthenticatedUser(userID, "member@test.com", "Member", "member", "api")

	// For project-scoped checks, projectIDForResource derives the project ID:
	//  - Resource{Type: "project", ID: projectID} → projectID
	//  - Resource{Type: "agent", ParentType: "project", ParentID: projectID} → projectID
	projectResource := Resource{Type: "project", ID: projectID}
	agentResource := Resource{Type: "agent", ID: "some-agent", ParentType: "project", ParentID: projectID}

	// Permissions that SHOULD be granted
	allowedPerms := []struct {
		resource   Resource
		action     Action
		permission string
	}{
		{agentResource, ActionCreate, "agent.create"},
		{agentResource, ActionRead, "agent.read"},
		{agentResource, ActionList, "agent.list"},
		{projectResource, ActionRead, "project.read"},
	}
	for _, tc := range allowedPerms {
		decision := authz.Decide(ctx, AuthzRequest{
			Principal:  principalContextForIdentity(user),
			Credential: credentialContextForIdentity(user),
			Resource:   tc.resource,
			Action:     tc.action,
			Permission: tc.permission,
		})
		assert.True(t, decision.Allowed,
			"project-member should have %s", tc.permission)
	}

	// Permissions that should be DENIED after R2 cleanup
	deniedPerms := []struct {
		resource   Resource
		action     Action
		permission string
	}{
		{agentResource, ActionStopAll, "agent.stop_all"},
		{Resource{Type: "skill", ID: "some-skill", ParentType: "project", ParentID: projectID}, ActionCreate, "skill.create"},
		{projectResource, ActionCreate, "project.create"},
	}
	for _, tc := range deniedPerms {
		decision := authz.Decide(ctx, AuthzRequest{
			Principal:  principalContextForIdentity(user),
			Credential: credentialContextForIdentity(user),
			Resource:   tc.resource,
			Action:     tc.action,
			Permission: tc.permission,
		})
		assert.False(t, decision.Allowed,
			"project-member should NOT have %s after R2 cleanup", tc.permission)
	}
}

// =============================================================================
// syncHubRoleGrants: hub-level grants follow User.Role (design §5.D)
// =============================================================================

// setupHubRoleGrantState creates a user whose hub-level grants match the
// given starting role: "none" (no grants), "member" (hub-members group),
// "viewer" (hub-viewer binding) or "admin" (super-admin binding plus
// hub-members membership, as for a member who was promoted).
func setupHubRoleGrantState(t *testing.T, s store.Store, name, from string) *store.User {
	t.Helper()
	ctx := context.Background()

	role := from
	if from == "none" {
		role = store.UserRoleMember
	}
	u := &store.User{
		ID:          tid(name),
		Email:       name + "@example.com",
		DisplayName: name,
		Role:        role,
		Status:      store.UserStatusActive,
	}
	require.NoError(t, s.CreateUser(ctx, u))

	createBinding := func(roleName string) {
		rd, err := s.GetRoleDefinitionByName(ctx, roleName, store.RoleScopeSystem)
		require.NoError(t, err)
		_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
			RoleDefinitionID: rd.ID,
			PrincipalType:    store.RoleBindingPrincipalUser,
			PrincipalID:      u.ID,
			ScopeType:        store.RoleScopeSystem,
			CreatedBy:        store.SystemBackfillCreatedBy,
		})
		require.NoError(t, err)
	}

	switch from {
	case "none":
	case store.UserRoleMember:
		require.NoError(t, ensureHubMembershipTx(ctx, s, u.ID))
	case store.UserRoleViewer:
		createBinding(store.SystemRoleHubViewer)
	case store.UserRoleAdmin:
		createBinding(store.SystemRoleSuperAdmin)
		require.NoError(t, ensureHubMembershipTx(ctx, s, u.ID))
	default:
		t.Fatalf("unknown starting state %q", from)
	}
	return u
}

func TestSyncHubRoleGrants_Matrix(t *testing.T) {
	froms := []string{"none", store.UserRoleMember, store.UserRoleViewer, store.UserRoleAdmin}
	tos := []string{store.UserRoleMember, store.UserRoleViewer, store.UserRoleAdmin}

	for _, from := range froms {
		for _, to := range tos {
			t.Run(fmt.Sprintf("%s_to_%s", from, to), func(t *testing.T) {
				_, s := testServer(t)
				ctx := context.Background()

				u := setupHubRoleGrantState(t, s, "sync-"+from+"-"+to, from)
				before := observeHubRoleGrants(t, s, u.ID)

				var want hubRoleGrantState
				switch to {
				case store.UserRoleMember:
					want = hubRoleGrantState{InHubMembers: true, HubViewerBindings: 0}
				case store.UserRoleViewer:
					want = hubRoleGrantState{InHubMembers: false, HubViewerBindings: 1}
				case store.UserRoleAdmin:
					// hub-members membership is left as-is for admins.
					want = hubRoleGrantState{InHubMembers: before.InHubMembers, HubViewerBindings: 0}
				}
				// The super-admin binding is never touched by the helper.
				want.SuperAdminBinding = before.SuperAdminBinding

				require.NoError(t, syncHubRoleGrants(ctx, s, u.ID, to, store.AdminAPICreatedBy))
				assert.Equal(t, want, observeHubRoleGrants(t, s, u.ID), "after first sync")

				// Idempotent: repeated calls converge on the same state.
				require.NoError(t, syncHubRoleGrants(ctx, s, u.ID, to, store.AdminAPICreatedBy))
				require.NoError(t, syncHubRoleGrants(ctx, s, u.ID, to, store.SystemReconcileCreatedBy))
				assert.Equal(t, want, observeHubRoleGrants(t, s, u.ID), "after repeated sync")
			})
		}
	}
}

func TestSyncHubRoleGrants_ViewerBindingProvenance(t *testing.T) {
	_, s := testServer(t)
	ctx := context.Background()

	u := setupHubRoleGrantState(t, s, "sync-provenance", "none")
	require.NoError(t, syncHubRoleGrants(ctx, s, u.ID, store.UserRoleViewer, store.AdminAPICreatedBy))

	rd, err := s.GetRoleDefinitionByName(ctx, store.SystemRoleHubViewer, store.RoleScopeSystem)
	require.NoError(t, err)
	bindings, err := s.ListRoleBindingsForPrincipal(ctx, store.RoleBindingPrincipalUser, u.ID)
	require.NoError(t, err)
	var found bool
	for _, b := range bindings {
		if b.RoleDefinitionID == rd.ID && b.ScopeType == store.RoleScopeSystem {
			found = true
			assert.Equal(t, store.AdminAPICreatedBy, b.CreatedBy)
			assert.Equal(t, "", b.ScopeID)
		}
	}
	assert.True(t, found, "hub-viewer binding should exist")
}

// createTimeLimitedHubViewerBinding seeds a hub-viewer binding with the given
// lifecycle window for the user.
func createTimeLimitedHubViewerBinding(t *testing.T, s store.Store, userID string, notBefore, expiresAt *time.Time) *store.RoleBinding {
	t.Helper()
	ctx := context.Background()
	rd, err := s.GetRoleDefinitionByName(ctx, store.SystemRoleHubViewer, store.RoleScopeSystem)
	require.NoError(t, err)
	b, err := s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: rd.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      userID,
		ScopeType:        store.RoleScopeSystem,
		CreatedBy:        store.SystemBackfillCreatedBy,
		NotBefore:        notBefore,
		ExpiresAt:        expiresAt,
	})
	require.NoError(t, err)
	return b
}

func hubViewerBindingLifecycles() map[string]func() (*time.Time, *time.Time) {
	return map[string]func() (*time.Time, *time.Time){
		"expired": func() (*time.Time, *time.Time) {
			past := time.Now().Add(-time.Hour)
			return nil, &past
		},
		"scheduled": func() (*time.Time, *time.Time) {
			future := time.Now().Add(time.Hour)
			return &future, nil
		},
		"active_time_limited": func() (*time.Time, *time.Time) {
			future := time.Now().Add(time.Hour)
			return nil, &future
		},
	}
}

// TestSyncHubRoleGrants_ViewerReplacesTimeLimitedBinding verifies that the
// viewer role (permanent) is backed by an unconditional hub-viewer binding:
// expired, scheduled and active-but-expiring bindings are all replaced.
func TestSyncHubRoleGrants_ViewerReplacesTimeLimitedBinding(t *testing.T) {
	for name, window := range hubViewerBindingLifecycles() {
		t.Run(name, func(t *testing.T) {
			_, s := testServer(t)
			ctx := context.Background()

			u := setupHubRoleGrantState(t, s, "sync-tl-"+name, "none")
			nb, exp := window()
			stale := createTimeLimitedHubViewerBinding(t, s, u.ID, nb, exp)

			require.NoError(t, syncHubRoleGrants(ctx, s, u.ID, store.UserRoleViewer, store.AdminAPICreatedBy))
			// Idempotent once unconditional.
			require.NoError(t, syncHubRoleGrants(ctx, s, u.ID, store.UserRoleViewer, store.AdminAPICreatedBy))

			rd, err := s.GetRoleDefinitionByName(ctx, store.SystemRoleHubViewer, store.RoleScopeSystem)
			require.NoError(t, err)
			bindings, err := s.ListRoleBindingsForPrincipal(ctx, store.RoleBindingPrincipalUser, u.ID)
			require.NoError(t, err)
			var count int
			for _, b := range bindings {
				if b.RoleDefinitionID != rd.ID || b.ScopeType != store.RoleScopeSystem {
					continue
				}
				count++
				assert.NotEqual(t, stale.ID, b.ID, "time-limited binding should have been replaced")
				assert.Nil(t, b.NotBefore, "replacement binding should be unconditional")
				assert.Nil(t, b.ExpiresAt, "replacement binding should be unconditional")
				assert.Equal(t, store.AdminAPICreatedBy, b.CreatedBy)
			}
			assert.Equal(t, 1, count)
		})
	}
}

// TestSyncHubRoleGrants_NonViewerRemovesTimeLimitedBinding verifies that
// member and admin remove hub-viewer bindings in every lifecycle state.
func TestSyncHubRoleGrants_NonViewerRemovesTimeLimitedBinding(t *testing.T) {
	for name, window := range hubViewerBindingLifecycles() {
		for _, to := range []string{store.UserRoleMember, store.UserRoleAdmin} {
			t.Run(name+"_to_"+to, func(t *testing.T) {
				_, s := testServer(t)
				ctx := context.Background()

				u := setupHubRoleGrantState(t, s, "sync-rm-"+name+"-"+to, "none")
				nb, exp := window()
				createTimeLimitedHubViewerBinding(t, s, u.ID, nb, exp)
				require.Equal(t, 1, observeHubRoleGrants(t, s, u.ID).HubViewerBindings)

				require.NoError(t, syncHubRoleGrants(ctx, s, u.ID, to, store.AdminAPICreatedBy))
				assert.Equal(t, 0, observeHubRoleGrants(t, s, u.ID).HubViewerBindings)
			})
		}
	}
}

func TestSyncHubRoleGrants_UnsupportedRole(t *testing.T) {
	_, s := testServer(t)
	ctx := context.Background()

	u := setupHubRoleGrantState(t, s, "sync-bogus", store.UserRoleMember)
	before := observeHubRoleGrants(t, s, u.ID)

	for _, role := range []string{"", "bogus", "superuser"} {
		err := syncHubRoleGrants(ctx, s, u.ID, role, store.AdminAPICreatedBy)
		assert.Error(t, err, "role %q should be rejected", role)
	}
	assert.Equal(t, before, observeHubRoleGrants(t, s, u.ID), "unsupported role must not change grants")
}

// TestSyncHubRoleGrants_ExistingMemberInTxDeletesViewerBinding is the
// end-to-end regression test for ptone/scion#11439: when a user is already a
// member of hub-members and also carries a hub-viewer role binding, calling
// syncHubRoleGrants(member) inside WithTx must not poison the transaction on
// PostgreSQL (SQLSTATE 25P02), so deleteHubViewerBindingsTx commits cleanly.
// Runs on SQLite by default and on PostgreSQL under -tags integration with
// SCION_TEST_POSTGRES_URL set.
func TestSyncHubRoleGrants_ExistingMemberInTxDeletesViewerBinding(t *testing.T) {
	_, s := testServerWithStore(t, entadapter.NewCompositeStore(enttest.NewClient(t)))
	ctx := context.Background()

	u := setupHubRoleGrantState(t, s, "sync-existing-member-tx", store.UserRoleMember)
	// Also give the user a stale hub-viewer binding so deleteHubViewerBindingsTx
	// must execute a DELETE in the same transaction after ensureHubMembershipTx.
	viewerRD, err := s.GetRoleDefinitionByName(ctx, store.SystemRoleHubViewer, store.RoleScopeSystem)
	require.NoError(t, err)
	_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: viewerRD.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      u.ID,
		ScopeType:        store.RoleScopeSystem,
		CreatedBy:        store.SystemBackfillCreatedBy,
	})
	require.NoError(t, err)
	require.Equal(t, hubRoleGrantState{InHubMembers: true, HubViewerBindings: 1}, observeHubRoleGrants(t, s, u.ID))

	err = s.WithTx(ctx, func(tx store.Store) error {
		return syncHubRoleGrants(ctx, tx, u.ID, store.UserRoleMember, store.AdminAPICreatedBy)
	})
	require.NoError(t, err, "syncHubRoleGrants inside WithTx must not abort on existing hub-members membership")

	assert.Equal(t, hubRoleGrantState{InHubMembers: true, HubViewerBindings: 0}, observeHubRoleGrants(t, s, u.ID))
}

// TestCreateRoleBindingTxCallers_DuplicateInTxDoesNotPoisonTransaction is the
// end-to-end hub regression test for ptone/scion#11520: when a user already
// holds a role binding and an idempotent WithTx caller invokes
// CreateRoleBinding and ignores store.ErrAlreadyExists, the duplicate must not
// poison the transaction on PostgreSQL (SQLSTATE 25P02), so subsequent
// statements in the same transaction commit cleanly.
// Runs on SQLite by default and on PostgreSQL under -tags integration with
// SCION_TEST_POSTGRES_URL set.
func TestCreateRoleBindingTxCallers_DuplicateInTxDoesNotPoisonTransaction(t *testing.T) {
	srv, s := testServerWithStore(t, entadapter.NewCompositeStore(enttest.NewClient(t)))
	ctx := context.Background()

	t.Run("createSuperAdminBindingTx", func(t *testing.T) {
		u := setupHubRoleGrantState(t, s, "dup-superadmin-tx", store.UserRoleMember)

		superRD, err := s.GetRoleDefinitionByName(ctx, store.SystemRoleSuperAdmin, store.RoleScopeSystem)
		require.NoError(t, err)
		existingSuper, err := s.CreateRoleBinding(ctx, &store.RoleBinding{
			RoleDefinitionID: superRD.ID,
			PrincipalType:    store.RoleBindingPrincipalUser,
			PrincipalID:      u.ID,
			ScopeType:        store.RoleScopeSystem,
			CreatedBy:        store.SystemReconcileCreatedBy,
		})
		require.NoError(t, err)

		// Give the user a stale hub-viewer binding so syncHubRoleGrants must
		// execute a DELETE in the same transaction after createSuperAdminBindingTx.
		viewerRD, err := s.GetRoleDefinitionByName(ctx, store.SystemRoleHubViewer, store.RoleScopeSystem)
		require.NoError(t, err)
		_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
			RoleDefinitionID: viewerRD.ID,
			PrincipalType:    store.RoleBindingPrincipalUser,
			PrincipalID:      u.ID,
			ScopeType:        store.RoleScopeSystem,
			CreatedBy:        store.SystemBackfillCreatedBy,
		})
		require.NoError(t, err)
		require.Equal(t, hubRoleGrantState{InHubMembers: true, HubViewerBindings: 1, SuperAdminBinding: 1}, observeHubRoleGrants(t, s, u.ID))

		err = s.WithTx(ctx, func(tx store.Store) error {
			if err := srv.createSuperAdminBindingTx(ctx, tx, u.ID, superRD); err != nil {
				return err
			}
			return syncHubRoleGrants(ctx, tx, u.ID, store.UserRoleAdmin, store.AdminAPICreatedBy)
		})
		require.NoError(t, err, "createSuperAdminBindingTx inside WithTx must not abort on existing binding")

		assert.Equal(t, hubRoleGrantState{InHubMembers: true, HubViewerBindings: 0, SuperAdminBinding: 1}, observeHubRoleGrants(t, s, u.ID))
		gotSuper, err := s.GetRoleBinding(ctx, existingSuper.ID)
		require.NoError(t, err)
		assert.Equal(t, store.SystemReconcileCreatedBy, gotSuper.CreatedBy)
	})

	t.Run("createProjectOwnerRoleBindingTx", func(t *testing.T) {
		u := setupHubRoleGrantState(t, s, "dup-project-owner-tx", store.UserRoleMember)

		projectID := uuid.NewString()
		require.NoError(t, s.CreateProject(ctx, &store.Project{
			ID:        projectID,
			Name:      "Dup Owner Hub Project",
			Slug:      "dup-owner-hub-project",
			CreatedBy: u.ID,
			Created:   time.Now().UTC(),
			Updated:   time.Now().UTC(),
		}))

		ownerRD, err := s.GetRoleDefinitionByName(ctx, store.ProjectRoleOwner, store.RoleScopeProject)
		require.NoError(t, err)
		existingOwner, err := s.CreateRoleBinding(ctx, &store.RoleBinding{
			RoleDefinitionID: ownerRD.ID,
			PrincipalType:    store.RoleBindingPrincipalUser,
			PrincipalID:      u.ID,
			ScopeType:        store.RoleScopeProject,
			ScopeID:          projectID,
			CreatedBy:        "initial-seed",
		})
		require.NoError(t, err)

		// Also create a custom binding to delete in the same transaction after
		// createProjectOwnerRoleBindingTx hits ErrAlreadyExists.
		viewerRD, err := s.GetRoleDefinitionByName(ctx, store.SystemRoleHubViewer, store.RoleScopeSystem)
		require.NoError(t, err)
		followUpTarget, err := s.CreateRoleBinding(ctx, &store.RoleBinding{
			RoleDefinitionID: viewerRD.ID,
			PrincipalType:    store.RoleBindingPrincipalUser,
			PrincipalID:      u.ID,
			ScopeType:        store.RoleScopeSystem,
			CreatedBy:        store.SystemBackfillCreatedBy,
		})
		require.NoError(t, err)

		err = s.WithTx(ctx, func(tx store.Store) error {
			if err := srv.createProjectOwnerRoleBindingTx(ctx, tx, projectID, u.ID); err != nil {
				return err
			}
			return tx.DeleteRoleBinding(ctx, followUpTarget.ID)
		})
		require.NoError(t, err, "createProjectOwnerRoleBindingTx inside WithTx must not abort on existing binding")

		_, err = s.GetRoleBinding(ctx, followUpTarget.ID)
		assert.ErrorIs(t, err, store.ErrNotFound, "subsequent write in the same tx must commit")

		gotOwner, err := s.GetRoleBinding(ctx, existingOwner.ID)
		require.NoError(t, err)
		assert.Equal(t, "initial-seed", gotOwner.CreatedBy)
	})
}

func TestNormalizedDefaultRole(t *testing.T) {
	for in, want := range map[string]string{
		"":                   store.UserRoleMember,
		store.UserRoleMember: store.UserRoleMember,
		store.UserRoleViewer: store.UserRoleViewer,
		store.UserRoleAdmin:  store.UserRoleMember,
		"Viewer":             store.UserRoleMember,
		"not-a-role":         store.UserRoleMember,
	} {
		assert.Equal(t, want, normalizedDefaultRole(in), "input %q", in)
	}
}

// TestR5_ReconciliationGrantsPortAccessToExistingOwnersAndAdmins simulates a
// hub that last applied revision 4 of project-owner/project-admin (no
// agent.port_access) and verifies that startup reconciliation upgrades the
// stored roles, so an existing owner binding can open a member's ports
// without any re-binding. project-member is left without port access.
func TestR5_ReconciliationGrantsPortAccessToExistingOwnersAndAdmins(t *testing.T) {
	authz, s := authzTestSetup(t)
	ctx := context.Background()

	without := func(perms []string, drop string) []string {
		out := make([]string, 0, len(perms))
		for _, p := range perms {
			if p != drop {
				out = append(out, p)
			}
		}
		return out
	}
	r4 := map[string][]string{
		store.ProjectRoleOwner: without(projectOwnerPermissionIDs(), "agent.port_access"),
		store.ProjectRoleAdmin: without(projectAdminPermissionIDs(), "agent.port_access"),
	}
	for name, perms := range r4 {
		rd, err := s.GetRoleDefinitionByName(ctx, name, store.RoleScopeProject)
		require.NoError(t, err)
		require.NoError(t, s.UpdateSystemRoleDefinitionPermissions(ctx, rd.ID, perms))
		recordBuiltInRoleMarker(ctx, s, name, builtInRoleMarker{Revision: 4, PermHash: permListHash(perms)})
	}

	projectID := tid("r5-port-project")
	ownerID := tid("r5-port-owner")
	adminID := tid("r5-port-admin")
	memberID := tid("r5-port-member")
	createDelegateTestProject(t, s, projectID, "r5-port", ownerID)
	createTestUserWithProjectRole(t, s, ownerID, "r5-owner@test.com", projectID, store.ProjectRoleOwner)
	createTestUserWithProjectRole(t, s, adminID, "r5-admin@test.com", projectID, store.ProjectRoleAdmin)
	createTestUserWithProjectRole(t, s, memberID, "r5-member@test.com", projectID, store.ProjectRoleMember)

	memberAgent := Resource{
		Type: "agent", ID: tid("r5-member-agent"), OwnerID: memberID,
		ParentType: "project", ParentID: projectID, Ancestry: []string{memberID},
	}
	callers := map[string]UserIdentity{
		store.ProjectRoleOwner: NewAuthenticatedUser(ownerID, "r5-owner@test.com", "Owner", "member", "api"),
		store.ProjectRoleAdmin: NewAuthenticatedUser(adminID, "r5-admin@test.com", "Admin", "member", "api"),
	}
	for name, caller := range callers {
		d := authz.CheckAccess(ctx, caller, memberAgent, ActionPortAccess)
		require.False(t, d.Allowed, "precondition: %s at revision 4 must lack port access: %s", name, d.Reason)
	}

	reconcileBuiltInRoles(ctx, s)

	for name, caller := range callers {
		rd, err := s.GetRoleDefinitionByName(ctx, name, store.RoleScopeProject)
		require.NoError(t, err)
		assert.Contains(t, rd.Permissions, "agent.port_access", "%s should carry agent.port_access after reconciliation", name)
		assert.NotContains(t, rd.Permissions, "agent.attach", "%s must still lack agent.attach", name)
		// R5 granted agent.port_access; the marker advances to the role's
		// current revision.
		assert.Equal(t, builtInRoleRevision(t, name), getAppliedBuiltInRoleMarker(ctx, s, name).Revision, "%s marker should advance to the current revision", name)

		d := authz.CheckAccess(ctx, caller, memberAgent, ActionPortAccess)
		assert.True(t, d.Allowed, "%s should open a member's ports after reconciliation: %s", name, d.Reason)
		d = authz.CheckAccess(ctx, caller, memberAgent, ActionAttach)
		assert.False(t, d.Allowed, "%s must not attach to a member's agent: %s", name, d.Reason)
	}

	member := NewAuthenticatedUser(memberID, "r5-member@test.com", "Member", "member", "api")
	member2ID := tid("r5-port-member-2")
	createTestUserWithProjectRole(t, s, member2ID, "r5-member-2@test.com", projectID, store.ProjectRoleMember)
	otherAgent := memberAgent
	otherAgent.ID = tid("r5-member-2-agent")
	otherAgent.OwnerID, otherAgent.Ancestry = member2ID, []string{member2ID}
	d := authz.CheckAccess(ctx, member, otherAgent, ActionPortAccess)
	assert.False(t, d.Allowed, "project-member must not gain port access on another member's agent: %s", d.Reason)
}

// TestBuiltInRoles_ProjectViewerIsAMembershipRole: project-viewer is seeded
// as a system project role that confers membership and is a built-in
// membership role (one per principal per project), with no principals.
func TestBuiltInRoles_ProjectViewerIsAMembershipRole(t *testing.T) {
	_, s := testServer(t)
	ctx := context.Background()
	role := builtInRoleByName(t, store.ProjectRoleViewer)
	assert.False(t, role.NoMembership)
	assert.True(t, role.SystemRowOnly)

	rd, err := s.GetRoleDefinitionByName(ctx, store.ProjectRoleViewer, store.RoleScopeProject)
	require.NoError(t, err)
	assert.True(t, rd.System)
	assert.True(t, rd.ConfersProjectMembership())
	assert.True(t, store.IsBuiltInProjectMembershipRole(store.ProjectRoleViewer))
	for _, p := range []string{"project.chat_post", "agent.create", "agent.message"} {
		assert.NotContains(t, rd.Permissions, p)
	}
	bindings, err := s.ListAllRoleBindings(ctx, store.RoleBindingListOptions{Limit: 1000})
	require.NoError(t, err)
	for _, b := range bindings {
		assert.NotEqual(t, rd.ID, b.RoleDefinitionID, "nobody is moved into project-viewer")
	}
}

// TestReconcileBuiltInRole_SystemRowOnlyLeavesCustomRow: reconcile itself
// never takes over a custom row that holds a SystemRowOnly built-in role's
// name (renameCustomRolesHoldingBuiltInNames renames it first at start): the
// custom row is left untouched and the built-in role is not seeded.
func TestReconcileBuiltInRole_SystemRowOnlyLeavesCustomRow(t *testing.T) {
	_, s := testServer(t)
	ctx := context.Background()
	name := "custom-first-" + uuid.NewString()[:8]
	custom, err := s.CreateRoleDefinition(ctx, &store.RoleDefinition{
		Name: name, ScopeType: store.RoleScopeProject,
		Permissions: []string{"project.read", "project.chat_post"},
	})
	require.NoError(t, err)

	reconcileBuiltInRole(ctx, s, BuiltInRole{
		Name: name, ScopeType: store.RoleScopeProject, Revision: 1,
		Permissions: projectViewerPermissionIDs(), SystemRowOnly: true,
	})

	got, err := s.GetRoleDefinitionByName(ctx, name, store.RoleScopeProject)
	require.NoError(t, err)
	assert.Equal(t, custom.ID, got.ID, "the custom row still holds the name: the built-in role is not seeded")
	assert.False(t, got.System)
	assert.Equal(t, name, got.Name)
	assert.ElementsMatch(t, []string{"project.read", "project.chat_post"}, got.Permissions, "and is untouched")
}

// TestUpgrade_CustomProjectViewerRoleStaysCustom is the upgrade case: a
// store that holds a custom (non-system) role named project-viewer, with a
// binding, before the hub first seeds the built-in role. On start the
// custom role is renamed and keeps its permissions and binding, the
// built-in project-viewer is seeded, and the bound user's access does not
// widen: the binding is not a built-in membership role.
func TestUpgrade_CustomProjectViewerRoleStaysCustom(t *testing.T) {
	ctx := context.Background()
	st, client, err := newTestStoreWithClient(t)
	require.NoError(t, err)
	// The template store may already hold the built-in row; remove it so
	// the store looks like one from before this change.
	_, err = client.RoleDefinition.Delete().Where(roledefinition.NameEQ(store.ProjectRoleViewer)).Exec(ctx)
	require.NoError(t, err)

	projectID := uuid.NewString()
	require.NoError(t, st.CreateProject(ctx, &store.Project{ID: projectID, Name: "Upgrade", Slug: "upgrade-" + projectID[:8]}))
	userID := uuid.NewString()
	require.NoError(t, st.CreateUser(ctx, &store.User{ID: userID, Email: userID + "@test.com", DisplayName: "U", Role: store.UserRoleMember, Status: "active"}))
	custom, err := st.CreateRoleDefinition(ctx, &store.RoleDefinition{
		Name: store.ProjectRoleViewer, ScopeType: store.RoleScopeProject,
		Permissions: []string{"project.read", "project.chat_post"},
	})
	require.NoError(t, err)
	binding, err := st.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: custom.ID, PrincipalType: store.RoleBindingPrincipalUser, PrincipalID: userID,
		ScopeType: store.RoleScopeProject, ScopeID: projectID, CreatedBy: "test",
	})
	require.NoError(t, err)

	srv, s := testServerOnMigratedStore(t, st)

	renamed, err := s.GetRoleDefinition(ctx, custom.ID)
	require.NoError(t, err)
	assert.False(t, renamed.System)
	assert.Equal(t, customRoleRenameFor(custom), renamed.Name)
	assert.ElementsMatch(t, []string{"project.read", "project.chat_post"}, renamed.Permissions)
	assert.False(t, store.IsBuiltInProjectMembershipRole(renamed.Name))

	builtIn, err := s.GetRoleDefinitionByName(ctx, store.ProjectRoleViewer, store.RoleScopeProject)
	require.NoError(t, err)
	assert.True(t, builtIn.System)
	assert.NotEqual(t, custom.ID, builtIn.ID)

	gotBinding, err := s.GetRoleBinding(ctx, binding.ID)
	require.NoError(t, err)
	assert.Equal(t, custom.ID, gotBinding.RoleDefinitionID, "the binding still names the custom role")

	// The custom role still decides what the user may do, and it is not the
	// built-in viewer tier.
	member := srv.CheckEffectiveMembership(ctx, userID, projectID)
	require.NoError(t, member.Err)
	assert.NotEqual(t, store.ProjectRoleViewer, member.Role)
	u, err := s.GetUser(ctx, userID)
	require.NoError(t, err)
	project, err := s.GetProject(ctx, projectID)
	require.NoError(t, err)
	assert.True(t, srv.authzService.CheckAccess(ctx, userIdentityOf(u), projectResource(project), ActionChatPost).Allowed,
		"the custom role's permissions are unchanged")
}

// customViewerStore returns a migrated store that holds a custom (non-system)
// role named project-viewer and no built-in project-viewer row, as a store
// from before ptone/scion#5519 would.
func customViewerStore(t *testing.T) (store.Store, *store.RoleDefinition) {
	t.Helper()
	ctx := context.Background()
	st, client, err := newTestStoreWithClient(t)
	require.NoError(t, err)
	_, err = client.RoleDefinition.Delete().Where(roledefinition.NameEQ(store.ProjectRoleViewer)).Exec(ctx)
	require.NoError(t, err)
	custom, err := st.CreateRoleDefinition(ctx, &store.RoleDefinition{
		Name: store.ProjectRoleViewer, ScopeType: store.RoleScopeProject,
		Permissions: []string{"project.read", "project.chat_post"},
	})
	require.NoError(t, err)
	return st, custom
}

// TestRenameCustomRolesHoldingBuiltInNames_AuditedAndIdempotent: the rename
// writes one mutation audit record (before: the name; after: the new name
// and the role ID); running it again renames nothing and writes nothing.
func TestRenameCustomRolesHoldingBuiltInNames_AuditedAndIdempotent(t *testing.T) {
	ctx := context.Background()
	st, custom := customViewerStore(t)

	require.NoError(t, renameCustomRolesHoldingBuiltInNames(ctx, st))
	got, err := st.GetRoleDefinition(ctx, custom.ID)
	require.NoError(t, err)
	assert.Equal(t, customRoleRenameFor(custom), got.Name)
	audits, _, err := st.ListMutationAudits(ctx, store.MutationAuditFilter{MutationType: customRoleRenamedOp})
	require.NoError(t, err)
	require.Len(t, audits, 1)
	assert.Equal(t, custom.ID, audits[0].TargetID)
	assert.JSONEq(t, `{"name":"project-viewer"}`, audits[0].BeforeSummary)
	assert.JSONEq(t, `{"name":"`+customRoleRenameFor(custom)+`","roleId":"`+custom.ID+`"}`, audits[0].AfterSummary)

	// A second run (the next start) renames nothing and writes nothing.
	require.NoError(t, renameCustomRolesHoldingBuiltInNames(ctx, st))
	again, err := st.GetRoleDefinition(ctx, custom.ID)
	require.NoError(t, err)
	assert.Equal(t, got.Name, again.Name)
	audits, _, err = st.ListMutationAudits(ctx, store.MutationAuditFilter{MutationType: customRoleRenamedOp})
	require.NoError(t, err)
	assert.Len(t, audits, 1)

	// And a reconcile after it seeds the built-in row and leaves the custom one.
	reconcileBuiltInRoles(ctx, st)
	builtIn, err := st.GetRoleDefinitionByName(ctx, store.ProjectRoleViewer, store.RoleScopeProject)
	require.NoError(t, err)
	assert.True(t, builtIn.System)
	reconcileBuiltInRoles(ctx, st)
	still, err := st.GetRoleDefinition(ctx, custom.ID)
	require.NoError(t, err)
	assert.Equal(t, got.Name, still.Name, "a second reconcile changes nothing")
}

// TestRenameCustomRolesHoldingBuiltInNames_FailureReturnsError: when the
// rename cannot be written (here the new name is taken), the error is
// returned (the hub start fails on it), the custom row keeps its name and
// no audit record is written.
func TestRenameCustomRolesHoldingBuiltInNames_FailureReturnsError(t *testing.T) {
	ctx := context.Background()
	st, custom := customViewerStore(t)
	_, err := st.CreateRoleDefinition(ctx, &store.RoleDefinition{
		Name: customRoleRenameFor(custom), ScopeType: store.RoleScopeProject, Permissions: []string{"project.read"},
	})
	require.NoError(t, err)

	err = renameCustomRolesHoldingBuiltInNames(ctx, st)
	require.Error(t, err)
	got, gErr := st.GetRoleDefinition(ctx, custom.ID)
	require.NoError(t, gErr)
	assert.Equal(t, store.ProjectRoleViewer, got.Name, "the rename rolled back")
	audits, _, aErr := st.ListMutationAudits(ctx, store.MutationAuditFilter{MutationType: customRoleRenamedOp})
	require.NoError(t, aErr)
	assert.Empty(t, audits, "no audit record without the rename")

	// The built-in row is never seeded beside the custom one.
	reconcileBuiltInRoles(ctx, st)
	rd, err := st.GetRoleDefinitionByName(ctx, store.ProjectRoleViewer, store.RoleScopeProject)
	require.NoError(t, err)
	assert.Equal(t, custom.ID, rd.ID)
	assert.False(t, rd.System)
}

// TestBuiltInRoleChecks_RequireSystemRow: a custom (non-system) role that
// holds a built-in membership name is never treated as built-in: not by the
// store's classification, the role kind, the governance name, or the
// effective membership tier.
func TestBuiltInRoleChecks_RequireSystemRow(t *testing.T) {
	custom := &store.RoleDefinition{Name: store.ProjectRoleAdmin, System: false}
	system := &store.RoleDefinition{Name: store.ProjectRoleAdmin, System: true}
	assert.False(t, store.IsBuiltInProjectMembershipRoleDef(custom))
	assert.True(t, store.IsBuiltInProjectMembershipRoleDef(system))
	assert.Equal(t, roleKindCustom, projectRoleKind(custom))
	assert.Equal(t, roleKindBuiltIn, projectRoleKind(system))
	assert.Equal(t, "", builtInRoleName(custom))
	assert.Equal(t, store.ProjectRoleAdmin, builtInRoleName(system))
	assert.Equal(t, "", builtInRoleName(nil))
}

// TestBuiltInMembershipRoleRowsNotSystem_ReportsAndDoesNotChange: the startup
// check names a built-in membership role row that is not a system row, logs
// an error for it and leaves it unchanged; with system rows it finds none.
func TestBuiltInMembershipRoleRowsNotSystem_ReportsAndDoesNotChange(t *testing.T) {
	ctx := context.Background()
	st, client, err := newTestStoreWithClient(t)
	require.NoError(t, err)
	reconcileBuiltInRoles(ctx, st)
	assert.Empty(t, builtInMembershipRoleRowsNotSystem(ctx, st), "seeded rows are system rows")

	_, err = client.RoleDefinition.Update().Where(roledefinition.NameEQ(store.ProjectRoleMember)).SetSystem(false).Save(ctx)
	require.NoError(t, err)
	logs := captureSlog(t)
	logs.Reset()
	assert.Equal(t, []string{store.ProjectRoleMember}, builtInMembershipRoleRowsNotSystem(ctx, st))
	assert.Contains(t, logs.String(), "level=ERROR")
	assert.Contains(t, logs.String(), store.ProjectRoleMember)
	rd, err := st.GetRoleDefinitionByName(ctx, store.ProjectRoleMember, store.RoleScopeProject)
	require.NoError(t, err)
	assert.False(t, rd.System, "the check never changes the row")
}

// TestNew_DeferAdminReconciliation_ReconcilesAfterApplySnapshot verifies that
// ServerConfig.DeferAdminReconciliation skips super-admin reconciliation inside
// New and defers promotion, demotion, and latching demotionSafe until
// ReconcileStartupAdminBindings is called after operational settings are
// applied (ptone/scion#9143).
func TestNew_DeferAdminReconciliation_ReconcilesAfterApplySnapshot(t *testing.T) {
	ctx := context.Background()
	st, _, err := newTestStoreWithClient(t)
	require.NoError(t, err)

	promoteUser := &store.User{
		ID:          uuid.NewString(),
		Email:       "new-admin@example.com",
		DisplayName: "New Admin",
		Role:        store.UserRoleMember,
		Status:      "active",
	}
	demoteUser := &store.User{
		ID:          uuid.NewString(),
		Email:       "old-admin@example.com",
		DisplayName: "Old Admin",
		Role:        store.UserRoleAdmin,
		Status:      "active",
	}
	staleAdmin := &store.User{
		ID:          uuid.NewString(),
		Email:       "stale-admin@example.com",
		DisplayName: "Stale Admin",
		Role:        store.UserRoleMember,
		Status:      "active",
	}
	require.NoError(t, st.CreateUser(ctx, promoteUser))
	require.NoError(t, st.CreateUser(ctx, demoteUser))
	require.NoError(t, st.CreateUser(ctx, staleAdmin))

	// Pass a non-empty ServerConfig.AdminEmails that differs from the snapshot
	// to prove New() does not run startup reconciliation when deferred.
	srv, err := New(ServerConfig{
		DeferAdminReconciliation: true,
		AdminEmails:              []string{"stale-admin@example.com"},
	}, st)
	require.NoError(t, err)
	defer func() { _ = srv.Shutdown(ctx) }()

	// Reconciliation was deferred: demotionSafe is still false, neither user's
	// role changed, and staleAdmin received no super-admin binding inside New().
	assert.False(t, srv.GetDemotionSafe().Load(), "demotionSafe should remain false before deferred reconciliation")
	gotPromote, err := st.GetUserByEmail(ctx, promoteUser.Email)
	require.NoError(t, err)
	assert.Equal(t, store.UserRoleMember, gotPromote.Role)
	gotDemote, err := st.GetUserByEmail(ctx, demoteUser.Email)
	require.NoError(t, err)
	assert.Equal(t, store.UserRoleAdmin, gotDemote.Role)
	gotStale, err := st.GetUserByEmail(ctx, staleAdmin.Email)
	require.NoError(t, err)
	assert.Equal(t, store.UserRoleMember, gotStale.Role)
	superAdminRD, err := st.GetRoleDefinitionByName(ctx, store.SystemRoleSuperAdmin, store.RoleScopeSystem)
	require.NoError(t, err)
	preBindings, err := st.ListRoleBindingsForPrincipal(ctx, store.RoleBindingPrincipalUser, staleAdmin.ID)
	require.NoError(t, err)
	for _, b := range preBindings {
		assert.False(t, b.ScopeType == store.RoleScopeSystem && b.RoleDefinitionID == superAdminRD.ID,
			"expected no super-admin binding for staleAdmin inside New() when deferred")
	}

	// Apply operational settings snapshot (as initOperationalSettings does) and
	// run startup admin reconciliation.
	ApplySnapshot(srv, Layer1Snapshot{
		AdminEmails:     []string{"new-admin@example.com"},
		DefaultUserRole: store.UserRoleViewer,
	})
	srv.ReconcileStartupAdminBindings(ctx)

	assert.True(t, srv.GetDemotionSafe().Load(), "demotionSafe should be true after deferred reconciliation matches an existing user")
	gotPromote, err = st.GetUserByEmail(ctx, promoteUser.Email)
	require.NoError(t, err)
	assert.Equal(t, store.UserRoleAdmin, gotPromote.Role)
	gotDemote, err = st.GetUserByEmail(ctx, demoteUser.Email)
	require.NoError(t, err)
	assert.Equal(t, store.UserRoleViewer, gotDemote.Role)
	gotStale, err = st.GetUserByEmail(ctx, staleAdmin.Email)
	require.NoError(t, err)
	assert.Equal(t, store.UserRoleMember, gotStale.Role)
}

// TestReconcileStartupAdminBindings_PreservesDevUserBinding verifies that when
// dev-auth is enabled and admin_emails is non-empty (matching a real user so
// demotionSafe=true), deferred startup reconciliation re-ensures the dev
// user's system super-admin binding across repeated boots of the same store
// (ptone/scion#9143 R1).
func TestReconcileStartupAdminBindings_PreservesDevUserBinding(t *testing.T) {
	ctx := context.Background()
	st, _, err := newTestStoreWithClient(t)
	require.NoError(t, err)

	realAdmin := &store.User{
		ID:          uuid.NewString(),
		Email:       "real@example.com",
		DisplayName: "Real Admin",
		Role:        store.UserRoleMember,
		Status:      "active",
	}
	require.NoError(t, st.CreateUser(ctx, realAdmin))

	for boot := 1; boot <= 2; boot++ {
		srv, err := New(ServerConfig{
			DeferAdminReconciliation: true,
			DevAuthToken:             "scion_dev_testtoken",
		}, st)
		require.NoError(t, err)

		ApplySnapshot(srv, Layer1Snapshot{
			AdminEmails: []string{"real@example.com"},
		})
		srv.ReconcileStartupAdminBindings(ctx)

		assert.True(t, srv.GetDemotionSafe().Load(), "boot %d: demotionSafe should be true", boot)

		superAdminRD, err := st.GetRoleDefinitionByName(ctx, store.SystemRoleSuperAdmin, store.RoleScopeSystem)
		require.NoError(t, err)
		bindings, err := st.ListRoleBindingsForPrincipal(ctx, store.RoleBindingPrincipalUser, DevUserID)
		require.NoError(t, err)
		var devSuperAdminCount int
		for _, b := range bindings {
			if b.ScopeType == store.RoleScopeSystem && b.RoleDefinitionID == superAdminRD.ID {
				devSuperAdminCount++
			}
		}
		assert.Equal(t, 1, devSuperAdminCount, "boot %d: dev user must retain its system super-admin binding", boot)

		require.NoError(t, srv.Shutdown(ctx))
	}
}

// TestNew_DeferAdminReconciliation_EmptyListKeepsDemotionUnsafe verifies that
// calling ReconcileStartupAdminBindings when effective AdminEmails is still
// empty preserves the lockout guard (demotionSafe stays false and existing
// admins are not demoted).
func TestNew_DeferAdminReconciliation_EmptyListKeepsDemotionUnsafe(t *testing.T) {
	ctx := context.Background()
	st, _, err := newTestStoreWithClient(t)
	require.NoError(t, err)

	existingAdmin := &store.User{
		ID:          uuid.NewString(),
		Email:       "existing-admin@example.com",
		DisplayName: "Existing Admin",
		Role:        store.UserRoleAdmin,
		Status:      "active",
	}
	require.NoError(t, st.CreateUser(ctx, existingAdmin))

	srv, err := New(ServerConfig{DeferAdminReconciliation: true}, st)
	require.NoError(t, err)
	defer func() { _ = srv.Shutdown(ctx) }()

	srv.ReconcileStartupAdminBindings(ctx)

	assert.False(t, srv.GetDemotionSafe().Load(), "demotionSafe must remain false when effective AdminEmails is empty")
	got, err := st.GetUserByEmail(ctx, existingAdmin.Email)
	require.NoError(t, err)
	assert.Equal(t, store.UserRoleAdmin, got.Role, "lockout guard must not demote existing admin when AdminEmails is empty")
}
