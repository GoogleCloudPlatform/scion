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
	"errors"
	"log/slog"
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
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
)

func clearStartupPreflightEnv(t *testing.T) {
	t.Helper()
	oldOverlay := config.GetGlobalSettingsOverlay()
	t.Cleanup(func() { config.SetGlobalSettingsOverlay(oldOverlay) })
	config.SetGlobalSettingsOverlay(nil)
	for _, kv := range os.Environ() {
		k, v, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, "SCION_SERVER_") ||
			strings.HasPrefix(k, "SCION_HUB_") ||
			strings.HasPrefix(k, "SCION_SEED_") ||
			k == preflightDBEnv ||
			k == "SESSION_SECRET" ||
			k == "K_SERVICE" {
			t.Setenv(k, v)
			require.NoError(t, os.Unsetenv(k))
		}
	}
	origKeyring := serverKeyring
	origSession := webSessionSecret
	origCaptured := capturedSessionSecret
	t.Cleanup(func() {
		serverKeyring = origKeyring
		webSessionSecret = origSession
		capturedSessionSecret = origCaptured
	})
	serverKeyring = nil
	webSessionSecret = ""
	capturedSessionSecret = ""
}

func findingCodes(findings []preflight.Finding) []string {
	out := make([]string, 0, len(findings))
	for _, f := range findings {
		out = append(out, f.Code)
	}
	return out
}

