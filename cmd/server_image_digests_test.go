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
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
)

const cmdTestValidDigest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func TestResolveImageDigestsFile_EnvOverridesSetting(t *testing.T) {
	cfg := &config.GlobalConfig{}
	cfg.Hub.ImageDigestsFile = "/etc/scion/from-settings.json"

	t.Setenv(config.EnvImageDigestsFile, "")
	assert.Equal(t, "/etc/scion/from-settings.json", resolveImageDigestsFile(cfg))

	t.Setenv(config.EnvImageDigestsFile, " /etc/scion/from-env.json ")
	assert.Equal(t, "/etc/scion/from-env.json", resolveImageDigestsFile(cfg))
}

func TestBuildHubServerConfig_CopiesImageDigestsFile(t *testing.T) {
	t.Setenv(config.EnvImageDigestsFile, "")
	cfg := &config.GlobalConfig{}
	cfg.Hub.ImageDigestsFile = "/etc/scion/image-digests.json"
	hubCfg := buildHubServerConfig(cfg, "https://hub.example.com", "", nil, false, "", nil)
	assert.Equal(t, "/etc/scion/image-digests.json", hubCfg.ImageDigestsFile)
}

func TestValidateServerPreflight_ImageDigestsFile(t *testing.T) {
	t.Cleanup(resetServerFlags)

	t.Run("valid manifest passes preflight", func(t *testing.T) {
		resetServerFlags()
		enableHub = true
		p := filepath.Join(t.TempDir(), "digests.json")
		require.NoError(t, os.WriteFile(p, []byte(`{"version":"1e823035","digests":{"scion-claude":"`+cmdTestValidDigest+`"}}`), 0o600))
		t.Setenv(config.EnvImageDigestsFile, "")
		cfg := &config.GlobalConfig{}
		cfg.Hub.ImageDigestsFile = p
		err := validateServerPreflight(cfg)
		assert.NoError(t, err)
	})

	t.Run("invalid manifest fails preflight", func(t *testing.T) {
		resetServerFlags()
		enableHub = true
		p := filepath.Join(t.TempDir(), "bad.json")
		require.NoError(t, os.WriteFile(p, []byte(`{"version":"1e823035","digests":{"scion-claude":"sha256:not-a-digest"}}`), 0o600))
		t.Setenv(config.EnvImageDigestsFile, "")
		cfg := &config.GlobalConfig{}
		cfg.Hub.ImageDigestsFile = p
		err := validateServerPreflight(cfg)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid digest")
	})

	t.Run("missing env manifest fails preflight", func(t *testing.T) {
		resetServerFlags()
		enableHub = true
		t.Setenv(config.EnvImageDigestsFile, filepath.Join(t.TempDir(), "missing.json"))
		cfg := &config.GlobalConfig{}
		err := validateServerPreflight(cfg)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "open image digest manifest")
	})
}
