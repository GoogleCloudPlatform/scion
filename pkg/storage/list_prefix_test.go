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

package storage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// backdateDirTree sets the mtime/atime of root and all subdirectories under it
// to time.Now().Add(-age) so they are outside defaultListCacheRacyWindow and
// treated as quiescent archive directories by LocalStorage's listing cache.
func backdateDirTree(tb testing.TB, root string, age time.Duration) {
	tb.Helper()
	past := time.Now().Add(-age)
	var dirs []string
	if err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			dirs = append(dirs, p)
		}
		return nil
	}); err != nil {
		tb.Fatalf("WalkDir(%q): %v", root, err)
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		if err := os.Chtimes(dirs[i], past, past); err != nil {
			tb.Fatalf("Chtimes(%q): %v", dirs[i], err)
		}
	}
}

func TestLocalStorage_ListPrefixAndCreateIfAbsent(t *testing.T) {
	loc, err := NewLocal(Config{
		Provider:  ProviderLocal,
		Bucket:    "test-bucket",
		LocalPath: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}

	ctx := context.Background()
	zero := int64(0)
	paths := []string{
		"hub-1/trajectories/v1/raw/project=p1/agent=a1/run=r1/claude/s.jsonl/g0-0000000000000000.seg.gz",
		"hub-1/trajectories/v1/raw/project=p1/agent=a1/run=r1/claude/s.jsonl/g0-0000000000000000.seg.gz.manifest.json",
		"hub-1/trajectories/v1/atif/project=p1/agent=a1/run=r1/sessions.pclaude-1.s1.json",
		"hub-1/trajectories/v1/atif/project=p1/agent=a1/run=r1/sessions.pclaude-1.s2.json",
		"hub-1/trajectories/v1/atif/project=p1/agent=a1/run=r1/abc123.pclaude-1.s1.atif.json.gz",
	}
	for _, p := range paths {
		if _, err := loc.Upload(ctx, p, strings.NewReader("payload:"+p), UploadOptions{IfGenerationMatch: &zero}); err != nil {
			t.Fatalf("Upload(%q): %v", p, err)
		}
	}

	// Directory prefix list.
	res, err := loc.List(ctx, ListOptions{Prefix: "hub-1/trajectories/v1/raw/"})
	if err != nil {
		t.Fatalf("List dir prefix: %v", err)
	}
	if len(res.Objects) != 2 {
		t.Fatalf("dir prefix count = %d, want 2: %+v", len(res.Objects), res.Objects)
	}

	// Partial filename prefix list (matching GCS string-prefix semantics).
	res, err = loc.List(ctx, ListOptions{Prefix: "hub-1/trajectories/v1/atif/project=p1/agent=a1/run=r1/sessions.p"})
	if err != nil {
		t.Fatalf("List partial prefix: %v", err)
	}
	if len(res.Objects) != 2 {
		t.Fatalf("partial prefix count = %d, want 2: %+v", len(res.Objects), res.Objects)
	}

	// Dir-named prefix without trailing slash must match both the directory and
	// sibling directories sharing that prefix (matching GCS string-prefix semantics).
	if _, err := loc.Upload(ctx, "sib/foo/a.txt", strings.NewReader("a"), UploadOptions{IfGenerationMatch: &zero}); err != nil {
		t.Fatalf("Upload sib/foo/a.txt: %v", err)
	}
	if _, err := loc.Upload(ctx, "sib/foobar/b.txt", strings.NewReader("b"), UploadOptions{IfGenerationMatch: &zero}); err != nil {
		t.Fatalf("Upload sib/foobar/b.txt: %v", err)
	}
	sibRes, err := loc.List(ctx, ListOptions{Prefix: "sib/foo"})
	if err != nil {
		t.Fatalf("List sib/foo: %v", err)
	}
	if len(sibRes.Objects) != 2 {
		t.Fatalf("List(sib/foo) count = %d, want 2: %+v", len(sibRes.Objects), sibRes.Objects)
	}
	sibDirRes, err := loc.List(ctx, ListOptions{Prefix: "sib/foo/"})
	if err != nil {
		t.Fatalf("List sib/foo/: %v", err)
	}
	if len(sibDirRes.Objects) != 1 || sibDirRes.Objects[0].Name != "sib/foo/a.txt" {
		t.Fatalf("List(sib/foo/) = %+v, want only sib/foo/a.txt", sibDirRes.Objects)
	}

	// Pagination across partial prefix.
	page1, err := loc.List(ctx, ListOptions{
		Prefix:     "hub-1/trajectories/v1/atif/project=p1/agent=a1/run=r1/sessions.p",
		MaxResults: 1,
	})
	if err != nil {
		t.Fatalf("List page 1: %v", err)
	}
	if len(page1.Objects) != 1 || page1.NextOffset == "" {
		t.Fatalf("page1 = %+v, want 1 object and NextOffset", page1)
	}
	page2, err := loc.List(ctx, ListOptions{
		Prefix:      "hub-1/trajectories/v1/atif/project=p1/agent=a1/run=r1/sessions.p",
		MaxResults:  1,
		StartOffset: page1.NextOffset,
	})
	if err != nil {
		t.Fatalf("List page 2: %v", err)
	}
	if len(page2.Objects) != 1 || page2.NextOffset != "" {
		t.Fatalf("page2 = %+v, want 1 object and empty NextOffset", page2)
	}

	// Create-if-absent conflict + read-existing hash verification.
	target := paths[2]
	_, err = loc.Upload(ctx, target, strings.NewReader("different"), UploadOptions{IfGenerationMatch: &zero})
	if !errors.Is(err, ErrPreconditionFailed) {
		t.Fatalf("duplicate Upload err = %v, want ErrPreconditionFailed", err)
	}
	rc, _, err := loc.Download(ctx, target)
	if err != nil {
		t.Fatalf("Download existing: %v", err)
	}
	defer func() { _ = rc.Close() }()
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	wantHash := sha256.Sum256([]byte("payload:" + target))
	gotHash := sha256.Sum256(got)
	if hex.EncodeToString(gotHash[:]) != hex.EncodeToString(wantHash[:]) {
		t.Fatalf("existing hash mismatch: got %x want %x", gotHash, wantHash)
	}
}

// TestLocalStorage_ListLexicalFullPathOrderPagination verifies that
// LocalStorage.List returns objects and delimiter prefixes in strict UTF-8
// lexicographic full-path order (matching GCS) before applying StartOffset and
// MaxResults, including sibling-prefix layouts where filepath.Walk order
// diverges from lexical order (e.g. "-workspace" vs "-workspace-sub",
// "<sess>/subagents/..." vs "<sess>.jsonl", and "p" vs "p-2" vs "p.3").
func TestLocalStorage_ListLexicalFullPathOrderPagination(t *testing.T) {
	loc, err := NewLocal(Config{
		Provider:  ProviderLocal,
		Bucket:    "test-bucket",
		LocalPath: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}

	ctx := context.Background()
	zero := int64(0)
	paths := []string{
		"hub/trajectories/v1/raw/project=p/agent=dev/run=r/claude/-workspace/s1.jsonl/g0-0000000000000000.seg.gz",
		"hub/trajectories/v1/raw/project=p/agent=dev/run=r/claude/-workspace/s1/subagents/a.jsonl/g0-0000000000000000.seg.gz",
		"hub/trajectories/v1/raw/project=p/agent=dev/run=r/claude/-workspace-sub/s2.jsonl/g0-0000000000000000.seg.gz",
		"hub/trajectories/v1/raw/project=p/agent=dev-2/run=r-2/claude/-workspace/s1.jsonl/g0-0000000000000000.seg.gz",
		"hub/trajectories/v1/raw/project=p/agent=dev.x/run=r.3/claude/-workspace/s1.jsonl/g0-0000000000000000.seg.gz",
		"hub/trajectories/v1/raw/project=p-2/agent=dev/run=r/claude/-workspace/s1.jsonl/g0-0000000000000000.seg.gz",
		"hub/trajectories/v1/raw/project=p.3/agent=dev/run=r/claude/-workspace/s1.jsonl/g0-0000000000000000.seg.gz",
	}
	for _, p := range paths {
		if _, err := loc.Upload(ctx, p, strings.NewReader("x"), UploadOptions{IfGenerationMatch: &zero}); err != nil {
			t.Fatalf("Upload(%q): %v", p, err)
		}
	}

	wantFlat := append([]string(nil), paths...)
	sort.Strings(wantFlat)

	for pageSize := 1; pageSize <= len(wantFlat)+1; pageSize++ {
		var got []string
		startOffset := ""
		for {
			res, err := loc.List(ctx, ListOptions{
				Prefix:      "hub/trajectories/v1/raw/",
				MaxResults:  pageSize,
				StartOffset: startOffset,
			})
			if err != nil {
				t.Fatalf("flat List(pageSize=%d, startOffset=%q): %v", pageSize, startOffset, err)
			}
			for _, obj := range res.Objects {
				got = append(got, obj.Name)
			}
			if res.NextOffset == "" {
				break
			}
			if res.NextOffset == startOffset {
				t.Fatalf("flat List(pageSize=%d) stalled at StartOffset=%q", pageSize, startOffset)
			}
			startOffset = res.NextOffset
		}
		if len(got) != len(wantFlat) {
			t.Fatalf("flat pageSize=%d: got %d objects, want %d\ngot:  %v\nwant: %v", pageSize, len(got), len(wantFlat), got, wantFlat)
		}
		for i := range wantFlat {
			if got[i] != wantFlat[i] {
				t.Fatalf("flat pageSize=%d idx=%d: got %q, want %q", pageSize, i, got[i], wantFlat[i])
			}
		}
	}

	wantPrefixes := []string{
		"hub/trajectories/v1/raw/project=p-2/",
		"hub/trajectories/v1/raw/project=p.3/",
		"hub/trajectories/v1/raw/project=p/",
	}
	for pageSize := 1; pageSize <= len(wantPrefixes)+1; pageSize++ {
		var got []string
		startOffset := ""
		for {
			res, err := loc.List(ctx, ListOptions{
				Prefix:      "hub/trajectories/v1/raw/",
				Delimiter:   "/",
				MaxResults:  pageSize,
				StartOffset: startOffset,
			})
			if err != nil {
				t.Fatalf("delim List(pageSize=%d, startOffset=%q): %v", pageSize, startOffset, err)
			}
			got = append(got, res.Prefixes...)
			if res.NextOffset == "" {
				break
			}
			if res.NextOffset == startOffset {
				t.Fatalf("delim List(pageSize=%d) stalled at StartOffset=%q", pageSize, startOffset)
			}
			startOffset = res.NextOffset
		}
		if len(got) != len(wantPrefixes) {
			t.Fatalf("delim pageSize=%d: got %v, want %v", pageSize, got, wantPrefixes)
		}
		for i := range wantPrefixes {
			if got[i] != wantPrefixes[i] {
				t.Fatalf("delim pageSize=%d idx=%d: got %q, want %q", pageSize, i, got[i], wantPrefixes[i])
			}
		}
	}
}

// TestLocalStorage_ListPagingLinearComplexity verifies that paging through a
// multi-directory LocalStorage tree visits entries in strict UTF-8 full-path
// order (including sibling prefixes like x-y/, x.jsonl/, x/) and performs
// O(page) ReadDir and stat calls per page rather than rescanning the tail.
func TestLocalStorage_ListPagingLinearComplexity(t *testing.T) {
	loc, err := NewLocal(Config{
		Provider:  ProviderLocal,
		Bucket:    "test-bucket",
		LocalPath: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}

	ctx := context.Background()
	const (
		numDirs      = 120
		filesPerDir  = 2
		pageSize     = 10
		listPrefix   = "archive/"
		totalRegular = numDirs * filesPerDir
	)

	want := make([]string, 0, totalRegular+6)
	for d := range numDirs {
		for f := range filesPerDir {
			p := fmt.Sprintf("%srun-%03d/seg-%02d.gz", listPrefix, d, f)
			if _, err := loc.Upload(ctx, p, strings.NewReader("data"), UploadOptions{}); err != nil {
				t.Fatalf("Upload(%q): %v", p, err)
			}
			want = append(want, p)
		}
	}

	// Add sibling names with bytes before and after '/' (ASCII 47) to ensure
	// strict UTF-8 full-path ordering is preserved alongside linear paging.
	tricky := []string{
		listPrefix + "x-y/a.gz",
		listPrefix + "x.jsonl/a.gz",
		listPrefix + "x.txt",
		listPrefix + "x/a.gz",
		listPrefix + "x0/a.gz",
		listPrefix + "x_z/a.gz",
	}
	for _, p := range tricky {
		if _, err := loc.Upload(ctx, p, strings.NewReader("data"), UploadOptions{}); err != nil {
			t.Fatalf("Upload(%q): %v", p, err)
		}
		want = append(want, p)
	}
	sort.Strings(want)

	// Add an empty directory and a temporary upload file to verify they are
	// skipped cleanly without stalling or polluting results.
	if err := os.MkdirAll(filepath.Join(loc.basePath, "archive", "run-050-empty"), 0o755); err != nil {
		t.Fatalf("MkdirAll empty dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(loc.basePath, "archive", "run-010", UploadTempPrefix+"partial"), []byte("tmp"), 0o600); err != nil {
		t.Fatalf("WriteFile temp: %v", err)
	}

	origReadDir := listReadDir
	origEntryInfo := listEntryInfo
	t.Cleanup(func() {
		listReadDir = origReadDir
		listEntryInfo = origEntryInfo
	})

	var (
		pageReadDirs  int
		pageStats     int
		totalReadDirs int
		totalStats    int
	)
	listReadDir = func(name string) ([]os.DirEntry, error) {
		pageReadDirs++
		totalReadDirs++
		return origReadDir(name)
	}
	listEntryInfo = func(e os.DirEntry) (os.FileInfo, error) {
		pageStats++
		totalStats++
		return origEntryInfo(e)
	}

	var got []string
	startOffset := ""
	pages := 0
	for {
		pageReadDirs = 0
		pageStats = 0
		res, err := loc.List(ctx, ListOptions{
			Prefix:      listPrefix,
			MaxResults:  pageSize,
			StartOffset: startOffset,
		})
		if err != nil {
			t.Fatalf("List page %d (startOffset=%q): %v", pages, startOffset, err)
		}
		pages++

		// Each page should stat only the objects it actually returns.
		if pageStats != len(res.Objects) {
			t.Fatalf("page %d: stat count = %d, want %d (len(Objects))", pages, pageStats, len(res.Objects))
		}
		// Each page should read only O(page) directories (1 root + at most
		// pageSize+2 child dirs including the peek entry and empty dir), never
		// scanning the remaining ~120 directories.
		if pageReadDirs > pageSize+4 {
			t.Fatalf("page %d (startOffset=%q): ReadDir count = %d, want <= %d (quadratic tail rescan?)",
				pages, startOffset, pageReadDirs, pageSize+4)
		}

		for _, obj := range res.Objects {
			got = append(got, obj.Name)
		}
		if res.NextOffset == "" {
			break
		}
		if res.NextOffset == startOffset {
			t.Fatalf("List stalled at StartOffset=%q", startOffset)
		}
		startOffset = res.NextOffset
	}

	if len(got) != len(want) {
		t.Fatalf("got %d objects, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("idx %d: got %q, want %q", i, got[i], want[i])
		}
	}

	// Total stats across all pages must equal len(want) (each object statted once).
	if totalStats != len(want) {
		t.Fatalf("total stat count = %d, want %d", totalStats, len(want))
	}
	// Total ReadDir calls must be linear: ~pages (for root) + numDirs + pages (for boundary dir overlap).
	// A quadratic full-tail scan would exceed 1,500 ReadDir calls here.
	maxLinearReadDirs := numDirs + 3*pages + 10
	if totalReadDirs > maxLinearReadDirs {
		t.Fatalf("total ReadDir count = %d, want <= %d", totalReadDirs, maxLinearReadDirs)
	}
}

func TestLocalStorage_ListEdgeCases(t *testing.T) {
	loc, err := NewLocal(Config{
		Provider:  ProviderLocal,
		Bucket:    "test-bucket",
		LocalPath: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	ctx := context.Background()

	// Mixed files and directories under Delimiter="/" must interleave in strict
	// UTF-8 full-path order when paginated.
	for _, p := range []string{
		"mix/a-1",
		"mix/a-2/child",
		"mix/a.txt",
		"mix/a/child",
		"mix/b",
	} {
		if _, err := loc.Upload(ctx, p, strings.NewReader("v"), UploadOptions{}); err != nil {
			t.Fatalf("Upload(%q): %v", p, err)
		}
	}

	wantKeys := []string{"mix/a-1", "mix/a-2/", "mix/a.txt", "mix/a/", "mix/b"}
	for pageSize := 1; pageSize <= len(wantKeys)+1; pageSize++ {
		var got []string
		offset := ""
		for {
			res, err := loc.List(ctx, ListOptions{
				Prefix:      "mix/",
				Delimiter:   "/",
				MaxResults:  pageSize,
				StartOffset: offset,
			})
			if err != nil {
				t.Fatalf("mixed delim List(pageSize=%d, offset=%q): %v", pageSize, offset, err)
			}
			var pageKeys []string
			for _, o := range res.Objects {
				pageKeys = append(pageKeys, o.Name)
			}
			pageKeys = append(pageKeys, res.Prefixes...)
			sort.Strings(pageKeys)
			got = append(got, pageKeys...)
			if res.NextOffset == "" {
				break
			}
			offset = res.NextOffset
		}
		if strings.Join(got, ",") != strings.Join(wantKeys, ",") {
			t.Fatalf("mixed delim pageSize=%d: got %v, want %v", pageSize, got, wantKeys)
		}
	}

	// Prefix whose parent path is a regular file returns empty without error.
	res, err := loc.List(ctx, ListOptions{Prefix: "mix/a-1/sub"})
	if err != nil {
		t.Fatalf("List under regular file prefix: %v", err)
	}
	if len(res.Objects) != 0 || len(res.Prefixes) != 0 || res.NextOffset != "" {
		t.Fatalf("expected empty result under regular file prefix, got %+v", res)
	}

	// Non-existent prefix returns empty without error.
	res, err = loc.List(ctx, ListOptions{Prefix: "nonexistent/dir/"})
	if err != nil {
		t.Fatalf("List nonexistent prefix: %v", err)
	}
	if len(res.Objects) != 0 || len(res.Prefixes) != 0 || res.NextOffset != "" {
		t.Fatalf("expected empty result for nonexistent prefix, got %+v", res)
	}

	// Canceled context returns context.Canceled.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := loc.List(canceledCtx, ListOptions{Prefix: "mix/"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("List with canceled context err = %v, want context.Canceled", err)
	}

	// StartOffset inside a common prefix under Delimiter="/" skips that prefix
	// (matching base behavior: "mix/a/" < "mix/a/child").
	res, err = loc.List(ctx, ListOptions{
		Prefix:      "mix/",
		Delimiter:   "/",
		StartOffset: "mix/a/child",
	})
	if err != nil {
		t.Fatalf("List delim with StartOffset inside common prefix: %v", err)
	}
	if len(res.Prefixes) != 0 {
		t.Fatalf("expected no Prefixes when StartOffset is inside mix/a/, got %v", res.Prefixes)
	}
	if len(res.Objects) != 1 || res.Objects[0].Name != "mix/b" {
		t.Fatalf("expected only [mix/b], got %+v", res.Objects)
	}

	// Non-slash prefix among many sibling directories exercises the early stack
	// pop (fullKey > normPrefix) without descending past or iterating through
	// non-matching siblings.
	for i := range 40 {
		p := fmt.Sprintf("sibpfx/run-%03d/seg.gz", i)
		if _, err := loc.Upload(ctx, p, strings.NewReader("v"), UploadOptions{}); err != nil {
			t.Fatalf("Upload(%q): %v", p, err)
		}
	}
	backdateDirTree(t, filepath.Join(loc.basePath, "sibpfx"), 10*time.Second)

	origReadDir := listReadDir
	t.Cleanup(func() {
		listReadDir = origReadDir
		loc.listVisitHook = nil
	})
	readDirCalls := 0
	listReadDir = func(name string) ([]os.DirEntry, error) {
		readDirCalls++
		return origReadDir(name)
	}
	visits := 0
	loc.listVisitHook = func() {
		visits++
	}
	var sibGot []string
	sibOffset := ""
	for {
		page, err := loc.List(ctx, ListOptions{
			Prefix:      "sibpfx/run-00",
			MaxResults:  3,
			StartOffset: sibOffset,
		})
		if err != nil {
			t.Fatalf("List non-slash prefix (offset=%q): %v", sibOffset, err)
		}
		for _, o := range page.Objects {
			sibGot = append(sibGot, o.Name)
		}
		if page.NextOffset == "" {
			break
		}
		sibOffset = page.NextOffset
	}
	if len(sibGot) != 10 {
		t.Fatalf("non-slash prefix count = %d, want 10: %v", len(sibGot), sibGot)
	}
	for i := range 10 {
		wantName := fmt.Sprintf("sibpfx/run-%03d/seg.gz", i)
		if sibGot[i] != wantName {
			t.Fatalf("non-slash prefix idx %d = %q, want %q", i, sibGot[i], wantName)
		}
	}
	// Parent dir (1) + 10 matching child dirs (10) = 11; never reads run-010..run-039.
	if readDirCalls != 11 {
		t.Fatalf("non-slash prefix ReadDir calls = %d, want 11", readDirCalls)
	}
	// Early stack pop stops at run-010/ instead of scanning run-011..run-039:
	// 3 full pages * 8 visits + 1 final page * 3 visits = 27 (without pop: 56).
	if visits > 30 {
		t.Fatalf("non-slash prefix entry visits = %d, want <= 30 (early stack pop missing?)", visits)
	}
}

// TestLocalStorage_ListWideDirectoryLinearWork verifies that paging through a
// single wide directory (and a wide parent directory with many 1-file child
// directories) reads each directory once rather than O(W) per page.
func TestLocalStorage_ListWideDirectoryLinearWork(t *testing.T) {
	t.Run("flat_wide_directory", func(t *testing.T) {
		loc, err := NewLocal(Config{
			Provider:  ProviderLocal,
			Bucket:    "test-bucket",
			LocalPath: t.TempDir(),
		})
		if err != nil {
			t.Fatalf("NewLocal: %v", err)
		}
		ctx := context.Background()

		const (
			numFiles = 2500
			pageSize = 50
		)
		wideDir := filepath.Join(loc.basePath, "wide")
		if err := os.MkdirAll(wideDir, 0o755); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		want := make([]string, numFiles)
		for i := range numFiles {
			name := fmt.Sprintf("f-%06d.gz", i)
			if err := os.WriteFile(filepath.Join(wideDir, name), []byte("x"), 0o600); err != nil {
				t.Fatalf("WriteFile(%s): %v", name, err)
			}
			want[i] = "wide/" + name
		}
		backdateDirTree(t, wideDir, 10*time.Second)

		origReadDir := listReadDir
		origEntryInfo := listEntryInfo
		t.Cleanup(func() {
			listReadDir = origReadDir
			listEntryInfo = origEntryInfo
			loc.listVisitHook = nil
		})

		var totalReadDirs, totalEntriesRead, totalStats, totalVisits int
		listReadDir = func(name string) ([]os.DirEntry, error) {
			totalReadDirs++
			entries, err := origReadDir(name)
			totalEntriesRead += len(entries)
			return entries, err
		}
		listEntryInfo = func(e os.DirEntry) (os.FileInfo, error) {
			totalStats++
			return origEntryInfo(e)
		}
		loc.listVisitHook = func() {
			totalVisits++
		}

		var got []string
		offset := ""
		pages := 0
		for {
			res, err := loc.List(ctx, ListOptions{
				Prefix:      "wide/",
				MaxResults:  pageSize,
				StartOffset: offset,
			})
			if err != nil {
				t.Fatalf("List page %d: %v", pages, err)
			}
			pages++
			for _, o := range res.Objects {
				got = append(got, o.Name)
			}
			if res.NextOffset == "" {
				break
			}
			if res.NextOffset == offset {
				t.Fatalf("List stalled at %q", offset)
			}
			offset = res.NextOffset
		}

		if pages != numFiles/pageSize {
			t.Fatalf("pages = %d, want %d", pages, numFiles/pageSize)
		}
		if len(got) != len(want) {
			t.Fatalf("got %d objects, want %d", len(got), len(want))
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("idx %d: got %q, want %q", i, got[i], want[i])
			}
		}
		if totalReadDirs != 1 {
			t.Fatalf("totalReadDirs = %d, want 1 (wide dir must be cached across pages)", totalReadDirs)
		}
		if totalEntriesRead != numFiles {
			t.Fatalf("totalEntriesRead = %d, want %d (must be linear, not quadratic)", totalEntriesRead, numFiles)
		}
		if totalStats != numFiles {
			t.Fatalf("totalStats = %d, want %d", totalStats, numFiles)
		}
		// Binary search seek should visit each entry once plus 1 peek per
		// non-final page (2549 total), never linearly rescanning from index 0
		// (~63,750 visits).
		if wantVisits := numFiles + pages - 1; totalVisits != wantVisits {
			t.Fatalf("totalVisits = %d, want %d (seek missing or linearly rescanning?)", totalVisits, wantVisits)
		}
	})

	t.Run("nested_wide_parent_with_small_cache", func(t *testing.T) {
		loc, err := NewLocal(Config{
			Provider:  ProviderLocal,
			Bucket:    "test-bucket",
			LocalPath: t.TempDir(),
		})
		if err != nil {
			t.Fatalf("NewLocal: %v", err)
		}
		// Force maxDirs smaller than pageSize to verify pinListStack keeps the
		// active parent and boundary child directory hot across pages.
		loc.dirCache.maxDirs = 8
		ctx := context.Background()

		const (
			numDirs  = 300
			pageSize = 30
		)
		want := make([]string, numDirs)
		for i := range numDirs {
			dir := filepath.Join(loc.basePath, "nested", fmt.Sprintf("r-%06d", i))
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatalf("MkdirAll: %v", err)
			}
			if err := os.WriteFile(filepath.Join(dir, "seg.gz"), []byte("x"), 0o600); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}
			want[i] = fmt.Sprintf("nested/r-%06d/seg.gz", i)
		}
		backdateDirTree(t, filepath.Join(loc.basePath, "nested"), 10*time.Second)

		origReadDir := listReadDir
		t.Cleanup(func() { listReadDir = origReadDir })
		var totalReadDirs, totalEntriesRead int
		listReadDir = func(name string) ([]os.DirEntry, error) {
			totalReadDirs++
			entries, err := origReadDir(name)
			totalEntriesRead += len(entries)
			return entries, err
		}

		var got []string
		offset := ""
		for {
			res, err := loc.List(ctx, ListOptions{
				Prefix:      "nested/",
				MaxResults:  pageSize,
				StartOffset: offset,
			})
			if err != nil {
				t.Fatalf("List: %v", err)
			}
			for _, o := range res.Objects {
				got = append(got, o.Name)
			}
			if res.NextOffset == "" {
				break
			}
			offset = res.NextOffset
		}

		if len(got) != len(want) {
			t.Fatalf("got %d objects, want %d", len(got), len(want))
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("idx %d: got %q, want %q", i, got[i], want[i])
			}
		}
		// 1 ReadDir for nested/ (300 entries) + 300 ReadDirs for r-NNNNNN/ (1 entry each).
		if totalReadDirs != numDirs+1 {
			t.Fatalf("totalReadDirs = %d, want %d", totalReadDirs, numDirs+1)
		}
		if totalEntriesRead != 2*numDirs {
			t.Fatalf("totalEntriesRead = %d, want %d", totalEntriesRead, 2*numDirs)
		}
	})
}

// TestLocalStorage_ListCacheInvalidationAndConcurrency verifies cache
// consistency across LocalStorage mutations, external filesystem mtime
// mutations, LRU eviction bounds, and concurrent List/Upload/Delete calls.
func TestLocalStorage_ListCacheInvalidationAndConcurrency(t *testing.T) {
	t.Run("storage_mutations_between_pages", func(t *testing.T) {
		loc, err := NewLocal(Config{
			Provider:  ProviderLocal,
			Bucket:    "test-bucket",
			LocalPath: t.TempDir(),
		})
		if err != nil {
			t.Fatalf("NewLocal: %v", err)
		}
		ctx := context.Background()

		for i := range 8 {
			p := fmt.Sprintf("mut/f-%02d", i)
			if _, err := loc.Upload(ctx, p, strings.NewReader("v"), UploadOptions{}); err != nil {
				t.Fatalf("Upload(%q): %v", p, err)
			}
		}
		mutDir := filepath.Join(loc.basePath, "mut")
		backdateDirTree(t, mutDir, 10*time.Second)
		origInfo, err := os.Stat(mutDir)
		if err != nil {
			t.Fatalf("Stat mutDir: %v", err)
		}
		origMtime := origInfo.ModTime()

		listNames := func(prefix, startOffset string, maxResults int) []string {
			t.Helper()
			res, err := loc.List(ctx, ListOptions{
				Prefix:      prefix,
				MaxResults:  maxResults,
				StartOffset: startOffset,
			})
			if err != nil {
				t.Fatalf("List(%q): %v", prefix, err)
			}
			names := make([]string, len(res.Objects))
			for i, o := range res.Objects {
				names[i] = o.Name
			}
			return names
		}

		origReadDir := listReadDir
		t.Cleanup(func() { listReadDir = origReadDir })
		readDirs := 0
		listReadDir = func(name string) ([]os.DirEntry, error) {
			readDirs++
			return origReadDir(name)
		}

		// Page 1 populates cache for quiescent mut/.
		p1, err := loc.List(ctx, ListOptions{Prefix: "mut/", MaxResults: 3})
		if err != nil {
			t.Fatalf("page 1: %v", err)
		}
		if len(p1.Objects) != 3 || p1.NextOffset != "mut/f-03" {
			t.Fatalf("page 1 = %+v, want 3 objects and NextOffset=mut/f-03", p1)
		}

		// Reset mutDir mtime back to origMtime after EACH LocalStorage write
		// so mtime revalidation cannot mask missing explicit invalidations.
		if _, err := loc.Upload(ctx, "mut/f-03a", strings.NewReader("new"), UploadOptions{}); err != nil {
			t.Fatalf("Upload f-03a: %v", err)
		}
		if err := os.Chtimes(mutDir, origMtime, origMtime); err != nil {
			t.Fatalf("Chtimes after Upload: %v", err)
		}
		if got := listNames("mut/", p1.NextOffset, 2); strings.Join(got, ",") != "mut/f-03,mut/f-03a" {
			t.Fatalf("after Upload (same mtime) = %v, want [mut/f-03 mut/f-03a]", got)
		}

		readDirs = 0
		if err := loc.Delete(ctx, "mut/f-04"); err != nil {
			t.Fatalf("Delete f-04: %v", err)
		}
		if err := os.Chtimes(mutDir, origMtime, origMtime); err != nil {
			t.Fatalf("Chtimes after Delete: %v", err)
		}
		if got := listNames("mut/", "mut/f-03a", 2); strings.Join(got, ",") != "mut/f-03a,mut/f-05" {
			t.Fatalf("after Delete (same mtime) = %v, want [mut/f-03a mut/f-05]", got)
		}
		if readDirs != 1 {
			t.Fatalf("ReadDir after Delete (same mtime) = %d, want 1 (Delete must invalidate cache)", readDirs)
		}

		if _, err := loc.Copy(ctx, "mut/f-00", "mut/f-04b"); err != nil {
			t.Fatalf("Copy f-04b: %v", err)
		}
		if err := os.Chtimes(mutDir, origMtime, origMtime); err != nil {
			t.Fatalf("Chtimes after Copy: %v", err)
		}
		if got := listNames("mut/", "mut/f-03a", 3); strings.Join(got, ",") != "mut/f-03a,mut/f-04b,mut/f-05" {
			t.Fatalf("after Copy (same mtime) = %v, want [mut/f-03a mut/f-04b mut/f-05]", got)
		}

		if _, err := loc.Compose(ctx, "mut/f-04c", []string{"mut/f-00", "mut/f-01"}, UploadOptions{}); err != nil {
			t.Fatalf("Compose f-04c: %v", err)
		}
		if err := os.Chtimes(mutDir, origMtime, origMtime); err != nil {
			t.Fatalf("Chtimes after Compose: %v", err)
		}
		if got := listNames("mut/", p1.NextOffset, 5); strings.Join(got, ",") != "mut/f-03,mut/f-03a,mut/f-04b,mut/f-04c,mut/f-05" {
			t.Fatalf("after Compose (same mtime) = %v, want [mut/f-03 mut/f-03a mut/f-04b mut/f-04c mut/f-05]", got)
		}

		// DeletePrefix invalidates cached subtree and parent even if parent mtime is unchanged.
		if _, err := loc.Upload(ctx, "deltree/sub/a", strings.NewReader("v"), UploadOptions{}); err != nil {
			t.Fatalf("Upload deltree: %v", err)
		}
		deltreeDir := filepath.Join(loc.basePath, "deltree")
		backdateDirTree(t, deltreeDir, 10*time.Second)
		delInfo, err := os.Stat(deltreeDir)
		if err != nil {
			t.Fatalf("Stat deltreeDir: %v", err)
		}
		delMtime := delInfo.ModTime()
		if res, err := loc.List(ctx, ListOptions{Prefix: "deltree/"}); err != nil || len(res.Objects) != 1 {
			t.Fatalf("List deltree before delete: res=%+v err=%v", res, err)
		}
		readDirs = 0
		if err := loc.DeletePrefix(ctx, "deltree/sub"); err != nil {
			t.Fatalf("DeletePrefix: %v", err)
		}
		if err := os.Chtimes(deltreeDir, delMtime, delMtime); err != nil {
			t.Fatalf("Chtimes after DeletePrefix: %v", err)
		}
		if res, err := loc.List(ctx, ListOptions{Prefix: "deltree/"}); err != nil || len(res.Objects) != 0 {
			t.Fatalf("List deltree after DeletePrefix (same mtime): res=%+v err=%v, want empty", res, err)
		}
		if readDirs != 1 {
			t.Fatalf("ReadDir after DeletePrefix (same mtime) = %d, want 1 (DeletePrefix must invalidate parent cache)", readDirs)
		}
	})

	t.Run("generation_guard_drops_stale_fill", func(t *testing.T) {
		loc, err := NewLocal(Config{
			Provider:  ProviderLocal,
			Bucket:    "test-bucket",
			LocalPath: t.TempDir(),
		})
		if err != nil {
			t.Fatalf("NewLocal: %v", err)
		}
		ctx := context.Background()

		if _, err := loc.Upload(ctx, "gen/f-00", strings.NewReader("v"), UploadOptions{}); err != nil {
			t.Fatalf("Upload gen/f-00: %v", err)
		}
		genDir := filepath.Join(loc.basePath, "gen")
		backdateDirTree(t, genDir, 10*time.Second)
		origInfo, err := os.Stat(genDir)
		if err != nil {
			t.Fatalf("Stat genDir: %v", err)
		}
		origMtime := origInfo.ModTime()

		origReadDir := listReadDir
		t.Cleanup(func() { listReadDir = origReadDir })
		injected := false
		listReadDir = func(name string) ([]os.DirEntry, error) {
			entries, err := origReadDir(name)
			if err == nil && !injected && filepath.Clean(name) == filepath.Clean(genDir) {
				injected = true
				// Simulate a concurrent Upload completing after ReadDir began
				// but before putIfCurrent runs, with mtime restored to the
				// pre-mutation tick so only the generation guard rejects the
				// stale snapshot.
				if _, upErr := loc.Upload(ctx, "gen/f-01", strings.NewReader("new"), UploadOptions{}); upErr != nil {
					t.Errorf("concurrent Upload gen/f-01: %v", upErr)
				}
				if chErr := os.Chtimes(genDir, origMtime, origMtime); chErr != nil {
					t.Errorf("Chtimes genDir: %v", chErr)
				}
			}
			return entries, err
		}

		// First List sees the pre-upload ReadDir snapshot, which putIfCurrent
		// must discard because gen advanced during Upload.
		if _, err := loc.List(ctx, ListOptions{Prefix: "gen/"}); err != nil {
			t.Fatalf("first List: %v", err)
		}
		if !injected {
			t.Fatalf("expected listReadDir hook to fire for %q", genDir)
		}

		// Second List must miss the cache and observe gen/f-01.
		res, err := loc.List(ctx, ListOptions{Prefix: "gen/"})
		if err != nil {
			t.Fatalf("second List: %v", err)
		}
		if len(res.Objects) != 2 || res.Objects[0].Name != "gen/f-00" || res.Objects[1].Name != "gen/f-01" {
			t.Fatalf("second List = %+v, want [gen/f-00 gen/f-01] (stale fill cached?)", res.Objects)
		}
	})

	t.Run("external_fs_mutation_mtime_revalidation", func(t *testing.T) {
		loc, err := NewLocal(Config{
			Provider:  ProviderLocal,
			Bucket:    "test-bucket",
			LocalPath: t.TempDir(),
		})
		if err != nil {
			t.Fatalf("NewLocal: %v", err)
		}
		ctx := context.Background()

		for i := range 6 {
			p := fmt.Sprintf("ext/f-%02d", i)
			if _, err := loc.Upload(ctx, p, strings.NewReader("v"), UploadOptions{}); err != nil {
				t.Fatalf("Upload(%q): %v", p, err)
			}
		}
		extDir := filepath.Join(loc.basePath, "ext")
		backdateDirTree(t, extDir, 10*time.Second)

		p1, err := loc.List(ctx, ListOptions{Prefix: "ext/", MaxResults: 2})
		if err != nil {
			t.Fatalf("page 1: %v", err)
		}
		if p1.NextOffset != "ext/f-02" {
			t.Fatalf("page 1 NextOffset = %q, want ext/f-02", p1.NextOffset)
		}

		// Mutate directory directly on disk and bump directory mtime explicitly
		// so the test does not depend on coarse-clock tick timing.
		if err := os.WriteFile(filepath.Join(extDir, "f-02a"), []byte("ext"), 0o600); err != nil {
			t.Fatalf("WriteFile f-02a: %v", err)
		}
		if err := os.Remove(filepath.Join(extDir, "f-03")); err != nil {
			t.Fatalf("Remove f-03: %v", err)
		}
		future := time.Now().Add(2 * time.Second)
		if err := os.Chtimes(extDir, future, future); err != nil {
			t.Fatalf("Chtimes: %v", err)
		}

		p2, err := loc.List(ctx, ListOptions{Prefix: "ext/", MaxResults: 3, StartOffset: p1.NextOffset})
		if err != nil {
			t.Fatalf("page 2: %v", err)
		}
		got := make([]string, len(p2.Objects))
		for i, o := range p2.Objects {
			got[i] = o.Name
		}
		want := []string{"ext/f-02", "ext/f-02a", "ext/f-04"}
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("page 2 after external mutation = %v, want %v", got, want)
		}
	})

	t.Run("external_same_tick_write_not_hidden_racily_clean", func(t *testing.T) {
		loc, err := NewLocal(Config{
			Provider:  ProviderLocal,
			Bucket:    "test-bucket",
			LocalPath: t.TempDir(),
		})
		if err != nil {
			t.Fatalf("NewLocal: %v", err)
		}
		ctx := context.Background()

		// Upload creates racy/ with a fresh mtime (within defaultListCacheRacyWindow).
		if _, err := loc.Upload(ctx, "racy/payload", strings.NewReader("v"), UploadOptions{}); err != nil {
			t.Fatalf("Upload racy/payload: %v", err)
		}
		racyDir := filepath.Join(loc.basePath, "racy")
		origInfo, err := os.Stat(racyDir)
		if err != nil {
			t.Fatalf("Stat racyDir: %v", err)
		}
		origMtime := origInfo.ModTime()

		// First List sees racy/payload; because racy/ is racily clean, the
		// snapshot must not be trusted across subsequent calls.
		res1, err := loc.List(ctx, ListOptions{Prefix: "racy/"})
		if err != nil {
			t.Fatalf("List 1: %v", err)
		}
		if len(res1.Objects) != 1 || res1.Objects[0].Name != "racy/payload" {
			t.Fatalf("List 1 = %+v, want [racy/payload]", res1.Objects)
		}

		// Simulate another process (e.g. trajectory-converter) writing a marker
		// within the same coarse directory mtime tick.
		if err := os.WriteFile(filepath.Join(racyDir, "sessions.p"), []byte("ok"), 0o600); err != nil {
			t.Fatalf("WriteFile sessions.p: %v", err)
		}
		if err := os.Chtimes(racyDir, origMtime, origMtime); err != nil {
			t.Fatalf("Chtimes racyDir: %v", err)
		}

		// Next List must immediately observe sessions.p rather than serving
		// a stale cached snapshot indefinitely.
		res2, err := loc.List(ctx, ListOptions{Prefix: "racy/"})
		if err != nil {
			t.Fatalf("List 2: %v", err)
		}
		if len(res2.Objects) != 2 || res2.Objects[0].Name != "racy/payload" || res2.Objects[1].Name != "racy/sessions.p" {
			t.Fatalf("List 2 after same-tick external write = %+v, want [racy/payload racy/sessions.p]", res2.Objects)
		}

		// Once wall clock advances past the racily-clean window, the now-quiescent
		// directory is cached and subsequent List calls avoid re-reading it.
		now := origMtime.Add(defaultListCacheRacyWindow + time.Second)
		loc.dirCache.now = func() time.Time { return now }
		origReadDir := listReadDir
		t.Cleanup(func() { listReadDir = origReadDir })
		readDirs := 0
		listReadDir = func(name string) ([]os.DirEntry, error) {
			readDirs++
			return origReadDir(name)
		}
		for range 3 {
			res, err := loc.List(ctx, ListOptions{Prefix: "racy/"})
			if err != nil {
				t.Fatalf("quiescent List: %v", err)
			}
			if len(res.Objects) != 2 {
				t.Fatalf("quiescent List count = %d, want 2", len(res.Objects))
			}
		}
		if readDirs != 1 {
			t.Fatalf("quiescent readDirs = %d, want 1", readDirs)
		}
	})

	t.Run("max_age_ttl_bounds_unreliable_mtime_staleness", func(t *testing.T) {
		loc, err := NewLocal(Config{
			Provider:  ProviderLocal,
			Bucket:    "test-bucket",
			LocalPath: t.TempDir(),
		})
		if err != nil {
			t.Fatalf("NewLocal: %v", err)
		}
		ctx := context.Background()

		if _, err := loc.Upload(ctx, "ttl/a", strings.NewReader("v"), UploadOptions{}); err != nil {
			t.Fatalf("Upload ttl/a: %v", err)
		}
		ttlDir := filepath.Join(loc.basePath, "ttl")
		backdateDirTree(t, ttlDir, 10*time.Second)
		origInfo, err := os.Stat(ttlDir)
		if err != nil {
			t.Fatalf("Stat ttlDir: %v", err)
		}
		origMtime := origInfo.ModTime()

		now := time.Now()
		loc.dirCache.now = func() time.Time { return now }

		// Fill cache for quiescent ttl/.
		if res, err := loc.List(ctx, ListOptions{Prefix: "ttl/"}); err != nil || len(res.Objects) != 1 {
			t.Fatalf("initial List = %+v, err=%v", res, err)
		}

		// Simulate a filesystem where an external write does not advance dir mtime.
		if err := os.WriteFile(filepath.Join(ttlDir, "b"), []byte("v"), 0o600); err != nil {
			t.Fatalf("WriteFile ttl/b: %v", err)
		}
		if err := os.Chtimes(ttlDir, origMtime, origMtime); err != nil {
			t.Fatalf("Chtimes ttlDir: %v", err)
		}

		// Advance clock past defaultListCacheMaxAge: cached entry must expire.
		now = now.Add(defaultListCacheMaxAge + time.Second)
		res, err := loc.List(ctx, ListOptions{Prefix: "ttl/"})
		if err != nil {
			t.Fatalf("post-TTL List: %v", err)
		}
		if len(res.Objects) != 2 || res.Objects[0].Name != "ttl/a" || res.Objects[1].Name != "ttl/b" {
			t.Fatalf("post-TTL List = %+v, want [ttl/a ttl/b]", res.Objects)
		}
	})

	t.Run("bounded_lru_eviction", func(t *testing.T) {
		loc, err := NewLocal(Config{
			Provider:  ProviderLocal,
			Bucket:    "test-bucket",
			LocalPath: t.TempDir(),
		})
		if err != nil {
			t.Fatalf("NewLocal: %v", err)
		}
		loc.dirCache.maxDirs = 2
		loc.dirCache.maxEntries = 10
		ctx := context.Background()

		for d := range 5 {
			for f := range 4 {
				p := fmt.Sprintf("lru/d-%d/f-%d", d, f)
				if _, err := loc.Upload(ctx, p, strings.NewReader("v"), UploadOptions{}); err != nil {
					t.Fatalf("Upload(%q): %v", p, err)
				}
			}
		}
		backdateDirTree(t, filepath.Join(loc.basePath, "lru"), 10*time.Second)

		for d := range 5 {
			if _, err := loc.List(ctx, ListOptions{Prefix: fmt.Sprintf("lru/d-%d/", d)}); err != nil {
				t.Fatalf("List d-%d: %v", d, err)
			}
			loc.dirCache.mu.Lock()
			dirs := len(loc.dirCache.byPath)
			entries := loc.dirCache.totalEntries
			loc.dirCache.mu.Unlock()
			wantDirs := d + 1
			if wantDirs > 2 {
				wantDirs = 2
			}
			if dirs != wantDirs {
				t.Fatalf("after d-%d: cached dirs = %d, want %d", d, dirs, wantDirs)
			}
			if entries > 10 {
				t.Fatalf("cached entries = %d, want <= 10", entries)
			}
		}

		if err := loc.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		loc.dirCache.mu.Lock()
		dirsAfterClose := len(loc.dirCache.byPath)
		loc.dirCache.mu.Unlock()
		if dirsAfterClose != 0 {
			t.Fatalf("cached dirs after Close = %d, want 0", dirsAfterClose)
		}
	})

	t.Run("concurrent_list_and_mutations", func(t *testing.T) {
		loc, err := NewLocal(Config{
			Provider:  ProviderLocal,
			Bucket:    "test-bucket",
			LocalPath: t.TempDir(),
		})
		if err != nil {
			t.Fatalf("NewLocal: %v", err)
		}
		ctx := context.Background()

		for i := range 60 {
			p := fmt.Sprintf("conc/f-%03d", i)
			if _, err := loc.Upload(ctx, p, strings.NewReader("v"), UploadOptions{}); err != nil {
				t.Fatalf("Upload(%q): %v", p, err)
			}
		}
		backdateDirTree(t, filepath.Join(loc.basePath, "conc"), 10*time.Second)

		var wg sync.WaitGroup
		errCh := make(chan error, 16)

		// Concurrent readers paging through the directory.
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for range 5 {
					offset := ""
					for {
						res, err := loc.List(ctx, ListOptions{
							Prefix:      "conc/",
							MaxResults:  10,
							StartOffset: offset,
						})
						if err != nil {
							errCh <- err
							return
						}
						if res.NextOffset == "" {
							break
						}
						offset = res.NextOffset
					}
				}
			}()
		}

		// Concurrent writers adding and deleting objects.
		for w := range 2 {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				for i := range 20 {
					p := fmt.Sprintf("conc/dyn-%d-%02d", id, i)
					if _, err := loc.Upload(ctx, p, strings.NewReader("dyn"), UploadOptions{}); err != nil {
						errCh <- err
						return
					}
					if err := loc.Delete(ctx, p); err != nil && !errors.Is(err, ErrNotFound) {
						errCh <- err
						return
					}
				}
			}(w)
		}

		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatalf("concurrent List/Upload/Delete error: %v", err)
		}
	})
}

