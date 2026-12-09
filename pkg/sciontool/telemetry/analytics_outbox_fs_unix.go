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

package telemetry

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/GoogleCloudPlatform/scion/internal/pinnedfd"
	"github.com/GoogleCloudPlatform/scion/pkg/util/privatefs"
	"golang.org/x/sys/unix"
)

const (
	// maxOutboxMetaReadBytes caps metadata, counter, intent, and index reads.
	maxOutboxMetaReadBytes int64 = 1 << 20
)

// outboxFileStat holds metadata from an fd-anchored no-follow stat.
type outboxFileStat struct {
	size    int64
	modTime time.Time
	isDir   bool
	isReg   bool
	isLink  bool
	nlink   uint64
}

func validateOutboxComponent(name string) error {
	if name == "" || name == "." || name == ".." || strings.ContainsRune(name, '/') || strings.ContainsRune(name, '\x00') {
		return fmt.Errorf("analytics outbox: invalid path component %q", name)
	}
	return nil
}

func computeOutboxAnchor(dir string) (string, []string, error) {
	if dir == "" {
		return "", nil, errors.New("analytics outbox: empty directory")
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", nil, fmt.Errorf("analytics outbox: resolve dir: %w", err)
	}
	clean := filepath.Clean(abs)
	parent := filepath.Dir(clean)
	grandparent := filepath.Dir(parent)
	if grandparent == parent || parent == clean {
		trimmed := strings.TrimPrefix(clean, string(filepath.Separator))
		if trimmed == "" {
			return string(filepath.Separator), nil, nil
		}
		return string(filepath.Separator), strings.Split(trimmed, string(filepath.Separator)), nil
	}
	return grandparent, []string{filepath.Base(parent), filepath.Base(clean)}, nil
}

func splitRelParts(rel string) ([]string, error) {
	if rel == "" || rel == "." {
		return nil, nil
	}
	clean := filepath.ToSlash(filepath.Clean(rel))
	if strings.HasPrefix(clean, "/") || clean == ".." || strings.HasPrefix(clean, "../") {
		return nil, fmt.Errorf("analytics outbox: invalid relative path %q", rel)
	}
	parts := strings.Split(clean, "/")
	for _, p := range parts {
		if err := validateOutboxComponent(p); err != nil {
			return nil, err
		}
	}
	return parts, nil
}

func statFromUnix(st unix.Stat_t) outboxFileStat {
	ft := st.Mode & unix.S_IFMT
	return outboxFileStat{
		size:    st.Size,
		modTime: time.Unix(st.Mtim.Unix()),
		isDir:   ft == unix.S_IFDIR,
		isReg:   ft == unix.S_IFREG,
		isLink:  ft == unix.S_IFLNK,
		nlink:   uint64(st.Nlink),
	}
}

func openOutboxBaseDir(base string) (int, error) {
	fd, err := unix.Open(base, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, syscall.ENOENT) {
			return -1, os.ErrNotExist
		}
		return -1, fmt.Errorf("analytics outbox: open base dir: %w", err)
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		_ = unix.Close(fd)
		return -1, fmt.Errorf("analytics outbox: fstat base dir: %w", err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		_ = unix.Close(fd)
		return -1, errors.New("analytics outbox: base path is not a directory")
	}
	return fd, nil
}

