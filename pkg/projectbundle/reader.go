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

package projectbundle

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"runtime"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/githubfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/util/rootopen"
)

// Bundle is a verified, staged project template bundle. Callers must call
// Close when done to remove the staging directory.
type Bundle struct {
	Manifest *Manifest
	Digest   string
	Readme   string

	root    *os.Root
	tempDir string
	ownsDir bool
}

// Close releases the underlying *os.Root and deletes the staging temp dir (if
// owned by this Bundle).
func (b *Bundle) Close() error {
	if b == nil {
		return nil
	}
	var firstErr error
	if b.root != nil {
		if err := b.root.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
		b.root = nil
	}
	if b.ownsDir && b.tempDir != "" {
		if err := os.RemoveAll(b.tempDir); err != nil && firstErr == nil {
			firstErr = err
		}
		b.tempDir = ""
	}
	return firstErr
}

// ReadFile reads one verified bundle file by its bundle-relative path through
// the confined *os.Root.
func (b *Bundle) ReadFile(relPath string) ([]byte, error) {
	if b == nil || b.root == nil {
		return nil, newError(ErrCodeInvalidBundle, relPath, "bundle is closed", nil)
	}
	if err := validateRelativePath(relPath, 0); err != nil {
		return nil, err
	}
	f, _, err := rootopen.OpenRegularForRead(b.root, relPath, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return io.ReadAll(f)
}

type compressedCapReader struct {
	r         io.Reader
	remaining int64
	exceeded  bool
}

var errCompressedLimit = errors.New("compressed bundle exceeds limit")

func (c *compressedCapReader) Read(p []byte) (int, error) {
	if c.exceeded {
		return 0, errCompressedLimit
	}
	if c.remaining <= 0 {
		var probe [1]byte
		n, err := c.r.Read(probe[:])
		if n > 0 {
			c.exceeded = true
			return 0, errCompressedLimit
		}
		return 0, err
	}
	if int64(len(p)) > c.remaining {
		p = p[:c.remaining]
	}
	n, err := c.r.Read(p)
	c.remaining -= int64(n)
	return n, err
}

// Read extracts a .scion-project.tgz stream into a fresh *os.Root staging
// directory via githubfetch.ExtractTarGz (selector mode), parses and validates
// the manifest under strict YAML rules, and cross-checks every file against the
// manifest's files integrity index.
//
// On success, the caller owns the returned *Bundle and must call Close().
func Read(r io.Reader, limits Limits) (*Bundle, error) {
	l := limits.withDefaults()

	tmpDir, err := os.MkdirTemp("", "scion-projectbundle-*")
	if err != nil {
		return nil, fmt.Errorf("create bundle staging dir: %w", err)
	}
	root, err := os.OpenRoot(tmpDir)
	if err != nil {
		_ = os.RemoveAll(tmpDir)
		return nil, fmt.Errorf("open bundle staging root: %w", err)
	}
	cleanup := func() {
		_ = root.Close()
		_ = os.RemoveAll(tmpDir)
	}

	capped := &compressedCapReader{r: r, remaining: l.MaxCompressedBytes}
	var (
		dotGitPath string
		dupPath    string
		seenPaths  = make(map[string]bool)
	)

	res, err := githubfetch.ExtractTarGz(capped, root, githubfetch.TarExtractOptions{
		Repo: "project-bundle",
		Limits: githubfetch.Limits{
			MaxFiles:     l.MaxFiles + 2, // allow manifest + README alongside indexed files
			MaxNameBytes: l.MaxPathBytes,
			MaxFileBytes: l.maxPerFileBytes(),
			MaxTotal:     l.MaxUnpackedBytes,
			MaxUnpacked:  l.MaxUnpackedBytes,
			OnSymlink:    githubfetch.PolicyReject,
			OnSubmodule:  githubfetch.PolicyReject,
		},
		SkipEmptyDirs: true,
		Select: func(rel string) []string {
			if hasDotGitSegment(rel) {
				if dotGitPath == "" {
					dotGitPath = rel
				}
				return nil
			}
			if seenPaths[rel] {
				if dupPath == "" {
					dupPath = rel
				}
				return nil
			}
			seenPaths[rel] = true
			return []string{rel}
		},
	})
	if err != nil {
		cleanup()
		if capped.exceeded || errors.Is(err, errCompressedLimit) {
			return nil, newError(ErrCodeBundleTooLarge, "",
				fmt.Sprintf("compressed bundle exceeds limit of %d bytes", l.MaxCompressedBytes), err)
		}
		var ghe *githubfetch.Error
		if errors.As(err, &ghe) {
			switch ghe.Kind {
			case githubfetch.KindTooLarge:
				return nil, newError(ErrCodeBundleTooLarge, "", ghe.Hint, err)
			default:
				return nil, newError(ErrCodeInvalidBundle, "", ghe.Hint, err)
			}
		}
		return nil, newError(ErrCodeInvalidBundle, "", "failed to extract bundle archive", err)
	}

	if dotGitPath != "" {
		cleanup()
		return nil, newError(ErrCodeInvalidBundle, dotGitPath, "archive must not contain .git entries", nil)
	}
	if dupPath != "" {
		cleanup()
		return nil, newError(ErrCodeInvalidBundle, dupPath, "archive contains duplicate entry", nil)
	}
	if res.Skipped.Symlinks > 0 || res.Skipped.Hardlinks > 0 || res.Skipped.Submodules > 0 ||
		res.Skipped.DotGit > 0 || res.Skipped.ExportIgnored > 0 || res.Skipped.Other > 0 {
		cleanup()
		return nil, newError(ErrCodeInvalidBundle, "", "archive contains disallowed non-regular entries", nil)
	}

	b, err := readFromRoot(root, tmpDir, true, l)
	if err != nil {
		cleanup()
		return nil, err
	}
	return b, nil
}

// ReadDir validates and opens an unpacked project template bundle directory
// confined to an *os.Root.
func ReadDir(dir string, limits Limits) (*Bundle, error) {
	l := limits.withDefaults()
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, newError(ErrCodeInvalidBundle, "", "cannot open bundle directory", err)
	}
	b, err := readFromRoot(root, dir, false, l)
	if err != nil {
		_ = root.Close()
		return nil, err
	}
	return b, nil
}

