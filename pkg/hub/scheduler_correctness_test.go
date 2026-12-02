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
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type schedulerCorrectnessAction struct {
	actionType string
	detachesFn func(req hubfire.FireRequest) bool
	fireFn     func(ctx context.Context, req hubfire.FireRequest) (hubfire.FireOutcome, error)
}

func (a *schedulerCorrectnessAction) Type() string { return a.actionType }
func (a *schedulerCorrectnessAction) Validate(_ context.Context, _ Identity, _, p string) (string, error) {
	return p, nil
}
func (a *schedulerCorrectnessAction) Permission() string { return "agent.message" }
func (a *schedulerCorrectnessAction) Authorize(_ context.Context, _ hubfire.FireRequest, _ FireAuthority, _ Identity) (FireAuthorized, *FireRefusal, error) {
	return struct{}{}, nil, nil
}
func (a *schedulerCorrectnessAction) Fire(ctx context.Context, req hubfire.FireRequest, _ FireAuthorized) (hubfire.FireOutcome, error) {
	return a.fireFn(ctx, req)
}
func (a *schedulerCorrectnessAction) Detaches(req hubfire.FireRequest) bool {
	if a.detachesFn != nil {
		return a.detachesFn(req)
	}
	return false
}

func setSchedulerCorrectnessIdleSuspend(t *testing.T, srv *Server, on bool) {
	t.Helper()
	var active []experiments.Experiment
	for _, e := range experiments.Default().All() {
		if e.Name == experiments.IdleSuspend {
			e.Default = on
		}
		active = append(active, e)
	}
	reg, err := experiments.NewRegistry(active, nil)
	require.NoError(t, err)
	srv.experiments = reg
	require.Equal(t, on, srv.experimentEnabled(experiments.IdleSuspend))
}

func seedSchedulerCorrectnessUser(t *testing.T, st store.Store, projectID string) (store.InitiatorAttribution, store.EffectCeiling) {
	t.Helper()
	ctx := context.Background()
	uid := uuid.NewString()
	u := &store.User{
		ID:          uid,
		Email:       "sched-corr-" + uid[:8] + "@example.test",
		DisplayName: "sched-corr-" + uid[:8],
		Role:        store.UserRoleMember,
		Status:      "active",
		Created:     time.Now(),
	}
	require.NoError(t, st.CreateUser(ctx, u))
	ensureHubMembership(ctx, st, u.ID)
	rd, err := st.CreateRoleDefinition(ctx, &store.RoleDefinition{
		Name:        "sched-corr-role-" + uid[:8],
		Description: "Scheduler correctness test role",
		ScopeType:   store.RoleScopeProject,
		Permissions: []string{"agent.message", "agent.read", "agent.lifecycle"},
	})
	require.NoError(t, err)
	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: rd.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      u.ID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          projectID,
		CreatedBy:        "test",
	})
	require.NoError(t, err)
	attr := store.InitiatorAttribution{
		InitiatorPrincipalKind:  store.DelegationPrincipalUser,
		InitiatorPrincipalID:    u.ID,
		InitiatorCredentialKind: store.InitiatorCredentialKindSession,
		AttributionVersion:      1,
		AuthorizationRevision:   1,
	}
	ceiling := store.EffectCeiling{Kind: store.EffectCeilingPrincipal}
	return attr, ceiling
}

