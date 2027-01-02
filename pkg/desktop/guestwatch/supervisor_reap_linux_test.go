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

//go:build linux && !no_sqlite

// Supervisor-only proofs: these tests drive the existing Supervisor and its
// RetireActive barriers with a stand-in capture child. They do not exercise a
// guest launcher, wayvnc, sway, signal handling of a launcher process or its
// exit status, which belong to later launcher integration.

package guestwatch

import (
	"bufio"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// reapSlack is the scheduling allowance added to a configured deadline before a
// bounded-exit assertion fails.
const reapSlack = 2 * time.Second

// spawnedRecorder wraps a helper spawner so tests observe every real child the
// supervisor spawned and how each one ended. Terminate delivers a real SIGTERM.
type spawnedRecorder struct {
	mu    sync.Mutex
	pids  []int
	waits map[int]chan error
}

func (r *spawnedRecorder) wrap(t *testing.T, base ChildSpawner) ChildSpawner {
	t.Helper()
	return func(ctx context.Context, spec ChildLaunchSpec) (*SpawnedChild, error) {
		child, err := base(ctx, spec)
		if err != nil {
			return nil, err
		}
		pid := child.PID
		waited := make(chan error, 1)
		r.mu.Lock()
		r.pids = append(r.pids, pid)
		if r.waits == nil {
			r.waits = make(map[int]chan error)
		}
		r.waits[pid] = waited
		r.mu.Unlock()

		child.Terminate = func() error { return syscall.Kill(pid, syscall.SIGTERM) }
		wait := child.Wait
		child.Wait = func() error {
			werr := wait()
			waited <- werr
			return werr
		}
		kill := child.Kill
		t.Cleanup(func() { _ = kill() })
		return child, nil
	}
}

func (r *spawnedRecorder) spawned() []int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]int(nil), r.pids...)
}

// assertReaped requires that pid is neither running nor a zombie right now:
// signal 0 succeeds against a zombie, so ESRCH proves Wait collected it.
func assertReaped(t *testing.T, pid int) {
	t.Helper()
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("child not reaped: signal 0 = %v, want ESRCH", err)
	}
}

func (r *spawnedRecorder) assertEndedBy(t *testing.T, pid int, want syscall.Signal) {
	t.Helper()
	r.mu.Lock()
	waited := r.waits[pid]
	r.mu.Unlock()
	select {
	case err := <-waited:
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			t.Fatalf("Wait = %v, want termination by %v", err, want)
		}
		status, ok := exitErr.Sys().(syscall.WaitStatus)
		if !ok || !status.Signaled() || status.Signal() != want {
			t.Fatalf("Wait = %v, want termination by %v", err, want)
		}
	case <-time.After(reapSlack):
		t.Fatal("Wait did not return")
	}
}

func assertNoUnixSocketsUnder(t *testing.T, root string) {
	t.Helper()
	entries, err := (linuxProcInventory{}).readUnixSockets()
	if err != nil {
		t.Fatalf("read unix sockets: %v", err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Path, root+string(os.PathSeparator)) {
			t.Fatalf("unix socket still bound under test root (listening=%v)", e.isListeningStream())
		}
	}
}

// assertListenerInodesCleared requires both recorded listener inodes to be gone
// from the kernel inventory.
func assertListenerInodesCleared(t *testing.T, gen GenerationRecord) {
	t.Helper()
	if gen.CaptureInode == 0 || gen.ControlInode == 0 {
		t.Fatal("listener inodes were not recorded")
	}
	entries, err := (linuxProcInventory{}).readUnixSockets()
	if err != nil {
		t.Fatalf("read unix sockets: %v", err)
	}
	for _, e := range entries {
		if e.Inode == gen.CaptureInode || e.Inode == gen.ControlInode {
			t.Fatal("recorded listener inode still present")
		}
	}
}

func assertRemoved(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("path still exists: %v", err)
	}
}

// ignoreTerm makes helper children spawned afterwards ignore SIGTERM. It uses
// t.Setenv, so callers cannot be parallel.
func ignoreTerm(t *testing.T) {
	t.Helper()
	t.Setenv("GUESTWATCH_HELPER_IGNORE_TERM", "1")
}

