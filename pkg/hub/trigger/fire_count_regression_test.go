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
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/durablequeue"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

func setupSQLiteTriggerStore(t *testing.T) (*entadapter.CompositeStore, string, string) {
	t.Helper()
	ctx := context.Background()
	cs := entadapter.NewCompositeStore(enttest.NewClient(t))
	projID := uuid.NewString()
	require.NoError(t, cs.CreateProject(ctx, &store.Project{
		ID:   projID,
		Name: "fire-count-proj",
		Slug: "fire-count-" + projID[:8],
	}))
	epID := uuid.NewString()
	return cs, projID, epID
}

// TestFireCount_ReapedCoalescingRevivalCountsOnce verifies that when a
// coalescing fire is reaped after its lease expires and later revived and
// completed on queue retry, triggers.fire_count is incremented only once for
// that matched (trigger_id, event_id).
func TestFireCount_ReapedCoalescingRevivalCountsOnce(t *testing.T) {
	ctx := context.Background()
	cs, projID, epID := setupSQLiteTriggerStore(t)
	t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	now := t0
	clock := func() time.Time { return now }

	tr := &store.Trigger{
		ID:                    uuid.NewString(),
		ProjectID:             projID,
		Name:                  "coalesce-count-trig",
		SourceKind:            store.TriggerSourceKindWebhook,
		SourceID:              epID,
		MatchTypes:            []string{"webhook.received"},
		ActionType:            store.TriggerActionMessage,
		ActionPayload:         `{"agentId":"` + uuid.NewString() + `","message":"hi"}`,
		SubjectDialect:        store.TriggerDialectCEL,
		SubjectMode:           store.TriggerSubjectModeNew,
		CoalesceWindowSeconds: 60,
		Status:                store.TriggerStatusActive,
		CreatedAt:             t0,
		UpdatedAt:             t0,
	}
	require.NoError(t, cs.CreateTrigger(ctx, tr))

	ev := &store.TriggerEvent{
		ID:         uuid.NewString(),
		ProjectID:  projID,
		SourceKind: store.TriggerSourceKindWebhook,
		SourceID:   epID,
		Type:       "webhook.received",
		Subject:    "s1",
		DedupKey:   "fire-count-coalesce-revival",
		Status:     store.TriggerEventStatusPending,
		OccurredAt: t0,
		ReceivedAt: t0,
		CreatedAt:  t0,
	}
	require.NoError(t, cs.CreateTriggerEvent(ctx, ev))

	disp, err := trigger.NewDispatcher(trigger.DispatcherConfig{
		Core:  &fakeRetryCore{},
		Store: cs,
		Now:   clock,
	})
	require.NoError(t, err)

	evPayload, err := json.Marshal(trigger.EventQueuePayload{Version: trigger.EventQueuePayloadVersion, EventID: ev.ID})
	require.NoError(t, err)
	item := durablequeue.Item{Seq: 1, Kind: trigger.EventQueueKind, DedupKey: ev.ID, Payload: evPayload}

	// Pass 1: creates coalescing row (not_before = t0+60s, lease_until = t0+11m).
	res1 := disp.HandleItem(ctx, item, nil)
	require.False(t, res1.Done)

	// Reaper runs after lease_until (simulating hub downtime across coalesce window).
	now = t0.Add(15 * time.Minute)
	reaped, err := cs.ReapExpiredTriggerFires(ctx, now, 100)
	require.NoError(t, err)
	require.Equal(t, 1, reaped)

	trMid, err := cs.GetTrigger(ctx, tr.ID)
	require.NoError(t, err)
	require.Equal(t, 1, trMid.FireCount)

	// Pass 2: queue item retries, revives reaped-pending row, fires, and flushes counters.
	now = now.Add(time.Second)
	res2 := disp.HandleItem(ctx, item, nil)
	require.True(t, res2.Done)

	trAfter, err := cs.GetTrigger(ctx, tr.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, trAfter.FireCount, "single matched (trigger, event) must be counted once after reap+revival")
	assertFireCountMatchesDistinctEvents(t, ctx, cs, tr.ID)
}

