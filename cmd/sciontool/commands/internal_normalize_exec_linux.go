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

// rawSetRLimitASAndExecve sets PR_SET_NO_NEW_PRIVS=1 via SYS_PRCTL, applies
// RLIMIT_AS via SYS_PRLIMIT64, and immediately invokes SYS_EXECVE using raw
// syscalls and pre-allocated C-string pointers. Because PR_SET_NO_NEW_PRIVS is
// a per-thread attribute on Linux, invoking SYS_PRCTL inside the same
// //go:nosplit raw-syscall sequence (with the caller already holding
// runtime.LockOSThread) ensures PR_SET_NO_NEW_PRIVS and SYS_EXECVE execute on
// the same OS thread without any scheduler preemption or entersyscall/exitsyscall
// transition in between.
//
// Fails closed: if SYS_PRCTL returns a non-zero errno, neither SYS_PRLIMIT64
// nor SYS_EXECVE is invoked; if SYS_PRLIMIT64 returns a non-zero errno,
// SYS_EXECVE is not invoked.
func rawSetRLimitASAndExecve(lim *unix.Rlimit, argv0 *byte, argv, envv []*byte) error {
	return rawSetNoNewPrivsRLimitASAndExecve(1, lim, argv0, argv, envv)
}

func rawSetNoNewPrivsRLimitASAndExecve(noNewPrivsVal uintptr, lim *unix.Rlimit, argv0 *byte, argv, envv []*byte) error {
	prctlErr, prlimitErr, execErr := rawPrlimitASAndExecve(noNewPrivsVal, lim, argv0, argv, envv)
	if prctlErr != 0 {
		return fmt.Errorf("normalize-exec: set PR_SET_NO_NEW_PRIVS: %w", prctlErr)
	}
	if prlimitErr != 0 {
		return fmt.Errorf("normalize-exec: set RLIMIT_AS: %w", prlimitErr)
	}
	return execErr
}

//go:nosplit
func rawPrlimitASAndExecve(noNewPrivsVal uintptr, lim *unix.Rlimit, argv0 *byte, argv, envv []*byte) (prctlErrno, prlimitErrno, execErrno unix.Errno) {
	_, _, errno := unix.RawSyscall6(
		unix.SYS_PRCTL,
		unix.PR_SET_NO_NEW_PRIVS,
		noNewPrivsVal,
		0,
		0,
		0,
		0,
	)
	if errno != 0 {
		runtime.KeepAlive(lim)
		runtime.KeepAlive(argv0)
		runtime.KeepAlive(argv)
		runtime.KeepAlive(envv)
		return errno, 0, 0
	}
	_, _, errno = unix.RawSyscall6(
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
		runtime.KeepAlive(argv0)
		runtime.KeepAlive(argv)
		runtime.KeepAlive(envv)
		return 0, errno, 0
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
	return 0, 0, errno
}

func execFallback(_, _ []string) error {
	return unix.ENOSYS
}
