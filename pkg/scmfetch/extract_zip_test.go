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

package scmfetch_test

import (
	"archive/zip"
	"bytes"
	"crypto/sha1" //nolint:gosec // git blob object IDs are SHA-1
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/scm"
	"github.com/GoogleCloudPlatform/scion/pkg/scmfetch"
)

type testZipEntry struct {
	name     string
	body     []byte
	mode     fs.FileMode // 0 means DOS/ADO-style zero external_attr
	flags    uint16
	useStore bool // if true, use zip.Store instead of zip.Deflate
	rawMode  bool // if true, set mode verbatim via SetMode
}

func buildTestZip(t *testing.T, entries []testZipEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		hdr := &zip.FileHeader{
			Name:   e.name,
			Method: zip.Deflate,
		}
		if e.useStore {
			hdr.Method = zip.Store
		}
		if e.mode != 0 || e.rawMode {
			hdr.SetMode(e.mode)
		}
		hdr.Flags |= e.flags
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			t.Fatalf("CreateHeader(%q): %v", e.name, err)
		}
		if len(e.body) > 0 {
			if _, err := w.Write(e.body); err != nil {
				t.Fatalf("Write(%q): %v", e.name, err)
			}
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip.Close: %v", err)
	}
	return buf.Bytes()
}

func testGitBlobSHA(content []byte) string {
	h := sha1.New() //nolint:gosec // git blob object IDs are SHA-1
	_, _ = fmt.Fprintf(h, "blob %d\x00", len(content))
	_, _ = h.Write(content)
	return hex.EncodeToString(h.Sum(nil))
}

func defaultTestZipLimits() scmfetch.Limits {
	return scmfetch.Limits{
		MaxFiles:     100,
		MaxNameBytes: 4096,
		MaxFileBytes: 1 << 20,
		MaxTotal:     4 << 20,
		MaxDownload:  4 << 20,
		MaxUnpacked:  8 << 20,
		OnSymlink:    scmfetch.PolicySkip,
	}
}

func TestExtractZip_FlatAndModes(t *testing.T) {
	data := buildTestZip(t, []testZipEntry{
		{name: "README.md", body: []byte("hello ado\n")}, // mode 0 (ADO-style) -> 0644
		{name: "scripts/", mode: fs.ModeDir | 0o755},
		{name: "scripts/run.sh", body: []byte("#!/bin/sh\necho ok\n"), mode: 0o755},
		{name: "scripts/data.txt", body: []byte("data"), mode: 0o600}, // normalized to 0644
		{name: ".git/config", body: []byte("ignored"), mode: 0o644},
	})

	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatalf("OpenRoot: %v", err)
	}
	defer func() { _ = root.Close() }()

	tree := &scmfetch.Tree{
		Files: []scmfetch.File{
			{Path: "README.md", Mode: 0o644, Size: -1, BlobSHA: testGitBlobSHA([]byte("hello ado\n"))},
			{Path: "scripts/run.sh", Mode: 0o755, Size: -1, BlobSHA: testGitBlobSHA([]byte("#!/bin/sh\necho ok\n"))},
			{Path: "scripts/data.txt", Mode: 0o644, Size: -1, BlobSHA: testGitBlobSHA([]byte("data"))},
		},
	}

	res, err := scmfetch.ExtractZip(bytes.NewReader(data), root, scmfetch.ZipExtractOptions{
		Provider: scm.AzureDevOps,
		Repo:     "org/proj/repo",
		Tree:     tree,
		Limits:   defaultTestZipLimits(),
	})
	if err != nil {
		t.Fatalf("ExtractZip: %v", err)
	}
	if res.Files != 3 {
		t.Errorf("Files = %d, want 3", res.Files)
	}
	if res.Skipped.DotGit != 1 {
		t.Errorf("Skipped.DotGit = %d, want 1", res.Skipped.DotGit)
	}

	got, err := os.ReadFile(filepath.Join(dir, "README.md"))
	if err != nil || string(got) != "hello ado\n" {
		t.Fatalf("README.md = %q, err=%v", string(got), err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".git")); !os.IsNotExist(err) {
		t.Errorf(".git should not be extracted, stat err=%v", err)
	}
	if runtime.GOOS != "windows" {
		if info, err := os.Stat(filepath.Join(dir, "README.md")); err != nil || info.Mode().Perm() != 0o644 {
			t.Errorf("README.md mode = %o, want 0644 (err=%v)", info.Mode().Perm(), err)
		}
		if info, err := os.Stat(filepath.Join(dir, "scripts/run.sh")); err != nil || info.Mode().Perm() != 0o755 {
			t.Errorf("scripts/run.sh mode = %o, want 0755 (err=%v)", info.Mode().Perm(), err)
		}
		if info, err := os.Stat(filepath.Join(dir, "scripts/data.txt")); err != nil || info.Mode().Perm() != 0o644 {
			t.Errorf("scripts/data.txt mode = %o, want 0644 (err=%v)", info.Mode().Perm(), err)
		}
	}
}