func newReapSupervisor(t *testing.T, root string, reg *CaptureRegistry, spawn ChildSpawner, timeout time.Duration) *Supervisor {
	t.Helper()
	sup, err := NewSupervisor(SupervisorConfig{
		Registry:               reg,
		RootDir:                root,
		ChildExitRetireTimeout: 5 * time.Second,
		ShutdownTimeout:        timeout,
		StartupTimeout:         timeout,
		Spawn:                  spawn,
	})
	if err != nil {
		t.Fatalf("NewSupervisor: %v", err)
	}
	return sup
}

// bindStalledStream holds one lease whose retirement callback blocks until the
// returned function is called, so the generation cannot drain.
func bindStalledStream(t *testing.T, reg *CaptureRegistry) (unblock func()) {
	t.Helper()
	conn, lease, err := reg.Acquire(context.Background())
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	gate := make(chan struct{})
	if err := lease.Bind(func() {
		<-gate
		_ = conn.Close()
		lease.Release()
	}); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	unblock = sync.OnceFunc(func() { close(gate) })
	t.Cleanup(unblock)
	return unblock
}

// shellSpawner runs script under sh with the helper environment for spec. The
// script must exec the helper so the returned PID is the listener owner.
func shellSpawner(script string, args ...string) ChildSpawner {
	return func(_ context.Context, spec ChildLaunchSpec) (*SpawnedChild, error) {
		cmd := exec.Command("sh", append([]string{"-c", script}, args...)...)
		cmd.Env = append(os.Environ(),
			envHelperMode+"=normal",
			envHelperCapSock+"="+spec.CaptureSocketPath,
			envHelperCtlSock+"="+spec.ControlSocketPath,
		)
		stdin, err := cmd.StdinPipe()
		if err != nil {
			return nil, err
		}
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			return nil, err
		}
		if err := cmd.Start(); err != nil {
			return nil, err
		}
		return &SpawnedChild{
			PID:       cmd.Process.Pid,
			Terminate: stdin.Close,
			Kill:      cmd.Process.Kill,
			Wait:      cmd.Wait,
			Ready: func(context.Context) error {
				_, err := bufio.NewReader(stdout).ReadString('\n')
				return err
			},
		}, nil
	}
}

func TestSupervisorShutdownEscalatesToKillAndReaps(t *testing.T) {
	ignoreTerm(t)
	root := protectedTestRoot(t)
	reg := NewCaptureRegistry()
	rec := &spawnedRecorder{}
	const timeout = 2 * time.Second
	sup := newReapSupervisor(t, root, reg, rec.wrap(t, newHelperSpawner(t, "normal", 0x80, "", nil)), timeout)

	if _, err := sup.StartGeneration(context.Background()); err != nil {
		t.Fatalf("StartGeneration: %v", err)
	}
	gen, _ := sup.ActiveGeneration()

	start := time.Now()
	if err := sup.RetireActive(context.Background()); err != nil {
		t.Fatalf("RetireActive: %v", err)
	}
	if elapsed := time.Since(start); elapsed > timeout+reapSlack {
		t.Fatalf("RetireActive took %v, want bounded by %v", elapsed, timeout)
	}
	assertReaped(t, gen.ChildPID)
	rec.assertEndedBy(t, gen.ChildPID, syscall.SIGKILL)
	assertListenerInodesCleared(t, gen)
	assertRemoved(t, gen.AttemptDir)
	assertNoUnixSocketsUnder(t, root)
}

