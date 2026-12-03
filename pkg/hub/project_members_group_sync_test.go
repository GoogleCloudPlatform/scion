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
	"net/http"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func seedSyncTestUser(t *testing.T, s store.Store, idSlug, email string) *store.User {
	t.Helper()
	ctx := context.Background()
	u := &store.User{
		ID:          tid(idSlug),
		Email:       email,
		DisplayName: idSlug,
		Role:        store.UserRoleMember,
		Status:      "active",
		Created:     time.Now(),
	}
	require.NoError(t, s.CreateUser(ctx, u))
	ensureHubMembership(ctx, s, u.ID)
	return u
}

func membersGroupMap(t *testing.T, s store.Store, projectSlug string) map[string]string {
	t.Helper()
	ctx := context.Background()
	g, err := s.GetGroupBySlug(ctx, projectMembersGroupSlug(projectSlug))
	require.NoError(t, err)
	members, err := s.GetGroupMembers(ctx, g.ID)
	require.NoError(t, err)
	out := make(map[string]string, len(members))
	for _, m := range members {
		out[m.MemberType+":"+m.MemberID] = m.Role
	}
	return out
}

func TestProjectMembersGroupSync_HTTPAddUpdateRemoveAndCreatorRemoval(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	creator := seedSyncTestUser(t, s, "mgs-creator", "mgs-creator@test.com")
	bob := seedSyncTestUser(t, s, "mgs-bob", "mgs-bob@test.com")
	carol := seedSyncTestUser(t, s, "mgs-carol", "mgs-carol@test.com")

	// 1. Create project as creator via HTTP.
	rec := doRequestAsUser(t, srv, creator, http.MethodPost, "/api/v1/projects", CreateProjectRequest{
		Name: "Members Sync Project",
		Slug: "members-sync-project",
	})
	require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())
	var project store.Project
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&project))

	// Creator is synced as a flat collaboration member (never role=owner).
	assert.Equal(t, map[string]string{
		"user:" + creator.ID: store.GroupMemberRoleMember,
	}, membersGroupMap(t, s, project.Slug))

	// 2. Add bob as co-owner and carol as member via POST /api/v1/projects/{id}/members.
	ownerRD, err := s.GetRoleDefinitionByName(ctx, store.ProjectRoleOwner, store.RoleScopeProject)
	require.NoError(t, err)
	adminRD, err := s.GetRoleDefinitionByName(ctx, store.ProjectRoleAdmin, store.RoleScopeProject)
	require.NoError(t, err)
	memberRD, err := s.GetRoleDefinitionByName(ctx, store.ProjectRoleMember, store.RoleScopeProject)
	require.NoError(t, err)

	rec = doRequestAsUser(t, srv, creator, http.MethodPost, "/api/v1/projects/"+project.ID+"/members", map[string]string{
		"principalType":    store.RoleBindingPrincipalUser,
		"principalId":      bob.ID,
		"roleDefinitionId": ownerRD.ID,
	})
	require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())

	rec = doRequestAsUser(t, srv, creator, http.MethodPost, "/api/v1/projects/"+project.ID+"/members", map[string]string{
		"principalType":    store.RoleBindingPrincipalUser,
		"principalId":      carol.ID,
		"roleDefinitionId": memberRD.ID,
	})
	require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())
	var carolAddResp struct {
		ID string `json:"id"`
	}
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&carolAddResp))
	require.NotEmpty(t, carolAddResp.ID)

	assert.Equal(t, map[string]string{
		"user:" + creator.ID: store.GroupMemberRoleMember,
		"user:" + bob.ID:     store.GroupMemberRoleMember,
		"user:" + carol.ID:   store.GroupMemberRoleMember,
	}, membersGroupMap(t, s, project.Slug))

	// 3. Update carol's role to project-admin via PATCH /api/v1/projects/{id}/members/{bindingId}.
	rec = doRequestAsUser(t, srv, creator, http.MethodPatch, "/api/v1/projects/"+project.ID+"/members/"+carolAddResp.ID, map[string]string{
		"roleDefinitionId": adminRD.ID,
	})
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
	var carolPatchResp struct {
		ID string `json:"id"`
	}
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&carolPatchResp))
	require.NotEmpty(t, carolPatchResp.ID)

	assert.Equal(t, map[string]string{
		"user:" + creator.ID: store.GroupMemberRoleMember,
		"user:" + bob.ID:     store.GroupMemberRoleMember,
		"user:" + carol.ID:   store.GroupMemberRoleMember,
	}, membersGroupMap(t, s, project.Slug))

	// 4. Remove carol via DELETE /api/v1/projects/{id}/members/{bindingId}.
	rec = doRequestAsUser(t, srv, creator, http.MethodDelete, "/api/v1/projects/"+project.ID+"/members/"+carolPatchResp.ID, nil)
	require.Equal(t, http.StatusNoContent, rec.Code, "body: %s", rec.Body.String())

	assert.Equal(t, map[string]string{
		"user:" + creator.ID: store.GroupMemberRoleMember,
		"user:" + bob.ID:     store.GroupMemberRoleMember,
	}, membersGroupMap(t, s, project.Slug))
	carolIdent := NewAuthenticatedUser(carol.ID, carol.Email, carol.DisplayName, store.UserRoleMember, "api")
	assert.False(t, srv.authzService.CheckAccess(ctx, carolIdent, projectResource(&project), ActionRead).Allowed)

	// 5. Remove the original creator via bob (co-owner).
	creatorBindings, err := s.ListRoleBindingsForPrincipal(ctx, store.RoleBindingPrincipalUser, creator.ID)
	require.NoError(t, err)
	var creatorBindingID string
	for _, rb := range creatorBindings {
		if rb.ScopeType == store.RoleScopeProject && rb.ScopeID == project.ID {
			creatorBindingID = rb.ID
			break
		}
	}
	require.NotEmpty(t, creatorBindingID)

	rec = doRequestAsUser(t, srv, bob, http.MethodDelete, "/api/v1/projects/"+project.ID+"/members/"+creatorBindingID, nil)
	require.Equal(t, http.StatusNoContent, rec.Code, "body: %s", rec.Body.String())

	assert.Equal(t, map[string]string{
		"user:" + bob.ID: store.GroupMemberRoleMember,
	}, membersGroupMap(t, s, project.Slug))

	// 6. Subsequent GET and idempotent register must NOT re-add the removed creator.
	rec = doRequestAsUser(t, srv, bob, http.MethodGet, "/api/v1/projects/"+project.ID, nil)
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

	rec = doRequestAsUser(t, srv, bob, http.MethodPost, "/api/v1/projects/register", RegisterProjectRequest{
		ID:   project.ID,
		Name: project.Name,
	})
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

	assert.Equal(t, map[string]string{
		"user:" + bob.ID: store.GroupMemberRoleMember,
	}, membersGroupMap(t, s, project.Slug))

	creatorIdent := NewAuthenticatedUser(creator.ID, creator.Email, creator.DisplayName, store.UserRoleMember, "api")
	assert.False(t, srv.authzService.CheckAccess(ctx, creatorIdent, projectResource(&project), ActionRead).Allowed,
		"removed creator must not retain project access")
}

