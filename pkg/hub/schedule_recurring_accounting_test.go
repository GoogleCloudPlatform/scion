//go:build !no_sqlite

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

package hub

import (
	"context"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type recurringAccountingFakeAction struct {
	actionType string
	fireFn     func(ctx context.Context, req hubfire.FireRequest) (hubfire.FireOutcome, error)
}

func (a *recurringAccountingFakeAction) Type() string { return a.actionType }
func (a *recurringAccountingFakeAction) Validate(_ context.Context, _ Identity, _, p string) (string, error) {
	return p, nil
}
func (a *recurringAccountingFakeAction) Permission() string { return "agent.message" }
func (a *recurringAccountingFakeAction) Authorize(_ context.Context, _ hubfire.FireRequest, _ FireAuthority, _ Identity) (FireAuthorized, *FireRefusal, error) {
	return struct{}{}, nil, nil
}
func (a *recurringAccountingFakeAction) Fire(ctx context.Context, req hubfire.FireRequest, _ FireAuthorized) (hubfire.FireOutcome, error) {
	return a.fireFn(ctx, req)
}
func (a *recurringAccountingFakeAction) Detaches(_ hubfire.FireRequest) bool { return false }

func seedRecurringAccountingAuthority(t *testing.T, st store.Store, projectID string) (store.InitiatorAttribution, store.EffectCeiling) {
	t.Helper()
	ctx := context.Background()
	uid := uuid.NewString()
	u := &store.User{
		ID:          uid,
		Email:       "sched-acct-" + uid[:8] + "@example.test",
		DisplayName: "sched-acct-" + uid[:8],
		Role:        store.UserRoleMember,
		Status:      "active",
		Created:     time.Now(),
	}
	require.NoError(t, st.CreateUser(ctx, u))
	ensureHubMembership(ctx, st, u.ID)
	rd, err := st.CreateRoleDefinition(ctx, &store.RoleDefinition{
		Name:        "sched-acct-role-" + uid[:8],
		Description: "Recurring schedule accounting test role",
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

// TestRecurringSchedule_PostDeliveryCtxCancelPersistsAndNoReplayOnRestart
// verifies D4 (ptone/scion#10592): cancelling the evaluator tick context right
// after a non-detached recurring delivery must still persist the event as
// "fired", advance next_run_at, record the run on the schedule, and never leave
// a "pending" row for loadPersistedTimers to replay on restart.
func TestRecurringSchedule_PostDeliveryCtxCancelPersistsAndNoReplayOnRestart(t *testing.T) {
	ctx := context.Background()
	srv, st := testServer(t)

	projID := uuid.NewString()
	require.NoError(t, st.CreateProject(ctx, &store.Project{
		ID:   projID,
		Name: "sched-d4-proj",
		Slug: "sched-d4-" + projID[:8],
	}))

	attr, ceiling := seedRecurringAccountingAuthority(t, st, projID)
	now := time.Now().UTC().Truncate(time.Second)
	dueAt := now.Add(-time.Minute)
	wantNextRun, err := scheduleNextRun("*/5 * * * *", "", now)
	require.NoError(t, err)

	sc := &store.Schedule{
		ID:                   uuid.NewString(),
		ProjectID:            projID,
		Name:                 "sched-d4-cancel",
		CronExpr:             "*/5 * * * *",
		EventType:            "custom_nondetached_d4",
		Payload:              `{"msg":"tick"}`,
		Status:               store.ScheduleStatusActive,
		NextRunAt:            &dueAt,
		CreatedAt:            now.Add(-time.Hour),
		UpdatedAt:            now.Add(-time.Hour),
		InitiatorAttribution: attr,
		AuthorityCeiling:     ceiling,
	}
	require.NoError(t, st.CreateSchedule(ctx, sc))

	tickCtx, cancelTick := context.WithCancel(ctx)
	var deliveries atomic.Int32
	srv.RegisterAction(&recurringAccountingFakeAction{
		actionType: "custom_nondetached_d4",
		fireFn: func(_ context.Context, _ hubfire.FireRequest) (hubfire.FireOutcome, error) {
			deliveries.Add(1)
			cancelTick()
			return hubfire.FireOutcome{Status: hubfire.FireStatusFired}, nil
		},
	})

	srv.executeSchedule(tickCtx, *sc, now)
	require.Equal(t, int32(1), deliveries.Load(), "initial delivery succeeded")

	pending, err := st.ListPendingScheduledEvents(ctx)
	require.NoError(t, err)
	assert.Empty(t, pending, "delivered recurring event must not remain pending")

	evts, err := st.ListScheduledEvents(ctx, store.ScheduledEventFilter{ScheduleID: sc.ID}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, evts.Items, 1)
	assert.Equal(t, store.ScheduledEventFired, evts.Items[0].Status)

	gotSched, err := st.GetSchedule(ctx, sc.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, gotSched.RunCount)
	assert.Equal(t, 0, gotSched.ErrorCount)
	assert.Equal(t, store.ScheduleRunSuccess, gotSched.LastRunStatus)
	require.NotNil(t, gotSched.NextRunAt)
	assert.True(t, gotSched.NextRunAt.Equal(wantNextRun), "next_run_at=%v want=%v", gotSched.NextRunAt, wantNextRun)

	// Simulate hub restart: loadPersistedTimers must not replay the delivered run.
	sched := NewScheduler(st, slog.Default())
	sched.srv = srv
	sched.loadPersistedTimers(ctx)
	assert.Equal(t, int32(1), deliveries.Load(), "restart must not replay delivered recurring event")
}

// TestRecurringSchedule_AdvancesNextRunAtBeforeDeliveryAndRecordsFailure
// verifies D4 claim-time advancement: before the non-detached action runs,
// next_run_at is already advanced and the event is already in "firing" (never
// "pending"), and if delivery fails the failure is recorded while next_run_at
// remains at the next scheduled occurrence.
func TestRecurringSchedule_AdvancesNextRunAtBeforeDeliveryAndRecordsFailure(t *testing.T) {
	ctx := context.Background()
	srv, st := testServer(t)

	projID := uuid.NewString()
	require.NoError(t, st.CreateProject(ctx, &store.Project{
		ID:   projID,
		Name: "sched-d4-claim-proj",
		Slug: "sched-d4-claim-" + projID[:8],
	}))

	attr, ceiling := seedRecurringAccountingAuthority(t, st, projID)
	now := time.Now().UTC().Truncate(time.Second)
	dueAt := now.Add(-time.Minute)
	wantNextRun, err := scheduleNextRun("*/5 * * * *", "", now)
	require.NoError(t, err)

	sc := &store.Schedule{
		ID:                   uuid.NewString(),
		ProjectID:            projID,
		Name:                 "sched-d4-claim",
		CronExpr:             "*/5 * * * *",
		EventType:            "custom_nondetached_claim",
		Payload:              `{"msg":"tick"}`,
		Status:               store.ScheduleStatusActive,
		NextRunAt:            &dueAt,
		CreatedAt:            now.Add(-time.Hour),
		UpdatedAt:            now.Add(-time.Hour),
		InitiatorAttribution: attr,
		AuthorityCeiling:     ceiling,
	}
	require.NoError(t, st.CreateSchedule(ctx, sc))

	var sawAdvancedDuringFire atomic.Bool
	var sawStatusDuringFire atomic.Value
	srv.RegisterAction(&recurringAccountingFakeAction{
		actionType: "custom_nondetached_claim",
		fireFn: func(_ context.Context, req hubfire.FireRequest) (hubfire.FireOutcome, error) {
			midSched, gErr := st.GetSchedule(ctx, sc.ID)
			if gErr == nil && midSched.NextRunAt != nil && midSched.NextRunAt.Equal(wantNextRun) {
				sawAdvancedDuringFire.Store(true)
			}
			midEvt, eErr := st.GetScheduledEvent(ctx, req.Authority.FireID)
			if eErr == nil {
				sawStatusDuringFire.Store(midEvt.Status)
			}
			return hubfire.FireOutcome{
				Status: hubfire.FireStatusFailed,
				Error:  "delivery failed",
			}, nil
		},
	})

	srv.executeSchedule(ctx, *sc, now)

	assert.True(t, sawAdvancedDuringFire.Load(), "next_run_at must be advanced before Fire executes")
	assert.Equal(t, store.ScheduledEventFiring, sawStatusDuringFire.Load(), "recurring event must be in firing status (not pending) during Fire")

	evts, err := st.ListScheduledEvents(ctx, store.ScheduledEventFilter{ScheduleID: sc.ID}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, evts.Items, 1)
	assert.Equal(t, store.ScheduledEventFailed, evts.Items[0].Status)
	assert.Equal(t, "delivery failed", evts.Items[0].Error)

	gotSched, err := st.GetSchedule(ctx, sc.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, gotSched.RunCount)
	assert.Equal(t, 1, gotSched.ErrorCount)
	assert.Equal(t, store.ScheduleRunError, gotSched.LastRunStatus)
	assert.Equal(t, "delivery failed", gotSched.LastRunError)
	require.NotNil(t, gotSched.NextRunAt)
	assert.True(t, gotSched.NextRunAt.Equal(wantNextRun), "failed run keeps next_run_at at next scheduled occurrence")
}

// TestRecurringSchedule_NonDetachedSkippedNotCountedAsError verifies D5
// (ptone/scion#10592): a non-detached recurring schedule whose action returns
// FireStatusSkipped records last_run_status="skipped" and the skip reason
// without incrementing error_count.
func TestRecurringSchedule_NonDetachedSkippedNotCountedAsError(t *testing.T) {
	ctx := context.Background()
	srv, st := testServer(t)

	projID := uuid.NewString()
	require.NoError(t, st.CreateProject(ctx, &store.Project{
		ID:   projID,
		Name: "sched-d5-proj",
		Slug: "sched-d5-" + projID[:8],
	}))

	attr, ceiling := seedRecurringAccountingAuthority(t, st, projID)
	now := time.Now().UTC().Truncate(time.Second)
	dueAt := now.Add(-time.Minute)
	sc := &store.Schedule{
		ID:                   uuid.NewString(),
		ProjectID:            projID,
		Name:                 "sched-d5-skip",
		CronExpr:             "*/5 * * * *",
		EventType:            "custom_nondetached_skip",
		Payload:              `{"msg":"tick"}`,
		Status:               store.ScheduleStatusActive,
		NextRunAt:            &dueAt,
		CreatedAt:            now.Add(-time.Hour),
		UpdatedAt:            now.Add(-time.Hour),
		InitiatorAttribution: attr,
		AuthorityCeiling:     ceiling,
	}
	require.NoError(t, st.CreateSchedule(ctx, sc))

	srv.RegisterAction(&recurringAccountingFakeAction{
		actionType: "custom_nondetached_skip",
		fireFn: func(_ context.Context, _ hubfire.FireRequest) (hubfire.FireOutcome, error) {
			return hubfire.FireOutcome{
				Status: hubfire.FireStatusSkipped,
				Error:  "target not running",
			}, nil
		},
	})

	srv.executeSchedule(ctx, *sc, now)

	evts, err := st.ListScheduledEvents(ctx, store.ScheduledEventFilter{ScheduleID: sc.ID}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, evts.Items, 1)
	assert.Equal(t, store.ScheduledEventSkipped, evts.Items[0].Status)
	assert.Equal(t, "target not running", evts.Items[0].Error)

	gotSched, err := st.GetSchedule(ctx, sc.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, gotSched.RunCount)
	assert.Equal(t, 0, gotSched.ErrorCount, "skipped fire must not increment schedules.error_count")
	assert.Equal(t, store.ScheduleRunSkipped, gotSched.LastRunStatus, "skipped fire must record last_run_status=skipped")
	assert.Equal(t, "target not running", gotSched.LastRunError, "skip reason must be recorded")
}

// TestManualScheduleRun_NonDetachedSkippedNotCountedAsError verifies D5 on the
// manual-run path (nextRunAt=0 -> RecordScheduleRun): a skipped manual run
// records last_run_status="skipped" and the skip reason without incrementing
// error_count.
func TestManualScheduleRun_NonDetachedSkippedNotCountedAsError(t *testing.T) {
	ctx := context.Background()
	srv, st := testServer(t)

	projID := uuid.NewString()
	require.NoError(t, st.CreateProject(ctx, &store.Project{
		ID:   projID,
		Name: "sched-d5-manual-proj",
		Slug: "sched-d5-manual-" + projID[:8],
	}))

	attr, ceiling := seedRecurringAccountingAuthority(t, st, projID)
	now := time.Now().UTC().Truncate(time.Second)
	nextRun := now.Add(time.Hour)
	sc := &store.Schedule{
		ID:                   uuid.NewString(),
		ProjectID:            projID,
		Name:                 "sched-d5-manual-skip",
		CronExpr:             "0 * * * *",
		EventType:            "custom_manual_skip",
		Payload:              `{"msg":"manual"}`,
		Status:               store.ScheduleStatusActive,
		NextRunAt:            &nextRun,
		CreatedAt:            now.Add(-time.Hour),
		UpdatedAt:            now.Add(-time.Hour),
		InitiatorAttribution: attr,
		AuthorityCeiling:     ceiling,
	}
	require.NoError(t, st.CreateSchedule(ctx, sc))

	evt := store.ScheduledEvent{
		ID:                   uuid.NewString(),
		ProjectID:            projID,
		EventType:            sc.EventType,
		FireAt:               now,
		Payload:              sc.Payload,
		Status:               store.ScheduledEventPending,
		ScheduleID:           sc.ID,
		Manual:               true,
		InitiatorAttribution: attr,
		AuthorityCeiling:     ceiling,
	}
	require.NoError(t, st.CreateScheduledEvent(ctx, &evt))

	srv.RegisterAction(&recurringAccountingFakeAction{
		actionType: "custom_manual_skip",
		fireFn: func(_ context.Context, _ hubfire.FireRequest) (hubfire.FireOutcome, error) {
			return hubfire.FireOutcome{
				Status: hubfire.FireStatusSkipped,
				Error:  "agent offline",
			}, nil
		},
	})

	srv.runScheduleFire(ctx, slog.Default(), *sc, evt, now, time.Time{}, nil)

	gotEvt, err := st.GetScheduledEvent(ctx, evt.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ScheduledEventSkipped, gotEvt.Status)
	assert.Equal(t, "agent offline", gotEvt.Error)

	gotSched, err := st.GetSchedule(ctx, sc.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, gotSched.RunCount)
	assert.Equal(t, 0, gotSched.ErrorCount, "skipped manual run must not increment schedules.error_count")
	assert.Equal(t, store.ScheduleRunSkipped, gotSched.LastRunStatus)
	assert.Equal(t, "agent offline", gotSched.LastRunError)
	require.NotNil(t, gotSched.NextRunAt)
	assert.True(t, gotSched.NextRunAt.Equal(nextRun), "manual run must not change next_run_at")
}
