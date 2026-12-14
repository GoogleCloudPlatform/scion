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

//go:build !no_sqlite

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/conduit/relay"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/relay/relaytest"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hub"
	scionplugin "github.com/GoogleCloudPlatform/scion/pkg/plugin"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/knadh/koanf/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// conduitHubServerWithExperimentsRaw creates a hub.Server backed by an
// OperationalSettings instance whose "experiments" row is raw (empty = absent).
func conduitHubServerWithExperimentsRaw(t *testing.T, sc hub.ServerConfig, raw string) *hub.Server {
	t.Helper()
	ctx := context.Background()
	st := newTestStore(t)
	srv, err := hub.New(sc, st)
	require.NoError(t, err)
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
	if raw != "" {
		_, err = st.UpsertHubSetting(ctx, "experiments", json.RawMessage(raw), "test", -1, "seeded")
		require.NoError(t, err)
	}
	ops := hub.NewOperationalSettings(st, koanf.New("."), koanf.New("."))
	_, err = ops.Refresh(ctx)
	require.NoError(t, err)
	srv.SetOperationalSettings(ops)
	return srv
}

// captureConduitSlog redirects slog.Default() to a text handler backed by a
// buffer for the duration of the test and returns the buffer.
func captureConduitSlog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

// TestConduitDeploymentDefault covers ptone/scion#9491 / ptone/scion#9537 stage 2:
//   - (a) non-HA with nothing set → on;
//   - (b1) hosted HA with all prerequisites met → on via deployment default, no WARN;
//   - (b2) hosted HA missing any prerequisite (A-i..A-iv) → off, reason logged, hub starts;
//   - (c) hosted HA with explicit on → A-i..A-iv checks remain fatal;
//   - (d) explicit off → off everywhere (even when conduitHAReady is true);
//   - (e) malformed overrides document → off (even when conduitHAReady is true).
func TestConduitDeploymentDefault(t *testing.T) {
	t.Cleanup(resetServerFlags)
	const hubEndpoint = "https://hub.example.com"
	const signingSecret = "conduit-test-signing-secret-0123456789"

	t.Run("a_non_HA_nothing_set_is_on", func(t *testing.T) {
		resetServerFlags()
		enableHub = true
		t.Setenv("K_SERVICE", "")
		logBuf := captureConduitSlog(t)

		prevStart := startConduitRelayFn
		t.Cleanup(func() { startConduitRelayFn = prevStart })
		var relayStarted bool
		var gotRequireHA bool
		startConduitRelayFn = func(_ context.Context, _ *config.GlobalConfig, _ *hub.Server, _ string, _ *sync.WaitGroup, _ chan<- error, requireHA bool) error {
			relayStarted = true
			gotRequireHA = requireHA
			return nil
		}

		cfg := &config.GlobalConfig{}
		srv := conduitHubServerWithExperimentsRaw(t, hub.ServerConfig{}, "")
		configureConduitDeploymentDefault(cfg, srv, hubEndpoint, false)

		assert.True(t, srv.ConduitEnabled(), "compiled default true applies outside hosted HA")
		assert.Empty(t, srv.ConduitDeploymentDefaultReason())
		assert.NotContains(t, logBuf.String(), "conduit_default_off_reason")

		ctx, cancel := context.WithCancel(context.Background())
		var wg sync.WaitGroup
		t.Cleanup(func() { cancel(); wg.Wait() })
		require.NoError(t, startConduit(ctx, newTestShutdown(cancel), cfg, srv, hubEndpoint, &wg, make(chan error, 1)))
		assert.True(t, relayStarted, "relay must start outside hosted HA when nothing is set")
		assert.False(t, gotRequireHA)
	})

	t.Run("b1_hosted_HA_all_prerequisites_met_is_on", func(t *testing.T) {
		tlsFiles := relaytest.NewHopTLSFiles(t, "relay.internal")
		tests := []struct {
			name           string
			kService       string
			driver         string
			storage        string
			authMode       string
			haFlag         bool
			relayMode      string
			internalListen string
			tlsCertFile    string
			tlsKeyFile     string
			tlsCAFile      string
			advertise      string
			busStarted     bool
			wantExtCall    bool
		}{
			{
				name:           "postgres_inprocess_relay",
				driver:         "postgres",
				haFlag:         true,
				internalListen: "127.0.0.1:9810",
				advertise:      "https://10.0.0.2:9810",
				busStarted:     true,
			},
			{
				name:           "postgres_inprocess_relay_valid_tls_files",
				driver:         "postgres",
				haFlag:         true,
				internalListen: "0.0.0.0:9810",
				tlsCertFile:    tlsFiles.CertFile,
				tlsKeyFile:     tlsFiles.KeyFile,
				tlsCAFile:      tlsFiles.CAFile,
				advertise:      "https://10.0.0.2:9810",
				busStarted:     true,
			},
			{
				name:           "non_postgres_gcs_proxy_bus_not_required",
				driver:         "sqlite",
				storage:        "gcs",
				authMode:       "proxy",
				internalListen: "127.0.0.1:9810",
				busStarted:     false,
			},
			{
				name:        "cloudrun_external_relay",
				kService:    "scion-hub",
				driver:      "postgres",
				relayMode:   config.ConduitRelayModeExternal,
				busStarted:  true,
				wantExtCall: true,
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				resetServerFlags()
				hostedMode, enableHub = true, true
				t.Setenv("K_SERVICE", tt.kService)
				logBuf := captureConduitSlog(t)

				prevRelay := startConduitRelayFn
				prevExt := startConduitExternalFn
				t.Cleanup(func() {
					startConduitRelayFn = prevRelay
					startConduitExternalFn = prevExt
				})
				var relayStarted, extStarted, gotRequireHA bool
				startConduitRelayFn = func(_ context.Context, _ *config.GlobalConfig, _ *hub.Server, _ string, _ *sync.WaitGroup, _ chan<- error, requireHA bool) error {
					relayStarted = true
					gotRequireHA = requireHA
					return nil
				}
				startConduitExternalFn = func(_ context.Context, _ *config.GlobalConfig, _ *hub.Server, _ *sync.WaitGroup, _ chan<- error) error {
					extStarted = true
					return nil
				}

				cfg := &config.GlobalConfig{}
				cfg.Hub.HA = tt.haFlag
				cfg.Database.Driver = tt.driver
				cfg.Storage.Provider = tt.storage
				cfg.Auth.Mode = tt.authMode
				cfg.Hub.Conduit.RelayMode = tt.relayMode
				cfg.Hub.Conduit.InternalListen = tt.internalListen
				cfg.Hub.Conduit.InternalTLSCertFile = tt.tlsCertFile
				cfg.Hub.Conduit.InternalTLSKeyFile = tt.tlsKeyFile
				cfg.Hub.Conduit.InternalTLSCAFile = tt.tlsCAFile
				cfg.Hub.Conduit.InternalAdvertise = tt.advertise
				srv := conduitHubServerWithExperimentsRaw(t, hub.ServerConfig{SharedSigningSecret: signingSecret}, "")

				configureConduitDeploymentDefault(cfg, srv, hubEndpoint, tt.busStarted)

				assert.True(t, srv.ConduitEnabled(), "hosted HA with all prerequisites met must default hub.conduit on")
				assert.Empty(t, srv.ConduitDeploymentDefaultReason())
				assert.NotContains(t, logBuf.String(), "conduit_default_off_reason")

				ctx, cancel := context.WithCancel(context.Background())
				var wg sync.WaitGroup
				t.Cleanup(func() { cancel(); wg.Wait() })
				require.NoError(t, startConduit(ctx, newTestShutdown(cancel), cfg, srv, hubEndpoint, &wg, make(chan error, 1)))
				if tt.wantExtCall {
					assert.True(t, extStarted, "external relay mode must start when conduitHAReady is true")
					assert.False(t, relayStarted)
				} else {
					assert.True(t, relayStarted, "in-process relay must start when conduitHAReady is true")
					assert.True(t, gotRequireHA, "hosted HA must pass requireHA=true")
					assert.False(t, extStarted)
				}
			})
		}
	})

	t.Run("b1_hosted_HA_ready_starts_real_inprocess_relay_and_self_check", func(t *testing.T) {
		resetServerFlags()
		hostedMode, enableHub = true, true
		t.Setenv("K_SERVICE", "")
		t.Setenv("SCION_SERVER_SESSION_SECRET", signingSecret)
		logBuf := captureConduitSlog(t)

		prevOnGCE := conduitOnGCE
		t.Cleanup(func() { conduitOnGCE = prevOnGCE })
		conduitOnGCE = func() bool { return false }

		ctx, cancel := context.WithCancel(context.Background())
		var wg sync.WaitGroup
		t.Cleanup(func() { cancel(); wg.Wait() })

		storeCfg := &config.GlobalConfig{
			Database: config.DatabaseConfig{
				Driver: "sqlite",
				URL:    filepath.Join(t.TempDir(), "conduit-ready.db"),
			},
		}
		st, entClient, err := initStore(ctx, storeCfg)
		require.NoError(t, err)
		t.Cleanup(func() { _ = st.Close() })

		srv, err := hub.New(hub.ServerConfig{SharedSigningSecret: signingSecret}, st)
		require.NoError(t, err)
		t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
		srv.SetIntegrationHA("sqlite", entClient, "")
		ops := hub.NewOperationalSettings(st, koanf.New("."), koanf.New("."))
		_, err = ops.Refresh(ctx)
		require.NoError(t, err)
		srv.SetOperationalSettings(ops)

		cfg := &config.GlobalConfig{}
		cfg.Hub.HA = true
		cfg.Database.Driver = "postgres"
		cfg.Hub.Conduit.PeerAuth = config.ConduitPeerAuthHMAC
		cfg.Hub.Conduit.InternalListen = "127.0.0.1:0"

		configureConduitDeploymentDefault(cfg, srv, hubEndpoint, true)

		require.True(t, srv.ConduitEnabled(), "hosted HA with valid internal_listen must default hub.conduit on")
		assert.Empty(t, srv.ConduitDeploymentDefaultReason())
		assert.NotContains(t, logBuf.String(), "conduit_default_off_reason")

		errCh := make(chan error, 1)
		require.NoError(t, startConduit(ctx, newTestShutdown(cancel), cfg, srv, hubEndpoint, &wg, errCh),
			"real startConduitRelay + internal listener + owner-addressability self-check must succeed when conduitHAReady is true")
		assert.Contains(t, logBuf.String(), "Conduit relay started")
		assert.Contains(t, logBuf.String(), "hosted_ha=true")
	})

	t.Run("b2_hosted_HA_missing_prerequisite_is_off_with_reason_logged", func(t *testing.T) {
		tests := []struct {
			name           string
			sc             hub.ServerConfig
			kService       string
			podIP          string
			driver         string
			internalListen string
			tlsCertFile    string
			tlsKeyFile     string
			advertise      string
			busStarted     bool
			wantReason     string
		}{
			{
				name:           "no_at_rest_key",
				sc:             hub.ServerConfig{},
				driver:         "postgres",
				internalListen: "127.0.0.1:9810",
				busStarted:     true,
				wantReason:     conduitDefaultOffNoAtRestKey,
			},
			{
				name:           "cloudrun_inprocess_relay",
				sc:             hub.ServerConfig{SharedSigningSecret: signingSecret},
				kService:       "scion-hub",
				driver:         "postgres",
				internalListen: "127.0.0.1:9810",
				busStarted:     true,
				wantReason:     conduitDefaultOffCloudRunInProcessRelay,
			},
			{
				name:           "advertise_host",
				sc:             hub.ServerConfig{SharedSigningSecret: signingSecret},
				driver:         "postgres",
				internalListen: "127.0.0.1:9810",
				advertise:      "https://hub.example.com:9810",
				busStarted:     true,
				wantReason:     conduitDefaultOffAdvertiseHost,
			},
			{
				name:           "no_internal_listener_unset",
				sc:             hub.ServerConfig{SharedSigningSecret: signingSecret},
				driver:         "postgres",
				internalListen: "",
				busStarted:     true,
				wantReason:     conduitDefaultOffNoInternalListener,
			},
			{
				name:           "no_internal_listener_advertise_without_listen",
				sc:             hub.ServerConfig{SharedSigningSecret: signingSecret},
				driver:         "postgres",
				internalListen: "",
				advertise:      "https://10.0.0.2:9810",
				busStarted:     true,
				wantReason:     conduitDefaultOffNoInternalListener,
			},
			{
				name:           "no_internal_listener_non_loopback_without_tls",
				sc:             hub.ServerConfig{SharedSigningSecret: signingSecret},
				driver:         "postgres",
				internalListen: "0.0.0.0:9810",
				busStarted:     true,
				wantReason:     conduitDefaultOffNoInternalListener,
			},
			{
				name:           "no_internal_listener_unspecified_host_without_advertise_or_pod_ip",
				sc:             hub.ServerConfig{SharedSigningSecret: signingSecret},
				podIP:          "",
				driver:         "postgres",
				internalListen: "0.0.0.0:9810",
				tlsCertFile:    "/nonexistent/cert.pem",
				tlsKeyFile:     "/nonexistent/key.pem",
				busStarted:     true,
				wantReason:     conduitDefaultOffNoInternalListener,
			},
			{
				name:           "internal_tls_unloadable_cert_key",
				sc:             hub.ServerConfig{SharedSigningSecret: signingSecret},
				driver:         "postgres",
				internalListen: "0.0.0.0:9810",
				tlsCertFile:    "/nonexistent/cert.pem",
				tlsKeyFile:     "/nonexistent/key.pem",
				advertise:      "https://10.0.0.2:9810",
				busStarted:     true,
				wantReason:     conduitDefaultOffInternalTLS,
			},
			{
				name:           "command_bus",
				sc:             hub.ServerConfig{SharedSigningSecret: signingSecret},
				driver:         "postgres",
				internalListen: "127.0.0.1:9810",
				busStarted:     false,
				wantReason:     conduitDefaultOffCommandBus,
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				resetServerFlags()
				hostedMode, enableHub = true, true
				t.Setenv("K_SERVICE", tt.kService)
				t.Setenv("POD_IP", tt.podIP)
				logBuf := captureConduitSlog(t)

				cfg := &config.GlobalConfig{}
				cfg.Hub.HA = true
				cfg.Database.Driver = tt.driver
				cfg.Hub.Conduit.InternalListen = tt.internalListen
				cfg.Hub.Conduit.InternalTLSCertFile = tt.tlsCertFile
				cfg.Hub.Conduit.InternalTLSKeyFile = tt.tlsKeyFile
				cfg.Hub.Conduit.InternalAdvertise = tt.advertise
				srv := conduitHubServerWithExperimentsRaw(t, tt.sc, "")

				configureConduitDeploymentDefault(cfg, srv, hubEndpoint, tt.busStarted)

				assert.False(t, srv.ConduitEnabled(), "hosted HA missing a prerequisite must default hub.conduit off")
				assert.Equal(t, tt.wantReason, srv.ConduitDeploymentDefaultReason())
				assert.Contains(t, logBuf.String(), "level=WARN")
				assert.Contains(t, logBuf.String(), "conduit_default_off_reason="+tt.wantReason)

				ctx, cancel := context.WithCancel(context.Background())
				var wg sync.WaitGroup
				t.Cleanup(func() { cancel(); wg.Wait() })
				require.NoError(t, startConduit(ctx, newTestShutdown(cancel), cfg, srv, hubEndpoint, &wg, make(chan error, 1)),
					"hub must start cleanly with conduit off")
			})
		}
	})

	t.Run("b_hosted_HA_nothing_set_command_bus_failure_falls_back_to_noop", func(t *testing.T) {
		resetServerFlags()
		hostedMode, enableHub = true, true
		t.Setenv("K_SERVICE", "")
		logBuf := captureConduitSlog(t)
		captureStdLog(t)

		orig := startPostgresCommandBus
		t.Cleanup(func() { startPostgresCommandBus = orig })
		startPostgresCommandBus = func(context.Context, string, func(string) bool, func(context.Context, string), *slog.Logger, ...hub.PostgresCommandBusOption) (hub.CommandBus, error) {
			return nil, errors.New("listen refused")
		}

		cfg := &config.GlobalConfig{}
		cfg.Hub.HA = true
		cfg.Database.Driver = "postgres"
		cfg.Hub.Conduit.InternalListen = "127.0.0.1:9810"
		srv := conduitHubServerWithExperimentsRaw(t, hub.ServerConfig{SharedSigningSecret: signingSecret}, "")

		bus, err := newCommandBus(context.Background(), cfg, srv)
		require.NoError(t, err, "without explicit override, command bus failure must not be fatal")
		assert.Equal(t, hub.NoopCommandBus{}, bus)

		_, isNoop := bus.(hub.NoopCommandBus)
		configureConduitDeploymentDefault(cfg, srv, hubEndpoint, !isNoop)
		assert.False(t, srv.ConduitEnabled())
		assert.Contains(t, logBuf.String(), "conduit_default_off_reason="+conduitDefaultOffCommandBus)
	})

	t.Run("c_hosted_HA_explicit_on_keeps_A_i_to_A_iv_fatal", func(t *testing.T) {
		t.Run("A_i_no_at_rest_key", func(t *testing.T) {
			resetServerFlags()
			hostedMode, enableHub = true, true
			t.Setenv("K_SERVICE", "")
			logBuf := captureConduitSlog(t)

			cfg := &config.GlobalConfig{}
			cfg.Hub.HA = true
			cfg.Database.Driver = "postgres"
			srv := conduitHubServerWithExperimentsRaw(t, hub.ServerConfig{}, `{"overrides":{"hub.conduit":true}}`)
			configureConduitDeploymentDefault(cfg, srv, hubEndpoint, true)

			assert.True(t, srv.ConduitEnabled(), "explicit override beats deployment default")
			assert.NotContains(t, logBuf.String(), "conduit_default_off_reason")

			ctx, cancel := context.WithCancel(context.Background())
			var wg sync.WaitGroup
			t.Cleanup(func() { cancel(); wg.Wait() })
			err := startConduit(ctx, newTestShutdown(cancel), cfg, srv, hubEndpoint, &wg, make(chan error, 1))
			require.Error(t, err)
			assert.ErrorIs(t, err, hub.ErrConduitNoAtRestKey)
		})

		t.Run("A_ii_cloudrun_inprocess_relay", func(t *testing.T) {
			resetServerFlags()
			hostedMode, enableHub = true, true
			t.Setenv("K_SERVICE", "scion-hub")
			t.Setenv("SCION_SERVER_SESSION_SECRET", signingSecret)

			cfg := &config.GlobalConfig{}
			cfg.Hub.Conduit.PeerAuth = config.ConduitPeerAuthHMAC
			srv := conduitHubServerWithExperimentsRaw(t, hub.ServerConfig{SharedSigningSecret: signingSecret}, `{"overrides":{"hub.conduit":true}}`)
			configureConduitDeploymentDefault(cfg, srv, hubEndpoint, true)

			ctx, cancel := context.WithCancel(context.Background())
			var wg sync.WaitGroup
			t.Cleanup(func() { cancel(); wg.Wait() })
			err := startConduit(ctx, newTestShutdown(cancel), cfg, srv, hubEndpoint, &wg, make(chan error, 1))
			require.Error(t, err)
			assert.ErrorIs(t, err, errConduitRelayOnCloudRun)
		})

		t.Run("A_iii_advertise_host", func(t *testing.T) {
			resetServerFlags()
			hostedMode, enableHub = true, true
			t.Setenv("K_SERVICE", "")
			t.Setenv("SCION_SERVER_SESSION_SECRET", signingSecret)

			cfg := &config.GlobalConfig{}
			cfg.Hub.HA = true
			cfg.Database.Driver = "postgres"
			cfg.Hub.Conduit.PeerAuth = config.ConduitPeerAuthHMAC
			cfg.Hub.Conduit.InternalAdvertise = "https://hub.example.com:9810"
			srv := conduitHubServerWithExperimentsRaw(t, hub.ServerConfig{SharedSigningSecret: signingSecret}, `{"overrides":{"hub.conduit":true}}`)
			configureConduitDeploymentDefault(cfg, srv, hubEndpoint, true)

			ctx, cancel := context.WithCancel(context.Background())
			var wg sync.WaitGroup
			t.Cleanup(func() { cancel(); wg.Wait() })
			err := startConduit(ctx, newTestShutdown(cancel), cfg, srv, hubEndpoint, &wg, make(chan error, 1))
			require.Error(t, err)
			assert.Contains(t, err.Error(), "internal_advertise")
		})

		t.Run("A_iv_command_bus", func(t *testing.T) {
			resetServerFlags()
			hostedMode, enableHub = true, true
			t.Setenv("K_SERVICE", "")

			orig := startPostgresCommandBus
			t.Cleanup(func() { startPostgresCommandBus = orig })
			busErr := errors.New("listen refused")
			startPostgresCommandBus = func(context.Context, string, func(string) bool, func(context.Context, string), *slog.Logger, ...hub.PostgresCommandBusOption) (hub.CommandBus, error) {
				return nil, busErr
			}

			cfg := &config.GlobalConfig{}
			cfg.Hub.HA = true
			cfg.Database.Driver = "postgres"
			srv := conduitHubServerWithExperimentsRaw(t, hub.ServerConfig{SharedSigningSecret: signingSecret}, `{"overrides":{"hub.conduit":true}}`)

			_, err := newCommandBus(context.Background(), cfg, srv)
			require.Error(t, err)
			assert.ErrorIs(t, err, busErr)
		})
	})

	t.Run("d_explicit_off_is_off_everywhere", func(t *testing.T) {
		for _, hosted := range []bool{false, true} {
			name := "non_HA"
			if hosted {
				name = "hosted_HA"
			}
			t.Run(name, func(t *testing.T) {
				resetServerFlags()
				hostedMode, enableHub = hosted, true
				t.Setenv("K_SERVICE", "")
				logBuf := captureConduitSlog(t)

				cfg := &config.GlobalConfig{}
				if hosted {
					cfg.Hub.HA = true
					cfg.Database.Driver = "postgres"
					cfg.Hub.Conduit.InternalListen = "127.0.0.1:9810"
				}
				srv := conduitHubServerWithExperimentsRaw(t, hub.ServerConfig{SharedSigningSecret: signingSecret}, `{"overrides":{"hub.conduit":false}}`)
				configureConduitDeploymentDefault(cfg, srv, hubEndpoint, true)

				assert.False(t, srv.ConduitEnabled())
				assert.Empty(t, srv.ConduitDeploymentDefaultReason())
				assert.NotContains(t, logBuf.String(), "conduit_default_off_reason",
					"explicit off must not log deployment-default-off warning")

				ctx, cancel := context.WithCancel(context.Background())
				var wg sync.WaitGroup
				t.Cleanup(func() { cancel(); wg.Wait() })
				require.NoError(t, startConduit(ctx, newTestShutdown(cancel), cfg, srv, hubEndpoint, &wg, make(chan error, 1)))
			})
		}
	})

	t.Run("e_malformed_overrides_document_is_off", func(t *testing.T) {
		for _, hosted := range []bool{false, true} {
			name := "non_HA"
			if hosted {
				name = "hosted_HA"
			}
			t.Run(name, func(t *testing.T) {
				resetServerFlags()
				hostedMode, enableHub = hosted, true
				t.Setenv("K_SERVICE", "")
				logBuf := captureConduitSlog(t)

				cfg := &config.GlobalConfig{}
				if hosted {
					cfg.Hub.HA = true
					cfg.Database.Driver = "postgres"
					cfg.Hub.Conduit.InternalListen = "127.0.0.1:9810"
				}
				// Valid JSON so SQLite UpsertHubSetting accepts it, but schema-invalid
				// (non-boolean override value), which OperationalSettings marks Malformed.
				srv := conduitHubServerWithExperimentsRaw(t, hub.ServerConfig{SharedSigningSecret: signingSecret}, `{"overrides":{"hub.conduit":"nope"}}`)
				configureConduitDeploymentDefault(cfg, srv, hubEndpoint, true)

				assert.False(t, srv.ConduitEnabled(), "malformed experiments document must resolve hub.conduit off")
				assert.Empty(t, srv.ConduitDeploymentDefaultReason())
				assert.NotContains(t, logBuf.String(), "conduit_default_off_reason",
					"malformed document must not log deployment-default-off warning")

				ctx, cancel := context.WithCancel(context.Background())
				var wg sync.WaitGroup
				t.Cleanup(func() { cancel(); wg.Wait() })
				require.NoError(t, startConduit(ctx, newTestShutdown(cancel), cfg, srv, hubEndpoint, &wg, make(chan error, 1)))
			})
		}
	})
}

