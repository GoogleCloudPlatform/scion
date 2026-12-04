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
	"log/slog"
	"sync/atomic"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtestutil"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRelationshipProjectAccess_StagePlacement pins that the stage runs
// after the hub-attested ancestry stage and before the relationship fact.
func TestRelationshipProjectAccess_StagePlacement(t *testing.T) {
	ctx := context.Background()
	st, err := hubtestutil.OpenMigratedTestStore(t)
	require.NoError(t, err)
	ownerID := api.NewUUID()
	projectID := api.NewUUID()
	userID := api.NewUUID()
	require.NoError(t, st.CreateUser(ctx, &store.User{
		ID: ownerID, Email: "rpa-stage-owner@test.local", DisplayName: "Owner", Status: store.UserStatusActive,
	}))
	require.NoError(t, st.CreateProject(ctx, &store.Project{
		ID: projectID, Name: "rpa-stage-proj", Slug: "rpa-stage-proj", OwnerID: ownerID,
	}))
	require.NoError(t, st.CreateUser(ctx, &store.User{
		ID: userID, Email: "rpa-stage-user@test.local", DisplayName: "User", Status: store.UserStatusActive,
	}))

	var bindingCalls atomic.Int64
	counting := &hubstorefakes.HookStore{
		Store: st,
		OnListRoleBindingsForPrincipals: func(ctx context.Context, principals []store.PrincipalRef, scopeTypes, scopeIDs []string) ([]*store.RoleBinding, error) {
			bindingCalls.Add(1)
			return st.ListRoleBindingsForPrincipals(ctx, principals, scopeTypes, scopeIDs)
		},
	}
	seams := authzSeams{
		Classifier: withStoreStubClassifier{},
		Attestor:   withStoreStubAttestor{},
		Callers:    withStoreStubCallers{},
		Identities: withStoreStubIdentities{},
	}
	authz := newAuthzServiceWithSeams(counting, slog.Default(), seams, authzWiring{})

	u := principal.NewAuthenticatedUser(userID, "rpa-stage-user@test.local", "User", store.UserRoleMember, "web")
	pc := authz.principalContext(u)
	res := Resource{
		Type:       "agent",
		ID:         api.NewUUID(),
		ParentType: "project",
		ParentID:   projectID,
		OwnerID:    userID,
		Ancestry:   []string{userID},
	}
	access := &relationshipProjectAccess{memo: &ProjectAdmissionCache{}}

	factCalled := false
	c := relationshipCandidate{
		rule: RelationshipRuleOwner,
		fact: func(context.Context) (*SharingSource, bool, string, error) {
			factCalled = true
			return nil, true, "", nil
		},
		decision: Decision{Allowed: true},
	}
	var rejectedBy string
	_, ok, _ := authz.runRelationshipStages(ctx, pc, "user", res, ActionAttach, "agent.attach", nil, c, access,
		func(kind, _ string) { rejectedBy = kind })
	assert.False(t, ok)
	assert.Equal(t, RelationshipRejectProjectAccess, rejectedBy)
	assert.False(t, factCalled, "the relationship fact must not run after a project-access reject")

	// A permission outside the relationship policy is rejected at stage 1,
	// before the project-access stage reads anything.
	before := bindingCalls.Load()
	_, ok, _ = authz.runRelationshipStages(ctx, pc, "user", res, ActionDelete, "project.delete", nil, c, access,
		func(kind, _ string) { rejectedBy = kind })
	assert.False(t, ok)
	assert.Equal(t, RelationshipRejectPolicy, rejectedBy)
	assert.Equal(t, before, bindingCalls.Load())
}
