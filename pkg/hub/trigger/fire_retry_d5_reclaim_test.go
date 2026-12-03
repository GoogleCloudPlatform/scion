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
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/durablequeue"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/triggerfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

type alwaysFailReturnWaitingStore struct {
	store.TriggerStore
	fail atomic.Bool
}

func (s *alwaysFailReturnWaitingStore) ReturnFiringTriggerFireToWaiting(ctx context.Context, id string, expectedAttempts int, errMsg string) (bool, error) {
	if s.fail.Load() {
		return false, errors.New("simulated sustained store outage")
	}
	return s.TriggerStore.ReturnFiringTriggerFireToWaiting(ctx, id, expectedAttempts, errMsg)
}

type ambiguousReturnConcurrentClaimStore struct {
	store.TriggerStore
	onFirstReturn func(ctx context.Context) error
	triggered     atomic.Bool
}

func (s *ambiguousReturnConcurrentClaimStore) ReturnFiringTriggerFireToWaiting(ctx context.Context, id string, expectedAttempts int, errMsg string) (bool, error) {
	if s.triggered.CompareAndSwap(false, true) {
		if _, err := s.TriggerStore.ReturnFiringTriggerFireToWaiting(ctx, id, expectedAttempts, errMsg); err != nil {
			return false, err
		}
		if s.onFirstReturn != nil {
			if err := s.onFirstReturn(ctx); err != nil {
				return false, err
			}
		}
		return false, errors.New("simulated post-commit transport error")
	}
	return s.TriggerStore.ReturnFiringTriggerFireToWaiting(ctx, id, expectedAttempts, errMsg)
}

func seedWaitingRetryFire(t *testing.T, cs *entadapter.CompositeStore, projID, epID string, t0, waitUntil time.Time) (tr *store.Trigger, ev *store.TriggerEvent, fire *store.TriggerFire, targetID string) {
	t.Helper()
	ctx := context.Background()
	targetID = uuid.NewString()
	tr = &store.Trigger{
		ID:             uuid.NewString(),
		ProjectID:      projID,
		Name:           "d5-retry-trig-" + uuid.NewString()[:8],
		SourceKind:     store.TriggerSourceKindWebhook,
		SourceID:       epID,
		MatchTypes:     []string{"webhook.received"},
		ActionType:     store.TriggerActionMessage,
		ActionPayload:  `{"agentId":"` + targetID + `","message":"hello","offline":"wait"}`,
		SubjectDialect: store.TriggerDialectCEL,
		SubjectMode:    store.TriggerSubjectModeNew,
		Status:         store.TriggerStatusActive,
		CreatedAt:      t0,
		UpdatedAt:      t0,
	}
	require.NoError(t, cs.CreateTrigger(ctx, tr))

	ev = &store.TriggerEvent{
		ID:         uuid.NewString(),
		ProjectID:  projID,
		SourceKind: store.TriggerSourceKindWebhook,
		SourceID:   epID,
		Type:       "webhook.received",
		Subject:    "s1",
		DedupKey:   "d5-dedup-" + uuid.NewString()[:8],
		Status:     store.TriggerEventStatusPending,
		OccurredAt: t0,
		ReceivedAt: t0,
		CreatedAt:  t0,
	}
	require.NoError(t, cs.CreateTriggerEvent(ctx, ev))

	fire = &store.TriggerFire{
		ID:           uuid.NewString(),
		ProjectID:    projID,
		TriggerID:    tr.ID,
		EventID:      ev.ID,
		Subject:      "s1",
		ActionType:   store.TriggerActionMessage,
		ExecutorKind: "trigger_drainer",
		LeaseUntil:   t0.Add(10 * time.Minute),
		StartedAt:    t0,
		CreatedAt:    t0,
	}
	claimed, _, err := cs.ClaimTriggerFire(ctx, fire)
	require.NoError(t, err)
	require.True(t, claimed)

	parked, capHit, err := cs.ParkTriggerFireWaiting(ctx, fire.ID, projID, targetID, "target not running", waitUntil, 100, 1000)
	require.NoError(t, err)
	require.True(t, parked)
	require.False(t, capHit)
	return tr, ev, fire, targetID
}

// TestSpecularRepro_D5_SustainedReturnWaitingFailureReclaimedAndDeliveredOnce
// reproduces the D5 outage: sustained store failure on ReturnFiringTriggerFireToWaiting
// strands the row firing until lease expiry; with ReclaimFires enabled, the
// reaper reclaims it to waiting, and when the target comes online it is
// delivered EXACTLY once.
func TestSpecularRepro_D5_SustainedReturnWaitingFailureReclaimedAndDeliveredOnce(t *testing.T) {
	ctx := context.Background()
	cs, projID, epID := setupRealFireRetryStore(t)
	t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	now := t0
	clock := func() time.Time { return now }

	_, _, fire, targetID := seedWaitingRetryFire(t, cs, projID, epID, t0, t0.Add(2*time.Hour))

	faultStore := &alwaysFailReturnWaitingStore{TriggerStore: cs}
	faultStore.fail.Store(true)

	var online atomic.Bool
	var delivered atomic.Int32
	core := &fakeRetryCore{
		fireFn: func(fctx context.Context, req hubfire.FireRequest) hubfire.FireOutcome {
			if !online.Load() {
				return hubfire.FireOutcome{Status: hubfire.FireStatusWaiting, TargetAgentID: targetID, Error: "target not running"}
			}
			if req.BeforeDelivery != nil {
				if err := req.BeforeDelivery(fctx); err != nil {
					return hubfire.FireOutcome{Status: hubfire.FireStatusLeaseLost}
				}
			}
			delivered.Add(1)
			return hubfire.FireOutcome{Status: hubfire.FireStatusFired, TargetAgentID: targetID, ResultRef: "msg-delivered-once"}
		},
	}

	disp, err := trigger.NewDispatcher(trigger.DispatcherConfig{
		Core:  core,
		Store: faultStore,
		Now:   clock,
	})
	require.NoError(t, err)

	payloadBytes, _ := json.Marshal(trigger.FireRetryQueuePayload{Version: trigger.FireRetryQueuePayloadVersion, FireID: fire.ID})
	item := durablequeue.Item{Seq: 1, Kind: trigger.FireRetryQueueKind, DedupKey: trigger.FireRetryDedupPrefix + fire.ID, Payload: payloadBytes, Attempts: 1}

	res1 := disp.HandleFireRetryItem(ctx, item, nil)
	assert.False(t, res1.Done)
	require.Error(t, res1.Err)
	assert.Equal(t, int32(0), delivered.Load())

	gotStuck, err := cs.GetTriggerFire(ctx, fire.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerFireStatusFiring, gotStuck.Status)
	assert.Nil(t, gotStuck.DeliveryStartedAt, "offline attempt must leave delivery_started_at unset")

	// Lease expires -> reaper (with ReclaimFires=true) reclaims to waiting.
	faultStore.fail.Store(false)
	now = t0.Add(15 * time.Minute)
	mres, err := trigger.RunMaintenanceWithStorage(ctx, cs, nil, now, trigger.MaintenanceOptions{ReclaimFires: true})
	require.NoError(t, err)
	assert.Equal(t, 1, mres.FiresReaped)

	gotReclaimed, err := cs.GetTriggerFire(ctx, fire.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerFireStatusWaiting, gotReclaimed.Status)

	// Target comes online -> retry delivers exactly once.
	online.Store(true)
	now = t0.Add(16 * time.Minute)
	res2 := disp.HandleFireRetryItem(ctx, item, nil)
	assert.True(t, res2.Done)
	assert.NoError(t, res2.Err)
	assert.Equal(t, int32(1), delivered.Load())

	gotFinal, err := cs.GetTriggerFire(ctx, fire.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerFireStatusFired, gotFinal.Status)
	assert.NotNil(t, gotFinal.DeliveryStartedAt)
}

