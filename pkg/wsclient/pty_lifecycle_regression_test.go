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

package wsclient

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/wsprotocol"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/term"
)

// TestPTYClient_PumpStdin_WriteErrorPreservesServerOutcome verifies D1:
// When a stdin write fails because the server closed the connection, pumpStdin
// preserves the reader's outcome (clean 1000 nil, 4501 AttachUnsupportedMessage,
// or server TypeError) and respects c.ctx.Done() during writeFailGrace.
func TestPTYClient_PumpStdin_WriteErrorPreservesServerOutcome(t *testing.T) {
	newClosedClient := func(t *testing.T) *PTYClient {
		t.Helper()
		upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			_ = conn.Close()
		}))
		t.Cleanup(srv.Close)

		c := NewPTYClient(PTYClientConfig{Endpoint: srv.URL, Slug: "a1"})
		require.NoError(t, c.Connect(context.Background()))
		// Close locally so writeToWebSocket fails deterministically before
		// wsErrCh delivers the server's close outcome.
		require.NoError(t, c.currentConn().Close())
		return c
	}

	t.Run("clean detach 1000 returns nil", func(t *testing.T) {
		c := newClosedClient(t)
		stdinCh := make(chan stdinResult, 1)
		wsErrCh := make(chan error, 1)
		stdinCh <- stdinResult{data: []byte("a")}
		go func() {
			time.Sleep(20 * time.Millisecond)
			wsErrCh <- nil
		}()

		err := c.pumpStdin(stdinCh, wsErrCh)
		require.NoError(t, err)
	})

	t.Run("4501 attach_unsupported is preserved", func(t *testing.T) {
		c := newClosedClient(t)
		stdinCh := make(chan stdinResult, 1)
		wsErrCh := make(chan error, 1)
		stdinCh <- stdinResult{data: []byte("a")}
		go func() {
			time.Sleep(20 * time.Millisecond)
			wsErrCh <- errors.New(AttachUnsupportedMessage)
		}()

		err := c.pumpStdin(stdinCh, wsErrCh)
		require.EqualError(t, err, AttachUnsupportedMessage)
	})

	t.Run("server TypeError is preserved", func(t *testing.T) {
		c := newClosedClient(t)
		stdinCh := make(chan stdinResult, 1)
		wsErrCh := make(chan error, 1)
		stdinCh <- stdinResult{data: []byte("a")}
		serverErr := errors.New("server error: internal - pty failed")
		go func() {
			time.Sleep(20 * time.Millisecond)
			wsErrCh <- serverErr
		}()

		err := c.pumpStdin(stdinCh, wsErrCh)
		require.ErrorIs(t, err, serverErr)
	})

	t.Run("ctx cancel unblocks writeFailGrace immediately", func(t *testing.T) {
		c := newClosedClient(t)
		graceStarted := make(chan struct{})
		releaseGrace := make(chan time.Time, 1)
		c.after = func(time.Duration) <-chan time.Time {
			close(graceStarted)
			return releaseGrace
		}

		stdinCh := make(chan stdinResult, 1)
		wsErrCh := make(chan error, 1)
		stdinCh <- stdinResult{data: []byte("a")}

		done := make(chan error, 1)
		go func() { done <- c.pumpStdin(stdinCh, wsErrCh) }()

		<-graceStarted
		c.cancel()

		select {
		case err := <-done:
			require.ErrorIs(t, err, context.Canceled)
		case <-time.After(500 * time.Millisecond):
			releaseGrace <- time.Now()
			err := <-done
			t.Fatalf("pumpStdin stalled ignoring ctx.Done during writeFailGrace (after release: %v)", err)
		}
	})
}

