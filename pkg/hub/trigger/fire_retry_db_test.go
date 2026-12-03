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

package trigger_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/durablequeue"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

func setupRealFireRetryStore(t *testing.T) (*entadapter.CompositeStore, string, string) {
	t.Helper()
	ctx := context.Background()
	cs := entadapter.NewCompositeStore(enttest.NewClient(t))
	projID := uuid.NewString()
	require.NoError(t, cs.CreateProject(ctx, &store.Project{
		ID:   projID,
		Name: "retry-proj",
		Slug: "retry-" + projID[:8],
	}))
	epID := uuid.NewString()
	return cs, projID, epID
}

// TestHandleFireRetryItem_ExpiredFiringLeaseBacksOff verifies that when a fire
// is stuck in status=firing with LeaseUntil <= now (before the hourly reaper
// runs), HandleFireRetryItem never returns a past RetryAt that causes
// durablequeue to re-claim the item in a hot loop.
func TestHandleFireRetryItem_ExpiredFiringLeaseBacksOff(t *testing.T) {
	ctx := context.Background()
	cs, projID, epID := setupRealFireRetryStore(t)
	t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	now := t0
	clock := func() time.Time { return now }

	q := durablequeue.NewQueue(cs, durablequeue.WithQueueClock(clock))
	targetID := uuid.NewString()
	tr := &store.Trigger{
		ID:             uuid.NewString(),
		ProjectID:      projID,
		Name:           "expired-lease-backoff-trig",
		SourceKind:     store.TriggerSourceKindWebhook,
		SourceID:       epID,
		MatchTypes:     []string{"webhook.received"},
		ActionType:     store.TriggerActionMessage,
		ActionPayload:  `{"agentId":"` + targetID + `","message":"hi","offline":"queue"}`,
		SubjectDialect: store.TriggerDialectCEL,
		SubjectMode:    store.TriggerSubjectModeNew,
		Status:         store.TriggerStatusActive,
		CreatedAt:      t0,
		UpdatedAt:      t0,
	}
	require.NoError(t, cs.CreateTrigger(ctx, tr))

	ev := &store.TriggerEvent{
		ID:         uuid.NewString(),
		ProjectID:  projID,
		SourceKind: store.TriggerSourceKindWebhook,
		SourceID:   epID,
		Type:       "webhook.received",
		Subject:    "s1",
		DedupKey:   "expired-lease-dedup",
		Status:     store.TriggerEventStatusPending,
		OccurredAt: t0,
		ReceivedAt: t0,
		CreatedAt:  t0,
	}
	require.NoError(t, cs.CreateTriggerEvent(ctx, ev))

	// Create fire in status=firing whose lease expired 1m ago (t0 + 10m), while now = t0 + 11m.
	fire := &store.TriggerFire{
		ID:         uuid.NewString(),
		ProjectID:  projID,
		TriggerID:  tr.ID,
		EventID:    ev.ID,
		Subject:    "s1",
		ActionType: store.TriggerActionMessage,
		LeaseUntil: t0.Add(10 * time.Minute),
		StartedAt:  t0,
		CreatedAt:  t0,
	}
	claimed, _, err := cs.ClaimTriggerFire(ctx, fire)
	require.NoError(t, err)
	require.True(t, claimed)

	payloadBytes, err := json.Marshal(trigger.FireRetryQueuePayload{
		Version: trigger.FireRetryQueuePayloadVersion,
		FireID:  fire.ID,
	})
	require.NoError(t, err)
	_, err = q.Enqueue(ctx, nil, durablequeue.Item{
		Kind:      trigger.FireRetryQueueKind,
		DedupKey:  trigger.FireRetryDedupPrefix + fire.ID,
		ProjectID: projID,
		Payload:   payloadBytes,
		NotBefore: t0.Add(10 * time.Minute),
	})
	require.NoError(t, err)

	// Advance clock past fire.LeaseUntil (before hourly reaper has run).
	now = t0.Add(11 * time.Minute)
	disp, err := trigger.NewDispatcher(trigger.DispatcherConfig{
		Core:  &fakeRetryCore{},
		Store: cs,
		Queue: q,
		Now:   clock,
	})
	require.NoError(t, err)

	rows, err := cs.ClaimDurableItems(ctx, trigger.FireRetryQueueKind, "owner-1", now, now.Add(time.Minute), 10, 5)
	require.NoError(t, err)
	require.Len(t, rows, 1)

	res := disp.HandleFireRetryItem(ctx, durablequeue.Item{
		Seq:      rows[0].Seq,
		Kind:     rows[0].Kind,
		DedupKey: rows[0].DedupKey,
		Payload:  rows[0].Payload,
		Attempts: rows[0].Attempts,
	}, nil)
	assert.False(t, res.Done)
	assert.False(t, res.Permanent)
	assert.True(t, res.RetryAt.After(now), "expected future RetryAt relative to now=%v, got %v", now, res.RetryAt)
	assert.False(t, res.RetryAt.Before(now.Add(trigger.FireRetryInitialBackoff)),
		"expected RetryAt >= now+initialBackoff (%v), got %v", now.Add(trigger.FireRetryInitialBackoff), res.RetryAt)

	held, err := cs.FailDurableItem(ctx, rows[0].Seq, "owner-1", store.DurableQueueFailure{
		CountAttempt:  true,
		Permanent:     res.Permanent,
		NextAttemptAt: res.RetryAt,
	})
	require.NoError(t, err)
	require.True(t, held)

	// Immediately polling again at the same timestamp must NOT re-claim the item.
	rowsAgain, err := cs.ClaimDurableItems(ctx, trigger.FireRetryQueueKind, "owner-1", now, now.Add(time.Minute), 10, 5)
	require.NoError(t, err)
	assert.Empty(t, rowsAgain, "item must back off instead of spinning immediately at fixed now")
}

