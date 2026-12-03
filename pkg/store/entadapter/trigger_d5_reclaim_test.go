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
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/triggerfire"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type d5ReapLogEntry struct {
	firesReaped int64
	reconciled  int64
	reclaimed   int64
	expired     int64
	failed      int64
}

type d5ReapLogCapture struct {
	mu      sync.Mutex
	entries []d5ReapLogEntry
}

func (c *d5ReapLogCapture) Enabled(context.Context, slog.Level) bool { return true }
func (c *d5ReapLogCapture) WithAttrs([]slog.Attr) slog.Handler       { return c }
func (c *d5ReapLogCapture) WithGroup(string) slog.Handler            { return c }
func (c *d5ReapLogCapture) Handle(_ context.Context, r slog.Record) error {
	if r.Message != "trigger: reaped expired trigger fires" {
		return nil
	}
	var e d5ReapLogEntry
	r.Attrs(func(a slog.Attr) bool {
		switch a.Key {
		case "fires_reaped":
			e.firesReaped = a.Value.Int64()
		case "reconciled":
			e.reconciled = a.Value.Int64()
		case "reclaimed":
			e.reclaimed = a.Value.Int64()
		case "expired":
			e.expired = a.Value.Int64()
		case "failed":
			e.failed = a.Value.Int64()
		}
		return true
	})
	c.mu.Lock()
	c.entries = append(c.entries, e)
	c.mu.Unlock()
	return nil
}

func captureD5ReapLogs(t *testing.T) *d5ReapLogCapture {
	t.Helper()
	cap := &d5ReapLogCapture{}
	prev := slog.Default()
	slog.SetDefault(slog.New(cap))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return cap
}

func seedD5ReclaimFixture(t *testing.T, cs *CompositeStore, base, waitUntil time.Time) (projID, trID, evID, targetID string, fire *store.TriggerFire) {
	t.Helper()
	ctx := context.Background()
	projID = uuid.NewString()
	trID = uuid.NewString()
	evID = uuid.NewString()
	targetID = uuid.NewString()

	require.NoError(t, cs.CreateTrigger(ctx, &store.Trigger{
		ID:             trID,
		ProjectID:      projID,
		Name:           "d5-reclaim-trig-" + trID[:8],
		SourceKind:     store.TriggerSourceKindWebhook,
		SourceID:       uuid.NewString(),
		MatchTypes:     []string{"webhook.received"},
		ActionType:     store.TriggerActionMessage,
		ActionPayload:  `{"agentId":"` + targetID + `","message":"hi","offline":"wait"}`,
		SubjectDialect: store.TriggerDialectCEL,
		SubjectMode:    store.TriggerSubjectModeNew,
		Status:         store.TriggerStatusActive,
		CreatedAt:      base,
		UpdatedAt:      base,
	}))

	fire = &store.TriggerFire{
		ID:           uuid.NewString(),
		ProjectID:    projID,
		TriggerID:    trID,
		EventID:      evID,
		Subject:      "s1",
		ActionType:   store.TriggerActionMessage,
		ExecutorKind: "trigger_drainer",
		LeaseUntil:   base.Add(10 * time.Minute),
		StartedAt:    base,
		CreatedAt:    base,
	}
	claimed, _, err := cs.ClaimTriggerFire(ctx, fire)
	require.NoError(t, err)
	require.True(t, claimed)

	parked, capHit, err := cs.ParkTriggerFireWaiting(ctx, fire.ID, projID, targetID, "target not running", waitUntil, 100, 1000)
	require.NoError(t, err)
	require.True(t, parked)
	require.False(t, capHit)
	return projID, trID, evID, targetID, fire
}

// TestClaimWaitingTriggerFire_SetsExecutorKind verifies N1: ClaimWaitingTriggerFire
// sets executor_kind="trigger_retry_drainer".
func TestClaimWaitingTriggerFire_SetsExecutorKind(t *testing.T) {
	ctx := context.Background()
	cs := newTestCompositeStore(t)
	base := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

	_, _, _, _, fire := seedD5ReclaimFixture(t, cs, base, base.Add(time.Hour))

	claimed, err := cs.ClaimWaitingTriggerFire(ctx, fire.ID, 2, base.Add(10*time.Minute))
	require.NoError(t, err)
	require.True(t, claimed)

	got, err := cs.GetTriggerFire(ctx, fire.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerFireStatusFiring, got.Status)
	assert.Equal(t, 2, got.Attempts)
	assert.Equal(t, store.TriggerFireExecutorKindTriggerRetryDrainer, got.ExecutorKind)
	assert.Nil(t, got.DeliveryStartedAt)
}

