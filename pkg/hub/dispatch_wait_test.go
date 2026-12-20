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

package hub

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeDispatchStore is a minimal in-memory BrokerDispatchStore for unit tests.
type fakeDispatchStore struct {
	dispatches map[string]*store.BrokerDispatch
}

func (f *fakeDispatchStore) GetBrokerDispatch(_ context.Context, id string) (*store.BrokerDispatch, error) {
	d, ok := f.dispatches[id]
	if !ok {
		return nil, store.ErrNotFound
	}
	return d, nil
}

func (f *fakeDispatchStore) InsertBrokerDispatch(_ context.Context, d *store.BrokerDispatch) error {
	return nil
}
func (f *fakeDispatchStore) ClaimBrokerDispatch(_ context.Context, _, _ string) (bool, error) {
	return false, nil
}
func (f *fakeDispatchStore) CompleteBrokerDispatch(_ context.Context, _, _ string) error {
	return nil
}
func (f *fakeDispatchStore) FailBrokerDispatch(_ context.Context, _, _, _ string) error { return nil }
func (f *fakeDispatchStore) ListPendingDispatch(_ context.Context, _ string) ([]store.BrokerDispatch, error) {
	return nil, nil
}
func (f *fakeDispatchStore) HasOutstandingBrokerDispatch(_ context.Context, _, _ string) (bool, error) {
	return false, nil
}
func (f *fakeDispatchStore) HasCompletedBrokerDispatchSince(_ context.Context, _, _ string, _ time.Time) (bool, error) {
	return false, nil
}
func (f *fakeDispatchStore) MarkMessageDispatched(_ context.Context, _ string) (bool, error) {
	return false, nil
}
func (f *fakeDispatchStore) MarkMessageDelivered(_ context.Context, _ string, _ string) (bool, error) {
	return false, nil
}
func (f *fakeDispatchStore) MarkMessageUnconfirmed(_ context.Context, _ string, _ string) (bool, error) {
	return false, nil
}
func (f *fakeDispatchStore) MarkMessageFailed(_ context.Context, _, _ string) error {
	return nil
}
func (f *fakeDispatchStore) FailUndeliveredMessage(_ context.Context, _, _ string) (bool, error) {
	return false, nil
}
func (f *fakeDispatchStore) ResetFailedMessageForRetry(_ context.Context, _ string) (bool, error) {
	return false, nil
}
func (f *fakeDispatchStore) BindMessageDelivery(_ context.Context, _, _ string, _ []string, _ time.Time) (store.DeliveryBind, error) {
	return store.DeliveryBind{}, nil
}
func (f *fakeDispatchStore) UnbindMessageDelivery(_ context.Context, _ string, _ []string) error {
	return nil
}
func (f *fakeDispatchStore) FinishMessageDelivery(_ context.Context, _ string, _ []string, _, _ string) (int, error) {
	return 0, nil
}
func (f *fakeDispatchStore) SweepStaleDeliveries(_ context.Context, _ time.Time, _ string) (int, error) {
	return 0, nil
}
func (f *fakeDispatchStore) ReapStuckDispatch(_ context.Context, _ time.Time, _ int) (int, int, error) {
	return 0, 0, nil
}
func (f *fakeDispatchStore) ReapExpiredPendingDispatch(_ context.Context, _ time.Time) (int, error) {
	return 0, nil
}
func (f *fakeDispatchStore) CountBrokerDispatchHealth(_ context.Context, _, _ time.Time) (int, int, error) {
	return 0, 0, nil
}
func (f *fakeDispatchStore) PurgeTerminalBrokerDispatches(_ context.Context, _ time.Time, _ int) (int, error) {
	return 0, nil
}
func (f *fakeDispatchStore) CountStuckPendingMessages(_ context.Context, _ time.Time) (int, error) {
	return 0, nil
}
func (f *fakeDispatchStore) ListStuckPendingMessageIDs(_ context.Context, _ time.Time, _ int) ([]string, error) {
	return nil, nil
}
func (f *fakeDispatchStore) ExpireStuckPendingMessages(_ context.Context, _ time.Time, _ string) (int, error) {
	return 0, nil
}
func (f *fakeDispatchStore) FailPendingMessagesWithMissingRecipient(_ context.Context, _ string) (int, error) {
	return 0, nil
}
func (f *fakeDispatchStore) BackfillNonAgentDispatchState(_ context.Context, _ string) (int, error) {
	return 0, nil
}
func (f *fakeDispatchStore) ExpireAndListStuckPendingMessages(_ context.Context, _ time.Time, _ string) ([]store.ExpiredPendingMessage, error) {
	return nil, nil
}

