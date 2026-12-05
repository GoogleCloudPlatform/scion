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

// Package appcache implements the broker-local content-addressed cache for
// immutable Scion Application snapshots with per-agent leases (ptone/scion#11027,
// design §4.5).
//
// Disk layout under baseDir (default ~/.scion/cache/apps):
//
//	blobs/<sha256>                 # deduplicated content-addressed blobs
//	snapshots/<digest>/            # materialized read-only tree (dirs 0555, files 0444/0555)
//	leases/<digest>/<agentID>      # active agent lease markers
package appcache

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/appsnapshot"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
)

// DefaultMaxBytes is the default broker app cache size budget (2 GiB).
const DefaultMaxBytes int64 = 2 << 30

// ErrCacheFull is returned when a new snapshot cannot fit within the cache
// budget after evicting all unleased snapshots.
var ErrCacheFull = errors.New("app snapshot cache full")

// BlobSource provides snapshot manifests and streaming blob content to Cache.
type BlobSource interface {
	FetchManifest(ctx context.Context, digest string) (*appsnapshot.Manifest, error)
	OpenBlob(ctx context.Context, sha256Hex string) (io.ReadCloser, error)
}

// LocalStorageSource resolves snapshot manifests and blobs directly from a
// co-located Hub storage.Storage backend.
type LocalStorageSource struct {
	Storage storage.Storage
	HubID   string
}

// FetchManifest loads and verifies the snapshot manifest from local Hub storage.
func (s *LocalStorageSource) FetchManifest(ctx context.Context, digest string) (*appsnapshot.Manifest, error) {
	return appsnapshot.LoadManifest(ctx, s.Storage, s.HubID, digest)
}

// OpenBlob opens a deduplicated blob from local Hub storage.
func (s *LocalStorageSource) OpenBlob(ctx context.Context, sha256Hex string) (io.ReadCloser, error) {
	if !appsnapshot.IsValidSHA256Hex(sha256Hex) {
		return nil, fmt.Errorf("invalid blob sha256 %q", sha256Hex)
	}
	rc, _, err := s.Storage.Download(ctx, appsnapshot.BlobStoragePath(s.HubID, sha256Hex))
	return rc, err
}

// Cache manages broker-local Scion Application snapshots and agent leases.
type Cache struct {
	baseDir  string
	maxBytes int64
	mu       sync.Mutex
}

// New creates a Cache rooted at baseDir (e.g. ~/.scion/cache/apps).
func New(baseDir string, maxBytes int64) (*Cache, error) {
	if baseDir == "" {
		return nil, fmt.Errorf("appcache baseDir is required")
	}
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBytes
	}
	for _, sub := range []string{"blobs", "snapshots", "leases"} {
		if err := os.MkdirAll(filepath.Join(baseDir, sub), 0o755); err != nil {
			return nil, fmt.Errorf("init appcache %s: %w", sub, err)
		}
	}
	return &Cache{
		baseDir:  baseDir,
		maxBytes: maxBytes,
	}, nil
}

// BaseDir returns the root directory of the cache.
func (c *Cache) BaseDir() string { return c.baseDir }

// digestDirName converts a canonical "sha256:<hex>" digest into a colon-free
// directory name ("sha256-<hex>") so bind-mount specs (-v src:dst:ro) and
// POSIX PATH separators never misparse the colon.
func digestDirName(digest string) string {
	return strings.ReplaceAll(digest, ":", "-")
}

// SnapshotDir returns the materialized directory path for digest.
func (c *Cache) SnapshotDir(digest string) string {
	return filepath.Join(c.baseDir, "snapshots", digestDirName(digest))
}

func (c *Cache) blobPath(sha256Hex string) string {
	return filepath.Join(c.baseDir, "blobs", sha256Hex)
}

func (c *Cache) leaseDir(digest string) string {
	return filepath.Join(c.baseDir, "leases", digestDirName(digest))
}

func (c *Cache) leaseFile(digest, agentID string) string {
	return filepath.Join(c.baseDir, "leases", digestDirName(digest), sanitizeLeaseID(agentID))
}

func sanitizeLeaseID(agentID string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			return r
		default:
			return '_'
		}
	}, agentID)
}

