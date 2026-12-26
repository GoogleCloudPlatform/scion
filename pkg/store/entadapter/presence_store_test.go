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

package entadapter_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

func TestPresenceStore_LeaseLifecycleAndMultiDeviceMerge(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)
	ps := cs.Presence()

	userID := uuid.NewString()
	require.NoError(t, cs.CreateUser(ctx, &store.User{
		ID:          userID,
		Email:       "alice@example.com",
		DisplayName: "Alice",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
	}))

	base := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

	// 1. First active lease transitions offline -> active.
	tr, err := ps.UpsertPresenceLease(ctx, userID, "desktop-1", store.PresenceStateActive, 1, base, base.Add(150*time.Second), 16)
	require.NoError(t, err)
	assert.True(t, tr.Changed)
	assert.Equal(t, store.PresenceStateOffline, tr.PreviousState)
	assert.Equal(t, store.PresenceStateActive, tr.CurrentState)

	// 2. Steady-state heartbeat keeps active with Changed == false.
	tr, err = ps.UpsertPresenceLease(ctx, userID, "desktop-1", store.PresenceStateActive, 1, base.Add(60*time.Second), base.Add(210*time.Second), 16)
	require.NoError(t, err)
	assert.False(t, tr.Changed)
	assert.Equal(t, store.PresenceStateActive, tr.CurrentState)

	// 3. Second device (phone) joins as away -> aggregate remains active.
	tr, err = ps.UpsertPresenceLease(ctx, userID, "phone-1", store.PresenceStateAway, 1, base.Add(65*time.Second), base.Add(365*time.Second), 16)
	require.NoError(t, err)
	assert.False(t, tr.Changed)
	assert.Equal(t, store.PresenceStateActive, tr.CurrentState)

	// 4. Desktop signs off -> aggregate transitions active -> away.
	tr, err = ps.DeletePresenceLease(ctx, userID, "desktop-1", base.Add(70*time.Second))
	require.NoError(t, err)
	assert.True(t, tr.Changed)
	assert.Equal(t, store.PresenceStateActive, tr.PreviousState)
	assert.Equal(t, store.PresenceStateAway, tr.CurrentState)

	// 5. Phone expires -> sweep transitions away -> offline.
	swept, err := ps.SweepExpiredPresenceLeases(ctx, base.Add(400*time.Second), 500)
	require.NoError(t, err)
	require.Len(t, swept, 1)
	assert.Equal(t, userID, swept[0].UserID)
	assert.Equal(t, store.PresenceStateAway, swept[0].PreviousState)
	assert.Equal(t, store.PresenceStateOffline, swept[0].CurrentState)
	assert.True(t, swept[0].Changed)

	st, err := ps.GetUserPresenceState(ctx, userID, base.Add(400*time.Second))
	require.NoError(t, err)
	assert.Equal(t, store.PresenceStateOffline, st)
}

func TestPresenceStore_MaxLeasesEvictsOldest(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)
	ps := cs.Presence()

	userID := uuid.NewString()
	require.NoError(t, cs.CreateUser(ctx, &store.User{
		ID:          userID,
		Email:       "cap@example.com",
		DisplayName: "Cap",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
	}))

	base := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	for i := 0; i < 20; i++ {
		now := base.Add(time.Duration(i) * time.Second)
		_, err := ps.UpsertPresenceLease(ctx, userID, fmt.Sprintf("client-%02d", i), store.PresenceStateActive, 1, now, now.Add(150*time.Second), 16)
		require.NoError(t, err)
	}

	leases, err := ps.ListUserPresenceLeases(ctx, userID)
	require.NoError(t, err)
	require.Len(t, leases, 16)

	// The 4 oldest (client-00..client-03) must have been evicted.
	seen := make(map[string]bool, len(leases))
	for _, l := range leases {
		seen[l.ClientID] = true
	}
	for i := 0; i < 4; i++ {
		assert.False(t, seen[fmt.Sprintf("client-%02d", i)], "expected client-%02d to be evicted", i)
	}
	for i := 4; i < 20; i++ {
		assert.True(t, seen[fmt.Sprintf("client-%02d", i)], "expected client-%02d to remain", i)
	}
}