// sendStatus pushes a fake AgentStatusEvent onto the channel.
func sendStatus(ch chan<- Event, phase, activity string, detail *AgentDetail) {
	evt := AgentStatusEvent{
		AgentID:  "agent-1",
		Phase:    phase,
		Activity: activity,
		Detail:   detail,
	}
	data, _ := json.Marshal(evt)
	ch <- Event{Subject: "agent.agent-1.status", Data: data}
}

// startTerminal and stopTerminal are the lifecycle terminal sets used by the
// waitForLifecycleOutcome tests below.
var (
	startTerminal = func(p string) bool { return p == "running" || p == "error" }
	stopTerminal  = func(p string) bool { return p == "stopped" || p == "error" }
)

// noRowStore is a dispatch store with no rows, so the lifecycle waiter never
// sees a failed row.
func noRowStore() *fakeDispatchStore {
	return &fakeDispatchStore{dispatches: map[string]*store.BrokerDispatch{}}
}

func TestWaitForLifecycleOutcome_SuccessPhase(t *testing.T) {
	ch := make(chan Event, 8)
	go func() {
		sendStatus(ch, "starting", "pulling image", nil)
		sendStatus(ch, "running", "", nil)
	}()

	err := waitForLifecycleOutcome(context.Background(), ch, func() {}, noRowStore(), "d-1", "start", startTerminal)
	require.NoError(t, err)
}

func TestWaitForLifecycleOutcome_ErrorPhaseWithoutFailedRow(t *testing.T) {
	setLifecycleTimings(t, 0, 0, 20*time.Millisecond)
	ch := make(chan Event, 8)
	go func() {
		sendStatus(ch, "starting", "", nil)
		sendStatus(ch, "error", "", nil)
	}()

	err := waitForLifecycleOutcome(context.Background(), ch, func() {}, noRowStore(), "d-1", "start", startTerminal)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "agent entered error phase during start")
}

// A halted agent (the platform ended the run) fails a start or stop wait
// like the error phase, with its own message (ptone/scion#4853).
func TestWaitForLifecycleOutcome_HaltedPhaseFailsStart(t *testing.T) {
	setLifecycleTimings(t, 0, 0, 20*time.Millisecond)
	ch := make(chan Event, 8)
	go func() {
		sendStatus(ch, "starting", "", nil)
		sendStatus(ch, "halted", "", nil)
	}()

	err := waitForLifecycleOutcome(context.Background(), ch, func() {}, noRowStore(), "d-1", "start", isStartTerminal)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "agent entered halted phase during start")
}

func TestWaitForLifecycleOutcome_HaltedPhaseFailsStop(t *testing.T) {
	setLifecycleTimings(t, 0, 0, 20*time.Millisecond)
	ch := make(chan Event, 8)
	go func() {
		sendStatus(ch, "halted", "", nil)
	}()

	err := waitForLifecycleOutcome(context.Background(), ch, func() {}, noRowStore(), "d-1", "stop", isStopTerminal)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "agent entered halted phase during stop")
}

