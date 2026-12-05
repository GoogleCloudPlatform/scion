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

package dialects

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/scionfs"
)

func TestDiscoverAndLoadMappingDialect_RefusesSymlinkHardLinkFIFO(t *testing.T) {
	const validDialect = "dialect: custom\nevent_name_field: event\nmappings: {}\n"

	t.Run("discover_refuses_symlinked_dot_scion", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		outside := t.TempDir()
		if err := os.MkdirAll(filepath.Join(outside, "harness"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(outside, "harness", "dialect.yaml"), []byte(validDialect), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(home, ".scion")); err != nil {
			t.Fatal(err)
		}
		_, err := DiscoverMappingDialect("custom")
		if !errors.Is(err, scionfs.ErrSymlink) {
			t.Fatalf("expected ErrSymlink, got %v", err)
		}
	})

	t.Run("discover_refuses_symlinked_dialect_file", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		bundleDir := filepath.Join(home, ".scion", "harness")
		if err := os.MkdirAll(bundleDir, 0o755); err != nil {
			t.Fatal(err)
		}
		outside := filepath.Join(t.TempDir(), "dialect.yaml")
		if err := os.WriteFile(outside, []byte(validDialect), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(bundleDir, "dialect.yaml")); err != nil {
			t.Fatal(err)
		}
		_, err := DiscoverMappingDialect("custom")
		if !errors.Is(err, scionfs.ErrSymlink) {
			t.Fatalf("expected ErrSymlink, got %v", err)
		}
	})

	t.Run("load_refuses_hard_link_and_fifo", func(t *testing.T) {
		dir := t.TempDir()
		outside := filepath.Join(t.TempDir(), "dialect.yaml")
		if err := os.WriteFile(outside, []byte(validDialect), 0o644); err != nil {
			t.Fatal(err)
		}

		hlPath := filepath.Join(dir, "hl.yaml")
		if err := os.Link(outside, hlPath); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadMappingDialect(hlPath); !errors.Is(err, scionfs.ErrHardLinked) {
			t.Fatalf("expected ErrHardLinked, got %v", err)
		}

		fifoPath := filepath.Join(dir, "fifo.yaml")
		if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadMappingDialect(fifoPath); !errors.Is(err, scionfs.ErrNotRegular) {
			t.Fatalf("expected ErrNotRegular, got %v", err)
		}
	})
}
