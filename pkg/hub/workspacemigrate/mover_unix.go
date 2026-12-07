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

package workspacemigrate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/GoogleCloudPlatform/scion/pkg/shareddirs"
)

const (
	maxPermissionScanEntries = 10000
	// localFinalizeMarker is written atomically into the recreated paths.Source
	// directory during local-backend post-rename finalization and removed once
	// finalization completes. Its presence positively identifies an interrupted
	// Move so a pre-rename destination conflict on an empty/fresh local project
	// (containing only .scion) is never misread as crash recovery.
	localFinalizeMarker = ".scion-migration-in-progress"
	// copyTempSuffix is appended to a destination file path during atomic file
	// copies in copyFileNoFollow. Using a deterministic suffix lets crash
	// recovery and Rollback identify and remove orphaned temp files left behind
	// by a hard kill between temp creation and rename.
	copyTempSuffix = ".scion-copy.tmp"
)

// OSMover implements Mover using Unix filesystem syscalls.
type OSMover struct{}

// DirExists reports whether path exists on disk (without following a final symlink).
func (OSMover) DirExists(path string) (bool, error) {
	_, err := os.Lstat(path)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return false, err
}

// SameFilesystem reports whether src and the nearest existing ancestor of
// dstParent reside on the same device (st_dev).
func (OSMover) SameFilesystem(src, dstParent string) (bool, error) {
	srcInfo, err := os.Stat(src)
	if err != nil {
		return false, err
	}
	srcStat, ok := srcInfo.Sys().(*syscall.Stat_t)
	if !ok {
		return false, fmt.Errorf("unexpected stat type for %s", src)
	}

	probe := filepath.Clean(dstParent)
	for {
		dstInfo, err := os.Stat(probe)
		if err == nil {
			dstStat, ok := dstInfo.Sys().(*syscall.Stat_t)
			if !ok {
				return false, fmt.Errorf("unexpected stat type for %s", probe)
			}
			return srcStat.Dev == dstStat.Dev, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return false, err
		}
		parent := filepath.Dir(probe)
		if parent == probe {
			return false, err
		}
		probe = parent
	}
}

// CountIrregularPermissions counts entries under src (without following
// symlinks) that are not writable by group gid (neither matching gid with
// group-write nor world-writable). Bounded by maxPermissionScanEntries.
func (OSMover) CountIrregularPermissions(src string, gid int) (int, error) {
	count := 0
	seen := 0
	errStop := errors.New("stop scan")
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if p == src {
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		seen++
		if seen > maxPermissionScanEntries {
			return errStop
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			return nil
		}
		mode := info.Mode().Perm()
		if mode&0o002 != 0 {
			return nil
		}
		if int(st.Gid) == gid && mode&0o020 != 0 {
			return nil
		}
		count++
		return nil
	})
	if err != nil && !errors.Is(err, errStop) {
		return count, err
	}
	return count, nil
}

// InspectMoveState determines whether the workspace move has not started,
// has completed, or is in an ambiguous state on disk.
//
// On shared backends, a completed move has Source absent and Dest present.
// On the local backend, Move copies .scion back to a recreated Source (using
// localFinalizeMarker while in progress), so a completed move has Dest present
// and Source either absent or a directory containing at most .scion,
// localFinalizeMarker, and any stale marker copy temp file.
func (OSMover) InspectMoveState(_ context.Context, paths Paths) (MoveState, error) {
	srcExists, err := (OSMover{}).DirExists(paths.Source)
	if err != nil {
		return MoveStateAmbiguous, fmt.Errorf("stat source: %w", err)
	}
	dstExists, err := (OSMover{}).DirExists(paths.Dest)
	if err != nil {
		return MoveStateAmbiguous, fmt.Errorf("stat dest: %w", err)
	}
	if srcExists && !dstExists {
		return MoveStateNotStarted, nil
	}
	if dstExists {
		if !srcExists {
			return MoveStateCompleted, nil
		}
		if paths.LocalBackend {
			onlyAllowed, inspectErr := dirContainsAtMostScionOrMarker(paths.Source)
			if inspectErr != nil {
				return MoveStateAmbiguous, fmt.Errorf("inspect local source dir: %w", inspectErr)
			}
			if onlyAllowed {
				return MoveStateCompleted, nil
			}
		}
	}
	return MoveStateAmbiguous, nil
}

