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
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/durablequeue"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/firepayload"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/triggerhandlers"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func seedStaleWebhookEvent(t *testing.T, st store.Store, projectID, sourceID string, age time.Duration) *store.TriggerEvent {
	t.Helper()
	now := time.Now().UTC()
	ev := &store.TriggerEvent{
		ID:         api.NewUUID(),
		ProjectID:  projectID,
		SourceKind: store.TriggerSourceKindWebhook,
		SourceID:   sourceID,
		Type:       "webhook.received",
		Subject:    "subj-stale",
		DedupKey:   "dedup-" + api.NewUUID(),
		OccurredAt: now.Add(-age),
		ReceivedAt: now.Add(-age),
		Attributes: map[string]string{"delivery": "del-" + api.NewUUID()},
		Headers:    map[string]string{},
		Payload:    `{"ok":true}`,
		Status:     store.TriggerEventStatusPending,
	}
	require.NoError(t, st.CreateTriggerEvent(context.Background(), ev))
	return ev
}

func drainSingleEvent(t *testing.T, srv *Server, ev *store.TriggerEvent) {
	t.Helper()
	drainSingleEventWithAttempts(t, srv, ev, 1)
}

func drainSingleEventWithAttempts(t *testing.T, srv *Server, ev *store.TriggerEvent, attempts int) {
	t.Helper()
	disp, err := srv.newTriggerDispatcher(nil)
	require.NoError(t, err)
	raw, err := json.Marshal(trigger.EventQueuePayload{
		Version: trigger.EventQueuePayloadVersion,
		EventID: ev.ID,
	})
	require.NoError(t, err)
	res := disp.HandleItem(context.Background(), durablequeue.Item{
		Seq:       1,
		Kind:      trigger.EventQueueKind,
		DedupKey:  ev.ID,
		ProjectID: ev.ProjectID,
		Payload:   raw,
		Attempts:  attempts,
	}, nil)
	require.NoError(t, res.Err)
	require.True(t, res.Done)
}

func TestTriggerMaxEventAge_APIValidationAndRevisionBump(t *testing.T) {
	f := setupTriggersTestFixture(t)
	ep := f.mustCreateEndpoint(t, f.ownerAuth, "max-age-ep")

	for _, invalid := range []int{59, 86401, -5} {
		v := invalid
		rec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
			Name:               "bad-age",
			Source:             TriggerSourceSpec{Kind: "webhook", ID: ep.ID},
			Match:              &TriggerMatchSpec{Types: []string{"webhook.received"}},
			Action:             TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
			MaxEventAgeSeconds: &v,
		})
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		errBody := decodeTriggerRuleError(t, rec)
		assert.Equal(t, apierr.ErrCodeValidationError, errBody.Code)
		assert.Equal(t, "maxEventAgeSeconds", errBody.Details["field"])
	}

	// Create with valid override 1800 -> echoed in response, Revision == 1.
	initialAge := 1800
	createRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:               "valid-age",
		Source:             TriggerSourceSpec{Kind: "webhook", ID: ep.ID},
		Match:              &TriggerMatchSpec{Types: []string{"webhook.received"}},
		Action:             TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
		MaxEventAgeSeconds: &initialAge,
	})
	require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())
	var created TriggerResponse
	require.NoError(t, json.Unmarshal(createRec.Body.Bytes(), &created))
	assert.Equal(t, 1800, created.MaxEventAgeSeconds)
	assert.Equal(t, int64(1), created.Revision)

	// PATCH with invalid values -> 400 validation_error with details.field="maxEventAgeSeconds".
	for _, invalid := range []int{59, 86401} {
		v := invalid
		patchRec := f.doTrigger(t, f.ownerAuth, created.ID, http.MethodPatch, UpdateTriggerRequest{
			MaxEventAgeSeconds: &v,
		})
		require.Equal(t, http.StatusBadRequest, patchRec.Code, patchRec.Body.String())
		errBody := decodeTriggerRuleError(t, patchRec)
		assert.Equal(t, apierr.ErrCodeValidationError, errBody.Code)
		assert.Equal(t, "maxEventAgeSeconds", errBody.Details["field"])
	}

	// PATCH with valid value 7200 -> updates field and bumps Revision.
	nextAge := 7200
	patchRec := f.doTrigger(t, f.ownerAuth, created.ID, http.MethodPatch, UpdateTriggerRequest{
		MaxEventAgeSeconds: &nextAge,
	})
	require.Equal(t, http.StatusOK, patchRec.Code, patchRec.Body.String())
	var updated TriggerResponse
	require.NoError(t, json.Unmarshal(patchRec.Body.Bytes(), &updated))
	assert.Equal(t, 7200, updated.MaxEventAgeSeconds)
	assert.Equal(t, int64(2), updated.Revision)
}

