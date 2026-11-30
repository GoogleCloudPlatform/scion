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

package relay_test

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/conduit"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/registry"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/relay"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/relay/relaytest"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/transport"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/transport/ws"
	conduitv1 "github.com/GoogleCloudPlatform/scion/proto/conduit/v1"
)

// graceAgent registers agent id under key and dials it with a GoAway
// recorder (drop hides the GoAway from the target, so it keeps opening
// streams on the old session).
func graceAgent(t *testing.T, w *relaytest.World, n *relaytest.Node, key, id string, drop bool) (conduit.LocalSession, conduit.LocalSession, <-chan *conduitv1.GoAway) {
	t.Helper()
	w.SetPrincipal(key, relay.Principal{Kind: registry.PrincipalAgent, ID: id, ProjectID: project,
		Agent: relay.AgentIncarnationFacts{LaunchID: "L1", Generation: 1}})
	cfg := echoConfig()
	var goAways <-chan *conduitv1.GoAway
	cfg.Interceptor, goAways = goAwayRecorder(drop)
	target, wel := n.MustDial(key, relaytest.AgentHello(id, "L1", "", "pty"), cfg)
	ls, _ := openEcho(t, n, wel.GetSessionId())
	return target, ls, goAways
}

// TestShutdownDrainCap: shutdown_grace - 2s, clamped at 0.
func TestShutdownDrainCap(t *testing.T) {
	for grace, want := range map[time.Duration]time.Duration{
		10 * time.Second: 8 * time.Second,
		30 * time.Second: 28 * time.Second,
		2 * time.Second:  0,
		time.Second:      0,
	} {
		if got := relay.ShutdownDrainCap(grace); got != want {
			t.Errorf("ShutdownDrainCap(%s) = %s, want %s", grace, got, want)
		}
	}
}

// TestShutdownGrace_GoAwayBeforeSentHook (criterion 26): a capped
// Shutdown with shutdown_grace = 10s sends GoAway to every session with
// drain_deadline_ms <= 8000, and reports GoAwaysSent only once every
// session has had its GoAway (the hub closes the listeners after that
// report). A StreamOpen the target sends on the old session after the
// GoAway is refused with 4503 relay_restart.
func TestShutdownGrace_GoAwayBeforeSentHook(t *testing.T) {
	w := relaytest.NewWorld(t)
	n := lifetimeNode(t, w, 0, 0)
	_, lsA, goAwaysA := graceAgent(t, w, n, "a", "agent-a", false)
	targetB, lsB, goAwaysB := graceAgent(t, w, n, "b", "agent-b", true)

	sentDraining := make(chan [2]bool, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		result <- n.Relay.ShutdownWith(ctx, relay.ShutdownOptions{
			CapDrain: true,
			DrainCap: relay.ShutdownDrainCap(10 * time.Second),
			GoAwaysSent: func() {
				sentDraining <- [2]bool{lsA.Info().Draining, lsB.Info().Draining}
			},
		})
	}()
	if got := relaytest.Wait(t, sentDraining, "GoAwaysSent"); got != [2]bool{true, true} {
		t.Fatalf("at GoAwaysSent, sessions draining = %v, want both", got)
	}
	for name, ch := range map[string]<-chan *conduitv1.GoAway{"a": goAwaysA, "b": goAwaysB} {
		g := relaytest.Wait(t, ch, "GoAway at target "+name)
		if g.GetReason() != relay.ReasonDraining || g.GetDrainDeadlineMs() == 0 || g.GetDrainDeadlineMs() > 8000 {
			t.Fatalf("target %s GoAway = {%q, %dms}, want {draining, 1..8000ms}", name, g.GetReason(), g.GetDrainDeadlineMs())
		}
		if g.GetDrainDeadlineMs() != 8000 {
			t.Fatalf("target %s drain_deadline_ms = %d, want 8000 (10s grace - 2s)", name, g.GetDrainDeadlineMs())
		}
	}

	// B never saw its GoAway: a StreamOpen on the old session gets 4503.
	octx, ocancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer ocancel()
	_, err := targetB.OpenStream(octx, &conduitv1.StreamOpen{Kind: conduitv1.StreamKind_STREAM_KIND_PTY})
	var ce *conduit.CloseError
	if !errors.As(err, &ce) || ce.Code != conduit.CloseRelayRestart || !strings.HasPrefix(ce.Reason, relay.ReasonRelayRestart) {
		t.Fatalf("StreamOpen after GoAway = %v, want StreamClose{4503 relay_restart}", err)
	}

	// The drain ends at the 8s deadline.
	t0 := n.Clock.Now()
	waitTimer(t, n, t0.Add(8*time.Second), "capped drain deadline")
	n.Clock.Advance(8*time.Second - time.Millisecond)
	if isClosed(lsA.Done()) || isClosed(lsB.Done()) {
		t.Fatal("session closed before the 8s drain deadline")
	}
	n.Clock.Advance(time.Millisecond)
	relaytest.WaitClosed(t, lsA.Done(), "session a to end at 8s")
	relaytest.WaitClosed(t, lsB.Done(), "session b to end at 8s")
	if err := relaytest.Wait(t, result, "Shutdown to return"); err != nil {
		t.Fatalf("ShutdownWith = %v", err)
	}
}

