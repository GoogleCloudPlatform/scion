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

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func TestTriggerStore_ConsecutiveErrorCounters(t *testing.T) {
	ctx := context.Background()
	cs := newTestCompositeStore(t)
	projID := uuid.NewString()

	tr := &store.Trigger{
		ID:            uuid.NewString(),
		ProjectID:     projID,
		Name:          "consec-err-tr",
		SourceKind:    store.TriggerSourceKindWebhook,
		SourceID:      uuid.NewString(),
		MatchTypes:    []string{"webhook.received"},
		ActionType:    store.TriggerActionMessage,
		ActionPayload: `{"agentId":"x","message":"m"}`,
	}
	require.NoError(t, cs.CreateTrigger(ctx, tr))
	initialRev := tr.Revision

	mkEvent := func(t0 time.Time) string {
		t.Helper()
		ev := &store.TriggerEvent{
			ID:         uuid.NewString(),
			ProjectID:  projID,
			SourceKind: store.TriggerSourceKindWebhook,
			SourceID:   tr.SourceID,
			Type:       "webhook.received",
			Subject:    "s",
			DedupKey:   uuid.NewString(),
			Status:     store.TriggerEventStatusProcessed,
			OccurredAt: t0,
			ReceivedAt: t0,
		}
		require.NoError(t, cs.CreateTriggerEvent(ctx, ev))
		return ev.ID
	}

	claimAndFinish := func(evID string, idx int, at time.Time, status, errMsg string) {
		t.Helper()
		fire := &store.TriggerFire{
			ID:          uuid.NewString(),
			EventID:     evID,
			TriggerID:   tr.ID,
			ProjectID:   projID,
			Subject:     "s",
			ActionIndex: idx,
			ActionType:  store.TriggerActionMessage,
			Status:      store.TriggerFireStatusFiring,
			LeaseUntil:  at.Add(10 * time.Minute),
			StartedAt:   at,
			CreatedAt:   at,
		}
		claimed, _, err := cs.ClaimTriggerFire(ctx, fire)
		require.NoError(t, err)
		require.True(t, claimed)
		_, err = cs.FinishTriggerFire(ctx, fire.ID, status, "", "", errMsg, at)
		require.NoError(t, err)
	}

	recordAndFlush := func(evID string, at time.Time, status, errMsg string) {
		t.Helper()
		claimAndFinish(evID, 0, at, status, errMsg)
		require.NoError(t, cs.FlushTriggerEventCounters(ctx, tr.ID, evID, at, status, errMsg))
	}

	t0 := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)

	// 1. Failed and refused increment consecutive_error_count and pin since without bumping revision.
	recordAndFlush(mkEvent(t0), t0, store.TriggerFireStatusFailed, "boom-1")
	got, err := cs.GetTrigger(ctx, tr.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, got.ConsecutiveErrorCount)
	require.NotNil(t, got.ConsecutiveErrorSince)
	assert.True(t, got.ConsecutiveErrorSince.UTC().Equal(t0))
	assert.Equal(t, initialRev, got.Revision, "flush must never bump revision")

	t1 := t0.Add(10 * time.Minute)
	recordAndFlush(mkEvent(t1), t1, store.TriggerFireStatusRefused, "refused-2")
	got, err = cs.GetTrigger(ctx, tr.ID)
	require.NoError(t, err)
	assert.Equal(t, 2, got.ConsecutiveErrorCount)
	require.NotNil(t, got.ConsecutiveErrorSince)
	assert.True(t, got.ConsecutiveErrorSince.UTC().Equal(t0), "since stays at start of run within window")
	assert.Equal(t, initialRev, got.Revision)

	// 2. Expired and skipped are neutral for consecutive counters (expired still bumps error_count).
	errCountBefore := got.ErrorCount
	t2 := t0.Add(15 * time.Minute)
	recordAndFlush(mkEvent(t2), t2, store.TriggerFireStatusExpired, "stale")
	got, err = cs.GetTrigger(ctx, tr.ID)
	require.NoError(t, err)
	assert.Equal(t, errCountBefore+1, got.ErrorCount, "expired keeps counting in error_count")
	assert.Equal(t, 2, got.ConsecutiveErrorCount, "expired is neutral for consecutive_error_count")
	require.NotNil(t, got.ConsecutiveErrorSince)
	assert.True(t, got.ConsecutiveErrorSince.UTC().Equal(t0))

	t3 := t0.Add(20 * time.Minute)
	recordAndFlush(mkEvent(t3), t3, store.TriggerFireStatusSkipped, "coalesced")
	got, err = cs.GetTrigger(ctx, tr.ID)
	require.NoError(t, err)
	assert.Equal(t, 2, got.ConsecutiveErrorCount, "skipped is neutral for consecutive_error_count")
	require.NotNil(t, got.ConsecutiveErrorSince)
	assert.True(t, got.ConsecutiveErrorSince.UTC().Equal(t0))

	// 3. Exact window boundary (t0 + TriggerAutoPauseWindow) is still within the window.
	tBoundary := t0.Add(store.TriggerAutoPauseWindow)
	recordAndFlush(mkEvent(tBoundary), tBoundary, store.TriggerFireStatusFailed, "at-boundary")
	got, err = cs.GetTrigger(ctx, tr.ID)
	require.NoError(t, err)
	assert.Equal(t, 3, got.ConsecutiveErrorCount)
	require.NotNil(t, got.ConsecutiveErrorSince)
	assert.True(t, got.ConsecutiveErrorSince.UTC().Equal(t0))

	// 4. Error strictly past window (since < effAt - window) restarts the run at count=1, since=effAt.
	tExpiredWin := t0.Add(store.TriggerAutoPauseWindow + time.Second)
	recordAndFlush(mkEvent(tExpiredWin), tExpiredWin, store.TriggerFireStatusFailed, "new-window")
	got, err = cs.GetTrigger(ctx, tr.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, got.ConsecutiveErrorCount)
	require.NotNil(t, got.ConsecutiveErrorSince)
	assert.True(t, got.ConsecutiveErrorSince.UTC().Equal(tExpiredWin))

	// 5. Fired outcome resets consecutive_error_count=0 and consecutive_error_since=nil.
	tFired := tExpiredWin.Add(time.Minute)
	recordAndFlush(mkEvent(tFired), tFired, store.TriggerFireStatusFired, "")
	got, err = cs.GetTrigger(ctx, tr.ID)
	require.NoError(t, err)
	assert.Equal(t, 0, got.ConsecutiveErrorCount)
	assert.Nil(t, got.ConsecutiveErrorSince)
	assert.Equal(t, initialRev, got.Revision)

	// 6. Later "first error for an already-counted event" branch increments consecutive_error_count once.
	tMulti := tFired.Add(time.Minute)
	evMulti := mkEvent(tMulti)
	claimAndFinish(evMulti, 0, tMulti, store.TriggerFireStatusFired, "")
	require.NoError(t, cs.FlushTriggerEventCounters(ctx, tr.ID, evMulti, tMulti, store.TriggerFireStatusFired, ""))

	tMultiErr1 := tMulti.Add(5 * time.Second)
	claimAndFinish(evMulti, 1, tMultiErr1, store.TriggerFireStatusFailed, "deferred-fail-1")
	require.NoError(t, cs.FlushTriggerEventCounters(ctx, tr.ID, evMulti, tMultiErr1, store.TriggerFireStatusFailed, "deferred-fail-1"))

	got, err = cs.GetTrigger(ctx, tr.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, got.ConsecutiveErrorCount, "first deferred error on already-counted event increments consecutive count")
	require.NotNil(t, got.ConsecutiveErrorSince)
	assert.True(t, got.ConsecutiveErrorSince.UTC().Equal(tMultiErr1))

	// Second deferred error on the same already-counted event must not double-count.
	tMultiErr2 := tMulti.Add(10 * time.Second)
	claimAndFinish(evMulti, 2, tMultiErr2, store.TriggerFireStatusFailed, "deferred-fail-2")
	require.NoError(t, cs.FlushTriggerEventCounters(ctx, tr.ID, evMulti, tMultiErr2, store.TriggerFireStatusFailed, "deferred-fail-2"))

	got, err = cs.GetTrigger(ctx, tr.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, got.ConsecutiveErrorCount, "second deferred error on same event must not double-count")

	// 7. RecordTriggerFire does not touch consecutive_error_count or consecutive_error_since.
	require.NoError(t, cs.RecordTriggerFire(ctx, tr.ID, tMultiErr2.Add(time.Second), store.TriggerFireStatusFailed, "low-level"))
	got, err = cs.GetTrigger(ctx, tr.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, got.ConsecutiveErrorCount, "RecordTriggerFire must not touch consecutive_error_count")
	require.NotNil(t, got.ConsecutiveErrorSince)
	assert.True(t, got.ConsecutiveErrorSince.UTC().Equal(tMultiErr1))

	// 8. Status write to paused (both UpdateTriggerStatus and UpdateTrigger status-only) preserves diagnostic counters.
	rev, err := cs.UpdateTriggerStatus(ctx, tr.ID, store.TriggerStatusPaused, store.TriggerStatusReasonRepeatedErrors, got.Revision)
	require.NoError(t, err)
	got, err = cs.GetTrigger(ctx, tr.ID)
	require.NoError(t, err)
	assert.Equal(t, rev, got.Revision)
	assert.Equal(t, 1, got.ConsecutiveErrorCount, "pausing via UpdateTriggerStatus preserves consecutive_error_count")
	require.NotNil(t, got.ConsecutiveErrorSince)

	// 9. UpdateTriggerStatus(active) clears both columns.
	rev, err = cs.UpdateTriggerStatus(ctx, tr.ID, store.TriggerStatusActive, store.TriggerStatusReasonNone, got.Revision)
	require.NoError(t, err)
	got, err = cs.GetTrigger(ctx, tr.ID)
	require.NoError(t, err)
	assert.Equal(t, rev, got.Revision)
	assert.Equal(t, 0, got.ConsecutiveErrorCount, "resuming via UpdateTriggerStatus(active) clears consecutive_error_count")
	assert.Nil(t, got.ConsecutiveErrorSince)

	// Build up a run again to test UpdateTrigger paths.
	t4 := tMultiErr2.Add(time.Minute)
	recordAndFlush(mkEvent(t4), t4, store.TriggerFireStatusFailed, "err-again")
	got, err = cs.GetTrigger(ctx, tr.ID)
	require.NoError(t, err)
	require.Equal(t, 1, got.ConsecutiveErrorCount)

	// 10. Status-only UpdateTrigger to paused (PauseTriggerWithReason path) preserves counters.
	got.Status = store.TriggerStatusPaused
	got.StatusReason = store.TriggerStatusReasonRepeatedErrors
	require.NoError(t, cs.UpdateTrigger(ctx, got, store.TriggerFieldMask{Status: true}, got.Revision, nil))
	assert.Equal(t, 1, got.ConsecutiveErrorCount, "status-only UpdateTrigger(paused) preserves consecutive_error_count")
	require.NotNil(t, got.ConsecutiveErrorSince)
	reloaded, err := cs.GetTrigger(ctx, tr.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, reloaded.ConsecutiveErrorCount)
	require.NotNil(t, reloaded.ConsecutiveErrorSince)

	// 11. UpdateTrigger with a content field mask clears both columns.
	reloaded.Description = "author fixed command"
	require.NoError(t, cs.UpdateTrigger(ctx, reloaded, store.TriggerFieldMask{Description: true}, reloaded.Revision, nil))
	assert.Equal(t, 0, reloaded.ConsecutiveErrorCount, "UpdateTrigger with content mask clears consecutive_error_count")
	assert.Nil(t, reloaded.ConsecutiveErrorSince)
	reloaded2, err := cs.GetTrigger(ctx, tr.ID)
	require.NoError(t, err)
	assert.Equal(t, 0, reloaded2.ConsecutiveErrorCount)
	assert.Nil(t, reloaded2.ConsecutiveErrorSince)

	// 12. Multi-action siblings: expired (flushed) then failed on the same event must
	// still increment consecutive_error_count without double-counting error_count or
	// overwriting last_fire_status.
	errCountBefore = reloaded2.ErrorCount
	tSib1 := t4.Add(2 * time.Minute)
	evSib1 := mkEvent(tSib1)
	claimAndFinish(evSib1, 0, tSib1, store.TriggerFireStatusExpired, "stale-sib")
	require.NoError(t, cs.FlushTriggerEventCounters(ctx, tr.ID, evSib1, tSib1, store.TriggerFireStatusExpired, "stale-sib"))
	got, err = cs.GetTrigger(ctx, tr.ID)
	require.NoError(t, err)
	assert.Equal(t, errCountBefore+1, got.ErrorCount)
	assert.Equal(t, 0, got.ConsecutiveErrorCount, "expired alone is neutral for consecutive count")

	tSib1Fail := tSib1.Add(5 * time.Second)
	claimAndFinish(evSib1, 1, tSib1Fail, store.TriggerFireStatusFailed, "sib-fail")
	require.NoError(t, cs.FlushTriggerEventCounters(ctx, tr.ID, evSib1, tSib1Fail, store.TriggerFireStatusFailed, "sib-fail"))
	got, err = cs.GetTrigger(ctx, tr.ID)
	require.NoError(t, err)
	assert.Equal(t, errCountBefore+1, got.ErrorCount, "second error sibling must not double-count error_count")
	assert.Equal(t, store.TriggerFireStatusExpired, got.LastFireStatus, "last_fire_status stays on first flushed error sibling")
	assert.Equal(t, 1, got.ConsecutiveErrorCount, "failed sibling after expired sibling must increment consecutive count")
	require.NotNil(t, got.ConsecutiveErrorSince)
	assert.True(t, got.ConsecutiveErrorSince.UTC().Equal(tSib1Fail))

	// 13. Crash-recovery flush (status == "") with unflushed expired (idx 0) and failed (idx 1)
	// siblings on the same event increments consecutive_error_count while keeping error_count
	// and last_fire_status on the first error sibling.
	tCrash := tSib1Fail.Add(time.Minute)
	evCrash := mkEvent(tCrash)
	errCountBefore = got.ErrorCount
	claimAndFinish(evCrash, 0, tCrash, store.TriggerFireStatusExpired, "crash-expired")
	tCrashFail := tCrash.Add(3 * time.Second)
	claimAndFinish(evCrash, 1, tCrashFail, store.TriggerFireStatusFailed, "crash-failed")
	require.NoError(t, cs.FlushTriggerEventCounters(ctx, tr.ID, evCrash, time.Time{}, "", ""))
	got, err = cs.GetTrigger(ctx, tr.ID)
	require.NoError(t, err)
	assert.Equal(t, errCountBefore+1, got.ErrorCount)
	assert.Equal(t, store.TriggerFireStatusExpired, got.LastFireStatus)
	assert.Equal(t, 2, got.ConsecutiveErrorCount, "crash-recovery flush must see failed sibling behind expired sibling")
	require.NotNil(t, got.ConsecutiveErrorSince)
	assert.True(t, got.ConsecutiveErrorSince.UTC().Equal(tSib1Fail))

	// 14. Reverse order: failed (flushed) then expired on the same event increments once
	// and does not double-count error_count or consecutive_error_count.
	tReset := tCrashFail.Add(time.Minute)
	recordAndFlush(mkEvent(tReset), tReset, store.TriggerFireStatusFired, "")
	got, err = cs.GetTrigger(ctx, tr.ID)
	require.NoError(t, err)
	require.Equal(t, 0, got.ConsecutiveErrorCount)

	errCountBefore = got.ErrorCount
	tRev := tReset.Add(time.Minute)
	evRev := mkEvent(tRev)
	claimAndFinish(evRev, 0, tRev, store.TriggerFireStatusFailed, "rev-fail")
	require.NoError(t, cs.FlushTriggerEventCounters(ctx, tr.ID, evRev, tRev, store.TriggerFireStatusFailed, "rev-fail"))
	tRevExp := tRev.Add(5 * time.Second)
	claimAndFinish(evRev, 1, tRevExp, store.TriggerFireStatusExpired, "rev-expired")
	require.NoError(t, cs.FlushTriggerEventCounters(ctx, tr.ID, evRev, tRevExp, store.TriggerFireStatusExpired, "rev-expired"))
	got, err = cs.GetTrigger(ctx, tr.ID)
	require.NoError(t, err)
	assert.Equal(t, errCountBefore+1, got.ErrorCount)
	assert.Equal(t, 1, got.ConsecutiveErrorCount)
	require.NotNil(t, got.ConsecutiveErrorSince)
	assert.True(t, got.ConsecutiveErrorSince.UTC().Equal(tRev))

	// 15. Failed (flushed) then fired sibling on the same event keeps consecutive_error_count
	// at 1 (a sibling fired action does not reset an event that already failed).
	tFailThenFired := tRevExp.Add(time.Minute)
	evFailThenFired := mkEvent(tFailThenFired)
	claimAndFinish(evFailThenFired, 0, tFailThenFired, store.TriggerFireStatusFailed, "fail-first")
	require.NoError(t, cs.FlushTriggerEventCounters(ctx, tr.ID, evFailThenFired, tFailThenFired, store.TriggerFireStatusFailed, "fail-first"))
	tSibFired := tFailThenFired.Add(5 * time.Second)
	claimAndFinish(evFailThenFired, 1, tSibFired, store.TriggerFireStatusFired, "")
	require.NoError(t, cs.FlushTriggerEventCounters(ctx, tr.ID, evFailThenFired, tSibFired, store.TriggerFireStatusFired, ""))
	got, err = cs.GetTrigger(ctx, tr.ID)
	require.NoError(t, err)
	assert.Equal(t, 2, got.ConsecutiveErrorCount, "sibling fired on already-failed event must not reset consecutive count")
	require.NotNil(t, got.ConsecutiveErrorSince)
	assert.True(t, got.ConsecutiveErrorSince.UTC().Equal(tRev))

	// 16. Deferred fired reset (ptone/scion#8587 P2): when K>=1 and Action 0 fires
	// while Action 1 is still non-terminal (waiting/firing), reset is deferred.
	// If Action 1 subsequently fails, consecutive_error_count advances K -> K+1 (not 0 -> 1).
	tDef0 := tSibFired.Add(time.Minute)
	evDefFail := mkEvent(tDef0)
	claimAndFinish(evDefFail, 0, tDef0, store.TriggerFireStatusFired, "")
	// Claim Action 1 and leave it non-terminal (firing).
	defWaitFire := &store.TriggerFire{
		ID:          uuid.NewString(),
		EventID:     evDefFail,
		TriggerID:   tr.ID,
		ProjectID:   projID,
		Subject:     "s",
		ActionIndex: 1,
		ActionType:  store.TriggerActionMessage,
		Status:      store.TriggerFireStatusFiring,
		LeaseUntil:  tDef0.Add(10 * time.Minute),
		StartedAt:   tDef0,
		CreatedAt:   tDef0,
	}
	claimed, _, err := cs.ClaimTriggerFire(ctx, defWaitFire)
	require.NoError(t, err)
	require.True(t, claimed)

	require.NoError(t, cs.FlushTriggerEventCounters(ctx, tr.ID, evDefFail, tDef0, store.TriggerFireStatusFired, ""))
	got, err = cs.GetTrigger(ctx, tr.ID)
	require.NoError(t, err)
	assert.Equal(t, 2, got.ConsecutiveErrorCount, "fired reset must defer while sibling action is non-terminal")
	require.NotNil(t, got.ConsecutiveErrorSince)
	assert.True(t, got.ConsecutiveErrorSince.UTC().Equal(tRev))

	tDef1 := tDef0.Add(5 * time.Second)
	_, err = cs.FinishTriggerFire(ctx, defWaitFire.ID, store.TriggerFireStatusFailed, "", "", "deferred-sibling-fail", tDef1)
	require.NoError(t, err)
	require.NoError(t, cs.FlushTriggerEventCounters(ctx, tr.ID, evDefFail, tDef1, store.TriggerFireStatusFailed, "deferred-sibling-fail"))
	got, err = cs.GetTrigger(ctx, tr.ID)
	require.NoError(t, err)
	assert.Equal(t, 3, got.ConsecutiveErrorCount, "failed sibling after deferred fired must advance K -> K+1")
	require.NotNil(t, got.ConsecutiveErrorSince)
	assert.True(t, got.ConsecutiveErrorSince.UTC().Equal(tRev))

	// 17. Deferred fired reset completes once the last non-terminal sibling finishes fired.
	tDefOk0 := tDef1.Add(time.Minute)
	evDefOk := mkEvent(tDefOk0)
	claimAndFinish(evDefOk, 0, tDefOk0, store.TriggerFireStatusFired, "")
	defOkFire := &store.TriggerFire{
		ID:          uuid.NewString(),
		EventID:     evDefOk,
		TriggerID:   tr.ID,
		ProjectID:   projID,
		Subject:     "s",
		ActionIndex: 1,
		ActionType:  store.TriggerActionMessage,
		Status:      store.TriggerFireStatusFiring,
		LeaseUntil:  tDefOk0.Add(10 * time.Minute),
		StartedAt:   tDefOk0,
		CreatedAt:   tDefOk0,
	}
	claimed, _, err = cs.ClaimTriggerFire(ctx, defOkFire)
	require.NoError(t, err)
	require.True(t, claimed)

	require.NoError(t, cs.FlushTriggerEventCounters(ctx, tr.ID, evDefOk, tDefOk0, store.TriggerFireStatusFired, ""))
	got, err = cs.GetTrigger(ctx, tr.ID)
	require.NoError(t, err)
	assert.Equal(t, 3, got.ConsecutiveErrorCount, "fired reset must stay deferred until all siblings are terminal")

	tDefOk1 := tDefOk0.Add(5 * time.Second)
	_, err = cs.FinishTriggerFire(ctx, defOkFire.ID, store.TriggerFireStatusFired, "", "", "", tDefOk1)
	require.NoError(t, err)
	require.NoError(t, cs.FlushTriggerEventCounters(ctx, tr.ID, evDefOk, tDefOk1, store.TriggerFireStatusFired, ""))
	got, err = cs.GetTrigger(ctx, tr.ID)
	require.NoError(t, err)
	assert.Equal(t, 0, got.ConsecutiveErrorCount, "completing last sibling as fired must reset consecutive count")
	assert.Nil(t, got.ConsecutiveErrorSince)

	// 18. Reaper-flushed failed fire is neutral for consecutive_error_count while
	// still incrementing fire_count, error_count, and updating last_fire_*.
	tPreReap := tDefOk1.Add(time.Minute)
	recordAndFlush(mkEvent(tPreReap), tPreReap, store.TriggerFireStatusFailed, "real-err-before-reap")
	got, err = cs.GetTrigger(ctx, tr.ID)
	require.NoError(t, err)
	require.Equal(t, 1, got.ConsecutiveErrorCount)
	errCountBefore = got.ErrorCount
	fireCountBefore := got.FireCount

	tReapStart := tPreReap.Add(time.Minute)
	evReap := mkEvent(tReapStart)
	staleFire := &store.TriggerFire{
		ID:          uuid.NewString(),
		EventID:     evReap,
		TriggerID:   tr.ID,
		ProjectID:   projID,
		Subject:     "s",
		ActionIndex: 0,
		ActionType:  store.TriggerActionMessage,
		Status:      store.TriggerFireStatusFiring,
		LeaseUntil:  tReapStart.Add(time.Minute),
		StartedAt:   tReapStart,
		CreatedAt:   tReapStart,
	}
	claimed, _, err = cs.ClaimTriggerFire(ctx, staleFire)
	require.NoError(t, err)
	require.True(t, claimed)

	reaped, err := cs.ReapExpiredTriggerFires(ctx, tReapStart.Add(2*time.Minute), 10)
	require.NoError(t, err)
	assert.Equal(t, 1, reaped)

	got, err = cs.GetTrigger(ctx, tr.ID)
	require.NoError(t, err)
	assert.Equal(t, fireCountBefore+1, got.FireCount, "reaper still increments fire_count")
	assert.Equal(t, errCountBefore+1, got.ErrorCount, "reaper still increments error_count")
	assert.Equal(t, store.TriggerFireStatusFailed, got.LastFireStatus, "reaper still updates last_fire_status")
	assert.Equal(t, 1, got.ConsecutiveErrorCount, "reaper-flushed failed fire must be neutral for consecutive_error_count")
	require.NotNil(t, got.ConsecutiveErrorSince)
	assert.True(t, got.ConsecutiveErrorSince.UTC().Equal(tPreReap))
}
