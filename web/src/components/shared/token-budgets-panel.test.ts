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

import { describe, it, expect, vi, beforeAll, afterEach } from 'vitest';
import type { ScionTokenBudgetsPanel } from './token-budgets-panel.js';
import {
  formatTokenAmount,
  type GroupBudgetItem,
  type UsageBudgetEntry,
} from '../../shared/usage-budgets.js';
import {
  resetServerFlagStateForTests,
  setFeatureFlag,
  TOKENOMICS_OPERATIONAL_QUOTAS_FLAG,
  TOKENOMICS_PRICING_FLAG,
  TOKENOMICS_TOKEN_BUDGETS_FLAG,
  TOKENOMICS_USAGE_LEDGER_FLAG,
} from '../../utils/feature-flags.js';

function makeBudget(overrides: Partial<UsageBudgetEntry> = {}): UsageBudgetEntry {
  return {
    id: 'budget-1',
    limit_definition_id: 'def-1',
    limit_name: 'llm_tokens_per_project_day',
    scope_kind: 'project',
    scope_id: 'proj-1',
    window_start_utc: '2026-11-28T00:00:00Z',
    window_end_utc: '2026-11-29T00:00:00Z',
    cap: 1_000_000,
    token_action: 'pause_new',
    consumed: 250_000,
    state: 'ok',
    thresholds_notified: 0,
    override_until: null,
    state_version: 3,
    as_of: '2026-11-28T12:00:00Z',
    ...overrides,
  };
}

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

