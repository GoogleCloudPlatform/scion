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

func TestV1PluginEntry_EnvAllowlistSchemaAndLoad(t *testing.T) {
	t.Run("valid env_allowlist passes schema and loads", func(t *testing.T) {
		yamlData := []byte(`schema_version: "1"
server:
  plugins:
    broker:
      telegram:
        env_allowlist:
          - HTTPS_PROXY
          - NO_PROXY
          - SCION_TELEGRAM_V1
`)
		errs, err := ValidateSettings(yamlData, "1")
		require.NoError(t, err)
		assert.Empty(t, errs, "valid env_allowlist should pass schema validation")

		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "settings.yaml"), yamlData, 0o600))
		vs, err := LoadSingleFileVersioned(dir)
		require.NoError(t, err)
		require.NotNil(t, vs.Server)
		require.NotNil(t, vs.Server.Plugins)
		assert.Equal(t, []string{"HTTPS_PROXY", "NO_PROXY", "SCION_TELEGRAM_V1"}, vs.Server.Plugins.Broker["telegram"].EnvAllowlist)
	})

	t.Run("omitted env_allowlist defaults to empty", func(t *testing.T) {
		yamlData := []byte(`schema_version: "1"
server:
  plugins:
    broker:
      telegram:
        path: /usr/local/bin/scion-plugin-telegram
`)
		errs, err := ValidateSettings(yamlData, "1")
		require.NoError(t, err)
		assert.Empty(t, errs)

		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "settings.yaml"), yamlData, 0o600))
		vs, err := LoadSingleFileVersioned(dir)
		require.NoError(t, err)
		assert.Empty(t, vs.Server.Plugins.Broker["telegram"].EnvAllowlist)
	})

	for _, tc := range []struct {
		name  string
		entry string
	}{
		{name: "key equals value", entry: `"BOT_TOKEN=secret"`},
		{name: "starts with digit", entry: `"1BAD"`},
		{name: "empty string", entry: `""`},
		{name: "contains space", entry: `"BAD NAME"`},
		{name: "contains hyphen", entry: `"BAD-NAME"`},
	} {
		t.Run("invalid entry rejected by schema: "+tc.name, func(t *testing.T) {
			yamlData := []byte(`schema_version: "1"
server:
  plugins:
    broker:
      telegram:
        env_allowlist:
          - ` + tc.entry + "\n")
			errs, err := ValidateSettings(yamlData, "1")
			require.NoError(t, err)
			require.NotEmpty(t, errs, "malformed env_allowlist entry %s must be rejected by schema", tc.entry)
		})
	}
}
