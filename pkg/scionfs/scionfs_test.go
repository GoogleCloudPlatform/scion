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

package scionfs

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/internal/testutil/wintest"
	"github.com/GoogleCloudPlatform/scion/pkg/util/privatefs"
)

func TestBasicCRUDAndNavigation(t *testing.T) {
	base := t.TempDir()

	// OpenCreate creates nested directories below trustedBase.
	d, err := OpenCreate(base, ".scion/templates/my-tpl", 0o755, Options{Policy: PolicyProjectReadOnly})
	if err != nil {
		t.Fatalf("OpenCreate: %v", err)
	}
	defer func() { _ = d.Close() }()

	if want := filepath.Join(base, ".scion", "templates", "my-tpl"); d.Path() != want {
		t.Fatalf("Path() = %q, want %q", d.Path(), want)
	}

	// MkdirAll + CreateExclusive + WriteFileAtomic + ReadFile.
	if err := d.MkdirAll("sub/nested", 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := d.CreateExclusive("sub/nested/exclusive.txt", []byte("first"), 0o644); err != nil {
		t.Fatalf("CreateExclusive: %v", err)
	}
	if err := d.CreateExclusive("sub/nested/exclusive.txt", []byte("second"), 0o644); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("second CreateExclusive = %v, want fs.ErrExist", err)
	}
	if err := d.WriteFileAtomic("sub/nested/exclusive.txt", []byte("updated"), 0o644); err != nil {
		t.Fatalf("WriteFileAtomic: %v", err)
	}
	got, err := d.ReadFile("sub/nested/exclusive.txt")
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if string(got) != "updated" {
		t.Fatalf("ReadFile = %q, want %q", got, "updated")
	}

	// OpenRead returns file + info.
	f, info, err := d.OpenRead("sub/nested/exclusive.txt")
	if err != nil {
		t.Fatalf("OpenRead: %v", err)
	}
	_ = f.Close()
	if info.Size() != int64(len("updated")) || !info.Mode().IsRegular() {
		t.Fatalf("OpenRead info = size %d mode %v", info.Size(), info.Mode())
	}

	// Exists & Lstat & ReadDir.
	ok, err := d.Exists("sub/nested/exclusive.txt")
	if err != nil || !ok {
		t.Fatalf("Exists(existing) = (%v, %v), want (true, nil)", ok, err)
	}
	ok, err = d.Exists("sub/nested/missing.txt")
	if err != nil || ok {
		t.Fatalf("Exists(missing) = (%v, %v), want (false, nil)", ok, err)
	}
	entries, err := d.ReadDir("sub/nested")
	if err != nil || len(entries) != 1 || entries[0].Name() != "exclusive.txt" {
		t.Fatalf("ReadDir = (%v, %v), want [exclusive.txt]", entries, err)
	}

	// OpenDir navigation.
	sub, err := d.OpenDir("sub")
	if err != nil {
		t.Fatalf("OpenDir: %v", err)
	}
	got2, err := sub.ReadFile("nested/exclusive.txt")
	if cErr := sub.Close(); cErr != nil {
		t.Fatalf("sub.Close: %v", cErr)
	}
	if err != nil || string(got2) != "updated" {
		t.Fatalf("sub.ReadFile = (%q, %v), want (%q, nil)", got2, err, "updated")
	}

	// OpenBelow + FromRoot.
	below, err := OpenBelow(base, ".scion/templates/my-tpl", Options{Policy: PolicyProjectReadOnly})
	if err != nil {
		t.Fatalf("OpenBelow: %v", err)
	}
	_ = below.Close()

	osRoot, err := os.OpenRoot(d.Path())
	if err != nil {
		t.Fatalf("os.OpenRoot: %v", err)
	}
	defer func() { _ = osRoot.Close() }()
	fromRoot, err := FromRoot(osRoot, d.Path(), Options{Policy: PolicyProjectReadOnly})
	if err != nil {
		t.Fatalf("FromRoot: %v", err)
	}
	defer func() { _ = fromRoot.Close() }()
	got3, err := fromRoot.ReadFile("sub/nested/exclusive.txt")
	if err != nil || string(got3) != "updated" {
		t.Fatalf("fromRoot.ReadFile = (%q, %v), want (%q, nil)", got3, err, "updated")
	}

	// Remove file and RemoveAll directory.
	if err := d.Remove("sub/nested/exclusive.txt"); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if err := d.RemoveAll("sub"); err != nil {
		t.Fatalf("RemoveAll: %v", err)
	}
	ok, err = d.Exists("sub")
	if err != nil || ok {
		t.Fatalf("Exists(sub) after RemoveAll = (%v, %v), want (false, nil)", ok, err)
	}
}

