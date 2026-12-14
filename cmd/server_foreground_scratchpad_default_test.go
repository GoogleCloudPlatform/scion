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

package cmd

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/hub"
	"github.com/knadh/koanf/providers/confmap"
	"github.com/knadh/koanf/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func koanfFromMap(t *testing.T, m map[string]interface{}) *koanf.Koanf {
	t.Helper()
	k := koanf.New(".")
	require.NoError(t, k.Load(confmap.Provider(m, "."), nil))
	return k
}

func TestApplyUnconfiguredK8sScratchpadDefault(t *testing.T) {
	nfsCfg := &config.GlobalConfig{
		ProjectStorage: &config.V1ProjectStorageConfig{
			Backend: config.WorkspaceStorageBackendNFS,
			NFS: &config.V1NFSConfig{
				MountRoot: "/mnt/scion-nfs",
				Shares:    []config.V1NFSShare{{ID: "s1", Server: "10.0.0.1", Export: "/export"}},
			},
		},
	}
	legacyGKESharedVolCfg := &config.GlobalConfig{
		WorkspaceStorage: &config.V1WorkspaceStorageConfig{
			Backend: config.WorkspaceStorageBackendGKESharedVolume,
			GKESharedVolume: &config.V1GKESharedVolumeConfig{
				VolumeName:  "gke-vol",
				PVClaimName: "gke-pvc",
			},
		},
	}
	boolTrue := true

	tests := []struct {
		name             string
		cfg              *config.GlobalConfig
		data             map[string]interface{}
		wantApplied      bool
		wantScratchpadOn bool
	}{
		{
			name: "kubernetes without NFS or storage class disables default scratchpad",
			data: map[string]interface{}{
				"active_profile":           "default",
				"profiles.default.runtime": "kubernetes",
				"runtimes.kubernetes.type": "kubernetes",
			},
			wantApplied:      true,
			wantScratchpadOn: false,
		},
		{
			name: "kubernetes with NFS in GlobalConfig keeps default scratchpad on",
			cfg:  nfsCfg,
			data: map[string]interface{}{
				"active_profile":           "default",
				"profiles.default.runtime": "kubernetes",
				"runtimes.kubernetes.type": "kubernetes",
			},
			wantApplied:      false,
			wantScratchpadOn: true,
		},
		{
			name: "kubernetes with NFS in bootstrap koanf keeps default scratchpad on",
			data: map[string]interface{}{
				"active_profile":                 "default",
				"profiles.default.runtime":       "kubernetes",
				"runtimes.kubernetes.type":       "kubernetes",
				"server.project_storage.backend": "nfs",
			},
			wantApplied:      false,
			wantScratchpadOn: true,
		},
		{
			name: "legacy workspace_storage gke-shared-volume in GlobalConfig and koanf still disables default scratchpad",
			cfg:  legacyGKESharedVolCfg,
			data: map[string]interface{}{
				"active_profile":                   "default",
				"profiles.default.runtime":         "kubernetes",
				"runtimes.kubernetes.type":         "kubernetes",
				"server.workspace_storage.backend": "gke-shared-volume",
			},
			wantApplied:      true,
			wantScratchpadOn: false,
		},
		{
			name: "legacy workspace_storage gke-shared-volume in koanf only disables default scratchpad",
			data: map[string]interface{}{
				"active_profile":                   "default",
				"profiles.default.runtime":         "kubernetes",
				"runtimes.kubernetes.type":         "kubernetes",
				"server.workspace_storage.backend": "gke-shared-volume",
			},
			wantApplied:      true,
			wantScratchpadOn: false,
		},
		{
			name: "legacy workspace_storage nfs with explicit shared_dir_storage local disables default scratchpad",
			data: map[string]interface{}{
				"active_profile":                    "default",
				"profiles.default.runtime":          "kubernetes",
				"runtimes.kubernetes.type":          "kubernetes",
				"server.workspace_storage.backend":  "nfs",
				"server.shared_dir_storage.backend": "local",
			},
			wantApplied:      true,
			wantScratchpadOn: false,
		},
		{
			name: "legacy workspace_storage nfs without shared_dir_storage keeps default scratchpad on",
			data: map[string]interface{}{
				"active_profile":                   "default",
				"profiles.default.runtime":         "kubernetes",
				"runtimes.kubernetes.type":         "kubernetes",
				"server.workspace_storage.backend": "nfs",
			},
			wantApplied:      false,
			wantScratchpadOn: true,
		},
		{
			name: "k8s runtime alias with explicit type disables default scratchpad",
			data: map[string]interface{}{
				"active_profile":           "default",
				"profiles.default.runtime": "k8s",
				"runtimes.k8s.type":        "k8s",
			},
			wantApplied:      true,
			wantScratchpadOn: false,
		},
		{
			name: "k8s runtime alias with omitted type disables default scratchpad",
			data: map[string]interface{}{
				"active_profile":           "default",
				"profiles.default.runtime": "k8s",
			},
			wantApplied:      true,
			wantScratchpadOn: false,
		},
		{
			name: "remote profile runtime alias disables default scratchpad",
			data: map[string]interface{}{
				"active_profile":          "remote",
				"profiles.remote.runtime": "remote",
			},
			wantApplied:      true,
			wantScratchpadOn: false,
		},
		{
			name: "kubernetes with runtime shared_dir_storage_class keeps default scratchpad on",
			data: map[string]interface{}{
				"active_profile":                               "default",
				"profiles.default.runtime":                     "kubernetes",
				"runtimes.kubernetes.type":                     "kubernetes",
				"runtimes.kubernetes.shared_dir_storage_class": "standard-rwx",
			},
			wantApplied:      false,
			wantScratchpadOn: true,
		},
		{
			name: "kubernetes with profile shared_dir_storage_class keeps default scratchpad on",
			data: map[string]interface{}{
				"active_profile":                            "default",
				"profiles.default.runtime":                  "kubernetes",
				"profiles.default.shared_dir_storage_class": "filestore-rwx",
				"runtimes.kubernetes.type":                  "kubernetes",
			},
			wantApplied:      false,
			wantScratchpadOn: true,
		},
		{
			name: "explicit project_defaults.default_scratchpad true is preserved",
			data: map[string]interface{}{
				"active_profile":                      "default",
				"profiles.default.runtime":            "kubernetes",
				"runtimes.kubernetes.type":            "kubernetes",
				"project_defaults.default_scratchpad": true,
			},
			wantApplied:      false,
			wantScratchpadOn: true,
		},
		{
			name: "explicit GlobalConfig.DefaultScratchpad true is preserved",
			cfg:  &config.GlobalConfig{DefaultScratchpad: &boolTrue},
			data: map[string]interface{}{
				"active_profile":           "default",
				"profiles.default.runtime": "kubernetes",
				"runtimes.kubernetes.type": "kubernetes",
			},
			wantApplied:      false,
			wantScratchpadOn: true,
		},
		{
			name: "docker runtime keeps default scratchpad on",
			data: map[string]interface{}{
				"active_profile":         "local",
				"profiles.local.runtime": "docker",
				"runtimes.docker.type":   "docker",
			},
			wantApplied:      false,
			wantScratchpadOn: true,
		},
		{
			name: "flat kubernetes instances without storage class disable default scratchpad",
			cfg: &config.GlobalConfig{
				RuntimeBroker: config.RuntimeBrokerConfig{
					Instances: []config.RuntimeBrokerInstanceConfig{
						{Key: "k8s-1", RuntimeTarget: &config.RuntimeTargetConfig{Type: config.RuntimeTargetTypeKubernetes}},
					},
				},
			},
			data:             map[string]interface{}{},
			wantApplied:      true,
			wantScratchpadOn: false,
		},
		{
			name: "flat k8s alias instance without storage class disables default scratchpad",
			cfg: &config.GlobalConfig{
				RuntimeBroker: config.RuntimeBrokerConfig{
					Instances: []config.RuntimeBrokerInstanceConfig{
						{Key: "k8s-1", RuntimeTarget: &config.RuntimeTargetConfig{Type: "k8s"}},
					},
				},
			},
			data:             map[string]interface{}{},
			wantApplied:      true,
			wantScratchpadOn: false,
		},
		{
			name: "flat kubernetes instance with storage class keeps default scratchpad on",
			cfg: &config.GlobalConfig{
				RuntimeBroker: config.RuntimeBrokerConfig{
					Instances: []config.RuntimeBrokerInstanceConfig{
						{Key: "k8s-1", RuntimeTarget: &config.RuntimeTargetConfig{Type: config.RuntimeTargetTypeKubernetes, SharedDirStorageClass: "standard-rwx"}},
					},
				},
			},
			data:             map[string]interface{}{},
			wantApplied:      false,
			wantScratchpadOn: true,
		},
		{
			name: "mixed flat docker and kubernetes instances keep default scratchpad on",
			cfg: &config.GlobalConfig{
				RuntimeBroker: config.RuntimeBrokerConfig{
					Instances: []config.RuntimeBrokerInstanceConfig{
						{Key: "k8s-1", RuntimeTarget: &config.RuntimeTargetConfig{Type: config.RuntimeTargetTypeKubernetes}},
						{Key: "docker-1", RuntimeTarget: &config.RuntimeTargetConfig{Type: "docker"}},
					},
				},
			},
			data:             map[string]interface{}{},
			wantApplied:      false,
			wantScratchpadOn: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			k := koanfFromMap(t, tc.data)
			gotApplied := applyUnconfiguredK8sScratchpadDefault(tc.cfg, k)
			assert.Equal(t, tc.wantApplied, gotApplied)

			fs := newFakeHubSettingStore()
			ctx := context.Background()
			require.NoError(t, syncHubSettings(ctx, fs, k))

			ops := hub.NewOperationalSettings(fs, k, koanf.New("."))
			_, err := ops.Refresh(ctx)
			require.NoError(t, err)
			assert.Equal(t, tc.wantScratchpadOn, ops.ProjectDefaultScratchpad())
		})
	}
}