// TestFireCount_MultiActionWaitingFireCountsOnce verifies that on a multi-action
// trigger where action 0 finishes immediately and action 1 parks waiting and
// later finishes via HandleFireRetryItem, triggers.fire_count is incremented
// only once for the single matched (trigger_id, event_id).
func TestFireCount_MultiActionWaitingFireCountsOnce(t *testing.T) {
	ctx := context.Background()
	cs, projID, epID := setupSQLiteTriggerStore(t)
	t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	now := t0
	clock := func() time.Time { return now }

	q := durablequeue.NewQueue(cs, durablequeue.WithQueueClock(clock))
	targetOnline := uuid.NewString()
	targetOffline := uuid.NewString()

	tr := &store.Trigger{
		ID:         uuid.NewString(),
		ProjectID:  projID,
		Name:       "multi-action-wait-trig",
		SourceKind: store.TriggerSourceKindWebhook,
		SourceID:   epID,
		MatchTypes: []string{"webhook.received"},
		Actions: []store.TriggerAction{
			{Type: store.TriggerActionMessage, Payload: `{"agentId":"` + targetOnline + `","message":"act0"}`},
			{Type: store.TriggerActionMessage, Payload: `{"agentId":"` + targetOffline + `","message":"act1","offline":"queue"}`},
		},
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
		DedupKey:   "fire-count-multi-action-wait",
		Status:     store.TriggerEventStatusPending,
		OccurredAt: t0,
		ReceivedAt: t0,
		CreatedAt:  t0,
	}
	require.NoError(t, cs.CreateTriggerEvent(ctx, ev))

	var retryPhase atomic.Bool
	core := &fakeRetryCore{
		fireFn: func(_ context.Context, req hubfire.FireRequest) hubfire.FireOutcome {
			if req.Event.Trigger.ActionIndex == 0 {
				return hubfire.FireOutcome{Status: hubfire.FireStatusFired, TargetAgentID: targetOnline}
			}
			if !retryPhase.Load() {
				return hubfire.FireOutcome{Status: hubfire.FireStatusWaiting, TargetAgentID: targetOffline, Error: "target not running"}
			}
			return hubfire.FireOutcome{Status: hubfire.FireStatusFired, TargetAgentID: targetOffline}
		},
	}
	txRunner := func(txCtx context.Context, fn func(context.Context, store.Tx, store.TriggerStore) error) error {
		return cs.WithTx(txCtx, func(tx store.Store) error { return fn(txCtx, tx, tx) })
	}
	disp, err := trigger.NewDispatcher(trigger.DispatcherConfig{
		Core:     core,
		Store:    cs,
		Queue:    q,
		TxRunner: txRunner,
		Now:      clock,
	})
	require.NoError(t, err)

	evPayload, err := json.Marshal(trigger.EventQueuePayload{Version: trigger.EventQueuePayloadVersion, EventID: ev.ID})
	require.NoError(t, err)
	res := disp.HandleItem(ctx, durablequeue.Item{Seq: 1, Kind: trigger.EventQueueKind, DedupKey: ev.ID, Payload: evPayload}, nil)
	require.True(t, res.Done)

	trMid, err := cs.GetTrigger(ctx, tr.ID)
	require.NoError(t, err)
	require.Equal(t, 1, trMid.FireCount, "after action 0 flushed")

	// Action 1 target comes online and retry drainer delivers it.
	retryPhase.Store(true)
	now = t0.Add(time.Minute)
	rows, err := cs.ClaimDurableItems(ctx, trigger.FireRetryQueueKind, "owner-1", now, now.Add(time.Minute), 10, 5)
	require.NoError(t, err)
	require.Len(t, rows, 1)

	rres := disp.HandleFireRetryItem(ctx, durablequeue.Item{
		Seq:      rows[0].Seq,
		Kind:     rows[0].Kind,
		DedupKey: rows[0].DedupKey,
		Payload:  rows[0].Payload,
	}, nil)
	require.True(t, rres.Done)

	trAfter, err := cs.GetTrigger(ctx, tr.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, trAfter.FireCount, "single matched (trigger, event) must be counted once across sibling actions")
	assertFireCountMatchesDistinctEvents(t, ctx, cs, tr.ID)
}

