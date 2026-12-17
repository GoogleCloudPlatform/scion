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

package brokersettings

import (
	"fmt"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRegistry_LookupAndAll(t *testing.T) {
	all := All()
	require.Len(t, all, 2)
	assert.Equal(t, MaxAgents, all[0])
	assert.Equal(t, KubernetesServiceAccountMappings, all[1])

	def, ok := Lookup("maxAgents")
	require.True(t, ok)
	assert.Equal(t, "quota.update", def.Permission)
	assert.Equal(t, ScopeHubQuota, def.Scope)

	def, ok = Lookup("kubernetesServiceAccountMappings")
	require.True(t, ok)
	assert.Equal(t, "broker.update", def.Permission)
	assert.Equal(t, ScopeBroker, def.Scope)

	_, ok = Lookup("unknownKey")
	assert.False(t, ok)
}

func TestNormalizeKubernetesServiceAccountMappings(t *testing.T) {
	assert.Nil(t, NormalizeKubernetesServiceAccountMappings(nil))
	assert.Nil(t, NormalizeKubernetesServiceAccountMappings(map[string]string{}))

	orig := map[string]string{"agent@proj.iam.gserviceaccount.com": "agent-ksa"}
	norm := NormalizeKubernetesServiceAccountMappings(orig)
	assert.Equal(t, orig, norm)
	// Mutating the normalized copy must not mutate the caller's map.
	norm["agent@proj.iam.gserviceaccount.com"] = "other-ksa"
	assert.Equal(t, "agent-ksa", orig["agent@proj.iam.gserviceaccount.com"])
}

func TestValidateKubernetesServiceAccountMappings(t *testing.T) {
	assert.NoError(t, ValidateKubernetesServiceAccountMappings(nil))
	assert.NoError(t, ValidateKubernetesServiceAccountMappings(map[string]string{}))
	assert.NoError(t, ValidateKubernetesServiceAccountMappings(map[string]string{
		"worker@my-project.iam.gserviceaccount.com": "worker-ksa",
	}))

	t.Run("exact cap allowed", func(t *testing.T) {
		m := make(map[string]string, MaxKubernetesServiceAccountMappings)
		for i := range MaxKubernetesServiceAccountMappings {
			m[fmt.Sprintf("sa-%03d@my-project.iam.gserviceaccount.com", i)] = fmt.Sprintf("ksa-%03d", i)
		}
		assert.NoError(t, ValidateKubernetesServiceAccountMappings(m))
	})

	t.Run("over cap rejected", func(t *testing.T) {
		m := make(map[string]string, MaxKubernetesServiceAccountMappings+1)
		for i := range MaxKubernetesServiceAccountMappings + 1 {
			m[fmt.Sprintf("sa-%03d@my-project.iam.gserviceaccount.com", i)] = fmt.Sprintf("ksa-%03d", i)
		}
		err := ValidateKubernetesServiceAccountMappings(m)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "256")
	})

	t.Run("uppercase GSA rejected", func(t *testing.T) {
		err := ValidateKubernetesServiceAccountMappings(map[string]string{
			"Worker@my-project.iam.gserviceaccount.com": "worker-ksa",
		})
		require.Error(t, err)
	})

	t.Run("malformed GSA rejected", func(t *testing.T) {
		err := ValidateKubernetesServiceAccountMappings(map[string]string{
			"not-a-gsa@example.com": "worker-ksa",
		})
		require.Error(t, err)
	})

	t.Run("empty KSA rejected", func(t *testing.T) {
		err := ValidateKubernetesServiceAccountMappings(map[string]string{
			"worker@my-project.iam.gserviceaccount.com": "",
		})
		require.Error(t, err)
	})

	t.Run("invalid DNS-1123 KSA rejected", func(t *testing.T) {
		err := ValidateKubernetesServiceAccountMappings(map[string]string{
			"worker@my-project.iam.gserviceaccount.com": "INVALID_KSA",
		})
		require.Error(t, err)
	})
}

func TestChangedKeys(t *testing.T) {
	five := int64(5)
	ten := int64(10)
	gsa := "worker@my-project.iam.gserviceaccount.com"

	assert.Empty(t, ChangedKeys(store.BrokerSettings{}, store.BrokerSettings{}))
	assert.Empty(t, ChangedKeys(
		store.BrokerSettings{KubernetesServiceAccountMappings: nil},
		store.BrokerSettings{KubernetesServiceAccountMappings: map[string]string{}},
	), "nil and empty map must diff as equal")

	assert.Equal(t, []KeyDef{MaxAgents}, ChangedKeys(
		store.BrokerSettings{MaxAgents: &five},
		store.BrokerSettings{MaxAgents: &ten},
	))

	assert.Equal(t, []KeyDef{KubernetesServiceAccountMappings}, ChangedKeys(
		store.BrokerSettings{MaxAgents: &five},
		store.BrokerSettings{MaxAgents: &five, KubernetesServiceAccountMappings: map[string]string{gsa: "ksa-1"}},
	))

	assert.Equal(t, []KeyDef{KubernetesServiceAccountMappings}, ChangedKeys(
		store.BrokerSettings{KubernetesServiceAccountMappings: map[string]string{gsa: "ksa-1"}},
		store.BrokerSettings{KubernetesServiceAccountMappings: map[string]string{gsa: "ksa-2"}},
	))

	assert.Equal(t, []KeyDef{MaxAgents, KubernetesServiceAccountMappings}, ChangedKeys(
		store.BrokerSettings{MaxAgents: &five, KubernetesServiceAccountMappings: map[string]string{gsa: "ksa-1"}},
		store.BrokerSettings{},
	))
}
