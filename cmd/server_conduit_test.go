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
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/conduit"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hub"
	"github.com/knadh/koanf/v2"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func resetConduitFlags() {
	conduitInternalListen, conduitInternalAdvertise = "", ""
	conduitInternalTLSCert, conduitInternalTLSKey, conduitInternalTLSCA, conduitInternalTLSName = "", "", "", ""
	conduitGrantKeyActivation, conduitReconnectWindow = "", ""
	conduitLifetimeCap = ""
	conduitUserStreamAuthzMax = ""
	conduitTCPAllowedPorts = nil
}

// conduitFlagCommand returns a command with the conduit flags, parsed
// from args.
func conduitFlagCommand(t *testing.T, args ...string) *cobra.Command {
	t.Helper()
	resetConduitFlags()
	t.Cleanup(resetConduitFlags)
	c := &cobra.Command{Use: "start", RunE: func(*cobra.Command, []string) error { return nil }}
	registerConduitServerFlags(c.Flags())
	c.SetArgs(args)
	require.NoError(t, c.Execute())
	return c
}

func TestConduitAdvertiseEndpoint(t *testing.T) {
	tcp := func(s string) net.Addr {
		a, err := net.ResolveTCPAddr("tcp", s)
		require.NoError(t, err)
		return a
	}
	tests := []struct {
		name      string
		advertise string
		bound     net.Addr
		podIP     string
		tls       bool
		want      string
	}{
		{name: "configured wins", advertise: "https://relay.internal:9443", bound: tcp("10.0.0.5:9810"), podIP: "10.1.1.1", want: "https://relay.internal:9443"},
		{name: "TLS listener derives https", bound: tcp("0.0.0.0:9810"), podIP: "10.1.1.1", tls: true, want: "https://10.1.1.1:9810"},
		{name: "TLS listener on a specific host", bound: tcp("10.0.0.5:9810"), tls: true, want: "https://10.0.0.5:9810"},
		{name: "loopback listener without TLS", bound: tcp("127.0.0.1:9810"), want: "http://127.0.0.1:9810"},
		{name: "specific listen host", bound: tcp("10.0.0.5:9810"), podIP: "10.1.1.1", want: "http://10.0.0.5:9810"},
		{name: "wildcard uses pod IP", bound: tcp("0.0.0.0:9810"), podIP: "10.1.1.1", want: "http://10.1.1.1:9810"},
		{name: "IPv6 wildcard uses pod IP", bound: tcp("[::]:9810"), podIP: "fd00::5", want: "http://[fd00::5]:9810"},
		{name: "wildcard without pod IP is unaddressable", bound: tcp("0.0.0.0:9810")},
		{name: "no listener", podIP: "10.1.1.1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, conduitAdvertiseEndpoint(tt.advertise, tt.bound, tt.podIP, tt.tls))
		})
	}
}

