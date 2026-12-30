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

export type TokenAction = 'pause_new' | 'suspend_and_pause' | 'stop_and_pause' | 'notify_only';

export type UnmeasuredHarnessPolicy = 'allow' | 'deny';

export const DEFAULT_TOKEN_ACTION: TokenAction = 'pause_new';

export function isBlockingTokenAction(action: string | null | undefined): boolean {
  const normalized = action || DEFAULT_TOKEN_ACTION;
  return (
    normalized === 'pause_new' ||
    normalized === 'suspend_and_pause' ||
    normalized === 'stop_and_pause'
  );
}

export const BUDGET_UNIT_TOKENS = 'tokens';
export const BUDGET_UNIT_USD_MICROS = 'usd_micros';
export const BUDGET_UNIT_QUOTA_MILLIS = 'quota_millis';

export const RESOURCE_TYPE_LLM_TOKENS = 'llm_tokens';
export const RESOURCE_TYPE_LLM_COST = 'llm_cost';
export const RESOURCE_TYPE_LLM_UNITS = 'llm_units';

/** Maximum signed int64 value in micro-USD ($9,223,372,036,854.775807). */
export const MAX_INT64_MICROS = 9_223_372_036_854_775_807n;

/** Maximum JS safe integer value in quota thousandths (`quota_millis`). */
export const MAX_SAFE_QUOTA_MILLIS = BigInt(Number.MAX_SAFE_INTEGER);

/** Bitmask constants matching pkg/store/usage_budget.go. */
export const USAGE_BUDGET_THRESHOLD_BIT_50 = 1 << 0;
export const USAGE_BUDGET_THRESHOLD_BIT_80 = 1 << 1;
export const USAGE_BUDGET_THRESHOLD_BIT_100 = 1 << 2;

