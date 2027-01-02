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
	"context"
	"errors"
	"fmt"
	"io"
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
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/grant"
)

const (
	envHelperMode       = "GUESTWATCH_HELPER_MODE"
	envHelperCapSock    = "GUESTWATCH_HELPER_CAP_SOCK"
	envHelperCtlSock    = "GUESTWATCH_HELPER_CTL_SOCK"
	envHelperMarker     = "GUESTWATCH_HELPER_MARKER"
	envHelperReleaseSck = "GUESTWATCH_HELPER_RELEASE_SOCK"
)

// supervisorHelperSource is a self-contained pure-stdlib Go program compiled
// once per test wave so every test spawns real distinct OS child (and
// descendant) processes without paying full test-binary + race + sqlite init
// overhead on every repetition.
const supervisorHelperSource = `package main

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"syscall"
	"time"
)

const (
	frameW = 4
	frameH = 2
)

func main() {
	mode := os.Getenv("GUESTWATCH_HELPER_MODE")
	if mode == "descendant-hold" {
		runDescendantHold()
		return
	}
	runChild(mode)
}

func runDescendantHold() {
	heldFile := os.NewFile(3, "held-listener")
	releaseSock := os.Getenv("GUESTWATCH_HELPER_RELEASE_SOCK")
	conn, err := net.Dial("unix", releaseSock)
	if err != nil {
		if heldFile != nil {
			_ = heldFile.Close()
		}
		os.Exit(10)
	}
	defer func() { _ = conn.Close() }()

	if _, err := fmt.Fprintf(conn, "HELD %d\n", os.Getpid()); err != nil {
		os.Exit(11)
	}

	sc := bufio.NewScanner(conn)
	for sc.Scan() {
		if sc.Text() == "RELEASE" {
			break
		}
	}

	if heldFile != nil {
		_ = heldFile.Close()
	}
	_, _ = fmt.Fprintln(conn, "CLOSED")
}

func runChild(mode string) {
	capSock := os.Getenv("GUESTWATCH_HELPER_CAP_SOCK")
	ctlSock := os.Getenv("GUESTWATCH_HELPER_CTL_SOCK")
	markerVal, err := strconv.ParseUint(os.Getenv("GUESTWATCH_HELPER_MARKER"), 16, 8)
	if err != nil {
		markerVal = 0x11
	}
	marker := byte(markerVal)

	if os.Getenv("GUESTWATCH_HELPER_IGNORE_TERM") == "1" {
		signal.Ignore(syscall.SIGTERM)
	}
	if mode == "hang-before-listen" {
		time.Sleep(time.Hour)
	}
	if mode == "exit-nonzero" {
		os.Exit(17)
	}
	if mode == "exit-before-listen" {
		os.Exit(0)
	}

	capLn, err := net.Listen("unix", capSock)
	if err != nil {
		fmt.Fprintf(os.Stderr, "listen capture: %v\n", err)
		os.Exit(2)
	}
	defer func() { _ = capLn.Close() }()
	if err := os.Chmod(capSock, 0o600); err != nil {
		fmt.Fprintf(os.Stderr, "chmod capture: %v\n", err)
		os.Exit(3)
	}

	if mode == "only-capture" {
		fmt.Printf("READY %d\n", os.Getpid())
		_, _ = io.Copy(io.Discard, os.Stdin)
		_ = capLn.Close()
		os.Exit(0)
	}

	ctlLn, err := net.Listen("unix", ctlSock)
	if err != nil {
		fmt.Fprintf(os.Stderr, "listen control: %v\n", err)
		os.Exit(4)
	}
	defer func() { _ = ctlLn.Close() }()
	if err := os.Chmod(ctlSock, 0o600); err != nil {
		fmt.Fprintf(os.Stderr, "chmod control: %v\n", err)
		os.Exit(5)
	}

	if mode == "fork-descendant" || mode == "fork-descendant-unlink" {
		unixCap, ok := capLn.(*net.UnixListener)
		if !ok {
			os.Exit(6)
		}
		dupFile, err := unixCap.File()
		if err != nil {
			fmt.Fprintf(os.Stderr, "dup capture listener: %v\n", err)
			os.Exit(7)
		}
		exe, err := os.Executable()
		if err != nil {
			os.Exit(8)
		}
		desc := exec.Command(exe)
		desc.Env = append(os.Environ(),
			"GUESTWATCH_HELPER_MODE=descendant-hold",
			"GUESTWATCH_HELPER_RELEASE_SOCK="+os.Getenv("GUESTWATCH_HELPER_RELEASE_SOCK"),
		)
		desc.ExtraFiles = []*os.File{dupFile}
		if err := desc.Start(); err != nil {
			fmt.Fprintf(os.Stderr, "start descendant: %v\n", err)
			os.Exit(9)
		}
		_ = dupFile.Close()
	}

	fmt.Printf("READY %d\n", os.Getpid())

	go func() {
		sc := bufio.NewScanner(os.Stdin)
		for sc.Scan() {
			cmd := sc.Text()
			if cmd == "UNLINK_AND_EXIT" {
				_ = os.Remove(capSock)
				os.Exit(0)
			}
			if cmd == "EXIT" {
				os.Exit(0)
			}
		}
		if mode == "fork-descendant-unlink" {
			_ = os.Remove(capSock)
		}
		os.Exit(0)
	}()

	if mode == "listen-no-accept" {
		select {}
	}

	go func() {
		for {
			c, err := ctlLn.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()

	for {
		conn, err := capLn.Accept()
		if err != nil {
			return
		}
		go serveRFB(conn, marker)
	}
}

func serveRFB(conn net.Conn, marker byte) {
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
`

var helperBinState struct {
	mu   sync.Mutex
	dir  string
	path string
	refs int
}

func acquireSupervisorHelperBin(t *testing.T) string {
	t.Helper()
	helperBinState.mu.Lock()
	if helperBinState.path == "" {
		dir, err := os.MkdirTemp("", "gw-sup-helper-*")
		if err != nil {
			helperBinState.mu.Unlock()
			t.Fatalf("mkdirtemp helper: %v", err)
		}
		srcPath := filepath.Join(dir, "main.go")
		binPath := filepath.Join(dir, "helper")
		if err := os.WriteFile(srcPath, []byte(supervisorHelperSource), 0o600); err != nil {
			_ = os.RemoveAll(dir)
			helperBinState.mu.Unlock()
			t.Fatalf("write helper src: %v", err)
		}
		cmd := exec.Command("go", "build", "-buildvcs=false", "-o", binPath, srcPath)
		if out, err := cmd.CombinedOutput(); err != nil {
			_ = os.RemoveAll(dir)
			helperBinState.mu.Unlock()
			t.Fatalf("build helper binary: %v (%s)", err, string(out))
		}
		helperBinState.dir = dir
		helperBinState.path = binPath
	}
	helperBinState.refs++
	binPath := helperBinState.path
	helperBinState.mu.Unlock()

	t.Cleanup(func() {
		helperBinState.mu.Lock()
		helperBinState.refs--
		var removeDir string
		if helperBinState.refs == 0 {
			removeDir = helperBinState.dir
			helperBinState.dir = ""
			helperBinState.path = ""
		}
		helperBinState.mu.Unlock()
		if removeDir != "" {
			_ = os.RemoveAll(removeDir)
		}
	})
	return binPath
}

type helperChildControl struct {
	mu    sync.Mutex
	stdin io.WriteCloser
	pid   int
}

func (c *helperChildControl) send(line string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stdin != nil {
		_, _ = fmt.Fprintln(c.stdin, line)
	}
}

func (c *helperChildControl) closeStdin() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stdin != nil {
		_ = c.stdin.Close()
		c.stdin = nil
	}
}

func newHelperSpawner(t *testing.T, mode string, marker byte, releaseSock string, onSpawn func(*helperChildControl)) ChildSpawner {
	t.Helper()
	binPath := acquireSupervisorHelperBin(t)
	return func(ctx context.Context, spec ChildLaunchSpec) (*SpawnedChild, error) {
		cmd := exec.Command(binPath)
		// Zero inherited listener FDs: ExtraFiles is strictly nil.
		cmd.ExtraFiles = nil
		cmd.Env = append(os.Environ(),
			envHelperMode+"="+mode,
			envHelperCapSock+"="+spec.CaptureSocketPath,
			envHelperCtlSock+"="+spec.ControlSocketPath,
			fmt.Sprintf("%s=%02x", envHelperMarker, marker),
			envHelperReleaseSck+"="+releaseSock,
		)
		stdin, err := cmd.StdinPipe()
		if err != nil {
			return nil, err
		}
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			_ = stdin.Close()
			return nil, err
		}
		if err := cmd.Start(); err != nil {
			_ = stdin.Close()
			return nil, err
		}

		ctrl := &helperChildControl{stdin: stdin, pid: cmd.Process.Pid}
		if onSpawn != nil {
			onSpawn(ctrl)
		}

		readyCh := make(chan error, 1)
		go func() {
			sc := bufio.NewScanner(stdout)
			if !sc.Scan() {
				readyCh <- errors.New("child exited before READY")
				return
			}
			if !strings.HasPrefix(sc.Text(), "READY ") {
				readyCh <- errors.New("unexpected READY line")
				return
			}
			readyCh <- nil
		}()

		return &SpawnedChild{
			PID: cmd.Process.Pid,
			Terminate: func() error {
				ctrl.closeStdin()
				return nil
			},
			Kill: func() error {
				return cmd.Process.Kill()
			},
			Wait: cmd.Wait,
			Ready: func(rctx context.Context) error {
				select {
				case err := <-readyCh:
					return err
				case <-rctx.Done():
					return rctx.Err()
				}
			},
		}, nil
	}
}

type descendantReleaser struct {
	sockPath string
	ln       net.Listener
	connCh   chan net.Conn
	mu       sync.Mutex
	conn     net.Conn
}

func newDescendantReleaser(t *testing.T) *descendantReleaser {
	t.Helper()
	dir := t.TempDir()
	sockPath := filepath.Join(dir, "release.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen release sock: %v", err)
	}
	r := &descendantReleaser{
		sockPath: sockPath,
		ln:       ln,
		connCh:   make(chan net.Conn, 1),
	}
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		sc := bufio.NewScanner(conn)
		if sc.Scan() && strings.HasPrefix(sc.Text(), "HELD ") {
			r.connCh <- conn
		} else {
			_ = conn.Close()
		}
	}()
	t.Cleanup(func() {
		r.releaseIfHeld()
		_ = ln.Close()
	})
	return r
}

func (r *descendantReleaser) waitHeld(t *testing.T) {
	t.Helper()
	select {
	case conn := <-r.connCh:
		r.mu.Lock()
		r.conn = conn
		r.mu.Unlock()
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for descendant to hold listener fd")
	}
}

func (r *descendantReleaser) release(t *testing.T) {
	t.Helper()
	r.mu.Lock()
	conn := r.conn
	r.conn = nil
	r.mu.Unlock()
	if conn == nil {
		t.Fatal("descendant connection not held")
	}
	defer func() { _ = conn.Close() }()
	if _, err := fmt.Fprintln(conn, "RELEASE"); err != nil {
		t.Fatalf("send RELEASE to descendant: %v", err)
	}
	sc := bufio.NewScanner(conn)
	if !sc.Scan() || sc.Text() != "CLOSED" {
		t.Fatalf("descendant did not confirm CLOSED")
	}
}

