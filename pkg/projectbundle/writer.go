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
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// FileContent holds one regular file to embed in a bundle.
type FileContent struct {
	Path string
	Data []byte
	Mode os.FileMode
}

// NormalizeMode maps any file mode to the deterministic bundle modes (0755 if
// any execute bit is set, otherwise 0644), matching scmfetch/githubfetch.
func NormalizeMode(m os.FileMode) os.FileMode {
	if m&0o111 != 0 {
		return 0o755
	}
	return 0o644
}

func formatMode(m os.FileMode) string {
	if NormalizeMode(m) == 0o755 {
		return "0755"
	}
	return "0644"
}

// Write encodes manifest and files into a deterministic .scion-project.tgz
// archive written to w, returning the canonical bundle digest.
//
// All limits are validated before the first byte is written to w.
func Write(w io.Writer, manifest *Manifest, files []FileContent, limits Limits) (string, error) {
	if manifest == nil {
		return "", newError(ErrCodeInvalidBundle, "", "manifest is nil", nil)
	}
	l := limits.withDefaults()

	m := *manifest
	m.APIVersion = APIVersionV1Alpha1
	m.Kind = KindProjectTemplateBundle

	if !isValidSlug(m.Metadata.Name) {
		return "", newError(ErrCodeInvalidBundle, ManifestFilename,
			fmt.Sprintf("metadata.name %q must be a valid slug", m.Metadata.Name), nil)
	}

	if len(files) > l.MaxFiles {
		return "", newError(ErrCodeBundleTooLarge, "",
			fmt.Sprintf("bundle has %d files, exceeding limit of %d", len(files), l.MaxFiles), nil)
	}

	sortedFiles := make([]FileContent, len(files))
	copy(sortedFiles, files)
	sort.Slice(sortedFiles, func(i, j int) bool {
		return sortedFiles[i].Path < sortedFiles[j].Path
	})

	var (
		totalUnpacked int64
		seen          = make(map[string]bool, len(sortedFiles))
		indexEntries  = make([]FileEntry, 0, len(sortedFiles))
		readmeFile    *FileContent
	)

	for i := range sortedFiles {
		f := &sortedFiles[i]
		if err := validateRelativePath(f.Path, l.MaxPathBytes); err != nil {
			return "", err
		}
		if f.Path == ManifestFilename {
			return "", newError(ErrCodeInvalidBundle, f.Path, "files must not include scion-project.yaml", nil)
		}
		if seen[f.Path] {
			return "", newError(ErrCodeInvalidBundle, f.Path, "duplicate file path", nil)
		}
		seen[f.Path] = true

		size := int64(len(f.Data))
		if err := checkPerKindFileLimit(f.Path, size, l); err != nil {
			return "", err
		}
		totalUnpacked += size
		if totalUnpacked > l.MaxUnpackedBytes {
			return "", newError(ErrCodeBundleTooLarge, f.Path,
				fmt.Sprintf("unpacked bundle exceeds limit of %d bytes", l.MaxUnpackedBytes), nil)
		}

		if f.Path == ReadmeFilename {
			readmeFile = f
			continue
		}

		sum := sha256.Sum256(f.Data)
		indexEntries = append(indexEntries, FileEntry{
			Path:   f.Path,
			SHA256: hex.EncodeToString(sum[:]),
			Size:   size,
			Mode:   formatMode(f.Mode),
		})
	}

	m.Files = indexEntries
	if err := validateManifest(&m, l); err != nil {
		return "", err
	}

	// Verify every template entry has at least one file under its path.
	for _, tmpl := range m.Templates {
		prefix := tmpl.Path + "/"
		hasFile := false
		for _, fe := range m.Files {
			if strings.HasPrefix(fe.Path, prefix) {
				hasFile = true
				break
			}
		}
		if !hasFile {
			return "", newError(ErrCodeInvalidBundle, tmpl.Path,
				fmt.Sprintf("template %q has no files under %s", tmpl.Slug, prefix), nil)
		}
	}

	var manifestBuf bytes.Buffer
	enc := yaml.NewEncoder(&manifestBuf)
	enc.SetIndent(2)
	if err := enc.Encode(&m); err != nil {
		return "", fmt.Errorf("encode manifest: %w", err)
	}
	if err := enc.Close(); err != nil {
		return "", fmt.Errorf("close manifest encoder: %w", err)
	}
	manifestBytes := manifestBuf.Bytes()
	if int64(len(manifestBytes)) > l.MaxManifestBytes {
		return "", newError(ErrCodeBundleTooLarge, ManifestFilename,
			fmt.Sprintf("manifest exceeds limit of %d bytes", l.MaxManifestBytes), nil)
	}
	if totalUnpacked+int64(len(manifestBytes)) > l.MaxUnpackedBytes {
		return "", newError(ErrCodeBundleTooLarge, ManifestFilename,
			fmt.Sprintf("unpacked bundle exceeds limit of %d bytes", l.MaxUnpackedBytes), nil)
	}

	digest, err := ComputeDigest(&m)
	if err != nil {
		return "", err
	}

	rootDir := bundleRootDirName(m.Metadata.Name, m.Metadata.Version)

	// Build full sorted archive entry list (manifest + optional README + files).
	type archiveEntry struct {
		rel  string
		data []byte
		mode os.FileMode
	}
	entries := make([]archiveEntry, 0, len(sortedFiles)+1)
	entries = append(entries, archiveEntry{
		rel:  ManifestFilename,
		data: manifestBytes,
		mode: 0o644,
	})
	if readmeFile != nil {
		entries = append(entries, archiveEntry{
			rel:  ReadmeFilename,
			data: readmeFile.Data,
			mode: 0o644,
		})
	}
	for _, f := range sortedFiles {
		if f.Path == ReadmeFilename {
			continue
		}
		entries = append(entries, archiveEntry{
			rel:  f.Path,
			data: f.Data,
			mode: NormalizeMode(f.Mode),
		})
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].rel < entries[j].rel
	})

	// Buffer compressed output first if we need to enforce MaxCompressedBytes
	// before streaming the first byte to w.
	var compressed bytes.Buffer
	gzw := gzip.NewWriter(&compressed)
	// Deterministic gzip header: no name, no mtime, no extra, no comment.
	gzw.Header = gzip.Header{OS: 255}
	tw := tar.NewWriter(gzw)

	epoch := time.Unix(0, 0).UTC()
	for _, e := range entries {
		fullName := rootDir + "/" + e.rel
		hdr := &tar.Header{
			Name:     fullName,
			Mode:     int64(e.mode),
			Uid:      0,
			Gid:      0,
			Size:     int64(len(e.data)),
			ModTime:  epoch,
			Typeflag: tar.TypeReg,
			Uname:    "",
			Gname:    "",
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return "", fmt.Errorf("write tar header %s: %w", e.rel, err)
		}
		if _, err := tw.Write(e.data); err != nil {
			return "", fmt.Errorf("write tar body %s: %w", e.rel, err)
		}
		if int64(compressed.Len()) > l.MaxCompressedBytes {
			return "", newError(ErrCodeBundleTooLarge, e.rel,
				fmt.Sprintf("compressed bundle exceeds limit of %d bytes", l.MaxCompressedBytes), nil)
		}
	}
	if err := tw.Close(); err != nil {
		return "", fmt.Errorf("close tar writer: %w", err)
	}
	if err := gzw.Close(); err != nil {
		return "", fmt.Errorf("close gzip writer: %w", err)
	}
	if int64(compressed.Len()) > l.MaxCompressedBytes {
		return "", newError(ErrCodeBundleTooLarge, "",
			fmt.Sprintf("compressed bundle exceeds limit of %d bytes", l.MaxCompressedBytes), nil)
	}

	if _, err := io.Copy(w, &compressed); err != nil {
		return "", err
	}
	return digest, nil
}

