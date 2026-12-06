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
import type { ScionPageAdminPricing } from './admin-pricing.js';
import {
  resetServerFlagStateForTests,
  setFeatureFlag,
  TOKENOMICS_PRICING_FLAG,
} from '../../utils/feature-flags.js';

function jsonResponse(body: unknown, status = 200): Response {
  if (status === 204) {
    return new Response(null, { status: 204 });
  }
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

const SAMPLE_OVERRIDE = {
  id: 'ov-1',
  model_key: 'claude-sonnet-4-6',
  provider: 'anthropic',
  service_tier: 'default',
  context_tier_threshold_tokens: 0,
  effective_from: '2026-12-01T00:00:00Z',
  effective_to: null,
  input_per_1m: '2.70',
  output_per_1m: '13.50',
  cache_read_per_1m: '0.27',
  priority: 100,
  pricing_source: 'operator_override',
  notes: 'Enterprise discount',
  created_at: '2026-12-01T10:00:00Z',
  updated_at: '2026-12-02T14:20:00.123456Z',
};

const SAMPLE_ALIAS = {
  id: 'al-1',
  alias: 'internal-coder-v2',
  model_key: 'claude-sonnet-4-6',
  notes: 'Internal proxy alias',
  created_at: '2026-12-01T12:00:00Z',
  updated_at: '2026-12-02T16:00:00.654321Z',
};

function makeFetchRouter(opts?: {
  overrides?: unknown[];
  aliases?: unknown[];
  configError?: string;
  onPostOverride?: (init?: RequestInit) => Response;
  onPutOverride?: (init?: RequestInit) => Response;
  onDeleteOverride?: (init?: RequestInit) => Response;
  onPostAlias?: (init?: RequestInit) => Response;
  onPutAlias?: (init?: RequestInit) => Response;
  onDeleteAlias?: (init?: RequestInit) => Response;
  onCatalog?: (url: string) => Response;
  onQuote?: (init?: RequestInit) => Response;
  onExport?: () => Response;
  onImport?: (url: string, init?: RequestInit) => Response;
}) {
  let overrides = opts?.overrides ?? [SAMPLE_OVERRIDE];
  let aliases = opts?.aliases ?? [SAMPLE_ALIAS];
  let configError = opts?.configError ?? '';

  return vi.fn((input: string | URL | Request, init?: RequestInit): Promise<Response> => {
    const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
    const method = (init?.method ?? 'GET').toUpperCase();

    if (url === '/api/v1/admin/pricing/overrides' && method === 'GET') {
      return Promise.resolve(
        jsonResponse({
          overrides,
          total_count: overrides.length,
          pricing_revision: 4,
          ...(configError ? { config_error: configError } : {}),
        })
      );
    }
    if (url === '/api/v1/admin/pricing/overrides' && method === 'POST') {
      if (opts?.onPostOverride) return Promise.resolve(opts.onPostOverride(init));
      return Promise.resolve(jsonResponse(SAMPLE_OVERRIDE, 201));
    }
    if (url.startsWith('/api/v1/admin/pricing/overrides/') && method === 'PUT') {
      if (opts?.onPutOverride) return Promise.resolve(opts.onPutOverride(init));
      return Promise.resolve(jsonResponse(SAMPLE_OVERRIDE, 200));
    }
    if (url.startsWith('/api/v1/admin/pricing/overrides/') && method === 'DELETE') {
      if (opts?.onDeleteOverride) return Promise.resolve(opts.onDeleteOverride(init));
      const id = decodeURIComponent(url.split('/').pop() ?? '');
      overrides = overrides.filter((o) => (o as { id: string }).id !== id);
      configError = '';
      return Promise.resolve(jsonResponse(null, 204));
    }

    if (url === '/api/v1/admin/pricing/aliases' && method === 'GET') {
      return Promise.resolve(
        jsonResponse({
          aliases,
          total_count: aliases.length,
          pricing_revision: 4,
          ...(configError ? { config_error: configError } : {}),
        })
      );
    }
    if (url === '/api/v1/admin/pricing/aliases' && method === 'POST') {
      if (opts?.onPostAlias) return Promise.resolve(opts.onPostAlias(init));
      return Promise.resolve(jsonResponse(SAMPLE_ALIAS, 201));
    }
    if (url.startsWith('/api/v1/admin/pricing/aliases/') && method === 'PUT') {
      if (opts?.onPutAlias) return Promise.resolve(opts.onPutAlias(init));
      return Promise.resolve(jsonResponse(SAMPLE_ALIAS, 200));
    }
    if (url.startsWith('/api/v1/admin/pricing/aliases/') && method === 'DELETE') {
      if (opts?.onDeleteAlias) return Promise.resolve(opts.onDeleteAlias(init));
      const id = decodeURIComponent(url.split('/').pop() ?? '');
      aliases = aliases.filter((a) => (a as { id: string }).id !== id);
      configError = '';
      return Promise.resolve(jsonResponse(null, 204));
    }

    if (url.startsWith('/api/v1/admin/pricing/catalog') && method === 'GET') {
      if (opts?.onCatalog) return Promise.resolve(opts.onCatalog(url));
      return Promise.resolve(
        jsonResponse({
          snapshot_dates: ['2026-12-02'],
          active_snapshot_date: '2026-12-02',
          pricing_revision: 4,
          ...(configError ? { config_error: configError } : {}),
        })
      );
    }
    if (url === '/api/v1/admin/pricing/quote' && method === 'POST') {
      if (opts?.onQuote) return Promise.resolve(opts.onQuote(init));
      return Promise.resolve(
        jsonResponse({
          pricing_revision: 4,
          cost_source: 'override',
          canonical_model: 'claude-sonnet-4-6',
          summable_tokens: 125000,
          total_cost_usd: '0.6075',
          input_cost_usd: '0.27',
          output_cost_usd: '0.3375',
          cost_usd_nanos: 607500000,
          cost_usd_micros: 607500,
        })
      );
    }

    if (url === '/api/v1/admin/pricing/export' && method === 'GET') {
      if (opts?.onExport) return Promise.resolve(opts.onExport());
      return Promise.resolve(
        new Response(
          JSON.stringify({
            format: 'scion.pricing-config',
            version: 1,
            source: { hub_revision: 4, config_valid: true },
            overrides: [],
            aliases: [],
          }),
          {
            status: 200,
            headers: {
              'Content-Type': 'application/json',
              ETag: '"rev-4"',
              'X-Scion-Pricing-Config-Valid': 'true',
            },
          }
        )
      );
    }
    if (url.startsWith('/api/v1/admin/pricing/import') && method === 'POST') {
      if (opts?.onImport) return Promise.resolve(opts.onImport(url, init));
      return Promise.resolve(
        jsonResponse({
          dry_run: url.includes('dry_run=true'),
          previous_revision: 4,
          pricing_revision: url.includes('dry_run=true') ? 4 : 5,
          diff: {
            overrides: { added: 0, changed: 0, removed: 0, unchanged: 1 },
            aliases: { added: 0, changed: 0, removed: 0, unchanged: 1 },
          },
        })
      );
    }

    return Promise.resolve(jsonResponse({}, 404));
  });
}

describe('scion-page-admin-pricing', () => {
  let element: ScionPageAdminPricing | null = null;

  beforeAll(async () => {
    await import('./admin-pricing.js');
  }, 60_000);

  afterEach(() => {
    element?.remove();
    element = null;
    delete window.__SCION_FEATURES__;
    resetServerFlagStateForTests();
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
  });

  async function mount(): Promise<ScionPageAdminPricing> {
    element = document.createElement('scion-page-admin-pricing') as ScionPageAdminPricing;
    document.body.appendChild(element);
    await element.updateComplete;
    return element;
  }

  it('stays hidden and makes zero API calls when tokenomics.pricing flag is off', async () => {
    setFeatureFlag(TOKENOMICS_PRICING_FLAG, false);
    const fetchMock = vi.fn();
    vi.stubGlobal('fetch', fetchMock);

    const el = await mount();
    expect(fetchMock).not.toHaveBeenCalled();
    expect(el.shadowRoot!.querySelector('[data-testid="admin-pricing-page"]')).toBeNull();
    expect(
      el.shadowRoot!.querySelector('[data-testid="admin-pricing-disabled"]')?.textContent
    ).toContain('not enabled');
  });

  it('loads overrides, aliases, revision, snapshot, and displays prospective-only copy when enabled', async () => {
    setFeatureFlag(TOKENOMICS_PRICING_FLAG, true);
    const fetchMock = makeFetchRouter();
    vi.stubGlobal('fetch', fetchMock);

    const el = await mount();
    await vi.waitFor(() => {
      expect(
        el.shadowRoot!.querySelector('[data-testid="pricing-overrides-table"]')
      ).not.toBeNull();
    });

    expect(
      el.shadowRoot!.querySelector('[data-testid="pricing-prospective-note"]')?.textContent
    ).toContain('usage recorded after saving');
    expect(
      el.shadowRoot!.querySelector('[data-testid="pricing-revision-badge"]')?.textContent?.trim()
    ).toBe('Rev #4');
    expect(
      el.shadowRoot!.querySelector('[data-testid="pricing-snapshot-badge"]')?.textContent?.trim()
    ).toBe('Catalog 2026-12-02');
    expect(el.shadowRoot!.querySelectorAll('[data-testid="pricing-override-row"]').length).toBe(1);
    expect(el.shadowRoot!.querySelectorAll('[data-testid="pricing-alias-row"]').length).toBe(1);
    expect(el.shadowRoot!.querySelector('[data-testid="pricing-config-error-banner"]')).toBeNull();
  });

  it('surfaces server-side validation errors on override creation', async () => {
    setFeatureFlag(TOKENOMICS_PRICING_FLAG, true);
    const fetchMock = makeFetchRouter({
      onPostOverride: () =>
        jsonResponse(
          {
            error: {
              code: 'validation_error',
              message: 'pricing: overlapping effective windows for claude-sonnet-4-6',
            },
          },
          400
        ),
    });
    vi.stubGlobal('fetch', fetchMock);

    const el = await mount();
    await vi.waitFor(() => {
      expect(
        el.shadowRoot!.querySelector('[data-testid="pricing-add-override-btn"]')
      ).not.toBeNull();
    });

    (
      el.shadowRoot!.querySelector('[data-testid="pricing-add-override-btn"]') as HTMLElement
    ).click();
    await el.updateComplete;

    // Fill required fields via sl-input events
    const setField = (testId: string, val: string) => {
      const inp = el.shadowRoot!.querySelector(`[data-testid="${testId}"]`) as HTMLInputElement;
      inp.value = val;
      inp.dispatchEvent(new Event('sl-input', { bubbles: true }));
    };
    setField('override-model-key-input', 'claude-sonnet-4-6');
    setField('override-provider-input', 'anthropic');
    setField('override-input-rate-input', '2.50');
    setField('override-output-rate-input', '12.50');
    await el.updateComplete;

    (
      el.shadowRoot!.querySelector('[data-testid="pricing-override-save-btn"]') as HTMLElement
    ).click();
    await vi.waitFor(() => {
      const alert = el.shadowRoot!.querySelector('[data-testid="pricing-override-error-alert"]');
      expect(alert?.textContent).toContain('overlapping effective windows');
    });
  });

  it('sends If-Match strong ETag on override edit, handles 412 CAS conflict, and reloads server state', async () => {
    setFeatureFlag(TOKENOMICS_PRICING_FLAG, true);
    let capturedIfMatch: string | null = null;
    const overridesList = [SAMPLE_OVERRIDE];
    const fetchMock = makeFetchRouter({
      overrides: overridesList,
      onPutOverride: (init) => {
        const hdrs = init?.headers as Record<string, string> | undefined;
        capturedIfMatch = hdrs?.['If-Match'] ?? null;
        overridesList[0] = {
          ...SAMPLE_OVERRIDE,
          input_per_1m: '2.99',
          notes: 'Updated concurrently by another admin',
          updated_at: '2026-12-03T18:00:00.000000Z',
        };
        return jsonResponse({ error: { code: 'revision_conflict', message: 'stale ETag' } }, 412);
      },
    });
    vi.stubGlobal('fetch', fetchMock);

    const el = await mount();
    await vi.waitFor(() => {
      expect(
        el.shadowRoot!.querySelector('[data-testid="pricing-edit-override-btn"]')
      ).not.toBeNull();
    });

    (
      el.shadowRoot!.querySelector('[data-testid="pricing-edit-override-btn"]') as HTMLElement
    ).click();
    await el.updateComplete;

    (
      el.shadowRoot!.querySelector('[data-testid="pricing-override-save-btn"]') as HTMLElement
    ).click();
    await vi.waitFor(() => {
      const conflictAlert = el.shadowRoot!.querySelector(
        '[data-testid="pricing-override-conflict-alert"]'
      );
      expect(conflictAlert?.textContent).toContain('412 Precondition Failed');
      const row = el.shadowRoot!.querySelector('[data-testid="pricing-override-row"]');
      expect(row?.textContent).toContain('$2.99');
      expect(row?.textContent).toContain('Updated concurrently by another admin');
    });

    const overrideListGets = fetchMock.mock.calls.filter(
      ([url, init]) =>
        url === '/api/v1/admin/pricing/overrides' &&
        ((init as RequestInit | undefined)?.method ?? 'GET').toUpperCase() === 'GET'
    );
    expect(overrideListGets.length).toBeGreaterThanOrEqual(2);
    expect(capturedIfMatch).toBe(`"${SAMPLE_OVERRIDE.updated_at}"`);
    const saveBtn = el.shadowRoot!.querySelector(
      '[data-testid="pricing-override-save-btn"]'
    ) as HTMLElement;
    expect(saveBtn.hasAttribute('disabled')).toBe(true);
  });

  it('handles 412 CAS conflict on override delete: shows alert, disables confirm, and reloads list', async () => {
    setFeatureFlag(TOKENOMICS_PRICING_FLAG, true);
    let capturedIfMatch: string | null = null;
    const overridesList = [SAMPLE_OVERRIDE];
    const fetchMock = makeFetchRouter({
      overrides: overridesList,
      onDeleteOverride: (init) => {
        const hdrs = init?.headers as Record<string, string> | undefined;
        capturedIfMatch = hdrs?.['If-Match'] ?? null;
        overridesList[0] = {
          ...SAMPLE_OVERRIDE,
          notes: 'Server-refreshed override after delete 412',
          updated_at: '2026-12-03T18:10:00.000000Z',
        };
        return jsonResponse({ error: { code: 'revision_conflict' } }, 412);
      },
    });
    vi.stubGlobal('fetch', fetchMock);

    const el = await mount();
    await vi.waitFor(() => {
      expect(
        el.shadowRoot!.querySelector('[data-testid="pricing-delete-override-btn"]')
      ).not.toBeNull();
    });

    (
      el.shadowRoot!.querySelector('[data-testid="pricing-delete-override-btn"]') as HTMLElement
    ).click();
    await el.updateComplete;
    (
      el.shadowRoot!.querySelector(
        '[data-testid="pricing-confirm-delete-override-btn"]'
      ) as HTMLElement
    ).click();

    await vi.waitFor(() => {
      expect(
        el.shadowRoot!.querySelector('[data-testid="pricing-delete-override-error"]')?.textContent
      ).toContain('412 Precondition Failed');
      expect(
        el.shadowRoot!.querySelector('[data-testid="pricing-override-row"]')?.textContent
      ).toContain('Server-refreshed override after delete 412');
    });

    const overrideListGets = fetchMock.mock.calls.filter(
      ([url, init]) =>
        url === '/api/v1/admin/pricing/overrides' &&
        ((init as RequestInit | undefined)?.method ?? 'GET').toUpperCase() === 'GET'
    );
    expect(overrideListGets.length).toBeGreaterThanOrEqual(2);
    expect(capturedIfMatch).toBe(`"${SAMPLE_OVERRIDE.updated_at}"`);
    const confirmBtn = el.shadowRoot!.querySelector(
      '[data-testid="pricing-confirm-delete-override-btn"]'
    ) as HTMLElement;
    expect(confirmBtn.hasAttribute('disabled')).toBe(true);
  });

  it('shows invalid-config banner when config_error is present and allows deletes to repair', async () => {
    setFeatureFlag(TOKENOMICS_PRICING_FLAG, true);
    let deleteCalledWithIfMatch: string | null = null;
    const fetchMock = makeFetchRouter({
      configError: 'pricing: alias "internal-coder-v2" shadows catalog model',
      onDeleteAlias: (init) => {
        const hdrs = init?.headers as Record<string, string> | undefined;
        deleteCalledWithIfMatch = hdrs?.['If-Match'] ?? null;
        return jsonResponse(null, 204);
      },
    });
    vi.stubGlobal('fetch', fetchMock);

    const el = await mount();
    await vi.waitFor(() => {
      expect(
        el.shadowRoot!.querySelector('[data-testid="pricing-config-error-banner"]')
      ).not.toBeNull();
    });

    const banner = el.shadowRoot!.querySelector('[data-testid="pricing-config-error-banner"]');
    expect(banner?.textContent).toContain('all usage costs are unpriced until fixed');
    expect(banner?.textContent).toContain('shadows catalog model');

    // Delete buttons must remain enabled in invalid-config state (repair rule)
    const deleteAliasBtn = el.shadowRoot!.querySelector(
      '[data-testid="pricing-delete-alias-btn"]'
    ) as HTMLElement;
    expect(deleteAliasBtn).not.toBeNull();
    expect(deleteAliasBtn.hasAttribute('disabled')).toBe(false);

    deleteAliasBtn.click();
    await el.updateComplete;

    const confirmBtn = el.shadowRoot!.querySelector(
      '[data-testid="pricing-confirm-delete-alias-btn"]'
    ) as HTMLElement;
    confirmBtn.click();

    await vi.waitFor(() => {
      expect(deleteCalledWithIfMatch).toBe(`"${SAMPLE_ALIAS.updated_at}"`);
    });
  });

  it('sends If-Match on alias edit, handles 412 CAS conflict, and reloads server state', async () => {
    setFeatureFlag(TOKENOMICS_PRICING_FLAG, true);
    let capturedIfMatch: string | null = null;
    const aliasesList = [SAMPLE_ALIAS];
    const fetchMock = makeFetchRouter({
      aliases: aliasesList,
      onPutAlias: (init) => {
        const hdrs = init?.headers as Record<string, string> | undefined;
        capturedIfMatch = hdrs?.['If-Match'] ?? null;
        aliasesList[0] = {
          ...SAMPLE_ALIAS,
          model_key: 'claude-opus-4-6',
          notes: 'Updated alias on server',
          updated_at: '2026-12-03T18:20:00.000000Z',
        };
        return jsonResponse({ error: { code: 'revision_conflict' } }, 412);
      },
    });
    vi.stubGlobal('fetch', fetchMock);

    const el = await mount();
    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('[data-testid="pricing-edit-alias-btn"]')).not.toBeNull();
    });

    (el.shadowRoot!.querySelector('[data-testid="pricing-edit-alias-btn"]') as HTMLElement).click();
    await el.updateComplete;
    (el.shadowRoot!.querySelector('[data-testid="pricing-alias-save-btn"]') as HTMLElement).click();

    await vi.waitFor(() => {
      expect(
        el.shadowRoot!.querySelector('[data-testid="pricing-alias-conflict-alert"]')?.textContent
      ).toContain('412 Precondition Failed');
      const row = el.shadowRoot!.querySelector('[data-testid="pricing-alias-row"]');
      expect(row?.textContent).toContain('claude-opus-4-6');
      expect(row?.textContent).toContain('Updated alias on server');
    });

    const aliasListGets = fetchMock.mock.calls.filter(
      ([url, init]) =>
        url === '/api/v1/admin/pricing/aliases' &&
        ((init as RequestInit | undefined)?.method ?? 'GET').toUpperCase() === 'GET'
    );
    expect(aliasListGets.length).toBeGreaterThanOrEqual(2);
    expect(capturedIfMatch).toBe(`"${SAMPLE_ALIAS.updated_at}"`);
    const saveBtn = el.shadowRoot!.querySelector(
      '[data-testid="pricing-alias-save-btn"]'
    ) as HTMLElement;
    expect(saveBtn.hasAttribute('disabled')).toBe(true);
  });

  it('handles 412 CAS conflict on alias delete: shows alert, disables confirm, and reloads list', async () => {
    setFeatureFlag(TOKENOMICS_PRICING_FLAG, true);
    let capturedIfMatch: string | null = null;
    const aliasesList = [SAMPLE_ALIAS];
    const fetchMock = makeFetchRouter({
      aliases: aliasesList,
      onDeleteAlias: (init) => {
        const hdrs = init?.headers as Record<string, string> | undefined;
        capturedIfMatch = hdrs?.['If-Match'] ?? null;
        aliasesList[0] = {
          ...SAMPLE_ALIAS,
          notes: 'Server-refreshed alias after delete 412',
          updated_at: '2026-12-03T18:30:00.000000Z',
        };
        return jsonResponse({ error: { code: 'revision_conflict' } }, 412);
      },
    });
    vi.stubGlobal('fetch', fetchMock);

    const el = await mount();
    await vi.waitFor(() => {
      expect(
        el.shadowRoot!.querySelector('[data-testid="pricing-delete-alias-btn"]')
      ).not.toBeNull();
    });

    (
      el.shadowRoot!.querySelector('[data-testid="pricing-delete-alias-btn"]') as HTMLElement
    ).click();
    await el.updateComplete;
    (
      el.shadowRoot!.querySelector(
        '[data-testid="pricing-confirm-delete-alias-btn"]'
      ) as HTMLElement
    ).click();

    await vi.waitFor(() => {
      expect(
        el.shadowRoot!.querySelector('[data-testid="pricing-delete-alias-error"]')?.textContent
      ).toContain('412 Precondition Failed');
      expect(
        el.shadowRoot!.querySelector('[data-testid="pricing-alias-row"]')?.textContent
      ).toContain('Server-refreshed alias after delete 412');
    });

    const aliasListGets = fetchMock.mock.calls.filter(
      ([url, init]) =>
        url === '/api/v1/admin/pricing/aliases' &&
        ((init as RequestInit | undefined)?.method ?? 'GET').toUpperCase() === 'GET'
    );
    expect(aliasListGets.length).toBeGreaterThanOrEqual(2);
    expect(capturedIfMatch).toBe(`"${SAMPLE_ALIAS.updated_at}"`);
    const confirmBtn = el.shadowRoot!.querySelector(
      '[data-testid="pricing-confirm-delete-alias-btn"]'
    ) as HTMLElement;
    expect(confirmBtn.hasAttribute('disabled')).toBe(true);
  });

  it('runs catalog lookup and quote preview panels with request-body assertions', async () => {
    setFeatureFlag(TOKENOMICS_PRICING_FLAG, true);
    let capturedQuoteBody: Record<string, unknown> | null = null;
    const fetchMock = makeFetchRouter({
      onCatalog: (url) => {
        if (url.includes('model=')) {
          return jsonResponse({
            snapshot_dates: ['2026-12-02'],
            active_snapshot_date: '2026-12-02',
            pricing_revision: 4,
            resolution: {
              status: 'matched',
              canonical_model: 'claude-sonnet-4-6',
              snapshot_date: '2026-12-02',
              source: 'override',
              row: {
                model_key: 'claude-sonnet-4-6',
                provider: 'anthropic',
                service_tier: 'default',
                context_tier_threshold_tokens: 0,
                input: '2.70',
                output: '13.50',
                cache_read: '0.27',
                cache_write_5m: null,
                cache_write_1h: null,
                pricing_source: 'operator_override',
                priority: 100,
              },
            },
          });
        }
        return jsonResponse({
          snapshot_dates: ['2026-12-02'],
          active_snapshot_date: '2026-12-02',
          pricing_revision: 4,
        });
      },
      onQuote: (init) => {
        capturedQuoteBody = JSON.parse(typeof init?.body === 'string' ? init.body : '{}') as Record<
          string,
          unknown
        >;
        return jsonResponse({
          pricing_revision: 4,
          cost_source: 'override',
          canonical_model: 'claude-sonnet-4-6',
          summable_tokens: 135000,
          total_cost_usd: '0.6615',
          input_cost_usd: '0.27',
          output_cost_usd: '0.3375',
          cache_write_1h_cost_usd: '0.054',
          cost_usd_nanos: 661500000,
          cost_usd_micros: 661500,
        });
      },
    });
    vi.stubGlobal('fetch', fetchMock);

    const el = await mount();
    await vi.waitFor(() => {
      expect(
        el.shadowRoot!.querySelector('[data-testid="pricing-lookup-model-input"]')
      ).not.toBeNull();
    });

    const lookupInput = el.shadowRoot!.querySelector(
      '[data-testid="pricing-lookup-model-input"]'
    ) as HTMLInputElement;
    lookupInput.value = 'anthropic/claude-sonnet-4-6';
    lookupInput.dispatchEvent(new Event('sl-input', { bubbles: true }));
    (
      el.shadowRoot!.querySelector('[data-testid="pricing-lookup-submit-btn"]') as HTMLElement
    ).click();

    await vi.waitFor(() => {
      const result = el.shadowRoot!.querySelector('[data-testid="pricing-lookup-result"]');
      expect(result?.textContent).toContain('claude-sonnet-4-6');
      expect(result?.textContent).toContain('$2.70');
    });

    const setQuoteField = (testId: string, value: string): void => {
      const inp = el.shadowRoot!.querySelector(`[data-testid="${testId}"]`) as HTMLInputElement;
      inp.value = value;
      inp.dispatchEvent(new Event('sl-input', { bubbles: true }));
    };
    setQuoteField('pricing-quote-model-input', 'claude-sonnet-4-6');
    setQuoteField('pricing-quote-cache-write-input', '10000');
    setQuoteField('pricing-quote-cache-write-1h-input', '10000');
    setQuoteField('pricing-quote-context-input', '250000');
    (
      el.shadowRoot!.querySelector('[data-testid="pricing-quote-submit-btn"]') as HTMLElement
    ).click();

    await vi.waitFor(() => {
      expect(
        el.shadowRoot!.querySelector('[data-testid="pricing-quote-total"]')?.textContent?.trim()
      ).toBe('$0.66');
      expect(
        el.shadowRoot!.querySelector('[data-testid="pricing-quote-cache-write-1h-cost"]')
          ?.textContent
      ).toContain('$0.054');
    });
    expect(capturedQuoteBody).toEqual({
      model: 'claude-sonnet-4-6',
      service_tier: 'default',
      calls: 1,
      input_tokens: 100000,
      output_tokens: 25000,
      cache_read_tokens: 0,
      cache_write_tokens: 10000,
      cache_write_1h_tokens: 10000,
      context_input_total: 250000,
    });
  });

  it('hides export and import buttons when tokenomics.pricing flag is off', async () => {
    setFeatureFlag(TOKENOMICS_PRICING_FLAG, false);
    const fetchMock = makeFetchRouter();
    vi.stubGlobal('fetch', fetchMock);

    const el = await mount();
    expect(el.shadowRoot!.querySelector('[data-testid="pricing-export-btn"]')).toBeNull();
    expect(el.shadowRoot!.querySelector('[data-testid="pricing-import-btn"]')).toBeNull();
  });

  it('exports pricing config using ETag revision filename and warns when X-Scion-Pricing-Config-Valid is false', async () => {
    setFeatureFlag(TOKENOMICS_PRICING_FLAG, true);
    const fetchMock = makeFetchRouter({
      onExport: () =>
        new Response(
          JSON.stringify({
            format: 'scion.pricing-config',
            version: 1,
            source: { hub_revision: 7, config_valid: false, config_error: 'overlap' },
            overrides: [],
            aliases: [],
          }),
          {
            status: 200,
            headers: {
              'Content-Type': 'application/json',
              ETag: '"rev-7"',
              'X-Scion-Pricing-Config-Valid': 'false',
            },
          }
        ),
    });
    vi.stubGlobal('fetch', fetchMock);

    const createObjSpy = vi.spyOn(URL, 'createObjectURL').mockReturnValue('blob:mock-export');
    const revokeObjSpy = vi.spyOn(URL, 'revokeObjectURL').mockImplementation(() => {});
    const clickSpy = vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(() => {});
    let downloadedName = '';
    const origAppend = document.body.appendChild.bind(document.body);
    vi.spyOn(document.body, 'appendChild').mockImplementation((node) => {
      if (node instanceof HTMLAnchorElement) {
        downloadedName = node.download;
      }
      return origAppend(node);
    });

    const el = await mount();
    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('[data-testid="pricing-export-btn"]')).not.toBeNull();
    });

    (el.shadowRoot!.querySelector('[data-testid="pricing-export-btn"]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(clickSpy).toHaveBeenCalledTimes(1);
    });
    expect(createObjSpy).toHaveBeenCalledTimes(1);
    expect(revokeObjSpy).toHaveBeenCalledWith('blob:mock-export');
    expect(downloadedName).toBe('scion-pricing-config-rev-7.json');
    expect(
      el.shadowRoot!.querySelector('[data-testid="pricing-export-invalid-warning"]')?.textContent
    ).toContain('X-Scion-Pricing-Config-Valid: false');
  });

  function selectImportFile(
    el: ScionPageAdminPricing,
    name: string,
    content: string,
    sizeOverride?: number
  ): void {
    const input = el.shadowRoot!.querySelector(
      '[data-testid="pricing-import-file-input"]'
    ) as HTMLInputElement;
    const file = new File([content], name, { type: 'application/json' });
    if (sizeOverride !== undefined) {
      Object.defineProperty(file, 'size', { value: sizeOverride });
    }
    Object.defineProperty(file, 'text', { value: () => Promise.resolve(content) });
    Object.defineProperty(input, 'files', { value: [file], configurable: true });
    input.dispatchEvent(new Event('change', { bubbles: true }));
  }

  it('previews import diff with added/changed details, zero-rate warnings, escaped text, and applies with If-Match', async () => {
    setFeatureFlag(TOKENOMICS_PRICING_FLAG, true);
    const importCalls: Array<{ url: string; ifMatch: string | undefined }> = [];
    const fetchMock = makeFetchRouter({
      onImport: (url, init) => {
        const headers = (init?.headers as Record<string, string>) || {};
        importCalls.push({ url, ifMatch: headers['If-Match'] });
        const dryRun = url.includes('dry_run=true');
        return jsonResponse({
          dry_run: dryRun,
          previous_revision: 4,
          pricing_revision: dryRun ? 4 : 5,
          diff: {
            overrides: {
              added: 1,
              changed: 1,
              removed: 0,
              unchanged: 0,
              added_keys: ['<script>free-model</script>|default|0|100|2026-12-01T00:00:00Z'],
              changed_keys: ['claude-sonnet-4-6|default|0|100|2026-12-01T00:00:00Z'],
              added_details: [
                {
                  key: '<script>free-model</script>|default|0|100|2026-12-01T00:00:00Z',
                  fields: [
                    { field: 'input_per_1m', value: '0', zero_rate: true },
                    { field: 'output_per_1m', value: '2.4' },
                  ],
                },
              ],
              changed_details: [
                {
                  key: 'claude-sonnet-4-6|default|0|100|2026-12-01T00:00:00Z',
                  changes: [{ field: 'input_per_1m', old: '2.7', new: '2.5' }],
                },
              ],
              zero_rate_keys: ['<script>free-model</script>|default|0|100|2026-12-01T00:00:00Z'],
            },
            aliases: { added: 0, changed: 0, removed: 0, unchanged: 1 },
          },
        });
      },
    });
    vi.stubGlobal('fetch', fetchMock);

    const el = await mount();
    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('[data-testid="pricing-import-btn"]')).not.toBeNull();
    });

    (el.shadowRoot!.querySelector('[data-testid="pricing-import-btn"]') as HTMLElement).click();
    await el.updateComplete;

    selectImportFile(
      el,
      'pricing-rev-4.json',
      JSON.stringify({
        format: 'scion.pricing-config',
        version: 1,
        source: { hub_revision: 4 },
        overrides: [],
        aliases: [],
      })
    );

    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('[data-testid="pricing-import-diff"]')).not.toBeNull();
    });

    expect(importCalls[0]).toEqual({
      url: '/api/v1/admin/pricing/import?dry_run=true',
      ifMatch: '"rev-4"',
    });

    // Added details, changed old -> new, zero-rate warning banner & badge, and HTML escaping
    const diffEl = el.shadowRoot!.querySelector('[data-testid="pricing-import-diff"]')!;
    expect(diffEl.querySelector('script')).toBeNull();
    expect(diffEl.textContent).toContain('<script>free-model</script>');
    expect(diffEl.textContent).toContain('input_per_1m: 0');
    expect(diffEl.textContent).toContain('input_per_1m: 2.7 → 2.5');
    expect(
      el.shadowRoot!.querySelector('[data-testid="pricing-import-zero-rate-warning"]')?.textContent
    ).toContain('Zero-rate warning');
    expect(
      el.shadowRoot!.querySelectorAll('[data-testid="pricing-import-zero-rate-badge"]').length
    ).toBe(1);

    // Apply import sends If-Match without dry_run
    (
      el.shadowRoot!.querySelector('[data-testid="pricing-import-apply-btn"]') as HTMLElement
    ).click();
    await vi.waitFor(() => {
      expect(importCalls.length).toBe(2);
    });
    expect(importCalls[1]).toEqual({
      url: '/api/v1/admin/pricing/import',
      ifMatch: '"rev-4"',
    });
    await vi.waitFor(() => {
      expect(
        el.shadowRoot!.querySelector('[data-testid="pricing-import-success"]')?.textContent
      ).toContain('usage recorded after saving');
    });
  });

  it('renders located validation problems and truncation marker on 400', async () => {
    setFeatureFlag(TOKENOMICS_PRICING_FLAG, true);
    const fetchMock = makeFetchRouter({
      onImport: () =>
        jsonResponse(
          {
            error: {
              code: 'validation_error',
              message: 'pricing config validation failed (101 problems)',
              details: {
                problems: [
                  { location: '/overrides/0/input_per_1m', message: 'must be non-negative' },
                  { location: '/aliases/1/model_key', message: 'target model not found' },
                  {
                    location: '',
                    message: '15 additional problem(s) omitted (limit of 100 reached)',
                  },
                ],
              },
            },
          },
          400
        ),
    });
    vi.stubGlobal('fetch', fetchMock);

    const el = await mount();
    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('[data-testid="pricing-import-btn"]')).not.toBeNull();
    });
    (el.shadowRoot!.querySelector('[data-testid="pricing-import-btn"]') as HTMLElement).click();
    await el.updateComplete;

    selectImportFile(el, 'invalid.json', '{"format":"scion.pricing-config","version":1}');

    await vi.waitFor(() => {
      expect(
        el.shadowRoot!.querySelector('[data-testid="pricing-import-problems"]')
      ).not.toBeNull();
    });

    const locations = Array.from(
      el.shadowRoot!.querySelectorAll('[data-testid="pricing-import-problem-location"]')
    ).map((n) => n.textContent?.trim());
    expect(locations).toEqual(['/overrides/0/input_per_1m', '/aliases/1/model_key']);

    const truncated = el.shadowRoot!.querySelector(
      '[data-testid="pricing-import-problems-truncated"]'
    );
    expect(truncated).not.toBeNull();
    expect(truncated?.textContent).toContain('15 additional problem(s) omitted');

    const applyBtn = el.shadowRoot!.querySelector('[data-testid="pricing-import-apply-btn"]');
    expect(applyBtn?.hasAttribute('disabled')).toBe(true);
  });

  it('handles 412 stale export conflict with source.hub_revision and allows re-preview against current rev, and handles 413', async () => {
    setFeatureFlag(TOKENOMICS_PRICING_FLAG, true);
    const seenIfMatch: Array<string | undefined> = [];
    let force413 = false;
    const fetchMock = makeFetchRouter({
      onImport: (_url, init) => {
        const headers = (init?.headers as Record<string, string>) || {};
        seenIfMatch.push(headers['If-Match']);
        if (force413) {
          return jsonResponse({ error: { code: 'payload_too_large', message: 'too large' } }, 413);
        }
        if (headers['If-Match'] !== '"rev-4"') {
          return jsonResponse(
            { error: { code: 'precondition_failed', message: 'revision mismatch' } },
            412
          );
        }
        return jsonResponse({
          dry_run: true,
          previous_revision: 4,
          pricing_revision: 4,
          diff: {
            overrides: { added: 0, changed: 0, removed: 0, unchanged: 1 },
            aliases: { added: 0, changed: 0, removed: 0, unchanged: 1 },
          },
        });
      },
    });
    vi.stubGlobal('fetch', fetchMock);

    const el = await mount();
    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('[data-testid="pricing-import-btn"]')).not.toBeNull();
    });
    (el.shadowRoot!.querySelector('[data-testid="pricing-import-btn"]') as HTMLElement).click();
    await el.updateComplete;

    // Stale export (hub_revision: 2 vs current 4) -> 412 conflict
    selectImportFile(
      el,
      'stale-rev-2.json',
      JSON.stringify({
        format: 'scion.pricing-config',
        version: 1,
        source: { hub_revision: 2 },
        overrides: [],
        aliases: [],
      })
    );

    await vi.waitFor(() => {
      expect(
        el.shadowRoot!.querySelector('[data-testid="pricing-import-conflict"]')
      ).not.toBeNull();
    });
    expect(seenIfMatch[0]).toBe('"rev-2"');
    expect(
      el.shadowRoot!.querySelector('[data-testid="pricing-import-conflict"]')?.textContent
    ).toContain('revision #2');

    // Click "Re-preview against current Rev #4" -> retries with If-Match: "rev-4"
    (
      el.shadowRoot!.querySelector(
        '[data-testid="pricing-import-use-current-rev-btn"]'
      ) as HTMLElement
    ).click();
    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('[data-testid="pricing-import-diff"]')).not.toBeNull();
    });
    expect(seenIfMatch[1]).toBe('"rev-4"');

    // Server 413 response
    force413 = true;
    selectImportFile(el, 'big-server.json', '{"format":"scion.pricing-config","version":1}');
    await vi.waitFor(() => {
      expect(
        el.shadowRoot!.querySelector('[data-testid="pricing-import-too-large"]')
      ).not.toBeNull();
    });

    // Client-side >2 MiB rejection (no network request)
    const callsBeforeOversize = seenIfMatch.length;
    selectImportFile(el, 'huge-client.json', '{}', 2 * 1024 * 1024 + 1);
    await el.updateComplete;
    expect(
      el.shadowRoot!.querySelector('[data-testid="pricing-import-too-large"]')?.textContent
    ).toContain('2 MiB');
    expect(seenIfMatch.length).toBe(callsBeforeOversize);
  });

  it('drops stale slow dry-run responses (File A slow, File B fast succeeds or fails) so Apply never submits unpreviewed content', async () => {
    setFeatureFlag(TOKENOMICS_PRICING_FLAG, true);

    let resolveFileADryRun: ((res: Response) => void) | null = null;
    const applyRequests: Array<{ body: string; ifMatch: string | undefined }> = [];
    let fileBShouldFail = false;

    const fetchMock = makeFetchRouter({
      onImport: (url, init) => {
        const body = typeof init?.body === 'string' ? init.body : '';
        const headers = (init?.headers as Record<string, string>) || {};
        if (!url.includes('dry_run=true')) {
          applyRequests.push({ body, ifMatch: headers['If-Match'] });
          return jsonResponse({
            dry_run: false,
            previous_revision: 4,
            pricing_revision: 5,
            diff: {
              overrides: { added: 1, changed: 0, removed: 0, unchanged: 0 },
              aliases: { added: 0, changed: 0, removed: 0, unchanged: 0 },
            },
          });
        }
        if (body.includes('file-a')) {
          return new Promise<Response>((resolve) => {
            resolveFileADryRun = resolve;
          }) as unknown as Response;
        }
        if (fileBShouldFail) {
          return jsonResponse({ error: { message: 'internal server error' } }, 500);
        }
        return jsonResponse({
          dry_run: true,
          previous_revision: 4,
          pricing_revision: 4,
          diff: {
            overrides: {
              added: 1,
              changed: 0,
              removed: 0,
              unchanged: 0,
              added_keys: ['model-from-file-b|default|0|100|2026-12-01T00:00:00Z'],
            },
            aliases: { added: 0, changed: 0, removed: 0, unchanged: 0 },
          },
        });
      },
    });
    vi.stubGlobal('fetch', fetchMock);

    const el = await mount();
    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('[data-testid="pricing-import-btn"]')).not.toBeNull();
    });
    (el.shadowRoot!.querySelector('[data-testid="pricing-import-btn"]') as HTMLElement).click();
    await el.updateComplete;

    // Case 1: File A slow, File B fast succeeds -> late File A response ignored; Apply sends File B
    const bodyA = JSON.stringify({ format: 'scion.pricing-config', version: 1, tag: 'file-a' });
    const bodyB = JSON.stringify({ format: 'scion.pricing-config', version: 1, tag: 'file-b' });
    selectImportFile(el, 'file-a.json', bodyA);
    await vi.waitFor(() => {
      expect(resolveFileADryRun).not.toBeNull();
    });
    selectImportFile(el, 'file-b.json', bodyB);
    await vi.waitFor(() => {
      expect(
        el.shadowRoot!.querySelector('[data-testid="pricing-import-diff"]')?.textContent
      ).toContain('model-from-file-b');
    });

    // Late resolution of File A must NOT overwrite File B's diff
    resolveFileADryRun!(
      jsonResponse({
        dry_run: true,
        previous_revision: 4,
        pricing_revision: 4,
        diff: {
          overrides: {
            added: 1,
            changed: 0,
            removed: 0,
            unchanged: 0,
            added_keys: ['model-from-file-a|default|0|100|2026-12-01T00:00:00Z'],
          },
          aliases: { added: 0, changed: 0, removed: 0, unchanged: 0 },
        },
      })
    );
    await Promise.resolve();
    await el.updateComplete;

    expect(
      el.shadowRoot!.querySelector('[data-testid="pricing-import-diff"]')?.textContent
    ).toContain('model-from-file-b');
    expect(
      el.shadowRoot!.querySelector('[data-testid="pricing-import-diff"]')?.textContent
    ).not.toContain('model-from-file-a');

    // Apply must submit File B's exact body
    (
      el.shadowRoot!.querySelector('[data-testid="pricing-import-apply-btn"]') as HTMLElement
    ).click();
    await vi.waitFor(() => {
      expect(applyRequests.length).toBe(1);
    });
    expect(applyRequests[0].body).toBe(bodyB);
    expect(applyRequests[0].ifMatch).toBe('"rev-4"');

    // Case 2: Re-open dialog; File A slow, File B fails (500) -> late File A ignored, Apply stays disabled
    resolveFileADryRun = null;
    fileBShouldFail = true;
    (el.shadowRoot!.querySelector('[data-testid="pricing-import-btn"]') as HTMLElement).click();
    await el.updateComplete;

    selectImportFile(el, 'file-a.json', bodyA);
    await vi.waitFor(() => {
      expect(resolveFileADryRun).not.toBeNull();
    });
    selectImportFile(el, 'file-b-fail.json', bodyB);
    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('[data-testid="pricing-import-error"]')).not.toBeNull();
    });

    resolveFileADryRun!(
      jsonResponse({
        dry_run: true,
        previous_revision: 4,
        pricing_revision: 4,
        diff: {
          overrides: {
            added: 1,
            changed: 0,
            removed: 0,
            unchanged: 0,
            added_keys: ['model-from-file-a|default|0|100|2026-12-01T00:00:00Z'],
          },
          aliases: { added: 0, changed: 0, removed: 0, unchanged: 0 },
        },
      })
    );
    await Promise.resolve();
    await el.updateComplete;

    expect(el.shadowRoot!.querySelector('[data-testid="pricing-import-diff"]')).toBeNull();
    expect(
      el
        .shadowRoot!.querySelector('[data-testid="pricing-import-apply-btn"]')
        ?.hasAttribute('disabled')
    ).toBe(true);
  });

  it('keeps previewed If-Match immutable on Apply even when live pricingRevision advances, and surfaces 0-byte empty file error', async () => {
    setFeatureFlag(TOKENOMICS_PRICING_FLAG, true);
    let serverRev = 4;
    const importCalls: Array<{ url: string; ifMatch: string | undefined; body: string }> = [];

    const fetchMock = vi.fn(
      (input: string | URL | Request, init?: RequestInit): Promise<Response> => {
        const url =
          typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
        const method = (init?.method ?? 'GET').toUpperCase();
        if (url === '/api/v1/admin/pricing/overrides' && method === 'GET') {
          return Promise.resolve(
            jsonResponse({
              overrides: [SAMPLE_OVERRIDE],
              total_count: 1,
              pricing_revision: serverRev,
            })
          );
        }
        if (url === '/api/v1/admin/pricing/aliases' && method === 'GET') {
          return Promise.resolve(
            jsonResponse({ aliases: [SAMPLE_ALIAS], total_count: 1, pricing_revision: serverRev })
          );
        }
        if (url.startsWith('/api/v1/admin/pricing/catalog') && method === 'GET') {
          return Promise.resolve(
            jsonResponse({
              snapshot_dates: ['2026-12-02'],
              active_snapshot_date: '2026-12-02',
              pricing_revision: serverRev,
            })
          );
        }
        if (url.startsWith('/api/v1/admin/pricing/import') && method === 'POST') {
          const headers = (init?.headers as Record<string, string>) || {};
          const body = typeof init?.body === 'string' ? init.body : '';
          importCalls.push({ url, ifMatch: headers['If-Match'], body });
          if (url.includes('dry_run=true')) {
            return Promise.resolve(
              jsonResponse({
                dry_run: true,
                previous_revision: serverRev,
                pricing_revision: serverRev,
                diff: {
                  overrides: {
                    added: 0,
                    changed: 1,
                    removed: 0,
                    unchanged: 0,
                    changed_details: [
                      {
                        key: 'claude-sonnet-4-6|default|0|100|2026-12-01T00:00:00Z',
                        changes: [{ field: 'input_per_1m', old: '2.7', new: '0', zero_rate: true }],
                      },
                    ],
                  },
                  aliases: { added: 0, changed: 0, removed: 0, unchanged: 1 },
                },
              })
            );
          }
          return Promise.resolve(
            jsonResponse(
              { error: { code: 'precondition_failed', message: 'revision changed' } },
              412
            )
          );
        }
        return Promise.resolve(jsonResponse({}, 404));
      }
    );
    vi.stubGlobal('fetch', fetchMock);

    const el = await mount();
    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('[data-testid="pricing-import-btn"]')).not.toBeNull();
    });
    (el.shadowRoot!.querySelector('[data-testid="pricing-import-btn"]') as HTMLElement).click();
    await el.updateComplete;

    // 0-byte empty file -> immediate clear error, no network call
    selectImportFile(el, 'empty.json', '', 0);
    await el.updateComplete;
    expect(
      el.shadowRoot!.querySelector('[data-testid="pricing-import-error"]')?.textContent
    ).toContain('empty (0 bytes)');
    expect(importCalls.length).toBe(0);

    // Externally authored file without source.hub_revision -> previews at rev-4
    const externalBody = JSON.stringify({
      format: 'scion.pricing-config',
      version: 1,
      overrides: [],
      aliases: [],
    });
    selectImportFile(el, 'external.json', externalBody);
    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('[data-testid="pricing-import-diff"]')).not.toBeNull();
    });
    expect(importCalls[0].ifMatch).toBe('"rev-4"');
    // Zero-rate badge on changed_details row
    expect(
      el.shadowRoot!.querySelector('[data-testid="pricing-import-zero-rate-warning"]')
    ).not.toBeNull();
    expect(
      el.shadowRoot!.querySelectorAll('[data-testid="pricing-import-zero-rate-badge"]').length
    ).toBe(1);

    // Live pricingRevision advances to 9 before Apply is clicked
    serverRev = 9;
    (el as unknown as { pricingRevision: number }).pricingRevision = 9;
    await el.updateComplete;

    // Apply MUST still send previewed If-Match ("rev-4"), NOT drifted "rev-9", and handle 412
    (
      el.shadowRoot!.querySelector('[data-testid="pricing-import-apply-btn"]') as HTMLElement
    ).click();
    await vi.waitFor(() => {
      expect(importCalls.length).toBe(2);
      expect(
        el.shadowRoot!.querySelector('[data-testid="pricing-import-conflict"]')
      ).not.toBeNull();
    });
    expect(importCalls[1].ifMatch).toBe('"rev-4"');
    expect(importCalls[1].body).toBe(externalBody);
    // Re-preview button reflects refreshed rev #9 after loadAll()
    expect(
      el.shadowRoot!.querySelector('[data-testid="pricing-import-use-current-rev-btn"]')
        ?.textContent
    ).toContain('Rev #9');
  });

  it('does not render a duplicate nested warning alert inside pricing-export-error when export fails after invalid header', async () => {
    setFeatureFlag(TOKENOMICS_PRICING_FLAG, true);
    const fetchMock = makeFetchRouter({
      onExport: () => {
        const res = new Response('partial', {
          status: 200,
          headers: {
            'Content-Type': 'application/json',
            ETag: '"rev-4"',
            'X-Scion-Pricing-Config-Valid': 'false',
          },
        });
        vi.spyOn(res, 'text').mockRejectedValue(new Error('stream aborted'));
        return res;
      },
    });
    vi.stubGlobal('fetch', fetchMock);

    const el = await mount();
    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('[data-testid="pricing-export-btn"]')).not.toBeNull();
    });

    (el.shadowRoot!.querySelector('[data-testid="pricing-export-btn"]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('[data-testid="pricing-export-error"]')).not.toBeNull();
    });

    const warnings = el.shadowRoot!.querySelectorAll(
      '[data-testid="pricing-export-invalid-warning"]'
    );
    expect(warnings.length).toBe(1);
    const errAlert = el.shadowRoot!.querySelector('[data-testid="pricing-export-error"]')!;
    expect(errAlert.querySelector('[data-testid="pricing-export-invalid-warning"]')).toBeNull();
  });
});
