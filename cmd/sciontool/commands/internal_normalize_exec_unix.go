//go:build linux || darwin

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
	"os"
	"runtime"
	"runtime/debug"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

const (
	normalizeExecNoFileLimit uint64 = 256
	normalizeExecFSizeLimit  uint64 = 0
	normalizeExecCoreLimit   uint64 = 0
)

func clampRlimit(resource int, soft, hard uint64) (unix.Rlimit, error) {
	var cur unix.Rlimit
	if err := unix.Getrlimit(resource, &cur); err != nil {
		return unix.Rlimit{}, err
	}
	if cur.Max != unix.RLIM_INFINITY && hard > cur.Max {
		hard = cur.Max
	}
	if soft > hard {
		soft = hard
	}
	return unix.Rlimit{Cur: soft, Max: hard}, nil
}

func setRlimitClamped(resource int, soft, hard uint64) error {
	lim, err := clampRlimit(resource, soft, hard)
	if err != nil {
		return err
	}
	return unix.Setrlimit(resource, &lim)
}

func execWithNormalizeLimits(args []string, asMiB, cpuSeconds, fsizeMiB int) error {
	if len(args) == 0 || !strings.HasPrefix(args[0], "/") {
		return fmt.Errorf("normalize-exec: command must be an absolute path")
	}

	// Pre-build the environment and C-string argv/envp pointer arrays BEFORE
	// lowering RLIMIT_AS so nothing allocates on the Go heap after RLIMIT_AS
	// drops (avoiding Go runtime OOM crashes inside syscall.Exec).
	env := os.Environ()
	argv0, err := syscall.BytePtrFromString(args[0])
	if err != nil {
		return fmt.Errorf("normalize-exec: argv0: %w", err)
	}
	argv, err := syscall.SlicePtrFromStrings(args)
	if err != nil {
		return fmt.Errorf("normalize-exec: argv: %w", err)
	}
	envv, err := syscall.SlicePtrFromStrings(env)
	if err != nil {
		return fmt.Errorf("normalize-exec: envv: %w", err)
	}

	if err := setNoNewPrivs(); err != nil {
		return fmt.Errorf("normalize-exec: set PR_SET_NO_NEW_PRIVS: %w", err)
	}
	if err := setRlimitClamped(unix.RLIMIT_NOFILE, normalizeExecNoFileLimit, normalizeExecNoFileLimit); err != nil {
		return fmt.Errorf("normalize-exec: set RLIMIT_NOFILE: %w", err)
	}
	fsizeBytes := normalizeExecFSizeLimit
	if fsizeMiB > 0 {
		fsizeBytes = uint64(fsizeMiB) * 1024 * 1024
	}
	if err := setRlimitClamped(unix.RLIMIT_FSIZE, fsizeBytes, fsizeBytes); err != nil {
		return fmt.Errorf("normalize-exec: set RLIMIT_FSIZE: %w", err)
	}
	if err := setRlimitClamped(unix.RLIMIT_CORE, normalizeExecCoreLimit, normalizeExecCoreLimit); err != nil {
		return fmt.Errorf("normalize-exec: set RLIMIT_CORE: %w", err)
	}
	// Set soft = cpuSeconds and hard = cpuSeconds+1 so the kernel delivers
	// SIGXCPU at the soft limit (terminating default-disposition processes
	// cleanly with SIGXCPU) and SIGKILL 1s later if SIGXCPU is caught/ignored.
	cpuSoft := uint64(cpuSeconds)
	cpuHard := cpuSoft + 1
	if err := setRlimitClamped(unix.RLIMIT_CPU, cpuSoft, cpuHard); err != nil {
		return fmt.Errorf("normalize-exec: set RLIMIT_CPU: %w", err)
	}

	asBytes := uint64(asMiB) * 1024 * 1024
	asLim, err := clampRlimit(unix.RLIMIT_AS, asBytes, asBytes)
	if err != nil {
		return fmt.Errorf("normalize-exec: get RLIMIT_AS: %w", err)
	}

	// Quiesce the Go runtime before lowering RLIMIT_AS so no background GC
	// worker or sibling P/M can call mmap after the virtual address space
	// ceiling drops. debug.SetGCPercent(-1) prevents new GC cycles,
	// runtime.GOMAXPROCS(1) stops the world and parks all other goroutines onto
	// a single P, and runtime.LockOSThread pins this goroutine to the current
	// OS thread. On Linux, rawSetRLimitASAndExecve then lowers RLIMIT_AS and
	// invokes execve back-to-back via RawSyscall so entersyscall/exitsyscall
	// never run in between.
	debug.SetGCPercent(-1)
	runtime.GOMAXPROCS(1)
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	if runtime.GOOS == "linux" {
		return rawSetRLimitASAndExecve(&asLim, argv0, argv, envv)
	}
	if err := unix.Setrlimit(unix.RLIMIT_AS, &asLim); err != nil {
		return fmt.Errorf("normalize-exec: set RLIMIT_AS: %w", err)
	}
	return execFallback(args, env)
}