// TestShutdownGrace_DrainDeadline pins the drain deadline a SIGTERM drain
// sends: min(drain_deadline_ms, shutdown_grace - 2s) when shutdown_grace
// is set, the 1ms floor when that is 0 or less (never 0, which is the 30s
// session default), and the unchanged 30s when it is unset.
func TestShutdownGrace_DrainDeadline(t *testing.T) {
	for _, tc := range []struct {
		name   string
		opts   relay.ShutdownOptions
		wantMs uint32
	}{
		{name: "unset (plain Shutdown)", opts: relay.ShutdownOptions{}, wantMs: 30000},
		{name: "grace 10s", opts: relay.ShutdownOptions{CapDrain: true, DrainCap: relay.ShutdownDrainCap(10 * time.Second)}, wantMs: 8000},
		{name: "grace 40s keeps 30s", opts: relay.ShutdownOptions{CapDrain: true, DrainCap: relay.ShutdownDrainCap(40 * time.Second)}, wantMs: 30000},
		{name: "grace 2s floors at 1ms", opts: relay.ShutdownOptions{CapDrain: true, DrainCap: relay.ShutdownDrainCap(2 * time.Second)}, wantMs: 1},
		{name: "grace 1s floors at 1ms", opts: relay.ShutdownOptions{CapDrain: true, DrainCap: relay.ShutdownDrainCap(time.Second)}, wantMs: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := relaytest.NewWorld(t)
			n := lifetimeNode(t, w, 0, 0)
			_, ls, goAways := graceAgent(t, w, n, "a", "agent-a", false)
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			result := make(chan error, 1)
			go func() { result <- n.Relay.ShutdownWith(ctx, tc.opts) }()
			g := relaytest.Wait(t, goAways, "drain GoAway")
			if g.GetDrainDeadlineMs() != tc.wantMs {
				t.Fatalf("drain_deadline_ms = %d, want %d", g.GetDrainDeadlineMs(), tc.wantMs)
			}
			// End the drain: advance past the deadline once it is armed.
			waitTimer(t, n, n.Clock.Now().Add(time.Duration(tc.wantMs)*time.Millisecond), "drain deadline")
			n.Clock.Advance(time.Duration(tc.wantMs) * time.Millisecond)
			relaytest.WaitClosed(t, ls.Done(), "session to end at the drain deadline")
			if err := relaytest.Wait(t, result, "Shutdown to return"); err != nil {
				t.Fatalf("ShutdownWith = %v", err)
			}
		})
	}
}

