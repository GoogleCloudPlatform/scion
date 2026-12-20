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

package harness

import (
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
)

func TestResolveVertexAIHost(t *testing.T) {
	claudeAuthFile := []api.FileMapping{{
		SourcePath:    "/tmp/creds.json",
		ContainerPath: "~/.claude/.credentials.json",
	}}
	adcFile := []api.FileMapping{{
		SourcePath:    "/tmp/adc.json",
		ContainerPath: "~/.config/gcloud/application_default_credentials.json",
	}}

	cases := []struct {
		name        string
		harnessName string
		env         map[string]string
		files       []api.FileMapping
		wantHost    string
		wantOK      bool
		wantErr     string
	}{
		// Regional cases
		{
			name:        "explicit vertex-ai with GOOGLE_CLOUD_LOCATION",
			harnessName: "claude",
			env: map[string]string{
				"SCION_HARNESS_SELECTED_AUTH": "vertex-ai",
				"GOOGLE_CLOUD_PROJECT":        "my-proj",
				"GOOGLE_CLOUD_LOCATION":       "us-east5",
			},
			wantHost: "us-east5-aiplatform.googleapis.com",
			wantOK:   true,
		},
		{
			name:        "explicit vertex-ai with GOOGLE_CLOUD_REGION",
			harnessName: "claude",
			env: map[string]string{
				"SCION_HARNESS_SELECTED_AUTH": "vertex-ai",
				"GOOGLE_CLOUD_PROJECT":        "my-proj",
				"GOOGLE_CLOUD_REGION":         "europe-west1",
			},
			wantHost: "europe-west1-aiplatform.googleapis.com",
			wantOK:   true,
		},
		{
			name:        "GOOGLE_CLOUD_LOCATION wins over GOOGLE_CLOUD_REGION",
			harnessName: "claude",
			env: map[string]string{
				"SCION_HARNESS_SELECTED_AUTH": "vertex-ai",
				"GOOGLE_CLOUD_LOCATION":       "us-east5",
				"GOOGLE_CLOUD_REGION":         "us-central1",
			},
			wantHost: "us-east5-aiplatform.googleapis.com",
			wantOK:   true,
		},
		{
			name:        "auto-detected claude from project and GOOGLE_CLOUD_LOCATION",
			harnessName: "claude",
			env: map[string]string{
				"GOOGLE_CLOUD_PROJECT":  "my-proj",
				"GOOGLE_CLOUD_LOCATION": "us-east5",
			},
			files:    adcFile,
			wantHost: "us-east5-aiplatform.googleapis.com",
			wantOK:   true,
		},
		{
			name:        "auto-detected with empty harness name",
			harnessName: "",
			env: map[string]string{
				"GOOGLE_CLOUD_PROJECT": "my-proj",
				"GOOGLE_CLOUD_REGION":  "us-central1",
			},
			wantHost: "us-central1-aiplatform.googleapis.com",
			wantOK:   true,
		},

		// Global and unset region cases
		{
			name:        "global GOOGLE_CLOUD_LOCATION",
			harnessName: "claude",
			env: map[string]string{
				"SCION_HARNESS_SELECTED_AUTH": "vertex-ai",
				"GOOGLE_CLOUD_LOCATION":       "global",
			},
			wantHost: "aiplatform.googleapis.com",
			wantOK:   true,
		},
		{
			name:        "global CLOUD_ML_REGION",
			harnessName: "claude",
			env: map[string]string{
				"CLAUDE_CODE_USE_VERTEX": "1",
				"CLOUD_ML_REGION":        "global",
			},
			wantHost: "aiplatform.googleapis.com",
			wantOK:   true,
		},
		{
			name:        "explicit vertex-ai with unset region falls back to global host",
			harnessName: "claude",
			env: map[string]string{
				"SCION_HARNESS_SELECTED_AUTH": "vertex-ai",
				"GOOGLE_CLOUD_PROJECT":        "my-proj",
			},
			wantHost: "aiplatform.googleapis.com",
			wantOK:   true,
		},
		{
			name:        "auto-detect with project only and no region does not enable vertex",
			harnessName: "claude",
			env: map[string]string{
				"GOOGLE_CLOUD_PROJECT": "my-proj",
			},
			wantOK: false,
		},

		// Override and precedence cases
		{
			name:        "explicit CLOUD_ML_REGION override beats GOOGLE_CLOUD_LOCATION",
			harnessName: "claude",
			env: map[string]string{
				"SCION_HARNESS_SELECTED_AUTH": "vertex-ai",
				"GOOGLE_CLOUD_LOCATION":       "us-east5",
				"CLOUD_ML_REGION":             "europe-west4",
			},
			wantHost: "europe-west4-aiplatform.googleapis.com",
			wantOK:   true,
		},
		{
			name:        "explicit vertex-ai wins over ANTHROPIC_API_KEY",
			harnessName: "claude",
			env: map[string]string{
				"SCION_HARNESS_SELECTED_AUTH": "vertex-ai",
				"GOOGLE_CLOUD_PROJECT":        "my-proj",
				"GOOGLE_CLOUD_LOCATION":       "us-east5",
				"ANTHROPIC_API_KEY":           "sk-ant-test",
			},
			wantHost: "us-east5-aiplatform.googleapis.com",
			wantOK:   true,
		},
		{
			name:        "explicit api-key suppresses vertex auto-detection",
			harnessName: "claude",
			env: map[string]string{
				"SCION_HARNESS_SELECTED_AUTH": "api-key",
				"GOOGLE_CLOUD_PROJECT":        "my-proj",
				"GOOGLE_CLOUD_LOCATION":       "us-east5",
			},
			wantOK: false,
		},
		{
			name:        "auto-detect suppressed by ANTHROPIC_API_KEY",
			harnessName: "claude",
			env: map[string]string{
				"GOOGLE_CLOUD_PROJECT":  "my-proj",
				"GOOGLE_CLOUD_LOCATION": "us-east5",
				"ANTHROPIC_API_KEY":     "sk-ant-test",
			},
			wantOK: false,
		},
		{
			name:        "auto-detect suppressed by CLAUDE_CODE_OAUTH_TOKEN",
			harnessName: "claude",
			env: map[string]string{
				"GOOGLE_CLOUD_PROJECT":    "my-proj",
				"GOOGLE_CLOUD_LOCATION":   "us-east5",
				"CLAUDE_CODE_OAUTH_TOKEN": "oauth-test",
			},
			wantOK: false,
		},
		{
			name:        "auto-detect suppressed by Bedrock bearer token and AWS_REGION",
			harnessName: "claude",
			env: map[string]string{
				"GOOGLE_CLOUD_PROJECT":     "my-proj",
				"GOOGLE_CLOUD_LOCATION":    "us-east5",
				"AWS_BEARER_TOKEN_BEDROCK": "bedrock-token",
				"AWS_REGION":               "us-east-1",
			},
			wantOK: false,
		},
		{
			name:        "auto-detect suppressed by truthy CLAUDE_CODE_USE_BEDROCK=1",
			harnessName: "claude",
			env: map[string]string{
				"GOOGLE_CLOUD_PROJECT":    "my-proj",
				"GOOGLE_CLOUD_LOCATION":   "us-east5",
				"CLAUDE_CODE_USE_BEDROCK": "1",
			},
			wantOK: false,
		},
		{
			name:        "auto-detect suppressed by truthy CLAUDE_CODE_USE_BEDROCK=true",
			harnessName: "claude",
			env: map[string]string{
				"GOOGLE_CLOUD_PROJECT":    "my-proj",
				"GOOGLE_CLOUD_LOCATION":   "us-east5",
				"CLAUDE_CODE_USE_BEDROCK": "TRUE",
			},
			wantOK: false,
		},
		{
			name:        "falsy CLAUDE_CODE_USE_BEDROCK=0 does not suppress vertex auto-detection",
			harnessName: "claude",
			env: map[string]string{
				"GOOGLE_CLOUD_PROJECT":    "my-proj",
				"GOOGLE_CLOUD_LOCATION":   "us-east5",
				"CLAUDE_CODE_USE_BEDROCK": "0",
			},
			wantHost: "us-east5-aiplatform.googleapis.com",
			wantOK:   true,
		},
		{
			name:        "falsy CLAUDE_CODE_USE_BEDROCK=false does not suppress vertex auto-detection",
			harnessName: "claude",
			env: map[string]string{
				"GOOGLE_CLOUD_PROJECT":    "my-proj",
				"GOOGLE_CLOUD_LOCATION":   "us-east5",
				"CLAUDE_CODE_USE_BEDROCK": "false",
			},
			wantHost: "us-east5-aiplatform.googleapis.com",
			wantOK:   true,
		},
		{
			name:        "Bedrock bearer token without region does not suppress vertex auto-detection",
			harnessName: "claude",
			env: map[string]string{
				"GOOGLE_CLOUD_PROJECT":     "my-proj",
				"GOOGLE_CLOUD_LOCATION":    "us-east5",
				"AWS_BEARER_TOKEN_BEDROCK": "bedrock-token",
			},
			wantHost: "us-east5-aiplatform.googleapis.com",
			wantOK:   true,
		},
		{
			name:        "explicit bedrock suppresses vertex auto-detection",
			harnessName: "claude",
			env: map[string]string{
				"SCION_HARNESS_SELECTED_AUTH": "bedrock",
				"GOOGLE_CLOUD_PROJECT":        "my-proj",
				"GOOGLE_CLOUD_LOCATION":       "us-east5",
			},
			wantOK: false,
		},
		{
			name:        "auto-detect suppressed by Claude auth file",
			harnessName: "claude",
			env: map[string]string{
				"GOOGLE_CLOUD_PROJECT":  "my-proj",
				"GOOGLE_CLOUD_LOCATION": "us-east5",
			},
			files:  claudeAuthFile,
			wantOK: false,
		},
		{
			name:        "non-claude harness does not auto-detect vertex",
			harnessName: "codex",
			env: map[string]string{
				"GOOGLE_CLOUD_PROJECT":  "my-proj",
				"GOOGLE_CLOUD_LOCATION": "us-east5",
			},
			wantOK: false,
		},
		{
			name:        "empty env returns not vertex",
			harnessName: "claude",
			env:         map[string]string{},
			wantOK:      false,
		},

		// Legacy env cases
		{
			name:        "legacy CLAUDE_CODE_USE_VERTEX with CLOUD_ML_REGION",
			harnessName: "claude",
			env: map[string]string{
				"CLAUDE_CODE_USE_VERTEX": "1",
				"CLOUD_ML_REGION":        "us-east5",
			},
			wantHost: "us-east5-aiplatform.googleapis.com",
			wantOK:   true,
		},
		{
			name:        "legacy ANTHROPIC_VERTEX_PROJECT_ID with CLOUD_ML_REGION",
			harnessName: "claude",
			env: map[string]string{
				"ANTHROPIC_VERTEX_PROJECT_ID": "my-proj",
				"CLOUD_ML_REGION":             "us-central1",
			},
			wantHost: "us-central1-aiplatform.googleapis.com",
			wantOK:   true,
		},
		{
			name:        "legacy CLAUDE_CODE_USE_VERTEX without region",
			harnessName: "claude",
			env: map[string]string{
				"CLAUDE_CODE_USE_VERTEX": "1",
			},
			wantHost: "aiplatform.googleapis.com",
			wantOK:   true,
		},
		{
			name:        "legacy CLOUD_ML_REGION alone",
			harnessName: "claude",
			env: map[string]string{
				"CLOUD_ML_REGION": "asia-southeast1",
			},
			wantHost: "asia-southeast1-aiplatform.googleapis.com",
			wantOK:   true,
		},

		// Validation / fail-closed cases
		{
			name:        "wildcard CLOUD_ML_REGION refused",
			harnessName: "claude",
			env: map[string]string{
				"CLAUDE_CODE_USE_VERTEX": "1",
				"CLOUD_ML_REGION":        "*",
			},
			wantErr: "CLOUD_ML_REGION",
		},
		{
			name:        "wildcard GOOGLE_CLOUD_LOCATION refused",
			harnessName: "claude",
			env: map[string]string{
				"SCION_HARNESS_SELECTED_AUTH": "vertex-ai",
				"GOOGLE_CLOUD_LOCATION":       "*",
			},
			wantErr: "GOOGLE_CLOUD_LOCATION",
		},
		{
			name:        "uppercase GOOGLE_CLOUD_REGION refused",
			harnessName: "claude",
			env: map[string]string{
				"SCION_HARNESS_SELECTED_AUTH": "vertex-ai",
				"GOOGLE_CLOUD_REGION":         "US-EAST5",
			},
			wantErr: "GOOGLE_CLOUD_REGION",
		},
		{
			name:        "embedded dot refused",
			harnessName: "claude",
			env: map[string]string{
				"SCION_HARNESS_SELECTED_AUTH": "vertex-ai",
				"GOOGLE_CLOUD_LOCATION":       "us.east5",
			},
			wantErr: "GOOGLE_CLOUD_LOCATION",
		},
		{
			name:        "overlong region label refused",
			harnessName: "claude",
			env: map[string]string{
				"SCION_HARNESS_SELECTED_AUTH": "vertex-ai",
				"GOOGLE_CLOUD_LOCATION":       strings.Repeat("a", 53), // 53 + len("-aiplatform") == 64 > 63
			},
			wantErr: "GOOGLE_CLOUD_LOCATION",
		},
		{
			name:        "max valid region label accepted",
			harnessName: "claude",
			env: map[string]string{
				"SCION_HARNESS_SELECTED_AUTH": "vertex-ai",
				"GOOGLE_CLOUD_LOCATION":       strings.Repeat("a", 52), // 52 + len("-aiplatform") == 63
			},
			wantHost: strings.Repeat("a", 52) + "-aiplatform.googleapis.com",
			wantOK:   true,
		},
		{
			name:        "invalid GOOGLE_CLOUD_LOCATION ignored when vertex auth is not in play",
			harnessName: "claude",
			env: map[string]string{
				"SCION_HARNESS_SELECTED_AUTH": "api-key",
				"GOOGLE_CLOUD_LOCATION":       "US-EAST5",
			},
			wantOK: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			host, ok, err := ResolveVertexAIHost(tc.harnessName, tc.env, tc.files)
			if tc.wantErr != "" {
				if err == nil {
					t.Fatalf("ResolveVertexAIHost() = (%q, %v, nil), want error containing %q", host, ok, tc.wantErr)
				}
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Errorf("error = %q, want it to contain %q", err.Error(), tc.wantErr)
				}
				if ok || host != "" {
					t.Errorf("on error, got host=%q ok=%v, want empty/false", host, ok)
				}
				return
			}
			if err != nil {
				t.Fatalf("ResolveVertexAIHost() unexpected error: %v", err)
			}
			if ok != tc.wantOK || host != tc.wantHost {
				t.Errorf("ResolveVertexAIHost() = (%q, %v), want (%q, %v)", host, ok, tc.wantHost, tc.wantOK)
			}
		})
	}
}

