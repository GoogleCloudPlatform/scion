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

package scmfetch

import (
	"archive/zip"
	"bytes"
	"crypto/sha1" //nolint:gosec // git blob object IDs are SHA-1
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/scm"
	"github.com/GoogleCloudPlatform/scion/pkg/util/rootopen"
)

const (
	// DefaultMaxZipRatio is the default maximum decompressed-to-compressed
	// ratio allowed by ExtractZip before rejecting an archive as a zip bomb.
	DefaultMaxZipRatio int64 = 100

	// defaultZipMemoryCap is the maximum compressed zip size buffered in memory
	// before spilling to a private temporary file for random access.
	defaultZipMemoryCap int64 = 4 << 20 // 4 MiB

	// defaultZipRatioSlackBytes is the fixed unpacked-byte allowance added to
	// compressedBytes*MaxRatio so small highly compressible text files (for
	// example a few KiB of whitespace) do not trigger false zip-bomb rejections.
	defaultZipRatioSlackBytes int64 = 64 << 10 // 64 KiB
)

var (
	errZipDownloadLimit = errors.New("zip archive exceeds MaxDownload")
	errZipRatioLimit    = errors.New("zip archive exceeds decompression ratio limit")
)

// ZipExtractOptions configures ExtractZip for callers that supply a ZIP SCM
// archive stream (such as Azure DevOps items?$format=zip).
type ZipExtractOptions struct {
	// Provider optionally names the SCM provider on typed Errors.
	Provider scm.Provider
	// Repo is the repository slug included on typed Errors.
	Repo string
	// SubPath extracts entries under <SubPath> (or <top>/<SubPath> when
	// StripTopDir is true).
	SubPath string
	// StripTopDir, when true, requires a single top-level directory (like
	// ExtractTarGz) and strips it before matching SubPath. When false, entries
	// are rooted directly at the archive root (as in Azure DevOps root zip downloads).
	StripTopDir bool
	// ExpectedTopDir, when non-empty and StripTopDir is true, requires the
	// stripped top-level directory name to match ExpectedTopDir exactly.
	ExpectedTopDir string
	// Tree, when non-nil and not truncated, is verified against the written
	// files and their git blob SHAs.
	Tree *Tree
	// RequireAllTreeFiles, when true and Tree is non-nil and not truncated,
	// fails with KindUpstream if any file listed in Tree.Files is missing from
	// the archive (instead of counting it as SkipCounts.ExportIgnored).
	RequireAllTreeFiles bool
	// SkipSymlinkPaths lists normalized destination-relative paths known from
	// the provider's tree listing to be symlinks. Providers whose zip archives
	// omit Unix mode bits (for example Azure DevOps with external_attr 0) pack
	// symlinks as regular files; matching entries are handled per
	// Limits.OnSymlink (skipped and counted in SkipCounts.Symlinks under
	// PolicySkip, or rejected under PolicyReject) without writing them or
	// failing tree verification.
	SkipSymlinkPaths map[string]struct{}
	// Limits bounds the download buffer, decompressed bytes, file sizes, and
	// file counts.
	Limits Limits
	// SkipEmptyDirs skips standalone directory entries (parent directories are
	// still created as needed when writing regular files).
	SkipEmptyDirs bool
	// DirMode is the permission mode used when creating directories; zero
	// defaults to 0o755.
	DirMode os.FileMode
	// Budget, when non-nil, enforces and updates cumulative file and byte
	// totals across multiple extraction calls.
	Budget *ExtractBudget
	// MaxRatio caps the cumulative decompressed-to-compressed ratio for
	// zip-bomb protection. Non-positive values default to DefaultMaxZipRatio.
	MaxRatio int64
}

