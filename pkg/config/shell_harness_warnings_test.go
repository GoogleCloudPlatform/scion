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

package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestShellHarnessIgnoredWarnings(t *testing.T) {
	t.Run("harness_configs.shell warns", func(t *testing.T) {
		hcs := map[string]HarnessConfigEntry{
			ShellHarnessConfigName: {
				Image: "registry.example.com/scion-base:latest",
			},
		}
		got := ShellHarnessIgnoredWarnings(hcs, nil)
		require.Len(t, got, 1)
		assert.Contains(t, got[0], "harness_configs.shell")
		assert.Contains(t, got[0], "ignored")
	})

	t.Run("profile harness_overrides.shell warns", func(t *testing.T) {
		profiles := map[string]V1ProfileConfig{
			"dev": {
				Runtime: "docker",
				HarnessOverrides: map[string]V1HarnessOverride{
					ShellHarnessConfigName: {
						Image: "registry.example.com/scion-base:latest",
					},
				},
			},
		}
		got := ShellHarnessIgnoredWarnings(nil, profiles)
		require.Len(t, got, 1)
		assert.Contains(t, got[0], "profiles.dev.harness_overrides.shell")
		assert.Contains(t, got[0], "ignored")
	})

	t.Run("multiple entries are sorted deterministically", func(t *testing.T) {
		hcs := map[string]HarnessConfigEntry{
			ShellHarnessConfigName: {Image: "example.com/shell:1"},
			"claude":               {Harness: "claude", Image: "example.com/claude:1"},
		}
		profiles := map[string]V1ProfileConfig{
			"z-prod": {
				Runtime: "kubernetes",
				HarnessOverrides: map[string]V1HarnessOverride{
					ShellHarnessConfigName: {Image: "example.com/shell:2"},
				},
			},
			"a-dev": {
				Runtime: "docker",
				HarnessOverrides: map[string]V1HarnessOverride{
					ShellHarnessConfigName: {User: "root"},
					"claude":               {Image: "example.com/claude:2"},
				},
			},
		}
		got := ShellHarnessIgnoredWarnings(hcs, profiles)
		require.Len(t, got, 3)
		assert.Contains(t, got[0], "harness_configs.shell")
		assert.Contains(t, got[1], "profiles.a-dev.harness_overrides.shell")
		assert.Contains(t, got[2], "profiles.z-prod.harness_overrides.shell")
	})

	t.Run("silent when shell is unset", func(t *testing.T) {
		hcs := map[string]HarnessConfigEntry{
			"claude":  {Harness: "claude", Image: "example.com/claude:1"},
			"generic": {Harness: "generic", Args: []string{"echo"}},
		}
		profiles := map[string]V1ProfileConfig{
			"dev": {
				Runtime: "docker",
				HarnessOverrides: map[string]V1HarnessOverride{
					"claude": {Image: "example.com/claude:2"},
				},
			},
		}
		assert.Empty(t, ShellHarnessIgnoredWarnings(hcs, profiles))
		assert.Empty(t, ShellHarnessIgnoredWarnings(nil, nil))
	})
}

func TestSettingsWarnings_ShellHarness(t *testing.T) {
	t.Run("warns for harness_configs.shell", func(t *testing.T) {
		data := []byte(`schema_version: "1"
harness_configs:
  shell:
    image: registry.example.com/scion-base:latest
`)
		warnings := SettingsWarnings(data, "1")
		require.Len(t, warnings, 1)
		assert.Contains(t, warnings[0], "harness_configs.shell")
		assert.Contains(t, warnings[0], "ignored")
	})

	t.Run("warns for profile harness_overrides.shell", func(t *testing.T) {
		data := []byte(`schema_version: "1"
profiles:
  dev:
    runtime: docker
    harness_overrides:
      shell:
        image: registry.example.com/scion-base:latest
`)
		warnings := SettingsWarnings(data, "1")
		require.Len(t, warnings, 1)
		assert.Contains(t, warnings[0], "profiles.dev.harness_overrides.shell")
		assert.Contains(t, warnings[0], "ignored")
	})

	t.Run("silent when shell is unset", func(t *testing.T) {
		data := []byte(`schema_version: "1"
harness_configs:
  claude-custom:
    harness: claude
    image: example.com/claude:latest
profiles:
  dev:
    runtime: docker
    harness_overrides:
      claude-custom:
        image: example.com/claude:dev
`)
		assert.Empty(t, SettingsWarnings(data, "1"))
	})

	t.Run("args warning is unchanged alongside shell warning", func(t *testing.T) {
		data := []byte(`schema_version: "1"
harness_configs:
  claude-custom:
    harness: claude
    args: ["--verbose"]
  shell:
    image: registry.example.com/scion-base:latest
`)
		warnings := SettingsWarnings(data, "1")
		require.Len(t, warnings, 2)
		assert.Contains(t, warnings[0], "harness_configs.claude-custom.args")
		assert.Contains(t, warnings[1], "harness_configs.shell")
	})
}