func TestTriggerMaxEventAge_DelayedDrain_DispatchAgent(t *testing.T) {
	f := setupTriggersTestFixture(t)
	ctx := context.Background()
	ep := f.mustCreateEndpoint(t, f.ownerAuth, "dispatch-age-ep")

	// Create a dispatch_agent trigger with default max event age (0 -> 10m).
	createRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "stale-dispatch",
		Source: TriggerSourceSpec{Kind: "webhook", ID: ep.ID},
		Match:  &TriggerMatchSpec{Types: []string{"webhook.received"}},
		Action: TriggerActionSpec{
			Type:     "dispatch_agent",
			Template: "default",
			Task:     "handle event",
		},
	})
	require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())
	var created TriggerResponse
	require.NoError(t, json.Unmarshal(createRec.Body.Bytes(), &created))

	beforeAgents, err := f.store.ListAgents(ctx, store.AgentFilter{ProjectID: f.projectID}, store.ListOptions{})
	require.NoError(t, err)

	// Drain an event 20 minutes old (> 10m default).
	staleEv := seedStaleWebhookEvent(t, f.store, f.projectID, ep.ID, 20*time.Minute)
	drainSingleEvent(t, f.srv, staleEv)

	// Verify fire history recorded skipped / event_too_old with numeric details only.
	fires, err := f.store.ListTriggerFires(ctx, store.TriggerFireFilter{TriggerID: created.ID}, store.ListOptions{})
	require.NoError(t, err)
	require.Len(t, fires.Items, 1)
	fire := fires.Items[0]
	assert.Equal(t, store.TriggerFireStatusSkipped, fire.Status)
	assert.True(t, strings.HasPrefix(fire.Error, "event_too_old: "), "got error=%q", fire.Error)

	var detail map[string]int64
	require.NoError(t, json.Unmarshal([]byte(strings.TrimPrefix(fire.Error, "event_too_old: ")), &detail))
	assert.GreaterOrEqual(t, detail["age_seconds"], int64(1190))
	assert.Equal(t, int64(600), detail["max_age_seconds"])
	assert.Len(t, detail, 2)

	// Verify NO side effect (no new agent created).
	afterAgents, err := f.store.ListAgents(ctx, store.AgentFilter{ProjectID: f.projectID}, store.ListOptions{})
	require.NoError(t, err)
	assert.Equal(t, len(beforeAgents.Items), len(afterAgents.Items), "skipped dispatch_agent must not create an agent")

	// Verify metrics recorded skipped/event_too_old (not refused).
	snap := f.srv.TriggerSnapshotMetrics().GetSnapshot()
	assert.Equal(t, int64(1), snap.Fires.ByAction[store.TriggerActionDispatchAgent][store.TriggerFireStatusSkipped])
	assert.Equal(t, int64(0), snap.Fires.ByAction[store.TriggerActionDispatchAgent][store.TriggerFireStatusRefused])
	assert.Equal(t, int64(1), snap.Fires.SkippedByReason[trigger.FireSkipReasonEventTooOld])

	// Widen maxEventAgeSeconds to 3600 (1h) and drain another 20-minute-old event:
	// it must NOT be skipped as event_too_old.
	widen := 3600
	patchRec := f.doTrigger(t, f.ownerAuth, created.ID, http.MethodPatch, UpdateTriggerRequest{
		MaxEventAgeSeconds: &widen,
	})
	require.Equal(t, http.StatusOK, patchRec.Code, patchRec.Body.String())

	widenedEv := seedStaleWebhookEvent(t, f.store, f.projectID, ep.ID, 20*time.Minute)
	drainSingleEvent(t, f.srv, widenedEv)

	fires2, err := f.store.ListTriggerFires(ctx, store.TriggerFireFilter{TriggerID: created.ID, EventID: widenedEv.ID}, store.ListOptions{})
	require.NoError(t, err)
	require.Len(t, fires2.Items, 1)
	assert.False(t, trigger.IsEventTooOldReason(fires2.Items[0].Error), "widened override must allow 20m-old event; got status=%s err=%q", fires2.Items[0].Status, fires2.Items[0].Error)
}