func TestExtractZip_StripTopDirAndSubPath(t *testing.T) {
	data := buildTestZip(t, []testZipEntry{
		{name: "repo-abc/", mode: fs.ModeDir | 0o755},
		{name: "repo-abc/other.txt", body: []byte("outside"), mode: 0o644},
		{name: "repo-abc/templates/go/", mode: fs.ModeDir | 0o755},
		{name: "repo-abc/templates/go/main.go", body: []byte("package main\n"), mode: 0o644},
	})

	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatalf("OpenRoot: %v", err)
	}
	defer func() { _ = root.Close() }()

	res, err := scmfetch.ExtractZip(bytes.NewReader(data), root, scmfetch.ZipExtractOptions{
		Provider:       scm.AzureDevOps,
		Repo:           "org/proj/repo",
		StripTopDir:    true,
		ExpectedTopDir: "repo-abc",
		SubPath:        "templates/go",
		Limits:         defaultTestZipLimits(),
	})
	if err != nil {
		t.Fatalf("ExtractZip: %v", err)
	}
	if res.Files != 1 {
		t.Errorf("Files = %d, want 1", res.Files)
	}
	got, err := os.ReadFile(filepath.Join(dir, "main.go"))
	if err != nil || string(got) != "package main\n" {
		t.Fatalf("main.go = %q, err=%v", string(got), err)
	}
	if _, err := os.Stat(filepath.Join(dir, "other.txt")); !os.IsNotExist(err) {
		t.Errorf("other.txt outside SubPath should not be extracted")
	}

	// Mismatched ExpectedTopDir must be rejected.
	dirMismatch := t.TempDir()
	rootMismatch, err := os.OpenRoot(dirMismatch)
	if err != nil {
		t.Fatalf("OpenRoot: %v", err)
	}
	defer func() { _ = rootMismatch.Close() }()
	_, err = scmfetch.ExtractZip(bytes.NewReader(data), rootMismatch, scmfetch.ZipExtractOptions{
		Provider:       scm.AzureDevOps,
		Repo:           "org/proj/repo",
		StripTopDir:    true,
		ExpectedTopDir: "wrong-top",
		SubPath:        "templates/go",
		Limits:         defaultTestZipLimits(),
	})
	assertZipErrorKind(t, err, scmfetch.KindUnsupportedContent)
	assertDirEmpty(t, dirMismatch)

	// Multiple top-level directories must be rejected when StripTopDir is true.
	multi := buildTestZip(t, []testZipEntry{
		{name: "dir1/a.txt", body: []byte("a"), mode: 0o644},
		{name: "dir2/b.txt", body: []byte("b"), mode: 0o644},
	})
	dir2 := t.TempDir()
	root2, err := os.OpenRoot(dir2)
	if err != nil {
		t.Fatalf("OpenRoot: %v", err)
	}
	defer func() { _ = root2.Close() }()
	_, err = scmfetch.ExtractZip(bytes.NewReader(multi), root2, scmfetch.ZipExtractOptions{
		Provider:    scm.AzureDevOps,
		Repo:        "org/proj/repo",
		StripTopDir: true,
		Limits:      defaultTestZipLimits(),
	})
	assertZipErrorKind(t, err, scmfetch.KindUnsupportedContent)
	assertDirEmpty(t, dir2)
}

func TestExtractZip_UnsafePathsZipSlip(t *testing.T) {
	badPaths := []struct {
		name string
		path string
	}{
		{"parent traversal", "../escape.txt"},
		{"nested traversal", "a/../../escape.txt"},
		{"absolute unix", "/etc/passwd"},
		{"windows drive relative", "C:evil.txt"},
		{"windows drive abs", "C:/evil.txt"},
		{"windows drive lower", "d:evil.txt"},
		{"backslash", `a\b.txt`},
		{"nul byte", "a\x00b.txt"},
		{"dot segment", "./a.txt"},
		{"double slash", "a//b.txt"},
	}

	for _, tc := range badPaths {
		t.Run(tc.name, func(t *testing.T) {
			data := buildTestZip(t, []testZipEntry{
				{name: "good.txt", body: []byte("ok"), mode: 0o644},
				{name: "sub/new.txt", body: []byte("should-never-be-written"), mode: 0o644},
				{name: tc.path, body: []byte("evil"), mode: 0o644},
			})
			dir := t.TempDir()
			// Plant a pre-existing file and pre-existing subdir to verify the
			// pre-pass rejects unsafe paths before writing anything into dst.
			if err := os.WriteFile(filepath.Join(dir, "keep.txt"), []byte("keep"), 0o644); err != nil {
				t.Fatalf("write keep.txt: %v", err)
			}
			if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
				t.Fatalf("mkdir sub: %v", err)
			}
			root, err := os.OpenRoot(dir)
			if err != nil {
				t.Fatalf("OpenRoot: %v", err)
			}
			defer func() { _ = root.Close() }()

			_, err = scmfetch.ExtractZip(bytes.NewReader(data), root, scmfetch.ZipExtractOptions{
				Provider: scm.AzureDevOps,
				Repo:     "org/proj/repo",
				Limits:   defaultTestZipLimits(),
			})
			assertZipErrorKind(t, err, scmfetch.KindUnsupportedContent)

			if _, statErr := os.Stat(filepath.Join(dir, "good.txt")); !os.IsNotExist(statErr) {
				t.Errorf("good.txt should never have been written")
			}
			if _, statErr := os.Stat(filepath.Join(dir, "sub", "new.txt")); !os.IsNotExist(statErr) {
				t.Errorf("sub/new.txt inside pre-existing subdir should never have been written")
			}
			if _, statErr := os.Stat(filepath.Join(dir, "keep.txt")); statErr != nil {
				t.Errorf("pre-existing keep.txt was removed: %v", statErr)
			}
		})
	}
}

