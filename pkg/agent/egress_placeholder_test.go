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

package agent

import (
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
	"gopkg.in/yaml.v3"
)

func embeddedContainerScriptHarness(t *testing.T, name string) (*harness.ContainerScriptHarness, *config.HarnessAuthMetadata) {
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
	return cs, entry.Auth
}

// TestEgressPlaceholderAuth_RawSecretReplacedBeforeApplyAuthSettings proves
// that raw secrets matching a runtime egress placeholder_env are scrubbed
// before ApplyAuthSettings runs, so .scion/harness/secrets/<NAME> on disk
// contains only the non-secret placeholder and never the raw secret.
func TestEgressPlaceholderAuth_RawSecretReplacedBeforeApplyAuthSettings(t *testing.T) {
	const rawSecret = "sk-ant-raw-secret-must-never-touch-disk-8841"
	cs, authMeta := embeddedContainerScriptHarness(t, "claude")
	agentHome := t.TempDir()

	opts := api.StartOptions{
		Name:       "agent-a",
		BrokerMode: true,
		Env:        map[string]string{"ANTHROPIC_API_KEY": rawSecret},
		ResolvedSecrets: []api.ResolvedSecret{
			{Name: "ANTHROPIC_API_KEY", Type: "environment", Target: "ANTHROPIC_API_KEY", Value: rawSecret},
		},
	}
	placeholders := map[string]string{
		"ANTHROPIC_API_KEY": substrate.DefaultEgressPlaceholderValue,
		"CUSTOM_API_TOKEN":  "custom-placeholder",
	}

	authEnvOverlay := buildAuthEnvOverlay(opts.Env, opts.ResolvedSecrets)
	sanitizeEgressPlaceholderSecrets(&opts, authEnvOverlay, authMeta, placeholders)

	if opts.Env["ANTHROPIC_API_KEY"] != substrate.DefaultEgressPlaceholderValue {
		t.Fatalf("opts.Env[ANTHROPIC_API_KEY] = %q, want placeholder", opts.Env["ANTHROPIC_API_KEY"])
	}
	if opts.ResolvedSecrets[0].Value != substrate.DefaultEgressPlaceholderValue {
		t.Fatalf("opts.ResolvedSecrets[0].Value = %q, want placeholder", opts.ResolvedSecrets[0].Value)
	}
	if opts.Env["CUSTOM_API_TOKEN"] != "custom-placeholder" {
		t.Fatalf("opts.Env[CUSTOM_API_TOKEN] = %q, want custom-placeholder", opts.Env["CUSTOM_API_TOKEN"])
	}

	auth := harness.GatherAuthWithEnv(authEnvOverlay, false, authMeta)
	autoDetectAuthSelectedType(&auth, authMeta, &opts)
	applyEgressPlaceholderAuth(&auth, authMeta, &opts, placeholders)

	resolved, err := cs.ResolveAuth(auth)
	if err != nil {
		t.Fatalf("ResolveAuth: %v", err)
	}
	if err := cs.ApplyAuthSettings(agentHome, resolved); err != nil {
		t.Fatalf("ApplyAuthSettings: %v", err)
	}
	if err := cs.CheckStagedAuth(harness.AuthCheckInputs{AgentHome: agentHome, Env: opts.Env}); err != nil {
		t.Fatalf("CheckStagedAuth: %v", err)
	}

	stagedPath := filepath.Join(agentHome, ".scion", "harness", "secrets", "ANTHROPIC_API_KEY")
	data, err := os.ReadFile(stagedPath)
	if err != nil {
		t.Fatalf("read staged secret %s: %v", stagedPath, err)
	}
	if string(data) != substrate.DefaultEgressPlaceholderValue {
		t.Errorf("staged secret file = %q, want %q", string(data), substrate.DefaultEgressPlaceholderValue)
	}
	if strings.Contains(string(data), rawSecret) {
		t.Errorf("raw secret leaked into staged secret file %s", stagedPath)
	}
}

