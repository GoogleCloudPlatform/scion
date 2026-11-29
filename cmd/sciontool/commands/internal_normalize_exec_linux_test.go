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
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

func TestRawSetRLimitASAndExecve_FailsClosedOnInvalidLimit(t *testing.T) {
	argv0, err := syscall.BytePtrFromString("/bin/true")
	if err != nil {
		t.Fatalf("BytePtrFromString: %v", err)
	}
	argv, err := syscall.SlicePtrFromStrings([]string{"/bin/true"})
	if err != nil {
		t.Fatalf("SlicePtrFromStrings argv: %v", err)
	}
	envv, err := syscall.SlicePtrFromStrings([]string{})
	if err != nil {
		t.Fatalf("SlicePtrFromStrings envv: %v", err)
	}

	// Cur > Max is rejected by prlimit64 with EINVAL without changing process
	// limits; rawSetRLimitASAndExecve must return the error and never exec.
	invalid := unix.Rlimit{Cur: 2, Max: 1}
	err = rawSetRLimitASAndExecve(&invalid, argv0, argv, envv)
	if !errors.Is(err, unix.EINVAL) {
		t.Fatalf("rawSetRLimitASAndExecve err = %v, want EINVAL", err)
	}
}
