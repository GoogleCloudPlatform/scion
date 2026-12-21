/*
Copyright 2026 The Scion Authors.
*/

package telemetry

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
)

func scrubTelemetryEnvForStagedTest(t *testing.T) {
	t.Helper()
	t.Cleanup(SetTelemetryTestSandboxed())
	t.Setenv("HOME", t.TempDir())
	for _, k := range []string{
		EnvEnabled,
		EnvCloudEnabled,
		EnvEndpoint,
		EnvProtocol,
		EnvInsecure,
		EnvSkipTLSVerify,
		EnvCAFile,
		EnvCertFile,
		EnvKeyFile,
		EnvHeaders,
		EnvGRPCPort,
		EnvHTTPPort,
		EnvFilterExclude,
		EnvFilterInclude,
		EnvRedactFields,
		EnvHashFields,
		EnvProjectID,
		EnvGCPCredentials,
		EnvCloudProvider,
		EnvMetricsDebug,
		EnvMetadataMode,
		EnvUsageHubIngest,
		"SCION_USAGE_SOURCE",
	} {
		t.Setenv(k, "")
		_ = os.Unsetenv(k)
	}
}

func TestLoadConfigWithEnv_StagedSecretsReachConfigWithoutMutatingProcessEnv(t *testing.T) {
	scrubTelemetryEnvForStagedTest(t)

	const authCanary = "Bearer staged-secret-canary-4773"
	staged := map[string]string{
		EnvEnabled:       "true",
		EnvCloudEnabled:  "true",
		EnvEndpoint:      "staged-collector.internal:4317",
		EnvProtocol:      "grpc",
		EnvInsecure:      "true",
		EnvHeaders:       `{"Authorization":"` + authCanary + `","X-API-Key":"staged-key-4773"}`,
		EnvGRPCPort:      "14317",
		EnvHTTPPort:      "14318",
		EnvProjectID:     "staged-project-4773",
		EnvFilterExclude: "custom.excluded",
		EnvRedactFields:  "secret_field",
		EnvHashFields:    "user_id",
		EnvMetricsDebug:  "true",
	}

	cfg := LoadConfigWithEnv(staged)
	if !cfg.Enabled {
		t.Fatal("Enabled = false, want true")
	}
	if !cfg.CloudEnabled || !cfg.CloudEnabledExplicit {
		t.Errorf("CloudEnabled=%v CloudEnabledExplicit=%v, want true/true", cfg.CloudEnabled, cfg.CloudEnabledExplicit)
	}
	if cfg.Endpoint != "staged-collector.internal:4317" {
		t.Errorf("Endpoint = %q, want staged-collector.internal:4317", cfg.Endpoint)
	}
	if cfg.Protocol != "grpc" || !cfg.Insecure {
		t.Errorf("Protocol=%q Insecure=%v, want grpc/true", cfg.Protocol, cfg.Insecure)
	}
	if cfg.headersErr != nil {
		t.Fatalf("unexpected headersErr: %v", cfg.headersErr)
	}
	if got := cfg.Headers["Authorization"]; got != authCanary {
		t.Errorf("Headers[Authorization] = %q, want %q", got, authCanary)
	}
	if got := cfg.Headers["X-API-Key"]; got != "staged-key-4773" {
		t.Errorf("Headers[X-API-Key] = %q, want staged-key-4773", got)
	}
	if cfg.GRPCPort != 14317 || cfg.HTTPPort != 14318 {
		t.Errorf("ports = (%d, %d), want (14317, 14318)", cfg.GRPCPort, cfg.HTTPPort)
	}
	if cfg.ProjectID != "staged-project-4773" {
		t.Errorf("ProjectID = %q, want staged-project-4773", cfg.ProjectID)
	}
	if len(cfg.Filter.Exclude) != 1 || cfg.Filter.Exclude[0] != "custom.excluded" {
		t.Errorf("Filter.Exclude = %v, want [custom.excluded]", cfg.Filter.Exclude)
	}
	if len(cfg.Redaction.Redact) != 1 || cfg.Redaction.Redact[0] != "secret_field" {
		t.Errorf("Redaction.Redact = %v, want [secret_field]", cfg.Redaction.Redact)
	}
	if len(cfg.Redaction.Hash) != 1 || cfg.Redaction.Hash[0] != "user_id" {
		t.Errorf("Redaction.Hash = %v, want [user_id]", cfg.Redaction.Hash)
	}
	if !cfg.MetricsDebug {
		t.Error("MetricsDebug = false, want true")
	}

	// Verify process environment was never mutated.
	for key := range staged {
		if _, present := os.LookupEnv(key); present {
			t.Errorf("staged key %s leaked into process environment", key)
		}
	}
	for _, entry := range os.Environ() {
		if strings.Contains(entry, authCanary) || strings.Contains(entry, "staged-key-4773") {
			t.Errorf("staged secret value leaked into os.Environ(): %q", entry)
		}
	}
}