// TestFireCount_MultiActionSupersededCoalescingCountsOnce verifies that when a
// newer event supersedes multiple coalescing action rows of an earlier event on
// the same trigger, triggers.fire_count is incremented only once for the
// superseded (trigger_id, event_id).
func TestFireCount_MultiActionSupersededCoalescingCountsOnce(t *testing.T) {
	ctx := context.Background()
	cs, projID, epID := setupSQLiteTriggerStore(t)
	t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	now := t0
	clock := func() time.Time { return now }

	tr := &store.Trigger{
		ID:         uuid.NewString(),
		ProjectID:  projID,
		Name:       "multi-action-coalesce-supersede-trig",
		SourceKind: store.TriggerSourceKindWebhook,
		SourceID:   epID,
		MatchTypes: []string{"webhook.received"},
		Actions: []store.TriggerAction{
			{Type: store.TriggerActionMessage, Payload: `{"agentId":"` + uuid.NewString() + `","message":"act0"}`},
			{Type: store.TriggerActionMessage, Payload: `{"agentId":"` + uuid.NewString() + `","message":"act1"}`},
		},
		SubjectDialect:        store.TriggerDialectCEL,
		SubjectMode:           store.TriggerSubjectModeNew,
		CoalesceWindowSeconds: 60,
		Status:                store.TriggerStatusActive,
		CreatedAt:             t0,
		UpdatedAt:             t0,
	}
	require.NoError(t, cs.CreateTrigger(ctx, tr))

	ev1 := &store.TriggerEvent{
		ID:         uuid.NewString(),
		ProjectID:  projID,
		SourceKind: store.TriggerSourceKindWebhook,
		SourceID:   epID,
		Type:       "webhook.received",
		Subject:    "s1",
		DedupKey:   "fire-count-supersede-ev1",
		Status:     store.TriggerEventStatusPending,
		OccurredAt: t0,
		ReceivedAt: t0,
		CreatedAt:  t0,
	}
	ev2 := &store.TriggerEvent{
		ID:         uuid.NewString(),
		ProjectID:  projID,
		SourceKind: store.TriggerSourceKindWebhook,
		SourceID:   epID,
		Type:       "webhook.received",
		Subject:    "s1",
		DedupKey:   "fire-count-supersede-ev2",
		Status:     store.TriggerEventStatusPending,
		OccurredAt: t0.Add(10 * time.Second),
		ReceivedAt: t0.Add(10 * time.Second),
		CreatedAt:  t0.Add(10 * time.Second),
	}
	require.NoError(t, cs.CreateTriggerEvent(ctx, ev1))
	require.NoError(t, cs.CreateTriggerEvent(ctx, ev2))

	disp, err := trigger.NewDispatcher(trigger.DispatcherConfig{
		Core:  &fakeRetryCore{},
		Store: cs,
		Now:   clock,
	})
	require.NoError(t, err)

	p1, err := json.Marshal(trigger.EventQueuePayload{Version: trigger.EventQueuePayloadVersion, EventID: ev1.ID})
	require.NoError(t, err)
	res1 := disp.HandleItem(ctx, durablequeue.Item{Seq: 1, Kind: trigger.EventQueueKind, DedupKey: ev1.ID, Payload: p1}, nil)
	require.False(t, res1.Done)

	// Event 2 arrives inside the coalesce window and supersedes both coalescing
	// action rows of Event 1.
	now = t0.Add(10 * time.Second)
	p2, err := json.Marshal(trigger.EventQueuePayload{Version: trigger.EventQueuePayloadVersion, EventID: ev2.ID})
	require.NoError(t, err)
	res2 := disp.HandleItem(ctx, durablequeue.Item{Seq: 2, Kind: trigger.EventQueueKind, DedupKey: ev2.ID, Payload: p2}, nil)
	require.False(t, res2.Done)

	trAfter, err := cs.GetTrigger(ctx, tr.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, trAfter.FireCount, "superseded multi-action event must increment fire_count once, not once per action")
	assertFireCountMatchesDistinctEvents(t, ctx, cs, tr.ID)
}

