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

package substrate

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/dirfd"
	"golang.org/x/sys/unix"
)

// classifyOpenDirErr distinguishes a symlink from a non-directory when
// open/openat(O_DIRECTORY|O_NOFOLLOW) fails: Linux returns ENOTDIR (rather
// than ELOOP) when O_DIRECTORY and O_NOFOLLOW are combined on a symlink.
func classifyOpenDirErr(parentFd int, name, fullPath string, err error, symlinkDetail, nonDirDetail string) error {
	if errors.Is(err, syscall.ELOOP) {
		return &bootstrapPathError{
			code:   codeBootstrapPathSymlink,
			path:   fullPath,
			detail: symlinkDetail,
		}
	}
	if errors.Is(err, syscall.ENOTDIR) {
		var st unix.Stat_t
		var serr error
		if parentFd >= 0 {
			serr = unix.Fstatat(parentFd, name, &st, unix.AT_SYMLINK_NOFOLLOW)
		} else {
			serr = unix.Lstat(name, &st)
		}
		if serr == nil && (st.Mode&unix.S_IFMT) == unix.S_IFLNK {
			return &bootstrapPathError{
				code:   codeBootstrapPathSymlink,
				path:   fullPath,
				detail: symlinkDetail,
			}
		}
		return &bootstrapPathError{
			code:   codeBootstrapPathInvalid,
			path:   fullPath,
			detail: nonDirDetail,
		}
	}
	return err
}

// openRootDirNoFollow opens root strictly as a real directory (refusing a
// symlink at root itself). A missing root returns (-1, nil) so callers treat it
// as a clean no-op.
func openRootDirNoFollow(root string) (int, error) {
	cleanRoot := filepath.Clean(root)
	fd, err := unix.Open(cleanRoot, syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_RDONLY|syscall.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, syscall.ENOENT) {
			return -1, nil
		}
		return -1, classifyOpenDirErr(-1, cleanRoot, cleanRoot, err,
			"scrub root is a symlink; refusing to scrub",
			"scrub root is not a directory")
	}
	return fd, nil
}

// walkDirChainUnderFd descends from rootFd through dirs using openat with
// O_DIRECTORY|O_NOFOLLOW at every component. Takes ownership of rootFd.
// Returns (-1, nil) if any intermediate directory does not exist.
func walkDirChainUnderFd(rootFd int, dirs []string, fullTarget string) (int, error) {
	curFd := rootFd
	for _, dirPart := range dirs {
		child, err := unix.Openat(curFd, dirPart, syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_RDONLY|syscall.O_CLOEXEC, 0)
		if err != nil {
			if errors.Is(err, syscall.ENOENT) {
				_ = syscall.Close(curFd)
				return -1, nil
			}
			outErr := classifyOpenDirErr(curFd, dirPart, fullTarget, err,
				"scrub path traverses a symlink",
				"scrub path ancestor is not a directory")
			_ = syscall.Close(curFd)
			return -1, outErr
		}
		_ = syscall.Close(curFd)
		curFd = child
	}
	return curFd, nil
}

// removeFileUnderRootNoFollow removes target strictly inside root using
// fd-anchored openat(O_DIRECTORY|O_NOFOLLOW) + fstatat(AT_SYMLINK_NOFOLLOW) +
// unlinkat(2), eliminating path-based symlink TOCTOU races. Refuses to remove
// a directory leaf; unlinks a symlink leaf without following it; treats missing
// components as a clean no-op.
func removeFileUnderRootNoFollow(root, target string) error {
	cleanRoot := filepath.Clean(root)
	cleanTarget := filepath.Clean(target)
	rel, err := filepath.Rel(cleanRoot, cleanTarget) //winsec:not-containment unix-only build-tagged file; followed by openat(O_DIRECTORY|O_NOFOLLOW) walk from root fd
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return &bootstrapPathError{
			code:   codeBootstrapPathOutsideHome,
			path:   filepath.Base(cleanTarget),
			detail: "scrub target does not resolve inside the scrub root",
		}
	}

	rootFd, err := openRootDirNoFollow(cleanRoot)
	if err != nil || rootFd < 0 {
		return err
	}

	parts := strings.Split(rel, string(filepath.Separator))
	parentFd, err := walkDirChainUnderFd(rootFd, parts[:len(parts)-1], cleanTarget)
	if err != nil || parentFd < 0 {
		return err
	}
	defer func() { _ = syscall.Close(parentFd) }()

	leaf := parts[len(parts)-1]
	var st unix.Stat_t
	if err := unix.Fstatat(parentFd, leaf, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if errors.Is(err, syscall.ENOENT) {
			return nil
		}
		return err
	}
	if (st.Mode & unix.S_IFMT) == unix.S_IFDIR {
		return &bootstrapPathError{
			code:   codeBootstrapPathInvalid,
			path:   cleanTarget,
			detail: "scrub target is a directory",
		}
	}
	if err := dirfd.UnlinkAt(parentFd, leaf); err != nil && !errors.Is(err, syscall.ENOENT) {
		return err
	}
	return nil
}

