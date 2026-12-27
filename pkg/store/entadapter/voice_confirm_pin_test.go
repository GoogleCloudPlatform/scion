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

package entadapter

import (
	"context"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// A generic user write built from a stale snapshot can change other
// preferences but can neither revert the confirmation preference nor reuse or
// lower its revision; only a writer that advances the revision changes it.
func TestUpdateUser_PinsVoiceConfirmPreferenceAndRevision(t *testing.T) {
	ctx := context.Background()
	us := NewUserStore(newTestEntClient(t))
	id := uuid.NewString()
	require.NoError(t, us.CreateUser(ctx, &store.User{ID: id, Email: "pin@example.com", DisplayName: "P", Role: store.UserRoleMember, Status: "active"}))

	stale, err := us.GetUser(ctx, id) // snapshot before any voice preference exists
	require.NoError(t, err)

	off := false
	cur, err := us.GetUser(ctx, id)
	require.NoError(t, err)
	cur.Preferences = &store.UserPreferences{VoiceConfirmBeforeSending: &off, VoicePrefRevision: 1}
	require.NoError(t, us.UpdateUser(ctx, cur))

	// Stale snapshot (nil preferences) written back: nothing is reverted.
	stale.DisplayName = "Stale Writer"
	require.NoError(t, us.UpdateUser(ctx, stale))
	got, err := us.GetUser(ctx, id)
	require.NoError(t, err)
	require.Equal(t, "Stale Writer", got.DisplayName)
	require.NotNil(t, got.Preferences)
	require.NotNil(t, got.Preferences.VoiceConfirmBeforeSending)
	require.False(t, *got.Preferences.VoiceConfirmBeforeSending)
	require.EqualValues(t, 1, got.Preferences.VoicePrefRevision)

	// A write that flips the value without advancing the revision, or reuses
	// a lower one, is pinned.
	on := true
	got.Preferences = &store.UserPreferences{Theme: "dark", VoiceConfirmBeforeSending: &on, VoicePrefRevision: 1}
	require.NoError(t, us.UpdateUser(ctx, got))
	got, err = us.GetUser(ctx, id)
	require.NoError(t, err)
	require.Equal(t, "dark", got.Preferences.Theme, "unrelated preferences still update")
	require.False(t, *got.Preferences.VoiceConfirmBeforeSending)
	require.EqualValues(t, 1, got.Preferences.VoicePrefRevision)

	// Advancing the revision (the preferences handler) is accepted.
	got.Preferences.VoiceConfirmBeforeSending = &on
	got.Preferences.VoicePrefRevision = 2
	require.NoError(t, us.UpdateUser(ctx, got))
	got, err = us.GetUser(ctx, id)
	require.NoError(t, err)
	require.True(t, *got.Preferences.VoiceConfirmBeforeSending)
	require.EqualValues(t, 2, got.Preferences.VoicePrefRevision)

	// Clearing preferences wholesale never resets the counter.
	got.Preferences = nil
	require.NoError(t, us.UpdateUser(ctx, got))
	got, err = us.GetUser(ctx, id)
	require.NoError(t, err)
	require.NotNil(t, got.Preferences)
	require.EqualValues(t, 2, got.Preferences.VoicePrefRevision)
}