func TestTriggerMaxEventAge_DelayedDrain_Exec(t *testing.T) {
	f := setupTriggersTestFixture(t)
	ctx := context.Background()
	setExperimentDefaultForTest(t, f.srv, experiments.ExecSchedules, true)
	setExperimentDefaultForTest(t, f.srv, conduitExperiment, true)

	ep := f.mustCreateEndpoint(t, f.ownerAuth, "exec-age-ep")

	// Seed an exec trigger directly in store (avoiding conduit live-session authoring prerequisites).
	payloadBytes, err := json.Marshal(firepayload.ScheduledExecPayload{
		AgentID:   f.targetAgent.ID,
		AgentName: f.targetAgent.Name,
		Command:   []string{"echo", "hello"},
	})
	require.NoError(t, err)
	tr := &store.Trigger{
		ID:          api.NewUUID(),
		ProjectID:   f.projectID,
		Name:        "stale-exec",
		SourceKind:  store.TriggerSourceKindWebhook,
		SourceID:    ep.ID,
		MatchTypes:  []string{"webhook.received"},
		Actions:     []store.TriggerAction{{Type: store.TriggerActionExec, Payload: string(payloadBytes)}},
		SubjectMode: store.TriggerSubjectModeNew,
		Status:      store.TriggerStatusActive,
		InitiatorAttribution: store.InitiatorAttribution{
			InitiatorPrincipalKind:  store.DelegationPrincipalUser,
			InitiatorPrincipalID:    f.owner.ID,
			InitiatorCredentialKind: store.InitiatorCredentialKindSession,
			AuthorizationRevision:   1,
		},
		AuthorityCeiling: store.EffectCeiling{
			Kind: store.EffectCeilingPrincipal,
		},
	}
	require.NoError(t, f.store.CreateTrigger(ctx, tr))

	// Drain an event 15 minutes old (> 10m default).
	staleEv := seedStaleWebhookEvent(t, f.store, f.projectID, ep.ID, 15*time.Minute)
	drainSingleEvent(t, f.srv, staleEv)

	fires, err := f.store.ListTriggerFires(ctx, store.TriggerFireFilter{TriggerID: tr.ID}, store.ListOptions{})
	require.NoError(t, err)
	require.Len(t, fires.Items, 1)
	fire := fires.Items[0]
	assert.Equal(t, store.TriggerFireStatusSkipped, fire.Status)
	assert.True(t, strings.HasPrefix(fire.Error, "event_too_old: "), "got error=%q", fire.Error)

	var detail map[string]int64
	require.NoError(t, json.Unmarshal([]byte(strings.TrimPrefix(fire.Error, "event_too_old: ")), &detail))
	assert.GreaterOrEqual(t, detail["age_seconds"], int64(890))
	assert.Equal(t, int64(600), detail["max_age_seconds"])
	assert.Len(t, detail, 2)

	// Verify NO exec run was admitted.
	runs, err := f.store.ListScheduledExecRunsByFire(ctx, []string{fire.ID})
	require.NoError(t, err)
	assert.Empty(t, runs, "skipped exec fire must not create any scheduled_exec_runs row")

	// Verify metrics recorded skipped / event_too_old.
	snap := f.srv.TriggerSnapshotMetrics().GetSnapshot()
	assert.Equal(t, int64(1), snap.Fires.ByAction[store.TriggerActionExec][store.TriggerFireStatusSkipped])
	assert.Equal(t, int64(1), snap.Fires.SkippedByReason[trigger.FireSkipReasonEventTooOld])

	// Widen maxEventAgeSeconds to 3600 and drain another 15m-old event end-to-end:
	// it must NOT be skipped as event_too_old.
	tr.MaxEventAgeSeconds = 3600
	require.NoError(t, f.store.UpdateTrigger(ctx, tr, store.TriggerFieldMask{MaxEventAgeSeconds: true}, 0, nil))
	widenedEv := seedStaleWebhookEvent(t, f.store, f.projectID, ep.ID, 15*time.Minute)
	drainSingleEvent(t, f.srv, widenedEv)

	firesWidened, err := f.store.ListTriggerFires(ctx, store.TriggerFireFilter{TriggerID: tr.ID, EventID: widenedEv.ID}, store.ListOptions{})
	require.NoError(t, err)
	require.Len(t, firesWidened.Items, 1)
	assert.False(t, trigger.IsEventTooOldReason(firesWidened.Items[0].Error), "widened exec override must allow 15m-old event; got status=%s err=%q", firesWidened.Items[0].Status, firesWidened.Items[0].Error)

	// Direct Preauthorize check for widened override and retry exemption.
	act := &execAction{srv: f.srv}
	reqWidened := hubfire.FireRequest{
		ProjectID: f.projectID,
		Authority: hubfire.RecordedAuthority{
			DefinitionKind: hubfire.DefinitionKindTrigger,
			DefinitionID:   tr.ID,
			FireID:         api.NewUUID(),
		},
		ActionType: store.TriggerActionExec,
		Payload:    string(payloadBytes),
		Attempts:   1,
		Event: &hubfire.FireEvent{
			ID:         api.NewUUID(),
			ProjectID:  f.projectID,
			SourceKind: store.TriggerSourceKindWebhook,
			SourceID:   ep.ID,
			ReceivedAt: time.Now().UTC().Add(-15 * time.Minute),
			Attributes: map[string]string{"delivery": "del-widened"},
			Trigger: &hubfire.FireTriggerRef{
				ID:                 tr.ID,
				MaxEventAgeSeconds: 3600,
			},
		},
	}
	refusal, pErr := act.Preauthorize(ctx, reqWidened)
	require.NoError(t, pErr)
	assert.Nil(t, refusal)

	// Retry of an already-admitted exec fire (Attempts: 2) is NOT skipped as event_too_old even when > 10m old.
	two := 2
	reqRetry := reqWidened
	reqRetry.Attempts = 2
	reqRetry.FireAttempts = &two
	reqRetry.Event.Trigger = &hubfire.FireTriggerRef{ID: tr.ID, MaxEventAgeSeconds: 0}
	refusalRetry, retryErr := act.Preauthorize(ctx, reqRetry)
	require.NoError(t, retryErr)
	assert.Nil(t, refusalRetry)

	// Schedule exec path unchanged: FireAt > ScheduledExecMaxWindow still skips with missed_window.
	reqSchedule := hubfire.FireRequest{
		ProjectID: f.projectID,
		Authority: hubfire.RecordedAuthority{
			DefinitionKind: hubfire.DefinitionKindSchedule,
			DefinitionID:   api.NewUUID(),
			FireID:         api.NewUUID(),
		},
		ActionType: store.TriggerActionExec,
		Payload:    string(payloadBytes),
		FireAt:     time.Now().UTC().Add(-15 * time.Minute),
	}
	_, schedErr := act.Preauthorize(ctx, reqSchedule)
	reason, skipped := asScheduledSkip(schedErr)
	assert.True(t, skipped)
	assert.Equal(t, execReasonMissedWindow, reason)
}

