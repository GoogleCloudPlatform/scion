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

package cmd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"net/http"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/clitime"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFormatBudgetWindow_MondayUTCWeek(t *testing.T) {
	// Monday 2026-12-28 00:00 UTC -> Monday 2027-01-04 00:00 UTC
	mon := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)
	nextMon := time.Date(2027, 1, 4, 0, 0, 0, 0, time.UTC)
	got := formatBudgetWindow(mon, nextMon)
	assert.Contains(t, got, "week (ends ")

	// Non-Monday 7-day range must not be mislabeled as week.
	tue := time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)
	gotTue := formatBudgetWindow(tue, tue.AddDate(0, 0, 7))
	assert.NotContains(t, gotTue, "week (ends ")
}

func TestFormatBudgetConsumedCap_QuotaMillis(t *testing.T) {
	cap1000 := int64(1_000_000) // 1,000 units
	assert.Equal(t, "340 / 1,000 units", formatBudgetConsumedCap(340_000, &cap1000, "quota_millis", "complete"))
	assert.Equal(t, "340.5* / 1,000 units", formatBudgetConsumedCap(340_500, &cap1000, "quota_millis", "partial"))
	assert.Equal(t, "0.05 units / unlimited", formatBudgetConsumedCap(50, nil, "quota_millis", "complete"))
	assert.Equal(t, "-9,223,372,036,854,775.808", formatQuotaUnits(math.MinInt64))
}

