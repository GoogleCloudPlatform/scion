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

package artifactpacks

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"path"
	"sort"
	"strconv"
	"strings"
)

const tarBlockSize = 512

// FileEntry summarizes one file in a validated build pack.
type FileEntry struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
}

// ParsedPack holds the fully validated in-memory representation of a build pack.
type ParsedPack struct {
	Manifest          Manifest
	CanonicalManifest []byte
	Digest            string
	// Files holds all source/... regular files (exact bytes), keyed by full
	// archive path ("source/...").
	Files map[string][]byte
	// OrderedFiles lists scion-build-pack.json followed by source/... files in
	// bytewise sorted order with their sizes.
	OrderedFiles   []FileEntry
	HasScripts     bool
	ScriptFiles    []string
	OfficialHelper bool
	Warnings       []ValidationIssue
}

// ReadArchive strictly reads and validates a .scion-build-pack.tgz archive in
// memory without touching disk. It enforces every archive, gzip, USTAR header,
// path, budget, manifest, and content validation rule in design.md.
func ReadArchive(compressed []byte) (*ParsedPack, error) {
	if len(compressed) == 0 {
		return nil, &ValidationError{Issues: []ValidationIssue{{
			Path: "$", Code: "empty_archive", Message: "archive is empty",
		}}}
	}
	if len(compressed) > MaxCompressedBytes {
		return nil, fmt.Errorf("%w: compressed archive exceeds %d bytes", ErrTooLarge, MaxCompressedBytes)
	}

	br := bufio.NewReader(bytes.NewReader(compressed))
	gzr, err := gzip.NewReader(br)
	if err != nil {
		return nil, &ValidationError{Issues: []ValidationIssue{{
			Path: "$", Code: "invalid_gzip", Message: fmt.Sprintf("invalid gzip stream: %v", err),
		}}}
	}
	// Require a single gzip member; concatenated members are rejected below.
	gzr.Multistream(false)

	var expandedBytes int64
	readExpanded := func(dst []byte) (int, error) {
		n, rerr := io.ReadFull(gzr, dst)
		expandedBytes += int64(n)
		if expandedBytes > MaxExpandedBytes {
			return n, fmt.Errorf("%w: expanded tar stream exceeds %d bytes", ErrTooLarge, MaxExpandedBytes)
		}
		return n, rerr
	}

	files := make(map[string][]byte)
	dirs := make(map[string]struct{})
	seenLower := make(map[string]string) // lower(path) -> original path

	var headerCount int
	var fileCount int
	var zeroBlocks int
	var block [tarBlockSize]byte

	for {
		n, rerr := readExpanded(block[:])
		if rerr != nil {
			if errors.Is(rerr, ErrTooLarge) {
				_ = gzr.Close()
				return nil, rerr
			}
			if errors.Is(rerr, io.EOF) && n == 0 {
				if zeroBlocks < 2 {
					_ = gzr.Close()
					return nil, &ValidationError{Issues: []ValidationIssue{{
						Path: "$", Code: "missing_tar_terminator",
						Message: "tar stream ended without two zero terminator blocks",
					}}}
				}
				break
			}
			_ = gzr.Close()
			return nil, &ValidationError{Issues: []ValidationIssue{{
				Path: "$", Code: "truncated_tar",
				Message: fmt.Sprintf("truncated or malformed tar stream: %v", rerr),
			}}}
		}

		if isAllZero(block[:]) {
			zeroBlocks++
			continue
		}
		if zeroBlocks > 0 {
			_ = gzr.Close()
			return nil, &ValidationError{Issues: []ValidationIssue{{
				Path: "$", Code: "trailing_garbage",
				Message: "non-zero data found after tar zero block",
			}}}
		}

		headerCount++
		if headerCount > MaxHeaders {
			_ = gzr.Close()
			return nil, &ValidationError{Issues: []ValidationIssue{{
				Path: "$", Code: "too_many_headers",
				Message: fmt.Sprintf("archive exceeds maximum of %d tar headers", MaxHeaders),
			}}}
		}

		hdr, herr := parseUSTARHeader(block[:])
		if herr != nil {
			_ = gzr.Close()
			return nil, &ValidationError{Issues: []ValidationIssue{{
				Path: "$", Code: "invalid_tar_header", Message: herr.Error(),
			}}}
		}

		switch hdr.typeflag {
		case '5': // Directory
			if hdr.size != 0 {
				_ = gzr.Close()
				return nil, &ValidationError{Issues: []ValidationIssue{{
					Path: hdr.rawPath, Code: "invalid_directory_entry",
					Message: "directory entry must have zero size",
				}}}
			}
			cleanPath := strings.TrimSuffix(hdr.rawPath, "/")
			if err := ValidateRelativePath(cleanPath); err != nil {
				_ = gzr.Close()
				return nil, &ValidationError{Issues: []ValidationIssue{{
					Path: hdr.rawPath, Code: "invalid_path", Message: err.Error(),
				}}}
			}
			if _, dup := dirs[cleanPath]; dup {
				_ = gzr.Close()
				return nil, &ValidationError{Issues: []ValidationIssue{{
					Path: cleanPath, Code: "duplicate_path", Message: "duplicate directory path",
				}}}
			}
			if _, dup := files[cleanPath]; dup {
				_ = gzr.Close()
				return nil, &ValidationError{Issues: []ValidationIssue{{
					Path: cleanPath, Code: "path_conflict", Message: "directory conflicts with file of the same name",
				}}}
			}
			lower := strings.ToLower(cleanPath)
			if prev, clash := seenLower[lower]; clash && prev != cleanPath {
				_ = gzr.Close()
				return nil, &ValidationError{Issues: []ValidationIssue{{
					Path: cleanPath, Code: "case_collision",
					Message: fmt.Sprintf("case-insensitive collision with %q", prev),
				}}}
			}
			seenLower[lower] = cleanPath
			dirs[cleanPath] = struct{}{}

		case '0', 0: // Regular file
			if strings.HasSuffix(hdr.rawPath, "/") {
				_ = gzr.Close()
				return nil, &ValidationError{Issues: []ValidationIssue{{
					Path: hdr.rawPath, Code: "invalid_path", Message: "regular file path must not end with slash",
				}}}
			}
			if err := ValidateRelativePath(hdr.rawPath); err != nil {
				_ = gzr.Close()
				return nil, &ValidationError{Issues: []ValidationIssue{{
					Path: hdr.rawPath, Code: "invalid_path", Message: err.Error(),
				}}}
			}
			fileCount++
			if fileCount > MaxFiles {
				_ = gzr.Close()
				return nil, &ValidationError{Issues: []ValidationIssue{{
					Path: hdr.rawPath, Code: "too_many_files",
					Message: fmt.Sprintf("archive exceeds maximum of %d files", MaxFiles),
				}}}
			}
			if hdr.size > MaxFileBytes {
				_ = gzr.Close()
				return nil, fmt.Errorf("%w: file %q exceeds %d bytes", ErrTooLarge, hdr.rawPath, MaxFileBytes)
			}
			if hdr.rawPath == ManifestFilename && hdr.size > MaxManifestBytes {
				_ = gzr.Close()
				return nil, &ValidationError{Issues: []ValidationIssue{{
					Path: hdr.rawPath, Code: "manifest_too_large",
					Message: fmt.Sprintf("manifest exceeds %d bytes", MaxManifestBytes),
				}}}
			}
			if _, dup := files[hdr.rawPath]; dup {
				_ = gzr.Close()
				return nil, &ValidationError{Issues: []ValidationIssue{{
					Path: hdr.rawPath, Code: "duplicate_path", Message: "duplicate file path",
				}}}
			}
			if _, dup := dirs[hdr.rawPath]; dup {
				_ = gzr.Close()
				return nil, &ValidationError{Issues: []ValidationIssue{{
					Path: hdr.rawPath, Code: "path_conflict", Message: "file conflicts with directory of the same name",
				}}}
			}
			lower := strings.ToLower(hdr.rawPath)
			if prev, clash := seenLower[lower]; clash && prev != hdr.rawPath {
				_ = gzr.Close()
				return nil, &ValidationError{Issues: []ValidationIssue{{
					Path: hdr.rawPath, Code: "case_collision",
					Message: fmt.Sprintf("case-insensitive collision with %q", prev),
				}}}
			}
			seenLower[lower] = hdr.rawPath

			// Read exact file payload + tar 512-byte padding.
			content := make([]byte, hdr.size)
			if hdr.size > 0 {
				if _, err := readExpanded(content); err != nil {
					_ = gzr.Close()
					if errors.Is(err, ErrTooLarge) {
						return nil, err
					}
					return nil, &ValidationError{Issues: []ValidationIssue{{
						Path: hdr.rawPath, Code: "truncated_file",
						Message: fmt.Sprintf("truncated file content: %v", err),
					}}}
				}
			}
			if rem := hdr.size % tarBlockSize; rem != 0 {
				padLen := tarBlockSize - rem
				var pad [tarBlockSize]byte
				if _, err := readExpanded(pad[:padLen]); err != nil {
					_ = gzr.Close()
					if errors.Is(err, ErrTooLarge) {
						return nil, err
					}
					return nil, &ValidationError{Issues: []ValidationIssue{{
						Path: hdr.rawPath, Code: "truncated_padding",
						Message: fmt.Sprintf("truncated tar padding: %v", err),
					}}}
				}
				if !isAllZero(pad[:padLen]) {
					_ = gzr.Close()
					return nil, &ValidationError{Issues: []ValidationIssue{{
						Path: hdr.rawPath, Code: "invalid_padding",
						Message: "non-zero bytes in tar file padding",
					}}}
				}
			}
			files[hdr.rawPath] = content

		default:
			_ = gzr.Close()
			return nil, &ValidationError{Issues: []ValidationIssue{{
				Path: hdr.rawPath, Code: "unsupported_entry_type",
				Message: fmt.Sprintf("unsupported tar entry type %q (only regular files and parent directories are allowed)", hdr.typeflag),
			}}}
		}
	}

	// Verify gzip checksum & trailer by closing gzr.
	if err := gzr.Close(); err != nil {
		return nil, &ValidationError{Issues: []ValidationIssue{{
			Path: "$", Code: "invalid_gzip_trailer",
			Message: fmt.Sprintf("gzip checksum or trailer invalid: %v", err),
		}}}
	}

	// Reject concatenated gzip streams or trailing garbage after gzip EOF.
	if _, err := br.ReadByte(); err != io.EOF {
		return nil, &ValidationError{Issues: []ValidationIssue{{
			Path: "$", Code: "trailing_garbage",
			Message: "trailing bytes or concatenated gzip stream found after archive EOF",
		}}}
	}

	// Verify file/directory prefix conflicts, case-insensitive ancestor
	// collisions, and that every optional directory entry is an actual parent
	// directory of at least one regular file.
	actualParents := make(map[string]struct{})
	for filePath := range files {
		dir := path.Dir(filePath)
		for dir != "." && dir != "/" {
			if _, isFile := files[dir]; isFile {
				return nil, &ValidationError{Issues: []ValidationIssue{{
					Path: filePath, Code: "path_conflict",
					Message: fmt.Sprintf("ancestor %q is also a regular file", dir),
				}}}
			}
			lowerDir := strings.ToLower(dir)
			if prev, clash := seenLower[lowerDir]; clash && prev != dir {
				return nil, &ValidationError{Issues: []ValidationIssue{{
					Path: dir, Code: "case_collision",
					Message: fmt.Sprintf("directory %q has case-insensitive collision with %q", dir, prev),
				}}}
			}
			seenLower[lowerDir] = dir
			actualParents[dir] = struct{}{}
			dir = path.Dir(dir)
		}
	}
	for d := range dirs {
		if _, ok := actualParents[d]; !ok {
			return nil, &ValidationError{Issues: []ValidationIssue{{
				Path: d, Code: "unused_directory",
				Message: "directory entry is not a parent directory of any regular file",
			}}}
		}
	}

	return ValidatePackFiles(files)
}

