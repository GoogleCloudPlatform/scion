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

package c19driver

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/conduit"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/clock"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/grant"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/transport/ws"
	conduitv1 "github.com/GoogleCloudPlatform/scion/proto/conduit/v1"
)

type fakeRelayAdmitter struct{ relayID string }

func (a fakeRelayAdmitter) Admit(_ context.Context, h *conduitv1.Hello) (*conduitv1.Welcome, error) {
	return &conduitv1.Welcome{
		SessionId:       "sess-" + h.GetPrincipalId(),
		RelayInstanceId: a.relayID,
	}, nil
}

func (a fakeRelayAdmitter) Refresh(_ context.Context, _ *conduitv1.AuthRefresh) error {
	return nil
}

// startFakeRelayServer starts a minimal Conduit WebSocket hub that admits agent
// sessions with the given relayInstanceID.
func startFakeRelayServer(t *testing.T, relayInstanceID string) *httptest.Server {
	t.Helper()
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/conduit" {
			http.NotFound(w, r)
			return
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		tr := ws.New(conn, ws.Options{})
		s, err := conduit.Accept(r.Context(), tr, conduit.Config{Clock: clock.Real()}, fakeRelayAdmitter{relayID: relayInstanceID})
		if err != nil {
			_ = conn.Close()
			return
		}
		<-s.(conduit.LocalSession).Done()
	}))
	t.Cleanup(srv.Close)
	return srv
}

type controllableFakeRelay struct {
	URL          string
	dials        atomic.Int32
	secondDialCh chan struct{}
	secondOnce   sync.Once
	mu           sync.Mutex
	firstConn    *websocket.Conn
}

func (r *controllableFakeRelay) closeFirstSession() {
	r.mu.Lock()
	c := r.firstConn
	r.mu.Unlock()
	if c != nil {
		_ = c.Close()
	}
}

func startControllableFakeRelayServer(t *testing.T, relayInstanceID string) *controllableFakeRelay {
	t.Helper()
	relay := &controllableFakeRelay{secondDialCh: make(chan struct{})}
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/conduit" {
			http.NotFound(w, r)
			return
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		n := relay.dials.Add(1)
		if n == 1 {
			relay.mu.Lock()
			relay.firstConn = conn
			relay.mu.Unlock()
		} else if n >= 2 {
			relay.secondOnce.Do(func() { close(relay.secondDialCh) })
		}
		tr := ws.New(conn, ws.Options{})
		s, err := conduit.Accept(r.Context(), tr, conduit.Config{Clock: clock.Real()}, fakeRelayAdmitter{relayID: relayInstanceID})
		if err != nil {
			_ = conn.Close()
			return
		}
		<-s.(conduit.LocalSession).Done()
	}))
	t.Cleanup(srv.Close)
	relay.URL = srv.URL
	return relay
}

// TestWorkloadJSONEchoesAllParameters verifies that every L6 workload parameter
// is echoed in the JSON report's workload object.
func TestWorkloadJSONEchoesAllParameters(t *testing.T) {
	res, opts := healthyDeliverResult()
	res.LargeBodyPacing = 4 * time.Second
	res.PTYCount = 8
	res.BaselineControlSamples = 30
	res.BrokerRPCPacing = 300 * time.Millisecond
	res.BrokerRPCLatency = 4500 * time.Millisecond
	opts.BrokerDebounceMS = 500

	rep := BuildReport(res, opts)
	require.Equal(t, VerdictPassWithWaivers, rep.Verdict, FormatTable(rep))
	assert.Empty(t, rep.Workload.ProfileDeviations)

	raw, err := json.Marshal(rep)
	require.NoError(t, err)
	var decoded map[string]any
	require.NoError(t, json.Unmarshal(raw, &decoded))
	w, ok := decoded["workload"].(map[string]any)
	require.True(t, ok, "report must include workload object")
	for _, key := range []string{
		"profile", "agents", "duration_ms", "deliver_interval_ms",
		"extra_submits", "extra_submit_delay_ms", "large_body_count",
		"large_body_pacing_ms", "pty_count", "baseline_samples",
		"deliver_baseline_concurrency", "control_probe_rate", "rpc_concurrency",
		"rpc_pacing_ms", "broker_rpc_latency_ms", "effective_max_concurrent_rpcs",
		"broker_debounce_ms", "drained_upstream", "drained_relay_id", "stalled_tunnel",
	} {
		assert.Contains(t, w, key, "workload JSON must echo %q", key)
	}
}