// TestClaimWaitingTriggerFire_RefusesMarkerSetWaitingRow verifies N1's defensive
// delivery_started_at IS NULL guard (O7 shape): a waiting row that already has
// delivery_started_at set is never claimed and its marker is never cleared.
func TestClaimWaitingTriggerFire_RefusesMarkerSetWaitingRow(t *testing.T) {
	ctx := context.Background()
	cs := newTestCompositeStore(t)
	base := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

	_, _, _, _, fire := seedD5ReclaimFixture(t, cs, base, base.Add(time.Hour))

	claimed, err := cs.ClaimWaitingTriggerFire(ctx, fire.ID, 2, base.Add(10*time.Minute))
	require.NoError(t, err)
	require.True(t, claimed)
	started, err := cs.StartTriggerFireDelivery(ctx, fire.ID, 2, base.Add(time.Minute))
	require.NoError(t, err)
	require.True(t, started)

	// Simulate an unfenced foreign writer resetting firing -> waiting without clearing delivery_started_at.
	uid := uuid.MustParse(fire.ID)
	n, err := cs.TriggerStore.client.TriggerFire.Update().
		Where(triggerfire.IDEQ(uid), triggerfire.StatusEQ(store.TriggerFireStatusFiring)).
		SetStatus(store.TriggerFireStatusWaiting).
		ClearFinishedAt().
		Save(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, n)

	claimed2, err := cs.ClaimWaitingTriggerFire(ctx, fire.ID, 3, base.Add(20*time.Minute))
	require.NoError(t, err)
	assert.False(t, claimed2, "WaitingWithMarkerNeverClaimed: ClaimWaitingTriggerFire must refuse marker-set waiting row")

	got, err := cs.GetTriggerFire(ctx, fire.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerFireStatusWaiting, got.Status)
	assert.NotNil(t, got.DeliveryStartedAt, "ClaimWaitingTriggerFire must never clear a marker it did not set")
}

// TestStartTriggerFireDelivery_CASPredicates verifies N3: status=firing,
// lease_until > now, attempts=expectedAttempts, and delivery_started_at IS NULL.
func TestStartTriggerFireDelivery_CASPredicates(t *testing.T) {
	ctx := context.Background()
	cs := newTestCompositeStore(t)
	base := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

	_, _, _, _, fire := seedD5ReclaimFixture(t, cs, base, base.Add(time.Hour))

	// Waiting row -> 0 rows.
	ok, err := cs.StartTriggerFireDelivery(ctx, fire.ID, 1, base.Add(time.Minute))
	require.NoError(t, err)
	assert.False(t, ok, "waiting fire must fail StartTriggerFireDelivery")

	// Claim attempt 2 with lease until base+10m.
	claimed, err := cs.ClaimWaitingTriggerFire(ctx, fire.ID, 2, base.Add(10*time.Minute))
	require.NoError(t, err)
	require.True(t, claimed)

	// Stale attempts -> 0 rows.
	ok, err = cs.StartTriggerFireDelivery(ctx, fire.ID, 1, base.Add(time.Minute))
	require.NoError(t, err)
	assert.False(t, ok, "stale attempts must fail StartTriggerFireDelivery")

	// Expired lease (now == lease_until) -> 0 rows.
	ok, err = cs.StartTriggerFireDelivery(ctx, fire.ID, 2, base.Add(10*time.Minute))
	require.NoError(t, err)
	assert.False(t, ok, "expired lease must fail StartTriggerFireDelivery")

	// Live lease + matching attempts + marker nil -> 1 row.
	startAt := base.Add(2 * time.Minute)
	ok, err = cs.StartTriggerFireDelivery(ctx, fire.ID, 2, startAt)
	require.NoError(t, err)
	assert.True(t, ok)

	got, err := cs.GetTriggerFire(ctx, fire.ID)
	require.NoError(t, err)
	require.NotNil(t, got.DeliveryStartedAt)
	assert.Equal(t, startAt.UTC(), got.DeliveryStartedAt.UTC())

	// Second call on already-marked row -> 0 rows.
	ok, err = cs.StartTriggerFireDelivery(ctx, fire.ID, 2, base.Add(3*time.Minute))
	require.NoError(t, err)
	assert.False(t, ok, "already-marked fire must fail StartTriggerFireDelivery")
}

// TestReturnFiringTriggerFireToWaiting_AttemptsFenceAndClearsMarker verifies N4:
// attempts=expectedAttempts fence, clearing delivery_started_at, and keeping
// lease_until non-null.
func TestReturnFiringTriggerFireToWaiting_AttemptsFenceAndClearsMarker(t *testing.T) {
	ctx := context.Background()
	cs := newTestCompositeStore(t)
	base := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

	_, _, _, _, fire := seedD5ReclaimFixture(t, cs, base, base.Add(time.Hour))

	claimed, err := cs.ClaimWaitingTriggerFire(ctx, fire.ID, 2, base.Add(10*time.Minute))
	require.NoError(t, err)
	require.True(t, claimed)

	started, err := cs.StartTriggerFireDelivery(ctx, fire.ID, 2, base.Add(time.Minute))
	require.NoError(t, err)
	require.True(t, started)

	// Stale attempt 1 -> 0 rows; row stays firing with marker intact.
	returned, err := cs.ReturnFiringTriggerFireToWaiting(ctx, fire.ID, 1, "stale return")
	require.NoError(t, err)
	assert.False(t, returned, "stale attempts must fail ReturnFiringTriggerFireToWaiting")

	got, err := cs.GetTriggerFire(ctx, fire.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerFireStatusFiring, got.Status)
	assert.NotNil(t, got.DeliveryStartedAt)

	// Matching attempt 2 -> 1 row; status=waiting, marker cleared, lease_until non-null.
	returned, err = cs.ReturnFiringTriggerFireToWaiting(ctx, fire.ID, 2, "target not running")
	require.NoError(t, err)
	assert.True(t, returned)

	got, err = cs.GetTriggerFire(ctx, fire.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerFireStatusWaiting, got.Status)
	assert.Nil(t, got.DeliveryStartedAt, "ReturnFiringTriggerFireToWaiting must clear delivery_started_at")
	assert.False(t, got.LeaseUntil.IsZero(), "lease_until must remain non-null")
}