// TestEgressPlaceholderAuth_ZeroSecretSatisfiesCheckStagedAuth proves that
// zero-secret Hub deployments (no raw API key in opts.Env or ResolvedSecrets)
// satisfy CheckStagedAuth and stage the placeholder in .scion/harness/secrets/
// for claude, codex, and gemini-cli under both auto-detect and explicit api-key.
func TestEgressPlaceholderAuth_ZeroSecretSatisfiesCheckStagedAuth(t *testing.T) {
	cases := []struct {
		name        string
		harnessName string
		envKey      string
		harnessAuth string
	}{
		{name: "claude auto-detect", harnessName: "claude", envKey: "ANTHROPIC_API_KEY", harnessAuth: ""},
		{name: "claude explicit api-key", harnessName: "claude", envKey: "ANTHROPIC_API_KEY", harnessAuth: "api-key"},
		{name: "codex explicit api-key", harnessName: "codex", envKey: "OPENAI_API_KEY", harnessAuth: "api-key"},
		{name: "gemini-cli auto-detect", harnessName: "gemini-cli", envKey: "GEMINI_API_KEY", harnessAuth: ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cs, authMeta := embeddedContainerScriptHarness(t, tc.harnessName)
			agentHome := t.TempDir()

			opts := api.StartOptions{
				Name:        "agent-zero-secret",
				BrokerMode:  true,
				HarnessAuth: tc.harnessAuth,
			}
			placeholders := map[string]string{
				tc.envKey: substrate.DefaultEgressPlaceholderValue,
			}

			authEnvOverlay := buildAuthEnvOverlay(opts.Env, opts.ResolvedSecrets)
			sanitizeEgressPlaceholderSecrets(&opts, authEnvOverlay, authMeta, placeholders)

			auth := harness.GatherAuthWithEnv(authEnvOverlay, false, authMeta)
			if opts.HarnessAuth != "" {
				auth.SelectedType = opts.HarnessAuth
			}
			autoDetectAuthSelectedType(&auth, authMeta, &opts)
			applyEgressPlaceholderAuth(&auth, authMeta, &opts, placeholders)

			if auth.SelectedType != "api-key" {
				t.Fatalf("auth.SelectedType = %q, want %q", auth.SelectedType, "api-key")
			}

			resolved, err := cs.ResolveAuth(auth)
			if err != nil {
				t.Fatalf("ResolveAuth: %v", err)
			}
			if err := cs.ApplyAuthSettings(agentHome, resolved); err != nil {
				t.Fatalf("ApplyAuthSettings: %v", err)
			}
			if err := cs.CheckStagedAuth(harness.AuthCheckInputs{AgentHome: agentHome, Env: opts.Env}); err != nil {
				t.Fatalf("CheckStagedAuth: %v", err)
			}

			stagedPath := filepath.Join(agentHome, ".scion", "harness", "secrets", tc.envKey)
			data, err := os.ReadFile(stagedPath)
			if err != nil {
				t.Fatalf("expected staged secret file %s: %v", stagedPath, err)
			}
			if string(data) != substrate.DefaultEgressPlaceholderValue {
				t.Errorf("staged %s = %q, want %q", tc.envKey, string(data), substrate.DefaultEgressPlaceholderValue)
			}
		})
	}
}