func TestTriggerMaxEventAge_MessageAndProviderFiresUnaffected(t *testing.T) {
	f := setupTriggersTestFixture(t)
	ctx := context.Background()
	ep := f.mustCreateEndpoint(t, f.ownerAuth, "msg-age-ep")

	// 1. Message trigger: 20-minute-old event is NOT skipped as event_too_old.
	createRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "stale-message-ok",
		Source: TriggerSourceSpec{Kind: "webhook", ID: ep.ID},
		Match:  &TriggerMatchSpec{Types: []string{"webhook.received"}},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "still delivered"},
	})
	require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())
	var created TriggerResponse
	require.NoError(t, json.Unmarshal(createRec.Body.Bytes(), &created))

	staleEv := seedStaleWebhookEvent(t, f.store, f.projectID, ep.ID, 20*time.Minute)
	drainSingleEvent(t, f.srv, staleEv)

	fires, err := f.store.ListTriggerFires(ctx, store.TriggerFireFilter{TriggerID: created.ID}, store.ListOptions{})
	require.NoError(t, err)
	require.Len(t, fires.Items, 1)
	assert.False(t, trigger.IsEventTooOldReason(fires.Items[0].Error), "message fires must be unaffected by event_too_old")

	// 2. Provider fire (github.comment) through serverTriggerCore.PreFireRefusal: unaffected.
	tr := &store.Trigger{ID: api.NewUUID(), ProjectID: f.projectID}
	oldEv := &hubfire.FireEvent{
		ID:         api.NewUUID(),
		ProjectID:  f.projectID,
		SourceKind: store.TriggerSourceKindGitHub,
		ReceivedAt: time.Now().UTC().Add(-2 * time.Hour),
	}
	reason, _, refused := (serverTriggerCore{srv: f.srv}).PreFireRefusal(ctx, tr, store.TriggerAction{
		Type: store.TriggerActionGitHubComment,
	}, oldEv)
	assert.False(t, refused)
	assert.Empty(t, reason)

	// 3. Direct dispatchAgentAction.Preauthorize on retry (Attempts: 2) is NOT skipped as event_too_old.
	dispAct := &dispatchAgentAction{srv: f.srv}
	two := 2
	retryRefusal, retryErr := dispAct.Preauthorize(ctx, hubfire.FireRequest{
		ProjectID: f.projectID,
		Authority: hubfire.RecordedAuthority{
			DefinitionKind: hubfire.DefinitionKindTrigger,
			DefinitionID:   tr.ID,
			FireID:         api.NewUUID(),
		},
		ActionType:   store.TriggerActionDispatchAgent,
		Attempts:     2,
		FireAttempts: &two,
		Event: &hubfire.FireEvent{
			ID:         api.NewUUID(),
			ProjectID:  f.projectID,
			SourceKind: store.TriggerSourceKindWebhook,
			ReceivedAt: time.Now().UTC().Add(-2 * time.Hour),
		},
	})
	require.NoError(t, retryErr)
	assert.Nil(t, retryRefusal)
}

