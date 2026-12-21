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

package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/durablequeue"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

type wakeRetryFixture struct {
	cs    *entadapter.CompositeStore
	queue *durablequeue.StoreQueue
	nowMu sync.Mutex
	now   time.Time
}

func newWakeRetryFixture(t *testing.T) *wakeRetryFixture {
	t.Helper()
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)
	f := &wakeRetryFixture{
		cs:  cs,
		now: time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC),
	}
	f.queue = durablequeue.NewQueue(cs, durablequeue.WithQueueClock(f.clock))
	return f
}

func (f *wakeRetryFixture) clock() time.Time {
	f.nowMu.Lock()
	defer f.nowMu.Unlock()
	return f.now
}

func (f *wakeRetryFixture) advance(d time.Duration) time.Time {
	f.nowMu.Lock()
	defer f.nowMu.Unlock()
	f.now = f.now.Add(d)
	return f.now
}

func (f *wakeRetryFixture) createFiringEvent(t *testing.T, projectID, scheduleID string) store.ScheduledEvent {
	t.Helper()
	now := f.clock()
	evt := store.ScheduledEvent{
		ID:         uuid.NewString(),
		ProjectID:  projectID,
		EventType:  "message",
		FireAt:     now,
		Payload:    `{"agentId":"target-1","message":"hello","wake":true}`,
		Status:     store.ScheduledEventFiring,
		FiredAt:    &now,
		CreatedBy:  "user-1",
		ScheduleID: scheduleID,
	}
	require.NoError(t, f.cs.CreateScheduledEvent(context.Background(), &evt))
	return evt
}

func (f *wakeRetryFixture) createSchedule(t *testing.T, projectID, name string) store.Schedule {
	t.Helper()
	sched := store.Schedule{
		ID:        uuid.NewString(),
		ProjectID: projectID,
		Name:      name,
		CronExpr:  "*/5 * * * *",
		EventType: "message",
		Payload:   `{"agentId":"target-1","message":"hello","wake":true}`,
		Status:    store.ScheduleStatusActive,
		CreatedBy: "user-1",
	}
	require.NoError(t, f.cs.CreateSchedule(context.Background(), &sched))
	return sched
}

func TestWakeRetry_DeferAndRetrySuccess(t *testing.T) {
	ctx := context.Background()
	f := newWakeRetryFixture(t)
	projectID := uuid.NewString()
	sched := f.createSchedule(t, projectID, "rec-retry-ok")
	evt := f.createFiringEvent(t, projectID, sched.ID)

	var gotExec principal.ExecutorContext
	var calls int
	mgr := NewWakeRetryManager(WakeRetryConfig{
		Store:      f.cs,
		Queue:      f.queue,
		QueueStore: f.cs,
		Now:        f.clock,
		ExecuteRetry: func(_ context.Context, e store.ScheduledEvent, s *store.Schedule, exec principal.ExecutorContext) hubfire.FireOutcome {
			calls++
			gotExec = exec
			assert.Equal(t, evt.ID, e.ID)
			require.NotNil(t, s)
			assert.Equal(t, sched.ID, s.ID)
			return hubfire.FireOutcome{Status: hubfire.FireStatusFired}
		},
	})
	drainer, err := mgr.NewDrainer()
	require.NoError(t, err)

	deferred, err := mgr.DeferEvent(ctx, evt, &hubfire.WakeDeferral{
		RuntimeBrokerID: "broker-1",
		Reason:          store.ScheduledEventFailureReasonBrokerCapacity,
		Error:           "failed to wake agent a: quota_exceeded: broker full",
	})
	require.NoError(t, err)
	require.True(t, deferred)

	got, err := f.cs.GetScheduledEvent(ctx, evt.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ScheduledEventWaiting, got.Status)
	assert.Equal(t, 0, got.RetryCount)
	assert.Equal(t, store.ScheduledEventFailureReasonBrokerCapacity, got.FailureReason)
	assert.Equal(t, "broker-1", got.WaitingBrokerID)
	require.NotNil(t, got.NextRetryAt)
	require.NotNil(t, got.RetryDeadlineAt)
	assert.Equal(t, 30*time.Second, got.NextRetryAt.Sub(f.clock()))
	assert.Equal(t, 30*time.Minute, got.RetryDeadlineAt.Sub(f.clock()))

	// Before 30s backoff elapses, nothing is claimed.
	res, err := drainer.DrainOnce(ctx)
	require.NoError(t, err)
	assert.Equal(t, 0, res.Claimed)
	assert.Equal(t, 0, calls)

	// Advance 30s -> drainer claims, fires, marks event fired & updates schedule stats.
	f.advance(30 * time.Second)
	res, err = drainer.DrainOnce(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, res.Claimed)
	assert.Equal(t, 1, res.Done)
	assert.Equal(t, 1, calls)
	assert.Equal(t, ExecutorKindSchedulerRetry, gotExec.Kind)
	assert.Equal(t, ExecutorIDPrefixEvent+evt.ID, gotExec.ID)

	got, err = f.cs.GetScheduledEvent(ctx, evt.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ScheduledEventFired, got.Status)
	assert.Nil(t, got.NextRetryAt)
	assert.Empty(t, got.WaitingBrokerID)
	assert.Empty(t, got.FailureReason)
	assert.Empty(t, got.Error)

	gotSched, err := f.cs.GetSchedule(ctx, sched.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, gotSched.RunCount)
	assert.Equal(t, 0, gotSched.ErrorCount)
	assert.Equal(t, store.ScheduleRunSuccess, gotSched.LastRunStatus)
}

