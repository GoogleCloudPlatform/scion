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

package desktop

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// privTempDir returns a short 0700 directory (Unix socket paths are length
// limited, so t.TempDir() is too long on some hosts).
func privTempDir(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("", "fc")
	require.NoError(t, err)
	require.NoError(t, os.Chmod(d, 0o700))
	t.Cleanup(func() { _ = os.RemoveAll(d) })
	return d
}

func newTestConsole(t *testing.T, sockDir, stateDir string) *FixedConsole {
	t.Helper()
	fc, err := NewFixedConsoleForTest(FixedConsoleConfig{
		ConsoleID: "win-1",
		ProjectID: "proj-bound",
		Address:   "unix://" + filepath.Join(sockDir, "vnc.sock"),
		Password:  []byte("viewonly"),
		StateDir:  stateDir,
	})
	require.NoError(t, err)
	return fc
}

func TestFixedConsoleRejectsNonLoopbackAndBadAddresses(t *testing.T) {
	state := privTempDir(t)
	for _, addr := range []string{
		"0.0.0.0:5900", "10.1.2.3:5900", "example.com:5900", "localhost:5900", "127.0.0.1", "127.0.0.1:0",
		"unix://relative/vnc.sock", "unix:///tmp/../tmp/vnc.sock", "",
	} {
		_, err := NewFixedConsole(FixedConsoleConfig{ConsoleID: "c", ProjectID: "p", Address: addr, Password: []byte("pw"), StateDir: state})
		require.Error(t, err, addr)
		require.NotContains(t, err.Error(), "pw\"")
	}
	_, err := NewFixedConsole(FixedConsoleConfig{ConsoleID: "c", ProjectID: "p", Address: "127.0.0.1:5900", Password: []byte("pw"), StateDir: state})
	require.NoError(t, err)
	_, err = NewFixedConsole(FixedConsoleConfig{ConsoleID: "c", ProjectID: "p", Address: "[::1]:5900", Password: []byte("pw"), StateDir: state})
	require.NoError(t, err)
}

func TestFixedConsoleRejectsInsecureDirectoriesAndSymlinks(t *testing.T) {
	state := privTempDir(t)
	open := privTempDir(t)
	require.NoError(t, os.Chmod(open, 0o750))
	_, err := NewFixedConsole(FixedConsoleConfig{ConsoleID: "c", ProjectID: "p", Address: "unix://" + filepath.Join(open, "v.sock"), Password: []byte("pw"), StateDir: state})
	require.ErrorContains(t, err, "want 0700")

	real := privTempDir(t)
	link := filepath.Join(privTempDir(t), "link")
	require.NoError(t, os.Symlink(real, link))
	_, err = NewFixedConsole(FixedConsoleConfig{ConsoleID: "c", ProjectID: "p", Address: "unix://" + filepath.Join(link, "v.sock"), Password: []byte("pw"), StateDir: state})
	require.Error(t, err)
	// The directory itself being a symlink is refused (only the leaf is checked by Lstat).
	_, err = NewFixedConsole(FixedConsoleConfig{ConsoleID: "c", ProjectID: "p", Address: "unix://" + filepath.Join(real, "v.sock"), Password: []byte("pw"), StateDir: link})
	require.Error(t, err)

	require.NoError(t, os.Chmod(state, 0o755))
	_, err = NewFixedConsole(FixedConsoleConfig{ConsoleID: "c", ProjectID: "p", Address: "127.0.0.1:5900", Password: []byte("pw"), StateDir: state})
	require.ErrorContains(t, err, "want 0700")
}

func TestFixedConsolePasswordFilePermissions(t *testing.T) {
	d := privTempDir(t)
	p := filepath.Join(d, "pw")
	require.NoError(t, os.WriteFile(p, []byte("viewonly\n"), 0o600))
	got, err := LoadFixedConsolePassword(p)
	require.NoError(t, err)
	require.Equal(t, "viewonly", string(got))

	require.NoError(t, os.Chmod(p, 0o640))
	_, err = LoadFixedConsolePassword(p)
	require.ErrorContains(t, err, "want 0600")
	require.NotContains(t, err.Error(), "viewonly")

	require.NoError(t, os.Chmod(p, 0o600))
	link := filepath.Join(d, "pwlink")
	require.NoError(t, os.Symlink(p, link))
	_, err = LoadFixedConsolePassword(link)
	require.Error(t, err)

	empty := filepath.Join(d, "empty")
	require.NoError(t, os.WriteFile(empty, []byte("\n"), 0o600))
	_, err = LoadFixedConsolePassword(empty)
	require.Error(t, err)
}

