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

package pinnedfd

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/util/privatefs"
	"golang.org/x/sys/unix"
)

func openDirFD(t *testing.T, dir string) int {
	t.Helper()
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("open dir %s: %v", dir, err)
	}
	t.Cleanup(func() { _ = unix.Close(fd) })
	return fd
}

func TestOpenRegularFD_RegularFile(t *testing.T) {
	dir := t.TempDir()
	const payload = "hello pinnedfd\n"
	if err := os.WriteFile(filepath.Join(dir, "data.txt"), []byte(payload), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}

	dirFD := openDirFD(t, dir)
	fd, st, err := OpenRegularFD(dirFD, "data.txt", unix.O_RDONLY, "test file")
	if err != nil {
		t.Fatalf("OpenRegularFD: %v", err)
	}
	f := os.NewFile(uintptr(fd), "data.txt")
	defer func() { _ = f.Close() }()

	if st.Size != int64(len(payload)) {
		t.Fatalf("stat size = %d, want %d", st.Size, len(payload))
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		t.Fatalf("stat mode = %#o, want S_IFREG", st.Mode)
	}
	got, err := io.ReadAll(f)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(got) != payload {
		t.Fatalf("content = %q, want %q", string(got), payload)
	}
}

func TestOpenRegularFD_NotExist(t *testing.T) {
	dir := t.TempDir()
	dirFD := openDirFD(t, dir)

	fd, _, err := OpenRegularFD(dirFD, "missing.txt", unix.O_RDONLY, "missing file")
	if !errors.Is(err, os.ErrNotExist) {
		if fd >= 0 {
			_ = unix.Close(fd)
		}
		t.Fatalf("err = %v, want os.ErrNotExist", err)
	}
}

func TestOpenRegularFD_RefusesSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target.txt")
	if err := os.WriteFile(target, []byte("secret"), 0o600); err != nil {
		t.Fatalf("write target: %v", err)
	}
	if err := os.Symlink(target, filepath.Join(dir, "link.txt")); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	dirFD := openDirFD(t, dir)
	fd, _, err := OpenRegularFD(dirFD, "link.txt", unix.O_RDONLY, "symlink file")
	if !errors.Is(err, privatefs.ErrReparsePoint) {
		if fd >= 0 {
			_ = unix.Close(fd)
		}
		t.Fatalf("err = %v, want privatefs.ErrReparsePoint", err)
	}
}

func TestOpenRegularFD_RefusesDirectory(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "subdir"), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	dirFD := openDirFD(t, dir)
	fd, _, err := OpenRegularFD(dirFD, "subdir", unix.O_RDONLY, "subdir")
	if err == nil || !strings.Contains(err.Error(), "not a regular file") {
		if fd >= 0 {
			_ = unix.Close(fd)
		}
		t.Fatalf("err = %v, want 'not a regular file'", err)
	}
}

func TestOpenRegularFD_RefusesFIFO(t *testing.T) {
	dir := t.TempDir()
	fifoPath := filepath.Join(dir, "pipe.fifo")
	if err := unix.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}

	dirFD := openDirFD(t, dir)
	fd, _, err := OpenRegularFD(dirFD, "pipe.fifo", unix.O_RDWR, "fifo")
	if err == nil || !strings.Contains(err.Error(), "not a regular file") {
		if fd >= 0 {
			_ = unix.Close(fd)
		}
		t.Fatalf("err = %v, want 'not a regular file'", err)
	}
}