func TestTriggerMaxEventAge_OfflineStartMessage(t *testing.T) {
	f := setupTriggersTestFixture(t)
	ctx := context.Background()
	ep := f.mustCreateEndpoint(t, f.ownerAuth, "offline-start-age-ep")

	// Seed an offline (stopped) target agent in the same project.
	offlineAgent := &store.Agent{
		ID:        api.NewUUID(),
		Slug:      "offline-target",
		Name:      "offline-target",
		ProjectID: f.projectID,
		Phase:     string(state.PhaseStopped),
		CreatedBy: f.owner.ID,
		OwnerID:   f.owner.ID,
		Ancestry:  []string{f.owner.ID},
		AppliedConfig: &store.AgentAppliedConfig{
			AgentRole: string(AgentRoleBaseline),
		},
	}
	require.NoError(t, f.store.CreateAgent(ctx, offlineAgent))

	// 1. Stale message with offline:"start" targeting an ONLINE agent is delivered
	// (no agent start needed, so the age bound does not skip it).
	onlineRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "offline-start-online-target",
		Source: TriggerSourceSpec{Kind: "webhook", ID: ep.ID},
		Match:  &TriggerMatchSpec{Types: []string{"webhook.online"}},
		Action: TriggerActionSpec{
			Type:     "message",
			AgentID:  f.targetAgent.ID,
			Message:  "deliver to online agent",
			Offline:  "start",
			Template: "default",
		},
	})
	require.Equal(t, http.StatusCreated, onlineRec.Code, onlineRec.Body.String())
	var onlineTrig TriggerResponse
	require.NoError(t, json.Unmarshal(onlineRec.Body.Bytes(), &onlineTrig))

	onlineEv := &store.TriggerEvent{
		ID:         api.NewUUID(),
		ProjectID:  f.projectID,
		SourceKind: store.TriggerSourceKindWebhook,
		SourceID:   ep.ID,
		Type:       "webhook.online",
		Subject:    "subj-online",
		DedupKey:   "dedup-" + api.NewUUID(),
		OccurredAt: time.Now().UTC().Add(-20 * time.Minute),
		ReceivedAt: time.Now().UTC().Add(-20 * time.Minute),
		Attributes: map[string]string{"delivery": "del-" + api.NewUUID()},
		Headers:    map[string]string{},
		Payload:    `{"ok":true}`,
		Status:     store.TriggerEventStatusPending,
	}
	require.NoError(t, f.store.CreateTriggerEvent(ctx, onlineEv))
	drainSingleEvent(t, f.srv, onlineEv)

	onlineFires, err := f.store.ListTriggerFires(ctx, store.TriggerFireFilter{TriggerID: onlineTrig.ID, EventID: onlineEv.ID}, store.ListOptions{})
	require.NoError(t, err)
	require.Len(t, onlineFires.Items, 1)
	assert.False(t, trigger.IsEventTooOldReason(onlineFires.Items[0].Error), "online target must not be skipped as event_too_old; got status=%s err=%q", onlineFires.Items[0].Status, onlineFires.Items[0].Error)
	assert.NotEqual(t, store.TriggerFireStatusSkipped, onlineFires.Items[0].Status)

	// 2. Stale message with offline:"start" targeting an OFFLINE agent is skipped
	// with event_too_old, creates no agent, and records skipped in metrics.
	offlineRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "offline-start-offline-target",
		Source: TriggerSourceSpec{Kind: "webhook", ID: ep.ID},
		Match:  &TriggerMatchSpec{Types: []string{"webhook.offline"}},
		Action: TriggerActionSpec{
			Type:     "message",
			AgentID:  offlineAgent.ID,
			Message:  "start offline agent",
			Offline:  "start",
			Template: "default",
		},
	})
	require.Equal(t, http.StatusCreated, offlineRec.Code, offlineRec.Body.String())
	var offlineTrig TriggerResponse
	require.NoError(t, json.Unmarshal(offlineRec.Body.Bytes(), &offlineTrig))

	beforeAgents, err := f.store.ListAgents(ctx, store.AgentFilter{ProjectID: f.projectID}, store.ListOptions{})
	require.NoError(t, err)

	offlineEv := &store.TriggerEvent{
		ID:         api.NewUUID(),
		ProjectID:  f.projectID,
		SourceKind: store.TriggerSourceKindWebhook,
		SourceID:   ep.ID,
		Type:       "webhook.offline",
		Subject:    "subj-offline",
		DedupKey:   "dedup-" + api.NewUUID(),
		OccurredAt: time.Now().UTC().Add(-20 * time.Minute),
		ReceivedAt: time.Now().UTC().Add(-20 * time.Minute),
		Attributes: map[string]string{"delivery": "del-" + api.NewUUID()},
		Headers:    map[string]string{},
		Payload:    `{"ok":true}`,
		Status:     store.TriggerEventStatusPending,
	}
	require.NoError(t, f.store.CreateTriggerEvent(ctx, offlineEv))
	drainSingleEvent(t, f.srv, offlineEv)

	offlineFires, err := f.store.ListTriggerFires(ctx, store.TriggerFireFilter{TriggerID: offlineTrig.ID, EventID: offlineEv.ID}, store.ListOptions{})
	require.NoError(t, err)
	require.Len(t, offlineFires.Items, 1)
	assert.Equal(t, store.TriggerFireStatusSkipped, offlineFires.Items[0].Status)
	assert.True(t, trigger.IsEventTooOldReason(offlineFires.Items[0].Error), "got err=%q", offlineFires.Items[0].Error)

	afterAgents, err := f.store.ListAgents(ctx, store.AgentFilter{ProjectID: f.projectID}, store.ListOptions{})
	require.NoError(t, err)
	assert.Equal(t, len(beforeAgents.Items), len(afterAgents.Items), "skipped offline-start message must not create an agent")

	snap := f.srv.TriggerSnapshotMetrics().GetSnapshot()
	assert.Equal(t, int64(1), snap.Fires.ByAction[store.TriggerActionMessage][store.TriggerFireStatusSkipped])
	assert.Equal(t, int64(1), snap.Fires.SkippedByReason[trigger.FireSkipReasonEventTooOld])

	// 3. Widened override (3600s) lets the 20m-old offline start through.
	widen := 3600
	patchRec := f.doTrigger(t, f.ownerAuth, offlineTrig.ID, http.MethodPatch, UpdateTriggerRequest{
		MaxEventAgeSeconds: &widen,
	})
	require.Equal(t, http.StatusOK, patchRec.Code, patchRec.Body.String())

	widenedOfflineEv := &store.TriggerEvent{
		ID:         api.NewUUID(),
		ProjectID:  f.projectID,
		SourceKind: store.TriggerSourceKindWebhook,
		SourceID:   ep.ID,
		Type:       "webhook.offline",
		Subject:    "subj-offline-wide",
		DedupKey:   "dedup-" + api.NewUUID(),
		OccurredAt: time.Now().UTC().Add(-20 * time.Minute),
		ReceivedAt: time.Now().UTC().Add(-20 * time.Minute),
		Attributes: map[string]string{"delivery": "del-" + api.NewUUID()},
		Headers:    map[string]string{},
		Payload:    `{"ok":true}`,
		Status:     store.TriggerEventStatusPending,
	}
	require.NoError(t, f.store.CreateTriggerEvent(ctx, widenedOfflineEv))
	drainSingleEvent(t, f.srv, widenedOfflineEv)

	widenedFires, err := f.store.ListTriggerFires(ctx, store.TriggerFireFilter{TriggerID: offlineTrig.ID, EventID: widenedOfflineEv.ID}, store.ListOptions{})
	require.NoError(t, err)
	require.Len(t, widenedFires.Items, 1)
	assert.False(t, trigger.IsEventTooOldReason(widenedFires.Items[0].Error), "widened override must allow offline start; got status=%s err=%q", widenedFires.Items[0].Status, widenedFires.Items[0].Error)
}

