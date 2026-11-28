//go:build unix && !linux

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

import "syscall"

// setParentNonDumpable is a no-op on non-Linux Unix platforms where
// PR_SET_DUMPABLE and /proc/<pid>/{environ,fd} do not apply.
func setParentNonDumpable() error {
	return nil
}

// setChildPdeathsig is a no-op on non-Linux Unix platforms where
// SysProcAttr.Pdeathsig is unavailable.
func setChildPdeathsig(_ *syscall.SysProcAttr) {}