func TestUsageBudgetsCLI_TuesdayOverlapAndPacingParity(t *testing.T) {
	t.Setenv("SCION_CLI_MODE", "human")
	// Tuesday 18:00 UTC: 42 of 168 hours elapsed since Monday 00:00 UTC = 25%.
	weekStart := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC) // Monday
	weekEnd := time.Date(2027, 1, 4, 0, 0, 0, 0, time.UTC)     // Next Monday
	asOf := time.Date(2026, 12, 29, 18, 0, 0, 0, time.UTC)     // Tuesday 18:00 UTC
	lastReceipt := time.Date(2026, 12, 29, 17, 55, 0, 0, time.UTC)

	svc := &stubUsageService{
		budgetsResp: &hubclient.UsageBudgetsResponse{
			Scope: hubclient.UsageScopeRef{Kind: "user", ID: "sam"},
			AsOf:  asOf,
			Budgets: []hubclient.UsageBudgetEntry{
				{
					ID:                 "b-sam",
					LimitName:          "llm_units_per_user_week",
					Unit:               "quota_millis",
					ScopeKind:          "user",
					ScopeID:            "sam",
					WindowStartUTC:     weekStart,
					WindowEndUTC:       weekEnd,
					Cap:                int64Ptr(100_000),
					CapExact:           strPtr("100000"),
					Consumed:           50_000,
					ConsumedExact:      strPtr("50000"),
					TokenAction:        "pause_new",
					CanBlock:           boolPtr(true),
					CollectionComplete: boolPtr(true),
					LastReceiptAt:      &lastReceipt,
					State:              "warn",
					AsOf:               asOf,
				},
				{
					ID:                 "b-research",
					LimitName:          "llm_units_per_group_week",
					Unit:               "quota_millis",
					ScopeKind:          "group",
					ScopeID:            "grp-research",
					GroupName:          "Research",
					WindowStartUTC:     weekStart,
					WindowEndUTC:       weekEnd,
					Cap:                int64Ptr(100_000),
					CapExact:           strPtr("100000"),
					Consumed:           30_000,
					ConsumedExact:      strPtr("30000"),
					TokenAction:        "pause_new",
					CanBlock:           boolPtr(true),
					CollectionComplete: boolPtr(true),
					State:              "ok",
					AsOf:               asOf,
				},
				{
					ID:                 "b-design",
					LimitName:          "llm_units_per_group_week",
					Unit:               "quota_millis",
					ScopeKind:          "group",
					ScopeID:            "grp-design",
					GroupName:          "Design",
					WindowStartUTC:     weekStart,
					WindowEndUTC:       weekEnd,
					Cap:                int64Ptr(80_000),
					CapExact:           strPtr("80000"),
					Consumed:           30_000,
					ConsumedExact:      strPtr("30000"),
					TokenAction:        "pause_new",
					CanBlock:           boolPtr(true),
					CollectionComplete: boolPtr(true),
					State:              "ok",
					AsOf:               asOf,
				},
				{
					ID:                 "b-atlas",
					LimitName:          "llm_units_per_project_week",
					Unit:               "quota_millis",
					ScopeKind:          "project",
					ScopeID:            "Atlas",
					WindowStartUTC:     weekStart,
					WindowEndUTC:       weekEnd,
					Cap:                int64Ptr(40_000),
					CapExact:           strPtr("40000"),
					Consumed:           30_000,
					ConsumedExact:      strPtr("30000"),
					TokenAction:        "pause_new",
					CanBlock:           boolPtr(true),
					CollectionComplete: boolPtr(true),
					State:              "warn",
					AsOf:               asOf,
				},
				// Notify-only row with only 2 units left MUST NOT constrain tightest blocking quota.
				{
					ID:                 "b-notify",
					LimitName:          "llm_units_per_project_day",
					Unit:               "quota_millis",
					ScopeKind:          "project",
					ScopeID:            "NotifyOnlyProj",
					WindowStartUTC:     weekStart,
					WindowEndUTC:       weekEnd,
					Cap:                int64Ptr(40_000),
					CapExact:           strPtr("40000"),
					Consumed:           38_000,
					ConsumedExact:      strPtr("38000"),
					TokenAction:        "notify_only",
					CanBlock:           boolPtr(false),
					CollectionComplete: boolPtr(true),
					State:              "warn",
					AsOf:               asOf,
				},
			},
		},
	}
	withUsageTestTarget(t, svc, "")

	cmd := newUsageCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"budgets", "--context-project", "Atlas"})
	require.NoError(t, cmd.Execute())

	assert.Equal(t, "me_budgets", svc.lastMethod)
	require.NotNil(t, svc.lastBudgetOpts)
	assert.Equal(t, "Atlas", svc.lastBudgetOpts.ContextProjectID)

	got := out.String()
	assert.Contains(t, got, "Pacing:  50% used · 25% of week elapsed · 50 left · 10 left in Atlas (tightest blocking quota)")
	assert.NotContains(t, got, "2 left in NotifyOnlyProj (tightest blocking quota)")
	assert.Contains(t, got, "group:Research [grp-research]")
	assert.Contains(t, got, "group:Design [grp-design]")
	assert.Contains(t, got, "2026-12-29T17:55:00Z")
	assert.Contains(t, got, "shared team pools are non-additive")

	// Non-UTC display zone must show both local reset time and UTC instant.
	ny, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)
	clitime.SetZone(ny)
	var outNY bytes.Buffer
	writeUsageBudgetsTable(&outNY, svc.budgetsResp)
	assert.Contains(t, outNY.String(), "2027-01-03 19:00 EST")
	assert.Contains(t, outNY.String(), "[2027-01-04T00:00:00Z]")
}

func TestUsageBudgetsCLI_FloorBelowThresholdAndExactBigInt(t *testing.T) {
	tests := []struct {
		consumed string
		cap      string
		wantPct  string
	}{
		{"0", "1000", "0%"},
		{"496", "1000", "49%"},
		{"499", "1000", "49%"},
		{"500", "1000", "50%"},
		{"799", "1000", "79%"},
		{"800", "1000", "80%"},
		{"999", "1000", "99%"},
		{"1000", "1000", "100%"},
		{"1250", "1000", "125%"},
		// Beyond float64 53-bit precision: 9007199254740991 / 9007199254740992 -> must be 99%, never 100%.
		{"9007199254740991", "9007199254740992", "99%"},
	}
	for _, tc := range tests {
		c, ok := new(big.Int).SetString(tc.consumed, 10)
		require.True(t, ok)
		k, ok := new(big.Int).SetString(tc.cap, 10)
		require.True(t, ok)
		assert.Equal(t, tc.wantPct, formatBudgetPercentExact(c, k), "consumed=%s cap=%s", tc.consumed, tc.cap)
	}

	// Exact thousandths formatting without float rounding loss.
	bigVal, ok := new(big.Int).SetString("9007199254740993125", 10)
	require.True(t, ok)
	assert.Equal(t, "9,007,199,254,740,993.125", formatQuotaUnitsExact(bigVal))
	assert.Equal(t, "340", formatQuotaUnitsExact(big.NewInt(340_000)))
	assert.Equal(t, "0.05", formatQuotaUnitsExact(big.NewInt(50)))
	assert.Equal(t, "1.25", formatQuotaUnitsExact(big.NewInt(1250)))
}