func (r *descendantReleaser) releaseIfHeld() {
	r.mu.Lock()
	conn := r.conn
	r.conn = nil
	r.mu.Unlock()
	if conn != nil {
		_, _ = fmt.Fprintln(conn, "RELEASE")
		_ = conn.Close()
	}
}

func assertSafeErrorString(t *testing.T, err error, forbidden ...string) {
	t.Helper()
	if err == nil {
		t.Fatal("expected non-nil error")
	}
	msg := err.Error()
	for _, s := range forbidden {
		if s != "" && strings.Contains(msg, s) {
			t.Fatalf("error string leaked sensitive token: %q", msg)
		}
	}
}

type faultProcInventory struct {
	real         procInventory
	mu           sync.Mutex
	unixErr      error
	rawUnix      string
	dupMatches   bool
	extraEntries []unixSocketEntry
}

func (f *faultProcInventory) readChildSocketInodes(pid int) (map[uint64]struct{}, error) {
	return f.real.readChildSocketInodes(pid)
}

func (f *faultProcInventory) readUnixSockets() ([]unixSocketEntry, error) {
	f.mu.Lock()
	err := f.unixErr
	raw := f.rawUnix
	dup := f.dupMatches
	extra := append([]unixSocketEntry(nil), f.extraEntries...)
	f.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if raw != "" {
		return parseProcNetUnix(strings.NewReader(raw))
	}
	entries, rerr := f.real.readUnixSockets()
	if rerr != nil {
		return nil, rerr
	}
	if len(extra) > 0 {
		entries = append(entries, extra...)
	}
	if dup {
		// Duplicate every listening entry to simulate ambiguous inventory.
		out := make([]unixSocketEntry, 0, len(entries)*2)
		for _, e := range entries {
			out = append(out, e)
			if e.isListeningStream() {
				out = append(out, e)
			}
		}
		return out, nil
	}
	return entries, nil
}

func TestSupervisorConfigValidation(t *testing.T) {
	t.Parallel()
	root := protectedTestRoot(t)
	reg := NewCaptureRegistry()
	spawner := newHelperSpawner(t, "normal", 0x11, "", nil)

	// Reject non-positive ChildExitRetireTimeout.
	for _, d := range []time.Duration{0, -time.Second} {
		if _, err := NewSupervisor(SupervisorConfig{
			Registry:               reg,
			RootDir:                root,
			ChildExitRetireTimeout: d,
			Spawn:                  spawner,
		}); !errors.Is(err, ErrSupervisorInvalidConfig) {
			t.Fatalf("ChildExitRetireTimeout=%v: got %v, want ErrSupervisorInvalidConfig", d, err)
		}
	}

	// Reject symlink root alias (like /var/run -> /run).
	symlinkRoot := filepath.Join(filepath.Dir(root), filepath.Base(root)+"-link")
	if err := os.Symlink(root, symlinkRoot); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	t.Cleanup(func() { _ = os.Remove(symlinkRoot) })

	if _, err := NewSupervisor(SupervisorConfig{
		Registry:               reg,
		RootDir:                symlinkRoot,
		ChildExitRetireTimeout: 2 * time.Second,
		Spawn:                  spawner,
	}); !errors.Is(err, ErrSupervisorInvalidConfig) {
		t.Fatalf("symlink RootDir: got %v, want ErrSupervisorInvalidConfig", err)
	}

	// Reject non-0700 root directory.
	badPermRoot := makeGenDir(t, root, "badperm", 0o755)
	if _, err := NewSupervisor(SupervisorConfig{
		Registry:               reg,
		RootDir:                badPermRoot,
		ChildExitRetireTimeout: 2 * time.Second,
		Spawn:                  spawner,
	}); !errors.Is(err, ErrSupervisorInvalidConfig) {
		t.Fatalf("0755 RootDir: got %v, want ErrSupervisorInvalidConfig", err)
	}

	// Valid config configures Registry.ChildExitRetireTimeout.
	sup, err := NewSupervisor(SupervisorConfig{
		Registry:               reg,
		RootDir:                root,
		ChildExitRetireTimeout: 3 * time.Second,
		Spawn:                  spawner,
	})
	if err != nil {
		t.Fatalf("valid NewSupervisor: %v", err)
	}
	if reg.ChildExitRetireTimeout != 3*time.Second {
		t.Fatalf("Registry.ChildExitRetireTimeout = %v, want 3s", reg.ChildExitRetireTimeout)
	}
	if sup.ContainmentState() != ContainmentClear {
		t.Fatalf("initial ContainmentState = %v, want ContainmentClear", sup.ContainmentState())
	}
}

// Proof 1: Both retirement orders (a) child exits first, (b) controller
// initiates Retire first.
func TestSupervisorRetirementBothOrders(t *testing.T) {
	t.Parallel()

	t.Run("ChildExitsFirst", func(t *testing.T) {
		t.Parallel()
		root := protectedTestRoot(t)
		reg := NewCaptureRegistry()

		var ctrl *helperChildControl
		sup, err := NewSupervisor(SupervisorConfig{
			Registry:               reg,
			RootDir:                root,
			ChildExitRetireTimeout: 5 * time.Second,
			ShutdownTimeout:        5 * time.Second,
			Spawn: newHelperSpawner(t, "normal", 0x11, "", func(c *helperChildControl) {
				ctrl = c
			}),
		})
		if err != nil {
			t.Fatalf("NewSupervisor: %v", err)
		}

		ctx := context.Background()
		gen1, err := sup.StartGeneration(ctx)
		if err != nil {
			t.Fatalf("StartGeneration gen1: %v", err)
		}
		rec1, ok := sup.ActiveGeneration()
		if !ok || rec1.PublishedID != gen1 || rec1.CaptureInode == 0 || rec1.ControlInode == 0 || rec1.CaptureInode == rec1.ControlInode {
			t.Fatalf("unexpected active record: ok=%v", ok)
		}

		// Bind a lease so we can deterministically observe watchChildExit's drain.
		conn, lease, err := reg.Acquire(ctx)
		if err != nil {
			t.Fatalf("Acquire gen1: %v", err)
		}
		retireStarted := make(chan struct{})
		if err := lease.Bind(func() {
			close(retireStarted)
			_ = conn.Close()
			lease.Release()
		}); err != nil {
			t.Fatalf("Bind: %v", err)
		}

		// Child exits first -> ExitCh closes -> watchChildExit initiates Retire.
		ctrl.send("EXIT")
		select {
		case <-retireStarted:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for watchChildExit retirement callback")
		}

		// Controller joins and explicitly observes Retire + reap + containment.
		if err := sup.RetireActive(ctx); err != nil {
			t.Fatalf("RetireActive: %v", err)
		}
		if _, err := os.Lstat(rec1.AttemptDir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("attempt dir still exists after RetireActive: %v", err)
		}

		gen2, err := sup.StartGeneration(ctx)
		if err != nil {
			t.Fatalf("StartGeneration gen2: %v", err)
		}
		if gen2 != gen1+1 {
			t.Fatalf("gen2 = %d, want %d", gen2, gen1+1)
		}
		if err := sup.RetireActive(ctx); err != nil {
			t.Fatalf("RetireActive gen2: %v", err)
		}
	})

	t.Run("ControllerInitiatesRetireFirst", func(t *testing.T) {
		t.Parallel()
		root := protectedTestRoot(t)
		reg := NewCaptureRegistry()

		sup, err := NewSupervisor(SupervisorConfig{
			Registry:               reg,
			RootDir:                root,
			ChildExitRetireTimeout: 5 * time.Second,
			ShutdownTimeout:        5 * time.Second,
			Spawn:                  newHelperSpawner(t, "normal", 0x12, "", nil),
		})
		if err != nil {
			t.Fatalf("NewSupervisor: %v", err)
		}

		ctx := context.Background()
		gen1, err := sup.StartGeneration(ctx)
		if err != nil {
			t.Fatalf("StartGeneration gen1: %v", err)
		}
		rec1, _ := sup.ActiveGeneration()

		conn, lease, err := reg.Acquire(ctx)
		if err != nil {
			t.Fatalf("Acquire gen1: %v", err)
		}
		var cbCalled atomic.Bool
		if err := lease.Bind(func() {
			cbCalled.Store(true)
			_ = conn.Close()
			lease.Release()
		}); err != nil {
			t.Fatalf("Bind: %v", err)
		}

		if err := sup.RetireActive(ctx); err != nil {
			t.Fatalf("RetireActive: %v", err)
		}
		if !cbCalled.Load() {
			t.Fatal("expected retirement callback to run")
		}
		if _, err := os.Lstat(rec1.AttemptDir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("attempt dir still exists after RetireActive: %v", err)
		}

		gen2, err := sup.StartGeneration(ctx)
		if err != nil {
			t.Fatalf("StartGeneration gen2: %v", err)
		}
		if gen2 != gen1+1 {
			t.Fatalf("gen2 = %d, want %d", gen2, gen1+1)
		}
		if err := sup.RetireActive(ctx); err != nil {
			t.Fatalf("RetireActive gen2: %v", err)
		}
	})
}

