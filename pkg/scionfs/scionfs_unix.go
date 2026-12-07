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

package scionfs

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/GoogleCloudPlatform/scion/pkg/util/privatefs"
)

// Dir is an anchored, confined handle to a directory pinned by an open Unix
// directory file descriptor.
type Dir struct {
	mu     sync.RWMutex
	fd     int
	path   string
	opts   Options
	closed bool
}

const unixDirFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_NONBLOCK | unix.O_CLOEXEC

func isSymlinkOrReparse(mode fs.FileMode) bool {
	return mode&fs.ModeSymlink != 0
}

func openatNoIntr(dirfd int, name string, flags int, mode uint32) (int, error) {
	for {
		fd, err := unix.Openat(dirfd, name, flags, mode)
		if err != unix.EINTR {
			return fd, err
		}
	}
}

func openNoIntr(p string, flags int, mode uint32) (int, error) {
	for {
		fd, err := unix.Open(p, flags, mode)
		if err != unix.EINTR {
			return fd, err
		}
	}
}

func mkdiratNoIntr(dirfd int, name string, mode uint32) error {
	for {
		err := unix.Mkdirat(dirfd, name, mode)
		if err != unix.EINTR {
			return err
		}
	}
}

func unlinkatNoIntr(dirfd int, name string, flags int) error {
	for {
		err := unix.Unlinkat(dirfd, name, flags)
		if err != unix.EINTR {
			return err
		}
	}
}

func renameatNoIntr(oldDirFD int, oldName string, newDirFD int, newName string) error {
	for {
		err := unix.Renameat(oldDirFD, oldName, newDirFD, newName)
		if err != unix.EINTR {
			return err
		}
	}
}

func linkatNoIntr(oldDirFD int, oldName string, newDirFD int, newName string, flags int) error {
	for {
		err := unix.Linkat(oldDirFD, oldName, newDirFD, newName, flags)
		if err != unix.EINTR {
			return err
		}
	}
}

func fstatatNoIntr(dirfd int, name string, st *unix.Stat_t, flags int) error {
	for {
		err := unix.Fstatat(dirfd, name, st, flags)
		if err != unix.EINTR {
			return err
		}
	}
}

func fstatNoIntr(fd int, st *unix.Stat_t) error {
	for {
		err := unix.Fstat(fd, st)
		if err != unix.EINTR {
			return err
		}
	}
}

func openDirAt(parentFD int, name, displayPath string) (int, error) {
	fd, err := openatNoIntr(parentFD, name, unixDirFlags, 0)
	if err == nil {
		return fd, nil
	}
	if errors.Is(err, unix.ENOTDIR) {
		// Linux returns ENOTDIR (rather than ELOOP) for O_DIRECTORY|O_NOFOLLOW
		// on a symlink. Disambiguate with AT_SYMLINK_NOFOLLOW so symlinks
		// reliably report ErrSymlink.
		var st unix.Stat_t
		if lErr := fstatatNoIntr(parentFD, name, &st, unix.AT_SYMLINK_NOFOLLOW); lErr == nil && st.Mode&unix.S_IFMT == unix.S_IFLNK {
			return -1, fmt.Errorf("%w: %s", ErrSymlink, displayPath)
		}
	}
	return -1, mapDirOpenErr("openat", displayPath, err)
}

func mapDirOpenErr(op, target string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, unix.ELOOP) {
		return fmt.Errorf("%w: %s", ErrSymlink, target)
	}
	if errors.Is(err, unix.ENOTDIR) {
		return fmt.Errorf("%w: %s", ErrNotDirectory, target)
	}
	return &fs.PathError{Op: op, Path: target, Err: err}
}

func mapFileOpenErr(op, target string, err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, unix.ELOOP):
		return fmt.Errorf("%w: %s", ErrSymlink, target)
	case errors.Is(err, unix.ENOTDIR):
		return fmt.Errorf("%w: %s", ErrNotDirectory, target)
	case errors.Is(err, unix.EISDIR), errors.Is(err, unix.ENXIO), errors.Is(err, unix.EOPNOTSUPP):
		return fmt.Errorf("%w: %s", ErrNotRegular, target)
	default:
		return &fs.PathError{Op: op, Path: target, Err: err}
	}
}

func checkUIDAllowed(uid uint32, policy TrustPolicy) bool {
	if !policy.RequireOwnedByCurrentUser {
		return true
	}
	if uid == uint32(os.Geteuid()) {
		return true
	}
	for _, allowed := range policy.AllowedUIDs {
		if uid == allowed {
			return true
		}
	}
	return false
}

func checkDirPolicy(st *unix.Stat_t, policy TrustPolicy, target string) error {
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return fmt.Errorf("%w: %s", ErrNotDirectory, target)
	}
	if !checkUIDAllowed(st.Uid, policy) {
		return fmt.Errorf("%w: %s owned by uid %d", ErrOwnership, target, st.Uid)
	}
	if policy.RejectGroupWorldWritable && st.Mode&0o022 != 0 {
		return fmt.Errorf("%w: %s is group or world writable (mode %04o)", ErrModeTooOpen, target, st.Mode&0o7777)
	}
	return nil
}

