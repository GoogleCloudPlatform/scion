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

package agentplugin

import (
	"errors"
	"fmt"
	"io"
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

func TestCopyTreeModes(t *testing.T) {
	src := t.TempDir()
	writeFiles(t, src, map[string]string{"bin/exec*": "x", "plain": "y", "setuid": "z", "d/f": "w"})
	if err := os.Chmod(filepath.Join(src, "setuid"), 0o4755|os.ModeSetuid); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(src, "d"), 0o700); err != nil {
		t.Fatal(err)
	}
	dst := t.TempDir()
	if _, err := CopyTree(openRoot(t, src), ".", openRoot(t, dst), "o", DefaultLimits); err != nil {
		t.Fatal(err)
	}
	check := func(rel string, want os.FileMode) {
		t.Helper()
		fi, err := os.Lstat(filepath.Join(dst, "o", rel))
		if err != nil {
			t.Fatal(err)
		}
		got := fi.Mode() & (os.ModePerm | os.ModeSetuid | os.ModeSetgid | os.ModeSticky)
		if got != want {
			t.Errorf("%s mode = %v, want %v", rel, got, want)
		}
	}
	check("bin/exec", 0o755)
	check("plain", 0o644)
	check("setuid", 0o755)
	check("d", 0o755)
	check(".", 0o755)
}

func TestCopyTreeLimits(t *testing.T) {
	src := t.TempDir()
	writeFiles(t, src, map[string]string{"a": "12345", "b": "12345", "c/d/e": "1"})
	cases := map[string]Limits{
		"files": {MaxFiles: 2, MaxBytes: 1 << 20, MaxDepth: 10},
		"bytes": {MaxFiles: 100, MaxBytes: 7, MaxDepth: 10},
		"depth": {MaxFiles: 100, MaxBytes: 1 << 20, MaxDepth: 1},
	}
	for name, lim := range cases {
		t.Run(name, func(t *testing.T) {
			dst := t.TempDir()
			_, err := CopyTree(openRoot(t, src), ".", openRoot(t, dst), "o", lim)
			if !IsLimitError(err) {
				t.Fatalf("err = %v, want limit error", err)
			}
			if _, err := os.Lstat(filepath.Join(dst, "o")); !os.IsNotExist(err) {
				t.Fatalf("destination not cleaned up: %v", err)
			}
		})
	}
	if got := (&LimitError{Limit: formatBytes(100 << 20)}).Error(); got != "bundle exceeds 100 MiB" {
		t.Errorf("message = %q", got)
	}
}

func TestCopyTreeDestinationExists(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	writeFiles(t, src, map[string]string{"a": "1"})
	writeFiles(t, dst, map[string]string{"o/keep": "k"})
	if _, err := CopyTree(openRoot(t, src), ".", openRoot(t, dst), "o", DefaultLimits); err == nil {
		t.Fatal("want error")
	}
	if b, _ := os.ReadFile(filepath.Join(dst, "o/keep")); string(b) != "k" {
		t.Fatal("existing destination modified")
	}
}

func TestCopyTreeSourceSymlinkRoot(t *testing.T) {
	base := t.TempDir()
	writeFiles(t, base, map[string]string{"real/a": "1"})
	if err := os.Symlink("real", filepath.Join(base, "link")); err != nil {
		t.Fatal(err)
	}
	if _, err := CopyTree(openRoot(t, base), "link", openRoot(t, t.TempDir()), "o", DefaultLimits); err == nil {
		t.Fatal("want error for symlinked source")
	}
}

