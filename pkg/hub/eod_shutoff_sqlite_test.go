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
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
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

type eodErrorDispatcher struct {
	mockDispatcher
	err error
}

func (d *eodErrorDispatcher) DispatchAgentStop(_ context.Context, _ *store.Agent) error {
	return d.err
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

	// Enable hub.auto_shutoff and idle-suspend experiments so EOD sweep and
	// OrActiveIdleClaim are both exercised.
	setServerExperimentDefault(t, srv, experiments.AutoShutoff, true)
	setServerExperimentDefault(t, srv, experiments.IdleSuspend, true)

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
	setServerExperimentDefault(t, srv, experiments.AutoShutoff, true)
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

	// 2. With a per-agent deadline exceeded context: must fail with
	//    StopOutcomeError before recording RunIntentStopped and leave agent intact.
	srv.SetDispatcher(&eodRecordingDispatcher{})
	expiredCtx, cancelExpired := context.WithDeadline(ctx, time.Now().Add(-time.Second))
	defer cancelExpired()
	outcome, stopErr = deps.StopAgent(expiredCtx, agent)
	require.ErrorIs(t, stopErr, context.DeadlineExceeded)
	assert.Equal(t, eodshutoff.StopOutcomeError, outcome)

	got, err = s.GetAgent(ctx, agentID)
	require.NoError(t, err)
	assert.Equal(t, string(state.PhaseRunning), got.Phase)
	assert.Equal(t, store.RunIntentRunning, got.RunIntent, "expired ctx must not strand RunIntentStopped")

	// 2b. With a parent-cancelled context (simulating CleanupBackgroundResources
	//     cancelling baseCtx before stopEODShutoffWorker): must classify as
	//     StopOutcomeShutdown so zero-dispatch watermark rollback is preserved.
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	outcome, stopErr = deps.StopAgent(cancelledCtx, agent)
	require.ErrorIs(t, stopErr, context.Canceled)
	assert.Equal(t, eodshutoff.StopOutcomeShutdown, outcome)

	got, err = s.GetAgent(ctx, agentID)
	require.NoError(t, err)
	assert.Equal(t, string(state.PhaseRunning), got.Phase)
	assert.Equal(t, store.RunIntentRunning, got.RunIntent, "cancelled ctx must not strand RunIntentStopped")

	// 3. After BeginShutdown() (both with live ctx and with already-cancelled
	//    ctx): must return ErrHubShuttingDown with StopOutcomeShutdown before
	//    calling recordRunIntent and leave agent intact with RunIntentRunning.
	srv.BeginShutdown()
	outcome, stopErr = deps.StopAgent(ctx, agent)
	require.ErrorIs(t, stopErr, ErrHubShuttingDown)
	assert.Equal(t, eodshutoff.StopOutcomeShutdown, outcome)

	outcome, stopErr = deps.StopAgent(cancelledCtx, agent)
	require.ErrorIs(t, stopErr, ErrHubShuttingDown)
	assert.Equal(t, eodshutoff.StopOutcomeShutdown, outcome)

	got, err = s.GetAgent(ctx, agentID)
	require.NoError(t, err)
	assert.Equal(t, string(state.PhaseRunning), got.Phase)
	assert.Equal(t, store.RunIntentRunning, got.RunIntent, "BeginShutdown must not stamp RunIntentStopped on untouched agents")
}

