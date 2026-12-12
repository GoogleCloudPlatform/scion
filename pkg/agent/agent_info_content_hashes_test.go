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
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
)

func TestStart_WritesAppliedModelAndHubContentHashesToAgentInfo(t *testing.T) {
	const (
		hubTplHash = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		hubHCHash  = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		wantModel  = "claude-opus-4-6"
	)

	for _, fresh := range []bool{true, false} {
		name := "existing provisioned agent"
		if fresh {
			name = "fresh provision"
		}
		t.Run(name, func(t *testing.T) {
			projectScionDir, agentDir := startTZFixture(t, "", `""`)
			if fresh {
				if err := os.RemoveAll(agentDir); err != nil {
					t.Fatal(err)
				}
			} else {
				// Seed an existing agent-info.json with a broker cache-dir hash and
				// local harnessConfigRevision to confirm neither is clobbered.
				seed := api.AgentInfo{
					Name:                  "tz-agent",
					Phase:                 "stopped",
					Template:              "default",
					TemplateHash:          "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc",
					HarnessConfigRevision: "sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd",
				}
				data, err := json.MarshalIndent(seed, "", "  ")
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(agentDir, "home", "agent-info.json"), data, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			infoPath := filepath.Join(agentDir, "home", "agent-info.json")

			var atStartRaw []byte
			started := false
			rt := &runtime.MockRuntime{
				NameFunc: func() string { return "fake" },
				ListFunc: func(context.Context, map[string]string) ([]api.AgentInfo, error) {
					if !started {
						return nil, nil
					}
					return []api.AgentInfo{{
						Name: "tz-agent", ContainerID: "cid-1", RunID: "run-1", Phase: "running",
						Labels: map[string]string{"scion.name": "tz-agent", api.LabelRunID: "run-1"},
					}}, nil
				},
				RunFunc: func(context.Context, runtime.RunConfig) (string, error) {
					var err error
					atStartRaw, err = os.ReadFile(infoPath)
					if err != nil {
						t.Fatalf("read agent-info.json at container start: %v", err)
					}
					started = true
					return "cid-1", nil
				},
			}

			gotInfo, err := NewManager(rt).Start(context.Background(), api.StartOptions{
				Name:                     "tz-agent",
				ProjectPath:              projectScionDir,
				BrokerMode:               true,
				NoAuth:                   true,
				RunID:                    "run-1",
				Template:                 "default",
				TemplateContentHash:      hubTplHash,
				HarnessConfigContentHash: hubHCHash,
				Env:                      map[string]string{"SCION_MODEL": wantModel},
			})
			if err != nil {
				t.Fatalf("Start: %v", err)
			}
			if !started {
				t.Fatal("Start did not launch container")
			}

			var onDisk api.AgentInfo
			if err := json.Unmarshal(atStartRaw, &onDisk); err != nil {
				t.Fatalf("unmarshal agent-info.json: %v\n%s", err, atStartRaw)
			}
			if onDisk.Model != wantModel {
				t.Errorf("agent-info.json model = %q, want %q", onDisk.Model, wantModel)
			}
			if onDisk.TemplateContentHash != hubTplHash {
				t.Errorf("agent-info.json templateContentHash = %q, want %q", onDisk.TemplateContentHash, hubTplHash)
			}
			if onDisk.HarnessConfigContentHash != hubHCHash {
				t.Errorf("agent-info.json harnessConfigContentHash = %q, want %q", onDisk.HarnessConfigContentHash, hubHCHash)
			}
			if !fresh {
				if onDisk.TemplateHash != "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc" {
					t.Errorf("agent-info.json templateHash (cache key) was modified: got %q", onDisk.TemplateHash)
				}
				if onDisk.HarnessConfigRevision != "sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd" {
					t.Errorf("agent-info.json harnessConfigRevision was modified: got %q", onDisk.HarnessConfigRevision)
				}
			}
			if gotInfo.Model != wantModel || gotInfo.TemplateContentHash != hubTplHash || gotInfo.HarnessConfigContentHash != hubHCHash {
				t.Errorf("returned AgentInfo = (model=%q, tpl=%q, hc=%q), want (%q, %q, %q)",
					gotInfo.Model, gotInfo.TemplateContentHash, gotInfo.HarnessConfigContentHash,
					wantModel, hubTplHash, hubHCHash)
			}
		})
	}
}

func TestProvision_WritesHubContentHashesToAgentInfo(t *testing.T) {
	const (
		hubTplHash = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
		hubHCHash  = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
	)

	projectScionDir, agentDir := startTZFixture(t, "", `""`)
	if err := os.RemoveAll(agentDir); err != nil {
		t.Fatal(err)
	}

	rt := &runtime.MockRuntime{NameFunc: func() string { return "fake" }}
	_, err := NewManager(rt).Provision(context.Background(), api.StartOptions{
		Name:                     "tz-agent",
		ProjectPath:              projectScionDir,
		BrokerMode:               true,
		NoAuth:                   true,
		Template:                 "default",
		TemplateContentHash:      hubTplHash,
		HarnessConfigContentHash: hubHCHash,
	})
	if err != nil {
		t.Fatalf("Provision: %v", err)
	}

	raw, err := os.ReadFile(filepath.Join(agentDir, "home", "agent-info.json"))
	if err != nil {
		t.Fatalf("read agent-info.json: %v", err)
	}
	var onDisk api.AgentInfo
	if err := json.Unmarshal(raw, &onDisk); err != nil {
		t.Fatalf("unmarshal agent-info.json: %v", err)
	}
	if onDisk.TemplateContentHash != hubTplHash {
		t.Errorf("agent-info.json templateContentHash = %q, want %q", onDisk.TemplateContentHash, hubTplHash)
	}
	if onDisk.HarnessConfigContentHash != hubHCHash {
		t.Errorf("agent-info.json harnessConfigContentHash = %q, want %q", onDisk.HarnessConfigContentHash, hubHCHash)
	}
}
