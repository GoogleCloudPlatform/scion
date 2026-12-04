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
	"io/fs"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/GoogleCloudPlatform/scion/pkg/shareddirs"
)

const maxPermissionScanEntries = 10000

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

// Move atomically renames paths.Source to paths.Dest, applies the shared-dir
// leaf contract to the top-level directory on shared backends, and moves
// .scion/ back to paths.Source on the local backend (§1 step 2).
//
// moved is true only once os.Rename has moved paths.Source to paths.Dest (or
// when the move was already complete). Pre-rename errors return moved=false so
// callers do not roll back a foreign destination directory.
func (OSMover) Move(_ context.Context, paths Paths) (bool, error) {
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

	// Idempotency check: if source is absent and dest is present, the move
	// already completed.
	srcExists, err := (OSMover{}).DirExists(paths.Source)
	if err != nil {
		return false, fmt.Errorf("stat source: %w", err)
	}
	dstExists, err := (OSMover{}).DirExists(paths.Dest)
	if err != nil {
		return false, fmt.Errorf("stat dest: %w", err)
	}
	if !srcExists && dstExists {
		return true, nil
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

	if !paths.LocalBackend {
		if err := applyTopLevelLeafContract(paths.Dest); err != nil {
			return true, fmt.Errorf("apply shared-dir leaf contract: %w", err)
		}
	} else {
		// On the local backend, move .scion back out of the preserved tree so
		// orig-workspace contains only user files and ~/.scion/projects/<slug>/.scion
		// remains intact for local project identity & shared-dir resolution.
		movedScion := filepath.Join(paths.Dest, ".scion")
		if _, statErr := os.Lstat(movedScion); statErr == nil {
			if err := os.MkdirAll(paths.Source, 0o755); err != nil {
				return true, fmt.Errorf("recreate local project dir for .scion: %w", err)
			}
			if err := os.Rename(movedScion, filepath.Join(paths.Source, ".scion")); err != nil {
				return true, fmt.Errorf("restore .scion to local project dir: %w", err)
			}
		}
	}
	return true, nil
}

// Rollback moves paths.Dest back to paths.Source (restoring .scion on local
// backends) and removes paths.SharedDirsParent only if empty (§1 Rollback).
func (OSMover) Rollback(_ context.Context, paths Paths) error {
	dstExists, err := (OSMover{}).DirExists(paths.Dest)
	if err != nil {
		return fmt.Errorf("stat dest for rollback: %w", err)
	}
	if !dstExists {
		// Move never happened (or was already rolled back).
		return nil
	}

	if paths.LocalBackend {
		restoredScion := filepath.Join(paths.Source, ".scion")
		if _, statErr := os.Lstat(restoredScion); statErr == nil {
			destScion := filepath.Join(paths.Dest, ".scion")
			if _, dstScionErr := os.Lstat(destScion); errors.Is(dstScionErr, fs.ErrNotExist) {
				if err := os.Rename(restoredScion, destScion); err != nil {
					return fmt.Errorf("move .scion back for rollback: %w", err)
				}
			}
			// Remove the recreated empty source dir so Rename(dest, source) succeeds.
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
