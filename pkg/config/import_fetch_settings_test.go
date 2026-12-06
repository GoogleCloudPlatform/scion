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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// TestImportFetchMaxConcurrent_RoundTripAndEnv checks
// server.hub.import_fetch_max_concurrent (ptone/scion#8787): YAML decode,
// V1 <-> GlobalConfig round-trip, zero/negative ignored (meaning hub default),
// and SCION_SERVER_HUB_IMPORTFETCHMAXCONCURRENT env override.
func TestImportFetchMaxConcurrent_RoundTripAndEnv(t *testing.T) {
	var v1 V1ServerConfig
	require.NoError(t, yaml.Unmarshal([]byte("hub:\n  import_fetch_max_concurrent: 6\n"), &v1))
	require.NotNil(t, v1.Hub)
	require.NotNil(t, v1.Hub.ImportFetchMaxConcurrent)
	assert.Equal(t, 6, *v1.Hub.ImportFetchMaxConcurrent)

	gc := ConvertV1ServerToGlobalConfig(&v1)
	assert.Equal(t, 6, gc.Hub.ImportFetchMaxConcurrent)

	back := ConvertGlobalToV1ServerConfig(gc)
	require.NotNil(t, back.Hub)
	require.NotNil(t, back.Hub.ImportFetchMaxConcurrent)
	assert.Equal(t, 6, *back.Hub.ImportFetchMaxConcurrent)

	empty := ConvertGlobalToV1ServerConfig(&GlobalConfig{})
	assert.Nil(t, empty.Hub.ImportFetchMaxConcurrent, "unset limit is omitted")

	zero := 0
	neg := -2
	assert.Zero(t, ConvertV1ServerToGlobalConfig(&V1ServerConfig{
		Hub: &V1ServerHubConfig{ImportFetchMaxConcurrent: &zero},
	}).Hub.ImportFetchMaxConcurrent, "zero means the hub default")
	assert.Zero(t, ConvertV1ServerToGlobalConfig(&V1ServerConfig{
		Hub: &V1ServerHubConfig{ImportFetchMaxConcurrent: &neg},
	}).Hub.ImportFetchMaxConcurrent, "negative means the hub default")

	t.Setenv("HOME", t.TempDir())
	t.Setenv("SCION_SERVER_HUB_IMPORTFETCHMAXCONCURRENT", "7")
	cfg, err := LoadGlobalConfig("")
	require.NoError(t, err)
	assert.Equal(t, 7, cfg.Hub.ImportFetchMaxConcurrent)

	t.Run("schema enforces 0..64 bounds", func(t *testing.T) {
		for _, valid := range []string{"0", "1", "4", "64"} {
			yamlDoc := "schema_version: \"1\"\nserver:\n  hub:\n    import_fetch_max_concurrent: " + valid + "\n"
			errs, err := ValidateSettings([]byte(yamlDoc), "1")
			require.NoError(t, err)
			assert.Empty(t, errs, "value %s should be valid", valid)
		}
		for _, invalid := range []string{"-1", "65", "1000000000"} {
			yamlDoc := "schema_version: \"1\"\nserver:\n  hub:\n    import_fetch_max_concurrent: " + invalid + "\n"
			errs, err := ValidateSettings([]byte(yamlDoc), "1")
			require.NoError(t, err)
			assert.NotEmpty(t, errs, "value %s should fail schema validation", invalid)
		}
	})
}
