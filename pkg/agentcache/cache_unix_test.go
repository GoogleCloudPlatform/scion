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

package agentcache

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/scionfs"
)

func TestCache_RefusesSymlinksAndHardlinks(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	outside := t.TempDir()
	outsideFile := filepath.Join(outside, "target.json")
	if err := os.WriteFile(outsideFile, []byte(`{"agents":["secret"]}`), 0o600); err != nil {
		t.Fatal(err)
	}

	cacheDir := filepath.Join(home, ".scion", "cache", "agent-names")
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Symlinked cache entry refused on read and write.
	if err := os.Symlink(outsideFile, filepath.Join(cacheDir, "linked.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadCache("linked"); !errors.Is(err, scionfs.ErrSymlink) {
		t.Fatalf("ReadCache(symlink) = %v, want ErrSymlink", err)
	}
	if err := WriteCache("linked", []string{"overwrite"}); !errors.Is(err, scionfs.ErrSymlink) {
		t.Fatalf("WriteCache(symlink) = %v, want ErrSymlink", err)
	}
	got, err := os.ReadFile(outsideFile)
	if err != nil || string(got) != `{"agents":["secret"]}` {
		t.Fatalf("outside file modified: %q, %v", got, err)
	}

	// Hard-linked cache entry refused on read.
	if err := os.Link(outsideFile, filepath.Join(cacheDir, "hardlinked.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadCache("hardlinked"); !errors.Is(err, scionfs.ErrHardLinked) {
		t.Fatalf("ReadCache(hardlink) = %v, want ErrHardLinked", err)
	}
}

func TestClearCache_DoesNotFollowSymlinkToExternalCanary(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	canaryDir := t.TempDir()
	canaryFile := filepath.Join(canaryDir, "canary.txt")
	if err := os.WriteFile(canaryFile, []byte("keep-me"), 0o600); err != nil {
		t.Fatal(err)
	}

	cacheDir := filepath.Join(home, ".scion", "cache", "agent-names")
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(canaryDir, filepath.Join(cacheDir, "escape")); err != nil {
		t.Fatal(err)
	}

	if err := ClearCache(); err != nil {
		t.Fatalf("ClearCache failed: %v", err)
	}
	if _, err := os.Stat(canaryFile); err != nil {
		t.Fatalf("external canary was damaged by ClearCache: %v", err)
	}
}