// TestProbeAndTunnelNeverFallBackToDrainedAgent verifies the must-defeat
// case: agents 0 and 1 are both admitted on the drained hub (hub-b), and only
// agents 0 and 1 expose the tunnel port. The driver must NEVER open the stalled
// tunnel on a drained agent, must report stalled_tunnel_backpressure as
// INCOMPLETE with a clear reason, and must probe the same non-drained agent for
// both baseline and load.
func TestProbeAndTunnelNeverFallBackToDrainedAgent(t *testing.T) {
	hubA := startFakeRelayServer(t, "hub-a")
	hubB := startFakeRelayServer(t, "hub-b")

	targets := []AgentTarget{
		{AgentID: "agent-0", ProjectID: "p1", LaunchID: "l0", Token: "t0", HubURL: hubB.URL},
		{AgentID: "agent-1", ProjectID: "p1", LaunchID: "l1", Token: "t1", HubURL: hubB.URL},
		{AgentID: "agent-2", ProjectID: "p1", LaunchID: "l2", Token: "t2", HubURL: hubA.URL},
		{AgentID: "agent-3", ProjectID: "p1", LaunchID: "l3", Token: "t3", HubURL: hubA.URL},
	}

	var (
		mu             sync.Mutex
		tunnelTriedIDs []string
		probeIDs       []string
	)

	res, err := Run(context.Background(), Config{
		Mode:                   ModePhase2,
		Agents:                 targets,
		Duration:               400 * time.Millisecond,
		BaselineControlSamples: 25,
		ControlProbeRate:       10,
		DrainedRelayInstanceID: "hub-b",
		ControlProbe: func(_ context.Context, agentID string) error {
			mu.Lock()
			probeIDs = append(probeIDs, agentID)
			mu.Unlock()
			return nil
		},
		StalledTunnel: func(_ context.Context, agentID string) (StalledTunnelHandle, error) {
			mu.Lock()
			tunnelTriedIDs = append(tunnelTriedIDs, agentID)
			mu.Unlock()
			// Only drained agents 0 and 1 have port 8080 exposed; non-drained
			// agents 2 and 3 refuse the port.
			if agentID == "agent-0" || agentID == "agent-1" {
				return StalledTunnelHandle{Close: func() {}}, nil
			}
			return StalledTunnelHandle{}, errors.New("port 8080 is not an authorized target")
		},
	})
	require.NoError(t, err)

	assert.NotContains(t, tunnelTriedIDs, "agent-0", "must never try stalled tunnel on drained agent-0")
	assert.NotContains(t, tunnelTriedIDs, "agent-1", "must never try stalled tunnel on drained agent-1")
	assert.Equal(t, []string{"agent-2", "agent-3"}, tunnelTriedIDs, "must try non-drained candidates in order")
	assert.Equal(t, "agent-2", res.ProbeAgentID)
	assert.Equal(t, "hub-a", res.ProbeAgentRelay)
	assert.Empty(t, res.StalledTunnelAgentID)
	assert.Contains(t, res.StalledTunnelSetupErr, "no non-drained agent accepted stalled tunnel")

	require.NotEmpty(t, probeIDs)
	for _, id := range probeIDs {
		assert.Equal(t, "agent-2", id, "baseline and load probes must target the exact same non-drained agent")
	}

	rep := BuildReport(res, EvalOptions{})
	stalledBar := findBar(t, rep.Bars, BarStalledTunnel)
	assert.False(t, stalledBar.Evaluated, "stalled_tunnel_backpressure must be INCOMPLETE when no non-drained candidate works")
	assert.False(t, stalledBar.Pass)
	assert.Contains(t, stalledBar.Observed, "no non-drained agent accepted stalled tunnel")
}

