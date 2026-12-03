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

func TestUsageCloudLoggingForwarderState_RoundTrip(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)
	t.Cleanup(func() { _ = cs.Close() })

	// Absent row returns zero-value state, not an error.
	st, err := cs.GetUsageCloudLoggingForwarderState(ctx)
	require.NoError(t, err)
	require.NotNil(t, st)
	assert.Nil(t, st.Cursor)
	assert.Nil(t, st.LastForwardedAt)

	// Nil state rejected.
	err = cs.SaveUsageCloudLoggingForwarderState(ctx, nil)
	require.ErrorIs(t, err, store.ErrInvalidInput)

	// Save initial state and read back.
	curTS := time.Now().UTC().Add(-10 * time.Minute).Truncate(time.Microsecond)
	fwdAt := time.Now().UTC().Add(-5 * time.Minute).Truncate(time.Microsecond)
	err = cs.SaveUsageCloudLoggingForwarderState(ctx, &store.UsageCloudLoggingForwarderState{
		Cursor:          &store.UsageExportCursor{ReceivedAt: curTS, EventID: "evt-cl-001", HubID: "hub-1"},
		LastForwardedAt: &fwdAt,
	})
	require.NoError(t, err)

	got, err := cs.GetUsageCloudLoggingForwarderState(ctx)
	require.NoError(t, err)
	require.NotNil(t, got.Cursor)
	assert.True(t, got.Cursor.ReceivedAt.Equal(curTS))
	assert.Equal(t, "evt-cl-001", got.Cursor.EventID)
	assert.Equal(t, "hub-1", got.Cursor.HubID)
	require.NotNil(t, got.LastForwardedAt)
	assert.True(t, got.LastForwardedAt.Equal(fwdAt))

	// Upsert updates existing row cleanly and does not collide with GCS export state.
	curTS2 := curTS.Add(time.Minute)
	err = cs.SaveUsageCloudLoggingForwarderState(ctx, &store.UsageCloudLoggingForwarderState{
		Cursor: &store.UsageExportCursor{ReceivedAt: curTS2, EventID: "evt-cl-002"},
	})
	require.NoError(t, err)

	got2, err := cs.GetUsageCloudLoggingForwarderState(ctx)
	require.NoError(t, err)
	require.NotNil(t, got2.Cursor)
	assert.True(t, got2.Cursor.ReceivedAt.Equal(curTS2))
	assert.Equal(t, "evt-cl-002", got2.Cursor.EventID)

	gcsState, err := cs.GetUsageAnalyticsExportState(ctx)
	require.NoError(t, err)
	assert.Nil(t, gcsState.Cursor, "forwarder state must be isolated from GCS export state")
}

