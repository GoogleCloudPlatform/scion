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

package scionfs

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"

	"golang.org/x/sys/windows"

	"github.com/GoogleCloudPlatform/scion/pkg/util/pathcanon"
	"github.com/GoogleCloudPlatform/scion/pkg/util/privatefs"
)

// Dir is an anchored, confined handle to a directory on Windows backed by
// privatefs.Tree (handle-relative NT walks refusing reparse points) and
// os.Root (confined leaf operations).
type Dir struct {
	mu     sync.RWMutex
	tree   *privatefs.Tree
	root   *os.Root
	path   string
	opts   Options
	closed bool
}

func isSymlinkOrReparse(mode fs.FileMode) bool {
	return mode&(fs.ModeSymlink|fs.ModeIrregular) != 0
}

func mapWinErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, privatefs.ErrReparsePoint) {
		return fmt.Errorf("%w: %v", ErrSymlink, err)
	}
	if errors.Is(err, privatefs.ErrHardLinked) {
		return fmt.Errorf("%w: %v", ErrHardLinked, err)
	}
	if errors.Is(err, privatefs.ErrNotPrivate) {
		return fmt.Errorf("%w: %v", ErrOwnership, err)
	}
	if errors.Is(err, windows.ERROR_DIRECTORY) {
		return fmt.Errorf("%w: %v", ErrNotDirectory, err)
	}
	return err
}

func classifyWinDirOpenErr(tree *privatefs.Tree, slashRel, target string, err error) error {
	mapped := mapWinErr(err)
	if errors.Is(mapped, ErrSymlink) || errors.Is(mapped, ErrNotDirectory) {
		return mapped
	}
	// On Windows, opening a regular file with FILE_DIRECTORY_FILE may return
	// ERROR_PATH_NOT_FOUND rather than ERROR_DIRECTORY. Probe via OpenNoFollow
	// so an existing non-directory reports ErrNotDirectory while genuinely
	// missing paths preserve fs.ErrNotExist and reparse points report ErrSymlink.
	if probe, pErr := tree.OpenNoFollow(slashRel); pErr == nil {
		info, iErr := fileInfoByHandle(probe)
		_ = probe.Close()
		if iErr == nil && info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 {
			return fmt.Errorf("%w: %s", ErrNotDirectory, target)
		}
	} else if errors.Is(pErr, privatefs.ErrReparsePoint) {
		return fmt.Errorf("%w: %v", ErrSymlink, pErr)
	}
	return mapped
}

func fileInfoByHandle(f *os.File) (windows.ByHandleFileInformation, error) {
	var info windows.ByHandleFileInformation
	err := windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &info)
	runtime.KeepAlive(f)
	return info, err
}

func sameHandleIdentity(a, b windows.ByHandleFileInformation) bool {
	return a.VolumeSerialNumber == b.VolumeSerialNumber &&
		a.FileIndexHigh == b.FileIndexHigh &&
		a.FileIndexLow == b.FileIndexLow
}

func checkWinPolicy(f *os.File, info windows.ByHandleFileInformation, policy TrustPolicy, isDir bool, target string) error {
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return fmt.Errorf("%w: %s", ErrSymlink, target)
	}
	if isDir {
		if info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 {
			return fmt.Errorf("%w: %s", ErrNotDirectory, target)
		}
	} else {
		if info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0 {
			return fmt.Errorf("%w: %s", ErrNotRegular, target)
		}
		if policy.RequireSingleLink && info.NumberOfLinks != 1 {
			return fmt.Errorf("%w: %s has link count %d", ErrHardLinked, target, info.NumberOfLinks)
		}
	}
	if policy.RequireOwnedByCurrentUser && policy.RejectGroupWorldWritable {
		if err := privatefs.CheckNoForeignWriters(f); err != nil {
			return fmt.Errorf("%w: %s: %v", ErrOwnership, target, err)
		}
	} else {
		if policy.RequireOwnedByCurrentUser {
			owned, err := privatefs.OwnedByCurrentUser(f)
			if err != nil {
				return fmt.Errorf("%w: %s: %v", ErrOwnership, target, err)
			}
			if !owned {
				return fmt.Errorf("%w: %s is not owned by the current user", ErrOwnership, target)
			}
		}
		if policy.RejectGroupWorldWritable {
			if err := privatefs.CheckNoForeignWriters(f); err != nil {
				return fmt.Errorf("%w: %s: %v", ErrOwnership, target, err)
			}
		}
	}
	return nil
}