func TestPresenceStore_ProjectVisibilityAndStatusFiltering(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)
	ps := cs.Presence()

	projID := uuid.NewString()
	require.NoError(t, cs.CreateProject(ctx, &store.Project{
		ID:   projID,
		Name: "Alpha",
		Slug: "alpha-" + projID[:8],
	}))

	memberRoleID := uuid.NewString()
	_, err := cs.CreateRoleDefinition(ctx, &store.RoleDefinition{
		ID:          memberRoleID,
		Name:        store.ProjectRoleMember,
		ScopeType:   store.ScopeProject,
		Permissions: []string{"project.read"},
		System:      true,
	})
	require.NoError(t, err)
	visitorRoleID := uuid.NewString()
	noMembership := false
	_, err = cs.CreateRoleDefinition(ctx, &store.RoleDefinition{
		ID:                visitorRoleID,
		Name:              "custom-visitor",
		ScopeType:         store.ScopeProject,
		Permissions:       []string{"project.read"},
		System:            false,
		ConfersMembership: &noMembership,
	})
	require.NoError(t, err)

	createMember := func(email, status string, vis store.PresenceVisibility, roleID string, isVisitor bool) string {
		uid := uuid.NewString()
		var prefs *store.UserPreferences
		if vis != "" {
			prefs = &store.UserPreferences{Presence: &store.PresencePreference{Visibility: vis}}
		}
		require.NoError(t, cs.CreateUser(ctx, &store.User{
			ID:          uid,
			Email:       email,
			DisplayName: email,
			Role:        store.UserRoleMember,
			Status:      status,
			Preferences: prefs,
		}))
		if isVisitor {
			_, err := client.RoleBinding.Create().
				SetRoleDefinitionID(uuid.MustParse(roleID)).
				SetPrincipalType("user").
				SetPrincipalID(uid).
				SetScopeType("project").
				SetScopeID(projID).
				Save(ctx)
			require.NoError(t, err)
		} else {
			_, err := cs.CreateRoleBinding(ctx, &store.RoleBinding{
				ID:               uuid.NewString(),
				RoleDefinitionID: roleID,
				PrincipalType:    "user",
				PrincipalID:      uid,
				ScopeType:        store.ScopeProject,
				ScopeID:          projID,
			})
			require.NoError(t, err)
		}
		return uid
	}

	uDefault := createMember("default@example.com", store.UserStatusActive, "", memberRoleID, false)
	uUsersOnly := createMember("usersonly@example.com", store.UserStatusActive, store.PresenceVisibilityUsersOnly, memberRoleID, false)
	uHidden := createMember("hidden@example.com", store.UserStatusActive, store.PresenceVisibilityHidden, memberRoleID, false)
	uSuspended := createMember("suspended@example.com", store.UserStatusSuspended, store.PresenceVisibilitySharedProjects, memberRoleID, false)
	uVisitor := createMember("visitor@example.com", store.UserStatusActive, store.PresenceVisibilitySharedProjects, visitorRoleID, true)

	base := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	for _, uid := range []string{uDefault, uUsersOnly, uHidden, uSuspended, uVisitor} {
		_, err := ps.UpsertPresenceLease(ctx, uid, "c1", store.PresenceStateActive, 1, base, base.Add(150*time.Second), 16)
		require.NoError(t, err)
	}

	// Human viewer sees default (shared_projects) and users_only, NOT hidden/suspended/visitor.
	humanView, err := ps.GetProjectPresenceStates(ctx, projID, base.Add(10*time.Second), false)
	require.NoError(t, err)
	assert.Equal(t, map[string]store.PresenceState{
		uDefault:   store.PresenceStateActive,
		uUsersOnly: store.PresenceStateActive,
	}, humanView)

	// Agent viewer sees only default (shared_projects), NOT users_only/hidden/suspended/visitor.
	agentView, err := ps.GetProjectPresenceStates(ctx, projID, base.Add(10*time.Second), true)
	require.NoError(t, err)
	assert.Equal(t, map[string]store.PresenceState{
		uDefault: store.PresenceStateActive,
	}, agentView)

	// After lease expiry, snapshot omits expired leases even before sweep runs.
	expiredView, err := ps.GetProjectPresenceStates(ctx, projID, base.Add(200*time.Second), false)
	require.NoError(t, err)
	assert.Empty(t, expiredView)

	// ListUserActiveProjectIDs includes member projects, excludes visitor projects.
	memberProjs, err := ps.ListUserActiveProjectIDs(ctx, uDefault)
	require.NoError(t, err)
	assert.Equal(t, []string{projID}, memberProjs)

	visitorProjs, err := ps.ListUserActiveProjectIDs(ctx, uVisitor)
	require.NoError(t, err)
	assert.Empty(t, visitorProjs)
}

func TestPresenceStore_DeleteUserAndMergeCascades(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)
	ps := cs.Presence()

	uDel := uuid.NewString()
	uMerge := uuid.NewString()
	for _, tc := range []struct{ id, email string }{{uDel, "del@example.com"}, {uMerge, "merge@example.com"}} {
		require.NoError(t, cs.CreateUser(ctx, &store.User{
			ID:          tc.id,
			Email:       tc.email,
			DisplayName: tc.email,
			Role:        store.UserRoleMember,
			Status:      store.UserStatusActive,
			Preferences: &store.UserPreferences{
				Presence: &store.PresencePreference{Visibility: store.PresenceVisibilityUsersOnly},
			},
		}))
		// Verify preferences.presence round-trip.
		got, err := cs.GetUser(ctx, tc.id)
		require.NoError(t, err)
		require.NotNil(t, got.Preferences)
		require.NotNil(t, got.Preferences.Presence)
		assert.Equal(t, store.PresenceVisibilityUsersOnly, got.Preferences.Presence.Visibility)

		base := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
		_, err = ps.UpsertPresenceLease(ctx, tc.id, "c1", store.PresenceStateActive, 1, base, base.Add(150*time.Second), 16)
		require.NoError(t, err)
	}

	// DeleteUser hard-deletes leases and state.
	require.NoError(t, cs.DeleteUser(ctx, uDel))
	leases, err := ps.ListUserPresenceLeases(ctx, uDel)
	require.NoError(t, err)
	assert.Empty(t, leases)
	cnt, err := client.UserPresenceState.Query().Count(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, cnt, "only uMerge state should remain")

	// MarkUserMerged hard-deletes leases and state for source-merged user.
	require.NoError(t, cs.MarkUserMerged(ctx, uMerge))
	leases, err = ps.ListUserPresenceLeases(ctx, uMerge)
	require.NoError(t, err)
	assert.Empty(t, leases)
	cnt, err = client.UserPresenceState.Query().Count(ctx)
	require.NoError(t, err)
	assert.Equal(t, 0, cnt, "both presence state rows should be hard-deleted")
}
