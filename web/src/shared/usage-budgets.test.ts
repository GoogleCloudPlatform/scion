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

import { describe, it, expect, vi, afterEach } from 'vitest';
import {
  BUDGET_UNIT_QUOTA_MILLIS,
  BUDGET_UNIT_TOKENS,
  BUDGET_UNIT_USD_MICROS,
  BudgetForegroundPoller,
  budgetUsagePercent,
  computeContextPacingSummary,
  computeWeeklyQuotaPacing,
  computeWorkedQuotaExample,
  floorPercentUsed,
  formatBudgetAmount,
  formatBudgetCoverageDetail,
  formatBudgetExact,
  formatEntitlementPreview,
  formatInterventionReason,
  formatLimitDisplayName,
  formatMicrosToUsdInput,
  formatNotifiedThresholds,
  formatQuotaMillisToUnits,
  formatQuotaUnitsInput,
  getCollectionStatus,
  getOperationalQuotaRuleShape,
  interventionStatusDisplay,
  isBlockingTokenAction,
  isBudgetCanBlock,
  isBudgetResourceType,
  isBudgetUnmeasuredDenyActive,
  isLLMUnitsResourceType,
  isPooledGroupLimit,
  isQuotaBudget,
  isQuotaMillisUnit,
  isUsdBudget,
  MAX_INT64_MICROS,
  parseQuotaUnitsToMillis,
  parseQuotaWeightDecimal,
  parseUsdToMicros,
  RESOURCE_TYPE_LLM_UNITS,
  tokenActionBadgeVariant,
  tokenActionConsequence,
  tokenActionLabel,
  USAGE_BUDGET_THRESHOLD_BIT_100,
  USAGE_BUDGET_THRESHOLD_BIT_50,
  USAGE_BUDGET_THRESHOLD_BIT_80,
  type UsageBudgetEntry,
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
      periodLabel: 'week',
      nextThresholdPercent: 80,
      nextThresholdConsequence: '80% warning notice',
    });
  });

  it('floors percentages below unreached thresholds (496/1000 -> 49%, 799/1000 -> 79%, 999/1000 -> 99%)', () => {
    expect(floorPercentUsed(496n, 1000n)).toBe(49);
    expect(floorPercentUsed(500n, 1000n)).toBe(50);
    expect(floorPercentUsed(799n, 1000n)).toBe(79);
    expect(floorPercentUsed(800n, 1000n)).toBe(80);
    expect(floorPercentUsed(999n, 1000n)).toBe(99);
    expect(floorPercentUsed(1000n, 1000n)).toBe(100);
    expect(floorPercentUsed(1125n, 1000n)).toBe(112);

    expect(budgetUsagePercent(496, 1000)).toBe(49);
    expect(budgetUsagePercent(799, 1000)).toBe(79);
    expect(budgetUsagePercent(999, 1000)).toBe(99);
    expect(budgetUsagePercent(1000, 1000)).toBe(100);
    expect(
      budgetUsagePercent(0, 0, {
        consumed_exact: '496000000000000000',
        cap_exact: '1000000000000000000',
      })
    ).toBe(49);

    const pacing496 = computeWeeklyQuotaPacing({
      consumed: 496_000,
      cap: 1_000_000,
      window_start_utc: '2026-12-28T00:00:00Z',
      window_end_utc: '2027-01-04T00:00:00Z',
      as_of: '2026-12-29T18:00:00Z',
      token_action: 'pause_new',
    });
    expect(pacing496?.percentUsed).toBe(49);
    expect(pacing496?.nextThresholdPercent).toBe(50);
  });

  it('computes Tuesday overlap & pacing summary with tightest blocking quota and ignores notify-only rows', () => {
    const baseWindow = {
      unit: BUDGET_UNIT_QUOTA_MILLIS,
      window_start_utc: '2026-12-28T00:00:00Z',
      window_end_utc: '2027-01-04T00:00:00Z',
      as_of: '2026-12-29T18:00:00Z',
      state: 'ok',
      thresholds_notified: 0,
      override_until: null,
      state_version: 1,
      limit_definition_id: 'def-1',
    };
    const samPersonal: UsageBudgetEntry = {
      ...baseWindow,
      limit_name: 'llm_units_per_user_week',
      scope_kind: 'user',
      scope_id: 'sam',
      consumed: 50_000,
      consumed_exact: '50000',
      cap: 100_000,
      cap_exact: '100000',
      token_action: 'pause_new',
      can_block: true,
    };
    const researchTeam: UsageBudgetEntry = {
      ...baseWindow,
      limit_name: 'llm_units_per_group_week',
      scope_kind: 'group',
      scope_id: 'grp-research',
      group_name: 'Research',
      consumed: 30_000,
      consumed_exact: '30000',
      cap: 100_000,
      cap_exact: '100000',
      token_action: 'pause_new',
      can_block: true,
    };
    const designTeam: UsageBudgetEntry = {
      ...baseWindow,
      limit_name: 'llm_units_per_group_week',
      scope_kind: 'group',
      scope_id: 'grp-design',
      group_name: 'Design',
      consumed: 30_000,
      consumed_exact: '30000',
      cap: 80_000,
      cap_exact: '80000',
      token_action: 'pause_new',
      can_block: true,
    };
    const atlasProject: UsageBudgetEntry = {
      ...baseWindow,
      limit_name: 'llm_units_per_project_week',
      scope_kind: 'project',
      scope_id: 'proj-atlas',
      consumed: 30_000,
      consumed_exact: '30000',
      cap: 40_000,
      cap_exact: '40000',
      token_action: 'pause_new',
      can_block: true,
    };
    // Notify-only row with only 5 left must NOT constrain tightest blocking quota.
    const shadowTeam: UsageBudgetEntry = {
      ...baseWindow,
      limit_name: 'llm_units_per_group_week',
      scope_kind: 'group',
      scope_id: 'grp-shadow',
      group_name: 'Shadow',
      consumed: 35_000,
      consumed_exact: '35000',
      cap: 40_000,
      cap_exact: '40000',
      token_action: 'notify_only',
      can_block: false,
    };
    // USD row must never be compared against quota units.
    const usdRow: UsageBudgetEntry = {
      ...baseWindow,
      unit: BUDGET_UNIT_USD_MICROS,
      limit_name: 'llm_cost_usd_per_project_week',
      scope_kind: 'project',
      scope_id: 'proj-atlas',
      consumed: 9_999,
      cap: 10_000,
      token_action: 'pause_new',
      can_block: true,
    };

    const summary = computeContextPacingSummary(
      samPersonal,
      [samPersonal, researchTeam, designTeam, atlasProject, shadowTeam, usdRow],
      { contextProjectName: 'Atlas' }
    );
    expect(summary).not.toBeNull();
    expect(summary?.summaryLine).toBe(
      '50% used · 25% of week elapsed · 50 left · 10 left in Atlas'
    );
    expect(summary?.tightestCaption).toBe('Tightest blocking quota for this context: Atlas');
    expect(summary?.tightest?.remainingMillis).toBe(10_000n);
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
    expect(overCap?.percentUsed).toBe(112);
    expect(overCap?.remainingMillis).toBe(0n);
    expect(overCap?.overMillis).toBe(12_500n);
    expect(overCap?.nextThresholdPercent).toBeNull();
    expect(overCap?.nextThresholdConsequence).toBe('At cap — Pause new launches');

    expect(computeWeeklyQuotaPacing({ ...base, cap: null, consumed: 10_000 })).toBeNull();
  });

  it('formats quota partial coverage detail labeling unmetered_calls as calls (never events)', () => {
    const detail = formatBudgetCoverageDetail({
      unit: BUDGET_UNIT_QUOTA_MILLIS,
      limit_name: 'llm_units_per_user_week',
      coverage: 'partial',
      unmetered_calls: 2,
    });
    expect(detail).toContain('weighted usage is a lower bound');
    expect(detail).toContain('2 unmetered calls');
    expect(detail).not.toContain('unmetered events');
    expect(detail).not.toContain('priced');
  });

  it('separates collection completeness from enforcement state (can_block)', () => {
    const collectingBlocking = {
      cap: 100_000,
      token_action: 'pause_new',
      override_until: null,
      as_of: '2026-12-29T18:00:00Z',
      observation_started_at: '2026-12-29T00:00:00Z',
      collection_complete: false,
      had_gap: true,
      can_block: true,
    };
    expect(isBudgetCanBlock(collectingBlocking)).toBe(true);
    expect(getCollectionStatus(collectingBlocking)).toEqual({
      collecting: true,
      observationStartedAt: '2026-12-29T00:00:00Z',
      hadGap: true,
    });

    expect(
      isBudgetCanBlock({
        ...collectingBlocking,
        can_block: false,
        token_action: 'notify_only',
      })
    ).toBe(false);
  });

  it('validates quota weight decimals and computes the 340-unit worked example', () => {
    expect(parseQuotaWeightDecimal('1')).toEqual({ ok: true, millis: 1000, canonical: '1.000' });
    expect(parseQuotaWeightDecimal('0.001')).toEqual({ ok: true, millis: 1, canonical: '0.001' });
    expect(parseQuotaWeightDecimal('1000.000')).toEqual({
      ok: true,
      millis: 1_000_000,
      canonical: '1000.000',
    });
    expect(parseQuotaWeightDecimal('0').ok).toBe(false);
    expect(parseQuotaWeightDecimal('-1').ok).toBe(false);
    expect(parseQuotaWeightDecimal('1000.001').ok).toBe(false);
    expect(parseQuotaWeightDecimal('1.2345').ok).toBe(false);
    expect(parseQuotaWeightDecimal('1e2').ok).toBe(false);

    const example = computeWorkedQuotaExample({
      input: '1',
      output: '5',
      cache_read: '0.05',
      cache_write: '1.25',
    });
    expect(example.valid).toBe(true);
    expect(example.inputMillis).toBe(100_000n);
    expect(example.outputMillis).toBe(100_000n);
    expect(example.cacheReadMillis).toBe(40_000n);
    expect(example.cacheWriteMillis).toBe(100_000n);
    expect(example.totalMillis).toBe(340_000n);
  });

  it('enforces guided grant shapes and Each direct member vs Shared by effective members labels', () => {
    const userRule = getOperationalQuotaRuleShape('llm_units_per_user_week');
    expect(userRule?.allowedScopes).toEqual(['system']);
    expect(userRule?.groupMembershipLabel).toBe('Each direct member');

    const teamRule = getOperationalQuotaRuleShape('llm_units_per_group_week');
    expect(teamRule?.allowedSubjects).toEqual(['group']);
    expect(teamRule?.groupMembershipLabel).toBe('Shared by effective members');
    expect(isPooledGroupLimit('llm_units_per_group_week')).toBe(true);

    const agentRule = getOperationalQuotaRuleShape('llm_units_per_agent_week');
    expect(agentRule?.allowedSubjects).toEqual(['system_default']);
    expect(agentRule?.requiresExplicitProjectChoice).toBe(true);

    const directPreview = formatEntitlementPreview({
      limitName: 'llm_units_per_user_week',
      resourceType: RESOURCE_TYPE_LLM_UNITS,
      subjectType: 'group',
      subjectId: 'grp-eng',
      scopeType: 'system',
      scopeId: '',
      amountLabel: '100 units',
      isUnlimited: false,
      tokenAction: 'pause_new',
    });
    expect(directPreview).toContain('Each direct member of group grp-eng');

    const teamPreview = formatEntitlementPreview({
      limitName: 'llm_units_per_group_week',
      resourceType: RESOURCE_TYPE_LLM_UNITS,
      subjectType: 'group',
      subjectId: 'grp-research',
      scopeType: 'project',
      scopeId: 'atlas',
      amountLabel: '100 units',
      isUnlimited: false,
      tokenAction: 'pause_new',
    });
    expect(teamPreview).toContain('Shared by effective members');
    expect(teamPreview).toContain('in project atlas');

    const agentUnlimited = formatEntitlementPreview({
      limitName: 'llm_units_per_agent_week',
      resourceType: RESOURCE_TYPE_LLM_UNITS,
      subjectType: 'system_default',
      subjectId: '',
      scopeType: 'project',
      scopeId: 'atlas',
      amountLabel: 'unlimited',
      isUnlimited: true,
      tokenAction: 'pause_new',
    });
    expect(agentUnlimited).toContain('explicitly unlimited (0');
    expect(agentUnlimited).toContain('distinct from inheriting');
  });
});