// ExtractZip buffers a ZIP archive stream (bounded by opts.Limits.MaxDownload)
// into memory or a private temporary file for random access and extracts it
// into dst (*os.Root) with the same safety guarantees as ExtractTarGz:
//   - os.Root + O_EXCL file creation (no overwrites, no symlink traversal);
//   - strict path validation (refuses traversal, absolute, drive-letter,
//     backslash, NUL, and duplicate paths);
//   - symlinks handled per opts.Limits.OnSymlink; devices, FIFOs, sockets, and
//     encrypted entries refused;
//   - normalized 0644/0755 file modes;
//   - size, file-count, unpacked-byte, and compression-ratio (zip-bomb) limits
//     enforced on both headers and mid-stream (never trusting central-directory
//     sizes alone);
//   - pre-pass validation over all central-directory entries (names,
//     encryption, devices, symlinks, duplicates, and file/dir conflicts)
//     before creating any file or directory in dst;
//   - optional tree-subset and git blob SHA-1 verification against opts.Tree;
//   - removal of newly created top-level entries in dst on any mid-extraction
//     error (callers should pass a fresh empty dst).
func ExtractZip(r io.Reader, dst *os.Root, opts ZipExtractOptions) (ExtractResult, error) {
	l := opts.Limits.WithDefaults()
	prov := opts.Provider
	repo := opts.Repo

	if dst == nil {
		return ExtractResult{}, &Error{Kind: KindInvalidSource, Provider: prov, Repo: repo, Hint: "destination root is required"}
	}
	if l.MaxDownload <= 0 {
		return ExtractResult{}, &Error{Kind: KindTooLarge, Provider: prov, Repo: repo, Hint: "zip extraction requires a positive MaxDownload limit"}
	}
	if l.MaxUnpacked <= 0 {
		return ExtractResult{}, &Error{Kind: KindTooLarge, Provider: prov, Repo: repo, Hint: "zip extraction requires a positive MaxUnpacked limit"}
	}

	dirMode := opts.DirMode
	if dirMode == 0 {
		dirMode = 0o755
	}
	maxRatio := opts.MaxRatio
	if maxRatio <= 0 {
		maxRatio = DefaultMaxZipRatio
	}

	classifyReadErr := func(err error) error {
		if errors.Is(err, errZipDownloadLimit) {
			return &Error{Kind: KindTooLarge, Provider: prov, Repo: repo, Hint: "zip archive exceeds MaxDownload"}
		}
		if errors.Is(err, errZipRatioLimit) {
			return &Error{Kind: KindTooLarge, Provider: prov, Repo: repo, Hint: "zip archive exceeds decompression ratio limit"}
		}
		if errors.Is(err, errUnpackedLimit) {
			return &Error{Kind: KindTooLarge, Provider: prov, Repo: repo, Hint: "decompressed archive exceeds MaxUnpacked"}
		}
		var se *Error
		if errors.As(err, &se) {
			return se
		}
		return ClassifyRemoteFetchError(err, prov, repo, Credential{}, time.Now().UTC(), nil)
	}

	ra, compressedSize, cleanupBuf, err := bufferZipStream(r, l.MaxDownload, defaultZipMemoryCap)
	if cleanupBuf != nil {
		defer cleanupBuf()
	}
	if err != nil {
		return ExtractResult{}, classifyReadErr(err)
	}

	zr, err := zip.NewReader(ra, compressedSize)
	if err != nil {
		return ExtractResult{}, &Error{Kind: KindUpstream, Provider: prov, Repo: repo, Hint: "invalid zip archive", Err: err}
	}

	// Compute the effective unpacked-byte ceiling combining MaxUnpacked and the
	// compression-ratio zip-bomb guard.
	maxByRatio := safeMulAdd(compressedSize, maxRatio, defaultZipRatioSlackBytes)
	effectiveMaxUnpacked := l.MaxUnpacked
	ratioLimited := false
	if maxByRatio < effectiveMaxUnpacked {
		effectiveMaxUnpacked = maxByRatio
		ratioLimited = true
	}

	// Guard against central-directory entry-count floods before iterating.
	if l.MaxFiles > 0 && len(zr.File) > 8*l.MaxFiles+1024 {
		return ExtractResult{}, &Error{Kind: KindTooLarge, Provider: prov, Repo: repo, Hint: "zip archive exceeds entry count limit"}
	}

	preExisting := snapshotZipRootEntries(dst)
	fail := func(skipped SkipCounts, err error) (ExtractResult, error) {
		cleanupNewZipRootEntries(dst, preExisting)
		return ExtractResult{Skipped: skipped}, err
	}

	subPath := strings.Trim(opts.SubPath, "/")

	// Pre-pass: validate every entry name, entry type/flags, duplicates, and
	// file/directory conflicts over the central directory before writing a
	// single byte or directory into dst. Zip-slip and structural errors
	// therefore perform zero writes even if dst has pre-existing subdirectories.
	{
		var (
			preTop   string
			preFiles = make(map[string]struct{})
			preDirs  = make(map[string]struct{})
		)
		markPreAncestors := func(p string) error {
			for cur := path.Dir(p); cur != "." && cur != ""; cur = path.Dir(cur) {
				if _, isFile := preFiles[cur]; isFile {
					return &Error{Kind: KindUnsupportedContent, Provider: prov, Repo: repo, Hint: "archive contains conflicting file and directory paths"}
				}
				preDirs[cur] = struct{}{}
			}
			return nil
		}
		for _, zf := range zr.File {
			rel, inSub, err := parseZipEntryPath(zf.Name, subPath, opts.StripTopDir, opts.ExpectedTopDir, &preTop, prov, repo)
			if err != nil {
				return ExtractResult{}, err
			}
			if !inSub {
				continue
			}
			if zf.Flags&0x1 != 0 {
				return ExtractResult{}, &Error{Kind: KindUnsupportedContent, Provider: prov, Repo: repo, Hint: "zip archive contains encrypted entry"}
			}
			fmode := zf.Mode()
			if fmode&(os.ModeDevice|os.ModeCharDevice|os.ModeNamedPipe|os.ModeSocket) != 0 {
				return ExtractResult{}, &Error{Kind: KindUnsupportedContent, Provider: prov, Repo: repo, Hint: "archive contains a device, FIFO, or socket entry"}
			}
			if rel != "" && HasDotGitSegment(rel) {
				continue
			}
			_, listedSymlink := opts.SkipSymlinkPaths[rel]
			if fmode&os.ModeSymlink != 0 || listedSymlink {
				if l.OnSymlink == PolicyReject {
					return ExtractResult{}, &Error{Kind: KindUnsupportedContent, Provider: prov, Repo: repo, Hint: "archive contains a symlink"}
				}
				continue
			}
			isDir := fmode.IsDir() || strings.HasSuffix(zf.Name, "/")
			if !isDir && !fmode.IsRegular() {
				return ExtractResult{}, &Error{Kind: KindUnsupportedContent, Provider: prov, Repo: repo, Hint: "archive contains unsupported entry type"}
			}
			if rel == "" {
				if !isDir {
					return ExtractResult{}, &Error{Kind: KindUnsupportedContent, Provider: prov, Repo: repo, Hint: "archive top-level entry is not a directory"}
				}
				continue
			}
			if len(rel) > l.MaxNameBytes {
				return ExtractResult{}, &Error{Kind: KindTooLarge, Provider: prov, Repo: repo, Hint: "archive entry path exceeds MaxNameBytes"}
			}
			if isDir {
				if _, isFile := preFiles[rel]; isFile {
					return ExtractResult{}, &Error{Kind: KindUnsupportedContent, Provider: prov, Repo: repo, Hint: "archive contains conflicting file and directory paths"}
				}
				if err := markPreAncestors(rel); err != nil {
					return ExtractResult{}, err
				}
				preDirs[rel] = struct{}{}
				continue
			}
			if _, dup := preFiles[rel]; dup {
				return ExtractResult{}, &Error{Kind: KindUnsupportedContent, Provider: prov, Repo: repo, Hint: "archive contains duplicate file entry"}
			}
			if _, isDirConflict := preDirs[rel]; isDirConflict {
				return ExtractResult{}, &Error{Kind: KindUnsupportedContent, Provider: prov, Repo: repo, Hint: "archive contains conflicting file and directory paths"}
			}
			if err := markPreAncestors(rel); err != nil {
				return ExtractResult{}, err
			}
			preFiles[rel] = struct{}{}
		}
	}

	var (
		top           string
		found         bool
		dirs          int
		callFiles     int
		callWritten   int64
		totalUnpacked int64
		skipped       SkipCounts
		seenFiles     = make(map[string]struct{})
		seenDirs      = make(map[string]struct{})
		actualBlobs   = make(map[string]string)
	)
	markAncestors := func(p string) error {
		for cur := path.Dir(p); cur != "." && cur != ""; cur = path.Dir(cur) {
			if _, isFile := seenFiles[cur]; isFile {
				return &Error{Kind: KindUnsupportedContent, Provider: prov, Repo: repo, Hint: "archive contains conflicting file and directory paths"}
			}
			seenDirs[cur] = struct{}{}
		}
		return nil
	}
	budget := opts.Budget
	if budget == nil {
		budget = &ExtractBudget{}
	}

	for _, zf := range zr.File {
		rel, inSub, err := parseZipEntryPath(zf.Name, subPath, opts.StripTopDir, opts.ExpectedTopDir, &top, prov, repo)
		if err != nil {
			return fail(skipped, err)
		}
		if !inSub {
			continue
		}

		// Reject encrypted entries before inspecting or opening them.
		if zf.Flags&0x1 != 0 {
			return fail(skipped, &Error{Kind: KindUnsupportedContent, Provider: prov, Repo: repo, Hint: "zip archive contains encrypted entry"})
		}

		fmode := zf.Mode()
		// Devices, FIFOs, and sockets inside the fetched folder are always refused.
		if fmode&(os.ModeDevice|os.ModeCharDevice|os.ModeNamedPipe|os.ModeSocket) != 0 {
			return fail(skipped, &Error{Kind: KindUnsupportedContent, Provider: prov, Repo: repo, Hint: "archive contains a device, FIFO, or socket entry"})
		}

		if rel != "" && HasDotGitSegment(rel) {
			skipped.DotGit++
			continue
		}

		_, listedSymlink := opts.SkipSymlinkPaths[rel]
		if fmode&os.ModeSymlink != 0 || listedSymlink {
			if l.OnSymlink == PolicyReject {
				return fail(skipped, &Error{Kind: KindUnsupportedContent, Provider: prov, Repo: repo, Hint: "archive contains a symlink"})
			}
			skipped.Symlinks++
			continue
		}

		isDir := fmode.IsDir() || strings.HasSuffix(zf.Name, "/")
		if !isDir && !fmode.IsRegular() {
			return fail(skipped, &Error{Kind: KindUnsupportedContent, Provider: prov, Repo: repo, Hint: "archive contains unsupported entry type"})
		}

		found = true
		if rel == "" {
			if !isDir {
				return fail(skipped, &Error{Kind: KindUnsupportedContent, Provider: prov, Repo: repo, Hint: "archive top-level entry is not a directory"})
			}
			continue
		}
		if len(rel) > l.MaxNameBytes {
			return fail(skipped, &Error{Kind: KindTooLarge, Provider: prov, Repo: repo, Hint: "archive entry path exceeds MaxNameBytes"})
		}

		if isDir {
			if _, isFile := seenFiles[rel]; isFile {
				return fail(skipped, &Error{Kind: KindUnsupportedContent, Provider: prov, Repo: repo, Hint: "archive contains conflicting file and directory paths"})
			}
			if err := markAncestors(rel); err != nil {
				return fail(skipped, err)
			}
			seenDirs[rel] = struct{}{}
			if opts.SkipEmptyDirs {
				continue
			}
			dirs++
			if l.MaxFiles > 0 && dirs > 4*l.MaxFiles {
				return fail(skipped, &Error{Kind: KindTooLarge, Provider: prov, Repo: repo, Hint: "archive exceeds directory limit"})
			}
			d, err := rootopen.MkdirAll(dst, rel, uint32(dirMode))
			if err != nil {
				return fail(skipped, err)
			}
			_ = d.Close()
			continue
		}

		if _, dup := seenFiles[rel]; dup {
			return fail(skipped, &Error{Kind: KindUnsupportedContent, Provider: prov, Repo: repo, Hint: "archive contains duplicate file entry"})
		}
		if _, isDirConflict := seenDirs[rel]; isDirConflict {
			return fail(skipped, &Error{Kind: KindUnsupportedContent, Provider: prov, Repo: repo, Hint: "archive contains conflicting file and directory paths"})
		}
		if err := markAncestors(rel); err != nil {
			return fail(skipped, err)
		}
		seenFiles[rel] = struct{}{}

		// Pre-check declared central-directory sizes, while still enforcing
		// every limit mid-stream below because central-directory sizes can lie
		// (zip64 lies, forged headers).
		if zf.UncompressedSize64 > math.MaxInt64 {
			return fail(skipped, &Error{Kind: KindTooLarge, Provider: prov, Repo: repo, Hint: "archive file exceeds MaxFileBytes"})
		}
		declaredSize := int64(zf.UncompressedSize64)
		if l.MaxFileBytes > 0 && declaredSize > l.MaxFileBytes {
			return fail(skipped, &Error{Kind: KindTooLarge, Provider: prov, Repo: repo, Hint: "archive file exceeds MaxFileBytes"})
		}
		if l.MaxFiles > 0 && budget.Files+1 > l.MaxFiles {
			return fail(skipped, &Error{Kind: KindTooLarge, Provider: prov, Repo: repo, Hint: "archive exceeds MaxFiles"})
		}
		if l.MaxTotal > 0 && declaredSize > l.MaxTotal-budget.Bytes {
			return fail(skipped, &Error{Kind: KindTooLarge, Provider: prov, Repo: repo, Hint: "extracted files exceed MaxTotal"})
		}
		if declaredSize > effectiveMaxUnpacked-totalUnpacked {
			if ratioLimited && totalUnpacked+declaredSize <= l.MaxUnpacked {
				return fail(skipped, &Error{Kind: KindTooLarge, Provider: prov, Repo: repo, Hint: "zip archive exceeds decompression ratio limit"})
			}
			return fail(skipped, &Error{Kind: KindTooLarge, Provider: prov, Repo: repo, Hint: "decompressed archive exceeds MaxUnpacked"})
		}

		rc, err := zf.Open()
		if err != nil {
			if errors.Is(err, zip.ErrAlgorithm) {
				return fail(skipped, &Error{Kind: KindUnsupportedContent, Provider: prov, Repo: repo, Hint: "zip archive uses unsupported compression method", Err: err})
			}
			return fail(skipped, &Error{Kind: KindUpstream, Provider: prov, Repo: repo, Hint: "invalid zip entry", Err: err})
		}

		if dir := path.Dir(rel); dir != "." && dir != "" {
			d, err := rootopen.MkdirAll(dst, dir, uint32(dirMode))
			if err != nil {
				_ = rc.Close()
				return fail(skipped, err)
			}
			_ = d.Close()
		}

		mode := NormalizeArchiveMode(int64(fmode.Perm()))
		f, err := rootopen.OpenFileForWrite(dst, rel, uint32(mode), false)
		if err != nil {
			_ = rc.Close()
			if errors.Is(err, os.ErrExist) {
				return fail(skipped, &Error{Kind: KindUnsupportedContent, Provider: prov, Repo: repo, Hint: "archive contains conflicting or duplicate entry"})
			}
			return fail(skipped, fmt.Errorf("create extracted file %q: %w", rel, err))
		}
		// Apply the normalized mode independent of process umask.
		if err := f.Chmod(mode); err != nil { //winsec:not-protection normalize extracted file mode to 0644/0755
			_ = f.Close()
			_ = rc.Close()
			return fail(skipped, err)
		}

		// Compute the strictest mid-stream byte cap for this entry so zip64
		// lies and zip bombs abort immediately during decompression.
		remainingUnpacked := effectiveMaxUnpacked - totalUnpacked
		unpackedErr := errUnpackedLimit
		if ratioLimited {
			unpackedErr = errZipRatioLimit
		}
		entryCap := remainingUnpacked
		entryCapErr := unpackedErr
		if l.MaxFileBytes > 0 && l.MaxFileBytes < entryCap {
			entryCap = l.MaxFileBytes
			entryCapErr = &Error{Kind: KindTooLarge, Provider: prov, Repo: repo, Hint: "archive file exceeds MaxFileBytes"}
		}
		if l.MaxTotal > 0 {
			remTotal := l.MaxTotal - budget.Bytes
			if remTotal < entryCap {
				entryCap = remTotal
				entryCapErr = &Error{Kind: KindTooLarge, Provider: prov, Repo: repo, Hint: "extracted files exceed MaxTotal"}
			}
		}

		capR := &StreamCapReader{
			R:           rc,
			Remaining:   entryCap,
			TooLargeErr: entryCapErr,
		}

		var dstWriter io.Writer = f
		var blobHash interface {
			io.Writer
			Sum([]byte) []byte
		}
		if opts.Tree != nil && !opts.Tree.Truncated {
			h := sha1.New() //nolint:gosec // git blob object IDs are SHA-1
			_, _ = fmt.Fprintf(h, "blob %d\x00", declaredSize)
			dstWriter = io.MultiWriter(f, h)
			blobHash = h
		}

		n, copyErr := io.Copy(dstWriter, capR)
		closeFileErr := f.Close()
		closeEntryErr := rc.Close()

		budget.Files++
		budget.Bytes += n
		callFiles++
		callWritten += n
		totalUnpacked += n

		if copyErr != nil {
			if errors.Is(copyErr, zip.ErrChecksum) || errors.Is(copyErr, zip.ErrFormat) || errors.Is(copyErr, io.ErrUnexpectedEOF) {
				return fail(skipped, &Error{Kind: KindUpstream, Provider: prov, Repo: repo, Hint: "corrupt zip entry", Err: copyErr})
			}
			return fail(skipped, classifyReadErr(copyErr))
		}
		if closeEntryErr != nil {
			return fail(skipped, &Error{Kind: KindUpstream, Provider: prov, Repo: repo, Hint: "corrupt zip entry", Err: closeEntryErr})
		}
		if closeFileErr != nil {
			return fail(skipped, closeFileErr)
		}
		// Reject zip64/header size lies where actual decompressed length does
		// not match the central-directory declaration.
		if n != declaredSize {
			return fail(skipped, &Error{Kind: KindUpstream, Provider: prov, Repo: repo, Hint: "zip entry size does not match header"})
		}
		if blobHash != nil {
			actualBlobs[rel] = hex.EncodeToString(blobHash.Sum(nil))
		}
	}

	// An empty repository at root with an empty expected tree is valid; a
	// missing sub-path or empty zip when files were expected is not found.
	if !found && (subPath != "" || opts.StripTopDir || (opts.Tree != nil && len(opts.Tree.Files) > 0)) {
		return fail(skipped, &Error{Kind: KindNotFound, Provider: prov, Repo: repo, Hint: "source folder not found in archive"})
	}

	if opts.Tree != nil && !opts.Tree.Truncated {
		expected := make(map[string]File, len(opts.Tree.Files))
		for _, tf := range opts.Tree.Files {
			expected[tf.Path] = tf
		}
		for rel, gotSHA := range actualBlobs {
			tf, ok := expected[rel]
			if !ok {
				return fail(skipped, &Error{Kind: KindUpstream, Provider: prov, Repo: repo, Hint: "archive contains file not listed in git tree"})
			}
			if tf.BlobSHA != "" && !strings.EqualFold(gotSHA, tf.BlobSHA) {
				return fail(skipped, &Error{Kind: KindUpstream, Provider: prov, Repo: repo, Hint: "archive file blob SHA mismatch"})
			}
		}
		for _, tf := range opts.Tree.Files {
			if _, ok := actualBlobs[tf.Path]; !ok {
				if opts.RequireAllTreeFiles {
					return fail(skipped, &Error{Kind: KindUpstream, Provider: prov, Repo: repo, Hint: "archive is missing files listed in git tree"})
				}
				skipped.ExportIgnored++
			}
		}
	}

	return ExtractResult{Files: callFiles, Bytes: callWritten, Skipped: skipped}, nil
}

