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

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestPromoteUserToAdmin_RefusesTestIdentity: the `scion admin promote` DB
// path never makes a hub test identity admin.
func TestPromoteUserToAdmin_RefusesTestIdentity(t *testing.T) {
	ctx := context.Background()
	s := newRecoveryTestStore(t)

	exp := time.Now().Add(time.Hour)
	issuer := uuid.NewString()
	fixture := &store.User{
		ID:        uuid.NewString(),
		Email:     "test-identity-abc@" + store.TestFixtureEmailDomain,
		Role:      store.UserRoleMember,
		Status:    store.UserStatusActive,
		Kind:      store.UserKindTestFixture,
		ExpiresAt: &exp,
		IssuedBy:  &issuer,
	}
	require.NoError(t, s.CreateTestFixtureUser(ctx, fixture))

	var out bytes.Buffer
	err := promoteUserToAdmin(ctx, s, fixture.Email, &out)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "test identities cannot be promoted")

	got, err := s.GetUser(ctx, fixture.ID)
	require.NoError(t, err)
	assert.Equal(t, store.UserRoleMember, got.Role)
	bindings, err := s.ListRoleBindingsForPrincipal(ctx, store.RoleBindingPrincipalUser, fixture.ID)
	require.NoError(t, err)
	assert.Empty(t, bindings)
}

// TestPromoteUserToAdmin_RefusesInvitedUser: `scion admin promote` refuses to
// promote an invited user whose hub role is assigned at first sign-in.
func TestPromoteUserToAdmin_RefusesInvitedUser(t *testing.T) {
	ctx := context.Background()
	s := newRecoveryTestStore(t)

	_, err := s.CreateRoleDefinition(ctx, &store.RoleDefinition{
		Name:      store.SystemRoleSuperAdmin,
		ScopeType: store.RoleScopeSystem,
		System:    true,
	})
	require.NoError(t, err)

	invited := &store.User{
		ID:      uuid.NewString(),
		Email:   "pending-admin@example.com",
		Role:    store.UserRoleMember,
		Status:  store.UserStatusInvited,
		Created: time.Now(),
	}
	require.NoError(t, s.CreateUser(ctx, invited))

	var out bytes.Buffer
	err = promoteUserToAdmin(ctx, s, invited.Email, &out)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "hub roles are assigned when the user first signs in")

	got, err := s.GetUser(ctx, invited.ID)
	require.NoError(t, err)
	assert.Equal(t, store.UserRoleMember, got.Role)
	assert.Equal(t, store.UserStatusInvited, got.Status)
	bindings, err := s.ListRoleBindingsForPrincipal(ctx, store.RoleBindingPrincipalUser, invited.ID)
	require.NoError(t, err)
	assert.Empty(t, bindings)
}

type nilTxUserStore struct {
	store.Store
	inTx bool
}

func (s *nilTxUserStore) GetUser(ctx context.Context, id string) (*store.User, error) {
	if s.inTx {
		return nil, nil
	}
	return s.Store.GetUser(ctx, id)
}

func (s *nilTxUserStore) WithTx(ctx context.Context, fn func(tx store.Store) error) error {
	return s.Store.WithTx(ctx, func(tx store.Store) error {
		return fn(&nilTxUserStore{Store: tx, inTx: true})
	})
}

func TestPromoteUserToAdmin_NilTxUserFailsClosed(t *testing.T) {
	ctx := context.Background()
	s := newRecoveryTestStore(t)

	_, err := s.CreateRoleDefinition(ctx, &store.RoleDefinition{
		Name:      store.SystemRoleSuperAdmin,
		ScopeType: store.RoleScopeSystem,
		System:    true,
	})
	require.NoError(t, err)

	active := &store.User{
		ID:      uuid.NewString(),
		Email:   "active-nil-tx@example.com",
		Role:    store.UserRoleMember,
		Status:  store.UserStatusActive,
		Created: time.Now(),
	}
	require.NoError(t, s.CreateUser(ctx, active))

	var out bytes.Buffer
	err = promoteUserToAdmin(ctx, &nilTxUserStore{Store: s}, active.Email, &out)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not found")
}

