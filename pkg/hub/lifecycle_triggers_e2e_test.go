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

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/rulefacts"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetryemit"
)

func setLifecycleExperimentsForTest(t *testing.T, srv *Server, overrides map[string]bool) {
	t.Helper()
	var active []experiments.Experiment
	for _, e := range srv.experimentRegistry().All() {
		if v, ok := overrides[e.Name]; ok {
			e.Default = v
		}
		active = append(active, e)
	}
	reg, err := experiments.NewRegistry(active, nil)
	require.NoError(t, err)
	srv.experiments = reg
	srv.reconcileLifecycleEvents(context.Background())
	srv.reconcileTriggerDrainer(context.Background())
}

func TestLifecycleTriggers_E2E_StoppedErroredStalledAndContentFree(t *testing.T) {
	ctx := context.Background()
	f := setupTriggersTestFixture(t)
	srv := f.srv
	s := f.store
	ls, ok := s.(lifecycleEventStore)
	require.True(t, ok)

	srv.config.HubIDPinned = true
	sink := telemetryemit.NewMemorySink()
	counters := telemetryemit.NewMemoryCounters()
	srv.SetLifecycleEventsSink(sink, counters)

	// A1: With hub.lifecycle_triggers OFF (hub.lifecycle_events ON), transitions
	// produce telemetry outbox rows with NULL trigger_ext and zero agent_lifecycle
	// trigger events.
	setLifecycleExperimentsForTest(t, srv, map[string]bool{
		experiments.Triggers:          true,
		experiments.LifecycleEvents:   true,
		experiments.LifecycleTriggers: false,
	})
	_ = srv.startLifecycleEvents(ctx)
	t.Cleanup(func() { srv.stopLifecycleEvents(ctx) })

	agOff := &store.Agent{
		ID:        uuid.NewString(),
		Slug:      "flag-off-worker",
		Name:      "SENTINEL_NAME_OFF",
		ProjectID: f.projectID,
		Phase:     string(state.PhaseCreated),
		RunID:     "run-off-1",
	}
	require.NoError(t, s.CreateAgent(ctx, agOff))
	_, err := s.SetAgentRunID(ctx, agOff.ID, "run-off-1", nil)
	require.NoError(t, err)
	require.NoError(t, s.UpdateAgentStatus(ctx, agOff.ID, store.AgentStatusUpdate{
		Phase:      string(state.PhaseRunning),
		Activity:   string(state.ActivityWorking),
		StartWrite: true,
	}))
	require.NoError(t, s.UpdateAgentStatus(ctx, agOff.ID, store.AgentStatusUpdate{
		Phase:   string(state.PhaseStopped),
		IfRunID: "run-off-1",
	}))

	// Wait briefly for drainer or run one explicit drain pass.
	require.Eventually(t, func() bool {
		st, err := ls.LifecycleOutboxStats(ctx)
		return err == nil && st.Pending == 0
	}, 5*time.Second, 20*time.Millisecond)

	evsOff, err := s.ListTriggerEvents(ctx, store.TriggerEventFilter{
		ProjectID:  f.projectID,
		SourceKind: store.TriggerSourceKindAgentLifecycle,
	}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	assert.Empty(t, evsOff.Items, "A1: flag off must emit zero agent_lifecycle trigger events")

	// Enable hub.lifecycle_triggers and author a trigger matching agent.stopped
	// with rule event.attributes["stage"] == "stopped".
	setLifecycleExperimentsForTest(t, srv, map[string]bool{
		experiments.Triggers:          true,
		experiments.LifecycleEvents:   true,
		experiments.LifecycleTriggers: true,
	})

	// Create trigger via HTTP API (verifying source.id forced to project_id).
	createBody := map[string]any{
		"name": "on-agent-stopped",
		"source": map[string]any{
			"kind": store.TriggerSourceKindAgentLifecycle,
		},
		"match": map[string]any{
			"types": []string{"agent.stopped", "agent.errored", "agent.stalled"},
			"rules": []map[string]any{
				{"dialect": "cel", "expr": `event.attributes["stage"] == "stopped"`},
			},
		},
		"action": map[string]any{
			"type":    store.TriggerActionMessage,
			"agentId": f.targetAgent.ID,
			"message": "agent stopped notice",
		},
	}
	rec := doRequestAsUser(t, srv, f.owner, http.MethodPost, "/api/v1/projects/"+f.projectID+"/triggers", createBody)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var trigResp TriggerResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &trigResp))
	assert.Equal(t, f.projectID, trigResp.Source.ID, "source.id must be forced to project_id")

	// Create an agent with sentinel free-text values for A5 content-free canary.
	const (
		sentinelName         = "CANARY_AGENT_DISPLAY_NAME_8606"
		sentinelMsg          = "CANARY_STATUS_MESSAGE_8606"
		sentinelAnnotation   = "CANARY_ANNOTATION_VALUE_8606"
		sentinelAncestorUser = "CANARY_ANCESTOR_PRINCIPAL_8606"
	)
	sentinelOwnerID := uuid.NewString()
	agOn := &store.Agent{
		ID:          uuid.NewString(),
		Slug:        "canary-worker",
		Name:        sentinelName,
		Message:     sentinelMsg,
		OwnerID:     sentinelOwnerID,
		Ancestry:    []string{sentinelAncestorUser},
		Annotations: map[string]string{"scion.dev/canary": sentinelAnnotation},
		Template:    "developer",
		Labels:      map[string]string{"team": "triggers"},
		ProjectID:   f.projectID,
		Phase:       string(state.PhaseCreated),
		RunID:       "run-on-1",
	}
	require.NoError(t, s.CreateAgent(ctx, agOn))
	_, err = s.SetAgentRunID(ctx, agOn.ID, "run-on-1", nil)
	require.NoError(t, err)
	require.NoError(t, s.UpdateAgentStatus(ctx, agOn.ID, store.AgentStatusUpdate{
		Phase:      string(state.PhaseRunning),
		Activity:   string(state.ActivityWorking),
		StartWrite: true,
	}))
	// 1) Stall transition -> agent.stalled.
	require.NoError(t, s.UpdateAgentStatus(ctx, agOn.ID, store.AgentStatusUpdate{
		Activity: string(state.ActivityStalled),
	}))
	// 2) Stop agent -> agent.stopped.
	require.NoError(t, s.UpdateAgentStatus(ctx, agOn.ID, store.AgentStatusUpdate{
		Phase:   string(state.PhaseStopped),
		IfRunID: "run-on-1",
	}))
	// 3) Error another agent -> agent.errored.
	agErr := &store.Agent{
		ID:        uuid.NewString(),
		Slug:      "err-worker",
		Name:      "Error Worker",
		ProjectID: f.projectID,
		Phase:     string(state.PhaseCreated),
		RunID:     "run-err-1",
	}
	require.NoError(t, s.CreateAgent(ctx, agErr))
	_, err = s.SetAgentRunID(ctx, agErr.ID, "run-err-1", nil)
	require.NoError(t, err)
	require.NoError(t, s.UpdateAgentStatus(ctx, agErr.ID, store.AgentStatusUpdate{
		Phase:      string(state.PhaseRunning),
		Activity:   string(state.ActivityWorking),
		StartWrite: true,
	}))
	require.NoError(t, s.UpdateAgentStatus(ctx, agErr.ID, store.AgentStatusUpdate{
		Phase:   string(state.PhaseError),
		IfRunID: "run-err-1",
	}))

	// Wait for outbox drainer to tee all staged events:
	// canary (created, started, stalled, stopped) + agErr (created, started, errored) = 7.
	var evs []store.TriggerEvent
	require.Eventually(t, func() bool {
		res, lErr := s.ListTriggerEvents(ctx, store.TriggerEventFilter{
			ProjectID:  f.projectID,
			SourceKind: store.TriggerSourceKindAgentLifecycle,
		}, store.ListOptions{Limit: 20})
		if lErr != nil {
			return false
		}
		evs = res.Items
		return len(evs) == 7
	}, 5*time.Second, 25*time.Millisecond)

	typesSeen := map[string]store.TriggerEvent{}
	for _, ev := range evs {
		typesSeen[ev.Type] = ev
		assert.Equal(t, f.projectID, ev.SourceID)
		assert.Equal(t, string(rulefacts.OriginSystem), ev.Origin)
		assert.Empty(t, ev.Payload)
		assert.Empty(t, ev.Facts)
		raw, mErr := json.Marshal(ev)
		require.NoError(t, mErr)
		assert.NotContains(t, string(raw), sentinelName, "A5: agent.Name must never appear in trigger event bytes")
		assert.NotContains(t, string(raw), sentinelMsg, "A5: agent.Message must never appear in trigger event bytes")
		assert.NotContains(t, string(raw), sentinelAnnotation, "A5: agent.Annotations must never appear in trigger event bytes")
		assert.NotContains(t, string(raw), sentinelOwnerID, "A5: agent.OwnerID must never appear in trigger event bytes")
		assert.NotContains(t, string(raw), sentinelAncestorUser, "A5: non-parent agent.Ancestry entries must never appear in trigger event bytes")
	}
	require.Contains(t, typesSeen, "agent.stalled")
	require.Contains(t, typesSeen, "agent.stopped")
	require.Contains(t, typesSeen, "agent.errored")
	assert.Equal(t, "canary-worker", typesSeen["agent.stopped"].Attributes["agent_slug"])
	assert.Equal(t, "developer", typesSeen["agent.stopped"].Attributes["template"])
	assert.Equal(t, []string{"team=triggers"}, typesSeen["agent.stopped"].Lists["labels"])

	// Evaluate the stored agent.stopped event against the authored trigger to prove
	// the rule matches and would fire, while agent.errored does not match.
	trObj, err := s.GetTrigger(ctx, trigResp.ID)
	require.NoError(t, err)
	stopEv := typesSeen["agent.stopped"]
	evalStop, err := trigger.Evaluate(ctx, trigger.EvalInput{
		Event:       trigger.FireEventFromStored(&stopEv, nil),
		StoredEvent: &stopEv,
		Triggers:    []*store.Trigger{trObj},
		Mode:        trigger.EvalDryRun,
	}, trigger.EvalDeps{
		Rules:            srv.triggerRules,
		Experiment:       srv.experimentEnabled,
		SourceAuthorizer: serverTriggerCore{srv: srv},
	})
	require.NoError(t, err)
	require.Len(t, evalStop.Candidates, 1)
	assert.Equal(t, trigger.CandidateOutcomeMatched, evalStop.Candidates[0].Outcome)

	errEv := typesSeen["agent.errored"]
	evalErr, err := trigger.Evaluate(ctx, trigger.EvalInput{
		Event:       trigger.FireEventFromStored(&errEv, nil),
		StoredEvent: &errEv,
		Triggers:    []*store.Trigger{trObj},
		Mode:        trigger.EvalDryRun,
	}, trigger.EvalDeps{
		Rules:            srv.triggerRules,
		Experiment:       srv.experimentEnabled,
		SourceAuthorizer: serverTriggerCore{srv: srv},
	})
	require.NoError(t, err)
	require.Len(t, evalErr.Candidates, 1)
	assert.Equal(t, trigger.CandidateOutcomeNoMatch, evalErr.Candidates[0].Outcome)
}

