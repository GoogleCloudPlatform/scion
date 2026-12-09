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

package authz

import (
	"context"
	"log/slog"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authzkernel"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtestutil"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestGcpServiceAccountParentage_CallerAssignAndCapabilities verifies that a
// hub member receives assign and advertises assign in ComputeCapabilities only
// for a well-formed hub-scoped GCP service account, and not for user-scoped,
// project-scoped, malformed, parentless, empty, or unknown-parent resources.
func TestGcpServiceAccountParentage_CallerAssignAndCapabilities(t *testing.T) {
	ctx := context.Background()
	st, err := hubtestutil.OpenMigratedTestStore(t)
	require.NoError(t, err)

	memberID := api.NewUUID()
	otherOwnerID := api.NewUUID()
	projectID := api.NewUUID()
	require.NoError(t, st.CreateUser(ctx, &store.User{
		ID: memberID, Email: "sa-parentage-member@test.local", DisplayName: "Member", Status: store.UserStatusActive,
	}))
	require.NoError(t, st.CreateUser(ctx, &store.User{
		ID: otherOwnerID, Email: "sa-parentage-other@test.local", DisplayName: "Other", Status: store.UserStatusActive,
	}))
	require.NoError(t, st.CreateProject(ctx, &store.Project{
		ID: projectID, Name: "sa-parentage-proj", Slug: "sa-parentage-proj", OwnerID: otherOwnerID,
	}))

	hubMembersGroup, err := st.GetGroupBySlug(ctx, HubMembersSlug)
	if err != nil {
		hubMembersGroup = &store.Group{
			ID:        api.NewUUID(),
			Name:      "Hub Members",
			Slug:      HubMembersSlug,
			GroupType: store.GroupTypeExplicit,
		}
		require.NoError(t, st.CreateGroup(ctx, hubMembersGroup))
	}
	require.NoError(t, st.AddGroupMember(ctx, &store.GroupMember{
		GroupID:    hubMembersGroup.ID,
		MemberType: store.GroupMemberTypeUser,
		MemberID:   memberID,
		Role:       store.GroupMemberRoleMember,
	}))

	authzSvc := NewAuthzServiceWithSeams(st, slog.Default(), noOpTestSeams(), AuthzWiring{})
	member := principal.NewAuthenticatedUser(memberID, "sa-parentage-member@test.local", "Member", store.UserRoleMember, "api")

	cases := []struct {
		name       string
		resource   authzkernel.Resource
		wantAssign bool
	}{
		{
			name: "well-formed hub-scoped SA grants assign",
			resource: GcpServiceAccountResource(&store.GCPServiceAccount{
				ID:        "sa-hub-ok",
				Scope:     store.ScopeHub,
				ScopeID:   "hub",
				CreatedBy: otherOwnerID,
			}),
			wantAssign: true,
		},
		{
			name: "user-scoped SA does not grant hub assign",
			resource: GcpServiceAccountResource(&store.GCPServiceAccount{
				ID:        "sa-user",
				Scope:     store.ScopeUser,
				ScopeID:   otherOwnerID,
				CreatedBy: otherOwnerID,
			}),
			wantAssign: false,
		},
		{
			name: "project-scoped SA does not grant hub assign",
			resource: GcpServiceAccountResource(&store.GCPServiceAccount{
				ID:        "sa-project",
				Scope:     store.ScopeProject,
				ScopeID:   projectID,
				CreatedBy: otherOwnerID,
			}),
			wantAssign: false,
		},
		{
			name: "malformed project-scoped SA with empty scope ID does not grant hub assign",
			resource: GcpServiceAccountResource(&store.GCPServiceAccount{
				ID:        "sa-project-empty",
				Scope:     store.ScopeProject,
				ScopeID:   "",
				CreatedBy: otherOwnerID,
			}),
			wantAssign: false,
		},
		{
			name: "unknown-scope SA does not grant hub assign",
			resource: GcpServiceAccountResource(&store.GCPServiceAccount{
				ID:        "sa-unknown-scope",
				Scope:     "unknown",
				ScopeID:   "x",
				CreatedBy: otherOwnerID,
			}),
			wantAssign: false,
		},
		{
			name: "parentless resource literal does not grant hub assign",
			resource: authzkernel.Resource{
				Type:    "gcp_service_account",
				ID:      "sa-parentless",
				OwnerID: otherOwnerID,
			},
			wantAssign: false,
		},
		{
			name:       "empty resource does not grant hub assign",
			resource:   authzkernel.Resource{},
			wantAssign: false,
		},
		{
			name: "unknown parent type does not grant hub assign",
			resource: authzkernel.Resource{
				Type:       "gcp_service_account",
				ID:         "sa-unknown-parent",
				ParentType: "org",
				OwnerID:    otherOwnerID,
			},
			wantAssign: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			decision := authzSvc.CheckAccess(ctx, member, tc.resource, authzkernel.ActionAssign)
			assert.Equal(t, tc.wantAssign, decision.Allowed, "CheckAccess(assign) reason=%q", decision.Reason)

			caps := authzSvc.ComputeCapabilities(ctx, member, tc.resource)
			if tc.wantAssign {
				assert.Contains(t, caps.Actions, string(authzkernel.ActionAssign))
			} else {
				assert.NotContains(t, caps.Actions, string(authzkernel.ActionAssign))
			}
		})
	}
}

