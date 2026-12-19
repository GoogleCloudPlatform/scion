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
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// TestDeleteUser_CascadesSkillInjections verifies that deleting a user removes
// all user-scoped skill injection entries, while leaving other scopes unaffected.
func TestDeleteUser_CascadesSkillInjections(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	// Create a test user to delete.
	user := &store.User{
		ID:          tid("user-cascade"),
		Email:       "cascade@example.com",
		DisplayName: "Cascade User",
		Role:        "member",
		Status:      "active",
	}
	require.NoError(t, s.CreateUser(ctx, user))

	// Create a second user whose skill injections should NOT be deleted.
	otherUser := &store.User{
		ID:          tid("user-other"),
		Email:       "other@example.com",
		DisplayName: "Other User",
		Role:        "member",
		Status:      "active",
	}
	require.NoError(t, s.CreateUser(ctx, otherUser))

	// Add user-scoped skill injections for the target user.
	si1 := &store.SkillInjection{
		ID:       api.NewUUID(),
		Scope:    store.SkillInjectionScopeUser,
		ScopeID:  user.ID,
		SkillURI: "skill://org/skill-a@1.0.0",
	}
	si2 := &store.SkillInjection{
		ID:       api.NewUUID(),
		Scope:    store.SkillInjectionScopeUser,
		ScopeID:  user.ID,
		SkillURI: "skill://org/skill-b@1.0.0",
	}
	require.NoError(t, s.AddSkillInjection(ctx, si1))
	require.NoError(t, s.AddSkillInjection(ctx, si2))

	// Add a skill injection for the other user (should be unaffected).
	siOther := &store.SkillInjection{
		ID:       api.NewUUID(),
		Scope:    store.SkillInjectionScopeUser,
		ScopeID:  otherUser.ID,
		SkillURI: "skill://org/skill-other@1.0.0",
	}
	require.NoError(t, s.AddSkillInjection(ctx, siOther))

	// Verify entries exist before deletion.
	list, err := s.ListSkillInjections(ctx, store.SkillInjectionScopeUser, user.ID)
	require.NoError(t, err)
	assert.Len(t, list, 2)

	// Delete the user via API.
	rec := doRequest(t, srv, http.MethodDelete, "/api/v1/users/"+user.ID, nil)
	assert.Equal(t, http.StatusNoContent, rec.Code)

	// Verify user skill injections were cascade-deleted.
	list, err = s.ListSkillInjections(ctx, store.SkillInjectionScopeUser, user.ID)
	require.NoError(t, err)
	assert.Empty(t, list, "user skill injections should be cascade-deleted on user deletion")

	// Verify the other user's skill injections were NOT affected.
	otherList, err := s.ListSkillInjections(ctx, store.SkillInjectionScopeUser, otherUser.ID)
	require.NoError(t, err)
	assert.Len(t, otherList, 1, "other user's skill injections should be unaffected")
}

// TestUpdateUser_PromoteSuperAdminRoleLookupNilOrErrorIsInternalError verifies
// that checkUserPromotePermission fails closed with 500 Internal Server Error
// (without panicking) when GetRoleDefinitionByName for super-admin returns
// (nil, store.ErrNotFound) or (nil, nil) on the involvesSuper lookup
// (ptone/scion#2945).
func TestUpdateUser_PromoteSuperAdminRoleLookupNilOrErrorIsInternalError(t *testing.T) {
	for _, tc := range []struct {
		name   string
		nilNil bool
	}{
		{name: "err-not-found", nilNil: false},
		{name: "nil-nil", nilNil: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var superAdminCalls atomic.Int32
			srv, s, _, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
				return &hubstorefakes.HookStore{
					Store: inner,
					Fault: f,
					OnGetRoleDefinitionByName: func(ctx context.Context, name, scopeType string) (*store.RoleDefinition, error) {
						if name == store.SystemRoleSuperAdmin && scopeType == store.RoleScopeSystem {
							// Call #1 is the pre-auth binding lookup in updateUser;
							// let it succeed so execution reaches the involvesSuper
							// lookup in checkUserPromotePermission (call #2).
							if superAdminCalls.Add(1) >= 2 {
								if tc.nilNil {
									return nil, nil
								}
								return nil, store.ErrNotFound
							}
						}
						return inner.GetRoleDefinitionByName(ctx, name, scopeType)
					},
				}
			})

			ctx := context.Background()
			target := &store.User{
				ID:          tid("user-promote-nil-rd-" + tc.name),
				Email:       "promote-nil-rd-" + tc.name + "@example.com",
				DisplayName: "Promote Target",
				Role:        store.UserRoleMember,
				Status:      "active",
			}
			require.NoError(t, s.CreateUser(ctx, target))

			fault.Arm()
			logs := captureSpaceMembersLogs(t)
			rec := doRequest(t, srv, http.MethodPatch, "/api/v1/users/"+target.ID, map[string]string{
				"role": store.UserRoleAdmin,
			})

			require.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
			assert.Contains(t, rec.Body.String(), "super-admin role definition not found")
			// The panic-recovery middleware also answers 500, so confirm the
			// nil guard failed closed rather than dereferencing superAdminRD.
			assert.NotContains(t, logs.String(), "Panic recovered")
			assert.Equal(t, int32(2), superAdminCalls.Load(), "expected checkUserPromotePermission lookup to be reached")

			got, err := s.GetUser(ctx, target.ID)
			require.NoError(t, err)
			assert.Equal(t, store.UserRoleMember, got.Role, "failed promotion must leave user role unchanged")
		})
	}
}

