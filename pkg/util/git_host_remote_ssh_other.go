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

//go:build !unix

package util

import (
	"errors"
	"fmt"
	"time"
)

// DefaultStaleHostGitSSHDirAge is the minimum age a scion-ssh-* directory must
// reach before SweepStaleHostGitSSHDirs removes it.
const DefaultStaleHostGitSSHDirAge = 5 * time.Minute

// ErrNoHostTmpfs is returned when no memory-backed host tmpfs directory is
// available for staging container SSH key material.
var ErrNoHostTmpfs = errors.New("no memory-backed host tmpfs directory is available")

// WriteHostTmpfsGitSSHDir is unsupported on non-Unix platforms.
func WriteHostTmpfsGitSSHDir(_, _, _ string) (string, error) {
	return "", fmt.Errorf("host tmpfs ssh staging: %w on this platform", ErrNoHostTmpfs)
}

// RemoveHostTmpfsGitSSHDir is a no-op on non-Unix platforms.
func RemoveHostTmpfsGitSSHDir(_ string) {}

func writeHostGitSSHFiles(_ *SSHIdentity) (idPath, khPath string, cleanup func(), err error) {
	return "", "", noopSSHCleanup, fmt.Errorf("host-side ssh git transport: %w on this platform", errors.ErrUnsupported)
}

// SweepStaleHostGitSSHDirs is a no-op on non-Unix platforms, where host-side
// SSH git transport is unsupported and no temp key directories are created.
func SweepStaleHostGitSSHDirs(_ time.Duration) (removed, failed int) {
	return 0, 0
}