// TestGcpServiceAccountParentage_HubBoundaryTokenDeniedEndToEnd verifies that
// even when the token holder is an admin whose session is allowed on a
// hub-scoped SA, a hub-boundary UAT is denied for every gcp_service_account
// action on that hub-scoped SA.
func TestGcpServiceAccountParentage_HubBoundaryTokenDeniedEndToEnd(t *testing.T) {
	ctx := context.Background()
	st, err := hubtestutil.OpenMigratedTestStore(t)
	require.NoError(t, err)

	adminID := api.NewUUID()
	require.NoError(t, st.CreateUser(ctx, &store.User{
		ID: adminID, Email: "sa-hub-uat-admin@test.local", DisplayName: "Admin", Status: store.UserStatusActive,
	}))
	hubAdminRole, err := st.CreateRoleDefinition(ctx, &store.RoleDefinition{
		Name:      store.SystemRoleHubAdmin,
		ScopeType: store.RoleScopeSystem,
		Permissions: []string{
			"gcp_service_account.read",
			"gcp_service_account.verify",
			"gcp_service_account.assign",
			"gcp_service_account.delete",
			"gcp_service_account.create",
			"gcp_service_account.list",
			"gcp_service_account.mint",
			"gcp_service_account.use",
		},
	})
	require.NoError(t, err)
	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: hubAdminRole.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      adminID,
		ScopeType:        store.RoleScopeSystem,
		CreatedBy:        "test",
	})
	require.NoError(t, err)

	authzSvc := NewAuthzServiceWithSeams(st, slog.Default(), noOpTestSeams(), AuthzWiring{})
	admin := principal.NewAuthenticatedUser(adminID, "sa-hub-uat-admin@test.local", "Admin", store.UserRoleAdmin, "api")
	hubSA := GcpServiceAccountResource(&store.GCPServiceAccount{
		ID:        "sa-hub-uat",
		Scope:     store.ScopeHub,
		ScopeID:   "hub",
		CreatedBy: adminID,
	})

	cases := []struct {
		name         string
		action       authzkernel.Action
		scope        string
		permissionID string
	}{
		{"read", authzkernel.ActionRead, "gcp_service_account:read", "gcp_service_account.read"},
		{"verify", authzkernel.ActionVerify, "gcp_service_account:verify", "gcp_service_account.verify"},
		{"assign", authzkernel.ActionAssign, "gcp_service_account:assign", "gcp_service_account.assign"},
		{"delete", authzkernel.ActionDelete, "", "gcp_service_account.delete"},
		{"create", authzkernel.ActionCreate, "", "gcp_service_account.create"},
		{"list", authzkernel.ActionList, "gcp_service_account:list", "gcp_service_account.list"},
		{"mint", authzkernel.ActionMint, "", "gcp_service_account.mint"},
		{"use", authzkernel.ActionUse, "", "gcp_service_account.use"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sessionDecision := authzSvc.CheckAccess(ctx, admin, hubSA, tc.action)
			assert.True(t, sessionDecision.Allowed, "admin session must remain allowed on hub-scoped SA: %q", sessionDecision.Reason)

			var scopes []string
			if tc.scope != "" {
				scopes = []string{tc.scope}
			}
			ceiling := permissions.FrozenPermissionCeiling{
				Version:       permissions.CeilingVersionV1,
				PermissionIDs: []string{tc.permissionID},
			}
			hubToken := principal.NewScopedUserIdentityWithBoundaryAndDecoration(
				admin,
				principal.TokenBoundary{Kind: principal.BoundaryKindHub},
				scopes,
				api.NewUUID(),
				ceiling,
				nil,
			)
			tokenDecision := authzSvc.CheckAccess(ctx, hubToken, hubSA, tc.action)
			assert.False(t, tokenDecision.Allowed, "hub-boundary UAT with %s must stay denied on hub-scoped SA", tc.permissionID)
			assert.Equal(t, BearerReasonHubLevelResource, tokenDecision.Reason)
		})
	}
}

