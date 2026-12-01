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
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Scheduled message wake (ptone/scion#7734): a message event with wake set
// resumes a suspended target through the shared direct-message wake path,
// under the event's authorization revision, then delivers.

// schedWake is a scheduled wake fixture: a project with an online broker, a
// target agent in the given phase, a sender agent, and a dispatcher that
// records resumes and deliveries.
type schedWake struct {
	srv    *Server
	store  store.Store
	sender *store.Agent
	target *store.Agent
	disp   *wakeTrackingDispatcher
}

func newSchedWake(t *testing.T, phase state.Phase) *schedWake {
	t.Helper()
	srv, s, sender, target := createWakeDMFixtures(t, string(phase))
	disp := &wakeTrackingDispatcher{}
	srv.SetDispatcher(disp)
	return &schedWake{srv: srv, store: s, sender: sender, target: target, disp: disp}
}

// user creates a project member holding exactly permissions.
func (f *schedWake) user(t *testing.T, id string, permissions ...string) *store.User {
	t.Helper()
	return wakeLifecycleUser(t, f.store, id, f.target.ProjectID, permissions...)
}

// event returns a message event to the target with the given wake flag.
func (f *schedWake) event(wake bool) store.ScheduledEvent {
	payload, _ := json.Marshal(MessageEventPayload{AgentID: f.target.ID, Message: "scheduled poke", Wake: wake})
	return store.ScheduledEvent{
		ID:         api.NewUUID(),
		ProjectID:  f.target.ProjectID,
		EventType:  "message",
		Payload:    string(payload),
		ScheduleID: "sched-wake",
		FireAt:     time.Now(),
	}
}

func (f *schedWake) fire(evt store.ScheduledEvent) error {
	return fireScheduledActionForTest(context.Background(), f.srv, "message", evt)
}

// reportReadyOnStart marks the target running once the wake has written
// starting, as the resumed container's first status would.
func (f *schedWake) reportReadyOnStart(t *testing.T) {
	t.Helper()
	go func() {
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			a, err := f.store.GetAgent(context.Background(), f.target.ID)
			if err == nil && a.Phase == string(state.PhaseStarting) {
				_ = f.store.UpdateAgentStatus(context.Background(), f.target.ID, store.AgentStatusUpdate{
					Phase: string(state.PhaseRunning), Activity: "idle",
				})
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()
}

func (f *schedWake) phase(t *testing.T) string {
	t.Helper()
	a, err := f.store.GetAgent(context.Background(), f.target.ID)
	require.NoError(t, err)
	return a.Phase
}

// lifecyclePerms are the permissions of a user who may message and start
// the target.
var lifecyclePerms = []string{"agent.message", "agent.read", "agent.lifecycle"}

func TestScheduledMessageWake_ResumesAndDelivers(t *testing.T) {
	f := newSchedWake(t, state.PhaseSuspended)
	u := f.user(t, "sw-resume", lifecyclePerms...)
	f.reportReadyOnStart(t)

	require.NoError(t, f.fire(withSessionRevision(f.event(true), u.ID)))

	starts := f.disp.getStartCalls()
	require.Len(t, starts, 1, "exactly one resume")
	assert.True(t, starts[0].Continue, "the wake resumes the prior session")
	msgs := f.disp.getMessageCalls()
	require.Len(t, msgs, 1, "the message is delivered after the resume")
	assert.Equal(t, "scheduled poke", msgs[0].Message)
	assert.Equal(t, string(state.PhaseRunning), f.phase(t))
}

func TestScheduledMessageWake_WithoutWakeUnchanged(t *testing.T) {
	f := newSchedWake(t, state.PhaseSuspended)
	u := f.user(t, "sw-nowake", lifecyclePerms...)
	// Without wake a suspended target is rejected before broker dispatch with a
	// clear suspended message suggesting --wake.
	err := f.fire(withSessionRevision(f.event(false), u.ID))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "is suspended")
	assert.Contains(t, err.Error(), "--wake")
	assert.NotContains(t, err.Error(), "agent_not_found")
	assert.Empty(t, f.disp.getStartCalls(), "no resume without wake")
	assert.Empty(t, f.disp.getMessageCalls(), "no broker dispatch to suspended target without wake")
	assert.Equal(t, string(state.PhaseSuspended), f.phase(t))
}

func TestScheduledMessageWake_RunningTargetIsNotRestarted(t *testing.T) {
	f := newSchedWake(t, state.PhaseRunning)
	// No resume is needed, so message permission suffices.
	u := f.user(t, "sw-running", "agent.message", "agent.read")

	require.NoError(t, f.fire(withSessionRevision(f.event(true), u.ID)))
	assert.Empty(t, f.disp.getStartCalls())
	assert.Len(t, f.disp.getMessageCalls(), 1)
}

func TestScheduledMessageWake_RefusedWithoutLifecyclePermission(t *testing.T) {
	f := newSchedWake(t, state.PhaseSuspended)
	u := f.user(t, "sw-msgonly", "agent.message", "agent.read")

	err := f.fire(withSessionRevision(f.event(true), u.ID))
	require.Error(t, err)
	assert.Equal(t, errScheduledMessageRefused.Error(), err.Error())
	assert.Empty(t, f.disp.getStartCalls(), "a refused wake starts nothing")
	assert.Empty(t, f.disp.getMessageCalls(), "a refused wake delivers nothing")
	assert.Equal(t, string(state.PhaseSuspended), f.phase(t))
}

func TestScheduledMessageWake_AgentPrincipalNeedsLifecycleScope(t *testing.T) {
	t.Run("without the scope the wake is refused", func(t *testing.T) {
		f := newSchedWake(t, state.PhaseSuspended)
		// The fixture sender has no applied role, so without the test
		// server's dev-auth role override its scheduled identity carries no
		// lifecycle scope.
		f.srv.authzService.mintDevAuthOverride = false
		err := f.fire(withMockAgentRevision(f.event(true), f.sender.ID))
		require.Error(t, err)
		assert.Equal(t, errScheduledMessageRefused.Error(), err.Error())
		assert.Empty(t, f.disp.getStartCalls())
		assert.Empty(t, f.disp.getMessageCalls())
	})
	t.Run("with the full role the wake resumes and delivers", func(t *testing.T) {
		f := newSchedWake(t, state.PhaseSuspended)
		f.srv.authzService.mintDevAuthOverride = false
		sender, err := f.store.GetAgent(context.Background(), f.sender.ID)
		require.NoError(t, err)
		sender.AppliedConfig = &store.AgentAppliedConfig{AgentRole: string(AgentRoleFull)}
		require.NoError(t, f.store.UpdateAgent(context.Background(), sender))
		f.reportReadyOnStart(t)

		require.NoError(t, f.fire(withMockAgentRevision(f.event(true), f.sender.ID)))
		assert.Len(t, f.disp.getStartCalls(), 1)
		assert.Len(t, f.disp.getMessageCalls(), 1)
	})
	t.Run("a revision recorded without lifecycle is refused after the role widens", func(t *testing.T) {
		// Review R1 of ptone/scion#7769: the agent's current role grants
		// lifecycle, but the frozen revision ceiling does not. The revision
		// decides: the fire is refused and nothing starts.
		f := newSchedWake(t, state.PhaseSuspended)
		f.srv.authzService.mintDevAuthOverride = false
		sender, err := f.store.GetAgent(context.Background(), f.sender.ID)
		require.NoError(t, err)
		sender.AppliedConfig = &store.AgentAppliedConfig{AgentRole: string(AgentRoleFull)}
		require.NoError(t, f.store.UpdateAgent(context.Background(), sender))
		evt := withMockAgentRevision(f.event(true), f.sender.ID)
		evt.AuthorityCeiling.PermissionIDs = []string{"agent.read", "agent.message"}
		require.False(t, EffectCeilingAllows(evt.AuthorityCeiling, scheduledWakePermission, false))
		f.reportReadyOnStart(t)

		err = f.fire(evt)
		require.Error(t, err)
		assert.Equal(t, errScheduledMessageRefused.Error(), err.Error())
		assert.Empty(t, f.disp.getStartCalls(), "a refused revision never starts the agent")
		assert.Empty(t, f.disp.getMessageCalls(), "a refused revision delivers nothing")
		assert.Equal(t, string(state.PhaseSuspended), f.phase(t))

		auth := FireAuthority{PrincipalKind: store.DelegationPrincipalAgent, PrincipalID: f.sender.ID, Ceiling: evt.AuthorityCeiling}
		err = f.srv.authorizeScheduledWake(context.Background(), auth, wakeDMSenderIdentity(f.sender, ScopeAgentLifecycle), f.target)
		require.ErrorIs(t, err, errScheduledAuthorityDenied)
	})
	t.Run("authorizeScheduledWake refuses an agent identity without the scope", func(t *testing.T) {
		f := newSchedWake(t, state.PhaseSuspended)
		auth := FireAuthority{PrincipalKind: store.DelegationPrincipalAgent, PrincipalID: f.sender.ID,
			Ceiling: store.EffectCeiling{Kind: store.EffectCeilingBounded, Version: permissions.CeilingVersionV1,
				PermissionIDs: []string{"agent.lifecycle", "agent.message"}}}
		require.Error(t, f.srv.authorizeScheduledWake(context.Background(), auth, wakeDMSenderIdentity(f.sender), f.target))
		require.NoError(t, f.srv.authorizeScheduledWake(context.Background(), auth,
			wakeDMSenderIdentity(f.sender, ScopeAgentLifecycle), f.target))
	})
}

func TestScheduledMessageWake_RevisionCeilingMustAllowLifecycle(t *testing.T) {
	f := newSchedWake(t, state.PhaseSuspended)
	u := f.user(t, "sw-ceiling", lifecyclePerms...)
	identity := NewAuthenticatedUser(u.ID, u.Email, u.DisplayName, u.Role, "scheduler")
	bounded := func(ids ...string) store.EffectCeiling {
		return store.EffectCeiling{Kind: store.EffectCeilingBounded, Version: permissions.CeilingVersionV1, PermissionIDs: ids}
	}

	auth := FireAuthority{PrincipalKind: store.DelegationPrincipalUser, PrincipalID: u.ID,
		Ceiling: bounded("agent.message", "agent.read")}
	err := f.srv.authorizeScheduledWake(context.Background(), auth, identity, f.target)
	require.ErrorIs(t, err, errScheduledAuthorityDenied)
	assert.Contains(t, err.Error(), scheduledWakePermission)

	auth.Ceiling = bounded("agent.lifecycle", "agent.message", "agent.read")
	require.NoError(t, f.srv.authorizeScheduledWake(context.Background(), auth, identity, f.target))

	auth.Ceiling = store.EffectCeiling{Kind: store.EffectCeilingPrincipal}
	require.NoError(t, f.srv.authorizeScheduledWake(context.Background(), auth, identity, f.target))
}

func TestScheduledMessageWake_HeldTargetIsRefused(t *testing.T) {
	f := newSchedWake(t, state.PhaseSuspended)
	u := f.user(t, "sw-held", lifecyclePerms...)
	holdAgentFor(t, f.store, f.target.ID, f.target.ProjectID, f.target.Ancestry[0])

	err := f.fire(withSessionRevision(f.event(true), u.ID))
	require.Error(t, err)
	assert.Equal(t, errScheduledMessageRefused.Error(), err.Error())
	assert.Empty(t, f.disp.getStartCalls(), "a held target is never woken")
	assert.Empty(t, f.disp.getMessageCalls())
	assert.Equal(t, string(state.PhaseSuspended), f.phase(t))
}

func TestScheduledMessageWake_StoppedTargetFails(t *testing.T) {
	f := newSchedWake(t, state.PhaseStopped)
	u := f.user(t, "sw-stopped", lifecyclePerms...)

	err := f.fire(withSessionRevision(f.event(true), u.ID))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to wake agent "+f.target.Slug)
	assert.Contains(t, err.Error(), "stopped, not suspended")
	assert.Empty(t, f.disp.getStartCalls())
	assert.Empty(t, f.disp.getMessageCalls())
}

func TestScheduledMessageWake_Deferred(t *testing.T) {
	t.Run("delivers once the start in progress brings the target up", func(t *testing.T) {
		f := newSchedWake(t, state.PhaseSuspended)
		u := f.user(t, "sw-deferred-ok", lifecyclePerms...)
		_, err := f.store.ClaimAgentStart(context.Background(), f.target.ID, "other-hub", store.StartClaimUser, "", time.Minute)
		require.NoError(t, err)
		// The other start writes starting only after the readiness wait's
		// first poll (500ms) would have run: the wake must wait for the
		// start to begin rather than fail on the suspended row.
		go func() {
			time.Sleep(600 * time.Millisecond)
			_ = f.store.UpdateAgentStatus(context.Background(), f.target.ID, store.AgentStatusUpdate{
				Phase: string(state.PhaseStarting),
			})
			time.Sleep(300 * time.Millisecond)
			_ = f.store.UpdateAgentStatus(context.Background(), f.target.ID, store.AgentStatusUpdate{
				Phase: string(state.PhaseRunning), Activity: "idle",
			})
		}()

		require.NoError(t, f.fire(withSessionRevision(f.event(true), u.ID)))
		assert.Empty(t, f.disp.getStartCalls(), "the other start holds the claim; no second resume")
		assert.Len(t, f.disp.getMessageCalls(), 1, "delivered after the other start")
	})
	t.Run("fails visibly when the target does not become ready", func(t *testing.T) {
		prev := wakeReadyTimeout
		wakeReadyTimeout = 300 * time.Millisecond
		t.Cleanup(func() { wakeReadyTimeout = prev })

		f := newSchedWake(t, state.PhaseSuspended)
		u := f.user(t, "sw-deferred-fail", lifecyclePerms...)
		_, err := f.store.ClaimAgentStart(context.Background(), f.target.ID, "other-hub", store.StartClaimUser, "", time.Minute)
		require.NoError(t, err)

		err = f.fire(withSessionRevision(f.event(true), u.ID))
		require.ErrorIs(t, err, errScheduledWakeNotReady)
		assert.Empty(t, f.disp.getStartCalls())
		assert.Empty(t, f.disp.getMessageCalls(), "nothing is delivered")
	})
}

func TestScheduledPayloadWakes(t *testing.T) {
	assert.True(t, scheduledPayloadWakes(`{"agentName":"a","message":"m","wake":true}`))
	assert.False(t, scheduledPayloadWakes(`{"agentName":"a","message":"m"}`))
	assert.False(t, scheduledPayloadWakes(""))
	assert.False(t, scheduledPayloadWakes("not json"))
}

// TestScheduledMessageWake_RecurringFireAdvancesNextRunFirst: a recurring
// wake fire can outlast the evaluator tick, so next_run_at is advanced
// before its handler runs (a later tick does not select the schedule again
// meanwhile), and its outcome is recorded even when the tick's context has
// ended. A fire without wake keeps the old order.
func TestScheduledMessageWake_RecurringFireAdvancesNextRunFirst(t *testing.T) {
	srv, s, projectID := setupScheduleTest(t)
	require.NotNil(t, srv.scheduler)

	for _, wake := range []bool{true, false} {
		name := "poke-nowake"
		if wake {
			name = "poke-wake"
		}
		rec := doRequest(t, srv, "POST", "/api/v1/projects/"+projectID+"/schedules", CreateScheduleRequest{
			Name: name, CronExpr: "*/5 * * * *", EventType: "message",
			AgentName: "some-agent", Message: "recheck", Wake: wake,
		})
		require.Equal(t, 201, rec.Code, rec.Body.String())
		var created store.Schedule
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&created))

		// Make the schedule due now.
		row, err := s.GetSchedule(context.Background(), created.ID)
		require.NoError(t, err)
		due := time.Now().UTC().Add(-time.Minute)
		row.NextRunAt = &due
		require.NoError(t, s.UpdateSchedule(context.Background(), row, store.ScheduleFieldMask{NextRunAt: true},
			row.AuthorizationRevision, row.AuthorizationRevision != 0, nil))
		row, err = s.GetSchedule(context.Background(), created.ID)
		require.NoError(t, err)

		tickCtx, endTick := context.WithCancel(context.Background())
		var advancedDuringFire bool
		srv.RegisterAction(newTestFireAction("message", func(ctx context.Context, _ hubfire.FireRequest) error {
			cur, err := s.GetSchedule(context.Background(), created.ID)
			require.NoError(t, err)
			advancedDuringFire = cur.NextRunAt != nil && cur.NextRunAt.After(time.Now())
			endTick() // the fire outlasted the tick
			return assert.AnError
		}))

		now := time.Now().UTC()
		srv.executeSchedule(tickCtx, *row, now)
		srv.scheduledDetachedFires.wg.Wait() // a wake fire runs off the evaluator
		endTick()

		assert.Equal(t, wake, advancedDuringFire, "wake=%v: next run advanced before the handler", wake)
		got, err := s.GetSchedule(context.Background(), created.ID)
		require.NoError(t, err)
		if wake {
			assert.Equal(t, 1, got.RunCount, "the wake fire's run is recorded after the tick ended")
			assert.Equal(t, assert.AnError.Error(), got.LastRunError)
			events, err := s.ListScheduledEvents(context.Background(),
				store.ScheduledEventFilter{ProjectID: projectID, ScheduleID: created.ID}, store.ListOptions{})
			require.NoError(t, err)
			require.Len(t, events.Items, 1)
			assert.Equal(t, store.ScheduledEventFailed, events.Items[0].Status)
		}
	}
}

