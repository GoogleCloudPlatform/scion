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

package opsettings_test

import (
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/knadh/koanf/providers/confmap"
	"github.com/knadh/koanf/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLayer1ServerEnv_AllRegistryEntries(t *testing.T) {
	layer1Count := 0
	layer0Count := 0
	for _, e := range config.ServerEnvEntries() {
		names := append([]string{e.Canonical}, e.Aliases...)
		if opsettings.IsLayer1Key(e.Path) {
			layer1Count++
			for _, name := range names {
				vs := config.Layer1ServerEnv([]string{name + "=1"}, opsettings.IsLayer1Key, opsettings.IsSeedableKey)
				require.Len(t, vs, 1, "expected Layer-1 violation for %s (%s)", name, e.Path)
				assert.Equal(t, name, vs[0].Name)
				assert.Equal(t, e.Path, vs[0].Path)
				if opsettings.IsSeedableKey(e.Path) {
					assert.NotEmpty(t, vs[0].SeedName, "seedable Layer-1 key %s (%s) must have SeedName", name, e.Path)
				} else {
					assert.Empty(t, vs[0].SeedName, "non-seedable Layer-1 key %s (%s) must not have SeedName", name, e.Path)
				}
			}
		} else {
			layer0Count++
			for _, name := range names {
				vs := config.Layer1ServerEnv([]string{name + "=1"}, opsettings.IsLayer1Key, opsettings.IsSeedableKey)
				assert.Empty(t, vs, "Layer-0 env var %s (%s) must not be flagged as Layer-1", name, e.Path)
			}
		}
	}
	assert.Greater(t, layer1Count, 20, "expected many Layer-1 entries")
	assert.Greater(t, layer0Count, 20, "expected many Layer-0 entries")
}

func TestLayer1ServerEnv_ResidueInertDirectAndSeedExcluded(t *testing.T) {
	cases := []struct {
		env      string
		wantPath string
		wantSeed string
	}{
		{"SCION_SERVER_PROFILES_FOO_IMAGE=img", "profiles.foo.image", "SCION_SEED_PROFILES_FOO_IMAGE"},
		{"SCION_SERVER_RUNTIMES_DOCKER_TYPE=docker", "runtimes.docker.type", "SCION_SEED_RUNTIMES_DOCKER_TYPE"},
		{"SCION_SERVER_HARNESSCONFIGS_CLAUDE_IMAGE=img", "harness_configs.claude.image", "SCION_SEED_HARNESSCONFIGS_CLAUDE_IMAGE"},
		{"SCION_SERVER_HUB_PUBLICURL=https://a.test", config.PublicURLKey, "SCION_SEED_SERVER_HUB_ENDPOINT"},
		{"SCION_SERVER_HUB_PUBLIC_URL=https://a.test", config.PublicURLKey, "SCION_SEED_SERVER_HUB_ENDPOINT"},
		{"SCION_SERVER_HUB_HUBNAME=myhub", "server.hub.hub_name", "SCION_SEED_SERVER_HUB_HUBNAME"},
		{"SCION_SERVER_ADMIN_MODE=true", "maintenance", ""},
		{"SCION_SERVER_MAINTENANCE_MESSAGE=down", "maintenance", ""},
		{"SCION_SERVER_TELEMETRY_ENFORCED=true", "telemetry.enforced", ""},
		{"SCION_SERVER_TELEMETRY_TRAJECTORY_ALLOW_PROJECT_OPT_OUT=true", "telemetry.trajectory.allow_project_opt_out", ""},
		{"SCION_SERVER_TELEMETRY_ANALYTICS_EXPORT_BATCH_SIZE=10", "telemetry.analytics_export.batch_size", ""},
	}
	for _, tc := range cases {
		vs := config.Layer1ServerEnv([]string{tc.env}, opsettings.IsLayer1Key, opsettings.IsSeedableKey)
		require.Len(t, vs, 1, "env=%s", tc.env)
		assert.Equal(t, tc.wantPath, vs[0].Path, "env=%s", tc.env)
		assert.Equal(t, tc.wantSeed, vs[0].SeedName, "env=%s", tc.env)
	}
}