func TestExtractZip_DuplicateNames(t *testing.T) {
	data := buildTestZip(t, []testZipEntry{
		{name: "first.txt", body: []byte("1"), mode: 0o644},
		{name: "dup.txt", body: []byte("v1"), mode: 0o644},
		{name: "dup.txt", body: []byte("v2"), mode: 0o644},
	})
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatalf("OpenRoot: %v", err)
	}
	defer func() { _ = root.Close() }()

	_, err = scmfetch.ExtractZip(bytes.NewReader(data), root, scmfetch.ZipExtractOptions{
		Provider: scm.AzureDevOps,
		Repo:     "org/proj/repo",
		Limits:   defaultTestZipLimits(),
	})
	assertZipErrorKind(t, err, scmfetch.KindUnsupportedContent)
	assertDirEmpty(t, dir)
}

func TestExtractZip_SymlinksDevicesEncrypted(t *testing.T) {
	t.Run("symlink skip vs reject", func(t *testing.T) {
		data := buildTestZip(t, []testZipEntry{
			{name: "a.txt", body: []byte("ok"), mode: 0o644},
			{name: "link", body: []byte("a.txt"), mode: fs.ModeSymlink | 0o777, rawMode: true},
		})

		// PolicySkip
		dir1 := t.TempDir()
		root1, err := os.OpenRoot(dir1)
		if err != nil {
			t.Fatalf("OpenRoot: %v", err)
		}
		defer func() { _ = root1.Close() }()
		lim := defaultTestZipLimits()
		lim.OnSymlink = scmfetch.PolicySkip
		res, err := scmfetch.ExtractZip(bytes.NewReader(data), root1, scmfetch.ZipExtractOptions{
			Provider: scm.AzureDevOps,
			Repo:     "org/proj/repo",
			Limits:   lim,
		})
		if err != nil {
			t.Fatalf("ExtractZip(PolicySkip): %v", err)
		}
		if res.Files != 1 || res.Skipped.Symlinks != 1 {
			t.Errorf("got Files=%d Skipped.Symlinks=%d, want 1, 1", res.Files, res.Skipped.Symlinks)
		}
		if _, err := os.Lstat(filepath.Join(dir1, "link")); !os.IsNotExist(err) {
			t.Errorf("symlink should not be created")
		}

		// PolicyReject
		dir2 := t.TempDir()
		root2, err := os.OpenRoot(dir2)
		if err != nil {
			t.Fatalf("OpenRoot: %v", err)
		}
		defer func() { _ = root2.Close() }()
		lim.OnSymlink = scmfetch.PolicyReject
		_, err = scmfetch.ExtractZip(bytes.NewReader(data), root2, scmfetch.ZipExtractOptions{
			Provider: scm.AzureDevOps,
			Repo:     "org/proj/repo",
			Limits:   lim,
		})
		assertZipErrorKind(t, err, scmfetch.KindUnsupportedContent)
		assertDirEmpty(t, dir2)
	})

	t.Run("device and FIFO refused", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			mode fs.FileMode
		}{
			{"fifo", fs.ModeNamedPipe | 0o644},
			{"char device", fs.ModeDevice | fs.ModeCharDevice | 0o644},
			{"block device", fs.ModeDevice | 0o644},
			{"socket", fs.ModeSocket | 0o644},
		} {
			t.Run(tc.name, func(t *testing.T) {
				data := buildTestZip(t, []testZipEntry{
					{name: "dev", mode: tc.mode, rawMode: true},
				})
				dir := t.TempDir()
				root, err := os.OpenRoot(dir)
				if err != nil {
					t.Fatalf("OpenRoot: %v", err)
				}
				defer func() { _ = root.Close() }()
				_, err = scmfetch.ExtractZip(bytes.NewReader(data), root, scmfetch.ZipExtractOptions{
					Provider: scm.AzureDevOps,
					Repo:     "org/proj/repo",
					Limits:   defaultTestZipLimits(),
				})
				assertZipErrorKind(t, err, scmfetch.KindUnsupportedContent)
			})
		}
	})

	t.Run("encrypted entry refused", func(t *testing.T) {
		data := buildTestZip(t, []testZipEntry{
			{name: "secret.txt", body: []byte("encrypted"), mode: 0o644, flags: 0x1},
		})
		dir := t.TempDir()
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatalf("OpenRoot: %v", err)
		}
		defer func() { _ = root.Close() }()
		_, err = scmfetch.ExtractZip(bytes.NewReader(data), root, scmfetch.ZipExtractOptions{
			Provider: scm.AzureDevOps,
			Repo:     "org/proj/repo",
			Limits:   defaultTestZipLimits(),
		})
		assertZipErrorKind(t, err, scmfetch.KindUnsupportedContent)
	})
}

