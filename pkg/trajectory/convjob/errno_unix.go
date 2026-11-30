//go:build unix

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

package convjob

import (
	"errors"
	"math"
	"syscall"

	"golang.org/x/sys/unix"
)

func isFileSizeLimitErr(err error) bool {
	return errors.Is(err, syscall.EFBIG)
}

func isNoSpaceErr(err error) bool {
	return errors.Is(err, syscall.ENOSPC)
}

// statfsAvailBytes returns the number of free bytes available to an
// unprivileged user on the filesystem containing path, or 0 if unavailable.
func statfsAvailBytes(path string) int64 {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return 0
	}
	if st.Bsize <= 0 || st.Bavail == 0 {
		return 0
	}
	bsize := uint64(st.Bsize)
	bavail := uint64(st.Bavail)
	if bavail > uint64(math.MaxInt64)/bsize {
		return math.MaxInt64
	}
	return int64(bavail * bsize)
}

// statfsBlockSize returns the filesystem block size for path (defaulting to
// 4096 if statfs fails or reports a non-positive block size).
func statfsBlockSize(path string) int64 {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil || st.Bsize <= 0 {
		return 4096
	}
	return int64(st.Bsize)
}

// sameFilesystemDevice reports whether paths a and b reside on the same
// filesystem device (st_dev).
func sameFilesystemDevice(a, b string) (bool, error) {
	var stA, stB unix.Stat_t
	if err := unix.Stat(a, &stA); err != nil {
		return false, err
	}
	if err := unix.Stat(b, &stB); err != nil {
		return false, err
	}
	return stA.Dev == stB.Dev, nil
}
