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
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func TestPatchUserDisplayName_ValidationNormalizationNoopAndAudit(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	alice := &store.User{
		ID:          "11111111-0000-4000-8000-000000000001",
		Email:       "alice@example.com",
		DisplayName: "Alice Initial",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
		Created:     time.Now(),
	}
	require.NoError(t, s.CreateUser(ctx, alice))

	// Invalid inputs return 400 validation_error with details.field and details.reason.
	invalidCases := []struct {
		name       string
		input      string
		wantReason string
	}{
		{name: "blank empty", input: "", wantReason: "blank"},
		{name: "blank whitespace", input: "   \u00a0 ", wantReason: "blank"},
		{name: "too long 129 runes", input: strings.Repeat("a", 129), wantReason: "too_long"},
		{name: "at sign", input: "alice@example.com", wantReason: "at_sign"},
		{name: "newline", input: "Alice\nSmith", wantReason: "invalid_char"},
		{name: "tab", input: "Alice\tSmith", wantReason: "invalid_char"},
		{name: "bidi RLO U+202E", input: "Alice \u202eSmith", wantReason: "invalid_char"},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			rec := doRequestAsUser(t, srv, alice, http.MethodPatch, "/api/v1/users/"+alice.ID, map[string]any{
				"displayName": tc.input,
			})
			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

			var errResp ErrorResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
			assert.Equal(t, ErrCodeValidationError, errResp.Error.Code)
			assert.Equal(t, "displayName", errResp.Error.Details["field"])
			assert.Equal(t, tc.wantReason, errResp.Error.Details["reason"])
		})
	}

	// No audit records should have been written by rejected attempts.
	audits, _, err := s.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: "user.display_name.update",
		TargetID:     alice.ID,
	})
	require.NoError(t, err)
	assert.Empty(t, audits)

	// Valid self-PATCH normalizes whitespace and writes exactly one audit record.
	rec := doRequestAsUser(t, srv, alice, http.MethodPatch, "/api/v1/users/"+alice.ID, map[string]any{
		"displayName": "  Alice   Smith ",
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var updated store.User
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &updated))
	assert.Equal(t, "Alice Smith", updated.DisplayName)

	audits, _, err = s.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: "user.display_name.update",
		TargetID:     alice.ID,
	})
	require.NoError(t, err)
	require.Len(t, audits, 1)
	assert.Equal(t, alice.ID, audits[0].TargetID)
	assert.Equal(t, alice.ID, audits[0].ActorPrincipalID)
	assert.JSONEq(t, `{"displayName":"Alice Initial"}`, audits[0].BeforeSummary)
	assert.JSONEq(t, `{"displayName":"Alice Smith"}`, audits[0].AfterSummary)

	// Re-sending the same value (even with extra whitespace) is a no-op:
	// returns 200, writes no additional audit record.
	recNoop := doRequestAsUser(t, srv, alice, http.MethodPatch, "/api/v1/users/"+alice.ID, map[string]any{
		"displayName": "   Alice  Smith  ",
	})
	require.Equal(t, http.StatusOK, recNoop.Code, recNoop.Body.String())

	auditsAfterNoop, _, err := s.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: "user.display_name.update",
		TargetID:     alice.ID,
	})
	require.NoError(t, err)
	assert.Len(t, auditsAfterNoop, 1, "no-op PATCH must not write an audit record")
}