// TestTunnelFallbackWithinNonDrainedRealignsBaseline verifies that when
// candidate 0 (non-drained) lacks the tunnel port and candidate 1 (non-drained)
// succeeds, baseline is re-run on candidate 1 so baseline, load, and stalled
// tunnel all target the same non-drained agent.
func TestTunnelFallbackWithinNonDrainedRealignsBaseline(t *testing.T) {
	hubA := startFakeRelayServer(t, "hub-a")
	hubB := startFakeRelayServer(t, "hub-b")

	targets := []AgentTarget{
		{AgentID: "agent-0", ProjectID: "p1", LaunchID: "l0", Token: "t0", HubURL: hubB.URL},
		{AgentID: "agent-1", ProjectID: "p1", LaunchID: "l1", Token: "t1", HubURL: hubA.URL},
		{AgentID: "agent-2", ProjectID: "p1", LaunchID: "l2", Token: "t2", HubURL: hubA.URL},
	}

	var (
		mu           sync.Mutex
		loadPhase    atomic.Bool
		loadProbeIDs []string
		tunnelOpens  []string
	)

	res, err := Run(context.Background(), Config{
		Mode:                   ModePhase2,
		Agents:                 targets,
		Duration:               350 * time.Millisecond,
		BaselineControlSamples: 25,
		ControlProbeRate:       10,
		DrainedRelayInstanceID: "hub-b",
		ControlProbe: func(_ context.Context, agentID string) error {
			if loadPhase.Load() {
				mu.Lock()
				loadProbeIDs = append(loadProbeIDs, agentID)
				mu.Unlock()
			}
			return nil
		},
		StalledTunnel: func(_ context.Context, agentID string) (StalledTunnelHandle, error) {
			mu.Lock()
			tunnelOpens = append(tunnelOpens, agentID)
			mu.Unlock()
			if agentID != "agent-2" {
				return StalledTunnelHandle{}, errors.New("port 8080 is not an authorized target")
			}
			return StalledTunnelHandle{
				ResumeAndRead: func(context.Context) (int64, error) { return 320 * 1024, nil },
				Close:         func() { loadPhase.Store(true) },
			}, nil
		},
	})
	require.NoError(t, err)

	assert.Equal(t, "agent-2", res.ProbeAgentID)
	assert.Equal(t, "agent-2", res.StalledTunnelAgentID)
	assert.Equal(t, "hub-a", res.ProbeAgentRelay)
	assert.Equal(t, "hub-a", res.StalledTunnelAgentRelay)
	assert.NotContains(t, tunnelOpens, "agent-0", "drained agent-0 must never be tried")
	assert.Equal(t, 25, len(res.BaselineControlLatencies), "baseline must be re-run cleanly on agent-2")
	require.NotEmpty(t, loadProbeIDs)
	for _, id := range loadProbeIDs {
		assert.Equal(t, "agent-2", id, "load probes must target the same agent as baseline and stalled tunnel")
	}
}

// driveFakeClock advances fakeClk in small deterministic steps across duration,
// waiting at each step until all expectedTimers (load deadline + sampler +
// workers) are parked on fakeClk so occupancy samples are completely
// independent of goroutine scheduling and host CPU load.
func driveFakeClock(t *testing.T, fakeClk *clock.Fake, duration time.Duration, expectedTimers int) func() {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		const stepSize = 2 * time.Millisecond
		for elapsed := time.Duration(0); elapsed < duration; {
			if !fakeClk.WaitFor(30*time.Second, func(n int) bool { return n >= expectedTimers }) {
				t.Errorf("driveFakeClock: timed out waiting for %d pending timers (have %d) at elapsed=%s",
					expectedTimers, fakeClk.Pending(), elapsed)
				return
			}
			step := stepSize
			if rem := duration - elapsed; rem < step {
				step = rem
			}
			fakeClk.Advance(step)
			elapsed += step
		}
	}()
	return func() { <-done }
}

