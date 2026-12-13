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

const hubGCPAmbientIdentityTrueYAML = `schema_version: "1"
server:
  hub:
    gcp_ambient_identity: true
`

const hubGCPAmbientIdentityFalseYAML = `schema_version: "1"
server:
  hub:
    gcp_ambient_identity: false
`

func TestHubGCPAmbientIdentity_V1YAMLRoundTrip(t *testing.T) {
	for _, want := range []bool{true, false} {
		raw := "hub:\n  gcp_ambient_identity: false\n"
		if want {
			raw = "hub:\n  gcp_ambient_identity: true\n"
		}
		var v1 V1ServerConfig
		require.NoError(t, yaml.Unmarshal([]byte(raw), &v1))
		require.NotNil(t, v1.Hub)
		require.NotNil(t, v1.Hub.GCPAmbientIdentity)
		assert.Equal(t, want, *v1.Hub.GCPAmbientIdentity)

		gc := ConvertV1ServerToGlobalConfig(&v1)
		require.NotNil(t, gc.Hub.GCPAmbientIdentity)
		assert.Equal(t, want, *gc.Hub.GCPAmbientIdentity)

		back := ConvertGlobalToV1ServerConfig(gc)
		require.NotNil(t, back.Hub)
		require.NotNil(t, back.Hub.GCPAmbientIdentity)
		assert.Equal(t, want, *back.Hub.GCPAmbientIdentity)

		out, err := yaml.Marshal(back)
		require.NoError(t, err)
		if want {
			assert.Contains(t, string(out), "gcp_ambient_identity: true")
		} else {
			assert.Contains(t, string(out), "gcp_ambient_identity: false")
		}
	}
}

func TestHubGCPAmbientIdentity_UnsetStaysNil(t *testing.T) {
	gc := ConvertV1ServerToGlobalConfig(&V1ServerConfig{Hub: &V1ServerHubConfig{Port: 9000}})
	assert.Nil(t, gc.Hub.GCPAmbientIdentity)
	out, err := yaml.Marshal(ConvertGlobalToV1ServerConfig(gc))
	require.NoError(t, err)
	assert.NotContains(t, string(out), "gcp_ambient_identity")
}

func writeHubGCPAmbientIdentityHome(t *testing.T, content string) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	globalDir := filepath.Join(home, ".scion")
	require.NoError(t, os.MkdirAll(globalDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(globalDir, "settings.yaml"), []byte(content), 0o644))
	return globalDir
}

func TestHubGCPAmbientIdentity_LoadGlobalConfigFromSettingsYAML(t *testing.T) {
	t.Run("true", func(t *testing.T) {
		globalDir := writeHubGCPAmbientIdentityHome(t, hubGCPAmbientIdentityTrueYAML)
		t.Setenv("SCION_SERVER_HUB_GCPAMBIENTIDENTITY", "")
		gc, err := LoadGlobalConfig(globalDir)
		require.NoError(t, err)
		require.NotNil(t, gc.Hub.GCPAmbientIdentity)
		assert.True(t, *gc.Hub.GCPAmbientIdentity)
	})

	t.Run("false", func(t *testing.T) {
		globalDir := writeHubGCPAmbientIdentityHome(t, hubGCPAmbientIdentityFalseYAML)
		t.Setenv("SCION_SERVER_HUB_GCPAMBIENTIDENTITY", "")
		gc, err := LoadGlobalConfig(globalDir)
		require.NoError(t, err)
		require.NotNil(t, gc.Hub.GCPAmbientIdentity)
		assert.False(t, *gc.Hub.GCPAmbientIdentity)
	})
}

func TestHubGCPAmbientIdentity_EnvWinsOverSettingsYAML(t *testing.T) {
	t.Run("canonical false overrides file true", func(t *testing.T) {
		globalDir := writeHubGCPAmbientIdentityHome(t, hubGCPAmbientIdentityTrueYAML)
		t.Setenv("SCION_SERVER_HUB_GCPAMBIENTIDENTITY", "false")
		gc, err := LoadGlobalConfig(globalDir)
		require.NoError(t, err)
		require.NotNil(t, gc.Hub.GCPAmbientIdentity)
		assert.False(t, *gc.Hub.GCPAmbientIdentity)
	})

	t.Run("canonical true overrides file false", func(t *testing.T) {
		globalDir := writeHubGCPAmbientIdentityHome(t, hubGCPAmbientIdentityFalseYAML)
		t.Setenv("SCION_SERVER_HUB_GCPAMBIENTIDENTITY", "true")
		gc, err := LoadGlobalConfig(globalDir)
		require.NoError(t, err)
		require.NotNil(t, gc.Hub.GCPAmbientIdentity)
		assert.True(t, *gc.Hub.GCPAmbientIdentity)
	})

	t.Run("underscored alias works", func(t *testing.T) {
		globalDir := writeHubGCPAmbientIdentityHome(t, hubGCPAmbientIdentityFalseYAML)
		t.Setenv("SCION_SERVER_HUB_GCP_AMBIENT_IDENTITY", "true")
		gc, err := LoadGlobalConfig(globalDir)
		require.NoError(t, err)
		require.NotNil(t, gc.Hub.GCPAmbientIdentity)
		assert.True(t, *gc.Hub.GCPAmbientIdentity)
	})
}

func TestHubGCPAmbientIdentity_VersionedSettingsHoldsKey(t *testing.T) {
	globalDir := writeHubGCPAmbientIdentityHome(t, hubGCPAmbientIdentityTrueYAML)
	t.Setenv("SCION_SERVER_HUB_GCPAMBIENTIDENTITY", "")

	vs, err := LoadVersionedSettings(globalDir)
	require.NoError(t, err)
	require.NotNil(t, vs.Server)
	require.NotNil(t, vs.Server.Hub)
	require.NotNil(t, vs.Server.Hub.GCPAmbientIdentity)
	assert.True(t, *vs.Server.Hub.GCPAmbientIdentity)
}

func TestHubGCPAmbientIdentity_EnvTableEntryFromSchema(t *testing.T) {
	path, alias, ok := KeyForServerEnv("SCION_SERVER_HUB_GCPAMBIENTIDENTITY")
	require.True(t, ok)
	assert.False(t, alias)
	assert.Equal(t, HubGCPAmbientIdentityKey, path)

	for _, e := range ServerEnvEntries() {
		if e.Path == HubGCPAmbientIdentityKey {
			assert.Equal(t, "hub.gcpAmbientIdentity", e.GlobalConfig)
			assert.Equal(t, "boolean", e.Type)
			return
		}
	}
	t.Fatalf("no env table entry for %s", HubGCPAmbientIdentityKey)
}

func TestHubGCPAmbientIdentity_SchemaAcceptsBoolAndRejectsNonBool(t *testing.T) {
	errs, err := ValidateSettings([]byte(hubGCPAmbientIdentityTrueYAML), "1")
	require.NoError(t, err)
	assert.Empty(t, errs, "server.hub.gcp_ambient_identity: true must validate")

	errs, err = ValidateSettings([]byte(hubGCPAmbientIdentityFalseYAML), "1")
	require.NoError(t, err)
	assert.Empty(t, errs, "server.hub.gcp_ambient_identity: false must validate")

	errs, err = ValidateSettings([]byte("schema_version: \"1\"\nserver:\n  hub:\n    gcp_ambient_identity: \"yes\"\n"), "1")
	require.NoError(t, err)
	assert.NotEmpty(t, errs, "a non-boolean server.hub.gcp_ambient_identity must not validate")
}
