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

package guestwatch

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/conduit"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/clock"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/grant"
	conduitv1 "github.com/GoogleCloudPlatform/scion/proto/conduit/v1"
)

const envCaptureChild = "GUESTWATCH_CAPTURE_CHILD"

// envReadyStub switches the capture child into a readiness-only stub used to
// exercise startCaptureCmd's failure paths.
const envReadyStub = "GUESTWATCH_CAPTURE_READY_STUB"

func TestMain(m *testing.M) {
	if os.Getenv(envCaptureChild) == "1" {
		runCaptureChild()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// runCaptureChild is the self-exec Linux child process that owns a real Unix
// stream capture listener and speaks minimal RFB 3.8.
func runCaptureChild() {
	if mode := os.Getenv(envReadyStub); mode != "" {
		runReadyStubChild(mode)
		return
	}
	sockPath := os.Getenv("GUESTWATCH_CAPTURE_SOCK")
	modeVal, err := strconv.ParseUint(os.Getenv("GUESTWATCH_CAPTURE_MODE"), 8, 32)
	if err != nil {
		modeVal = 0o600
	}
	markerVal, err := strconv.ParseUint(os.Getenv("GUESTWATCH_CAPTURE_MARKER"), 16, 8)
	if err != nil {
		markerVal = 0x42
	}
	marker := byte(markerVal)

	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "listen unix: %v\n", err)
		os.Exit(2)
	}
	defer func() { _ = ln.Close() }()

	if err := os.Chmod(sockPath, os.FileMode(modeVal)); err != nil {
		fmt.Fprintf(os.Stderr, "chmod unix: %v\n", err)
		os.Exit(3)
	}

	// Signal readiness with our PID on stdout (zero sleeps in parent).
	fmt.Printf("READY %d\n", os.Getpid())

	// Exit cleanly when parent closes stdin.
	go func() {
		_, _ = io.Copy(io.Discard, os.Stdin)
		_ = ln.Close()
		os.Exit(0)
	}()

	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		go serveChildRFB(conn, marker)
	}
}

func serveChildRFB(conn net.Conn, marker byte) {
	defer func() { _ = conn.Close() }()
	readN := func(n int) ([]byte, error) {
		b := make([]byte, n)
		_, err := io.ReadFull(conn, b)
		return b, err
	}
	if _, err := conn.Write([]byte("RFB 003.008\n")); err != nil {
		return
	}
	if _, err := readN(12); err != nil {
		return
	}
	if _, err := conn.Write([]byte{1, 1}); err != nil {
		return
	}
	sec, err := readN(1)
	if err != nil || sec[0] != 1 {
		return
	}
	if _, err := conn.Write([]byte{0, 0, 0, 0}); err != nil {
		return
	}
	if _, err := readN(1); err != nil {
		return
	}
	si := []byte{0, frameW, 0, frameH, 32, 24, 0, 1, 0, 255, 0, 255, 0, 255, 16, 8, 0, 0, 0, 0, 0, 0, 0, 5}
	if _, err := conn.Write(append(si, "child"...)); err != nil {
		return
	}
	frame := append(
		[]byte{0, 0, 0, 1, 0, 0, 0, 0, 0, frameW, 0, frameH, 0, 0, 0, 0},
		bytes.Repeat([]byte{marker, 0, 0, 0}, frameW*frameH)...,
	)
	for {
		hdr, err := readN(1)
		if err != nil {
			return
		}
		switch hdr[0] {
		case 0:
			if _, err := readN(19); err != nil {
				return
			}
		case 2:
			h, err := readN(3)
			if err != nil {
				return
			}
			if _, err := readN(4 * int(binary.BigEndian.Uint16(h[1:3]))); err != nil {
				return
			}
		case 3:
			if _, err := readN(9); err != nil {
				return
			}
			if _, err := conn.Write(frame); err != nil {
				return
			}
		default:
			return
		}
	}
}

type captureChild struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	pid    int
	uid    uint32
	sock   string
	exitCh chan struct{}
}

// protectedTestRoot creates a 0700 test root under a symlink-free, non-world-writable
// ancestor directory compatible with validateCaptureSocketPath.
func protectedTestRoot(t *testing.T) string {
	t.Helper()
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		t.Fatalf("resolve home dir: %v", err)
	}
	root, err := os.MkdirTemp(home, ".gw-")
	if err != nil {
		t.Fatalf("mkdirtemp under home: %v", err)
	}
	if err := os.Chmod(root, 0o700); err != nil {
		_ = os.RemoveAll(root)
		t.Fatalf("chmod test root: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	return root
}

func makeGenDir(t *testing.T, root, name string, perm os.FileMode) string {
	t.Helper()
	dir := filepath.Join(root, name)
	if err := os.Mkdir(dir, perm); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	if err := os.Chmod(dir, perm); err != nil {
		t.Fatalf("chmod %s: %v", dir, err)
	}
	return dir
}

// Fixed readiness failure categories reported by startCaptureCmd.
var (
	errReadyEOF       = errors.New("capture child: early EOF before READY")
	errReadyMalformed = errors.New("capture child: malformed readiness line")
	errReadyTimeout   = errors.New("capture child: READY timeout")
)

const (
	readyBound     = 5 * time.Second
	maxStderrBytes = 4 << 10
)

// headBuffer keeps the first maxStderrBytes written to it and discards the
// rest. It is unlocked: read it only after cmd.Wait has returned.
type headBuffer struct{ b []byte }

func (h *headBuffer) Write(p []byte) (int, error) {
	h.b = append(h.b, p[:min(len(p), maxStderrBytes-len(h.b))]...)
	return len(p), nil
}

type startedCmd struct {
	stdin   io.WriteCloser
	pid     int           // reported by the READY line
	scanned chan struct{} // closed when the readiness scanner has returned
	exitCh  chan struct{} // closed when cmd.Wait, the sole waiter, has returned
}

// startCaptureCmd starts cmd and waits for its "READY <pid>" line on stdout
// until deadline fires. A non-nil tap also receives the child's stderr.
//
// cmd.Wait starts only after the scanner is joined, because Wait closes the
// stdout pipe. On a readiness failure the child is killed and reaped before
// returning, and only then is its stderr read into the error.
func startCaptureCmd(cmd *exec.Cmd, deadline <-chan time.Time, tap io.Writer) (*startedCmd, error) {
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("stdout pipe: %w", err)
	}
	stderr := &headBuffer{}
	cmd.Stderr = stderr
	if tap != nil {
		cmd.Stderr = io.MultiWriter(stderr, tap)
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start capture child: %w", err)
	}
	sc := &startedCmd{stdin: stdin, scanned: make(chan struct{}), exitCh: make(chan struct{})}

	// pid and scanErr are owned by the scanner until scanned is closed.
	var pid int
	var scanErr error
	go func() {
		defer close(sc.scanned)
		pid, scanErr = scanReady(stdout)
	}()

	select {
	case <-sc.scanned:
	case <-deadline:
		_ = cmd.Process.Kill()
		_ = stdout.Close() // unblocks the scanner even if the pipe stays open
		<-sc.scanned
		scanErr = errReadyTimeout
	}
	if scanErr != nil {
		_ = cmd.Process.Kill()
	}
	go func() {
		_ = cmd.Wait()
		close(sc.exitCh)
	}()
	if scanErr != nil {
		<-sc.exitCh
		return sc, fmt.Errorf("%w (stderr=%q)", scanErr, stderr.b)
	}
	sc.pid = pid
	return sc, nil
}

// scanReady parses the readiness line. Its errors are fixed categories.
func scanReady(r io.Reader) (int, error) {
	s := bufio.NewScanner(r)
	if !s.Scan() {
		if errors.Is(s.Err(), bufio.ErrTooLong) {
			return 0, errReadyMalformed
		}
		return 0, errReadyEOF
	}
	pidStr, ok := strings.CutPrefix(s.Text(), "READY ")
	if !ok {
		return 0, errReadyMalformed
	}
	pid, err := strconv.Atoi(strings.TrimSpace(pidStr))
	if err != nil {
		return 0, errReadyMalformed
	}
	return pid, nil
}

func spawnCaptureChild(t *testing.T, sockPath string, sockPerm os.FileMode, marker byte) *captureChild {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	cmd := exec.Command(exe)
	cmd.Env = append(os.Environ(),
		envCaptureChild+"=1",
		"GUESTWATCH_CAPTURE_SOCK="+sockPath,
		fmt.Sprintf("GUESTWATCH_CAPTURE_MODE=%o", sockPerm),
		fmt.Sprintf("GUESTWATCH_CAPTURE_MARKER=%02x", marker),
	)
	sc, err := startCaptureCmd(cmd, time.After(readyBound), nil)
	if err != nil {
		t.Fatalf("capture child startup: %v", err)
	}

	ch := &captureChild{
		cmd:    cmd,
		stdin:  sc.stdin,
		pid:    sc.pid,
		uid:    uint32(os.Geteuid()),
		sock:   sockPath,
		exitCh: sc.exitCh,
	}
	t.Cleanup(func() {
		ch.kill()
	})
	if ch.pid == os.Getpid() {
		t.Fatalf("capture child pid %d equals test pid", ch.pid)
	}
	return ch
}

// runReadyStubChild drives one readiness ordering. Modes that stay alive block
// on stdin, or write stderr, until the parent kills them.
func runReadyStubChild(mode string) {
	// More than maxStderrBytes, to exercise truncation.
	diag := "stub-diag\n" + strings.Repeat("x", 2*maxStderrBytes)
	switch mode {
	case "eof":
		// Close stdout while staying alive, so stderr is still being copied.
		fmt.Fprint(os.Stderr, diag)
		_ = os.Stdout.Close()
	case "malformed":
		fmt.Fprint(os.Stderr, diag)
		fmt.Println("NOT-READY")
	case "timeout":
		for {
			if _, err := fmt.Fprint(os.Stderr, diag); err != nil {
				return
			}
		}
	case "ready":
		fmt.Printf("READY %d\n", os.Getpid())
	}
	_, _ = io.Copy(io.Discard, os.Stdin)
}

