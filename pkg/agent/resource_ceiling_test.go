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

package agent

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
)

// TestApplyEnvironmentResources_ResourceCeiling pins the broker-side
// pre-execution check of the Hub's shared-budget ceiling
// (ptone/scion#12807): the request the broker resolves from its own tiers
// (settings default_resources, profile resources, harness overrides), which
// the Hub never sees, is measured by the same rule the Hub charged with and
// refused with a typed launch failure when it exceeds the ceiling or cannot
// be measured; the built-in CPU limit is never counted against it.
func TestApplyEnvironmentResources_ResourceCeiling(t *testing.T) {
	ceiling := &api.HubAgentDefaults{ResourceCeiling: &api.ResourceCeiling{CPUMillis: 1000, MemoryMiB: 1024}}
	withCeiling := api.ContextWithHubAgentDefaults(context.Background(), ceiling)
	settingsWith := func(profile *api.ResourceSpec, defaults *api.ResourceSpec) *config.VersionedSettings {
		vs := &config.VersionedSettings{DefaultResources: defaults}
		if profile != nil {
			vs.Profiles = map[string]config.V1ProfileConfig{"batch": {Runtime: "docker", Resources: profile}}
		}
		return vs
	}
	failure := func(t *testing.T, err error) *runtime.LaunchFailure {
		t.Helper()
		var lf *runtime.LaunchFailure
		require.ErrorAs(t, err, &lf)
		assert.Equal(t, api.LaunchCodeResourceCeilingExceeded, lf.Code)
		assert.Equal(t, api.LaunchStepLaunching, lf.Step)
		return lf
	}

	t.Run("profile request above the ceiling is refused before anything runs", func(t *testing.T) {
		cfg := &api.ScionConfig{}
		err := applyEnvironmentResources(withCeiling, cfg, settingsWith(&api.ResourceSpec{Requests: api.ResourceList{CPU: "2"}}, nil), "batch", "claude")
		lf := failure(t, err)
		assert.Contains(t, lf.Error(), "cpu=2000m")
	})
	t.Run("broker default_resources memory above the ceiling is refused", func(t *testing.T) {
		cfg := &api.ScionConfig{}
		err := applyEnvironmentResources(withCeiling, cfg, settingsWith(nil, &api.ResourceSpec{Limits: api.ResourceList{Memory: "4Gi"}}), "", "claude")
		lf := failure(t, err)
		assert.Contains(t, lf.Error(), "memory=4096Mi")
	})
	t.Run("the agent's own request within the ceiling passes and the built-in CPU limit is not counted", func(t *testing.T) {
		cfg := &api.ScionConfig{Resources: &api.ResourceSpec{Requests: api.ResourceList{CPU: "1", Memory: "1Gi"}}}
		require.NoError(t, applyEnvironmentResources(withCeiling, cfg, settingsWith(nil, nil), "", "claude"))
		assert.Equal(t, "2", cfg.Resources.Limits.CPU, "the built-in CPU limit still applies after the check")
	})
	t.Run("an unparseable resolved quantity is refused, not ignored", func(t *testing.T) {
		cfg := &api.ScionConfig{}
		err := applyEnvironmentResources(withCeiling, cfg, settingsWith(&api.ResourceSpec{Requests: api.ResourceList{Memory: "lots"}}, nil), "batch", "claude")
		lf := failure(t, err)
		assert.Contains(t, lf.Error(), "requests.memory")
	})
	t.Run("kubernetes.resources override above the ceiling is refused", func(t *testing.T) {
		cfg := &api.ScionConfig{
			Resources: &api.ResourceSpec{Requests: api.ResourceList{CPU: "500m", Memory: "512Mi"}},
			Kubernetes: &api.KubernetesConfig{Resources: &api.K8sResources{
				Requests: map[string]string{"cpu": "64", "memory": "256Gi"},
				Limits:   map[string]string{"cpu": "64", "memory": "256Gi"},
			}},
		}
		err := applyEnvironmentResources(withCeiling, cfg, settingsWith(nil, nil), "", "claude")
		lf := failure(t, err)
		assert.Contains(t, lf.Error(), "cpu=64000m")
		assert.Contains(t, lf.Error(), "memory=262144Mi")
	})
	t.Run("no ceiling checks nothing", func(t *testing.T) {
		cfg := &api.ScionConfig{}
		noCeiling := api.ContextWithHubAgentDefaults(context.Background(), &api.HubAgentDefaults{MaxTurns: 3})
		require.NoError(t, applyEnvironmentResources(noCeiling, cfg, settingsWith(&api.ResourceSpec{Requests: api.ResourceList{CPU: "8"}}, nil), "batch", "claude"))
		require.NoError(t, applyEnvironmentResources(context.Background(), cfg, settingsWith(&api.ResourceSpec{Requests: api.ResourceList{Memory: "lots"}}, nil), "batch", "claude"))
	})
	t.Run("a refusal is never a plain error the launch would run through", func(t *testing.T) {
		err := checkResourceCeiling(withCeiling, &api.ResourceSpec{Requests: api.ResourceList{CPU: "1001m"}}, nil)
		var lf *runtime.LaunchFailure
		require.True(t, errors.As(err, &lf))
	})
}
