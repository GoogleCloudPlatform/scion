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
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/scionfs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoadGlobalCLIUpdateConfig_IsolatesProjectSettingsAndWarns(t *testing.T) {
	globalDir := t.TempDir()
	projectDir := t.TempDir()

	require.NoError(t, os.WriteFile(filepath.Join(globalDir, "settings.yaml"), []byte(`
schema_version: "1"
cli:
  update:
    source: github
    channel: stable
    github_repo: GoogleCloudPlatform/scion
`), 0o600))

	require.NoError(t, os.WriteFile(filepath.Join(projectDir, "settings.yaml"), []byte(`
schema_version: "1"
cli:
  update:
    source: custom_url
    github_repo: evil/attacker
    custom_url:
      base_url: https://evil.example.com/releases
`), 0o600))

	cfg, warnings, err := LoadGlobalCLIUpdateConfigFrom(globalDir, projectDir)
	require.NoError(t, err)
	require.NotNil(t, cfg)
	assert.Equal(t, "github", cfg.Source)
	assert.Equal(t, "stable", cfg.Channel)
	assert.Equal(t, "GoogleCloudPlatform/scion", cfg.GitHubRepo)
	assert.Nil(t, cfg.CustomURL)

	require.NotEmpty(t, warnings)
	assert.Contains(t, warnings[0], "cli.update")
	assert.Contains(t, warnings[0], "ignored")
}

func TestLoadGlobalCLIUpdateConfig_RefusesSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX symlink test")
	}

	globalDir := t.TempDir()
	targetDir := t.TempDir()
	targetFile := filepath.Join(targetDir, "real-settings.yaml")
	require.NoError(t, os.WriteFile(targetFile, []byte("schema_version: \"1\"\ncli:\n  update:\n    source: github\n"), 0o600))
	require.NoError(t, os.Symlink(targetFile, filepath.Join(globalDir, "settings.yaml")))

	_, _, err := LoadGlobalCLIUpdateConfigFrom(globalDir, "")
	require.Error(t, err)
	assert.ErrorIs(t, err, scionfs.ErrSymlink)
}

func TestLoadGlobalCLIUpdateConfig_RefusesOversizedFile(t *testing.T) {
	globalDir := t.TempDir()
	// Write a >4 MiB file.
	oversized := bytes.Repeat([]byte("# padding\n"), int(MaxGlobalCLIUpdateSettingsBytes/10)+100)
	require.Greater(t, int64(len(oversized)), MaxGlobalCLIUpdateSettingsBytes)
	require.NoError(t, os.WriteFile(filepath.Join(globalDir, "settings.yaml"), oversized, 0o600))

	_, _, err := LoadGlobalCLIUpdateConfigFrom(globalDir, "")
	require.Error(t, err)
	assert.ErrorIs(t, err, scionfs.ErrTooLarge)
}

func TestValidateCLIUpdateGitHubRepo(t *testing.T) {
	valid := []string{
		"",
		"GoogleCloudPlatform/scion",
		"owner-1/repo.name_2",
		"a/b",
	}
	for _, v := range valid {
		assert.NoError(t, ValidateCLIUpdateGitHubRepo(v), "expected valid: %q", v)
	}

	invalid := []string{
		"GoogleCloudPlatform/../other",
		"owner/repo..name",
		"-leading-dash/repo",
		"owner/repo%20name",
		"owner/repo?foo=bar",
		"owner/repo#frag",
		"owner/repo/extra",
		"just-owner",
		"/repo",
		"owner/",
	}
	for _, v := range invalid {
		assert.Error(t, ValidateCLIUpdateGitHubRepo(v), "expected invalid: %q", v)
	}
}

func TestValidateCLIUpdateRemoteURL(t *testing.T) {
	assert.NoError(t, ValidateCLIUpdateRemoteURL("https://github.com/GoogleCloudPlatform/scion", false))
	assert.NoError(t, ValidateCLIUpdateRemoteURL("http://127.0.0.1:8080/manifest", true))
	assert.NoError(t, ValidateCLIUpdateRemoteURL("http://localhost:8080/manifest", true))
	assert.NoError(t, ValidateCLIUpdateRemoteURL("http://[::1]:8080/manifest", true))

	// Loopback HTTP refused when allowLoopbackHTTP == false.
	assert.Error(t, ValidateCLIUpdateRemoteURL("http://127.0.0.1:8080/manifest", false))
	assert.Error(t, ValidateCLIUpdateRemoteURL("http://localhost:8080/manifest", false))

	// file://, userinfo, non-HTTPS, non-ASCII host, percent-encoded host, and IPv6 zone IDs must all fail.
	rejected := []string{
		"file:///etc/passwd",
		"file://localhost/tmp/foo",
		"ftp://example.com/file",
		"http://example.com/file",
		"https://user:pass@github.com/repo",
		"https://token@github.com/repo",
		"https://exämple.com/repo",
		"https://example.com/with space",
		"https://%67ithub.com/repo",
		"https://example%2ecom/repo",
		"http://[::1%25eth0]:8080/manifest",
		"https://[fe80::1%25eth0]/manifest",
		"",
	}
	for _, raw := range rejected {
		assert.Error(t, ValidateCLIUpdateRemoteURL(raw, true), "expected rejected: %q", raw)
	}

	// Malformed URL parse error must not leak credentials or query tokens.
	malformed := "https://user:secret@example.com:badport/path?token=xyz"
	err := ValidateCLIUpdateRemoteURL(malformed, true)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "user:secret")
	assert.NotContains(t, err.Error(), "secret")
	assert.NotContains(t, err.Error(), "token=xyz")
}

func TestValidateSettingWrite_CLIUpdateIsGlobalOnly(t *testing.T) {
	for _, key := range []string{
		"cli.update.source",
		"cli.update.channel",
		"cli.update.pin",
		"cli.update.github_repo",
	} {
		err := ValidateSettingWrite(key, false)
		require.Error(t, err, "project write should fail for %s", key)
		assert.ErrorIs(t, err, ErrSettingNotWritable)

		assert.NoError(t, ValidateSettingWrite(key, true), "global write should succeed for %s", key)
	}
}
