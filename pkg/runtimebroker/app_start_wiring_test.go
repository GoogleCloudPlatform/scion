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
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/appsnapshot"
	"github.com/GoogleCloudPlatform/scion/pkg/projectbundle"
	scionrt "github.com/GoogleCloudPlatform/scion/pkg/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
)

// TestBuildStartContext_AppSnapshotHydratedFromLocalStorage feeds a bound
// application snapshot through buildStartContext with a hub connection backed
// by the hub's local storage, and asserts the start options carry the
// snapshot and the host directory of the verified, cached snapshot.
func TestBuildStartContext_AppSnapshotHydratedFromLocalStorage(t *testing.T) {
	clearSCIONEnv(t)

	// Build and store a real snapshot in the hub's local storage.
	src := t.TempDir()
	write := func(rel, content string, mode os.FileMode) {
		t.Helper()
		full := filepath.Join(src, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
	}
	write("scion-project.yaml", "apiVersion: scion.dev/v1alpha2\nkind: ProjectTemplateBundle\nmetadata:\n  name: hello-app\n  version: 0.1.0\napplication:\n  mountName: hello-app\n", 0o644)
	write("bin/hello", "#!/bin/sh\necho hello\n", 0o755)
	bundle, idx, err := projectbundle.ReadSourceDir(src, projectbundle.DefaultSourceLimits())
	if err != nil {
		t.Fatalf("ReadSourceDir: %v", err)
	}
	defer func() { _ = bundle.Close() }()
	stor, err := storage.NewLocal(storage.Config{LocalPath: t.TempDir()})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	built, err := appsnapshot.BuildAndStore(context.Background(), stor, "", bundle, idx)
	if err != nil {
		t.Fatalf("BuildAndStore: %v", err)
	}

	cfg := DefaultServerConfig()
	cfg.StateDir = t.TempDir()
	// Cached snapshots are read-only trees; make them removable at cleanup.
	cacheDir, err := os.MkdirTemp("", "appcache-wiring-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = filepath.WalkDir(cacheDir, func(p string, d os.DirEntry, err error) error {
			if err == nil && d.IsDir() {
				_ = os.Chmod(p, 0o755)
			}
			return nil
		})
		_ = os.RemoveAll(cacheDir)
	})
	cfg.AppCacheDir = cacheDir
	srv, _ := newTestServerForStartContextMultiProfile(t, cfg, "docker", dispatchRuntimeOtherProfile, "kubernetes")
	srv.hubMu.Lock()
	srv.hubConnections["hub-1"] = &HubConnection{
		Name:         "hub-1",
		IsColocated:  true,
		LocalStorage: stor,
		Hydrator:     newTestHydrator(t),
	}
	srv.hubMu.Unlock()

	appSnap := &api.AppSnapshotMount{
		Name:       "hello-app",
		Version:    "0.1.0",
		MountName:  "hello-app",
		Digest:     built.Digest,
		PathOnPATH: true,
	}
	r := httptest.NewRequest("POST", "/api/v1/agents", nil)
	r.Header.Set("X-Scion-Hub-Connection", "hub-1")
	build := func(snap *api.AppSnapshotMount) *startContext {
		t.Helper()
		sc, err := srv.buildStartContext(context.Background(), startContextInputs{
			Name:        "agent-app",
			AgentID:     "agent-app-id",
			Config:      &CreateAgentConfig{},
			HTTPRequest: r,
			Operation:   opCreate,
			AppSnapshot: snap,
		})
		if err != nil {
			t.Fatalf("buildStartContext: %v", err)
		}
		return sc
	}

	sc := build(appSnap)
	if sc.Opts.AppSnapshot == nil || sc.Opts.AppSnapshot.Digest != built.Digest {
		t.Fatalf("Opts.AppSnapshot = %+v, want digest %s", sc.Opts.AppSnapshot, built.Digest)
	}
	if sc.Opts.AppSnapshotHostDir == "" {
		t.Fatal("Opts.AppSnapshotHostDir is empty")
	}
	if _, err := os.Stat(filepath.Join(sc.Opts.AppSnapshotHostDir, "bin", "hello")); err != nil {
		t.Fatalf("hydrated snapshot is missing bin/hello: %v", err)
	}

	// Without a snapshot nothing is hydrated or mounted.
	sc = build(nil)
	if sc.Opts.AppSnapshot != nil || sc.Opts.AppSnapshotHostDir != "" {
		t.Fatalf("unbound start carries app options: %+v / %q", sc.Opts.AppSnapshot, sc.Opts.AppSnapshotHostDir)
	}
}