func openChildDirNoFollow(parentFD int, name string) (int, error) {
	if err := validateOutboxComponent(name); err != nil {
		return -1, err
	}
	fd, err := unix.Openat(parentFD, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, syscall.ENOENT) {
			return -1, os.ErrNotExist
		}
		if errors.Is(err, syscall.ELOOP) {
			return -1, fmt.Errorf("analytics outbox: refusing symlink %s: %w", name, privatefs.ErrReparsePoint)
		}
		if errors.Is(err, syscall.ENOTDIR) {
			// Distinguish a symlink leaf (some platforms return ENOTDIR for
			// O_DIRECTORY|O_NOFOLLOW on a symlink) from a plain non-directory.
			var st unix.Stat_t
			if ferr := unix.Fstatat(parentFD, name, &st, unix.AT_SYMLINK_NOFOLLOW); ferr == nil && st.Mode&unix.S_IFMT == unix.S_IFLNK {
				return -1, fmt.Errorf("analytics outbox: refusing symlink %s: %w", name, privatefs.ErrReparsePoint)
			}
			return -1, fmt.Errorf("analytics outbox: %s is not a directory: %w", name, syscall.ENOTDIR)
		}
		return -1, fmt.Errorf("analytics outbox: openat %s: %w", name, err)
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		_ = unix.Close(fd)
		return -1, fmt.Errorf("analytics outbox: fstat %s: %w", name, err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		_ = unix.Close(fd)
		return -1, fmt.Errorf("analytics outbox: %s is not a directory", name)
	}
	return fd, nil
}

func (o *AnalyticsOutbox) anchorParts() (string, []string, error) {
	if o.anchorBase != "" {
		return o.anchorBase, o.anchorRel, nil
	}
	return computeOutboxAnchor(o.dir)
}

// openDirFD walks from anchorBase through anchorRel and relDir with
// O_DIRECTORY|O_NOFOLLOW at every component. The caller must close the fd.
func (o *AnalyticsOutbox) openDirFD(relDir ...string) (int, error) {
	base, anchorRel, err := o.anchorParts()
	if err != nil {
		return -1, err
	}
	curFD, err := openOutboxBaseDir(base)
	if err != nil {
		return -1, err
	}
	walk := func(parts []string) error {
		for _, p := range parts {
			nextFD, oerr := openChildDirNoFollow(curFD, p)
			_ = unix.Close(curFD)
			if oerr != nil {
				curFD = -1
				return oerr
			}
			curFD = nextFD
		}
		return nil
	}
	if err := walk(anchorRel); err != nil {
		return -1, err
	}
	if err := walk(relDir); err != nil {
		return -1, err
	}
	return curFD, nil
}

func (o *AnalyticsOutbox) labelPathFor(relDir []string, leaf string) string {
	parts := make([]string, 0, 1+len(relDir)+1)
	parts = append(parts, o.dir)
	parts = append(parts, relDir...)
	if leaf != "" {
		parts = append(parts, leaf)
	}
	return filepath.Join(parts...)
}

func (o *AnalyticsOutbox) ensureChildDirNoFollow(parentFD int, name, labelPath string) (int, error) {
	if err := validateOutboxComponent(name); err != nil {
		return -1, err
	}
	fd, err := openChildDirNoFollow(parentFD, name)
	if err == nil {
		return fd, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return -1, err
	}
	if merr := unix.Mkdirat(parentFD, name, 0o700); merr != nil {
		if errors.Is(merr, syscall.EEXIST) {
			return openChildDirNoFollow(parentFD, name)
		}
		return -1, fmt.Errorf("analytics outbox: mkdirat %s: %w", name, merr)
	}
	fd, err = openChildDirNoFollow(parentFD, name)
	if err != nil {
		_ = unix.Unlinkat(parentFD, name, unix.AT_REMOVEDIR)
		return -1, err
	}
	if err := o.ownFD(fd, labelPath); err != nil {
		_ = unix.Close(fd)
		_ = unix.Unlinkat(parentFD, name, unix.AT_REMOVEDIR)
		return -1, err
	}
	if err := unix.Fsync(parentFD); err != nil {
		_ = unix.Close(fd)
		return -1, fmt.Errorf("analytics outbox: syncing %s: %w", filepath.Dir(labelPath), err)
	}
	return fd, nil
}