// TestHandleFireRetryItem_ExpiredFiringLeaseBackoffEscalatesAndCaps verifies
// that expired firing lease retries escalate exponentially with item.Attempts
// and cap at FireRetryMaxBackoff (5m).
func TestHandleFireRetryItem_ExpiredFiringLeaseBackoffEscalatesAndCaps(t *testing.T) {
	ctx := context.Background()
	cs, projID, epID := setupRealFireRetryStore(t)
	t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	now := t0.Add(11 * time.Minute)
	clock := func() time.Time { return now }

	targetID := uuid.NewString()
	tr := &store.Trigger{
		ID:             uuid.NewString(),
		ProjectID:      projID,
		Name:           "expired-lease-escalate-trig",
		SourceKind:     store.TriggerSourceKindWebhook,
		SourceID:       epID,
		MatchTypes:     []string{"webhook.received"},
		ActionType:     store.TriggerActionMessage,
		ActionPayload:  `{"agentId":"` + targetID + `","message":"hi","offline":"queue"}`,
		SubjectDialect: store.TriggerDialectCEL,
		SubjectMode:    store.TriggerSubjectModeNew,
		Status:         store.TriggerStatusActive,
		CreatedAt:      t0,
		UpdatedAt:      t0,
	}
	require.NoError(t, cs.CreateTrigger(ctx, tr))

	ev := &store.TriggerEvent{
		ID:         uuid.NewString(),
		ProjectID:  projID,
		SourceKind: store.TriggerSourceKindWebhook,
		SourceID:   epID,
		Type:       "webhook.received",
		Subject:    "s1",
		DedupKey:   "expired-lease-escalate-dedup",
		Status:     store.TriggerEventStatusPending,
		OccurredAt: t0,
		ReceivedAt: t0,
		CreatedAt:  t0,
	}
	require.NoError(t, cs.CreateTriggerEvent(ctx, ev))

	fire := &store.TriggerFire{
		ID:         uuid.NewString(),
		ProjectID:  projID,
		TriggerID:  tr.ID,
		EventID:    ev.ID,
		Subject:    "s1",
		ActionType: store.TriggerActionMessage,
		LeaseUntil: t0.Add(10 * time.Minute),
		StartedAt:  t0,
		CreatedAt:  t0,
	}
	claimed, _, err := cs.ClaimTriggerFire(ctx, fire)
	require.NoError(t, err)
	require.True(t, claimed)

	disp, err := trigger.NewDispatcher(trigger.DispatcherConfig{
		Core:  &fakeRetryCore{},
		Store: cs,
		Now:   clock,
	})
	require.NoError(t, err)

	payloadBytes, err := json.Marshal(trigger.FireRetryQueuePayload{
		Version: trigger.FireRetryQueuePayloadVersion,
		FireID:  fire.ID,
	})
	require.NoError(t, err)

	res3 := disp.HandleFireRetryItem(ctx, durablequeue.Item{
		Seq:      1,
		Kind:     trigger.FireRetryQueueKind,
		DedupKey: trigger.FireRetryDedupPrefix + fire.ID,
		Payload:  payloadBytes,
		Attempts: 3,
	}, nil)
	assert.False(t, res3.Done)
	assert.False(t, res3.Permanent)
	assert.False(t, res3.RetryAt.Before(now.Add(2*time.Minute)),
		"Attempts=3 expected RetryAt >= now+2m (%v), got %v", now.Add(2*time.Minute), res3.RetryAt)
	assert.Equal(t, now.Add(2*time.Minute), res3.RetryAt)

	resHigh := disp.HandleFireRetryItem(ctx, durablequeue.Item{
		Seq:      1,
		Kind:     trigger.FireRetryQueueKind,
		DedupKey: trigger.FireRetryDedupPrefix + fire.ID,
		Payload:  payloadBytes,
		Attempts: 10,
	}, nil)
	assert.False(t, resHigh.Done)
	assert.False(t, resHigh.Permanent)
	assert.Equal(t, now.Add(trigger.FireRetryMaxBackoff), resHigh.RetryAt,
		"high attempt count must cap at FireRetryMaxBackoff (5m)")
}

