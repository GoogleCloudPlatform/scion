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

//go:build linux

package pinnedfd

import (
	"errors"
	"fmt"
	"os"
	"syscall"

	"github.com/GoogleCloudPlatform/scion/pkg/util/privatefs"
	"golang.org/x/sys/unix"
)

// reopenProcFDFn opens /proc/self/fd/<fd> (test seam for /proc ENOENT fallback).
var reopenProcFDFn = func(path string, flags int) (int, error) {
	return unix.Open(path, flags, 0)
}

// OpenRegularFD opens an existing regular file strictly under dirFD without
// ever calling open() on a non-regular inode (device node, FIFO, socket,
// directory, or symlink):
//  1. openat(dirFD, name, O_PATH|O_NOFOLLOW|O_CLOEXEC) pins the inode without
//     invoking any device driver's open().
//  2. fstat(pathFD) rejects symlinks (S_IFLNK -> privatefs.ErrReparsePoint)
//     and any non-regular file (S_IFMT != S_IFREG) before reopening.
//  3. Reopens the verified regular inode via /proc/self/fd/<pathFD> with
//     flags|O_NOCTTY|O_NONBLOCK|O_CLOEXEC (race-free against directory swaps),
//     falling back to openat(O_NOFOLLOW) with dev/ino verification when /proc
//     is not mounted.
func OpenRegularFD(dirFD int, name string, flags int, label string) (int, unix.Stat_t, error) {
	pathFD, err := unix.Openat(dirFD, name, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, syscall.ENOENT) {
			return -1, unix.Stat_t{}, os.ErrNotExist
		}
		if errors.Is(err, syscall.ELOOP) {
			return -1, unix.Stat_t{}, fmt.Errorf("refusing symlink %s: %w", label, privatefs.ErrReparsePoint)
		}
		return -1, unix.Stat_t{}, fmt.Errorf("openat %s: %w", label, err)
	}
	defer func() { _ = unix.Close(pathFD) }()

	var st unix.Stat_t
	if err := unix.Fstat(pathFD, &st); err != nil {
		return -1, unix.Stat_t{}, fmt.Errorf("fstat %s: %w", label, err)
	}
	switch st.Mode & unix.S_IFMT {
	case unix.S_IFLNK:
		return -1, unix.Stat_t{}, fmt.Errorf("refusing symlink %s: %w", label, privatefs.ErrReparsePoint)
	case unix.S_IFREG:
		// verified regular file; safe to reopen
	default:
		return -1, unix.Stat_t{}, fmt.Errorf("refusing %s: not a regular file", label)
	}

	reopenFlags := flags | unix.O_NOCTTY | unix.O_NONBLOCK | unix.O_CLOEXEC
	fd, err := reopenProcFDFn(fmt.Sprintf("/proc/self/fd/%d", pathFD), reopenFlags)
	if err != nil {
		if errors.Is(err, syscall.ENOENT) {
			// Fallback when /proc is not mounted: openat with O_NOFOLLOW and
			// verify dev/ino match the O_PATH stat.
			fd, err = unix.Openat(dirFD, name, reopenFlags|unix.O_NOFOLLOW, 0)
			if err != nil {
				if errors.Is(err, syscall.ENOENT) {
					return -1, unix.Stat_t{}, os.ErrNotExist
				}
				if errors.Is(err, syscall.ELOOP) {
					return -1, unix.Stat_t{}, fmt.Errorf("refusing symlink %s: %w", label, privatefs.ErrReparsePoint)
				}
				return -1, unix.Stat_t{}, fmt.Errorf("openat %s: %w", label, err)
			}
		} else {
			return -1, unix.Stat_t{}, fmt.Errorf("reopen %s: %w", label, err)
		}
	}

	var st2 unix.Stat_t
	if err := unix.Fstat(fd, &st2); err != nil {
		_ = unix.Close(fd)
		return -1, unix.Stat_t{}, fmt.Errorf("fstat %s: %w", label, err)
	}
	if st2.Mode&unix.S_IFMT != unix.S_IFREG || st2.Dev != st.Dev || st2.Ino != st.Ino {
		_ = unix.Close(fd)
		return -1, unix.Stat_t{}, fmt.Errorf("refusing %s: not a regular file", label)
	}
	return fd, st2, nil
}
