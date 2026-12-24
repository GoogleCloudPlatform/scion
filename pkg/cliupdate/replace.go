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

package cliupdate

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/scionfs"
	"github.com/GoogleCloudPlatform/scion/pkg/util/filelock"
	"github.com/GoogleCloudPlatform/scion/pkg/util/pathcanon"
	"github.com/GoogleCloudPlatform/scion/pkg/util/privatefs"
)

const (
	updateSubdir  = "update"
	stagingSubdir = "staging"
	backupSubdir  = "backup"
	lockFilename  = "update.lock"
	stateFilename = "state.json"
	lockWait      = 10 * time.Second
)

// ErrPackageManagerManaged is returned when the running binary is managed by
// a package manager and --force-replace was not specified.
var ErrPackageManagerManaged = errors.New("scion installation is managed by a package manager")

// ErrNoBackup is returned by Rollback when no valid backup exists.
var ErrNoBackup = errors.New("no previous CLI binary backup available for rollback")

// UpdateState is persisted in ~/.scion/update/state.json for rollback.
type UpdateState struct {
	PreviousVersion    string    `json:"previous_version"`
	PreviousBackupName string    `json:"previous_backup_name"`
	PreviousSHA256     string    `json:"previous_sha256"`
	TargetPath         string    `json:"target_path"`
	UpdatedAt          time.Time `json:"updated_at"`
}

// PackageManagerInfo describes a detected package-manager installation.
type PackageManagerInfo struct {
	Name           string
	UpgradeCommand string
}

// DetectPackageManager checks whether exePath looks like a package-manager-managed
// scion installation on goos.
func DetectPackageManager(exePath, goos string) *PackageManagerInfo {
	norm := strings.ReplaceAll(exePath, "\\", "/")
	lower := strings.ToLower(norm)

	// Homebrew (macOS Apple Silicon, Intel macOS, Linuxbrew)
	if strings.Contains(norm, "/opt/homebrew/Cellar/") ||
		strings.Contains(norm, "/usr/local/Cellar/") ||
		strings.Contains(norm, "/home/linuxbrew/.linuxbrew/Cellar/") {
		return &PackageManagerInfo{Name: "Homebrew", UpgradeCommand: "brew upgrade scion"}
	}

	// Scoop (Windows)
	if strings.Contains(lower, "/scoop/apps/scion/") {
		return &PackageManagerInfo{Name: "Scoop", UpgradeCommand: "scoop update scion"}
	}

	// Winget (Windows)
	if strings.Contains(lower, "/microsoft/winget/packages/") ||
		strings.Contains(lower, "/windowsapps/") {
		return &PackageManagerInfo{Name: "Winget", UpgradeCommand: "winget upgrade scion"}
	}

	// System package paths on Unix (dpkg/rpm/etc.)
	if goos != "windows" && (norm == "/usr/bin/scion" || norm == "/usr/sbin/scion") {
		return &PackageManagerInfo{Name: "system package manager", UpgradeCommand: "use your OS package manager to upgrade scion"}
	}

	return nil
}

// ResolveExecutable resolves the canonical path of the running scion binary.
func ResolveExecutable() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("locate current executable: %w", err)
	}
	resolved, err := filepath.EvalSymlinks(exe)
	if err != nil {
		return "", fmt.Errorf("resolve executable symlinks for %s: %w", exe, err)
	}
	return resolved, nil
}

// CheckDirWritable verifies the current user can create and remove a file in
// dir before starting any download. Never invokes sudo.
func CheckDirWritable(dir string) error {
	f, err := os.CreateTemp(dir, ".scion-write-check-*")
	if err != nil {
		return fmt.Errorf("target directory %s is not writable (re-run with appropriate permissions or install scion in a user-writable directory): %w", dir, err)
	}
	name := f.Name()
	_ = f.Close()
	_ = os.Remove(name)
	return nil
}

