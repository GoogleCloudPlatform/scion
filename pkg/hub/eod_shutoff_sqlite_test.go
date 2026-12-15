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
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/eodshutoff"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/util/logging"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type eodRecordingDispatcher struct {
	mockDispatcher
	mu         sync.Mutex
	stoppedIDs []string
}

func (d *eodRecordingDispatcher) DispatchAgentStop(_ context.Context, agent *store.Agent) error {
	d.mu.Lock()
	d.stoppedIDs = append(d.stoppedIDs, agent.ID)
	d.mu.Unlock()
	return nil
}

func (d *eodRecordingDispatcher) StoppedIDs() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]string, len(d.stoppedIDs))
	copy(out, d.stoppedIDs)
	return out
}

func TestEODShutoff_RegisteredSingleton(t *testing.T) {
	srv, _ := testServer(t)
	srv.scheduler = NewScheduler(srv.store, logging.Subsystem("hub.scheduler"))
	srv.registerSchedulerHandlers()

	var found *RecurringHandler
	for i := range srv.scheduler.recurring {
		if srv.scheduler.recurring[i].Name == eodshutoff.JobName {
			found = &srv.scheduler.recurring[i]
			break
		}
	}
	require.NotNil(t, found, "agent-eod-shutoff must be registered in registerSchedulerHandlers")
	assert.Equal(t, 1, found.Interval)
	assert.True(t, found.Singleton, "agent-eod-shutoff must be registered via RegisterRecurringSingleton")
}