// TestPromoteUserToAdmin_ConvertsConfigOnlyAdminToProtectedBinding verifies
// that promoting an already-admin user who only holds a system-reconcile
// binding replaces it with a protected admin-api binding and reports the
// conversion.
func TestPromoteUserToAdmin_ConvertsConfigOnlyAdminToProtectedBinding(t *testing.T) {
	ctx := context.Background()
	s := newRecoveryTestStore(t)

	rd, err := s.CreateRoleDefinition(ctx, &store.RoleDefinition{
		Name:      store.SystemRoleSuperAdmin,
		ScopeType: store.RoleScopeSystem,
		System:    true,
	})
	require.NoError(t, err)

	u := &store.User{
		ID:      uuid.NewString(),
		Email:   "config-admin@example.com",
		Role:    store.UserRoleAdmin,
		Status:  store.UserStatusActive,
		Created: time.Now(),
	}
	require.NoError(t, s.CreateUser(ctx, u))
	_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: rd.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      u.ID,
		ScopeType:        store.RoleScopeSystem,
		ScopeID:          "",
		CreatedBy:        store.SystemReconcileCreatedBy,
	})
	require.NoError(t, err)

	var out bytes.Buffer
	require.NoError(t, promoteUserToAdmin(ctx, s, u.Email, &out))
	assert.Contains(t, out.String(), "converted to a protected admin binding")

	bindings, err := s.ListRoleBindingsForPrincipal(ctx, store.RoleBindingPrincipalUser, u.ID)
	require.NoError(t, err)
	require.Len(t, bindings, 1)
	assert.Equal(t, store.AdminAPICreatedBy, bindings[0].CreatedBy)

	// Re-running promote is now a no-op.
	out.Reset()
	require.NoError(t, promoteUserToAdmin(ctx, s, u.Email, &out))
	assert.Contains(t, out.String(), "already an admin with a protected binding")
}

// TestPromoteUserToAdmin_SurvivesRestartWithOtherAdminEmails verifies that a
// user promoted via `scion admin promote` is not demoted on restart when DB
// admin_emails is non-empty and does not list them.
func TestPromoteUserToAdmin_SurvivesRestartWithOtherAdminEmails(t *testing.T) {
	ctx := context.Background()
	s := newRecoveryTestStore(t)

	// Boot a hub so built-in roles (super-admin, hub-member) are seeded.
	hubCfg := hub.DefaultServerConfig()
	hubCfg.DeferAdminReconciliation = true
	srv, err := hub.New(hubCfg, s)
	require.NoError(t, err)
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })

	listedAdmin := &store.User{
		ID:      uuid.NewString(),
		Email:   "listed@example.com",
		Role:    store.UserRoleAdmin,
		Status:  store.UserStatusActive,
		Created: time.Now(),
	}
	promotedUser := &store.User{
		ID:      uuid.NewString(),
		Email:   "breakglass@example.com",
		Role:    store.UserRoleMember,
		Status:  store.UserStatusActive,
		Created: time.Now(),
	}
	require.NoError(t, s.CreateUser(ctx, listedAdmin))
	require.NoError(t, s.CreateUser(ctx, promotedUser))

	// Promote breakglass@example.com via direct-DB CLI helper.
	var out bytes.Buffer
	require.NoError(t, promoteUserToAdmin(ctx, s, promotedUser.Email, &out))

	// Simulate Hub restart where DB access.admin_emails lists only listed@example.com
	// (non-empty and matching an existing user, so demotionSafe is true).
	hub.ApplySnapshot(srv, hub.Layer1Snapshot{
		FromOperationalSettings: true,
		AdminEmails:             []string{listedAdmin.Email},
	})
	srv.ReconcileStartupAdminBindings(ctx)

	got, err := s.GetUser(ctx, promotedUser.ID)
	require.NoError(t, err)
	assert.Equal(t, store.UserRoleAdmin, got.Role, "promoted admin must survive restart even when absent from admin_emails")
}