// TestBuildStartContext_AppSnapshotHydratedFromLocalStorage_ResolvesColocatedHubID
// verifies that hydrateAppSnapshot resolves the co-located Hub ID lazily when
// hubConn.VerifiedHubID starts empty, locating hub-namespaced snapshots stored
// under hubs/<hubID>/apps/snapshots/<digest>.json.
func TestBuildStartContext_AppSnapshotHydratedFromLocalStorage_ResolvesColocatedHubID(t *testing.T) {
	clearSCIONEnv(t)

	const hubID = "hub-123"

	src := t.TempDir()
	write := func(rel, content string, mode os.FileMode) {
		t.Helper()
		full := filepath.Join(src, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
	}
	write("scion-project.yaml", "apiVersion: scion.dev/v1alpha2\nkind: ProjectTemplateBundle\nmetadata:\n  name: hello-app\n  version: 0.1.0\napplication:\n  mountName: hello-app\n", 0o644)
	write("bin/hello", "#!/bin/sh\necho hello\n", 0o755)
	bundle, idx, err := projectbundle.ReadSourceDir(src, projectbundle.DefaultSourceLimits())
	if err != nil {
		t.Fatalf("ReadSourceDir: %v", err)
	}
	defer func() { _ = bundle.Close() }()

	storageRoot := t.TempDir()
	stor, err := storage.NewLocal(storage.Config{LocalPath: storageRoot})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	built, err := appsnapshot.BuildAndStore(context.Background(), stor, hubID, bundle, idx)
	if err != nil {
		t.Fatalf("BuildAndStore: %v", err)
	}
	expectedManifest := filepath.Join(storageRoot, "hubs", hubID, "apps", "snapshots", built.Digest+".json")
	if _, err := os.Stat(expectedManifest); err != nil {
		t.Fatalf("expected hub-namespaced manifest at %s: %v", expectedManifest, err)
	}

	cfg := DefaultServerConfig()
	cfg.StateDir = t.TempDir()
	cfg.ColocatedHubID = hubID
	cacheDir, err := os.MkdirTemp("", "appcache-wiring-hubid-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = filepath.WalkDir(cacheDir, func(p string, d os.DirEntry, err error) error {
			if err == nil && d.IsDir() {
				_ = os.Chmod(p, 0o755)
			}
			return nil
		})
		_ = os.RemoveAll(cacheDir)
	})
	cfg.AppCacheDir = cacheDir
	srv, _ := newTestServerForStartContextMultiProfile(t, cfg, "docker", dispatchRuntimeOtherProfile, "kubernetes")
	hubConn := &HubConnection{
		Name:          "hub-1",
		IsColocated:   true,
		LocalStorage:  stor,
		Hydrator:      newTestHydrator(t),
		VerifiedHubID: "",
	}
	srv.hubMu.Lock()
	srv.hubConnections["hub-1"] = hubConn
	srv.hubMu.Unlock()

	r := httptest.NewRequest("POST", "/api/v1/agents", nil)
	r.Header.Set("X-Scion-Hub-Connection", "hub-1")
	sc, err := srv.buildStartContext(context.Background(), startContextInputs{
		Name:        "agent-app",
		AgentID:     "agent-app-id",
		Config:      &CreateAgentConfig{},
		HTTPRequest: r,
		Operation:   opCreate,
		AppSnapshot: &api.AppSnapshotMount{
			Name:       "hello-app",
			Version:    "0.1.0",
			MountName:  "hello-app",
			Digest:     built.Digest,
			PathOnPATH: true,
		},
	})
	if err != nil {
		t.Fatalf("buildStartContext: %v", err)
	}
	if sc.Opts.AppSnapshot == nil || sc.Opts.AppSnapshot.Digest != built.Digest {
		t.Fatalf("Opts.AppSnapshot = %+v, want digest %s", sc.Opts.AppSnapshot, built.Digest)
	}
	if sc.Opts.AppSnapshotHostDir == "" {
		t.Fatal("Opts.AppSnapshotHostDir is empty")
	}
	if _, err := os.Stat(filepath.Join(sc.Opts.AppSnapshotHostDir, "bin", "hello")); err != nil {
		t.Fatalf("hydrated snapshot is missing bin/hello: %v", err)
	}
	hubConn.mu.RLock()
	gotHubID := hubConn.VerifiedHubID
	hubConn.mu.RUnlock()
	if gotHubID != hubID {
		t.Fatalf("hubConn.VerifiedHubID = %q, want %q", gotHubID, hubID)
	}
}