func TestEODShutoff_ExperimentDisabledSkipsTick(t *testing.T) {
	ctx := context.Background()
	srv, s := testServer(t)
	disp := &eodRecordingDispatcher{}
	srv.SetDispatcher(disp)

	// Confirm hub.auto_shutoff is off by default.
	require.False(t, srv.experimentEnabled(experiments.AutoShutoff))

	brokerID := uuid.NewString()
	projID := uuid.NewString()
	agentID := uuid.NewString()
	require.NoError(t, s.CreateRuntimeBroker(ctx, &store.RuntimeBroker{
		ID:     brokerID,
		Name:   "eod-exp-broker",
		Slug:   "eod-exp-broker",
		Status: store.BrokerStatusOnline,
	}))
	require.NoError(t, s.CreateProject(ctx, &store.Project{
		ID:   projID,
		Name: "EOD Exp Project",
		Slug: "eod-exp-project",
	}))
	require.NoError(t, s.CreateAgent(ctx, &store.Agent{
		ID:              agentID,
		Slug:            "agent-exp-gated",
		Name:            "agent-exp-gated",
		ProjectID:       projID,
		RuntimeBrokerID: brokerID,
		RunID:           "run-exp-1",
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
	runner.Now = func() time.Time { return time.Date(2026, 12, 15, 17, 2, 0, 0, time.UTC) }
	runner.RunTick(ctx)
	waitCtx, cancelWait := context.WithTimeout(ctx, 5*time.Second)
	defer cancelWait()
	require.NoError(t, srv.eodShutoffWorker().Wait(waitCtx))

	// Agent stays running, no broker stop dispatched, no watermark written, no audit recorded.
	got, err := s.GetAgent(ctx, agentID)
	require.NoError(t, err)
	assert.Equal(t, string(state.PhaseRunning), got.Phase)
	assert.Equal(t, store.RunIntentRunning, got.RunIntent)
	assert.Empty(t, disp.StoppedIDs())
	_, err = s.GetHubSetting(ctx, eodshutoff.HubSettingSectionState)
	assert.ErrorIs(t, err, store.ErrNotFound)

	audits, _, err := s.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: mutationTypeAgentEODShutoff,
		TargetType:   "hub",
	})
	require.NoError(t, err)
	assert.Empty(t, audits)

	// Enabling hub.auto_shutoff dynamically allows the very next tick to fire without restart.
	setServerExperimentDefault(t, srv, experiments.AutoShutoff, true)
	runner.RunTick(ctx)
	require.NoError(t, srv.eodShutoffWorker().Wait(waitCtx))

	got, err = s.GetAgent(ctx, agentID)
	require.NoError(t, err)
	assert.Equal(t, string(state.PhaseStopped), got.Phase)
	assert.Equal(t, store.RunIntentStopped, got.RunIntent)
	assert.Equal(t, []string{agentID}, disp.StoppedIDs())
}

func TestEODShutoff_StopAgentGuards_RunChangedAlreadyStoppedAndSuspended(t *testing.T) {
	ctx := context.Background()
	srv, s := testServer(t)
	setServerExperimentDefault(t, srv, experiments.AutoShutoff, true)
	setServerExperimentDefault(t, srv, experiments.IdleSuspend, true)

	disp := &eodRecordingDispatcher{}
	srv.SetDispatcher(disp)

	brokerID := uuid.NewString()
	projID := uuid.NewString()
	require.NoError(t, s.CreateRuntimeBroker(ctx, &store.RuntimeBroker{
		ID:     brokerID,
		Name:   "eod-guards-broker",
		Slug:   "eod-guards-broker",
		Status: store.BrokerStatusOnline,
	}))
	require.NoError(t, s.CreateProject(ctx, &store.Project{
		ID:   projID,
		Name: "EOD Guards Project",
		Slug: "eod-guards-project",
	}))

	db := s.(*entadapter.CompositeStore).DB()
	deps := eodShutoffDeps{s: srv}

	t.Run("run_id_changed_before_stop_never_stops_new_run", func(t *testing.T) {
		agentID := uuid.NewString()
		require.NoError(t, s.CreateAgent(ctx, &store.Agent{
			ID:              agentID,
			Slug:            "agent-restarted",
			Name:            "agent-restarted",
			ProjectID:       projID,
			RuntimeBrokerID: brokerID,
			RunID:           "run-old",
			Phase:           string(state.PhaseRunning),
		}))
		_, err := s.SetRunIntent(ctx, agentID, store.RunIntentRunning)
		require.NoError(t, err)
		_, err = db.ExecContext(ctx, "UPDATE agents SET run_id = ? WHERE id = ?", "run-old", agentID)
		require.NoError(t, err)

		// Snapshot taken by ListTargetAgents holds RunID="run-old".
		snapshot, err := s.GetAgent(ctx, agentID)
		require.NoError(t, err)
		require.Equal(t, "run-old", snapshot.RunID)

		// User manually restarts the agent into a brand-new run before the
		// worker reaches StopAgent.
		_, err = db.ExecContext(ctx, "UPDATE agents SET run_id = ? WHERE id = ?", "run-new", agentID)
		require.NoError(t, err)

		outcome, stopErr := deps.StopAgent(ctx, snapshot)
		require.NoError(t, stopErr)
		assert.Equal(t, eodshutoff.StopOutcomeRunChanged, outcome)

		// Newer run must remain running with RunIntentRunning and zero broker dispatches.
		got, err := s.GetAgent(ctx, agentID)
		require.NoError(t, err)
		assert.Equal(t, "run-new", got.RunID)
		assert.Equal(t, string(state.PhaseRunning), got.Phase)
		assert.Equal(t, store.RunIntentRunning, got.RunIntent)
		assert.NotContains(t, disp.StoppedIDs(), agentID)
	})

	t.Run("already_stopped_error_created_return_skipped_without_inflating_count", func(t *testing.T) {
		phases := []state.Phase{state.PhaseStopped, state.PhaseError, state.PhaseCreated}
		var snapshots []store.Agent
		for _, ph := range phases {
			id := uuid.NewString()
			require.NoError(t, s.CreateAgent(ctx, &store.Agent{
				ID:              id,
				Slug:            "agent-inactive-" + string(ph),
				Name:            "agent-inactive-" + string(ph),
				ProjectID:       projID,
				RuntimeBrokerID: brokerID,
				RunID:           "run-inactive-" + string(ph),
				Phase:           string(ph),
			}))
			_, err := s.SetRunIntent(ctx, id, store.RunIntentStopped)
			require.NoError(t, err)

			a, err := s.GetAgent(ctx, id)
			require.NoError(t, err)
			outcome, stopErr := deps.StopAgent(ctx, a)
			require.NoError(t, stopErr)
			assert.Equal(t, eodshutoff.StopOutcomeSkipped, outcome, "phase=%s must return StopOutcomeSkipped", ph)
			assert.NotContains(t, disp.StoppedIDs(), id)
			snapshots = append(snapshots, *a)
		}

		// Execute a worker batch over these already-inactive snapshots and confirm
		// LastStoppedCount stays 0 (not inflated).
		initState := eodshutoff.State{
			LastFiredDate:     "2026-12-15",
			LastFiredTimezone: "UTC",
			LastFiredTime:     "17:00",
			LastFiredAt:       "2026-12-15T17:00:00Z",
		}
		require.NoError(t, deps.UpdateState(ctx, func(_ eodshutoff.State) (eodshutoff.State, bool) {
			return initState, true
		}))
		w := eodshutoff.NewWorker(deps, context.Background)
		req := eodshutoff.SweepRequest{
			State: initState,
			Summary: eodshutoff.SweepSummary{
				LocalDay:      "2026-12-15",
				ScheduledTime: "17:00",
				Timezone:      "UTC",
			},
			Targets: snapshots,
		}
		require.True(t, w.Enqueue(req))
		waitCtx, cancelWait := context.WithTimeout(ctx, 5*time.Second)
		defer cancelWait()
		require.NoError(t, w.Wait(waitCtx))

		st, err := deps.ReadState(ctx)
		require.NoError(t, err)
		assert.Equal(t, 0, st.LastStoppedCount, "already-inactive agents must not inflate LastStoppedCount")
		assert.Equal(t, 0, st.LastFailedCount)
	})

	t.Run("phase_suspended_idle_transitions_to_phase_stopped_and_clears_suspend_reason", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			runtime string
		}{
			{name: "broker_backed", runtime: "docker"},
			{name: "managed_runtime", runtime: ManagedRuntimePrefix + "test"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				agentID := uuid.NewString()
				require.NoError(t, s.CreateAgent(ctx, &store.Agent{
					ID:              agentID,
					Slug:            "agent-susp-idle-" + tc.name,
					Name:            "agent-susp-idle-" + tc.name,
					ProjectID:       projID,
					RuntimeBrokerID: brokerID,
					Runtime:         tc.runtime,
					RunID:           "run-susp-" + tc.name,
					Phase:           string(state.PhaseRunning),
				}))
				_, err := s.SetRunIntent(ctx, agentID, store.RunIntentRunning)
				require.NoError(t, err)
				_, err = db.ExecContext(ctx, "UPDATE agents SET run_id = ? WHERE id = ?", "run-susp-"+tc.name, agentID)
				require.NoError(t, err)

				// Snapshot captured while running (before idle-suspend finishes).
				snapshot, err := s.GetAgent(ctx, agentID)
				require.NoError(t, err)
				require.Equal(t, "run-susp-"+tc.name, snapshot.RunID)

				// Idle-suspend commits PhaseSuspended + SuspendReason="idle" before StopAgent runs.
				require.NoError(t, s.UpdateAgentStatus(ctx, agentID, store.AgentStatusUpdate{
					Phase:           string(state.PhaseSuspended),
					ContainerStatus: "stopped",
					SuspendReason:   string(state.SuspendReasonIdle),
				}))
				_, err = s.SetRunIntent(ctx, agentID, store.RunIntentStopped)
				require.NoError(t, err)

				before, err := s.GetAgent(ctx, agentID)
				require.NoError(t, err)
				require.Equal(t, string(state.PhaseSuspended), before.Phase)
				require.Equal(t, string(state.SuspendReasonIdle), before.SuspendReason)
				require.True(t, srv.shouldAutoWake(before), "precondition: idle-suspended agent would auto-wake before EOD stop")

				outcome, stopErr := deps.StopAgent(ctx, snapshot)
				require.NoError(t, stopErr)
				assert.Equal(t, eodshutoff.StopOutcomeStopped, outcome)
				assert.NotContains(t, disp.StoppedIDs(), agentID, "already-suspended container must not trigger redundant broker stop dispatch")

				after, err := s.GetAgent(ctx, agentID)
				require.NoError(t, err)
				assert.Equal(t, string(state.PhaseStopped), after.Phase, "EOD stop must transition PhaseSuspended to PhaseStopped")
				assert.Empty(t, after.SuspendReason, "EOD stop must clear SuspendReason so agent cannot auto-wake")
				assert.Equal(t, store.RunIntentStopped, after.RunIntent)
				assert.False(t, state.SuspendReason(after.SuspendReason).AutoWakes())
				assert.False(t, srv.shouldAutoWake(after), "EOD-stopped agent must NOT auto-wake on incoming messages")
			})
		}
	})

	t.Run("empty_to_nonempty_run_id_restart_returns_run_changed", func(t *testing.T) {
		agentID := uuid.NewString()
		require.NoError(t, s.CreateAgent(ctx, &store.Agent{
			ID:              agentID,
			Slug:            "agent-empty-run",
			Name:            "agent-empty-run",
			ProjectID:       projID,
			RuntimeBrokerID: brokerID,
			Phase:           string(state.PhaseRunning),
		}))
		_, err := s.SetRunIntent(ctx, agentID, store.RunIntentRunning)
		require.NoError(t, err)

		snapshot, err := s.GetAgent(ctx, agentID)
		require.NoError(t, err)
		require.Empty(t, snapshot.RunID)

		// Agent restarts and mints a fresh non-empty RunID before StopAgent runs.
		_, err = db.ExecContext(ctx, "UPDATE agents SET run_id = ? WHERE id = ?", "run-fresh-1", agentID)
		require.NoError(t, err)

		outcome, stopErr := deps.StopAgent(ctx, snapshot)
		require.NoError(t, stopErr)
		assert.Equal(t, eodshutoff.StopOutcomeRunChanged, outcome)

		got, err := s.GetAgent(ctx, agentID)
		require.NoError(t, err)
		assert.Equal(t, "run-fresh-1", got.RunID)
		assert.Equal(t, string(state.PhaseRunning), got.Phase)
		assert.Equal(t, store.RunIntentRunning, got.RunIntent)
		assert.NotContains(t, disp.StoppedIDs(), agentID)
	})

	t.Run("broker_err_stop_run_not_found_returns_run_changed", func(t *testing.T) {
		agentID := uuid.NewString()
		require.NoError(t, s.CreateAgent(ctx, &store.Agent{
			ID:              agentID,
			Slug:            "agent-broker-mismatch",
			Name:            "agent-broker-mismatch",
			ProjectID:       projID,
			RuntimeBrokerID: brokerID,
			Phase:           string(state.PhaseRunning),
		}))
		_, err := s.SetRunIntent(ctx, agentID, store.RunIntentRunning)
		require.NoError(t, err)
		_, err = db.ExecContext(ctx, "UPDATE agents SET run_id = ? WHERE id = ?", "run-stale-1", agentID)
		require.NoError(t, err)

		snapshot, err := s.GetAgent(ctx, agentID)
		require.NoError(t, err)

		srv.SetDispatcher(&eodErrorDispatcher{err: ErrStopRunNotFound})
		defer srv.SetDispatcher(disp)

		outcome, stopErr := deps.StopAgent(ctx, snapshot)
		require.NoError(t, stopErr)
		assert.Equal(t, eodshutoff.StopOutcomeRunChanged, outcome)

		got, err := s.GetAgent(ctx, agentID)
		require.NoError(t, err)
		assert.Equal(t, string(state.PhaseRunning), got.Phase, "ErrStopRunNotFound must not overwrite phase to PhaseStopped")
	})

	t.Run("phase_suspended_non_autowaking_preserves_checkpoint_and_returns_skipped", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			reason  state.SuspendReason
			runtime string
		}{
			{name: "user_broker", reason: state.SuspendReasonUser, runtime: "docker"},
			{name: "self_broker", reason: state.SuspendReasonSelf, runtime: "docker"},
			{name: "budget_exhausted_broker", reason: state.SuspendReasonBudgetExhausted, runtime: "docker"},
			{name: "user_managed", reason: state.SuspendReasonUser, runtime: ManagedRuntimePrefix + "test"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				agentID := uuid.NewString()
				require.NoError(t, s.CreateAgent(ctx, &store.Agent{
					ID:              agentID,
					Slug:            "agent-preserve-" + tc.name,
					Name:            "agent-preserve-" + tc.name,
					ProjectID:       projID,
					RuntimeBrokerID: brokerID,
					Runtime:         tc.runtime,
					Phase:           string(state.PhaseRunning),
				}))
				_, err := s.SetRunIntent(ctx, agentID, store.RunIntentRunning)
				require.NoError(t, err)
				_, err = db.ExecContext(ctx, "UPDATE agents SET run_id = ? WHERE id = ?", "run-pres-"+tc.name, agentID)
				require.NoError(t, err)

				snapshot, err := s.GetAgent(ctx, agentID)
				require.NoError(t, err)

				// Concurrently suspended by user/self/budget before StopAgent executes.
				require.NoError(t, s.UpdateAgentStatus(ctx, agentID, store.AgentStatusUpdate{
					Phase:           string(state.PhaseSuspended),
					ContainerStatus: "stopped",
					SuspendReason:   string(tc.reason),
				}))
				_, err = s.SetRunIntent(ctx, agentID, store.RunIntentStopped)
				require.NoError(t, err)

				outcome, stopErr := deps.StopAgent(ctx, snapshot)
				require.NoError(t, stopErr)
				assert.Equal(t, eodshutoff.StopOutcomeSkipped, outcome)
				assert.NotContains(t, disp.StoppedIDs(), agentID)

				after, err := s.GetAgent(ctx, agentID)
				require.NoError(t, err)
				assert.Equal(t, string(state.PhaseSuspended), after.Phase, "non-auto-waking suspend checkpoint must be preserved")
				assert.Equal(t, string(tc.reason), after.SuspendReason, "SuspendReason must remain intact")
			})
		}
	})
}

