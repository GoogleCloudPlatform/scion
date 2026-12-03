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

package hub

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// ---------------------------------------------------------------------------
// Project members group synchronization (ptone/scion#2723)
//
// The project:<slug>:members group exists for collaboration features (chat,
// agent co-ownership) and carries NO authorization meaning — all project
// authority flows through project-scoped RoleBindings, and the store refuses
// any role binding or parent-group edge naming a project members group
// (store.ErrProjectMembersGroupPrincipal).
//
// To prevent drift between project membership and the collaboration group:
//   - Membership in project:<slug>:members is derived exclusively from active
//     project-scoped RoleBindings whose RoleDefinition confers project
//     membership (RoleDefinition.ConfersProjectMembership()).
//   - All rows in project:<slug>:members use Role == store.GroupMemberRoleMember;
//     group-level owner/admin roles carry no meaning on this system group.
//   - ProjectMembershipService calls syncProjectMembersGroupPrincipalTx inside
//     each membership mutation transaction (under LockProjectForMembership).
//   - Startup runs reconcileProjectMembersGroups across all existing project
//     members groups to heal pre-existing drift and normalize legacy role=owner
//     rows.
// ---------------------------------------------------------------------------

type membersGroupKey struct {
	memberType string
	memberID   string
}

func isSyncableMembersGroupPrincipalType(principalType string) bool {
	switch principalType {
	case store.RoleBindingPrincipalUser,
		store.RoleBindingPrincipalGroup,
		store.RoleBindingPrincipalAgent:
		return true
	default:
		return false
	}
}