describe('BudgetForegroundPoller', () => {
  afterEach(() => {
    vi.useRealTimers();
    Object.defineProperty(document, 'hidden', { configurable: true, value: false });
  });

  it('polls on interval, suppresses when document.hidden is true, and refreshes on focus', async () => {
    vi.useFakeTimers();
    const onRefresh = vi.fn();
    const poller = new BudgetForegroundPoller({
      intervalMs: 10_000,
      jitterMs: 0,
      onRefresh,
    });
    poller.start();

    await vi.advanceTimersByTimeAsync(10_000);
    expect(onRefresh).toHaveBeenCalledTimes(1);

    // Hide tab -> no polling
    Object.defineProperty(document, 'hidden', { configurable: true, value: true });
    document.dispatchEvent(new Event('visibilitychange'));
    await vi.advanceTimersByTimeAsync(30_000);
    expect(onRefresh).toHaveBeenCalledTimes(1);

    // Show tab -> immediate refresh
    Object.defineProperty(document, 'hidden', { configurable: true, value: false });
    document.dispatchEvent(new Event('visibilitychange'));
    expect(onRefresh).toHaveBeenCalledTimes(2);

    // Focus -> immediate refresh
    window.dispatchEvent(new Event('focus'));
    expect(onRefresh).toHaveBeenCalledTimes(3);

    poller.stop();
  });
});