func TestApplyConduitFlagOverrides(t *testing.T) {
	configured := config.HubConduitConfig{
		InternalListen: ":9000", InternalAdvertise: "http://a:9000", GrantKeyActivation: "20m",
		ReconnectWindow: "3s", TCPAllowedPorts: []int{22}, PeerAuth: "hmac",
	}
	tests := []struct {
		name string
		args []string
		want config.HubConduitConfig
	}{
		{name: "no flags keep the config", want: configured},
		{
			name: "every flag overrides",
			args: []string{"--internal-listen=:9810", "--internal-advertise=http://b:9810", "--conduit-grant-key-activation=30m",
				"--conduit-reconnect-window=0s", "--conduit-tcp-allowed-ports=3000,8080", "--conduit-lifetime-cap=90s",
				"--internal-tls-cert-file=/tls/tls.crt", "--internal-tls-key-file=/tls/tls.key", "--internal-tls-ca-file=/tls/ca.crt",
				"--internal-tls-server-name=scion-relay.internal"},
			want: config.HubConduitConfig{
				InternalListen: ":9810", InternalAdvertise: "http://b:9810", GrantKeyActivation: "30m",
				ReconnectWindow: "0s", TCPAllowedPorts: []int{3000, 8080}, PeerAuth: "hmac", LifetimeCap: "90s",
				InternalTLSCertFile: "/tls/tls.crt", InternalTLSKeyFile: "/tls/tls.key", InternalTLSCAFile: "/tls/ca.crt",
				InternalTLSServerName: "scion-relay.internal",
			},
		},
		{
			name: "user stream authz max",
			args: []string{"--conduit-stream-authz-max-user=2h"},
			want: func() config.HubConduitConfig { c := configured; c.StreamAuthzMax.User = "2h"; return c }(),
		},
		{
			name: "an explicit empty value clears the setting",
			args: []string{"--internal-advertise="},
			want: func() config.HubConduitConfig { c := configured; c.InternalAdvertise = ""; return c }(),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := conduitFlagCommand(t, tt.args...)
			cfg := &config.GlobalConfig{}
			cfg.Hub.Conduit = configured
			cfg.Hub.Conduit.TCPAllowedPorts = append([]int(nil), configured.TCPAllowedPorts...)
			applyConduitFlagOverrides(c, cfg)
			assert.Equal(t, tt.want, cfg.Hub.Conduit)
		})
	}
}

func TestAppendConduitDaemonArgs(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want []string
	}{
		{name: "nothing set", want: []string{"server", "start"}},
		{
			name: "explicit flags forwarded",
			args: []string{"--internal-listen=:9810", "--conduit-reconnect-window=2s", "--conduit-tcp-allowed-ports=22", "--conduit-tcp-allowed-ports=3000"},
			want: []string{"server", "start", "--internal-listen=:9810", "--conduit-reconnect-window=2s", "--conduit-tcp-allowed-ports=22,3000"},
		},
		{
			name: "every flag",
			args: []string{"--internal-advertise=http://b:9810", "--conduit-grant-key-activation=30m", "--conduit-lifetime-cap=1h"},
			want: []string{"server", "start", "--internal-advertise=http://b:9810", "--conduit-grant-key-activation=30m", "--conduit-lifetime-cap=1h"},
		},
		{
			name: "internal hop TLS flags",
			args: []string{"--internal-tls-cert-file=/tls/tls.crt", "--internal-tls-key-file=/tls/tls.key", "--internal-tls-ca-file=/tls/ca.crt", "--internal-tls-server-name=scion-relay.internal"},
			want: []string{"server", "start", "--internal-tls-cert-file=/tls/tls.crt", "--internal-tls-key-file=/tls/tls.key", "--internal-tls-ca-file=/tls/ca.crt", "--internal-tls-server-name=scion-relay.internal"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := conduitFlagCommand(t, tt.args...)
			assert.Equal(t, tt.want, appendConduitDaemonArgs(c, []string{"server", "start"}))
		})
	}
}

// TestConduitDaemonArgsRoundTrip: what the daemon parent forwards, the
// --foreground child parses back to the same settings.
func TestConduitDaemonArgsRoundTrip(t *testing.T) {
	parent := conduitFlagCommand(t, "--internal-listen=:9810", "--conduit-grant-key-activation=30m", "--conduit-tcp-allowed-ports=22,3000", "--conduit-stream-authz-max-user=90m")
	parentCfg := &config.GlobalConfig{}
	applyConduitFlagOverrides(parent, parentCfg)

	child := conduitFlagCommand(t, appendConduitDaemonArgs(parent, nil)...)
	childCfg := &config.GlobalConfig{}
	applyConduitFlagOverrides(child, childCfg)
	assert.Equal(t, parentCfg.Hub.Conduit, childCfg.Hub.Conduit)
	assert.Equal(t, "90m", childCfg.Hub.Conduit.StreamAuthzMax.User)
}

