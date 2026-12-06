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

// Package scionfs provides an anchored, confined, symlink-safe file layer for
// .scion directories and their subdirectories across Unix and Windows.
//
// Every operation resolves relative paths from an open directory anchor
// without following symbolic links or Windows reparse points, and enforces
// file type, link count, size, and ownership/permission policies before
// reading, writing, or deleting.
package scionfs

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"sync/atomic"

	"github.com/GoogleCloudPlatform/scion/pkg/util/privatefs"
)

const (
	// DefaultMaxReadBytes is the default upper bound for ReadFile and OpenRead
	// size validation (4 MiB).
	DefaultMaxReadBytes int64 = 4 << 20

	// DefaultMaxWalkDepth bounds directory recursion in WalkDir when
	// WalkOptions.MaxDepth is zero or negative.
	DefaultMaxWalkDepth = 64

	// defaultMaxRemoveDepth bounds directory recursion in RemoveAll.
	defaultMaxRemoveDepth = 64
)

// Options configures an anchored Dir handle.
type Options struct {
	Policy       TrustPolicy
	MaxReadBytes int64                // default: DefaultMaxReadBytes (4 MiB)
	Protection   privatefs.Protection // Inherit (default) or Private
	ExplicitMode bool                 // Unix: apply exact perm in WriteFileAtomic instead of respecting process umask
}

// TrustPolicy defines the file-type, link-count, and ownership/permission
// checks enforced by a Dir handle.
type TrustPolicy struct {
	RequireOwnedByCurrentUser bool     // Unix: uid == geteuid(); Windows: owner/SYSTEM/Admins DACL
	AllowedUIDs               []uint32 // Unix only: additional permitted owner UIDs
	RejectGroupWorldWritable  bool     // Unix: mode&0o022 == 0; Windows: no foreign write ACE
	RequireSingleLink         bool     // Refuse regular files with Nlink != 1
}

// Presets for common .scion trust boundaries.
var (
	PolicyProjectReadOnly = TrustPolicy{
		RequireSingleLink: true,
	}
	PolicyPrivateState = TrustPolicy{
		RequireOwnedByCurrentUser: true,
		RejectGroupWorldWritable:  true,
		RequireSingleLink:         true,
	}
	PolicyBrokerDelete = TrustPolicy{
		RequireOwnedByCurrentUser: true,
		RequireSingleLink:         true,
	}
)

// WalkOptions configures Dir.WalkDir.
type WalkOptions struct {
	// MaxDepth bounds recursion depth below the starting directory.
	// Zero or negative values use DefaultMaxWalkDepth.
	MaxDepth int
	// RefuseSymlinks causes WalkDir to return ErrSymlink when encountering a
	// symbolic link instead of passing the link's DirEntry to WalkFunc.
	// WalkDir never follows or descends into symbolic links regardless of this
	// setting.
	RefuseSymlinks bool
}

// WalkFunc is the callback invoked by Dir.WalkDir for each visited entry.
// Returning fs.SkipDir skips the current directory; returning fs.SkipAll stops
// the walk without error.
type WalkFunc func(rel string, d fs.DirEntry, err error) error

// Typed sentinel errors returned (wrapped) on security or policy refusals.
var (
	ErrSymlink      = errors.New("scionfs: symbolic link or reparse point refused")
	ErrEscape       = errors.New("scionfs: path escapes confined root")
	ErrNotRegular   = errors.New("scionfs: regular file required")
	ErrNotDirectory = errors.New("scionfs: directory required")
	ErrHardLinked   = errors.New("scionfs: hard-linked file refused")
	ErrOwnership    = errors.New("scionfs: ownership or permission check failed")
	// ErrModeTooOpen reports a directory or file whose mode is group- or
	// world-writable (mode&0o022 != 0) under a policy with
	// RejectGroupWorldWritable set. It wraps ErrOwnership so existing
	// errors.Is(err, ErrOwnership) checks continue to match.
	ErrModeTooOpen = fmt.Errorf("%w: mode too open", ErrOwnership)
	ErrTooLarge    = errors.New("scionfs: file exceeds size limit")
)

var beforeStepHook atomic.Pointer[func(op, rel string)]

// SetBeforeStepHookForTest installs fn to run immediately before filesystem
// resolution steps (for deterministic TOCTOU/path-swap testing) and returns a
// restore function. For tests only.
func SetBeforeStepHookForTest(fn func(op, rel string)) func() {
	var prev *func(op, rel string)
	if fn == nil {
		prev = beforeStepHook.Swap(nil)
	} else {
		f := fn
		prev = beforeStepHook.Swap(&f)
	}
	return func() {
		beforeStepHook.Store(prev)
	}
}

