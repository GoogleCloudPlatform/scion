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

package config

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/scionfs"
)

func TestWriteWorkspaceRecord_ScionFSAtomicAndPolicy(t *testing.T) {
	oldUmask := syscall.Umask(0)
	t.Cleanup(func() { syscall.Umask(oldUmask) })

	tmpHome := t.TempDir()
	if err := os.Chmod(tmpHome, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", tmpHome)

	recPath, err := BrokerWorkspaceRecordPath("my-proj")
	if err != nil {
		t.Fatalf("BrokerWorkspaceRecordPath: %v", err)
	}
	const wantID = "550e8400-e29b-41d4-a716-446655440000"
	if err := WriteWorkspaceRecord(recPath, wantID); err != nil {
		t.Fatalf("WriteWorkspaceRecord: %v", err)
	}

	got, err := ReadWorkspaceRecord(recPath)
	if err != nil {
		t.Fatalf("ReadWorkspaceRecord: %v", err)
	}
	if got != wantID {
		t.Fatalf("record = %q, want %q", got, wantID)
	}

	dirInfo, err := os.Lstat(filepath.Dir(recPath))
	if err != nil {
		t.Fatal(err)
	}
	if dirInfo.Mode().Perm()&0o022 != 0 {
		t.Fatalf("broker-workspaces dir mode = %04o, must not be group/world writable", dirInfo.Mode().Perm())
	}
	fileInfo, err := os.Lstat(recPath)
	if err != nil {
		t.Fatal(err)
	}
	if fileInfo.Mode().Perm()&0o022 != 0 {
		t.Fatalf("record file mode = %04o, must not be group/world writable", fileInfo.Mode().Perm())
	}

	// Refuses symlinked record target.
	symTarget := filepath.Join(t.TempDir(), "outside")
	symRec := filepath.Join(filepath.Dir(recPath), "evil-proj")
	if err := os.Symlink(symTarget, symRec); err != nil {
		t.Fatal(err)
	}
	if err := WriteWorkspaceRecord(symRec, wantID); !errors.Is(err, scionfs.ErrSymlink) {
		t.Fatalf("WriteWorkspaceRecord(symlink) = %v, want scionfs.ErrSymlink", err)
	}
}

func TestEnsurePrivateStateDir_ScopesToGlobalDir(t *testing.T) {
	oldUmask := syscall.Umask(0)
	t.Cleanup(func() { syscall.Umask(oldUmask) })

	tmpHome := t.TempDir()
	if err := os.Chmod(tmpHome, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", tmpHome)

	// Path inside globalDir is created with 0o755 even when caller passes 0o777.
	inside := filepath.Join(tmpHome, GlobalDir, "projects", "demo")
	handled, err := EnsurePrivateStateDir(inside, 0o777)
	if !handled || err != nil {
		t.Fatalf("EnsurePrivateStateDir(inside) = (%v, %v), want (true, nil)", handled, err)
	}
	info, err := os.Lstat(inside)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o755 {
		t.Fatalf("inside dir mode = %04o, want 0755", got)
	}

	// Path outside globalDir returns (false, nil) without creating it.
	outside := filepath.Join(t.TempDir(), "not-global")
	handled, err = EnsurePrivateStateDir(outside, 0o755)
	if handled || err != nil {
		t.Fatalf("EnsurePrivateStateDir(outside) = (%v, %v), want (false, nil)", handled, err)
	}
	if _, err := os.Lstat(outside); !os.IsNotExist(err) {
		t.Fatalf("outside dir should not have been created: %v", err)
	}
}