func readyStubCmd(t *testing.T, mode string) *exec.Cmd {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	cmd := exec.Command(exe)
	cmd.Env = append(os.Environ(), envCaptureChild+"=1", envReadyStub+"="+mode)
	return cmd
}

// assertReadyFailure checks the category, the bounded stderr diagnostics, and
// that the scanner was joined and the child reaped before the helper returned.
func assertReadyFailure(t *testing.T, cmd *exec.Cmd, sc *startedCmd, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("startCaptureCmd error = %v, want %v", err, want)
	}
	for _, other := range []error{errReadyEOF, errReadyMalformed, errReadyTimeout} {
		if other != want && errors.Is(err, other) {
			t.Fatalf("error %v also matches category %v", err, other)
		}
	}
	if msg := err.Error(); !strings.Contains(msg, "stub-diag") || len(msg) > 2*maxStderrBytes {
		t.Fatalf("stderr diagnostics missing or unbounded (len %d): %.200s", len(msg), msg)
	}
	select {
	case <-sc.scanned:
	default:
		t.Fatal("scanner not joined")
	}
	select {
	case <-sc.exitCh:
	default:
		t.Fatal("child not waited on")
	}
	if cmd.ProcessState == nil {
		t.Fatal("child not reaped")
	}
}

// stubHangGuard only stops a hung stub test. It is generous because a -race
// child can take several seconds to start on a contended host.
const stubHangGuard = 30 * time.Second

func TestStartCaptureCmdEarlyEOF(t *testing.T) {
	t.Parallel()
	cmd := readyStubCmd(t, "eof")
	sc, err := startCaptureCmd(cmd, time.After(stubHangGuard), nil)
	assertReadyFailure(t, cmd, sc, err, errReadyEOF)
}

func TestStartCaptureCmdMalformedReadiness(t *testing.T) {
	t.Parallel()
	cmd := readyStubCmd(t, "malformed")
	sc, err := startCaptureCmd(cmd, time.After(stubHangGuard), nil)
	assertReadyFailure(t, cmd, sc, err, errReadyMalformed)
}

// signalWriter closes wrote on its first write.
type signalWriter struct {
	once  sync.Once
	wrote chan struct{}
}

func (w *signalWriter) Write(p []byte) (int, error) {
	w.once.Do(func() { close(w.wrote) })
	return len(p), nil
}

func TestStartCaptureCmdTimeoutWithConcurrentStderr(t *testing.T) {
	t.Parallel()
	cmd := readyStubCmd(t, "timeout")
	tap := &signalWriter{wrote: make(chan struct{})}
	// Fire the deadline only once the child's stderr is being copied.
	deadline := make(chan time.Time, 1)
	go func() {
		select {
		case <-tap.wrote:
		case <-time.After(stubHangGuard):
		}
		deadline <- time.Now()
	}()
	sc, err := startCaptureCmd(cmd, deadline, tap)
	assertReadyFailure(t, cmd, sc, err, errReadyTimeout)
}

func TestStartCaptureCmdReady(t *testing.T) {
	t.Parallel()
	cmd := readyStubCmd(t, "ready")
	sc, err := startCaptureCmd(cmd, time.After(stubHangGuard), nil)
	if err != nil {
		t.Fatalf("startCaptureCmd: %v", err)
	}
	defer func() {
		_ = sc.stdin.Close()
		_ = cmd.Process.Kill()
		<-sc.exitCh
	}()
	if sc.pid != cmd.Process.Pid {
		t.Fatalf("ready pid = %d, want %d", sc.pid, cmd.Process.Pid)
	}
	select {
	case <-sc.scanned:
	default:
		t.Fatal("scanner not joined")
	}
	select {
	case <-sc.exitCh:
		t.Fatal("child exited after READY")
	default:
	}
}

func (c *captureChild) endpoint() CaptureEndpoint {
	return CaptureEndpoint{
		SocketPath: c.sock,
		PeerUID:    c.uid,
		PeerPID:    c.pid,
		ExitCh:     c.exitCh,
		ProcessAlive: func() bool {
			select {
			case <-c.exitCh:
				return false
			default:
				return syscall.Kill(c.pid, 0) == nil
			}
		},
	}
}

func (c *captureChild) kill() {
	_ = c.stdin.Close()
	if c.cmd.Process != nil {
		_ = c.cmd.Process.Kill()
	}
	<-c.exitCh
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func newCaptureGuest(x *world, reg *CaptureRegistry, logBuf *lockedBuffer) *Guest {
	g := x.guest()
	g.CaptureSource = reg
	g.DialCapture = nil
	if logBuf != nil {
		g.Logger = slog.New(slog.NewTextHandler(logBuf, nil))
	}
	return g
}

func waitDone(t *testing.T, ch <-chan error, label string) error {
	t.Helper()
	select {
	case err := <-ch:
		return err
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", label)
		return nil
	}
}

// §3.1: Healthy vertical flow with real distinct Linux child process, real
// guestwatch.Guest, SO_PEERCRED verification, filtered frames, renewal, and
// clean retirement (for both 0600 and 0700 socket modes).
func TestCaptureUnixHealthyVerticalFlow(t *testing.T) {
	t.Parallel()
	x := newWorld(t)
	root := protectedTestRoot(t)
	genDir := makeGenDir(t, root, "g1", 0o700)
	sockPath := filepath.Join(genDir, "capture.sock")
	child := spawnCaptureChild(t, sockPath, 0o600, 0x42)

	for _, tc := range []struct {
		name string
		perm os.FileMode
	}{
		{name: "Socket0600", perm: 0o600},
		{name: "Socket0700", perm: 0o700},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.Chmod(sockPath, tc.perm); err != nil {
				t.Fatalf("chmod socket: %v", err)
			}
			reg := NewCaptureRegistry()
			if err := reg.Publish(1, child.endpoint()); err != nil {
				t.Fatalf("Publish: %v", err)
			}

			x.mu.Lock()
			x.denials = nil
			x.mu.Unlock()
			g := newCaptureGuest(x, reg, nil)
			wel, rs := x.connect(g)

			v, ids, open := x.openRunning(wel, time.Minute)
			// Verify filtered frame from real child process (marker 0x42) and
			// watch-only input denial on the same stream.
			v.write(cat(keyEvent(true, 0x72), fbUpdateRequest(true)))
			if m := v.frame(); m != 0x42 {
				t.Fatalf("frame marker = %x, want 42", m)
			}
			if denials := x.denialKinds(); len(denials) != 1 || denials[0] != DenyKeyboard {
				t.Fatalf("denials = %v, want [keyboard]", denials)
			}

			// Renew grant and confirm stream outlives original deadline.
			x.clk.Advance(30 * time.Second)
			if err := rs.RefreshAuth(x.renewal(open, ids.StreamID, x.clk.Now().Add(time.Minute)), ids.StreamID); err != nil {
				t.Fatalf("RefreshAuth: %v", err)
			}
			if r := x.waitRenewal(); r.err != nil {
				t.Fatalf("renewal failed: %v", r.err)
			}
			x.clk.Advance(40 * time.Second)
			v.write(fbUpdateRequest(true))
			if m := v.frame(); m != 0x42 {
				t.Fatalf("post-renewal frame marker = %x, want 42", m)
			}

			// Retire generation cleanly.
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := reg.Retire(ctx, 1); err != nil {
				t.Fatalf("Retire: %v", err)
			}
			code, reason := closeCode(readClosed(t, v.st))
			if code != conduit.CloseForbidden || reason != ReasonCaptureUnavail {
				t.Fatalf("close = %d %q, want 4403 %s", code, reason, ReasonCaptureUnavail)
			}
			if g.OpenStreams() != 0 {
				t.Fatalf("open streams = %d, want 0", g.OpenStreams())
			}
		})
	}
}