func TestUsageCloudLoggingForwarder_TrimBeforeAgeAndExcessRows(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)
	t.Cleanup(func() { _ = cs.Close() })

	projectID := createTestProject(t, cs, "clfwd-trim")
	agentID := uuid.NewString()
	runID := "run-" + uuid.NewString()
	seedRunForIngestTest(t, cs, projectID, agentID, runID, nil)

	now := time.Now().UTC().Truncate(time.Second)
	tOld1 := now.Add(-100 * time.Hour)
	tOld2 := now.Add(-80 * time.Hour) // two ties at tOld2
	tMid := now.Add(-10 * time.Hour)  // three ties at tMid
	tNew := now.Add(-5 * time.Minute)
	tLagged := now.Add(-30 * time.Second) // inside 2m lag window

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

	seedEvent("evt-old-1", tOld1)
	seedEvent("evt-old-2b", tOld2)
	seedEvent("evt-old-2a", tOld2)
	seedEvent("evt-mid-c", tMid)
	seedEvent("evt-mid-a", tMid)
	seedEvent("evt-mid-b", tMid)
	seedEvent("evt-new-1", tNew)
	seedEvent("evt-lagged", tLagged)

	// 1. TrimUsageEventsBeforeAge with 72h cutoff trims evt-old-1, evt-old-2a, evt-old-2b (3 rows),
	// returning the highest (received_at, event_id) among them: (tOld2, evt-old-2b).
	ageCutoff := now.Add(-72 * time.Hour)
	cur, skipped, err := cs.TrimUsageEventsBeforeAge(ctx, nil, ageCutoff)
	require.NoError(t, err)
	require.NotNil(t, cur)
	assert.Equal(t, int64(3), skipped)
	assert.True(t, cur.ReceivedAt.Equal(tOld2))
	assert.Equal(t, "evt-old-2b", cur.EventID)

	// Calling again from the returned cursor finds nothing else older than ageCutoff.
	curAgain, skippedAgain, err := cs.TrimUsageEventsBeforeAge(ctx, cur, ageCutoff)
	require.NoError(t, err)
	assert.Nil(t, curAgain)
	assert.Zero(t, skippedAgain)

	// 2. TrimUsageEventsExcessRows rejects invalid maxBacklogRows <= 0.
	_, _, err = cs.TrimUsageEventsExcessRows(ctx, cur, now.Add(-2*time.Minute), 0)
	require.ErrorIs(t, err, store.ErrInvalidInput)

	// Eligible rows after cur with received_at <= now-2m are:
	// evt-mid-a, evt-mid-b, evt-mid-c, evt-new-1 (4 rows; evt-lagged is excluded).
	receivedBefore := now.Add(-2 * time.Minute)

	// Within bound (maxBacklogRows = 4) -> no trim.
	curNoTrim, skippedNoTrim, err := cs.TrimUsageEventsExcessRows(ctx, cur, receivedBefore, 4)
	require.NoError(t, err)
	assert.Nil(t, curNoTrim)
	assert.Zero(t, skippedNoTrim)

	// Bound = 2 -> trims excess 2 rows (evt-mid-a, evt-mid-b), returning cursor at evt-mid-b.
	curExcess, skippedExcess, err := cs.TrimUsageEventsExcessRows(ctx, cur, receivedBefore, 2)
	require.NoError(t, err)
	require.NotNil(t, curExcess)
	assert.Equal(t, int64(2), skippedExcess)
	assert.True(t, curExcess.ReceivedAt.Equal(tMid))
	assert.Equal(t, "evt-mid-b", curExcess.EventID)

	// Verify remaining eligible rows after curExcess are exactly evt-mid-c and evt-new-1.
	rem, err := cs.ListUsageEventsForExport(ctx, curExcess, receivedBefore, 10)
	require.NoError(t, err)
	require.Len(t, rem, 2)
	assert.Equal(t, "evt-mid-c", rem[0].EventID)
	assert.Equal(t, "evt-new-1", rem[1].EventID)
}

func TestUsageCloudLoggingForwarder_TrimSameEventIDDifferentHub(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)
	t.Cleanup(func() { _ = cs.Close() })

	projectID := createTestProject(t, cs, "clfwd-trim-hub-tie")
	agentID := uuid.NewString()
	runID := "run-trim-hub-" + uuid.NewString()
	seedRunForIngestTest(t, cs, projectID, agentID, runID, nil)

	now := time.Now().UTC().Truncate(time.Second)
	tOld := now.Add(-100 * time.Hour)
	tMid := now.Add(-10 * time.Hour)

	seedEvent := func(hubID, eventID string, receivedAt time.Time) {
		t.Helper()
		_, err := client.UsageEvent.Create().
			SetHubID(hubID).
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

	seedEvent("hub-2", "evt-old", tOld)
	seedEvent("hub-1", "evt-old", tOld)
	seedEvent("hub-2", "evt-mid", tMid)
	seedEvent("hub-1", "evt-mid", tMid)

	// Age trim must pick the highest (received_at, event_id, hub_id): (tOld, evt-old, hub-2).
	ageCutoff := now.Add(-72 * time.Hour)
	curAge, skippedAge, err := cs.TrimUsageEventsBeforeAge(ctx, nil, ageCutoff)
	require.NoError(t, err)
	require.NotNil(t, curAge)
	assert.Equal(t, int64(2), skippedAge)
	assert.True(t, curAge.ReceivedAt.Equal(tOld))
	assert.Equal(t, "evt-old", curAge.EventID)
	assert.Equal(t, "hub-2", curAge.HubID)

	// Excess-rows trim with maxBacklogRows=1 cuts between (tMid, evt-mid, hub-1) and (tMid, evt-mid, hub-2).
	receivedBefore := now.Add(-2 * time.Minute)
	curExcess, skippedExcess, err := cs.TrimUsageEventsExcessRows(ctx, curAge, receivedBefore, 1)
	require.NoError(t, err)
	require.NotNil(t, curExcess)
	assert.Equal(t, int64(1), skippedExcess)
	assert.True(t, curExcess.ReceivedAt.Equal(tMid))
	assert.Equal(t, "evt-mid", curExcess.EventID)
	assert.Equal(t, "hub-1", curExcess.HubID)

	// Listing after curExcess must still return (tMid, evt-mid, hub-2).
	rem, err := cs.ListUsageEventsForExport(ctx, curExcess, receivedBefore, 10)
	require.NoError(t, err)
	require.Len(t, rem, 1)
	assert.Equal(t, "hub-2", rem[0].HubID)
	assert.Equal(t, "evt-mid", rem[0].EventID)
}
