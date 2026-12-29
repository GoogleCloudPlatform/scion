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
	"errors"
	"fmt"
	"math"
	"sync"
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

	// Second sweep deletes the remaining closed rows (4 scopes * 2 closed days - 1 = 7),
	// keeping the open-week rows.
	n2, err := cs.SweepQuotaUsageDaily(ctx, cutoff, 10)
	require.NoError(t, err)
	assert.Equal(t, int64(7), n2)

	remaining, err := client.QuotaUsageDaily.Query().
		Where(
			quotausagedaily.ScopeKindEQ(store.UsageScopeKindUser),
			quotausagedaily.ScopeIDEQ(userID),
		).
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

func TestQuotaUsage_MultiScopeFanOutAndDeduplication(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)
	t.Cleanup(func() { _ = cs.Close() })

	projectID := createTestProject(t, cs, "quota-atlas")
	agentID := uuid.NewString()
	runID := "run-quota-multiscope-1"
	userID := "user-sam-multiscope"
	seedRunForIngestTest(t, cs, projectID, agentID, runID, &userID)

	tue := time.Date(2026, 12, 29, 18, 0, 0, 0, time.UTC)
	ev := makeStoreUsageEvent("hub-1", "evt-multi-1", runID, projectID, agentID, &userID, 1, tue, 100, 20, 800, 80)
	// Duplicate group (Research both direct and nested) + Design + empty string.
	ev.QuotaGroupIDs = []string{"grp-research", "grp-research", "grp-design", ""}

	res, err := cs.IngestUsageBatch(ctx, &store.UsageIngestBatchInput{
		AgentID:                  agentID,
		Events:                   []*store.UsageEvent{ev},
		OperationalQuotasEnabled: true,
	})
	require.NoError(t, err)
	assert.Equal(t, 1, res.Accepted)
	assert.Equal(t, 0, res.Duplicates)

	// usage_events.quota_group_ids must be deduplicated and sorted.
	row, err := client.UsageEvent.Query().Where(usageevent.EventIDEQ("evt-multi-1")).Only(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{"grp-design", "grp-research"}, row.QuotaGroupIds)

	wStart, wEnd := store.UTCWeekWindow(tue)
	expectedScopes := []struct {
		name           string
		scopeKind      string
		scopeID        string
		projectScopeID string
	}{
		{"agent", store.UsageScopeKindAgent, agentID, ""},
		{"project", store.UsageScopeKindProject, projectID, ""},
		{"user", store.UsageScopeKindUser, userID, ""},
		{"user_project", store.UsageScopeKindUserProject, userID, projectID},
		{"group_research_global", store.UsageScopeKindGroup, "grp-research", ""},
		{"group_research_project", store.UsageScopeKindGroup, "grp-research", projectID},
		{"group_design_global", store.UsageScopeKindGroup, "grp-design", ""},
		{"group_design_project", store.UsageScopeKindGroup, "grp-design", projectID},
	}

	for _, sc := range expectedScopes {
		sum, err := cs.SumQuotaUsageWindow(ctx, sc.scopeKind, sc.scopeID, sc.projectScopeID, wStart, wEnd)
		require.NoError(t, err, sc.name)
		assert.Equal(t, int64(340_000), sum.TotalWeightedMillis, sc.name)
		assert.Equal(t, int64(1), sum.EventCount, sc.name)
	}

	// Duplicate retry must add 0 across all 8 scopes.
	evRetry := makeStoreUsageEvent("hub-1", "evt-multi-1", runID, projectID, agentID, &userID, 1, tue, 100, 20, 800, 80)
	evRetry.QuotaGroupIDs = []string{"grp-research", "grp-design"}
	res2, err := cs.IngestUsageBatch(ctx, &store.UsageIngestBatchInput{
		AgentID:                  agentID,
		Events:                   []*store.UsageEvent{evRetry},
		OperationalQuotasEnabled: true,
	})
	require.NoError(t, err)
	assert.Equal(t, 0, res2.Accepted)
	assert.Equal(t, 1, res2.Duplicates)

	for _, sc := range expectedScopes {
		sum, err := cs.SumQuotaUsageWindow(ctx, sc.scopeKind, sc.scopeID, sc.projectScopeID, wStart, wEnd)
		require.NoError(t, err, sc.name)
		assert.Equal(t, int64(340_000), sum.TotalWeightedMillis, sc.name)
		assert.Equal(t, int64(1), sum.EventCount, sc.name)
	}
}