// Proof 2: Failed startup split (design.md §07:08: 2a, 2b-clean, 2b-retained,
// 2c-zero, 2c-one).
func TestSupervisorFailedStartupSplit(t *testing.T) {
	t.Parallel()

	t.Run("2a_SpawnFailureNoProcess", func(t *testing.T) {
		t.Parallel()
		root := protectedTestRoot(t)
		reg := NewCaptureRegistry()

		var failFirst atomic.Bool
		failFirst.Store(true)
		realSpawn := newHelperSpawner(t, "normal", 0x2a, "", nil)

		sup, err := NewSupervisor(SupervisorConfig{
			Registry:               reg,
			RootDir:                root,
			ChildExitRetireTimeout: 5 * time.Second,
			Spawn: func(ctx context.Context, spec ChildLaunchSpec) (*SpawnedChild, error) {
				if failFirst.Swap(false) {
					return nil, errors.New("simulated exec failure")
				}
				return realSpawn(ctx, spec)
			},
		})
		if err != nil {
			t.Fatalf("NewSupervisor: %v", err)
		}

		ctx := context.Background()
		if _, err := sup.StartGeneration(ctx); !errors.Is(err, ErrSupervisorStartupFailed) {
			t.Fatalf("2a StartGeneration = %v, want ErrSupervisorStartupFailed", err)
		}
		if sup.ContainmentState() != ContainmentClear {
			t.Fatalf("ContainmentState = %v, want ContainmentClear", sup.ContainmentState())
		}
		if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
			t.Fatalf("expected cleaned attempt dir under root, entries=%d err=%v", len(entries), err)
		}
		if _, _, err := reg.Acquire(ctx); !errors.Is(err, ErrCaptureUnavailable) {
			t.Fatalf("registry should be untouched, Acquire = %v", err)
		}

		gen1, err := sup.StartGeneration(ctx)
		if err != nil || gen1 != 1 {
			t.Fatalf("next StartGeneration = (%d, %v), want (1, nil)", gen1, err)
		}
		if err := sup.RetireActive(ctx); err != nil {
			t.Fatalf("RetireActive: %v", err)
		}
	})

	t.Run("2b_CleanBothInodesRecordedPublishFails", func(t *testing.T) {
		t.Parallel()
		root := protectedTestRoot(t)
		reg := NewCaptureRegistry()

		sup, err := NewSupervisor(SupervisorConfig{
			Registry:               reg,
			RootDir:                root,
			ChildExitRetireTimeout: 5 * time.Second,
			Spawn:                  newHelperSpawner(t, "normal", 0x2b, "", nil),
		})
		if err != nil {
			t.Fatalf("NewSupervisor: %v", err)
		}

		var recorded GenerationRecord
		var failOnce atomic.Bool
		failOnce.Store(true)
		sup.onBeforePublish = func(rec GenerationRecord) error {
			if failOnce.Swap(false) {
				recorded = rec
				return errors.New("simulated publish failure")
			}
			return nil
		}

		ctx := context.Background()
		if _, err := sup.StartGeneration(ctx); !errors.Is(err, ErrSupervisorStartupFailed) {
			t.Fatalf("2b-clean StartGeneration = %v, want ErrSupervisorStartupFailed", err)
		}
		if recorded.CaptureInode == 0 || recorded.ControlInode == 0 || recorded.CaptureInode == recorded.ControlInode {
			t.Fatal("expected both distinct listener inodes recorded before Publish failure")
		}
		if sup.ContainmentState() != ContainmentClear {
			t.Fatalf("ContainmentState = %v, want ContainmentClear", sup.ContainmentState())
		}
		if _, err := os.Lstat(recorded.AttemptDir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("attempt dir should be removed on clean 2b failure: %v", err)
		}
		if _, _, err := reg.Acquire(ctx); !errors.Is(err, ErrCaptureUnavailable) {
			t.Fatalf("registry should be untouched, Acquire = %v", err)
		}

		gen1, err := sup.StartGeneration(ctx)
		if err != nil || gen1 != 1 {
			t.Fatalf("next StartGeneration = (%d, %v), want (1, nil)", gen1, err)
		}
		if err := sup.RetireActive(ctx); err != nil {
			t.Fatalf("RetireActive: %v", err)
		}
	})

	t.Run("2b_RetainedListenerCopyPublishFails", func(t *testing.T) {
		t.Parallel()
		root := protectedTestRoot(t)
		reg := NewCaptureRegistry()
		releaser := newDescendantReleaser(t)

		var attemptNum atomic.Int32
		forkSpawn := newHelperSpawner(t, "fork-descendant", 0x2c, releaser.sockPath, nil)
		normalSpawn := newHelperSpawner(t, "normal", 0x2d, "", nil)

		sup, err := NewSupervisor(SupervisorConfig{
			Registry:               reg,
			RootDir:                root,
			ChildExitRetireTimeout: 5 * time.Second,
			Spawn: func(ctx context.Context, spec ChildLaunchSpec) (*SpawnedChild, error) {
				if attemptNum.Add(1) == 1 {
					return forkSpawn(ctx, spec)
				}
				return normalSpawn(ctx, spec)
			},
		})
		if err != nil {
			t.Fatalf("NewSupervisor: %v", err)
		}

		var recorded GenerationRecord
		var failOnce atomic.Bool
		failOnce.Store(true)
		sup.onBeforePublish = func(rec GenerationRecord) error {
			if failOnce.Swap(false) {
				recorded = rec
				releaser.waitHeld(t)
				return errors.New("simulated publish failure")
			}
			return nil
		}

		ctx := context.Background()
		_, err = sup.StartGeneration(ctx)
		if !errors.Is(err, ErrSupervisorContainmentBlocked) {
			t.Fatalf("2b-retained StartGeneration = %v, want ErrSupervisorContainmentBlocked", err)
		}
		assertSafeErrorString(t, err,
			recorded.AttemptDir,
			recorded.CaptureSocketPath,
			strconv.Itoa(recorded.ChildPID),
			strconv.FormatUint(recorded.CaptureInode, 10),
		)
		if sup.ContainmentState() != ContainmentBlocked {
			t.Fatalf("ContainmentState = %v, want ContainmentBlocked", sup.ContainmentState())
		}
		if _, err := sup.StartGeneration(ctx); !errors.Is(err, ErrSupervisorContainmentBlocked) {
			t.Fatalf("blocked StartGeneration = %v, want ErrSupervisorContainmentBlocked", err)
		}
		if err := sup.Recover(ctx); !errors.Is(err, ErrSupervisorContainmentBlocked) {
			t.Fatalf("Recover while fd held = %v, want ErrSupervisorContainmentBlocked", err)
		}

		releaser.release(t)
		if err := sup.Recover(ctx); err != nil {
			t.Fatalf("Recover after release: %v", err)
		}
		if _, err := os.Lstat(recorded.AttemptDir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("preserved attempt dir not cleaned after Recover: %v", err)
		}

		gen1, err := sup.StartGeneration(ctx)
		if err != nil || gen1 != 1 {
			t.Fatalf("StartGeneration after recovery = (%d, %v), want (1, nil)", gen1, err)
		}
		if err := sup.RetireActive(ctx); err != nil {
			t.Fatalf("RetireActive: %v", err)
		}
	})

	t.Run("2c_ZeroIdentitiesRecorded", func(t *testing.T) {
		t.Parallel()
		root := protectedTestRoot(t)
		reg := NewCaptureRegistry()

		var attemptNum atomic.Int32
		exitEarlySpawn := newHelperSpawner(t, "exit-before-listen", 0x2e, "", nil)
		normalSpawn := newHelperSpawner(t, "normal", 0x2f, "", nil)

		sup, err := NewSupervisor(SupervisorConfig{
			Registry:               reg,
			RootDir:                root,
			ChildExitRetireTimeout: 5 * time.Second,
			Spawn: func(ctx context.Context, spec ChildLaunchSpec) (*SpawnedChild, error) {
				if attemptNum.Add(1) == 1 {
					return exitEarlySpawn(ctx, spec)
				}
				return normalSpawn(ctx, spec)
			},
		})
		if err != nil {
			t.Fatalf("NewSupervisor: %v", err)
		}

		ctx := context.Background()
		if _, err := sup.StartGeneration(ctx); !errors.Is(err, ErrSupervisorContainmentUnknown) {
			t.Fatalf("2c-zero StartGeneration = %v, want ErrSupervisorContainmentUnknown", err)
		}
		if attemptNum.Load() != 1 {
			t.Fatalf("must not auto-retry on 2c-zero: attempts=%d", attemptNum.Load())
		}
		if sup.ContainmentState() != ContainmentUnknown {
			t.Fatalf("ContainmentState = %v, want ContainmentUnknown", sup.ContainmentState())
		}
		ev, ok := sup.BlockedEvidence()
		if !ok || ev.Published || ev.PublishedID != 0 || ev.CaptureInode != 0 || ev.ControlInode != 0 {
			t.Fatalf("unexpected 2c-zero preserved evidence: ok=%v published=%v", ok, ev.Published)
		}
		if _, err := os.Lstat(ev.AttemptDir); err != nil {
			t.Fatalf("expected preserved attempt dir on 2c-zero: %v", err)
		}
		if _, _, err := reg.Acquire(ctx); !errors.Is(err, ErrCaptureUnavailable) {
			t.Fatalf("registry should be untouched, Acquire = %v", err)
		}
		if _, err := sup.StartGeneration(ctx); !errors.Is(err, ErrSupervisorContainmentUnknown) {
			t.Fatalf("blocked StartGeneration = %v, want ErrSupervisorContainmentUnknown", err)
		}
		if err := sup.Recover(ctx); !errors.Is(err, ErrSupervisorContainmentUnknown) {
			t.Fatalf("plain Recover must not clear 2c-zero: got %v, want ErrSupervisorContainmentUnknown", err)
		}
		if err := sup.RecoverUnknown(ctx, RecoveryAttestation{}); !errors.Is(err, ErrSupervisorRecoveryRequired) {
			t.Fatalf("empty attestation RecoverUnknown = %v, want ErrSupervisorRecoveryRequired", err)
		}
		if err := sup.RecoverUnknown(ctx, RecoveryAttestation{
			IndependentContainmentVerified: true,
			Reason:                         "verified no surviving child listeners externally",
		}); err != nil {
			t.Fatalf("RecoverUnknown: %v", err)
		}
		if _, err := os.Lstat(ev.AttemptDir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("attempt dir should be cleaned after RecoverUnknown: %v", err)
		}

		gen1, err := sup.StartGeneration(ctx)
		if err != nil || gen1 != 1 {
			t.Fatalf("StartGeneration after RecoverUnknown = (%d, %v), want (1, nil)", gen1, err)
		}
		if err := sup.RetireActive(ctx); err != nil {
			t.Fatalf("RetireActive: %v", err)
		}
	})

	t.Run("2c_OneIdentityRecorded", func(t *testing.T) {
		t.Parallel()
		root := protectedTestRoot(t)
		reg := NewCaptureRegistry()

		var attemptNum atomic.Int32
		var firstCtrl *helperChildControl
		onlyCapSpawn := newHelperSpawner(t, "only-capture", 0x30, "", func(c *helperChildControl) {
			firstCtrl = c
		})
		normalSpawn := newHelperSpawner(t, "normal", 0x31, "", nil)

		sup, err := NewSupervisor(SupervisorConfig{
			Registry:               reg,
			RootDir:                root,
			ChildExitRetireTimeout: 5 * time.Second,
			Spawn: func(ctx context.Context, spec ChildLaunchSpec) (*SpawnedChild, error) {
				if attemptNum.Add(1) == 1 {
					return onlyCapSpawn(ctx, spec)
				}
				return normalSpawn(ctx, spec)
			},
		})
		if err != nil {
			t.Fatalf("NewSupervisor: %v", err)
		}

		sup.onAfterCaptureListenerRecorded = func(attemptID uint64) {
			if attemptID == 1 && firstCtrl != nil {
				firstCtrl.closeStdin()
			}
		}

		ctx := context.Background()
		if _, err := sup.StartGeneration(ctx); !errors.Is(err, ErrSupervisorContainmentUnknown) {
			t.Fatalf("2c-one StartGeneration = %v, want ErrSupervisorContainmentUnknown", err)
		}
		if attemptNum.Load() != 1 {
			t.Fatalf("must not auto-retry on 2c-one: attempts=%d", attemptNum.Load())
		}
		if sup.ContainmentState() != ContainmentUnknown {
			t.Fatalf("ContainmentState = %v, want ContainmentUnknown", sup.ContainmentState())
		}
		ev, ok := sup.BlockedEvidence()
		if !ok || ev.Published || ev.PublishedID != 0 || ev.CaptureInode == 0 || ev.ControlInode != 0 {
			t.Fatalf("unexpected 2c-one preserved evidence: ok=%v capIno=%v ctlIno=%v", ok, ev.CaptureInode != 0, ev.ControlInode != 0)
		}
		if _, err := os.Lstat(ev.AttemptDir); err != nil {
			t.Fatalf("expected preserved attempt dir on 2c-one: %v", err)
		}
		if err := sup.Recover(ctx); !errors.Is(err, ErrSupervisorContainmentUnknown) {
			t.Fatalf("plain Recover must not clear 2c-one: got %v, want ErrSupervisorContainmentUnknown", err)
		}
		if _, err := sup.StartGeneration(ctx); !errors.Is(err, ErrSupervisorContainmentUnknown) {
			t.Fatalf("blocked StartGeneration = %v, want ErrSupervisorContainmentUnknown", err)
		}

		if err := sup.RecoverUnknown(ctx, RecoveryAttestation{
			IndependentContainmentVerified: true,
			Reason:                         "verified no surviving child listeners externally",
		}); err != nil {
			t.Fatalf("RecoverUnknown: %v", err)
		}

		gen1, err := sup.StartGeneration(ctx)
		if err != nil || gen1 != 1 {
			t.Fatalf("StartGeneration after RecoverUnknown = (%d, %v), want (1, nil)", gen1, err)
		}
		if err := sup.RetireActive(ctx); err != nil {
			t.Fatalf("RetireActive: %v", err)
		}
	})
}