// TestRunMaintenanceWithStorage_ReclaimFiresGate pins the gate-off vs gate-on
// contract through RunMaintenanceWithStorage: ReclaimFires=false marks an
// expired unmarked retry fire failed (identical to main); ReclaimFires=true
// reclaims it to waiting.
func TestRunMaintenanceWithStorage_ReclaimFiresGate(t *testing.T) {
	ctx := context.Background()
	cs, projID, epID := setupRealFireRetryStore(t)
	t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

	_, _, fireOff, _ := seedWaitingRetryFire(t, cs, projID, epID, t0, t0.Add(2*time.Hour))
	claimed, err := cs.ClaimWaitingTriggerFire(ctx, fireOff.ID, 2, t0.Add(10*time.Minute))
	require.NoError(t, err)
	require.True(t, claimed)

	mresOff, err := trigger.RunMaintenanceWithStorage(ctx, cs, nil, t0.Add(15*time.Minute), trigger.MaintenanceOptions{ReclaimFires: false})
	require.NoError(t, err)
	assert.Equal(t, 1, mresOff.FiresReaped)

	gotOff, err := cs.GetTriggerFire(ctx, fireOff.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerFireStatusFailed, gotOff.Status, "gate OFF must keep existing reaper behavior (failed)")
	assert.Equal(t, "hub restarted during fire", gotOff.Error)

	_, _, fireOn, _ := seedWaitingRetryFire(t, cs, projID, epID, t0, t0.Add(2*time.Hour))
	claimed, err = cs.ClaimWaitingTriggerFire(ctx, fireOn.ID, 2, t0.Add(10*time.Minute))
	require.NoError(t, err)
	require.True(t, claimed)

	mresOn, err := trigger.RunMaintenanceWithStorage(ctx, cs, nil, t0.Add(15*time.Minute), trigger.MaintenanceOptions{ReclaimFires: true})
	require.NoError(t, err)
	assert.Equal(t, 1, mresOn.FiresReaped)

	gotOn, err := cs.GetTriggerFire(ctx, fireOn.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerFireStatusWaiting, gotOn.Status, "gate ON must reclaim unmarked retry fire to waiting")
}

// TestHandleFireRetryItem_AmbiguousReturnCommitNoDoubleDelivery reproduces F2a.
func TestHandleFireRetryItem_AmbiguousReturnCommitNoDoubleDelivery(t *testing.T) {
	ctx := context.Background()
	cs, projID, epID := setupRealFireRetryStore(t)
	t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

	_, _, fire, targetID := seedWaitingRetryFire(t, cs, projID, epID, t0, t0.Add(time.Hour))

	var delivered atomic.Int32
	faultStore := &ambiguousReturnConcurrentClaimStore{
		TriggerStore: cs,
		onFirstReturn: func(fctx context.Context) error {
			ok, err := cs.ClaimWaitingTriggerFire(fctx, fire.ID, 3, t0.Add(20*time.Minute))
			if err != nil || !ok {
				return errors.New("expected worker 2 to claim attempt 3")
			}
			started, err := cs.StartTriggerFireDelivery(fctx, fire.ID, 3, t0.Add(time.Second))
			if err != nil || !started {
				return errors.New("expected worker 2 to commit delivery marker")
			}
			delivered.Add(1)
			return nil
		},
	}

	core := &fakeRetryCore{
		fireFn: func(_ context.Context, _ hubfire.FireRequest) hubfire.FireOutcome {
			return hubfire.FireOutcome{Status: hubfire.FireStatusWaiting, TargetAgentID: targetID, Error: "target not running"}
		},
	}

	disp, err := trigger.NewDispatcher(trigger.DispatcherConfig{
		Core:  core,
		Store: faultStore,
		Now:   func() time.Time { return t0 },
	})
	require.NoError(t, err)

	payloadBytes, _ := json.Marshal(trigger.FireRetryQueuePayload{Version: trigger.FireRetryQueuePayloadVersion, FireID: fire.ID})
	item := durablequeue.Item{Seq: 1, Kind: trigger.FireRetryQueueKind, DedupKey: trigger.FireRetryDedupPrefix + fire.ID, Payload: payloadBytes, Attempts: 1}

	res := disp.HandleFireRetryItem(ctx, item, nil)
	got, err := cs.GetTriggerFire(ctx, fire.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerFireStatusFiring, got.Status, "fenced retry must not overwrite worker 2's firing row back to waiting")
	assert.Equal(t, 3, got.Attempts)
	assert.NotNil(t, got.DeliveryStartedAt)
	assert.False(t, res.Done, "fenced return on a non-terminal row must return retry, not Done")
	assert.Equal(t, int32(1), delivered.Load())
}

// TestHandleFireRetryItem_StaleStartDeliveryHijackNoDoubleDelivery reproduces F2b.
func TestHandleFireRetryItem_StaleStartDeliveryHijackNoDoubleDelivery(t *testing.T) {
	ctx := context.Background()
	cs, projID, epID := setupRealFireRetryStore(t)
	t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

	var clockMu sync.Mutex
	curNow := t0
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curNow
	}
	setNow := func(ts time.Time) {
		clockMu.Lock()
		curNow = ts
		clockMu.Unlock()
	}

	_, _, fire, targetID := seedWaitingRetryFire(t, cs, projID, epID, t0, t0.Add(time.Hour))

	w1EnteredFire := make(chan struct{})
	w1Resume := make(chan struct{})
	var delivered atomic.Int32
	var w1LeaseLost atomic.Bool

	core := &fakeRetryCore{
		fireFn: func(fctx context.Context, req hubfire.FireRequest) hubfire.FireOutcome {
			if req.Attempts == 2 {
				close(w1EnteredFire)
				<-w1Resume
			}
			if req.BeforeDelivery != nil {
				if err := req.BeforeDelivery(fctx); err != nil {
					if req.Attempts == 2 {
						w1LeaseLost.Store(true)
					}
					return hubfire.FireOutcome{Status: hubfire.FireStatusLeaseLost}
				}
			}
			delivered.Add(1)
			return hubfire.FireOutcome{Status: hubfire.FireStatusFired, TargetAgentID: targetID, ResultRef: "msg-once"}
		},
	}

	disp, err := trigger.NewDispatcher(trigger.DispatcherConfig{
		Core:  core,
		Store: cs,
		Now:   clock,
	})
	require.NoError(t, err)

	payloadBytes, _ := json.Marshal(trigger.FireRetryQueuePayload{Version: trigger.FireRetryQueuePayloadVersion, FireID: fire.ID})
	item1 := durablequeue.Item{Seq: 1, Kind: trigger.FireRetryQueueKind, DedupKey: trigger.FireRetryDedupPrefix + fire.ID, Payload: payloadBytes, Attempts: 1}

	w1ResCh := make(chan durablequeue.Result, 1)
	go func() {
		w1ResCh <- disp.HandleFireRetryItem(ctx, item1, nil)
	}()

	<-w1EnteredFire

	setNow(t0.Add(15 * time.Minute))
	reaped, err := cs.ReapExpiredTriggerFiresWithOptions(ctx, clock(), 100, store.ReapTriggerFiresOptions{ReclaimUndelivered: true})
	require.NoError(t, err)
	require.Equal(t, 1, reaped)

	claimed2, err := cs.ClaimWaitingTriggerFire(ctx, fire.ID, 3, clock().Add(10*time.Minute))
	require.NoError(t, err)
	require.True(t, claimed2)

	close(w1Resume)
	w1Res := <-w1ResCh
	assert.True(t, w1LeaseLost.Load())
	assert.False(t, w1Res.Done)
	assert.Equal(t, int32(0), delivered.Load())

	gotMid, err := cs.GetTriggerFire(ctx, fire.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerFireStatusFiring, gotMid.Status)
	assert.Equal(t, 3, gotMid.Attempts)
	assert.Nil(t, gotMid.DeliveryStartedAt)

	started2, err := cs.StartTriggerFireDelivery(ctx, fire.ID, 3, clock().Add(time.Second))
	require.NoError(t, err)
	require.True(t, started2)
	delivered.Add(1)
	fin2, err := cs.FinishClaimedTriggerFire(ctx, fire.ID, store.TriggerFireStatusFired, "msg-once", targetID, "", clock().Add(2*time.Second), 3)
	require.NoError(t, err)
	require.True(t, fin2)

	assert.Equal(t, int32(1), delivered.Load())
}

