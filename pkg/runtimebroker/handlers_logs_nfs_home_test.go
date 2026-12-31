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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
)

const (
	logsNFSTestProjectID = "11111111-2222-3333-4444-555555555555"
	logsNFSTestAgentID   = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
)

type brokerReadableMockRuntime struct {
	*runtime.MockRuntime
	homeReadable bool
}

func (r *brokerReadableMockRuntime) HomeReadableByBroker() bool {
	return r.homeReadable
}

var _ runtime.BrokerReadableHomeRuntime = (*brokerReadableMockRuntime)(nil)

func writeHomeStorageJSON(t *testing.T, agentDir string, payload map[string]any) {
	t.Helper()
	if err := os.MkdirAll(agentDir, 0o755); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "home-storage.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// setupK8sNFSHomeLogsFixture configures a broker whose global settings use
// NFS for shared dirs + homes (with local workspace storage) and creates both
// the broker-local launch copy and the NFS home leaf.
func setupK8sNFSHomeLogsFixture(t *testing.T, homeReadable bool, fallbackLogs string) (srv *Server, launchHome, nfsHome, agentDir string, getLogsCalled *bool) {
	t.Helper()
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	globalDir := filepath.Join(tmp, ".scion")
	t.Setenv("SCION_CONFIG_DIR", globalDir)

	mountRoot := filepath.Join(tmp, "nfs-mounts")
	shareDir := filepath.Join(mountRoot, "share-1")
	if err := os.MkdirAll(shareDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(globalDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Intentionally configure local workspace storage with NFS shared-dir/home
	// storage so this verifies home-storage-only resolution (independent of
	// workspace storage).
	settingsYAML := `schema_version: "1"
server:
  workspace_storage:
    backend: local
  shared_dir_storage:
    backend: nfs
    nfs:
      mount_root: ` + mountRoot + `
      subpath_root: projects
      shares:
        - id: share-1
          server: 10.0.0.10
          export: /export
          pv_name: scion-nfs-pvc
  home_storage:
    backend: nfs
    leaf: broker
`
	if err := os.WriteFile(filepath.Join(globalDir, "settings.yaml"), []byte(settingsYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	dotScion := filepath.Join(tmp, "project", config.DotScion)
	launchHome = config.GetAgentHomePath(dotScion, "k8s-agent")
	agentDir = filepath.Dir(launchHome)
	if err := os.MkdirAll(launchHome, 0o755); err != nil {
		t.Fatal(err)
	}

	_, homeRel, err := runtime.NFSHomeSubPaths("projects", logsNFSTestProjectID, "k8s-agent", logsNFSTestAgentID)
	if err != nil {
		t.Fatal(err)
	}
	nfsHome = filepath.Join(shareDir, homeRel)
	if err := os.MkdirAll(nfsHome, 0o755); err != nil {
		t.Fatal(err)
	}

	called := false
	rt := &brokerReadableMockRuntime{
		MockRuntime: &runtime.MockRuntime{
			NameFunc: func() string { return "kubernetes" },
			GetLogsFunc: func(_ context.Context, _ string) (string, error) {
				called = true
				return fallbackLogs, nil
			},
		},
		homeReadable: homeReadable,
	}

	mgr := &mockManager{
		agents: []api.AgentInfo{
			{
				ID:          logsNFSTestAgentID,
				ContainerID: "pod-k8s-1",
				Name:        "k8s-agent",
				Slug:        "k8s-agent",
				ProjectID:   logsNFSTestProjectID,
				ProjectPath: dotScion,
				Runtime:     "kubernetes",
				Phase:       "running",
			},
		},
	}

	cfg := testServerConfig()
	cfg.BrokerID = "test-broker-id"
	cfg.BrokerName = "test-host"
	cfg.ForceRuntime = "kubernetes"
	srv = New(cfg, mgr, rt, config.RuntimeBuildRecord{})
	return srv, launchHome, nfsHome, agentDir, &called
}

func TestGetLogs_K8sNFSHome_ReadsLiveNFSLogNotLaunchCopy(t *testing.T) {
	srv, launchHome, nfsHome, agentDir, getLogsCalled := setupK8sNFSHomeLogsFixture(t, true, "container-stdout\n")

	writeHomeStorageJSON(t, agentDir, map[string]any{
		"backend":       "nfs",
		"leaf":          "broker",
		"share_id":      "share-1",
		"pv_claim_name": "scion-nfs-pvc",
		"subpath_root":  "projects",
	})
	if err := os.WriteFile(filepath.Join(launchHome, "agent.log"), []byte("stale-launch-copy\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nfsHome, "agent.log"), []byte("live-1\nlive-2\nlive-3\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/v1/agents/k8s-agent/logs?projectId="+logsNFSTestProjectID, nil)
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	if w.Body.String() != "live-1\nlive-2\nlive-3\n" {
		t.Fatalf("body = %q, want live NFS agent.log", w.Body.String())
	}
	if *getLogsCalled {
		t.Fatal("expected runtime GetLogs not to be called when NFS agent.log exists")
	}

	// Verify tail works on the NFS agent.log too.
	reqTail := httptest.NewRequest(http.MethodGet, "/api/v1/agents/k8s-agent/logs?projectId="+logsNFSTestProjectID+"&tail=2", nil)
	wTail := httptest.NewRecorder()
	srv.Handler().ServeHTTP(wTail, reqTail)
	if wTail.Code != http.StatusOK || wTail.Body.String() != "live-2\nlive-3\n" {
		t.Fatalf("tail: status=%d body=%q, want 200 %q", wTail.Code, wTail.Body.String(), "live-2\nlive-3\n")
	}
}

func TestGetLogs_K8sNFSHome_MissingFileFallsBackToContainerLogs_NeverLaunchCopy(t *testing.T) {
	srv, launchHome, _, agentDir, getLogsCalled := setupK8sNFSHomeLogsFixture(t, true, "container-stdout\n")

	writeHomeStorageJSON(t, agentDir, map[string]any{
		"backend":       "nfs",
		"leaf":          "broker",
		"share_id":      "share-1",
		"pv_claim_name": "scion-nfs-pvc",
		"subpath_root":  "projects",
	})
	// Put a stale agent.log in the launch copy, and NO agent.log in nfsHome.
	if err := os.WriteFile(filepath.Join(launchHome, "agent.log"), []byte("stale-launch-copy\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/v1/agents/k8s-agent/logs?projectId="+logsNFSTestProjectID, nil)
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	if w.Body.String() != "container-stdout\n" {
		t.Fatalf("body = %q, want %q (must never serve stale launch copy)", w.Body.String(), "container-stdout\n")
	}
	if !*getLogsCalled {
		t.Fatal("expected fallback to runtime GetLogs when NFS agent.log is missing")
	}
}

func TestGetLogs_K8sLocalHome_FallsBackToContainerLogs_NeverLaunchCopy(t *testing.T) {
	cases := []struct {
		name         string
		homeReadable bool
		record       map[string]any
	}{
		{
			name:         "runtime reports HomeReadableByBroker false",
			homeReadable: false,
			record:       map[string]any{"backend": "local"},
		},
		{
			name:         "runtime NFS-capable but agent home-storage.json is local",
			homeReadable: true,
			record:       map[string]any{"backend": "local"},
		},
		{
			name:         "runtime NFS-capable but agent has no home-storage.json",
			homeReadable: true,
			record:       nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, launchHome, nfsHome, agentDir, getLogsCalled := setupK8sNFSHomeLogsFixture(t, tc.homeReadable, "pod-stdout\n")
			if tc.record != nil {
				writeHomeStorageJSON(t, agentDir, tc.record)
			}
			// Seed both launch copy and nfsHome to prove neither is read when home storage is local.
			if err := os.WriteFile(filepath.Join(launchHome, "agent.log"), []byte("stale-launch-copy\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(nfsHome, "agent.log"), []byte("unexpected-nfs-log\n"), 0o644); err != nil {
				t.Fatal(err)
			}

			req := httptest.NewRequest(http.MethodGet, "/api/v1/agents/k8s-agent/logs?projectId="+logsNFSTestProjectID, nil)
			w := httptest.NewRecorder()
			srv.Handler().ServeHTTP(w, req)

			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
			}
			if w.Body.String() != "pod-stdout\n" {
				t.Fatalf("body = %q, want %q", w.Body.String(), "pod-stdout\n")
			}
			if !*getLogsCalled {
				t.Fatal("expected fallback to runtime GetLogs for local home")
			}
		})
	}
}

func setupCloudRunLogsFixture(t *testing.T, includeProjectPath bool, mountShare bool, fallbackLogs string) (srv *Server, launchHome, nfsHome string, getLogsCalled *bool) {
	t.Helper()
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	globalDir := filepath.Join(tmp, ".scion")
	t.Setenv("SCION_CONFIG_DIR", globalDir)

	mountRoot := filepath.Join(tmp, "nfs-mounts")
	shareDir := filepath.Join(mountRoot, "cr-share")
	if mountShare {
		if err := os.MkdirAll(shareDir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(globalDir, 0o755); err != nil {
		t.Fatal(err)
	}

	settingsYAML := `schema_version: "1"
server:
  project_storage:
    backend: nfs
    nfs:
      mount_root: ` + mountRoot + `
      subpath_root: projects
      shares:
        - id: cr-share
          server: 10.1.0.10
          export: /filestore
`
	if err := os.WriteFile(filepath.Join(globalDir, "settings.yaml"), []byte(settingsYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	dotScion := filepath.Join(tmp, "project", config.DotScion)
	launchHome = config.GetAgentHomePath(dotScion, "cr-agent")
	if err := os.MkdirAll(launchHome, 0o755); err != nil {
		t.Fatal(err)
	}

	_, homeRel, err := runtime.NFSHomeSubPaths("projects", logsNFSTestProjectID, "cr-agent", logsNFSTestAgentID)
	if err != nil {
		t.Fatal(err)
	}
	nfsHome = filepath.Join(shareDir, homeRel)
	if mountShare {
		if err := os.MkdirAll(nfsHome, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	called := false
	rt := &brokerReadableMockRuntime{
		MockRuntime: &runtime.MockRuntime{
			NameFunc: func() string { return "cloudrun" },
			GetLogsFunc: func(_ context.Context, _ string) (string, error) {
				called = true
				return fallbackLogs, nil
			},
		},
		homeReadable: true,
	}

	entryProjectPath := ""
	if includeProjectPath {
		entryProjectPath = dotScion
	}
	mgr := &mockManager{
		agents: []api.AgentInfo{
			{
				ID:          logsNFSTestAgentID,
				ContainerID: "cr-inst-1",
				Name:        "cr-agent",
				Slug:        "cr-agent",
				ProjectID:   logsNFSTestProjectID,
				ProjectPath: entryProjectPath,
				Runtime:     "cloudrun",
				Phase:       "running",
			},
		},
	}

	cfg := testServerConfig()
	cfg.BrokerID = "test-broker-id"
	cfg.BrokerName = "test-host"
	cfg.ForceRuntime = "cloudrun"
	srv = New(cfg, mgr, rt, config.RuntimeBuildRecord{})
	return srv, launchHome, nfsHome, &called
}

func TestGetLogs_CloudRunNFSHome(t *testing.T) {
	t.Run("reads live NFS agent.log when ProjectPath is empty (CloudRunRuntime.List shape)", func(t *testing.T) {
		srv, _, nfsHome, getLogsCalled := setupCloudRunLogsFixture(t, false, true, "cloud-logging-fallback\n")
		if err := os.WriteFile(filepath.Join(nfsHome, "agent.log"), []byte("cr-live-log\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		req := httptest.NewRequest(http.MethodGet, "/api/v1/agents/cr-agent/logs?projectId="+logsNFSTestProjectID, nil)
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, req)

		if w.Code != http.StatusOK || w.Body.String() != "cr-live-log\n" {
			t.Fatalf("status=%d body=%q, want 200 %q", w.Code, w.Body.String(), "cr-live-log\n")
		}
		if *getLogsCalled {
			t.Fatal("expected runtime GetLogs not to be called when Cloud Run NFS agent.log exists")
		}
	})

	t.Run("reads live NFS agent.log and never serves stale launch copy when ProjectPath is set", func(t *testing.T) {
		srv, launchHome, nfsHome, getLogsCalled := setupCloudRunLogsFixture(t, true, true, "cloud-logging-fallback\n")
		if err := os.WriteFile(filepath.Join(launchHome, "agent.log"), []byte("stale-launch-copy\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(nfsHome, "agent.log"), []byte("cr-live-log\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		req := httptest.NewRequest(http.MethodGet, "/api/v1/agents/cr-agent/logs?projectId="+logsNFSTestProjectID, nil)
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, req)

		if w.Code != http.StatusOK || w.Body.String() != "cr-live-log\n" {
			t.Fatalf("status=%d body=%q, want 200 %q", w.Code, w.Body.String(), "cr-live-log\n")
		}
		if *getLogsCalled {
			t.Fatal("expected runtime GetLogs not to be called when Cloud Run NFS agent.log exists")
		}
	})

	t.Run("missing NFS agent.log falls back to container logs and never serves launch copy", func(t *testing.T) {
		srv, launchHome, _, getLogsCalled := setupCloudRunLogsFixture(t, true, true, "cloud-logging-fallback\n")
		if err := os.WriteFile(filepath.Join(launchHome, "agent.log"), []byte("stale-launch-copy\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		req := httptest.NewRequest(http.MethodGet, "/api/v1/agents/cr-agent/logs?projectId="+logsNFSTestProjectID, nil)
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, req)

		if w.Code != http.StatusOK || w.Body.String() != "cloud-logging-fallback\n" {
			t.Fatalf("status=%d body=%q, want 200 %q", w.Code, w.Body.String(), "cloud-logging-fallback\n")
		}
		if !*getLogsCalled {
			t.Fatal("expected fallback to runtime GetLogs when Cloud Run NFS agent.log is missing")
		}
	})

	t.Run("unmounted NFS share falls back to container logs and never serves launch copy", func(t *testing.T) {
		srv, launchHome, _, getLogsCalled := setupCloudRunLogsFixture(t, true, false, "cloud-logging-fallback\n")
		if err := os.WriteFile(filepath.Join(launchHome, "agent.log"), []byte("stale-launch-copy\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		req := httptest.NewRequest(http.MethodGet, "/api/v1/agents/cr-agent/logs?projectId="+logsNFSTestProjectID, nil)
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, req)

		if w.Code != http.StatusOK || w.Body.String() != "cloud-logging-fallback\n" {
			t.Fatalf("status=%d body=%q, want 200 %q", w.Code, w.Body.String(), "cloud-logging-fallback\n")
		}
		if !*getLogsCalled {
			t.Fatal("expected fallback to runtime GetLogs when Cloud Run NFS share is unmounted")
		}
	})
}
