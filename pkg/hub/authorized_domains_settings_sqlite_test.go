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
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The authorized_domains save check's test identity clamp
// (ptone/scion#6000) with the test admin tier ON and a store-backed kind
// lookup: a real (human) admin keeps the admin_emails bypass, and an issued
// test super-admin loses it. TestRejectAuthorizedDomainsLockout_TestIdentityClamp
// covers the fail-closed path (no store).
func TestRejectAuthorizedDomainsLockout_ClampStoreBacked(t *testing.T) {
	srv, s, _ := tsaServer(t)
	issuer := taUser(t, s, "ad-clamp-iss", store.SystemRoleSuperAdmin)
	domains := []string{"other.example"}
	warnBefore := otherAdminLockoutWarning(context.Background(), s, issuer.Email, domains, nil)
	resp := tsaIssue(t, srv, issuer, testAdminRoleSuperAdmin)
	humanCtx := contextWithIdentityAndUser(tsaIdentity(t, s, issuer.ID))
	testCtx := contextWithIdentityAndUser(tsaIdentity(t, s, resp.Identity.ID))

	// A real admin listed in admin_emails is allowed, tier on.
	rr := httptest.NewRecorder()
	assert.False(t, srv.rejectAuthorizedDomainsLockout(humanCtx, rr, issuer.Email, domains, []string{issuer.Email}),
		"a real admin in admin_emails keeps the bypass: %d %s", rr.Code, rr.Body.String())

	// Control: the same real admin without the admin_emails entry is refused.
	rr = httptest.NewRecorder()
	assert.True(t, srv.rejectAuthorizedDomainsLockout(humanCtx, rr, issuer.Email, domains, nil),
		"a real admin outside admin_emails and the domain list is refused")

	// An issued test super-admin gets no bypass even when listed.
	rr = httptest.NewRecorder()
	assert.True(t, srv.rejectAuthorizedDomainsLockout(testCtx, rr, resp.Identity.Email, domains, []string{resp.Identity.Email}),
		"a test super-admin does not count as a real admin")

	// An issued test super-admin is not counted as another human administrator
	// in the save-time lockout warning (ptone/scion#6798).
	warnAfter := otherAdminLockoutWarning(context.Background(), s, issuer.Email, domains, nil)
	assert.Equal(t, warnBefore, warnAfter,
		"an issued test super-admin must not change the other-admin lockout warning")
}

func newDomainsDBServerWithStore(t *testing.T, st store.Store) (*Server, *fakeHubSettingStore, *OperationalSettings) {
	t.Helper()
	fakeStore := newFakeHubSettingStore()
	ops := NewOperationalSettings(fakeStore, emptyKoanf(), emptyKoanf())
	srv := &Server{store: st, dbDriver: "postgres", maintenance: NewMaintenanceState(false, "")}
	srv.recordStartupLayer1Values()
	srv.SetOperationalSettings(ops)
	return srv, fakeStore, ops
}

func newDomainsFileServerWithStore(t *testing.T, st store.Store) (*Server, string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, name := range []string{"SCION_SERVER_AUTH_AUTHORIZEDDOMAINS", "SCION_SERVER_HUB_ADMINEMAILS"} {
		t.Setenv(name, "")
	}
	dir := filepath.Join(home, ".scion")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	path := filepath.Join(dir, "settings.yaml")
	require.NoError(t, os.WriteFile(path, []byte("schema_version: \"1\"\nserver:\n  hub:\n    port: 9810\n"), 0o644))
	srv := &Server{store: st, dbDriver: "sqlite", maintenance: NewMaintenanceState(false, "")}
	srv.recordStartupLayer1Values()
	return srv, path
}