func checkWinDeletePolicy(f *os.File, policy TrustPolicy, target string) error {
	if !policy.RequireOwnedByCurrentUser && !policy.RejectGroupWorldWritable {
		return nil
	}
	if policy.RequireOwnedByCurrentUser && policy.RejectGroupWorldWritable {
		if err := privatefs.CheckNoForeignWriters(f); err != nil {
			return fmt.Errorf("%w: %s: %v", ErrOwnership, target, err)
		}
		return nil
	}
	if policy.RequireOwnedByCurrentUser {
		owned, err := privatefs.OwnedByCurrentUser(f)
		if err != nil {
			return fmt.Errorf("%w: %s: %v", ErrOwnership, target, err)
		}
		if !owned {
			return fmt.Errorf("%w: %s is not owned by the current user", ErrOwnership, target)
		}
	}
	if policy.RejectGroupWorldWritable {
		if err := privatefs.CheckNoForeignWriters(f); err != nil {
			return fmt.Errorf("%w: %s: %v", ErrOwnership, target, err)
		}
	}
	return nil
}

// openAnchorPairVerified opens a privatefs.Tree and os.Root on clean, enforces
// opts.Policy on the opened root directory handle, and (when expected is
// non-nil) verifies that the opened directory has the exact same volume serial
// and file index as expected so no path swap can occur between verification
// and anchor creation.
func openAnchorPairVerified(clean string, opts Options, expected *windows.ByHandleFileInformation) (*Dir, error) {
	tree, err := privatefs.OpenTree(clean, privatefs.TreeOptions{})
	if err != nil {
		return nil, mapWinErr(err)
	}
	root, err := os.OpenRoot(clean)
	if err != nil {
		_ = tree.Close()
		return nil, err
	}
	rootDir, err := root.Open(".")
	if err != nil {
		_ = root.Close()
		_ = tree.Close()
		return nil, err
	}
	rootInfo, iErr := fileInfoByHandle(rootDir)
	if iErr == nil {
		iErr = checkWinPolicy(rootDir, rootInfo, opts.Policy, true, clean)
	}
	_ = rootDir.Close()
	if iErr != nil {
		_ = root.Close()
		_ = tree.Close()
		return nil, iErr
	}
	if expected != nil && !sameHandleIdentity(*expected, rootInfo) {
		_ = root.Close()
		_ = tree.Close()
		return nil, fmt.Errorf("%w: %s changed while opening", ErrSymlink, clean)
	}
	return &Dir{
		tree: tree,
		root: root,
		path: clean,
		opts: opts,
	}, nil
}

// Open opens rootPath as an anchored Dir on Windows, refusing a reparse point
// (symlink or junction) at the anchor itself.
func Open(rootPath string, opts Options) (*Dir, error) {
	if rootPath == "" || strings.ContainsRune(rootPath, 0) {
		return nil, fmt.Errorf("%w: invalid root path", ErrEscape)
	}
	if err := pathcanon.ValidInputPath(rootPath); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrEscape, err)
	}
	opts = normalizeOptions(opts)
	clean := filepath.Clean(rootPath)
	callBeforeStepHook("open", clean)

	parent := filepath.Dir(clean)
	base := filepath.Base(clean)
	if parent != clean && base != "" && base != "." {
		parentTree, err := privatefs.OpenTree(parent, privatefs.TreeOptions{})
		if err != nil {
			return nil, mapWinErr(err)
		}
		anchorDir, err := parentTree.OpenDir(base)
		if err != nil {
			classified := classifyWinDirOpenErr(parentTree, base, clean, err)
			_ = parentTree.Close()
			return nil, classified
		}
		_ = parentTree.Close()
		// Keep anchorDir open across openAnchorPairVerified so NTFS cannot
		// reuse its file index and sameHandleIdentity confirms no swap.
		defer func() { _ = anchorDir.Close() }()
		info, iErr := fileInfoByHandle(anchorDir)
		if iErr == nil {
			iErr = checkWinPolicy(anchorDir, info, opts.Policy, true, clean)
		}
		if iErr != nil {
			return nil, iErr
		}
		return openAnchorPairVerified(clean, opts, &info)
	}
	return openAnchorPairVerified(clean, opts, nil)
}

