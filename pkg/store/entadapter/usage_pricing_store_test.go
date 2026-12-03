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

	"github.com/GoogleCloudPlatform/scion/pkg/ent/usageevent"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
)

func TestUsageIngest_PricingColumnsAndRollupSums(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)
	t.Cleanup(func() { _ = cs.Close() })

	now := time.Now().UTC().Truncate(time.Hour)
	projectID := uuid.NewString()
	agentID := uuid.NewString()
	userID := uuid.NewString()
	runID := "run-pricing-store-1"
	hubID := "hub-pricing-store"

	_, err := cs.EnsureRunAttribution(ctx, &store.RunAttribution{
		RunID:         runID,
		HubID:         hubID,
		ProjectID:     projectID,
		AgentID:       agentID,
		BillingUserID: &userID,
		Harness:       "claude",
	})
	require.NoError(t, err)

	mkEvent := func(eventID, model string, ts time.Time) *store.UsageEvent {
		return &store.UsageEvent{
			HubID:         hubID,
			EventID:       eventID,
			RunID:         runID,
			ProjectID:     projectID,
			AgentID:       agentID,
			BillingUserID: &userID,
			Harness:       "claude",
			Model:         model,
			ModelSource:   telemetrycontract.ModelSourceEvent,
			UsageSource:   store.UsageSourceNative,
			Status:        telemetrycontract.StatusSuccess,
			Calls:         1,
			TokenStatus:   telemetrycontract.TokenStatusReported,
			EventTS:       ts,
			ReceivedAt:    ts,
			ProducerEpoch: "ep-1",
			ProducerSeq:   1,
		}
	}

	// 1. Catalog-priced event with valid USD reported cost.
	ev1 := mkEvent("ev-priced-1", "claude-sonnet-4-6", now.Add(5*time.Minute))
	ev1.Input = i64Ptr(1000)
	ev1.Output = i64Ptr(500)
	ev1.ReportedCostMicros = i64Ptr(1200)
	ev1.ReportedCostCurrency = strPtr("USD")
	ev1.CostUSDNanos = i64Ptr(10_500_000) // $0.0105
	ev1.CostSource = strPtr("catalog")
	ev1.PricingRevision = i64Ptr(3)

	// 2. Override-priced event with non-USD reported cost (must NOT increment reported_cost_known_events).
	ev2 := mkEvent("ev-priced-2", "claude-sonnet-4-6", now.Add(10*time.Minute))
	ev2.Input = i64Ptr(2000)
	ev2.Output = i64Ptr(1000)
	ev2.ReportedCostMicros = i64Ptr(9999)
	ev2.ReportedCostCurrency = strPtr("EUR")
	ev2.CostUSDNanos = i64Ptr(20_000_000) // $0.0200
	ev2.CostSource = strPtr("override")
	ev2.PricingRevision = i64Ptr(4)

	// 3. Unpriced token-bearing event (unknown model).
	ev3 := mkEvent("ev-unpriced-1", "unknown-custom-model", now.Add(15*time.Minute))
	ev3.Input = i64Ptr(400)
	ev3.Output = i64Ptr(100)
	ev3.CostSource = strPtr("unpriced")
	ev3.CostUnpricedReason = strPtr("model_not_found")
	ev3.PricingRevision = i64Ptr(4)

	// 4. Unpriced zero-call zero-token event (valid 0-call, 0-token unpriced must NOT increment cost_unpriced_events).
	ev4 := mkEvent("ev-unpriced-zero", "unknown-custom-model", now.Add(16*time.Minute))
	ev4.Calls = 0
	ev4.Input = i64Ptr(0)
	ev4.Output = i64Ptr(0)
	ev4.CostSource = strPtr("unpriced")
	ev4.CostUnpricedReason = strPtr("model_not_found")
	ev4.PricingRevision = i64Ptr(4)

	// 5. Malformed unpriced event (CostPricingMalformed set by classifier with 0 calls/tokens still increments cost_unpriced_events).
	ev5 := mkEvent("ev-malformed-overflow", "overflow-model", now.Add(17*time.Minute))
	ev5.Calls = 0
	ev5.Input = i64Ptr(0)
	ev5.Output = i64Ptr(0)
	ev5.CostSource = strPtr("unpriced")
	ev5.CostUnpricedReason = strPtr("cost_overflow")
	ev5.CostPricingMalformed = true
	ev5.PricingRevision = i64Ptr(4)

	// 6. Unmetered event (ingested while pricing was off => nil CostSource).
	ev6 := mkEvent("ev-unmetered-1", "claude-haiku-4-5", now.Add(20*time.Minute))
	ev6.Input = i64Ptr(800)
	ev6.Output = i64Ptr(200)

	// 7. Calls-only event with unmeasured tokens (token_status=not_reported, unmeasured_tokens).
	ev7 := mkEvent("ev-unmeasured-1", "claude-sonnet-4-6", now.Add(21*time.Minute))
	ev7.TokenStatus = telemetrycontract.TokenStatusNotReported
	ev7.CostSource = strPtr("unpriced")
	ev7.CostUnpricedReason = strPtr("unmeasured_tokens")
	ev7.PricingRevision = i64Ptr(4)

	// Batch 1: insert ev1, ev3, ev4, ev5, ev6, ev7.
	res1, err := cs.IngestUsageBatch(ctx, &store.UsageIngestBatchInput{
		AgentID: agentID,
		Events:  []*store.UsageEvent{ev1, ev3, ev4, ev5, ev6, ev7},
	})
	require.NoError(t, err)
	assert.Equal(t, 6, res1.Accepted)
	assert.Equal(t, 0, res1.Duplicates)

	// Batch 2: re-send ev1 (duplicate) + new ev2 into same rollup bucket.
	// Confirms rollup upsert adds ev2 without double-counting ev1.
	res2, err := cs.IngestUsageBatch(ctx, &store.UsageIngestBatchInput{
		AgentID: agentID,
		Events:  []*store.UsageEvent{ev1, ev2},
	})
	require.NoError(t, err)
	assert.Equal(t, 1, res2.Accepted)
	assert.Equal(t, 1, res2.Duplicates)

	// Verify persisted usage_events columns via Ent + entUsageEventToStore.
	entEv1, err := client.UsageEvent.Query().Where(usageevent.EventIDEQ("ev-priced-1")).Only(ctx)
	require.NoError(t, err)
	storeEv1 := entUsageEventToStore(entEv1)
	require.NotNil(t, storeEv1.CostUSDNanos)
	assert.Equal(t, int64(10_500_000), *storeEv1.CostUSDNanos)
	require.NotNil(t, storeEv1.CostSource)
	assert.Equal(t, "catalog", *storeEv1.CostSource)
	assert.Nil(t, storeEv1.CostUnpricedReason)
	require.NotNil(t, storeEv1.PricingRevision)
	assert.Equal(t, int64(3), *storeEv1.PricingRevision)

	entEv3, err := client.UsageEvent.Query().Where(usageevent.EventIDEQ("ev-unpriced-1")).Only(ctx)
	require.NoError(t, err)
	storeEv3 := entUsageEventToStore(entEv3)
	assert.Nil(t, storeEv3.CostUSDNanos)
	require.NotNil(t, storeEv3.CostSource)
	assert.Equal(t, "unpriced", *storeEv3.CostSource)
	require.NotNil(t, storeEv3.CostUnpricedReason)
	assert.Equal(t, "model_not_found", *storeEv3.CostUnpricedReason)

	entEv6, err := client.UsageEvent.Query().Where(usageevent.EventIDEQ("ev-unmetered-1")).Only(ctx)
	require.NoError(t, err)
	storeEv6 := entUsageEventToStore(entEv6)
	assert.Nil(t, storeEv6.CostUSDNanos)
	assert.Nil(t, storeEv6.CostSource)
	assert.Nil(t, storeEv6.CostUnpricedReason)
	assert.Nil(t, storeEv6.PricingRevision)

	// Verify ListUsageRollupsDailyByAgent sums per model.
	dailyRows, err := cs.ListUsageRollupsDailyByAgent(ctx, agentID, now, now)
	require.NoError(t, err)
	byModel := make(map[string]*store.UsageRollupDaily, len(dailyRows))
	for _, r := range dailyRows {
		byModel[r.Model] = r
	}

	sonnet := byModel["claude-sonnet-4-6"]
	require.NotNil(t, sonnet)
	assert.Equal(t, int64(30_500_000), sonnet.CostUSDNanos, "ev1 + ev2 without double-counting duplicate ev1")
	assert.Equal(t, int64(2), sonnet.CostPricedEvents)
	assert.Equal(t, int64(1), sonnet.CostUnpricedEvents, "ev7 unmeasured_tokens must increment cost_unpriced_events")
	assert.Equal(t, int64(0), sonnet.CostUnpricedTokens)
	assert.Equal(t, int64(3), sonnet.CostMeteredEvents, "ev1 + ev2 + ev7 were all metered")
	assert.Equal(t, int64(3), sonnet.Events)
	assert.Equal(t, int64(1), sonnet.ReportedCostKnownEvents, "only valid USD reported cost counts")
	assert.Equal(t, int64(1200), sonnet.ReportedCostMicros, "non-USD reported cost excluded")

	unknown := byModel["unknown-custom-model"]
	require.NotNil(t, unknown)
	assert.Equal(t, int64(0), unknown.CostUSDNanos)
	assert.Equal(t, int64(0), unknown.CostPricedEvents)
	assert.Equal(t, int64(1), unknown.CostUnpricedEvents, "ev4 with 0 tokens must not increment cost_unpriced_events")
	assert.Equal(t, int64(500), unknown.CostUnpricedTokens)
	assert.Equal(t, int64(2), unknown.CostMeteredEvents, "both ev3 and ev4 ran through pricing")

	overflow := byModel["overflow-model"]
	require.NotNil(t, overflow)
	assert.Equal(t, int64(1), overflow.CostUnpricedEvents, "malformed cost_overflow event must increment cost_unpriced_events")
	assert.Equal(t, int64(1), overflow.CostMeteredEvents)

	haiku := byModel["claude-haiku-4-5"]
	require.NotNil(t, haiku)
	assert.Equal(t, int64(0), haiku.CostPricedEvents)
	assert.Equal(t, int64(0), haiku.CostUnpricedEvents)
	assert.Equal(t, int64(0), haiku.CostMeteredEvents, "unmetered event leaves cost_metered_events at 0")
	assert.Equal(t, int64(1), haiku.Events-haiku.CostMeteredEvents, "derived unmetered count is events - cost_metered_events")

	// Verify QueryUsageRollups on both daily and hourly tables, including groupBy without model.
	for _, gran := range []string{store.UsageGranularityDay, store.UsageGranularityHour} {
		qRes, err := cs.QueryUsageRollups(ctx, store.UsageRollupQuery{
			Granularity: gran,
			ProjectID:   projectID,
			Since:       now.Add(-time.Hour),
			Until:       now.Add(time.Hour),
			GroupBy:     []string{store.UsageGroupByAgent},
		})
		require.NoError(t, err, "granularity=%s", gran)
		assert.Equal(t, int64(30_500_000), qRes.Totals.CostUSDNanos, "granularity=%s", gran)
		assert.Equal(t, int64(2), qRes.Totals.CostPricedEvents, "granularity=%s", gran)
		assert.Equal(t, int64(3), qRes.Totals.CostUnpricedEvents, "granularity=%s", gran)
		assert.Equal(t, int64(500), qRes.Totals.CostUnpricedTokens, "granularity=%s", gran)
		assert.Equal(t, int64(6), qRes.Totals.CostMeteredEvents, "granularity=%s", gran)
		assert.Equal(t, int64(7), qRes.Totals.Events, "granularity=%s", gran)
		assert.Equal(t, int64(1), qRes.Totals.Events-qRes.Totals.CostMeteredEvents, "granularity=%s", gran)
		assert.Equal(t, int64(1), qRes.Totals.ReportedCostKnownEvents, "granularity=%s", gran)

		require.Len(t, qRes.Groups, 1, "granularity=%s", gran)
		g := qRes.Groups[0]
		assert.Equal(t, agentID, g.AgentID)
		assert.Equal(t, qRes.Totals.CostUSDNanos, g.CostUSDNanos)
		assert.Equal(t, qRes.Totals.CostPricedEvents, g.CostPricedEvents)
		assert.Equal(t, qRes.Totals.CostUnpricedEvents, g.CostUnpricedEvents)
		assert.Equal(t, qRes.Totals.CostUnpricedTokens, g.CostUnpricedTokens)
		assert.Equal(t, qRes.Totals.CostMeteredEvents, g.CostMeteredEvents)
	}

	// Verify simulated pre-migration / older-binary rollup row (events > 0, all
	// cost columns left at default 0) reads back with events - cost_metered_events > 0.
	preMigAgentID := uuid.NewString()
	_, err = client.UsageRollupDaily.Create().
		SetBucketStart(utcDayStart(now)).
		SetProjectID(projectID).
		SetBillingUserID(userID).
		SetAgentID(preMigAgentID).
		SetHarness("claude").
		SetModel("claude-sonnet-4-6").
		SetUsageSource(store.UsageSourceNative).
		SetCalls(4).
		SetInput(4000).
		SetOutput(1000).
		SetEvents(4).
		SetFirstEventTs(now).
		SetLastEventTs(now).
		Save(ctx)
	require.NoError(t, err)

	preMigRows, err := cs.ListUsageRollupsDailyByAgent(ctx, preMigAgentID, now, now)
	require.NoError(t, err)
	require.Len(t, preMigRows, 1)
	assert.Equal(t, int64(4), preMigRows[0].Events)
	assert.Equal(t, int64(0), preMigRows[0].CostMeteredEvents)
	assert.Equal(t, int64(4), preMigRows[0].Events-preMigRows[0].CostMeteredEvents)

	preMigQ, err := cs.QueryUsageRollups(ctx, store.UsageRollupQuery{
		Granularity: store.UsageGranularityDay,
		ProjectID:   projectID,
		AgentID:     preMigAgentID,
		Since:       now.Add(-time.Hour),
		Until:       now.Add(time.Hour),
	})
	require.NoError(t, err)
	assert.Equal(t, int64(4), preMigQ.Totals.Events)
	assert.Equal(t, int64(0), preMigQ.Totals.CostMeteredEvents)
}