func TestResolveVertexAIHostWithStaged_BedrockStagedSecrets(t *testing.T) {
	gcpEnv := map[string]string{
		"GOOGLE_CLOUD_PROJECT":  "my-proj",
		"GOOGLE_CLOUD_LOCATION": "us-east5",
	}

	t.Run("staged bearer token with plain AWS_REGION suppresses vertex auto-detection", func(t *testing.T) {
		env := map[string]string{
			"GOOGLE_CLOUD_PROJECT":  "my-proj",
			"GOOGLE_CLOUD_LOCATION": "us-east5",
			"AWS_REGION":            "us-east-1",
		}
		staged := map[string]struct{}{"AWS_BEARER_TOKEN_BEDROCK": {}}
		host, ok, err := ResolveVertexAIHostWithStaged("claude", env, staged, nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if ok || host != "" {
			t.Errorf("got (%q, %v), want (\"\", false)", host, ok)
		}
	})

	t.Run("staged bearer token and staged AWS_DEFAULT_REGION suppress vertex auto-detection", func(t *testing.T) {
		staged := map[string]struct{}{
			"AWS_BEARER_TOKEN_BEDROCK": {},
			"AWS_DEFAULT_REGION":       {},
		}
		host, ok, err := ResolveVertexAIHostWithStaged("claude", gcpEnv, staged, nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if ok || host != "" {
			t.Errorf("got (%q, %v), want (\"\", false)", host, ok)
		}
	})

	t.Run("staged bearer token without region does not suppress vertex auto-detection", func(t *testing.T) {
		staged := map[string]struct{}{"AWS_BEARER_TOKEN_BEDROCK": {}}
		host, ok, err := ResolveVertexAIHostWithStaged("claude", gcpEnv, staged, nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !ok || host != "us-east5-aiplatform.googleapis.com" {
			t.Errorf("got (%q, %v), want (us-east5-aiplatform.googleapis.com, true)", host, ok)
		}
	})
}
