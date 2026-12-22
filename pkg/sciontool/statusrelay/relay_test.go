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
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/wakesock"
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
		Debounce:      150 * time.Millisecond,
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
		Debounce:      150 * time.Millisecond,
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
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for initial thinking emit")
	}

	// Fast tool burst: thinking -> executing (<150ms) -> thinking -> executing (<150ms) -> thinking.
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
	case <-time.After(250 * time.Millisecond):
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
		Debounce:   150 * time.Millisecond,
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
	case <-time.After(250 * time.Millisecond):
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

func TestRelay_ToolNameTransitions(t *testing.T) {
	emittedCh := make(chan hub.StatusUpdate, 8)

	relay, err := New(Config{
		DisableSocket: true,
		Debounce:      40 * time.Millisecond,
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

	// 1. Establish settled executing(toolA).
	relay.Submit(hub.StatusUpdate{Activity: state.ActivityExecuting, ToolName: "toolA"})
	select {
	case u := <-emittedCh:
		if u.Activity != state.ActivityExecuting || u.ToolName != "toolA" {
			t.Fatalf("first emit = %+v, want executing/toolA", u)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("timed out waiting for executing/toolA")
	}

	// 2. executing(toolA) -> thinking -> executing(toolB) within dwell:
	// must emit executing/toolB (not suppress because ToolName changed).
	relay.Submit(hub.StatusUpdate{Activity: state.ActivityThinking})
	time.Sleep(10 * time.Millisecond)
	relay.Submit(hub.StatusUpdate{Activity: state.ActivityExecuting, ToolName: "toolB"})
	select {
	case u := <-emittedCh:
		if u.Activity != state.ActivityExecuting || u.ToolName != "toolB" {
			t.Fatalf("tool switch emit = %+v, want executing/toolB", u)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("timed out waiting for executing/toolB after thinking blip")
	}

	// 3. Back-to-back executing(toolB) -> executing(toolC) must emit executing/toolC.
	relay.Submit(hub.StatusUpdate{Activity: state.ActivityExecuting, ToolName: "toolC"})
	select {
	case u := <-emittedCh:
		if u.Activity != state.ActivityExecuting || u.ToolName != "toolC" {
			t.Fatalf("back-to-back tool switch emit = %+v, want executing/toolC", u)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("timed out waiting for executing/toolC")
	}

	// 4. executing(toolC) -> thinking -> executing(toolC) within dwell must
	// still collapse and emit nothing.
	relay.Submit(hub.StatusUpdate{Activity: state.ActivityThinking})
	time.Sleep(10 * time.Millisecond)
	relay.Submit(hub.StatusUpdate{Activity: state.ActivityExecuting, ToolName: "toolC"})
	select {
	case u := <-emittedCh:
		t.Fatalf("expected return-to-same-tool cancellation, got %+v", u)
	case <-time.After(120 * time.Millisecond):
	}
}

func TestRelay_InFlightDebouncedEmitDoesNotOverwriteUrgent(t *testing.T) {
	var mu sync.Mutex
	var hubStates []hub.StatusUpdate

	inFlightStarted := make(chan struct{})
	unblockInFlight := make(chan struct{})
	reasserted := make(chan hub.StatusUpdate, 4)

	relay, err := New(Config{
		DisableSocket: true,
		Debounce:      20 * time.Millisecond,
		Sender: func(_ context.Context, u hub.StatusUpdate) error {
			if u.Activity == state.ActivityThinking {
				close(inFlightStarted)
				<-unblockInFlight
			}
			mu.Lock()
			hubStates = append(hubStates, u)
			mu.Unlock()
			if u.Activity == state.ActivityCompleted {
				reasserted <- u
			}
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

	// Trigger a debounced thinking emit and wait until Sender is blocked mid-flight.
	relay.Submit(hub.StatusUpdate{Activity: state.ActivityThinking})
	select {
	case <-inFlightStarted:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("timed out waiting for in-flight thinking emit to start")
	}

	// While thinking is in flight, an urgent completed update cancels the relay
	// and POSTs synchronously to the Hub (arriving before thinking finishes).
	urgent := hub.StatusUpdate{
		Activity:    state.ActivityCompleted,
		Status:      "completed",
		TaskSummary: "done",
	}
	relay.CancelUpdate(urgent)
	mu.Lock()
	hubStates = append(hubStates, urgent)
	mu.Unlock()

	// Unblock the stale in-flight thinking POST so it lands after the hook's
	// synchronous completed POST.
	close(unblockInFlight)

	// Relay must detect the overlap and re-assert completed so the final Hub
	// state is completed.
	select {
	case u := <-reasserted:
		if u.Activity != state.ActivityCompleted || u.TaskSummary != "done" {
			t.Fatalf("reasserted update = %+v, want completed/done", u)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("timed out waiting for relay to re-assert urgent update after overlapping emit")
	}

	mu.Lock()
	final := hubStates[len(hubStates)-1]
	mu.Unlock()
	if final.Activity != state.ActivityCompleted {
		t.Fatalf("final Hub state = %q, want completed (history=%+v)", final.Activity, hubStates)
	}
}

func TestRelay_QueueOverflowKeepsLatest(t *testing.T) {
	emittedCh := make(chan hub.StatusUpdate, 4)

	relay, err := New(Config{
		DisableSocket: true,
		Debounce:      30 * time.Millisecond,
		Sender: func(_ context.Context, u hub.StatusUpdate) error {
			emittedCh <- u
			return nil
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// Enqueue well past msgQueueDepth before Start so the drop-oldest path runs.
	for i := 0; i < msgQueueDepth*2; i++ {
		relay.Submit(hub.StatusUpdate{Activity: state.ActivityThinking})
	}
	relay.Submit(hub.StatusUpdate{Activity: state.ActivityExecuting, ToolName: "final_tool"})

	if err := relay.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = relay.Stop(context.Background()) }()

	select {
	case u := <-emittedCh:
		if u.Activity != state.ActivityExecuting || u.ToolName != "final_tool" {
			t.Fatalf("emitted after overflow = %+v, want executing/final_tool", u)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("timed out waiting for latest update after queue overflow")
	}
}

func TestRelay_MalformedDatagramIgnored(t *testing.T) {
	if _, err := os.Stat("/proc/self/fd"); err != nil {
		t.Skip("/proc/self/fd unavailable on this host")
	}
	dir, err := os.MkdirTemp("", "srm-")
	if err != nil {
		t.Fatalf("mkdirtemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	sockPath := SocketPath(dir)
	emittedCh := make(chan hub.StatusUpdate, 4)
	relay, err := New(Config{
		SocketPath: sockPath,
		Debounce:   30 * time.Millisecond,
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

	// Send malformed JSON; relay must ignore it without crashing or emitting.
	if err := wakesock.SendDatagram(sockPath, []byte(`{not-valid-json`)); err != nil {
		t.Fatalf("SendDatagram malformed: %v", err)
	}
	select {
	case u := <-emittedCh:
		t.Fatalf("unexpected emit from malformed datagram: %+v", u)
	case <-time.After(80 * time.Millisecond):
	}

	// Follow with a valid update; relay must still process it cleanly.
	if err := SendUpdate(sockPath, hub.StatusUpdate{Activity: state.ActivityWorking}); err != nil {
		t.Fatalf("SendUpdate valid: %v", err)
	}
	select {
	case u := <-emittedCh:
		if u.Activity != state.ActivityWorking {
			t.Fatalf("got %q after malformed datagram, want working", u.Activity)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("timed out waiting for valid update after malformed datagram")
	}
}

func TestRelay_QueuedUpdateRacingTimerFireRespectsDebounce(t *testing.T) {
	const debounce = 80 * time.Millisecond

	type timedEmit struct {
		update hub.StatusUpdate
		at     time.Time
	}
	emittedCh := make(chan timedEmit, 4)

	relay, err := New(Config{
		DisableSocket: true,
		Debounce:      debounce,
		Sender: func(_ context.Context, u hub.StatusUpdate) error {
			emittedCh <- timedEmit{update: u, at: time.Now()}
			return nil
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	var (
		mu       sync.Mutex
		queuedAt time.Time
		injected bool
	)
	relay.onTimerBeforeDrain = func() {
		mu.Lock()
		defer mu.Unlock()
		if injected {
			return
		}
		injected = true
		queuedAt = time.Now()
		relay.Submit(hub.StatusUpdate{
			Activity: state.ActivityExecuting,
			ToolName: "read_file",
		})
	}

	if err := relay.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = relay.Stop(context.Background()) }()

	relay.Submit(hub.StatusUpdate{Activity: state.ActivityThinking})

	select {
	case e := <-emittedCh:
		mu.Lock()
		qAt := queuedAt
		mu.Unlock()
		if e.update.Activity != state.ActivityExecuting || e.update.ToolName != "read_file" {
			t.Fatalf("got emitted %+v, want executing/read_file", e.update)
		}
		if elapsed := e.at.Sub(qAt); elapsed < debounce/2 {
			t.Fatalf("queued update emitted after %s (< %s); bypassed newly armed debounce timer", elapsed, debounce/2)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for debounced emit of queued update")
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

func (f *fakeRelayTimer) newTimer(d time.Duration) Timer {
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

func (f *fakeRelayTimer) fire(t *testing.T) {
	t.Helper()
	f.mu.Lock()
	if !f.armed {
		f.mu.Unlock()
		t.Fatal("fakeRelayTimer.fire called while not armed")
	}
	f.armed = false
	f.mu.Unlock()
	f.ch <- time.Now()
}

func TestRelay_CustomTimerControlsDebounce(t *testing.T) {
	ft := newFakeRelayTimer()
	emittedCh := make(chan hub.StatusUpdate, 4)

	relay, err := New(Config{
		DisableSocket: true,
		Debounce:      DefaultDebounce,
		NewTimer:      ft.newTimer,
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

	relay.Submit(hub.StatusUpdate{Activity: state.ActivityThinking})
	select {
	case d := <-ft.armedCh:
		if d != DefaultDebounce {
			t.Fatalf("armed duration = %s, want %s", d, DefaultDebounce)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for custom timer to arm")
	}

	// Negative case: nothing emits before the injected timer fires.
	select {
	case u := <-emittedCh:
		t.Fatalf("unexpected emit before timer fired: %+v", u)
	default:
	}

	ft.fire(t)
	select {
	case u := <-emittedCh:
		if u.Activity != state.ActivityThinking {
			t.Fatalf("emitted activity = %q, want thinking", u.Activity)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for emit after timer fired")
	}

	// Return-to-current stops the custom timer without emitting.
	relay.Submit(hub.StatusUpdate{Activity: state.ActivityExecuting, ToolName: "read_file"})
	select {
	case <-ft.armedCh:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for executing timer to arm")
	}
	relay.Submit(hub.StatusUpdate{Activity: state.ActivityThinking})
	select {
	case <-ft.stopCh:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for custom timer to stop on return-to-current")
	}
	select {
	case u := <-emittedCh:
		t.Fatalf("unexpected emit after return-to-current stop: %+v", u)
	default:
	}
}