func TestPatchUserDisplayName_AuthZAndSCIM(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	alice := &store.User{
		ID:          "11111111-0000-4000-8000-000000000002",
		Email:       "dn-alice@example.com",
		DisplayName: "Alice",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
		Created:     time.Now(),
	}
	bob := &store.User{
		ID:          "11111111-0000-4000-8000-000000000003",
		Email:       "dn-bob@example.com",
		DisplayName: "Bob",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
		Created:     time.Now(),
	}
	scimUser := &store.User{
		ID:          "11111111-0000-4000-8000-000000000004",
		Email:       "dn-scim@example.com",
		DisplayName: "SCIM Managed",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
		SCIMManaged: true,
		Created:     time.Now(),
	}
	require.NoError(t, s.CreateUser(ctx, alice))
	require.NoError(t, s.CreateUser(ctx, bob))
	require.NoError(t, s.CreateUser(ctx, scimUser))

	// Cross-user PATCH without user.update returns 403.
	rec := doRequestAsUser(t, srv, bob, http.MethodPatch, "/api/v1/users/"+alice.ID, map[string]any{
		"displayName": "Bob Renames Alice",
	})
	assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())

	// Admin (dev token with user.update) cross-user PATCH succeeds and audits.
	recAdmin := doRequest(t, srv, http.MethodPatch, "/api/v1/users/"+alice.ID, map[string]any{
		"displayName": "Admin Renamed Alice",
	})
	require.Equal(t, http.StatusOK, recAdmin.Code, recAdmin.Body.String())
	var updated store.User
	require.NoError(t, json.Unmarshal(recAdmin.Body.Bytes(), &updated))
	assert.Equal(t, "Admin Renamed Alice", updated.DisplayName)

	// UAT on self returns 403.
	ensureHubMembership(ctx, s, alice.ID)
	uatProj := &store.Project{ID: api.NewUUID(), Slug: "dn-uat-" + api.NewUUID()[:8], Name: "DN UAT"}
	require.NoError(t, s.CreateProject(ctx, uatProj))
	createTestUserWithProjectRole(t, s, alice.ID, alice.Email, uatProj.ID, store.ProjectRoleOwner)
	uatKey, _, err := srv.uatService.CreateToken(
		rs4MintContext(alice.ID), alice.ID, "self-dn-uat", uatProj.ID, []string{string(store.UATScopeProjectRead)}, nil,
	)
	require.NoError(t, err)
	recUAT := doRequestWithUAT(t, srv, uatKey, http.MethodPatch, "/api/v1/users/"+alice.ID, map[string]any{
		"displayName": "Via UAT",
	})
	assert.Equal(t, http.StatusForbidden, recUAT.Code, recUAT.Body.String())

	// SCIM-managed user returns 409 scim_managed when SCIM is enabled.
	var activeExps []experiments.Experiment
	for _, e := range experiments.Default().All() {
		if e.Name == experiments.SCIMProvisioning {
			e.Default = true
		}
		activeExps = append(activeExps, e)
	}
	scimReg, err := experiments.NewRegistry(activeExps, nil)
	require.NoError(t, err)
	srv.experiments = scimReg
	srv.mu.Lock()
	srv.config.SCIMConfig.Enabled = true
	srv.mu.Unlock()
	recSCIM := doRequestAsUser(t, srv, scimUser, http.MethodPatch, "/api/v1/users/"+scimUser.ID, map[string]any{
		"displayName": "Local Rename Attempt",
	})
	require.Equal(t, http.StatusConflict, recSCIM.Code, recSCIM.Body.String())
	var scimErr ErrorResponse
	require.NoError(t, json.Unmarshal(recSCIM.Body.Bytes(), &scimErr))
	assert.Equal(t, "scim_managed", scimErr.Error.Details["reason"])
}