func TestProjectMembersGroupSync_SetMemberRolesMultiRoleAndGroupPrincipal(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	owner := seedSyncTestUser(t, s, "mgs-set-owner", "mgs-set-owner@test.com")
	dave := seedSyncTestUser(t, s, "mgs-set-dave", "mgs-set-dave@test.com")

	rec := doRequestAsUser(t, srv, owner, http.MethodPost, "/api/v1/projects", CreateProjectRequest{
		Name: "Set Roles Sync Project",
		Slug: "set-roles-sync-project",
	})
	require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())
	var project store.Project
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&project))

	memberRD, err := s.GetRoleDefinitionByName(ctx, store.ProjectRoleMember, store.RoleScopeProject)
	require.NoError(t, err)

	// Create a custom project role (ConfersMembership defaults to true).
	customRD, err := s.CreateRoleDefinition(ctx, &store.RoleDefinition{
		ID:          tid("mgs-custom-role"),
		Name:        "mgs-custom-reader",
		ScopeType:   store.RoleScopeProject,
		Permissions: []string{"project.read"},
	})
	require.NoError(t, err)

	// 1. PUT both built-in project-member and custom role for dave (as super-admin DevUserID).
	rec = doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+project.ID+"/members/principals/user/"+dave.ID, map[string]any{
		"roleDefinitionIds": []string{memberRD.ID, customRD.ID},
	})
	require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())
	assert.Equal(t, map[string]string{
		"user:" + owner.ID: store.GroupMemberRoleMember,
		"user:" + dave.ID:  store.GroupMemberRoleMember,
	}, membersGroupMap(t, s, project.Slug))

	// 2. Drop built-in role, keeping only custom role -> dave stays in members group.
	rec = doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+project.ID+"/members/principals/user/"+dave.ID, map[string]any{
		"roleDefinitionIds": []string{customRD.ID},
	})
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
	assert.Equal(t, map[string]string{
		"user:" + owner.ID: store.GroupMemberRoleMember,
		"user:" + dave.ID:  store.GroupMemberRoleMember,
	}, membersGroupMap(t, s, project.Slug))

	// 3. DELETE all roles for dave -> dave leaves members group.
	rec = doRequest(t, srv, http.MethodDelete, "/api/v1/projects/"+project.ID+"/members/principals/user/"+dave.ID, nil)
	require.Equal(t, http.StatusNoContent, rec.Code, "body: %s", rec.Body.String())
	assert.Equal(t, map[string]string{
		"user:" + owner.ID: store.GroupMemberRoleMember,
	}, membersGroupMap(t, s, project.Slug))

	// 4. Add and remove a group principal via PUT/DELETE.
	teamGroup := &store.Group{
		ID:        tid("mgs-team-group"),
		Name:      "MGS Team",
		Slug:      "mgs-team",
		GroupType: store.GroupTypeExplicit,
	}
	require.NoError(t, s.CreateGroup(ctx, teamGroup))

	rec = doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+project.ID+"/members/principals/group/"+teamGroup.ID, map[string]any{
		"roleDefinitionIds": []string{memberRD.ID},
	})
	require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())
	assert.Equal(t, map[string]string{
		"user:" + owner.ID:      store.GroupMemberRoleMember,
		"group:" + teamGroup.ID: store.GroupMemberRoleMember,
	}, membersGroupMap(t, s, project.Slug))

	rec = doRequest(t, srv, http.MethodDelete, "/api/v1/projects/"+project.ID+"/members/principals/group/"+teamGroup.ID, nil)
	require.Equal(t, http.StatusNoContent, rec.Code, "body: %s", rec.Body.String())
	assert.Equal(t, map[string]string{
		"user:" + owner.ID: store.GroupMemberRoleMember,
	}, membersGroupMap(t, s, project.Slug))
}

