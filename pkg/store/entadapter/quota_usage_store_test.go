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
	"math"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/ent/quotausagedaily"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/usageevent"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
)

func TestQuotaUsage_WorkedExample_PricingDisabled(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)
	t.Cleanup(func() { _ = cs.Close() })

	projectID := createTestProject(t, cs, "quota-worked-example")
	agentID := uuid.NewString()
	runID := "run-quota-worked-1"
	userID := "user-sam"
	seedRunForIngestTest(t, cs, projectID, agentID, runID, &userID)

	// Tuesday 2026-12-29 18:00 UTC.
	tue := time.Date(2026, 12, 29, 18, 0, 0, 0, time.UTC)
	// Worked P1 binding example: 100 input, 20 output, 800 cache_read, 80 cache_write
	// at starter weights (1000/5000/50/1250) = 100,000 + 100,000 + 40,000 + 100,000 = 340,000 millis (340 units).
	// Pricing is completely disabled (CostUSDNanos/BudgetChargeNanos/CostCountsUnpriced are all nil).
	ev := makeStoreUsageEvent("hub-1", "evt-worked-1", runID, projectID, agentID, &userID, 1, tue, 100, 20, 800, 80)

	res, err := cs.IngestUsageBatch(ctx, &store.UsageIngestBatchInput{
		AgentID:                  agentID,
		Events:                   []*store.UsageEvent{ev},
		OperationalQuotasEnabled: true,
	})
	require.NoError(t, err)
	assert.Equal(t, 1, res.Accepted)
	assert.Equal(t, 0, res.Duplicates)

	// Verify persisted usage_events row has revision=1 and non-nil empty quota_group_ids=[].
	row, err := client.UsageEvent.Query().Where(usageevent.EventIDEQ("evt-worked-1")).Only(ctx)
	require.NoError(t, err)
	require.NotNil(t, row.QuotaWeightRevision)
	assert.Equal(t, int64(1), *row.QuotaWeightRevision)
	require.NotNil(t, row.QuotaGroupIds)
	assert.Empty(t, row.QuotaGroupIds)
	assert.Nil(t, row.CostUsdNanos)
	assert.Nil(t, row.BudgetChargeNanos)

	// Sum over the UTC week containing Tuesday.
	wStart, wEnd := store.UTCWeekWindow(tue)
	sum, err := cs.SumQuotaUsageWindow(ctx, store.UsageScopeKindUser, userID, "", wStart, wEnd)
	require.NoError(t, err)
	assert.Equal(t, int64(340_000), sum.TotalWeightedMillis)
	assert.False(t, sum.Saturated)
	require.NotNil(t, sum.LastReceiptAt)
	assert.Equal(t, int64(1), sum.EventCount)
	assert.Equal(t, int64(1), sum.InputKnownEvents)
	assert.Equal(t, int64(1), sum.OutputKnownEvents)
	assert.Equal(t, int64(1), sum.CacheReadKnownEvents)
	assert.Equal(t, int64(1), sum.CacheWriteKnownEvents)
	assert.Equal(t, int64(0), sum.ExcludedAnomalies)
	assert.Equal(t, int64(0), sum.UnmeteredCalls)

	require.Len(t, sum.Revisions, 1)
	sub := sum.Revisions[0]
	assert.Equal(t, int64(1), sub.WeightRevision)
	assert.Equal(t, store.DefaultQuotaWeightInputMillis, sub.InputWeightMillis)
	assert.Equal(t, store.DefaultQuotaWeightOutputMillis, sub.OutputWeightMillis)
	assert.Equal(t, store.DefaultQuotaWeightCacheReadMillis, sub.CacheReadWeightMillis)
	assert.Equal(t, store.DefaultQuotaWeightCacheWriteMillis, sub.CacheWriteWeightMillis)
	assert.Equal(t, int64(100), sub.InputTokens)
	assert.Equal(t, int64(20), sub.OutputTokens)
	assert.Equal(t, int64(800), sub.CacheReadTokens)
	assert.Equal(t, int64(80), sub.CacheWriteTokens)
	assert.Equal(t, int64(100_000), sub.InputWeightedMillis)
	assert.Equal(t, int64(100_000), sub.OutputWeightedMillis)
	assert.Equal(t, int64(40_000), sub.CacheReadWeightedMillis)
	assert.Equal(t, int64(100_000), sub.CacheWriteWeightedMillis)
	assert.Equal(t, int64(340_000), sub.SubtotalMillis)
	assert.False(t, sub.Saturated)
}