export const POOLED_GROUP_LIMIT_NAMES = new Set([
  'llm_tokens_per_group_day',
  'llm_tokens_per_group_week',
  'llm_tokens_per_group_month',
  'llm_cost_usd_per_group_day',
  'llm_cost_usd_per_group_week',
  'llm_cost_usd_per_group_month',
  'llm_units_per_group_day',
  'llm_units_per_group_week',
  'llm_units_per_group_month',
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

export function isLLMUnitsResourceType(resourceType: string): boolean {
  return resourceType === RESOURCE_TYPE_LLM_UNITS;
}

export function isBudgetResourceType(resourceType: string): boolean {
  return (
    isLLMTokensResourceType(resourceType) ||
    isLLMCostResourceType(resourceType) ||
    isLLMUnitsResourceType(resourceType)
  );
}

export function isUsdMicrosUnit(unit: string | null | undefined): boolean {
  return unit === BUDGET_UNIT_USD_MICROS;
}

export function isQuotaMillisUnit(unit: string | null | undefined): boolean {
  return unit === BUDGET_UNIT_QUOTA_MILLIS;
}

export function isUsdBudget(budget: Pick<UsageBudgetEntry, 'unit' | 'limit_name'>): boolean {
  if (budget.unit !== undefined && budget.unit !== '') {
    return isUsdMicrosUnit(budget.unit);
  }
  return budget.limit_name.startsWith('llm_cost_');
}

export function isQuotaBudget(budget: { unit?: string | undefined; limit_name: string }): boolean {
  if (budget.unit !== undefined && budget.unit !== '') {
    return isQuotaMillisUnit(budget.unit);
  }
  return budget.limit_name.startsWith('llm_units_');
}

export interface QuotaWeightRates {
  input: string;
  output: string;
  cache_read: string;
  cache_write: string;
}

export interface QuotaWeightSchedule extends QuotaWeightRates {
  revision: number;
  effective_from: string;
}

export interface QuotaRawCounts {
  input: number | null;
  output: number | null;
  cache_read: number | null;
  cache_write: number | null;
}

export interface QuotaWeightedMillis {
  input: number;
  output: number;
  cache_read: number;
  cache_write: number;
}

export interface QuotaWeightedMillisExact {
  input: string;
  output: string;
  cache_read: string;
  cache_write: string;
}

export interface QuotaContributionRevision {
  revision: number;
  effective_from: string;
  weights: QuotaWeightRates;
  raw: QuotaRawCounts;
  weighted_millis: QuotaWeightedMillis;
  weighted_millis_exact?: QuotaWeightedMillisExact;
  subtotal_millis: number;
  subtotal_exact?: string;
  event_count?: number;
  excluded_anomalies?: number;
  unmetered_calls?: number;
  saturated?: boolean;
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
  group_name?: string;
  project_scope_id?: string;
  window_start_utc: string;
  window_end_utc: string;
  cap: number | null;
  cap_exact?: string;
  token_action: string;
  consumed: number;
  consumed_exact?: string;
  last_receipt_at?: string | null;
  coverage?: string;
  unpriced_events?: number;
  unpriced_tokens?: number;
  unmetered_events?: number;
  unmetered_calls?: number;
  saturated?: boolean;
  observation_started_at?: string | null;
  collection_complete?: boolean;
  had_gap?: boolean;
  can_block?: boolean;
  contributions?: QuotaContributionRevision[];
  state: string;
  thresholds_notified: number;
  override_until: string | null;
  state_version: number;
  as_of: string;
}

export type QuotaInterventionStatus = 'pending' | 'succeeded' | 'skipped' | 'cancelled' | 'failed';

export interface QuotaInterventionRuleView {
  limit_def_id: string;
  limit_name: string;
  scope_kind: string;
  scope_id: string;
  project_scope_id?: string;
  window_start_utc: string;
  action: string;
}

export interface QuotaInterventionView {
  id: string;
  run_id: string;
  generation: number;
  action: string;
  status: string;
  due_at: string;
  noticed_action?: string;
  notice_sent_at?: string | null;
  attempt_count: number;
  reason?: string;
  updated_at: string;
  rules?: QuotaInterventionRuleView[];
  has_hidden_rules?: boolean;
  hidden_rule_count?: number;
}

export interface UsageBudgetsResponse {
  scope: UsageScopeRef;
  as_of: string;
  budgets: UsageBudgetEntry[];
  interventions?: QuotaInterventionView[];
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
    case 'stop_and_pause':
      return 'Stop & pause';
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
    case 'stop_and_pause':
    case 'suspend_and_pause':
      return 'danger';
    case 'notify_only':
      return 'neutral';
    case 'pause_new':
    default:
      return 'primary';
  }
}

export function tokenActionConsequence(action: string | null | undefined): string {
  switch (action || DEFAULT_TOKEN_ACTION) {
    case 'stop_and_pause':
      return 'Gracefully stops running agents after a ~30s grace period (loses in-memory state; workspace is preserved) and blocks new launches.';
    case 'suspend_and_pause':
      return 'Suspends running agents after a ~30s grace period (resumable; preserves container state) and blocks new launches.';
    case 'notify_only':
      return 'Sends threshold alerts only; never blocks launches or interrupts running agents.';
    case 'pause_new':
    default:
      return 'Blocks new launches only; running agents continue undisturbed.';
  }
}

export function interventionStatusDisplay(status: string): {
  variant: BudgetBadgeVariant | 'primary';
  label: string;
} {
  switch (status) {
    case 'pending':
      return { variant: 'warning', label: 'Pending' };
    case 'succeeded':
      return { variant: 'success', label: 'Succeeded' };
    case 'skipped':
      return { variant: 'neutral', label: 'Skipped' };
    case 'cancelled':
      return { variant: 'neutral', label: 'Cancelled' };
    case 'failed':
      return { variant: 'danger', label: 'Failed' };
    default:
      return { variant: 'neutral', label: status || 'Unknown' };
  }
}

export function formatInterventionReason(reason: string | null | undefined): string {
  const trimmed = (reason || '').trim();
  if (!trimmed) return '';
  switch (trimmed) {
    case 'never_suspend':
      return 'Exempt from suspension (never_suspend)';
    case 'system_stop_blocked':
      return 'System stop blocked (system_stop_blocked)';
    case 'no_runtime_broker':
      return 'No runtime broker available (no_runtime_broker)';
    case 'no_longer_applicable':
      return 'No longer applicable (override, cap increase, rollover, or membership change)';
    case 'run_changed':
      return 'Agent run changed before dispatch (run_changed)';
    case 'generation_changed':
      return 'Agent generation changed before dispatch (generation_changed)';
    case 'agent_deleted':
      return 'Agent deleted before dispatch (agent_deleted)';
    case 'feature_disabled':
      return 'Operational quotas disabled (feature_disabled)';
    case 'already_suspended':
      return 'Agent was already suspended (already_suspended)';
    case 'already_stopped':
      return 'Agent was already stopped (already_stopped)';
    default:
      if (trimmed.startsWith('cannot_suspend')) {
        return `Cannot suspend (${trimmed})`;
      }
      if (trimmed.startsWith('agent_not_running:')) {
        return `Agent no longer running (${trimmed})`;
      }
      return trimmed;
  }
}

export function getLimitPeriodLabel(limitName: string): 'day' | 'week' | 'month' {
  if (limitName.endsWith('_day')) return 'day';
  if (limitName.endsWith('_week')) return 'week';
  return 'month';
}

export function formatLimitDisplayName(limitName: string): string {
  switch (limitName) {
    // Raw-token budgets (day, week, month)
    case 'llm_tokens_per_project_day':
      return 'Project Daily Budget';
    case 'llm_tokens_per_project_week':
      return 'Project Weekly Budget';
    case 'llm_tokens_per_project_month':
      return 'Project Monthly Budget';
    case 'llm_tokens_per_user_day':
      return 'User Daily Budget';
    case 'llm_tokens_per_user_week':
      return 'User Weekly Budget';
    case 'llm_tokens_per_user_month':
      return 'User Monthly Budget';
    case 'llm_tokens_per_user_project_day':
      return 'Per-Project User Daily Budget';
    case 'llm_tokens_per_user_project_week':
      return 'Per-Project User Weekly Budget';
    case 'llm_tokens_per_user_project_month':
      return 'Per-Project User Monthly Budget';
    case 'llm_tokens_per_group_day':
      return 'Group Pool Daily Budget';
    case 'llm_tokens_per_group_week':
      return 'Group Pool Weekly Budget';
    case 'llm_tokens_per_group_month':
      return 'Group Pool Monthly Budget';
    // Estimated USD cost budgets (day, week, month)
    case 'llm_cost_usd_per_project_day':
      return 'Project Daily Cost Budget (Est.)';
    case 'llm_cost_usd_per_project_week':
      return 'Project Weekly Cost Budget (Est.)';
    case 'llm_cost_usd_per_project_month':
      return 'Project Monthly Cost Budget (Est.)';
    case 'llm_cost_usd_per_user_day':
      return 'User Daily Cost Budget (Est.)';
    case 'llm_cost_usd_per_user_week':
      return 'User Weekly Cost Budget (Est.)';
    case 'llm_cost_usd_per_user_month':
      return 'User Monthly Cost Budget (Est.)';
    case 'llm_cost_usd_per_user_project_day':
      return 'Per-Project User Daily Cost Budget (Est.)';
    case 'llm_cost_usd_per_user_project_week':
      return 'Per-Project User Weekly Cost Budget (Est.)';
    case 'llm_cost_usd_per_user_project_month':
      return 'Per-Project User Monthly Cost Budget (Est.)';
    case 'llm_cost_usd_per_group_day':
      return 'Group Pool Daily Cost Budget (Est.)';
    case 'llm_cost_usd_per_group_week':
      return 'Group Pool Weekly Cost Budget (Est.)';
    case 'llm_cost_usd_per_group_month':
      return 'Group Pool Monthly Cost Budget (Est.)';
    // Weighted operational quotas (day, week, month)
    case 'llm_units_per_agent_day':
      return 'Agent Daily Quota';
    case 'llm_units_per_agent_week':
      return 'Agent Weekly Quota';
    case 'llm_units_per_agent_month':
      return 'Agent Monthly Quota';
    case 'llm_units_per_user_day':
      return 'Personal Daily Quota';
    case 'llm_units_per_user_week':
      return 'Personal Weekly Quota';
    case 'llm_units_per_user_month':
      return 'Personal Monthly Quota';
    case 'llm_units_per_user_project_day':
      return 'Per-Project Personal Daily Quota';
    case 'llm_units_per_user_project_week':
      return 'Per-Project Personal Weekly Quota';
    case 'llm_units_per_user_project_month':
      return 'Per-Project Personal Monthly Quota';
    case 'llm_units_per_project_day':
      return 'Shared Project Daily Quota';
    case 'llm_units_per_project_week':
      return 'Shared Project Weekly Quota';
    case 'llm_units_per_project_month':
      return 'Shared Project Monthly Quota';
    case 'llm_units_per_group_day':
      return 'Shared Team Daily Quota';
    case 'llm_units_per_group_week':
      return 'Shared Team Weekly Quota';
    case 'llm_units_per_group_month':
      return 'Shared Team Monthly Quota';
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

function parseExactInt64(exact: string | null | undefined, fallback: number): bigint {
  if (exact !== undefined && exact !== null && /^-?\d+$/.test(exact.trim())) {
    return BigInt(exact.trim());
  }
  return Number.isFinite(fallback) ? BigInt(Math.trunc(fallback)) : 0n;
}

function formatGroupedBigInt(n: bigint): string {
  const str = n.toString();
  return str.replace(/\B(?=(\d{3})+(?!\d))/g, ',');
}

/**
 * Format integer thousandths of one weighted quota unit (`quota_millis`) as a
 * human-readable decimal string without floating-point rounding.
 * - `340000` -> `"340"` (or `"340.000"` when `fixedDecimals` is true)
 * - `340250` -> `"340.25"` (or `"340.250"` when `fixedDecimals` is true)
 * - `1234500` -> `"1,234.5"`
 */
export function formatQuotaMillisToUnits(
  millis: number | bigint | string,
  options?: { fixedDecimals?: boolean; grouped?: boolean }
): string {
  const bi =
    typeof millis === 'bigint'
      ? millis
      : typeof millis === 'string'
        ? /^-?\d+$/.test(millis.trim())
          ? BigInt(millis.trim())
          : 0n
        : Number.isFinite(millis)
          ? BigInt(Math.trunc(millis))
          : 0n;
  const negative = bi < 0n;
  const abs = negative ? -bi : bi;
  const whole = abs / 1_000n;
  const frac = abs % 1_000n;
  const sign = negative ? '-' : '';
  const wholeStr = options?.grouped === false ? whole.toString() : formatGroupedBigInt(whole);
  if (options?.fixedDecimals) {
    return `${sign}${wholeStr}.${frac.toString().padStart(3, '0')}`;
  }
  if (frac === 0n) {
    return `${sign}${wholeStr}`;
  }
  const fracStr = frac.toString().padStart(3, '0').replace(/0+$/, '');
  return `${sign}${wholeStr}.${fracStr}`;
}

/**
 * Format an integer `quota_millis` value as a canonical ungrouped decimal
 * string suitable for text inputs (e.g. `340000` -> `"340"`, `1250` -> `"1.25"`).
 */
export function formatQuotaUnitsInput(millis: number | bigint): string {
  return formatQuotaMillisToUnits(millis, { grouped: false });
}

export type ParseQuotaUnitsToMillisResult =
  | { ok: true; millis: number }
  | { ok: false; error: string };

/**
 * Parse a non-negative weighted quota unit decimal string (up to 3 fractional
 * digits) into exact integer `quota_millis`, enforcing the JS safe-integer
 * range (`<= Number.MAX_SAFE_INTEGER`) required by integer quota APIs.
 */
export function parseQuotaUnitsToMillis(raw: string): ParseQuotaUnitsToMillisResult {
  const trimmed = raw.trim();
  if (trimmed === '') {
    return { ok: false, error: 'Quota amount is required (use 0 for unlimited).' };
  }
  if (trimmed.startsWith('-')) {
    return { ok: false, error: 'Quota amount cannot be negative.' };
  }
  if (!/^\d+(?:\.\d*)?$|^\.\d+$/.test(trimmed)) {
    return {
      ok: false,
      error: 'Enter a valid non-negative decimal quota amount (e.g. 100 or 340.5).',
    };
  }
  const dotIdx = trimmed.indexOf('.');
  const wholePart = dotIdx === -1 ? trimmed : trimmed.slice(0, dotIdx) || '0';
  const fracPart = dotIdx === -1 ? '' : trimmed.slice(dotIdx + 1);
  if (fracPart.length > 3) {
    return {
      ok: false,
      error: 'At most 3 decimal places are supported (thousandths of a unit); do not round.',
    };
  }
  const paddedFrac = fracPart.padEnd(3, '0');
  const millis = BigInt(wholePart) * 1_000n + BigInt(paddedFrac);
  if (millis > MAX_SAFE_QUOTA_MILLIS) {
    return {
      ok: false,
      error: 'Quota amount exceeds the maximum safe integer limit (9,007,199,254,740.991 units).',
    };
  }
  return { ok: true, millis: Number(millis) };
}

/**
 * Format a budget amount (consumed or cap) according to its unit.
 * - `usd_micros`: delegates to decimal-safe `formatUsdMicros` (BigInt).
 * - `quota_millis`: formats as weighted quota units (e.g. `"340 units"`), using
 *   `options.exact` when present for full int64 precision.
 * - `tokens` (or omitted): delegates to `formatTokenAmount`.
 * When `partial` is true, prefixes with "≥ " to indicate a lower bound.
 * When `saturated` is true, appends "+".
 */
export function formatBudgetAmount(
  value: number,
  unit?: string,
  options?: {
    saturated?: boolean | undefined;
    partial?: boolean | undefined;
    exact?: string | null | undefined;
  }
): string {
  const sat = Boolean(options?.saturated);
  const partial = Boolean(options?.partial);
  if (isUsdMicrosUnit(unit)) {
    const formatted = formatUsdMicros(value, { saturated: sat });
    return partial ? `≥ ${formatted}` : formatted;
  }
  if (isQuotaMillisUnit(unit)) {
    const bi = parseExactInt64(options?.exact, value);
    const unitsStr = formatQuotaMillisToUnits(bi);
    const formatted = `${unitsStr}${sat ? '+' : ''} units`;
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
  options?: { saturated?: boolean | undefined; exact?: string | null | undefined }
): string {
  const sat = options?.saturated ? '+' : '';
  if (isUsdMicrosUnit(unit)) {
    return `$${formatMicrosToUsdInput(value)}${sat} (${formatNumber(value)} µUSD, Est.)`;
  }
  if (isQuotaMillisUnit(unit)) {
    const bi = parseExactInt64(options?.exact, value);
    return `${formatQuotaMillisToUnits(bi, { fixedDecimals: true })}${sat} units`;
  }
  return `${formatTokenExact(value)}${sat} tokens`;
}

export interface WeeklyQuotaPacing {
  percentUsed: number;
  percentElapsed: number;
  remainingMillis: bigint;
  overMillis: bigint;
  periodLabel: 'day' | 'week' | 'month';
  nextThresholdPercent: 50 | 80 | 100 | null;
  nextThresholdConsequence: string;
}

/**
 * Floor-below-threshold integer percentage used: never rounds up across an
 * unreached threshold (e.g. 496/1000 -> 49%, 799/1000 -> 79%, 999/1000 -> 99%;
 * only consumed >= cap yields >= 100%).
 */
export function floorPercentUsed(consumed: bigint, cap: bigint): number {
  if (cap <= 0n) return 0;
  const clamped = consumed < 0n ? 0n : consumed;
  const pctBi = (clamped * 100n) / cap;
  return pctBi > BigInt(Number.MAX_SAFE_INTEGER) ? Number.MAX_SAFE_INTEGER : Number(pctBi);
}

/**
 * Compute pacing context for a capped weighted quota row using the Hub's
 * `as_of` timestamp against `[window_start_utc, window_end_utc)`.
 * Uses floor-below-threshold integer percent used so unreached thresholds
 * (50%, 80%, 100%) never round up prematurely.
 * Never projects an exhaustion time from a brief burst.
 * Returns null when the quota is unlimited or has an invalid window.
 */
export function computeWeeklyQuotaPacing(
  budget: Pick<
    UsageBudgetEntry,
    | 'consumed'
    | 'consumed_exact'
    | 'cap'
    | 'cap_exact'
    | 'window_start_utc'
    | 'window_end_utc'
    | 'as_of'
    | 'token_action'
  > & { limit_name?: string }
): WeeklyQuotaPacing | null {
  if (budget.cap === null || budget.cap <= 0) {
    if (!budget.cap_exact || !/^\d+$/.test(budget.cap_exact.trim())) return null;
    if (BigInt(budget.cap_exact.trim()) <= 0n) return null;
  }
  const capBi = parseExactInt64(budget.cap_exact, budget.cap ?? 0);
  if (capBi <= 0n) return null;

  const startMs = Date.parse(budget.window_start_utc);
  const endMs = Date.parse(budget.window_end_utc);
  const asOfMs = Date.parse(budget.as_of);
  if (Number.isNaN(startMs) || Number.isNaN(endMs) || Number.isNaN(asOfMs) || endMs <= startMs) {
    return null;
  }

  const consumedBi = parseExactInt64(budget.consumed_exact, budget.consumed);
  const clampedConsumed = consumedBi < 0n ? 0n : consumedBi;

  const percentUsed = floorPercentUsed(clampedConsumed, capBi);

  const elapsedRatio = Math.min(1, Math.max(0, (asOfMs - startMs) / (endMs - startMs)));
  const percentElapsed = Math.round(elapsedRatio * 100);

  const remainingMillis = capBi > clampedConsumed ? capBi - clampedConsumed : 0n;
  const overMillis = clampedConsumed > capBi ? clampedConsumed - capBi : 0n;
  const periodLabel = budget.limit_name ? getLimitPeriodLabel(budget.limit_name) : 'week';

  const actionText = tokenActionLabel(budget.token_action);
  let nextThresholdPercent: 50 | 80 | 100 | null;
  let nextThresholdConsequence: string;

  if (clampedConsumed * 100n < capBi * 50n) {
    nextThresholdPercent = 50;
    nextThresholdConsequence = '50% warning notice';
  } else if (clampedConsumed * 100n < capBi * 80n) {
    nextThresholdPercent = 80;
    nextThresholdConsequence = '80% warning notice';
  } else if (clampedConsumed < capBi) {
    nextThresholdPercent = 100;
    nextThresholdConsequence = `100% — ${actionText}`;
  } else {
    nextThresholdPercent = null;
    nextThresholdConsequence = `At cap — ${actionText}`;
  }

  return {
    percentUsed,
    percentElapsed,
    remainingMillis,
    overMillis,
    periodLabel,
    nextThresholdPercent,
    nextThresholdConsequence,
  };
}

/**
 * Return whether a budget row can currently block launches.
 * Mirrors Hub `can_block` semantics independently of `collection_complete`.
 */
export function isBudgetCanBlock(
  budget: Pick<
    UsageBudgetEntry,
    'can_block' | 'cap' | 'cap_exact' | 'token_action' | 'override_until' | 'as_of'
  >
): boolean {
  if (typeof budget.can_block === 'boolean') {
    return budget.can_block;
  }
  const capBi = parseExactInt64(budget.cap_exact, budget.cap ?? 0);
  if (capBi <= 0n) return false;
  if (!isBlockingTokenAction(budget.token_action)) return false;
  if (isOverrideActive(budget)) return false;
  return true;
}

export interface CollectionStatusInfo {
  collecting: boolean;
  observationStartedAt: string | null;
  hadGap: boolean;
}

/**
 * Extract collection-completeness metadata separately from enforcement state.
 * Returns null when the row carries no collection-observation metadata.
 */
export function getCollectionStatus(
  budget: Pick<UsageBudgetEntry, 'observation_started_at' | 'collection_complete' | 'had_gap'>
): CollectionStatusInfo | null {
  const collecting = budget.collection_complete === false;
  const hadGap = Boolean(budget.had_gap);
  if (!collecting && !hadGap) return null;
  return {
    collecting,
    observationStartedAt: budget.observation_started_at ?? null,
    hadGap,
  };
}

export interface TightestBlockingQuota {
  budget: UsageBudgetEntry;
  remainingMillis: bigint;
  overMillis: bigint;
  contextLabel: string;
}

export interface ContextPacingSummary {
  personalPacing: WeeklyQuotaPacing;
  tightest: TightestBlockingQuota | null;
  summaryLine: string;
  tightestCaption: string | null;
}

function quotaRowContextLabel(budget: UsageBudgetEntry, contextProjectName?: string): string {
  if (budget.scope_kind === 'project') {
    return contextProjectName || budget.scope_id || 'this project';
  }
  if (budget.scope_kind === 'group') {
    return budget.group_name || budget.scope_id || 'team pool';
  }
  if (budget.scope_kind === 'user_project') {
    return contextProjectName ? `personal in ${contextProjectName}` : 'per-project personal';
  }
  if (budget.scope_kind === 'agent') {
    return 'this agent';
  }
  return 'personal';
}

/**
 * Compute the authorized context pacing summary (e.g. Tuesday worked example:
 * "50% used · 25% of week elapsed · 50 left · 10 left in Atlas").
 *
 * - Only weighted (`quota_millis`) rows matching the personal row's period are
 *   compared (never mixes USD and quota units, never sums non-additive pools).
 * - Only active blocking rows (`isBudgetCanBlock(b) === true`) constrain the
 *   tightest blocking quota; notify-only and overridden rows are excluded.
 */
export function computeContextPacingSummary(
  personalBudget: UsageBudgetEntry,
  contextBudgets: UsageBudgetEntry[],
  options?: { contextProjectName?: string | undefined }
): ContextPacingSummary | null {
  if (!isQuotaBudget(personalBudget)) return null;
  const personalPacing = computeWeeklyQuotaPacing(personalBudget);
  if (!personalPacing) return null;

  const period = getLimitPeriodLabel(personalBudget.limit_name);
  const candidates = contextBudgets.filter(
    (b) =>
      isQuotaBudget(b) &&
      getLimitPeriodLabel(b.limit_name) === period &&
      isBudgetCanBlock(b) &&
      parseExactInt64(b.cap_exact, b.cap ?? 0) > 0n
  );

  let tightest: TightestBlockingQuota | null = null;
  for (const b of candidates) {
    const capBi = parseExactInt64(b.cap_exact, b.cap ?? 0);
    const consumedBi = parseExactInt64(b.consumed_exact, b.consumed);
    const clampedConsumed = consumedBi < 0n ? 0n : consumedBi;
    const remainingMillis = capBi > clampedConsumed ? capBi - clampedConsumed : 0n;
    const overMillis = clampedConsumed > capBi ? clampedConsumed - capBi : 0n;

    if (
      tightest === null ||
      remainingMillis < tightest.remainingMillis ||
      (remainingMillis === 0n &&
        tightest.remainingMillis === 0n &&
        overMillis > tightest.overMillis)
    ) {
      tightest = {
        budget: b,
        remainingMillis,
        overMillis,
        contextLabel: quotaRowContextLabel(b, options?.contextProjectName),
      };
    }
  }

  const personalAmount =
    personalPacing.overMillis > 0n
      ? `${formatQuotaMillisToUnits(personalPacing.overMillis)} over`
      : `${formatQuotaMillisToUnits(personalPacing.remainingMillis)} left`;

  const baseLine = `${personalPacing.percentUsed}% used · ${personalPacing.percentElapsed}% of ${personalPacing.periodLabel} elapsed · ${personalAmount}`;

  const isDifferentTightest =
    tightest !== null &&
    (tightest.budget.limit_name !== personalBudget.limit_name ||
      tightest.budget.scope_kind !== personalBudget.scope_kind ||
      tightest.budget.scope_id !== personalBudget.scope_id ||
      (tightest.budget.project_scope_id || '') !== (personalBudget.project_scope_id || ''));

  if (tightest && isDifferentTightest) {
    const tightestAmount =
      tightest.overMillis > 0n
        ? `${formatQuotaMillisToUnits(tightest.overMillis)} over in ${tightest.contextLabel}`
        : `${formatQuotaMillisToUnits(tightest.remainingMillis)} left in ${tightest.contextLabel}`;
    return {
      personalPacing,
      tightest,
      summaryLine: `${baseLine} · ${tightestAmount}`,
      tightestCaption: `Tightest blocking quota for this context: ${tightest.contextLabel}`,
    };
  }

  return {
    personalPacing,
    tightest,
    summaryLine: baseLine,
    tightestCaption: tightest
      ? `Tightest blocking quota for this context: ${tightest.contextLabel}`
      : null,
  };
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
 * Build an honest human-readable explanation for partial budget coverage.
 * Returns null when coverage is not partial.
 */
export function formatBudgetCoverageDetail(
  budget: Pick<
    UsageBudgetEntry,
    'coverage' | 'unpriced_events' | 'unpriced_tokens' | 'unmetered_events' | 'unmetered_calls'
  > & { unit?: string; limit_name?: string }
): string | null {
  if (budget.coverage !== 'partial') return null;

  if (isQuotaBudget({ unit: budget.unit, limit_name: budget.limit_name || '' })) {
    const unmeteredCalls = budget.unmetered_calls ?? budget.unmetered_events ?? 0;
    if (unmeteredCalls > 0) {
      return `Partial coverage: weighted usage is a lower bound — excludes ${formatNumber(unmeteredCalls)} unmetered call${unmeteredCalls === 1 ? '' : 's'} or events with missing token buckets.`;
    }
    return 'Partial coverage: weighted usage is a lower bound — some events in this window had missing token bucket measurements.';
  }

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
  if (!isBlockingTokenAction(budget.token_action)) return false;
  if (isOverrideActive(budget)) return false;
  return (budget.unpriced_events ?? 0) > 0;
}

export function budgetUsagePercent(
  consumed: number,
  cap: number | null,
  exact?: { consumed_exact?: string | undefined; cap_exact?: string | undefined }
): number | null {
  const capBi = parseExactInt64(exact?.cap_exact, cap ?? 0);
  if (capBi <= 0n) return null;
  const consumedBi = parseExactInt64(exact?.consumed_exact, consumed);
  return Math.min(100, Math.max(0, floorPercentUsed(consumedBi, capBi)));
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

// ---------------------------------------------------------------------------
// Quota weight schedule validation & worked example
// ---------------------------------------------------------------------------

export type ParseQuotaWeightResult =
  | { ok: true; millis: number; canonical: string }
  | { ok: false; error: string };

/**
 * Parse a positive quota weight decimal string in range `0.001`–`1000.000`
 * with at most 3 fractional digits (mirroring Hub PUT /api/v1/admin/quota-weights).
 */
export function parseQuotaWeightDecimal(raw: string): ParseQuotaWeightResult {
  const trimmed = raw.trim();
  if (trimmed === '') {
    return { ok: false, error: 'Weight is required (0.001 to 1000.000).' };
  }
  if (trimmed.startsWith('-')) {
    return { ok: false, error: 'Weight must be positive (0.001 to 1000.000).' };
  }
  if (!/^\d+(?:\.\d*)?$|^\.\d+$/.test(trimmed)) {
    return {
      ok: false,
      error: 'Enter a positive decimal weight (0.001 to 1000.000, max 3 decimal places).',
    };
  }
  const dotIdx = trimmed.indexOf('.');
  const wholePart = dotIdx === -1 ? trimmed : trimmed.slice(0, dotIdx) || '0';
  const fracPart = dotIdx === -1 ? '' : trimmed.slice(dotIdx + 1);
  if (fracPart.length > 3) {
    return {
      ok: false,
      error: 'At most 3 decimal places are supported (0.001 to 1000.000).',
    };
  }
  const paddedFrac = fracPart.padEnd(3, '0');
  const millisBi = BigInt(wholePart) * 1_000n + BigInt(paddedFrac);
  if (millisBi < 1n || millisBi > 1_000_000n) {
    return {
      ok: false,
      error: 'Weight must be between 0.001 and 1000.000.',
    };
  }
  const millis = Number(millisBi);
  const whole = Math.floor(millis / 1_000);
  const frac = String(millis % 1_000).padStart(3, '0');
  return { ok: true, millis, canonical: `${whole}.${frac}` };
}

export interface WorkedQuotaExampleCounts {
  input: number;
  output: number;
  cache_read: number;
  cache_write: number;
}

export const DEFAULT_WORKED_QUOTA_EXAMPLE: WorkedQuotaExampleCounts = {
  input: 100,
  output: 20,
  cache_read: 800,
  cache_write: 80,
};

export interface WorkedQuotaExampleResult {
  valid: boolean;
  inputMillis: bigint;
  outputMillis: bigint;
  cacheReadMillis: bigint;
  cacheWriteMillis: bigint;
  totalMillis: bigint;
}

/**
 * Compute exact weighted contributions for the worked example in Admin → Quotas.
 * At default weights (1 / 5 / 0.05 / 1.25) and default counts (100 / 20 / 800 / 80),
 * returns 100_000 + 100_000 + 40_000 + 100_000 = 340_000 millis (340 units).
 */
export function computeWorkedQuotaExample(
  weights: QuotaWeightRates,
  counts: WorkedQuotaExampleCounts = DEFAULT_WORKED_QUOTA_EXAMPLE
): WorkedQuotaExampleResult {
  const wIn = parseQuotaWeightDecimal(weights.input);
  const wOut = parseQuotaWeightDecimal(weights.output);
  const wRead = parseQuotaWeightDecimal(weights.cache_read);
  const wWrite = parseQuotaWeightDecimal(weights.cache_write);
  if (!wIn.ok || !wOut.ok || !wRead.ok || !wWrite.ok) {
    return {
      valid: false,
      inputMillis: 0n,
      outputMillis: 0n,
      cacheReadMillis: 0n,
      cacheWriteMillis: 0n,
      totalMillis: 0n,
    };
  }
  const safeCount = (n: number): bigint =>
    Number.isFinite(n) && n > 0 ? BigInt(Math.trunc(n)) : 0n;

  const inputMillis = safeCount(counts.input) * BigInt(wIn.millis);
  const outputMillis = safeCount(counts.output) * BigInt(wOut.millis);
  const cacheReadMillis = safeCount(counts.cache_read) * BigInt(wRead.millis);
  const cacheWriteMillis = safeCount(counts.cache_write) * BigInt(wWrite.millis);
  return {
    valid: true,
    inputMillis,
    outputMillis,
    cacheReadMillis,
    cacheWriteMillis,
    totalMillis: inputMillis + outputMillis + cacheReadMillis + cacheWriteMillis,
  };
}

// ---------------------------------------------------------------------------
// Guided Grant Authoring rules (mirroring Hub ValidateOperationalQuotaBindingShape)
// ---------------------------------------------------------------------------

export type OperationalQuotaRuleFamily =
  | 'agent_default'
  | 'individual_global'
  | 'individual_project'
  | 'shared_project'
  | 'shared_team';

export interface OperationalQuotaRuleShape {
  family: OperationalQuotaRuleFamily;
  familyLabel: string;
  category: 'individual' | 'shared_pool' | 'agent_default';
  allowedSubjects: readonly ('user' | 'group' | 'system_default')[];
  allowedScopes: readonly ('system' | 'project')[];
  defaultSubject: 'user' | 'group' | 'system_default';
  /**
   * True when the rule accepts both project and system scopes and the form must
   * require either a selected project or a deliberate "All projects (every project)"
   * choice instead of silently defaulting to system scope.
   */
  requiresExplicitProjectChoice: boolean;
  isPooled: boolean;
  groupMembershipLabel?: 'Each direct member' | 'Shared by effective members';
}

export function getOperationalQuotaRuleShape(limitName: string): OperationalQuotaRuleShape | null {
  if (limitName.startsWith('llm_units_per_agent_')) {
    return {
      family: 'agent_default',
      familyLabel: 'Agent default quota',
      category: 'agent_default',
      allowedSubjects: ['system_default'],
      allowedScopes: ['project', 'system'],
      defaultSubject: 'system_default',
      requiresExplicitProjectChoice: true,
      isPooled: false,
    };
  }
  if (limitName.startsWith('llm_units_per_user_project_')) {
    return {
      family: 'individual_project',
      familyLabel: 'Individual grant (within a project)',
      category: 'individual',
      allowedSubjects: ['user', 'group', 'system_default'],
      allowedScopes: ['project', 'system'],
      defaultSubject: 'user',
      requiresExplicitProjectChoice: true,
      isPooled: false,
      groupMembershipLabel: 'Each direct member',
    };
  }
  if (limitName.startsWith('llm_units_per_user_')) {
    return {
      family: 'individual_global',
      familyLabel: 'Individual grant (across all projects)',
      category: 'individual',
      allowedSubjects: ['user', 'group', 'system_default'],
      allowedScopes: ['system'],
      defaultSubject: 'user',
      requiresExplicitProjectChoice: false,
      isPooled: false,
      groupMembershipLabel: 'Each direct member',
    };
  }
  if (limitName.startsWith('llm_units_per_project_')) {
    return {
      family: 'shared_project',
      familyLabel: 'Shared project pool',
      category: 'shared_pool',
      allowedSubjects: ['system_default'],
      allowedScopes: ['project', 'system'],
      defaultSubject: 'system_default',
      requiresExplicitProjectChoice: true,
      isPooled: true,
    };
  }
  if (limitName.startsWith('llm_units_per_group_')) {
    return {
      family: 'shared_team',
      familyLabel: 'Shared team pool',
      category: 'shared_pool',
      allowedSubjects: ['group'],
      allowedScopes: ['project', 'system'],
      defaultSubject: 'group',
      requiresExplicitProjectChoice: true,
      isPooled: true,
      groupMembershipLabel: 'Shared by effective members',
    };
  }
  // Legacy raw-token and USD pooled / individual rules share the same terminology
  if (isPooledGroupLimit(limitName)) {
    return {
      family: 'shared_team',
      familyLabel: 'Shared team pool',
      category: 'shared_pool',
      allowedSubjects: ['group'],
      allowedScopes: ['project', 'system'],
      defaultSubject: 'group',
      requiresExplicitProjectChoice: true,
      isPooled: true,
      groupMembershipLabel: 'Shared by effective members',
    };
  }
  if (
    limitName.startsWith('llm_tokens_per_user_project_') ||
    limitName.startsWith('llm_cost_usd_per_user_project_')
  ) {
    return {
      family: 'individual_project',
      familyLabel: 'Individual grant (within a project)',
      category: 'individual',
      allowedSubjects: ['user', 'group', 'system_default'],
      allowedScopes: ['project', 'system'],
      defaultSubject: 'user',
      requiresExplicitProjectChoice: true,
      isPooled: false,
      groupMembershipLabel: 'Each direct member',
    };
  }
  if (
    limitName.startsWith('llm_tokens_per_user_') ||
    limitName.startsWith('llm_cost_usd_per_user_')
  ) {
    return {
      family: 'individual_global',
      familyLabel: 'Individual grant (across all projects)',
      category: 'individual',
      allowedSubjects: ['user', 'group', 'system_default'],
      allowedScopes: ['system'],
      defaultSubject: 'user',
      requiresExplicitProjectChoice: false,
      isPooled: false,
      groupMembershipLabel: 'Each direct member',
    };
  }
  if (
    limitName.startsWith('llm_tokens_per_project_') ||
    limitName.startsWith('llm_cost_usd_per_project_')
  ) {
    return {
      family: 'shared_project',
      familyLabel: 'Shared project pool',
      category: 'shared_pool',
      allowedSubjects: ['system_default'],
      allowedScopes: ['project', 'system'],
      defaultSubject: 'system_default',
      requiresExplicitProjectChoice: true,
      isPooled: true,
    };
  }
  return null;
}

/**
 * Plain-language scope, action, and amount preview shown before saving a grant.
 */
export function formatEntitlementPreview(params: {
  limitName: string;
  resourceType: string;
  subjectType: string;
  subjectId: string;
  scopeType: string;
  scopeId: string;
  amountLabel: string;
  isUnlimited: boolean;
  tokenAction?: string;
}): string {
  const shape = getOperationalQuotaRuleShape(params.limitName);
  const period = getLimitPeriodLabel(params.limitName);
  const action = tokenActionLabel(params.tokenAction);

  let who: string;
  if (shape?.family === 'agent_default') {
    who = 'Each agent';
  } else if (shape?.family === 'shared_project') {
    who = 'Shared project pool';
  } else if (shape?.family === 'shared_team') {
    who = `Group ${params.subjectId || '<group ID>'} (Shared by effective members)`;
  } else if (params.subjectType === 'group') {
    who = `Each direct member of group ${params.subjectId || '<group ID>'}`;
  } else if (params.subjectType === 'user') {
    who = `User ${params.subjectId || '<user ID>'}`;
  } else {
    who = 'Default for every user';
  }

  let where: string;
  if (params.scopeType === 'project') {
    where = `in project ${params.scopeId || '<project ID>'}`;
  } else if (shape?.family === 'individual_project' || shape?.family === 'shared_project') {
    where = 'in every project separately (all projects)';
  } else if (shape?.family === 'agent_default') {
    where = 'across all projects (Hub default unless overridden per project)';
  } else {
    where = 'across all projects (system-wide)';
  }

  const amountPart = params.isUnlimited
    ? shape?.family === 'agent_default'
      ? 'explicitly unlimited (0; overrides lower-precedence defaults, distinct from inheriting)'
      : 'explicitly unlimited (0)'
    : `${params.amountLabel} per ${period}`;

  if (isBudgetResourceType(params.resourceType)) {
    const normalizedAction = params.tokenAction || DEFAULT_TOKEN_ACTION;
    if (normalizedAction === 'stop_and_pause') {
      return `${who} ${where}: ${amountPart}. On exhaustion: ${action} — gracefully stops running agents after ~30s grace (loses in-memory state) and blocks new launches.`;
    }
    if (normalizedAction === 'suspend_and_pause') {
      return `${who} ${where}: ${amountPart}. On exhaustion: ${action} — suspends running agents after ~30s grace (resumable) and blocks new launches.`;
    }
    return `${who} ${where}: ${amountPart}. On exhaustion: ${action}.`;
  }
  return `${who} ${where}: ${amountPart}.`;
}

// ---------------------------------------------------------------------------
// Foreground polling helper (10s + jitter, focus, rollover, hidden suppression)
// ---------------------------------------------------------------------------

export interface BudgetPollerOptions {
  intervalMs?: number;
  jitterMs?: number;
  onRefresh: () => void | Promise<void>;
  getNextWindowEndMs?: () => number | null;
}

/**
 * Refreshes foreground budget views every ~10 seconds with jitter, on window
 * focus, on becoming visible, and at UTC window rollover; suppresses polling
 * while `document.hidden` is true.
 */
export class BudgetForegroundPoller {
  private readonly intervalMs: number;
  private readonly jitterMs: number;
  private readonly onRefresh: () => void | Promise<void>;
  private readonly getNextWindowEndMs: (() => number | null) | undefined;
  private pollTimer: ReturnType<typeof setTimeout> | null = null;
  private rolloverTimer: ReturnType<typeof setTimeout> | null = null;
  private started = false;

  private readonly handleVisibilityChange = (): void => {
    if (!this.started) return;
    if (typeof document !== 'undefined' && document.hidden) {
      this.clearTimers();
    } else {
      void this.triggerRefresh();
    }
  };

  private readonly handleFocus = (): void => {
    if (!this.started) return;
    if (typeof document !== 'undefined' && document.hidden) return;
    void this.triggerRefresh();
  };

  constructor(options: BudgetPollerOptions) {
    this.intervalMs = options.intervalMs ?? 10_000;
    this.jitterMs = options.jitterMs ?? 2_000;
    this.onRefresh = options.onRefresh;
    this.getNextWindowEndMs = options.getNextWindowEndMs;
  }

  start(): void {
    if (this.started) return;
    this.started = true;
    if (typeof document !== 'undefined') {
      document.addEventListener('visibilitychange', this.handleVisibilityChange);
    }
    if (typeof window !== 'undefined') {
      window.addEventListener('focus', this.handleFocus);
    }
    if (typeof document === 'undefined' || !document.hidden) {
      this.scheduleNextPoll();
      this.scheduleRollover();
    }
  }

  stop(): void {
    if (!this.started) return;
    this.started = false;
    this.clearTimers();
    if (typeof document !== 'undefined') {
      document.removeEventListener('visibilitychange', this.handleVisibilityChange);
    }
    if (typeof window !== 'undefined') {
      window.removeEventListener('focus', this.handleFocus);
    }
  }

  /** Reschedule rollover timer after new budget windows are loaded. */
  updateWindows(): void {
    if (!this.started) return;
    if (typeof document !== 'undefined' && document.hidden) return;
    this.scheduleRollover();
  }

  /** Trigger an immediate refresh (e.g. after edits) and reset the poll timer. */
  refreshNow(): void {
    if (!this.started) return;
    void this.triggerRefresh();
  }

  private clearTimers(): void {
    if (this.pollTimer !== null) {
      clearTimeout(this.pollTimer);
      this.pollTimer = null;
    }
    if (this.rolloverTimer !== null) {
      clearTimeout(this.rolloverTimer);
      this.rolloverTimer = null;
    }
  }

  private scheduleNextPoll(): void {
    if (this.pollTimer !== null) {
      clearTimeout(this.pollTimer);
      this.pollTimer = null;
    }
    if (!this.started) return;
    if (typeof document !== 'undefined' && document.hidden) return;
    const jitter = this.jitterMs > 0 ? Math.floor(Math.random() * this.jitterMs) : 0;
    this.pollTimer = setTimeout(() => {
      this.pollTimer = null;
      void this.triggerRefresh();
    }, this.intervalMs + jitter);
  }

  private scheduleRollover(): void {
    if (this.rolloverTimer !== null) {
      clearTimeout(this.rolloverTimer);
      this.rolloverTimer = null;
    }
    if (!this.started || !this.getNextWindowEndMs) return;
    if (typeof document !== 'undefined' && document.hidden) return;
    const nextEnd = this.getNextWindowEndMs();
    if (nextEnd === null || !Number.isFinite(nextEnd)) return;
    const delayMs = nextEnd - Date.now() + 1_000;
    // Cap at 24h to avoid 32-bit setTimeout overflow on distant monthly resets.
    if (delayMs <= 0 || delayMs > 24 * 60 * 60 * 1000) return;
    this.rolloverTimer = setTimeout(() => {
      this.rolloverTimer = null;
      void this.triggerRefresh();
    }, delayMs);
  }

  private async triggerRefresh(): Promise<void> {
    if (!this.started) return;
    if (typeof document !== 'undefined' && document.hidden) return;
    try {
      await this.onRefresh();
    } finally {
      if (this.started && (typeof document === 'undefined' || !document.hidden)) {
        this.scheduleNextPoll();
        this.scheduleRollover();
      }
    }
  }
}
