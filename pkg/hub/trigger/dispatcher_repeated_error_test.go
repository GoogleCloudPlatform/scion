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
	flushErr error
}

func (s *flushErrorTriggerStore) FlushTriggerEventCounters(ctx context.Context, triggerID, eventID string, firedAt time.Time, status, errMsg string, opts ...store.FireCounterOption) error {
	if s.flushErr != nil {
		return s.flushErr
	}
	return s.memTriggerStore.FlushTriggerEventCounters(ctx, triggerID, eventID, firedAt, status, errMsg, opts...)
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