func TestQuotaUsage_DuplicateAndRetryAfterScheduleEdit(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)
	t.Cleanup(func() { _ = cs.Close() })

	projectID := createTestProject(t, cs, "quota-dup-retry")
	agentID := uuid.NewString()
	runID := "run-quota-dup-1"
	userID := "user-dup"
	seedRunForIngestTest(t, cs, projectID, agentID, runID, &userID)

	ts := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	ev1 := makeStoreUsageEvent("hub-1", "evt-dup-1", runID, projectID, agentID, &userID, 1, ts, 100, 20, 800, 80)
	ev1Dup := makeStoreUsageEvent("hub-1", "evt-dup-1", runID, projectID, agentID, &userID, 1, ts, 100, 20, 800, 80)

	// Intra-batch duplicate is ignored.
	res, err := cs.IngestUsageBatch(ctx, &store.UsageIngestBatchInput{
		AgentID:                  agentID,
		Events:                   []*store.UsageEvent{ev1, ev1Dup},
		OperationalQuotasEnabled: true,
	})
	require.NoError(t, err)
	assert.Equal(t, 1, res.Accepted)
	assert.Equal(t, 1, res.Duplicates)

	// Edit schedule to revision 2 (doubling all weights).
	rev2, err := cs.UpdateQuotaWeightsCAS(ctx, 1, 2000, 10000, 100, 2500, "admin-1")
	require.NoError(t, err)
	assert.Equal(t, int64(2), rev2.Revision)

	// Re-ingest the exact same event after schedule edit: adds 0 and does not reprice.
	ev1Retry := makeStoreUsageEvent("hub-1", "evt-dup-1", runID, projectID, agentID, &userID, 1, ts, 100, 20, 800, 80)
	res2, err := cs.IngestUsageBatch(ctx, &store.UsageIngestBatchInput{
		AgentID:                  agentID,
		Events:                   []*store.UsageEvent{ev1Retry},
		OperationalQuotasEnabled: true,
	})
	require.NoError(t, err)
	assert.Equal(t, 0, res2.Accepted)
	assert.Equal(t, 1, res2.Duplicates)

	wStart, wEnd := store.UTCWeekWindow(ts)
	sum, err := cs.SumQuotaUsageWindow(ctx, store.UsageScopeKindUser, userID, "", wStart, wEnd)
	require.NoError(t, err)
	assert.Equal(t, int64(340_000), sum.TotalWeightedMillis)
	assert.Equal(t, int64(1), sum.EventCount)
	require.Len(t, sum.Revisions, 1)
	assert.Equal(t, int64(1), sum.Revisions[0].WeightRevision)
}