// Move atomically renames paths.Source to paths.Dest, applies the shared-dir
// leaf contract to the top-level directory on shared backends, and on the local
// backend copies .scion back to paths.Source while leaving dest/.scion (and an
// empty dest/.scion/agents) in place so running container mounts stay attached
// (ptone/scion#11012 §2).
//
// moved is true only once os.Rename has moved paths.Source to paths.Dest (or
// when the move was already complete). Pre-rename errors return moved=false so
// callers do not roll back a foreign destination directory.
func (OSMover) Move(ctx context.Context, paths Paths) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	// Ensure parent shared-dirs/ directory exists.
	parentMode := os.FileMode(0o755)
	if !paths.LocalBackend {
		parentMode = 0o2755
	}
	if err := os.MkdirAll(paths.SharedDirsParent, parentMode); err != nil {
		return false, fmt.Errorf("ensure shared-dirs parent: %w", err)
	}
	if !paths.LocalBackend {
		// Ensure setgid bit on shared-dirs/ parent (os.MkdirAll is subject to umask).
		_ = unix.Chmod(paths.SharedDirsParent, 0o2755)
	}

	// Idempotency / crash-recovery check:
	// - If dest is present and source is absent, the rename already happened
	//   before finalizeMovedDest created source; run finalizeMovedDest.
	// - If both source and dest exist on the local backend, treat it as crash
	//   recovery ONLY when source carries localFinalizeMarker (proving we
	//   created source after renaming the original workspace) and contains no
	//   other entries besides .scion and localFinalizeMarker. Otherwise it is a
	//   pre-rename destination conflict and must fail closed without mutating
	//   anything.
	srcExists, err := (OSMover{}).DirExists(paths.Source)
	if err != nil {
		return false, fmt.Errorf("stat source: %w", err)
	}
	dstExists, err := (OSMover{}).DirExists(paths.Dest)
	if err != nil {
		return false, fmt.Errorf("stat dest: %w", err)
	}
	if dstExists && !srcExists {
		if err := finalizeMovedDest(paths); err != nil {
			return true, err
		}
		return true, nil
	}
	if dstExists && srcExists && paths.LocalBackend {
		if hasLocalFinalizeMarker(paths.Source) {
			onlyAllowed, inspectErr := dirContainsAtMostScionOrMarker(paths.Source)
			if inspectErr == nil && onlyAllowed {
				if err := finalizeMovedDest(paths); err != nil {
					return true, err
				}
				return true, nil
			}
		}
	}
	if !srcExists {
		return false, fmt.Errorf("source workspace missing: %s", paths.Source)
	}
	if dstExists {
		return false, fmt.Errorf("destination already exists: %s", paths.Dest)
	}

	if err := os.Rename(paths.Source, paths.Dest); err != nil {
		return false, fmt.Errorf("rename workspace to %s: %w", paths.Dest, err)
	}

	if err := finalizeMovedDest(paths); err != nil {
		return true, err
	}
	return true, nil
}

// FinalizeMove applies the idempotent post-rename backend contract for a move
// whose rename has already completed on disk. Unlike Move, it never renames
// paths.Source to paths.Dest and succeeds even on the local backend when
// finalizeMovedDest previously finished and removed localFinalizeMarker.
func (OSMover) FinalizeMove(ctx context.Context, paths Paths) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	dstExists, err := (OSMover{}).DirExists(paths.Dest)
	if err != nil {
		return fmt.Errorf("stat dest for finalize: %w", err)
	}
	if !dstExists {
		return fmt.Errorf("finalize move: destination missing: %s", paths.Dest)
	}
	srcExists, err := (OSMover{}).DirExists(paths.Source)
	if err != nil {
		return fmt.Errorf("stat source for finalize: %w", err)
	}
	if srcExists {
		if !paths.LocalBackend {
			return fmt.Errorf("finalize move: both source and destination exist on shared backend")
		}
		onlyAllowed, inspectErr := dirContainsAtMostScionOrMarker(paths.Source)
		if inspectErr != nil {
			return fmt.Errorf("inspect local source dir for finalize: %w", inspectErr)
		}
		if !onlyAllowed {
			return fmt.Errorf("finalize move: source contains unexpected entries: %s", paths.Source)
		}
	}
	return finalizeMovedDest(paths)
}