// TestHandleFireRetryItem_CrashAfterMarkerBeforeDeliveryFailsNeverDoubleDelivers
// verifies that a crash after StartTriggerFireDelivery causes the reaper (even
// with ReclaimUndelivered=true) to mark the row failed, never reclaiming it.
func TestHandleFireRetryItem_CrashAfterMarkerBeforeDeliveryFailsNeverDoubleDelivers(t *testing.T) {
	ctx := context.Background()
	cs, projID, epID := setupRealFireRetryStore(t)
	t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

	_, _, fire, _ := seedWaitingRetryFire(t, cs, projID, epID, t0, t0.Add(time.Hour))

	claimed, err := cs.ClaimWaitingTriggerFire(ctx, fire.ID, 2, t0.Add(10*time.Minute))
	require.NoError(t, err)
	require.True(t, claimed)

	started, err := cs.StartTriggerFireDelivery(ctx, fire.ID, 2, t0.Add(time.Minute))
	require.NoError(t, err)
	require.True(t, started)

	reaped, err := cs.ReapExpiredTriggerFiresWithOptions(ctx, t0.Add(15*time.Minute), 100, store.ReapTriggerFiresOptions{ReclaimUndelivered: true})
	require.NoError(t, err)
	assert.Equal(t, 1, reaped)

	got, err := cs.GetTriggerFire(ctx, fire.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerFireStatusFailed, got.Status)
	assert.Equal(t, "hub restarted during fire", got.Error)
}

// TestHandleFireRetryItem_LeaseLostHasNoSideEffect verifies FireStatusLeaseLost
// leaves the row untouched, flushes 0 counters, and waits until lease_until.
func TestHandleFireRetryItem_LeaseLostHasNoSideEffect(t *testing.T) {
	ctx := context.Background()
	cs, projID, epID := setupRealFireRetryStore(t)
	t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

	tr, _, fire, _ := seedWaitingRetryFire(t, cs, projID, epID, t0, t0.Add(time.Hour))

	core := &fakeRetryCore{
		fireFn: func(_ context.Context, _ hubfire.FireRequest) hubfire.FireOutcome {
			return hubfire.FireOutcome{Status: hubfire.FireStatusLeaseLost}
		},
	}

	disp, err := trigger.NewDispatcher(trigger.DispatcherConfig{
		Core:  core,
		Store: cs,
		Now:   func() time.Time { return t0 },
	})
	require.NoError(t, err)

	payloadBytes, _ := json.Marshal(trigger.FireRetryQueuePayload{Version: trigger.FireRetryQueuePayloadVersion, FireID: fire.ID})
	item := durablequeue.Item{Seq: 1, Kind: trigger.FireRetryQueueKind, DedupKey: trigger.FireRetryDedupPrefix + fire.ID, Payload: payloadBytes, Attempts: 1}

	res := disp.HandleFireRetryItem(ctx, item, nil)
	assert.False(t, res.Done)
	assert.False(t, res.RetryAt.IsZero())

	got, err := cs.GetTriggerFire(ctx, fire.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerFireStatusFiring, got.Status)
	assert.Nil(t, got.FinishedAt)
	assert.Equal(t, got.LeaseUntil, res.RetryAt)

	gotTr, err := cs.GetTrigger(ctx, tr.ID)
	require.NoError(t, err)
	assert.Equal(t, 0, gotTr.FireCount)
	assert.Equal(t, 0, gotTr.ErrorCount)
}

// TestDispatcher_FirstPassBeforeDeliverySetsMarkerAndLeaseLostLeavesRowUntouched
// pins first-pass BeforeDelivery gate wiring and LeaseLost handling.
func TestDispatcher_FirstPassBeforeDeliverySetsMarkerAndLeaseLostLeavesRowUntouched(t *testing.T) {
	ctx := context.Background()

	seedFirstPassEvent := func(t *testing.T, cs *entadapter.CompositeStore, projID, epID string, now time.Time) (*store.Trigger, *store.TriggerEvent, string) {
		t.Helper()
		targetID := uuid.NewString()
		trID := uuid.NewString()
		tr := &store.Trigger{
			ID:             trID,
			ProjectID:      projID,
			Name:           "first-pass-gate-" + trID[:8],
			SourceKind:     store.TriggerSourceKindWebhook,
			SourceID:       epID,
			MatchTypes:     []string{"webhook.received"},
			ActionType:     store.TriggerActionMessage,
			ActionPayload:  `{"agentId":"` + targetID + `","message":"hello","offline":"wait"}`,
			SubjectDialect: store.TriggerDialectCEL,
			SubjectMode:    store.TriggerSubjectModeNew,
			Status:         store.TriggerStatusActive,
			CreatedAt:      now,
			UpdatedAt:      now,
		}
		require.NoError(t, cs.CreateTrigger(ctx, tr))

		ev := &store.TriggerEvent{
			ID:         uuid.NewString(),
			ProjectID:  projID,
			SourceKind: store.TriggerSourceKindWebhook,
			SourceID:   epID,
			Type:       "webhook.received",
			Subject:    "s-first-pass",
			DedupKey:   "fp-dedup-" + uuid.NewString()[:8],
			Status:     store.TriggerEventStatusPending,
			OccurredAt: now,
			ReceivedAt: now,
			CreatedAt:  now,
		}
		require.NoError(t, cs.CreateTriggerEvent(ctx, ev))
		return tr, ev, targetID
	}

	t.Run("delivered first-pass fire sets delivery_started_at", func(t *testing.T) {
		cs, projID, epID := setupRealFireRetryStore(t)
		t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
		_, ev, targetID := seedFirstPassEvent(t, cs, projID, epID, t0)

		var sawBeforeDelivery atomic.Bool
		core := &fakeRetryCore{
			fireFn: func(fctx context.Context, req hubfire.FireRequest) hubfire.FireOutcome {
				if req.BeforeDelivery != nil {
					sawBeforeDelivery.Store(true)
					if err := req.BeforeDelivery(fctx); err != nil {
						return hubfire.FireOutcome{Status: hubfire.FireStatusLeaseLost}
					}
				}
				return hubfire.FireOutcome{Status: hubfire.FireStatusFired, TargetAgentID: targetID, ResultRef: "msg-fp-1"}
			},
		}

		disp, err := trigger.NewDispatcher(trigger.DispatcherConfig{
			Core:  core,
			Store: cs,
			Now:   func() time.Time { return t0 },
		})
		require.NoError(t, err)

		raw, err := json.Marshal(trigger.EventQueuePayload{Version: 1, EventID: ev.ID})
		require.NoError(t, err)
		res := disp.HandleItem(ctx, durablequeue.Item{Seq: 1, Kind: trigger.EventQueueKind, DedupKey: ev.ID, ProjectID: projID, Payload: raw}, nil)
		assert.True(t, res.Done)
		assert.NoError(t, res.Err)
		assert.True(t, sawBeforeDelivery.Load())

		fires, err := cs.ListTriggerFires(ctx, store.TriggerFireFilter{EventID: ev.ID}, store.ListOptions{})
		require.NoError(t, err)
		require.Len(t, fires.Items, 1)
		assert.Equal(t, store.TriggerFireStatusFired, fires.Items[0].Status)
		assert.NotNil(t, fires.Items[0].DeliveryStartedAt)
	})

	t.Run("first-pass FireStatusLeaseLost leaves row firing and untouched", func(t *testing.T) {
		cs, projID, epID := setupRealFireRetryStore(t)
		t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
		tr, ev, _ := seedFirstPassEvent(t, cs, projID, epID, t0)

		core := &fakeRetryCore{
			fireFn: func(_ context.Context, req hubfire.FireRequest) hubfire.FireOutcome {
				require.NotNil(t, req.BeforeDelivery)
				return hubfire.FireOutcome{Status: hubfire.FireStatusLeaseLost}
			},
		}

		disp, err := trigger.NewDispatcher(trigger.DispatcherConfig{
			Core:  core,
			Store: cs,
			Now:   func() time.Time { return t0 },
		})
		require.NoError(t, err)

		raw, err := json.Marshal(trigger.EventQueuePayload{Version: 1, EventID: ev.ID})
		require.NoError(t, err)
		res := disp.HandleItem(ctx, durablequeue.Item{Seq: 2, Kind: trigger.EventQueueKind, DedupKey: ev.ID, ProjectID: projID, Payload: raw}, nil)
		assert.True(t, res.Done)
		assert.NoError(t, res.Err)

		fires, err := cs.ListTriggerFires(ctx, store.TriggerFireFilter{EventID: ev.ID}, store.ListOptions{})
		require.NoError(t, err)
		require.Len(t, fires.Items, 1)
		assert.Equal(t, store.TriggerFireStatusFiring, fires.Items[0].Status)
		assert.Nil(t, fires.Items[0].FinishedAt)

		gotTr, err := cs.GetTrigger(ctx, tr.ID)
		require.NoError(t, err)
		assert.Equal(t, 0, gotTr.FireCount)
		assert.Equal(t, 0, gotTr.ErrorCount)
	})
}

