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

package harnesses

import (
	"encoding/json"
	"io/fs"
	"slices"
	"strings"
	"testing"
)

// workspaceOrientationEnvVars are the environment variables that
// resources/mandatory_boilerplate/00-workspace-orientation.md instructs every
// agent to inspect at task start. Any harness that restricts which environment
// variables its shell tools can see must allow all of them (ptone/scion#5018).
var workspaceOrientationEnvVars = []string{
	"SCION_WORKSPACE_MODE",
	"SCION_WORKSPACE_GIT",
	"SCION_GIT_DEPTH",
}

// usageTelemetryEnvVars are the environment variables that sciontool hooks
// inspect to coordinate session usage reporting with native OTLP derivation
// (telemetry.HoldsSessionReports / telemetry.HookUsageFeedsSessionMetrics).
// Any harness that restricts which environment variables child processes or
// hooks inherit must allow all of them so SessionEnd does not report 0-token
// summaries before native OTLP usage arrives.
var usageTelemetryEnvVars = []string{
	"SCION_USAGE_SOURCE",
}

func assertHarnessEnvAllowlistsInclude(t *testing.T, requiredVars []string) {
	t.Helper()
	checked := map[string]bool{}

	err := fs.WalkDir(FS, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(path, ".json") {
			return nil
		}
		parts := strings.Split(path, "/")
		if len(parts) < 3 || parts[1] != "home" {
			return nil
		}

		data, err := fs.ReadFile(FS, path)
		if err != nil {
			return err
		}

		var settings struct {
			Security struct {
				AllowedEnvironmentVariables  []string `json:"allowedEnvironmentVariables"`
				EnvironmentVariableRedaction struct {
					Allowed []string `json:"allowed"`
				} `json:"environmentVariableRedaction"`
			} `json:"security"`
		}
		if err := json.Unmarshal(data, &settings); err != nil {
			return nil
		}

		checkAllowlist := func(field string, allowlist []string) {
			if len(allowlist) == 0 {
				return
			}
			checked[path] = true
			for _, envVar := range requiredVars {
				if !slices.Contains(allowlist, envVar) {
					t.Errorf("%s %s is missing %q", path, field, envVar)
				}
			}
		}

		checkAllowlist("security.allowedEnvironmentVariables", settings.Security.AllowedEnvironmentVariables)
		checkAllowlist("security.environmentVariableRedaction.allowed", settings.Security.EnvironmentVariableRedaction.Allowed)
		return nil
	})
	if err != nil {
		t.Fatalf("walk embedded harnesses: %v", err)
	}

	const geminiSettings = "gemini-cli/home/.gemini/settings.json"
	if !checked[geminiSettings] {
		t.Fatalf("expected %s to define an environment variable allowlist, but none was checked (checked=%v)", geminiSettings, checked)
	}
}

func TestHarnessEnvAllowlists_IncludeWorkspaceVars(t *testing.T) {
	assertHarnessEnvAllowlistsInclude(t, workspaceOrientationEnvVars)
}

func TestHarnessEnvAllowlists_IncludeUsageSourceVar(t *testing.T) {
	assertHarnessEnvAllowlistsInclude(t, usageTelemetryEnvVars)
}