func TestEODShutoff_SQLiteCASFencingAndCancelledBaseCtxRollback(t *testing.T) {
	ctx := context.Background()
	srv, s := testServer(t)
	setServerExperimentDefault(t, srv, experiments.AutoShutoff, true)
	disp := &eodRecordingDispatcher{}
	srv.SetDispatcher(disp)

	brokerID := uuid.NewString()
	projID := uuid.NewString()
	agentID := uuid.NewString()
	require.NoError(t, s.CreateRuntimeBroker(ctx, &store.RuntimeBroker{
		ID:     brokerID,
		Name:   "eod-cas-broker",
		Slug:   "eod-cas-broker",
		Status: store.BrokerStatusOnline,
	}))
	require.NoError(t, s.CreateProject(ctx, &store.Project{
		ID:   projID,
		Name: "EOD CAS Project",
		Slug: "eod-cas-project",
	}))
	require.NoError(t, s.CreateAgent(ctx, &store.Agent{
		ID:              agentID,
		Slug:            "agent-cas-rollback",
		Name:            "agent-cas-rollback",
		ProjectID:       projID,
		RuntimeBrokerID: brokerID,
		Phase:           string(state.PhaseRunning),
	}))
	_, err := s.SetRunIntent(ctx, agentID, store.RunIntentRunning)
	require.NoError(t, err)

	deps := eodShutoffDeps{s: srv}

	// 1. Real SQLite CAS fencing: UpdateState preserves Day D+1 when a slow Day D
	//    callback refuses to overwrite a newer watermark.
	dayD := eodshutoff.State{
		LastFiredDate:     "2026-12-15",
		LastFiredTimezone: "UTC",
		LastFiredTime:     "17:00",
		LastFiredAt:       "2026-12-15T17:00:00Z",
	}
	dayDPlus1 := eodshutoff.State{
		LastFiredDate:     "2026-12-16",
		LastFiredTimezone: "UTC",
		LastFiredTime:     "17:00",
		LastFiredAt:       "2026-12-16T17:00:00Z",
		LastStoppedCount:  5,
	}
	require.NoError(t, deps.UpdateState(ctx, func(_ eodshutoff.State) (eodshutoff.State, bool) {
		return dayD, true
	}))
	require.NoError(t, deps.UpdateState(ctx, func(_ eodshutoff.State) (eodshutoff.State, bool) {
		return dayDPlus1, true
	}))
	// Simulated slow Day D final-count worker sees Day D+1 and leaves it untouched.
	require.NoError(t, deps.UpdateState(ctx, func(cur eodshutoff.State) (eodshutoff.State, bool) {
		if cur.LastFiredDate != dayD.LastFiredDate || cur.LastFiredAt != dayD.LastFiredAt {
			return cur, false
		}
		stale := dayD
		stale.LastStoppedCount = 1
		return stale, true
	}))
	gotState, err := deps.ReadState(ctx)
	require.NoError(t, err)
	assert.Equal(t, dayDPlus1, gotState, "SQLite CAS must not allow slow Day D write to rewind Day D+1")

	// 2. Real SQLite end-to-end zero-dispatch rollback when baseCtx is cancelled
	//    (simulating CleanupBackgroundResources cancelling baseCtx before stop).
	prior := eodshutoff.State{LastFiredDate: "2026-12-14", LastStoppedCount: 3}
	require.NoError(t, deps.UpdateState(ctx, func(_ eodshutoff.State) (eodshutoff.State, bool) {
		return prior, true
	}))
	current := eodshutoff.State{
		LastFiredDate:     "2026-12-15",
		LastFiredTimezone: "UTC",
		LastFiredTime:     "17:00",
		LastFiredAt:       "2026-12-15T17:00:00Z",
	}
	require.NoError(t, deps.UpdateState(ctx, func(_ eodshutoff.State) (eodshutoff.State, bool) {
		return current, true
	}))

	agent, err := s.GetAgent(ctx, agentID)
	require.NoError(t, err)

	cancelledLife, cancelLife := context.WithCancel(ctx)
	cancelLife()
	w := eodshutoff.NewWorker(deps, func() context.Context { return cancelledLife })
	priorCopy := prior
	require.True(t, w.Enqueue(eodshutoff.SweepRequest{
		State:      current,
		PriorState: &priorCopy,
		Summary:    eodshutoff.SweepSummary{LocalDay: "2026-12-15", ScheduledTime: "17:00", Timezone: "UTC"},
		Targets:    []store.Agent{*agent},
	}))
	waitCtx, cancelWait := context.WithTimeout(ctx, 5*time.Second)
	defer cancelWait()
	require.NoError(t, w.Wait(waitCtx))

	gotAfterRollback, err := deps.ReadState(ctx)
	require.NoError(t, err)
	assert.Equal(t, prior, gotAfterRollback, "cancelled baseCtx shutdown must revert SQLite watermark to prior state")
	assert.Empty(t, disp.StoppedIDs())
}
