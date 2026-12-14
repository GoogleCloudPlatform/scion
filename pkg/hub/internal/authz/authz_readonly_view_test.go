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
	"sync/atomic"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authzkernel"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/dryrun"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtestutil"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/require"
)

type countingDecisionAuditEmitter struct {
	count atomic.Int32
}

func (e *countingDecisionAuditEmitter) EmitDecisionAudit(_ context.Context, _ *store.DecisionAuditRecord) {
	e.count.Add(1)
}

func TestAuthzService_ReadOnlyView_NoAuditIdenticalDecision(t *testing.T) {
	ctx := context.Background()
	st, err := hubtestutil.OpenMigratedTestStore(t)
	require.NoError(t, err)

	emitter := &countingDecisionAuditEmitter{}
	svc := NewAuthzServiceWithSeams(st, slog.Default(), noOpTestSeams(), AuthzWiring{})
	svc.SetDecisionAuditEmitter(emitter)
	svc.DecisionAuditSampleRate = 1.0

	// ReadOnlyView on nil receiver must return nil safely.
	var nilSvc *AuthzService
	require.Nil(t, nilSvc.ReadOnlyView(st))

	roSvc := svc.ReadOnlyView(dryrun.NewReadOnlyStore(st))
	require.NotNil(t, roSvc)
	require.Nil(t, roSvc.decisionAuditEmitter)
	require.True(t, roSvc.readOnly)

	// Seed a project, a role definition granting trigger.read, a user with a
	// direct role binding, and a user granted access via an explicit group
	// membership + group role binding.
	projectID := api.NewUUID()
	directUserID := api.NewUUID()
	groupUserID := api.NewUUID()
	groupID := api.NewUUID()

	require.NoError(t, st.CreateUser(ctx, &store.User{
		ID: directUserID, Email: "ro-direct@test.local", DisplayName: "Direct", Role: store.UserRoleMember, Status: store.UserStatusActive,
	}))
	require.NoError(t, st.CreateUser(ctx, &store.User{
		ID: groupUserID, Email: "ro-group@test.local", DisplayName: "Group", Role: store.UserRoleMember, Status: store.UserStatusActive,
	}))
	require.NoError(t, st.CreateProject(ctx, &store.Project{
		ID: projectID, Name: "ro-view-proj", Slug: "ro-view-proj", OwnerID: directUserID,
	}))
	rd, err := st.CreateRoleDefinition(ctx, &store.RoleDefinition{
		Name:        "ro-trigger-reader",
		ScopeType:   store.RoleScopeProject,
		Permissions: []string{"trigger.read"},
	})
	require.NoError(t, err)
	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: rd.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      directUserID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          projectID,
		CreatedBy:        "test",
	})
	require.NoError(t, err)
	require.NoError(t, st.CreateGroup(ctx, &store.Group{
		ID: groupID, Name: "RO Readers", Slug: "ro-readers", GroupType: store.GroupTypeExplicit,
	}))
	require.NoError(t, st.AddGroupMember(ctx, &store.GroupMember{
		GroupID:    groupID,
		MemberType: store.GroupMemberTypeUser,
		MemberID:   groupUserID,
		Role:       store.GroupMemberRoleMember,
	}))
	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: rd.ID,
		PrincipalType:    store.RoleBindingPrincipalGroup,
		PrincipalID:      groupID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          projectID,
		CreatedBy:        "test",
	})
	require.NoError(t, err)

	cases := []struct {
		name        string
		user        *store.User
		projectID   string
		wantAllowed bool
	}{
		{
			name: "denied_nonexistent_user_and_project",
			user: &store.User{
				ID: "user-ro-view", Email: "missing@test.local", DisplayName: "Missing", Role: store.UserRoleMember,
			},
			projectID:   "proj-ro-view",
			wantAllowed: false,
		},
		{
			name: "allowed_direct_role_binding",
			user: &store.User{
				ID: directUserID, Email: "ro-direct@test.local", DisplayName: "Direct", Role: store.UserRoleMember,
			},
			projectID:   projectID,
			wantAllowed: true,
		},
		{
			name: "allowed_group_role_binding",
			user: &store.User{
				ID: groupUserID, Email: "ro-group@test.local", DisplayName: "Group", Role: store.UserRoleMember,
			},
			projectID:   projectID,
			wantAllowed: true,
		},
	}

	var expectedAudits int32
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ident := principal.NewAuthenticatedUser(tc.user.ID, tc.user.Email, tc.user.DisplayName, tc.user.Role, "web")
			req := AuthzRequest{
				Principal:  svc.PrincipalContext(ident),
				Credential: svc.CredentialContext(ident),
				Resource: authzkernel.Resource{
					Type:       "trigger",
					ParentType: "project",
					ParentID:   tc.projectID,
				},
				Action: authzkernel.ActionRead,
			}

			// Plain context (NO WithDryRunPreview): ReadOnlyView must emit zero audit
			// records by construction while producing the exact same Decision as live.
			roDec := roSvc.Decide(ctx, req)
			require.Equal(t, expectedAudits, emitter.count.Load(), "ReadOnlyView must emit zero decision audit records")
			require.Equal(t, tc.wantAllowed, roDec.Allowed, "reason=%s deniedBy=%s", roDec.Reason, roDec.DeniedBy)

			liveDec := svc.Decide(ctx, req)
			expectedAudits++
			require.Equal(t, expectedAudits, emitter.count.Load(), "live Decide must emit one decision audit record")
			require.Equal(t, liveDec.Allowed, roDec.Allowed)
			require.Equal(t, liveDec.Reason, roDec.Reason)
		})
	}
}