// raceExpiredLeaseStore simulates a concurrent worker moving the fire from
// waiting -> firing with an already-expired lease right as ClaimWaitingTriggerFire
// executes.
type raceExpiredLeaseStore struct {
	store.TriggerStore
	expiredLease time.Time
}

func (s *raceExpiredLeaseStore) ClaimWaitingTriggerFire(ctx context.Context, id string, attempts int, _ time.Time) (bool, error) {
	// Transition waiting -> firing with an expired lease, then report !claimed
	// to this caller as if another worker beat us to it.
	if _, err := s.TriggerStore.ClaimWaitingTriggerFire(ctx, id, attempts, s.expiredLease); err != nil {
		return false, err
	}
	return false, nil
}

// TestHandleFireRetryItem_ExpiredFiringLeaseBacksOffOnClaimRace covers the
// second firing-lease RetryAt path where ClaimWaitingTriggerFire returns
// !claimed and re-reads a firing row whose LeaseUntil is already in the past.
func TestHandleFireRetryItem_ExpiredFiringLeaseBacksOffOnClaimRace(t *testing.T) {
	ctx := context.Background()
	cs, projID, epID := setupRealFireRetryStore(t)
	t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	now := t0.Add(11 * time.Minute)
	clock := func() time.Time { return now }

	targetID := uuid.NewString()
	tr := &store.Trigger{
		ID:             uuid.NewString(),
		ProjectID:      projID,
		Name:           "claim-race-backoff-trig",
		SourceKind:     store.TriggerSourceKindWebhook,
		SourceID:       epID,
		MatchTypes:     []string{"webhook.received"},
		ActionType:     store.TriggerActionMessage,
		ActionPayload:  `{"agentId":"` + targetID + `","message":"hi","offline":"queue"}`,
		SubjectDialect: store.TriggerDialectCEL,
		SubjectMode:    store.TriggerSubjectModeNew,
		Status:         store.TriggerStatusActive,
		CreatedAt:      t0,
		UpdatedAt:      t0,
	}
	require.NoError(t, cs.CreateTrigger(ctx, tr))

	ev := &store.TriggerEvent{
		ID:         uuid.NewString(),
		ProjectID:  projID,
		SourceKind: store.TriggerSourceKindWebhook,
		SourceID:   epID,
		Type:       "webhook.received",
		Subject:    "s1",
		DedupKey:   "claim-race-dedup",
		Status:     store.TriggerEventStatusPending,
		OccurredAt: t0,
		ReceivedAt: t0,
		CreatedAt:  t0,
	}
	require.NoError(t, cs.CreateTriggerEvent(ctx, ev))

	fire := &store.TriggerFire{
		ID:         uuid.NewString(),
		ProjectID:  projID,
		TriggerID:  tr.ID,
		EventID:    ev.ID,
		Subject:    "s1",
		ActionType: store.TriggerActionMessage,
		LeaseUntil: t0.Add(10 * time.Minute),
		StartedAt:  t0,
		CreatedAt:  t0,
	}
	claimed, _, err := cs.ClaimTriggerFire(ctx, fire)
	require.NoError(t, err)
	require.True(t, claimed)
	parked, capHit, err := cs.ParkTriggerFireWaiting(ctx, fire.ID, projID, targetID, "target not running", t0.Add(time.Hour), 100, 1000)
	require.NoError(t, err)
	require.True(t, parked)
	require.False(t, capHit)

	raceStore := &raceExpiredLeaseStore{
		TriggerStore: cs,
		expiredLease: t0.Add(10 * time.Minute),
	}
	disp, err := trigger.NewDispatcher(trigger.DispatcherConfig{
		Core:  &fakeRetryCore{},
		Store: raceStore,
		Now:   clock,
	})
	require.NoError(t, err)

	payloadBytes, _ := json.Marshal(trigger.FireRetryQueuePayload{Version: trigger.FireRetryQueuePayloadVersion, FireID: fire.ID})
	res := disp.HandleFireRetryItem(ctx, durablequeue.Item{
		Seq:      1,
		Kind:     trigger.FireRetryQueueKind,
		DedupKey: trigger.FireRetryDedupPrefix + fire.ID,
		Payload:  payloadBytes,
		Attempts: 1,
	}, nil)
	assert.False(t, res.Done)
	assert.False(t, res.Permanent)
	assert.True(t, res.RetryAt.After(now), "expected future RetryAt on claim race, got %v <= %v", res.RetryAt, now)
	assert.False(t, res.RetryAt.Before(now.Add(trigger.FireRetryInitialBackoff)),
		"expected RetryAt >= now+initialBackoff (%v), got %v", now.Add(trigger.FireRetryInitialBackoff), res.RetryAt)
}

// failOnceReturnWaitingStore injects one transient DB error on
// ReturnFiringTriggerFireToWaiting while delegating all other calls to real SQLite.
type failOnceReturnWaitingStore struct {
	store.TriggerStore
	failed atomic.Bool
	calls  atomic.Int32
}

