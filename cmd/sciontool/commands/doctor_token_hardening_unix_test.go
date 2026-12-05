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

package commands

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/scionfs"
)

func TestReadTokenFileSafely_RefusesSymlinkHardLinkFIFO(t *testing.T) {
	t.Run("valid_regular_file", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), ".scion")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		tokPath := filepath.Join(dir, "scion-token")
		if err := os.WriteFile(tokPath, []byte("tok-value\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := readTokenFileSafely(tokPath)
		if err != nil {
			t.Fatalf("readTokenFileSafely: %v", err)
		}
		if string(got) != "tok-value\n" {
			t.Fatalf("got %q, want %q", string(got), "tok-value\n")
		}
	})

	t.Run("symlinked_parent_dir_refused", func(t *testing.T) {
		outside := t.TempDir()
		if err := os.WriteFile(filepath.Join(outside, "scion-token"), []byte("secret"), 0o600); err != nil {
			t.Fatal(err)
		}
		symDir := filepath.Join(t.TempDir(), ".scion")
		if err := os.Symlink(outside, symDir); err != nil {
			t.Fatal(err)
		}
		_, err := readTokenFileSafely(filepath.Join(symDir, "scion-token"))
		if !errors.Is(err, scionfs.ErrSymlink) {
			t.Fatalf("expected ErrSymlink, got %v", err)
		}
	})

	t.Run("symlinked_token_file_refused", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), ".scion")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		outside := filepath.Join(t.TempDir(), "secret")
		if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
			t.Fatal(err)
		}
		tokPath := filepath.Join(dir, "scion-token")
		if err := os.Symlink(outside, tokPath); err != nil {
			t.Fatal(err)
		}
		_, err := readTokenFileSafely(tokPath)
		if !errors.Is(err, scionfs.ErrSymlink) {
			t.Fatalf("expected ErrSymlink, got %v", err)
		}
	})

	t.Run("hard_linked_token_file_refused", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), ".scion")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		outside := filepath.Join(t.TempDir(), "secret")
		if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
			t.Fatal(err)
		}
		tokPath := filepath.Join(dir, "scion-token")
		if err := os.Link(outside, tokPath); err != nil {
			t.Fatal(err)
		}
		_, err := readTokenFileSafely(tokPath)
		if !errors.Is(err, scionfs.ErrHardLinked) {
			t.Fatalf("expected ErrHardLinked, got %v", err)
		}
	})

	t.Run("fifo_token_file_refused_without_blocking", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), ".scion")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		tokPath := filepath.Join(dir, "scion-token")
		if err := syscall.Mkfifo(tokPath, 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := readTokenFileSafely(tokPath)
		if !errors.Is(err, scionfs.ErrNotRegular) {
			t.Fatalf("expected ErrNotRegular, got %v", err)
		}
	})
}