// TestSchedulerCancelEvent_DoesNotAbortInFlightFire verifies D1 (ptone/scion#10591):
// Scheduler.CancelEvent cancels the store row before stopping the in-memory timer.
// When fireEvent has already claimed the event and is executing, CancelEvent
// returns store.ErrNotFound and leaves the in-flight handler context intact.
func TestSchedulerCancelEvent_DoesNotAbortInFlightFire(t *testing.T) {
	ctx := context.Background()
	_, st := testServer(t)

	projID := uuid.NewString()
	require.NoError(t, st.CreateProject(ctx, &store.Project{
		ID:   projID,
		Name: "sched-d1-proj",
		Slug: "sched-d1-" + projID[:8],
	}))

	sched := NewScheduler(st, slog.Default())
	sched.MaxJitter = 0
	entered := make(chan struct{})
	release := make(chan struct{})
	var sawCanceled atomic.Bool

	sched.RegisterAction(&schedulerCorrectnessAction{
		actionType: "message",
		fireFn: func(fctx context.Context, _ hubfire.FireRequest) (hubfire.FireOutcome, error) {
			close(entered)
			select {
			case <-fctx.Done():
				sawCanceled.Store(true)
				return hubfire.FireOutcome{}, fctx.Err()
			case <-release:
				return hubfire.FireOutcome{Status: hubfire.FireStatusFired}, nil
			}
		},
	})

	schedCtx, schedCancel := context.WithCancel(ctx)
	defer schedCancel()
	sched.Start(schedCtx)
	defer sched.Stop()

	evtID := uuid.NewString()
	err := sched.ScheduleEvent(ctx, store.ScheduledEvent{
		ID:        evtID,
		ProjectID: projID,
		EventType: "message",
		FireAt:    time.Now().Add(20 * time.Millisecond),
		Payload:   `{"message":"hi"}`,
		Status:    store.ScheduledEventPending,
	})
	require.NoError(t, err)

	// Wait until fireEvent has won ClaimScheduledEvent and entered the handler.
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for fireEvent to enter handler")
	}

	// CancelEvent must fail with ErrNotFound and must NOT cancel timerCtx.
	cancelErr := sched.CancelEvent(ctx, evtID)
	assert.ErrorIs(t, cancelErr, store.ErrNotFound)

	close(release)

	require.Eventually(t, func() bool {
		got, gErr := st.GetScheduledEvent(ctx, evtID)
		return gErr == nil && got.Status == store.ScheduledEventFired && got.Error == ""
	}, 2*time.Second, 10*time.Millisecond)

	assert.False(t, sawCanceled.Load(), "in-flight handler context must not be cancelled by a failed CancelEvent")
}

// TestSchedulerStop_PreventsPostStopScheduleEventFromFiring verifies D2 (ptone/scion#10591):
// After Stop()/halt(), scheduleTimer does not arm new timers, so ScheduleEvent
// persists the row for the next startup without firing after Stop() returns.
func TestSchedulerStop_PreventsPostStopScheduleEventFromFiring(t *testing.T) {
	ctx := context.Background()
	_, st := testServer(t)

	projID := uuid.NewString()
	require.NoError(t, st.CreateProject(ctx, &store.Project{
		ID:   projID,
		Name: "sched-d2-poststop-proj",
		Slug: "sched-d2-ps-" + projID[:8],
	}))

	sched := NewScheduler(st, slog.Default())
	sched.MaxJitter = 0
	var fired atomic.Bool
	sched.RegisterAction(&schedulerCorrectnessAction{
		actionType: "message",
		fireFn: func(_ context.Context, _ hubfire.FireRequest) (hubfire.FireOutcome, error) {
			fired.Store(true)
			return hubfire.FireOutcome{Status: hubfire.FireStatusFired}, nil
		},
	})

	schedCtx, schedCancel := context.WithCancel(ctx)
	defer schedCancel()
	sched.Start(schedCtx)
	sched.Stop()

	evtID := uuid.NewString()
	err := sched.ScheduleEvent(ctx, store.ScheduledEvent{
		ID:        evtID,
		ProjectID: projID,
		EventType: "message",
		FireAt:    time.Now().Add(15 * time.Millisecond),
		Payload:   `{"message":"post-stop"}`,
		Status:    store.ScheduledEventPending,
	})
	require.NoError(t, err)

	assert.Equal(t, 0, sched.Status().ActiveTimers, "stopped scheduler must not arm new in-memory timers")

	time.Sleep(80 * time.Millisecond)
	assert.False(t, fired.Load(), "event scheduled after Stop() must not fire")

	got, err := st.GetScheduledEvent(ctx, evtID)
	require.NoError(t, err)
	assert.Equal(t, store.ScheduledEventPending, got.Status, "persisted row stays pending for next startup")
}