// OpenBelow opens rel below trustedBase on Windows, refusing any reparse point
// (symlink or junction) at every component of rel, enforcing opts.Policy on
// intermediate and target directories, and verifying containment via
// pathcanon.Within.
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

	baseTree, err := privatefs.OpenTree(cleanBase, privatefs.TreeOptions{})
	if err != nil {
		return nil, mapWinErr(err)
	}
	defer func() { _ = baseTree.Close() }()

	if len(parts) == 0 {
		return openAnchorPairVerified(cleanBase, opts, nil)
	}

	if err := verifyParentDirs(baseTree, cleanBase, parts, opts.Policy); err != nil {
		return nil, err
	}

	slashRel := path.Join(parts...)
	callBeforeStepHook("open_below", slashRel)
	subFile, err := baseTree.OpenDir(slashRel)
	if err != nil {
		return nil, classifyWinDirOpenErr(baseTree, slashRel, joinDisplayPath(cleanBase, parts...), err)
	}
	// Keep subFile open across openAnchorPairVerified to verify handle identity.
	defer func() { _ = subFile.Close() }()
	target := joinDisplayPath(cleanBase, parts...)
	info, iErr := fileInfoByHandle(subFile)
	if iErr == nil {
		iErr = checkWinPolicy(subFile, info, opts.Policy, true, target)
	}
	if iErr != nil {
		return nil, iErr
	}

	ok, err := pathcanon.Within(cleanBase, target)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrEscape, err)
	}
	if !ok {
		return nil, fmt.Errorf("%w: %s is outside %s", ErrEscape, target, cleanBase)
	}
	return openAnchorPairVerified(target, opts, &info)
}

// OpenCreate opens rel below trustedBase on Windows, creating missing
// components of rel without following reparse points and applying
// opts.Protection (owner-only DACL when Private).
func OpenCreate(trustedBase, rel string, _ fs.FileMode, opts Options) (*Dir, error) {
	if trustedBase == "" || strings.ContainsRune(trustedBase, 0) {
		return nil, fmt.Errorf("%w: invalid trusted base path", ErrEscape)
	}
	parts, err := splitRel(rel, true)
	if err != nil {
		return nil, err
	}
	opts = normalizeOptions(opts)
	cleanBase := filepath.Clean(trustedBase)

	if len(parts) > 0 {
		baseTree, err := privatefs.OpenTree(cleanBase, privatefs.TreeOptions{})
		if err != nil {
			return nil, mapWinErr(err)
		}
		slashRel := path.Join(parts...)
		callBeforeStepHook("open_create", slashRel)
		mErr := baseTree.MkdirAll(slashRel, opts.Protection)
		_ = baseTree.Close()
		if mErr != nil {
			return nil, mapWinErr(mErr)
		}
	}
	return OpenBelow(cleanBase, rel, opts)
}

// FromRoot wraps an existing *os.Root in a Dir on Windows, enforcing
// opts.Policy and verifying the reopened anchor matches root's directory
// identity.
func FromRoot(root *os.Root, displayPath string, opts Options) (*Dir, error) {
	if root == nil {
		return nil, fmt.Errorf("%w: nil root", ErrNotDirectory)
	}
	opts = normalizeOptions(opts)
	rootDir, err := root.Open(".")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rootDir.Close() }()
	expectedInfo, err := fileInfoByHandle(rootDir)
	if err != nil {
		return nil, err
	}
	name := root.Name()
	if displayPath == "" {
		displayPath = name
	}
	d, err := openAnchorPairVerified(name, opts, &expectedInfo)
	if err != nil {
		return nil, err
	}
	d.path = displayPath
	return d, nil
}

