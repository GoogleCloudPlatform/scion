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
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/harness"
	"gopkg.in/yaml.v3"

	harnessesEmbed "github.com/GoogleCloudPlatform/scion/harnesses"
)

// embeddedHarnessAuthMeta loads the auth block of a bundled harness
// config.yaml, so these pins track the shipped autodetect tables.
func embeddedHarnessAuthMeta(t *testing.T, name string) *config.HarnessAuthMetadata {
	t.Helper()
	data, err := fs.ReadFile(harnessesEmbed.FS, name+"/config.yaml")
	if err != nil {
		t.Fatalf("read %s/config.yaml: %v", name, err)
	}
	var entry config.HarnessConfigEntry
	if err := yaml.Unmarshal(data, &entry); err != nil {
		t.Fatalf("parse %s/config.yaml: %v", name, err)
	}
	if entry.Auth == nil {
		t.Fatalf("%s/config.yaml has no auth block", name)
	}
	return entry.Auth
}

// TestAutoDetectAuthSelectedType_APIKeyBeatsVertexFileCredential pins
// ptone/scion#4559 on the agent-runtime path: with both an ANTHROPIC_API_KEY
// and a staged gcloud-adc file credential, claude selects api-key (matching
// its provisioner), whether the key arrives as env or as an env-type secret.
// The runtimebroker preflight twin is
// TestEnvGather_AutoDetect_APIKeyBeatsVertexFileCredential.
func TestAutoDetectAuthSelectedType_APIKeyBeatsVertexFileCredential(t *testing.T) {
	adc := api.ResolvedSecret{Name: "gcloud-adc", Type: "file", Target: "/home/scion/.config/gcloud/application_default_credentials.json"}
	cases := []struct {
		name string
		opts *api.StartOptions
		want string
	}{
		{
			name: "key in env",
			opts: &api.StartOptions{
				BrokerMode:      true,
				Env:             map[string]string{"ANTHROPIC_API_KEY": "sk-test"},
				ResolvedSecrets: []api.ResolvedSecret{adc},
			},
			want: "api-key",
		},
		{
			name: "key as env secret with identity reachable",
			opts: &api.StartOptions{
				BrokerMode: true,
				Env:        map[string]string{"SCION_METADATA_MODE": "passthrough"},
				ResolvedSecrets: []api.ResolvedSecret{
					adc,
					{Name: "ANTHROPIC_API_KEY", Type: "environment"},
				},
			},
			want: "api-key",
		},
		{
			name: "file credential only",
			opts: &api.StartOptions{
				BrokerMode:      true,
				Env:             map[string]string{},
				ResolvedSecrets: []api.ResolvedSecret{adc},
			},
			want: "vertex-ai",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			auth := &api.AuthConfig{}
			autoDetectAuthSelectedType(auth, embeddedHarnessAuthMeta(t, "claude"), tc.opts)
			if auth.SelectedType != tc.want {
				t.Errorf("SelectedType = %q, want %q", auth.SelectedType, tc.want)
			}
		})
	}
}

// TestAutoDetectAuthSelectedType_AntigravityKeepsVertexFileCredential is the
// counterpart: antigravity (default_type oauth-token, provisioner ranks
// vertex-ai first) keeps the gcloud-adc file credential over GEMINI_API_KEY.
func TestAutoDetectAuthSelectedType_AntigravityKeepsVertexFileCredential(t *testing.T) {
	auth := &api.AuthConfig{}
	opts := &api.StartOptions{
		BrokerMode: true,
		Env:        map[string]string{"GEMINI_API_KEY": "some-key"},
		ResolvedSecrets: []api.ResolvedSecret{
			{Name: "gcloud-adc", Type: "file", Target: "/home/scion/.config/gcloud/application_default_credentials.json"},
		},
	}
	autoDetectAuthSelectedType(auth, embeddedHarnessAuthMeta(t, "antigravity"), opts)
	if auth.SelectedType != "vertex-ai" {
		t.Errorf("SelectedType = %q, want %q", auth.SelectedType, "vertex-ai")
	}
}

