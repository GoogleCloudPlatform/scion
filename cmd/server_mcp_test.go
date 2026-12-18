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
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/transportauth"
)

func TestMCPDefaultDisabled(t *testing.T) {
	gc := config.DefaultGlobalConfig()
	if gc.MCP.Enabled {
		t.Fatal("expected DefaultGlobalConfig().MCP.Enabled to be false")
	}
}

func TestValidateMCPStartup(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	origOnGCE := transportauth.IsOnGCEFunc
	transportauth.IsOnGCEFunc = func() bool { return false }
	t.Cleanup(func() { transportauth.IsOnGCEFunc = origOnGCE })

	if err := validateMCPStartup(&config.GlobalConfig{}, false); err != nil {
		t.Fatalf("disabled MCP without hub should succeed, got: %v", err)
	}
	if err := validateMCPStartup(&config.GlobalConfig{MCP: config.MCPServerConfig{Enabled: true}}, true); err != nil {
		t.Fatalf("enabled MCP with hub should succeed, got: %v", err)
	}
	if err := validateMCPStartup(&config.GlobalConfig{MCP: config.MCPServerConfig{Enabled: true}}, false); err == nil {
		t.Fatal("expected error when MCP is enabled without hub and hub_endpoint is empty")
	}
	if err := validateMCPStartup(&config.GlobalConfig{MCP: config.MCPServerConfig{Enabled: true, HubEndpoint: "ftp://hub.example.com"}}, false); err == nil {
		t.Fatal("expected error when MCP standalone hub_endpoint has non-http(s) scheme")
	}
	if err := validateMCPStartup(&config.GlobalConfig{MCP: config.MCPServerConfig{Enabled: true, HubEndpoint: "https://hub.example.com"}}, false); err != nil {
		t.Fatalf("enabled MCP without hub and valid hub_endpoint should succeed, got: %v", err)
	}

	t.Run("standalone_refuses_transport_token_without_proxy_mode", func(t *testing.T) {
		t.Setenv("SCION_TRANSPORT_TOKEN", "eyJhbGciOiJSUzI1NiJ9.eyJleHAiOjQxMDI0NDQ4MDB9.sig")
		t.Setenv("SCION_TRANSPORT_MODE", "")
		if err := validateMCPStartup(&config.GlobalConfig{MCP: config.MCPServerConfig{Enabled: true, HubEndpoint: "https://hub.example.com"}}, false); err == nil {
			t.Fatal("expected error when transport auth is configured without SCION_TRANSPORT_MODE=iap|cloudrun_invoker")
		}
		t.Setenv("SCION_TRANSPORT_MODE", "iap")
		if err := validateMCPStartup(&config.GlobalConfig{MCP: config.MCPServerConfig{Enabled: true, HubEndpoint: "https://hub.example.com"}}, false); err != nil {
			t.Fatalf("expected success with SCION_TRANSPORT_MODE=iap, got: %v", err)
		}
	})

	t.Run("standalone_refuses_proxy_mode_without_resolvable_source", func(t *testing.T) {
		t.Setenv("SCION_TRANSPORT_MODE", "iap")
		t.Setenv("SCION_TRANSPORT_TOKEN", "")
		t.Setenv("SCION_TRANSPORT_TOKEN_FILE", "")
		t.Setenv("SCION_TRANSPORT_AUDIENCE", "")
		t.Setenv("SCION_HUB_OIDC_AUDIENCE", "")
		if err := validateMCPStartup(&config.GlobalConfig{MCP: config.MCPServerConfig{Enabled: true, HubEndpoint: "https://hub.example.com"}}, false); err == nil {
			t.Fatal("expected error when SCION_TRANSPORT_MODE=iap is set with no resolvable transport token source")
		}
	})

	t.Run("resolveStandaloneMCPStartup_returns_reusable_transport_auth", func(t *testing.T) {
		const tok = "eyJhbGciOiJSUzI1NiJ9.eyJleHAiOjQxMDI0NDQ4MDB9.sig"
		t.Setenv("SCION_TRANSPORT_TOKEN", tok)
		t.Setenv("SCION_TRANSPORT_MODE", "iap")
		sc, err := resolveStandaloneMCPStartup(&config.GlobalConfig{
			MCP: config.MCPServerConfig{Enabled: true, HubEndpoint: "https://hub.example.com/"},
		}, false)
		if err != nil {
			t.Fatalf("resolveStandaloneMCPStartup: %v", err)
		}
		if sc == nil || sc.hubEndpoint != "https://hub.example.com" || sc.transportAuthSrc == nil || sc.transportAuthMode != transportauth.HeaderProxyAuthorization {
			t.Fatalf("unexpected standaloneMCPStartupConfig: %+v", sc)
		}
	})
}

