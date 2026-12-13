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

package trigger_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/durablequeue"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type repeatedErrorCall struct {
	triggerID string
	eventID   string
	fireID    string
}

type repeatedErrorCaptureCore struct {
	*fakeCore
	preFireRefusalFn func(ctx context.Context, tr *store.Trigger, act store.TriggerAction, ev *hubfire.FireEvent) (string, string, bool)
	errMu            sync.Mutex
	errCalls         []repeatedErrorCall
}

var (
	_ trigger.RepeatedErrorPolicy = (*repeatedErrorCaptureCore)(nil)
	_ trigger.PreFireRefuser      = (*repeatedErrorCaptureCore)(nil)
)

func (c *repeatedErrorCaptureCore) PreFireRefusal(ctx context.Context, tr *store.Trigger, act store.TriggerAction, ev *hubfire.FireEvent) (string, string, bool) {
	if c.preFireRefusalFn != nil {
		return c.preFireRefusalFn(ctx, tr, act, ev)
	}
	return "", "", false
}

func (c *repeatedErrorCaptureCore) AfterErrorOutcome(_ context.Context, triggerID, eventID, fireID string) {
	c.errMu.Lock()
	defer c.errMu.Unlock()
	c.errCalls = append(c.errCalls, repeatedErrorCall{
		triggerID: triggerID,
		eventID:   eventID,
		fireID:    fireID,
	})
}

func (c *repeatedErrorCaptureCore) takeErrCalls() []repeatedErrorCall {
	c.errMu.Lock()
	defer c.errMu.Unlock()
	out := append([]repeatedErrorCall(nil), c.errCalls...)
	c.errCalls = nil
	return out
}

type flushErrorTriggerStore struct {
	*memTriggerStore
	flushErr            error
	beforeCoalesceClaim func()
}

func (s *flushErrorTriggerStore) FlushTriggerEventCounters(ctx context.Context, triggerID, eventID string, firedAt time.Time, status, errMsg string, opts ...store.FireCounterOption) error {
	if s.flushErr != nil {
		return s.flushErr
	}
	return s.memTriggerStore.FlushTriggerEventCounters(ctx, triggerID, eventID, firedAt, status, errMsg, opts...)
}

func (s *flushErrorTriggerStore) ClaimTriggerFireCoalescing(ctx context.Context, fire *store.TriggerFire, coalesceError string, now, notBefore time.Time) (bool, bool, []store.TriggerFire, *store.TriggerFire, error) {
	if s.beforeCoalesceClaim != nil {
		fn := s.beforeCoalesceClaim
		s.beforeCoalesceClaim = nil
		fn()
	}
	return s.memTriggerStore.ClaimTriggerFireCoalescing(ctx, fire, coalesceError, now, notBefore)
}

