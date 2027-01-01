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
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	harnessesEmbed "github.com/GoogleCloudPlatform/scion/harnesses"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/harness"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime/substrate"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
	"gopkg.in/yaml.v3"
)

// TestBuildBootstrapEnv_GCPTelemetryCredentials_Present proves that when the
// well-known scion-telemetry-gcp-credentials file secret is delivered,
// buildBootstrapEnv points SCION_OTEL_GCP_CREDENTIALS at the same resolved
// path findGCPTelemetryCredentialPath itself returns for that secret set.
func TestBuildBootstrapEnv_GCPTelemetryCredentials_Present(t *testing.T) {
	secrets := []api.ResolvedSecret{
		{Name: "scion-telemetry-gcp-credentials", Type: "file", Target: "~/.config/gcp/sa.json", Value: "key-data", Source: "hub"},
	}
	cfg := RunConfig{
		UnixUsername:    "scion",
		ResolvedSecrets: secrets,
	}

	want := findGCPTelemetryCredentialPath(secrets, util.GetHomeDir(cfg.UnixUsername))
	if want == "" {
		t.Fatal("test setup: findGCPTelemetryCredentialPath returned empty, fixture is broken")
	}

	env := buildBootstrapEnv(cfg)

	got, ok := env[telemetryGCPCredentialsEnvVar]
	if !ok {
		t.Fatalf("env[%q] absent, want present with value %q", telemetryGCPCredentialsEnvVar, want)
	}
	if got != want {
		t.Errorf("env[%q] = %q, want %q (the resolved secret path)", telemetryGCPCredentialsEnvVar, got, want)
	}
}

// TestBuildBootstrapEnv_GCPTelemetryCredentials_ContentNeverLeaks proves the
// secret's own content (as opposed to its resolved path) never appears
// anywhere in the built env map — not under the telemetry key, and not
// smuggled into any other key's value.
func TestBuildBootstrapEnv_GCPTelemetryCredentials_ContentNeverLeaks(t *testing.T) {
	const sentinelContent = "FAKE-SENTINEL-gcp-sa-key-content-not-a-real-credential"
	secrets := []api.ResolvedSecret{
		{Name: "scion-telemetry-gcp-credentials", Type: "file", Target: "~/.config/gcp/sa.json", Value: sentinelContent, Source: "hub"},
	}
	cfg := RunConfig{
		UnixUsername:    "scion",
		ResolvedSecrets: secrets,
	}

	env := buildBootstrapEnv(cfg)

	for k, v := range env {
		if strings.Contains(v, sentinelContent) {
			t.Errorf("secret content leaked into env[%q] = %q", k, v)
		}
		if strings.Contains(k, sentinelContent) {
			t.Errorf("secret content leaked into an env key: %q", k)
		}
	}
}

// TestBuildBootstrapEnv_GCPTelemetryCredentials_AbsentWhenNoSecret proves
// that without the well-known file secret, SCION_OTEL_GCP_CREDENTIALS is not
// merely empty but entirely absent from the env map.
func TestBuildBootstrapEnv_GCPTelemetryCredentials_AbsentWhenNoSecret(t *testing.T) {
	cfg := RunConfig{
		UnixUsername: "scion",
	}

	env := buildBootstrapEnv(cfg)

	if v, ok := env[telemetryGCPCredentialsEnvVar]; ok {
		t.Errorf("env[%q] = %q, want the key absent entirely", telemetryGCPCredentialsEnvVar, v)
	}
}

// TestBuildBootstrapEnv_GCPTelemetryCredentials_ResolvedPathWinsOverCallerEnv
// proves the resolved secret path takes precedence over any conflicting
// SCION_OTEL_GCP_CREDENTIALS value supplied via cfg.Env, ResolvedAuth.EnvVars
// or an environment-type secret — matching the Docker/Podman/Apple
// (prepareContainerSecretEnv appends last) and Kubernetes (appended after the
// user env) runtimes, where the resolved path is the last, winning, entry.
func TestBuildBootstrapEnv_GCPTelemetryCredentials_ResolvedPathWinsOverCallerEnv(t *testing.T) {
	const stale = "/stale/host/path/should-be-overridden.json"
	fileSecret := api.ResolvedSecret{Name: "scion-telemetry-gcp-credentials", Type: "file", Target: "~/.config/gcp/sa.json", Value: "key-data", Source: "hub"}

	tests := []struct {
		name string
		cfg  RunConfig
	}{
		{"cfg.Env", RunConfig{Env: []string{telemetryGCPCredentialsEnvVar + "=" + stale}}},
		{"ResolvedAuth.EnvVars", RunConfig{ResolvedAuth: &api.ResolvedAuth{EnvVars: map[string]string{telemetryGCPCredentialsEnvVar: stale}}}},
		{"environment secret", RunConfig{ResolvedSecrets: []api.ResolvedSecret{{Name: "user-otel", Type: "environment", Target: telemetryGCPCredentialsEnvVar, Value: stale}}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := tt.cfg
			cfg.UnixUsername = "scion"
			cfg.ResolvedSecrets = append(cfg.ResolvedSecrets, fileSecret)
			want := util.GetHomeDir(cfg.UnixUsername) + "/.config/gcp/sa.json"

			env := buildBootstrapEnv(cfg)

			if got := env[telemetryGCPCredentialsEnvVar]; got != want {
				t.Errorf("env[%q] = %q, want resolved path %q to override the %s value", telemetryGCPCredentialsEnvVar, got, want, tt.name)
			}
		})
	}
}

