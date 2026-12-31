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

package api

import (
	"encoding/json"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestApplyHarnessAuthMetadataDefaults_Refreshable(t *testing.T) {
	const rawYAML = `
default_type: api-key
types:
  auth-file:
    required_files:
      - name: CODEX_AUTH
        type: file
        target_suffix: "/.codex/auth.json"
      - name: CLAUDE_AUTH
        type: file
        target_suffix: "/.claude/.credentials.json"
      - name: GEMINI_OAUTH_CREDS
        type: file
        target_suffix: "/.gemini/oauth_creds.json"
      - name: AGY_TOKEN
        type: file
        target_suffix: "/.gemini/antigravity-cli/antigravity-oauth-token"
      - name: COPILOT_CONFIG
        type: file
        target_suffix: "/.copilot/config.json"
      - name: PI_AUTH
        type: file
        target_suffix: "/.pi/agent/auth.json"
      - name: GROK_AUTH
        type: file
        target_suffix: "/.grok/auth.json"
      - name: gcloud-adc
        type: file
        target_suffix: "/.config/gcloud/application_default_credentials.json"
      - name: OPENCODE_AUTH
        type: file
        target_suffix: "/.local/share/opencode/auth.json"
      - name: CUSTOM_REFRESHABLE
        type: file
        target_suffix: "/.custom/auth.json"
        refreshable: true
`
	var meta HarnessAuthMetadata
	if err := yaml.Unmarshal([]byte(rawYAML), &meta); err != nil {
		t.Fatalf("yaml.Unmarshal: %v", err)
	}

	want := map[string]bool{
		"CODEX_AUTH":         true,
		"CLAUDE_AUTH":        true,
		"GEMINI_OAUTH_CREDS": true,
		"AGY_TOKEN":          true,
		"COPILOT_CONFIG":     true,
		"PI_AUTH":            true,
		"GROK_AUTH":          true,
		"gcloud-adc":         false,
		"OPENCODE_AUTH":      false,
		"CUSTOM_REFRESHABLE": true,
	}

	check := func(t *testing.T, m HarnessAuthMetadata) {
		t.Helper()
		reqs := m.Types["auth-file"].RequiredFiles
		if len(reqs) != len(want) {
			t.Fatalf("got %d required_files, want %d", len(reqs), len(want))
		}
		for _, rf := range reqs {
			w, ok := want[rf.Name]
			if !ok {
				t.Errorf("unexpected required_file %q", rf.Name)
				continue
			}
			if rf.Refreshable != w {
				t.Errorf("required_file %q: Refreshable = %v, want %v", rf.Name, rf.Refreshable, w)
			}
		}
	}

	t.Run("YAML", func(t *testing.T) {
		check(t, meta)
	})

	t.Run("JSON", func(t *testing.T) {
		// Round-trip through JSON with refreshable stripped to verify UnmarshalJSON applies defaults too.
		rawJSON := `{"types":{"auth-file":{"required_files":[{"name":"CODEX_AUTH"},{"name":"CLAUDE_AUTH"},{"name":"GEMINI_OAUTH_CREDS"},{"name":"AGY_TOKEN"},{"name":"COPILOT_CONFIG"},{"name":"PI_AUTH"},{"name":"GROK_AUTH"},{"name":"gcloud-adc"},{"name":"OPENCODE_AUTH"},{"name":"CUSTOM_REFRESHABLE","refreshable":true}]}}}`
		var jm HarnessAuthMetadata
		if err := json.Unmarshal([]byte(rawJSON), &jm); err != nil {
			t.Fatalf("json.Unmarshal: %v", err)
		}
		check(t, jm)
	})
}