func TestProjectMembersGroupSync_TransferOwnershipAndLeaveProject(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	creator := seedSyncTestUser(t, s, "mgs-xfer-creator", "mgs-xfer-creator@test.com")
	newOwner := seedSyncTestUser(t, s, "mgs-xfer-newowner", "mgs-xfer-newowner@test.com")

	rec := doRequestAsUser(t, srv, creator, http.MethodPost, "/api/v1/projects", CreateProjectRequest{
		Name: "Transfer Leave Sync Project",
		Slug: "transfer-leave-sync-project",
	})
	require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())
	var project store.Project
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&project))

	// Simulate a legacy role=owner row on the members group for the creator.
	mg, err := s.GetGroupBySlug(ctx, projectMembersGroupSlug(project.Slug))
	require.NoError(t, err)
	require.NoError(t, s.UpdateGroupMemberRole(ctx, mg.ID, store.GroupMemberTypeUser, creator.ID, store.GroupMemberRoleOwner))

	// Transfer ownership to newOwner.
	creatorIdent := NewAuthenticatedUser(creator.ID, creator.Email, creator.DisplayName, store.UserRoleMember, "session")
	creatorCtx := contextWithCredentialContext(contextWithIdentity(ctx, creatorIdent), credentialContextForIdentity(creatorIdent))
	_, decision := srv.membershipService.TransferOwnership(creatorCtx, MembershipRequest{
		Op:         MembershipOpTransfer,
		ProjectID:  project.ID,
		Actor:      creatorIdent,
		NewOwnerID: newOwner.ID,
	})
	require.Nil(t, decision)

	// Both users are present with flat role=member (legacy owner normalized).
	assert.Equal(t, map[string]string{
		"user:" + creator.ID:  store.GroupMemberRoleMember,
		"user:" + newOwner.ID: store.GroupMemberRoleMember,
	}, membersGroupMap(t, s, project.Slug))

	// Dry-run leave must NOT remove creator from members group.
	_, decision = srv.membershipService.LeaveProject(creatorCtx, creatorIdent, project.ID, true)
	require.Nil(t, decision)
	assert.Equal(t, map[string]string{
		"user:" + creator.ID:  store.GroupMemberRoleMember,
		"user:" + newOwner.ID: store.GroupMemberRoleMember,
	}, membersGroupMap(t, s, project.Slug))

	// Real leave removes creator from members group.
	_, decision = srv.membershipService.LeaveProject(creatorCtx, creatorIdent, project.ID, false)
	require.Nil(t, decision)
	assert.Equal(t, map[string]string{
		"user:" + newOwner.ID: store.GroupMemberRoleMember,
	}, membersGroupMap(t, s, project.Slug))
}

