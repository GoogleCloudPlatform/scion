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

package authz

import (
	"context"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authzkernel"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGcpServiceAccountResource_Parentage(t *testing.T) {
	tests := []struct {
		name           string
		sa             *store.GCPServiceAccount
		wantType       string
		wantParentType string
		wantParentID   string
		wantHubScoped  bool
	}{
		{
			name:           "nil service account",
			sa:             nil,
			wantType:       "",
			wantParentType: "",
			wantParentID:   "",
			wantHubScoped:  false,
		},
		{
			name: "well-formed hub-scoped with scope ID",
			sa: &store.GCPServiceAccount{
				ID:        "sa-hub-1",
				Scope:     store.ScopeHub,
				ScopeID:   "hub-instance-1",
				CreatedBy: "user-1",
			},
			wantType:       "gcp_service_account",
			wantParentType: "system",
			wantParentID:   "",
			wantHubScoped:  true,
		},
		{
			name: "well-formed hub-scoped without scope ID",
			sa: &store.GCPServiceAccount{
				ID:        "sa-hub-2",
				Scope:     store.ScopeHub,
				CreatedBy: "user-1",
			},
			wantType:       "gcp_service_account",
			wantParentType: "system",
			wantParentID:   "",
			wantHubScoped:  true,
		},
		{
			name: "well-formed project-scoped",
			sa: &store.GCPServiceAccount{
				ID:        "sa-proj-1",
				Scope:     store.ScopeProject,
				ScopeID:   "proj-1",
				CreatedBy: "user-1",
			},
			wantType:       "gcp_service_account",
			wantParentType: "project",
			wantParentID:   "proj-1",
			wantHubScoped:  false,
		},
		{
			name: "malformed project-scoped with empty scope ID",
			sa: &store.GCPServiceAccount{
				ID:        "sa-proj-empty",
				Scope:     store.ScopeProject,
				ScopeID:   "",
				CreatedBy: "user-1",
			},
			wantType:       "gcp_service_account",
			wantParentType: "",
			wantParentID:   "",
			wantHubScoped:  false,
		},
		{
			name: "user-scoped with scope ID",
			sa: &store.GCPServiceAccount{
				ID:        "sa-user-1",
				Scope:     store.ScopeUser,
				ScopeID:   "user-1",
				CreatedBy: "user-1",
			},
			wantType:       "gcp_service_account",
			wantParentType: "",
			wantParentID:   "",
			wantHubScoped:  false,
		},
		{
			name: "user-scoped without scope ID",
			sa: &store.GCPServiceAccount{
				ID:        "sa-user-2",
				Scope:     store.ScopeUser,
				CreatedBy: "user-1",
			},
			wantType:       "gcp_service_account",
			wantParentType: "",
			wantParentID:   "",
			wantHubScoped:  false,
		},
		{
			name: "empty scope",
			sa: &store.GCPServiceAccount{
				ID:        "sa-empty-scope",
				Scope:     "",
				CreatedBy: "user-1",
			},
			wantType:       "gcp_service_account",
			wantParentType: "",
			wantParentID:   "",
			wantHubScoped:  false,
		},
		{
			name: "unknown scope",
			sa: &store.GCPServiceAccount{
				ID:        "sa-unknown-scope",
				Scope:     "organization",
				ScopeID:   "org-1",
				CreatedBy: "user-1",
			},
			wantType:       "gcp_service_account",
			wantParentType: "",
			wantParentID:   "",
			wantHubScoped:  false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := GcpServiceAccountResource(tc.sa)
			assert.Equal(t, tc.wantType, r.Type)
			assert.Equal(t, tc.wantParentType, r.ParentType)
			assert.Equal(t, tc.wantParentID, r.ParentID)
			if tc.sa != nil {
				assert.Equal(t, tc.sa.ID, r.ID)
				assert.Equal(t, tc.sa.CreatedBy, r.OwnerID)
			}
			assert.Equal(t, tc.wantHubScoped, IsHubScopedResource(r))
			assert.Equal(t, tc.wantHubScoped, IsHubScopedServiceAccount(r))
		})
	}
}

