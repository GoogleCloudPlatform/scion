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
	sockPath := statusrelay.SocketPath(home)
	relay, err := statusrelay.New(statusrelay.Config{
		SocketPath: sockPath,
		Debounce:   250 * time.Millisecond,
		Sender:     client.UpdateStatus,
	})
	if err != nil {
		t.Fatalf("statusrelay.New: %v", err)
	}
	if err := relay.Start(context.Background()); err != nil {
		t.Fatalf("relay.Start: %v", err)
	}
	defer func() { _ = relay.Stop(context.Background()) }()

	// Queue a debounced executing update.
	if err := statusrelay.SendUpdate(sockPath, hub.StatusUpdate{
		Activity: state.ActivityExecuting,
		ToolName: "run_command",
	}); err != nil {
		t.Fatalf("SendUpdate: %v", err)
	}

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

	// Pending executing must not fire after blocked.
	select {
	case u := <-received:
		t.Fatalf("pending executing emitted after blocked: %+v", u)
	case <-time.After(350 * time.Millisecond):
	}
}
