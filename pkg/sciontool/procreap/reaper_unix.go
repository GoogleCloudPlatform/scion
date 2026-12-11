//go:build unix

/*
Copyright 2025 The Scion Authors.
*/

package procreap

import (
	"os"
	"os/signal"
	"sync"
	"syscall"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/log"
)

var startReaperOnce sync.Once

// StartReaper starts a goroutine that reaps zombie child processes which are
// not currently owned by an in-flight exec.Cmd, and logs them.
//
// This is critical when running as PID 1 in a container: orphaned
// grandchildren reparent to PID 1 when their original parent exits, and
// PID 1 must reap them or they accumulate as zombies forever. But this
// process (sciontool init) also runs plenty of its own tracked subprocesses
// directly via exec.Cmd (git during workspace clone, the supervised harness
// child) — those must be left for their owning Cmd.Wait call to reap.
// Reaping them here too, via a generic wait4(-1, ...), races Cmd.Wait for
// the exact same PID and intermittently steals the exit status the owner
// was waiting for, which surfaces as "waitid: no child processes" (ECHILD)
// from exec.Cmd.Wait. Filtering to only the zombie PIDs that no exec.Cmd
// currently claims (see managedPIDs) avoids that race while still
// fulfilling PID 1's reaping duty for everything else.
//
// StartReaper is idempotent: repeated calls (for example across in-process
// re-bootstraps inside substrate-serve) do not launch duplicate SIGCHLD
// reaper goroutines.
func StartReaper() {
	startReaperOnce.Do(func() {
		go func() {
			sigs := make(chan os.Signal, 1)
			signal.Notify(sigs, syscall.SIGCHLD)

			for range sigs {
				reapUnmanagedZombies()
			}
		}()
	})
}

// ReapUnmanagedZombies synchronously performs one non-blocking pass reaping
// zombie children that are not owned by an in-flight procreap-managed
// exec.Cmd. Callers that need to reap terminated workload descendants without
// racing managed exec.Cmd.Wait calls should call this instead of bare
// wait4(-1, ...).
func ReapUnmanagedZombies() {
	reapUnmanagedZombies()
}

// reapUnmanagedZombies reaps every current zombie child except those
// registered as owned by an in-flight exec.Cmd. It is split out from
// StartReaper so tests can drive it directly without signal delivery.
func reapUnmanagedZombies() {
	// Exclude any in-flight Start()+RegisterManagedPID sequence for the
	// duration of this pass — see execGate's doc comment.
	execGate.Lock()
	defer execGate.Unlock()

	for _, z := range scanZombies() {
		if isManagedPID(z.pid) {
			// An in-flight exec.Cmd owns this PID; its own Wait call will
			// reap it. Stealing it here would race that call.
			continue
		}

		var ws syscall.WaitStatus
		reapedPID, err := syscall.Wait4(z.pid, &ws, syscall.WNOHANG, nil)
		if err != nil || reapedPID <= 0 {
			// Already reaped by someone else (e.g. it became managed and
			// was waited on between our scan and this call), or WNOHANG
			// found it not actually reapable yet — either way, skip.
			continue
		}

		reason := "exited"
		if ws.Signaled() {
			reason = "killed by signal " + ws.Signal().String()
		}
		log.Info("Reaped zombie process %d (%s) (reason: %s, exit code: %d)", z.pid, z.name, reason, ws.ExitStatus())
	}
}