func TestPatchUserDisplayName_InvalidatesProxyUserCache(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	alice := &store.User{
		ID:          "11111111-0000-4000-8000-000000000005",
		Email:       "dn-cache@example.com",
		DisplayName: "Old Cache Name",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
		Created:     time.Now(),
	}
	require.NoError(t, s.CreateUser(ctx, alice))

	if srv.proxyUserCache == nil {
		srv.proxyUserCache = NewProxyUserCache()
	}
	srv.proxyUserCache.Set(alice.Email, NewAuthenticatedUser(alice.ID, alice.Email, alice.DisplayName, alice.Role, "proxy"))

	// No-op PATCH must NOT invalidate the proxy user cache.
	recNoop := doRequestAsUser(t, srv, alice, http.MethodPatch, "/api/v1/users/"+alice.ID, map[string]any{
		"displayName": "Old Cache Name",
	})
	require.Equal(t, http.StatusOK, recNoop.Code, recNoop.Body.String())
	_, stillCached := srv.proxyUserCache.Get(alice.Email)
	assert.True(t, stillCached, "no-op PATCH must not invalidate proxyUserCache")

	// Effective PATCH must invalidate the proxy user cache.
	rec := doRequestAsUser(t, srv, alice, http.MethodPatch, "/api/v1/users/"+alice.ID, map[string]any{
		"displayName": "New Cache Name",
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	_, stillCached = srv.proxyUserCache.Get(alice.Email)
	assert.False(t, stillCached, "effective displayName PATCH must invalidate proxyUserCache")
}

func TestDisplayName_LiveRowFreshness(t *testing.T) {
	t.Run("JWT middleware, /api/v1/auth/me, and /api/v1/auth/refresh use live users row", func(t *testing.T) {
		srv, s := testServer(t)
		ctx := context.Background()

		alice := &store.User{
			ID:          "11111111-0000-4000-8000-000000000006",
			Email:       "dn-fresh-jwt@example.com",
			DisplayName: "Stale Token Name",
			Role:        store.UserRoleMember,
			Status:      store.UserStatusActive,
			Created:     time.Now(),
		}
		require.NoError(t, s.CreateUser(ctx, alice))

		// Mint JWT pair with the old display name.
		accessToken, refreshToken, _, err := srv.userTokenService.MintTokenPair(UserTokenSubject{
			UserID:            alice.ID,
			Email:             alice.Email,
			DisplayName:       "Stale Token Name",
			Role:              alice.Role,
			SessionGeneration: alice.SessionGeneration,
			ClientType:        ClientTypeWeb,
		})
		require.NoError(t, err)

		// Rename the user in the store (simulating a PATCH without re-login).
		alice.DisplayName = "Fresh Row Name"
		require.NoError(t, s.UpdateUser(ctx, alice))

		// GET /api/v1/auth/me with the old access token returns the fresh row name.
		recMe := doRequestWithToken(t, srv, accessToken, http.MethodGet, "/api/v1/auth/me", nil)
		require.Equal(t, http.StatusOK, recMe.Code, recMe.Body.String())
		var meResp UserResponse
		require.NoError(t, json.Unmarshal(recMe.Body.Bytes(), &meResp))
		assert.Equal(t, "Fresh Row Name", meResp.DisplayName)

		// POST /api/v1/auth/refresh with the old refresh token mints an access token
		// carrying the fresh display name claim.
		recRefresh := doRequestNoAuth(t, srv, http.MethodPost, "/api/v1/auth/refresh", map[string]any{
			"refreshToken": refreshToken,
		})
		require.Equal(t, http.StatusOK, recRefresh.Code, recRefresh.Body.String())
		var refreshResp AuthRefreshResponse
		require.NoError(t, json.Unmarshal(recRefresh.Body.Bytes(), &refreshResp))
		claims, err := srv.userTokenService.ValidateUserToken(refreshResp.AccessToken)
		require.NoError(t, err)
		assert.Equal(t, "Fresh Row Name", claims.DisplayName)
	})

	t.Run("Web /auth/me and prefetchPageData prefer live users row and expose scimManaged", func(t *testing.T) {
		ws := newDevAuthWebServer(t)
		devStore, ok := ws.store.(*proxyAuthStore)
		require.True(t, ok, "newDevAuthWebServer installs a *proxyAuthStore")

		// Sign in while the user has the old name (stored in cookie sessKeyUserName).
		cookies := loginSession(t, ws, DevUserID, "dev@localhost", "admin")

		// Update the store row to a new name and mark SCIMManaged=true.
		devStore.users[DevUserID].DisplayName = "Live Row Dev Name"
		devStore.users[DevUserID].SCIMManaged = true

		// GET /auth/me via cookie fallback path returns live name + scimManaged.
		req := httptest.NewRequest(http.MethodGet, "/auth/me", nil)
		for _, c := range cookies {
			req.AddCookie(c)
		}
		rec := httptest.NewRecorder()
		ws.handleAuthMe(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		var authMeResp struct {
			DisplayName string `json:"displayName"`
			SCIMManaged bool   `json:"scimManaged"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &authMeResp))
		assert.Equal(t, "Live Row Dev Name", authMeResp.DisplayName)
		assert.True(t, authMeResp.SCIMManaged)

		// prefetchPageData with stale cookie webSessionUser in context reads live row.
		staleCtx := context.WithValue(context.Background(), webUserContextKey{}, &webSessionUser{
			UserID: DevUserID,
			Email:  "dev@localhost",
			Name:   "Stale Cookie Name",
			Role:   "admin",
		})
		reqPage := httptest.NewRequest(http.MethodGet, "/profile/settings", nil).WithContext(staleCtx)
		rawJS := ws.prefetchPageData(reqPage)
		var env struct {
			User *struct {
				Name string `json:"name"`
			} `json:"user"`
		}
		require.NoError(t, json.Unmarshal([]byte(rawJS), &env))
		require.NotNil(t, env.User)
		assert.Equal(t, "Live Row Dev Name", env.User.Name)

		// prefetchPageData reuses dbUserContextKey{} when present.
		ctxWithDBRow := context.WithValue(staleCtx, dbUserContextKey{}, &store.User{
			ID:          DevUserID,
			Email:       "dev@localhost",
			DisplayName: "Context Row Name",
		})
		reqPage2 := httptest.NewRequest(http.MethodGet, "/profile/settings", nil).WithContext(ctxWithDBRow)
		rawJS2 := ws.prefetchPageData(reqPage2)
		var env2 struct {
			User *struct {
				Name string `json:"name"`
			} `json:"user"`
		}
		require.NoError(t, json.Unmarshal([]byte(rawJS2), &env2))
		require.NotNil(t, env2.User)
		assert.Equal(t, "Context Row Name", env2.User.Name)
	})
}