// TestShutdownGrace_LifetimeGoAwayUnchanged: the SIGTERM cap applies only
// to the shutdown drain; a lifetime GoAway still carries the usual 30s
// drain deadline (the full lifetime behaviour is pinned by the
// TestLifetimeCap tests, which this change leaves untouched).
func TestShutdownGrace_LifetimeGoAwayUnchanged(t *testing.T) {
	w := relaytest.NewWorld(t)
	n := lifetimeNode(t, w, 120*time.Second, 0)
	t0 := n.Clock.Now()
	_, ls, goAways := graceAgent(t, w, n, "a", "agent-a", false)
	waitTimer(t, n, t0.Add(60*time.Second), "lifetime GoAway")
	n.Clock.Advance(60 * time.Second)
	g := relaytest.Wait(t, goAways, "lifetime GoAway")
	if g.GetReason() != relay.ReasonRelayRestart || g.GetDrainDeadlineMs() != 30000 {
		t.Fatalf("lifetime GoAway = {%q, %dms}, want {relay_restart, 30000ms}", g.GetReason(), g.GetDrainDeadlineMs())
	}
	if !ls.Info().Draining {
		t.Fatal("session not draining after the lifetime GoAway")
	}
}

// switchDialer dials first, then every later attempt dials next (a load
// balancer sending the replacement session to a surviving relay).
type switchDialer struct {
	first, next transport.Dialer
	dials       int
}

func (d *switchDialer) Dial(ctx context.Context) (transport.Conn, error) {
	d.dials++
	if d.dials == 1 {
		return d.first.Dial(ctx)
	}
	return d.next.Dial(ctx)
}

func nodeDialer(n *relaytest.Node, key string) transport.Dialer {
	return &ws.Dialer{URL: "ws" + strings.TrimPrefix(n.Public.URL, "http") + "/?principal=" + key}
}

// TestShutdownGrace_ReplacementBeforeOldEnds (criterion 26): after the
// SIGTERM GoAway the dialer opens a replacement session on another relay
// while the old session is still draining.
func TestShutdownGrace_ReplacementBeforeOldEnds(t *testing.T) {
	w := relaytest.NewWorld(t)
	a := lifetimeNode(t, w, 0, 0)
	b := w.StartNode("relay-b", nil)
	w.SetPrincipal("a", agentPrincipal("L1", 1))

	type welcome struct {
		s conduit.Session
		w *conduitv1.Welcome
	}
	sessions := make(chan welcome, 4)
	rc := &conduit.Reconnector{
		Dialer:    &switchDialer{first: nodeDialer(a, "a"), next: nodeDialer(b, "a")},
		Config:    echoConfig(),
		Hello:     func() *conduitv1.Hello { return relaytest.AgentHello(agentID, "L1", "", "pty") },
		Backoff:   &conduit.Backoff{Rand: func(int64) int64 { return 0 }},
		OnSession: func(_ context.Context, s conduit.Session, wel *conduitv1.Welcome) { sessions <- welcome{s, wel} },
	}
	rctx, rcancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() { runDone <- rc.Run(rctx) }()
	t.Cleanup(func() { rcancel(); <-runDone })

	first := relaytest.Wait(t, sessions, "first session")
	if got := first.w.GetRelayInstanceId(); got != "relay-a" {
		t.Fatalf("first session on %q, want relay-a", got)
	}
	ls, _ := openEcho(t, a, first.w.GetSessionId())

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	go func() {
		_ = a.Relay.ShutdownWith(ctx, relay.ShutdownOptions{CapDrain: true, DrainCap: relay.ShutdownDrainCap(10 * time.Second)})
	}()

	second := relaytest.Wait(t, sessions, "replacement session")
	if got := second.w.GetRelayInstanceId(); got != "relay-b" {
		t.Fatalf("replacement session on %q, want relay-b", got)
	}
	// relay-a's sessions run on its fake clock, which has not moved: the
	// old session is still draining when the replacement is up.
	if isClosed(ls.Done()) || !ls.Info().Draining {
		t.Fatalf("old session ended (%v) or not draining before the replacement came up", ls.Err())
	}
}