// TestBuildBootstrapEnv_StripsKeepIDUID proves SCION_KEEPID_UID never
// survives into the bootstrap env, even if a workload-supplied cfg.Env
// carries it forward from a template shared with another runtime: on
// Substrate it has no meaning, and its presence would make `sciontool
// init`'s keep-id branch treat the container runtime as having already
// remapped the uid, skipping the drop SCION_HOST_UID/GID exists to trigger.
func TestBuildBootstrapEnv_StripsKeepIDUID(t *testing.T) {
	cfg := RunConfig{
		UnixUsername: "scion",
		Env:          []string{"SCION_KEEPID_UID=1000"},
	}

	env := buildBootstrapEnv(cfg)

	if v, ok := env["SCION_KEEPID_UID"]; ok {
		t.Errorf("env[%q] = %q, want the key absent entirely", "SCION_KEEPID_UID", v)
	}
	if got := env["SCION_HOST_UID"]; got != "1000" {
		t.Errorf(`env["SCION_HOST_UID"] = %q, want "1000" (unaffected by the stripped key)`, got)
	}
}

// TestBuildBootstrapEnv_IgnoresOnDemandAndUnknown proves that on_demand and
// unknown secret types are never placed into the Substrate bootstrap env or
// secret collection.
func TestBuildBootstrapEnv_IgnoresOnDemandAndUnknown(t *testing.T) {
	const odVal = "FAKE-SUBSTRATE-ONDEMAND-must-not-deliver"
	const unkVal = "FAKE-SUBSTRATE-UNKNOWN-must-not-deliver"
	cfg := RunConfig{
		UnixUsername: "scion",
		ResolvedSecrets: []api.ResolvedSecret{
			{Name: "API_KEY", Type: "environment", Target: "API_KEY", Value: "env-ok"},
			{Name: "OD_KEY", Type: "on_demand", Target: "OD_KEY", Value: odVal},
			{Name: "UNK_KEY", Type: "future_type", Target: "UNK_KEY", Value: unkVal},
		},
	}

	env := buildBootstrapEnv(cfg)
	if env["API_KEY"] != "env-ok" {
		t.Errorf(`env["API_KEY"] = %q, want "env-ok"`, env["API_KEY"])
	}
	for _, key := range []string{"OD_KEY", "UNK_KEY"} {
		if v, ok := env[key]; ok {
			t.Errorf("env[%q] = %q, want absent for non-deliverable secret type", key, v)
		}
	}
	for k, v := range env {
		if strings.Contains(v, odVal) || strings.Contains(v, unkVal) {
			t.Errorf("non-deliverable secret value leaked into env[%q]", k)
		}
	}

	for k, v := range substrateSecretCandidates(cfg) {
		if v == odVal || v == unkVal {
			t.Errorf("substrateSecretCandidates included non-deliverable secret %q", k)
		}
	}
}

