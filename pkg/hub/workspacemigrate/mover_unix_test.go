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

package workspacemigrate

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"testing"
)

func inodeOf(t *testing.T, path string) uint64 {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("lstat %s: %v", path, err)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatalf("unexpected stat type for %s", path)
	}
	return st.Ino
}

func snapshotTree(t *testing.T, root string) map[string]string {
	t.Helper()
	snap := map[string]string{}
	err := filepath.Walk(root, func(p string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		linfo, err := os.Lstat(p)
		if err != nil {
			return err
		}
		switch {
		case linfo.Mode()&os.ModeSymlink != 0:
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}
			snap[rel] = "symlink:" + target
		case linfo.IsDir():
			snap[rel] = "dir"
		default:
			data, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			snap[rel] = "file:" + string(data)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	return snap
}

func assertTreeEqual(t *testing.T, got, want map[string]string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("tree entry count mismatch:\ngot:  %v\nwant: %v", got, want)
	}
	for k, wv := range want {
		if gv, ok := got[k]; !ok || gv != wv {
			t.Fatalf("tree mismatch at %q: got=%q (ok=%v), want=%q", k, gv, ok, wv)
		}
	}
}

func makeLocalPaths(t *testing.T) Paths {
	t.Helper()
	tmp := t.TempDir()
	src := filepath.Join(tmp, "projects", "demo")
	sdParent := filepath.Join(tmp, "project-configs", "demo__12345678", "shared-dirs")
	dst := filepath.Join(sdParent, "orig-workspace")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatalf("mkdir src: %v", err)
	}
	return Paths{
		Source:           src,
		Dest:             dst,
		SharedDirsParent: sdParent,
		LocalBackend:     true,
		OwnerGID:         -1,
	}
}

func TestOSMover_LocalMarkerFile_CopyAndLeaveAndRollback(t *testing.T) {
	ctx := context.Background()
	paths := makeLocalPaths(t)

	if err := os.WriteFile(filepath.Join(paths.Source, "hello.txt"), []byte("user-data"), 0o644); err != nil {
		t.Fatalf("write hello.txt: %v", err)
	}
	markerContent := "project_id: proj-123\n"
	if err := os.WriteFile(filepath.Join(paths.Source, ".scion"), []byte(markerContent), 0o644); err != nil {
		t.Fatalf("write .scion marker: %v", err)
	}
	origMarkerIno := inodeOf(t, filepath.Join(paths.Source, ".scion"))
	beforeSnap := snapshotTree(t, paths.Source)

	moved, err := (OSMover{}).Move(ctx, paths)
	if err != nil || !moved {
		t.Fatalf("Move = (%v, %v), want (true, nil)", moved, err)
	}

	// dest/.scion must remain in place with its original inode (never moved out).
	destMarker := filepath.Join(paths.Dest, ".scion")
	if gotIno := inodeOf(t, destMarker); gotIno != origMarkerIno {
		t.Fatalf("dest/.scion inode changed: got %d, want %d", gotIno, origMarkerIno)
	}
	// source/.scion must be a separate copied regular file with identical content.
	srcMarker := filepath.Join(paths.Source, ".scion")
	srcInfo, err := os.Lstat(srcMarker)
	if err != nil {
		t.Fatalf("lstat source/.scion: %v", err)
	}
	if !srcInfo.Mode().IsRegular() || srcInfo.Mode().Perm() != 0o644 {
		t.Fatalf("source/.scion mode = %v, want regular 0644", srcInfo.Mode())
	}
	if gotIno := inodeOf(t, srcMarker); gotIno == origMarkerIno {
		t.Fatalf("source/.scion should be a copy, not the same inode %d", origMarkerIno)
	}
	gotContent, err := os.ReadFile(srcMarker)
	if err != nil || string(gotContent) != markerContent {
		t.Fatalf("source/.scion content = (%q, %v), want %q", string(gotContent), err, markerContent)
	}
	// User file is in dest only.
	if _, err := os.Stat(filepath.Join(paths.Source, "hello.txt")); !os.IsNotExist(err) {
		t.Fatalf("hello.txt should not be in source, err=%v", err)
	}
	if data, err := os.ReadFile(filepath.Join(paths.Dest, "hello.txt")); err != nil || string(data) != "user-data" {
		t.Fatalf("dest/hello.txt = (%q, %v), want user-data", string(data), err)
	}

	// Rollback restores exact pre-migration tree and cleans empty shared-dirs parent.
	if err := (OSMover{}).Rollback(ctx, paths); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if _, err := os.Lstat(paths.Dest); !os.IsNotExist(err) {
		t.Fatalf("dest should not exist after rollback, err=%v", err)
	}
	if _, err := os.Lstat(paths.SharedDirsParent); !os.IsNotExist(err) {
		t.Fatalf("empty shared-dirs parent should be removed after rollback, err=%v", err)
	}
	assertTreeEqual(t, snapshotTree(t, paths.Source), beforeSnap)
}

