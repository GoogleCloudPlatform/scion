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
	"math"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
)

// UsageBudgetWindowKind identifies the UTC window duration for a usage budget limit.
type UsageBudgetWindowKind string

const (
	UsageBudgetWindowDay   UsageBudgetWindowKind = "day"
	UsageBudgetWindowMonth UsageBudgetWindowKind = "month"
)

// UsageBudgetCounterMetric identifies which daily counter column feeds a usage budget limit.
type UsageBudgetCounterMetric string

const (
	UsageBudgetCounterTokens UsageBudgetCounterMetric = "tokens_summable"
	UsageBudgetCounterCost   UsageBudgetCounterMetric = "cost_usd_nanos"
)

// UsageBudgetLimitSpec is the single source of truth mapping a seeded usage
// budget LimitDefinition name to its resource type, unit, scope shape, window,
// and daily counter column (Tokenomics P9.2b, contract C4).
type UsageBudgetLimitSpec struct {
	Name            string
	ResourceType    string
	Unit            string
	ScopeKind       string
	WindowKind      UsageBudgetWindowKind
	CounterColumn   UsageBudgetCounterMetric
	PooledGroup     bool
	RequiresPricing bool
	Description     string
}

var usageBudgetLimitSpecs = []UsageBudgetLimitSpec{
	// Raw-token budgets (resource_type = "llm_tokens", unit = "tokens").
	{
		Name:          LimitLLMTokensPerProjectDay,
		ResourceType:  LimitResourceTypeLLMTokens,
		Unit:          LimitUnitTokens,
		ScopeKind:     UsageScopeKindProject,
		WindowKind:    UsageBudgetWindowDay,
		CounterColumn: UsageBudgetCounterTokens,
		Description:   "Maximum LLM tokens per project per UTC day (0 = unlimited)",
	},
	{
		Name:          LimitLLMTokensPerProjectMonth,
		ResourceType:  LimitResourceTypeLLMTokens,
		Unit:          LimitUnitTokens,
		ScopeKind:     UsageScopeKindProject,
		WindowKind:    UsageBudgetWindowMonth,
		CounterColumn: UsageBudgetCounterTokens,
		Description:   "Maximum LLM tokens per project per UTC calendar month (0 = unlimited)",
	},
	{
		Name:          LimitLLMTokensPerUserDay,
		ResourceType:  LimitResourceTypeLLMTokens,
		Unit:          LimitUnitTokens,
		ScopeKind:     UsageScopeKindUser,
		WindowKind:    UsageBudgetWindowDay,
		CounterColumn: UsageBudgetCounterTokens,
		Description:   "Maximum LLM tokens per user per UTC day across all projects (0 = unlimited)",
	},
	{
		Name:          LimitLLMTokensPerUserMonth,
		ResourceType:  LimitResourceTypeLLMTokens,
		Unit:          LimitUnitTokens,
		ScopeKind:     UsageScopeKindUser,
		WindowKind:    UsageBudgetWindowMonth,
		CounterColumn: UsageBudgetCounterTokens,
		Description:   "Maximum LLM tokens per user per UTC calendar month across all projects (0 = unlimited)",
	},
	{
		Name:          LimitLLMTokensPerUserProjectDay,
		ResourceType:  LimitResourceTypeLLMTokens,
		Unit:          LimitUnitTokens,
		ScopeKind:     UsageScopeKindUserProject,
		WindowKind:    UsageBudgetWindowDay,
		CounterColumn: UsageBudgetCounterTokens,
		Description:   "Maximum LLM tokens per user within a project per UTC day (0 = unlimited)",
	},
	{
		Name:          LimitLLMTokensPerUserProjectMonth,
		ResourceType:  LimitResourceTypeLLMTokens,
		Unit:          LimitUnitTokens,
		ScopeKind:     UsageScopeKindUserProject,
		WindowKind:    UsageBudgetWindowMonth,
		CounterColumn: UsageBudgetCounterTokens,
		Description:   "Maximum LLM tokens per user within a project per UTC calendar month (0 = unlimited)",
	},
	{
		Name:          LimitLLMTokensPerGroupDay,
		ResourceType:  LimitResourceTypeLLMTokens,
		Unit:          LimitUnitTokens,
		ScopeKind:     UsageScopeKindGroup,
		WindowKind:    UsageBudgetWindowDay,
		CounterColumn: UsageBudgetCounterTokens,
		PooledGroup:   true,
		Description:   "Maximum pooled LLM tokens across all effective members of a group per UTC day (0 = unlimited)",
	},
	{
		Name:          LimitLLMTokensPerGroupMonth,
		ResourceType:  LimitResourceTypeLLMTokens,
		Unit:          LimitUnitTokens,
		ScopeKind:     UsageScopeKindGroup,
		WindowKind:    UsageBudgetWindowMonth,
		CounterColumn: UsageBudgetCounterTokens,
		PooledGroup:   true,
		Description:   "Maximum pooled LLM tokens across all effective members of a group per UTC calendar month (0 = unlimited)",
	},

	// Estimated USD cost budgets (resource_type = "llm_cost", unit = "usd_micros").
	{
		Name:            LimitLLMCostUSDPerProjectDay,
		ResourceType:    LimitResourceTypeLLMCost,
		Unit:            LimitUnitUSDMicros,
		ScopeKind:       UsageScopeKindProject,
		WindowKind:      UsageBudgetWindowDay,
		CounterColumn:   UsageBudgetCounterCost,
		RequiresPricing: true,
		Description:     "Maximum estimated LLM cost (in micro-USD) per project per UTC day (0 = unlimited)",
	},
	{
		Name:            LimitLLMCostUSDPerProjectMonth,
		ResourceType:    LimitResourceTypeLLMCost,
		Unit:            LimitUnitUSDMicros,
		ScopeKind:       UsageScopeKindProject,
		WindowKind:      UsageBudgetWindowMonth,
		CounterColumn:   UsageBudgetCounterCost,
		RequiresPricing: true,
		Description:     "Maximum estimated LLM cost (in micro-USD) per project per UTC calendar month (0 = unlimited)",
	},
	{
		Name:            LimitLLMCostUSDPerUserDay,
		ResourceType:    LimitResourceTypeLLMCost,
		Unit:            LimitUnitUSDMicros,
		ScopeKind:       UsageScopeKindUser,
		WindowKind:      UsageBudgetWindowDay,
		CounterColumn:   UsageBudgetCounterCost,
		RequiresPricing: true,
		Description:     "Maximum estimated LLM cost (in micro-USD) per user per UTC day across all projects (0 = unlimited)",
	},
	{
		Name:            LimitLLMCostUSDPerUserMonth,
		ResourceType:    LimitResourceTypeLLMCost,
		Unit:            LimitUnitUSDMicros,
		ScopeKind:       UsageScopeKindUser,
		WindowKind:      UsageBudgetWindowMonth,
		CounterColumn:   UsageBudgetCounterCost,
		RequiresPricing: true,
		Description:     "Maximum estimated LLM cost (in micro-USD) per user per UTC calendar month across all projects (0 = unlimited)",
	},
	{
		Name:            LimitLLMCostUSDPerUserProjectDay,
		ResourceType:    LimitResourceTypeLLMCost,
		Unit:            LimitUnitUSDMicros,
		ScopeKind:       UsageScopeKindUserProject,
		WindowKind:      UsageBudgetWindowDay,
		CounterColumn:   UsageBudgetCounterCost,
		RequiresPricing: true,
		Description:     "Maximum estimated LLM cost (in micro-USD) per user within a project per UTC day (0 = unlimited)",
	},
	{
		Name:            LimitLLMCostUSDPerUserProjectMonth,
		ResourceType:    LimitResourceTypeLLMCost,
		Unit:            LimitUnitUSDMicros,
		ScopeKind:       UsageScopeKindUserProject,
		WindowKind:      UsageBudgetWindowMonth,
		CounterColumn:   UsageBudgetCounterCost,
		RequiresPricing: true,
		Description:     "Maximum estimated LLM cost (in micro-USD) per user within a project per UTC calendar month (0 = unlimited)",
	},
	{
		Name:            LimitLLMCostUSDPerGroupDay,
		ResourceType:    LimitResourceTypeLLMCost,
		Unit:            LimitUnitUSDMicros,
		ScopeKind:       UsageScopeKindGroup,
		WindowKind:      UsageBudgetWindowDay,
		CounterColumn:   UsageBudgetCounterCost,
		PooledGroup:     true,
		RequiresPricing: true,
		Description:     "Maximum pooled estimated LLM cost (in micro-USD) across all effective members of a group per UTC day (0 = unlimited)",
	},
	{
		Name:            LimitLLMCostUSDPerGroupMonth,
		ResourceType:    LimitResourceTypeLLMCost,
		Unit:            LimitUnitUSDMicros,
		ScopeKind:       UsageScopeKindGroup,
		WindowKind:      UsageBudgetWindowMonth,
		CounterColumn:   UsageBudgetCounterCost,
		PooledGroup:     true,
		RequiresPricing: true,
		Description:     "Maximum pooled estimated LLM cost (in micro-USD) across all effective members of a group per UTC calendar month (0 = unlimited)",
	},
}

