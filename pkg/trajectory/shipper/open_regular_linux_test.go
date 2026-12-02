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

//go:build linux

package shipper

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/util/privatefs"
	"golang.org/x/sys/unix"
)

func TestOpenPinnedRegularFD_ProcENOENTFallback(t *testing.T) {
	openDirFD := func(t *testing.T, dir string) int {
		t.Helper()
		fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		if err != nil {
			t.Fatalf("open dir %s: %v", dir, err)
		}
		t.Cleanup(func() { _ = unix.Close(fd) })
		return fd
	}

	t.Run("regular_file_reopens_via_openat", func(t *testing.T) {
		dir := t.TempDir()
		p := filepath.Join(dir, "s.jsonl")
		want := "{\"ok\":true}\n"
		if err := os.WriteFile(p, []byte(want), 0o600); err != nil {
			t.Fatalf("write: %v", err)
		}
		var origSt unix.Stat_t
		if err := unix.Stat(p, &origSt); err != nil {
			t.Fatalf("stat: %v", err)
		}

		orig := reopenProcFDFn
		t.Cleanup(func() { reopenProcFDFn = orig })
		reopenCalled := false
		reopenProcFDFn = func(_ string, _ int) (int, error) {
			reopenCalled = true
			return -1, syscall.ENOENT
		}

		dirFD := openDirFD(t, dir)
		fd, st, err := openPinnedRegularFD(dirFD, "s.jsonl", unix.O_RDONLY, "artifact s.jsonl")
		if err != nil {
			t.Fatalf("openPinnedRegularFD fallback: %v", err)
		}
		f := os.NewFile(uintptr(fd), p)
		defer func() { _ = f.Close() }()

		if !reopenCalled {
			t.Fatal("expected /proc/self/fd reopen seam to be invoked")
		}
		if st.Dev != origSt.Dev || st.Ino != origSt.Ino {
			t.Fatalf("fallback stat dev/ino = (%d,%d), want (%d,%d)", st.Dev, st.Ino, origSt.Dev, origSt.Ino)
		}
		got, err := io.ReadAll(f)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if string(got) != want {
			t.Fatalf("read = %q, want %q", got, want)
		}
	})

	t.Run("symlink_swap_during_fallback_refused", func(t *testing.T) {
		dir := t.TempDir()
		outside := t.TempDir()
		secret := filepath.Join(outside, "secret.jsonl")
		if err := os.WriteFile(secret, []byte("secret\n"), 0o600); err != nil {
			t.Fatalf("write secret: %v", err)
		}
		p := filepath.Join(dir, "s.jsonl")
		if err := os.WriteFile(p, []byte("ok\n"), 0o600); err != nil {
			t.Fatalf("write: %v", err)
		}

		orig := reopenProcFDFn
		t.Cleanup(func() { reopenProcFDFn = orig })
		reopenProcFDFn = func(_ string, _ int) (int, error) {
			if err := os.Remove(p); err != nil {
				t.Fatalf("remove: %v", err)
			}
			if err := os.Symlink(secret, p); err != nil {
				t.Fatalf("symlink: %v", err)
			}
			return -1, syscall.ENOENT
		}

		dirFD := openDirFD(t, dir)
		fd, _, err := openPinnedRegularFD(dirFD, "s.jsonl", unix.O_RDONLY, "artifact s.jsonl")
		if err == nil {
			_ = unix.Close(fd)
			t.Fatal("expected symlink swap during /proc fallback to be refused")
		}
		if !errors.Is(err, privatefs.ErrReparsePoint) {
			t.Fatalf("expected ErrReparsePoint, got %v", err)
		}
	})

	t.Run("unlink_during_fallback_returns_not_exist", func(t *testing.T) {
		dir := t.TempDir()
		p := filepath.Join(dir, "s.jsonl")
		if err := os.WriteFile(p, []byte("ok\n"), 0o600); err != nil {
			t.Fatalf("write: %v", err)
		}

		orig := reopenProcFDFn
		t.Cleanup(func() { reopenProcFDFn = orig })
		reopenProcFDFn = func(_ string, _ int) (int, error) {
			if err := os.Remove(p); err != nil {
				t.Fatalf("remove: %v", err)
			}
			return -1, syscall.ENOENT
		}

		dirFD := openDirFD(t, dir)
		fd, _, err := openPinnedRegularFD(dirFD, "s.jsonl", unix.O_RDONLY, "artifact s.jsonl")
		if err == nil {
			_ = unix.Close(fd)
			t.Fatal("expected os.ErrNotExist when leaf unlinked during /proc fallback")
		}
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected os.ErrNotExist, got %v", err)
		}
	})

	t.Run("inode_swap_during_fallback_refused", func(t *testing.T) {
		dir := t.TempDir()
		p := filepath.Join(dir, "s.jsonl")
		if err := os.WriteFile(p, []byte("old\n"), 0o600); err != nil {
			t.Fatalf("write: %v", err)
		}

		orig := reopenProcFDFn
		t.Cleanup(func() { reopenProcFDFn = orig })
		reopenProcFDFn = func(_ string, _ int) (int, error) {
			replacement := filepath.Join(dir, "replacement.jsonl")
			if err := os.WriteFile(replacement, []byte("new\n"), 0o600); err != nil {
				t.Fatalf("write replacement: %v", err)
			}
			if err := os.Rename(replacement, p); err != nil {
				t.Fatalf("rename replacement: %v", err)
			}
			return -1, syscall.ENOENT
		}

		dirFD := openDirFD(t, dir)
		fd, _, err := openPinnedRegularFD(dirFD, "s.jsonl", unix.O_RDONLY, "artifact s.jsonl")
		if err == nil {
			_ = unix.Close(fd)
			t.Fatal("expected inode swap during /proc fallback to be refused")
		}
		if !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("expected non-regular/inode-mismatch refusal, got %v", err)
		}
	})

	t.Run("non_enoent_error_does_not_fallback", func(t *testing.T) {
		dir := t.TempDir()
		p := filepath.Join(dir, "s.jsonl")
		if err := os.WriteFile(p, []byte("ok\n"), 0o600); err != nil {
			t.Fatalf("write: %v", err)
		}

		orig := reopenProcFDFn
		t.Cleanup(func() { reopenProcFDFn = orig })
		reopenProcFDFn = func(_ string, _ int) (int, error) {
			return -1, syscall.EACCES
		}

		dirFD := openDirFD(t, dir)
		fd, _, err := openPinnedRegularFD(dirFD, "s.jsonl", unix.O_RDONLY, "artifact s.jsonl")
		if err == nil {
			_ = unix.Close(fd)
			t.Fatal("expected EACCES reopen error without fallback")
		}
		if !errors.Is(err, syscall.EACCES) {
			t.Fatalf("expected syscall.EACCES, got %v", err)
		}
	})
}
