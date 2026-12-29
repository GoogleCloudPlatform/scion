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
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
)

// UsageBudgetWindowKind identifies the UTC window duration for a usage budget limit.
type UsageBudgetWindowKind string

const (
	UsageBudgetWindowDay   UsageBudgetWindowKind = "day"
	UsageBudgetWindowWeek  UsageBudgetWindowKind = "week"
	UsageBudgetWindowMonth UsageBudgetWindowKind = "month"
)

// UsageBudgetCounterMetric identifies which daily counter column feeds a usage budget limit.
type UsageBudgetCounterMetric string

const (
	UsageBudgetCounterTokens      UsageBudgetCounterMetric = "tokens_summable"
	UsageBudgetCounterCost        UsageBudgetCounterMetric = "cost_usd_nanos"
	UsageBudgetCounterQuotaMillis UsageBudgetCounterMetric = "quota_millis"
)

// UsageBudgetLimitSpec is the single source of truth mapping a seeded usage
// budget LimitDefinition name to its resource type, unit, scope shape, window,
// and daily counter column (Tokenomics P9.2b, contract C4).
type UsageBudgetLimitSpec struct {
	Name                      string
	ResourceType              string
	Unit                      string
	ScopeKind                 string
	WindowKind                UsageBudgetWindowKind
	CounterColumn             UsageBudgetCounterMetric
	PooledGroup               bool
	RequiresPricing           bool
	RequiresOperationalQuotas bool
	Description               string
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
		Name:                      LimitLLMTokensPerProjectWeek,
		ResourceType:              LimitResourceTypeLLMTokens,
		Unit:                      LimitUnitTokens,
		ScopeKind:                 UsageScopeKindProject,
		WindowKind:                UsageBudgetWindowWeek,
		CounterColumn:             UsageBudgetCounterTokens,
		RequiresOperationalQuotas: true,
		Description:               "Maximum LLM tokens per project per UTC week (0 = unlimited)",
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
		Name:                      LimitLLMTokensPerUserWeek,
		ResourceType:              LimitResourceTypeLLMTokens,
		Unit:                      LimitUnitTokens,
		ScopeKind:                 UsageScopeKindUser,
		WindowKind:                UsageBudgetWindowWeek,
		CounterColumn:             UsageBudgetCounterTokens,
		RequiresOperationalQuotas: true,
		Description:               "Maximum LLM tokens per user per UTC week across all projects (0 = unlimited)",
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
		Name:                      LimitLLMTokensPerUserProjectWeek,
		ResourceType:              LimitResourceTypeLLMTokens,
		Unit:                      LimitUnitTokens,
		ScopeKind:                 UsageScopeKindUserProject,
		WindowKind:                UsageBudgetWindowWeek,
		CounterColumn:             UsageBudgetCounterTokens,
		RequiresOperationalQuotas: true,
		Description:               "Maximum LLM tokens per user within a project per UTC week (0 = unlimited)",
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
		Name:                      LimitLLMTokensPerGroupWeek,
		ResourceType:              LimitResourceTypeLLMTokens,
		Unit:                      LimitUnitTokens,
		ScopeKind:                 UsageScopeKindGroup,
		WindowKind:                UsageBudgetWindowWeek,
		CounterColumn:             UsageBudgetCounterTokens,
		PooledGroup:               true,
		RequiresOperationalQuotas: true,
		Description:               "Maximum pooled LLM tokens across all effective members of a group per UTC week (0 = unlimited)",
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
		Name:                      LimitLLMCostUSDPerProjectWeek,
		ResourceType:              LimitResourceTypeLLMCost,
		Unit:                      LimitUnitUSDMicros,
		ScopeKind:                 UsageScopeKindProject,
		WindowKind:                UsageBudgetWindowWeek,
		CounterColumn:             UsageBudgetCounterCost,
		RequiresPricing:           true,
		RequiresOperationalQuotas: true,
		Description:               "Maximum estimated LLM cost (in micro-USD) per project per UTC week (0 = unlimited)",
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
		Name:                      LimitLLMCostUSDPerUserWeek,
		ResourceType:              LimitResourceTypeLLMCost,
		Unit:                      LimitUnitUSDMicros,
		ScopeKind:                 UsageScopeKindUser,
		WindowKind:                UsageBudgetWindowWeek,
		CounterColumn:             UsageBudgetCounterCost,
		RequiresPricing:           true,
		RequiresOperationalQuotas: true,
		Description:               "Maximum estimated LLM cost (in micro-USD) per user per UTC week across all projects (0 = unlimited)",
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
		Name:                      LimitLLMCostUSDPerUserProjectWeek,
		ResourceType:              LimitResourceTypeLLMCost,
		Unit:                      LimitUnitUSDMicros,
		ScopeKind:                 UsageScopeKindUserProject,
		WindowKind:                UsageBudgetWindowWeek,
		CounterColumn:             UsageBudgetCounterCost,
		RequiresPricing:           true,
		RequiresOperationalQuotas: true,
		Description:               "Maximum estimated LLM cost (in micro-USD) per user within a project per UTC week (0 = unlimited)",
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
		Name:                      LimitLLMCostUSDPerGroupWeek,
		ResourceType:              LimitResourceTypeLLMCost,
		Unit:                      LimitUnitUSDMicros,
		ScopeKind:                 UsageScopeKindGroup,
		WindowKind:                UsageBudgetWindowWeek,
		CounterColumn:             UsageBudgetCounterCost,
		PooledGroup:               true,
		RequiresPricing:           true,
		RequiresOperationalQuotas: true,
		Description:               "Maximum pooled estimated LLM cost (in micro-USD) across all effective members of a group per UTC week (0 = unlimited)",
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

	// Operational weighted quotas (resource_type = "llm_units", unit = "quota_millis").
	{
		Name:                      LimitLLMUnitsPerAgentDay,
		ResourceType:              LimitResourceTypeLLMUnits,
		Unit:                      LimitUnitQuotaMillis,
		ScopeKind:                 UsageScopeKindAgent,
		WindowKind:                UsageBudgetWindowDay,
		CounterColumn:             UsageBudgetCounterQuotaMillis,
		RequiresOperationalQuotas: true,
		Description:               "Maximum weighted LLM quota units (in thousandths of a unit) per agent per UTC day (0 = unlimited)",
	},
	{
		Name:                      LimitLLMUnitsPerAgentWeek,
		ResourceType:              LimitResourceTypeLLMUnits,
		Unit:                      LimitUnitQuotaMillis,
		ScopeKind:                 UsageScopeKindAgent,
		WindowKind:                UsageBudgetWindowWeek,
		CounterColumn:             UsageBudgetCounterQuotaMillis,
		RequiresOperationalQuotas: true,
		Description:               "Maximum weighted LLM quota units (in thousandths of a unit) per agent per UTC week (0 = unlimited)",
	},
	{
		Name:                      LimitLLMUnitsPerAgentMonth,
		ResourceType:              LimitResourceTypeLLMUnits,
		Unit:                      LimitUnitQuotaMillis,
		ScopeKind:                 UsageScopeKindAgent,
		WindowKind:                UsageBudgetWindowMonth,
		CounterColumn:             UsageBudgetCounterQuotaMillis,
		RequiresOperationalQuotas: true,
		Description:               "Maximum weighted LLM quota units (in thousandths of a unit) per agent per UTC calendar month (0 = unlimited)",
	},
	{
		Name:                      LimitLLMUnitsPerUserDay,
		ResourceType:              LimitResourceTypeLLMUnits,
		Unit:                      LimitUnitQuotaMillis,
		ScopeKind:                 UsageScopeKindUser,
		WindowKind:                UsageBudgetWindowDay,
		CounterColumn:             UsageBudgetCounterQuotaMillis,
		RequiresOperationalQuotas: true,
		Description:               "Maximum weighted LLM quota units (in thousandths of a unit) per user per UTC day across all projects (0 = unlimited)",
	},
	{
		Name:                      LimitLLMUnitsPerUserWeek,
		ResourceType:              LimitResourceTypeLLMUnits,
		Unit:                      LimitUnitQuotaMillis,
		ScopeKind:                 UsageScopeKindUser,
		WindowKind:                UsageBudgetWindowWeek,
		CounterColumn:             UsageBudgetCounterQuotaMillis,
		RequiresOperationalQuotas: true,
		Description:               "Maximum weighted LLM quota units (in thousandths of a unit) per user per UTC week across all projects (0 = unlimited)",
	},
	{
		Name:                      LimitLLMUnitsPerUserMonth,
		ResourceType:              LimitResourceTypeLLMUnits,
		Unit:                      LimitUnitQuotaMillis,
		ScopeKind:                 UsageScopeKindUser,
		WindowKind:                UsageBudgetWindowMonth,
		CounterColumn:             UsageBudgetCounterQuotaMillis,
		RequiresOperationalQuotas: true,
		Description:               "Maximum weighted LLM quota units (in thousandths of a unit) per user per UTC calendar month across all projects (0 = unlimited)",
	},
	{
		Name:                      LimitLLMUnitsPerUserProjectDay,
		ResourceType:              LimitResourceTypeLLMUnits,
		Unit:                      LimitUnitQuotaMillis,
		ScopeKind:                 UsageScopeKindUserProject,
		WindowKind:                UsageBudgetWindowDay,
		CounterColumn:             UsageBudgetCounterQuotaMillis,
		RequiresOperationalQuotas: true,
		Description:               "Maximum weighted LLM quota units (in thousandths of a unit) per user within a project per UTC day (0 = unlimited)",
	},
	{
		Name:                      LimitLLMUnitsPerUserProjectWeek,
		ResourceType:              LimitResourceTypeLLMUnits,
		Unit:                      LimitUnitQuotaMillis,
		ScopeKind:                 UsageScopeKindUserProject,
		WindowKind:                UsageBudgetWindowWeek,
		CounterColumn:             UsageBudgetCounterQuotaMillis,
		RequiresOperationalQuotas: true,
		Description:               "Maximum weighted LLM quota units (in thousandths of a unit) per user within a project per UTC week (0 = unlimited)",
	},
	{
		Name:                      LimitLLMUnitsPerUserProjectMonth,
		ResourceType:              LimitResourceTypeLLMUnits,
		Unit:                      LimitUnitQuotaMillis,
		ScopeKind:                 UsageScopeKindUserProject,
		WindowKind:                UsageBudgetWindowMonth,
		CounterColumn:             UsageBudgetCounterQuotaMillis,
		RequiresOperationalQuotas: true,
		Description:               "Maximum weighted LLM quota units (in thousandths of a unit) per user within a project per UTC calendar month (0 = unlimited)",
	},
	{
		Name:                      LimitLLMUnitsPerProjectDay,
		ResourceType:              LimitResourceTypeLLMUnits,
		Unit:                      LimitUnitQuotaMillis,
		ScopeKind:                 UsageScopeKindProject,
		WindowKind:                UsageBudgetWindowDay,
		CounterColumn:             UsageBudgetCounterQuotaMillis,
		RequiresOperationalQuotas: true,
		Description:               "Maximum weighted LLM quota units (in thousandths of a unit) per project per UTC day (0 = unlimited)",
	},
	{
		Name:                      LimitLLMUnitsPerProjectWeek,
		ResourceType:              LimitResourceTypeLLMUnits,
		Unit:                      LimitUnitQuotaMillis,
		ScopeKind:                 UsageScopeKindProject,
		WindowKind:                UsageBudgetWindowWeek,
		CounterColumn:             UsageBudgetCounterQuotaMillis,
		RequiresOperationalQuotas: true,
		Description:               "Maximum weighted LLM quota units (in thousandths of a unit) per project per UTC week (0 = unlimited)",
	},
	{
		Name:                      LimitLLMUnitsPerProjectMonth,
		ResourceType:              LimitResourceTypeLLMUnits,
		Unit:                      LimitUnitQuotaMillis,
		ScopeKind:                 UsageScopeKindProject,
		WindowKind:                UsageBudgetWindowMonth,
		CounterColumn:             UsageBudgetCounterQuotaMillis,
		RequiresOperationalQuotas: true,
		Description:               "Maximum weighted LLM quota units (in thousandths of a unit) per project per UTC calendar month (0 = unlimited)",
	},
	{
		Name:                      LimitLLMUnitsPerGroupDay,
		ResourceType:              LimitResourceTypeLLMUnits,
		Unit:                      LimitUnitQuotaMillis,
		ScopeKind:                 UsageScopeKindGroup,
		WindowKind:                UsageBudgetWindowDay,
		CounterColumn:             UsageBudgetCounterQuotaMillis,
		PooledGroup:               false, // Kept false so weighted pools stay independent of legacy raw/USD group seeding.
		RequiresOperationalQuotas: true,
		Description:               "Maximum pooled weighted LLM quota units (in thousandths of a unit) across all effective members of a group per UTC day (0 = unlimited)",
	},
	{
		Name:                      LimitLLMUnitsPerGroupWeek,
		ResourceType:              LimitResourceTypeLLMUnits,
		Unit:                      LimitUnitQuotaMillis,
		ScopeKind:                 UsageScopeKindGroup,
		WindowKind:                UsageBudgetWindowWeek,
		CounterColumn:             UsageBudgetCounterQuotaMillis,
		PooledGroup:               false, // Kept false so weighted pools stay independent of legacy raw/USD group seeding.
		RequiresOperationalQuotas: true,
		Description:               "Maximum pooled weighted LLM quota units (in thousandths of a unit) across all effective members of a group per UTC week (0 = unlimited)",
	},
	{
		Name:                      LimitLLMUnitsPerGroupMonth,
		ResourceType:              LimitResourceTypeLLMUnits,
		Unit:                      LimitUnitQuotaMillis,
		ScopeKind:                 UsageScopeKindGroup,
		WindowKind:                UsageBudgetWindowMonth,
		CounterColumn:             UsageBudgetCounterQuotaMillis,
		PooledGroup:               false, // Kept false so weighted pools stay independent of legacy raw/USD group seeding.
		RequiresOperationalQuotas: true,
		Description:               "Maximum pooled weighted LLM quota units (in thousandths of a unit) across all effective members of a group per UTC calendar month (0 = unlimited)",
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

// UsageBudgetResourceRequiresOperationalQuotas reports whether an entire usage
// budget resource type requires the tokenomics.operational_quotas experiment
// (true only for llm_units; individual weekly raw-token and USD specs carry
// spec.RequiresOperationalQuotas independently).
func UsageBudgetResourceRequiresOperationalQuotas(resourceType string) bool {
	return resourceType == LimitResourceTypeLLMUnits
}

// IsPooledGroupBudgetLimit reports whether name is a legacy pooled user-group
// usage budget limit (raw-token or USD cost, including weekly siblings).
// Weighted operational quota pools (llm_units) are intentionally excluded; use
// IsWeightedPooledGroupBudgetLimit for them.
func IsPooledGroupBudgetLimit(name string) bool {
	spec, ok := usageBudgetLimitSpecByName[name]
	return ok && spec.PooledGroup && spec.ResourceType != LimitResourceTypeLLMUnits
}

// PooledGroupBudgetLimitNames returns all legacy raw-token and USD pooled
// user-group usage budget limit names from the spec table in deterministic
// order. Weighted operational quota pools (llm_units) are intentionally
// excluded so they never leak into legacy raw/USD seeding; use
// WeightedPooledGroupBudgetLimitNames for weighted team pools.
func PooledGroupBudgetLimitNames() []string {
	out := make([]string, 0, 6)
	for _, spec := range usageBudgetLimitSpecs {
		if spec.PooledGroup && spec.ResourceType != LimitResourceTypeLLMUnits {
			out = append(out, spec.Name)
		}
	}
	return out
}

// IsWeightedPooledGroupBudgetLimit reports whether name is a weighted
// operational quota pooled user-group limit (e.g. llm_units_per_group_week).
func IsWeightedPooledGroupBudgetLimit(name string) bool {
	spec, ok := usageBudgetLimitSpecByName[name]
	return ok && spec.ScopeKind == UsageScopeKindGroup && spec.ResourceType == LimitResourceTypeLLMUnits
}

// WeightedPooledGroupBudgetLimitNames returns all weighted operational quota
// pooled user-group limit names from the spec table in deterministic order.
func WeightedPooledGroupBudgetLimitNames() []string {
	out := make([]string, 0, 3)
	for _, spec := range usageBudgetLimitSpecs {
		if spec.ScopeKind == UsageScopeKindGroup && spec.ResourceType == LimitResourceTypeLLMUnits {
			out = append(out, spec.Name)
		}
	}
	return out
}

// UsageBudgetLimitSpecsByResourceType returns all baseline specs matching
// resourceType. For non-llm_units resource types (llm_tokens, llm_cost),
// operational-quota-gated specs (weekly siblings) are excluded so callers
// running with tokenomics.operational_quotas off remain unaffected; use
// UsageBudgetLimitSpecsByResourceTypeFiltered when operational quotas are active.
func UsageBudgetLimitSpecsByResourceType(resourceType string) []UsageBudgetLimitSpec {
	return UsageBudgetLimitSpecsByResourceTypeFiltered(resourceType, resourceType == LimitResourceTypeLLMUnits)
}

// UsageBudgetLimitSpecsByResourceTypeFiltered returns all specs matching
// resourceType, optionally including RequiresOperationalQuotas specs.
func UsageBudgetLimitSpecsByResourceTypeFiltered(resourceType string, includeOperationalQuotas bool) []UsageBudgetLimitSpec {
	out := make([]UsageBudgetLimitSpec, 0, 12)
	for _, spec := range usageBudgetLimitSpecs {
		if spec.ResourceType != resourceType {
			continue
		}
		if spec.RequiresOperationalQuotas && !includeOperationalQuotas {
			continue
		}
		out = append(out, spec)
	}
	return out
}

// UsageBudgetLimitSpecsByScope returns all specs matching scopeKind, optionally
// including cost specs when includeCost is true. Operational quota specs
// (RequiresOperationalQuotas) are excluded so callers that have not opted into
// tokenomics.operational_quotas remain unaffected; use
// UsageBudgetLimitSpecsByScopeFiltered when operational quotas may be active.
func UsageBudgetLimitSpecsByScope(scopeKind string, includeCost bool) []UsageBudgetLimitSpec {
	return UsageBudgetLimitSpecsByScopeFiltered(scopeKind, includeCost, false)
}

// UsageBudgetLimitSpecsByScopeFiltered returns all specs matching scopeKind,
// independently filtering pricing-gated and operational-quota-gated specs.
func UsageBudgetLimitSpecsByScopeFiltered(scopeKind string, includeCost, includeOperationalQuotas bool) []UsageBudgetLimitSpec {
	out := make([]UsageBudgetLimitSpec, 0, 5)
	for _, spec := range usageBudgetLimitSpecs {
		if spec.ScopeKind != scopeKind {
			continue
		}
		if spec.RequiresPricing && !includeCost {
			continue
		}
		if spec.RequiresOperationalQuotas && !includeOperationalQuotas {
			continue
		}
		out = append(out, spec)
	}
	return out
}

// UTCDayWindow returns the half-open UTC day [start, end) containing ts.
func UTCDayWindow(ts time.Time) (start, end time.Time) {
	u := ts.UTC()
	start = time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC)
	return start, start.AddDate(0, 0, 1)
}

// UTCWeekWindow returns the half-open UTC week [start, end) containing ts,
// anchored at Monday 00:00:00 UTC through the following Monday 00:00:00 UTC.
func UTCWeekWindow(ts time.Time) (start, end time.Time) {
	u := ts.UTC()
	daysSinceMonday := (int(u.Weekday()) + 6) % 7
	start = time.Date(u.Year(), u.Month(), u.Day()-daysSinceMonday, 0, 0, 0, 0, time.UTC)
	return start, start.AddDate(0, 0, 7)
}

// UTCMonthWindow returns the half-open UTC calendar month [start, end) containing ts.
func UTCMonthWindow(ts time.Time) (start, end time.Time) {
	u := ts.UTC()
	start = time.Date(u.Year(), u.Month(), 1, 0, 0, 0, 0, time.UTC)
	return start, start.AddDate(0, 1, 0)
}

// ResolveUsageBudgetWindow resolves the half-open UTC window [start, end) for
// kind at ts. Returns ok=false for unrecognized window kinds rather than
// falling back silently.
func ResolveUsageBudgetWindow(kind UsageBudgetWindowKind, ts time.Time) (start, end time.Time, ok bool) {
	switch kind {
	case UsageBudgetWindowDay:
		start, end = UTCDayWindow(ts)
		return start, end, true
	case UsageBudgetWindowWeek:
		start, end = UTCWeekWindow(ts)
		return start, end, true
	case UsageBudgetWindowMonth:
		start, end = UTCMonthWindow(ts)
		return start, end, true
	default:
		return time.Time{}, time.Time{}, false
	}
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
	for _, p := range []*int64{ev.Input, ev.Output, ev.CacheRead, ev.CacheWrite} {
		if p != nil && *p < 0 {
			return true
		}
	}
	if sum, overflow := telemetrycontract.SumNonNegativeTokens(ev.Input, ev.Output, ev.CacheRead, ev.CacheWrite); overflow || sum > 0 {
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