// Path returns the display path of the anchored directory.
func (d *Dir) Path() string {
	return d.path
}

// Close closes the underlying privatefs.Tree and os.Root handles.
func (d *Dir) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil
	}
	d.closed = true
	var firstErr error
	if d.root != nil {
		if err := d.root.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
		d.root = nil
	}
	if d.tree != nil {
		if err := d.tree.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
		d.tree = nil
	}
	return firstErr
}

func (d *Dir) acquire() (*privatefs.Tree, *os.Root, func(), error) {
	d.mu.RLock()
	if d.closed || d.tree == nil || d.root == nil {
		d.mu.RUnlock()
		return nil, nil, nil, fs.ErrClosed
	}
	return d.tree, d.root, d.mu.RUnlock, nil
}

func verifyParentDirs(tree *privatefs.Tree, base string, parts []string, policy TrustPolicy) error {
	if len(parts) <= 1 {
		return nil
	}
	for i := 0; i < len(parts)-1; i++ {
		stepRel := path.Join(parts[:i+1]...)
		stepTarget := joinDisplayPath(base, parts[:i+1]...)
		f, err := tree.OpenDir(stepRel)
		if err != nil {
			return classifyWinDirOpenErr(tree, stepRel, stepTarget, err)
		}
		info, iErr := fileInfoByHandle(f)
		if iErr == nil {
			iErr = checkWinPolicy(f, info, policy, true, stepTarget)
		}
		_ = f.Close()
		if iErr != nil {
			return iErr
		}
	}
	return nil
}

// OpenDir opens subdirectory rel below d without following reparse points.
func (d *Dir) OpenDir(rel string) (*Dir, error) {
	parts, err := splitRel(rel, true)
	if err != nil {
		return nil, err
	}
	tree, root, release, err := d.acquire()
	if err != nil {
		return nil, err
	}
	defer release()

	if len(parts) == 0 {
		rootDir, err := root.Open(".")
		if err != nil {
			return nil, err
		}
		defer func() { _ = rootDir.Close() }()
		expected, err := fileInfoByHandle(rootDir)
		if err != nil {
			return nil, err
		}
		return openAnchorPairVerified(d.path, d.opts, &expected)
	}

	if err := verifyParentDirs(tree, d.path, parts, d.opts.Policy); err != nil {
		return nil, err
	}

	slashRel := path.Join(parts...)
	callBeforeStepHook("open_dir", slashRel)
	f, err := tree.OpenDir(slashRel)
	if err != nil {
		return nil, classifyWinDirOpenErr(tree, slashRel, joinDisplayPath(d.path, parts...), err)
	}
	defer func() { _ = f.Close() }()
	target := joinDisplayPath(d.path, parts...)
	info, iErr := fileInfoByHandle(f)
	if iErr == nil {
		iErr = checkWinPolicy(f, info, d.opts.Policy, true, target)
	}
	if iErr != nil {
		return nil, iErr
	}
	ok, err := pathcanon.Within(d.path, target)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrEscape, err)
	}
	if !ok {
		return nil, fmt.Errorf("%w: %s is outside %s", ErrEscape, target, d.path)
	}
	return openAnchorPairVerified(target, d.opts, &info)
}

// Lstat inspects rel below d without following reparse points.
func (d *Dir) Lstat(rel string) (fs.FileInfo, error) {
	parts, err := splitRel(rel, true)
	if err != nil {
		return nil, err
	}
	tree, root, release, err := d.acquire()
	if err != nil {
		return nil, err
	}
	defer release()

	if len(parts) == 0 {
		return root.Lstat(".")
	}
	if err := verifyParentDirs(tree, d.path, parts, d.opts.Policy); err != nil {
		return nil, err
	}
	callBeforeStepHook("lstat", rel)
	return root.Lstat(path.Join(parts...))
}