func TestResetAdminSettingsSection_DeletesManagedAccessRow(t *testing.T) {
	ctx := context.Background()
	s := newRecoveryTestStore(t)

	_, err := s.UpsertHubSetting(ctx, "access", json.RawMessage(`{"authorized_domains":["locked-out.example"]}`), "admin@example.com", -1, "managed")
	require.NoError(t, err)

	var out bytes.Buffer
	require.NoError(t, resetAdminSettingsSection(ctx, s, "access", &out))
	assert.Contains(t, out.String(), "Deleted managed \"access\" settings row")

	_, err = s.GetHubSetting(ctx, "access")
	assert.ErrorIs(t, err, store.ErrNotFound)

	// Re-running when absent is a clean no-op.
	out.Reset()
	require.NoError(t, resetAdminSettingsSection(ctx, s, "access", &out))
	assert.Contains(t, out.String(), "No stored \"access\" settings row found")
}

func TestResetAdminSettingsSection_SeededIsNoOpAndRejectsOtherSections(t *testing.T) {
	ctx := context.Background()
	s := newRecoveryTestStore(t)

	_, err := s.UpsertHubSetting(ctx, "access", json.RawMessage(`{"authorized_domains":["corp.example"]}`), "seed", -1, "seeded")
	require.NoError(t, err)

	var out bytes.Buffer
	require.NoError(t, resetAdminSettingsSection(ctx, s, "access", &out))
	assert.Contains(t, out.String(), "already seeded")

	row, err := s.GetHubSetting(ctx, "access")
	require.NoError(t, err)
	assert.Equal(t, "seeded", row.Origin)

	err = resetAdminSettingsSection(ctx, s, "endpoints", &out)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unsupported --section")
}

// TestAdminSettingsReset_LockoutRecoveryEndToEnd verifies AC 6: a managed
// access row excludes the operator's domain; after `scion admin settings reset
// --section access`, the next boot re-seeds from SCION_SEED_* so the
// operator's domain is authorized again.
func TestAdminSettingsReset_LockoutRecoveryEndToEnd(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SCION_SEED_SERVER_AUTH_AUTHORIZEDDOMAINS", "operator.example")

	s := newRecoveryTestStore(t)

	// 1. Managed access row locks out operator.example (only wrong.example allowed).
	_, err := s.UpsertHubSetting(ctx, "access", json.RawMessage(`{"authorized_domains":["wrong.example"]}`), "other-admin@wrong.example", -1, "managed")
	require.NoError(t, err)

	bootBefore := func() *hub.Server {
		hubCfg := hub.DefaultServerConfig()
		hubCfg.DeferAdminReconciliation = true
		srv, err := hub.New(hubCfg, s)
		require.NoError(t, err)
		t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })

		savedCfgPath := serverConfigPath
		serverConfigPath = ""
		t.Cleanup(func() { serverConfigPath = savedCfgPath })

		cfg := config.DefaultGlobalConfig()
		require.NoError(t, initOperationalSettings(ctx, &cfg, srv, s, home))
		return srv
	}

	srvLocked := bootBefore()
	assert.Equal(t, []string{"wrong.example"}, srvLocked.AuthorizedDomains(), "managed row must be in effect before reset")

	// 2. Operator runs break-glass reset.
	var out bytes.Buffer
	require.NoError(t, resetAdminSettingsSection(ctx, s, "access", &out))

	// 3. On restart, seed values apply and operator.example is authorized.
	srvRecovered := bootBefore()
	assert.Equal(t, []string{"operator.example"}, srvRecovered.AuthorizedDomains(), "seed domains must apply after reset")
}
