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

package usagequota

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

type fakeInterventionDeps struct {
	st            store.Store
	hubID         string
	enabled       atomic.Bool
	nowMu         sync.Mutex
	now           time.Time
	evalFn        func(ctx context.Context, agent *store.Agent, billingUserID string, now time.Time) (string, []store.QuotaInterventionRuleRef, error)
	resolveFn     func(ctx context.Context, row *store.UsageBudgetState, now time.Time) (*InterventionCrossing, error)
	listRunningFn func(ctx context.Context, needGroups bool) ([]RunningAgentSnapshot, error)
	canSuspFn     func(ctx context.Context, agent *store.Agent) (bool, string)
	stopBlkFn     func(agent *store.Agent) bool
	noticeMu      sync.Mutex
	notices       []string
	noticeFn      func(ctx context.Context, agent *store.Agent, message string) error
	suspFn        func(ctx context.Context, agent *store.Agent) (InterventionExecOutcome, string, error)
	stopFn        func(ctx context.Context, agentID, runID string) (InterventionExecOutcome, string, error)
}

func (f *fakeInterventionDeps) Store() store.Store             { return f.st }
func (f *fakeInterventionDeps) OperationalQuotasEnabled() bool { return f.enabled.Load() }
func (f *fakeInterventionDeps) HubID() string                  { return f.hubID }
func (f *fakeInterventionDeps) Logger() *slog.Logger           { return slog.Default() }
func (f *fakeInterventionDeps) Now() time.Time {
	f.nowMu.Lock()
	defer f.nowMu.Unlock()
	return f.now
}
func (f *fakeInterventionDeps) SetNow(t time.Time) {
	f.nowMu.Lock()
	f.now = t
	f.nowMu.Unlock()
}
func (f *fakeInterventionDeps) EvaluateStrongestAction(ctx context.Context, agent *store.Agent, billingUserID string, now time.Time) (string, []store.QuotaInterventionRuleRef, error) {
	if f.evalFn != nil {
		return f.evalFn(ctx, agent, billingUserID, now)
	}
	return "", nil, nil
}
func (f *fakeInterventionDeps) ResolveExhaustedScopeCrossing(ctx context.Context, row *store.UsageBudgetState, now time.Time) (*InterventionCrossing, error) {
	if f.resolveFn != nil {
		return f.resolveFn(ctx, row, now)
	}
	return nil, nil
}
func (f *fakeInterventionDeps) ListRunningAgentsForReconcile(ctx context.Context, needGroups bool) ([]RunningAgentSnapshot, error) {
	if f.listRunningFn != nil {
		return f.listRunningFn(ctx, needGroups)
	}
	return nil, nil
}
func (f *fakeInterventionDeps) CanSuspend(ctx context.Context, agent *store.Agent) (bool, string) {
	if f.canSuspFn != nil {
		return f.canSuspFn(ctx, agent)
	}
	return true, ""
}
func (f *fakeInterventionDeps) SystemStopBlocked(agent *store.Agent) bool {
	if f.stopBlkFn != nil {
		return f.stopBlkFn(agent)
	}
	return false
}
func (f *fakeInterventionDeps) SendAgentNotice(ctx context.Context, agent *store.Agent, message string) error {
	if f.noticeFn != nil {
		if err := f.noticeFn(ctx, agent, message); err != nil {
			return err
		}
	}
	f.noticeMu.Lock()
	f.notices = append(f.notices, message)
	f.noticeMu.Unlock()
	return nil
}
func (f *fakeInterventionDeps) ExecuteSuspend(ctx context.Context, agent *store.Agent) (InterventionExecOutcome, string, error) {
	if f.suspFn != nil {
		return f.suspFn(ctx, agent)
	}
	return InterventionExecDispatched, "suspended", nil
}
func (f *fakeInterventionDeps) ExecuteStop(ctx context.Context, agentID, runID string) (InterventionExecOutcome, string, error) {
	if f.stopFn != nil {
		return f.stopFn(ctx, agentID, runID)
	}
	return InterventionExecDispatched, "stopped", nil
}

func TestRuleCanBlock_AndActionStrengthRank(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	capVal := int64(50000)
	assert.True(t, RuleCanBlock(&capVal, store.TokenActionPauseNew, nil, now))
	assert.True(t, RuleCanBlock(&capVal, store.TokenActionSuspendAndPause, nil, now))
	assert.True(t, RuleCanBlock(&capVal, store.TokenActionStopAndPause, nil, now))
	assert.False(t, RuleCanBlock(&capVal, store.TokenActionNotifyOnly, nil, now))

	future := now.Add(time.Hour)
	assert.False(t, RuleCanBlock(&capVal, store.TokenActionStopAndPause, &future, now))
	past := now.Add(-time.Second)
	assert.True(t, RuleCanBlock(&capVal, store.TokenActionStopAndPause, &past, now))

	assert.Greater(t, ActionStrengthRank(store.TokenActionStopAndPause), ActionStrengthRank(store.TokenActionSuspendAndPause))
	assert.Greater(t, ActionStrengthRank(store.TokenActionSuspendAndPause), ActionStrengthRank(store.TokenActionPauseNew))
	assert.Greater(t, ActionStrengthRank(store.TokenActionPauseNew), ActionStrengthRank(store.TokenActionNotifyOnly))
}

