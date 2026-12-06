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

package appbinding

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"

	"github.com/GoogleCloudPlatform/scion/pkg/appsnapshot"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
)

// MaterializeToSharedRoot realizes an immutable snapshot tree into
// <sharedRoot>/[<subPathRoot>/]apps/sha256-<hex>/ using tmp-then-rename so
// Kubernetes and Cloud Run runtimes can mount it read-only via subPath or
// inline NFS (mode M2, design §4.5).
//
// Materialization is idempotent: if the target directory already exists, it
// returns immediately without modifying the immutable tree.
func MaterializeToSharedRoot(
	ctx context.Context,
	sharedRoot string,
	subPathRoot string,
	manifest *appsnapshot.Manifest,
	stor storage.Storage,
	hubID string,
) (string, error) {
	if sharedRoot == "" {
		return "", fmt.Errorf("shared root is required for M2 snapshot materialization")
	}
	if stor == nil {
		return "", fmt.Errorf("blob storage is not configured")
	}
	if manifest == nil {
		return "", fmt.Errorf("snapshot manifest is nil")
	}
	if err := manifest.Validate(); err != nil {
		return "", fmt.Errorf("invalid snapshot manifest: %w", err)
	}
	digest := manifest.Digest()
	subPath, err := appsnapshot.SharedSubPath(subPathRoot, digest)
	if err != nil {
		return "", err
	}
	destDir := filepath.Join(sharedRoot, filepath.FromSlash(subPath))
	if info, err := os.Stat(destDir); err == nil && info.IsDir() {
		return destDir, nil
	}

	appsParent := filepath.Dir(destDir)
	if err := os.MkdirAll(appsParent, 0o755); err != nil {
		return "", fmt.Errorf("create shared apps dir: %w", err)
	}

	tmpDir, err := os.MkdirTemp(appsParent, ".tmp-"+appsnapshot.DigestDirName(digest)+"-*")
	if err != nil {
		return "", fmt.Errorf("create M2 staging dir: %w", err)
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
				return "", fmt.Errorf("mkdir %s: %w", entry.Path, err)
			}
			for cur := dir; cur != tmpDir && cur != "." && cur != string(filepath.Separator); cur = filepath.Dir(cur) {
				if !seenDirs[cur] {
					seenDirs[cur] = true
					createdDirs = append(createdDirs, cur)
				}
			}
		}

		if err := streamVerifiedBlobToFile(ctx, stor, hubID, entry, target); err != nil {
			cleanupTmp()
			return "", fmt.Errorf("materialize %s: %w", entry.Path, err)
		}
	}

	// Set all directories to 0555 bottom-up (deepest first).
	sort.Slice(createdDirs, func(i, j int) bool {
		return len(createdDirs[i]) > len(createdDirs[j])
	})
	for _, d := range createdDirs {
		if err := os.Chmod(d, 0o555); err != nil { //winsec:not-protection immutable read-only M2 app snapshot permissions
			cleanupTmp()
			return "", fmt.Errorf("chmod dir %s: %w", d, err)
		}
	}
	if err := os.Chmod(tmpDir, 0o555); err != nil { //winsec:not-protection immutable read-only M2 app snapshot permissions
		cleanupTmp()
		return "", fmt.Errorf("chmod snapshot root: %w", err)
	}

	if err := os.Rename(tmpDir, destDir); err != nil {
		cleanupTmp()
		// Another Hub replica may have materialized concurrently.
		if info, statErr := os.Stat(destDir); statErr == nil && info.IsDir() {
			return destDir, nil
		}
		return "", fmt.Errorf("rename M2 snapshot dir: %w", err)
	}

	return destDir, nil
}

// RemoveFromSharedRoot deletes an M2 materialized snapshot tree from
// <sharedRoot>/[<subPathRoot>/]apps/sha256-<hex>/ (called by Hub snapshot GC).
// Returns (true, nil) if a tree existed and was removed, (false, nil) if absent.
func RemoveFromSharedRoot(sharedRoot, subPathRoot, digest string) (bool, error) {
	if sharedRoot == "" {
		return false, nil
	}
	subPath, err := appsnapshot.SharedSubPath(subPathRoot, digest)
	if err != nil {
		return false, err
	}
	destDir := filepath.Join(sharedRoot, filepath.FromSlash(subPath))
	if _, err := os.Stat(destDir); err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	_ = makeTreeWritable(destDir)
	if err := os.RemoveAll(destDir); err != nil {
		return false, fmt.Errorf("remove M2 snapshot dir %s: %w", digest, err)
	}
	return true, nil
}

func streamVerifiedBlobToFile(ctx context.Context, stor storage.Storage, hubID string, entry appsnapshot.Entry, target string) error {
	rc, _, err := stor.Download(ctx, appsnapshot.BlobStoragePath(hubID, entry.SHA256))
	if err != nil {
		return fmt.Errorf("download blob %s: %w", entry.SHA256, err)
	}
	defer func() { _ = rc.Close() }()

	f, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	h := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(f, h), io.LimitReader(rc, entry.Size+1))
	closeErr := f.Close()
	if copyErr != nil {
		return copyErr
	}
	if closeErr != nil {
		return closeErr
	}
	if n != entry.Size {
		return fmt.Errorf("blob %s size mismatch: got %d, want %d", entry.SHA256, n, entry.Size)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != entry.SHA256 {
		return fmt.Errorf("blob %s sha256 mismatch: got %s", entry.SHA256, got)
	}
	roMode := os.FileMode(0o444)
	if entry.Mode&0o111 != 0 {
		roMode = 0o555
	}
	return os.Chmod(target, roMode) //winsec:not-protection immutable read-only M2 app snapshot permissions
}

func makeTreeWritable(root string) error {
	return filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		if info.IsDir() {
			_ = os.Chmod(p, 0o755) //winsec:not-protection restoring write bit before removing M2 snapshot dir
		}
		return nil
	})
}