func TestExtractZip_ZipBombRatioProtection(t *testing.T) {
	// 4 MiB of zeros compresses to ~4 KiB (~1000:1 ratio), well within
	// MaxUnpacked (16 MiB) and MaxTotal (16 MiB) and MaxFileBytes (16 MiB),
	// so ONLY the compression-ratio zip-bomb guard catches it.
	zeros := make([]byte, 4<<20)
	data := buildTestZip(t, []testZipEntry{
		{name: "ok.txt", body: []byte("small"), mode: 0o644},
		{name: "bomb.bin", body: zeros, mode: 0o644},
	})
	if len(data) > 32<<10 {
		t.Fatalf("expected highly compressed zip bomb, got %d bytes", len(data))
	}

	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatalf("OpenRoot: %v", err)
	}
	defer func() { _ = root.Close() }()

	lim := scmfetch.Limits{
		MaxFiles:     100,
		MaxNameBytes: 4096,
		MaxFileBytes: 16 << 20,
		MaxTotal:     16 << 20,
		MaxDownload:  4 << 20,
		MaxUnpacked:  16 << 20,
	}
	_, err = scmfetch.ExtractZip(bytes.NewReader(data), root, scmfetch.ZipExtractOptions{
		Provider: scm.AzureDevOps,
		Repo:     "org/proj/repo",
		Limits:   lim,
		MaxRatio: 100,
	})
	assertZipErrorKind(t, err, scmfetch.KindTooLarge)
	if !strings.Contains(err.Error(), "decompression ratio") {
		t.Errorf("error = %q, want mention of decompression ratio", err.Error())
	}
	assertDirEmpty(t, dir)
}

func TestExtractZip_HeaderSizeLie(t *testing.T) {
	// Build a valid zip with a 200 KiB payload, then patch BOTH the local file
	// header and central directory uncompressed-size fields down to 16 bytes so
	// header pre-checks pass while mid-stream decompression catches the lie.
	payload := bytes.Repeat([]byte("A1B2C3D4E5F6G7H8"), 12800) // 200 KiB
	data := buildTestZip(t, []testZipEntry{
		{name: "lie.txt", body: payload, mode: 0o644},
	})

	patched := append([]byte(nil), data...)
	// Patch local file header (signature PK\x03\x04, uncompressed size at offset 22).
	if !bytes.HasPrefix(patched, []byte{0x50, 0x4b, 0x03, 0x04}) {
		t.Fatalf("unexpected local file header signature")
	}
	binary.LittleEndian.PutUint32(patched[22:26], 16)
	// Patch central directory header (signature PK\x01\x02, uncompressed size at offset +24).
	cdIdx := bytes.Index(patched, []byte{0x50, 0x4b, 0x01, 0x02})
	if cdIdx < 0 {
		t.Fatalf("central directory header not found")
	}
	binary.LittleEndian.PutUint32(patched[cdIdx+24:cdIdx+28], 16)

	// Case 1: Header lies downward (claims 16 bytes, deflate stream emits 200 KiB)
	// with MaxFileBytes = 1024 so the header pre-check passes. archive/zip aborts
	// mid-stream with ErrFormat -> KindUpstream and cleans up partial output.
	t.Run("archive/zip rejects forged small header mid-stream", func(t *testing.T) {
		dir := t.TempDir()
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatalf("OpenRoot: %v", err)
		}
		defer func() { _ = root.Close() }()

		lim := defaultTestZipLimits()
		lim.MaxFileBytes = 1024
		_, err = scmfetch.ExtractZip(bytes.NewReader(patched), root, scmfetch.ZipExtractOptions{
			Provider: scm.AzureDevOps,
			Repo:     "org/proj/repo",
			Limits:   lim,
		})
		assertZipErrorKind(t, err, scmfetch.KindUpstream)
		assertDirEmpty(t, dir)
	})

	// Case 2: Header lies upward (claims 200 KiB while stream is only 16 bytes).
	t.Run("mismatched upward header size rejected as upstream", func(t *testing.T) {
		small := buildTestZip(t, []testZipEntry{
			{name: "short.txt", body: []byte("0123456789abcdef"), mode: 0o644},
		})
		upPatched := append([]byte(nil), small...)
		binary.LittleEndian.PutUint32(upPatched[22:26], 4096)
		cd := bytes.Index(upPatched, []byte{0x50, 0x4b, 0x01, 0x02})
		if cd < 0 {
			t.Fatalf("central directory header not found")
		}
		binary.LittleEndian.PutUint32(upPatched[cd+24:cd+28], 4096)

		dir := t.TempDir()
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatalf("OpenRoot: %v", err)
		}
		defer func() { _ = root.Close() }()

		lim := defaultTestZipLimits()
		_, err = scmfetch.ExtractZip(bytes.NewReader(upPatched), root, scmfetch.ZipExtractOptions{
			Provider: scm.AzureDevOps,
			Repo:     "org/proj/repo",
			Limits:   lim,
		})
		assertZipErrorKind(t, err, scmfetch.KindUpstream)
		assertDirEmpty(t, dir)
	})

	// Case 3: Header declares a size exceeding MaxFileBytes -> rejected before
	// decompressing as KindTooLarge.
	t.Run("oversized declared header rejected as too_large", func(t *testing.T) {
		dir := t.TempDir()
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatalf("OpenRoot: %v", err)
		}
		defer func() { _ = root.Close() }()

		lim := defaultTestZipLimits()
		lim.MaxFileBytes = 1024
		_, err = scmfetch.ExtractZip(bytes.NewReader(data), root, scmfetch.ZipExtractOptions{
			Provider: scm.AzureDevOps,
			Repo:     "org/proj/repo",
			Limits:   lim,
		})
		assertZipErrorKind(t, err, scmfetch.KindTooLarge)
		assertDirEmpty(t, dir)
	})
}