// §3.2 + §04:09 #2: Policy, security, fixed safe errors, and zero fallback to
// DialCapture when CaptureSource != nil.
func TestCaptureUnixPolicySecurityAndNoFallback(t *testing.T) {
	t.Parallel()
	x := newWorld(t)
	root := protectedTestRoot(t)
	parentDir := makeGenDir(t, root, "p", 0o700)
	sharedDir := makeGenDir(t, parentDir, "shared", 0o700)
	sharedSock := filepath.Join(sharedDir, "capture.sock")
	sharedChild := spawnCaptureChild(t, sharedSock, 0o600, 0x11)

	assertNoFallbackDenied := func(t *testing.T, reg *CaptureRegistry, sensitive ...string) {
		t.Helper()
		var fallbackCalled atomic.Int32
		dialsBefore := x.capture.dials.Load()
		logBuf := &lockedBuffer{}
		g := newCaptureGuest(x, reg, logBuf)
		// Deliberately set DialCapture too: CaptureSource != nil MUST NOT fall back.
		g.DialCapture = func(ctx context.Context) (io.ReadWriteCloser, error) {
			fallbackCalled.Add(1)
			return x.capture.dial(ctx)
		}
		wel, _ := x.connect(g)
		c := x.claims(wel, time.Minute)
		c.JTI, _ = grant.NewJTI()
		_, _, err := x.open(wel.GetSessionId(), conduitv1.StreamKind_STREAM_KIND_DESKTOP_WATCH, grant.DesktopWatchParams(), x.mint(c))
		if err == nil {
			t.Fatal("expected watch stream to be denied")
		}
		code, reason := closeCode(err)
		if code != conduit.CloseForbidden || reason != ReasonCaptureUnavail {
			t.Fatalf("close = %d %q, want 4403 %s", code, reason, ReasonCaptureUnavail)
		}
		if fallbackCalled.Load() != 0 {
			t.Fatalf("DialCapture fallback called %d times, want 0", fallbackCalled.Load())
		}
		if x.capture.dials.Load() != dialsBefore {
			t.Fatalf("fallback capture server dialed, want 0 new dials")
		}
		logged := logBuf.String()
		for _, secret := range sensitive {
			if secret != "" && strings.Contains(logged, secret) {
				t.Fatalf("log leaked sensitive detail %q in: %s", secret, logged)
			}
		}
	}

	t.Run("DirModeNot0700", func(t *testing.T) {
		if err := os.Chmod(sharedDir, 0o750); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.Chmod(sharedDir, 0o700) }()
		reg := NewCaptureRegistry()
		if err := reg.Publish(1, sharedChild.endpoint()); err != nil {
			t.Fatal(err)
		}
		assertNoFallbackDenied(t, reg, sharedSock, sharedDir, strconv.Itoa(sharedChild.pid))
	})

	t.Run("SocketModeNot0600Or0700", func(t *testing.T) {
		if err := os.Chmod(sharedSock, 0o660); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.Chmod(sharedSock, 0o600) }()
		reg := NewCaptureRegistry()
		if err := reg.Publish(1, sharedChild.endpoint()); err != nil {
			t.Fatal(err)
		}
		assertNoFallbackDenied(t, reg, sharedSock, strconv.Itoa(sharedChild.pid))
	})

	t.Run("SymlinkGenDir", func(t *testing.T) {
		linkDir := filepath.Join(root, "link-dir")
		if err := os.Symlink(sharedDir, linkDir); err != nil {
			t.Fatal(err)
		}
		ep := sharedChild.endpoint()
		ep.SocketPath = filepath.Join(linkDir, "capture.sock")
		reg := NewCaptureRegistry()
		if err := reg.Publish(1, ep); err != nil {
			t.Fatal(err)
		}
		assertNoFallbackDenied(t, reg, ep.SocketPath, sharedDir)
	})

	t.Run("SymlinkSocket", func(t *testing.T) {
		genDir := makeGenDir(t, root, "sym-sock-dir", 0o700)
		linkSock := filepath.Join(genDir, "capture.sock")
		if err := os.Symlink(sharedSock, linkSock); err != nil {
			t.Fatal(err)
		}
		ep := sharedChild.endpoint()
		ep.SocketPath = linkSock
		reg := NewCaptureRegistry()
		if err := reg.Publish(1, ep); err != nil {
			t.Fatal(err)
		}
		assertNoFallbackDenied(t, reg, linkSock, sharedSock)
	})

	t.Run("UnsafeAncestor", func(t *testing.T) {
		if err := os.Chmod(parentDir, 0o777); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.Chmod(parentDir, 0o700) }()
		reg := NewCaptureRegistry()
		if err := reg.Publish(1, sharedChild.endpoint()); err != nil {
			t.Fatal(err)
		}
		assertNoFallbackDenied(t, reg, sharedSock, parentDir)
	})

	t.Run("WrongPeerPID", func(t *testing.T) {
		ep := sharedChild.endpoint()
		ep.PeerPID = os.Getpid() // distinct from sharedChild.pid
		reg := NewCaptureRegistry()
		if err := reg.Publish(1, ep); err != nil {
			t.Fatal(err)
		}
		if _, _, err := reg.Acquire(context.Background()); !errors.Is(err, ErrCapturePeerMismatch) {
			t.Fatalf("Acquire wrong PID = %v, want ErrCapturePeerMismatch", err)
		}
		assertNoFallbackDenied(t, reg, sharedSock, strconv.Itoa(sharedChild.pid), strconv.Itoa(ep.PeerPID))
	})

	t.Run("WrongPeerUID", func(t *testing.T) {
		ep := sharedChild.endpoint()
		ep.PeerUID = sharedChild.uid + 1
		reg := NewCaptureRegistry()
		if err := reg.Publish(1, ep); err != nil {
			t.Fatal(err)
		}
		if _, _, err := reg.Acquire(context.Background()); !errors.Is(err, ErrCapturePeerMismatch) {
			t.Fatalf("Acquire wrong UID = %v, want ErrCapturePeerMismatch", err)
		}
		assertNoFallbackDenied(t, reg, sharedSock, strconv.Itoa(int(ep.PeerUID)))
	})

	t.Run("NonSocketPath", func(t *testing.T) {
		genDir := makeGenDir(t, root, "non-sock", 0o700)
		regularFile := filepath.Join(genDir, "not-a-sock")
		if err := os.WriteFile(regularFile, []byte("plain"), 0o600); err != nil {
			t.Fatal(err)
		}
		exitCh := make(chan struct{})
		defer close(exitCh)
		reg := NewCaptureRegistry()
		if err := reg.Publish(1, CaptureEndpoint{
			SocketPath: regularFile,
			PeerUID:    uint32(os.Geteuid()),
			PeerPID:    os.Getpid(),
			ExitCh:     exitCh,
		}); err != nil {
			t.Fatal(err)
		}
		assertNoFallbackDenied(t, reg, regularFile)
	})

	t.Run("TCPAddressRejected", func(t *testing.T) {
		exitCh := make(chan struct{})
		defer close(exitCh)
		reg := NewCaptureRegistry()
		if err := reg.Publish(1, CaptureEndpoint{
			SocketPath: "127.0.0.1:5900",
			PeerUID:    uint32(os.Geteuid()),
			PeerPID:    os.Getpid(),
			ExitCh:     exitCh,
		}); err != nil {
			t.Fatal(err)
		}
		assertNoFallbackDenied(t, reg, "127.0.0.1:5900")
	})

	t.Run("RelativePathRejected", func(t *testing.T) {
		exitCh := make(chan struct{})
		defer close(exitCh)
		reg := NewCaptureRegistry()
		if err := reg.Publish(1, CaptureEndpoint{
			SocketPath: "./capture.sock",
			PeerUID:    uint32(os.Geteuid()),
			PeerPID:    os.Getpid(),
			ExitCh:     exitCh,
		}); err != nil {
			t.Fatal(err)
		}
		assertNoFallbackDenied(t, reg, "./capture.sock")
	})

	t.Run("AlreadySignaledChildExitDeniedBeforeRetireCallback", func(t *testing.T) {
		// Use a dedicated ExitCh that we close while keeping sharedChild alive,
		// and hold onRetireBeforeCallbacks so Retire has not run callbacks yet.
		exitCh := make(chan struct{})
		retireGate := make(chan struct{})
		ep := sharedChild.endpoint()
		ep.ExitCh = exitCh

		reg := NewCaptureRegistry()
		reg.onRetireBeforeCallbacks = func(uint64) { <-retireGate }
		if err := reg.Publish(1, ep); err != nil {
			t.Fatal(err)
		}
		// Close ExitCh: Acquire must immediately deny with ErrCaptureRetired
		// even before watchChildExit finishes calling Retire callbacks.
		close(exitCh)
		if _, _, err := reg.Acquire(context.Background()); !errors.Is(err, ErrCaptureRetired) {
			close(retireGate)
			t.Fatalf("Acquire after ExitCh closed = %v, want ErrCaptureRetired", err)
		}
		close(retireGate)
	})
}

// §3.3(a) + §04:09 #1: Retirement during peer verification AND after peer
// verification before pre-Accept recheck. Pending work is registered at
// snapshot before dial so Retire blocks until the pending dial settles.
func TestCaptureUnixRacePeerCheckVsRetire(t *testing.T) {
	t.Parallel()
	x := newWorld(t)
	root := protectedTestRoot(t)
	genDir := makeGenDir(t, root, "g1", 0o700)
	sockPath := filepath.Join(genDir, "capture.sock")
	child := spawnCaptureChild(t, sockPath, 0o600, 0x51)

	for _, tc := range []struct {
		name      string
		afterPeer bool
	}{
		{name: "RetireDuringPeerCheck", afterPeer: false},
		{name: "RetireBeforePreAcceptRecheck", afterPeer: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entered := make(chan struct{})
			release := make(chan struct{})
			reg := NewCaptureRegistry()
			hook := func(uint64) {
				close(entered)
				<-release
			}
			if tc.afterPeer {
				reg.onAfterPeerCheck = hook
			} else {
				reg.onBeforePeerCheck = hook
			}
			if err := reg.Publish(1, child.endpoint()); err != nil {
				t.Fatal(err)
			}

			g := newCaptureGuest(x, reg, nil)
			wel, _ := x.connect(g)

			openErrCh := make(chan error, 1)
			go func() {
				c := x.claims(wel, time.Minute)
				c.JTI, _ = grant.NewJTI()
				_, _, err := x.open(wel.GetSessionId(), conduitv1.StreamKind_STREAM_KIND_DESKTOP_WATCH, grant.DesktopWatchParams(), x.mint(c))
				openErrCh <- err
			}()

			// Wait until Acquire holds a pending slot and is paused at the barrier.
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("Acquire did not reach peer-check barrier")
			}

			retireDone := make(chan error, 1)
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				retireDone <- reg.Retire(ctx, 1)
			}()

			// Wait until Retire actually transitions gen-1 to draining.
			for !reg.isDrainingOrRetired(1) {
			}
			if err := reg.Publish(2, child.endpoint()); !errors.Is(err, ErrCaptureGenerationDraining) {
				t.Fatalf("Publish(2) during drain = %v, want ErrCaptureGenerationDraining", err)
			}
			select {
			case err := <-retireDone:
				t.Fatalf("Retire finished early while pending dial was still paused: %v", err)
			default:
			}

			// Release Acquire -> pre-Accept recheck denies -> pending slot released -> Retire completes.
			close(release)

			openErr := waitDone(t, openErrCh, "open watch")
			code, reason := closeCode(openErr)
			if code != conduit.CloseForbidden || reason != ReasonCaptureUnavail {
				t.Fatalf("open close = %d %q, want 4403 %s", code, reason, ReasonCaptureUnavail)
			}
			if err := waitDone(t, retireDone, "Retire"); err != nil {
				t.Fatalf("Retire: %v", err)
			}
			if g.OpenStreams() != 0 {
				t.Fatalf("open streams = %d, want 0", g.OpenStreams())
			}
		})
	}
}

// failingPendingStream is a conduit.PendingStream whose Accept fails.
type failingPendingStream struct {
	id        uint32
	acceptErr error
	rejected  bool
}

