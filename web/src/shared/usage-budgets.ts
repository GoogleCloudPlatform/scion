/**
 * Copyright 2026 Google LLC
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

/**
 * Shared types and presentation helpers for Tokenomics usage budgets — both
 * raw-token budgets (ptone/scion#9243) and estimated USD cost budgets
 * (ptone/scion#9267). Mirrors pkg/hub/handlers_usage_budgets.go and
 * pkg/hub/handlers_group_usage_budgets.go.
 */

import { formatNumber } from '../utils/format-number.js';
import { formatUsdMicros } from '../utils/usage-format.js';

export type BudgetState = 'ok' | 'warn' | 'exhausted';

export type TokenAction = 'pause_new' | 'suspend_and_pause' | 'notify_only';

export type UnmeasuredHarnessPolicy = 'allow' | 'deny';

export const DEFAULT_TOKEN_ACTION: TokenAction = 'pause_new';

export const BUDGET_UNIT_TOKENS = 'tokens';
export const BUDGET_UNIT_USD_MICROS = 'usd_micros';

export const RESOURCE_TYPE_LLM_TOKENS = 'llm_tokens';
export const RESOURCE_TYPE_LLM_COST = 'llm_cost';

/** Maximum signed int64 value in micro-USD ($9,223,372,036,854.775807). */
export const MAX_INT64_MICROS = 9_223_372_036_854_775_807n;

/** Bitmask constants matching pkg/store/usage_budget.go. */
export const USAGE_BUDGET_THRESHOLD_BIT_50 = 1 << 0;
export const USAGE_BUDGET_THRESHOLD_BIT_80 = 1 << 1;
export const USAGE_BUDGET_THRESHOLD_BIT_100 = 1 << 2;

export const POOLED_GROUP_LIMIT_NAMES = new Set([
  'llm_tokens_per_group_day',
  'llm_tokens_per_group_month',
  'llm_cost_usd_per_group_day',
  'llm_cost_usd_per_group_month',
]);

export function isPooledGroupLimit(limitName: string): boolean {
  return POOLED_GROUP_LIMIT_NAMES.has(limitName);
}

export function isLLMTokensResourceType(resourceType: string): boolean {
  return resourceType === RESOURCE_TYPE_LLM_TOKENS;
}

export function isLLMCostResourceType(resourceType: string): boolean {
  return resourceType === RESOURCE_TYPE_LLM_COST;
}

export function isBudgetResourceType(resourceType: string): boolean {
  return isLLMTokensResourceType(resourceType) || isLLMCostResourceType(resourceType);
}

export function isUsdMicrosUnit(unit: string | null | undefined): boolean {
  return unit === BUDGET_UNIT_USD_MICROS;
}

export function isUsdBudget(budget: Pick<UsageBudgetEntry, 'unit' | 'limit_name'>): boolean {
  if (budget.unit !== undefined && budget.unit !== '') {
    return isUsdMicrosUnit(budget.unit);
  }
  return budget.limit_name.startsWith('llm_cost_');
}

export interface UsageScopeRef {
  kind: string;
  id: string;
}

export interface UsageBudgetEntry {
  id?: string;
  limit_definition_id: string;
  limit_name: string;
  unit?: string;
  scope_kind: string;
  scope_id: string;
  project_scope_id?: string;
  window_start_utc: string;
  window_end_utc: string;
  cap: number | null;
  token_action: string;
  consumed: number;
  coverage?: string;
  unpriced_events?: number;
  unpriced_tokens?: number;
  unmetered_events?: number;
  saturated?: boolean;
  state: string;
  thresholds_notified: number;
  override_until: string | null;
  state_version: number;
  as_of: string;
}

export interface UsageBudgetsResponse {
  scope: UsageScopeRef;
  as_of: string;
  budgets: UsageBudgetEntry[];
}

export interface GroupBudgetMemberView {
  user_id: string;
  email?: string;
  display_name?: string;
  tokens_summable: number;
  calls: number;
  events: number;
  cost_usd_micros?: number | null;
  cost_unpriced_events?: number;
  unmetered_events?: number;
}

export interface GroupBudgetItem extends UsageBudgetEntry {
  non_additive: boolean;
  members?: GroupBudgetMemberView[];
}

export interface GroupUsageBudgetsResponse {
  scope: UsageScopeRef;
  group_name?: string;
  non_additive: boolean;
  as_of: string;
  budgets: GroupBudgetItem[];
}

export interface OverrideBudgetPayload {
  override_until: string | null;
  state_version: number;
  reason?: string;
}

