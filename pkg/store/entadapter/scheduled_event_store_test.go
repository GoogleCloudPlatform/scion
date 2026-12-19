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

package entadapter

import (
	"context"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestScheduledEvent(projectID string) *store.ScheduledEvent {
	fireAt := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	return &store.ScheduledEvent{
		ID:        uuid.NewString(),
		ProjectID: projectID,
		EventType: "message",
		FireAt:    fireAt,
		Payload:   `{"text":"hello"}`,
		CreatedBy: "user-123",
	}
}

func TestScheduledEventCRUD(t *testing.T) {
	s := newTestScheduleStore(t)
	ctx := context.Background()
	projectID := uuid.NewString()

	evt := newTestScheduledEvent(projectID)
	require.NoError(t, s.CreateScheduledEvent(ctx, evt))
	assert.False(t, evt.CreatedAt.IsZero())
	assert.Equal(t, store.ScheduledEventPending, evt.Status)

	got, err := s.GetScheduledEvent(ctx, evt.ID)
	require.NoError(t, err)
	assert.Equal(t, evt.ID, got.ID)
	assert.Equal(t, projectID, got.ProjectID)
	assert.Equal(t, "message", got.EventType)
	assert.Equal(t, store.ScheduledEventPending, got.Status)
	assert.Equal(t, "user-123", got.CreatedBy)

	// Named event round-trips Name; unnamed event reads back as empty string.
	assert.Empty(t, got.Name)

	named := newTestScheduledEvent(projectID)
	named.Name = "ci-check-pr-42"
	require.NoError(t, s.CreateScheduledEvent(ctx, named))
	gotNamed, err := s.GetScheduledEvent(ctx, named.ID)
	require.NoError(t, err)
	assert.Equal(t, "ci-check-pr-42", gotNamed.Name)

	// Update status -> fired.
	firedAt := time.Now().UTC().Truncate(time.Second)
	require.NoError(t, s.UpdateScheduledEventStatus(ctx, evt.ID, store.ScheduledEventFired, &firedAt, ""))
	got, err = s.GetScheduledEvent(ctx, evt.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ScheduledEventFired, got.Status)
	require.NotNil(t, got.FiredAt)
}

func TestScheduledEventGetNotFound(t *testing.T) {
	s := newTestScheduleStore(t)
	_, err := s.GetScheduledEvent(context.Background(), uuid.NewString())
	assert.ErrorIs(t, err, store.ErrNotFound)
}

func TestScheduledEventInvalidInput(t *testing.T) {
	s := newTestScheduleStore(t)
	err := s.CreateScheduledEvent(context.Background(), &store.ScheduledEvent{ID: uuid.NewString()})
	assert.ErrorIs(t, err, store.ErrInvalidInput)
}

func TestCancelScheduledEvent(t *testing.T) {
	s := newTestScheduleStore(t)
	ctx := context.Background()
	evt := newTestScheduledEvent(uuid.NewString())
	require.NoError(t, s.CreateScheduledEvent(ctx, evt))

	require.NoError(t, s.CancelScheduledEvent(ctx, evt.ID))
	got, err := s.GetScheduledEvent(ctx, evt.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ScheduledEventCancelled, got.Status)

	// Cancelling a non-pending event is ErrNotFound.
	err = s.CancelScheduledEvent(ctx, evt.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)
}

func TestCancelScheduledEventWithReason(t *testing.T) {
	s := newTestScheduleStore(t)
	ctx := context.Background()
	projectID := uuid.NewString()

	pending := newTestScheduledEvent(projectID)
	require.NoError(t, s.CreateScheduledEvent(ctx, pending))
	require.NoError(t, s.CancelScheduledEventWithReason(ctx, pending.ID, "target agent deleted"))
	got, err := s.GetScheduledEvent(ctx, pending.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ScheduledEventCancelled, got.Status)
	assert.Equal(t, "target agent deleted", got.Error)

	// A fired event is no longer pending: ErrNotFound, and it keeps its
	// status, fire time and (empty) error.
	fired := newTestScheduledEvent(projectID)
	require.NoError(t, s.CreateScheduledEvent(ctx, fired))
	claimed, err := s.ClaimScheduledEvent(ctx, fired.ID, store.ScheduledEventFired)
	require.NoError(t, err)
	require.True(t, claimed)
	err = s.CancelScheduledEventWithReason(ctx, fired.ID, "target agent deleted")
	assert.ErrorIs(t, err, store.ErrNotFound)
	got, err = s.GetScheduledEvent(ctx, fired.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ScheduledEventFired, got.Status)
	assert.NotNil(t, got.FiredAt)
	assert.Empty(t, got.Error)

	// A missing event is ErrNotFound.
	err = s.CancelScheduledEventWithReason(ctx, uuid.NewString(), "target agent deleted")
	assert.ErrorIs(t, err, store.ErrNotFound)
}

func TestListScheduledEventsFilter(t *testing.T) {
	s := newTestScheduleStore(t)
	ctx := context.Background()
	projectID := uuid.NewString()

	for i := 0; i < 3; i++ {
		require.NoError(t, s.CreateScheduledEvent(ctx, newTestScheduledEvent(projectID)))
	}
	require.NoError(t, s.CreateScheduledEvent(ctx, newTestScheduledEvent(uuid.NewString())))

	res, err := s.ListScheduledEvents(ctx, store.ScheduledEventFilter{ProjectID: projectID}, store.ListOptions{})
	require.NoError(t, err)
	assert.Equal(t, 3, res.TotalCount)
	assert.Len(t, res.Items, 3)

	res, err = s.ListScheduledEvents(ctx, store.ScheduledEventFilter{Status: store.ScheduledEventPending}, store.ListOptions{})
	require.NoError(t, err)
	assert.Equal(t, 4, res.TotalCount)
}

func TestPurgeOldScheduledEvents(t *testing.T) {
	s := newTestScheduleStore(t)
	ctx := context.Background()
	projectID := uuid.NewString()

	// Old fired event (should be purged).
	old := newTestScheduledEvent(projectID)
	old.CreatedAt = time.Now().Add(-48 * time.Hour).UTC().Truncate(time.Second)
	require.NoError(t, s.CreateScheduledEvent(ctx, old))
	require.NoError(t, s.UpdateScheduledEventStatus(ctx, old.ID, store.ScheduledEventFired, nil, ""))

	// Old pending event (should NOT be purged — still pending).
	oldPending := newTestScheduledEvent(projectID)
	oldPending.CreatedAt = time.Now().Add(-48 * time.Hour).UTC().Truncate(time.Second)
	require.NoError(t, s.CreateScheduledEvent(ctx, oldPending))

	cutoff := time.Now().Add(-24 * time.Hour)
	n, err := s.PurgeOldScheduledEvents(ctx, cutoff)
	require.NoError(t, err)
	assert.Equal(t, 1, n)

	_, err = s.GetScheduledEvent(ctx, old.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)
	_, err = s.GetScheduledEvent(ctx, oldPending.ID)
	require.NoError(t, err)
}

// TestPurgeOldScheduledEvents_CompletionTime checks that the purge keys on
// fired_at, falling back to created only for a row with no fired_at (a
// cancelled one): an event created before the cutoff that fired after it
// is kept (ptone/scion#4517).
func TestPurgeOldScheduledEvents_CompletionTime(t *testing.T) {
	s := newTestScheduleStore(t)
	ctx := context.Background()
	projectID := uuid.NewString()
	now := time.Now().UTC().Truncate(time.Second)
	old := now.Add(-48 * time.Hour)
	recent := now.Add(-time.Hour)
	cutoff := now.Add(-24 * time.Hour)

	newEvent := func(created time.Time) *store.ScheduledEvent {
		ev := newTestScheduledEvent(projectID)
		ev.CreatedAt = created
		require.NoError(t, s.CreateScheduledEvent(ctx, ev))
		return ev
	}
	withStatus := func(created time.Time, status string, firedAt *time.Time) string {
		ev := newEvent(created)
		require.NoError(t, s.UpdateScheduledEventStatus(ctx, ev.ID, status, firedAt, ""))
		return ev.ID
	}
	cancelled := func(created time.Time) string {
		ev := newEvent(created)
		require.NoError(t, s.CancelScheduledEvent(ctx, ev.ID))
		got, err := s.GetScheduledEvent(ctx, ev.ID)
		require.NoError(t, err)
		require.Nil(t, got.FiredAt, "cancel sets no fired_at")
		return ev.ID
	}

	purged := map[string]string{}
	purged["fired before cutoff"] = withStatus(old, store.ScheduledEventFired, &old)
	purged["expired before cutoff"] = withStatus(old, store.ScheduledEventExpired, &old)
	purged["cancelled, created before"] = cancelled(old)
	purged["failed, no fired_at, created before"] = withStatus(old, store.ScheduledEventFailed, nil)
	kept := map[string]string{}
	kept["created before, fired after"] = withStatus(old, store.ScheduledEventFired, &recent)
	kept["created before, failed after"] = withStatus(old, store.ScheduledEventFailed, &recent)
	kept["created before, expired after"] = withStatus(old, store.ScheduledEventExpired, &recent)
	kept["cancelled, created after"] = cancelled(recent)
	kept["pending, created before"] = newEvent(old).ID
	kept["firing, fired_at before cutoff"] = withStatus(old, store.ScheduledEventFiring, &old)
	kept["firing, no fired_at, created before"] = withStatus(old, store.ScheduledEventFiring, nil)

	n, err := s.PurgeOldScheduledEvents(ctx, cutoff)
	require.NoError(t, err)
	assert.Equal(t, len(purged), n)

	for name, id := range purged {
		_, err := s.GetScheduledEvent(ctx, id)
		assert.ErrorIs(t, err, store.ErrNotFound, "%s: purged", name)
	}
	for name, id := range kept {
		_, err := s.GetScheduledEvent(ctx, id)
		assert.NoError(t, err, "%s: kept", name)
	}
}

// TestListPendingScheduledEventsClaimPath verifies the scheduled-event job-claim
// path (dialect-aware SKIP LOCKED helper): only pending events are returned,
// ordered by fire_at ascending.
func TestListPendingScheduledEventsClaimPath(t *testing.T) {
	s := newTestScheduleStore(t)
	ctx := context.Background()
	projectID := uuid.NewString()
	now := time.Now().UTC().Truncate(time.Second)

	early := newTestScheduledEvent(projectID)
	early.FireAt = now.Add(1 * time.Minute)
	require.NoError(t, s.CreateScheduledEvent(ctx, early))

	late := newTestScheduledEvent(projectID)
	late.FireAt = now.Add(10 * time.Minute)
	require.NoError(t, s.CreateScheduledEvent(ctx, late))

	// A fired event must be excluded from the pending claim.
	fired := newTestScheduledEvent(projectID)
	require.NoError(t, s.CreateScheduledEvent(ctx, fired))
	require.NoError(t, s.UpdateScheduledEventStatus(ctx, fired.ID, store.ScheduledEventFired, &now, ""))

	pending, err := s.ListPendingScheduledEvents(ctx)
	require.NoError(t, err)
	require.Len(t, pending, 2)
	assert.Equal(t, early.ID, pending[0].ID, "ordered by fire_at ascending")
	assert.Equal(t, late.ID, pending[1].ID)
}

func TestCompleteFiringScheduledEvent(t *testing.T) {
	s := newTestScheduleStore(t)
	ctx := context.Background()
	projectID := uuid.NewString()
	now := time.Now().UTC().Truncate(time.Second)

	// One-shot firing event: first completion succeeds, second is fenced out.
	oneShot := newTestScheduledEvent(projectID)
	require.NoError(t, s.CreateScheduledEvent(ctx, oneShot))
	claimed, err := s.ClaimScheduledEvent(ctx, oneShot.ID, store.ScheduledEventFiring)
	require.NoError(t, err)
	require.True(t, claimed)

	completedAt := now.Add(5 * time.Second)
	ok, err := s.CompleteFiringScheduledEvent(ctx, oneShot.ID, store.ScheduledEventFired, completedAt, "", "", time.Time{})
	require.NoError(t, err)
	require.True(t, ok)

	got, err := s.GetScheduledEvent(ctx, oneShot.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ScheduledEventFired, got.Status)
	require.NotNil(t, got.FiredAt)
	assert.True(t, completedAt.Equal(*got.FiredAt))
	assert.Empty(t, got.Error)

	// Second call cannot overwrite the completed event.
	ok, err = s.CompleteFiringScheduledEvent(ctx, oneShot.ID, store.ScheduledEventFailed, completedAt.Add(time.Second), "late failure", "", time.Time{})
	require.NoError(t, err)
	assert.False(t, ok)
	got, err = s.GetScheduledEvent(ctx, oneShot.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ScheduledEventFired, got.Status)
	assert.Empty(t, got.Error)

	// Recurring firing event: atomically updates event status and schedule counters,
	// without rewinding next_run_at, and fences out duplicate completion.
	sched := newTestSchedule(projectID, "wake-rec")
	nextRun := now.Add(time.Hour)
	sched.NextRunAt = &nextRun
	require.NoError(t, s.CreateSchedule(ctx, sched))

	recEvt := newTestScheduledEvent(projectID)
	recEvt.Status = store.ScheduledEventFiring
	recEvt.FiredAt = &now
	recEvt.ScheduleID = sched.ID
	require.NoError(t, s.CreateScheduledEvent(ctx, recEvt))

	failedAt := now.Add(10 * time.Second)
	ok, err = s.CompleteFiringScheduledEvent(ctx, recEvt.ID, store.ScheduledEventFailed, failedAt, "hub stopped", sched.ID, now)
	require.NoError(t, err)
	require.True(t, ok)

	gotRec, err := s.GetScheduledEvent(ctx, recEvt.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ScheduledEventFailed, gotRec.Status)
	assert.Equal(t, "hub stopped", gotRec.Error)

	gotSched, err := s.GetSchedule(ctx, sched.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, gotSched.RunCount)
	assert.Equal(t, 1, gotSched.ErrorCount)
	assert.Equal(t, store.ScheduleRunError, gotSched.LastRunStatus)
	assert.Equal(t, "hub stopped", gotSched.LastRunError)
	require.NotNil(t, gotSched.NextRunAt)
	assert.True(t, nextRun.Equal(*gotSched.NextRunAt))

	// Duplicate call neither changes the event nor increments RunCount a second time.
	ok, err = s.CompleteFiringScheduledEvent(ctx, recEvt.ID, store.ScheduledEventFired, failedAt.Add(time.Second), "", sched.ID, now)
	require.NoError(t, err)
	assert.False(t, ok)
	gotSched, err = s.GetSchedule(ctx, sched.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, gotSched.RunCount)
	assert.Equal(t, 1, gotSched.ErrorCount)

	// Deleted schedule does not prevent finalizing an orphaned firing event.
	orphanEvt := newTestScheduledEvent(projectID)
	orphanEvt.Status = store.ScheduledEventFiring
	orphanEvt.FiredAt = &now
	orphanEvt.ScheduleID = uuid.NewString()
	require.NoError(t, s.CreateScheduledEvent(ctx, orphanEvt))

	ok, err = s.CompleteFiringScheduledEvent(ctx, orphanEvt.ID, store.ScheduledEventFailed, failedAt, "orphaned", orphanEvt.ScheduleID, now)
	require.NoError(t, err)
	require.True(t, ok)
	gotOrphan, err := s.GetScheduledEvent(ctx, orphanEvt.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ScheduledEventFailed, gotOrphan.Status)
}

func TestListFiringScheduledEvents(t *testing.T) {
	s := newTestScheduleStore(t)
	ctx := context.Background()
	projectID := uuid.NewString()
	now := time.Now().UTC().Truncate(time.Second)

	oldestAt := now.Add(-10 * time.Minute)
	oldest := newTestScheduledEvent(projectID)
	oldest.Status = store.ScheduledEventFiring
	oldest.FiredAt = &oldestAt
	require.NoError(t, s.CreateScheduledEvent(ctx, oldest))

	midAt := now.Add(-5 * time.Minute)
	mid := newTestScheduledEvent(projectID)
	mid.Status = store.ScheduledEventFiring
	mid.FiredAt = &midAt
	require.NoError(t, s.CreateScheduledEvent(ctx, mid))

	recentAt := now.Add(-10 * time.Second)
	recent := newTestScheduledEvent(projectID)
	recent.Status = store.ScheduledEventFiring
	recent.FiredAt = &recentAt
	require.NoError(t, s.CreateScheduledEvent(ctx, recent))

	// Non-firing events are never returned.
	fired := newTestScheduledEvent(projectID)
	fired.Status = store.ScheduledEventFired
	fired.FiredAt = &oldestAt
	require.NoError(t, s.CreateScheduledEvent(ctx, fired))

	cutoff := now.Add(-time.Minute)
	stale, err := s.ListFiringScheduledEvents(ctx, cutoff, 10)
	require.NoError(t, err)
	require.Len(t, stale, 2)
	assert.Equal(t, oldest.ID, stale[0].ID)
	assert.Equal(t, mid.ID, stale[1].ID)

	// Limit is respected.
	paged, err := s.ListFiringScheduledEvents(ctx, cutoff, 1)
	require.NoError(t, err)
	require.Len(t, paged, 1)
	assert.Equal(t, oldest.ID, paged[0].ID)
}

func TestListScheduledEvents_StatusesSortsAndCursors(t *testing.T) {
	s := newTestScheduleStore(t)
	ctx := context.Background()
	projectID := uuid.NewString()
	base := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)

	mkEvent := func(id string, status string, created, fireAt time.Time, firedAt *time.Time) *store.ScheduledEvent {
		evt := &store.ScheduledEvent{
			ID:        id,
			ProjectID: projectID,
			EventType: "message",
			FireAt:    fireAt,
			Payload:   `{"text":"hello"}`,
			Status:    status,
			CreatedAt: created,
			CreatedBy: "user-1",
			FiredAt:   firedAt,
		}
		require.NoError(t, s.CreateScheduledEvent(ctx, evt))
		return evt
	}

	// Deterministic UUIDs so tie-break order is predictable.
	idA := "00000000-0000-4000-8000-000000000001"
	idB := "00000000-0000-4000-8000-000000000002"
	idC := "00000000-0000-4000-8000-000000000003"
	idD := "00000000-0000-4000-8000-000000000004"
	idE := "00000000-0000-4000-8000-000000000005"
	idF := "00000000-0000-4000-8000-000000000006"
	idG := "00000000-0000-4000-8000-000000000007"
	idH := "00000000-0000-4000-8000-000000000008"

	// Pending group (pending + firing), including a tie on fire_at (idB < idC).
	mkEvent(idA, store.ScheduledEventFiring, base.Add(-1*time.Hour), base.Add(10*time.Minute), nil)
	mkEvent(idC, store.ScheduledEventPending, base.Add(-2*time.Hour), base.Add(20*time.Minute), nil)
	mkEvent(idB, store.ScheduledEventPending, base.Add(-30*time.Minute), base.Add(20*time.Minute), nil)
	mkEvent(idD, store.ScheduledEventPending, base.Add(-5*time.Minute), base.Add(60*time.Minute), nil)

	// Past group (fired, failed, cancelled, skipped), testing COALESCE(fired_at, created) DESC, id DESC:
	// - idE: created oldest (-5h), fired most recently (-1m) -> 1st
	// - idF: cancelled (nil fired_at), created at -2m -> 2nd (ties with idG on completion time -2m; idG > idF so idG before idF)
	// - idG: failed, created at -4h, fired_at at -2m -> 2nd (ahead of idF by id DESC)
	// - idH: skipped, created at -1h, fired_at at -30m -> 4th
	tMinus1m := base.Add(-1 * time.Minute)
	tMinus2m := base.Add(-2 * time.Minute)
	tMinus30m := base.Add(-30 * time.Minute)
	mkEvent(idE, store.ScheduledEventFired, base.Add(-5*time.Hour), base.Add(-1*time.Minute), &tMinus1m)
	mkEvent(idF, store.ScheduledEventCancelled, tMinus2m, base.Add(5*time.Hour), nil)
	mkEvent(idG, store.ScheduledEventFailed, base.Add(-4*time.Hour), base.Add(-2*time.Minute), &tMinus2m)
	mkEvent(idH, store.ScheduledEventSkipped, base.Add(-1*time.Hour), base.Add(-30*time.Minute), &tMinus30m)

	pendingFilter := store.ScheduledEventFilter{
		ProjectID: projectID,
		Statuses:  []string{store.ScheduledEventPending, store.ScheduledEventFiring},
		Sort:      store.ScheduledEventSortFireAtAsc,
	}
	var gotPending []string
	var pendingFirstCursor string
	cursor := ""
	for {
		res, err := s.ListScheduledEvents(ctx, pendingFilter, store.ListOptions{Limit: 2, Cursor: cursor})
		require.NoError(t, err)
		assert.Equal(t, 4, res.TotalCount)
		for _, item := range res.Items {
			gotPending = append(gotPending, item.ID)
		}
		if pendingFirstCursor == "" {
			pendingFirstCursor = res.NextCursor
		}
		if res.NextCursor == "" {
			break
		}
		cursor = res.NextCursor
	}
	assert.Equal(t, []string{idA, idB, idC, idD}, gotPending, "pending sorted by fire_at ASC, id ASC")
	require.NotEmpty(t, pendingFirstCursor)

	pastFilter := store.ScheduledEventFilter{
		ProjectID: projectID,
		Statuses: []string{
			store.ScheduledEventFired,
			store.ScheduledEventFailed,
			store.ScheduledEventCancelled,
			store.ScheduledEventExpired,
			store.ScheduledEventSkipped,
		},
		Sort: store.ScheduledEventSortCompletedDesc,
	}
	var gotPast []string
	var pastFirstCursor string
	cursor = ""
	for {
		res, err := s.ListScheduledEvents(ctx, pastFilter, store.ListOptions{Limit: 2, Cursor: cursor})
		require.NoError(t, err)
		assert.Equal(t, 4, res.TotalCount)
		for _, item := range res.Items {
			gotPast = append(gotPast, item.ID)
		}
		if pastFirstCursor == "" {
			pastFirstCursor = res.NextCursor
		}
		if res.NextCursor == "" {
			break
		}
		cursor = res.NextCursor
	}
	assert.Equal(t, []string{idE, idG, idF, idH}, gotPast, "past sorted by COALESCE(fired_at, created) DESC, id DESC")
	require.NotEmpty(t, pastFirstCursor)

	// Default sort produces an unbound cursor.
	defaultRes, err := s.ListScheduledEvents(ctx, store.ScheduledEventFilter{ProjectID: projectID}, store.ListOptions{Limit: 2})
	require.NoError(t, err)
	require.NotEmpty(t, defaultRes.NextCursor)

	// Cross-mode cursor replay must be rejected as ErrInvalidCursor.
	_, err = s.ListScheduledEvents(ctx, pastFilter, store.ListOptions{Limit: 2, Cursor: pendingFirstCursor})
	assert.ErrorIs(t, err, store.ErrInvalidCursor)

	_, err = s.ListScheduledEvents(ctx, pendingFilter, store.ListOptions{Limit: 2, Cursor: pastFirstCursor})
	assert.ErrorIs(t, err, store.ErrInvalidCursor)

	_, err = s.ListScheduledEvents(ctx, store.ScheduledEventFilter{ProjectID: projectID}, store.ListOptions{Limit: 2, Cursor: pendingFirstCursor})
	assert.ErrorIs(t, err, store.ErrInvalidCursor)

	_, err = s.ListScheduledEvents(ctx, pendingFilter, store.ListOptions{Limit: 2, Cursor: defaultRes.NextCursor})
	assert.ErrorIs(t, err, store.ErrInvalidCursor)

	// Unsupported sort value returns ErrInvalidInput.
	_, err = s.ListScheduledEvents(ctx, store.ScheduledEventFilter{ProjectID: projectID, Sort: "bogus"}, store.ListOptions{})
	assert.ErrorIs(t, err, store.ErrInvalidInput)
}