func TestUsageBudgetsCLI_ObservationVsEnforcementAndUnmeteredCalls(t *testing.T) {
	t.Setenv("SCION_CLI_MODE", "human")
	weekStart := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)
	weekEnd := time.Date(2027, 1, 4, 0, 0, 0, 0, time.UTC)
	asOf := time.Date(2026, 12, 29, 18, 0, 0, 0, time.UTC)
	obsStart := time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)

	svc := &stubUsageService{
		budgetsResp: &hubclient.UsageBudgetsResponse{
			Scope: hubclient.UsageScopeRef{Kind: "user", ID: "sam"},
			AsOf:  asOf,
			Budgets: []hubclient.UsageBudgetEntry{
				{
					ID:                   "b-collecting",
					LimitName:            "llm_units_per_group_week",
					Unit:                 "quota_millis",
					ScopeKind:            "group",
					ScopeID:              "grp-1",
					GroupName:            "Research",
					WindowStartUTC:       weekStart,
					WindowEndUTC:         weekEnd,
					Cap:                  int64Ptr(100_000),
					CapExact:             strPtr("100000"),
					Consumed:             49_600,
					ConsumedExact:        strPtr("49600"),
					TokenAction:          "pause_new",
					CanBlock:             boolPtr(true),
					CollectionComplete:   boolPtr(false),
					ObservationStartedAt: &obsStart,
					HadGap:               true,
					Coverage:             "partial",
					UnmeteredCalls:       3,
					Saturated:            true,
					State:                "ok",
					AsOf:                 asOf,
				},
			},
		},
	}
	withUsageTestTarget(t, svc, "")

	cmd := newUsageCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"budgets", "--user", "me"})
	require.NoError(t, cmd.Execute())

	got := out.String()
	// Floor percentage: 49,600 / 100,000 -> 49% (never 50%).
	assert.Contains(t, got, "49%")
	// Observation completeness displayed separately from enforcement state.
	assert.Contains(t, got, "ENFORCEMENT")
	assert.Contains(t, got, "OBSERVATION")
	assert.Contains(t, got, "can block (pause_new)")
	assert.Contains(t, got, "Collecting usage (since 2026-12-29T00:00:00Z) [prior gap]")
	// Saturated and partial markers + footnotes.
	assert.Contains(t, got, "49.6*+ / 100 units")
	assert.Contains(t, got, "+ saturated:")
	// Unmetered calls MUST be labeled as calls, NEVER "events".
	assert.Contains(t, got, "3 unmetered calls")
	assert.NotContains(t, got, "unmetered events")
}