func (s *failOnceReturnWaitingStore) ReturnFiringTriggerFireToWaiting(ctx context.Context, id string, expectedAttempts int, errMsg string) (bool, error) {
	s.calls.Add(1)
	if s.failed.CompareAndSwap(false, true) {
		return false, errors.New("simulated transient DB error")
	}
	return s.TriggerStore.ReturnFiringTriggerFireToWaiting(ctx, id, expectedAttempts, errMsg)
}

// failAfterCommitReturnWaitingStore commits the waiting transition on the first
// call and then returns a simulated wire error, verifying that retry checks the
// persisted status and does not return Done: true when the row is already waiting.
type failAfterCommitReturnWaitingStore struct {
	store.TriggerStore
	failed atomic.Bool
}

func (s *failAfterCommitReturnWaitingStore) ReturnFiringTriggerFireToWaiting(ctx context.Context, id string, expectedAttempts int, errMsg string) (bool, error) {
	if s.failed.CompareAndSwap(false, true) {
		if _, err := s.TriggerStore.ReturnFiringTriggerFireToWaiting(ctx, id, expectedAttempts, errMsg); err != nil {
			return false, err
		}
		return false, errors.New("simulated post-commit connection reset")
	}
	return s.TriggerStore.ReturnFiringTriggerFireToWaiting(ctx, id, expectedAttempts, errMsg)
}

// failOnceThenReapReturnWaitingStore simulates a transient error on the first
// ReturnFiringTriggerFireToWaiting call while the reaper moves the row to
// status=failed before the retry executes, so the retry observes affected==0
// on a terminal row.
type failOnceThenReapReturnWaitingStore struct {
	store.TriggerStore
	reapNow time.Time
	failed  atomic.Bool
}

func (s *failOnceThenReapReturnWaitingStore) ReturnFiringTriggerFireToWaiting(ctx context.Context, id string, expectedAttempts int, errMsg string) (bool, error) {
	if s.failed.CompareAndSwap(false, true) {
		if _, err := s.ReapExpiredTriggerFires(ctx, s.reapNow, 100); err != nil {
			return false, err
		}
		return false, errors.New("simulated transient DB error before reap")
	}
	return s.TriggerStore.ReturnFiringTriggerFireToWaiting(ctx, id, expectedAttempts, errMsg)
}

// cancelOnFirstReturnWaitingStore cancels the caller's context on the first
// ReturnFiringTriggerFireToWaiting call and returns a transient error, verifying
// that subsequent bounded retries re-derive a detached storeWriteContext.
type cancelOnFirstReturnWaitingStore struct {
	store.TriggerStore
	cancel context.CancelFunc
	failed atomic.Bool
}

func (s *cancelOnFirstReturnWaitingStore) ReturnFiringTriggerFireToWaiting(ctx context.Context, id string, expectedAttempts int, errMsg string) (bool, error) {
	if s.failed.CompareAndSwap(false, true) {
		s.cancel()
		return false, errors.New("simulated transient DB error with concurrent cancel")
	}
	return s.TriggerStore.ReturnFiringTriggerFireToWaiting(ctx, id, expectedAttempts, errMsg)
}