func TestScheduledEvent_ManualRoundTrip(t *testing.T) {
	s := newTestScheduleStore(t)
	ctx := context.Background()
	projectID := uuid.NewString()

	normalEvt := newTestScheduledEvent(projectID)
	require.NoError(t, s.CreateScheduledEvent(ctx, normalEvt))

	manualEvt := newTestScheduledEvent(projectID)
	manualEvt.Manual = true
	require.NoError(t, s.CreateScheduledEvent(ctx, manualEvt))

	gotNormal, err := s.GetScheduledEvent(ctx, normalEvt.ID)
	require.NoError(t, err)
	assert.False(t, gotNormal.Manual)

	gotManual, err := s.GetScheduledEvent(ctx, manualEvt.ID)
	require.NoError(t, err)
	assert.True(t, gotManual.Manual)
}

func TestDeferUpdateCompleteWaitingScheduledEvent(t *testing.T) {
	s := newTestScheduleStore(t)
	ctx := context.Background()
	projectID := uuid.NewString()
	now := time.Now().UTC().Truncate(time.Microsecond)

	// One-shot firing -> waiting -> retry update -> fired.
	evt := newTestScheduledEvent(projectID)
	evt.Status = store.ScheduledEventFiring
	evt.FiredAt = &now
	require.NoError(t, s.CreateScheduledEvent(ctx, evt))

	nextRetry := now.Add(30 * time.Second)
	deadline := now.Add(30 * time.Minute)
	ok, err := s.DeferFiringScheduledEvent(ctx, evt.ID, nextRetry, deadline, store.ScheduledEventFailureReasonBrokerCapacity, "broker-1", "quota exceeded")
	require.NoError(t, err)
	require.True(t, ok)

	// Second defer loses race because status is now waiting, not firing.
	ok, err = s.DeferFiringScheduledEvent(ctx, evt.ID, nextRetry.Add(time.Minute), deadline, store.ScheduledEventFailureReasonBrokerCapacity, "broker-1", "dup")
	require.NoError(t, err)
	assert.False(t, ok)

	// CompleteFiringScheduledEvent cannot clobber waiting.
	ok, err = s.CompleteFiringScheduledEvent(ctx, evt.ID, store.ScheduledEventFailed, now.Add(time.Minute), "shutdown", "", time.Time{})
	require.NoError(t, err)
	assert.False(t, ok)

	got, err := s.GetScheduledEvent(ctx, evt.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ScheduledEventWaiting, got.Status)
	assert.Equal(t, 0, got.RetryCount)
	require.NotNil(t, got.NextRetryAt)
	assert.True(t, nextRetry.Equal(*got.NextRetryAt))
	require.NotNil(t, got.RetryDeadlineAt)
	assert.True(t, deadline.Equal(*got.RetryDeadlineAt))
	assert.Equal(t, store.ScheduledEventFailureReasonBrokerCapacity, got.FailureReason)
	assert.Equal(t, "broker-1", got.WaitingBrokerID)
	assert.Equal(t, "quota exceeded", got.Error)

	// Update retry metadata while waiting.
	nextRetry2 := now.Add(90 * time.Second)
	ok, err = s.UpdateWaitingScheduledEventRetry(ctx, evt.ID, 1, nextRetry2, "broker-2", "still full")
	require.NoError(t, err)
	require.True(t, ok)

	got, err = s.GetScheduledEvent(ctx, evt.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, got.RetryCount)
	require.NotNil(t, got.NextRetryAt)
	assert.True(t, nextRetry2.Equal(*got.NextRetryAt))
	assert.Equal(t, "broker-2", got.WaitingBrokerID)
	assert.Equal(t, "still full", got.Error)

	// Complete waiting -> fired clears next_retry_at, waiting_broker_id, failure_reason, error.
	firedAt := now.Add(2 * time.Minute)
	ok, err = s.CompleteWaitingScheduledEvent(ctx, evt.ID, store.ScheduledEventFired, firedAt, "", "", "", time.Time{})
	require.NoError(t, err)
	require.True(t, ok)

	// Second completion loses race.
	ok, err = s.CompleteWaitingScheduledEvent(ctx, evt.ID, store.ScheduledEventFailed, firedAt.Add(time.Second), store.ScheduledEventFailureReasonBrokerCapacity, "late", "", time.Time{})
	require.NoError(t, err)
	assert.False(t, ok)

	// Update retry after completion returns false.
	ok, err = s.UpdateWaitingScheduledEventRetry(ctx, evt.ID, 2, now.Add(3*time.Minute), "broker-2", "late")
	require.NoError(t, err)
	assert.False(t, ok)

	got, err = s.GetScheduledEvent(ctx, evt.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ScheduledEventFired, got.Status)
	assert.Nil(t, got.NextRetryAt)
	assert.Empty(t, got.WaitingBrokerID)
	assert.Empty(t, got.FailureReason)
	assert.Empty(t, got.Error)

	// Recurring waiting event: CompleteWaitingScheduledEvent updates schedule stats on failure,
	// but NOT on cancelled.
	sched := newTestSchedule(projectID, "rec-waiting")
	require.NoError(t, s.CreateSchedule(ctx, sched))

	recFail := newTestScheduledEvent(projectID)
	recFail.Status = store.ScheduledEventFiring
	recFail.ScheduleID = sched.ID
	recFail.FiredAt = &now
	require.NoError(t, s.CreateScheduledEvent(ctx, recFail))
	ok, err = s.DeferFiringScheduledEvent(ctx, recFail.ID, nextRetry, deadline, store.ScheduledEventFailureReasonBrokerCapacity, "broker-1", "full")
	require.NoError(t, err)
	require.True(t, ok)

	ok, err = s.CompleteWaitingScheduledEvent(ctx, recFail.ID, store.ScheduledEventFailed, now.Add(30*time.Minute), store.ScheduledEventFailureReasonBrokerCapacity, "exhausted", sched.ID, now)
	require.NoError(t, err)
	require.True(t, ok)

	gotSched, err := s.GetSchedule(ctx, sched.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, gotSched.RunCount)
	assert.Equal(t, 1, gotSched.ErrorCount)
	assert.Equal(t, store.ScheduleRunError, gotSched.LastRunStatus)

	// Cancelled waiting event does NOT increment schedule run/error counters.
	recCancel := newTestScheduledEvent(projectID)
	recCancel.Status = store.ScheduledEventFiring
	recCancel.ScheduleID = sched.ID
	recCancel.FiredAt = &now
	require.NoError(t, s.CreateScheduledEvent(ctx, recCancel))
	ok, err = s.DeferFiringScheduledEvent(ctx, recCancel.ID, nextRetry, deadline, store.ScheduledEventFailureReasonBrokerCapacity, "broker-1", "full")
	require.NoError(t, err)
	require.True(t, ok)

	ok, err = s.CompleteWaitingScheduledEvent(ctx, recCancel.ID, store.ScheduledEventCancelled, now.Add(time.Minute), "", "paused", sched.ID, now.Add(time.Minute))
	require.NoError(t, err)
	require.True(t, ok)

	gotSched, err = s.GetSchedule(ctx, sched.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, gotSched.RunCount)
	assert.Equal(t, 1, gotSched.ErrorCount)
}