func TestQuotaUsage_MondayRolloverAndDelayedDelivery(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)
	t.Cleanup(func() { _ = cs.Close() })

	projectID := createTestProject(t, cs, "quota-monday-rollover")
	agentID := uuid.NewString()
	runID := "run-quota-rollover-1"
	userID := "user-rollover"
	seedRunForIngestTest(t, cs, projectID, agentID, runID, &userID)

	sunLate := time.Date(2026, 12, 27, 23, 59, 59, 0, time.UTC)
	monStart := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)

	// Ingest Sunday 23:59:59 UTC and Monday 00:00:00 UTC at revision 1.
	evSun := makeStoreUsageEvent("hub-1", "evt-sun-1", runID, projectID, agentID, &userID, 1, sunLate, 100, 0, 0, 0)
	evMon := makeStoreUsageEvent("hub-1", "evt-mon-1", runID, projectID, agentID, &userID, 2, monStart, 200, 0, 0, 0)
	_, err := cs.IngestUsageBatch(ctx, &store.UsageIngestBatchInput{
		AgentID:                  agentID,
		Events:                   []*store.UsageEvent{evSun, evMon},
		OperationalQuotasEnabled: true,
	})
	require.NoError(t, err)

	// Bump schedule to revision 2 (input = 2000 millis) on Tuesday, then deliver a delayed event for prior Sunday.
	_, err = cs.UpdateQuotaWeightsCAS(ctx, 1, 2000, 5000, 50, 1250, "admin-1")
	require.NoError(t, err)

	evSunDelayed := makeStoreUsageEvent("hub-1", "evt-sun-delayed", runID, projectID, agentID, &userID, 3, sunLate, 50, 0, 0, 0)
	_, err = cs.IngestUsageBatch(ctx, &store.UsageIngestBatchInput{
		AgentID:                  agentID,
		Events:                   []*store.UsageEvent{evSunDelayed},
		OperationalQuotasEnabled: true,
	})
	require.NoError(t, err)

	// Prior week [2026-12-21, 2026-12-28) has both Sunday events: rev 1 (100*1000=100k) + rev 2 (50*2000=100k) = 200k.
	prevStart, prevEnd := store.UTCWeekWindow(sunLate)
	prevSum, err := cs.SumQuotaUsageWindow(ctx, store.UsageScopeKindUser, userID, "", prevStart, prevEnd)
	require.NoError(t, err)
	assert.Equal(t, int64(200_000), prevSum.TotalWeightedMillis)
	assert.Equal(t, int64(2), prevSum.EventCount)
	require.Len(t, prevSum.Revisions, 2)
	assert.Equal(t, int64(1), prevSum.Revisions[0].WeightRevision)
	assert.Equal(t, int64(100_000), prevSum.Revisions[0].SubtotalMillis)
	assert.Equal(t, int64(2), prevSum.Revisions[1].WeightRevision)
	assert.Equal(t, int64(100_000), prevSum.Revisions[1].SubtotalMillis)

	// Current week [2026-12-28, 2027-01-04) has only Monday's event: rev 1 (200*1000=200k).
	curStart, curEnd := store.UTCWeekWindow(monStart)
	curSum, err := cs.SumQuotaUsageWindow(ctx, store.UsageScopeKindUser, userID, "", curStart, curEnd)
	require.NoError(t, err)
	assert.Equal(t, int64(200_000), curSum.TotalWeightedMillis)
	assert.Equal(t, int64(1), curSum.EventCount)
	require.Len(t, curSum.Revisions, 1)
	assert.Equal(t, int64(1), curSum.Revisions[0].WeightRevision)
}

