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

package runtimebroker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent"
	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/harness"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
)

type recordedBrokerDelivery struct {
	text      string
	suffix    string
	interrupt bool
}

type wakeResumeFakeManager struct {
	agent.Manager
	mu          sync.Mutex
	startOpts   []api.StartOptions
	startErr    error
	msgErr      error
	deliveries  []recordedBrokerDelivery
	flushes     []string
	flushCh     chan string
	msgBuf      *agent.MessageBuffer
	deferWake   string
	deferSingle string
	readySpec   api.ReadySpec
	onRun       func()
}

func newWakeResumeFakeManager(t *testing.T) *wakeResumeFakeManager {
	t.Helper()
	m := &wakeResumeFakeManager{
		flushCh:     make(chan string, 8),
		deferWake:   harness.WakeResumeInstruction(nil),
		deferSingle: harness.DefaultResumePrompt,
	}
	m.msgBuf = agent.NewMessageBuffer(25*time.Millisecond, func(_, _, msg string, _ bool) error {
		m.mu.Lock()
		m.flushes = append(m.flushes, msg)
		m.mu.Unlock()
		m.flushCh <- msg
		return nil
	})
	t.Cleanup(func() { m.msgBuf.Close() })
	return m
}

func (m *wakeResumeFakeManager) Provision(context.Context, api.StartOptions) (*api.ScionConfig, error) {
	return nil, nil
}

func (m *wakeResumeFakeManager) Start(_ context.Context, opts api.StartOptions) (*api.AgentInfo, error) {
	m.mu.Lock()
	m.startOpts = append(m.startOpts, opts)
	startErr := m.startErr
	wake := m.deferWake
	single := m.deferSingle
	readySpec := m.readySpec
	onRun := m.onRun
	m.mu.Unlock()

	if opts.WakeForMessage && opts.OnDeferredResumePrepare != nil {
		opts.OnDeferredResumePrepare(wake, single, readySpec)
	}
	if onRun != nil {
		onRun()
	}
	if startErr != nil {
		if opts.WakeForMessage && opts.OnDeferredResumeCancel != nil {
			opts.OnDeferredResumeCancel()
		}
		return nil, startErr
	}
	if opts.WakeForMessage && opts.OnDeferredResume != nil {
		opts.OnDeferredResume(wake, single)
	}
	return &api.AgentInfo{
		ID:          opts.Name,
		Name:        opts.Name,
		ContainerID: "ctr-" + opts.Name,
		Phase:       "running",
	}, nil
}

func (m *wakeResumeFakeManager) Stop(context.Context, string, string, string, string) error {
	return nil
}
func (m *wakeResumeFakeManager) StopTarget(context.Context, runtime.RunRef) error { return nil }
func (m *wakeResumeFakeManager) Delete(context.Context, string, bool, string, string, bool) (bool, error) {
	return false, nil
}
func (m *wakeResumeFakeManager) DeleteTarget(context.Context, string, string, runtime.RunRef, bool, string, bool) (bool, error) {
	return false, nil
}
func (m *wakeResumeFakeManager) List(context.Context, map[string]string) ([]api.AgentInfo, error) {
	return []api.AgentInfo{{
		ID:          "agent-1",
		Name:        "agent-1",
		ContainerID: "ctr-agent-1",
		Phase:       "running",
		Labels: map[string]string{
			"scion.agent":      "true",
			"scion.name":       "agent-1",
			"scion.project_id": "proj-1",
		},
	}}, nil
}

func (m *wakeResumeFakeManager) Message(ctx context.Context, agentID, projectID, message string, interrupt bool) error {
	m.mu.Lock()
	msgErr := m.msgErr
	m.mu.Unlock()
	if msgErr != nil {
		return msgErr
	}
	suffix := agent.ResumeSuffixFromContext(ctx)
	m.mu.Lock()
	m.deliveries = append(m.deliveries, recordedBrokerDelivery{
		text:      message,
		suffix:    suffix,
		interrupt: interrupt,
	})
	m.mu.Unlock()
	combined := message
	if suffix != "" {
		combined += "\n\n" + suffix
	}
	m.msgBuf.Send(agentID, projectID, combined)
	return nil
}

func (m *wakeResumeFakeManager) CleanupLaunch(context.Context, []agent.ResourceHandle) error {
	return nil
}
func (m *wakeResumeFakeManager) Close() {}

func newWakeResumeTestBroker(t *testing.T, mgr agent.Manager) *Server {
	t.Helper()
	srv := newTestServerWithManager(t, mgr)
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
	return srv
}

func doBrokerJSON(t *testing.T, srv *Server, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatalf("encode body: %v", err)
		}
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	return w
}