// Proof 3: Stalled callback / stalled drain returns fixed safe timeout error
// and blocks successor Publish(nextGen) until drained and explicitly recovered.
func TestSupervisorStalledDrainTimeoutBlocksSuccessor(t *testing.T) {
	t.Parallel()
	root := protectedTestRoot(t)
	reg := NewCaptureRegistry()

	sup, err := NewSupervisor(SupervisorConfig{
		Registry:               reg,
		RootDir:                root,
		ChildExitRetireTimeout: 5 * time.Second,
		ShutdownTimeout:        80 * time.Millisecond,
		Spawn:                  newHelperSpawner(t, "normal", 0x33, "", nil),
	})
	if err != nil {
		t.Fatalf("NewSupervisor: %v", err)
	}

	ctx := context.Background()
	gen1, err := sup.StartGeneration(ctx)
	if err != nil {
		t.Fatalf("StartGeneration: %v", err)
	}
	rec1, _ := sup.ActiveGeneration()

	conn, lease, err := reg.Acquire(ctx)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	cbStarted := make(chan struct{})
	unblockCb := make(chan struct{})
	if err := lease.Bind(func() {
		close(cbStarted)
		<-unblockCb
		_ = conn.Close()
		lease.Release()
	}); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	defer func() {
		select {
		case <-unblockCb:
		default:
			close(unblockCb)
		}
	}()

	err = sup.RetireActive(ctx)
	if !errors.Is(err, ErrSupervisorShutdownTimeout) {
		t.Fatalf("stalled RetireActive = %v, want ErrSupervisorShutdownTimeout", err)
	}
	assertSafeErrorString(t, err,
		rec1.AttemptDir,
		rec1.CaptureSocketPath,
		strconv.Itoa(rec1.ChildPID),
		strconv.FormatUint(rec1.CaptureInode, 10),
	)
	<-cbStarted

	if sup.ContainmentState() != ContainmentBlocked {
		t.Fatalf("ContainmentState = %v, want ContainmentBlocked", sup.ContainmentState())
	}
	if _, err := sup.StartGeneration(ctx); !errors.Is(err, ErrSupervisorContainmentBlocked) {
		t.Fatalf("blocked StartGeneration = %v, want ErrSupervisorContainmentBlocked", err)
	}

	close(unblockCb)
	sup.shutdownTimeout = 5 * time.Second
	if err := sup.Recover(ctx); err != nil {
		t.Fatalf("Recover after unblocking drain: %v", err)
	}

	gen2, err := sup.StartGeneration(ctx)
	if err != nil || gen2 != gen1+1 {
		t.Fatalf("StartGeneration gen2 = (%d, %v), want (%d, nil)", gen2, err, gen1+1)
	}
	if err := sup.RetireActive(ctx); err != nil {
		t.Fatalf("RetireActive gen2: %v", err)
	}
}

// Proof 4: Positive descriptor containment & queued-peer settlement
// (three independent controls).
func TestSupervisorPositiveDescriptorContainment(t *testing.T) {
	t.Parallel()

	t.Run("UnlinkedRetainedCopyZeroClients", func(t *testing.T) {
		t.Parallel()
		root := protectedTestRoot(t)
		reg := NewCaptureRegistry()
		releaser := newDescendantReleaser(t)

		var attemptNum atomic.Int32
		var firstCtrl *helperChildControl
		forkUnlinkSpawn := newHelperSpawner(t, "fork-descendant-unlink", 0x41, releaser.sockPath, func(c *helperChildControl) {
			firstCtrl = c
		})
		normalSpawn := newHelperSpawner(t, "normal", 0x42, "", nil)

		sup, err := NewSupervisor(SupervisorConfig{
			Registry:               reg,
			RootDir:                root,
			ChildExitRetireTimeout: 5 * time.Second,
			Spawn: func(ctx context.Context, spec ChildLaunchSpec) (*SpawnedChild, error) {
				if attemptNum.Add(1) == 1 {
					return forkUnlinkSpawn(ctx, spec)
				}
				return normalSpawn(ctx, spec)
			},
		})
		if err != nil {
			t.Fatalf("NewSupervisor: %v", err)
		}

		ctx := context.Background()
		gen1, err := sup.StartGeneration(ctx)
		if err != nil {
			t.Fatalf("StartGeneration gen1: %v", err)
		}
		rec1, _ := sup.ActiveGeneration()
		releaser.waitHeld(t)

		// Child unlinks capture socket pathname (ENOENT) and exits; zero queued clients.
		firstCtrl.send("UNLINK_AND_EXIT")

		err = sup.RetireActive(ctx)
		if !errors.Is(err, ErrSupervisorContainmentBlocked) {
			t.Fatalf("RetireActive with unlinked retained copy = %v, want ErrSupervisorContainmentBlocked", err)
		}
		assertSafeErrorString(t, err,
			rec1.AttemptDir,
			rec1.CaptureSocketPath,
			strconv.Itoa(rec1.ChildPID),
			strconv.FormatUint(rec1.CaptureInode, 10),
		)
		if _, statErr := os.Lstat(rec1.CaptureSocketPath); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expected unlinked socket pathname ENOENT, got %v", statErr)
		}
		if _, err := sup.StartGeneration(ctx); !errors.Is(err, ErrSupervisorContainmentBlocked) {
			t.Fatalf("StartGeneration gen2 while retained = %v, want ErrSupervisorContainmentBlocked", err)
		}

		releaser.release(t)
		if err := sup.Recover(ctx); err != nil {
			t.Fatalf("Recover after descendant fd closed: %v", err)
		}
		gen2, err := sup.StartGeneration(ctx)
		if err != nil || gen2 != gen1+1 {
			t.Fatalf("StartGeneration gen2 = (%d, %v), want (%d, nil)", gen2, err, gen1+1)
		}
		if err := sup.RetireActive(ctx); err != nil {
			t.Fatalf("RetireActive gen2: %v", err)
		}
	})

	t.Run("UnavailablePartialAmbiguousInventoryFailClosed", func(t *testing.T) {
		t.Parallel()
		root := protectedTestRoot(t)
		reg := NewCaptureRegistry()

		faultInv := &faultProcInventory{real: linuxProcInventory{}}
		sup, err := NewSupervisor(SupervisorConfig{
			Registry:               reg,
			RootDir:                root,
			ChildExitRetireTimeout: 5 * time.Second,
			Spawn:                  newHelperSpawner(t, "normal", 0x43, "", nil),
		})
		if err != nil {
			t.Fatalf("NewSupervisor: %v", err)
		}
		sup.inv = faultInv

		ctx := context.Background()

		// Ambiguous baseline (duplicate listening entry) during StartGeneration -> UNKNOWN.
		faultInv.mu.Lock()
		faultInv.dupMatches = true
		faultInv.mu.Unlock()
		if _, err := sup.StartGeneration(ctx); !errors.Is(err, ErrSupervisorContainmentUnknown) {
			t.Fatalf("StartGeneration with ambiguous inventory = %v, want ErrSupervisorContainmentUnknown", err)
		}
		faultInv.mu.Lock()
		faultInv.dupMatches = false
		faultInv.mu.Unlock()
		if err := sup.RecoverUnknown(ctx, RecoveryAttestation{
			IndependentContainmentVerified: true,
			Reason:                         "cleared ambiguous baseline test",
		}); err != nil {
			t.Fatalf("RecoverUnknown after ambiguous baseline: %v", err)
		}

		gen1, err := sup.StartGeneration(ctx)
		if err != nil {
			t.Fatalf("StartGeneration gen1: %v", err)
		}
		rec1, _ := sup.ActiveGeneration()

		// Unavailable /proc/net/unix during teardown -> UNKNOWN.
		faultInv.mu.Lock()
		faultInv.unixErr = ErrSupervisorContainmentUnknown
		faultInv.mu.Unlock()

		err = sup.RetireActive(ctx)
		if !errors.Is(err, ErrSupervisorContainmentUnknown) {
			t.Fatalf("RetireActive with unreadable inventory = %v, want ErrSupervisorContainmentUnknown", err)
		}
		assertSafeErrorString(t, err,
			rec1.AttemptDir,
			rec1.CaptureSocketPath,
			strconv.Itoa(rec1.ChildPID),
			strconv.FormatUint(rec1.CaptureInode, 10),
		)
		if sup.ContainmentState() != ContainmentUnknown {
			t.Fatalf("ContainmentState = %v, want ContainmentUnknown", sup.ContainmentState())
		}
		if _, err := sup.StartGeneration(ctx); !errors.Is(err, ErrSupervisorContainmentUnknown) {
			t.Fatalf("StartGeneration while UNKNOWN = %v, want ErrSupervisorContainmentUnknown", err)
		}

		// Partial/truncated /proc/net/unix during Recover -> still UNKNOWN.
		faultInv.mu.Lock()
		faultInv.unixErr = nil
		faultInv.rawUnix = "Num       RefCount Protocol Flags    Type St Inode Path\n00000000: 00000002 TRUNCATED\n"
		faultInv.mu.Unlock()

		if err := sup.Recover(ctx); !errors.Is(err, ErrSupervisorContainmentUnknown) {
			t.Fatalf("Recover with partial inventory = %v, want ErrSupervisorContainmentUnknown", err)
		}

		// Restore healthy real /proc inventory -> both inodes were recorded, so Recover succeeds.
		faultInv.mu.Lock()
		faultInv.rawUnix = ""
		faultInv.mu.Unlock()

		if err := sup.Recover(ctx); err != nil {
			t.Fatalf("Recover with restored inventory: %v", err)
		}
		gen2, err := sup.StartGeneration(ctx)
		if err != nil || gen2 != gen1+1 {
			t.Fatalf("StartGeneration gen2 = (%d, %v), want (%d, nil)", gen2, err, gen1+1)
		}
		if err := sup.RetireActive(ctx); err != nil {
			t.Fatalf("RetireActive gen2: %v", err)
		}
	})

	t.Run("QueuedUnacceptedPeerTerminalSettlement", func(t *testing.T) {
		t.Parallel()
		root := protectedTestRoot(t)
		reg := NewCaptureRegistry()

		sup, err := NewSupervisor(SupervisorConfig{
			Registry:               reg,
			RootDir:                root,
			ChildExitRetireTimeout: 5 * time.Second,
			Spawn:                  newHelperSpawner(t, "listen-no-accept", 0x44, "", nil),
		})
		if err != nil {
			t.Fatalf("NewSupervisor: %v", err)
		}

		ctx := context.Background()
		if _, err := sup.StartGeneration(ctx); err != nil {
			t.Fatalf("StartGeneration: %v", err)
		}
		rec1, _ := sup.ActiveGeneration()

		queuedConn, err := net.Dial("unix", rec1.CaptureSocketPath)
		if err != nil {
			t.Fatalf("dial queued peer: %v", err)
		}
		defer func() { _ = queuedConn.Close() }()

		if err := sup.RetireActive(ctx); err != nil {
			t.Fatalf("RetireActive: %v", err)
		}

		if err := queuedConn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
			t.Fatalf("SetReadDeadline: %v", err)
		}
		buf := make([]byte, 1)
		_, readErr := queuedConn.Read(buf)
		if readErr == nil {
			t.Fatal("expected queued unaccepted peer to observe terminal close/reset")
		}
		if !errors.Is(readErr, io.EOF) && !errors.Is(readErr, syscall.ECONNRESET) {
			t.Fatalf("queued peer read err = %v, want EOF or ECONNRESET", readErr)
		}

		if c, derr := net.Dial("unix", rec1.CaptureSocketPath); derr == nil {
			_ = c.Close()
			t.Fatal("expected dial to retired socket path to fail")
		}
	})
}