// TestConduitDeploymentDefault_NotResolvedBeforeSetter verifies (f): nothing
// in the real hub startup sequence (hub.New, initHubServer, and
// startHubCommandBusAndConduit's newCommandBus → SetCommandBus →
// configureConduitDeploymentDefault → startConduit) resolves hub.conduit
// before SetConduitDeploymentDefault runs, and the guard panics if anything
// resolves it early.
func TestConduitDeploymentDefault_NotResolvedBeforeSetter(t *testing.T) {
	t.Cleanup(resetServerFlags)
	captureStdLog(t)
	captureConduitSlog(t)

	// Prove the guard itself fires on an early resolution.
	t.Run("guard panics on early resolution", func(t *testing.T) {
		st := newTestStore(t)
		srv, err := hub.New(hub.ServerConfig{ConduitEarlyResolveGuardForTest: true}, st)
		require.NoError(t, err)
		t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
		assert.PanicsWithValue(t, "hub.conduit resolved before SetConduitDeploymentDefault", func() {
			_ = srv.ConduitEnabled()
		})
	})

	// Drive the real initHubServer + startHubCommandBusAndConduit in hosted HA
	// mode with the early-resolve guard armed before hub.New runs.
	t.Run("real hosted-HA startup sequence does not resolve hub.conduit before setter", func(t *testing.T) {
		resetServerFlags()
		hostedMode, enableHub = true, true
		t.Setenv("K_SERVICE", "")
		t.Setenv("SCION_SERVER_SESSION_SECRET", "")
		t.Setenv("SESSION_SECRET", "")

		home := t.TempDir()
		t.Setenv("HOME", home)
		globalDir := filepath.Join(home, ".scion")
		require.NoError(t, os.MkdirAll(globalDir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(globalDir, "settings.yaml"), []byte("schema_version: \"1\"\n"), 0o600))

		origHubNew := hubNewFn
		t.Cleanup(func() { hubNewFn = origHubNew })
		hubNewCalled := false
		hubNewFn = func(sc hub.ServerConfig, s store.Store) (*hub.Server, error) {
			hubNewCalled = true
			sc.ConduitEarlyResolveGuardForTest = true
			return hub.New(sc, s)
		}

		origBus := startPostgresCommandBus
		t.Cleanup(func() { startPostgresCommandBus = origBus })
		busCalled := false
		startPostgresCommandBus = func(context.Context, string, func(string) bool, func(context.Context, string), *slog.Logger, ...hub.PostgresCommandBusOption) (hub.CommandBus, error) {
			busCalled = true
			return nil, errors.New("listen refused")
		}

		ctx, cancel := context.WithCancel(context.Background())
		var wg sync.WaitGroup
		t.Cleanup(func() { cancel(); wg.Wait() })

		st := newTestStore(t)
		cfg := config.DefaultGlobalConfig()
		cfg.Hub.HA = true
		cfg.Database.Driver = "postgres"
		cfg.Auth.Enabled = false
		endpoints := hub.HubEndpoints{
			Operator: "https://hub.example.com",
			Public:   "https://hub.example.com",
		}

		pluginMgr := scionplugin.NewManager(slog.Default())
		t.Cleanup(pluginMgr.Shutdown)
		srv, err := initHubServer(
			ctx, &cfg, st, nil, endpoints,
			"", nil, false, "",
			slog.Default(), slog.Default(), slog.Default(),
			globalDir, pluginMgr, nil,
		)
		require.NoError(t, err)
		t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
		require.True(t, hubNewCalled, "hubNewFn seam must have armed the guard before hub.New")

		require.NoError(t, startHubCommandBusAndConduit(
			ctx, newTestShutdown(cancel), &cfg, srv,
			endpoints.For(hub.HubEndpointForConduitCheck),
			hub.ShutdownHooks{}, &wg, make(chan error, 1),
		))
		require.True(t, busCalled, "newCommandBus must have exercised the Postgres failure branch")

		assert.NotPanics(t, func() {
			assert.False(t, srv.ConduitEnabled())
		})
		_, err = st.GetHubSetting(ctx, "experiments")
		assert.ErrorIs(t, err, store.ErrNotFound)
	})

	t.Run("g_single_node_hosted_postgres_defaults_conduit_on_without_internal_listen", func(t *testing.T) {
		resetServerFlags()
		hostedMode, enableHub = true, true
		t.Setenv("K_SERVICE", "")
		logBuf := captureConduitSlog(t)

		origStartRelay := conduitStartHubRelay
		t.Cleanup(func() { conduitStartHubRelay = origStartRelay })
		var gotOpts hub.ConduitRelayOptions
		var startCalled bool
		conduitStartHubRelay = func(_ context.Context, _ *hub.Server, opts hub.ConduitRelayOptions) error {
			startCalled = true
			gotOpts = opts
			return nil
		}

		cfg := config.DefaultGlobalConfig()
		cfg.Mode = "hosted"
		cfg.Database.Driver = "postgres"
		cfg.Database.URL = "postgres://scion:secret@localhost:5432/scion?sslmode=disable"
		cfg.Storage.Provider = "local"
		cfg.Auth.Mode = "oauth"
		// Single-node Postgres: server.hub.ha is false and internal_listen is unset.
		srv := conduitHubServerWithExperimentsRaw(t, hub.ServerConfig{}, "")

		configureConduitDeploymentDefault(&cfg, srv, hubEndpoint, false)
		assert.True(t, srv.ConduitEnabled(), "single-node hosted Postgres must keep hub.conduit enabled by default")
		assert.NotContains(t, logBuf.String(), "conduit_default_off_reason")

		ctx, cancel := context.WithCancel(context.Background())
		var wg sync.WaitGroup
		t.Cleanup(func() { cancel(); wg.Wait() })
		require.NoError(t, startConduit(ctx, newTestShutdown(cancel), &cfg, srv, hubEndpoint, &wg, make(chan error, 1)),
			"single-node hosted Postgres must start Conduit without internal_listen or RequireSelfCheck failure")
		require.True(t, startCalled, "conduit relay must be started")
		assert.False(t, gotOpts.RequireHA, "single-node hosted Postgres must pass RequireHA=false")
		assert.Empty(t, gotOpts.InternalEndpoint)
		_, isNoPeerAuth := gotOpts.PeerAuth.(relay.NoPeerAuth)
		assert.True(t, isNoPeerAuth, "single-node hosted Postgres without internal_listen must use relay.NoPeerAuth")
		assert.Contains(t, logBuf.String(), "peer_auth=none")
		assert.Contains(t, logBuf.String(), "hosted_ha=false")
	})
}
