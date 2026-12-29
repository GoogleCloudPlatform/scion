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

package store

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUsageBudgetLimitSpecTable(t *testing.T) {
	all := AllUsageBudgetLimitSpecs()
	require.Len(t, all, 39, "expected 12 llm_tokens + 12 llm_cost + 15 llm_units specs")

	seen := make(map[string]struct{}, len(all))
	var tokenCount, costCount, unitCount, pooledCount int
	for _, spec := range all {
		_, dup := seen[spec.Name]
		require.False(t, dup, "duplicate spec name %q", spec.Name)
		seen[spec.Name] = struct{}{}

		assert.NotEmpty(t, spec.Description, "spec %q missing description", spec.Name)
		assert.True(t, IsUsageBudgetResourceType(spec.ResourceType), "spec %q invalid resource_type %q", spec.Name, spec.ResourceType)

		looked, ok := UsageBudgetLimitSpecByName(spec.Name)
		require.True(t, ok, "spec %q missing from lookup map", spec.Name)
		assert.Equal(t, spec, looked)
		assert.Equal(t, spec.Unit, UsageBudgetLimitUnit(spec.Name))

		switch spec.ResourceType {
		case LimitResourceTypeLLMTokens:
			tokenCount++
			assert.Equal(t, LimitUnitTokens, spec.Unit)
			assert.Equal(t, UsageBudgetCounterTokens, spec.CounterColumn)
			assert.Equal(t, spec.WindowKind == UsageBudgetWindowWeek, spec.RequiresOperationalQuotas)
		case LimitResourceTypeLLMCost:
			costCount++
			assert.Equal(t, LimitUnitUSDMicros, spec.Unit)
			assert.Equal(t, UsageBudgetCounterCost, spec.CounterColumn)
			assert.Equal(t, spec.WindowKind == UsageBudgetWindowWeek, spec.RequiresOperationalQuotas)
		case LimitResourceTypeLLMUnits:
			unitCount++
			assert.Equal(t, LimitUnitQuotaMillis, spec.Unit)
			assert.Equal(t, UsageBudgetCounterQuotaMillis, spec.CounterColumn)
			assert.True(t, spec.RequiresOperationalQuotas)
			assert.False(t, spec.RequiresPricing)
		}

		if spec.ScopeKind == UsageScopeKindGroup && spec.ResourceType != LimitResourceTypeLLMUnits {
			assert.True(t, spec.PooledGroup)
			assert.True(t, IsPooledGroupBudgetLimit(spec.Name))
			assert.False(t, IsWeightedPooledGroupBudgetLimit(spec.Name))
			pooledCount++
		} else if spec.ScopeKind == UsageScopeKindGroup && spec.ResourceType == LimitResourceTypeLLMUnits {
			assert.False(t, spec.PooledGroup, "weighted group spec %q must not leak into legacy raw/USD seeding", spec.Name)
			assert.False(t, IsPooledGroupBudgetLimit(spec.Name))
			assert.True(t, IsWeightedPooledGroupBudgetLimit(spec.Name))
		} else {
			assert.False(t, spec.PooledGroup)
			assert.False(t, IsPooledGroupBudgetLimit(spec.Name))
			assert.False(t, IsWeightedPooledGroupBudgetLimit(spec.Name))
		}
	}

	assert.Equal(t, 12, tokenCount)
	assert.Equal(t, 12, costCount)
	assert.Equal(t, 15, unitCount)
	assert.Equal(t, 6, pooledCount)
	assert.Len(t, PooledGroupBudgetLimitNames(), 6)
	assert.NotContains(t, PooledGroupBudgetLimitNames(), LimitLLMUnitsPerGroupDay)
	assert.NotContains(t, PooledGroupBudgetLimitNames(), LimitLLMUnitsPerGroupWeek)
	assert.NotContains(t, PooledGroupBudgetLimitNames(), LimitLLMUnitsPerGroupMonth)
	assert.Equal(t, []string{LimitLLMUnitsPerGroupDay, LimitLLMUnitsPerGroupWeek, LimitLLMUnitsPerGroupMonth}, WeightedPooledGroupBudgetLimitNames())
	assert.Len(t, UsageBudgetLimitSpecsByResourceType(LimitResourceTypeLLMTokens), 8)
	assert.Len(t, UsageBudgetLimitSpecsByResourceType(LimitResourceTypeLLMCost), 8)
	assert.Len(t, UsageBudgetLimitSpecsByResourceType(LimitResourceTypeLLMUnits), 15)
	assert.Len(t, UsageBudgetLimitSpecsByResourceTypeFiltered(LimitResourceTypeLLMTokens, true), 12)
	assert.Len(t, UsageBudgetLimitSpecsByResourceTypeFiltered(LimitResourceTypeLLMCost, true), 12)

	// Existing UsageBudgetLimitSpecsByScope keeps operational quotas (including weekly raw/USD siblings) excluded.
	assert.Len(t, UsageBudgetLimitSpecsByScope(UsageScopeKindAgent, false), 0)
	assert.Len(t, UsageBudgetLimitSpecsByScope(UsageScopeKindProject, false), 2)
	assert.Len(t, UsageBudgetLimitSpecsByScope(UsageScopeKindProject, true), 4)
	assert.Len(t, UsageBudgetLimitSpecsByScope(UsageScopeKindUser, false), 2)
	assert.Len(t, UsageBudgetLimitSpecsByScope(UsageScopeKindUser, true), 4)
	assert.Len(t, UsageBudgetLimitSpecsByScope(UsageScopeKindUserProject, true), 4)
	assert.Len(t, UsageBudgetLimitSpecsByScope(UsageScopeKindGroup, true), 4)

	// Filtered helper independently gates pricing and operational quotas across all 5 scopes.
	assert.Len(t, UsageBudgetLimitSpecsByScopeFiltered(UsageScopeKindAgent, false, true), 3)
	assert.Len(t, UsageBudgetLimitSpecsByScopeFiltered(UsageScopeKindUser, false, true), 6)
	assert.Len(t, UsageBudgetLimitSpecsByScopeFiltered(UsageScopeKindUser, true, true), 9)
	assert.Len(t, UsageBudgetLimitSpecsByScopeFiltered(UsageScopeKindUserProject, false, true), 6)
	assert.Len(t, UsageBudgetLimitSpecsByScopeFiltered(UsageScopeKindProject, false, true), 6)
	assert.Len(t, UsageBudgetLimitSpecsByScopeFiltered(UsageScopeKindGroup, false, true), 6)

	assert.False(t, IsUsageBudgetResourceType("agent"))
	assert.False(t, UsageBudgetResourceRequiresPricing(LimitResourceTypeLLMTokens))
	assert.True(t, UsageBudgetResourceRequiresPricing(LimitResourceTypeLLMCost))
	assert.False(t, UsageBudgetResourceRequiresPricing(LimitResourceTypeLLMUnits))
	assert.False(t, UsageBudgetResourceRequiresPricing("agent"))
	assert.False(t, UsageBudgetResourceRequiresOperationalQuotas(LimitResourceTypeLLMTokens))
	assert.False(t, UsageBudgetResourceRequiresOperationalQuotas(LimitResourceTypeLLMCost))
	assert.True(t, UsageBudgetResourceRequiresOperationalQuotas(LimitResourceTypeLLMUnits))
	assert.False(t, UsageBudgetResourceRequiresOperationalQuotas("agent"))
	assert.Equal(t, "", UsageBudgetLimitUnit("nonexistent"))

	weekSpec, ok := UsageBudgetLimitSpecByName(LimitLLMUnitsPerUserWeek)
	require.True(t, ok)
	assert.Equal(t, UsageScopeKindUser, weekSpec.ScopeKind)
	assert.Equal(t, UsageBudgetWindowWeek, weekSpec.WindowKind)
	assert.Equal(t, UsageBudgetCounterQuotaMillis, weekSpec.CounterColumn)
	assert.True(t, weekSpec.RequiresOperationalQuotas)
}