func TestUsageIngest_NoResolverUnmeasuredCallsRollUpAsUnpriced(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)
	t.Cleanup(func() { _ = cs.Close() })

	now := time.Now().UTC().Truncate(time.Hour)
	projectID := uuid.NewString()
	agentID := uuid.NewString()
	userID := uuid.NewString()
	runID := "run-no-resolver-unmeas-1"
	hubID := "hub-no-resolver-unmeas"

	_, err := cs.EnsureRunAttribution(ctx, &store.RunAttribution{
		RunID:         runID,
		HubID:         hubID,
		ProjectID:     projectID,
		AgentID:       agentID,
		BillingUserID: &userID,
		Harness:       "claude",
	})
	require.NoError(t, err)

	mkCallsOnly := func(eventID, reason string, seq int64) *store.UsageEvent {
		return &store.UsageEvent{
			HubID:              hubID,
			EventID:            eventID,
			RunID:              runID,
			ProjectID:          projectID,
			AgentID:            agentID,
			BillingUserID:      &userID,
			Harness:            "claude",
			Model:              "claude-sonnet-4-6",
			ModelSource:        telemetrycontract.ModelSourceEvent,
			UsageSource:        store.UsageSourceNative,
			Status:             telemetrycontract.StatusSuccess,
			Calls:              3,
			TokenStatus:        telemetrycontract.TokenStatusNotReported,
			EventTS:            now.Add(time.Duration(seq) * time.Minute),
			ReceivedAt:         now.Add(time.Duration(seq) * time.Minute),
			ProducerEpoch:      "ep-1",
			ProducerSeq:        seq,
			CostSource:         strPtr("unpriced"),
			CostUnpricedReason: strPtr(reason),
		}
	}

	ev1 := mkCallsOnly("ev-unavail-1", "pricing_unavailable", 1)
	ev2 := mkCallsOnly("ev-invalid-1", "pricing_config_invalid", 2)

	res, err := cs.IngestUsageBatch(ctx, &store.UsageIngestBatchInput{
		AgentID: agentID,
		Events:  []*store.UsageEvent{ev1, ev2},
	})
	require.NoError(t, err)
	assert.Equal(t, 2, res.Accepted)

	dailyRows, err := cs.ListUsageRollupsDailyByAgent(ctx, agentID, now, now)
	require.NoError(t, err)
	require.Len(t, dailyRows, 1)
	assert.Equal(t, int64(2), dailyRows[0].Events)
	assert.Equal(t, int64(2), dailyRows[0].CostMeteredEvents)
	assert.Equal(t, int64(2), dailyRows[0].CostUnpricedEvents, "unpriced calls-only events must increment cost_unpriced_events")
	assert.Equal(t, int64(0), dailyRows[0].CostUSDNanos)

	for _, gran := range []string{store.UsageGranularityDay, store.UsageGranularityHour} {
		qRes, err := cs.QueryUsageRollups(ctx, store.UsageRollupQuery{
			Granularity: gran,
			ProjectID:   projectID,
			AgentID:     agentID,
			Since:       now.Add(-time.Hour),
			Until:       now.Add(time.Hour),
		})
		require.NoError(t, err, "granularity=%s", gran)
		assert.Equal(t, int64(2), qRes.Totals.Events, "granularity=%s", gran)
		assert.Equal(t, int64(2), qRes.Totals.CostMeteredEvents, "granularity=%s", gran)
		assert.Equal(t, int64(2), qRes.Totals.CostUnpricedEvents, "granularity=%s", gran)
		assert.Equal(t, int64(0), qRes.Totals.CostUSDNanos, "granularity=%s", gran)
	}
}