func TestUsageBudgetsCLI_ExplainRevisionGroupedBreakdown(t *testing.T) {
	t.Setenv("SCION_CLI_MODE", "human")
	weekStart := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)
	weekEnd := time.Date(2027, 1, 4, 0, 0, 0, 0, time.UTC)
	asOf := time.Date(2026, 12, 29, 18, 0, 0, 0, time.UTC)
	rev1Time := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)
	rev2Time := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)

	svc := &stubUsageService{
		budgetsResp: &hubclient.UsageBudgetsResponse{
			Scope: hubclient.UsageScopeRef{Kind: "user", ID: "sam"},
			AsOf:  asOf,
			Budgets: []hubclient.UsageBudgetEntry{
				{
					ID:             "b-explain",
					LimitName:      "llm_units_per_user_week",
					Unit:           "quota_millis",
					ScopeKind:      "user",
					ScopeID:        "sam",
					WindowStartUTC: weekStart,
					WindowEndUTC:   weekEnd,
					Cap:            int64Ptr(1_000_000),
					CapExact:       strPtr("1000000"),
					Consumed:       340_000,
					ConsumedExact:  strPtr("340000"),
					TokenAction:    "pause_new",
					CanBlock:       boolPtr(true),
					State:          "ok",
					AsOf:           asOf,
					Contributions: []hubclient.QuotaContribution{
						{
							Revision:      1,
							EffectiveFrom: rev1Time,
							Weights: hubclient.QuotaWeightRates{
								Input:      "1.000",
								Output:     "5.000",
								CacheRead:  "0.050",
								CacheWrite: "1.250",
							},
							Raw: hubclient.QuotaRawCounts{
								Input:      int64Ptr(100),
								Output:     int64Ptr(20),
								CacheRead:  int64Ptr(800),
								CacheWrite: nil, // unknown -> must show "unknown", NOT "0"
							},
							WeightedMillis: hubclient.QuotaWeightedMillis{
								Input:      100_000,
								Output:     100_000,
								CacheRead:  40_000,
								CacheWrite: 0,
							},
							WeightedMillisExact: &hubclient.QuotaWeightedMillisExact{
								Input:      "100000",
								Output:     "100000",
								CacheRead:  "40000",
								CacheWrite: "0",
							},
							SubtotalMillis:    240_000,
							SubtotalExact:     "240000",
							EventCount:        2,
							ExcludedAnomalies: 1,
							UnmeteredCalls:    1,
						},
						{
							Revision:      2,
							EffectiveFrom: rev2Time,
							Weights: hubclient.QuotaWeightRates{
								Input:      "1.000",
								Output:     "4.000",
								CacheRead:  "0.050",
								CacheWrite: "1.250",
							},
							Raw: hubclient.QuotaRawCounts{
								Input:      int64Ptr(0), // known zero -> must show "0", NOT "unknown"
								Output:     int64Ptr(0),
								CacheRead:  int64Ptr(0),
								CacheWrite: int64Ptr(80),
							},
							WeightedMillis: hubclient.QuotaWeightedMillis{
								CacheWrite: 100_000,
							},
							WeightedMillisExact: &hubclient.QuotaWeightedMillisExact{
								Input:      "0",
								Output:     "0",
								CacheRead:  "0",
								CacheWrite: "100000",
							},
							SubtotalMillis: 100_000,
							SubtotalExact:  "100000",
							EventCount:     1,
							Saturated:      true,
						},
					},
				},
			},
		},
	}
	withUsageTestTarget(t, svc, "")

	cmd := newUsageCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"budgets", "--user", "me", "--explain", "llm_units_per_user_week", "--explain-project", "proj-1"})
	require.NoError(t, cmd.Execute())

	require.NotNil(t, svc.lastBudgetOpts)
	assert.Equal(t, "llm_units_per_user_week", svc.lastBudgetOpts.ExplainLimit)
	assert.Equal(t, "proj-1", svc.lastBudgetOpts.ExplainProjectID)

	got := out.String()
	assert.Contains(t, got, "Contribution breakdown (llm_units_per_user_week, user:sam):")
	assert.Contains(t, got, "Revision 1 (effective 2026-12-28T00:00:00Z):")
	assert.Contains(t, got, "cache_write  unknown")
	assert.Contains(t, got, "Subtotal: 240 units (2 events, 1 unmetered call, 1 excluded anomalies)")
	assert.Contains(t, got, "Revision 2 (effective 2026-12-29T12:00:00Z):")
	assert.Contains(t, got, "input        0")
	assert.Contains(t, got, "Subtotal: 100 units (1 events, 0 unmetered calls, 0 excluded anomalies) [saturated]")

	// --explain-project without --explain must fail validation.
	cmdBad := newUsageCmd()
	cmdBad.SetOut(&bytes.Buffer{})
	cmdBad.SetArgs([]string{"budgets", "--explain-project", "proj-1"})
	err := cmdBad.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--explain-project requires --explain")
}