func TestBuildBootstrapEnvForSubstrate_PlaceholderEnvSuppressesRawSecrets(t *testing.T) {
	const rawAnthropic = "sk-ant-raw-secret-must-not-enter-actor"
	const rawGitHub = "ghp_raw_token_must_not_enter_actor"

	sc := config.V1SubstrateConfig{
		EgressTrustBundles: []string{substrate.EgressMITMTrustBundle, substrate.SystemRootsTrustBundle},
		EgressRules: []config.V1SubstrateEgressRule{
			{
				Hostnames: []string{"api.anthropic.com"},
				Protocol:  substrate.EgressProtocolHTTPS,
				ReplaceHeaders: []config.V1SubstrateCredentialHeader{
					{
						Header:         "x-api-key",
						CredentialURI:  "ate-secret://k8s.io/default/creds/anthropic/api-key",
						PlaceholderEnv: "ANTHROPIC_API_KEY",
					},
				},
			},
			{
				Hostnames: []string{"api.github.com"},
				Protocol:  substrate.EgressProtocolHTTPS,
				ReplaceHeaders: []config.V1SubstrateCredentialHeader{
					{
						Header:           "Authorization",
						Prefix:           "Bearer ",
						CredentialURI:    "ate-secret://k8s.io/default/creds/github/token",
						PlaceholderEnv:   "GITHUB_TOKEN",
						PlaceholderValue: "custom-placeholder-gh",
					},
				},
			},
			{
				Hostnames: []string{"api.openai.com"},
				Protocol:  substrate.EgressProtocolHTTPS,
				ReplaceHeaders: []config.V1SubstrateCredentialHeader{
					{
						Header:         "Authorization",
						Prefix:         "Bearer ",
						CredentialURI:  "ate-secret://k8s.io/default/creds/openai/api-key",
						PlaceholderEnv: "OPENAI_API_KEY",
					},
				},
			},
		},
	}

	cfg := RunConfig{
		UnixUsername: "scion",
		Env:          []string{"ANTHROPIC_API_KEY=" + rawAnthropic},
		ResolvedAuth: &api.ResolvedAuth{
			EnvVars: map[string]string{"ANTHROPIC_API_KEY": rawAnthropic},
		},
		ResolvedSecrets: []api.ResolvedSecret{
			{Name: "GITHUB_TOKEN", Type: "environment", Target: "GITHUB_TOKEN", Value: rawGitHub},
		},
		FallbackEnv: map[string]string{
			"ANTHROPIC_API_KEY": rawAnthropic,
		},
	}

	env := buildBootstrapEnvForSubstrate(cfg, sc)

	if got := env["ANTHROPIC_API_KEY"]; got != substrate.DefaultEgressPlaceholderValue {
		t.Errorf("env[ANTHROPIC_API_KEY] = %q, want %q", got, substrate.DefaultEgressPlaceholderValue)
	}
	if got := env["GITHUB_TOKEN"]; got != "custom-placeholder-gh" {
		t.Errorf("env[GITHUB_TOKEN] = %q, want %q", got, "custom-placeholder-gh")
	}
	if got := env["OPENAI_API_KEY"]; got != substrate.DefaultEgressPlaceholderValue {
		t.Errorf("env[OPENAI_API_KEY] = %q, want %q (populated even when no raw secret exists in cfg)", got, substrate.DefaultEgressPlaceholderValue)
	}
	for k, v := range env {
		if strings.Contains(v, rawAnthropic) || strings.Contains(v, rawGitHub) {
			t.Errorf("raw secret leaked into bootstrap env[%q] = %q", k, v)
		}
	}

	// Raw secrets still remain in broker-side redaction candidates so any
	// broker error before bootstrap still scrubs them.
	candidates := substrateSecretCandidates(cfg)
	var sawAnthropic, sawGitHub bool
	for _, v := range candidates {
		if v == rawAnthropic {
			sawAnthropic = true
		}
		if v == rawGitHub {
			sawGitHub = true
		}
	}
	if !sawAnthropic || !sawGitHub {
		t.Errorf("substrateSecretCandidates missing raw secrets: anthropic=%v github=%v", sawAnthropic, sawGitHub)
	}
}