func TestLoadConfigWithEnv_PrecedenceStagedOverridesLowerProcessEnv(t *testing.T) {
	scrubTelemetryEnvForStagedTest(t)

	// Lower-precedence values in PID 1's environment (e.g. image ENV or
	// harness template defaults) must be overridden by staged env secrets,
	// while non-overlaid keys continue to come from PID 1's environment.
	t.Setenv(EnvCloudEnabled, "false")
	t.Setenv(EnvEndpoint, "lower-endpoint:4317")
	t.Setenv(EnvHeaders, `{"Authorization":"Bearer lower-token"}`)
	t.Setenv(EnvCAFile, "/lower/ca.pem")
	t.Setenv(EnvProjectID, "lower-project")
	t.Setenv(EnvMetadataMode, "assign")

	cfg := LoadConfigWithEnv(map[string]string{
		EnvCloudEnabled: "true",
		EnvHeaders:      `{"Authorization":"Bearer staged-wins-4773"}`,
		EnvCAFile:       "", // explicitly empty secret masks lower-precedence env
		EnvProjectID:    "staged-project",
	})

	if !cfg.CloudEnabled || !cfg.CloudEnabledExplicit {
		t.Errorf("CloudEnabled=%v CloudEnabledExplicit=%v, want true/true", cfg.CloudEnabled, cfg.CloudEnabledExplicit)
	}
	if cfg.Endpoint != "lower-endpoint:4317" {
		t.Errorf("non-overlaid Endpoint = %q, want lower-endpoint:4317", cfg.Endpoint)
	}
	if got := cfg.Headers["Authorization"]; got != "Bearer staged-wins-4773" {
		t.Errorf("Headers[Authorization] = %q, want Bearer staged-wins-4773", got)
	}
	if cfg.CAFile != "" {
		t.Errorf("CAFile = %q, want empty (staged empty entry must mask lower env)", cfg.CAFile)
	}
	if cfg.ProjectID != "staged-project" {
		t.Errorf("ProjectID = %q, want staged-project", cfg.ProjectID)
	}
	if cfg.MetadataMode != "assign" {
		t.Errorf("non-overlaid MetadataMode = %q, want assign", cfg.MetadataMode)
	}

	// Process environment must still hold its original pre-call values.
	if got := os.Getenv(EnvHeaders); got != `{"Authorization":"Bearer lower-token"}` {
		t.Errorf("os.Getenv(%s) mutated to %q", EnvHeaders, got)
	}
	if got := os.Getenv(EnvProjectID); got != "lower-project" {
		t.Errorf("os.Getenv(%s) mutated to %q", EnvProjectID, got)
	}
}

func TestLoadConfigFromLookup_NilDefaultsToProcessEnv(t *testing.T) {
	scrubTelemetryEnvForStagedTest(t)
	t.Setenv(EnvEndpoint, "process-env-collector:4317")

	cfg := LoadConfigFromLookup(nil)
	if cfg.Endpoint != "process-env-collector:4317" {
		t.Errorf("LoadConfigFromLookup(nil).Endpoint = %q, want process-env-collector:4317", cfg.Endpoint)
	}
}

func TestNewWithEnv_DisabledViaStagedEnvReturnsNil(t *testing.T) {
	scrubTelemetryEnvForStagedTest(t)
	t.Setenv(EnvEnabled, "true")

	if p := NewWithEnv(map[string]string{EnvEnabled: "false"}); p != nil {
		t.Fatal("NewWithEnv(SCION_TELEMETRY_ENABLED=false) != nil, want nil")
	}
	if got := os.Getenv(EnvEnabled); got != "true" {
		t.Errorf("os.Getenv(%s) mutated to %q, want true", EnvEnabled, got)
	}
}