func TestInterventionCoordinator_NeverSuspendNeverEscalatesAndLostAckRecovery(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)
	t.Cleanup(func() { _ = cs.Close() })

	proj := &store.Project{ID: uuid.NewString(), Name: "Atlas", Slug: "atlas-iv"}
	require.NoError(t, cs.CreateProject(ctx, proj))

	ag := &store.Agent{
		ID:              uuid.NewString(),
		Slug:            "worker-1",
		Name:            "worker-1",
		ProjectID:       proj.ID,
		RuntimeBrokerID: "broker-1",
		Phase:           string(state.PhaseRunning),
		RunID:           "run-1",
		SuspendPolicy:   store.SuspendPolicyNever,
	}
	require.NoError(t, cs.CreateAgent(ctx, ag))
	_, err := cs.SetAgentRunID(ctx, ag.ID, ag.RunID, nil)
	require.NoError(t, err)

	t0 := time.Date(2026, 12, 29, 18, 0, 0, 0, time.UTC)
	deps := &fakeInterventionDeps{
		st:    cs,
		hubID: "hub-a",
		now:   t0,
		canSuspFn: func(_ context.Context, a *store.Agent) (bool, string) {
			if a.SuspendPolicy == store.SuspendPolicyNever {
				return false, "never_suspend"
			}
			return true, ""
		},
	}
	deps.enabled.Store(true)
	var stopCalls atomic.Int32
	deps.stopFn = func(_ context.Context, _, _ string) (InterventionExecOutcome, string, error) {
		stopCalls.Add(1)
		return InterventionExecDispatched, "stopped", nil
	}

	coord := NewInterventionCoordinator(deps)
	coord.SetGracePeriod(30 * time.Second)

	// 1. suspend_and_pause on never_suspend agent records skipped, sends no notice, never calls stop.
	cSusp := InterventionCrossing{
		CrossingID:     "c-1",
		LimitDefID:     uuid.NewString(),
		LimitName:      store.LimitLLMUnitsPerProjectWeek,
		Unit:           store.LimitUnitQuotaMillis,
		ScopeKind:      store.UsageScopeKindProject,
		ScopeID:        proj.ID,
		WindowStartUTC: t0.Add(-24 * time.Hour),
		WindowEndUTC:   t0.Add(24 * time.Hour),
		Consumed:       40000,
		Cap:            40000,
		Action:         store.TokenActionSuspendAndPause,
	}
	sched := coord.ScheduleFromCrossing(ctx, cSusp, []InterventionCandidate{{Agent: *ag, Generation: 1}})
	assert.Empty(t, sched.ToNotice)
	assert.Equal(t, []string{"worker-1"}, sched.SkippedNeverSuspend)
	assert.Equal(t, int32(0), stopCalls.Load())

	rows, err := cs.ListQuotaInterventionsByAgent(ctx, ag.ID, 10)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, store.QuotaInterventionStatusSkipped, rows[0].Status)
	assert.Equal(t, "never_suspend", rows[0].Reason)

	// 2. Explicit stop_and_pause reopens and succeeds even with never_suspend!
	cStop := cSusp
	cStop.CrossingID = "c-2"
	cStop.Action = store.TokenActionStopAndPause
	deps.evalFn = func(_ context.Context, _ *store.Agent, _ string, _ time.Time) (string, []store.QuotaInterventionRuleRef, error) {
		return store.TokenActionStopAndPause, nil, nil
	}
	sched2 := coord.ScheduleFromCrossing(ctx, cStop, []InterventionCandidate{{Agent: *ag, Generation: 1}})
	require.Len(t, sched2.ToNotice, 1)
	coord.DispatchNotices(ctx, cStop, sched2.ToNotice)
	require.Len(t, deps.notices, 1)
	assert.Contains(t, deps.notices[0], "gracefully stopped")

	// Advance past grace and simulate lost-ack: first ExecuteStop returns retryable after stopping agent in store.
	deps.SetNow(t0.Add(31 * time.Second))
	var attempt atomic.Int32
	deps.stopFn = func(ctx context.Context, agentID, _ string) (InterventionExecOutcome, string, error) {
		if attempt.Add(1) == 1 {
			// Broker stopped the agent, but ack was lost before Hub recorded success.
			_ = cs.UpdateAgentStatus(ctx, agentID, store.AgentStatusUpdate{
				Phase:           string(state.PhaseStopped),
				ContainerStatus: "stopped",
			})
			return InterventionExecRetryable, "dispatch_failed", errors.New("lost ack")
		}
		stopCalls.Add(1)
		return InterventionExecDispatched, "stopped", nil
	}

	n, err := coord.ProcessDue(ctx, 10)
	require.NoError(t, err)
	assert.Equal(t, 1, n)

	// Retry after backoff: worker sees agent is already stopped for run-1 -> marks succeeded without calling stop again!
	deps.SetNow(t0.Add(40 * time.Second))
	n, err = coord.ProcessDue(ctx, 10)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.Equal(t, int32(0), stopCalls.Load(), "lost-ack recovery must NOT double-dispatch stop")

	rows, err = cs.ListQuotaInterventionsByAgent(ctx, ag.ID, 10)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, store.QuotaInterventionStatusSucceeded, rows[0].Status)
	assert.Equal(t, "already_stopped", rows[0].Reason)
}

func TestInterventionCoordinator_SkipSweepDoesNotTouchUnrelatedDueRows(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)
	t.Cleanup(func() { _ = cs.Close() })

	t0 := time.Date(2026, 12, 29, 18, 0, 0, 0, time.UTC)

	// Seed 3 unrelated due pending interventions for other agents.
	otherAgentIDs := []string{uuid.NewString(), uuid.NewString(), uuid.NewString()}
	for _, aid := range otherAgentIDs {
		_, err := cs.UpsertQuotaIntervention(ctx, store.QuotaInterventionUpsertRequest{
			AgentID:    aid,
			RunID:      "run-other-" + aid[:8],
			Generation: 1,
			Action:     store.TokenActionStopAndPause,
			DueAt:      t0.Add(-5 * time.Second),
			Now:        t0.Add(-35 * time.Second),
			RuleRefs: []store.QuotaInterventionRuleRef{{
				LimitDefID:     uuid.NewString(),
				LimitName:      store.LimitLLMUnitsPerProjectWeek,
				ScopeKind:      store.UsageScopeKindProject,
				ScopeID:        "proj-other",
				WindowStartUTC: t0.Add(-24 * time.Hour),
				Action:         store.TokenActionStopAndPause,
				CrossingID:     "c-other-" + aid[:8],
			}},
		})
		require.NoError(t, err)
	}

	deps := &fakeInterventionDeps{
		st:    cs,
		hubID: "hub-a",
		now:   t0,
		canSuspFn: func(_ context.Context, a *store.Agent) (bool, string) {
			if a.SuspendPolicy == store.SuspendPolicyNever {
				return false, "never_suspend"
			}
			return true, ""
		},
	}
	deps.enabled.Store(true)
	coord := NewInterventionCoordinator(deps)

	// Run a skip-heavy sweep across 5 never_suspend agents.
	cands := make([]InterventionCandidate, 0, 5)
	for i := 0; i < 5; i++ {
		cands = append(cands, InterventionCandidate{
			Agent: store.Agent{
				ID:            uuid.NewString(),
				Slug:          "skip-ag",
				RunID:         "run-skip",
				SuspendPolicy: store.SuspendPolicyNever,
			},
			Generation: 1,
		})
	}
	sched := coord.ScheduleFromCrossing(ctx, InterventionCrossing{
		CrossingID:     "c-skip-sweep",
		LimitDefID:     uuid.NewString(),
		LimitName:      store.LimitLLMUnitsPerProjectWeek,
		Unit:           store.LimitUnitQuotaMillis,
		ScopeKind:      store.UsageScopeKindProject,
		ScopeID:        "proj-skip",
		WindowStartUTC: t0.Add(-24 * time.Hour),
		WindowEndUTC:   t0.Add(24 * time.Hour),
		Consumed:       50_000,
		Cap:            50_000,
		Action:         store.TokenActionSuspendAndPause,
	}, cands)
	assert.Len(t, sched.SkippedNeverSuspend, 5)
	assert.Empty(t, sched.ToNotice)

	// Every unrelated due pending row must remain completely untouched.
	for _, aid := range otherAgentIDs {
		rows, err := cs.ListQuotaInterventionsByAgent(ctx, aid, 10)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		assert.Equal(t, store.QuotaInterventionStatusPending, rows[0].Status)
		assert.Equal(t, 0, rows[0].AttemptCount, "unrelated due row must not have attempt_count incremented")
		assert.Empty(t, rows[0].LeaseOwner, "unrelated due row must not be leased by skip sweep")
		assert.Nil(t, rows[0].LeaseUntil)
	}
}

