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

package cmd

import (
	"errors"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Broker profiles register their resolved runtime type as Type (the
// runtime entry's explicit type, else its key), not the runtime key.

// runtimeTypeSettings returns versioned settings for one profile per case:
//   - gke:          key "gke", type kubernetes
//   - docker-k8s:   key "docker", type kubernetes
//   - docker-local: key "docker-local", type docker
//   - plain-k8s:    key "kubernetes", no explicit type (key == type)
//   - drifted:      names a different entry than the legacy settings do
func runtimeTypeSettings() *config.VersionedSettings {
	return &config.VersionedSettings{
		Profiles: map[string]config.V1ProfileConfig{
			"gke":          {Runtime: "gke"},
			"docker-k8s":   {Runtime: "docker"},
			"docker-local": {Runtime: "docker-local"},
			"plain-k8s":    {Runtime: "kubernetes"},
			// The versioned settings name a different runtime entry than
			// the settings the profiles are built from: keep the key.
			"drifted": {Runtime: "gke"},
		},
		Runtimes: map[string]config.V1RuntimeConfig{
			"gke":          {Type: "kubernetes"},
			"docker":       {Type: "kubernetes"},
			"docker-local": {Type: "docker"},
			"kubernetes":   {},
		},
	}
}

func runtimeTypeLegacySettings(names ...string) *config.Settings {
	all := map[string]config.ProfileConfig{
		"gke":          {Runtime: "gke"},
		"docker-k8s":   {Runtime: "docker"},
		"docker-local": {Runtime: "docker-local"},
		"plain-k8s":    {Runtime: "kubernetes"},
		"drifted":      {Runtime: "k8s-old"},
		"unknown":      {Runtime: "podman"}, // not in the versioned settings
	}
	if len(names) == 0 {
		return &config.Settings{Profiles: all}
	}
	out := map[string]config.ProfileConfig{}
	for _, n := range names {
		out[n] = all[n]
	}
	return &config.Settings{Profiles: out}
}

func storeProfileByName(t *testing.T, profiles []store.BrokerProfile, name string) store.BrokerProfile {
	t.Helper()
	for _, p := range profiles {
		if p.Name == name {
			return p
		}
	}
	t.Fatalf("profile %q not found in %+v", name, profiles)
	return store.BrokerProfile{}
}

func TestBuildBrokerProfiles_RegistersResolvedRuntimeType(t *testing.T) {
	stubBrokerMappingSettings(t, runtimeTypeSettings(), nil)

	profiles := buildBrokerProfiles(runtimeTypeLegacySettings())

	for name, want := range map[string]string{
		"gke":          "kubernetes",
		"docker-k8s":   "kubernetes",
		"docker-local": "docker",
		"plain-k8s":    "kubernetes", // key == type: unchanged
		"drifted":      "k8s-old",    // settings disagree on the entry: key kept
		"unknown":      "podman",     // not in the versioned settings: key kept
	} {
		assert.Equal(t, want, profileByName(t, profiles, name).Type, "profile %q", name)
	}
}

// A settings load failure at join must not fail or block the join: profiles
// register their runtime key as Type, as brokers did before.
func TestBuildBrokerProfiles_SettingsLoadErrorKeepsRuntimeKey(t *testing.T) {
	stubBrokerMappingSettings(t, nil, errors.New("boom"))

	profiles := buildBrokerProfiles(runtimeTypeLegacySettings("gke", "docker-k8s", "docker-local"))

	assert.Equal(t, "gke", profileByName(t, profiles, "gke").Type)
	assert.Equal(t, "docker", profileByName(t, profiles, "docker-k8s").Type)
	assert.Equal(t, "docker-local", profileByName(t, profiles, "docker-local").Type)
}

// On a broker whose default runtime is not local-only (e.g. kubernetes or
// cloudrun), buildBrokerProfiles drops profiles whose resolved runtime type is
// local-only (docker, podman, container), matching /info and the embedded
// broker registration (ptone/scion#7312).
func TestBuildBrokerProfiles_DropsLocalOnlyProfilesOnNonLocalDefault(t *testing.T) {
	t.Run("kubernetes default drops local-only profiles by resolved type", func(t *testing.T) {
		vs := runtimeTypeSettings()
		vs.ActiveProfile = "gke"
		vs.Profiles["local"] = config.V1ProfileConfig{Runtime: "docker-plain"}
		vs.Profiles["podman-prof"] = config.V1ProfileConfig{Runtime: "podman"}
		vs.Profiles["container-prof"] = config.V1ProfileConfig{Runtime: "container"}
		vs.Runtimes["docker-plain"] = config.V1RuntimeConfig{Type: "docker"}
		vs.Runtimes["podman"] = config.V1RuntimeConfig{}
		vs.Runtimes["container"] = config.V1RuntimeConfig{}
		stubBrokerMappingSettings(t, vs, nil)

		legacy := runtimeTypeLegacySettings("gke", "docker-k8s", "docker-local", "plain-k8s")
		legacy.ActiveProfile = "gke"
		legacy.Profiles["local"] = config.ProfileConfig{Runtime: "docker-plain"}
		legacy.Profiles["podman-prof"] = config.ProfileConfig{Runtime: "podman"}
		legacy.Profiles["container-prof"] = config.ProfileConfig{Runtime: "container"}

		profiles := buildBrokerProfiles(legacy)
		names := map[string]string{}
		for _, p := range profiles {
			names[p.Name] = p.Type
		}
		assert.Equal(t, "kubernetes", names["gke"], "gke (type kubernetes) must be kept")
		assert.Equal(t, "kubernetes", names["docker-k8s"], "key docker / type kubernetes must be kept")
		assert.Equal(t, "kubernetes", names["plain-k8s"], "plain kubernetes must be kept")
		assert.NotContains(t, names, "docker-local", "key docker-local / type docker must be dropped")
		assert.NotContains(t, names, "local", "built-in local docker profile must be dropped")
		assert.NotContains(t, names, "podman-prof", "podman profile must be dropped")
		assert.NotContains(t, names, "container-prof", "container profile must be dropped")
	})

	t.Run("cloudrun default drops local-only profiles", func(t *testing.T) {
		vs := &config.VersionedSettings{
			ActiveProfile: "cloudrun",
			Profiles: map[string]config.V1ProfileConfig{
				"local":    {Runtime: "docker"},
				"remote":   {Runtime: "kubernetes"},
				"cloudrun": {Runtime: "cr-entry"},
			},
			Runtimes: map[string]config.V1RuntimeConfig{
				"docker":     {},
				"kubernetes": {},
				"cr-entry":   {Type: "cloudrun"},
			},
		}
		stubBrokerMappingSettings(t, vs, nil)

		legacy := &config.Settings{
			ActiveProfile: "cloudrun",
			Profiles: map[string]config.ProfileConfig{
				"local":    {Runtime: "docker"},
				"remote":   {Runtime: "kubernetes"},
				"cloudrun": {Runtime: "cr-entry"},
			},
		}

		profiles := buildBrokerProfiles(legacy)
		names := map[string]string{}
		for _, p := range profiles {
			names[p.Name] = p.Type
		}
		assert.Equal(t, map[string]string{
			"cloudrun": "cloudrun",
			"remote":   "kubernetes",
		}, names)
	})

	t.Run("docker default keeps local-only and non-local profiles", func(t *testing.T) {
		t.Setenv("K_SERVICE", "")
		t.Setenv("CLOUD_RUN_INSTANCE", "")
		vs := runtimeTypeSettings()
		vs.ActiveProfile = "docker-local"
		stubBrokerMappingSettings(t, vs, nil)

		legacy := runtimeTypeLegacySettings("gke", "docker-local", "plain-k8s")
		legacy.ActiveProfile = "docker-local"

		profiles := buildBrokerProfiles(legacy)
		names := map[string]string{}
		for _, p := range profiles {
			names[p.Name] = p.Type
		}
		assert.Equal(t, map[string]string{
			"gke":          "kubernetes",
			"docker-local": "docker",
			"plain-k8s":    "kubernetes",
		}, names)
	})

	t.Run("mapping load error does not over-filter on raw runtime key", func(t *testing.T) {
		stubBrokerMappingSettings(t, nil, errors.New("settings unreadable"))

		legacy := &config.Settings{
			ActiveProfile: "custom",
			Profiles: map[string]config.ProfileConfig{
				"custom": {Runtime: "my-docker"},
				"local":  {Runtime: "docker"},
			},
		}

		profiles := buildBrokerProfiles(legacy)
		names := map[string]string{}
		for _, p := range profiles {
			names[p.Name] = p.Type
		}
		assert.Equal(t, map[string]string{
			"custom": "my-docker",
			"local":  "docker",
		}, names)
	})

	for _, rtKey := range []string{"local", "auto"} {
		t.Run("active runtime "+rtKey+" off Cloud Run keeps docker profiles", func(t *testing.T) {
			t.Setenv("K_SERVICE", "")
			t.Setenv("CLOUD_RUN_INSTANCE", "")
			vs := &config.VersionedSettings{
				ActiveProfile: "default-local",
				Profiles: map[string]config.V1ProfileConfig{
					"default-local": {Runtime: rtKey},
					"local":         {Runtime: "docker"},
				},
				Runtimes: map[string]config.V1RuntimeConfig{
					"docker": {},
				},
			}
			stubBrokerMappingSettings(t, vs, nil)

			legacy := &config.Settings{
				ActiveProfile: "default-local",
				Profiles: map[string]config.ProfileConfig{
					"default-local": {Runtime: rtKey},
					"local":         {Runtime: "docker"},
				},
			}

			profiles := buildBrokerProfiles(legacy)
			names := map[string]string{}
			for _, p := range profiles {
				names[p.Name] = p.Type
			}
			assert.Contains(t, names, "local", "docker profile must not be dropped when active runtime is %q off Cloud Run", rtKey)
		})
	}

	t.Run("remote alias active runtime normalizes to kubernetes and drops local-only profiles", func(t *testing.T) {
		t.Setenv("K_SERVICE", "")
		t.Setenv("CLOUD_RUN_INSTANCE", "")
		vs := &config.VersionedSettings{
			ActiveProfile: "remote-prof",
			Profiles: map[string]config.V1ProfileConfig{
				"remote-prof": {Runtime: "remote"},
				"local":       {Runtime: "docker"},
			},
			Runtimes: map[string]config.V1RuntimeConfig{
				"remote": {},
				"docker": {},
			},
		}
		stubBrokerMappingSettings(t, vs, nil)

		legacy := &config.Settings{
			ActiveProfile: "remote-prof",
			Profiles: map[string]config.ProfileConfig{
				"local": {Runtime: "docker"},
			},
		}

		profiles := buildBrokerProfiles(legacy)
		require.Len(t, profiles, 1)
		assert.Equal(t, "default", profiles[0].Name)
		assert.Equal(t, "kubernetes", profiles[0].Type)
	})

	t.Run("settings active profile override wins over mappingVS active profile", func(t *testing.T) {
		// Mirrors SCION_ACTIVE_PROFILE=gke overriding a file whose active_profile is docker-local.
		vs := runtimeTypeSettings()
		vs.ActiveProfile = "docker-local"
		stubBrokerMappingSettings(t, vs, nil)

		legacy := runtimeTypeLegacySettings("gke", "docker-local")
		legacy.ActiveProfile = "gke"

		profiles := buildBrokerProfiles(legacy)
		require.Len(t, profiles, 1)
		assert.Equal(t, "gke", profiles[0].Name)
		assert.Equal(t, "kubernetes", profiles[0].Type)
	})

	t.Run("all profiles filtered falls back to default profile", func(t *testing.T) {
		vs := &config.VersionedSettings{
			ActiveProfile: "cloudrun",
			Profiles: map[string]config.V1ProfileConfig{
				"cloudrun": {Runtime: "cloudrun"},
				"local":    {Runtime: "docker"},
			},
			Runtimes: map[string]config.V1RuntimeConfig{
				"cloudrun": {},
				"docker":   {},
			},
		}
		stubBrokerMappingSettings(t, vs, nil)

		legacy := &config.Settings{
			Profiles: map[string]config.ProfileConfig{
				"local": {Runtime: "docker"},
			},
		}

		profiles := buildBrokerProfiles(legacy)
		require.Len(t, profiles, 1)
		assert.Equal(t, "default", profiles[0].Name)
		assert.Equal(t, "cloudrun", profiles[0].Type)
		assert.True(t, profiles[0].Available)
	})
}

// On a Cloud Run host with default embedded settings (no settings.yaml,
// active_profile: local -> docker), runtime.GetRuntime applies the Cloud Run
// env override (K_SERVICE -> cloudrun, CLOUD_RUN_INSTANCE -> cloudrun-instances
// or cloudrun-sandbox). buildBrokerProfiles must match /info and drop local
// whenever the effective runtime is non-local, and keep local when neither env
// var is set (ptone/scion#7312).
func TestBuildBrokerProfiles_CloudRunEnvOverrideWithDefaultSettings(t *testing.T) {
	cases := []struct {
		name             string
		kService         string
		cloudRunInstance string
		wantLocalKept    bool
	}{
		{
			name:          "K_SERVICE set drops local and keeps remote",
			kService:      "my-broker",
			wantLocalKept: false,
		},
		{
			name:             "CLOUD_RUN_INSTANCE set drops local and keeps remote",
			cloudRunInstance: "my-instance",
			wantLocalKept:    false,
		},
		{
			name:          "neither Cloud Run env var set keeps local",
			wantLocalKept: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, globalDir := brokerTestHome(t)
			t.Setenv("SCION_ACTIVE_PROFILE", "")
			t.Setenv("K_SERVICE", tc.kService)
			t.Setenv("CLOUD_RUN_INSTANCE", tc.cloudRunInstance)

			settings, err := config.LoadSettings(globalDir)
			require.NoError(t, err)

			actualRT := runtime.GetRuntime(globalDir, "").Name()
			assert.Equal(t, tc.wantLocalKept, isLocalOnlyRuntime(actualRT),
				"expected runtime.GetRuntime(%q) = %q local-only=%v", globalDir, actualRT, tc.wantLocalKept)

			profiles := buildBrokerProfiles(settings)
			byName := map[string]string{}
			for _, p := range profiles {
				byName[p.Name] = p.Type
			}

			assert.Equal(t, "kubernetes", byName["remote"], "remote/kubernetes profile must always be kept")
			if tc.wantLocalKept {
				assert.Contains(t, byName, "local", "local profile must be kept when actual runtime %q is local-only", actualRT)
			} else {
				assert.NotContains(t, byName, "local", "local profile must be dropped when actual runtime %q is non-local", actualRT)
			}
		})
	}
}

func TestBuildStoreBrokerProfiles_RegistersResolvedRuntimeType(t *testing.T) {
	profiles := buildStoreBrokerProfiles(runtimeTypeLegacySettings(), runtimeTypeSettings(), "docker", nil)

	for name, want := range map[string]string{
		"gke":          "kubernetes",
		"docker-k8s":   "kubernetes",
		"docker-local": "docker",
		"plain-k8s":    "kubernetes",
		"drifted":      "k8s-old",
		"unknown":      "podman",
	} {
		assert.Equal(t, want, storeProfileByName(t, profiles, name).Type, "profile %q", name)
	}
}

// With no settings to resolve from (nil: the caller could not load them),
// profiles register their runtime key as Type, as before.
func TestBuildStoreBrokerProfiles_NilSettingsKeepRuntimeKey(t *testing.T) {
	profiles := buildStoreBrokerProfiles(runtimeTypeLegacySettings("gke", "docker-k8s"), nil, "docker", nil)

	assert.Equal(t, "gke", storeProfileByName(t, profiles, "gke").Type)
	assert.Equal(t, "docker", storeProfileByName(t, profiles, "docker-k8s").Type)
}

// The embedded broker's local-only filter uses the resolved type: on a
// non-local default runtime, a docker-typed entry under a custom key is
// filtered out, and a kubernetes-typed entry under a custom key is kept.
func TestBuildStoreBrokerProfiles_LocalOnlyFilterUsesResolvedType(t *testing.T) {
	profiles := buildStoreBrokerProfiles(runtimeTypeLegacySettings("gke", "docker-local", "docker-k8s"), runtimeTypeSettings(), "kubernetes", nil)

	names := map[string]bool{}
	for _, p := range profiles {
		names[p.Name] = true
	}
	assert.True(t, names["gke"], "key gke / type kubernetes must be kept on a kubernetes default runtime")
	assert.True(t, names["docker-k8s"], "key docker / type kubernetes must be kept on a kubernetes default runtime")
	assert.False(t, names["docker-local"], "key docker-local / type docker is local-only and must be filtered out")
}

// attachForType answers for a profile whose resolved type is the default
// runtime's, whatever its key.
func TestBuildStoreBrokerProfiles_AttachUsesResolvedType(t *testing.T) {
	k8sRT := &runtime.MockRuntime{NameFunc: func() string { return "kubernetes" }}
	profiles := buildStoreBrokerProfiles(runtimeTypeLegacySettings("gke"), runtimeTypeSettings(), "kubernetes", k8sRT)
	gke := storeProfileByName(t, profiles, "gke")
	require.NotNil(t, gke.Attach, "key gke / type kubernetes must get the kubernetes default runtime's attach answer")
	assert.Equal(t, runtime.HasAttachSupport(k8sRT), *gke.Attach)

	dockerRT := &runtime.MockRuntime{NameFunc: func() string { return "docker" }}
	profiles = buildStoreBrokerProfiles(runtimeTypeLegacySettings("docker-local"), runtimeTypeSettings(), "docker", dockerRT)
	local := storeProfileByName(t, profiles, "docker-local")
	require.NotNil(t, local.Attach, "key docker-local / type docker must get the docker default runtime's attach answer")
	assert.Equal(t, runtime.HasAttachSupport(dockerRT), *local.Attach)
}

// A profile with no runtime in the settings it is built from keeps the
// default (docker at join, the default runtime type when embedded), even
// when the versioned settings point that profile at a typed entry.
func TestBrokerProfiles_EmptyRuntimeKeepsDefault(t *testing.T) {
	vs := &config.VersionedSettings{
		Profiles: map[string]config.V1ProfileConfig{"bare": {Runtime: "gke"}},
		Runtimes: map[string]config.V1RuntimeConfig{"gke": {Type: "kubernetes"}},
	}
	legacy := &config.Settings{Profiles: map[string]config.ProfileConfig{"bare": {}}}

	stubBrokerMappingSettings(t, vs, nil)
	assert.Equal(t, "docker", profileByName(t, buildBrokerProfiles(legacy), "bare").Type, "join")

	assert.Equal(t, "podman", storeProfileByName(t, buildStoreBrokerProfiles(legacy, vs, "podman", nil), "bare").Type, "embedded")
}