func TestEODShutoff_StopOnlyNoAutoWakeExemptAndWatermark(t *testing.T) {
	ctx := context.Background()
	srv, s := testServer(t)
	disp := &eodRecordingDispatcher{}
	srv.SetDispatcher(disp)

	// Enable idle-suspend experiment so OrActiveIdleClaim is exercised.
	setIdleSuspendExperiment(t, srv, true)

	brokerID := uuid.NewString()
	projNormalID := uuid.NewString()
	projExemptID := uuid.NewString()

	require.NoError(t, s.CreateRuntimeBroker(ctx, &store.RuntimeBroker{
		ID:     brokerID,
		Name:   "eod-broker",
		Slug:   "eod-broker",
		Status: store.BrokerStatusOnline,
	}))
	require.NoError(t, s.CreateProject(ctx, &store.Project{
		ID:   projNormalID,
		Name: "Normal Project",
		Slug: "proj-normal",
	}))
	require.NoError(t, s.CreateProject(ctx, &store.Project{
		ID:   projExemptID,
		Name: "Exempt Project",
		Slug: "proj-exempt",
	}))

	db := s.(*entadapter.CompositeStore).DB()

	createAgent := func(a *store.Agent, intent store.RunIntent) string {
		t.Helper()
		if a.ID == "" {
			a.ID = uuid.NewString()
		}
		require.NoError(t, s.CreateAgent(ctx, a))
		if intent != "" {
			_, err := s.SetRunIntent(ctx, a.ID, intent)
			require.NoError(t, err)
		}
		return a.ID
	}

	// 1. Running agent in non-exempt project -> must be stopped (stop-only, no auto-wake).
	runningID := createAgent(&store.Agent{
		Slug:            "agent-running",
		Name:            "agent-running",
		ProjectID:       projNormalID,
		RuntimeBrokerID: brokerID,
		RunID:           "run-1",
		Phase:           string(state.PhaseRunning),
		Activity:        string(state.ActivityThinking),
	}, store.RunIntentRunning)

	// 2. Running agent in exempt project -> must stay running.
	exemptID := createAgent(&store.Agent{
		Slug:            "agent-exempt",
		Name:            "agent-exempt",
		ProjectID:       projExemptID,
		RuntimeBrokerID: brokerID,
		RunID:           "run-2",
		Phase:           string(state.PhaseRunning),
	}, store.RunIntentRunning)

	// 3. Agent in error phase with RunIntentRunning -> intent switched to stopped, no broker dispatch needed.
	errIntentID := createAgent(&store.Agent{
		Slug:      "agent-err-intent",
		Name:      "agent-err-intent",
		ProjectID: projNormalID,
		Phase:     string(state.PhaseError),
	}, store.RunIntentRunning)

	// 4. Agent mid-idle-suspend (active idle claim) -> EOD stop wins over auto-waking idle suspend.
	nowUTC := time.Now().UTC()
	idleSince := nowUTC.Add(-20 * time.Minute)
	idleClaimID := createAgent(&store.Agent{
		Slug:            "agent-idle-claim",
		Name:            "agent-idle-claim",
		ProjectID:       projNormalID,
		RuntimeBrokerID: brokerID,
		RunID:           "run-4",
		Phase:           string(state.PhaseRunning),
		Activity:        string(state.ActivityIdle),
	}, store.RunIntentRunning)
	_, err := db.ExecContext(ctx,
		"UPDATE agents SET run_id = ?, activity = ?, activity_since = ?, last_seen = ? WHERE id = ?",
		"run-4", string(state.ActivityIdle), idleSince, nowUTC.Add(-15*time.Second), idleClaimID,
	)
	require.NoError(t, err)
	freshIdle, err := s.GetAgent(ctx, idleClaimID)
	require.NoError(t, err)
	require.NotNil(t, freshIdle.ActivitySince)
	_, _, _, err = s.ClaimIdleSuspend(ctx, idleClaimID, store.IdleSuspendCondition{
		RunID:            freshIdle.RunID,
		Activity:         freshIdle.Activity,
		ActivitySince:    *freshIdle.ActivitySince,
		IdleSuspendAfter: 15 * time.Minute,
		HeartbeatRecency: 2 * time.Minute,
		ClaimTTL:         30 * time.Second,
	})
	require.NoError(t, err)
	freshIdle, err = s.GetAgent(ctx, idleClaimID)
	require.NoError(t, err)
	require.True(t, freshIdle.IdleSuspendClaimActive, "expected active idle-suspend claim on agent-idle-claim")

	// 5. Deleting agent (deleteStopNoop via finalizing deletion state) -> must be skipped.
	deletingID := createAgent(&store.Agent{
		Slug:            "agent-deleting",
		Name:            "agent-deleting",
		ProjectID:       projNormalID,
		RuntimeBrokerID: brokerID,
		RunID:           "run-5",
		Phase:           string(state.PhaseRunning),
	}, store.RunIntentRunning)
	finalizing := store.DeletionStateFinalizing
	_, err = s.UpdateAgentDeletion(ctx, deletingID, store.DeletionPredicate{}, store.DeletionFields{
		State: &finalizing,
	})
	require.NoError(t, err)

	// Configure live EOD shutoff settings via ApplySnapshot (no restart).
	ApplySnapshot(srv, Layer1Snapshot{
		AutoShutoffEnabled:        true,
		AutoShutoffTime:           "17:00",
		AutoShutoffTimezone:       "America/Edmonton",
		AutoShutoffExemptProjects: []string{projExemptID},
	})

	edmonton, err := time.LoadLocation("America/Edmonton")
	require.NoError(t, err)
	clock := time.Date(2026, 12, 15, 17, 2, 0, 0, edmonton)

	runner := eodshutoff.NewRunner(eodShutoffDeps{s: srv}, srv.eodShutoffWorker())
	runner.Now = func() time.Time { return clock }
	runner.RunTick(ctx)
	waitCtx, cancelWait := context.WithTimeout(ctx, 5*time.Second)
	defer cancelWait()
	require.NoError(t, srv.eodShutoffWorker().Wait(waitCtx))

	// Verify agent-running: stopped, RunIntentStopped, NO SuspendReason, will NOT auto-wake.
	gotRunning, err := s.GetAgent(ctx, runningID)
	require.NoError(t, err)
	assert.Equal(t, string(state.PhaseStopped), gotRunning.Phase)
	assert.Equal(t, store.RunIntentStopped, gotRunning.RunIntent)
	assert.Empty(t, gotRunning.SuspendReason)
	assert.False(t, state.SuspendReason(gotRunning.SuspendReason).AutoWakes())

	// Verify agent-idle-claim: transitioned to PhaseStopped / RunIntentStopped (no auto-wake).
	gotIdleClaim, err := s.GetAgent(ctx, idleClaimID)
	require.NoError(t, err)
	assert.Equal(t, string(state.PhaseStopped), gotIdleClaim.Phase)
	assert.Equal(t, store.RunIntentStopped, gotIdleClaim.RunIntent)
	assert.Empty(t, gotIdleClaim.SuspendReason)
	assert.False(t, gotIdleClaim.IdleSuspendClaimActive)

	// Verify agent-err-intent: RunIntent switched to stopped.
	gotErrIntent, err := s.GetAgent(ctx, errIntentID)
	require.NoError(t, err)
	assert.Equal(t, store.RunIntentStopped, gotErrIntent.RunIntent)

	// Verify agent-exempt: untouched.
	gotExempt, err := s.GetAgent(ctx, exemptID)
	require.NoError(t, err)
	assert.Equal(t, string(state.PhaseRunning), gotExempt.Phase)
	assert.Equal(t, store.RunIntentRunning, gotExempt.RunIntent)

	// Verify agent-deleting: untouched.
	gotDeleting, err := s.GetAgent(ctx, deletingID)
	require.NoError(t, err)
	assert.Equal(t, string(state.PhaseRunning), gotDeleting.Phase)
	assert.Equal(t, store.DeletionStateFinalizing, gotDeleting.DeletionState)

	stoppedIDs := disp.StoppedIDs()
	assert.ElementsMatch(t, []string{runningID, idleClaimID}, stoppedIDs)

	// Verify durable watermark persisted in SQLite hub_settings.
	row, err := s.GetHubSetting(ctx, eodshutoff.HubSettingSectionState)
	require.NoError(t, err)
	var persisted eodshutoff.State
	require.NoError(t, json.Unmarshal(row.Value, &persisted))
	assert.Equal(t, "2026-12-15", persisted.LastFiredDate)
	assert.Equal(t, "America/Edmonton", persisted.LastFiredTimezone)
	assert.Equal(t, "17:00", persisted.LastFiredTime)
	assert.Equal(t, 3, persisted.LastStoppedCount)
	assert.Equal(t, 0, persisted.LastFailedCount)
	assert.Equal(t, 1, persisted.LastSkippedCount)

	// Verify hub-level mutation audit record was recorded.
	audits, _, err := s.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: mutationTypeAgentEODShutoff,
		TargetType:   "hub",
	})
	require.NoError(t, err)
	require.Len(t, audits, 1)
	assert.Equal(t, "system", audits[0].ActorPrincipalKind)
	assert.Equal(t, eodshutoff.JobName, audits[0].ActorPrincipalID)

	// User manually starts a new agent at 17:05; simulated Hub failover/restart ticks at 17:06.
	manualID := createAgent(&store.Agent{
		Slug:            "agent-manual-1705",
		Name:            "agent-manual-1705",
		ProjectID:       projNormalID,
		RuntimeBrokerID: brokerID,
		RunID:           "run-6",
		Phase:           string(state.PhaseRunning),
	}, store.RunIntentRunning)
	clock = time.Date(2026, 12, 15, 17, 6, 0, 0, edmonton)
	failoverRunner := eodshutoff.NewRunner(eodShutoffDeps{s: srv}, srv.eodShutoffWorker())
	failoverRunner.Now = func() time.Time { return clock }
	failoverRunner.RunTick(ctx)
	require.NoError(t, srv.eodShutoffWorker().Wait(waitCtx))

	gotManual, err := s.GetAgent(ctx, manualID)
	require.NoError(t, err)
	assert.Equal(t, string(state.PhaseRunning), gotManual.Phase, "agent started after today's EOD sweep must not be stopped again today")

	// Next local day at 17:00 -> stops agent-manual-1705 and advances watermark.
	clock = time.Date(2026, 12, 16, 17, 0, 0, 0, edmonton)
	failoverRunner.RunTick(ctx)
	require.NoError(t, srv.eodShutoffWorker().Wait(waitCtx))

	gotManual, err = s.GetAgent(ctx, manualID)
	require.NoError(t, err)
	assert.Equal(t, string(state.PhaseStopped), gotManual.Phase)
	assert.Equal(t, store.RunIntentStopped, gotManual.RunIntent)

	row, err = s.GetHubSetting(ctx, eodshutoff.HubSettingSectionState)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(row.Value, &persisted))
	assert.Equal(t, "2026-12-16", persisted.LastFiredDate)
}