type ustarHeader struct {
	rawPath  string
	typeflag byte
	size     int64
}

func parseUSTARHeader(b []byte) (ustarHeader, error) {
	if len(b) != tarBlockSize {
		return ustarHeader{}, errors.New("invalid header block length")
	}
	// Verify POSIX USTAR magic ("ustar\x00") and version ("00").
	if !bytes.Equal(b[257:263], []byte("ustar\x00")) || !bytes.Equal(b[263:265], []byte("00")) {
		return ustarHeader{}, errors.New("tar header is not POSIX USTAR format")
	}

	// Verify header checksum (unsigned sum with checksum field [148:156] as spaces).
	wantSum, err := parseStrictOctal(b[148:156])
	if err != nil {
		return ustarHeader{}, fmt.Errorf("invalid tar checksum field: %w", err)
	}
	var gotSum int64
	for i := 0; i < tarBlockSize; i++ {
		if i >= 148 && i < 156 {
			gotSum += ' '
		} else {
			gotSum += int64(b[i])
		}
	}
	if gotSum != wantSum {
		return ustarHeader{}, fmt.Errorf("tar header checksum mismatch (got %d, want %d)", gotSum, wantSum)
	}

	size, err := parseStrictOctal(b[124:136])
	if err != nil || size < 0 {
		return ustarHeader{}, fmt.Errorf("invalid tar size field: %v", err)
	}

	name := extractCString(b[0:100])
	prefix := extractCString(b[345:500])
	fullPath := name
	if prefix != "" {
		fullPath = prefix + "/" + name
	}

	return ustarHeader{
		rawPath:  fullPath,
		typeflag: b[156],
		size:     size,
	}, nil
}