func TestPathValidationAndEscapes(t *testing.T) {
	dir := t.TempDir()
	d, err := Open(dir, Options{Policy: PolicyProjectReadOnly})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = d.Close() }()

	badPaths := []string{
		"",
		".",
		"..",
		"a/../b",
		"../outside",
		"/etc/passwd",
		`a\b`,
		"C:foo",
		"a/b\x00c",
		"a//b",
		"a/",
	}
	for _, p := range badPaths {
		if _, err := d.ReadFile(p); !errors.Is(err, ErrEscape) {
			t.Errorf("ReadFile(%q) = %v, want ErrEscape", p, err)
		}
		if err := d.WriteFileAtomic(p, []byte("x"), 0o644); !errors.Is(err, ErrEscape) {
			t.Errorf("WriteFileAtomic(%q) = %v, want ErrEscape", p, err)
		}
		if err := d.Remove(p); !errors.Is(err, ErrEscape) {
			t.Errorf("Remove(%q) = %v, want ErrEscape", p, err)
		}
		if err := d.RemoveAll(p); !errors.Is(err, ErrEscape) {
			t.Errorf("RemoveAll(%q) = %v, want ErrEscape", p, err)
		}
	}
}

func TestTypeAndSizeChecks(t *testing.T) {
	dir := t.TempDir()
	d, err := Open(dir, Options{
		Policy:       PolicyProjectReadOnly,
		MaxReadBytes: 16,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = d.Close() }()

	if err := d.MkdirAll("subdir", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := d.WriteFileAtomic("small.txt", []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := d.WriteFileAtomic("big.txt", bytes.Repeat([]byte("a"), 32), 0o644); err != nil {
		t.Fatal(err)
	}

	// Directory passed to ReadFile -> ErrNotRegular.
	if _, err := d.ReadFile("subdir"); !errors.Is(err, ErrNotRegular) {
		t.Fatalf("ReadFile(dir) = %v, want ErrNotRegular", err)
	}
	// Regular file passed to OpenDir -> ErrNotDirectory.
	if _, err := d.OpenDir("small.txt"); !errors.Is(err, ErrNotDirectory) {
		t.Fatalf("OpenDir(file) = %v, want ErrNotDirectory", err)
	}
	// Oversized file -> ErrTooLarge.
	if _, err := d.ReadFile("big.txt"); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("ReadFile(big) = %v, want ErrTooLarge", err)
	}
}

func TestHardLinkRefused(t *testing.T) {
	base := t.TempDir()
	outside := filepath.Join(base, "outside.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(base, "root")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	linked := filepath.Join(root, "hardlinked.txt")
	if err := os.Link(outside, linked); err != nil {
		t.Fatalf("os.Link: %v", err)
	}

	d, err := Open(root, Options{Policy: PolicyProjectReadOnly})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = d.Close() }()

	if _, err := d.ReadFile("hardlinked.txt"); !errors.Is(err, ErrHardLinked) {
		t.Fatalf("ReadFile(hardlink) = %v, want ErrHardLinked", err)
	}
	if err := d.WriteFileAtomic("hardlinked.txt", []byte("overwrite"), 0o644); !errors.Is(err, ErrHardLinked) {
		t.Fatalf("WriteFileAtomic(hardlink) = %v, want ErrHardLinked", err)
	}
	got, err := os.ReadFile(outside)
	if err != nil || string(got) != "secret" {
		t.Fatalf("outside file modified: (%q, %v)", got, err)
	}
}

func TestSymlinkRefusalsAndSafeRemoveAll(t *testing.T) {
	base := t.TempDir()
	outsideDir := filepath.Join(base, "outside-dir")
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatal(err)
	}
	canaryPath := filepath.Join(outsideDir, "canary.txt")
	if err := os.WriteFile(canaryPath, []byte("preserve-me"), 0o644); err != nil {
		t.Fatal(err)
	}

	root := filepath.Join(base, "root")
	if err := os.MkdirAll(filepath.Join(root, "real"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Symlink at anchor.
	anchorLink := filepath.Join(base, "anchor-link")
	wintest.MustSymlink(t, root, anchorLink)
	if _, err := Open(anchorLink, Options{Policy: PolicyProjectReadOnly}); !errors.Is(err, ErrSymlink) {
		t.Fatalf("Open(symlink anchor) = %v, want ErrSymlink", err)
	}

	// Symlink at intermediate dir, leaf file, dangling, and escaping relative symlink.
	wintest.MustSymlink(t, outsideDir, filepath.Join(root, "dirlink"))
	wintest.MustSymlink(t, canaryPath, filepath.Join(root, "filelink.txt"))
	wintest.MustSymlink(t, filepath.Join(base, "does-not-exist"), filepath.Join(root, "dangling.txt"))
	wintest.MustSymlink(t, filepath.Join("..", "outside-dir", "canary.txt"), filepath.Join(root, "rel-escape.txt"))

	// OpenBelow refuses symlinked intermediate component.
	if _, err := OpenBelow(base, "root/dirlink", Options{Policy: PolicyProjectReadOnly}); !errors.Is(err, ErrSymlink) {
		t.Fatalf("OpenBelow(dirlink) = %v, want ErrSymlink", err)
	}

	d, err := Open(root, Options{Policy: PolicyProjectReadOnly})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = d.Close() }()

	for _, rel := range []string{"dirlink/canary.txt", "filelink.txt", "dangling.txt", "rel-escape.txt"} {
		if _, err := d.ReadFile(rel); !errors.Is(err, ErrSymlink) {
			t.Errorf("ReadFile(%q) = %v, want ErrSymlink", rel, err)
		}
		if err := d.WriteFileAtomic(rel, []byte("pwn"), 0o644); !errors.Is(err, ErrSymlink) {
			t.Errorf("WriteFileAtomic(%q) = %v, want ErrSymlink", rel, err)
		}
	}
	if _, err := d.OpenDir("dirlink"); !errors.Is(err, ErrSymlink) {
		t.Errorf("OpenDir(dirlink) = %v, want ErrSymlink", err)
	}
	if err := d.MkdirAll("dirlink/newsub", 0o755); !errors.Is(err, ErrSymlink) {
		t.Errorf("MkdirAll(dirlink/newsub) = %v, want ErrSymlink", err)
	}
	// Exists on a path through a symlinked intermediate dir fails closed with ErrSymlink.
	if ok, err := d.Exists("dirlink/canary.txt"); ok || !errors.Is(err, ErrSymlink) {
		t.Errorf("Exists(dirlink/canary.txt) = (%v, %v), want (false, ErrSymlink)", ok, err)
	}

	// WalkDir with RefuseSymlinks returns ErrSymlink.
	err = d.WalkDir(".", WalkOptions{RefuseSymlinks: true}, func(_ string, _ fs.DirEntry, err error) error {
		return err
	})
	if !errors.Is(err, ErrSymlink) {
		t.Fatalf("WalkDir(RefuseSymlinks=true) = %v, want ErrSymlink", err)
	}

	// WalkDir without RefuseSymlinks visits the symlink entry itself and never descends into outsideDir.
	var visited []string
	err = d.WalkDir(".", WalkOptions{}, func(rel string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		visited = append(visited, rel)
		return nil
	})
	if err != nil {
		t.Fatalf("WalkDir: %v", err)
	}
	for _, v := range visited {
		if strings.Contains(v, "canary.txt") {
			t.Fatalf("WalkDir descended through dirlink into external directory: visited=%v", visited)
		}
	}

	// Safe RemoveAll: tree containing a symlink to outsideDir unlinks the
	// symlink itself and leaves outsideDir/canary.txt untouched.
	treeDir := filepath.Join(root, "to-delete")
	if err := os.MkdirAll(treeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(treeDir, "inner.txt"), []byte("bye"), 0o644); err != nil {
		t.Fatal(err)
	}
	wintest.MustSymlink(t, outsideDir, filepath.Join(treeDir, "escape-link"))

	if err := d.RemoveAll("to-delete"); err != nil {
		t.Fatalf("RemoveAll(to-delete): %v", err)
	}
	if ok, err := d.Exists("to-delete"); err != nil || ok {
		t.Fatalf("to-delete still exists after RemoveAll: (%v, %v)", ok, err)
	}
	gotCanary, err := os.ReadFile(canaryPath)
	if err != nil || string(gotCanary) != "preserve-me" {
		t.Fatalf("external canary was affected by RemoveAll: (%q, %v)", gotCanary, err)
	}
}

func TestDeterministicPathSwapTOCTOU(t *testing.T) {
	base := t.TempDir()
	outsideDir := filepath.Join(base, "outside")
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatal(err)
	}
	outsideFile := filepath.Join(outsideDir, "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("top-secret"), 0o644); err != nil {
		t.Fatal(err)
	}

	root := filepath.Join(base, "root")
	if err := os.MkdirAll(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	d, err := Open(root, Options{Policy: PolicyProjectReadOnly, Protection: privatefs.Inherit})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()

	// 1. Swap leaf file for symlink immediately before open_read.
	if err := d.WriteFileAtomic("sub/target.txt", []byte("legit"), 0o644); err != nil {
		t.Fatal(err)
	}
	swapped := false
	restore := SetBeforeStepHookForTest(func(op, rel string) {
		if op == "open_read" && rel == "sub/target.txt" && !swapped {
			swapped = true
			p := filepath.Join(root, "sub", "target.txt")
			_ = os.Remove(p)
			wintest.MustSymlink(t, outsideFile, p)
		}
	})
	_, err = d.ReadFile("sub/target.txt")
	restore()
	if !swapped {
		t.Fatal("before-step hook did not fire for open_read")
	}
	if !errors.Is(err, ErrSymlink) {
		t.Fatalf("ReadFile after swap = %v, want ErrSymlink", err)
	}

	// 2. Swap leaf file for symlink immediately before write_atomic_rename.
	if err := os.Remove(filepath.Join(root, "sub", "target.txt")); err != nil {
		t.Fatal(err)
	}
	if err := d.WriteFileAtomic("sub/target.txt", []byte("legit-2"), 0o644); err != nil {
		t.Fatal(err)
	}
	swapped = false
	restore = SetBeforeStepHookForTest(func(op, rel string) {
		if op == "write_atomic_rename" && rel == "sub/target.txt" && !swapped {
			swapped = true
			p := filepath.Join(root, "sub", "target.txt")
			_ = os.Remove(p)
			wintest.MustSymlink(t, outsideFile, p)
		}
	})
	err = d.WriteFileAtomic("sub/target.txt", []byte("attacker-data"), 0o644)
	restore()
	if !swapped {
		t.Fatal("before-step hook did not fire for write_atomic_rename")
	}
	if !errors.Is(err, ErrSymlink) {
		t.Fatalf("WriteFileAtomic after swap = %v, want ErrSymlink", err)
	}
	gotOutside, err := os.ReadFile(outsideFile)
	if err != nil || string(gotOutside) != "top-secret" {
		t.Fatalf("outside file modified during write swap: (%q, %v)", gotOutside, err)
	}

	// 3. Swap directory for symlink immediately before remove_all.
	victim := filepath.Join(root, "victim")
	if err := os.MkdirAll(victim, 0o755); err != nil {
		t.Fatal(err)
	}
	swapped = false
	restore = SetBeforeStepHookForTest(func(op, rel string) {
		if op == "remove_all" && rel == "victim" && !swapped {
			swapped = true
			_ = os.RemoveAll(victim)
			wintest.MustSymlink(t, outsideDir, victim)
		}
	})
	err = d.RemoveAll("victim")
	restore()
	if !swapped {
		t.Fatal("before-step hook did not fire for remove_all")
	}
	if err != nil {
		t.Fatalf("RemoveAll after swap: %v", err)
	}
	gotOutside, err = os.ReadFile(outsideFile)
	if err != nil || string(gotOutside) != "top-secret" {
		t.Fatalf("outside file deleted/modified during remove_all swap: (%q, %v)", gotOutside, err)
	}

	// 4. Swap intermediate directory for symlink immediately before open_read.
	interDir := filepath.Join(root, "inter")
	if err := os.MkdirAll(interDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(interDir, "secret.txt"), []byte("inside"), 0o644); err != nil {
		t.Fatal(err)
	}
	swapped = false
	restore = SetBeforeStepHookForTest(func(op, rel string) {
		if op == "open_read" && (rel == "inter" || rel == "inter/secret.txt") && !swapped {
			swapped = true
			_ = os.RemoveAll(interDir)
			wintest.MustSymlink(t, outsideDir, interDir)
		}
	})
	_, err = d.ReadFile("inter/secret.txt")
	restore()
	if !swapped {
		t.Fatal("before-step hook did not fire for intermediate directory swap")
	}
	if !errors.Is(err, ErrSymlink) {
		t.Fatalf("ReadFile after intermediate dir swap = %v, want ErrSymlink", err)
	}
}
