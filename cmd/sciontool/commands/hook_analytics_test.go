/*
Copyright 2026 The Scion Authors.
*/

package commands

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/hooks"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/telemetry"
)

// The hook producer resolves the Hub outbox from the agent home (its HOME),
// the same directory init passes to the pipeline (telemetry.HubAnalyticsOutboxDirFor
// of the resolved agent home), and does no I/O until a usage event is
// recorded.
func TestHookUsageAnalyticsLazyAgentHomeOutbox(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SCION_USAGE_SOURCE", "hooks")
	t.Setenv(telemetry.EnvUsageHubIngest, "1")
	cfg := &telemetry.Config{Enabled: true, CloudEnabled: false}
	if !telemetry.AnalyticsEnabledForHooks(cfg) {
		t.Fatal("fixture config must enable hook analytics when SCION_USAGE_HUB_INGEST=1")
	}
	a := hookUsageAnalytics(cfg)
	if a == nil {
		t.Fatal("hook analytics disabled when SCION_USAGE_HUB_INGEST=1 with SCION_USAGE_SOURCE=hooks")
	}
	dir := telemetry.HubAnalyticsOutboxDirFor(home)
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("hookUsageAnalytics must not touch the outbox before a usage event")
	}
	if a.Outbox() != nil {
		t.Error("hook Outbox() should be nil when Hub outbox is not marked active on disk")
	}

	// Mark Hub outbox active on disk (as sciontool init does): Outbox() now opens it.
	if _, err := telemetry.OpenAnalyticsOutbox(dir); err != nil {
		t.Fatalf("OpenAnalyticsOutbox: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "active"), []byte("1\n"), 0o600); err != nil {
		t.Fatalf("write active marker: %v", err)
	}
	if got := a.Outbox().Dir(); got != filepath.Join(home, ".scion", telemetry.HubAnalyticsOutboxDirName) || got != dir {
		t.Errorf("hook outbox = %q, want the agent home's %q", got, dir)
	}

	t.Setenv("SCION_USAGE_SOURCE", "native")
	if hookUsageAnalytics(cfg) != nil {
		t.Error("hook analytics must be off unless SCION_USAGE_SOURCE=hooks or sqlite_native")
	}
}

func TestHookUsageAnalytics_DisabledWithoutHubIngest(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SCION_USAGE_SOURCE", "hooks")
	t.Setenv(telemetry.EnvUsageHubIngest, "0")

	// Even when GCP cloud export is configured, container-direct Cloud Logging
	// usage export is retired so hook analytics is disabled without Hub ingest.
	gcpCfg := &telemetry.Config{Enabled: true, CloudEnabled: true, CloudProvider: "gcp", ProjectID: "p"}
	if telemetry.AnalyticsEnabledForHooks(gcpCfg) {
		t.Fatal("AnalyticsEnabledForHooks = true without SCION_USAGE_HUB_INGEST=1, want false")
	}
	if a := hookUsageAnalytics(gcpCfg); a != nil {
		t.Error("hookUsageAnalytics returned non-nil without Hub usage ingest")
	}
	if _, err := os.Stat(telemetry.HubAnalyticsOutboxDirFor(home)); !os.IsNotExist(err) {
		t.Error("hookUsageAnalytics must not create Hub outbox when disabled")
	}
}

// TestRunHookTelemetry_CreatesMuseTurnUsageStateFile exercises the production
// wiring in runHookTelemetry (hook.go): with HOME set to a temp dir, one
// muse-code model-end event must create $HOME/.scion/muse-turn-usage.json so
// subsequent steps compute per-step deltas instead of failing closed.
func TestRunHookTelemetry_CreatesMuseTurnUsageStateFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SCION_TELEMETRY_ENABLED", "true")
	t.Setenv("SCION_HARNESS", "muse-code")
	t.Setenv("SCION_USAGE_SOURCE", "hooks")
	t.Setenv("SCION_TELEMETRY_CLOUD_ENABLED", "false")
	t.Setenv("SCION_OTEL_ENDPOINT", "")

	ev := &hooks.Event{
		Name:    hooks.EventModelEnd,
		RawName: "PostLLMCall",
		Dialect: "muse-code",
		Data: hooks.EventData{
			SessionID:          "sess-wire-1",
			Model:              "muse-spark",
			InputTokens:        600,
			OutputTokens:       120,
			CachedTokens:       200,
			ReasoningTokens:    40,
			InputTokensDerived: true,
			Raw: map[string]interface{}{
				"turn_id":     "turn-wire-1",
				"request_id":  "turn-wire-1:0:1",
				"response_id": "resp_wire_0",
			},
		},
	}

	runHookTelemetry(context.Background(), ev, nil)

	statePath := filepath.Join(home, ".scion", "muse-turn-usage.json")
	raw, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("expected muse turn usage state file at %s: %v", statePath, err)
	}
	if !strings.Contains(string(raw), "sess-wire-1:turn-wire-1") {
		t.Errorf("state file %s = %s, want entry for sess-wire-1:turn-wire-1", statePath, raw)
	}
}