// bufferZipStream reads at most maxBytes from r into memory (up to memCap) or
// spills to a private temporary file if the stream exceeds memCap. The returned
// cleanup function closes and removes any temporary directory created.
func bufferZipStream(r io.Reader, maxBytes, memCap int64) (io.ReaderAt, int64, func(), error) {
	capR := &StreamCapReader{
		R:           r,
		Remaining:   maxBytes,
		TooLargeErr: errZipDownloadLimit,
	}

	// Read up to memCap+1 bytes into memory first to see if the archive fits in RAM.
	limit := memCap
	if maxBytes < limit {
		limit = maxBytes
	}
	var mem bytes.Buffer
	n, err := io.Copy(&mem, io.LimitReader(capR, limit+1))
	if err != nil {
		return nil, 0, nil, err
	}
	if n <= limit {
		data := mem.Bytes()
		return bytes.NewReader(data), int64(len(data)), nil, nil
	}

	// Spill to a private temporary file for random access.
	tmpDir, err := os.MkdirTemp("", "scion-zip-*")
	if err != nil {
		return nil, 0, nil, fmt.Errorf("create temp dir for zip archive: %w", err)
	}
	f, err := os.CreateTemp(tmpDir, "archive-*.zip")
	if err != nil {
		_ = os.RemoveAll(tmpDir)
		return nil, 0, nil, fmt.Errorf("create temp file for zip archive: %w", err)
	}
	cleanup := func() {
		_ = f.Close()
		_ = os.RemoveAll(tmpDir)
	}

	if _, err := f.Write(mem.Bytes()); err != nil {
		cleanup()
		return nil, 0, nil, fmt.Errorf("write buffered zip bytes: %w", err)
	}
	// Release memory buffer before streaming the remainder to disk.
	mem.Reset()

	rest, err := io.Copy(f, capR)
	if err != nil {
		cleanup()
		return nil, 0, nil, err
	}
	return f, n + rest, cleanup, nil
}