func TestExtractZip_LimitsAndSpillToTempFile(t *testing.T) {
	t.Run("MaxDownload exceeded", func(t *testing.T) {
		data := buildTestZip(t, []testZipEntry{
			{name: "a.txt", body: bytes.Repeat([]byte("xyz"), 1000), mode: 0o644},
		})
		dir := t.TempDir()
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatalf("OpenRoot: %v", err)
		}
		defer func() { _ = root.Close() }()

		lim := defaultTestZipLimits()
		lim.MaxDownload = 64
		_, err = scmfetch.ExtractZip(bytes.NewReader(data), root, scmfetch.ZipExtractOptions{
			Provider: scm.AzureDevOps,
			Repo:     "org/proj/repo",
			Limits:   lim,
		})
		assertZipErrorKind(t, err, scmfetch.KindTooLarge)
	})

	t.Run("MaxFiles exceeded", func(t *testing.T) {
		data := buildTestZip(t, []testZipEntry{
			{name: "1.txt", body: []byte("1"), mode: 0o644},
			{name: "2.txt", body: []byte("2"), mode: 0o644},
			{name: "3.txt", body: []byte("3"), mode: 0o644},
		})
		dir := t.TempDir()
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatalf("OpenRoot: %v", err)
		}
		defer func() { _ = root.Close() }()

		lim := defaultTestZipLimits()
		lim.MaxFiles = 2
		_, err = scmfetch.ExtractZip(bytes.NewReader(data), root, scmfetch.ZipExtractOptions{
			Provider: scm.AzureDevOps,
			Repo:     "org/proj/repo",
			Limits:   lim,
		})
		assertZipErrorKind(t, err, scmfetch.KindTooLarge)
		assertDirEmpty(t, dir)
	})

	t.Run("MaxTotal exceeded", func(t *testing.T) {
		data := buildTestZip(t, []testZipEntry{
			{name: "1.txt", body: bytes.Repeat([]byte("a"), 600), mode: 0o644},
			{name: "2.txt", body: bytes.Repeat([]byte("b"), 600), mode: 0o644},
		})
		dir := t.TempDir()
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatalf("OpenRoot: %v", err)
		}
		defer func() { _ = root.Close() }()

		lim := defaultTestZipLimits()
		lim.MaxTotal = 1000
		_, err = scmfetch.ExtractZip(bytes.NewReader(data), root, scmfetch.ZipExtractOptions{
			Provider: scm.AzureDevOps,
			Repo:     "org/proj/repo",
			Limits:   lim,
		})
		assertZipErrorKind(t, err, scmfetch.KindTooLarge)
		assertDirEmpty(t, dir)
	})

	t.Run("spills to private temp file when exceeding 4 MiB memory cap", func(t *testing.T) {
		// Store (uncompressed) a 4.5 MiB payload so the zip stream exceeds the
		// 4 MiB in-memory cap and exercises the private temp-file spill path.
		payload := make([]byte, (4<<20)+(512<<10))
		for i := range payload {
			payload[i] = byte(i % 251)
		}
		data := buildTestZip(t, []testZipEntry{
			{name: "big.bin", body: payload, mode: 0o644, useStore: true},
		})
		dir := t.TempDir()
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatalf("OpenRoot: %v", err)
		}
		defer func() { _ = root.Close() }()

		lim := scmfetch.Limits{
			MaxFiles:     10,
			MaxNameBytes: 4096,
			MaxFileBytes: 8 << 20,
			MaxTotal:     8 << 20,
			MaxDownload:  8 << 20,
			MaxUnpacked:  8 << 20,
		}
		res, err := scmfetch.ExtractZip(bytes.NewReader(data), root, scmfetch.ZipExtractOptions{
			Provider: scm.AzureDevOps,
			Repo:     "org/proj/repo",
			Limits:   lim,
		})
		if err != nil {
			t.Fatalf("ExtractZip spill path: %v", err)
		}
		if res.Files != 1 || res.Bytes != int64(len(payload)) {
			t.Errorf("got Files=%d Bytes=%d, want 1, %d", res.Files, res.Bytes, len(payload))
		}
	})
}