// Proof 5: Delayed duplicate gen-1 cleanup running concurrently with live gen-2
// streaming does not disturb gen-2.
func TestSupervisorDelayedOldGenerationCleanupIsolation(t *testing.T) {
	t.Parallel()
	x := newWorld(t)
	root := protectedTestRoot(t)
	reg := NewCaptureRegistry()

	var attemptNum atomic.Int32
	spawn1 := newHelperSpawner(t, "normal", 0x51, "", nil)
	spawn2 := newHelperSpawner(t, "normal", 0x52, "", nil)

	sup, err := NewSupervisor(SupervisorConfig{
		Registry:               reg,
		RootDir:                root,
		ChildExitRetireTimeout: 5 * time.Second,
		Spawn: func(ctx context.Context, spec ChildLaunchSpec) (*SpawnedChild, error) {
			if attemptNum.Add(1) == 1 {
				return spawn1(ctx, spec)
			}
			return spawn2(ctx, spec)
		},
	})
	if err != nil {
		t.Fatalf("NewSupervisor: %v", err)
	}

	ctx := context.Background()
	if _, err := sup.StartGeneration(ctx); err != nil {
		t.Fatalf("StartGeneration gen1: %v", err)
	}
	rec1, _ := sup.ActiveGeneration()
	if err := sup.RetireActive(ctx); err != nil {
		t.Fatalf("RetireActive gen1: %v", err)
	}

	if _, err := sup.StartGeneration(ctx); err != nil {
		t.Fatalf("StartGeneration gen2: %v", err)
	}
	rec2, _ := sup.ActiveGeneration()
	if rec1.AttemptDir == rec2.AttemptDir {
		t.Fatal("gen1 and gen2 must have distinct attempt directories")
	}

	g := newCaptureGuest(x, reg, nil)
	wel, _ := x.connect(g)
	v, _, _ := x.openRunning(wel, time.Minute)

	if err := os.Mkdir(rec1.AttemptDir, 0o700); err != nil {
		t.Fatalf("recreate stale gen1 dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(rec1.AttemptDir, "stale"), []byte("x"), 0o600); err != nil {
		t.Fatalf("write stale file: %v", err)
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_ = sup.cleanupAttemptDir(rec1.AttemptDir)
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 5; i++ {
			v.write(fbUpdateRequest(true))
			if m := v.frame(); m != 0x52 {
				t.Errorf("gen2 frame marker = %x, want 52", m)
				return
			}
		}
	}()
	wg.Wait()

	if _, err := os.Lstat(rec1.AttemptDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("delayed gen1 dir should be removed: %v", err)
	}
	if _, err := os.Lstat(rec2.CaptureSocketPath); err != nil {
		t.Fatalf("gen2 capture socket disturbed by delayed gen1 cleanup: %v", err)
	}

	if err := sup.RetireActive(ctx); err != nil {
		t.Fatalf("RetireActive gen2: %v", err)
	}
}

// Proof 6: Split proof (honest #13142 boundary, zero grant protocol changes):
// (6a) Bound gen-1 leased streams close cleanly on gen-1 retirement and cannot
// continue on gen-2.
// (6b) A freshly authorized Hub watch grant opens and delivers filtered frames
// cleanly on gen-2.
func TestSupervisorSplitRotationStreamClosureAndFreshGrant(t *testing.T) {
	t.Parallel()
	x := newWorld(t)
	root := protectedTestRoot(t)
	reg := NewCaptureRegistry()

	var attemptNum atomic.Int32
	spawn1 := newHelperSpawner(t, "normal", 0x61, "", nil)
	spawn2 := newHelperSpawner(t, "normal", 0x62, "", nil)

	sup, err := NewSupervisor(SupervisorConfig{
		Registry:               reg,
		RootDir:                root,
		ChildExitRetireTimeout: 5 * time.Second,
		Spawn: func(ctx context.Context, spec ChildLaunchSpec) (*SpawnedChild, error) {
			if attemptNum.Add(1) == 1 {
				return spawn1(ctx, spec)
			}
			return spawn2(ctx, spec)
		},
	})
	if err != nil {
		t.Fatalf("NewSupervisor: %v", err)
	}

	ctx := context.Background()
	if _, err := sup.StartGeneration(ctx); err != nil {
		t.Fatalf("StartGeneration gen1: %v", err)
	}

	var denied atomic.Int32
	g := newCaptureGuest(x, reg, nil)
	g.OnDeny = func(_ uint32, _ Denial) {
		denied.Add(1)
	}
	wel, rs := x.connect(g)

	// (6a) Open bound gen-1 leased stream and verify gen-1 frame delivery.
	v1, ids1, open1 := x.openRunning(wel, time.Minute)
	if open1.JTI == "" {
		t.Fatal("gen1 open grant claims missing JTI")
	}
	v1.write(fbUpdateRequest(true))
	if m := v1.frame(); m != 0x61 {
		t.Fatalf("gen1 frame marker = %x, want 61", m)
	}

	// Retire gen-1 -> bound stream shuts down cleanly and cannot continue.
	if err := sup.RetireActive(ctx); err != nil {
		t.Fatalf("RetireActive gen1: %v", err)
	}

	code, reason := closeCode(readClosed(t, v1.st))
	if code != conduit.CloseForbidden || reason != ReasonCaptureUnavail {
		t.Fatalf("gen1 stream close = %d %q, want %d %s", code, reason, conduit.CloseForbidden, ReasonCaptureUnavail)
	}
	if g.OpenStreams() != 0 {
		t.Fatalf("OpenStreams after gen1 retirement = %d, want 0", g.OpenStreams())
	}

	// (6b) Start gen-2, confirm gen-1 stream still cannot continue, and open a
	// freshly authorized Hub watch grant delivering filtered frames on gen-2.
	if _, err := sup.StartGeneration(ctx); err != nil {
		t.Fatalf("StartGeneration gen2: %v", err)
	}
	if _, werr := v1.st.Write(fbUpdateRequest(true)); werr == nil {
		t.Fatal("closed gen1 stream must not continue on gen2")
	}
	// Renewal on retired gen-1 stream must be refused (failure-path privacy:
	// boolean checks with fixed non-interpolating messages).
	tok := mintRenewalAt(t, x.signer, open1, ids1.StreamID, x.clk.Now(), x.clk.Now().Add(2*time.Minute))
	if len(tok) == 0 {
		t.Fatal("expected non-empty renewal token")
	}
	if err := rs.RefreshAuth(tok, ids1.StreamID); err != nil {
		t.Fatal("RefreshAuth delivery failed unexpectedly")
	}
	r := x.waitRenewal()
	if !r.until.IsZero() || !errors.Is(r.err, ErrUntracked) {
		t.Fatal("expected retired gen1 renewal to fail with zero deadline and ErrUntracked")
	}

	v2, _, open2 := x.openRunning(wel, time.Minute)
	if open2.JTI == "" || open2.JTI == open1.JTI {
		t.Fatal("expected distinct fresh open grant for gen2")
	}
	// Verify watch-only RFB filter drops viewer KeyEvent (type 4) while keeping
	// gen-2 display frame delivery intact, and closes on unknown extension (127).
	v2.write([]byte{4, 1, 0, 0, 0, 0, 0, 0x41})
	v2.write(fbUpdateRequest(true))
	if m := v2.frame(); m != 0x62 {
		t.Fatalf("gen2 frame marker = %x, want 62", m)
	}
	if denied.Load() == 0 {
		t.Fatal("expected OnDeny callback to observe refused viewer KeyEvent on gen2")
	}
	v2.write([]byte{127, 0, 0, 0})
	fcode, freason := closeCode(readClosed(t, v2.st))
	if fcode != conduit.CloseForbidden || freason != ReasonWatchOnly {
		t.Fatalf("gen2 watch-only unknown extension close = %d %q, want %d %s", fcode, freason, conduit.CloseForbidden, ReasonWatchOnly)
	}

	if err := sup.RetireActive(ctx); err != nil {
		t.Fatalf("RetireActive gen2: %v", err)
	}
}

// TestSupervisorUnaccountedListenerReplacementFailClosed verifies that an
// unchanged listener pair retires cleanly (permitted control), whereas an
// unaccounted replacement inode at a recorded socket path fails closed as
// UNKNOWN, preserves the attempt dir, blocks both StartGeneration and plain
// Recover even after inventory becomes clean, and unlocks only via
// RecoverUnknown with a non-empty attestation.
func TestSupervisorUnaccountedListenerReplacementFailClosed(t *testing.T) {
	t.Parallel()
	root := protectedTestRoot(t)
	reg := NewCaptureRegistry()
	faultInv := &faultProcInventory{real: linuxProcInventory{}}

	sup, err := NewSupervisor(SupervisorConfig{
		Registry:               reg,
		RootDir:                root,
		ChildExitRetireTimeout: 5 * time.Second,
		ShutdownTimeout:        5 * time.Second,
		Spawn:                  newHelperSpawner(t, "normal", 0x71, "", nil),
	})
	if err != nil {
		t.Fatalf("NewSupervisor: %v", err)
	}
	sup.inv = faultInv

	ctx := context.Background()

	// Permitted control: unchanged recorded listener pair retires cleanly.
	gen1, err := sup.StartGeneration(ctx)
	if err != nil {
		t.Fatalf("StartGeneration gen1: %v", err)
	}
	rec1, ok := sup.ActiveGeneration()
	if !ok {
		t.Fatal("expected active gen1 record")
	}
	if err := sup.RetireActive(ctx); err != nil {
		t.Fatalf("permitted control RetireActive gen1: %v", err)
	}
	if sup.ContainmentState() != ContainmentClear {
		t.Fatalf("permitted control ContainmentState = %v, want ContainmentClear", sup.ContainmentState())
	}
	if _, err := os.Lstat(rec1.AttemptDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("permitted control attempt dir should be removed: %v", err)
	}

	// Unaccounted replacement case: inject a different listening inode at the
	// recorded capture socket path while gen-2 is alive.
	gen2, err := sup.StartGeneration(ctx)
	if err != nil || gen2 != gen1+1 {
		t.Fatalf("StartGeneration gen2 = (%d, %v), want (%d, nil)", gen2, err, gen1+1)
	}
	rec2, ok := sup.ActiveGeneration()
	if !ok {
		t.Fatal("expected active gen2 record")
	}
	replacementInode := rec2.CaptureInode + 100001
	if replacementInode == rec2.ControlInode {
		replacementInode++
	}
	faultInv.mu.Lock()
	faultInv.extraEntries = []unixSocketEntry{{
		Inode: replacementInode,
		Flags: unixAcceptCon,
		Type:  unixSockStream,
		State: unixStateUncon,
		Path:  rec2.CaptureSocketPath,
	}}
	faultInv.mu.Unlock()

	err = sup.RetireActive(ctx)
	if !errors.Is(err, ErrSupervisorContainmentUnknown) {
		t.Fatalf("RetireActive with unaccounted replacement = %v, want ErrSupervisorContainmentUnknown", err)
	}
	assertSafeErrorString(t, err,
		rec2.AttemptDir,
		rec2.CaptureSocketPath,
		strconv.Itoa(rec2.ChildPID),
		strconv.FormatUint(rec2.CaptureInode, 10),
		strconv.FormatUint(replacementInode, 10),
	)
	if sup.ContainmentState() != ContainmentUnknown {
		t.Fatalf("ContainmentState = %v, want ContainmentUnknown", sup.ContainmentState())
	}
	if _, err := os.Lstat(rec2.AttemptDir); err != nil {
		t.Fatalf("expected preserved attempt dir on unaccounted replacement: %v", err)
	}
	if _, err := sup.StartGeneration(ctx); !errors.Is(err, ErrSupervisorContainmentUnknown) {
		t.Fatalf("blocked StartGeneration = %v, want ErrSupervisorContainmentUnknown", err)
	}

	// Clear injected replacement so /proc/net/unix is completely clean: plain
	// Recover must still return ErrSupervisorContainmentUnknown because an
	// unaccounted replacement occurred.
	faultInv.mu.Lock()
	faultInv.extraEntries = nil
	faultInv.mu.Unlock()

	if err := sup.Recover(ctx); !errors.Is(err, ErrSupervisorContainmentUnknown) {
		t.Fatalf("Recover after clean inventory = %v, want ErrSupervisorContainmentUnknown", err)
	}
	if _, err := sup.StartGeneration(ctx); !errors.Is(err, ErrSupervisorContainmentUnknown) {
		t.Fatalf("StartGeneration after failed Recover = %v, want ErrSupervisorContainmentUnknown", err)
	}

	// Only RecoverUnknown with a non-empty attestation clears ContainmentUnknown.
	if err := sup.RecoverUnknown(ctx, RecoveryAttestation{}); !errors.Is(err, ErrSupervisorRecoveryRequired) {
		t.Fatalf("RecoverUnknown empty attestation = %v, want ErrSupervisorRecoveryRequired", err)
	}
	if err := sup.RecoverUnknown(ctx, RecoveryAttestation{
		IndependentContainmentVerified: true,
		Reason:                         "verified no surviving replacement listener externally",
	}); err != nil {
		t.Fatalf("RecoverUnknown: %v", err)
	}
	if _, err := os.Lstat(rec2.AttemptDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("attempt dir should be removed after RecoverUnknown: %v", err)
	}

	gen3, err := sup.StartGeneration(ctx)
	if err != nil || gen3 != gen2+1 {
		t.Fatalf("StartGeneration gen3 = (%d, %v), want (%d, nil)", gen3, err, gen2+1)
	}
	if err := sup.RetireActive(ctx); err != nil {
		t.Fatalf("RetireActive gen3: %v", err)
	}
}

// TestSupervisorTeardownKillOnCanceledOrExpiredContext verifies that failed
// startup teardown derives a bounded non-canceled context so Kill escalation
// still terminates and reaps the child when the caller context is canceled,
// and that terminateAndReap invokes Kill when given an already-expired context.
func TestSupervisorTeardownKillOnCanceledOrExpiredContext(t *testing.T) {
	t.Parallel()

	t.Run("CanceledCallerContextDuringFailedStartup", func(t *testing.T) {
		t.Parallel()
		root := protectedTestRoot(t)
		reg := NewCaptureRegistry()

		baseSpawn := newHelperSpawner(t, "normal", 0x72, "", nil)
		var killCount atomic.Int32
		sup, err := NewSupervisor(SupervisorConfig{
			Registry:               reg,
			RootDir:                root,
			ChildExitRetireTimeout: 5 * time.Second,
			ShutdownTimeout:        120 * time.Millisecond,
			Spawn: func(ctx context.Context, spec ChildLaunchSpec) (*SpawnedChild, error) {
				ch, serr := baseSpawn(ctx, spec)
				if serr != nil {
					return nil, serr
				}
				origKill := ch.Kill
				// Ignore graceful Terminate so Kill escalation is required.
				ch.Terminate = func() error { return nil }
				ch.Kill = func() error {
					killCount.Add(1)
					return origKill()
				}
				return ch, nil
			},
		})
		if err != nil {
			t.Fatalf("NewSupervisor: %v", err)
		}

		callerCtx, cancelCaller := context.WithCancel(context.Background())
		var recorded GenerationRecord
		sup.onBeforePublish = func(rec GenerationRecord) error {
			recorded = rec
			cancelCaller()
			return errors.New("simulated publish failure after caller cancel")
		}

		if _, err := sup.StartGeneration(callerCtx); !errors.Is(err, ErrSupervisorStartupFailed) {
			t.Fatalf("StartGeneration with canceled caller ctx = %v, want ErrSupervisorStartupFailed", err)
		}
		if killCount.Load() == 0 {
			t.Fatal("expected Kill escalation during failed-startup teardown despite canceled caller ctx")
		}
		if sup.ContainmentState() != ContainmentClear {
			t.Fatalf("ContainmentState = %v, want ContainmentClear", sup.ContainmentState())
		}
		if _, err := os.Lstat(recorded.AttemptDir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("attempt dir should be cleaned after bounded teardown: %v", err)
		}
	})

	t.Run("ExpiredContextEscalatesToKill", func(t *testing.T) {
		t.Parallel()
		root := protectedTestRoot(t)
		reg := NewCaptureRegistry()

		baseSpawn := newHelperSpawner(t, "normal", 0x73, "", nil)
		sup, err := NewSupervisor(SupervisorConfig{
			Registry:               reg,
			RootDir:                root,
			ChildExitRetireTimeout: 5 * time.Second,
			Spawn:                  baseSpawn,
		})
		if err != nil {
			t.Fatalf("NewSupervisor: %v", err)
		}

		attemptDir := makeGenDir(t, root, "attempt-expired", 0o700)
		spec := ChildLaunchSpec{
			AttemptID:         99,
			AttemptDir:        attemptDir,
			CaptureSocketPath: filepath.Join(attemptDir, "capture.sock"),
			ControlSocketPath: filepath.Join(attemptDir, "control.sock"),
		}
		ch, err := baseSpawn(context.Background(), spec)
		if err != nil {
			t.Fatalf("spawn: %v", err)
		}
		if err := ch.Ready(context.Background()); err != nil {
			t.Fatalf("ready: %v", err)
		}

		var killCalled atomic.Int32
		origKill := ch.Kill
		ch.Terminate = func() error { return nil }
		ch.Kill = func() error {
			killCalled.Add(1)
			return origKill()
		}
		handle := &childHandle{child: ch, exitCh: make(chan struct{})}
		go func() {
			_ = ch.Wait()
			close(handle.exitCh)
		}()

		expiredCtx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()

		err = sup.terminateAndReap(expiredCtx, handle)
		if err != nil && !errors.Is(err, ErrSupervisorShutdownTimeout) {
			t.Fatalf("terminateAndReap with expired ctx = %v, want nil or ErrSupervisorShutdownTimeout", err)
		}
		if killCalled.Load() == 0 {
			t.Fatal("expected Kill to be invoked when context is already expired")
		}
		select {
		case <-handle.exitCh:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for killed child to be reaped")
		}
	})
}

// TestSupervisorPostExitSurvivingBoundPathDifferentInode verifies that if a
// listening stream socket with a different inode survives at a recorded attempt
// socket path after child exit and reap, verifyListenersAbsent fails closed as
// UNKNOWN and requires RecoverUnknown (plain Recover cannot clear it).
func TestSupervisorPostExitSurvivingBoundPathDifferentInode(t *testing.T) {
	t.Parallel()
	root := protectedTestRoot(t)
	reg := NewCaptureRegistry()
	faultInv := &faultProcInventory{real: linuxProcInventory{}}

	var ctrl *helperChildControl
	sup, err := NewSupervisor(SupervisorConfig{
		Registry:               reg,
		RootDir:                root,
		ChildExitRetireTimeout: 5 * time.Second,
		ShutdownTimeout:        5 * time.Second,
		Spawn: newHelperSpawner(t, "normal", 0x74, "", func(c *helperChildControl) {
			ctrl = c
		}),
	})
	if err != nil {
		t.Fatalf("NewSupervisor: %v", err)
	}
	sup.inv = faultInv

	ctx := context.Background()
	gen1, err := sup.StartGeneration(ctx)
	if err != nil {
		t.Fatalf("StartGeneration gen1: %v", err)
	}
	rec1, ok := sup.ActiveGeneration()
	if !ok {
		t.Fatal("expected active gen1 record")
	}

	// Bind a lease so we can deterministically wait until the child has exited
	// and watchChildExit has started, ensuring RetireActive enters Barrier 3
	// (verifyListenersAbsent) with owned.handle.exited() == true.
	conn, lease, err := reg.Acquire(ctx)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	childExited := make(chan struct{})
	if err := lease.Bind(func() {
		close(childExited)
		_ = conn.Close()
		lease.Release()
	}); err != nil {
		t.Fatalf("Bind: %v", err)
	}

	ctrl.send("EXIT")
	select {
	case <-childExited:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for child exit")
	}

	survivingInode := rec1.ControlInode + 200002
	if survivingInode == rec1.CaptureInode {
		survivingInode++
	}
	faultInv.mu.Lock()
	faultInv.extraEntries = []unixSocketEntry{{
		Inode: survivingInode,
		Flags: unixAcceptCon,
		Type:  unixSockStream,
		State: unixStateUncon,
		Path:  rec1.ControlSocketPath,
	}}
	faultInv.mu.Unlock()

	err = sup.RetireActive(ctx)
	if !errors.Is(err, ErrSupervisorContainmentUnknown) {
		t.Fatalf("RetireActive with post-exit surviving bound path = %v, want ErrSupervisorContainmentUnknown", err)
	}
	assertSafeErrorString(t, err,
		rec1.AttemptDir,
		rec1.ControlSocketPath,
		strconv.Itoa(rec1.ChildPID),
		strconv.FormatUint(survivingInode, 10),
	)
	if sup.ContainmentState() != ContainmentUnknown {
		t.Fatalf("ContainmentState = %v, want ContainmentUnknown", sup.ContainmentState())
	}
	if _, err := os.Lstat(rec1.AttemptDir); err != nil {
		t.Fatalf("expected preserved attempt dir: %v", err)
	}
	if _, err := sup.StartGeneration(ctx); !errors.Is(err, ErrSupervisorContainmentUnknown) {
		t.Fatalf("blocked StartGeneration = %v, want ErrSupervisorContainmentUnknown", err)
	}

	// Even after /proc/net/unix becomes clean, plain Recover must refuse.
	faultInv.mu.Lock()
	faultInv.extraEntries = nil
	faultInv.mu.Unlock()

	if err := sup.Recover(ctx); !errors.Is(err, ErrSupervisorContainmentUnknown) {
		t.Fatalf("plain Recover after post-exit surviving bound path = %v, want ErrSupervisorContainmentUnknown", err)
	}

	if err := sup.RecoverUnknown(ctx, RecoveryAttestation{
		IndependentContainmentVerified: true,
		Reason:                         "verified no surviving bound socket externally",
	}); err != nil {
		t.Fatalf("RecoverUnknown: %v", err)
	}
	if _, err := os.Lstat(rec1.AttemptDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("attempt dir should be cleaned after RecoverUnknown: %v", err)
	}

	gen2, err := sup.StartGeneration(ctx)
	if err != nil || gen2 != gen1+1 {
		t.Fatalf("StartGeneration gen2 = (%d, %v), want (%d, nil)", gen2, err, gen1+1)
	}
	if err := sup.RetireActive(ctx); err != nil {
		t.Fatalf("RetireActive gen2: %v", err)
	}
}

func TestSupervisorCleanupFailureDuringRetireActive(t *testing.T) {
	t.Parallel()
	root := protectedTestRoot(t)
	reg := NewCaptureRegistry()

	var waitCalls atomic.Int32
	baseSpawn := newHelperSpawner(t, "normal", 0x81, "", nil)
	sup, err := NewSupervisor(SupervisorConfig{
		Registry:               reg,
		RootDir:                root,
		ChildExitRetireTimeout: 5 * time.Second,
		ShutdownTimeout:        5 * time.Second,
		Spawn: func(ctx context.Context, spec ChildLaunchSpec) (*SpawnedChild, error) {
			ch, serr := baseSpawn(ctx, spec)
			if serr != nil {
				return nil, serr
			}
			origWait := ch.Wait
			ch.Wait = func() error {
				waitCalls.Add(1)
				return origWait()
			}
			return ch, nil
		},
	})
	if err != nil {
		t.Fatalf("NewSupervisor: %v", err)
	}

	var retireCallbackHookCalls atomic.Int32
	reg.onRetireBeforeCallbacks = func(uint64) {
		retireCallbackHookCalls.Add(1)
	}

	var removeStep atomic.Int32
	sup.removeAttemptDir = func(dir string) error {
		switch removeStep.Add(1) {
		case 1:
			return fmt.Errorf("injected removal failure on %s", dir)
		case 2:
			// Simulate silent no-op removal so Lstat absence check must catch it.
			return nil
		default:
			return os.RemoveAll(dir)
		}
	}

	ctx := context.Background()
	gen1, err := sup.StartGeneration(ctx)
	if err != nil {
		t.Fatalf("StartGeneration gen1: %v", err)
	}
	rec1, _ := sup.ActiveGeneration()

	// Step 1: RetireActive fails cleanup -> ContainmentBlocked, record & dir retained.
	err = sup.RetireActive(ctx)
	if !errors.Is(err, ErrSupervisorContainmentBlocked) {
		t.Fatalf("RetireActive with cleanup failure = %v, want ErrSupervisorContainmentBlocked", err)
	}
	assertSafeErrorString(t, err,
		rec1.AttemptDir,
		rec1.CaptureSocketPath,
		strconv.Itoa(rec1.ChildPID),
		strconv.FormatUint(rec1.CaptureInode, 10),
	)
	if sup.ContainmentState() != ContainmentBlocked {
		t.Fatalf("ContainmentState = %v, want ContainmentBlocked", sup.ContainmentState())
	}
	if _, ok := sup.BlockedEvidence(); !ok {
		t.Fatal("expected preserved BlockedEvidence after cleanup failure")
	}
	if _, statErr := os.Lstat(rec1.AttemptDir); statErr != nil {
		t.Fatalf("expected attempt dir still on disk: %v", statErr)
	}
	if _, err := sup.StartGeneration(ctx); !errors.Is(err, ErrSupervisorContainmentBlocked) {
		t.Fatalf("blocked StartGeneration = %v, want ErrSupervisorContainmentBlocked", err)
	}
	waitsAfterRetire := waitCalls.Load()
	retiresAfterRetire := retireCallbackHookCalls.Load()

	// Step 2: Recover fails when dir still exists after nil-returning removeAttemptDir.
	if err := sup.Recover(ctx); !errors.Is(err, ErrSupervisorContainmentBlocked) {
		t.Fatalf("Recover with unconfirmed absence = %v, want ErrSupervisorContainmentBlocked", err)
	}
	if sup.ContainmentState() != ContainmentBlocked {
		t.Fatalf("ContainmentState after failed Recover = %v, want ContainmentBlocked", sup.ContainmentState())
	}
	if waitCalls.Load() != waitsAfterRetire {
		t.Fatalf("extra Wait calls during Recover retry: got %d, want %d", waitCalls.Load(), waitsAfterRetire)
	}
	if retireCallbackHookCalls.Load() != retiresAfterRetire {
		t.Fatalf("duplicate Retire during Recover retry: got %d, want %d", retireCallbackHookCalls.Load(), retiresAfterRetire)
	}

	// Step 3: Removal succeeds -> Recover clears block and successor StartGeneration succeeds.
	if err := sup.Recover(ctx); err != nil {
		t.Fatalf("Recover once removal succeeds: %v", err)
	}
	if sup.ContainmentState() != ContainmentClear {
		t.Fatalf("ContainmentState = %v, want ContainmentClear", sup.ContainmentState())
	}
	if _, statErr := os.Lstat(rec1.AttemptDir); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("attempt dir should be absent after Recover: %v", statErr)
	}

	gen2, err := sup.StartGeneration(ctx)
	if err != nil || gen2 != gen1+1 {
		t.Fatalf("StartGeneration gen2 = (%d, %v), want (%d, nil)", gen2, err, gen1+1)
	}
	if err := sup.RetireActive(ctx); err != nil {
		t.Fatalf("RetireActive gen2: %v", err)
	}
}