// TestConduitLifetimeCapSetting: the relay gets the configured cap, and
// the 3500s default when none is configured.
func TestConduitLifetimeCapSetting(t *testing.T) {
	for _, tt := range []struct {
		configured string
		want       time.Duration
	}{
		{configured: "", want: 3500 * time.Second},
		{configured: "90s", want: 90 * time.Second},
		{configured: "2h", want: 2 * time.Hour},
	} {
		cfg := &config.GlobalConfig{}
		cfg.Hub.Conduit.LifetimeCap = tt.configured
		assert.Equal(t, tt.want, conduitLifetimeCapSetting(cfg), "lifetime_cap %q", tt.configured)
	}
}

// TestConduitProxySessionMaxAgeSetting: the hub gets the configured cap,
// and the 1h default when none is configured.
func TestConduitProxySessionMaxAgeSetting(t *testing.T) {
	for _, tt := range []struct {
		configured string
		want       time.Duration
	}{
		{configured: "", want: time.Hour},
		{configured: "5m", want: 5 * time.Minute},
		{configured: "45m", want: 45 * time.Minute},
	} {
		cfg := &config.GlobalConfig{}
		cfg.Hub.Conduit.ProxySessionMaxAge = tt.configured
		assert.Equal(t, tt.want, conduitProxySessionMaxAgeSetting(cfg), "proxy_session_max_age %q", tt.configured)
	}
}