func bundleRootDirName(name, version string) string {
	if version != "" {
		safeVer := strings.Map(func(r rune) rune {
			switch {
			case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '-', r == '_':
				return r
			default:
				return '-'
			}
		}, version)
		safeVer = strings.Trim(safeVer, ".-_")
		if safeVer != "" {
			return name + "-" + safeVer
		}
	}
	return name
}

func checkPerKindFileLimit(relPath string, size int64, l Limits) error {
	switch {
	case relPath == ManifestFilename:
		if size > l.MaxManifestBytes {
			return newError(ErrCodeBundleTooLarge, relPath,
				fmt.Sprintf("manifest exceeds limit of %d bytes", l.MaxManifestBytes), nil)
		}
	case relPath == ReadmeFilename:
		if size > l.MaxReadmeBytes {
			return newError(ErrCodeBundleTooLarge, relPath,
				fmt.Sprintf("README exceeds limit of %d bytes", l.MaxReadmeBytes), nil)
		}
	case strings.HasPrefix(relPath, "templates/"):
		if size > l.MaxTemplateFileBytes {
			return newError(ErrCodeBundleTooLarge, relPath,
				fmt.Sprintf("template file exceeds limit of %d bytes", l.MaxTemplateFileBytes), nil)
		}
	case strings.HasPrefix(relPath, "harness-configs/"):
		if size > l.MaxHarnessConfigFileBytes {
			return newError(ErrCodeBundleTooLarge, relPath,
				fmt.Sprintf("harness config file exceeds limit of %d bytes", l.MaxHarnessConfigFileBytes), nil)
		}
	case strings.HasPrefix(relPath, "skills/"):
		if size > l.MaxSkillFileBytes {
			return newError(ErrCodeBundleTooLarge, relPath,
				fmt.Sprintf("skill file exceeds limit of %d bytes", l.MaxSkillFileBytes), nil)
		}
	case strings.HasPrefix(relPath, "hooks/pre-start/"):
		if size > l.MaxHookFileBytes {
			return newError(ErrCodeBundleTooLarge, relPath,
				fmt.Sprintf("pre-start hook exceeds limit of %d bytes", l.MaxHookFileBytes), nil)
		}
	default:
		if size > l.MaxTemplateFileBytes {
			return newError(ErrCodeBundleTooLarge, relPath,
				fmt.Sprintf("file exceeds limit of %d bytes", l.MaxTemplateFileBytes), nil)
		}
	}
	return nil
}