func TestQuotaUsage_NullBillingUserChargesAgentAndProject(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)
	t.Cleanup(func() { _ = cs.Close() })

	projectID := createTestProject(t, cs, "quota-null-user")
	agentID := uuid.NewString()
	runID := "run-quota-null-user-1"
	seedRunForIngestTest(t, cs, projectID, agentID, runID, nil)

	ts := time.Date(2026, 12, 29, 11, 0, 0, 0, time.UTC)
	ev := makeStoreUsageEvent("hub-1", "evt-null-1", runID, projectID, agentID, nil, 1, ts, 100, 20, 800, 80)
	ev.QuotaGroupIDs = []string{"grp-should-not-charge"}

	res, err := cs.IngestUsageBatch(ctx, &store.UsageIngestBatchInput{
		AgentID:                  agentID,
		Events:                   []*store.UsageEvent{ev},
		OperationalQuotasEnabled: true,
	})
	require.NoError(t, err)
	assert.Equal(t, 1, res.Accepted)

	row, err := client.UsageEvent.Query().Where(usageevent.EventIDEQ("evt-null-1")).Only(ctx)
	require.NoError(t, err)
	require.NotNil(t, row.QuotaGroupIds)
	assert.Empty(t, row.QuotaGroupIds)

	wStart, wEnd := store.UTCWeekWindow(ts)
	agentSum, err := cs.SumQuotaUsageWindow(ctx, store.UsageScopeKindAgent, agentID, "", wStart, wEnd)
	require.NoError(t, err)
	assert.Equal(t, int64(340_000), agentSum.TotalWeightedMillis)
	assert.Equal(t, int64(1), agentSum.EventCount)

	projSum, err := cs.SumQuotaUsageWindow(ctx, store.UsageScopeKindProject, projectID, "", wStart, wEnd)
	require.NoError(t, err)
	assert.Equal(t, int64(340_000), projSum.TotalWeightedMillis)
	assert.Equal(t, int64(1), projSum.EventCount)

	grpSum, err := cs.SumQuotaUsageWindow(ctx, store.UsageScopeKindGroup, "grp-should-not-charge", "", wStart, wEnd)
	require.NoError(t, err)
	assert.Equal(t, int64(0), grpSum.TotalWeightedMillis)
	assert.Equal(t, int64(0), grpSum.EventCount)
}