func TestWakeRetry_BackoffAndDeadlineExhaustion(t *testing.T) {
	ctx := context.Background()
	f := newWakeRetryFixture(t)
	projectID := uuid.NewString()
	sched := f.createSchedule(t, projectID, "rec-exhaust")
	evt := f.createFiringEvent(t, projectID, sched.ID)

	var exhaustedCount int
	var exhaustedReason string
	mgr := NewWakeRetryManager(WakeRetryConfig{
		Store:      f.cs,
		Queue:      f.queue,
		QueueStore: f.cs,
		Now:        f.clock,
		ExecuteRetry: func(_ context.Context, _ store.ScheduledEvent, _ *store.Schedule, _ principal.ExecutorContext) hubfire.FireOutcome {
			return hubfire.FireOutcome{
				Status: hubfire.FireStatusWaiting,
				Error:  "failed to wake agent a: quota_exceeded: still full",
				Deferral: &hubfire.WakeDeferral{
					RuntimeBrokerID: "broker-1",
					Reason:          store.ScheduledEventFailureReasonBrokerCapacity,
					Error:           "failed to wake agent a: quota_exceeded: still full",
				},
			}
		},
		OnCapacityExhausted: func(_ context.Context, e store.ScheduledEvent, s *store.Schedule, reason string) {
			exhaustedCount++
			exhaustedReason = reason
			assert.Equal(t, evt.ID, e.ID)
			require.NotNil(t, s)
			assert.Equal(t, sched.ID, s.ID)
		},
	})
	drainer, err := mgr.NewDrainer()
	require.NoError(t, err)

	deferred, err := mgr.DeferEvent(ctx, evt, &hubfire.WakeDeferral{
		RuntimeBrokerID: "broker-1",
		Reason:          store.ScheduledEventFailureReasonBrokerCapacity,
		Error:           "failed to wake agent a: quota_exceeded: full",
	})
	require.NoError(t, err)
	require.True(t, deferred)

	// Step through backoff until the 30m deadline is reached.
	for i := 0; i < 20; i++ {
		cur, err := f.cs.GetScheduledEvent(ctx, evt.ID)
		require.NoError(t, err)
		if cur.Status != store.ScheduledEventWaiting {
			break
		}
		require.NotNil(t, cur.NextRetryAt)
		if cur.NextRetryAt.After(f.clock()) {
			f.advance(cur.NextRetryAt.Sub(f.clock()))
		}
		_, err = drainer.DrainOnce(ctx)
		require.NoError(t, err)
	}

	got, err := f.cs.GetScheduledEvent(ctx, evt.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ScheduledEventFailed, got.Status)
	assert.Equal(t, store.ScheduledEventFailureReasonBrokerCapacity, got.FailureReason)
	assert.Contains(t, got.Error, "scheduled wake failed after")
	assert.Nil(t, got.NextRetryAt)
	assert.Empty(t, got.WaitingBrokerID)
	assert.GreaterOrEqual(t, got.RetryCount, 5)
	assert.Equal(t, 1, exhaustedCount)
	assert.Equal(t, store.ScheduledEventFailureReasonBrokerCapacity, exhaustedReason)

	gotSched, err := f.cs.GetSchedule(ctx, sched.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, gotSched.RunCount)
	assert.Equal(t, 1, gotSched.ErrorCount)
	assert.Equal(t, store.ScheduleRunError, gotSched.LastRunStatus)
}