func TestWaitForLifecycleOutcome_HaltedPhaseWithFinishedRow(t *testing.T) {
	// The dispatch row has already finished: the halted phase is the
	// outcome at once, with no grace wait, as for the error phase.
	// A long grace and a short context: an outcome that fell back to the
	// grace wait would fail on the context instead of passing slowly.
	setLifecycleTimings(t, 0, 0, 30*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	ds := &fakeDispatchStore{dispatches: map[string]*store.BrokerDispatch{
		"d-1": {ID: "d-1", State: store.DispatchStateDone},
	}}
	ch := make(chan Event, 8)
	go func() {
		sendStatus(ch, "halted", "", nil)
	}()

	err := waitForLifecycleOutcome(ctx, ch, func() {}, ds, "d-1", "start", isStartTerminal)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "agent entered halted phase during start")
}

func TestWaitForLifecycleOutcome_HaltedPhaseWithFailedRow(t *testing.T) {
	// The executor failed the dispatch row: the row's own failure wins over
	// the halted phase, as for the error phase.
	// A long grace and a short context: an outcome that fell back to the
	// grace wait would fail on the context instead of passing slowly.
	setLifecycleTimings(t, 0, 0, 30*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	ds := &fakeDispatchStore{dispatches: map[string]*store.BrokerDispatch{
		"d-1": {ID: "d-1", State: store.DispatchStateFailed, Error: "broker refused the start"},
	}}
	ch := make(chan Event, 8)
	go func() {
		sendStatus(ch, "halted", "", nil)
	}()

	err := waitForLifecycleOutcome(ctx, ch, func() {}, ds, "d-1", "start", isStartTerminal)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "broker refused the start")
	assert.NotContains(t, err.Error(), "halted phase")
}

func TestWaitForLifecycleOutcome_RollingReset(t *testing.T) {
	// Interim status events keep the wait alive past one rolling window.
	setLifecycleTimings(t, 50*time.Millisecond, 0, 0)
	ch := make(chan Event, 64)
	go func() {
		for i := 0; i < 5; i++ {
			sendStatus(ch, "starting", "step", &AgentDetail{Message: "progress"})
			time.Sleep(20 * time.Millisecond)
		}
		sendStatus(ch, "running", "", nil)
	}()

	err := waitForLifecycleOutcome(context.Background(), ch, func() {}, noRowStore(), "d-1", "start", startTerminal)
	require.NoError(t, err)
}

func TestWaitForLifecycleOutcome_SilenceExpiry(t *testing.T) {
	setLifecycleTimings(t, 20*time.Millisecond, 0, 0)
	ch := make(chan Event, 4)

	err := waitForLifecycleOutcome(context.Background(), ch, func() {}, noRowStore(), "d-1", "start", startTerminal)
	assert.ErrorIs(t, err, ErrDispatchFailed)
}

func TestWaitForLifecycleOutcome_ClosedChannel(t *testing.T) {
	ch := make(chan Event, 4)
	close(ch)

	err := waitForLifecycleOutcome(context.Background(), ch, func() {}, noRowStore(), "d-1", "start", startTerminal)
	assert.ErrorIs(t, err, ErrDispatchFailed)
}

func TestWaitForLifecycleOutcome_ContextCancel(t *testing.T) {
	ch := make(chan Event, 4)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := waitForLifecycleOutcome(ctx, ch, func() {}, noRowStore(), "d-1", "start", startTerminal)
	assert.ErrorIs(t, err, context.Canceled)
}

func TestWaitForLifecycleOutcome_UnsubCalled(t *testing.T) {
	ch := make(chan Event, 4)
	var unsubCalled bool
	close(ch)

	_ = waitForLifecycleOutcome(context.Background(), ch, func() { unsubCalled = true }, noRowStore(), "d-1", "start", startTerminal)
	assert.True(t, unsubCalled, "unsub must be called on return")
}

