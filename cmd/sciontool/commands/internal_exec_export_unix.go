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

package commands

import (
	"fmt"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// execExportWithFsizeLimit lowers RLIMIT_FSIZE to maxBytes+1 on the current
// process (requiring no CAP_SYS_RESOURCE and leaving no Start->prlimit window)
// and replaces the process image with exePath via syscall.Exec.
func execExportWithFsizeLimit(exePath string, argv []string, maxBytes int64) error {
	if maxBytes > 0 {
		capBytes := uint64(maxBytes) + 1
		lim := &unix.Rlimit{
			Cur: capBytes,
			Max: capBytes,
		}
		if err := unix.Setrlimit(unix.RLIMIT_FSIZE, lim); err != nil {
			return fmt.Errorf("set RLIMIT_FSIZE=%d: %w", capBytes, err)
		}
	}
	return syscall.Exec(exePath, argv, os.Environ())
}