func (f *failingPendingStream) ID() uint32                      { return f.id }
func (f *failingPendingStream) Accept() (conduit.Stream, error) { return nil, f.acceptErr }
func (f *failingPendingStream) Reject(uint32, string) error {
	f.rejected = true
	return nil
}

// §3.3(b): Dial-return vs. ps.Accept() + failed Accept cleanup.
func TestCaptureUnixRaceDialReturnVsAccept(t *testing.T) {
	t.Parallel()
	x := newWorld(t)
	root := protectedTestRoot(t)
	genDir := makeGenDir(t, root, "g1", 0o700)
	sockPath := filepath.Join(genDir, "capture.sock")
	child := spawnCaptureChild(t, sockPath, 0o600, 0x52)

	t.Run("RetireBeforeAccept", func(t *testing.T) {
		reg := NewCaptureRegistry()
		if err := reg.Publish(1, child.endpoint()); err != nil {
			t.Fatal(err)
		}

		g := newCaptureGuest(x, reg, nil)
		entered := make(chan struct{})
		release := make(chan struct{})
		g.onBeforeAccept = func() {
			close(entered)
			<-release
		}
		wel, _ := x.connect(g)

		streamCh := make(chan conduit.Stream, 1)
		openErrCh := make(chan error, 1)
		go func() {
			c := x.claims(wel, time.Minute)
			c.JTI, _ = grant.NewJTI()
			st, _, err := x.open(wel.GetSessionId(), conduitv1.StreamKind_STREAM_KIND_DESKTOP_WATCH, grant.DesktopWatchParams(), x.mint(c))
			streamCh <- st
			openErrCh <- err
		}()

		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("did not reach before-Accept barrier")
		}

		retireDone := make(chan error, 1)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			retireDone <- reg.Retire(ctx, 1)
		}()

		// Wait until Retire has transitioned gen-1 to draining.
		for !reg.isDrainingOrRetired(1) {
		}

		close(release)
		openErr := waitDone(t, openErrCh, "open")
		st := <-streamCh
		if openErr != nil {
			code, reason := closeCode(openErr)
			if code != conduit.CloseForbidden || reason != ReasonCaptureUnavail {
				t.Fatalf("open close = %d %q, want 4403 %s", code, reason, ReasonCaptureUnavail)
			}
		} else {
			code, reason := closeCode(readClosed(t, st))
			if code != conduit.CloseForbidden || reason != ReasonCaptureUnavail {
				t.Fatalf("accepted stream close = %d %q, want 4403 %s", code, reason, ReasonCaptureUnavail)
			}
		}
		if err := waitDone(t, retireDone, "Retire"); err != nil {
			t.Fatalf("Retire: %v", err)
		}
		if g.OpenStreams() != 0 {
			t.Fatalf("open streams = %d, want 0", g.OpenStreams())
		}
	})

	t.Run("FailedAcceptReleasesPendingSlot", func(t *testing.T) {
		reg := NewCaptureRegistry()
		if err := reg.Publish(1, child.endpoint()); err != nil {
			t.Fatal(err)
		}

		g := newCaptureGuest(x, reg, nil)
		wantErr := errors.New("synthetic accept failure")
		handlerErrCh := make(chan error, 1)
		cfg := g.Configure(conduit.Config{})
		cfg.StreamHandler = conduit.StreamHandlerFunc(func(ctx context.Context, open *conduitv1.StreamOpen, ps conduit.PendingStream) error {
			err := g.HandleStreamOpen(ctx, open, &failingPendingStream{id: ps.ID(), acceptErr: wantErr})
			handlerErrCh <- err
			_ = ps.Reject(conduit.CloseForbidden, ReasonCaptureUnavail)
			return nil
		})
		_, wel := x.node.MustDial("guest", Hello(testAlloc, testInc), cfg)

		c := x.claims(wel, time.Minute)
		c.JTI, _ = grant.NewJTI()
		_, _, _ = x.open(wel.GetSessionId(), conduitv1.StreamKind_STREAM_KIND_DESKTOP_WATCH, grant.DesktopWatchParams(), x.mint(c))

		if err := waitDone(t, handlerErrCh, "HandleStreamOpen"); !errors.Is(err, wantErr) {
			t.Fatalf("HandleStreamOpen = %v, want %v", err, wantErr)
		}

		// Pending slot MUST have been released so Retire completes immediately.
		rctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := reg.Retire(rctx, 1); err != nil {
			t.Fatalf("Retire after failed Accept: %v", err)
		}
	})
}

// §3.3(c): Dual-ordering between ps.Accept() and atomic Bind + g.streams tracking.
func TestCaptureUnixRaceAcceptVsAtomicBind(t *testing.T) {
	t.Parallel()
	x := newWorld(t)
	root := protectedTestRoot(t)
	genDir := makeGenDir(t, root, "g1", 0o700)
	sockPath := filepath.Join(genDir, "capture.sock")
	child := spawnCaptureChild(t, sockPath, 0o600, 0x53)

	t.Run("RetireWinsBeforeAtomicBind", func(t *testing.T) {
		reg := NewCaptureRegistry()
		if err := reg.Publish(1, child.endpoint()); err != nil {
			t.Fatal(err)
		}

		g := newCaptureGuest(x, reg, nil)
		entered := make(chan struct{})
		release := make(chan struct{})
		g.onAfterAcceptBeforeBind = func() {
			close(entered)
			<-release
		}
		wel, _ := x.connect(g)

		stCh := make(chan conduit.Stream, 1)
		errCh := make(chan error, 1)
		go func() {
			c := x.claims(wel, time.Minute)
			c.JTI, _ = grant.NewJTI()
			st, _, err := x.open(wel.GetSessionId(), conduitv1.StreamKind_STREAM_KIND_DESKTOP_WATCH, grant.DesktopWatchParams(), x.mint(c))
			stCh <- st
			errCh <- err
		}()

		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("did not reach after-Accept barrier")
		}

		retireDone := make(chan error, 1)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			retireDone <- reg.Retire(ctx, 1)
		}()

		for !reg.isDrainingOrRetired(1) {
		}
		close(release)

		if err := waitDone(t, errCh, "open"); err != nil {
			t.Fatalf("expected Accept to have succeeded before Bind denial, got open err: %v", err)
		}
		st := <-stCh
		code, reason := closeCode(readClosed(t, st))
		if code != conduit.CloseForbidden || reason != ReasonCaptureUnavail {
			t.Fatalf("close = %d %q, want 4403 %s", code, reason, ReasonCaptureUnavail)
		}
		if err := waitDone(t, retireDone, "Retire"); err != nil {
			t.Fatalf("Retire: %v", err)
		}
		if g.OpenStreams() != 0 {
			t.Fatalf("open streams = %d, want 0", g.OpenStreams())
		}
	})

	t.Run("AtomicBindWinsBeforeRetire", func(t *testing.T) {
		reg := NewCaptureRegistry()
		if err := reg.Publish(1, child.endpoint()); err != nil {
			t.Fatal(err)
		}

		g := newCaptureGuest(x, reg, nil)
		wel, _ := x.connect(g)

		v, _, _ := x.openRunning(wel, time.Minute)
		if g.OpenStreams() != 1 {
			t.Fatalf("open streams = %d, want 1", g.OpenStreams())
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := reg.Retire(ctx, 1); err != nil {
			t.Fatalf("Retire: %v", err)
		}
		code, reason := closeCode(readClosed(t, v.st))
		if code != conduit.CloseForbidden || reason != ReasonCaptureUnavail {
			t.Fatalf("close = %d %q, want 4403 %s", code, reason, ReasonCaptureUnavail)
		}
		if g.OpenStreams() != 0 {
			t.Fatalf("open streams = %d, want 0", g.OpenStreams())
		}
	})
}

// blockingStream is a minimal conduit.Stream for deterministic blocked-write tests.
type blockingStream struct {
	id           uint32
	readCh       chan []byte
	writeEntered chan struct{}
	writeBlock   chan struct{}
	blockOnCall  int32
	writeCalls   atomic.Int32
	closed       chan struct{}
	closeOnce    sync.Once
	closeCode    atomic.Uint32
}

func newBlockingStream(blockOnCall int32) *blockingStream {
	return &blockingStream{
		id:           1,
		readCh:       make(chan []byte, 4),
		writeEntered: make(chan struct{}, 4),
		writeBlock:   make(chan struct{}),
		blockOnCall:  blockOnCall,
		closed:       make(chan struct{}),
	}
}

func (s *blockingStream) ID() uint32 { return s.id }
func (s *blockingStream) Read(p []byte) (int, error) {
	select {
	case b := <-s.readCh:
		return copy(p, b), nil
	case <-s.closed:
		return 0, io.EOF
	}
}
func (s *blockingStream) Write(p []byte) (int, error) {
	n := s.writeCalls.Add(1)
	if n == s.blockOnCall {
		s.writeEntered <- struct{}{}
		select {
		case <-s.writeBlock:
		case <-s.closed:
			return 0, io.ErrClosedPipe
		}
	}
	select {
	case <-s.closed:
		return 0, io.ErrClosedPipe
	default:
		return len(p), nil
	}
}
func (s *blockingStream) Close() error {
	s.closeOnce.Do(func() { close(s.closed) })
	return nil
}
func (s *blockingStream) CloseWithCode(code uint32, _ string) error {
	s.closeCode.Store(code)
	return s.Close()
}
func (s *blockingStream) Resize(uint16, uint16) error { return nil }

type blockingCapture struct {
	readCh       chan []byte
	writeEntered chan struct{}
	writeBlock   chan struct{}
	blockOnCall  int32
	writeCalls   atomic.Int32
	closed       chan struct{}
	closeOnce    sync.Once
	stallClose   chan struct{}
}

func newBlockingCapture(blockOnCall int32) *blockingCapture {
	return &blockingCapture{
		readCh:       make(chan []byte, 4),
		writeEntered: make(chan struct{}, 4),
		writeBlock:   make(chan struct{}),
		blockOnCall:  blockOnCall,
		closed:       make(chan struct{}),
	}
}