// TestPTYClient_Close_UnblocksBlockedWriteWithoutDeadlock verifies D2a:
// Close() does not acquire writeMu, so it can close the underlying socket and
// unblock a writer stalled on a blocked write instead of deadlocking.
func TestPTYClient_Close_UnblocksBlockedWriteWithoutDeadlock(t *testing.T) {
	clientNet, serverNet := net.Pipe()
	t.Cleanup(func() {
		_ = clientNet.Close()
		_ = serverNet.Close()
	})

	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	pipeListener := &singleConnListener{ch: make(chan net.Conn, 1)}
	pipeListener.ch <- serverNet
	upgraded := make(chan struct{})
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		close(upgraded)
		// Never read from serverNet so clientNet.Write blocks deterministically.
		<-r.Context().Done()
	})}
	go func() { _ = srv.Serve(pipeListener) }()
	t.Cleanup(func() { _ = srv.Close() })

	dialer := websocket.Dialer{
		NetDialContext: func(context.Context, string, string) (net.Conn, error) {
			return clientNet, nil
		},
	}
	wsConn, _, err := dialer.Dial("ws://pipe/api/v1/agents/a1/pty", nil)
	require.NoError(t, err)
	<-upgraded

	c := NewPTYClient(PTYClientConfig{Endpoint: "http://pipe", Slug: "a1"})
	c.ctx, c.cancel = context.WithCancel(context.Background())
	c.conn.Store(wsConn)

	writerStarted := make(chan struct{})
	writerDone := make(chan error, 1)
	go func() {
		close(writerStarted)
		writerDone <- c.writeToWebSocket(wsprotocol.NewPTYDataMessage([]byte("blocked-write")))
	}()
	<-writerStarted
	// Give the writer goroutine a moment to acquire writeMu and block on net.Pipe.
	time.Sleep(50 * time.Millisecond)

	closeDone := make(chan error, 1)
	go func() {
		closeDone <- c.Close()
	}()

	select {
	case err := <-closeDone:
		require.NoError(t, err)
	case <-time.After(500 * time.Millisecond):
		_ = serverNet.Close()
		closeErr := <-closeDone
		writeErr := <-writerDone
		t.Fatalf("Close() deadlocked waiting on writeMu while a write was blocked (closeErr=%v, writeErr=%v)", closeErr, writeErr)
	}

	select {
	case err := <-writerDone:
		require.Error(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("blocked writeToWebSocket did not unblock after Close()")
	}
}

// TestPTYClient_Run_JoinsReaderOnStdinEOF verifies D2b:
// When pumpStdin exits on stdin EOF, runConnection closes conn and joins
// readFromWebSocket before Run() returns, so late server frames cannot be read
// or written to stdout after terminal restoration.
func TestPTYClient_Run_JoinsReaderOnStdinEOF(t *testing.T) {
	r, w, err := os.Pipe()
	require.NoError(t, err)
	require.NoError(t, w.Close()) // Immediate EOF
	t.Cleanup(func() { _ = r.Close() })

	sendLateData := make(chan struct{})
	serverDone := make(chan struct{})
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer close(serverDone)
		defer func() { _ = conn.Close() }()
		<-sendLateData
		_ = conn.WriteJSON(wsprotocol.NewPTYDataMessage([]byte("LATE_AFTER_RUN")))
		time.Sleep(150 * time.Millisecond)
	}))
	t.Cleanup(srv.Close)

	c := NewPTYClient(PTYClientConfig{Endpoint: srv.URL, Slug: "a1"})
	c.stdin = r
	c.oldFd = -1
	c.termState = &term.State{}
	c.restoreTerm = func(int, *term.State) error { return nil }
	require.NoError(t, c.Connect(context.Background()))
	t.Cleanup(func() { _ = c.Close() })

	require.NoError(t, c.Run())
	assert.False(t, c.receivedData.Load())

	// Send data AFTER Run() returned: the reader goroutine must already have exited.
	close(sendLateData)
	<-serverDone
	assert.False(t, c.receivedData.Load(), "leaked readFromWebSocket goroutine processed data after Run() returned")
}

// TestPTYClient_Close_ConcurrentWithRestoreAfterRun_NoRace verifies the D2b
// termState synchronization between Close() and Run()'s deferred restore.
func TestPTYClient_Close_ConcurrentWithRestoreAfterRun_NoRace(t *testing.T) {
	for i := 0; i < 50; i++ {
		var restoreCount atomic.Int32
		c := &PTYClient{
			oldFd:     -1,
			termState: &term.State{},
			restoreTerm: func(int, *term.State) error {
				restoreCount.Add(1)
				return nil
			},
		}
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			_ = c.Close()
		}()
		go func() {
			defer wg.Done()
			<-start
			c.restoreAfterRun(errors.New("boom"))
		}()
		close(start)
		wg.Wait()
		assert.Equal(t, int32(1), restoreCount.Load(), "terminal must be restored exactly once")
	}
}