// TestFinishClaimedTriggerFire_AttemptsFence verifies N5: FinishClaimedTriggerFire
// enforces attempts=expectedAttempts and rejects negative attempts.
func TestFinishClaimedTriggerFire_AttemptsFence(t *testing.T) {
	ctx := context.Background()
	cs := newTestCompositeStore(t)
	base := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

	_, _, _, targetID, fire := seedD5ReclaimFixture(t, cs, base, base.Add(time.Hour))

	claimed, err := cs.ClaimWaitingTriggerFire(ctx, fire.ID, 2, base.Add(10*time.Minute))
	require.NoError(t, err)
	require.True(t, claimed)

	// Negative expectedAttempts -> ErrInvalidInput.
	_, err = cs.FinishClaimedTriggerFire(ctx, fire.ID, store.TriggerFireStatusFired, "msg-neg", targetID, "", base.Add(time.Minute), -1)
	assert.ErrorIs(t, err, store.ErrInvalidInput)

	// Stale attempt 1 -> 0 rows.
	finished, err := cs.FinishClaimedTriggerFire(ctx, fire.ID, store.TriggerFireStatusFired, "msg-stale", targetID, "", base.Add(time.Minute), 1)
	require.NoError(t, err)
	assert.False(t, finished, "stale attempts must fail FinishClaimedTriggerFire")

	// Matching attempt 2 -> 1 row.
	finished, err = cs.FinishClaimedTriggerFire(ctx, fire.ID, store.TriggerFireStatusFired, "msg-ok", targetID, "", base.Add(2*time.Minute), 2)
	require.NoError(t, err)
	assert.True(t, finished)

	got, err := cs.GetTriggerFire(ctx, fire.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerFireStatusFired, got.Status)
	assert.Equal(t, "msg-ok", got.ResultRef)
}

// TestClaimWaitingTriggerFire_StaleSnapshotRefusedAndInvalidAttemptsRejected
// pins R1 (protocol-table N1): ClaimWaitingTriggerFire rejects attempts <= 0
// and CAS-checks attempts == attempts-1 so a stale-snapshot second claim after
// a committed Return gets 0 rows and cannot share an attempts value with an
// earlier claimer's ambiguous-commit Return retry.
func TestClaimWaitingTriggerFire_StaleSnapshotRefusedAndInvalidAttemptsRejected(t *testing.T) {
	ctx := context.Background()
	cs := newTestCompositeStore(t)
	base := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

	_, _, _, _, fire := seedD5ReclaimFixture(t, cs, base, base.Add(8*time.Hour))

	// Invalid attempts (<= 0) must return ErrInvalidInput rather than silently
	// leaving attempts unchanged.
	for _, bad := range []int{0, -1} {
		ok, err := cs.ClaimWaitingTriggerFire(ctx, fire.ID, bad, base.Add(10*time.Minute))
		assert.ErrorIs(t, err, store.ErrInvalidInput)
		assert.False(t, ok)
	}

	row, err := cs.GetTriggerFire(ctx, fire.ID)
	require.NoError(t, err)
	snapB := row.Attempts // B reads waiting row (attempts=1) and stalls

	// A claims (att=2), gets offline, and commits fenced Return (ambiguous commit
	// from A's perspective, so A will retry Return with att=2 later).
	okA, err := cs.ClaimWaitingTriggerFire(ctx, fire.ID, row.Attempts+1, base.Add(10*time.Minute))
	require.NoError(t, err)
	require.True(t, okA)
	retA, err := cs.ReturnFiringTriggerFireToWaiting(ctx, fire.ID, row.Attempts+1, "target not running")
	require.NoError(t, err)
	require.True(t, retA)

	// B resumes on its stale snapshot (snapB+1 == 2): must affect 0 rows.
	okB, err := cs.ClaimWaitingTriggerFire(ctx, fire.ID, snapB+1, base.Add(10*time.Minute))
	require.NoError(t, err)
	assert.False(t, okB, "stale-snapshot second claim must be refused (0 rows)")

	// Fresh claimer C reads attempts=2, claims att=3, and starts delivery.
	fresh, err := cs.GetTriggerFire(ctx, fire.ID)
	require.NoError(t, err)
	require.Equal(t, 2, fresh.Attempts)
	okC, err := cs.ClaimWaitingTriggerFire(ctx, fire.ID, fresh.Attempts+1, base.Add(15*time.Minute))
	require.NoError(t, err)
	require.True(t, okC)
	startedC, err := cs.StartTriggerFireDelivery(ctx, fire.ID, fresh.Attempts+1, base.Add(time.Minute))
	require.NoError(t, err)
	require.True(t, startedC)

	// A's ambiguous-commit Return retry with att=2 must affect 0 rows and must
	// not disturb C's firing row or its delivery_started_at marker.
	retA2, err := cs.ReturnFiringTriggerFireToWaiting(ctx, fire.ID, row.Attempts+1, "target not running")
	require.NoError(t, err)
	assert.False(t, retA2, "stale claimer's Return retry must affect 0 rows on a newer claim")

	after, err := cs.GetTriggerFire(ctx, fire.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerFireStatusFiring, after.Status)
	assert.Equal(t, 3, after.Attempts)
	assert.NotNil(t, after.DeliveryStartedAt, "C's delivery_started_at marker must remain set")
}