func TestFormatInterventionNotice_OmitsZeroPlaceholderWhenAmountsUnavailable(t *testing.T) {
	msgWeighted := FormatInterventionNotice(InterventionCrossing{
		LimitName: store.LimitLLMUnitsPerProjectWeek,
		Unit:      store.LimitUnitQuotaMillis,
	}, store.TokenActionStopAndPause, 30*time.Second)
	assert.NotContains(t, msgWeighted, "0/0")
	assert.Contains(t, msgWeighted, "Operational quota exhausted (llm_units_per_project_week)")
	assert.Contains(t, msgWeighted, "gracefully stopped")

	msgCost := FormatInterventionNotice(InterventionCrossing{
		LimitName: store.LimitLLMCostUSDPerProjectMonth,
		Unit:      store.LimitUnitUSDMicros,
	}, store.TokenActionStopAndPause, 30*time.Second)
	assert.NotContains(t, msgCost, "0/0")
	assert.Contains(t, msgCost, "Estimated cost budget exhausted (llm_cost_usd_per_project_month)")

	msgTok := FormatInterventionNotice(InterventionCrossing{
		LimitName: store.LimitLLMTokensPerProjectDay,
		Unit:      store.LimitUnitTokens,
	}, store.TokenActionSuspendAndPause, 30*time.Second)
	assert.NotContains(t, msgTok, "0/0")
	assert.Contains(t, msgTok, "Token budget exhausted (llm_tokens_per_project_day)")
	assert.Contains(t, msgTok, "gracefully suspended")
}

func TestInterventionCoordinator_NoticeFailureRetriesAndNeverDispatchesWithoutNotice(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)
	t.Cleanup(func() { _ = cs.Close() })

	proj := &store.Project{ID: uuid.NewString(), Name: "NoticeFail", Slug: "notice-fail-iv"}
	require.NoError(t, cs.CreateProject(ctx, proj))

	// Case A: persistent notice failure exhausts retries and marks failed with notice_delivery_failed (0 stops).
	agFail := &store.Agent{
		ID: uuid.NewString(), Slug: "ag-notice-fail", Name: "ag-notice-fail",
		ProjectID: proj.ID, RuntimeBrokerID: "broker-1",
		Phase: string(state.PhaseRunning), RunID: "run-nf-1",
	}
	require.NoError(t, cs.CreateAgent(ctx, agFail))
	_, err := cs.SetAgentRunID(ctx, agFail.ID, agFail.RunID, nil)
	require.NoError(t, err)

	t0 := time.Date(2026, 12, 29, 18, 0, 0, 0, time.UTC)
	var stopCalls atomic.Int32
	deps := &fakeInterventionDeps{
		st:    cs,
		hubID: "hub-a",
		now:   t0,
		evalFn: func(_ context.Context, _ *store.Agent, _ string, _ time.Time) (string, []store.QuotaInterventionRuleRef, error) {
			return store.TokenActionStopAndPause, []store.QuotaInterventionRuleRef{{
				LimitName: store.LimitLLMUnitsPerProjectWeek,
				Action:    store.TokenActionStopAndPause,
			}}, nil
		},
		noticeFn: func(_ context.Context, _ *store.Agent, _ string) error {
			return errors.New("broker unreachable")
		},
		stopFn: func(_ context.Context, _, _ string) (InterventionExecOutcome, string, error) {
			stopCalls.Add(1)
			return InterventionExecDispatched, "stopped", nil
		},
	}
	deps.enabled.Store(true)
	coord := NewInterventionCoordinator(deps)
	coord.SetGracePeriod(30 * time.Second)
	coord.SetRetryBackoff(5 * time.Second)
	coord.SetMaxAttempts(3)

	cStop := InterventionCrossing{
		CrossingID: "c-nf", LimitDefID: uuid.NewString(), LimitName: store.LimitLLMUnitsPerProjectWeek,
		Unit: store.LimitUnitQuotaMillis, ScopeKind: store.UsageScopeKindProject, ScopeID: proj.ID,
		WindowStartUTC: t0.Add(-time.Hour), WindowEndUTC: t0.Add(time.Hour),
		Consumed: 50_000, Cap: 50_000, Action: store.TokenActionStopAndPause,
	}
	sched := coord.ScheduleFromCrossing(ctx, cStop, []InterventionCandidate{{Agent: *agFail, Generation: 1}})
	coord.DispatchNotices(ctx, cStop, sched.ToNotice) // fails

	// Process 3 retry attempts; stop must NEVER be called.
	for i := 0; i < 3; i++ {
		deps.SetNow(t0.Add(time.Duration(31+i*6) * time.Second))
		n, pErr := coord.ProcessDue(ctx, 10)
		require.NoError(t, pErr)
		assert.Equal(t, 1, n)
	}
	assert.Equal(t, int32(0), stopCalls.Load(), "must NEVER dispatch stop without notice")
	rows, err := cs.ListQuotaInterventionsByAgent(ctx, agFail.ID, 10)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, store.QuotaInterventionStatusFailed, rows[0].Status)
	assert.Equal(t, "notice_delivery_failed", rows[0].Reason)

	// Case B: transient notice failure succeeds on retry and enforces full 30s grace after notice_sent_at.
	agRetry := &store.Agent{
		ID: uuid.NewString(), Slug: "ag-notice-retry", Name: "ag-notice-retry",
		ProjectID: proj.ID, RuntimeBrokerID: "broker-1",
		Phase: string(state.PhaseRunning), RunID: "run-nr-1",
	}
	require.NoError(t, cs.CreateAgent(ctx, agRetry))
	_, err = cs.SetAgentRunID(ctx, agRetry.ID, agRetry.RunID, nil)
	require.NoError(t, err)

	var noticeAttempts atomic.Int32
	var dispatchTime time.Time
	deps.SetNow(t0)
	deps.noticeFn = func(_ context.Context, _ *store.Agent, _ string) error {
		if noticeAttempts.Add(1) == 1 {
			return errors.New("transient notice error")
		}
		return nil
	}
	deps.stopFn = func(_ context.Context, _, _ string) (InterventionExecOutcome, string, error) {
		dispatchTime = deps.Now()
		stopCalls.Add(1)
		return InterventionExecDispatched, "stopped", nil
	}

	schedB := coord.ScheduleFromCrossing(ctx, cStop, []InterventionCandidate{{Agent: *agRetry, Generation: 1}})
	coord.DispatchNotices(ctx, cStop, schedB.ToNotice) // attempt 1 fails

	// Claim at t0+31s -> notice attempt 2 succeeds, arms due_at = t0+61s, does NOT dispatch yet!
	noticeDeliveredAt := t0.Add(31 * time.Second)
	deps.SetNow(noticeDeliveredAt)
	n, err := coord.ProcessDue(ctx, 10)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.Equal(t, int32(0), stopCalls.Load(), "must wait full 30s grace after delayed notice")

	// At t0+60s (29s after notice): still not dispatched!
	deps.SetNow(t0.Add(60 * time.Second))
	n, err = coord.ProcessDue(ctx, 10)
	require.NoError(t, err)
	assert.Equal(t, 0, n)
	assert.Equal(t, int32(0), stopCalls.Load())

	// At t0+61s (30s after notice): dispatches!
	deps.SetNow(t0.Add(61 * time.Second))
	n, err = coord.ProcessDue(ctx, 10)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.Equal(t, int32(1), stopCalls.Load())
	assert.GreaterOrEqual(t, dispatchTime.Sub(noticeDeliveredAt), 30*time.Second)
}