// TestPTYClient_Connect_CancelsDuringUnansweredHandshake verifies D3:
// Cancelling ctx while the server has accepted TCP but has not answered the
// HTTP Upgrade handshake aborts Connect(ctx) immediately.
func TestPTYClient_Connect_CancelsDuringUnansweredHandshake(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	accepted := make(chan net.Conn, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		accepted <- conn
	}()
	t.Cleanup(func() { _ = ln.Close() })

	ctx, cancel := context.WithCancel(context.Background())
	c := NewPTYClient(PTYClientConfig{
		Endpoint: "http://" + ln.Addr().String(),
		Slug:     "a1",
	})

	done := make(chan error, 1)
	go func() {
		done <- c.Connect(ctx)
	}()

	var serverSide net.Conn
	select {
	case serverSide = <-accepted:
	case <-time.After(3 * time.Second):
		t.Fatal("dial never reached silent TCP listener")
	}
	defer func() { _ = serverSide.Close() }()

	time.Sleep(50 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(500 * time.Millisecond):
		_ = serverSide.Close()
		err := <-done
		t.Fatalf("Connect(ctx) hung ignoring ctx cancellation during unanswered upgrade handshake (after close: %v)", err)
	}
}

// TestPTYClient_Reconnect_DoesNotInstallConnAfterContextCancel verifies D4a:
// If c.ctx is cancelled concurrently with a successful reconnect dial,
// reconnect() closes the new connection without installing it.
func TestPTYClient_Reconnect_DoesNotInstallConnAfterContextCancel(t *testing.T) {
	for attempt := 0; attempt < 100; attempt++ {
		s := newPTYScriptServer(t, nil, func(idx int, s *ptyScriptServer, conn *websocket.Conn) {
			sendData(conn)
			if idx == 0 {
				sendClose(conn, wsprotocol.ClosePTYUpstreamUnavailable, "relay_restart")
				return
			}
			<-s.connClosed(idx)
		})
		ft := &fakeTiming{}
		sc := newScriptedClient(t, s, ft)
		origConn := sc.currentConn()
		origDial := sc.redialFn
		var dialedConn *websocket.Conn
		var mu sync.Mutex
		sc.redialFn = func(ctx context.Context) (*websocket.Conn, error) {
			conn, err := origDial(context.Background())
			mu.Lock()
			dialedConn = conn
			mu.Unlock()
			sc.cancel()
			return conn, err
		}

		err := sc.Run()
		require.ErrorIs(t, err, context.Canceled)
		mu.Lock()
		dc := dialedConn
		mu.Unlock()
		if dc != nil && dc != origConn {
			require.True(t, dc != sc.currentConn(),
				"reconnect() installed dialed connection after context was cancelled (attempt %d)", attempt)
		}
	}
}

// TestPTYClient_Reconnect_PreservesPrevCtrlBAcrossPreflightRetry verifies D4b:
// Ctrl-b typed during wait 1 followed by 'd' during wait 2 (after a preflight
// transport retry) detaches cleanly without dialing.
func TestPTYClient_Reconnect_PreservesPrevCtrlBAcrossPreflightRetry(t *testing.T) {
	s := newPTYScriptServer(t, nil, func(idx int, s *ptyScriptServer, conn *websocket.Conn) {
		sendData(conn)
		if idx == 0 {
			sendClose(conn, wsprotocol.ClosePTYUpstreamUnavailable, "relay_restart")
			return
		}
		s.waitForResize(idx)
		sendClose(conn, wsprotocol.ClosePTYNormal, "")
	})

	waiting1 := make(chan struct{})
	fire1 := make(chan time.Time, 1)
	waiting2 := make(chan struct{})
	fire2 := make(chan time.Time, 1)

	var afterCount atomic.Int32
	ft := &fakeTiming{}
	sc := newScriptedClient(t, s, ft)
	sc.after = func(time.Duration) <-chan time.Time {
		switch afterCount.Add(1) {
		case 1:
			close(waiting1)
			return fire1
		case 2:
			close(waiting2)
			return fire2
		default:
			ch := make(chan time.Time, 1)
			ch <- time.Time{}
			return ch
		}
	}

	var preflights atomic.Int32
	origPreflight := sc.preflightFn
	sc.preflightFn = func(ctx context.Context) error {
		if preflights.Add(1) == 1 {
			return errors.New("dial tcp: connection refused")
		}
		return origPreflight(ctx)
	}

	ch := sc.runAsync()
	waitSignal(t, waiting1, "first reconnect wait")

	// User types Ctrl-b during wait 1.
	sc.in.typeAndWait(t, []byte{keyCtrlB})
	fire1 <- time.Time{}
	waitSignal(t, waiting2, "second reconnect wait after preflight transport retry")

	// User types 'd' during wait 2: must detach cleanly without dialing attempt 2.
	sc.in.typeAndWait(t, []byte{keyDetach})
	require.NoError(t, waitRun(t, ch))
	assert.Equal(t, 1, s.attemptCount(), "Ctrl-b d split across preflight retry must detach without dialing")
}

