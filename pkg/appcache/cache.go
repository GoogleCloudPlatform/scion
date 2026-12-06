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
	"encoding/json"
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
	for _, sub := range []string{"blobs", "snapshots", "manifests", "leases"} {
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

// MaxBytes returns the configured cache size budget in bytes.
func (c *Cache) MaxBytes() int64 { return c.maxBytes }

// digestDirName converts a canonical "sha256:<hex>" digest into a colon-free
// directory name ("sha256-<hex>") so bind-mount specs (-v src:dst:ro) and
// POSIX PATH separators never misparse the colon.
func digestDirName(digest string) string {
	return appsnapshot.DigestDirName(digest)
}

// SnapshotDir returns the materialized directory path for digest.
func (c *Cache) SnapshotDir(digest string) string {
	return filepath.Join(c.baseDir, "snapshots", digestDirName(digest))
}

func (c *Cache) manifestPath(digest string) string {
	return filepath.Join(c.baseDir, "manifests", digestDirName(digest)+".json")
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

	// Enforce cache budget before downloading blobs and materializing.
	// Estimate additional disk usage: missing blobs plus executable files
	// (which are copied rather than hardlinked to preserve blob 0444 perms).
	neededBytes := c.estimateNeededBytesLocked(manifest)
	if err := c.ensureCapacityLocked(neededBytes, manifest); err != nil {
		_ = c.releaseLeaseLocked(digest, agentID)
		return "", err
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

	// Persist canonical manifest JSON via tmp-then-rename before committing
	// snapDir so eviction never observes a materialized snapshot without its
	// manifest.
	canonical, err := manifest.CanonicalJSON()
	if err != nil {
		cleanupTmp()
		_ = c.releaseLeaseLocked(digest, agentID)
		return "", fmt.Errorf("marshal snapshot manifest %s: %w", digest, err)
	}
	if err := c.writeManifestLocked(digest, canonical); err != nil {
		cleanupTmp()
		_ = c.releaseLeaseLocked(digest, agentID)
		return "", fmt.Errorf("write snapshot manifest %s: %w", digest, err)
	}

	if err := os.Rename(tmpDir, snapDir); err != nil {
		cleanupTmp()
		// If another caller materialized concurrently, use it.
		if info, statErr := os.Stat(snapDir); statErr == nil && info.IsDir() {
			return snapDir, nil
		}
		_ = os.Remove(c.manifestPath(digest))
		_ = c.releaseLeaseLocked(digest, agentID)
		return "", fmt.Errorf("rename snapshot dir: %w", err)
	}

	return snapDir, nil
}

func (c *Cache) writeManifestLocked(digest string, data []byte) error {
	manifestsDir := filepath.Join(c.baseDir, "manifests")
	tmpFile, err := os.CreateTemp(manifestsDir, digestDirName(digest)+".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmpFile.Name()
	if _, err := tmpFile.Write(data); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmpFile.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Chmod(tmpPath, 0o444); err != nil { //winsec:not-protection immutable read-only app snapshot manifest permissions
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, c.manifestPath(digest)); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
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

	tmpFile, err := os.CreateTemp(filepath.Join(c.baseDir, "blobs"), sha256Hex+".tmp-*")
	if err != nil {
		return fmt.Errorf("create blob temp file: %w", err)
	}
	tmpPath := tmpFile.Name()
	cleanup := func() {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
	}

	h := sha256.New()
	// Cap the read at expectedSize+1 so a corrupted or malicious stream cannot
	// exhaust disk space past the manifest-declared blob size.
	limited := io.LimitReader(rc, expectedSize+1)
	n, err := io.Copy(io.MultiWriter(tmpFile, h), limited)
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

// ReconcileLeases drops any persisted lease whose owning agentID is not in
// liveAgentIDs (called at broker start against live runtime containers so
// leases for containers that no longer exist are freed for eviction).
func (c *Cache) ReconcileLeases(liveAgentIDs map[string]bool) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	leasesRoot := filepath.Join(c.baseDir, "leases")
	digestDirs, err := os.ReadDir(leasesRoot)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}

	dropped := 0
	for _, dd := range digestDirs {
		if !dd.IsDir() {
			continue
		}
		dPath := filepath.Join(leasesRoot, dd.Name())
		files, err := os.ReadDir(dPath)
		if err != nil {
			continue
		}
		remaining := 0
		for _, f := range files {
			if f.IsDir() {
				continue
			}
			fPath := filepath.Join(dPath, f.Name())
			raw, readErr := os.ReadFile(fPath)
			agentID := strings.TrimSpace(string(raw))
			if readErr != nil || agentID == "" {
				agentID = f.Name()
			}
			if !liveAgentIDs[agentID] {
				if remErr := os.Remove(fPath); remErr == nil || os.IsNotExist(remErr) {
					dropped++
					continue
				}
			}
			remaining++
		}
		if remaining == 0 {
			_ = os.Remove(dPath)
		}
	}
	return dropped, nil
}

// UsageBytes returns the current disk usage of blobs and non-hardlinked
// materialized files in the cache.
func (c *Cache) UsageBytes() (int64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.usageBytesLocked()
}

func (c *Cache) usageBytesLocked() (int64, error) {
	var total int64
	blobsDir := filepath.Join(c.baseDir, "blobs")
	blobEntries, err := os.ReadDir(blobsDir)
	if err != nil && !os.IsNotExist(err) {
		return 0, err
	}
	for _, e := range blobEntries {
		if e.IsDir() || strings.Contains(e.Name(), ".tmp") {
			continue
		}
		if info, statErr := e.Info(); statErr == nil && info.Mode().IsRegular() {
			total += info.Size()
		}
	}
	// Count copied executable files in materialized snapshots (0444 files are
	// hardlinked to blobs/ and share their blocks).
	snapsDir := filepath.Join(c.baseDir, "snapshots")
	snapEntries, err := os.ReadDir(snapsDir)
	if err != nil && !os.IsNotExist(err) {
		return 0, err
	}
	for _, se := range snapEntries {
		if !se.IsDir() || strings.HasPrefix(se.Name(), ".tmp-") {
			continue
		}
		_ = filepath.Walk(filepath.Join(snapsDir, se.Name()), func(_ string, info os.FileInfo, walkErr error) error {
			if walkErr != nil || info.IsDir() || !info.Mode().IsRegular() {
				return nil
			}
			if info.Mode().Perm()&0o111 != 0 {
				total += info.Size()
			}
			return nil
		})
	}
	return total, nil
}

func (c *Cache) estimateNeededBytesLocked(manifest *appsnapshot.Manifest) int64 {
	var needed int64
	seenBlob := make(map[string]bool, len(manifest.Entries))
	for _, entry := range manifest.Entries {
		if !seenBlob[entry.SHA256] {
			seenBlob[entry.SHA256] = true
			if info, err := os.Stat(c.blobPath(entry.SHA256)); err != nil || !info.Mode().IsRegular() || info.Size() != entry.Size {
				needed += entry.Size
			}
		}
		if entry.Mode&0o111 != 0 {
			needed += entry.Size
		}
	}
	return needed
}

// ensureCapacityLocked checks whether neededBytes fits within c.maxBytes,
// evicting unleased snapshots in LRU order and then unreferenced blobs.
// Never evicts a leased snapshot. Returns ErrCacheFull if the snapshot still
// cannot fit after evicting everything unleased.
func (c *Cache) ensureCapacityLocked(neededBytes int64, incoming *appsnapshot.Manifest) error {
	if c.maxBytes <= 0 {
		return nil
	}
	usage, err := c.usageBytesLocked()
	if err != nil {
		return fmt.Errorf("measure appcache usage: %w", err)
	}
	if usage+neededBytes <= c.maxBytes {
		return nil
	}

	// Collect all unleased materialized snapshots sorted oldest-first (LRU).
	type candidate struct {
		dirName string
		modTime time.Time
	}
	snapsDir := filepath.Join(c.baseDir, "snapshots")
	entries, err := os.ReadDir(snapsDir)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("read snapshots dir for eviction: %w", err)
	}
	var unleased []candidate
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".tmp-") {
			continue
		}
		if c.isLeasedDirNameLocked(e.Name()) {
			continue
		}
		modTime := time.Time{}
		if info, infoErr := e.Info(); infoErr == nil {
			modTime = info.ModTime()
		}
		unleased = append(unleased, candidate{dirName: e.Name(), modTime: modTime})
	}
	sort.Slice(unleased, func(i, j int) bool {
		if !unleased[i].modTime.Equal(unleased[j].modTime) {
			return unleased[i].modTime.Before(unleased[j].modTime)
		}
		return unleased[i].dirName < unleased[j].dirName
	})

	for _, cand := range unleased {
		snapPath := filepath.Join(snapsDir, cand.dirName)
		_ = makeTreeWritable(snapPath)
		_ = os.RemoveAll(snapPath)
		_ = os.Remove(filepath.Join(c.baseDir, "manifests", cand.dirName+".json"))
		_ = os.Remove(filepath.Join(c.baseDir, "leases", cand.dirName))

		// Sweep blobs no longer referenced by any remaining snapshot or incoming.
		c.sweepUnreferencedBlobsLocked(incoming)

		usage, err = c.usageBytesLocked()
		if err != nil {
			return fmt.Errorf("measure appcache usage after eviction: %w", err)
		}
		// Re-estimate neededBytes since an evicted blob may now be needed again
		// (only if incoming didn't protect it, though incoming protects its blobs).
		if usage+neededBytes <= c.maxBytes {
			return nil
		}
	}

	// Even if there were no unleased snapshots, sweep any dangling unreferenced blobs.
	c.sweepUnreferencedBlobsLocked(incoming)
	usage, err = c.usageBytesLocked()
	if err != nil {
		return fmt.Errorf("measure appcache usage after blob sweep: %w", err)
	}
	if usage+neededBytes > c.maxBytes {
		return fmt.Errorf("%w: usage=%d needed=%d max=%d", ErrCacheFull, usage, neededBytes, c.maxBytes)
	}
	return nil
}