func TestBuildBootstrapFilesForSubstrate_ScrubsStagedHarnessSecretFiles(t *testing.T) {
	const rawAnthropic = "sk-ant-raw-secret-staged-on-disk-9911"
	const otherSecret = "other-secret-must-stay-intact-4422"

	homeDir := t.TempDir()
	secretsDir := filepath.Join(homeDir, ".scion", "harness", "secrets")
	if err := os.MkdirAll(secretsDir, 0o700); err != nil {
		t.Fatalf("mkdir secrets dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(secretsDir, "ANTHROPIC_API_KEY"), []byte(rawAnthropic), 0o600); err != nil {
		t.Fatalf("write ANTHROPIC_API_KEY: %v", err)
	}
	if err := os.WriteFile(filepath.Join(secretsDir, "OTHER_SECRET"), []byte(otherSecret), 0o600); err != nil {
		t.Fatalf("write OTHER_SECRET: %v", err)
	}

	sc := config.V1SubstrateConfig{
		EgressTrustBundles: []string{substrate.EgressMITMTrustBundle, substrate.SystemRootsTrustBundle},
		EgressRules: []config.V1SubstrateEgressRule{
			{
				Hostnames: []string{"api.anthropic.com"},
				Protocol:  substrate.EgressProtocolHTTPS,
				ReplaceHeaders: []config.V1SubstrateCredentialHeader{
					{
						Header:         "x-api-key",
						CredentialURI:  "ate-secret://k8s.io/default/creds/anthropic/api-key",
						PlaceholderEnv: "ANTHROPIC_API_KEY",
					},
				},
			},
		},
	}

	files, err := buildBootstrapFilesForSubstrate(RunConfig{
		UnixUsername: "scion",
		HomeDir:      homeDir,
	}, sc)
	if err != nil {
		t.Fatalf("buildBootstrapFilesForSubstrate() error = %v", err)
	}

	got := make(map[string]string, len(files))
	for _, f := range files {
		raw, err := base64.StdEncoding.DecodeString(f.ContentB64)
		if err != nil {
			t.Fatalf("decode %s: %v", f.Path, err)
		}
		got[filepath.ToSlash(f.Path)] = string(raw)
		if strings.Contains(string(raw), rawAnthropic) {
			t.Errorf("raw secret leaked into bootstrap file %s", f.Path)
		}
	}

	anthPath := filepath.ToSlash(filepath.Clean(filepath.Join(util.GetHomeDir("scion"), ".scion", "harness", "secrets", "ANTHROPIC_API_KEY")))
	if got[anthPath] != substrate.DefaultEgressPlaceholderValue {
		t.Errorf("file %s = %q, want %q", anthPath, got[anthPath], substrate.DefaultEgressPlaceholderValue)
	}
	otherPath := filepath.ToSlash(filepath.Clean(filepath.Join(util.GetHomeDir("scion"), ".scion", "harness", "secrets", "OTHER_SECRET")))
	if got[otherPath] != otherSecret {
		t.Errorf("file %s = %q, want %q", otherPath, got[otherPath], otherSecret)
	}
}

func TestBuildBootstrapEnvForSubstrate_SharedProfileVertexAINotClobbered(t *testing.T) {
	sc := config.V1SubstrateConfig{
		EgressTrustBundles:    []string{substrate.EgressMITMTrustBundle, substrate.SystemRootsTrustBundle},
		EgressDefaultProtocol: substrate.EgressProtocolTLSPassthrough,
		EgressRules: []config.V1SubstrateEgressRule{
			{
				Hostnames: []string{"api.anthropic.com"},
				Protocol:  substrate.EgressProtocolHTTPS,
				ReplaceHeaders: []config.V1SubstrateCredentialHeader{
					{
						Header:         "x-api-key",
						CredentialURI:  "ate-secret://k8s.io/default/creds/anthropic/api-key",
						PlaceholderEnv: "ANTHROPIC_API_KEY",
					},
				},
			},
			{
				Hostnames: []string{"api.example.com"},
				Protocol:  substrate.EgressProtocolHTTPS,
				ReplaceHeaders: []config.V1SubstrateCredentialHeader{
					{
						Header:         "Authorization",
						Prefix:         "Bearer ",
						CredentialURI:  "ate-secret://k8s.io/default/creds/example/token",
						PlaceholderEnv: "CUSTOM_API_TOKEN",
					},
				},
			},
		},
	}

	t.Run("auto-detected Claude vertex-ai preserves regional egress host and skips ANTHROPIC_API_KEY placeholder", func(t *testing.T) {
		cfg := RunConfig{
			UnixUsername: "scion",
			Harness:      harness.New("claude"),
			Env: []string{
				"GOOGLE_CLOUD_PROJECT=my-gcp-project",
				"GOOGLE_CLOUD_REGION=us-central1",
			},
		}
		env := buildBootstrapEnvForSubstrate(cfg, sc)
		if _, exists := env["ANTHROPIC_API_KEY"]; exists {
			t.Errorf("env[ANTHROPIC_API_KEY] = %q, want omitted for vertex-ai agent", env["ANTHROPIC_API_KEY"])
		}
		if env["CUSTOM_API_TOKEN"] != substrate.DefaultEgressPlaceholderValue {
			t.Errorf("env[CUSTOM_API_TOKEN] = %q, want non-auth placeholder populated", env["CUSTOM_API_TOKEN"])
		}
		hosts, err := substrateEgressHostnames(cfg, env, sc)
		if err != nil {
			t.Fatalf("substrateEgressHostnames() error = %v", err)
		}
		if !containsHost(hosts, "us-central1-aiplatform.googleapis.com") {
			t.Errorf("substrateEgressHostnames() = %v, want us-central1-aiplatform.googleapis.com present", hosts)
		}
	})

	t.Run("explicit vertex-ai deletes stray raw ANTHROPIC_API_KEY without injecting placeholder", func(t *testing.T) {
		const rawKey = "sk-ant-stray-raw-secret-7788"
		cfg := RunConfig{
			UnixUsername: "scion",
			Harness:      harness.New("claude"),
			Env: []string{
				"SCION_HARNESS_SELECTED_AUTH=vertex-ai",
				"GOOGLE_CLOUD_PROJECT=my-gcp-project",
				"GOOGLE_CLOUD_REGION=us-east1",
				"ANTHROPIC_API_KEY=" + rawKey,
			},
		}
		env := buildBootstrapEnvForSubstrate(cfg, sc)
		if v, exists := env["ANTHROPIC_API_KEY"]; exists {
			t.Errorf("env[ANTHROPIC_API_KEY] = %q, want deleted for explicit vertex-ai", v)
		}
		for k, v := range env {
			if strings.Contains(v, rawKey) {
				t.Errorf("raw secret leaked into env[%q]", k)
			}
		}
	})

	t.Run("no-auth mode skips harness API key placeholder while keeping non-auth placeholder", func(t *testing.T) {
		cfg := RunConfig{
			UnixUsername: "scion",
			Harness:      harness.New("claude"),
			NoAuth:       true,
		}
		env := buildBootstrapEnvForSubstrate(cfg, sc)
		if _, exists := env["ANTHROPIC_API_KEY"]; exists {
			t.Errorf("env[ANTHROPIC_API_KEY] = %q, want omitted in NoAuth mode", env["ANTHROPIC_API_KEY"])
		}
		if env["CUSTOM_API_TOKEN"] != substrate.DefaultEgressPlaceholderValue {
			t.Errorf("env[CUSTOM_API_TOKEN] = %q, want non-auth placeholder populated", env["CUSTOM_API_TOKEN"])
		}
	})

	t.Run("Claude OAuth token skips ANTHROPIC_API_KEY placeholder", func(t *testing.T) {
		cfg := RunConfig{
			UnixUsername: "scion",
			Harness:      harness.New("claude"),
			Env:          []string{"CLAUDE_CODE_OAUTH_TOKEN=oauth-live-token"},
		}
		env := buildBootstrapEnvForSubstrate(cfg, sc)
		if _, exists := env["ANTHROPIC_API_KEY"]; exists {
			t.Errorf("env[ANTHROPIC_API_KEY] = %q, want omitted when CLAUDE_CODE_OAUTH_TOKEN is set", env["ANTHROPIC_API_KEY"])
		}
	})
}

func loadTestContainerScriptHarness(t *testing.T, name string) *harness.ContainerScriptHarness {
	t.Helper()
	data, err := fs.ReadFile(harnessesEmbed.FS, name+"/config.yaml")
	if err != nil {
		t.Fatalf("read %s/config.yaml: %v", name, err)
	}
	var entry config.HarnessConfigEntry
	if err := yaml.Unmarshal(data, &entry); err != nil {
		t.Fatalf("parse %s/config.yaml: %v", name, err)
	}
	cs, err := harness.NewContainerScriptHarness(t.TempDir(), entry)
	if err != nil {
		t.Fatalf("NewContainerScriptHarness(%s): %v", name, err)
	}
	return cs
}

func TestBuildBootstrapForSubstrate_CodexAuthFileAndSuppressedSecretFiles(t *testing.T) {
	codexCS := loadTestContainerScriptHarness(t, "codex")
	sc := config.V1SubstrateConfig{
		EgressTrustBundles: []string{substrate.EgressMITMTrustBundle, substrate.SystemRootsTrustBundle},
		EgressRules: []config.V1SubstrateEgressRule{
			{
				Hostnames: []string{"api.openai.com"},
				Protocol:  substrate.EgressProtocolHTTPS,
				ReplaceHeaders: []config.V1SubstrateCredentialHeader{
					{
						Header:         "Authorization",
						Prefix:         "Bearer ",
						CredentialURI:  "ate-secret://k8s.io/default/creds/openai/api-key",
						PlaceholderEnv: "CODEX_API_KEY",
					},
				},
			},
		},
	}

	t.Run("codex auth-file staged in HomeDir suppresses CODEX_API_KEY even when ResolvedAuth.Files is empty", func(t *testing.T) {
		homeDir := t.TempDir()
		inputsDir := filepath.Join(homeDir, ".scion", "harness", "inputs")
		secretsDir := filepath.Join(homeDir, ".scion", "harness", "secrets")
		if err := os.MkdirAll(inputsDir, 0o700); err != nil {
			t.Fatalf("mkdir inputs: %v", err)
		}
		if err := os.MkdirAll(secretsDir, 0o700); err != nil {
			t.Fatalf("mkdir secrets: %v", err)
		}
		if err := os.WriteFile(filepath.Join(secretsDir, "CODEX_AUTH"), []byte(`{"token":"real"}`), 0o600); err != nil {
			t.Fatalf("write CODEX_AUTH: %v", err)
		}
		if err := os.WriteFile(filepath.Join(secretsDir, "CODEX_API_KEY"), []byte("sk-stale-raw"), 0o600); err != nil {
			t.Fatalf("write stale CODEX_API_KEY: %v", err)
		}
		if err := os.WriteFile(filepath.Join(inputsDir, "auth-candidates.json"), []byte(`{"file_secret_files":{"CODEX_AUTH":"$HOME/.scion/harness/secrets/CODEX_AUTH"}}`), 0o600); err != nil {
			t.Fatalf("write auth-candidates.json: %v", err)
		}

		cfg := RunConfig{
			UnixUsername: "scion",
			HomeDir:      homeDir,
			Harness:      codexCS,
			ResolvedAuth: &api.ResolvedAuth{Method: "container-script"}, // Files cleared by ApplyAuthSettings
		}
		env := buildBootstrapEnvForSubstrate(cfg, sc)
		if v, exists := env["CODEX_API_KEY"]; exists {
			t.Errorf("env[CODEX_API_KEY] = %q, want suppressed when CODEX_AUTH file secret is staged", v)
		}

		files, err := buildBootstrapFilesForSubstrate(cfg, sc)
		if err != nil {
			t.Fatalf("buildBootstrapFilesForSubstrate: %v", err)
		}
		for _, f := range files {
			if filepath.Base(f.Path) == "CODEX_API_KEY" {
				t.Errorf("suppressed secret file %s should be omitted from bootstrap files", f.Path)
			}
		}
	})

	t.Run("codex CODEX_API_KEY suppressed under NoAuth and explicit auth-file", func(t *testing.T) {
		envNoAuth := buildBootstrapEnvForSubstrate(RunConfig{
			UnixUsername: "scion",
			Harness:      codexCS,
			NoAuth:       true,
		}, sc)
		if v, exists := envNoAuth["CODEX_API_KEY"]; exists {
			t.Errorf("NoAuth env[CODEX_API_KEY] = %q, want suppressed", v)
		}

		envAuthFile := buildBootstrapEnvForSubstrate(RunConfig{
			UnixUsername: "scion",
			Harness:      codexCS,
			Env:          []string{"SCION_HARNESS_SELECTED_AUTH=auth-file"},
		}, sc)
		if v, exists := envAuthFile["CODEX_API_KEY"]; exists {
			t.Errorf("auth-file env[CODEX_API_KEY] = %q, want suppressed", v)
		}
	})

	t.Run("antigravity AGY_TOKEN file secret suppresses GEMINI_API_KEY placeholder", func(t *testing.T) {
		agyData, err := fs.ReadFile(harnessesEmbed.FS, "antigravity/config.yaml")
		if err != nil {
			t.Fatalf("read antigravity/config.yaml: %v", err)
		}
		var agyEntry config.HarnessConfigEntry
		if err := yaml.Unmarshal(agyData, &agyEntry); err != nil {
			t.Fatalf("parse antigravity/config.yaml: %v", err)
		}
		agyCS, err := harness.NewContainerScriptHarness(t.TempDir(), agyEntry)
		if err != nil {
			t.Fatalf("NewContainerScriptHarness(antigravity): %v", err)
		}
		agySC := config.V1SubstrateConfig{
			EgressTrustBundles: []string{substrate.EgressMITMTrustBundle, substrate.SystemRootsTrustBundle},
			EgressRules: []config.V1SubstrateEgressRule{
				{
					Hostnames: []string{"generativelanguage.googleapis.com"},
					Protocol:  substrate.EgressProtocolHTTPS,
					ReplaceHeaders: []config.V1SubstrateCredentialHeader{
						{
							Header:         "x-goog-api-key",
							CredentialURI:  "ate-secret://k8s.io/default/creds/gemini/api-key",
							PlaceholderEnv: "GEMINI_API_KEY",
						},
					},
				},
			},
		}
		env := buildBootstrapEnvForSubstrate(RunConfig{
			UnixUsername: "scion",
			Harness:      agyCS,
			ResolvedSecrets: []api.ResolvedSecret{
				{
					Name:   "AGY_TOKEN",
					Type:   "file",
					Target: "~/.gemini/antigravity-cli/antigravity-oauth-token",
					Value:  `{"token":"real"}`,
				},
			},
		}, agySC)
		if v, exists := env["GEMINI_API_KEY"]; exists {
			t.Errorf("env[GEMINI_API_KEY] = %q, want suppressed when AGY_TOKEN file secret is present", v)
		}

		// Fallback path (nil harness -> hasCompetingFallbackAuth).
		envFallback := buildBootstrapEnvForSubstrate(RunConfig{
			UnixUsername: "scion",
			ResolvedSecrets: []api.ResolvedSecret{
				{
					Name:   "AGY_TOKEN",
					Type:   "file",
					Target: "~/.gemini/antigravity-cli/antigravity-oauth-token",
					Value:  `{"token":"real"}`,
				},
			},
		}, agySC)
		if v, exists := envFallback["GEMINI_API_KEY"]; exists {
			t.Errorf("fallback env[GEMINI_API_KEY] = %q, want suppressed when AGY_TOKEN file secret is present", v)
		}
	})

	t.Run("claude gcloud-adc in ResolvedAuth.Files and staged env_secret_files suppress ANTHROPIC_API_KEY", func(t *testing.T) {
		claudeData, err := fs.ReadFile(harnessesEmbed.FS, "claude/config.yaml")
		if err != nil {
			t.Fatalf("read claude/config.yaml: %v", err)
		}
		var claudeEntry config.HarnessConfigEntry
		if err := yaml.Unmarshal(claudeData, &claudeEntry); err != nil {
			t.Fatalf("parse claude/config.yaml: %v", err)
		}
		claudeCS, err := harness.NewContainerScriptHarness(t.TempDir(), claudeEntry)
		if err != nil {
			t.Fatalf("NewContainerScriptHarness(claude): %v", err)
		}
		claudeSC := config.V1SubstrateConfig{
			EgressTrustBundles: []string{substrate.EgressMITMTrustBundle, substrate.SystemRootsTrustBundle},
			EgressRules: []config.V1SubstrateEgressRule{
				{
					Hostnames: []string{"api.anthropic.com"},
					Protocol:  substrate.EgressProtocolHTTPS,
					ReplaceHeaders: []config.V1SubstrateCredentialHeader{
						{
							Header:         "x-api-key",
							CredentialURI:  "ate-secret://k8s.io/default/creds/anthropic/api-key",
							PlaceholderEnv: "ANTHROPIC_API_KEY",
						},
					},
				},
			},
		}

		// Case 1: gcloud-adc left in ResolvedAuth.Files (empty TargetSuffix in config.yaml).
		envADC := buildBootstrapEnvForSubstrate(RunConfig{
			UnixUsername: "scion",
			Harness:      claudeCS,
			ResolvedAuth: &api.ResolvedAuth{
				Method: "container-script",
				Files: []api.FileMapping{
					{SourcePath: "/tmp/adc.json", ContainerPath: "~/.config/gcloud/application_default_credentials.json"},
				},
			},
		}, claudeSC)
		if v, exists := envADC["ANTHROPIC_API_KEY"]; exists {
			t.Errorf("env[ANTHROPIC_API_KEY] = %q, want suppressed when gcloud-adc is in ResolvedAuth.Files", v)
		}

		// Case 2: recorded CLAUDE_CODE_OAUTH_TOKEN staged in auth-candidates.json env_secret_files.
		homeDir := t.TempDir()
		inputsDir := filepath.Join(homeDir, ".scion", "harness", "inputs")
		if err := os.MkdirAll(inputsDir, 0o700); err != nil {
			t.Fatalf("mkdir inputs: %v", err)
		}
		if err := os.WriteFile(filepath.Join(inputsDir, "auth-candidates.json"),
			[]byte(`{"env_secret_files":{"CLAUDE_CODE_OAUTH_TOKEN":"$HOME/.scion/harness/secrets/CLAUDE_CODE_OAUTH_TOKEN"}}`), 0o600); err != nil {
			t.Fatalf("write auth-candidates.json: %v", err)
		}
		envOAuth := buildBootstrapEnvForSubstrate(RunConfig{
			UnixUsername: "scion",
			HomeDir:      homeDir,
			Harness:      claudeCS,
		}, claudeSC)
		if v, exists := envOAuth["ANTHROPIC_API_KEY"]; exists {
			t.Errorf("env[ANTHROPIC_API_KEY] = %q, want suppressed when CLAUDE_CODE_OAUTH_TOKEN is in env_secret_files", v)
		}

		// Case 3: Bedrock bearer token + region suppress ANTHROPIC_API_KEY placeholder.
		envBedrock := buildBootstrapEnvForSubstrate(RunConfig{
			UnixUsername: "scion",
			Harness:      claudeCS,
			ResolvedAuth: &api.ResolvedAuth{
				Method: "container-script",
				EnvVars: map[string]string{
					"AWS_BEARER_TOKEN_BEDROCK": "placeholder-bedrock-tok",
					"AWS_REGION":               "us-east-1",
				},
			},
		}, claudeSC)
		if v, exists := envBedrock["ANTHROPIC_API_KEY"]; exists {
			t.Errorf("env[ANTHROPIC_API_KEY] = %q, want suppressed when Bedrock auth is present", v)
		}

		// Case 4: Falsy CLAUDE_CODE_USE_BEDROCK=0 / false does NOT suppress ANTHROPIC_API_KEY placeholder.
		for _, falsy := range []string{"0", "false", "FALSE"} {
			envFalsy := buildBootstrapEnvForSubstrate(RunConfig{
				UnixUsername: "scion",
				Harness:      claudeCS,
				Env:          []string{"CLAUDE_CODE_USE_BEDROCK=" + falsy},
			}, claudeSC)
			if envFalsy["ANTHROPIC_API_KEY"] == "" {
				t.Errorf("CLAUDE_CODE_USE_BEDROCK=%q suppressed ANTHROPIC_API_KEY placeholder on claudeCS", falsy)
			}
			// Fallback path (nil harness -> hasCompetingFallbackAuth).
			envFallbackFalsy := buildBootstrapEnvForSubstrate(RunConfig{
				UnixUsername: "scion",
				Env:          []string{"CLAUDE_CODE_USE_BEDROCK=" + falsy},
			}, claudeSC)
			if envFallbackFalsy["ANTHROPIC_API_KEY"] == "" {
				t.Errorf("CLAUDE_CODE_USE_BEDROCK=%q suppressed ANTHROPIC_API_KEY placeholder on fallback path", falsy)
			}
		}

		// Case 5: Fallback path requires Bedrock to be active (truthy flag or token + region).
		for _, truthy := range []string{"1", "true", "TRUE"} {
			envTruthy := buildBootstrapEnvForSubstrate(RunConfig{
				UnixUsername: "scion",
				Env:          []string{"CLAUDE_CODE_USE_BEDROCK=" + truthy},
			}, claudeSC)
			if v, exists := envTruthy["ANTHROPIC_API_KEY"]; exists {
				t.Errorf("CLAUDE_CODE_USE_BEDROCK=%q: env[ANTHROPIC_API_KEY] = %q, want suppressed", truthy, v)
			}
		}
		envStrayToken := buildBootstrapEnvForSubstrate(RunConfig{
			UnixUsername: "scion",
			Env:          []string{"AWS_BEARER_TOKEN_BEDROCK=placeholder-bedrock-tok"},
		}, claudeSC)
		if envStrayToken["ANTHROPIC_API_KEY"] == "" {
			t.Errorf("stray AWS_BEARER_TOKEN_BEDROCK without region suppressed ANTHROPIC_API_KEY placeholder on fallback path")
		}

		// Case 6: Staged AWS_BEARER_TOKEN_BEDROCK + plain AWS_REGION suppress placeholder on fallback path.
		bedrockHome := t.TempDir()
		bedrockInputs := filepath.Join(bedrockHome, ".scion", "harness", "inputs")
		if err := os.MkdirAll(bedrockInputs, 0o700); err != nil {
			t.Fatalf("mkdir inputs: %v", err)
		}
		if err := os.WriteFile(filepath.Join(bedrockInputs, "auth-candidates.json"),
			[]byte(`{"env_secret_files":{"AWS_BEARER_TOKEN_BEDROCK":"$HOME/.scion/harness/secrets/AWS_BEARER_TOKEN_BEDROCK"}}`), 0o600); err != nil {
			t.Fatalf("write auth-candidates.json: %v", err)
		}
		envStagedBedrock := buildBootstrapEnvForSubstrate(RunConfig{
			UnixUsername: "scion",
			HomeDir:      bedrockHome,
			Env:          []string{"AWS_REGION=us-east-1"},
		}, claudeSC)
		if v, exists := envStagedBedrock["ANTHROPIC_API_KEY"]; exists {
			t.Errorf("staged AWS_BEARER_TOKEN_BEDROCK + AWS_REGION: env[ANTHROPIC_API_KEY] = %q, want suppressed", v)
		}
	})
}