func TestUsersCore_ReadTimeSanitizeAvatarURL(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	const (
		safeAvatar  = "https://lh3.googleusercontent.com/a/valid-avatar"
		graphAvatar = "https://graph.microsoft.com/v1.0/me/photo/$value"
		httpAvatar  = "http://example.com/avatar.png"
	)

	safeUser := &store.User{
		ID:          tid("user-avatar-safe"),
		Email:       "avatar-safe@example.com",
		DisplayName: "Safe Avatar",
		AvatarURL:   safeAvatar,
		Role:        store.UserRoleMember,
		Status:      "active",
	}
	graphUser := &store.User{
		ID:          tid("user-avatar-graph"),
		Email:       "avatar-graph@example.com",
		DisplayName: "Graph Avatar",
		AvatarURL:   graphAvatar,
		Role:        store.UserRoleMember,
		Status:      "active",
	}
	httpUser := &store.User{
		ID:          tid("user-avatar-http"),
		Email:       "avatar-http@example.com",
		DisplayName: "HTTP Avatar",
		AvatarURL:   httpAvatar,
		Role:        store.UserRoleMember,
		Status:      "active",
	}
	require.NoError(t, s.CreateUser(ctx, safeUser))
	require.NoError(t, s.CreateUser(ctx, graphUser))
	require.NoError(t, s.CreateUser(ctx, httpUser))

	t.Run("listUsers", func(t *testing.T) {
		rec := doRequest(t, srv, http.MethodGet, "/api/v1/users", nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		var resp ListUsersResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))

		byID := make(map[string]string, len(resp.Users))
		for _, u := range resp.Users {
			byID[u.ID] = u.AvatarURL
		}
		assert.Equal(t, safeAvatar, byID[safeUser.ID])
		assert.Equal(t, "", byID[graphUser.ID])
		assert.Equal(t, "", byID[httpUser.ID])
	})

	t.Run("getUser", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			id   string
			want string
		}{
			{name: "safe", id: safeUser.ID, want: safeAvatar},
			{name: "graph", id: graphUser.ID, want: ""},
			{name: "http", id: httpUser.ID, want: ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				rec := doRequest(t, srv, http.MethodGet, "/api/v1/users/"+tc.id, nil)
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

				var resp UserWithCapabilities
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
				assert.Equal(t, tc.want, resp.AvatarURL)
			})
		}
	})

	t.Run("updateUser", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			id      string
			newName string
			want    string
		}{
			{name: "safe", id: safeUser.ID, newName: "Safe Avatar Updated", want: safeAvatar},
			{name: "graph", id: graphUser.ID, newName: "Graph Avatar Updated", want: ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				rec := doRequest(t, srv, http.MethodPatch, "/api/v1/users/"+tc.id, map[string]string{
					"displayName": tc.newName,
				})
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

				var resp UserWithCapabilities
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
				assert.Equal(t, tc.want, resp.AvatarURL)
			})
		}
	})
}