func BenchmarkLocalStorage_ListPaginated(b *testing.B) {
	b.Run("nested_200x5", func(b *testing.B) {
		loc, err := NewLocal(Config{
			Provider:  ProviderLocal,
			Bucket:    "bench-bucket",
			LocalPath: b.TempDir(),
		})
		if err != nil {
			b.Fatalf("NewLocal: %v", err)
		}
		ctx := context.Background()
		for d := range 200 {
			for f := range 5 {
				p := fmt.Sprintf("bench/run-%03d/seg-%02d.gz", d, f)
				if _, err := loc.Upload(ctx, p, strings.NewReader("payload"), UploadOptions{}); err != nil {
					b.Fatalf("Upload(%q): %v", p, err)
				}
			}
		}
		backdateDirTree(b, filepath.Join(loc.basePath, "bench"), 10*time.Second)

		b.ResetTimer()
		for range b.N {
			offset := ""
			total := 0
			for {
				res, err := loc.List(ctx, ListOptions{
					Prefix:      "bench/",
					MaxResults:  25,
					StartOffset: offset,
				})
				if err != nil {
					b.Fatalf("List: %v", err)
				}
				total += len(res.Objects)
				if res.NextOffset == "" {
					break
				}
				offset = res.NextOffset
			}
			if total != 1000 {
				b.Fatalf("total = %d, want 1000", total)
			}
		}
	})

	for _, width := range []int{1000, 4000} {
		b.Run(fmt.Sprintf("wide_%d", width), func(b *testing.B) {
			loc, err := NewLocal(Config{
				Provider:  ProviderLocal,
				Bucket:    "bench-bucket",
				LocalPath: b.TempDir(),
			})
			if err != nil {
				b.Fatalf("NewLocal: %v", err)
			}
			wideDir := filepath.Join(loc.basePath, "wide")
			if err := os.MkdirAll(wideDir, 0o755); err != nil {
				b.Fatalf("MkdirAll: %v", err)
			}
			for i := range width {
				name := fmt.Sprintf("f-%06d.gz", i)
				if err := os.WriteFile(filepath.Join(wideDir, name), []byte("p"), 0o600); err != nil {
					b.Fatalf("WriteFile: %v", err)
				}
			}
			backdateDirTree(b, wideDir, 10*time.Second)
			ctx := context.Background()

			b.ResetTimer()
			for range b.N {
				// Clear cache each iteration so the benchmark includes the initial
				// ReadDir + sort plus all subsequent cached pages.
				loc.dirCache.clear()
				offset := ""
				total := 0
				for {
					res, err := loc.List(ctx, ListOptions{
						Prefix:      "wide/",
						MaxResults:  100,
						StartOffset: offset,
					})
					if err != nil {
						b.Fatalf("List: %v", err)
					}
					total += len(res.Objects)
					if res.NextOffset == "" {
						break
					}
					offset = res.NextOffset
				}
				if total != width {
					b.Fatalf("total = %d, want %d", total, width)
				}
			}
		})
	}
}