// TestHandleFireRetryItem_TransientReturnWaitingErrorRecovers verifies that a
// transient DB error on ReturnFiringTriggerFireToWaiting after Core.Fire returns
// FireStatusWaiting does not strand the fire in status=firing.
func TestHandleFireRetryItem_TransientReturnWaitingErrorRecovers(t *testing.T) {
	t.Run("transient error before commit", func(t *testing.T) {
		ctx := context.Background()
		cs, projID, epID := setupRealFireRetryStore(t)
		t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
		now := t0
		clock := func() time.Time { return now }

		targetID := uuid.NewString()
		tr := &store.Trigger{
			ID:             uuid.NewString(),
			ProjectID:      projID,
			Name:           "return-waiting-recover-trig",
			SourceKind:     store.TriggerSourceKindWebhook,
			SourceID:       epID,
			MatchTypes:     []string{"webhook.received"},
			ActionType:     store.TriggerActionMessage,
			ActionPayload:  `{"agentId":"` + targetID + `","message":"hi","offline":"queue","queueTtlSeconds":3600}`,
			SubjectDialect: store.TriggerDialectCEL,
			SubjectMode:    store.TriggerSubjectModeNew,
			Status:         store.TriggerStatusActive,
			CreatedAt:      t0,
			UpdatedAt:      t0,
		}
		require.NoError(t, cs.CreateTrigger(ctx, tr))

		ev := &store.TriggerEvent{
			ID:         uuid.NewString(),
			ProjectID:  projID,
			SourceKind: store.TriggerSourceKindWebhook,
			SourceID:   epID,
			Type:       "webhook.received",
			Subject:    "s1",
			DedupKey:   "return-waiting-dedup",
			Status:     store.TriggerEventStatusPending,
			OccurredAt: t0,
			ReceivedAt: t0,
			CreatedAt:  t0,
		}
		require.NoError(t, cs.CreateTriggerEvent(ctx, ev))

		fire := &store.TriggerFire{
			ID:         uuid.NewString(),
			ProjectID:  projID,
			TriggerID:  tr.ID,
			EventID:    ev.ID,
			Subject:    "s1",
			ActionType: store.TriggerActionMessage,
			LeaseUntil: t0.Add(10 * time.Minute),
			StartedAt:  t0,
			CreatedAt:  t0,
		}
		claimed, _, err := cs.ClaimTriggerFire(ctx, fire)
		require.NoError(t, err)
		require.True(t, claimed)
		parked, capHit, err := cs.ParkTriggerFireWaiting(ctx, fire.ID, projID, targetID, "target not running", t0.Add(time.Hour), 100, 1000)
		require.NoError(t, err)
		require.True(t, parked)
		require.False(t, capHit)

		faultStore := &failOnceReturnWaitingStore{TriggerStore: cs}
		var online atomic.Bool
		core := &fakeRetryCore{
			fireFn: func(_ context.Context, _ hubfire.FireRequest) hubfire.FireOutcome {
				if !online.Load() {
					return hubfire.FireOutcome{Status: hubfire.FireStatusWaiting, TargetAgentID: targetID, Error: "target not running"}
				}
				return hubfire.FireOutcome{Status: hubfire.FireStatusFired, TargetAgentID: targetID}
			},
		}
		disp, err := trigger.NewDispatcher(trigger.DispatcherConfig{
			Core:  core,
			Store: faultStore,
			Now:   clock,
		})
		require.NoError(t, err)

		payloadBytes, _ := json.Marshal(trigger.FireRetryQueuePayload{Version: trigger.FireRetryQueuePayloadVersion, FireID: fire.ID})
		item := durablequeue.Item{Seq: 1, Kind: trigger.FireRetryQueueKind, DedupKey: trigger.FireRetryDedupPrefix + fire.ID, Payload: payloadBytes}

		// Attempt 1: target offline; first ReturnFiringTriggerFireToWaiting fails transiently, retry succeeds.
		res1 := disp.HandleFireRetryItem(ctx, item, nil)
		require.False(t, res1.Done)
		assert.True(t, res1.RetryAt.After(t0), "expected scheduled retry backoff, got %v", res1.RetryAt)
		assert.Equal(t, int32(1), core.fireCalls.Load())
		assert.Equal(t, int32(2), faultStore.calls.Load(), "expected ReturnFiringTriggerFireToWaiting to retry once after transient failure")

		gotMid, err := cs.GetTriggerFire(ctx, fire.ID)
		require.NoError(t, err)
		assert.Equal(t, store.TriggerFireStatusWaiting, gotMid.Status, "fire must be returned to waiting, not stranded in firing")

		// Target comes online 1 minute later; retry delivers the message.
		online.Store(true)
		now = t0.Add(time.Minute)
		res2 := disp.HandleFireRetryItem(ctx, item, nil)
		require.True(t, res2.Done)
		assert.Equal(t, int32(2), core.fireCalls.Load())

		gotAfter, err := cs.GetTriggerFire(ctx, fire.ID)
		require.NoError(t, err)
		assert.Equal(t, store.TriggerFireStatusFired, gotAfter.Status)

		// Hourly reaper has nothing to kill.
		now = t0.Add(15 * time.Minute)
		reaped, err := cs.ReapExpiredTriggerFires(ctx, now, 100)
		require.NoError(t, err)
		assert.Zero(t, reaped)
	})

	t.Run("transient error after commit does not drop queue item", func(t *testing.T) {
		ctx := context.Background()
		cs, projID, epID := setupRealFireRetryStore(t)
		t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
		now := t0
		clock := func() time.Time { return now }

		targetID := uuid.NewString()
		tr := &store.Trigger{
			ID:             uuid.NewString(),
			ProjectID:      projID,
			Name:           "return-waiting-post-commit-trig",
			SourceKind:     store.TriggerSourceKindWebhook,
			SourceID:       epID,
			MatchTypes:     []string{"webhook.received"},
			ActionType:     store.TriggerActionMessage,
			ActionPayload:  `{"agentId":"` + targetID + `","message":"hi","offline":"queue","queueTtlSeconds":3600}`,
			SubjectDialect: store.TriggerDialectCEL,
			SubjectMode:    store.TriggerSubjectModeNew,
			Status:         store.TriggerStatusActive,
			CreatedAt:      t0,
			UpdatedAt:      t0,
		}
		require.NoError(t, cs.CreateTrigger(ctx, tr))

		ev := &store.TriggerEvent{
			ID:         uuid.NewString(),
			ProjectID:  projID,
			SourceKind: store.TriggerSourceKindWebhook,
			SourceID:   epID,
			Type:       "webhook.received",
			Subject:    "s1",
			DedupKey:   "return-waiting-post-commit-dedup",
			Status:     store.TriggerEventStatusPending,
			OccurredAt: t0,
			ReceivedAt: t0,
			CreatedAt:  t0,
		}
		require.NoError(t, cs.CreateTriggerEvent(ctx, ev))

		fire := &store.TriggerFire{
			ID:         uuid.NewString(),
			ProjectID:  projID,
			TriggerID:  tr.ID,
			EventID:    ev.ID,
			Subject:    "s1",
			ActionType: store.TriggerActionMessage,
			LeaseUntil: t0.Add(10 * time.Minute),
			StartedAt:  t0,
			CreatedAt:  t0,
		}
		claimed, _, err := cs.ClaimTriggerFire(ctx, fire)
		require.NoError(t, err)
		require.True(t, claimed)
		parked, capHit, err := cs.ParkTriggerFireWaiting(ctx, fire.ID, projID, targetID, "target not running", t0.Add(time.Hour), 100, 1000)
		require.NoError(t, err)
		require.True(t, parked)
		require.False(t, capHit)

		faultStore := &failAfterCommitReturnWaitingStore{TriggerStore: cs}
		core := &fakeRetryCore{
			fireFn: func(_ context.Context, _ hubfire.FireRequest) hubfire.FireOutcome {
				return hubfire.FireOutcome{Status: hubfire.FireStatusWaiting, TargetAgentID: targetID, Error: "target not running"}
			},
		}
		disp, err := trigger.NewDispatcher(trigger.DispatcherConfig{
			Core:  core,
			Store: faultStore,
			Now:   clock,
		})
		require.NoError(t, err)

		payloadBytes, _ := json.Marshal(trigger.FireRetryQueuePayload{Version: trigger.FireRetryQueuePayloadVersion, FireID: fire.ID})
		item := durablequeue.Item{Seq: 1, Kind: trigger.FireRetryQueueKind, DedupKey: trigger.FireRetryDedupPrefix + fire.ID, Payload: payloadBytes}

		res := disp.HandleFireRetryItem(ctx, item, nil)
		require.False(t, res.Done, "queue item must stay alive when row is already back in waiting")
		assert.True(t, res.RetryAt.After(t0))

		got, err := cs.GetTriggerFire(ctx, fire.ID)
		require.NoError(t, err)
		assert.Equal(t, store.TriggerFireStatusWaiting, got.Status)
	})

	t.Run("transient error then reaped before retry returns Done", func(t *testing.T) {
		ctx := context.Background()
		cs, projID, epID := setupRealFireRetryStore(t)
		t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
		now := t0
		clock := func() time.Time { return now }

		targetID := uuid.NewString()
		tr := &store.Trigger{
			ID:             uuid.NewString(),
			ProjectID:      projID,
			Name:           "return-waiting-reaped-trig",
			SourceKind:     store.TriggerSourceKindWebhook,
			SourceID:       epID,
			MatchTypes:     []string{"webhook.received"},
			ActionType:     store.TriggerActionMessage,
			ActionPayload:  `{"agentId":"` + targetID + `","message":"hi","offline":"queue","queueTtlSeconds":3600}`,
			SubjectDialect: store.TriggerDialectCEL,
			SubjectMode:    store.TriggerSubjectModeNew,
			Status:         store.TriggerStatusActive,
			CreatedAt:      t0,
			UpdatedAt:      t0,
		}
		require.NoError(t, cs.CreateTrigger(ctx, tr))

		ev := &store.TriggerEvent{
			ID:         uuid.NewString(),
			ProjectID:  projID,
			SourceKind: store.TriggerSourceKindWebhook,
			SourceID:   epID,
			Type:       "webhook.received",
			Subject:    "s1",
			DedupKey:   "return-waiting-reaped-dedup",
			Status:     store.TriggerEventStatusPending,
			OccurredAt: t0,
			ReceivedAt: t0,
			CreatedAt:  t0,
		}
		require.NoError(t, cs.CreateTriggerEvent(ctx, ev))

		fire := &store.TriggerFire{
			ID:         uuid.NewString(),
			ProjectID:  projID,
			TriggerID:  tr.ID,
			EventID:    ev.ID,
			Subject:    "s1",
			ActionType: store.TriggerActionMessage,
			LeaseUntil: t0.Add(10 * time.Minute),
			StartedAt:  t0,
			CreatedAt:  t0,
		}
		claimed, _, err := cs.ClaimTriggerFire(ctx, fire)
		require.NoError(t, err)
		require.True(t, claimed)
		parked, capHit, err := cs.ParkTriggerFireWaiting(ctx, fire.ID, projID, targetID, "target not running", t0.Add(time.Hour), 100, 1000)
		require.NoError(t, err)
		require.True(t, parked)
		require.False(t, capHit)

		faultStore := &failOnceThenReapReturnWaitingStore{
			TriggerStore: cs,
			reapNow:      t0.Add(15 * time.Minute),
		}
		core := &fakeRetryCore{
			fireFn: func(_ context.Context, _ hubfire.FireRequest) hubfire.FireOutcome {
				return hubfire.FireOutcome{Status: hubfire.FireStatusWaiting, TargetAgentID: targetID, Error: "target not running"}
			},
		}
		disp, err := trigger.NewDispatcher(trigger.DispatcherConfig{
			Core:  core,
			Store: faultStore,
			Now:   clock,
		})
		require.NoError(t, err)

		payloadBytes, _ := json.Marshal(trigger.FireRetryQueuePayload{Version: trigger.FireRetryQueuePayloadVersion, FireID: fire.ID})
		item := durablequeue.Item{Seq: 1, Kind: trigger.FireRetryQueueKind, DedupKey: trigger.FireRetryDedupPrefix + fire.ID, Payload: payloadBytes}

		res := disp.HandleFireRetryItem(ctx, item, nil)
		require.True(t, res.Done, "reaped (failed) fire must return Done: true on affected==0 retry")

		got, err := cs.GetTriggerFire(ctx, fire.ID)
		require.NoError(t, err)
		assert.Equal(t, store.TriggerFireStatusFailed, got.Status)
	})

	t.Run("cancellation during retry re-derives detached storeWriteContext", func(t *testing.T) {
		ctx := context.Background()
		cs, projID, epID := setupRealFireRetryStore(t)
		t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
		now := t0
		clock := func() time.Time { return now }

		targetID := uuid.NewString()
		tr := &store.Trigger{
			ID:             uuid.NewString(),
			ProjectID:      projID,
			Name:           "return-waiting-cancel-trig",
			SourceKind:     store.TriggerSourceKindWebhook,
			SourceID:       epID,
			MatchTypes:     []string{"webhook.received"},
			ActionType:     store.TriggerActionMessage,
			ActionPayload:  `{"agentId":"` + targetID + `","message":"hi","offline":"queue","queueTtlSeconds":3600}`,
			SubjectDialect: store.TriggerDialectCEL,
			SubjectMode:    store.TriggerSubjectModeNew,
			Status:         store.TriggerStatusActive,
			CreatedAt:      t0,
			UpdatedAt:      t0,
		}
		require.NoError(t, cs.CreateTrigger(ctx, tr))

		ev := &store.TriggerEvent{
			ID:         uuid.NewString(),
			ProjectID:  projID,
			SourceKind: store.TriggerSourceKindWebhook,
			SourceID:   epID,
			Type:       "webhook.received",
			Subject:    "s1",
			DedupKey:   "return-waiting-cancel-dedup",
			Status:     store.TriggerEventStatusPending,
			OccurredAt: t0,
			ReceivedAt: t0,
			CreatedAt:  t0,
		}
		require.NoError(t, cs.CreateTriggerEvent(ctx, ev))

		fire := &store.TriggerFire{
			ID:         uuid.NewString(),
			ProjectID:  projID,
			TriggerID:  tr.ID,
			EventID:    ev.ID,
			Subject:    "s1",
			ActionType: store.TriggerActionMessage,
			LeaseUntil: t0.Add(10 * time.Minute),
			StartedAt:  t0,
			CreatedAt:  t0,
		}
		claimed, _, err := cs.ClaimTriggerFire(ctx, fire)
		require.NoError(t, err)
		require.True(t, claimed)
		parked, capHit, err := cs.ParkTriggerFireWaiting(ctx, fire.ID, projID, targetID, "target not running", t0.Add(time.Hour), 100, 1000)
		require.NoError(t, err)
		require.True(t, parked)
		require.False(t, capHit)

		reqCtx, cancelReq := context.WithCancel(ctx)
		defer cancelReq()
		faultStore := &cancelOnFirstReturnWaitingStore{
			TriggerStore: cs,
			cancel:       cancelReq,
		}
		core := &fakeRetryCore{
			fireFn: func(_ context.Context, _ hubfire.FireRequest) hubfire.FireOutcome {
				return hubfire.FireOutcome{Status: hubfire.FireStatusWaiting, TargetAgentID: targetID, Error: "target not running"}
			},
		}
		disp, err := trigger.NewDispatcher(trigger.DispatcherConfig{
			Core:  core,
			Store: faultStore,
			Now:   clock,
		})
		require.NoError(t, err)

		payloadBytes, _ := json.Marshal(trigger.FireRetryQueuePayload{Version: trigger.FireRetryQueuePayloadVersion, FireID: fire.ID})
		item := durablequeue.Item{Seq: 1, Kind: trigger.FireRetryQueueKind, DedupKey: trigger.FireRetryDedupPrefix + fire.ID, Payload: payloadBytes}

		res := disp.HandleFireRetryItem(reqCtx, item, nil)
		require.False(t, res.Done)
		assert.True(t, res.RetryAt.After(t0))

		got, err := cs.GetTriggerFire(ctx, fire.ID)
		require.NoError(t, err)
		assert.Equal(t, store.TriggerFireStatusWaiting, got.Status, "fire must be returned to waiting even when caller ctx cancels mid-retry")
	})
}