func TestWakeRetry_OnDropFinalizesAndNotifies(t *testing.T) {
	ctx := context.Background()
	f := newWakeRetryFixture(t)
	projectID := uuid.NewString()
	sched := f.createSchedule(t, projectID, "rec-drop")
	evt := f.createFiringEvent(t, projectID, sched.ID)

	var exhaustedCount int
	mgr := NewWakeRetryManager(WakeRetryConfig{
		Store:      f.cs,
		Queue:      f.queue,
		QueueStore: f.cs,
		Now:        f.clock,
		MaxAge:     2 * time.Hour,
		ExecuteRetry: func(_ context.Context, _ store.ScheduledEvent, _ *store.Schedule, _ principal.ExecutorContext) hubfire.FireOutcome {
			t.Fatal("fireAction should not run for age-dropped item")
			return hubfire.FireOutcome{}
		},
		OnCapacityExhausted: func(_ context.Context, e store.ScheduledEvent, _ *store.Schedule, reason string) {
			exhaustedCount++
			assert.Equal(t, evt.ID, e.ID)
			assert.Equal(t, store.ScheduledEventFailureReasonBrokerCapacity, reason)
		},
	})
	drainer, err := mgr.NewDrainer()
	require.NoError(t, err)

	deferred, err := mgr.DeferEvent(ctx, evt, &hubfire.WakeDeferral{
		RuntimeBrokerID: "broker-1",
		Reason:          store.ScheduledEventFailureReasonBrokerCapacity,
		Error:           "full",
	})
	require.NoError(t, err)
	require.True(t, deferred)

	// Advance past MaxAge (2h) so maintenance trims the item and calls OnDrop.
	f.advance(3 * time.Hour)
	res, err := drainer.DrainOnce(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, res.Dropped)
	assert.Equal(t, 1, exhaustedCount)

	got, err := f.cs.GetScheduledEvent(ctx, evt.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ScheduledEventFailed, got.Status)
	assert.Equal(t, store.ScheduledEventFailureReasonBrokerCapacity, got.FailureReason)
	assert.Equal(t, ErrWakeRetryDroppedByQueueLimits, got.Error)
}

func TestWakeRetry_LiveReauthRefusalAndNonCapacityFailure(t *testing.T) {
	ctx := context.Background()
	f := newWakeRetryFixture(t)
	projectID := uuid.NewString()

	for _, tc := range []struct {
		name   string
		status hubfire.FireStatus
		errMsg string
	}{
		{name: "live reauth refusal", status: hubfire.FireStatusRefused, errMsg: "authority revoked"},
		{name: "non-capacity error", status: hubfire.FireStatusFailed, errMsg: "target deleted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			evt := f.createFiringEvent(t, projectID, "")
			exhausted := 0
			mgr := NewWakeRetryManager(WakeRetryConfig{
				Store:      f.cs,
				Queue:      f.queue,
				QueueStore: f.cs,
				Now:        f.clock,
				ExecuteRetry: func(_ context.Context, _ store.ScheduledEvent, _ *store.Schedule, _ principal.ExecutorContext) hubfire.FireOutcome {
					return hubfire.FireOutcome{Status: tc.status, Error: tc.errMsg}
				},
				OnCapacityExhausted: func(_ context.Context, _ store.ScheduledEvent, _ *store.Schedule, _ string) {
					exhausted++
				},
			})
			drainer, err := mgr.NewDrainer()
			require.NoError(t, err)

			deferred, err := mgr.DeferEvent(ctx, evt, &hubfire.WakeDeferral{
				RuntimeBrokerID: "broker-1",
				Reason:          store.ScheduledEventFailureReasonBrokerCapacity,
				Error:           "full",
			})
			require.NoError(t, err)
			require.True(t, deferred)

			f.advance(30 * time.Second)
			res, err := drainer.DrainOnce(ctx)
			require.NoError(t, err)
			assert.Equal(t, 1, res.Done)
			assert.Equal(t, 0, exhausted)

			got, err := f.cs.GetScheduledEvent(ctx, evt.ID)
			require.NoError(t, err)
			assert.Equal(t, store.ScheduledEventFailed, got.Status)
			assert.Empty(t, got.FailureReason)
			assert.Equal(t, tc.errMsg, got.Error)
		})
	}
}

func TestWakeRetry_PausedOrDeletedScheduleCancels(t *testing.T) {
	ctx := context.Background()
	f := newWakeRetryFixture(t)
	projectID := uuid.NewString()

	schedPaused := f.createSchedule(t, projectID, "sched-paused")
	evtPaused := f.createFiringEvent(t, projectID, schedPaused.ID)

	schedDeleted := f.createSchedule(t, projectID, "sched-deleted")
	evtDeleted := f.createFiringEvent(t, projectID, schedDeleted.ID)

	exhausted := 0
	fired := 0
	mgr := NewWakeRetryManager(WakeRetryConfig{
		Store:      f.cs,
		Queue:      f.queue,
		QueueStore: f.cs,
		Now:        f.clock,
		ExecuteRetry: func(_ context.Context, _ store.ScheduledEvent, _ *store.Schedule, _ principal.ExecutorContext) hubfire.FireOutcome {
			fired++
			return hubfire.FireOutcome{Status: hubfire.FireStatusFired}
		},
		OnCapacityExhausted: func(_ context.Context, _ store.ScheduledEvent, _ *store.Schedule, _ string) {
			exhausted++
		},
	})
	drainer, err := mgr.NewDrainer()
	require.NoError(t, err)

	_, err = mgr.DeferEvent(ctx, evtPaused, &hubfire.WakeDeferral{RuntimeBrokerID: "broker-1", Error: "full"})
	require.NoError(t, err)
	_, err = mgr.DeferEvent(ctx, evtDeleted, &hubfire.WakeDeferral{RuntimeBrokerID: "broker-1", Error: "full"})
	require.NoError(t, err)

	require.NoError(t, f.cs.UpdateScheduleStatus(ctx, schedPaused.ID, store.ScheduleStatusPaused, ""))
	require.NoError(t, f.cs.DeleteSchedule(ctx, schedDeleted.ID))

	f.advance(30 * time.Second)
	res, err := drainer.DrainOnce(ctx)
	require.NoError(t, err)
	assert.Equal(t, 2, res.Done)
	assert.Equal(t, 0, fired)
	assert.Equal(t, 0, exhausted)

	gotP, err := f.cs.GetScheduledEvent(ctx, evtPaused.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ScheduledEventCancelled, gotP.Status)
	assert.Equal(t, ErrWakeRetrySchedulePausedOrDeleted, gotP.Error)

	gotD, err := f.cs.GetScheduledEvent(ctx, evtDeleted.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ScheduledEventCancelled, gotD.Status)
}