func TestInterventionCoordinator_SimulatedCrashBeforeNoticeArmsFullGrace(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)
	t.Cleanup(func() { _ = cs.Close() })

	proj := &store.Project{ID: uuid.NewString(), Name: "CrashProj", Slug: "crash-proj-iv"}
	require.NoError(t, cs.CreateProject(ctx, proj))
	ag := &store.Agent{
		ID: uuid.NewString(), Slug: "ag-crash-1", Name: "ag-crash-1",
		ProjectID: proj.ID, RuntimeBrokerID: "broker-1",
		Phase: string(state.PhaseRunning), RunID: "run-crash-1",
	}
	require.NoError(t, cs.CreateAgent(ctx, ag))
	_, err := cs.SetAgentRunID(ctx, ag.ID, ag.RunID, nil)
	require.NoError(t, err)

	t0 := time.Date(2026, 12, 29, 18, 0, 0, 0, time.UTC)
	var stopCalls atomic.Int32
	var dispatchTime time.Time
	var deps *fakeInterventionDeps
	deps = &fakeInterventionDeps{
		st:    cs,
		hubID: "hub-b",
		now:   t0,
		evalFn: func(_ context.Context, _ *store.Agent, _ string, _ time.Time) (string, []store.QuotaInterventionRuleRef, error) {
			return store.TokenActionStopAndPause, []store.QuotaInterventionRuleRef{{
				LimitName: store.LimitLLMUnitsPerProjectWeek,
				Action:    store.TokenActionStopAndPause,
			}}, nil
		},
		stopFn: func(_ context.Context, _, _ string) (InterventionExecOutcome, string, error) {
			dispatchTime = deps.Now()
			stopCalls.Add(1)
			return InterventionExecDispatched, "stopped", nil
		},
	}
	deps.enabled.Store(true)
	coord := NewInterventionCoordinator(deps)
	coord.SetGracePeriod(30 * time.Second)

	// Upsert row and simulate Hub crash BEFORE DispatchNotices runs!
	_, err = cs.UpsertQuotaIntervention(ctx, store.QuotaInterventionUpsertRequest{
		AgentID: ag.ID, RunID: ag.RunID, Generation: 1,
		Action: store.TokenActionStopAndPause, DueAt: t0.Add(30 * time.Second), Now: t0,
		RuleRefs: []store.QuotaInterventionRuleRef{{
			LimitDefID: uuid.NewString(), LimitName: store.LimitLLMUnitsPerProjectWeek,
			ScopeKind: store.UsageScopeKindProject, ScopeID: proj.ID,
			WindowStartUTC: t0.Add(-time.Hour), Action: store.TokenActionStopAndPause, CrossingID: "c-crash",
		}},
	})
	require.NoError(t, err)

	// Replica B claims at t0+35s -> sees NoticedAction=="" -> sends notice, arms full 30s grace (due_at=t0+65s), does NOT stop!
	noticeAt := t0.Add(35 * time.Second)
	deps.SetNow(noticeAt)
	n, err := coord.ProcessDue(ctx, 10)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.Equal(t, int32(0), stopCalls.Load())
	assert.Len(t, deps.notices, 1)

	// At t0+65s (30s after noticeAt): dispatches!
	deps.SetNow(t0.Add(65 * time.Second))
	n, err = coord.ProcessDue(ctx, 10)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.Equal(t, int32(1), stopCalls.Load())
	assert.GreaterOrEqual(t, dispatchTime.Sub(noticeAt), 30*time.Second)
}