func TestCopyTreeMaxFilesBoundaries(t *testing.T) {
	t.Run("empty", func(t *testing.T) {
		src, dst := t.TempDir(), t.TempDir()
		rep, err := CopyTree(openRoot(t, src), ".", openRoot(t, dst), "o", Limits{MaxFiles: 1})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if rep.Files != 0 {
			t.Errorf("files = %d, want 0", rep.Files)
		}
		entries, err := os.ReadDir(filepath.Join(dst, "o"))
		if err != nil {
			t.Fatalf("ReadDir dst: %v", err)
		}
		if len(entries) != 0 {
			t.Errorf("dst entries = %d, want 0", len(entries))
		}
	})

	t.Run("exact_max_files", func(t *testing.T) {
		src, dst := t.TempDir(), t.TempDir()
		files := make(map[string]string, 5)
		for i := range 5 {
			files[fmt.Sprintf("f%02d.txt", i)] = "x"
		}
		writeFiles(t, src, files)
		rep, err := CopyTree(openRoot(t, src), ".", openRoot(t, dst), "o", Limits{MaxFiles: 5})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if rep.Files != 5 {
			t.Errorf("files = %d, want 5", rep.Files)
		}
	})

	t.Run("max_files_plus_one", func(t *testing.T) {
		src, dst := t.TempDir(), t.TempDir()
		files := make(map[string]string, 6)
		for i := range 6 {
			files[fmt.Sprintf("f%02d.txt", i)] = "x"
		}
		writeFiles(t, src, files)
		_, err := CopyTree(openRoot(t, src), ".", openRoot(t, dst), "o", Limits{MaxFiles: 5})
		if !IsLimitError(err) {
			t.Fatalf("err = %v, want *LimitError", err)
		}
		if got := err.Error(); got != "bundle exceeds 5 files" {
			t.Errorf("err = %q, want %q", got, "bundle exceeds 5 files")
		}
		if _, statErr := os.Lstat(filepath.Join(dst, "o")); !os.IsNotExist(statErr) {
			t.Fatalf("destination not cleaned up: %v", statErr)
		}
	})

	t.Run("nested_exact_max_files", func(t *testing.T) {
		src, dst := t.TempDir(), t.TempDir()
		// 6 entries total: a (file), d1 (dir), d1/b (file), d1/empty (dir), d2 (dir), d2/c (file)
		writeFiles(t, src, map[string]string{
			"a":    "1",
			"d1/b": "2",
			"d2/c": "3",
		})
		if err := os.Mkdir(filepath.Join(src, "d1", "empty"), 0o755); err != nil {
			t.Fatal(err)
		}
		rep, err := CopyTree(openRoot(t, src), ".", openRoot(t, dst), "o", Limits{MaxFiles: 6})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if rep.Files != 3 {
			t.Errorf("files = %d, want 3", rep.Files)
		}
	})

	t.Run("nested_max_files_plus_one", func(t *testing.T) {
		src, dst := t.TempDir(), t.TempDir()
		// 7 entries total: a, d1, d1/b, d1/empty, d1/empty/extra, d2, d2/c
		writeFiles(t, src, map[string]string{
			"a":              "1",
			"d1/b":           "2",
			"d1/empty/extra": "4",
			"d2/c":           "3",
		})
		_, err := CopyTree(openRoot(t, src), ".", openRoot(t, dst), "o", Limits{MaxFiles: 6})
		if !IsLimitError(err) {
			t.Fatalf("err = %v, want *LimitError", err)
		}
		if _, statErr := os.Lstat(filepath.Join(dst, "o")); !os.IsNotExist(statErr) {
			t.Fatalf("destination not cleaned up: %v", statErr)
		}
	})

	t.Run("nested_empty_dir_at_zero_remaining", func(t *testing.T) {
		src, dst := t.TempDir(), t.TempDir()
		// 2 entries total: a (file), z_empty (dir). Remaining budget is 0 when entering z_empty.
		writeFiles(t, src, map[string]string{"a": "1"})
		if err := os.Mkdir(filepath.Join(src, "z_empty"), 0o755); err != nil {
			t.Fatal(err)
		}
		rep, err := CopyTree(openRoot(t, src), ".", openRoot(t, dst), "o", Limits{MaxFiles: 2})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if rep.Files != 1 {
			t.Errorf("files = %d, want 1", rep.Files)
		}
	})

	t.Run("nested_nonempty_dir_at_zero_remaining", func(t *testing.T) {
		src, dst := t.TempDir(), t.TempDir()
		writeFiles(t, src, map[string]string{"a": "1", "z_dir/x": "2"})
		_, err := CopyTree(openRoot(t, src), ".", openRoot(t, dst), "o", Limits{MaxFiles: 2})
		if !IsLimitError(err) {
			t.Fatalf("err = %v, want *LimitError", err)
		}
	})

	t.Run("skipped_sorted_order", func(t *testing.T) {
		src, dst := t.TempDir(), t.TempDir()
		writeFiles(t, src, map[string]string{"ok": "1"})
		for _, name := range []string{"z_link", "a_link", "m_link"} {
			if err := os.Symlink("nowhere", filepath.Join(src, name)); err != nil {
				t.Fatal(err)
			}
		}
		rep, err := CopyTree(openRoot(t, src), ".", openRoot(t, dst), "o", Limits{MaxFiles: 10})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := []string{"a_link", "m_link", "z_link"}
		if !slices.Equal(rep.Skipped, want) {
			t.Errorf("Skipped = %v, want sorted %v", rep.Skipped, want)
		}
	})
}