// ensureDirChain ensures anchorBase exists (unchowned) and then walks
// anchorRel + relParts via O_DIRECTORY|O_NOFOLLOW, creating missing
// directories with mkdirat(0700), fchown, and parent fsync.
func (o *AnalyticsOutbox) ensureDirChain(relParts ...string) error {
	base, anchorRel, err := o.anchorParts()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(base, 0o755); err != nil {
		return fmt.Errorf("analytics outbox: %w", err)
	}
	curFD, err := openOutboxBaseDir(base)
	if err != nil {
		return err
	}
	defer func() {
		if curFD >= 0 {
			_ = unix.Close(curFD)
		}
	}()
	curLabel := base
	allParts := make([]string, 0, len(anchorRel)+len(relParts))
	allParts = append(allParts, anchorRel...)
	allParts = append(allParts, relParts...)
	for _, p := range allParts {
		curLabel = filepath.Join(curLabel, p)
		nextFD, cerr := o.ensureChildDirNoFollow(curFD, p, curLabel)
		_ = unix.Close(curFD)
		if cerr != nil {
			curFD = -1
			return cerr
		}
		curFD = nextFD
	}
	return nil
}

// ownFD applies ownership to an already-open file or directory descriptor
// using fchown(2) when running as root with an owner configured.
func (o *AnalyticsOutbox) ownFD(fd int, labelPath string) error {
	if o.owner == nil || o.geteuid() != 0 || o.owner.UID <= 0 {
		return nil
	}
	if o.chown != nil {
		if err := o.chown(labelPath, o.owner.UID, o.owner.GID); err != nil {
			return fmt.Errorf("analytics outbox: chown %s: %w", labelPath, err)
		}
		return nil
	}
	if err := unix.Fchown(fd, o.owner.UID, o.owner.GID); err != nil {
		return fmt.Errorf("analytics outbox: fchown %s: %w", labelPath, err)
	}
	return nil
}

// openRegularAt opens an existing regular file strictly under dirFD using
// O_NOFOLLOW|O_NONBLOCK, verifying S_IFREG and nlink == 1 unconditionally.
func openRegularAt(dirFD int, name string, flags int) (*os.File, unix.Stat_t, error) {
	if err := validateOutboxComponent(name); err != nil {
		return nil, unix.Stat_t{}, err
	}
	fd, st, err := pinnedfd.OpenRegularFD(dirFD, name, flags, "analytics outbox")
	if err != nil {
		return nil, unix.Stat_t{}, err
	}
	if st.Nlink != 1 {
		_ = unix.Close(fd)
		return nil, unix.Stat_t{}, fmt.Errorf("analytics outbox: refusing hard-linked file %s (nlink=%d): %w", name, st.Nlink, ErrOutboxHardLinkRefused)
	}
	return os.NewFile(uintptr(fd), name), st, nil
}

// verifyRegularIfPresentAt verifies that name, if present in dirFD, is a
// single-link regular file (refusing symlinks, non-regular files, and hard
// links). Missing files return nil.
func verifyRegularIfPresentAt(dirFD int, name string) error {
	if err := validateOutboxComponent(name); err != nil {
		return err
	}
	var st unix.Stat_t
	if err := unix.Fstatat(dirFD, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if errors.Is(err, syscall.ENOENT) {
			return nil
		}
		return fmt.Errorf("analytics outbox: fstatat %s: %w", name, err)
	}
	switch st.Mode & unix.S_IFMT {
	case unix.S_IFLNK:
		return fmt.Errorf("analytics outbox: refusing symlink %s: %w", name, privatefs.ErrReparsePoint)
	case unix.S_IFREG:
		if st.Nlink != 1 {
			return fmt.Errorf("analytics outbox: refusing hard-linked file %s (nlink=%d): %w", name, st.Nlink, ErrOutboxHardLinkRefused)
		}
		return nil
	default:
		return fmt.Errorf("analytics outbox: refusing %s: not a regular file", name)
	}
}

