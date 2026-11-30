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

func TestV1PluginEntry_SurfaceSchemaAndLoad(t *testing.T) {
	t.Run("valid declared surface", func(t *testing.T) {
		yamlData := []byte(`schema_version: "1"
server:
  plugins:
    broker:
      slack-eu:
        surface: slack
        self_managed: true
        address: "localhost:9090"
`)
		errs, err := ValidateSettings(yamlData, "1")
		require.NoError(t, err)
		assert.Empty(t, errs, "valid surface should pass schema validation")

		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "settings.yaml"), yamlData, 0o600))
		vs, err := LoadSingleFileVersioned(dir)
		require.NoError(t, err)
		require.NotNil(t, vs.Server)
		require.NotNil(t, vs.Server.Plugins)
		assert.Equal(t, "slack", vs.Server.Plugins.Broker["slack-eu"].Surface)
	})

	t.Run("omitted surface defaults to empty", func(t *testing.T) {
		yamlData := []byte(`schema_version: "1"
server:
  plugins:
    broker:
      slack:
        self_managed: true
        address: "localhost:9090"
`)
		errs, err := ValidateSettings(yamlData, "1")
		require.NoError(t, err)
		assert.Empty(t, errs)

		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "settings.yaml"), yamlData, 0o600))
		vs, err := LoadSingleFileVersioned(dir)
		require.NoError(t, err)
		assert.Equal(t, "", vs.Server.Plugins.Broker["slack"].Surface)
	})

	t.Run("invalid surface rejected by schema", func(t *testing.T) {
		yamlData := []byte(`schema_version: "1"
server:
  plugins:
    broker:
      slack-eu:
        surface: carrier-pigeon
        self_managed: true
        address: "localhost:9090"
`)
		errs, err := ValidateSettings(yamlData, "1")
		require.NoError(t, err)
		require.NotEmpty(t, errs, "invalid surface must be rejected by settings schema")
	})
}
