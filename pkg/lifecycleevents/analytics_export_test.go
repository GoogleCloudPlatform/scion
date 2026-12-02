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

package lifecycleevents

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func testAgentForExport(id, projectID string) *store.Agent {
	return &store.Agent{
		ID:        id,
		ProjectID: projectID,
		Name:      "agent-export",
		Slug:      "agent-export",
		Phase:     "created",
	}
}

func TestObserver_AnalyticsExportDualEnqueueAndFlagOff(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	var exportOn atomic.Bool
	db := newMemDB()
	obs, err := NewObserver(ObserverConfig{
		HubID:                  "hub-test",
		ProducerBuild:          "test",
		Now:                    func() time.Time { return now },
		AnalyticsExportEnabled: exportOn.Load,
	})
	require.NoError(t, err)

	// Flag OFF: writes outbox only, zero durable queue items.
	a1 := testAgentForExport("00000000-0000-0000-0000-000000000001", "00000000-0000-0000-0000-000000000010")
	require.NoError(t, db.observe(ctx, obs, store.AgentWrite{Op: store.AgentWriteCreate, After: a1, Now: now}))
	require.Len(t, db.outbox, 1)
	assert.Empty(t, db.queue, "flag off must not enqueue durable queue items")

	// Flag ON: writes outbox and durable queue item with identical bytes.
	exportOn.Store(true)
	a2 := testAgentForExport("00000000-0000-0000-0000-000000000002", "00000000-0000-0000-0000-000000000010")
	require.NoError(t, db.observe(ctx, obs, store.AgentWrite{Op: store.AgentWriteCreate, After: a2, Now: now}))
	require.Len(t, db.outbox, 2)
	require.Len(t, db.queue, 1)

	outRow := db.outbox[2]
	qRow := db.queue[1]
	assert.Equal(t, store.DurableQueueKindAnalyticsLifecycleExport, qRow.Kind)
	assert.Equal(t, outRow.EventID, qRow.DedupKey)
	assert.Equal(t, a2.ProjectID, qRow.ProjectID)
	assert.Equal(t, outRow.Payload, qRow.Payload, "queue payload must match outbox payload verbatim")
}

func TestObserver_AnalyticsExportNoSinkSkipsOutbox(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	woken := false
	db := newMemDB()
	obs, err := NewObserver(ObserverConfig{
		HubID:                  "hub-test",
		ProducerBuild:          "test",
		Now:                    func() time.Time { return now },
		DisableOutbox:          true,
		AnalyticsExportEnabled: func() bool { return true },
		OnEnqueued:             func() { woken = true },
	})
	require.NoError(t, err)

	a := testAgentForExport("00000000-0000-0000-0000-000000000003", "00000000-0000-0000-0000-000000000010")
	require.NoError(t, db.observe(ctx, obs, store.AgentWrite{Op: store.AgentWriteCreate, After: a, Now: now}))

	assert.Empty(t, db.outbox, "no-sink export mode must not write outbox rows")
	require.Len(t, db.queue, 1, "no-sink export mode must still enqueue durable queue item")
	assert.Equal(t, store.DurableQueueKindAnalyticsLifecycleExport, db.queue[1].Kind)
	assert.False(t, woken, "outbox drainer wake callback must not fire when outbox is disabled")
}

func TestObserver_AnalyticsExportDuplicateIgnored(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	fixedID := "evt-fixed-duplicate"

	db := newMemDB()
	db.queueDedup[store.DurableQueueKindAnalyticsLifecycleExport+"\x00"+fixedID] = true

	obs, err := NewObserver(ObserverConfig{
		HubID:                  "hub-test",
		ProducerBuild:          "test",
		Now:                    func() time.Time { return now },
		NewEventID:             func() string { return fixedID },
		AnalyticsExportEnabled: func() bool { return true },
	})
	require.NoError(t, err)

	a := testAgentForExport("00000000-0000-0000-0000-000000000004", "00000000-0000-0000-0000-000000000010")
	require.NoError(t, db.observe(ctx, obs, store.AgentWrite{Op: store.AgentWriteCreate, After: a, Now: now}))
	require.Len(t, db.outbox, 1, "outbox row must still commit when durable queue reports ErrDuplicate")
	assert.Empty(t, db.queue, "duplicate queue item was not inserted twice")
}

func TestObserver_AnalyticsExportRollbackOnFailure(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	t.Run("outbox failure prevents queue item", func(t *testing.T) {
		db := newMemDB()
		db.failInsert = errors.New("injected outbox failure")
		obs, err := NewObserver(ObserverConfig{
			HubID:                  "hub-test",
			ProducerBuild:          "test",
			Now:                    func() time.Time { return now },
			AnalyticsExportEnabled: func() bool { return true },
		})
		require.NoError(t, err)

		a := testAgentForExport("00000000-0000-0000-0000-000000000005", "00000000-0000-0000-0000-000000000010")
		err = db.observe(ctx, obs, store.AgentWrite{Op: store.AgentWriteCreate, After: a, Now: now})
		require.Error(t, err)
		assert.Empty(t, db.outbox)
		assert.Empty(t, db.queue)
		assert.Empty(t, db.cursors)
	})

	t.Run("queue failure rolls back outbox and cursor", func(t *testing.T) {
		db := newMemDB()
		db.failQueue = errors.New("injected queue failure")
		obs, err := NewObserver(ObserverConfig{
			HubID:                  "hub-test",
			ProducerBuild:          "test",
			Now:                    func() time.Time { return now },
			AnalyticsExportEnabled: func() bool { return true },
		})
		require.NoError(t, err)

		a := testAgentForExport("00000000-0000-0000-0000-000000000006", "00000000-0000-0000-0000-000000000010")
		err = db.observe(ctx, obs, store.AgentWrite{Op: store.AgentWriteCreate, After: a, Now: now})
		require.Error(t, err)
		assert.Empty(t, db.outbox)
		assert.Empty(t, db.queue)
		assert.Empty(t, db.cursors)
	})
}