func readFromRoot(root *os.Root, dir string, ownsDir bool, l Limits) (*Bundle, error) {
	manifestBytes, err := readBoundedFromRoot(root, ManifestFilename, l.MaxManifestBytes)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, newError(ErrCodeInvalidBundle, ManifestFilename, "bundle is missing scion-project.yaml", err)
		}
		return nil, err
	}

	manifest, err := DecodeManifest(manifestBytes, l)
	if err != nil {
		return nil, err
	}

	var readme string
	if readmeBytes, err := readBoundedFromRoot(root, ReadmeFilename, l.MaxReadmeBytes); err == nil {
		readme = string(readmeBytes)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	// Build lookup map of manifest.Files.
	expected := make(map[string]FileEntry, len(manifest.Files))
	for _, fe := range manifest.Files {
		expected[fe.Path] = fe
	}

	var (
		actualCount   int
		totalUnpacked = int64(len(manifestBytes)) + int64(len(readme))
		seen          = make(map[string]bool, len(manifest.Files))
	)

	walkErr := fs.WalkDir(root.FS(), ".", func(rel string, d fs.DirEntry, err error) error {
		if err != nil {
			return newError(ErrCodeInvalidBundle, rel, "failed to walk bundle", err)
		}
		if rel == "." {
			return nil
		}
		if hasDotGitSegment(rel) {
			return newError(ErrCodeInvalidBundle, rel, "bundle must not contain .git entries", nil)
		}
		info, err := root.Lstat(rel)
		if err != nil {
			return newError(ErrCodeInvalidBundle, rel, "failed to stat bundle entry", err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return newError(ErrCodeInvalidBundle, rel, "bundle must not contain symlinks", nil)
		}
		if info.IsDir() {
			return nil
		}
		if !info.Mode().IsRegular() {
			return newError(ErrCodeInvalidBundle, rel, "bundle must contain only regular files", nil)
		}

		if err := validateRelativePath(rel, l.MaxPathBytes); err != nil {
			return err
		}
		if rel == ManifestFilename || rel == ReadmeFilename {
			return nil
		}

		actualCount++
		if actualCount > l.MaxFiles {
			return newError(ErrCodeBundleTooLarge, rel,
				fmt.Sprintf("bundle exceeds maximum file count (%d)", l.MaxFiles), nil)
		}

		fe, ok := expected[rel]
		if !ok {
			return newError(ErrCodeIntegrityMismatch, rel, "file is present in bundle but unlisted in manifest files index", nil)
		}
		seen[rel] = true

		size := info.Size()
		if err := checkPerKindFileLimit(rel, size, l); err != nil {
			return err
		}
		totalUnpacked += size
		if totalUnpacked > l.MaxUnpackedBytes {
			return newError(ErrCodeBundleTooLarge, rel,
				fmt.Sprintf("unpacked bundle exceeds limit of %d bytes", l.MaxUnpackedBytes), nil)
		}
		if size != fe.Size {
			return newError(ErrCodeIntegrityMismatch, rel,
				fmt.Sprintf("file size mismatch: archive has %d bytes, manifest lists %d", size, fe.Size), nil)
		}

		// Verify mode on platforms that preserve POSIX execute bits.
		if runtime.GOOS != "windows" {
			gotMode := formatMode(info.Mode())
			if gotMode != fe.Mode {
				return newError(ErrCodeIntegrityMismatch, rel,
					fmt.Sprintf("file mode mismatch: archive has %s, manifest lists %s", gotMode, fe.Mode), nil)
			}
		}

		// Hash file content.
		f, _, err := rootopen.OpenRegularForRead(root, rel, info)
		if err != nil {
			return newError(ErrCodeInvalidBundle, rel, "failed to open bundle file", err)
		}
		h := sha256.New()
		n, copyErr := io.Copy(h, io.LimitReader(f, size+1))
		_ = f.Close()
		if copyErr != nil {
			return newError(ErrCodeInvalidBundle, rel, "failed to read bundle file", copyErr)
		}
		if n != fe.Size {
			return newError(ErrCodeIntegrityMismatch, rel, "file size changed during verification", nil)
		}
		gotSHA := hex.EncodeToString(h.Sum(nil))
		if gotSHA != fe.SHA256 {
			return newError(ErrCodeIntegrityMismatch, rel, "file sha256 does not match manifest files index", nil)
		}
		return nil
	})
	if walkErr != nil {
		return nil, walkErr
	}

	// Verify no manifest-indexed file is missing from the archive.
	for _, fe := range manifest.Files {
		if !seen[fe.Path] {
			return nil, newError(ErrCodeIntegrityMismatch, fe.Path, "file listed in manifest files index is missing from bundle", nil)
		}
	}

	// Verify every template entry has at least one file under its path.
	for _, tmpl := range manifest.Templates {
		prefix := tmpl.Path + "/"
		hasFile := false
		for _, fe := range manifest.Files {
			if strings.HasPrefix(fe.Path, prefix) {
				hasFile = true
				break
			}
		}
		if !hasFile {
			return nil, newError(ErrCodeInvalidBundle, tmpl.Path,
				fmt.Sprintf("template %q has no files under %s", tmpl.Slug, prefix), nil)
		}
	}

	digest, err := ComputeDigest(manifest)
	if err != nil {
		return nil, err
	}

	return &Bundle{
		Manifest: manifest,
		Digest:   digest,
		Readme:   readme,
		root:     root,
		tempDir:  dir,
		ownsDir:  ownsDir,
	}, nil
}

func readBoundedFromRoot(root *os.Root, rel string, maxBytes int64) ([]byte, error) {
	info, err := root.Lstat(rel)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, newError(ErrCodeInvalidBundle, rel, "expected regular file", nil)
	}
	if info.Size() > maxBytes {
		return nil, newError(ErrCodeBundleTooLarge, rel,
			fmt.Sprintf("file exceeds limit of %d bytes", maxBytes), nil)
	}
	f, _, err := rootopen.OpenRegularForRead(root, rel, info)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, newError(ErrCodeBundleTooLarge, rel,
			fmt.Sprintf("file exceeds limit of %d bytes", maxBytes), nil)
	}
	return data, nil
}