func TestOSMover_LocalScionDirWithAgents_CopyAndLeaveAndRollback(t *testing.T) {
	ctx := context.Background()
	paths := makeLocalPaths(t)

	// Populate user file + .scion/ with settings, nested templates, and agents/*.
	mustWrite := func(rel, content string) {
		t.Helper()
		full := filepath.Join(paths.Source, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}
	mustWrite("README.md", "workspace-readme")
	mustWrite(".scion/settings.yaml", "schema_version: '1'\n")
	mustWrite(".scion/templates/custom/prompt.md", "hello template")
	mustWrite(".scion/agents/ag-1/home/token.txt", "secret-1")
	mustWrite(".scion/agents/ag-2/home/token.txt", "secret-2")

	origScionIno := inodeOf(t, filepath.Join(paths.Source, ".scion"))
	origAgentsIno := inodeOf(t, filepath.Join(paths.Source, ".scion", "agents"))
	beforeSnap := snapshotTree(t, paths.Source)

	moved, err := (OSMover{}).Move(ctx, paths)
	if err != nil || !moved {
		t.Fatalf("Move = (%v, %v), want (true, nil)", moved, err)
	}

	// dest/.scion and dest/.scion/agents must keep their exact inodes (mountpoints never moved).
	if got := inodeOf(t, filepath.Join(paths.Dest, ".scion")); got != origScionIno {
		t.Fatalf("dest/.scion inode changed: got %d, want %d", got, origScionIno)
	}
	if got := inodeOf(t, filepath.Join(paths.Dest, ".scion", "agents")); got != origAgentsIno {
		t.Fatalf("dest/.scion/agents inode changed: got %d, want %d", got, origAgentsIno)
	}

	// dest/.scion/agents MUST be empty (zero agent state in orig-workspace).
	destAgentsEntries, err := os.ReadDir(filepath.Join(paths.Dest, ".scion", "agents"))
	if err != nil {
		t.Fatalf("readdir dest/.scion/agents: %v", err)
	}
	if len(destAgentsEntries) != 0 {
		t.Fatalf("dest/.scion/agents must be empty after Move, found %d entries", len(destAgentsEntries))
	}

	// source/.scion has copied non-agents files AND moved agents/* children.
	for rel, want := range map[string]string{
		".scion/settings.yaml":              "schema_version: '1'\n",
		".scion/templates/custom/prompt.md": "hello template",
		".scion/agents/ag-1/home/token.txt": "secret-1",
		".scion/agents/ag-2/home/token.txt": "secret-2",
	} {
		data, err := os.ReadFile(filepath.Join(paths.Source, rel))
		if err != nil || string(data) != want {
			t.Fatalf("source/%s = (%q, %v), want %q", rel, string(data), err, want)
		}
	}

	// Rollback must restore the exact pre-migration tree, including agents/*.
	if err := (OSMover{}).Rollback(ctx, paths); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	assertTreeEqual(t, snapshotTree(t, paths.Source), beforeSnap)
}

func TestOSMover_LocalSymlinkRefusalAtEveryLevel(t *testing.T) {
	ctx := context.Background()
	outside := filepath.Join(t.TempDir(), "outside.txt")
	if err := os.WriteFile(outside, []byte("outside-secret"), 0o644); err != nil {
		t.Fatalf("write outside: %v", err)
	}

	cases := []struct {
		name  string
		setup func(t *testing.T, src string)
	}{
		{
			name: "top-level .scion symlink",
			setup: func(t *testing.T, src string) {
				if err := os.Symlink(outside, filepath.Join(src, ".scion")); err != nil {
					t.Fatalf("symlink .scion: %v", err)
				}
			},
		},
		{
			name: "direct child symlink inside .scion",
			setup: func(t *testing.T, src string) {
				if err := os.MkdirAll(filepath.Join(src, ".scion", "agents", "ag-1"), 0o755); err != nil {
					t.Fatalf("mkdir: %v", err)
				}
				if err := os.WriteFile(filepath.Join(src, ".scion", "agents", "ag-1", "tok"), []byte("tok"), 0o644); err != nil {
					t.Fatalf("write tok: %v", err)
				}
				if err := os.Symlink(outside, filepath.Join(src, ".scion", "settings.yaml")); err != nil {
					t.Fatalf("symlink settings.yaml: %v", err)
				}
			},
		},
		{
			name: ".scion/agents symlink",
			setup: func(t *testing.T, src string) {
				if err := os.MkdirAll(filepath.Join(src, ".scion"), 0o755); err != nil {
					t.Fatalf("mkdir .scion: %v", err)
				}
				if err := os.Symlink(outside, filepath.Join(src, ".scion", "agents")); err != nil {
					t.Fatalf("symlink agents: %v", err)
				}
			},
		},
		{
			name: "nested symlink under .scion/templates/sub",
			setup: func(t *testing.T, src string) {
				if err := os.MkdirAll(filepath.Join(src, ".scion", "templates", "sub"), 0o755); err != nil {
					t.Fatalf("mkdir: %v", err)
				}
				if err := os.MkdirAll(filepath.Join(src, ".scion", "agents", "ag-1"), 0o755); err != nil {
					t.Fatalf("mkdir agents: %v", err)
				}
				if err := os.WriteFile(filepath.Join(src, ".scion", "agents", "ag-1", "tok"), []byte("tok"), 0o644); err != nil {
					t.Fatalf("write tok: %v", err)
				}
				if err := os.WriteFile(filepath.Join(src, ".scion", "settings.yaml"), []byte("ok: true\n"), 0o644); err != nil {
					t.Fatalf("write settings: %v", err)
				}
				if err := os.Symlink(outside, filepath.Join(src, ".scion", "templates", "sub", "link.md")); err != nil {
					t.Fatalf("symlink nested: %v", err)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			paths := makeLocalPaths(t)
			if err := os.WriteFile(filepath.Join(paths.Source, "hello.txt"), []byte("hi"), 0o644); err != nil {
				t.Fatalf("write hello: %v", err)
			}
			tc.setup(t, paths.Source)
			beforeSnap := snapshotTree(t, paths.Source)

			moved, err := (OSMover{}).Move(ctx, paths)
			if err == nil {
				t.Fatalf("expected symlink refusal error, got nil")
			}
			if !moved {
				t.Fatalf("expected moved=true after post-rename symlink refusal, got false")
			}
			if !strings.Contains(err.Error(), "symlink") {
				t.Fatalf("error %q does not mention symlink", err.Error())
			}

			// Rollback must restore the exact pre-migration tree cleanly.
			if rbErr := (OSMover{}).Rollback(ctx, paths); rbErr != nil {
				t.Fatalf("Rollback after symlink refusal: %v", rbErr)
			}
			assertTreeEqual(t, snapshotTree(t, paths.Source), beforeSnap)
		})
	}
}

func TestOSMover_LocalCrashRecoveryAndIdempotency(t *testing.T) {
	ctx := context.Background()

	setupFull := func(t *testing.T) (Paths, map[string]string) {
		t.Helper()
		paths := makeLocalPaths(t)
		files := map[string]string{
			"app.go":                            "package app\n",
			".scion/settings.yaml":              "schema_version: '1'\n",
			".scion/templates/default/a.md":     "template-a",
			".scion/agents/ag-1/home/state.txt": "state-1",
			".scion/agents/ag-2/home/state.txt": "state-2",
		}
		for rel, content := range files {
			full := filepath.Join(paths.Source, rel)
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
				t.Fatalf("mkdir %s: %v", rel, err)
			}
			if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
				t.Fatalf("write %s: %v", rel, err)
			}
		}
		snap := snapshotTree(t, paths.Source)
		if err := os.MkdirAll(paths.SharedDirsParent, 0o755); err != nil {
			t.Fatalf("mkdir shared-dirs parent: %v", err)
		}
		if err := os.Rename(paths.Source, paths.Dest); err != nil {
			t.Fatalf("simulate rename: %v", err)
		}
		return paths, snap
	}

	verifyCompleted := func(t *testing.T, paths Paths) {
		t.Helper()
		// dest/.scion/agents must be empty.
		entries, err := os.ReadDir(filepath.Join(paths.Dest, ".scion", "agents"))
		if err != nil {
			t.Fatalf("readdir dest/.scion/agents: %v", err)
		}
		if len(entries) != 0 {
			t.Fatalf("dest/.scion/agents not empty: %d entries", len(entries))
		}
		// source/.scion has full copy and both agents.
		for rel, want := range map[string]string{
			".scion/settings.yaml":              "schema_version: '1'\n",
			".scion/templates/default/a.md":     "template-a",
			".scion/agents/ag-1/home/state.txt": "state-1",
			".scion/agents/ag-2/home/state.txt": "state-2",
		} {
			data, err := os.ReadFile(filepath.Join(paths.Source, rel))
			if err != nil || string(data) != want {
				t.Fatalf("source/%s = (%q, %v), want %q", rel, string(data), err, want)
			}
		}
		// Only .scion exists in source.
		srcEntries, err := os.ReadDir(paths.Source)
		if err != nil {
			t.Fatalf("readdir source: %v", err)
		}
		names := make([]string, 0, len(srcEntries))
		for _, e := range srcEntries {
			names = append(names, e.Name())
		}
		sort.Strings(names)
		if len(names) != 1 || names[0] != ".scion" {
			t.Fatalf("source entries = %v, want [.scion]", names)
		}
	}

	crashPoints := []struct {
		name  string
		crash func(t *testing.T, paths Paths)
	}{
		{
			name:  "crash right after rename (source absent)",
			crash: func(t *testing.T, paths Paths) {},
		},
		{
			name: "crash after recreating source dir with finalize marker",
			crash: func(t *testing.T, paths Paths) {
				if err := ensureLocalSourceWithMarker(paths.Source); err != nil {
					t.Fatalf("ensureLocalSourceWithMarker: %v", err)
				}
			},
		},
		{
			name: "crash mid-copy of .scion (partial settings, no templates, no agents moved)",
			crash: func(t *testing.T, paths Paths) {
				if err := ensureLocalSourceWithMarker(paths.Source); err != nil {
					t.Fatalf("ensureLocalSourceWithMarker: %v", err)
				}
				if err := os.MkdirAll(filepath.Join(paths.Source, ".scion"), 0o755); err != nil {
					t.Fatalf("mkdir source/.scion: %v", err)
				}
				if err := os.WriteFile(filepath.Join(paths.Source, ".scion", "settings.yaml"), []byte("partial"), 0o644); err != nil {
					t.Fatalf("write partial settings: %v", err)
				}
			},
		},
		{
			name: "crash mid-move of agents children (ag-1 moved, ag-2 still in dest)",
			crash: func(t *testing.T, paths Paths) {
				if err := ensureLocalSourceWithMarker(paths.Source); err != nil {
					t.Fatalf("ensureLocalSourceWithMarker: %v", err)
				}
				if err := os.MkdirAll(filepath.Join(paths.Source, ".scion", "agents"), 0o755); err != nil {
					t.Fatalf("mkdir source/.scion/agents: %v", err)
				}
				if err := os.Rename(
					filepath.Join(paths.Dest, ".scion", "agents", "ag-1"),
					filepath.Join(paths.Source, ".scion", "agents", "ag-1"),
				); err != nil {
					t.Fatalf("move ag-1: %v", err)
				}
			},
		},
		{
			name: "crash right before removing finalize marker (all files copied and agents moved)",
			crash: func(t *testing.T, paths Paths) {
				moved, err := (OSMover{}).Move(ctx, paths)
				if err != nil || !moved {
					t.Fatalf("initial Move = (%v, %v)", moved, err)
				}
				if err := ensureLocalSourceWithMarker(paths.Source); err != nil {
					t.Fatalf("re-plant finalize marker: %v", err)
				}
			},
		},
	}

	for _, cp := range crashPoints {
		t.Run(cp.name+"/rerun-move", func(t *testing.T) {
			paths, _ := setupFull(t)
			cp.crash(t, paths)
			moved, err := (OSMover{}).Move(ctx, paths)
			if err != nil || !moved {
				t.Fatalf("re-run Move = (%v, %v), want (true, nil)", moved, err)
			}
			if _, statErr := os.Lstat(filepath.Join(paths.Source, localFinalizeMarker)); !os.IsNotExist(statErr) {
				t.Fatalf("finalize marker should be removed after Move completes, statErr=%v", statErr)
			}
			verifyCompleted(t, paths)
		})

		t.Run(cp.name+"/rollback", func(t *testing.T) {
			paths, beforeSnap := setupFull(t)
			cp.crash(t, paths)
			if err := (OSMover{}).Rollback(ctx, paths); err != nil {
				t.Fatalf("Rollback: %v", err)
			}
			assertTreeEqual(t, snapshotTree(t, paths.Source), beforeSnap)
		})
	}
}

