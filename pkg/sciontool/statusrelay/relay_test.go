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

package statusrelay

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	state "github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/hub"
)

func TestIsDebouncedUpdate(t *testing.T) {
	debounced := []state.Activity{
		state.ActivityThinking,
		state.ActivityExecuting,
		state.ActivityWorking,
	}
	for _, act := range debounced {
		u := hub.StatusUpdate{Activity: act, Status: string(act), Message: "Processing"}
		if !IsDebouncedUpdate(u) {
			t.Errorf("IsDebouncedUpdate(%q) = false, want true", act)
		}
	}

	urgentActivities := []state.Activity{
		state.ActivityWaitingForInput,
		state.ActivityBlocked,
		state.ActivityIdle,
		state.ActivityCompleted,
		state.ActivityHarnessError,
		state.ActivityQuotaExhausted,
		state.ActivityLimitsExceeded,
		state.ActivityCrashed,
		state.ActivityStalled,
		state.ActivityOffline,
		state.ActivityInitializing,
	}
	for _, act := range urgentActivities {
		u := hub.StatusUpdate{Activity: act, Status: string(act)}
		if IsDebouncedUpdate(u) {
			t.Errorf("IsDebouncedUpdate(%q) = true, want false (urgent bypass)", act)
		}
	}

	// Any Phase change must bypass debouncing even when Activity is active-work.
	if IsDebouncedUpdate(hub.StatusUpdate{Phase: state.PhaseRunning, Activity: state.ActivityWorking}) {
		t.Error("IsDebouncedUpdate(PhaseRunning + ActivityWorking) = true, want false")
	}
	if IsDebouncedUpdate(hub.StatusUpdate{Phase: state.PhaseStopped}) {
		t.Error("IsDebouncedUpdate(PhaseStopped) = true, want false")
	}
	if IsDebouncedUpdate(hub.StatusUpdate{Heartbeat: true}) {
		t.Error("IsDebouncedUpdate(Heartbeat) = true, want false")
	}
	turns := 3
	if IsDebouncedUpdate(hub.StatusUpdate{Activity: state.ActivityWorking, CurrentTurns: &turns}) {
		t.Error("IsDebouncedUpdate(CurrentTurns) = true, want false")
	}
}

