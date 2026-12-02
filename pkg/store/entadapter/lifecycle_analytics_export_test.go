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
	"database/sql"
	"sync/atomic"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/lifecycleevents"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetryemit"
)

func TestLifecycleAnalyticsExport_SameTransactionDualEnqueueAndFlagOff(t *testing.T) {
	ctx := context.Background()
	cs := newTestCompositeStore(t)
	projectID := uuid.NewString()
	require.NoError(t, cs.CreateProject(ctx, &store.Project{ID: projectID, Name: "lc-exp", Slug: "lc-exp-" + projectID[:8]}))

	var exportOn atomic.Bool
	obs, err := lifecycleevents.NewObserver(lifecycleevents.ObserverConfig{
		HubID:                  "hub-test",
		ProducerBuild:          "test",
		Counters:               telemetryemit.NewMemoryCounters(),
		AnalyticsExportEnabled: exportOn.Load,
	})
	require.NoError(t, err)
	cs.SetAgentWriteObserver(obs)

	// 1. Flag OFF: outbox written, durable_queue_items untouched.
	aOff := makeAgent(projectID, "lc-flag-off")
	createCtx := lifecycleevents.WithCreateContext(ctx, lifecycleevents.CreateContext{CreatorType: "user", CreatorID: "u1"})
	require.NoError(t, cs.WithTx(ctx, func(tx store.Store) error { return tx.CreateAgent(createCtx, aOff) }))

	statsOff, err := cs.DurableQueueStats(ctx, store.DurableQueueKindAnalyticsLifecycleExport, "", time.Now().UTC())
	require.NoError(t, err)
	assert.Zero(t, statsOff.Pending, "flag off must not enqueue any durable queue items")

	// 2. Flag ON: both outbox and durable_queue_items written in the same transaction.
	exportOn.Store(true)
	aOn := makeAgent(projectID, "lc-flag-on")
	require.NoError(t, cs.WithTx(ctx, func(tx store.Store) error { return tx.CreateAgent(createCtx, aOn) }))

	_, outboxRows := lifecycleEvents(t, cs, aOn.ID)
	require.Len(t, outboxRows, 1)

	now := time.Now().UTC()
	claimed, err := cs.ClaimDurableItems(ctx, store.DurableQueueKindAnalyticsLifecycleExport, "test-owner", now.Add(time.Minute), now.Add(2*time.Minute), 10, 1)
	require.NoError(t, err)
	require.Len(t, claimed, 1)
	assert.Equal(t, outboxRows[0].EventID, claimed[0].DedupKey)
	assert.Equal(t, projectID, claimed[0].ProjectID)
	assert.Equal(t, outboxRows[0].Payload, claimed[0].Payload, "durable queue payload must match outbox payload verbatim")
}

func TestLifecycleAnalyticsExport_DuplicateEnqueueIsSuccess(t *testing.T) {
	ctx := context.Background()
	cs := newTestCompositeStore(t)
	projectID := uuid.NewString()
	require.NoError(t, cs.CreateProject(ctx, &store.Project{ID: projectID, Name: "lc-dup", Slug: "lc-dup-" + projectID[:8]}))

	fixedEventID := uuid.NewString()
	prePayload := []byte(`{"schema_version":1,"event_type":"agent.lifecycle","event_id":"` + fixedEventID + `","transition":"created"}`)
	_, err := cs.EnqueueDurableItem(ctx, nil, store.DurableQueueRow{
		Kind:      store.DurableQueueKindAnalyticsLifecycleExport,
		DedupKey:  fixedEventID,
		ProjectID: projectID,
		Payload:   prePayload,
	})
	require.NoError(t, err)

	obs, err := lifecycleevents.NewObserver(lifecycleevents.ObserverConfig{
		HubID:                  "hub-test",
		ProducerBuild:          "test",
		NewEventID:             func() string { return fixedEventID },
		AnalyticsExportEnabled: func() bool { return true },
	})
	require.NoError(t, err)
	cs.SetAgentWriteObserver(obs)

	a := makeAgent(projectID, "lc-dup-agent")
	createCtx := lifecycleevents.WithCreateContext(ctx, lifecycleevents.CreateContext{CreatorType: "user", CreatorID: "u1"})
	require.NoError(t, cs.WithTx(ctx, func(tx store.Store) error { return tx.CreateAgent(createCtx, a) }))

	// Agent and outbox row committed; queue still has exactly 1 row (no duplicate error).
	_, outboxRows := lifecycleEvents(t, cs, a.ID)
	require.Len(t, outboxRows, 1)
	stats, err := cs.DurableQueueStats(ctx, store.DurableQueueKindAnalyticsLifecycleExport, "", time.Now().UTC())
	require.NoError(t, err)
	assert.Equal(t, int64(1), stats.Pending)
}