func TestWarnIfPlaintextNonLoopbackHubEndpoint(t *testing.T) {
	cases := []struct {
		endpoint string
		wantWarn bool
	}{
		{"https://hub.example.com", false},
		{"https://scion-hub.scion.svc.cluster.local:8443", false},
		{"http://127.0.0.1:8080", false},
		{"http://localhost:8080", false},
		{"http://[::1]:8080", false},
		{"http://scion-hub.scion.svc.cluster.local:8080", true},
		{"http://10.0.0.5:8080", true},
		{"HTTP://hub.example.com:8080", true},
	}
	for _, tc := range cases {
		t.Run(tc.endpoint, func(t *testing.T) {
			var got string
			warnIfPlaintextNonLoopbackHubEndpoint(tc.endpoint, func(format string, args ...any) {
				got = fmt.Sprintf(format, args...)
			})
			if tc.wantWarn && got == "" {
				t.Fatalf("endpoint %q: expected startup warning for plaintext non-loopback http://, got none", tc.endpoint)
			}
			if !tc.wantWarn && got != "" {
				t.Fatalf("endpoint %q: unexpected startup warning: %q", tc.endpoint, got)
			}
			if tc.wantWarn && !strings.Contains(got, "plaintext http://") {
				t.Fatalf("endpoint %q: warning %q missing plaintext http:// explanation", tc.endpoint, got)
			}
		})
	}
}

func TestV1ServerMCPRoundTrip(t *testing.T) {
	v1 := &config.V1ServerConfig{
		MCP: &config.V1ServerMCPConfig{
			Enabled:                true,
			Host:                   "127.0.0.1",
			Port:                   9821,
			Path:                   "/custom-mcp",
			PublicURL:              "https://mcp.example.com",
			HubEndpoint:            "https://hub.example.com",
			AllowedOrigins:         []string{"https://app.example.com"},
			MaxStreamsPerPrincipal: 12,
			StreamWait:             "45s",
		},
	}

	gc := config.ConvertV1ServerToGlobalConfig(v1)
	if !gc.MCP.Enabled || gc.MCP.Host != "127.0.0.1" || gc.MCP.Port != 9821 || gc.MCP.Path != "/custom-mcp" {
		t.Fatalf("unexpected GlobalConfig.MCP: %+v", gc.MCP)
	}
	if gc.MCP.PublicURL != "https://mcp.example.com" || gc.MCP.HubEndpoint != "https://hub.example.com" {
		t.Fatalf("unexpected URLs: %+v", gc.MCP)
	}
	if gc.MCP.MaxStreamsPerPrincipal != 12 || gc.MCP.StreamWait != 45*time.Second {
		t.Fatalf("unexpected stream settings: %+v", gc.MCP)
	}
	if len(gc.MCP.AllowedOrigins) != 1 || gc.MCP.AllowedOrigins[0] != "https://app.example.com" {
		t.Fatalf("unexpected AllowedOrigins: %+v", gc.MCP.AllowedOrigins)
	}

	back := config.ConvertGlobalToV1ServerConfig(gc)
	if back.MCP == nil {
		t.Fatal("expected back.MCP to be non-nil")
	}
	if !back.MCP.Enabled || back.MCP.Port != 9821 || back.MCP.StreamWait != "45s" {
		t.Fatalf("unexpected round-tripped V1ServerMCPConfig: %+v", back.MCP)
	}
}