func TestApplyUnconfiguredK8sScratchpadDefault_ResyncAndManagedPrecedence(t *testing.T) {
	ctx := context.Background()
	fs := newFakeHubSettingStore()

	// 1. Initial boot on K8s without NFS or storage class seeds default_scratchpad=false.
	kNoStorage := koanfFromMap(t, map[string]interface{}{
		"active_profile":           "default",
		"profiles.default.runtime": "kubernetes",
		"runtimes.kubernetes.type": "kubernetes",
	})
	require.True(t, applyUnconfiguredK8sScratchpadDefault(nil, kNoStorage))
	require.NoError(t, syncHubSettings(ctx, fs, kNoStorage))

	ops := hub.NewOperationalSettings(fs, kNoStorage, koanf.New("."))
	_, err := ops.Refresh(ctx)
	require.NoError(t, err)
	assert.False(t, ops.ProjectDefaultScratchpad())

	// 2. Enabling NFS on a later boot re-syncs the seeded row back to default (true).
	kWithNFS := koanfFromMap(t, map[string]interface{}{
		"active_profile":                 "default",
		"profiles.default.runtime":       "kubernetes",
		"runtimes.kubernetes.type":       "kubernetes",
		"server.project_storage.backend": "nfs",
	})
	require.False(t, applyUnconfiguredK8sScratchpadDefault(nil, kWithNFS))
	require.NoError(t, syncHubSettings(ctx, fs, kWithNFS))
	_, err = ops.Refresh(ctx)
	require.NoError(t, err)
	assert.True(t, ops.ProjectDefaultScratchpad())

	// 3. Admin-managed setting is never overwritten by the K8s default fallback.
	_, err = fs.UpsertHubSetting(ctx, "project_defaults", json.RawMessage(`{"default_scratchpad":true}`), "admin@example.com", -1, opsettings.OriginManaged)
	require.NoError(t, err)
	kNoStorage2 := koanfFromMap(t, map[string]interface{}{
		"active_profile":           "default",
		"profiles.default.runtime": "kubernetes",
		"runtimes.kubernetes.type": "kubernetes",
	})
	require.True(t, applyUnconfiguredK8sScratchpadDefault(nil, kNoStorage2))
	require.NoError(t, syncHubSettings(ctx, fs, kNoStorage2))
	_, err = ops.Refresh(ctx)
	require.NoError(t, err)
	assert.True(t, ops.ProjectDefaultScratchpad(), "managed row must not be overwritten by seeded fallback")
}