// TestScheduledMessageWake_TargetAlreadyStarting: a target another start
// has already moved to starting (review 2, finding 1 of ptone/scion#7769)
// is not resumed again: the fire waits for it to become ready and delivers,
// or fails visibly when it does not.
func TestScheduledMessageWake_TargetAlreadyStarting(t *testing.T) {
	t.Run("delivers once ready, with no second start", func(t *testing.T) {
		f := newSchedWake(t, state.PhaseStarting)
		u := f.user(t, "sw-starting-ok", lifecyclePerms...)
		_, err := f.store.ClaimAgentStart(context.Background(), f.target.ID, "other-hub", store.StartClaimUser, "", time.Minute)
		require.NoError(t, err)
		go func() {
			time.Sleep(200 * time.Millisecond)
			_ = f.store.UpdateAgentStatus(context.Background(), f.target.ID, store.AgentStatusUpdate{
				Phase: string(state.PhaseRunning), Activity: "idle",
			})
		}()

		require.NoError(t, f.fire(withSessionRevision(f.event(true), u.ID)))
		assert.Empty(t, f.disp.getStartCalls(), "the start in progress is not repeated")
		assert.Len(t, f.disp.getMessageCalls(), 1, "delivered once the target is ready")
	})
	t.Run("fails visibly when it never becomes ready", func(t *testing.T) {
		prev := wakeReadyTimeout
		wakeReadyTimeout = 300 * time.Millisecond
		t.Cleanup(func() { wakeReadyTimeout = prev })

		f := newSchedWake(t, state.PhaseStarting)
		u := f.user(t, "sw-starting-fail", lifecyclePerms...)

		err := f.fire(withSessionRevision(f.event(true), u.ID))
		require.ErrorIs(t, err, errScheduledWakeNotReady)
		assert.Empty(t, f.disp.getStartCalls())
		assert.Empty(t, f.disp.getMessageCalls())
	})
}

