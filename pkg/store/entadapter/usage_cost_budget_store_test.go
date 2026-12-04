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

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
)

func TestUsageCostBudgetStore_CountersAndWindowSums(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)
	t.Cleanup(func() { _ = cs.Close() })

	day := time.Now().UTC().Truncate(24 * time.Hour)
	dayEnd := day.AddDate(0, 0, 1)
	uid := "user-cost-1"
	projID := "proj-cost-1"
	grpID := "grp-cost-1"
	runID := "run-cost-1"

	_, err := cs.EnsureRunAttribution(ctx, &store.RunAttribution{
		RunID:         runID,
		ProjectID:     projID,
		AgentID:       "agent-cost-1",
		BillingUserID: &uid,
		Harness:       "claude",
		CreatedAt:     day,
	})
	require.NoError(t, err)

	catSrc := "catalog"
	unpricedSrc := "unpriced"
	unpricedReason := "model_not_found"
	nanos1 := int64(2_500_000_000) // $2.50
	zeroNanos := int64(0)
	unpricedFalse := false
	unpricedTrue := true
	in1, out1 := int64(1000), int64(500)
	in2, out2 := int64(400), int64(200)

	_, err = cs.IngestUsageBatch(ctx, &store.UsageIngestBatchInput{
		AgentID: "agent-cost-1",
		Events: []*store.UsageEvent{
			{
				HubID:              "hub-1",
				EventID:            "ev-priced-1",
				RunID:              runID,
				ProjectID:          projID,
				AgentID:            "agent-cost-1",
				BillingUserID:      &uid,
				Harness:            "claude",
				Model:              "claude-sonnet-4-5",
				ModelSource:        "native",
				UsageSource:        store.UsageSourceNative,
				Status:             telemetrycontract.StatusSuccess,
				Calls:              1,
				Input:              &in1,
				Output:             &out1,
				TokenStatus:        telemetrycontract.TokenStatusReported,
				EventTS:            day.Add(time.Hour),
				ReceivedAt:         day.Add(time.Hour),
				ChargedGroupIDs:    []string{grpID},
				CostSource:         &catSrc,
				CostUSDNanos:       &nanos1,
				BudgetChargeNanos:  &nanos1,
				CostCountsUnpriced: &unpricedFalse,
			},
			{
				HubID:              "hub-1",
				EventID:            "ev-unpriced-1",
				RunID:              runID,
				ProjectID:          projID,
				AgentID:            "agent-cost-1",
				BillingUserID:      &uid,
				Harness:            "claude",
				Model:              "unknown-model-xyz",
				ModelSource:        "native",
				UsageSource:        store.UsageSourceNative,
				Status:             telemetrycontract.StatusSuccess,
				Calls:              1,
				Input:              &in2,
				Output:             &out2,
				TokenStatus:        telemetrycontract.TokenStatusReported,
				EventTS:            day.Add(2 * time.Hour),
				ReceivedAt:         day.Add(2 * time.Hour),
				ChargedGroupIDs:    []string{grpID},
				CostSource:         &unpricedSrc,
				CostUnpricedReason: &unpricedReason,
				BudgetChargeNanos:  &zeroNanos,
				CostCountsUnpriced: &unpricedTrue,
			},
		},
	})
	require.NoError(t, err)

	// Verify scope counters (project, user, user_project).
	projSum, err := cs.SumUsageScopeCounterWindow(ctx, store.UsageScopeKindProject, projID, day, dayEnd)
	require.NoError(t, err)
	assert.Equal(t, int64(2100), projSum.TokensSummable)
	assert.Equal(t, nanos1, projSum.CostUSDNanos)
	assert.Equal(t, int64(1), projSum.CostUnpricedEvents)
	assert.Equal(t, int64(600), projSum.CostUnpricedTokens)
	assert.Equal(t, int64(0), projSum.UnmeteredEvents)
	assert.True(t, projSum.HasUnpricedOrUnmeteredCost())
	assert.False(t, projSum.Saturated)

	userSum, err := cs.SumUsageScopeCounterWindow(ctx, store.UsageScopeKindUser, uid, day, dayEnd)
	require.NoError(t, err)
	assert.Equal(t, projSum, userSum)

	prefixSums, err := cs.SumUsageScopeCounterWindowByPrefix(ctx, store.UsageScopeKindUserProject, uid+":", day, dayEnd)
	require.NoError(t, err)
	require.Contains(t, prefixSums, uid+":"+projID)
	assert.Equal(t, projSum, prefixSums[uid+":"+projID])

	// Verify group rollups (system and project-scoped).
	grpSys, err := cs.SumUsageGroupRollupWindow(ctx, grpID, "", day, dayEnd)
	require.NoError(t, err)
	assert.Equal(t, int64(2100), grpSys.TokensSummable)
	assert.Equal(t, nanos1, grpSys.CostUSDNanos)
	assert.Equal(t, int64(1), grpSys.CostUnpricedEvents)
	assert.Equal(t, int64(600), grpSys.CostUnpricedTokens)
	assert.Equal(t, int64(0), grpSys.UnmeteredEvents)

	grpProj, err := cs.SumUsageGroupRollupWindow(ctx, grpID, projID, day, dayEnd)
	require.NoError(t, err)
	assert.Equal(t, grpSys, grpProj)
}