func TestValidateStartupConfigForPreflight(t *testing.T) {
	t.Run("clean single-node hosted postgres produces no findings", func(t *testing.T) {
		clearStartupPreflightEnv(t)
		t.Setenv("SCION_SERVER_SESSION_SECRET", "durable-secret-for-single-node-test")

		cfg := &config.GlobalConfig{
			Mode: "hosted",
			Database: config.DatabaseConfig{
				Driver: "postgres",
				URL:    "postgres://scion:pass@localhost:5432/scion?sslmode=disable",
			},
			Hub: config.HubServerConfig{
				HubID:    "pinned-single-node-id",
				Endpoint: "https://hub.example.com",
			},
		}

		findings := validateStartupConfigForPreflight(cfg, true)
		assert.Empty(t, findings)
	})

	t.Run("single-node hosted postgres advisories are non-blocking warnings", func(t *testing.T) {
		clearStartupPreflightEnv(t)

		cfg := &config.GlobalConfig{
			Mode: "hosted",
			Database: config.DatabaseConfig{
				Driver: "postgres",
				URL:    "postgres://scion:pass@localhost:5432/scion?sslmode=disable",
			},
		}

		findings := validateStartupConfigForPreflight(cfg, true)
		codes := findingCodes(findings)
		assert.Contains(t, codes, serverStartupConfigCheckName+".postgres_unpinned_hub_id")
		assert.Contains(t, codes, serverStartupConfigCheckName+".hosted_no_signing_secret")
		assert.Contains(t, codes, serverStartupConfigCheckName+".hosted_localhost_endpoint")

		for _, f := range findings {
			assert.Equal(t, preflight.SeverityWarn, f.Severity, "advisory %s must be warn", f.Code)
			assert.False(t, f.BlocksStartup, "advisory %s must not block startup", f.Code)
			if f.Code == serverStartupConfigCheckName+".postgres_unpinned_hub_id" {
				assert.Contains(t, f.Message, "hub.lifecycle_events")
				assert.Contains(t, f.Message, "GCS")
			}
		}
	})

	t.Run("postgres without database url blocks even on single-node", func(t *testing.T) {
		clearStartupPreflightEnv(t)

		cfg := &config.GlobalConfig{
			Database: config.DatabaseConfig{
				Driver: "postgres",
				URL:    "",
			},
		}

		findings := validateStartupConfigForPreflight(cfg, false)
		assert.Contains(t, findingCodes(findings), serverStartupConfigCheckName+".postgres_url_missing")
		for _, f := range findings {
			if f.Code == serverStartupConfigCheckName+".postgres_url_missing" {
				assert.Equal(t, preflight.SeverityBlock, f.Severity)
				assert.True(t, f.BlocksStartup)
			}
		}
	})

	t.Run("hosted HA checks block missing hub_id, gcs, signing key", func(t *testing.T) {
		clearStartupPreflightEnv(t)

		cfg := &config.GlobalConfig{
			Mode: "hosted",
			Database: config.DatabaseConfig{
				Driver: "postgres",
				URL:    "postgres://scion:pass@db.example.com:5432/scion?sslmode=require",
			},
			Hub: config.HubServerConfig{
				HA:       true,
				Endpoint: "https://hub.example.com",
			},
		}

		findings := validateStartupConfigForPreflight(cfg, true)
		codes := findingCodes(findings)
		assert.Contains(t, codes, serverStartupConfigCheckName+".ha_hub_id_missing")
		assert.Contains(t, codes, serverStartupConfigCheckName+".ha_storage_remote_required")
		assert.Contains(t, codes, serverStartupConfigCheckName+".ha_signing_key_missing")
		// Should not duplicate single-node advisories for checks that already blocked in HA.
		assert.NotContains(t, codes, serverStartupConfigCheckName+".postgres_unpinned_hub_id")
		assert.NotContains(t, codes, serverStartupConfigCheckName+".hosted_no_signing_secret")
	})

	t.Run("hosted HA with hub.conduit explicitly enabled checks Conduit HA readiness", func(t *testing.T) {
		clearStartupPreflightEnv(t)
		t.Setenv("SCION_SERVER_SESSION_SECRET", "durable-ha-secret-for-conduit-check")

		baseHA := func() *config.GlobalConfig {
			return &config.GlobalConfig{
				Mode: "hosted",
				Database: config.DatabaseConfig{
					Driver: "postgres",
					URL:    "postgres://scion:pass@db.example.com:5432/scion?sslmode=require",
				},
				Storage: config.StorageConfig{
					Provider: "gcs",
					Bucket:   "scion-ha-bucket",
				},
				Hub: config.HubServerConfig{
					HA:       true,
					HubID:    "ha-hub-1",
					Endpoint: "https://hub.example.com",
					Experiments: map[string]bool{
						conduitExperimentName: true,
					},
				},
			}
		}

		// Missing internal_listen blocks.
		cfgMissingListen := baseHA()
		findings := validateStartupConfigForPreflight(cfgMissingListen, true)
		assert.Contains(t, findingCodes(findings), serverStartupConfigCheckName+".conduit_ha_internal_listen")

		// Public hub host in internal_advertise blocks.
		cfgBadAdvertise := baseHA()
		cfgBadAdvertise.Hub.Conduit.InternalListen = "127.0.0.1:9090"
		cfgBadAdvertise.Hub.Conduit.InternalAdvertise = "https://hub.example.com:9090"
		findings = validateStartupConfigForPreflight(cfgBadAdvertise, true)
		assert.Contains(t, findingCodes(findings), serverStartupConfigCheckName+".conduit_ha_advertise_host")

		// Cloud Run with in-process relay blocks.
		t.Run("cloud run blocks in-process relay", func(t *testing.T) {
			t.Setenv("K_SERVICE", "scion-hub")
			cfgCR := baseHA()
			cfgCR.Hub.Conduit.InternalListen = "127.0.0.1:9090"
			findings := validateStartupConfigForPreflight(cfgCR, true)
			assert.Contains(t, findingCodes(findings), serverStartupConfigCheckName+".conduit_ha_cloud_run")
		})

		// Valid loopback internal_listen passes cleanly.
		cfgValid := baseHA()
		cfgValid.Hub.Conduit.InternalListen = "127.0.0.1:9090"
		findings = validateStartupConfigForPreflight(cfgValid, true)
		assert.Empty(t, findings)

		// Without hub.conduit explicitly enabled, missing internal_listen does not block (defaults off in HA).
		cfgDefaultOff := baseHA()
		cfgDefaultOff.Hub.Experiments = nil
		findings = validateStartupConfigForPreflight(cfgDefaultOff, true)
		assert.Empty(t, findings)
	})

	t.Run("conduit peer secret validation failure blocks", func(t *testing.T) {
		clearStartupPreflightEnv(t)
		const sharedSecret = "durable-secret-for-single-node-test-32bytes"
		t.Setenv("SCION_SERVER_SESSION_SECRET", sharedSecret)

		cfg := &config.GlobalConfig{
			Hub: config.HubServerConfig{
				Conduit: config.HubConduitConfig{
					RelayMode:  "external",
					PeerSecret: sharedSecret,
				},
			},
		}

		findings := validateStartupConfigForPreflight(cfg, false)
		assert.Contains(t, findingCodes(findings), serverStartupConfigCheckName+".conduit_peer_secret")
	})

	t.Run("DB hub.conduit override triggers Conduit HA readiness check", func(t *testing.T) {
		clearStartupPreflightEnv(t)
		t.Setenv("SCION_SERVER_SESSION_SECRET", "durable-ha-secret")

		cfg := &config.GlobalConfig{
			Mode: "hosted",
			Database: config.DatabaseConfig{
				Driver: "postgres",
				URL:    "postgres://scion:pass@db.example.com:5432/scion?sslmode=require",
			},
			Storage: config.StorageConfig{
				Provider: "gcs",
				Bucket:   "scion-ha-bucket",
			},
			Hub: config.HubServerConfig{
				HA:       true,
				HubID:    "ha-hub-1",
				Endpoint: "https://hub.example.com",
			},
		}

		conduitOn := true
		findings := validateStartupConfigWithOptions(cfg, startupPreflightOptions{
			hosted:          true,
			conduitExplicit: &conduitOn,
		})
		assert.Contains(t, findingCodes(findings), serverStartupConfigCheckName+".conduit_ha_internal_listen")
	})

	t.Run("read-only validator does not mutate cfg", func(t *testing.T) {
		clearStartupPreflightEnv(t)
		t.Setenv("SCION_SERVER_SESSION_SECRET", "durable-ha-secret")

		cfg := &config.GlobalConfig{
			Mode: "hosted",
			Database: config.DatabaseConfig{
				Driver: "postgres",
				URL:    "postgres://scion:pass@db.example.com:5432/scion?sslmode=require",
			},
			Storage: config.StorageConfig{
				Provider: "gcs",
				Bucket:   "scion-ha-bucket",
			},
			Hub: config.HubServerConfig{
				HA:            true,
				HubID:         "ha-hub-1",
				Endpoint:      "https://hub.example.com",
				AgentEndpoint: "https://agents.example.com/",
			},
		}
		cfg.Auth.Mode = "proxy"
		cfg.Auth.Proxy = &config.ProxyAuthConfig{
			Provider: "iap",
			IAP: &config.IAPAuthConfig{
				Audience: "/projects/123456/global/backendServices/987654/",
			},
		}
		cfg.Auth.Transport = &config.TransportAuthConfig{
			Mode:           "iap",
			OIDCAudience:   "client-id.apps.googleusercontent.com/",
			PlatformAuthSA: "sa@proj.iam.gserviceaccount.com",
		}

		findings := validateStartupConfigForPreflight(cfg, true)
		assert.Empty(t, findings)
		assert.Equal(t, "https://agents.example.com/", cfg.Hub.AgentEndpoint, "must not mutate AgentEndpoint")
		assert.Equal(t, "/projects/123456/global/backendServices/987654/", cfg.Auth.Proxy.IAP.Audience, "must not mutate IAP audience")
		assert.Equal(t, "client-id.apps.googleusercontent.com/", cfg.Auth.Transport.OIDCAudience, "must not mutate OIDC audience")
	})
}