// AcquireUpdateLock opens ~/.scion/update via privatefs and acquires an
// exclusive advisory lock on update.lock. It refuses a symlink or reparse
// point at updateDir before opening or creating lock state.
func AcquireUpdateLock(updateDir string) (*privatefs.Tree, *filelock.Lock, error) {
	if info, err := os.Lstat(updateDir); err == nil {
		if scionfs.IsSymlinkOrReparse(info.Mode()) {
			return nil, nil, fmt.Errorf("refusing symlinked update directory %s: %w", updateDir, scionfs.ErrSymlink)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, nil, fmt.Errorf("stat update directory %s: %w", updateDir, err)
	}
	tree, err := privatefs.OpenTree(updateDir, privatefs.TreeOptions{CreateAnchor: true})
	if err != nil {
		return nil, nil, fmt.Errorf("open private update directory %s: %w", updateDir, err)
	}
	lockPath := filepath.Join(tree.Anchor(), lockFilename)
	lock, err := filelock.Acquire(lockPath, 0o600, lockWait)
	if err != nil {
		_ = tree.Close()
		return nil, nil, fmt.Errorf("acquire update lock %s: %w", lockPath, err)
	}
	return tree, lock, nil
}

func readState(tree *privatefs.Tree) (*UpdateState, error) {
	data, err := tree.ReadPrivate(stateFilename, 1<<20)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, ErrNoBackup
		}
		return nil, fmt.Errorf("read update state: %w", err)
	}
	var st UpdateState
	if err := json.Unmarshal(data, &st); err != nil {
		return nil, fmt.Errorf("parse update state: %w", err)
	}
	return &st, nil
}

func writeState(tree *privatefs.Tree, st *UpdateState) error {
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal update state: %w", err)
	}
	data = append(data, '\n')
	if err := tree.WriteFile(stateFilename, data, privatefs.Private); err != nil {
		return fmt.Errorf("write update state: %w", err)
	}
	return nil
}

func backupBinaryFilename(prevVersion, goos string) string {
	sanitized := sanitizeFilenameToken(prevVersion)
	if sanitized == "" {
		sanitized = "previous"
	}
	name := "scion-" + sanitized
	if goos == "windows" {
		name += ".exe"
	}
	return name
}

func sanitizeFilenameToken(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), "._")
	if len(out) > 64 {
		out = out[:64]
	}
	return out
}