func TestExtractZip_TreeVerification(t *testing.T) {
	t.Run("blob SHA mismatch rejected and cleaned up", func(t *testing.T) {
		data := buildTestZip(t, []testZipEntry{
			{name: "a.txt", body: []byte("tampered"), mode: 0o644},
		})
		dir := t.TempDir()
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatalf("OpenRoot: %v", err)
		}
		defer func() { _ = root.Close() }()

		tree := &scmfetch.Tree{
			Files: []scmfetch.File{
				{Path: "a.txt", Mode: 0o644, Size: -1, BlobSHA: testGitBlobSHA([]byte("expected"))},
			},
		}
		_, err = scmfetch.ExtractZip(bytes.NewReader(data), root, scmfetch.ZipExtractOptions{
			Provider: scm.AzureDevOps,
			Repo:     "org/proj/repo",
			Tree:     tree,
			Limits:   defaultTestZipLimits(),
		})
		assertZipErrorKind(t, err, scmfetch.KindUpstream)
		assertDirEmpty(t, dir)
	})

	t.Run("extra unlisted file rejected and cleaned up", func(t *testing.T) {
		data := buildTestZip(t, []testZipEntry{
			{name: "a.txt", body: []byte("ok"), mode: 0o644},
			{name: "extra.txt", body: []byte("unlisted"), mode: 0o644},
		})
		dir := t.TempDir()
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatalf("OpenRoot: %v", err)
		}
		defer func() { _ = root.Close() }()

		tree := &scmfetch.Tree{
			Files: []scmfetch.File{
				{Path: "a.txt", Mode: 0o644, Size: -1, BlobSHA: testGitBlobSHA([]byte("ok"))},
			},
		}
		_, err = scmfetch.ExtractZip(bytes.NewReader(data), root, scmfetch.ZipExtractOptions{
			Provider: scm.AzureDevOps,
			Repo:     "org/proj/repo",
			Tree:     tree,
			Limits:   defaultTestZipLimits(),
		})
		assertZipErrorKind(t, err, scmfetch.KindUpstream)
		assertDirEmpty(t, dir)
	})

	t.Run("missing tree file counted as ExportIgnored", func(t *testing.T) {
		data := buildTestZip(t, []testZipEntry{
			{name: "a.txt", body: []byte("ok"), mode: 0o644},
		})
		dir := t.TempDir()
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatalf("OpenRoot: %v", err)
		}
		defer func() { _ = root.Close() }()

		tree := &scmfetch.Tree{
			Files: []scmfetch.File{
				{Path: "a.txt", Mode: 0o644, Size: -1, BlobSHA: testGitBlobSHA([]byte("ok"))},
				{Path: "ignored.txt", Mode: 0o644, Size: -1, BlobSHA: testGitBlobSHA([]byte("x"))},
			},
		}
		res, err := scmfetch.ExtractZip(bytes.NewReader(data), root, scmfetch.ZipExtractOptions{
			Provider: scm.AzureDevOps,
			Repo:     "org/proj/repo",
			Tree:     tree,
			Limits:   defaultTestZipLimits(),
		})
		if err != nil {
			t.Fatalf("ExtractZip: %v", err)
		}
		if res.Skipped.ExportIgnored != 1 {
			t.Errorf("Skipped.ExportIgnored = %d, want 1", res.Skipped.ExportIgnored)
		}
	})

	t.Run("missing tree file fails with KindUpstream when RequireAllTreeFiles is set", func(t *testing.T) {
		data := buildTestZip(t, []testZipEntry{
			{name: "a.txt", body: []byte("ok"), mode: 0o644},
		})
		dir := t.TempDir()
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatalf("OpenRoot: %v", err)
		}
		defer func() { _ = root.Close() }()

		tree := &scmfetch.Tree{
			Files: []scmfetch.File{
				{Path: "a.txt", Mode: 0o644, Size: -1, BlobSHA: testGitBlobSHA([]byte("ok"))},
				{Path: "missing.txt", Mode: 0o644, Size: -1, BlobSHA: testGitBlobSHA([]byte("x"))},
			},
		}
		_, err = scmfetch.ExtractZip(bytes.NewReader(data), root, scmfetch.ZipExtractOptions{
			Provider:            scm.AzureDevOps,
			Repo:                "org/proj/repo",
			Tree:                tree,
			RequireAllTreeFiles: true,
			Limits:              defaultTestZipLimits(),
		})
		assertZipErrorKind(t, err, scmfetch.KindUpstream)
		assertDirEmpty(t, dir)
	})
}