// TestEgressPlaceholderAuth_DoesNotHijackVertexAIOrOAuth proves that a shared
// Substrate profile configuring placeholder_env: ANTHROPIC_API_KEY does not
// override an agent using vertex-ai or oauth-token auth.
func TestEgressPlaceholderAuth_DoesNotHijackVertexAIOrOAuth(t *testing.T) {
	placeholders := map[string]string{
		"ANTHROPIC_API_KEY": substrate.DefaultEgressPlaceholderValue,
	}

	t.Run("auto-detected vertex-ai with gcloud-adc preserved", func(t *testing.T) {
		cs, authMeta := embeddedContainerScriptHarness(t, "claude")
		agentHome := t.TempDir()
		opts := api.StartOptions{
			Name:       "agent-vertex",
			BrokerMode: true,
			Env: map[string]string{
				"GOOGLE_CLOUD_PROJECT": "my-gcp-project",
				"GOOGLE_CLOUD_REGION":  "us-central1",
			},
			ResolvedSecrets: []api.ResolvedSecret{
				{Name: "gcloud-adc", Type: "file", Target: "/home/scion/.config/gcloud/application_default_credentials.json", Value: `{"type":"authorized_user"}`},
			},
		}

		authEnvOverlay := buildAuthEnvOverlay(opts.Env, opts.ResolvedSecrets)
		sanitizeEgressPlaceholderSecrets(&opts, authEnvOverlay, authMeta, placeholders)

		auth := harness.GatherAuthWithEnv(authEnvOverlay, false, authMeta)
		harness.OverlayFileSecrets(&auth, opts.ResolvedSecrets, authMeta)
		autoDetectAuthSelectedType(&auth, authMeta, &opts)
		applyEgressPlaceholderAuth(&auth, authMeta, &opts, placeholders)

		if auth.SelectedType != "vertex-ai" {
			t.Fatalf("auth.SelectedType = %q, want vertex-ai", auth.SelectedType)
		}
		if _, exists := auth.EnvVars["ANTHROPIC_API_KEY"]; exists {
			t.Errorf("auth.EnvVars unexpectedly contains ANTHROPIC_API_KEY for vertex-ai agent")
		}
		resolved, err := cs.ResolveAuth(auth)
		if err != nil {
			t.Fatalf("ResolveAuth: %v", err)
		}
		for i := range resolved.Files {
			resolved.Files[i].SourcePath = ""
		}
		if err := cs.ApplyAuthSettings(agentHome, resolved); err != nil {
			t.Fatalf("ApplyAuthSettings: %v", err)
		}
		if _, err := os.Stat(filepath.Join(agentHome, ".scion", "harness", "secrets", "ANTHROPIC_API_KEY")); !os.IsNotExist(err) {
			t.Errorf("unexpected ANTHROPIC_API_KEY staged for vertex-ai agent (stat err=%v)", err)
		}
	})

	t.Run("explicit vertex-ai drops stray ANTHROPIC_API_KEY before staging", func(t *testing.T) {
		cs, authMeta := embeddedContainerScriptHarness(t, "claude")
		agentHome := t.TempDir()
		opts := api.StartOptions{
			Name:        "agent-vertex-explicit",
			BrokerMode:  true,
			HarnessAuth: "vertex-ai",
			Env: map[string]string{
				"GOOGLE_CLOUD_PROJECT": "my-gcp-project",
				"GOOGLE_CLOUD_REGION":  "us-central1",
				"ANTHROPIC_API_KEY":    "sk-ant-stray-raw",
			},
		}

		authEnvOverlay := buildAuthEnvOverlay(opts.Env, opts.ResolvedSecrets)
		sanitizeEgressPlaceholderSecrets(&opts, authEnvOverlay, authMeta, placeholders)

		auth := harness.GatherAuthWithEnv(authEnvOverlay, false, authMeta)
		auth.SelectedType = opts.HarnessAuth
		autoDetectAuthSelectedType(&auth, authMeta, &opts)
		applyEgressPlaceholderAuth(&auth, authMeta, &opts, placeholders)

		if _, exists := auth.EnvVars["ANTHROPIC_API_KEY"]; exists {
			t.Errorf("auth.EnvVars unexpectedly kept ANTHROPIC_API_KEY for explicit vertex-ai")
		}
		resolved, err := cs.ResolveAuth(auth)
		if err != nil {
			t.Fatalf("ResolveAuth: %v", err)
		}
		if err := cs.ApplyAuthSettings(agentHome, resolved); err != nil {
			t.Fatalf("ApplyAuthSettings: %v", err)
		}
		if _, err := os.Stat(filepath.Join(agentHome, ".scion", "harness", "secrets", "ANTHROPIC_API_KEY")); !os.IsNotExist(err) {
			t.Errorf("unexpected ANTHROPIC_API_KEY staged for explicit vertex-ai (stat err=%v)", err)
		}
	})

	t.Run("oauth-token preserved", func(t *testing.T) {
		_, authMeta := embeddedContainerScriptHarness(t, "claude")
		opts := api.StartOptions{
			Name:       "agent-oauth",
			BrokerMode: true,
			Env:        map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": "oauth-tok"},
		}
		authEnvOverlay := buildAuthEnvOverlay(opts.Env, opts.ResolvedSecrets)
		sanitizeEgressPlaceholderSecrets(&opts, authEnvOverlay, authMeta, placeholders)

		auth := harness.GatherAuthWithEnv(authEnvOverlay, false, authMeta)
		autoDetectAuthSelectedType(&auth, authMeta, &opts)
		applyEgressPlaceholderAuth(&auth, authMeta, &opts, placeholders)

		if auth.SelectedType != "oauth-token" {
			t.Fatalf("auth.SelectedType = %q, want oauth-token", auth.SelectedType)
		}
		if _, exists := auth.EnvVars["ANTHROPIC_API_KEY"]; exists {
			t.Errorf("auth.EnvVars unexpectedly contains ANTHROPIC_API_KEY for oauth-token agent")
		}
	})
}

