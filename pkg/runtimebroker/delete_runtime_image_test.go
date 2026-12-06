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
	"net/http"
	"sync"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/agent"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
)

// imageRecordingManager records, for each DeleteTarget call, the runtime
// image attached to the context and how many Runtime.List calls the real
// delete made, then runs the real delete.
type imageRecordingManager struct {
	agent.Manager
	lists       *int
	mu          sync.Mutex
	images      []string
	deleteLists []int
}

func (m *imageRecordingManager) DeleteTarget(ctx context.Context, agentName, sharerKey string, ref runtime.RunRef, deleteFiles bool, projectPath string, removeBranch bool) (bool, error) {
	before := *m.lists
	ok, err := m.Manager.DeleteTarget(ctx, agentName, sharerKey, ref, deleteFiles, projectPath, removeBranch)
	m.mu.Lock()
	m.images = append(m.images, api.DeleteRuntimeImageFromContext(ctx))
	m.deleteLists = append(m.deleteLists, *m.lists-before)
	m.mu.Unlock()
	return ok, err
}

// The delete handler hands the image of the runtime entry it resolved to
// DeleteTarget (for a delete-time ownership repair), and DeleteTarget does
// not list the runtime again, whether the agent is addressed by name or by
// container ID.
func TestDeleteAgent_PassesResolvedEntryImageWithoutRelisting(t *testing.T) {
	const image = "registry.example/scion/scion-copilot:latest"
	for _, tc := range []struct{ name, addr string }{
		{"by name", "dev"},
		{"by container ID", "cid-cur"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("SCION_HOST_UID", "")
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Chdir(t.TempDir())
			var deleted []string
			entries := []api.AgentInfo{}
			rt := labelFilterRuntime(&entries, &deleted)
			lists := 0
			inner := rt.ListFunc
			rt.ListFunc = func(ctx context.Context, filter map[string]string) ([]api.AgentInfo, error) {
				lists++
				return inner(ctx, filter)
			}
			mgr := &imageRecordingManager{Manager: agent.NewManager(rt), lists: &lists}
			cfg := testServerConfig()
			cfg.BrokerID = "test-broker-id"
			cfg.BrokerName = "test-host"
			srv := New(cfg, mgr, rt, config.RuntimeBuildRecord{})

			scionDir, _, _, _ := makeGitHubProject(t, home, "proj-b", scopeProjB, "dev", "run-cur")
			e := withRun(labelled("dev", "cid-cur", scopeProjB, scionDir), "run-cur")
			e.Image = image
			entries = []api.AgentInfo{e}

			rec := doDelete(t, srv, tc.addr, "projectId="+scopeProjB+"&runId=run-cur&deleteFiles=true")
			if rec.Code != http.StatusNoContent {
				t.Fatalf("delete: expected 204, got %d: %s", rec.Code, rec.Body.String())
			}
			mgr.mu.Lock()
			defer mgr.mu.Unlock()
			if len(mgr.images) != 1 || mgr.images[0] != image {
				t.Fatalf("DeleteTarget context images = %q, want [%s]", mgr.images, image)
			}
			if mgr.deleteLists[0] != 0 {
				t.Errorf("Runtime.List calls inside DeleteTarget = %d, want 0", mgr.deleteLists[0])
			}
			if len(deleted) != 1 || deleted[0] != "cid-cur" {
				t.Errorf("runtime deletes = %q, want [cid-cur]", deleted)
			}
		})
	}
}
