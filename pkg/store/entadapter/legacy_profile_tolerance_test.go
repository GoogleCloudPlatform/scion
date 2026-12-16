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

	entschema "github.com/GoogleCloudPlatform/scion/pkg/ent/schema"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUserPreferences_IgnoresStaleDefaultProfileOnRead(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	us := NewUserStore(client)

	uid := uuid.New()
	_, err := client.User.Create().
		SetID(uid).
		SetEmail("legacy-pref@example.com").
		SetDisplayName("Legacy Pref User").
		SetPreferences(&entschema.UserPreferences{
			DefaultTemplate: "claude",
			DefaultProfile:  "gke-legacy",
			Theme:           "dark",
		}).
		Save(ctx)
	require.NoError(t, err)

	got, err := us.GetUser(ctx, uid.String())
	require.NoError(t, err)
	require.NotNil(t, got.Preferences)
	assert.Equal(t, "claude", got.Preferences.DefaultTemplate)
	assert.Equal(t, "dark", got.Preferences.Theme)

	raw, err := json.Marshal(got.Preferences)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "defaultProfile")
}

func TestAgentAppliedConfig_DeserializesHistoricalProfileReadOnly(t *testing.T) {
	raw := `{"profile":"legacy-gke","harnessConfig":"claude","createInputs":{"profile":"legacy-gke","harnessConfig":"claude"}}`
	var ac store.AgentAppliedConfig
	require.NoError(t, json.Unmarshal([]byte(raw), &ac))
	assert.Equal(t, "legacy-gke", ac.Profile) //nolint:staticcheck // testing read-only deserialization of historical field
	require.NotNil(t, ac.CreateInputs)
	assert.Equal(t, "legacy-gke", ac.CreateInputs.Profile) //nolint:staticcheck // testing read-only deserialization of historical field
}