// TestHandleFireRetryItem_PreservesOverflowPayload verifies that offline retry
// populates PayloadRef, PayloadBytes, and PayloadPreview on FireEvent for
// overflow webhook events (>64 KiB), matching live dispatch.
func TestHandleFireRetryItem_PreservesOverflowPayload(t *testing.T) {
	ctx := context.Background()
	cs, projID, epID := setupRealFireRetryStore(t)
	t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	now := t0
	clock := func() time.Time { return now }

	localStor, err := storage.NewLocal(storage.Config{
		Provider:  storage.ProviderLocal,
		Bucket:    "test-bucket",
		LocalPath: t.TempDir(),
	})
	require.NoError(t, err)

	q := durablequeue.NewQueue(cs, durablequeue.WithQueueClock(clock))
	targetID := uuid.NewString()
	tr := &store.Trigger{
		ID:             uuid.NewString(),
		ProjectID:      projID,
		Name:           "overflow-retry-trig",
		SourceKind:     store.TriggerSourceKindWebhook,
		SourceID:       epID,
		MatchTypes:     []string{"webhook.received"},
		ActionType:     store.TriggerActionMessage,
		ActionPayload:  `{"agentId":"` + targetID + `","message":"new event","offline":"queue"}`,
		SubjectDialect: store.TriggerDialectCEL,
		SubjectMode:    store.TriggerSubjectModeNew,
		Status:         store.TriggerStatusActive,
		CreatedAt:      t0,
		UpdatedAt:      t0,
	}
	require.NoError(t, cs.CreateTrigger(ctx, tr))

	evID := uuid.NewString()
	objPath, err := trigger.OverflowPayloadObjectPath(projID, evID)
	require.NoError(t, err)
	overflowBody := append([]byte(`{"data":"`), append(bytes.Repeat([]byte("a"), 70*1024), []byte(`"}`)...)...)
	_, err = localStor.Upload(ctx, objPath, bytes.NewReader(overflowBody), storage.UploadOptions{ContentType: "application/json"})
	require.NoError(t, err)

	ev := &store.TriggerEvent{
		ID:           evID,
		ProjectID:    projID,
		SourceKind:   store.TriggerSourceKindWebhook,
		SourceID:     epID,
		Type:         "webhook.received",
		Subject:      "s1",
		Payload:      "", // overflow rows store empty inline Payload
		PayloadRef:   objPath,
		PayloadBytes: len(overflowBody),
		DedupKey:     "overflow-retry-dedup",
		Status:       store.TriggerEventStatusPending,
		OccurredAt:   t0,
		ReceivedAt:   t0,
		CreatedAt:    t0,
	}
	require.NoError(t, cs.CreateTriggerEvent(ctx, ev))

	var initialEvent, retryEvent *hubfire.FireEvent
	var retryPhase atomic.Bool
	core := &fakeRetryCore{
		fireFn: func(_ context.Context, req hubfire.FireRequest) hubfire.FireOutcome {
			if !retryPhase.Load() {
				cp := *req.Event
				initialEvent = &cp
				return hubfire.FireOutcome{Status: hubfire.FireStatusWaiting, TargetAgentID: targetID, Error: "target not running"}
			}
			cp := *req.Event
			retryEvent = &cp
			return hubfire.FireOutcome{Status: hubfire.FireStatusFired, TargetAgentID: targetID}
		},
	}
	txRunner := func(txCtx context.Context, fn func(context.Context, store.Tx, store.TriggerStore) error) error {
		return cs.WithTx(txCtx, func(tx store.Store) error { return fn(txCtx, tx, tx) })
	}
	disp, err := trigger.NewDispatcher(trigger.DispatcherConfig{
		Core:     core,
		Store:    cs,
		Storage:  func() storage.Storage { return localStor },
		Queue:    q,
		TxRunner: txRunner,
		Now:      clock,
	})
	require.NoError(t, err)

	// Initial delivery attempt: overflow preview & metadata are populated.
	evPayload, _ := json.Marshal(trigger.EventQueuePayload{Version: trigger.EventQueuePayloadVersion, EventID: ev.ID})
	res1 := disp.HandleItem(ctx, durablequeue.Item{Seq: 1, Kind: trigger.EventQueueKind, DedupKey: ev.ID, Payload: evPayload}, nil)
	require.True(t, res1.Done)
	require.NotNil(t, initialEvent)
	assert.Equal(t, objPath, initialEvent.PayloadRef)
	assert.Equal(t, len(overflowBody), initialEvent.PayloadBytes)
	assert.NotEmpty(t, initialEvent.PayloadPreview)

	// Retry delivery after agent comes online: overflow payload fields must match live dispatch.
	retryPhase.Store(true)
	now = t0.Add(time.Minute)
	rows, err := cs.ClaimDurableItems(ctx, trigger.FireRetryQueueKind, "owner-1", now, now.Add(time.Minute), 10, 5)
	require.NoError(t, err)
	require.Len(t, rows, 1)

	res2 := disp.HandleFireRetryItem(ctx, durablequeue.Item{
		Seq:      rows[0].Seq,
		Kind:     rows[0].Kind,
		DedupKey: rows[0].DedupKey,
		Payload:  rows[0].Payload,
	}, nil)
	require.True(t, res2.Done)
	require.NotNil(t, retryEvent)
	assert.Equal(t, objPath, retryEvent.PayloadRef)
	assert.Equal(t, len(overflowBody), retryEvent.PayloadBytes)
	assert.Equal(t, initialEvent.PayloadPreview, retryEvent.PayloadPreview)
}