func TestLoadGlobalConfig_MCPStreamWaitValidation(t *testing.T) {
	t.Run("rejects_unparseable_stream_wait", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("HOME", dir)
		scionDir := filepath.Join(dir, ".scion")
		if err := os.MkdirAll(scionDir, 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		yaml := "schema_version: \"1\"\nserver:\n  mcp:\n    enabled: true\n    stream_wait: \"not-a-duration\"\n"
		if err := os.WriteFile(filepath.Join(scionDir, "settings.yaml"), []byte(yaml), 0o600); err != nil {
			t.Fatalf("write settings.yaml: %v", err)
		}
		_, err := config.LoadGlobalConfig(scionDir)
		if err == nil {
			t.Fatal("expected error for unparseable server.mcp.stream_wait")
		}
		if !strings.Contains(err.Error(), "stream_wait") {
			t.Fatalf("expected error mentioning stream_wait, got: %v", err)
		}
	})

	t.Run("rejects_non_positive_above_55s_stream_wait_and_negative_max_streams", func(t *testing.T) {
		if err := config.ValidateV1MCPConfig(&config.V1ServerMCPConfig{StreamWait: "0s"}); err == nil {
			t.Fatal("expected error for stream_wait=0s")
		}
		if err := config.ValidateV1MCPConfig(&config.V1ServerMCPConfig{StreamWait: "-5s"}); err == nil {
			t.Fatal("expected error for stream_wait=-5s")
		}
		if err := config.ValidateV1MCPConfig(&config.V1ServerMCPConfig{StreamWait: "56s"}); err == nil {
			t.Fatal("expected error for stream_wait=56s (> 55s Hub maximum)")
		}
		if err := config.ValidateV1MCPConfig(&config.V1ServerMCPConfig{MaxStreamsPerPrincipal: -1}); err == nil {
			t.Fatal("expected error for negative max_streams_per_principal")
		}
		if err := config.ValidateV1MCPConfig(&config.V1ServerMCPConfig{StreamWait: "55s", MaxStreamsPerPrincipal: 8}); err != nil {
			t.Fatalf("valid MCP config (55s) rejected: %v", err)
		}
	})

	t.Run("legacy_server_yaml_runs_mcp_validation", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("HOME", dir)
		scionDir := filepath.Join(dir, ".scion")
		if err := os.MkdirAll(scionDir, 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		// Legacy server.yaml (no settings.yaml) with stream_wait > 55s.
		legacyYAML := "mcp:\n  enabled: true\n  streamWait: 60s\n"
		if err := os.WriteFile(filepath.Join(scionDir, "server.yaml"), []byte(legacyYAML), 0o600); err != nil {
			t.Fatalf("write server.yaml: %v", err)
		}
		_, err := config.LoadGlobalConfig(scionDir)
		if err == nil || !strings.Contains(err.Error(), "stream_wait") {
			t.Fatalf("legacy server.yaml with streamWait=60s: err = %v, want stream_wait validation error", err)
		}
	})
}

// TestEmbeddedMCPStop_BoundedWithoutDeadline covers R3:
// when neither teardown ctx nor httpDrainContext has a deadline (default config
// with no shutdown_grace), waitBeforeHubTeardown must still return within its
// fallback bound rather than blocking Hub teardown forever.
func TestEmbeddedMCPStop_BoundedWithoutDeadline(t *testing.T) {
	mcpStop := &embeddedMCPStop{
		stopped:  make(chan struct{}),
		fallback: 120 * time.Millisecond,
	}
	mcpStop.markStarted()

	unboundedDrain := func(parent context.Context) (context.Context, context.CancelFunc) {
		return parent, func() {}
	}
	start := time.Now()
	mcpStop.waitBeforeHubTeardown(context.Background(), unboundedDrain)
	elapsed := time.Since(start)
	if elapsed < 80*time.Millisecond || elapsed > 2*time.Second {
		t.Fatalf("waitBeforeHubTeardown elapsed = %s, want ~120ms fallback bound", elapsed)
	}
}

// TestComposeBeforeHTTPDrain_OrdersBrokerThenMCPBeforeHubTeardown tests the
// real BeforeHTTPDrain composition used by runServerStart: broker drain runs
// first, then MCP drain is awaited before BeforeHTTPDrain returns to let Hub
// teardown proceed.
func TestComposeBeforeHTTPDrain_OrdersBrokerThenMCPBeforeHubTeardown(t *testing.T) {
	var events []string
	mcpStop := newEmbeddedMCPStop()
	mcpStop.markStarted()

	brokerDrain := func(_ context.Context) {
		events = append(events, "broker_drained")
		go func() {
			time.Sleep(40 * time.Millisecond)
			events = append(events, "mcp_drained")
			mcpStop.markStopped()
		}()
	}

	hook := composeBeforeHTTPDrain(brokerDrain, mcpStop, func(parent context.Context) (context.Context, context.CancelFunc) {
		return context.WithTimeout(parent, 2*time.Second)
	}, nil)
	hook(context.Background())
	events = append(events, "hub_teardown")

	want := "broker_drained,mcp_drained,hub_teardown"
	if got := strings.Join(events, ","); got != want {
		t.Fatalf("drain order = %q, want %q", got, want)
	}
}