func TestQuotaOrigin_CreateInheritAndLifecycle(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)
	t.Cleanup(func() { _ = cs.Close() })
	cs.SetRunAttributionConfig(&store.RunAttributionConfig{HubID: "hub-origin-test"})

	projectID := createTestProject(t, cs, "quota-origin-proj")
	userSamID := uuid.NewString()
	userOtherID := uuid.NewString()
	require.NoError(t, cs.CreateUser(ctx, &store.User{
		ID:          userSamID,
		Email:       "sam-origin@example.com",
		DisplayName: "Sam",
		Role:        store.UserRoleMember,
		Status:      "active",
	}))
	require.NoError(t, cs.CreateUser(ctx, &store.User{
		ID:          userOtherID,
		Email:       "other-origin@example.com",
		DisplayName: "Other",
		Role:        store.UserRoleMember,
		Status:      "active",
	}))

	// Create root parent agent owned by Sam and start run-parent-1.
	parentID := uuid.NewString()
	parent := &store.Agent{
		ID:        parentID,
		Slug:      "parent-agent",
		Name:      "parent-agent",
		ProjectID: projectID,
		OwnerID:   userSamID,
		CreatedBy: userSamID,
	}
	require.NoError(t, cs.CreateAgent(ctx, parent))

	// Root agent has no quota_agent_origins row.
	_, err := cs.GetAgentQuotaOrigin(ctx, parentID)
	require.ErrorIs(t, err, store.ErrNotFound)

	_, err = cs.SetAgentRunID(ctx, parentID, "run-parent-1", nil)
	require.NoError(t, err)
	parentAttr, err := cs.GetRunAttribution(ctx, "run-parent-1")
	require.NoError(t, err)
	require.NotNil(t, parentAttr.BillingUserID)
	assert.Equal(t, userSamID, *parentAttr.BillingUserID)

	// Reject mismatched/stale PresentedRunID.
	err = cs.CreateAgentWithQuotaOrigin(ctx, &store.Agent{
		ID:        uuid.NewString(),
		Slug:      "child-stale",
		Name:      "child-stale",
		ProjectID: projectID,
		OwnerID:   userOtherID,
		CreatedBy: parentID,
	}, &store.AgentQuotaOriginRequest{
		ParentAgentID:  parentID,
		PresentedRunID: "run-parent-wrong",
	})
	require.ErrorIs(t, err, store.ErrStaleParentRun)

	// Reject credential lacking both run claim and credential binding.
	err = cs.CreateAgentWithQuotaOrigin(ctx, &store.Agent{
		ID:        uuid.NewString(),
		Slug:      "child-nocred",
		Name:      "child-nocred",
		ProjectID: projectID,
		CreatedBy: parentID,
	}, &store.AgentQuotaOriginRequest{
		ParentAgentID: parentID,
	})
	require.ErrorIs(t, err, store.ErrStaleParentRun)

	// Reject credential lacking run claim when credential row is unbound (run_id == "").
	unboundCred := &store.AgentCredential{
		ID:           uuid.NewString(),
		AgentID:      parentID,
		ProjectID:    projectID,
		TokenJTIHash: "hash-unbound-1",
		RunID:        "",
		IssuedAt:     time.Now().UTC().Add(-time.Minute),
		ExpiresAt:    time.Now().UTC().Add(time.Hour),
	}
	require.NoError(t, cs.CreateAgentCredential(ctx, unboundCred))
	err = cs.CreateAgentWithQuotaOrigin(ctx, &store.Agent{
		ID:        uuid.NewString(),
		Slug:      "child-unbound-cred",
		Name:      "child-unbound-cred",
		ProjectID: projectID,
		CreatedBy: parentID,
	}, &store.AgentQuotaOriginRequest{
		ParentAgentID:         parentID,
		PresentedCredentialID: unboundCred.TokenJTIHash,
	})
	require.ErrorIs(t, err, store.ErrStaleParentRun)

	// Succeed when PresentedRunID == "" and PresentedCredentialID is bound to parent's active run.
	boundCred := &store.AgentCredential{
		ID:           uuid.NewString(),
		AgentID:      parentID,
		ProjectID:    projectID,
		TokenJTIHash: "hash-bound-1",
		RunID:        "run-parent-1",
		IssuedAt:     time.Now().UTC().Add(-time.Minute),
		ExpiresAt:    time.Now().UTC().Add(time.Hour),
	}
	require.NoError(t, cs.CreateAgentCredential(ctx, boundCred))
	credChildID := uuid.NewString()
	require.NoError(t, cs.CreateAgentWithQuotaOrigin(ctx, &store.Agent{
		ID:        credChildID,
		Slug:      "child-bound-cred",
		Name:      "child-bound-cred",
		ProjectID: projectID,
		CreatedBy: parentID,
	}, &store.AgentQuotaOriginRequest{
		ParentAgentID:         parentID,
		PresentedCredentialID: boundCred.TokenJTIHash,
	}))
	credOrigin, err := cs.GetAgentQuotaOrigin(ctx, credChildID)
	require.NoError(t, err)
	assert.Equal(t, parentID, credOrigin.ParentAgentID)
	assert.Equal(t, "run-parent-1", credOrigin.ParentRunID)
	require.NotNil(t, credOrigin.InheritedUserID)
	assert.Equal(t, userSamID, *credOrigin.InheritedUserID)

	// Create primary child with matching PresentedRunID.
	childID := uuid.NewString()
	child := &store.Agent{
		ID:        childID,
		Slug:      "child-agent",
		Name:      "child-agent",
		ProjectID: projectID,
		OwnerID:   userOtherID, // Different owner must NOT override inherited billing user.
		CreatedBy: parentID,
	}
	require.NoError(t, cs.CreateAgentWithQuotaOrigin(ctx, child, &store.AgentQuotaOriginRequest{
		ParentAgentID:  parentID,
		PresentedRunID: "run-parent-1",
	}))

	origin, err := cs.GetAgentQuotaOrigin(ctx, childID)
	require.NoError(t, err)
	assert.Equal(t, childID, origin.ChildAgentID)
	assert.Equal(t, parentID, origin.ParentAgentID)
	assert.Equal(t, "run-parent-1", origin.ParentRunID)
	require.NotNil(t, origin.InheritedUserID)
	assert.Equal(t, userSamID, *origin.InheritedUserID)

	// Restart parent, then hard-delete parent: child's origin must remain intact.
	_, err = cs.SetAgentRunID(ctx, parentID, "run-parent-2", nil)
	require.NoError(t, err)
	require.NoError(t, cs.DeleteAgent(ctx, parentID))

	originAfterParentDelete, err := cs.GetAgentQuotaOrigin(ctx, childID)
	require.NoError(t, err)
	require.NotNil(t, originAfterParentDelete.InheritedUserID)
	assert.Equal(t, userSamID, *originAfterParentDelete.InheritedUserID)

	// Update child's owner again and start runs via SetAgentRunID and EnsureRunAttributionForAgent:
	// both must still inherit Sam's billing_user_id.
	child.OwnerID = userOtherID
	require.NoError(t, cs.UpdateAgent(ctx, child))
	_, err = cs.SetAgentRunID(ctx, childID, "run-child-1", nil)
	require.NoError(t, err)
	childAttr1, err := cs.GetRunAttribution(ctx, "run-child-1")
	require.NoError(t, err)
	require.NotNil(t, childAttr1.BillingUserID)
	assert.Equal(t, userSamID, *childAttr1.BillingUserID)

	// Simulate a run started without eager attribution, then lazily materialized
	// via EnsureRunAttributionForAgent: must still inherit Sam's billing_user_id.
	cs.SetRunAttributionConfig(nil)
	_, err = cs.SetAgentRunID(ctx, childID, "run-child-2", nil)
	require.NoError(t, err)
	cs.SetRunAttributionConfig(&store.RunAttributionConfig{HubID: "hub-origin-test"})

	childAttr2, err := cs.EnsureRunAttributionForAgent(ctx, childID, "run-child-2", "hub-origin-test")
	require.NoError(t, err)
	require.NotNil(t, childAttr2.BillingUserID)
	assert.Equal(t, userSamID, *childAttr2.BillingUserID)

	// Principal-less parent binds explicit NULL inherited_user_id (distinct from absent origin row).
	anonParentID := uuid.NewString()
	require.NoError(t, cs.CreateAgent(ctx, &store.Agent{
		ID:        anonParentID,
		Slug:      "anon-parent",
		Name:      "anon-parent",
		ProjectID: projectID,
	}))
	_, err = cs.SetAgentRunID(ctx, anonParentID, "run-anon-parent-1", nil)
	require.NoError(t, err)
	anonParentAttr, err := cs.GetRunAttribution(ctx, "run-anon-parent-1")
	require.NoError(t, err)
	assert.Nil(t, anonParentAttr.BillingUserID)

	anonChildID := uuid.NewString()
	require.NoError(t, cs.CreateAgentWithQuotaOrigin(ctx, &store.Agent{
		ID:        anonChildID,
		Slug:      "anon-child",
		Name:      "anon-child",
		ProjectID: projectID,
		OwnerID:   userOtherID, // Must NOT override explicit NULL inherited_user_id!
		CreatedBy: anonParentID,
	}, &store.AgentQuotaOriginRequest{
		ParentAgentID:  anonParentID,
		PresentedRunID: "run-anon-parent-1",
	}))

	anonOrigin, err := cs.GetAgentQuotaOrigin(ctx, anonChildID)
	require.NoError(t, err)
	assert.Nil(t, anonOrigin.InheritedUserID)

	_, err = cs.SetAgentRunID(ctx, anonChildID, "run-anon-child-1", nil)
	require.NoError(t, err)
	anonChildAttr, err := cs.GetRunAttribution(ctx, "run-anon-child-1")
	require.NoError(t, err)
	assert.Nil(t, anonChildAttr.BillingUserID)

	// Hard-deleting the child cleans up its quota_agent_origins row.
	require.NoError(t, cs.DeleteAgent(ctx, childID))
	_, err = cs.GetAgentQuotaOrigin(ctx, childID)
	require.ErrorIs(t, err, store.ErrNotFound)
}