// TestScheduledMessageWake_OverlappingRecurringRunsKeepNextRun: a wake fire
// that finishes after a newer recurrence of the same schedule ran (review
// 2, finding 2 of ptone/scion#7769; SQLite has no evaluator lock) must not
// rewind the newer recurrence's next-run reservation or its last-run
// outcome, and no off-cadence fire becomes due.
func TestScheduledMessageWake_OverlappingRecurringRunsKeepNextRun(t *testing.T) {
	srv, s, projectID := setupScheduleTest(t)
	ctx := context.Background()
	rec := doRequest(t, srv, "POST", "/api/v1/projects/"+projectID+"/schedules", CreateScheduleRequest{
		Name: "overlap-wake", CronExpr: "* * * * *", EventType: "message",
		AgentName: "worker", Message: "poke", Wake: true,
	})
	require.Equal(t, 201, rec.Code, rec.Body.String())
	var created store.Schedule
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&created))
	rowPtr, err := s.GetSchedule(ctx, created.ID)
	require.NoError(t, err)
	row := *rowPtr

	now := time.Now().UTC().Truncate(time.Minute)
	later := now.Add(time.Minute)
	var calls atomic.Int32
	srv.RegisterAction(newTestFireAction("message", func(context.Context, hubfire.FireRequest) error {
		if calls.Add(1) == 1 {
			// The older run is still waking when the next minute's
			// evaluator selects the schedule and runs it to completion.
			// This handler runs on the wake fire's goroutine: assert, not
			// require (t.FailNow must run on the test goroutine).
			due, err := s.ListDueSchedules(ctx, later)
			if assert.NoError(t, err) && assert.Len(t, due, 1, "the next recurrence is due") {
				srv.executeSchedule(ctx, due[0], later)
			}
			return assert.AnError // the older run then fails
		}
		return nil
	}))

	srv.executeSchedule(ctx, row, now)
	srv.scheduledDetachedFires.wg.Wait() // both fires run off the evaluator
	require.Equal(t, int32(2), calls.Load())

	got, err := s.GetSchedule(ctx, row.ID)
	require.NoError(t, err)
	require.NotNil(t, got.NextRunAt)
	assert.True(t, got.NextRunAt.After(later),
		"the older completion must not rewind next_run_at: got %s, newer run at %s", got.NextRunAt, later)
	require.NotNil(t, got.LastRunAt)
	assert.True(t, got.LastRunAt.Equal(later), "the newer run's outcome is kept: last run %s", got.LastRunAt)
	assert.Equal(t, store.ScheduleRunSuccess, got.LastRunStatus)
	assert.Empty(t, got.LastRunError)
	assert.Equal(t, 2, got.RunCount, "both runs are counted")
	assert.Equal(t, 1, got.ErrorCount, "the older run's failure is counted")

	due, err := s.ListDueSchedules(ctx, later.Add(30*time.Second))
	require.NoError(t, err)
	for _, d := range due {
		assert.NotEqual(t, row.ID, d.ID, "no off-cadence fire becomes due")
	}
}

// TestScheduledMessageWake_RecurringWakeFireDoesNotBlockEvaluator: a slow
// recurring wake fire runs off the schedule evaluator (review 3 of
// ptone/scion#7769), so another schedule due in the same tick fires at once
// and the evaluator returns while the wake is still running. The wake's
// outcome is recorded when it ends.
func TestScheduledMessageWake_RecurringWakeFireDoesNotBlockEvaluator(t *testing.T) {
	srv, s, projectID := setupScheduleTest(t)
	ctx := context.Background()
	create := func(name string, wake bool, due time.Time) store.Schedule {
		rec := doRequest(t, srv, "POST", "/api/v1/projects/"+projectID+"/schedules", CreateScheduleRequest{
			Name: name, CronExpr: "*/5 * * * *", EventType: "message",
			AgentName: "worker", Message: "poke", Wake: wake,
		})
		require.Equal(t, 201, rec.Code, rec.Body.String())
		var created store.Schedule
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&created))
		row, err := s.GetSchedule(ctx, created.ID)
		require.NoError(t, err)
		row.NextRunAt = &due
		require.NoError(t, s.UpdateSchedule(ctx, row, store.ScheduleFieldMask{NextRunAt: true},
			row.AuthorizationRevision, row.AuthorizationRevision != 0, nil))
		return *row
	}
	// The wake schedule is due first, so the evaluator reaches it first.
	slow := create("slow-wake", true, time.Now().UTC().Add(-2*time.Minute))
	other := create("other", false, time.Now().UTC().Add(-time.Minute))

	release := make(chan struct{})
	otherFired := make(chan struct{})
	srv.RegisterAction(newTestFireAction("message", func(_ context.Context, req hubfire.FireRequest) error {
		if req.Authority.DefinitionKind == hubfire.DefinitionKindSchedule && req.Authority.DefinitionID == slow.ID {
			<-release // a wake that takes a long time
			return nil
		}
		close(otherFired)
		return nil
	}))

	evaluated := make(chan struct{})
	go func() {
		srv.evaluateSchedulesHandler()(ctx)
		close(evaluated)
	}()
	select {
	case <-evaluated:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("the evaluator waited for the slow wake fire")
	}
	select {
	case <-otherFired:
	default:
		t.Fatal("the other due schedule did not fire in the same tick")
	}
	got, err := s.GetSchedule(ctx, other.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, got.RunCount, "the other schedule's run is recorded")
	got, err = s.GetSchedule(ctx, slow.ID)
	require.NoError(t, err)
	assert.Equal(t, 0, got.RunCount, "the wake fire is still running")
	require.NotNil(t, got.NextRunAt)
	assert.True(t, got.NextRunAt.After(time.Now()), "its next run is already reserved")

	close(release)
	srv.scheduledDetachedFires.wg.Wait()
	got, err = s.GetSchedule(ctx, slow.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, got.RunCount, "the wake fire's run is recorded when it ends")
	assert.Equal(t, store.ScheduleRunSuccess, got.LastRunStatus)
}

// TestScheduledMessageWake_RecurringWakeFireRefusedWhileShuttingDown: once
// the hub is shutting down a recurring wake fire is not started; its event
// and the schedule record the failure, and shutdown joins fires already
// running.
func TestScheduledMessageWake_RecurringWakeFireRefusedWhileShuttingDown(t *testing.T) {
	srv, s, projectID := setupScheduleTest(t)
	ctx := context.Background()
	rec := doRequest(t, srv, "POST", "/api/v1/projects/"+projectID+"/schedules", CreateScheduleRequest{
		Name: "late-wake", CronExpr: "*/5 * * * *", EventType: "message",
		AgentName: "worker", Message: "poke", Wake: true,
	})
	require.Equal(t, 201, rec.Code, rec.Body.String())
	var created store.Schedule
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&created))
	row, err := s.GetSchedule(ctx, created.ID)
	require.NoError(t, err)

	var calls atomic.Int32
	srv.RegisterAction(newTestFireAction("message", func(context.Context, hubfire.FireRequest) error {
		calls.Add(1)
		return nil
	}))
	srv.scheduledDetachedFires.closeAdmission()

	srv.executeSchedule(ctx, *row, time.Now().UTC())
	assert.Zero(t, calls.Load(), "no wake fire starts once shutdown began")
	got, err := s.GetSchedule(ctx, row.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, got.RunCount)
	assert.Equal(t, store.ScheduleRunError, got.LastRunStatus)
	assert.Contains(t, got.LastRunError, "shutting down")
	events, err := s.ListScheduledEvents(ctx, store.ScheduledEventFilter{ProjectID: projectID, ScheduleID: row.ID}, store.ListOptions{})
	require.NoError(t, err)
	require.Len(t, events.Items, 1)
	assert.Equal(t, store.ScheduledEventFailed, events.Items[0].Status)
	assert.Zero(t, srv.scheduledDetachedFires.stop(ctx, time.Second), "nothing left to join")
}

// createDueWakeTestSchedule creates a message schedule through the API and
// makes it due at due.
func createDueWakeTestSchedule(t *testing.T, srv *Server, s store.Store, projectID, name string, wake bool, due time.Time) store.Schedule {
	t.Helper()
	ctx := context.Background()
	rec := doRequest(t, srv, "POST", "/api/v1/projects/"+projectID+"/schedules", CreateScheduleRequest{
		Name: name, CronExpr: "*/5 * * * *", EventType: "message",
		AgentName: "worker", Message: "poke", Wake: wake,
	})
	require.Equal(t, 201, rec.Code, rec.Body.String())
	var created store.Schedule
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&created))
	row, err := s.GetSchedule(ctx, created.ID)
	require.NoError(t, err)
	row.NextRunAt = &due
	require.NoError(t, s.UpdateSchedule(ctx, row, store.ScheduleFieldMask{NextRunAt: true},
		row.AuthorizationRevision, row.AuthorizationRevision != 0, nil))
	row, err = s.GetSchedule(ctx, created.ID)
	require.NoError(t, err)
	return *row
}

