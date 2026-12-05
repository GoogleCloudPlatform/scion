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

//go:build windows

package scionfs

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/GoogleCloudPlatform/scion/internal/testutil/wintest"
	"github.com/GoogleCloudPlatform/scion/pkg/util/privatefs"
)

func TestWindowsJunctionRefusedAndSafeRemoveAll(t *testing.T) {
	base := t.TempDir()
	outside := filepath.Join(base, "outside")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	canary := filepath.Join(outside, "canary.txt")
	if err := os.WriteFile(canary, []byte("keep-me"), 0o644); err != nil {
		t.Fatal(err)
	}

	root := filepath.Join(base, "root")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}

	// Junction at anchor is refused by Open.
	anchorJunc := filepath.Join(base, "anchor-junc")
	wintest.MustJunction(t, root, anchorJunc)
	if _, err := Open(anchorJunc, Options{Policy: PolicyProjectReadOnly}); !errors.Is(err, ErrSymlink) {
		t.Fatalf("Open(junction anchor) = %v, want ErrSymlink", err)
	}

	// Junction inside root is refused on traversal and unlinked without descending on RemoveAll.
	junc := filepath.Join(root, "junc")
	wintest.MustJunction(t, outside, junc)

	d, err := Open(root, Options{Policy: PolicyProjectReadOnly})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = d.Close() }()

	if _, err := d.OpenDir("junc"); !errors.Is(err, ErrSymlink) {
		t.Fatalf("OpenDir(junction) = %v, want ErrSymlink", err)
	}
	if _, err := d.ReadFile("junc/canary.txt"); !errors.Is(err, ErrSymlink) {
		t.Fatalf("ReadFile(junction/canary.txt) = %v, want ErrSymlink", err)
	}
	if err := d.WriteFileAtomic("junc/canary.txt", []byte("pwn"), 0o644); !errors.Is(err, ErrSymlink) {
		t.Fatalf("WriteFileAtomic(junction/canary.txt) = %v, want ErrSymlink", err)
	}
	// WalkDir with RefuseSymlinks must detect directory junctions both when
	// walking from "." and when starting directly on the junction.
	if err := d.WalkDir(".", WalkOptions{RefuseSymlinks: true}, func(_ string, _ fs.DirEntry, err error) error {
		return err
	}); !errors.Is(err, ErrSymlink) {
		t.Fatalf("WalkDir('.', RefuseSymlinks=true) with junction = %v, want ErrSymlink", err)
	}
	if err := d.WalkDir("junc", WalkOptions{RefuseSymlinks: true}, func(_ string, _ fs.DirEntry, err error) error {
		return err
	}); !errors.Is(err, ErrSymlink) {
		t.Fatalf("WalkDir('junc', RefuseSymlinks=true) = %v, want ErrSymlink", err)
	}

	sub := filepath.Join(root, "tree")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	wintest.MustJunction(t, outside, filepath.Join(sub, "escape-junc"))
	if err := d.RemoveAll("tree"); err != nil {
		t.Fatalf("RemoveAll(tree with junction): %v", err)
	}
	got, err := os.ReadFile(canary)
	if err != nil || string(got) != "keep-me" {
		t.Fatalf("external canary modified by RemoveAll: (%q, %v)", got, err)
	}
}

func TestWindowsPrivateDACLAndForeignWriterRefusal(t *testing.T) {
	base := t.TempDir()
	d, err := OpenCreate(base, "private-root", 0o700, Options{
		Policy:     PolicyPrivateState,
		Protection: privatefs.Private,
	})
	if err != nil {
		t.Fatalf("OpenCreate(private): %v", err)
	}
	defer func() { _ = d.Close() }()

	wintest.AssertPrivateSD(t, d.Path())

	if err := d.WriteFileAtomic("secret.json", []byte(`{"ok":true}`), 0o600); err != nil {
		t.Fatalf("WriteFileAtomic(private): %v", err)
	}
	secretPath := filepath.Join(d.Path(), "secret.json")
	wintest.AssertPrivateSD(t, secretPath)

	// Grant Users write permission; PolicyPrivateState must refuse reading/writing it.
	u := wintest.UserSID(t)
	wintest.SetDACL(t, secretPath, "D:P(A;;FA;;;"+u+")(A;;FA;;;"+wintest.SIDSystem+")(A;;FW;;;"+wintest.SIDUsers+")")
	if _, err := d.ReadFile("secret.json"); !errors.Is(err, ErrOwnership) {
		t.Fatalf("ReadFile(foreign-writable) = %v, want ErrOwnership", err)
	}
	if err := d.WriteFileAtomic("secret.json", []byte("x"), 0o600); !errors.Is(err, ErrOwnership) {
		t.Fatalf("WriteFileAtomic(foreign-writable) = %v, want ErrOwnership", err)
	}
	if err := d.Remove("secret.json"); !errors.Is(err, ErrOwnership) {
		t.Fatalf("Remove(foreign-writable) = %v, want ErrOwnership", err)
	}
	if err := d.RemoveAll("secret.json"); !errors.Is(err, ErrOwnership) {
		t.Fatalf("RemoveAll(foreign-writable) = %v, want ErrOwnership", err)
	}

	// Foreign-writable intermediate directory refused under PolicyPrivateState.
	if err := d.MkdirAll("inter/nested", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := d.WriteFileAtomic("inter/nested/item.txt", []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	interPath := filepath.Join(d.Path(), "inter")
	wintest.SetDACL(t, interPath, "D:P(A;OICI;FA;;;"+u+")(A;OICI;FA;;;"+wintest.SIDSystem+")(A;;FW;;;"+wintest.SIDUsers+")")
	if _, err := d.ReadFile("inter/nested/item.txt"); !errors.Is(err, ErrOwnership) {
		t.Fatalf("ReadFile through foreign-writable intermediate dir = %v, want ErrOwnership", err)
	}
	if _, err := d.OpenDir("inter/nested"); !errors.Is(err, ErrOwnership) {
		t.Fatalf("OpenDir through foreign-writable intermediate dir = %v, want ErrOwnership", err)
	}

	// OpenBelow(".") and FromRoot enforce PolicyPrivateState on the root itself.
	if _, err := OpenBelow(interPath, ".", Options{Policy: PolicyPrivateState}); !errors.Is(err, ErrOwnership) {
		t.Fatalf("OpenBelow(foreign-writable, '.') = %v, want ErrOwnership", err)
	}
	osRoot, err := os.OpenRoot(interPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = osRoot.Close() }()
	if _, err := FromRoot(osRoot, interPath, Options{Policy: PolicyPrivateState}); !errors.Is(err, ErrOwnership) {
		t.Fatalf("FromRoot(foreign-writable) = %v, want ErrOwnership", err)
	}
}