export type BudgetBadgeVariant = 'success' | 'warning' | 'danger' | 'neutral';

export function budgetStateDisplay(state: string): {
  variant: BudgetBadgeVariant;
  label: string;
} {
  switch (state) {
    case 'ok':
      return { variant: 'success', label: 'OK' };
    case 'warn':
      return { variant: 'warning', label: 'Warning' };
    case 'exhausted':
      return { variant: 'danger', label: 'Exhausted' };
    default:
      return { variant: 'neutral', label: state || 'Unknown' };
  }
}

export function tokenActionLabel(action: string | null | undefined): string {
  switch (action || DEFAULT_TOKEN_ACTION) {
    case 'pause_new':
      return 'Pause new launches';
    case 'suspend_and_pause':
      return 'Suspend & pause';
    case 'notify_only':
      return 'Notify only';
    default:
      return action || DEFAULT_TOKEN_ACTION;
  }
}

export function tokenActionBadgeVariant(
  action: string | null | undefined
): 'primary' | 'danger' | 'neutral' {
  switch (action || DEFAULT_TOKEN_ACTION) {
    case 'suspend_and_pause':
      return 'danger';
    case 'notify_only':
      return 'neutral';
    case 'pause_new':
    default:
      return 'primary';
  }
}

export function formatLimitDisplayName(limitName: string): string {
  switch (limitName) {
    case 'llm_tokens_per_project_day':
      return 'Project Daily Budget';
    case 'llm_tokens_per_project_month':
      return 'Project Monthly Budget';
    case 'llm_tokens_per_user_day':
      return 'User Daily Budget';
    case 'llm_tokens_per_user_month':
      return 'User Monthly Budget';
    case 'llm_tokens_per_user_project_day':
      return 'Per-Project User Daily Budget';
    case 'llm_tokens_per_user_project_month':
      return 'Per-Project User Monthly Budget';
    case 'llm_tokens_per_group_day':
      return 'Group Pool Daily Budget';
    case 'llm_tokens_per_group_month':
      return 'Group Pool Monthly Budget';
    case 'llm_cost_usd_per_project_day':
      return 'Project Daily Cost Budget (Est.)';
    case 'llm_cost_usd_per_project_month':
      return 'Project Monthly Cost Budget (Est.)';
    case 'llm_cost_usd_per_user_day':
      return 'User Daily Cost Budget (Est.)';
    case 'llm_cost_usd_per_user_month':
      return 'User Monthly Cost Budget (Est.)';
    case 'llm_cost_usd_per_user_project_day':
      return 'Per-Project User Daily Cost Budget (Est.)';
    case 'llm_cost_usd_per_user_project_month':
      return 'Per-Project User Monthly Cost Budget (Est.)';
    case 'llm_cost_usd_per_group_day':
      return 'Group Pool Daily Cost Budget (Est.)';
    case 'llm_cost_usd_per_group_month':
      return 'Group Pool Monthly Cost Budget (Est.)';
    default:
      return limitName;
  }
}

export function formatTokenAmount(tokens: number): string {
  if (!Number.isFinite(tokens)) return '0';
  const abs = Math.abs(tokens);
  if (abs >= 999_995_000) {
    return `${(tokens / 1_000_000_000).toFixed(2).replace(/\.?0+$/, '')}B`;
  }
  if (abs >= 999_950) {
    return `${(tokens / 1_000_000).toFixed(2).replace(/\.?0+$/, '')}M`;
  }
  if (abs >= 1_000) {
    return `${(tokens / 1_000).toFixed(1).replace(/\.0$/, '')}K`;
  }
  return formatNumber(tokens);
}

export function formatTokenExact(tokens: number): string {
  if (!Number.isFinite(tokens)) return '0';
  return formatNumber(tokens);
}

/**
 * Format an exact integer micro-USD value as a canonical USD decimal string
 * without floating-point arithmetic (e.g. 25_000_000 -> "25", 12_500_000 -> "12.5",
 * 1_234_567 -> "1.234567", 0 -> "0"). Used to populate USD text inputs.
 */
export function formatMicrosToUsdInput(micros: number | bigint): string {
  const bi =
    typeof micros === 'bigint' ? micros : Number.isFinite(micros) ? BigInt(Math.trunc(micros)) : 0n;
  if (bi === 0n) return '0';
  const negative = bi < 0n;
  const abs = negative ? -bi : bi;
  const whole = abs / 1_000_000n;
  const frac = abs % 1_000_000n;
  const sign = negative ? '-' : '';
  if (frac === 0n) {
    return `${sign}${whole.toString()}`;
  }
  const fracStr = frac.toString().padStart(6, '0').replace(/0+$/, '');
  return `${sign}${whole.toString()}.${fracStr}`;
}