// TestEgressPlaceholderAuth_LocalModeHostEnvScrubbed proves that in local mode
// (BrokerMode=false), a raw API key gathered from the workstation's os.Getenv
// is replaced with the non-secret placeholder before ApplyAuthSettings writes
// .scion/harness/secrets/<NAME> to disk.
func TestEgressPlaceholderAuth_LocalModeHostEnvScrubbed(t *testing.T) {
	const rawHostSecret = "sk-ant-workstation-host-env-secret-7731"
	t.Setenv("ANTHROPIC_API_KEY", rawHostSecret)

	cs, authMeta := embeddedContainerScriptHarness(t, "claude")
	agentHome := t.TempDir()

	opts := api.StartOptions{
		Name:       "agent-local",
		BrokerMode: false,
	}
	placeholders := map[string]string{
		"ANTHROPIC_API_KEY": substrate.DefaultEgressPlaceholderValue,
	}

	authEnvOverlay := buildAuthEnvOverlay(opts.Env, opts.ResolvedSecrets)
	sanitizeEgressPlaceholderSecrets(&opts, authEnvOverlay, authMeta, placeholders)

	// Local mode passes localSources=true so GatherAuthWithEnv reads os.Getenv.
	auth := harness.GatherAuthWithEnv(authEnvOverlay, true, authMeta)
	if auth.EnvVars["ANTHROPIC_API_KEY"] != rawHostSecret {
		t.Fatalf("test setup: expected GatherAuthWithEnv to read host ANTHROPIC_API_KEY, got %q", auth.EnvVars["ANTHROPIC_API_KEY"])
	}

	applyEgressPlaceholderAuth(&auth, authMeta, &opts, placeholders)
	if auth.EnvVars["ANTHROPIC_API_KEY"] != substrate.DefaultEgressPlaceholderValue {
		t.Fatalf("auth.EnvVars[ANTHROPIC_API_KEY] = %q, want %q", auth.EnvVars["ANTHROPIC_API_KEY"], substrate.DefaultEgressPlaceholderValue)
	}

	resolved, err := cs.ResolveAuth(auth)
	if err != nil {
		t.Fatalf("ResolveAuth: %v", err)
	}
	if err := cs.ApplyAuthSettings(agentHome, resolved); err != nil {
		t.Fatalf("ApplyAuthSettings: %v", err)
	}

	stagedPath := filepath.Join(agentHome, ".scion", "harness", "secrets", "ANTHROPIC_API_KEY")
	data, err := os.ReadFile(stagedPath)
	if err != nil {
		t.Fatalf("read staged secret %s: %v", stagedPath, err)
	}
	if string(data) != substrate.DefaultEgressPlaceholderValue {
		t.Errorf("staged secret = %q, want %q", string(data), substrate.DefaultEgressPlaceholderValue)
	}
	if strings.Contains(string(data), rawHostSecret) {
		t.Errorf("raw workstation host secret leaked to %s", stagedPath)
	}
}

