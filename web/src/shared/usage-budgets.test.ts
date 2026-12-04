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
import {
  BUDGET_UNIT_TOKENS,
  BUDGET_UNIT_USD_MICROS,
  formatBudgetAmount,
  formatBudgetCoverageDetail,
  formatBudgetExact,
  formatLimitDisplayName,
  formatMicrosToUsdInput,
  formatNotifiedThresholds,
  isBudgetUnmeasuredDenyActive,
  isPooledGroupLimit,
  isUsdBudget,
  MAX_INT64_MICROS,
  parseUsdToMicros,
  USAGE_BUDGET_THRESHOLD_BIT_100,
  USAGE_BUDGET_THRESHOLD_BIT_50,
  USAGE_BUDGET_THRESHOLD_BIT_80,
} from './usage-budgets.js';

describe('parseUsdToMicros', () => {
  it('parses valid integer and decimal USD strings exactly with up to 6 decimals', () => {
    expect(parseUsdToMicros('0')).toEqual({ ok: true, micros: 0n });
    expect(parseUsdToMicros('0.00')).toEqual({ ok: true, micros: 0n });
    expect(parseUsdToMicros('0.000000')).toEqual({ ok: true, micros: 0n });
    expect(parseUsdToMicros('0.000001')).toEqual({ ok: true, micros: 1n });
    expect(parseUsdToMicros('.5')).toEqual({ ok: true, micros: 500_000n });
    expect(parseUsdToMicros('12.345678')).toEqual({ ok: true, micros: 12_345_678n });
    expect(parseUsdToMicros('  25.50  ')).toEqual({ ok: true, micros: 25_500_000n });
    expect(parseUsdToMicros('100')).toEqual({ ok: true, micros: 100_000_000n });
  });

  it('avoids floating-point precision drift on known IEEE-754 edge values', () => {
    // 0.29 * 1e6 in IEEE-754 is 289999.99999999994; string+BigInt math is exact.
    expect(parseUsdToMicros('0.29')).toEqual({ ok: true, micros: 290_000n });
    expect(parseUsdToMicros('19.99')).toEqual({ ok: true, micros: 19_990_000n });
    // Above 2^53 / 1e6 where Number(raw) * 1e6 loses precision in IEEE-754 float64.
    expect(parseUsdToMicros('123456789012.123456')).toEqual({
      ok: true,
      micros: 123_456_789_012_123_456n,
    });
  });

  it('accepts exact max int64 micros and rejects max int64 + 1', () => {
    const maxResult = parseUsdToMicros('9223372036854.775807');
    expect(maxResult).toEqual({ ok: true, micros: MAX_INT64_MICROS });

    const overflowByOne = parseUsdToMicros('9223372036854.775808');
    expect(overflowByOne.ok).toBe(false);
    if (!overflowByOne.ok) {
      expect(overflowByOne.error).toMatch(/maximum|overflow|64-bit/i);
    }

    const huge = parseUsdToMicros('99999999999999');
    expect(huge.ok).toBe(false);
  });

  it('rejects more than 6 decimal places without rounding', () => {
    for (const input of ['0.0000001', '1.1234567', '0.0000000', '25.9999999']) {
      const res = parseUsdToMicros(input);
      expect(res.ok).toBe(false);
      if (!res.ok) {
        expect(res.error).toMatch(/6 decimal/i);
      }
    }
  });

  it('rejects empty, negative, currency-formatted, and scientific notation inputs', () => {
    for (const empty of ['', '   ']) {
      const res = parseUsdToMicros(empty);
      expect(res.ok).toBe(false);
      if (!res.ok) expect(res.error).toMatch(/required/i);
    }
    for (const neg of ['-1', '-0.01', '-0', ' -5.5']) {
      const res = parseUsdToMicros(neg);
      expect(res.ok).toBe(false);
      if (!res.ok) expect(res.error).toMatch(/negative/i);
    }
    for (const bad of ['$10', '1,000', '1e5', '1E-2', 'abc', '1.2.3', '+5', '.']) {
      const res = parseUsdToMicros(bad);
      expect(res.ok).toBe(false);
    }
  });
});

describe('formatMicrosToUsdInput', () => {
  it('formats integer micros back to canonical USD decimal strings', () => {
    expect(formatMicrosToUsdInput(0)).toBe('0');
    expect(formatMicrosToUsdInput(1)).toBe('0.000001');
    expect(formatMicrosToUsdInput(500_000)).toBe('0.5');
    expect(formatMicrosToUsdInput(25_000_000)).toBe('25');
    expect(formatMicrosToUsdInput(12_345_678)).toBe('12.345678');
    expect(formatMicrosToUsdInput(MAX_INT64_MICROS)).toBe('9223372036854.775807');
  });
});