func TestServerPreflight_StartupConfigAndHostedFlag(t *testing.T) {
	t.Run("--hosted flag is registered", func(t *testing.T) {
		f := serverPreflightCmd.Flags().Lookup("hosted")
		require.NotNil(t, f, "--hosted flag must be registered on serverPreflightCmd")
		assert.Contains(t, serverPreflightCmd.Flags().FlagUsages(), "--hosted")
	})

	t.Run("settings-only --hosted blocks with exit 3 on HA missing GCS", func(t *testing.T) {
		clearStartupPreflightEnv(t)
		origOpen := openPreflightClient
		openPreflightClient = func(driver, dsn string) (*ent.Client, error) {
			t.Fatalf("settings-only must not open database")
			return nil, nil
		}
		t.Cleanup(func() { openPreflightClient = origOpen })

		home := t.TempDir()
		t.Setenv("HOME", home)
		dir := filepath.Join(home, ".scion")
		require.NoError(t, os.MkdirAll(dir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "settings.yaml"), []byte(
			"schema_version: \"1\"\nserver:\n  database:\n    driver: postgres\n    url: postgres://u:p@db.example.com:5432/scion\n  hub:\n    ha: true\n    hub_id: ha-1\n    public_url: https://hub.example.com\n  trusted_proxies:\n    - 127.0.0.1\n",
		), 0o600))
		t.Setenv("SCION_SERVER_SESSION_SECRET", "durable-secret")

		stdout, _, err := runPreflightForTest(t, preflightOptions{
			settingsOnly: true,
			hosted:       true,
			hostedSet:    true,
			configPath:   dir,
			format:       "json",
		})
		require.Error(t, err)
		assert.Equal(t, 3, exitCodeFor(err))
		assert.True(t, writesonread.Disabled())

		var rep preflight.Report
		require.NoError(t, json.Unmarshal([]byte(stdout), &rep))
		assert.Equal(t, 1, rep.Blocking)
		assert.Contains(t, findingCodes(rep.Findings), serverStartupConfigCheckName+".ha_storage_remote_required")
	})

	t.Run("settings-only hosted HA with bucket set and provider unset passes", func(t *testing.T) {
		clearStartupPreflightEnv(t)
		origOpen := openPreflightClient
		openPreflightClient = func(driver, dsn string) (*ent.Client, error) {
			t.Fatalf("settings-only must not open database")
			return nil, nil
		}
		t.Cleanup(func() { openPreflightClient = origOpen })

		home := t.TempDir()
		t.Setenv("HOME", home)
		dir := filepath.Join(home, ".scion")
		require.NoError(t, os.MkdirAll(dir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "settings.yaml"), []byte(
			"schema_version: \"1\"\nserver:\n  mode: hosted\n  database:\n    driver: postgres\n    url: postgres://u:p@db.example.com:5432/scion\n  storage:\n    bucket: scion-ha-bucket\n  hub:\n    ha: true\n    hub_id: ha-1\n    public_url: https://hub.example.com\n  trusted_proxies:\n    - 127.0.0.1\n",
		), 0o600))
		t.Setenv("SCION_SERVER_SESSION_SECRET", "durable-secret")

		stdout, stderr, err := runPreflightForTest(t, preflightOptions{
			settingsOnly: true,
			configPath:   dir,
			format:       "json",
		})
		require.NoError(t, err, "stderr: %s", stderr)

		var rep preflight.Report
		require.NoError(t, json.Unmarshal([]byte(stdout), &rep))
		assert.Equal(t, 0, rep.Blocking)
		assert.NotContains(t, findingCodes(rep.Findings), serverStartupConfigCheckName+".ha_storage_remote_required")
	})

	t.Run("settings-only hosted proxy auth with bucket set and provider unset detects HA", func(t *testing.T) {
		clearStartupPreflightEnv(t)
		origOpen := openPreflightClient
		openPreflightClient = func(driver, dsn string) (*ent.Client, error) {
			t.Fatalf("settings-only must not open database")
			return nil, nil
		}
		t.Cleanup(func() { openPreflightClient = origOpen })

		home := t.TempDir()
		t.Setenv("HOME", home)
		dir := filepath.Join(home, ".scion")
		require.NoError(t, os.MkdirAll(dir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "settings.yaml"), []byte(
			"schema_version: \"1\"\nserver:\n  mode: hosted\n  database:\n    driver: sqlite\n    url: /var/lib/scion/hub.db\n  storage:\n    bucket: scion-ha-bucket\n  auth:\n    mode: proxy\n  hub:\n    hub_id: ha-1\n    public_url: https://hub.example.com\n  trusted_proxies:\n    - 127.0.0.1\n",
		), 0o600))
		t.Setenv("SCION_SERVER_SESSION_SECRET", "durable-secret")

		stdout, _, err := runPreflightForTest(t, preflightOptions{
			settingsOnly: true,
			configPath:   dir,
			format:       "json",
		})
		require.Error(t, err)
		assert.Equal(t, 3, exitCodeFor(err))

		var rep preflight.Report
		require.NoError(t, json.Unmarshal([]byte(stdout), &rep))
		codes := findingCodes(rep.Findings)
		assert.Contains(t, codes, serverStartupConfigCheckName+".ha_database_driver")
		assert.NotContains(t, codes, serverStartupConfigCheckName+".ha_storage_remote_required")
	})

	t.Run("settings-only respects server.mode=hosted and exits 0 on advisories only", func(t *testing.T) {
		clearStartupPreflightEnv(t)
		origOpen := openPreflightClient
		openPreflightClient = func(driver, dsn string) (*ent.Client, error) {
			t.Fatalf("settings-only must not open database")
			return nil, nil
		}
		t.Cleanup(func() { openPreflightClient = origOpen })

		home := t.TempDir()
		t.Setenv("HOME", home)
		dir := filepath.Join(home, ".scion")
		require.NoError(t, os.MkdirAll(dir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "settings.yaml"), []byte(
			"schema_version: \"1\"\nserver:\n  mode: hosted\n  database:\n    driver: postgres\n    url: postgres://u:p@localhost:5432/scion\n",
		), 0o600))

		stdout, stderr, err := runPreflightForTest(t, preflightOptions{
			settingsOnly: true,
			configPath:   dir,
			format:       "json",
		})
		require.NoError(t, err, "stderr: %s", stderr)

		var rep preflight.Report
		require.NoError(t, json.Unmarshal([]byte(stdout), &rep))
		assert.Equal(t, 0, rep.Blocking)
		assert.Equal(t, 3, rep.Warnings)
		codes := findingCodes(rep.Findings)
		assert.Contains(t, codes, serverStartupConfigCheckName+".postgres_unpinned_hub_id")
		assert.Contains(t, codes, serverStartupConfigCheckName+".hosted_no_signing_secret")
		assert.Contains(t, codes, serverStartupConfigCheckName+".hosted_localhost_endpoint")
	})

	t.Run("executor mode withholds setting values from startup config errors", func(t *testing.T) {
		clearStartupPreflightEnv(t)

		home := t.TempDir()
		t.Setenv("HOME", home)
		dir := filepath.Join(home, ".scion")
		require.NoError(t, os.MkdirAll(dir, 0o755))
		secretVal := "not-a-valid-agent-endpoint-sentinel-value-999"
		require.NoError(t, os.WriteFile(filepath.Join(dir, "settings.yaml"), []byte(
			"schema_version: \"1\"\nserver:\n  hub:\n    agent_endpoint: "+secretVal+"\n",
		), 0o600))

		stdout, stderr, err := runPreflightForTest(t, preflightOptions{
			executor:     true,
			settingsOnly: true,
			configPath:   dir,
			format:       "json",
		})
		require.Error(t, err)
		assert.Equal(t, 3, exitCodeFor(err))
		assert.NotContains(t, stdout, secretVal, "stdout report must withhold raw setting values in executor mode")
		assert.NotContains(t, stderr, secretVal, "stderr log must withhold raw setting values in executor mode")
		assert.Contains(t, stdout, withheldNote)
	})

	t.Run("executor mode tolerates scrubbed secret env vars on hosted HA hubs", func(t *testing.T) {
		clearStartupPreflightEnv(t)

		t.Run("in-process HA Conduit relay without env session secret passes", func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			dir := filepath.Join(home, ".scion")
			require.NoError(t, os.MkdirAll(dir, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "settings.yaml"), []byte(
				"schema_version: \"1\"\nserver:\n  mode: hosted\n  database:\n    driver: postgres\n    url: postgres://u:p@db.example.com:5432/scion\n  storage:\n    provider: gcs\n    bucket: scion-ha-bucket\n  trusted_proxies:\n    - 127.0.0.1\n  hub:\n    ha: true\n    hub_id: ha-1\n    public_url: https://hub.example.com\n    experiments:\n      hub.conduit: true\n    conduit:\n      internal_listen: 127.0.0.1:9090\n",
			), 0o600))

			stdout, stderr, err := runPreflightForTest(t, preflightOptions{
				executor:     true,
				settingsOnly: true,
				configPath:   dir,
				format:       "json",
			})
			require.NoError(t, err, "stderr: %s", stderr)

			var rep preflight.Report
			require.NoError(t, json.Unmarshal([]byte(stdout), &rep))
			assert.Equal(t, 0, rep.Blocking)
			codes := findingCodes(rep.Findings)
			assert.NotContains(t, codes, serverStartupConfigCheckName+".ha_signing_key_missing")
			assert.NotContains(t, codes, serverStartupConfigCheckName+".conduit_ha_no_at_rest_key")
		})

		t.Run("external relay mode without env peer secret passes", func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			dir := filepath.Join(home, ".scion")
			require.NoError(t, os.MkdirAll(dir, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "settings.yaml"), []byte(
				"schema_version: \"1\"\nserver:\n  mode: hosted\n  database:\n    driver: postgres\n    url: postgres://u:p@db.example.com:5432/scion\n  storage:\n    provider: gcs\n    bucket: scion-ha-bucket\n  trusted_proxies:\n    - 127.0.0.1\n  hub:\n    ha: true\n    hub_id: ha-1\n    public_url: https://hub.example.com\n    experiments:\n      hub.conduit: true\n    conduit:\n      relay_mode: external\n      internal_listen: 127.0.0.1:9090\n",
			), 0o600))

			stdout, stderr, err := runPreflightForTest(t, preflightOptions{
				executor:     true,
				settingsOnly: true,
				configPath:   dir,
				format:       "json",
			})
			require.NoError(t, err, "stderr: %s", stderr)

			var rep preflight.Report
			require.NoError(t, json.Unmarshal([]byte(stdout), &rep))
			assert.Equal(t, 0, rep.Blocking)
			assert.NotContains(t, findingCodes(rep.Findings), serverStartupConfigCheckName+".conduit_external_peer_secret")
		})

		t.Run("non-secret HA violation still blocks in executor mode", func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			dir := filepath.Join(home, ".scion")
			require.NoError(t, os.MkdirAll(dir, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "settings.yaml"), []byte(
				"schema_version: \"1\"\nserver:\n  mode: hosted\n  database:\n    driver: postgres\n    url: postgres://u:p@db.example.com:5432/scion\n  trusted_proxies:\n    - 127.0.0.1\n  hub:\n    ha: true\n    hub_id: ha-1\n    public_url: https://hub.example.com\n",
			), 0o600))

			stdout, _, err := runPreflightForTest(t, preflightOptions{
				executor:     true,
				settingsOnly: true,
				configPath:   dir,
				format:       "json",
			})
			require.Error(t, err)
			assert.Equal(t, 3, exitCodeFor(err))

			var rep preflight.Report
			require.NoError(t, json.Unmarshal([]byte(stdout), &rep))
			assert.Equal(t, 1, rep.Blocking)
			assert.Contains(t, findingCodes(rep.Findings), serverStartupConfigCheckName+".ha_storage_remote_required")
		})
	})
}