func TestNewWithEnv_ExportsStagedOTELHeadersAndResourceWithoutMutatingProcessEnv(t *testing.T) {
	scrubTelemetryEnvForStagedTest(t)

	addr, collector := startHeaderCapturingCollector(t)
	t.Setenv("SCION_USAGE_SOURCE", "")

	const tokenCanary = "Bearer staged-pipeline-token-4773"
	staged := map[string]string{
		EnvEnabled:      "true",
		EnvCloudEnabled: "true",
		EnvEndpoint:     addr,
		EnvProtocol:     "grpc",
		EnvInsecure:     "true",
		EnvHeaders:      `{"Authorization":"` + tokenCanary + `","X-Tenant":"staged-tenant"}`,
		EnvGRPCPort:     "0",
		EnvHTTPPort:     "0",
		EnvProjectID:    "staged-gcp-proj",
	}

	pipeline := NewWithEnv(staged)
	if pipeline == nil {
		t.Fatal("NewWithEnv() = nil, want non-nil pipeline")
	}

	ctx := context.Background()
	if err := pipeline.Start(ctx); err != nil {
		t.Fatalf("pipeline.Start: %v", err)
	}

	// Verify loopback providers inherit staged SCION_GCP_PROJECT_ID without
	// mutating os.Environ().
	res, err := buildResourceWithConfig(ctx, pipeline.Config())
	if err != nil {
		t.Fatalf("buildResourceWithConfig: %v", err)
	}
	if val, ok := res.Set().Value(attribute.Key("gcp.project_id")); !ok || val.AsString() != "staged-gcp-proj" {
		t.Errorf("resource gcp.project_id = (%v, %v), want staged-gcp-proj", val, ok)
	}

	providers, err := NewProviders(ctx, pipeline.Config(), false)
	if err != nil {
		t.Fatalf("NewProviders: %v", err)
	}
	_, span := providers.TracerProvider.Tracer("staged-env-test").Start(ctx, "staged-header-probe")
	span.End()

	shutCtx, shutCancel := context.WithTimeout(ctx, 5*time.Second)
	defer shutCancel()
	if err := providers.Shutdown(shutCtx); err != nil {
		t.Fatalf("providers.Shutdown: %v", err)
	}
	if err := pipeline.Stop(shutCtx); err != nil {
		t.Fatalf("pipeline.Stop: %v", err)
	}

	collector.mu.Lock()
	defer collector.mu.Unlock()
	assertMetadataHasHeaders(t, "trace", collector.traceMD, map[string]string{
		"authorization": tokenCanary,
		"x-tenant":      "staged-tenant",
	})

	// Process environment must stay clean.
	for _, k := range []string{EnvHeaders, EnvEndpoint, EnvProjectID} {
		if _, present := os.LookupEnv(k); present {
			t.Errorf("%s leaked into process environment", k)
		}
	}
	for _, entry := range os.Environ() {
		if strings.Contains(entry, tokenCanary) {
			t.Errorf("staged OTLP auth token leaked into os.Environ(): %q", entry)
		}
	}
}