func TestFixedConsoleFactoryIgnoresRequestArgsAndChecksSocket(t *testing.T) {
	sockDir, state := privTempDir(t), privTempDir(t)
	fc := newTestConsole(t, sockDir, state)
	factory := fc.SourceFactory()

	// No socket yet: fail closed.
	_, err := factory(context.Background(), "d", "a")
	require.Error(t, err)

	ln, err := net.Listen("unix", filepath.Join(sockDir, "vnc.sock"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	accepted := make(chan struct{}, 1)
	go func() {
		c, err := ln.Accept()
		if err == nil {
			accepted <- struct{}{}
			_ = c.Close()
		}
	}()

	// Hostile identifiers must not influence the dial target.
	srcIface, err := factory(context.Background(), "unix:///etc/passwd", "10.0.0.1:22")
	require.NoError(t, err)
	src := srcIface.(*RFBCaptureSource)
	require.True(t, src.WatchOnly())
	require.Equal(t, "unix://"+filepath.Join(sockDir, "vnc.sock"), src.addr)
	go func() { _ = src.Start(context.Background(), nil) }()
	select {
	case <-accepted:
	case <-time.After(3 * time.Second):
		t.Fatal("source did not dial the configured socket")
	}
	_ = src.Close()

	// A symlink in place of the socket is refused.
	require.NoError(t, os.Remove(filepath.Join(sockDir, "vnc.sock")))
	require.NoError(t, os.Symlink("/tmp", filepath.Join(sockDir, "vnc.sock")))
	_, err = factory(context.Background(), "d", "a")
	require.ErrorContains(t, err, "symlink")
}

func countingFactory(inner SourceFactory, n *atomic.Int32) SourceFactory {
	return func(ctx context.Context, d, a string) (CaptureSource, error) {
		n.Add(1)
		return inner(ctx, d, a)
	}
}

func newBoundManager(t *testing.T, fc *FixedConsole, calls *atomic.Int32) *BrokerDesktopManager {
	t.Helper()
	return NewBrokerDesktopManager(BrokerDesktopConfig{
		BrokerID:           "b1",
		TargetID:           "t1",
		SupportedWorkloads: []string{"agents", "desktops"},
		EnabledWorkloads:   []string{"agents", "desktops"},
		MaxDesktops:        1,
		SourceFactory: countingFactory(func(context.Context, string, string) (CaptureSource, error) {
			return NewSyntheticCaptureSource(MakeLiveTestFrame(16, 16, 1, 0x30)), nil
		}, calls),
		Binding: fc,
	})
}

func TestFixedConsoleProjectBindingBeforeAttachment(t *testing.T) {
	fc := newTestConsole(t, privTempDir(t), privTempDir(t))
	var calls atomic.Int32
	mgr := newBoundManager(t, fc, &calls)
	t.Cleanup(func() { _ = mgr.Close() })
	require.True(t, mgr.ExcludedFromAutoPlacement())

	_, err := mgr.ReserveAndCreate(context.Background(), "proj-other", "d1", "x", 1, 1)
	require.ErrorIs(t, err, ErrProjectBindingMismatch)
	require.Zero(t, calls.Load(), "a foreign project must be refused before the source is attached")
	used, _, _ := mgr.CapacitySnapshot()
	require.Zero(t, used, "a foreign project must not reserve capacity")

	_, err = mgr.ReserveAndCreate(context.Background(), "proj-bound", "d1", "x", 1, 1)
	require.NoError(t, err)

	_, err = mgr.ReserveAndCreate(context.Background(), "proj-bound", "d2", "y", 1, 1)
	require.ErrorIs(t, err, ErrDesktopCapacityExhausted)
}

func TestFixedConsoleBindingStaysRetiredAfterDeleteAndRestart(t *testing.T) {
	sockDir, state := privTempDir(t), privTempDir(t)
	var calls atomic.Int32
	mgr := newBoundManager(t, newTestConsole(t, sockDir, state), &calls)
	alloc, err := mgr.ReserveAndCreate(context.Background(), "proj-bound", "d1", "x", 1, 1)
	require.NoError(t, err)

	released, err := mgr.DeleteAllocation(alloc.AllocationID)
	require.NoError(t, err)
	require.True(t, released)

	// Same process: sequential reuse refused, factory not invoked again.
	before := calls.Load()
	_, err = mgr.ReserveAndCreate(context.Background(), "proj-bound", "d2", "y", 1, 1)
	require.ErrorIs(t, err, ErrBindingRetired)
	require.Equal(t, before, calls.Load())
	_ = mgr.Close()

	// Broker restart: a brand-new console and manager over the same state dir.
	var calls2 atomic.Int32
	mgr2 := newBoundManager(t, newTestConsole(t, sockDir, state), &calls2)
	t.Cleanup(func() { _ = mgr2.Close() })
	_, err = mgr2.ReserveAndCreate(context.Background(), "proj-bound", "d3", "z", 1, 1)
	require.ErrorIs(t, err, ErrBindingRetired)
	require.Zero(t, calls2.Load())

	// The marker is private and holds no credential.
	entries, err := os.ReadDir(state)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	fi, err := os.Stat(filepath.Join(state, entries[0].Name()))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), fi.Mode().Perm())
	body, err := os.ReadFile(filepath.Join(state, entries[0].Name()))
	require.NoError(t, err)
	require.NotContains(t, string(body), "viewonly")

	// Operator reprovisioning: clearing the marker admits the project again.
	require.NoError(t, os.Remove(filepath.Join(state, entries[0].Name())))
	_, err = mgr2.ReserveAndCreate(context.Background(), "proj-bound", "d4", "w", 1, 1)
	require.NoError(t, err)
}