// TestClearDeliveryStartedAt_ParkAndDefer verifies N6: ParkTriggerFireWaiting
// (P1) and DeferTriggerFire (D1) clear delivery_started_at when moving a firing
// row back out of firing.
func TestClearDeliveryStartedAt_ParkAndDefer(t *testing.T) {
	ctx := context.Background()
	cs := newTestCompositeStore(t)
	base := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

	t.Run("ParkTriggerFireWaiting clears delivery_started_at", func(t *testing.T) {
		projID := uuid.NewString()
		trID := uuid.NewString()
		evID := uuid.NewString()
		targetID := uuid.NewString()
		fire := &store.TriggerFire{
			ID:           uuid.NewString(),
			ProjectID:    projID,
			TriggerID:    trID,
			EventID:      evID,
			Subject:      "s-park",
			ActionType:   store.TriggerActionMessage,
			ExecutorKind: "trigger_drainer",
			LeaseUntil:   base.Add(10 * time.Minute),
			StartedAt:    base,
			CreatedAt:    base,
		}
		claimed, _, err := cs.ClaimTriggerFire(ctx, fire)
		require.NoError(t, err)
		require.True(t, claimed)

		started, err := cs.StartTriggerFireDelivery(ctx, fire.ID, 0, base.Add(time.Second))
		require.NoError(t, err)
		require.True(t, started)

		parked, capHit, err := cs.ParkTriggerFireWaiting(ctx, fire.ID, projID, targetID, "target not running", base.Add(time.Hour), 100, 1000)
		require.NoError(t, err)
		require.True(t, parked)
		require.False(t, capHit)

		got, err := cs.GetTriggerFire(ctx, fire.ID)
		require.NoError(t, err)
		assert.Equal(t, store.TriggerFireStatusWaiting, got.Status)
		assert.Nil(t, got.DeliveryStartedAt, "P1 ParkTriggerFireWaiting must clear delivery_started_at")
	})

	t.Run("DeferTriggerFire clears delivery_started_at", func(t *testing.T) {
		markAt := base.Add(time.Second)
		fire := &store.TriggerFire{
			ID:                uuid.NewString(),
			ProjectID:         uuid.NewString(),
			TriggerID:         uuid.NewString(),
			EventID:           uuid.NewString(),
			Subject:           "s-defer",
			ActionType:        store.TriggerActionDispatchAgent,
			ExecutorKind:      "trigger_drainer",
			LeaseUntil:        base.Add(10 * time.Minute),
			StartedAt:         base,
			DeliveryStartedAt: &markAt,
			CreatedAt:         base,
		}
		claimed, _, err := cs.ClaimTriggerFire(ctx, fire)
		require.NoError(t, err)
		require.True(t, claimed)

		deferred, err := cs.DeferTriggerFire(ctx, fire.ID, base.Add(2*time.Second), base.Add(30*time.Second), base.Add(10*time.Minute), "launching")
		require.NoError(t, err)
		require.True(t, deferred)

		got, err := cs.GetTriggerFire(ctx, fire.ID)
		require.NoError(t, err)
		assert.Equal(t, store.TriggerFireStatusDeferred, got.Status)
		assert.Nil(t, got.DeliveryStartedAt)
	})
}