func TestQuotaPoolObservation_LifecycleAndGap(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)
	t.Cleanup(func() { _ = cs.Close() })

	projectID := createTestProject(t, cs, "quota-obs-proj")
	groupID := "grp-obs-research"
	windowKind := string(store.UsageBudgetWindowWeek)

	// Never observed -> ErrNotFound.
	_, err := cs.GetQuotaPoolObservation(ctx, groupID, projectID, windowKind)
	require.ErrorIs(t, err, store.ErrNotFound)

	// First binding creates active episode with had_gap=false.
	t1 := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	obs1, err := cs.RecordQuotaPoolObservationStart(ctx, groupID, projectID, windowKind, t1)
	require.NoError(t, err)
	assert.Equal(t, t1, obs1.StartedAt)
	assert.Nil(t, obs1.EndedAt)
	assert.False(t, obs1.HadGap)
	assert.Equal(t, t1, obs1.UpdatedAt)

	// Cap edit preserves started_at and had_gap=false.
	t2 := t1.Add(2 * time.Hour)
	obs2, err := cs.RecordQuotaPoolObservationStart(ctx, groupID, projectID, windowKind, t2)
	require.NoError(t, err)
	assert.Equal(t, t1, obs2.StartedAt)
	assert.Nil(t, obs2.EndedAt)
	assert.False(t, obs2.HadGap)
	assert.Equal(t, t2, obs2.UpdatedAt)

	// Record weighted usage for this pool, then end the episode: quota_usage_daily must be untouched.
	agentID := uuid.NewString()
	runID := "run-obs-1"
	userID := "user-obs-1"
	seedRunForIngestTest(t, cs, projectID, agentID, runID, &userID)
	ev := makeStoreUsageEvent("hub-1", "evt-obs-1", runID, projectID, agentID, &userID, 1, t2, 100, 20, 800, 80)
	ev.QuotaGroupIDs = []string{groupID}
	_, err = cs.IngestUsageBatch(ctx, &store.UsageIngestBatchInput{
		AgentID:                  agentID,
		Events:                   []*store.UsageEvent{ev},
		OperationalQuotasEnabled: true,
	})
	require.NoError(t, err)

	t3 := t2.Add(3 * time.Hour)
	require.NoError(t, cs.EndQuotaPoolObservation(ctx, groupID, projectID, windowKind, t3))
	obs3, err := cs.GetQuotaPoolObservation(ctx, groupID, projectID, windowKind)
	require.NoError(t, err)
	assert.Equal(t, t1, obs3.StartedAt)
	require.NotNil(t, obs3.EndedAt)
	assert.Equal(t, t3, *obs3.EndedAt)
	assert.False(t, obs3.HadGap)

	wStart, wEnd := store.UTCWeekWindow(t2)
	grpSum, err := cs.SumQuotaUsageWindow(ctx, store.UsageScopeKindGroup, groupID, projectID, wStart, wEnd)
	require.NoError(t, err)
	assert.Equal(t, int64(340_000), grpSum.TotalWeightedMillis)

	// Reactivating after a gap starts a fresh episode with had_gap=true.
	t4 := t3.Add(24 * time.Hour)
	obs4, err := cs.RecordQuotaPoolObservationStart(ctx, groupID, projectID, windowKind, t4)
	require.NoError(t, err)
	assert.Equal(t, t4, obs4.StartedAt)
	assert.Nil(t, obs4.EndedAt)
	assert.True(t, obs4.HadGap)

	// Further cap edit preserves new started_at and had_gap=true.
	t5 := t4.Add(time.Hour)
	obs5, err := cs.RecordQuotaPoolObservationStart(ctx, groupID, projectID, windowKind, t5)
	require.NoError(t, err)
	assert.Equal(t, t4, obs5.StartedAt)
	assert.Nil(t, obs5.EndedAt)
	assert.True(t, obs5.HadGap)
	assert.Equal(t, t5, obs5.UpdatedAt)
}