func TestCancelAndPurgeWaitingScheduledEvent(t *testing.T) {
	s := newTestScheduleStore(t)
	ctx := context.Background()
	projectID := uuid.NewString()
	old := time.Now().UTC().Add(-48 * time.Hour).Truncate(time.Microsecond)
	nextRetry := old.Add(30 * time.Second)

	waitingEvt := newTestScheduledEvent(projectID)
	waitingEvt.Status = store.ScheduledEventWaiting
	waitingEvt.CreatedAt = old
	waitingEvt.FiredAt = &old
	waitingEvt.NextRetryAt = &nextRetry
	waitingEvt.WaitingBrokerID = "broker-1"
	waitingEvt.FailureReason = store.ScheduledEventFailureReasonBrokerCapacity
	require.NoError(t, s.CreateScheduledEvent(ctx, waitingEvt))

	// Purge must NOT delete waiting events even if timestamps are older than cutoff.
	purged, err := s.PurgeOldScheduledEvents(ctx, time.Now().UTC())
	require.NoError(t, err)
	assert.Equal(t, 0, purged)

	// CancelScheduledEventWithReason cancels waiting events and clears next_retry_at & waiting_broker_id.
	require.NoError(t, s.CancelScheduledEventWithReason(ctx, waitingEvt.ID, "user cancelled"))
	got, err := s.GetScheduledEvent(ctx, waitingEvt.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ScheduledEventCancelled, got.Status)
	assert.Equal(t, "user cancelled", got.Error)
	assert.Nil(t, got.NextRetryAt)
	assert.Empty(t, got.WaitingBrokerID)

	// Second cancel returns ErrNotFound.
	assert.ErrorIs(t, s.CancelScheduledEventWithReason(ctx, waitingEvt.ID, "again"), store.ErrNotFound)
}