// TestClaimTriggerFireCoalescing_PreservesUnexpectedMarkerAndFailsClosed pins
// O2 (binding arch ruling): C3a (promote coalescing/deferred) and C3b (revive
// reaped-pending) do NOT clear delivery_started_at, so any unexpected marker on
// a promoted row fails closed at N3 (StartTriggerFireDelivery affects 0 rows ->
// LeaseLost, no delivery).
func TestClaimTriggerFireCoalescing_PreservesUnexpectedMarkerAndFailsClosed(t *testing.T) {
	ctx := context.Background()
	cs := newTestCompositeStore(t)
	base := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

	projID := uuid.NewString()
	trID := uuid.NewString()
	evID := uuid.NewString()
	markAt := base.Add(time.Second)

	// Seed a coalescing row whose delivery_started_at is unexpectedly set.
	fire := &store.TriggerFire{
		ID:                uuid.NewString(),
		ProjectID:         projID,
		TriggerID:         trID,
		EventID:           evID,
		Subject:           "s-o2",
		ActionType:        store.TriggerActionMessage,
		Status:            store.TriggerFireStatusCoalescing,
		ExecutorKind:      "trigger_drainer",
		NotBefore:         &base,
		LeaseUntil:        base.Add(10 * time.Minute),
		StartedAt:         base,
		DeliveryStartedAt: &markAt,
		CreatedAt:         base,
	}
	claimed, promoted, _, _, err := cs.ClaimTriggerFireCoalescing(ctx, fire, "coalesced", base, base.Add(time.Minute))
	require.NoError(t, err)
	require.True(t, claimed)
	require.False(t, promoted)

	// Advance past not_before and promote via C3a.
	promoteAt := base.Add(2 * time.Minute)
	fire2 := &store.TriggerFire{
		ID:           uuid.NewString(),
		ProjectID:    projID,
		TriggerID:    trID,
		EventID:      evID,
		Subject:      "s-o2",
		ActionType:   store.TriggerActionMessage,
		ExecutorKind: "trigger_drainer",
		LeaseUntil:   promoteAt.Add(10 * time.Minute),
		StartedAt:    promoteAt,
		CreatedAt:    promoteAt,
	}
	claimed2, promoted2, _, _, err := cs.ClaimTriggerFireCoalescing(ctx, fire2, "coalesced", promoteAt, promoteAt.Add(time.Minute))
	require.NoError(t, err)
	require.True(t, claimed2)
	require.True(t, promoted2)
	assert.NotNil(t, fire2.DeliveryStartedAt, "C3a promote must not clear an unexpected delivery_started_at marker")

	// N3 StartTriggerFireDelivery must fail closed (0 rows -> LeaseLost).
	started, err := cs.StartTriggerFireDelivery(ctx, fire2.ID, fire2.Attempts, promoteAt.Add(time.Second))
	require.NoError(t, err)
	assert.False(t, started, "unexpected marker on promoted row must yield 0 rows at N3 (LeaseLost, no delivery)")

	// C3b (revive reaped-pending -> firing) must also preserve an unexpected marker
	// and fail closed at N3.
	t.Run("C3b revive reaped-pending preserves unexpected marker and fails closed", func(t *testing.T) {
		projB := uuid.NewString()
		trB := uuid.NewString()
		evB := uuid.NewString()
		fireB := &store.TriggerFire{
			ID:                uuid.NewString(),
			ProjectID:         projB,
			TriggerID:         trB,
			EventID:           evB,
			Subject:           "s-o2-c3b",
			ActionType:        store.TriggerActionMessage,
			Status:            store.TriggerFireStatusCoalescing,
			ExecutorKind:      "trigger_drainer",
			NotBefore:         &base,
			LeaseUntil:        base.Add(10 * time.Minute),
			StartedAt:         base,
			DeliveryStartedAt: &markAt,
			CreatedAt:         base,
		}
		claimedB, promotedB, _, _, err := cs.ClaimTriggerFireCoalescing(ctx, fireB, "coalesced", base, base.Add(time.Minute))
		require.NoError(t, err)
		require.True(t, claimedB)
		require.False(t, promotedB)

		// Reap the expired coalescing row so it becomes failed ("hub restarted during coalesce/defer").
		reapAt := base.Add(15 * time.Minute)
		reaped, err := cs.ReapExpiredTriggerFires(ctx, reapAt, 100)
		require.NoError(t, err)
		require.GreaterOrEqual(t, reaped, 1)

		reapedRow, err := cs.GetTriggerFire(ctx, fireB.ID)
		require.NoError(t, err)
		require.Equal(t, store.TriggerFireStatusFailed, reapedRow.Status)
		require.NotNil(t, reapedRow.DeliveryStartedAt)

		// Revive via C3b.
		reviveAt := reapAt.Add(time.Minute)
		fireRev := &store.TriggerFire{
			ID:           uuid.NewString(),
			ProjectID:    projB,
			TriggerID:    trB,
			EventID:      evB,
			Subject:      "s-o2-c3b",
			ActionType:   store.TriggerActionMessage,
			ExecutorKind: "trigger_drainer",
			LeaseUntil:   reviveAt.Add(10 * time.Minute),
			StartedAt:    reviveAt,
			CreatedAt:    reviveAt,
		}
		claimedRev, promotedRev, _, _, err := cs.ClaimTriggerFireCoalescing(ctx, fireRev, "coalesced", reviveAt, reviveAt.Add(time.Minute))
		require.NoError(t, err)
		require.True(t, claimedRev)
		require.True(t, promotedRev)
		assert.NotNil(t, fireRev.DeliveryStartedAt, "C3b revive must not clear an unexpected delivery_started_at marker")

		startedRev, err := cs.StartTriggerFireDelivery(ctx, fireRev.ID, fireRev.Attempts, reviveAt.Add(time.Second))
		require.NoError(t, err)
		assert.False(t, startedRev, "unexpected marker on C3b revived row must yield 0 rows at N3 (LeaseLost, no delivery)")
	})
}