describe('scion-token-budgets-panel', () => {
  let el: ScionTokenBudgetsPanel | null = null;

  beforeAll(async () => {
    await import('./token-budgets-panel.js');
  }, 60_000);

  afterEach(() => {
    el?.remove();
    el = null;
    localStorage.clear();
    resetServerFlagStateForTests();
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
  });

  it('renders ok, warn, and exhausted state badges and unlimited caps', async () => {
    el = document.createElement('scion-token-budgets-panel') as ScionTokenBudgetsPanel;
    el.budgets = [
      makeBudget({ id: 'b-ok', state: 'ok', consumed: 200_000, cap: 1_000_000 }),
      makeBudget({
        id: 'b-warn',
        limit_name: 'llm_tokens_per_project_month',
        state: 'warn',
        consumed: 850_000,
        cap: 1_000_000,
        token_action: 'suspend_and_pause',
      }),
      makeBudget({
        id: 'b-exh',
        limit_name: 'llm_tokens_per_user_day',
        state: 'exhausted',
        consumed: 1_200_000,
        cap: 1_000_000,
        token_action: 'notify_only',
      }),
      makeBudget({
        id: '',
        limit_name: 'llm_tokens_per_user_month',
        state: 'ok',
        consumed: 50_000,
        cap: null,
      }),
    ];
    document.body.appendChild(el);
    await el.updateComplete;

    const badges = Array.from(
      el.shadowRoot?.querySelectorAll('[data-testid="budget-state-badge"]') ?? []
    );
    expect(badges.map((b) => b.getAttribute('data-state'))).toEqual([
      'ok',
      'warn',
      'exhausted',
      'ok',
    ]);
    expect(badges.map((b) => b.getAttribute('variant'))).toEqual([
      'success',
      'warning',
      'danger',
      'success',
    ]);

    const unlimited = el.shadowRoot?.querySelector('[data-testid="budget-cap-unlimited"]');
    expect(unlimited?.textContent).toContain('Unlimited');

    const progressBars = el.shadowRoot?.querySelectorAll('sl-progress-bar');
    // Only the 3 finite-cap rows get a progress bar; unlimited row has none.
    expect(progressBars?.length).toBe(3);
  });

  it('submits override with state_version and If-Match and handles 412 conflict', async () => {
    const fetchMock = vi
      .fn()
      .mockResolvedValueOnce(jsonResponse({ error: 'conflict' }, 412))
      .mockResolvedValueOnce(jsonResponse(makeBudget({ state_version: 4 }), 200));
    vi.stubGlobal('fetch', fetchMock);

    el = document.createElement('scion-token-budgets-panel') as ScionTokenBudgetsPanel;
    el.budgets = [makeBudget({ state: 'exhausted', consumed: 1_000_000, state_version: 7 })];
    el.canOverride = true;
    el.overrideEndpointBase = '/api/v1/projects/proj-1/usage/budgets';
    const refreshSpy = vi.fn();
    el.addEventListener('budgets-refresh', refreshSpy);
    document.body.appendChild(el);
    await el.updateComplete;

    // Open override dialog
    const openBtn = el.shadowRoot?.querySelector(
      '[data-testid="budget-override-btn"]'
    ) as HTMLElement;
    expect(openBtn).not.toBeNull();
    openBtn.click();
    await el.updateComplete;

    // Submit -> hits 412 conflict
    const submitBtn = el.shadowRoot?.querySelector(
      '[data-testid="budget-override-submit-btn"]'
    ) as HTMLElement;
    submitBtn.click();
    await vi.waitFor(() => {
      expect(fetchMock).toHaveBeenCalledTimes(1);
    });
    await el.updateComplete;

    const [url, init] = fetchMock.mock.calls[0] as [string, RequestInit];
    expect(url).toBe('/api/v1/projects/proj-1/usage/budgets/budget-1:override');
    expect(init.method).toBe('POST');
    const headers = init.headers as Record<string, string>;
    expect(headers['If-Match']).toBe('"7"');
    const parsedBody = JSON.parse(typeof init.body === 'string' ? init.body : '{}') as {
      override_until: string;
      state_version: number;
    };
    expect(parsedBody.state_version).toBe(7);
    expect(typeof parsedBody.override_until).toBe('string');

    // 412 should surface error and request refresh
    await vi.waitFor(() => {
      const errAlert = el?.shadowRoot?.querySelector('[data-testid="budget-override-error"]');
      expect(errAlert?.textContent).toContain('version conflict');
    });
    expect(refreshSpy).toHaveBeenCalledTimes(1);
  });

  it('clears active override with explicit null override_until and handles 428', async () => {
    const fetchMock = vi
      .fn()
      .mockResolvedValueOnce(jsonResponse({ error: 'precondition required' }, 428))
      .mockResolvedValueOnce(jsonResponse(makeBudget({ override_until: null }), 200));
    vi.stubGlobal('fetch', fetchMock);

    el = document.createElement('scion-token-budgets-panel') as ScionTokenBudgetsPanel;
    el.budgets = [
      makeBudget({
        override_until: '2026-11-28T20:00:00Z',
        as_of: '2026-11-28T12:00:00Z',
        state_version: 5,
      }),
    ];
    el.canOverride = true;
    el.overrideEndpointBase = '/api/v1/projects/proj-1/usage/budgets';
    const refreshSpy = vi.fn();
    el.addEventListener('budgets-refresh', refreshSpy);
    document.body.appendChild(el);
    await el.updateComplete;

    expect(el.shadowRoot?.querySelector('[data-testid="budget-override-badge"]')).not.toBeNull();
    const clearBtn = el.shadowRoot?.querySelector(
      '[data-testid="budget-clear-override-btn"]'
    ) as HTMLElement;
    expect(clearBtn).not.toBeNull();
    clearBtn.click();

    await vi.waitFor(() => {
      expect(fetchMock).toHaveBeenCalledTimes(1);
    });
    await el.updateComplete;

    const [, init] = fetchMock.mock.calls[0] as [string, RequestInit];
    const body = JSON.parse(typeof init.body === 'string' ? init.body : '{}') as Record<
      string,
      unknown
    >;
    expect(body).toEqual({ override_until: null, state_version: 5 });
    await vi.waitFor(() => {
      expect(
        el?.shadowRoot?.querySelector('[data-testid="budget-inline-error"]')?.textContent
      ).toContain('428');
    });
    expect(refreshSpy).toHaveBeenCalledTimes(1);
  });

  it('renders non-additive notice and per-member breakdown for pooled groups', async () => {
    const groupItem: GroupBudgetItem = {
      ...makeBudget({
        limit_name: 'llm_tokens_per_group_month',
        scope_kind: 'group',
        scope_id: 'grp-1',
      }),
      non_additive: true,
      members: [
        {
          user_id: 'u-1',
          email: 'alice@example.com',
          display_name: 'Alice',
          tokens_summable: 150_000,
          calls: 12,
          events: 4,
        },
      ],
    };

    el = document.createElement('scion-token-budgets-panel') as ScionTokenBudgetsPanel;
    el.budgets = [groupItem];
    document.body.appendChild(el);
    await el.updateComplete;

    expect(
      el.shadowRoot?.querySelector('[data-testid="budget-non-additive-notice"]')
    ).not.toBeNull();
    const breakdown = el.shadowRoot?.querySelector('[data-testid="budget-member-breakdown"]');
    expect(breakdown).not.toBeNull();
    expect(breakdown?.textContent).toContain('Alice');
    expect(breakdown?.textContent).toContain('150K');
  });

  it('computes override presets from current time when as_of is stale and formats 999,950 as 1M', async () => {
    expect(formatTokenAmount(999_950)).toBe('1M');
    expect(formatTokenAmount(999_999)).toBe('1M');

    const nowMs = Date.now();
    const staleAsOf = new Date(nowMs - 4 * 3600_000).toISOString();
    const windowEnd = new Date(nowMs + 12 * 3600_000).toISOString();

    el = document.createElement('scion-token-budgets-panel') as ScionTokenBudgetsPanel;
    el.budgets = [
      makeBudget({
        state: 'exhausted',
        as_of: staleAsOf,
        window_end_utc: windowEnd,
      }),
    ];
    el.canOverride = true;
    el.overrideEndpointBase = '/api/v1/projects/proj-1/usage/budgets';
    document.body.appendChild(el);
    await el.updateComplete;

    const openBtn = el.shadowRoot?.querySelector(
      '[data-testid="budget-override-btn"]'
    ) as HTMLElement;
    openBtn.click();
    await el.updateComplete;

    const untilInput = el.shadowRoot?.querySelector(
      '[data-testid="budget-override-until-input"]'
    ) as HTMLInputElement | null;
    const chosenMs = Date.parse(untilInput?.getAttribute('value') ?? '');
    // Default +1h preset must be in the future relative to Date.now(), not stale as_of.
    expect(chosenMs).toBeGreaterThan(nowMs + 50 * 60_000);
  });

  it('renders usd_micros budgets in USD with Est. badge and hides them when pricing flag is off', async () => {
    setFeatureFlag(TOKENOMICS_PRICING_FLAG, true);

    el = document.createElement('scion-token-budgets-panel') as ScionTokenBudgetsPanel;
    el.budgets = [
      makeBudget({
        id: 'b-usd-1',
        limit_name: 'llm_cost_usd_per_project_day',
        unit: 'usd_micros',
        consumed: 18_450_000,
        cap: 50_000_000,
        coverage: 'measured',
        state: 'ok',
      }),
    ];
    document.body.appendChild(el);
    await el.updateComplete;

    const card = el.shadowRoot?.querySelector('[data-testid="budget-card"]');
    expect(card?.getAttribute('data-budget-unit')).toBe('usd_micros');
    expect(
      el.shadowRoot?.querySelector('[data-testid="budget-estimate-badge"]')?.textContent?.trim()
    ).toBe('Est.');
    const consumption = el.shadowRoot?.querySelector(
      '[data-testid="budget-consumption"]'
    )?.textContent;
    expect(consumption).toContain('$18.45');
    expect(consumption).toContain('$50.00 Est.');
    expect(consumption).not.toContain('tokens');
    expect(consumption).not.toContain('18.45M');

    // Flag off hides USD budgets completely
    setFeatureFlag(TOKENOMICS_PRICING_FLAG, false);
    await el.updateComplete;
    expect(el.shadowRoot?.querySelectorAll('[data-testid="budget-card"]').length).toBe(0);
    expect(el.shadowRoot?.querySelector('[data-testid="token-budgets-empty"]')).not.toBeNull();
  });

  it('renders partial coverage, lower-bound marker, saturation +, notified thresholds, and unmeasured-deny', async () => {
    setFeatureFlag(TOKENOMICS_PRICING_FLAG, true);

    el = document.createElement('scion-token-budgets-panel') as ScionTokenBudgetsPanel;
    el.unmeasuredPolicy = 'deny';
    el.budgets = [
      makeBudget({
        id: 'b-usd-partial',
        limit_name: 'llm_cost_usd_per_project_day',
        unit: 'usd_micros',
        consumed: 41_250_000,
        cap: 50_000_000,
        coverage: 'partial',
        unpriced_events: 4,
        unpriced_tokens: 185_200,
        unmetered_events: 2,
        saturated: true,
        state: 'warn',
        thresholds_notified: 3,
      }),
    ];
    document.body.appendChild(el);
    await el.updateComplete;

    expect(el.shadowRoot?.querySelector('[data-testid="budget-coverage-badge"]')).not.toBeNull();
    const consumption = el.shadowRoot?.querySelector(
      '[data-testid="budget-consumption"]'
    )?.textContent;
    expect(consumption).toContain('≥ $41.25+');
    const notice = el.shadowRoot?.querySelector(
      '[data-testid="budget-coverage-notice"]'
    )?.textContent;
    expect(notice).toContain('lower bound');
    expect(notice).toContain('4 unpriced events');
    expect(notice).toContain('185,200 tokens');
    expect(notice).toContain('2 unmetered events');

    expect(
      el.shadowRoot?.querySelector('[data-testid="budget-thresholds-notified"]')?.textContent
    ).toContain('50%, 80% (Est. USD)');
    expect(
      el.shadowRoot?.querySelector('[data-testid="budget-unmeasured-deny-badge"]')
    ).not.toBeNull();
    expect(
      el.shadowRoot?.querySelector('[data-testid="budget-unmeasured-deny-notice"]')
    ).not.toBeNull();
  });

  it('suppresses unmeasured-deny for unlimited or actively overridden USD budgets, and shows it when override expired', async () => {
    setFeatureFlag(TOKENOMICS_PRICING_FLAG, true);

    el = document.createElement('scion-token-budgets-panel') as ScionTokenBudgetsPanel;
    el.unmeasuredPolicy = 'deny';
    el.budgets = [
      // Unlimited cap -> no deny
      makeBudget({
        id: 'b-usd-unlimited',
        limit_name: 'llm_cost_usd_per_project_day',
        unit: 'usd_micros',
        cap: null,
        consumed: 10_000_000,
        coverage: 'partial',
        unpriced_events: 3,
        token_action: 'pause_new',
        override_until: null,
        as_of: '2026-12-03T12:00:00Z',
      }),
      // Active override -> no deny
      makeBudget({
        id: 'b-usd-overridden',
        limit_name: 'llm_cost_usd_per_project_month',
        unit: 'usd_micros',
        cap: 50_000_000,
        consumed: 10_000_000,
        coverage: 'partial',
        unpriced_events: 3,
        token_action: 'pause_new',
        override_until: '2026-12-03T18:00:00Z',
        as_of: '2026-12-03T12:00:00Z',
      }),
      // Expired override -> deny IS shown
      makeBudget({
        id: 'b-usd-expired-override',
        limit_name: 'llm_cost_usd_per_user_day',
        unit: 'usd_micros',
        cap: 50_000_000,
        consumed: 10_000_000,
        coverage: 'partial',
        unpriced_events: 2,
        token_action: 'pause_new',
        override_until: '2026-12-03T11:00:00Z',
        as_of: '2026-12-03T12:00:00Z',
      }),
    ];
    document.body.appendChild(el);
    await el.updateComplete;

    const cards = Array.from(el.shadowRoot?.querySelectorAll('[data-testid="budget-card"]') ?? []);
    expect(cards.length).toBe(3);

    // Card 0: unlimited -> no deny badge/banner
    expect(cards[0].querySelector('[data-testid="budget-unmeasured-deny-badge"]')).toBeNull();
    expect(cards[0].querySelector('[data-testid="budget-unmeasured-deny-notice"]')).toBeNull();

    // Card 1: active override -> no deny badge/banner
    expect(cards[1].querySelector('[data-testid="budget-unmeasured-deny-badge"]')).toBeNull();
    expect(cards[1].querySelector('[data-testid="budget-unmeasured-deny-notice"]')).toBeNull();

    // Card 2: expired override -> deny badge AND banner shown
    expect(cards[2].querySelector('[data-testid="budget-unmeasured-deny-badge"]')).not.toBeNull();
    expect(cards[2].querySelector('[data-testid="budget-unmeasured-deny-notice"]')).not.toBeNull();
  });

  it('keeps token budget rendering unchanged even when saturated and thresholds_notified are set', async () => {
    setFeatureFlag(TOKENOMICS_PRICING_FLAG, true);

    el = document.createElement('scion-token-budgets-panel') as ScionTokenBudgetsPanel;
    el.budgets = [
      makeBudget({
        id: 'b-tok-sat',
        limit_name: 'llm_tokens_per_project_day',
        unit: 'tokens',
        consumed: 850_000,
        cap: 1_000_000,
        saturated: true,
        state: 'warn',
        thresholds_notified: 3,
      }),
    ];
    document.body.appendChild(el);
    await el.updateComplete;

    const consumptionEl = el.shadowRoot?.querySelector('[data-testid="budget-consumption"]');
    const consumption = consumptionEl?.textContent;
    expect(consumption).toContain('850K');
    expect(consumption).toContain('1M tokens');
    expect(consumption).not.toContain('+');
    const titledSpans = Array.from(consumptionEl?.querySelectorAll('span[title]') ?? []).map((s) =>
      s.getAttribute('title')
    );
    expect(titledSpans).toEqual(['850,000 tokens', '1,000,000 tokens']);
    expect(el.shadowRoot?.querySelector('[data-testid="budget-pct"]')?.textContent).toBe('85%');
    expect(el.shadowRoot?.querySelector('[data-testid="budget-thresholds-notified"]')).toBeNull();
    expect(el.shadowRoot?.querySelector('[data-testid="budget-estimate-badge"]')).toBeNull();
  });

  it('renders mixed token and USD budgets on one scope and USD group member breakdown', async () => {
    setFeatureFlag(TOKENOMICS_PRICING_FLAG, true);

    const usdGroup: GroupBudgetItem = {
      ...makeBudget({
        id: 'b-grp-usd',
        limit_name: 'llm_cost_usd_per_group_month',
        unit: 'usd_micros',
        scope_kind: 'group',
        scope_id: 'grp-1',
        consumed: 384_620_000,
        cap: 500_000_000,
        coverage: 'partial',
        unpriced_events: 1,
        unpriced_tokens: 18_400,
      }),
      non_additive: true,
      members: [
        {
          user_id: 'u-1',
          display_name: 'Ada',
          email: 'ada@example.test',
          tokens_summable: 48_200_000,
          calls: 312,
          events: 312,
          cost_usd_micros: 241_850_000,
          cost_unpriced_events: 0,
        },
        {
          user_id: 'u-2',
          display_name: 'Grace',
          email: 'grace@example.test',
          tokens_summable: 29_100_000,
          calls: 194,
          events: 194,
          cost_usd_micros: 142_770_000,
          cost_unpriced_events: 1,
        },
      ],
    };

    el = document.createElement('scion-token-budgets-panel') as ScionTokenBudgetsPanel;
    el.budgets = [
      makeBudget({
        id: 'b-tok-1',
        limit_name: 'llm_tokens_per_project_day',
        unit: 'tokens',
        consumed: 6_420_000,
        cap: 10_000_000,
      }),
      usdGroup,
    ];
    document.body.appendChild(el);
    await el.updateComplete;

    const cards = Array.from(el.shadowRoot?.querySelectorAll('[data-testid="budget-card"]') ?? []);
    expect(cards.length).toBe(2);
    expect(cards[0].getAttribute('data-budget-unit')).toBe('tokens');
    expect(cards[1].getAttribute('data-budget-unit')).toBe('usd_micros');

    const memberCosts = Array.from(
      el.shadowRoot?.querySelectorAll('[data-testid="budget-member-cost"]') ?? []
    );
    expect(memberCosts.length).toBe(2);
    expect(memberCosts[0].textContent).toContain('$241.85');
    expect(memberCosts[1].textContent).toContain('≥ $142.77');
    expect(memberCosts[1].textContent).toContain('partial');
  });

  it('hides quota_millis rows when tokenomics.operational_quotas is off', async () => {
    setFeatureFlag(TOKENOMICS_USAGE_LEDGER_FLAG, true);
    setFeatureFlag(TOKENOMICS_TOKEN_BUDGETS_FLAG, true);
    setFeatureFlag(TOKENOMICS_OPERATIONAL_QUOTAS_FLAG, false);

    el = document.createElement('scion-token-budgets-panel') as ScionTokenBudgetsPanel;
    el.budgets = [
      makeBudget({
        id: 'b-quota-hidden',
        limit_name: 'llm_units_per_user_week',
        unit: 'quota_millis',
        scope_kind: 'user',
        scope_id: 'u-1',
        consumed: 340_000,
        cap: 1_000_000,
      }),
    ];
    document.body.appendChild(el);
    await el.updateComplete;

    expect(el.shadowRoot?.querySelectorAll('[data-testid="budget-card"]').length).toBe(0);
    expect(el.shadowRoot?.querySelector('[data-testid="token-budgets-empty"]')).not.toBeNull();
  });

  it('renders weighted weekly quota row with pacing, local+UTC reset, complete coverage with pricing off, and expandable breakdown', async () => {
    setFeatureFlag(TOKENOMICS_USAGE_LEDGER_FLAG, true);
    setFeatureFlag(TOKENOMICS_TOKEN_BUDGETS_FLAG, true);
    setFeatureFlag(TOKENOMICS_OPERATIONAL_QUOTAS_FLAG, true);
    setFeatureFlag(TOKENOMICS_PRICING_FLAG, false);

    const explainMock = vi.fn().mockResolvedValue([
      {
        revision: 1,
        effective_from: '2026-12-28T00:00:00Z',
        weights: {
          input: '1.000',
          output: '5.000',
          cache_read: '0.050',
          cache_write: '1.250',
        },
        raw: { input: 100, output: 20, cache_read: 800, cache_write: 80 },
        weighted_millis: {
          input: 100_000,
          output: 100_000,
          cache_read: 40_000,
          cache_write: 100_000,
        },
        subtotal_millis: 340_000,
        saturated: false,
      },
    ]);

    el = document.createElement('scion-token-budgets-panel') as ScionTokenBudgetsPanel;
    el.explainBudget = explainMock;
    el.budgets = [
      makeBudget({
        id: 'b-quota-1',
        limit_name: 'llm_units_per_user_week',
        unit: 'quota_millis',
        scope_kind: 'user',
        scope_id: 'u-1',
        window_start_utc: '2026-12-28T00:00:00Z',
        window_end_utc: '2027-01-04T00:00:00Z',
        as_of: '2026-12-29T18:00:00Z',
        last_receipt_at: '2026-12-29T17:55:00Z',
        consumed: 340_000,
        consumed_exact: '340000',
        cap: 1_000_000,
        cap_exact: '1000000',
        coverage: 'complete',
        state: 'ok',
      }),
    ];
    document.body.appendChild(el);
    await el.updateComplete;

    const consumption = el.shadowRoot?.querySelector(
      '[data-testid="budget-consumption"]'
    )?.textContent;
    expect(consumption).toContain('340 units');
    expect(consumption).toContain('1,000 units');
    expect(consumption).not.toContain('tokens');

    const pacing = el.shadowRoot?.querySelector(
      '[data-testid="quota-pacing-summary"]'
    )?.textContent;
    expect(pacing).toContain('34% used');
    expect(pacing).toContain('25% of week elapsed');
    expect(pacing).toContain('660 units left');
    expect(pacing).toContain('Next: 50% warning notice');

    const resetEl = el.shadowRoot?.querySelector('[data-testid="budget-window-end"]');
    expect(resetEl?.textContent).toContain('2027-01-04 00:00 UTC');
    expect(resetEl?.getAttribute('title')).toBe('2027-01-04 00:00 UTC');

    expect(
      el.shadowRoot?.querySelector('[data-testid="budget-last-receipt"]')?.textContent
    ).toContain('Last receipt');
    expect(el.shadowRoot?.querySelector('[data-testid="budget-coverage-badge"]')).toBeNull();

    const toggle = el.shadowRoot?.querySelector(
      '[data-testid="quota-breakdown-toggle"]'
    ) as HTMLButtonElement;
    expect(toggle.getAttribute('aria-expanded')).toBe('false');
    toggle.click();

    await vi.waitFor(() => {
      expect(explainMock).toHaveBeenCalledTimes(1);
      expect(el?.shadowRoot?.querySelector('[data-testid="quota-breakdown-body"]')).not.toBeNull();
    });
    expect(toggle.getAttribute('aria-expanded')).toBe('true');
    expect(
      el.shadowRoot?.querySelector('[data-testid="quota-raw-input"]')?.textContent?.trim()
    ).toBe('100');
    expect(
      el.shadowRoot?.querySelector('[data-testid="quota-raw-output"]')?.textContent?.trim()
    ).toBe('20');
    expect(
      el.shadowRoot?.querySelector('[data-testid="quota-raw-cache-read"]')?.textContent?.trim()
    ).toBe('800');
    expect(
      el.shadowRoot?.querySelector('[data-testid="quota-raw-cache-write"]')?.textContent?.trim()
    ).toBe('80');
    expect(
      el.shadowRoot?.querySelector('[data-testid="quota-breakdown-subtotal"]')?.textContent
    ).toContain('340 units');
  });

  it('distinguishes unknown (null) vs known 0 raw counts, partial coverage, saturation, and mixed revisions', async () => {
    setFeatureFlag(TOKENOMICS_USAGE_LEDGER_FLAG, true);
    setFeatureFlag(TOKENOMICS_TOKEN_BUDGETS_FLAG, true);
    setFeatureFlag(TOKENOMICS_OPERATIONAL_QUOTAS_FLAG, true);

    el = document.createElement('scion-token-budgets-panel') as ScionTokenBudgetsPanel;
    el.budgets = [
      makeBudget({
        id: 'b-quota-mixed',
        limit_name: 'llm_units_per_user_week',
        unit: 'quota_millis',
        scope_kind: 'user',
        scope_id: 'u-1',
        window_start_utc: '2026-12-28T00:00:00Z',
        window_end_utc: '2027-01-04T00:00:00Z',
        as_of: '2026-12-30T00:00:00Z',
        consumed: 500_000,
        cap: 1_000_000,
        coverage: 'partial',
        saturated: true,
        state: 'warn',
        contributions: [
          {
            revision: 1,
            effective_from: '2026-12-28T00:00:00Z',
            weights: { input: '1.000', output: '5.000', cache_read: '0.050', cache_write: '1.250' },
            raw: { input: 100, output: 0, cache_read: null, cache_write: null },
            weighted_millis: { input: 100_000, output: 0, cache_read: 0, cache_write: 0 },
            subtotal_millis: 100_000,
            saturated: false,
          },
          {
            revision: 2,
            effective_from: '2026-12-29T12:00:00Z',
            weights: { input: '2.000', output: '4.000', cache_read: '0.100', cache_write: '1.000' },
            raw: { input: 200, output: 0, cache_read: 0, cache_write: 0 },
            weighted_millis: { input: 400_000, output: 0, cache_read: 0, cache_write: 0 },
            subtotal_millis: 400_000,
            saturated: true,
          },
        ],
      }),
    ];
    document.body.appendChild(el);
    await el.updateComplete;

    expect(el.shadowRoot?.querySelector('[data-testid="budget-coverage-badge"]')).not.toBeNull();
    expect(el.shadowRoot?.querySelector('[data-testid="budget-saturated-badge"]')).not.toBeNull();
    expect(
      el.shadowRoot?.querySelector('[data-testid="budget-coverage-notice"]')?.textContent
    ).toContain('missing token bucket');

    const toggle = el.shadowRoot?.querySelector(
      '[data-testid="quota-breakdown-toggle"]'
    ) as HTMLButtonElement;
    toggle.click();
    await el.updateComplete;

    expect(
      el.shadowRoot?.querySelector('[data-testid="quota-breakdown-mixed-revisions"]')
    ).not.toBeNull();
    const revisions = Array.from(
      el.shadowRoot?.querySelectorAll('[data-testid="quota-breakdown-revision"]') ?? []
    );
    expect(revisions.length).toBe(2);
    expect(
      revisions[0].querySelector('[data-testid="quota-raw-output"]')?.textContent?.trim()
    ).toBe('0');
    expect(
      revisions[0].querySelector('[data-testid="quota-raw-cache-read"]')?.textContent?.trim()
    ).toBe('Unknown');
    expect(
      revisions[0].querySelector('[data-testid="quota-raw-cache-write"]')?.textContent?.trim()
    ).toBe('Unknown');
    expect(
      revisions[1].querySelector('[data-testid="quota-breakdown-subtotal"]')?.textContent
    ).toContain('400+ units');
  });

  it('displays collection completeness and gaps separately from enforcement state, floors 496/1000 to 49%, and labels unmetered_calls as calls', async () => {
    setFeatureFlag(TOKENOMICS_USAGE_LEDGER_FLAG, true);
    setFeatureFlag(TOKENOMICS_TOKEN_BUDGETS_FLAG, true);
    setFeatureFlag(TOKENOMICS_OPERATIONAL_QUOTAS_FLAG, true);

    el = document.createElement('scion-token-budgets-panel') as ScionTokenBudgetsPanel;
    el.budgets = [
      makeBudget({
        id: 'b-pool-collecting',
        limit_name: 'llm_units_per_group_week',
        unit: 'quota_millis',
        scope_kind: 'group',
        scope_id: 'grp-research',
        group_name: 'Research',
        window_start_utc: '2026-12-28T00:00:00Z',
        window_end_utc: '2027-01-04T00:00:00Z',
        as_of: '2026-12-29T18:00:00Z',
        consumed: 496_000,
        consumed_exact: '496000',
        cap: 1_000_000,
        cap_exact: '1000000',
        token_action: 'pause_new',
        can_block: true,
        observation_started_at: '2026-12-29T00:00:00Z',
        collection_complete: false,
        had_gap: true,
        coverage: 'partial',
        unmetered_calls: 2,
        contributions: [
          {
            revision: 1,
            effective_from: '2026-12-28T00:00:00Z',
            weights: { input: '1.000', output: '5.000', cache_read: '0.050', cache_write: '1.250' },
            raw: { input: 100, output: 0, cache_read: null, cache_write: 0 },
            weighted_millis: { input: 100_000, output: 0, cache_read: 0, cache_write: 0 },
            subtotal_millis: 100_000,
            event_count: 3,
            unmetered_calls: 2,
            excluded_anomalies: 1,
            saturated: false,
          },
        ],
      }),
    ];
    document.body.appendChild(el);
    await el.updateComplete;

    // Floor-below-threshold: 496/1000 displays 49%, not 50%
    expect(el.shadowRoot?.querySelector('[data-testid="budget-pct"]')?.textContent).toContain(
      '49%'
    );
    expect(
      el.shadowRoot?.querySelector('[data-testid="quota-pacing-summary"]')?.textContent
    ).toContain('49% used');

    // Collection completeness & gap shown separately from enforcement (can_block = true)
    expect(el.shadowRoot?.querySelector('[data-testid="budget-collecting-badge"]')).not.toBeNull();
    expect(el.shadowRoot?.querySelector('[data-testid="budget-gap-badge"]')).not.toBeNull();
    const enforcementBadge = el.shadowRoot?.querySelector(
      '[data-testid="budget-enforcement-badge"]'
    );
    expect(enforcementBadge?.getAttribute('data-can-block')).toBe('true');
    expect(enforcementBadge?.textContent).toContain('Blocks launches at cap');

    const collectionNoticeText =
      el.shadowRoot
        ?.querySelector('[data-testid="budget-collection-notice"]')
        ?.textContent?.replace(/\s+/g, ' ')
        .trim() ?? '';
    expect(collectionNoticeText).toContain('Collecting usage since');
    expect(collectionNoticeText).toContain('observation gap');
    expect(collectionNoticeText).toContain('can block launches at cap');

    // Call-count label: unmetered_calls labeled as calls, never events
    const coverageNotice = el.shadowRoot?.querySelector('[data-testid="budget-coverage-notice"]');
    expect(coverageNotice?.textContent).toContain('2 unmetered calls');
    expect(coverageNotice?.textContent).not.toContain('unmetered events');

    // Expand breakdown -> shows unmetered calls and excluded anomalies
    const toggle = el.shadowRoot?.querySelector(
      '[data-testid="quota-breakdown-toggle"]'
    ) as HTMLButtonElement;
    toggle.click();
    await el.updateComplete;

    expect(
      el.shadowRoot
        ?.querySelector('[data-testid="quota-breakdown-unmetered-calls"]')
        ?.textContent?.replace(/\s+/g, ' ')
        .trim()
    ).toContain('2 unmetered calls');
    expect(
      el.shadowRoot
        ?.querySelector('[data-testid="quota-breakdown-excluded-anomalies"]')
        ?.textContent?.replace(/\s+/g, ' ')
        .trim()
    ).toContain('1 excluded anomaly');
  });

  it('renders stop_and_pause badge, next-threshold consequence, action consequence note, and collecting+can_block distinction', async () => {
    setFeatureFlag(TOKENOMICS_USAGE_LEDGER_FLAG, true);
    setFeatureFlag(TOKENOMICS_TOKEN_BUDGETS_FLAG, true);
    setFeatureFlag(TOKENOMICS_OPERATIONAL_QUOTAS_FLAG, true);

    el = document.createElement('scion-token-budgets-panel') as ScionTokenBudgetsPanel;
    el.budgets = [
      makeBudget({
        id: 'b-stop-1',
        limit_name: 'llm_units_per_project_week',
        unit: 'quota_millis',
        scope_kind: 'project',
        scope_id: 'proj-atlas',
        window_start_utc: '2026-12-28T00:00:00Z',
        window_end_utc: '2027-01-04T00:00:00Z',
        as_of: '2026-12-29T18:00:00Z',
        consumed: 35_000,
        consumed_exact: '35000',
        cap: 40_000,
        cap_exact: '40000',
        token_action: 'stop_and_pause',
        can_block: true,
        collection_complete: false,
        observation_started_at: '2026-12-29T00:00:00Z',
        state: 'warn',
      }),
    ];
    document.body.appendChild(el);
    await el.updateComplete;

    const actionBadge = el.shadowRoot?.querySelector('[data-testid="budget-action-badge"]');
    expect(actionBadge?.textContent?.trim()).toBe('Stop & pause');
    expect(actionBadge?.getAttribute('variant')).toBe('danger');

    expect(
      el.shadowRoot?.querySelector('[data-testid="quota-pacing-next"]')?.textContent
    ).toContain('100% — Stop & pause');
    const consequenceNodesWithCollection = el.shadowRoot?.querySelectorAll(
      '[data-testid="budget-action-consequence"]'
    );
    expect(consequenceNodesWithCollection?.length).toBe(1);
    expect(consequenceNodesWithCollection?.[0]?.textContent).toContain('loses in-memory state');
    expect(
      el.shadowRoot?.querySelector(
        '[data-testid="budget-collection-notice"] [data-testid="budget-action-consequence"]'
      )
    ).toBeNull();

    // Collecting pool with can_block=true remains distinct without claiming exhaustion
    expect(el.shadowRoot?.querySelector('[data-testid="budget-collecting-badge"]')).not.toBeNull();
    const enforcementBadge = el.shadowRoot?.querySelector(
      '[data-testid="budget-enforcement-badge"]'
    );
    expect(enforcementBadge?.getAttribute('data-can-block')).toBe('true');
    expect(
      el.shadowRoot?.querySelector('[data-testid="budget-state-badge"]')?.getAttribute('data-state')
    ).toBe('warn');

    // Without collectionStatus, consequence note still renders exactly once
    el.budgets = [
      makeBudget({
        id: 'b-stop-no-collection',
        limit_name: 'llm_units_per_project_week',
        unit: 'quota_millis',
        scope_kind: 'project',
        scope_id: 'proj-atlas',
        window_start_utc: '2026-12-28T00:00:00Z',
        window_end_utc: '2027-01-04T00:00:00Z',
        as_of: '2026-12-29T18:00:00Z',
        consumed: 35_000,
        consumed_exact: '35000',
        cap: 40_000,
        cap_exact: '40000',
        token_action: 'stop_and_pause',
        can_block: true,
        state: 'warn',
      }),
    ];
    await el.updateComplete;

    expect(el.shadowRoot?.querySelector('[data-testid="budget-collection-notice"]')).toBeNull();
    const consequenceNodesWithoutCollection = el.shadowRoot?.querySelectorAll(
      '[data-testid="budget-action-consequence"]'
    );
    expect(consequenceNodesWithoutCollection?.length).toBe(1);
    expect(consequenceNodesWithoutCollection?.[0]?.textContent).toContain('loses in-memory state');
  });

  it('renders agent interventions across all statuses with countdown, reasons, visible+redacted rules, and ARIA semantics', async () => {
    setFeatureFlag(TOKENOMICS_USAGE_LEDGER_FLAG, true);
    setFeatureFlag(TOKENOMICS_TOKEN_BUDGETS_FLAG, true);
    setFeatureFlag(TOKENOMICS_OPERATIONAL_QUOTAS_FLAG, true);

    el = document.createElement('scion-token-budgets-panel') as ScionTokenBudgetsPanel;
    el.asOf = '2026-12-29T18:00:15Z';
    el.budgets = [];
    el.interventions = [
      {
        id: 'iv-pending',
        run_id: 'run-1',
        generation: 1,
        action: 'stop_and_pause',
        status: 'pending',
        due_at: '2026-12-29T18:00:45Z',
        noticed_action: 'stop_and_pause',
        notice_sent_at: '2026-12-29T18:00:15Z',
        attempt_count: 0,
        reason: '',
        updated_at: '2026-12-29T18:00:15Z',
        rules: [
          {
            limit_def_id: 'def-1',
            limit_name: 'llm_units_per_project_week',
            scope_kind: 'project',
            scope_id: 'proj-atlas',
            window_start_utc: '2026-12-28T00:00:00Z',
            action: 'suspend_and_pause',
          },
        ],
        has_hidden_rules: true,
        hidden_rule_count: 2,
      },
      {
        id: 'iv-skipped',
        run_id: 'run-2',
        generation: 1,
        action: 'suspend_and_pause',
        status: 'skipped',
        due_at: '2026-12-29T17:00:45Z',
        attempt_count: 1,
        reason: 'never_suspend',
        updated_at: '2026-12-29T17:00:46Z',
      },
      {
        id: 'iv-cancelled',
        run_id: 'run-3',
        generation: 2,
        action: 'stop_and_pause',
        status: 'cancelled',
        due_at: '2026-12-29T16:00:45Z',
        attempt_count: 0,
        reason: 'no_longer_applicable',
        updated_at: '2026-12-29T16:00:30Z',
      },
      {
        id: 'iv-failed',
        run_id: 'run-4',
        generation: 1,
        action: 'suspend_and_pause',
        status: 'failed',
        due_at: '2026-12-29T15:00:45Z',
        attempt_count: 3,
        reason: 'cannot_suspend: broker timeout',
        updated_at: '2026-12-29T15:01:30Z',
      },
      {
        id: 'iv-succeeded',
        run_id: 'run-5',
        generation: 1,
        action: 'stop_and_pause',
        status: 'succeeded',
        due_at: '2026-12-29T14:00:45Z',
        attempt_count: 1,
        reason: 'already_stopped',
        updated_at: '2026-12-29T14:00:46Z',
      },
    ];
    document.body.appendChild(el);
    await el.updateComplete;

    const section = el.shadowRoot?.querySelector('[data-testid="quota-interventions-section"]');
    expect(section).not.toBeNull();
    expect(section?.getAttribute('role')).toBe('region');
    expect(section?.getAttribute('aria-label')).toBe('Quota Interventions');

    const cards = Array.from(
      el.shadowRoot?.querySelectorAll('[data-testid="quota-intervention-card"]') ?? []
    );
    expect(cards).toHaveLength(5);

    // Pending stop_and_pause card: grace countdown + UTC + notice + visible rule + redacted hidden rules
    const pending = cards[0];
    expect(pending.getAttribute('data-intervention-status')).toBe('pending');
    expect(pending.getAttribute('data-intervention-action')).toBe('stop_and_pause');
    expect(
      pending.querySelector('[data-testid="intervention-action-badge"]')?.textContent?.trim()
    ).toBe('Stop & pause');
    expect(
      pending.querySelector('[data-testid="intervention-status-badge"]')?.textContent?.trim()
    ).toBe('Pending');
    expect(
      pending.querySelector('[data-testid="intervention-action-consequence"]')?.textContent
    ).toContain('loses in-memory state');
    const dueText = pending.querySelector('[data-testid="intervention-due-at"]')?.textContent ?? '';
    expect(dueText).toContain('in 30s');
    expect(dueText).toContain('UTC');
    expect(pending.querySelector('[data-testid="intervention-notice"]')?.textContent).toContain(
      'Stop & pause'
    );
    const rulesList = pending.querySelector('.intervention-rules-list');
    expect(rulesList?.getAttribute('aria-label')).toBe('Triggering quota rules');
    expect(pending.querySelector('[data-testid="intervention-rule-item"]')?.textContent).toContain(
      'Shared Project Weekly Quota'
    );
    const hiddenItem = pending.querySelector('[data-testid="intervention-hidden-rules"]');
    expect(hiddenItem?.textContent).toContain('+ 2 additional hidden restrictions');

    // Skipped card
    expect(
      cards[1].querySelector('[data-testid="intervention-status-badge"]')?.textContent?.trim()
    ).toBe('Skipped');
    expect(cards[1].querySelector('[data-testid="intervention-reason"]')?.textContent).toContain(
      'never_suspend'
    );

    // Cancelled card
    expect(
      cards[2].querySelector('[data-testid="intervention-status-badge"]')?.textContent?.trim()
    ).toBe('Cancelled');
    expect(cards[2].querySelector('[data-testid="intervention-reason"]')?.textContent).toContain(
      'No longer applicable'
    );

    // Failed card
    expect(
      cards[3].querySelector('[data-testid="intervention-status-badge"]')?.textContent?.trim()
    ).toBe('Failed');
    expect(cards[3].querySelector('[data-testid="intervention-reason"]')?.textContent).toContain(
      'cannot_suspend: broker timeout'
    );
    expect(cards[3].textContent).toContain('3 attempts');

    // Succeeded card
    expect(
      cards[4].querySelector('[data-testid="intervention-status-badge"]')?.textContent?.trim()
    ).toBe('Succeeded');
    expect(cards[4].querySelector('[data-testid="intervention-reason"]')?.textContent).toContain(
      'already_stopped'
    );

    // Responsive mobile styles exist in stylesheet (stacking without overflow)
    const stylesText = Array.isArray((el.constructor as unknown as { styles?: unknown }).styles)
      ? (el.constructor as unknown as { styles: Array<{ cssText: string }> }).styles
          .map((s) => s.cssText)
          .join('\n')
      : String((el.constructor as unknown as { styles?: { cssText?: string } }).styles?.cssText);
    expect(stylesText).toContain('@media (max-width: 480px)');
    expect(stylesText).toContain('.intervention-top');
    expect(stylesText).toContain('overflow-wrap: anywhere');
  });
});
