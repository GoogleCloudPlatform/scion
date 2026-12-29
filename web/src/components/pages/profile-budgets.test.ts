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
import {
  resetServerFlagStateForTests,
  setFeatureFlag,
  TOKENOMICS_OPERATIONAL_QUOTAS_FLAG,
  TOKENOMICS_PRICING_FLAG,
  TOKENOMICS_TOKEN_BUDGETS_FLAG,
  TOKENOMICS_USAGE_LEDGER_FLAG,
} from '../../utils/feature-flags.js';

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

describe('scion-page-profile-budgets', () => {
  let element: (HTMLElement & { updateComplete: Promise<boolean> }) | null = null;

  beforeAll(async () => {
    await import('./profile-budgets.js');
  }, 60_000);

  afterEach(() => {
    element?.remove();
    element = null;
    delete window.__SCION_FEATURES__;
    resetServerFlagStateForTests();
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
  });

  it('stays hidden and does not fetch when tokenomics.token_budgets is off', async () => {
    setFeatureFlag(TOKENOMICS_USAGE_LEDGER_FLAG, true);
    setFeatureFlag(TOKENOMICS_TOKEN_BUDGETS_FLAG, false);
    const fetchMock = vi.fn();
    vi.stubGlobal('fetch', fetchMock);

    element = document.createElement('scion-page-profile-budgets') as HTMLElement & {
      updateComplete: Promise<boolean>;
    };
    document.body.appendChild(element);
    await element.updateComplete;

    expect(fetchMock).not.toHaveBeenCalled();
    expect(element.shadowRoot?.querySelector('[data-testid="profile-budgets-page"]')).toBeNull();
    expect(
      element.shadowRoot?.querySelector('[data-testid="profile-budgets-disabled"]')?.textContent
    ).toContain('not enabled');
  });

  it('stays hidden and does not fetch when tokenomics.usage_ledger is off even if token_budgets is on', async () => {
    setFeatureFlag(TOKENOMICS_USAGE_LEDGER_FLAG, false);
    setFeatureFlag(TOKENOMICS_TOKEN_BUDGETS_FLAG, true);
    const fetchMock = vi.fn();
    vi.stubGlobal('fetch', fetchMock);

    element = document.createElement('scion-page-profile-budgets') as HTMLElement & {
      updateComplete: Promise<boolean>;
    };
    document.body.appendChild(element);
    await element.updateComplete;

    expect(fetchMock).not.toHaveBeenCalled();
    expect(element.shadowRoot?.querySelector('[data-testid="profile-budgets-page"]')).toBeNull();
  });

  it('fetches /api/v1/me/usage/budgets and renders personal and per-project sections when enabled', async () => {
    setFeatureFlag(TOKENOMICS_USAGE_LEDGER_FLAG, true);
    setFeatureFlag(TOKENOMICS_TOKEN_BUDGETS_FLAG, true);
    const fetchMock = vi.fn(() =>
      Promise.resolve(
        jsonResponse({
          scope: { kind: 'user', id: 'u-1' },
          as_of: '2026-11-28T12:00:00Z',
          budgets: [
            {
              id: 'b-user',
              limit_definition_id: 'def-1',
              limit_name: 'llm_tokens_per_user_day',
              scope_kind: 'user',
              scope_id: 'u-1',
              window_start_utc: '2026-11-28T00:00:00Z',
              window_end_utc: '2026-11-29T00:00:00Z',
              cap: 500_000,
              token_action: 'pause_new',
              consumed: 100_000,
              state: 'ok',
              thresholds_notified: 0,
              override_until: null,
              state_version: 1,
              as_of: '2026-11-28T12:00:00Z',
            },
            {
              id: 'b-up',
              limit_definition_id: 'def-2',
              limit_name: 'llm_tokens_per_user_project_day',
              scope_kind: 'user_project',
              scope_id: 'u-1',
              project_scope_id: 'proj-alpha',
              window_start_utc: '2026-11-28T00:00:00Z',
              window_end_utc: '2026-11-29T00:00:00Z',
              cap: 200_000,
              token_action: 'notify_only',
              consumed: 180_000,
              state: 'warn',
              thresholds_notified: 1,
              override_until: null,
              state_version: 2,
              as_of: '2026-11-28T12:00:00Z',
            },
          ],
        })
      )
    );
    vi.stubGlobal('fetch', fetchMock);

    element = document.createElement('scion-page-profile-budgets') as HTMLElement & {
      updateComplete: Promise<boolean>;
    };
    document.body.appendChild(element);

    await vi.waitFor(() => {
      expect(fetchMock).toHaveBeenCalledWith('/api/v1/me/usage/budgets', expect.anything());
      const panels = element?.shadowRoot?.querySelectorAll('scion-token-budgets-panel');
      expect(panels?.length).toBe(2);
    });
  });

  it('shows My Usage & Estimated Cost card when tokenomics.pricing is enabled and /api/v1/me/usage returns cost fields', async () => {
    setFeatureFlag(TOKENOMICS_USAGE_LEDGER_FLAG, true);
    setFeatureFlag(TOKENOMICS_TOKEN_BUDGETS_FLAG, true);
    setFeatureFlag(TOKENOMICS_PRICING_FLAG, true);
    const fetchMock = vi.fn((input: string | URL | Request) => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
      if (url === '/api/v1/me/usage') {
        return Promise.resolve(
          jsonResponse({
            scope: { kind: 'user', id: 'u-1' },
            window: {
              since: '2026-11-03T00:00:00Z',
              until: '2026-12-03T03:00:00Z',
              granularity: 'day',
            },
            calls: 42,
            error_calls: 0,
            events: 42,
            null_token_events: 0,
            tokens: {
              input: 100_000,
              output: 20_000,
              cache_read: 0,
              cache_write: 0,
              cache_write_1h: 0,
              reasoning: 0,
              summable_tokens: 120_000,
            },
            cost_usd_micros: 1_850_000,
            cost_priced_subtotal_usd_micros: 1_850_000,
            cost_unpriced_tokens: 0,
            cost_unpriced_events: 0,
            truncated: false,
            measurement_status: 'measured',
            unmeasured_agents: 0,
            stale_agents: 0,
            as_of: '2026-12-03T03:00:00Z',
            last_receipt_at: '2026-12-03T02:59:00Z',
          })
        );
      }
      return Promise.resolve(
        jsonResponse({
          scope: { kind: 'user', id: 'u-1' },
          as_of: '2026-12-03T03:00:00Z',
          budgets: [],
        })
      );
    });
    vi.stubGlobal('fetch', fetchMock);

    element = document.createElement('scion-page-profile-budgets') as HTMLElement & {
      updateComplete: Promise<boolean>;
    };
    document.body.appendChild(element);

    await vi.waitFor(() => {
      expect(
        element?.shadowRoot
          ?.querySelector('[data-testid="profile-usage-est-cost"]')
          ?.textContent?.trim()
      ).toBe('$1.85');
    });
  });

  it('still renders My Usage & Estimated Cost card when token_budgets is off but usage_ledger and pricing are on', async () => {
    setFeatureFlag(TOKENOMICS_USAGE_LEDGER_FLAG, true);
    setFeatureFlag(TOKENOMICS_TOKEN_BUDGETS_FLAG, false);
    setFeatureFlag(TOKENOMICS_PRICING_FLAG, true);
    const fetchMock = vi.fn((input: string | URL | Request) => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
      if (url === '/api/v1/me/usage') {
        return Promise.resolve(
          jsonResponse({
            scope: { kind: 'user', id: 'u-1' },
            window: {
              since: '2026-11-03T00:00:00Z',
              until: '2026-12-03T03:00:00Z',
              granularity: 'day',
            },
            calls: 18,
            error_calls: 0,
            events: 18,
            null_token_events: 0,
            tokens: {
              input: 50_000,
              output: 10_000,
              cache_read: 0,
              cache_write: 0,
              cache_write_1h: 0,
              reasoning: 0,
              summable_tokens: 60_000,
            },
            cost_usd_micros: 920_000,
            cost_priced_subtotal_usd_micros: 920_000,
            cost_unpriced_tokens: 0,
            cost_unpriced_events: 0,
            truncated: false,
            measurement_status: 'measured',
            unmeasured_agents: 0,
            stale_agents: 0,
            as_of: '2026-12-03T03:00:00Z',
            last_receipt_at: '2026-12-03T02:59:00Z',
          })
        );
      }
      return Promise.resolve(jsonResponse({}, 404));
    });
    vi.stubGlobal('fetch', fetchMock);

    element = document.createElement('scion-page-profile-budgets') as HTMLElement & {
      updateComplete: Promise<boolean>;
    };
    document.body.appendChild(element);

    await vi.waitFor(() => {
      expect(
        element?.shadowRoot
          ?.querySelector('[data-testid="profile-usage-est-cost"]')
          ?.textContent?.trim()
      ).toBe('$0.92');
    });
    expect(fetchMock).toHaveBeenCalledWith('/api/v1/me/usage', expect.anything());
    expect(fetchMock).not.toHaveBeenCalledWith('/api/v1/me/usage/budgets', expect.anything());
    expect(
      element.shadowRoot?.querySelector('[data-testid="profile-budgets-disabled"]')?.textContent
    ).toContain('Token budgets are not enabled');
  });

  it('keeps My Token Budgets heading when operational_quotas and pricing are off', async () => {
    setFeatureFlag(TOKENOMICS_USAGE_LEDGER_FLAG, true);
    setFeatureFlag(TOKENOMICS_TOKEN_BUDGETS_FLAG, true);
    setFeatureFlag(TOKENOMICS_OPERATIONAL_QUOTAS_FLAG, false);
    setFeatureFlag(TOKENOMICS_PRICING_FLAG, false);

    vi.stubGlobal(
      'fetch',
      vi.fn(() =>
        Promise.resolve(
          jsonResponse({
            scope: { kind: 'user', id: 'u-1' },
            as_of: '2026-12-29T18:00:00Z',
            budgets: [],
          })
        )
      )
    );

    element = document.createElement('scion-page-profile-budgets') as HTMLElement & {
      updateComplete: Promise<boolean>;
    };
    document.body.appendChild(element);
    await vi.waitFor(() => {
      expect(element?.shadowRoot?.querySelector('h1')?.textContent?.trim()).toBe(
        'My Token Budgets'
      );
    });
  });

  it('renders My Quotas & Budgets and fetches ?explain_limit on breakdown expansion when operational_quotas is on', async () => {
    setFeatureFlag(TOKENOMICS_USAGE_LEDGER_FLAG, true);
    setFeatureFlag(TOKENOMICS_TOKEN_BUDGETS_FLAG, true);
    setFeatureFlag(TOKENOMICS_OPERATIONAL_QUOTAS_FLAG, true);
    setFeatureFlag(TOKENOMICS_PRICING_FLAG, false);

    const quotaEntry = {
      id: 'b-week',
      limit_definition_id: 'def-week',
      limit_name: 'llm_units_per_user_week',
      unit: 'quota_millis',
      scope_kind: 'user',
      scope_id: 'u-1',
      window_start_utc: '2026-12-28T00:00:00Z',
      window_end_utc: '2027-01-04T00:00:00Z',
      cap: 1_000_000,
      cap_exact: '1000000',
      token_action: 'pause_new',
      consumed: 340_000,
      consumed_exact: '340000',
      last_receipt_at: '2026-12-29T17:50:00Z',
      coverage: 'complete',
      state: 'ok',
      thresholds_notified: 0,
      override_until: null,
      state_version: 1,
      as_of: '2026-12-29T18:00:00Z',
    };

    const fetchMock = vi.fn((input: string | URL | Request) => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
      if (url === '/api/v1/me/usage/budgets?explain_limit=llm_units_per_user_week') {
        return Promise.resolve(
          jsonResponse({
            scope: { kind: 'user', id: 'u-1' },
            as_of: '2026-12-29T18:00:00Z',
            budgets: [
              {
                ...quotaEntry,
                contributions: [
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
                ],
              },
            ],
          })
        );
      }
      return Promise.resolve(
        jsonResponse({
          scope: { kind: 'user', id: 'u-1' },
          as_of: '2026-12-29T18:00:00Z',
          budgets: [quotaEntry],
        })
      );
    });
    vi.stubGlobal('fetch', fetchMock);

    element = document.createElement('scion-page-profile-budgets') as HTMLElement & {
      updateComplete: Promise<boolean>;
    };
    document.body.appendChild(element);

    let panel: (HTMLElement & { updateComplete: Promise<boolean> }) | null = null;
    await vi.waitFor(() => {
      expect(element?.shadowRoot?.querySelector('h1')?.textContent?.trim()).toBe(
        'My Quotas & Budgets'
      );
      panel = element?.shadowRoot?.querySelector('scion-token-budgets-panel') as
        | (HTMLElement & { updateComplete: Promise<boolean> })
        | null;
      expect(
        panel?.shadowRoot?.querySelector('[data-testid="quota-breakdown-toggle"]')
      ).not.toBeNull();
    });

    const toggle = panel!.shadowRoot!.querySelector(
      '[data-testid="quota-breakdown-toggle"]'
    ) as HTMLButtonElement;
    toggle.click();

    await vi.waitFor(() => {
      expect(fetchMock).toHaveBeenCalledWith(
        '/api/v1/me/usage/budgets?explain_limit=llm_units_per_user_week',
        expect.anything()
      );
      expect(
        panel?.shadowRoot?.querySelector('[data-testid="quota-breakdown-subtotal"]')?.textContent
      ).toContain('340 units');
    });
  });

  it('supports project context selector with Tuesday overlap pacing banner and deduplicated shared team pools', async () => {
    setFeatureFlag(TOKENOMICS_USAGE_LEDGER_FLAG, true);
    setFeatureFlag(TOKENOMICS_TOKEN_BUDGETS_FLAG, true);
    setFeatureFlag(TOKENOMICS_OPERATIONAL_QUOTAS_FLAG, true);
    setFeatureFlag(TOKENOMICS_PRICING_FLAG, false);

    const baseWindow = {
      unit: 'quota_millis',
      window_start_utc: '2026-12-28T00:00:00Z',
      window_end_utc: '2027-01-04T00:00:00Z',
      as_of: '2026-12-29T18:00:00Z',
      state: 'ok',
      thresholds_notified: 0,
      override_until: null,
      state_version: 1,
      limit_definition_id: 'def-week',
      token_action: 'pause_new',
      can_block: true,
    };

    const samPersonal = {
      ...baseWindow,
      id: 'b-sam',
      limit_name: 'llm_units_per_user_week',
      scope_kind: 'user',
      scope_id: 'sam',
      consumed: 50_000,
      consumed_exact: '50000',
      cap: 100_000,
      cap_exact: '100000',
    };
    const atlasShared = {
      ...baseWindow,
      id: 'b-atlas',
      limit_name: 'llm_units_per_project_week',
      scope_kind: 'project',
      scope_id: 'proj-atlas',
      consumed: 30_000,
      consumed_exact: '30000',
      cap: 40_000,
      cap_exact: '40000',
    };
    const researchTeam = {
      ...baseWindow,
      id: 'b-research',
      limit_name: 'llm_units_per_group_week',
      scope_kind: 'group',
      scope_id: 'grp-research',
      group_name: 'Research',
      consumed: 30_000,
      consumed_exact: '30000',
      cap: 100_000,
      cap_exact: '100000',
    };

    const fetchMock = vi.fn((input: string | URL | Request) => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
      if (url === '/api/v1/projects') {
        return Promise.resolve(jsonResponse({ projects: [{ id: 'proj-atlas', name: 'Atlas' }] }));
      }
      if (url.includes('context_project_id=proj-atlas')) {
        return Promise.resolve(
          jsonResponse({
            scope: { kind: 'user', id: 'sam' },
            as_of: '2026-12-29T18:00:00Z',
            // Include duplicate Research row to verify client deduplication
            budgets: [samPersonal, atlasShared, researchTeam, researchTeam],
          })
        );
      }
      return Promise.resolve(
        jsonResponse({
          scope: { kind: 'user', id: 'sam' },
          as_of: '2026-12-29T18:00:00Z',
          budgets: [samPersonal],
        })
      );
    });
    vi.stubGlobal('fetch', fetchMock);

    element = document.createElement('scion-page-profile-budgets') as HTMLElement & {
      updateComplete: Promise<boolean>;
    };
    document.body.appendChild(element);

    await vi.waitFor(() => {
      expect(
        element?.shadowRoot?.querySelector('[data-testid="profile-context-project-select"]')
      ).not.toBeNull();
    });

    const select = element.shadowRoot?.querySelector(
      '[data-testid="profile-context-project-select"]'
    ) as HTMLSelectElement;
    select.value = 'proj-atlas';
    select.dispatchEvent(new CustomEvent('sl-change', { bubbles: true }));

    await vi.waitFor(() => {
      expect(
        element?.shadowRoot?.querySelector('[data-testid="profile-pacing-summary-line"]')
          ?.textContent
      ).toContain('50% used · 25% of week elapsed · 50 left · 10 left in Atlas');
    });

    expect(
      element.shadowRoot?.querySelector('[data-testid="profile-pacing-tightest-caption"]')
        ?.textContent
    ).toContain('Tightest blocking quota for this context: Atlas');

    // Deduplicated shared team pools: only 1 Research card rendered
    const panels = Array.from(
      element.shadowRoot?.querySelectorAll('scion-token-budgets-panel') ?? []
    );
    const teamPanel = panels.find(
      (p) => p.getAttribute('heading') === 'Applicable Shared Team Pools'
    );
    expect(teamPanel).not.toBeUndefined();
    expect(teamPanel?.shadowRoot?.querySelectorAll('[data-testid="budget-card"]').length).toBe(1);
  });

  it('includes stop_and_pause rows in tightest blocking quota and renders Stop & pause badge', async () => {
    setFeatureFlag(TOKENOMICS_USAGE_LEDGER_FLAG, true);
    setFeatureFlag(TOKENOMICS_TOKEN_BUDGETS_FLAG, true);
    setFeatureFlag(TOKENOMICS_OPERATIONAL_QUOTAS_FLAG, true);

    const baseWindow = {
      unit: 'quota_millis',
      window_start_utc: '2026-12-28T00:00:00Z',
      window_end_utc: '2027-01-04T00:00:00Z',
      as_of: '2026-12-29T18:00:00Z',
      state: 'warn',
      thresholds_notified: 1,
      override_until: null,
      state_version: 1,
      limit_definition_id: 'def-week',
      can_block: true,
    };

    const fetchMock = vi.fn((input: string | URL | Request) => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
      if (url === '/api/v1/projects') {
        return Promise.resolve(jsonResponse({ projects: [{ id: 'proj-atlas', name: 'Atlas' }] }));
      }
      return Promise.resolve(
        jsonResponse({
          scope: { kind: 'user', id: 'sam' },
          as_of: '2026-12-29T18:00:00Z',
          budgets: [
            {
              ...baseWindow,
              id: 'b-sam-stop',
              limit_name: 'llm_units_per_user_week',
              scope_kind: 'user',
              scope_id: 'sam',
              consumed: 85_000,
              consumed_exact: '85000',
              cap: 100_000,
              cap_exact: '100000',
              token_action: 'stop_and_pause',
            },
          ],
        })
      );
    });
    vi.stubGlobal('fetch', fetchMock);

    element = document.createElement('scion-page-profile-budgets') as HTMLElement & {
      updateComplete: Promise<boolean>;
    };
    document.body.appendChild(element);

    await vi.waitFor(() => {
      const panels = Array.from(
        element?.shadowRoot?.querySelectorAll('scion-token-budgets-panel') ?? []
      );
      const personalPanel = panels.find(
        (p) => p.getAttribute('heading') === 'Personal Quotas & Budgets (All Projects)'
      );
      const badge = personalPanel?.shadowRoot?.querySelector('[data-testid="budget-action-badge"]');
      expect(badge?.textContent?.trim()).toBe('Stop & pause');
    });
  });
});