func statRegularAt(dirFD int, name string) (outboxFileStat, error) {
	if err := validateOutboxComponent(name); err != nil {
		return outboxFileStat{}, err
	}
	var st unix.Stat_t
	if err := unix.Fstatat(dirFD, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if errors.Is(err, syscall.ENOENT) {
			return outboxFileStat{}, os.ErrNotExist
		}
		return outboxFileStat{}, fmt.Errorf("analytics outbox: fstatat %s: %w", name, err)
	}
	switch st.Mode & unix.S_IFMT {
	case unix.S_IFLNK:
		return outboxFileStat{}, fmt.Errorf("analytics outbox: refusing symlink %s: %w", name, privatefs.ErrReparsePoint)
	case unix.S_IFREG:
		if st.Nlink != 1 {
			return outboxFileStat{}, fmt.Errorf("analytics outbox: refusing hard-linked file %s (nlink=%d): %w", name, st.Nlink, ErrOutboxHardLinkRefused)
		}
		return statFromUnix(st), nil
	default:
		return outboxFileStat{}, fmt.Errorf("analytics outbox: refusing %s: not a regular file", name)
	}
}

func lstatAt(dirFD int, name string) (outboxFileStat, error) {
	if err := validateOutboxComponent(name); err != nil {
		return outboxFileStat{}, err
	}
	var st unix.Stat_t
	if err := unix.Fstatat(dirFD, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if errors.Is(err, syscall.ENOENT) {
			return outboxFileStat{}, os.ErrNotExist
		}
		return outboxFileStat{}, fmt.Errorf("analytics outbox: fstatat %s: %w", name, err)
	}
	return statFromUnix(st), nil
}

func readDirAt(dirFD int) ([]fs.DirEntry, error) {
	dupFD, err := unix.FcntlInt(uintptr(dirFD), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("analytics outbox: dup dir fd: %w", err)
	}
	f := os.NewFile(uintptr(dupFD), ".")
	defer func() { _ = f.Close() }()
	_, _ = f.Seek(0, io.SeekStart)
	entries, err := f.ReadDir(-1)
	if err != nil {
		return nil, fmt.Errorf("analytics outbox: readdir: %w", err)
	}
	return entries, nil
}

func unlinkFileAt(dirFD int, name string) error {
	if err := validateOutboxComponent(name); err != nil {
		return err
	}
	if err := unix.Unlinkat(dirFD, name, 0); err != nil {
		if errors.Is(err, syscall.ENOENT) {
			return os.ErrNotExist
		}
		return fmt.Errorf("analytics outbox: unlinkat %s: %w", name, err)
	}
	return nil
}

func rmdirAt(dirFD int, name string) error {
	if err := validateOutboxComponent(name); err != nil {
		return err
	}
	if err := unix.Unlinkat(dirFD, name, unix.AT_REMOVEDIR); err != nil {
		if errors.Is(err, syscall.ENOENT) {
			return os.ErrNotExist
		}
		return fmt.Errorf("analytics outbox: rmdir %s: %w", name, err)
	}
	return nil
}

func (o *AnalyticsOutbox) syncDirFD(dirFD int, labelDir string) error {
	if o.fsyncDir != nil {
		return o.fsyncDir(labelDir)
	}
	if err := unix.Fsync(dirFD); err != nil {
		return fmt.Errorf("analytics outbox: syncing %s: %w", labelDir, err)
	}
	return nil
}

func (o *AnalyticsOutbox) syncDirIn(relDir []string) error {
	dirFD, err := o.openDirFD(relDir...)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(dirFD) }()
	return o.syncDirFD(dirFD, o.labelPathFor(relDir, ""))
}

