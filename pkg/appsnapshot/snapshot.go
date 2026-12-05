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

// Package appsnapshot defines the immutable, content-addressed Scion
// Application snapshot format, digest computation, Hub blob storage layout,
// and verification helpers. Shared by Hub and Runtime Broker; no Hub imports.
package appsnapshot

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"sort"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/projectbundle"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
)

// FormatVersion is the current snapshot manifest format version.
const FormatVersion = 1

// Entry represents one regular file in an application snapshot.
type Entry struct {
	Path   string      `json:"path"`
	Mode   os.FileMode `json:"mode"`
	Size   int64       `json:"size"`
	SHA256 string      `json:"sha256"`
}

// Manifest is the canonical description of an immutable application snapshot.
type Manifest struct {
	Format    int     `json:"format"`
	Name      string  `json:"name"`
	Version   string  `json:"version,omitempty"`
	MountName string  `json:"mountName"`
	Entries   []Entry `json:"entries"`
}

// CanonicalJSON returns the deterministic JSON encoding of m with entries sorted by Path.
func (m *Manifest) CanonicalJSON() ([]byte, error) {
	if m == nil {
		return nil, fmt.Errorf("snapshot manifest is nil")
	}
	clone := *m
	if len(m.Entries) > 0 {
		clone.Entries = make([]Entry, len(m.Entries))
		copy(clone.Entries, m.Entries)
		sort.Slice(clone.Entries, func(i, j int) bool {
			return clone.Entries[i].Path < clone.Entries[j].Path
		})
	} else {
		clone.Entries = []Entry{}
	}
	return json.Marshal(&clone)
}

// Digest returns "sha256:" + hex(sha256(canonical JSON of Manifest)).
// The digest depends solely on snapshot content, never on URL, ref, or Hub.
func (m *Manifest) Digest() string {
	data, err := m.CanonicalJSON()
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// Validate checks structural and path invariants on m.
func (m *Manifest) Validate() error {
	if m == nil {
		return fmt.Errorf("snapshot manifest is nil")
	}
	if m.Format != FormatVersion {
		return fmt.Errorf("unsupported snapshot format %d (expected %d)", m.Format, FormatVersion)
	}
	if m.Name == "" || api.Slugify(m.Name) != m.Name {
		return fmt.Errorf("invalid snapshot name %q", m.Name)
	}
	if m.MountName == "" || api.Slugify(m.MountName) != m.MountName {
		return fmt.Errorf("invalid snapshot mountName %q", m.MountName)
	}
	seen := make(map[string]bool, len(m.Entries))
	for i, e := range m.Entries {
		if err := ValidateEntryPath(e.Path); err != nil {
			return err
		}
		if seen[e.Path] {
			return fmt.Errorf("duplicate snapshot entry path %q", e.Path)
		}
		seen[e.Path] = true
		if i > 0 && m.Entries[i-1].Path >= e.Path {
			return fmt.Errorf("snapshot entries must be sorted by path (out of order at %q)", e.Path)
		}
		if e.Mode != 0o644 && e.Mode != 0o755 {
			return fmt.Errorf("snapshot entry %q has invalid mode %#o (must be 0644 or 0755)", e.Path, e.Mode)
		}
		if e.Size < 0 {
			return fmt.Errorf("snapshot entry %q has negative size %d", e.Path, e.Size)
		}
		if !IsValidSHA256Hex(e.SHA256) {
			return fmt.Errorf("snapshot entry %q has invalid sha256 %q", e.Path, e.SHA256)
		}
	}
	return nil
}

// ValidateEntryPath verifies that p is a clean, relative, slash-separated path
// without traversal or .git segments.
func ValidateEntryPath(p string) error {
	if p == "" {
		return fmt.Errorf("empty snapshot entry path")
	}
	if strings.HasPrefix(p, "/") || strings.ContainsAny(p, "\x00\\") {
		return fmt.Errorf("snapshot entry path %q must be relative with forward slashes", p)
	}
	if path.Clean(p) != p {
		return fmt.Errorf("snapshot entry path %q is not clean", p)
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("snapshot entry path %q contains invalid segment", p)
		}
		if strings.EqualFold(seg, ".git") {
			return fmt.Errorf("snapshot entry path %q must not contain .git segment", p)
		}
	}
	return nil
}