func parseStrictOctal(field []byte) (int64, error) {
	s := strings.TrimRight(string(field), "\x00 ")
	s = strings.TrimLeft(s, " ")
	if s == "" {
		return 0, errors.New("empty octal field")
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '7' {
			return 0, fmt.Errorf("non-octal digit %q", s[i])
		}
	}
	return strconv.ParseInt(s, 8, 64)
}

func extractCString(field []byte) string {
	if idx := bytes.IndexByte(field, 0); idx >= 0 {
		field = field[:idx]
	}
	return string(field)
}

func isAllZero(b []byte) bool {
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return true
}

// ExportArchive serializes a validated ParsedPack into a deterministic,
// canonical USTAR .scion-build-pack.tgz archive:
//   - canonical scion-build-pack.json + exact source/... bytes in bytewise sorted order
//   - zero timestamps, fixed 0644 mode, uid/gid 0, empty uname/gname
//   - no directory entries
//   - single deterministic gzip member
func ExportArchive(p *ParsedPack) ([]byte, error) {
	if p == nil {
		return nil, errors.New("pack is nil")
	}
	paths := make([]string, 0, len(p.Files)+1)
	paths = append(paths, ManifestFilename)
	for fp := range p.Files {
		if fp == ManifestFilename {
			continue
		}
		paths = append(paths, fp)
	}
	sort.Strings(paths)

	var out bytes.Buffer
	gzw, err := gzip.NewWriterLevel(&out, gzip.DefaultCompression)
	if err != nil {
		return nil, err
	}
	// Zero all gzip header metadata for deterministic output.
	gzw.Header.ModTime = gzw.Header.ModTime.UTC()
	gzw.Header.OS = 255 // unknown OS, independent of host

	var totalExpanded int64
	writeBlock := func(b []byte) error {
		totalExpanded += int64(len(b))
		if totalExpanded > MaxExpandedBytes {
			return fmt.Errorf("%w: exported tar stream exceeds %d bytes", ErrTooLarge, MaxExpandedBytes)
		}
		_, werr := gzw.Write(b)
		return werr
	}

	var zeroBlock [tarBlockSize]byte
	for _, fp := range paths {
		var data []byte
		if fp == ManifestFilename {
			data = p.CanonicalManifest
		} else {
			data = p.Files[fp]
		}
		hdrBlock, err := buildUSTARFileHeader(fp, int64(len(data)))
		if err != nil {
			_ = gzw.Close()
			return nil, err
		}
		if err := writeBlock(hdrBlock[:]); err != nil {
			_ = gzw.Close()
			return nil, err
		}
		if len(data) > 0 {
			if err := writeBlock(data); err != nil {
				_ = gzw.Close()
				return nil, err
			}
			if rem := len(data) % tarBlockSize; rem != 0 {
				if err := writeBlock(zeroBlock[:tarBlockSize-rem]); err != nil {
					_ = gzw.Close()
					return nil, err
				}
			}
		}
	}
	// Two 512-byte zero terminator blocks.
	if err := writeBlock(zeroBlock[:]); err != nil {
		_ = gzw.Close()
		return nil, err
	}
	if err := writeBlock(zeroBlock[:]); err != nil {
		_ = gzw.Close()
		return nil, err
	}

	if err := gzw.Close(); err != nil {
		return nil, err
	}
	if out.Len() > MaxCompressedBytes {
		return nil, fmt.Errorf("%w: canonical archive exceeds %d bytes", ErrTooLarge, MaxCompressedBytes)
	}
	return out.Bytes(), nil
}

