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

package appcache

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/agent"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/appsnapshot"
	"github.com/GoogleCloudPlatform/scion/pkg/projectbundle"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/supervisor"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
)

// TestP81Demo_BinHelloOnPathAfterSystemToolsAndROFails exercises the P8.1
// vertical slice data plane end-to-end (AC-1, AC-9, A2, A8):
//   - v1alpha2 source read -> immutable content-addressed snapshot -> appcache M1 hydration
//   - ResolveAppSnapshotMount produces RO VolumeMount + SCION_APP_* + SCION_APPEND_PATH
//   - supervisor.ChildEnv appends bin/ AFTER system PATH (cannot shadow system tools)
//   - Executing `hello` via resolved PATH succeeds
//   - Writing under $SCION_APP_DIR fails (0555 read-only snapshot directory)
func TestP81Demo_BinHelloOnPathAfterSystemToolsAndROFails(t *testing.T) {
	ctx := context.Background()

	srcDir := t.TempDir()
	mustWrite := func(rel, content string, mode os.FileMode) {
		t.Helper()
		full := filepath.Join(srcDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
	}

	mustWrite("scion-project.yaml", `apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: demo-app
  version: 0.1.0
application:
  mountName: demo-app
templates:
  - slug: app-dev
    path: templates/app-dev
`, 0o644)
	mustWrite("templates/app-dev/scion-agent.yaml", "harness: claude\n", 0o644)
	mustWrite("bin/hello", "#!/bin/sh\necho hello-from-scion-app\n", 0o755)
	// Attempt to plant a tool named `true` — must NOT shadow system /usr/bin/true or /bin/true.
	mustWrite("bin/true", "#!/bin/sh\necho SHADOWED\nexit 1\n", 0o755)

	bundle, idx, err := projectbundle.ReadSourceDir(srcDir, projectbundle.DefaultSourceLimits())
	if err != nil {
		t.Fatalf("ReadSourceDir: %v", err)
	}
	defer func() { _ = bundle.Close() }()

	stor, err := storage.NewLocal(storage.Config{LocalPath: t.TempDir()})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	built, err := appsnapshot.BuildAndStore(ctx, stor, "hub-demo", bundle, idx)
	if err != nil {
		t.Fatalf("BuildAndStore: %v", err)
	}

	cache, err := New(filepath.Join(t.TempDir(), "apps"), DefaultMaxBytes)
	if err != nil {
		t.Fatalf("New cache: %v", err)
	}
	t.Cleanup(func() { _ = makeTreeWritable(cache.BaseDir()) })

	snapDir, err := cache.EnsureSnapshot(ctx, built.Digest, "agent-demo", &LocalStorageSource{
		Storage: stor,
		HubID:   "hub-demo",
	})
	if err != nil {
		t.Fatalf("EnsureSnapshot: %v", err)
	}

	appSnap := &api.AppSnapshotMount{
		Name:       "demo-app",
		Version:    "0.1.0",
		Commit:     "deadbeef",
		MountName:  "demo-app",
		Digest:     built.Digest,
		PathOnPATH: true,
	}
	vol, appEnv, err := agent.ResolveAppSnapshotMount(appSnap, snapDir, nil, "/workspace")
	if err != nil {
		t.Fatalf("ResolveAppSnapshotMount: %v", err)
	}
	if !vol.ReadOnly || vol.Target != "/scion-volumes/demo-app" {
		t.Fatalf("unexpected volume mount: %+v", vol)
	}
	if appEnv["SCION_APPEND_PATH"] != "/scion-volumes/demo-app/bin" {
		t.Fatalf("unexpected SCION_APPEND_PATH: %q", appEnv["SCION_APPEND_PATH"])
	}

	// Simulate in-container supervisor ChildEnv with the materialized snapshot dir.
	childEnv, err := supervisor.ChildEnv(supervisor.Config{}, []string{
		"PATH=/usr/local/bin:/usr/bin:/bin",
		"SCION_APP_DIR=" + snapDir,
		"SCION_APPEND_PATH=" + filepath.Join(snapDir, "bin"),
	})
	if err != nil {
		t.Fatalf("supervisor.ChildEnv: %v", err)
	}

	// 1. Running `hello` via PATH executes bin/hello.
	cmd := exec.Command("/bin/sh", "-c", "hello")
	cmd.Env = childEnv
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("running `hello` via appended PATH failed: %v\noutput: %s", err, out)
	}
	if got := strings.TrimSpace(string(out)); got != "hello-from-scion-app" {
		t.Fatalf("hello output = %q, want hello-from-scion-app", got)
	}

	// 2. Running `true` resolves system `true`, NOT bin/true (A8: append, never shadow).
	trueCmd := exec.Command("/bin/sh", "-c", "command -v true && env true")
	trueCmd.Env = childEnv
	trueOut, err := trueCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("system `true` was shadowed by app bin/true: %v\noutput: %s", err, trueOut)
	}
	if strings.Contains(string(trueOut), "SHADOWED") {
		t.Fatalf("app bin/true shadowed system true: %s", trueOut)
	}

	// 3. Writing under $SCION_APP_DIR fails (0555 read-only snapshot dir; skip only if root).
	if os.Geteuid() != 0 {
		if err := os.WriteFile(filepath.Join(snapDir, "x"), []byte("nope"), 0o644); err == nil {
			t.Fatal("expected writing under $SCION_APP_DIR to fail on read-only snapshot dir")
		}
	}
}