// openCreateOwned opens name in the outbox root directory with flags, creating
// it (mode 0600, O_EXCL|O_NOFOLLOW|O_NONBLOCK) if missing and applying fchown
// before returning. Existing entries are opened via openRegularAt, refusing
// symlinks, non-regular files, and hard links.
func (o *AnalyticsOutbox) openCreateOwned(name string, flags int) (*os.File, bool, error) {
	if err := validateOutboxComponent(name); err != nil {
		return nil, false, err
	}
	dirFD, err := o.openDirFD()
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = unix.Close(dirFD) }()

	fd, err := unix.Openat(dirFD, name, flags|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0o600)
	if err == nil {
		var st unix.Stat_t
		if ferr := unix.Fstat(fd, &st); ferr != nil || st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink != 1 {
			_ = unix.Close(fd)
			_ = unix.Unlinkat(dirFD, name, 0)
			if ferr != nil {
				return nil, false, fmt.Errorf("analytics outbox: fstat %s: %w", name, ferr)
			}
			return nil, false, fmt.Errorf("analytics outbox: refusing %s: not a single-link regular file", name)
		}
		if cerr := unix.Fchmod(fd, 0o600); cerr != nil {
			_ = unix.Close(fd)
			_ = unix.Unlinkat(dirFD, name, 0)
			return nil, false, fmt.Errorf("analytics outbox: fchmod %s: %w", name, cerr)
		}
		if oerr := o.ownFD(fd, o.path(name)); oerr != nil {
			_ = unix.Close(fd)
			_ = unix.Unlinkat(dirFD, name, 0)
			return nil, false, oerr
		}
		return os.NewFile(uintptr(fd), o.path(name)), true, nil
	}
	if !errors.Is(err, syscall.EEXIST) {
		return nil, false, fmt.Errorf("analytics outbox: %w", err)
	}
	f, _, oerr := openRegularAt(dirFD, name, flags)
	if oerr != nil {
		return nil, false, oerr
	}
	return f, false, nil
}

func (o *AnalyticsOutbox) openRegularIn(relDir []string, name string, flags int) (*os.File, error) {
	dirFD, err := o.openDirFD(relDir...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = unix.Close(dirFD) }()
	f, _, err := openRegularAt(dirFD, name, flags)
	return f, err
}

func (o *AnalyticsOutbox) readFileIn(relDir []string, name string, maxBytes int64) ([]byte, error) {
	f, err := o.openRegularIn(relDir, name, unix.O_RDONLY)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	if maxBytes <= 0 {
		maxBytes = maxOutboxMetaReadBytes
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("analytics outbox: reading %s: %w", name, err)
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("analytics outbox: %s exceeds %d-byte limit", name, maxBytes)
	}
	return data, nil
}

func (o *AnalyticsOutbox) statRegularIn(relDir []string, name string) (outboxFileStat, error) {
	dirFD, err := o.openDirFD(relDir...)
	if err != nil {
		return outboxFileStat{}, err
	}
	defer func() { _ = unix.Close(dirFD) }()
	return statRegularAt(dirFD, name)
}

func (o *AnalyticsOutbox) lstatIn(relDir []string, name string) (outboxFileStat, error) {
	dirFD, err := o.openDirFD(relDir...)
	if err != nil {
		return outboxFileStat{}, err
	}
	defer func() { _ = unix.Close(dirFD) }()
	return lstatAt(dirFD, name)
}

func (o *AnalyticsOutbox) readDirIn(relDir []string) ([]fs.DirEntry, error) {
	dirFD, err := o.openDirFD(relDir...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = unix.Close(dirFD) }()
	return readDirAt(dirFD)
}

func (o *AnalyticsOutbox) removeFileIn(relDir []string, name string) error {
	dirFD, err := o.openDirFD(relDir...)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(dirFD) }()
	return unlinkFileAt(dirFD, name)
}

func (o *AnalyticsOutbox) removeDirIn(relDir []string, name string) error {
	dirFD, err := o.openDirFD(relDir...)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(dirFD) }()
	return rmdirAt(dirFD, name)
}

func (o *AnalyticsOutbox) renameFileIn(oldRelDir []string, oldName string, newRelDir []string, newName string) error {
	if err := validateOutboxComponent(oldName); err != nil {
		return err
	}
	if err := validateOutboxComponent(newName); err != nil {
		return err
	}
	oldFD, err := o.openDirFD(oldRelDir...)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(oldFD) }()

	// Refuse renaming a symlink, non-regular file, or hard-linked file.
	if _, err := statRegularAt(oldFD, oldName); err != nil {
		return err
	}

	newFD := oldFD
	if !equalStringSlices(oldRelDir, newRelDir) {
		newFD, err = o.openDirFD(newRelDir...)
		if err != nil {
			return err
		}
		defer func() { _ = unix.Close(newFD) }()
	}
	if err := verifyRegularIfPresentAt(newFD, newName); err != nil {
		return err
	}
	if err := unix.Renameat(oldFD, oldName, newFD, newName); err != nil {
		return fmt.Errorf("analytics outbox: renameat %s -> %s: %w", oldName, newName, err)
	}
	return nil
}