func TestRelay_TrailingEdgeDebounceAndReset(t *testing.T) {
	var mu sync.Mutex
	var emitted []hub.StatusUpdate
	emittedCh := make(chan hub.StatusUpdate, 8)

	relay, err := New(Config{
		DisableSocket: true,
		Debounce:      60 * time.Millisecond,
		Sender: func(_ context.Context, u hub.StatusUpdate) error {
			mu.Lock()
			emitted = append(emitted, u)
			mu.Unlock()
			emittedCh <- u
			return nil
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := relay.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = relay.Stop(context.Background()) }()

	// Rapid transitions within the debounce window collapse to the final state.
	relay.Submit(hub.StatusUpdate{Activity: state.ActivityThinking, Message: "Processing"})
	time.Sleep(25 * time.Millisecond)
	relay.Submit(hub.StatusUpdate{Activity: state.ActivityExecuting, ToolName: "read_file", Message: "Executing: read_file"})
	time.Sleep(25 * time.Millisecond)
	relay.Submit(hub.StatusUpdate{Activity: state.ActivityExecuting, ToolName: "run_command", Message: "Executing: run_command"})

	// Nothing should have emitted yet right after the last reset.
	select {
	case u := <-emittedCh:
		t.Fatalf("unexpected early emit: %+v", u)
	case <-time.After(25 * time.Millisecond):
	}

	// After the trailing-edge dwell window elapses, only the latest update emits.
	select {
	case u := <-emittedCh:
		if u.Activity != state.ActivityExecuting || u.ToolName != "run_command" {
			t.Fatalf("got emitted %+v, want executing/run_command", u)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("timed out waiting for trailing-edge debounced emit")
	}

	mu.Lock()
	count := len(emitted)
	mu.Unlock()
	if count != 1 {
		t.Fatalf("emitted count = %d, want 1", count)
	}
}

func TestRelay_ReturnToCurrentCancellation(t *testing.T) {
	emittedCh := make(chan hub.StatusUpdate, 8)

	relay, err := New(Config{
		DisableSocket: true,
		Debounce:      50 * time.Millisecond,
		Sender: func(_ context.Context, u hub.StatusUpdate) error {
			emittedCh <- u
			return nil
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := relay.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = relay.Stop(context.Background()) }()

	// Establish current activity = thinking.
	relay.Submit(hub.StatusUpdate{Activity: state.ActivityThinking, Message: "Processing"})
	select {
	case u := <-emittedCh:
		if u.Activity != state.ActivityThinking {
			t.Fatalf("first emit = %q, want thinking", u.Activity)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("timed out waiting for initial thinking emit")
	}

	// Fast tool burst: thinking -> executing (<50ms) -> thinking -> executing (<50ms) -> thinking.
	// Return-to-current cancellation must suppress every transient executing update.
	for i := 0; i < 3; i++ {
		relay.Submit(hub.StatusUpdate{Activity: state.ActivityExecuting, ToolName: "read_file"})
		time.Sleep(15 * time.Millisecond)
		relay.Submit(hub.StatusUpdate{Activity: state.ActivityThinking, Message: "Processing"})
		time.Sleep(15 * time.Millisecond)
	}

	select {
	case u := <-emittedCh:
		t.Fatalf("expected no emit after return-to-current cancellation, got %+v", u)
	case <-time.After(150 * time.Millisecond):
	}
}

func TestRelay_CancelClearsPendingAndUpdatesLastEmitted(t *testing.T) {
	emittedCh := make(chan hub.StatusUpdate, 8)

	relay, err := New(Config{
		DisableSocket: true,
		Debounce:      60 * time.Millisecond,
		Sender: func(_ context.Context, u hub.StatusUpdate) error {
			emittedCh <- u
			return nil
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := relay.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = relay.Stop(context.Background()) }()

	// Establish lastEmitted = thinking.
	relay.Submit(hub.StatusUpdate{Activity: state.ActivityThinking})
	select {
	case u := <-emittedCh:
		if u.Activity != state.ActivityThinking {
			t.Fatalf("first emit = %q, want thinking", u.Activity)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("timed out waiting for initial emit")
	}

	// Queue executing, then cancel due to urgent waiting_for_input bypass.
	relay.Submit(hub.StatusUpdate{Activity: state.ActivityExecuting, ToolName: "Bash"})
	time.Sleep(15 * time.Millisecond)
	relay.Cancel(state.ActivityWaitingForInput)

	// Pending executing must NOT emit.
	select {
	case u := <-emittedCh:
		t.Fatalf("pending executing emitted after Cancel: %+v", u)
	case <-time.After(120 * time.Millisecond):
	}

	// Because Cancel updated lastEmitted to waiting_for_input, a subsequent
	// thinking update must NOT be falsely suppressed as return-to-current.
	relay.Submit(hub.StatusUpdate{Activity: state.ActivityThinking})
	select {
	case u := <-emittedCh:
		if u.Activity != state.ActivityThinking {
			t.Fatalf("post-cancel emit = %q, want thinking", u.Activity)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("timed out waiting for thinking emit after urgent cancel")
	}
}

func TestRelay_GracefulShutdownFlushesPending(t *testing.T) {
	emittedCh := make(chan hub.StatusUpdate, 4)

	relay, err := New(Config{
		DisableSocket: true,
		Debounce:      5 * time.Second, // long debounce so only Stop flushes it
		FlushTimeout:  2 * time.Second,
		Sender: func(_ context.Context, u hub.StatusUpdate) error {
			emittedCh <- u
			return nil
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := relay.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}

	relay.Submit(hub.StatusUpdate{Activity: state.ActivityWorking, Message: "Ready"})
	// Give the loop a moment to receive the queued message before Stop, though
	// Stop also drains msgCh before flushing.
	if err := relay.Stop(context.Background()); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	select {
	case u := <-emittedCh:
		if u.Activity != state.ActivityWorking {
			t.Fatalf("flushed activity = %q, want working", u.Activity)
		}
	default:
		t.Fatal("expected pending status update to be flushed on Stop")
	}
}

func TestRelay_UnixSocketRoundTripAndFallbackError(t *testing.T) {
	if _, err := os.Stat("/proc/self/fd"); err != nil {
		t.Skip("/proc/self/fd unavailable on this host")
	}
	dir, err := os.MkdirTemp("", "sr-")
	if err != nil {
		t.Fatalf("mkdirtemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	sockPath := SocketPath(dir)

	// Before the relay starts, SendUpdate returns an error so callers fall back
	// to direct POST.
	if err := SendUpdate(sockPath, hub.StatusUpdate{Activity: state.ActivityThinking}); err == nil {
		t.Fatal("expected SendUpdate to fail before relay is listening")
	}

	emittedCh := make(chan hub.StatusUpdate, 4)
	relay, err := New(Config{
		SocketPath: sockPath,
		Debounce:   40 * time.Millisecond,
		Sender: func(_ context.Context, u hub.StatusUpdate) error {
			emittedCh <- u
			return nil
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := relay.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}

	if err := SendUpdate(sockPath, hub.StatusUpdate{
		Activity: state.ActivityExecuting,
		ToolName: "go_test",
		Status:   "executing",
		Message:  "Executing: go_test",
	}); err != nil {
		t.Fatalf("SendUpdate: %v", err)
	}

	select {
	case u := <-emittedCh:
		if u.Activity != state.ActivityExecuting || u.ToolName != "go_test" {
			t.Fatalf("got %+v, want executing/go_test", u)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("timed out waiting for Unix-socket relayed update")
	}

	// Queue a new update, then cancel over the socket before the debounce fires.
	if err := SendUpdate(sockPath, hub.StatusUpdate{Activity: state.ActivityThinking}); err != nil {
		t.Fatalf("SendUpdate thinking: %v", err)
	}
	SendCancel(sockPath, state.ActivityWaitingForInput)

	select {
	case u := <-emittedCh:
		t.Fatalf("unexpected emit after socket cancel: %+v", u)
	case <-time.After(120 * time.Millisecond):
	}

	if err := relay.Stop(context.Background()); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if _, err := os.Lstat(sockPath); !os.IsNotExist(err) {
		t.Fatalf("expected socket %s to be unlinked on Stop, got err=%v", sockPath, err)
	}
	if filepath.Base(sockPath) != SocketName {
		t.Fatalf("SocketPath base = %q, want %q", filepath.Base(sockPath), SocketName)
	}
}
