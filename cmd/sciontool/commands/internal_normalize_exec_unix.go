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
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

const (
	normalizeExecNoFileLimit uint64 = 256
	normalizeExecFSizeLimit  uint64 = 0
	normalizeExecCoreLimit   uint64 = 0
)

func setRlimitClamped(resource int, soft, hard uint64) error {
	var cur unix.Rlimit
	if err := unix.Getrlimit(resource, &cur); err != nil {
		return err
	}
	if cur.Max != unix.RLIM_INFINITY && hard > cur.Max {
		hard = cur.Max
	}
	if soft > hard {
		soft = hard
	}
	return unix.Setrlimit(resource, &unix.Rlimit{Cur: soft, Max: hard})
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
	if err := setRlimitClamped(unix.RLIMIT_AS, asBytes, asBytes); err != nil {
		return fmt.Errorf("normalize-exec: set RLIMIT_AS: %w", err)
	}

	if runtime.GOOS == "linux" {
		return rawExecve(argv0, argv, envv)
	}
	return execFallback(args, env)
}