func TestQuotaUsage_ConcurrentMultiScopeUpserts(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)
	t.Cleanup(func() { _ = cs.Close() })

	projectID := createTestProject(t, cs, "quota-concurrent")
	agentID := uuid.NewString()
	runID := "run-quota-conc-1"
	userID := "user-conc"
	seedRunForIngestTest(t, cs, projectID, agentID, runID, &userID)

	// Pre-seed weight revision 1 before parallel batches so workers contend
	// directly on quota_usage_daily multi-scope row locks.
	_, err := cs.GetCurrentQuotaWeights(ctx)
	require.NoError(t, err)

	ts := time.Date(2026, 12, 29, 16, 0, 0, 0, time.UTC)
	const workers = 4
	const batchesPerWorker = 5

	var wg sync.WaitGroup
	errCh := make(chan error, workers*batchesPerWorker)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for b := 0; b < batchesPerWorker; b++ {
				seq := int64(worker*batchesPerWorker + b + 1)
				ev := makeStoreUsageEvent(
					"hub-1",
					fmt.Sprintf("evt-conc-%d-%d", worker, b),
					runID,
					projectID,
					agentID,
					&userID,
					seq,
					ts,
					100, 20, 800, 80,
				)
				// Deliberately vary group order across workers to test canonical key sorting.
				if worker%2 == 0 {
					ev.QuotaGroupIDs = []string{"grp-a", "grp-b"}
				} else {
					ev.QuotaGroupIDs = []string{"grp-b", "grp-a"}
				}
				_, ierr := cs.IngestUsageBatch(ctx, &store.UsageIngestBatchInput{
					AgentID:                  agentID,
					Events:                   []*store.UsageEvent{ev},
					OperationalQuotasEnabled: true,
				})
				if ierr != nil {
					errCh <- ierr
				}
			}
		}(w)
	}
	wg.Wait()
	close(errCh)
	for ierr := range errCh {
		require.NoError(t, ierr)
	}

	const totalEvents = int64(workers * batchesPerWorker)
	const expectedMillis = totalEvents * 340_000
	wStart, wEnd := store.UTCWeekWindow(ts)

	for _, sc := range []struct {
		kind, id, proj string
	}{
		{store.UsageScopeKindAgent, agentID, ""},
		{store.UsageScopeKindProject, projectID, ""},
		{store.UsageScopeKindUser, userID, ""},
		{store.UsageScopeKindUserProject, userID, projectID},
		{store.UsageScopeKindGroup, "grp-a", ""},
		{store.UsageScopeKindGroup, "grp-a", projectID},
		{store.UsageScopeKindGroup, "grp-b", ""},
		{store.UsageScopeKindGroup, "grp-b", projectID},
	} {
		sum, err := cs.SumQuotaUsageWindow(ctx, sc.kind, sc.id, sc.proj, wStart, wEnd)
		require.NoError(t, err)
		assert.Equal(t, expectedMillis, sum.TotalWeightedMillis, "scope %s/%s/%s", sc.kind, sc.id, sc.proj)
		assert.Equal(t, totalEvents, sum.EventCount, "scope %s/%s/%s", sc.kind, sc.id, sc.proj)
	}
}