func TestValidateServerPreflight_Conduit(t *testing.T) {
	t.Cleanup(resetServerFlags)
	tests := []struct {
		name    string
		hub     bool
		conduit config.HubConduitConfig
		wantErr string
	}{
		{name: "valid", hub: true, conduit: config.HubConduitConfig{ReconnectWindow: "5s", GrantKeyActivation: "15m"}},
		{name: "bad reconnect window", hub: true, conduit: config.HubConduitConfig{ReconnectWindow: "1h"}, wantErr: "server.hub.conduit.reconnect_window"},
		{name: "bad activation", hub: true, conduit: config.HubConduitConfig{GrantKeyActivation: "10s"}, wantErr: "server.hub.conduit.grant_key_activation"},
		{name: "bad port", hub: true, conduit: config.HubConduitConfig{TCPAllowedPorts: []int{0}}, wantErr: "server.hub.conduit.tcp_allowed_ports"},
		{name: "lifetime cap below the minimum", hub: true, conduit: config.HubConduitConfig{LifetimeCap: "60s"}, wantErr: "server.hub.conduit.lifetime_cap"},
		{name: "proxy session max age above the maximum", hub: true, conduit: config.HubConduitConfig{ProxySessionMaxAge: "2h"}, wantErr: "server.hub.conduit.proxy_session_max_age"},
		{name: "lifetime cap malformed", hub: true, conduit: config.HubConduitConfig{LifetimeCap: "soon"}, wantErr: "server.hub.conduit.lifetime_cap"},
		{name: "bad user stream authz max", hub: true, conduit: config.HubConduitConfig{StreamAuthzMax: config.HubConduitStreamAuthzMax{User: "30s"}}, wantErr: "server.hub.conduit.stream_authz_max.user"},
		{name: "bad broker stream authz max (validated though not enforced)", hub: true, conduit: config.HubConduitConfig{StreamAuthzMax: config.HubConduitStreamAuthzMax{Broker: "200h"}}, wantErr: "server.hub.conduit.stream_authz_max.broker"},
		{name: "bad agent stream authz max (validated though not enforced)", hub: true, conduit: config.HubConduitConfig{StreamAuthzMax: config.HubConduitStreamAuthzMax{Agent: "never"}}, wantErr: "server.hub.conduit.stream_authz_max.agent"},
		{name: "broker-only process skips the check", conduit: config.HubConduitConfig{ReconnectWindow: "1h"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resetServerFlags()
			enableHub = tt.hub
			cfg := &config.GlobalConfig{}
			cfg.Hub.Conduit = tt.conduit
			err := validateServerPreflight(cfg)
			if tt.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

// conduitHubServer returns a hub server with hub.conduit set to enabled
// and no at-rest encryption key.
func conduitHubServer(t *testing.T, enabled bool) *hub.Server {
	t.Helper()
	return conduitHubServerWith(t, enabled, hub.ServerConfig{})
}

// conduitHubServerWith is conduitHubServer with a server config.
func conduitHubServerWith(t *testing.T, enabled bool, sc hub.ServerConfig) *hub.Server {
	t.Helper()
	ctx := context.Background()
	st := newTestStore(t)
	srv, err := hub.New(sc, st)
	require.NoError(t, err)
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
	value, err := json.Marshal(map[string]any{"overrides": map[string]bool{"hub.conduit": enabled}})
	require.NoError(t, err)
	_, err = st.UpsertHubSetting(ctx, "experiments", value, "test", -1, "seeded")
	require.NoError(t, err)
	ops := hub.NewOperationalSettings(st, koanf.New("."), koanf.New("."))
	_, err = ops.Refresh(ctx)
	require.NoError(t, err)
	srv.SetOperationalSettings(ops)
	require.Equal(t, enabled, srv.ConduitEnabled())
	return srv
}

// TestStartConduit covers the C8 startup policy: with hub.conduit off
// nothing starts; in hosted HA a grant key ring without the shared at-rest
// key is a startup error (before any listener or peer auth); outside HA a
// failure is logged and the hub serves without a relay.
func TestStartConduit(t *testing.T) {
	t.Cleanup(resetServerFlags)
	run := func(t *testing.T, srv *hub.Server, cfg *config.GlobalConfig) error {
		t.Helper()
		ctx, cancel := context.WithCancel(context.Background())
		var wg sync.WaitGroup
		t.Cleanup(func() { cancel(); wg.Wait() })
		// No relay runs on any of these paths, so no drain step is
		// registered.
		q := newTestShutdown(cancel)
		err := startConduit(ctx, q, cfg, srv, "https://hub.example.com", &wg, make(chan error, 1))
		q.mu.Lock()
		steps := len(q.steps)
		q.mu.Unlock()
		assert.Zero(t, steps, "a shutdown step registered without a running relay")
		return err
	}

	t.Run("nil server", func(t *testing.T) {
		assert.NoError(t, run(t, nil, &config.GlobalConfig{}))
	})

	// With the relay started, startConduit registers the drain as a
	// pre-cancel step of the graceful shutdown (ptone/scion#5054); the
	// step runs the hub drain with the configured grace (10s and a cap
	// when set, 0 and no cap when unset) and cancel comes only after it.
	t.Run("relay started registers the drain before cancel", func(t *testing.T) {
		for _, tc := range []struct {
			name, grace string
			wantGrace   time.Duration
			wantCap     bool
		}{
			{name: "grace set", grace: "10s", wantGrace: 10 * time.Second, wantCap: true},
			{name: "grace unset", grace: "", wantGrace: 0, wantCap: false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				resetServerFlags()
				enableHub = true
				t.Setenv("K_SERVICE", "")
				captureStdLog(t)
				prevStart, prevDrain, prevSetGrace := startConduitRelayFn, conduitShutdownDrain, conduitSetShutdownGrace
				t.Cleanup(func() {
					startConduitRelayFn, conduitShutdownDrain, conduitSetShutdownGrace = prevStart, prevDrain, prevSetGrace
				})
				var recordedGrace []time.Duration
				var recordedSrv *hub.Server
				conduitSetShutdownGrace = func(s *hub.Server, grace time.Duration) {
					recordedSrv = s
					recordedGrace = append(recordedGrace, grace)
				}
				startConduitRelayFn = func(context.Context, *config.GlobalConfig, *hub.Server, string, *sync.WaitGroup, chan<- error, bool) error {
					return nil
				}
				srv := conduitHubServer(t, true)

				var mu sync.Mutex
				var order []string
				var gotSrv *hub.Server
				var gotGrace time.Duration
				var gotCap bool
				conduitShutdownDrain = func(s *hub.Server, grace time.Duration, capDrain bool) {
					mu.Lock()
					defer mu.Unlock()
					gotSrv, gotGrace, gotCap = s, grace, capDrain
					order = append(order, "drain")
				}
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				recordCancel := func() {
					mu.Lock()
					order = append(order, "cancel")
					mu.Unlock()
					cancel()
				}
				cfg := &config.GlobalConfig{}
				cfg.Hub.Conduit.ShutdownGrace = tc.grace
				var wg sync.WaitGroup
				q := newTestShutdown(recordCancel)
				require.NoError(t, startConduit(ctx, q, cfg, srv, "https://hub.example.com", &wg, make(chan error, 1)))

				q.begin(syscall.SIGTERM)
				wg.Wait()
				mu.Lock()
				defer mu.Unlock()
				assert.Equal(t, []string{"drain", "cancel"}, order)
				assert.Same(t, srv, gotSrv)
				assert.Equal(t, tc.wantGrace, gotGrace)
				assert.Equal(t, tc.wantCap, gotCap)
				// conduit review F1: a set grace is recorded on the hub (the
				// teardown's relay shutdown then caps the drain too); unset,
				// nothing is recorded.
				if tc.wantCap {
					assert.Equal(t, []time.Duration{tc.wantGrace}, recordedGrace, "startConduit must record the set shutdown_grace on the hub")
					assert.Same(t, srv, recordedSrv)
				} else {
					assert.Empty(t, recordedGrace, "no grace recorded when shutdown_grace is unset")
				}
				assert.Error(t, ctx.Err())
			})
		}
	})

	t.Run("flag off is a no-op even in hosted HA", func(t *testing.T) {
		resetServerFlags()
		hostedMode, enableHub = true, true
		t.Setenv("K_SERVICE", "scion-hub")
		assert.NoError(t, run(t, conduitHubServer(t, false), &config.GlobalConfig{}))
	})

	t.Run("hosted HA without the at-rest key fails", func(t *testing.T) {
		resetServerFlags()
		hostedMode, enableHub = true, true
		t.Setenv("K_SERVICE", "scion-hub")
		srv := conduitHubServer(t, true)
		require.False(t, srv.ConduitGrantRingShared())
		cfg := &config.GlobalConfig{}
		// An unusable listen address shows the ring check runs first.
		cfg.Hub.Conduit.InternalListen = "256.0.0.1:1"
		err := run(t, srv, cfg)
		require.Error(t, err)
		assert.True(t, errors.Is(err, hub.ErrConduitNoAtRestKey), "got %v", err)
		assert.True(t, strings.Contains(err.Error(), "hosted HA"), "got %v", err)
	})

	t.Run("hosted HA without the shared secret for signing fails", func(t *testing.T) {
		resetServerFlags()
		hostedMode, enableHub = true, true
		t.Setenv("K_SERVICE", "") // HA via server.hub.ha, not Cloud Run
		t.Setenv("SCION_SERVER_SESSION_SECRET", "")
		t.Setenv("SESSION_SECRET", "")
		// The ring is shared, so the ring check passes and the peer-auth
		// requirement is what fails.
		srv := conduitHubServerWith(t, true, hub.ServerConfig{SharedSigningSecret: "conduit-test-signing-secret-0123456789"})
		require.True(t, srv.ConduitGrantRingShared())
		for _, mode := range []string{config.ConduitPeerAuthOIDC, config.ConduitPeerAuthHMAC} {
			cfg := &config.GlobalConfig{}
			cfg.Hub.HA = true
			cfg.Database.Driver = "postgres"
			cfg.Hub.Conduit.PeerAuth = mode
			cfg.Hub.Conduit.PeerServiceAccounts = []string{"hub@p.iam.gserviceaccount.com"}
			err := run(t, srv, cfg)
			require.Error(t, err, mode)
			assert.Contains(t, err.Error(), "no shared signing secret", mode)
			assert.Contains(t, err.Error(), "hosted HA", mode)
		}
	})

	t.Run("hosted HA on Cloud Run refuses the in-process relay", func(t *testing.T) {
		resetServerFlags()
		hostedMode, enableHub = true, true
		t.Setenv("K_SERVICE", "scion-hub")
		t.Setenv("SCION_SERVER_SESSION_SECRET", "conduit-test-signing-secret-0123456789")
		srv := conduitHubServerWith(t, true, hub.ServerConfig{SharedSigningSecret: "conduit-test-signing-secret-0123456789"})
		require.True(t, srv.ConduitGrantRingShared())
		cfg := &config.GlobalConfig{}
		cfg.Hub.Conduit.PeerAuth = config.ConduitPeerAuthHMAC
		// A listen address that cannot open shows the check runs before it.
		cfg.Hub.Conduit.InternalListen = "256.0.0.1:1"
		err := run(t, srv, cfg)
		require.Error(t, err)
		assert.ErrorIs(t, err, errConduitRelayOnCloudRun)
		assert.Contains(t, err.Error(), "hosted HA")
		assert.Nil(t, srv.ConduitRelayFatal(), "no relay is running")
	})

	t.Run("hosted HA with a load-balanced advertise host fails", func(t *testing.T) {
		resetServerFlags()
		hostedMode, enableHub = true, true
		t.Setenv("K_SERVICE", "")
		t.Setenv("SCION_SERVER_SESSION_SECRET", "conduit-test-signing-secret-0123456789")
		srv := conduitHubServerWith(t, true, hub.ServerConfig{SharedSigningSecret: "conduit-test-signing-secret-0123456789"})
		for _, adv := range []string{"https://hub.example.com:9810", "https://scion-hub-abc123-uc.a.run.app"} {
			cfg := &config.GlobalConfig{}
			cfg.Hub.HA = true
			cfg.Database.Driver = "postgres"
			cfg.Hub.Conduit.PeerAuth = config.ConduitPeerAuthHMAC
			cfg.Hub.Conduit.InternalListen = "256.0.0.1:1"
			cfg.Hub.Conduit.InternalAdvertise = adv
			err := run(t, srv, cfg)
			require.Error(t, err, adv)
			assert.Contains(t, err.Error(), "internal_advertise", adv)
			assert.Contains(t, err.Error(), "hosted HA", adv)
		}
	})

	t.Run("outside HA a failed start releases the internal listener", func(t *testing.T) {
		resetServerFlags()
		enableHub = true
		t.Setenv("K_SERVICE", "")
		t.Setenv("SCION_SERVER_SESSION_SECRET", "conduit-test-signing-secret-0123456789")
		probe, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		addr := probe.Addr().String()
		require.NoError(t, probe.Close())

		// This test store has no database client for the conduit
		// registry, so the relay start fails after the listener opened.
		srv := conduitHubServer(t, true)
		cfg := &config.GlobalConfig{}
		cfg.Hub.Conduit.PeerAuth = config.ConduitPeerAuthHMAC
		cfg.Hub.Conduit.InternalListen = addr
		require.NoError(t, run(t, srv, cfg))
		require.Nil(t, srv.ConduitRelayFatal(), "the relay did not start")
		ln, err := net.Listen("tcp", addr)
		require.NoError(t, err, "the internal listen port was released")
		require.NoError(t, ln.Close())
	})

	t.Run("outside HA a failure is logged, not fatal", func(t *testing.T) {
		resetServerFlags()
		enableHub = true
		t.Setenv("SCION_SERVER_SESSION_SECRET", "conduit-test-signing-secret-0123456789")
		cfg := &config.GlobalConfig{}
		cfg.Hub.Conduit.PeerAuth = config.ConduitPeerAuthHMAC
		cfg.Hub.Conduit.InternalAdvertise = "http://10.0.0.5:9810" // without internal_listen
		srv := conduitHubServer(t, true)
		assert.NoError(t, run(t, srv, cfg))
		assert.Nil(t, srv.ConduitRelayFatal(), "no relay is running")
	})
}

// TestStartConduitRelay_AdvertiseHostCheckOnlyInHA: the public-host rule
// applies only in hosted HA. A single-node hub on http://localhost may
// advertise https://localhost on its internal port; in hosted HA the same
// setting is refused.
func TestStartConduitRelay_AdvertiseHostCheckOnlyInHA(t *testing.T) {
	t.Cleanup(resetServerFlags)
	const hubEndpoint = "http://localhost:9810"
	tests := []struct {
		name      string
		requireHA bool
		advertise string
		wantErr   string // "" = the advertise check passes
	}{
		{name: "single node, localhost", advertise: "https://localhost:9811"},
		{name: "single node, cloud run host", advertise: "https://x.a.run.app"},
		{name: "hosted HA, public hub host", requireHA: true, advertise: "https://localhost:9811", wantErr: "public hub host"},
		{name: "hosted HA, cloud run host", requireHA: true, advertise: "https://x.a.run.app", wantErr: "Cloud Run host"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resetServerFlags()
			enableHub = true
			t.Setenv("K_SERVICE", "")
			t.Setenv("SCION_SERVER_SESSION_SECRET", "conduit-test-signing-secret-0123456789")
			srv := conduitHubServerWith(t, true, hub.ServerConfig{SharedSigningSecret: "conduit-test-signing-secret-0123456789"})
			require.True(t, srv.ConduitGrantRingShared())
			cfg := &config.GlobalConfig{}
			cfg.Hub.Conduit.PeerAuth = config.ConduitPeerAuthHMAC
			cfg.Hub.Conduit.InternalAdvertise = tt.advertise
			// A listen address that cannot open: past the advertise check,
			// startup stops at the listener.
			cfg.Hub.Conduit.InternalListen = "256.0.0.1:1"
			ctx, cancel := context.WithCancel(context.Background())
			var wg sync.WaitGroup
			t.Cleanup(func() { cancel(); wg.Wait() })
			err := startConduitRelay(ctx, cfg, srv, hubEndpoint, &wg, make(chan error, 1), tt.requireHA)
			require.Error(t, err)
			if tt.wantErr != "" {
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			assert.NotContains(t, err.Error(), "internal_advertise")
			assert.Contains(t, err.Error(), "256.0.0.1:1", "startup reached the listener")
		})
	}
}

func TestCheckConduitAdvertiseHost(t *testing.T) {
	tests := []struct {
		name, advertise, hub string
		wantErr              string
	}{
		{name: "unset", hub: "https://hub.example.com"},
		{name: "node address", advertise: "http://10.0.0.5:9810", hub: "https://hub.example.com"},
		{name: "internal name", advertise: "https://hub-0.hub.svc.cluster.local:9810", hub: "https://hub.example.com"},
		{name: "public hub host", advertise: "https://hub.example.com:9810", hub: "https://hub.example.com", wantErr: "public hub host"},
		{name: "public hub host, case and trailing dot", advertise: "http://HUB.example.com.:9810", hub: "https://hub.example.com/", wantErr: "public hub host"},
		{name: "cloud run host", advertise: "https://scion-hub-abc123-uc.a.run.app", hub: "https://hub.example.com", wantErr: "Cloud Run"},
		{name: "cloud run host, no hub endpoint", advertise: "https://x.run.app:443", wantErr: "Cloud Run"},
		{name: "run.app lookalike", advertise: "http://myrun.app.internal:9810", hub: "https://hub.example.com"},
		{name: "no hub endpoint", advertise: "http://10.0.0.5:9810"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkConduitAdvertiseHost(tt.advertise, tt.hub)
			if tt.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

// TestNewCommandBus_ConduitHA (C8): a Postgres command bus that cannot
// start is a startup error in hosted HA with hub.conduit on; otherwise the
// hub falls back to the no-op bus.
func TestNewCommandBus_ConduitHA(t *testing.T) {
	t.Cleanup(resetServerFlags)
	orig := startPostgresCommandBus
	t.Cleanup(func() { startPostgresCommandBus = orig })

	tests := []struct {
		name    string
		hosted  bool
		ha      bool
		conduit bool
		busErr  error
		wantErr bool
		wantBus hub.CommandBus
	}{
		{name: "hosted HA, conduit on, bus fails", hosted: true, ha: true, conduit: true, busErr: errors.New("listen refused"), wantErr: true},
		{name: "hosted HA, conduit off, bus fails", hosted: true, ha: true, busErr: errors.New("listen refused"), wantBus: hub.NoopCommandBus{}},
		{name: "single-node hosted postgres, conduit on, bus fails", hosted: true, ha: false, conduit: true, busErr: errors.New("listen refused"), wantBus: hub.NoopCommandBus{}},
		{name: "not hosted, conduit on, bus fails", conduit: true, busErr: errors.New("listen refused"), wantBus: hub.NoopCommandBus{}},
		{name: "hosted HA, conduit on, bus starts", hosted: true, ha: true, conduit: true, wantBus: fakeCommandBus{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resetServerFlags()
			hostedMode, enableHub = tt.hosted, true
			t.Setenv("K_SERVICE", "")
			startPostgresCommandBus = func(context.Context, string, func(string) bool, func(context.Context, string), *slog.Logger, ...hub.PostgresCommandBusOption) (hub.CommandBus, error) {
				if tt.busErr != nil {
					return nil, tt.busErr
				}
				return fakeCommandBus{}, nil
			}
			cfg := &config.GlobalConfig{}
			cfg.Hub.HA = tt.ha
			cfg.Database.Driver = "postgres"
			bus, err := newCommandBus(context.Background(), cfg, conduitHubServer(t, tt.conduit))
			if tt.wantErr {
				require.Error(t, err)
				assert.ErrorIs(t, err, tt.busErr)
				assert.Contains(t, err.Error(), "hosted HA")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantBus, bus)
		})
	}
}

// fakeCommandBus stands in for a started Postgres bus.
type fakeCommandBus struct{ hub.NoopCommandBus }

// TestBuildHubServerConfig_ConduitTCPAllowedPorts: tcp_allowed_ports
// reaches hub.ServerConfig.ConduitTCPAllowedPorts unchanged, and unset
// stays empty (the hub then allows exposed ports only; pinned in
// pkg/hub TestAuthorizeConduitTCPTarget_AllowedPortsSemantics).
func TestBuildHubServerConfig_ConduitTCPAllowedPorts(t *testing.T) {
	for name, ports := range map[string][]int{"unset": nil, "listed": {22, 8080}} {
		t.Run(name, func(t *testing.T) {
			cfg := config.DefaultGlobalConfig()
			cfg.Hub.Conduit.TCPAllowedPorts = ports
			sc := buildHubServerConfig(&cfg, "", "", nil, false, "", nil)
			assert.Equal(t, ports, sc.ConduitTCPAllowedPorts)
		})
	}
}

func TestBuildHubServerConfig_ConduitPolicy(t *testing.T) {
	cfg := config.DefaultGlobalConfig()
	assert.Zero(t, buildHubServerConfig(&cfg, "", "", nil, false, "", nil).ConduitPolicy)

	cfg.Hub.Conduit.DisableSSH = true
	cfg.Hub.Conduit.DenyPorts = []int{9999}
	cfg.Hub.Conduit.DisableSSHSocketForwarding = true
	want := conduit.Policy{DisableSSH: true, DenyPorts: []int{9999}, DisableSSHSocketForwarding: true}
	assert.Equal(t, want, buildHubServerConfig(&cfg, "", "", nil, false, "", nil).ConduitPolicy)
}

// TestBuildHubServerConfig_ConduitUserStreamAuthzMax: the hub receives the
// user stream interval, 8h when unset.
func TestBuildHubServerConfig_ConduitUserStreamAuthzMax(t *testing.T) {
	for name, tc := range map[string]struct {
		value string
		want  time.Duration
	}{"unset": {"", 8 * time.Hour}, "set": {"2h", 2 * time.Hour}} {
		t.Run(name, func(t *testing.T) {
			cfg := config.DefaultGlobalConfig()
			cfg.Hub.Conduit.StreamAuthzMax.User = tc.value
			sc := buildHubServerConfig(&cfg, "", "", nil, false, "", nil)
			assert.Equal(t, tc.want, sc.ConduitUserStreamAuthzMax)
		})
	}
}