// TestPutServerConfigDB_OtherAdminLockoutWarns verifies that a save locking out
// other active human administrators succeeds with an advisory warning that
// reports the count without leaking emails or domains, while excluding
// suspended admins, non-admin members, and test identities (ptone/scion#6798).
func TestPutServerConfigDB_OtherAdminLockoutWarns(t *testing.T) {
	ctx := context.Background()
	st, err := newTestStore(t, ":memory:")
	require.NoError(t, err)

	// Saving admin (admin@example.com) + other active human admin (co-admin@other.example).
	require.NoError(t, st.CreateUser(ctx, &store.User{
		ID: uuid.NewString(), Email: "admin@example.com", DisplayName: "Caller",
		Role: store.UserRoleAdmin, Status: store.UserStatusActive, Kind: store.UserKindHuman,
	}))
	require.NoError(t, st.CreateUser(ctx, &store.User{
		ID: uuid.NewString(), Email: "co-admin@other.example", DisplayName: "Co-Admin",
		Role: store.UserRoleAdmin, Status: store.UserStatusActive, Kind: store.UserKindHuman,
	}))
	// Excluded accounts: suspended admin, non-admin member.
	require.NoError(t, st.CreateUser(ctx, &store.User{
		ID: uuid.NewString(), Email: "suspended@other.example", DisplayName: "Suspended Admin",
		Role: store.UserRoleAdmin, Status: store.UserStatusSuspended, Kind: store.UserKindHuman,
	}))
	require.NoError(t, st.CreateUser(ctx, &store.User{
		ID: uuid.NewString(), Email: "member@other.example", DisplayName: "Member",
		Role: store.UserRoleMember, Status: store.UserStatusActive, Kind: store.UserKindHuman,
	}))

	t.Run("warns and saves when 1 other admin would be locked out", func(t *testing.T) {
		srv, fakeStore, ops := newDomainsDBServerWithStore(t, st)
		rr := putServerConfigDB(t, srv, ops, `{"server":{"auth":{"user_access_mode":"domain_restricted","authorized_domains":["example.com"]}}}`)
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

		// Save went through.
		access, _ := readAccessRow(t, fakeStore)
		assert.Equal(t, "domain_restricted", access.UserAccessMode)
		assert.True(t, slices.Equal(access.AuthorizedDomains, []string{"example.com"}))

		// Warning reports count without leaking emails or domains.
		var resp struct {
			Warnings []string `json:"warnings"`
		}
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
		require.Len(t, resp.Warnings, 1)
		assert.Contains(t, resp.Warnings[0], "1 other administrator")
		assert.Contains(t, resp.Warnings[0], authorizedDomainsKey)
		assert.Contains(t, resp.Warnings[0], "server.hub.admin_emails")
		assert.NotContains(t, resp.Warnings[0], "co-admin@other.example")
		assert.NotContains(t, resp.Warnings[0], "other.example")
		assert.NotContains(t, resp.Warnings[0], "example.com")
	})

	t.Run("no warning when other admin is covered by admin_emails", func(t *testing.T) {
		srv, _, ops := newDomainsDBServerWithStore(t, st)
		rr := putServerConfigDB(t, srv, ops, `{"server":{"hub":{"admin_emails":["co-admin@other.example"]},"auth":{"user_access_mode":"domain_restricted","authorized_domains":["example.com"]}}}`)
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		var resp map[string]any
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
		_, hasWarnings := resp["warnings"]
		assert.False(t, hasWarnings, "expected no warnings when co-admin is in admin_emails: %v", resp["warnings"])
	})

	t.Run("no warning when other admin's domain is included", func(t *testing.T) {
		srv, _, ops := newDomainsDBServerWithStore(t, st)
		rr := putServerConfigDB(t, srv, ops, `{"server":{"auth":{"user_access_mode":"domain_restricted","authorized_domains":["example.com","other.example"]}}}`)
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		var resp map[string]any
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
		_, hasWarnings := resp["warnings"]
		assert.False(t, hasWarnings, "expected no warnings when all admin domains are included: %v", resp["warnings"])
	})

	t.Run("plural warning when multiple other admins would be locked out", func(t *testing.T) {
		require.NoError(t, st.CreateUser(ctx, &store.User{
			ID: uuid.NewString(), Email: "third@third.example", DisplayName: "Third Admin",
			Role: store.UserRoleAdmin, Status: store.UserStatusActive, Kind: store.UserKindHuman,
		}))
		srv, _, ops := newDomainsDBServerWithStore(t, st)
		rr := putServerConfigDB(t, srv, ops, `{"server":{"auth":{"authorized_domains":["example.com"]}}}`)
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		var resp struct {
			Warnings []string `json:"warnings"`
		}
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
		require.Len(t, resp.Warnings, 1)
		assert.Contains(t, resp.Warnings[0], "2 other administrators")
		assert.NotContains(t, resp.Warnings[0], "third@third.example")
	})
}

func TestPutServerConfigFile_OtherAdminLockoutWarns(t *testing.T) {
	ctx := context.Background()
	st, err := newTestStore(t, ":memory:")
	require.NoError(t, err)
	require.NoError(t, st.CreateUser(ctx, &store.User{
		ID: uuid.NewString(), Email: "admin@example.com", DisplayName: "Caller",
		Role: store.UserRoleAdmin, Status: store.UserStatusActive, Kind: store.UserKindHuman,
	}))
	require.NoError(t, st.CreateUser(ctx, &store.User{
		ID: uuid.NewString(), Email: "co-admin@other.example", DisplayName: "Co-Admin",
		Role: store.UserRoleAdmin, Status: store.UserStatusActive, Kind: store.UserKindHuman,
	}))

	t.Run("warns and saves in file mode", func(t *testing.T) {
		srv, _ := newDomainsFileServerWithStore(t, st)
		rr := putServerConfigFile(t, srv, `{"server":{"auth":{"user_access_mode":"domain_restricted","authorized_domains":["example.com"]}}}`)
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		assert.True(t, slices.Equal(srv.AuthorizedDomains(), []string{"example.com"}))
		var resp struct {
			Warnings []string `json:"warnings"`
		}
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
		require.Len(t, resp.Warnings, 1)
		assert.Contains(t, resp.Warnings[0], "1 other administrator")
		assert.NotContains(t, resp.Warnings[0], "co-admin@other.example")
	})

	t.Run("no warning in file mode when all admin domains are included", func(t *testing.T) {
		srv, _ := newDomainsFileServerWithStore(t, st)
		rr := putServerConfigFile(t, srv, `{"server":{"auth":{"user_access_mode":"domain_restricted","authorized_domains":["example.com","other.example"]}}}`)
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		var resp map[string]any
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
		_, hasWarnings := resp["warnings"]
		assert.False(t, hasWarnings, "expected no warnings: %v", resp["warnings"])
	})
}