// TestPTYClient_Reconnect_DrainsMultiplePostDialStdinChunks verifies D4b:
// When multiple stdin chunks (e.g. Ctrl-b followed by 'd') are already queued
// when the dial completes, reconnect drains all of them instead of at most one.
func TestPTYClient_Reconnect_DrainsMultiplePostDialStdinChunks(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	t.Cleanup(srv.Close)

	c := NewPTYClient(PTYClientConfig{Endpoint: srv.URL, Slug: "a1"})
	c.ctx, c.cancel = context.WithCancel(context.Background())
	t.Cleanup(c.cancel)
	c.after = func(time.Duration) <-chan time.Time {
		ch := make(chan time.Time, 1)
		ch <- time.Time{}
		return ch
	}

	stdinCh := make(chan stdinResult, 3)
	c.preflightFn = func(ctx context.Context) error { return nil }
	c.redialFn = func(ctx context.Context) (*websocket.Conn, error) {
		conn, err := c.dial(ctx)
		if err != nil {
			return nil, err
		}
		// Queue chunks concurrently with returning the dial result so select
		// can pick case r := <-results while multiple stdin chunks are buffered.
		stdinCh <- stdinResult{data: []byte("x")}
		stdinCh <- stdinResult{data: []byte{keyCtrlB}}
		stdinCh <- stdinResult{data: []byte{keyDetach}}
		return conn, nil
	}

	closeErr := &PTYCloseError{Code: wsprotocol.ClosePTYUpstreamUnavailable, Reason: "relay_restart"}
	for i := 0; i < 100; i++ {
		conn, stop, err := c.reconnect(0, stdinCh, closeErr, nil)
		if conn != nil {
			_ = conn.Close()
		}
		require.True(t, stop, "expected reconnect to stop on queued Ctrl-b + d chunks (iter %d)", i)
		require.NoError(t, err, "expected clean detach nil error on Ctrl-b + d (iter %d)", i)
		for len(stdinCh) > 0 {
			<-stdinCh
		}
	}
}