// TestEgressPlaceholderAuth_ExactRevisionRestartExcludesRecordedSecret proves
// that on an exact-revision restart, a stale raw secret previously recorded in
// agentDir/harness-secrets/ is neither restored into agentHome nor preserved
// in the secrets record once its key is managed by an egress placeholder_env.
func TestEgressPlaceholderAuth_ExactRevisionRestartExcludesRecordedSecret(t *testing.T) {
	agentDir := t.TempDir()
	agentHome := t.TempDir()
	id := &harnessConfigIdentity{
		Name:     "claude",
		Source:   "global",
		Revision: "rev-1",
	}

	// Simulate an earlier run that staged both a raw ANTHROPIC_API_KEY and a
	// non-placeholder file secret (gcloud-adc) and recorded them.
	secretsDir := filepath.Join(agentHome, ".scion", "harness", "secrets")
	if err := os.MkdirAll(secretsDir, 0o700); err != nil {
		t.Fatalf("mkdir secrets: %v", err)
	}
	if err := os.WriteFile(filepath.Join(secretsDir, "ANTHROPIC_API_KEY"), []byte("sk-ant-stale-recorded-9912"), 0o600); err != nil {
		t.Fatalf("write ANTHROPIC_API_KEY: %v", err)
	}
	if err := os.WriteFile(filepath.Join(secretsDir, "gcloud-adc"), []byte(`{"type":"authorized_user"}`), 0o600); err != nil {
		t.Fatalf("write gcloud-adc: %v", err)
	}
	if _, err := recordSecrets(agentDir, agentHome, "agent-restart", recordUpdate{
		Names:          []string{"ANTHROPIC_API_KEY", "gcloud-adc"},
		Current:        id,
		FreshSatisfied: true,
	}); err != nil {
		t.Fatalf("seed recordSecrets: %v", err)
	}

	// Restart into a fresh home with ANTHROPIC_API_KEY now managed by egress
	// placeholder_env (same harness-config revision).
	restartHome := t.TempDir()
	placeholders := map[string]string{
		"ANTHROPIC_API_KEY": substrate.DefaultEgressPlaceholderValue,
	}
	restored, err := restoreSecretsRecordExcluding(agentDir, restartHome, "agent-restart", id, func(string) bool { return true }, placeholders)
	if err != nil {
		t.Fatalf("restoreSecretsRecordExcluding: %v", err)
	}
	for _, name := range restored {
		if name == "ANTHROPIC_API_KEY" {
			t.Errorf("restored = %v, ANTHROPIC_API_KEY must be excluded on exact-revision restart", restored)
		}
	}
	if _, err := os.Stat(filepath.Join(restartHome, ".scion", "harness", "secrets", "ANTHROPIC_API_KEY")); !os.IsNotExist(err) {
		t.Errorf("stale raw ANTHROPIC_API_KEY should not be restored into restartHome (stat err=%v)", err)
	}
	if _, err := os.Stat(filepath.Join(restartHome, ".scion", "harness", "secrets", "gcloud-adc")); err != nil {
		t.Errorf("non-placeholder secret gcloud-adc should still be restored: %v", err)
	}

	// Updating the record with only gcloud-adc (even when FreshSatisfied=false)
	// should replace the record and purge the stale raw ANTHROPIC_API_KEY.
	replaced, err := recordSecrets(agentDir, restartHome, "agent-restart", recordUpdate{
		Names:          []string{"gcloud-adc"},
		Current:        id,
		FreshSatisfied: false,
		Exclude:        placeholders,
	})
	if err != nil {
		t.Fatalf("recordSecrets update: %v", err)
	}
	if !replaced {
		t.Fatalf("recordSecrets replaced = false, want true so stale excluded secret is purged")
	}
	if _, err := os.Stat(filepath.Join(agentDir, config.HarnessSecretsRecordDirName, "ANTHROPIC_API_KEY")); !os.IsNotExist(err) {
		t.Errorf("stale raw ANTHROPIC_API_KEY should be purged from harness-secrets record (stat err=%v)", err)
	}
}