func (c *blockingCapture) Read(p []byte) (int, error) {
	select {
	case b := <-c.readCh:
		return copy(p, b), nil
	case <-c.closed:
		return 0, io.EOF
	}
}
func (c *blockingCapture) Write(p []byte) (int, error) {
	n := c.writeCalls.Add(1)
	if n == c.blockOnCall {
		c.writeEntered <- struct{}{}
		select {
		case <-c.writeBlock:
		case <-c.closed:
			return 0, io.ErrClosedPipe
		}
	}
	select {
	case <-c.closed:
		return 0, io.ErrClosedPipe
	default:
		return len(p), nil
	}
}
func (c *blockingCapture) Close() error {
	if c.stallClose != nil {
		<-c.stallClose
	}
	c.closeOnce.Do(func() { close(c.closed) })
	return nil
}

type countingLease struct {
	CaptureLease
	begins atomic.Int32
	ends   atomic.Int32
}

func (c *countingLease) BeginWrite() bool {
	if !c.CaptureLease.BeginWrite() {
		return false
	}
	c.begins.Add(1)
	return true
}

func (c *countingLease) EndWrite() {
	c.ends.Add(1)
	c.CaptureLease.EndWrite()
}

// §3.3(d) + §04:09 #3: Blocked writes in BOTH directions (capture->viewer in
// copyGated AND viewer->capture filtered request in pipe) vs. retirement, plus
// proof that each write ends its reservation per write (not once per stream).
func TestCaptureUnixRaceWritesVsRetireBothDirections(t *testing.T) {
	t.Parallel()
	root := protectedTestRoot(t)
	genDir := makeGenDir(t, root, "g1", 0o700)
	sockPath := filepath.Join(genDir, "capture.sock")
	child := spawnCaptureChild(t, sockPath, 0o600, 0x61)

	t.Run("BlockedCaptureToViewerWriteAndPerWriteEnd", func(t *testing.T) {
		reg := NewCaptureRegistry()
		if err := reg.Publish(1, child.endpoint()); err != nil {
			t.Fatal(err)
		}
		realConn, rawLease, err := reg.Acquire(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		_ = realConn.Close()
		lease := &countingLease{CaptureLease: rawLease}

		viewerSt := newBlockingStream(2) // 1st write succeeds, 2nd blocks!
		capConn := newBlockingCapture(0)
		clk := clock.NewFake(time.Now().Truncate(time.Second))
		gt := newGate(clk, viewerSt, capConn, lease)
		gt.setUntil(clk.Now().Add(time.Minute))

		if err := lease.Bind(func() {
			gt.shut(conduit.CloseForbidden, ReasonCaptureUnavail)
		}); err != nil {
			t.Fatal(err)
		}

		pipeDone := make(chan struct{})
		go func() {
			_ = pipe(gt, viewerSt, capConn, &ClientFilter{})
			lease.Release()
			close(pipeDone)
		}()

		// 1st frame write completes and MUST immediately call EndWrite() (per-write!).
		capConn.readCh <- []byte("frame-1")
		// 2nd frame write enters Write and blocks on writeBlock/closed.
		capConn.readCh <- []byte("frame-2")

		select {
		case <-viewerSt.writeEntered:
		case <-time.After(5 * time.Second):
			t.Fatal("viewer Write did not block on 2nd frame")
		}
		// At this exact moment: write 1 began & ended, write 2 began and is in flight.
		if gotB, gotE := lease.begins.Load(), lease.ends.Load(); gotB != 2 || gotE != 1 {
			t.Fatalf("per-write reservations during 2nd write: begins=%d ends=%d, want 2 and 1", gotB, gotE)
		}

		retireDone := make(chan error, 1)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			retireDone <- reg.Retire(ctx, 1)
		}()

		if err := waitDone(t, retireDone, "Retire"); err != nil {
			t.Fatalf("Retire: %v", err)
		}
		<-pipeDone

		// All write reservations ended, and no post-retirement write can be admitted.
		if gotB, gotE := lease.begins.Load(), lease.ends.Load(); gotB != gotE {
			t.Fatalf("unbalanced write reservations: begins=%d ends=%d", gotB, gotE)
		}
		if lease.BeginWrite() {
			lease.EndWrite()
			t.Fatal("BeginWrite succeeded after retirement")
		}
	})

	t.Run("BlockedViewerToCaptureFilteredWrite", func(t *testing.T) {
		reg := NewCaptureRegistry()
		if err := reg.Publish(1, child.endpoint()); err != nil {
			t.Fatal(err)
		}
		realConn, rawLease, err := reg.Acquire(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		_ = realConn.Close()
		lease := &countingLease{CaptureLease: rawLease}

		viewerSt := newBlockingStream(0)
		capConn := newBlockingCapture(2) // 1st handshake write succeeds, 2nd blocks!
		clk := clock.NewFake(time.Now().Truncate(time.Second))
		gt := newGate(clk, viewerSt, capConn, lease)
		gt.setUntil(clk.Now().Add(time.Minute))

		if err := lease.Bind(func() {
			gt.shut(conduit.CloseForbidden, ReasonCaptureUnavail)
		}); err != nil {
			t.Fatal(err)
		}

		pipeDone := make(chan struct{})
		go func() {
			_ = pipe(gt, viewerSt, capConn, &ClientFilter{})
			lease.Release()
			close(pipeDone)
		}()

		// 1st viewer->capture write: RFB handshake (succeeds and calls EndWrite).
		viewerSt.readCh <- cat([]byte("RFB 003.008\n"), []byte{1, 0})
		// 2nd viewer->capture write: filtered FramebufferUpdateRequest (blocks in capture.Write).
		viewerSt.readCh <- fbUpdateRequest(false)

		select {
		case <-capConn.writeEntered:
		case <-time.After(5 * time.Second):
			t.Fatal("capture Write did not block on 2nd filtered request")
		}
		if gotB, gotE := lease.begins.Load(), lease.ends.Load(); gotB != 2 || gotE != 1 {
			t.Fatalf("per-write reservations during 2nd capture write: begins=%d ends=%d, want 2 and 1", gotB, gotE)
		}

		retireDone := make(chan error, 1)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			retireDone <- reg.Retire(ctx, 1)
		}()

		if err := waitDone(t, retireDone, "Retire"); err != nil {
			t.Fatalf("Retire: %v", err)
		}
		<-pipeDone

		if gotB, gotE := lease.begins.Load(), lease.ends.Load(); gotB != gotE {
			t.Fatalf("unbalanced write reservations: begins=%d ends=%d", gotB, gotE)
		}
		if lease.BeginWrite() {
			lease.EndWrite()
			t.Fatal("BeginWrite succeeded after retirement")
		}
	})
}

// §3.3(e): Dual-ordering Renew vs. Retire (re-verify under Guest.mu -> reg.mu).
func TestCaptureUnixRaceRenewVsRetire(t *testing.T) {
	t.Parallel()
	x := newWorld(t)
	root := protectedTestRoot(t)
	genDir := makeGenDir(t, root, "g1", 0o700)
	sockPath := filepath.Join(genDir, "capture.sock")
	child := spawnCaptureChild(t, sockPath, 0o600, 0x71)

	t.Run("RetireWinsDuringRenewVerification", func(t *testing.T) {
		reg := NewCaptureRegistry()
		if err := reg.Publish(1, child.endpoint()); err != nil {
			t.Fatal(err)
		}

		g := newCaptureGuest(x, reg, nil)
		entered := make(chan struct{})
		release := make(chan struct{})
		g.onRenewAfterVerifyBeforeCommit = func() {
			close(entered)
			<-release
		}
		wel, rs := x.connect(g)
		v, ids, open := x.openRunning(wel, time.Minute)

		x.clk.Advance(30 * time.Second)
		if err := rs.RefreshAuth(x.renewal(open, ids.StreamID, x.clk.Now().Add(time.Minute)), ids.StreamID); err != nil {
			t.Fatal(err)
		}

		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("Renew did not reach post-verify barrier")
		}

		// Retire wins while Renew is paused before commit.
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := reg.Retire(ctx, 1); err != nil {
			t.Fatalf("Retire: %v", err)
		}
		close(release)

		r := x.waitRenewal()
		if r.err == nil {
			t.Fatal("expected Renew to be refused after generation retired")
		}
		code, reason := closeCode(readClosed(t, v.st))
		if code != conduit.CloseForbidden || reason != ReasonCaptureUnavail {
			t.Fatalf("close = %d %q, want 4403 %s", code, reason, ReasonCaptureUnavail)
		}
	})

	t.Run("RenewCommitsBeforeRetire", func(t *testing.T) {
		reg := NewCaptureRegistry()
		if err := reg.Publish(1, child.endpoint()); err != nil {
			t.Fatal(err)
		}

		g := newCaptureGuest(x, reg, nil)
		wel, rs := x.connect(g)
		v, ids, open := x.openRunning(wel, time.Minute)

		x.clk.Advance(30 * time.Second)
		if err := rs.RefreshAuth(x.renewal(open, ids.StreamID, x.clk.Now().Add(time.Minute)), ids.StreamID); err != nil {
			t.Fatal(err)
		}
		if r := x.waitRenewal(); r.err != nil {
			t.Fatalf("Renew before Retire failed: %v", r.err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := reg.Retire(ctx, 1); err != nil {
			t.Fatalf("Retire: %v", err)
		}
		code, reason := closeCode(readClosed(t, v.st))
		if code != conduit.CloseForbidden || reason != ReasonCaptureUnavail {
			t.Fatalf("close = %d %q, want 4403 %s", code, reason, ReasonCaptureUnavail)
		}
		if g.OpenStreams() != 0 {
			t.Fatalf("open streams = %d, want 0", g.OpenStreams())
		}
	})
}

// §3.3(f): Concurrent deadline expiry vs. retirement (pointer-identity guards).
func TestCaptureUnixRaceDeadlineExpiryVsRetire(t *testing.T) {
	t.Parallel()
	root := protectedTestRoot(t)
	genDir := makeGenDir(t, root, "g1", 0o700)
	sockPath := filepath.Join(genDir, "capture.sock")
	child := spawnCaptureChild(t, sockPath, 0o600, 0x73)

	reg := NewCaptureRegistry()
	if err := reg.Publish(1, child.endpoint()); err != nil {
		t.Fatal(err)
	}

	x := newWorld(t)
	g := newCaptureGuest(x, reg, nil)
	wel, _ := x.connect(g)
	v, _, _ := x.openRunning(wel, time.Minute)

	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	retireErrCh := make(chan error, 1)
	go func() {
		defer wg.Done()
		<-start
		x.clk.Advance(time.Minute)
	}()
	go func() {
		defer wg.Done()
		<-start
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		retireErrCh <- reg.Retire(ctx, 1)
	}()
	close(start)
	wg.Wait()

	if err := <-retireErrCh; err != nil {
		t.Fatalf("Retire: %v", err)
	}
	code, reason := closeCode(readClosed(t, v.st))
	validExpiry := code == conduit.CloseUnauthenticated && reason == ReasonExpired
	validRetire := code == conduit.CloseForbidden && reason == ReasonCaptureUnavail
	if !validExpiry && !validRetire {
		t.Fatalf("close = %d %q, want either 4401 %s or 4403 %s", code, reason, ReasonExpired, ReasonCaptureUnavail)
	}
	if g.OpenStreams() != 0 {
		t.Fatalf("open streams = %d, want 0", g.OpenStreams())
	}
}

// §3.4(a): Live child exit without any further dial triggers automatic
// retirement and active stream teardown.
func TestCaptureUnixChildExitAutoRetiresWithoutDial(t *testing.T) {
	t.Parallel()
	root := protectedTestRoot(t)
	genDir1 := makeGenDir(t, root, "g1", 0o700)
	sock1 := filepath.Join(genDir1, "capture.sock")
	child1 := spawnCaptureChild(t, sock1, 0o600, 0x81)

	reg := NewCaptureRegistry()
	if err := reg.Publish(1, child1.endpoint()); err != nil {
		t.Fatal(err)
	}

	x := newWorld(t)
	g := newCaptureGuest(x, reg, nil)
	wel, _ := x.connect(g)
	v, _, _ := x.openRunning(wel, time.Minute)

	// Kill child with NO further dial.
	child1.kill()

	code, reason := closeCode(readClosed(t, v.st))
	if code != conduit.CloseForbidden || reason != ReasonCaptureUnavail {
		t.Fatalf("close after child exit = %d %q, want 4403 %s", code, reason, ReasonCaptureUnavail)
	}

	// Confirm automatic retirement completes cleanly and allows gen-2.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := reg.Retire(ctx, 1); err != nil {
		t.Fatalf("Retire(1) after child exit: %v", err)
	}
	if g.OpenStreams() != 0 {
		t.Fatalf("open streams = %d, want 0", g.OpenStreams())
	}

	genDir2 := makeGenDir(t, root, "g2", 0o700)
	sock2 := filepath.Join(genDir2, "capture.sock")
	child2 := spawnCaptureChild(t, sock2, 0o600, 0x82)
	if err := reg.Publish(2, child2.endpoint()); err != nil {
		t.Fatalf("Publish(2) after auto-retire: %v", err)
	}
}

