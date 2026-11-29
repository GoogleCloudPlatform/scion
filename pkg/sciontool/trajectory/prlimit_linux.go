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

package trajectory

import (
	"golang.org/x/sys/unix"
)

// applyChildFsizeLimit sets RLIMIT_FSIZE to maxBytes+1 on pid so a valid output
// of exactly maxBytes succeeds while any oversized write is stopped by the
// kernel at maxBytes+1 bytes (guaranteeing the post-check fi.Size() > maxBytes
// also catches wrappers that ignore EFBIG/SIGXFSZ and exit 0).
func applyChildFsizeLimit(pid int, maxBytes int64) {
	if pid <= 0 || maxBytes <= 0 {
		return
	}
	capBytes := uint64(maxBytes) + 1
	lim := &unix.Rlimit{
		Cur: capBytes,
		Max: capBytes,
	}
	_ = unix.Prlimit(pid, unix.RLIMIT_FSIZE, lim, nil)
}