// hasLocalFinalizeMarker reports whether dir contains a regular (non-symlink)
// localFinalizeMarker file proving that Move already renamed the original
// source to dest and created dir for .scion finalization.
func hasLocalFinalizeMarker(dir string) bool {
	info, err := os.Lstat(filepath.Join(dir, localFinalizeMarker))
	if err != nil {
		return false
	}
	return info.Mode().IsRegular()
}

// dirContainsAtMostScionOrMarker reports whether dir is a real directory
// containing zero entries other than ".scion", localFinalizeMarker, and an
// orphaned regular ".scion" + copyTempSuffix temp file from an interrupted
// marker-file copy.
func dirContainsAtMostScionOrMarker(dir string) (bool, error) {
	info, err := os.Lstat(dir)
	if err != nil {
		return false, err
	}
	if info.Mode()&fs.ModeSymlink != 0 || !info.IsDir() {
		return false, nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, err
	}
	staleMarkerTmp := ".scion" + copyTempSuffix
	for _, entry := range entries {
		name := entry.Name()
		if name == ".scion" || name == localFinalizeMarker {
			continue
		}
		if name == staleMarkerTmp {
			tInfo, tErr := os.Lstat(filepath.Join(dir, name))
			if tErr == nil && tInfo.Mode().IsRegular() {
				continue
			}
		}
		return false, nil
	}
	return true, nil
}

// ensureLocalSourceWithMarker ensures paths.Source exists and contains
// localFinalizeMarker. When paths.Source does not yet exist, it stages the
// marker inside a sibling temp directory and renames it into place atomically
// so paths.Source never exists without the marker during finalization.
func ensureLocalSourceWithMarker(source string) error {
	if _, err := os.Lstat(source); err == nil {
		markerPath := filepath.Join(source, localFinalizeMarker)
		fd, openErr := unix.Open(markerPath, unix.O_WRONLY|unix.O_CREAT|unix.O_TRUNC|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
		if openErr != nil {
			return fmt.Errorf("write finalize marker: %w", openErr)
		}
		return unix.Close(fd)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("lstat %s: %w", source, err)
	}

	parent := filepath.Dir(source)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return fmt.Errorf("ensure parent %s: %w", parent, err)
	}
	tmpDir, err := os.MkdirTemp(parent, ".scion-mig-src-*")
	if err != nil {
		return fmt.Errorf("create staging dir: %w", err)
	}
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.RemoveAll(tmpDir)
		}
	}()
	if err := unix.Chmod(tmpDir, 0o755); err != nil {
		return fmt.Errorf("chmod staging dir: %w", err)
	}
	markerPath := filepath.Join(tmpDir, localFinalizeMarker)
	fd, err := unix.Open(markerPath, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return fmt.Errorf("create finalize marker: %w", err)
	}
	if err := unix.Close(fd); err != nil {
		return fmt.Errorf("close finalize marker: %w", err)
	}
	if err := os.Rename(tmpDir, source); err != nil {
		return fmt.Errorf("install local project dir for .scion: %w", err)
	}
	cleanupTmp = false
	return nil
}