func TestTriggerMaxEventAge_QueueItemRetryBeforeAdmission(t *testing.T) {
	f := setupTriggersTestFixture(t)
	ctx := context.Background()
	setExperimentDefaultForTest(t, f.srv, experiments.ExecSchedules, true)
	setExperimentDefaultForTest(t, f.srv, conduitExperiment, true)

	ep := f.mustCreateEndpoint(t, f.ownerAuth, "queue-retry-age-ep")

	// Seed both a dispatch_agent trigger and an exec trigger on the same endpoint.
	dispatchRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "queue-retry-dispatch",
		Source: TriggerSourceSpec{Kind: "webhook", ID: ep.ID},
		Match:  &TriggerMatchSpec{Types: []string{"webhook.received"}},
		Action: TriggerActionSpec{
			Type:     "dispatch_agent",
			Template: "default",
			Task:     "handle retry",
		},
	})
	require.Equal(t, http.StatusCreated, dispatchRec.Code, dispatchRec.Body.String())
	var dispatchTrig TriggerResponse
	require.NoError(t, json.Unmarshal(dispatchRec.Body.Bytes(), &dispatchTrig))

	execPayload, err := json.Marshal(firepayload.ScheduledExecPayload{
		AgentID:   f.targetAgent.ID,
		AgentName: f.targetAgent.Name,
		Command:   []string{"echo", "retry"},
	})
	require.NoError(t, err)
	execTrig := &store.Trigger{
		ID:          api.NewUUID(),
		ProjectID:   f.projectID,
		Name:        "queue-retry-exec",
		SourceKind:  store.TriggerSourceKindWebhook,
		SourceID:    ep.ID,
		MatchTypes:  []string{"webhook.received"},
		Actions:     []store.TriggerAction{{Type: store.TriggerActionExec, Payload: string(execPayload)}},
		SubjectMode: store.TriggerSubjectModeNew,
		Status:      store.TriggerStatusActive,
		InitiatorAttribution: store.InitiatorAttribution{
			InitiatorPrincipalKind:  store.DelegationPrincipalUser,
			InitiatorPrincipalID:    f.owner.ID,
			InitiatorCredentialKind: store.InitiatorCredentialKindSession,
			AuthorizationRevision:   1,
		},
		AuthorityCeiling: store.EffectCeiling{Kind: store.EffectCeilingPrincipal},
	}
	require.NoError(t, f.store.CreateTrigger(ctx, execTrig))

	beforeAgents, err := f.store.ListAgents(ctx, store.AgentFilter{ProjectID: f.projectID}, store.ListOptions{})
	require.NoError(t, err)

	// Drain a 20m-old event as durablequeue.Item{Attempts: 2} while fire.Attempts == 0.
	// Neither dispatch_agent nor exec may bypass the first-admission age bound.
	staleEv := seedStaleWebhookEvent(t, f.store, f.projectID, ep.ID, 20*time.Minute)
	drainSingleEventWithAttempts(t, f.srv, staleEv, 2)

	dispatchFires, err := f.store.ListTriggerFires(ctx, store.TriggerFireFilter{TriggerID: dispatchTrig.ID, EventID: staleEv.ID}, store.ListOptions{})
	require.NoError(t, err)
	require.Len(t, dispatchFires.Items, 1)
	assert.Equal(t, store.TriggerFireStatusSkipped, dispatchFires.Items[0].Status)
	assert.True(t, trigger.IsEventTooOldReason(dispatchFires.Items[0].Error), "got err=%q", dispatchFires.Items[0].Error)

	execFires, err := f.store.ListTriggerFires(ctx, store.TriggerFireFilter{TriggerID: execTrig.ID, EventID: staleEv.ID}, store.ListOptions{})
	require.NoError(t, err)
	require.Len(t, execFires.Items, 1)
	assert.Equal(t, store.TriggerFireStatusSkipped, execFires.Items[0].Status)
	assert.True(t, trigger.IsEventTooOldReason(execFires.Items[0].Error), "got err=%q", execFires.Items[0].Error)

	afterAgents, err := f.store.ListAgents(ctx, store.AgentFilter{ProjectID: f.projectID}, store.ListOptions{})
	require.NoError(t, err)
	assert.Equal(t, len(beforeAgents.Items), len(afterAgents.Items))

	runs, err := f.store.ListScheduledExecRunsByFire(ctx, []string{execFires.Items[0].ID})
	require.NoError(t, err)
	assert.Empty(t, runs)
}

