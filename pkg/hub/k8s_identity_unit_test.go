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

package hub

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBrokerEffectiveConfigOf_KubernetesIdentity(t *testing.T) {
	t.Run("valid kubernetes identity is recorded", func(t *testing.T) {
		info := &RemoteAgentInfo{
			RunID:       "run-1",
			Runtime:     "kubernetes",
			BrokerBuild: "v1.0.0",
			KubernetesIdentity: &api.AgentKubernetesIdentity{
				Namespace:          "scion-agents",
				ServiceAccountName: "agent-worker-ksa",
				GCPServiceAccount:  "worker@my-proj.iam.gserviceaccount.com",
				MetadataMode:       "assign",
			},
		}
		eff, ok := brokerEffectiveConfigOf(info, "broker-1", nil)
		require.True(t, ok)
		require.NotNil(t, eff.KubernetesIdentity)
		assert.Equal(t, "scion-agents", eff.KubernetesIdentity.Namespace)
		assert.Equal(t, "agent-worker-ksa", eff.KubernetesIdentity.ServiceAccountName)
		assert.Equal(t, "worker@my-proj.iam.gserviceaccount.com", eff.KubernetesIdentity.GCPServiceAccount)
		assert.Equal(t, "assign", eff.KubernetesIdentity.MetadataMode)
	})

	t.Run("valid WI pool principal is accepted", func(t *testing.T) {
		info := &RemoteAgentInfo{
			RunID:       "run-1",
			Runtime:     "kubernetes",
			BrokerBuild: "v1.0.0",
			KubernetesIdentity: &api.AgentKubernetesIdentity{
				Namespace:          "default",
				ServiceAccountName: "default",
				GCPServiceAccount:  "my-proj.svc.id.goog",
				MetadataMode:       "passthrough",
			},
		}
		eff, ok := brokerEffectiveConfigOf(info, "broker-1", nil)
		require.True(t, ok)
		require.NotNil(t, eff.KubernetesIdentity)
		assert.Equal(t, "my-proj.svc.id.goog", eff.KubernetesIdentity.GCPServiceAccount)
	})

	t.Run("hostile and invalid broker fields are omitted", func(t *testing.T) {
		info := &RemoteAgentInfo{
			RunID:       "run-1",
			Runtime:     "kubernetes",
			BrokerBuild: "v1.0.0",
			KubernetesIdentity: &api.AgentKubernetesIdentity{
				Namespace:          "INVALID_NS/../../etc",
				ServiceAccountName: "bad\x1b[31m-ksa\n",
				GCPServiceAccount:  "evil\u202e@proj.iam.gserviceaccount.com",
				MetadataMode:       "admin-bypass",
			},
		}
		eff, ok := brokerEffectiveConfigOf(info, "broker-1", nil)
		require.True(t, ok)
		assert.Nil(t, eff.KubernetesIdentity, "all invalid fields must produce nil KubernetesIdentity")
	})

	t.Run("non-kubernetes runtime drops kubernetesIdentity", func(t *testing.T) {
		info := &RemoteAgentInfo{
			RunID:       "run-1",
			Runtime:     "docker",
			BrokerBuild: "v1.0.0",
			KubernetesIdentity: &api.AgentKubernetesIdentity{
				Namespace:          "scion-agents",
				ServiceAccountName: "default",
				MetadataMode:       "passthrough",
			},
		}
		eff, ok := brokerEffectiveConfigOf(info, "broker-1", nil)
		require.True(t, ok)
		assert.Nil(t, eff.KubernetesIdentity)
	})

	t.Run("oversized fields are omitted", func(t *testing.T) {
		info := &RemoteAgentInfo{
			RunID:       "run-1",
			Runtime:     "kubernetes",
			BrokerBuild: "v1.0.0",
			KubernetesIdentity: &api.AgentKubernetesIdentity{
				Namespace:          strings.Repeat("a", 64),
				ServiceAccountName: strings.Repeat("a", 254),
				GCPServiceAccount:  strings.Repeat("a", 251) + "@b.com",
				MetadataMode:       "block",
			},
		}
		eff, ok := brokerEffectiveConfigOf(info, "broker-1", nil)
		require.True(t, ok)
		require.NotNil(t, eff.KubernetesIdentity)
		assert.Empty(t, eff.KubernetesIdentity.Namespace)
		assert.Empty(t, eff.KubernetesIdentity.ServiceAccountName)
		assert.Empty(t, eff.KubernetesIdentity.GCPServiceAccount)
		assert.Equal(t, "block", eff.KubernetesIdentity.MetadataMode)
	})
}