func TestResolveUsageBudgetWindow(t *testing.T) {
	// Tuesday 2026-12-29 18:00:00 UTC (Monday was 2026-12-28, next Monday is 2027-01-04).
	tue := time.Date(2026, 12, 29, 18, 0, 0, 0, time.UTC)

	dayStart, dayEnd, ok := ResolveUsageBudgetWindow(UsageBudgetWindowDay, tue)
	require.True(t, ok)
	assert.Equal(t, time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC), dayStart)
	assert.Equal(t, time.Date(2026, 12, 30, 0, 0, 0, 0, time.UTC), dayEnd)

	weekStart, weekEnd, ok := ResolveUsageBudgetWindow(UsageBudgetWindowWeek, tue)
	require.True(t, ok)
	assert.Equal(t, time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC), weekStart)
	assert.Equal(t, time.Date(2027, 1, 4, 0, 0, 0, 0, time.UTC), weekEnd)
	assert.Equal(t, time.Monday, weekStart.Weekday())
	assert.Equal(t, time.Monday, weekEnd.Weekday())

	monthStart, monthEnd, ok := ResolveUsageBudgetWindow(UsageBudgetWindowMonth, tue)
	require.True(t, ok)
	assert.Equal(t, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), monthStart)
	assert.Equal(t, time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC), monthEnd)

	// Sunday 23:59:59 UTC belongs to the prior Monday's week; Monday 00:00:00 UTC starts the next.
	sunEnd := time.Date(2026, 12, 27, 23, 59, 59, 0, time.UTC)
	ws, we := UTCWeekWindow(sunEnd)
	assert.Equal(t, time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC), ws)
	assert.Equal(t, time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC), we)

	monStart := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)
	ws2, we2 := UTCWeekWindow(monStart)
	assert.Equal(t, time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC), ws2)
	assert.Equal(t, time.Date(2027, 1, 4, 0, 0, 0, 0, time.UTC), we2)

	// Non-UTC timezone input is normalized to UTC before windowing:
	// 2026-12-27 20:00:00 -05:00 == 2026-12-28 01:00:00 UTC (Monday).
	est := time.FixedZone("EST", -5*3600)
	localSun := time.Date(2026, 12, 27, 20, 0, 0, 0, est)
	ws3, we3 := UTCWeekWindow(localSun)
	assert.Equal(t, time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC), ws3)
	assert.Equal(t, time.Date(2027, 1, 4, 0, 0, 0, 0, time.UTC), we3)

	// Unknown window kind returns ok=false with no silent fallback.
	badStart, badEnd, ok := ResolveUsageBudgetWindow(UsageBudgetWindowKind("year"), tue)
	assert.False(t, ok)
	assert.True(t, badStart.IsZero())
	assert.True(t, badEnd.IsZero())
}

