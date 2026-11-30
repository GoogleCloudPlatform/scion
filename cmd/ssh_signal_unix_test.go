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
//go:build unix

package cmd

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func lookPathOrSkip(t *testing.T, name string) string {
	t.Helper()
	p, err := exec.LookPath(name)
	if err != nil {
		t.Skipf("needs %s on PATH: %v", name, err)
	}
	return p
}

// installWaitingSSHClient installs a fake ssh as the only program on PATH.
// It writes its pid to the returned file and then waits 30s in sleep,
// which keeps the pid. With ignoreSignals it ignores SIGHUP and SIGTERM,
// so only a kill ends it.
func installWaitingSSHClient(t *testing.T, ignoreSignals bool) string {
	t.Helper()
	shBin := lookPathOrSkip(t, "sh")
	sleepBin := lookPathOrSkip(t, "sleep")
	bin := t.TempDir()
	pidFile := filepath.Join(t.TempDir(), "pid")
	script := "#!" + shBin + "\n"
	if ignoreSignals {
		script += "trap '' HUP TERM\n"
	}
	// Only shell builtins and absolute paths: PATH holds the fake alone.
	script += "echo $$ > '" + pidFile + "'\n" +
		"exec '" + sleepBin + "' 30\n"
	require.NoError(t, os.WriteFile(filepath.Join(bin, "ssh"), []byte(script), 0o755))
	t.Setenv("PATH", bin)
	return pidFile
}

// startSSHForSignal runs runSSH against a fake hub in the background and
// waits until the fake ssh has started. runSSH catches signals before it
// starts ssh, so from then on a signal to this process reaches runSSH
// instead of ending the test binary.
func startSSHForSignal(t *testing.T, pidFile string) <-chan int {
	t.Helper()
	return startSSHForSignalExe(t, pidFile, "")
}

// startSSHForSignalExe is startSSHForSignal with exe as the scion path in
// the ProxyCommand ("" keeps the test default).
func startSSHForSignalExe(t *testing.T, pidFile, exe string) <-chan int {
	t.Helper()
	hub := twoProjectHub(t, "tok")
	env, _, _ := newSSHTestEnv(t, t.TempDir(), hub)
	if exe != "" {
		env.exe = exe
	}
	codes := make(chan int, 1)
	go func() { codes <- runSSH(context.Background(), env, []string{"a-b/c"}) }()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(pidFile); err == nil {
			return codes
		}
		select {
		case code := <-codes:
			t.Fatalf("scion ssh exited %d before ssh started", code)
		default:
		}
		require.True(t, time.Now().Before(deadline), "fake ssh did not start")
		time.Sleep(10 * time.Millisecond)
	}
}

// signalWhileRunning sends sig to this process, after checking that runSSH
// has not returned: it catches the signal only while it runs, and a signal
// it does not catch would end the test binary.
func signalWhileRunning(t *testing.T, codes <-chan int, sig syscall.Signal) {
	t.Helper()
	select {
	case code := <-codes:
		t.Fatalf("scion ssh exited %d before the signal was sent", code)
	default:
	}
	require.NoError(t, syscall.Kill(os.Getpid(), sig))
}

// waitSSHCode returns runSSH's exit code, failing if it takes longer than
// within.
func waitSSHCode(t *testing.T, codes <-chan int, within time.Duration) int {
	t.Helper()
	select {
	case code := <-codes:
		return code
	case <-time.After(within):
		t.Fatalf("scion ssh did not exit within %s", within)
		return 0
	}
}

// A hangup or termination request sent to scion ssh reaches ssh, which
// ends promptly, and scion ssh exits 129 or 143.
func TestSSH_ParentSignalEndsSSH(t *testing.T) {
	for _, tc := range []struct {
		name string
		sig  syscall.Signal
		want int
	}{
		{"SIGHUP", syscall.SIGHUP, 129},
		{"SIGTERM", syscall.SIGTERM, 143},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := sshSignalGrace
			sshSignalGrace = time.Minute // the signal itself must end ssh
			t.Cleanup(func() { sshSignalGrace = old })
			pidFile := installWaitingSSHClient(t, false)
			codes := startSSHForSignal(t, pidFile)

			start := time.Now()
			signalWhileRunning(t, codes, tc.sig)
			assert.Equal(t, tc.want, waitSSHCode(t, codes, 5*time.Second))
			assert.Less(t, time.Since(start), 5*time.Second)
		})
	}
}

// An ssh that ignores the passed-on signal is killed after the grace
// period, and scion ssh still exits with the signal's status.
func TestSSH_ParentSignalKillsSSHAfterGrace(t *testing.T) {
	old := sshSignalGrace
	sshSignalGrace = 200 * time.Millisecond
	t.Cleanup(func() { sshSignalGrace = old })
	pidFile := installWaitingSSHClient(t, true)
	codes := startSSHForSignal(t, pidFile)

	signalWhileRunning(t, codes, syscall.SIGTERM)
	assert.Equal(t, 143, waitSSHCode(t, codes, 5*time.Second))
}

