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
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
)

func TestContainerScriptHarness_AuthCandidatesPreserveIfNewerFiles(t *testing.T) {
	entry := config.HarnessConfigEntry{
		Harness: "codex",
		Provisioner: &config.HarnessProvisionerConfig{
			Type:             "container-script",
			InterfaceVersion: 1,
			Command:          []string{"python3", "$HOME/.scion/harness/provision.py"},
			Timeout:          "10s",
		},
		Auth: &api.HarnessAuthMetadata{
			DefaultType: "api-key",
			Types: map[string]api.HarnessAuthTypeMetadata{
				"auth-file": {
					RequiredFiles: []api.HarnessAuthFileRequirement{{
						Name:         "CODEX_AUTH",
						Type:         "file",
						TargetSuffix: "/.codex/auth.json",
						Refreshable:  true,
					}},
				},
			},
		},
	}

	readCandidates := func(t *testing.T, home string) map[string]any {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(home, ".scion", "harness", "inputs", "auth-candidates.json"))
		if err != nil {
			t.Fatalf("read auth-candidates.json: %v", err)
		}
		var out map[string]any
		if err := json.Unmarshal(data, &out); err != nil {
			t.Fatalf("unmarshal auth-candidates.json: %v", err)
		}
		return out
	}

	t.Run("omitted when not set", func(t *testing.T) {
		home := t.TempDir()
		h, err := NewContainerScriptHarness("codex", entry)
		if err != nil {
			t.Fatalf("NewContainerScriptHarness: %v", err)
		}
		resolved := &api.ResolvedAuth{
			Method: "container-script",
			Files:  []api.FileMapping{{ContainerPath: "~/.codex/auth.json"}},
		}
		if err := h.ApplyAuthSettings(home, resolved); err != nil {
			t.Fatalf("ApplyAuthSettings: %v", err)
		}
		cand := readCandidates(t, home)
		if _, exists := cand["preserve_if_newer_files"]; exists {
			t.Errorf("preserve_if_newer_files present when unset: %v", cand["preserve_if_newer_files"])
		}
	})

	t.Run("written sorted and deduplicated when set", func(t *testing.T) {
		home := t.TempDir()
		h, err := NewContainerScriptHarness("codex", entry)
		if err != nil {
			t.Fatalf("NewContainerScriptHarness: %v", err)
		}
		h.SetPreserveIfNewerFiles([]string{"CODEX_AUTH", "CODEX_AUTH", ""})
		resolved := &api.ResolvedAuth{
			Method: "container-script",
			Files:  []api.FileMapping{{ContainerPath: "~/.codex/auth.json"}},
		}
		if err := h.ApplyAuthSettings(home, resolved); err != nil {
			t.Fatalf("ApplyAuthSettings: %v", err)
		}
		cand := readCandidates(t, home)
		raw, exists := cand["preserve_if_newer_files"]
		if !exists {
			t.Fatal("preserve_if_newer_files missing when set")
		}
		if !reflect.DeepEqual(raw, []any{"CODEX_AUTH"}) {
			t.Errorf("preserve_if_newer_files = %#v, want [CODEX_AUTH]", raw)
		}
	})
}