func randomHex(nBytes int) (string, error) {
	buf := make([]byte, nBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

// copyFileToPrivateTree copies srcPath into tree at relPath with Private
// protection and returns the file's lowercase hex SHA-256.
func copyFileToPrivateTree(srcPath string, tree *privatefs.Tree, relPath string) (string, error) {
	src, err := os.Open(srcPath)
	if err != nil {
		return "", fmt.Errorf("open source %s: %w", srcPath, err)
	}
	defer func() { _ = src.Close() }()

	if dir := filepath.Dir(relPath); dir != "." && dir != "" {
		if err := tree.MkdirAll(dir, privatefs.Private); err != nil {
			return "", fmt.Errorf("create private dir %s: %w", dir, err)
		}
	}

	// Remove any pre-existing file at relPath (never following symlinks) before
	// creating an exclusive private destination.
	destAbs := filepath.Join(tree.Anchor(), relPath)
	if info, statErr := os.Lstat(destAbs); statErr == nil {
		if scionfs.IsSymlinkOrReparse(info.Mode()) {
			return "", fmt.Errorf("refusing symlink/reparse point at backup path %s", destAbs)
		}
		if err := os.Remove(destAbs); err != nil {
			return "", fmt.Errorf("replace existing backup %s: %w", destAbs, err)
		}
	}

	dst, err := tree.Create(relPath, true, privatefs.Private)
	if err != nil {
		return "", fmt.Errorf("create backup %s: %w", relPath, err)
	}
	h := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(dst, h), io.LimitReader(src, MaxArchiveSize+1))
	syncErr := dst.Sync()
	closeErr := dst.Close()
	if copyErr != nil {
		return "", fmt.Errorf("copy backup %s: %w", relPath, copyErr)
	}
	if n > MaxArchiveSize {
		_ = os.Remove(destAbs)
		return "", fmt.Errorf("backup source %s exceeds maximum size of %d bytes", srcPath, MaxArchiveSize)
	}
	if syncErr != nil {
		return "", fmt.Errorf("sync backup %s: %w", relPath, syncErr)
	}
	if closeErr != nil {
		return "", fmt.Errorf("close backup %s: %w", relPath, closeErr)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func sha256File(path string) (string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if scionfs.IsSymlinkOrReparse(info.Mode()) {
		return "", fmt.Errorf("refusing symlink/reparse point at %s", path)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("refusing non-regular file at %s", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, io.LimitReader(f, MaxArchiveSize+1)); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// pruneOldBackups keeps only keepName inside backupDir, removing older regular
// files safely via RemoveEntrySafe.
func pruneOldBackups(updateRoot, backupDir, keepName string) {
	ok, err := pathcanon.Within(updateRoot, backupDir)
	if err != nil || !ok {
		return
	}
	entries, err := os.ReadDir(backupDir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.Name() == keepName {
			continue
		}
		if err := pathcanon.ValidName(e.Name()); err != nil {
			continue
		}
		p := filepath.Join(backupDir, e.Name())
		_ = RemoveEntrySafe(backupDir, p)
	}
}

// RemoveEntrySafe removes a single file or symlink target inside rootDir after
// verifying pathcanon.Within containment and refusing to recurse through
// symlinks/reparse points. Never uses unconfined os.RemoveAll.
func RemoveEntrySafe(rootDir, target string) error {
	info, err := os.Lstat(target)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	if scionfs.IsSymlinkOrReparse(info.Mode()) {
		return fmt.Errorf("refusing symlink or reparse point at %s", target)
	}
	ok, err := pathcanon.Within(rootDir, target)
	if err != nil {
		return fmt.Errorf("containment check for %s: %w", target, err)
	}
	if !ok {
		return fmt.Errorf("refusing cleanup outside root %s: %s", rootDir, target)
	}
	if info.IsDir() {
		return RemoveDirSafe(rootDir, target)
	}
	return os.Remove(target)
}

// RemoveDirSafe removes targetDir and its contents file-by-file inside rootDir
// without calling os.RemoveAll and without following symlinks or reparse points.
func RemoveDirSafe(rootDir, targetDir string) error {
	info, err := os.Lstat(targetDir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	if scionfs.IsSymlinkOrReparse(info.Mode()) {
		return fmt.Errorf("refusing symlink or reparse point directory %s", targetDir)
	}
	if !info.IsDir() {
		return fmt.Errorf("not a directory: %s", targetDir)
	}
	ok, err := pathcanon.Within(rootDir, targetDir)
	if err != nil {
		return fmt.Errorf("containment check for %s: %w", targetDir, err)
	}
	if !ok {
		return fmt.Errorf("refusing directory cleanup outside root %s: %s", rootDir, targetDir)
	}

	entries, err := os.ReadDir(targetDir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		child := filepath.Join(targetDir, e.Name())
		cinfo, lerr := os.Lstat(child)
		if lerr != nil {
			if errors.Is(lerr, fs.ErrNotExist) {
				continue
			}
			return lerr
		}
		if scionfs.IsSymlinkOrReparse(cinfo.Mode()) {
			return fmt.Errorf("refusing symlink or reparse point at %s during cleanup", child)
		}
		if cinfo.IsDir() {
			if err := RemoveDirSafe(rootDir, child); err != nil {
				return err
			}
			continue
		}
		if err := os.Remove(child); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return os.Remove(targetDir)
}

// CheckStaleOldBinaryGuard verifies that if oldPath (<target>.old) exists, it
// is a regular file and NOT a symlink or reparse point. If it is a symlink or
// reparse point, it fails closed and does not remove it. If it is a regular
// file, it removes it best-effort.
func CheckStaleOldBinaryGuard(oldPath string) error {
	info, err := os.Lstat(oldPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("stat stale backup %s: %w", oldPath, err)
	}
	if scionfs.IsSymlinkOrReparse(info.Mode()) {
		return fmt.Errorf("refusing symlink or reparse point at %s", oldPath)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("refusing non-regular file at %s", oldPath)
	}
	if err := os.Remove(oldPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove stale backup %s: %w", oldPath, err)
	}
	return nil
}

// currentPlatform returns runtime.GOOS and runtime.GOARCH.
func currentPlatform() (string, string) {
	return runtime.GOOS, runtime.GOARCH
}
