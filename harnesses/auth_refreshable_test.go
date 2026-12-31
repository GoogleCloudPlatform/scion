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

package harnesses_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
)

// TestBundledHarnessRefreshableAuthFiles verifies that all 7 approved JSON
// OAuth harnesses resolve Refreshable=true on their primary OAuth file secret
// while static credentials (gcloud-adc) and OpenCode's SQLite-backed store
// (OPENCODE_AUTH) stay Refreshable=false.
func TestBundledHarnessRefreshableAuthFiles(t *testing.T) {
	wantRefreshable := map[string]string{
		"codex":       "CODEX_AUTH",
		"claude":      "CLAUDE_AUTH",
		"gemini-cli":  "GEMINI_OAUTH_CREDS",
		"antigravity": "AGY_TOKEN",
		"copilot":     "COPILOT_CONFIG",
		"pi":          "PI_AUTH",
		"grok-build":  "GROK_AUTH",
	}

	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}

	found := make(map[string]bool)
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		cfgPath := filepath.Join(e.Name(), "config.yaml")
		data, err := os.ReadFile(cfgPath)
		if err != nil {
			continue
		}
		hc, err := config.ParseHarnessConfigYAML(data)
		if err != nil {
			t.Fatalf("%s: ParseHarnessConfigYAML: %v", cfgPath, err)
		}
		if hc.Auth == nil {
			continue
		}
		expectedKey := wantRefreshable[e.Name()]
		for typeName, tm := range hc.Auth.Types {
			for _, rf := range tm.RequiredFiles {
				if expectedKey != "" && rf.Name == expectedKey {
					found[e.Name()] = true
					if !rf.Refreshable {
						t.Errorf("%s (%s): required_file %q Refreshable = false, want true", e.Name(), typeName, rf.Name)
					}
					continue
				}
				if rf.Refreshable {
					t.Errorf("%s (%s): unexpected Refreshable=true on required_file %q", e.Name(), typeName, rf.Name)
				}
			}
		}
	}

	for harnessName, key := range wantRefreshable {
		if !found[harnessName] {
			t.Errorf("bundled harness %q did not declare expected refreshable required_file %q", harnessName, key)
		}
	}
}
