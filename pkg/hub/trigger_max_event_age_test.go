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

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/durablequeue"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/firepayload"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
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
		Attempts:  1,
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

	// Widen maxEventAgeSeconds to 3600 -> 15m-old event passes Preauthorize (not skipped as event_too_old).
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
