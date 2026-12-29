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
	st        store.Store
	hubID     string
	enabled   atomic.Bool
	nowMu     sync.Mutex
	now       time.Time
	evalFn    func(ctx context.Context, agent *store.Agent, billingUserID string, now time.Time) (string, []store.QuotaInterventionRuleRef, error)
	canSuspFn func(ctx context.Context, agent *store.Agent) (bool, string)
	stopBlkFn func(agent *store.Agent) bool
	noticeMu  sync.Mutex
	notices   []string
	suspFn    func(ctx context.Context, agent *store.Agent) (InterventionExecOutcome, string, error)
	stopFn    func(ctx context.Context, agentID, runID string) (InterventionExecOutcome, string, error)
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
func (f *fakeInterventionDeps) SendAgentNotice(_ context.Context, _ *store.Agent, message string) error {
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