func TestInterventionCoordinator_BoundedConcurrencyNoticesDoNotStarveOrCutGrace(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)
	t.Cleanup(func() { _ = cs.Close() })

	proj := &store.Project{ID: uuid.NewString(), Name: "ConcProj", Slug: "conc-proj-iv"}
	require.NoError(t, cs.CreateProject(ctx, proj))

	t0 := time.Date(2026, 12, 29, 18, 0, 0, 0, time.UTC)
	var agents []InterventionCandidate
	for i := 0; i < 10; i++ {
		slug := "ag-conc-" + uuid.NewString()[:8]
		ag := &store.Agent{
			ID: uuid.NewString(), Slug: slug, Name: slug,
			ProjectID: proj.ID, RuntimeBrokerID: "broker-1",
			Phase: string(state.PhaseRunning), RunID: "run-conc-" + uuid.NewString()[:8],
		}
		require.NoError(t, cs.CreateAgent(ctx, ag))
		_, err := cs.SetAgentRunID(ctx, ag.ID, ag.RunID, nil)
		require.NoError(t, err)
		agents = append(agents, InterventionCandidate{Agent: *ag, Generation: 1})
	}

	// First 2 agents have slow notices (150ms); remaining 8 are fast (1ms).
	// With bounded concurrency (8), fast agents finish concurrently without waiting
	// sequentially behind slow agents, and every noticed row gets due_at >= notice_sent_at + 30s.
	slowIDs := map[string]bool{agents[0].Agent.ID: true, agents[1].Agent.ID: true}
	var inFlight, maxInFlight atomic.Int32
	deps := &fakeInterventionDeps{
		st:    cs,
		hubID: "hub-a",
		now:   t0,
		noticeFn: func(_ context.Context, a *store.Agent, _ string) error {
			cur := inFlight.Add(1)
			for {
				prev := maxInFlight.Load()
				if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			defer inFlight.Add(-1)
			if slowIDs[a.ID] {
				time.Sleep(150 * time.Millisecond)
			} else {
				time.Sleep(10 * time.Millisecond)
			}
			return nil
		},
	}
	deps.enabled.Store(true)
	coord := NewInterventionCoordinator(deps)
	coord.SetGracePeriod(30 * time.Second)

	cStop := InterventionCrossing{
		CrossingID: "c-conc", LimitDefID: uuid.NewString(), LimitName: store.LimitLLMUnitsPerProjectWeek,
		Unit: store.LimitUnitQuotaMillis, ScopeKind: store.UsageScopeKindProject, ScopeID: proj.ID,
		WindowStartUTC: t0.Add(-time.Hour), WindowEndUTC: t0.Add(time.Hour),
		Consumed: 50_000, Cap: 50_000, Action: store.TokenActionStopAndPause,
	}
	sched := coord.ScheduleFromCrossing(ctx, cStop, agents)
	require.Len(t, sched.ToNotice, 10)

	deps.SetNow(t0.Add(2 * time.Second))
	coord.DispatchNotices(ctx, cStop, sched.ToNotice)

	assert.GreaterOrEqual(t, maxInFlight.Load(), int32(2), "notices must run concurrently")
	assert.LessOrEqual(t, maxInFlight.Load(), int32(defaultInterventionNoticeConcurrency), "notices must respect concurrency bound")

	for _, cand := range agents {
		rows, err := cs.ListQuotaInterventionsByAgent(ctx, cand.Agent.ID, 10)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		require.NotNil(t, rows[0].NoticeSentAt)
		assert.Equal(t, store.TokenActionStopAndPause, rows[0].NoticedAction)
		assert.False(t, rows[0].DueAt.Before(rows[0].NoticeSentAt.Add(30*time.Second)),
			"due_at must be at least notice_sent_at + full grace")
	}
}