// assertFireCountMatchesDistinctEvents asserts the D4 invariant directly:
// triggers.fire_count equals the number of distinct matched (trigger_id, event_id)
// pairs that have at least one terminal non-notify trigger_fires row.
func assertFireCountMatchesDistinctEvents(t *testing.T, ctx context.Context, cs *entadapter.CompositeStore, triggerID string) {
	t.Helper()
	tr, err := cs.GetTrigger(ctx, triggerID)
	require.NoError(t, err)
	fires, err := cs.ListTriggerFires(ctx, store.TriggerFireFilter{TriggerID: triggerID}, store.ListOptions{Limit: 1000})
	require.NoError(t, err)
	distinct := make(map[string]struct{})
	for _, f := range fires.Items {
		if f.ActionType == store.TriggerActionNotify {
			continue
		}
		switch f.Status {
		case store.TriggerFireStatusFired,
			store.TriggerFireStatusFailed,
			store.TriggerFireStatusRefused,
			store.TriggerFireStatusSkipped,
			store.TriggerFireStatusExpired:
			distinct[f.EventID] = struct{}{}
		}
	}
	assert.Equal(t, len(distinct), tr.FireCount, "triggers.fire_count must equal distinct terminal non-notify (trigger_id, event_id) count")
}

// TestFireCount_MultiActionOfflineQueueCapExceededCountsOnce pins R2 (CAP):
// on a multi-action trigger where action 0 fires immediately and action 1 hits
// the per-target offline waiting queue cap (fire_retry.go:666), fire_count must
// increment exactly once for the single matched (trigger_id, event_id).
func TestFireCount_MultiActionOfflineQueueCapExceededCountsOnce(t *testing.T) {
	ctx := context.Background()
	cs, projID, epID := setupSQLiteTriggerStore(t)
	t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	clock := func() time.Time { return t0 }

	q := durablequeue.NewQueue(cs, durablequeue.WithQueueClock(clock))
	targetOnline := uuid.NewString()
	targetOffline := uuid.NewString()

	// Filler trigger used to saturate targetOffline's waiting-fire cap.
	fillerTr := &store.Trigger{
		ID:             uuid.NewString(),
		ProjectID:      projID,
		Name:           "cap-filler-trig",
		SourceKind:     store.TriggerSourceKindWebhook,
		SourceID:       epID,
		MatchTypes:     []string{"webhook.other"},
		ActionType:     store.TriggerActionMessage,
		ActionPayload:  `{"agentId":"` + targetOffline + `","message":"fill","offline":"queue"}`,
		SubjectDialect: store.TriggerDialectCEL,
		SubjectMode:    store.TriggerSubjectModeNew,
		Status:         store.TriggerStatusActive,
		CreatedAt:      t0,
		UpdatedAt:      t0,
	}
	require.NoError(t, cs.CreateTrigger(ctx, fillerTr))

	for i := 0; i < trigger.MaxWaitingFiresPerTarget; i++ {
		f := &store.TriggerFire{
			ID:         uuid.NewString(),
			ProjectID:  projID,
			TriggerID:  fillerTr.ID,
			EventID:    uuid.NewString(),
			Subject:    "fill",
			ActionType: store.TriggerActionMessage,
			LeaseUntil: t0.Add(10 * time.Minute),
			StartedAt:  t0,
			CreatedAt:  t0,
		}
		claimed, _, err := cs.ClaimTriggerFire(ctx, f)
		require.NoError(t, err)
		require.True(t, claimed)
		parked, capHit, err := cs.ParkTriggerFireWaiting(ctx, f.ID, projID, targetOffline, "offline", t0.Add(time.Hour), trigger.MaxWaitingFiresPerTarget, trigger.MaxWaitingFiresPerProject)
		require.NoError(t, err)
		require.True(t, parked)
		require.False(t, capHit)
	}

	tr := &store.Trigger{
		ID:         uuid.NewString(),
		ProjectID:  projID,
		Name:       "multi-action-cap-trig",
		SourceKind: store.TriggerSourceKindWebhook,
		SourceID:   epID,
		MatchTypes: []string{"webhook.received"},
		Actions: []store.TriggerAction{
			{Type: store.TriggerActionMessage, Payload: `{"agentId":"` + targetOnline + `","message":"act0"}`},
			{Type: store.TriggerActionMessage, Payload: `{"agentId":"` + targetOffline + `","message":"act1","offline":"queue"}`},
		},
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
		DedupKey:   "fire-count-cap-exceeded",
		Status:     store.TriggerEventStatusPending,
		OccurredAt: t0,
		ReceivedAt: t0,
		CreatedAt:  t0,
	}
	require.NoError(t, cs.CreateTriggerEvent(ctx, ev))

	core := &fakeRetryCore{
		fireFn: func(_ context.Context, req hubfire.FireRequest) hubfire.FireOutcome {
			if req.Event.Trigger.ActionIndex == 0 {
				return hubfire.FireOutcome{Status: hubfire.FireStatusFired, TargetAgentID: targetOnline}
			}
			return hubfire.FireOutcome{Status: hubfire.FireStatusWaiting, TargetAgentID: targetOffline, Error: "target not running"}
		},
	}
	txRunner := func(txCtx context.Context, fn func(context.Context, store.Tx, store.TriggerStore) error) error {
		return cs.WithTx(txCtx, func(tx store.Store) error { return fn(txCtx, tx, tx) })
	}
	disp, err := trigger.NewDispatcher(trigger.DispatcherConfig{
		Core:     core,
		Store:    cs,
		Queue:    q,
		TxRunner: txRunner,
		Now:      clock,
	})
	require.NoError(t, err)

	evPayload, err := json.Marshal(trigger.EventQueuePayload{Version: trigger.EventQueuePayloadVersion, EventID: ev.ID})
	require.NoError(t, err)
	res := disp.HandleItem(ctx, durablequeue.Item{Seq: 1, Kind: trigger.EventQueueKind, DedupKey: ev.ID, Payload: evPayload}, nil)
	require.True(t, res.Done)

	trAfter, err := cs.GetTrigger(ctx, tr.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, trAfter.FireCount, "cap-exceeded sibling must not double-count fire_count")
	assert.Equal(t, 0, trAfter.ErrorCount)
	assertFireCountMatchesDistinctEvents(t, ctx, cs, tr.ID)
}