func TestIsSeedableKey(t *testing.T) {
	// Seedable Layer-1 keys.
	assert.True(t, opsettings.IsSeedableKey("server.hub.admin_emails"))
	assert.True(t, opsettings.IsSeedableKey("telemetry.enabled"))
	assert.True(t, opsettings.IsSeedableKey("profiles.foo.image"))

	// Seed-excluded telemetry keys.
	for _, k := range []string{
		"telemetry.enforced",
		"telemetry.trajectory",
		"telemetry.trajectory.allow_project_opt_out",
		"telemetry.analytics_export",
		"telemetry.analytics_export.tick_interval",
		"telemetry.analytics_export.batch_size",
		"telemetry.analytics_export.lag_window",
	} {
		assert.True(t, opsettings.IsLayer1Key(k), "%s must be Layer-1", k)
		assert.False(t, opsettings.IsSeedableKey(k), "%s must not be seedable", k)
	}

	// KoanfPaths: nil (DB-only) sections are not seedable.
	for _, sec := range opsettings.Registry {
		if len(sec.KoanfPaths) == 0 {
			assert.False(t, opsettings.IsSeedableKey(sec.Name), "DB-only section %s must not be seedable", sec.Name)
		}
	}

	// Layer-0 and unknown keys are not seedable.
	assert.False(t, opsettings.IsSeedableKey("server.hub.port"))
	assert.False(t, opsettings.IsSeedableKey("server.unknown.key"))
}

func TestNoDoubleReportingForLayer1ServerEnv(t *testing.T) {
	environ := []string{
		"SCION_SERVER_HUB_ADMINEMAILS=a@example.com",
		"SCION_SERVER_HUB_ADMIN_EMAILS=a@example.com",
		"SCION_SERVER_HUB_PUBLICURL=https://pub.example.com",
		"SCION_SERVER_ADMIN_MODE=true",
		"SCION_SERVER_PROFILES_FOO_IMAGE=img",
		"SCION_SERVER_TELEMETRY_ENFORCED=true",
		// Layer-0 alias should still be reported by FindServerEnvAliases.
		"SCION_SERVER_BROKER_PORT=9800",
		// Seed alias should still be reported by FindServerEnvAliases.
		"SCION_SEED_SERVER_HUB_ADMIN_EMAILS=a@example.com",
	}

	unmatched := config.FindUnmatchedSettingsEnv(environ, opsettings.IsLayer1Key)
	assert.Empty(t, unmatched, "Layer-1 SCION_SERVER_* vars must not be double-reported by FindUnmatchedSettingsEnv")

	aliases := config.FindServerEnvAliases(environ, opsettings.IsLayer1Key)
	var aliasNames []string
	for _, a := range aliases {
		aliasNames = append(aliasNames, a.Name)
	}
	assert.Equal(t, []string{
		"SCION_SEED_SERVER_HUB_ADMIN_EMAILS",
		"SCION_SERVER_BROKER_PORT",
	}, aliasNames)
}

func TestDetectLayer0EnvOverrides_ExcludesLayer1(t *testing.T) {
	k := koanf.New(".")
	require.NoError(t, k.Load(confmap.Provider(map[string]any{
		"server.hub.port":         8080,
		"server.hub.admin_emails": []string{"a@example.com"},
		"telemetry.enabled":       true,
		"telemetry.enforced":      true,
		"server.unknown.foo":      "1",
	}, "."), nil))

	got := opsettings.DetectLayer0EnvOverrides(k)
	assert.Equal(t, []string{"server.hub.port"}, got)
}

func TestSeedExcludedAndTopLevelLayer1DroppedFromEnvLoaders(t *testing.T) {
	t.Setenv("SCION_SERVER_HUB_PORT", "9123")
	t.Setenv("SCION_SERVER_TELEMETRY_ANALYTICS_EXPORT", "true")
	t.Setenv("SCION_SERVER_TELEMETRY_ANALYTICS_EXPORT_BATCH_SIZE", "10")
	t.Setenv("SCION_SERVER_TELEMETRY_ANALYTICSEXPORT_BATCHSIZE", "20")
	t.Setenv("SCION_SERVER_TELEMETRY_ENFORCED", "true")
	t.Setenv("SCION_SERVER_DEFAULTMODEL", "foo")
	t.Setenv("SCION_SERVER_UNKNOWN_FOO", "1")

	envK := config.LoadEnvKoanf()
	assert.Equal(t, int64(9123), envK.Get("server.hub.port"))
	for _, k := range envK.Keys() {
		assert.NotContains(t, k, "analytics", "seed-excluded telemetry.analytics_export must not leak into LoadEnvKoanf")
		assert.NotContains(t, k, "enforced", "seed-excluded telemetry.enforced must not leak into LoadEnvKoanf")
		assert.NotContains(t, k, "default_model", "Layer-1 default_model must not leak into LoadEnvKoanf")
	}

	// DetectLayer0EnvOverrides uses a positive Layer-0 allowlist, so both
	// Layer-1 vars and unrecognized vars like SCION_SERVER_UNKNOWN_FOO are excluded.
	assert.Equal(t, []string{"server.hub.port"}, opsettings.DetectLayer0EnvOverrides(envK))

	gc, err := config.LoadGlobalConfig(t.TempDir())
	require.NoError(t, err)
	assert.Equal(t, 9123, gc.Hub.Port)
	assert.Nil(t, gc.TelemetryConfig)
}
