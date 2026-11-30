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

package convjob

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// enableChildSubreaper marks the current process as a Linux child subreaper
// (PR_SET_CHILD_SUBREAPER) so any orphaned descendant of a converter subprocess
// — including one that called setsid() or setpgid() to escape the process-group
// kill — is reparented to this worker instead of PID 1 and can be found,
// SIGKILLed, and reaped before any output object is built or uploaded.
func enableChildSubreaper() error {
	if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0); err != nil {
		return fmt.Errorf("prctl(PR_SET_CHILD_SUBREAPER): %w", err)
	}
	return nil
}

// killAndReapAllDescendants locates all live descendants of the current process
// via /proc, sends SIGKILL to every descendant, and reaps exited children via
// wait4(-1, WNOHANG) until zero descendants remain or timeout expires.
//
// If any descendant cannot be killed and reaped within timeout, it returns an
// attempt-counted error (FailureClassDescendantAlive) so the worker aborts
// before building or uploading any output object.
func killAndReapAllDescendants(ctx context.Context, timeout time.Duration) error {
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	selfPID := os.Getpid()
	deadline := time.Now().Add(timeout)

	var lastAlive []int
	for {
		// Reap any already-exited children first so zombies disappear from /proc.
		reapAllChildrenNonBlocking()

		descendants := findDescendantsProc(selfPID)
		if len(descendants) == 0 {
			// Final non-blocking reap pass to confirm no child remains.
			reapAllChildrenNonBlocking()
			if len(findDescendantsProc(selfPID)) == 0 {
				return nil
			}
			descendants = findDescendantsProc(selfPID)
		}
		lastAlive = descendants

		// SIGKILL every descendant (children, grandchildren, setsid escapees).
		for _, pid := range descendants {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
		reapAllChildrenNonBlocking()

		if time.Now().After(deadline) {
			break
		}
		if ctx.Err() != nil {
			// Even if ctx was canceled, do one final short kill/reap pass
			// before reporting failure.
			time.Sleep(10 * time.Millisecond)
			reapAllChildrenNonBlocking()
			lastAlive = findDescendantsProc(selfPID)
			if len(lastAlive) == 0 {
				return nil
			}
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	sort.Ints(lastAlive)
	return attemptErr(FailureClassDescendantAlive, fmt.Errorf("converter descendants still alive after SIGKILL and reap: pids=%v", lastAlive))
}

func reapAllChildrenNonBlocking() {
	for {
		var ws syscall.WaitStatus
		pid, err := syscall.Wait4(-1, &ws, syscall.WNOHANG, nil)
		if pid <= 0 {
			if errors.Is(err, syscall.EINTR) {
				continue
			}
			return
		}
	}
}

// findDescendantsProc scans /proc/<pid>/stat and returns all live (non-zombie)
// and zombie descendant PIDs rooted at rootPID via BFS over PPID edges.
func findDescendantsProc(rootPID int) []int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	childrenOf := make(map[int][]int)
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 0 || pid == rootPID {
			continue
		}
		ppid, ok := readProcPPID(pid)
		if !ok {
			continue
		}
		childrenOf[ppid] = append(childrenOf[ppid], pid)
	}

	var descendants []int
	queue := append([]int(nil), childrenOf[rootPID]...)
	seen := make(map[int]bool, len(queue))
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if seen[cur] {
			continue
		}
		seen[cur] = true
		descendants = append(descendants, cur)
		queue = append(queue, childrenOf[cur]...)
	}
	return descendants
}

// readProcPPID parses the PPID from /proc/<pid>/stat. The comm field in
// /proc/<pid>/stat is enclosed in parentheses and may itself contain spaces or
// parentheses, so we locate the LAST ')' before reading state and ppid.
func readProcPPID(pid int) (int, bool) {
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return 0, false
	}
	closeParen := bytes.LastIndexByte(data, ')')
	if closeParen < 0 || closeParen+2 >= len(data) {
		return 0, false
	}
	// Fields after ") " are: state ppid pgrp ...
	fields := bytes.Fields(data[closeParen+2:])
	if len(fields) < 2 {
		return 0, false
	}
	ppid, err := strconv.Atoi(string(fields[1]))
	if err != nil {
		return 0, false
	}
	return ppid, true
}