func TestNewWithEnv_StagedGCPCredentialsDoesNotWarnWellKnownFallback(t *testing.T) {
	scrubTelemetryEnvForStagedTest(t)

	credPath := filepath.Join(t.TempDir(), "sa-creds.json")
	if err := os.WriteFile(credPath, []byte(`{"type":"service_account","project_id":"staged-sa-proj"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	// Stage SCION_OTEL_GCP_CREDENTIALS via overlay while keeping it absent from os.Environ().
	cfg := LoadConfigWithEnv(map[string]string{
		EnvGCPCredentials: credPath,
	})
	if cfg.GCPCredentialsFile != credPath {
		t.Fatalf("GCPCredentialsFile = %q, want %q", cfg.GCPCredentialsFile, credPath)
	}
	if cfg.gcpCredentialsFromFallback {
		t.Error("gcpCredentialsFromFallback = true for staged SCION_OTEL_GCP_CREDENTIALS, want false")
	}
	if cfg.CloudProvider != "gcp" {
		t.Errorf("CloudProvider = %q, want gcp", cfg.CloudProvider)
	}
	if cfg.ProjectID != "staged-sa-proj" {
		t.Errorf("ProjectID = %q, want staged-sa-proj", cfg.ProjectID)
	}
	if _, present := os.LookupEnv(EnvGCPCredentials); present {
		t.Errorf("%s leaked into process environment", EnvGCPCredentials)
	}

	// Verify Pipeline.Start logs source=env (not well-known-path) and emits no fallback warning.
	// Disable cloud export so Start does not attempt real GCP network dials with fake SA JSON.
	cfg.CloudEnabled = false
	cfg.GRPCPort = 0
	cfg.HTTPPort = 0
	t.Setenv("SCION_USAGE_SOURCE", "")

	var logBuf bytes.Buffer
	origLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(origLogger) })

	p := NewWithConfig(cfg)
	if err := p.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = p.Stop(stopCtx)

	logged := logBuf.String()
	if !strings.Contains(logged, "source=env") {
		t.Errorf("expected credential resolution log with source=env, got:\n%s", logged)
	}
	if strings.Contains(logged, "well-known-path") || strings.Contains(logged, "well-known path fallback") {
		t.Errorf("staged SCION_OTEL_GCP_CREDENTIALS should not report well-known fallback, got:\n%s", logged)
	}

	// Contrast: when SCION_OTEL_GCP_CREDENTIALS is absent everywhere and the
	// well-known file exists, gcpCredentialsFromFallback must be true.
	wellKnownDir := filepath.Join(os.Getenv("HOME"), ".scion")
	if err := os.MkdirAll(wellKnownDir, 0o755); err != nil {
		t.Fatal(err)
	}
	wellKnownPath := filepath.Join(wellKnownDir, "telemetry-gcp-credentials.json")
	if err := os.WriteFile(wellKnownPath, []byte(`{"type":"service_account","project_id":"wk-proj"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	wkCfg := LoadConfigWithEnv(nil)
	if wkCfg.GCPCredentialsFile != wellKnownPath {
		t.Fatalf("well-known GCPCredentialsFile = %q, want %q", wkCfg.GCPCredentialsFile, wellKnownPath)
	}
	if !wkCfg.gcpCredentialsFromFallback {
		t.Error("gcpCredentialsFromFallback = false for well-known path fallback, want true")
	}
}

func TestLoadConfigWithEnv_StagedGoogleApplicationCredentials(t *testing.T) {
	t.Run("gcp provider honors staged GOOGLE_APPLICATION_CREDENTIALS including block mode", func(t *testing.T) {
		scrubTelemetryEnvForStagedTest(t)
		t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "")
		_ = os.Unsetenv("GOOGLE_APPLICATION_CREDENTIALS")
		t.Setenv(EnvCloudProvider, "gcp")
		t.Setenv(EnvMetadataMode, "block")

		credPath := filepath.Join(t.TempDir(), "staged-adc.json")
		if err := os.WriteFile(credPath, []byte(`{"type":"service_account","project_id":"staged-adc-proj"}`), 0o600); err != nil {
			t.Fatal(err)
		}

		cfg := LoadConfigWithEnv(map[string]string{
			"GOOGLE_APPLICATION_CREDENTIALS": credPath,
		})
		if cfg.GCPCredentialsFile != credPath {
			t.Fatalf("GCPCredentialsFile = %q, want %q", cfg.GCPCredentialsFile, credPath)
		}
		if cfg.gcpCredentialsFromFallback {
			t.Error("gcpCredentialsFromFallback = true for staged GOOGLE_APPLICATION_CREDENTIALS, want false")
		}
		if cfg.ProjectID != "staged-adc-proj" {
			t.Errorf("ProjectID = %q, want staged-adc-proj", cfg.ProjectID)
		}
		if cfg.isGCPBlockedWithoutCredentials() {
			t.Error("isGCPBlockedWithoutCredentials() = true, want false when staged GOOGLE_APPLICATION_CREDENTIALS is set")
		}
		if !cfg.IsCloudConfigured() {
			t.Error("IsCloudConfigured() = false, want true when staged GOOGLE_APPLICATION_CREDENTIALS is set in block mode")
		}
		if _, present := os.LookupEnv("GOOGLE_APPLICATION_CREDENTIALS"); present {
			t.Error("GOOGLE_APPLICATION_CREDENTIALS leaked into process environment")
		}
	})

	t.Run("SCION_OTEL_GCP_CREDENTIALS takes precedence over staged GOOGLE_APPLICATION_CREDENTIALS", func(t *testing.T) {
		scrubTelemetryEnvForStagedTest(t)
		t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "")
		_ = os.Unsetenv("GOOGLE_APPLICATION_CREDENTIALS")
		t.Setenv(EnvCloudProvider, "gcp")

		otelCred := filepath.Join(t.TempDir(), "otel-sa.json")
		adcCred := filepath.Join(t.TempDir(), "adc-sa.json")
		if err := os.WriteFile(otelCred, []byte(`{"type":"service_account","project_id":"otel-proj"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(adcCred, []byte(`{"type":"service_account","project_id":"adc-proj"}`), 0o600); err != nil {
			t.Fatal(err)
		}

		cfg := LoadConfigWithEnv(map[string]string{
			EnvGCPCredentials:                otelCred,
			"GOOGLE_APPLICATION_CREDENTIALS": adcCred,
		})
		if cfg.GCPCredentialsFile != otelCred {
			t.Errorf("GCPCredentialsFile = %q, want %q", cfg.GCPCredentialsFile, otelCred)
		}
		if cfg.ProjectID != "otel-proj" {
			t.Errorf("ProjectID = %q, want otel-proj", cfg.ProjectID)
		}
	})

	t.Run("well-known telemetry credentials take precedence over staged GOOGLE_APPLICATION_CREDENTIALS", func(t *testing.T) {
		scrubTelemetryEnvForStagedTest(t)
		t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "")
		_ = os.Unsetenv("GOOGLE_APPLICATION_CREDENTIALS")
		t.Setenv(EnvCloudProvider, "gcp")

		wellKnownDir := filepath.Join(os.Getenv("HOME"), ".scion")
		if err := os.MkdirAll(wellKnownDir, 0o755); err != nil {
			t.Fatal(err)
		}
		wellKnownPath := filepath.Join(wellKnownDir, "telemetry-gcp-credentials.json")
		if err := os.WriteFile(wellKnownPath, []byte(`{"type":"service_account","project_id":"wk-proj"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		adcCred := filepath.Join(t.TempDir(), "adc-sa.json")
		if err := os.WriteFile(adcCred, []byte(`{"type":"service_account","project_id":"adc-proj"}`), 0o600); err != nil {
			t.Fatal(err)
		}

		cfg := LoadConfigWithEnv(map[string]string{
			"GOOGLE_APPLICATION_CREDENTIALS": adcCred,
		})
		if cfg.GCPCredentialsFile != wellKnownPath {
			t.Errorf("GCPCredentialsFile = %q, want well-known %q", cfg.GCPCredentialsFile, wellKnownPath)
		}
	})

	t.Run("does not auto-enable GCP telemetry or hijack generic OTLP when CloudProvider is unset", func(t *testing.T) {
		scrubTelemetryEnvForStagedTest(t)
		t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "")
		_ = os.Unsetenv("GOOGLE_APPLICATION_CREDENTIALS")
		t.Setenv(EnvEndpoint, "otlp.example.com:4317")

		adcCred := filepath.Join(t.TempDir(), "workload-adc.json")
		if err := os.WriteFile(adcCred, []byte(`{"type":"service_account","project_id":"workload-proj"}`), 0o600); err != nil {
			t.Fatal(err)
		}

		cfg := LoadConfigWithEnv(map[string]string{
			"GOOGLE_APPLICATION_CREDENTIALS": adcCred,
		})
		if cfg.CloudProvider != "" {
			t.Errorf("CloudProvider = %q, want empty (must not hijack generic OTLP)", cfg.CloudProvider)
		}
		if cfg.GCPCredentialsFile != "" {
			t.Errorf("GCPCredentialsFile = %q, want empty when CloudProvider is not gcp", cfg.GCPCredentialsFile)
		}
	})

	t.Run("non-staged process env GOOGLE_APPLICATION_CREDENTIALS preserves existing LoadConfig behavior", func(t *testing.T) {
		scrubTelemetryEnvForStagedTest(t)
		adcCred := filepath.Join(t.TempDir(), "proc-adc.json")
		if err := os.WriteFile(adcCred, []byte(`{"type":"service_account","project_id":"proc-proj"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", adcCred)
		t.Setenv(EnvCloudProvider, "gcp")
		t.Setenv(EnvProjectID, "explicit-proj")
		t.Setenv(EnvMetadataMode, "block")

		cfg := LoadConfigWithEnv(nil)
		if cfg.GCPCredentialsFile != "" {
			t.Errorf("GCPCredentialsFile = %q, want empty for non-staged process env GOOGLE_APPLICATION_CREDENTIALS", cfg.GCPCredentialsFile)
		}
	})
}
