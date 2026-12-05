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

package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRemoveProjectConfig(t *testing.T) {
	tmpHome := t.TempDir()
	origHome := os.Getenv("HOME")
	_ = os.Setenv("HOME", tmpHome)
	defer func() { _ = os.Setenv("HOME", origHome) }()

	configDir := filepath.Join(tmpHome, ".scion", "project-configs", "test__aabbccdd", ".scion")
	_ = os.MkdirAll(configDir, 0755)
	_ = os.WriteFile(filepath.Join(configDir, "settings.yaml"), []byte(""), 0644)

	if err := RemoveProjectConfig(configDir); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	parentDir := filepath.Dir(configDir)
	if _, err := os.Stat(parentDir); !os.IsNotExist(err) {
		t.Errorf("expected directory to be removed, but it still exists")
	}
}

func TestRemoveProjectConfig_ThroughMigratedSymlink(t *testing.T) {
	tmpHome := t.TempDir()
	origHome := os.Getenv("HOME")
	_ = os.Setenv("HOME", tmpHome)
	defer func() { _ = os.Setenv("HOME", origHome) }()

	// Build the pre-migration layout directly under the legacy root, then
	// run the real migrator. MigrateLegacyGlobalLayout symlinks each entry
	// it moves individually; the legacy root itself stays a real directory,
	// so configPath is reached through a per-entry symlink, not a symlinked
	// root.
	scionDir := filepath.Join(tmpHome, ".scion")
	entryDir := filepath.Join(scionDir, legacyProjectConfigsDirName, "test__aabbccdd", ".scion")
	_ = os.MkdirAll(entryDir, 0755)
	_ = os.WriteFile(filepath.Join(entryDir, "settings.yaml"), []byte(""), 0644)
	MigrateLegacyGlobalLayout(scionDir, &fakeReporter{})

	realDir := filepath.Join(scionDir, "project-configs", "test__aabbccdd")
	if _, err := os.Stat(realDir); err != nil {
		t.Fatalf("migration did not create the canonical dir: %v", err)
	}
	entryLink := filepath.Join(scionDir, legacyProjectConfigsDirName, "test__aabbccdd")
	if info, err := os.Lstat(entryLink); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("expected %s to be a symlink after migration, got %v, err %v", entryLink, info, err)
	}

	configDir := filepath.Join(entryLink, ".scion")
	if err := RemoveProjectConfig(configDir); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if _, err := os.Stat(realDir); !os.IsNotExist(err) {
		t.Errorf("expected the canonical directory to be removed, but it still exists")
	}
	if _, err := os.Lstat(entryLink); !os.IsNotExist(err) {
		t.Errorf("expected the leftover legacy symlink to be removed, but it still exists (err=%v)", err)
	}
}