func TestOSMover_LocalForeignDestConflict_EmptyOrMarkerOnlyProject(t *testing.T) {
	ctx := context.Background()
	outside := filepath.Join(t.TempDir(), "outside.txt")
	if err := os.WriteFile(outside, []byte("outside"), 0o644); err != nil {
		t.Fatalf("write outside: %v", err)
	}

	cases := []struct {
		name      string
		setupSrc  func(t *testing.T, src string)
		setupDest func(t *testing.T, dst string)
	}{
		{
			name:     "empty project + foreign dest without .scion",
			setupSrc: func(t *testing.T, src string) {},
			setupDest: func(t *testing.T, dst string) {
				if err := os.WriteFile(filepath.Join(dst, "foreign.txt"), []byte("foreign"), 0o644); err != nil {
					t.Fatalf("write foreign.txt: %v", err)
				}
			},
		},
		{
			name: "marker-only project + foreign dest without .scion",
			setupSrc: func(t *testing.T, src string) {
				if err := os.WriteFile(filepath.Join(src, ".scion"), []byte("project_id: fresh\n"), 0o644); err != nil {
					t.Fatalf("write src .scion: %v", err)
				}
			},
			setupDest: func(t *testing.T, dst string) {
				if err := os.WriteFile(filepath.Join(dst, "foreign.txt"), []byte("foreign"), 0o644); err != nil {
					t.Fatalf("write foreign.txt: %v", err)
				}
			},
		},
		{
			name: "marker-only project + foreign dest with .scion marker",
			setupSrc: func(t *testing.T, src string) {
				if err := os.WriteFile(filepath.Join(src, ".scion"), []byte("project_id: fresh\n"), 0o644); err != nil {
					t.Fatalf("write src .scion: %v", err)
				}
			},
			setupDest: func(t *testing.T, dst string) {
				if err := os.WriteFile(filepath.Join(dst, "foreign.txt"), []byte("foreign"), 0o644); err != nil {
					t.Fatalf("write foreign.txt: %v", err)
				}
				if err := os.WriteFile(filepath.Join(dst, ".scion"), []byte("project_id: foreign\n"), 0o644); err != nil {
					t.Fatalf("write dst .scion: %v", err)
				}
			},
		},
		{
			name: "dir-only project + foreign dest with symlink .scion",
			setupSrc: func(t *testing.T, src string) {
				if err := os.MkdirAll(filepath.Join(src, ".scion"), 0o755); err != nil {
					t.Fatalf("mkdir src .scion: %v", err)
				}
				if err := os.WriteFile(filepath.Join(src, ".scion", "settings.yaml"), []byte("src: true\n"), 0o644); err != nil {
					t.Fatalf("write src settings: %v", err)
				}
			},
			setupDest: func(t *testing.T, dst string) {
				if err := os.WriteFile(filepath.Join(dst, "foreign.txt"), []byte("foreign"), 0o644); err != nil {
					t.Fatalf("write foreign.txt: %v", err)
				}
				if err := os.Symlink(outside, filepath.Join(dst, ".scion")); err != nil {
					t.Fatalf("symlink dst .scion: %v", err)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			paths := makeLocalPaths(t)
			if err := os.MkdirAll(paths.Dest, 0o755); err != nil {
				t.Fatalf("mkdir foreign dest: %v", err)
			}
			tc.setupSrc(t, paths.Source)
			tc.setupDest(t, paths.Dest)

			srcBefore := snapshotTree(t, paths.Source)
			dstBefore := snapshotTree(t, paths.Dest)

			moved, err := (OSMover{}).Move(ctx, paths)
			if err == nil {
				t.Fatalf("expected pre-rename conflict error, got nil (moved=%v)", moved)
			}
			if moved {
				t.Fatalf("expected moved=false on pre-rename destination conflict, got true (err=%v)", err)
			}
			if !strings.Contains(err.Error(), "destination already exists") {
				t.Fatalf("error = %q, want destination already exists", err.Error())
			}
			assertTreeEqual(t, snapshotTree(t, paths.Source), srcBefore)
			assertTreeEqual(t, snapshotTree(t, paths.Dest), dstBefore)
		})
	}
}

func TestOSMover_LocalCrashRecovery_ReadOnlyFilesNonRoot(t *testing.T) {
	ctx := context.Background()

	t.Run("read-only files inside .scion dir (0400 and 0444)", func(t *testing.T) {
		paths := makeLocalPaths(t)
		if err := os.MkdirAll(filepath.Join(paths.Source, ".scion", "creds"), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		keyPath := filepath.Join(paths.Source, ".scion", "creds", "secret.key")
		cfgPath := filepath.Join(paths.Source, ".scion", "readonly.yaml")
		if err := os.WriteFile(keyPath, []byte("private-key-material"), 0o400); err != nil {
			t.Fatalf("write key: %v", err)
		}
		if err := os.WriteFile(cfgPath, []byte("ro: true\n"), 0o444); err != nil {
			t.Fatalf("write cfg: %v", err)
		}

		// Complete first Move, then simulate a crash right before marker removal
		// so re-run must overwrite the already-copied 0400 and 0444 files.
		moved, err := (OSMover{}).Move(ctx, paths)
		if err != nil || !moved {
			t.Fatalf("first Move = (%v, %v), want (true, nil)", moved, err)
		}
		if err := ensureLocalSourceWithMarker(paths.Source); err != nil {
			t.Fatalf("plant marker: %v", err)
		}

		moved2, err := (OSMover{}).Move(ctx, paths)
		if err != nil || !moved2 {
			t.Fatalf("re-run Move with read-only files = (%v, %v), want (true, nil)", moved2, err)
		}

		for rel, want := range map[string]struct {
			body string
			perm os.FileMode
		}{
			".scion/creds/secret.key": {"private-key-material", 0o400},
			".scion/readonly.yaml":    {"ro: true\n", 0o444},
		} {
			p := filepath.Join(paths.Source, rel)
			info, err := os.Lstat(p)
			if err != nil {
				t.Fatalf("lstat %s: %v", rel, err)
			}
			if info.Mode().Perm() != want.perm {
				t.Fatalf("%s perm = %o, want %o", rel, info.Mode().Perm(), want.perm)
			}
			data, err := os.ReadFile(p)
			if err != nil || string(data) != want.body {
				t.Fatalf("%s content = (%q, %v), want %q", rel, string(data), err, want.body)
			}
		}
	})

	t.Run("read-only .scion marker file (0444)", func(t *testing.T) {
		paths := makeLocalPaths(t)
		if err := os.WriteFile(filepath.Join(paths.Source, ".scion"), []byte("project_id: ro\n"), 0o444); err != nil {
			t.Fatalf("write marker: %v", err)
		}
		moved, err := (OSMover{}).Move(ctx, paths)
		if err != nil || !moved {
			t.Fatalf("first Move = (%v, %v)", moved, err)
		}
		// Make copied target marker 0444 and plant finalize marker to simulate re-run over read-only dst.
		if err := os.Chmod(filepath.Join(paths.Source, ".scion"), 0o444); err != nil {
			t.Fatalf("chmod target marker: %v", err)
		}
		if err := ensureLocalSourceWithMarker(paths.Source); err != nil {
			t.Fatalf("plant marker: %v", err)
		}
		moved2, err := (OSMover{}).Move(ctx, paths)
		if err != nil || !moved2 {
			t.Fatalf("re-run Move over 0444 marker = (%v, %v), want (true, nil)", moved2, err)
		}
		data, err := os.ReadFile(filepath.Join(paths.Source, ".scion"))
		if err != nil || string(data) != "project_id: ro\n" {
			t.Fatalf("marker content = (%q, %v)", string(data), err)
		}
	})
}

func TestOSMover_LocalRollback_RefusesUnexpectedFileInSource(t *testing.T) {
	ctx := context.Background()
	paths := makeLocalPaths(t)
	if err := os.MkdirAll(filepath.Join(paths.Source, ".scion", "agents", "ag-1"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(paths.Source, "hello.txt"), []byte("hi"), 0o644); err != nil {
		t.Fatalf("write hello: %v", err)
	}
	if err := os.WriteFile(filepath.Join(paths.Source, ".scion", "settings.yaml"), []byte("ok: true\n"), 0o644); err != nil {
		t.Fatalf("write settings: %v", err)
	}
	if err := os.WriteFile(filepath.Join(paths.Source, ".scion", "agents", "ag-1", "tok"), []byte("tok"), 0o644); err != nil {
		t.Fatalf("write tok: %v", err)
	}
	if _, err := (OSMover{}).Move(ctx, paths); err != nil {
		t.Fatalf("Move: %v", err)
	}
	// Plant an unexpected file in recreated paths.Source.
	if err := os.WriteFile(filepath.Join(paths.Source, "stray.txt"), []byte("keep-me"), 0o644); err != nil {
		t.Fatalf("write stray: %v", err)
	}
	srcBefore := snapshotTree(t, paths.Source)
	dstBefore := snapshotTree(t, paths.Dest)

	if err := (OSMover{}).Rollback(ctx, paths); err == nil {
		t.Fatalf("expected Rollback to refuse non-empty source with unexpected file")
	}
	// Refusal must not have partially mutated source/.scion or moved agents/* back.
	assertTreeEqual(t, snapshotTree(t, paths.Source), srcBefore)
	assertTreeEqual(t, snapshotTree(t, paths.Dest), dstBefore)
}

func TestOSMover_LocalRollback_RefusesSymlinkSourceScion(t *testing.T) {
	ctx := context.Background()
	paths := makeLocalPaths(t)
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "keep.txt")
	if err := os.WriteFile(outsideFile, []byte("untouched"), 0o644); err != nil {
		t.Fatalf("write outside: %v", err)
	}
	if err := os.WriteFile(filepath.Join(paths.Source, ".scion"), []byte("id: 1\n"), 0o644); err != nil {
		t.Fatalf("write .scion: %v", err)
	}
	if _, err := (OSMover{}).Move(ctx, paths); err != nil {
		t.Fatalf("Move: %v", err)
	}
	// Replace copied source/.scion with a symlink to outsideDir.
	if err := os.Remove(filepath.Join(paths.Source, ".scion")); err != nil {
		t.Fatalf("remove source/.scion: %v", err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(paths.Source, ".scion")); err != nil {
		t.Fatalf("symlink source/.scion: %v", err)
	}
	err := (OSMover{}).Rollback(ctx, paths)
	if err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("Rollback with symlink source/.scion = %v, want symlink refusal", err)
	}
	if data, rErr := os.ReadFile(outsideFile); rErr != nil || string(data) != "untouched" {
		t.Fatalf("outside target was modified: (%q, %v)", string(data), rErr)
	}
}

func TestOSMover_LocalHardKillOrphanCopyTempFiles_RecoveryAndRollback(t *testing.T) {
	ctx := context.Background()

	setupInterrupted := func(t *testing.T) (Paths, map[string]string) {
		t.Helper()
		paths := makeLocalPaths(t)
		files := map[string]string{
			"app.go":                          "package app\n",
			"user-note.scion-copy.tmp":        "keep-top-level-user-file\n",
			"docs/nested-note.scion-copy.tmp": "keep-nested-user-file\n",
			".scion/settings.yaml":            "schema_version: '1'\n",
			".scion/agents/ag-1/token.txt":    "tok-1",
		}
		for rel, content := range files {
			full := filepath.Join(paths.Source, rel)
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
				t.Fatalf("mkdir %s: %v", rel, err)
			}
			if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
				t.Fatalf("write %s: %v", rel, err)
			}
		}
		beforeSnap := snapshotTree(t, paths.Source)
		if err := os.MkdirAll(paths.SharedDirsParent, 0o755); err != nil {
			t.Fatalf("mkdir shared-dirs parent: %v", err)
		}
		if err := os.Rename(paths.Source, paths.Dest); err != nil {
			t.Fatalf("rename: %v", err)
		}
		// Simulate hard kill leaving finalize marker + orphan temp files in both
		// paths.Source and paths.Source/.scion/.
		if err := ensureLocalSourceWithMarker(paths.Source); err != nil {
			t.Fatalf("ensureLocalSourceWithMarker: %v", err)
		}
		if err := os.WriteFile(filepath.Join(paths.Source, ".scion"+copyTempSuffix), []byte("orphan-marker"), 0o400); err != nil {
			t.Fatalf("write orphan marker temp: %v", err)
		}
		if err := os.MkdirAll(filepath.Join(paths.Source, ".scion"), 0o755); err != nil {
			t.Fatalf("mkdir source/.scion: %v", err)
		}
		if err := os.WriteFile(filepath.Join(paths.Source, ".scion", "settings.yaml"+copyTempSuffix), []byte("orphan-settings"), 0o400); err != nil {
			t.Fatalf("write orphan settings temp: %v", err)
		}
		if err := os.WriteFile(filepath.Join(paths.Source, ".scion", "stale"+copyTempSuffix), []byte("orphan-stale"), 0o400); err != nil {
			t.Fatalf("write orphan stale temp: %v", err)
		}
		return paths, beforeSnap
	}

	t.Run("move re-run succeeds with zero stray files", func(t *testing.T) {
		paths, _ := setupInterrupted(t)
		moved, err := (OSMover{}).Move(ctx, paths)
		if err != nil || !moved {
			t.Fatalf("Move re-run = (%v, %v), want (true, nil)", moved, err)
		}
		// Verify zero stray temp or marker files in paths.Source or paths.Source/.scion.
		srcSnap := snapshotTree(t, paths.Source)
		for rel := range srcSnap {
			if strings.HasSuffix(rel, copyTempSuffix) || rel == localFinalizeMarker {
				t.Fatalf("stray file %q remained in source after Move re-run", rel)
			}
		}
		if data, err := os.ReadFile(filepath.Join(paths.Source, ".scion", "settings.yaml")); err != nil || string(data) != "schema_version: '1'\n" {
			t.Fatalf("settings.yaml = (%q, %v)", string(data), err)
		}
		if data, err := os.ReadFile(filepath.Join(paths.Source, ".scion", "agents", "ag-1", "token.txt")); err != nil || string(data) != "tok-1" {
			t.Fatalf("ag-1/token.txt = (%q, %v)", string(data), err)
		}
		// User files in paths.Dest whose names end in .scion-copy.tmp must survive byte-identical.
		for rel, want := range map[string]string{
			"user-note.scion-copy.tmp":        "keep-top-level-user-file\n",
			"docs/nested-note.scion-copy.tmp": "keep-nested-user-file\n",
		} {
			data, err := os.ReadFile(filepath.Join(paths.Dest, rel))
			if err != nil || string(data) != want {
				t.Fatalf("dest/%s = (%q, %v), want %q", rel, string(data), err, want)
			}
		}
	})

	t.Run("rollback succeeds with exact pre-migration tree and zero stray files", func(t *testing.T) {
		paths, beforeSnap := setupInterrupted(t)
		if err := (OSMover{}).Rollback(ctx, paths); err != nil {
			t.Fatalf("Rollback with orphan temp files: %v", err)
		}
		assertTreeEqual(t, snapshotTree(t, paths.Source), beforeSnap)
	})
}