func TestDispatcher_RepeatedErrorPolicySeam(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)

	projID := uuid.NewString()
	epID := uuid.NewString()
	trID := uuid.NewString()

	baseStore := newMemTriggerStore()
	st := &flushErrorTriggerStore{memTriggerStore: baseStore}
	tr := &store.Trigger{
		ID:            trID,
		ProjectID:     projID,
		Name:          "seam-test",
		SourceKind:    store.TriggerSourceKindWebhook,
		SourceID:      epID,
		MatchTypes:    []string{"webhook.received"},
		ActionType:    store.TriggerActionMessage,
		ActionPayload: `{"agentId":"ag-1","message":"hi"}`,
		Status:        store.TriggerStatusActive,
	}
	require.NoError(t, baseStore.CreateTrigger(ctx, tr))

	var nextOutcome hubfire.FireOutcome
	fc := &fakeCore{}
	fc.enabled.Store(true)
	fc.fireFn = func(_ context.Context, _ hubfire.FireRequest) hubfire.FireOutcome {
		return nextOutcome
	}
	core := &repeatedErrorCaptureCore{fakeCore: fc}

	disp, err := trigger.NewDispatcher(trigger.DispatcherConfig{
		Core:  core,
		Store: st,
		Now:   func() time.Time { return now },
	})
	require.NoError(t, err)

	dispatchOne := func(out hubfire.FireOutcome) string {
		t.Helper()
		nextOutcome = out
		evID := uuid.NewString()
		require.NoError(t, baseStore.CreateTriggerEvent(ctx, &store.TriggerEvent{
			ID:         evID,
			ProjectID:  projID,
			SourceKind: store.TriggerSourceKindWebhook,
			SourceID:   epID,
			Type:       "webhook.received",
			Subject:    "s1",
			DedupKey:   evID,
			OccurredAt: now,
			ReceivedAt: now,
			Status:     store.TriggerEventStatusPending,
		}))
		payload, mErr := json.Marshal(trigger.EventQueuePayload{Version: trigger.EventQueuePayloadVersion, EventID: evID})
		require.NoError(t, mErr)
		res := disp.HandleItem(ctx, durablequeue.Item{Payload: payload, Attempts: 1}, nil)
		require.True(t, res.Done)
		return evID
	}

	// 1. Failed outcome invokes RepeatedErrorPolicy with IDs.
	evFail := dispatchOne(hubfire.FireOutcome{Status: hubfire.FireStatusFailed, Error: "boom"})
	calls := core.takeErrCalls()
	require.Len(t, calls, 1)
	assert.Equal(t, trID, calls[0].triggerID)
	assert.Equal(t, evFail, calls[0].eventID)
	assert.NotEmpty(t, calls[0].fireID)

	// 2. Refused outcome invokes RepeatedErrorPolicy with IDs.
	evRefused := dispatchOne(hubfire.FireOutcome{Status: hubfire.FireStatusRefused, Error: "denied"})
	calls = core.takeErrCalls()
	require.Len(t, calls, 1)
	assert.Equal(t, trID, calls[0].triggerID)
	assert.Equal(t, evRefused, calls[0].eventID)
	assert.NotEmpty(t, calls[0].fireID)

	// 3. Fired and skipped outcomes do NOT invoke RepeatedErrorPolicy.
	dispatchOne(hubfire.FireOutcome{Status: hubfire.FireStatusFired})
	dispatchOne(hubfire.FireOutcome{Status: hubfire.FireStatusSkipped, Error: "target offline"})
	assert.Empty(t, core.takeErrCalls())

	// 4. Expired waiting fire via HandleFireRetryItem does NOT invoke RepeatedErrorPolicy.
	waitFireID := uuid.NewString()
	waitUntil := now.Add(-time.Minute)
	wf := &store.TriggerFire{
		ID:          waitFireID,
		ProjectID:   projID,
		TriggerID:   trID,
		EventID:     evFail,
		Subject:     "s1",
		ActionType:  store.TriggerActionMessage,
		ActionIndex: 0,
		Status:      store.TriggerFireStatusWaiting,
		WaitUntil:   &waitUntil,
		Attempts:    1,
	}
	baseStore.fires[waitFireID] = wf
	baseStore.byFireID[waitFireID] = wf
	retryPayload, err := json.Marshal(trigger.FireRetryQueuePayload{Version: trigger.FireRetryQueuePayloadVersion, FireID: waitFireID})
	require.NoError(t, err)
	retryRes := disp.HandleFireRetryItem(ctx, durablequeue.Item{Payload: retryPayload, Attempts: 1}, nil)
	require.True(t, retryRes.Done)
	assert.Empty(t, core.takeErrCalls(), "expired waiting fire must not invoke RepeatedErrorPolicy")

	// 5. Flush error suppresses RepeatedErrorPolicy (never called when flush failed).
	st.flushErr = errors.New("db unavailable")
	dispatchOne(hubfire.FireOutcome{Status: hubfire.FireStatusFailed, Error: "boom"})
	st.flushErr = nil
	assert.Empty(t, core.takeErrCalls(), "failed flush must not invoke RepeatedErrorPolicy")
}