func verifyDirFDPolicy(fd int, policy TrustPolicy, target string) error {
	if !policy.RequireOwnedByCurrentUser && !policy.RejectGroupWorldWritable {
		return nil
	}
	var st unix.Stat_t
	if err := fstatNoIntr(fd, &st); err != nil {
		return &fs.PathError{Op: "fstat", Path: target, Err: err}
	}
	return checkDirPolicy(&st, policy, target)
}

func checkEntryDeletePolicy(st *unix.Stat_t, policy TrustPolicy, target string) error {
	if !policy.RequireOwnedByCurrentUser && !policy.RejectGroupWorldWritable {
		return nil
	}
	if st.Mode&unix.S_IFMT == unix.S_IFDIR {
		return checkDirPolicy(st, policy, target)
	}
	if !checkUIDAllowed(st.Uid, policy) {
		return fmt.Errorf("%w: %s owned by uid %d", ErrOwnership, target, st.Uid)
	}
	// Symlinks have fixed 0777 mode bits on Unix, so only check write bits on
	// non-symlink entries.
	if st.Mode&unix.S_IFMT != unix.S_IFLNK && policy.RejectGroupWorldWritable && st.Mode&0o022 != 0 {
		return fmt.Errorf("%w: %s is group or world writable (mode %04o)", ErrModeTooOpen, target, st.Mode&0o7777)
	}
	return nil
}

func checkRegularFilePolicy(st *unix.Stat_t, policy TrustPolicy, target string) error {
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		return fmt.Errorf("%w: %s", ErrNotRegular, target)
	}
	// An open read fd can observe Nlink == 0 if a concurrent atomic rename
	// replaced the directory entry between openat and fstat; the open fd
	// still refers to the complete previous snapshot. Strictly refuse Nlink > 1
	// so hard-linked files are always rejected.
	if policy.RequireSingleLink && st.Nlink > 1 {
		return fmt.Errorf("%w: %s has link count %d", ErrHardLinked, target, st.Nlink)
	}
	if !checkUIDAllowed(st.Uid, policy) {
		return fmt.Errorf("%w: %s owned by uid %d", ErrOwnership, target, st.Uid)
	}
	if policy.RejectGroupWorldWritable && st.Mode&0o022 != 0 {
		return fmt.Errorf("%w: %s is group or world writable (mode %04o)", ErrModeTooOpen, target, st.Mode&0o7777)
	}
	return nil
}