// EnsureSnapshot materializes digest into snapshots/<digest>/ (if not already
// present), verifies manifest and blob SHA-256 integrity (A10), sets read-only
// modes (dirs 0555, files 0444/0555), and acquires a lease for agentID.
func (c *Cache) EnsureSnapshot(ctx context.Context, digest, agentID string, src BlobSource) (string, error) {
	if err := appsnapshot.ValidateDigest(digest); err != nil {
		return "", err
	}
	if strings.TrimSpace(agentID) == "" {
		return "", fmt.Errorf("agentID is required for snapshot lease")
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if err := c.acquireLeaseLocked(digest, agentID); err != nil {
		return "", err
	}

	snapDir := c.SnapshotDir(digest)
	if info, err := os.Stat(snapDir); err == nil && info.IsDir() {
		now := time.Now()
		_ = os.Chtimes(snapDir, now, now)
		return snapDir, nil
	}

	if src == nil {
		_ = c.releaseLeaseLocked(digest, agentID)
		return "", fmt.Errorf("snapshot %s not cached and no blob source configured", digest)
	}

	manifest, err := src.FetchManifest(ctx, digest)
	if err != nil {
		_ = c.releaseLeaseLocked(digest, agentID)
		return "", fmt.Errorf("fetch snapshot manifest %s: %w", digest, err)
	}
	if err := manifest.Validate(); err != nil {
		_ = c.releaseLeaseLocked(digest, agentID)
		return "", fmt.Errorf("invalid snapshot manifest %s: %w", digest, err)
	}
	if got := manifest.Digest(); got != digest {
		_ = c.releaseLeaseLocked(digest, agentID)
		return "", fmt.Errorf("snapshot manifest digest mismatch: got %s, want %s", got, digest)
	}

	// Stream and verify every missing blob into blobs/<sha256>.
	for _, entry := range manifest.Entries {
		if err := c.ensureBlobLocked(ctx, entry.SHA256, entry.Size, src); err != nil {
			_ = c.releaseLeaseLocked(digest, agentID)
			return "", err
		}
	}

	// Materialize into a sibling staging directory, set read-only modes, and rename.
	tmpDir, err := os.MkdirTemp(filepath.Join(c.baseDir, "snapshots"), ".tmp-")
	if err != nil {
		_ = c.releaseLeaseLocked(digest, agentID)
		return "", fmt.Errorf("create snapshot staging dir: %w", err)
	}
	cleanupTmp := func() {
		_ = makeTreeWritable(tmpDir)
		_ = os.RemoveAll(tmpDir)
	}

	var createdDirs []string
	seenDirs := map[string]bool{tmpDir: true}
	for _, entry := range manifest.Entries {
		relOS := filepath.FromSlash(entry.Path)
		target := filepath.Join(tmpDir, relOS)
		dir := filepath.Dir(target)
		if !seenDirs[dir] {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				cleanupTmp()
				_ = c.releaseLeaseLocked(digest, agentID)
				return "", fmt.Errorf("mkdir %s: %w", entry.Path, err)
			}
			// Record every intermediate dir under tmpDir so we chmod bottom-up.
			for cur := dir; cur != tmpDir && cur != "." && cur != string(filepath.Separator); cur = filepath.Dir(cur) {
				if !seenDirs[cur] {
					seenDirs[cur] = true
					createdDirs = append(createdDirs, cur)
				}
			}
		}

		blobFile := c.blobPath(entry.SHA256)
		if err := materializeFile(blobFile, target, entry.Mode); err != nil {
			cleanupTmp()
			_ = c.releaseLeaseLocked(digest, agentID)
			return "", fmt.Errorf("materialize %s: %w", entry.Path, err)
		}
	}

	// Set all directories to 0555 bottom-up (deepest first).
	sort.Slice(createdDirs, func(i, j int) bool {
		return len(createdDirs[i]) > len(createdDirs[j])
	})
	for _, d := range createdDirs {
		if err := os.Chmod(d, 0o555); err != nil { //winsec:not-protection immutable read-only app snapshot permissions
			cleanupTmp()
			_ = c.releaseLeaseLocked(digest, agentID)
			return "", fmt.Errorf("chmod dir %s: %w", d, err)
		}
	}
	if err := os.Chmod(tmpDir, 0o555); err != nil { //winsec:not-protection immutable read-only app snapshot permissions
		cleanupTmp()
		_ = c.releaseLeaseLocked(digest, agentID)
		return "", fmt.Errorf("chmod snapshot root: %w", err)
	}

	if err := os.Rename(tmpDir, snapDir); err != nil {
		cleanupTmp()
		// If another caller materialized concurrently, use it.
		if info, statErr := os.Stat(snapDir); statErr == nil && info.IsDir() {
			return snapDir, nil
		}
		_ = c.releaseLeaseLocked(digest, agentID)
		return "", fmt.Errorf("rename snapshot dir: %w", err)
	}

	return snapDir, nil
}