func TestWakeRetry_CreatorGoneCancels(t *testing.T) {
	ctx := context.Background()
	f := newWakeRetryFixture(t)
	projectID := uuid.NewString()
	evt := f.createFiringEvent(t, projectID, "")

	fired := 0
	mgr := NewWakeRetryManager(WakeRetryConfig{
		Store:      f.cs,
		Queue:      f.queue,
		QueueStore: f.cs,
		Now:        f.clock,
		CancelIfCreatorGone: func(ctx context.Context, e store.ScheduledEvent) bool {
			require.NoError(t, f.cs.CancelScheduledEventWithReason(ctx, e.ID, "creator_deleted"))
			return true
		},
		ExecuteRetry: func(_ context.Context, _ store.ScheduledEvent, _ *store.Schedule, _ principal.ExecutorContext) hubfire.FireOutcome {
			fired++
			return hubfire.FireOutcome{Status: hubfire.FireStatusFired}
		},
	})
	drainer, err := mgr.NewDrainer()
	require.NoError(t, err)

	_, err = mgr.DeferEvent(ctx, evt, &hubfire.WakeDeferral{RuntimeBrokerID: "broker-1", Error: "full"})
	require.NoError(t, err)

	f.advance(30 * time.Second)
	res, err := drainer.DrainOnce(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, res.Done)
	assert.Equal(t, 0, fired)

	got, err := f.cs.GetScheduledEvent(ctx, evt.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ScheduledEventCancelled, got.Status)
	assert.Equal(t, "creator_deleted", got.Error)
}

func TestWakeRetry_RecurringSuperseding(t *testing.T) {
	ctx := context.Background()
	f := newWakeRetryFixture(t)
	projectID := uuid.NewString()
	sched := f.createSchedule(t, projectID, "rec-supersede")
	evt := f.createFiringEvent(t, projectID, sched.ID)

	var notifiedReasons []string
	fired := 0
	mgr := NewWakeRetryManager(WakeRetryConfig{
		Store:      f.cs,
		Queue:      f.queue,
		QueueStore: f.cs,
		Now:        f.clock,
		ExecuteRetry: func(_ context.Context, _ store.ScheduledEvent, _ *store.Schedule, _ principal.ExecutorContext) hubfire.FireOutcome {
			fired++
			return hubfire.FireOutcome{Status: hubfire.FireStatusFired}
		},
		OnCapacityExhausted: func(_ context.Context, e store.ScheduledEvent, _ *store.Schedule, reason string) {
			assert.Equal(t, evt.ID, e.ID)
			notifiedReasons = append(notifiedReasons, reason)
		},
	})
	drainer, err := mgr.NewDrainer()
	require.NoError(t, err)

	_, err = mgr.DeferEvent(ctx, evt, &hubfire.WakeDeferral{RuntimeBrokerID: "broker-1", Error: "full"})
	require.NoError(t, err)

	// Next recurring tick supersedes the waiting occurrence.
	mgr.SupersedeForSchedule(ctx, sched, f.clock().Add(5*time.Minute))
	assert.Equal(t, []string{store.ScheduledEventFailureReasonSuperseded}, notifiedReasons)

	got, err := f.cs.GetScheduledEvent(ctx, evt.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ScheduledEventExpired, got.Status)
	assert.Equal(t, store.ScheduledEventFailureReasonSuperseded, got.FailureReason)

	// Drainer claims the stale queue item and acknowledges it without firing.
	f.advance(30 * time.Second)
	res, err := drainer.DrainOnce(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, res.Done)
	assert.Equal(t, 0, fired)
}

