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

//go:build unix

package agent

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
)

func TestAddLegacyAgentPlacement_RefusesSymlinkAndHardlinkScionAgentJSON(t *testing.T) {
	const cfgJSON = `{"kubernetes":{"namespace":"prod"}}`

	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, outside, target string)
	}{
		{
			name: "symlink",
			setup: func(t *testing.T, outside, target string) {
				if err := os.Symlink(outside, target); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "hardlink",
			setup: func(t *testing.T, outside, target string) {
				if err := os.Link(outside, target); err != nil {
					t.Fatal(err)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			projectDir := filepath.Join(root, ".scion")
			agentName := "worker"
			agentDir := config.GetAgentDir(projectDir, agentName, false)
			homeDir := filepath.Join(agentDir, "home")
			if err := os.MkdirAll(homeDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(homeDir, "agent-info.json"), []byte(`{"runtime":"kubernetes","profile":"k8s"}`), 0o600); err != nil {
				t.Fatal(err)
			}

			outside := filepath.Join(root, "outside.json")
			if err := os.WriteFile(outside, []byte(cfgJSON), 0o600); err != nil {
				t.Fatal(err)
			}
			tc.setup(t, outside, filepath.Join(agentDir, "scion-agent.json"))

			var report config.PlacementPreflightReport
			AddLegacyAgentPlacement(&report, projectDir, agentName, false, func(profile string) (*api.ResolvedPlacement, bool) {
				return &api.ResolvedPlacement{OperatorOwned: true}, true
			})
			if report.Incomplete != 1 {
				t.Fatalf("report.Incomplete = %d, want 1 (refused %s scion-agent.json)", report.Incomplete, tc.name)
			}
		})
	}
}