func TestLifecycleAnalyticsExport_OutboxFailurePreventsQueueItem(t *testing.T) {
	ctx := context.Background()
	cs := newTestCompositeStore(t)
	projectID := uuid.NewString()
	require.NoError(t, cs.CreateProject(ctx, &store.Project{ID: projectID, Name: "lc-of", Slug: "lc-of-" + projectID[:8]}))

	// Reuse the same event_id so the second CreateAgent hits a UNIQUE violation
	// on agent_lifecycle_outbox.event_id and fails the outbox insert.
	fixedEventID := uuid.NewString()
	obsFirst, err := lifecycleevents.NewObserver(lifecycleevents.ObserverConfig{
		HubID:         "hub-test",
		ProducerBuild: "test",
		NewEventID:    func() string { return fixedEventID },
	})
	require.NoError(t, err)
	cs.SetAgentWriteObserver(obsFirst)

	createCtx := lifecycleevents.WithCreateContext(ctx, lifecycleevents.CreateContext{CreatorType: "user", CreatorID: "u1"})
	a1 := makeAgent(projectID, "lc-of-1")
	require.NoError(t, cs.WithTx(ctx, func(tx store.Store) error { return tx.CreateAgent(createCtx, a1) }))

	// Now enable analytics export and trigger a conflicting outbox insert.
	obsSecond, err := lifecycleevents.NewObserver(lifecycleevents.ObserverConfig{
		HubID:                  "hub-test",
		ProducerBuild:          "test",
		NewEventID:             func() string { return fixedEventID },
		AnalyticsExportEnabled: func() bool { return true },
	})
	require.NoError(t, err)
	cs.SetAgentWriteObserver(obsSecond)

	a2 := makeAgent(projectID, "lc-of-2")
	err = cs.WithTx(ctx, func(tx store.Store) error { return tx.CreateAgent(createCtx, a2) })
	require.Error(t, err, "conflicting outbox insert must fail the transaction")

	stats, err := cs.DurableQueueStats(ctx, store.DurableQueueKindAnalyticsLifecycleExport, "", time.Now().UTC())
	require.NoError(t, err)
	assert.Zero(t, stats.Pending, "outbox failure must prevent any durable queue item from committing")
}