func TestSupervisorCleanupFailurePreSpawnDistinction(t *testing.T) {
	t.Parallel()

	t.Run("FailedMkdirLeavesContainmentClear", func(t *testing.T) {
		t.Parallel()
		root := protectedTestRoot(t)
		reg := NewCaptureRegistry()

		// Pre-create attempt-1 so os.Mkdir fails before any owned dir is created.
		preExisting := makeGenDir(t, root, "attempt-1", 0o700)
		t.Cleanup(func() { _ = os.RemoveAll(preExisting) })

		sup, err := NewSupervisor(SupervisorConfig{
			Registry:               reg,
			RootDir:                root,
			ChildExitRetireTimeout: 5 * time.Second,
			Spawn:                  newHelperSpawner(t, "normal", 0x82, "", nil),
		})
		if err != nil {
			t.Fatalf("NewSupervisor: %v", err)
		}

		ctx := context.Background()
		if _, err := sup.StartGeneration(ctx); !errors.Is(err, ErrSupervisorStartupFailed) {
			t.Fatalf("failed Mkdir StartGeneration = %v, want ErrSupervisorStartupFailed", err)
		}
		if sup.ContainmentState() != ContainmentClear {
			t.Fatalf("ContainmentState after failed Mkdir = %v, want ContainmentClear", sup.ContainmentState())
		}
		if _, ok := sup.BlockedEvidence(); ok {
			t.Fatal("failed Mkdir must not record BlockedEvidence")
		}

		// Subsequent StartGeneration (attempt-2) succeeds.
		gen1, err := sup.StartGeneration(ctx)
		if err != nil || gen1 != 1 {
			t.Fatalf("next StartGeneration = (%d, %v), want (1, nil)", gen1, err)
		}
		if err := sup.RetireActive(ctx); err != nil {
			t.Fatalf("RetireActive: %v", err)
		}
	})

	t.Run("Branch2aSpawnFailureCleanupFailureBlocksUntilRecover", func(t *testing.T) {
		t.Parallel()
		root := protectedTestRoot(t)
		reg := NewCaptureRegistry()

		var retireHookCalls atomic.Int32
		reg.onRetireBeforeCallbacks = func(uint64) {
			retireHookCalls.Add(1)
		}

		var failFirstSpawn atomic.Bool
		failFirstSpawn.Store(true)
		realSpawn := newHelperSpawner(t, "normal", 0x83, "", nil)

		sup, err := NewSupervisor(SupervisorConfig{
			Registry:               reg,
			RootDir:                root,
			ChildExitRetireTimeout: 5 * time.Second,
			Spawn: func(ctx context.Context, spec ChildLaunchSpec) (*SpawnedChild, error) {
				if failFirstSpawn.Swap(false) {
					return nil, errors.New("simulated pre-process spawn failure")
				}
				return realSpawn(ctx, spec)
			},
		})
		if err != nil {
			t.Fatalf("NewSupervisor: %v", err)
		}

		var removeStep atomic.Int32
		sup.removeAttemptDir = func(dir string) error {
			if removeStep.Add(1) <= 2 {
				return fmt.Errorf("injected cleanup error on %s", dir)
			}
			return os.RemoveAll(dir)
		}

		ctx := context.Background()
		_, err = sup.StartGeneration(ctx)
		if !errors.Is(err, ErrSupervisorContainmentBlocked) {
			t.Fatalf("2a cleanup-fail StartGeneration = %v, want ErrSupervisorContainmentBlocked", err)
		}
		ev, ok := sup.BlockedEvidence()
		if !ok || ev.ChildPID != 0 || ev.Published || ev.PublishedID != 0 {
			t.Fatalf("unexpected pre-spawn BlockedEvidence: ok=%v pid=%d published=%v id=%d", ok, ev.ChildPID, ev.Published, ev.PublishedID)
		}
		assertSafeErrorString(t, err, ev.AttemptDir, ev.CaptureSocketPath)
		if sup.ContainmentState() != ContainmentBlocked {
			t.Fatalf("ContainmentState = %v, want ContainmentBlocked", sup.ContainmentState())
		}
		if _, statErr := os.Lstat(ev.AttemptDir); statErr != nil {
			t.Fatalf("expected attempt dir preserved on disk: %v", statErr)
		}
		if _, err := sup.StartGeneration(ctx); !errors.Is(err, ErrSupervisorContainmentBlocked) {
			t.Fatalf("blocked StartGeneration = %v, want ErrSupervisorContainmentBlocked", err)
		}

		// Repeated Recover failure keeps ContainmentBlocked.
		if err := sup.Recover(ctx); !errors.Is(err, ErrSupervisorContainmentBlocked) {
			t.Fatalf("first Recover = %v, want ErrSupervisorContainmentBlocked", err)
		}
		if sup.ContainmentState() != ContainmentBlocked {
			t.Fatalf("ContainmentState after failed Recover = %v, want ContainmentBlocked", sup.ContainmentState())
		}

		// Once removal succeeds, Recover clears without calling Retire.
		if err := sup.Recover(ctx); err != nil {
			t.Fatalf("second Recover: %v", err)
		}
		if retireHookCalls.Load() != 0 {
			t.Fatalf("Retire must not be called for pre-spawn cleanup: got %d", retireHookCalls.Load())
		}
		if _, _, aerr := reg.Acquire(ctx); !errors.Is(aerr, ErrCaptureUnavailable) {
			t.Fatalf("registry should remain untouched, Acquire = %v", aerr)
		}
		if _, statErr := os.Lstat(ev.AttemptDir); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("attempt dir should be removed after Recover: %v", statErr)
		}

		gen1, err := sup.StartGeneration(ctx)
		if err != nil || gen1 != 1 {
			t.Fatalf("StartGeneration after Recover = (%d, %v), want (1, nil)", gen1, err)
		}
		if err := sup.RetireActive(ctx); err != nil {
			t.Fatalf("RetireActive: %v", err)
		}
	})
}