func TestSupersedeWaitingScheduledEvents(t *testing.T) {
	s := newTestScheduleStore(t)
	ctx := context.Background()
	projectID := uuid.NewString()
	now := time.Now().UTC().Truncate(time.Microsecond)

	sched1 := newTestSchedule(projectID, "sched-1")
	require.NoError(t, s.CreateSchedule(ctx, sched1))
	sched2 := newTestSchedule(projectID, "sched-2")
	require.NoError(t, s.CreateSchedule(ctx, sched2))

	nextRetry := now.Add(time.Minute)
	w1 := newTestScheduledEvent(projectID)
	w1.ScheduleID = sched1.ID
	w1.Status = store.ScheduledEventWaiting
	w1.FireAt = now.Add(-10 * time.Minute)
	w1.NextRetryAt = &nextRetry
	w1.WaitingBrokerID = "broker-1"
	require.NoError(t, s.CreateScheduledEvent(ctx, w1))

	// Non-waiting row for sched1 and waiting row for sched2 must be untouched.
	f1 := newTestScheduledEvent(projectID)
	f1.ScheduleID = sched1.ID
	f1.Status = store.ScheduledEventFired
	require.NoError(t, s.CreateScheduledEvent(ctx, f1))

	w2 := newTestScheduledEvent(projectID)
	w2.ScheduleID = sched2.ID
	w2.Status = store.ScheduledEventWaiting
	w2.WaitingBrokerID = "broker-1"
	require.NoError(t, s.CreateScheduledEvent(ctx, w2))

	superseded, err := s.SupersedeWaitingScheduledEvents(ctx, sched1.ID, now, "superseded by next occurrence")
	require.NoError(t, err)
	require.Len(t, superseded, 1)
	assert.Equal(t, w1.ID, superseded[0].ID)
	assert.Equal(t, store.ScheduledEventExpired, superseded[0].Status)
	assert.Equal(t, store.ScheduledEventFailureReasonSuperseded, superseded[0].FailureReason)
	assert.Nil(t, superseded[0].NextRetryAt)
	assert.Empty(t, superseded[0].WaitingBrokerID)

	// Second call is a no-op.
	superseded2, err := s.SupersedeWaitingScheduledEvents(ctx, sched1.ID, now.Add(time.Second), "again")
	require.NoError(t, err)
	assert.Empty(t, superseded2)

	gotSched1, err := s.GetSchedule(ctx, sched1.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, gotSched1.RunCount)
	assert.Equal(t, 1, gotSched1.ErrorCount)
	assert.Equal(t, store.ScheduleRunError, gotSched1.LastRunStatus)

	gotW2, err := s.GetScheduledEvent(ctx, w2.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ScheduledEventWaiting, gotW2.Status)
}