// TestHandleFireRetryItem_FencedOutcomeWhileWaitingReturnsRetryWithBackoff pins
// retry-with-backoff when a fenced outcome observes status=waiting and the
// post-ambiguity attempts check.
func TestHandleFireRetryItem_FencedOutcomeWhileWaitingReturnsRetryWithBackoff(t *testing.T) {
	ctx := context.Background()

	t.Run("reclaimed to waiting then fenced return retries with backoff", func(t *testing.T) {
		cs, projID, epID := setupRealFireRetryStore(t)
		t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
		now := t0
		_, _, fire, targetID := seedWaitingRetryFire(t, cs, projID, epID, t0, t0.Add(2*time.Hour))

		core := &fakeRetryCore{
			fireFn: func(_ context.Context, _ hubfire.FireRequest) hubfire.FireOutcome {
				now = t0.Add(15 * time.Minute)
				reaped, err := cs.ReapExpiredTriggerFiresWithOptions(ctx, now, 100, store.ReapTriggerFiresOptions{ReclaimUndelivered: true})
				require.NoError(t, err)
				require.Equal(t, 1, reaped)
				return hubfire.FireOutcome{Status: hubfire.FireStatusWaiting, TargetAgentID: targetID, Error: "target not running"}
			},
		}

		disp, err := trigger.NewDispatcher(trigger.DispatcherConfig{
			Core:  core,
			Store: cs,
			Now:   func() time.Time { return now },
		})
		require.NoError(t, err)

		payloadBytes, _ := json.Marshal(trigger.FireRetryQueuePayload{Version: trigger.FireRetryQueuePayloadVersion, FireID: fire.ID})
		item := durablequeue.Item{Seq: 1, Kind: trigger.FireRetryQueueKind, DedupKey: trigger.FireRetryDedupPrefix + fire.ID, Payload: payloadBytes, Attempts: 1}

		res := disp.HandleFireRetryItem(ctx, item, nil)
		assert.False(t, res.Done)
		require.Error(t, res.Err)
		assert.ErrorContains(t, res.Err, "fenced")
		wantMinRetry := now.Add(trigger.FireRetryBackoff(2))
		assert.False(t, res.RetryAt.Before(wantMinRetry))
	})

	t.Run("ambiguous return retry sees newer attempt in waiting and treats as fenced", func(t *testing.T) {
		cs, projID, epID := setupRealFireRetryStore(t)
		t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
		_, _, fire, targetID := seedWaitingRetryFire(t, cs, projID, epID, t0, t0.Add(2*time.Hour))

		faultStore := &ambiguousReturnConcurrentClaimStore{
			TriggerStore: cs,
			onFirstReturn: func(fctx context.Context) error {
				ok, err := cs.ClaimWaitingTriggerFire(fctx, fire.ID, 3, t0.Add(20*time.Minute))
				if err != nil || !ok {
					return errors.New("expected worker 2 to claim attempt 3")
				}
				ok, err = cs.ReturnFiringTriggerFireToWaiting(fctx, fire.ID, 3, "target not running")
				if err != nil || !ok {
					return errors.New("expected worker 2 to return attempt 3 to waiting")
				}
				return nil
			},
		}

		core := &fakeRetryCore{
			fireFn: func(_ context.Context, _ hubfire.FireRequest) hubfire.FireOutcome {
				return hubfire.FireOutcome{Status: hubfire.FireStatusWaiting, TargetAgentID: targetID, Error: "target not running"}
			},
		}

		disp, err := trigger.NewDispatcher(trigger.DispatcherConfig{
			Core:  core,
			Store: faultStore,
			Now:   func() time.Time { return t0 },
		})
		require.NoError(t, err)

		payloadBytes, _ := json.Marshal(trigger.FireRetryQueuePayload{Version: trigger.FireRetryQueuePayloadVersion, FireID: fire.ID})
		item := durablequeue.Item{Seq: 1, Kind: trigger.FireRetryQueueKind, DedupKey: trigger.FireRetryDedupPrefix + fire.ID, Payload: payloadBytes, Attempts: 1}

		res := disp.HandleFireRetryItem(ctx, item, nil)
		assert.False(t, res.Done)
		require.Error(t, res.Err)
		assert.ErrorContains(t, res.Err, "fenced")
		wantMinRetry := t0.Add(trigger.FireRetryBackoff(2))
		assert.False(t, res.RetryAt.Before(wantMinRetry))
	})
}

// TestHandleFireRetryItem_PriorDeliveryDetectedFailsTerminallyNeverRedelivers
// pins N9 (O7 shape): when a waiting row has delivery_started_at non-NULL, the
// retry drainer refuses to re-deliver (0 Core.Fire calls), finishes the row
// terminally as failed / prior_delivery_detected, flushes counters once, and
// emits a content-free Warn log with IDs only.
func TestHandleFireRetryItem_PriorDeliveryDetectedFailsTerminallyNeverRedelivers(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)
	projID := uuid.NewString()
	require.NoError(t, cs.CreateProject(ctx, &store.Project{ID: projID, Name: "n9-proj", Slug: "n9-" + projID[:8]}))
	epID := uuid.NewString()
	t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

	tr, _, fire, _ := seedWaitingRetryFire(t, cs, projID, epID, t0, t0.Add(2*time.Hour))

	claimed, err := cs.ClaimWaitingTriggerFire(ctx, fire.ID, 2, t0.Add(10*time.Minute))
	require.NoError(t, err)
	require.True(t, claimed)
	started, err := cs.StartTriggerFireDelivery(ctx, fire.ID, 2, t0.Add(time.Minute))
	require.NoError(t, err)
	require.True(t, started)

	// Simulate an unfenced writer resetting firing -> waiting leaving delivery_started_at set.
	uid := uuid.MustParse(fire.ID)
	n, err := client.TriggerFire.Update().
		Where(triggerfire.IDEQ(uid), triggerfire.StatusEQ(store.TriggerFireStatusFiring)).
		SetStatus(store.TriggerFireStatusWaiting).
		ClearFinishedAt().
		SetError("target not running").
		Save(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, n)

	var fireCalls atomic.Int32
	core := &fakeRetryCore{
		fireFn: func(_ context.Context, _ hubfire.FireRequest) hubfire.FireOutcome {
			fireCalls.Add(1)
			return hubfire.FireOutcome{Status: hubfire.FireStatusFired}
		},
	}

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))

	disp, err := trigger.NewDispatcher(trigger.DispatcherConfig{
		Core:   core,
		Store:  cs,
		Logger: logger,
		Now:    func() time.Time { return t0.Add(2 * time.Minute) },
	})
	require.NoError(t, err)

	payloadBytes, _ := json.Marshal(trigger.FireRetryQueuePayload{Version: trigger.FireRetryQueuePayloadVersion, FireID: fire.ID})
	item := durablequeue.Item{Seq: 1, Kind: trigger.FireRetryQueueKind, DedupKey: trigger.FireRetryDedupPrefix + fire.ID, Payload: payloadBytes, Attempts: 1}

	res := disp.HandleFireRetryItem(ctx, item, nil)
	assert.True(t, res.Done)
	assert.NoError(t, res.Err)
	assert.Equal(t, int32(0), fireCalls.Load())

	got, err := cs.GetTriggerFire(ctx, fire.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerFireStatusFailed, got.Status)
	assert.Equal(t, trigger.ErrFirePriorDeliveryDetected, got.Error)
	assert.NotNil(t, got.FinishedAt)

	gotTr, err := cs.GetTrigger(ctx, tr.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, gotTr.FireCount)
	assert.Equal(t, 1, gotTr.ErrorCount)
	assert.Equal(t, store.TriggerFireStatusFailed, gotTr.LastFireStatus)
	assert.Equal(t, trigger.ErrFirePriorDeliveryDetected, gotTr.LastFireError)

	assert.Contains(t, logBuf.String(), fire.ID)
	assert.Contains(t, logBuf.String(), tr.ID)
}

