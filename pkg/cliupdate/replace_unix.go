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

//go:build unix

package cliupdate

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/GoogleCloudPlatform/scion/pkg/util/privatefs"
)

func makeExecutable(path string) error {
	return os.Chmod(path, 0o755)
}

// atomicReplace swaps targetPath with stagedPath on Unix:
//  1. Copy stagedPath to sibling temp file `<target-dir>/.scion.new.<rand>`,
//     Chmod(0o755), fsync.
//  2. Copy current targetPath to backup/<name> via privatefs and compute SHA-256.
//  3. Atomic os.Rename(newPath, targetPath) + fsync parent directory.
//  4. Post-swap self-check; on failure, atomically restore backup via os.Rename.
func atomicReplace(
	ctx context.Context,
	targetPath string,
	stagedPath string,
	updateTree *privatefs.Tree,
	prevVersion string,
	targetTag string,
	selfCheckFn func(ctx context.Context, binaryPath, expectedTag string) error,
) (backupName, backupSHA string, err error) {
	targetDir := filepath.Dir(targetPath)
	suffix, err := randomHex(8)
	if err != nil {
		return "", "", fmt.Errorf("generate temp suffix: %w", err)
	}
	newPath := filepath.Join(targetDir, ".scion.new."+suffix)

	if err := copyExecutableUnix(stagedPath, newPath); err != nil {
		_ = os.Remove(newPath)
		return "", "", fmt.Errorf("stage sibling binary: %w", err)
	}
	cleanupNew := true
	defer func() {
		if cleanupNew {
			_ = os.Remove(newPath)
		}
	}()

	backupName = backupBinaryFilename(prevVersion, "unix")
	backupRel := filepath.Join(backupSubdir, backupName)
	backupSHA, err = copyFileToPrivateTree(targetPath, updateTree, backupRel)
	if err != nil {
		return "", "", fmt.Errorf("backup current binary: %w", err)
	}
	backupAbs := filepath.Join(updateTree.Anchor(), backupRel)

	if err := os.Rename(newPath, targetPath); err != nil {
		return "", "", fmt.Errorf("atomic rename %s -> %s: %w", newPath, targetPath, err)
	}
	cleanupNew = false
	_ = fsyncDirUnix(targetDir)

	if selfCheckFn != nil {
		if checkErr := selfCheckFn(ctx, targetPath, targetTag); checkErr != nil {
			// Roll back atomically from backup.
			restoreTmp := filepath.Join(targetDir, ".scion.rollback."+suffix)
			if rerr := copyExecutableUnix(backupAbs, restoreTmp); rerr != nil {
				_ = os.Remove(restoreTmp)
				return "", "", fmt.Errorf("post-swap self-check failed (%v) and rollback staging failed: %w", checkErr, rerr)
			}
			if rerr := os.Rename(restoreTmp, targetPath); rerr != nil {
				_ = os.Remove(restoreTmp)
				return "", "", fmt.Errorf("post-swap self-check failed (%v) and rollback rename failed: %w", checkErr, rerr)
			}
			_ = fsyncDirUnix(targetDir)
			return "", "", fmt.Errorf("post-swap self-check failed (rolled back to %s): %w", SanitizeVersionForDisplay(prevVersion), checkErr)
		}
	}

	return backupName, backupSHA, nil
}

func copyExecutableUnix(srcPath, dstPath string) error {
	src, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()

	dst, err := os.OpenFile(dstPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o755)
	if err != nil {
		return err
	}
	n, copyErr := io.Copy(dst, io.LimitReader(src, MaxArchiveSize+1))
	chmodErr := dst.Chmod(0o755)
	syncErr := dst.Sync()
	closeErr := dst.Close()
	if copyErr != nil {
		return copyErr
	}
	if n > MaxArchiveSize {
		_ = os.Remove(dstPath)
		return fmt.Errorf("binary %s exceeds maximum size of %d bytes", srcPath, MaxArchiveSize)
	}
	if chmodErr != nil {
		return chmodErr
	}
	if syncErr != nil {
		return syncErr
	}
	return closeErr
}

func fsyncDirUnix(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	return d.Sync()
}