// TestFireCount_MultiActionCancelStrandedCoalescingCountsOnce pins R2 (CAN):
// when a multi-action coalescing trigger is paused before the coalesce window
// elapses, cancelStrandedCoalescingFires cancels all stranded action rows for
// that event and must increment triggers.fire_count only once.
func TestFireCount_MultiActionCancelStrandedCoalescingCountsOnce(t *testing.T) {
	ctx := context.Background()
	cs, projID, epID := setupSQLiteTriggerStore(t)
	t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	now := t0
	clock := func() time.Time { return now }

	tr := &store.Trigger{
		ID:         uuid.NewString(),
		ProjectID:  projID,
		Name:       "multi-action-cancel-stranded-trig",
		SourceKind: store.TriggerSourceKindWebhook,
		SourceID:   epID,
		MatchTypes: []string{"webhook.received"},
		Actions: []store.TriggerAction{
			{Type: store.TriggerActionMessage, Payload: `{"agentId":"` + uuid.NewString() + `","message":"act0"}`},
			{Type: store.TriggerActionMessage, Payload: `{"agentId":"` + uuid.NewString() + `","message":"act1"}`},
		},
		SubjectDialect:        store.TriggerDialectCEL,
		SubjectMode:           store.TriggerSubjectModeNew,
		CoalesceWindowSeconds: 60,
		Status:                store.TriggerStatusActive,
		CreatedAt:             t0,
		UpdatedAt:             t0,
	}
	require.NoError(t, cs.CreateTrigger(ctx, tr))

	ev := &store.TriggerEvent{
		ID:         uuid.NewString(),
		ProjectID:  projID,
		SourceKind: store.TriggerSourceKindWebhook,
		SourceID:   epID,
		Type:       "webhook.received",
		Subject:    "s1",
		DedupKey:   "fire-count-cancel-stranded",
		Status:     store.TriggerEventStatusPending,
		OccurredAt: t0,
		ReceivedAt: t0,
		CreatedAt:  t0,
	}
	require.NoError(t, cs.CreateTriggerEvent(ctx, ev))

	disp, err := trigger.NewDispatcher(trigger.DispatcherConfig{
		Core:  &fakeRetryCore{},
		Store: cs,
		Now:   clock,
	})
	require.NoError(t, err)

	p, err := json.Marshal(trigger.EventQueuePayload{Version: trigger.EventQueuePayloadVersion, EventID: ev.ID})
	require.NoError(t, err)
	item := durablequeue.Item{Seq: 1, Kind: trigger.EventQueueKind, DedupKey: ev.ID, Payload: p}

	// Pass 1: creates 2 coalescing action rows for (tr.ID, ev.ID).
	res1 := disp.HandleItem(ctx, item, nil)
	require.False(t, res1.Done)

	// Pause trigger so Pass 2 does not match it and cancels both stranded rows.
	_, err = cs.UpdateTriggerStatus(ctx, tr.ID, store.TriggerStatusPaused, "paused during coalesce", 0)
	require.NoError(t, err)

	now = t0.Add(2 * time.Minute)
	res2 := disp.HandleItem(ctx, item, nil)
	require.True(t, res2.Done)

	trAfter, err := cs.GetTrigger(ctx, tr.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, trAfter.FireCount, "cancelling stranded multi-action coalescing rows must increment fire_count once")
	assert.Equal(t, 0, trAfter.ErrorCount)
	assertFireCountMatchesDistinctEvents(t, ctx, cs, tr.ID)
}