func TestTriggerMaxEventAge_SimulateAndPreviewAction(t *testing.T) {
	f := setupTriggersTestFixture(t)
	ctx := context.Background()
	setExperimentDefaultForTest(t, f.srv, experiments.ExecSchedules, true)
	setExperimentDefaultForTest(t, f.srv, conduitExperiment, true)

	ep := f.mustCreateEndpoint(t, f.ownerAuth, "sim-age-ep")

	// 1. Direct previewFireAction on a stale dispatch_agent request reports Authority == "skipped".
	dispPayload, err := json.Marshal(DispatchAgentEventPayload{
		Template: "default",
		Task:     "preview stale",
	})
	require.NoError(t, err)
	directPrev := f.srv.previewFireAction(ctx, hubfire.FireRequest{
		ProjectID: f.projectID,
		Authority: hubfire.RecordedAuthority{
			Attribution: store.InitiatorAttribution{
				InitiatorPrincipalKind:  store.DelegationPrincipalUser,
				InitiatorPrincipalID:    f.owner.ID,
				InitiatorCredentialKind: store.InitiatorCredentialKindSession,
				AuthorizationRevision:   1,
			},
			Ceiling:        store.EffectCeiling{Kind: store.EffectCeilingPrincipal},
			DefinitionKind: hubfire.DefinitionKindTrigger,
			DefinitionID:   api.NewUUID(),
		},
		ActionType: store.TriggerActionDispatchAgent,
		Payload:    string(dispPayload),
		Event: &hubfire.FireEvent{
			ID:         api.NewUUID(),
			ProjectID:  f.projectID,
			SourceKind: store.TriggerSourceKindWebhook,
			SourceID:   ep.ID,
			ReceivedAt: time.Now().UTC().Add(-20 * time.Minute),
		},
	})
	assert.Equal(t, "skipped", directPrev.Authority)
	assert.True(t, trigger.IsEventTooOldReason(directPrev.Note), "got note=%q", directPrev.Note)

	// 2. Dry-run simulate on an exec trigger honours tr.MaxEventAgeSeconds (both widen and narrow).
	execPayload, err := json.Marshal(firepayload.ScheduledExecPayload{
		AgentID:   f.targetAgent.ID,
		AgentName: f.targetAgent.Name,
		Command:   []string{"echo", "sim"},
	})
	require.NoError(t, err)

	widenedExec := &store.Trigger{
		ID:                 api.NewUUID(),
		ProjectID:          f.projectID,
		Name:               "sim-exec-wide",
		SourceKind:         store.TriggerSourceKindWebhook,
		SourceID:           ep.ID,
		MatchTypes:         []string{"webhook.received"},
		Actions:            []store.TriggerAction{{Type: store.TriggerActionExec, Payload: string(execPayload)}},
		SubjectMode:        store.TriggerSubjectModeNew,
		MaxEventAgeSeconds: 3600,
		Status:             store.TriggerStatusActive,
		InitiatorAttribution: store.InitiatorAttribution{
			InitiatorPrincipalKind:  store.DelegationPrincipalUser,
			InitiatorPrincipalID:    f.owner.ID,
			InitiatorCredentialKind: store.InitiatorCredentialKindSession,
			AuthorizationRevision:   1,
		},
		AuthorityCeiling: store.EffectCeiling{Kind: store.EffectCeilingPrincipal},
	}
	require.NoError(t, f.store.CreateTrigger(ctx, widenedExec))

	narrowedExec := &store.Trigger{
		ID:                 api.NewUUID(),
		ProjectID:          f.projectID,
		Name:               "sim-exec-narrow",
		SourceKind:         store.TriggerSourceKindWebhook,
		SourceID:           ep.ID,
		MatchTypes:         []string{"webhook.received"},
		Actions:            []store.TriggerAction{{Type: store.TriggerActionExec, Payload: string(execPayload)}},
		SubjectMode:        store.TriggerSubjectModeNew,
		MaxEventAgeSeconds: 60,
		Status:             store.TriggerStatusActive,
		InitiatorAttribution: store.InitiatorAttribution{
			InitiatorPrincipalKind:  store.DelegationPrincipalUser,
			InitiatorPrincipalID:    f.owner.ID,
			InitiatorCredentialKind: store.InitiatorCredentialKindSession,
			AuthorizationRevision:   1,
		},
		AuthorityCeiling: store.EffectCeiling{Kind: store.EffectCeilingPrincipal},
	}
	require.NoError(t, f.store.CreateTrigger(ctx, narrowedExec))

	// 20m-old event against widened (3600s) exec trigger: must NOT preview skipped/event_too_old.
	ev20m := seedStaleWebhookEvent(t, f.store, f.projectID, ep.ID, 20*time.Minute)
	simWideRec := f.doTrigger(t, f.ownerAuth, "simulate", http.MethodPost, triggerhandlers.SimulateTriggersRequest{
		EventID:    ev20m.ID,
		TriggerIDs: []string{widenedExec.ID},
	})
	require.Equal(t, http.StatusOK, simWideRec.Code, simWideRec.Body.String())
	var simWide triggerhandlers.SimulateTriggersResponse
	require.NoError(t, json.Unmarshal(simWideRec.Body.Bytes(), &simWide))
	require.Len(t, simWide.Candidates, 1)
	require.Len(t, simWide.Candidates[0].Actions, 1)
	assert.False(t, trigger.IsEventTooOldReason(simWide.Candidates[0].Actions[0].Note), "widened exec simulate must not preview event_too_old; got authority=%s note=%q", simWide.Candidates[0].Actions[0].Authority, simWide.Candidates[0].Actions[0].Note)

	// 2m-old event against narrowed (60s) exec trigger: must preview authority="skipped" with event_too_old.
	ev2m := seedStaleWebhookEvent(t, f.store, f.projectID, ep.ID, 2*time.Minute)
	// Avoid the 250ms per-project simulate rate limit between back-to-back calls.
	time.Sleep(300 * time.Millisecond)
	simNarrowRec := f.doTrigger(t, f.ownerAuth, "simulate", http.MethodPost, triggerhandlers.SimulateTriggersRequest{
		EventID:    ev2m.ID,
		TriggerIDs: []string{narrowedExec.ID},
	})
	require.Equal(t, http.StatusOK, simNarrowRec.Code, simNarrowRec.Body.String())
	var simNarrow triggerhandlers.SimulateTriggersResponse
	require.NoError(t, json.Unmarshal(simNarrowRec.Body.Bytes(), &simNarrow))
	require.Len(t, simNarrow.Candidates, 1)
	require.Len(t, simNarrow.Candidates[0].Actions, 1)
	assert.Equal(t, trigger.ActionCheckSkipped, simNarrow.Candidates[0].Actions[0].Authority)
	assert.True(t, trigger.IsEventTooOldReason(simNarrow.Candidates[0].Actions[0].Note), "got note=%q", simNarrow.Candidates[0].Actions[0].Note)
}
