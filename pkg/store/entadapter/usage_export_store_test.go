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
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

func TestUsageAnalyticsExportState_RoundTrip(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)
	t.Cleanup(func() { _ = cs.Close() })

	// Absent row returns zero-value state, not an error.
	st, err := cs.GetUsageAnalyticsExportState(ctx)
	require.NoError(t, err)
	require.NotNil(t, st)
	assert.Nil(t, st.Cursor)
	assert.Nil(t, st.LastExportAt)
	assert.Empty(t, st.LastObjectKey)

	// Nil state rejected.
	err = cs.SaveUsageAnalyticsExportState(ctx, nil)
	require.ErrorIs(t, err, store.ErrInvalidInput)

	// Save initial state and read back.
	curTS := time.Now().UTC().Add(-10 * time.Minute).Truncate(time.Microsecond)
	expAt := time.Now().UTC().Add(-5 * time.Minute).Truncate(time.Microsecond)
	err = cs.SaveUsageAnalyticsExportState(ctx, &store.UsageAnalyticsExportState{
		Cursor:        &store.UsageExportCursor{ReceivedAt: curTS, EventID: "evt-001", HubID: "hub-1"},
		LastExportAt:  &expAt,
		LastObjectKey: "hub-1/analytics/v1/usage_events/dt=2026-06-01/01ARZ3NDEKTSV4RRFFQ69G5FAV.jsonl.gz",
	})
	require.NoError(t, err)

	got, err := cs.GetUsageAnalyticsExportState(ctx)
	require.NoError(t, err)
	require.NotNil(t, got.Cursor)
	assert.True(t, got.Cursor.ReceivedAt.Equal(curTS))
	assert.Equal(t, "evt-001", got.Cursor.EventID)
	assert.Equal(t, "hub-1", got.Cursor.HubID)
	require.NotNil(t, got.LastExportAt)
	assert.True(t, got.LastExportAt.Equal(expAt))
	assert.Equal(t, "hub-1/analytics/v1/usage_events/dt=2026-06-01/01ARZ3NDEKTSV4RRFFQ69G5FAV.jsonl.gz", got.LastObjectKey)

	// Upsert updates existing row cleanly.
	curTS2 := curTS.Add(time.Minute)
	err = cs.SaveUsageAnalyticsExportState(ctx, &store.UsageAnalyticsExportState{
		Cursor:        &store.UsageExportCursor{ReceivedAt: curTS2, EventID: "evt-002"},
		LastObjectKey: "hub-1/analytics/v1/usage_events/dt=2026-06-01/01ARZ3NDEKTSV4RRFFQ69G5FAW.jsonl.gz",
	})
	require.NoError(t, err)

	got2, err := cs.GetUsageAnalyticsExportState(ctx)
	require.NoError(t, err)
	require.NotNil(t, got2.Cursor)
	assert.True(t, got2.Cursor.ReceivedAt.Equal(curTS2))
	assert.Equal(t, "evt-002", got2.Cursor.EventID)
}

func TestListUsageEventsForExport_CursorPagingEqualReceivedAtTiesAndLagWindow(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)
	t.Cleanup(func() { _ = cs.Close() })

	projectID := createTestProject(t, cs, "export-paging")
	agentID := uuid.NewString()
	runID := "run-" + uuid.NewString()
	seedRunForIngestTest(t, cs, projectID, agentID, runID, nil)

	base := time.Now().UTC().Truncate(time.Second).Add(-20 * time.Minute)
	t1 := base
	t2 := base.Add(2 * time.Minute) // 4 rows share exact received_at == t2
	t3 := base.Add(5 * time.Minute) // inside lag window when now = base + 6m (lag = 2m -> cutoff = base + 4m)

	seedEvent := func(eventID string, receivedAt time.Time) {
		t.Helper()
		_, err := client.UsageEvent.Create().
			SetHubID("hub-1").
			SetEventID(eventID).
			SetRunID(runID).
			SetProjectID(projectID).
			SetAgentID(agentID).
			SetHarness("claude").
			SetModel("claude-sonnet-4-6").
			SetModelSource("event").
			SetUsageSource("native").
			SetStatus("success").
			SetCalls(1).
			SetInput(100).
			SetTokenStatus("reported").
			SetEventTs(receivedAt.Add(-time.Second)).
			SetReceivedAt(receivedAt).
			Save(ctx)
		require.NoError(t, err)
	}

	// Insert intentionally out of event_id order to verify SQL ORDER BY (received_at, event_id).
	seedEvent("evt-t1", t1)
	seedEvent("evt-t2-d", t2)
	seedEvent("evt-t2-b", t2)
	seedEvent("evt-t2-a", t2)
	seedEvent("evt-t2-c", t2)
	seedEvent("evt-t3-lagged", t3)

	// Invalid limit rejected.
	_, err := cs.ListUsageEventsForExport(ctx, nil, t2, 0)
	require.ErrorIs(t, err, store.ErrInvalidInput)

	// Lag window: receivedBefore = base + 4m excludes t3 (base + 5m), includes t1 and all four t2 ties.
	receivedBefore := base.Add(4 * time.Minute)

	// Page through with batch size 2 across the 4-way received_at tie at t2.
	var collected []string
	var cursor *store.UsageExportCursor
	for page := 0; page < 10; page++ {
		rows, err := cs.ListUsageEventsForExport(ctx, cursor, receivedBefore, 2)
		require.NoError(t, err)
		if len(rows) == 0 {
			break
		}
		for _, r := range rows {
			collected = append(collected, r.EventID)
		}
		last := rows[len(rows)-1]
		cursor = &store.UsageExportCursor{
			ReceivedAt: last.ReceivedAt,
			EventID:    last.EventID,
		}
	}

	assert.Equal(t, []string{"evt-t1", "evt-t2-a", "evt-t2-b", "evt-t2-c", "evt-t2-d"}, collected,
		"must page deterministically across equal received_at ties and exclude rows newer than receivedBefore")

	// OldestUnexportedUsageEventReceivedAt sees the lagged row t3 even though it was outside receivedBefore.
	oldest, err := cs.OldestUnexportedUsageEventReceivedAt(ctx, cursor)
	require.NoError(t, err)
	require.NotNil(t, oldest)
	assert.True(t, oldest.Equal(t3))

	// Advance receivedBefore to exact t3: boundary is inclusive (received_at <= receivedBefore).
	rows, err := cs.ListUsageEventsForExport(ctx, cursor, t3, 10)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, "evt-t3-lagged", rows[0].EventID)

	cursor = &store.UsageExportCursor{
		ReceivedAt: rows[0].ReceivedAt,
		EventID:    rows[0].EventID,
	}

	// Caught up: oldest unexported is nil.
	oldest, err = cs.OldestUnexportedUsageEventReceivedAt(ctx, cursor)
	require.NoError(t, err)
	assert.Nil(t, oldest)
}

