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
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

const (
	rawRLimitASHelperEnv  = "SCION_TEST_RAW_RLIMIT_AS_HELPER"
	rawPrctlFailHelperEnv = "SCION_TEST_RAW_PRCTL_FAIL_HELPER"
)

func TestRawSetRLimitASAndExecve_FailsClosedOnInvalidLimit(t *testing.T) {
	if os.Getenv(rawRLimitASHelperEnv) == "1" {
		argv0, err := syscall.BytePtrFromString("/bin/sh")
		if err != nil {
			fmt.Fprintf(os.Stderr, "BytePtrFromString: %v\n", err)
			os.Exit(98)
		}
		argv, err := syscall.SlicePtrFromStrings([]string{"/bin/sh", "-c", "echo EXECED_SENTINEL; exit 97"})
		if err != nil {
			fmt.Fprintf(os.Stderr, "SlicePtrFromStrings argv: %v\n", err)
			os.Exit(98)
		}
		envv, err := syscall.SlicePtrFromStrings([]string{})
		if err != nil {
			fmt.Fprintf(os.Stderr, "SlicePtrFromStrings envv: %v\n", err)
			os.Exit(98)
		}

		// Cur > Max is rejected by prlimit64 with EINVAL without changing
		// process limits; rawSetRLimitASAndExecve must return EINVAL and never
		// exec the sentinel target.
		invalid := unix.Rlimit{Cur: 2, Max: 1}
		err = rawSetRLimitASAndExecve(&invalid, argv0, argv, envv)
		if !errors.Is(err, unix.EINVAL) {
			fmt.Fprintf(os.Stderr, "rawSetRLimitASAndExecve err = %v, want EINVAL\n", err)
			os.Exit(98)
		}
		fmt.Println("FAIL_CLOSED_EINVAL")
		os.Exit(42)
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	cmd := exec.Command(exe, "-test.run=^TestRawSetRLimitASAndExecve_FailsClosedOnInvalidLimit$")
	cmd.Env = append(os.Environ(), rawRLimitASHelperEnv+"=1")
	out, err := cmd.CombinedOutput()
	outStr := string(out)

	if strings.Contains(outStr, "EXECED_SENTINEL") {
		t.Fatalf("fail-closed guard broken: execve ran sentinel despite invalid RLIMIT_AS (output=%q, err=%v)", outStr, err)
	}

	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("helper process did not exit with expected sentinel status 42: err=%v output=%q", err, outStr)
	}
	if exitErr.ExitCode() != 42 {
		t.Fatalf("helper exit code = %d, want 42 (output=%q)", exitErr.ExitCode(), outStr)
	}
	if !strings.Contains(outStr, "FAIL_CLOSED_EINVAL") {
		t.Fatalf("helper output missing FAIL_CLOSED_EINVAL marker: %q", outStr)
	}
}

func TestRawSetNoNewPrivsRLimitASAndExecve_FailsClosedOnPrctlError(t *testing.T) {
	if os.Getenv(rawPrctlFailHelperEnv) == "1" {
		argv0, err := syscall.BytePtrFromString("/bin/sh")
		if err != nil {
			fmt.Fprintf(os.Stderr, "BytePtrFromString: %v\n", err)
			os.Exit(98)
		}
		argv, err := syscall.SlicePtrFromStrings([]string{"/bin/sh", "-c", "echo EXECED_SENTINEL; exit 97"})
		if err != nil {
			fmt.Fprintf(os.Stderr, "SlicePtrFromStrings argv: %v\n", err)
			os.Exit(98)
		}
		envv, err := syscall.SlicePtrFromStrings([]string{})
		if err != nil {
			fmt.Fprintf(os.Stderr, "SlicePtrFromStrings envv: %v\n", err)
			os.Exit(98)
		}
		var curLim unix.Rlimit
		if err := unix.Getrlimit(unix.RLIMIT_AS, &curLim); err != nil {
			fmt.Fprintf(os.Stderr, "Getrlimit: %v\n", err)
			os.Exit(98)
		}

		// Linux rejects PR_SET_NO_NEW_PRIVS with arg2 != 1 with EINVAL;
		// rawSetNoNewPrivsRLimitASAndExecve must return EINVAL and never
		// invoke SYS_PRLIMIT64 or SYS_EXECVE.
		err = rawSetNoNewPrivsRLimitASAndExecve(2, &curLim, argv0, argv, envv)
		if !errors.Is(err, unix.EINVAL) || !strings.Contains(err.Error(), "PR_SET_NO_NEW_PRIVS") {
			fmt.Fprintf(os.Stderr, "rawSetNoNewPrivsRLimitASAndExecve err = %v, want PR_SET_NO_NEW_PRIVS EINVAL\n", err)
			os.Exit(98)
		}
		fmt.Println("FAIL_CLOSED_PRCTL_EINVAL")
		os.Exit(42)
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	cmd := exec.Command(exe, "-test.run=^TestRawSetNoNewPrivsRLimitASAndExecve_FailsClosedOnPrctlError$")
	cmd.Env = append(os.Environ(), rawPrctlFailHelperEnv+"=1")
	out, err := cmd.CombinedOutput()
	outStr := string(out)

	if strings.Contains(outStr, "EXECED_SENTINEL") {
		t.Fatalf("fail-closed guard broken: execve ran sentinel despite PR_SET_NO_NEW_PRIVS failure (output=%q, err=%v)", outStr, err)
	}

	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("helper process did not exit with expected sentinel status 42: err=%v output=%q", err, outStr)
	}
	if exitErr.ExitCode() != 42 {
		t.Fatalf("helper exit code = %d, want 42 (output=%q)", exitErr.ExitCode(), outStr)
	}
	if !strings.Contains(outStr, "FAIL_CLOSED_PRCTL_EINVAL") {
		t.Fatalf("helper output missing FAIL_CLOSED_PRCTL_EINVAL marker: %q", outStr)
	}
}