// A drain that never completes must not consume the part of the single
// shutdown deadline needed to kill and reap the child.
func TestSupervisorStalledDrainStillReapsChild(t *testing.T) {
	replacement := func(gen GenerationRecord) []unixSocketEntry {
		return []unixSocketEntry{{
			Inode: gen.CaptureInode + gen.ControlInode,
			Flags: unixAcceptCon,
			Type:  unixSockStream,
			State: unixStateUncon,
			Path:  gen.CaptureSocketPath,
		}}
	}
	for _, tc := range []struct {
		name      string
		fault     func(*faultProcInventory, GenerationRecord)
		wantErr   error
		wantState ContainmentState
	}{
		{
			name:      "DrainTimeout",
			fault:     func(*faultProcInventory, GenerationRecord) {},
			wantErr:   ErrSupervisorShutdownTimeout,
			wantState: ContainmentBlocked,
		},
		{
			name: "ListenerReplaced",
			fault: func(f *faultProcInventory, gen GenerationRecord) {
				f.extraEntries = replacement(gen)
			},
			wantErr:   ErrSupervisorContainmentUnknown,
			wantState: ContainmentUnknown,
		},
		{
			name: "InventoryUnavailable",
			fault: func(f *faultProcInventory, _ GenerationRecord) {
				f.unixErr = ErrSupervisorContainmentUnknown
			},
			wantErr:   ErrSupervisorContainmentUnknown,
			wantState: ContainmentUnknown,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ignoreTerm(t)
			root := protectedTestRoot(t)
			reg := NewCaptureRegistry()
			rec := &spawnedRecorder{}
			const timeout = 2 * time.Second
			sup := newReapSupervisor(t, root, reg, rec.wrap(t, newHelperSpawner(t, "normal", 0x81, "", nil)), timeout)
			inv := &faultProcInventory{real: linuxProcInventory{}}
			sup.inv = inv

			if _, err := sup.StartGeneration(context.Background()); err != nil {
				t.Fatalf("StartGeneration: %v", err)
			}
			gen, _ := sup.ActiveGeneration()
			unblock := bindStalledStream(t, reg)
			tc.fault(inv, gen)

			start := time.Now()
			err := sup.RetireActive(context.Background())
			elapsed := time.Since(start)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("RetireActive = %v, want %v", err, tc.wantErr)
			}
			if elapsed > timeout+reapSlack {
				t.Fatalf("RetireActive took %v, want bounded by %v", elapsed, timeout)
			}
			assertReaped(t, gen.ChildPID)
			rec.assertEndedBy(t, gen.ChildPID, syscall.SIGKILL)
			assertListenerInodesCleared(t, gen)
			assertNoUnixSocketsUnder(t, root)
			if got := sup.ContainmentState(); got != tc.wantState {
				t.Fatalf("ContainmentState = %v, want %v", got, tc.wantState)
			}
			// The undrained generation keeps its evidence until recovery.
			if _, err := os.Lstat(gen.AttemptDir); err != nil {
				t.Fatalf("attempt dir should be preserved: %v", err)
			}

			unblock()
			*inv = faultProcInventory{real: linuxProcInventory{}}
			if tc.wantState == ContainmentBlocked {
				err = sup.Recover(context.Background())
			} else {
				err = sup.RecoverUnknown(context.Background(), RecoveryAttestation{
					IndependentContainmentVerified: true,
					Reason:                         "test verified child reaped",
				})
			}
			if err != nil {
				t.Fatalf("recovery: %v", err)
			}
			assertRemoved(t, gen.AttemptDir)
		})
	}
}

// The Supervisor has no restart loop: one failed child latches containment
// UNKNOWN, and later StartGeneration calls are refused without spawning.
func TestSupervisorFailedStartupIsBoundedAndNotRetried(t *testing.T) {
	for _, mode := range []string{"exit-nonzero", "hang-before-listen"} {
		t.Run(mode, func(t *testing.T) {
			ignoreTerm(t)
			root := protectedTestRoot(t)
			reg := NewCaptureRegistry()
			rec := &spawnedRecorder{}
			const timeout = time.Second
			sup := newReapSupervisor(t, root, reg, rec.wrap(t, newHelperSpawner(t, mode, 0x82, "", nil)), timeout)

			start := time.Now()
			_, err := sup.StartGeneration(context.Background())
			if !errors.Is(err, ErrSupervisorContainmentUnknown) {
				t.Fatalf("StartGeneration = %v, want ErrSupervisorContainmentUnknown", err)
			}
			// Startup and teardown each have their own budget.
			if elapsed := time.Since(start); elapsed > 2*timeout+reapSlack {
				t.Fatalf("failed startup took %v", elapsed)
			}
			for range 3 {
				if _, err := sup.StartGeneration(context.Background()); !errors.Is(err, ErrSupervisorContainmentUnknown) {
					t.Fatalf("restart = %v, want ErrSupervisorContainmentUnknown", err)
				}
			}
			pids := rec.spawned()
			if len(pids) != 1 {
				t.Fatalf("spawned %d children, want 1", len(pids))
			}
			assertReaped(t, pids[0])
			assertNoUnixSocketsUnder(t, root)

			ev, ok := sup.BlockedEvidence()
			if !ok {
				t.Fatal("expected preserved evidence")
			}
			if err := sup.RecoverUnknown(context.Background(), RecoveryAttestation{
				IndependentContainmentVerified: true,
				Reason:                         "test verified child reaped",
			}); err != nil {
				t.Fatalf("RecoverUnknown: %v", err)
			}
			assertRemoved(t, ev.AttemptDir)
		})
	}
}

