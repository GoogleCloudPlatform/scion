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

	// Wait for outbox drainer to tee all 3 staged events.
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
		return len(evs) == 3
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

	require.Eventually(t, func() bool {
		st, err := ls.LifecycleOutboxStats(ctx)
		if err != nil || st.Pending != 0 {
			return false
		}
		evs, err := s.ListTriggerEvents(ctx, store.TriggerEventFilter{
			ProjectID:  f.projectID,
			SourceKind: store.TriggerSourceKindAgentLifecycle,
		}, store.ListOptions{Limit: 10})
		return err == nil && len(evs.Items) == 1 && evs.Items[0].Type == "agent.stopped"
	}, 5*time.Second, 25*time.Millisecond)

	// A3: redelivering the exact same outbox row via emitLifecycleTriggerEvent
	// is idempotent (ErrAlreadyExists -> nil) and produces no duplicate event.
	evsBefore, err := s.ListTriggerEvents(ctx, store.TriggerEventFilter{
		ProjectID:  f.projectID,
		SourceKind: store.TriggerSourceKindAgentLifecycle,
	}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, evsBefore.Items, 1)
	dupRow := store.LifecycleOutboxRow{
		EventID:    evsBefore.Items[0].DedupKey,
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
	assert.Len(t, evsAfter.Items, 1, "A3: redelivery must yield exactly one trigger_events row")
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
		return len(evs) == 3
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
	assert.Empty(t, evs.Items, "depth-4 row must not emit a trigger event while telemetry still delivers")
}
