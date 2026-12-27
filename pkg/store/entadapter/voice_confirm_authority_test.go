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
	"encoding/json"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestReadVoiceConfirmAuthority(t *testing.T) {
	ctx := context.Background()
	client := newTestEntClient(t)
	us := NewUserStore(client)
	hs := NewHubSettingStore(client)

	id := uuid.NewString()
	require.NoError(t, us.CreateUser(ctx, &store.User{ID: id, Email: "vca@example.com", DisplayName: "V", Role: store.UserRoleMember, Status: "active"}))

	// Nothing stored: unset preference, no policy, revision 0.
	a, err := us.ReadVoiceConfirmAuthority(ctx, id)
	require.NoError(t, err)
	require.Nil(t, a.Preference)
	require.False(t, a.HubRequiresConfirmation)
	require.Zero(t, a.PolicyRevision)

	// Saved preference off with revision.
	off := false
	u, err := us.GetUser(ctx, id)
	require.NoError(t, err)
	u.Preferences = &store.UserPreferences{VoiceConfirmBeforeSending: &off, VoicePrefRevision: 5}
	require.NoError(t, us.UpdateUser(ctx, u))
	a, err = us.ReadVoiceConfirmAuthority(ctx, id)
	require.NoError(t, err)
	require.NotNil(t, a.Preference)
	require.False(t, *a.Preference)
	require.EqualValues(t, 5, a.PrefRevision)

	// Policy write: restriction on, revision advances; reset advances again and never reuses.
	doc, _ := json.Marshal(map[string]any{"require_confirmation": true})
	_, err = hs.UpsertHubSetting(ctx, "voice", doc, "admin", 0, "managed")
	require.NoError(t, err)
	a, err = us.ReadVoiceConfirmAuthority(ctx, id)
	require.NoError(t, err)
	require.True(t, a.HubRequiresConfirmation)
	r1 := a.PolicyRevision
	require.Positive(t, r1)

	require.NoError(t, hs.DeleteHubSetting(ctx, "voice"))
	a, err = us.ReadVoiceConfirmAuthority(ctx, id)
	require.NoError(t, err)
	require.False(t, a.HubRequiresConfirmation)
	require.Greater(t, a.PolicyRevision, r1, "reset must advance, never reuse, the policy revision")

	// Unreadable policy and unknown user fail closed with an error.
	_, err = hs.UpsertHubSetting(ctx, "voice", json.RawMessage(`{"provider":"bogus"}`), "admin", 0, "managed")
	if err == nil {
		_, err = us.ReadVoiceConfirmAuthority(ctx, id)
		require.Error(t, err)
	}
	_, err = us.ReadVoiceConfirmAuthority(ctx, uuid.NewString())
	require.Error(t, err)
	_, err = us.ReadVoiceConfirmAuthority(ctx, "not-a-uuid")
	require.Error(t, err)
}