func TestInterventionCoordinator_ReconcileExhaustedScopesRecoversMissedSchedule(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)
	t.Cleanup(func() { _ = cs.Close() })

	proj := &store.Project{ID: uuid.NewString(), Name: "Reconcile", Slug: "reconcile-iv"}
	require.NoError(t, cs.CreateProject(ctx, proj))
	otherProj := &store.Project{ID: uuid.NewString(), Name: "Other", Slug: "other-iv"}
	require.NoError(t, cs.CreateProject(ctx, otherProj))

	def, err := cs.CreateLimitDefinition(ctx, &store.LimitDefinition{
		ID:           uuid.NewString(),
		Name:         store.LimitLLMUnitsPerProjectWeek,
		ResourceType: "llm_units",
		Unit:         store.LimitUnitQuotaMillis,
	})
	require.NoError(t, err)

	t0 := time.Date(2026, 12, 29, 18, 0, 0, 0, time.UTC)

	// Persist an active exhausted usage_budget_state row WITHOUT calling ScheduleFromCrossing
	// (simulates a Hub crash or transient error right after the budget-state CAS).
	_, err = cs.CreateUsageBudgetState(ctx, &store.UsageBudgetState{
		LimitDefinitionID: def.ID,
		ScopeKind:         store.UsageScopeKindProject,
		ScopeID:           proj.ID,
		WindowStartUTC:    t0.Add(-24 * time.Hour),
		WindowEndUTC:      t0.Add(24 * time.Hour),
		State:             store.UsageBudgetStateExhausted,
		ConsumedAtEval:    40_000,
		CapAtEval:         40_000,
	})
	require.NoError(t, err)

	inScopeAg := store.Agent{
		ID: uuid.NewString(), Slug: "in-scope-1", Name: "in-scope-1",
		ProjectID: proj.ID, RuntimeBrokerID: "broker-1",
		Phase: string(state.PhaseRunning), RunID: "run-in-1",
	}
	alreadyDoneAg := store.Agent{
		ID: uuid.NewString(), Slug: "in-scope-done", Name: "in-scope-done",
		ProjectID: proj.ID, RuntimeBrokerID: "broker-1",
		Phase: string(state.PhaseRunning), RunID: "run-done-1",
	}
	outOfScopeAg := store.Agent{
		ID: uuid.NewString(), Slug: "out-scope-1", Name: "out-scope-1",
		ProjectID: otherProj.ID, RuntimeBrokerID: "broker-1",
		Phase: string(state.PhaseRunning), RunID: "run-out-1",
	}

	// Pre-seed a terminal succeeded intervention for alreadyDoneAg to verify suppression.
	seedRes, err := cs.UpsertQuotaIntervention(ctx, store.QuotaInterventionUpsertRequest{
		AgentID: alreadyDoneAg.ID, RunID: alreadyDoneAg.RunID, Generation: 1,
		Action: store.TokenActionStopAndPause, DueAt: t0.Add(-10 * time.Second), Now: t0.Add(-40 * time.Second),
	})
	require.NoError(t, err)
	claimed, err := cs.ClaimDueQuotaInterventions(ctx, t0.Add(-5*time.Second), "hub-a", 60*time.Second, 10)
	require.NoError(t, err)
	require.Len(t, claimed, 1)
	_, err = cs.FinalizeQuotaIntervention(ctx, seedRes.Intervention.ID, "hub-a", claimed[0].Revision, store.QuotaInterventionStatusSucceeded, "stopped", "", t0.Add(-4*time.Second))
	require.NoError(t, err)

	deps := &fakeInterventionDeps{
		st:    cs,
		hubID: "hub-a",
		now:   t0,
		resolveFn: func(_ context.Context, row *store.UsageBudgetState, _ time.Time) (*InterventionCrossing, error) {
			if row.ScopeID != proj.ID {
				return nil, nil
			}
			return &InterventionCrossing{
				CrossingID:     "reconcile:" + row.ID,
				LimitDefID:     row.LimitDefinitionID,
				LimitName:      store.LimitLLMUnitsPerProjectWeek,
				Unit:           store.LimitUnitQuotaMillis,
				ScopeKind:      row.ScopeKind,
				ScopeID:        row.ScopeID,
				WindowStartUTC: row.WindowStartUTC,
				WindowEndUTC:   row.WindowEndUTC,
				Consumed:       40_000,
				Cap:            40_000,
				Action:         store.TokenActionStopAndPause,
			}, nil
		},
		listRunningFn: func(_ context.Context, _ bool) ([]RunningAgentSnapshot, error) {
			return []RunningAgentSnapshot{
				{Agent: inScopeAg, Generation: 1},
				{Agent: alreadyDoneAg, Generation: 1},
				{Agent: outOfScopeAg, Generation: 1},
			}, nil
		},
	}
	deps.enabled.Store(true)
	coord := NewInterventionCoordinator(deps)
	coord.SetGracePeriod(30 * time.Second)

	// 1. First reconciler sweep schedules and notices inScopeAg, suppresses alreadyDoneAg, and ignores outOfScopeAg.
	n, err := coord.ReconcileExhaustedScopes(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, n)

	inRows, err := cs.ListQuotaInterventionsByAgent(ctx, inScopeAg.ID, 10)
	require.NoError(t, err)
	require.Len(t, inRows, 1)
	assert.Equal(t, store.QuotaInterventionStatusPending, inRows[0].Status)
	assert.Equal(t, store.TokenActionStopAndPause, inRows[0].NoticedAction)
	assert.NotNil(t, inRows[0].NoticeSentAt)

	outRows, err := cs.ListQuotaInterventionsByAgent(ctx, outOfScopeAg.ID, 10)
	require.NoError(t, err)
	assert.Empty(t, outRows, "out-of-scope agent must receive no intervention")

	doneRows, err := cs.ListQuotaInterventionsByAgent(ctx, alreadyDoneAg.ID, 10)
	require.NoError(t, err)
	require.Len(t, doneRows, 1)
	assert.Equal(t, store.QuotaInterventionStatusSucceeded, doneRows[0].Status, "terminal row must stay suppressed")
	assert.Len(t, deps.notices, 1)

	// 2. Second reconciler sweep is completely idempotent: no duplicate rows, no duplicate notices.
	n2, err := coord.ReconcileExhaustedScopes(ctx)
	require.NoError(t, err)
	assert.Equal(t, 0, n2)
	assert.Len(t, deps.notices, 1)
	inRows2, err := cs.ListQuotaInterventionsByAgent(ctx, inScopeAg.ID, 10)
	require.NoError(t, err)
	require.Len(t, inRows2, 1)
	assert.Equal(t, inRows[0].Revision, inRows2[0].Revision, "idempotent reconciler sweep must not bump pending revision")
}