type eodBlockingDispatcher struct {
	mockDispatcher
	started chan string
	release chan struct{}
}

func (d *eodBlockingDispatcher) DispatchAgentStop(ctx context.Context, agent *store.Agent) error {
	select {
	case d.started <- agent.ID:
	default:
	}
	select {
	case <-d.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestEODShutoff_AsyncWorkerAndShutdownDrain(t *testing.T) {
	ctx := context.Background()
	srv, s := testServer(t)
	disp := &eodBlockingDispatcher{
		started: make(chan string, 4),
		release: make(chan struct{}),
	}
	srv.SetDispatcher(disp)

	brokerID := uuid.NewString()
	projID := uuid.NewString()
	agentID := uuid.NewString()

	require.NoError(t, s.CreateRuntimeBroker(ctx, &store.RuntimeBroker{
		ID:     brokerID,
		Name:   "eod-shutdown-broker",
		Slug:   "eod-shutdown-broker",
		Status: store.BrokerStatusOnline,
	}))
	require.NoError(t, s.CreateProject(ctx, &store.Project{
		ID:   projID,
		Name: "EOD Shutdown Project",
		Slug: "eod-shutdown-project",
	}))
	require.NoError(t, s.CreateAgent(ctx, &store.Agent{
		ID:              agentID,
		Slug:            "agent-slow-stop",
		Name:            "agent-slow-stop",
		ProjectID:       projID,
		RuntimeBrokerID: brokerID,
		RunID:           "run-slow-1",
		Phase:           string(state.PhaseRunning),
	}))
	_, err := s.SetRunIntent(ctx, agentID, store.RunIntentRunning)
	require.NoError(t, err)

	ApplySnapshot(srv, Layer1Snapshot{
		AutoShutoffEnabled:  true,
		AutoShutoffTime:     "17:00",
		AutoShutoffTimezone: "UTC",
	})

	runner := eodshutoff.NewRunner(eodShutoffDeps{s: srv}, srv.eodShutoffWorker())
	runner.Now = func() time.Time { return time.Date(2026, 12, 15, 17, 0, 0, 0, time.UTC) }

	// Tick must hand off asynchronously and return immediately without blocking on broker I/O.
	tickStart := time.Now()
	runner.RunTick(ctx)
	assert.Less(t, time.Since(tickStart), 500*time.Millisecond, "EOD tick must not block on broker stop dispatch")

	// Wait until the background worker enters DispatchAgentStop.
	select {
	case id := <-disp.started:
		assert.Equal(t, agentID, id)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for async EOD worker to dispatch stop")
	}

	// Verify Server.Shutdown cancels server lifetime context and joins
	// stopEODShutoffWorker cleanly (before control channel teardown).
	shutCtx, cancelShut := context.WithTimeout(ctx, 5*time.Second)
	defer cancelShut()
	require.NoError(t, srv.Shutdown(shutCtx))

	// Post-shutdown, no further sweeps can be enqueued.
	assert.False(t, srv.eodShutoffWorker().Enqueue(eodshutoff.SweepRequest{
		Targets: []store.Agent{{ID: uuid.NewString(), ProjectID: projID}},
	}))

	// Because DispatchAgentStop was cancelled on shutdown, rollback must keep
	// the agent out of stopping (back to running) and record failed=1 in audit.
	got, err := s.GetAgent(ctx, agentID)
	require.NoError(t, err)
	assert.Equal(t, string(state.PhaseRunning), got.Phase, "cancelled dispatch must roll back PhaseStopping")

	audits, _, err := s.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: mutationTypeAgentEODShutoff,
		TargetType:   "hub",
	})
	require.NoError(t, err)
	require.Len(t, audits, 1, "post-sweep audit must still persist via fresh context after shutdown")
}

