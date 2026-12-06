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

package runtimebroker

import (
	"os"
	"path/filepath"
	"testing"
)

func TestReadHarnessFromAgentDir_RefusesSymlinkAndHardlink(t *testing.T) {
	const cfgJSON = `{"harness":"claude"}`

	t.Run("regular_file", func(t *testing.T) {
		agentDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(agentDir, "scion-agent.json"), []byte(cfgJSON), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := readHarnessFromAgentDir(agentDir); got != "claude" {
			t.Fatalf("readHarnessFromAgentDir(regular) = %q, want %q", got, "claude")
		}
	})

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
			outside := filepath.Join(root, "outside.json")
			if err := os.WriteFile(outside, []byte(cfgJSON), 0o600); err != nil {
				t.Fatal(err)
			}
			agentDir := filepath.Join(root, "agent")
			if err := os.MkdirAll(agentDir, 0o700); err != nil {
				t.Fatal(err)
			}
			tc.setup(t, outside, filepath.Join(agentDir, "scion-agent.json"))

			if got := readHarnessFromAgentDir(agentDir); got != "" {
				t.Fatalf("readHarnessFromAgentDir(%s) = %q, want empty string", tc.name, got)
			}
		})
	}
}