func TestInterventionCoordinator_ReconcileExhaustedScopesPaginatesBeyond200Rows(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)
	t.Cleanup(func() { _ = cs.Close() })

	targetProj := &store.Project{ID: uuid.NewString(), Name: "Target251", Slug: "target-251"}
	require.NoError(t, cs.CreateProject(ctx, targetProj))

	def, err := cs.CreateLimitDefinition(ctx, &store.LimitDefinition{
		ID:           uuid.NewString(),
		Name:         store.LimitLLMUnitsPerProjectWeek,
		ResourceType: "llm_units",
		Unit:         store.LimitUnitQuotaMillis,
	})
	require.NoError(t, err)

	t0 := time.Date(2026, 12, 29, 18, 0, 0, 0, time.UTC)

	// Seed 250 older exhausted pause_new usage_budget_state rows (> default page size of 200).
	for i := 0; i < 250; i++ {
		_, err = cs.CreateUsageBudgetState(ctx, &store.UsageBudgetState{
			LimitDefinitionID: def.ID,
			ScopeKind:         store.UsageScopeKindProject,
			ScopeID:           "pause-only-proj-" + uuid.NewString(),
			WindowStartUTC:    t0.Add(-24 * time.Hour),
			WindowEndUTC:      t0.Add(24 * time.Hour),
			State:             store.UsageBudgetStateExhausted,
			ConsumedAtEval:    10_000,
			CapAtEval:         10_000,
		})
		require.NoError(t, err)
	}

	// Seed 1 newer exhausted stop_and_pause usage_budget_state row (the 251st row).
	_, err = cs.CreateUsageBudgetState(ctx, &store.UsageBudgetState{
		LimitDefinitionID: def.ID,
		ScopeKind:         store.UsageScopeKindProject,
		ScopeID:           targetProj.ID,
		WindowStartUTC:    t0.Add(-24 * time.Hour),
		WindowEndUTC:      t0.Add(24 * time.Hour),
		State:             store.UsageBudgetStateExhausted,
		ConsumedAtEval:    40_000,
		CapAtEval:         40_000,
	})
	require.NoError(t, err)

	targetAg := store.Agent{
		ID: uuid.NewString(), Slug: "worker-251", Name: "worker-251",
		ProjectID: targetProj.ID, RuntimeBrokerID: "broker-1",
		Phase: string(state.PhaseRunning), RunID: "run-251",
	}

	var inspected atomic.Int32
	deps := &fakeInterventionDeps{
		st:    cs,
		hubID: "hub-a",
		now:   t0,
		resolveFn: func(_ context.Context, row *store.UsageBudgetState, _ time.Time) (*InterventionCrossing, error) {
			inspected.Add(1)
			if row.ScopeID != targetProj.ID {
				// Non-actionable pause_new scope.
				return nil, nil
			}
			return &InterventionCrossing{
				CrossingID:     "reconcile:" + row.ID,
				LimitDefID:     row.LimitDefinitionID,
				LimitName:      store.LimitLLMUnitsPerProjectWeek,
				Unit:           store.LimitUnitQuotaMillis,
				ScopeKind:      row.ScopeKind,
				ScopeID:        row.ScopeID,
				WindowStartUTC: row.WindowStartUTC,
				WindowEndUTC:   row.WindowEndUTC,
				Consumed:       40_000,
				Cap:            40_000,
				Action:         store.TokenActionStopAndPause,
			}, nil
		},
		listRunningFn: func(_ context.Context, _ bool) ([]RunningAgentSnapshot, error) {
			return []RunningAgentSnapshot{{Agent: targetAg, Generation: 1}}, nil
		},
	}
	deps.enabled.Store(true)
	coord := NewInterventionCoordinator(deps)
	coord.SetGracePeriod(30 * time.Second)

	n, err := coord.ReconcileExhaustedScopes(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, n, "251st stop_and_pause scope must not be starved behind 250 pause_new rows")
	assert.Equal(t, int32(251), inspected.Load(), "reconciler must paginate across all 251 exhausted states")

	rows, err := cs.ListQuotaInterventionsByAgent(ctx, targetAg.ID, 10)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, store.QuotaInterventionStatusPending, rows[0].Status)
	assert.Equal(t, store.TokenActionStopAndPause, rows[0].NoticedAction)
	assert.NotNil(t, rows[0].NoticeSentAt)
	require.Len(t, deps.notices, 1)

	// Re-running sweep does not bump revision or resend notice.
	revBefore := rows[0].Revision
	n2, err := coord.ReconcileExhaustedScopes(ctx)
	require.NoError(t, err)
	assert.Equal(t, 0, n2)
	rows2, err := cs.ListQuotaInterventionsByAgent(ctx, targetAg.ID, 10)
	require.NoError(t, err)
	require.Len(t, rows2, 1)
	assert.Equal(t, revBefore, rows2[0].Revision)
	assert.Len(t, deps.notices, 1)
}

type countingReconcileStore struct {
	store.Store
	listAgentsCalls atomic.Int32
	getAttrCalls    atomic.Int32
	upsertCalls     atomic.Int32
}

func (s *countingReconcileStore) ListAgents(ctx context.Context, filter store.AgentFilter, opts store.ListOptions) (*store.ListResult[store.Agent], error) {
	s.listAgentsCalls.Add(1)
	return s.Store.ListAgents(ctx, filter, opts)
}

func (s *countingReconcileStore) GetRunAttribution(ctx context.Context, runID string) (*store.RunAttribution, error) {
	s.getAttrCalls.Add(1)
	return s.Store.GetRunAttribution(ctx, runID)
}

func (s *countingReconcileStore) UpsertQuotaIntervention(ctx context.Context, req store.QuotaInterventionUpsertRequest) (*store.QuotaInterventionUpsertResult, error) {
	s.upsertCalls.Add(1)
	return s.Store.UpsertQuotaIntervention(ctx, req)
}