func TestApplyStartupMCPLayer1_SnapshotOverridesAndClearsFileValues(t *testing.T) {
	t.Run("db_clear_overrides_nonempty_file_values", func(t *testing.T) {
		cfg := &config.GlobalConfig{
			MCP: config.MCPServerConfig{
				Enabled:                true,
				Host:                   "127.0.0.1",
				Port:                   9821,
				Path:                   "/custom",
				PublicURL:              "https://old.example.com",
				AllowedOrigins:         []string{"https://old-origin.example.com"},
				MaxStreamsPerPrincipal: 16,
				StreamWait:             45 * time.Second,
			},
		}
		// Merged snapshot where DB cleared all Layer-1 MCP fields.
		applyStartupMCPLayer1(cfg, hub.Layer1Snapshot{}, false)

		if cfg.MCP.Enabled {
			t.Errorf("Enabled = true, want false when cleared in snapshot")
		}
		if cfg.MCP.Path != "" {
			t.Errorf("Path = %q, want empty when cleared in snapshot", cfg.MCP.Path)
		}
		if cfg.MCP.PublicURL != "" {
			t.Errorf("PublicURL = %q, want empty when cleared in snapshot", cfg.MCP.PublicURL)
		}
		if len(cfg.MCP.AllowedOrigins) != 0 {
			t.Errorf("AllowedOrigins = %v, want empty when cleared in snapshot", cfg.MCP.AllowedOrigins)
		}
		if cfg.MCP.MaxStreamsPerPrincipal != 0 {
			t.Errorf("MaxStreamsPerPrincipal = %d, want 0 when cleared in snapshot", cfg.MCP.MaxStreamsPerPrincipal)
		}
		if cfg.MCP.StreamWait != 0 {
			t.Errorf("StreamWait = %s, want 0 when cleared in snapshot", cfg.MCP.StreamWait)
		}
		// Layer-0 bind settings remain untouched.
		if cfg.MCP.Host != "127.0.0.1" || cfg.MCP.Port != 9821 {
			t.Errorf("Layer-0 Host/Port mutated: %s:%d", cfg.MCP.Host, cfg.MCP.Port)
		}
	})

	t.Run("enable_mcp_flag_retains_precedence", func(t *testing.T) {
		disabled := false
		maxStreams := 12
		cfg := &config.GlobalConfig{
			MCP: config.MCPServerConfig{
				Enabled: true,
			},
		}
		applyStartupMCPLayer1(cfg, hub.Layer1Snapshot{
			MCPEnabled:                &disabled,
			MCPPath:                   "/v2",
			MCPPublicURL:              "https://mcp.example.com",
			MCPAllowedOrigins:         []string{"https://app.example.com"},
			MCPMaxStreamsPerPrincipal: &maxStreams,
			MCPStreamWait:             "20s",
		}, true)

		if !cfg.MCP.Enabled {
			t.Errorf("Enabled = false, want true when --enable-mcp flag is explicitly set")
		}
		if cfg.MCP.Path != "/v2" || cfg.MCP.PublicURL != "https://mcp.example.com" {
			t.Errorf("unexpected Path/PublicURL: %q / %q", cfg.MCP.Path, cfg.MCP.PublicURL)
		}
		if len(cfg.MCP.AllowedOrigins) != 1 || cfg.MCP.AllowedOrigins[0] != "https://app.example.com" {
			t.Errorf("AllowedOrigins = %v, want [https://app.example.com]", cfg.MCP.AllowedOrigins)
		}
		if cfg.MCP.MaxStreamsPerPrincipal != 12 || cfg.MCP.StreamWait != 20*time.Second {
			t.Errorf("unexpected MaxStreams/StreamWait: %d / %s", cfg.MCP.MaxStreamsPerPrincipal, cfg.MCP.StreamWait)
		}
	})
}