func TestListWaitingScheduledEventsByBroker(t *testing.T) {
	s := newTestScheduleStore(t)
	ctx := context.Background()
	projectID := uuid.NewString()
	now := time.Now().UTC().Truncate(time.Microsecond)

	eLate := newTestScheduledEvent(projectID)
	eLate.Status = store.ScheduledEventWaiting
	eLate.WaitingBrokerID = "broker-A"
	eLate.FireAt = now.Add(-1 * time.Minute)
	require.NoError(t, s.CreateScheduledEvent(ctx, eLate))

	eEarly := newTestScheduledEvent(projectID)
	eEarly.Status = store.ScheduledEventWaiting
	eEarly.WaitingBrokerID = "broker-A"
	eEarly.FireAt = now.Add(-5 * time.Minute)
	require.NoError(t, s.CreateScheduledEvent(ctx, eEarly))

	eOtherBroker := newTestScheduledEvent(projectID)
	eOtherBroker.Status = store.ScheduledEventWaiting
	eOtherBroker.WaitingBrokerID = "broker-B"
	eOtherBroker.FireAt = now.Add(-10 * time.Minute)
	require.NoError(t, s.CreateScheduledEvent(ctx, eOtherBroker))

	ePending := newTestScheduledEvent(projectID)
	ePending.Status = store.ScheduledEventPending
	ePending.WaitingBrokerID = "broker-A"
	require.NoError(t, s.CreateScheduledEvent(ctx, ePending))

	ids, err := s.ListWaitingScheduledEventsByBroker(ctx, "broker-A", 50)
	require.NoError(t, err)
	assert.Equal(t, []string{eEarly.ID, eLate.ID}, ids)

	limited, err := s.ListWaitingScheduledEventsByBroker(ctx, "broker-A", 1)
	require.NoError(t, err)
	assert.Equal(t, []string{eEarly.ID}, limited)
}

