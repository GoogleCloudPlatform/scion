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

//go:build windows

package cliupdate

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/GoogleCloudPlatform/scion/pkg/util/privatefs"
)

func makeExecutable(string) error {
	return nil
}

// atomicReplace swaps targetPath with stagedPath on Windows using the
// running-executable rename dance:
//  1. os.Lstat symlink/reparse-point guard on `<target>.old` before removal.
//  2. Copy stagedPath to sibling `<target-dir>\.scion.new.<rand>.exe`.
//  3. Copy current targetPath to backup\<name>.exe via privatefs.
//  4. Rename running targetPath -> `<target>.old`.
//  5. Rename newPath -> targetPath (restoring `<target>.old` on failure).
//  6. Post-swap self-check (restoring `<target>.old` on failure).
//  7. Best-effort removal of `<target>.old` after Lstat regular-file check.
func atomicReplace(
	ctx context.Context,
	targetPath string,
	stagedPath string,
	updateTree *privatefs.Tree,
	prevVersion string,
	targetTag string,
	selfCheckFn func(ctx context.Context, binaryPath, expectedTag string) error,
) (backupName, backupSHA string, err error) {
	oldPath := targetPath + ".old"
	if err := CheckStaleOldBinaryGuard(oldPath); err != nil {
		return "", "", err
	}

	targetDir := filepath.Dir(targetPath)
	suffix, err := randomHex(8)
	if err != nil {
		return "", "", fmt.Errorf("generate temp suffix: %w", err)
	}
	newPath := filepath.Join(targetDir, ".scion.new."+suffix+".exe")

	if err := copyFileWindows(stagedPath, newPath); err != nil {
		_ = os.Remove(newPath)
		return "", "", fmt.Errorf("stage sibling binary: %w", err)
	}
	cleanupNew := true
	defer func() {
		if cleanupNew {
			_ = os.Remove(newPath)
		}
	}()

	backupName = backupBinaryFilename(prevVersion, "windows")
	backupRel := filepath.Join(backupSubdir, backupName)
	backupSHA, err = copyFileToPrivateTree(targetPath, updateTree, backupRel)
	if err != nil {
		return "", "", fmt.Errorf("backup current binary: %w", err)
	}

	if err := os.Rename(targetPath, oldPath); err != nil {
		return "", "", fmt.Errorf("rename running binary %s -> %s: %w", targetPath, oldPath, err)
	}

	if err := os.Rename(newPath, targetPath); err != nil {
		// Restore the original binary immediately.
		_ = os.Rename(oldPath, targetPath)
		return "", "", fmt.Errorf("rename staged binary %s -> %s: %w", newPath, targetPath, err)
	}
	cleanupNew = false

	if selfCheckFn != nil {
		if checkErr := selfCheckFn(ctx, targetPath, targetTag); checkErr != nil {
			failedPath := targetPath + ".failed." + suffix
			if mvErr := os.Rename(targetPath, failedPath); mvErr != nil {
				return "", "", fmt.Errorf("post-swap self-check failed (%v) and moving %s aside to %s failed: %w", checkErr, targetPath, failedPath, mvErr)
			}
			if rerr := os.Rename(oldPath, targetPath); rerr != nil {
				return "", "", fmt.Errorf("post-swap self-check failed (%v); moved %s to %s, but restoring %s to %s failed: %w", checkErr, targetPath, failedPath, oldPath, targetPath, rerr)
			}
			_ = os.Remove(failedPath)
			return "", "", fmt.Errorf("post-swap self-check failed (restored %s): %w", SanitizeVersionForDisplay(prevVersion), checkErr)
		}
	}

	// Best-effort removal of <target>.old; if still locked by the running
	// process, the next update invocation cleans it up after CheckStaleOldBinaryGuard.
	_ = CheckStaleOldBinaryGuard(oldPath)
	return backupName, backupSHA, nil
}

func copyFileWindows(srcPath, dstPath string) error {
	src, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()

	dst, err := os.OpenFile(dstPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	n, copyErr := io.Copy(dst, io.LimitReader(src, MaxArchiveSize+1))
	syncErr := dst.Sync()
	closeErr := dst.Close()
	if copyErr != nil {
		return copyErr
	}
	if n > MaxArchiveSize {
		_ = os.Remove(dstPath)
		return fmt.Errorf("binary %s exceeds maximum size of %d bytes", srcPath, MaxArchiveSize)
	}
	if syncErr != nil {
		return syncErr
	}
	return closeErr
}