type fakeAuthorityToggleCore struct {
	fakeRetryCore
	refuse atomic.Bool
}

func (c *fakeAuthorityToggleCore) AuthorizeEventSource(_ context.Context, _ *store.TriggerEvent) (bool, error) {
	return !c.refuse.Load(), nil
}

// TestFireCount_DirectFireOnReapedCoalescingRowCountsOnce pins R2 (DIR):
// when a coalescing fire is reaped (already counted via counter_flushed=true)
// and on retry hits recordDirectFire / recordActionDirectFire (dispatcher.go:1777),
// triggers.fire_count must remain 1 rather than incrementing a second time.
func TestFireCount_DirectFireOnReapedCoalescingRowCountsOnce(t *testing.T) {
	ctx := context.Background()
	cs, projID, epID := setupSQLiteTriggerStore(t)
	t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	now := t0
	clock := func() time.Time { return now }

	tr := &store.Trigger{
		ID:                    uuid.NewString(),
		ProjectID:             projID,
		Name:                  "direct-reaped-coalesce-trig",
		SourceKind:            store.TriggerSourceKindGitHub,
		SourceID:              epID,
		MatchTypes:            []string{"github.push"},
		ActionType:            store.TriggerActionMessage,
		ActionPayload:         `{"agentId":"` + uuid.NewString() + `","message":"hi"}`,
		SubjectDialect:        store.TriggerDialectCEL,
		SubjectMode:           store.TriggerSubjectModeNew,
		CoalesceWindowSeconds: 60,
		Status:                store.TriggerStatusActive,
		CreatedAt:             t0,
		UpdatedAt:             t0,
	}
	require.NoError(t, cs.CreateTrigger(ctx, tr))

	ev := &store.TriggerEvent{
		ID:         uuid.NewString(),
		ProjectID:  projID,
		SourceKind: store.TriggerSourceKindGitHub,
		SourceID:   epID,
		Type:       "github.push",
		Subject:    "s1",
		DedupKey:   "fire-count-direct-reaped",
		Status:     store.TriggerEventStatusPending,
		OccurredAt: t0,
		ReceivedAt: t0,
		CreatedAt:  t0,
	}
	require.NoError(t, cs.CreateTriggerEvent(ctx, ev))

	trigger.RegisterTestSourceKind(t, store.TriggerSourceKindGitHub, trigger.SourceKindPolicy{
		RequiresAssociationAuth: true,
		MatchesAnySourceID:      true,
	})
	core := &fakeAuthorityToggleCore{}
	disp, err := trigger.NewDispatcher(trigger.DispatcherConfig{
		Core:  core,
		Store: cs,
		Now:   clock,
	})
	require.NoError(t, err)

	p, err := json.Marshal(trigger.EventQueuePayload{Version: trigger.EventQueuePayloadVersion, EventID: ev.ID})
	require.NoError(t, err)
	item := durablequeue.Item{Seq: 1, Kind: trigger.EventQueueKind, DedupKey: ev.ID, Payload: p}

	// Pass 1: creates coalescing row.
	res1 := disp.HandleItem(ctx, item, nil)
	require.False(t, res1.Done)

	// Reaper runs past lease_until, counting fire_count=1 and setting counter_flushed=true.
	now = t0.Add(15 * time.Minute)
	reaped, err := cs.ReapExpiredTriggerFires(ctx, now, 100)
	require.NoError(t, err)
	require.Equal(t, 1, reaped)

	// Pass 2: source authorization is revoked so dispatcher takes recordDirectFire -> FinishPendingTriggerFire.
	core.refuse.Store(true)
	now = now.Add(time.Second)
	res2 := disp.HandleItem(ctx, item, nil)
	require.True(t, res2.Done)

	fires, err := cs.ListTriggerFires(ctx, store.TriggerFireFilter{TriggerID: tr.ID}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, fires.Items, 1)
	assert.Equal(t, store.TriggerFireStatusRefused, fires.Items[0].Status, "reaped coalescing row must be finished as refused via recordDirectFire")

	trAfter, err := cs.GetTrigger(ctx, tr.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, trAfter.FireCount, "direct fire finishing a reaped coalescing row must not double-count fire_count")
	assertFireCountMatchesDistinctEvents(t, ctx, cs, tr.ID)
}

