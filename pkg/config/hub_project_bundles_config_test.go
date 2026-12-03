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
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHubProjectBundlesConfig_DefaultsAndValidate(t *testing.T) {
	var c HubProjectBundlesConfig
	assert.True(t, c.IsZero())
	assert.NoError(t, c.Validate())

	dHosted, err := c.EffectiveImportTimeout(false)
	require.NoError(t, err)
	assert.Equal(t, DefaultProjectBundleImportTimeoutHosted, dHosted)

	dWS, err := c.EffectiveImportTimeout(true)
	require.NoError(t, err)
	assert.Equal(t, DefaultProjectBundleImportTimeoutWorkstation, dWS)

	okCfg := HubProjectBundlesConfig{
		MaxCompressedBytes: 64 << 20,
		MaxFiles:           5000,
		ImportTimeout:      "3m",
	}
	assert.False(t, okCfg.IsZero())
	assert.NoError(t, okCfg.Validate())
	d, err := okCfg.EffectiveImportTimeout(false)
	require.NoError(t, err)
	assert.Equal(t, 3*time.Minute, d)

	for _, bad := range []HubProjectBundlesConfig{
		{MaxCompressedBytes: -1},
		{MaxUnpackedBytes: -1},
		{MaxFiles: -1},
		{MaxTemplates: -1},
		{MaxEnvVars: -1},
		{ImportTimeout: "not-a-duration"},
		{ImportTimeout: "0s"},
		{ImportTimeout: "-1m"},
		{ImportTimeout: "45m"},
	} {
		assert.Error(t, bad.Validate(), "%+v", bad)
	}
}

func TestHubProjectBundlesConfig_V1RoundTrip(t *testing.T) {
	v1 := &V1ServerConfig{
		Hub: &V1ServerHubConfig{
			ProjectBundles: &V1ServerHubProjectBundlesConfig{
				MaxCompressedBytes:        64 << 20,
				MaxUnpackedBytes:          256 << 20,
				MaxFiles:                  4000,
				MaxPathBytes:              2048,
				MaxManifestBytes:          2 << 20,
				MaxYAMLNodes:              60000,
				MaxYAMLDepth:              40,
				MaxTemplateFileBytes:      2 << 20,
				MaxHarnessConfigFileBytes: 2 << 20,
				MaxSkillFileBytes:         12 << 20,
				MaxHookFileBytes:          64 << 10,
				MaxReadmeBytes:            512 << 10,
				MaxTemplates:              600,
				MaxHarnessConfigs:         600,
				MaxSkills:                 250,
				MaxEnvVars:                1200,
				ImportTimeout:             "4m",
			},
		},
	}

	gc := ConvertV1ServerToGlobalConfig(v1)
	assert.Equal(t, int64(64<<20), gc.Hub.ProjectBundles.MaxCompressedBytes)
	assert.Equal(t, 4000, gc.Hub.ProjectBundles.MaxFiles)
	assert.Equal(t, "4m", gc.Hub.ProjectBundles.ImportTimeout)

	back := ConvertGlobalToV1ServerConfig(gc)
	require.NotNil(t, back.Hub)
	require.NotNil(t, back.Hub.ProjectBundles)
	assert.Equal(t, *v1.Hub.ProjectBundles, *back.Hub.ProjectBundles)
	assert.Nil(t, ConvertGlobalToV1ServerConfig(&GlobalConfig{}).Hub.ProjectBundles, "unset limits are omitted")
}