// syncProjectMembersGroupPrincipalTx reconciles a single principal's row in
// projectID's system project:<slug>:members group against the principal's
// active membership-conferring project-scoped RoleBindings in tx.
//
// It is called inside ProjectMembershipService transactions while
// LockProjectForMembership is held. If the project or its members group does
// not exist (or the slug is held by a non-system group), it is a no-op.
// Returns changed=true when a membership row was added, removed, or role-
// normalized.
func syncProjectMembersGroupPrincipalTx(
	ctx context.Context,
	tx store.Store,
	projectID, principalType, principalID string,
	now time.Time,
) (bool, error) {
	if projectID == "" || principalID == "" || !isSyncableMembersGroupPrincipalType(principalType) {
		return false, nil
	}

	project, err := tx.GetProject(ctx, projectID)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("sync project members group: get project %s: %w", projectID, err)
	}

	membersGroup, err := tx.GetGroupBySlug(ctx, projectMembersGroupSlug(project.Slug))
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("sync project members group: get group for project %s: %w", projectID, err)
	}
	if membersGroup.ProjectID != projectID || !hasProjectMembersGroupMarker(membersGroup) {
		return false, nil
	}

	bindings, err := tx.ListRoleBindingsForPrincipal(ctx, principalType, principalID)
	if err != nil {
		return false, fmt.Errorf("sync project members group: list bindings for %s:%s: %w", principalType, principalID, err)
	}

	rdCache := make(map[string]*store.RoleDefinition)
	shouldBeMember := false
	for _, rb := range bindings {
		if rb == nil || rb.ScopeType != store.RoleScopeProject || rb.ScopeID != projectID {
			continue
		}
		if !isBindingActive(rb, now) {
			continue
		}
		rd, ok := rdCache[rb.RoleDefinitionID]
		if !ok {
			rd, err = tx.GetRoleDefinition(ctx, rb.RoleDefinitionID)
			if errors.Is(err, store.ErrNotFound) {
				rdCache[rb.RoleDefinitionID] = nil
				continue
			}
			if err != nil {
				return false, fmt.Errorf("sync project members group: get role definition %s: %w", rb.RoleDefinitionID, err)
			}
			rdCache[rb.RoleDefinitionID] = rd
		}
		if rd != nil && rd.ConfersProjectMembership() {
			shouldBeMember = true
			break
		}
	}

	existing, err := tx.GetGroupMembership(ctx, membersGroup.ID, principalType, principalID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return false, fmt.Errorf("sync project members group: get membership for %s:%s: %w", principalType, principalID, err)
	}
	isMember := err == nil && existing != nil

	if shouldBeMember {
		if !isMember {
			err := tx.AddGroupMember(ctx, &store.GroupMember{
				GroupID:    membersGroup.ID,
				MemberType: principalType,
				MemberID:   principalID,
				Role:       store.GroupMemberRoleMember,
			})
			if errors.Is(err, store.ErrAlreadyExists) {
				return false, nil
			}
			// Grant shaping (admin tier A3) refuses nesting a non-fixture
			// group under a test-admin actor, and federated accounts are
			// never group members. Both checks run before SQL writes, so
			// logging and continuing keeps the role-binding transaction intact.
			if errors.Is(err, store.ErrTestAdminGrantRefused) || errors.Is(err, store.ErrFederatedAccountRefused) {
				slog.Debug("skipping project members group add due to store policy",
					"project_id", projectID, "group_id", membersGroup.ID,
					"principal_type", principalType, "principal_id", principalID, "error", err)
				return false, nil
			}
			if err != nil {
				return false, fmt.Errorf("sync project members group: add %s:%s: %w", principalType, principalID, err)
			}
			return true, nil
		}
		// Normalize any legacy non-member role (e.g. role=owner) down to member.
		if principalType != store.GroupMemberTypeGroup && existing.Role != store.GroupMemberRoleMember {
			err := tx.UpdateGroupMemberRole(ctx, membersGroup.ID, principalType, principalID, store.GroupMemberRoleMember)
			if errors.Is(err, store.ErrTestAdminGrantRefused) {
				slog.Debug("skipping project members group role normalization due to store policy",
					"project_id", projectID, "group_id", membersGroup.ID,
					"principal_type", principalType, "principal_id", principalID, "error", err)
				return false, nil
			}
			if err != nil {
				return false, fmt.Errorf("sync project members group: normalize role for %s:%s: %w", principalType, principalID, err)
			}
			return true, nil
		}
		return false, nil
	}

	if isMember {
		err := tx.RemoveGroupMember(ctx, membersGroup.ID, principalType, principalID)
		if errors.Is(err, store.ErrNotFound) {
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("sync project members group: remove %s:%s: %w", principalType, principalID, err)
		}
		return true, nil
	}

	return false, nil
}

