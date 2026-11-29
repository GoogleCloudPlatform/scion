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
	"io"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/conduit"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/registry"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/relay"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/relay/relaytest"
	conduitv1 "github.com/GoogleCloudPlatform/scion/proto/conduit/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestConduitShutdown_CleanDrainFlushes4503AndExitsZero (ptone/scion#10125):
// on SIGTERM with shutdown_grace = 15s and a stream still open at the drain
// deadline (T0 + 13s), teardownContext expires at T0 + S (13s), the relay's
// closeLate sends 4503 relay_restart and flushes the close frames, the server
// WaitGroup returns before exitWaitEnd (T0 + 14s), awaitServerExit returns nil
// (exit 0 without calling exitProcess), and the connected peer receives close
// 4503 relay_restart.
func TestConduitShutdown_CleanDrainFlushes4503AndExitsZero(t *testing.T) {
	const grace = 15 * time.Second
	const drainCap = 13 * time.Second // shutdown_grace - 2s

	serverCtx, serverCancel := context.WithCancel(context.Background())
	defer serverCancel()
	clk, q, p := newFakeShutdown(t, grace, serverCancel)
	exits := stubExitProcess(t, clk)
	lifetime, stop := context.WithCancel(context.Background())
	defer stop()

	// Real in-process relay over loopback WebSocket. Use a long-lived relay
	// clock separate from the shutdown clock so teardownContext (on clk)
	// drives the T0 + S deadline, matching the live race where teardownCtx
	// expires just before the session's own drainTimer.
	w := relaytest.NewWorld(t)
	n := w.StartNode("hub-b", func(c *relay.Config) {
		c.Session.Clock = c.Clock
		c.Session.PingInterval = 24 * time.Hour
		c.Session.PongWait = 48 * time.Hour
		c.Session.WriteWait = 5 * time.Second
	})
	w.SetPrincipal("agent-key", relay.Principal{
		Kind:      registry.PrincipalAgent,
		ID:        "agent-1",
		ProjectID: "proj-1",
		Agent:     relay.AgentIncarnationFacts{LaunchID: "L1", Generation: 1},
	})

	streamAccepted := make(chan conduit.Stream, 1)
	goAways := make(chan *conduitv1.GoAway, 4)
	agentCfg := conduit.Config{
		StreamHandler: conduit.StreamHandlerFunc(func(_ context.Context, _ *conduitv1.StreamOpen, ps conduit.PendingStream) error {
			st, err := ps.Accept()
			if err != nil {
				return err
			}
			streamAccepted <- st
			// Keep the stream open until the relay closes it at the drain deadline.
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
	target, wel := n.MustDial("agent-key", relaytest.AgentHello("agent-1", "L1", "", "pty"), agentCfg)

	// Open an active stream on the session and hold it open across the drain deadline.
	ls, _, ok := n.Relay.Local(context.Background(), wel.GetSessionId())
	require.True(t, ok, "session not held by relay")
	openCtx, openCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer openCancel()
	relayStream, err := ls.OpenStream(openCtx, &conduitv1.StreamOpen{Kind: conduitv1.StreamKind_STREAM_KIND_PTY})
	require.NoError(t, err)
	defer func() { _ = relayStream.Close() }()

	var agentStream conduit.Stream
	select {
	case agentStream = <-streamAccepted:
	case <-time.After(shutdownTestWait):
		t.Fatal("agent did not accept stream")
	}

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
		returned <- awaitServerExit(
			serverCtx,
			make(chan error),
			serverCancel,
			wg.Wait,
			nil,
			p.exitSignal(lifetime.Done()),
			p.exitCloseContext,
			nil,
		)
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

	// Wait until both teardownContext (T0 + 13s) and exitSignal (T0 + 14s) are armed.
	require.True(t, clk.WaitForTimer(shutdownTestWait, shutdownTestT0.Add(drainCap)), "teardown timer not armed at T0+S")
	require.True(t, clk.WaitForTimer(shutdownTestWait, shutdownTestT0.Add(14*time.Second)), "exitWaitEnd timer not armed at T0+14s")

	// Advance to T0 + S (13s): teardownContext expires, relay.closeLate sends
	// 4503 relay_restart and flushes, and wg.Wait returns cleanly before exitWaitEnd.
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

	// Client must have received the 4503 relay_restart close on both session and open stream.
	select {
	case <-target.Done():
		assert.Equal(t, conduit.CloseRelayRestart, conduit.CodeOf(target.Err(), 0), "agent session close code: %v", target.Err())
	case <-time.After(shutdownTestWait):
		t.Fatal("agent session did not end with 4503")
	}

	buf := make([]byte, 16)
	_, readErr := agentStream.Read(buf)
	require.Error(t, readErr)
	assert.NotEqual(t, io.EOF, readErr)
	assert.Equal(t, conduit.CloseRelayRestart, conduit.CodeOf(readErr, 0), "agent stream close code: %v", readErr)

	// Confirm the second GoAway frame carrying 4503 relay_restart reached the peer.
	select {
	case g := <-goAways:
		assert.Equal(t, conduit.CloseRelayRestart, g.GetCode())
		assert.True(t, strings.HasPrefix(g.GetReason(), relay.ReasonRelayRestart), "close GoAway reason = %q, want prefix %q", g.GetReason(), relay.ReasonRelayRestart)
	case <-time.After(shutdownTestWait):
		t.Fatal("agent did not receive 4503 relay_restart close GoAway")
	}
}

// TestConduitShutdown_WedgedServerExitsOneBeforeExitBy (ptone/scion#10125):
// when a server is genuinely wedged and ignores teardownContext.Done(),
// exitSignal fires at exitWaitEnd (T0 + 14s for grace = 15s) and exits 1
// strictly before exitBy (T0 + 14.75s).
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
	require.True(t, clk.WaitForTimer(shutdownTestWait, shutdownTestT0.Add(14*time.Second)), "exitWaitEnd timer not armed")

	// At T0 + S (13s), exitSignal must not fire yet.
	clk.Advance(13 * time.Second)
	select {
	case at := <-exits:
		t.Fatalf("exitProcess called early at %s", at.Sub(shutdownTestT0))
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