func TestFixedConsoleDeleteAfterBrokerRestartStillRetires(t *testing.T) {
	sockDir, state := privTempDir(t), privTempDir(t)
	var calls atomic.Int32
	mgr := newBoundManager(t, newTestConsole(t, sockDir, state), &calls)
	_, err := mgr.ReserveAndCreate(context.Background(), "proj-bound", "d1", "x", 1, 1)
	require.NoError(t, err)
	_ = mgr.Close() // broker restarts: the allocation is gone from memory

	mgr2 := newBoundManager(t, newTestConsole(t, sockDir, state), &calls)
	t.Cleanup(func() { _ = mgr2.Close() })
	// The Hub's DELETE names an allocation the new process has never seen.
	released, err := mgr2.DeleteAllocation("allocation-from-before-restart")
	require.NoError(t, err)
	require.False(t, released)
	_, err = mgr2.ReserveAndCreate(context.Background(), "proj-bound", "d2", "y", 1, 1)
	require.ErrorIs(t, err, ErrBindingRetired)
}

// dialProbe counts connection attempts on a loopback TCP port and a Unix socket.
type dialProbe struct {
	tcpAddr string
	sock    string
	n       atomic.Int32
}

func newDialProbe(t *testing.T, sockDir string) *dialProbe {
	t.Helper()
	p := &dialProbe{sock: filepath.Join(sockDir, "vnc.sock")}
	tcp, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	p.tcpAddr = tcp.Addr().String()
	us, err := net.Listen("unix", p.sock)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tcp.Close(); _ = us.Close() })
	for _, ln := range []net.Listener{tcp, us} {
		go func(ln net.Listener) {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				p.n.Add(1)
				_ = c.Close()
			}
		}(ln)
	}
	return p
}

// Every fixed console built outside the test-fixture constructor is
// unverified: refused on create, never dialed, never charged.
func TestUnverifiedFixedConsoleRefusedWithoutDialOrCharge(t *testing.T) {
	sockDir := privTempDir(t)
	probe := newDialProbe(t, sockDir)
	for name, addr := range map[string]string{
		"unix":     "unix://" + probe.sock,
		"loopback": probe.tcpAddr,
	} {
		t.Run(name, func(t *testing.T) {
			fc, err := NewFixedConsole(FixedConsoleConfig{
				ConsoleID: "win-1", ProjectID: "proj-bound", Address: addr,
				Password: []byte("viewonly"), StateDir: privTempDir(t),
			})
			require.NoError(t, err)
			require.False(t, fc.SourceVerified())

			// The console's own factory refuses before dialing.
			_, err = fc.SourceFactory()(context.Background(), "d", "a")
			require.ErrorIs(t, err, ErrUnverifiedSource)

			// A manager built over the real factory refuses create (explicit,
			// reopen and recovery all enter ReserveAndCreate), even for the
			// bound project, and reserves nothing.
			mgr := NewBrokerDesktopManager(BrokerDesktopConfig{
				BrokerID: "b", SupportedWorkloads: []string{"desktops"}, EnabledWorkloads: []string{"desktops"},
				MaxDesktops: 1, SourceFactory: fc.SourceFactory(), Binding: fc,
			})
			t.Cleanup(func() { _ = mgr.Close() })
			require.True(t, mgr.SourceUnverified())
			require.False(t, mgr.SourceVerified())
			for _, proj := range []string{"proj-bound", "proj-other"} {
				for i := 0; i < 2; i++ { // second pass is the retry/recovery shape
					_, err = mgr.ReserveAndCreate(context.Background(), proj, "d1", "x", 1, 1)
					require.ErrorIs(t, err, ErrUnverifiedSource)
				}
			}
			used, _, _ := mgr.CapacitySnapshot()
			require.Zero(t, used, "no capacity charge for an unverified source")
			_, ok := mgr.GetByDesktopID("d1")
			require.False(t, ok)

			// Cleanup remains local-only: retire writes a marker and never
			// dials the console.
			_, err = mgr.DeleteAllocation("any")
			require.NoError(t, err)
			require.ErrorIs(t, fc.Admit("proj-bound"), ErrBindingRetired)
		})
	}
	require.Zero(t, probe.n.Load(), "no dial attempts for any unverified fixed endpoint")
}

func TestNewFixedConsoleForTestIsTestOnlyVerified(t *testing.T) {
	fc := newTestConsole(t, privTempDir(t), privTempDir(t))
	require.True(t, fc.SourceVerified())
}
