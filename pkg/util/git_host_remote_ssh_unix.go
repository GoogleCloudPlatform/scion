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

package util

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/util/privatefs"
)

// DefaultStaleHostGitSSHDirAge is the minimum age a scion-ssh-* directory must
// reach before SweepStaleHostGitSSHDirs removes it.
const DefaultStaleHostGitSSHDirAge = 5 * time.Minute

const (
	sshTempDirPrefix           = "scion-ssh-"
	containerSSHStageDirPrefix = "scion-ssh-stage-"
)

// ErrNoHostTmpfs is returned by WriteHostTmpfsGitSSHDir when neither
// $XDG_RUNTIME_DIR (on a verified tmpfs/ramfs mount) nor a safe sticky
// tmpfs /dev/shm is available on the host. Callers must not fall back to
// persistent disk or container environment variables.
var ErrNoHostTmpfs = errors.New("no memory-backed host tmpfs directory is available")

// Overridable in tests to exercise /dev/shm selection without mutating host mounts.
var (
	devShmCandidateDir = "/dev/shm"
	isTmpfsDirFn       = isTmpfsDir
)

// writeHostGitSSHFiles creates an ephemeral 0700 directory under the preferred
// private runtime directory ($XDG_RUNTIME_DIR when available and writable,
// otherwise os.TempDir) and writes the private key and known_hosts files with
// mode 0600 and O_EXCL via privatefs.
func writeHostGitSSHFiles(ident *SSHIdentity) (idPath, khPath string, cleanup func(), err error) {
	var dir string
	if ident.StrictTmpfs {
		dir, err = createStrictTmpfsSSHDir(sshTempDirPrefix)
	} else {
		dir, err = createPrivateSSHRuntimeDir()
	}
	if err != nil {
		return "", "", noopSSHCleanup, fmt.Errorf("host-side ssh git: create temp dir: %w", err)
	}

	var once sync.Once
	rmDir := func() {
		once.Do(func() {
			_ = os.RemoveAll(dir)
		})
	}

	tree, err := privatefs.OpenTree(dir, privatefs.TreeOptions{})
	if err != nil {
		rmDir()
		return "", "", noopSSHCleanup, fmt.Errorf("host-side ssh git: open private dir: %w", err)
	}
	defer func() { _ = tree.Close() }()

	if err := writePrivateFileExcl(tree, "id", ensureTrailingNewline(ident.PrivateKey)); err != nil {
		rmDir()
		return "", "", noopSSHCleanup, fmt.Errorf("host-side ssh git: write identity file: %w", err)
	}
	if err := writePrivateFileExcl(tree, "kh", ensureTrailingNewline(ident.KnownHosts)); err != nil {
		rmDir()
		return "", "", noopSSHCleanup, fmt.Errorf("host-side ssh git: write known_hosts file: %w", err)
	}

	return filepath.Join(dir, "id"), filepath.Join(dir, "kh"), rmDir, nil
}

// createPrivateSSHRuntimeDir creates a 0700 temp dir preferring:
//  1. $XDG_RUNTIME_DIR (typically a per-user tmpfs),
//  2. /dev/shm when it is a real (non-symlink), sticky, tmpfs-backed directory,
//  3. os.TempDir() as a last-resort fallback.
func createPrivateSSHRuntimeDir() (string, error) {
	if runtimeDir := os.Getenv("XDG_RUNTIME_DIR"); runtimeDir != "" {
		if fi, err := os.Stat(runtimeDir); err == nil && fi.IsDir() {
			if dir, err := os.MkdirTemp(runtimeDir, sshTempDirPrefix); err == nil {
				return dir, nil
			}
		}
	}
	if devShmCandidateDir != "" && isSafeTmpfsStickyDir(devShmCandidateDir) {
		if dir, err := os.MkdirTemp(devShmCandidateDir, sshTempDirPrefix); err == nil {
			return dir, nil
		}
	}
	return os.MkdirTemp("", sshTempDirPrefix)
}