describe('unit-aware budget helpers', () => {
  it('formats USD and token budget amounts with partial and saturated markers', () => {
    expect(formatBudgetAmount(18_450_000, BUDGET_UNIT_USD_MICROS)).toBe('$18.45');
    expect(formatBudgetAmount(18_450_000, BUDGET_UNIT_USD_MICROS, { partial: true })).toBe(
      '≥ $18.45'
    );
    expect(formatBudgetAmount(18_450_000, BUDGET_UNIT_USD_MICROS, { saturated: true })).toBe(
      '$18.45+'
    );
    expect(
      formatBudgetAmount(18_450_000, BUDGET_UNIT_USD_MICROS, { partial: true, saturated: true })
    ).toBe('≥ $18.45+');
    expect(formatBudgetAmount(250_000, BUDGET_UNIT_TOKENS)).toBe('250K');
    expect(formatBudgetAmount(250_000, BUDGET_UNIT_TOKENS, { saturated: true })).toBe('250K+');
  });

  it('formats exact tooltip strings with unit and Est. label for USD', () => {
    expect(formatBudgetExact(12_500_000, BUDGET_UNIT_USD_MICROS)).toContain('$12.5');
    expect(formatBudgetExact(12_500_000, BUDGET_UNIT_USD_MICROS)).toContain('Est.');
    expect(formatBudgetExact(850_000, BUDGET_UNIT_TOKENS)).toBe('850,000 tokens');
    expect(formatBudgetExact(850_000, BUDGET_UNIT_TOKENS, { saturated: true })).toBe(
      '850,000+ tokens'
    );
  });

  it('builds honest partial coverage detail naming unpriced events, tokens, and unmetered events', () => {
    expect(formatBudgetCoverageDetail({ coverage: 'measured' })).toBeNull();
    const both = formatBudgetCoverageDetail({
      coverage: 'partial',
      unpriced_events: 4,
      unpriced_tokens: 185_200,
      unmetered_events: 2,
    });
    expect(both).toContain('lower bound');
    expect(both).toContain('4 unpriced events');
    expect(both).toContain('185,200 tokens');
    expect(both).toContain('2 unmetered events');

    const unmeteredOnly = formatBudgetCoverageDetail({
      coverage: 'partial',
      unpriced_events: 0,
      unpriced_tokens: 0,
      unmetered_events: 1,
    });
    expect(unmeteredOnly).toContain('1 unmetered event');
  });

  it('decodes thresholds_notified bitmask and identifies pooled USD group limits', () => {
    expect(formatNotifiedThresholds(0)).toEqual([]);
    expect(formatNotifiedThresholds(USAGE_BUDGET_THRESHOLD_BIT_50)).toEqual(['50%']);
    expect(
      formatNotifiedThresholds(USAGE_BUDGET_THRESHOLD_BIT_50 | USAGE_BUDGET_THRESHOLD_BIT_80)
    ).toEqual(['50%', '80%']);
    expect(
      formatNotifiedThresholds(
        USAGE_BUDGET_THRESHOLD_BIT_50 |
          USAGE_BUDGET_THRESHOLD_BIT_80 |
          USAGE_BUDGET_THRESHOLD_BIT_100
      )
    ).toEqual(['50%', '80%', '100%']);

    expect(isPooledGroupLimit('llm_cost_usd_per_group_day')).toBe(true);
    expect(isPooledGroupLimit('llm_cost_usd_per_group_month')).toBe(true);
    expect(isUsdBudget({ unit: 'usd_micros', limit_name: 'custom' })).toBe(true);
    expect(isUsdBudget({ unit: 'tokens', limit_name: 'llm_tokens_per_project_day' })).toBe(false);
    expect(formatLimitDisplayName('llm_cost_usd_per_project_day')).toContain('Est.');
  });

  it('evaluates unmeasured-deny mirroring Hub evaluator (cap > 0, blocking, no active override, unpriced > 0)', () => {
    const usdBudget = {
      unit: 'usd_micros',
      limit_name: 'llm_cost_usd_per_project_day',
      cap: 50_000_000,
      unpriced_events: 3,
      token_action: 'pause_new',
      override_until: null as string | null,
      as_of: '2026-12-03T12:00:00Z',
    };
    expect(isBudgetUnmeasuredDenyActive(usdBudget, 'deny')).toBe(true);
    expect(isBudgetUnmeasuredDenyActive(usdBudget, 'allow')).toBe(false);
    expect(isBudgetUnmeasuredDenyActive({ ...usdBudget, cap: null }, 'deny')).toBe(false);
    expect(isBudgetUnmeasuredDenyActive({ ...usdBudget, cap: 0 }, 'deny')).toBe(false);
    expect(
      isBudgetUnmeasuredDenyActive({ ...usdBudget, override_until: '2026-12-03T18:00:00Z' }, 'deny')
    ).toBe(false);
    expect(
      isBudgetUnmeasuredDenyActive({ ...usdBudget, override_until: '2026-12-03T11:00:00Z' }, 'deny')
    ).toBe(true);
    expect(
      isBudgetUnmeasuredDenyActive({ ...usdBudget, token_action: 'notify_only' }, 'deny')
    ).toBe(false);
    expect(isBudgetUnmeasuredDenyActive({ ...usdBudget, unpriced_events: 0 }, 'deny')).toBe(false);
    expect(
      isBudgetUnmeasuredDenyActive(
        {
          ...usdBudget,
          unit: 'tokens',
          limit_name: 'llm_tokens_per_project_day',
        },
        'deny'
      )
    ).toBe(false);
  });
});