func TestQuotaUsage_WeightScheduleCASAndValidation(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)
	t.Cleanup(func() { _ = cs.Close() })

	// Auto-seed starter revision 1 on first read.
	rev1, err := cs.GetCurrentQuotaWeights(ctx)
	require.NoError(t, err)
	assert.Equal(t, int64(1), rev1.Revision)
	assert.Equal(t, store.DefaultQuotaWeightInputMillis, rev1.InputWeightMillis)
	assert.Equal(t, store.DefaultQuotaWeightOutputMillis, rev1.OutputWeightMillis)
	assert.Equal(t, store.DefaultQuotaWeightCacheReadMillis, rev1.CacheReadWeightMillis)
	assert.Equal(t, store.DefaultQuotaWeightCacheWriteMillis, rev1.CacheWriteWeightMillis)

	// Second read returns identical committed revision and effective_from.
	rev1Again, err := cs.GetCurrentQuotaWeights(ctx)
	require.NoError(t, err)
	assert.Equal(t, rev1, rev1Again)

	// Out-of-bounds weights fail with ErrInvalidInput.
	_, err = cs.UpdateQuotaWeightsCAS(ctx, 1, 0, 5000, 50, 1250, "admin")
	require.ErrorIs(t, err, store.ErrInvalidInput)
	_, err = cs.UpdateQuotaWeightsCAS(ctx, 1, 1000, -1, 50, 1250, "admin")
	require.ErrorIs(t, err, store.ErrInvalidInput)
	_, err = cs.UpdateQuotaWeightsCAS(ctx, 1, 1000, 5000, 1_000_001, 1250, "admin")
	require.ErrorIs(t, err, store.ErrInvalidInput)

	// Valid CAS advances to revision 2 at boundary values [1, 1_000_000].
	rev2, err := cs.UpdateQuotaWeightsCAS(ctx, 1, 1, 1_000_000, 50, 1250, "admin@example.com")
	require.NoError(t, err)
	assert.Equal(t, int64(2), rev2.Revision)
	assert.Equal(t, int64(1), rev2.InputWeightMillis)
	assert.Equal(t, int64(1_000_000), rev2.OutputWeightMillis)
	assert.Equal(t, "admin@example.com", rev2.CreatedBy)

	// Read back matches returned struct exactly (Postgres TIMESTAMPTZ microsecond parity).
	got, err := cs.GetCurrentQuotaWeights(ctx)
	require.NoError(t, err)
	assert.Equal(t, rev2, got)

	// Stale expectedRevision returns ErrVersionConflict.
	_, err = cs.UpdateQuotaWeightsCAS(ctx, 1, 1000, 5000, 50, 1250, "admin-stale")
	require.ErrorIs(t, err, store.ErrVersionConflict)
}