func callBeforeStepHook(op, rel string) {
	if fn := beforeStepHook.Load(); fn != nil {
		(*fn)(op, rel)
	}
}

func normalizeOptions(opts Options) Options {
	if opts.MaxReadBytes <= 0 {
		opts.MaxReadBytes = DefaultMaxReadBytes
	}
	return opts
}

func readBounded(r io.Reader, maxBytes int64, rel string) ([]byte, error) {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxReadBytes
	}
	data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("%w: %s exceeds %d bytes", ErrTooLarge, rel, maxBytes)
	}
	return data, nil
}

// IsSymlinkOrReparse reports whether mode indicates a symbolic link (on Unix
// and Windows) or a Windows reparse point / directory junction (which Go
// reports with fs.ModeIrregular on Windows).
func IsSymlinkOrReparse(mode fs.FileMode) bool {
	return isSymlinkOrReparse(mode)
}

// Exists reports whether rel exists below d without following symlinks.
// It returns (false, nil) only when the target does not exist (fs.ErrNotExist);
// any traversal refusal or I/O error fails closed by returning (false, err).
func (d *Dir) Exists(rel string) (bool, error) {
	_, err := d.Lstat(rel)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return false, err
}

// WalkDir walks the directory tree rooted at rel below d without ever
// following or descending into symbolic links or reparse points.
func (d *Dir) WalkDir(rel string, opts WalkOptions, fn WalkFunc) error {
	maxDepth := opts.MaxDepth
	if maxDepth <= 0 {
		maxDepth = DefaultMaxWalkDepth
	}
	if rel == "" {
		rel = "."
	}
	startInfo, err := d.Lstat(rel)
	if err != nil {
		if err := fn(rel, nil, err); err != nil && !errors.Is(err, fs.SkipAll) {
			return err
		}
		return nil
	}
	if isSymlinkOrReparse(startInfo.Mode()) {
		if opts.RefuseSymlinks {
			return fmt.Errorf("%w: %s", ErrSymlink, rel)
		}
		if err := fn(rel, fs.FileInfoToDirEntry(startInfo), nil); err != nil && !errors.Is(err, fs.SkipAll) && !errors.Is(err, fs.SkipDir) {
			return err
		}
		return nil
	}
	rootEntry := fs.FileInfoToDirEntry(startInfo)
	if err := fn(rel, rootEntry, nil); err != nil {
		if errors.Is(err, fs.SkipDir) || errors.Is(err, fs.SkipAll) {
			return nil
		}
		return err
	}
	if !startInfo.IsDir() {
		return nil
	}

	sub, err := d.OpenDir(rel)
	if err != nil {
		return err
	}
	defer func() { _ = sub.Close() }()

	err = walkDirRecursive(sub, rel, 0, maxDepth, opts, fn)
	if errors.Is(err, fs.SkipAll) {
		return nil
	}
	return err
}

func walkDirRecursive(cur *Dir, prefix string, depth, maxDepth int, opts WalkOptions, fn WalkFunc) error {
	if depth >= maxDepth {
		return fmt.Errorf("%w: directory depth exceeds %d at %s", ErrEscape, maxDepth, prefix)
	}
	entries, err := cur.ReadDir(".")
	if err != nil {
		return fn(prefix, nil, err)
	}
	for _, entry := range entries {
		name := entry.Name()
		childRel := name
		if prefix != "" && prefix != "." {
			childRel = path.Join(prefix, name)
		}

		// Never follow symlinks or irregular reparse points.
		if isSymlinkOrReparse(entry.Type()) {
			if opts.RefuseSymlinks {
				return fmt.Errorf("%w: %s", ErrSymlink, childRel)
			}
			if err := fn(childRel, entry, nil); err != nil {
				if errors.Is(err, fs.SkipDir) {
					continue
				}
				return err
			}
			continue
		}

		if err := fn(childRel, entry, nil); err != nil {
			if errors.Is(err, fs.SkipDir) {
				if entry.IsDir() {
					continue
				}
				return nil
			}
			return err
		}

		if !entry.IsDir() {
			continue
		}

		childDir, err := cur.OpenDir(name)
		if err != nil {
			if errors.Is(err, ErrSymlink) {
				// Entry was swapped for a symlink between ReadDir and OpenDir:
				// fail closed rather than invoking fn or descending.
				return err
			}
			if fnErr := fn(childRel, entry, err); fnErr != nil {
				if errors.Is(fnErr, fs.SkipDir) {
					continue
				}
				return fnErr
			}
			continue
		}
		walkErr := walkDirRecursive(childDir, childRel, depth+1, maxDepth, opts, fn)
		_ = childDir.Close()
		if walkErr != nil {
			if errors.Is(walkErr, fs.SkipDir) {
				continue
			}
			return walkErr
		}
	}
	return nil
}
