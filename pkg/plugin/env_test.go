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

package plugin

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIsValidPluginEnvName(t *testing.T) {
	valid := []string{
		"A",
		"_",
		"PATH",
		"HOME",
		"_PRIVATE_1",
		"lower_case_2",
		"HTTP_PROXY",
		"SSL_CERT_FILE",
	}
	for _, name := range valid {
		assert.True(t, IsValidPluginEnvName(name), "expected %q to be valid", name)
	}

	invalid := []string{
		"",
		"1ABC",
		"FOO=bar",
		"FOO=secret-value",
		"FOO BAR",
		"FOO\tBAR",
		"FOO\nBAR",
		"FOO\x00BAR",
		"FOO-BAR",
		"FOO.BAR",
		" FOO",
		"FOO ",
		"$FOO",
		"FOO/BAR",
	}
	for _, name := range invalid {
		assert.False(t, IsValidPluginEnvName(name), "expected %q to be invalid", name)
	}
}

func TestBuildPluginEnv(t *testing.T) {
	hostEnv := map[string]string{
		"PATH":          "/usr/bin:/bin",
		"HOME":          "/home/hub",
		"TMPDIR":        "/tmp",
		"TZ":            "UTC",
		"LANG":          "en_US.UTF-8",
		"SSL_CERT_FILE": "/etc/ssl/certs/ca-certificates.crt",
		"HUB_SECRET":    "super-secret-hub-token",
		"HTTPS_PROXY":   "http://proxy.internal:8080",
		"CUSTOM_OPT":    "custom-val",
		"EMPTY_ALLOWED": "",
	}
	lookup := func(key string) (string, bool) {
		v, ok := hostEnv[key]
		return v, ok
	}

	t.Run("empty allowlist passes only present base vars", func(t *testing.T) {
		got := buildPluginEnv("telegram", nil, lookup, nil)
		assert.Equal(t, []string{
			"PATH=/usr/bin:/bin",
			"HOME=/home/hub",
			"TMPDIR=/tmp",
			"TZ=UTC",
			"LANG=en_US.UTF-8",
			"SSL_CERT_FILE=/etc/ssl/certs/ca-certificates.crt",
		}, got)
	})

	t.Run("allowlist passes named vars and deduplicates", func(t *testing.T) {
		got := buildPluginEnv("telegram", []string{
			"HTTPS_PROXY",
			"CUSTOM_OPT",
			"EMPTY_ALLOWED",
			"UNSET_VAR",
			"PATH",        // already in base
			"HTTPS_PROXY", // duplicate
		}, lookup, nil)
		assert.Equal(t, []string{
			"PATH=/usr/bin:/bin",
			"HOME=/home/hub",
			"TMPDIR=/tmp",
			"TZ=UTC",
			"LANG=en_US.UTF-8",
			"SSL_CERT_FILE=/etc/ssl/certs/ca-certificates.crt",
			"HTTPS_PROXY=http://proxy.internal:8080",
			"CUSTOM_OPT=custom-val",
			"EMPTY_ALLOWED=",
		}, got)
	})

	t.Run("malformed names ignored and values never logged", func(t *testing.T) {
		var logBuf bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

		secretMistake := "BOT_TOKEN=do-not-log-this-secret"
		got := buildPluginEnv("telegram", []string{
			"",
			"1INVALID",
			secretMistake,
			"BAD NAME",
			"BAD\x00NAME",
			"CUSTOM_OPT",
		}, lookup, logger)

		assert.Contains(t, got, "CUSTOM_OPT=custom-val")
		for _, kv := range got {
			assert.NotContains(t, kv, "HUB_SECRET")
			assert.NotContains(t, kv, "BOT_TOKEN")
			assert.NotContains(t, kv, "do-not-log-this-secret")
		}

		logged := logBuf.String()
		assert.Contains(t, logged, "Ignoring invalid plugin env_allowlist entry")
		assert.NotContains(t, logged, "do-not-log-this-secret", "malformed entry value must never be logged")
		assert.NotContains(t, logged, "super-secret-hub-token", "hub env values must never be logged")
		assert.NotContains(t, logged, "custom-val", "allowlisted env values must never be logged")
	})

	t.Run("empty host environment returns non-nil empty slice", func(t *testing.T) {
		got := buildPluginEnv("telegram", []string{"CUSTOM_OPT"}, func(string) (string, bool) { return "", false }, nil)
		require.NotNil(t, got)
		assert.Empty(t, got)
	})
}

func TestPluginsConfigFromEntries_PreservesAndClonesEnvAllowlist(t *testing.T) {
	in := []string{"HTTPS_PROXY", "NO_PROXY"}
	cfg := PluginsConfigFromEntries(map[string]V1PluginEntryLike{
		"telegram": {
			Path:         "/usr/local/bin/scion-plugin-telegram",
			EnvAllowlist: in,
		},
	})
	in[0] = "MUTATED"
	assert.Equal(t, []string{"HTTPS_PROXY", "NO_PROXY"}, cfg.Broker["telegram"].EnvAllowlist)
}

func TestDiscoverPlugins_PreservesEnvAllowlist(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "scion-plugin-custom")
	require.NoError(t, os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755))

	allow := []string{"HTTPS_PROXY", "NO_PROXY"}
	cfg := PluginsConfig{
		Broker: map[string]PluginEntry{
			"custom": {
				Path:         bin,
				EnvAllowlist: allow,
			},
		},
	}
	discovered := DiscoverPlugins(cfg, t.TempDir(), slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)))
	require.Len(t, discovered, 1)
	allow[0] = "MUTATED"
	assert.Equal(t, []string{"HTTPS_PROXY", "NO_PROXY"}, discovered[0].EnvAllowlist)
}