func TestInterventionCoordinator_ReconcileExhaustedScopesSinglePassScaling(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	base := entadapter.NewCompositeStore(client)
	t.Cleanup(func() { _ = base.Close() })
	cs := &countingReconcileStore{Store: base}

	proj := &store.Project{ID: uuid.NewString(), Name: "ScaleProj", Slug: "scale-proj"}
	require.NoError(t, cs.CreateProject(ctx, proj))

	def, err := cs.CreateLimitDefinition(ctx, &store.LimitDefinition{
		ID:           uuid.NewString(),
		Name:         store.LimitLLMUnitsPerUserWeek,
		ResourceType: "llm_units",
		Unit:         store.LimitUnitQuotaMillis,
	})
	require.NoError(t, err)

	t0 := time.Date(2026, 12, 29, 18, 0, 0, 0, time.UTC)

	// Seed 100 exhausted user scopes.
	const numExhaustedUsers = 100
	exhaustedUsers := make([]string, numExhaustedUsers)
	for i := 0; i < numExhaustedUsers; i++ {
		uid := "exhausted-user-" + uuid.NewString()
		exhaustedUsers[i] = uid
		_, err = cs.CreateUsageBudgetState(ctx, &store.UsageBudgetState{
			LimitDefinitionID: def.ID,
			ScopeKind:         store.UsageScopeKindUser,
			ScopeID:           uid,
			WindowStartUTC:    t0.Add(-24 * time.Hour),
			WindowEndUTC:      t0.Add(24 * time.Hour),
			State:             store.UsageBudgetStateExhausted,
			ConsumedAtEval:    50_000,
			CapAtEval:         50_000,
		})
		require.NoError(t, err)
	}

	// Seed 60 running agents: 10 belong to exhausted users, 50 belong to non-exhausted users.
	const (
		numMatchedAgents   = 10
		numUnmatchedAgents = 50
		totalAgents        = numMatchedAgents + numUnmatchedAgents
	)
	matchedAgentIDs := make([]string, 0, numMatchedAgents)
	unmatchedAgentIDs := make([]string, 0, numUnmatchedAgents)
	for i := 0; i < totalAgents; i++ {
		uid := "other-user-" + uuid.NewString()
		if i < numMatchedAgents {
			uid = exhaustedUsers[i]
		}
		agID := uuid.NewString()
		runID := "run-scale-" + agID[:8]
		ag := &store.Agent{
			ID:              agID,
			Slug:            "scale-ag-" + agID[:8],
			Name:            "scale-ag-" + agID[:8],
			ProjectID:       proj.ID,
			RuntimeBrokerID: "broker-1",
			Phase:           string(state.PhaseRunning),
			RunID:           runID,
		}
		require.NoError(t, cs.CreateAgent(ctx, ag))
		_, err = cs.SetAgentRunID(ctx, ag.ID, runID, nil)
		require.NoError(t, err)
		uCopy := uid
		_, err = cs.EnsureRunAttribution(ctx, &store.RunAttribution{
			RunID:         runID,
			AgentID:       ag.ID,
			ProjectID:     proj.ID,
			BillingUserID: &uCopy,
			Generation:    1,
			Harness:       "claude",
			HarnessConfig: "claude",
			CreatedAt:     t0,
		})
		require.NoError(t, err)
		if i < numMatchedAgents {
			matchedAgentIDs = append(matchedAgentIDs, ag.ID)
		} else {
			unmatchedAgentIDs = append(unmatchedAgentIDs, ag.ID)
		}
	}

	// Helper mirroring production single-pass ListRunningAgentsForReconcile over cs.
	singlePassList := func(ctx context.Context, _ bool) ([]RunningAgentSnapshot, error) {
		var snaps []RunningAgentSnapshot
		res, lErr := cs.ListAgents(ctx, store.AgentFilter{Phase: string(state.PhaseRunning)}, store.ListOptions{Limit: 200, SkipTotalCount: true})
		if lErr != nil {
			return nil, lErr
		}
		for _, a := range res.Items {
			var billingUser string
			var gen int
			if attr, aErr := cs.GetRunAttribution(ctx, a.RunID); aErr == nil && attr != nil {
				if attr.BillingUserID != nil {
					billingUser = *attr.BillingUserID
				}
				gen = attr.Generation
			}
			snaps = append(snaps, RunningAgentSnapshot{
				Agent:         a,
				Generation:    gen,
				BillingUserID: billingUser,
			})
		}
		return snaps, nil
	}

	// 1. When all 100 exhausted rows are non-actionable (pause_new / notify_only),
	// zero agent/attribution/upsert queries must execute.
	deps := &fakeInterventionDeps{
		st:    cs,
		hubID: "hub-a",
		now:   t0,
		resolveFn: func(_ context.Context, row *store.UsageBudgetState, _ time.Time) (*InterventionCrossing, error) {
			return &InterventionCrossing{
				CrossingID:     "reconcile:" + row.ID,
				LimitDefID:     row.LimitDefinitionID,
				LimitName:      store.LimitLLMUnitsPerUserWeek,
				Unit:           store.LimitUnitQuotaMillis,
				ScopeKind:      row.ScopeKind,
				ScopeID:        row.ScopeID,
				WindowStartUTC: row.WindowStartUTC,
				WindowEndUTC:   row.WindowEndUTC,
				Consumed:       50_000,
				Cap:            50_000,
				Action:         store.TokenActionPauseNew,
			}, nil
		},
		listRunningFn: singlePassList,
	}
	deps.enabled.Store(true)
	coord := NewInterventionCoordinator(deps)
	coord.SetGracePeriod(30 * time.Second)

	n0, err := coord.ReconcileExhaustedScopes(ctx)
	require.NoError(t, err)
	assert.Equal(t, 0, n0)
	assert.Equal(t, int32(0), cs.listAgentsCalls.Load(), "non-actionable exhausted rows must not list running agents")
	assert.Equal(t, int32(0), cs.getAttrCalls.Load(), "non-actionable exhausted rows must not query run attributions")
	assert.Equal(t, int32(0), cs.upsertCalls.Load(), "non-actionable exhausted rows must not upsert interventions")

	// 2. When all 100 exhausted user scopes are stop_and_pause:
	//    - ListAgents is called ONCE (not 100 times)
	//    - GetRunAttribution is called <= totalAgents (60, not 100 * 60 = 6000)
	//    - UpsertQuotaIntervention is called ONLY for the 10 matched pairs
	deps.resolveFn = func(_ context.Context, row *store.UsageBudgetState, _ time.Time) (*InterventionCrossing, error) {
		return &InterventionCrossing{
			CrossingID:     "reconcile:" + row.ID,
			LimitDefID:     row.LimitDefinitionID,
			LimitName:      store.LimitLLMUnitsPerUserWeek,
			Unit:           store.LimitUnitQuotaMillis,
			ScopeKind:      row.ScopeKind,
			ScopeID:        row.ScopeID,
			WindowStartUTC: row.WindowStartUTC,
			WindowEndUTC:   row.WindowEndUTC,
			Consumed:       50_000,
			Cap:            50_000,
			Action:         store.TokenActionStopAndPause,
		}, nil
	}

	n, err := coord.ReconcileExhaustedScopes(ctx)
	require.NoError(t, err)
	assert.Equal(t, numMatchedAgents, n)
	assert.Equal(t, int32(1), cs.listAgentsCalls.Load(), "running agents must be listed at most once per sweep")
	assert.LessOrEqual(t, cs.getAttrCalls.Load(), int32(totalAgents), "GetRunAttribution must be called at most once per running agent")
	assert.Equal(t, int32(numMatchedAgents), cs.upsertCalls.Load(), "UpsertQuotaIntervention must be called only for matched (scope, agent) pairs")
	assert.Len(t, deps.notices, numMatchedAgents)

	for _, id := range matchedAgentIDs {
		rows, lErr := cs.ListQuotaInterventionsByAgent(ctx, id, 10)
		require.NoError(t, lErr)
		require.Len(t, rows, 1, "matched agent %s must have 1 pending intervention", id)
		assert.Equal(t, store.QuotaInterventionStatusPending, rows[0].Status)
		assert.Equal(t, store.TokenActionStopAndPause, rows[0].NoticedAction)
	}
	for _, id := range unmatchedAgentIDs {
		rows, lErr := cs.ListQuotaInterventionsByAgent(ctx, id, 10)
		require.NoError(t, lErr)
		assert.Empty(t, rows, "out-of-scope agent %s must have no intervention", id)
	}
}