// finalizeMovedDest applies the idempotent post-rename backend contract:
// top-level leaf mode + default ACL on shared backends, or copy-and-leave
// .scion (moving only agents/* children) on the local backend.
func finalizeMovedDest(paths Paths) error {
	if !paths.LocalBackend {
		if err := applyTopLevelLeafContract(paths.Dest); err != nil {
			return fmt.Errorf("apply shared-dir leaf contract: %w", err)
		}
		return nil
	}

	// On the local backend, leave dest/.scion (and dest/.scion/agents as an
	// empty directory) in place so running Docker/Podman containers do not
	// suffer Linux VFS detach_mounts() on /workspace/.scion or its tmpfs mask.
	movedScion := filepath.Join(paths.Dest, ".scion")
	info, statErr := os.Lstat(movedScion)
	if statErr != nil {
		if errors.Is(statErr, fs.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("stat moved .scion: %w", statErr)
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return fmt.Errorf("refusing to copy symlink %s", movedScion)
	}

	if err := ensureLocalSourceWithMarker(paths.Source); err != nil {
		return fmt.Errorf("recreate local project dir for .scion: %w", err)
	}
	targetScion := filepath.Join(paths.Source, ".scion")

	switch {
	case info.Mode().IsRegular():
		if err := copyFileNoFollow(movedScion, targetScion, 0o644); err != nil {
			return fmt.Errorf("copy .scion marker file: %w", err)
		}
	case info.IsDir():
		if err := copyScionDirAndMoveAgents(movedScion, targetScion); err != nil {
			return fmt.Errorf("copy .scion directory: %w", err)
		}
		if err := removeStaleCopyTempsRecursive(targetScion); err != nil {
			return fmt.Errorf("clean stale copy temps: %w", err)
		}
	default:
		return fmt.Errorf("unsupported file type for %s: %s", movedScion, info.Mode())
	}

	if err := removeStaleRegularFile(filepath.Join(paths.Source, ".scion"+copyTempSuffix)); err != nil {
		return fmt.Errorf("remove stale marker temp: %w", err)
	}
	if err := os.Remove(filepath.Join(paths.Source, localFinalizeMarker)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove finalize marker: %w", err)
	}
	return nil
}

// removeStaleRegularFile removes path if it exists as a regular (non-symlink)
// file. Missing paths are ignored; symlinks and directories fail closed.
func removeStaleRegularFile(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return fmt.Errorf("refusing to remove symlink %s", path)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("refusing to remove non-regular %s", path)
	}
	return os.Remove(path)
}

// removeStaleCopyTempsRecursive removes orphaned *copyTempSuffix regular files
// left inside targetScion (excluding agents/) by an interrupted copyFileNoFollow.
func removeStaleCopyTempsRecursive(root string) error {
	entries, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if name == "agents" {
			continue
		}
		p := filepath.Join(root, name)
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			continue
		}
		if info.IsDir() {
			if err := removeStaleCopyTempsRecursive(p); err != nil {
				return err
			}
			continue
		}
		if info.Mode().IsRegular() && strings.HasSuffix(name, copyTempSuffix) {
			if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		}
	}
	return nil
}

// copyScionDirAndMoveAgents copies regular files and subdirectories (excluding
// agents/) from srcDir to dstDir while failing closed on symlinks, and moves
// only the children of srcDir/agents/ to dstDir/agents/ so srcDir/agents
// remains in place as an empty directory.
func copyScionDirAndMoveAgents(srcDir, dstDir string) error {
	if err := ensureRealDir(dstDir, 0o755); err != nil {
		return err
	}
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		return fmt.Errorf("read %s: %w", srcDir, err)
	}
	var srcAgents, dstAgents string
	for _, entry := range entries {
		name := entry.Name()
		srcPath := filepath.Join(srcDir, name)
		dstPath := filepath.Join(dstDir, name)

		info, err := os.Lstat(srcPath)
		if err != nil {
			return fmt.Errorf("lstat %s: %w", srcPath, err)
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("refusing to copy symlink %s", srcPath)
		}

		if name == "agents" {
			if !info.IsDir() {
				return fmt.Errorf("refusing non-directory %s (mode %s)", srcPath, info.Mode())
			}
			srcAgents = srcPath
			dstAgents = dstPath
			continue
		}

		switch {
		case info.IsDir():
			if err := copyDirRecursiveNoFollow(srcPath, dstPath, info.Mode().Perm()); err != nil {
				return err
			}
		case info.Mode().IsRegular():
			if err := copyFileNoFollow(srcPath, dstPath, copyFileMode(info.Mode().Perm())); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unsupported file type for %s: %s", srcPath, info.Mode())
		}
	}
	// Move agents/* children only after all non-agents entries have been copied
	// cleanly without hitting a symlink or error.
	if srcAgents != "" {
		if err := ensureRealDir(dstAgents, 0o755); err != nil {
			return err
		}
		if err := moveDirChildren(srcAgents, dstAgents); err != nil {
			return fmt.Errorf("move agents children: %w", err)
		}
	}
	return nil
}