// §3.4(b): Publication during drain is rejected, and a stalled Close fails
// Retire boundedly while keeping the generation in draining.
func TestCaptureUnixPublishBlockedDuringDrainAndBoundedFailure(t *testing.T) {
	t.Parallel()
	root := protectedTestRoot(t)
	genDir1 := makeGenDir(t, root, "g1", 0o700)
	sock1 := filepath.Join(genDir1, "capture.sock")
	child1 := spawnCaptureChild(t, sock1, 0o600, 0x91)

	reg := NewCaptureRegistry()
	if err := reg.Publish(1, child1.endpoint()); err != nil {
		t.Fatal(err)
	}
	realConn, lease, err := reg.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	_ = realConn.Close()

	// Stall the retirement close callback to force bounded Retire failure.
	stallClose := make(chan struct{})
	capConn := newBlockingCapture(0)
	capConn.stallClose = stallClose
	viewerSt := newBlockingStream(0)
	clk := clock.NewFake(time.Now().Truncate(time.Second))
	gt := newGate(clk, viewerSt, capConn, lease)
	gt.setUntil(clk.Now().Add(time.Minute))

	if err := lease.Bind(func() {
		gt.shut(conduit.CloseForbidden, ReasonCaptureUnavail)
	}); err != nil {
		t.Fatal(err)
	}

	pipeDone := make(chan struct{})
	go func() {
		_ = pipe(gt, viewerSt, capConn, &ClientFilter{})
		lease.Release()
		close(pipeDone)
	}()

	// Bounded Retire with a cancelled/short deadline fails with ErrCaptureDrainTimeout.
	shortCtx, shortCancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer shortCancel()
	if err := reg.Retire(shortCtx, 1); !errors.Is(err, ErrCaptureDrainTimeout) {
		close(stallClose)
		t.Fatalf("stalled Retire = %v, want ErrCaptureDrainTimeout", err)
	}

	// While gen-1 remains in draining, Publish(2) MUST fail and Acquire MUST deny.
	if err := reg.Publish(2, child1.endpoint()); !errors.Is(err, ErrCaptureGenerationDraining) {
		close(stallClose)
		t.Fatalf("Publish(2) while gen-1 draining = %v, want ErrCaptureGenerationDraining", err)
	}
	if _, _, err := reg.Acquire(context.Background()); !errors.Is(err, ErrCaptureRetired) {
		close(stallClose)
		t.Fatalf("Acquire while gen-1 draining = %v, want ErrCaptureRetired", err)
	}

	// Unblock stalled Close -> drain finishes -> Retire(1) and Publish(2) succeed.
	close(stallClose)
	<-pipeDone
	okCtx, okCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer okCancel()
	if err := reg.Retire(okCtx, 1); err != nil {
		t.Fatalf("Retire(1) after unblock: %v", err)
	}
	if err := reg.Publish(2, child1.endpoint()); err != nil {
		t.Fatalf("Publish(2) after drain: %v", err)
	}
}

// §3.4(c): Clean drain of gen-1 -> Publish(gen-2) -> fresh authorization & frames;
// delayed gen-1 cleanup does not disturb gen-2.
func TestCaptureUnixMultiGenerationAndDelayedCleanup(t *testing.T) {
	t.Parallel()
	root := protectedTestRoot(t)
	genDir1 := makeGenDir(t, root, "g1", 0o700)
	sock1 := filepath.Join(genDir1, "capture.sock")
	child1 := spawnCaptureChild(t, sock1, 0o600, 0x11)

	reg := NewCaptureRegistry()
	if err := reg.Publish(1, child1.endpoint()); err != nil {
		t.Fatal(err)
	}

	x := newWorld(t)
	g := newCaptureGuest(x, reg, nil)
	wel, _ := x.connect(g)

	v1, _, _ := x.openRunning(wel, time.Minute)
	v1.write(fbUpdateRequest(true))
	if m := v1.frame(); m != 0x11 {
		t.Fatalf("gen-1 frame marker = %x, want 11", m)
	}

	// Grab a gen-1 lease directly to exercise delayed duplicate Release() after gen-2 is live.
	conn1, lease1, err := reg.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	_ = conn1.Close()
	lease1.Release()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := reg.Retire(ctx, 1); err != nil {
		t.Fatalf("Retire(1): %v", err)
	}
	if code, reason := closeCode(readClosed(t, v1.st)); code != conduit.CloseForbidden || reason != ReasonCaptureUnavail {
		t.Fatalf("gen-1 close = %d %q, want 4403 %s", code, reason, ReasonCaptureUnavail)
	}

	// Non-monotonic generation IDs are rejected.
	genDir2 := makeGenDir(t, root, "g2", 0o700)
	sock2 := filepath.Join(genDir2, "capture.sock")
	child2 := spawnCaptureChild(t, sock2, 0o600, 0x22)
	if err := reg.Publish(1, child2.endpoint()); !errors.Is(err, ErrCaptureGenerationOrder) {
		t.Fatalf("Publish(1) duplicate = %v, want ErrCaptureGenerationOrder", err)
	}

	// Publish gen-2 and open fresh stream.
	if err := reg.Publish(2, child2.endpoint()); err != nil {
		t.Fatalf("Publish(2): %v", err)
	}
	v2, _, _ := x.openRunning(wel, time.Minute)
	v2.write(fbUpdateRequest(true))
	if m := v2.frame(); m != 0x22 {
		t.Fatalf("gen-2 frame marker = %x, want 22", m)
	}

	// Delayed gen-1 cleanup (duplicate Release + duplicate Retire(1) + child1 kill)
	// MUST NOT disturb live gen-2.
	lease1.Release()
	if err := reg.Retire(ctx, 1); err != nil {
		t.Fatalf("delayed Retire(1): %v", err)
	}
	child1.kill()

	v2.write(fbUpdateRequest(true))
	if m := v2.frame(); m != 0x22 {
		t.Fatalf("gen-2 frame after delayed gen-1 cleanup = %x, want 22", m)
	}
	if g.OpenStreams() != 1 {
		t.Fatalf("open streams = %d, want 1", g.OpenStreams())
	}
}