func TestUsageEventCountsAsUnpriced(t *testing.T) {
	pos := int64(10)
	zero := int64(0)
	neg := int64(-1)
	big := int64(1<<62 - 1)
	cw := int64(5)
	cw1h := int64(10)

	assert.False(t, UsageEventCountsAsUnpriced(nil))
	assert.False(t, UsageEventCountsAsUnpriced(&UsageEvent{Input: &zero, Output: &zero}))
	assert.True(t, UsageEventCountsAsUnpriced(&UsageEvent{Input: &pos}))
	assert.True(t, UsageEventCountsAsUnpriced(&UsageEvent{Calls: 1}))
	assert.True(t, UsageEventCountsAsUnpriced(&UsageEvent{Input: &neg}))
	assert.True(t, UsageEventCountsAsUnpriced(&UsageEvent{Input: &big, Output: &big, CacheRead: &big}))
	assert.True(t, UsageEventCountsAsUnpriced(&UsageEvent{CacheWrite: &cw, CacheWrite1h: &cw1h}))
	assert.True(t, UsageEventCountsAsUnpriced(&UsageEvent{TokenStatus: "malformed"}))
	assert.True(t, UsageEventCountsAsUnpriced(&UsageEvent{MalformedFields: []string{"input"}}))
	assert.True(t, UsageEventCountsAsUnpriced(&UsageEvent{CostPricingMalformed: true}))
}
