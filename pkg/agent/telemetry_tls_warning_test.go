/*
Copyright 2026 The Scion Authors.
*/

package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
)

// TestStartTelemetryTLSInvalidEnvWarns checks that an invalid OTLP TLS
// setting in the final agent env (here a client certificate without its
// key) gives a start warning, not a failed start. In the container
// sciontool runs the agent without telemetry in that case.
func TestStartTelemetryTLSInvalidEnvWarns(t *testing.T) {
	for _, tc := range []struct {
		name        string
		env         string
		wantWarning bool
	}{
		{"certificate without key", `"SCION_OTEL_CERT_FILE": "/certs/client.pem"`, true},
		{"complete pair", `"SCION_OTEL_CERT_FILE": "/certs/client.pem", "SCION_OTEL_KEY_FILE": "/certs/client-key.pem"`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmpDir := t.TempDir()
			t.Chdir(tmpDir)
			t.Setenv("HOME", tmpDir)
			// An empty SCION_ variable is unset for the settings loader, so
			// values from the surrounding environment cannot leak in.
			for _, name := range []string{"SCION_OTEL_INSECURE", "SCION_OTEL_SKIP_TLS_VERIFY", "SCION_OTEL_CA_FILE", "SCION_OTEL_CERT_FILE", "SCION_OTEL_KEY_FILE"} {
				t.Setenv(name, "")
			}

			globalScionDir := filepath.Join(tmpDir, ".scion")
			hcDir := filepath.Join(globalScionDir, "harness-configs", "test-harness")
			mustMkdirAll(t, hcDir)
			writeTestFile(t, filepath.Join(hcDir, "config.yaml"), "harness: gemini\nuser: scion\nimage: test-image:latest\n")
			tplDir := filepath.Join(globalScionDir, "templates", "default")
			mustMkdirAll(t, tplDir)
			writeTestFile(t, filepath.Join(tplDir, "scion-agent.json"), `{"default_harness_config": "test-harness"}`)
			writeTestFile(t, filepath.Join(globalScionDir, "settings.yaml"), "schema_version: \"1\"\nactive_profile: local\nprofiles:\n  local:\n    runtime: docker\n")

			projectScionDir := filepath.Join(tmpDir, "project", ".scion")
			agentDir := filepath.Join(projectScionDir, "agents", "tls-test")
			mustMkdirAll(t, filepath.Join(agentDir, "home"))
			writeTestFile(t, filepath.Join(agentDir, "scion-agent.json"), `{"harness": "generic", "env": {`+tc.env+`}}`)

			ran := false
			mockRT := &runtime.MockRuntime{
				ListFunc: func(ctx context.Context, labelFilter map[string]string) ([]api.AgentInfo, error) {
					return []api.AgentInfo{}, nil
				},
				RunFunc: func(ctx context.Context, config runtime.RunConfig) (string, error) {
					ran = true
					return "mock-id", nil
				},
			}

			info, err := NewManager(mockRT).Start(context.Background(), api.StartOptions{
				Name:        "tls-test",
				ProjectPath: projectScionDir,
				BrokerMode:  true,
				NoAuth:      true,
			})
			if err != nil {
				t.Fatalf("Start must not fail on telemetry TLS settings, got: %v", err)
			}
			if !ran {
				t.Fatal("the runtime was not asked to run the agent")
			}
			var got bool
			for _, w := range info.Warnings {
				if strings.Contains(w, "cert_file and key_file must be set together") {
					got = true
				}
			}
			if got != tc.wantWarning {
				t.Fatalf("telemetry TLS warning present = %t, want %t (warnings: %v)", got, tc.wantWarning, info.Warnings)
			}
		})
	}
}