func TestSupervisorCleanupFailureAfterBothInodesBeforePublish(t *testing.T) {
	t.Parallel()
	root := protectedTestRoot(t)
	reg := NewCaptureRegistry()

	var retireHookCalls atomic.Int32
	reg.onRetireBeforeCallbacks = func(uint64) {
		retireHookCalls.Add(1)
	}

	sup, err := NewSupervisor(SupervisorConfig{
		Registry:               reg,
		RootDir:                root,
		ChildExitRetireTimeout: 5 * time.Second,
		Spawn:                  newHelperSpawner(t, "normal", 0x84, "", nil),
	})
	if err != nil {
		t.Fatalf("NewSupervisor: %v", err)
	}

	var failPublishOnce atomic.Bool
	failPublishOnce.Store(true)
	sup.onBeforePublish = func(GenerationRecord) error {
		if failPublishOnce.Swap(false) {
			return errors.New("simulated publish failure")
		}
		return nil
	}

	var removeStep atomic.Int32
	sup.removeAttemptDir = func(dir string) error {
		if removeStep.Add(1) == 1 {
			return fmt.Errorf("injected 2b cleanup failure on %s", dir)
		}
		return os.RemoveAll(dir)
	}

	ctx := context.Background()
	_, err = sup.StartGeneration(ctx)
	if !errors.Is(err, ErrSupervisorContainmentBlocked) {
		t.Fatalf("2b cleanup-fail StartGeneration = %v, want ErrSupervisorContainmentBlocked", err)
	}
	ev, ok := sup.BlockedEvidence()
	if !ok || ev.Published || ev.PublishedID != 0 || ev.CaptureInode == 0 || ev.ControlInode == 0 {
		t.Fatalf("unexpected 2b BlockedEvidence: ok=%v published=%v", ok, ev.Published)
	}
	assertSafeErrorString(t, err,
		ev.AttemptDir,
		ev.CaptureSocketPath,
		strconv.Itoa(ev.ChildPID),
		strconv.FormatUint(ev.CaptureInode, 10),
	)
	if sup.ContainmentState() != ContainmentBlocked {
		t.Fatalf("ContainmentState = %v, want ContainmentBlocked", sup.ContainmentState())
	}
	if _, err := sup.StartGeneration(ctx); !errors.Is(err, ErrSupervisorContainmentBlocked) {
		t.Fatalf("blocked StartGeneration = %v, want ErrSupervisorContainmentBlocked", err)
	}

	if err := sup.Recover(ctx); err != nil {
		t.Fatalf("Recover once removal succeeds: %v", err)
	}
	if retireHookCalls.Load() != 0 {
		t.Fatalf("Retire must not be called for unpublished 2b record: got %d", retireHookCalls.Load())
	}
	if _, _, aerr := reg.Acquire(ctx); !errors.Is(aerr, ErrCaptureUnavailable) {
		t.Fatalf("registry should remain untouched, Acquire = %v", aerr)
	}

	gen1, err := sup.StartGeneration(ctx)
	if err != nil || gen1 != 1 {
		t.Fatalf("StartGeneration after Recover = (%d, %v), want (1, nil)", gen1, err)
	}
	if err := sup.RetireActive(ctx); err != nil {
		t.Fatalf("RetireActive: %v", err)
	}
}

