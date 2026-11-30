//go:build darwin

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

package commands

import (
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

func setNoNewPrivs() error {
	return nil
}

// rawSetRLimitASAndExecve is Linux-only; non-Linux Unix platforms (e.g. macOS)
// use unix.Setrlimit + execFallback because raw SYS_EXECVE is unsupported and
// RLIMIT_AS is not enforced against Go runtime arenas in the same way.
func rawSetRLimitASAndExecve(_ *unix.Rlimit, _ *byte, _, _ []*byte) error {
	// Unreachable on non-Linux: execWithNormalizeLimits calls execFallback.
	return unix.ENOSYS
}

func execFallback(args, env []string) error {
	if env == nil {
		env = os.Environ()
	}
	return syscall.Exec(args[0], args, env)
}
