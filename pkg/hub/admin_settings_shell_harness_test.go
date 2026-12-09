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

package hub

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	yamlv3 "gopkg.in/yaml.v3"
)

func TestHandlePutServerConfig_ShellHarnessIgnoredWarnings(t *testing.T) {
	srv := &Server{}

	t.Run("harness_configs.shell warns and still saves", func(t *testing.T) {
		rr, settingsPath := fileModePutServerConfig(t, srv, `{
			"harness_configs": {
				"shell": {"image": "registry.example.com/scion-base:latest"}
			}
		}`)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
		}

		got := putWarnings(t, rr)
		if len(got) != 1 {
			t.Fatalf("expected 1 warning, got %d: %q", len(got), got)
		}
		if !strings.Contains(got[0], "harness_configs.shell") || !strings.Contains(got[0], "ignored") {
			t.Errorf("warning[0] unexpected: %q", got[0])
		}

		data, err := os.ReadFile(settingsPath)
		if err != nil {
			t.Fatal(err)
		}
		var vs config.VersionedSettings
		if err := yamlv3.Unmarshal(data, &vs); err != nil {
			t.Fatal(err)
		}
		if vs.HarnessConfigs[config.ShellHarnessConfigName].Image != "registry.example.com/scion-base:latest" {
			t.Errorf("stored shell image = %q, want registry.example.com/scion-base:latest", vs.HarnessConfigs[config.ShellHarnessConfigName].Image)
		}
	})

	t.Run("profile harness_overrides.shell warns and still saves", func(t *testing.T) {
		rr, settingsPath := fileModePutServerConfig(t, srv, `{
			"profiles": {
				"dev": {
					"runtime": "docker",
					"harness_overrides": {
						"shell": {"image": "registry.example.com/scion-base:latest"}
					}
				}
			}
		}`)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
		}

		got := putWarnings(t, rr)
		if len(got) != 1 {
			t.Fatalf("expected 1 warning, got %d: %q", len(got), got)
		}
		if !strings.Contains(got[0], "profiles.dev.harness_overrides.shell") || !strings.Contains(got[0], "ignored") {
			t.Errorf("warning[0] unexpected: %q", got[0])
		}

		data, err := os.ReadFile(settingsPath)
		if err != nil {
			t.Fatal(err)
		}
		var vs config.VersionedSettings
		if err := yamlv3.Unmarshal(data, &vs); err != nil {
			t.Fatal(err)
		}
		if vs.Profiles["dev"].HarnessOverrides[config.ShellHarnessConfigName].Image != "registry.example.com/scion-base:latest" {
			t.Errorf("stored profile shell override image = %q, want registry.example.com/scion-base:latest",
				vs.Profiles["dev"].HarnessOverrides[config.ShellHarnessConfigName].Image)
		}
	})

	t.Run("non-shell harness_configs and profiles return no warnings", func(t *testing.T) {
		rr, _ := fileModePutServerConfig(t, srv, `{
			"harness_configs": {
				"claude": {"harness": "claude", "image": "claude:latest"}
			},
			"profiles": {
				"dev": {
					"runtime": "docker",
					"harness_overrides": {
						"claude": {"image": "claude:dev"}
					}
				}
			}
		}`)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
		}
		var rawResp map[string]any
		if err := json.Unmarshal(rr.Body.Bytes(), &rawResp); err != nil {
			t.Fatal(err)
		}
		if _, hasWarnings := rawResp["warnings"]; hasWarnings {
			t.Errorf("expected warnings key to be omitted, got %v", rawResp["warnings"])
		}
	})
}

func TestPutServerConfigDB_ShellHarnessIgnoredWarnings(t *testing.T) {
	srv, _, ops := newTestDBServer(t)
	put := func(body string) *httptest.ResponseRecorder {
		t.Helper()
		rr := httptest.NewRecorder()
		srv.handlePutServerConfigDB(rr, adminRequest(http.MethodPut, "/api/v1/admin/server-config", body), ops)
		if rr.Code != http.StatusOK {
			t.Fatalf("PUT: expected 200, got %d: %s", rr.Code, rr.Body.String())
		}
		return rr
	}

	t.Run("harness_configs.shell warns and still saves", func(t *testing.T) {
		rr := put(`{
			"harness_configs": {
				"shell": {"image": "registry.example.com/scion-base:latest"}
			}
		}`)

		got := putWarnings(t, rr)
		if len(got) != 1 {
			t.Fatalf("expected 1 warning, got %d: %q", len(got), got)
		}
		if !strings.Contains(got[0], "harness_configs.shell") || !strings.Contains(got[0], "ignored") {
			t.Errorf("warning[0] unexpected: %q", got[0])
		}

		snap := ops.Snapshot()
		if snap.HarnessConfigs[config.ShellHarnessConfigName].Image != "registry.example.com/scion-base:latest" {
			t.Errorf("stored shell image = %q, want registry.example.com/scion-base:latest",
				snap.HarnessConfigs[config.ShellHarnessConfigName].Image)
		}
	})

	t.Run("profile harness_overrides.shell warns and still saves", func(t *testing.T) {
		rr := put(`{
			"profiles": {
				"dev": {
					"runtime": "docker",
					"harness_overrides": {
						"shell": {"image": "registry.example.com/scion-base:latest"}
					}
				}
			}
		}`)

		got := putWarnings(t, rr)
		if len(got) != 1 {
			t.Fatalf("expected 1 warning, got %d: %q", len(got), got)
		}
		if !strings.Contains(got[0], "profiles.dev.harness_overrides.shell") || !strings.Contains(got[0], "ignored") {
			t.Errorf("warning[0] unexpected: %q", got[0])
		}

		snap := ops.Snapshot()
		if snap.Profiles["dev"].HarnessOverrides[config.ShellHarnessConfigName].Image != "registry.example.com/scion-base:latest" {
			t.Errorf("stored profile shell override image = %q, want registry.example.com/scion-base:latest",
				snap.Profiles["dev"].HarnessOverrides[config.ShellHarnessConfigName].Image)
		}
	})

	t.Run("unrelated save does not re-emit shell warnings", func(t *testing.T) {
		rr := put(`{"default_max_turns": 25}`)
		if got := putWarnings(t, rr); len(got) != 0 {
			t.Errorf("expected no warnings on unrelated save, got %q", got)
		}
	})

	t.Run("non-shell harness_configs and profiles return no warnings", func(t *testing.T) {
		rr := put(`{
			"harness_configs": {
				"claude": {"harness": "claude", "image": "claude:latest"}
			},
			"profiles": {
				"dev": {
					"runtime": "docker",
					"harness_overrides": {
						"claude": {"image": "claude:dev"}
					}
				}
			}
		}`)
		var rawResp map[string]any
		if err := json.Unmarshal(rr.Body.Bytes(), &rawResp); err != nil {
			t.Fatal(err)
		}
		if _, hasWarnings := rawResp["warnings"]; hasWarnings {
			t.Errorf("expected warnings key to be omitted, got %v", rawResp["warnings"])
		}
	})

	t.Run("clearing harness_configs and profiles returns no warnings", func(t *testing.T) {
		rr := put(`{"harness_configs": null, "profiles": null}`)
		if got := putWarnings(t, rr); len(got) != 0 {
			t.Errorf("expected no warnings on clear, got %q", got)
		}
	})
}