func TestUsageCLI_AgentUsageViewDisplaysQuotasAndIgnores404(t *testing.T) {
	t.Setenv("SCION_CLI_MODE", "human")
	now := time.Date(2026, 12, 29, 18, 0, 0, 0, time.UTC)
	weekStart := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)
	weekEnd := time.Date(2027, 1, 4, 0, 0, 0, 0, time.UTC)
	const agentUID = "22222222-2222-2222-2222-222222222222"

	t.Run("renders agent quotas section below agent usage table", func(t *testing.T) {
		svc := &stubUsageService{
			agentResp: &hubclient.AgentUsageResponse{
				AgentID:           agentUID,
				ProjectID:         "proj-1",
				Window:            hubclient.UsageWindow{Since: weekStart, Until: now},
				Calls:             5,
				Tokens:            hubclient.UsageTokens{Input: int64Ptr(1000), Output: int64Ptr(200), SummableTokens: int64Ptr(1200)},
				MeasurementStatus: "measured",
			},
			agentBudgetsResp: &hubclient.UsageBudgetsResponse{
				Scope: hubclient.UsageScopeRef{Kind: "agent", ID: agentUID},
				AsOf:  now,
				Budgets: []hubclient.UsageBudgetEntry{
					{
						ID:             "b-agent",
						LimitName:      "llm_units_per_agent_week",
						Unit:           "quota_millis",
						ScopeKind:      "agent",
						ScopeID:        agentUID,
						WindowStartUTC: weekStart,
						WindowEndUTC:   weekEnd,
						Cap:            int64Ptr(50_000),
						CapExact:       strPtr("50000"),
						Consumed:       30_000,
						ConsumedExact:  strPtr("30000"),
						TokenAction:    "pause_new",
						CanBlock:       boolPtr(true),
						State:          "warn",
						AsOf:           now,
					},
				},
			},
		}
		withUsageTestTarget(t, svc, "")

		cmd := newUsageCmd()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetArgs([]string{"--agent", agentUID})
		require.NoError(t, cmd.Execute())

		got := out.String()
		assert.Contains(t, got, "Scope:   agent ("+agentUID+")")
		assert.Contains(t, got, "Agent Quotas:")
		assert.Contains(t, got, "llm_units_per_agent_week")
		assert.Contains(t, got, "30 / 50 units")
		assert.Contains(t, got, "60%")
		assert.Contains(t, got, "20 left")
	})

	t.Run("gracefully ignores 404 when token_budgets is disabled", func(t *testing.T) {
		svc := &stubUsageService{
			agentResp: &hubclient.AgentUsageResponse{
				AgentID:           agentUID,
				ProjectID:         "proj-1",
				Window:            hubclient.UsageWindow{Since: weekStart, Until: now},
				Calls:             2,
				Tokens:            hubclient.UsageTokens{Input: int64Ptr(100), Output: int64Ptr(50), SummableTokens: int64Ptr(150)},
				MeasurementStatus: "measured",
			},
			agentBudgetsErr: &apiclient.APIError{StatusCode: http.StatusNotFound, Code: "not_found", Message: "route not found"},
		}
		withUsageTestTarget(t, svc, "")

		cmd := newUsageCmd()
		var out, errBuf bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&errBuf)
		cmd.SetArgs([]string{"--agent", agentUID})
		require.NoError(t, cmd.Execute())

		assert.Contains(t, out.String(), "Scope:   agent ("+agentUID+")")
		assert.NotContains(t, out.String(), "Agent Quotas:")
		assert.Empty(t, errBuf.String())
	})
}

