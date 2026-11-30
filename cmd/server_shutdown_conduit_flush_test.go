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

//go:build !no_sqlite

package cmd

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/conduit"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/registry"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/relay"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/relay/relaytest"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/transport/ws"
	conduitv1 "github.com/GoogleCloudPlatform/scion/proto/conduit/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestConduitShutdown_CleanDrainFlushes4503AndExitsZero (ptone/scion#10125):
// on SIGTERM with shutdown_grace = 15s and both a direct agent session and a
// cross-relay internal-hop stream still open at the drain deadline (T0 + 13s),
// teardownContext expires at T0 + S (13s), the relay's closeLate sends 4503
// relay_restart and flushes both legs before ShutdownWith returns, wg.Wait
// finishes before exitWaitEnd (T0 + 14s), and awaitServerExit returns nil
// (exit 0 without calling exitProcess). Severing every raw server-side TCP
// connection the instant awaitServerExit returns (or if exitProcess is called)
// models os.Exit and must still leave both the cross-relay hop and the direct
// agent session observing 4503 relay_restart.
func TestConduitShutdown_CleanDrainFlushes4503AndExitsZero(t *testing.T) {
	const grace = 15 * time.Second
	const drainCap = 13 * time.Second // shutdown_grace - 2s

	var connMu sync.Mutex
	var conns []net.Conn
	recordConn := func(c net.Conn, st http.ConnState) {
		if st == http.StateNew {
			connMu.Lock()
			conns = append(conns, c)
			connMu.Unlock()
		}
	}
	severAll := func() {
		connMu.Lock()
		snap := append([]net.Conn(nil), conns...)
		connMu.Unlock()
		for _, c := range snap {
			_ = c.Close()
		}
	}

	serverCtx, serverCancel := context.WithCancel(context.Background())
	defer serverCancel()
	clk, q, p := newFakeShutdown(t, grace, serverCancel)

	// Stub exitProcess to sever connections immediately (as os.Exit does) and
	// record the call time so early exit (m3) fails on behaviour.
	exits := make(chan time.Time, 4)
	prevExit := exitProcess
	exitProcess = func(code int) {
		severAll()
		assert.Equal(t, exitCodeUnfinishedShutdown, code)
		exits <- clk.Now()
	}
	t.Cleanup(func() { exitProcess = prevExit })

	lifetime, stop := context.WithCancel(context.Background())
	defer stop()

	// Real in-process relays over loopback WebSocket. Use a separate relay
	// clock so teardownContext (on clk) drives the T0 + S deadline, matching
	// the live race where teardownCtx expires just before the session's own
	// drainTimer.
	w := relaytest.NewWorld(t)
	n := w.StartNode("hub-b", func(c *relay.Config) {
		c.Session.Clock = c.Clock
		c.Session.PingInterval = 24 * time.Hour
		c.Session.PongWait = 48 * time.Hour
		c.Session.WriteWait = 5 * time.Second
	})
	peer := w.StartNode("hub-a", nil)

	// Track all raw server-side TCP conns on both the agent-facing and
	// internal-hop listeners so severAll models os.Exit faithfully.
	pubSrv := httptest.NewUnstartedServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		conn, err := ws.Upgrade(rw, req, nil, ws.Options{})
		if err != nil {
			return
		}
		_ = n.Relay.Serve(req.Context(), conn, relay.Principal{
			Kind:      registry.PrincipalAgent,
			ID:        "agent-1",
			ProjectID: "proj-1",
			Agent:     relay.AgentIncarnationFacts{LaunchID: "L1", Generation: 1},
		})
	}))
	pubSrv.Config.ConnState = recordConn
	pubSrv.Start()
	defer pubSrv.Close()

	intSrv := httptest.NewUnstartedServer(n.Relay.InternalHandler())
	intSrv.Config.ConnState = recordConn
	intSrv.Start()
	defer intSrv.Close()

	goAways := make(chan *conduitv1.GoAway, 4)
	agentCfg := conduit.Config{
		StreamHandler: conduit.StreamHandlerFunc(func(_ context.Context, _ *conduitv1.StreamOpen, ps conduit.PendingStream) error {
			st, err := ps.Accept()
			if err != nil {
				return err
			}
			go func() { _, _ = io.Copy(st, st) }()
			return nil
		}),
		Interceptor: func(dir conduit.Direction, fr *conduitv1.Frame) []*conduitv1.Frame {
			if g := fr.GetGoAway(); dir == conduit.Inbound && g != nil {
				select {
				case goAways <- g:
				default:
				}
			}
			return []*conduitv1.Frame{fr}
		},
	}
	dialCtx, dialCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer dialCancel()
	targetSess, wel, err := conduit.Dial(
		dialCtx,
		&ws.Dialer{URL: "ws" + strings.TrimPrefix(pubSrv.URL, "http")},
		agentCfg,
		relaytest.AgentHello("agent-1", "L1", "", "pty"),
	)
	require.NoError(t, err)
	target := targetSess.(conduit.LocalSession)
	defer func() { _ = target.Close() }()

	// Open a cross-relay internal-hop stream from hub-a to the agent on hub-b
	// and hold it open past the drain deadline.
	rec := registry.SessionRecord{
		SessionID:       wel.GetSessionId(),
		RelayInstanceID: "hub-b",
		RelayGeneration: n.Relay.Generation(),
		PrincipalKind:   registry.PrincipalAgent,
		PrincipalID:     "agent-1",
		ProjectID:       "proj-1",
	}
	want := registry.Want{ProjectID: "proj-1", Incarnation: "L1"}
	remote := relay.NewRemoteSession(peer.Peers, intSrv.URL, rec, want)
	hopStream, err := remote.OpenStream(dialCtx, &conduitv1.StreamOpen{Kind: conduitv1.StreamKind_STREAM_KIND_PTY})
	require.NoError(t, err)
	defer func() { _ = hopStream.Close() }()

	_, err = hopStream.Write([]byte("ping"))
	require.NoError(t, err)
	buf := make([]byte, 4)
	_, err = hopStream.Read(buf)
	require.NoError(t, err)
	require.Equal(t, "ping", string(buf))

	// Mirror cmd/server_conduit.go: pre-cancel drain starts ShutdownWith in
	// background and returns once GoAway is sent.
	drainBound := conduitDrainStepBound(p.budget)
	registerConduitShutdownDrain(q, drainBound, func() {
		sent := make(chan struct{})
		done := make(chan struct{})
		go func() {
			defer close(done)
			ctx, cancel := context.WithTimeout(context.Background(), grace)
			defer cancel()
			_ = n.Relay.ShutdownWith(ctx, relay.ShutdownOptions{
				CapDrain:    true,
				DrainCap:    relay.ShutdownDrainCap(grace),
				GoAwaysSent: func() { close(sent) },
			})
		}()
		select {
		case <-sent:
		case <-done:
		}
	})

	// Mirror hub.Server.Start -> Shutdown -> CleanupBackgroundResources -> shutdownConduitRelay.
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-serverCtx.Done()
		tctx, tcancel := p.teardownContext()
		defer tcancel()
		_ = n.Relay.ShutdownWith(tctx, relay.ShutdownOptions{
			CapDrain: true,
			DrainCap: relay.ShutdownDrainCap(grace),
		})
	}()

	returned := make(chan error, 1)
	go func() {
		err := awaitServerExit(
			serverCtx,
			make(chan error),
			serverCancel,
			wg.Wait,
			nil,
			p.exitSignal(lifetime.Done()),
			p.exitCloseContext,
			nil,
		)
		severAll()
		returned <- err
	}()

	// Begin graceful shutdown at T0.
	q.begin(syscall.SIGTERM)

	// Agent must receive the initial draining GoAway with drain_deadline_ms = 13000.
	select {
	case g := <-goAways:
		assert.Equal(t, conduit.CloseRelayRestart, g.GetCode())
		assert.Equal(t, relay.ReasonDraining, g.GetReason())
		assert.Equal(t, uint32(drainCap/time.Millisecond), g.GetDrainDeadlineMs())
	case <-time.After(shutdownTestWait):
		t.Fatal("agent did not receive initial GoAway")
	}

	// Wait until both teardownContext and exitSignal timers are armed (without
	// asserting exitSignal's timestamp, so m3 fails on behaviour at T0+S).
	require.True(t, clk.WaitFor(shutdownTestWait, func(n int) bool { return n >= 2 }), "shutdown timers not armed")

	// Advance to T0 + S (13s): teardownContext expires, relay.closeLate sends
	// 4503 relay_restart and flushes both legs, wg.Wait returns before
	// exitWaitEnd, and severAll runs immediately on awaitServerExit return.
	clk.Advance(drainCap)

	select {
	case err := <-returned:
		require.NoError(t, err, "clean drain must return nil (exit 0)")
	case <-time.After(shutdownTestWait):
		t.Fatal("awaitServerExit did not return after teardown deadline")
	}

	// exitProcess must NOT have been called (clean exit 0, not unfinished exit 1).
	select {
	case at := <-exits:
		t.Fatalf("exitProcess(1) called at %s on a clean drain", at.Sub(shutdownTestT0))
	default:
	}

	// Peer hub on the internal hop must have received 4503 relay_restart before sever.
	_, hopErr := hopStream.Read(buf)
	var ce *conduit.CloseError
	require.True(t, errors.As(hopErr, &ce), "internal hop Read err = %v, want *conduit.CloseError", hopErr)
	assert.Equal(t, conduit.CloseRelayRestart, ce.Code, "internal hop close code")
	assert.True(t, strings.HasPrefix(ce.Reason, relay.ReasonRelayRestart), "internal hop close reason = %q", ce.Reason)

	// Direct agent session must also have received 4503 before sever.
	select {
	case <-target.Done():
		assert.Equal(t, conduit.CloseRelayRestart, conduit.CodeOf(target.Err(), 0), "agent session close code: %v", target.Err())
	case <-time.After(shutdownTestWait):
		t.Fatal("agent session did not end with 4503")
	}
}

