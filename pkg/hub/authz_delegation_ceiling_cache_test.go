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
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtestutil"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDelegationCeiling_RequestScopedCache(t *testing.T) {
	ctx := context.Background()

	// Without cache
	cache := getDelegationCeilingCache(ctx)
	assert.Nil(t, cache, "no cache in plain context")

	// With cache
	ctx = contextWithDelegationCeilingCache(ctx)
	cache = getDelegationCeilingCache(ctx)
	require.NotNil(t, cache, "cache should be attached to context")

	// Cache stores and retrieves edges
	edges := []*store.DelegationEdge{{ID: "e1", DelegatorID: "d1"}}
	cache.edges["agent:a1"] = edges
	retrieved := cache.edges["agent:a1"]
	assert.Len(t, retrieved, 1, "cached edges should be retrievable")
	assert.Equal(t, "e1", retrieved[0].ID)
}

// TestDelegationCeiling_EffectivePermissionsCacheNotAliased seeds a
// project-scope cache entry with spare capacity containing a sentinel, then
// drives two lookups that each force a project+system permission merge. It
// then re-slices the cache entry out to its capacity and asserts the
// sentinel survives: nothing wrote past the entry's own length.
func TestDelegationCeiling_EffectivePermissionsCacheNotAliased(t *testing.T) {
	ctx := context.Background()
	s, err := hubtestutil.OpenMigratedTestStore(t)
	require.NoError(t, err)
	seams := authzSeams{
		Classifier: withStoreStubClassifier{},
		Attestor:   withStoreStubAttestor{},
		Callers:    withStoreStubCallers{},
		Identities: withStoreStubIdentities{},
	}
	authz := newAuthzServiceWithSeams(s, slog.Default(), seams, authzWiring{})

	userID := api.NewUUID()
	projectID := api.NewUUID()
	require.NoError(t, s.CreateUser(ctx, &store.User{
		ID: userID, Email: "alias@test.com", DisplayName: "alias", Role: store.UserRoleMember, Status: store.UserStatusActive,
	}))
	require.NoError(t, s.CreateProject(ctx, &store.Project{
		ID: projectID, Name: "alias-project", Slug: "alias-project", OwnerID: userID,
	}))
	memberRD, err := s.CreateRoleDefinition(ctx, &store.RoleDefinition{
		Name:        store.ProjectRoleMember,
		ScopeType:   store.RoleScopeProject,
		Permissions: []string{"project.read", "agent.read"},
	})
	require.NoError(t, err)
	_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: memberRD.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      userID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          projectID,
		CreatedBy:        "test",
	})
	require.NoError(t, err)
	require.False(t, authz.IsSystemAdmin(ctx, userID))

	// A system-scoped role granting a permission distinct from the seeded
	// project-scope cache entry below, so the merge actually appends
	// something.
	now := time.Now()
	rd, err := s.CreateRoleDefinition(ctx, &store.RoleDefinition{
		ID:          api.NewUUID(),
		Name:        "alias-sys-role",
		Description: "test role granting a system-scoped permission",
		ScopeType:   store.RoleScopeSystem,
		Permissions: []string{"agent.create"},
		CreatedAt:   now,
		UpdatedAt:   now,
	})
	require.NoError(t, err)
	_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: rd.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      userID,
		ScopeType:        store.RoleScopeSystem,
		CreatedBy:        "test",
	})
	require.NoError(t, err)

	cacheCtx := contextWithDelegationCeilingCache(ctx)
	cache := getDelegationCeilingCache(cacheCtx)
	require.NotNil(t, cache)
	key := store.RoleBindingPrincipalUser + ":" + userID + ":" + store.RoleScopeProject + ":" + projectID

	seeded := make([]string, 1, 8)
	seeded[0] = "project.read"
	full := seeded[:cap(seeded)]
	for i := 1; i < len(full); i++ {
		full[i] = "SENTINEL"
	}
	cache.perms[key] = seeded[:1]

	resource := Resource{Type: "project", ID: projectID}
	for i, permID := range []string{"project.read", "agent.create"} {
		allowed, reason, err := authz.evaluateUserDelegatorAuthority(
			cacheCtx, userID, resource, ActionRead, permID, store.RoleScopeProject, projectID)
		require.NoErrorf(t, err, "lookup %d", i)
		assert.Truef(t, allowed, "lookup %d (%s): %s", i, permID, reason)
	}

	cached := cache.perms[key]
	require.Equal(t, 1, len(cached), "cached project-scope perms entry length must not change")
	require.Equal(t, "project.read", cached[0])
	beyond := cached[:cap(cached)]
	for i := 1; i < len(beyond); i++ {
		assert.Equalf(t, "SENTINEL", beyond[i],
			"system-permission merge must not write into the cached slice's backing array at index %d", i)
	}
}