// ReadDir reads rel below d without following reparse points and returns
// entries sorted by name.
func (d *Dir) ReadDir(rel string) ([]fs.DirEntry, error) {
	if rel == "" {
		rel = "."
	}
	sub, err := d.OpenDir(rel)
	if err != nil {
		return nil, err
	}
	defer func() { _ = sub.Close() }()

	_, root, release, err := sub.acquire()
	if err != nil {
		return nil, err
	}
	defer release()

	f, err := root.Open(".")
	if err != nil {
		return nil, err
	}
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

// OpenRead opens rel for reading without following reparse points, enforcing
// regular-file type, link count, policy, and MaxReadBytes.
func (d *Dir) OpenRead(rel string) (*os.File, fs.FileInfo, error) {
	parts, err := splitRel(rel, false)
	if err != nil {
		return nil, nil, err
	}
	tree, root, release, err := d.acquire()
	if err != nil {
		return nil, nil, err
	}
	defer release()

	slashRel := path.Join(parts...)
	target := joinDisplayPath(d.path, parts...)
	if err := verifyParentDirs(tree, d.path, parts, d.opts.Policy); err != nil {
		return nil, nil, err
	}
	callBeforeStepHook("open_read", slashRel)

	// Walk handle-relative with FILE_OPEN_REPARSE_POINT to refuse any symlink
	// or junction along the path or at the leaf, and capture file identity.
	metaF, err := tree.OpenNoFollow(slashRel)
	if err != nil {
		return nil, nil, mapWinErr(err)
	}
	defer func() { _ = metaF.Close() }()
	metaInfo, err := fileInfoByHandle(metaF)
	if err == nil {
		err = checkWinPolicy(metaF, metaInfo, d.opts.Policy, false, target)
	}
	if err != nil {
		return nil, nil, err
	}

	f, err := root.Open(slashRel)
	if err != nil {
		return nil, nil, err
	}
	openInfo, err := fileInfoByHandle(f)
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	if !sameHandleIdentity(metaInfo, openInfo) {
		_ = f.Close()
		return nil, nil, fmt.Errorf("%w: %s changed while opening", ErrSymlink, target)
	}
	if openInfo.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		_ = f.Close()
		return nil, nil, fmt.Errorf("%w: %s", ErrSymlink, target)
	}
	if openInfo.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0 {
		_ = f.Close()
		return nil, nil, fmt.Errorf("%w: %s", ErrNotRegular, target)
	}
	if d.opts.Policy.RequireSingleLink && openInfo.NumberOfLinks != 1 {
		_ = f.Close()
		return nil, nil, fmt.Errorf("%w: %s has link count %d", ErrHardLinked, target, openInfo.NumberOfLinks)
	}

	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	if !fi.Mode().IsRegular() {
		_ = f.Close()
		return nil, nil, fmt.Errorf("%w: %s", ErrNotRegular, target)
	}
	if fi.Size() > d.opts.MaxReadBytes {
		_ = f.Close()
		return nil, nil, fmt.Errorf("%w: %s is %d bytes (limit %d)", ErrTooLarge, target, fi.Size(), d.opts.MaxReadBytes)
	}
	return f, fi, nil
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

// MkdirAll creates rel and any missing parent directories below d without
// following reparse points.
func (d *Dir) MkdirAll(rel string, _ fs.FileMode) error {
	parts, err := splitRel(rel, false)
	if err != nil {
		return err
	}
	tree, _, release, err := d.acquire()
	if err != nil {
		return err
	}
	defer release()

	slashRel := path.Join(parts...)
	callBeforeStepHook("mkdir_all", slashRel)
	if err := mapWinErr(tree.MkdirAll(slashRel, d.opts.Protection)); err != nil {
		return err
	}
	if d.opts.Policy.RequireOwnedByCurrentUser || d.opts.Policy.RejectGroupWorldWritable {
		if err := verifyParentDirs(tree, d.path, parts, d.opts.Policy); err != nil {
			return err
		}
		f, err := tree.OpenDir(slashRel)
		if err != nil {
			return mapWinErr(err)
		}
		info, iErr := fileInfoByHandle(f)
		if iErr == nil {
			iErr = checkWinPolicy(f, info, d.opts.Policy, true, joinDisplayPath(d.path, parts...))
		}
		_ = f.Close()
		if iErr != nil {
			return iErr
		}
	}
	return nil
}

func checkExistingWinWriteTarget(tree *privatefs.Tree, slashRel, target string, policy TrustPolicy) error {
	metaF, err := tree.OpenNoFollow(slashRel)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return mapWinErr(err)
	}
	defer func() { _ = metaF.Close() }()
	info, err := fileInfoByHandle(metaF)
	if err != nil {
		return err
	}
	return checkWinPolicy(metaF, info, policy, false, target)
}

