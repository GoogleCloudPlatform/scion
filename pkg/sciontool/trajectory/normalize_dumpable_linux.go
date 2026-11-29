//go:build linux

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

package trajectory

import (
	"fmt"
	"syscall"

	"golang.org/x/sys/unix"
)

// setParentNonDumpable sets PR_SET_DUMPABLE=0 on the current (parent) process
// so a same-UID child cannot read /proc/$PPID/{environ,fd,mem} or ptrace the
// parent. This setting is process-wide.
func setParentNonDumpable() error {
	if err := unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0); err != nil {
		return fmt.Errorf("trajectory normalize executor: prctl(PR_SET_DUMPABLE, 0): %w", err)
	}
	return nil
}

// setChildPdeathsig configures the child to receive SIGKILL if the parent
// process dies unexpectedly (e.g. OOM or job cancellation). Go applies
// Pdeathsig after the credential change, so it survives UID drops.
func setChildPdeathsig(attr *syscall.SysProcAttr) {
	attr.Pdeathsig = syscall.SIGKILL
}
