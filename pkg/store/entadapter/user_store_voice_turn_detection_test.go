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

// TestUserStore_PreferencesVoiceTurnDetection_RoundTrip verifies that
// preferences.voiceTurnDetection survives a store write and read next to the
// other voice preferences.
func TestUserStore_PreferencesVoiceTurnDetection_RoundTrip(t *testing.T) {
	ctx := context.Background()
	us := NewUserStore(newTestEntClient(t))

	id := uuid.NewString()
	require.NoError(t, us.CreateUser(ctx, &store.User{
		ID:          id,
		Email:       "turn-detection@example.com",
		DisplayName: "Turn Detection",
		Role:        store.UserRoleMember,
		Status:      "active",
		Preferences: &store.UserPreferences{
			VoiceMode:          store.VoiceModeToggleTalk,
			VoiceTurnDetection: store.VoiceTurnDetectionAuto,
		},
	}))

	got, err := us.GetUser(ctx, id)
	require.NoError(t, err)
	require.NotNil(t, got.Preferences)
	require.Equal(t, store.VoiceModeToggleTalk, got.Preferences.VoiceMode)
	require.Equal(t, store.VoiceTurnDetectionAuto, got.Preferences.VoiceTurnDetection)

	got.Preferences.VoiceTurnDetection = ""
	require.NoError(t, us.UpdateUser(ctx, got))
	got2, err := us.GetUser(ctx, id)
	require.NoError(t, err)
	require.Empty(t, got2.Preferences.VoiceTurnDetection)
}