// Open opens rootPath as an anchored Dir. The final component of rootPath is
// opened with O_NOFOLLOW so a symlink at the anchor itself is refused with
// ErrSymlink. Ancestor components above rootPath may be symlinks (for example
// /var -> /private/var on macOS).
func Open(rootPath string, opts Options) (*Dir, error) {
	if rootPath == "" || strings.ContainsRune(rootPath, 0) {
		return nil, fmt.Errorf("%w: invalid root path", ErrEscape)
	}
	opts = normalizeOptions(opts)
	clean := filepath.Clean(rootPath)
	callBeforeStepHook("open", clean)

	var fd int
	var err error
	if clean == "/" {
		fd, err = openNoIntr("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	} else {
		parent := filepath.Dir(clean)
		base := filepath.Base(clean)
		parentFD, pErr := openNoIntr(parent, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		if pErr != nil {
			return nil, mapDirOpenErr("open", clean, pErr)
		}
		fd, err = openDirAt(parentFD, base, clean)
		_ = unix.Close(parentFD)
		if err != nil {
			return nil, err
		}
	}
	if err != nil {
		return nil, mapDirOpenErr("open", clean, err)
	}

	var st unix.Stat_t
	if err := fstatNoIntr(fd, &st); err != nil {
		_ = unix.Close(fd)
		return nil, &fs.PathError{Op: "fstat", Path: clean, Err: err}
	}
	if err := checkDirPolicy(&st, opts.Policy, clean); err != nil {
		_ = unix.Close(fd)
		return nil, err
	}
	return &Dir{fd: fd, path: clean, opts: opts}, nil
}

// OpenBelow opens rel below trustedBase by walking every component of rel with
// O_DIRECTORY|O_NOFOLLOW|O_NONBLOCK|O_CLOEXEC. Ancestors at or above
// trustedBase are trusted and may traverse symlinks.
func OpenBelow(trustedBase, rel string, opts Options) (*Dir, error) {
	if trustedBase == "" || strings.ContainsRune(trustedBase, 0) {
		return nil, fmt.Errorf("%w: invalid trusted base path", ErrEscape)
	}
	parts, err := splitRel(rel, true)
	if err != nil {
		return nil, err
	}
	opts = normalizeOptions(opts)
	cleanBase := filepath.Clean(trustedBase)

	baseFD, err := openNoIntr(cleanBase, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, mapDirOpenErr("open", cleanBase, err)
	}
	if len(parts) == 0 {
		var st unix.Stat_t
		if err := fstatNoIntr(baseFD, &st); err != nil {
			_ = unix.Close(baseFD)
			return nil, &fs.PathError{Op: "fstat", Path: cleanBase, Err: err}
		}
		if err := checkDirPolicy(&st, opts.Policy, cleanBase); err != nil {
			_ = unix.Close(baseFD)
			return nil, err
		}
		return &Dir{fd: baseFD, path: cleanBase, opts: opts}, nil
	}

	curFD := baseFD
	for i, comp := range parts {
		stepRel := path.Join(parts[:i+1]...)
		displayStep := joinDisplayPath(cleanBase, parts[:i+1]...)
		callBeforeStepHook("open_below", stepRel)
		nextFD, err := openDirAt(curFD, comp, displayStep)
		_ = unix.Close(curFD)
		if err != nil {
			return nil, err
		}
		if err := verifyDirFDPolicy(nextFD, opts.Policy, displayStep); err != nil {
			_ = unix.Close(nextFD)
			return nil, err
		}
		curFD = nextFD
	}

	target := joinDisplayPath(cleanBase, parts...)
	var st unix.Stat_t
	if err := fstatNoIntr(curFD, &st); err != nil {
		_ = unix.Close(curFD)
		return nil, &fs.PathError{Op: "fstat", Path: target, Err: err}
	}
	if err := checkDirPolicy(&st, opts.Policy, target); err != nil {
		_ = unix.Close(curFD)
		return nil, err
	}
	return &Dir{fd: curFD, path: target, opts: opts}, nil
}

// OpenCreate opens rel below trustedBase, creating any missing directory
// components of rel without following symlinks.
func OpenCreate(trustedBase, rel string, perm fs.FileMode, opts Options) (*Dir, error) {
	if trustedBase == "" || strings.ContainsRune(trustedBase, 0) {
		return nil, fmt.Errorf("%w: invalid trusted base path", ErrEscape)
	}
	parts, err := splitRel(rel, true)
	if err != nil {
		return nil, err
	}
	opts = normalizeOptions(opts)
	cleanBase := filepath.Clean(trustedBase)

	dirPerm := effectiveDirPerm(perm, opts)
	baseFD, err := openNoIntr(cleanBase, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, mapDirOpenErr("open", cleanBase, err)
	}

	curFD := baseFD
	for i, comp := range parts {
		stepRel := path.Join(parts[:i+1]...)
		displayStep := joinDisplayPath(cleanBase, parts[:i+1]...)
		callBeforeStepHook("open_create", stepRel)
		nextFD, err := openDirAt(curFD, comp, displayStep)
		if errors.Is(err, fs.ErrNotExist) {
			if mErr := mkdiratNoIntr(curFD, comp, dirPerm); mErr != nil && !errors.Is(mErr, unix.EEXIST) {
				_ = unix.Close(curFD)
				return nil, &fs.PathError{Op: "mkdirat", Path: displayStep, Err: mErr}
			}
			nextFD, err = openDirAt(curFD, comp, displayStep)
		}
		_ = unix.Close(curFD)
		if err != nil {
			return nil, err
		}
		if err := verifyDirFDPolicy(nextFD, opts.Policy, displayStep); err != nil {
			_ = unix.Close(nextFD)
			return nil, err
		}
		curFD = nextFD
	}

	target := joinDisplayPath(cleanBase, parts...)
	var st unix.Stat_t
	if err := fstatNoIntr(curFD, &st); err != nil {
		_ = unix.Close(curFD)
		return nil, &fs.PathError{Op: "fstat", Path: target, Err: err}
	}
	if err := checkDirPolicy(&st, opts.Policy, target); err != nil {
		_ = unix.Close(curFD)
		return nil, err
	}
	return &Dir{fd: curFD, path: target, opts: opts}, nil
}

// FromRoot wraps an existing *os.Root in a Dir by duplicating its underlying
// directory descriptor. Closing the returned Dir does not close root.
func FromRoot(root *os.Root, displayPath string, opts Options) (*Dir, error) {
	if root == nil {
		return nil, fmt.Errorf("%w: nil root", ErrNotDirectory)
	}
	opts = normalizeOptions(opts)
	f, err := root.Open(".")
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	rawConn, err := f.SyscallConn()
	if err != nil {
		return nil, err
	}
	dupFD := -1
	var dupErr error
	if ctrlErr := rawConn.Control(func(fd uintptr) {
		dupFD, dupErr = unix.FcntlInt(fd, unix.F_DUPFD_CLOEXEC, 0)
	}); ctrlErr != nil {
		return nil, ctrlErr
	}
	if dupErr != nil {
		return nil, dupErr
	}

	if displayPath == "" {
		displayPath = root.Name()
	}
	var st unix.Stat_t
	if err := fstatNoIntr(dupFD, &st); err != nil {
		_ = unix.Close(dupFD)
		return nil, &fs.PathError{Op: "fstat", Path: displayPath, Err: err}
	}
	if err := checkDirPolicy(&st, opts.Policy, displayPath); err != nil {
		_ = unix.Close(dupFD)
		return nil, err
	}
	return &Dir{fd: dupFD, path: displayPath, opts: opts}, nil
}

// Path returns the display path of the anchored directory.
func (d *Dir) Path() string {
	return d.path
}

// Close closes the underlying directory descriptor.
func (d *Dir) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil
	}
	d.closed = true
	fd := d.fd
	d.fd = -1
	return unix.Close(fd)
}

func (d *Dir) acquireFD() (int, func(), error) {
	d.mu.RLock()
	if d.closed || d.fd < 0 {
		d.mu.RUnlock()
		return -1, nil, fs.ErrClosed
	}
	return d.fd, d.mu.RUnlock, nil
}