func TestWakeRetry_SlotFreedNudge(t *testing.T) {
	ctx := context.Background()
	f := newWakeRetryFixture(t)
	projectID := uuid.NewString()
	evtA := f.createFiringEvent(t, projectID, "")
	evtB := f.createFiringEvent(t, projectID, "")

	var firedIDs []string
	mgr := NewWakeRetryManager(WakeRetryConfig{
		Store:      f.cs,
		Queue:      f.queue,
		QueueStore: f.cs,
		Now:        f.clock,
		ExecuteRetry: func(_ context.Context, e store.ScheduledEvent, _ *store.Schedule, _ principal.ExecutorContext) hubfire.FireOutcome {
			firedIDs = append(firedIDs, e.ID)
			return hubfire.FireOutcome{Status: hubfire.FireStatusFired}
		},
	})
	drainer, err := mgr.NewDrainer()
	require.NoError(t, err)

	_, err = mgr.DeferEvent(ctx, evtA, &hubfire.WakeDeferral{RuntimeBrokerID: "broker-A", Error: "full"})
	require.NoError(t, err)
	_, err = mgr.DeferEvent(ctx, evtB, &hubfire.WakeDeferral{RuntimeBrokerID: "broker-B", Error: "full"})
	require.NoError(t, err)

	// Only 1 second has elapsed (well before 30s backoff). Nudge broker-A only.
	f.advance(1 * time.Second)
	n, err := mgr.NudgeForBrokerSync(ctx, "broker-A")
	require.NoError(t, err)
	assert.Equal(t, 1, n)

	res, err := drainer.DrainOnce(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, res.Done)
	assert.Equal(t, []string{evtA.ID}, firedIDs)

	gotA, err := f.cs.GetScheduledEvent(ctx, evtA.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ScheduledEventFired, gotA.Status)

	gotB, err := f.cs.GetScheduledEvent(ctx, evtB.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ScheduledEventWaiting, gotB.Status)
}

func TestWakeRetryManager_FinalAttemptDeadlineClamp(t *testing.T) {
	ctx := context.Background()
	f := newWakeRetryFixture(t)
	evt := f.createFiringEvent(t, uuid.NewString(), "")

	var attempts int
	var exhaustedReason string
	mgr := NewWakeRetryManager(WakeRetryConfig{
		Store:      f.cs,
		Queue:      f.queue,
		QueueStore: f.cs,
		Now:        f.clock,
		ExecuteRetry: func(_ context.Context, _ store.ScheduledEvent, _ *store.Schedule, _ principal.ExecutorContext) hubfire.FireOutcome {
			attempts++
			return hubfire.FireOutcome{
				Status:   hubfire.FireStatusWaiting,
				Deferral: &hubfire.WakeDeferral{RuntimeBrokerID: "broker-1", Error: "still full"},
			}
		},
		OnCapacityExhausted: func(_ context.Context, _ store.ScheduledEvent, _ *store.Schedule, reason string) {
			exhaustedReason = reason
		},
	})
	drainer, err := mgr.NewDrainer()
	require.NoError(t, err)

	_, err = mgr.DeferEvent(ctx, evt, &hubfire.WakeDeferral{RuntimeBrokerID: "broker-1", Error: "full"})
	require.NoError(t, err)

	deferred, err := f.cs.GetScheduledEvent(ctx, evt.ID)
	require.NoError(t, err)
	require.NotNil(t, deferred.RetryDeadlineAt)
	deadline := *deferred.RetryDeadlineAt

	// Advance to 20s before RetryDeadlineAt: next backoff (60s) exceeds deadline,
	// but >= WakeRetryFinalClampMin (10s) remains so NextRetryAt clamps to deadline.
	f.advance(WakeRetryWindow - 20*time.Second)
	res, err := drainer.DrainOnce(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, res.Claimed)
	assert.Equal(t, 0, res.Done)
	assert.Empty(t, exhaustedReason)

	clamped, err := f.cs.GetScheduledEvent(ctx, evt.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ScheduledEventWaiting, clamped.Status)
	assert.Equal(t, 1, clamped.RetryCount)
	require.NotNil(t, clamped.NextRetryAt)
	assert.True(t, clamped.NextRetryAt.Equal(deadline), "expected NextRetryAt %v to clamp to deadline %v", *clamped.NextRetryAt, deadline)

	// Advance to the clamped final attempt at RetryDeadlineAt; still full -> exhausts.
	f.advance(20 * time.Second)
	res, err = drainer.DrainOnce(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, res.Done)
	assert.Equal(t, store.ScheduledEventFailureReasonBrokerCapacity, exhaustedReason)

	final, err := f.cs.GetScheduledEvent(ctx, evt.ID)
	require.NoError(t, err)
	assert.Equal(t, 2, attempts)
	assert.Equal(t, store.ScheduledEventFailed, final.Status)
	assert.Contains(t, final.Error, "after 2 retries over 30m")
}

