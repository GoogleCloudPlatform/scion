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

func TestValidateNoUnconvertedHostedProfiles(t *testing.T) {
	t.Run("missing file is allowed", func(t *testing.T) {
		assert.NoError(t, ValidateNoUnconvertedHostedProfiles(t.TempDir()))
	})

	t.Run("empty file is allowed", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "settings.yaml"), []byte(""), 0o600))
		assert.NoError(t, ValidateNoUnconvertedHostedProfiles(dir))
	})

	t.Run("clean settings without profiles or runtimes is allowed", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "settings.yaml"), []byte("schema_version: \"1\"\nserver:\n  broker:\n    auto_provide: true\n"), 0o600))
		assert.NoError(t, ValidateNoUnconvertedHostedProfiles(dir))
	})

	t.Run("allows InitMachine-seeded default workstation settings", func(t *testing.T) {
		tmpHome := t.TempDir()
		t.Setenv("HOME", tmpHome)
		t.Setenv("CLOUD_RUN_INSTANCE", "")
		require.NoError(t, InitMachine(nil, InitMachineOpts{SkipRuntimeCheck: true}))
		globalDir, err := GetGlobalDir()
		require.NoError(t, err)
		assert.NoError(t, ValidateNoUnconvertedHostedProfiles(globalDir))
	})

	t.Run("allows shipped cloudrun-sandbox default template", func(t *testing.T) {
		dir := t.TempDir()
		data, err := EmbedsFS.ReadFile("embeds/default_settings_cloudrun_sandbox.yaml")
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "settings.yaml"), data, 0o600))
		assert.NoError(t, ValidateNoUnconvertedHostedProfiles(dir))
	})

	t.Run("allows shipped local profile with podman or container runtime", func(t *testing.T) {
		for _, rt := range []string{"docker", "podman", "container"} {
			t.Run(rt, func(t *testing.T) {
				dir := t.TempDir()
				data, err := getDefaultSettingsYAMLForRuntime(rt)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(filepath.Join(dir, "settings.yaml"), data, 0o600))
				assert.NoError(t, ValidateNoUnconvertedHostedProfiles(dir))
			})
		}
	})

	t.Run("rejects non-shipped active_profile without server.broker.instances", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "settings.yaml"), []byte("schema_version: \"1\"\nactive_profile: remote\n"), 0o600))
		err := ValidateNoUnconvertedHostedProfiles(dir)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "active_profile")
		assert.Contains(t, err.Error(), "server.broker.instances")
		assert.Contains(t, err.Error(), "scion runtime-broker convert")
	})

	t.Run("rejects customized shipped profile without server.broker.instances", func(t *testing.T) {
		dir := t.TempDir()
		content := "schema_version: \"1\"\nactive_profile: local\nprofiles:\n  local:\n    runtime: docker\n    image_registry: ghcr.io/custom/scion\n"
		require.NoError(t, os.WriteFile(filepath.Join(dir, "settings.yaml"), []byte(content), 0o600))
		err := ValidateNoUnconvertedHostedProfiles(dir)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "active_profile, profiles")
		assert.Contains(t, err.Error(), "server.broker.instances")
		assert.Contains(t, err.Error(), "scion runtime-broker convert")
	})

	t.Run("rejects customized shipped runtime without server.broker.instances", func(t *testing.T) {
		dir := t.TempDir()
		content := "schema_version: \"1\"\nactive_profile: local\nruntimes:\n  kubernetes:\n    type: kubernetes\n    context: prod-cluster\n    namespace: agents\n"
		require.NoError(t, os.WriteFile(filepath.Join(dir, "settings.yaml"), []byte(content), 0o600))
		err := ValidateNoUnconvertedHostedProfiles(dir)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "active_profile, runtimes")
		assert.Contains(t, err.Error(), "server.broker.instances")
		assert.Contains(t, err.Error(), "scion runtime-broker convert")
	})

	t.Run("rejects hardened docker runtime without server.broker.instances", func(t *testing.T) {
		dir := t.TempDir()
		content := "schema_version: \"1\"\nactive_profile: local\nruntimes:\n  docker:\n    type: docker\n    hardened: true\n"
		require.NoError(t, os.WriteFile(filepath.Join(dir, "settings.yaml"), []byte(content), 0o600))
		err := ValidateNoUnconvertedHostedProfiles(dir)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "runtimes")
		assert.Contains(t, err.Error(), "server.broker.instances")
		assert.Contains(t, err.Error(), "scion runtime-broker convert")
	})

	t.Run("rejects custom profiles and runtimes without server.broker.instances", func(t *testing.T) {
		dir := t.TempDir()
		content := "schema_version: \"1\"\nactive_profile: gke\nruntimes:\n  k8s:\n    type: kubernetes\nprofiles:\n  gke:\n    runtime: k8s\n"
		require.NoError(t, os.WriteFile(filepath.Join(dir, "settings.yaml"), []byte(content), 0o600))
		err := ValidateNoUnconvertedHostedProfiles(dir)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "active_profile, profiles, runtimes")
		assert.Contains(t, err.Error(), "server.broker.instances")
		assert.Contains(t, err.Error(), "scion runtime-broker convert")
	})

	t.Run("allows file when server.broker.instances is configured", func(t *testing.T) {
		dir := t.TempDir()
		content := "schema_version: \"1\"\nactive_profile: local\nruntimes:\n  docker:\n    type: docker\nprofiles:\n  local:\n    runtime: docker\nserver:\n  broker:\n    instances:\n      - key: docker-1\n        name: Docker 1\n        runtime_target:\n          type: docker\n"
		require.NoError(t, os.WriteFile(filepath.Join(dir, "settings.yaml"), []byte(content), 0o600))
		assert.NoError(t, ValidateNoUnconvertedHostedProfiles(dir))
	})
}