func TestQuotaPoolObservations_AtomicWithEntitlementBindingCRUD(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)
	t.Cleanup(func() { _ = cs.Close() })

	def, err := cs.CreateLimitDefinition(ctx, &store.LimitDefinition{
		Name:         store.LimitLLMUnitsPerGroupWeek,
		ResourceType: store.LimitResourceTypeLLMUnits,
		Unit:         store.LimitUnitQuotaMillis,
		System:       true,
	})
	require.NoError(t, err)

	groupID := uuid.NewString()
	projectID := createTestProject(t, cs, "quota-obs-atomic")
	agentID := uuid.NewString()
	runID := "run-obs-atomic-1"
	userID := uuid.NewString()
	seedRunForIngestTest(t, cs, projectID, agentID, runID, &userID)

	// 1. Atomic rollback on Create: if the observation write fails inside the tx,
	// neither the entitlement binding nor any observation row may persist.
	injectedErr := errors.New("injected observation write failure")
	cs.beforeObservationWrite = func(_ context.Context) error { return injectedErr }
	_, err = cs.CreateEntitlementBinding(ctx, &store.EntitlementBinding{
		LimitDefinitionID: def.ID,
		SubjectType:       store.EntitlementSubjectGroup,
		SubjectID:         groupID,
		ScopeType:         store.QuotaScopeSystem,
		Value:             100_000,
	})
	require.ErrorIs(t, err, injectedErr)
	cs.beforeObservationWrite = nil

	bindingsAfterFail, err := cs.ListEntitlementBindings(ctx, def.ID)
	require.NoError(t, err)
	assert.Empty(t, bindingsAfterFail, "failed observation write must roll back binding creation")
	_, err = cs.GetQuotaPoolObservation(ctx, groupID, "", string(store.UsageBudgetWindowWeek))
	assert.ErrorIs(t, err, store.ErrNotFound)

	// 2. Successful Create starts observation atomically (had_gap=false).
	created, err := cs.CreateEntitlementBinding(ctx, &store.EntitlementBinding{
		LimitDefinitionID: def.ID,
		SubjectType:       store.EntitlementSubjectGroup,
		SubjectID:         groupID,
		ScopeType:         store.QuotaScopeSystem,
		Value:             100_000,
	})
	require.NoError(t, err)

	obs1, err := cs.GetQuotaPoolObservation(ctx, groupID, "", string(store.UsageBudgetWindowWeek))
	require.NoError(t, err)
	assert.False(t, obs1.StartedAt.IsZero())
	assert.Nil(t, obs1.EndedAt)
	assert.False(t, obs1.HadGap)

	// Charge quota_usage_daily so we can verify delete never erases usage history.
	ts := time.Date(2026, 12, 29, 18, 0, 0, 0, time.UTC)
	ev := makeStoreUsageEvent("hub-1", "evt-obs-atomic-1", runID, projectID, agentID, &userID, 1, ts, 30, 0, 0, 0)
	ev.QuotaGroupIDs = []string{groupID}
	_, err = cs.IngestUsageBatch(ctx, &store.UsageIngestBatchInput{
		AgentID:                  agentID,
		Events:                   []*store.UsageEvent{ev},
		OperationalQuotasEnabled: true,
	})
	require.NoError(t, err)

	// 3. Cap edit preserves started_at (both unconditional Update and IfMatch).
	created.Value = 150_000
	updated, err := cs.UpdateEntitlementBinding(ctx, created)
	require.NoError(t, err)
	obs2, err := cs.GetQuotaPoolObservation(ctx, groupID, "", string(store.UsageBudgetWindowWeek))
	require.NoError(t, err)
	assert.Equal(t, obs1.StartedAt, obs2.StartedAt)
	assert.Nil(t, obs2.EndedAt)
	assert.False(t, obs2.HadGap)

	// 4. Atomic rollback on Update: if observation step fails, old value remains.
	cs.beforeObservationWrite = func(_ context.Context) error { return injectedErr }
	updated.Value = 0
	_, err = cs.UpdateEntitlementBindingIfMatch(ctx, updated, updated.UpdatedAt)
	require.ErrorIs(t, err, injectedErr)
	cs.beforeObservationWrite = nil

	reloaded, err := cs.GetEntitlementBinding(ctx, updated.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(150_000), reloaded.Value, "failed observation write must roll back binding update")

	// 5. Updating Value -> 0 ends observation in the same transaction.
	reloaded.Value = 0
	zeroed, err := cs.UpdateEntitlementBindingIfMatch(ctx, reloaded, reloaded.UpdatedAt)
	require.NoError(t, err)
	obs3, err := cs.GetQuotaPoolObservation(ctx, groupID, "", string(store.UsageBudgetWindowWeek))
	require.NoError(t, err)
	require.NotNil(t, obs3.EndedAt)

	// 6. Re-enabling Value > 0 starts a fresh episode with had_gap=true.
	zeroed.Value = 200_000
	reenabled, err := cs.UpdateEntitlementBinding(ctx, zeroed)
	require.NoError(t, err)
	obs4, err := cs.GetQuotaPoolObservation(ctx, groupID, "", string(store.UsageBudgetWindowWeek))
	require.NoError(t, err)
	assert.Nil(t, obs4.EndedAt)
	assert.True(t, obs4.HadGap)

	// 7. Atomic rollback on Delete: if observation step fails, binding survives.
	cs.beforeObservationWrite = func(_ context.Context) error { return injectedErr }
	err = cs.DeleteEntitlementBinding(ctx, reenabled.ID)
	require.ErrorIs(t, err, injectedErr)
	cs.beforeObservationWrite = nil

	stillThere, err := cs.GetEntitlementBinding(ctx, reenabled.ID)
	require.NoError(t, err)
	assert.Equal(t, reenabled.ID, stillThere.ID, "failed observation write must roll back binding delete")

	// 8. Successful Delete ends observation in the same tx without erasing quota_usage_daily.
	require.NoError(t, cs.DeleteEntitlementBinding(ctx, reenabled.ID))
	obs5, err := cs.GetQuotaPoolObservation(ctx, groupID, "", string(store.UsageBudgetWindowWeek))
	require.NoError(t, err)
	require.NotNil(t, obs5.EndedAt)

	wStart, wEnd := store.UTCWeekWindow(ts)
	qSum, err := cs.SumQuotaUsageWindow(ctx, store.UsageScopeKindGroup, groupID, "", wStart, wEnd)
	require.NoError(t, err)
	assert.Equal(t, int64(30_000), qSum.TotalWeightedMillis, "ending observation on delete must never erase quota_usage_daily")
}