// TestScheduledMessageWake_RecurringWakeFirePanicIsContained: a panic in a
// recurring wake fire, which runs on its own goroutine outside the
// scheduler's recovery, is contained (review 4 of ptone/scion#7769): the hub
// keeps running, the event and the schedule record the failure, and other
// schedules still execute.
func TestScheduledMessageWake_RecurringWakeFirePanicIsContained(t *testing.T) {
	srv, s, projectID := setupScheduleTest(t)
	ctx := context.Background()
	past := time.Now().UTC().Add(-time.Minute)
	panicky := createDueWakeTestSchedule(t, srv, s, projectID, "panicky-wake", true, past)
	other := createDueWakeTestSchedule(t, srv, s, projectID, "after-panic", false, past)

	var otherRan atomic.Int32
	srv.RegisterAction(newTestFireAction("message", func(_ context.Context, req hubfire.FireRequest) error {
		if req.Authority.DefinitionKind == hubfire.DefinitionKindSchedule && req.Authority.DefinitionID == panicky.ID {
			panic("wake handler exploded")
		}
		otherRan.Add(1)
		return nil
	}))

	srv.executeSchedule(ctx, panicky, time.Now().UTC())
	srv.scheduledDetachedFires.wg.Wait()

	got, err := s.GetSchedule(ctx, panicky.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, got.RunCount)
	assert.Equal(t, store.ScheduleRunError, got.LastRunStatus)
	assert.Equal(t, "handler panicked", got.LastRunError)
	assert.NotContains(t, got.LastRunError, "wake handler exploded")
	events, err := s.ListScheduledEvents(ctx, store.ScheduledEventFilter{ProjectID: projectID, ScheduleID: panicky.ID}, store.ListOptions{})
	require.NoError(t, err)
	require.Len(t, events.Items, 1)
	assert.Equal(t, store.ScheduledEventFailed, events.Items[0].Status)
	assert.Contains(t, events.Items[0].Error, "handler panicked")

	// The hub is still up: another schedule executes.
	srv.executeSchedule(ctx, other, time.Now().UTC())
	assert.Equal(t, int32(1), otherRan.Load())
	got, err = s.GetSchedule(ctx, other.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, got.RunCount)
	assert.Equal(t, store.ScheduleRunSuccess, got.LastRunStatus)
}

// TestScheduledMessageWake_RecurringWakeFireEventNotReplayable: while a
// recurring wake fire runs, its materialized event is already fired, so
// a hub restart or another replica starting meanwhile does not replay it
// from the pending events (loadPersistedTimers): no late duplicate wake
// and delivery (review 4 of ptone/scion#7769). The outcome then sets the
// final status.
func TestScheduledMessageWake_RecurringWakeFireEventNotReplayable(t *testing.T) {
	srv, s, projectID := setupScheduleTest(t)
	ctx := context.Background()
	sched := createDueWakeTestSchedule(t, srv, s, projectID, "slow-claimed-wake", true, time.Now().UTC().Add(-time.Minute))

	running := make(chan string, 1)
	release := make(chan struct{})
	srv.RegisterAction(newTestFireAction("message", func(_ context.Context, req hubfire.FireRequest) error {
		running <- req.Authority.FireID
		<-release
		return nil
	}))

	srv.executeSchedule(ctx, sched, time.Now().UTC())
	var eventID string
	select {
	case eventID = <-running:
	case <-time.After(5 * time.Second):
		t.Fatal("the wake fire did not start")
	}

	// What a restarting hub or a starting replica would replay.
	pending, err := s.ListPendingScheduledEvents(ctx)
	require.NoError(t, err)
	for _, p := range pending {
		assert.NotEqual(t, eventID, p.ID, "a running wake fire's event is not pending")
	}
	evt, err := s.GetScheduledEvent(ctx, eventID)
	require.NoError(t, err)
	assert.Equal(t, store.ScheduledEventFiring, evt.Status, "created firing, before the fire runs")
	if claimer, ok := s.(store.ScheduledEventClaimer); ok {
		claimed, err := claimer.ClaimScheduledEvent(ctx, eventID, store.ScheduledEventExpired)
		require.NoError(t, err)
		assert.False(t, claimed, "a replay cannot claim it again")
	}

	close(release)
	srv.scheduledDetachedFires.wg.Wait()
	evt, err = s.GetScheduledEvent(ctx, eventID)
	require.NoError(t, err)
	assert.Equal(t, store.ScheduledEventFired, evt.Status)
	assert.Empty(t, evt.Error)
}

// replayOnCreateStore, once armed, acts as a replica starting up right
// after a scheduled event is created: it lists the pending events, as
// loadPersistedTimers does, and tries to claim the new one, as a replayed
// fireEvent would.
type replayOnCreateStore struct {
	store.Store
	fault       *storeFaultSwitch
	wasPending  atomic.Bool
	replayClaim atomic.Bool
}

func (r *replayOnCreateStore) CreateScheduledEvent(ctx context.Context, evt *store.ScheduledEvent) error {
	if err := r.Store.CreateScheduledEvent(ctx, evt); err != nil || !r.fault.Active() {
		return err
	}
	pending, err := r.ListPendingScheduledEvents(ctx)
	if err == nil {
		for _, p := range pending {
			if p.ID == evt.ID {
				r.wasPending.Store(true)
			}
		}
	}
	if claimer, ok := r.Store.(store.ScheduledEventClaimer); ok {
		if claimed, err := claimer.ClaimScheduledEvent(ctx, evt.ID, store.ScheduledEventExpired); err == nil && claimed {
			r.replayClaim.Store(true)
		}
	}
	return nil
}

// TestScheduledMessageWake_RecurringWakeEventNeverPending: a recurring wake
// fire's event is created already fired (fix verification 4 of
// ptone/scion#7769). A replica starting right after it is created does not
// see it pending and cannot claim it, so there is no lost claim to clobber
// a replay's outcome and no duplicate delivery; the fire runs once and
// records its success.
func TestScheduledMessageWake_RecurringWakeEventNeverPending(t *testing.T) {
	srv, s, projectID, replay, fault := setupScheduleTestWithStore(t, func(inner store.Store, fault *storeFaultSwitch) *replayOnCreateStore {
		return &replayOnCreateStore{Store: inner, fault: fault}
	})
	ctx := context.Background()
	sched := createDueWakeTestSchedule(t, srv, s, projectID, "never-pending", true, time.Now().UTC().Add(-time.Minute))
	var calls atomic.Int32
	srv.RegisterAction(newTestFireAction("message", func(context.Context, hubfire.FireRequest) error {
		calls.Add(1)
		return nil
	}))
	fault.Arm()

	srv.executeSchedule(ctx, sched, time.Now().UTC())
	srv.scheduledDetachedFires.wg.Wait()

	assert.False(t, replay.wasPending.Load(), "the wake fire's event is never pending")
	assert.False(t, replay.replayClaim.Load(), "a starting replica cannot claim it")
	assert.Equal(t, int32(1), calls.Load(), "the fire runs once")
	events, err := s.ListScheduledEvents(ctx, store.ScheduledEventFilter{ProjectID: projectID, ScheduleID: sched.ID}, store.ListOptions{})
	require.NoError(t, err)
	require.Len(t, events.Items, 1)
	assert.Equal(t, store.ScheduledEventFired, events.Items[0].Status)
	assert.Empty(t, events.Items[0].Error)
	got, err := s.GetSchedule(ctx, sched.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ScheduleRunSuccess, got.LastRunStatus)
	assert.Equal(t, 1, got.RunCount)
}

// TestScheduledMessageWake_ShutdownAbortsRunningWakeFire: a recurring wake
// fire still running when the hub's shutdown grace ends is aborted and
// recorded as not delivered (review 5 of ptone/scion#7769), whether it stops
// on the abort or keeps running (as a detached broker launch would); its
// event never stays fired with nothing delivered, and a late finish does not
// overwrite the recorded outcome.
func TestScheduledMessageWake_ShutdownAbortsRunningWakeFire(t *testing.T) {
	prevStop, prevAbort := scheduledDetachedFireStopGrace, scheduledDetachedFireAbortGrace
	scheduledDetachedFireStopGrace, scheduledDetachedFireAbortGrace = 100*time.Millisecond, time.Second
	t.Cleanup(func() { scheduledDetachedFireStopGrace, scheduledDetachedFireAbortGrace = prevStop, prevAbort })

	assertShutdownOutcome := func(t *testing.T, s store.Store, projectID, scheduleID string) {
		t.Helper()
		events, err := s.ListScheduledEvents(context.Background(), store.ScheduledEventFilter{ProjectID: projectID, ScheduleID: scheduleID}, store.ListOptions{})
		require.NoError(t, err)
		require.Len(t, events.Items, 1)
		assert.Equal(t, store.ScheduledEventFailed, events.Items[0].Status)
		assert.Equal(t, errScheduledWakeShutdown.Error(), events.Items[0].Error)
		got, err := s.GetSchedule(context.Background(), scheduleID)
		require.NoError(t, err)
		assert.Equal(t, 1, got.RunCount)
		assert.Equal(t, store.ScheduleRunError, got.LastRunStatus)
		assert.Equal(t, errScheduledWakeShutdown.Error(), got.LastRunError)
	}

	t.Run("a fire that stops on the abort records the shutdown", func(t *testing.T) {
		srv, s, projectID := setupScheduleTest(t)
		ctx := context.Background()
		sched := createDueWakeTestSchedule(t, srv, s, projectID, "abort-respects", true, time.Now().UTC().Add(-time.Minute))
		started := make(chan struct{})
		srv.RegisterAction(newTestFireAction("message", func(hctx context.Context, _ hubfire.FireRequest) error {
			close(started)
			<-hctx.Done() // a wake step that honours its context
			return hctx.Err()
		}))
		srv.executeSchedule(ctx, sched, time.Now().UTC())
		<-started

		srv.stopScheduledDetachedFires(ctx)
		assert.Zero(t, srv.scheduledDetachedFires.runningCount(), "the aborted fire ended within the grace")
		assertShutdownOutcome(t, s, projectID, sched.ID)
	})

	t.Run("a fire that keeps running is recorded by the shutdown", func(t *testing.T) {
		srv, s, projectID := setupScheduleTest(t)
		ctx := context.Background()
		sched := createDueWakeTestSchedule(t, srv, s, projectID, "abort-ignores", true, time.Now().UTC().Add(-time.Minute))
		started := make(chan struct{})
		release := make(chan struct{})
		srv.RegisterAction(newTestFireAction("message", func(context.Context, hubfire.FireRequest) error {
			close(started)
			<-release // ignores its context, like a detached broker launch
			return nil
		}))
		srv.executeSchedule(ctx, sched, time.Now().UTC())
		<-started

		srv.stopScheduledDetachedFires(ctx)
		assertShutdownOutcome(t, s, projectID, sched.ID)

		close(release)
		srv.scheduledDetachedFires.wg.Wait()
		assertShutdownOutcome(t, s, projectID, sched.ID) // the late finish does not overwrite it
	})
}