// walkParent opens all intermediate directory components parts[:len(parts)-1]
// starting from rootFD without following symlinks. The returned fd must be
// closed by the caller iff owned is true.
func (d *Dir) walkParent(rootFD int, parts []string, op string) (parentFD int, owned bool, err error) {
	curFD := rootFD
	for i, comp := range parts[:len(parts)-1] {
		stepRel := path.Join(parts[:i+1]...)
		displayStep := joinDisplayPath(d.path, parts[:i+1]...)
		callBeforeStepHook(op, stepRel)
		nextFD, err := openDirAt(curFD, comp, displayStep)
		if err != nil {
			if owned {
				_ = unix.Close(curFD)
			}
			return -1, false, err
		}
		if owned {
			_ = unix.Close(curFD)
		}
		if err := verifyDirFDPolicy(nextFD, d.opts.Policy, displayStep); err != nil {
			_ = unix.Close(nextFD)
			return -1, false, err
		}
		curFD = nextFD
		owned = true
	}
	return curFD, owned, nil
}

// OpenDir opens subdirectory rel below d without following symlinks.
func (d *Dir) OpenDir(rel string) (*Dir, error) {
	parts, err := splitRel(rel, true)
	if err != nil {
		return nil, err
	}
	rootFD, release, err := d.acquireFD()
	if err != nil {
		return nil, err
	}
	defer release()

	if len(parts) == 0 {
		freshFD, err := openatNoIntr(rootFD, ".", unixDirFlags, 0)
		if err != nil {
			return nil, mapDirOpenErr("openat", d.path, err)
		}
		return &Dir{fd: freshFD, path: d.path, opts: d.opts}, nil
	}

	curFD := rootFD
	owned := false
	for i, comp := range parts {
		stepRel := path.Join(parts[:i+1]...)
		displayStep := joinDisplayPath(d.path, parts[:i+1]...)
		callBeforeStepHook("open_dir", stepRel)
		nextFD, err := openDirAt(curFD, comp, displayStep)
		if err != nil {
			if owned {
				_ = unix.Close(curFD)
			}
			return nil, err
		}
		if owned {
			_ = unix.Close(curFD)
		}
		if err := verifyDirFDPolicy(nextFD, d.opts.Policy, displayStep); err != nil {
			_ = unix.Close(nextFD)
			return nil, err
		}
		curFD = nextFD
		owned = true
	}

	target := joinDisplayPath(d.path, parts...)
	var st unix.Stat_t
	if err := fstatNoIntr(curFD, &st); err != nil {
		_ = unix.Close(curFD)
		return nil, &fs.PathError{Op: "fstat", Path: target, Err: err}
	}
	if err := checkDirPolicy(&st, d.opts.Policy, target); err != nil {
		_ = unix.Close(curFD)
		return nil, err
	}
	return &Dir{fd: curFD, path: target, opts: d.opts}, nil
}

// Lstat inspects rel below d without following symlinks at any component.
func (d *Dir) Lstat(rel string) (fs.FileInfo, error) {
	parts, err := splitRel(rel, true)
	if err != nil {
		return nil, err
	}
	rootFD, release, err := d.acquireFD()
	if err != nil {
		return nil, err
	}
	defer release()

	if len(parts) == 0 {
		var st unix.Stat_t
		if err := fstatNoIntr(rootFD, &st); err != nil {
			return nil, &fs.PathError{Op: "fstat", Path: d.path, Err: err}
		}
		return statFileInfo{name: filepath.Base(d.path), st: st}, nil
	}

	parentFD, owned, err := d.walkParent(rootFD, parts, "lstat")
	if err != nil {
		return nil, err
	}
	if owned {
		defer func() { _ = unix.Close(parentFD) }()
	}

	leaf := parts[len(parts)-1]
	callBeforeStepHook("lstat", rel)
	var st unix.Stat_t
	if err := fstatatNoIntr(parentFD, leaf, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return nil, &fs.PathError{Op: "fstatat", Path: joinDisplayPath(d.path, parts...), Err: err}
	}
	return statFileInfo{name: leaf, st: st}, nil
}

// ReadDir reads the named directory below d without following symlinks and
// returns entries sorted by filename.
func (d *Dir) ReadDir(rel string) ([]fs.DirEntry, error) {
	if rel == "" {
		rel = "."
	}
	sub, err := d.OpenDir(rel)
	if err != nil {
		return nil, err
	}
	defer func() { _ = sub.Close() }()

	subFD, release, err := sub.acquireFD()
	if err != nil {
		return nil, err
	}
	dupFD, dupErr := unix.FcntlInt(uintptr(subFD), unix.F_DUPFD_CLOEXEC, 0)
	release()
	if dupErr != nil {
		return nil, dupErr
	}
	// Reset directory offset on the duplicated descriptor in case the root fd
	// was read previously.
	_, _ = unix.Seek(dupFD, 0, 0)
	f := os.NewFile(uintptr(dupFD), sub.path)
	defer func() { _ = f.Close() }()

	entries, err := f.ReadDir(-1)
	if err != nil {
		return nil, err
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].Name() < entries[j].Name()
	})
	return entries, nil
}