func TestSupervisorRecoverUnknownContradictionAndCleanupFailure(t *testing.T) {
	t.Parallel()

	t.Run("ReadableInventoryContradictionWithZeroInodes", func(t *testing.T) {
		t.Parallel()
		root := protectedTestRoot(t)
		reg := NewCaptureRegistry()
		faultInv := &faultProcInventory{real: linuxProcInventory{}}

		var attemptNum atomic.Int32
		exitEarlySpawn := newHelperSpawner(t, "exit-before-listen", 0x85, "", nil)
		normalSpawn := newHelperSpawner(t, "normal", 0x86, "", nil)

		sup, err := NewSupervisor(SupervisorConfig{
			Registry:               reg,
			RootDir:                root,
			ChildExitRetireTimeout: 5 * time.Second,
			Spawn: func(ctx context.Context, spec ChildLaunchSpec) (*SpawnedChild, error) {
				if attemptNum.Add(1) == 1 {
					return exitEarlySpawn(ctx, spec)
				}
				return normalSpawn(ctx, spec)
			},
		})
		if err != nil {
			t.Fatalf("NewSupervisor: %v", err)
		}
		sup.inv = faultInv

		ctx := context.Background()
		if _, err := sup.StartGeneration(ctx); !errors.Is(err, ErrSupervisorContainmentUnknown) {
			t.Fatalf("StartGeneration 2c-zero = %v, want ErrSupervisorContainmentUnknown", err)
		}
		ev, ok := sup.BlockedEvidence()
		if !ok || ev.CaptureInode != 0 || ev.ControlInode != 0 {
			t.Fatalf("expected zero-inode 2c evidence: ok=%v", ok)
		}

		// Inject a live listening stream socket at the attempt's capture path.
		faultInv.mu.Lock()
		faultInv.extraEntries = []unixSocketEntry{{
			Inode: 999888777,
			Flags: unixAcceptCon,
			Type:  unixSockStream,
			State: unixStateUncon,
			Path:  ev.CaptureSocketPath,
		}}
		faultInv.mu.Unlock()

		// RecoverUnknown must refuse clearance while readable inventory shows a live socket at the path,
		// and preserve ContainmentUnknown + missingIdentities.
		err = sup.RecoverUnknown(ctx, RecoveryAttestation{
			IndependentContainmentVerified: true,
			Reason:                         "attempted attestation contradicted by live inventory",
		})
		if !errors.Is(err, ErrSupervisorContainmentBlocked) {
			t.Fatalf("contradicted RecoverUnknown = %v, want ErrSupervisorContainmentBlocked", err)
		}
		assertSafeErrorString(t, err, ev.AttemptDir, ev.CaptureSocketPath, "999888777")
		if sup.ContainmentState() != ContainmentUnknown {
			t.Fatalf("ContainmentState after contradicted RecoverUnknown = %v, want ContainmentUnknown", sup.ContainmentState())
		}
		if err := sup.Recover(ctx); !errors.Is(err, ErrSupervisorContainmentUnknown) {
			t.Fatalf("plain Recover must remain blocked with ErrSupervisorContainmentUnknown, got %v", err)
		}

		// Clear contradicting socket -> RecoverUnknown now succeeds.
		faultInv.mu.Lock()
		faultInv.extraEntries = nil
		faultInv.mu.Unlock()

		if err := sup.RecoverUnknown(ctx, RecoveryAttestation{
			IndependentContainmentVerified: true,
			Reason:                         "verified no surviving listeners externally",
		}); err != nil {
			t.Fatalf("RecoverUnknown after clearing contradiction: %v", err)
		}
		gen1, err := sup.StartGeneration(ctx)
		if err != nil || gen1 != 1 {
			t.Fatalf("StartGeneration after RecoverUnknown = (%d, %v), want (1, nil)", gen1, err)
		}
		if err := sup.RetireActive(ctx); err != nil {
			t.Fatalf("RetireActive: %v", err)
		}
	})

	t.Run("CleanupFailurePreservesUnknownState", func(t *testing.T) {
		t.Parallel()
		root := protectedTestRoot(t)
		reg := NewCaptureRegistry()

		var attemptNum atomic.Int32
		exitEarlySpawn := newHelperSpawner(t, "exit-before-listen", 0x87, "", nil)
		normalSpawn := newHelperSpawner(t, "normal", 0x88, "", nil)

		sup, err := NewSupervisor(SupervisorConfig{
			Registry:               reg,
			RootDir:                root,
			ChildExitRetireTimeout: 5 * time.Second,
			Spawn: func(ctx context.Context, spec ChildLaunchSpec) (*SpawnedChild, error) {
				if attemptNum.Add(1) == 1 {
					return exitEarlySpawn(ctx, spec)
				}
				return normalSpawn(ctx, spec)
			},
		})
		if err != nil {
			t.Fatalf("NewSupervisor: %v", err)
		}

		var removeStep atomic.Int32
		sup.removeAttemptDir = func(dir string) error {
			if removeStep.Add(1) <= 2 {
				return fmt.Errorf("injected RecoverUnknown cleanup failure on %s", dir)
			}
			return os.RemoveAll(dir)
		}

		ctx := context.Background()
		if _, err := sup.StartGeneration(ctx); !errors.Is(err, ErrSupervisorContainmentUnknown) {
			t.Fatalf("StartGeneration 2c-zero = %v, want ErrSupervisorContainmentUnknown", err)
		}
		ev, _ := sup.BlockedEvidence()

		attest := RecoveryAttestation{
			IndependentContainmentVerified: true,
			Reason:                         "verified no surviving listeners externally",
		}
		for i := 0; i < 2; i++ {
			err = sup.RecoverUnknown(ctx, attest)
			if !errors.Is(err, ErrSupervisorContainmentUnknown) {
				t.Fatalf("RecoverUnknown attempt %d with cleanup failure = %v, want ErrSupervisorContainmentUnknown", i+1, err)
			}
			assertSafeErrorString(t, err, ev.AttemptDir, ev.CaptureSocketPath)
			if sup.ContainmentState() != ContainmentUnknown {
				t.Fatalf("ContainmentState after RecoverUnknown cleanup failure = %v, want ContainmentUnknown", sup.ContainmentState())
			}
			if _, statErr := os.Lstat(ev.AttemptDir); statErr != nil {
				t.Fatalf("attempt dir should remain preserved: %v", statErr)
			}
			if _, err := sup.StartGeneration(ctx); !errors.Is(err, ErrSupervisorContainmentUnknown) {
				t.Fatalf("StartGeneration while UNKNOWN = %v, want ErrSupervisorContainmentUnknown", err)
			}
			if err := sup.Recover(ctx); !errors.Is(err, ErrSupervisorContainmentUnknown) {
				t.Fatalf("plain Recover must remain blocked while UNKNOWN: got %v", err)
			}
		}

		// Once removal succeeds, RecoverUnknown clears and unlocks StartGeneration.
		if err := sup.RecoverUnknown(ctx, attest); err != nil {
			t.Fatalf("RecoverUnknown once removal succeeds: %v", err)
		}
		if sup.ContainmentState() != ContainmentClear {
			t.Fatalf("ContainmentState = %v, want ContainmentClear", sup.ContainmentState())
		}
		if _, statErr := os.Lstat(ev.AttemptDir); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("attempt dir should be removed after RecoverUnknown: %v", statErr)
		}

		gen1, err := sup.StartGeneration(ctx)
		if err != nil || gen1 != 1 {
			t.Fatalf("StartGeneration after RecoverUnknown = (%d, %v), want (1, nil)", gen1, err)
		}
		if err := sup.RetireActive(ctx); err != nil {
			t.Fatalf("RetireActive: %v", err)
		}
	})
}

var _ = grant.StreamKindDesktopWatch
