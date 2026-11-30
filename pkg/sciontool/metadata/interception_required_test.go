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

package metadata

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestConfigFromEnv_InterceptionRequired(t *testing.T) {
	tests := []struct {
		value string
		set   bool
		want  bool
	}{
		{value: "required", set: true, want: true},
		{value: "off", set: true, want: false},
		{value: "", set: true, want: false},
		{value: "REQUIRED", set: true, want: false},
		{set: false, want: false},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprintf("%q set=%v", tt.value, tt.set), func(t *testing.T) {
			t.Setenv("SCION_METADATA_MODE", "block")
			t.Setenv(InterceptionEnvVar, tt.value)
			if !tt.set {
				if err := os.Unsetenv(InterceptionEnvVar); err != nil {
					t.Fatal(err)
				}
			}
			cfg := ConfigFromEnv()
			if cfg == nil {
				t.Fatal("ConfigFromEnv() = nil, want a block-mode config")
			}
			if cfg.InterceptionRequired != tt.want {
				t.Errorf("InterceptionRequired = %v, want %v", cfg.InterceptionRequired, tt.want)
			}
		})
	}
}

func TestStartFailureIsFatal(t *testing.T) {
	listenErr := errors.New("metadata server listen: address already in use")
	interceptErr := fmt.Errorf("%w: filter rule: exit status 1", ErrInterceptionUnavailable)
	tests := []struct {
		name        string
		mode        string
		networkMode string
		err         error
		want        bool
	}{
		{name: "no error", mode: modeAssign, err: nil, want: false},
		{name: "assign bridge", mode: modeAssign, err: listenErr, want: true},
		{name: "assign host", mode: modeAssign, networkMode: "host", err: listenErr, want: true},
		{name: "block bridge", mode: modeBlock, err: listenErr, want: true},
		{name: "block host", mode: modeBlock, networkMode: "host", err: listenErr, want: false},
		{name: "block host interception unavailable", mode: modeBlock, networkMode: "host", err: interceptErr, want: true},
		{name: "block bridge interception unavailable", mode: modeBlock, err: interceptErr, want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Config{Mode: tt.mode, NetworkMode: tt.networkMode}
			if got := cfg.StartFailureIsFatal(tt.err); got != tt.want {
				t.Errorf("StartFailureIsFatal(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}

// stubInterception replaces the iptables helpers for one test and records
// whether each ran.
func stubInterception(t *testing.T, redirectErr, blockErr error) (redirectCalled, blockCalled *bool) {
	t.Helper()
	origRedirect, origBlock := runSetupIPTablesRedirect, runSetupMetadataBlock
	origHasIPv6, origIPv6Block := runNetnsHasIPv6, runSetupIPv6MetadataBlock
	t.Cleanup(func() {
		runSetupIPTablesRedirect, runSetupMetadataBlock = origRedirect, origBlock
		runNetnsHasIPv6, runSetupIPv6MetadataBlock = origHasIPv6, origIPv6Block
	})
	var r, b bool
	runSetupIPTablesRedirect = func(int) error {
		r = true
		return redirectErr
	}
	runSetupMetadataBlock = func() (blockMethod, error) {
		b = true
		if blockErr != nil {
			return blockNone, blockErr
		}
		return blockIPTables, nil
	}
	runNetnsHasIPv6 = func() bool { return false }
	runSetupIPv6MetadataBlock = func() error { return nil }
	return &r, &b
}

// observedListener wraps a net.Listener to record whether Close was called
// without relying on re-binding a released OS ephemeral port (which races
// with parallel test processes sharing the host's ephemeral port pool).
type observedListener struct {
	net.Listener
	closed atomic.Bool
}

func (l *observedListener) Close() error {
	l.closed.Store(true)
	return l.Listener.Close()
}

// observeListeners intercepts listenTCP for one test and returns a snapshot
// helper reporting every listener created and whether it was closed.
func observeListeners(t *testing.T) func() []*observedListener {
	t.Helper()
	orig := listenTCP
	var mu sync.Mutex
	var listeners []*observedListener
	listenTCP = func(network, address string) (net.Listener, error) {
		ln, err := orig(network, address)
		if err != nil {
			return nil, err
		}
		ol := &observedListener{Listener: ln}
		mu.Lock()
		listeners = append(listeners, ol)
		mu.Unlock()
		return ol, nil
	}
	t.Cleanup(func() { listenTCP = orig })
	return func() []*observedListener {
		mu.Lock()
		defer mu.Unlock()
		out := make([]*observedListener, len(listeners))
		copy(out, listeners)
		return out
	}
}

// assertServeExited verifies that the server's current Serve goroutine has
// already exited (serveDone is closed) without blocking.
func assertServeExited(t *testing.T, s *Server) {
	t.Helper()
	s.lnMu.Lock()
	done := s.serveDone
	s.lnMu.Unlock()
	if done == nil {
		return
	}
	select {
	case <-done:
	default:
		t.Fatal("Serve goroutine still running after Stop returned")
	}
}

// TestStop_Idempotent: sciontool init stops the server from a deferred call
// on every return path and again on normal shutdown, so a second Stop on a
// started server, and Stop on a server that never started, must be safe and
// close the listener.
func TestStop_Idempotent(t *testing.T) {
	stubInterception(t, nil, nil)

	t.Run("started", func(t *testing.T) {
		getListeners := observeListeners(t)
		s := New(Config{Mode: modeBlock, Port: 0})
		if err := s.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		if s.Addr() == "" {
			t.Fatal("Addr() = empty after Start")
		}
		s.Stop()
		s.Stop()
		assertServeExited(t, s)
		lns := getListeners()
		if len(lns) != 1 {
			t.Fatalf("listen count = %d, want 1", len(lns))
		}
		if !lns[0].closed.Load() {
			t.Fatalf("listener %s still open after two Stops", lns[0].Addr())
		}
	})

	t.Run("never started", func(t *testing.T) {
		s := New(Config{Mode: modeAssign, Port: 0})
		s.Stop()
		s.Stop()
	})
}

// freePort returns an available loopback TCP port.
func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	return port
}

// delayedCloseListener wraps a real TCP listener so that Close unblocks Accept
// while Accept takes 50ms to unwind and close the underlying listener.
// In Go 1.26, poll.FD.Close already waits for fd destruction and
// http.Server.Shutdown waits on listenerGroup once Serve has registered its
// listener; this wrapper pins that Stop does not return while an in-progress
// Accept is still unwinding.
type delayedCloseListener struct {
	net.Listener
	acceptEntered chan struct{}
	enterOnce     sync.Once
	closed        chan struct{}
	closeOnce     sync.Once
	acceptExited  atomic.Bool
}

func (l *delayedCloseListener) Accept() (net.Conn, error) {
	l.enterOnce.Do(func() { close(l.acceptEntered) })
	<-l.closed
	time.Sleep(50 * time.Millisecond)
	_ = l.Listener.Close()
	l.acceptExited.Store(true)
	return nil, net.ErrClosed
}

func (l *delayedCloseListener) Close() error {
	l.closeOnce.Do(func() { close(l.closed) })
	return nil
}

// TestStop_WaitsForServeToExit verifies that no Serve goroutine outlives Stop:
// "accept in progress" pins that Stop waits while an active Accept is still
// unwinding (covered by http.Server.Shutdown's listenerGroup wait), and
// "immediate stop after start" guards the case where Stop runs before Serve
// registers its listener with http.Server (covered by Server.serveWG.Wait).
func TestStop_WaitsForServeToExit(t *testing.T) {
	stubInterception(t, nil, nil)

	t.Run("accept in progress", func(t *testing.T) {
		origListen := listenTCP
		var wrapped *delayedCloseListener
		listenTCP = func(network, address string) (net.Listener, error) {
			ln, err := origListen(network, address)
			if err != nil {
				return nil, err
			}
			wrapped = &delayedCloseListener{
				Listener:      ln,
				acceptEntered: make(chan struct{}),
				closed:        make(chan struct{}),
			}
			return wrapped, nil
		}
		t.Cleanup(func() { listenTCP = origListen })

		s := New(Config{Mode: modeBlock, Port: 0})
		if err := s.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		t.Cleanup(func() {
			if wrapped != nil {
				_ = wrapped.Listener.Close()
			}
		})
		if s.Addr() == "" {
			t.Fatal("Addr() = empty after Start")
		}
		<-wrapped.acceptEntered

		s.Stop()

		if !wrapped.acceptExited.Load() {
			t.Fatal("Stop returned before Serve goroutine exited Accept")
		}
		assertServeExited(t, s)
	})

	t.Run("immediate stop after start", func(t *testing.T) {
		getListeners := observeListeners(t)
		s := New(Config{Mode: modeBlock, Port: 0})
		if err := s.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		s.Stop()
		assertServeExited(t, s)
		lns := getListeners()
		if len(lns) != 1 || !lns[0].closed.Load() {
			t.Fatalf("listener not closed after immediate Stop (count=%d)", len(lns))
		}
	})
}

// TestRestartHTTP_AfterStop: a health-check restart that runs after Stop
// must not bind the port again, and Stop must have closed the original
// listener and waited for Serve to exit.
func TestRestartHTTP_AfterStop(t *testing.T) {
	stubInterception(t, nil, nil)
	getListeners := observeListeners(t)
	s := New(Config{Mode: modeBlock, Port: 0})
	if err := s.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	addr := s.Addr()
	if addr == "" {
		t.Fatal("Addr() = empty after Start")
	}
	s.Stop()
	assertServeExited(t, s)
	if err := s.restartHTTP(context.Background()); !errors.Is(err, errRestartAfterStop) {
		t.Fatalf("restartHTTP after Stop = %v, want errRestartAfterStop", err)
	}
	lns := getListeners()
	if len(lns) != 1 {
		t.Fatalf("listen count = %d after restart following Stop, want 1", len(lns))
	}
	if !lns[0].closed.Load() {
		t.Fatalf("listener %s still open after a restart following Stop", addr)
	}
	if _, err := lns[0].Accept(); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("Accept on stopped listener %s = %v, want net.ErrClosed", addr, err)
	}
}

// TestRestartHTTP_RebindsAndStopsCleanly verifies that restartHTTP on a
// running server started on an ephemeral port cleanly shuts down the previous
// listener, requests a rebind of the previously bound port, serves health
// checks, and stops cleanly. The second listenTCP call binds :0 instead of
// re-binding the released ephemeral port to avoid racing external processes
// sharing the host's ephemeral port pool.
func TestRestartHTTP_RebindsAndStopsCleanly(t *testing.T) {
	stubInterception(t, nil, nil)
	origListen := listenTCP
	var mu sync.Mutex
	var listeners []*observedListener
	var requestedAddrs []string
	listenTCP = func(network, address string) (net.Listener, error) {
		mu.Lock()
		requestedAddrs = append(requestedAddrs, address)
		callNum := len(requestedAddrs)
		mu.Unlock()
		bindAddr := address
		if callNum > 1 {
			bindAddr = "127.0.0.1:0"
		}
		ln, err := origListen(network, bindAddr)
		if err != nil {
			return nil, err
		}
		ol := &observedListener{Listener: ln}
		mu.Lock()
		listeners = append(listeners, ol)
		mu.Unlock()
		return ol, nil
	}
	t.Cleanup(func() { listenTCP = origListen })

	s := New(Config{Mode: modeBlock, Port: 0})
	if err := s.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(s.Stop)

	addr := s.Addr()
	if addr == "" {
		t.Fatal("Addr() = empty after Start")
	}
	if err := s.restartHTTP(context.Background()); err != nil {
		t.Fatalf("restartHTTP: %v", err)
	}
	mu.Lock()
	lns := append([]*observedListener(nil), listeners...)
	reqs := append([]string(nil), requestedAddrs...)
	mu.Unlock()
	if len(lns) != 2 {
		t.Fatalf("listen count = %d, want 2", len(lns))
	}
	if !lns[0].closed.Load() {
		t.Fatal("original listener still open after restartHTTP")
	}
	if got := reqs[1]; got != addr {
		t.Fatalf("restartHTTP requested addr = %s, want %s", got, addr)
	}
	s.Stop()
	assertServeExited(t, s)
	if !lns[1].closed.Load() {
		t.Fatal("restarted listener still open after Stop")
	}
}

// TestStart_AfterStop: Start on a stopped server refuses at its entry,
// before binding or installing any interception.
func TestStart_AfterStop(t *testing.T) {
	redirectCalled, blockCalled := stubInterception(t, nil, nil)
	getListeners := observeListeners(t)
	orig := startBeforeServeHook
	startBeforeServeHook = func(*Server) { t.Error("Start went past its entry check on a stopped server") }
	t.Cleanup(func() { startBeforeServeHook = orig })

	s := New(Config{Mode: modeBlock, Port: 0})
	s.Stop()
	if err := s.Start(context.Background()); !errors.Is(err, errStartAfterStop) {
		t.Fatalf("Start after Stop = %v, want errStartAfterStop", err)
	}
	if *redirectCalled || *blockCalled {
		t.Errorf("interception attempted on a stopped server (redirect %v, block %v)", *redirectCalled, *blockCalled)
	}
	if lns := getListeners(); len(lns) != 0 {
		t.Fatalf("Start on a stopped server opened %d listener(s), want 0", len(lns))
	}
	if got := s.Addr(); got != "" {
		t.Fatalf("Addr() = %q on a stopped server, want empty", got)
	}
}

// TestStart_StopBeforeServe_Backstop: a Stop that lands after Start's entry
// check but before it installs the server (forced here through
// startBeforeServeHook) makes Start refuse and release the port.
func TestStart_StopBeforeServe_Backstop(t *testing.T) {
	stubInterception(t, nil, nil)
	getListeners := observeListeners(t)
	orig := startBeforeServeHook
	startBeforeServeHook = func(s *Server) { s.Stop() }
	t.Cleanup(func() { startBeforeServeHook = orig })

	s := New(Config{Mode: modeBlock, Port: 0})
	if err := s.Start(context.Background()); !errors.Is(err, errStartAfterStop) {
		t.Fatalf("Start with a Stop before serve = %v, want errStartAfterStop", err)
	}
	lns := getListeners()
	if len(lns) != 1 {
		t.Fatalf("listen count = %d, want 1", len(lns))
	}
	if !lns[0].closed.Load() {
		t.Fatalf("listener %s still open after the backstop refused", lns[0].Addr())
	}
	if _, err := lns[0].Accept(); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("Accept on closed backstop listener = %v, want net.ErrClosed", err)
	}
}

func TestConfigFromEnv_InterceptionSource(t *testing.T) {
	t.Setenv("SCION_METADATA_MODE", "block")
	t.Setenv(InterceptionEnvVar, InterceptionRequired)
	t.Setenv(InterceptionSourceEnvVar, InterceptionSourceRuntime)
	cfg := ConfigFromEnv()
	if cfg == nil {
		t.Fatal("ConfigFromEnv() = nil")
	}
	if !cfg.InterceptionRequired {
		t.Error("InterceptionRequired = false, want true")
	}
	if cfg.InterceptionSource != InterceptionSourceRuntime {
		t.Errorf("InterceptionSource = %q, want %q", cfg.InterceptionSource, InterceptionSourceRuntime)
	}
}

func TestProbeHandler_ExactPathEveryMode(t *testing.T) {
	for _, mode := range []string{modeAssign, modeBlock, "unknown-coerced"} {
		t.Run(mode, func(t *testing.T) {
			s := New(Config{Mode: mode, Port: 18380})
			s2 := New(Config{Mode: mode, Port: 18380})
			path := s.ProbePath()
			token := s.ProbeToken()
			if len(path) != 65 || path[0] != '/' {
				t.Fatalf("ProbePath() = %q, want leading '/' + 64 hex chars", path)
			}
			if len(token) != 64 {
				t.Fatalf("ProbeToken() = %q, want 64 hex chars", token)
			}
			if token == path[1:] {
				t.Fatal("ProbeToken() must be independent of ProbePath()")
			}
			if token == s2.ProbeToken() || path == s2.ProbePath() {
				t.Fatal("distinct Server instances must generate distinct probe paths and tokens")
			}
			h := s.buildMux()

			// Exact probe path answers 200 with text/plain, Cache-Control: no-store,
			// and the per-boot probe token without requiring Metadata-Flavor.
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
			if rec.Code != http.StatusOK {
				t.Errorf("GET %s status = %d, want 200", path, rec.Code)
			}
			if got := rec.Header().Get("Content-Type"); got != "text/plain" {
				t.Errorf("Content-Type = %q, want text/plain", got)
			}
			if got := rec.Header().Get("Cache-Control"); got != "no-store" {
				t.Errorf("Cache-Control = %q, want no-store", got)
			}
			if got := rec.Body.String(); got != token {
				t.Errorf("body = %q, want %q", got, token)
			}

			// Wrong paths return 404 when Metadata-Flavor is present and never
			// return the probe token.
			for _, other := range []string{path + "/extra", "/not-the-probe"} {
				req := httptest.NewRequest(http.MethodGet, other, nil)
				req.Header.Set("Metadata-Flavor", "Google")
				rec2 := httptest.NewRecorder()
				h.ServeHTTP(rec2, req)
				if rec2.Code != http.StatusNotFound {
					t.Errorf("GET %s (with Metadata-Flavor) status = %d, want 404", other, rec2.Code)
				}
				if rec2.Body.String() == token {
					t.Errorf("GET %s unexpectedly returned probe token", other)
				}
			}
		})
	}
}

func TestStart_RuntimeSourceSkipsInContainerInterception(t *testing.T) {
	redirectCalled, blockCalled := stubInterception(t, errors.New("should not run"), errors.New("should not run"))
	s := New(Config{
		Mode:                 modeBlock,
		Port:                 0,
		InterceptionRequired: true,
		InterceptionSource:   InterceptionSourceRuntime,
	})
	if err := s.Start(context.Background()); err != nil {
		t.Fatalf("Start() error = %v, want nil", err)
	}
	t.Cleanup(s.Stop)
	if *redirectCalled || *blockCalled {
		t.Errorf("in-container interception ran under runtime source (redirect=%v, block=%v)", *redirectCalled, *blockCalled)
	}
}

func TestInstallInterceptionRules(t *testing.T) {
	failure := errors.New("exit status 4")
	tests := []struct {
		name         string
		mode         string
		hasIPv6      bool
		redirectErr  error
		blockErr     error
		ipv6Err      error
		wantErr      bool
		wantOrder    []string
		wantRedirect bool
	}{
		{
			name:         "block succeeds no ipv6",
			mode:         modeBlock,
			wantOrder:    []string{"filter", "redirect"},
			wantRedirect: true,
		},
		{
			name:         "assign succeeds no ipv6",
			mode:         modeAssign,
			wantOrder:    []string{"redirect"},
			wantRedirect: true,
		},
		{
			name:         "block succeeds with ipv6 installs redirect last",
			mode:         modeBlock,
			hasIPv6:      true,
			wantOrder:    []string{"ipv6", "filter", "redirect"},
			wantRedirect: true,
		},
		{
			name:         "assign succeeds with ipv6 installs redirect last",
			mode:         modeAssign,
			hasIPv6:      true,
			wantOrder:    []string{"ipv6", "redirect"},
			wantRedirect: true,
		},
		{
			name:         "redirect fails after ipv6 and filter",
			mode:         modeBlock,
			hasIPv6:      true,
			redirectErr:  failure,
			wantErr:      true,
			wantOrder:    []string{"ipv6", "filter", "redirect"},
			wantRedirect: true,
		},
		{
			name:         "filter fails prevents redirect",
			mode:         modeBlock,
			hasIPv6:      true,
			blockErr:     failure,
			wantErr:      true,
			wantOrder:    []string{"ipv6", "filter"},
			wantRedirect: false,
		},
		{
			name:         "ipv6 fails in block mode prevents filter and redirect",
			mode:         modeBlock,
			hasIPv6:      true,
			ipv6Err:      failure,
			wantErr:      true,
			wantOrder:    []string{"ipv6"},
			wantRedirect: false,
		},
		{
			name:         "ipv6 fails in assign mode prevents redirect",
			mode:         modeAssign,
			hasIPv6:      true,
			ipv6Err:      failure,
			wantErr:      true,
			wantOrder:    []string{"ipv6"},
			wantRedirect: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			origRedirect, origBlock := runSetupIPTablesRedirect, runSetupMetadataBlock
			origHasIPv6, origIPv6Block := runNetnsHasIPv6, runSetupIPv6MetadataBlock
			t.Cleanup(func() {
				runSetupIPTablesRedirect, runSetupMetadataBlock = origRedirect, origBlock
				runNetnsHasIPv6, runSetupIPv6MetadataBlock = origHasIPv6, origIPv6Block
			})
			var order []string
			var redirectCalled bool
			runNetnsHasIPv6 = func() bool { return tt.hasIPv6 }
			runSetupIPv6MetadataBlock = func() error {
				order = append(order, "ipv6")
				return tt.ipv6Err
			}
			runSetupMetadataBlock = func() (blockMethod, error) {
				order = append(order, "filter")
				if tt.blockErr != nil {
					return blockNone, tt.blockErr
				}
				return blockIPTables, nil
			}
			runSetupIPTablesRedirect = func(int) error {
				redirectCalled = true
				order = append(order, "redirect")
				return tt.redirectErr
			}

			err := InstallInterceptionRules(tt.mode, 18380)
			if (err != nil) != tt.wantErr {
				t.Fatalf("InstallInterceptionRules() = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErr && !errors.Is(err, ErrInterceptionUnavailable) {
				t.Errorf("error = %v, want wrapped ErrInterceptionUnavailable", err)
			}
			if !reflect.DeepEqual(order, tt.wantOrder) {
				t.Errorf("call order = %v, want %v", order, tt.wantOrder)
			}
			if redirectCalled != tt.wantRedirect {
				t.Errorf("redirect called = %v, want %v", redirectCalled, tt.wantRedirect)
			}
		})
	}
}