func TestServerMigrate_PreflightOnly(t *testing.T) {
	t.Run("flags are registered on server migrate", func(t *testing.T) {
		for _, name := range []string{"preflight", "preflight-only", "hosted"} {
			require.NotNil(t, serverMigrateCmd.Flags().Lookup(name), "missing flag --%s", name)
		}
	})

	t.Run("clean single-node hosted postgres dry-run exits 0 and does not mutate", func(t *testing.T) {
		clearStartupPreflightEnv(t)
		writesonread.IsolateForTest(t)
		t.Setenv("SCION_SERVER_SESSION_SECRET", "durable-secret")

		var gotDSN string
		var shadowCalled bool
		origOpen := openMigratePreflightPostgres
		origShadow := checkMigrateSchemaShadowing
		t.Cleanup(func() {
			openMigratePreflightPostgres = origOpen
			checkMigrateSchemaShadowing = origShadow
		})
		openMigratePreflightPostgres = func(dsn string) (*ent.Client, error) {
			gotDSN = dsn
			return nil, nil
		}
		checkMigrateSchemaShadowing = func(_ context.Context, _ *ent.Client, allowShadowed bool, _ *slog.Logger) error {
			shadowCalled = true
			assert.False(t, allowShadowed)
			return nil
		}

		// Target settings.yaml still has driver: sqlite; --preflight-only evaluates it as postgres with --to DSN.
		cfg := &config.GlobalConfig{
			Mode: "hosted",
			Database: config.DatabaseConfig{
				Driver: "sqlite",
				URL:    "/var/lib/scion/hub.db",
			},
			Hub: config.HubServerConfig{
				HubID:    "pinned-hub-1",
				Endpoint: "https://hub.example.com",
			},
		}

		dstDSN := "postgres://scion:topsecret@db.example.com:5432/scion?sslmode=require"
		var out bytes.Buffer
		err := runServerMigratePreflightOnly(context.Background(), cfg, dstDSN, true, &out, true)
		require.NoError(t, err)
		assert.Equal(t, dstDSN, gotDSN)
		assert.True(t, shadowCalled)
		assert.Equal(t, "sqlite", cfg.Database.Driver, "must not mutate caller cfg")

		var rep preflight.Report
		require.NoError(t, json.Unmarshal(out.Bytes(), &rep))
		assert.Equal(t, 0, rep.Blocking)
		assert.Equal(t, 0, rep.Warnings)
		assert.Equal(t, []string{migrateSchemaShadowCheckName, serverStartupConfigCheckName}, rep.Checks)
	})

	t.Run("blocks with exit 3 on schema shadowing", func(t *testing.T) {
		clearStartupPreflightEnv(t)
		t.Setenv("SCION_SERVER_SESSION_SECRET", "durable-secret")

		origOpen := openMigratePreflightPostgres
		origShadow := checkMigrateSchemaShadowing
		t.Cleanup(func() {
			openMigratePreflightPostgres = origOpen
			checkMigrateSchemaShadowing = origShadow
		})
		openMigratePreflightPostgres = func(_ string) (*ent.Client, error) { return nil, nil }
		checkMigrateSchemaShadowing = func(_ context.Context, _ *ent.Client, _ bool, _ *slog.Logger) error {
			return &entadapter.SchemaShadowError{
				CurrentSchema:  "scion",
				ShadowedSchema: "public",
			}
		}

		cfg := &config.GlobalConfig{
			Mode: "hosted",
			Hub: config.HubServerConfig{
				HubID:    "pinned-hub-1",
				Endpoint: "https://hub.example.com",
			},
		}

		var out bytes.Buffer
		err := runServerMigratePreflightOnly(context.Background(), cfg, "postgres://u:p@db:5432/scion", true, &out, true)
		require.Error(t, err)
		assert.Equal(t, 3, exitCodeFor(err))

		var rep preflight.Report
		require.NoError(t, json.Unmarshal(out.Bytes(), &rep))
		assert.Equal(t, 1, rep.Blocking)
		assert.Contains(t, findingCodes(rep.Findings), migrateSchemaShadowCheckName+".shadowed")
	})

	t.Run("blocks with exit 3 on hosted HA startup failure", func(t *testing.T) {
		clearStartupPreflightEnv(t)
		t.Setenv("SCION_SERVER_SESSION_SECRET", "durable-secret")

		origOpen := openMigratePreflightPostgres
		origShadow := checkMigrateSchemaShadowing
		t.Cleanup(func() {
			openMigratePreflightPostgres = origOpen
			checkMigrateSchemaShadowing = origShadow
		})
		openMigratePreflightPostgres = func(_ string) (*ent.Client, error) { return nil, nil }
		checkMigrateSchemaShadowing = func(_ context.Context, _ *ent.Client, _ bool, _ *slog.Logger) error { return nil }

		cfg := &config.GlobalConfig{
			Mode: "hosted",
			Hub: config.HubServerConfig{
				HA:       true,
				HubID:    "ha-hub-1",
				Endpoint: "https://hub.example.com",
				// Missing GCS storage.
			},
		}

		var out bytes.Buffer
		err := runServerMigratePreflightOnly(context.Background(), cfg, "postgres://u:p@db:5432/scion", true, &out, false)
		require.Error(t, err)
		assert.Equal(t, 3, exitCodeFor(err))
		assert.Contains(t, out.String(), serverStartupConfigCheckName+".ha_storage_remote_required")
	})

	t.Run("redacts password when postgres connection fails", func(t *testing.T) {
		clearStartupPreflightEnv(t)
		origOpen := openMigratePreflightPostgres
		t.Cleanup(func() { openMigratePreflightPostgres = origOpen })
		openMigratePreflightPostgres = func(dsn string) (*ent.Client, error) {
			return nil, errors.New("dial failed for " + dsn)
		}

		var out bytes.Buffer
		err := runServerMigratePreflightOnly(context.Background(), &config.GlobalConfig{}, "postgres://scion:superSecretPass99@db.example.com:5432/scion", false, &out, false)
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "superSecretPass99")
	})

	t.Run("runServerMigrate --preflight-only works without --from and leaves writesonread disabled", func(t *testing.T) {
		clearStartupPreflightEnv(t)
		writesonread.IsolateForTest(t)
		keepServerConfigPath(t)
		t.Setenv("SCION_SERVER_SESSION_SECRET", "durable-secret")

		origFrom, origTo := migrateFrom, migrateTo
		origPreflight, origPreflightOnly, origHosted := migratePreflight, migratePreflightOnly, migrateHosted
		origJSON := outputJSONFlag
		origOpen, origShadow := openMigratePreflightPostgres, checkMigrateSchemaShadowing
		t.Cleanup(func() {
			migrateFrom, migrateTo = origFrom, origTo
			migratePreflight, migratePreflightOnly, migrateHosted = origPreflight, origPreflightOnly, origHosted
			outputJSONFlag = origJSON
			openMigratePreflightPostgres = origOpen
			checkMigrateSchemaShadowing = origShadow
		})

		openMigratePreflightPostgres = func(_ string) (*ent.Client, error) { return nil, nil }
		checkMigrateSchemaShadowing = func(_ context.Context, _ *ent.Client, _ bool, _ *slog.Logger) error { return nil }

		cfgDir := t.TempDir()
		cfgFile := filepath.Join(cfgDir, "settings.yaml")
		require.NoError(t, os.WriteFile(cfgFile, []byte(
			"schema_version: \"1\"\nserver:\n  mode: hosted\n  hub:\n    hub_id: single-node-1\n    public_url: https://hub.example.com\n",
		), 0o600))

		migrateFrom = ""
		migrateTo = "postgres://scion:pass@db.example.com:5432/scion?sslmode=require"
		migratePreflight = false
		migratePreflightOnly = true
		migrateHosted = false
		serverConfigPath = cfgFile
		outputJSONFlag = true

		var stdout, stderr bytes.Buffer
		serverMigrateCmd.SetOut(&stdout)
		serverMigrateCmd.SetErr(&stderr)
		serverMigrateCmd.SetContext(context.Background())

		err := runServerMigrate(serverMigrateCmd, nil)
		require.NoError(t, err, "stderr: %s", stderr.String())
		assert.True(t, writesonread.Disabled(), "--preflight-only must enable writesonread guard")

		var rep preflight.Report
		require.NoError(t, json.Unmarshal(stdout.Bytes(), &rep), "stdout: %s", stdout.String())
		assert.Equal(t, 0, rep.Blocking)
		assert.Equal(t, 0, rep.Warnings)
	})

	t.Run("runServerMigrate with --config aborts before opening DBs on blocking startup finding", func(t *testing.T) {
		clearStartupPreflightEnv(t)
		keepServerConfigPath(t)

		origFrom, origTo := migrateFrom, migrateTo
		origPreflight, origPreflightOnly, origHosted := migratePreflight, migratePreflightOnly, migrateHosted
		origJSON := outputJSONFlag
		t.Cleanup(func() {
			migrateFrom, migrateTo = origFrom, origTo
			migratePreflight, migratePreflightOnly, migrateHosted = origPreflight, origPreflightOnly, origHosted
			outputJSONFlag = origJSON
		})

		cfgDir := t.TempDir()
		cfgFile := filepath.Join(cfgDir, "settings.yaml")
		require.NoError(t, os.WriteFile(cfgFile, []byte(
			"schema_version: \"1\"\nserver:\n  mode: hosted\n  hub:\n    ha: true\n    hub_id: ha-1\n    public_url: https://hub.example.com\n",
		), 0o600))

		// Point --from to a nonexistent SQLite file: pre-copy preflight must block before opening it.
		migrateFrom = "sqlite:///nonexistent/path/must-not-be-opened.db"
		migrateTo = "postgres://scion:pass@db.example.com:5432/scion?sslmode=require"
		migratePreflight = false
		migratePreflightOnly = false
		migrateHosted = false
		serverConfigPath = cfgFile
		outputJSONFlag = false

		var stdout, stderr bytes.Buffer
		serverMigrateCmd.SetOut(&stdout)
		serverMigrateCmd.SetErr(&stderr)
		serverMigrateCmd.SetContext(context.Background())

		err := runServerMigrate(serverMigrateCmd, nil)
		require.Error(t, err)
		assert.Equal(t, 3, exitCodeFor(err))
		assert.Contains(t, stdout.String(), serverStartupConfigCheckName+".ha_storage_remote_required")
	})

	t.Run("isNoWriteCommand and prepareInvocation enable writesonread for server migrate --preflight-only", func(t *testing.T) {
		origPreflightOnly := migratePreflightOnly
		t.Cleanup(func() {
			migratePreflightOnly = origPreflightOnly
			_ = serverMigrateCmd.Flags().Set("preflight-only", "false")
		})

		// Early Execute() path before flag parsing: --preflight-only turns on writesonread.
		t.Run("prepareInvocation enables guard with --preflight-only", func(t *testing.T) {
			writesonread.IsolateForTest(t)
			_ = serverMigrateCmd.Flags().Set("preflight-only", "false")
			target := prepareInvocation([]string{"server", "migrate", "--preflight-only", "--to", "postgres://u:p@db:5432/scion"})
			require.Equal(t, serverMigrateCmd, target)
			assert.True(t, writesonread.Disabled())
		})

		// Early Execute() path without --preflight-only leaves writesonread off.
		t.Run("prepareInvocation leaves guard off without --preflight-only", func(t *testing.T) {
			writesonread.IsolateForTest(t)
			_ = serverMigrateCmd.Flags().Set("preflight-only", "false")
			target := prepareInvocation([]string{"server", "migrate", "--from", "sqlite:///a.db", "--to", "postgres://u:p@db:5432/scion"})
			require.Equal(t, serverMigrateCmd, target)
			assert.False(t, writesonread.Disabled())
		})

		// PersistentPreRunE path after flag parsing: isNoWriteCommand matches only when --preflight-only is true.
		t.Run("isNoWriteCommand checks parsed --preflight-only flag", func(t *testing.T) {
			require.NoError(t, serverMigrateCmd.ParseFlags([]string{"--preflight-only"}))
			assert.True(t, isNoWriteCommand(serverMigrateCmd))

			require.NoError(t, serverMigrateCmd.ParseFlags([]string{"--preflight-only=false"}))
			assert.False(t, isNoWriteCommand(serverMigrateCmd))
		})
	})
}