func TestExtractZip_EntryFloodGuard(t *testing.T) {
	// With MaxFiles=1, the entry-count flood ceiling is 8*1+1024 = 1032.
	entries := make([]testZipEntry, 1033)
	for i := range entries {
		entries[i] = testZipEntry{name: fmt.Sprintf("f%04d.txt", i), body: nil, useStore: true}
	}
	data := buildTestZip(t, entries)

	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatalf("OpenRoot: %v", err)
	}
	defer func() { _ = root.Close() }()

	lim := defaultTestZipLimits()
	lim.MaxFiles = 1
	_, err = scmfetch.ExtractZip(bytes.NewReader(data), root, scmfetch.ZipExtractOptions{
		Provider: scm.AzureDevOps,
		Repo:     "org/proj/repo",
		Limits:   lim,
	})
	assertZipErrorKind(t, err, scmfetch.KindTooLarge)
	if !strings.Contains(err.Error(), "entry count") {
		t.Errorf("error = %q, want mention of entry count", err.Error())
	}
	assertDirEmpty(t, dir)
}

func assertZipErrorKind(t *testing.T, err error, want scmfetch.Kind) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error with kind %q, got nil", want)
	}
	var se *scmfetch.Error
	if !errors.As(err, &se) {
		t.Fatalf("expected *scmfetch.Error, got %T: %v", err, err)
	}
	if se.Kind != want {
		t.Fatalf("Error.Kind = %q, want %q (err: %v)", se.Kind, want, err)
	}
}

func assertDirEmpty(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir(%q): %v", dir, err)
	}
	if len(entries) != 0 {
		names := make([]string, len(entries))
		for i, e := range entries {
			names[i] = e.Name()
		}
		t.Errorf("expected empty dir %q, found %v", dir, names)
	}
}

type hookReader struct {
	r         io.Reader
	totalRead int64
	threshold int64
	fired     bool
	onCross   func()
}

func (h *hookReader) Read(p []byte) (int, error) {
	n, err := h.r.Read(p)
	h.totalRead += int64(n)
	if !h.fired && h.totalRead >= h.threshold {
		h.fired = true
		if h.onCross != nil {
			h.onCross()
		}
	}
	return n, err
}

func TestExtractZip_SpillTempDirPermissionsAndCleanup(t *testing.T) {
	// 4.5 MiB stored payload forces bufferZipStream to spill past the 4 MiB RAM cap.
	payload := make([]byte, (4<<20)+(512<<10))
	for i := range payload {
		payload[i] = byte(i % 251)
	}
	data := buildTestZip(t, []testZipEntry{
		{name: "big.bin", body: payload, mode: 0o644, useStore: true},
	})

	t.Run("success creates 0700 dir and 0600 file and removes temp dir on return", func(t *testing.T) {
		customTmp := t.TempDir()
		t.Setenv("TMPDIR", customTmp)

		var sawSpillDir, sawSpillFile bool
		// Trigger once the spill has started (> 4 MiB + 64 KiB read).
		hr := &hookReader{
			r:         bytes.NewReader(data),
			threshold: (4 << 20) + (64 << 10),
			onCross: func() {
				entries, err := os.ReadDir(customTmp)
				if err != nil {
					return
				}
				for _, e := range entries {
					if !strings.HasPrefix(e.Name(), "scion-zip-") {
						continue
					}
					sawSpillDir = true
					dPath := filepath.Join(customTmp, e.Name())
					if runtime.GOOS != "windows" {
						if info, statErr := os.Stat(dPath); statErr == nil && info.Mode().Perm() != 0o700 {
							t.Errorf("spill dir mode = %o, want 0700", info.Mode().Perm())
						}
					}
					files, _ := os.ReadDir(dPath)
					for _, fe := range files {
						sawSpillFile = true
						if runtime.GOOS != "windows" {
							if info, statErr := os.Stat(filepath.Join(dPath, fe.Name())); statErr == nil && info.Mode().Perm() != 0o600 {
								t.Errorf("spill file mode = %o, want 0600", info.Mode().Perm())
							}
						}
					}
				}
			},
		}

		dstDir := t.TempDir()
		root, err := os.OpenRoot(dstDir)
		if err != nil {
			t.Fatalf("OpenRoot: %v", err)
		}
		defer func() { _ = root.Close() }()

		lim := scmfetch.Limits{
			MaxFiles:     10,
			MaxNameBytes: 4096,
			MaxFileBytes: 8 << 20,
			MaxTotal:     8 << 20,
			MaxDownload:  8 << 20,
			MaxUnpacked:  8 << 20,
		}
		res, err := scmfetch.ExtractZip(hr, root, scmfetch.ZipExtractOptions{
			Provider: scm.AzureDevOps,
			Repo:     "org/proj/repo",
			Limits:   lim,
		})
		if err != nil {
			t.Fatalf("ExtractZip: %v", err)
		}
		if res.Files != 1 {
			t.Fatalf("Files = %d, want 1", res.Files)
		}
		if !sawSpillDir || !sawSpillFile {
			t.Errorf("expected spill dir & file to be created during read (sawDir=%v sawFile=%v)", sawSpillDir, sawSpillFile)
		}
		assertDirEmpty(t, customTmp)
	})

	t.Run("mid-stream MaxDownload failure after spill removes temp dir", func(t *testing.T) {
		customTmp := t.TempDir()
		t.Setenv("TMPDIR", customTmp)

		dstDir := t.TempDir()
		root, err := os.OpenRoot(dstDir)
		if err != nil {
			t.Fatalf("OpenRoot: %v", err)
		}
		defer func() { _ = root.Close() }()

		lim := scmfetch.Limits{
			MaxFiles:     10,
			MaxNameBytes: 4096,
			MaxFileBytes: 8 << 20,
			MaxTotal:     8 << 20,
			MaxDownload:  (4 << 20) + (64 << 10), // exceeds 4 MiB RAM cap so spill starts, then fails mid-stream
			MaxUnpacked:  8 << 20,
		}
		_, err = scmfetch.ExtractZip(bytes.NewReader(data), root, scmfetch.ZipExtractOptions{
			Provider: scm.AzureDevOps,
			Repo:     "org/proj/repo",
			Limits:   lim,
		})
		assertZipErrorKind(t, err, scmfetch.KindTooLarge)
		assertDirEmpty(t, customTmp)
		assertDirEmpty(t, dstDir)
	})
}

