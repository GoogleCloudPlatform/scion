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

	t.Run("rejects active_profile without server.broker.instances", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "settings.yaml"), []byte("schema_version: \"1\"\nactive_profile: local\n"), 0o600))
		err := ValidateNoUnconvertedHostedProfiles(dir)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "active_profile")
		assert.Contains(t, err.Error(), "server.broker.instances")
		assert.Contains(t, err.Error(), "scion runtime-broker convert")
	})

	t.Run("rejects profiles and runtimes without server.broker.instances", func(t *testing.T) {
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