export type ParseUsdToMicrosResult = { ok: true; micros: bigint } | { ok: false; error: string };

/**
 * Parse a non-negative USD decimal string into exact integer micro-USD using
 * string + BigInt arithmetic only (no floating-point conversion or rounding).
 *
 * Rules:
 * - Rejects empty/whitespace-only input.
 * - Rejects negative numbers, currency symbols, commas, scientific notation,
 *   and non-digit characters.
 * - Rejects more than 6 fractional digits (never rounds).
 * - Rejects values exceeding MAX_INT64_MICROS ($9,223,372,036,854.775807).
 */
export function parseUsdToMicros(raw: string): ParseUsdToMicrosResult {
  const trimmed = raw.trim();
  if (trimmed === '') {
    return { ok: false, error: 'USD amount is required (use 0 for unlimited).' };
  }
  if (trimmed.startsWith('-')) {
    return { ok: false, error: 'USD amount cannot be negative.' };
  }
  if (!/^\d+(?:\.\d*)?$|^\.\d+$/.test(trimmed)) {
    return {
      ok: false,
      error: 'Enter a valid non-negative decimal USD amount (e.g. 25 or 12.50).',
    };
  }
  const dotIdx = trimmed.indexOf('.');
  const wholePart = dotIdx === -1 ? trimmed : trimmed.slice(0, dotIdx) || '0';
  const fracPart = dotIdx === -1 ? '' : trimmed.slice(dotIdx + 1);
  if (fracPart.length > 6) {
    return {
      ok: false,
      error: 'At most 6 decimal places are supported (micro-USD precision); do not round.',
    };
  }
  const paddedFrac = fracPart.padEnd(6, '0');
  const micros = BigInt(wholePart) * 1_000_000n + BigInt(paddedFrac);
  if (micros > MAX_INT64_MICROS) {
    return {
      ok: false,
      error:
        'USD amount exceeds the maximum supported 64-bit integer limit ($9,223,372,036,854.775807).',
    };
  }
  return { ok: true, micros };
}

/**
 * Format a budget amount (consumed or cap) according to its unit.
 * - `usd_micros`: delegates to decimal-safe `formatUsdMicros` (BigInt).
 * - `tokens` (or omitted): delegates to `formatTokenAmount`.
 * When `partial` is true, prefixes with "≥ " to indicate a lower bound.
 * When `saturated` is true, appends "+".
 */
export function formatBudgetAmount(
  value: number,
  unit?: string,
  options?: { saturated?: boolean; partial?: boolean }
): string {
  const sat = Boolean(options?.saturated);
  const partial = Boolean(options?.partial);
  if (isUsdMicrosUnit(unit)) {
    const formatted = formatUsdMicros(value, { saturated: sat });
    return partial ? `≥ ${formatted}` : formatted;
  }
  const formatted = `${formatTokenAmount(value)}${sat ? '+' : ''}`;
  return partial ? `≥ ${formatted}` : formatted;
}

/**
 * Format an exact tooltip value for a budget amount according to its unit.
 */
export function formatBudgetExact(
  value: number,
  unit?: string,
  options?: { saturated?: boolean }
): string {
  const sat = options?.saturated ? '+' : '';
  if (isUsdMicrosUnit(unit)) {
    return `$${formatMicrosToUsdInput(value)}${sat} (${formatNumber(value)} µUSD, Est.)`;
  }
  return `${formatTokenExact(value)}${sat} tokens`;
}

/**
 * Decode `thresholds_notified` bitmask into human-readable percentage labels.
 */
export function formatNotifiedThresholds(mask: number): string[] {
  if (!Number.isFinite(mask) || mask <= 0) return [];
  const labels: string[] = [];
  if (mask & USAGE_BUDGET_THRESHOLD_BIT_50) labels.push('50%');
  if (mask & USAGE_BUDGET_THRESHOLD_BIT_80) labels.push('80%');
  if (mask & USAGE_BUDGET_THRESHOLD_BIT_100) labels.push('100%');
  return labels;
}

/**
 * Build an honest human-readable explanation for partial cost budget coverage.
 * Returns null when coverage is not partial.
 */