func TestGCSStorage_ListPrefixAndCreateIfAbsentReadExisting(t *testing.T) {
	var (
		mu      sync.Mutex
		objects = map[string][]byte{
			"hub-1/trajectories/v1/raw/project=p1/agent=a1/run=r1/claude/s.jsonl/g0-0000000000000000.seg.gz":               []byte("seg-bytes"),
			"hub-1/trajectories/v1/raw/project=p1/agent=a1/run=r1/claude/s.jsonl/g0-0000000000000000.seg.gz.manifest.json": []byte(`{"schema_version":"1"}`),
			"hub-1/trajectories/v1/atif/project=p1/agent=a1/run=r1/sessions.pclaude-1.s1.json":                             []byte(`{"schema_version":1}`),
		}
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()

		// List objects: GET /storage/v1/b/{bucket}/o
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/o") {
			prefix := r.URL.Query().Get("prefix")
			startOffset := r.URL.Query().Get("startOffset")
			var names []string
			for name := range objects {
				if prefix != "" && !strings.HasPrefix(name, prefix) {
					continue
				}
				if startOffset != "" && name < startOffset {
					continue
				}
				names = append(names, name)
			}
			sort.Strings(names)
			type gcsItem struct {
				Name       string `json:"name"`
				Size       string `json:"size"`
				Generation string `json:"generation"`
			}
			items := make([]gcsItem, 0, len(names))
			for _, n := range names {
				items = append(items, gcsItem{
					Name:       n,
					Size:       strconv.Itoa(len(objects[n])),
					Generation: "1",
				})
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
			return
		}

		// Upload with ifGenerationMatch=0: POST /upload/storage/v1/b/{bucket}/o
		if r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/upload/") {
			name := r.URL.Query().Get("name")
			ifGen := r.URL.Query().Get("ifGenerationMatch")
			if ifGen == "0" {
				if _, exists := objects[name]; exists {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusPreconditionFailed)
					_, _ = w.Write([]byte(`{"error":{"code":412,"message":"Precondition Failed"}}`))
					return
				}
			}
			body, _ := io.ReadAll(r.Body)
			objects[name] = body
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"name":       name,
				"size":       strconv.Itoa(len(body)),
				"generation": "1",
			})
			return
		}

		// Object metadata or media GET.
		if r.Method == http.MethodGet {
			var objName string
			isMedia := r.URL.Query().Get("alt") == "media"
			if idx := strings.Index(r.URL.Path, "/o/"); idx >= 0 {
				raw := r.URL.Path[idx+3:]
				decoded, err := url.PathUnescape(raw)
				if err == nil {
					objName = decoded
				}
			} else if strings.HasPrefix(r.URL.Path, "/") {
				// XML API read path: /<bucket>/<object-name>
				trimmed := strings.TrimPrefix(r.URL.Path, "/")
				if _, rest, ok := strings.Cut(trimmed, "/"); ok {
					objName = rest
					isMedia = true
				}
			}
			data, ok := objects[objName]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			if isMedia {
				w.Header().Set("Content-Type", "application/octet-stream")
				w.Header().Set("Content-Length", strconv.Itoa(len(data)))
				_, _ = w.Write(data)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"name":       objName,
				"size":       strconv.Itoa(len(data)),
				"generation": "1",
			})
			return
		}

		w.WriteHeader(http.StatusBadRequest)
	}))
	t.Cleanup(srv.Close)

	gcs := newFakeGCS(t, srv)
	ctx := context.Background()

	// List by prefix.
	res, err := gcs.List(ctx, ListOptions{Prefix: "hub-1/trajectories/v1/raw/"})
	if err != nil {
		t.Fatalf("GCS List: %v", err)
	}
	if len(res.Objects) != 2 {
		t.Fatalf("GCS List count = %d, want 2", len(res.Objects))
	}

	// Create-if-absent returns ErrPreconditionFailed on existing object.
	zero := int64(0)
	const existingPath = "hub-1/trajectories/v1/atif/project=p1/agent=a1/run=r1/sessions.pclaude-1.s1.json"
	_, err = gcs.Upload(ctx, existingPath, bytes.NewReader([]byte(`{"different":true}`)), UploadOptions{
		ContentType:       "application/json",
		IfGenerationMatch: &zero,
		Idempotent:        true,
	})
	if !errors.Is(err, ErrPreconditionFailed) {
		t.Fatalf("GCS create-if-absent err = %v, want ErrPreconditionFailed", err)
	}

	// Read-existing succeeds and returns original bytes for hash comparison.
	rc, _, err := gcs.Download(ctx, existingPath)
	if err != nil {
		t.Fatalf("GCS Download existing: %v", err)
	}
	defer func() { _ = rc.Close() }()
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if string(got) != `{"schema_version":1}` {
		t.Fatalf("existing bytes = %q, want %q", string(got), `{"schema_version":1}`)
	}
}