func TestExportCursor_SameEventIDDifferentHub_PagesAndRetentionPreservesUnexported(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)
	t.Cleanup(func() { _ = cs.Close() })

	projectID := createTestProject(t, cs, "export-hub-tie")
	agentID := uuid.NewString()
	runID := "run-hub-tie-" + uuid.NewString()
	seedRunForIngestTest(t, cs, projectID, agentID, runID, nil)

	ts := time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC)
	eventTS := time.Date(2026, 9, 15, 11, 59, 0, 0, time.UTC)

	// Insert out of hub_id order to verify deterministic (received_at, event_id, hub_id) ordering.
	for _, hubID := range []string{"hub-2", "hub-1"} {
		_, err := client.UsageEvent.Create().
			SetHubID(hubID).
			SetEventID("evt-shared").
			SetRunID(runID).
			SetProjectID(projectID).
			SetAgentID(agentID).
			SetHarness("claude").
			SetModel("claude-sonnet-4-6").
			SetModelSource("event").
			SetUsageSource("native").
			SetStatus("success").
			SetCalls(1).
			SetInput(100).
			SetTokenStatus("reported").
			SetEventTs(eventTS).
			SetReceivedAt(ts).
			Save(ctx)
		require.NoError(t, err)
	}

	// Page 1 returns hub-1 first.
	page1, err := cs.ListUsageEventsForExport(ctx, nil, ts.Add(time.Minute), 1)
	require.NoError(t, err)
	require.Len(t, page1, 1)
	assert.Equal(t, "hub-1", page1[0].HubID)
	assert.Equal(t, "evt-shared", page1[0].EventID)

	cursor1 := &store.UsageExportCursor{
		ReceivedAt: page1[0].ReceivedAt,
		EventID:    page1[0].EventID,
		HubID:      page1[0].HubID,
	}

	// Lag metric still sees the unexported hub-2 row.
	oldest, err := cs.OldestUnexportedUsageEventReceivedAt(ctx, cursor1)
	require.NoError(t, err)
	require.NotNil(t, oldest)
	assert.True(t, oldest.Equal(ts))

	// Retention sweep at cursor1 must delete only hub-1 and preserve unexported hub-2.
	cutoff := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	deleted, err := cs.SweepUsageEventsBatch(ctx, cutoff, cursor1, 100)
	require.NoError(t, err)
	assert.Equal(t, int64(1), deleted)

	// Page 2 returns the preserved hub-2 row.
	page2, err := cs.ListUsageEventsForExport(ctx, cursor1, ts.Add(time.Minute), 10)
	require.NoError(t, err)
	require.Len(t, page2, 1)
	assert.Equal(t, "hub-2", page2[0].HubID)
	assert.Equal(t, "evt-shared", page2[0].EventID)

	cursor2 := &store.UsageExportCursor{
		ReceivedAt: page2[0].ReceivedAt,
		EventID:    page2[0].EventID,
		HubID:      page2[0].HubID,
	}

	// After exporting hub-2, lag is nil and retention can delete hub-2.
	oldest, err = cs.OldestUnexportedUsageEventReceivedAt(ctx, cursor2)
	require.NoError(t, err)
	assert.Nil(t, oldest)

	deleted, err = cs.SweepUsageEventsBatch(ctx, cutoff, cursor2, 100)
	require.NoError(t, err)
	assert.Equal(t, int64(1), deleted)
}