type recordedFireMetric struct {
	actionType string
	status     string
	skipReason string
}

type spyDispatcherMetrics struct {
	mu      sync.Mutex
	records []recordedFireMetric
}

func (m *spyDispatcherMetrics) RecordTriggerFire(actionType, status, skipReason string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.records = append(m.records, recordedFireMetric{actionType: actionType, status: status, skipReason: skipReason})
}

type spyFireAuditSink struct {
	mu      sync.Mutex
	records []trigger.FireAuditRecord
}

func (s *spyFireAuditSink) RecordFire(_ context.Context, rec trigger.FireAuditRecord) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records = append(s.records, rec)
}

// TestDetachedAndLeaseLostBookkeeping_DispatcherAndRetryDrainer pins t3
// (ptone/scion#10778):
//   - On FireStatusLeaseLost (both first-pass dispatcher and retry drainer):
//     no row write, no fireCount++, no fireAudit.RecordFire, and metric is
//     recorded with status "lease_lost".
//   - On Detached: true with non-fired status (failed/skipped) in both
//     first-pass dispatcher and retry drainer: no row overwrite, fireCount++
//     only on real fired, metric and audit mirror the true status.
func TestDetachedAndLeaseLostBookkeeping_DispatcherAndRetryDrainer(t *testing.T) {
	ctx := context.Background()

	seedFirstPass := func(t *testing.T, cs *entadapter.CompositeStore, projID, epID string, now time.Time) (*store.Trigger, *store.TriggerEvent, string) {
		t.Helper()
		targetID := uuid.NewString()
		tr := &store.Trigger{
			ID:             uuid.NewString(),
			ProjectID:      projID,
			Name:           "det-trig-" + uuid.NewString()[:8],
			SourceKind:     store.TriggerSourceKindWebhook,
			SourceID:       epID,
			MatchTypes:     []string{"webhook.received"},
			ActionType:     store.TriggerActionExec,
			ActionPayload:  `{"agentId":"` + targetID + `","command":["echo","ok"]}`,
			SubjectDialect: store.TriggerDialectCEL,
			SubjectMode:    store.TriggerSubjectModeNew,
			Status:         store.TriggerStatusActive,
			CreatedAt:      now,
			UpdatedAt:      now,
		}
		require.NoError(t, cs.CreateTrigger(ctx, tr))
		ev := &store.TriggerEvent{
			ID:         uuid.NewString(),
			ProjectID:  projID,
			SourceKind: store.TriggerSourceKindWebhook,
			SourceID:   epID,
			Type:       "webhook.received",
			Subject:    "s-det",
			DedupKey:   "det-" + uuid.NewString()[:8],
			Status:     store.TriggerEventStatusPending,
			OccurredAt: now,
			ReceivedAt: now,
			CreatedAt:  now,
		}
		require.NoError(t, cs.CreateTriggerEvent(ctx, ev))
		return tr, ev, targetID
	}

	t.Run("first-pass FireStatusLeaseLost records lease_lost metric, 0 audit, 0 fireCount", func(t *testing.T) {
		cs, projID, epID := setupRealFireRetryStore(t)
		t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
		_, ev, _ := seedFirstPass(t, cs, projID, epID, t0)

		metrics := &spyDispatcherMetrics{}
		audit := &spyFireAuditSink{}
		core := &fakeRetryCore{
			fireFn: func(_ context.Context, _ hubfire.FireRequest) hubfire.FireOutcome {
				return hubfire.FireOutcome{Status: hubfire.FireStatusLeaseLost, Detached: true}
			},
		}
		disp, err := trigger.NewDispatcher(trigger.DispatcherConfig{
			Core:      core,
			Store:     cs,
			Metrics:   metrics,
			FireAudit: audit,
			Now:       func() time.Time { return t0 },
		})
		require.NoError(t, err)

		raw, _ := json.Marshal(trigger.EventQueuePayload{Version: 1, EventID: ev.ID})
		res := disp.HandleItem(ctx, durablequeue.Item{Seq: 1, Kind: trigger.EventQueueKind, DedupKey: ev.ID, ProjectID: projID, Payload: raw}, nil)
		assert.True(t, res.Done)
		assert.NoError(t, res.Err)

		gotEv, err := cs.GetTriggerEvent(ctx, ev.ID)
		require.NoError(t, err)
		assert.Equal(t, 0, gotEv.FireCount, "LeaseLost must not increment event fire_count")
		assert.Empty(t, audit.records, "LeaseLost must not emit fire audit record")
		require.Len(t, metrics.records, 1, "LeaseLost must record lease_lost metric")
		assert.Equal(t, hubfire.FireStatusLeaseLost.String(), metrics.records[0].status)
	})

	t.Run("first-pass Detached failed/skipped mirrors true status and does not increment fireCount", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			status hubfire.FireStatus
			want   string
		}{
			{name: "failed", status: hubfire.FireStatusFailed, want: store.TriggerFireStatusFailed},
			{name: "skipped", status: hubfire.FireStatusSkipped, want: store.TriggerFireStatusSkipped},
		} {
			t.Run(tc.name, func(t *testing.T) {
				cs, projID, epID := setupRealFireRetryStore(t)
				t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
				_, ev, _ := seedFirstPass(t, cs, projID, epID, t0)

				metrics := &spyDispatcherMetrics{}
				audit := &spyFireAuditSink{}
				core := &fakeRetryCore{
					fireFn: func(_ context.Context, _ hubfire.FireRequest) hubfire.FireOutcome {
						return hubfire.FireOutcome{Status: tc.status, Error: "recorded reason", Detached: true}
					},
				}
				disp, err := trigger.NewDispatcher(trigger.DispatcherConfig{
					Core:      core,
					Store:     cs,
					Metrics:   metrics,
					FireAudit: audit,
					Now:       func() time.Time { return t0 },
				})
				require.NoError(t, err)

				raw, _ := json.Marshal(trigger.EventQueuePayload{Version: 1, EventID: ev.ID})
				res := disp.HandleItem(ctx, durablequeue.Item{Seq: 1, Kind: trigger.EventQueueKind, DedupKey: ev.ID, ProjectID: projID, Payload: raw}, nil)
				assert.True(t, res.Done)
				assert.NoError(t, res.Err)

				gotEv, err := cs.GetTriggerEvent(ctx, ev.ID)
				require.NoError(t, err)
				assert.Equal(t, 0, gotEv.FireCount, "Detached non-fired outcome must not increment fire_count")
				require.Len(t, metrics.records, 1)
				assert.Equal(t, tc.want, metrics.records[0].status)
				require.Len(t, audit.records, 1)
				assert.Equal(t, tc.want, audit.records[0].Status)
			})
		}
	})

	t.Run("retry drainer FireStatusLeaseLost records lease_lost metric and 0 audit", func(t *testing.T) {
		cs, projID, epID := setupRealFireRetryStore(t)
		t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
		_, _, fire, _ := seedWaitingRetryFire(t, cs, projID, epID, t0, t0.Add(time.Hour))

		metrics := &spyDispatcherMetrics{}
		audit := &spyFireAuditSink{}
		core := &fakeRetryCore{
			fireFn: func(_ context.Context, _ hubfire.FireRequest) hubfire.FireOutcome {
				return hubfire.FireOutcome{Status: hubfire.FireStatusLeaseLost, Detached: true}
			},
		}
		disp, err := trigger.NewDispatcher(trigger.DispatcherConfig{
			Core:      core,
			Store:     cs,
			Metrics:   metrics,
			FireAudit: audit,
			Now:       func() time.Time { return t0 },
		})
		require.NoError(t, err)

		payloadBytes, _ := json.Marshal(trigger.FireRetryQueuePayload{Version: trigger.FireRetryQueuePayloadVersion, FireID: fire.ID})
		res := disp.HandleFireRetryItem(ctx, durablequeue.Item{Seq: 1, Kind: trigger.FireRetryQueueKind, DedupKey: trigger.FireRetryDedupPrefix + fire.ID, Payload: payloadBytes, Attempts: 1}, nil)
		assert.False(t, res.Done)
		assert.Empty(t, audit.records, "retry LeaseLost must not emit fire audit record")
		require.Len(t, metrics.records, 1, "retry LeaseLost must record lease_lost metric")
		assert.Equal(t, hubfire.FireStatusLeaseLost.String(), metrics.records[0].status)
	})

	t.Run("retry drainer Detached non-fired mirrors true status without overwriting fire row", func(t *testing.T) {
		cs, projID, epID := setupRealFireRetryStore(t)
		t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
		tr, _, fire, _ := seedWaitingRetryFire(t, cs, projID, epID, t0, t0.Add(time.Hour))

		metrics := &spyDispatcherMetrics{}
		audit := &spyFireAuditSink{}
		core := &fakeRetryCore{
			fireFn: func(_ context.Context, _ hubfire.FireRequest) hubfire.FireOutcome {
				return hubfire.FireOutcome{Status: hubfire.FireStatusFailed, Error: "abandoned", Detached: true}
			},
		}
		disp, err := trigger.NewDispatcher(trigger.DispatcherConfig{
			Core:      core,
			Store:     cs,
			Metrics:   metrics,
			FireAudit: audit,
			Now:       func() time.Time { return t0 },
		})
		require.NoError(t, err)

		payloadBytes, _ := json.Marshal(trigger.FireRetryQueuePayload{Version: trigger.FireRetryQueuePayloadVersion, FireID: fire.ID})
		res := disp.HandleFireRetryItem(ctx, durablequeue.Item{Seq: 1, Kind: trigger.FireRetryQueueKind, DedupKey: trigger.FireRetryDedupPrefix + fire.ID, Payload: payloadBytes, Attempts: 1}, nil)
		assert.True(t, res.Done)
		assert.NoError(t, res.Err)

		got, err := cs.GetTriggerFire(ctx, fire.ID)
		require.NoError(t, err)
		assert.Equal(t, store.TriggerFireStatusFiring, got.Status, "Detached outcome must not call FinishClaimedTriggerFire to overwrite row")

		gotTr, err := cs.GetTrigger(ctx, tr.ID)
		require.NoError(t, err)
		assert.Equal(t, 0, gotTr.FireCount, "Detached retry outcome owns its own counter flush")

		require.Len(t, metrics.records, 1)
		assert.Equal(t, store.TriggerFireStatusFailed, metrics.records[0].status)
		require.Len(t, audit.records, 1)
		assert.Equal(t, store.TriggerFireStatusFailed, audit.records[0].Status)
	})
}

