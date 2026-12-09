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
// even when the token holder is a super-admin whose session is allowed on a
// hub-scoped SA, a hub-boundary UAT holding gcp_service_account:read, verify,
// or assign is still denied on that hub-scoped SA.
func TestGcpServiceAccountParentage_HubBoundaryTokenDeniedEndToEnd(t *testing.T) {
	ctx := context.Background()
	st, err := hubtestutil.OpenMigratedTestStore(t)
	require.NoError(t, err)

	adminID := api.NewUUID()
	require.NoError(t, st.CreateUser(ctx, &store.User{
		ID: adminID, Email: "sa-hub-uat-admin@test.local", DisplayName: "Admin", Status: store.UserStatusActive,
	}))
	hubAdminRole, err := st.CreateRoleDefinition(ctx, &store.RoleDefinition{
		Name:        store.SystemRoleHubAdmin,
		ScopeType:   store.RoleScopeSystem,
		Permissions: []string{"gcp_service_account.read", "gcp_service_account.verify", "gcp_service_account.assign"},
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
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sessionDecision := authzSvc.CheckAccess(ctx, admin, hubSA, tc.action)
			assert.True(t, sessionDecision.Allowed, "admin session must remain allowed on hub-scoped SA: %q", sessionDecision.Reason)

			ceiling := permissions.FrozenPermissionCeiling{
				Version:       permissions.CeilingVersionV1,
				PermissionIDs: []string{tc.permissionID},
			}
			hubToken := principal.NewScopedUserIdentityWithBoundaryAndDecoration(
				admin,
				principal.TokenBoundary{Kind: principal.BoundaryKindHub},
				[]string{tc.scope},
				api.NewUUID(),
				ceiling,
				nil,
			)
			tokenDecision := authzSvc.CheckAccess(ctx, hubToken, hubSA, tc.action)
			assert.False(t, tokenDecision.Allowed, "hub-boundary UAT with %s must stay denied on hub-scoped SA", tc.scope)
			assert.Equal(t, BearerReasonHubLevelResource, tokenDecision.Reason)
		})
	}
}
