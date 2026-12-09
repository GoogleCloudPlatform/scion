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

package runtime

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/GoogleCloudPlatform/scion/pkg/scionfs"
)

func TestCopyDirContents_PreservesRegularPermissions(t *testing.T) {
	src := t.TempDir()
	dst := t.TempDir()

	cases := []struct {
		name     string
		srcMode  fs.FileMode
		wantMode fs.FileMode
	}{
		{name: "private.txt", srcMode: 0o600, wantMode: 0o600},
		{name: "script.sh", srcMode: 0o755, wantMode: 0o755},
		{name: "readme.md", srcMode: 0o644, wantMode: 0o644},
		{name: "world-writable.txt", srcMode: 0o666, wantMode: 0o644},
		{name: "world-exec.sh", srcMode: 0o777, wantMode: 0o755},
		{name: "group-writable.txt", srcMode: 0o664, wantMode: 0o644},
	}

	for _, tc := range cases {
		p := filepath.Join(src, tc.name)
		if err := os.WriteFile(p, []byte(tc.name), tc.srcMode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, tc.srcMode); err != nil {
			t.Fatal(err)
		}
	}

	if err := copyDirContents(src, dst); err != nil {
		t.Fatalf("copyDirContents() error = %v", err)
	}

	for _, tc := range cases {
		info, err := os.Lstat(filepath.Join(dst, tc.name))
		if err != nil {
			t.Fatalf("lstat %s: %v", tc.name, err)
		}
		if got := info.Mode().Perm(); got != tc.wantMode {
			t.Errorf("%s mode = %04o, want %04o", tc.name, got, tc.wantMode)
		}
		if info.Mode()&(fs.ModeSetuid|fs.ModeSetgid|fs.ModeSticky) != 0 {
			t.Errorf("%s has unexpected special mode bits: %v", tc.name, info.Mode())
		}
	}
}

func TestCopyDirContents_RefusesSourceFIFO(t *testing.T) {
	src := t.TempDir()
	dst := t.TempDir()

	fifoPath := filepath.Join(src, "pipe.fifo")
	if err := unix.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}

	err := copyDirContents(src, dst)
	if !errors.Is(err, scionfs.ErrNotRegular) {
		t.Fatalf("copyDirContents() error = %v, want %v", err, scionfs.ErrNotRegular)
	}
	if _, statErr := os.Lstat(filepath.Join(dst, "pipe.fifo")); !errors.Is(statErr, os.ErrNotExist) {
		t.Errorf("expected FIFO not to be copied to dst, got statErr = %v", statErr)
	}
}

func TestCopyDirContents_RefusesDestinationFIFO(t *testing.T) {
	src := t.TempDir()
	dst := t.TempDir()

	if err := os.WriteFile(filepath.Join(src, "pipe.fifo"), []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	dstFIFO := filepath.Join(dst, "pipe.fifo")
	if err := unix.Mkfifo(dstFIFO, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}

	err := copyDirContents(src, dst)
	if !errors.Is(err, scionfs.ErrNotRegular) {
		t.Fatalf("copyDirContents() error = %v, want %v", err, scionfs.ErrNotRegular)
	}
	info, statErr := os.Lstat(dstFIFO)
	if statErr != nil {
		t.Fatalf("lstat dst FIFO: %v", statErr)
	}
	if info.Mode()&fs.ModeNamedPipe == 0 {
		t.Errorf("expected dst FIFO to remain untouched, got mode %v", info.Mode())
	}
}

func TestCopyDirContents_RefusesDestinationDirectoryCollision(t *testing.T) {
	src := t.TempDir()
	dst := t.TempDir()

	if err := os.WriteFile(filepath.Join(src, "collision"), []byte("file-data"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dst, "collision"), 0o755); err != nil {
		t.Fatal(err)
	}

	err := copyDirContents(src, dst)
	if !errors.Is(err, scionfs.ErrNotRegular) {
		t.Fatalf("copyDirContents() error = %v, want %v", err, scionfs.ErrNotRegular)
	}
}