// TestReapExpiredTriggerFires_GateOffBehavesIdenticallyToMain pins N7 gate-off:
// with ReapExpiredTriggerFires (or ReclaimUndelivered: false), an expired
// unmarked retry-drainer row is marked failed "hub restarted during fire"
// (identical to today's reaper), never reclaimed to waiting.
func TestReapExpiredTriggerFires_GateOffBehavesIdenticallyToMain(t *testing.T) {
	ctx := context.Background()
	cs := newTestCompositeStore(t)
	base := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

	_, trID, _, _, fire := seedD5ReclaimFixture(t, cs, base, base.Add(time.Hour))

	claimed, err := cs.ClaimWaitingTriggerFire(ctx, fire.ID, 2, base.Add(10*time.Minute))
	require.NoError(t, err)
	require.True(t, claimed)

	reaped, err := cs.ReapExpiredTriggerFires(ctx, base.Add(15*time.Minute), 100)
	require.NoError(t, err)
	assert.Equal(t, 1, reaped)

	got, err := cs.GetTriggerFire(ctx, fire.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerFireStatusFailed, got.Status, "with gate OFF, reaper must mark expired retry fire failed (never reclaim)")
	assert.Equal(t, "hub restarted during fire", got.Error)
	assert.NotNil(t, got.FinishedAt)

	tr, err := cs.GetTrigger(ctx, trID)
	require.NoError(t, err)
	assert.Equal(t, 1, tr.FireCount)
	assert.Equal(t, 1, tr.ErrorCount)
}

// TestReapExpiredTriggerFires_ReclaimsUndeliveredRetryFire verifies N7 gate-on:
// an expired-lease retry-drainer firing row whose delivery marker is unset and
// whose TTL is live is reclaimed back to waiting without flushing terminal
// counters, and logs reclaimed=1.
func TestReapExpiredTriggerFires_ReclaimsUndeliveredRetryFire(t *testing.T) {
	ctx := context.Background()
	cs := newTestCompositeStore(t)
	logs := captureD5ReapLogs(t)
	base := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

	_, trID, _, _, fire := seedD5ReclaimFixture(t, cs, base, base.Add(time.Hour))

	claimed, err := cs.ClaimWaitingTriggerFire(ctx, fire.ID, 2, base.Add(10*time.Minute))
	require.NoError(t, err)
	require.True(t, claimed)

	reaped, err := cs.ReapExpiredTriggerFiresWithOptions(ctx, base.Add(15*time.Minute), 100, store.ReapTriggerFiresOptions{
		ReclaimUndelivered: true,
	})
	require.NoError(t, err)
	assert.Equal(t, 1, reaped)

	got, err := cs.GetTriggerFire(ctx, fire.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerFireStatusWaiting, got.Status, "undelivered retry fire with live TTL must be reclaimed to waiting")
	assert.Equal(t, "reclaimed: delivery never started", got.Error)
	assert.False(t, got.LeaseUntil.IsZero(), "lease_until must remain non-null")
	assert.Nil(t, got.FinishedAt)

	tr, err := cs.GetTrigger(ctx, trID)
	require.NoError(t, err)
	assert.Equal(t, 0, tr.FireCount, "reclaim is not a terminal outcome and must not flush fire_count")
	assert.Equal(t, 0, tr.ErrorCount, "reclaim is not a terminal outcome and must not flush error_count")

	logs.mu.Lock()
	entries := append([]d5ReapLogEntry(nil), logs.entries...)
	logs.mu.Unlock()
	require.Len(t, entries, 1)
	assert.Equal(t, int64(1), entries[0].firesReaped)
	assert.Equal(t, int64(1), entries[0].reclaimed)
	assert.Equal(t, int64(0), entries[0].failed)
}

// TestReapExpiredTriggerFires_TTLElapsedRetryFireGoesExpired verifies N7
// TTL-elapsed branch: transitions to expired, releases any unbound subject
// claim, flushes trigger counters once, and is idempotent on a second reap.
func TestReapExpiredTriggerFires_TTLElapsedRetryFireGoesExpired(t *testing.T) {
	ctx := context.Background()
	cs := newTestCompositeStore(t)
	base := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

	_, trID, evID, _, fire := seedD5ReclaimFixture(t, cs, base, base.Add(12*time.Minute))

	sc, existing, err := cs.ClaimTriggerSubject(ctx, trID, 0, "s1", evID, fire.ID, base, base.Add(-5*time.Minute))
	require.NoError(t, err)
	require.Nil(t, existing)
	require.NotNil(t, sc)

	claimed, err := cs.ClaimWaitingTriggerFire(ctx, fire.ID, 2, base.Add(10*time.Minute))
	require.NoError(t, err)
	require.True(t, claimed)

	reaped, err := cs.ReapExpiredTriggerFiresWithOptions(ctx, base.Add(15*time.Minute), 100, store.ReapTriggerFiresOptions{
		ReclaimUndelivered: true,
	})
	require.NoError(t, err)
	assert.Equal(t, 1, reaped)

	got, err := cs.GetTriggerFire(ctx, fire.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerFireStatusExpired, got.Status, "TTL-elapsed undelivered retry fire must transition to expired")
	assert.NotNil(t, got.FinishedAt)

	gotClaim, err := cs.TriggerStore.client.TriggerSubjectClaim.Get(ctx, uuid.MustParse(sc.ID))
	require.NoError(t, err)
	assert.Equal(t, store.TriggerSubjectClaimStateReleased, gotClaim.State, "expired reap branch must release active unbound subject claim")
	assert.NotNil(t, gotClaim.ReleasedAt)

	tr, err := cs.GetTrigger(ctx, trID)
	require.NoError(t, err)
	assert.Equal(t, 1, tr.FireCount, "expired reap must flush trigger fire_count once")
	assert.Equal(t, store.TriggerFireStatusExpired, tr.LastFireStatus)
	assert.Equal(t, "offline queue expired", tr.LastFireError)

	// Second reap must not double-flush counters.
	reaped2, err := cs.ReapExpiredTriggerFiresWithOptions(ctx, base.Add(20*time.Minute), 100, store.ReapTriggerFiresOptions{
		ReclaimUndelivered: true,
	})
	require.NoError(t, err)
	assert.Equal(t, 0, reaped2)
	tr2, err := cs.GetTrigger(ctx, trID)
	require.NoError(t, err)
	assert.Equal(t, 1, tr2.FireCount)
	assert.Equal(t, tr.ErrorCount, tr2.ErrorCount)
}

