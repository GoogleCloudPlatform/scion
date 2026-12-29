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
 * Tests for admin-quotas.ts's usage-detail rendering (ptone/scion#2061 P2.2,
 * design.md Amendment A1).
 *
 * The backend does not produce brokerAgentLimitSource: "not_enforced" yet
 * (P1b, ptone/scion#2270, is a separate in-progress PR) — this test stubs
 * the usage-by-limit response with that source to pin the rendering
 * contract ahead of the backend wiring: a broker-scoped reservation whose
 * cap is not currently enforced must show a visible "not enforced" marker
 * next to the cap in the Active Usage detail panel.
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

const LIMIT_ID = 'limit-max-agents-per-broker';

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

const LIMIT_DEFINITION = {
  id: LIMIT_ID,
  name: 'max_agents_per_broker',
  resourceType: 'agent',
  unit: 'count',
  description: 'Max concurrent agents per broker',
  defaultValue: 30,
  system: true,
  createdAt: new Date().toISOString(),
  updatedAt: new Date().toISOString(),
};

function makeReservation(source: string) {
  return {
    id: 'res-1',
    limitDefinitionId: LIMIT_ID,
    subjectId: 'broker-1',
    scopeType: 'broker',
    scopeId: 'broker-1',
    resourceId: 'agent-1',
    reserved: 1,
    createdAt: new Date().toISOString(),
    brokerAgentLimit: 30,
    brokerAgentLimitSource: source,
  };
}

function createFetchHandler(reservation: ReturnType<typeof makeReservation>) {
  return (url: string | URL | Request): Promise<Response> => {
    const path = typeof url === 'string' ? url : url instanceof URL ? url.href : url.url;
    if (path.endsWith('/api/v1/admin/limits')) {
      return Promise.resolve(jsonResponse({ items: [LIMIT_DEFINITION] }));
    }
    if (path.endsWith('/api/v1/admin/usage')) {
      return Promise.resolve(
        jsonResponse({ items: [{ limitDefinition: LIMIT_DEFINITION, activeCount: 1 }] })
      );
    }
    if (path.endsWith(`/api/v1/admin/limits/${LIMIT_ID}/entitlements`)) {
      return Promise.resolve(jsonResponse({ items: [] }));
    }
    if (path.endsWith(`/api/v1/admin/usage/${LIMIT_ID}`)) {
      return Promise.resolve(
        jsonResponse({
          limitDefinition: LIMIT_DEFINITION,
          reservations: [reservation],
          totalActive: 1,
        })
      );
    }
    return Promise.resolve(jsonResponse({}, 404));
  };
}

async function mountAdminQuotasPage(
  reservation: ReturnType<typeof makeReservation>
): Promise<HTMLElement & { updateComplete: Promise<boolean> }> {
  vi.stubGlobal('fetch', vi.fn(createFetchHandler(reservation)));
  const el = document.createElement('scion-page-admin-quotas') as HTMLElement & {
    updateComplete: Promise<boolean>;
  };
  document.body.appendChild(el);
  await el.updateComplete;
  await new Promise((resolve) => setTimeout(resolve, 20));
  await el.updateComplete;
  return el;
}

async function expandFirstRow(
  element: HTMLElement & { updateComplete: Promise<boolean> }
): Promise<void> {
  const row = element.shadowRoot?.querySelector('tr.clickable');
  expect(row).not.toBeNull();
  (row as HTMLElement).click();
  await element.updateComplete;
  await new Promise((resolve) => setTimeout(resolve, 20));
  await element.updateComplete;
}

describe('scion-page-admin-quotas — not_enforced marker (design.md Amendment A1)', () => {
  let element: (HTMLElement & { updateComplete: Promise<boolean> }) | null = null;

  beforeAll(async () => {
    await import('./admin-quotas.js');
  }, 60_000);

  afterEach(() => {
    element?.remove();
    element = null;
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
  });

  it('shows a visible "not enforced" marker and keeps the cap value when the source is not_enforced', async () => {
    // Stubbed: the backend doesn't produce this source yet (P1b in progress).
    element = await mountAdminQuotasPage(makeReservation('not_enforced'));
    await expandFirstRow(element);

    const text = element.shadowRoot?.textContent?.replace(/\s+/g, ' ').trim() ?? '';
    expect(text).toContain('Broker cap:');
    // The value must be kept (A1: "keep the resolved value"), not omitted.
    expect(text).toContain('Broker cap: 30');
    expect(text.toLowerCase()).toContain('not enforced');

    const marker = element.shadowRoot?.querySelector('.not-enforced-marker');
    expect(marker).not.toBeNull();
    expect(marker?.textContent?.toLowerCase()).toContain('not enforced');
  });

  it('does not show the marker for an enforced source (hub_default)', async () => {
    element = await mountAdminQuotasPage(makeReservation('hub_default'));
    await expandFirstRow(element);

    const text = element.shadowRoot?.textContent?.replace(/\s+/g, ' ').trim() ?? '';
    expect(text).toContain('Broker cap: 30');
    expect(text).toContain('(hub_default)');
    expect(text.toLowerCase()).not.toContain('not enforced');
    expect(element.shadowRoot?.querySelector('.not-enforced-marker')).toBeNull();
  });
});

// ptone/scion#6033: max_agents_per_project's summary count is a sum across
// every project, while its cap applies per project, so the row shows the
// count only, labelled, never an "n / cap" fraction or a progress bar.
describe('scion-page-admin-quotas — per-project limit row', () => {
  const PROJECT_LIMIT = {
    ...LIMIT_DEFINITION,
    id: 'limit-max-agents-per-project',
    name: 'max_agents_per_project',
    description: 'Maximum agents per project',
    defaultValue: 5,
  };
  let element: (HTMLElement & { updateComplete: Promise<boolean> }) | null = null;

  beforeAll(async () => {
    await import('./admin-quotas.js');
  }, 60_000);

  afterEach(() => {
    element?.remove();
    element = null;
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
  });

  it('shows the hub-wide count with the per-project label and no fraction', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn((url: string | URL | Request): Promise<Response> => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.href : url.url;
        if (path.endsWith('/api/v1/admin/limits')) {
          return Promise.resolve(jsonResponse({ items: [PROJECT_LIMIT] }));
        }
        if (path.endsWith('/api/v1/admin/usage')) {
          return Promise.resolve(
            jsonResponse({ items: [{ limitDefinition: PROJECT_LIMIT, activeCount: 31 }] })
          );
        }
        return Promise.resolve(jsonResponse({}, 404));
      })
    );
    const el = document.createElement('scion-page-admin-quotas') as HTMLElement & {
      updateComplete: Promise<boolean>;
    };
    element = el;
    document.body.appendChild(el);
    await el.updateComplete;
    await new Promise((resolve) => setTimeout(resolve, 20));
    await el.updateComplete;

    const row = el.shadowRoot?.querySelector('tr.clickable');
    expect(row).not.toBeNull();
    const text = row?.textContent?.replace(/\s+/g, ' ').trim() ?? '';
    expect(text).toContain('31');
    expect(text).toContain("across all projects; cap applies per project (creator's resolved cap)");
    expect(text).not.toContain('31 / 5');
    expect(row?.querySelector('sl-progress-bar')).toBeNull();
  });
});

