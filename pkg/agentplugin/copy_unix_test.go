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

package agentplugin

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

func TestCopyTreeSymlinkEscape(t *testing.T) {
	base := t.TempDir()
	src := filepath.Join(base, "tpl", "plugins", "p")
	writeFiles(t, src, map[string]string{
		"plugin.json":          minimalManifest,
		"skills/x/SKILL.md":    "skill",
		"bin/tool*":            "#!/bin/sh\n",
		"deep/a/b/c/file.txt":  "deep",
		"../../../outside/sec": "SECRET-OUTSIDE",
	})
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.Symlink("/etc/passwd", filepath.Join(src, "skills/x/link")))
	must(os.Symlink("../../../outside", filepath.Join(src, "binlink")))
	must(os.Symlink("does-not-exist", filepath.Join(src, "dangling")))
	must(syscall.Mkfifo(filepath.Join(src, "fifo"), 0o644))

	dstDir := t.TempDir()
	rep, err := CopyTree(openRoot(t, src), ".", openRoot(t, dstDir), "out", DefaultLimits)
	if err != nil {
		t.Fatal(err)
	}
	wantSkipped := []string{"binlink", "dangling", "fifo", "skills/x/link"}
	got := slices.Clone(rep.Skipped)
	slices.Sort(got)
	if !slices.Equal(got, wantSkipped) {
		t.Fatalf("skipped = %v, want %v", got, wantSkipped)
	}
	if rep.Files != 4 {
		t.Errorf("files = %d, want 4", rep.Files)
	}
	out := filepath.Join(dstDir, "out")
	for _, s := range wantSkipped {
		if _, err := os.Lstat(filepath.Join(out, s)); !os.IsNotExist(err) {
			t.Errorf("%s present in destination (err %v)", s, err)
		}
	}
	_ = filepath.Walk(out, func(p string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			t.Errorf("symlink copied: %s", p)
		}
		if fi.Mode().IsRegular() {
			b, _ := os.ReadFile(p)
			if strings.Contains(string(b), "SECRET-OUTSIDE") || strings.Contains(string(b), "root:") {
				t.Errorf("target content leaked into %s", p)
			}
		}
		return nil
	})
	if b, _ := os.ReadFile(filepath.Join(out, "deep/a/b/c/file.txt")); string(b) != "deep" {
		t.Errorf("deep file = %q", b)
	}
}
