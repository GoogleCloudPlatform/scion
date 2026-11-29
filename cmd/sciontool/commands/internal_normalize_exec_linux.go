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
	"runtime"
	"unsafe"

	"golang.org/x/sys/unix"
)

// setNoNewPrivs sets PR_SET_NO_NEW_PRIVS=1 on Linux so the exec'd child cannot
// gain privileges via setuid/setgid binaries or file capabilities.
func setNoNewPrivs() error {
	return unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0)
}

// rawExecve invokes SYS_EXECVE using pre-allocated C-string pointers so no Go
// heap allocation occurs after RLIMIT_AS has been lowered.
func rawExecve(argv0 *byte, argv, envv []*byte) error {
	_, _, errno := unix.RawSyscall(
		unix.SYS_EXECVE,
		uintptr(unsafe.Pointer(argv0)),
		uintptr(unsafe.Pointer(&argv[0])),
		uintptr(unsafe.Pointer(&envv[0])),
	)
	runtime.KeepAlive(argv0)
	runtime.KeepAlive(argv)
	runtime.KeepAlive(envv)
	return errno
}

func execFallback(_, _ []string) error {
	return unix.ENOSYS
}