describe('stop_and_pause and intervention helpers', () => {
  it('classifies blocking actions and formats stop_and_pause distinct from suspend_and_pause', () => {
    expect(isBlockingTokenAction('pause_new')).toBe(true);
    expect(isBlockingTokenAction('suspend_and_pause')).toBe(true);
    expect(isBlockingTokenAction('stop_and_pause')).toBe(true);
    expect(isBlockingTokenAction(undefined)).toBe(true);
    expect(isBlockingTokenAction('notify_only')).toBe(false);

    expect(tokenActionLabel('stop_and_pause')).toBe('Stop & pause');
    expect(tokenActionBadgeVariant('stop_and_pause')).toBe('danger');
    expect(tokenActionConsequence('stop_and_pause')).toContain('loses in-memory state');
    expect(tokenActionConsequence('suspend_and_pause')).toContain('resumable');
    expect(tokenActionConsequence('pause_new')).toContain('Blocks new launches only');
    expect(tokenActionConsequence('notify_only')).toContain('alerts only');

    const stopPreview = formatEntitlementPreview({
      limitName: 'llm_units_per_project_week',
      resourceType: RESOURCE_TYPE_LLM_UNITS,
      subjectType: 'system_default',
      subjectId: '',
      scopeType: 'project',
      scopeId: 'proj-atlas',
      amountLabel: '40 units',
      isUnlimited: false,
      tokenAction: 'stop_and_pause',
    });
    expect(stopPreview).toContain('Stop & pause');
    expect(stopPreview).toContain('loses in-memory state');
    expect(stopPreview).toContain('~30s grace');

    const suspendPreview = formatEntitlementPreview({
      limitName: 'llm_units_per_project_week',
      resourceType: RESOURCE_TYPE_LLM_UNITS,
      subjectType: 'system_default',
      subjectId: '',
      scopeType: 'project',
      scopeId: 'proj-atlas',
      amountLabel: '40 units',
      isUnlimited: false,
      tokenAction: 'suspend_and_pause',
    });
    expect(suspendPreview).toContain('Suspend & pause');
    expect(suspendPreview).toContain('resumable');
  });

  it('keeps can_block=true distinct from collection_complete=false for stop_and_pause rows', () => {
    const budget: UsageBudgetEntry = {
      id: 'b-stop-collecting',
      limit_definition_id: 'def-1',
      limit_name: 'llm_units_per_group_week',
      unit: BUDGET_UNIT_QUOTA_MILLIS,
      scope_kind: 'group',
      scope_id: 'grp-research',
      window_start_utc: '2026-12-28T00:00:00Z',
      window_end_utc: '2027-01-04T00:00:00Z',
      cap: 40_000,
      cap_exact: '40000',
      token_action: 'stop_and_pause',
      consumed: 35_000,
      consumed_exact: '35000',
      can_block: true,
      collection_complete: false,
      had_gap: false,
      state: 'warn',
      thresholds_notified: 1,
      override_until: null,
      state_version: 1,
      as_of: '2026-12-29T18:00:00Z',
    };
    expect(isBudgetCanBlock(budget)).toBe(true);
    expect(getCollectionStatus(budget)?.collecting).toBe(true);
    expect(computeWeeklyQuotaPacing(budget)?.nextThresholdConsequence).toBe('100% — Stop & pause');
  });

  it('maps intervention statuses and reasons cleanly', () => {
    expect(interventionStatusDisplay('pending')).toEqual({ variant: 'warning', label: 'Pending' });
    expect(interventionStatusDisplay('succeeded')).toEqual({
      variant: 'success',
      label: 'Succeeded',
    });
    expect(interventionStatusDisplay('skipped')).toEqual({ variant: 'neutral', label: 'Skipped' });
    expect(interventionStatusDisplay('cancelled')).toEqual({
      variant: 'neutral',
      label: 'Cancelled',
    });
    expect(interventionStatusDisplay('failed')).toEqual({ variant: 'danger', label: 'Failed' });

    expect(formatInterventionReason('never_suspend')).toContain('never_suspend');
    expect(formatInterventionReason('cannot_suspend: unsupported')).toContain(
      'cannot_suspend: unsupported'
    );
    expect(formatInterventionReason('no_longer_applicable')).toContain('No longer applicable');
    expect(formatInterventionReason('system_stop_blocked')).toContain('system_stop_blocked');
    expect(formatInterventionReason('agent_not_running:stopped')).toContain(
      'agent_not_running:stopped'
    );
    expect(formatInterventionReason('already_stopped')).toContain('already_stopped');
    expect(formatInterventionReason('')).toBe('');
  });
});