// TestBrokerWakeForMessage_DeliversMessageAndResumeAsOneInput (T4) verifies
// end-to-end on the broker side that:
//   - Starting with wakeForMessage:true followed by POST /message delivers the
//     waking message and wake resume instruction together in ONE paste, with
//     the message before the instruction.
//   - Starting without wakeForMessage leaves manual resume unchanged (no suffix).
func TestBrokerWakeForMessage_DeliversMessageAndResumeAsOneInput(t *testing.T) {
	mgr := newWakeResumeFakeManager(t)
	srv := newWakeResumeTestBroker(t, mgr)

	// 1. Wake start with wakeForMessage=true.
	w := doBrokerJSON(t, srv, http.MethodPost, "/api/v1/agents/agent-1/start?projectId=proj-1", map[string]any{
		"resume":         true,
		"wakeForMessage": true,
	})
	if w.Code != http.StatusOK && w.Code != http.StatusAccepted {
		t.Fatalf("start status = %d, body = %s", w.Code, w.Body.String())
	}

	// 2. Deliver the waking message.
	const wakingMsg = "Please check the failing build."
	w = doBrokerJSON(t, srv, http.MethodPost, "/api/v1/agents/agent-1/message?projectId=proj-1", map[string]any{
		"message": wakingMsg,
	})
	if w.Code != http.StatusOK {
		t.Fatalf("message status = %d, body = %s", w.Code, w.Body.String())
	}

	select {
	case flushed := <-mgr.flushCh:
		// Primary: delivered together as one input.
		if !strings.Contains(flushed, wakingMsg) || !strings.Contains(flushed, mgr.deferWake) {
			t.Fatalf("flush missing message or wake instruction: %q", flushed)
		}
		// Secondary: message before instruction.
		if strings.Index(flushed, wakingMsg) >= strings.Index(flushed, mgr.deferWake) {
			t.Fatalf("expected message before wake instruction in %q", flushed)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for wake flush")
	}

	// Verify only one flush was emitted.
	time.Sleep(60 * time.Millisecond)
	mgr.mu.Lock()
	flushCount := len(mgr.flushes)
	mgr.mu.Unlock()
	if flushCount != 1 {
		t.Fatalf("expected exactly 1 flush on wake, got %d", flushCount)
	}

	// 3. Repeat with wakeForMessage absent (manual resume): message carries no suffix.
	w = doBrokerJSON(t, srv, http.MethodPost, "/api/v1/agents/agent-1/start?projectId=proj-1", map[string]any{
		"resume": true,
	})
	if w.Code != http.StatusOK && w.Code != http.StatusAccepted {
		t.Fatalf("manual start status = %d, body = %s", w.Code, w.Body.String())
	}
	w = doBrokerJSON(t, srv, http.MethodPost, "/api/v1/agents/agent-1/message?projectId=proj-1", map[string]any{
		"message": "ordinary follow-up",
	})
	if w.Code != http.StatusOK {
		t.Fatalf("follow-up message status = %d, body = %s", w.Code, w.Body.String())
	}

	select {
	case flushed := <-mgr.flushCh:
		if flushed != "ordinary follow-up" {
			t.Errorf("manual resume follow-up = %q, want %q (no suffix)", flushed, "ordinary follow-up")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for manual resume follow-up flush")
	}
}

// TestPendingResume_TTLExpiryDeliversStandalone (T5) verifies that when no
// waking message arrives before TTL expiry, the standalone resume instruction
// is delivered once, and a message arriving after expiry carries no suffix.
func TestPendingResume_TTLExpiryDeliversStandalone(t *testing.T) {
	mgr := newWakeResumeFakeManager(t)
	srv := newWakeResumeTestBroker(t, mgr)
	srv.pendingResumeTTL = 40 * time.Millisecond

	w := doBrokerJSON(t, srv, http.MethodPost, "/api/v1/agents/agent-1/start?projectId=proj-1", map[string]any{
		"resume":         true,
		"wakeForMessage": true,
	})
	if w.Code != http.StatusOK && w.Code != http.StatusAccepted {
		t.Fatalf("start status = %d, body = %s", w.Code, w.Body.String())
	}

	select {
	case flushed := <-mgr.flushCh:
		if flushed != mgr.deferSingle {
			t.Fatalf("TTL fallback delivered %q, want standalone %q", flushed, mgr.deferSingle)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for TTL fallback delivery")
	}

	// A later message must carry no suffix.
	w = doBrokerJSON(t, srv, http.MethodPost, "/api/v1/agents/agent-1/message?projectId=proj-1", map[string]any{
		"message": "late message",
	})
	if w.Code != http.StatusOK {
		t.Fatalf("late message status = %d, body = %s", w.Code, w.Body.String())
	}
	select {
	case flushed := <-mgr.flushCh:
		if flushed != "late message" {
			t.Errorf("late message = %q, want %q (no suffix after expiry)", flushed, "late message")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for late message flush")
	}
}

// TestPendingResume_TakeRacingExpiryDeliversOnce (T6) verifies under -race
// that concurrent take and TTL expiry deliver the instruction exactly once.
func TestPendingResume_TakeRacingExpiryDeliversOnce(t *testing.T) {
	reg := newPendingResumeRegistry()
	defer reg.close()

	for i := 0; i < 100; i++ {
		var delivered atomic.Int32
		key := pendingResumeKey("agent-race", "proj-1")
		reg.put(key, pendingResume{
			agentID:    "agent-race",
			projectID:  "proj-1",
			wake:       "wake-text",
			standalone: "standalone-text",
			runID:      "run-1",
		}, 2*time.Millisecond, func(pendingResume) {
			delivered.Add(1)
		})

		time.Sleep(time.Duration(i%4) * time.Millisecond)
		if _, ok := reg.take(key); ok {
			delivered.Add(1)
		}
		time.Sleep(10 * time.Millisecond)

		if got := delivered.Load(); got != 1 {
			t.Fatalf("iteration %d: delivered %d times, want exactly 1", i, got)
		}
	}
}

// TestPendingResume_DropOnLifecycleTransitions (T7) verifies that a non-wake
// start, failed start, stop, or delete drops any pending entry so its TTL
// timer never fires.
func TestPendingResume_DropOnLifecycleTransitions(t *testing.T) {
	cases := []struct {
		name   string
		action func(t *testing.T, srv *Server, mgr *wakeResumeFakeManager)
	}{
		{
			name: "non-wake start drops pending entry",
			action: func(t *testing.T, srv *Server, _ *wakeResumeFakeManager) {
				w := doBrokerJSON(t, srv, http.MethodPost, "/api/v1/agents/agent-1/start?projectId=proj-1", map[string]any{
					"resume": true,
				})
				if w.Code != http.StatusOK && w.Code != http.StatusAccepted {
					t.Fatalf("non-wake start status = %d", w.Code)
				}
			},
		},
		{
			name: "stop drops pending entry",
			action: func(t *testing.T, srv *Server, _ *wakeResumeFakeManager) {
				w := doBrokerJSON(t, srv, http.MethodPost, "/api/v1/agents/agent-1/stop?projectId=proj-1", nil)
				if w.Code != http.StatusOK && w.Code != http.StatusAccepted {
					t.Fatalf("stop status = %d, body = %s", w.Code, w.Body.String())
				}
			},
		},
		{
			name: "delete drops pending entry",
			action: func(t *testing.T, srv *Server, _ *wakeResumeFakeManager) {
				w := doBrokerJSON(t, srv, http.MethodDelete, "/api/v1/agents/agent-1?projectId=proj-1", nil)
				if w.Code != http.StatusOK && w.Code != http.StatusNoContent {
					t.Fatalf("delete status = %d, body = %s", w.Code, w.Body.String())
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mgr := newWakeResumeFakeManager(t)
			srv := newWakeResumeTestBroker(t, mgr)
			// Use a generous TTL so the timer cannot race the lifecycle
			// request even under cold -race instrumentation; we verify the
			// registry entry is dropped synchronously by the handler.
			srv.pendingResumeTTL = 5 * time.Second
			key := pendingResumeKey("agent-1", "proj-1")

			w := doBrokerJSON(t, srv, http.MethodPost, "/api/v1/agents/agent-1/start?projectId=proj-1", map[string]any{
				"resume":         true,
				"wakeForMessage": true,
			})
			if w.Code != http.StatusOK && w.Code != http.StatusAccepted {
				t.Fatalf("wake start status = %d", w.Code)
			}
			if !srv.pendingResume.has(key) {
				t.Fatal("expected pending resume entry after wake start")
			}

			tc.action(t, srv, mgr)

			if srv.pendingResume.has(key) {
				t.Fatal("expected pending resume entry to be dropped after lifecycle transition")
			}
			select {
			case unexpected := <-mgr.flushCh:
				t.Fatalf("expected dropped pending resume not to fire, got %q", unexpected)
			default:
			}
		})
	}

	t.Run("failed wake start drops pending entry", func(t *testing.T) {
		mgr := newWakeResumeFakeManager(t)
		mgr.startErr = errors.New("container launch failed")
		srv := newWakeResumeTestBroker(t, mgr)
		srv.pendingResumeTTL = 5 * time.Second
		key := pendingResumeKey("agent-1", "proj-1")

		w := doBrokerJSON(t, srv, http.MethodPost, "/api/v1/agents/agent-1/start?projectId=proj-1", map[string]any{
			"resume":         true,
			"wakeForMessage": true,
		})
		if w.Code == http.StatusOK {
			t.Fatalf("expected start failure, got 200")
		}
		if srv.pendingResume.has(key) {
			t.Fatal("expected failed start to drop pending resume entry")
		}
		select {
		case unexpected := <-mgr.flushCh:
			t.Fatalf("expected failed start to drop pending resume, got %q", unexpected)
		default:
		}
	})
}

type fakePendingResumeTimer struct {
	clock    *fakePendingResumeClock
	deadline time.Duration
	fn       func()
	stopped  bool
	fired    bool
}

func (t *fakePendingResumeTimer) Stop() bool {
	t.clock.mu.Lock()
	defer t.clock.mu.Unlock()
	wasActive := !t.stopped && !t.fired
	t.stopped = true
	return wasActive
}

type fakePendingResumeClock struct {
	mu        sync.Mutex
	now       time.Duration
	timers    []*fakePendingResumeTimer
	scheduled []time.Duration
}

func (c *fakePendingResumeClock) afterFunc(d time.Duration, f func()) pendingResumeTimer {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.scheduled = append(c.scheduled, d)
	tm := &fakePendingResumeTimer{
		clock:    c,
		deadline: c.now + d,
		fn:       f,
	}
	c.timers = append(c.timers, tm)
	return tm
}

func (c *fakePendingResumeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now += d
	var ready []func()
	for _, tm := range c.timers {
		if !tm.stopped && !tm.fired && tm.deadline <= c.now {
			tm.fired = true
			ready = append(ready, tm.fn)
		}
	}
	c.mu.Unlock()
	for _, fn := range ready {
		fn()
	}
}

func (c *fakePendingResumeClock) scheduledDurations() []time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]time.Duration, len(c.scheduled))
	copy(out, c.scheduled)
	return out
}

func TestPendingResumeTTLForReadySpec(t *testing.T) {
	cases := []struct {
		name string
		spec api.ReadySpec
		want time.Duration
	}{
		{
			name: "hook default 90s timeout gets 150s",
			spec: api.ReadySpec{Strategy: state.ReadyStrategyHook, Settle: 1500 * time.Millisecond, Timeout: 90 * time.Second},
			want: 150 * time.Second,
		},
		{
			name: "hook short 20s timeout floors at 90s",
			spec: api.ReadySpec{Strategy: state.ReadyStrategyHook, Settle: 1500 * time.Millisecond, Timeout: 20 * time.Second},
			want: 90 * time.Second,
		},
		{
			name: "hook long 10m timeout gets 11m",
			spec: api.ReadySpec{Strategy: state.ReadyStrategyHook, Settle: 0, Timeout: 10 * time.Minute},
			want: 11 * time.Minute,
		},
		{
			name: "delay 8s settle (antigravity) floors at 90s",
			spec: api.ReadySpec{Strategy: state.ReadyStrategyDelay, Settle: 8 * time.Second},
			want: 90 * time.Second,
		},
		{
			name: "delay 45s settle gets 105s",
			spec: api.ReadySpec{Strategy: state.ReadyStrategyDelay, Settle: 45 * time.Second},
			want: 105 * time.Second,
		},
		{
			name: "idle strategy floors at 90s",
			spec: api.ReadySpec{Strategy: state.ReadyStrategyIdle},
			want: 90 * time.Second,
		},
		{
			name: "zero ReadySpec floors at 90s",
			spec: api.ReadySpec{},
			want: 90 * time.Second,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := pendingResumeTTLForReadySpec(tc.spec); got != tc.want {
				t.Errorf("pendingResumeTTLForReadySpec(%+v) = %v, want %v", tc.spec, got, tc.want)
			}
		})
	}
}

func TestPendingResumeTTLForWake(t *testing.T) {
	cases := []struct {
		name         string
		spec         api.ReadySpec
		readyHoldTTL time.Duration
		want         time.Duration
	}{
		{
			name:         "unset readyHoldTTL falls back to ReadySpec (antigravity)",
			spec:         api.ReadySpec{Strategy: state.ReadyStrategyDelay, Settle: 8 * time.Second},
			readyHoldTTL: 0,
			want:         90 * time.Second,
		},
		{
			name:         "antigravity delay/8s with 5m ready-hold gets 5m30s",
			spec:         api.ReadySpec{Strategy: state.ReadyStrategyDelay, Settle: 8 * time.Second},
			readyHoldTTL: 5 * time.Minute,
			want:         5*time.Minute + 30*time.Second,
		},
		{
			name:         "gemini-cli hook/90s with 5m ready-hold gets 5m30s",
			spec:         api.ReadySpec{Strategy: state.ReadyStrategyHook, Timeout: 90 * time.Second},
			readyHoldTTL: 5 * time.Minute,
			want:         5*time.Minute + 30*time.Second,
		},
		{
			name:         "custom 8m ready-hold gets 8m30s",
			spec:         api.ReadySpec{Strategy: state.ReadyStrategyDelay, Settle: 8 * time.Second},
			readyHoldTTL: 8 * time.Minute,
			want:         8*time.Minute + 30*time.Second,
		},
		{
			name:         "long ReadySpec (11m) wins over shorter 5m ready-hold",
			spec:         api.ReadySpec{Strategy: state.ReadyStrategyHook, Timeout: 10 * time.Minute},
			readyHoldTTL: 5 * time.Minute,
			want:         11 * time.Minute,
		},
		{
			name:         "negative readyHoldTTL ignored",
			spec:         api.ReadySpec{Strategy: state.ReadyStrategyDelay, Settle: 8 * time.Second},
			readyHoldTTL: -10 * time.Second,
			want:         90 * time.Second,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := pendingResumeTTLForWake(tc.spec, tc.readyHoldTTL); got != tc.want {
				t.Errorf("pendingResumeTTLForWake(%+v, %v) = %v, want %v", tc.spec, tc.readyHoldTTL, got, tc.want)
			}
		})
	}
}