// TestPTYClient_ReadFromWebSocket_NonDataFrameKeepsInitialDataDeadline verifies D5:
// Non-data frames (pong, malformed JSON) must not clear initialDataTimeout;
// SetReadDeadline(time.Time{}) is called only upon receiving a valid TypeData frame.
func TestPTYClient_ReadFromWebSocket_NonDataFrameKeepsInitialDataDeadline(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}

	t.Run("non-data and malformed frames do not clear deadline", func(t *testing.T) {
		clientNet, serverNet := net.Pipe()
		t.Cleanup(func() {
			_ = clientNet.Close()
			_ = serverNet.Close()
		})

		var deadlinesMu sync.Mutex
		var deadlines []time.Time
		spyConn := &deadlineSpyConn{
			Conn: clientNet,
			onSetReadDeadline: func(tm time.Time) {
				deadlinesMu.Lock()
				deadlines = append(deadlines, tm)
				deadlinesMu.Unlock()
			},
		}

		pipeListener := &singleConnListener{ch: make(chan net.Conn, 1)}
		pipeListener.ch <- serverNet
		srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()
			_ = conn.WriteJSON(map[string]string{"type": "pong"})
			_ = conn.WriteMessage(websocket.TextMessage, []byte("{malformed"))
			time.Sleep(80 * time.Millisecond)
		})}
		go func() { _ = srv.Serve(pipeListener) }()
		t.Cleanup(func() { _ = srv.Close() })

		dialer := websocket.Dialer{
			NetDialContext: func(context.Context, string, string) (net.Conn, error) {
				return spyConn, nil
			},
		}
		wsConn, _, err := dialer.Dial("ws://pipe/api/v1/agents/a1/pty", nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = wsConn.Close() })

		c := NewPTYClient(PTYClientConfig{Endpoint: "http://pipe", Slug: "a1"})
		c.ctx, c.cancel = context.WithCancel(context.Background())
		t.Cleanup(c.cancel)
		deadlinesMu.Lock()
		deadlines = nil
		deadlinesMu.Unlock()

		_ = c.readFromWebSocket(wsConn)

		deadlinesMu.Lock()
		gotDeadlines := append([]time.Time(nil), deadlines...)
		deadlinesMu.Unlock()

		require.Len(t, gotDeadlines, 1, "only the initial read deadline should be set when no TypeData arrives")
		assert.False(t, gotDeadlines[0].IsZero(), "initial deadline must be non-zero")
		assert.False(t, c.connLive.Load())
	})

	t.Run("TypeData after pong clears deadline and marks live", func(t *testing.T) {
		clientNet, serverNet := net.Pipe()
		t.Cleanup(func() {
			_ = clientNet.Close()
			_ = serverNet.Close()
		})

		var deadlinesMu sync.Mutex
		var deadlines []time.Time
		spyConn := &deadlineSpyConn{
			Conn: clientNet,
			onSetReadDeadline: func(tm time.Time) {
				deadlinesMu.Lock()
				deadlines = append(deadlines, tm)
				deadlinesMu.Unlock()
			},
		}

		pipeListener := &singleConnListener{ch: make(chan net.Conn, 1)}
		pipeListener.ch <- serverNet
		srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()
			_ = conn.WriteJSON(map[string]string{"type": "pong"})
			_ = conn.WriteJSON(wsprotocol.NewPTYDataMessage([]byte("ok")))
			_ = conn.WriteControl(websocket.CloseMessage,
				websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
		})}
		go func() { _ = srv.Serve(pipeListener) }()
		t.Cleanup(func() { _ = srv.Close() })

		dialer := websocket.Dialer{
			NetDialContext: func(context.Context, string, string) (net.Conn, error) {
				return spyConn, nil
			},
		}
		wsConn, _, err := dialer.Dial("ws://pipe/api/v1/agents/a1/pty", nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = wsConn.Close() })

		c := NewPTYClient(PTYClientConfig{Endpoint: "http://pipe", Slug: "a1"})
		c.ctx, c.cancel = context.WithCancel(context.Background())
		t.Cleanup(c.cancel)
		deadlinesMu.Lock()
		deadlines = nil
		deadlinesMu.Unlock()

		err = c.readFromWebSocket(wsConn)
		require.NoError(t, err)

		deadlinesMu.Lock()
		gotDeadlines := append([]time.Time(nil), deadlines...)
		deadlinesMu.Unlock()

		require.Len(t, gotDeadlines, 2, "expected initial deadline plus zero deadline after TypeData")
		assert.False(t, gotDeadlines[0].IsZero())
		assert.True(t, gotDeadlines[1].IsZero())
		assert.True(t, c.connLive.Load())
	})
}

type deadlineSpyConn struct {
	net.Conn
	onSetReadDeadline func(time.Time)
}

func (d *deadlineSpyConn) SetReadDeadline(t time.Time) error {
	if d.onSetReadDeadline != nil {
		d.onSetReadDeadline(t)
	}
	return d.Conn.SetReadDeadline(t)
}

type singleConnListener struct {
	ch     chan net.Conn
	closed atomic.Bool
}

func (l *singleConnListener) Accept() (net.Conn, error) {
	c, ok := <-l.ch
	if !ok {
		return nil, net.ErrClosed
	}
	return c, nil
}

func (l *singleConnListener) Close() error {
	if l.closed.CompareAndSwap(false, true) {
		close(l.ch)
	}
	return nil
}

func (l *singleConnListener) Addr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1}
}
