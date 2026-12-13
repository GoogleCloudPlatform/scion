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
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/internal/writesonread"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/preflight"
)

// runPreflightForTest is the one way a cmd test runs the preflight: it
// isolates the process-wide no-write switch (internal/writesonread) first,
// so the switch the run sets is off again when the test ends. Tests that
// call it must not run in parallel.
func runPreflightForTest(t *testing.T, o preflightOptions) (stdout, stderr string, err error) {
	t.Helper()
	writesonread.IsolateForTest(t)
	var out, errOut bytes.Buffer
	o.stdout, o.stderr = &out, &errOut
	if o.format == "" {
		o.format = "json"
	}
	err = runServerPreflight(context.Background(), o)
	return out.String(), errOut.String(), err
}

func TestServerPreflight_SettingsOnly_NoDatabase(t *testing.T) {
	oldOverlay := config.GetGlobalSettingsOverlay()
	t.Cleanup(func() { config.SetGlobalSettingsOverlay(oldOverlay) })
	config.SetGlobalSettingsOverlay(nil)
	for _, kv := range os.Environ() {
		k, v, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, "SCION_SERVER_") || strings.HasPrefix(k, "SCION_HUB_") || k == preflightDBEnv {
			t.Setenv(k, v)
			require.NoError(t, os.Unsetenv(k))
		}
	}

	// Fail immediately if the settings-only path tries to open any database.
	origOpen := openPreflightClient
	openPreflightClient = func(driver, dsn string) (*ent.Client, error) {
		t.Fatalf("settings-only preflight must not open a database (driver=%q, dsn=%q)", driver, dsn)
		return nil, nil
	}
	t.Cleanup(func() { openPreflightClient = origOpen })

	runSettingsOnly := func(t *testing.T, settingsYAML string) preflight.Report {
		t.Helper()
		home := t.TempDir()
		t.Setenv("HOME", home)
		dir := filepath.Join(home, ".scion")
		require.NoError(t, os.MkdirAll(dir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "settings.yaml"), []byte(settingsYAML), 0o600))

		stdout, stderr, err := runPreflightForTest(t, preflightOptions{
			settingsOnly: true,
			configPath:   dir,
			format:       "json",
		})
		require.NoError(t, err, "stderr: %s", stderr)
		assert.True(t, writesonread.Disabled(), "settings-only preflight must keep writes-on-read disabled")
		var rep preflight.Report
		require.NoError(t, json.Unmarshal([]byte(stdout), &rep), "stdout: %s", stdout)
		return rep
	}

	t.Run("warns when https public URL has unset trusted_proxies", func(t *testing.T) {
		rep := runSettingsOnly(t, "schema_version: \"1\"\nserver:\n  hub:\n    public_url: https://hub.example.com\n")
		assert.Equal(t, preflight.ReportVersion, rep.Version)
		assert.Equal(t, []string{
			preflight.BrokerPrivateStatePermissionsCheckName,
			preflight.BrokerRetiredMarkersCheckName,
			serverStartupConfigCheckName,
			preflight.Layer1ServerEnvCheckName,
			preflight.TransportProxyCheckName,
		}, rep.Checks)
		assert.Equal(t, 0, rep.Blocking)
		assert.Equal(t, 1, rep.Warnings)
		require.Len(t, rep.Findings, 1)
		assert.Equal(t, preflight.TransportProxyCheckName+".trusted_proxies_not_set", rep.Findings[0].Code)
		assert.Equal(t, preflight.SeverityWarn, rep.Findings[0].Severity)
	})

	t.Run("clean when trusted_proxies is set", func(t *testing.T) {
		rep := runSettingsOnly(t, "schema_version: \"1\"\nserver:\n  hub:\n    public_url: https://hub.example.com\n  trusted_proxies:\n    - 127.0.0.1\n")
		assert.Equal(t, 0, rep.Blocking)
		assert.Equal(t, 0, rep.Warnings)
		assert.Empty(t, rep.Findings)
	})

	t.Run("warns on unreadable config without failing", func(t *testing.T) {
		rep := runSettingsOnly(t, "schema_version: \"1\"\nserver: [unterminated\n")
		assert.Equal(t, 0, rep.Blocking)
		assert.Equal(t, 1, rep.Warnings)
		require.Len(t, rep.Findings, 1)
		assert.Equal(t, preflight.TransportProxyCheckName+".config_not_loaded", rep.Findings[0].Code)
	})
}

func TestServerPreflight_SettingsOnly_HelpFlag(t *testing.T) {
	f := serverPreflightCmd.Flags().Lookup("settings-only")
	require.NotNil(t, f, "--settings-only flag must be registered on serverPreflightCmd")
	assert.Contains(t, serverPreflightCmd.Flags().FlagUsages(), "--settings-only")
}