// TestQuotaPoolObservations_GroupAndProjectDeletionCleanup verifies P3 O1:
//   - Project deletion atomically ends open quota_pool_observations for that
//     project_scope_id, while leaving global team pools (project_scope_id == "")
//     and unrelated projects' observations open, and retaining quota_usage_daily.
//   - Reactivation after delete/recreate records had_gap = true.
//   - Group deletion atomically ends all open quota_pool_observations for that
//     group_id, while leaving unrelated groups open and retaining quota_usage_daily.
func TestQuotaPoolObservations_GroupAndProjectDeletionCleanup(t *testing.T) {
	ctx := context.Background()
	cs := NewCompositeStore(enttest.NewClient(t))
	t.Cleanup(func() { _ = cs.Close() })

	ownerID := uuid.New().String()
	require.NoError(t, cs.CreateUser(ctx, &store.User{
		ID:          ownerID,
		Email:       "obs-cleanup@example.com",
		DisplayName: "Obs Cleanup",
		Role:        store.UserRoleAdmin,
		Status:      store.UserStatusActive,
	}))

	p1 := &store.Project{ID: uuid.New().String(), Name: "Proj1", Slug: "obs-p1-" + uuid.New().String()[:8], OwnerID: ownerID, CreatedBy: ownerID}
	p2 := &store.Project{ID: uuid.New().String(), Name: "Proj2", Slug: "obs-p2-" + uuid.New().String()[:8], OwnerID: ownerID, CreatedBy: ownerID}
	require.NoError(t, cs.CreateProject(ctx, p1))
	require.NoError(t, cs.CreateProject(ctx, p2))

	g1 := &store.Group{ID: uuid.New().String(), Name: "Group1", Slug: "obs-g1-" + uuid.New().String()[:8], GroupType: store.GroupTypeExplicit, OwnerID: ownerID}
	g2 := &store.Group{ID: uuid.New().String(), Name: "Group2", Slug: "obs-g2-" + uuid.New().String()[:8], GroupType: store.GroupTypeExplicit, OwnerID: ownerID}
	require.NoError(t, cs.CreateGroup(ctx, g1))
	require.NoError(t, cs.CreateGroup(ctx, g2))

	t0 := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	wk := string(store.UsageBudgetWindowWeek)

	// Open observations across global and project-scoped pools for both groups.
	_, err := cs.RecordQuotaPoolObservationStart(ctx, g1.ID, "", wk, t0)
	require.NoError(t, err)
	_, err = cs.RecordQuotaPoolObservationStart(ctx, g1.ID, p1.ID, wk, t0)
	require.NoError(t, err)
	_, err = cs.RecordQuotaPoolObservationStart(ctx, g1.ID, p2.ID, wk, t0)
	require.NoError(t, err)
	_, err = cs.RecordQuotaPoolObservationStart(ctx, g2.ID, p1.ID, wk, t0)
	require.NoError(t, err)
	_, err = cs.RecordQuotaPoolObservationStart(ctx, g2.ID, "", wk, t0)
	require.NoError(t, err)

	// Ingest weighted usage into quota_usage_daily for g1 in p1 and global.
	ts := time.Date(2026, 12, 29, 18, 0, 0, 0, time.UTC)
	agentID := uuid.New().String()
	seedRunForIngestTest(t, cs, p1.ID, agentID, "run-del-1", &ownerID)
	ev := makeStoreUsageEvent("hub-1", "evt-del-cleanup-1", "run-del-1", p1.ID, agentID, &ownerID, 1, ts, 40, 0, 0, 0)
	ev.QuotaGroupIDs = []string{g1.ID}
	_, err = cs.IngestUsageBatch(ctx, &store.UsageIngestBatchInput{
		AgentID:                  agentID,
		Events:                   []*store.UsageEvent{ev},
		OperationalQuotasEnabled: true,
	})
	require.NoError(t, err)

	// 1. Delete p1: ends (g1, p1) and (g2, p1); leaves global pools and p2 open; retains quota_usage_daily.
	require.NoError(t, cs.DeleteProject(ctx, p1.ID))

	obsG1P1, err := cs.GetQuotaPoolObservation(ctx, g1.ID, p1.ID, wk)
	require.NoError(t, err)
	require.NotNil(t, obsG1P1.EndedAt, "project deletion must end (g1, p1) observation")

	obsG2P1, err := cs.GetQuotaPoolObservation(ctx, g2.ID, p1.ID, wk)
	require.NoError(t, err)
	require.NotNil(t, obsG2P1.EndedAt, "project deletion must end (g2, p1) observation")

	obsG1Global, err := cs.GetQuotaPoolObservation(ctx, g1.ID, "", wk)
	require.NoError(t, err)
	assert.Nil(t, obsG1Global.EndedAt, "project deletion must leave global team pool open")
	assert.False(t, obsG1Global.HadGap)

	obsG1P2, err := cs.GetQuotaPoolObservation(ctx, g1.ID, p2.ID, wk)
	require.NoError(t, err)
	assert.Nil(t, obsG1P2.EndedAt, "project deletion must leave unrelated project observation open")

	obsG2Global, err := cs.GetQuotaPoolObservation(ctx, g2.ID, "", wk)
	require.NoError(t, err)
	assert.Nil(t, obsG2Global.EndedAt, "project deletion must leave unrelated group global pool open")

	wStart, wEnd := store.UTCWeekWindow(ts)
	sumG1P1, err := cs.SumQuotaUsageWindow(ctx, store.UsageScopeKindGroup, g1.ID, p1.ID, wStart, wEnd)
	require.NoError(t, err)
	assert.Equal(t, int64(40_000), sumG1P1.TotalWeightedMillis, "project deletion must retain historical quota_usage_daily")

	// 2. Reactivation after project delete/recreate records had_gap = true.
	tReopen := time.Now().UTC().Add(time.Minute)
	reopened, err := cs.RecordQuotaPoolObservationStart(ctx, g1.ID, p1.ID, wk, tReopen)
	require.NoError(t, err)
	assert.Nil(t, reopened.EndedAt)
	assert.True(t, reopened.HadGap, "reactivating ended observation must record had_gap=true")

	// 3. Delete g1: ends all open observations for g1 (global, p1, p2); leaves g2 open; retains quota_usage_daily.
	require.NoError(t, cs.DeleteGroup(ctx, g1.ID))

	for _, projScope := range []string{"", p1.ID, p2.ID} {
		obs, oErr := cs.GetQuotaPoolObservation(ctx, g1.ID, projScope, wk)
		require.NoError(t, oErr)
		assert.NotNil(t, obs.EndedAt, "group deletion must end observation for project_scope_id=%q", projScope)
	}

	obsG2GlobalAfter, err := cs.GetQuotaPoolObservation(ctx, g2.ID, "", wk)
	require.NoError(t, err)
	assert.Nil(t, obsG2GlobalAfter.EndedAt, "deleting g1 must leave g2 global pool open")

	sumG1GlobalAfter, err := cs.SumQuotaUsageWindow(ctx, store.UsageScopeKindGroup, g1.ID, "", wStart, wEnd)
	require.NoError(t, err)
	assert.Equal(t, int64(40_000), sumG1GlobalAfter.TotalWeightedMillis, "group deletion must retain historical quota_usage_daily")

	// ListQuotaPoolObservations returns rows for both groups in one query.
	listed, err := cs.ListQuotaPoolObservations(ctx, []string{g1.ID, g2.ID})
	require.NoError(t, err)
	assert.Len(t, listed, 5)
}