// A terminal interrupt is left to ssh: scion ssh does not end ssh or exit
// on it, and a later termination request still ends both.
func TestSSH_InterruptLeftToSSH(t *testing.T) {
	old := sshSignalGrace
	sshSignalGrace = time.Minute
	t.Cleanup(func() { sshSignalGrace = old })
	pidFile := installWaitingSSHClient(t, false)
	codes := startSSHForSignal(t, pidFile)

	signalWhileRunning(t, codes, syscall.SIGINT)
	select {
	case code := <-codes:
		t.Fatalf("scion ssh exited %d on an interrupt it should leave to ssh", code)
	case <-time.After(300 * time.Millisecond):
	}
	signalWhileRunning(t, codes, syscall.SIGTERM)
	assert.Equal(t, 143, waitSSHCode(t, codes, 5*time.Second))
}

// processGone reports whether pid has exited: it no longer exists, or it
// is a zombie its new parent has not reaped yet.
func processGone(pid int) bool {
	return processGoneWithProcRoot(pid, "/proc")
}

func processGoneWithProcRoot(pid int, procRoot string) bool {
	if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
		return true
	}
	stat, err := os.ReadFile(filepath.Join(procRoot, strconv.Itoa(pid), "stat"))
	if err != nil {
		// On systems without /proc (e.g., macOS), ReadFile returns ErrNotExist
		// even for a live pid. Never treat an unreadable /proc entry as gone;
		// rely on syscall.Kill(pid, 0) == ESRCH once the process exits.
		return false
	}
	// The state follows the parenthesised command name.
	if i := strings.LastIndexByte(string(stat), ')'); i >= 0 && i+2 < len(stat) {
		return stat[i+2] == 'Z'
	}
	return false
}

func TestProcessGone_WithoutProcDoesNotReportLivePIDAsGone(t *testing.T) {
	missingProc := filepath.Join(t.TempDir(), "no-proc")
	assert.False(t, processGoneWithProcRoot(os.Getpid(), missingProc),
		"live pid must not be reported as gone when /proc is absent")

	// When /proc/<pid>/stat exists, zombie state ('Z') is reported as gone
	// while running/sleeping states are not.
	fakeProc := t.TempDir()
	pidDir := filepath.Join(fakeProc, strconv.Itoa(os.Getpid()))
	require.NoError(t, os.MkdirAll(pidDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(pidDir, "stat"), []byte("1 (sleep) S 0 0\n"), 0o644))
	assert.False(t, processGoneWithProcRoot(os.Getpid(), fakeProc), "sleeping process in /proc must not be gone")

	require.NoError(t, os.WriteFile(filepath.Join(pidDir, "stat"), []byte("1 (sleep) Z 0 0\n"), 0o644))
	assert.True(t, processGoneWithProcRoot(os.Getpid(), fakeProc), "zombie process in /proc must be reported as gone")
}

// With the system ssh client, a termination request to scion ssh also ends
// the ProxyCommand ssh started. The fake ProxyCommand stands in for scion
// tunnel --stdio, which ends when its stdin closes; it reads its stdin to
// EOF and records its pid.
func TestSSH_ParentSignalEndsProxyCommand(t *testing.T) {
	sshBin := lookPathOrSkip(t, "ssh")
	shBin := lookPathOrSkip(t, "sh")
	catBin := lookPathOrSkip(t, "cat")
	old := sshSignalGrace
	sshSignalGrace = time.Minute
	t.Cleanup(func() { sshSignalGrace = old })
	pidFile := filepath.Join(t.TempDir(), "pid")
	proxy := filepath.Join(t.TempDir(), "scion")
	// fd 3 keeps the original stdout open, so ssh sees no end of the
	// connection while cat discards what it reads.
	script := "#!" + shBin + "\necho $$ > '" + pidFile + "'\nexec '" + catBin + "' 3>&1 > /dev/null\n"
	require.NoError(t, os.WriteFile(proxy, []byte(script), 0o755))
	t.Setenv("PATH", filepath.Dir(sshBin))
	codes := startSSHForSignalExe(t, pidFile, proxy)
	var pid int
	require.Eventually(t, func() bool {
		b, err := os.ReadFile(pidFile)
		if err != nil {
			return false
		}
		pid, err = strconv.Atoi(strings.TrimSpace(string(b)))
		return err == nil
	}, 5*time.Second, 10*time.Millisecond, "the ProxyCommand did not record its pid")

	signalWhileRunning(t, codes, syscall.SIGTERM)
	assert.Equal(t, 143, waitSSHCode(t, codes, 5*time.Second))
	assert.Eventually(t, func() bool { return processGone(pid) }, 5*time.Second, 20*time.Millisecond,
		"the ProxyCommand (pid %d) is still running", pid)
}
