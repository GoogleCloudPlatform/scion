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
	hook.OnWithTx = func(c context.Context, fn func(store.Store) error) error {
		if fault.Active() && !racedEditApplied {
			cur, gErr := s.GetTrigger(c, trResp.ID)
			if gErr == nil && cur != nil && cur.ConsecutiveErrorCount >= triggerhandlers.TriggerAutoPauseThreshold {
				racedEditApplied = true
				editCopy := *cur
				editCopy.Description = "concurrent author edit"
				require.NoError(t, s.UpdateTrigger(c, &editCopy, store.TriggerFieldMask{Description: true}, cur.Revision, nil))
			}
		}
		return s.WithTx(c, fn)
	}
	fault.Arm()
	defer func() {
		hook.OnWithTx = nil
	}()

	dispatchEvent("race-fail-5th-" + api.NewUUID())
	assert.True(t, racedEditApplied, "auto-pause CAS attempt must have raced the concurrent edit")
	got, err = s.GetTrigger(ctx, trResp.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerStatusActive, got.Status, "CAS race with concurrent edit must drop auto-pause")
	assert.Equal(t, "concurrent author edit", got.Description)
	assert.Equal(t, 0, got.ConsecutiveErrorCount)
}

// TestTriggerRepeatedErrorsAutoPause_AuditAndNotice verifies ptone/scion#8587 P2 §4.4:
//   - exactly one content-free trigger_auto_paused mutation audit per pause;
//   - user notice + optional agent message via Stage 2 §10 sinks regardless of OnOutcomes;
//   - at-most-once hourly cooldown claim per sink (2nd pause in same hour writes 2nd audit,
//     no duplicate notice; 3rd pause in next hour delivers fresh notices);
//   - UserNotice: false suppresses only the user sink while agent sink still delivers;
//   - content-free scanner confirms zero payload/error/action-message canary leakage across
//     audits, user notices, agent messages, and trigger_fires notify rows.
func TestTriggerRepeatedErrorsAutoPause_AuditAndNotice(t *testing.T) {
	ctx := context.Background()
	f := setupTriggersTestFixture(t)
	setExperimentOverrides(t, f.srv, map[string]bool{experiments.TriggerAutoPause: true})

	const (
		canaryEventPayload      = "CANARY_EVENT_PAYLOAD_98765_SECRET"
		canaryActionPayload     = "CANARY_ACTION_PAYLOAD_54321_SECRET"
		canaryBrokerError       = "CANARY_BROKER_ERR_11223_SECRET"
		canaryTriggerName       = "ap-audit-notice-CANARY_TRIG_NAME_44556"
		canaryNoUserTriggerName = "ap-no-user-CANARY_TRIG_NAME_99001"
	)

	// Create a second running agent in the same project to act as the notify target.
	notifyAgent := &store.Agent{
		ID:        api.NewUUID(),
		Slug:      "auto-pause-notify-agent",
		Name:      "auto-pause-notify-agent",
		ProjectID: f.projectID,
		Phase:     string(state.PhaseRunning),
		OwnerID:   f.owner.ID,
	}
	require.NoError(t, f.store.CreateAgent(ctx, notifyAgent))

	disp := &notifyTestDispatcher{
		failIDs: map[string]error{
			f.targetAgent.ID: errors.New(canaryBrokerError),
		},
	}
	f.srv.SetDispatcher(disp)

	clockNow := time.Date(2026, 12, 12, 14, 15, 0, 0, time.UTC)
	f.srv.setFireNotifyClockForTest(func() time.Time { return clockNow })
	defer f.srv.setFireNotifyClockForTest(nil)

	epRec := f.doWebhookEndpoint(t, f.ownerAuth, "", http.MethodPost, CreateWebhookEndpointRequest{
		Name:          "ap-audit-notice-ep",
		SignatureMode: store.WebhookSignatureModeScionV1,
	})
	require.Equal(t, http.StatusCreated, epRec.Code, epRec.Body.String())
	var ep WebhookEndpointCreatedResponse
	require.NoError(t, json.Unmarshal(epRec.Body.Bytes(), &ep))

	// Configure OnOutcomes=["expired"] so ordinary failed-fire notices do NOT fire;
	// auto-pause notices MUST still fire regardless of OnOutcomes.
	userNoticeTrue := true
	trRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   canaryTriggerName,
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Action: TriggerActionSpec{Type: store.TriggerActionMessage, AgentID: f.targetAgent.ID, Message: canaryActionPayload},
		Notify: &TriggerNotifySpec{
			OnOutcomes: []string{store.TriggerFireStatusExpired},
			UserNotice: &userNoticeTrue,
			AgentID:    notifyAgent.ID,
		},
	})
	require.Equal(t, http.StatusCreated, trRec.Code, trRec.Body.String())
	var trResp TriggerResponse
	require.NoError(t, json.Unmarshal(trRec.Body.Bytes(), &trResp))

	trigDisp, err := f.srv.newTriggerDispatcher(nil)
	require.NoError(t, err)

	dispatchFailingEvent := func(tag string) {
		t.Helper()
		now := clockNow
		evID := api.NewUUID()
		require.NoError(t, f.store.CreateTriggerEvent(ctx, &store.TriggerEvent{
			ID:         evID,
			ProjectID:  f.projectID,
			SourceKind: store.TriggerSourceKindWebhook,
			SourceID:   ep.ID,
			Type:       "webhook.received",
			Subject:    "webhook:" + ep.ID,
			DedupKey:   tag + "-" + api.NewUUID(),
			OccurredAt: now,
			ReceivedAt: now,
			Attributes: map[string]string{"endpoint_name": ep.Name},
			Payload:    `{"secret":"` + canaryEventPayload + `"}`,
			Status:     store.TriggerEventStatusPending,
			CreatedAt:  now,
		}))
		qp, mErr := json.Marshal(trigger.EventQueuePayload{Version: trigger.EventQueuePayloadVersion, EventID: evID})
		require.NoError(t, mErr)
		res := trigDisp.HandleItem(ctx, durablequeue.Item{Payload: qp, Attempts: 1}, nil)
		require.True(t, res.Done)
	}

	// 1. Trigger 1st auto-pause (5 consecutive failures).
	for i := 0; i < triggerhandlers.TriggerAutoPauseThreshold; i++ {
		dispatchFailingEvent("p1")
	}
	got, err := f.store.GetTrigger(ctx, trResp.ID)
	require.NoError(t, err)
	require.Equal(t, store.TriggerStatusPaused, got.Status)
	require.Equal(t, store.TriggerStatusReasonRepeatedErrors, got.StatusReason)

	// Verify exactly 1 trigger_auto_paused audit with all §4.4 attributes.
	audits, _, err := f.store.ListMutationAudits(ctx, store.MutationAuditFilter{
		TargetID:     trResp.ID,
		MutationType: triggerhandlers.TriggerMutationTypeAutoPause,
		Limit:        20,
	})
	require.NoError(t, err)
	require.Len(t, audits, 1, "expected exactly 1 trigger_auto_paused audit after 1st pause")
	assert.Equal(t, "system", audits[0].ActorPrincipalKind)
	assert.Equal(t, "hub", audits[0].ActorPrincipalID)
	var auditSummary map[string]any
	require.NoError(t, json.Unmarshal([]byte(audits[0].AfterSummary), &auditSummary))
	assert.Equal(t, trResp.ID, auditSummary["trigger_id"])
	_, hasTriggerName := auditSummary["trigger_name"]
	assert.False(t, hasTriggerName, "trigger_auto_paused audit AfterSummary must not include trigger_name")
	assert.Equal(t, f.projectID, auditSummary["project_id"])
	assert.Equal(t, store.TriggerStatusReasonRepeatedErrors, auditSummary["status_reason"])
	assert.Equal(t, float64(triggerhandlers.TriggerAutoPauseThreshold), auditSummary["consecutive_errors"])
	assert.Equal(t, store.TriggerFireStatusFailed, auditSummary["last_fire_status"])
	assert.Equal(t, float64(triggerhandlers.TriggerAutoPauseThreshold), auditSummary["threshold"])
	assert.Equal(t, float64(int(triggerhandlers.TriggerAutoPauseWindow/time.Second)), auditSummary["window_seconds"])

	// Verify 1 user notice and 1 agent message with exact §4.4 text (despite OnOutcomes=["expired"]).
	wantMsg := "Trigger " + canaryTriggerName + " was paused after 5 consecutive failed or refused fires. Fix the cause, then resume it."
	notifs, err := f.store.GetNotifications(ctx, store.SubscriberTypeUser, f.owner.ID, false)
	require.NoError(t, err)
	require.Len(t, notifs, 1, "expected exactly 1 user notice after 1st pause")
	assert.Equal(t, wantMsg, notifs[0].Message)
	assert.Equal(t, trResp.ID, notifs[0].ResourceID)

	calls := disp.getCalls()
	require.Len(t, calls, 1, "expected exactly 1 agent message after 1st pause")
	assert.Equal(t, notifyAgent.ID, calls[0].Agent.ID)
	assert.Equal(t, wantMsg, calls[0].Message)
	require.NotNil(t, calls[0].StructuredMessage)
	env := extractEnvelopeJSONFromDelivery(t, calls[0].StructuredMessage.DeliveryText)
	assert.Equal(t, FireNotifyEventType, env.Event.EventType)
	assert.Nil(t, env.Event.External, "auto-pause notice must carry no external_payload")
	assert.Equal(t, FireNotifyOutcomeAutoPaused, env.Event.Attributes["outcome"])
	assert.Equal(t, store.TriggerStatusReasonRepeatedErrors, env.Event.Attributes["reason"])
	assert.Equal(t, trResp.ID, env.Event.Attributes["trigger"])

	// 2. Resume and trigger 2nd auto-pause within the SAME hour bucket:
	//    -> 2nd audit is written (one per pause), but notices are deduplicated (at most one per hour).
	resumeRec := f.doTrigger(t, f.ownerAuth, trResp.ID+"/resume", http.MethodPost, nil)
	require.Equal(t, http.StatusOK, resumeRec.Code, resumeRec.Body.String())
	clockNow = clockNow.Add(10 * time.Minute)
	for i := 0; i < triggerhandlers.TriggerAutoPauseThreshold; i++ {
		dispatchFailingEvent("p2-same-hour")
	}
	got, err = f.store.GetTrigger(ctx, trResp.ID)
	require.NoError(t, err)
	require.Equal(t, store.TriggerStatusPaused, got.Status)

	audits, _, err = f.store.ListMutationAudits(ctx, store.MutationAuditFilter{
		TargetID:     trResp.ID,
		MutationType: triggerhandlers.TriggerMutationTypeAutoPause,
		Limit:        20,
	})
	require.NoError(t, err)
	assert.Len(t, audits, 2, "each pause must write its own trigger_auto_paused audit")

	notifs, err = f.store.GetNotifications(ctx, store.SubscriberTypeUser, f.owner.ID, false)
	require.NoError(t, err)
	assert.Len(t, notifs, 1, "hourly claim must suppress duplicate user notice within same hour")
	assert.Len(t, disp.getCalls(), 1, "hourly claim must suppress duplicate agent message within same hour")

	// 3. Advance to next hour bucket, resume, and trigger 3rd auto-pause -> fresh notices delivered.
	resumeRec = f.doTrigger(t, f.ownerAuth, trResp.ID+"/resume", http.MethodPost, nil)
	require.Equal(t, http.StatusOK, resumeRec.Code, resumeRec.Body.String())
	clockNow = clockNow.Add(time.Hour)
	for i := 0; i < triggerhandlers.TriggerAutoPauseThreshold; i++ {
		dispatchFailingEvent("p3-next-hour")
	}
	notifs, err = f.store.GetNotifications(ctx, store.SubscriberTypeUser, f.owner.ID, false)
	require.NoError(t, err)
	assert.Len(t, notifs, 2, "new hour bucket must deliver a fresh user notice")
	assert.Len(t, disp.getCalls(), 2, "new hour bucket must deliver a fresh agent message")

	// 4. UserNotice: false suppresses only the user sink; agent sink still delivers.
	userNoticeFalse := false
	trNoUserRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   canaryNoUserTriggerName,
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Action: TriggerActionSpec{Type: store.TriggerActionMessage, AgentID: f.targetAgent.ID, Message: canaryActionPayload},
		Notify: &TriggerNotifySpec{
			OnOutcomes: []string{store.TriggerFireStatusExpired},
			UserNotice: &userNoticeFalse,
			AgentID:    notifyAgent.ID,
		},
	})
	require.Equal(t, http.StatusCreated, trNoUserRec.Code, trNoUserRec.Body.String())
	var trNoUserResp TriggerResponse
	require.NoError(t, json.Unmarshal(trNoUserRec.Body.Bytes(), &trNoUserResp))

	for i := 0; i < triggerhandlers.TriggerAutoPauseThreshold; i++ {
		dispatchFailingEvent("p4-no-user")
	}
	notifsAfterNoUser, err := f.store.GetNotifications(ctx, store.SubscriberTypeUser, f.owner.ID, false)
	require.NoError(t, err)
	assert.Len(t, notifsAfterNoUser, 2, "UserNotice=false must suppress the user sink")
	callsAfterNoUser := disp.getCalls()
	assert.Len(t, callsAfterNoUser, 3, "UserNotice=false must still deliver to the configured agent sink")
	assert.Contains(t, callsAfterNoUser[2].Message, "Trigger "+canaryNoUserTriggerName+" was paused after 5 consecutive failed or refused fires.")

	// 5. Content-free scanner across all auto-pause audits, user notices, agent messages, and notify fire rows.
	// Audits additionally must never contain trigger names (trigger_name is absent from trigger_auto_paused audits).
	canaries := []string{canaryEventPayload, canaryActionPayload, canaryBrokerError}
	auditCanaries := append(append([]string(nil), canaries...), canaryTriggerName, canaryNoUserTriggerName)
	scanNoCanary := func(label, text string) {
		t.Helper()
		for _, c := range canaries {
			assert.NotContains(t, text, c, "%s must not contain canary %q", label, c)
		}
	}
	scanAuditNoCanary := func(a *store.MutationAuditRecord) {
		t.Helper()
		require.NotNil(t, a)
		fields := map[string]string{
			"ID":                          a.ID,
			"MutationType":                a.MutationType,
			"ActorPrincipalKind":          a.ActorPrincipalKind,
			"ActorPrincipalID":            a.ActorPrincipalID,
			"ActorCredentialID":           a.ActorCredentialID,
			"ActorCredentialType":         a.ActorCredentialType,
			"TargetType":                  a.TargetType,
			"TargetID":                    a.TargetID,
			"BeforeSummary":               a.BeforeSummary,
			"AfterSummary":                a.AfterSummary,
			"CanDelegateResult":           a.CanDelegateResult,
			"CanDelegateReason":           a.CanDelegateReason,
			"CredentialName":              a.CredentialName,
			"CredentialBoundaryKind":      a.CredentialBoundaryKind,
			"CredentialBoundaryProjectID": a.CredentialBoundaryProjectID,
			"CredentialLabels":            a.CredentialLabels,
			"CorrelationID":               a.CorrelationID,
		}
		for field, val := range fields {
			for _, c := range auditCanaries {
				assert.NotContains(t, val, c, "audit.%s must not contain canary %q", field, c)
			}
		}
	}
	allAudits, _, err := f.store.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: triggerhandlers.TriggerMutationTypeAutoPause,
		Limit:        50,
	})
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(allAudits), 4)
	for _, a := range allAudits {
		assert.Equal(t, "system", a.ActorPrincipalKind)
		assert.Equal(t, "hub", a.ActorPrincipalID)
		scanAuditNoCanary(a)
	}
	for _, n := range notifsAfterNoUser {
		scanNoCanary("user_notice.Message", n.Message)
	}
	for _, c := range callsAfterNoUser {
		scanNoCanary("agent_msg.Message", c.Message)
		if c.StructuredMessage != nil {
			scanNoCanary("agent_msg.DeliveryText", c.StructuredMessage.DeliveryText)
		}
	}
	fires, err := f.store.ListTriggerFires(ctx, store.TriggerFireFilter{
		ProjectID: f.projectID,
		TriggerID: trResp.ID,
	}, store.ListOptions{Limit: 50})
	require.NoError(t, err)
	for _, fr := range fires.Items {
		if fr.ActionType == store.TriggerActionNotify {
			scanNoCanary("notify_fire.Subject", fr.Subject)
			scanNoCanary("notify_fire.Error", fr.Error)
			scanNoCanary("notify_fire.ResultRef", fr.ResultRef)
		}
	}
}