func TestLoadEffectiveSettings_ShellHarnessWarning(t *testing.T) {
	run := func(t *testing.T, yamlContent string) (*VersionedSettings, []string) {
		t.Helper()
		tmpDir := t.TempDir()
		t.Setenv("HOME", tmpDir)
		projectDir := filepath.Join(tmpDir, "proj", ".scion")
		require.NoError(t, os.MkdirAll(projectDir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(projectDir, "settings.yaml"), []byte(yamlContent), 0o644))
		vs, warnings, err := LoadEffectiveSettings(projectDir)
		require.NoError(t, err)
		return vs, warnings
	}

	t.Run("harness_configs.shell warns and still has no effect", func(t *testing.T) {
		vs, warnings := run(t, `schema_version: "1"
harness_configs:
  shell:
    image: registry.example.com/scion-base:latest
    user: root
`)
		require.Len(t, warnings, 1)
		assert.Contains(t, warnings[0], "harness_configs.shell")
		assert.Contains(t, warnings[0], "ignored")

		_, err := vs.ResolveHarnessConfig("local", ShellHarnessConfigName)
		require.Error(t, err, "ResolveHarnessConfig must still ignore harness_configs.shell")
	})

	t.Run("profile harness_overrides.shell warns and still has no effect", func(t *testing.T) {
		vs, warnings := run(t, `schema_version: "1"
profiles:
  dev:
    runtime: docker
    harness_overrides:
      shell:
        image: registry.example.com/scion-base:latest
`)
		require.Len(t, warnings, 1)
		assert.Contains(t, warnings[0], "profiles.dev.harness_overrides.shell")
		assert.Contains(t, warnings[0], "ignored")

		assert.Empty(t, vs.ProfileHarnessOverrideImage("dev", ShellHarnessConfigName))
		_, ok, _ := vs.TierHarnessOverride("dev", ShellHarnessConfigName)
		assert.False(t, ok, "TierHarnessOverride must still ignore shell overrides")
	})

	t.Run("hub-provided settings overlay with shell warns on load", func(t *testing.T) {
		prev := GetGlobalSettingsOverlay()
		o := NewSettingsOverlay()
		o.Update(
			nil,
			map[string]V1ProfileConfig{
				"cluster": {
					Runtime: "kubernetes",
					HarnessOverrides: map[string]V1HarnessOverride{
						ShellHarnessConfigName: {Image: "registry.example.com/scion-base:overlay"},
					},
				},
			},
			map[string]HarnessConfigEntry{
				ShellHarnessConfigName: {Image: "registry.example.com/scion-base:overlay"},
			},
		)
		SetGlobalSettingsOverlay(o)
		t.Cleanup(func() { SetGlobalSettingsOverlay(prev) })

		vs, warnings := run(t, `schema_version: "1"
`)
		require.Len(t, warnings, 2)
		assert.Contains(t, warnings[0], "harness_configs.shell")
		assert.Contains(t, warnings[1], "profiles.cluster.harness_overrides.shell")

		_, err := vs.ResolveHarnessConfig("cluster", ShellHarnessConfigName)
		require.Error(t, err)
		assert.Empty(t, vs.ProfileHarnessOverrideImage("cluster", ShellHarnessConfigName))
	})

	t.Run("silent when shell is unset", func(t *testing.T) {
		_, warnings := run(t, `schema_version: "1"
harness_configs:
  my-claude:
    harness: claude
    image: example.com/claude:latest
profiles:
  dev:
    runtime: docker
    harness_overrides:
      my-claude:
        image: example.com/claude:dev
`)
		assert.Empty(t, warnings)
	})
}
