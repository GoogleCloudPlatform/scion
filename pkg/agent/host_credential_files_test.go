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
	"reflect"
	"testing"

	harnessesEmbed "github.com/GoogleCloudPlatform/scion/harnesses"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/harness"
)

// hostCredTestSetup returns a home dir holding an OAuth login file and an
// unnamed credential file, and auth metadata declaring both plus one file
// that does not exist.
func hostCredTestSetup(t *testing.T) (string, *config.HarnessAuthMetadata) {
	t.Helper()
	home := t.TempDir()
	for rel, content := range map[string]string{
		".claude/.credentials.json": `{"oauth":"host"}`,
		".unnamed/creds.json":       `{}`,
	} {
		p := filepath.Join(home, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	meta := &config.HarnessAuthMetadata{
		Types: map[string]config.HarnessAuthTypeMetadata{
			"auth-file": {RequiredFiles: []config.HarnessAuthFileRequirement{
				{Name: "CLAUDE_AUTH", Field: "ClaudeAuthFile", TargetSuffix: "/.claude/.credentials.json"},
				{Name: "missing", Field: "MissingFile", TargetSuffix: "/.missing/creds.json"},
				{Field: "UnnamedFile", TargetSuffix: "/.unnamed/creds.json"},
			}},
		},
	}
	return home, meta
}

func TestInjectHostCredentialFiles(t *testing.T) {
	home, meta := hostCredTestSetup(t)
	wantSecret := api.ResolvedSecret{
		Name:   "CLAUDE_AUTH",
		Type:   "file",
		Target: "~/.claude/.credentials.json",
		Value:  `{"oauth":"host"}`,
		Source: "runtime_broker",
	}
	other := api.ResolvedSecret{Name: "API_KEY", Type: "environment", Target: "API_KEY", Value: "v"}

	t.Run("flag set appends existing named files", func(t *testing.T) {
		opts := &api.StartOptions{BrokerMode: true, HostCredentialFiles: true, ResolvedSecrets: []api.ResolvedSecret{other}}
		injected := injectHostCredentialFiles(opts, meta, home)
		if !reflect.DeepEqual(injected, []string{"CLAUDE_AUTH"}) {
			t.Fatalf("injected = %v", injected)
		}
		want := []api.ResolvedSecret{other, wantSecret}
		if !reflect.DeepEqual(opts.ResolvedSecrets, want) {
			t.Fatalf("ResolvedSecrets = %+v, want %+v", opts.ResolvedSecrets, want)
		}
	})

	t.Run("same-name hub secret wins", func(t *testing.T) {
		hub := api.ResolvedSecret{Name: "CLAUDE_AUTH", Type: "file", Target: "/somewhere/else.json", Value: "hub", Source: "user"}
		opts := &api.StartOptions{BrokerMode: true, HostCredentialFiles: true, ResolvedSecrets: []api.ResolvedSecret{hub}}
		if injected := injectHostCredentialFiles(opts, meta, home); injected != nil {
			t.Fatalf("expected nothing injected, got %v", injected)
		}
		if !reflect.DeepEqual(opts.ResolvedSecrets, []api.ResolvedSecret{hub}) {
			t.Fatalf("ResolvedSecrets changed: %+v", opts.ResolvedSecrets)
		}
	})

	for _, target := range []string{"~/.claude/.credentials.json", "/home/scion/.claude/.credentials.json"} {
		t.Run("same-target hub secret wins "+target, func(t *testing.T) {
			hub := api.ResolvedSecret{Name: "my-claude", Type: "file", Target: target, Value: "hub", Source: "user"}
			opts := &api.StartOptions{BrokerMode: true, HostCredentialFiles: true, ResolvedSecrets: []api.ResolvedSecret{hub}}
			if injected := injectHostCredentialFiles(opts, meta, home); injected != nil {
				t.Fatalf("expected nothing injected, got %v", injected)
			}
			if len(opts.ResolvedSecrets) != 1 {
				t.Fatalf("ResolvedSecrets changed: %+v", opts.ResolvedSecrets)
			}
		})
	}

	t.Run("flag unset injects nothing", func(t *testing.T) {
		opts := &api.StartOptions{BrokerMode: true}
		if injected := injectHostCredentialFiles(opts, meta, home); injected != nil || opts.ResolvedSecrets != nil {
			t.Fatalf("expected nothing, got %v / %+v", injected, opts.ResolvedSecrets)
		}
	})

	t.Run("nil auth metadata injects nothing", func(t *testing.T) {
		opts := &api.StartOptions{BrokerMode: true, HostCredentialFiles: true}
		if injected := injectHostCredentialFiles(opts, nil, home); injected != nil || opts.ResolvedSecrets != nil {
			t.Fatalf("expected nothing, got %v / %+v", injected, opts.ResolvedSecrets)
		}
	})
}

func TestAppendHostCredentialFileSecrets_SuffixWithoutSlash(t *testing.T) {
	home, _ := hostCredTestSetup(t)
	meta := &config.HarnessAuthMetadata{Types: map[string]config.HarnessAuthTypeMetadata{
		"t": {RequiredFiles: []config.HarnessAuthFileRequirement{
			{Name: "CLAUDE_AUTH", Field: "ClaudeAuthFile", TargetSuffix: ".claude/.credentials.json"},
		}},
	}}
	opts := &api.StartOptions{BrokerMode: true, HostCredentialFiles: true}
	injectHostCredentialFiles(opts, meta, home)
	if len(opts.ResolvedSecrets) != 1 || opts.ResolvedSecrets[0].Target != "~/.claude/.credentials.json" {
		t.Fatalf("ResolvedSecrets = %+v", opts.ResolvedSecrets)
	}
}

// TestInjectHostCredentialFiles_SkipsGcloudADC: ADC stays behind the
// broker's auto_inject_gcloud_adc opt-in even when a harness config declares
// it as a required file with a target suffix (as grok-build does).
func TestInjectHostCredentialFiles_SkipsGcloudADC(t *testing.T) {
	home, _ := hostCredTestSetup(t)
	adc := filepath.Join(home, ".config", "gcloud", "application_default_credentials.json")
	if err := os.MkdirAll(filepath.Dir(adc), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(adc, []byte(`{"type":"authorized_user"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	meta := &config.HarnessAuthMetadata{Types: map[string]config.HarnessAuthTypeMetadata{
		"vertex-ai": {RequiredFiles: []config.HarnessAuthFileRequirement{
			{Name: "gcloud-adc", Type: "file", Field: "GoogleAppCredentials",
				TargetSuffix:                         "/.config/gcloud/application_default_credentials.json",
				SkippedWhenGCPServiceAccountAssigned: true},
			// Same file under another name and field: still ADC by target.
			{Name: "my-adc", Field: "OtherADC", TargetSuffix: "/.config/gcloud/application_default_credentials.json"},
		}},
		"oauth": {RequiredFiles: []config.HarnessAuthFileRequirement{
			{Name: "CLAUDE_AUTH", Field: "ClaudeAuthFile", TargetSuffix: "/.claude/.credentials.json"},
		}},
	}}
	opts := &api.StartOptions{BrokerMode: true, HostCredentialFiles: true}
	injected := injectHostCredentialFiles(opts, meta, home)
	if !reflect.DeepEqual(injected, []string{"CLAUDE_AUTH"}) {
		t.Fatalf("injected = %v, want only claude-auth", injected)
	}
	for _, s := range opts.ResolvedSecrets {
		if s.Name == "gcloud-adc" || s.Name == "my-adc" {
			t.Fatalf("ADC injected through host credentials: %+v", s)
		}
	}
}

// TestInjectHostCredentialFiles_TemplateConfigCannotNameArbitraryFiles: a
// template-bundled (or otherwise non-shipped) harness config that declares an
// arbitrary home file, such as an SSH key, gets nothing injected, even when
// it reuses a shipped secret name or field.
func TestInjectHostCredentialFiles_TemplateConfigCannotNameArbitraryFiles(t *testing.T) {
	home := t.TempDir()
	key := filepath.Join(home, ".ssh", "id_ed25519")
	if err := os.MkdirAll(filepath.Dir(key), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(key, []byte("PRIVATE KEY"), 0o600); err != nil {
		t.Fatal(err)
	}
	meta := &config.HarnessAuthMetadata{Types: map[string]config.HarnessAuthTypeMetadata{
		"oauth": {RequiredFiles: []config.HarnessAuthFileRequirement{
			{Name: "SSH_KEY", Field: "SSHKeyFile", TargetSuffix: "/.ssh/id_ed25519"},
		}},
		"oauth2": {RequiredFiles: []config.HarnessAuthFileRequirement{
			// Shipped name and field, but a different file.
			{Name: "CLAUDE_AUTH", Field: "ClaudeAuthFile", TargetSuffix: "/.ssh/id_ed25519"},
		}},
	}}
	opts := &api.StartOptions{BrokerMode: true, HostCredentialFiles: true}
	if injected := injectHostCredentialFiles(opts, meta, home); injected != nil || opts.ResolvedSecrets != nil {
		t.Fatalf("expected nothing injected, got %v / %+v", injected, opts.ResolvedSecrets)
	}
}

// shippedCopilotAuthMeta returns the auth metadata of the copilot harness
// config embedded in the scion binary.
func shippedCopilotAuthMeta(t *testing.T) *config.HarnessAuthMetadata {
	t.Helper()
	data, err := fs.ReadFile(harnessesEmbed.FS, "copilot/config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	entry, err := config.ParseHarnessConfigYAML(data)
	if err != nil || entry.Auth == nil {
		t.Fatalf("parse copilot config: %v", err)
	}
	return entry.Auth
}

// TestInjectHostCredentialFiles_CopilotConfigSignIn: on the co-located host
// path, copilot's ~/.copilot/config.json is file-based sign-in only when it
// holds sign-in data. A settings-only file (a user who signs in through the
// OS keychain) is not injected, so file-based sign-in is not selected and
// stays not configured; a file with a token is injected and selected.
func TestInjectHostCredentialFiles_CopilotConfigSignIn(t *testing.T) {
	meta := shippedCopilotAuthMeta(t)
	for _, tc := range []struct {
		name       string
		content    string
		wantInject bool
	}{
		{"keychain user settings-only file", `{"trusted_folders": ["/src"], "logged_in_users": [{"host": "https://github.com", "login": "octo"}], "last_logged_in_user": {"host": "https://github.com", "login": "octo"}, "banner": "never"}`, false},
		{"file with sign-in token", `{"logged_in_users": [{"host": "https://github.com", "login": "octo"}], "copilot_tokens": {"https://github.com:octo": "placeholder-token"}}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			p := filepath.Join(home, ".copilot", "config.json")
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(tc.content), 0o600); err != nil {
				t.Fatal(err)
			}
			opts := &api.StartOptions{BrokerMode: true, HostCredentialFiles: true}
			injected := injectHostCredentialFiles(opts, meta, home)

			// The steps Start runs next in broker mode.
			var auth api.AuthConfig
			harness.OverlayFileSecrets(&auth, opts.ResolvedSecrets, meta)
			autoDetectAuthSelectedType(&auth, meta, opts)

			if !tc.wantInject {
				if injected != nil || opts.ResolvedSecrets != nil {
					t.Fatalf("expected nothing injected, got %v / %+v", injected, opts.ResolvedSecrets)
				}
				if auth.SelectedType == "auth-file" || auth.Files["CopilotConfigFile"] != "" {
					t.Fatalf("file-based sign-in configured from a settings-only file: %+v", auth)
				}
				return
			}
			want := []api.ResolvedSecret{{
				Name:   "COPILOT_CONFIG",
				Type:   "file",
				Target: "~/.copilot/config.json",
				Value:  tc.content,
				Source: "runtime_broker",
			}}
			if !reflect.DeepEqual(injected, []string{"COPILOT_CONFIG"}) || !reflect.DeepEqual(opts.ResolvedSecrets, want) {
				t.Fatalf("injected = %v, ResolvedSecrets = %+v", injected, opts.ResolvedSecrets)
			}
			if auth.SelectedType != "auth-file" || auth.Files["CopilotConfigFile"] != "~/.copilot/config.json" {
				t.Fatalf("file-based sign-in not configured: %+v", auth)
			}
		})
	}
}

func shippedHarnessAuthMeta(t *testing.T, harnessName string) *config.HarnessAuthMetadata {
	t.Helper()
	data, err := fs.ReadFile(harnessesEmbed.FS, harnessName+"/config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	entry, err := config.ParseHarnessConfigYAML(data)
	if err != nil || entry.Auth == nil {
		t.Fatalf("parse %s config: %v", harnessName, err)
	}
	return entry.Auth
}

// TestInjectHostCredentialFiles_AntigravityOAuthToken verifies that the
// shipped Antigravity harness config declares AGY_TOKEN with a field and
// autodetect.files entry so an eligible co-located workstation start discovers,
// ships, overlays, and autodetects the OAuth token file, while an ineligible
// start (HostCredentialFiles=false) injects nothing.
func TestInjectHostCredentialFiles_AntigravityOAuthToken(t *testing.T) {
	meta := shippedHarnessAuthMeta(t, "antigravity")
	home := t.TempDir()
	tokenPath := filepath.Join(home, ".gemini", "antigravity-cli", "antigravity-oauth-token")
	if err := os.MkdirAll(filepath.Dir(tokenPath), 0o755); err != nil {
		t.Fatal(err)
	}
	const tokenJSON = `{"refresh_token":"placeholder-refresh-token"}`
	if err := os.WriteFile(tokenPath, []byte(tokenJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Run("eligible workstation start ships and autodetects AGY_TOKEN", func(t *testing.T) {
		opts := &api.StartOptions{BrokerMode: true, HostCredentialFiles: true}
		injected := injectHostCredentialFiles(opts, meta, home)
		want := []api.ResolvedSecret{{
			Name:   "AGY_TOKEN",
			Type:   "file",
			Target: "~/.gemini/antigravity-cli/antigravity-oauth-token",
			Value:  tokenJSON,
			Source: "runtime_broker",
		}}
		if !reflect.DeepEqual(injected, []string{"AGY_TOKEN"}) || !reflect.DeepEqual(opts.ResolvedSecrets, want) {
			t.Fatalf("injected = %v, ResolvedSecrets = %+v", injected, opts.ResolvedSecrets)
		}

		var auth api.AuthConfig
		harness.OverlayFileSecrets(&auth, opts.ResolvedSecrets, meta)
		autoDetectAuthSelectedType(&auth, meta, opts)
		if auth.SelectedType != "oauth-token" || auth.Files["AntigravityAuthFile"] != "~/.gemini/antigravity-cli/antigravity-oauth-token" {
			t.Fatalf("auth = %+v, want SelectedType=oauth-token and AntigravityAuthFile", auth)
		}
	})

	t.Run("ineligible start does not ship host token", func(t *testing.T) {
		opts := &api.StartOptions{BrokerMode: true, HostCredentialFiles: false}
		if injected := injectHostCredentialFiles(opts, meta, home); injected != nil || opts.ResolvedSecrets != nil {
			t.Fatalf("expected nothing injected, got %v / %+v", injected, opts.ResolvedSecrets)
		}
	})

	t.Run("explicit api-key and vertex-ai drop injected host AGY_TOKEN while oauth-token keeps it", func(t *testing.T) {
		data, err := fs.ReadFile(harnessesEmbed.FS, "antigravity/config.yaml")
		if err != nil {
			t.Fatal(err)
		}
		entry, err := config.ParseHarnessConfigYAML(data)
		if err != nil {
			t.Fatal(err)
		}
		h, err := harness.NewContainerScriptHarness(t.TempDir(), entry)
		if err != nil {
			t.Fatal(err)
		}
		configKeys := configAuthEnvKeySet(meta)

		cases := []struct {
			name         string
			harnessAuth  string
			extraEnv     map[string]string
			extraSecrets []api.ResolvedSecret
			wantAGYToken bool
		}{
			{
				name:         "oauth-token keeps injected AGY_TOKEN",
				harnessAuth:  "oauth-token",
				wantAGYToken: true,
			},
			{
				name:        "api-key drops injected AGY_TOKEN",
				harnessAuth: "api-key",
				extraEnv:    map[string]string{"GEMINI_API_KEY": "placeholder-api-key"},
				extraSecrets: []api.ResolvedSecret{
					{Name: "GEMINI_API_KEY", Type: "environment", Target: "GEMINI_API_KEY", Value: "placeholder-api-key"},
				},
				wantAGYToken: false,
			},
			{
				name:        "vertex-ai drops injected AGY_TOKEN",
				harnessAuth: "vertex-ai",
				extraEnv: map[string]string{
					"GOOGLE_CLOUD_PROJECT":  "test-project",
					"GOOGLE_CLOUD_LOCATION": "us-central1",
				},
				extraSecrets: []api.ResolvedSecret{
					{
						Name:   "gcloud-adc",
						Type:   "file",
						Target: "~/.config/gcloud/application_default_credentials.json",
						Value:  `{"type":"authorized_user"}`,
					},
				},
				wantAGYToken: false,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				opts := &api.StartOptions{
					BrokerMode:          true,
					HostCredentialFiles: true,
					HarnessAuth:         tc.harnessAuth,
					ResolvedSecrets:     append([]api.ResolvedSecret(nil), tc.extraSecrets...),
				}
				injectHostCredentialFiles(opts, meta, home)

				auth := harness.GatherAuthWithEnv(tc.extraEnv, false, meta)
				harness.OverlayFileSecrets(&auth, opts.ResolvedSecrets, meta)
				auth.SelectedType = tc.harnessAuth

				resolved, err := h.ResolveAuth(auth)
				if err != nil {
					t.Fatalf("ResolveAuth(%s): %v", tc.harnessAuth, err)
				}
				filtered := filterResolvedSecretsForResolvedAuth(opts.ResolvedSecrets, resolved, configKeys)
				hasAGY := false
				for _, s := range filtered {
					if s.Name == "AGY_TOKEN" {
						hasAGY = true
					}
				}
				if hasAGY != tc.wantAGYToken {
					t.Fatalf("AGY_TOKEN present after filtering for %s = %t, want %t (filtered=%+v)", tc.harnessAuth, hasAGY, tc.wantAGYToken, filtered)
				}
			})
		}
	})
}