func (c *Cache) ensureBlobLocked(ctx context.Context, sha256Hex string, expectedSize int64, src BlobSource) error {
	dest := c.blobPath(sha256Hex)
	if info, err := os.Stat(dest); err == nil && info.Mode().IsRegular() && info.Size() == expectedSize {
		return nil
	}

	rc, err := src.OpenBlob(ctx, sha256Hex)
	if err != nil {
		return fmt.Errorf("open blob %s: %w", sha256Hex, err)
	}
	defer func() { _ = rc.Close() }()

	tmpFile, err := os.CreateTemp(filepath.Join(c.baseDir, "blobs"), ".tmp-"+sha256Hex+"-*")
	if err != nil {
		return fmt.Errorf("create blob temp file: %w", err)
	}
	tmpPath := tmpFile.Name()
	cleanup := func() {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
	}

	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmpFile, h), rc)
	if err != nil {
		cleanup()
		return fmt.Errorf("stream blob %s: %w", sha256Hex, err)
	}
	if err := tmpFile.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("close blob %s: %w", sha256Hex, err)
	}
	if n != expectedSize {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("blob %s size mismatch: got %d, want %d", sha256Hex, n, expectedSize)
	}
	gotSHA := hex.EncodeToString(h.Sum(nil))
	if gotSHA != sha256Hex {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("blob %s sha256 mismatch: got %s", sha256Hex, gotSHA)
	}
	if err := os.Chmod(tmpPath, 0o444); err != nil { //winsec:not-protection immutable read-only app snapshot permissions
		_ = os.Remove(tmpPath)
		return fmt.Errorf("chmod blob %s: %w", sha256Hex, err)
	}
	if err := os.Rename(tmpPath, dest); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("commit blob %s: %w", sha256Hex, err)
	}
	return nil
}

func materializeFile(blobPath, targetPath string, mode os.FileMode) error {
	roMode := os.FileMode(0o444)
	if mode&0o111 != 0 {
		roMode = 0o555
	}
	// If the mode is 0444 (matching blob's 0444), prefer hardlinking from the
	// content-addressed blob so identical files share disk blocks. For 0555
	// executable files, copy so we never mutate the shared blob's mode bits.
	if roMode == 0o444 {
		if err := os.Link(blobPath, targetPath); err == nil {
			return nil
		}
	}
	src, err := os.Open(blobPath)
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()

	dst, err := os.OpenFile(targetPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(dst, src); err != nil {
		_ = dst.Close()
		return err
	}
	if err := dst.Close(); err != nil {
		return err
	}
	return os.Chmod(targetPath, roMode) //winsec:not-protection immutable read-only app snapshot permissions
}

func (c *Cache) acquireLeaseLocked(digest, agentID string) error {
	dir := c.leaseDir(digest)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create lease dir: %w", err)
	}
	return os.WriteFile(c.leaseFile(digest, agentID), []byte(agentID+"\n"), 0o644)
}

func (c *Cache) releaseLeaseLocked(digest, agentID string) error {
	err := os.Remove(c.leaseFile(digest, agentID))
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// ReleaseLease drops agentID's lease on digest.
func (c *Cache) ReleaseLease(digest, agentID string) error {
	if err := appsnapshot.ValidateDigest(digest); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.releaseLeaseLocked(digest, agentID)
}

// ReleaseAgent drops all snapshot leases held by agentID (called on stop/delete).
func (c *Cache) ReleaseAgent(agentID string) error {
	return c.ReleaseOtherLeases(agentID, "")
}

// ReleaseOtherLeases drops all snapshot leases held by agentID except for
// keepDigest (when non-empty). Used on restart/re-hydrate so an agent switching
// to a new snapshot digest releases its prior snapshot lease.
func (c *Cache) ReleaseOtherLeases(agentID, keepDigest string) error {
	if strings.TrimSpace(agentID) == "" {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	leasesRoot := filepath.Join(c.baseDir, "leases")
	entries, err := os.ReadDir(leasesRoot)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	keepDir := ""
	if keepDigest != "" {
		keepDir = digestDirName(keepDigest)
	}
	leaf := sanitizeLeaseID(agentID)
	for _, e := range entries {
		if !e.IsDir() || (keepDir != "" && e.Name() == keepDir) {
			continue
		}
		_ = os.Remove(filepath.Join(leasesRoot, e.Name(), leaf))
	}
	return nil
}

// IsLeased reports whether any agent currently holds a lease on digest.
func (c *Cache) IsLeased(digest string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.isLeasedLocked(digest)
}

func (c *Cache) isLeasedLocked(digest string) bool {
	entries, err := os.ReadDir(c.leaseDir(digest))
	if err != nil {
		return false
	}
	for _, e := range entries {
		if !e.IsDir() {
			return true
		}
	}
	return false
}

func makeTreeWritable(root string) error {
	return filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		if info.IsDir() {
			_ = os.Chmod(p, 0o755) //winsec:not-protection restoring write bit before removing staging dir
		}
		return nil
	})
}