// OpenRead opens rel for reading without following symlinks or blocking on
// special files, enforcing regular-file type, TrustPolicy, and MaxReadBytes.
func (d *Dir) OpenRead(rel string) (*os.File, fs.FileInfo, error) {
	parts, err := splitRel(rel, false)
	if err != nil {
		return nil, nil, err
	}
	rootFD, release, err := d.acquireFD()
	if err != nil {
		return nil, nil, err
	}
	defer release()

	parentFD, owned, err := d.walkParent(rootFD, parts, "open_read")
	if err != nil {
		return nil, nil, err
	}
	if owned {
		defer func() { _ = unix.Close(parentFD) }()
	}

	leaf := parts[len(parts)-1]
	target := joinDisplayPath(d.path, parts...)
	callBeforeStepHook("open_read", rel)
	leafFD, err := openatNoIntr(parentFD, leaf, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, mapFileOpenErr("openat", target, err)
	}

	var st unix.Stat_t
	if err := fstatNoIntr(leafFD, &st); err != nil {
		_ = unix.Close(leafFD)
		return nil, nil, &fs.PathError{Op: "fstat", Path: target, Err: err}
	}
	if err := checkRegularFilePolicy(&st, d.opts.Policy, target); err != nil {
		_ = unix.Close(leafFD)
		return nil, nil, err
	}
	if st.Size > d.opts.MaxReadBytes {
		_ = unix.Close(leafFD)
		return nil, nil, fmt.Errorf("%w: %s is %d bytes (limit %d)", ErrTooLarge, target, st.Size, d.opts.MaxReadBytes)
	}

	return os.NewFile(uintptr(leafFD), target), statFileInfo{name: leaf, st: st}, nil
}

// ReadFile reads rel below d using OpenRead and bounded reading.
func (d *Dir) ReadFile(rel string) ([]byte, error) {
	f, _, err := d.OpenRead(rel)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return readBounded(f, d.opts.MaxReadBytes, rel)
}

func effectiveDirPerm(perm fs.FileMode, opts Options) uint32 {
	var mode uint32
	switch {
	case opts.Protection == privatefs.Private:
		mode = 0o700
	case perm == 0:
		mode = 0o755
	default:
		mode = uint32(perm.Perm())
	}
	if opts.Policy.RejectGroupWorldWritable {
		mode &^= 0o022
	}
	return mode
}

func effectiveFilePerm(perm fs.FileMode, opts Options) uint32 {
	var mode uint32
	switch {
	case opts.Protection == privatefs.Private:
		mode = 0o600
	case perm == 0:
		mode = 0o644
	default:
		mode = uint32(perm.Perm())
	}
	if opts.Policy.RejectGroupWorldWritable {
		mode &^= 0o022
	}
	return mode
}

// MkdirAll creates rel and any missing parent directories below d without
// following symlinks.
func (d *Dir) MkdirAll(rel string, perm fs.FileMode) error {
	parts, err := splitRel(rel, false)
	if err != nil {
		return err
	}
	rootFD, release, err := d.acquireFD()
	if err != nil {
		return err
	}
	defer release()

	dirPerm := effectiveDirPerm(perm, d.opts)
	curFD := rootFD
	owned := false
	defer func() {
		if owned {
			_ = unix.Close(curFD)
		}
	}()

	for i, comp := range parts {
		stepRel := path.Join(parts[:i+1]...)
		displayStep := joinDisplayPath(d.path, parts[:i+1]...)
		callBeforeStepHook("mkdir_all", stepRel)
		nextFD, err := openDirAt(curFD, comp, displayStep)
		if errors.Is(err, fs.ErrNotExist) {
			if mErr := mkdiratNoIntr(curFD, comp, dirPerm); mErr != nil && !errors.Is(mErr, unix.EEXIST) {
				return &fs.PathError{Op: "mkdirat", Path: displayStep, Err: mErr}
			}
			nextFD, err = openDirAt(curFD, comp, displayStep)
		}
		if err != nil {
			return err
		}
		if owned {
			_ = unix.Close(curFD)
			owned = false
		}
		if err := verifyDirFDPolicy(nextFD, d.opts.Policy, displayStep); err != nil {
			_ = unix.Close(nextFD)
			return err
		}
		curFD = nextFD
		owned = true
	}
	return nil
}

func verifyExistingWriteTarget(parentFD int, leaf, target string, policy TrustPolicy) error {
	var st unix.Stat_t
	err := fstatatNoIntr(parentFD, leaf, &st, unix.AT_SYMLINK_NOFOLLOW)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return &fs.PathError{Op: "fstatat", Path: target, Err: err}
	}
	if st.Mode&unix.S_IFMT == unix.S_IFLNK {
		return fmt.Errorf("%w: %s", ErrSymlink, target)
	}
	return checkRegularFilePolicy(&st, policy, target)
}

func createTempInDirFD(parentFD int, perm uint32) (int, string, error) {
	for attempt := 0; attempt < 64; attempt++ {
		var rnd [8]byte
		if _, err := rand.Read(rnd[:]); err != nil {
			return -1, "", err
		}
		name := ".scionfs-tmp-" + hex.EncodeToString(rnd[:])
		fd, err := openatNoIntr(parentFD, name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, perm)
		if errors.Is(err, unix.EEXIST) {
			continue
		}
		if err != nil {
			return -1, "", err
		}
		return fd, name, nil
	}
	return -1, "", errors.New("scionfs: exhausted temporary file attempts")
}

func writeAllFD(fd int, data []byte) error {
	for len(data) > 0 {
		n, err := unix.Write(fd, data)
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			return err
		}
		data = data[n:]
	}
	return nil
}

