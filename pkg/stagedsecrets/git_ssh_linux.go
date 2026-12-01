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

package stagedsecrets

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// checkRootIsTmpfs verifies via statfs(2) that root resides on a memory-backed
// tmpfs or ramfs filesystem before any SSH private key material is written.
func checkRootIsTmpfs(root string) error {
	var st unix.Statfs_t
	if err := unix.Statfs(root, &st); err != nil {
		return fmt.Errorf("%w: statfs %s: %v", ErrNonTmpfsGitSSHRoot, root, err)
	}
	if st.Type != unix.TMPFS_MAGIC && st.Type != unix.RAMFS_MAGIC {
		return fmt.Errorf("%w: %s", ErrNonTmpfsGitSSHRoot, root)
	}
	return nil
}