func TestUsageBudgetsCLI_AgentModeRestrictionsAndAgentFlag(t *testing.T) {
	t.Setenv("SCION_CLI_MODE", "agent")
	asOf := time.Date(2026, 12, 29, 18, 0, 0, 0, time.UTC)
	const selfAgentUID = "33333333-3333-3333-3333-333333333333"

	svc := &stubUsageService{
		budgetsResp: &hubclient.UsageBudgetsResponse{
			Scope: hubclient.UsageScopeRef{Kind: "agent", ID: selfAgentUID},
			AsOf:  asOf,
		},
	}
	withUsageTestTarget(t, svc, "agent-proj")

	// Human context selector --context-project must be refused in agent mode.
	cmdCtx := newUsageCmd()
	cmdCtx.SetOut(&bytes.Buffer{})
	cmdCtx.SetArgs([]string{"budgets", "--context-project", "other-proj"})
	err := cmdCtx.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--context-project is available only in human mode")

	// Agent may query its own budgets via --agent <uuid> (Hub enforces self-only).
	cmdSelf := newUsageCmd()
	var out bytes.Buffer
	cmdSelf.SetOut(&out)
	cmdSelf.SetArgs([]string{"budgets", "--agent", selfAgentUID})
	require.NoError(t, cmdSelf.Execute())
	assert.Equal(t, "agent_budgets", svc.lastMethod)
	assert.Equal(t, selfAgentUID, svc.lastID)
}