// WriteHostTmpfsGitSSHDir creates a fresh 0700 directory strictly on a
// verified memory-backed host tmpfs ($XDG_RUNTIME_DIR if real non-symlink
// tmpfs/ramfs, else sticky tmpfs /dev/shm; never os.TempDir()) and writes
// id (0400), known_hosts (0444), and optional remote (0444) using O_EXCL
// via privatefs. The directory prefix starts with "scion-ssh-" so
// SweepStaleHostGitSSHDirs covers it as a crash backstop.
func WriteHostTmpfsGitSSHDir(keyPEM, knownHosts, remote string) (string, error) {
	if len(bytes.TrimSpace([]byte(keyPEM))) == 0 {
		return "", errHostGitSSHIdentityEmpty
	}
	if len(bytes.TrimSpace([]byte(knownHosts))) == 0 {
		return "", errHostGitSSHKnownHostEmpty
	}
	dir, err := createStrictTmpfsSSHDir(containerSSHStageDirPrefix)
	if err != nil {
		return "", err
	}
	cleanup := func() { _ = os.RemoveAll(dir) }

	tree, err := privatefs.OpenTree(dir, privatefs.TreeOptions{})
	if err != nil {
		cleanup()
		return "", fmt.Errorf("host tmpfs ssh staging: open private dir: %w", err)
	}
	defer func() { _ = tree.Close() }()

	if err := writeTmpfsSSHFileExcl(tree, "id", ensureTrailingNewline([]byte(keyPEM)), 0o400); err != nil {
		cleanup()
		return "", fmt.Errorf("host tmpfs ssh staging: write id: %w", err)
	}
	if err := writeTmpfsSSHFileExcl(tree, "known_hosts", ensureTrailingNewline([]byte(knownHosts)), 0o444); err != nil {
		cleanup()
		return "", fmt.Errorf("host tmpfs ssh staging: write known_hosts: %w", err)
	}
	if r := strings.TrimSpace(remote); r != "" {
		if err := writeTmpfsSSHFileExcl(tree, "remote", []byte(r+"\n"), 0o444); err != nil {
			cleanup()
			return "", fmt.Errorf("host tmpfs ssh staging: write remote: %w", err)
		}
	}
	return dir, nil
}

