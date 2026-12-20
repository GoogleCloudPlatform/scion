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

import { describe, it, expect } from 'vitest';
import type { UsageBudgetEntry } from '../shared/usage-budgets.js';
import {
  buildKpiCost,
  formatCompactUsdMicros,
  formatKpiCount,
  isAlertBudgetState,
  selectVisibleBudgets,
} from './project-kpi.js';

function budget(over: Partial<UsageBudgetEntry>): UsageBudgetEntry {
  return {
    limit_definition_id: 'd',
    limit_name: 'llm_tokens_per_project_day',
    scope_kind: 'project',
    scope_id: 'p',
    window_start_utc: '',
    window_end_utc: '',
    cap: 100,
    token_action: 'pause_new',
    consumed: 0,
    state: 'ok',
    thresholds_notified: 0,
    override_until: null,
    state_version: 1,
    as_of: '',
    ...over,
  };
}

describe('formatKpiCount', () => {
  it('uses separators below 10K and compact notation above', () => {
    expect(formatKpiCount(204)).toBe('204');
    expect(formatKpiCount(9_999)).toBe('9,999');
    expect(formatKpiCount(24_907)).toBe('24.9K');
    expect(formatKpiCount(28_782)).toBe('28.8K');
    expect(formatKpiCount(1_500_000)).toBe('1.5M');
    expect(formatKpiCount(2_000_000_000)).toBe('2.0B');
    // Rounding that reaches 1000 of a unit promotes to the next unit.
    expect(formatKpiCount(999_960)).toBe('1.0M');
    expect(formatKpiCount(999_940)).toBe('999.9K');
    expect(formatKpiCount(999_960_000)).toBe('1.0B');
  });
  it('renders unknown values as a dash', () => {
    expect(formatKpiCount(null)).toBe('—');
    expect(formatKpiCount(undefined)).toBe('—');
  });
});

describe('formatCompactUsdMicros', () => {
  it('compacts dollars', () => {
    expect(formatCompactUsdMicros(0)).toBe('$0');
    expect(formatCompactUsdMicros(420_000)).toBe('$0.42');
    expect(formatCompactUsdMicros(768_400_000)).toBe('$768');
    expect(formatCompactUsdMicros(15_261_550_000)).toBe('$15.3K');
    expect(formatCompactUsdMicros(2_100_000_000_000)).toBe('$2.1M');
    expect(formatCompactUsdMicros(999_960_000_000)).toBe('$1.0M');
    expect(formatCompactUsdMicros(999_940_000_000)).toBe('$999.9K');
    expect(formatCompactUsdMicros(999_600_000)).toBe('$1.0K');
  });
});

describe('buildKpiCost', () => {
  it('returns null when cost fields are absent', () => {
    expect(buildKpiCost({})).toBeNull();
    expect(buildKpiCost(null)).toBeNull();
  });
  it('renders a complete estimate with a tilde and no partial flag', () => {
    const c = buildKpiCost({ cost_usd_micros: 768_000_000 });
    expect(c).toMatchObject({ value: '~$768', partial: false });
  });
  it('renders a partial total as a lower bound with tooltip details', () => {
    const c = buildKpiCost({
      cost_usd_micros: null,
      cost_priced_subtotal_usd_micros: 15_261_550_000,
      cost_unpriced_tokens: 1_021_769_984,
    });
    expect(c?.value).toBe('≥ $15.3K');
    expect(c?.partial).toBe(true);
    expect(c?.tooltip).toBe('partial: 1,021,769,984 unpriced tokens (priced subtotal $15,261.55)');
  });
  it('falls back to a dash only when nothing is priced', () => {
    const c = buildKpiCost({ cost_usd_micros: null, cost_unpriced_events: 3 });
    expect(c?.value).toBe('—');
    expect(c?.partial).toBe(true);
  });
  it('appends + for saturated values', () => {
    expect(buildKpiCost({ cost_usd_micros: 5_000_000 }, { saturated: true })?.value).toBe(
      '~$5.00+'
    );
  });
});

describe('selectVisibleBudgets', () => {
  it('drops unconfigured (unlimited) budgets', () => {
    expect(selectVisibleBudgets([budget({ cap: null }), budget({ cap: 0 })], true)).toEqual([]);
  });
  it('hides USD budgets when pricing is off', () => {
    const usd = budget({ unit: 'usd_micros', limit_name: 'llm_cost_per_project_day' });
    expect(selectVisibleBudgets([usd], false)).toEqual([]);
    expect(selectVisibleBudgets([usd], true)).toHaveLength(1);
  });
  it('orders exceeded and warning budgets first, otherwise stably', () => {
    const ok1 = budget({ id: 'ok1' });
    const warn = budget({ id: 'warn', state: 'warn' });
    const ex = budget({ id: 'ex', state: 'exhausted' });
    const ok2 = budget({ id: 'ok2' });
    expect(selectVisibleBudgets([ok1, warn, ok2, ex], true).map((b) => b.id)).toEqual([
      'ex',
      'warn',
      'ok1',
      'ok2',
    ]);
  });
  it('flags alert states', () => {
    expect(isAlertBudgetState('warn')).toBe(true);
    expect(isAlertBudgetState('exhausted')).toBe(true);
    expect(isAlertBudgetState('ok')).toBe(false);
  });
});