// fireOneShotWake schedules evt through a real Scheduler (scheduleTimer and
// fireEvent) whose message handler is f's, and returns the scheduler and a
// channel closed when the handler has returned.
func fireOneShotWake(t *testing.T, f *schedWake, evt store.ScheduledEvent) (*Scheduler, <-chan struct{}, <-chan struct{}) {
	t.Helper()
	evt.ScheduleID = ""
	evt.FireAt = time.Now().Add(50 * time.Millisecond)
	evt.Status = store.ScheduledEventPending
	require.NoError(t, f.store.CreateScheduledEvent(context.Background(), &evt))
	sch := NewScheduler(f.srv.store, slog.Default())
	entered := make(chan struct{})
	finished := make(chan struct{})
	sch.RegisterAction(newTestFireAction("message", func(ctx context.Context, _ hubfire.FireRequest) error {
		close(entered)
		defer close(finished)
		return fireScheduledActionForTest(ctx, f.srv, "message", evt)
	}))
	sch.scheduleTimer(context.Background(), evt)
	return sch, entered, finished
}

// waitEventStatus polls until the event leaves fired or the timeout ends,
// and returns it (fireEvent records after the handler returns).
func waitEventStatus(t *testing.T, s store.Store, id string, want string) *store.ScheduledEvent {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		got, err := s.GetScheduledEvent(context.Background(), id)
		require.NoError(t, err)
		if got.Status == want || time.Now().After(deadline) {
			return got
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestScheduledMessageWake_OneShotWakeShutdownOutcome: one-shot wake fires
// get the shutdown protection recurring ones have (review 6 of
// ptone/scion#7769): an undelivered wake whose scheduler halted records its
// failure; one the hub's teardown aborts records the shutdown; one stuck in
// a detached broker launch has the shutdown recorded for it; and once
// shutdown has begun a wake does not start.
func TestScheduledMessageWake_OneShotWakeShutdownOutcome(t *testing.T) {
	t.Run("halted scheduler still records an undelivered wake", func(t *testing.T) {
		// The reviewer's repro: the halt cancels the timer context while
		// the wake waits for readiness.
		prev := wakeReadyTimeout
		wakeReadyTimeout = 800 * time.Millisecond
		t.Cleanup(func() { wakeReadyTimeout = prev })
		f := newSchedWake(t, state.PhaseStarting)
		u := f.user(t, "sw-oneshot-halt", lifecyclePerms...)
		evt := withSessionRevision(f.event(true), u.ID)
		sch, entered, finished := fireOneShotWake(t, f, evt)
		<-entered
		time.Sleep(100 * time.Millisecond)
		sch.halt()
		<-finished

		got := waitEventStatus(t, f.store, evt.ID, store.ScheduledEventFailed)
		assert.Equal(t, store.ScheduledEventFailed, got.Status, "a wake that never delivered records failure")
		assert.Equal(t, errScheduledWakeNotReady.Error(), got.Error)
		assert.Empty(t, f.disp.getMessageCalls())
	})

	t.Run("teardown aborts a waiting wake and records the shutdown", func(t *testing.T) {
		prevStop, prevAbort := scheduledDetachedFireStopGrace, scheduledDetachedFireAbortGrace
		scheduledDetachedFireStopGrace, scheduledDetachedFireAbortGrace = 100*time.Millisecond, 2*time.Second
		t.Cleanup(func() { scheduledDetachedFireStopGrace, scheduledDetachedFireAbortGrace = prevStop, prevAbort })
		f := newSchedWake(t, state.PhaseStarting) // never becomes ready
		u := f.user(t, "sw-oneshot-abort", lifecyclePerms...)
		evt := withSessionRevision(f.event(true), u.ID)
		sch, entered, finished := fireOneShotWake(t, f, evt)
		<-entered
		time.Sleep(100 * time.Millisecond)
		sch.halt()
		f.srv.stopScheduledDetachedFires(context.Background())
		<-finished

		got := waitEventStatus(t, f.store, evt.ID, store.ScheduledEventFailed)
		assert.Equal(t, store.ScheduledEventFailed, got.Status)
		assert.Equal(t, errScheduledWakeShutdown.Error(), got.Error)
		assert.Empty(t, f.disp.getMessageCalls())
	})

	t.Run("teardown records a wake stuck in a detached launch", func(t *testing.T) {
		prevStop, prevAbort := scheduledDetachedFireStopGrace, scheduledDetachedFireAbortGrace
		scheduledDetachedFireStopGrace, scheduledDetachedFireAbortGrace = 100*time.Millisecond, 200*time.Millisecond
		prevReady := wakeReadyTimeout
		wakeReadyTimeout = 300 * time.Millisecond // the woken run never reports ready
		t.Cleanup(func() {
			scheduledDetachedFireStopGrace, scheduledDetachedFireAbortGrace = prevStop, prevAbort
			wakeReadyTimeout = prevReady
		})
		f := newSchedWake(t, state.PhaseSuspended)
		release := make(chan struct{})
		launching := make(chan struct{})
		f.srv.SetDispatcher(&blockingStartDispatcher{wakeTrackingDispatcher: f.disp, started: launching, release: release})
		u := f.user(t, "sw-oneshot-stuck", lifecyclePerms...)
		evt := withSessionRevision(f.event(true), u.ID)
		sch, entered, finished := fireOneShotWake(t, f, evt)
		<-entered
		<-launching
		sch.halt()
		f.srv.stopScheduledDetachedFires(context.Background())

		got, err := f.store.GetScheduledEvent(context.Background(), evt.ID)
		require.NoError(t, err)
		assert.Equal(t, store.ScheduledEventFailed, got.Status, "recorded by the teardown while the launch is stuck")
		assert.Equal(t, errScheduledWakeShutdown.Error(), got.Error)

		close(release)
		<-finished
		got = waitEventStatus(t, f.store, evt.ID, store.ScheduledEventFailed)
		assert.Equal(t, store.ScheduledEventFailed, got.Status)
		assert.Empty(t, f.disp.getMessageCalls(), "nothing is delivered after the shutdown")
	})

	t.Run("a wake does not start once shutdown has begun", func(t *testing.T) {
		f := newSchedWake(t, state.PhaseSuspended)
		u := f.user(t, "sw-oneshot-closed", lifecyclePerms...)
		f.srv.scheduledDetachedFires.closeAdmission()

		err := f.fire(withSessionRevision(f.event(true), u.ID))
		require.ErrorIs(t, err, errScheduledWakeShuttingDown)
		assert.Empty(t, f.disp.getStartCalls())
		assert.Empty(t, f.disp.getMessageCalls())
	})
}

// blockingStartDispatcher blocks the resume dispatch until release closes,
// ignoring its context, as a broker launch the shared wake path keeps
// detached would.
type blockingStartDispatcher struct {
	*wakeTrackingDispatcher
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (d *blockingStartDispatcher) DispatchAgentStart(ctx context.Context, agent *store.Agent, prompt string, cont bool) error {
	d.once.Do(func() { close(d.started) })
	<-d.release
	return d.wakeTrackingDispatcher.DispatchAgentStart(ctx, agent, prompt, cont)
}

// refreshFailStore, once armed, fails GetAgent from the second read that
// finds the agent running: the readiness wait's read passes, the re-read
// for the dispatch fails.
type refreshFailStore struct {
	store.Store
	fault        *storeFaultSwitch
	runningReads atomic.Int32
}

var errRefreshFault = errors.New("injected agent re-read fault")

func (r *refreshFailStore) GetAgent(ctx context.Context, id string) (*store.Agent, error) {
	a, err := r.Store.GetAgent(ctx, id)
	if err != nil || !r.fault.Active() || a.Phase != string(state.PhaseRunning) {
		return a, err
	}
	if r.runningReads.Add(1) >= 2 {
		return nil, errRefreshFault
	}
	return a, nil
}

// TestScheduledMessageWake_RefreshFailureAfterStartFailsFire: when the
// target became ready through a start already in progress but cannot be
// re-read, the fire fails visibly instead of dispatching on the row read
// before that start (upstream review of GoogleCloudPlatform/scion#4783).
func TestScheduledMessageWake_RefreshFailureAfterStartFailsFire(t *testing.T) {
	f := newSchedWake(t, state.PhaseStarting)
	u := f.user(t, "sw-refresh-fail", lifecyclePerms...)
	_, fault := installStoreFault(t, f.srv, func(inner store.Store, fault *storeFaultSwitch) *refreshFailStore {
		return &refreshFailStore{Store: inner, fault: fault}
	})
	fault.Arm()
	go func() {
		time.Sleep(200 * time.Millisecond)
		_ = f.store.UpdateAgentStatus(context.Background(), f.target.ID, store.AgentStatusUpdate{
			Phase: string(state.PhaseRunning), Activity: "idle",
		})
	}()

	err := f.fire(withSessionRevision(f.event(true), u.ID))
	require.Error(t, err)
	assert.ErrorIs(t, err, errRefreshFault)
	assert.Contains(t, err.Error(), "failed to refresh agent "+f.target.Slug)
	assert.Empty(t, f.disp.getStartCalls())
	assert.Empty(t, f.disp.getMessageCalls(), "nothing is dispatched on a stale row")
}

// blockingCompleteStore intercepts CompleteFiringScheduledEvent (and counts
// UpdateScheduledEventStatus calls) while armed, forwarding
// ScheduledEventClaimer so one-shot Scheduler.fireEvent still takes the atomic
// claim path.
type blockingCompleteStore struct {
	store.Store
	fault         *storeFaultSwitch
	disarmed      atomic.Bool
	entered       chan struct{}
	enteredOnce   sync.Once
	release       chan struct{}
	onComplete    func(ctx context.Context, call int32) error
	completeCalls atomic.Int32
	updateCalls   atomic.Int32
}

func (b *blockingCompleteStore) ClaimScheduledEvent(ctx context.Context, id string, claimedStatus string) (bool, error) {
	if claimer, ok := b.Store.(store.ScheduledEventClaimer); ok {
		return claimer.ClaimScheduledEvent(ctx, id, claimedStatus)
	}
	now := time.Now()
	return true, b.Store.UpdateScheduledEventStatus(ctx, id, claimedStatus, &now, "")
}

func (b *blockingCompleteStore) UpdateScheduledEventStatus(ctx context.Context, id string, status string, firedAt *time.Time, errMsg string) error {
	if b.fault.Active() && !b.disarmed.Load() {
		b.updateCalls.Add(1)
	}
	return b.Store.UpdateScheduledEventStatus(ctx, id, status, firedAt, errMsg)
}

func (b *blockingCompleteStore) CompleteFiringScheduledEvent(
	ctx context.Context,
	id string,
	status string,
	firedAt time.Time,
	errMsg string,
	scheduleID string,
	ranAt time.Time,
) (bool, error) {
	if !b.fault.Active() || b.disarmed.Load() {
		return b.Store.CompleteFiringScheduledEvent(ctx, id, status, firedAt, errMsg, scheduleID, ranAt)
	}
	call := b.completeCalls.Add(1)
	if b.entered != nil {
		b.enteredOnce.Do(func() { close(b.entered) })
	}
	if b.onComplete != nil {
		if err := b.onComplete(ctx, call); err != nil {
			return false, err
		}
	}
	if b.release != nil {
		<-b.release
	}
	return b.Store.CompleteFiringScheduledEvent(ctx, id, status, firedAt, errMsg, scheduleID, ranAt)
}

// TestScheduledMessageWake_ShutdownRecordWaitBoundedByDeadline covers
// ptone/scion#7791 (a) across recurring and one-shot wake fires: when a fire's
// own Detached/WithoutCancel completion write is already in flight as teardown
// enters recordAbandonedDetachedFires, recordAbandonedDetachedFires waits up to the
// shared record deadline (so fast writes finish cleanly before store close
// without being overwritten) and returns promptly once that deadline expires
// instead of blocking on sync.Once.Do.
func TestScheduledMessageWake_ShutdownRecordWaitBoundedByDeadline(t *testing.T) {
	t.Run("recurring in-flight completion write does not block past ctx or record deadline", func(t *testing.T) {
		prevStop, prevAbort, prevBudget := scheduledDetachedFireStopGrace, scheduledDetachedFireAbortGrace, scheduledDetachedRecordBudget
		scheduledDetachedFireStopGrace = 20 * time.Millisecond
		scheduledDetachedFireAbortGrace = 20 * time.Millisecond
		scheduledDetachedRecordBudget = 150 * time.Millisecond
		t.Cleanup(func() {
			scheduledDetachedFireStopGrace = prevStop
			scheduledDetachedFireAbortGrace = prevAbort
			scheduledDetachedRecordBudget = prevBudget
		})

		entered := make(chan struct{})
		release := make(chan struct{})
		srv, s, projectID, wrapped, fault := setupScheduleTestWithStore(t, func(inner store.Store, f *storeFaultSwitch) *blockingCompleteStore {
			return &blockingCompleteStore{Store: inner, fault: f, entered: entered, release: release}
		})
		ctx := context.Background()
		sched := createDueWakeTestSchedule(t, srv, s, projectID, "slow-complete-rec", true, time.Now().UTC().Add(-time.Minute))
		srv.RegisterAction(newTestFireAction("message", func(context.Context, hubfire.FireRequest) error {
			return nil
		}))
		fault.Arm()

		srv.executeSchedule(ctx, sched, time.Now().UTC())
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("recurring wake fire did not reach CompleteFiringScheduledEvent")
		}

		// Caller's shutdown ctx has an 80ms deadline, tighter than scheduledDetachedRecordBudget.
		stopCtx, cancel := context.WithTimeout(ctx, 80*time.Millisecond)
		defer cancel()
		stopDone := make(chan struct{})
		go func() {
			srv.stopScheduledDetachedFires(stopCtx)
			close(stopDone)
		}()
		select {
		case <-stopDone:
		case <-time.After(600 * time.Millisecond):
			close(release)
			t.Fatal("stopScheduledDetachedFires blocked on in-flight completion write past shutdown deadline")
		}

		// Release the hung DB write so the background goroutine exits cleanly.
		close(release)
		srv.scheduledDetachedFires.wg.Wait()
		assert.Equal(t, int32(1), wrapped.completeCalls.Load(), "only the fire's completion write ran")
		events, err := s.ListScheduledEvents(ctx, store.ScheduledEventFilter{ProjectID: projectID, ScheduleID: sched.ID}, store.ListOptions{})
		require.NoError(t, err)
		require.Len(t, events.Items, 1)
		assert.Equal(t, store.ScheduledEventFired, events.Items[0].Status)
	})

	t.Run("one-shot in-flight completion write does not block past record budget", func(t *testing.T) {
		prevStop, prevAbort, prevBudget := scheduledDetachedFireStopGrace, scheduledDetachedFireAbortGrace, scheduledDetachedRecordBudget
		scheduledDetachedFireStopGrace = 20 * time.Millisecond
		scheduledDetachedFireAbortGrace = 20 * time.Millisecond
		scheduledDetachedRecordBudget = 80 * time.Millisecond
		t.Cleanup(func() {
			scheduledDetachedFireStopGrace = prevStop
			scheduledDetachedFireAbortGrace = prevAbort
			scheduledDetachedRecordBudget = prevBudget
		})

		f := newSchedWake(t, state.PhaseRunning)
		entered := make(chan struct{})
		release := make(chan struct{})
		wrapped, fault := installStoreFault(t, f.srv, func(inner store.Store, sw *storeFaultSwitch) *blockingCompleteStore {
			return &blockingCompleteStore{Store: inner, fault: sw, entered: entered, release: release}
		})
		u := f.user(t, "sw-oneshot-bound", "agent.message", "agent.read")
		evt := withSessionRevision(f.event(true), u.ID)
		fault.Arm()

		sch, _, _ := fireOneShotWake(t, f, evt)
		defer sch.halt()
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("one-shot wake fire did not reach CompleteFiringScheduledEvent")
		}

		stopDone := make(chan struct{})
		go func() {
			f.srv.stopScheduledDetachedFires(context.Background())
			close(stopDone)
		}()
		select {
		case <-stopDone:
		case <-time.After(600 * time.Millisecond):
			close(release)
			t.Fatal("stopScheduledDetachedFires blocked on one-shot completion write past record budget")
		}

		close(release)
		f.srv.scheduledDetachedFires.wg.Wait()
		assert.Equal(t, int32(1), wrapped.completeCalls.Load())
		got, err := f.store.GetScheduledEvent(context.Background(), evt.ID)
		require.NoError(t, err)
		assert.Equal(t, store.ScheduledEventFired, got.Status)
	})

	t.Run("in-flight completion finishing within record budget completes before return and keeps outcome", func(t *testing.T) {
		prevStop, prevAbort, prevBudget := scheduledDetachedFireStopGrace, scheduledDetachedFireAbortGrace, scheduledDetachedRecordBudget
		scheduledDetachedFireStopGrace = 20 * time.Millisecond
		scheduledDetachedFireAbortGrace = 20 * time.Millisecond
		scheduledDetachedRecordBudget = 2 * time.Second
		t.Cleanup(func() {
			scheduledDetachedFireStopGrace = prevStop
			scheduledDetachedFireAbortGrace = prevAbort
			scheduledDetachedRecordBudget = prevBudget
		})

		entered := make(chan struct{})
		release := make(chan struct{})
		srv, s, projectID, wrapped, fault := setupScheduleTestWithStore(t, func(inner store.Store, f *storeFaultSwitch) *blockingCompleteStore {
			return &blockingCompleteStore{Store: inner, fault: f, entered: entered, release: release}
		})
		ctx := context.Background()
		sched := createDueWakeTestSchedule(t, srv, s, projectID, "fast-complete-rec", true, time.Now().UTC().Add(-time.Minute))
		srv.RegisterAction(newTestFireAction("message", func(context.Context, hubfire.FireRequest) error {
			return nil
		}))
		fault.Arm()

		srv.executeSchedule(ctx, sched, time.Now().UTC())
		<-entered

		stopDone := make(chan struct{})
		go func() {
			srv.stopScheduledDetachedFires(ctx)
			close(stopDone)
		}()
		// Let stopGrace + abortGrace expire so recordAbandonedDetachedFires enters recordOrWait.
		time.Sleep(80 * time.Millisecond)
		select {
		case <-stopDone:
			t.Fatal("stopScheduledDetachedFires returned before fast in-flight write finished within record budget")
		default:
		}
		close(release)
		select {
		case <-stopDone:
		case <-time.After(2 * time.Second):
			t.Fatal("stopScheduledDetachedFires did not return once in-flight write finished")
		}
		srv.scheduledDetachedFires.wg.Wait()
		assert.Equal(t, int32(1), wrapped.completeCalls.Load())
		events, err := s.ListScheduledEvents(ctx, store.ScheduledEventFilter{ProjectID: projectID, ScheduleID: sched.ID}, store.ListOptions{})
		require.NoError(t, err)
		require.Len(t, events.Items, 1)
		assert.Equal(t, store.ScheduledEventFired, events.Items[0].Status, "real outcome preserved, not overwritten with shutdown failure")
		assert.Empty(t, events.Items[0].Error)
	})
}

// TestScheduledMessageWake_OneShotFinalOutcomeSynchronizedWithShutdown covers
// ptone/scion#7791 (b): one-shot wake tracking spans Scheduler.fireEvent's
// final status persistence (b1), and fireEvent shares the detachedFireRun claim
// with recordAbandonedDetachedFires so an abandoned one-shot fire is never
// double-written or overwritten on a late return (b2).
func TestScheduledMessageWake_OneShotFinalOutcomeSynchronizedWithShutdown(t *testing.T) {
	t.Run("tracking stays active until fireEvent persists final status", func(t *testing.T) {
		prevStop := scheduledDetachedFireStopGrace
		scheduledDetachedFireStopGrace = 2 * time.Second
		t.Cleanup(func() { scheduledDetachedFireStopGrace = prevStop })

		f := newSchedWake(t, state.PhaseRunning)
		entered := make(chan struct{})
		release := make(chan struct{})
		_, fault := installStoreFault(t, f.srv, func(inner store.Store, sw *storeFaultSwitch) *blockingCompleteStore {
			return &blockingCompleteStore{Store: inner, fault: sw, entered: entered, release: release}
		})
		u := f.user(t, "sw-b1-span", "agent.message", "agent.read")
		evt := withSessionRevision(f.event(true), u.ID)
		fault.Arm()

		sch, _, handlerFinished := fireOneShotWake(t, f, evt)
		defer sch.halt()
		<-handlerFinished
		<-entered

		// messageEventHandler has already returned, yet fireEvent is still inside
		// CompleteFiringScheduledEvent: tracking must remain active so shutdown
		// does not return and close the store under the write.
		assert.Equal(t, 1, f.srv.scheduledDetachedFires.runningCount(), "tracking remains active across fireEvent persistence")

		stopDone := make(chan struct{})
		go func() {
			f.srv.stopScheduledDetachedFires(context.Background())
			close(stopDone)
		}()
		time.Sleep(50 * time.Millisecond)
		select {
		case <-stopDone:
			t.Fatal("stopScheduledDetachedFires returned while fireEvent final status write was still running")
		default:
		}

		close(release)
		select {
		case <-stopDone:
		case <-time.After(2 * time.Second):
			t.Fatal("stopScheduledDetachedFires did not finish after persistence completed")
		}
		assert.Zero(t, f.srv.scheduledDetachedFires.runningCount())
		got, err := f.store.GetScheduledEvent(context.Background(), evt.ID)
		require.NoError(t, err)
		assert.Equal(t, store.ScheduledEventFired, got.Status)
		assert.Empty(t, got.Error)
	})

	t.Run("expired one-shot wake claims firing and finalizes as expired", func(t *testing.T) {
		f := newSchedWake(t, state.PhaseRunning)
		u := f.user(t, "sw-b1-expired", "agent.message", "agent.read")
		evt := withSessionRevision(f.event(true), u.ID)
		evt.ScheduleID = ""
		evt.FireAt = time.Now().Add(-time.Minute)
		evt.Status = store.ScheduledEventPending
		require.NoError(t, f.store.CreateScheduledEvent(context.Background(), &evt))

		inHandler := make(chan struct{})
		release := make(chan struct{})
		sch := NewScheduler(f.srv.store, slog.Default())
		sch.RegisterAction(newTestFireAction("message", func(ctx context.Context, _ hubfire.FireRequest) error {
			close(inHandler)
			<-release
			return fireScheduledActionForTest(ctx, f.srv, "message", evt)
		}))

		done := make(chan struct{})
		go func() {
			sch.fireEvent(context.Background(), evt, true)
			close(done)
		}()
		<-inHandler

		mid, err := f.store.GetScheduledEvent(context.Background(), evt.ID)
		require.NoError(t, err)
		assert.Equal(t, store.ScheduledEventFiring, mid.Status, "claimed as firing while running, not prematurely expired")

		close(release)
		<-done
		got, err := f.store.GetScheduledEvent(context.Background(), evt.ID)
		require.NoError(t, err)
		assert.Equal(t, store.ScheduledEventExpired, got.Status, "wasExpired wake finalizes as expired on success")
		assert.Empty(t, got.Error)
	})

	for _, tc := range []struct {
		name       string
		handlerErr error
	}{
		{name: "late handler returning nil does not overwrite abandoned status", handlerErr: nil},
		{name: "late handler returning error does not double-write abandoned status", handlerErr: errors.New("late failure")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prevStop, prevAbort := scheduledDetachedFireStopGrace, scheduledDetachedFireAbortGrace
			scheduledDetachedFireStopGrace = 20 * time.Millisecond
			scheduledDetachedFireAbortGrace = 20 * time.Millisecond
			t.Cleanup(func() {
				scheduledDetachedFireStopGrace = prevStop
				scheduledDetachedFireAbortGrace = prevAbort
			})

			f := newSchedWake(t, state.PhaseRunning)
			wrapped, fault := installStoreFault(t, f.srv, func(inner store.Store, sw *storeFaultSwitch) *blockingCompleteStore {
				return &blockingCompleteStore{Store: inner, fault: sw}
			})
			u := f.user(t, "sw-b2", "agent.message", "agent.read")
			evt := withSessionRevision(f.event(true), u.ID)
			evt.ScheduleID = ""
			evt.FireAt = time.Now().Add(10 * time.Millisecond)
			evt.Status = store.ScheduledEventPending
			require.NoError(t, f.store.CreateScheduledEvent(context.Background(), &evt))
			fault.Arm()

			started := make(chan struct{})
			release := make(chan struct{})
			finished := make(chan struct{})
			sch := NewScheduler(f.srv.store, slog.Default())
			sch.RegisterAction(newTestFireAction("message", func(ctx context.Context, req hubfire.FireRequest) error {
				trackedCtx, endTracking, ok := newScheduledFireTracker(f.srv, req.Authority.FireID).Admit(ctx)
				require.True(t, ok)
				defer endTracking()
				_ = trackedCtx
				close(started)
				<-release // ignores abort, simulating a detached step finishing after abandonment
				return tc.handlerErr
			}))

			go func() {
				defer close(finished)
				sch.fireEvent(context.Background(), evt, false)
			}()
			<-started

			f.srv.stopScheduledDetachedFires(context.Background())
			assert.Equal(t, int32(1), wrapped.completeCalls.Load(), "recordAbandonedDetachedFires wrote once")
			assert.Zero(t, wrapped.updateCalls.Load())

			close(release)
			<-finished
			f.srv.scheduledDetachedFires.wg.Wait()

			assert.Equal(t, int32(1), wrapped.completeCalls.Load(), "fireEvent did not issue a second write")
			assert.Zero(t, wrapped.updateCalls.Load())
			got, err := f.store.GetScheduledEvent(context.Background(), evt.ID)
			require.NoError(t, err)
			assert.Equal(t, store.ScheduledEventFailed, got.Status)
			assert.Equal(t, errScheduledWakeShutdown.Error(), got.Error)
		})
	}
}

