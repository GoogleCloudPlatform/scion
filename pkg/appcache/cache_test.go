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

package appcache

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/appsnapshot"
	"github.com/GoogleCloudPlatform/scion/pkg/projectbundle"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
)

func TestCacheEnsureSnapshotAndLeases(t *testing.T) {
	ctx := context.Background()

	// Create a source tree and store its snapshot in local Hub storage.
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
  name: hello-app
  version: 0.1.0
application:
  mountName: hello-app
`, 0o644)
	mustWrite("bin/hello", "#!/bin/sh\necho hello-from-app\n", 0o755)
	mustWrite("files/readme.txt", "read-only data\n", 0o644)

	bundle, idx, err := projectbundle.ReadSourceDir(srcDir, projectbundle.DefaultSourceLimits())
	if err != nil {
		t.Fatalf("ReadSourceDir: %v", err)
	}
	defer func() { _ = bundle.Close() }()

	stor, err := storage.NewLocal(storage.Config{LocalPath: t.TempDir()})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	built, err := appsnapshot.BuildAndStore(ctx, stor, "hub-1", bundle, idx)
	if err != nil {
		t.Fatalf("BuildAndStore: %v", err)
	}

	cache, err := New(filepath.Join(t.TempDir(), "apps"), DefaultMaxBytes)
	if err != nil {
		t.Fatalf("New cache: %v", err)
	}
	t.Cleanup(func() { _ = makeTreeWritable(cache.BaseDir()) })

	src := &LocalStorageSource{Storage: stor, HubID: "hub-1"}
	snapDir, err := cache.EnsureSnapshot(ctx, built.Digest, "agent-1", src)
	if err != nil {
		t.Fatalf("EnsureSnapshot: %v", err)
	}

	if !cache.IsLeased(built.Digest) {
		t.Fatal("expected snapshot to be leased by agent-1")
	}

	// Verify bin/hello exists and is 0555, files/readme.txt is 0444 (on Unix).
	binInfo, err := os.Stat(filepath.Join(snapDir, "bin", "hello"))
	if err != nil {
		t.Fatalf("stat bin/hello: %v", err)
	}
	fileInfo, err := os.Stat(filepath.Join(snapDir, "files", "readme.txt"))
	if err != nil {
		t.Fatalf("stat files/readme.txt: %v", err)
	}
	if runtime.GOOS != "windows" {
		if binInfo.Mode().Perm() != 0o555 {
			t.Fatalf("bin/hello perm = %#o, want 0555", binInfo.Mode().Perm())
		}
		if fileInfo.Mode().Perm() != 0o444 {
			t.Fatalf("files/readme.txt perm = %#o, want 0444", fileInfo.Mode().Perm())
		}
	}

	// Releasing agent-1 drops the lease.
	if err := cache.ReleaseAgent("agent-1"); err != nil {
		t.Fatalf("ReleaseAgent: %v", err)
	}
	if cache.IsLeased(built.Digest) {
		t.Fatal("expected snapshot lease released")
	}
}