func TestHookUsageAnalytics_UsageSourcesTable(t *testing.T) {
	gcpCfg := &telemetry.Config{Enabled: true, CloudEnabled: true, CloudProvider: "gcp", ProjectID: "p"}
	hubOnlyCfg := &telemetry.Config{Enabled: true, CloudEnabled: false}

	cases := []struct {
		name       string
		source     string
		hubIngest  string
		cfg        *telemetry.Config
		wantNonNil bool
	}{
		{name: "hooks_hub_ingest", source: "hooks", hubIngest: "1", cfg: hubOnlyCfg, wantNonNil: true},
		{name: "hooks_gcp_without_hub_ingest", source: "hooks", cfg: gcpCfg, wantNonNil: false},
		{name: "sqlite_native_hub_ingest", source: "sqlite_native", hubIngest: "1", cfg: hubOnlyCfg, wantNonNil: true},
		{name: "sqlite_native_gcp_without_hub_ingest", source: "sqlite_native", cfg: gcpCfg, wantNonNil: false},
		{name: "native_rejected", source: "native", hubIngest: "1", cfg: hubOnlyCfg, wantNonNil: false},
		{name: "empty_rejected", source: "", hubIngest: "1", cfg: hubOnlyCfg, wantNonNil: false},
		{name: "unknown_rejected", source: "other", hubIngest: "1", cfg: hubOnlyCfg, wantNonNil: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("SCION_USAGE_SOURCE", tc.source)
			t.Setenv(telemetry.EnvUsageHubIngest, tc.hubIngest)

			got := hookUsageAnalytics(tc.cfg)
			if (got != nil) != tc.wantNonNil {
				t.Fatalf("hookUsageAnalytics(source=%q) = %v, wantNonNil=%v", tc.source, got, tc.wantNonNil)
			}
			// Must remain lazy and never create outbox dirs before an event is recorded.
			if _, err := os.Stat(telemetry.HubAnalyticsOutboxDirFor(home)); !os.IsNotExist(err) {
				t.Error("hookUsageAnalytics must not create Hub outbox dir eagerly")
			}
		})
	}
}

func TestMinimalEnv_AdvertisesSQLiteNativeUsageSource(t *testing.T) {
	home := t.TempDir()
	m := &containerProvisionManifest{
		AgentName:        "agent-test",
		AgentHome:        home,
		AgentWorkspace:   filepath.Join(home, "workspace"),
		HarnessBundleDir: filepath.Join(home, "bundle"),
	}
	m.HarnessConfig.Harness = "antigravity"

	env := minimalEnv(home, m)
	var found string
	for _, entry := range env {
		if strings.HasPrefix(entry, "SCION_USAGE_SOURCES_SUPPORTED=") {
			found = strings.TrimPrefix(entry, "SCION_USAGE_SOURCES_SUPPORTED=")
			break
		}
	}
	if found == "" {
		t.Fatal("minimalEnv did not set SCION_USAGE_SOURCES_SUPPORTED")
	}
	hasSQLiteNative := false
	for _, tok := range strings.Split(found, ",") {
		if tok == "sqlite_native" {
			hasSQLiteNative = true
			break
		}
	}
	if !hasSQLiteNative {
		t.Fatalf("SCION_USAGE_SOURCES_SUPPORTED = %q, want it to include sqlite_native", found)
	}
}