func TestBudgetRefusalFormatting(t *testing.T) {
	origZone := clitime.Zone()
	t.Cleanup(func() { clitime.SetZone(origZone) })
	clitime.SetZone(time.UTC)

	t.Run("429 budget_exhausted with visible blockers and hidden blockers", func(t *testing.T) {
		base := &apiclient.APIError{
			StatusCode: http.StatusTooManyRequests,
			Code:       api.LaunchCodeBudgetExhausted,
			Message:    "the operational quota has been exhausted (llm_units_per_project_week: 40 of 40 units used)",
			RequestID:  "req-123",
			Details: map[string]any{
				"limit":              "llm_units_per_project_week",
				"unit":               "quota_millis",
				"scopeKind":          "project",
				"scopeId":            "atlas",
				"consumed":           float64(40_000),
				"consumed_exact":     "40000",
				"max":                float64(40_000),
				"cap_exact":          "40000",
				"windowEnd":          "2027-01-04T00:00:00Z",
				"hasHiddenBlockers":  true,
				"hiddenBlockerCount": float64(2),
				"blockers": []any{
					map[string]any{
						"limit":          "llm_units_per_project_week",
						"action":         "pause_new",
						"unit":           "quota_millis",
						"scopeKind":      "project",
						"scopeId":        "atlas",
						"consumed":       float64(40_000),
						"consumed_exact": "40000",
						"max":            float64(40_000),
						"cap_exact":      "40000",
						"windowEnd":      "2027-01-04T00:00:00Z",
						"overrideUntil":  "2026-12-29T16:00:00Z",
					},
					map[string]any{
						"limit":          "llm_cost_usd_per_project_day",
						"action":         "suspend_and_pause",
						"unit":           "usd_micros",
						"scopeKind":      "project",
						"scopeId":        "atlas",
						"consumed":       float64(10_500_000),
						"consumed_exact": "10500000",
						"max":            float64(10_000_000),
						"cap_exact":      "10000000",
						"windowEnd":      "2026-12-30T00:00:00Z",
					},
				},
			},
		}

		wrapped := wrapHubError(fmt.Errorf("failed to start agent via Hub: %w", base))
		got := wrapped.Error()
		assert.Contains(t, got, "failed to start agent via Hub:")
		assert.Contains(t, got, "budget_exhausted:")
		assert.Contains(t, got, "llm_units_per_project_week (project:atlas): 40 / 40 units (action: pause_new, resets 2027-01-04 00:00 UTC, override until 2026-12-29 16:00 UTC)")
		assert.Contains(t, got, "llm_cost_usd_per_project_day (project:atlas): $10.50 / $10.00 est. (action: suspend_and_pause, resets 2026-12-30 00:00 UTC)")
		assert.Contains(t, got, "Plus 2 additional applicable quota or budget restrictions not visible to this credential.")

		// Ensure errors.As still unwraps to *apiclient.APIError.
		var unwrapped *apiclient.APIError
		require.ErrorAs(t, wrapped, &unwrapped)
		assert.Equal(t, http.StatusTooManyRequests, unwrapped.StatusCode)
	})

	t.Run("429 budget_exhausted when all blockers are hidden never leaks hidden names or IDs", func(t *testing.T) {
		base := &apiclient.APIError{
			StatusCode: http.StatusTooManyRequests,
			Code:       api.LaunchCodeBudgetExhausted,
			Message:    "an applicable quota or budget restriction has been exhausted",
			Details: map[string]any{
				"limit":              "hidden",
				"scopeKind":          "hidden",
				"scopeId":            "",
				"blockers":           []any{},
				"hasHiddenBlockers":  true,
				"hiddenBlockerCount": float64(1),
			},
		}
		got := wrapHubError(base).Error()
		assert.Contains(t, got, "Blocked by 1 applicable quota or budget restriction not visible to this credential.")
		assert.NotContains(t, got, "hidden (")
		assert.NotContains(t, got, "hidden:")
	})

	t.Run("429 budget_exhausted legacy fallback without blockers array", func(t *testing.T) {
		base := &apiclient.APIError{
			StatusCode: http.StatusTooManyRequests,
			Code:       api.LaunchCodeBudgetExhausted,
			Message:    "the token budget has been exhausted",
			Details: map[string]any{
				"limit":     "llm_tokens_per_project_day",
				"unit":      "tokens",
				"scopeKind": "project",
				"scopeId":   "proj-1",
				"consumed":  float64(500_000),
				"max":       float64(500_000),
				"windowEnd": "2026-12-30T00:00:00Z",
			},
		}
		got := wrapHubError(base).Error()
		assert.Contains(t, got, "llm_tokens_per_project_day (project:proj-1): 500,000 / 500,000 tokens (resets 2026-12-30 00:00 UTC)")
		assert.NotContains(t, got, "not visible to this credential")
	})

	t.Run("403 budget_unmeasured preserves distinct 403 semantics", func(t *testing.T) {
		base := &apiclient.APIError{
			StatusCode: http.StatusForbidden,
			Code:       api.LaunchCodeBudgetUnmeasured,
			Message:    "launch denied under project's unmeasured policy: estimated cost budget llm_cost_usd_per_project_day has unpriced usage in the current window",
			Details: map[string]any{
				"policy":         "deny",
				"harnessConfig":  "claude-default",
				"coverageStatus": "partial",
				"limit":          "llm_cost_usd_per_project_day",
			},
		}
		got := wrapHubError(base).Error()
		assert.Contains(t, got, "budget_unmeasured:")
		assert.Contains(t, got, "status: 403")
		assert.Contains(t, got, "[policy: deny, harness: claude-default, coverage: partial, limit: llm_cost_usd_per_project_day]")
		assert.NotContains(t, got, "budget_exhausted")
	})

	t.Run("non-UTC display zone shows local and UTC reset instant on refusal", func(t *testing.T) {
		ny, err := time.LoadLocation("America/New_York")
		require.NoError(t, err)
		clitime.SetZone(ny)
		defer clitime.SetZone(time.UTC)

		base := &apiclient.APIError{
			StatusCode: http.StatusTooManyRequests,
			Code:       api.LaunchCodeBudgetExhausted,
			Message:    "the operational quota has been exhausted",
			Details: map[string]any{
				"blockers": []any{
					map[string]any{
						"limit":          "llm_units_per_project_week",
						"action":         "pause_new",
						"unit":           "quota_millis",
						"scopeKind":      "project",
						"scopeId":        "atlas",
						"consumed_exact": "40000",
						"cap_exact":      "40000",
						"windowEnd":      "2027-01-04T00:00:00Z",
					},
				},
			},
		}
		got := wrapHubError(base).Error()
		assert.Contains(t, got, "resets 2027-01-03 19:00 EST [2027-01-04T00:00:00Z]")
	})
}