func TestEODShutoff_DispatcherNilAndCancelledContextLeaveAgentIntact(t *testing.T) {
	ctx := context.Background()
	srv, s := testServer(t)

	brokerID := uuid.NewString()
	projID := uuid.NewString()
	agentID := uuid.NewString()

	require.NoError(t, s.CreateRuntimeBroker(ctx, &store.RuntimeBroker{
		ID:     brokerID,
		Name:   "eod-nil-disp-broker",
		Slug:   "eod-nil-disp-broker",
		Status: store.BrokerStatusOnline,
	}))
	require.NoError(t, s.CreateProject(ctx, &store.Project{
		ID:   projID,
		Name: "EOD Nil Disp Project",
		Slug: "eod-nil-disp-project",
	}))
	require.NoError(t, s.CreateAgent(ctx, &store.Agent{
		ID:              agentID,
		Slug:            "agent-protected",
		Name:            "agent-protected",
		ProjectID:       projID,
		RuntimeBrokerID: brokerID,
		RunID:           "run-prot-1",
		Phase:           string(state.PhaseRunning),
	}))
	_, err := s.SetRunIntent(ctx, agentID, store.RunIntentRunning)
	require.NoError(t, err)

	agent, err := s.GetAgent(ctx, agentID)
	require.NoError(t, err)
	deps := eodShutoffDeps{s: srv}

	// 1. With dispatcher == nil for a broker-backed running agent: must return
	//    an error and MUST NOT record RunIntentStopped or PhaseStopped.
	srv.SetDispatcher(nil)
	outcome, stopErr := deps.StopAgent(ctx, agent)
	require.Error(t, stopErr)
	assert.Equal(t, eodshutoff.StopOutcomeError, outcome)

	got, err := s.GetAgent(ctx, agentID)
	require.NoError(t, err)
	assert.Equal(t, string(state.PhaseRunning), got.Phase, "nil dispatcher must not mark broker-backed agent stopped")
	assert.Equal(t, store.RunIntentRunning, got.RunIntent, "nil dispatcher must not strand RunIntentStopped")

	// 2. With a cancelled context (even with a valid dispatcher): must fail
	//    before recording RunIntentStopped and leave agent intact.
	srv.SetDispatcher(&eodRecordingDispatcher{})
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	outcome, stopErr = deps.StopAgent(cancelledCtx, agent)
	require.Error(t, stopErr)
	assert.Equal(t, eodshutoff.StopOutcomeError, outcome)

	got, err = s.GetAgent(ctx, agentID)
	require.NoError(t, err)
	assert.Equal(t, string(state.PhaseRunning), got.Phase)
	assert.Equal(t, store.RunIntentRunning, got.RunIntent, "cancelled ctx must not strand RunIntentStopped")

	// 3. After BeginShutdown() (while ctx is NOT cancelled yet, simulating the
	//    HTTP drain window): must return ErrHubShuttingDown before calling
	//    recordRunIntent and leave agent intact with RunIntentRunning.
	srv.BeginShutdown()
	outcome, stopErr = deps.StopAgent(ctx, agent)
	require.ErrorIs(t, stopErr, ErrHubShuttingDown)
	assert.Equal(t, eodshutoff.StopOutcomeError, outcome)

	got, err = s.GetAgent(ctx, agentID)
	require.NoError(t, err)
	assert.Equal(t, string(state.PhaseRunning), got.Phase)
	assert.Equal(t, store.RunIntentRunning, got.RunIntent, "BeginShutdown must not stamp RunIntentStopped on untouched agents")
}