// TestRemoveProjectConfig_SiblingSymlinkNotDeleted guards against a
// hand-made or corrupted symlink that points at a different project's
// config entry: only the link itself must be removed, never the sibling it
// points at. Scion never creates a link like this (MigrateLegacyGlobalLayout
// only links an old entry name straight to its own same-named canonical
// entry), but this path is reachable from a project-delete request, so a
// crafted or corrupted link must not turn into a wrong-target recursive
// delete.
func TestRemoveProjectConfig_SiblingSymlinkNotDeleted(t *testing.T) {
	tmpHome := t.TempDir()
	origHome := os.Getenv("HOME")
	_ = os.Setenv("HOME", tmpHome)
	defer func() { _ = os.Setenv("HOME", origHome) }()

	projectConfigsDir := filepath.Join(tmpHome, ".scion", "project-configs")
	sibling := filepath.Join(projectConfigsDir, "b__22222222")
	if err := os.MkdirAll(filepath.Join(sibling, ".scion"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sibling, ".scion", "settings.yaml"), []byte("keep-me"), 0644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(projectConfigsDir, "a__11111111")
	if err := os.Symlink(sibling, link); err != nil {
		t.Fatal(err)
	}

	if err := RemoveProjectConfig(filepath.Join(link, ".scion")); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if _, err := os.Lstat(link); !os.IsNotExist(err) {
		t.Errorf("expected the link itself to be removed, but it still exists (err=%v)", err)
	}
	data, err := os.ReadFile(filepath.Join(sibling, ".scion", "settings.yaml"))
	if err != nil {
		t.Fatalf("sibling project config was deleted: %v", err)
	}
	if string(data) != "keep-me" {
		t.Errorf("sibling project config content changed: got %q", data)
	}
}

// TestRemoveProjectConfig_DotSymlinkNotDeleted guards against a symlink that
// points at project-configs/ itself (directly, or via "."): only the link
// must be removed, never the whole project-configs/ tree.
func TestRemoveProjectConfig_DotSymlinkNotDeleted(t *testing.T) {
	tmpHome := t.TempDir()
	origHome := os.Getenv("HOME")
	_ = os.Setenv("HOME", tmpHome)
	defer func() { _ = os.Setenv("HOME", origHome) }()

	projectConfigsDir := filepath.Join(tmpHome, ".scion", "project-configs")
	other := filepath.Join(projectConfigsDir, "b__22222222", ".scion")
	if err := os.MkdirAll(other, 0755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(projectConfigsDir, "a__11111111")
	if err := os.Symlink(".", link); err != nil {
		t.Fatal(err)
	}

	if err := RemoveProjectConfig(filepath.Join(link, ".scion")); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if _, err := os.Lstat(link); !os.IsNotExist(err) {
		t.Errorf("expected the link itself to be removed, but it still exists (err=%v)", err)
	}
	if _, err := os.Stat(other); err != nil {
		t.Fatalf("project-configs/ was deleted: %v", err)
	}
}

// TestRemoveProjectConfig_RefusesRootItself guards against a configPath that
// resolves to project-configs/ itself, with no entry name at all: it must be
// refused, never removed.
func TestRemoveProjectConfig_RefusesRootItself(t *testing.T) {
	tmpHome := t.TempDir()
	origHome := os.Getenv("HOME")
	_ = os.Setenv("HOME", tmpHome)
	defer func() { _ = os.Setenv("HOME", origHome) }()

	projectConfigsDir := filepath.Join(tmpHome, ".scion", "project-configs")
	if err := os.MkdirAll(projectConfigsDir, 0755); err != nil {
		t.Fatal(err)
	}

	if err := RemoveProjectConfig(projectConfigsDir); err == nil {
		t.Fatal("expected an error removing project-configs/ itself, got nil")
	}
	if _, err := os.Stat(projectConfigsDir); err != nil {
		t.Fatalf("project-configs/ was removed: %v", err)
	}
}

// TestRemoveProjectConfig_MissingEntryThroughSymlinkedHome guards against a
// false ErrPermission when $HOME (or ~/.scion) is itself behind a symlink
// and the requested entry simply doesn't exist: the prefix check resolves
// the canonical side but a missing entry can't resolve on the other side, so
// without an explicit existence check first the two never compare equal.
func TestRemoveProjectConfig_MissingEntryThroughSymlinkedHome(t *testing.T) {
	realHome := filepath.Join(t.TempDir(), "real-home")
	// project-configs/ itself must exist (and so resolve) for this to
	// reproduce the bug: the failure is a mismatch between the resolved
	// canonical root and the unresolved literal path of a missing entry,
	// not a missing root.
	if err := os.MkdirAll(filepath.Join(realHome, ".scion", "project-configs"), 0755); err != nil {
		t.Fatal(err)
	}
	linkedHome := filepath.Join(t.TempDir(), "linked-home")
	if err := os.Symlink(realHome, linkedHome); err != nil {
		t.Fatal(err)
	}
	origHome := os.Getenv("HOME")
	_ = os.Setenv("HOME", linkedHome)
	defer func() { _ = os.Setenv("HOME", origHome) }()

	missing := filepath.Join(linkedHome, ".scion", "project-configs", "gone__33333333", ".scion")
	if err := RemoveProjectConfig(missing); err != nil {
		t.Fatalf("expected nil for a missing entry, got: %v", err)
	}
}

// TestRemoveProjectConfig_ExistingEntryThroughSymlinkedHome removes a real,
// existing entry (not a symlinked one) when $HOME is itself behind a
// symlink. This is the case TestRemoveProjectConfig_MissingEntryThroughSymlinkedHome
// does not cover: that test returns at the missing-entry check before the
// prefix comparison ever runs, so a mutation that compares the unresolved
// project-configs path instead of the resolved root survives unnoticed. This
// test exercises the comparison itself, on a path that must actually match.
func TestRemoveProjectConfig_ExistingEntryThroughSymlinkedHome(t *testing.T) {
	realHome := filepath.Join(t.TempDir(), "real-home")
	entryDir := filepath.Join(realHome, ".scion", "project-configs", "test__aabbccdd", ".scion")
	if err := os.MkdirAll(entryDir, 0755); err != nil {
		t.Fatal(err)
	}
	linkedHome := filepath.Join(t.TempDir(), "linked-home")
	if err := os.Symlink(realHome, linkedHome); err != nil {
		t.Fatal(err)
	}
	origHome := os.Getenv("HOME")
	_ = os.Setenv("HOME", linkedHome)
	defer func() { _ = os.Setenv("HOME", origHome) }()

	configPath := filepath.Join(linkedHome, ".scion", "project-configs", "test__aabbccdd", ".scion")
	if err := RemoveProjectConfig(configPath); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if _, err := os.Stat(filepath.Join(realHome, ".scion", "project-configs", "test__aabbccdd")); !os.IsNotExist(err) {
		t.Errorf("expected the entry to be removed, but it still exists (err=%v)", err)
	}
}

// TestRemoveProjectConfig_LinkInRootToOutsideTargetUnlinked guards a link
// that lives directly under project-configs/ but points somewhere outside
// ~/.scion entirely: only the link is removed, and its target — a real
// project directory unrelated to this one — must survive untouched.
func TestRemoveProjectConfig_LinkInRootToOutsideTargetUnlinked(t *testing.T) {
	tmpHome := t.TempDir()
	origHome := os.Getenv("HOME")
	_ = os.Setenv("HOME", tmpHome)
	defer func() { _ = os.Setenv("HOME", origHome) }()

	outsideTarget := filepath.Join(t.TempDir(), "unrelated-target")
	if err := os.MkdirAll(filepath.Join(outsideTarget, ".scion"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outsideTarget, ".scion", "settings.yaml"), []byte("keep-me"), 0644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(tmpHome, ".scion", "project-configs", "c__33333333")
	if err := os.MkdirAll(filepath.Dir(link), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideTarget, link); err != nil {
		t.Fatal(err)
	}

	if err := RemoveProjectConfig(filepath.Join(link, ".scion")); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if _, err := os.Lstat(link); !os.IsNotExist(err) {
		t.Errorf("expected the link itself to be removed, but it still exists (err=%v)", err)
	}
	data, err := os.ReadFile(filepath.Join(outsideTarget, ".scion", "settings.yaml"))
	if err != nil {
		t.Fatalf("outside target was deleted: %v", err)
	}
	if string(data) != "keep-me" {
		t.Errorf("outside target content changed: got %q", data)
	}
}

// TestRemoveProjectConfig_DanglingLinkInRootThroughSymlinkedHome guards a
// dangling link living directly under project-configs/ when $HOME is itself
// behind a symlink: the link is unlinked, not refused with a permission
// error (which would leave it behind and, in the hub's caller, log a
// spurious warning).
func TestRemoveProjectConfig_DanglingLinkInRootThroughSymlinkedHome(t *testing.T) {
	realHome := filepath.Join(t.TempDir(), "real-home")
	projectConfigsDir := filepath.Join(realHome, ".scion", "project-configs")
	if err := os.MkdirAll(projectConfigsDir, 0755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(projectConfigsDir, "a__11111111")
	if err := os.Symlink(filepath.Join(realHome, "nonexistent-target"), link); err != nil {
		t.Fatal(err)
	}
	linkedHome := filepath.Join(t.TempDir(), "linked-home")
	if err := os.Symlink(realHome, linkedHome); err != nil {
		t.Fatal(err)
	}
	origHome := os.Getenv("HOME")
	_ = os.Setenv("HOME", linkedHome)
	defer func() { _ = os.Setenv("HOME", origHome) }()

	if err := RemoveProjectConfig(filepath.Join(linkedHome, ".scion", "project-configs", "a__11111111", ".scion")); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if _, err := os.Lstat(link); !os.IsNotExist(err) {
		t.Errorf("expected the dangling link to be removed, but it still exists (err=%v)", err)
	}
}

// TestRemoveProjectConfig_LinkOutsideScionRefused guards a link whose own
// location is outside ~/.scion entirely (not inside project-configs/, and
// not in a directory alongside it): refused outright, link kept, regardless
// of what it points at.
func TestRemoveProjectConfig_LinkOutsideScionRefused(t *testing.T) {
	tmpHome := t.TempDir()
	origHome := os.Getenv("HOME")
	_ = os.Setenv("HOME", tmpHome)
	defer func() { _ = os.Setenv("HOME", origHome) }()

	target := filepath.Join(tmpHome, ".scion", "project-configs", "b__22222222")
	if err := os.MkdirAll(filepath.Join(target, ".scion"), 0755); err != nil {
		t.Fatal(err)
	}
	outsideDir := t.TempDir()
	link := filepath.Join(outsideDir, "x")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}

	if err := RemoveProjectConfig(filepath.Join(link, ".scion")); err == nil {
		t.Fatal("expected an error for a link living outside ~/.scion, got nil")
	}

	if _, err := os.Lstat(link); err != nil {
		t.Errorf("expected the link to survive being refused, but it's gone (err=%v)", err)
	}
	if _, err := os.Stat(filepath.Join(target, ".scion")); err != nil {
		t.Errorf("target was deleted despite being refused: %v", err)
	}
}

// TestRemoveProjectConfig_RefusesSymlinkedRootItself guards a configPath
// that names project-configs/ itself when that path happens to be a
// symlink: refused, exactly like the real-directory root-itself case,
// never touched (neither unlinked nor recursed into).
func TestRemoveProjectConfig_RefusesSymlinkedRootItself(t *testing.T) {
	tmpHome := t.TempDir()
	origHome := os.Getenv("HOME")
	_ = os.Setenv("HOME", tmpHome)
	defer func() { _ = os.Setenv("HOME", origHome) }()

	realTarget := filepath.Join(t.TempDir(), "real-project-configs")
	if err := os.MkdirAll(realTarget, 0755); err != nil {
		t.Fatal(err)
	}
	scionDir := filepath.Join(tmpHome, ".scion")
	if err := os.MkdirAll(scionDir, 0755); err != nil {
		t.Fatal(err)
	}
	projectConfigsDir := filepath.Join(scionDir, "project-configs")
	if err := os.Symlink(realTarget, projectConfigsDir); err != nil {
		t.Fatal(err)
	}

	if err := RemoveProjectConfig(projectConfigsDir); err == nil {
		t.Fatal("expected an error removing a symlinked project-configs/ itself, got nil")
	}

	if _, err := os.Lstat(projectConfigsDir); err != nil {
		t.Errorf("expected the project-configs symlink to survive being refused, but it's gone (err=%v)", err)
	}
	if _, err := os.Stat(realTarget); err != nil {
		t.Errorf("the symlink's target was deleted despite being refused: %v", err)
	}
}

// TestRemoveProjectConfig_SiblingLinkInLegacyDirNotDeleted guards the one
// branch that recursively deletes a link's target: a link living in the
// legacy directory but pointing at a *different* entry under
// project-configs/ must only be unlinked, never followed into a recursive
// delete of that other project's config.
func TestRemoveProjectConfig_SiblingLinkInLegacyDirNotDeleted(t *testing.T) {
	tmpHome := t.TempDir()
	origHome := os.Getenv("HOME")
	_ = os.Setenv("HOME", tmpHome)
	defer func() { _ = os.Setenv("HOME", origHome) }()

	scionDir := filepath.Join(tmpHome, ".scion")
	sibling := filepath.Join(scionDir, "project-configs", "b__22222222")
	if err := os.MkdirAll(filepath.Join(sibling, ".scion"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sibling, ".scion", "settings.yaml"), []byte("keep-me"), 0644); err != nil {
		t.Fatal(err)
	}
	legacyDir := filepath.Join(scionDir, legacyProjectConfigsDirName)
	if err := os.MkdirAll(legacyDir, 0755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(legacyDir, "a__11111111")
	if err := os.Symlink(sibling, link); err != nil {
		t.Fatal(err)
	}

	if err := RemoveProjectConfig(filepath.Join(link, ".scion")); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if _, err := os.Lstat(link); !os.IsNotExist(err) {
		t.Errorf("expected the link itself to be removed, but it still exists (err=%v)", err)
	}
	data, err := os.ReadFile(filepath.Join(sibling, ".scion", "settings.yaml"))
	if err != nil {
		t.Fatalf("sibling project config was deleted: %v", err)
	}
	if string(data) != "keep-me" {
		t.Errorf("sibling project config content changed: got %q", data)
	}
}

// TestRemoveProjectConfig_SameNameLinkInLegacyDirToOutsideTargetUnlinked
// guards the same branch against a same-named link whose target lives
// outside ~/.scion entirely: the direct-child-of-root check must still
// refuse the recursive delete, leaving only the link removed.
func TestRemoveProjectConfig_SameNameLinkInLegacyDirToOutsideTargetUnlinked(t *testing.T) {
	tmpHome := t.TempDir()
	origHome := os.Getenv("HOME")
	_ = os.Setenv("HOME", tmpHome)
	defer func() { _ = os.Setenv("HOME", origHome) }()

	outsideTarget := filepath.Join(t.TempDir(), "x__33333333")
	if err := os.MkdirAll(filepath.Join(outsideTarget, ".scion"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outsideTarget, ".scion", "settings.yaml"), []byte("keep-me"), 0644); err != nil {
		t.Fatal(err)
	}
	scionDir := filepath.Join(tmpHome, ".scion")
	legacyDir := filepath.Join(scionDir, legacyProjectConfigsDirName)
	if err := os.MkdirAll(legacyDir, 0755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(legacyDir, "x__33333333")
	if err := os.Symlink(outsideTarget, link); err != nil {
		t.Fatal(err)
	}

	if err := RemoveProjectConfig(filepath.Join(link, ".scion")); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if _, err := os.Lstat(link); !os.IsNotExist(err) {
		t.Errorf("expected the link itself to be removed, but it still exists (err=%v)", err)
	}
	data, err := os.ReadFile(filepath.Join(outsideTarget, ".scion", "settings.yaml"))
	if err != nil {
		t.Fatalf("outside target was deleted: %v", err)
	}
	if string(data) != "keep-me" {
		t.Errorf("outside target content changed: got %q", data)
	}
}

// TestRemoveProjectConfig_LinkInOtherScionSubdirRefused guards against
// widening the recursive-delete branch to any directory beside
// project-configs/: a link living in an unrelated ~/.scion subdirectory
// (not the legacy directory) must be refused outright, never unlinked or
// recursed into.
func TestRemoveProjectConfig_LinkInOtherScionSubdirRefused(t *testing.T) {
	tmpHome := t.TempDir()
	origHome := os.Getenv("HOME")
	_ = os.Setenv("HOME", tmpHome)
	defer func() { _ = os.Setenv("HOME", origHome) }()

	scionDir := filepath.Join(tmpHome, ".scion")
	target := filepath.Join(scionDir, "project-configs", "b__22222222")
	if err := os.MkdirAll(filepath.Join(target, ".scion"), 0755); err != nil {
		t.Fatal(err)
	}
	otherDir := filepath.Join(scionDir, "templates")
	if err := os.MkdirAll(otherDir, 0755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(otherDir, "b__22222222")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}

	if err := RemoveProjectConfig(filepath.Join(link, ".scion")); err == nil {
		t.Fatal("expected an error for a link living in an unrelated ~/.scion subdirectory, got nil")
	}

	if _, err := os.Lstat(link); err != nil {
		t.Errorf("expected the link to survive being refused, but it's gone (err=%v)", err)
	}
	if _, err := os.Stat(filepath.Join(target, ".scion")); err != nil {
		t.Errorf("target was deleted despite being refused: %v", err)
	}
}

// TestRemoveProjectConfig_RelativeConfigPath guards against a relative
// configPath being refused outright: the canonical root is always absolute
// (built from os.UserHomeDir()), so every internal comparison must convert a
// relative path to absolute before comparing it, or a relative entry would
// never match. This is covered by projectkeys.ResolvePathForCompare
// resolving to absolute internally, not by a separate conversion in this
// function, so this test also pins that behaviour.
func TestRemoveProjectConfig_RelativeConfigPath(t *testing.T) {
	tmpHome := t.TempDir()
	origHome := os.Getenv("HOME")
	_ = os.Setenv("HOME", tmpHome)
	defer func() { _ = os.Setenv("HOME", origHome) }()

	projectConfigsDir := filepath.Join(tmpHome, ".scion", "project-configs")
	entryDir := filepath.Join(projectConfigsDir, "rel__1", ".scion")
	if err := os.MkdirAll(entryDir, 0755); err != nil {
		t.Fatal(err)
	}

	origWd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(projectConfigsDir); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(origWd) }()

	// Given relative to the cwd set above.
	if err := RemoveProjectConfig("rel__1/.scion"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, err := os.Stat(filepath.Join(projectConfigsDir, "rel__1")); !os.IsNotExist(err) {
		t.Errorf("expected rel__1 to be removed, but it still exists")
	}
}

// TestRemoveProjectConfig_CleansRawPathWithDotDot guards against a raw,
// uncleaned configPath (containing "..") being judged lexically but acted on
// physically. "a" is a symlink to a *subdirectory* of an outside directory,
// so "a/.." physically lands back in that outside directory (not in
// project-configs/, and not back at "a" — a symlinked path component is
// substituted in place before ".." is applied, it doesn't remember where the
// traversal started), where a same-named symlink also lives. Lexically,
// filepath.Clean collapses "project-configs/a/../b__1" to
// "project-configs/b__1", which was never created — the two views name
// different things unless the raw path is cleaned before use, and without
// that the outside symlink gets unlinked through a path that never
// mentioned its real location.
func TestRemoveProjectConfig_CleansRawPathWithDotDot(t *testing.T) {
	tmpHome := t.TempDir()
	origHome := os.Getenv("HOME")
	_ = os.Setenv("HOME", tmpHome)
	defer func() { _ = os.Setenv("HOME", origHome) }()

	projectConfigsDir := filepath.Join(tmpHome, ".scion", "project-configs")
	if err := os.MkdirAll(projectConfigsDir, 0755); err != nil {
		t.Fatal(err)
	}

	outsideDir := t.TempDir()
	sub := filepath.Join(outsideDir, "sub")
	if err := os.MkdirAll(sub, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(sub, filepath.Join(projectConfigsDir, "a")); err != nil {
		t.Fatal(err)
	}
	outsideLinkTarget := filepath.Join(t.TempDir(), "somewhere-else")
	if err := os.MkdirAll(outsideLinkTarget, 0755); err != nil {
		t.Fatal(err)
	}
	outsideLink := filepath.Join(outsideDir, "b__1")
	if err := os.Symlink(outsideLinkTarget, outsideLink); err != nil {
		t.Fatal(err)
	}

	// Built by concatenation, not filepath.Join, so the ".." survives
	// uncleaned into the call.
	raw := projectConfigsDir + "/a/../b__1"

	if err := RemoveProjectConfig(raw); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if _, err := os.Lstat(outsideLink); err != nil {
		t.Errorf("expected the outside symlink, reachable only through the uncleaned \"..\", to survive untouched, but it's gone (err=%v)", err)
	}
}

func TestRemoveProjectConfig_SafetyCheck(t *testing.T) {
	tmpHome := t.TempDir()
	origHome := os.Getenv("HOME")
	_ = os.Setenv("HOME", tmpHome)
	defer func() { _ = os.Setenv("HOME", origHome) }()

	// Try to remove something outside project-configs — should fail
	outsideDir := filepath.Join(tmpHome, "projects", "important")
	_ = os.MkdirAll(outsideDir, 0755)

	err := RemoveProjectConfig(outsideDir)
	if err == nil {
		t.Error("expected error when removing path outside project-configs")
	}
}