// WriteFileAtomic writes data to rel below d via a privatefs temp file in the
// parent directory and handle-based rename. Existing reparse points, hard
// links, directories, or policy-violating targets are refused.
func (d *Dir) WriteFileAtomic(rel string, data []byte, _ fs.FileMode) error {
	parts, err := splitRel(rel, false)
	if err != nil {
		return err
	}
	tree, _, release, err := d.acquire()
	if err != nil {
		return err
	}
	defer release()

	if err := verifyParentDirs(tree, d.path, parts, d.opts.Policy); err != nil {
		return err
	}
	slashRel := path.Join(parts...)
	target := joinDisplayPath(d.path, parts...)
	callBeforeStepHook("write_atomic", slashRel)
	if err := checkExistingWinWriteTarget(tree, slashRel, target, d.opts.Policy); err != nil {
		return err
	}

	parentRel := ""
	if len(parts) > 1 {
		parentRel = path.Join(parts[:len(parts)-1]...)
	}
	tmpFile, tmpRel, err := tree.CreateTemp(parentRel, ".scionfs-tmp-*", d.opts.Protection)
	if err != nil {
		return mapWinErr(err)
	}
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = tree.Remove(tmpRel)
		}
	}()

	if _, err := tmpFile.Write(data); err != nil {
		_ = tmpFile.Close()
		return err
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return err
	}

	callBeforeStepHook("write_atomic_rename", slashRel)
	if err := checkExistingWinWriteTarget(tree, slashRel, target, d.opts.Policy); err != nil {
		_ = tmpFile.Close()
		return err
	}

	if d.opts.Protection == privatefs.Private {
		renameErr := tree.RenameOpen(tmpFile, slashRel)
		closeErr := tmpFile.Close()
		if renameErr != nil {
			return mapWinErr(renameErr)
		}
		cleanupTmp = false
		return closeErr
	}

	if err := tmpFile.Close(); err != nil {
		return err
	}
	if err := tree.Rename(tmpRel, slashRel); err != nil {
		return mapWinErr(err)
	}
	cleanupTmp = false
	return nil
}

// WriteFileNoReplace is unsupported on Windows.
func (d *Dir) WriteFileNoReplace(_ string, _ []byte, _ fs.FileMode) error {
	return fmt.Errorf("scionfs WriteFileNoReplace: %w on this platform", errors.ErrUnsupported)
}

// SetDirMode is unsupported on Windows.
func (d *Dir) SetDirMode(_ uint32) error {
	return fmt.Errorf("scionfs SetDirMode: %w on this platform", errors.ErrUnsupported)
}

// RemoveRegularFile is unsupported on Windows.
func (d *Dir) RemoveRegularFile(_ string) error {
	return fmt.Errorf("scionfs RemoveRegularFile: %w on this platform", errors.ErrUnsupported)
}