func TestIsHubScopedResource_Parentage(t *testing.T) {
	tests := []struct {
		name     string
		resource authzkernel.Resource
		want     bool
	}{
		{
			name:     "well-formed system parent",
			resource: authzkernel.Resource{Type: "gcp_service_account", ID: "sa-1", ParentType: "system"},
			want:     true,
		},
		{
			name:     "HubScopedResource constructor",
			resource: HubScopedResource("gcp_service_account", "sa-1"),
			want:     true,
		},
		{
			name:     "system parent with non-empty parent ID is malformed",
			resource: authzkernel.Resource{Type: "gcp_service_account", ID: "sa-1", ParentType: "system", ParentID: "extra"},
			want:     false,
		},
		{
			name:     "parentless resource is not hub-scoped",
			resource: authzkernel.Resource{Type: "gcp_service_account", ID: "sa-1"},
			want:     false,
		},
		{
			name:     "empty resource is not hub-scoped",
			resource: authzkernel.Resource{},
			want:     false,
		},
		{
			name:     "project-scoped resource",
			resource: authzkernel.Resource{Type: "gcp_service_account", ID: "sa-1", ParentType: "project", ParentID: "proj-1"},
			want:     false,
		},
		{
			name:     "malformed project-scoped resource without parent ID",
			resource: authzkernel.Resource{Type: "gcp_service_account", ID: "sa-1", ParentType: "project"},
			want:     false,
		},
		{
			name:     "user-scoped parent type",
			resource: authzkernel.Resource{Type: "gcp_service_account", ID: "sa-1", ParentType: "user", ParentID: "user-1"},
			want:     false,
		},
		{
			name:     "unknown parent type without parent ID",
			resource: authzkernel.Resource{Type: "gcp_service_account", ID: "sa-1", ParentType: "org"},
			want:     false,
		},
		{
			name:     "unknown parent type with parent ID",
			resource: authzkernel.Resource{Type: "gcp_service_account", ID: "sa-1", ParentType: "org", ParentID: "org-1"},
			want:     false,
		},
		{
			name:     "orphan parent ID with empty parent type",
			resource: authzkernel.Resource{Type: "gcp_service_account", ID: "sa-1", ParentID: "proj-1"},
			want:     false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, IsHubScopedResource(tc.resource))
		})
	}
}

func TestIsHubScopedServiceAccount_Parentage(t *testing.T) {
	tests := []struct {
		name     string
		resource authzkernel.Resource
		want     bool
	}{
		{
			name:     "well-formed hub-scoped SA",
			resource: HubScopedResource("gcp_service_account", "sa-1"),
			want:     true,
		},
		{
			name:     "wrong resource type with system parent",
			resource: HubScopedResource("group", "g-1"),
			want:     false,
		},
		{
			name:     "parentless SA",
			resource: authzkernel.Resource{Type: "gcp_service_account", ID: "sa-1"},
			want:     false,
		},
		{
			name:     "empty resource",
			resource: authzkernel.Resource{},
			want:     false,
		},
		{
			name:     "project-scoped SA",
			resource: authzkernel.Resource{Type: "gcp_service_account", ID: "sa-1", ParentType: "project", ParentID: "proj-1"},
			want:     false,
		},
		{
			name:     "malformed system parent with parent ID",
			resource: authzkernel.Resource{Type: "gcp_service_account", ID: "sa-1", ParentType: "system", ParentID: "hub-1"},
			want:     false,
		},
		{
			name:     "unknown parent type",
			resource: authzkernel.Resource{Type: "gcp_service_account", ID: "sa-1", ParentType: "unknown"},
			want:     false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, IsHubScopedServiceAccount(tc.resource))
		})
	}
}

func TestEvaluateBearerGate_HubBoundaryTokenDeniedOnHubScopedSA(t *testing.T) {
	authzSvc := &AuthzService{}
	ctx := context.Background()
	pc := authzkernel.PrincipalContext{Kind: authzkernel.PrincipalKindUser, ID: "user-admin"}
	hubSA := GcpServiceAccountResource(&store.GCPServiceAccount{
		ID:        "sa-hub-1",
		Scope:     store.ScopeHub,
		ScopeID:   "hub-instance-1",
		CreatedBy: "user-admin",
	})
	require.True(t, IsHubScopedServiceAccount(hubSA))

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
			in := bearerGateInputs{
				boundary: principal.TokenBoundary{Kind: principal.BoundaryKindHub},
				ceiling: permissions.FrozenPermissionCeiling{
					Version:       permissions.CeilingVersionV1,
					PermissionIDs: []string{tc.permissionID},
				},
			}
			var trace BearerGateTrace
			denied := authzSvc.EvaluateBearerGate(ctx, pc, in, hubSA, TargetScopeEvidence{}, tc.action, tc.permissionID, nil, &trace)
			require.NotNil(t, denied, "hub-boundary token with %s must stay denied on hub-scoped SA", tc.permissionID)
			assert.False(t, denied.Allowed)
			assert.Equal(t, BearerReasonHubLevelResource, denied.Reason)
			assert.Equal(t, bearerStageOutsideBoundary, trace.Stage)
		})
	}
}