func TestWakeRetryManager_NudgeForBrokerTrailingEdgeCoalescing(t *testing.T) {
	ctx := context.Background()
	f := newWakeRetryFixture(t)
	evt := f.createFiringEvent(t, uuid.NewString(), "")

	var fired int
	mgr := NewWakeRetryManager(WakeRetryConfig{
		Store:         f.cs,
		Queue:         f.queue,
		QueueStore:    f.cs,
		Now:           f.clock,
		NudgeDebounce: 40 * time.Millisecond,
		ExecuteRetry: func(_ context.Context, _ store.ScheduledEvent, _ *store.Schedule, _ principal.ExecutorContext) hubfire.FireOutcome {
			fired++
			return hubfire.FireOutcome{Status: hubfire.FireStatusFired}
		},
	})
	defer mgr.Stop()
	drainer, err := mgr.NewDrainer()
	require.NoError(t, err)

	// Leading-edge nudge fires while no event is waiting yet.
	mgr.NudgeForBroker(ctx, "broker-A")

	// Event parks between the first and second rapid release (backoff = 30s).
	_, err = mgr.DeferEvent(ctx, evt, &hubfire.WakeDeferral{RuntimeBrokerID: "broker-A", Error: "full"})
	require.NoError(t, err)

	// Second release within the 40ms debounce window schedules a trailing-edge nudge.
	mgr.NudgeForBroker(ctx, "broker-A")
	mgr.NudgeForBroker(ctx, "broker-A")

	// Without advancing the fake clock past the 30s backoff, the trailing nudge
	// must pull not_before forward so DrainOnce claims and completes the event.
	require.Eventually(t, func() bool {
		res, derr := drainer.DrainOnce(ctx)
		return derr == nil && res.Done == 1
	}, 3*time.Second, 20*time.Millisecond)
	assert.Equal(t, 1, fired)

	got, err := f.cs.GetScheduledEvent(ctx, evt.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ScheduledEventFired, got.Status)
}

func TestWakeRetry_PayloadRedactsSecrets(t *testing.T) {
	b, err := json.Marshal(WakeRetryQueuePayload{Version: WakeRetryQueuePayloadVersion, EventID: "evt-123"})
	require.NoError(t, err)
	assert.JSONEq(t, `{"v":1,"event_id":"evt-123"}`, string(b))
}

type failCompleteWaitingStore struct {
	store.Store
	mu          sync.Mutex
	failOnce    bool
	failErr     error
	failedCalls int
}

func (s *failCompleteWaitingStore) CompleteWaitingScheduledEvent(
	ctx context.Context,
	id string,
	status string,
	firedAt time.Time,
	failureReason string,
	errMsg string,
	scheduleID string,
	ranAt time.Time,
) (bool, error) {
	s.mu.Lock()
	if s.failOnce {
		s.failOnce = false
		s.failedCalls++
		err := s.failErr
		s.mu.Unlock()
		return false, err
	}
	s.mu.Unlock()
	return s.Store.CompleteWaitingScheduledEvent(ctx, id, status, firedAt, failureReason, errMsg, scheduleID, ranAt)
}

func TestWakeRetry_CancelErrorRetriesInsteadOfStrandingWaiting(t *testing.T) {
	for _, tc := range []struct {
		name         string
		deleteParent bool
	}{
		{name: "missing parent schedule transient cancel error", deleteParent: true},
		{name: "paused parent schedule transient cancel error", deleteParent: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			f := newWakeRetryFixture(t)
			projectID := uuid.NewString()
			sched := f.createSchedule(t, projectID, "cancel-err-"+tc.name)
			evt := f.createFiringEvent(t, projectID, sched.ID)

			faultStore := &failCompleteWaitingStore{
				Store:    f.cs,
				failOnce: true,
				failErr:  errors.New("transient db write error"),
			}

			fired := 0
			mgr := NewWakeRetryManager(WakeRetryConfig{
				Store:      faultStore,
				Queue:      f.queue,
				QueueStore: f.cs,
				Now:        f.clock,
				ExecuteRetry: func(_ context.Context, _ store.ScheduledEvent, _ *store.Schedule, _ principal.ExecutorContext) hubfire.FireOutcome {
					fired++
					return hubfire.FireOutcome{Status: hubfire.FireStatusFired}
				},
			})

			_, err := mgr.DeferEvent(ctx, evt, &hubfire.WakeDeferral{RuntimeBrokerID: "broker-1", Error: "full"})
			require.NoError(t, err)

			if tc.deleteParent {
				require.NoError(t, f.cs.DeleteSchedule(ctx, sched.ID))
			} else {
				require.NoError(t, f.cs.UpdateScheduleStatus(ctx, sched.ID, store.ScheduleStatusPaused, ""))
			}

			payloadBytes, err := json.Marshal(WakeRetryQueuePayload{
				Version: WakeRetryQueuePayloadVersion,
				EventID: evt.ID,
			})
			require.NoError(t, err)
			item := durablequeue.Item{
				Kind:      WakeRetryQueueKind,
				DedupKey:  WakeRetryDedupPrefix + evt.ID,
				ProjectID: projectID,
				Payload:   payloadBytes,
			}

			// First HandleItem hits transient CompleteWaitingScheduledEvent error -> must return retryable Err (not Done).
			res := mgr.HandleItem(ctx, item, nil)
			assert.False(t, res.Done, "transient cancel error must not acknowledge item")
			assert.False(t, res.Permanent, "transient cancel error must be retryable")
			require.Error(t, res.Err)
			assert.Equal(t, 1, faultStore.failedCalls)
			assert.Equal(t, 0, fired)

			// Row is still waiting after the transient failure.
			stillWaiting, err := f.cs.GetScheduledEvent(ctx, evt.ID)
			require.NoError(t, err)
			assert.Equal(t, store.ScheduledEventWaiting, stillWaiting.Status)

			// Second HandleItem succeeds and cancels the waiting row cleanly.
			res = mgr.HandleItem(ctx, item, nil)
			assert.True(t, res.Done)
			assert.NoError(t, res.Err)
			assert.Equal(t, 0, fired)

			cancelled, err := f.cs.GetScheduledEvent(ctx, evt.ID)
			require.NoError(t, err)
			assert.Equal(t, store.ScheduledEventCancelled, cancelled.Status)
			assert.Equal(t, ErrWakeRetrySchedulePausedOrDeleted, cancelled.Error)
		})
	}
}

