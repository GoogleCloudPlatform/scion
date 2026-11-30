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

package commands

import (
	"fmt"
	"runtime"
	"unsafe"

	"golang.org/x/sys/unix"
)

// setNoNewPrivs sets PR_SET_NO_NEW_PRIVS=1 on Linux so the exec'd child cannot
// gain privileges via setuid/setgid binaries or file capabilities.
func setNoNewPrivs() error {
	return unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0)
}

// rawSetRLimitASAndExecve applies RLIMIT_AS via SYS_PRLIMIT64 and immediately
// invokes SYS_EXECVE using raw syscalls and pre-allocated C-string pointers.
// Neither call enters Go's entersyscall/exitsyscall scheduler path or allocates
// on the Go heap, and rawPrlimitASAndExecve is //go:nosplit so async preemption
// cannot preempt this goroutine between lowering RLIMIT_AS and replacing the
// process image.
//
// Fails closed: if SYS_PRLIMIT64 returns a non-zero errno, SYS_EXECVE is not
// invoked.
func rawSetRLimitASAndExecve(lim *unix.Rlimit, argv0 *byte, argv, envv []*byte) error {
	prlimitErr, execErr := rawPrlimitASAndExecve(lim, argv0, argv, envv)
	if prlimitErr != 0 {
		return fmt.Errorf("normalize-exec: set RLIMIT_AS: %w", prlimitErr)
	}
	return execErr
}

//go:nosplit
func rawPrlimitASAndExecve(lim *unix.Rlimit, argv0 *byte, argv, envv []*byte) (prlimitErrno, execErrno unix.Errno) {
	_, _, errno := unix.RawSyscall6(
		unix.SYS_PRLIMIT64,
		0,
		unix.RLIMIT_AS,
		uintptr(unsafe.Pointer(lim)),
		0,
		0,
		0,
	)
	if errno != 0 {
		runtime.KeepAlive(lim)
		return errno, 0
	}
	_, _, errno = unix.RawSyscall(
		unix.SYS_EXECVE,
		uintptr(unsafe.Pointer(argv0)),
		uintptr(unsafe.Pointer(&argv[0])),
		uintptr(unsafe.Pointer(&envv[0])),
	)
	runtime.KeepAlive(lim)
	runtime.KeepAlive(argv0)
	runtime.KeepAlive(argv)
	runtime.KeepAlive(envv)
	return 0, errno
}

func execFallback(_, _ []string) error {
	return unix.ENOSYS
}
