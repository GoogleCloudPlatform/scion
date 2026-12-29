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
 * Pure formatting and selection helpers for the compact KPI strip on the
 * Project Overview page (ptone/scion#12264).
 */

import type { UsageCostSummary } from '../shared/types.js';
import { isQuotaBudget, isUsdBudget, type UsageBudgetEntry } from '../shared/usage-budgets.js';
import { formatNumber } from './format-number.js';
import { formatUsageCostDisplay, formatUsdMicros, UNKNOWN_VALUE_DISPLAY } from './usage-format.js';

export type KpiWindow = '24h' | '30d';

export const DEFAULT_KPI_WINDOW: KpiWindow = '24h';

/**
 * Compact magnitude formatting: exact below 10K, then 12.3K / 4.5M / 1.1B.
 * Rounding that reaches 1000 of a unit promotes to the next unit.
 */
function compactMagnitude(value: number): string {
  const abs = Math.abs(value);
  if (abs < 10_000) return formatNumber(value);
  const units: [number, string][] = [
    [1_000, 'K'],
    [1_000_000, 'M'],
    [1_000_000_000, 'B'],
  ];
  for (let i = 0; i < units.length; i++) {
    const [size, suffix] = units[i];
    const next = units[i + 1];
    if (next && abs >= next[0]) continue;
    const scaled = Number((value / size).toFixed(1));
    if (next && Math.abs(scaled) >= 1000) return `${(value / next[0]).toFixed(1)}${next[1]}`;
    return `${scaled.toFixed(1)}${suffix}`;
  }
  return formatNumber(value);
}

/** Format an integer count with separators (below 10K) or compact notation (24.9K). */
export function formatKpiCount(value: number | null | undefined): string {
  if (value === null || value === undefined || !Number.isFinite(value)) {
    return UNKNOWN_VALUE_DISPLAY;
  }
  return compactMagnitude(value);
}

/** Compact dollar amount from micro-USD: $0.42, $768, $15.3K, $2.1M. */
export function formatCompactUsdMicros(micros: number): string {
  const dollars = micros / 1_000_000;
  const abs = Math.abs(dollars);
  if (abs >= 1_000) {
    const k = Number((dollars / 1_000).toFixed(1));
    if (Math.abs(k) >= 1_000 || abs >= 1_000_000) return `$${(dollars / 1_000_000).toFixed(1)}M`;
    return `$${k.toFixed(1)}K`;
  }
  if (abs >= 10) {
    const r = Math.round(dollars);
    return Math.abs(r) >= 1_000 ? '$1.0K' : `$${r}`;
  }
  if (abs === 0) return '$0';
  return `$${dollars.toFixed(2)}`;
}

export interface KpiCost {
  /** Concise numeric figure: "~$768", "≥ $15.3K", or "—" when nothing is priced. */
  value: string;
  /** True when the cost is a lower bound (some events unpriced or unmetered). */
  partial: boolean;
  /** Tooltip text with exact figure and unpriced details, or null when complete. */
  tooltip: string | null;
}

/**
 * Concise estimated-cost model for the KPI strip. Partial totals render the
 * priced subtotal as a lower bound ("≥ $15.3K") with details in the tooltip,
 * never "—" followed by inline prose. Returns null when cost fields are absent.
 */
export function buildKpiCost(
  summary: UsageCostSummary | null | undefined,
  options?: { saturated?: boolean }
): KpiCost | null {
  const display = formatUsageCostDisplay(summary, options);
  if (!display || !summary) return null;
  const sat = options?.saturated ? '+' : '';
  if (!display.partial) {
    const micros = summary.cost_usd_micros ?? 0;
    return {
      value: `~${formatCompactUsdMicros(micros)}${sat}`,
      partial: false,
      tooltip: `Estimated cost ${formatUsdMicros(micros, options)}`,
    };
  }
  const subtotal = summary.cost_priced_subtotal_usd_micros ?? 0;
  const tooltipParts = [display.detail ?? 'partial'];
  return {
    value: subtotal > 0 ? `≥ ${formatCompactUsdMicros(subtotal)}${sat}` : UNKNOWN_VALUE_DISPLAY,
    partial: true,
    tooltip: tooltipParts.join(''),
  };
}

/** True when a budget has a positive cap configured. */
export function isConfiguredBudget(b: Pick<UsageBudgetEntry, 'cap'>): boolean {
  return b.cap !== null && b.cap !== undefined && b.cap > 0;
}

/** Budget states that need prominent surfacing. */
export function isAlertBudgetState(state: string): boolean {
  return state === 'warn' || state === 'exhausted';
}

/**
 * Budgets to render on the Overview: only those with a configured cap
 * (USD budgets hidden when pricing is off), with warning/exceeded first.
 */
export function selectVisibleBudgets(
  budgets: UsageBudgetEntry[],
  pricingEnabled: boolean,
  operationalQuotasEnabled = false
): UsageBudgetEntry[] {
  const rank = (b: UsageBudgetEntry): number =>
    b.state === 'exhausted' ? 0 : b.state === 'warn' ? 1 : 2;
  return budgets
    .filter(
      (b) =>
        (pricingEnabled || !isUsdBudget(b)) &&
        (operationalQuotasEnabled || !isQuotaBudget(b)) &&
        isConfiguredBudget(b)
    )
    .map((b, i) => ({ b, i }))
    .sort((x, y) => rank(x.b) - rank(y.b) || x.i - y.i)
    .map(({ b }) => b);
}
