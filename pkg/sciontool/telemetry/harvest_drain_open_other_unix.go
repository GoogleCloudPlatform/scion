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

//go:build unix && !linux

package telemetry

import (
	"errors"
	"fmt"
	"os"
	"syscall"

	"github.com/GoogleCloudPlatform/scion/pkg/util/privatefs"
	"golang.org/x/sys/unix"
)

// openPinnedRegularFD pre-checks name with fstatat(AT_SYMLINK_NOFOLLOW) to
// refuse symlinks and non-regular files (such as device nodes) before calling
// openat(O_NOFOLLOW|O_NOCTTY|O_NONBLOCK|O_CLOEXEC), then verifies the opened
// fd is still a regular file with the same dev/ino.
func openPinnedRegularFD(dirFD int, name string, flags int) (int, unix.Stat_t, error) {
	var pre unix.Stat_t
	if err := unix.Fstatat(dirFD, name, &pre, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if errors.Is(err, syscall.ENOENT) {
			return -1, unix.Stat_t{}, os.ErrNotExist
		}
		return -1, unix.Stat_t{}, fmt.Errorf("analytics outbox: fstatat: %w", err)
	}
	switch pre.Mode & unix.S_IFMT {
	case unix.S_IFLNK:
		return -1, unix.Stat_t{}, fmt.Errorf("analytics outbox: refusing symlink: %w", privatefs.ErrReparsePoint)
	case unix.S_IFREG:
	default:
		return -1, unix.Stat_t{}, errors.New("analytics outbox: refusing non-regular file")
	}

	fd, err := unix.Openat(dirFD, name, flags|unix.O_NOFOLLOW|unix.O_NOCTTY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, syscall.ENOENT) {
			return -1, unix.Stat_t{}, os.ErrNotExist
		}
		if errors.Is(err, syscall.ELOOP) {
			return -1, unix.Stat_t{}, fmt.Errorf("analytics outbox: refusing symlink: %w", privatefs.ErrReparsePoint)
		}
		return -1, unix.Stat_t{}, fmt.Errorf("analytics outbox: openat: %w", err)
	}

	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		_ = unix.Close(fd)
		return -1, unix.Stat_t{}, fmt.Errorf("analytics outbox: fstat: %w", err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Dev != pre.Dev || st.Ino != pre.Ino {
		_ = unix.Close(fd)
		return -1, unix.Stat_t{}, errors.New("analytics outbox: refusing non-regular file")
	}
	return fd, st, nil
}