// removeDirUnderRootNoFollow recursively removes a directory subtree under
// root using fd-anchored openat(O_DIRECTORY|O_NOFOLLOW) +
// dirfd.RemoveContentsNoFollow + unlinkat(AT_REMOVEDIR). Missing directories
// are a clean no-op; symlinks at any component are refused.
func removeDirUnderRootNoFollow(root, rel string) error {
	cleanRoot := filepath.Clean(root)
	cleanTarget := filepath.Clean(filepath.Join(cleanRoot, rel))
	checkedRel, err := filepath.Rel(cleanRoot, cleanTarget) //winsec:not-containment unix-only build-tagged file; followed by openat(O_DIRECTORY|O_NOFOLLOW) walk from root fd
	if err != nil || checkedRel == "." || checkedRel == ".." || strings.HasPrefix(checkedRel, ".."+string(filepath.Separator)) {
		return &bootstrapPathError{
			code:   codeBootstrapPathOutsideHome,
			path:   filepath.Base(cleanTarget),
			detail: "scrub directory does not resolve inside the agent home",
		}
	}

	rootFd, err := openRootDirNoFollow(cleanRoot)
	if err != nil || rootFd < 0 {
		return err
	}

	parts := strings.Split(checkedRel, string(filepath.Separator))
	parentFd, err := walkDirChainUnderFd(rootFd, parts[:len(parts)-1], cleanTarget)
	if err != nil || parentFd < 0 {
		return err
	}
	defer func() { _ = syscall.Close(parentFd) }()

	leaf := parts[len(parts)-1]
	leafFd, err := unix.Openat(parentFd, leaf, syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_RDONLY|syscall.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, syscall.ENOENT) {
			return nil
		}
		return classifyOpenDirErr(parentFd, leaf, cleanTarget, err,
			"scrub directory is a symlink",
			"scrub directory target is not a directory")
	}

	f := os.NewFile(uintptr(leafFd), cleanTarget)
	var firstErr error
	_, walkErr := dirfd.RemoveContentsNoFollow(f, nil, func(name string, e error) {
		if firstErr == nil {
			firstErr = fmt.Errorf("remove %s: %w", name, e)
		}
	})
	_ = f.Close()
	if walkErr != nil {
		return walkErr
	}
	if firstErr != nil {
		return firstErr
	}
	if err := unix.Unlinkat(parentFd, leaf, unix.AT_REMOVEDIR); err != nil && !errors.Is(err, syscall.ENOENT) {
		return err
	}
	return nil
}

// clearDirNoFollow empties dir without removing dir itself, using an
// O_DIRECTORY|O_NOFOLLOW descriptor and dirfd.RemoveContentsNoFollow. Missing
// dirs are a clean no-op.
func clearDirNoFollow(dir string) error {
	cleanDir := filepath.Clean(dir)
	fd, err := unix.Open(cleanDir, syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_RDONLY|syscall.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, syscall.ENOENT) {
			return nil
		}
		return classifyOpenDirErr(-1, cleanDir, cleanDir, err,
			"runtime state directory is a symlink; refusing to clear",
			"runtime state path is not a directory")
	}
	f := os.NewFile(uintptr(fd), cleanDir)
	defer func() { _ = f.Close() }()

	var firstErr error
	_, walkErr := dirfd.RemoveContentsNoFollow(f, nil, func(name string, e error) {
		if firstErr == nil {
			firstErr = fmt.Errorf("remove %s: %w", name, e)
		}
	})
	if walkErr != nil {
		return walkErr
	}
	return firstErr
}

// removeFileAtPathNoFollow unlinks a single non-directory file at path via an
// O_DIRECTORY|O_NOFOLLOW parent descriptor. Missing parent or leaf is a no-op.
func removeFileAtPathNoFollow(path string) error {
	clean := filepath.Clean(path)
	parent := filepath.Dir(clean)
	leaf := filepath.Base(clean)

	parentFd, err := unix.Open(parent, syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_RDONLY|syscall.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, syscall.ENOENT) {
			return nil
		}
		return classifyOpenDirErr(-1, parent, clean, err,
			"runtime state parent directory is a symlink",
			"runtime state parent is not a directory")
	}
	defer func() { _ = syscall.Close(parentFd) }()

	var st unix.Stat_t
	if err := unix.Fstatat(parentFd, leaf, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if errors.Is(err, syscall.ENOENT) {
			return nil
		}
		return err
	}
	if (st.Mode & unix.S_IFMT) == unix.S_IFDIR {
		return &bootstrapPathError{
			code:   codeBootstrapPathInvalid,
			path:   clean,
			detail: "runtime state scrub target is a directory",
		}
	}
	if err := dirfd.UnlinkAt(parentFd, leaf); err != nil && !errors.Is(err, syscall.ENOENT) {
		return err
	}
	return nil
}