// TestSustainedBrokerRPCConcurrency_SquareWaveFailsAndSustainedPasses proves
// that full-cycle staggering with pacing << latency (4.5:0.3 ratio) sustains
// >= 70% occupancy at >= 116 in-flight (PASS), whereas the old square-wave
// ratio (4.5:3.0) cannot hold >= 116 steady and FAILS broker_session_concurrency.
func TestSustainedBrokerRPCConcurrency_SquareWaveFailsAndSustainedPasses(t *testing.T) {
	hubA := startFakeRelayServer(t, "hub-a")
	targets := []AgentTarget{
		{AgentID: "agent-0", ProjectID: "p1", LaunchID: "l0", Token: "t0", HubURL: hubA.URL},
	}

	runProfile := func(t *testing.T, latency, pacing time.Duration) (*Result, BarResult) {
		t.Helper()
		const (
			workers  = 128
			duration = 2200 * time.Millisecond
		)
		fakeClk := clock.NewFake(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
		waitClock := driveFakeClock(t, fakeClk, duration, 1+1+workers)
		var inFlight, hw atomic.Int64
		res, err := Run(context.Background(), Config{
			Mode:                   ModeBrokerRPC,
			Agents:                 targets,
			Duration:               duration,
			Clock:                  fakeClk,
			BrokerRPCContinuous:    true,
			BrokerRPCConcurrency:   workers,
			BrokerRPCLatency:       latency,
			BrokerRPCPacing:        pacing,
			BrokerSessionHighWater: func() int64 { return hw.Load() },
			BrokerSessionInFlight:  func() int64 { return inFlight.Load() },
			BrokerSessionStats:     func() (string, []string, int64) { return "hub-a", []string{"hub-a"}, 0 },
			UpstreamRelayMap:       map[string]string{"hub-a": "hub-a", "hub-b": "hub-b"},
			BrokerRPCWithUpstream: func(ctx context.Context, seq int) (string, error) {
				cur := inFlight.Add(1)
				updateHighWater(&hw, cur)
				defer inFlight.Add(-1)
				upstream := "hub-a"
				if seq%2 == 1 {
					upstream = "hub-b"
				}
				ch, stop := clock.After(fakeClk, latency)
				select {
				case <-ctx.Done():
					stop()
					return upstream, ctx.Err()
				case <-ch:
					return upstream, nil
				}
			},
		})
		waitClock()
		require.NoError(t, err)
		// Set AgentCount=50 and Duration=30s so profile deviations do not mask
		// the concurrency bar's own PASS/FAIL evaluation.
		res.AgentCount = L6MinAgents
		res.Duration = L6BrokerRPCMinDuration
		rep := BuildReport(res, EvalOptions{
			CandidateSHA:    "c91627855dbffde889053aa49f3c0f0b5397c7fc",
			BuildProvenance: &Provenance{BuildRevision: "c91627855dbffde889053aa49f3c0f0b5397c7fc", BuildRevisionSource: "ldflags"},
		})
		return res, findBar(t, rep.Bars, BarBrokerSessionConcurrency)
	}

	// Old README ratio (4500ms latency / 3000ms pacing, scaled 10x faster):
	// expected steady-state in-flight = 128 * 450/750 = 76.8 < 116 -> FAIL.
	sqRes, sqBar := runProfile(t, 450*time.Millisecond, 300*time.Millisecond)
	assert.True(t, sqBar.Evaluated)
	assert.False(t, sqBar.Pass, "4.5:3.0 ratio must FAIL sustained concurrency bar (hw=%d, at_target=%d/%d)",
		sqRes.MaxConcurrentBrokerSessionRPCs, sqRes.BrokerSessionConcAtTarget, sqRes.BrokerSessionConcSamples)

	// New README ratio (4500ms latency / 300ms pacing, scaled 10x faster):
	// expected steady-state in-flight = 128 * 450/480 = 120 >= 116 -> PASS.
	okRes, okBar := runProfile(t, 450*time.Millisecond, 30*time.Millisecond)
	assert.True(t, okBar.Evaluated)
	assert.True(t, okBar.Pass, "4.5:0.3 ratio must PASS sustained concurrency bar (hw=%d, at_target=%d/%d, p10=%d, p50=%d)",
		okRes.MaxConcurrentBrokerSessionRPCs, okRes.BrokerSessionConcAtTarget, okRes.BrokerSessionConcSamples,
		okRes.BrokerSessionConcP10, okRes.BrokerSessionConcP50)
}

// TestFullCycleWorkerStaggerSmoothsOccupancy verifies that broker-RPC workers
// are staggered across the full cycle (latency + pacing) rather than pacing
// alone. With latency=200ms and pacing=100ms, full-cycle stagger holds steady
// in-flight near 128*200/300 = 85 (p10 >= 70), whereas pacing-only stagger
// collapses into a 0..128 square wave (p10 << 50).
func TestFullCycleWorkerStaggerSmoothsOccupancy(t *testing.T) {
	hubA := startFakeRelayServer(t, "hub-a")
	targets := []AgentTarget{
		{AgentID: "agent-0", ProjectID: "p1", LaunchID: "l0", Token: "t0", HubURL: hubA.URL},
	}
	const (
		workers  = 128
		duration = 1500 * time.Millisecond
		latency  = 200 * time.Millisecond
		pacing   = 100 * time.Millisecond
	)
	fakeClk := clock.NewFake(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	waitClock := driveFakeClock(t, fakeClk, duration, 1+1+workers)
	var inFlight, hw atomic.Int64
	res, err := Run(context.Background(), Config{
		Mode:                   ModeBrokerRPC,
		Agents:                 targets,
		Duration:               duration,
		Clock:                  fakeClk,
		BrokerRPCContinuous:    true,
		BrokerRPCConcurrency:   workers,
		BrokerRPCLatency:       latency,
		BrokerRPCPacing:        pacing,
		BrokerSessionHighWater: func() int64 { return hw.Load() },
		BrokerSessionInFlight:  func() int64 { return inFlight.Load() },
		BrokerRPC: func(ctx context.Context, _ int) error {
			cur := inFlight.Add(1)
			updateHighWater(&hw, cur)
			defer inFlight.Add(-1)
			ch, stop := clock.After(fakeClk, latency)
			select {
			case <-ctx.Done():
				stop()
				return ctx.Err()
			case <-ch:
				return nil
			}
		},
	})
	waitClock()
	require.NoError(t, err)
	assert.GreaterOrEqual(t, res.BrokerSessionConcP10, int64(70),
		"full-cycle stagger must keep steady-state p10 near 85 (got p10=%d, p50=%d, hw=%d)",
		res.BrokerSessionConcP10, res.BrokerSessionConcP50, res.MaxConcurrentBrokerSessionRPCs)
}

// TestDefaultClock_LoadDeadlinePropagatedToCallbacks pins that when Config.Clock
// is unset (the default real clock), loadCtx is created with context.WithDeadline
// so load-phase callbacks (ControlProbe and continuous BrokerRPC) observe the
// load-window deadline via ctx.Deadline() rather than only their 10s/15s
// per-call timeout.
func TestDefaultClock_LoadDeadlinePropagatedToCallbacks(t *testing.T) {
	t.Run("control_probe_sees_load_deadline", func(t *testing.T) {
		hubA := startFakeRelayServer(t, "hub-a")
		var (
			calls       atomic.Int64
			loadCalls   atomic.Int64
			withLoadDL  atomic.Int64
			maxObserved atomic.Int64
		)
		const dur = 300 * time.Millisecond
		_, err := Run(context.Background(), Config{
			Mode:                   ModePhase2,
			Duration:               dur,
			ControlProbeRate:       20.0,
			BaselineControlSamples: 2,
			Agents: []AgentTarget{
				{AgentID: "agent-0", ProjectID: "p1", LaunchID: "l0", Token: "t0", HubURL: hubA.URL},
			},
			ControlProbe: func(ctx context.Context, _ string) error {
				c := calls.Add(1)
				if c > 4 { // 2 warmup + 2 baseline
					loadCalls.Add(1)
					if dl, ok := ctx.Deadline(); ok {
						rem := time.Until(dl)
						updateHighWater(&maxObserved, int64(rem))
						// Load deadline is <= 300ms away (well below the 10s per-call timeout).
						if rem <= 2*time.Second {
							withLoadDL.Add(1)
						}
					}
				}
				return nil
			},
		})
		require.NoError(t, err)
		require.Greater(t, loadCalls.Load(), int64(0), "expected at least one load-phase ControlProbe call")
		assert.Equal(t, loadCalls.Load(), withLoadDL.Load(),
			"every load-phase ControlProbe must see the load deadline via ctx.Deadline() (max remaining=%s)",
			time.Duration(maxObserved.Load()))
	})

	t.Run("broker_rpc_continuous_sees_load_deadline", func(t *testing.T) {
		hubA := startFakeRelayServer(t, "hub-a")
		var (
			rpcCalls    atomic.Int64
			withLoadDL  atomic.Int64
			maxObserved atomic.Int64
		)
		const dur = 300 * time.Millisecond
		_, err := Run(context.Background(), Config{
			Mode:                 ModeBrokerRPC,
			Duration:             dur,
			BrokerRPCContinuous:  true,
			BrokerRPCConcurrency: 2,
			BrokerRPCPacing:      50 * time.Millisecond,
			Agents: []AgentTarget{
				{AgentID: "agent-0", ProjectID: "p1", LaunchID: "l0", Token: "t0", HubURL: hubA.URL},
			},
			BrokerRPC: func(ctx context.Context, _ int) error {
				rpcCalls.Add(1)
				if dl, ok := ctx.Deadline(); ok {
					rem := time.Until(dl)
					updateHighWater(&maxObserved, int64(rem))
					// Load deadline is <= 300ms away (well below the 15s per-call timeout).
					if rem <= 2*time.Second {
						withLoadDL.Add(1)
					}
				}
				return nil
			},
		})
		require.NoError(t, err)
		require.Greater(t, rpcCalls.Load(), int64(0), "expected at least one continuous BrokerRPC call")
		assert.Equal(t, rpcCalls.Load(), withLoadDL.Load(),
			"every continuous BrokerRPC must see the load deadline via ctx.Deadline() (max remaining=%s)",
			time.Duration(maxObserved.Load()))
	})
}

type admittedAgentSess struct {
	ls        conduit.LocalSession
	sessionID string
	inc       string
}

type captureAdmitter struct {
	relayID string
	onAdmit func(principalID, sessionID, inc string)
}

func (a captureAdmitter) Admit(_ context.Context, h *conduitv1.Hello) (*conduitv1.Welcome, error) {
	sid := "sess-" + h.GetPrincipalId()
	inc := h.GetCapabilities().GetEndpointIncarnation()
	if inc == "" {
		inc = "l0"
	}
	if a.onAdmit != nil {
		a.onAdmit(h.GetPrincipalId(), sid, inc)
	}
	return &conduitv1.Welcome{
		SessionId:           sid,
		RelayInstanceId:     a.relayID,
		ConnectionEpoch:     1,
		EndpointIncarnation: inc,
	}, nil
}

func (a captureAdmitter) Refresh(_ context.Context, _ *conduitv1.AuthRefresh) error { return nil }

// startFakeRelayWithTunnel starts a fake Conduit relay with a real Ed25519
// grant key so tests can open authorized TCP tunnel streams into the agent's
// DialLocal bulk producer.
func startFakeRelayWithTunnel(t *testing.T, relayInstanceID string) (*httptest.Server, func(ctx context.Context, agentID string) (conduit.Stream, conduit.LocalSession, error)) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	signer := grant.Signer{KeyID: "k-test", Key: priv}
	pubKey := grant.PublicKey{KeyID: "k-test", Key: pub}

	var (
		mu       sync.Mutex
		sessions = make(map[string]admittedAgentSess)
		notifyCh = make(chan struct{})
	)
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/conduit/grant-keys":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"keys": grant.ToWire([]grant.PublicKey{pubKey})})
			return
		case "/api/v1/conduit":
			conn, uerr := upgrader.Upgrade(w, r, nil)
			if uerr != nil {
				return
			}
			tr := ws.New(conn, ws.Options{})
			var principalID, sid, inc string
			s, aerr := conduit.Accept(r.Context(), tr, conduit.Config{Clock: clock.Real()}, captureAdmitter{
				relayID: relayInstanceID,
				onAdmit: func(id, sID, incarnation string) {
					principalID, sid, inc = id, sID, incarnation
				},
			})
			if aerr != nil {
				_ = conn.Close()
				return
			}
			ls := s.(conduit.LocalSession)
			mu.Lock()
			sessions[principalID] = admittedAgentSess{ls: ls, sessionID: sid, inc: inc}
			close(notifyCh)
			notifyCh = make(chan struct{})
			mu.Unlock()
			<-ls.Done()
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	openTCP := func(ctx context.Context, agentID string) (conduit.Stream, conduit.LocalSession, error) {
		waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		var as admittedAgentSess
		for {
			mu.Lock()
			var ok bool
			as, ok = sessions[agentID]
			ch := notifyCh
			mu.Unlock()
			if ok {
				break
			}
			select {
			case <-ch:
			case <-waitCtx.Done():
				return nil, nil, errors.New("agent session not admitted")
			}
		}
		params := map[string]string{grant.ParamHost: "127.0.0.1", grant.ParamPort: "8080"}
		now := time.Now().Truncate(time.Second)
		tok, merr := grant.Mint(&signer, grant.Claims{
			Issuer:    "scion-hub",
			Subject:   "user:u1",
			ProjectID: "p1",
			Target: grant.Target{
				Kind:                grant.TargetKindAgent,
				ID:                  agentID,
				EndpointIncarnation: as.inc,
				SessionID:           as.sessionID,
				ConnectionEpoch:     1,
			},
			Stream:    grant.StreamHeader{Kind: grant.StreamKindTCP, Params: params},
			NotBefore: now,
			Expiry:    now.Add(50 * time.Second),
		})
		if merr != nil {
			return nil, nil, merr
		}
		st, serr := as.ls.OpenStream(context.Background(), &conduitv1.StreamOpen{
			Kind:   conduitv1.StreamKind_STREAM_KIND_TCP,
			Params: params,
			Grant:  tok,
		})
		return st, as.ls, serr
	}
	return srv, openTCP
}

// TestStalledTunnel_MidRunDeathAndNoResumeKilled exercises the real DialLocal
// bulk producer and load-end ResumeAndRead liveness check inside c19driver.Run:
//   - Subtest 1: closing the real tunnel stream mid-run causes the
//     DialLocal producer to exit early, recording StalledTunnelLostAt and
//     failing stalled_tunnel_backpressure.
//   - Subtest 2: if ResumeAndRead does not drain bytes / unblock
//     the producer at load end, StalledTunnelLiveAtEnd is false and
//     stalled_tunnel_backpressure FAILS.
func TestStalledTunnel_MidRunDeathAndNoResumeKilled(t *testing.T) {
	t.Run("midrun_stream_close_sets_lost_at_and_fails", func(t *testing.T) {
		srv, openTCP := startFakeRelayWithTunnel(t, "hub-a")
		targets := []AgentTarget{
			{AgentID: "agent-0", ProjectID: "p1", LaunchID: "l0", Token: "t0", HubURL: srv.URL},
		}
		var (
			openedStream conduit.Stream
			sessionMu    sync.Mutex
			openedSess   conduit.LocalSession
			closeOnce    sync.Once
		)
		res, err := Run(context.Background(), Config{
			Mode:                 ModePhase2,
			Agents:               targets,
			Duration:             600 * time.Millisecond,
			MemorySampleInterval: 100 * time.Millisecond,
			MemorySampler: func(context.Context) (MemorySample, error) {
				// The initial sample runs before StalledTunnel opens; the first
				// periodic sample runs strictly inside the load window after the
				// 500ms backpressure settle completes, so closing the session here
				// deterministically triggers a mid-run tunnel loss without a
				// wall-clock sleep.
				sessionMu.Lock()
				ls := openedSess
				sessionMu.Unlock()
				if ls != nil {
					closeOnce.Do(func() { _ = ls.Close() })
				}
				return MemorySample{Bytes: 1024, Source: "test"}, nil
			},
			EnableBulkTunnelOnAgent0: true,
			StalledTunnel: func(ctx context.Context, agentID string) (StalledTunnelHandle, error) {
				st, ls, oerr := openTCP(ctx, agentID)
				require.NoError(t, oerr)
				openedStream = st
				sessionMu.Lock()
				openedSess = ls
				sessionMu.Unlock()
				return StalledTunnelHandle{
					// Return synthetic positive bytes so ONLY StalledTunnelLostAt
					// can catch the mid-run death.
					ResumeAndRead: func(context.Context) (int64, error) { return 320 * 1024, nil },
					Close:         func() { _ = openedStream.Close() },
				}, nil
			},
		})
		require.NoError(t, err)
		assert.False(t, res.StalledTunnelLostAt.IsZero(), "mid-run stream close must record StalledTunnelLostAt")
		rep := BuildReport(res, EvalOptions{})
		bar := findBar(t, rep.Bars, BarStalledTunnel)
		assert.True(t, bar.Evaluated)
		assert.False(t, bar.Pass, "mid-run stalled tunnel death must FAIL:\n%s", FormatTable(rep))
	})

	t.Run("no_resume_at_load_end_sets_live_false_and_fails", func(t *testing.T) {
		srv, openTCP := startFakeRelayWithTunnel(t, "hub-a")
		targets := []AgentTarget{
			{AgentID: "agent-0", ProjectID: "p1", LaunchID: "l0", Token: "t0", HubURL: srv.URL},
		}
		res, err := Run(context.Background(), Config{
			Mode:                     ModePhase2,
			Agents:                   targets,
			Duration:                 300 * time.Millisecond,
			EnableBulkTunnelOnAgent0: true,
			StalledTunnel: func(ctx context.Context, agentID string) (StalledTunnelHandle, error) {
				st, _, oerr := openTCP(ctx, agentID)
				require.NoError(t, oerr)
				return StalledTunnelHandle{
					// Do not read any bytes from st: producer stays blocked and
					// readBytes == 0, so LiveAtEnd MUST be false.
					ResumeAndRead: func(context.Context) (int64, error) { return 0, nil },
					Close:         func() { _ = st.Close() },
				}, nil
			},
		})
		require.NoError(t, err)
		assert.True(t, res.StalledTunnelLivenessChecked)
		assert.False(t, res.StalledTunnelLiveAtEnd, "stalled tunnel that does not resume must have LiveAtEnd=false")
		rep := BuildReport(res, EvalOptions{})
		bar := findBar(t, rep.Bars, BarStalledTunnel)
		assert.True(t, bar.Evaluated)
		assert.False(t, bar.Pass, "stalled tunnel failing load-end resume must FAIL:\n%s", FormatTable(rep))
	})
}

// TestDriver_RelayClassificationInversionKillsEqualityMutant runs c19driver.Run
// in deliver mode with all connected agents on the same relay as the broker
// ("hub-a"), dispatches real /v1/control/deliver-message RPCs over each agent's
// Conduit session so OnDeliverTiming runs live, and verifies DeliveriesRemote==0
// and DeliveriesLocal>0 (killing any agentRelay != brokerRelay -> == mutant).
func TestDriver_RelayClassificationInversionKillsEqualityMutant(t *testing.T) {
	var (
		mu       sync.Mutex
		sessions = map[string]conduit.LocalSession{}
		notifyCh = make(chan struct{})
	)
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/conduit" {
			http.NotFound(w, r)
			return
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		tr := ws.New(conn, ws.Options{})
		var principal string
		admitter := fakeRelayAdmitterFunc(func(_ context.Context, h *conduitv1.Hello) (*conduitv1.Welcome, error) {
			principal = h.GetPrincipalId()
			return &conduitv1.Welcome{SessionId: "sess-" + principal, RelayInstanceId: "hub-a"}, nil
		})
		s, err := conduit.Accept(r.Context(), tr, conduit.Config{Clock: clock.Real()}, admitter)
		if err != nil {
			_ = conn.Close()
			return
		}
		ls := s.(conduit.LocalSession)
		mu.Lock()
		sessions[principal] = ls
		close(notifyCh)
		notifyCh = make(chan struct{})
		mu.Unlock()
		<-ls.Done()
	}))
	t.Cleanup(srv.Close)

	var delSeq atomic.Int64
	res, err := Run(context.Background(), Config{
		Mode:                   ModeDeliver,
		Duration:               800 * time.Millisecond,
		DeliverInterval:        250 * time.Millisecond,
		LargeBodyCount:         0,
		ExtraSubmits:           0,
		ExtraSubmitDelay:       0,
		BaselineControlSamples: 2,
		ControlProbeRate:       2.0,
		Agents: []AgentTarget{
			{AgentID: "a0", ProjectID: "p1", LaunchID: "l0", Token: "t0", HubURL: srv.URL},
			{AgentID: "a1", ProjectID: "p1", LaunchID: "l1", Token: "t1", HubURL: srv.URL},
		},
		ControlProbe: func(_ context.Context, _ string) error { return nil },
		Deliver: func(ctx context.Context, agentID, body string) (int, string, error) {
			waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			var ls conduit.LocalSession
			for {
				mu.Lock()
				ls = sessions[agentID]
				ch := notifyCh
				mu.Unlock()
				if ls != nil {
					break
				}
				select {
				case <-ch:
				case <-waitCtx.Done():
					return 503, "", errors.New("agent not connected")
				}
			}
			seqStr := time.Now().Format("150405")
			idNum := delSeq.Add(1)
			delUUID := "00000000-0000-4000-8000-" + seqStr + string(rune('0'+(idNum/100000)%10)) + string(rune('0'+(idNum/10000)%10)) + string(rune('0'+(idNum/1000)%10)) + string(rune('0'+(idNum/100)%10)) + string(rune('0'+(idNum/10)%10)) + string(rune('0'+idNum%10))
			payload, _ := json.Marshal(map[string]any{
				"v":                 1,
				"delivery_id":       delUUID,
				"broker_id":         "broker-1",
				"message_ids":       []string{"msg-1"},
				"op":                "paste",
				"text":              body,
				"deadline_ms":       5000,
				"not_after_unix_ms": time.Now().Add(92 * time.Second).UnixMilli(),
				"submit_keys":       []string{"Enter"},
			})
			resp, cerr := ls.Call(ctx, &conduitv1.RpcRequest{
				Method:  http.MethodPost,
				Path:    "/v1/control/deliver-message",
				Headers: map[string]string{"Content-Type": "application/json"},
				Body:    payload,
			})
			if cerr != nil {
				return 502, "", cerr
			}
			return int(resp.GetStatus()), "delivered", nil
		},
		BrokerSessionStats: func() (string, []string, int64) {
			return "hub-a", []string{"hub-a"}, 0
		},
	})
	require.NoError(t, err)
	assert.Equal(t, int64(0), res.DeliveriesRemote, "all agents share broker relay hub-a so remote deliveries must be 0")
	assert.Greater(t, res.DeliveriesLocal, int64(0), "all agents share broker relay hub-a so local deliveries must be > 0")

	// Also verify BuildReport rejects an all-local run as non-waivable INCOMPLETE.
	allLocal, opts := healthyDeliverResult()
	allLocal.DeliveriesRemote = 0
	allLocal.DeliveriesLocal = 1125
	allLocal.LargeDeliveriesRemote = 0
	allLocal.LargeDeliveriesLocal = 10
	rep := BuildReport(allLocal, opts)
	assert.Equal(t, VerdictIncomplete, rep.Verdict, FormatTable(rep))
	pasteBar := findBar(t, rep.Bars, BarDeliverPasteP99)
	assert.False(t, pasteBar.Evaluated)
	assert.Contains(t, pasteBar.Observed, "relay_hop_floor_not_met")
	deliverCallBar := findBar(t, rep.Bars, BarDeliverCallP99Added)
	assert.False(t, deliverCallBar.Evaluated)
	assert.Contains(t, deliverCallBar.Observed, "relay_hop_floor_not_met")
}

type fakeRelayAdmitterFunc func(context.Context, *conduitv1.Hello) (*conduitv1.Welcome, error)

func (f fakeRelayAdmitterFunc) Admit(ctx context.Context, h *conduitv1.Hello) (*conduitv1.Welcome, error) {
	return f(ctx, h)
}

func (f fakeRelayAdmitterFunc) Refresh(context.Context, *conduitv1.AuthRefresh) error {
	return nil
}