// TestSchedulerStop_WaitsForInFlightOneShotAndExpiredFires verifies D2 (ptone/scion#10591):
// One-shot fires launched by scheduleTimer and expired-event recovery in
// loadPersistedTimers register with s.wg so Stop() does not return while they
// are still executing, and loadPersistedTimers respects s.stopped.
func TestSchedulerStop_WaitsForInFlightOneShotAndExpiredFires(t *testing.T) {
	t.Run("timer fire", func(t *testing.T) {
		ctx := context.Background()
		_, st := testServer(t)

		projID := uuid.NewString()
		require.NoError(t, st.CreateProject(ctx, &store.Project{
			ID:   projID,
			Name: "sched-d2-wg-timer-proj",
			Slug: "sched-d2-wt-" + projID[:8],
		}))

		sched := NewScheduler(st, slog.Default())
		sched.MaxJitter = 0
		entered := make(chan struct{})
		release := make(chan struct{})
		sched.RegisterAction(&schedulerCorrectnessAction{
			actionType: "message",
			fireFn: func(_ context.Context, _ hubfire.FireRequest) (hubfire.FireOutcome, error) {
				close(entered)
				<-release
				return hubfire.FireOutcome{Status: hubfire.FireStatusFired}, nil
			},
		})

		schedCtx, schedCancel := context.WithCancel(ctx)
		defer schedCancel()
		sched.Start(schedCtx)

		require.NoError(t, sched.ScheduleEvent(ctx, store.ScheduledEvent{
			ID:        uuid.NewString(),
			ProjectID: projID,
			EventType: "message",
			FireAt:    time.Now().Add(15 * time.Millisecond),
			Payload:   `{"message":"in-flight"}`,
			Status:    store.ScheduledEventPending,
		}))

		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for timer fire to enter handler")
		}

		stopDone := make(chan struct{})
		go func() {
			sched.Stop()
			close(stopDone)
		}()

		select {
		case <-stopDone:
			t.Fatal("Stop() returned while one-shot timer fire was still in flight")
		case <-time.After(50 * time.Millisecond):
		}

		close(release)

		select {
		case <-stopDone:
		case <-time.After(2 * time.Second):
			t.Fatal("Stop() did not return after one-shot timer fire finished")
		}
	})

	t.Run("expired persisted event recovery", func(t *testing.T) {
		ctx := context.Background()
		_, st := testServer(t)

		projID := uuid.NewString()
		require.NoError(t, st.CreateProject(ctx, &store.Project{
			ID:   projID,
			Name: "sched-d2-wg-exp-proj",
			Slug: "sched-d2-we-" + projID[:8],
		}))

		require.NoError(t, st.CreateScheduledEvent(ctx, &store.ScheduledEvent{
			ID:        uuid.NewString(),
			ProjectID: projID,
			EventType: "message",
			FireAt:    time.Now().Add(-time.Minute),
			Payload:   `{"message":"expired-in-flight"}`,
			Status:    store.ScheduledEventPending,
		}))

		sched := NewScheduler(st, slog.Default())
		sched.MaxJitter = 0
		entered := make(chan struct{})
		release := make(chan struct{})
		sched.RegisterAction(&schedulerCorrectnessAction{
			actionType: "message",
			fireFn: func(_ context.Context, _ hubfire.FireRequest) (hubfire.FireOutcome, error) {
				close(entered)
				<-release
				return hubfire.FireOutcome{Status: hubfire.FireStatusFired}, nil
			},
		})

		schedCtx, schedCancel := context.WithCancel(ctx)
		defer schedCancel()
		sched.Start(schedCtx)

		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for expired recovery fire to enter handler")
		}

		stopDone := make(chan struct{})
		go func() {
			sched.Stop()
			close(stopDone)
		}()

		select {
		case <-stopDone:
			t.Fatal("Stop() returned while expired persisted event fire was still in flight")
		case <-time.After(50 * time.Millisecond):
		}

		close(release)

		select {
		case <-stopDone:
		case <-time.After(2 * time.Second):
			t.Fatal("Stop() did not return after expired recovery fire finished")
		}
	})

	t.Run("loadPersistedTimers after Stop does not fire or arm", func(t *testing.T) {
		ctx := context.Background()
		_, st := testServer(t)

		projID := uuid.NewString()
		require.NoError(t, st.CreateProject(ctx, &store.Project{
			ID:   projID,
			Name: "sched-d2-load-stop-proj",
			Slug: "sched-d2-ls-" + projID[:8],
		}))

		require.NoError(t, st.CreateScheduledEvent(ctx, &store.ScheduledEvent{
			ID:        uuid.NewString(),
			ProjectID: projID,
			EventType: "message",
			FireAt:    time.Now().Add(-time.Minute),
			Payload:   `{"message":"expired-after-stop"}`,
			Status:    store.ScheduledEventPending,
		}))
		require.NoError(t, st.CreateScheduledEvent(ctx, &store.ScheduledEvent{
			ID:        uuid.NewString(),
			ProjectID: projID,
			EventType: "message",
			FireAt:    time.Now().Add(time.Minute),
			Payload:   `{"message":"future-after-stop"}`,
			Status:    store.ScheduledEventPending,
		}))

		sched := NewScheduler(st, slog.Default())
		sched.MaxJitter = 0
		var fired atomic.Bool
		sched.RegisterAction(&schedulerCorrectnessAction{
			actionType: "message",
			fireFn: func(_ context.Context, _ hubfire.FireRequest) (hubfire.FireOutcome, error) {
				fired.Store(true)
				return hubfire.FireOutcome{Status: hubfire.FireStatusFired}, nil
			},
		})

		sched.Stop()
		sched.loadPersistedTimers(ctx)

		time.Sleep(50 * time.Millisecond)
		assert.False(t, fired.Load(), "loadPersistedTimers must not fire expired events after Stop()")
		assert.Equal(t, 0, sched.Status().ActiveTimers, "loadPersistedTimers must not arm timers after Stop()")
	})
}

