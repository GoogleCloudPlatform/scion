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
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Review N5: decide step 0c and the delegation check do not depend on the
// clamp's kind cache. An authorization service whose store is not the
// clamped store reads the kind uncached and still refuses a deny-classified
// permission to an admin kind; a human super-admin is unaffected.
func TestTestAdminPolicy_CageWithoutKindCache(t *testing.T) {
	ctx := context.Background()
	s, err := hubtestutil.OpenMigratedTestStore(t)
	require.NoError(t, err)

	superRD, err := s.CreateRoleDefinition(ctx, &store.RoleDefinition{
		Name:        store.SystemRoleSuperAdmin,
		ScopeType:   store.RoleScopeSystem,
		Permissions: []string{"hub.config.update"},
	})
	require.NoError(t, err)

	exp := time.Now().UTC().Add(time.Hour)
	human := &store.User{
		ID: api.NewUUID(), Email: "tsa-nc-human@test.local", DisplayName: "Human",
		Role: store.UserRoleAdmin, Status: store.UserStatusActive, Kind: store.UserKindHuman,
	}
	require.NoError(t, s.CreateUser(ctx, human))
	_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: superRD.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      human.ID,
		ScopeType:        store.RoleScopeSystem,
		CreatedBy:        store.SystemReconcileCreatedBy,
	})
	require.NoError(t, err)

	purpose := "cage without kind cache test"
	issuance := api.NewUUID()
	testAdmin := &store.User{
		ID:          api.NewUUID(),
		Email:       "tsa-nc-admin@" + store.TestAdminEmailDomain(store.UserKindTestSuperAdmin),
		DisplayName: "Test Super Admin",
		Role:        store.TestAdminRole(store.UserKindTestSuperAdmin),
		Status:      store.UserStatusActive,
		Kind:        store.UserKindTestSuperAdmin,
		ExpiresAt:   &exp,
		IssuedBy:    &human.ID,
		Purpose:     &purpose,
		IssuanceID:  &issuance,
		Created:     time.Now().UTC(),
	}
	_, err = s.CreateTestAdminUser(ctx, testAdmin, superRD.ID)
	require.NoError(t, err)

	seams := authzSeams{
		Classifier: withStoreStubClassifier{},
		Attestor:   withStoreStubAttestor{},
		Callers:    withStoreStubCallers{},
		Identities: withStoreStubIdentities{},
	}
	svc := newAuthzServiceWithSeams(s, slog.Default(), seams, authzWiring{
		TestAdminTier: TestAdminTierHooks{Enabled: func(string) bool { return true }, Now: time.Now},
	})
	svc.store = s // the plain store: no clamp, no kind cache
	require.Nil(t, svc.kindCache())

	userIdent := func(u *store.User) principal.UserIdentity {
		return principal.NewAuthenticatedUser(u.ID, u.Email, u.DisplayName, u.Role, "web")
	}
	decide := func(u *store.User) Decision {
		id := userIdent(u)
		return svc.Decide(ctx, AuthzRequest{
			Principal:  svc.principalContext(id),
			Credential: svc.credentialContext(id),
			Resource:   Resource{Type: permissions.ResourceHub, ID: "hub"},
			Permission: "hub.config.update",
		})
	}
	d := decide(testAdmin)
	assert.False(t, d.Allowed)
	assert.Equal(t, DeniedByTestAdminPolicy, d.DeniedBy, d.Reason)
	assert.True(t, decide(human).Allowed, "a human super-admin is unaffected")

	dd := svc.CanDelegate(ctx, userIdent(testAdmin), GrantDescriptor{
		Type:                  GrantTypeCustomRole,
		CustomRolePermissions: []string{"hub.config.update"},
		ScopeType:             store.RoleScopeSystem,
	})
	assert.Equal(t, DeniedByTestAdminPolicy, dd.DeniedBy, dd.Reason)
}
