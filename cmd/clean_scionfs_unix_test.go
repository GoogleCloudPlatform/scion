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

package cmd

import (
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/scionfs"
)

func TestRemoveScionDirSafe_RefusesSymlinkTarget(t *testing.T) {
	projectDir := t.TempDir()
	canaryDir := t.TempDir()
	canaryFile := filepath.Join(canaryDir, "canary.txt")
	if err := os.WriteFile(canaryFile, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}

	scionLink := filepath.Join(projectDir, ".scion")
	if err := os.Symlink(canaryDir, scionLink); err != nil {
		t.Fatal(err)
	}

	if err := verifyScionDirForClean(scionLink); !errors.Is(err, scionfs.ErrSymlink) {
		t.Fatalf("verifyScionDirForClean(symlink) = %v, want ErrSymlink", err)
	}
	if err := removeScionDirSafe(scionLink); !errors.Is(err, scionfs.ErrSymlink) {
		t.Fatalf("removeScionDirSafe(symlink) = %v, want ErrSymlink", err)
	}
	if _, err := os.Stat(canaryFile); err != nil {
		t.Fatalf("external canary was affected: %v", err)
	}
}

func TestRemoveScionDirSafe_PreservesExternalCanaryBehindNestedSymlink(t *testing.T) {
	projectDir := t.TempDir()
	canaryDir := t.TempDir()
	canaryFile := filepath.Join(canaryDir, "canary.txt")
	if err := os.WriteFile(canaryFile, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}

	scionDir := filepath.Join(projectDir, ".scion")
	if err := os.MkdirAll(filepath.Join(scionDir, "templates"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scionDir, "settings.yaml"), []byte("schema_version: '1'\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(canaryDir, filepath.Join(scionDir, "templates", "escape")); err != nil {
		t.Fatal(err)
	}

	if err := removeScionDirSafe(scionDir); err != nil {
		t.Fatalf("removeScionDirSafe failed: %v", err)
	}
	if _, err := os.Lstat(scionDir); !os.IsNotExist(err) {
		t.Fatalf(".scion still exists: %v", err)
	}
	if _, err := os.Stat(canaryFile); err != nil {
		t.Fatalf("external canary was damaged: %v", err)
	}
}

func TestRemoveScionDirSafe_PathSwapPreservesExternalCanary(t *testing.T) {
	projectDir := t.TempDir()
	canaryDir := t.TempDir()
	canaryFile := filepath.Join(canaryDir, "canary.txt")
	if err := os.WriteFile(canaryFile, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}

	scionDir := filepath.Join(projectDir, ".scion")
	if err := os.MkdirAll(scionDir, 0o755); err != nil {
		t.Fatal(err)
	}

	var swapped atomic.Bool
	restore := scionfs.SetBeforeStepHookForTest(func(op, rel string) {
		if op == "remove_all" && rel == ".scion" && swapped.CompareAndSwap(false, true) {
			_ = os.RemoveAll(scionDir)
			_ = os.Symlink(canaryDir, scionDir)
		}
	})
	defer restore()

	if err := removeScionDirSafe(scionDir); err != nil {
		t.Fatalf("removeScionDirSafe during swap failed: %v", err)
	}
	if !swapped.Load() {
		t.Fatal("expected swap hook to fire")
	}
	if _, err := os.Stat(canaryFile); err != nil {
		t.Fatalf("external canary was damaged during path swap: %v", err)
	}
}