func TestLifecycleTriggers_E2E_TriggerOnlyModeAndRedeliveryDedup(t *testing.T) {
	ctx := context.Background()
	f := setupTriggersTestFixture(t)
	srv := f.srv
	s := f.store
	ls, ok := s.(lifecycleEventStore)
	require.True(t, ok)

	// A2: NO telemetry sink configured (nil), hub.lifecycle_events OFF,
	// hub.lifecycle_triggers ON -> observer enabled, sink_kind == "none", drainer drains via DiscardSink.
	srv.config.HubIDPinned = true
	counters := telemetryemit.NewMemoryCounters()
	srv.SetLifecycleEventsSink(nil, counters)
	setLifecycleExperimentsForTest(t, srv, map[string]bool{
		experiments.Triggers:                  true,
		experiments.LifecycleEvents:           false,
		experiments.LifecycleTriggers:         true,
		experiments.TokenomicsAnalyticsExport: true,
	})
	_ = srv.startLifecycleEvents(ctx)
	t.Cleanup(func() { srv.stopLifecycleEvents(ctx) })

	assert.True(t, ls.AgentWriteObserverInstalled(), "A2: observer must install in trigger-only mode")
	assert.Equal(t, int64(1), counters.Get(telemetryemit.MetricSinkKind, telemetryemit.SinkKindNone))
	assert.Equal(t, int64(1), counters.Get(telemetryemit.MetricObserverState, telemetryemit.ObserverStateEnabled))

	ag := &store.Agent{
		ID:        uuid.NewString(),
		Slug:      "trig-only-worker",
		Name:      "Trigger Only Worker",
		ProjectID: f.projectID,
		Phase:     string(state.PhaseCreated),
		RunID:     "run-to-1",
	}
	require.NoError(t, s.CreateAgent(ctx, ag))
	_, err := s.SetAgentRunID(ctx, ag.ID, "run-to-1", nil)
	require.NoError(t, err)
	require.NoError(t, s.UpdateAgentStatus(ctx, ag.ID, store.AgentStatusUpdate{
		Phase:      string(state.PhaseRunning),
		Activity:   string(state.ActivityWorking),
		StartWrite: true,
	}))
	require.NoError(t, s.UpdateAgentStatus(ctx, ag.ID, store.AgentStatusUpdate{
		Phase:   string(state.PhaseStopped),
		IfRunID: "run-to-1",
	}))

	// Expect 3 trigger-only events: created, started, stopped.
	require.Eventually(t, func() bool {
		st, err := ls.LifecycleOutboxStats(ctx)
		if err != nil || st.Pending != 0 {
			return false
		}
		evs, err := s.ListTriggerEvents(ctx, store.TriggerEventFilter{
			ProjectID:  f.projectID,
			SourceKind: store.TriggerSourceKindAgentLifecycle,
		}, store.ListOptions{Limit: 10})
		return err == nil && len(evs.Items) == 3
	}, 5*time.Second, 25*time.Millisecond)

	// A3: redelivering the exact same outbox row via emitLifecycleTriggerEvent
	// is idempotent (ErrAlreadyExists -> nil) and produces no duplicate event.
	evsBefore, err := s.ListTriggerEvents(ctx, store.TriggerEventFilter{
		ProjectID:  f.projectID,
		SourceKind: store.TriggerSourceKindAgentLifecycle,
	}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, evsBefore.Items, 3)
	var stopEv *store.TriggerEvent
	for i := range evsBefore.Items {
		if evsBefore.Items[i].Type == "agent.stopped" {
			stopEv = &evsBefore.Items[i]
			break
		}
	}
	require.NotNil(t, stopEv, "expected agent.stopped event")
	dupRow := store.LifecycleOutboxRow{
		EventID:    stopEv.DedupKey,
		AgentID:    ag.ID,
		CreatedAt:  time.Now().UTC(),
		TriggerExt: []byte(`{"v":1,"stage":"stopped","project_id":"` + f.projectID + `","transition":"stopped","stop_kind":"stopped"}`),
	}
	require.NoError(t, emitLifecycleTriggerEvent(ctx, srv, dupRow))
	evsAfter, err := s.ListTriggerEvents(ctx, store.TriggerEventFilter{
		ProjectID:  f.projectID,
		SourceKind: store.TriggerSourceKindAgentLifecycle,
	}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	assert.Len(t, evsAfter.Items, 3, "A3: redelivery must not create a duplicate event")
}

func TestLifecycleTriggers_E2E_CrossProjectRefusedAndSourceIDEnforced(t *testing.T) {
	ctx := context.Background()
	f := setupTriggersTestFixture(t)
	srv := f.srv
	s := f.store

	setLifecycleExperimentsForTest(t, srv, map[string]bool{
		experiments.Triggers:          true,
		experiments.LifecycleTriggers: true,
	})

	otherProj := &store.Project{ID: uuid.NewString(), Name: "Other Project", Slug: "other-proj-8606"}
	require.NoError(t, s.CreateProject(ctx, otherProj))

	// A6: authoring with another project's source.id is rejected with 400.
	badBody := map[string]any{
		"name": "cross-project-attempt",
		"source": map[string]any{
			"kind": store.TriggerSourceKindAgentLifecycle,
			"id":   otherProj.ID,
		},
		"match": map[string]any{
			"types": []string{"agent.stopped"},
		},
		"action": map[string]any{
			"type":    store.TriggerActionMessage,
			"agentId": f.targetAgent.ID,
			"message": "hi",
		},
	}
	rec := doRequestAsUser(t, srv, f.owner, http.MethodPost, "/api/v1/projects/"+f.projectID+"/triggers", badBody)
	assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	assert.True(t, strings.Contains(rec.Body.String(), "source.id"), rec.Body.String())

	// A6: authorizer refuses a forged cross-project event (ev.SourceID != ev.ProjectID).
	okAuth, err := authorizeLifecycleEventSource(ctx, srv, &store.TriggerEvent{
		ProjectID:  f.projectID,
		SourceKind: store.TriggerSourceKindAgentLifecycle,
		SourceID:   otherProj.ID,
	})
	require.NoError(t, err)
	assert.False(t, okAuth, "A6: cross-project event must be refused by authorizer")

	okSame, err := authorizeLifecycleEventSource(ctx, srv, &store.TriggerEvent{
		ProjectID:  f.projectID,
		SourceKind: store.TriggerSourceKindAgentLifecycle,
		SourceID:   f.projectID,
	})
	require.NoError(t, err)
	assert.True(t, okSame, "same-project event must be authorized")
}

func TestLifecycleTriggers_E2E_TriggerOnlyWithConfiguredSinkEmitsZeroTelemetry(t *testing.T) {
	ctx := context.Background()
	f := setupTriggersTestFixture(t)
	srv := f.srv
	s := f.store
	ls, ok := s.(lifecycleEventStore)
	require.True(t, ok)

	// Non-nil telemetry sink configured on Server (as cmd/server_lifecycle_sink.go
	// wires at startup), with hub.lifecycle_events OFF and hub.lifecycle_triggers ON.
	srv.config.HubIDPinned = true
	sink := telemetryemit.NewMemorySink()
	counters := telemetryemit.NewMemoryCounters()
	srv.SetLifecycleEventsSink(sink, counters)
	setLifecycleExperimentsForTest(t, srv, map[string]bool{
		experiments.Triggers:                  true,
		experiments.LifecycleEvents:           false,
		experiments.LifecycleTriggers:         true,
		experiments.TokenomicsAnalyticsExport: true,
	})
	_ = srv.startLifecycleEvents(ctx)
	t.Cleanup(func() { srv.stopLifecycleEvents(ctx) })

	// Agent 1: create -> start -> stall -> stop.
	ag1 := &store.Agent{
		ID:        uuid.NewString(),
		Slug:      "trig-sink-worker-1",
		Name:      "Trigger Sink Worker 1",
		ProjectID: f.projectID,
		Phase:     string(state.PhaseCreated),
		RunID:     "run-sink-1",
	}
	require.NoError(t, s.CreateAgent(ctx, ag1))
	_, err := s.SetAgentRunID(ctx, ag1.ID, "run-sink-1", nil)
	require.NoError(t, err)
	require.NoError(t, s.UpdateAgentStatus(ctx, ag1.ID, store.AgentStatusUpdate{
		Phase:      string(state.PhaseRunning),
		Activity:   string(state.ActivityWorking),
		StartWrite: true,
	}))
	require.NoError(t, s.UpdateAgentStatus(ctx, ag1.ID, store.AgentStatusUpdate{
		Activity: string(state.ActivityStalled),
	}))
	require.NoError(t, s.UpdateAgentStatus(ctx, ag1.ID, store.AgentStatusUpdate{
		Phase:   string(state.PhaseStopped),
		IfRunID: "run-sink-1",
	}))

	// Agent 2: create -> start -> error.
	ag2 := &store.Agent{
		ID:        uuid.NewString(),
		Slug:      "trig-sink-worker-2",
		Name:      "Trigger Sink Worker 2",
		ProjectID: f.projectID,
		Phase:     string(state.PhaseCreated),
		RunID:     "run-sink-2",
	}
	require.NoError(t, s.CreateAgent(ctx, ag2))
	_, err = s.SetAgentRunID(ctx, ag2.ID, "run-sink-2", nil)
	require.NoError(t, err)
	require.NoError(t, s.UpdateAgentStatus(ctx, ag2.ID, store.AgentStatusUpdate{
		Phase:      string(state.PhaseRunning),
		Activity:   string(state.ActivityWorking),
		StartWrite: true,
	}))
	require.NoError(t, s.UpdateAgentStatus(ctx, ag2.ID, store.AgentStatusUpdate{
		Phase:   string(state.PhaseError),
		IfRunID: "run-sink-2",
	}))

	var evs []store.TriggerEvent
	require.Eventually(t, func() bool {
		st, stErr := ls.LifecycleOutboxStats(ctx)
		if stErr != nil || st.Pending != 0 {
			return false
		}
		res, lErr := s.ListTriggerEvents(ctx, store.TriggerEventFilter{
			ProjectID:  f.projectID,
			SourceKind: store.TriggerSourceKindAgentLifecycle,
		}, store.ListOptions{Limit: 20})
		if lErr != nil {
			return false
		}
		evs = res.Items
		return len(evs) == 7
	}, 5*time.Second, 25*time.Millisecond)

	seenTypes := map[string]bool{}
	for _, ev := range evs {
		seenTypes[ev.Type] = true
	}
	assert.True(t, seenTypes["agent.stalled"], "expected agent.stalled trigger event")
	assert.True(t, seenTypes["agent.stopped"], "expected agent.stopped trigger event")
	assert.True(t, seenTypes["agent.errored"], "expected agent.errored trigger event")
	assert.Empty(t, sink.Delivered(), "zero telemetry rows may be delivered when hub.lifecycle_events is OFF")

	dq, ok := s.(store.DurableQueueStore)
	require.True(t, ok, "test store must implement DurableQueueStore")
	exportStats, err := dq.DurableQueueStats(ctx, store.DurableQueueKindAnalyticsLifecycleExport, "", time.Now().UTC())
	require.NoError(t, err)
	assert.Zero(t, exportStats.Pending, "zero analytics export items may be enqueued when hub.lifecycle_events is OFF")
	assert.Zero(t, exportStats.Leased, "zero analytics export items may be leased when hub.lifecycle_events is OFF")
}

func TestLifecycleTriggers_E2E_DepthCapSkipsTeeKeepsTelemetry(t *testing.T) {
	ctx := context.Background()
	f := setupTriggersTestFixture(t)
	srv := f.srv
	s := f.store
	ls, ok := s.(lifecycleEventStore)
	require.True(t, ok)

	srv.config.HubIDPinned = true
	sink := telemetryemit.NewMemorySink()
	counters := telemetryemit.NewMemoryCounters()
	srv.SetLifecycleEventsSink(sink, counters)
	setLifecycleExperimentsForTest(t, srv, map[string]bool{
		experiments.Triggers:          true,
		experiments.LifecycleEvents:   true,
		experiments.LifecycleTriggers: true,
	})
	_ = srv.startLifecycleEvents(ctx)
	t.Cleanup(func() { srv.stopLifecycleEvents(ctx) })

	ag := &store.Agent{
		ID:        uuid.NewString(),
		Slug:      "depth-cap-worker",
		Name:      "Depth Cap Worker",
		ProjectID: f.projectID,
		Phase:     string(state.PhaseCreated),
		RunID:     "run-depth-1",
	}
	require.NoError(t, s.CreateAgent(ctx, ag))
	_, err := s.SetAgentRunID(ctx, ag.ID, "run-depth-1", nil)
	require.NoError(t, err)
	require.NoError(t, s.UpdateAgentStatus(ctx, ag.ID, store.AgentStatusUpdate{
		Phase:      string(state.PhaseRunning),
		Activity:   string(state.ActivityWorking),
		StartWrite: true,
	}))
	require.Eventually(t, func() bool {
		st, stErr := ls.LifecycleOutboxStats(ctx)
		return stErr == nil && st.Pending == 0 && len(sink.Delivered()) == 2
	}, 5*time.Second, 25*time.Millisecond)

	// Seed a fired trigger fire at parent depth = MaxTriggerCauseDepth (3) so the
	// subsequent stop transition is attributed with depth 4 (> MaxTriggerCauseDepth).
	now := time.Now().UTC().Truncate(time.Microsecond)
	parentEvID := uuid.NewString()
	require.NoError(t, s.CreateTriggerEvent(ctx, &store.TriggerEvent{
		ID:         parentEvID,
		ProjectID:  f.projectID,
		SourceKind: store.TriggerSourceKindWebhook,
		SourceID:   f.projectID,
		Type:       "webhook.test",
		Subject:    "agent:" + ag.ID,
		DedupKey:   "depth-parent-" + parentEvID,
		OccurredAt: now,
		ReceivedAt: now,
		Attributes: map[string]string{"cause_depth": "3"},
		Status:     store.TriggerEventStatusPending,
		CreatedAt:  now,
	}))
	fin := now
	claimed, _, err := s.ClaimTriggerFire(ctx, &store.TriggerFire{
		ID:            uuid.NewString(),
		ProjectID:     f.projectID,
		TriggerID:     uuid.NewString(),
		EventID:       parentEvID,
		Subject:       "agent:" + ag.ID,
		ActionType:    store.TriggerActionMessage,
		ActionIndex:   0,
		Status:        store.TriggerFireStatusFired,
		TargetAgentID: ag.ID,
		LeaseUntil:    now.Add(time.Minute),
		StartedAt:     now.Add(-time.Second),
		FinishedAt:    &fin,
		CreatedAt:     now.Add(-time.Second),
	})
	require.NoError(t, err)
	require.True(t, claimed)

	// Stop the agent -> outbox row has telemetry payload + depth-4 trigger_ext.
	require.NoError(t, s.UpdateAgentStatus(ctx, ag.ID, store.AgentStatusUpdate{
		Phase:   string(state.PhaseStopped),
		IfRunID: "run-depth-1",
	}))

	require.Eventually(t, func() bool {
		st, stErr := ls.LifecycleOutboxStats(ctx)
		return stErr == nil && st.Pending == 0 && len(sink.Delivered()) == 3
	}, 5*time.Second, 25*time.Millisecond)

	evs, err := s.ListTriggerEvents(ctx, store.TriggerEventFilter{
		ProjectID:  f.projectID,
		SourceKind: store.TriggerSourceKindAgentLifecycle,
	}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	for _, ev := range evs.Items {
		assert.NotEqual(t, "agent.stopped", ev.Type, "depth-4 stopped row must not emit a trigger event while telemetry still delivers")
	}
}

func TestLifecycleTriggers_E2E_RemainingFiveStages(t *testing.T) {
	ctx := context.Background()
	f := setupTriggersTestFixture(t)
	srv := f.srv
	s := f.store
	ls, ok := s.(lifecycleEventStore)
	require.True(t, ok)

	srv.config.HubIDPinned = true
	srv.SetLifecycleEventsSink(nil, telemetryemit.NewMemoryCounters())
	setLifecycleExperimentsForTest(t, srv, map[string]bool{
		experiments.Triggers:          true,
		experiments.LifecycleEvents:   false,
		experiments.LifecycleTriggers: true,
	})
	_ = srv.startLifecycleEvents(ctx)
	t.Cleanup(func() { srv.stopLifecycleEvents(ctx) })

	// Seed a recent trigger fire for ag1 BEFORE transitions so we can verify
	// that created & deleted remain unattributed while started/suspended/resumed are attributed.
	ag1ID := uuid.NewString()
	now := time.Now().UTC().Truncate(time.Microsecond)
	parentEvID := uuid.NewString()
	require.NoError(t, s.CreateTriggerEvent(ctx, &store.TriggerEvent{
		ID:         parentEvID,
		ProjectID:  f.projectID,
		SourceKind: store.TriggerSourceKindWebhook,
		SourceID:   f.projectID,
		Type:       "webhook.test",
		Subject:    "agent:" + ag1ID,
		DedupKey:   "p2-parent-" + parentEvID,
		OccurredAt: now,
		ReceivedAt: now,
		Status:     store.TriggerEventStatusPending,
		CreatedAt:  now,
	}))
	fin := now
	claimed, _, err := s.ClaimTriggerFire(ctx, &store.TriggerFire{
		ID:            uuid.NewString(),
		ProjectID:     f.projectID,
		TriggerID:     uuid.NewString(),
		EventID:       parentEvID,
		Subject:       "agent:" + ag1ID,
		ActionType:    store.TriggerActionMessage,
		ActionIndex:   0,
		Status:        store.TriggerFireStatusFired,
		TargetAgentID: ag1ID,
		LeaseUntil:    now.Add(time.Minute),
		StartedAt:     now.Add(-time.Second),
		FinishedAt:    &fin,
		CreatedAt:     now.Add(-time.Second),
	})
	require.NoError(t, err)
	require.True(t, claimed)

	// 1. Create -> Start -> Suspend -> Resume -> Stop -> Restart -> Soft-Delete.
	ag1 := &store.Agent{
		ID:        ag1ID,
		Slug:      "lifecycle-p2-worker",
		Name:      "Lifecycle P2 Worker",
		Template:  "developer",
		Labels:    map[string]string{"team": "triggers"},
		ProjectID: f.projectID,
		Phase:     string(state.PhaseCreated),
		RunID:     "run-p2-1",
	}
	require.NoError(t, s.CreateAgent(ctx, ag1))
	_, err = s.SetAgentRunID(ctx, ag1.ID, "run-p2-1", nil)
	require.NoError(t, err)
	require.NoError(t, s.UpdateAgentStatus(ctx, ag1.ID, store.AgentStatusUpdate{
		Phase:      string(state.PhaseRunning),
		Activity:   string(state.ActivityWorking),
		StartWrite: true,
	}))
	require.NoError(t, s.UpdateAgentStatus(ctx, ag1.ID, store.AgentStatusUpdate{
		Phase:   string(state.PhaseSuspended),
		IfRunID: "run-p2-1",
	}))
	_, err = s.SetAgentRunID(ctx, ag1.ID, "run-p2-2", nil)
	require.NoError(t, err)
	require.NoError(t, s.UpdateAgentStatus(ctx, ag1.ID, store.AgentStatusUpdate{
		Phase:      string(state.PhaseRunning),
		Activity:   string(state.ActivityWorking),
		StartWrite: true,
	}))
	require.NoError(t, s.UpdateAgentStatus(ctx, ag1.ID, store.AgentStatusUpdate{
		Phase:   string(state.PhaseStopped),
		IfRunID: "run-p2-2",
	}))
	_, err = s.SetAgentRunID(ctx, ag1.ID, "run-p2-3", nil)
	require.NoError(t, err)
	require.NoError(t, s.UpdateAgentStatus(ctx, ag1.ID, store.AgentStatusUpdate{
		Phase:      string(state.PhaseRunning),
		Activity:   string(state.ActivityWorking),
		StartWrite: true,
	}))
	// Soft-delete ag1.
	delNow := time.Now().UTC()
	_, err = s.FinalizeAgentDeletion(ctx, ag1.ID, store.DeletionPredicate{}, store.DeletionFinalizeSoft,
		store.DeletionFields{DeletedAt: &delNow}, nil)
	require.NoError(t, err)

	// 2. Hard-delete a second agent to verify C6 metadata omission + project_id survival.
	ag2 := &store.Agent{
		ID:        uuid.NewString(),
		Slug:      "hard-delete-worker",
		Name:      "Hard Delete Worker",
		ProjectID: f.projectID,
		Phase:     string(state.PhaseCreated),
	}
	require.NoError(t, s.CreateAgent(ctx, ag2))
	require.NoError(t, s.DeleteAgent(ctx, ag2.ID))

	// Expect:
	// ag1: created, started (initial), suspended, resumed, stopped, started (restart), deleted (soft) = 7
	// ag2: created, deleted (hard) = 2
	// Total = 9.
	var evs []store.TriggerEvent
	require.Eventually(t, func() bool {
		st, stErr := ls.LifecycleOutboxStats(ctx)
		if stErr != nil || st.Pending != 0 {
			return false
		}
		res, lErr := s.ListTriggerEvents(ctx, store.TriggerEventFilter{
			ProjectID:  f.projectID,
			SourceKind: store.TriggerSourceKindAgentLifecycle,
		}, store.ListOptions{Limit: 30})
		if lErr != nil {
			return false
		}
		evs = res.Items
		return len(evs) == 9
	}, 5*time.Second, 25*time.Millisecond)

	counts := map[string]int{}
	var softDelEv, hardDelEv, ag1CreatedEv, ag1ResumedEv, ag1SuspendedEv *store.TriggerEvent
	for i := range evs {
		ev := &evs[i]
		counts[ev.Type]++
		if ev.Attributes["agent_id"] == ag1.ID {
			switch ev.Type {
			case "agent.created":
				ag1CreatedEv = ev
			case "agent.resumed":
				ag1ResumedEv = ev
			case "agent.suspended":
				ag1SuspendedEv = ev
			case "agent.deleted":
				softDelEv = ev
			}
		} else if ev.Attributes["agent_id"] == ag2.ID && ev.Type == "agent.deleted" {
			hardDelEv = ev
		}
	}

	assert.Equal(t, 2, counts["agent.created"])
	assert.Equal(t, 2, counts["agent.started"], "Q-C: initial start + restart from stopped both emit agent.started")
	assert.Equal(t, 1, counts["agent.suspended"])
	assert.Equal(t, 1, counts["agent.resumed"], "start after PhaseSuspended emits agent.resumed")
	assert.Equal(t, 1, counts["agent.stopped"])
	assert.Equal(t, 2, counts["agent.deleted"])

	require.NotNil(t, ag1CreatedEv)
	assert.Empty(t, ag1CreatedEv.Attributes["cause_trigger_id"], "created must never be attributed")
	require.NotNil(t, ag1SuspendedEv)
	assert.Equal(t, "suspended", ag1SuspendedEv.Attributes["stop_kind"])
	assert.NotEmpty(t, ag1SuspendedEv.Attributes["cause_trigger_id"])
	require.NotNil(t, ag1ResumedEv)
	assert.NotEmpty(t, ag1ResumedEv.Attributes["cause_trigger_id"])

	require.NotNil(t, softDelEv)
	assert.Equal(t, "soft", softDelEv.Attributes["delete_mode"])
	assert.Empty(t, softDelEv.Attributes["cause_trigger_id"], "deleted must never be attributed")
	assert.Equal(t, "lifecycle-p2-worker", softDelEv.Attributes["agent_slug"], "soft-deleted row remains readable at tee time")
	assert.Equal(t, []string{"team=triggers"}, softDelEv.Lists["labels"])

	require.NotNil(t, hardDelEv)
	assert.Equal(t, "hard", hardDelEv.Attributes["delete_mode"])
	assert.Equal(t, f.projectID, hardDelEv.SourceID, "hard-deleted row preserves project_id via TriggerExt")
	assert.Empty(t, hardDelEv.Attributes["cause_trigger_id"], "deleted must never be attributed")
	assert.Empty(t, hardDelEv.Attributes["agent_slug"], "C6: hard-deleted row omits agent metadata on ErrNotFound")
}

func TestLifecycleTriggers_E2E_PresetsCompileAndFire(t *testing.T) {
	ctx := context.Background()
	f := setupTriggersTestFixture(t)
	srv := f.srv
	s := f.store
	ls, ok := s.(lifecycleEventStore)
	require.True(t, ok)

	srv.config.HubIDPinned = true
	srv.SetLifecycleEventsSink(nil, telemetryemit.NewMemoryCounters())

	// C2: When hub.lifecycle_triggers is OFF (with another preset source like chat ON
	// so the shared /api/v1/trigger-presets route is active), listing ?source=agent_lifecycle
	// returns 200 [] and compiling an agent_lifecycle preset is refused with 400 unknown_preset.
	setLifecycleExperimentsForTest(t, srv, map[string]bool{
		experiments.Triggers:          true,
		experiments.ChatTriggers:      true,
		experiments.LifecycleTriggers: false,
	})

	listOffRec := doRequestAsUser(t, srv, f.owner, http.MethodGet, "/api/v1/trigger-presets?source=agent_lifecycle", nil)
	require.Equal(t, http.StatusOK, listOffRec.Code, listOffRec.Body.String())
	var offPresets []map[string]any
	require.NoError(t, json.Unmarshal(listOffRec.Body.Bytes(), &offPresets))
	assert.Empty(t, offPresets, "C2: disabled agent_lifecycle source must return 200 []")

	compileOffRec := doRequestAsUser(t, srv, f.owner, http.MethodPost, "/api/v1/trigger-presets/compile", map[string]any{
		"preset": "agent_lifecycle.agent_stalled",
	})
	require.Equal(t, http.StatusBadRequest, compileOffRec.Code, compileOffRec.Body.String())
	assert.Contains(t, compileOffRec.Body.String(), "unknown_preset")

	// Enable hub.lifecycle_triggers and verify listing + compiling + live matching.
	setLifecycleExperimentsForTest(t, srv, map[string]bool{
		experiments.Triggers:          true,
		experiments.LifecycleEvents:   false,
		experiments.LifecycleTriggers: true,
	})
	_ = srv.startLifecycleEvents(ctx)
	t.Cleanup(func() { srv.stopLifecycleEvents(ctx) })

	listOnRec := doRequestAsUser(t, srv, f.owner, http.MethodGet, "/api/v1/trigger-presets?source=agent_lifecycle", nil)
	require.Equal(t, http.StatusOK, listOnRec.Code, listOnRec.Body.String())
	var onPresets []map[string]any
	require.NoError(t, json.Unmarshal(listOnRec.Body.Bytes(), &onPresets))
	require.Len(t, onPresets, 3)

	// Helper to compile a preset and create a trigger from it.
	createFromPreset := func(name, presetID string, fields map[string]any) *store.Trigger {
		t.Helper()
		cRec := doRequestAsUser(t, srv, f.owner, http.MethodPost, "/api/v1/trigger-presets/compile", map[string]any{
			"preset": presetID,
			"fields": fields,
		})
		require.Equal(t, http.StatusOK, cRec.Code, cRec.Body.String())
		var compiled map[string]any
		require.NoError(t, json.Unmarshal(cRec.Body.Bytes(), &compiled))
		matchMap, _ := compiled["match"].(map[string]any)
		matchMap["form"] = compiled["form"]
		createRec := doRequestAsUser(t, srv, f.owner, http.MethodPost, "/api/v1/projects/"+f.projectID+"/triggers", map[string]any{
			"name":    name,
			"source":  map[string]any{"kind": store.TriggerSourceKindAgentLifecycle},
			"match":   matchMap,
			"subject": compiled["subject"],
			"action": map[string]any{
				"type":    "message",
				"agentId": f.targetAgent.ID,
				"message": "preset fired",
				"wake":    true,
			},
		})
		require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())
		var resp struct {
			ID string `json:"id"`
		}
		require.NoError(t, json.Unmarshal(createRec.Body.Bytes(), &resp))
		trObj, err := s.GetTrigger(ctx, resp.ID)
		require.NoError(t, err)
		return trObj
	}

	trStalledFiltered := createFromPreset("stalled-filtered", "agent_lifecycle.agent_stalled", map[string]any{
		"agent_slug": "alpha-worker",
		"label":      "team=triggers",
	})
	trErroredAll := createFromPreset("errored-all", "agent_lifecycle.agent_errored", nil)
	trStoppedLabel := createFromPreset("stopped-label", "agent_lifecycle.agent_stopped", map[string]any{
		"label": "team=triggers",
	})

	// Drive alpha-worker (matching slug + label) through stalled -> stopped,
	// and beta-worker (different slug, no label) through errored.
	alpha := &store.Agent{
		ID:        uuid.NewString(),
		Slug:      "alpha-worker",
		Name:      "Alpha",
		Labels:    map[string]string{"team": "triggers"},
		ProjectID: f.projectID,
		Phase:     string(state.PhaseCreated),
		RunID:     "run-alpha-1",
	}
	require.NoError(t, s.CreateAgent(ctx, alpha))
	_, err := s.SetAgentRunID(ctx, alpha.ID, "run-alpha-1", nil)
	require.NoError(t, err)
	require.NoError(t, s.UpdateAgentStatus(ctx, alpha.ID, store.AgentStatusUpdate{
		Phase: string(state.PhaseRunning), Activity: string(state.ActivityWorking), StartWrite: true,
	}))
	require.NoError(t, s.UpdateAgentStatus(ctx, alpha.ID, store.AgentStatusUpdate{
		Activity: string(state.ActivityStalled),
	}))
	require.NoError(t, s.UpdateAgentStatus(ctx, alpha.ID, store.AgentStatusUpdate{
		Phase: string(state.PhaseStopped), IfRunID: "run-alpha-1",
	}))

	beta := &store.Agent{
		ID:        uuid.NewString(),
		Slug:      "beta-worker",
		Name:      "Beta",
		ProjectID: f.projectID,
		Phase:     string(state.PhaseCreated),
		RunID:     "run-beta-1",
	}
	require.NoError(t, s.CreateAgent(ctx, beta))
	_, err = s.SetAgentRunID(ctx, beta.ID, "run-beta-1", nil)
	require.NoError(t, err)
	require.NoError(t, s.UpdateAgentStatus(ctx, beta.ID, store.AgentStatusUpdate{
		Phase: string(state.PhaseRunning), Activity: string(state.ActivityWorking), StartWrite: true,
	}))
	require.NoError(t, s.UpdateAgentStatus(ctx, beta.ID, store.AgentStatusUpdate{
		Phase: string(state.PhaseError), IfRunID: "run-beta-1",
	}))

	var evs []store.TriggerEvent
	require.Eventually(t, func() bool {
		st, stErr := ls.LifecycleOutboxStats(ctx)
		if stErr != nil || st.Pending != 0 {
			return false
		}
		res, lErr := s.ListTriggerEvents(ctx, store.TriggerEventFilter{
			ProjectID:  f.projectID,
			SourceKind: store.TriggerSourceKindAgentLifecycle,
		}, store.ListOptions{Limit: 30})
		if lErr != nil {
			return false
		}
		evs = res.Items
		return len(evs) == 7
	}, 5*time.Second, 25*time.Millisecond)

	evalOne := func(ev *store.TriggerEvent, tr *store.Trigger) trigger.CandidateOutcome {
		t.Helper()
		res, eErr := trigger.Evaluate(ctx, trigger.EvalInput{
			Event:       trigger.FireEventFromStored(ev, nil),
			StoredEvent: ev,
			Triggers:    []*store.Trigger{tr},
			Mode:        trigger.EvalDryRun,
		}, trigger.EvalDeps{
			Rules:            srv.triggerRules,
			Experiment:       srv.experimentEnabled,
			SourceAuthorizer: serverTriggerCore{srv: srv},
		})
		require.NoError(t, eErr)
		require.Len(t, res.Candidates, 1)
		return res.Candidates[0].Outcome
	}

	var alphaStalled, alphaStopped, betaErrored *store.TriggerEvent
	for i := range evs {
		ev := &evs[i]
		switch {
		case ev.Attributes["agent_id"] == alpha.ID && ev.Type == "agent.stalled":
			alphaStalled = ev
		case ev.Attributes["agent_id"] == alpha.ID && ev.Type == "agent.stopped":
			alphaStopped = ev
		case ev.Attributes["agent_id"] == beta.ID && ev.Type == "agent.errored":
			betaErrored = ev
		}
	}
	require.NotNil(t, alphaStalled)
	require.NotNil(t, alphaStopped)
	require.NotNil(t, betaErrored)

	assert.Equal(t, trigger.CandidateOutcomeMatched, evalOne(alphaStalled, trStalledFiltered))
	assert.Equal(t, trigger.CandidateOutcomeNoMatch, evalOne(alphaStopped, trStalledFiltered))
	assert.Equal(t, trigger.CandidateOutcomeMatched, evalOne(betaErrored, trErroredAll))
	assert.Equal(t, trigger.CandidateOutcomeNoMatch, evalOne(alphaStalled, trErroredAll))
	assert.Equal(t, trigger.CandidateOutcomeMatched, evalOne(alphaStopped, trStoppedLabel))
	assert.Equal(t, trigger.CandidateOutcomeNoMatch, evalOne(betaErrored, trStoppedLabel))
}