// copyDirRecursiveNoFollow recursively copies regular files and subdirectories
// from srcDir to dstDir, failing closed on any symlink or special file.
func copyDirRecursiveNoFollow(srcDir, dstDir string, perm os.FileMode) error {
	if err := ensureRealDir(dstDir, copyDirMode(perm)); err != nil {
		return err
	}
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		return fmt.Errorf("read %s: %w", srcDir, err)
	}
	for _, entry := range entries {
		name := entry.Name()
		srcPath := filepath.Join(srcDir, name)
		dstPath := filepath.Join(dstDir, name)

		info, err := os.Lstat(srcPath)
		if err != nil {
			return fmt.Errorf("lstat %s: %w", srcPath, err)
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("refusing to copy symlink %s", srcPath)
		}
		switch {
		case info.IsDir():
			if err := copyDirRecursiveNoFollow(srcPath, dstPath, info.Mode().Perm()); err != nil {
				return err
			}
		case info.Mode().IsRegular():
			if err := copyFileNoFollow(srcPath, dstPath, copyFileMode(info.Mode().Perm())); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unsupported file type for %s: %s", srcPath, info.Mode())
		}
	}
	return nil
}

// ensureRealDir creates dir if absent, or verifies that an existing path is a
// real directory (never a symlink or file).
func ensureRealDir(dir string, perm os.FileMode) error {
	info, err := os.Lstat(dir)
	if err == nil {
		if info.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("refusing symlink destination directory %s", dir)
		}
		if !info.IsDir() {
			return fmt.Errorf("destination %s exists and is not a directory", dir)
		}
		return nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("lstat %s: %w", dir, err)
	}
	if err := os.Mkdir(dir, perm); err != nil {
		return fmt.Errorf("mkdir %s: %w", dir, err)
	}
	return nil
}

func copyDirMode(perm os.FileMode) os.FileMode {
	if perm == 0 {
		return 0o755
	}
	// Ensure owner rwx so we can populate children during copy/re-run.
	return perm | 0o700
}

func copyFileMode(perm os.FileMode) os.FileMode {
	if perm == 0 {
		return 0o644
	}
	return perm
}

// copyFileNoFollow copies a single regular file from src to dst using
// O_NOFOLLOW on src and an atomic sibling temp file + rename into dst so
// symlinks are refused on both ends and idempotent re-runs succeed even when
// an existing dst file is read-only (0400/0444) under a non-root user.
func copyFileNoFollow(src, dst string, mode os.FileMode) error {
	srcFD, err := unix.Open(src, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open source %s: %w", src, err)
	}
	srcFile := os.NewFile(uintptr(srcFD), src)
	defer func() { _ = srcFile.Close() }()

	var st unix.Stat_t
	if err := unix.Fstat(srcFD, &st); err != nil {
		return fmt.Errorf("fstat source %s: %w", src, err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		return fmt.Errorf("source %s is not a regular file", src)
	}

	if err := checkCopyFileDestination(dst); err != nil {
		return err
	}

	tmpPath := dst + copyTempSuffix
	if err := removeStaleRegularFile(tmpPath); err != nil {
		return fmt.Errorf("prepare temp file %s: %w", tmpPath, err)
	}
	tmpFD, err := unix.Open(tmpPath, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return fmt.Errorf("create temp file %s: %w", tmpPath, err)
	}
	tmpFile := os.NewFile(uintptr(tmpFD), tmpPath)
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := io.Copy(tmpFile, srcFile); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("copy %s to %s: %w", src, dst, err)
	}
	if err := unix.Fchmod(tmpFD, uint32(mode.Perm())); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("fchmod %s: %w", tmpPath, err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("close %s: %w", tmpPath, err)
	}

	if err := checkCopyFileDestination(dst); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		return fmt.Errorf("rename %s to %s: %w", tmpPath, dst, err)
	}
	cleanupTmp = false
	return nil
}

// checkCopyFileDestination refuses to overwrite an existing symlink, directory,
// or special file at dst.
func checkCopyFileDestination(dst string) error {
	info, err := os.Lstat(dst)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("lstat destination %s: %w", dst, err)
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return fmt.Errorf("refusing to overwrite symlink %s", dst)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("destination %s exists and is not a regular file", dst)
	}
	return nil
}

// moveDirChildren renames each direct child of srcDir into dstDir, leaving
// srcDir itself in place as an empty directory.
func moveDirChildren(srcDir, dstDir string) error {
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		return fmt.Errorf("read %s: %w", srcDir, err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if err := os.Rename(filepath.Join(srcDir, name), filepath.Join(dstDir, name)); err != nil {
			return fmt.Errorf("rename %s into %s: %w", filepath.Join(srcDir, name), dstDir, err)
		}
	}
	return nil
}