func TestProjectMembersGroupSync_StartupReconciliation(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	staleCreator := seedSyncTestUser(t, s, "mgs-rec-stale", "mgs-rec-stale@test.com")
	activeOwner := seedSyncTestUser(t, s, "mgs-rec-owner", "mgs-rec-owner@test.com")
	activeAdmin := seedSyncTestUser(t, s, "mgs-rec-admin", "mgs-rec-admin@test.com")
	expiredUser := seedSyncTestUser(t, s, "mgs-rec-expired", "mgs-rec-expired@test.com")
	visitorIssuer := "https://hub-a.example.com"
	visitorEmail := "mgs-rec-visitor@corp.example"
	visitorUser := &store.User{
		DisplayName:    "Visitor",
		Kind:           store.UserKindFederated,
		Status:         store.UserStatusActive,
		HomeIssuer:     &visitorIssuer,
		FederatedEmail: &visitorEmail,
	}
	require.NoError(t, s.CreateFederatedUser(ctx, visitorUser))

	project := &store.Project{
		ID:        tid("mgs-rec-project"),
		Name:      "Reconcile Project",
		Slug:      "reconcile-project",
		OwnerID:   staleCreator.ID,
		CreatedBy: staleCreator.ID,
		Created:   time.Now(),
		Updated:   time.Now(),
	}
	require.NoError(t, s.CreateProject(ctx, project))

	mg := &store.Group{
		ID:        tid("mgs-rec-group"),
		Name:      "Reconcile Project Members",
		Slug:      projectMembersGroupSlug(project.Slug),
		GroupType: store.GroupTypeExplicit,
		ProjectID: project.ID,
		Annotations: map[string]string{
			store.AnnotationProjectMembersGroup: "true",
		},
	}
	require.NoError(t, s.CreateGroup(ctx, mg))

	// Seed drifted members group rows:
	// - staleCreator (no role binding, legacy role=owner) -> must be removed
	// - activeAdmin (has active binding, legacy role=admin) -> must be normalized to member
	// - expiredUser (expired binding) -> must be removed
	// - activeOwner (active binding) -> missing from group, must be added as member
	require.NoError(t, s.AddGroupMember(ctx, &store.GroupMember{
		GroupID: mg.ID, MemberType: store.GroupMemberTypeUser, MemberID: staleCreator.ID, Role: store.GroupMemberRoleOwner,
	}))
	require.NoError(t, s.AddGroupMember(ctx, &store.GroupMember{
		GroupID: mg.ID, MemberType: store.GroupMemberTypeUser, MemberID: activeAdmin.ID, Role: store.GroupMemberRoleAdmin,
	}))
	require.NoError(t, s.AddGroupMember(ctx, &store.GroupMember{
		GroupID: mg.ID, MemberType: store.GroupMemberTypeUser, MemberID: expiredUser.ID, Role: store.GroupMemberRoleMember,
	}))

	ownerRD, err := s.GetRoleDefinitionByName(ctx, store.ProjectRoleOwner, store.RoleScopeProject)
	require.NoError(t, err)
	adminRD, err := s.GetRoleDefinitionByName(ctx, store.ProjectRoleAdmin, store.RoleScopeProject)
	require.NoError(t, err)
	memberRD, err := s.GetRoleDefinitionByName(ctx, store.ProjectRoleMember, store.RoleScopeProject)
	require.NoError(t, err)

	_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: ownerRD.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      activeOwner.ID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          project.ID,
	})
	require.NoError(t, err)
	_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: adminRD.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      activeAdmin.ID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          project.ID,
	})
	require.NoError(t, err)
	past := time.Now().Add(-1 * time.Hour)
	_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: memberRD.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      expiredUser.ID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          project.ID,
		ExpiresAt:        &past,
	})
	require.NoError(t, err)
	_, err = s.CreateVisitorRoleBinding(ctx, &store.RoleBinding{
		PrincipalType: store.RoleBindingPrincipalUser,
		PrincipalID:   visitorUser.ID,
		ScopeType:     store.RoleScopeProject,
		ScopeID:       project.ID,
		CreatedBy:     "test",
	})
	require.NoError(t, err)

	// Run startup seeding/reconciliation.
	require.NoError(t, BackfillRoleBindings(ctx, s))

	assert.Equal(t, map[string]string{
		"user:" + activeOwner.ID: store.GroupMemberRoleMember,
		"user:" + activeAdmin.ID: store.GroupMemberRoleMember,
	}, membersGroupMap(t, s, project.Slug))

	// Second pass is idempotent (0 changes).
	added, removed, normalized, err := reconcileProjectMembersGroup(ctx, s, project.ID, mg, time.Now())
	require.NoError(t, err)
	assert.Equal(t, 0, added)
	assert.Equal(t, 0, removed)
	assert.Equal(t, 0, normalized)

	// Confirm authorization remains driven exclusively by role bindings.
	staleIdent := NewAuthenticatedUser(staleCreator.ID, staleCreator.Email, staleCreator.DisplayName, store.UserRoleMember, "api")
	assert.False(t, srv.authzService.CheckAccess(ctx, staleIdent, projectResource(project), ActionRead).Allowed)
}