func TestWaitForLifecycleOutcome_StopSuccessPhase(t *testing.T) {
	ch := make(chan Event, 4)
	go func() {
		sendStatus(ch, "stopped", "", nil)
	}()

	err := waitForLifecycleOutcome(context.Background(), ch, func() {}, noRowStore(), "d-1", "stop", stopTerminal)
	require.NoError(t, err)
}

// =========================================================================
// waitForDispatchDone tests (data-op completion path)
// =========================================================================

func TestWaitForDispatchDone_ReturnsOnDone(t *testing.T) {
	const dispatchID = "dispatch-1"
	ch := make(chan Event, 4)
	unsub := func() {}

	fs := &fakeDispatchStore{
		dispatches: map[string]*store.BrokerDispatch{
			dispatchID: {
				ID:     dispatchID,
				State:  store.DispatchStateDone,
				Result: `{"hasPrompt":true}`,
			},
		},
	}

	go func() {
		ch <- Event{Subject: "broker.dispatch." + dispatchID + ".done"}
	}()

	result, err := waitForDispatchDone(context.Background(), ch, unsub, fs, dispatchID)
	require.NoError(t, err)
	assert.Equal(t, store.DispatchStateDone, result.State)
	assert.Equal(t, `{"hasPrompt":true}`, result.Result)
}

func TestWaitForDispatchDone_ReturnsOnFailed(t *testing.T) {
	const dispatchID = "dispatch-2"
	ch := make(chan Event, 4)
	unsub := func() {}

	fs := &fakeDispatchStore{
		dispatches: map[string]*store.BrokerDispatch{
			dispatchID: {
				ID:    dispatchID,
				State: store.DispatchStateFailed,
				Error: "container crashed",
			},
		},
	}

	go func() {
		ch <- Event{Subject: "broker.dispatch." + dispatchID + ".done"}
	}()

	result, err := waitForDispatchDone(context.Background(), ch, unsub, fs, dispatchID)
	require.NoError(t, err)
	assert.Equal(t, store.DispatchStateFailed, result.State)
	assert.Equal(t, "container crashed", result.Error)
}

func TestWaitForDispatchDone_ChannelClose(t *testing.T) {
	const dispatchID = "dispatch-3"
	ch := make(chan Event, 4)
	unsub := func() {}

	fs := &fakeDispatchStore{dispatches: map[string]*store.BrokerDispatch{}}

	close(ch)

	_, err := waitForDispatchDone(context.Background(), ch, unsub, fs, dispatchID)
	assert.ErrorIs(t, err, ErrDispatchFailed)
}

func TestWaitForDispatchDone_ContextCancel(t *testing.T) {
	const dispatchID = "dispatch-4"
	ch := make(chan Event, 4)
	unsub := func() {}

	fs := &fakeDispatchStore{dispatches: map[string]*store.BrokerDispatch{}}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := waitForDispatchDone(ctx, ch, unsub, fs, dispatchID)
	assert.ErrorIs(t, err, context.Canceled)
}

func TestWaitForDispatchDone_TimeoutReread(t *testing.T) {
	// Verify that on timeout, the row is re-read and if done, returned.
	const dispatchID = "dispatch-5"
	ch := make(chan Event, 4)
	var unsubCalled bool
	unsub := func() { unsubCalled = true }

	fs := &fakeDispatchStore{
		dispatches: map[string]*store.BrokerDispatch{
			dispatchID: {
				ID:     dispatchID,
				State:  store.DispatchStateDone,
				Result: `{"success":true}`,
			},
		},
	}

	// Don't send any event — let it time out and re-read.
	// We can't easily override the 90s rolling timeout in a unit test,
	// so we test the channel-close path instead (above) and verify the
	// unsub is called on all paths.
	close(ch)
	_, _ = waitForDispatchDone(context.Background(), ch, unsub, fs, dispatchID)
	assert.True(t, unsubCalled, "unsub must be called on return")
}