func TestWakeRetry_ManualRunNowOnPausedScheduleFiresOnRetry(t *testing.T) {
	ctx := context.Background()
	f := newWakeRetryFixture(t)
	projectID := uuid.NewString()
	sched := f.createSchedule(t, projectID, "paused-manual-run")
	require.NoError(t, f.cs.UpdateScheduleStatus(ctx, sched.ID, store.ScheduleStatusPaused, ""))

	now := f.clock()
	evt := store.ScheduledEvent{
		ID:         uuid.NewString(),
		ProjectID:  projectID,
		EventType:  "message",
		FireAt:     now,
		Payload:    `{"agentId":"target-1","message":"manual hello","wake":true}`,
		Status:     store.ScheduledEventFiring,
		FiredAt:    &now,
		CreatedBy:  "user-1",
		ScheduleID: sched.ID,
		Manual:     true,
	}
	require.NoError(t, f.cs.CreateScheduledEvent(ctx, &evt))

	fired := 0
	mgr := NewWakeRetryManager(WakeRetryConfig{
		Store:      f.cs,
		Queue:      f.queue,
		QueueStore: f.cs,
		Now:        f.clock,
		ExecuteRetry: func(_ context.Context, e store.ScheduledEvent, s *store.Schedule, _ principal.ExecutorContext) hubfire.FireOutcome {
			fired++
			assert.Equal(t, evt.ID, e.ID)
			require.NotNil(t, s)
			assert.Equal(t, sched.ID, s.ID)
			return hubfire.FireOutcome{Status: hubfire.FireStatusFired}
		},
	})
	drainer, err := mgr.NewDrainer()
	require.NoError(t, err)

	deferred, err := mgr.DeferEvent(ctx, evt, &hubfire.WakeDeferral{RuntimeBrokerID: "broker-1", Error: "full"})
	require.NoError(t, err)
	require.True(t, deferred)

	f.advance(30 * time.Second)
	res, err := drainer.DrainOnce(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, res.Done)
	assert.Equal(t, 1, fired)

	got, err := f.cs.GetScheduledEvent(ctx, evt.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ScheduledEventFired, got.Status)
}

func TestWakeRetry_ManualRunNowOnDeletedScheduleStillCancels(t *testing.T) {
	ctx := context.Background()
	f := newWakeRetryFixture(t)
	projectID := uuid.NewString()
	sched := f.createSchedule(t, projectID, "deleted-manual-run")

	now := f.clock()
	evt := store.ScheduledEvent{
		ID:         uuid.NewString(),
		ProjectID:  projectID,
		EventType:  "message",
		FireAt:     now,
		Payload:    `{"agentId":"target-1","message":"manual hello","wake":true}`,
		Status:     store.ScheduledEventFiring,
		FiredAt:    &now,
		CreatedBy:  "user-1",
		ScheduleID: sched.ID,
		Manual:     true,
	}
	require.NoError(t, f.cs.CreateScheduledEvent(ctx, &evt))

	fired := 0
	mgr := NewWakeRetryManager(WakeRetryConfig{
		Store:      f.cs,
		Queue:      f.queue,
		QueueStore: f.cs,
		Now:        f.clock,
		ExecuteRetry: func(_ context.Context, _ store.ScheduledEvent, _ *store.Schedule, _ principal.ExecutorContext) hubfire.FireOutcome {
			fired++
			return hubfire.FireOutcome{Status: hubfire.FireStatusFired}
		},
	})
	drainer, err := mgr.NewDrainer()
	require.NoError(t, err)

	_, err = mgr.DeferEvent(ctx, evt, &hubfire.WakeDeferral{RuntimeBrokerID: "broker-1", Error: "full"})
	require.NoError(t, err)

	require.NoError(t, f.cs.DeleteSchedule(ctx, sched.ID))

	f.advance(30 * time.Second)
	res, err := drainer.DrainOnce(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, res.Done)
	assert.Equal(t, 0, fired)

	got, err := f.cs.GetScheduledEvent(ctx, evt.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ScheduledEventCancelled, got.Status)
}