// IsValidSHA256Hex reports whether s is 64 lowercase hexadecimal characters.
func IsValidSHA256Hex(s string) bool {
	if len(s) != 64 || strings.ToLower(s) != s {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

// ValidateDigest verifies that digest is "sha256:<64 lowercase hex>".
func ValidateDigest(digest string) error {
	const prefix = "sha256:"
	if !strings.HasPrefix(digest, prefix) || !IsValidSHA256Hex(strings.TrimPrefix(digest, prefix)) {
		return fmt.Errorf("invalid snapshot digest %q", digest)
	}
	return nil
}

// DigestHex returns the 64-character hex portion of a validated "sha256:<hex>" digest.
func DigestHex(digest string) (string, error) {
	if err := ValidateDigest(digest); err != nil {
		return "", err
	}
	return strings.TrimPrefix(digest, "sha256:"), nil
}

// BlobStoragePath returns the Hub storage object path for a deduplicated app blob:
// [hubs/<hubID>/]apps/blobs/<sha256>.
func BlobStoragePath(hubID, sha256Hex string) string {
	p := "apps/blobs/" + sha256Hex
	if hubID != "" {
		return "hubs/" + hubID + "/" + p
	}
	return p
}

// ManifestStoragePath returns the Hub storage object path for a snapshot manifest:
// [hubs/<hubID>/]apps/snapshots/<digest>.json.
func ManifestStoragePath(hubID, digest string) string {
	p := "apps/snapshots/" + digest + ".json"
	if hubID != "" {
		return "hubs/" + hubID + "/" + p
	}
	return p
}

// IsBinaryHeader sniffs ELF or Mach-O magic bytes from the start of a file.
func IsBinaryHeader(header []byte) bool {
	if len(header) < 4 {
		return false
	}
	// ELF: 0x7f 'E' 'L' 'F'
	if header[0] == 0x7f && header[1] == 'E' && header[2] == 'L' && header[3] == 'F' {
		return true
	}
	// Mach-O 32/64-bit (big and little endian) and universal fat binaries.
	b0, b1, b2, b3 := header[0], header[1], header[2], header[3]
	switch {
	case b0 == 0xfe && b1 == 0xed && b2 == 0xfa && (b3 == 0xce || b3 == 0xcf):
		return true
	case (b0 == 0xce || b0 == 0xcf) && b1 == 0xfa && b2 == 0xed && b3 == 0xfe:
		return true
	case b0 == 0xca && b1 == 0xfe && b2 == 0xba && b3 == 0xbe:
		return true
	case b0 == 0xbe && b1 == 0xba && b2 == 0xfe && b3 == 0xca:
		return true
	}
	return false
}

// BuildResult summarizes a newly built and stored application snapshot.
type BuildResult struct {
	Manifest    *Manifest
	Digest      string
	TotalBytes  int64
	FileCount   int
	HasBinaries bool
	BinaryPaths []string
}

// BuildAndStore builds an immutable snapshot manifest from a verified source
// bundle, uploads any missing content-addressed blobs and the manifest JSON to
// stor, and returns the BuildResult.
func BuildAndStore(ctx context.Context, stor storage.Storage, hubID string, bundle *projectbundle.Bundle, idx projectbundle.Index) (*BuildResult, error) {
	if stor == nil {
		return nil, fmt.Errorf("storage is nil")
	}
	if bundle == nil || bundle.Manifest == nil {
		return nil, fmt.Errorf("bundle is nil")
	}
	m := bundle.Manifest
	mountName := m.Application.EffectiveMountName(m.Metadata.Name)

	// Collect all entries: indexed files (control-plane + data-plane) plus
	// scion-project.yaml and README.md if present in the bundle root.
	entries := make([]Entry, 0, len(idx.All)+2)
	seenPaths := make(map[string]bool, len(idx.All)+2)

	for _, fe := range idx.All {
		mode := os.FileMode(0o644)
		if fe.Mode == "0755" {
			mode = 0o755
		}
		entries = append(entries, Entry{
			Path:   fe.Path,
			Mode:   mode,
			Size:   fe.Size,
			SHA256: fe.SHA256,
		})
		seenPaths[fe.Path] = true
	}

	// Include scion-project.yaml and README.md so retained snapshots are self-contained.
	for _, metaFile := range []string{projectbundle.ManifestFilename, projectbundle.ReadmeFilename} {
		if seenPaths[metaFile] {
			continue
		}
		f, info, err := bundle.OpenFile(metaFile)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return nil, fmt.Errorf("open %s for snapshot: %w", metaFile, err)
		}
		h := sha256.New()
		n, copyErr := io.Copy(h, f)
		_ = f.Close()
		if copyErr != nil {
			return nil, fmt.Errorf("hash %s for snapshot: %w", metaFile, copyErr)
		}
		entries = append(entries, Entry{
			Path:   metaFile,
			Mode:   projectbundle.NormalizeMode(info.Mode()),
			Size:   n,
			SHA256: hex.EncodeToString(h.Sum(nil)),
		})
		seenPaths[metaFile] = true
	}

	sort.Slice(entries, func(i, j int) bool {
		return entries[i].Path < entries[j].Path
	})

	manifest := &Manifest{
		Format:    FormatVersion,
		Name:      m.Metadata.Name,
		Version:   m.Metadata.Version,
		MountName: mountName,
		Entries:   entries,
	}
	if err := manifest.Validate(); err != nil {
		return nil, fmt.Errorf("invalid snapshot manifest: %w", err)
	}

	manifestJSON, err := manifest.CanonicalJSON()
	if err != nil {
		return nil, fmt.Errorf("marshal snapshot manifest: %w", err)
	}
	digest := manifest.Digest()

	var (
		totalBytes  int64
		binaryPaths []string
		uploaded    = make(map[string]bool, len(entries))
	)

	for _, entry := range entries {
		totalBytes += entry.Size

		f, _, err := bundle.OpenFile(entry.Path)
		if err != nil {
			return nil, fmt.Errorf("open snapshot entry %q: %w", entry.Path, err)
		}

		// Sniff first 4 bytes for ELF/Mach-O detection.
		var hdr [4]byte
		hdrN, hdrErr := io.ReadFull(f, hdr[:])
		if hdrErr != nil && !errors.Is(hdrErr, io.EOF) && !errors.Is(hdrErr, io.ErrUnexpectedEOF) {
			_ = f.Close()
			return nil, fmt.Errorf("sniff header of snapshot entry %q: %w", entry.Path, hdrErr)
		}
		if IsBinaryHeader(hdr[:hdrN]) {
			binaryPaths = append(binaryPaths, entry.Path)
		}

		if !uploaded[entry.SHA256] {
			blobPath := BlobStoragePath(hubID, entry.SHA256)
			exists, err := stor.Exists(ctx, blobPath)
			if err != nil {
				_ = f.Close()
				return nil, fmt.Errorf("check blob %s: %w", entry.SHA256, err)
			}
			if !exists {
				// Rewind by chaining the sniffed header bytes with the remaining file stream.
				reader := io.MultiReader(bytes.NewReader(hdr[:hdrN]), f)
				if _, err := stor.Upload(ctx, blobPath, reader, storage.UploadOptions{
					ContentType: "application/octet-stream",
				}); err != nil {
					_ = f.Close()
					return nil, fmt.Errorf("upload blob %s: %w", entry.SHA256, err)
				}
			}
			uploaded[entry.SHA256] = true
		}
		_ = f.Close()
	}

	manifestPath := ManifestStoragePath(hubID, digest)
	exists, err := stor.Exists(ctx, manifestPath)
	if err != nil {
		return nil, fmt.Errorf("check snapshot manifest %s: %w", digest, err)
	}
	if !exists {
		if _, err := stor.Upload(ctx, manifestPath, bytes.NewReader(manifestJSON), storage.UploadOptions{
			ContentType: "application/json",
		}); err != nil {
			return nil, fmt.Errorf("upload snapshot manifest %s: %w", digest, err)
		}
	}

	return &BuildResult{
		Manifest:    manifest,
		Digest:      digest,
		TotalBytes:  totalBytes,
		FileCount:   len(entries),
		HasBinaries: len(binaryPaths) > 0,
		BinaryPaths: binaryPaths,
	}, nil
}

// LoadManifest reads and verifies a snapshot manifest from stor, checking that
// its content digest matches the requested digest.
func LoadManifest(ctx context.Context, stor storage.Storage, hubID, digest string) (*Manifest, error) {
	if err := ValidateDigest(digest); err != nil {
		return nil, err
	}
	rc, _, err := stor.Download(ctx, ManifestStoragePath(hubID, digest))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rc.Close() }()
	data, err := io.ReadAll(io.LimitReader(rc, 16<<20))
	if err != nil {
		return nil, fmt.Errorf("read snapshot manifest: %w", err)
	}
	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("decode snapshot manifest: %w", err)
	}
	if err := m.Validate(); err != nil {
		return nil, err
	}
	if got := m.Digest(); got != digest {
		return nil, fmt.Errorf("snapshot manifest digest mismatch: got %s, want %s", got, digest)
	}
	return &m, nil
}
