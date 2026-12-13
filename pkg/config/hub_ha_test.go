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
	"gopkg.in/yaml.v3"
)

const hubHASettingsYAML = `schema_version: "1"
server:
  hub:
    ha: true
`

func TestHubHA_V1YAMLRoundTrip(t *testing.T) {
	var v1 V1ServerConfig
	require.NoError(t, yaml.Unmarshal([]byte("hub:\n  ha: true\n"), &v1))
	require.NotNil(t, v1.Hub)
	assert.True(t, v1.Hub.HA)

	gc := ConvertV1ServerToGlobalConfig(&v1)
	assert.True(t, gc.Hub.HA)

	back := ConvertGlobalToV1ServerConfig(gc)
	require.NotNil(t, back.Hub)
	assert.True(t, back.Hub.HA)

	out, err := yaml.Marshal(back)
	require.NoError(t, err)
	assert.Contains(t, string(out), "ha: true")
}

func TestHubHA_UnsetDefaultsFalse(t *testing.T) {
	gc := ConvertV1ServerToGlobalConfig(&V1ServerConfig{Hub: &V1ServerHubConfig{Port: 9000}})
	assert.False(t, gc.Hub.HA)
	out, err := yaml.Marshal(ConvertGlobalToV1ServerConfig(gc))
	require.NoError(t, err)
	assert.NotContains(t, string(out), "ha:")
}

func writeHubHAHome(t *testing.T, settingsYAML string) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	globalDir := filepath.Join(home, ".scion")
	require.NoError(t, os.MkdirAll(globalDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(globalDir, "settings.yaml"), []byte(settingsYAML), 0o644))
	return globalDir
}

func TestHubHA_LoadGlobalConfigFromSettingsYAML(t *testing.T) {
	globalDir := writeHubHAHome(t, hubHASettingsYAML)
	t.Setenv("SCION_SERVER_HUB_HA", "")

	gc, err := LoadGlobalConfig(globalDir)
	require.NoError(t, err)
	assert.True(t, gc.Hub.HA)
}

func TestHubHA_EnvWinsOverSettingsYAML(t *testing.T) {
	t.Run("env true over file false", func(t *testing.T) {
		globalDir := writeHubHAHome(t, "schema_version: \"1\"\nserver:\n  hub:\n    ha: false\n")
		t.Setenv("SCION_SERVER_HUB_HA", "true")

		gc, err := LoadGlobalConfig(globalDir)
		require.NoError(t, err)
		assert.True(t, gc.Hub.HA)
	})

	t.Run("env false over file true", func(t *testing.T) {
		globalDir := writeHubHAHome(t, hubHASettingsYAML)
		t.Setenv("SCION_SERVER_HUB_HA", "false")

		gc, err := LoadGlobalConfig(globalDir)
		require.NoError(t, err)
		assert.False(t, gc.Hub.HA)
	})
}

func TestHubHA_VersionedSettingsHoldsKey(t *testing.T) {
	globalDir := writeHubHAHome(t, hubHASettingsYAML)
	t.Setenv("SCION_SERVER_HUB_HA", "")

	vs, err := LoadVersionedSettings(globalDir)
	require.NoError(t, err)
	require.NotNil(t, vs.Server)
	require.NotNil(t, vs.Server.Hub)
	assert.True(t, vs.Server.Hub.HA)
}

func TestHubHA_EnvTableEntryFromSchema(t *testing.T) {
	path, alias, ok := KeyForServerEnv("SCION_SERVER_HUB_HA")
	require.True(t, ok)
	assert.False(t, alias)
	assert.Equal(t, HubHAKey, path)
	for _, e := range ServerEnvEntries() {
		if e.Path == HubHAKey {
			assert.Equal(t, "hub.ha", e.GlobalConfig)
			assert.Equal(t, "boolean", e.Type)
			return
		}
	}
	t.Fatalf("no env table entry for %s", HubHAKey)
}

func TestHubHA_SchemaAcceptsBoolAndRejectsNonBool(t *testing.T) {
	errs, err := ValidateSettings([]byte(hubHASettingsYAML), "1")
	require.NoError(t, err)
	assert.Empty(t, errs, "server.hub.ha boolean must validate")

	errs, err = ValidateSettings([]byte("schema_version: \"1\"\nserver:\n  hub:\n    ha: \"yes\"\n"), "1")
	require.NoError(t, err)
	assert.NotEmpty(t, errs, "non-boolean server.hub.ha must not validate")
}