// blockDrainWrites makes the two draining writes of a drain hang until
// their ctx ends (a slow registry that honours ctx). Each blocked write
// reports on started, and its ctx error on ended.
func blockDrainWrites(w *relaytest.World) (on *atomic.Bool, started chan struct{}, ended chan error) {
	on = &atomic.Bool{}
	started, ended = make(chan struct{}, 2), make(chan error, 2)
	w.Store.Fault = func(ctx context.Context, op string) error {
		if on.Load() && (op == registry.OpSetRelaySessionsDraining || op == registry.OpSetRelayDraining) {
			started <- struct{}{}
			<-ctx.Done()
			ended <- ctx.Err()
			return ctx.Err()
		}
		return nil
	}
	return on, started, ended
}

// TestShutdownGrace_SlowRegistryBoundedByCap (criterion 26): in a capped
// drain (shutdown_grace = 10s, cap 8s) whose registry writes hang, the
// writes are cancelled at the cap less the send margin (7.5s on the relay
// clock, before deleteTimeout's 10s) and every session gets its GoAway
// then, still before the cap.
func TestShutdownGrace_SlowRegistryBoundedByCap(t *testing.T) {
	w := relaytest.NewWorld(t)
	on, started, ended := blockDrainWrites(w)
	n := lifetimeNode(t, w, 0, 0)
	_, lsA, goAwaysA := graceAgent(t, w, n, "a", "agent-a", false)
	_, lsB, goAwaysB := graceAgent(t, w, n, "b", "agent-b", false)
	on.Store(true)
	t0 := n.Clock.Now()

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	go func() {
		_ = n.Relay.ShutdownWith(ctx, relay.ShutdownOptions{CapDrain: true, DrainCap: relay.ShutdownDrainCap(10 * time.Second)})
	}()
	relaytest.Wait(t, started, "first draining write")
	relaytest.Wait(t, started, "second draining write")
	bound := 7500 * time.Millisecond
	waitTimer(t, n, t0.Add(bound), "registry-write bound")
	n.Clock.Advance(bound - time.Millisecond)
	if lsA.Info().Draining || lsB.Info().Draining {
		t.Fatal("GoAway sent before the registry writes ended or hit the bound")
	}
	n.Clock.Advance(time.Millisecond)
	for i := 0; i < 2; i++ {
		select {
		case err := <-ended:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("registry write ended with %v, want cancelled at the bound", err)
			}
		case <-time.After(5 * time.Second): // deleteTimeout (10s) is longer
			t.Fatal("registry writes not cancelled at the bound")
		}
	}
	for name, ch := range map[string]<-chan *conduitv1.GoAway{"a": goAwaysA, "b": goAwaysB} {
		select {
		case g := <-ch:
			if g.GetDrainDeadlineMs() == 0 || g.GetDrainDeadlineMs() > 8000 {
				t.Fatalf("target %s drain_deadline_ms = %d, want 1..8000", name, g.GetDrainDeadlineMs())
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("target %s got no GoAway after the bound", name)
		}
	}
	if elapsed := n.Clock.Now().Sub(t0); elapsed >= 8*time.Second {
		t.Fatalf("GoAways sent %s after SIGTERM, want before the 8s cap", elapsed)
	}
}

// TestShutdownGrace_SlowRegistryUncappedUnchanged: without a cap
// (shutdown_grace unset) the draining writes are bounded only as before,
// by deleteTimeout and Shutdown's ctx: moving the relay clock past where a
// capped drain would give up does not cancel them, and they end with the
// ctx's own deadline.
func TestShutdownGrace_SlowRegistryUncappedUnchanged(t *testing.T) {
	w := relaytest.NewWorld(t)
	on, started, ended := blockDrainWrites(w)
	n := lifetimeNode(t, w, 0, 0)
	_, ls, goAways := graceAgent(t, w, n, "a", "agent-a", false)
	on.Store(true)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	go func() { _ = n.Relay.Shutdown(ctx) }()
	relaytest.Wait(t, started, "first draining write")
	relaytest.Wait(t, started, "second draining write")
	n.Clock.Advance(time.Minute)
	for i := 0; i < 2; i++ {
		err := relaytest.Wait(t, ended, "registry write to end")
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("uncapped registry write ended with %v, want Shutdown's ctx deadline", err)
		}
	}
	g := relaytest.Wait(t, goAways, "GoAway")
	if g.GetDrainDeadlineMs() != 30000 {
		t.Fatalf("drain_deadline_ms = %d, want the unchanged 30000", g.GetDrainDeadlineMs())
	}
	if !ls.Info().Draining {
		t.Fatal("session not draining")
	}
}