// TestPendingResume_WakeReadyHoldAlignsTTLWithHubHoldWindow (ptone/scion#10921)
// verifies that when Hub supplies wakeReadyHoldSeconds on a WakeForMessage=true
// start, Broker extends the pendingResume TTL to cover Hub's message_ready_hold
// window plus margin so a slow-readiness redrive at t=120s-290s receives the
// wake suffix in a single flush with zero premature standalone resume prompt,
// while standalone fallback still fires after the aligned TTL if no DM arrives.
func TestPendingResume_WakeReadyHoldAlignsTTLWithHubHoldWindow(t *testing.T) {
	t.Run("antigravity delay/8s redrive at 290s gets single wake flush", func(t *testing.T) {
		mgr := newWakeResumeFakeManager(t)
		srv := newWakeResumeTestBroker(t, mgr)
		clock := &fakePendingResumeClock{}
		srv.pendingResume.afterFunc = clock.afterFunc

		mgr.readySpec = api.ReadySpec{Strategy: state.ReadyStrategyDelay, Settle: 8 * time.Second}
		w := doBrokerJSON(t, srv, http.MethodPost, "/api/v1/agents/agent-1/start?projectId=proj-1", map[string]any{
			"resume":               true,
			"wakeForMessage":       true,
			"wakeReadyHoldSeconds": 300,
		})
		if w.Code != http.StatusOK && w.Code != http.StatusAccepted {
			t.Fatalf("start status = %d, body = %s", w.Code, w.Body.String())
		}
		wantTTL := 300*time.Second + pendingResumeReadyHoldMargin
		if durs := clock.scheduledDurations(); len(durs) != 1 || durs[0] != wantTTL {
			t.Fatalf("scheduled TTLs = %v, want [%v]", durs, wantTTL)
		}

		// Advance past the old 90s floor (t=120s) and up to t=290s inside Hub's
		// 5m hold_kind=ready window: no premature standalone resume prompt may fire.
		clock.Advance(120 * time.Second)
		select {
		case unexpected := <-mgr.flushCh:
			t.Fatalf("premature standalone flush at t=120s: %q", unexpected)
		default:
		}
		clock.Advance(170 * time.Second) // t=290s
		select {
		case unexpected := <-mgr.flushCh:
			t.Fatalf("premature standalone flush at t=290s: %q", unexpected)
		default:
		}

		const heldDM = "waking DM redriven from hold_kind=ready at t=290s"
		w = doBrokerJSON(t, srv, http.MethodPost, "/api/v1/agents/agent-1/message?projectId=proj-1", map[string]any{
			"message": heldDM,
		})
		if w.Code != http.StatusOK {
			t.Fatalf("message status = %d, body = %s", w.Code, w.Body.String())
		}

		select {
		case flushed := <-mgr.flushCh:
			if !strings.Contains(flushed, heldDM) {
				t.Fatalf("flush missing waking DM: %q", flushed)
			}
			if !strings.Contains(flushed, mgr.deferWake) {
				t.Fatalf("flush missing wake resume suffix: %q", flushed)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for coalesced wake DM flush")
		}

		// Advancing past the aligned TTL must not fire a second standalone flush.
		clock.Advance(10 * time.Minute)
		time.Sleep(60 * time.Millisecond)
		mgr.mu.Lock()
		flushCount := len(mgr.flushes)
		mgr.mu.Unlock()
		if flushCount != 1 {
			t.Fatalf("expected exactly 1 combined flush, got %d", flushCount)
		}
	})

	t.Run("standalone fallback fires after aligned TTL if no DM arrives", func(t *testing.T) {
		mgr := newWakeResumeFakeManager(t)
		srv := newWakeResumeTestBroker(t, mgr)
		clock := &fakePendingResumeClock{}
		srv.pendingResume.afterFunc = clock.afterFunc

		mgr.readySpec = api.ReadySpec{Strategy: state.ReadyStrategyDelay, Settle: 8 * time.Second}
		w := doBrokerJSON(t, srv, http.MethodPost, "/api/v1/agents/agent-1/start?projectId=proj-1", map[string]any{
			"resume":               true,
			"wakeForMessage":       true,
			"wakeReadyHoldSeconds": 300,
		})
		if w.Code != http.StatusOK && w.Code != http.StatusAccepted {
			t.Fatalf("start status = %d, body = %s", w.Code, w.Body.String())
		}

		clock.Advance(329 * time.Second)
		select {
		case unexpected := <-mgr.flushCh:
			t.Fatalf("standalone fired early at 329s: %q", unexpected)
		default:
		}

		clock.Advance(1 * time.Second) // t=330s
		select {
		case flushed := <-mgr.flushCh:
			if flushed != mgr.deferSingle {
				t.Fatalf("standalone flush = %q, want %q", flushed, mgr.deferSingle)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for standalone resume flush at 330s")
		}
	})

	t.Run("unset wakeReadyHoldSeconds preserves ReadySpec fallback", func(t *testing.T) {
		mgr := newWakeResumeFakeManager(t)
		srv := newWakeResumeTestBroker(t, mgr)
		clock := &fakePendingResumeClock{}
		srv.pendingResume.afterFunc = clock.afterFunc

		mgr.readySpec = api.ReadySpec{Strategy: state.ReadyStrategyDelay, Settle: 8 * time.Second}
		w := doBrokerJSON(t, srv, http.MethodPost, "/api/v1/agents/agent-1/start?projectId=proj-1", map[string]any{
			"resume":         true,
			"wakeForMessage": true,
		})
		if w.Code != http.StatusOK && w.Code != http.StatusAccepted {
			t.Fatalf("start status = %d, body = %s", w.Code, w.Body.String())
		}
		if durs := clock.scheduledDurations(); len(durs) != 1 || durs[0] != 90*time.Second {
			t.Fatalf("scheduled TTLs = %v, want [90s]", durs)
		}

		clock.Advance(90 * time.Second)
		select {
		case flushed := <-mgr.flushCh:
			if flushed != mgr.deferSingle {
				t.Fatalf("standalone flush = %q, want %q", flushed, mgr.deferSingle)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for standalone resume flush at 90s")
		}
	})
}

// TestPendingResume_SlowRunThenLateMessageGetsWakeSuffix (ptone/scion#10320,
// RC3 repro 5) verifies that a Runtime.Run taking >90s does not expire the
// pending-resume entry because the TTL timer is armed only after Run succeeds
// and uses the ReadySpec-derived TTL.
func TestPendingResume_SlowRunThenLateMessageGetsWakeSuffix(t *testing.T) {
	cases := []struct {
		name            string
		readySpec       api.ReadySpec
		runDuration     time.Duration
		postRunMsgDelay time.Duration
		wantArmedTTL    time.Duration
	}{
		{
			name:            "delay harness (antigravity): 120s Run then message at +80s",
			readySpec:       api.ReadySpec{Strategy: state.ReadyStrategyDelay, Settle: 8 * time.Second},
			runDuration:     120 * time.Second,
			postRunMsgDelay: 80 * time.Second,
			wantArmedTTL:    90 * time.Second,
		},
		{
			name:            "hook harness (90s timeout): 120s Run then message at +140s",
			readySpec:       api.ReadySpec{Strategy: state.ReadyStrategyHook, Settle: 1500 * time.Millisecond, Timeout: 90 * time.Second},
			runDuration:     120 * time.Second,
			postRunMsgDelay: 140 * time.Second,
			wantArmedTTL:    150 * time.Second,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mgr := newWakeResumeFakeManager(t)
			srv := newWakeResumeTestBroker(t, mgr)
			clock := &fakePendingResumeClock{}
			srv.pendingResume.afterFunc = clock.afterFunc
			key := pendingResumeKey("agent-1", "proj-1")

			mgr.readySpec = tc.readySpec
			mgr.onRun = func() {
				// During Run, the entry must exist unarmed with no timer scheduled.
				if !srv.pendingResume.has(key) {
					t.Errorf("expected unarmed pending resume entry during Run")
				}
				if srv.pendingResume.isArmed(key) {
					t.Errorf("expected pending resume entry to be unarmed during Run")
				}
				clock.Advance(tc.runDuration)
				if got := len(clock.scheduledDurations()); got != 0 {
					t.Errorf("timers scheduled during Run = %d, want 0", got)
				}
			}

			w := doBrokerJSON(t, srv, http.MethodPost, "/api/v1/agents/agent-1/start?projectId=proj-1", map[string]any{
				"resume":         true,
				"wakeForMessage": true,
			})
			if w.Code != http.StatusOK && w.Code != http.StatusAccepted {
				t.Fatalf("start status = %d, body = %s", w.Code, w.Body.String())
			}
			if !srv.pendingResume.isArmed(key) {
				t.Fatal("expected pending resume entry to be armed after Run succeeds")
			}
			durs := clock.scheduledDurations()
			if len(durs) != 1 || durs[0] != tc.wantArmedTTL {
				t.Fatalf("scheduled TTLs = %v, want [%v]", durs, tc.wantArmedTTL)
			}

			// Advance past 90s (for hook) or close to TTL without hitting expiry.
			clock.Advance(tc.postRunMsgDelay)
			select {
			case unexpected := <-mgr.flushCh:
				t.Fatalf("standalone resume fired prematurely before TTL: %q", unexpected)
			default:
			}

			const lateMsg = "waking message after slow resume"
			w = doBrokerJSON(t, srv, http.MethodPost, "/api/v1/agents/agent-1/message?projectId=proj-1", map[string]any{
				"message": lateMsg,
			})
			if w.Code != http.StatusOK {
				t.Fatalf("message status = %d, body = %s", w.Code, w.Body.String())
			}

			select {
			case flushed := <-mgr.flushCh:
				if !strings.Contains(flushed, lateMsg) || !strings.Contains(flushed, mgr.deferWake) {
					t.Fatalf("flush missing late message or wake suffix: %q", flushed)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for late message flush")
			}

			// Advancing well past the TTL after claim must not fire standalone resume.
			clock.Advance(10 * time.Minute)
			time.Sleep(60 * time.Millisecond)
			mgr.mu.Lock()
			flushCount := len(mgr.flushes)
			mgr.mu.Unlock()
			if flushCount != 1 {
				t.Fatalf("expected exactly 1 flush, got %d", flushCount)
			}
		})
	}
}

// TestPendingResume_SlowRunNoMessageFiresStandaloneAfterArmTTL verifies that
// when no waking message arrives after a slow (>90s) Run, the standalone resume
// fires once the derived TTL elapses from arm time (not from start time).
func TestPendingResume_SlowRunNoMessageFiresStandaloneAfterArmTTL(t *testing.T) {
	mgr := newWakeResumeFakeManager(t)
	srv := newWakeResumeTestBroker(t, mgr)
	clock := &fakePendingResumeClock{}
	srv.pendingResume.afterFunc = clock.afterFunc

	mgr.readySpec = api.ReadySpec{Strategy: state.ReadyStrategyHook, Settle: 1500 * time.Millisecond, Timeout: 90 * time.Second}
	mgr.onRun = func() {
		clock.Advance(120 * time.Second)
	}

	w := doBrokerJSON(t, srv, http.MethodPost, "/api/v1/agents/agent-1/start?projectId=proj-1", map[string]any{
		"resume":         true,
		"wakeForMessage": true,
	})
	if w.Code != http.StatusOK && w.Code != http.StatusAccepted {
		t.Fatalf("start status = %d, body = %s", w.Code, w.Body.String())
	}

	// 149s after arm time: still inside 150s TTL, no standalone yet.
	clock.Advance(149 * time.Second)
	select {
	case unexpected := <-mgr.flushCh:
		t.Fatalf("standalone fired early at 149s: %q", unexpected)
	default:
	}

	// Reaching 150s after arm time fires standalone resume once.
	clock.Advance(1 * time.Second)
	select {
	case flushed := <-mgr.flushCh:
		if flushed != mgr.deferSingle {
			t.Fatalf("standalone flush = %q, want %q", flushed, mgr.deferSingle)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for standalone resume flush")
	}
}

// TestPendingResume_MessageDuringRunClaimsUnarmedEntry verifies that a message
// arriving while Runtime.Run is still in flight can claim the unarmed entry,
// receives the wake suffix, and prevents arm() from scheduling a duplicate
// standalone timer when Run finishes.
func TestPendingResume_MessageDuringRunClaimsUnarmedEntry(t *testing.T) {
	mgr := newWakeResumeFakeManager(t)
	srv := newWakeResumeTestBroker(t, mgr)
	clock := &fakePendingResumeClock{}
	srv.pendingResume.afterFunc = clock.afterFunc

	inRun := make(chan struct{})
	finishRun := make(chan struct{})
	mgr.readySpec = api.ReadySpec{Strategy: state.ReadyStrategyDelay, Settle: 8 * time.Second}
	mgr.onRun = func() {
		close(inRun)
		<-finishRun
	}

	startDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		startDone <- doBrokerJSON(t, srv, http.MethodPost, "/api/v1/agents/agent-1/start?projectId=proj-1", map[string]any{
			"resume":         true,
			"wakeForMessage": true,
		})
	}()

	<-inRun

	const earlyMsg = "message arrived while Run was still in flight"
	w := doBrokerJSON(t, srv, http.MethodPost, "/api/v1/agents/agent-1/message?projectId=proj-1", map[string]any{
		"message": earlyMsg,
	})
	if w.Code != http.StatusOK {
		t.Fatalf("message status = %d, body = %s", w.Code, w.Body.String())
	}

	close(finishRun)
	startW := <-startDone
	if startW.Code != http.StatusOK && startW.Code != http.StatusAccepted {
		t.Fatalf("start status = %d, body = %s", startW.Code, startW.Body.String())
	}

	select {
	case flushed := <-mgr.flushCh:
		if !strings.Contains(flushed, earlyMsg) || !strings.Contains(flushed, mgr.deferWake) {
			t.Fatalf("flush missing early message or wake suffix: %q", flushed)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for early message flush")
	}

	// Entry was already claimed while unarmed, so Run completing must not arm a timer.
	if got := len(clock.scheduledDurations()); got != 0 {
		t.Fatalf("expected 0 timers armed after unarmed claim, got %d (%v)", got, clock.scheduledDurations())
	}
	clock.Advance(10 * time.Minute)
	time.Sleep(60 * time.Millisecond)
	mgr.mu.Lock()
	flushCount := len(mgr.flushes)
	mgr.mu.Unlock()
	if flushCount != 1 {
		t.Fatalf("expected exactly 1 flush, got %d", flushCount)
	}
}

// TestPendingResume_SlowRunErrorCancelsNoStandalone verifies that when
// Runtime.Run fails after >90s, the unarmed entry is cancelled and no
// standalone resume ever fires.
func TestPendingResume_SlowRunErrorCancelsNoStandalone(t *testing.T) {
	mgr := newWakeResumeFakeManager(t)
	srv := newWakeResumeTestBroker(t, mgr)
	clock := &fakePendingResumeClock{}
	srv.pendingResume.afterFunc = clock.afterFunc
	key := pendingResumeKey("agent-1", "proj-1")

	mgr.readySpec = api.ReadySpec{Strategy: state.ReadyStrategyDelay, Settle: 8 * time.Second}
	mgr.startErr = errors.New("container launch timed out")
	mgr.onRun = func() {
		clock.Advance(120 * time.Second)
	}

	w := doBrokerJSON(t, srv, http.MethodPost, "/api/v1/agents/agent-1/start?projectId=proj-1", map[string]any{
		"resume":         true,
		"wakeForMessage": true,
	})
	if w.Code == http.StatusOK || w.Code == http.StatusAccepted {
		t.Fatalf("expected start error, got %d", w.Code)
	}
	if srv.pendingResume.has(key) {
		t.Fatal("expected pending resume entry to be cancelled on Run error")
	}
	if got := len(clock.scheduledDurations()); got != 0 {
		t.Fatalf("expected 0 timers scheduled on Run error, got %d", got)
	}

	clock.Advance(10 * time.Minute)
	time.Sleep(60 * time.Millisecond)
	select {
	case unexpected := <-mgr.flushCh:
		t.Fatalf("expected no standalone resume after Run error, got %q", unexpected)
	default:
	}
}

// TestPendingResume_FailedMessageDuringRunRestoresEntry verifies that when a
// message arrives while Runtime.Run is in flight and mgr.Message fails
// synchronously (e.g. container not yet running / 404), the unarmed entry is
// restored so Run's completion still arms it: a retried message receives the
// wake suffix, and with no retried message the standalone resume fires once at
// the derived TTL.
func TestPendingResume_FailedMessageDuringRunRestoresEntry(t *testing.T) {
	t.Run("retried message after Run carries wake suffix", func(t *testing.T) {
		mgr := newWakeResumeFakeManager(t)
		srv := newWakeResumeTestBroker(t, mgr)
		clock := &fakePendingResumeClock{}
		srv.pendingResume.afterFunc = clock.afterFunc
		key := pendingResumeKey("agent-1", "proj-1")

		inRun := make(chan struct{})
		finishRun := make(chan struct{})
		mgr.readySpec = api.ReadySpec{Strategy: state.ReadyStrategyDelay, Settle: 8 * time.Second}
		mgr.onRun = func() {
			mgr.mu.Lock()
			mgr.msgErr = ErrAgentNotFound
			mgr.mu.Unlock()
			close(inRun)
			<-finishRun
			mgr.mu.Lock()
			mgr.msgErr = nil
			mgr.mu.Unlock()
		}

		startDone := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			startDone <- doBrokerJSON(t, srv, http.MethodPost, "/api/v1/agents/agent-1/start?projectId=proj-1", map[string]any{
				"resume":         true,
				"wakeForMessage": true,
			})
		}()

		<-inRun

		// First attempt during Run fails synchronously with 404.
		w := doBrokerJSON(t, srv, http.MethodPost, "/api/v1/agents/agent-1/message?projectId=proj-1", map[string]any{
			"message": "first attempt while starting",
		})
		if w.Code != http.StatusNotFound {
			t.Fatalf("during-Run failed message status = %d, want 404", w.Code)
		}
		if !srv.pendingResume.has(key) || srv.pendingResume.isArmed(key) {
			t.Fatalf("expected restored unarmed entry during Run; has=%v armed=%v", srv.pendingResume.has(key), srv.pendingResume.isArmed(key))
		}

		close(finishRun)
		startW := <-startDone
		if startW.Code != http.StatusOK && startW.Code != http.StatusAccepted {
			t.Fatalf("start status = %d, body = %s", startW.Code, startW.Body.String())
		}
		if !srv.pendingResume.isArmed(key) {
			t.Fatal("expected restored entry to be armed after Run succeeds")
		}
		if durs := clock.scheduledDurations(); len(durs) != 1 || durs[0] != 90*time.Second {
			t.Fatalf("scheduled TTLs = %v, want [90s]", durs)
		}

		// Retried message after Run succeeds and carries the wake suffix.
		const retryMsg = "retried waking message"
		w = doBrokerJSON(t, srv, http.MethodPost, "/api/v1/agents/agent-1/message?projectId=proj-1", map[string]any{
			"message": retryMsg,
		})
		if w.Code != http.StatusOK {
			t.Fatalf("retried message status = %d, body = %s", w.Code, w.Body.String())
		}
		select {
		case flushed := <-mgr.flushCh:
			if !strings.Contains(flushed, retryMsg) || !strings.Contains(flushed, mgr.deferWake) {
				t.Fatalf("retried flush missing message or wake suffix: %q", flushed)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for retried message flush")
		}

		clock.Advance(10 * time.Minute)
		time.Sleep(60 * time.Millisecond)
		mgr.mu.Lock()
		flushCount := len(mgr.flushes)
		mgr.mu.Unlock()
		if flushCount != 1 {
			t.Fatalf("expected exactly 1 flush, got %d", flushCount)
		}
	})

	t.Run("no retried message fires standalone once at TTL", func(t *testing.T) {
		mgr := newWakeResumeFakeManager(t)
		srv := newWakeResumeTestBroker(t, mgr)
		clock := &fakePendingResumeClock{}
		srv.pendingResume.afterFunc = clock.afterFunc
		key := pendingResumeKey("agent-1", "proj-1")

		inRun := make(chan struct{})
		finishRun := make(chan struct{})
		mgr.readySpec = api.ReadySpec{Strategy: state.ReadyStrategyHook, Settle: 1500 * time.Millisecond, Timeout: 90 * time.Second}
		mgr.onRun = func() {
			mgr.mu.Lock()
			mgr.msgErr = ErrAgentNotFound
			mgr.mu.Unlock()
			close(inRun)
			<-finishRun
			mgr.mu.Lock()
			mgr.msgErr = nil
			mgr.mu.Unlock()
		}

		startDone := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			startDone <- doBrokerJSON(t, srv, http.MethodPost, "/api/v1/agents/agent-1/start?projectId=proj-1", map[string]any{
				"resume":         true,
				"wakeForMessage": true,
			})
		}()

		<-inRun

		w := doBrokerJSON(t, srv, http.MethodPost, "/api/v1/agents/agent-1/message?projectId=proj-1", map[string]any{
			"message": "failed attempt during Run",
		})
		if w.Code != http.StatusNotFound {
			t.Fatalf("during-Run failed message status = %d, want 404", w.Code)
		}

		close(finishRun)
		startW := <-startDone
		if startW.Code != http.StatusOK && startW.Code != http.StatusAccepted {
			t.Fatalf("start status = %d, body = %s", startW.Code, startW.Body.String())
		}
		if !srv.pendingResume.isArmed(key) {
			t.Fatal("expected entry to be armed after Run succeeds")
		}

		clock.Advance(149 * time.Second)
		select {
		case unexpected := <-mgr.flushCh:
			t.Fatalf("standalone fired early at 149s: %q", unexpected)
		default:
		}

		clock.Advance(1 * time.Second)
		select {
		case flushed := <-mgr.flushCh:
			if flushed != mgr.deferSingle {
				t.Fatalf("standalone flush = %q, want %q", flushed, mgr.deferSingle)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for standalone resume flush")
		}

		clock.Advance(10 * time.Minute)
		time.Sleep(60 * time.Millisecond)
		mgr.mu.Lock()
		flushCount := len(mgr.flushes)
		mgr.mu.Unlock()
		if flushCount != 1 {
			t.Fatalf("expected exactly 1 standalone flush, got %d", flushCount)
		}
	})
}

// TestPendingResume_FailedMessageAfterArmRestoresEntryAndTimer verifies that
// when mgr.Message fails synchronously after the entry is armed, the armed
// entry is restored with its TTL timer re-scheduled.
func TestPendingResume_FailedMessageAfterArmRestoresEntryAndTimer(t *testing.T) {
	t.Run("retried message gets wake suffix", func(t *testing.T) {
		mgr := newWakeResumeFakeManager(t)
		srv := newWakeResumeTestBroker(t, mgr)
		clock := &fakePendingResumeClock{}
		srv.pendingResume.afterFunc = clock.afterFunc
		key := pendingResumeKey("agent-1", "proj-1")

		mgr.readySpec = api.ReadySpec{Strategy: state.ReadyStrategyDelay, Settle: 8 * time.Second}
		w := doBrokerJSON(t, srv, http.MethodPost, "/api/v1/agents/agent-1/start?projectId=proj-1", map[string]any{
			"resume":         true,
			"wakeForMessage": true,
		})
		if w.Code != http.StatusOK && w.Code != http.StatusAccepted {
			t.Fatalf("start status = %d, body = %s", w.Code, w.Body.String())
		}

		mgr.mu.Lock()
		mgr.msgErr = ErrAgentNotFound
		mgr.mu.Unlock()
		w = doBrokerJSON(t, srv, http.MethodPost, "/api/v1/agents/agent-1/message?projectId=proj-1", map[string]any{
			"message": "failed after arm",
		})
		if w.Code != http.StatusNotFound {
			t.Fatalf("failed message status = %d, want 404", w.Code)
		}
		if !srv.pendingResume.isArmed(key) {
			t.Fatal("expected armed entry to be restored after synchronous message failure")
		}
		if durs := clock.scheduledDurations(); len(durs) != 2 || durs[1] != 90*time.Second {
			t.Fatalf("scheduled TTLs = %v, want [90s 90s]", durs)
		}

		mgr.mu.Lock()
		mgr.msgErr = nil
		mgr.mu.Unlock()
		const retryMsg = "retried after armed failure"
		w = doBrokerJSON(t, srv, http.MethodPost, "/api/v1/agents/agent-1/message?projectId=proj-1", map[string]any{
			"message": retryMsg,
		})
		if w.Code != http.StatusOK {
			t.Fatalf("retried message status = %d, body = %s", w.Code, w.Body.String())
		}
		select {
		case flushed := <-mgr.flushCh:
			if !strings.Contains(flushed, retryMsg) || !strings.Contains(flushed, mgr.deferWake) {
				t.Fatalf("retried flush missing message or wake suffix: %q", flushed)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for retried message flush")
		}
	})

	t.Run("no retry fires standalone once at restored TTL", func(t *testing.T) {
		mgr := newWakeResumeFakeManager(t)
		srv := newWakeResumeTestBroker(t, mgr)
		clock := &fakePendingResumeClock{}
		srv.pendingResume.afterFunc = clock.afterFunc

		mgr.readySpec = api.ReadySpec{Strategy: state.ReadyStrategyDelay, Settle: 8 * time.Second}
		w := doBrokerJSON(t, srv, http.MethodPost, "/api/v1/agents/agent-1/start?projectId=proj-1", map[string]any{
			"resume":         true,
			"wakeForMessage": true,
		})
		if w.Code != http.StatusOK && w.Code != http.StatusAccepted {
			t.Fatalf("start status = %d, body = %s", w.Code, w.Body.String())
		}

		mgr.mu.Lock()
		mgr.msgErr = ErrAgentNotFound
		mgr.mu.Unlock()
		w = doBrokerJSON(t, srv, http.MethodPost, "/api/v1/agents/agent-1/message?projectId=proj-1", map[string]any{
			"message": "failed after arm",
		})
		if w.Code != http.StatusNotFound {
			t.Fatalf("failed message status = %d, want 404", w.Code)
		}

		mgr.mu.Lock()
		mgr.msgErr = nil
		mgr.mu.Unlock()

		clock.Advance(89 * time.Second)
		select {
		case unexpected := <-mgr.flushCh:
			t.Fatalf("standalone fired early at 89s: %q", unexpected)
		default:
		}

		clock.Advance(1 * time.Second)
		select {
		case flushed := <-mgr.flushCh:
			if flushed != mgr.deferSingle {
				t.Fatalf("standalone flush = %q, want %q", flushed, mgr.deferSingle)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for standalone resume flush")
		}
	})
}

// TestPendingResume_RestoreRacingArmOrCancel verifies the registry's in-flight
// state transitions when arm() or dropIfRun() executes between take() and
// restore().
func TestPendingResume_RestoreRacingArmOrCancel(t *testing.T) {
	t.Run("arm while in flight restores entry armed with timer", func(t *testing.T) {
		reg := newPendingResumeRegistry()
		defer reg.close()
		clock := &fakePendingResumeClock{}
		reg.afterFunc = clock.afterFunc

		key := pendingResumeKey("agent-1", "proj-1")
		reg.putUnarmed(key, pendingResume{
			agentID:    "agent-1",
			projectID:  "proj-1",
			wake:       "wake",
			standalone: "standalone",
			runID:      "run-1",
			readySpec:  api.ReadySpec{Strategy: state.ReadyStrategyHook, Timeout: 90 * time.Second},
		})

		taken, ok := reg.take(key)
		if !ok || taken.armed {
			t.Fatalf("expected unarmed take, got ok=%v armed=%v", ok, taken.armed)
		}

		var expired atomic.Int32
		onExpire := func(pendingResume) { expired.Add(1) }
		if !reg.arm(key, "run-1", pendingResumeTTLForReadySpec, onExpire) {
			t.Fatal("expected arm while in flight to record armed state")
		}
		if len(clock.scheduledDurations()) != 0 {
			t.Fatalf("expected no timer scheduled while send is still in flight, got %v", clock.scheduledDurations())
		}

		if !reg.restore(key, taken, onExpire) {
			t.Fatal("expected restore to succeed")
		}
		if !reg.isArmed(key) {
			t.Fatal("expected restored entry to be armed")
		}
		if durs := clock.scheduledDurations(); len(durs) != 1 || durs[0] != 150*time.Second {
			t.Fatalf("scheduled TTLs = %v, want [150s]", durs)
		}

		clock.Advance(150 * time.Second)
		if got := expired.Load(); got != 1 {
			t.Fatalf("expired = %d, want 1", got)
		}
	})

	t.Run("dropIfRun while in flight prevents restore", func(t *testing.T) {
		reg := newPendingResumeRegistry()
		defer reg.close()

		key := pendingResumeKey("agent-1", "proj-1")
		reg.putUnarmed(key, pendingResume{
			agentID:    "agent-1",
			projectID:  "proj-1",
			wake:       "wake",
			standalone: "standalone",
			runID:      "run-1",
		})

		taken, ok := reg.take(key)
		if !ok {
			t.Fatal("expected take to succeed")
		}
		reg.dropIfRun(key, "run-1")
		if reg.restore(key, taken, nil) {
			t.Fatal("expected restore to fail after dropIfRun")
		}
		if reg.has(key) {
			t.Fatal("expected no entry in registry after dropIfRun + restore")
		}
	})
}

func TestStartAgent_TaskIsFallbackAndConduitWakeHoldTTL(t *testing.T) {
	mgr := newWakeResumeFakeManager(t)
	srv := newWakeResumeTestBroker(t, mgr)
	clock := &fakePendingResumeClock{}
	srv.pendingResume.afterFunc = clock.afterFunc

	mgr.readySpec = api.ReadySpec{Strategy: state.ReadyStrategyDelay, Settle: 8 * time.Second}
	w := doBrokerJSON(t, srv, http.MethodPost, "/api/v1/agents/agent-1/start?projectId=proj-1", map[string]any{
		"task":                 "original brief",
		"taskIsFallback":       true,
		"wakeForMessage":       true,
		"wakeReadyHoldSeconds": 600,
	})
	if w.Code != http.StatusOK && w.Code != http.StatusAccepted {
		t.Fatalf("start status = %d, body = %s", w.Code, w.Body.String())
	}

	mgr.mu.Lock()
	gotOpts := append([]api.StartOptions(nil), mgr.startOpts...)
	mgr.mu.Unlock()
	if len(gotOpts) != 1 {
		t.Fatalf("startOpts count = %d, want 1", len(gotOpts))
	}
	if !gotOpts[0].TaskIsFallback {
		t.Error("expected StartOptions.TaskIsFallback == true from taskIsFallback wire key")
	}
	if gotOpts[0].Task != "original brief" {
		t.Errorf("StartOptions.Task = %q, want %q", gotOpts[0].Task, "original brief")
	}
	wantTTL := 600*time.Second + pendingResumeReadyHoldMargin
	if durs := clock.scheduledDurations(); len(durs) != 1 || durs[0] != wantTTL {
		t.Fatalf("scheduled TTLs = %v, want [%v] (Conduit 10m + 30s margin)", durs, wantTTL)
	}
}
