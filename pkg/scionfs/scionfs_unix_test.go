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

package scionfs

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/GoogleCloudPlatform/scion/pkg/util/privatefs"
)

func TestUnixFIFONonBlockingRefusal(t *testing.T) {
	root := t.TempDir()
	fifoPath := filepath.Join(root, "pipe.fifo")
	if err := unix.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatalf("Mkfifo: %v", err)
	}

	d, err := Open(root, Options{Policy: PolicyProjectReadOnly})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = d.Close() }()

	done := make(chan error, 1)
	go func() {
		_, err := d.ReadFile("pipe.fifo")
		done <- err
	}()

	select {
	case err := <-done:
		if !errors.Is(err, ErrNotRegular) {
			t.Fatalf("ReadFile(fifo) = %v, want ErrNotRegular", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ReadFile(fifo) blocked instead of failing immediately with O_NONBLOCK")
	}
}

func TestUnixOwnershipAndPermissionPolicy(t *testing.T) {
	root := t.TempDir()
	// Ensure root itself is 0700 so PolicyPrivateState accepts it.
	if err := os.Chmod(root, 0o700); err != nil {
		t.Fatal(err)
	}

	priv, err := Open(root, Options{
		Policy:     PolicyPrivateState,
		Protection: privatefs.Private,
	})
	if err != nil {
		t.Fatalf("Open(private): %v", err)
	}
	defer func() { _ = priv.Close() }()

	// Private writes create 0600 files and 0700 dirs.
	if err := priv.MkdirAll("secdir", 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	dirInfo, err := priv.Lstat("secdir")
	if err != nil {
		t.Fatal(err)
	}
	if got := dirInfo.Mode().Perm(); got != 0o700 {
		t.Fatalf("private dir mode = %04o, want 0700", got)
	}
	if err := priv.WriteFileAtomic("secdir/state.json", []byte(`{"ok":true}`), 0o644); err != nil {
		t.Fatalf("WriteFileAtomic: %v", err)
	}
	fileInfo, err := priv.Lstat("secdir/state.json")
	if err != nil {
		t.Fatal(err)
	}
	if got := fileInfo.Mode().Perm(); got != 0o600 {
		t.Fatalf("private file mode = %04o, want 0600", got)
	}

	// Group-writable file is refused under PolicyPrivateState.
	gwPath := filepath.Join(root, "group-writable.txt")
	if err := os.WriteFile(gwPath, []byte("open"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(gwPath, 0o664); err != nil {
		t.Fatal(err)
	}
	if _, err := priv.ReadFile("group-writable.txt"); !errors.Is(err, ErrOwnership) {
		t.Fatalf("ReadFile(group-writable) under PolicyPrivateState = %v, want ErrOwnership", err)
	}
	if err := priv.WriteFileAtomic("group-writable.txt", []byte("x"), 0o600); !errors.Is(err, ErrOwnership) {
		t.Fatalf("WriteFileAtomic(group-writable) under PolicyPrivateState = %v, want ErrOwnership", err)
	}

	// Same group-writable file is accepted under PolicyProjectReadOnly.
	ro, err := Open(root, Options{Policy: PolicyProjectReadOnly})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ro.Close() }()
	if data, err := ro.ReadFile("group-writable.txt"); err != nil || string(data) != "open" {
		t.Fatalf("ReadFile(group-writable) under PolicyProjectReadOnly = (%q, %v)", data, err)
	}

	// Simulated foreign UID vs AllowedUIDs policy checks.
	foreignUID := uint32(os.Geteuid()) + 12345
	st := &unix.Stat_t{
		Mode:  unix.S_IFREG | 0o600,
		Nlink: 1,
		Uid:   foreignUID,
	}
	if err := checkRegularFilePolicy(st, PolicyPrivateState, "foreign.txt"); !errors.Is(err, ErrOwnership) {
		t.Fatalf("checkRegularFilePolicy(foreign UID) = %v, want ErrOwnership", err)
	}
	allowedPolicy := PolicyPrivateState
	allowedPolicy.AllowedUIDs = []uint32{foreignUID}
	if err := checkRegularFilePolicy(st, allowedPolicy, "foreign.txt"); err != nil {
		t.Fatalf("checkRegularFilePolicy(AllowedUIDs) = %v, want nil", err)
	}
}

func TestUnixRemoveAllReadOnlySubdir(t *testing.T) {
	root := t.TempDir()
	d, err := Open(root, Options{Policy: PolicyBrokerDelete})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()

	if err := d.MkdirAll("rodir/inner", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := d.WriteFileAtomic("rodir/inner/file.txt", []byte("hello"), 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(root, "rodir", "inner"), 0o500); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(root, "rodir"), 0o500); err != nil {
		t.Fatal(err)
	}

	if err := d.RemoveAll("rodir"); err != nil {
		t.Fatalf("RemoveAll(rodir): %v", err)
	}
	if ok, err := d.Exists("rodir"); err != nil || ok {
		t.Fatalf("rodir still exists: (%v, %v)", ok, err)
	}
}