func TestWakeRetryManager_DetachedExecCompletion(t *testing.T) {
	ctx := context.Background()
	f := newWakeRetryFixture(t)
	projectID := uuid.NewString()

	t.Run("detached fired invokes AfterRecord without failing on already-fired event", func(t *testing.T) {
		evt := f.createFiringEvent(t, projectID, "")
		evt.EventType = "exec"

		afterCalled := false
		mgr := NewWakeRetryManager(WakeRetryConfig{
			Store:      f.cs,
			Queue:      f.queue,
			QueueStore: f.cs,
			Now:        f.clock,
			ExecuteRetry: func(execCtx context.Context, retryEvt store.ScheduledEvent, _ *store.Schedule, exec principal.ExecutorContext) hubfire.FireOutcome {
				assert.Equal(t, ExecutorKindSchedulerRetry, exec.Kind)
				// Simulate CreateScheduledExecRun atomically transitioning waiting -> fired.
				run := &store.ScheduledExecRun{
					EventID:                 retryEvt.ID,
					ProjectID:               retryEvt.ProjectID,
					TargetAgentID:           uuid.NewString(),
					InitiatorPrincipalKind:  "user",
					InitiatorPrincipalID:    "user-1",
					InitiatorCredentialKind: "session",
					AuthorizationRevision:   1,
					ExecutorKind:            exec.Kind,
					ExecutorID:              exec.ID,
					CommandSHA256:           "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
					Argc:                    1,
					TimeoutSeconds:          60,
					StartedAt:               f.clock(),
					NotAfter:                f.clock().Add(time.Minute),
					LeaseUntil:              f.clock().Add(3 * time.Minute),
					Runtime:                 "docker",
					LaunchID:                "launch-post-wake",
				}
				require.NoError(t, f.cs.CreateScheduledExecRun(execCtx, run))
				return hubfire.FireOutcome{
					Status:      hubfire.FireStatusFired,
					Detached:    true,
					AfterRecord: func(context.Context) { afterCalled = true },
				}
			},
		})
		drainer, err := mgr.NewDrainer()
		require.NoError(t, err)

		deferred, err := mgr.DeferEvent(ctx, evt, &hubfire.WakeDeferral{RuntimeBrokerID: "broker-1", Error: "full"})
		require.NoError(t, err)
		require.True(t, deferred)

		f.advance(30 * time.Second)
		res, err := drainer.DrainOnce(ctx)
		require.NoError(t, err)
		assert.Equal(t, 1, res.Done)
		assert.True(t, afterCalled, "AfterRecord must be invoked for detached exec admission")

		got, err := f.cs.GetScheduledEvent(ctx, evt.ID)
		require.NoError(t, err)
		assert.Equal(t, store.ScheduledEventFired, got.Status)
		assert.Nil(t, got.NextRetryAt)
		assert.Empty(t, got.WaitingBrokerID)
	})

	t.Run("detached skipped and failed return Done without overwriting event", func(t *testing.T) {
		for _, status := range []hubfire.FireStatus{hubfire.FireStatusSkipped, hubfire.FireStatusFailed} {
			evt := f.createFiringEvent(t, projectID, "")
			mgr := NewWakeRetryManager(WakeRetryConfig{
				Store:      f.cs,
				Queue:      f.queue,
				QueueStore: f.cs,
				Now:        f.clock,
				ExecuteRetry: func(_ context.Context, _ store.ScheduledEvent, _ *store.Schedule, _ principal.ExecutorContext) hubfire.FireOutcome {
					return hubfire.FireOutcome{
						Status:   status,
						Error:    "already recorded",
						Detached: true,
					}
				},
			})
			drainer, err := mgr.NewDrainer()
			require.NoError(t, err)

			deferred, err := mgr.DeferEvent(ctx, evt, &hubfire.WakeDeferral{RuntimeBrokerID: "broker-1", Error: "full"})
			require.NoError(t, err)
			require.True(t, deferred)

			f.advance(30 * time.Second)
			res, err := drainer.DrainOnce(ctx)
			require.NoError(t, err)
			assert.Equal(t, 1, res.Done)
		}
	})
}
