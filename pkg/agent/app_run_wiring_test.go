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
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
)

// TestStart_AppSnapshotReachesRunConfig drives Manager.Start with a bound
// application snapshot and asserts the runtime receives the read-only mount
// and the SCION_APP_* / SCION_APPEND_PATH environment, and that without a
// snapshot neither is present.
func TestStart_AppSnapshotReachesRunConfig(t *testing.T) {
	appSnap := &api.AppSnapshotMount{
		Name:       "hello-app",
		Version:    "1.0.0",
		Commit:     "deadbeef",
		MountName:  "hello-app",
		Digest:     "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		PathOnPATH: true,
	}
	hostDir := t.TempDir()

	start := func(t *testing.T, withApp bool) runtime.RunConfig {
		t.Helper()
		projectScionDir, _ := startTZFixture(t, "UTC", `"UTC"`)
		var got runtime.RunConfig
		rt := &runtime.MockRuntime{
			ListFunc: func(context.Context, map[string]string) ([]api.AgentInfo, error) {
				return []api.AgentInfo{}, nil
			},
			RunFunc: func(_ context.Context, cfg runtime.RunConfig) (string, error) {
				got = cfg
				return "mock-id", nil
			},
		}
		opts := api.StartOptions{
			Name:        "tz-agent",
			ProjectPath: projectScionDir,
			BrokerMode:  true,
			NoAuth:      true,
			HarnessAuth: "api-key",
			Env:         map[string]string{"SCION_AGENT_ID": "agent-uuid-app"},
		}
		if withApp {
			opts.AppSnapshot = appSnap
			opts.AppSnapshotHostDir = hostDir
		}
		if _, err := NewManager(rt).Start(context.Background(), opts); err != nil {
			t.Fatalf("Start: %v", err)
		}
		return got
	}

	t.Run("bound", func(t *testing.T) {
		cfg := start(t, true)
		var found bool
		for _, v := range cfg.Volumes {
			if v.Target == "/scion-volumes/hello-app" {
				found = true
				if !v.ReadOnly || v.Source != hostDir {
					t.Fatalf("app volume = %+v, want read-only from %s", v, hostDir)
				}
			}
		}
		if !found {
			t.Fatalf("no /scion-volumes/hello-app volume in %+v", cfg.Volumes)
		}
		env := envListToMap(cfg.Env)
		if env["SCION_APP_DIR"] != "/scion-volumes/hello-app" {
			t.Fatalf("SCION_APP_DIR = %q", env["SCION_APP_DIR"])
		}
		if env["SCION_APPEND_PATH"] != "/scion-volumes/hello-app/bin" {
			t.Fatalf("SCION_APPEND_PATH = %q", env["SCION_APPEND_PATH"])
		}
	})

	t.Run("unbound", func(t *testing.T) {
		cfg := start(t, false)
		for _, v := range cfg.Volumes {
			if v.Target == "/scion-volumes/hello-app" {
				t.Fatalf("unexpected app volume %+v", v)
			}
		}
		env := envListToMap(cfg.Env)
		for k := range env {
			if k == "SCION_APP_DIR" || k == "SCION_APPEND_PATH" {
				t.Fatalf("unexpected %s in env", k)
			}
		}
	})
}

// TestStart_AppSnapshotM2WithoutSharedDirs verifies that Manager.Start loads
// server.project_storage from global settings when opts.AppSnapshot is set
// even if the project declares no shared directories, populating
// RunConfig.AppSnapshotStorage for Mode M2 runtimes.
func TestStart_AppSnapshotM2WithoutSharedDirs(t *testing.T) {
	projectScionDir, _ := startTZFixture(t, "UTC", `"UTC"`)
	homeDir := os.Getenv("HOME")
	mountRoot := filepath.Join(homeDir, "nfs-mount")
	if err := os.MkdirAll(filepath.Join(mountRoot, "share-1"), 0o755); err != nil {
		t.Fatal(err)
	}
	settingsYAML := fmt.Sprintf(`schema_version: "1"
server:
  project_storage:
    backend: nfs
    nfs:
      mount_root: %s
      subpath_root: projects
      shares:
        - id: share-1
          server: 10.0.0.5
          export: /exports/scion
          pv_name: scion-nfs-pvc
`, mountRoot)
	if err := os.WriteFile(filepath.Join(homeDir, ".scion", "settings.yaml"), []byte(settingsYAML), 0o644); err != nil {
		t.Fatalf("write global settings: %v", err)
	}

	appSnap := &api.AppSnapshotMount{
		Name:       "m2-app",
		Version:    "1.0.0",
		Commit:     "deadbeef",
		MountName:  "m2-app",
		Digest:     "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		PathOnPATH: true,
	}

	var got runtime.RunConfig
	rt := &runtime.MockRuntime{
		NameFunc: func() string { return "kubernetes" },
		ListFunc: func(context.Context, map[string]string) ([]api.AgentInfo, error) {
			return []api.AgentInfo{}, nil
		},
		RunFunc: func(_ context.Context, cfg runtime.RunConfig) (string, error) {
			got = cfg
			return "k8s-pod-id", nil
		},
	}

	opts := api.StartOptions{
		Name:        "tz-agent",
		ProjectPath: projectScionDir,
		BrokerMode:  true,
		NoAuth:      true,
		HarnessAuth: "api-key",
		SharedDirs:  nil,
		AppSnapshot: appSnap,
		Env: map[string]string{
			"SCION_AGENT_ID":   "agent-uuid-m2",
			"SCION_PROJECT_ID": "11111111-2222-3333-4444-555555555555",
		},
	}
	if _, err := NewManager(rt).Start(context.Background(), opts); err != nil {
		t.Fatalf("Start with M2 app snapshot and no shared dirs failed: %v", err)
	}
	if got.AppSnapshot == nil || got.AppSnapshot.Digest != appSnap.Digest {
		t.Fatalf("RunConfig.AppSnapshot = %+v, want %+v", got.AppSnapshot, appSnap)
	}
	if got.AppSnapshotStorage == nil {
		t.Fatal("RunConfig.AppSnapshotStorage is nil; expected M2 NFS realization")
	}
	if got.AppSnapshotStorage.Backend != "nfs" || got.AppSnapshotStorage.PVClaimName != "scion-nfs-pvc" || got.AppSnapshotStorage.SubPathRoot != "projects" {
		t.Fatalf("RunConfig.AppSnapshotStorage = %+v, want nfs/scion-nfs-pvc/projects", got.AppSnapshotStorage)
	}
}