// TestGcpServiceAccountOwnerRule_AssignRequiresProjectParent verifies that
// ownership grants ActionAssign on a gcp_service_account only when the resource
// carries a well-formed project parent (ParentType "project" with non-empty
// ParentID). Parentless user-scoped, malformed, empty, or unknown-scope SAs do
// not admit assign in CheckAccess or ComputeCapabilities, while read, delete,
// and verify remain available to the creator on a user-scoped SA.
func TestGcpServiceAccountOwnerRule_AssignRequiresProjectParent(t *testing.T) {
	ctx := context.Background()
	st, err := hubtestutil.OpenMigratedTestStore(t)
	require.NoError(t, err)

	creatorID := api.NewUUID()
	projectID := api.NewUUID()
	require.NoError(t, st.CreateUser(ctx, &store.User{
		ID: creatorID, Email: "sa-owner-assign@test.local", DisplayName: "Creator", Status: store.UserStatusActive,
	}))
	proj := &store.Project{
		ID: projectID, Name: "sa-owner-assign-proj", Slug: "sa-owner-assign-proj", OwnerID: creatorID,
	}
	require.NoError(t, st.CreateProject(ctx, proj))
	// Grant project.read only (not gcp_service_account.assign) so creator has
	// active project access for RelationshipProjectAccessStage while assign on
	// the project-scoped SA is exercised strictly through RelationshipRuleOwner.
	viewerRole, err := st.CreateRoleDefinition(ctx, &store.RoleDefinition{
		Name:        "sa-owner-proj-viewer",
		ScopeType:   store.RoleScopeProject,
		Permissions: []string{"project.read"},
	})
	require.NoError(t, err)
	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: viewerRole.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      creatorID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          projectID,
		CreatedBy:        "test",
	})
	require.NoError(t, err)

	authzSvc := NewAuthzServiceWithSeams(st, slog.Default(), noOpTestSeams(), AuthzWiring{})
	creator := principal.NewAuthenticatedUser(creatorID, "sa-owner-assign@test.local", "Creator", store.UserRoleMember, "api")

	cases := []struct {
		name       string
		resource   authzkernel.Resource
		wantAssign bool
		wantOwner  bool
	}{
		{
			name: "well-formed project-scoped SA admits assign via owner",
			resource: GcpServiceAccountResource(&store.GCPServiceAccount{
				ID:        "sa-owner-proj-ok",
				Scope:     store.ScopeProject,
				ScopeID:   projectID,
				CreatedBy: creatorID,
			}),
			wantAssign: true,
			wantOwner:  true,
		},
		{
			name: "user-scoped SA denies assign via owner",
			resource: GcpServiceAccountResource(&store.GCPServiceAccount{
				ID:        "sa-owner-user",
				Scope:     store.ScopeUser,
				ScopeID:   creatorID,
				CreatedBy: creatorID,
			}),
			wantAssign: false,
			wantOwner:  true,
		},
		{
			name: "malformed project-scoped SA with empty scope ID denies assign",
			resource: GcpServiceAccountResource(&store.GCPServiceAccount{
				ID:        "sa-owner-proj-empty",
				Scope:     store.ScopeProject,
				ScopeID:   "",
				CreatedBy: creatorID,
			}),
			wantAssign: false,
			wantOwner:  true,
		},
		{
			name: "empty-scope SA denies assign",
			resource: GcpServiceAccountResource(&store.GCPServiceAccount{
				ID:        "sa-owner-empty-scope",
				Scope:     "",
				CreatedBy: creatorID,
			}),
			wantAssign: false,
			wantOwner:  true,
		},
		{
			name: "unknown-scope SA denies assign",
			resource: GcpServiceAccountResource(&store.GCPServiceAccount{
				ID:        "sa-owner-unknown-scope",
				Scope:     "organization",
				ScopeID:   "org-1",
				CreatedBy: creatorID,
			}),
			wantAssign: false,
			wantOwner:  true,
		},
		{
			name: "parentless resource literal denies assign",
			resource: authzkernel.Resource{
				Type:    "gcp_service_account",
				ID:      "sa-owner-parentless",
				OwnerID: creatorID,
			},
			wantAssign: false,
			wantOwner:  true,
		},
		{
			name: "unknown parent type denies assign",
			resource: authzkernel.Resource{
				Type:       "gcp_service_account",
				ID:         "sa-owner-unknown-parent",
				ParentType: "org",
				ParentID:   "org-1",
				OwnerID:    creatorID,
			},
			wantAssign: false,
			wantOwner:  true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assignDecision := authzSvc.CheckAccess(ctx, creator, tc.resource, authzkernel.ActionAssign)
			assert.Equal(t, tc.wantAssign, assignDecision.Allowed, "CheckAccess(assign) reason=%q", assignDecision.Reason)

			caps := authzSvc.ComputeCapabilities(ctx, creator, tc.resource)
			if tc.wantAssign {
				assert.Contains(t, caps.Actions, string(authzkernel.ActionAssign))
			} else {
				assert.NotContains(t, caps.Actions, string(authzkernel.ActionAssign))
			}

			if tc.wantOwner {
				for _, action := range []authzkernel.Action{authzkernel.ActionRead, authzkernel.ActionDelete, authzkernel.ActionVerify} {
					d := authzSvc.CheckAccess(ctx, creator, tc.resource, action)
					assert.True(t, d.Allowed, "owner CheckAccess(%s) should stay allowed: %q", action, d.Reason)
				}
			}
		})
	}
}