// TestMessageActionDetaches_AutoWakeUsesProvisionalFiringStatus verifies D3 (ptone/scion#10591):
// When hub auto-wake (lifecycle.idle_suspend) is enabled, messageAction.Detaches
// returns true for wake:false messages so one-shot fires claim provisional "firing"
// status and shutdown abandonment marks them "failed" rather than leaving them "fired".
func TestMessageActionDetaches_AutoWakeUsesProvisionalFiringStatus(t *testing.T) {
	t.Run("Detaches accounts for idle_suspend auto-wake", func(t *testing.T) {
		srv, _ := testServer(t)
		act := &messageAction{srv: srv}

		wakeFalseReq := hubfire.FireRequest{
			ActionType: "message",
			Payload:    `{"agentId":"a1","message":"hi","wake":false}`,
		}
		wakeTrueReq := hubfire.FireRequest{
			ActionType: "message",
			Payload:    `{"agentId":"a1","message":"hi","wake":true}`,
		}
		noWakeReq := hubfire.FireRequest{
			ActionType: "message",
			Payload:    `{"agentId":"a1","message":"hi","wake":false}`,
			NoWake:     true,
		}
		badPayloadReq := hubfire.FireRequest{
			ActionType: "message",
			Payload:    `{bad-json`,
		}

		setSchedulerCorrectnessIdleSuspend(t, srv, false)
		assert.False(t, act.Detaches(wakeFalseReq), "wake:false does not detach when IdleSuspend is off")
		assert.True(t, act.Detaches(wakeTrueReq), "wake:true detaches when IdleSuspend is off")

		setSchedulerCorrectnessIdleSuspend(t, srv, true)
		assert.True(t, act.Detaches(wakeFalseReq), "wake:false detaches when IdleSuspend is on")
		assert.True(t, act.Detaches(wakeTrueReq), "wake:true detaches when IdleSuspend is on")
		assert.False(t, act.Detaches(noWakeReq), "NoWake suppresses detachment even when IdleSuspend is on")
		assert.False(t, act.Detaches(badPayloadReq), "malformed payload does not detach")
	})

	t.Run("shutdown abandonment records failed instead of stuck fired", func(t *testing.T) {
		origStopGrace := scheduledDetachedFireStopGrace
		origAbortGrace := scheduledDetachedFireAbortGrace
		scheduledDetachedFireStopGrace = 20 * time.Millisecond
		scheduledDetachedFireAbortGrace = 20 * time.Millisecond
		t.Cleanup(func() {
			scheduledDetachedFireStopGrace = origStopGrace
			scheduledDetachedFireAbortGrace = origAbortGrace
		})

		ctx := context.Background()
		srv, st := testServer(t)
		setSchedulerCorrectnessIdleSuspend(t, srv, true)

		projID := uuid.NewString()
		require.NoError(t, st.CreateProject(ctx, &store.Project{
			ID:   projID,
			Name: "sched-d3-proj",
			Slug: "sched-d3-" + projID[:8],
		}))

		attr, ceiling := seedSchedulerCorrectnessUser(t, st, projID)
		payloadBytes, err := json.Marshal(MessageEventPayload{
			AgentID: uuid.NewString(),
			Message: "auto-wake-test",
			Wake:    false,
		})
		require.NoError(t, err)
		evtID := uuid.NewString()
		evt := store.ScheduledEvent{
			ID:                   evtID,
			ProjectID:            projID,
			EventType:            "message",
			FireAt:               time.Now(),
			Payload:              string(payloadBytes),
			Status:               store.ScheduledEventPending,
			InitiatorAttribution: attr,
			AuthorityCeiling:     ceiling,
		}
		require.NoError(t, st.CreateScheduledEvent(ctx, &evt))

		realMsgAction := &messageAction{srv: srv}
		require.True(t, realMsgAction.Detaches(scheduledDetachesRequest(evt, "message")),
			"messageAction.Detaches must return true for wake:false when IdleSuspend is enabled")

		inWake := make(chan struct{})
		releaseWake := make(chan struct{})
		fireDone := make(chan struct{})
		defer func() {
			close(releaseWake)
			<-fireDone
		}()

		srv.RegisterAction(&schedulerCorrectnessAction{
			actionType: "message",
			detachesFn: realMsgAction.Detaches,
			fireFn: func(fctx context.Context, req hubfire.FireRequest) (hubfire.FireOutcome, error) {
				_, endTrack, admitted := req.Tracked.Admit(fctx)
				require.True(t, admitted)
				defer endTrack()
				close(inWake)
				<-releaseWake
				return hubfire.FireOutcome{}, errScheduledWakeShutdown
			},
		})

		sched := NewScheduler(st, slog.Default())
		sched.srv = srv
		go func() {
			defer close(fireDone)
			sched.fireEvent(ctx, evt, false)
		}()

		select {
		case <-inWake:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for auto-wake admission")
		}

		inFlight, err := st.GetScheduledEvent(ctx, evtID)
		require.NoError(t, err)
		assert.Equal(t, store.ScheduledEventFiring, inFlight.Status,
			"in-flight auto-wake event must be claimed in provisional 'firing' status")

		// Hub shuts down while auto-wake is still blocked (nothing delivered).
		srv.stopScheduledDetachedFires(ctx)

		got, err := st.GetScheduledEvent(ctx, evtID)
		require.NoError(t, err)
		assert.Equal(t, store.ScheduledEventFailed, got.Status,
			"shutdown abandonment must transition provisional 'firing' event to 'failed'")
		assert.Equal(t, errScheduledWakeShutdown.Error(), got.Error)
	})
}