// TestReapExpiredTriggerFires_ReclaimGuardrails verifies N7 guardrails when gate
// is ON: NEVER reclaims marker-set retry claims, first-pass trigger_drainer
// claims, or claims with a bound subject claim (reconciled to fired instead).
func TestReapExpiredTriggerFires_ReclaimGuardrails(t *testing.T) {
	ctx := context.Background()
	cs := newTestCompositeStore(t)
	base := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

	// 1. Marker-set retry-drainer claim -> failed, never reclaimed.
	_, _, _, _, markedFire := seedD5ReclaimFixture(t, cs, base, base.Add(time.Hour))
	claimed, err := cs.ClaimWaitingTriggerFire(ctx, markedFire.ID, 2, base.Add(10*time.Minute))
	require.NoError(t, err)
	require.True(t, claimed)
	started, err := cs.StartTriggerFireDelivery(ctx, markedFire.ID, 2, base.Add(time.Minute))
	require.NoError(t, err)
	require.True(t, started)

	// 2. First-pass claim (executor_kind = trigger_drainer, marker NULL) -> failed, never reclaimed.
	projID := uuid.NewString()
	trID := uuid.NewString()
	require.NoError(t, cs.CreateTrigger(ctx, &store.Trigger{
		ID:             trID,
		ProjectID:      projID,
		Name:           "first-pass-trig-" + trID[:8],
		SourceKind:     store.TriggerSourceKindWebhook,
		SourceID:       uuid.NewString(),
		MatchTypes:     []string{"webhook.received"},
		ActionType:     store.TriggerActionMessage,
		ActionPayload:  `{"agentId":"` + uuid.NewString() + `","message":"hi"}`,
		SubjectDialect: store.TriggerDialectCEL,
		SubjectMode:    store.TriggerSubjectModeNew,
		Status:         store.TriggerStatusActive,
		CreatedAt:      base,
		UpdatedAt:      base,
	}))
	firstPassFire := &store.TriggerFire{
		ID:           uuid.NewString(),
		ProjectID:    projID,
		TriggerID:    trID,
		EventID:      uuid.NewString(),
		Subject:      "s1",
		ActionType:   store.TriggerActionMessage,
		ExecutorKind: "trigger_drainer",
		LeaseUntil:   base.Add(10 * time.Minute),
		StartedAt:    base,
		CreatedAt:    base,
	}
	ok, _, err := cs.ClaimTriggerFire(ctx, firstPassFire)
	require.NoError(t, err)
	require.True(t, ok)

	// 3. Retry-drainer claim with a bound subject claim -> reconciled to fired, never reclaimed.
	projID2, trID2, evID2, _, boundFire := seedD5ReclaimFixture(t, cs, base, base.Add(time.Hour))
	claimed, err = cs.ClaimWaitingTriggerFire(ctx, boundFire.ID, 2, base.Add(10*time.Minute))
	require.NoError(t, err)
	require.True(t, claimed)
	agentID := uuid.NewString()
	require.NoError(t, cs.CreateProject(ctx, &store.Project{ID: projID2, Name: "p2-" + projID2[:8], Slug: "p2-" + projID2[:8]}))
	require.NoError(t, cs.CreateAgent(ctx, &store.Agent{
		ID:        agentID,
		ProjectID: projID2,
		Name:      "bound-agent-" + agentID[:8],
		Slug:      "bound-agent-" + agentID[:8],
		Phase:     string(state.PhaseRunning),
	}))
	sc, existing, err := cs.ClaimTriggerSubject(ctx, trID2, 0, "s1", evID2, boundFire.ID, base, base.Add(-5*time.Minute))
	require.NoError(t, err)
	require.Nil(t, existing)
	bound, err := cs.BindTriggerSubjectClaim(ctx, sc.ID, boundFire.ID, agentID, base.Add(time.Second))
	require.NoError(t, err)
	require.True(t, bound)

	reaped, err := cs.ReapExpiredTriggerFiresWithOptions(ctx, base.Add(15*time.Minute), 100, store.ReapTriggerFiresOptions{
		ReclaimUndelivered: true,
	})
	require.NoError(t, err)
	assert.Equal(t, 3, reaped)

	gotMarked, err := cs.GetTriggerFire(ctx, markedFire.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerFireStatusFailed, gotMarked.Status, "marker-set retry claim must never be reclaimed")

	gotFirstPass, err := cs.GetTriggerFire(ctx, firstPassFire.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerFireStatusFailed, gotFirstPass.Status, "first-pass claim must never be reclaimed")

	gotBound, err := cs.GetTriggerFire(ctx, boundFire.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerFireStatusFired, gotBound.Status, "bound-claim fire must reconcile to fired, not reclaim")
	assert.Equal(t, agentID, gotBound.TargetAgentID)
}