describe('scion-page-admin-quotas — llm_tokens limits & entitlement edit (ptone/scion#9243)', () => {
  const TOKEN_LIMIT = {
    id: 'limit-tokens-proj-day',
    name: 'llm_tokens_per_project_day',
    resourceType: 'llm_tokens',
    unit: 'tokens',
    description: 'Daily raw token budget per project',
    defaultValue: 0,
    system: true,
    createdAt: new Date().toISOString(),
    updatedAt: new Date().toISOString(),
  };

  const GROUP_POOL_LIMIT = {
    id: 'limit-tokens-group-month',
    name: 'llm_tokens_per_group_month',
    resourceType: 'llm_tokens',
    unit: 'tokens',
    description: 'Monthly pooled raw token budget per group',
    defaultValue: 0,
    system: true,
    createdAt: new Date().toISOString(),
    updatedAt: new Date().toISOString(),
  };

  const BINDING_NO_ACTION = {
    id: 'bind-1',
    limitDefinitionId: TOKEN_LIMIT.id,
    subjectType: 'system_default',
    subjectId: '',
    scopeType: 'project',
    scopeId: 'proj-1',
    value: 5_000_000,
    tokenAction: null,
    createdBy: 'admin@example.com',
    createdAt: new Date().toISOString(),
    updatedAt: '2026-11-28T10:00:00Z',
  };

  let element: (HTMLElement & { updateComplete: Promise<boolean> }) | null = null;

  beforeAll(async () => {
    await import('./admin-quotas.js');
  }, 60_000);

  afterEach(() => {
    element?.remove();
    element = null;
    delete window.__SCION_FEATURES__;
    resetServerFlagStateForTests();
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
  });

  it('hides llm_tokens limits when tokenomics.token_budgets is off', async () => {
    setFeatureFlag(TOKENOMICS_USAGE_LEDGER_FLAG, true);
    setFeatureFlag(TOKENOMICS_TOKEN_BUDGETS_FLAG, false);

    vi.stubGlobal(
      'fetch',
      vi.fn((url: string | URL | Request): Promise<Response> => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.href : url.url;
        if (path.endsWith('/api/v1/admin/limits')) {
          return Promise.resolve(jsonResponse({ items: [LIMIT_DEFINITION, TOKEN_LIMIT] }));
        }
        if (path.endsWith('/api/v1/admin/usage')) {
          return Promise.resolve(jsonResponse({ items: [] }));
        }
        return Promise.resolve(jsonResponse({}, 404));
      })
    );

    element = document.createElement('scion-page-admin-quotas') as HTMLElement & {
      updateComplete: Promise<boolean>;
    };
    document.body.appendChild(element);
    await vi.waitFor(() => {
      expect(element?.shadowRoot?.querySelectorAll('tr.clickable').length).toBe(1);
    });
    expect(element.shadowRoot?.textContent).not.toContain('llm_tokens_per_project_day');
  });

  it('edits an llm_tokens binding sending explicit pause_new tokenAction and If-Match from list updatedAt, and handles 412', async () => {
    setFeatureFlag(TOKENOMICS_USAGE_LEDGER_FLAG, true);
    setFeatureFlag(TOKENOMICS_TOKEN_BUDGETS_FLAG, true);

    const putCalls: Array<{
      url: string;
      headers: Record<string, string>;
      body: Record<string, unknown>;
    }> = [];
    let putCount = 0;

    vi.stubGlobal(
      'fetch',
      vi.fn((url: string | URL | Request, init?: RequestInit): Promise<Response> => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.href : url.url;
        const method = (init?.method || 'GET').toUpperCase();
        if (path.endsWith('/api/v1/admin/limits')) {
          return Promise.resolve(jsonResponse({ items: [TOKEN_LIMIT, GROUP_POOL_LIMIT] }));
        }
        if (path.endsWith('/api/v1/admin/usage')) {
          return Promise.resolve(jsonResponse({ items: [] }));
        }
        if (path.endsWith(`/api/v1/admin/limits/${TOKEN_LIMIT.id}/entitlements`)) {
          return Promise.resolve(jsonResponse({ items: [BINDING_NO_ACTION] }));
        }
        if (path.endsWith(`/api/v1/admin/usage/${TOKEN_LIMIT.id}`)) {
          return Promise.resolve(
            jsonResponse({ limitDefinition: TOKEN_LIMIT, reservations: [], totalActive: 0 })
          );
        }
        if (
          path.endsWith(`/api/v1/admin/entitlements/${BINDING_NO_ACTION.id}`) &&
          method === 'PUT'
        ) {
          putCount++;
          putCalls.push({
            url: path,
            headers: (init?.headers as Record<string, string>) || {},
            body: JSON.parse(typeof init?.body === 'string' ? init.body : '{}') as Record<
              string,
              unknown
            >,
          });
          if (putCount === 1) {
            return Promise.resolve(jsonResponse({ error: 'revision mismatch' }, 412));
          }
          return Promise.resolve(jsonResponse({ ...BINDING_NO_ACTION, tokenAction: 'pause_new' }));
        }
        return Promise.resolve(jsonResponse({}, 404));
      })
    );

    element = document.createElement('scion-page-admin-quotas') as HTMLElement & {
      updateComplete: Promise<boolean>;
    };
    document.body.appendChild(element);

    await vi.waitFor(() => {
      expect(element?.shadowRoot?.querySelectorAll('tr.clickable').length).toBe(2);
    });

    // Expand first row (TOKEN_LIMIT)
    const rows = element.shadowRoot?.querySelectorAll('tr.clickable');
    (rows?.[0] as HTMLElement).click();
    await vi.waitFor(() => {
      expect(
        element?.shadowRoot?.querySelector('[data-testid="edit-entitlement-btn"]')
      ).not.toBeNull();
    });

    // Action badge defaults to Pause new launches when stored tokenAction is null
    expect(
      element.shadowRoot
        ?.querySelector('[data-testid="entitlement-token-action"]')
        ?.textContent?.trim()
    ).toBe('Pause new launches');

    // Click edit
    (
      element.shadowRoot?.querySelector('[data-testid="edit-entitlement-btn"]') as HTMLElement
    ).click();
    await vi.waitFor(() => {
      const sel = element?.shadowRoot?.querySelector(
        '[data-testid="entitlement-token-action-select"]'
      ) as (HTMLElement & { value?: string }) | null;
      expect(sel?.getAttribute('value')).toBe('pause_new');
    });

    // Submit -> hits 412, verifies If-Match derived from list updatedAt and explicit pause_new tokenAction
    (
      element.shadowRoot?.querySelector('[data-testid="entitlement-submit-btn"]') as HTMLElement
    ).click();
    await vi.waitFor(() => {
      expect(putCalls.length).toBe(1);
      expect(
        element?.shadowRoot?.querySelector('[data-testid="entitlement-dialog-error"]')?.textContent
      ).toContain('412');
    });

    expect(putCalls[0].headers['If-Match']).toBe('"2026-11-28T10:00:00Z"');
    expect(putCalls[0].body.tokenAction).toBe('pause_new');
    expect(putCalls[0].body.subjectType).toBe('system_default');
    expect(putCalls[0].body.subjectId).toBe('');
  });

  it('locks subject type to group and shows non-additive notice for pooled group limits', async () => {
    setFeatureFlag(TOKENOMICS_USAGE_LEDGER_FLAG, true);
    setFeatureFlag(TOKENOMICS_TOKEN_BUDGETS_FLAG, true);

    vi.stubGlobal(
      'fetch',
      vi.fn((url: string | URL | Request): Promise<Response> => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.href : url.url;
        if (path.endsWith('/api/v1/admin/limits')) {
          return Promise.resolve(jsonResponse({ items: [GROUP_POOL_LIMIT] }));
        }
        if (path.endsWith('/api/v1/admin/usage')) {
          return Promise.resolve(jsonResponse({ items: [] }));
        }
        if (path.endsWith(`/api/v1/admin/limits/${GROUP_POOL_LIMIT.id}/entitlements`)) {
          return Promise.resolve(jsonResponse({ items: [] }));
        }
        if (path.endsWith(`/api/v1/admin/usage/${GROUP_POOL_LIMIT.id}`)) {
          return Promise.resolve(
            jsonResponse({ limitDefinition: GROUP_POOL_LIMIT, reservations: [], totalActive: 0 })
          );
        }
        return Promise.resolve(jsonResponse({}, 404));
      })
    );

    element = document.createElement('scion-page-admin-quotas') as HTMLElement & {
      updateComplete: Promise<boolean>;
    };
    document.body.appendChild(element);

    await vi.waitFor(() => {
      expect(element?.shadowRoot?.querySelector('tr.clickable')).not.toBeNull();
    });
    (element.shadowRoot?.querySelector('tr.clickable') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(
        element?.shadowRoot?.querySelector('[data-testid="add-entitlement-btn"]')
      ).not.toBeNull();
    });
    (
      element.shadowRoot?.querySelector('[data-testid="add-entitlement-btn"]') as HTMLElement
    ).click();
    await element.updateComplete;

    expect(
      element.shadowRoot?.querySelector('[data-testid="pooled-group-binding-notice"]')?.textContent
    ).toContain('non-additive');
    const subjType = element.shadowRoot?.querySelector('[data-testid="entitlement-subject-type"]');
    expect(subjType?.getAttribute('value')).toBe('group');
    expect(subjType?.hasAttribute('disabled')).toBe(true);
  });

  it('sends list updatedAt as If-Match (preserving microseconds) so a concurrent admin update causes 412 instead of silent revert, while keeping typed edits', async () => {
    setFeatureFlag(TOKENOMICS_USAGE_LEDGER_FLAG, true);
    setFeatureFlag(TOKENOMICS_TOKEN_BUDGETS_FLAG, true);

    const INITIAL_BINDING = {
      ...BINDING_NO_ACTION,
      value: 5_000_000,
      updatedAt: '2026-11-28T10:00:00.123456Z',
    };
    const CONCURRENT_BINDING = {
      ...BINDING_NO_ACTION,
      value: 7_000_000,
      tokenAction: 'notify_only',
      updatedAt: '2026-11-28T11:00:00.654321Z',
    };

    // Simulate another admin modifying the binding on the Hub after the list loaded.
    let serverBinding = INITIAL_BINDING;
    let getByIdCalls = 0;
    const putCalls: Array<{ headers: Record<string, string>; body: Record<string, unknown> }> = [];

    vi.stubGlobal(
      'fetch',
      vi.fn((url: string | URL | Request, init?: RequestInit): Promise<Response> => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.href : url.url;
        const method = (init?.method || 'GET').toUpperCase();
        if (path.endsWith('/api/v1/admin/limits')) {
          return Promise.resolve(jsonResponse({ items: [TOKEN_LIMIT] }));
        }
        if (path.endsWith('/api/v1/admin/usage')) {
          return Promise.resolve(jsonResponse({ items: [] }));
        }
        if (path.endsWith(`/api/v1/admin/limits/${TOKEN_LIMIT.id}/entitlements`)) {
          return Promise.resolve(jsonResponse({ items: [serverBinding] }));
        }
        if (path.endsWith(`/api/v1/admin/usage/${TOKEN_LIMIT.id}`)) {
          return Promise.resolve(
            jsonResponse({ limitDefinition: TOKEN_LIMIT, reservations: [], totalActive: 0 })
          );
        }
        if (path.endsWith(`/api/v1/admin/entitlements/${INITIAL_BINDING.id}`) && method === 'GET') {
          getByIdCalls++;
          return Promise.resolve(
            new Response(JSON.stringify(serverBinding), {
              status: 200,
              headers: {
                'Content-Type': 'application/json',
                ETag: `"${serverBinding.updatedAt}"`,
              },
            })
          );
        }
        if (path.endsWith(`/api/v1/admin/entitlements/${INITIAL_BINDING.id}`) && method === 'PUT') {
          const headers = (init?.headers as Record<string, string>) || {};
          const body = JSON.parse(typeof init?.body === 'string' ? init.body : '{}') as Record<
            string,
            unknown
          >;
          putCalls.push({ headers, body });
          if (headers['If-Match'] !== `"${serverBinding.updatedAt}"`) {
            return Promise.resolve(jsonResponse({ error: 'revision mismatch' }, 412));
          }
          return Promise.resolve(jsonResponse({ ...serverBinding, ...body }));
        }
        return Promise.resolve(jsonResponse({}, 404));
      })
    );

    element = document.createElement('scion-page-admin-quotas') as HTMLElement & {
      updateComplete: Promise<boolean>;
    };
    document.body.appendChild(element);

    await vi.waitFor(() => {
      expect(element?.shadowRoot?.querySelector('tr.clickable')).not.toBeNull();
    });
    (element.shadowRoot?.querySelector('tr.clickable') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(
        element?.shadowRoot?.querySelector('[data-testid="edit-entitlement-btn"]')
      ).not.toBeNull();
    });

    // Concurrent admin updates the binding on the Hub before this admin clicks Edit
    serverBinding = CONCURRENT_BINDING;

    (
      element.shadowRoot?.querySelector('[data-testid="edit-entitlement-btn"]') as HTMLElement
    ).click();
    await element.updateComplete;

    // Admin types a new value (not overwritten by any background GET)
    const valueInput = element.shadowRoot?.querySelector(
      '[data-testid="entitlement-value"]'
    ) as HTMLInputElement;
    valueInput.value = '9000000';
    valueInput.dispatchEvent(new CustomEvent('sl-input', { bubbles: true }));
    await element.updateComplete;

    // Submit: must carry the list row's revision (10:00:00.123456Z), NOT the
    // concurrent server revision, so the Hub returns 412 and never reverts.
    (
      element.shadowRoot?.querySelector('[data-testid="entitlement-submit-btn"]') as HTMLElement
    ).click();
    await vi.waitFor(() => {
      expect(putCalls.length).toBe(1);
      expect(
        element?.shadowRoot?.querySelector('[data-testid="entitlement-dialog-error"]')?.textContent
      ).toContain('412');
    });

    expect(getByIdCalls).toBe(0);
    expect(putCalls[0].headers['If-Match']).toBe('"2026-11-28T10:00:00.123456Z"');
    expect(putCalls[0].body.value).toBe(9_000_000);
    // The 412 handler refreshes the entitlements table with the concurrent 7M / notify_only binding.
    await vi.waitFor(() => {
      expect(
        element?.shadowRoot
          ?.querySelector('[data-testid="entitlement-token-action"]')
          ?.textContent?.trim()
      ).toBe('Notify only');
    });
  });

  const COST_LIMIT = {
    id: 'limit-llm-cost-proj-day',
    name: 'llm_cost_usd_per_project_day',
    resourceType: 'llm_cost',
    unit: 'usd_micros',
    description: 'Daily estimated USD cost cap per project',
    defaultValue: 50_000_000,
    system: true,
    createdAt: '2026-12-01T00:00:00Z',
    updatedAt: '2026-12-03T12:00:00Z',
  };

  it('hides llm_cost limits when tokenomics.pricing flag is off and shows them in USD when on', async () => {
    setFeatureFlag(TOKENOMICS_USAGE_LEDGER_FLAG, true);
    setFeatureFlag(TOKENOMICS_TOKEN_BUDGETS_FLAG, true);
    setFeatureFlag(TOKENOMICS_PRICING_FLAG, false);

    vi.stubGlobal(
      'fetch',
      vi.fn((url: string | URL | Request): Promise<Response> => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.href : url.url;
        if (path.endsWith('/api/v1/admin/limits')) {
          return Promise.resolve(jsonResponse({ items: [TOKEN_LIMIT, COST_LIMIT] }));
        }
        if (path.endsWith('/api/v1/admin/usage')) {
          return Promise.resolve(jsonResponse({ items: [] }));
        }
        return Promise.resolve(jsonResponse({}, 404));
      })
    );

    element = document.createElement('scion-page-admin-quotas') as HTMLElement & {
      updateComplete: Promise<boolean>;
    };
    document.body.appendChild(element);

    await vi.waitFor(() => {
      expect(element?.shadowRoot?.textContent).toContain('llm_tokens_per_project_day');
    });
    expect(element.shadowRoot?.textContent).not.toContain('llm_cost_usd_per_project_day');

    // Enable pricing flag -> llm_cost row appears formatted in USD (Est.)
    setFeatureFlag(TOKENOMICS_PRICING_FLAG, true);
    await element.updateComplete;
    expect(element.shadowRoot?.textContent).toContain('llm_cost_usd_per_project_day');
    expect(element.shadowRoot?.textContent).toContain('$50.00 (Est.)');
  });

  it('locks unit to usd_micros for llm_cost, rejects >6 decimals, and submits exact integer micros', async () => {
    setFeatureFlag(TOKENOMICS_USAGE_LEDGER_FLAG, true);
    setFeatureFlag(TOKENOMICS_TOKEN_BUDGETS_FLAG, true);
    setFeatureFlag(TOKENOMICS_PRICING_FLAG, true);

    const putBodies: Array<Record<string, unknown>> = [];
    vi.stubGlobal(
      'fetch',
      vi.fn((url: string | URL | Request, init?: RequestInit): Promise<Response> => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.href : url.url;
        const method = (init?.method || 'GET').toUpperCase();
        if (path.endsWith('/api/v1/admin/limits') && method === 'GET') {
          return Promise.resolve(jsonResponse({ items: [COST_LIMIT] }));
        }
        if (path.endsWith(`/api/v1/admin/limits/${COST_LIMIT.id}`) && method === 'PUT') {
          putBodies.push(JSON.parse(typeof init?.body === 'string' ? init.body : '{}'));
          return Promise.resolve(jsonResponse(COST_LIMIT, 200));
        }
        if (path.endsWith('/api/v1/admin/usage')) {
          return Promise.resolve(jsonResponse({ items: [] }));
        }
        return Promise.resolve(jsonResponse({}, 404));
      })
    );

    element = document.createElement('scion-page-admin-quotas') as HTMLElement & {
      updateComplete: Promise<boolean>;
    };
    document.body.appendChild(element);

    await vi.waitFor(() => {
      expect(element?.shadowRoot?.textContent).toContain('llm_cost_usd_per_project_day');
    });

    // Open Edit Limit dialog on the seeded llm_cost limit
    const editBtn = element.shadowRoot?.querySelector(
      'sl-icon-button[name="pencil"]'
    ) as HTMLElement;
    editBtn.click();
    await element.updateComplete;

    // Unit input must be fixed to usd_micros, readonly, disabled, and ignore edits
    const unitInput = element.shadowRoot?.querySelector(
      '[data-testid="limit-unit-input"]'
    ) as HTMLInputElement;
    expect(unitInput.getAttribute('value')).toBe('usd_micros');
    expect(unitInput.hasAttribute('readonly')).toBe(true);
    expect(unitInput.hasAttribute('disabled')).toBe(true);
    unitInput.value = 'tokens';
    unitInput.dispatchEvent(new CustomEvent('sl-input', { bubbles: true }));
    await element.updateComplete;
    expect(unitInput.getAttribute('value')).toBe('usd_micros');

    // Enter >6 decimals -> rejected, no PUT sent
    const usdInput = element.shadowRoot?.querySelector(
      '[data-testid="limit-default-value-usd-input"]'
    ) as HTMLInputElement;
    usdInput.value = '25.1234567';
    usdInput.dispatchEvent(new CustomEvent('sl-input', { bubbles: true }));
    await element.updateComplete;

    const submitBtn = element.shadowRoot?.querySelector(
      '[data-testid="limit-submit-btn"]'
    ) as HTMLElement;
    submitBtn.click();
    await element.updateComplete;

    expect(putBodies.length).toBe(0);
    expect(
      element.shadowRoot?.querySelector('[data-testid="limit-dialog-error"]')?.textContent
    ).toMatch(/6 decimal/i);

    // Enter valid 6-decimal USD string -> exact integer micros PUT with unit = usd_micros
    usdInput.value = '25.123456';
    usdInput.dispatchEvent(new CustomEvent('sl-input', { bubbles: true }));
    await element.updateComplete;
    submitBtn.click();

    await vi.waitFor(() => {
      expect(putBodies.length).toBe(1);
    });
    expect(putBodies[0]).toEqual({
      name: COST_LIMIT.name,
      resourceType: 'llm_cost',
      unit: 'usd_micros',
      description: COST_LIMIT.description,
      defaultValue: 25_123_456,
    });
  });

  it('creates and edits llm_cost entitlement bindings in USD with tokenAction and If-Match CAS', async () => {
    setFeatureFlag(TOKENOMICS_USAGE_LEDGER_FLAG, true);
    setFeatureFlag(TOKENOMICS_TOKEN_BUDGETS_FLAG, true);
    setFeatureFlag(TOKENOMICS_PRICING_FLAG, true);

    const COST_BINDING = {
      id: 'bind-cost-1',
      limitDefinitionId: COST_LIMIT.id,
      subjectType: 'system_default',
      subjectId: '',
      scopeType: 'project',
      scopeId: 'proj-alpha',
      value: 75_500_000,
      tokenAction: 'pause_new',
      createdBy: 'admin@example.test',
      createdAt: '2026-12-02T09:00:00Z',
      updatedAt: '2026-12-02T09:00:00.123456Z',
    };

    const putCalls: Array<{ headers: Record<string, string>; body: Record<string, unknown> }> = [];
    vi.stubGlobal(
      'fetch',
      vi.fn((url: string | URL | Request, init?: RequestInit): Promise<Response> => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.href : url.url;
        const method = (init?.method || 'GET').toUpperCase();
        if (path.endsWith('/api/v1/admin/limits')) {
          return Promise.resolve(jsonResponse({ items: [COST_LIMIT] }));
        }
        if (path.endsWith('/api/v1/admin/usage')) {
          return Promise.resolve(jsonResponse({ items: [] }));
        }
        if (path.endsWith(`/api/v1/admin/limits/${COST_LIMIT.id}/entitlements`)) {
          return Promise.resolve(jsonResponse({ items: [COST_BINDING] }));
        }
        if (path.endsWith(`/api/v1/admin/usage/${COST_LIMIT.id}`)) {
          return Promise.resolve(
            jsonResponse({ limitDefinition: COST_LIMIT, reservations: [], totalActive: 0 })
          );
        }
        if (path.endsWith(`/api/v1/admin/entitlements/${COST_BINDING.id}`) && method === 'PUT') {
          putCalls.push({
            headers: (init?.headers as Record<string, string>) || {},
            body: JSON.parse(typeof init?.body === 'string' ? init.body : '{}'),
          });
          return Promise.resolve(jsonResponse(COST_BINDING));
        }
        return Promise.resolve(jsonResponse({}, 404));
      })
    );

    element = document.createElement('scion-page-admin-quotas') as HTMLElement & {
      updateComplete: Promise<boolean>;
    };
    document.body.appendChild(element);

    await vi.waitFor(() => {
      expect(element?.shadowRoot?.querySelector('tr.clickable')).not.toBeNull();
    });
    (element.shadowRoot?.querySelector('tr.clickable') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(element?.shadowRoot?.querySelector('[data-testid="entitlement-row"]')).not.toBeNull();
    });
    expect(
      element.shadowRoot?.querySelector('[data-testid="entitlement-row"]')?.textContent
    ).toContain('$75.50 (Est.)');

    // Open Edit dialog -> USD input populated with "75.5"
    (
      element.shadowRoot?.querySelector('[data-testid="edit-entitlement-btn"]') as HTMLElement
    ).click();
    await element.updateComplete;

    const usdInput = element.shadowRoot?.querySelector(
      '[data-testid="entitlement-value-usd"]'
    ) as HTMLInputElement;
    expect(usdInput.getAttribute('value')).toBe('75.5');

    usdInput.value = '100.25';
    usdInput.dispatchEvent(new CustomEvent('sl-input', { bubbles: true }));
    await element.updateComplete;

    (
      element.shadowRoot?.querySelector('[data-testid="entitlement-submit-btn"]') as HTMLElement
    ).click();
    await vi.waitFor(() => {
      expect(putCalls.length).toBe(1);
    });
    expect(putCalls[0].headers['If-Match']).toBe('"2026-12-02T09:00:00.123456Z"');
    expect(putCalls[0].body.value).toBe(100_250_000);
    expect(putCalls[0].body.tokenAction).toBe('pause_new');
  });

  it('preserves existing defaultValue on Edit of an llm_cost limit (USD round trip)', async () => {
    setFeatureFlag(TOKENOMICS_USAGE_LEDGER_FLAG, true);
    setFeatureFlag(TOKENOMICS_TOKEN_BUDGETS_FLAG, true);
    setFeatureFlag(TOKENOMICS_PRICING_FLAG, true);

    const putBodies: Array<Record<string, unknown>> = [];
    vi.stubGlobal(
      'fetch',
      vi.fn((url: string | URL | Request, init?: RequestInit): Promise<Response> => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.href : url.url;
        const method = (init?.method || 'GET').toUpperCase();
        if (path.endsWith('/api/v1/admin/limits') && method === 'GET') {
          return Promise.resolve(jsonResponse({ items: [COST_LIMIT] }));
        }
        if (path.endsWith(`/api/v1/admin/limits/${COST_LIMIT.id}`) && method === 'PUT') {
          putBodies.push(JSON.parse(typeof init?.body === 'string' ? init.body : '{}'));
          return Promise.resolve(jsonResponse(COST_LIMIT));
        }
        if (path.endsWith('/api/v1/admin/usage')) {
          return Promise.resolve(jsonResponse({ items: [] }));
        }
        return Promise.resolve(jsonResponse({}, 404));
      })
    );

    element = document.createElement('scion-page-admin-quotas') as HTMLElement & {
      updateComplete: Promise<boolean>;
    };
    document.body.appendChild(element);

    await vi.waitFor(() => {
      expect(element?.shadowRoot?.textContent).toContain('llm_cost_usd_per_project_day');
    });

    // Click Edit on the llm_cost limit row
    const editBtn = element.shadowRoot?.querySelector(
      'sl-icon-button[name="pencil"]'
    ) as HTMLElement;
    expect(editBtn).not.toBeNull();
    editBtn.click();
    await element.updateComplete;

    // Input must show "50" (from defaultValue: 50_000_000), not "0"
    const usdInput = element.shadowRoot?.querySelector(
      '[data-testid="limit-default-value-usd-input"]'
    ) as HTMLInputElement;
    expect(usdInput).not.toBeNull();
    expect(usdInput.getAttribute('value')).toBe('50');

    // Submit without changing the USD amount -> PUT must preserve 50_000_000 and unit usd_micros
    (element.shadowRoot?.querySelector('[data-testid="limit-submit-btn"]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(putBodies.length).toBe(1);
    });
    expect(putBodies[0]).toMatchObject({
      name: 'llm_cost_usd_per_project_day',
      resourceType: 'llm_cost',
      unit: 'usd_micros',
      defaultValue: 50_000_000,
    });
  });

  it('serializes max int64 USD micros (> 2^53) as exact JSON integer literal without colliding with description text', async () => {
    setFeatureFlag(TOKENOMICS_USAGE_LEDGER_FLAG, true);
    setFeatureFlag(TOKENOMICS_TOKEN_BUDGETS_FLAG, true);
    setFeatureFlag(TOKENOMICS_PRICING_FLAG, true);

    const rawBodies: string[] = [];
    vi.stubGlobal(
      'fetch',
      vi.fn((url: string | URL | Request, init?: RequestInit): Promise<Response> => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.href : url.url;
        const method = (init?.method || 'GET').toUpperCase();
        if (path.endsWith('/api/v1/admin/limits') && method === 'GET') {
          return Promise.resolve(jsonResponse({ items: [COST_LIMIT] }));
        }
        if (path.endsWith(`/api/v1/admin/limits/${COST_LIMIT.id}`) && method === 'PUT') {
          rawBodies.push(typeof init?.body === 'string' ? init.body : '');
          return Promise.resolve(jsonResponse(COST_LIMIT, 200));
        }
        if (path.endsWith('/api/v1/admin/usage')) {
          return Promise.resolve(jsonResponse({ items: [] }));
        }
        return Promise.resolve(jsonResponse({}, 404));
      })
    );

    element = document.createElement('scion-page-admin-quotas') as HTMLElement & {
      updateComplete: Promise<boolean>;
    };
    document.body.appendChild(element);

    await vi.waitFor(() => {
      expect(element?.shadowRoot?.textContent).toContain('llm_cost_usd_per_project_day');
    });

    const editBtn = element.shadowRoot?.querySelector(
      'sl-icon-button[name="pencil"]'
    ) as HTMLElement;
    editBtn.click();
    await element.updateComplete;

    const usdInput = element.shadowRoot?.querySelector(
      '[data-testid="limit-default-value-usd-input"]'
    ) as HTMLInputElement;
    usdInput.value = '9223372036854.775807';
    usdInput.dispatchEvent(new CustomEvent('sl-input', { bubbles: true }));

    const descInput = Array.from(element.shadowRoot?.querySelectorAll('sl-input') ?? []).find(
      (i) => i.getAttribute('label') === 'Description'
    ) as HTMLInputElement;
    descInput.value = '__BIGINT_0__ literal description';
    descInput.dispatchEvent(new CustomEvent('sl-input', { bubbles: true }));
    await element.updateComplete;

    (element.shadowRoot?.querySelector('[data-testid="limit-submit-btn"]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(rawBodies.length).toBe(1);
    });

    expect(rawBodies[0]).toContain('"defaultValue":9223372036854775807');
    expect(rawBodies[0]).toContain('"description":"__BIGINT_0__ literal description"');
  });

  it('gates llm_units visibility behind operational_quotas and formats/validates quota units', async () => {
    const QUOTA_LIMIT = {
      id: 'limit-llm-units-user-week',
      name: 'llm_units_per_user_week',
      resourceType: 'llm_units',
      unit: 'quota_millis',
      description: 'Weekly weighted quota per user',
      defaultValue: 340_000,
      system: true,
      createdAt: '2026-12-28T00:00:00Z',
      updatedAt: '2026-12-28T00:00:00Z',
    };

    const postBodies: Array<Record<string, unknown>> = [];
    vi.stubGlobal(
      'fetch',
      vi.fn((url: string | URL | Request, init?: RequestInit): Promise<Response> => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.href : url.url;
        const method = (init?.method || 'GET').toUpperCase();
        if (path.endsWith('/api/v1/admin/limits') && method === 'GET') {
          return Promise.resolve(jsonResponse({ items: [QUOTA_LIMIT] }));
        }
        if (path.endsWith('/api/v1/admin/usage')) {
          return Promise.resolve(jsonResponse({ items: [] }));
        }
        if (
          path.endsWith(`/api/v1/admin/limits/${QUOTA_LIMIT.id}/entitlements`) &&
          method === 'GET'
        ) {
          return Promise.resolve(jsonResponse({ items: [] }));
        }
        if (
          path.endsWith(`/api/v1/admin/limits/${QUOTA_LIMIT.id}/entitlements`) &&
          method === 'POST'
        ) {
          postBodies.push(JSON.parse(typeof init?.body === 'string' ? init.body : '{}'));
          return Promise.resolve(jsonResponse({}, 201));
        }
        if (path.endsWith(`/api/v1/admin/usage/${QUOTA_LIMIT.id}`)) {
          return Promise.resolve(
            jsonResponse({ limitDefinition: QUOTA_LIMIT, reservations: [], totalActive: 0 })
          );
        }
        return Promise.resolve(jsonResponse({}, 404));
      })
    );

    // Hidden when operational_quotas is off
    setFeatureFlag(TOKENOMICS_USAGE_LEDGER_FLAG, true);
    setFeatureFlag(TOKENOMICS_TOKEN_BUDGETS_FLAG, true);
    setFeatureFlag(TOKENOMICS_OPERATIONAL_QUOTAS_FLAG, false);

    element = document.createElement('scion-page-admin-quotas') as HTMLElement & {
      updateComplete: Promise<boolean>;
    };
    document.body.appendChild(element);

    await vi.waitFor(() => {
      expect(element?.shadowRoot?.querySelector('.empty-state')).not.toBeNull();
    });
    expect(element.shadowRoot?.textContent).not.toContain('llm_units_per_user_week');

    // Visible and formatted as quota units when operational_quotas is on
    setFeatureFlag(TOKENOMICS_OPERATIONAL_QUOTAS_FLAG, true);
    await vi.waitFor(() => {
      expect(element?.shadowRoot?.textContent).toContain('llm_units_per_user_week');
      expect(element?.shadowRoot?.textContent).toContain('340 units');
    });

    (element.shadowRoot?.querySelector('tr.clickable') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(
        element?.shadowRoot?.querySelector('[data-testid="add-entitlement-btn"]')
      ).not.toBeNull();
    });
    (
      element.shadowRoot?.querySelector('[data-testid="add-entitlement-btn"]') as HTMLElement
    ).click();
    await element.updateComplete;

    const subjInput = element.shadowRoot?.querySelector(
      '[data-testid="entitlement-subject-id"]'
    ) as HTMLInputElement;
    subjInput.value = 'user-1';
    subjInput.dispatchEvent(new CustomEvent('sl-input', { bubbles: true }));

    // Rejects unsafe integer (> MAX_SAFE_INTEGER millis)
    const quotaInput = element.shadowRoot?.querySelector(
      '[data-testid="entitlement-value-quota"]'
    ) as HTMLInputElement;
    quotaInput.value = '9007199254740.992';
    quotaInput.dispatchEvent(new CustomEvent('sl-input', { bubbles: true }));
    await element.updateComplete;

    (
      element.shadowRoot?.querySelector('[data-testid="entitlement-submit-btn"]') as HTMLElement
    ).click();
    await element.updateComplete;
    expect(
      element.shadowRoot?.querySelector('[data-testid="entitlement-dialog-error"]')?.textContent
    ).toContain('maximum safe integer');
    expect(postBodies.length).toBe(0);

    // Accepts valid quota units and posts quota_millis
    quotaInput.value = '500.5';
    quotaInput.dispatchEvent(new CustomEvent('sl-input', { bubbles: true }));
    await element.updateComplete;
    (
      element.shadowRoot?.querySelector('[data-testid="entitlement-submit-btn"]') as HTMLElement
    ).click();
    await vi.waitFor(() => {
      expect(postBodies.length).toBe(1);
    });
    expect(postBodies[0].value).toBe(500_500);
    expect(postBodies[0].tokenAction).toBe('pause_new');
  });

  it('does not expose custom metered resource types in Create Limit dialog', async () => {
    setFeatureFlag(TOKENOMICS_USAGE_LEDGER_FLAG, true);
    setFeatureFlag(TOKENOMICS_TOKEN_BUDGETS_FLAG, true);
    setFeatureFlag(TOKENOMICS_PRICING_FLAG, true);
    setFeatureFlag(TOKENOMICS_OPERATIONAL_QUOTAS_FLAG, true);

    vi.stubGlobal(
      'fetch',
      vi.fn((url: string | URL | Request): Promise<Response> => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.href : url.url;
        if (path.endsWith('/api/v1/admin/limits')) {
          return Promise.resolve(jsonResponse({ items: [LIMIT_DEFINITION] }));
        }
        if (path.endsWith('/api/v1/admin/usage')) {
          return Promise.resolve(jsonResponse({ items: [] }));
        }
        if (path.endsWith('/api/v1/admin/quota-weights')) {
          return Promise.resolve(
            new Response(
              JSON.stringify({
                revision: 1,
                effective_from: '2026-12-28T00:00:00Z',
                input: '1.000',
                output: '5.000',
                cache_read: '0.050',
                cache_write: '1.250',
              }),
              { status: 200, headers: { 'Content-Type': 'application/json', ETag: '"1"' } }
            )
          );
        }
        return Promise.resolve(jsonResponse({}, 404));
      })
    );

    element = document.createElement('scion-page-admin-quotas') as HTMLElement & {
      updateComplete: Promise<boolean>;
    };
    document.body.appendChild(element);
    await vi.waitFor(() => {
      expect(element?.shadowRoot?.textContent).toContain('max_agents_per_broker');
    });

    const createBtn = Array.from(element.shadowRoot?.querySelectorAll('sl-button') ?? []).find(
      (b) => b.textContent?.includes('Create Limit')
    ) as HTMLElement;
    createBtn.click();
    await element.updateComplete;

    const rtSelect = element.shadowRoot?.querySelector(
      '[data-testid="limit-resource-type-select"]'
    );
    const optionValues = Array.from(rtSelect?.querySelectorAll('sl-option') ?? []).map((o) =>
      o.getAttribute('value')
    );
    expect(optionValues).not.toContain('llm_tokens');
    expect(optionValues).not.toContain('llm_cost');
    expect(optionValues).not.toContain('llm_units');
  });

  it('renders Hub Quota Weights Editor with live 340-unit worked example, If-Match PUT, and 412 conflict reload', async () => {
    setFeatureFlag(TOKENOMICS_USAGE_LEDGER_FLAG, true);
    setFeatureFlag(TOKENOMICS_TOKEN_BUDGETS_FLAG, true);
    setFeatureFlag(TOKENOMICS_OPERATIONAL_QUOTAS_FLAG, true);

    const putRequests: Array<{ ifMatch: string | null; body: Record<string, unknown> }> = [];
    let currentRev = 1;
    let failNextWith412 = false;

    vi.stubGlobal(
      'fetch',
      vi.fn((url: string | URL | Request, init?: RequestInit): Promise<Response> => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.href : url.url;
        const method = (init?.method || 'GET').toUpperCase();
        if (path.endsWith('/api/v1/admin/limits')) {
          return Promise.resolve(jsonResponse({ items: [LIMIT_DEFINITION] }));
        }
        if (path.endsWith('/api/v1/admin/usage')) {
          return Promise.resolve(jsonResponse({ items: [] }));
        }
        if (path.endsWith('/api/v1/admin/quota-weights') && method === 'GET') {
          return Promise.resolve(
            new Response(
              JSON.stringify({
                revision: currentRev,
                effective_from: '2026-12-28T00:00:00Z',
                input: '1.000',
                output: '5.000',
                cache_read: '0.050',
                cache_write: '1.250',
              }),
              {
                status: 200,
                headers: { 'Content-Type': 'application/json', ETag: `"${currentRev}"` },
              }
            )
          );
        }
        if (path.endsWith('/api/v1/admin/quota-weights') && method === 'PUT') {
          const headers = new Headers(init?.headers);
          putRequests.push({
            ifMatch: headers.get('If-Match'),
            body: JSON.parse(typeof init?.body === 'string' ? init.body : '{}'),
          });
          if (failNextWith412) {
            failNextWith412 = false;
            currentRev = 3;
            return Promise.resolve(jsonResponse({ error: { message: 'stale' } }, 412));
          }
          currentRev = 2;
          return Promise.resolve(
            new Response(
              JSON.stringify({
                revision: currentRev,
                effective_from: '2026-12-29T00:00:00Z',
                ...putRequests[putRequests.length - 1].body,
              }),
              {
                status: 200,
                headers: { 'Content-Type': 'application/json', ETag: `"${currentRev}"` },
              }
            )
          );
        }
        return Promise.resolve(jsonResponse({}, 404));
      })
    );

    element = document.createElement('scion-page-admin-quotas') as HTMLElement & {
      updateComplete: Promise<boolean>;
    };
    document.body.appendChild(element);

    await vi.waitFor(() => {
      expect(
        element?.shadowRoot?.querySelector('[data-testid="quota-weights-example-total"]')
          ?.textContent
      ).toContain('340 units');
    });

    // Live-updates worked example when editing output weight (5 -> 10 => +100 units => 440 units)
    const outInput = element.shadowRoot?.querySelector(
      '[data-testid="quota-weight-output"]'
    ) as HTMLInputElement;
    outInput.value = '10';
    outInput.dispatchEvent(new CustomEvent('sl-input', { bubbles: true }));
    await element.updateComplete;

    expect(
      element.shadowRoot?.querySelector('[data-testid="quota-weights-example-total"]')?.textContent
    ).toContain('440 units');

    // Save sends PUT with If-Match: "1"
    (
      element.shadowRoot?.querySelector('[data-testid="quota-weights-save-btn"]') as HTMLElement
    ).click();
    await vi.waitFor(() => {
      expect(putRequests.length).toBe(1);
    });
    expect(putRequests[0].ifMatch).toBe('"1"');
    expect(putRequests[0].body).toEqual({
      input: '1.000',
      output: '10.000',
      cache_read: '0.050',
      cache_write: '1.250',
    });

    // Trigger 412 conflict -> shows conflict alert and reloads rev 3
    failNextWith412 = true;
    (
      element.shadowRoot?.querySelector('[data-testid="quota-weights-save-btn"]') as HTMLElement
    ).click();
    await vi.waitFor(() => {
      expect(
        element?.shadowRoot?.querySelector('[data-testid="quota-weights-meta"]')?.textContent
      ).toContain('rev 3');
    });
  });

  it('guides entitlement authoring: Each direct member vs Shared by effective members, explicit project choice, and plain-language preview', async () => {
    setFeatureFlag(TOKENOMICS_USAGE_LEDGER_FLAG, true);
    setFeatureFlag(TOKENOMICS_TOKEN_BUDGETS_FLAG, true);
    setFeatureFlag(TOKENOMICS_OPERATIONAL_QUOTAS_FLAG, true);

    const USER_PROJ_QUOTA = {
      id: 'limit-user-proj-week',
      name: 'llm_units_per_user_project_week',
      resourceType: 'llm_units',
      unit: 'quota_millis',
      description: 'Weekly per-project individual quota',
      defaultValue: 0,
      system: true,
      createdAt: new Date().toISOString(),
      updatedAt: new Date().toISOString(),
    };
    const GROUP_POOL_QUOTA = {
      id: 'limit-group-pool-week',
      name: 'llm_units_per_group_week',
      resourceType: 'llm_units',
      unit: 'quota_millis',
      description: 'Weekly shared team pool quota',
      defaultValue: 0,
      system: true,
      createdAt: new Date().toISOString(),
      updatedAt: new Date().toISOString(),
    };

    vi.stubGlobal(
      'fetch',
      vi.fn((url: string | URL | Request): Promise<Response> => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.href : url.url;
        if (path.endsWith('/api/v1/admin/limits')) {
          return Promise.resolve(jsonResponse({ items: [USER_PROJ_QUOTA, GROUP_POOL_QUOTA] }));
        }
        if (path.endsWith('/api/v1/admin/usage')) {
          return Promise.resolve(jsonResponse({ items: [] }));
        }
        if (path.endsWith('/api/v1/admin/quota-weights')) {
          return Promise.resolve(jsonResponse({}, 404));
        }
        if (path.includes('/entitlements')) {
          return Promise.resolve(jsonResponse({ items: [] }));
        }
        if (path.includes('/api/v1/admin/usage/')) {
          return Promise.resolve(jsonResponse({ reservations: [], totalActive: 0 }));
        }
        return Promise.resolve(jsonResponse({}, 404));
      })
    );

    element = document.createElement('scion-page-admin-quotas') as HTMLElement & {
      updateComplete: Promise<boolean>;
    };
    document.body.appendChild(element);
    await vi.waitFor(() => {
      expect(element?.shadowRoot?.textContent).toContain('llm_units_per_user_project_week');
    });

    // Expand individual user_project rule -> defaults to project scope (not silent system), group option labeled "Each direct member"
    const rows = element.shadowRoot?.querySelectorAll('tr.clickable') ?? [];
    (rows[0] as HTMLElement).click();
    await vi.waitFor(() => {
      expect(
        element?.shadowRoot?.querySelector('[data-testid="add-entitlement-btn"]')
      ).not.toBeNull();
    });
    (
      element.shadowRoot?.querySelector('[data-testid="add-entitlement-btn"]') as HTMLElement
    ).click();
    await element.updateComplete;

    const scopeSelect = element.shadowRoot?.querySelector(
      '[data-testid="entitlement-scope-type"]'
    ) as HTMLElement;
    expect(scopeSelect.getAttribute('value')).toBe('project');
    expect(scopeSelect.textContent).toContain('All projects (every project)');

    const subjSelect = element.shadowRoot?.querySelector(
      '[data-testid="entitlement-subject-type"]'
    ) as HTMLElement;
    expect(subjSelect.textContent).toContain('Each direct member');
    expect(
      element.shadowRoot?.querySelector('[data-testid="entitlement-preview"]')?.textContent
    ).toContain('in project');

    // Close dialog & expand shared team pool -> locked to group ("Shared by effective members")
    (rows[1] as HTMLElement).click();
    await vi.waitFor(() => {
      expect(
        element?.shadowRoot?.querySelector('[data-testid="add-entitlement-btn"]')
      ).not.toBeNull();
    });
    (
      element.shadowRoot?.querySelector('[data-testid="add-entitlement-btn"]') as HTMLElement
    ).click();
    await element.updateComplete;

    const poolNotice = element.shadowRoot?.querySelector(
      '[data-testid="pooled-group-binding-notice"]'
    );
    expect(poolNotice?.textContent).toContain('Shared by effective members');
    expect(
      element.shadowRoot?.querySelector('[data-testid="entitlement-preview"]')?.textContent
    ).toContain('Shared by effective members');
  });

  it('hides stop_and_pause when operational_quotas is off and exposes it with explicit state-loss warning when on', async () => {
    setFeatureFlag(TOKENOMICS_USAGE_LEDGER_FLAG, true);
    setFeatureFlag(TOKENOMICS_TOKEN_BUDGETS_FLAG, true);
    setFeatureFlag(TOKENOMICS_PRICING_FLAG, true);

    const quotaLimit = {
      id: 'limit-proj-week',
      name: 'llm_units_per_project_week',
      resourceType: 'llm_units',
      unit: 'quota_millis',
      description: 'Weekly shared project quota',
      defaultValue: 0,
      system: true,
      createdAt: '2026-12-28T00:00:00Z',
      updatedAt: '2026-12-28T00:00:00Z',
    };
    const tokenLimit = {
      id: 'limit-tok-day',
      name: 'llm_tokens_per_project_day',
      resourceType: 'llm_tokens',
      unit: 'tokens',
      description: 'Daily project token budget',
      defaultValue: 0,
      system: true,
      createdAt: '2026-12-28T00:00:00Z',
      updatedAt: '2026-12-28T00:00:00Z',
    };
    const postBodies: Array<Record<string, unknown>> = [];

    const stubFetch = () =>
      vi.stubGlobal(
        'fetch',
        vi.fn((url: string | URL | Request, init?: RequestInit): Promise<Response> => {
          const path = typeof url === 'string' ? url : url instanceof URL ? url.href : url.url;
          if (path.endsWith('/api/v1/admin/limits')) {
            return Promise.resolve(jsonResponse({ items: [tokenLimit, quotaLimit] }));
          }
          if (path.endsWith('/api/v1/admin/usage')) {
            return Promise.resolve(jsonResponse({ items: [] }));
          }
          if (path.endsWith('/api/v1/admin/quota-weights')) {
            return Promise.resolve(
              new Response(
                JSON.stringify({
                  revision: 1,
                  effective_from: '2026-12-28T00:00:00Z',
                  input: '1.000',
                  output: '5.000',
                  cache_read: '0.050',
                  cache_write: '1.250',
                }),
                { status: 200, headers: { 'Content-Type': 'application/json', ETag: '"1"' } }
              )
            );
          }
          if (path.includes('/entitlements')) {
            if (init?.method === 'POST') {
              postBodies.push(
                JSON.parse(typeof init.body === 'string' ? init.body : '{}') as Record<
                  string,
                  unknown
                >
              );
              return Promise.resolve(jsonResponse({ id: 'bind-stop-1' }, 201));
            }
            return Promise.resolve(jsonResponse({ items: [] }));
          }
          return Promise.resolve(jsonResponse({}, 404));
        })
      );

    // 1. operational_quotas OFF -> stop_and_pause option must not be exposed
    setFeatureFlag(TOKENOMICS_OPERATIONAL_QUOTAS_FLAG, false);
    stubFetch();
    element = document.createElement('scion-page-admin-quotas') as HTMLElement & {
      updateComplete: Promise<boolean>;
    };
    document.body.appendChild(element);
    await vi.waitFor(() => {
      expect(element?.shadowRoot?.textContent).toContain('llm_tokens_per_project_day');
    });

    (element.shadowRoot?.querySelector('tr.clickable') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(
        element?.shadowRoot?.querySelector('[data-testid="add-entitlement-btn"]')
      ).not.toBeNull();
    });
    (
      element.shadowRoot?.querySelector('[data-testid="add-entitlement-btn"]') as HTMLElement
    ).click();
    await element.updateComplete;

    const actionSelectOff = element.shadowRoot?.querySelector(
      '[data-testid="entitlement-token-action-select"]'
    );
    const optionsOff = Array.from(actionSelectOff?.querySelectorAll('sl-option') ?? []).map((o) =>
      o.getAttribute('value')
    );
    expect(optionsOff).toContain('pause_new');
    expect(optionsOff).toContain('suspend_and_pause');
    expect(optionsOff).toContain('notify_only');
    expect(optionsOff).not.toContain('stop_and_pause');

    element.remove();

    // 2. operational_quotas ON -> stop_and_pause exposed with warning & preview
    setFeatureFlag(TOKENOMICS_OPERATIONAL_QUOTAS_FLAG, true);
    stubFetch();
    element = document.createElement('scion-page-admin-quotas') as HTMLElement & {
      updateComplete: Promise<boolean>;
    };
    document.body.appendChild(element);
    await vi.waitFor(() => {
      expect(element?.shadowRoot?.textContent).toContain('llm_units_per_project_week');
    });

    const rows = Array.from(element.shadowRoot?.querySelectorAll('tr.clickable') ?? []);
    const quotaRow = rows.find((r) => r.textContent?.includes('llm_units_per_project_week'));
    (quotaRow as HTMLElement).click();
    await vi.waitFor(() => {
      expect(
        element?.shadowRoot?.querySelector('[data-testid="add-entitlement-btn"]')
      ).not.toBeNull();
    });
    (
      element.shadowRoot?.querySelector('[data-testid="add-entitlement-btn"]') as HTMLElement
    ).click();
    await element.updateComplete;

    const actionSelectOn = element.shadowRoot?.querySelector(
      '[data-testid="entitlement-token-action-select"]'
    ) as HTMLSelectElement;
    const optionsOn = Array.from(actionSelectOn.querySelectorAll('sl-option')).map((o) =>
      o.getAttribute('value')
    );
    expect(optionsOn).toContain('stop_and_pause');

    // Select suspend_and_pause -> resumable suspension warning
    actionSelectOn.value = 'suspend_and_pause';
    actionSelectOn.dispatchEvent(new CustomEvent('sl-change', { bubbles: true }));
    await element.updateComplete;

    const suspendWarning = element.shadowRoot?.querySelector(
      '[data-testid="entitlement-action-warning"]'
    );
    expect(suspendWarning?.getAttribute('data-action')).toBe('suspend_and_pause');
    expect(suspendWarning?.textContent).toContain('Resumable suspension');

    // Select stop_and_pause -> explicit loss-of-in-memory-state warning + preview
    actionSelectOn.value = 'stop_and_pause';
    actionSelectOn.dispatchEvent(new CustomEvent('sl-change', { bubbles: true }));
    await element.updateComplete;

    const stopWarning = element.shadowRoot?.querySelector(
      '[data-testid="entitlement-action-warning"]'
    );
    expect(stopWarning?.getAttribute('data-action')).toBe('stop_and_pause');
    expect(stopWarning?.textContent).toContain('loses in-memory state');
    expect(stopWarning?.textContent).toContain('~30s grace period');

    const preview = element.shadowRoot?.querySelector('[data-testid="entitlement-preview"]');
    expect(preview?.textContent).toContain('Stop & pause');
    expect(preview?.textContent).toContain('loses in-memory state');

    // Fill project ID & quota value and submit -> posts stop_and_pause
    const scopeIdInput = element.shadowRoot?.querySelector(
      '[data-testid="entitlement-scope-id"]'
    ) as HTMLInputElement;
    scopeIdInput.value = 'proj-atlas';
    scopeIdInput.dispatchEvent(new CustomEvent('sl-input', { bubbles: true }));

    const quotaInput = element.shadowRoot?.querySelector(
      '[data-testid="entitlement-value-quota"]'
    ) as HTMLInputElement;
    quotaInput.value = '40';
    quotaInput.dispatchEvent(new CustomEvent('sl-input', { bubbles: true }));
    await element.updateComplete;

    (
      element.shadowRoot?.querySelector('[data-testid="entitlement-submit-btn"]') as HTMLElement
    ).click();
    await vi.waitFor(() => {
      expect(postBodies.length).toBe(1);
    });
    expect(postBodies[0].tokenAction).toBe('stop_and_pause');
    expect(postBodies[0].value).toBe(40_000);
  });
});