// TestServerTeardown_DetachedOneShotWakeBoundedByGrace verifies R1 (ptone/scion#10591):
// Hub teardown runs scheduler.Stop() before stopScheduledDetachedFires(). Detached
// one-shot wake fires (both explicit wake:true and wake:false auto-wake under
// lifecycle.idle_suspend, via timer or expired recovery) must NOT be tracked in
// Scheduler.wg so Stop() does not block for the full wake budget ahead of
// stopScheduledDetachedFires() aborting/abandoning them.
func TestServerTeardown_DetachedOneShotWakeBoundedByGrace(t *testing.T) {
	cases := []struct {
		name        string
		idleSuspend bool
		wake        bool
		expired     bool
		ignoreAbort bool
	}{
		{
			name:        "wake:true one-shot timer fire",
			idleSuspend: false,
			wake:        true,
		},
		{
			name:        "wake:false auto-wake one-shot timer fire with idle_suspend on",
			idleSuspend: true,
			wake:        false,
		},
		{
			name:        "expired detached wake fire stuck past abort grace",
			idleSuspend: false,
			wake:        true,
			expired:     true,
			ignoreAbort: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			origStopGrace := scheduledDetachedFireStopGrace
			origAbortGrace := scheduledDetachedFireAbortGrace
			scheduledDetachedFireStopGrace = 40 * time.Millisecond
			scheduledDetachedFireAbortGrace = 40 * time.Millisecond
			t.Cleanup(func() {
				scheduledDetachedFireStopGrace = origStopGrace
				scheduledDetachedFireAbortGrace = origAbortGrace
			})

			ctx := context.Background()
			srv, st := testServer(t)
			setSchedulerCorrectnessIdleSuspend(t, srv, tc.idleSuspend)

			projID := uuid.NewString()
			require.NoError(t, st.CreateProject(ctx, &store.Project{
				ID:   projID,
				Name: "sched-r1-proj",
				Slug: "sched-r1-" + projID[:8],
			}))
			attr, ceiling := seedSchedulerCorrectnessUser(t, st, projID)

			payloadBytes, err := json.Marshal(MessageEventPayload{
				AgentID: uuid.NewString(),
				Message: "r1-teardown-bound",
				Wake:    tc.wake,
			})
			require.NoError(t, err)

			inWake := make(chan struct{})
			releaseStuck := make(chan struct{})
			fireReturned := make(chan struct{})
			t.Cleanup(func() {
				close(releaseStuck)
				select {
				case <-fireReturned:
				case <-time.After(2 * time.Second):
				}
			})

			realMsgAction := &messageAction{srv: srv}
			srv.RegisterAction(&schedulerCorrectnessAction{
				actionType: "message",
				detachesFn: realMsgAction.Detaches,
				fireFn: func(fctx context.Context, req hubfire.FireRequest) (hubfire.FireOutcome, error) {
					defer close(fireReturned)
					trackedCtx, endTrack, admitted := req.Tracked.Admit(fctx)
					require.True(t, admitted)
					defer endTrack()
					wakeCtx, cancelWake := req.Tracked.Detach(trackedCtx)
					defer cancelWake()
					close(inWake)
					if tc.ignoreAbort {
						// Simulate a broker launch that keeps its own detached
						// context and outlives both stop grace and abort grace.
						<-releaseStuck
						return hubfire.FireOutcome{}, errScheduledWakeShutdown
					}
					select {
					case <-wakeCtx.Done():
						return hubfire.FireOutcome{}, errScheduledWakeShutdown
					case <-time.After(5 * time.Second):
						return hubfire.FireOutcome{}, errors.New("wake budget expired without shutdown abort")
					}
				},
			})

			sched := NewScheduler(st, slog.Default())
			sched.srv = srv
			sched.MaxJitter = 0
			srv.mu.Lock()
			srv.scheduler = sched
			srv.mu.Unlock()

			evtID := uuid.NewString()
			fireAt := time.Now().Add(15 * time.Millisecond)
			if tc.expired {
				fireAt = time.Now().Add(-time.Minute)
			}
			evt := store.ScheduledEvent{
				ID:                   evtID,
				ProjectID:            projID,
				EventType:            "message",
				FireAt:               fireAt,
				Payload:              string(payloadBytes),
				Status:               store.ScheduledEventPending,
				InitiatorAttribution: attr,
				AuthorityCeiling:     ceiling,
			}

			schedCtx, schedCancel := context.WithCancel(ctx)
			defer schedCancel()
			if tc.expired {
				require.NoError(t, st.CreateScheduledEvent(ctx, &evt))
				sched.Start(schedCtx)
			} else {
				sched.Start(schedCtx)
				require.NoError(t, sched.ScheduleEvent(ctx, evt))
			}

			select {
			case <-inWake:
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for detached one-shot wake fire to enter wake path")
			}

			inFlight, err := st.GetScheduledEvent(ctx, evtID)
			require.NoError(t, err)
			assert.Equal(t, store.ScheduledEventFiring, inFlight.Status,
				"detached one-shot wake fire must be in provisional 'firing' status")

			// Run the real server teardown path (BeginShutdown -> CleanupResources,
			// which calls scheduler.Stop() before stopScheduledDetachedFires()).
			start := time.Now()
			srv.BeginShutdown()
			require.NoError(t, srv.CleanupResources(ctx))
			elapsed := time.Since(start)

			// Teardown must complete within a bounded window around
			// scheduledDetachedFireStopGrace + scheduledDetachedFireAbortGrace
			// (80ms total), nowhere near the 5s simulated wake budget.
			assert.Less(t, elapsed, 2*time.Second,
				"server teardown must not block in Scheduler.Stop() for the full wake budget")

			got, err := st.GetScheduledEvent(ctx, evtID)
			require.NoError(t, err)
			assert.Equal(t, store.ScheduledEventFailed, got.Status,
				"detached one-shot wake fire aborted/abandoned at shutdown must end 'failed'")
			assert.Equal(t, errScheduledWakeShutdown.Error(), got.Error)
		})
	}
}