// §3.4(d): Independent single-stream failure (RFB denial and viewer close)
// leaves sibling viewers on the same live generation intact.
func TestCaptureUnixSiblingIsolation(t *testing.T) {
	t.Parallel()
	root := protectedTestRoot(t)
	genDir := makeGenDir(t, root, "g1", 0o700)
	sockPath := filepath.Join(genDir, "capture.sock")
	child := spawnCaptureChild(t, sockPath, 0o600, 0x33)

	reg := NewCaptureRegistry()
	if err := reg.Publish(1, child.endpoint()); err != nil {
		t.Fatal(err)
	}

	x := newWorld(t)
	g := newCaptureGuest(x, reg, nil)
	wel, _ := x.connect(g)

	v1, _, _ := x.openRunning(wel, time.Minute)
	v2, _, _ := x.openRunning(wel, time.Minute)
	v3, _, _ := x.openRunning(wel, time.Minute)

	// v1 triggers an RFB protocol denial (unknown client message type 127).
	v1.write([]byte{127, 0, 0, 0})
	if code, reason := closeCode(readClosed(t, v1.st)); code != conduit.CloseForbidden || reason != ReasonWatchOnly {
		t.Fatalf("v1 close = %d %q, want 4403 %s", code, reason, ReasonWatchOnly)
	}

	// v3 closes normally from viewer side.
	_ = v3.st.Close()

	// Sibling v2 on the same live generation stays completely healthy.
	v2.write(fbUpdateRequest(true))
	if m := v2.frame(); m != 0x33 {
		t.Fatalf("sibling v2 frame marker = %x, want 33", m)
	}

	// Clean retirement tears down v2.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := reg.Retire(ctx, 1); err != nil {
		t.Fatalf("Retire: %v", err)
	}
	if code, reason := closeCode(readClosed(t, v2.st)); code != conduit.CloseForbidden || reason != ReasonCaptureUnavail {
		t.Fatalf("v2 close = %d %q, want 4403 %s", code, reason, ReasonCaptureUnavail)
	}
	if g.OpenStreams() != 0 {
		t.Fatalf("open streams = %d, want 0", g.OpenStreams())
	}
}

// delayedTimerClock is a deterministic clock.Clock whose time can advance
// without immediately running due timer callbacks (modeling delayed timer
// dispatch or an expire callback waiting on Guest.mu).
type delayedTimerClock struct {
	mu       sync.Mutex
	now      time.Time
	armCount int
	timers   []*delayedTimer
}

type delayedTimer struct {
	c       *delayedTimerClock
	at      time.Time
	f       func()
	stopped bool
	fired   bool
}

func newDelayedTimerClock(t time.Time) *delayedTimerClock {
	return &delayedTimerClock{now: t}
}

func (c *delayedTimerClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *delayedTimerClock) AfterFunc(d time.Duration, f func()) clock.Timer {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.armCount++
	tm := &delayedTimer{c: c, at: c.now.Add(d), f: f}
	c.timers = append(c.timers, tm)
	return tm
}

func (t *delayedTimer) Stop() bool {
	t.c.mu.Lock()
	defer t.c.mu.Unlock()
	if t.stopped || t.fired {
		return false
	}
	t.stopped = true
	return true
}

func (c *delayedTimerClock) SetNow(t time.Time) {
	c.mu.Lock()
	c.now = t
	c.mu.Unlock()
}

func (c *delayedTimerClock) ArmCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.armCount
}

// FireDue runs all unstopped timers whose deadline is <= now.
func (c *delayedTimerClock) FireDue() {
	for {
		c.mu.Lock()
		var due []*delayedTimer
		for _, tm := range c.timers {
			if !tm.stopped && !tm.fired && !tm.at.After(c.now) {
				tm.fired = true
				due = append(due, tm)
			}
		}
		c.mu.Unlock()
		if len(due) == 0 {
			return
		}
		for _, tm := range due {
			tm.f()
		}
	}
}

// commitHookSource wraps a CaptureSource so tests can deterministically advance
// a delayedTimerClock after CredentialExpiry has returned and right before
// lease.Commit acquires reg.mu.
type commitHookSource struct {
	inner        CaptureSource
	beforeCommit func()
}

func (s *commitHookSource) Acquire(ctx context.Context) (io.ReadWriteCloser, CaptureLease, error) {
	conn, lease, err := s.inner.Acquire(ctx)
	if err != nil {
		return nil, nil, err
	}
	return conn, &commitHookLease{CaptureLease: lease, beforeCommit: s.beforeCommit}, nil
}

type commitHookLease struct {
	CaptureLease
	beforeCommit func()
}

func (l *commitHookLease) Commit(fn func()) error {
	if l.beforeCommit != nil {
		l.beforeCommit()
	}
	return l.CaptureLease.Commit(fn)
}

func snapshotStreamDeadlines(t *testing.T, g *Guest, wel *conduitv1.Welcome, streamID uint32) (grantUntil, until time.Time, gateUntil int64) {
	t.Helper()
	k := streamKey{wel.GetSessionId(), wel.GetConnectionEpoch(), streamID}
	g.mu.Lock()
	defer g.mu.Unlock()
	ws := g.streams[k]
	if ws == nil {
		t.Fatal("expected stream to still be tracked before delayed timer fires")
	}
	return ws.grantUntil, ws.until, ws.gate.until.Load()
}

func mintRenewalAt(t *testing.T, signer *grant.Signer, open grant.Claims, streamID uint32, now, until time.Time) []byte {
	t.Helper()
	tok, err := grant.MintRenewal(signer, grant.RenewalClaims{
		Issuer:     open.Issuer,
		Subject:    open.Subject,
		ProjectID:  open.ProjectID,
		Target:     open.Target,
		Stream:     open.Stream,
		Via:        open.Via,
		StreamID:   streamID,
		OpenJTI:    open.JTI,
		AuthzUntil: until,
		NotBefore:  now,
		Expiry:     now.Add(30 * time.Second),
	})
	if err != nil {
		t.Fatalf("mint renewal: %v", err)
	}
	return tok
}

// R2 Scenario 1: Leased path (CaptureSource != nil) — fake clock advances to
// or past ws.until AFTER credential sampling while waiting for leased Commit.
// Renew must reject with ErrUntracked, leave deadlines/timer/gate unchanged,
// and prevent stream revival or post-cutoff traffic.
func TestCaptureUnixRenewCutoffLeasedDelayedTimer(t *testing.T) {
	t.Parallel()
	x := newWorld(t)
	root := protectedTestRoot(t)
	genDir := makeGenDir(t, root, "g1", 0o700)
	sockPath := filepath.Join(genDir, "capture.sock")
	child := spawnCaptureChild(t, sockPath, 0o600, 0xa1)

	for _, tc := range []struct {
		name  string
		delta time.Duration
	}{
		{name: "EqualCutoff", delta: 0},
		{name: "PastCutoff", delta: time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t0 := x.clk.Now()
			dclk := newDelayedTimerClock(t0)

			reg := NewCaptureRegistry()
			if err := reg.Publish(1, child.endpoint()); err != nil {
				t.Fatal(err)
			}

			var advanceOnCommit atomic.Bool
			var oldCutoff time.Time
			src := &commitHookSource{
				inner: reg,
				beforeCommit: func() {
					if advanceOnCommit.Load() {
						dclk.SetNow(oldCutoff.Add(tc.delta))
					}
				},
			}

			g := newCaptureGuest(x, reg, nil)
			g.CaptureSource = src
			g.Clock = dclk
			g.Replay = grant.NewMemoryReplayCache(dclk.Now, 0)
			g.CredentialExpiry = func() time.Time { return t0.Add(10 * time.Minute) }

			wel, rs := x.connect(g)
			v, ids, open := x.openRunning(wel, time.Minute)

			grantBefore, untilBefore, gateBefore := snapshotStreamDeadlines(t, g, wel, ids.StreamID)
			armsBefore := dclk.ArmCount()
			oldCutoff = untilBefore

			// Advance to 30s (still well before oldCutoff), then arm the commit-time
			// cutoff jump so CredentialExpiry runs at t0+30s while Commit sees >= oldCutoff.
			dclk.SetNow(t0.Add(30 * time.Second))
			advanceOnCommit.Store(true)

			tok := mintRenewalAt(t, x.signer, open, ids.StreamID, dclk.Now(), t0.Add(90*time.Second))
			if err := rs.RefreshAuth(tok, ids.StreamID); err != nil {
				t.Fatalf("RefreshAuth: %v", err)
			}
			r := x.waitRenewal()
			if !errors.Is(r.err, ErrUntracked) || !r.until.IsZero() {
				t.Fatalf("leased Renew at cutoff+%v = (zero=%v, err=%v), want (zero=true, ErrUntracked)", tc.delta, r.until.IsZero(), r.err)
			}

			// Verify deadlines, gate, and timer were not mutated.
			grantAfter, untilAfter, gateAfter := snapshotStreamDeadlines(t, g, wel, ids.StreamID)
			if !grantAfter.Equal(grantBefore) || !untilAfter.Equal(untilBefore) || gateAfter != gateBefore {
				t.Fatalf("stream deadlines mutated on rejected renewal: grant=%v->%v until=%v->%v gate=%d->%d",
					grantBefore, grantAfter, untilBefore, untilAfter, gateBefore, gateAfter)
			}
			if gotArms := dclk.ArmCount(); gotArms != armsBefore {
				t.Fatalf("timer re-armed on rejected renewal: arms=%d, want %d", gotArms, armsBefore)
			}

			// Fire the delayed expiry timer and confirm the stream closes with 4401 authz_expired
			// and no traffic is admitted after cutoff.
			dclk.FireDue()
			code, reason := closeCode(readClosed(t, v.st))
			if code != conduit.CloseUnauthenticated || reason != ReasonExpired {
				t.Fatalf("close after delayed timer = %d %q, want 4401 %s", code, reason, ReasonExpired)
			}
			if g.OpenStreams() != 0 {
				t.Fatalf("open streams = %d, want 0", g.OpenStreams())
			}

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := reg.Retire(ctx, 1); err != nil {
				t.Fatalf("Retire: %v", err)
			}
		})
	}
}