// TestScheduledMessageWake_ProvisionalFiringAndAbandonedRecovery covers
// ptone/scion#7791 (c) for both recurring and one-shot wake fires: events
// skipped or whose write failed when scheduledDetachedRecordBudget expires stay in
// observable status "firing" (never "fired" or "expired"), and startup /
// periodic recovery finalizes them as failed and updates recurring schedule
// counters without rewinding next_run_at.
func TestScheduledMessageWake_ProvisionalFiringAndAbandonedRecovery(t *testing.T) {
	t.Run("skipped and failed shutdown writes stay firing and are recovered at startup", func(t *testing.T) {
		prevStop, prevAbort, prevBudget := scheduledDetachedFireStopGrace, scheduledDetachedFireAbortGrace, scheduledDetachedRecordBudget
		scheduledDetachedFireStopGrace = 20 * time.Millisecond
		scheduledDetachedFireAbortGrace = 20 * time.Millisecond
		scheduledDetachedRecordBudget = 60 * time.Millisecond
		t.Cleanup(func() {
			scheduledDetachedFireStopGrace = prevStop
			scheduledDetachedFireAbortGrace = prevAbort
			scheduledDetachedRecordBudget = prevBudget
		})

		srv, s, projectID, wrapped, fault := setupScheduleTestWithStore(t, func(inner store.Store, sw *storeFaultSwitch) *blockingCompleteStore {
			return &blockingCompleteStore{
				Store: inner,
				fault: sw,
				onComplete: func(ctx context.Context, _ int32) error {
					// Spend the shutdown record budget and fail with its deadline error.
					<-ctx.Done()
					return ctx.Err()
				},
			}
		})
		ctx := context.Background()
		sched := createDueWakeTestSchedule(t, srv, s, projectID, "budget-skip-rec", true, time.Now().UTC().Add(-time.Minute))

		// Also create two one-shot wake events (one regular, one wasExpired=true)
		// sharing the same server & store.
		oneShotPayload := sched.Payload
		mkOneShot := func() store.ScheduledEvent {
			ev := store.ScheduledEvent{
				ID:                   api.NewUUID(),
				ProjectID:            projectID,
				EventType:            "message",
				FireAt:               time.Now().UTC().Add(-time.Second),
				Payload:              oneShotPayload,
				Status:               store.ScheduledEventPending,
				CreatedBy:            sched.CreatedBy,
				InitiatorAttribution: sched.InitiatorAttribution,
				AuthorityCeiling:     sched.AuthorityCeiling,
			}
			require.NoError(t, s.CreateScheduledEvent(ctx, &ev))
			return ev
		}
		oneShotRegular := mkOneShot()
		oneShotExpired := mkOneShot()

		recEntered := make(chan string, 1)
		oneShotEntered := make(chan struct{}, 2)
		releaseHandlers := make(chan struct{})
		srv.RegisterAction(newTestFireAction("message", func(hctx context.Context, req hubfire.FireRequest) error {
			if req.Authority.DefinitionKind == hubfire.DefinitionKindSchedule {
				recEntered <- req.Authority.FireID
				<-releaseHandlers
				return nil
			}
			_, endTracking, ok := newScheduledFireTracker(srv, req.Authority.FireID).Admit(hctx)
			require.True(t, ok)
			defer endTracking()
			oneShotEntered <- struct{}{}
			<-releaseHandlers
			return nil
		}))

		srv.executeSchedule(ctx, sched, time.Now().UTC())
		recEventID := <-recEntered

		oneShotDone := make(chan struct{}, 2)
		go func() {
			defer func() { oneShotDone <- struct{}{} }()
			srv.scheduler.fireEvent(ctx, oneShotRegular, false)
		}()
		go func() {
			defer func() { oneShotDone <- struct{}{} }()
			srv.scheduler.fireEvent(ctx, oneShotExpired, true)
		}()
		<-oneShotEntered
		<-oneShotEntered

		// Arm the slow/failing CompleteFiringScheduledEvent fault so the first
		// abandoned write exhausts scheduledDetachedRecordBudget and fails, and the
		// remaining two runs are skipped after the budget expires.
		fault.Arm()
		srv.stopScheduledDetachedFires(ctx)
		wrapped.disarmed.Store(true)

		for name, id := range map[string]string{
			"recurring wake":        recEventID,
			"one-shot regular wake": oneShotRegular.ID,
			"one-shot expired wake": oneShotExpired.ID,
		} {
			got, err := s.GetScheduledEvent(ctx, id)
			require.NoError(t, err)
			assert.Equal(t, store.ScheduledEventFiring, got.Status, "%s must remain firing when shutdown write fails or is skipped", name)
			assert.Empty(t, got.Error)
		}

		schedBefore, err := s.GetSchedule(ctx, sched.ID)
		require.NoError(t, err)
		assert.Equal(t, 0, schedBefore.RunCount, "unrecovered recurring fire has not incremented RunCount yet")
		require.NotNil(t, schedBefore.NextRunAt)
		reservedNext := *schedBefore.NextRunAt
		assert.True(t, reservedNext.After(time.Now().UTC().Add(-10*time.Second)))

		// Simulate next hub startup recovery (immediate=true on single-instance SQLite).
		srv.recoverAbandonedDetachedFires(ctx, time.Now().UTC(), true)

		for name, id := range map[string]string{
			"recurring wake":        recEventID,
			"one-shot regular wake": oneShotRegular.ID,
			"one-shot expired wake": oneShotExpired.ID,
		} {
			got, err := s.GetScheduledEvent(ctx, id)
			require.NoError(t, err)
			assert.Equal(t, store.ScheduledEventFailed, got.Status, "%s recovered to failed", name)
			assert.Equal(t, errScheduledWakeAbandoned.Error(), got.Error)
		}

		schedAfter, err := s.GetSchedule(ctx, sched.ID)
		require.NoError(t, err)
		assert.Equal(t, 1, schedAfter.RunCount, "startup recovery records the recurring run")
		assert.Equal(t, 1, schedAfter.ErrorCount)
		assert.Equal(t, store.ScheduleRunError, schedAfter.LastRunStatus)
		assert.Equal(t, errScheduledWakeAbandoned.Error(), schedAfter.LastRunError)
		require.NotNil(t, schedAfter.NextRunAt)
		assert.True(t, reservedNext.Equal(*schedAfter.NextRunAt), "recovery must not rewind next_run_at")

		// Releasing the stuck goroutines cannot overwrite or double-count the recovered state.
		close(releaseHandlers)
		<-oneShotDone
		<-oneShotDone
		srv.scheduledDetachedFires.wg.Wait()

		schedFinal, err := s.GetSchedule(ctx, sched.ID)
		require.NoError(t, err)
		assert.Equal(t, 1, schedFinal.RunCount, "late handler completion does not double-increment RunCount")
	})

	t.Run("startScheduler on SQLite immediately recovers leftover firing events", func(t *testing.T) {
		srv, s, projectID := setupScheduleTest(t)
		ctx := context.Background()
		sched := createDueWakeTestSchedule(t, srv, s, projectID, "startup-sqlite-rec", true, time.Now().UTC().Add(time.Hour))
		now := time.Now().UTC()

		recEvt := store.ScheduledEvent{
			ID:         api.NewUUID(),
			ProjectID:  projectID,
			EventType:  "message",
			FireAt:     now,
			FiredAt:    &now,
			Payload:    sched.Payload,
			Status:     store.ScheduledEventFiring,
			CreatedBy:  sched.CreatedBy,
			ScheduleID: sched.ID,
		}
		require.NoError(t, s.CreateScheduledEvent(ctx, &recEvt))

		oneShotEvt := store.ScheduledEvent{
			ID:        api.NewUUID(),
			ProjectID: projectID,
			EventType: "message",
			FireAt:    now,
			FiredAt:   &now,
			Payload:   sched.Payload,
			Status:    store.ScheduledEventFiring,
			CreatedBy: sched.CreatedBy,
		}
		require.NoError(t, s.CreateScheduledEvent(ctx, &oneShotEvt))

		schedCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		srv.startScheduler(schedCtx)
		defer srv.scheduler.Stop()

		for _, id := range []string{recEvt.ID, oneShotEvt.ID} {
			got, err := s.GetScheduledEvent(ctx, id)
			require.NoError(t, err)
			assert.Equal(t, store.ScheduledEventFailed, got.Status)
			assert.Equal(t, errScheduledWakeAbandoned.Error(), got.Error)
		}
		gotSched, err := s.GetSchedule(ctx, sched.ID)
		require.NoError(t, err)
		assert.Equal(t, 1, gotSched.RunCount)
		assert.Equal(t, 1, gotSched.ErrorCount)
		assert.Equal(t, store.ScheduleRunError, gotSched.LastRunStatus)
	})

	t.Run("periodic evaluator sweep recovers stale firing events without clobbering active fires", func(t *testing.T) {
		srv, s, projectID := setupScheduleTest(t)
		ctx := context.Background()
		now := time.Now().UTC()
		sched := createDueWakeTestSchedule(t, srv, s, projectID, "periodic-sweep-rec", true, now.Add(time.Hour))

		staleAt := now.Add(-scheduledDetachedStuckAfter() - time.Minute)
		staleRec := store.ScheduledEvent{
			ID:         api.NewUUID(),
			ProjectID:  projectID,
			EventType:  "message",
			FireAt:     staleAt,
			FiredAt:    &staleAt,
			Payload:    sched.Payload,
			Status:     store.ScheduledEventFiring,
			CreatedBy:  sched.CreatedBy,
			ScheduleID: sched.ID,
		}
		require.NoError(t, s.CreateScheduledEvent(ctx, &staleRec))

		staleOneShot := store.ScheduledEvent{
			ID:        api.NewUUID(),
			ProjectID: projectID,
			EventType: "message",
			FireAt:    staleAt,
			FiredAt:   &staleAt,
			Payload:   sched.Payload,
			Status:    store.ScheduledEventFiring,
			CreatedBy: sched.CreatedBy,
		}
		require.NoError(t, s.CreateScheduledEvent(ctx, &staleOneShot))

		activeAt := now.Add(-5 * time.Second)
		activeOneShot := store.ScheduledEvent{
			ID:        api.NewUUID(),
			ProjectID: projectID,
			EventType: "message",
			FireAt:    activeAt,
			FiredAt:   &activeAt,
			Payload:   sched.Payload,
			Status:    store.ScheduledEventFiring,
			CreatedBy: sched.CreatedBy,
		}
		require.NoError(t, s.CreateScheduledEvent(ctx, &activeOneShot))

		srv.evaluateSchedulesHandler()(ctx)

		for _, id := range []string{staleRec.ID, staleOneShot.ID} {
			got, err := s.GetScheduledEvent(ctx, id)
			require.NoError(t, err)
			assert.Equal(t, store.ScheduledEventFailed, got.Status)
			assert.Equal(t, errScheduledWakeAbandoned.Error(), got.Error)
		}
		activeGot, err := s.GetScheduledEvent(ctx, activeOneShot.ID)
		require.NoError(t, err)
		assert.Equal(t, store.ScheduledEventFiring, activeGot.Status, "active firing event inside budget is left untouched")

		gotSched, err := s.GetSchedule(ctx, sched.ID)
		require.NoError(t, err)
		assert.Equal(t, 1, gotSched.RunCount)
		assert.Equal(t, 1, gotSched.ErrorCount)
	})
}