// Not parallel: it compares this process's open descriptor count.
func TestSupervisorTurnoverLeaksNoDescriptorsOrListeners(t *testing.T) {
	root := protectedTestRoot(t)
	reg := NewCaptureRegistry()
	rec := &spawnedRecorder{}
	sup := newReapSupervisor(t, root, reg, rec.wrap(t, newHelperSpawner(t, "normal", 0x83, "", nil)), 5*time.Second)

	turnover := func() {
		t.Helper()
		if _, err := sup.StartGeneration(context.Background()); err != nil {
			t.Fatalf("StartGeneration: %v", err)
		}
		gen, _ := sup.ActiveGeneration()
		conn, lease, err := reg.Acquire(context.Background())
		if err != nil {
			t.Fatalf("Acquire: %v", err)
		}
		if err := lease.Bind(func() {
			_ = conn.Close()
			lease.Release()
		}); err != nil {
			t.Fatalf("Bind: %v", err)
		}
		if err := sup.RetireActive(context.Background()); err != nil {
			t.Fatalf("RetireActive: %v", err)
		}
		assertReaped(t, gen.ChildPID)
		assertListenerInodesCleared(t, gen)
		assertRemoved(t, gen.AttemptDir)
	}
	openFDs := func() int {
		t.Helper()
		entries, err := os.ReadDir("/proc/self/fd")
		if err != nil {
			t.Fatalf("read /proc/self/fd: %v", err)
		}
		return len(entries)
	}

	turnover() // Warm up lazily created runtime descriptors.
	before := openFDs()
	for range 5 {
		turnover()
	}
	// The helper's stdout pipe is closed by Wait, possibly after its reader.
	deadline := time.Now().Add(reapSlack)
	for openFDs() > before && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if after := openFDs(); after > before {
		t.Fatalf("open descriptors grew from %d to %d over 5 turnovers", before, after)
	}
	assertNoUnixSocketsUnder(t, root)
}

// Negative control documenting the containment boundary: the Supervisor owns
// only the direct child it spawned. It neither creates nor signals a process
// group, so a descendant that holds no recorded listener survives a successful
// RetireActive. Descendants that do hold a listener are caught by inode
// containment (TestSupervisorPositiveDescriptorContainment).
func TestSupervisorDoesNotContainDetachedDescendant(t *testing.T) {
	root := protectedTestRoot(t)
	reg := NewCaptureRegistry()
	helper := acquireSupervisorHelperBin(t)
	pidFile := filepath.Join(t.TempDir(), "descendant.pid")

	// The shell starts a descendant in a new session, then execs the helper so
	// the supervised PID owns the listeners.
	const script = `setsid sleep 60 </dev/null >/dev/null 2>&1 & echo $! >"$0"; exec "$1"`
	sup := newReapSupervisor(t, root, reg, shellSpawner(script, pidFile, helper), 5*time.Second)

	if _, err := sup.StartGeneration(context.Background()); err != nil {
		t.Fatalf("StartGeneration: %v", err)
	}
	gen, _ := sup.ActiveGeneration()
	raw, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read descendant pid: %v", err)
	}
	descendant, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || descendant <= 0 {
		t.Fatalf("parse descendant pid: %v", err)
	}
	t.Cleanup(func() { _ = syscall.Kill(descendant, syscall.SIGKILL) })
	// setsid runs asynchronously in the background job.
	deadline := time.Now().Add(reapSlack)
	for {
		pgid, err := syscall.Getpgid(descendant)
		if err == nil && pgid == descendant {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("descendant did not enter its own process group: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}

	if err := sup.RetireActive(context.Background()); err != nil {
		t.Fatalf("RetireActive: %v", err)
	}
	assertReaped(t, gen.ChildPID)
	if err := syscall.Kill(descendant, 0); err != nil {
		t.Fatalf("detached descendant: signal 0 = %v, want it to survive", err)
	}
}