// WriteFileAtomic writes data to rel below d via an O_EXCL temp file in the
// pinned parent directory followed by fsync and renameat. Existing symlinks,
// hard links, directories, or policy-violating targets are refused.
func (d *Dir) WriteFileAtomic(rel string, data []byte, perm fs.FileMode) error {
	parts, err := splitRel(rel, false)
	if err != nil {
		return err
	}
	rootFD, release, err := d.acquireFD()
	if err != nil {
		return err
	}
	defer release()

	parentFD, owned, err := d.walkParent(rootFD, parts, "write_atomic")
	if err != nil {
		return err
	}
	if owned {
		defer func() { _ = unix.Close(parentFD) }()
	}

	leaf := parts[len(parts)-1]
	target := joinDisplayPath(d.path, parts...)
	callBeforeStepHook("write_atomic", rel)
	if err := verifyExistingWriteTarget(parentFD, leaf, target, d.opts.Policy); err != nil {
		return err
	}

	filePerm := effectiveFilePerm(perm, d.opts)
	tmpFD, tmpName, err := createTempInDirFD(parentFD, filePerm)
	if err != nil {
		return &fs.PathError{Op: "openat", Path: target, Err: err}
	}
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = unlinkatNoIntr(parentFD, tmpName, 0)
		}
	}()

	if d.opts.Protection == privatefs.Private || d.opts.ExplicitMode {
		if err := unix.Fchmod(tmpFD, filePerm); err != nil {
			_ = unix.Close(tmpFD)
			return &fs.PathError{Op: "fchmod", Path: target, Err: err}
		}
	}
	if err := writeAllFD(tmpFD, data); err != nil {
		_ = unix.Close(tmpFD)
		return &fs.PathError{Op: "write", Path: target, Err: err}
	}
	if err := unix.Fsync(tmpFD); err != nil {
		_ = unix.Close(tmpFD)
		return &fs.PathError{Op: "fsync", Path: target, Err: err}
	}
	if err := unix.Close(tmpFD); err != nil {
		return &fs.PathError{Op: "close", Path: target, Err: err}
	}

	callBeforeStepHook("write_atomic_rename", rel)
	if err := verifyExistingWriteTarget(parentFD, leaf, target, d.opts.Policy); err != nil {
		return err
	}
	if err := renameatNoIntr(parentFD, tmpName, parentFD, leaf); err != nil {
		return &fs.PathError{Op: "renameat", Path: target, Err: err}
	}
	cleanupTmp = false
	_ = unix.Fsync(parentFD)
	return nil
}

// WriteFileNoReplace writes data to rel below d via an O_EXCL temp file in the
// pinned parent directory followed by fsync and linkat. Unlike WriteFileAtomic,
// it never replaces an existing entry: if rel already exists (as any file type),
// linkat fails with unix.EEXIST (matching fs.ErrExist) and the temp file is
// unlinked.
func (d *Dir) WriteFileNoReplace(rel string, data []byte, perm fs.FileMode) error {
	parts, err := splitRel(rel, false)
	if err != nil {
		return err
	}
	rootFD, release, err := d.acquireFD()
	if err != nil {
		return err
	}
	defer release()

	parentFD, owned, err := d.walkParent(rootFD, parts, "write_no_replace")
	if err != nil {
		return err
	}
	if owned {
		defer func() { _ = unix.Close(parentFD) }()
	}

	leaf := parts[len(parts)-1]
	target := joinDisplayPath(d.path, parts...)
	callBeforeStepHook("write_no_replace", rel)

	filePerm := effectiveFilePerm(perm, d.opts)
	tmpFD, tmpName, err := createTempInDirFD(parentFD, filePerm)
	if err != nil {
		return &fs.PathError{Op: "openat", Path: target, Err: err}
	}
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = unlinkatNoIntr(parentFD, tmpName, 0)
		}
	}()

	if d.opts.Protection == privatefs.Private || d.opts.ExplicitMode {
		if err := unix.Fchmod(tmpFD, filePerm); err != nil {
			_ = unix.Close(tmpFD)
			return &fs.PathError{Op: "fchmod", Path: target, Err: err}
		}
	}
	if err := writeAllFD(tmpFD, data); err != nil {
		_ = unix.Close(tmpFD)
		return &fs.PathError{Op: "write", Path: target, Err: err}
	}
	if err := unix.Fsync(tmpFD); err != nil {
		_ = unix.Close(tmpFD)
		return &fs.PathError{Op: "fsync", Path: target, Err: err}
	}
	if err := unix.Close(tmpFD); err != nil {
		return &fs.PathError{Op: "close", Path: target, Err: err}
	}

	callBeforeStepHook("write_no_replace_link", rel)
	if err := linkatNoIntr(parentFD, tmpName, parentFD, leaf, 0); err != nil {
		return &fs.PathError{Op: "linkat", Path: target, Err: err}
	}
	_ = unlinkatNoIntr(parentFD, tmpName, 0)
	cleanupTmp = false
	_ = unix.Fsync(parentFD)
	return nil
}

// SetDirMode updates the permission bits of the directory pinned by d via
// fchmod on its open descriptor (TOCTOU-safe). The caller is responsible for
// preserving any special bits (setgid/sticky) it wants to keep.
func (d *Dir) SetDirMode(mode uint32) error {
	rootFD, release, err := d.acquireFD()
	if err != nil {
		return err
	}
	defer release()

	callBeforeStepHook("fchmod", d.path)
	if err := unix.Fchmod(rootFD, mode); err != nil {
		return &fs.PathError{Op: "fchmod", Path: d.path, Err: err}
	}
	return nil
}