func TestClaimScheduleWakeFailureNotifyCooldown(t *testing.T) {
	s := newTestScheduleStore(t)
	ctx := context.Background()
	projectID := uuid.NewString()
	now := time.Now().UTC().Truncate(time.Microsecond)

	sched := newTestSchedule(projectID, "cooldown-test")
	require.NoError(t, s.CreateSchedule(ctx, sched))

	// First claim succeeds.
	claimed, err := s.ClaimScheduleWakeFailureNotifyCooldown(ctx, sched.ID, now, time.Hour)
	require.NoError(t, err)
	assert.True(t, claimed)

	// Within cooldown fails.
	claimed, err = s.ClaimScheduleWakeFailureNotifyCooldown(ctx, sched.ID, now.Add(30*time.Minute), time.Hour)
	require.NoError(t, err)
	assert.False(t, claimed)

	// At/after cooldown succeeds.
	claimed, err = s.ClaimScheduleWakeFailureNotifyCooldown(ctx, sched.ID, now.Add(time.Hour), time.Hour)
	require.NoError(t, err)
	assert.True(t, claimed)

	// Missing schedule returns false, nil.
	claimed, err = s.ClaimScheduleWakeFailureNotifyCooldown(ctx, uuid.NewString(), now.Add(2*time.Hour), time.Hour)
	require.NoError(t, err)
	assert.False(t, claimed)
}