// Rollback moves paths.Dest back to paths.Source (restoring any moved
// .scion/agents/* children and removing the .scion copy on local backends)
// and removes paths.SharedDirsParent only if empty (§1 Rollback, #11012 §2).
func (OSMover) Rollback(ctx context.Context, paths Paths) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	dstExists, err := (OSMover{}).DirExists(paths.Dest)
	if err != nil {
		return fmt.Errorf("stat dest for rollback: %w", err)
	}
	if !dstExists {
		// Move never happened (or was already rolled back).
		return nil
	}

	if paths.LocalBackend {
		srcExists, sErr := (OSMover{}).DirExists(paths.Source)
		if sErr != nil {
			return fmt.Errorf("stat source for rollback: %w", sErr)
		}
		if srcExists {
			// Verify paths.Source contains no unexpected user files BEFORE
			// mutating source/.scion or moving agents/* back.
			onlyAllowed, inspectErr := dirContainsAtMostScionOrMarker(paths.Source)
			if inspectErr != nil {
				return fmt.Errorf("inspect local project dir for rollback: %w", inspectErr)
			}
			if !onlyAllowed {
				return fmt.Errorf("refusing rollback: %s contains unexpected entries", paths.Source)
			}

			sourceScion := filepath.Join(paths.Source, ".scion")
			if srcScionInfo, statErr := os.Lstat(sourceScion); statErr == nil {
				if srcScionInfo.Mode()&fs.ModeSymlink != 0 {
					return fmt.Errorf("refusing rollback: %s is a symlink", sourceScion)
				}
				destScion := filepath.Join(paths.Dest, ".scion")
				if _, dstScionErr := os.Lstat(destScion); dstScionErr != nil {
					return fmt.Errorf("stat dest .scion for rollback: %w", dstScionErr)
				}
				if srcScionInfo.IsDir() {
					sourceAgents := filepath.Join(sourceScion, "agents")
					if agInfo, agErr := os.Lstat(sourceAgents); agErr == nil {
						if agInfo.Mode()&fs.ModeSymlink != 0 {
							return fmt.Errorf("refusing rollback: %s is a symlink", sourceAgents)
						}
						if agInfo.IsDir() {
							destAgents := filepath.Join(destScion, "agents")
							if err := ensureRealDir(destAgents, 0o755); err != nil {
								return fmt.Errorf("prepare dest .scion/agents for rollback: %w", err)
							}
							if err := moveDirChildren(sourceAgents, destAgents); err != nil {
								return fmt.Errorf("move .scion/agents children back for rollback: %w", err)
							}
						}
					} else if !errors.Is(agErr, fs.ErrNotExist) {
						return fmt.Errorf("lstat %s for rollback: %w", sourceAgents, agErr)
					}
				}
				// Safe to remove: sourceScion is a copy and agents/* children have
				// been moved back into dest/.scion/agents.
				if err := os.RemoveAll(sourceScion); err != nil {
					return fmt.Errorf("remove copied .scion for rollback: %w", err)
				}
			} else if !errors.Is(statErr, fs.ErrNotExist) {
				return fmt.Errorf("lstat %s for rollback: %w", sourceScion, statErr)
			}

			if err := removeStaleRegularFile(filepath.Join(paths.Source, ".scion"+copyTempSuffix)); err != nil {
				return fmt.Errorf("remove stale marker temp for rollback: %w", err)
			}
			_ = os.Remove(filepath.Join(paths.Source, localFinalizeMarker))

			if err := os.Remove(paths.Source); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return fmt.Errorf("remove recreated local project dir for rollback: %w", err)
			}
		}
	}

	if err := os.Rename(paths.Dest, paths.Source); err != nil {
		return fmt.Errorf("rename %s back to %s: %w", paths.Dest, paths.Source, err)
	}

	// Remove shared-dirs/ parent only if it is now empty.
	_ = os.Remove(paths.SharedDirsParent)
	return nil
}

// applyTopLevelLeafContract applies mode 02775 (setgid) and the default POSIX
// ACL to the top-level moved directory only (never recursing into contents).
func applyTopLevelLeafContract(dest string) error {
	fd, err := unix.Open(dest, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(fd) }()

	if err := unix.Fchmod(fd, 0o2775); err != nil {
		return err
	}
	if err := shareddirs.SetLeafDefaultACL(fd); err != nil {
		return err
	}
	return nil
}