func TestQuotaUsage_PartialMeasurementsAnomaliesAndSaturation(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)
	t.Cleanup(func() { _ = cs.Close() })

	projectID := createTestProject(t, cs, "quota-partial-sat")
	agentID := uuid.NewString()
	runID := "run-quota-partial-1"
	userID := "user-partial"
	seedRunForIngestTest(t, cs, projectID, agentID, runID, &userID)

	day := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)

	// Event 1: known zero input, nil output, negative cache_read, positive cache_write.
	evPartial := makeStoreUsageEvent("hub-1", "evt-partial-1", runID, projectID, agentID, &userID, 1, day, 0, 0, 0, 10)
	evPartial.Output = nil
	evPartial.CacheRead = i64p(-5)

	// Event 2: anomalous event -> excluded from weighted millis, increments excluded_anomalies.
	evAnom := makeStoreUsageEvent("hub-1", "evt-anom-1", runID, projectID, agentID, &userID, 2, day, 60_000_000, 10_000_000, 0, 0)
	evAnom.Anomalous = true

	// Event 3: unmetered calls (not_reported, all token buckets nil).
	evUnmetered := makeStoreUsageEvent("hub-1", "evt-unmetered-1", runID, projectID, agentID, &userID, 3, day, 0, 0, 0, 0)
	evUnmetered.Input = nil
	evUnmetered.Output = nil
	evUnmetered.CacheRead = nil
	evUnmetered.CacheWrite = nil
	evUnmetered.Calls = 3
	evUnmetered.TokenStatus = telemetrycontract.TokenStatusNotReported

	_, err := cs.IngestUsageBatch(ctx, &store.UsageIngestBatchInput{
		AgentID:                  agentID,
		Events:                   []*store.UsageEvent{evPartial, evAnom, evUnmetered},
		OperationalQuotasEnabled: true,
	})
	require.NoError(t, err)

	wStart, wEnd := store.UTCWeekWindow(day)
	sum, err := cs.SumQuotaUsageWindow(ctx, store.UsageScopeKindUser, userID, "", wStart, wEnd)
	require.NoError(t, err)
	// Only evPartial's cache_write (10 * 1250 = 12,500) counts.
	assert.Equal(t, int64(12_500), sum.TotalWeightedMillis)
	assert.False(t, sum.Saturated)
	assert.Equal(t, int64(3), sum.EventCount)
	// Known zero input counted; nil output and negative cache_read did not count; cache_write counted.
	assert.Equal(t, int64(1), sum.InputKnownEvents)
	assert.Equal(t, int64(0), sum.OutputKnownEvents)
	assert.Equal(t, int64(0), sum.CacheReadKnownEvents)
	assert.Equal(t, int64(1), sum.CacheWriteKnownEvents)
	assert.Equal(t, int64(1), sum.ExcludedAnomalies)
	assert.Equal(t, int64(3), sum.UnmeteredCalls)

	// Saturation test: ingest a separate user with huge output count that overflows int64 multiplication,
	// plus a second event on the same day to exercise SQL ON CONFLICT saturating addition.
	satUser := "user-saturated"
	satRun := "run-quota-sat-1"
	seedRunForIngestTest(t, cs, projectID, agentID, satRun, &satUser)

	evHuge1 := makeStoreUsageEvent("hub-1", "evt-huge-1", satRun, projectID, agentID, &satUser, 10, day, 0, math.MaxInt64/2, 0, 0)
	evHuge2 := makeStoreUsageEvent("hub-1", "evt-huge-2", satRun, projectID, agentID, &satUser, 11, day, 1000, 1000, 0, 0)
	_, err = cs.IngestUsageBatch(ctx, &store.UsageIngestBatchInput{
		AgentID:                  agentID,
		Events:                   []*store.UsageEvent{evHuge1},
		OperationalQuotasEnabled: true,
	})
	require.NoError(t, err)
	_, err = cs.IngestUsageBatch(ctx, &store.UsageIngestBatchInput{
		AgentID:                  agentID,
		Events:                   []*store.UsageEvent{evHuge2},
		OperationalQuotasEnabled: true,
	})
	require.NoError(t, err)

	satSum, err := cs.SumQuotaUsageWindow(ctx, store.UsageScopeKindUser, satUser, "", wStart, wEnd)
	require.NoError(t, err)
	assert.Equal(t, int64(math.MaxInt64), satSum.TotalWeightedMillis)
	assert.True(t, satSum.Saturated)
	require.Len(t, satSum.Revisions, 1)
	assert.True(t, satSum.Revisions[0].Saturated)
	assert.Equal(t, int64(math.MaxInt64), satSum.Revisions[0].OutputWeightedMillis)
}

func TestQuotaUsage_DefaultOff(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)
	t.Cleanup(func() { _ = cs.Close() })

	projectID := createTestProject(t, cs, "quota-default-off")
	agentID := uuid.NewString()
	runID := "run-quota-off-1"
	userID := "user-off"
	seedRunForIngestTest(t, cs, projectID, agentID, runID, &userID)

	ts := time.Date(2026, 12, 29, 15, 0, 0, 0, time.UTC)
	ev := makeStoreUsageEvent("hub-1", "evt-off-1", runID, projectID, agentID, &userID, 1, ts, 100, 20, 800, 80)

	// OperationalQuotasEnabled defaults to false.
	res, err := cs.IngestUsageBatch(ctx, &store.UsageIngestBatchInput{
		AgentID: agentID,
		Events:  []*store.UsageEvent{ev},
	})
	require.NoError(t, err)
	assert.Equal(t, 1, res.Accepted)

	row, err := client.UsageEvent.Query().Where(usageevent.EventIDEQ("evt-off-1")).Only(ctx)
	require.NoError(t, err)
	assert.Nil(t, row.QuotaWeightRevision)
	assert.Nil(t, row.QuotaGroupIds)

	dailyCount, err := client.QuotaUsageDaily.Query().Count(ctx)
	require.NoError(t, err)
	assert.Equal(t, 0, dailyCount)
}

