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
	"fmt"
	"os"
	"path/filepath"
	"syscall"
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

func TestUnixIntermediateDirAndDeletePolicyEnforcement(t *testing.T) {
	root := t.TempDir()
	if err := os.Chmod(root, 0o700); err != nil {
		t.Fatal(err)
	}

	// Create a group-writable intermediate directory with a private leaf file inside.
	interDir := filepath.Join(root, "inter")
	nestedDir := filepath.Join(interDir, "nested")
	if err := os.MkdirAll(nestedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	leafPath := filepath.Join(nestedDir, "data.txt")
	if err := os.WriteFile(leafPath, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(interDir, 0o770); err != nil {
		t.Fatal(err)
	}

	priv, err := Open(root, Options{Policy: PolicyPrivateState, Protection: privatefs.Private})
	if err != nil {
		t.Fatalf("Open(private): %v", err)
	}
	defer func() { _ = priv.Close() }()

	if _, err := priv.ReadFile("inter/nested/data.txt"); !errors.Is(err, ErrOwnership) {
		t.Fatalf("ReadFile through group-writable intermediate dir = %v, want ErrOwnership", err)
	}
	if err := priv.WriteFileAtomic("inter/nested/data.txt", []byte("x"), 0o600); !errors.Is(err, ErrOwnership) {
		t.Fatalf("WriteFileAtomic through group-writable intermediate dir = %v, want ErrOwnership", err)
	}
	if _, err := priv.OpenDir("inter/nested"); !errors.Is(err, ErrOwnership) {
		t.Fatalf("OpenDir through group-writable intermediate dir = %v, want ErrOwnership", err)
	}
	if err := priv.MkdirAll("inter/nested/newdir", 0o700); !errors.Is(err, ErrOwnership) {
		t.Fatalf("MkdirAll through group-writable intermediate dir = %v, want ErrOwnership", err)
	}
	// Depth >= 2 where the first component is private (0700) and the second
	// component is group-writable (0770) exercises closing an owned parent fd
	// before failing the policy check on the next component.
	goodDir := filepath.Join(root, "good")
	badChild := filepath.Join(goodDir, "bad")
	if err := os.MkdirAll(badChild, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(badChild, 0o770); err != nil {
		t.Fatal(err)
	}
	if err := priv.MkdirAll("good/bad/leaf", 0o700); !errors.Is(err, ErrOwnership) {
		t.Fatalf("MkdirAll(good/bad/leaf) = %v, want ErrOwnership", err)
	}
	if _, err := OpenBelow(root, "inter/nested", Options{Policy: PolicyPrivateState}); !errors.Is(err, ErrOwnership) {
		t.Fatalf("OpenBelow through group-writable intermediate dir = %v, want ErrOwnership", err)
	}

	// FromRoot and OpenBelow(".") enforce PolicyPrivateState on the root itself.
	gwRoot := filepath.Join(t.TempDir(), "gw-root")
	if err := os.MkdirAll(gwRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(gwRoot, 0o770); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenBelow(gwRoot, ".", Options{Policy: PolicyPrivateState}); !errors.Is(err, ErrOwnership) {
		t.Fatalf("OpenBelow(gwRoot, '.') under PolicyPrivateState = %v, want ErrOwnership", err)
	}
	osRoot, err := os.OpenRoot(gwRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = osRoot.Close() }()
	if _, err := FromRoot(osRoot, gwRoot, Options{Policy: PolicyPrivateState}); !errors.Is(err, ErrOwnership) {
		t.Fatalf("FromRoot(gwRoot) under PolicyPrivateState = %v, want ErrOwnership", err)
	}

	// Remove and RemoveAll enforce TrustPolicy on target entries.
	gwFile := filepath.Join(root, "gw-del.txt")
	if err := os.WriteFile(gwFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(gwFile, 0o660); err != nil {
		t.Fatal(err)
	}
	if err := priv.Remove("gw-del.txt"); !errors.Is(err, ErrOwnership) {
		t.Fatalf("Remove(group-writable) under PolicyPrivateState = %v, want ErrOwnership", err)
	}
	if err := priv.RemoveAll("gw-del.txt"); !errors.Is(err, ErrOwnership) {
		t.Fatalf("RemoveAll(group-writable) under PolicyPrivateState = %v, want ErrOwnership", err)
	}
	if _, err := os.Stat(gwFile); err != nil {
		t.Fatalf("gw-del.txt should still exist after refused delete: %v", err)
	}

	// Foreign-owned entry check under PolicyBrokerDelete.
	foreignUID := uint32(os.Geteuid()) + 54321
	foreignFileSt := &unix.Stat_t{Mode: unix.S_IFREG | 0o600, Nlink: 1, Uid: foreignUID}
	if err := checkEntryDeletePolicy(foreignFileSt, PolicyBrokerDelete, "foreign.txt"); !errors.Is(err, ErrOwnership) {
		t.Fatalf("checkEntryDeletePolicy(foreign file) under PolicyBrokerDelete = %v, want ErrOwnership", err)
	}
	foreignDirSt := &unix.Stat_t{Mode: unix.S_IFDIR | 0o700, Nlink: 2, Uid: foreignUID}
	if err := checkEntryDeletePolicy(foreignDirSt, PolicyBrokerDelete, "foreign-dir"); !errors.Is(err, ErrOwnership) {
		t.Fatalf("checkEntryDeletePolicy(foreign dir) under PolicyBrokerDelete = %v, want ErrOwnership", err)
	}
}

func TestCheckRegularFilePolicyLinkCount(t *testing.T) {
	uid := uint32(os.Geteuid())

	unlinkedOpenSt := &unix.Stat_t{Mode: unix.S_IFREG | 0o600, Nlink: 0, Uid: uid}
	if err := checkRegularFilePolicy(unlinkedOpenSt, PolicyPrivateState, "state.json"); err != nil {
		t.Fatalf("checkRegularFilePolicy(Nlink=0) = %v, want nil (concurrent atomic rename)", err)
	}

	singleLinkSt := &unix.Stat_t{Mode: unix.S_IFREG | 0o600, Nlink: 1, Uid: uid}
	if err := checkRegularFilePolicy(singleLinkSt, PolicyPrivateState, "state.json"); err != nil {
		t.Fatalf("checkRegularFilePolicy(Nlink=1) = %v, want nil", err)
	}

	hardLinkSt := &unix.Stat_t{Mode: unix.S_IFREG | 0o600, Nlink: 2, Uid: uid}
	if err := checkRegularFilePolicy(hardLinkSt, PolicyPrivateState, "state.json"); !errors.Is(err, ErrHardLinked) {
		t.Fatalf("checkRegularFilePolicy(Nlink=2) = %v, want ErrHardLinked", err)
	}

	root := t.TempDir()
	outside := filepath.Join(t.TempDir(), "outside.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(outside, filepath.Join(root, "linked.txt")); err != nil {
		t.Fatal(err)
	}
	d, err := Open(root, Options{Policy: PolicyPrivateState})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = d.Close() }()
	if _, err := d.ReadFile("linked.txt"); !errors.Is(err, ErrHardLinked) {
		t.Fatalf("ReadFile(hard-linked) = %v, want ErrHardLinked", err)
	}
}

func TestUnixWriteFileNoReplace(t *testing.T) {
	root := t.TempDir()
	if err := os.Chmod(root, 0o700); err != nil {
		t.Fatal(err)
	}
	d, err := Open(root, Options{Policy: PolicyPrivateState})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = d.Close() }()

	// Happy path: creates file with requested mode and Nlink == 1.
	if err := d.WriteFileNoReplace("record", []byte("proj-123"), 0o600); err != nil {
		t.Fatalf("WriteFileNoReplace happy path: %v", err)
	}
	got, err := d.ReadFile("record")
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if string(got) != "proj-123" {
		t.Fatalf("content = %q, want %q", string(got), "proj-123")
	}
	info, err := d.Lstat("record")
	if err != nil {
		t.Fatalf("Lstat: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %04o, want 0600", info.Mode().Perm())
	}
	st, ok := info.Sys().(*unix.Stat_t)
	if !ok || st.Nlink != 1 {
		t.Fatalf("Nlink = %v, want 1", st)
	}

	// Second call fails with EEXIST / fs.ErrExist and preserves original content.
	err = d.WriteFileNoReplace("record", []byte("proj-999"), 0o600)
	if !errors.Is(err, unix.EEXIST) || !errors.Is(err, os.ErrExist) {
		t.Fatalf("WriteFileNoReplace existing = %v, want EEXIST / ErrExist", err)
	}
	got, err = d.ReadFile("record")
	if err != nil {
		t.Fatalf("ReadFile after EEXIST: %v", err)
	}
	if string(got) != "proj-123" {
		t.Fatalf("content overwritten on EEXIST: got %q, want %q", string(got), "proj-123")
	}

	// Verify no temp files were left behind.
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "record" {
		t.Fatalf("unexpected entries in root after WriteFileNoReplace: %v", entries)
	}

	// Existing symlink is also refused with EEXIST without following.
	outside := filepath.Join(t.TempDir(), "outside.txt")
	if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	if err := d.WriteFileNoReplace("link", []byte("evil"), 0o600); !errors.Is(err, unix.EEXIST) {
		t.Fatalf("WriteFileNoReplace over symlink = %v, want EEXIST", err)
	}
	if _, err := os.Stat(outside); !os.IsNotExist(err) {
		t.Fatalf("symlink target should not have been created: %v", err)
	}
}

func TestUnixRemoveRegularFileAndSetDirMode(t *testing.T) {
	root := t.TempDir()
	if err := os.Chmod(root, 0o755); err != nil {
		t.Fatal(err)
	}
	d, err := Open(root, Options{Policy: PolicyBrokerDelete})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = d.Close() }()

	if err := os.WriteFile(filepath.Join(root, "reg"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := d.RemoveRegularFile("reg"); err != nil {
		t.Fatalf("RemoveRegularFile(reg): %v", err)
	}

	// Refuses symlink without unlinking it.
	if err := os.Symlink("/nonexistent", filepath.Join(root, "sym")); err != nil {
		t.Fatal(err)
	}
	if err := d.RemoveRegularFile("sym"); !errors.Is(err, ErrSymlink) {
		t.Fatalf("RemoveRegularFile(sym) = %v, want ErrSymlink", err)
	}
	if _, err := os.Lstat(filepath.Join(root, "sym")); err != nil {
		t.Fatalf("symlink should remain after RemoveRegularFile refusal: %v", err)
	}

	// SetDirMode updates directory mode via fd.
	if err := d.SetDirMode(0o700); err != nil {
		t.Fatalf("SetDirMode: %v", err)
	}
	info, err := d.Lstat(".")
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o700 {
		t.Fatalf("mode after SetDirMode = %04o, want 0700", info.Mode().Perm())
	}
}

func TestUnixCreateMaskInvariant(t *testing.T) {
	// Clear process umask so any unmasked group/world write bits would be
	// written verbatim to disk. Do not call t.Parallel() because umask is
	// process-global.
	oldUmask := syscall.Umask(0)
	t.Cleanup(func() {
		syscall.Umask(oldUmask)
	})

	base := t.TempDir()
	if err := os.Chmod(base, 0o755); err != nil {
		t.Fatal(err)
	}

	// OpenCreate with 0o777 under PolicyPrivateState must mask g+w and o+w
	// on every created component so the policy never creates what it refuses.
	d, err := OpenCreate(base, "a/b", 0o777, Options{Policy: PolicyPrivateState})
	if err != nil {
		t.Fatalf("OpenCreate(0o777, PolicyPrivateState): %v", err)
	}
	defer func() { _ = d.Close() }()

	for _, rel := range []string{"a", filepath.Join("a", "b")} {
		info, err := os.Lstat(filepath.Join(base, rel))
		if err != nil {
			t.Fatalf("Lstat(%s): %v", rel, err)
		}
		if got := info.Mode().Perm(); got != 0o755 {
			t.Fatalf("OpenCreate %s mode = %04o, want 0755", rel, got)
		}
	}

	// MkdirAll with 0o777 must also mask to 0o755.
	if err := d.MkdirAll("sub/deep", 0o777); err != nil {
		t.Fatalf("MkdirAll(0o777): %v", err)
	}
	for _, rel := range []string{"sub", "sub/deep"} {
		info, err := d.Lstat(rel)
		if err != nil {
			t.Fatalf("Lstat(%s): %v", rel, err)
		}
		if got := info.Mode().Perm(); got != 0o755 {
			t.Fatalf("MkdirAll %s mode = %04o, want 0755", rel, got)
		}
	}

	// WriteFileAtomic, WriteFileNoReplace, and CreateExclusive with 0o666
	// must mask to 0o644.
	if err := d.WriteFileAtomic("atomic.txt", []byte("a"), 0o666); err != nil {
		t.Fatalf("WriteFileAtomic(0o666): %v", err)
	}
	if err := d.WriteFileNoReplace("noreplace.txt", []byte("b"), 0o666); err != nil {
		t.Fatalf("WriteFileNoReplace(0o666): %v", err)
	}
	if err := d.CreateExclusive("excl.txt", []byte("c"), 0o666); err != nil {
		t.Fatalf("CreateExclusive(0o666): %v", err)
	}
	for _, name := range []string{"atomic.txt", "noreplace.txt", "excl.txt"} {
		info, err := d.Lstat(name)
		if err != nil {
			t.Fatalf("Lstat(%s): %v", name, err)
		}
		if got := info.Mode().Perm(); got != 0o644 {
			t.Fatalf("%s mode = %04o, want 0644", name, got)
		}
	}

	// Policies without RejectGroupWorldWritable preserve caller perms.
	openDir, err := OpenCreate(base, "shared", 0o775, Options{Policy: PolicyProjectReadOnly})
	if err != nil {
		t.Fatalf("OpenCreate(0o775, PolicyProjectReadOnly): %v", err)
	}
	defer func() { _ = openDir.Close() }()
	info, err := os.Lstat(filepath.Join(base, "shared"))
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o775 {
		t.Fatalf("PolicyProjectReadOnly dir mode = %04o, want 0775", got)
	}
}

func TestUnixErrModeTooOpen(t *testing.T) {
	for _, mode := range []os.FileMode{0o775, 0o777} {
		t.Run(fmt.Sprintf("dir_%04o", mode), func(t *testing.T) {
			root := t.TempDir()
			if err := os.Chmod(root, mode); err != nil {
				t.Fatal(err)
			}
			_, err := Open(root, Options{Policy: PolicyPrivateState})
			if !errors.Is(err, ErrModeTooOpen) {
				t.Fatalf("Open(mode %04o) = %v, want ErrModeTooOpen", mode, err)
			}
			if !errors.Is(err, ErrOwnership) {
				t.Fatalf("Open(mode %04o) = %v, want ErrOwnership compatibility", mode, err)
			}
		})
	}

	t.Run("file_group_writable_read_and_remove", func(t *testing.T) {
		root := t.TempDir()
		if err := os.Chmod(root, 0o700); err != nil {
			t.Fatal(err)
		}
		f := filepath.Join(root, "open.txt")
		if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(f, 0o664); err != nil {
			t.Fatal(err)
		}
		d, err := Open(root, Options{Policy: PolicyPrivateState})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = d.Close() }()

		if _, err := d.ReadFile("open.txt"); !errors.Is(err, ErrModeTooOpen) || !errors.Is(err, ErrOwnership) {
			t.Fatalf("ReadFile(0664) = %v, want ErrModeTooOpen wrapping ErrOwnership", err)
		}
		if err := d.Remove("open.txt"); !errors.Is(err, ErrModeTooOpen) || !errors.Is(err, ErrOwnership) {
			t.Fatalf("Remove(0664) = %v, want ErrModeTooOpen wrapping ErrOwnership", err)
		}
	})

	t.Run("foreign_uid_is_ownership_not_mode_too_open", func(t *testing.T) {
		st := &unix.Stat_t{
			Mode: unix.S_IFDIR | 0o700,
			Uid:  uint32(os.Geteuid()) + 1,
		}
		err := checkDirPolicy(st, PolicyPrivateState, "foreign-dir")
		if !errors.Is(err, ErrOwnership) {
			t.Fatalf("checkDirPolicy(foreign UID) = %v, want ErrOwnership", err)
		}
		if errors.Is(err, ErrModeTooOpen) {
			t.Fatalf("checkDirPolicy(foreign UID) = %v, must NOT match ErrModeTooOpen", err)
		}
	})
}

func TestUnixWriteFileAtomicUmaskAndExplicitMode(t *testing.T) {
	root := t.TempDir()
	if err := os.Chmod(root, 0o700); err != nil {
		t.Fatal(err)
	}

	// Under a restrictive umask (0077), default Inherit writes respect process
	// umask (0644 & ^0077 == 0600) rather than bypassing it via Fchmod.
	oldMask := unix.Umask(0o077)
	defer unix.Umask(oldMask)

	inheritDir, err := Open(root, Options{
		Policy:     PolicyProjectReadOnly,
		Protection: privatefs.Inherit,
	})
	if err != nil {
		t.Fatalf("Open(inherit): %v", err)
	}
	defer func() { _ = inheritDir.Close() }()

	if err := inheritDir.WriteFileAtomic("umask-default.txt", []byte("hello"), 0o644); err != nil {
		t.Fatalf("WriteFileAtomic(inherit default): %v", err)
	}
	info, err := inheritDir.Lstat("umask-default.txt")
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("inherit default mode under umask 0077 = %04o, want 0600", got)
	}

	// With ExplicitMode: true, exact perm is applied via Fchmod even under a
	// restrictive umask (e.g., preserving 0640 across atomic replacement).
	explicitDir, err := Open(root, Options{
		Policy:       PolicyProjectReadOnly,
		Protection:   privatefs.Inherit,
		ExplicitMode: true,
	})
	if err != nil {
		t.Fatalf("Open(explicit): %v", err)
	}
	defer func() { _ = explicitDir.Close() }()

	if err := explicitDir.WriteFileAtomic("explicit-mode.txt", []byte("preserved"), 0o640); err != nil {
		t.Fatalf("WriteFileAtomic(explicit): %v", err)
	}
	info, err = explicitDir.Lstat("explicit-mode.txt")
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o640 {
		t.Fatalf("explicit mode under umask 0077 = %04o, want 0640", got)
	}

	// Under a permissive umask (0000), Inherit without ExplicitMode with
	// RejectGroupWorldWritable strips group/world write bits (0666 -> 0644).
	unix.Umask(0o000)

	noGWDir, err := Open(root, Options{
		Policy:     PolicyPrivateState,
		Protection: privatefs.Inherit,
	})
	if err != nil {
		t.Fatalf("Open(no-gw): %v", err)
	}
	defer func() { _ = noGWDir.Close() }()

	if err := noGWDir.WriteFileAtomic("no-gw.txt", []byte("safe"), 0o666); err != nil {
		t.Fatalf("WriteFileAtomic(no-gw): %v", err)
	}
	info, err = noGWDir.Lstat("no-gw.txt")
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o644 {
		t.Fatalf("inherit RejectGroupWorldWritable mode under umask 0000 = %04o, want 0644", got)
	}

	// Protection: privatefs.Private continues to force 0600 even under umask 0000.
	privDir, err := Open(root, Options{
		Policy:     PolicyPrivateState,
		Protection: privatefs.Private,
	})
	if err != nil {
		t.Fatalf("Open(private): %v", err)
	}
	defer func() { _ = privDir.Close() }()

	if err := privDir.WriteFileAtomic("private.txt", []byte("secret"), 0o644); err != nil {
		t.Fatalf("WriteFileAtomic(private): %v", err)
	}
	info, err = privDir.Lstat("private.txt")
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("private mode under umask 0000 = %04o, want 0600", got)
	}

	// ExplicitMode: true with PolicyPrivateState still enforces the create-mask
	// invariant (mode &^= 0o022), never weakening private-state permissions.
	privExplicitDir, err := Open(root, Options{
		Policy:       PolicyPrivateState,
		Protection:   privatefs.Inherit,
		ExplicitMode: true,
	})
	if err != nil {
		t.Fatalf("Open(private explicit): %v", err)
	}
	defer func() { _ = privExplicitDir.Close() }()

	if err := privExplicitDir.WriteFileAtomic("priv-explicit.txt", []byte("safe"), 0o664); err != nil {
		t.Fatalf("WriteFileAtomic(private explicit): %v", err)
	}
	info, err = privExplicitDir.Lstat("priv-explicit.txt")
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o644 {
		t.Fatalf("explicit mode under PolicyPrivateState = %04o, want 0644 (0o022 stripped)", got)
	}
}

func TestUnixSameFile(t *testing.T) {
	root := t.TempDir()
	d, err := Open(root, Options{Policy: PolicyProjectReadOnly})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()

	if err := d.MkdirAll("a", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := d.MkdirAll("b", 0o755); err != nil {
		t.Fatal(err)
	}
	infoA1, err := d.Lstat("a")
	if err != nil {
		t.Fatal(err)
	}
	subA, err := d.OpenDir("a")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = subA.Close() }()
	infoA2, err := subA.Lstat(".")
	if err != nil {
		t.Fatal(err)
	}
	infoB, err := d.Lstat("b")
	if err != nil {
		t.Fatal(err)
	}
	if !SameFile(infoA1, infoA2) {
		t.Fatal("SameFile(a, a/.) = false, want true")
	}
	if SameFile(infoA1, infoB) {
		t.Fatal("SameFile(a, b) = true, want false")
	}
	if SameFile(infoA1, nil) {
		t.Fatal("SameFile(a, nil) = true, want false")
	}
}
