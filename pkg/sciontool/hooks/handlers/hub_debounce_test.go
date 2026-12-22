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

package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	state "github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/hooks"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/statusrelay"
)

type fakeDebounceTimer struct {
	mu      sync.Mutex
	armed   bool
	ch      chan time.Time
	armedCh chan time.Duration
	stopCh  chan struct{}
}

func newFakeDebounceTimer() *fakeDebounceTimer {
	return &fakeDebounceTimer{
		ch:      make(chan time.Time, 1),
		armedCh: make(chan time.Duration, 16),
		stopCh:  make(chan struct{}, 16),
	}
}

func (f *fakeDebounceTimer) newTimer(d time.Duration) statusrelay.Timer {
	f.mu.Lock()
	f.armed = true
	f.mu.Unlock()
	select {
	case f.armedCh <- d:
	default:
	}
	return f
}

func (f *fakeDebounceTimer) C() <-chan time.Time { return f.ch }

func (f *fakeDebounceTimer) Reset(d time.Duration) bool {
	f.mu.Lock()
	wasArmed := f.armed
	f.armed = true
	f.mu.Unlock()
	select {
	case f.armedCh <- d:
	default:
	}
	return wasArmed
}

func (f *fakeDebounceTimer) Stop() bool {
	f.mu.Lock()
	wasArmed := f.armed
	f.armed = false
	f.mu.Unlock()
	if wasArmed {
		select {
		case f.stopCh <- struct{}{}:
		default:
		}
	}
	return wasArmed
}

func (f *fakeDebounceTimer) Fire(t *testing.T) {
	t.Helper()
	f.mu.Lock()
	if !f.armed {
		f.mu.Unlock()
		t.Fatal("fakeDebounceTimer.Fire called while timer is not armed")
	}
	f.armed = false
	f.mu.Unlock()
	f.ch <- time.Now()
}

func (f *fakeDebounceTimer) WaitArmed(t *testing.T) time.Duration {
	t.Helper()
	select {
	case d := <-f.armedCh:
		return d
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for debounce timer to arm")
		return 0
	}
}

func (f *fakeDebounceTimer) WaitStopped(t *testing.T) {
	t.Helper()
	select {
	case <-f.stopCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for debounce timer to stop")
	}
}

func (f *fakeDebounceTimer) IsArmed() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.armed
}