func TestLifecycleAnalyticsExport_QueueFailureRollsBackOutboxAndAgent(t *testing.T) {
	ctx := context.Background()
	cs := newTestCompositeStore(t)
	projectID := uuid.NewString()
	require.NoError(t, cs.CreateProject(ctx, &store.Project{ID: projectID, Name: "lc-qf", Slug: "lc-qf-" + projectID[:8]}))

	// Install a trigger that aborts any INSERT into durable_queue_items.
	// If enqueue runs inside the same DB transaction as CreateAgent and
	// InsertLifecycleOutbox, the whole transaction rolls back (no agent, no
	// outbox row, no queue row).
	var res sql.Result
	if cs.client.Driver().Dialect() == dialect.Postgres {
		require.NoError(t, cs.client.Driver().Exec(ctx,
			`CREATE OR REPLACE FUNCTION test_fail_dq_insert_fn() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'injected queue insert failure'; END; $$;`,
			[]any{}, &res))
		require.NoError(t, cs.client.Driver().Exec(ctx,
			`CREATE TRIGGER test_fail_dq_insert BEFORE INSERT ON durable_queue_items FOR EACH ROW EXECUTE FUNCTION test_fail_dq_insert_fn();`,
			[]any{}, &res))
		t.Cleanup(func() {
			var dropRes sql.Result
			_ = cs.client.Driver().Exec(context.Background(), `DROP TRIGGER IF EXISTS test_fail_dq_insert ON durable_queue_items;`, []any{}, &dropRes)
			_ = cs.client.Driver().Exec(context.Background(), `DROP FUNCTION IF EXISTS test_fail_dq_insert_fn();`, []any{}, &dropRes)
		})
	} else {
		require.NoError(t, cs.client.Driver().Exec(ctx,
			`CREATE TRIGGER test_fail_dq_insert BEFORE INSERT ON durable_queue_items BEGIN SELECT RAISE(ABORT, 'injected queue insert failure'); END;`,
			[]any{}, &res))
		t.Cleanup(func() {
			var dropRes sql.Result
			_ = cs.client.Driver().Exec(context.Background(), `DROP TRIGGER IF EXISTS test_fail_dq_insert;`, []any{}, &dropRes)
		})
	}

	obs, err := lifecycleevents.NewObserver(lifecycleevents.ObserverConfig{
		HubID:                  "hub-test",
		ProducerBuild:          "test",
		AnalyticsExportEnabled: func() bool { return true },
	})
	require.NoError(t, err)
	cs.SetAgentWriteObserver(obs)

	createCtx := lifecycleevents.WithCreateContext(ctx, lifecycleevents.CreateContext{CreatorType: "user", CreatorID: "u1"})
	a := makeAgent(projectID, "lc-qf-agent")
	err = cs.WithTx(ctx, func(tx store.Store) error { return tx.CreateAgent(createCtx, a) })
	require.Error(t, err, "durable queue insert failure must roll back the transaction")

	// Agent must not exist.
	_, getErr := cs.GetAgent(ctx, a.ID)
	assert.ErrorIs(t, getErr, store.ErrNotFound, "agent write must roll back when queue insert fails")

	// Outbox must be empty.
	hasOutbox, err := cs.LifecycleOutboxHasRows(ctx)
	require.NoError(t, err)
	assert.False(t, hasOutbox, "outbox insert must roll back when queue insert fails")

	// Queue must be empty.
	stats, err := cs.DurableQueueStats(ctx, store.DurableQueueKindAnalyticsLifecycleExport, "", time.Now().UTC())
	require.NoError(t, err)
	assert.Zero(t, stats.Pending)
}

func TestDurableQueue_BatchCompleteAndFail(t *testing.T) {
	ctx := context.Background()
	cs := newTestCompositeStore(t)
	now := time.Now().UTC().Truncate(time.Second)
	kind := store.DurableQueueKindAnalyticsLifecycleExport

	var seqs []int64
	for i := 0; i < 5; i++ {
		seq, err := cs.EnqueueDurableItem(ctx, nil, store.DurableQueueRow{
			Kind:          kind,
			DedupKey:      uuid.NewString(),
			Payload:       []byte(`{"schema_version":1,"event_type":"agent.lifecycle","event_id":"e"}`),
			CreatedAt:     now,
			NotBefore:     now,
			NextAttemptAt: now,
		})
		require.NoError(t, err)
		seqs = append(seqs, seq)
	}

	claimed, err := cs.ClaimDurableItems(ctx, kind, "owner-a", now.Add(time.Second), now.Add(time.Minute), 5, 1)
	require.NoError(t, err)
	require.Len(t, claimed, 5)

	// Wrong owner cannot fail or complete.
	n, err := cs.FailDurableItemsBatch(ctx, seqs[:2], "wrong-owner", store.DurableQueueFailure{
		CountAttempt:  true,
		NextAttemptAt: now.Add(10 * time.Second),
		LastError:     "should-not-apply",
	})
	require.NoError(t, err)
	assert.Zero(t, n)

	// Right owner fails first 2 items and completes remaining 3.
	n, err = cs.FailDurableItemsBatch(ctx, seqs[:2], "owner-a", store.DurableQueueFailure{
		CountAttempt:  true,
		NextAttemptAt: now.Add(10 * time.Second),
		LastError:     "transient",
	})
	require.NoError(t, err)
	assert.Equal(t, 2, n)

	n, err = cs.CompleteDurableItemsBatch(ctx, seqs[2:], "owner-a")
	require.NoError(t, err)
	assert.Equal(t, 3, n)

	stats, err := cs.DurableQueueStats(ctx, kind, "", now.Add(time.Second))
	require.NoError(t, err)
	assert.Equal(t, int64(2), stats.Pending)
}