// RemoveRegularFile removes a single regular file rel below d without
// following symlinks. Unlike Remove, it refuses symlinks (ErrSymlink),
// directories and other non-regular files (ErrNotRegular), and files that fail
// d's regular-file policy (e.g. hard links under RequireSingleLink).
func (d *Dir) RemoveRegularFile(rel string) error {
	parts, err := splitRel(rel, false)
	if err != nil {
		return err
	}
	rootFD, release, err := d.acquireFD()
	if err != nil {
		return err
	}
	defer release()

	parentFD, owned, err := d.walkParent(rootFD, parts, "remove_regular")
	if err != nil {
		return err
	}
	if owned {
		defer func() { _ = unix.Close(parentFD) }()
	}

	leaf := parts[len(parts)-1]
	target := joinDisplayPath(d.path, parts...)
	callBeforeStepHook("remove_regular", rel)

	var st unix.Stat_t
	if err := fstatatNoIntr(parentFD, leaf, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return &fs.PathError{Op: "fstatat", Path: target, Err: err}
	}
	if st.Mode&unix.S_IFMT == unix.S_IFLNK {
		return fmt.Errorf("%w: %s", ErrSymlink, target)
	}
	if err := checkRegularFilePolicy(&st, d.opts.Policy, target); err != nil {
		return err
	}
	if err := unlinkatNoIntr(parentFD, leaf, 0); err != nil {
		return &fs.PathError{Op: "unlinkat", Path: target, Err: err}
	}
	return nil
}

// CreateExclusive creates rel below d with O_CREAT|O_EXCL|O_NOFOLLOW and
// writes data to it. It fails with fs.ErrExist if rel already exists.
func (d *Dir) CreateExclusive(rel string, data []byte, perm fs.FileMode) error {
	parts, err := splitRel(rel, false)
	if err != nil {
		return err
	}
	rootFD, release, err := d.acquireFD()
	if err != nil {
		return err
	}
	defer release()

	parentFD, owned, err := d.walkParent(rootFD, parts, "create_exclusive")
	if err != nil {
		return err
	}
	if owned {
		defer func() { _ = unix.Close(parentFD) }()
	}

	leaf := parts[len(parts)-1]
	target := joinDisplayPath(d.path, parts...)
	callBeforeStepHook("create_exclusive", rel)

	filePerm := effectiveFilePerm(perm, d.opts)
	fd, err := openatNoIntr(parentFD, leaf, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, filePerm)
	if err != nil {
		return mapFileOpenErr("openat", target, err)
	}
	if err := writeAllFD(fd, data); err != nil {
		_ = unix.Close(fd)
		_ = unlinkatNoIntr(parentFD, leaf, 0)
		return &fs.PathError{Op: "write", Path: target, Err: err}
	}
	if err := unix.Fsync(fd); err != nil {
		_ = unix.Close(fd)
		_ = unlinkatNoIntr(parentFD, leaf, 0)
		return &fs.PathError{Op: "fsync", Path: target, Err: err}
	}
	if err := unix.Close(fd); err != nil {
		return &fs.PathError{Op: "close", Path: target, Err: err}
	}
	return nil
}

// Remove removes a single file, symlink, or empty directory below d without
// following symlinks. Refuses rel == "." with ErrEscape.
func (d *Dir) Remove(rel string) error {
	parts, err := splitRel(rel, false)
	if err != nil {
		return err
	}
	rootFD, release, err := d.acquireFD()
	if err != nil {
		return err
	}
	defer release()

	parentFD, owned, err := d.walkParent(rootFD, parts, "remove")
	if err != nil {
		return err
	}
	if owned {
		defer func() { _ = unix.Close(parentFD) }()
	}

	leaf := parts[len(parts)-1]
	target := joinDisplayPath(d.path, parts...)
	callBeforeStepHook("remove", rel)

	var st unix.Stat_t
	if err := fstatatNoIntr(parentFD, leaf, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return &fs.PathError{Op: "remove", Path: target, Err: err}
	}
	if err := checkEntryDeletePolicy(&st, d.opts.Policy, target); err != nil {
		return err
	}
	flags := 0
	if st.Mode&unix.S_IFMT == unix.S_IFDIR {
		flags = unix.AT_REMOVEDIR
	}
	if err := unlinkatNoIntr(parentFD, leaf, flags); err != nil {
		return &fs.PathError{Op: "unlinkat", Path: target, Err: err}
	}
	return nil
}

// RemoveAll removes rel and any children below d using descriptor-relative
// traversal. It never descends into symlinks (unlinking the symlink itself)
// and refuses rel == "." with ErrEscape. Returns nil if rel does not exist.
func (d *Dir) RemoveAll(rel string) error {
	parts, err := splitRel(rel, false)
	if err != nil {
		return err
	}
	rootFD, release, err := d.acquireFD()
	if err != nil {
		return err
	}
	defer release()

	parentFD, owned, err := d.walkParent(rootFD, parts, "remove_all")
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	if owned {
		defer func() { _ = unix.Close(parentFD) }()
	}

	leaf := parts[len(parts)-1]
	target := joinDisplayPath(d.path, parts...)
	callBeforeStepHook("remove_all", rel)
	return removeAllAt(parentFD, leaf, target, d.opts.Policy, 0)
}