func TestExtractZip_FileDirConflict(t *testing.T) {
	cases := []struct {
		name    string
		entries []testZipEntry
	}{
		{
			name: "file then nested file under same name",
			entries: []testZipEntry{
				{name: "a", body: []byte("file"), mode: 0o644},
				{name: "a/b.txt", body: []byte("nested"), mode: 0o644},
			},
		},
		{
			name: "nested file then file with parent dir name",
			entries: []testZipEntry{
				{name: "a/b.txt", body: []byte("nested"), mode: 0o644},
				{name: "a", body: []byte("file"), mode: 0o644},
			},
		},
		{
			name: "file then explicit dir with same name",
			entries: []testZipEntry{
				{name: "a", body: []byte("file"), mode: 0o644},
				{name: "a/", mode: fs.ModeDir | 0o755},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			data := buildTestZip(t, tc.entries)
			dir := t.TempDir()
			root, err := os.OpenRoot(dir)
			if err != nil {
				t.Fatalf("OpenRoot: %v", err)
			}
			defer func() { _ = root.Close() }()

			_, err = scmfetch.ExtractZip(bytes.NewReader(data), root, scmfetch.ZipExtractOptions{
				Provider: scm.AzureDevOps,
				Repo:     "org/proj/repo",
				Limits:   defaultTestZipLimits(),
			})
			assertZipErrorKind(t, err, scmfetch.KindUnsupportedContent)
			assertDirEmpty(t, dir)
		})
	}
}

func TestExtractZip_SkipSymlinkPaths(t *testing.T) {
	// Model Azure DevOps zip layout: symlink arrives with external_attr 0 (regular file)
	// whose body is the symlink target path.
	data := buildTestZip(t, []testZipEntry{
		{name: "a.txt", body: []byte("hello")},
		{name: "link", body: []byte("a.txt")}, // mode 0, just like ADO zip
	})
	tree := &scmfetch.Tree{
		Files: []scmfetch.File{
			{Path: "a.txt", Mode: 0o644, Size: -1, BlobSHA: testGitBlobSHA([]byte("hello"))},
		},
	}
	symlinks := map[string]struct{}{"link": {}}

	t.Run("PolicySkip skips listed symlink and passes tree verification", func(t *testing.T) {
		dir := t.TempDir()
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatalf("OpenRoot: %v", err)
		}
		defer func() { _ = root.Close() }()

		lim := defaultTestZipLimits()
		lim.OnSymlink = scmfetch.PolicySkip
		res, err := scmfetch.ExtractZip(bytes.NewReader(data), root, scmfetch.ZipExtractOptions{
			Provider:         scm.AzureDevOps,
			Repo:             "org/proj/repo",
			Tree:             tree,
			SkipSymlinkPaths: symlinks,
			Limits:           lim,
		})
		if err != nil {
			t.Fatalf("ExtractZip: %v", err)
		}
		if res.Files != 1 || res.Skipped.Symlinks != 1 {
			t.Errorf("got Files=%d Skipped.Symlinks=%d, want 1, 1", res.Files, res.Skipped.Symlinks)
		}
		if _, err := os.Lstat(filepath.Join(dir, "link")); !os.IsNotExist(err) {
			t.Errorf("listed symlink should not be written")
		}
	})

	t.Run("PolicyReject refuses listed symlink and cleans up", func(t *testing.T) {
		dir := t.TempDir()
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatalf("OpenRoot: %v", err)
		}
		defer func() { _ = root.Close() }()

		lim := defaultTestZipLimits()
		lim.OnSymlink = scmfetch.PolicyReject
		_, err = scmfetch.ExtractZip(bytes.NewReader(data), root, scmfetch.ZipExtractOptions{
			Provider:         scm.AzureDevOps,
			Repo:             "org/proj/repo",
			Tree:             tree,
			SkipSymlinkPaths: symlinks,
			Limits:           lim,
		})
		assertZipErrorKind(t, err, scmfetch.KindUnsupportedContent)
		assertDirEmpty(t, dir)
	})
}