// messages counts the records whose message contains substr.
func (h *captureHandler) messages(substr string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, r := range h.recs {
		if strings.Contains(r.Message, substr) {
			n++
		}
	}
	return n
}

// TestShutdownGrace_ZeroBoundSendsAtOnce (criterion 26): with
// shutdown_grace = 2s the cap is 0, so the drain's registry writes get no
// time. With a registry that hangs, every session still gets its GoAway at
// once (the relay clock never moves), with the 1ms floor deadline; the
// writes end cancelled, and the relay logs the zero-bound warning once,
// not the timeout one.
func TestShutdownGrace_ZeroBoundSendsAtOnce(t *testing.T) {
	w := relaytest.NewWorld(t)
	on, _, ended := blockDrainWrites(w)
	logs := &captureHandler{}
	n := w.StartNode("relay-a", func(c *relay.Config) {
		c.Session.Clock = c.Clock
		c.Session.PingInterval = 24 * time.Hour
		c.Session.PongWait = 48 * time.Hour
		c.Session.WriteWait = 7 * 24 * time.Hour
		c.Logger = slog.New(logs)
	})
	_, lsA, goAwaysA := graceAgent(t, w, n, "a", "agent-a", false)
	_, lsB, goAwaysB := graceAgent(t, w, n, "b", "agent-b", false)
	on.Store(true)
	t0 := n.Clock.Now()

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	go func() {
		_ = n.Relay.ShutdownWith(ctx, relay.ShutdownOptions{CapDrain: true, DrainCap: relay.ShutdownDrainCap(2 * time.Second)})
	}()
	for name, ch := range map[string]<-chan *conduitv1.GoAway{"a": goAwaysA, "b": goAwaysB} {
		select {
		case g := <-ch:
			if g.GetDrainDeadlineMs() != 1 {
				t.Fatalf("target %s drain_deadline_ms = %d, want the 1ms floor", name, g.GetDrainDeadlineMs())
			}
		case <-time.After(5 * time.Second): // deleteTimeout (10s) is longer
			t.Fatalf("target %s got no GoAway without the relay clock moving", name)
		}
	}
	if !n.Clock.Now().Equal(t0) {
		t.Fatalf("relay clock moved by %s", n.Clock.Now().Sub(t0))
	}
	if !lsA.Info().Draining || !lsB.Info().Draining {
		t.Fatal("sessions not draining after the GoAways")
	}
	for i := 0; i < 2; i++ {
		select {
		case err := <-ended:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("registry write ended with %v, want cancelled at once", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("registry writes not cancelled")
		}
	}
	if got := logs.messages("shutdown grace leaves no time for registry writes"); got != 1 {
		t.Fatalf("zero-bound warning logged %d times, want once", got)
	}
	if got := logs.messages("did not finish in time"); got != 0 {
		t.Fatalf("timeout warning logged %d times at a zero bound, want none", got)
	}
}

// TestCloseLate_FlushesDirectSessionAndInternalHop4503 (ptone/scion#10125):
// when ShutdownWith's context expires while a direct agent session and a
// cross-relay internal-hop splice (serveStream) are open, closeLate waits
// (bounded by closeLateFlushTimeout) for the 4503 close frames to flush on
// both the direct session and the internal hop before ShutdownWith returns.
// Severing every raw server-side TCP connection the instant ShutdownWith
// returns (modelling os.Exit) must still leave both the cross-relay hop and
// the direct agent session observing 4503 relay_restart.
func TestCloseLate_FlushesDirectSessionAndInternalHop4503(t *testing.T) {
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

	w := relaytest.NewWorld(t)
	a := w.StartNode("relay-a", nil)
	b := w.StartNode("relay-b", nil)

	// Wrap relay A's public Serve and InternalHandler in unstarted servers so
	// ConnState records every raw server-side TCP conn without mutating live servers.
	pubSrv := httptest.NewUnstartedServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		conn, err := ws.Upgrade(rw, req, nil, ws.Options{})
		if err != nil {
			return
		}
		_ = a.Relay.Serve(req.Context(), conn, agentPrincipal("L1", 1))
	}))
	pubSrv.Config.ConnState = recordConn
	pubSrv.Start()
	defer pubSrv.Close()

	intSrv := httptest.NewUnstartedServer(a.Relay.InternalHandler())
	intSrv.Config.ConnState = recordConn
	intSrv.Start()
	defer intSrv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	targetSess, wel, err := conduit.Dial(
		ctx,
		&ws.Dialer{URL: "ws" + strings.TrimPrefix(pubSrv.URL, "http")},
		echoConfig(),
		relaytest.AgentHello(agentID, "L1", "", "pty"),
	)
	if err != nil {
		t.Fatalf("agent dial: %v", err)
	}
	target := targetSess.(conduit.LocalSession)
	defer func() { _ = target.Close() }()

	rec := registry.SessionRecord{
		SessionID:       wel.GetSessionId(),
		RelayInstanceID: "relay-a",
		RelayGeneration: a.Relay.Generation(),
		PrincipalKind:   registry.PrincipalAgent,
		PrincipalID:     agentID,
		ProjectID:       project,
	}
	want := registry.Want{ProjectID: project, Incarnation: "L1"}
	remote := relay.NewRemoteSession(b.Peers, intSrv.URL, rec, want)
	remoteStream, err := remote.OpenStream(ctx, &conduitv1.StreamOpen{Kind: conduitv1.StreamKind_STREAM_KIND_PTY})
	if err != nil {
		t.Fatalf("remote OpenStream: %v", err)
	}
	defer func() { _ = remoteStream.Close() }()

	// Exchange echo bytes to prove the internal-hop splice is live.
	if _, err := remoteStream.Write([]byte("ping")); err != nil {
		t.Fatalf("remote Write: %v", err)
	}
	buf := make([]byte, 4)
	if _, err := remoteStream.Read(buf); err != nil || string(buf) != "ping" {
		t.Fatalf("remote Read = %q, %v; want ping", buf, err)
	}

	// Cancel ShutdownWith immediately to drive closeLate while the session and
	// internal-hop splice are still open, then sever every raw server-side TCP
	// connection the instant ShutdownWith returns (modelling os.Exit).
	sctx, scancel := context.WithCancel(context.Background())
	scancel()
	err = a.Relay.ShutdownWith(sctx, relay.ShutdownOptions{CapDrain: true, DrainCap: time.Second})
	severAll()
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("ShutdownWith = %v, want context.Canceled", err)
	}

	// Peer relay B must have received 4503 relay_restart on the internal hop before sever.
	_, readErr := remoteStream.Read(buf)
	var ce *conduit.CloseError
	if !errors.As(readErr, &ce) || ce.Code != conduit.CloseRelayRestart || !strings.HasPrefix(ce.Reason, relay.ReasonRelayRestart) {
		t.Fatalf("remote hop Read err = %v, want CloseError{4503, relay_restart...}", readErr)
	}

	// Direct agent session must also have received 4503 before sever.
	relaytest.WaitClosed(t, target.Done(), "agent session to close with 4503")
	if got := conduit.CodeOf(target.Err(), 0); got != conduit.CloseRelayRestart {
		t.Fatalf("agent session close code = %d (%v), want 4503", got, target.Err())
	}
}