type countingDirReader struct {
	inner      dirReader
	rel        string
	onCall     func(rel string, n int, returned int)
	failOnCall int
	failErr    error
	calls      int
}

func (r *countingDirReader) ReadDir(n int) ([]os.DirEntry, error) {
	r.calls++
	if r.failOnCall > 0 && r.calls == r.failOnCall {
		if r.onCall != nil {
			r.onCall(r.rel, n, 0)
		}
		return nil, r.failErr
	}
	entries, err := r.inner.ReadDir(n)
	if r.onCall != nil {
		r.onCall(r.rel, n, len(entries))
	}
	return entries, err
}

func (r *countingDirReader) Close() error {
	return r.inner.Close()
}

type eofWithEntriesDirReader struct {
	entries []os.DirEntry
	done    bool
}

func (r *eofWithEntriesDirReader) ReadDir(n int) ([]os.DirEntry, error) {
	if r.done {
		return nil, io.EOF
	}
	r.done = true
	if n > 0 && n < len(r.entries) {
		return r.entries[:n], io.EOF
	}
	return r.entries, io.EOF
}

func (r *eofWithEntriesDirReader) Close() error { return nil }

func makeManyFiles(t *testing.T, dir string, count int) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := range count {
		p := filepath.Join(dir, fmt.Sprintf("file-%04d.txt", i))
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestCopyTreeBatchedReadDirBounds(t *testing.T) {
	t.Run("single_dir_exceeds_max_files_small_limit", func(t *testing.T) {
		src, dst := t.TempDir(), t.TempDir()
		const totalFiles = 500
		const maxFiles = 10
		const batchSize = 64
		makeManyFiles(t, src, totalFiles)

		srcRoot, dstRoot := openRoot(t, src), openRoot(t, dst)
		var callArgs []int
		totalListed := 0
		var rep CopyReport
		c := &treeCopier{
			src:       srcRoot,
			dst:       dstRoot,
			lim:       Limits{MaxFiles: maxFiles},
			rep:       &rep,
			batchSize: batchSize,
			openDir: func(rel string) (dirReader, error) {
				f, err := srcRoot.Open(rel)
				if err != nil {
					return nil, err
				}
				return &countingDirReader{
					inner: f,
					rel:   rel,
					onCall: func(_ string, n int, returned int) {
						callArgs = append(callArgs, n)
						totalListed += returned
					},
				}, nil
			},
		}

		_, err := copyTreeWithCopier(c, ".", "o")
		if !IsLimitError(err) {
			t.Fatalf("err = %v, want *LimitError", err)
		}
		if got := err.Error(); got != fmt.Sprintf("bundle exceeds %d files", maxFiles) {
			t.Errorf("err = %q, want %q", got, fmt.Sprintf("bundle exceeds %d files", maxFiles))
		}
		if _, statErr := os.Lstat(filepath.Join(dst, "o")); !os.IsNotExist(statErr) {
			t.Fatalf("destination not cleaned up: %v", statErr)
		}
		if len(callArgs) == 0 {
			t.Fatal("expected at least one ReadDir call")
		}
		for i, n := range callArgs {
			if n <= 0 || n > batchSize {
				t.Errorf("ReadDir call %d requested n=%d, want 1..%d", i, n, batchSize)
			}
		}
		if totalListed > maxFiles+batchSize {
			t.Errorf("listed %d entries (of %d), want at most %d (maxFiles+batchSize)", totalListed, totalFiles, maxFiles+batchSize)
		}
		if totalListed > maxFiles+1 {
			t.Errorf("listed %d entries, want at most %d (maxFiles+1)", totalListed, maxFiles+1)
		}
	})

	t.Run("single_dir_exceeds_max_files_multi_batch", func(t *testing.T) {
		src, dst := t.TempDir(), t.TempDir()
		const totalFiles = 500
		const maxFiles = 150
		const batchSize = 64
		makeManyFiles(t, src, totalFiles)

		srcRoot, dstRoot := openRoot(t, src), openRoot(t, dst)
		var callArgs []int
		totalListed := 0
		var rep CopyReport
		c := &treeCopier{
			src:       srcRoot,
			dst:       dstRoot,
			lim:       Limits{MaxFiles: maxFiles},
			rep:       &rep,
			batchSize: batchSize,
			openDir: func(rel string) (dirReader, error) {
				f, err := srcRoot.Open(rel)
				if err != nil {
					return nil, err
				}
				return &countingDirReader{
					inner: f,
					rel:   rel,
					onCall: func(_ string, n int, returned int) {
						callArgs = append(callArgs, n)
						totalListed += returned
					},
				}, nil
			},
		}

		_, err := copyTreeWithCopier(c, ".", "o")
		if !IsLimitError(err) {
			t.Fatalf("err = %v, want *LimitError", err)
		}
		if len(callArgs) < 3 {
			t.Errorf("ReadDir calls = %v, want at least 3 batches", callArgs)
		}
		for i, n := range callArgs {
			if n <= 0 || n > batchSize {
				t.Errorf("ReadDir call %d requested n=%d, want 1..%d", i, n, batchSize)
			}
		}
		if totalListed > maxFiles+1 {
			t.Errorf("listed %d entries (of %d), want at most %d", totalListed, totalFiles, maxFiles+1)
		}
	})

	t.Run("nested_dir_respects_remaining_budget", func(t *testing.T) {
		src, dst := t.TempDir(), t.TempDir()
		// Parent has 5 files ("a".."e") and 1 subdir ("sub") = 6 entries.
		// Sorted order processes a..e (5 entries) then sub (6th entry), leaving
		// remaining budget = 10 - 6 = 4 when listing sub.
		writeFiles(t, src, map[string]string{
			"a": "1", "b": "2", "c": "3", "d": "4", "e": "5",
		})
		makeManyFiles(t, filepath.Join(src, "sub"), 500)

		srcRoot, dstRoot := openRoot(t, src), openRoot(t, dst)
		subListed := 0
		var rep CopyReport
		c := &treeCopier{
			src:       srcRoot,
			dst:       dstRoot,
			lim:       Limits{MaxFiles: 10},
			rep:       &rep,
			batchSize: 64,
			openDir: func(rel string) (dirReader, error) {
				f, err := srcRoot.Open(rel)
				if err != nil {
					return nil, err
				}
				return &countingDirReader{
					inner: f,
					rel:   rel,
					onCall: func(rel string, n int, returned int) {
						if n <= 0 || n > 64 {
							t.Errorf("dir %q ReadDir requested n=%d, want 1..64", rel, n)
						}
						if filepath.Clean(rel) == "sub" {
							subListed += returned
						}
					},
				}, nil
			},
		}

		_, err := copyTreeWithCopier(c, ".", "o")
		if !IsLimitError(err) {
			t.Fatalf("err = %v, want *LimitError", err)
		}
		// Remaining budget on entering sub is 10 - 6 = 4, so at most 5 entries listed.
		if subListed > 5 {
			t.Errorf("sub listed %d entries, want at most 5 (remaining budget 4 + 1)", subListed)
		}
	})

	t.Run("unlimited_max_files_reads_in_batches", func(t *testing.T) {
		src, dst := t.TempDir(), t.TempDir()
		const totalFiles = 150
		const batchSize = 64
		makeManyFiles(t, src, totalFiles)

		srcRoot, dstRoot := openRoot(t, src), openRoot(t, dst)
		var callArgs []int
		var rep CopyReport
		c := &treeCopier{
			src:       srcRoot,
			dst:       dstRoot,
			lim:       Limits{MaxFiles: 0},
			rep:       &rep,
			batchSize: batchSize,
			openDir: func(rel string) (dirReader, error) {
				f, err := srcRoot.Open(rel)
				if err != nil {
					return nil, err
				}
				return &countingDirReader{
					inner: f,
					rel:   rel,
					onCall: func(_ string, n int, _ int) {
						callArgs = append(callArgs, n)
					},
				}, nil
			},
		}

		got, err := copyTreeWithCopier(c, ".", "o")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got.Files != totalFiles {
			t.Errorf("files = %d, want %d", got.Files, totalFiles)
		}
		if len(callArgs) < 3 {
			t.Errorf("ReadDir calls = %v, want at least 3 batches", callArgs)
		}
		for i, n := range callArgs {
			if n <= 0 || n > batchSize {
				t.Errorf("ReadDir call %d requested n=%d, want 1..%d", i, n, batchSize)
			}
		}
	})

	t.Run("readdir_error_propagates_and_cleans_up", func(t *testing.T) {
		src, dst := t.TempDir(), t.TempDir()
		makeManyFiles(t, src, 100)
		errBoom := errors.New("synthetic readdir failure")

		srcRoot, dstRoot := openRoot(t, src), openRoot(t, dst)
		var rep CopyReport
		c := &treeCopier{
			src:       srcRoot,
			dst:       dstRoot,
			lim:       Limits{MaxFiles: 200},
			rep:       &rep,
			batchSize: 32,
			openDir: func(rel string) (dirReader, error) {
				f, err := srcRoot.Open(rel)
				if err != nil {
					return nil, err
				}
				return &countingDirReader{
					inner:      f,
					rel:        rel,
					failOnCall: 2,
					failErr:    errBoom,
				}, nil
			},
		}

		_, err := copyTreeWithCopier(c, ".", "o")
		if !errors.Is(err, errBoom) {
			t.Fatalf("err = %v, want %v", err, errBoom)
		}
		if IsLimitError(err) {
			t.Errorf("expected non-limit error, got %v", err)
		}
		if _, statErr := os.Lstat(filepath.Join(dst, "o")); !os.IsNotExist(statErr) {
			t.Fatalf("destination not cleaned up: %v", statErr)
		}
	})

	t.Run("eof_with_overflow_batch", func(t *testing.T) {
		src, dst := t.TempDir(), t.TempDir()
		makeManyFiles(t, src, 6)
		allEntries, err := os.ReadDir(src)
		if err != nil {
			t.Fatal(err)
		}

		srcRoot, dstRoot := openRoot(t, src), openRoot(t, dst)
		var rep CopyReport
		c := &treeCopier{
			src:       srcRoot,
			dst:       dstRoot,
			lim:       Limits{MaxFiles: 5},
			rep:       &rep,
			batchSize: 64,
			openDir: func(_ string) (dirReader, error) {
				return &eofWithEntriesDirReader{entries: allEntries}, nil
			},
		}

		got, err := copyTreeWithCopier(c, ".", "o")
		if !IsLimitError(err) {
			t.Fatalf("err = %v, want *LimitError", err)
		}
		if got.Files != 0 {
			t.Errorf("copied %d files before failing, want 0 (limit should trigger while listing)", got.Files)
		}
		if _, statErr := os.Lstat(filepath.Join(dst, "o")); !os.IsNotExist(statErr) {
			t.Fatalf("destination not cleaned up: %v", statErr)
		}
	})

	t.Run("nested_dirs_bound_total_listed_entries", func(t *testing.T) {
		src, dst := t.TempDir(), t.TempDir()
		const (
			maxFiles      = 100
			maxDepth      = 32
			levels        = 25
			filesPerLevel = 80
			batchSize     = 64
		)
		dir := src
		for level := range levels {
			makeManyFiles(t, dir, filesPerLevel)
			if level < levels-1 {
				// "0" sorts before "file-NNNN.txt", so CopyTree recurses
				// before processing the parent's sibling files.
				dir = filepath.Join(dir, "0")
				if err := os.Mkdir(dir, 0o755); err != nil {
					t.Fatal(err)
				}
			}
		}

		srcRoot, dstRoot := openRoot(t, src), openRoot(t, dst)
		totalListed := 0
		var rep CopyReport
		c := &treeCopier{
			src:       srcRoot,
			dst:       dstRoot,
			lim:       Limits{MaxFiles: maxFiles, MaxDepth: maxDepth},
			rep:       &rep,
			batchSize: batchSize,
			openDir: func(rel string) (dirReader, error) {
				f, err := srcRoot.Open(rel)
				if err != nil {
					return nil, err
				}
				return &countingDirReader{
					inner: f,
					rel:   rel,
					onCall: func(rel string, n int, returned int) {
						if n <= 0 || n > batchSize {
							t.Errorf("dir %q ReadDir requested n=%d, want 1..%d", rel, n, batchSize)
						}
						totalListed += returned
					},
				}, nil
			},
		}

		_, err := copyTreeWithCopier(c, ".", "o")
		if !IsLimitError(err) {
			t.Fatalf("err = %v, want *LimitError", err)
		}
		if got := err.Error(); got != fmt.Sprintf("bundle exceeds %d files", maxFiles) {
			t.Errorf("err = %q, want %q", got, fmt.Sprintf("bundle exceeds %d files", maxFiles))
		}
		if _, statErr := os.Lstat(filepath.Join(dst, "o")); !os.IsNotExist(statErr) {
			t.Fatalf("destination not cleaned up: %v", statErr)
		}
		if totalListed > maxFiles+1 {
			t.Errorf("total listed entries across nested dirs = %d, want at most %d (maxFiles+1)", totalListed, maxFiles+1)
		}
	})

	t.Run("nested_dirs_exact_max_files_with_pending_siblings", func(t *testing.T) {
		src, dst := t.TempDir(), t.TempDir()
		const (
			maxFiles      = 100
			levels        = 5
			filesPerLevel = 19 // + 1 subdir "0" = 20 entries per level; 5 * 20 = 100 total
			batchSize     = 64
		)
		dir := src
		for range levels {
			makeManyFiles(t, dir, filesPerLevel)
			dir = filepath.Join(dir, "0")
			if err := os.Mkdir(dir, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		// Deepest "0" is empty; entering it sees maxEntries == 0 while all
		// 95 ancestor sibling files are still pending.

		srcRoot, dstRoot := openRoot(t, src), openRoot(t, dst)
		totalListed := 0
		var rep CopyReport
		c := &treeCopier{
			src:       srcRoot,
			dst:       dstRoot,
			lim:       Limits{MaxFiles: maxFiles, MaxDepth: 32},
			rep:       &rep,
			batchSize: batchSize,
			openDir: func(rel string) (dirReader, error) {
				f, err := srcRoot.Open(rel)
				if err != nil {
					return nil, err
				}
				return &countingDirReader{
					inner: f,
					rel:   rel,
					onCall: func(_ string, _ int, returned int) {
						totalListed += returned
					},
				}, nil
			},
		}

		got, err := copyTreeWithCopier(c, ".", "o")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		wantFiles := levels * filesPerLevel
		if got.Files != wantFiles {
			t.Errorf("files = %d, want %d", got.Files, wantFiles)
		}
		if totalListed != maxFiles {
			t.Errorf("total listed entries = %d, want %d", totalListed, maxFiles)
		}
	})
}