// TestDispatcher_RefusalClassification verifies ptone/scion#8587 P2 refused
// outcome classification (count_trigger_health_only):
//   - ErrFireStaleEvent (stale replay) is neutral: skips RepeatedErrorPolicy
//     and leaves consecutive_error_count unchanged (while still recording
//     fire_count, error_count, and last_fire_*).
//   - PreFireRefusal (bot-sender refusal) is neutral: skips RepeatedErrorPolicy
//     and leaves consecutive_error_count unchanged.
//   - Source-unauthorized refusal (cand.SourceRefused -> ErrFireSourceAssociationUnauthorized)
//     is a trigger-health refusal: invokes RepeatedErrorPolicy and advances
//     consecutive_error_count.
//   - Target-standing refusal (FireStatusRefused from Core.Fire) is a
//     trigger-health refusal: invokes RepeatedErrorPolicy and advances
//     consecutive_error_count.
func TestDispatcher_RefusalClassification(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)

	const testSourceKind = "test-replay-auth-src"
	trigger.RegisterTestSourceKind(t, testSourceKind, trigger.SourceKindPolicy{
		RequiresAssociationAuth: true,
		MatchesAnySourceID:      true,
		ReplayProtected:         true,
	})

	projID := uuid.NewString()
	srcID := "src-1"
	trID := uuid.NewString()

	baseStore := newMemTriggerStore()
	tr := &store.Trigger{
		ID:            trID,
		ProjectID:     projID,
		Name:          "classification-test",
		SourceKind:    testSourceKind,
		SourceID:      srcID,
		MatchTypes:    []string{"test.event"},
		ActionType:    store.TriggerActionDispatchAgent,
		ActionPayload: `{"agentName":"ag-1","template":"default"}`,
		Status:        store.TriggerStatusActive,
	}
	require.NoError(t, baseStore.CreateTrigger(ctx, tr))

	fc := &fakeCore{}
	fc.enabled.Store(true)
	core := &repeatedErrorCaptureCore{fakeCore: fc}

	disp, err := trigger.NewDispatcher(trigger.DispatcherConfig{
		Core:  core,
		Store: baseStore,
		Now:   func() time.Time { return now },
	})
	require.NoError(t, err)

	dispatchWithAttrs := func(attrs map[string]string) string {
		t.Helper()
		evID := uuid.NewString()
		require.NoError(t, baseStore.CreateTriggerEvent(ctx, &store.TriggerEvent{
			ID:         evID,
			ProjectID:  projID,
			SourceKind: testSourceKind,
			SourceID:   srcID,
			Type:       "test.event",
			Subject:    "s1",
			DedupKey:   evID,
			Attributes: attrs,
			OccurredAt: now,
			ReceivedAt: now,
			Status:     store.TriggerEventStatusPending,
		}))
		payload, mErr := json.Marshal(trigger.EventQueuePayload{Version: trigger.EventQueuePayloadVersion, EventID: evID})
		require.NoError(t, mErr)
		res := disp.HandleItem(ctx, durablequeue.Item{Payload: payload, Attempts: 1}, nil)
		require.True(t, res.Done)
		return evID
	}

	// 1. ErrFireStaleEvent (stale replay on replay-protected source): neutral.
	dispatchWithAttrs(map[string]string{"stale": "true"})
	assert.Empty(t, core.takeErrCalls(), "ErrFireStaleEvent must skip RepeatedErrorPolicy")
	got, err := baseStore.GetTrigger(ctx, trID)
	require.NoError(t, err)
	assert.Equal(t, 1, got.FireCount)
	assert.Equal(t, 1, got.ErrorCount)
	assert.Equal(t, 0, got.ConsecutiveErrorCount, "ErrFireStaleEvent must leave consecutive_error_count unchanged")
	assert.Equal(t, store.TriggerFireStatusRefused, got.LastFireStatus)
	assert.Equal(t, trigger.ErrFireStaleEvent, got.LastFireError)

	// 2. PreFireRefusal (bot-sender refusal): neutral.
	core.preFireRefusalFn = func(_ context.Context, _ *store.Trigger, _ store.TriggerAction, _ *hubfire.FireEvent) (string, string, bool) {
		return "bot sender refused", "bot_sender_refused", true
	}
	dispatchWithAttrs(nil)
	core.preFireRefusalFn = nil
	assert.Empty(t, core.takeErrCalls(), "PreFireRefusal bot-sender must skip RepeatedErrorPolicy")
	got, err = baseStore.GetTrigger(ctx, trID)
	require.NoError(t, err)
	assert.Equal(t, 2, got.FireCount)
	assert.Equal(t, 2, got.ErrorCount)
	assert.Equal(t, 0, got.ConsecutiveErrorCount, "PreFireRefusal bot-sender must leave consecutive_error_count unchanged")
	assert.Equal(t, store.TriggerFireStatusRefused, got.LastFireStatus)

	// 3. Source-unauthorized refusal (cand.SourceRefused -> ErrFireSourceAssociationUnauthorized): counts.
	fc.authorizeSourceFn = func(_ context.Context, _ *store.TriggerEvent) (bool, error) {
		return false, nil
	}
	evUnauthID := dispatchWithAttrs(nil)
	fc.authorizeSourceFn = nil

	calls := core.takeErrCalls()
	require.Len(t, calls, 1, "source-unauthorized refusal (cand.SourceRefused) must invoke RepeatedErrorPolicy")
	assert.Equal(t, trID, calls[0].triggerID)
	assert.Equal(t, evUnauthID, calls[0].eventID)
	assert.NotEmpty(t, calls[0].fireID)
	got, err = baseStore.GetTrigger(ctx, trID)
	require.NoError(t, err)
	assert.Equal(t, 1, got.ConsecutiveErrorCount, "source-unauthorized refusal must advance consecutive_error_count")

	// 4. Target-standing refusal (Core.Fire returns FireStatusRefused): counts.
	fc.fireFn = func(_ context.Context, _ hubfire.FireRequest) hubfire.FireOutcome {
		return hubfire.FireOutcome{Status: hubfire.FireStatusRefused, Error: "target agent deleted"}
	}
	evTargetRefused := dispatchWithAttrs(nil)
	calls = core.takeErrCalls()
	require.Len(t, calls, 1, "target-standing refusal must invoke RepeatedErrorPolicy")
	assert.Equal(t, trID, calls[0].triggerID)
	assert.Equal(t, evTargetRefused, calls[0].eventID)
	assert.NotEmpty(t, calls[0].fireID)
	got, err = baseStore.GetTrigger(ctx, trID)
	require.NoError(t, err)
	assert.Equal(t, 2, got.ConsecutiveErrorCount, "target-standing refusal must advance consecutive_error_count")
}