// parseZipEntryPath validates a raw zip entry name against zip-slip, absolute
// paths, Windows drive letters, backslashes, NUL bytes, and "."/".." segments,
// optionally strips a single top-level directory (checking expectedTopDir when
// set), and filters by subPath.
func parseZipEntryPath(rawName, subPath string, stripTopDir bool, expectedTopDir string, top *string, prov scm.Provider, repo string) (string, bool, error) {
	segs, err := validateArchiveEntrySegments(rawName, prov, repo)
	if err != nil {
		return "", false, err
	}

	if stripTopDir {
		head := segs[0]
		if expectedTopDir != "" && head != expectedTopDir {
			return "", false, &Error{Kind: KindUnsupportedContent, Provider: prov, Repo: repo, Hint: "archive top-level directory does not match expected folder"}
		}
		if *top == "" {
			*top = head
		} else if head != *top {
			return "", false, &Error{Kind: KindUnsupportedContent, Provider: prov, Repo: repo, Hint: "archive has more than one top-level directory"}
		}
		segs = segs[1:]
		if len(segs) == 0 {
			if subPath == "" {
				return "", true, nil
			}
			return "", false, nil
		}
	}

	rel := strings.Join(segs, "/")
	if subPath == "" {
		return rel, true, nil
	}
	if rel == subPath {
		return "", true, nil
	}
	if strings.HasPrefix(rel, subPath+"/") {
		return strings.TrimPrefix(rel, subPath+"/"), true, nil
	}
	return "", false, nil
}

func safeMulAdd(a, b, add int64) int64 {
	if a <= 0 || b <= 0 {
		return add
	}
	if a > math.MaxInt64/b {
		return math.MaxInt64
	}
	prod := a * b
	if prod > math.MaxInt64-add {
		return math.MaxInt64
	}
	return prod + add
}

func snapshotZipRootEntries(dst *os.Root) map[string]struct{} {
	if dst == nil {
		return nil
	}
	f, err := rootopen.OpenDir(dst, ".")
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()
	entries, err := f.ReadDir(-1)
	if err != nil {
		return nil
	}
	out := make(map[string]struct{}, len(entries))
	for _, e := range entries {
		out[e.Name()] = struct{}{}
	}
	return out
}

func cleanupNewZipRootEntries(dst *os.Root, preExisting map[string]struct{}) {
	if dst == nil || preExisting == nil {
		return
	}
	f, err := rootopen.OpenDir(dst, ".")
	if err != nil {
		return
	}
	entries, err := f.ReadDir(-1)
	_ = f.Close()
	if err != nil {
		return
	}
	for _, e := range entries {
		if _, existed := preExisting[e.Name()]; existed {
			continue
		}
		_ = dst.RemoveAll(e.Name())
	}
}