// TestAntigravityOAuthTokenAutoDetectAndFilter exercises the full broker auth
// resolution and secret-filtering seam for Antigravity:
//   - when only the AGY_TOKEN file is present (or oauth-token is explicitly
//     selected), oauth-token is resolved and AGY_TOKEN is kept;
//   - when an AGY_TOKEN file is paired with ADC or GCP signals (gcloud-adc,
//     GOOGLE_CLOUD_PROJECT, or assigned/passthrough GCP metadata), vertex-ai
//     is auto-selected and AGY_TOKEN is withheld by the auth-file filter.
func TestAntigravityOAuthTokenAutoDetectAndFilter(t *testing.T) {
	data, err := fs.ReadFile(harnessesEmbed.FS, "antigravity/config.yaml")
	if err != nil {
		t.Fatalf("read antigravity/config.yaml: %v", err)
	}
	entry, err := config.ParseHarnessConfigYAML(data)
	if err != nil || entry.Auth == nil {
		t.Fatalf("parse antigravity/config.yaml: %v", err)
	}
	h, err := harness.NewContainerScriptHarness(t.TempDir(), entry)
	if err != nil {
		t.Fatalf("NewContainerScriptHarness: %v", err)
	}
	configKeys := configAuthEnvKeySet(entry.Auth)

	agySecret := api.ResolvedSecret{
		Name:   "AGY_TOKEN",
		Type:   "file",
		Target: "~/.gemini/antigravity-cli/antigravity-oauth-token",
		Value:  `{"refresh_token":"placeholder-refresh-token"}`,
	}
	adcSecret := api.ResolvedSecret{
		Name:   "gcloud-adc",
		Type:   "file",
		Target: "~/.config/gcloud/application_default_credentials.json",
		Value:  `{"type":"authorized_user"}`,
	}

	cases := []struct {
		name         string
		harnessAuth  string
		env          map[string]string
		secrets      []api.ResolvedSecret
		wantSelected string
		wantAGYKept  bool
		wantADCKept  bool
	}{
		{
			name:         "AGY_TOKEN only selects oauth-token and keeps AGY_TOKEN",
			secrets:      []api.ResolvedSecret{agySecret},
			wantSelected: "oauth-token",
			wantAGYKept:  true,
		},
		{
			name:         "AGY_TOKEN plus gcloud-adc selects vertex-ai and withholds AGY_TOKEN",
			env:          map[string]string{"GOOGLE_CLOUD_PROJECT": "proj", "GOOGLE_CLOUD_LOCATION": "global"},
			secrets:      []api.ResolvedSecret{agySecret, adcSecret},
			wantSelected: "vertex-ai",
			wantAGYKept:  false,
			wantADCKept:  true,
		},
		{
			name:         "AGY_TOKEN plus gcloud-adc without project env selects vertex-ai and withholds AGY_TOKEN",
			secrets:      []api.ResolvedSecret{agySecret, adcSecret},
			wantSelected: "vertex-ai",
			wantAGYKept:  false,
			wantADCKept:  true,
		},
		{
			name:         "AGY_TOKEN plus GOOGLE_CLOUD_PROJECT selects vertex-ai and withholds AGY_TOKEN",
			env:          map[string]string{"GOOGLE_CLOUD_PROJECT": "proj", "GOOGLE_CLOUD_LOCATION": "global"},
			secrets:      []api.ResolvedSecret{agySecret},
			wantSelected: "vertex-ai",
			wantAGYKept:  false,
		},
		{
			name:         "AGY_TOKEN plus assigned GCP SA selects vertex-ai and withholds AGY_TOKEN",
			env:          map[string]string{"SCION_METADATA_MODE": "assign"},
			secrets:      []api.ResolvedSecret{agySecret},
			wantSelected: "vertex-ai",
			wantAGYKept:  false,
		},
		{
			name:         "AGY_TOKEN plus passthrough GCP SA selects vertex-ai and withholds AGY_TOKEN",
			env:          map[string]string{"SCION_METADATA_MODE": "passthrough"},
			secrets:      []api.ResolvedSecret{agySecret},
			wantSelected: "vertex-ai",
			wantAGYKept:  false,
		},
		{
			name:         "explicit oauth-token with GCP signals keeps AGY_TOKEN",
			harnessAuth:  "oauth-token",
			env:          map[string]string{"SCION_METADATA_MODE": "assign", "GOOGLE_CLOUD_PROJECT": "proj"},
			secrets:      []api.ResolvedSecret{agySecret},
			wantSelected: "oauth-token",
			wantAGYKept:  true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			opts := &api.StartOptions{
				BrokerMode:      true,
				HarnessAuth:     tc.harnessAuth,
				Env:             tc.env,
				ResolvedSecrets: append([]api.ResolvedSecret(nil), tc.secrets...),
			}
			auth := harness.GatherAuthWithEnv(tc.env, false, entry.Auth)
			harness.OverlayFileSecrets(&auth, opts.ResolvedSecrets, entry.Auth)
			if tc.harnessAuth != "" {
				auth.SelectedType = tc.harnessAuth
			}
			autoDetectAuthSelectedType(&auth, entry.Auth, opts)

			if auth.SelectedType != tc.wantSelected {
				t.Fatalf("SelectedType = %q, want %q", auth.SelectedType, tc.wantSelected)
			}

			resolved, err := h.ResolveAuth(auth)
			if err != nil {
				t.Fatalf("ResolveAuth: %v", err)
			}
			if got := resolved.EnvVars["SCION_HARNESS_SELECTED_AUTH"]; got != tc.wantSelected {
				t.Errorf("SCION_HARNESS_SELECTED_AUTH = %q, want %q", got, tc.wantSelected)
			}

			filtered := filterResolvedSecretsForResolvedAuth(opts.ResolvedSecrets, resolved, configKeys)
			gotNames := make(map[string]bool, len(filtered))
			for _, s := range filtered {
				gotNames[s.Name] = true
			}
			if gotNames["AGY_TOKEN"] != tc.wantAGYKept {
				t.Errorf("AGY_TOKEN kept = %t, want %t (filtered=%+v)", gotNames["AGY_TOKEN"], tc.wantAGYKept, filtered)
			}
			if gotNames["gcloud-adc"] != tc.wantADCKept {
				t.Errorf("gcloud-adc kept = %t, want %t (filtered=%+v)", gotNames["gcloud-adc"], tc.wantADCKept, filtered)
			}
		})
	}
}