var usageBudgetLimitSpecByName = func() map[string]UsageBudgetLimitSpec {
	m := make(map[string]UsageBudgetLimitSpec, len(usageBudgetLimitSpecs))
	for _, spec := range usageBudgetLimitSpecs {
		m[spec.Name] = spec
	}
	return m
}()

// AllUsageBudgetLimitSpecs returns a copy of the canonical usage budget limit
// spec table in deterministic order.
func AllUsageBudgetLimitSpecs() []UsageBudgetLimitSpec {
	out := make([]UsageBudgetLimitSpec, len(usageBudgetLimitSpecs))
	copy(out, usageBudgetLimitSpecs)
	return out
}

// UsageBudgetLimitSpecByName looks up a usage budget limit spec by its canonical
// LimitDefinition name.
func UsageBudgetLimitSpecByName(name string) (UsageBudgetLimitSpec, bool) {
	spec, ok := usageBudgetLimitSpecByName[name]
	return spec, ok
}

// IsUsageBudgetResourceType reports whether resourceType is a usage budget
// resource type governed by the spec table ("llm_tokens" or "llm_cost").
func IsUsageBudgetResourceType(resourceType string) bool {
	for _, spec := range usageBudgetLimitSpecs {
		if spec.ResourceType == resourceType {
			return true
		}
	}
	return false
}