// TestDelegationCeiling_CachedAuthorityFaultMapsToResolutionError pins that a
// cached delegatorAuthorityResult error in delegationCeilingCache maps to
// DenyCauseResolutionError with a nil error from checkDelegationCeiling.
func TestDelegationCeiling_CachedAuthorityFaultMapsToResolutionError(t *testing.T) {
	ctx := context.Background()
	s, err := hubtestutil.OpenMigratedTestStore(t)
	require.NoError(t, err)
	seams := authzSeams{
		Classifier: withStoreStubClassifier{},
		Attestor:   withStoreStubAttestor{},
		Callers:    withStoreStubCallers{},
		Identities: withStoreStubIdentities{},
	}
	authz := newAuthzServiceWithSeams(s, slog.Default(), seams, authzWiring{})

	userID := api.NewUUID()
	projectID := api.NewUUID()
	agentID := api.NewUUID()
	require.NoError(t, s.CreateUser(ctx, &store.User{
		ID: userID, Email: "cache-fault@test.local", DisplayName: "User", Role: store.UserRoleMember, Status: store.UserStatusActive,
	}))
	require.NoError(t, s.CreateProject(ctx, &store.Project{
		ID: projectID, Name: "cache-fault-proj", Slug: "cache-fault-proj", OwnerID: userID,
	}))
	require.NoError(t, s.CreateAgent(ctx, &store.Agent{
		ID: agentID, Slug: "cache-fault-agent", Name: "cache-fault-agent", ProjectID: projectID, OwnerID: userID, Ancestry: []string{userID},
	}))
	require.NoError(t, s.CreateDelegationEdge(ctx, &store.DelegationEdge{
		ID: api.NewUUID(), DelegatorType: store.DelegationPrincipalUser, DelegatorID: userID,
		DelegateType: store.DelegationPrincipalAgent, DelegateID: agentID,
		ScopeType: store.RoleScopeProject, ScopeID: projectID, Role: string(AgentRoleFull), Active: true,
		EffectCeiling: store.EffectCeiling{Kind: store.EffectCeilingPrincipal},
	}))

	ctx = contextWithDelegationCeilingCache(ctx)
	cache := getDelegationCeilingCache(ctx)
	res := Resource{Type: "agent", ID: agentID, ParentType: "project", ParentID: projectID, OwnerID: userID}
	req := AuthzRequest{Resource: res, Action: ActionAttach, Permission: "agent.attach"}
	key := userID + "|" + req.Resource.Type + "|" + req.Resource.ID + "|" + req.Resource.ParentType + "|" + req.Resource.ParentID + "|" + string(req.Action) + "|" + req.Permission + "|" + store.RoleScopeProject + "|" + projectID
	cache.authority[key] = delegatorAuthorityResult{
		allowed: false,
		reason:  "relationship project access check failed (fail-closed)",
		err:     errCeilingProjectAccessFault,
	}
	var cause DenyCause
	allowed, _, cerr := authz.checkDelegationCeiling(ctx, req, req.Permission, agentID, nil, &cause)
	require.NoError(t, cerr)
	assert.False(t, allowed)
	assert.Equal(t, DenyCauseResolutionError, cause)
}
