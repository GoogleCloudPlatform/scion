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

package hubclient

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The per-profile default map carries omitempty: nil and empty maps are omitted
// on encode, while non-empty maps marshal normally.
func TestProjectSettings_ProfileDefaultSAMapMarshalling(t *testing.T) {
	b, err := json.Marshal(ProjectSettings{DefaultGCPIdentityServiceAccountIDByProfile: map[string]string{}})
	require.NoError(t, err)
	assert.NotContains(t, string(b), `"defaultGCPIdentityServiceAccountIDByProfile"`, "an empty map is omitted under omitempty")

	b, err = json.Marshal(ProjectSettings{})
	require.NoError(t, err)
	assert.NotContains(t, string(b), `"defaultGCPIdentityServiceAccountIDByProfile"`, "a nil map is omitted under omitempty")

	b, err = json.Marshal(ProjectSettings{DefaultGCPIdentityServiceAccountIDByProfile: map[string]string{"k8s": "sa"}})
	require.NoError(t, err)
	assert.Contains(t, string(b), `"defaultGCPIdentityServiceAccountIDByProfile":{"k8s":"sa"}`)
}

// The per-broker default map carries omitempty: nil and empty maps are omitted
// on encode, while non-empty maps marshal normally.
func TestProjectSettings_BrokerDefaultSAMapMarshalling(t *testing.T) {
	b, err := json.Marshal(ProjectSettings{DefaultGCPIdentityServiceAccountIDByBroker: map[string]string{}})
	require.NoError(t, err)
	assert.NotContains(t, string(b), `"defaultGCPIdentityServiceAccountIDByBroker"`, "an empty map is omitted under omitempty")

	b, err = json.Marshal(ProjectSettings{})
	require.NoError(t, err)
	assert.NotContains(t, string(b), `"defaultGCPIdentityServiceAccountIDByBroker"`, "a nil map is omitted under omitempty")

	b, err = json.Marshal(ProjectSettings{DefaultGCPIdentityServiceAccountIDByBroker: map[string]string{"broker-1": "sa"}})
	require.NoError(t, err)
	assert.Contains(t, string(b), `"defaultGCPIdentityServiceAccountIDByBroker":{"broker-1":"sa"}`)
}

// TemplateOverrides carries omitempty: nil and empty maps are omitted on
// encode, while non-empty maps marshal normally.
func TestProjectSettings_TemplateOverridesMapMarshalling(t *testing.T) {
	b, err := json.Marshal(ProjectSettings{TemplateOverrides: map[string]ProjectTemplateOverride{}})
	require.NoError(t, err)
	assert.NotContains(t, string(b), `"templateOverrides"`, "an empty map is omitted under omitempty")

	b, err = json.Marshal(ProjectSettings{})
	require.NoError(t, err)
	assert.NotContains(t, string(b), `"templateOverrides"`, "a nil map is omitted under omitempty")

	b, err = json.Marshal(ProjectSettings{
		TemplateOverrides: map[string]ProjectTemplateOverride{
			"developer": {Model: "large"},
		},
	})
	require.NoError(t, err)
	assert.Contains(t, string(b), `"templateOverrides":{"developer":{"model":"large"}}`)
}

// Decoding a Hub ProjectSettings JSON response that omits the optional map
// fields and re-encoding it must not emit null members for them.
func TestProjectSettings_RoundTripOmitsAbsentMapFields(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{
			name: "empty settings object",
			raw:  `{}`,
		},
		{
			name: "populated non-map settings",
			raw:  `{"defaultTemplate":"developer","defaultModel":"large"}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var decoded ProjectSettings
			require.NoError(t, json.Unmarshal([]byte(tc.raw), &decoded))

			encoded, err := json.Marshal(decoded)
			require.NoError(t, err)

			assert.NotContains(t, string(encoded), `"defaultGCPIdentityServiceAccountIDByProfile"`)
			assert.NotContains(t, string(encoded), `"defaultGCPIdentityServiceAccountIDByBroker"`)
			assert.NotContains(t, string(encoded), `"templateOverrides"`)
			assert.JSONEq(t, tc.raw, string(encoded))
		})
	}
}
