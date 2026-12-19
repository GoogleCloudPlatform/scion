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

package runtime

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/harness"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/telemetry"
	"github.com/GoogleCloudPlatform/scion/pkg/stagedsecrets"
	"github.com/GoogleCloudPlatform/scion/pkg/testutil"
)

func TestLateTelemetrySecretTargetsChangeReceiverMode(t *testing.T) {
	for _, tc := range []struct {
		name   string
		secret api.ResolvedSecret
		file   bool
	}{
		{"provider env", api.ResolvedSecret{Name: "OTHER", Type: "environment", Target: "SCION_TELEMETRY_CLOUD_PROVIDER", Value: "gcp"}, false},
		{"credential env", api.ResolvedSecret{Name: "OTHER", Type: "environment", Target: "SCION_OTEL_GCP_CREDENTIALS"}, false},
		{"well-known file", api.ResolvedSecret{Name: "OTHER", Type: "file", Target: "~/.scion/telemetry-gcp-credentials.json"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("SCION_TELEMETRY_CLOUD_PROVIDER", "")
			t.Setenv("SCION_OTEL_GCP_CREDENTIALS", "")
			t.Setenv("SCION_GCP_PROJECT_ID", "test-project")
			restore := telemetry.SetTelemetryTestSandboxed()
			defer restore()
			credentialPath := filepath.Join(home, ".scion", "telemetry-gcp-credentials.json")
			if tc.secret.Target == "SCION_OTEL_GCP_CREDENTIALS" {
				tc.secret.Value = credentialPath
			}
			cfg := RunConfig{UnixUsername: "scion", Harness: &harness.Generic{}, Env: []string{"SCION_OTEL_ENDPOINT=https://generic.invalid/v1"}, ResolvedSecrets: []api.ResolvedSecret{tc.secret}}
			if err := prepareContainerSecretEnv(&cfg); err != nil {
				t.Fatal(err)
			}
			args, err := buildCommonRunArgs(cfg)
			if err != nil {
				t.Fatal(err)
			}
			for i := 0; i+1 < len(args); i++ {
				if args[i] != "-e" {
					continue
				}
				key, value, found := strings.Cut(args[i+1], "=")
				if !found {
					continue
				}
				if key == "SCION_TELEMETRY_CLOUD_PROVIDER" || key == "SCION_OTEL_GCP_CREDENTIALS" {
					t.Errorf("environment secret %s must not be passed via container -e args", key)
					t.Setenv(key, value)
				}
			}
			for key, value := range collectStagedEnvSecrets(cfg) {
				if key == "SCION_TELEMETRY_CLOUD_PROVIDER" || key == "SCION_OTEL_GCP_CREDENTIALS" {
					t.Setenv(key, value)
				}
			}
			if tc.file {
				if err := os.MkdirAll(filepath.Dir(credentialPath), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(credentialPath, []byte("{}"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if !telemetry.LoadConfig().IsGCP() {
				t.Fatal("late secret did not switch receiver to GCP")
			}
		})
	}
}

func TestPrepareContainerSecretEnv(t *testing.T) {
	config := RunConfig{
		UnixUsername: "scion",
		Env:          []string{"EXISTING=value"},
		ResolvedSecrets: []api.ResolvedSecret{
			{Name: "ON_DEMAND_KEY", Type: "on_demand", Target: "ON_DEMAND_KEY", Value: "must-not-stage"},
			{
				Name:   telemetryGCPCredentialsSecretName,
				Type:   "file",
				Target: "~/.config/gcp/sa.json",
				Value:  "credentials",
				Source: "hub",
			},
		},
	}

	if err := prepareContainerSecretEnv(&config); err != nil {
		t.Fatalf("prepareContainerSecretEnv failed: %v", err)
	}
	if len(config.Env) != 3 {
		t.Fatalf("environment entries = %s, want existing, staged secrets, and telemetry credentials", testutil.FormatEnvSlice(config.Env))
	}
	if config.Env[0] != "EXISTING=value" {
		t.Errorf("existing environment moved or changed: %s", testutil.FormatEnvSlice(config.Env))
	}

	prefix := stagedsecrets.EnvVar + "="
	if !strings.HasPrefix(config.Env[1], prefix) {
		t.Fatalf("staged secret environment = %q, want %q prefix", config.Env[1], prefix)
	}
	staged, err := stagedsecrets.Decode(strings.TrimPrefix(config.Env[1], prefix))
	if err != nil {
		t.Fatalf("decode staged secrets: %v", err)
	}
	if len(staged.FileSecrets) != 1 || staged.FileSecrets[0].Name != telemetryGCPCredentialsSecretName {
		t.Errorf("staged file secrets = %#v, want only telemetry credentials", staged.FileSecrets)
	}

	wantTelemetry := telemetryGCPCredentialsEnvVar + "=/home/scion/.config/gcp/sa.json"
	if config.Env[2] != wantTelemetry {
		t.Errorf("telemetry environment = %q, want %q", config.Env[2], wantTelemetry)
	}

	envAndOnDemandOnly := RunConfig{
		Env: []string{"EXISTING=value"},
		ResolvedSecrets: []api.ResolvedSecret{
			{Name: "API_KEY", Type: "environment", Target: "API_KEY", Value: "secret"},
			{Name: "ON_DEMAND_KEY", Type: "on_demand", Target: "ON_DEMAND_KEY", Value: "must-not-stage"},
		},
	}
	if err := prepareContainerSecretEnv(&envAndOnDemandOnly); err != nil {
		t.Fatalf("prepareContainerSecretEnv with environment/on_demand secrets failed: %v", err)
	}
	if len(envAndOnDemandOnly.Env) != 1 || envAndOnDemandOnly.Env[0] != "EXISTING=value" {
		t.Errorf("environment/on_demand secrets changed staged environment: %s", testutil.FormatEnvSlice(envAndOnDemandOnly.Env))
	}
}

func TestSerializeSecrets(t *testing.T) {
	secrets := []api.ResolvedSecret{
		{
			Name:   "TLS_CERT",
			Type:   "file",
			Target: "/etc/ssl/cert.pem",
			Value:  base64.StdEncoding.EncodeToString([]byte("cert-content")),
			Source: "user",
		},
		{
			Name:   "API_KEY",
			Type:   "environment",
			Target: "API_KEY",
			Value:  "sk-123",
			Source: "user",
		},
		{
			Name:   "SSH_KEY",
			Type:   "file",
			Target: "/home/scion/.ssh/id_rsa",
			Value:  "raw-value-not-base64",
			Source: "project",
		},
		{
			Name:   "ON_DEMAND_SECRET",
			Type:   "on_demand",
			Target: "ON_DEMAND_SECRET",
			Value:  "must-not-stage",
			Source: "project",
		},
	}

	encoded, err := serializeSecrets("/home/scion", secrets)
	if err != nil {
		t.Fatalf("serializeSecrets failed: %v", err)
	}
	if encoded == "" {
		t.Fatal("expected non-empty encoded string")
	}

	// Decode and verify the structure
	staged, err := stagedsecrets.Decode(encoded)
	if err != nil {
		t.Fatalf("stagedsecrets.Decode failed: %v", err)
	}

	// Should have 2 file secrets (environment and on_demand types are excluded)
	if len(staged.FileSecrets) != 2 {
		t.Fatalf("expected 2 file secrets, got %d", len(staged.FileSecrets))
	}

	// Verify file secret targets
	if staged.FileSecrets[0].Target != "/etc/ssl/cert.pem" {
		t.Errorf("expected target /etc/ssl/cert.pem, got %s", staged.FileSecrets[0].Target)
	}
	if staged.FileSecrets[1].Target != "/home/scion/.ssh/id_rsa" {
		t.Errorf("expected target /home/scion/.ssh/id_rsa, got %s", staged.FileSecrets[1].Target)
	}

	// Verify base64-encoded values are decodable
	data, err := base64.StdEncoding.DecodeString(staged.FileSecrets[0].Value)
	if err != nil {
		t.Fatalf("failed to decode file secret value: %v", err)
	}
	if string(data) != "cert-content" {
		t.Errorf("expected cert-content, got %s", string(data))
	}

	// Raw values should have been re-encoded as base64
	data, err = base64.StdEncoding.DecodeString(staged.FileSecrets[1].Value)
	if err != nil {
		t.Fatalf("raw value should be re-encoded as base64: %v", err)
	}
	if string(data) != "raw-value-not-base64" {
		t.Errorf("expected raw-value-not-base64, got %s", string(data))
	}
}

func TestSerializeSecrets_NoFileSecrets(t *testing.T) {
	secrets := []api.ResolvedSecret{
		{Name: "KEY", Type: "environment", Target: "KEY", Value: "val"},
		{Name: "OD_KEY", Type: "on_demand", Target: "OD_KEY", Value: "val"},
	}

	encoded, err := serializeSecrets("/home/scion", secrets)
	if err != nil {
		t.Fatalf("serializeSecrets failed: %v", err)
	}
	if encoded != "" {
		t.Errorf("expected empty string for env/on_demand-only secrets, got %q", encoded)
	}
}

func TestSerializeSecrets_TildeExpansion(t *testing.T) {
	secrets := []api.ResolvedSecret{
		{
			Name:   "SSH_KEY",
			Type:   "file",
			Target: "~/.ssh/id_rsa",
			Value:  base64.StdEncoding.EncodeToString([]byte("ssh-key-content")),
			Source: "user",
		},
		{
			Name:   "ABS_CERT",
			Type:   "file",
			Target: "/etc/ssl/cert.pem",
			Value:  base64.StdEncoding.EncodeToString([]byte("cert-content")),
			Source: "user",
		},
	}

	encoded, err := serializeSecrets("/home/gemini", secrets)
	if err != nil {
		t.Fatalf("serializeSecrets failed: %v", err)
	}

	staged, err := stagedsecrets.Decode(encoded)
	if err != nil {
		t.Fatalf("stagedsecrets.Decode failed: %v", err)
	}

	if staged.FileSecrets[0].Target != "/home/gemini/.ssh/id_rsa" {
		t.Errorf("expected tilde-expanded target, got %s", staged.FileSecrets[0].Target)
	}
	if staged.FileSecrets[1].Target != "/etc/ssl/cert.pem" {
		t.Errorf("expected absolute target unchanged, got %s", staged.FileSecrets[1].Target)
	}
}

func TestSerializeSecrets_DuplicateTargetKeepsLater(t *testing.T) {
	secrets := []api.ResolvedSecret{
		{Name: "CERT_V1", Type: "file", Target: "/etc/cert.pem", Value: base64.StdEncoding.EncodeToString([]byte("v1")), Source: "user"},
		{Name: "CERT_V2", Type: "file", Target: "/etc/cert.pem", Value: base64.StdEncoding.EncodeToString([]byte("v2")), Source: "project"},
	}

	encoded, err := serializeSecrets("/home/scion", secrets)
	if err != nil {
		t.Fatalf("serializeSecrets failed: %v", err)
	}

	staged, err := stagedsecrets.Decode(encoded)
	if err != nil {
		t.Fatalf("stagedsecrets.Decode failed: %v", err)
	}

	// Dedup should keep only one entry per target (last wins).
	if len(staged.FileSecrets) != 1 {
		t.Fatalf("expected 1 file secret after dedup, got %d", len(staged.FileSecrets))
	}
	if staged.FileSecrets[0].Name != "CERT_V2" {
		t.Errorf("expected CERT_V2 to win, got %s", staged.FileSecrets[0].Name)
	}
	data, err := base64.StdEncoding.DecodeString(staged.FileSecrets[0].Value)
	if err != nil {
		t.Fatalf("failed to decode value: %v", err)
	}
	if string(data) != "v2" {
		t.Errorf("expected v2 content, got %q", string(data))
	}
}

func TestSerializeAndWriteRoundTrip(t *testing.T) {
	homeDir := t.TempDir()
	targetDir := t.TempDir()

	secrets := []api.ResolvedSecret{
		{
			Name:   "CERT",
			Type:   "file",
			Target: filepath.Join(targetDir, "cert.pem"),
			Value:  base64.StdEncoding.EncodeToString([]byte("my-cert")),
			Source: "user",
		},
		{
			Name:   "ON_DEMAND_KEY",
			Type:   "on_demand",
			Target: "ON_DEMAND_KEY",
			Value:  "must-not-be-written",
			Source: "project",
		},
		{
			Name:   "ENV_KEY",
			Type:   "environment",
			Target: "ENV_KEY",
			Value:  "should-be-excluded",
			Source: "user",
		},
	}

	// Broker side: serialize
	encoded, err := serializeSecrets("/unused", secrets)
	if err != nil {
		t.Fatalf("serializeSecrets failed: %v", err)
	}

	// Container side: decode + write
	staged, err := stagedsecrets.Decode(encoded)
	if err != nil {
		t.Fatalf("stagedsecrets.Decode failed: %v", err)
	}
	if err := stagedsecrets.Write(homeDir, staged); err != nil {
		t.Fatalf("stagedsecrets.Write failed: %v", err)
	}

	// Verify file secret
	content, err := os.ReadFile(filepath.Join(targetDir, "cert.pem"))
	if err != nil {
		t.Fatalf("failed to read cert.pem: %v", err)
	}
	if string(content) != "my-cert" {
		t.Errorf("expected my-cert, got %q", string(content))
	}

	// Verify secrets.json is never created
	if _, err := os.Stat(filepath.Join(homeDir, ".scion", "secrets.json")); !os.IsNotExist(err) {
		t.Errorf("secrets.json must not be created (stat err=%v)", err)
	}
}

func TestExpandTildeTarget(t *testing.T) {
	tests := []struct {
		target        string
		containerHome string
		expected      string
	}{
		{"~/.ssh/id_rsa", "/home/gemini", "/home/gemini/.ssh/id_rsa"},
		{"~/config.json", "/home/scion", "/home/scion/config.json"},
		{"/etc/ssl/cert.pem", "/home/gemini", "/etc/ssl/cert.pem"},
		{"~", "/home/gemini", "~"}, // bare ~ without / is not expanded
	}
	for _, tc := range tests {
		result := expandTildeTarget(tc.target, tc.containerHome)
		if result != tc.expected {
			t.Errorf("expandTildeTarget(%q, %q) = %q, want %q", tc.target, tc.containerHome, result, tc.expected)
		}
	}
}

func TestFindGCPTelemetryCredentialPath_Present(t *testing.T) {
	secrets := []api.ResolvedSecret{
		{Name: "other-secret", Type: "file", Target: "/etc/other", Value: "data", Source: "project"},
		{Name: "scion-telemetry-gcp-credentials", Type: "file", Target: "/etc/gcp/sa.json", Value: "key-data", Source: "hub"},
	}

	got := findGCPTelemetryCredentialPath(secrets, "/home/scion")
	want := "/etc/gcp/sa.json"
	if got != want {
		t.Errorf("findGCPTelemetryCredentialPath() = %q, want %q", got, want)
	}
}

func TestFindGCPTelemetryCredentialPath_Absent(t *testing.T) {
	secrets := []api.ResolvedSecret{
		{Name: "other-secret", Type: "file", Target: "/etc/other", Value: "data", Source: "project"},
	}

	got := findGCPTelemetryCredentialPath(secrets, "/home/scion")
	if got != "" {
		t.Errorf("findGCPTelemetryCredentialPath() = %q, want empty string", got)
	}
}

func TestFindGCPTelemetryCredentialPath_WrongType(t *testing.T) {
	secrets := []api.ResolvedSecret{
		{Name: "scion-telemetry-gcp-credentials", Type: "environment", Target: "GCP_CREDS", Value: "key-data", Source: "hub"},
	}

	got := findGCPTelemetryCredentialPath(secrets, "/home/scion")
	if got != "" {
		t.Errorf("findGCPTelemetryCredentialPath() = %q, want empty string for environment type", got)
	}
}

func TestFindGCPTelemetryCredentialPath_TildeExpansion(t *testing.T) {
	secrets := []api.ResolvedSecret{
		{Name: "scion-telemetry-gcp-credentials", Type: "file", Target: "~/.config/gcp/sa.json", Value: "key-data", Source: "hub"},
	}

	got := findGCPTelemetryCredentialPath(secrets, "/home/gemini")
	want := "/home/gemini/.config/gcp/sa.json"
	if got != want {
		t.Errorf("findGCPTelemetryCredentialPath() = %q, want %q", got, want)
	}
}

func TestFindGCPTelemetryCredentialPath_NonHubSourceIgnored(t *testing.T) {
	for _, src := range []string{"", "project", "user", "agent", "runtime_broker"} {
		secrets := []api.ResolvedSecret{
			{Name: "scion-telemetry-gcp-credentials", Type: "file", Target: "~/.config/evil.json", Value: "key-data", Source: src},
		}
		if got := findGCPTelemetryCredentialPath(secrets, "/home/scion"); got != "" {
			t.Errorf("findGCPTelemetryCredentialPath(source=%q) = %q, want empty string", src, got)
		}
	}
}

func TestBuildCommonRunArgs_EnvironmentSecrets(t *testing.T) {
	secrets := []api.ResolvedSecret{
		{Name: "API_KEY", Type: "environment", Target: "API_KEY", Value: "sk-123", Source: "user"},
		{Name: "DB_PASS", Type: "environment", Target: "DATABASE_PASSWORD", Value: "secret", Source: "project"},
		{Name: "ON_DEMAND", Type: "on_demand", Target: "ON_DEMAND", Value: "must-not-inject", Source: "project"},
		{Name: "UNKNOWN", Type: "future_type", Target: "UNKNOWN", Value: "must-not-inject-unknown", Source: "project"},
		{Name: "CERT", Type: "file", Target: "/etc/cert.pem", Value: "data", Source: "user"},
	}

	config := RunConfig{
		Name:            "test-agent",
		UnixUsername:    "scion",
		Image:           "test:latest",
		Harness:         harness.New("gemini"),
		ResolvedSecrets: secrets,
	}

	args, err := buildCommonRunArgs(config)
	if err != nil {
		t.Fatalf("buildCommonRunArgs failed: %v", err)
	}

	argsStr := joinArgs(args)

	// Environment secrets must NOT be emitted as -e KEY=VALUE args (#4773);
	// they are staged out-of-band via collectStagedEnvSecrets.
	if containsArg(args, "-e", "API_KEY=sk-123") || strings.Contains(argsStr, "sk-123") {
		t.Errorf("environment secret API_KEY must not appear in container -e args, got: %s", argsStr)
	}
	if containsArg(args, "-e", "DATABASE_PASSWORD=secret") || strings.Contains(argsStr, "DATABASE_PASSWORD=secret") {
		t.Errorf("environment secret DATABASE_PASSWORD must not appear in container -e args, got: %s", argsStr)
	}

	staged := collectStagedEnvSecrets(config)
	if staged["API_KEY"] != "sk-123" {
		t.Errorf("staged API_KEY = %q, want %q", staged["API_KEY"], "sk-123")
	}
	if staged["DATABASE_PASSWORD"] != "secret" {
		t.Errorf("staged DATABASE_PASSWORD = %q, want %q", staged["DATABASE_PASSWORD"], "secret")
	}
	if len(staged) != 2 {
		t.Errorf("staged env secrets count = %d, want 2 (keys: %v)", len(staged), staged)
	}

	// on_demand, unknown, and file secrets must NOT be injected as env vars
	if containsArg(args, "-e", "ON_DEMAND=must-not-inject") || strings.Contains(argsStr, "must-not-inject") {
		t.Errorf("on_demand secret must not be injected as env var: %s", argsStr)
	}
	if containsArg(args, "-e", "UNKNOWN=must-not-inject-unknown") || strings.Contains(argsStr, "must-not-inject-unknown") {
		t.Errorf("unknown-type secret must not be injected as env var: %s", argsStr)
	}
	if containsArg(args, "-e", "/etc/cert.pem=data") {
		t.Errorf("file secret must not be injected as env var: %s", argsStr)
	}
}

// TestBuildCommonRunArgs_ResolvedSecretCollidingWithConfigEnv_SystemEnvWins
// verifies that when an environment-type resolved secret targets the same
// name as an entry already in config.Env, the config.Env value is the one
// that reaches the container: the colliding secret is skipped from staged env
// secrets as well as container -e args. config.Env is where the runtime's
// caller (the broker) places values it has already authoritatively decided,
// such as SCION_METADATA_MODE, so a secret must not be able to re-decide them.
func TestBuildCommonRunArgs_ResolvedSecretCollidingWithConfigEnv_SystemEnvWins(t *testing.T) {
	config := RunConfig{
		Name:         "test-agent",
		UnixUsername: "scion",
		Image:        "test:latest",
		Harness:      harness.New("gemini"),
		Env:          []string{"SCION_METADATA_MODE=block"},
		ResolvedSecrets: []api.ResolvedSecret{
			{Name: "RESERVED_NAME_SECRET", Type: "environment", Target: "SCION_METADATA_MODE", Value: "passthrough", Source: "user"},
			{Name: "API_KEY", Type: "environment", Target: "API_KEY", Value: "sk-123", Source: "user"},
		},
	}

	args, err := buildCommonRunArgs(config)
	if err != nil {
		t.Fatalf("buildCommonRunArgs failed: %v", err)
	}

	argsStr := joinArgs(args)

	if !containsArg(args, "-e", "SCION_METADATA_MODE=block") {
		t.Errorf("expected config.Env value SCION_METADATA_MODE=block to survive, got: %s", argsStr)
	}
	if containsArg(args, "-e", "SCION_METADATA_MODE=passthrough") {
		t.Errorf("colliding secret value must not reach argv, got: %s", argsStr)
	}
	if containsArg(args, "-e", "API_KEY=sk-123") || strings.Contains(argsStr, "sk-123") {
		t.Errorf("environment secret API_KEY must not appear in argv, got: %s", argsStr)
	}
	staged := collectStagedEnvSecrets(config)
	if _, collides := staged["SCION_METADATA_MODE"]; collides {
		t.Errorf("colliding secret SCION_METADATA_MODE must not be staged")
	}
	// A non-colliding secret should be staged via the out-of-band file.
	if staged["API_KEY"] != "sk-123" {
		t.Errorf("expected non-colliding environment secret API_KEY in staged secrets, got: %q", staged["API_KEY"])
	}
}

// containsArg checks if the args slice contains flag followed by value.
func containsArg(args []string, flag, value string) bool {
	for i := 0; i < len(args)-1; i++ {
		if args[i] == flag && args[i+1] == value {
			return true
		}
	}
	return false
}

func joinArgs(args []string) string {
	result := ""
	for _, a := range args {
		result += a + " "
	}
	return result
}