func TestUsageCostBudgetStore_PreMigrationRowsNotMistakenForComplete(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)
	t.Cleanup(func() { _ = cs.Close() })

	day := time.Now().UTC().Truncate(24 * time.Hour)
	dayEnd := day.AddDate(0, 0, 1)
	drv := client.Driver()
	dialectName := drv.Dialect()

	// Insert pre-migration rows using ONLY pre-migration columns so all new
	// cost/metered columns take their schema default (0).
	scopeSQL := usageRebindSQL(dialectName, `
INSERT INTO usage_scope_counters_daily (id, scope_kind, scope_id, day_utc, tokens_summable, calls, unmeasured_calls)
VALUES (?, ?, ?, ?, ?, ?, ?)`)
	require.NoError(t, drv.Exec(ctx, scopeSQL, []any{
		uuid.New().String(), store.UsageScopeKindProject, "proj-premig", day, int64(5000), int64(3), int64(0),
	}, nil))

	groupSQL := usageRebindSQL(dialectName, `
INSERT INTO usage_group_rollups_daily (id, day_utc, group_id, project_scope_id, origin, tokens_summable, input, output, cache_read, cache_write, calls, events)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	require.NoError(t, drv.Exec(ctx, groupSQL, []any{
		uuid.New().String(), day, "grp-premig", "", store.UsageGroupRollupOriginIngest,
		int64(5000), int64(3000), int64(2000), int64(0), int64(0), int64(3), int64(2),
	}, nil))

	// Both must report unmetered > 0 (never complete $0 coverage).
	projSum, err := cs.SumUsageScopeCounterWindow(ctx, store.UsageScopeKindProject, "proj-premig", day, dayEnd)
	require.NoError(t, err)
	assert.Equal(t, int64(0), projSum.CostUSDNanos)
	assert.Equal(t, int64(1), projSum.UnmeteredEvents, "pre-migration scope counter row must report a true lower bound of 1 rather than over-counting calls")
	assert.True(t, projSum.HasUnpricedOrUnmeteredCost())

	grpSum, err := cs.SumUsageGroupRollupWindow(ctx, "grp-premig", "", day, dayEnd)
	require.NoError(t, err)
	assert.Equal(t, int64(0), grpSum.CostUSDNanos)
	assert.Equal(t, int64(2), grpSum.UnmeteredEvents, "pre-migration group rollup row must report events - cost_metered_events")
	assert.True(t, grpSum.HasUnpricedOrUnmeteredCost())

	// Even after a newer metered event merges into the same day bucket, the
	// pre-migration calls/events must remain detected as unmetered.
	_, err = cs.EnsureRunAttribution(ctx, &store.RunAttribution{
		RunID:     "run-premig",
		ProjectID: "proj-premig",
		AgentID:   "agent-premig",
		Harness:   "claude",
		CreatedAt: day,
	})
	require.NoError(t, err)

	catSrc := "catalog"
	nanos := int64(1_000_000)
	unpricedFalse := false
	inTok := int64(100)
	_, err = cs.IngestUsageBatch(ctx, &store.UsageIngestBatchInput{
		AgentID: "agent-premig",
		Events: []*store.UsageEvent{
			{
				HubID:              "hub-1",
				EventID:            "ev-postmig-1",
				RunID:              "run-premig",
				ProjectID:          "proj-premig",
				AgentID:            "agent-premig",
				Harness:            "claude",
				Model:              "claude-sonnet-4-5",
				ModelSource:        "native",
				UsageSource:        store.UsageSourceNative,
				Status:             telemetrycontract.StatusSuccess,
				Calls:              1,
				Input:              &inTok,
				TokenStatus:        telemetrycontract.TokenStatusReported,
				EventTS:            day.Add(time.Hour),
				ReceivedAt:         day.Add(time.Hour),
				ChargedGroupIDs:    []string{"grp-premig"},
				CostSource:         &catSrc,
				CostUSDNanos:       &nanos,
				BudgetChargeNanos:  &nanos,
				CostCountsUnpriced: &unpricedFalse,
			},
		},
	})
	require.NoError(t, err)

	projAfter, err := cs.SumUsageScopeCounterWindow(ctx, store.UsageScopeKindProject, "proj-premig", day, dayEnd)
	require.NoError(t, err)
	assert.Equal(t, nanos, projAfter.CostUSDNanos)
	assert.Equal(t, int64(1), projAfter.UnmeteredEvents, "merged pre-migration scope counter row must stay unmetered without over-counting calls")

	grpAfter, err := cs.SumUsageGroupRollupWindow(ctx, "grp-premig", "", day, dayEnd)
	require.NoError(t, err)
	assert.Equal(t, nanos, grpAfter.CostUSDNanos)
	assert.Equal(t, int64(2), grpAfter.UnmeteredEvents, "merged pre-migration group rollup row must stay unmetered")

	// Post-migration unmetered event with Calls=3 must report exact
	// UnmeteredEvents == 1 (not 3 from calls delta).
	_, err = cs.EnsureRunAttribution(ctx, &store.RunAttribution{
		RunID:     "run-postmig-unmetered",
		ProjectID: "proj-postmig-unmetered",
		AgentID:   "agent-postmig-unmetered",
		Harness:   "claude",
		CreatedAt: day,
	})
	require.NoError(t, err)
	_, err = cs.IngestUsageBatch(ctx, &store.UsageIngestBatchInput{
		AgentID: "agent-postmig-unmetered",
		Events: []*store.UsageEvent{
			{
				HubID:       "hub-1",
				EventID:     "ev-postmig-unmetered-multicall",
				RunID:       "run-postmig-unmetered",
				ProjectID:   "proj-postmig-unmetered",
				AgentID:     "agent-postmig-unmetered",
				Harness:     "claude",
				Model:       "claude-sonnet-4-5",
				ModelSource: "native",
				UsageSource: store.UsageSourceNative,
				Status:      telemetrycontract.StatusSuccess,
				Calls:       3,
				Input:       &inTok,
				TokenStatus: telemetrycontract.TokenStatusReported,
				EventTS:     day.Add(2 * time.Hour),
				ReceivedAt:  day.Add(2 * time.Hour),
			},
		},
	})
	require.NoError(t, err)

	postMigUnmetered, err := cs.SumUsageScopeCounterWindow(ctx, store.UsageScopeKindProject, "proj-postmig-unmetered", day, dayEnd)
	require.NoError(t, err)
	assert.Equal(t, int64(1), postMigUnmetered.UnmeteredEvents, "post-migration unmetered event with calls=3 must report exact event count 1")
}

func TestUsageCostBudgetStore_OverflowSaturation(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)
	t.Cleanup(func() { _ = cs.Close() })

	day1 := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -1)
	day2 := day1.AddDate(0, 0, 1)
	dayEnd := day2.AddDate(0, 0, 1)

	nearMax := int64(math.MaxInt64 - 100)
	_, err := client.UsageScopeCounterDaily.Create().
		SetScopeKind(store.UsageScopeKindProject).
		SetScopeID("proj-sat").
		SetDayUtc(day1).
		SetCostUsdNanos(nearMax).
		SetEvents(1).
		SetCostMeteredEvents(1).
		Save(ctx)
	require.NoError(t, err)

	_, err = client.UsageScopeCounterDaily.Create().
		SetScopeKind(store.UsageScopeKindProject).
		SetScopeID("proj-sat").
		SetDayUtc(day2).
		SetCostUsdNanos(500).
		SetEvents(1).
		SetCostMeteredEvents(1).
		Save(ctx)
	require.NoError(t, err)

	sum, err := cs.SumUsageScopeCounterWindow(ctx, store.UsageScopeKindProject, "proj-sat", day1, dayEnd)
	require.NoError(t, err)
	assert.Equal(t, int64(math.MaxInt64), sum.CostUSDNanos)
	assert.True(t, sum.Saturated)

	_, err = client.UsageGroupRollupDaily.Create().
		SetDayUtc(day1).
		SetGroupID("grp-sat").
		SetProjectScopeID("").
		SetOrigin(store.UsageGroupRollupOriginIngest).
		SetCostUsdNanos(nearMax).
		SetEvents(1).
		SetCostMeteredEvents(1).
		Save(ctx)
	require.NoError(t, err)

	_, err = client.UsageGroupRollupDaily.Create().
		SetDayUtc(day2).
		SetGroupID("grp-sat").
		SetProjectScopeID("").
		SetOrigin(store.UsageGroupRollupOriginIngest).
		SetCostUsdNanos(500).
		SetEvents(1).
		SetCostMeteredEvents(1).
		Save(ctx)
	require.NoError(t, err)

	gsum, err := cs.SumUsageGroupRollupWindow(ctx, "grp-sat", "", day1, dayEnd)
	require.NoError(t, err)
	assert.Equal(t, int64(math.MaxInt64), gsum.CostUSDNanos)
	assert.True(t, gsum.Saturated)
}

func TestUsageCostBudgetStore_GroupSeederBackfillsCostAndBreakdown(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)
	t.Cleanup(func() { _ = cs.Close() })

	now := time.Now().UTC().Truncate(time.Second)
	monthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	monthEnd := monthStart.AddDate(0, 1, 0)
	evTS := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)

	user := &store.User{
		ID:          uuid.New().String(),
		Email:       "cost-seed-member@example.com",
		DisplayName: "Cost Seed Member",
		Role:        store.UserRoleMember,
		Status:      "active",
	}
	require.NoError(t, cs.CreateUser(ctx, user))

	grp := &store.Group{
		ID:        uuid.New().String(),
		Name:      "Cost Seed Group",
		Slug:      "cost-seed-group",
		GroupType: store.GroupTypeExplicit,
	}
	require.NoError(t, cs.CreateGroup(ctx, grp))
	require.NoError(t, cs.AddGroupMember(ctx, &store.GroupMember{
		GroupID:    grp.ID,
		MemberType: store.GroupMemberTypeUser,
		MemberID:   user.ID,
		Role:       store.GroupMemberRoleMember,
	}))

	projID := "proj-cost-seed"
	runID := "run-cost-seed"
	_, err := cs.EnsureRunAttribution(ctx, &store.RunAttribution{
		RunID:         runID,
		ProjectID:     projID,
		AgentID:       "agent-cost-seed",
		BillingUserID: &user.ID,
		Harness:       "claude",
		CreatedAt:     evTS,
	})
	require.NoError(t, err)

	catSrc := "catalog"
	unpricedSrc := "unpriced"
	reason := "model_not_found"
	nanos := int64(3_250_000_000) // $3.25
	zeroNanos := int64(0)
	unpricedFalse := false
	unpricedTrue := true
	in1, out1 := int64(2000), int64(1000)
	in2 := int64(500)

	// Ingest pre-activation events (not yet in ChargedGroupIDs).
	_, err = cs.IngestUsageBatch(ctx, &store.UsageIngestBatchInput{
		AgentID: "agent-cost-seed",
		Events: []*store.UsageEvent{
			{
				HubID:              "hub-1",
				EventID:            "ev-seed-priced",
				RunID:              runID,
				ProjectID:          projID,
				AgentID:            "agent-cost-seed",
				BillingUserID:      &user.ID,
				Harness:            "claude",
				Model:              "claude-sonnet-4-5",
				ModelSource:        "native",
				UsageSource:        store.UsageSourceNative,
				Status:             telemetrycontract.StatusSuccess,
				Calls:              1,
				Input:              &in1,
				Output:             &out1,
				TokenStatus:        telemetrycontract.TokenStatusReported,
				EventTS:            evTS,
				ReceivedAt:         evTS,
				CostSource:         &catSrc,
				CostUSDNanos:       &nanos,
				BudgetChargeNanos:  &nanos,
				CostCountsUnpriced: &unpricedFalse,
			},
			{
				HubID:              "hub-1",
				EventID:            "ev-seed-unpriced",
				RunID:              runID,
				ProjectID:          projID,
				AgentID:            "agent-cost-seed",
				BillingUserID:      &user.ID,
				Harness:            "claude",
				Model:              "unknown-model",
				ModelSource:        "native",
				UsageSource:        store.UsageSourceNative,
				Status:             telemetrycontract.StatusSuccess,
				Calls:              1,
				Input:              &in2,
				TokenStatus:        telemetrycontract.TokenStatusReported,
				EventTS:            evTS.Add(time.Second),
				ReceivedAt:         evTS.Add(time.Second),
				CostSource:         &unpricedSrc,
				CostUnpricedReason: &reason,
				BudgetChargeNanos:  &zeroNanos,
				CostCountsUnpriced: &unpricedTrue,
			},
		},
	})
	require.NoError(t, err)

	// Open charging episode and run seed pass.
	actAt := evTS.Add(time.Minute)
	ep, opened, err := cs.OpenUsageGroupChargingEpisode(ctx, grp.ID, actAt)
	require.NoError(t, err)
	require.True(t, opened)

	passRes, err := cs.ExecuteUsageGroupEpisodeSeedPass(ctx, store.UsageGroupEpisodeSeedPassInput{
		EpisodeID:   ep.ID,
		GroupID:     grp.ID,
		Now:         actAt.Add(3 * time.Minute),
		IsFinalPass: true,
	})
	require.NoError(t, err)
	require.True(t, passRes.DidMutate)

	// Group rollup window sum must include seeded cost_usd_nanos and unpriced counts.
	gsum, err := cs.SumUsageGroupRollupWindow(ctx, grp.ID, "", monthStart, monthEnd)
	require.NoError(t, err)
	assert.Equal(t, int64(3500), gsum.TokensSummable)
	assert.Equal(t, nanos, gsum.CostUSDNanos)
	assert.Equal(t, int64(1), gsum.CostUnpricedEvents)
	assert.Equal(t, int64(500), gsum.CostUnpricedTokens)
	assert.Equal(t, int64(0), gsum.UnmeteredEvents)

	// Verify CloseUsageGroupChargingEpisodeIfInactive recognizes llm_cost_usd_per_group_* bindings.
	costDef, err := cs.CreateLimitDefinition(ctx, &store.LimitDefinition{
		Name:         store.LimitLLMCostUSDPerGroupMonth,
		ResourceType: store.LimitResourceTypeLLMCost,
		Unit:         store.LimitUnitUSDMicros,
		DefaultValue: 0,
		System:       true,
	})
	require.NoError(t, err)
	binding, err := cs.CreateEntitlementBinding(ctx, &store.EntitlementBinding{
		LimitDefinitionID: costDef.ID,
		SubjectType:       store.EntitlementSubjectGroup,
		SubjectID:         grp.ID,
		ScopeType:         store.QuotaScopeSystem,
		Value:             10_000_000,
	})
	require.NoError(t, err)

	_, closed, err := cs.CloseUsageGroupChargingEpisodeIfInactive(ctx, grp.ID, actAt.Add(5*time.Minute))
	require.NoError(t, err)
	assert.False(t, closed, "active llm_cost group binding must keep charging episode open")

	require.NoError(t, cs.DeleteEntitlementBinding(ctx, binding.ID))
	_, closed, err = cs.CloseUsageGroupChargingEpisodeIfInactive(ctx, grp.ID, actAt.Add(6*time.Minute))
	require.NoError(t, err)
	assert.True(t, closed, "removing last llm_cost group binding must close charging episode")

	// Member breakdown must include cost_usd_nanos and unpriced counts.
	eps, err := cs.ListUsageGroupSeedEpisodesOverlapping(ctx, grp.ID, monthStart, monthEnd)
	require.NoError(t, err)
	members, err := cs.QueryGroupMemberUsageBreakdown(ctx, grp.ID, "", eps, monthStart, monthEnd)
	require.NoError(t, err)
	require.Len(t, members, 1)
	assert.Equal(t, user.ID, members[0].UserID)
	assert.Equal(t, nanos, members[0].CostUSDNanos)
	assert.Equal(t, int64(1), members[0].CostUnpricedEvents)
	assert.Equal(t, int64(500), members[0].CostUnpricedTokens)
	assert.Equal(t, int64(0), members[0].UnmeteredEvents)
}

func TestUsageCostBudgetStore_OverflowAnomalousUnpricedSeedAndBreakdown(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)
	t.Cleanup(func() { _ = cs.Close() })

	now := time.Now().UTC().Truncate(time.Second)
	monthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	monthEnd := monthStart.AddDate(0, 1, 0)
	evTS := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)

	user := &store.User{
		ID:          uuid.New().String(),
		Email:       "overflow-seed-member@example.com",
		DisplayName: "Overflow Seed Member",
		Role:        store.UserRoleMember,
		Status:      "active",
	}
	require.NoError(t, cs.CreateUser(ctx, user))

	grp := &store.Group{
		ID:        uuid.New().String(),
		Name:      "Overflow Seed Group",
		Slug:      "overflow-seed-group",
		GroupType: store.GroupTypeExplicit,
	}
	require.NoError(t, cs.CreateGroup(ctx, grp))
	require.NoError(t, cs.AddGroupMember(ctx, &store.GroupMember{
		GroupID:    grp.ID,
		MemberType: store.GroupMemberTypeUser,
		MemberID:   user.ID,
		Role:       store.GroupMemberRoleMember,
	}))

	projID := "proj-overflow-seed"
	runID := "run-overflow-seed"
	_, err := cs.EnsureRunAttribution(ctx, &store.RunAttribution{
		RunID:         runID,
		ProjectID:     projID,
		AgentID:       "agent-overflow-seed",
		BillingUserID: &user.ID,
		Harness:       "claude",
		CreatedAt:     evTS,
	})
	require.NoError(t, err)

	unpricedSrc := "unpriced"
	overflowReason := "token_count_overflow"
	catSrc := "catalog"
	hugeIn := int64(math.MaxInt64 - 1)
	smallOut := int64(10)
	zeroNanos := int64(0)
	nearMaxNanos := int64(math.MaxInt64 - 5)
	extraNanos := int64(100)
	unpricedTrue := true
	unpricedFalse := false
	normIn := int64(250)

	// Ingest an overflowing anomalous unpriced event (calls=0) plus two huge-cost
	// events whose sum exceeds MaxInt64, all uncharged so the seed pass must
	// aggregate them in SQL without PostgreSQL bigint overflow (SQLSTATE 22003).
	_, err = cs.IngestUsageBatch(ctx, &store.UsageIngestBatchInput{
		AgentID: "agent-overflow-seed",
		Events: []*store.UsageEvent{
			{
				HubID:              "hub-1",
				EventID:            "ev-overflow-unpriced-seed",
				RunID:              runID,
				ProjectID:          projID,
				AgentID:            "agent-overflow-seed",
				BillingUserID:      &user.ID,
				Harness:            "claude",
				Model:              "claude-sonnet-4-5",
				ModelSource:        "native",
				UsageSource:        store.UsageSourceNative,
				Status:             telemetrycontract.StatusSuccess,
				Calls:              0,
				Input:              &hugeIn,
				Output:             &smallOut,
				TokenStatus:        telemetrycontract.TokenStatusReported,
				Anomalous:          true,
				EventTS:            evTS,
				ReceivedAt:         evTS,
				CostSource:         &unpricedSrc,
				CostUnpricedReason: &overflowReason,
				BudgetChargeNanos:  &zeroNanos,
				CostCountsUnpriced: &unpricedTrue,
			},
			{
				HubID:              "hub-1",
				EventID:            "ev-huge-cost-1",
				RunID:              runID,
				ProjectID:          projID,
				AgentID:            "agent-overflow-seed",
				BillingUserID:      &user.ID,
				Harness:            "claude",
				Model:              "claude-sonnet-4-5",
				ModelSource:        "native",
				UsageSource:        store.UsageSourceNative,
				Status:             telemetrycontract.StatusSuccess,
				Calls:              1,
				Input:              &normIn,
				TokenStatus:        telemetrycontract.TokenStatusReported,
				EventTS:            evTS.Add(time.Second),
				ReceivedAt:         evTS.Add(time.Second),
				CostSource:         &catSrc,
				CostUSDNanos:       &nearMaxNanos,
				BudgetChargeNanos:  &nearMaxNanos,
				CostCountsUnpriced: &unpricedFalse,
			},
			{
				HubID:              "hub-1",
				EventID:            "ev-huge-cost-2",
				RunID:              runID,
				ProjectID:          projID,
				AgentID:            "agent-overflow-seed",
				BillingUserID:      &user.ID,
				Harness:            "claude",
				Model:              "claude-sonnet-4-5",
				ModelSource:        "native",
				UsageSource:        store.UsageSourceNative,
				Status:             telemetrycontract.StatusSuccess,
				Calls:              1,
				Input:              &normIn,
				TokenStatus:        telemetrycontract.TokenStatusReported,
				EventTS:            evTS.Add(2 * time.Second),
				ReceivedAt:         evTS.Add(2 * time.Second),
				CostSource:         &catSrc,
				CostUSDNanos:       &extraNanos,
				BudgetChargeNanos:  &extraNanos,
				CostCountsUnpriced: &unpricedFalse,
			},
			// Also ingest an overflowing anomalous unpriced event directly charged to
			// the group so QueryGroupMemberUsageBreakdown exercises both branches.
			{
				HubID:              "hub-1",
				EventID:            "ev-overflow-unpriced-charged",
				RunID:              runID,
				ProjectID:          projID,
				AgentID:            "agent-overflow-seed",
				BillingUserID:      &user.ID,
				Harness:            "claude",
				Model:              "claude-sonnet-4-5",
				ModelSource:        "native",
				UsageSource:        store.UsageSourceNative,
				Status:             telemetrycontract.StatusSuccess,
				Calls:              0,
				Input:              &hugeIn,
				Output:             &smallOut,
				TokenStatus:        telemetrycontract.TokenStatusReported,
				Anomalous:          true,
				EventTS:            evTS.Add(3 * time.Second),
				ReceivedAt:         evTS.Add(3 * time.Second),
				ChargedGroupIDs:    []string{grp.ID},
				CostSource:         &unpricedSrc,
				CostUnpricedReason: &overflowReason,
				BudgetChargeNanos:  &zeroNanos,
				CostCountsUnpriced: &unpricedTrue,
			},
		},
	})
	require.NoError(t, err)

	actAt := evTS.Add(time.Minute)
	ep, opened, err := cs.OpenUsageGroupChargingEpisode(ctx, grp.ID, actAt)
	require.NoError(t, err)
	require.True(t, opened)

	passRes, err := cs.ExecuteUsageGroupEpisodeSeedPass(ctx, store.UsageGroupEpisodeSeedPassInput{
		EpisodeID:   ep.ID,
		GroupID:     grp.ID,
		Now:         actAt.Add(3 * time.Minute),
		IsFinalPass: true,
	})
	require.NoError(t, err)
	require.True(t, passRes.DidMutate)

	gsum, err := cs.SumUsageGroupRollupWindow(ctx, grp.ID, "", monthStart, monthEnd)
	require.NoError(t, err)
	assert.Equal(t, int64(500), gsum.TokensSummable)
	assert.Equal(t, int64(math.MaxInt64), gsum.CostUSDNanos)
	assert.True(t, gsum.Saturated)
	assert.Equal(t, int64(2), gsum.CostUnpricedEvents)
	assert.Equal(t, int64(0), gsum.CostUnpricedTokens)
	assert.Equal(t, int64(0), gsum.UnmeteredEvents)

	eps, err := cs.ListUsageGroupSeedEpisodesOverlapping(ctx, grp.ID, monthStart, monthEnd)
	require.NoError(t, err)
	members, err := cs.QueryGroupMemberUsageBreakdown(ctx, grp.ID, "", eps, monthStart, monthEnd)
	require.NoError(t, err)
	require.Len(t, members, 1)
	assert.Equal(t, user.ID, members[0].UserID)
	assert.Equal(t, int64(500), members[0].TokensSummable)
	assert.Equal(t, int64(math.MaxInt64), members[0].CostUSDNanos)
	assert.Equal(t, int64(2), members[0].CostUnpricedEvents)
	assert.Equal(t, int64(0), members[0].CostUnpricedTokens)
	assert.Equal(t, int64(0), members[0].UnmeteredEvents)
}
