//go:build unix

/*
Copyright 2025 The Scion Authors.
*/

package agentstatus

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
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/hooks/handlers"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/statusrelay"
)

func readActivity(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read agent info: %v", err)
	}
	var info struct {
		Activity string `json:"activity"`
	}
	if err := json.Unmarshal(data, &info); err != nil {
		t.Fatalf("parse agent info: %v", err)
	}
	return info.Activity
}

// TestRunAskUserStaysWaitingThroughToolEnd: the ask_user update writes
// waiting_for_input to the agent state file, and the tool-end hook that
// follows the command (it runs inside a harness shell tool) keeps it.
func TestRunAskUserStaysWaitingThroughToolEnd(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	// No Hub: the update stays local.
	t.Setenv(hub.EnvHubEndpoint, "")
	t.Setenv(hub.EnvHubURL, "")
	t.Setenv(hub.EnvHubToken, "")
	t.Setenv(hub.EnvAgentID, "")

	RunAskUser("Decision needed: ship it?")

	statusPath := filepath.Join(home, "agent-info.json")
	if got := readActivity(t, statusPath); got != "waiting_for_input" {
		t.Fatalf("activity after ask_user = %q, want waiting_for_input", got)
	}

	h := &handlers.StatusHandler{StatusPath: statusPath}
	if err := h.Handle(&hooks.Event{Name: hooks.EventToolEnd}); err != nil {
		t.Fatalf("tool-end: %v", err)
	}
	if got := readActivity(t, statusPath); got != "waiting_for_input" {
		t.Fatalf("activity after tool-end = %q, want waiting_for_input (sticky)", got)
	}

	// Same-turn tool-start (e.g., `scion message` after `ask_user`) must
	// keep waiting_for_input.
	if err := h.Handle(&hooks.Event{Name: hooks.EventToolStart}); err != nil {
		t.Fatalf("same-turn tool-start: %v", err)
	}
	if got := readActivity(t, statusPath); got != "waiting_for_input" {
		t.Fatalf("activity after same-turn tool-start = %q, want waiting_for_input", got)
	}

	// End of turn keeps waiting_for_input and arms the turn-end marker.
	if err := h.Handle(&hooks.Event{Name: hooks.EventAgentEnd}); err != nil {
		t.Fatalf("agent-end: %v", err)
	}
	if got := readActivity(t, statusPath); got != "waiting_for_input" {
		t.Fatalf("activity after agent-end = %q, want waiting_for_input", got)
	}

	// Positive control: a tool-start on a subsequent turn clears the
	// turn-ended ask-user wait.
	if err := h.Handle(&hooks.Event{Name: hooks.EventToolStart}); err != nil {
		t.Fatalf("next-turn tool-start: %v", err)
	}
	if got := readActivity(t, statusPath); got == "waiting_for_input" {
		t.Fatalf("activity after next-turn tool-start = %q, want it cleared", got)
	}
}

type fakeRelayTimer struct {
	mu      sync.Mutex
	armed   bool
	ch      chan time.Time
	armedCh chan time.Duration
	stopCh  chan struct{}
}

func newFakeRelayTimer() *fakeRelayTimer {
	return &fakeRelayTimer{
		ch:      make(chan time.Time, 1),
		armedCh: make(chan time.Duration, 8),
		stopCh:  make(chan struct{}, 8),
	}
}

func (f *fakeRelayTimer) newTimer(d time.Duration) statusrelay.Timer {
	f.mu.Lock()
	f.armed = true
	f.mu.Unlock()
	select {
	case f.armedCh <- d:
	default:
	}
	return f
}

func (f *fakeRelayTimer) C() <-chan time.Time { return f.ch }

func (f *fakeRelayTimer) Reset(d time.Duration) bool {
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

func (f *fakeRelayTimer) Stop() bool {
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

func (f *fakeRelayTimer) isArmed() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.armed
}

func (f *fakeRelayTimer) waitArmed(t *testing.T) {
	t.Helper()
	select {
	case <-f.armedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for debounce timer to arm")
	}
}

func (f *fakeRelayTimer) waitStopped(t *testing.T) {
	t.Helper()
	select {
	case <-f.stopCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for debounce timer to stop")
	}
}

// advance delivers a tick on the timer channel to simulate the debounce window
// elapsing. If the relay failed to disarm timerC on cancel, it would emit the
// stale pending update.
func (f *fakeRelayTimer) advance() {
	select {
	case f.ch <- time.Now():
	default:
	}
}

// TestRun_CancelsPendingStatusRelayTimer verifies that `sciontool status`
// urgent/sticky transitions (blocked, idle, task_completed, ask_user) cancel
// any pending debounced active-work timer in sciontool init and POST
// synchronously.
func TestRun_CancelsPendingStatusRelayTimer(t *testing.T) {
	if _, err := os.Stat("/proc/self/fd"); err != nil {
		t.Skip("/proc/self/fd unavailable on this host")
	}

	received := make(chan hub.StatusUpdate, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var u hub.StatusUpdate
		if err := json.NewDecoder(r.Body).Decode(&u); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		received <- u
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer server.Close()

	home, err := os.MkdirTemp("", "as-")
	if err != nil {
		t.Fatalf("mkdirtemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	t.Setenv("HOME", home)
	t.Setenv(hub.EnvHubEndpoint, server.URL)
	t.Setenv(hub.EnvHubURL, "")
	t.Setenv(hub.EnvHubToken, "test-token")
	t.Setenv(hub.EnvAgentID, "test-agent-id")
	t.Setenv(hub.EnvTokenHome, home)

	client := hub.NewClient()
	if client == nil {
		t.Fatal("hub.NewClient returned nil")
	}
	ft := newFakeRelayTimer()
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

	// Queue a debounced executing update and wait until the relay arms the
	// debounce timer so the pending timer is guaranteed active before Run.
	if err := statusrelay.SendUpdate(sockPath, hub.StatusUpdate{
		Activity: state.ActivityExecuting,
		ToolName: "run_command",
	}); err != nil {
		t.Fatalf("SendUpdate: %v", err)
	}
	ft.waitArmed(t)

	// Run urgent `sciontool status blocked`: must POST immediately and cancel
	// the pending executing update.
	def, ok := Lookup(Blocked)
	if !ok {
		t.Fatal("Lookup(blocked) = false")
	}
	Run(def, "Waiting for child agent")

	select {
	case u := <-received:
		if u.Activity != state.ActivityBlocked {
			t.Fatalf("got activity %q, want blocked", u.Activity)
		}
	default:
		t.Fatal("expected blocked to POST synchronously")
	}

	// Pending executing timer must be stopped by the cancel datagram and never
	// fire after blocked, including after advancing the fake timer and draining
	// the relay on Stop.
	ft.waitStopped(t)
	if ft.isArmed() {
		t.Fatal("expected debounce timer to be disarmed after blocked")
	}
	ft.advance()
	if err := relay.Stop(context.Background()); err != nil {
		t.Fatalf("relay.Stop: %v", err)
	}

	select {
	case u := <-received:
		t.Fatalf("pending executing emitted after blocked: %+v", u)
	default:
	}
}