// CreateExclusive creates rel below d exclusively without following reparse
// points.
func (d *Dir) CreateExclusive(rel string, data []byte, _ fs.FileMode) error {
	parts, err := splitRel(rel, false)
	if err != nil {
		return err
	}
	tree, _, release, err := d.acquire()
	if err != nil {
		return err
	}
	defer release()

	if err := verifyParentDirs(tree, d.path, parts, d.opts.Policy); err != nil {
		return err
	}
	slashRel := path.Join(parts...)
	callBeforeStepHook("create_exclusive", slashRel)
	f, err := tree.Create(slashRel, true, d.opts.Protection)
	if err != nil {
		return mapWinErr(err)
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = tree.Remove(slashRel)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = tree.Remove(slashRel)
		return err
	}
	return f.Close()
}

// Remove removes a single file, symlink/junction, or empty directory below d
// without following reparse points. Refuses rel == "." with ErrEscape.
func (d *Dir) Remove(rel string) error {
	parts, err := splitRel(rel, false)
	if err != nil {
		return err
	}
	tree, root, release, err := d.acquire()
	if err != nil {
		return err
	}
	defer release()

	if err := verifyParentDirs(tree, d.path, parts, d.opts.Policy); err != nil {
		return err
	}
	slashRel := path.Join(parts...)
	callBeforeStepHook("remove", slashRel)
	if d.opts.Policy.RequireOwnedByCurrentUser || d.opts.Policy.RejectGroupWorldWritable {
		target := joinDisplayPath(d.path, parts...)
		metaF, mErr := tree.OpenNoFollow(slashRel)
		if mErr == nil {
			iErr := checkWinDeletePolicy(metaF, d.opts.Policy, target)
			_ = metaF.Close()
			if iErr != nil {
				return iErr
			}
		} else if !errors.Is(mErr, privatefs.ErrReparsePoint) {
			return mapWinErr(mErr)
		}
	}
	return root.Remove(slashRel)
}

// RemoveAll removes rel and any children below d without descending into
// symlinks or junctions. Refuses rel == "." with ErrEscape.
func (d *Dir) RemoveAll(rel string) error {
	parts, err := splitRel(rel, false)
	if err != nil {
		return err
	}
	tree, _, release, err := d.acquire()
	if err != nil {
		return err
	}
	if err := verifyParentDirs(tree, d.path, parts, d.opts.Policy); err != nil {
		release()
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	release()

	slashRel := path.Join(parts...)
	callBeforeStepHook("remove_all", slashRel)
	return d.removeAllWin(slashRel, 0)
}

func (d *Dir) removeAllWin(slashRel string, depth int) error {
	if depth > defaultMaxRemoveDepth {
		return fmt.Errorf("%w: remove depth exceeds %d at %s", ErrEscape, defaultMaxRemoveDepth, slashRel)
	}
	info, err := d.Lstat(slashRel)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	// Never descend into symlinks, junctions, or non-directories: remove the
	// entry itself.
	if info.Mode()&fs.ModeSymlink != 0 || info.Mode()&fs.ModeIrregular != 0 || !info.IsDir() {
		err := d.Remove(slashRel)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}

	sub, err := d.OpenDir(slashRel)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if errors.Is(err, ErrSymlink) {
			// Swapped for a symlink/junction: remove the link itself.
			if rErr := d.Remove(slashRel); rErr != nil && !errors.Is(rErr, fs.ErrNotExist) {
				return rErr
			}
			return nil
		}
		return err
	}
	entries, readErr := sub.ReadDir(".")
	if readErr != nil {
		_ = sub.Close()
		return readErr
	}
	for _, entry := range entries {
		if err := sub.removeAllWin(entry.Name(), depth+1); err != nil {
			_ = sub.Close()
			return err
		}
	}
	_ = sub.Close()

	if err := d.Remove(slashRel); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// SameFile reports whether fi1 and fi2 describe the same underlying file or
// directory.
func SameFile(fi1, fi2 fs.FileInfo) bool {
	if fi1 == nil || fi2 == nil {
		return false
	}
	return os.SameFile(fi1, fi2)
}