// R2 Scenario 2: Nil-lease path (CaptureSource == nil) — fake clock advances to
// or past ws.until DURING CredentialExpiry sampling. Renew must reject with
// ErrUntracked, leave deadlines/timer/gate unchanged, and prevent revival or
// post-cutoff traffic.
func TestCaptureUnixRenewCutoffNilLeaseDelayedTimer(t *testing.T) {
	t.Parallel()
	x := newWorld(t)

	for _, tc := range []struct {
		name  string
		delta time.Duration
	}{
		{name: "EqualCutoff", delta: 0},
		{name: "PastCutoff", delta: time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t0 := x.clk.Now()
			dclk := newDelayedTimerClock(t0)

			var advanceOnCred atomic.Bool
			var oldCutoff time.Time
			g := x.guest()
			g.CaptureSource = nil
			g.Clock = dclk
			g.Replay = grant.NewMemoryReplayCache(dclk.Now, 0)
			g.CredentialExpiry = func() time.Time {
				if advanceOnCred.Load() {
					dclk.SetNow(oldCutoff.Add(tc.delta))
				}
				return t0.Add(10 * time.Minute)
			}

			wel, rs := x.connect(g)
			v, ids, open := x.openRunning(wel, time.Minute)

			grantBefore, untilBefore, gateBefore := snapshotStreamDeadlines(t, g, wel, ids.StreamID)
			armsBefore := dclk.ArmCount()
			oldCutoff = untilBefore

			dclk.SetNow(t0.Add(30 * time.Second))
			recvBefore, _, _ := x.capture.snapshot()
			advanceOnCred.Store(true)

			tok := mintRenewalAt(t, x.signer, open, ids.StreamID, dclk.Now(), t0.Add(90*time.Second))
			if err := rs.RefreshAuth(tok, ids.StreamID); err != nil {
				t.Fatalf("RefreshAuth: %v", err)
			}
			r := x.waitRenewal()
			if !errors.Is(r.err, ErrUntracked) || !r.until.IsZero() {
				t.Fatalf("nil-lease Renew at cutoff+%v = (zero=%v, err=%v), want (zero=true, ErrUntracked)", tc.delta, r.until.IsZero(), r.err)
			}

			grantAfter, untilAfter, gateAfter := snapshotStreamDeadlines(t, g, wel, ids.StreamID)
			if !grantAfter.Equal(grantBefore) || !untilAfter.Equal(untilBefore) || gateAfter != gateBefore {
				t.Fatalf("stream deadlines mutated on rejected nil-lease renewal: grant=%v->%v until=%v->%v gate=%d->%d",
					grantBefore, grantAfter, untilBefore, untilAfter, gateBefore, gateAfter)
			}
			if gotArms := dclk.ArmCount(); gotArms != armsBefore {
				t.Fatalf("timer re-armed on rejected nil-lease renewal: arms=%d, want %d", gotArms, armsBefore)
			}

			// Fire delayed expiry timer and confirm zero post-cutoff traffic.
			dclk.FireDue()
			code, reason := closeCode(readClosed(t, v.st))
			if code != conduit.CloseUnauthenticated || reason != ReasonExpired {
				t.Fatalf("close after delayed timer = %d %q, want 4401 %s", code, reason, ReasonExpired)
			}
			_, _ = v.st.Write(fbUpdateRequest(true))
			recvAfter, _, _ := x.capture.snapshot()
			if !bytes.Equal(recvBefore, recvAfter) {
				t.Fatalf("capture received %d bytes after cutoff", len(recvAfter)-len(recvBefore))
			}
			if g.OpenStreams() != 0 {
				t.Fatalf("open streams = %d, want 0", g.OpenStreams())
			}
		})
	}
}

// R2 Scenario 3: Separate proposed-cap failure (!applyNow.Before(until)) while
// applyNow < ws.until, on both leased and nil-lease paths, for both == and >.
func TestCaptureUnixRenewCutoffProposedCapFailure(t *testing.T) {
	t.Parallel()
	x := newWorld(t)
	root := protectedTestRoot(t)
	genDir := makeGenDir(t, root, "g1", 0o700)
	sockPath := filepath.Join(genDir, "capture.sock")
	child := spawnCaptureChild(t, sockPath, 0o600, 0xa3)

	for _, tc := range []struct {
		name   string
		leased bool
		delta  time.Duration
	}{
		{name: "LeasedEqualCap", leased: true, delta: 0},
		{name: "LeasedPastCap", leased: true, delta: time.Second},
		{name: "NilLeaseEqualCap", leased: false, delta: 0},
		{name: "NilLeasePastCap", leased: false, delta: time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t0 := x.clk.Now()
			dclk := newDelayedTimerClock(t0)

			var reg *CaptureRegistry
			var credExp atomic.Int64
			credExp.Store(t0.Add(10 * time.Minute).UnixNano())

			var advanceAfterCred atomic.Bool
			proposedCap := t0.Add(40 * time.Second) // strictly < ws.until (t0+60s)

			var g *Guest
			if tc.leased {
				reg = NewCaptureRegistry()
				if err := reg.Publish(1, child.endpoint()); err != nil {
					t.Fatal(err)
				}
				g = newCaptureGuest(x, reg, nil)
				g.CaptureSource = &commitHookSource{
					inner: reg,
					beforeCommit: func() {
						if advanceAfterCred.Load() {
							dclk.SetNow(proposedCap.Add(tc.delta))
						}
					},
				}
				g.CredentialExpiry = func() time.Time { return time.Unix(0, credExp.Load()) }
			} else {
				g = x.guest()
				g.CaptureSource = nil
				g.CredentialExpiry = func() time.Time {
					exp := time.Unix(0, credExp.Load())
					if advanceAfterCred.Load() {
						dclk.SetNow(proposedCap.Add(tc.delta))
					}
					return exp
				}
			}
			g.Clock = dclk
			g.Replay = grant.NewMemoryReplayCache(dclk.Now, 0)

			wel, rs := x.connect(g)
			_, ids, open := x.openRunning(wel, time.Minute)

			grantBefore, untilBefore, gateBefore := snapshotStreamDeadlines(t, g, wel, ids.StreamID)
			armsBefore := dclk.ArmCount()

			// Tighten credential expiry to t0+40s while now is t0+30s (< proposedCap < ws.until).
			// During commit, clock advances to proposedCap+delta (still < ws.until = t0+60s).
			dclk.SetNow(t0.Add(30 * time.Second))
			credExp.Store(proposedCap.UnixNano())
			advanceAfterCred.Store(true)

			tok := mintRenewalAt(t, x.signer, open, ids.StreamID, dclk.Now(), t0.Add(90*time.Second))
			if err := rs.RefreshAuth(tok, ids.StreamID); err != nil {
				t.Fatalf("RefreshAuth: %v", err)
			}
			r := x.waitRenewal()
			if !errors.Is(r.err, ErrNoCredential) || !r.until.IsZero() {
				t.Fatalf("Renew at proposedCap+%v = (zero=%v, err=%v), want (zero=true, ErrNoCredential)", tc.delta, r.until.IsZero(), r.err)
			}

			grantAfter, untilAfter, gateAfter := snapshotStreamDeadlines(t, g, wel, ids.StreamID)
			if !grantAfter.Equal(grantBefore) || !untilAfter.Equal(untilBefore) || gateAfter != gateBefore {
				t.Fatalf("stream deadlines mutated on proposed-cap rejection: grant=%v->%v until=%v->%v gate=%d->%d",
					grantBefore, grantAfter, untilBefore, untilAfter, gateBefore, gateAfter)
			}
			if gotArms := dclk.ArmCount(); gotArms != armsBefore {
				t.Fatalf("timer re-armed on proposed-cap rejection: arms=%d, want %d", gotArms, armsBefore)
			}

			if reg != nil {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if err := reg.Retire(ctx, 1); err != nil {
					t.Fatalf("Retire: %v", err)
				}
			}
		})
	}
}

// R2 Scenario 4: Contrasting timely success on both leased and nil-lease paths
// when applyNow < ws.until and applyNow < until.
func TestCaptureUnixRenewCutoffTimelySuccess(t *testing.T) {
	t.Parallel()
	x := newWorld(t)
	root := protectedTestRoot(t)
	genDir := makeGenDir(t, root, "g1", 0o700)
	sockPath := filepath.Join(genDir, "capture.sock")
	child := spawnCaptureChild(t, sockPath, 0o600, 0xa4)

	for _, tc := range []struct {
		name   string
		leased bool
		marker byte
	}{
		{name: "Leased", leased: true, marker: 0xa4},
		{name: "NilLease", leased: false, marker: 0x11},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t0 := x.clk.Now()
			dclk := newDelayedTimerClock(t0)

			var reg *CaptureRegistry
			var g *Guest
			if tc.leased {
				reg = NewCaptureRegistry()
				if err := reg.Publish(1, child.endpoint()); err != nil {
					t.Fatal(err)
				}
				g = newCaptureGuest(x, reg, nil)
			} else {
				g = x.guest()
				g.CaptureSource = nil
			}
			g.Clock = dclk
			g.Replay = grant.NewMemoryReplayCache(dclk.Now, 0)
			g.CredentialExpiry = func() time.Time { return t0.Add(10 * time.Minute) }

			wel, rs := x.connect(g)
			v, ids, open := x.openRunning(wel, time.Minute)
			armsBefore := dclk.ArmCount()

			dclk.SetNow(t0.Add(30 * time.Second))
			wantUntil := t0.Add(90 * time.Second)
			tok := mintRenewalAt(t, x.signer, open, ids.StreamID, dclk.Now(), wantUntil)
			if err := rs.RefreshAuth(tok, ids.StreamID); err != nil {
				t.Fatalf("RefreshAuth: %v", err)
			}
			r := x.waitRenewal()
			if r.err != nil || !r.until.Equal(wantUntil) {
				t.Fatalf("timely Renew = (%v, %v), want (%v, nil)", r.until, r.err, wantUntil)
			}
			if gotArms := dclk.ArmCount(); gotArms != armsBefore+1 {
				t.Fatalf("timer arm count after timely renewal = %d, want %d", gotArms, armsBefore+1)
			}

			// Advance past original 60s cutoff (still before renewed 90s cutoff) and confirm traffic continues.
			dclk.SetNow(t0.Add(75 * time.Second))
			dclk.FireDue()
			v.write(fbUpdateRequest(true))
			if m := v.frame(); m != tc.marker {
				t.Fatalf("post-renewal frame marker = %x, want %x", m, tc.marker)
			}

			if reg != nil {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if err := reg.Retire(ctx, 1); err != nil {
					t.Fatalf("Retire: %v", err)
				}
			}
		})
	}
}