// TestAppSnapshot_ReachesStartContextFromEveryHandler posts an appSnapshot to
// the create, start and restart handlers of a broker with no blob source and
// asserts each one tries to hydrate that snapshot (and so fails closed before
// starting anything), which only happens when the handler passes the request's
// snapshot into buildStartContext.
func TestAppSnapshot_ReachesStartContextFromEveryHandler(t *testing.T) {
	const digest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	snap := `"appSnapshot": {"name": "hello-app", "mountName": "hello-app", "digest": "` + digest + `"}`
	cases := []struct {
		name string
		path string
		body string
	}{
		{"create", "/api/v1/agents", `{"name": "test-agent-1", ` + snap + `}`},
		{"start", "/api/v1/agents/test-agent-1/start", `{` + snap + `}`},
		{"restart", "/api/v1/agents/test-agent-1/restart", `{` + snap + `}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearSCIONEnv(t)
			cfg := DefaultServerConfig()
			cfg.StateDir = t.TempDir()
			cfg.AppCacheDir = t.TempDir()
			mgr := &mockManager{agents: []api.AgentInfo{{ID: "container-1", Name: "test-agent-1", Phase: "stopped"}}}
			srv := newTestServerWithManager(t, mgr)
			srv.config.AppCacheDir = cfg.AppCacheDir

			// The handlers answer with a generic message; the cause is logged.
			var logs bytes.Buffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			t.Cleanup(func() { slog.SetDefault(prev) })

			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			srv.Handler().ServeHTTP(w, req)
			if w.Code < 400 {
				t.Fatalf("status = %d, want a refusal: %s", w.Code, w.Body.String())
			}
			if !strings.Contains(logs.String(), "hydrate app snapshot") {
				t.Fatalf("the snapshot did not reach hydration; log: %s", logs.String())
			}
			if mgr.startCalls != 0 {
				t.Fatalf("Start was called %d times after a failed hydration", mgr.startCalls)
			}
		})
	}
}

// TestBuildStartContext_AC11_AppCacheFullAndReconcile verifies AC-11 on the
// runtime broker: when the broker app cache is full with leased snapshots,
// buildStartContext returns typed api.LaunchCodeAppCacheFull (app_cache_full),
// and reconcileAppSnapshotLeases drops leases for containers no longer running.
func TestBuildStartContext_AC11_AppCacheFullAndReconcile(t *testing.T) {
	clearSCIONEnv(t)

	stor, err := storage.NewLocal(storage.Config{LocalPath: t.TempDir()})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	buildSnap := func(name, payload string) *appsnapshot.BuildResult {
		src := t.TempDir()
		write := func(rel, content string, mode os.FileMode) {
			full := filepath.Join(src, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(full, []byte(content), mode); err != nil {
				t.Fatal(err)
			}
		}
		write("scion-project.yaml", "apiVersion: scion.dev/v1alpha2\nkind: ProjectTemplateBundle\nmetadata:\n  name: "+name+"\n  version: 0.1.0\napplication:\n  mountName: "+name+"\n", 0o644)
		write("files/data.bin", payload, 0o644)
		bundle, idx, err := projectbundle.ReadSourceDir(src, projectbundle.DefaultSourceLimits())
		if err != nil {
			t.Fatalf("ReadSourceDir: %v", err)
		}
		defer func() { _ = bundle.Close() }()
		built, err := appsnapshot.BuildAndStore(context.Background(), stor, "", bundle, idx)
		if err != nil {
			t.Fatalf("BuildAndStore: %v", err)
		}
		return built
	}

	snap1 := buildSnap("app-one", strings.Repeat("X", 4096))
	snap2 := buildSnap("app-two", strings.Repeat("Y", 4096))

	cacheDir, err := os.MkdirTemp("", "appcache-full-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = filepath.WalkDir(cacheDir, func(p string, d os.DirEntry, err error) error {
			if err == nil && d.IsDir() {
				_ = os.Chmod(p, 0o755)
			}
			return nil
		})
		_ = os.RemoveAll(cacheDir)
	})

	cfg := DefaultServerConfig()
	cfg.StateDir = t.TempDir()
	cfg.AppCacheDir = cacheDir
	cfg.AppCacheMaxSize = 5 * 1024 // fits 1 snapshot (~4.2 KiB), not 2 (~8.4 KiB)
	srv, _ := newTestServerForStartContextMultiProfile(t, cfg, "docker", dispatchRuntimeOtherProfile, "kubernetes")
	srv.hubMu.Lock()
	srv.hubConnections["hub-1"] = &HubConnection{
		Name:         "hub-1",
		IsColocated:  true,
		LocalStorage: stor,
		Hydrator:     newTestHydrator(t),
	}
	srv.hubMu.Unlock()

	r := httptest.NewRequest("POST", "/api/v1/agents", nil)
	r.Header.Set("X-Scion-Hub-Connection", "hub-1")

	// First agent hydrates snap1 and holds its lease.
	_, err = srv.buildStartContext(context.Background(), startContextInputs{
		Name:        "agent-1",
		AgentID:     "agent-1-id",
		Config:      &CreateAgentConfig{},
		HTTPRequest: r,
		Operation:   opCreate,
		AppSnapshot: &api.AppSnapshotMount{Name: "app-one", MountName: "app-one", Digest: snap1.Digest},
	})
	if err != nil {
		t.Fatalf("first buildStartContext: %v", err)
	}

	// Second agent tries to hydrate snap2 while snap1 is leased -> app_cache_full.
	_, err = srv.buildStartContext(context.Background(), startContextInputs{
		Name:        "agent-2",
		AgentID:     "agent-2-id",
		Config:      &CreateAgentConfig{},
		HTTPRequest: r,
		Operation:   opCreate,
		AppSnapshot: &api.AppSnapshotMount{Name: "app-two", MountName: "app-two", Digest: snap2.Digest},
	})
	var sce *startContextError
	if !errors.As(err, &sce) || sce.Code != api.LaunchCodeAppCacheFull {
		t.Fatalf("expected startContextError(%s), got %v", api.LaunchCodeAppCacheFull, err)
	}

	// Reconcile leases against a runtime with no live containers: agent-1's
	// stale lease is dropped so snap1 can be evicted and agent-2 succeeds.
	prevRT := srv.runtime
	srv.runtime = &scionrt.MockRuntime{
		ListFunc: func(context.Context, map[string]string) ([]api.AgentInfo, error) {
			return nil, nil
		},
	}
	srv.reconcileAppSnapshotLeases(context.Background())
	srv.runtime = prevRT

	sc, err := srv.buildStartContext(context.Background(), startContextInputs{
		Name:        "agent-2",
		AgentID:     "agent-2-id",
		Config:      &CreateAgentConfig{},
		HTTPRequest: r,
		Operation:   opCreate,
		AppSnapshot: &api.AppSnapshotMount{Name: "app-two", MountName: "app-two", Digest: snap2.Digest},
	})
	if err != nil {
		t.Fatalf("buildStartContext(agent-2) after lease reconcile failed: %v", err)
	}
	if sc.Opts.AppSnapshotHostDir == "" {
		t.Fatal("expected hydrated AppSnapshotHostDir after lease reconcile")
	}
}