// TestFireCount_MultiActionNoQueueParkFallbackCountsOnce pins R2 (PARK):
// on a multi-action trigger when Queue is nil and action 1 hits the defensive
// parkWaitingFire fallback (fire_retry.go:577), fire_count must increment once.
func TestFireCount_MultiActionNoQueueParkFallbackCountsOnce(t *testing.T) {
	ctx := context.Background()
	cs, projID, epID := setupSQLiteTriggerStore(t)
	t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	clock := func() time.Time { return t0 }

	targetOnline := uuid.NewString()
	targetOffline := uuid.NewString()

	tr := &store.Trigger{
		ID:         uuid.NewString(),
		ProjectID:  projID,
		Name:       "multi-action-no-queue-park-trig",
		SourceKind: store.TriggerSourceKindWebhook,
		SourceID:   epID,
		MatchTypes: []string{"webhook.received"},
		Actions: []store.TriggerAction{
			{Type: store.TriggerActionMessage, Payload: `{"agentId":"` + targetOnline + `","message":"act0"}`},
			{Type: store.TriggerActionMessage, Payload: `{"agentId":"` + targetOffline + `","message":"act1","offline":"queue"}`},
		},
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
		DedupKey:   "fire-count-no-queue-park",
		Status:     store.TriggerEventStatusPending,
		OccurredAt: t0,
		ReceivedAt: t0,
		CreatedAt:  t0,
	}
	require.NoError(t, cs.CreateTriggerEvent(ctx, ev))

	core := &fakeRetryCore{
		fireFn: func(_ context.Context, req hubfire.FireRequest) hubfire.FireOutcome {
			if req.Event.Trigger.ActionIndex == 0 {
				return hubfire.FireOutcome{Status: hubfire.FireStatusFired, TargetAgentID: targetOnline}
			}
			return hubfire.FireOutcome{Status: hubfire.FireStatusWaiting, TargetAgentID: targetOffline, Error: "target not running"}
		},
	}
	// Queue intentionally nil to exercise parkWaitingFire's defensive fallback.
	disp, err := trigger.NewDispatcher(trigger.DispatcherConfig{
		Core:  core,
		Store: cs,
		Now:   clock,
	})
	require.NoError(t, err)

	evPayload, err := json.Marshal(trigger.EventQueuePayload{Version: trigger.EventQueuePayloadVersion, EventID: ev.ID})
	require.NoError(t, err)
	res := disp.HandleItem(ctx, durablequeue.Item{Seq: 1, Kind: trigger.EventQueueKind, DedupKey: ev.ID, Payload: evPayload}, nil)
	require.True(t, res.Done)

	trAfter, err := cs.GetTrigger(ctx, tr.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, trAfter.FireCount, "no-queue park fallback sibling must not double-count fire_count")
	assert.Equal(t, 0, trAfter.ErrorCount)
	assertFireCountMatchesDistinctEvents(t, ctx, cs, tr.ID)
}