// reconcileProjectMembersGroup reconciles every member of membersGroup against
// the project's active membership-conferring project-scoped RoleBindings.
// Missing members are added with Role=member, stale members (including a
// removed creator) are removed, and legacy role=owner/admin rows are
// normalized to Role=member.
//
// Per-member write failures are logged and skipped so one broken row cannot
// prevent reconciling the rest of the group.
func reconcileProjectMembersGroup(
	ctx context.Context,
	s store.Store,
	projectID string,
	membersGroup *store.Group,
	now time.Time,
) (added, removed, normalized int, err error) {
	if membersGroup == nil || projectID == "" || membersGroup.ProjectID != projectID || !hasProjectMembersGroupMarker(membersGroup) {
		return 0, 0, 0, nil
	}

	bindings, err := s.ListRoleBindingsForScope(ctx, store.RoleScopeProject, projectID)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("list project role bindings for %s: %w", projectID, err)
	}

	rdCache := make(map[string]*store.RoleDefinition)
	desired := make(map[membersGroupKey]bool)
	for _, rb := range bindings {
		if rb == nil || rb.PrincipalID == "" || !isSyncableMembersGroupPrincipalType(rb.PrincipalType) {
			continue
		}
		if !isBindingActive(rb, now) {
			continue
		}
		rd, ok := rdCache[rb.RoleDefinitionID]
		if !ok {
			var rdErr error
			rd, rdErr = s.GetRoleDefinition(ctx, rb.RoleDefinitionID)
			if errors.Is(rdErr, store.ErrNotFound) {
				rdCache[rb.RoleDefinitionID] = nil
				continue
			}
			if rdErr != nil {
				return 0, 0, 0, fmt.Errorf("get role definition %s: %w", rb.RoleDefinitionID, rdErr)
			}
			rdCache[rb.RoleDefinitionID] = rd
		}
		if rd != nil && rd.ConfersProjectMembership() {
			desired[membersGroupKey{memberType: rb.PrincipalType, memberID: rb.PrincipalID}] = true
		}
	}

	currentMembers, err := s.GetGroupMembers(ctx, membersGroup.ID)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("list group members for %s: %w", membersGroup.ID, err)
	}

	current := make(map[membersGroupKey]store.GroupMember, len(currentMembers))
	for _, m := range currentMembers {
		key := membersGroupKey{memberType: m.MemberType, memberID: m.MemberID}
		current[key] = m
		if !desired[key] {
			if rmErr := s.RemoveGroupMember(ctx, membersGroup.ID, m.MemberType, m.MemberID); rmErr != nil && !errors.Is(rmErr, store.ErrNotFound) {
				slog.Warn("failed to remove stale member from project members group",
					"project_id", projectID, "group_id", membersGroup.ID,
					"member_type", m.MemberType, "member_id", m.MemberID, "error", rmErr)
				continue
			}
			removed++
		}
	}

	for key := range desired {
		existing, ok := current[key]
		if !ok {
			addErr := s.AddGroupMember(ctx, &store.GroupMember{
				GroupID:    membersGroup.ID,
				MemberType: key.memberType,
				MemberID:   key.memberID,
				Role:       store.GroupMemberRoleMember,
			})
			if errors.Is(addErr, store.ErrAlreadyExists) ||
				errors.Is(addErr, store.ErrFederatedAccountRefused) ||
				errors.Is(addErr, store.ErrTestAdminGrantRefused) {
				continue
			}
			if addErr != nil {
				slog.Warn("failed to add member to project members group during reconcile",
					"project_id", projectID, "group_id", membersGroup.ID,
					"member_type", key.memberType, "member_id", key.memberID, "error", addErr)
				continue
			}
			added++
			continue
		}
		if key.memberType != store.GroupMemberTypeGroup && existing.Role != store.GroupMemberRoleMember {
			if upErr := s.UpdateGroupMemberRole(ctx, membersGroup.ID, key.memberType, key.memberID, store.GroupMemberRoleMember); upErr != nil {
				slog.Warn("failed to normalize member role in project members group",
					"project_id", projectID, "group_id", membersGroup.ID,
					"member_type", key.memberType, "member_id", key.memberID,
					"previous_role", existing.Role, "error", upErr)
				continue
			}
			normalized++
		}
	}

	return added, removed, normalized, nil
}

// reconcileProjectMembersGroups runs startup reconciliation for every given
// project members group (ptone/scion#2723). Per-group errors are logged and
// skipped so startup continues cleanly.
func reconcileProjectMembersGroups(ctx context.Context, s store.Store, groups []store.Group) {
	now := time.Now()
	var totalAdded, totalRemoved, totalNormalized int
	for i := range groups {
		g := &groups[i]
		if g.ProjectID == "" || !hasProjectMembersGroupMarker(g) {
			continue
		}
		added, removed, normalized, err := reconcileProjectMembersGroup(ctx, s, g.ProjectID, g, now)
		if err != nil {
			slog.Warn("failed to reconcile project members group at startup",
				"project_id", g.ProjectID, "group_id", g.ID, "error", err)
			continue
		}
		totalAdded += added
		totalRemoved += removed
		totalNormalized += normalized
	}
	if totalAdded > 0 || totalRemoved > 0 || totalNormalized > 0 {
		slog.Info("reconciled project members groups",
			"added", totalAdded, "removed", totalRemoved, "normalized", totalNormalized)
	}
}