func equalStringSlices(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func (o *AnalyticsOutbox) relDirForPath(targetDir string) ([]string, error) {
	rel, err := filepath.Rel(o.dir, targetDir)
	if err != nil {
		return nil, fmt.Errorf("analytics outbox: resolve relative dir: %w", err)
	}
	return splitRelParts(rel)
}

// linkFileNoFollow is the default o.link implementation using linkat(2) on an
// fd-anchored directory descriptor.
func (o *AnalyticsOutbox) linkFileNoFollow(oldname, newname string) error {
	oldDir, oldLeaf := filepath.Dir(oldname), filepath.Base(oldname)
	newDir, newLeaf := filepath.Dir(newname), filepath.Base(newname)
	if filepath.Clean(oldDir) != filepath.Clean(newDir) {
		return fmt.Errorf("analytics outbox: cross-directory link refused")
	}
	if err := validateOutboxComponent(oldLeaf); err != nil {
		return err
	}
	if err := validateOutboxComponent(newLeaf); err != nil {
		return err
	}
	relDir, err := o.relDirForPath(oldDir)
	if err != nil {
		return err
	}
	dirFD, err := o.openDirFD(relDir...)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(dirFD) }()
	if err := unix.Linkat(dirFD, oldLeaf, dirFD, newLeaf, 0); err != nil {
		return &os.LinkError{Op: "link", Old: oldname, New: newname, Err: err}
	}
	return nil
}

// openReadyFileNoFollow is the default o.openFile implementation for Drain and
// DrainBatch, opening the ready file through an fd-anchored O_NOFOLLOW handle.
func (o *AnalyticsOutbox) openReadyFileNoFollow(fullPath string) (readyFile, error) {
	relDir, err := o.relDirForPath(filepath.Dir(fullPath))
	if err != nil {
		return nil, err
	}
	leaf := filepath.Base(fullPath)
	return o.openRegularIn(relDir, leaf, unix.O_RDONLY)
}

func (o *AnalyticsOutbox) linkNoReplaceAt(dirFD int, targetDirPath, tmpName, dst string) error {
	dstLeaf := filepath.Base(dst)
	if err := validateOutboxComponent(dstLeaf); err != nil {
		return err
	}
	if filepath.Clean(filepath.Dir(dst)) != filepath.Clean(targetDirPath) {
		return fmt.Errorf("analytics outbox: link destination escapes target directory")
	}
	tmpFull := filepath.Join(targetDirPath, tmpName)
	err := o.link(tmpFull, dst)
	if err == nil || !linksUnsupported(err) {
		return err
	}
	if _, serr := lstatAt(dirFD, dstLeaf); !errors.Is(serr, os.ErrNotExist) {
		return fmt.Errorf("analytics outbox: link %s: %w (rename fallback refused: %v)", dst, err, serr)
	}
	if rerr := unix.Renameat(dirFD, tmpName, dirFD, dstLeaf); rerr != nil {
		return rerr
	}
	o.commitLinkFallbacks.Add(1)
	return nil
}