func removeAllAt(parentFD int, name, displayPath string, policy TrustPolicy, depth int) error {
	if depth > defaultMaxRemoveDepth {
		return fmt.Errorf("%w: remove depth exceeds %d at %s", ErrEscape, defaultMaxRemoveDepth, displayPath)
	}
	var st unix.Stat_t
	if err := fstatatNoIntr(parentFD, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil
		}
		return &fs.PathError{Op: "fstatat", Path: displayPath, Err: err}
	}
	if err := checkEntryDeletePolicy(&st, policy, displayPath); err != nil {
		return err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		if err := unlinkatNoIntr(parentFD, name, 0); err != nil && !errors.Is(err, unix.ENOENT) {
			return &fs.PathError{Op: "unlinkat", Path: displayPath, Err: err}
		}
		return nil
	}

	dirFD, err := openatNoIntr(parentFD, name, unixDirFlags, 0)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil
		}
		// If the directory was swapped for a symlink between fstatat and openat,
		// unlink the symlink itself rather than failing or following it.
		if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) {
			if uErr := unlinkatNoIntr(parentFD, name, 0); uErr != nil && !errors.Is(uErr, unix.ENOENT) {
				return &fs.PathError{Op: "unlinkat", Path: displayPath, Err: uErr}
			}
			return nil
		}
		return mapDirOpenErr("openat", displayPath, err)
	}

	var dirSt unix.Stat_t
	if err := fstatNoIntr(dirFD, &dirSt); err != nil {
		_ = unix.Close(dirFD)
		return &fs.PathError{Op: "fstat", Path: displayPath, Err: err}
	}
	if err := checkDirPolicy(&dirSt, policy, displayPath); err != nil {
		_ = unix.Close(dirFD)
		return err
	}
	// Ensure owned read-only directories can have their entries listed and removed.
	if dirSt.Uid == uint32(os.Geteuid()) && dirSt.Mode&0o700 != 0o700 {
		_ = unix.Fchmod(dirFD, uint32(dirSt.Mode&0o7777)|0o700)
	}

	dupFD, dupErr := unix.FcntlInt(uintptr(dirFD), unix.F_DUPFD_CLOEXEC, 0)
	if dupErr != nil {
		_ = unix.Close(dirFD)
		return dupErr
	}
	dirFile := os.NewFile(uintptr(dupFD), displayPath)
	names, readErr := dirFile.Readdirnames(-1)
	_ = dirFile.Close()
	if readErr != nil {
		_ = unix.Close(dirFD)
		return readErr
	}

	for _, child := range names {
		if child == "." || child == ".." {
			continue
		}
		if err := removeAllAt(dirFD, child, filepath.Join(displayPath, child), policy, depth+1); err != nil {
			_ = unix.Close(dirFD)
			return err
		}
	}
	_ = unix.Close(dirFD)

	if err := unlinkatNoIntr(parentFD, name, unix.AT_REMOVEDIR); err != nil && !errors.Is(err, unix.ENOENT) {
		return &fs.PathError{Op: "unlinkat", Path: displayPath, Err: err}
	}
	return nil
}

type statFileInfo struct {
	name string
	st   unix.Stat_t
}

func (fi statFileInfo) Name() string { return fi.name }
func (fi statFileInfo) Size() int64  { return fi.st.Size }
func (fi statFileInfo) IsDir() bool  { return fi.st.Mode&unix.S_IFMT == unix.S_IFDIR }
func (fi statFileInfo) Sys() any     { return &fi.st }

func (fi statFileInfo) ModTime() time.Time {
	sec, nsec := fi.st.Mtim.Unix()
	return time.Unix(sec, nsec)
}

func (fi statFileInfo) Mode() fs.FileMode {
	mode := fs.FileMode(fi.st.Mode & 0o777)
	switch fi.st.Mode & unix.S_IFMT {
	case unix.S_IFDIR:
		mode |= fs.ModeDir
	case unix.S_IFLNK:
		mode |= fs.ModeSymlink
	case unix.S_IFIFO:
		mode |= fs.ModeNamedPipe
	case unix.S_IFSOCK:
		mode |= fs.ModeSocket
	case unix.S_IFCHR:
		mode |= fs.ModeDevice | fs.ModeCharDevice
	case unix.S_IFBLK:
		mode |= fs.ModeDevice
	}
	if fi.st.Mode&syscall.S_ISUID != 0 {
		mode |= fs.ModeSetuid
	}
	if fi.st.Mode&syscall.S_ISGID != 0 {
		mode |= fs.ModeSetgid
	}
	if fi.st.Mode&syscall.S_ISVTX != 0 {
		mode |= fs.ModeSticky
	}
	return mode
}

// SameFile reports whether fi1 and fi2 describe the same underlying file or
// directory, supporting both scionfs FileInfo values and os.FileInfo values.
func SameFile(fi1, fi2 fs.FileInfo) bool {
	if fi1 == nil || fi2 == nil {
		return false
	}
	if os.SameFile(fi1, fi2) {
		return true
	}
	s1, ok1 := fi1.(statFileInfo)
	s2, ok2 := fi2.(statFileInfo)
	if ok1 && ok2 {
		return s1.st.Dev == s2.st.Dev && s1.st.Ino == s2.st.Ino
	}
	return false
}
