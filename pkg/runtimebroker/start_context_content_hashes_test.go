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

package runtimebroker

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestBuildStartContext_ThreadsHubContentHashes(t *testing.T) {
	const (
		tplHash = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
		hcHash  = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
	)

	tests := []struct {
		name string
		in   startContextInputs
	}{
		{
			name: "create from Config",
			in: startContextInputs{
				Name:      "a1",
				ProjectID: testOtherProjectID,
				Operation: opCreate,
				Config: &CreateAgentConfig{
					TemplateHash:      tplHash,
					HarnessConfigHash: hcHash,
				},
			},
		},
		{
			name: "start from TemplateHash and Config.HarnessConfigHash",
			in: startContextInputs{
				Name:         "a2",
				ProjectID:    testOtherProjectID,
				Operation:    opHTTPStart,
				TemplateHash: tplHash,
				Config: &CreateAgentConfig{
					HarnessConfigHash: hcHash,
				},
			},
		},
		{
			name: "restart from TemplateHash and Config.HarnessConfigHash",
			in: startContextInputs{
				Name:         "a3",
				ProjectID:    testOtherProjectID,
				Operation:    opHTTPRestart,
				TemplateHash: tplHash,
				Config: &CreateAgentConfig{
					HarnessConfigHash: hcHash,
				},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := newGlobalDirOnlyTestServer(t)
			projectPath := filepath.Join(t.TempDir(), "proj")
			if err := os.MkdirAll(projectPath, 0o755); err != nil {
				t.Fatal(err)
			}
			in := tc.in
			in.ProjectPath = projectPath

			sc, err := srv.buildStartContext(context.Background(), in)
			if err != nil {
				t.Fatalf("buildStartContext: %v", err)
			}
			if sc.Opts.TemplateContentHash != tplHash {
				t.Errorf("Opts.TemplateContentHash = %q, want %q", sc.Opts.TemplateContentHash, tplHash)
			}
			if sc.Opts.HarnessConfigContentHash != hcHash {
				t.Errorf("Opts.HarnessConfigContentHash = %q, want %q", sc.Opts.HarnessConfigContentHash, hcHash)
			}
		})
	}
}