// UsageBudgetResourceRequiresPricing reports whether a usage budget resource
// type requires the tokenomics.pricing experiment to be enabled.
func UsageBudgetResourceRequiresPricing(resourceType string) bool {
	for _, spec := range usageBudgetLimitSpecs {
		if spec.ResourceType == resourceType {
			return spec.RequiresPricing
		}
	}
	return false
}

// IsPooledGroupBudgetLimit reports whether name is a pooled user-group usage
// budget limit (either raw-token or USD cost).
func IsPooledGroupBudgetLimit(name string) bool {
	spec, ok := usageBudgetLimitSpecByName[name]
	return ok && spec.PooledGroup
}

// PooledGroupBudgetLimitNames returns all pooled user-group usage budget limit
// names from the spec table in deterministic order.
func PooledGroupBudgetLimitNames() []string {
	out := make([]string, 0, 4)
	for _, spec := range usageBudgetLimitSpecs {
		if spec.PooledGroup {
			out = append(out, spec.Name)
		}
	}
	return out
}

// UsageBudgetLimitSpecsByResourceType returns all specs matching resourceType.
func UsageBudgetLimitSpecsByResourceType(resourceType string) []UsageBudgetLimitSpec {
	out := make([]UsageBudgetLimitSpec, 0, 8)
	for _, spec := range usageBudgetLimitSpecs {
		if spec.ResourceType == resourceType {
			out = append(out, spec)
		}
	}
	return out
}

// UsageBudgetLimitSpecsByScope returns all specs matching scopeKind, optionally
// including cost specs when includeCost is true.
func UsageBudgetLimitSpecsByScope(scopeKind string, includeCost bool) []UsageBudgetLimitSpec {
	out := make([]UsageBudgetLimitSpec, 0, 4)
	for _, spec := range usageBudgetLimitSpecs {
		if spec.ScopeKind != scopeKind {
			continue
		}
		if spec.RequiresPricing && !includeCost {
			continue
		}
		out = append(out, spec)
	}
	return out
}

// UsageBudgetLimitUnit returns the canonical unit ("tokens" or "usd_micros")
// for a usage budget limit name, or "" if name is not in the spec table.
func UsageBudgetLimitUnit(name string) string {
	if spec, ok := usageBudgetLimitSpecByName[name]; ok {
		return spec.Unit
	}
	return ""
}

// UsageEventCountsAsUnpriced is the single Go rule determining whether an
// unpriced usage event must increment cost_unpriced_events (and surface
// partial coverage on USD budgets and null estimates on usage rollups).
//
// An unpriced event counts when it has any summable tokens (including overflow),
// any non-zero call count, any negative token count, inconsistent cache-write
// breakdown (cache_write_1h > cache_write), malformed token status or fields,
// or pricing-classifier malformation.
func UsageEventCountsAsUnpriced(ev *UsageEvent) bool {
	if ev == nil {
		return false
	}
	if ev.Calls != 0 || ev.CostPricingMalformed {
		return true
	}
	var sum int64
	for _, p := range []*int64{ev.Input, ev.Output, ev.CacheRead, ev.CacheWrite} {
		if p == nil {
			continue
		}
		v := *p
		if v < 0 {
			return true
		}
		if v > 0 {
			if sum > math.MaxInt64-v {
				return true
			}
			sum += v
		}
	}
	if sum > 0 {
		return true
	}
	if ev.CacheWrite1h != nil && *ev.CacheWrite1h < 0 {
		return true
	}
	if ev.CacheWrite != nil && ev.CacheWrite1h != nil && *ev.CacheWrite1h > *ev.CacheWrite {
		return true
	}
	if ev.TokenStatus == telemetrycontract.TokenStatusMalformed || len(ev.MalformedFields) > 0 {
		return true
	}
	return false
}