func TestOSMover_LocalRollback_FailsClosedOnLstatAgentsError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("cannot test EACCES on 0000 directory as root")
	}
	ctx := context.Background()
	paths := makeLocalPaths(t)
	if err := os.MkdirAll(filepath.Join(paths.Source, ".scion", "agents", "ag-1"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(paths.Source, ".scion", "settings.yaml"), []byte("ok: true\n"), 0o644); err != nil {
		t.Fatalf("write settings: %v", err)
	}
	if err := os.WriteFile(filepath.Join(paths.Source, ".scion", "agents", "ag-1", "tok"), []byte("secret-tok"), 0o644); err != nil {
		t.Fatalf("write tok: %v", err)
	}
	if _, err := (OSMover{}).Move(ctx, paths); err != nil {
		t.Fatalf("Move: %v", err)
	}

	sourceScion := filepath.Join(paths.Source, ".scion")
	if err := os.Chmod(sourceScion, 0o000); err != nil {
		t.Fatalf("chmod 0000 source/.scion: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(sourceScion, 0o755) })

	err := (OSMover{}).Rollback(ctx, paths)
	if err == nil {
		t.Fatalf("expected Rollback to fail closed when Lstat(source/.scion/agents) returns EACCES")
	}
	if !strings.Contains(err.Error(), "lstat") || !strings.Contains(err.Error(), "agents") {
		t.Fatalf("Rollback error = %q, want explicit lstat of source/.scion/agents guard error", err.Error())
	}

	// Restore permissions and confirm source/.scion/agents/ag-1/tok was NOT deleted.
	if chErr := os.Chmod(sourceScion, 0o755); chErr != nil {
		t.Fatalf("restore chmod: %v", chErr)
	}
	if data, rErr := os.ReadFile(filepath.Join(sourceScion, "agents", "ag-1", "tok")); rErr != nil || string(data) != "secret-tok" {
		t.Fatalf("agents/ag-1/tok lost after failed Rollback: (%q, %v)", string(data), rErr)
	}
	// Once permissions are restored, Rollback completes cleanly.
	if rbErr := (OSMover{}).Rollback(ctx, paths); rbErr != nil {
		t.Fatalf("Rollback after restoring perms: %v", rbErr)
	}
	if data, rErr := os.ReadFile(filepath.Join(paths.Source, ".scion", "agents", "ag-1", "tok")); rErr != nil || string(data) != "secret-tok" {
		t.Fatalf("agents/ag-1/tok after clean Rollback: (%q, %v)", string(data), rErr)
	}
}

func TestOSMover_SharedBackend_DoesNotCopyDotScion(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	src := filepath.Join(tmp, "projects", "p1", "workspace")
	sdParent := filepath.Join(tmp, "projects", "p1", "shared-dirs")
	dst := filepath.Join(sdParent, "orig-workspace")
	if err := os.MkdirAll(filepath.Join(src, ".scion"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(src, ".scion", "committed.yaml"), []byte("committed"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	paths := Paths{
		Source:           src,
		Dest:             dst,
		SharedDirsParent: sdParent,
		LocalBackend:     false,
		OwnerGID:         -1,
	}
	moved, err := (OSMover{}).Move(ctx, paths)
	if err != nil || !moved {
		t.Fatalf("Move = (%v, %v), want (true, nil)", moved, err)
	}
	if _, err := os.Lstat(src); !os.IsNotExist(err) {
		t.Fatalf("shared backend must not recreate source dir, err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(dst, ".scion", "committed.yaml")); err != nil {
		t.Fatalf("committed .scion should remain in dest: %v", err)
	}
}