// cancelOnReadStore is a dispatch store whose row read ends the caller's ctx
// and fails with its error, as a store read does when ctx is cancelled
// while it runs.
type cancelOnReadStore struct {
	*fakeDispatchStore
	cancel context.CancelFunc
}

func (c *cancelOnReadStore) GetBrokerDispatch(ctx context.Context, _ string) (*store.BrokerDispatch, error) {
	c.cancel()
	return nil, ctx.Err()
}

// A row read that fails because ctx ended returns ctx.Err(), not the
// timeout or error-phase error, whichever case made the read.
func TestWaitForLifecycleOutcome_RowReadCtxErrorReturnsCtxErr(t *testing.T) {
	t.Run("closed channel", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		st := &cancelOnReadStore{fakeDispatchStore: noRowStore(), cancel: cancel}
		ch := make(chan Event)
		close(ch)

		err := waitForLifecycleOutcome(ctx, ch, func() {}, st, "d-1", "start", startTerminal)
		assert.ErrorIs(t, err, context.Canceled)
		assert.NotErrorIs(t, err, ErrDispatchFailed)
	})

	t.Run("error phase", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		st := &cancelOnReadStore{fakeDispatchStore: noRowStore(), cancel: cancel}
		ch := make(chan Event, 1)
		sendStatus(ch, "error", "", nil)

		err := waitForLifecycleOutcome(ctx, ch, func() {}, st, "d-1", "start", startTerminal)
		assert.ErrorIs(t, err, context.Canceled)
	})

	t.Run("rolling window expiry", func(t *testing.T) {
		setLifecycleTimings(t, 20*time.Millisecond, time.Hour, 0)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		st := &cancelOnReadStore{fakeDispatchStore: noRowStore(), cancel: cancel}

		err := waitForLifecycleOutcome(ctx, make(chan Event), func() {}, st, "d-1", "start", startTerminal)
		assert.ErrorIs(t, err, context.Canceled)
		assert.NotErrorIs(t, err, ErrDispatchFailed)
	})
}

// =========================================================================
// waitForLifecycleResult tests (ptone/scion#6837)
// =========================================================================

type syncDispatchStore struct {
	*fakeDispatchStore
	mu sync.RWMutex
}

func newSyncDispatchStore(rows map[string]*store.BrokerDispatch) *syncDispatchStore {
	return &syncDispatchStore{fakeDispatchStore: &fakeDispatchStore{dispatches: rows}}
}

func (s *syncDispatchStore) GetBrokerDispatch(_ context.Context, id string) (*store.BrokerDispatch, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	d, ok := s.dispatches[id]
	if !ok {
		return nil, store.ErrNotFound
	}
	cp := *d
	return &cp, nil
}

func (s *syncDispatchStore) setRow(id string, d *store.BrokerDispatch) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dispatches[id] = d
}

func setLifecycleResultSettleTimings(t *testing.T, grace, poll time.Duration) {
	t.Helper()
	origGrace := lifecycleResultSettleGrace
	origPoll := lifecycleResultSettlePollInterval
	lifecycleResultSettleGrace = grace
	lifecycleResultSettlePollInterval = poll
	t.Cleanup(func() {
		lifecycleResultSettleGrace = origGrace
		lifecycleResultSettlePollInterval = origPoll
	})
}

func TestWaitForLifecycleResult_AlreadyDone(t *testing.T) {
	setLifecycleResultSettleTimings(t, 30*time.Second, 10*time.Second)
	want := LifecycleDispatchResult{
		Warnings:        []string{"secret A skipped"},
		ContainerStatus: "running",
	}
	st := newSyncDispatchStore(map[string]*store.BrokerDispatch{
		"d-1": {ID: "d-1", State: store.DispatchStateDone, Result: marshalLifecycleResult(want)},
	})

	start := time.Now()
	got := waitForLifecycleResult(context.Background(), make(chan Event), st, "d-1")
	assert.Equal(t, want, got)
	assert.Less(t, time.Since(start), time.Second, "already-settled row should return immediately")
}