// TestDispatcher_NeutralRefusalRedelivery verifies crash-recovery redelivery
// (!claimedDirect) when a neutral pre-fire refusal was recorded in pass 1 but
// FlushTriggerEventCounters failed before committing:
//   - (a) both ErrFireStaleEvent and PreFireRefusal stay neutral on pass 2
//     (ConsecutiveErrorCount == 0, ErrorCount == 1, no RepeatedErrorPolicy call);
//   - (b) redelivered neutral refusal + passive fired sibling stays neutral;
//   - (c) redelivered neutral refusal + counting sibling error (same-pass or
//     unflushed) counts (K -> K+1) and invokes RepeatedErrorPolicy.
func TestDispatcher_NeutralRefusalRedelivery(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)

	const testSourceKind = "test-neutral-redelivery-src"
	trigger.RegisterTestSourceKind(t, testSourceKind, trigger.SourceKindPolicy{
		MatchesAnySourceID: true,
		ReplayProtected:    true,
	})

	newHarness := func(t *testing.T, actions []store.TriggerAction, initialConsec int) (*memTriggerStore, *flushErrorTriggerStore, *repeatedErrorCaptureCore, *trigger.Dispatcher, string, string) {
		t.Helper()
		projID := uuid.NewString()
		srcID := "src-1"
		trID := uuid.NewString()

		baseStore := newMemTriggerStore()
		st := &flushErrorTriggerStore{memTriggerStore: baseStore}
		tr := &store.Trigger{
			ID:                    trID,
			ProjectID:             projID,
			Name:                  "redelivery-test",
			SourceKind:            testSourceKind,
			SourceID:              srcID,
			MatchTypes:            []string{"test.event"},
			Status:                store.TriggerStatusActive,
			ConsecutiveErrorCount: initialConsec,
		}
		if initialConsec > 0 {
			since := now.Add(-time.Minute)
			tr.ConsecutiveErrorSince = &since
		}
		if len(actions) == 1 {
			tr.ActionType = actions[0].Type
			tr.ActionPayload = actions[0].Payload
		} else {
			tr.Actions = actions
		}
		require.NoError(t, baseStore.CreateTrigger(ctx, tr))

		fc := &fakeCore{}
		fc.enabled.Store(true)
		core := &repeatedErrorCaptureCore{fakeCore: fc}

		disp, err := trigger.NewDispatcher(trigger.DispatcherConfig{
			Core:  core,
			Store: st,
			Now:   func() time.Time { return now },
		})
		require.NoError(t, err)
		return baseStore, st, core, disp, projID, trID
	}

	makeEvent := func(t *testing.T, baseStore *memTriggerStore, projID string, attrs map[string]string) (string, []byte) {
		t.Helper()
		evID := uuid.NewString()
		require.NoError(t, baseStore.CreateTriggerEvent(ctx, &store.TriggerEvent{
			ID:         evID,
			ProjectID:  projID,
			SourceKind: testSourceKind,
			SourceID:   "src-1",
			Type:       "test.event",
			Subject:    "s1",
			DedupKey:   evID,
			Attributes: attrs,
			OccurredAt: now,
			ReceivedAt: now,
			Status:     store.TriggerEventStatusPending,
		}))
		payload, err := json.Marshal(trigger.EventQueuePayload{Version: trigger.EventQueuePayloadVersion, EventID: evID})
		require.NoError(t, err)
		return evID, payload
	}

	guardedAction := store.TriggerAction{
		Type:    store.TriggerActionDispatchAgent,
		Payload: `{"agentName":"ag-1","template":"default"}`,
	}
	passiveAction := store.TriggerAction{
		Type:    store.TriggerActionMessage,
		Payload: `{"agentId":"ag-1","message":"hi"}`,
	}

	t.Run("a_ErrFireStaleEvent_redelivery_stays_neutral", func(t *testing.T) {
		baseStore, st, core, disp, projID, trID := newHarness(t, []store.TriggerAction{guardedAction}, 0)
		evID, payload := makeEvent(t, baseStore, projID, map[string]string{"stale": "true"})

		// Pass 1: ClaimTriggerFire persists refused, counter_flushed=false; flush fails.
		st.flushErr = errors.New("transient flush error")
		res1 := disp.HandleItem(ctx, durablequeue.Item{Payload: payload, Attempts: 1}, nil)
		require.True(t, res1.Done)
		assert.Empty(t, core.takeErrCalls())

		// Simulate crash/retry before MarkTriggerEventProcessed commits so durablequeue redelivers.
		baseStore.mu.Lock()
		baseStore.events[evID].Status = store.TriggerEventStatusPending
		baseStore.mu.Unlock()

		// Pass 2: redelivery hits !claimedDirect and flushes the prior neutral refusal.
		st.flushErr = nil
		res2 := disp.HandleItem(ctx, durablequeue.Item{Payload: payload, Attempts: 2}, nil)
		require.True(t, res2.Done)

		assert.Empty(t, core.takeErrCalls(), "redelivered ErrFireStaleEvent must not invoke RepeatedErrorPolicy")
		got, err := baseStore.GetTrigger(ctx, trID)
		require.NoError(t, err)
		assert.Equal(t, 0, got.ConsecutiveErrorCount, "redelivered ErrFireStaleEvent must keep ConsecutiveErrorCount at 0")
		assert.Equal(t, 1, got.ErrorCount, "ErrorCount must still record the refused fire once")
		assert.Equal(t, 1, got.FireCount)
	})

	t.Run("a_PreFireRefusal_redelivery_stays_neutral", func(t *testing.T) {
		baseStore, st, core, disp, projID, trID := newHarness(t, []store.TriggerAction{guardedAction}, 0)
		core.preFireRefusalFn = func(_ context.Context, _ *store.Trigger, _ store.TriggerAction, _ *hubfire.FireEvent) (string, string, bool) {
			return "bot sender refused", "bot_sender_refused", true
		}
		evID, payload := makeEvent(t, baseStore, projID, nil)

		// Pass 1: ClaimTriggerFire persists refused, counter_flushed=false; flush fails.
		st.flushErr = errors.New("transient flush error")
		res1 := disp.HandleItem(ctx, durablequeue.Item{Payload: payload, Attempts: 1}, nil)
		require.True(t, res1.Done)
		assert.Empty(t, core.takeErrCalls())

		// Simulate crash/retry before MarkTriggerEventProcessed commits so durablequeue redelivers.
		baseStore.mu.Lock()
		baseStore.events[evID].Status = store.TriggerEventStatusPending
		baseStore.mu.Unlock()

		// Pass 2: redelivery hits !claimedDirect and flushes the prior neutral refusal.
		st.flushErr = nil
		res2 := disp.HandleItem(ctx, durablequeue.Item{Payload: payload, Attempts: 2}, nil)
		require.True(t, res2.Done)

		assert.Empty(t, core.takeErrCalls(), "redelivered PreFireRefusal must not invoke RepeatedErrorPolicy")
		got, err := baseStore.GetTrigger(ctx, trID)
		require.NoError(t, err)
		assert.Equal(t, 0, got.ConsecutiveErrorCount, "redelivered PreFireRefusal must keep ConsecutiveErrorCount at 0")
		assert.Equal(t, 1, got.ErrorCount, "ErrorCount must still record the refused fire once")
		assert.Equal(t, 1, got.FireCount)
	})

	t.Run("b_redelivered_neutral_refusal_with_passive_fired_sibling_stays_neutral", func(t *testing.T) {
		baseStore, st, core, disp, projID, trID := newHarness(t, []store.TriggerAction{guardedAction, passiveAction}, 2)
		core.fireFn = func(_ context.Context, _ hubfire.FireRequest) hubfire.FireOutcome {
			return hubfire.FireOutcome{Status: hubfire.FireStatusFired}
		}
		_, payload := makeEvent(t, baseStore, projID, map[string]string{"stale": "true"})

		// Pass 1: Action 0 records stale refusal (counter_flushed=false); before Action 1 claims,
		// lease is lost and flushTrigCounters fails with flushErr.
		st.flushErr = errors.New("transient flush error")
		lostLease := &funcLease{renewFn: func(context.Context) (bool, error) { return false, nil }}
		res1 := disp.HandleItem(ctx, durablequeue.Item{Payload: payload, Attempts: 1}, lostLease)
		require.False(t, res1.Done)
		assert.Empty(t, core.takeErrCalls())

		// Pass 2: Action 0 hits !claimedDirect (hasUnflushedNeutral=true) and Action 1 fires
		// (trigAggStatus="fired"). The combined flush must remain neutral (neither incrementing
		// nor resetting the existing K=2 run).
		st.flushErr = nil
		res2 := disp.HandleItem(ctx, durablequeue.Item{Payload: payload, Attempts: 2}, nil)
		require.True(t, res2.Done)

		assert.Empty(t, core.takeErrCalls(), "redelivered neutral refusal + passive fired sibling must not invoke RepeatedErrorPolicy")
		got, err := baseStore.GetTrigger(ctx, trID)
		require.NoError(t, err)
		assert.Equal(t, 2, got.ConsecutiveErrorCount, "ConsecutiveErrorCount must stay unchanged at K=2")
		assert.Equal(t, 1, got.ErrorCount)
	})

	t.Run("c_redelivered_neutral_refusal_with_same_pass_counting_sibling_counts", func(t *testing.T) {
		const k = 2
		baseStore, st, core, disp, projID, trID := newHarness(t, []store.TriggerAction{guardedAction, passiveAction}, k)
		core.fireFn = func(_ context.Context, _ hubfire.FireRequest) hubfire.FireOutcome {
			return hubfire.FireOutcome{Status: hubfire.FireStatusFailed, Error: "sibling boom"}
		}
		evID, payload := makeEvent(t, baseStore, projID, map[string]string{"stale": "true"})

		// Pass 1: Action 0 records stale refusal (counter_flushed=false); lease is lost before
		// Action 1 claims and flush fails.
		st.flushErr = errors.New("transient flush error")
		lostLease := &funcLease{renewFn: func(context.Context) (bool, error) { return false, nil }}
		res1 := disp.HandleItem(ctx, durablequeue.Item{Payload: payload, Attempts: 1}, lostLease)
		require.False(t, res1.Done)
		assert.Empty(t, core.takeErrCalls())

		// Pass 2: Action 0 hits !claimedDirect (hasUnflushedNeutral=true), Action 1 fails
		// (hasNonNeutralConsec=true). Counting sibling must not be masked.
		st.flushErr = nil
		res2 := disp.HandleItem(ctx, durablequeue.Item{Payload: payload, Attempts: 2}, nil)
		require.True(t, res2.Done)

		calls := core.takeErrCalls()
		require.Len(t, calls, 1, "counting sibling error must invoke RepeatedErrorPolicy")
		assert.Equal(t, trID, calls[0].triggerID)
		assert.Equal(t, evID, calls[0].eventID)
		assert.NotEmpty(t, calls[0].fireID)

		got, err := baseStore.GetTrigger(ctx, trID)
		require.NoError(t, err)
		assert.Equal(t, k+1, got.ConsecutiveErrorCount, "counting sibling error must advance ConsecutiveErrorCount to K+1")
		assert.Equal(t, 1, got.ErrorCount)
	})

	t.Run("c_redelivered_neutral_refusal_with_unflushed_counting_sibling_counts", func(t *testing.T) {
		const k = 2
		baseStore, st, core, disp, projID, trID := newHarness(t, []store.TriggerAction{guardedAction, passiveAction}, k)
		core.fireFn = func(_ context.Context, _ hubfire.FireRequest) hubfire.FireOutcome {
			return hubfire.FireOutcome{Status: hubfire.FireStatusFailed, Error: "sibling boom"}
		}
		evID, payload := makeEvent(t, baseStore, projID, map[string]string{"stale": "true"})

		// Pass 1: Both Action 0 (neutral refusal) and Action 1 (counting failed) persist
		// counter_flushed=false rows; FlushTriggerEventCounters fails.
		st.flushErr = errors.New("transient flush error")
		res1 := disp.HandleItem(ctx, durablequeue.Item{Payload: payload, Attempts: 1}, nil)
		require.True(t, res1.Done)
		assert.Empty(t, core.takeErrCalls())

		// Simulate crash/retry before MarkTriggerEventProcessed commits so durablequeue redelivers.
		baseStore.mu.Lock()
		baseStore.events[evID].Status = store.TriggerEventStatusPending
		baseStore.mu.Unlock()

		// Pass 2: Both actions hit !claimedDirect / notePriorTerminal (hasUnflushedNeutral=true
		// AND unflushedErrStatus="failed"). Unflushed counting sibling must not be masked.
		st.flushErr = nil
		res2 := disp.HandleItem(ctx, durablequeue.Item{Payload: payload, Attempts: 2}, nil)
		require.True(t, res2.Done)

		calls := core.takeErrCalls()
		require.Len(t, calls, 1, "unflushed counting sibling error must invoke RepeatedErrorPolicy")
		assert.Equal(t, trID, calls[0].triggerID)
		assert.Equal(t, evID, calls[0].eventID)
		assert.NotEmpty(t, calls[0].fireID)

		got, err := baseStore.GetTrigger(ctx, trID)
		require.NoError(t, err)
		assert.Equal(t, k+1, got.ConsecutiveErrorCount, "unflushed counting sibling error must advance ConsecutiveErrorCount to K+1")
		assert.Equal(t, 1, got.ErrorCount)
	})

	t.Run("d_coalescing_claim_redelivered_neutral_refusal_with_unflushed_counting_sibling_counts", func(t *testing.T) {
		const k = 2
		curNow := now
		projID := uuid.NewString()
		trID := uuid.NewString()

		baseStore := newMemTriggerStore()
		st := &flushErrorTriggerStore{memTriggerStore: baseStore}
		since := curNow.Add(-time.Minute)
		require.NoError(t, baseStore.CreateTrigger(ctx, &store.Trigger{
			ID:                    trID,
			ProjectID:             projID,
			Name:                  "redelivery-coalesce-claim",
			SourceKind:            testSourceKind,
			SourceID:              "src-1",
			MatchTypes:            []string{"test.event"},
			Actions:               []store.TriggerAction{guardedAction, passiveAction},
			CoalesceWindowSeconds: 30,
			Status:                store.TriggerStatusActive,
			ConsecutiveErrorCount: k,
			ConsecutiveErrorSince: &since,
		}))

		fc := &fakeCore{}
		fc.enabled.Store(true)
		core := &repeatedErrorCaptureCore{fakeCore: fc}
		core.fireFn = func(_ context.Context, _ hubfire.FireRequest) hubfire.FireOutcome {
			return hubfire.FireOutcome{Status: hubfire.FireStatusFailed, Error: "sibling boom"}
		}
		disp, err := trigger.NewDispatcher(trigger.DispatcherConfig{
			Core:  core,
			Store: st,
			Now:   func() time.Time { return curNow },
		})
		require.NoError(t, err)

		evID, payload := makeEvent(t, baseStore, projID, map[string]string{"stale": "true"})

		// Pass 1: Action 0 records neutral refusal (counter_flushed=false); Action 1 inserts
		// a coalescing row; FlushTriggerEventCounters fails.
		st.flushErr = errors.New("transient flush error")
		res1 := disp.HandleItem(ctx, durablequeue.Item{Payload: payload, Attempts: 1}, nil)
		require.False(t, res1.Done)
		assert.Empty(t, core.takeErrCalls())

		// Pass 2 (after coalesce window): Action 0 hits !claimedDirect; Action 1 promotes and
		// fails (status=failed, counter_flushed=false); FlushTriggerEventCounters fails.
		curNow = curNow.Add(31 * time.Second)
		res2 := disp.HandleItem(ctx, durablequeue.Item{Payload: payload, Attempts: 2}, nil)
		require.True(t, res2.Done)
		assert.Empty(t, core.takeErrCalls())

		// Locate Action 1's unflushed failed fire row and reset event to pending for redelivery.
		var action1FireID string
		baseStore.mu.Lock()
		for _, f := range baseStore.byFireID {
			if f.EventID == evID && f.TriggerID == trID && f.ActionIndex == 1 {
				action1FireID = f.ID
				require.Equal(t, store.TriggerFireStatusFailed, f.Status)
				require.False(t, f.CounterFlushed)
			}
		}
		baseStore.events[evID].Status = store.TriggerEventStatusPending
		baseStore.mu.Unlock()
		require.NotEmpty(t, action1FireID)

		// Pass 3: redelivery hits !claimedDirect on Action 0 (hasUnflushedNeutral=true) and
		// !claimed on Action 1 via ClaimTriggerFireCoalescing (CoalesceWindowSeconds > 0).
		// Unflushed counting sibling must not be masked.
		st.flushErr = nil
		res3 := disp.HandleItem(ctx, durablequeue.Item{Payload: payload, Attempts: 3}, nil)
		require.True(t, res3.Done)

		calls := core.takeErrCalls()
		require.Len(t, calls, 1, "unflushed counting sibling on coalescing claim path must invoke RepeatedErrorPolicy")
		assert.Equal(t, trID, calls[0].triggerID)
		assert.Equal(t, evID, calls[0].eventID)
		assert.Equal(t, action1FireID, calls[0].fireID)

		got, err := baseStore.GetTrigger(ctx, trID)
		require.NoError(t, err)
		assert.Equal(t, k+1, got.ConsecutiveErrorCount, "unflushed counting sibling on coalescing claim path must advance ConsecutiveErrorCount to K+1")
		assert.Equal(t, 1, got.ErrorCount)
	})

	t.Run("e_coalescing_promote_redelivered_neutral_refusal_with_unflushed_counting_sibling_counts", func(t *testing.T) {
		const k = 2
		curNow := now
		projID := uuid.NewString()
		trID := uuid.NewString()

		baseStore := newMemTriggerStore()
		st := &flushErrorTriggerStore{memTriggerStore: baseStore}
		since := curNow.Add(-time.Minute)
		require.NoError(t, baseStore.CreateTrigger(ctx, &store.Trigger{
			ID:                    trID,
			ProjectID:             projID,
			Name:                  "redelivery-coalesce-promote",
			SourceKind:            testSourceKind,
			SourceID:              "src-1",
			MatchTypes:            []string{"test.event"},
			Actions:               []store.TriggerAction{guardedAction, passiveAction},
			CoalesceWindowSeconds: 30,
			Status:                store.TriggerStatusActive,
			ConsecutiveErrorCount: k,
			ConsecutiveErrorSince: &since,
		}))

		fc := &fakeCore{}
		fc.enabled.Store(true)
		core := &repeatedErrorCaptureCore{fakeCore: fc}
		disp, err := trigger.NewDispatcher(trigger.DispatcherConfig{
			Core:  core,
			Store: st,
			Now:   func() time.Time { return curNow },
		})
		require.NoError(t, err)

		evID, payload := makeEvent(t, baseStore, projID, map[string]string{"stale": "true"})

		// Pass 1: Action 0 records neutral refusal (counter_flushed=false); Action 1 inserts
		// a coalescing row; FlushTriggerEventCounters fails.
		st.flushErr = errors.New("transient flush error")
		res1 := disp.HandleItem(ctx, durablequeue.Item{Payload: payload, Attempts: 1}, nil)
		require.False(t, res1.Done)
		assert.Empty(t, core.takeErrCalls())

		// Edit trigger to CoalesceWindowSeconds == 0 mid-window so Pass 2 enters the
		// ClaimTriggerFire -> isCoalescingOrReapedFire -> ClaimTriggerFireCoalescing promote path.
		var action1FireID string
		baseStore.mu.Lock()
		for _, tRow := range baseStore.triggers {
			if tRow.ID == trID {
				tRow.CoalesceWindowSeconds = 0
			}
		}
		for _, f := range baseStore.byFireID {
			if f.EventID == evID && f.TriggerID == trID && f.ActionIndex == 1 {
				action1FireID = f.ID
				require.Equal(t, store.TriggerFireStatusCoalescing, f.Status)
			}
		}
		baseStore.mu.Unlock()
		require.NotEmpty(t, action1FireID)

		// Between ClaimTriggerFire (which observes the coalescing row) and
		// ClaimTriggerFireCoalescing (promote), simulate another replica finishing
		// Action 1 to status=failed, counter_flushed=false.
		st.beforeCoalesceClaim = func() {
			baseStore.mu.Lock()
			defer baseStore.mu.Unlock()
			f := baseStore.byFireID[action1FireID]
			f.Status = store.TriggerFireStatusFailed
			f.Error = "concurrent replica boom"
			f.CounterFlushed = false
			fin := curNow
			f.FinishedAt = &fin
		}

		// Pass 2: Action 0 hits !claimedDirect (hasUnflushedNeutral=true); Action 1 takes
		// the isCoalescingOrReapedFire promote path and gets !claimed with existing=failed.
		// Unflushed counting sibling must not be masked.
		st.flushErr = nil
		res2 := disp.HandleItem(ctx, durablequeue.Item{Payload: payload, Attempts: 2}, nil)
		require.True(t, res2.Done)

		calls := core.takeErrCalls()
		require.Len(t, calls, 1, "unflushed counting sibling on promote path must invoke RepeatedErrorPolicy")
		assert.Equal(t, trID, calls[0].triggerID)
		assert.Equal(t, evID, calls[0].eventID)
		assert.Equal(t, action1FireID, calls[0].fireID)

		got, err := baseStore.GetTrigger(ctx, trID)
		require.NoError(t, err)
		assert.Equal(t, k+1, got.ConsecutiveErrorCount, "unflushed counting sibling on promote path must advance ConsecutiveErrorCount to K+1")
		assert.Equal(t, 1, got.ErrorCount)
	})
}