// TestConduitShutdown_WedgedServerExitsOneBeforeExitBy (ptone/scion#10125):
// when a server is genuinely wedged and ignores teardownContext.Done(),
// exitSignal does not fire at teardownEnd (T0 + 13s), fires at exitWaitEnd
// (T0 + 14s for grace = 15s), and exits 1 strictly before exitBy (T0 + 14.75s).
func TestConduitShutdown_WedgedServerExitsOneBeforeExitBy(t *testing.T) {
	const grace = 15 * time.Second

	serverCtx, serverCancel := context.WithCancel(context.Background())
	defer serverCancel()
	clk, q, p := newFakeShutdown(t, grace, serverCancel)
	exits := stubExitProcess(t, clk)
	lifetime, stop := context.WithCancel(context.Background())
	defer stop()

	returned := make(chan error, 1)
	go func() {
		returned <- awaitServerExit(
			serverCtx,
			make(chan error),
			serverCancel,
			func() { select {} }, // wedged server never finishes
			func(context.Context) error { return nil },
			p.exitSignal(lifetime.Done()),
			p.exitCloseContext,
			nil,
		)
	}()

	q.begin(syscall.SIGTERM)
	require.True(t, clk.WaitFor(shutdownTestWait, func(n int) bool { return n >= 1 }), "exitSignal timer not armed")

	// At T0 + S (13s), exitSignal must not fire yet (catches m3 on behaviour).
	clk.Advance(13 * time.Second)
	select {
	case at := <-exits:
		t.Fatalf("exitProcess called early at %s (before unwind window)", at.Sub(shutdownTestT0))
	case <-time.After(25 * time.Millisecond):
	}

	// At T0 + 14s (exitWaitEnd), exitSignal fires and exits 1 strictly before exitBy (14.75s).
	clk.Advance(time.Second)
	select {
	case at := <-exits:
		assert.Equal(t, shutdownTestT0.Add(14*time.Second), at)
		assert.True(t, at.Before(p.budget.exitBy(shutdownTestT0)), "exit at %s must be strictly before exitBy %s", at, p.budget.exitBy(shutdownTestT0))
	case <-time.After(shutdownTestWait):
		t.Fatal("wedged server did not trigger exitProcess(1) at exitWaitEnd")
	}
	select {
	case err := <-returned:
		assert.NoError(t, err)
	case <-time.After(shutdownTestWait):
		t.Fatal("awaitServerExit did not return after stubbed exit")
	}
}
