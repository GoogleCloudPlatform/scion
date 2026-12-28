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
  BUDGET_UNIT_QUOTA_MILLIS,
  BUDGET_UNIT_TOKENS,
  BUDGET_UNIT_USD_MICROS,
  computeWeeklyQuotaPacing,
  formatBudgetAmount,
  formatBudgetCoverageDetail,
  formatBudgetExact,
  formatLimitDisplayName,
  formatMicrosToUsdInput,
  formatNotifiedThresholds,
  formatQuotaMillisToUnits,
  formatQuotaUnitsInput,
  isBudgetResourceType,
  isBudgetUnmeasuredDenyActive,
  isLLMUnitsResourceType,
  isPooledGroupLimit,
  isQuotaBudget,
  isQuotaMillisUnit,
  isUsdBudget,
  MAX_INT64_MICROS,
  parseQuotaUnitsToMillis,
  parseUsdToMicros,
  RESOURCE_TYPE_LLM_UNITS,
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

describe('weighted quota helpers (quota_millis)', () => {
  it('identifies llm_units resource type, quota_millis unit, and display name', () => {
    expect(isLLMUnitsResourceType(RESOURCE_TYPE_LLM_UNITS)).toBe(true);
    expect(isLLMUnitsResourceType('llm_tokens')).toBe(false);
    expect(isBudgetResourceType(RESOURCE_TYPE_LLM_UNITS)).toBe(true);
    expect(isQuotaMillisUnit(BUDGET_UNIT_QUOTA_MILLIS)).toBe(true);
    expect(isQuotaMillisUnit(BUDGET_UNIT_TOKENS)).toBe(false);
    expect(isQuotaBudget({ unit: 'quota_millis', limit_name: 'custom' })).toBe(true);
    expect(isQuotaBudget({ unit: undefined, limit_name: 'llm_units_per_user_week' })).toBe(true);
    expect(isQuotaBudget({ unit: 'tokens', limit_name: 'llm_tokens_per_user_day' })).toBe(false);
    expect(formatLimitDisplayName('llm_units_per_user_week')).toBe('Personal Weekly Quota');
  });

  it('formats quota_millis amounts and exact strings as weighted quota units (never tokens)', () => {
    expect(formatQuotaMillisToUnits(340_000)).toBe('340');
    expect(formatQuotaMillisToUnits(340_250)).toBe('340.25');
    expect(formatQuotaMillisToUnits(340_000, { fixedDecimals: true })).toBe('340.000');
    expect(formatQuotaUnitsInput(1_234_500)).toBe('1234.5');

    expect(formatBudgetAmount(340_000, BUDGET_UNIT_QUOTA_MILLIS)).toBe('340 units');
    expect(formatBudgetAmount(340_000, BUDGET_UNIT_QUOTA_MILLIS, { partial: true })).toBe(
      '≥ 340 units'
    );
    expect(formatBudgetAmount(340_000, BUDGET_UNIT_QUOTA_MILLIS, { saturated: true })).toBe(
      '340+ units'
    );
    expect(
      formatBudgetAmount(0, BUDGET_UNIT_QUOTA_MILLIS, {
        exact: '9223372036854775000',
      })
    ).toBe('9,223,372,036,854,775 units');

    const exactStr = formatBudgetExact(340_000, BUDGET_UNIT_QUOTA_MILLIS, { exact: '340000' });
    expect(exactStr).toBe('340.000 units');
    expect(exactStr).not.toContain('tokens');
  });

  it('parses quota units to millis with JS safe-integer range enforcement', () => {
    expect(parseQuotaUnitsToMillis('0')).toEqual({ ok: true, millis: 0 });
    expect(parseQuotaUnitsToMillis('340')).toEqual({ ok: true, millis: 340_000 });
    expect(parseQuotaUnitsToMillis('340.125')).toEqual({ ok: true, millis: 340_125 });
    expect(parseQuotaUnitsToMillis('-1').ok).toBe(false);
    expect(parseQuotaUnitsToMillis('1.2345').ok).toBe(false);
    expect(parseQuotaUnitsToMillis('9007199254740.992').ok).toBe(false);
    expect(parseQuotaUnitsToMillis('9007199254740.991')).toEqual({
      ok: true,
      millis: Number.MAX_SAFE_INTEGER,
    });
  });

  it('computes weekly pacing for the Tuesday worked example (50% used at 25% of week elapsed)', () => {
    const pacing = computeWeeklyQuotaPacing({
      consumed: 50_000,
      consumed_exact: '50000',
      cap: 100_000,
      cap_exact: '100000',
      window_start_utc: '2026-12-28T00:00:00Z', // Monday 00:00 UTC
      window_end_utc: '2027-01-04T00:00:00Z', // Next Monday 00:00 UTC
      as_of: '2026-12-29T18:00:00Z', // Tuesday 18:00 UTC (42 / 168 h = 25%)
      token_action: 'pause_new',
    });
    expect(pacing).toEqual({
      percentUsed: 50,
      percentElapsed: 25,
      remainingMillis: 50_000n,
      overMillis: 0n,
      nextThresholdPercent: 80,
      nextThresholdConsequence: '80% warning notice',
    });
  });

  it('computes remaining/over amounts and 50/80/100 next thresholds accurately', () => {
    const base = {
      cap: 100_000,
      window_start_utc: '2026-12-28T00:00:00Z',
      window_end_utc: '2027-01-04T00:00:00Z',
      as_of: '2026-12-31T12:00:00Z', // 50% elapsed
      token_action: 'pause_new',
    };

    const under50 = computeWeeklyQuotaPacing({ ...base, consumed: 20_000 });
    expect(under50?.nextThresholdPercent).toBe(50);
    expect(under50?.nextThresholdConsequence).toBe('50% warning notice');
    expect(under50?.remainingMillis).toBe(80_000n);

    const under100 = computeWeeklyQuotaPacing({ ...base, consumed: 85_000 });
    expect(under100?.nextThresholdPercent).toBe(100);
    expect(under100?.nextThresholdConsequence).toBe('100% — Pause new launches');
    expect(under100?.remainingMillis).toBe(15_000n);

    const overCap = computeWeeklyQuotaPacing({ ...base, consumed: 112_500 });
    expect(overCap?.percentUsed).toBe(113);
    expect(overCap?.remainingMillis).toBe(0n);
    expect(overCap?.overMillis).toBe(12_500n);
    expect(overCap?.nextThresholdPercent).toBeNull();
    expect(overCap?.nextThresholdConsequence).toBe('At cap — Pause new launches');

    expect(computeWeeklyQuotaPacing({ ...base, cap: null, consumed: 10_000 })).toBeNull();
  });

  it('formats quota partial coverage detail without referencing dollar pricing', () => {
    const detail = formatBudgetCoverageDetail({
      unit: BUDGET_UNIT_QUOTA_MILLIS,
      limit_name: 'llm_units_per_user_week',
      coverage: 'partial',
      unmetered_events: 2,
    });
    expect(detail).toContain('weighted usage is a lower bound');
    expect(detail).toContain('2 unmetered events');
    expect(detail).not.toContain('priced');
  });
});