// RemoveHostTmpfsGitSSHDir safely removes a host tmpfs staging directory
// previously created by WriteHostTmpfsGitSSHDir (for example, looked up from a
// container label after a broker restart). It refuses symlinks, paths whose
// basename does not carry the container staging prefix, directories not owned
// by the current effective UID with mode 0700, or paths outside a verified
// tmpfs/ramfs mount.
func RemoveHostTmpfsGitSSHDir(dir string) {
	if dir == "" {
		return
	}
	clean := filepath.Clean(dir)
	if !filepath.IsAbs(clean) || !strings.HasPrefix(filepath.Base(clean), containerSSHStageDirPrefix) {
		return
	}
	fi, err := os.Lstat(clean)
	if err != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() || fi.Mode().Perm() != 0o700 {
		return
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || st.Uid != uint32(os.Getuid()) {
		return
	}
	if !isTmpfsDirFn(clean) {
		return
	}
	_ = os.RemoveAll(clean)
}

// SetHostGitSSHTmpfsHooksForTest overrides /dev/shm candidate path and tmpfs
// detection in tests and returns a restore function. For tests only.
func SetHostGitSSHTmpfsHooksForTest(devShm string, isTmpfs func(string) bool) func() {
	origDevShm := devShmCandidateDir
	origIsTmpfs := isTmpfsDirFn
	devShmCandidateDir = devShm
	isTmpfsDirFn = isTmpfs
	return func() {
		devShmCandidateDir = origDevShm
		isTmpfsDirFn = origIsTmpfs
	}
}

func createStrictTmpfsSSHDir(prefix string) (string, error) {
	if runtimeDir := os.Getenv("XDG_RUNTIME_DIR"); runtimeDir != "" {
		if isRealTmpfsDir(runtimeDir) {
			if dir, err := os.MkdirTemp(runtimeDir, prefix); err == nil {
				return dir, nil
			}
		}
	}
	if devShmCandidateDir != "" && isSafeTmpfsStickyDir(devShmCandidateDir) {
		if dir, err := os.MkdirTemp(devShmCandidateDir, prefix); err == nil {
			return dir, nil
		}
	}
	return "", ErrNoHostTmpfs
}

func isRealTmpfsDir(dir string) bool {
	fi, err := os.Lstat(dir)
	if err != nil {
		return false
	}
	if !fi.Mode().IsDir() || fi.Mode()&os.ModeSymlink != 0 {
		return false
	}
	return isTmpfsDirFn(dir)
}

func writeTmpfsSSHFileExcl(tree *privatefs.Tree, name string, data []byte, mode os.FileMode) error {
	f, err := tree.Create(name, true, privatefs.ForMode(mode))
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Chmod(mode); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// isSafeTmpfsStickyDir reports whether dir is a real directory (not a symlink),
// has the sticky bit set (so other users cannot unlink or replace entries), and
// resides on a memory-backed tmpfs/ramfs mount.
func isSafeTmpfsStickyDir(dir string) bool {
	fi, err := os.Lstat(dir)
	if err != nil {
		return false
	}
	if !fi.Mode().IsDir() || fi.Mode()&os.ModeSymlink != 0 {
		return false
	}
	if fi.Mode()&os.ModeSticky == 0 {
		return false
	}
	return isTmpfsDirFn(dir)
}

// SweepStaleHostGitSSHDirs performs a best-effort cleanup of stale scion-ssh-*
// temp directories left behind by a prior crashed process (e.g. SIGKILL/OOM)
// across $XDG_RUNTIME_DIR, /dev/shm (when safe tmpfs), and os.TempDir().
//
// Safety invariants:
//   - Never follows symlinks (uses os.Lstat on every candidate).
//   - Only removes 0700 directories owned by the current effective UID.
//   - Only removes directories older than maxAge.
//   - Returns counts only; callers should log counts rather than paths.
func SweepStaleHostGitSSHDirs(maxAge time.Duration) (removed, failed int) {
	var roots []string
	if runtimeDir := os.Getenv("XDG_RUNTIME_DIR"); runtimeDir != "" {
		roots = append(roots, runtimeDir)
	}
	if devShmCandidateDir != "" && isSafeTmpfsStickyDir(devShmCandidateDir) {
		roots = append(roots, devShmCandidateDir)
	}
	if tmpDir := os.TempDir(); tmpDir != "" {
		roots = append(roots, tmpDir)
	}
	return sweepStaleSSHDirsInRoots(roots, maxAge, time.Now(), uint32(os.Getuid()))
}

func sweepStaleSSHDirsInRoots(roots []string, maxAge time.Duration, now time.Time, currentUID uint32) (removed, failed int) {
	seen := make(map[string]struct{}, len(roots))
	for _, root := range roots {
		if root == "" {
			continue
		}
		clean := filepath.Clean(root)
		if _, dup := seen[clean]; dup {
			continue
		}
		seen[clean] = struct{}{}

		entries, err := os.ReadDir(clean)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if !strings.HasPrefix(entry.Name(), sshTempDirPrefix) {
				continue
			}
			full := filepath.Join(clean, entry.Name())
			fi, err := os.Lstat(full)
			if err != nil {
				continue
			}
			if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() || fi.Mode().Perm() != 0o700 {
				continue
			}
			st, ok := fi.Sys().(*syscall.Stat_t)
			if !ok || st.Uid != currentUID {
				continue
			}
			if maxAge > 0 && now.Sub(fi.ModTime()) < maxAge {
				continue
			}
			if err := os.RemoveAll(full); err != nil {
				failed++
			} else {
				removed++
			}
		}
	}
	return removed, failed
}

func writePrivateFileExcl(tree *privatefs.Tree, name string, data []byte) error {
	f, err := tree.Create(name, true, privatefs.Private)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func ensureTrailingNewline(b []byte) []byte {
	if len(b) == 0 || bytes.HasSuffix(b, []byte("\n")) {
		return b
	}
	out := make([]byte, len(b)+1)
	copy(out, b)
	out[len(b)] = '\n'
	return out
}
