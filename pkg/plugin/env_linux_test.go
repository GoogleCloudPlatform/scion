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

//go:build linux

package plugin

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHubManagedPlugin_MinimalEnvAndAllowlist(t *testing.T) {
	const (
		sentinelKey = "SCION_TEST_HUB_SECRET_SENTINEL"
		sentinelVal = "hub-secret-must-not-reach-plugin"
		allowedKey  = "SCION_TEST_PLUGIN_ALLOWED_VAR"
		allowedVal  = "explicitly-allowed-value"
	)

	t.Setenv(sentinelKey, sentinelVal)
	t.Setenv(allowedKey, allowedVal)
	t.Setenv("TZ", "UTC")
	t.Setenv("LANG", "C.UTF-8")
	t.Setenv("SSL_CERT_FILE", "/etc/ssl/certs/test-ca.pem")
	t.Setenv(supervisorHelperEnv, "1")

	checkKeys := strings.Join([]string{
		sentinelKey,
		allowedKey,
		"PATH",
		"HOME",
		"TMPDIR",
		"TZ",
		"LANG",
		"SSL_CERT_FILE",
	}, ",")

	t.Run("sentinel blocked, base and allowlisted vars visible, Configure RPC delivers config", func(t *testing.T) {
		exe, err := os.Executable()
		require.NoError(t, err)

		mgr := NewManager(slog.New(slog.NewTextHandler(io.Discard, nil)))
		t.Cleanup(mgr.Shutdown)

		require.NoError(t, mgr.LoadOne(PluginTypeBroker, "fake", PluginEntry{
			Path: exe,
			Config: map[string]string{
				"token":          "via-configure-rpc",
				"check_env_keys": checkKeys,
			},
			EnvAllowlist: []string{
				supervisorHelperEnv,
				allowedKey,
				"BAD=NAME",
				"1BAD",
			},
		}, ""))

		details := fakeHealth(t, mgr, "fake")

		// Hub-process sentinel must NOT be visible to the plugin process.
		assert.Equal(t, "0", details["env_present:"+sentinelKey],
			"hub-process sentinel variable must not be inherited by plugin process")
		assert.Empty(t, details["env_val:"+sentinelKey])

		// Allowlisted variable IS visible with its exact value.
		assert.Equal(t, "1", details["env_present:"+allowedKey])
		assert.Equal(t, allowedVal, details["env_val:"+allowedKey])

		// Minimal base variables set in the hub process are forwarded.
		for _, baseKey := range []string{"PATH", "HOME", "TZ", "LANG", "SSL_CERT_FILE"} {
			if want, ok := os.LookupEnv(baseKey); ok {
				assert.Equal(t, "1", details["env_present:"+baseKey], "base var %s should be present", baseKey)
				assert.Equal(t, want, details["env_val:"+baseKey], "base var %s should match hub value", baseKey)
			}
		}

		// Configuration is delivered through Configure RPC.
		assert.Equal(t, "via-configure-rpc", details["token"])
		assert.Equal(t, "1", details["configures"])

		// RestartBrokerPlugin preserves EnvAllowlist and still blocks sentinel.
		require.NoError(t, mgr.RestartBrokerPlugin("fake", map[string]string{
			"token":          "restarted-via-rpc",
			"check_env_keys": checkKeys,
		}))
		after := fakeHealth(t, mgr, "fake")
		assert.Equal(t, "0", after["env_present:"+sentinelKey],
			"sentinel must remain blocked after restart")
		assert.Equal(t, "1", after["env_present:"+allowedKey],
			"allowlisted var must remain present after restart")
		assert.Equal(t, allowedVal, after["env_val:"+allowedKey])
		assert.Equal(t, "restarted-via-rpc", after["token"])
	})

	t.Run("empty allowlist blocks sentinel and non-base vars while keeping base vars and Configure RPC", func(t *testing.T) {
		// Use a wrapper script that sets supervisorHelperEnv inside the child
		// so the PluginEntry itself has an empty EnvAllowlist.
		wrapperPath := filepath.Join(t.TempDir(), "scion-plugin-fake")
		writeFakePluginWrapper(t, wrapperPath)

		mgr := NewManager(slog.New(slog.NewTextHandler(io.Discard, nil)))
		t.Cleanup(mgr.Shutdown)

		require.NoError(t, mgr.LoadOne(PluginTypeBroker, "fake", PluginEntry{
			Path: wrapperPath,
			Config: map[string]string{
				"token":          "empty-allowlist-rpc",
				"check_env_keys": checkKeys,
			},
		}, ""))

		details := fakeHealth(t, mgr, "fake")

		assert.Equal(t, "0", details["env_present:"+sentinelKey],
			"sentinel must not be visible with empty allowlist")
		assert.Equal(t, "0", details["env_present:"+allowedKey],
			"non-base var must not be visible when not in allowlist")
		assert.Equal(t, "1", details["env_present:TZ"])
		assert.Equal(t, "UTC", details["env_val:TZ"])
		assert.Equal(t, "1", details["env_present:SSL_CERT_FILE"])
		assert.Equal(t, "/etc/ssl/certs/test-ca.pem", details["env_val:SSL_CERT_FILE"])
		assert.Equal(t, "empty-allowlist-rpc", details["token"])
	})
}