func TestUsageBudgetsCLI_GroupWeightedPoolAndExplain(t *testing.T) {
	t.Setenv("SCION_CLI_MODE", "human")
	weekStart := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)
	weekEnd := time.Date(2027, 1, 4, 0, 0, 0, 0, time.UTC)
	asOf := time.Date(2026, 12, 29, 18, 0, 0, 0, time.UTC)
	obsStart := time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)

	svc := &stubUsageService{
		groupBudgetsResp: &hubclient.GroupUsageBudgetsResponse{
			Scope:       hubclient.UsageScopeRef{Kind: "group", ID: "grp-research"},
			GroupName:   "Research",
			NonAdditive: true,
			AsOf:        asOf,
			Budgets: []hubclient.GroupBudgetItem{
				{
					ID:                   "gb-weighted",
					LimitName:            "llm_units_per_group_week",
					Unit:                 "quota_millis",
					ScopeKind:            "group",
					ScopeID:              "grp-research",
					WindowStartUTC:       weekStart,
					WindowEndUTC:         weekEnd,
					Cap:                  int64Ptr(100_000),
					CapExact:             strPtr("100000"),
					Consumed:             30_000,
					ConsumedExact:        strPtr("30000"),
					TokenAction:          "pause_new",
					CanBlock:             boolPtr(true),
					CollectionComplete:   boolPtr(false),
					ObservationStartedAt: &obsStart,
					UnmeteredCalls:       2,
					State:                "ok",
					NonAdditive:          true,
					AsOf:                 asOf,
					Contributions: []hubclient.QuotaContribution{
						{
							Revision:      1,
							EffectiveFrom: weekStart,
							Weights: hubclient.QuotaWeightRates{
								Input:      "1.000",
								Output:     "5.000",
								CacheRead:  "0.050",
								CacheWrite: "1.250",
							},
							Raw: hubclient.QuotaRawCounts{
								Input:      int64Ptr(10_000),
								Output:     int64Ptr(4_000),
								CacheRead:  nil,
								CacheWrite: int64Ptr(0),
							},
							WeightedMillis: hubclient.QuotaWeightedMillis{
								Input:  10_000,
								Output: 20_000,
							},
							SubtotalMillis: 30_000,
							SubtotalExact:  "30000",
							EventCount:     4,
							UnmeteredCalls: 2,
						},
					},
				},
			},
		},
	}
	withUsageTestTarget(t, svc, "")

	cmd := newUsageCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"budgets", "--group", "Research", "--explain", "llm_units_per_group_week"})
	require.NoError(t, cmd.Execute())

	assert.Equal(t, "group_budgets", svc.lastMethod)
	require.NotNil(t, svc.lastGroupOpts)
	assert.Equal(t, "llm_units_per_group_week", svc.lastGroupOpts.ExplainLimit)

	got := out.String()
	assert.Contains(t, got, "Group:   Research")
	assert.Contains(t, got, "30 / 100 units")
	assert.Contains(t, got, "70 left")
	assert.Contains(t, got, "can block (pause_new)")
	assert.Contains(t, got, "Collecting usage (since 2026-12-29T00:00:00Z)")
	assert.Contains(t, got, "2 unmetered calls")
	assert.Contains(t, got, "cache_read   unknown")
	assert.Contains(t, got, "cache_write  0")
	assert.Contains(t, got, "non-additive across overlapping groups")
}

func TestUsageBudgetsCLI_WeightedJSONPassthrough(t *testing.T) {
	t.Setenv("SCION_CLI_MODE", "human")
	raw := json.RawMessage(`{"scope":{"kind":"user","id":"sam"},"as_of":"2026-12-29T18:00:00Z","budgets":[{"limit_name":"llm_units_per_group_week","unit":"quota_millis","group_name":"Research","consumed":30000,"consumed_exact":"30000","cap":100000,"cap_exact":"100000","unmetered_calls":2,"collection_complete":false,"had_gap":true,"can_block":true}]}`)
	svc := &stubUsageService{
		budgetsResp: &hubclient.UsageBudgetsResponse{Raw: raw},
	}
	withUsageTestTarget(t, svc, "")

	origJSON := outputJSONFlag
	outputJSONFlag = false
	t.Cleanup(func() { outputJSONFlag = origJSON })

	cmd := newUsageCmd()
	cmd.PersistentFlags().BoolVar(&outputJSONFlag, "json", false, "")
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"budgets", "--context-project", "atlas", "--json"})
	require.NoError(t, cmd.Execute())
	assert.JSONEq(t, string(raw), out.String())
}