// TestCreateScheduledExecRun_AttemptsFenceRollsBackOnMismatch verifies N10 (X1):
// when ExpectedFireAttempts does not match the firing trigger_fires.attempts,
// CreateScheduledExecRun returns ErrScheduledExecEventClosed and rolls back the
// scheduled_exec_runs insert so 0 runs are persisted and the fire stays firing.
func TestCreateScheduledExecRun_AttemptsFenceRollsBackOnMismatch(t *testing.T) {
	ctx := context.Background()
	cs := newTestCompositeStore(t)
	base := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

	projID := uuid.NewString()
	trID := uuid.NewString()
	evID := uuid.NewString()
	agentID := uuid.NewString()
	require.NoError(t, cs.CreateProject(ctx, &store.Project{ID: projID, Name: "n10-" + projID[:8], Slug: "n10-" + projID[:8]}))
	require.NoError(t, cs.CreateAgent(ctx, &store.Agent{
		ID:        agentID,
		ProjectID: projID,
		Name:      "exec-agent-" + agentID[:8],
		Slug:      "exec-agent-" + agentID[:8],
		Phase:     string(state.PhaseRunning),
	}))
	require.NoError(t, cs.CreateTrigger(ctx, &store.Trigger{
		ID:             trID,
		ProjectID:      projID,
		Name:           "n10-trig-" + trID[:8],
		SourceKind:     store.TriggerSourceKindWebhook,
		SourceID:       uuid.NewString(),
		MatchTypes:     []string{"webhook.received"},
		ActionType:     store.TriggerActionExec,
		ActionPayload:  `{"agentId":"` + agentID + `","command":["echo","ok"]}`,
		SubjectDialect: store.TriggerDialectCEL,
		SubjectMode:    store.TriggerSubjectModeNew,
		Status:         store.TriggerStatusActive,
		CreatedAt:      base,
		UpdatedAt:      base,
	}))

	fire := &store.TriggerFire{
		ID:           uuid.NewString(),
		ProjectID:    projID,
		TriggerID:    trID,
		EventID:      evID,
		Subject:      "s-exec",
		ActionType:   store.TriggerActionExec,
		ExecutorKind: "trigger_drainer",
		Attempts:     2,
		LeaseUntil:   base.Add(10 * time.Minute),
		StartedAt:    base,
		CreatedAt:    base,
	}
	claimed, _, err := cs.ClaimTriggerFire(ctx, fire)
	require.NoError(t, err)
	require.True(t, claimed)

	// Stale ExpectedFireAttempts (1 != 2) -> must return ErrScheduledExecEventClosed and roll back insert.
	staleAtt := 1
	staleRun := &store.ScheduledExecRun{
		FireID:               fire.ID,
		ExpectedFireAttempts: &staleAtt,
		ProjectID:            projID,
		TargetAgentID:        agentID,
		CommandSHA256:        "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		Argc:                 2,
		TimeoutSeconds:       60,
		StartedAt:            base,
		NotAfter:             base.Add(time.Minute),
		LeaseUntil:           base.Add(3 * time.Minute),
		Outcome:              store.ScheduledExecOutcomeStarting,
	}
	err = cs.CreateScheduledExecRun(ctx, staleRun)
	assert.ErrorIs(t, err, store.ErrScheduledExecEventClosed, "stale ExpectedFireAttempts must fail CreateScheduledExecRun")

	_, getErr := cs.GetScheduledExecRun(ctx, fire.ID)
	assert.ErrorIs(t, getErr, store.ErrNotFound, "failed CreateScheduledExecRun must roll back the scheduled_exec_runs insert")

	gotFire, err := cs.GetTriggerFire(ctx, fire.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerFireStatusFiring, gotFire.Status, "trigger_fires row must remain firing after rolled-back exec admission")

	// Matching ExpectedFireAttempts (2 == 2) -> commits run and transitions fire to fired.
	matchAtt := 2
	okRun := *staleRun
	okRun.ExpectedFireAttempts = &matchAtt
	require.NoError(t, cs.CreateScheduledExecRun(ctx, &okRun))

	gotRun, err := cs.GetScheduledExecRun(ctx, fire.ID)
	require.NoError(t, err)
	assert.Equal(t, fire.ID, gotRun.FireID)

	gotFire, err = cs.GetTriggerFire(ctx, fire.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerFireStatusFired, gotFire.Status)
}