export function formatBudgetCoverageDetail(
  budget: Pick<
    UsageBudgetEntry,
    'coverage' | 'unpriced_events' | 'unpriced_tokens' | 'unmetered_events'
  >
): string | null {
  if (budget.coverage !== 'partial') return null;
  const parts: string[] = [];
  const unpricedEvents = budget.unpriced_events ?? 0;
  const unpricedTokens = budget.unpriced_tokens ?? 0;
  const unmeteredEvents = budget.unmetered_events ?? 0;

  if (unpricedEvents > 0 && unpricedTokens > 0) {
    parts.push(
      `${formatNumber(unpricedEvents)} unpriced event${unpricedEvents === 1 ? '' : 's'} (${formatNumber(unpricedTokens)} token${unpricedTokens === 1 ? '' : 's'})`
    );
  } else if (unpricedEvents > 0) {
    parts.push(`${formatNumber(unpricedEvents)} unpriced event${unpricedEvents === 1 ? '' : 's'}`);
  } else if (unpricedTokens > 0) {
    parts.push(`${formatNumber(unpricedTokens)} unpriced token${unpricedTokens === 1 ? '' : 's'}`);
  }

  if (unmeteredEvents > 0) {
    parts.push(
      `${formatNumber(unmeteredEvents)} unmetered event${unmeteredEvents === 1 ? '' : 's'}`
    );
  }

  if (parts.length === 0) {
    return 'Partial coverage: estimated spend is a lower bound; some events in this window were not priced.';
  }
  return `Partial coverage: estimated spend is a lower bound — excludes ${parts.join(' and ')}.`;
}

/**
 * Return true when a USD budget has active unmeasured-deny enforcement.
 * Mirrors the Hub evaluator (`TokenBudgetEvaluator` in
 * `pkg/hub/token_budget_evaluator.go` and `pkg/hub/token_budget_admission.go`),
 * which sets `HasUnpricedCostBudget` only when ALL of the following hold:
 * 1. The budget is a USD cost budget (`usd_micros`),
 * 2. The project's saved `usage.unmeasured_policy` is `"deny"`,
 * 3. The budget has a finite positive cap (`cap !== null && cap > 0`; unlimited
 *    caps are skipped by `evaluateSpecWithSum`),
 * 4. The breach action is blocking (`token_action !== "notify_only"`),
 * 5. No active override is in effect (`!isOverrideActive(budget)`), and
 * 6. The current window has unpriced metered events (`unpriced_events > 0`;
 *    unmetered events alone warn only per contract C4 v6).
 */
export function isBudgetUnmeasuredDenyActive(
  budget: Pick<
    UsageBudgetEntry,
    'unit' | 'limit_name' | 'cap' | 'unpriced_events' | 'token_action' | 'override_until' | 'as_of'
  >,
  unmeasuredPolicy?: string
): boolean {
  if (!isUsdBudget(budget)) return false;
  if (unmeasuredPolicy !== 'deny') return false;
  if (budget.cap === null || budget.cap <= 0) return false;
  if ((budget.token_action || DEFAULT_TOKEN_ACTION) === 'notify_only') return false;
  if (isOverrideActive(budget)) return false;
  return (budget.unpriced_events ?? 0) > 0;
}

export function budgetUsagePercent(consumed: number, cap: number | null): number | null {
  if (cap === null || cap <= 0) return null;
  return Math.min(100, Math.max(0, Math.round((consumed / cap) * 100)));
}

export function isOverrideActive(
  budget: Pick<UsageBudgetEntry, 'override_until' | 'as_of'>
): boolean {
  if (!budget.override_until) return false;
  const untilMs = Date.parse(budget.override_until);
  if (Number.isNaN(untilMs)) return false;
  const refMs = budget.as_of ? Date.parse(budget.as_of) : Date.now();
  return untilMs > (Number.isNaN(refMs) ? Date.now() : refMs);
}

export function formatUtcTimestamp(iso: string | null | undefined): string {
  if (!iso) return '—';
  const ms = Date.parse(iso);
  if (Number.isNaN(ms)) return iso;
  const d = new Date(ms);
  const yyyy = d.getUTCFullYear();
  const mm = String(d.getUTCMonth() + 1).padStart(2, '0');
  const dd = String(d.getUTCDate()).padStart(2, '0');
  const hh = String(d.getUTCHours()).padStart(2, '0');
  const min = String(d.getUTCMinutes()).padStart(2, '0');
  return `${yyyy}-${mm}-${dd} ${hh}:${min} UTC`;
}