func buildUSTARFileHeader(relPath string, size int64) ([tarBlockSize]byte, error) {
	var b [tarBlockSize]byte
	prefix, name, ok := SplitUSTARPath(relPath)
	if !ok {
		return b, fmt.Errorf("path %q cannot be encoded in USTAR", relPath)
	}
	copy(b[0:100], name)
	copy(b[100:108], "0000644\x00")
	copy(b[108:116], "0000000\x00")
	copy(b[116:124], "0000000\x00")
	copy(b[124:136], fmt.Sprintf("%011o\x00", size))
	copy(b[136:148], "00000000000\x00")
	// Checksum placeholder: 8 spaces.
	for i := 148; i < 156; i++ {
		b[i] = ' '
	}
	b[156] = '0' // regular file
	copy(b[257:263], "ustar\x00")
	copy(b[263:265], "00")
	// uname, gname left empty (zeros)
	copy(b[329:337], "0000000\x00") // devmajor
	copy(b[337:345], "0000000\x00") // devminor
	if prefix != "" {
		copy(b[345:500], prefix)
	}

	var sum int64
	for i := 0; i < tarBlockSize; i++ {
		sum += int64(b[i])
	}
	copy(b[148:156], fmt.Sprintf("%06o\x00 ", sum))
	return b, nil
}
