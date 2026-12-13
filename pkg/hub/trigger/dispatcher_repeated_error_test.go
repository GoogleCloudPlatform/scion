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
	errMu    sync.Mutex
	errCalls []repeatedErrorCall
}

var _ trigger.RepeatedErrorPolicy = (*repeatedErrorCaptureCore)(nil)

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

func (s *flushErrorTriggerStore) FlushTriggerEventCounters(ctx context.Context, triggerID, eventID string, firedAt time.Time, status, errMsg string) error {
	if s.flushErr != nil {
		return s.flushErr
	}
	return s.memTriggerStore.FlushTriggerEventCounters(ctx, triggerID, eventID, firedAt, status, errMsg)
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