func newMockHubRecorder(t *testing.T) (*httptest.Server, chan hub.StatusUpdate) {
	t.Helper()
	received := make(chan hub.StatusUpdate, 32)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var u hub.StatusUpdate
		if err := json.NewDecoder(r.Body).Decode(&u); err != nil {
			t.Errorf("decode status update: %v", err)
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		received <- u
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(server.Close)
	return server, received
}

func setupHubHandlerTestEnv(t *testing.T, serverURL string) string {
	t.Helper()
	tmpHome, err := os.MkdirTemp("", "hd-")
	if err != nil {
		t.Fatalf("mkdirtemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmpHome) })
	t.Setenv("HOME", tmpHome)
	scrubHubEnv(t)
	t.Setenv("SCION_HUB_ENDPOINT", serverURL)
	t.Setenv("SCION_AUTH_TOKEN", "test-token")
	t.Setenv("SCION_AGENT_ID", "test-agent-id")
	return tmpHome
}

// TestHubHandler_SkipRedundantModelStartThinking verifies that EventModelStart
// does not emit a duplicate thinking POST when local activity is already
// thinking (e.g. PostToolUse followed by PreInvocation), while still emitting
// thinking when transitioning from another activity (e.g. working or executing).
func TestHubHandler_SkipRedundantModelStartThinking(t *testing.T) {
	server, received := newMockHubRecorder(t)
	home := setupHubHandlerTestEnv(t, server.URL)

	// 1. Paired StatusHandler + HubHandler (matches cmd/sciontool/commands/hook.go).
	statusHandler := NewStatusHandler()
	hubHandler := NewHubHandler()

	// Transition from working -> EventModelStart: must emit thinking.
	if err := statusHandler.UpdateActivity(state.ActivityWorking, ""); err != nil {
		t.Fatalf("seed working: %v", err)
	}
	evStart := &hooks.Event{Name: hooks.EventModelStart, Dialect: "antigravity"}
	if err := statusHandler.Handle(evStart); err != nil {
		t.Fatalf("statusHandler.Handle: %v", err)
	}
	if err := hubHandler.Handle(evStart); err != nil {
		t.Fatalf("hubHandler.Handle: %v", err)
	}
	select {
	case u := <-received:
		if u.Activity != state.ActivityThinking {
			t.Fatalf("got activity %q, want thinking", u.Activity)
		}
	case <-time.After(time.Second):
		t.Fatal("expected thinking POST when transitioning from working -> model-start")
	}

	// Now local activity is already thinking (as after PostToolUse): a
	// subsequent EventModelStart must skip the redundant POST across all dialects.
	for _, dialect := range []string{"antigravity", "claude", "codex", "gemini"} {
		evDup := &hooks.Event{Name: hooks.EventModelStart, Dialect: dialect}
		if err := statusHandler.Handle(evDup); err != nil {
			t.Fatalf("statusHandler.Handle(%s): %v", dialect, err)
		}
		if err := hubHandler.Handle(evDup); err != nil {
			t.Fatalf("hubHandler.Handle(%s): %v", dialect, err)
		}
	}
	select {
	case u := <-received:
		t.Fatalf("unexpected redundant thinking POST: %+v", u)
	case <-time.After(50 * time.Millisecond):
	}

	// 2. PostToolUse (tool-end) sets thinking -> subsequent PreInvocation
	// (model-start) must also skip the duplicate thinking POST.
	if err := statusHandler.UpdateActivity(state.ActivityExecuting, "read_file"); err != nil {
		t.Fatalf("seed executing: %v", err)
	}
	evToolEnd := &hooks.Event{Name: hooks.EventToolEnd, Dialect: "antigravity"}
	if err := statusHandler.Handle(evToolEnd); err != nil {
		t.Fatalf("statusHandler tool-end: %v", err)
	}
	if err := hubHandler.Handle(evToolEnd); err != nil {
		t.Fatalf("hubHandler tool-end: %v", err)
	}
	select {
	case u := <-received:
		if u.Activity != state.ActivityThinking {
			t.Fatalf("tool-end activity = %q, want thinking", u.Activity)
		}
	case <-time.After(time.Second):
		t.Fatal("expected thinking POST on tool-end")
	}

	evPreInv := &hooks.Event{Name: hooks.EventModelStart, Dialect: "antigravity"}
	if err := statusHandler.Handle(evPreInv); err != nil {
		t.Fatalf("statusHandler PreInvocation: %v", err)
	}
	if err := hubHandler.Handle(evPreInv); err != nil {
		t.Fatalf("hubHandler PreInvocation: %v", err)
	}
	select {
	case u := <-received:
		t.Fatalf("PreInvocation after PostToolUse emitted redundant thinking POST: %+v", u)
	case <-time.After(50 * time.Millisecond):
	}

	// Sanity check agent-info.json remained thinking in home.
	info := readAgentInfo(t, filepath.Join(home, "agent-info.json"))
	if info.Activity != string(state.ActivityThinking) {
		t.Fatalf("local agent-info activity = %q, want thinking", info.Activity)
	}
}

// TestHubHandler_DebounceRelayAndImmediateLocalAgentInfo verifies:
//   - rapid thinking -> executing (<debounce) -> thinking tool bursts are
//     coalesced with return-to-current cancellation (no executing POST emitted),
//   - local agent-info.json writes from StatusHandler remain immediate (0 ms)
//     and uncollapsed so liveness.go sees ActivityExecuting right away,
//   - urgent/sticky/phase updates cancel pending timers and POST synchronously,
//   - behavior is harness-agnostic across antigravity, claude, codex, and gemini.
func TestHubHandler_DebounceRelayAndImmediateLocalAgentInfo(t *testing.T) {
	if _, err := os.Stat("/proc/self/fd"); err != nil {
		t.Skip("/proc/self/fd unavailable on this host")
	}

	for _, dialect := range []string{"antigravity", "claude", "codex", "gemini"} {
		t.Run(dialect, func(t *testing.T) {
			server, received := newMockHubRecorder(t)
			home := setupHubHandlerTestEnv(t, server.URL)

			client := hub.NewClient()
			if client == nil {
				t.Fatal("hub.NewClient returned nil")
			}

			ft := newFakeDebounceTimer()
			sockPath := statusrelay.SocketPath(home)
			relay, err := statusrelay.New(statusrelay.Config{
				SocketPath: sockPath,
				Debounce:   250 * time.Millisecond,
				NewTimer:   ft.newTimer,
				Sender:     client.UpdateStatus,
			})
			if err != nil {
				t.Fatalf("statusrelay.New: %v", err)
			}
			if err := relay.Start(context.Background()); err != nil {
				t.Fatalf("relay.Start: %v", err)
			}
			defer func() { _ = relay.Stop(context.Background()) }()

			statusHandler := NewStatusHandler()
			hubHandler := NewHubHandlerForClient(client)

			// 1. Establish settled thinking on the Hub.
			evPrompt := &hooks.Event{Name: hooks.EventPromptSubmit, Dialect: dialect}
			if err := statusHandler.Handle(evPrompt); err != nil {
				t.Fatalf("statusHandler prompt: %v", err)
			}
			if err := hubHandler.Handle(evPrompt); err != nil {
				t.Fatalf("hubHandler prompt: %v", err)
			}
			ft.WaitArmed(t)
			ft.Fire(t)
			select {
			case u := <-received:
				if u.Activity != state.ActivityThinking {
					t.Fatalf("settled activity = %q, want thinking", u.Activity)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for settled thinking POST")
			}

			// 2. Fast tool burst (<debounce): tool-start -> local agent-info.json MUST
			// reflect executing immediately (0 ms delay), then tool-end returns to
			// thinking and cancels the pending executing POST.
			evToolStart := &hooks.Event{
				Name:    hooks.EventToolStart,
				Dialect: dialect,
				Data:    hooks.EventData{ToolName: "read_file"},
			}
			if err := statusHandler.Handle(evToolStart); err != nil {
				t.Fatalf("statusHandler tool-start: %v", err)
			}
			if got := readAgentInfo(t, filepath.Join(home, "agent-info.json")).Activity; got != string(state.ActivityExecuting) {
				t.Fatalf("local agent-info.json activity = %q immediately after tool-start, want executing", got)
			}
			if err := hubHandler.Handle(evToolStart); err != nil {
				t.Fatalf("hubHandler tool-start: %v", err)
			}
			ft.WaitArmed(t)

			evToolEnd := &hooks.Event{Name: hooks.EventToolEnd, Dialect: dialect}
			if err := statusHandler.Handle(evToolEnd); err != nil {
				t.Fatalf("statusHandler tool-end: %v", err)
			}
			if got := readAgentInfo(t, filepath.Join(home, "agent-info.json")).Activity; got != string(state.ActivityThinking) {
				t.Fatalf("local agent-info.json activity = %q immediately after tool-end, want thinking", got)
			}
			if err := hubHandler.Handle(evToolEnd); err != nil {
				t.Fatalf("hubHandler tool-end: %v", err)
			}
			ft.WaitStopped(t)

			// No executing or duplicate thinking POST may be emitted.
			if ft.IsArmed() {
				t.Fatal("expected debounce timer to be disarmed after return-to-current cancellation")
			}
			select {
			case u := <-received:
				t.Fatalf("expected return-to-current cancellation, but received POST: %+v", u)
			default:
			}

			// 3. Urgent bypass: queue executing, then immediately fire Notification
			// (waiting_for_input). waiting_for_input must arrive synchronously (0 ms)
			// and cancel the pending executing timer.
			if err := statusHandler.Handle(evToolStart); err != nil {
				t.Fatalf("statusHandler tool-start 2: %v", err)
			}
			if err := hubHandler.Handle(evToolStart); err != nil {
				t.Fatalf("hubHandler tool-start 2: %v", err)
			}
			ft.WaitArmed(t)

			evNotify := &hooks.Event{
				Name:    hooks.EventNotification,
				Dialect: dialect,
				Data:    hooks.EventData{Message: "Need input"},
			}
			if err := statusHandler.Handle(evNotify); err != nil {
				t.Fatalf("statusHandler notify: %v", err)
			}
			startUrgent := time.Now()
			if err := hubHandler.Handle(evNotify); err != nil {
				t.Fatalf("hubHandler notify: %v", err)
			}
			elapsed := time.Since(startUrgent)
			select {
			case u := <-received:
				if u.Activity != state.ActivityWaitingForInput {
					t.Fatalf("urgent POST activity = %q, want waiting_for_input", u.Activity)
				}
			default:
				t.Fatal("expected waiting_for_input to POST synchronously before Handle returned")
			}
			if elapsed > 500*time.Millisecond {
				t.Fatalf("urgent waiting_for_input took %s, expected synchronous immediate POST", elapsed)
			}

			// Pending executing timer must have been cancelled and never fire afterward.
			ft.WaitStopped(t)
			if ft.IsArmed() {
				t.Fatal("expected debounce timer to be disarmed after urgent waiting_for_input")
			}
			select {
			case u := <-received:
				t.Fatalf("pending executing emitted after urgent waiting_for_input: %+v", u)
			default:
			}
		})
	}
}

// TestHubHandler_DirectPostFallbackOnSocketError verifies that when the relay
// socket is absent or points to a non-socket file, HubHandler falls back to
// direct synchronous Hub POSTs.
func TestHubHandler_DirectPostFallbackOnSocketError(t *testing.T) {
	server, received := newMockHubRecorder(t)
	home := setupHubHandlerTestEnv(t, server.URL)

	// Case 1: socket does not exist (running outside sciontool init).
	handler := NewHubHandler()
	if err := handler.Handle(&hooks.Event{
		Name:    hooks.EventToolStart,
		Dialect: "claude",
		Data:    hooks.EventData{ToolName: "Bash"},
	}); err != nil {
		t.Fatalf("Handle (missing socket): %v", err)
	}
	select {
	case u := <-received:
		if u.Activity != state.ActivityExecuting || u.ToolName != "Bash" {
			t.Fatalf("got %+v, want executing/Bash", u)
		}
	default:
		t.Fatal("expected immediate direct-POST fallback when socket is absent")
	}

	// Case 2: socket path is a regular file (socket error).
	badSock := filepath.Join(home, ".scion", "not-a-socket")
	if err := os.MkdirAll(filepath.Dir(badSock), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(badSock, []byte("x"), 0o600); err != nil {
		t.Fatalf("writefile: %v", err)
	}
	handlerWithBadSock := NewHubHandler().WithRelaySocket(badSock)
	if err := handlerWithBadSock.Handle(&hooks.Event{
		Name:    hooks.EventToolEnd,
		Dialect: "codex",
	}); err != nil {
		t.Fatalf("Handle (bad socket): %v", err)
	}
	select {
	case u := <-received:
		if u.Activity != state.ActivityThinking {
			t.Fatalf("got %+v, want thinking", u)
		}
	default:
		t.Fatal("expected immediate direct-POST fallback on socket error")
	}
}

// TestHubHandler_PhaseBypassCancelsPending verifies that phase-changing events
// (such as EventSessionEnd -> PhaseStopped) bypass the debounce relay
// synchronously and cancel any pending active-work debounce timer.
func TestHubHandler_PhaseBypassCancelsPending(t *testing.T) {
	if _, err := os.Stat("/proc/self/fd"); err != nil {
		t.Skip("/proc/self/fd unavailable on this host")
	}

	server, received := newMockHubRecorder(t)
	home := setupHubHandlerTestEnv(t, server.URL)

	client := hub.NewClient()
	if client == nil {
		t.Fatal("hub.NewClient returned nil")
	}

	ft := newFakeDebounceTimer()
	sockPath := statusrelay.SocketPath(home)
	relay, err := statusrelay.New(statusrelay.Config{
		SocketPath: sockPath,
		Debounce:   250 * time.Millisecond,
		NewTimer:   ft.newTimer,
		Sender:     client.UpdateStatus,
	})
	if err != nil {
		t.Fatalf("statusrelay.New: %v", err)
	}
	if err := relay.Start(context.Background()); err != nil {
		t.Fatalf("relay.Start: %v", err)
	}
	defer func() { _ = relay.Stop(context.Background()) }()

	statusHandler := NewStatusHandler()
	hubHandler := NewHubHandlerForClient(client)

	// Queue a debounced executing update.
	evToolStart := &hooks.Event{
		Name:    hooks.EventToolStart,
		Dialect: "claude",
		Data:    hooks.EventData{ToolName: "Bash"},
	}
	if err := statusHandler.Handle(evToolStart); err != nil {
		t.Fatalf("statusHandler tool-start: %v", err)
	}
	if err := hubHandler.Handle(evToolStart); err != nil {
		t.Fatalf("hubHandler tool-start: %v", err)
	}
	ft.WaitArmed(t)

	// Immediately fire EventSessionEnd (PhaseStopped): must POST synchronously
	// and cancel the pending executing timer.
	evEnd := &hooks.Event{Name: hooks.EventSessionEnd, Dialect: "claude"}
	if err := statusHandler.Handle(evEnd); err != nil {
		t.Fatalf("statusHandler session-end: %v", err)
	}
	if err := hubHandler.Handle(evEnd); err != nil {
		t.Fatalf("hubHandler session-end: %v", err)
	}

	select {
	case u := <-received:
		if u.Phase != state.PhaseStopped {
			t.Fatalf("got phase %q, want stopped", u.Phase)
		}
	default:
		t.Fatal("expected PhaseStopped to POST synchronously before Handle returned")
	}

	// Pending executing must not fire after PhaseStopped.
	ft.WaitStopped(t)
	if ft.IsArmed() {
		t.Fatal("expected debounce timer to be disarmed after PhaseStopped")
	}
	select {
	case u := <-received:
		t.Fatalf("pending executing emitted after PhaseStopped: %+v", u)
	default:
	}
}