func TestWaitForLifecycleResult_SettlesViaDoneEvent(t *testing.T) {
	setLifecycleResultSettleTimings(t, 5*time.Second, 2*time.Second)
	want := LifecycleDispatchResult{
		Warnings:        []string{"owner warning"},
		ContainerStatus: "running",
	}
	st := newSyncDispatchStore(map[string]*store.BrokerDispatch{
		"d-1": {ID: "d-1", State: store.DispatchStateInProgress},
	})
	ch := make(chan Event, 4)

	go func() {
		// Unrelated status events should be ignored without aborting the wait.
		sendStatus(ch, "running", "", nil)
		time.Sleep(25 * time.Millisecond)
		st.setRow("d-1", &store.BrokerDispatch{
			ID:     "d-1",
			State:  store.DispatchStateDone,
			Result: marshalLifecycleResult(want),
		})
		ch <- Event{Subject: "broker.dispatch.d-1.done"}
	}()

	got := waitForLifecycleResult(context.Background(), ch, st, "d-1")
	assert.Equal(t, want, got)
}

func TestWaitForLifecycleResult_SettlesViaPollWhenEventMissed(t *testing.T) {
	setLifecycleResultSettleTimings(t, 2*time.Second, 15*time.Millisecond)
	want := LifecycleDispatchResult{Warnings: []string{"polled warning"}}
	st := newSyncDispatchStore(map[string]*store.BrokerDispatch{
		"d-1": {ID: "d-1", State: store.DispatchStateInProgress},
	})
	ch := make(chan Event, 4)

	go func() {
		time.Sleep(30 * time.Millisecond)
		st.setRow("d-1", &store.BrokerDispatch{
			ID:     "d-1",
			State:  store.DispatchStateDone,
			Result: marshalLifecycleResult(want),
		})
	}()

	got := waitForLifecycleResult(context.Background(), ch, st, "d-1")
	assert.Equal(t, want, got)
}

func TestWaitForLifecycleResult_GraceExpires(t *testing.T) {
	setLifecycleResultSettleTimings(t, 40*time.Millisecond, 10*time.Millisecond)
	st := newSyncDispatchStore(map[string]*store.BrokerDispatch{
		"d-1": {ID: "d-1", State: store.DispatchStateInProgress},
	})

	start := time.Now()
	got := waitForLifecycleResult(context.Background(), make(chan Event), st, "d-1")
	assert.Equal(t, LifecycleDispatchResult{}, got)
	assert.Less(t, time.Since(start), time.Second, "must return promptly after grace expires")
}

func TestWaitForLifecycleResult_ContextCanceled(t *testing.T) {
	setLifecycleResultSettleTimings(t, 30*time.Second, 10*time.Second)
	st := newSyncDispatchStore(map[string]*store.BrokerDispatch{
		"d-1": {ID: "d-1", State: store.DispatchStateInProgress},
	})
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(25 * time.Millisecond)
		cancel()
	}()

	start := time.Now()
	got := waitForLifecycleResult(ctx, make(chan Event), st, "d-1")
	assert.Equal(t, LifecycleDispatchResult{}, got)
	assert.Less(t, time.Since(start), time.Second, "must respect context cancellation without waiting out grace")
}

func TestWaitForLifecycleResult_FailedRowReturnsImmediately(t *testing.T) {
	setLifecycleResultSettleTimings(t, 30*time.Second, 10*time.Second)
	st := newSyncDispatchStore(map[string]*store.BrokerDispatch{
		"d-1": {ID: "d-1", State: store.DispatchStateFailed, Error: "boom"},
	})

	start := time.Now()
	got := waitForLifecycleResult(context.Background(), make(chan Event), st, "d-1")
	assert.Equal(t, LifecycleDispatchResult{}, got)
	assert.Less(t, time.Since(start), time.Second, "terminal failed row should return immediately")
}
