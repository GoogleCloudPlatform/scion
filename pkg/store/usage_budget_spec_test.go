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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUsageBudgetLimitSpecTable(t *testing.T) {
	all := AllUsageBudgetLimitSpecs()
	require.Len(t, all, 16, "expected 8 llm_tokens + 8 llm_cost specs")

	seen := make(map[string]struct{}, len(all))
	var tokenCount, costCount, pooledCount int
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
		case LimitResourceTypeLLMCost:
			costCount++
			assert.Equal(t, LimitUnitUSDMicros, spec.Unit)
			assert.Equal(t, UsageBudgetCounterCost, spec.CounterColumn)
		}

		if spec.ScopeKind == UsageScopeKindGroup {
			assert.True(t, spec.PooledGroup)
			assert.True(t, IsPooledGroupBudgetLimit(spec.Name))
			pooledCount++
		} else {
			assert.False(t, spec.PooledGroup)
			assert.False(t, IsPooledGroupBudgetLimit(spec.Name))
		}
	}

	assert.Equal(t, 8, tokenCount)
	assert.Equal(t, 8, costCount)
	assert.Equal(t, 4, pooledCount)
	assert.Len(t, PooledGroupBudgetLimitNames(), 4)
	assert.Len(t, UsageBudgetLimitSpecsByResourceType(LimitResourceTypeLLMTokens), 8)
	assert.Len(t, UsageBudgetLimitSpecsByResourceType(LimitResourceTypeLLMCost), 8)
	assert.Len(t, UsageBudgetLimitSpecsByScope(UsageScopeKindProject, false), 2)
	assert.Len(t, UsageBudgetLimitSpecsByScope(UsageScopeKindProject, true), 4)
	assert.False(t, IsUsageBudgetResourceType("agent"))
	assert.False(t, UsageBudgetResourceRequiresPricing(LimitResourceTypeLLMTokens))
	assert.True(t, UsageBudgetResourceRequiresPricing(LimitResourceTypeLLMCost))
	assert.False(t, UsageBudgetResourceRequiresPricing("agent"))
	assert.Equal(t, "", UsageBudgetLimitUnit("nonexistent"))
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
