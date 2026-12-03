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
  computeCacheHitRate,
  formatCacheHitRateValue,
  formatCompactUsageToken,
  formatDashboardSourceLabel,
  formatUsageCostDisplay,
  formatUsageCostWindowLabel,
  formatUsageToken,
  formatUsageWindowLabel,
  formatUsdMicros,
  hasPartialDashboardTotals,
  hasUsageCostFields,
  isMeasurementPartial,
} from './usage-format.js';

describe('usage-format helpers', () => {
  it('formats unknown (null/undefined) tokens as em dash, never 0', () => {
    expect(formatUsageToken(null)).toBe('—');
    expect(formatUsageToken(undefined)).toBe('—');
    expect(formatCompactUsageToken(null)).toBe('—');
    expect(formatCompactUsageToken(undefined)).toBe('—');
    expect(formatCompactUsageToken(null, true)).toBe('—');
  });

  it('formats measured zero, exact, compact, partial, and saturated token totals', () => {
    expect(formatUsageToken(0)).toBe('0');
    expect(formatUsageToken(42, 2)).toBe('≥ 42');
    expect(formatUsageToken(42, 0, true)).toBe('42+');
    expect(formatCompactUsageToken(0)).toBe('0');
    expect(formatCompactUsageToken(999)).toBe('999');
    expect(formatCompactUsageToken(1_500)).toBe('1.5K');
    expect(formatCompactUsageToken(2_500_000, true)).toBe('≥ 2.5M');
    expect(formatCompactUsageToken(1_200_000_000, false, true)).toBe('1.2B+');
  });

  it('computes and formats cache hit rate with null, zero, and approximate handling', () => {
    expect(computeCacheHitRate({ input: 12_000, cache_read: 36_000, cache_write: 2_000 })).toBe(
      0.72
    );
    expect(computeCacheHitRate({ input: 100, cache_read: 0, cache_write: 0 })).toBe(0);
    expect(computeCacheHitRate({ input: 0, cache_read: 0, cache_write: 0 })).toBeNull();
    expect(computeCacheHitRate({ input: null, cache_read: 10, cache_write: 0 })).toBeNull();
    expect(computeCacheHitRate({ input: 10, cache_read: null, cache_write: 0 })).toBeNull();
    expect(computeCacheHitRate({ input: 10, cache_read: 0, cache_write: null })).toBeNull();

    expect(formatCacheHitRateValue(null)).toBe('—');
    expect(formatCacheHitRateValue(undefined)).toBe('—');
    expect(formatCacheHitRateValue(Number.NaN)).toBe('—');
    expect(formatCacheHitRateValue(0)).toBe('0.0%');
    expect(formatCacheHitRateValue(0.72)).toBe('72.0%');
    expect(formatCacheHitRateValue(0.72, true)).toBe('≈ 72.0%');
    expect(formatCacheHitRateValue(0.72, false, true)).toBe('≤ 72.0%');
    expect(formatCacheHitRateValue(0.72, true, true)).toBe('≤ 72.0%');
    expect(formatCacheHitRateValue(null, false, true)).toBe('—');
  });

  it('detects partial measurement coverage from status or agent counts', () => {
    expect(isMeasurementPartial(null)).toBe(false);
    expect(isMeasurementPartial({ status: 'measured', unmeasuredAgents: 0, staleAgents: 0 })).toBe(
      false
    );
    expect(isMeasurementPartial({ status: 'measured', unmeasuredAgents: 1, staleAgents: 0 })).toBe(
      true
    );
    expect(isMeasurementPartial({ status: 'measured', unmeasuredAgents: 0, staleAgents: 2 })).toBe(
      true
    );
    expect(isMeasurementPartial({ status: 'partial', unmeasuredAgents: 0, staleAgents: 0 })).toBe(
      true
    );
    expect(isMeasurementPartial({ status: 'stale', unmeasuredAgents: 0, staleAgents: 0 })).toBe(
      true
    );
    expect(
      isMeasurementPartial({ status: 'calls_only', unmeasuredAgents: 0, staleAgents: 0 })
    ).toBe(true);
    expect(
      isMeasurementPartial({ status: 'unmeasured', unmeasuredAgents: 0, staleAgents: 0 })
    ).toBe(false);
  });

  it('formats dashboard source and granularity labels unobtrusively', () => {
    expect(formatDashboardSourceLabel(undefined)).toBeNull();
    expect(formatDashboardSourceLabel('cloud_monitoring')).toBe('Cloud Monitoring');
    expect(formatDashboardSourceLabel('hub_rollups', 'hour', 'America/Chicago')).toBe(
      'Hub rollups · Local-day buckets'
    );
    expect(formatDashboardSourceLabel('hub_rollups', 'day', 'UTC')).toBe(
      'Hub rollups · Daily (UTC)'
    );
    expect(formatDashboardSourceLabel('hub_rollups', 'day', 'America/Chicago')).toBe(
      'Hub rollups · Daily'
    );
  });

  it('detects partial dashboard totals when a summable component bucket is null', () => {
    expect(hasPartialDashboardTotals(null)).toBe(false);
    expect(
      hasPartialDashboardTotals({
        input: 100,
        output: 50,
        cacheRead: 200,
        cacheWrite: 10,
        cacheWrite1h: null,
        reasoning: null,
        summableTokens: 360,
        cacheHitRate: 200 / 310,
      })
    ).toBe(false);
    expect(
      hasPartialDashboardTotals({
        input: 100,
        output: 50,
        cacheRead: 200,
        cacheWrite: null,
        cacheWrite1h: null,
        reasoning: null,
        summableTokens: 350,
        cacheHitRate: null,
      })
    ).toBe(true);
    expect(
      hasPartialDashboardTotals({
        input: null,
        output: null,
        cacheRead: null,
        cacheWrite: null,
        cacheWrite1h: null,
        reasoning: null,
        summableTokens: null,
        cacheHitRate: null,
      })
    ).toBe(false);
  });

  it('formats scoped usage window labels from producer-shaped day-snapped since/until timestamps', () => {
    // Hub default 30d window: since = UTC midnight 29 days back, until = now (e.g. 03:00 UTC or 23:59 UTC).
    expect(
      formatUsageWindowLabel({
        since: '2026-10-29T00:00:00Z',
        until: '2026-11-27T03:00:00Z',
      })
    ).toBe('Tokens (30d)');
    expect(
      formatUsageWindowLabel({
        since: '2026-10-29T00:00:00Z',
        until: '2026-11-27T23:59:59Z',
      })
    ).toBe('Tokens (30d)');
    expect(
      formatUsageWindowLabel({
        since: '2026-10-28T00:00:00Z',
        until: '2026-11-27T00:00:00Z',
      })
    ).toBe('Tokens (30d)');
    expect(
      formatUsageWindowLabel({
        since: '2026-11-21T00:00:00Z',
        until: '2026-11-27T03:00:00Z',
      })
    ).toBe('Tokens (7d)');
    expect(formatUsageWindowLabel(null)).toBe('Tokens (window)');
  });

  describe('formatUsdMicros (decimal-safe BigInt USD formatter)', () => {
    it('renders null, undefined, and non-finite inputs as unknown em-dash', () => {
      expect(formatUsdMicros(null)).toBe('—');
      expect(formatUsdMicros(undefined)).toBe('—');
      expect(formatUsdMicros(Number.NaN)).toBe('—');
      expect(formatUsdMicros(Number.POSITIVE_INFINITY)).toBe('—');
    });

    it('formats zero, sub-cent, and half-up rounding boundaries accurately', () => {
      expect(formatUsdMicros(0)).toBe('$0.00');
      expect(formatUsdMicros(1)).toBe('< $0.0001');
      expect(formatUsdMicros(49)).toBe('< $0.0001');
      expect(formatUsdMicros(50)).toBe('$0.0001');
      expect(formatUsdMicros(150)).toBe('$0.0002');
      expect(formatUsdMicros(9_949)).toBe('$0.0099');
      expect(formatUsdMicros(9_950)).toBe('$0.01');
      expect(formatUsdMicros(10_000)).toBe('$0.01');
      expect(formatUsdMicros(14_999)).toBe('$0.01');
      expect(formatUsdMicros(15_000)).toBe('$0.02');
      expect(formatUsdMicros(3_425_000)).toBe('$3.43');
      expect(formatUsdMicros(1_234_567_890)).toBe('$1,234.57');
    });

    it('handles negative values, saturated suffix, and large BigInt micros without float drift', () => {
      expect(formatUsdMicros(-25)).toBe('> -$0.0001');
      expect(formatUsdMicros(-15_000)).toBe('-$0.02');
      expect(formatUsdMicros(3_425_000, { saturated: true })).toBe('$3.43+');
      expect(formatUsdMicros(9_223_372_036_854_775_807n)).toBe('$9,223,372,036,854.78');
      expect(formatUsdMicros(9_007_199_254_745_000n)).toBe('$9,007,199,254.75');
    });
  });

  describe('hasUsageCostFields & formatUsageCostDisplay', () => {
    it('returns false/null when API omits cost fields', () => {
      expect(hasUsageCostFields(null)).toBe(false);
      expect(hasUsageCostFields({})).toBe(false);
      expect(formatUsageCostDisplay({})).toBeNull();
    });

    it('formats complete cost_usd_micros cleanly', () => {
      expect(
        formatUsageCostDisplay({
          cost_usd_micros: 1_250_000,
          cost_priced_subtotal_usd_micros: 1_250_000,
          cost_unpriced_tokens: 0,
          cost_unpriced_events: 0,
        })
      ).toEqual({
        value: '$1.25',
        partial: false,
        detail: null,
        pricedSubtotal: null,
      });
    });

    it('formats partial unpriced tokens with and without priced subtotal', () => {
      expect(
        formatUsageCostDisplay({
          cost_usd_micros: null,
          cost_priced_subtotal_usd_micros: 12_840_000,
          cost_unpriced_tokens: 48_500,
          cost_unpriced_events: 6,
        })
      ).toEqual({
        value: '—',
        partial: true,
        detail: 'partial: 48,500 unpriced tokens (priced subtotal $12.84)',
        pricedSubtotal: '$12.84',
      });

      expect(
        formatUsageCostDisplay({
          cost_usd_micros: null,
          cost_priced_subtotal_usd_micros: 0,
          cost_unpriced_tokens: 1,
          cost_unpriced_events: 1,
        })
      ).toEqual({
        value: '—',
        partial: true,
        detail: 'partial: 1 unpriced token',
        pricedSubtotal: null,
      });
    });

    it('formats unpriced events (0 tokens) and unmetered events honestly', () => {
      expect(
        formatUsageCostDisplay({
          cost_usd_micros: null,
          cost_priced_subtotal_usd_micros: 500_000,
          cost_unpriced_tokens: 0,
          cost_unpriced_events: 2,
        })
      ).toEqual({
        value: '—',
        partial: true,
        detail: 'partial: 2 unpriced events (priced subtotal $0.50)',
        pricedSubtotal: '$0.50',
      });

      expect(
        formatUsageCostDisplay({
          cost_usd_micros: null,
          cost_priced_subtotal_usd_micros: 0,
          cost_unpriced_tokens: 0,
          cost_unpriced_events: 0,
        })
      ).toEqual({
        value: '—',
        partial: true,
        detail: 'partial: unmetered events',
        pricedSubtotal: null,
      });
    });

    it('formats Est. Cost window labels', () => {
      expect(
        formatUsageCostWindowLabel({
          since: '2026-10-29T00:00:00Z',
          until: '2026-11-27T03:00:00Z',
        })
      ).toBe('Est. Cost (30d)');
      expect(formatUsageCostWindowLabel(null)).toBe('Est. Cost');
    });
  });
});