func writeTestFile(t *testing.T, path, data string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestStartTelemetryTLSInvalidMergedConfigWarns checks that an invalid
// telemetry.cloud.tls on the merged ScionConfig is reported directly as a
// start warning even when another env source supplies the missing variable
// (which would otherwise mask the half pair from ValidateTelemetryEnv).
func TestStartTelemetryTLSInvalidMergedConfigWarns(t *testing.T) {
	const baseSettingsWithPair = `schema_version: "1"
active_profile: local
profiles:
  local:
    runtime: docker
telemetry:
  cloud:
    endpoint: collector:4317
    tls:
      cert_file: /base/client.pem
      key_file: /base/client-key.pem
`
	const baseSettingsNoTLS = `schema_version: "1"
active_profile: local
profiles:
  local:
    runtime: docker
`
	for _, tc := range []struct {
		name             string
		settingsYAML     string
		agentConfigJSON  string
		wantWarning      bool
		wantWarningCount int
	}{
		{
			name:             "cert only in merged config masked by key in env",
			settingsYAML:     baseSettingsNoTLS,
			agentConfigJSON:  `{"harness": "generic", "telemetry": {"cloud": {"tls": {"cert_file": "/certs/client.pem"}}}, "env": {"SCION_OTEL_KEY_FILE": "/other/key.pem"}}`,
			wantWarning:      true,
			wantWarningCount: 1,
		},
		{
			name:             "key only in merged config masked by cert in env",
			settingsYAML:     baseSettingsNoTLS,
			agentConfigJSON:  `{"harness": "generic", "telemetry": {"cloud": {"tls": {"key_file": "/certs/client-key.pem"}}}, "env": {"SCION_OTEL_CERT_FILE": "/other/cert.pem"}}`,
			wantWarning:      true,
			wantWarningCount: 1,
		},
		{
			name:             "cert only without env override warns once",
			settingsYAML:     baseSettingsNoTLS,
			agentConfigJSON:  `{"harness": "generic", "telemetry": {"cloud": {"tls": {"cert_file": "/certs/client.pem"}}}}`,
			wantWarning:      true,
			wantWarningCount: 1,
		},
		{
			name:             "settings pair overridden by cert only and masked by env key",
			settingsYAML:     baseSettingsWithPair,
			agentConfigJSON:  `{"harness": "generic", "telemetry": {"cloud": {"tls": {"cert_file": "/override/client.pem"}}}, "env": {"SCION_OTEL_KEY_FILE": "/other/key.pem"}}`,
			wantWarning:      true,
			wantWarningCount: 1,
		},
		{
			name:             "settings pair preserved when override sets unrelated TLS field",
			settingsYAML:     baseSettingsWithPair,
			agentConfigJSON:  `{"harness": "generic", "telemetry": {"cloud": {"tls": {"ca_file": "/override/ca.pem"}}}}`,
			wantWarning:      false,
			wantWarningCount: 0,
		},
		{
			name:             "both cert and key set in merged config",
			settingsYAML:     baseSettingsNoTLS,
			agentConfigJSON:  `{"harness": "generic", "telemetry": {"cloud": {"tls": {"cert_file": "/certs/client.pem", "key_file": "/certs/client-key.pem"}}}}`,
			wantWarning:      false,
			wantWarningCount: 0,
		},
		{
			name:             "neither cert nor key set",
			settingsYAML:     baseSettingsNoTLS,
			agentConfigJSON:  `{"harness": "generic"}`,
			wantWarning:      false,
			wantWarningCount: 0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmpDir := t.TempDir()
			t.Chdir(tmpDir)
			t.Setenv("HOME", tmpDir)
			for _, name := range []string{"SCION_OTEL_INSECURE", "SCION_OTEL_SKIP_TLS_VERIFY", "SCION_OTEL_CA_FILE", "SCION_OTEL_CERT_FILE", "SCION_OTEL_KEY_FILE"} {
				t.Setenv(name, "")
			}

			globalScionDir := filepath.Join(tmpDir, ".scion")
			hcDir := filepath.Join(globalScionDir, "harness-configs", "test-harness")
			mustMkdirAll(t, hcDir)
			writeTestFile(t, filepath.Join(hcDir, "config.yaml"), "harness: gemini\nuser: scion\nimage: test-image:latest\n")
			tplDir := filepath.Join(globalScionDir, "templates", "default")
			mustMkdirAll(t, tplDir)
			writeTestFile(t, filepath.Join(tplDir, "scion-agent.json"), `{"default_harness_config": "test-harness"}`)
			writeTestFile(t, filepath.Join(globalScionDir, "settings.yaml"), tc.settingsYAML)

			projectScionDir := filepath.Join(tmpDir, "project", ".scion")
			agentDir := filepath.Join(projectScionDir, "agents", "tls-merged-test")
			mustMkdirAll(t, filepath.Join(agentDir, "home"))
			writeTestFile(t, filepath.Join(agentDir, "scion-agent.json"), tc.agentConfigJSON)

			ran := false
			mockRT := &runtime.MockRuntime{
				ListFunc: func(ctx context.Context, labelFilter map[string]string) ([]api.AgentInfo, error) {
					return []api.AgentInfo{}, nil
				},
				RunFunc: func(ctx context.Context, cfg runtime.RunConfig) (string, error) {
					ran = true
					return "mock-id", nil
				},
			}

			info, err := NewManager(mockRT).Start(context.Background(), api.StartOptions{
				Name:        "tls-merged-test",
				ProjectPath: projectScionDir,
				BrokerMode:  true,
				NoAuth:      true,
			})
			if err != nil {
				t.Fatalf("Start must not fail on telemetry TLS settings, got: %v", err)
			}
			if !ran {
				t.Fatal("the runtime was not asked to run the agent")
			}
			var count int
			for _, w := range info.Warnings {
				if strings.Contains(w, "cert_file and key_file must be set together") {
					count++
				}
			}
			if (count > 0) != tc.wantWarning || count != tc.wantWarningCount {
				t.Fatalf("telemetry TLS warning count = %d, want %d (warnings: %v)", count, tc.wantWarningCount, info.Warnings)
			}
		})
	}
}