// TestDispatcherParkAfterMarkerSet_DrainerRedeliversOnce pins R2 end-to-end:
// when a first-pass message fire commits BeforeDelivery (setting
// delivery_started_at) and then returns FireStatusWaiting (e.g., broker
// agent-not-found or errAutoWakeRefused), the dispatcher parks via P1
// (ParkTriggerFireWaiting), which MUST clear delivery_started_at so the retry
// drainer redelivers once and ends fired rather than failing
// prior_delivery_detected via N9.
func TestDispatcherParkAfterMarkerSet_DrainerRedeliversOnce(t *testing.T) {
	ctx := context.Background()
	cs, projID, epID := setupRealFireRetryStore(t)
	t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	targetID := uuid.NewString()

	tr := &store.Trigger{
		ID:             uuid.NewString(),
		ProjectID:      projID,
		Name:           "r2-park-clear-" + uuid.NewString()[:8],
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
		Subject:    "s-r2",
		DedupKey:   "r2-" + uuid.NewString()[:8],
		Status:     store.TriggerEventStatusPending,
		OccurredAt: t0,
		ReceivedAt: t0,
		CreatedAt:  t0,
	}
	require.NoError(t, cs.CreateTriggerEvent(ctx, ev))

	var pass atomic.Int32
	var deliveries atomic.Int32
	core := &fakeRetryCore{
		fireFn: func(fctx context.Context, req hubfire.FireRequest) hubfire.FireOutcome {
			n := pass.Add(1)
			require.NotNil(t, req.BeforeDelivery)
			require.NoError(t, req.BeforeDelivery(fctx))
			if n == 1 {
				// Simulate post-marker Waiting return (e.g. broker agent-not-found).
				return hubfire.FireOutcome{
					Status:        hubfire.FireStatusWaiting,
					Error:         "target not running",
					TargetAgentID: targetID,
				}
			}
			deliveries.Add(1)
			return hubfire.FireOutcome{
				Status:        hubfire.FireStatusFired,
				ResultRef:     "msg-r2-ok",
				TargetAgentID: targetID,
			}
		},
	}

	q := durablequeue.NewQueue(cs, durablequeue.WithQueueClock(func() time.Time { return t0 }))
	disp, err := trigger.NewDispatcher(trigger.DispatcherConfig{
		Core:  core,
		Store: cs,
		Queue: q,
		Now:   func() time.Time { return t0 },
	})
	require.NoError(t, err)

	// 1. First pass sets marker, returns Waiting -> dispatcher parks via P1.
	raw, _ := json.Marshal(trigger.EventQueuePayload{Version: 1, EventID: ev.ID})
	res1 := disp.HandleItem(ctx, durablequeue.Item{Seq: 1, Kind: trigger.EventQueueKind, DedupKey: ev.ID, ProjectID: projID, Payload: raw}, nil)
	require.True(t, res1.Done)
	require.NoError(t, res1.Err)

	fires, err := cs.ListTriggerFires(ctx, store.TriggerFireFilter{TriggerID: tr.ID}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, fires.Items, 1)
	parkedFire := fires.Items[0]
	require.Equal(t, store.TriggerFireStatusWaiting, parkedFire.Status)
	require.Nil(t, parkedFire.DeliveryStartedAt, "P1 park must clear delivery_started_at")

	// 2. Retry drainer picks up the waiting fire and delivers once (not failed/prior_delivery_detected).
	retryRaw, _ := json.Marshal(trigger.FireRetryQueuePayload{Version: trigger.FireRetryQueuePayloadVersion, FireID: parkedFire.ID})
	res2 := disp.HandleFireRetryItem(ctx, durablequeue.Item{Seq: 2, Kind: trigger.FireRetryQueueKind, DedupKey: trigger.FireRetryDedupPrefix + parkedFire.ID, Payload: retryRaw, Attempts: 1}, nil)
	require.True(t, res2.Done)
	require.NoError(t, res2.Err)

	got, err := cs.GetTriggerFire(ctx, parkedFire.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerFireStatusFired, got.Status, "drainer must deliver parked fire, not fail prior_delivery_detected")
	assert.Equal(t, "msg-r2-ok", got.ResultRef)
	assert.Equal(t, int32(1), deliveries.Load())
}