func TestAgentEffectiveConfigView_KubernetesIdentity(t *testing.T) {
	k8sID := &store.AgentKubernetesIdentity{
		Namespace:          "scion-agents",
		ServiceAccountName: "agent-worker-ksa",
		GCPServiceAccount:  "worker@my-proj.iam.gserviceaccount.com",
		MetadataMode:       "assign",
	}

	t.Run("privileged viewer on current k8s run sees kubernetesIdentity", func(t *testing.T) {
		agent := &store.Agent{
			Runtime: "kubernetes",
			RunID:   "run-1",
			EffectiveConfig: &store.AgentEffectiveConfig{
				RunID:              "run-1",
				Runtime:            "kubernetes",
				KubernetesIdentity: k8sID,
			},
		}
		view := agentEffectiveConfigView(agent, true)
		require.NotNil(t, view)
		require.NotNil(t, view.KubernetesIdentity)
		assert.Equal(t, "scion-agents", view.KubernetesIdentity.Namespace)
		assert.Equal(t, "agent-worker-ksa", view.KubernetesIdentity.ServiceAccountName)
		assert.Equal(t, "worker@my-proj.iam.gserviceaccount.com", view.KubernetesIdentity.GCPServiceAccount)
		assert.Equal(t, "assign", view.KubernetesIdentity.MetadataMode)
	})

	t.Run("non-privileged viewer gets nil when no limits exist", func(t *testing.T) {
		agent := &store.Agent{
			Runtime: "kubernetes",
			RunID:   "run-1",
			EffectiveConfig: &store.AgentEffectiveConfig{
				RunID:              "run-1",
				Runtime:            "kubernetes",
				KubernetesIdentity: k8sID,
			},
		}
		view := agentEffectiveConfigView(agent, false)
		assert.Nil(t, view)
	})

	t.Run("non-privileged viewer keeps limits without kubernetesIdentity", func(t *testing.T) {
		agent := &store.Agent{
			Runtime: "kubernetes",
			RunID:   "run-1",
			EffectiveConfig: &store.AgentEffectiveConfig{
				RunID:              "run-1",
				Runtime:            "kubernetes",
				MaxTurns:           25,
				KubernetesIdentity: k8sID,
			},
		}
		view := agentEffectiveConfigView(agent, false)
		require.NotNil(t, view)
		assert.Equal(t, 25, view.MaxTurns)
		assert.Nil(t, view.KubernetesIdentity)
	})

	t.Run("stale run after restart/resume omits kubernetesIdentity", func(t *testing.T) {
		agent := &store.Agent{
			Runtime: "kubernetes",
			RunID:   "run-2",
			EffectiveConfig: &store.AgentEffectiveConfig{
				RunID:              "run-1",
				Runtime:            "kubernetes",
				KubernetesIdentity: k8sID,
			},
		}
		view := agentEffectiveConfigView(agent, true)
		assert.Nil(t, view)
	})

	t.Run("empty agent.RunID fails closed and omits kubernetesIdentity", func(t *testing.T) {
		agent := &store.Agent{
			Runtime: "kubernetes",
			RunID:   "",
			EffectiveConfig: &store.AgentEffectiveConfig{
				RunID:              "run-1",
				Runtime:            "kubernetes",
				MaxTurns:           20,
				KubernetesIdentity: k8sID,
			},
		}
		view := agentEffectiveConfigView(agent, true)
		require.NotNil(t, view)
		assert.Equal(t, 20, view.MaxTurns)
		assert.Nil(t, view.KubernetesIdentity)
	})

	t.Run("empty eff.RunID fails closed and omits kubernetesIdentity", func(t *testing.T) {
		agent := &store.Agent{
			Runtime: "kubernetes",
			RunID:   "run-1",
			EffectiveConfig: &store.AgentEffectiveConfig{
				RunID:              "",
				Runtime:            "kubernetes",
				KubernetesIdentity: k8sID,
			},
		}
		view := agentEffectiveConfigView(agent, true)
		assert.Nil(t, view)
	})

	t.Run("both RunIDs empty fails closed and omits kubernetesIdentity", func(t *testing.T) {
		agent := &store.Agent{
			Runtime: "kubernetes",
			RunID:   "",
			EffectiveConfig: &store.AgentEffectiveConfig{
				RunID:              "",
				Runtime:            "kubernetes",
				KubernetesIdentity: k8sID,
			},
		}
		view := agentEffectiveConfigView(agent, true)
		assert.Nil(t, view)
	})

	t.Run("non-kubernetes runtime omits kubernetesIdentity", func(t *testing.T) {
		agent := &store.Agent{
			Runtime: "docker",
			RunID:   "run-1",
			EffectiveConfig: &store.AgentEffectiveConfig{
				RunID:              "run-1",
				Runtime:            "kubernetes",
				KubernetesIdentity: k8sID,
			},
		}
		view := agentEffectiveConfigView(agent, true)
		assert.Nil(t, view)
	})
}

func TestStoreAgentMarshal_NeverLeaksEffectiveConfig(t *testing.T) {
	a := store.Agent{
		ID:      "agent-1",
		Slug:    "agent-1",
		Name:    "agent-1",
		Runtime: "kubernetes",
		EffectiveConfig: &store.AgentEffectiveConfig{
			RunID:   "run-1",
			Runtime: "kubernetes",
			KubernetesIdentity: &store.AgentKubernetesIdentity{
				Namespace:          "secret-cluster-ns",
				ServiceAccountName: "secret-ksa-name",
				GCPServiceAccount:  "secret-sa@proj.iam.gserviceaccount.com",
				MetadataMode:       "assign",
			},
		},
	}
	raw, err := json.Marshal(a)
	require.NoError(t, err)
	body := string(raw)
	assert.NotContains(t, body, "kubernetesIdentity")
	assert.NotContains(t, body, "secret-cluster-ns")
	assert.NotContains(t, body, "secret-ksa-name")
	assert.NotContains(t, body, "secret-sa@proj.iam.gserviceaccount.com")
}