func TestSumQuotaUsageWindowBatch_MatchesSingleQueriesAndUnmeteredCalls(t *testing.T) {
	ctx := context.Background()
	cs := NewCompositeStore(enttest.NewClient(t))
	t.Cleanup(func() { _ = cs.Close() })

	userID := uuid.New().String()
	projA := createTestProject(t, cs, "batch-a")
	projB := createTestProject(t, cs, "batch-b")
	agentA := uuid.New().String()
	groupID := uuid.New().String()
	ts := time.Date(2026, 12, 29, 18, 0, 0, 0, time.UTC)

	seedRunForIngestTest(t, cs, projA, agentA, "run-b1", &userID)
	ev1 := makeStoreUsageEvent("hub-1", "evt-batch-1", "run-b1", projA, agentA, &userID, 1, ts, 100, 20, 800, 80)
	ev1.QuotaGroupIDs = []string{groupID}
	ev2 := &store.UsageEvent{
		HubID:         "hub-1",
		EventID:       "evt-batch-unmetered",
		RunID:         "run-b1",
		ProjectID:     projA,
		AgentID:       agentA,
		BillingUserID: &userID,
		EventTS:       ts.Add(time.Minute),
		Calls:         3,
		TokenStatus:   telemetrycontract.TokenStatusNotReported,
		QuotaGroupIDs: []string{groupID},
	}
	_, err := cs.IngestUsageBatch(ctx, &store.UsageIngestBatchInput{
		AgentID:                  agentA,
		Events:                   []*store.UsageEvent{ev1, ev2},
		OperationalQuotasEnabled: true,
	})
	require.NoError(t, err)

	wStart, wEnd := store.UTCWeekWindow(ts)
	keys := []store.QuotaUsageWindowKey{
		{ScopeKind: store.UsageScopeKindAgent, ScopeID: agentA, ProjectScopeID: "", StartUTC: wStart, EndUTC: wEnd},
		{ScopeKind: store.UsageScopeKindUser, ScopeID: userID, ProjectScopeID: "", StartUTC: wStart, EndUTC: wEnd},
		{ScopeKind: store.UsageScopeKindUserProject, ScopeID: userID, ProjectScopeID: projA, StartUTC: wStart, EndUTC: wEnd},
		{ScopeKind: store.UsageScopeKindUserProject, ScopeID: userID, ProjectScopeID: projB, StartUTC: wStart, EndUTC: wEnd},
		{ScopeKind: store.UsageScopeKindProject, ScopeID: projA, ProjectScopeID: "", StartUTC: wStart, EndUTC: wEnd},
		{ScopeKind: store.UsageScopeKindGroup, ScopeID: groupID, ProjectScopeID: "", StartUTC: wStart, EndUTC: wEnd},
		{ScopeKind: store.UsageScopeKindGroup, ScopeID: groupID, ProjectScopeID: projA, StartUTC: wStart, EndUTC: wEnd},
	}
	batch, err := cs.SumQuotaUsageWindowBatch(ctx, keys)
	require.NoError(t, err)
	require.Len(t, batch, len(keys))

	for _, k := range keys {
		single, sErr := cs.SumQuotaUsageWindow(ctx, k.ScopeKind, k.ScopeID, k.ProjectScopeID, k.StartUTC, k.EndUTC)
		require.NoError(t, sErr)
		got := batch[k]
		require.NotNil(t, got)
		assert.Equal(t, single.TotalWeightedMillis, got.TotalWeightedMillis, "key %+v", k)
		assert.Equal(t, single.UnmeteredCalls, got.UnmeteredCalls, "key %+v", k)
		assert.Equal(t, single.Revisions, got.Revisions, "key %+v", k)
	}

	userSum := batch[keys[1]]
	assert.Equal(t, int64(340_000), userSum.TotalWeightedMillis)
	assert.Equal(t, int64(3), userSum.UnmeteredCalls)
	require.Len(t, userSum.Revisions, 1)
	assert.Equal(t, int64(3), userSum.Revisions[0].UnmeteredCalls)
}

func TestOpenUsageGroupChargingEpisode_WeeklyAcrossMonthBoundary(t *testing.T) {
	ctx := context.Background()
	cs := NewCompositeStore(enttest.NewClient(t))
	t.Cleanup(func() { _ = cs.Close() })

	groupID := uuid.New().String()
	// Wednesday 2026-04-01 12:00:00 UTC:
	//   UTC month start = 2026-04-01 00:00:00 UTC
	//   UTC week start  = 2026-03-30 00:00:00 UTC (Monday in prior month)
	actAt := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	ep, opened, err := cs.OpenUsageGroupChargingEpisode(ctx, groupID, actAt)
	require.NoError(t, err)
	require.True(t, opened)
	assert.Equal(t, time.Date(2026, 3, 30, 0, 0, 0, 0, time.UTC), ep.SeedFromUTC,
		"seed_from_utc must extend to earlier of UTC week start and UTC month start")
}