func (o *AnalyticsOutbox) writeFileFromCommitIn(relDir []string, name string, fill func(io.Writer) error, guard func(link func(dst string) error) error) error {
	if err := validateOutboxComponent(name); err != nil {
		return err
	}
	dirFD, err := o.openDirFD(relDir...)
	if err != nil {
		return fmt.Errorf("analytics outbox: writing %s: %w", name, err)
	}
	defer func() { _ = unix.Close(dirFD) }()

	if guard == nil {
		if err := verifyRegularIfPresentAt(dirFD, name); err != nil {
			return fmt.Errorf("analytics outbox: writing %s: %w", name, err)
		}
	}

	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return fmt.Errorf("analytics outbox: writing %s: %w", name, err)
	}
	tmpName := "." + name + ".tmp-" + hex.EncodeToString(rnd[:])
	fd, err := unix.Openat(dirFD, tmpName, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return fmt.Errorf("analytics outbox: writing %s: %w", name, err)
	}
	defer func() { _ = unix.Unlinkat(dirFD, tmpName, 0) }()

	targetDirPath := o.labelPathFor(relDir, "")
	tmpLabel := filepath.Join(targetDirPath, tmpName)

	if err := unix.Fchmod(fd, 0o600); err != nil {
		_ = unix.Close(fd)
		return fmt.Errorf("analytics outbox: writing %s: %w", name, err)
	}

	tmp := os.NewFile(uintptr(fd), tmpLabel)
	err = fill(tmp)
	if err == nil {
		err = tmp.Sync()
	}
	if err == nil {
		err = o.ownFD(int(tmp.Fd()), tmpLabel)
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		if guard != nil {
			err = guard(func(dst string) error { return o.linkNoReplaceAt(dirFD, targetDirPath, tmpName, dst) })
		} else {
			err = unix.Renameat(dirFD, tmpName, dirFD, name)
		}
	}
	if err != nil {
		return fmt.Errorf("analytics outbox: writing %s: %w", name, err)
	}
	if err := unix.Fsync(dirFD); err != nil {
		return fmt.Errorf("analytics outbox: syncing %s: %w", targetDirPath, err)
	}
	return nil
}

func (o *AnalyticsOutbox) removeIndexBatchLocked(batch []indexAge) (int, error) {
	indexFD, err := o.openDirFD("index")
	if err != nil {
		return 0, err
	}
	defer func() { _ = unix.Close(indexFD) }()

	removed := 0
	for _, a := range batch {
		st, serr := statRegularAt(indexFD, a.name)
		if serr != nil || !st.modTime.Before(a.mod) {
			continue
		}
		if unlinkFileAt(indexFD, a.name) == nil {
			removed++
		}
	}
	if removed > 0 {
		return removed, o.syncDirFD(indexFD, o.indexDir())
	}
	return 0, nil
}

func openOutboxPathDirFD(dir string) (int, error) {
	base, rel, err := computeOutboxAnchor(dir)
	if err != nil {
		return -1, err
	}
	curFD, err := openOutboxBaseDir(base)
	if err != nil {
		return -1, err
	}
	for _, p := range rel {
		nextFD, oerr := openChildDirNoFollow(curFD, p)
		_ = unix.Close(curFD)
		if oerr != nil {
			return -1, oerr
		}
		curFD = nextFD
	}
	return curFD, nil
}

func statHubMarkerNoFollow(hubDir, marker string) bool {
	if hubDir == "" {
		return false
	}
	dirFD, err := openOutboxPathDirFD(hubDir)
	if err != nil {
		return false
	}
	defer func() { _ = unix.Close(dirFD) }()
	_, err = statRegularAt(dirFD, marker)
	return err == nil
}

func clearHubMarkersNoFollow(hubDir string) {
	if hubDir == "" {
		return
	}
	dirFD, err := openOutboxPathDirFD(hubDir)
	if err != nil {
		return
	}
	defer func() { _ = unix.Close(dirFD) }()
	removed := unlinkFileAt(dirFD, hubOutboxActiveMarker) == nil
	if unlinkFileAt(dirFD, hubOutboxSuppressMarker) == nil {
		removed = true
	}
	if removed {
		_ = unix.Fsync(dirFD)
	}
}

func syncDir(dir string) error {
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("analytics outbox: %w", err)
	}
	defer func() { _ = unix.Close(fd) }()
	if err := unix.Fsync(fd); err != nil {
		return fmt.Errorf("analytics outbox: syncing %s: %w", dir, err)
	}
	return nil
}