type faultStartDeliveryStore struct {
	store.TriggerStore
	onStart func(ctx context.Context, id string, expectedAttempts int, now time.Time) (bool, error)
}

func (s *faultStartDeliveryStore) StartTriggerFireDelivery(ctx context.Context, id string, expectedAttempts int, now time.Time) (bool, error) {
	if s.onStart != nil {
		return s.onStart(ctx, id, expectedAttempts, now)
	}
	return s.TriggerStore.StartTriggerFireDelivery(ctx, id, expectedAttempts, now)
}

// TestBeforeDeliveryGate_TransportErrorRetryBounds pins O3 (binding arch
// ruling, MaxN3Retries=2): beforeDeliveryGate retries StartTriggerFireDelivery
// with bounded backoff (3 calls total: 1 initial + 2 retries, 50ms + 100ms
// backoff) on TRANSPORT ERROR ONLY, in both first-pass and retry-drainer paths:
//   - transient error then success -> delivered once;
//   - ambiguous commit then retry -> 0 rows -> LeaseLost, 0 deliveries;
//   - persistent error -> LeaseLost after the bound (3 calls), 0 deliveries;
//   - immediate 0-row CAS -> 1 call (never retried on 0 rows), LeaseLost;
//   - context cancellation -> stops immediately (1 call), content-free LeaseLost.
func TestBeforeDeliveryGate_TransportErrorRetryBounds(t *testing.T) {
	ctx := context.Background()

	runDrainerCase := func(t *testing.T, onStart func(cs store.TriggerStore, fireID string) func(context.Context, string, int, time.Time) (bool, error)) (status string, deliveries int32, startCalls int32) {
		t.Helper()
		cs, projID, epID := setupRealFireRetryStore(t)
		t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
		_, _, fire, targetID := seedWaitingRetryFire(t, cs, projID, epID, t0, t0.Add(time.Hour))

		var calls atomic.Int32
		inner := onStart(cs, fire.ID)
		wrapped := &faultStartDeliveryStore{
			TriggerStore: cs,
			onStart: func(fctx context.Context, id string, expectedAttempts int, now time.Time) (bool, error) {
				calls.Add(1)
				return inner(fctx, id, expectedAttempts, now)
			},
		}

		var delivered atomic.Int32
		core := &fakeRetryCore{
			fireFn: func(fctx context.Context, req hubfire.FireRequest) hubfire.FireOutcome {
				require.NotNil(t, req.BeforeDelivery)
				if err := req.BeforeDelivery(fctx); err != nil {
					return hubfire.FireOutcome{Status: hubfire.FireStatusLeaseLost}
				}
				delivered.Add(1)
				return hubfire.FireOutcome{Status: hubfire.FireStatusFired, ResultRef: "msg-o3", TargetAgentID: targetID}
			},
		}

		disp, err := trigger.NewDispatcher(trigger.DispatcherConfig{
			Core:  core,
			Store: wrapped,
			Now:   func() time.Time { return t0 },
		})
		require.NoError(t, err)

		retryRaw, _ := json.Marshal(trigger.FireRetryQueuePayload{Version: trigger.FireRetryQueuePayloadVersion, FireID: fire.ID})
		_ = disp.HandleFireRetryItem(ctx, durablequeue.Item{Seq: 1, Kind: trigger.FireRetryQueueKind, DedupKey: trigger.FireRetryDedupPrefix + fire.ID, Payload: retryRaw, Attempts: 1}, nil)

		got, err := cs.GetTriggerFire(ctx, fire.ID)
		require.NoError(t, err)
		return got.Status, delivered.Load(), calls.Load()
	}

	t.Run("transient transport error then success delivers once (drainer)", func(t *testing.T) {
		var attempt atomic.Int32
		status, delivered, calls := runDrainerCase(t, func(cs store.TriggerStore, _ string) func(context.Context, string, int, time.Time) (bool, error) {
			return func(fctx context.Context, id string, expectedAttempts int, now time.Time) (bool, error) {
				if attempt.Add(1) == 1 {
					return false, errors.New("injected: connection reset")
				}
				return cs.StartTriggerFireDelivery(fctx, id, expectedAttempts, now)
			}
		})
		assert.Equal(t, store.TriggerFireStatusFired, status)
		assert.Equal(t, int32(1), delivered)
		assert.Equal(t, int32(2), calls)
	})

	t.Run("transient transport error then success delivers once (first pass)", func(t *testing.T) {
		cs, projID, epID := setupRealFireRetryStore(t)
		t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
		targetID := uuid.NewString()
		tr := &store.Trigger{
			ID:             uuid.NewString(),
			ProjectID:      projID,
			Name:           "o3-fp-" + uuid.NewString()[:8],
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
			Subject:    "s-o3-fp",
			DedupKey:   "o3fp-" + uuid.NewString()[:8],
			Status:     store.TriggerEventStatusPending,
			OccurredAt: t0,
			ReceivedAt: t0,
			CreatedAt:  t0,
		}
		require.NoError(t, cs.CreateTriggerEvent(ctx, ev))

		var calls atomic.Int32
		wrapped := &faultStartDeliveryStore{
			TriggerStore: cs,
			onStart: func(fctx context.Context, id string, expectedAttempts int, now time.Time) (bool, error) {
				if calls.Add(1) == 1 {
					return false, errors.New("injected: transient io timeout")
				}
				return cs.StartTriggerFireDelivery(fctx, id, expectedAttempts, now)
			},
		}
		var delivered atomic.Int32
		core := &fakeRetryCore{
			fireFn: func(fctx context.Context, req hubfire.FireRequest) hubfire.FireOutcome {
				require.NotNil(t, req.BeforeDelivery)
				if err := req.BeforeDelivery(fctx); err != nil {
					return hubfire.FireOutcome{Status: hubfire.FireStatusLeaseLost}
				}
				delivered.Add(1)
				return hubfire.FireOutcome{Status: hubfire.FireStatusFired, ResultRef: "msg-o3-fp", TargetAgentID: targetID}
			},
		}
		disp, err := trigger.NewDispatcher(trigger.DispatcherConfig{Core: core, Store: wrapped, Now: func() time.Time { return t0 }})
		require.NoError(t, err)

		raw, _ := json.Marshal(trigger.EventQueuePayload{Version: 1, EventID: ev.ID})
		res := disp.HandleItem(ctx, durablequeue.Item{Seq: 1, Kind: trigger.EventQueueKind, DedupKey: ev.ID, ProjectID: projID, Payload: raw}, nil)
		require.True(t, res.Done)
		require.NoError(t, res.Err)
		assert.Equal(t, int32(2), calls.Load())
		assert.Equal(t, int32(1), delivered.Load())
	})

	t.Run("ambiguous commit then retry sees 0 rows and aborts LeaseLost with 0 deliveries", func(t *testing.T) {
		var attempt atomic.Int32
		status, delivered, calls := runDrainerCase(t, func(cs store.TriggerStore, _ string) func(context.Context, string, int, time.Time) (bool, error) {
			return func(fctx context.Context, id string, expectedAttempts int, now time.Time) (bool, error) {
				if attempt.Add(1) == 1 {
					ok, err := cs.StartTriggerFireDelivery(fctx, id, expectedAttempts, now)
					require.NoError(t, err)
					require.True(t, ok)
					// Commit succeeded in DB, but caller sees transport error.
					return false, errors.New("injected: broken pipe after commit")
				}
				// Retry sees marker already set -> 0 rows, nil error -> immediate LeaseLost.
				return cs.StartTriggerFireDelivery(fctx, id, expectedAttempts, now)
			}
		})
		assert.Equal(t, store.TriggerFireStatusFiring, status, "LeaseLost must not overwrite row")
		assert.Equal(t, int32(0), delivered, "ambiguous commit retry must abort with 0 deliveries")
		assert.Equal(t, int32(2), calls, "must stop immediately on 0-row retry")
	})

	t.Run("persistent transport error aborts LeaseLost after bound", func(t *testing.T) {
		status, delivered, calls := runDrainerCase(t, func(_ store.TriggerStore, _ string) func(context.Context, string, int, time.Time) (bool, error) {
			return func(_ context.Context, _ string, _ int, _ time.Time) (bool, error) {
				return false, errors.New("injected: database unreachable")
			}
		})
		assert.Equal(t, store.TriggerFireStatusFiring, status)
		assert.Equal(t, int32(0), delivered)
		assert.Equal(t, int32(3), calls, "persistent transport error must stop after bounded attempts (1 initial + 2 retries)")
	})

	t.Run("0-row CAS is never retried", func(t *testing.T) {
		status, delivered, calls := runDrainerCase(t, func(_ store.TriggerStore, _ string) func(context.Context, string, int, time.Time) (bool, error) {
			return func(_ context.Context, _ string, _ int, _ time.Time) (bool, error) {
				return false, nil
			}
		})
		assert.Equal(t, store.TriggerFireStatusFiring, status)
		assert.Equal(t, int32(0), delivered)
		assert.Equal(t, int32(1), calls, "0-row CAS must not be retried")
	})

	t.Run("context cancellation stops StartDelivery retry", func(t *testing.T) {
		cs, projID, epID := setupRealFireRetryStore(t)
		t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
		_, _, fire, targetID := seedWaitingRetryFire(t, cs, projID, epID, t0, t0.Add(time.Hour))

		reqCtx, cancel := context.WithCancel(ctx)
		defer cancel()

		var calls atomic.Int32
		wrapped := &faultStartDeliveryStore{
			TriggerStore: cs,
			onStart: func(_ context.Context, _ string, _ int, _ time.Time) (bool, error) {
				calls.Add(1)
				cancel()
				return false, errors.New("injected: connection reset")
			},
		}

		var delivered atomic.Int32
		var gotOutcome hubfire.FireOutcome
		core := &fakeRetryCore{
			fireFn: func(fctx context.Context, req hubfire.FireRequest) hubfire.FireOutcome {
				require.NotNil(t, req.BeforeDelivery)
				if err := req.BeforeDelivery(fctx); err != nil {
					gotOutcome = hubfire.FireOutcome{Status: hubfire.FireStatusLeaseLost}
					return gotOutcome
				}
				delivered.Add(1)
				gotOutcome = hubfire.FireOutcome{Status: hubfire.FireStatusFired, ResultRef: "msg-cancel", TargetAgentID: targetID}
				return gotOutcome
			},
		}

		disp, err := trigger.NewDispatcher(trigger.DispatcherConfig{Core: core, Store: wrapped, Now: func() time.Time { return t0 }})
		require.NoError(t, err)

		retryRaw, _ := json.Marshal(trigger.FireRetryQueuePayload{Version: trigger.FireRetryQueuePayloadVersion, FireID: fire.ID})
		_ = disp.HandleFireRetryItem(reqCtx, durablequeue.Item{Seq: 1, Kind: trigger.FireRetryQueueKind, DedupKey: trigger.FireRetryDedupPrefix + fire.ID, Payload: retryRaw, Attempts: 1}, nil)

		assert.Equal(t, int32(1), calls.Load(), "cancelled context must stop StartDelivery retry with no further CAS calls")
		assert.Equal(t, int32(0), delivered.Load())
		assert.Equal(t, hubfire.FireStatusLeaseLost, gotOutcome.Status)
		assert.Empty(t, gotOutcome.Error, "LeaseLost outcome must remain content-free")
	})
}