// TestMessageActionDetaches_RecurringScheduleWithIdleSuspend verifies O1 (ptone/scion#10591):
// With lifecycle.idle_suspend enabled, recurring wake:false message schedules also
// take the detached off-evaluator path: the event row is created in provisional
// "firing" status and transitions to "fired" when delivery succeeds.
func TestMessageActionDetaches_RecurringScheduleWithIdleSuspend(t *testing.T) {
	ctx := context.Background()
	srv, st := testServer(t)
	setSchedulerCorrectnessIdleSuspend(t, srv, true)

	projID := uuid.NewString()
	require.NoError(t, st.CreateProject(ctx, &store.Project{
		ID:   projID,
		Name: "sched-o1-proj",
		Slug: "sched-o1-" + projID[:8],
	}))
	attr, ceiling := seedSchedulerCorrectnessUser(t, st, projID)

	agentID := uuid.NewString()
	require.NoError(t, st.CreateAgent(ctx, &store.Agent{
		ID:        agentID,
		Name:      "o1-target",
		Slug:      "o1-target-" + agentID[:8],
		ProjectID: projID,
		Phase:     "running",
	}))

	payloadBytes, err := json.Marshal(MessageEventPayload{
		AgentID: agentID,
		Message: "recurring-auto-wake",
		Wake:    false,
	})
	require.NoError(t, err)

	now := time.Now().UTC()
	nextRun := now.Add(-time.Minute)
	sched := store.Schedule{
		ID:                   uuid.NewString(),
		ProjectID:            projID,
		Name:                 "o1-recurring",
		CronExpr:             "*/5 * * * *",
		EventType:            "message",
		Payload:              string(payloadBytes),
		Status:               store.ScheduleStatusActive,
		NextRunAt:            &nextRun,
		CreatedAt:            now,
		InitiatorAttribution: attr,
		AuthorityCeiling:     ceiling,
	}
	require.NoError(t, st.CreateSchedule(ctx, &sched))

	inFire := make(chan string, 1)
	releaseFire := make(chan struct{})
	realMsgAction := &messageAction{srv: srv}
	srv.RegisterAction(&schedulerCorrectnessAction{
		actionType: "message",
		detachesFn: realMsgAction.Detaches,
		fireFn: func(_ context.Context, req hubfire.FireRequest) (hubfire.FireOutcome, error) {
			inFire <- req.Authority.FireID
			<-releaseFire
			return hubfire.FireOutcome{Status: hubfire.FireStatusFired}, nil
		},
	})

	// executeSchedule returns immediately because the fire runs off the evaluator
	// via scheduledDetachedFires.goTracked.
	srv.executeSchedule(ctx, sched, now)

	var evtID string
	select {
	case evtID = <-inFire:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for detached recurring schedule fire")
	}

	inFlight, err := st.GetScheduledEvent(ctx, evtID)
	require.NoError(t, err)
	assert.Equal(t, store.ScheduledEventFiring, inFlight.Status,
		"recurring wake:false message under idle_suspend must be created in provisional 'firing' status")

	close(releaseFire)

	require.Eventually(t, func() bool {
		got, gErr := st.GetScheduledEvent(ctx, evtID)
		return gErr == nil && got.Status == store.ScheduledEventFired && got.Error == ""
	}, 2*time.Second, 10*time.Millisecond)
}