func TestProjectMembersGroupSync_AuthzInvariantsFailClosed(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	owner := seedSyncTestUser(t, s, "mgs-authz-owner", "mgs-authz-owner@test.com")
	outsider := seedSyncTestUser(t, s, "mgs-authz-outsider", "mgs-authz-outsider@test.com")

	rec := doRequestAsUser(t, srv, owner, http.MethodPost, "/api/v1/projects", CreateProjectRequest{
		Name: "Authz Invariant Project",
		Slug: "authz-invariant-project",
	})
	require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())
	var project store.Project
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&project))

	// Even if an outsider is manually placed in project:<slug>:members without
	// a project-scoped role binding, they gain zero project authorization.
	mg, err := s.GetGroupBySlug(ctx, projectMembersGroupSlug(project.Slug))
	require.NoError(t, err)
	require.NoError(t, s.AddGroupMember(ctx, &store.GroupMember{
		GroupID:    mg.ID,
		MemberType: store.GroupMemberTypeUser,
		MemberID:   outsider.ID,
		Role:       store.GroupMemberRoleMember,
	}))

	outsiderIdent := NewAuthenticatedUser(outsider.ID, outsider.Email, outsider.DisplayName, store.UserRoleMember, "api")
	assert.False(t, srv.authzService.CheckAccess(ctx, outsiderIdent, projectResource(&project), ActionRead).Allowed,
		"members-group membership alone must not grant project read")
	assert.False(t, srv.authzService.CheckAccess(ctx, outsiderIdent, projectResource(&project), ActionUpdate).Allowed,
		"members-group membership alone must not grant project update")

	// A project owner (with role=member in the collaboration group and no
	// Group.OwnerID) still cannot mutate the members group via the group API.
	rec = doRequestAsUser(t, srv, owner, http.MethodPost, "/api/v1/groups/"+mg.ID+"/members", map[string]string{
		"memberType": store.GroupMemberTypeUser,
		"memberId":   outsider.ID,
	})
	assert.Equal(t, http.StatusForbidden, rec.Code,
		"non-hub-admin must not mutate system project members group via group API; body: %s", rec.Body.String())
}