func (c *Cache) isLeasedDirNameLocked(dirName string) bool {
	entries, err := os.ReadDir(filepath.Join(c.baseDir, "leases", dirName))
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

// sweepUnreferencedBlobsLocked removes blobs in blobs/ that are not referenced
// by any currently materialized snapshot's manifest or by incoming.
func (c *Cache) sweepUnreferencedBlobsLocked(incoming *appsnapshot.Manifest) {
	referenced := make(map[string]bool)
	if incoming != nil {
		for _, e := range incoming.Entries {
			referenced[e.SHA256] = true
		}
	}
	snapsDir := filepath.Join(c.baseDir, "snapshots")
	snapEntries, err := os.ReadDir(snapsDir)
	if err != nil {
		return
	}
	for _, se := range snapEntries {
		if !se.IsDir() || strings.HasPrefix(se.Name(), ".tmp-") {
			continue
		}
		mPath := filepath.Join(c.baseDir, "manifests", se.Name()+".json")
		raw, readErr := os.ReadFile(mPath)
		if readErr != nil {
			// If a materialized snapshot lacks its manifest file, abort blob sweep
			// so we never delete blobs still hardlinked by that snapshot.
			return
		}
		var m appsnapshot.Manifest
		if json.Unmarshal(raw, &m) != nil {
			return
		}
		for _, e := range m.Entries {
			referenced[e.SHA256] = true
		}
	}

	blobsDir := filepath.Join(c.baseDir, "blobs")
	blobEntries, err := os.ReadDir(blobsDir)
	if err != nil {
		return
	}
	for _, be := range blobEntries {
		if be.IsDir() || strings.Contains(be.Name(), ".tmp") {
			continue
		}
		if !referenced[be.Name()] {
			_ = os.Remove(filepath.Join(blobsDir, be.Name()))
		}
	}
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