// TestAutoDetectAuthSelectedType_OtherFileEnvPairsUnchanged pins, on the
// agent-runtime path, that ptone/scion#4559 leaves every other claude
// file-vs-env pair file-first.
func TestAutoDetectAuthSelectedType_OtherFileEnvPairsUnchanged(t *testing.T) {
	cases := []struct {
		name   string
		secret api.ResolvedSecret
		env    string
		want   string
	}{
		{"auth-file beats API key", api.ResolvedSecret{Name: "CLAUDE_AUTH", Type: "file", Target: "/home/scion/.claude/.credentials.json"}, "ANTHROPIC_API_KEY", "auth-file"},
		{"auth-file beats oauth token", api.ResolvedSecret{Name: "CLAUDE_AUTH", Type: "file", Target: "/home/scion/.claude/.credentials.json"}, "CLAUDE_CODE_OAUTH_TOKEN", "auth-file"},
		{"gcloud-adc beats oauth token", api.ResolvedSecret{Name: "gcloud-adc", Type: "file", Target: "/home/scion/.config/gcloud/application_default_credentials.json"}, "CLAUDE_CODE_OAUTH_TOKEN", "vertex-ai"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			auth := &api.AuthConfig{}
			opts := &api.StartOptions{
				BrokerMode:      true,
				Env:             map[string]string{tc.env: "some-value"},
				ResolvedSecrets: []api.ResolvedSecret{tc.secret},
			}
			autoDetectAuthSelectedType(auth, embeddedHarnessAuthMeta(t, "claude"), opts)
			if auth.SelectedType != tc.want {
				t.Errorf("SelectedType = %q, want %q", auth.SelectedType, tc.want)
			}
		})
	}
}

// TestAutoDetectAuthSelectedType_BedrockBeatsAuthFileAndVertexFile verifies
// that AWS_BEARER_TOKEN_BEDROCK wins over ambient workstation CLAUDE_AUTH and
// gcloud-adc on the agent-runtime path, while CLAUDE_CODE_USE_BEDROCK=0 never
// falsely triggers Bedrock auto-detection.
func TestAutoDetectAuthSelectedType_BedrockBeatsAuthFileAndVertexFile(t *testing.T) {
	claudeAuth := api.ResolvedSecret{Name: "CLAUDE_AUTH", Type: "file", Target: "/home/scion/.claude/.credentials.json"}
	adc := api.ResolvedSecret{Name: "gcloud-adc", Type: "file", Target: "/home/scion/.config/gcloud/application_default_credentials.json"}
	cases := []struct {
		name string
		opts *api.StartOptions
		want string
	}{
		{
			name: "bedrock beats CLAUDE_AUTH",
			opts: &api.StartOptions{
				BrokerMode:      true,
				Env:             map[string]string{"AWS_BEARER_TOKEN_BEDROCK": "tok", "AWS_REGION": "us-east-1"},
				ResolvedSecrets: []api.ResolvedSecret{claudeAuth},
			},
			want: "bedrock",
		},
		{
			name: "bedrock beats gcloud-adc",
			opts: &api.StartOptions{
				BrokerMode:      true,
				Env:             map[string]string{"AWS_BEARER_TOKEN_BEDROCK": "tok", "AWS_REGION": "us-east-1"},
				ResolvedSecrets: []api.ResolvedSecret{adc},
			},
			want: "bedrock",
		},
		{
			name: "bedrock as env secret beats CLAUDE_AUTH and gcloud-adc",
			opts: &api.StartOptions{
				BrokerMode: true,
				Env:        map[string]string{"AWS_REGION": "us-east-1"},
				ResolvedSecrets: []api.ResolvedSecret{
					claudeAuth,
					adc,
					{Name: "AWS_BEARER_TOKEN_BEDROCK", Type: "environment"},
				},
			},
			want: "bedrock",
		},
		{
			name: "falsy CLAUDE_CODE_USE_BEDROCK=0 with oauth-token selects oauth-token",
			opts: &api.StartOptions{
				BrokerMode: true,
				Env: map[string]string{
					"CLAUDE_CODE_USE_BEDROCK": "0",
					"CLAUDE_CODE_OAUTH_TOKEN": "oauth-tok",
				},
			},
			want: "oauth-token",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			auth := &api.AuthConfig{}
			autoDetectAuthSelectedType(auth, embeddedHarnessAuthMeta(t, "claude"), tc.opts)
			if auth.SelectedType != tc.want {
				t.Errorf("SelectedType = %q, want %q", auth.SelectedType, tc.want)
			}
		})
	}
}
