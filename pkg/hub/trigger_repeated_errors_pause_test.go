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

//go:build !no_sqlite

package hub

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/durablequeue"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/triggerhandlers"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// TestTriggerRepeatedErrorsAutoPause_E2E covers ptone/scion#8587 P1 end-to-end:
//   - experiment off: consecutive error counters move on failed outcomes, no pause;
//   - experiment on: 5 consecutive failed outcomes pause the trigger with
//     status_reason=repeated_errors while preserving consecutiveErrorCount=5;
//   - a fired outcome in between resets the consecutive error run;
//   - expired and skipped outcomes are neutral;
//   - user resume via POST /triggers/{id}/resume clears the consecutive count;
//   - a CAS race with a concurrent author edit drops the auto-pause.
func TestTriggerRepeatedErrorsAutoPause_E2E(t *testing.T) {
	ctx := context.Background()

	srv, s, hook, fault := testServerWithStoreFault(t, func(inner store.Store, _ *storeFaultSwitch) *hubstorefakes.HookStore {
		return &hubstorefakes.HookStore{Store: inner}
	})
	f := setupTriggersTestFixtureOnServer(t, srv, s)

	disp := &notifyTestDispatcher{
		failIDs: map[string]error{},
	}
	f.srv.SetDispatcher(disp)

	epRec := f.doWebhookEndpoint(t, f.ownerAuth, "", http.MethodPost, CreateWebhookEndpointRequest{
		Name:          "auto-pause-ep",
		SignatureMode: store.WebhookSignatureModeScionV1,
	})
	require.Equal(t, http.StatusCreated, epRec.Code, epRec.Body.String())
	var ep WebhookEndpointCreatedResponse
	require.NoError(t, json.Unmarshal(epRec.Body.Bytes(), &ep))

	trRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "auto-pause-trig",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Action: TriggerActionSpec{Type: store.TriggerActionMessage, AgentID: f.targetAgent.ID, Message: "handle event", Offline: "queue"},
	})
	require.Equal(t, http.StatusCreated, trRec.Code, trRec.Body.String())
	var trResp TriggerResponse
	require.NoError(t, json.Unmarshal(trRec.Body.Bytes(), &trResp))

	trigDisp, err := f.srv.newTriggerDispatcher(nil)
	require.NoError(t, err)

	dispatchEvent := func(deliv string) string {
		t.Helper()
		now := time.Now().UTC()
		evID := api.NewUUID()
		require.NoError(t, s.CreateTriggerEvent(ctx, &store.TriggerEvent{
			ID:         evID,
			ProjectID:  f.projectID,
			SourceKind: store.TriggerSourceKindWebhook,
			SourceID:   ep.ID,
			Type:       "webhook.received",
			Subject:    "webhook:" + ep.ID,
			DedupKey:   deliv,
			OccurredAt: now,
			ReceivedAt: now,
			Attributes: map[string]string{"endpoint_name": ep.Name},
			Payload:    `{"ok":true}`,
			Status:     store.TriggerEventStatusPending,
			CreatedAt:  now,
		}))
		qp, mErr := json.Marshal(trigger.EventQueuePayload{Version: trigger.EventQueuePayloadVersion, EventID: evID})
		require.NoError(t, mErr)
		res := trigDisp.HandleItem(ctx, durablequeue.Item{Payload: qp, Attempts: 1}, nil)
		require.True(t, res.Done)
		return evID
	}

	setDispatchFail := func(fail bool) {
		disp.mu.Lock()
		defer disp.mu.Unlock()
		if fail {
			disp.failIDs[f.targetAgent.ID] = errors.New("simulated broker failure")
		} else {
			delete(disp.failIDs, f.targetAgent.ID)
		}
	}

	setTargetPhase := func(phase state.Phase) {
		t.Helper()
		require.NoError(t, s.UpdateAgentStatus(ctx, f.targetAgent.ID, store.AgentStatusUpdate{Phase: string(phase)}))
	}

	// 1. Experiment OFF (default): 5 consecutive failed outcomes move counters, but do NOT pause.
	setDispatchFail(true)
	for i := 1; i <= triggerhandlers.TriggerAutoPauseThreshold; i++ {
		dispatchEvent("off-fail-" + api.NewUUID())
	}
	got, err := s.GetTrigger(ctx, trResp.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerStatusActive, got.Status, "experiment off must not auto-pause")
	assert.Equal(t, store.TriggerStatusReasonNone, got.StatusReason)
	assert.Equal(t, triggerhandlers.TriggerAutoPauseThreshold, got.ConsecutiveErrorCount, "counters move even when experiment is off")
	require.NotNil(t, got.ConsecutiveErrorSince)

	// A fired outcome resets the consecutive error run to 0.
	setDispatchFail(false)
	dispatchEvent("reset-fired-" + api.NewUUID())
	got, err = s.GetTrigger(ctx, trResp.ID)
	require.NoError(t, err)
	assert.Equal(t, 0, got.ConsecutiveErrorCount)
	assert.Nil(t, got.ConsecutiveErrorSince)

	// 2. Enable hub.trigger_auto_pause.
	setExperimentOverrides(t, f.srv, map[string]bool{experiments.TriggerAutoPause: true})

	// 3 failed outcomes -> count=3, still active.
	setDispatchFail(true)
	for i := 0; i < 3; i++ {
		dispatchEvent("on-fail-a-" + api.NewUUID())
	}
	got, err = s.GetTrigger(ctx, trResp.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerStatusActive, got.Status)
	assert.Equal(t, 3, got.ConsecutiveErrorCount)

	// A fired outcome in between resets the count to 0.
	setDispatchFail(false)
	dispatchEvent("on-reset-fired-" + api.NewUUID())
	got, err = s.GetTrigger(ctx, trResp.ID)
	require.NoError(t, err)
	assert.Equal(t, 0, got.ConsecutiveErrorCount)
	assert.Nil(t, got.ConsecutiveErrorSince)

	// 4 failed outcomes -> count=4, still active.
	setDispatchFail(true)
	for i := 0; i < 4; i++ {
		dispatchEvent("on-fail-b-" + api.NewUUID())
	}
	got, err = s.GetTrigger(ctx, trResp.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerStatusActive, got.Status)
	assert.Equal(t, 4, got.ConsecutiveErrorCount)

	// Skipped outcome (error-phase target with offline=queue) is neutral -> still count=4, active.
	setTargetPhase(state.PhaseError)
	dispatchEvent("on-skipped-" + api.NewUUID())
	setTargetPhase(state.PhaseRunning)
	got, err = s.GetTrigger(ctx, trResp.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerStatusActive, got.Status)
	assert.Equal(t, 4, got.ConsecutiveErrorCount, "skipped outcome must be neutral")

	// Expired waiting fire via HandleFireRetryItem is neutral -> still count=4, active.
	expEvID := api.NewUUID()
	past := time.Now().UTC().Add(-2 * time.Minute)
	require.NoError(t, s.CreateTriggerEvent(ctx, &store.TriggerEvent{
		ID:         expEvID,
		ProjectID:  f.projectID,
		SourceKind: store.TriggerSourceKindWebhook,
		SourceID:   ep.ID,
		Type:       "webhook.received",
		Subject:    "webhook:" + ep.ID,
		DedupKey:   "on-expired-" + api.NewUUID(),
		OccurredAt: past,
		ReceivedAt: past,
		Status:     store.TriggerEventStatusProcessed,
		CreatedAt:  past,
	}))
	waitFire := &store.TriggerFire{
		ID:           api.NewUUID(),
		ProjectID:    f.projectID,
		TriggerID:    trResp.ID,
		EventID:      expEvID,
		Subject:      "webhook:" + ep.ID,
		ActionType:   store.TriggerActionMessage,
		ActionIndex:  0,
		ExecutorKind: "trigger_drainer",
		LeaseUntil:   time.Now().UTC().Add(5 * time.Minute),
		StartedAt:    past,
		CreatedAt:    past,
	}
	claimed, _, err := s.ClaimTriggerFire(ctx, waitFire)
	require.NoError(t, err)
	require.True(t, claimed)
	parked, capHit, err := s.ParkTriggerFireWaiting(ctx, waitFire.ID, f.projectID, f.targetAgent.ID, "target not running", past.Add(time.Minute), 100, 1000)
	require.NoError(t, err)
	require.True(t, parked)
	require.False(t, capHit)
	retryPayload, err := json.Marshal(trigger.FireRetryQueuePayload{Version: trigger.FireRetryQueuePayloadVersion, FireID: waitFire.ID})
	require.NoError(t, err)
	retryRes := trigDisp.HandleFireRetryItem(ctx, durablequeue.Item{Payload: retryPayload, Attempts: 1}, nil)
	require.True(t, retryRes.Done)

	got, err = s.GetTrigger(ctx, trResp.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerStatusActive, got.Status)
	assert.Equal(t, 4, got.ConsecutiveErrorCount, "expired outcome must be neutral")

	// 5th consecutive failed outcome -> auto-paused with status_reason=repeated_errors.
	dispatchEvent("on-fail-5th-" + api.NewUUID())
	got, err = s.GetTrigger(ctx, trResp.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerStatusPaused, got.Status, "5th consecutive failure must auto-pause trigger")
	assert.Equal(t, store.TriggerStatusReasonRepeatedErrors, got.StatusReason)
	assert.Equal(t, 5, got.ConsecutiveErrorCount, "diagnostic consecutiveErrorCount must be preserved on pause")
	require.NotNil(t, got.ConsecutiveErrorSince)

	// Read-only JSON fields appear on GET /triggers/{id}.
	getRec := f.doTrigger(t, f.ownerAuth, trResp.ID, http.MethodGet, nil)
	require.Equal(t, http.StatusOK, getRec.Code, getRec.Body.String())
	var getResp TriggerResponse
	require.NoError(t, json.Unmarshal(getRec.Body.Bytes(), &getResp))
	assert.Equal(t, store.TriggerStatusPaused, getResp.Status)
	assert.Equal(t, store.TriggerStatusReasonRepeatedErrors, getResp.StatusReason)
	assert.Equal(t, 5, getResp.ConsecutiveErrorCount)
	require.NotNil(t, getResp.ConsecutiveErrorSince)

	// 3. User resume clears the consecutive error count and returns to active.
	resumeRec := f.doTrigger(t, f.ownerAuth, trResp.ID+"/resume", http.MethodPost, nil)
	require.Equal(t, http.StatusOK, resumeRec.Code, resumeRec.Body.String())
	got, err = s.GetTrigger(ctx, trResp.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerStatusActive, got.Status)
	assert.Equal(t, store.TriggerStatusReasonNone, got.StatusReason)
	assert.Equal(t, 0, got.ConsecutiveErrorCount, "user resume must clear consecutive_error_count")
	assert.Nil(t, got.ConsecutiveErrorSince)

	// 4. CAS race with a concurrent edit on the 5th failed fire drops the pause.
	for i := 0; i < 4; i++ {
		dispatchEvent("race-fail-" + api.NewUUID())
	}
	gotBeforeRace, err := s.GetTrigger(ctx, trResp.ID)
	require.NoError(t, err)
	require.Equal(t, 4, gotBeforeRace.ConsecutiveErrorCount)

	racedEditApplied := false
	hook.OnUpdateTrigger = func(c context.Context, tr *store.Trigger, fields store.TriggerFieldMask, expectedRev int64, attr *store.InitiatorAttribution) error {
		if fault.Active() && tr.ID == trResp.ID && fields == (store.TriggerFieldMask{Status: true}) && tr.Status == store.TriggerStatusPaused && !racedEditApplied {
			racedEditApplied = true
			editCopy := *gotBeforeRace
			editCopy.Description = "concurrent author edit"
			require.NoError(t, s.UpdateTrigger(c, &editCopy, store.TriggerFieldMask{Description: true}, expectedRev, nil))
		}
		return s.UpdateTrigger(c, tr, fields, expectedRev, attr)
	}
	fault.Arm()
	defer func() {
		hook.OnUpdateTrigger = nil
	}()

	dispatchEvent("race-fail-5th-" + api.NewUUID())
	assert.True(t, racedEditApplied, "auto-pause CAS attempt must have raced the concurrent edit")
	got, err = s.GetTrigger(ctx, trResp.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerStatusActive, got.Status, "CAS race with concurrent edit must drop auto-pause")
	assert.Equal(t, "concurrent author edit", got.Description)
	assert.Equal(t, 0, got.ConsecutiveErrorCount)
}