func TestQuotaUsage_RetentionSweep(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)
	t.Cleanup(func() { _ = cs.Close() })

	projectID := createTestProject(t, cs, "quota-sweep")
	agentID := uuid.NewString()
	runID := "run-quota-sweep-1"
	userID := "user-sweep"
	seedRunForIngestTest(t, cs, projectID, agentID, runID, &userID)

	oldDay := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	midDay := time.Date(2026, 11, 15, 10, 0, 0, 0, time.UTC)
	openDay := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)

	_, err := cs.IngestUsageBatch(ctx, &store.UsageIngestBatchInput{
		AgentID: agentID,
		Events: []*store.UsageEvent{
			makeStoreUsageEvent("hub-1", "evt-sweep-1", runID, projectID, agentID, &userID, 1, oldDay, 10, 0, 0, 0),
			makeStoreUsageEvent("hub-1", "evt-sweep-2", runID, projectID, agentID, &userID, 2, midDay, 20, 0, 0, 0),
			makeStoreUsageEvent("hub-1", "evt-sweep-3", runID, projectID, agentID, &userID, 3, openDay, 30, 0, 0, 0),
		},
		OperationalQuotasEnabled: true,
	})
	require.NoError(t, err)

	cutoff := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)
	// First sweep with limit=1 deletes only the oldest row.
	n1, err := cs.SweepQuotaUsageDaily(ctx, cutoff, 1)
	require.NoError(t, err)
	assert.Equal(t, int64(1), n1)

	// Second sweep deletes the remaining closed row, keeping the open-week row.
	n2, err := cs.SweepQuotaUsageDaily(ctx, cutoff, 10)
	require.NoError(t, err)
	assert.Equal(t, int64(1), n2)

	remaining, err := client.QuotaUsageDaily.Query().
		Where(quotausagedaily.ScopeIDEQ(userID)).
		All(ctx)
	require.NoError(t, err)
	require.Len(t, remaining, 1)
	assert.Equal(t, time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC), remaining[0].DayUtc.UTC())
}

func TestQuotaUsage_ExportExclusion(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)
	t.Cleanup(func() { _ = cs.Close() })

	projectID := createTestProject(t, cs, "quota-export-excl")
	agentID := uuid.NewString()
	runID := "run-quota-export-1"
	userID := "user-export"
	seedRunForIngestTest(t, cs, projectID, agentID, runID, &userID)

	ts := time.Date(2026, 12, 29, 14, 0, 0, 0, time.UTC)
	ev := makeStoreUsageEvent("hub-1", "evt-export-1", runID, projectID, agentID, &userID, 1, ts, 100, 20, 800, 80)

	_, err := cs.IngestUsageBatch(ctx, &store.UsageIngestBatchInput{
		AgentID:                  agentID,
		Events:                   []*store.UsageEvent{ev},
		OperationalQuotasEnabled: true,
	})
	require.NoError(t, err)

	// Verify DB row has quota fields populated.
	dbRow, err := client.UsageEvent.Query().Where(usageevent.EventIDEQ("evt-export-1")).Only(ctx)
	require.NoError(t, err)
	require.NotNil(t, dbRow.QuotaWeightRevision)
	require.NotNil(t, dbRow.QuotaGroupIds)

	// Track 2 export must NOT project quota_weight_revision or quota_group_ids.
	exported, err := cs.ListUsageEventsForExport(ctx, nil, ts.Add(time.Hour), 10)
	require.NoError(t, err)
	require.Len(t, exported, 1)
	assert.Equal(t, "evt-export-1", exported[0].EventID)
	assert.Nil(t, exported[0].QuotaWeightRevision)
	assert.Nil(t, exported[0].QuotaGroupIDs)
}