type staleClaimInterceptStore struct {
	store.TriggerStore
	interceptOnce atomic.Bool
	onClaim       func(ctx context.Context, id string, attempts int, leaseUntil time.Time) (bool, error)
}

func (s *staleClaimInterceptStore) ClaimWaitingTriggerFire(ctx context.Context, id string, attempts int, leaseUntil time.Time) (bool, error) {
	if s.onClaim != nil && s.interceptOnce.CompareAndSwap(false, true) {
		return s.onClaim(ctx, id, attempts, leaseUntil)
	}
	return s.TriggerStore.ClaimWaitingTriggerFire(ctx, id, attempts, leaseUntil)
}

// TestHandleFireRetryItem_StaleSnapshotWaitingRetriesNotDone pins OPT-2:
// when ClaimWaitingTriggerFire returns 0 rows because another worker bumped
// attempts and returned the row to waiting (delivery_started_at IS NULL),
// HandleFireRetryItem must return RetryAt (NOT Done: true) so the waiting row
// is not stranded and the next pass delivers once on a fresh snapshot.
func TestHandleFireRetryItem_StaleSnapshotWaitingRetriesNotDone(t *testing.T) {
	ctx := context.Background()
	cs, projID, epID := setupRealFireRetryStore(t)
	t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	_, _, fire, targetID := seedWaitingRetryFire(t, cs, projID, epID, t0, t0.Add(time.Hour))

	// Intercept the first ClaimWaitingTriggerFire: before our stale claim runs,
	// simulate another worker claiming (att=2) and returning the row to waiting
	// (leaving status=waiting, attempts=2, delivery_started_at=NULL). Our stale
	// claim (attempts=2) then affects 0 rows.
	wrapped := &staleClaimInterceptStore{
		TriggerStore: cs,
		onClaim: func(cctx context.Context, id string, attempts int, leaseUntil time.Time) (bool, error) {
			okOther, err := cs.ClaimWaitingTriggerFire(cctx, id, attempts, leaseUntil)
			require.NoError(t, err)
			require.True(t, okOther)
			retOther, err := cs.ReturnFiringTriggerFireToWaiting(cctx, id, attempts, "target not running")
			require.NoError(t, err)
			require.True(t, retOther)
			return cs.ClaimWaitingTriggerFire(cctx, id, attempts, leaseUntil)
		},
	}

	var deliveries atomic.Int32
	core := &fakeRetryCore{
		fireFn: func(fctx context.Context, req hubfire.FireRequest) hubfire.FireOutcome {
			require.NotNil(t, req.BeforeDelivery)
			require.NoError(t, req.BeforeDelivery(fctx))
			deliveries.Add(1)
			return hubfire.FireOutcome{Status: hubfire.FireStatusFired, ResultRef: "msg-opt2", TargetAgentID: targetID}
		},
	}

	disp, err := trigger.NewDispatcher(trigger.DispatcherConfig{Core: core, Store: wrapped, Now: func() time.Time { return t0 }})
	require.NoError(t, err)

	retryRaw, _ := json.Marshal(trigger.FireRetryQueuePayload{Version: trigger.FireRetryQueuePayloadVersion, FireID: fire.ID})
	item := durablequeue.Item{Seq: 1, Kind: trigger.FireRetryQueueKind, DedupKey: trigger.FireRetryDedupPrefix + fire.ID, Payload: retryRaw, Attempts: 1}

	// Pass 1: stale-snapshot CAS misses -> must NOT return Done; must schedule RetryAt.
	res1 := disp.HandleFireRetryItem(ctx, item, nil)
	assert.False(t, res1.Done, "stale-snapshot 0-row claim on unmarked waiting row must NOT return Done")
	assert.NoError(t, res1.Err)
	assert.False(t, res1.RetryAt.IsZero(), "must return non-zero RetryAt to re-read fresh snapshot")
	assert.GreaterOrEqual(t, res1.RetryAt.Sub(t0), trigger.FireRetryBackoff(item.Attempts))
	assert.Equal(t, int32(0), deliveries.Load())

	// Pass 2: fresh snapshot (attempts=2 -> claim att=3) delivers once.
	item.Attempts = 2
	res2 := disp.HandleFireRetryItem(ctx, item, nil)
	require.True(t, res2.Done)
	require.NoError(t, res2.Err)
	assert.Equal(t, int32(1), deliveries.Load())

	got, err := cs.GetTriggerFire(ctx, fire.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerFireStatusFired, got.Status)
	assert.Equal(t, 3, got.Attempts)
}
