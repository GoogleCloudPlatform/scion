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

//go:build linux

package substrate

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/procreap"
)

const (
	workloadQuiesceTermGrace = 2 * time.Second
	workloadQuiesceKillGrace = 3 * time.Second
	workloadQuiescePollStep  = 50 * time.Millisecond
)

// DefaultQuiesceWorkload terminates the scion user's tmux server AND every
// remaining non-zombie process running under the scion workload UID (including
// detached/nohup/setsid daemons, MCP servers, or background children). Failing
// closed if any scion-UID process survives prevents cross-actor secret theft
// from surviving memory processes and eliminates concurrent writers before
// scrubbing and future re-bootstrap.
func DefaultQuiesceWorkload(ctx context.Context) error {
	resp := runExec(ctx, "scion", []string{"tmux", "kill-server"}, nil, defaultQuiesceTimeout)
	switch resp.ExitCode {
	case 0, 1, 127:
		// 0: tmux server terminated; 1: no tmux server running;
		// 127: tmux binary absent in minimal image.
	default:
		return fmt.Errorf("quiesce workload tmux server failed with exit code %d", resp.ExitCode)
	}

	u, err := user.Lookup("scion")
	if err != nil {
		return fmt.Errorf("quiesce workload: lookup scion user: %w", err)
	}
	scionUID, err := strconv.Atoi(u.Uid)
	if err != nil || scionUID <= 0 {
		return fmt.Errorf("quiesce workload: invalid scion uid %q", u.Uid)
	}

	return terminateUIDProcesses(ctx, "/proc", scionUID)
}

func terminateUIDProcesses(ctx context.Context, procRoot string, targetUID int) error {
	selfPID := os.Getpid()

	pids, err := findLiveUIDProcesses(procRoot, targetUID, selfPID)
	if err != nil {
		return fmt.Errorf("quiesce workload: scan %s: %w", procRoot, err)
	}
	if len(pids) == 0 {
		return nil
	}

	for _, pid := range pids {
		_ = syscall.Kill(pid, syscall.SIGTERM)
	}
	if remaining, err := waitForUIDProcessesExit(ctx, procRoot, targetUID, selfPID, workloadQuiesceTermGrace); err != nil {
		return err
	} else if len(remaining) == 0 {
		return nil
	} else {
		pids = remaining
	}

	// Escalate to SIGKILL for any stubborn or signal-ignoring workload process.
	for _, pid := range pids {
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
	remaining, err := waitForUIDProcessesExit(ctx, procRoot, targetUID, selfPID, workloadQuiesceKillGrace)
	if err != nil {
		return err
	}
	if len(remaining) > 0 {
		return fmt.Errorf("quiesce workload: %d process(es) under uid %d survived SIGKILL (refusing to snapshot live workload)", len(remaining), targetUID)
	}
	return nil
}

func waitForUIDProcessesExit(ctx context.Context, procRoot string, targetUID, selfPID int, grace time.Duration) ([]int, error) {
	deadline := time.Now().Add(grace)
	for {
		procreap.ReapUnmanagedZombies()
		pids, err := findLiveUIDProcesses(procRoot, targetUID, selfPID)
		if err != nil {
			return nil, fmt.Errorf("quiesce workload: scan %s: %w", procRoot, err)
		}
		if len(pids) == 0 || !time.Now().Before(deadline) {
			return pids, nil
		}
		timer := time.NewTimer(workloadQuiescePollStep)
		select {
		case <-ctx.Done():
			timer.Stop()
			return pids, fmt.Errorf("quiesce workload cancelled: %w", ctx.Err())
		case <-timer.C:
		}
	}
}

// findLiveUIDProcesses scans procRoot for non-PID-1, non-self, non-zombie
// processes whose real, effective, saved, or filesystem UID matches targetUID.
func findLiveUIDProcesses(procRoot string, targetUID, selfPID int) ([]int, error) {
	entries, err := os.ReadDir(procRoot)
	if err != nil {
		return nil, err
	}
	var pids []int
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 1 || pid == selfPID {
			continue
		}
		matches, err := procStatusMatchesLiveUID(filepath.Join(procRoot, entry.Name(), "status"), targetUID)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
				// Process exited between ReadDir and reading its status file.
				continue
			}
			return nil, fmt.Errorf("read status for pid %d: %w", pid, err)
		}
		if matches {
			pids = append(pids, pid)
		}
	}
	return pids, nil
}

// procStatusMatchesLiveUID parses /proc/<pid>/status and reports whether the
// process is non-zombie and carries targetUID in any of its Uid fields (real,
// effective, saved set, or filesystem UID).
func procStatusMatchesLiveUID(statusPath string, targetUID int) (bool, error) {
	f, err := os.Open(statusPath)
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()

	var (
		seenState bool
		isZombie  bool
		uidMatch  bool
	)
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "State:") {
			seenState = true
			fields := strings.Fields(strings.TrimPrefix(line, "State:"))
			if len(fields) > 0 && (fields[0] == "Z" || fields[0] == "X") {
				isZombie = true
			}
		} else if strings.HasPrefix(line, "Uid:") {
			for _, field := range strings.Fields(strings.TrimPrefix(line, "Uid:")) {
				uid, err := strconv.Atoi(field)
				if err == nil && uid == targetUID {
					uidMatch = true
					break
				}
			}
		}
		if seenState && uidMatch {
			break
		}
	}
	if err := scanner.Err(); err != nil {
		return false, err
	}
	return uidMatch && !isZombie, nil
}
