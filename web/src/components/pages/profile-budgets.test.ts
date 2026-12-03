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
});
