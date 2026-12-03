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
 * ptone/scion#6582: mapping-status badges and service-account detail links next
 * to profile and flat Runtime Broker effective-identity rows in Project Settings.
 */

import { describe, it, expect, vi, beforeAll, afterEach } from 'vitest';
import { requestUrl } from '../../client/__fixtures__/request-url.js';
import { FLAT_BROKERS_FLAG, setFeatureFlag } from '../../utils/feature-flags.js';
import type { ScionPageProjectSettings } from './project-settings.js';

const PROFILE_F = 'defaultGCPIdentityServiceAccountIDByProfile';
const BROKER_F = 'defaultGCPIdentityServiceAccountIDByBroker';

const PROJECT_RESPONSE = {
  id: 'proj-1',
  name: 'Test Project',
  slug: 'test-project',
  _capabilities: { actions: ['update', 'manage'] },
};

function account(id: string, scope: 'project' | 'hub' = 'project'): Record<string, unknown> {
  return {
    id,
    scope,
    scopeId: scope === 'project' ? 'proj-1' : '',
    email: `${id}@example.com`,
    projectId: 'gcp-proj',
    displayName: '',
    defaultScopes: [],
    verified: true,
    verifiedAt: '2026-01-01T00:00:00Z',
    createdBy: 'user-1',
    createdAt: '2026-01-01T00:00:00Z',
  };
}

const DEFAULT_BROKERS = [
  {
    id: 'broker-1',
    name: 'broker-1',
    slug: 'broker-1',
    status: 'online',
    connectionState: 'connected',
    autoProvide: false,
    profiles: [
      { name: 'k8s-a', type: 'kubernetes', available: true },
      { name: 'k8s-b', type: 'kubernetes', available: true },
    ],
  },
];

const FLAT_BROKERS = [
  {
    id: 'flat-k8s',
    name: 'GKE Agents',
    slug: 'gke-agents',
    status: 'online',
    connectionState: 'connected',
    autoProvide: false,
    runtimeTarget: { kind: 'kubernetes', namespace: 'agents' },
    profiles: [],
  },
  {
    id: 'flat-cr',
    name: 'Cloud Run US',
    slug: 'cloud-run-us',
    status: 'online',
    connectionState: 'connected',
    autoProvide: false,
    runtimeTarget: { kind: 'cloudrun', region: 'us-central1' },
    profiles: [],
  },
];

interface StatusMockResult {
  status?: number;
  body?: unknown;
  reject?: boolean;
  /** Keep the promise pending to test quiet loading state. */
  pending?: boolean;
}

interface FetchOpts {
  settings?: Record<string, unknown>;
  brokers?: unknown[];
  accounts?: Record<string, unknown>[];
  /** Per-SA response for GET /api/v1/projects/{pid}/gcp-service-accounts/{id}/status. */
  statusByAccount?: Record<string, StatusMockResult>;
  /** Custom handler for status requests, taking precedence over statusByAccount. */
  onStatusRequest?: (projectId: string, saId: string) => Promise<Response> | undefined;
  statusRequests?: string[];
  statusRequestPairs?: Array<{ projectId: string; saId: string }>;
}

function stubFetch(opts: FetchOpts = {}): void {
  const json = (body: unknown, status = 200): Promise<Response> =>
    Promise.resolve(
      new Response(JSON.stringify(body), {
        status,
        headers: { 'Content-Type': 'application/json' },
      })
    );

  const accounts = opts.accounts ?? [account('sa-a'), account('sa-b'), account('sa-hub', 'hub')];
  const brokers = opts.brokers ?? DEFAULT_BROKERS;

  vi.stubGlobal(
    'fetch',
    vi.fn((input: RequestInfo | URL) => {
      const url = new URL(requestUrl(input), 'http://hub.example.com');
      const path = url.pathname;

      const statusMatch = path.match(
        /^\/api\/v1\/projects\/([^/]+)\/gcp-service-accounts\/([^/]+)\/status$/
      );
      if (statusMatch) {
        const projectId = decodeURIComponent(statusMatch[1]!);
        const saId = decodeURIComponent(statusMatch[2]!);
        opts.statusRequests?.push(saId);
        opts.statusRequestPairs?.push({ projectId, saId });
        const custom = opts.onStatusRequest?.(projectId, saId);
        if (custom) return custom;
        const cfg = opts.statusByAccount?.[saId];
        if (cfg?.pending) {
          return new Promise<Response>(() => {});
        }
        if (cfg?.reject) {
          return Promise.reject(new Error('network down'));
        }
        if (cfg) {
          return json(cfg.body ?? {}, cfg.status ?? 200);
        }
        return json({ mappings: [] });
      }

      if (path.includes('/runtime-brokers')) return json({ brokers });
      if (path.endsWith('/gcp-service-accounts')) {
        return json({ items: accounts });
      }
      if (/\/api\/v1\/projects\/[^/]+$/.test(path)) {
        return json(PROJECT_RESPONSE);
      }
      if (path.endsWith('/settings/resolved')) {
        return json({ projectId: 'proj-1', project: opts.settings ?? {}, settings: {} });
      }
      if (path.endsWith('/settings')) return json(opts.settings ?? {});
      return json({});
    })
  );
}

function text(node: Element | null | undefined): string {
  return (node?.textContent ?? '').replace(/\s+/g, ' ').trim();
}

async function mount(
  opts: FetchOpts = {},
  tableSelector = '.profile-effective-table tbody tr',
  minRows = 2
): Promise<ScionPageProjectSettings> {
  stubFetch(opts);
  const el = document.createElement('scion-page-project-settings') as ScionPageProjectSettings;
  el.projectId = 'proj-1';
  document.body.appendChild(el);
  await vi.waitFor(
    async () => {
      await el.updateComplete;
      const rows = el.shadowRoot?.querySelectorAll(tableSelector).length ?? 0;
      expect(rows).toBeGreaterThanOrEqual(minRows);
    },
    { timeout: 5000 }
  );
  await el.updateComplete;
  return el;
}

describe('project-settings: GCP identity mapping status indicators (ptone/scion#6582)', () => {
  let element: ScionPageProjectSettings | null = null;

  beforeAll(async () => {
    stubFetch();
    await import('./project-settings.js');
  }, 30_000);

  afterEach(() => {
    element?.remove();
    element = null;
    setFeatureFlag(FLAT_BROKERS_FLAG, false);
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
  });

  it('shows mapped and unmapped badges with service-account detail links on profile rows', async () => {
    const statusRequests: string[] = [];
    element = await mount({
      settings: {
        defaultGCPIdentityMode: 'assign',
        defaultGCPIdentityServiceAccountID: 'sa-hub',
        [PROFILE_F]: { 'k8s-a': 'sa-a' },
      },
      statusRequests,
      statusByAccount: {
        'sa-a': {
          body: {
            account: { id: 'sa-a', scope: 'project', email: 'sa-a@example.com' },
            mappings: [
              { brokerId: 'broker-1', brokerName: 'broker-1', profile: 'k8s-a', state: 'mapped' },
              {
                brokerId: 'broker-1',
                brokerName: 'broker-1',
                profile: 'k8s-b',
                state: 'not_mapped',
              },
            ],
          },
        },
        'sa-hub': {
          body: {
            account: { id: 'sa-hub', scope: 'hub', email: 'sa-hub@example.com' },
            mappings: [
              { brokerId: 'broker-1', brokerName: 'broker-1', profile: 'k8s-a', state: 'mapped' },
              {
                brokerId: 'broker-1',
                brokerName: 'broker-1',
                profile: 'k8s-b',
                state: 'not_mapped',
              },
            ],
          },
        },
      },
    });

    await vi.waitFor(async () => {
      await element!.updateComplete;
      const rowA = element!.shadowRoot!.querySelector(
        '.profile-effective-table tr[data-profile="k8s-a"]'
      )!;
      const rowB = element!.shadowRoot!.querySelector(
        '.profile-effective-table tr[data-profile="k8s-b"]'
      )!;
      const badgeA = rowA.querySelector('.effective-mapping-badge');
      const badgeB = rowB.querySelector('.effective-mapping-badge');
      expect(badgeA).not.toBeNull();
      expect(badgeB).not.toBeNull();
      expect(badgeA!.getAttribute('variant')).toBe('success');
      expect(badgeA!.getAttribute('data-mapping-state')).toBe('mapped');
      expect(text(badgeA)).toBe('Mapped');

      expect(badgeB!.getAttribute('variant')).toBe('warning');
      expect(badgeB!.getAttribute('data-mapping-state')).toBe('not_mapped');
      expect(text(badgeB)).toBe('Not mapped');

      const linkA = rowA.querySelector('a.effective-sa-link');
      const linkB = rowB.querySelector('a.effective-sa-link');
      expect(linkA?.getAttribute('href')).toBe('/settings/service-accounts/sa-a?project=proj-1');
      expect(linkB?.getAttribute('href')).toBe('/settings/service-accounts/sa-hub');
    });
  });

  it('deduplicates status fetches when multiple profile rows share the same service account', async () => {
    const statusRequests: string[] = [];
    element = await mount({
      settings: {
        defaultGCPIdentityMode: 'assign',
        defaultGCPIdentityServiceAccountID: 'sa-a',
      },
      statusRequests,
      statusByAccount: {
        'sa-a': {
          body: {
            account: { id: 'sa-a', scope: 'project', email: 'sa-a@example.com' },
            mappings: [
              { brokerId: 'broker-1', brokerName: 'broker-1', profile: 'k8s-a', state: 'mapped' },
              {
                brokerId: 'broker-1',
                brokerName: 'broker-1',
                profile: 'k8s-b',
                state: 'not_mapped',
              },
            ],
          },
        },
      },
    });

    await vi.waitFor(async () => {
      await element!.updateComplete;
      const badges = element!.shadowRoot!.querySelectorAll(
        '.profile-effective-table .effective-mapping-badge'
      );
      expect(badges.length).toBe(2);
    });

    // Both k8s-a and k8s-b resolve to sa-a, but /status is fetched only once.
    expect(statusRequests).toEqual(['sa-a']);
  });

  it('renders an error badge quietly when the status endpoint fails', async () => {
    element = await mount({
      settings: {
        defaultGCPIdentityMode: 'assign',
        defaultGCPIdentityServiceAccountID: 'sa-a',
      },
      statusByAccount: {
        'sa-a': { status: 500, body: { error: { message: 'boom' } } },
      },
    });

    await vi.waitFor(async () => {
      await element!.updateComplete;
      const row = element!.shadowRoot!.querySelector(
        '.profile-effective-table tr[data-profile="k8s-a"]'
      )!;
      const badge = row.querySelector('.effective-mapping-badge');
      expect(badge).not.toBeNull();
      expect(badge!.getAttribute('variant')).toBe('danger');
      expect(badge!.getAttribute('data-mapping-state')).toBe('error');
      expect(text(badge)).toBe('Status error');
    });
  });

  it('handles 403 no-permission and loading states quietly with no badge', async () => {
    element = await mount({
      settings: {
        defaultGCPIdentityMode: 'assign',
        defaultGCPIdentityServiceAccountID: 'sa-b',
        [PROFILE_F]: { 'k8s-a': 'sa-a' },
      },
      statusByAccount: {
        'sa-a': { status: 403, body: { error: { message: 'forbidden' } } },
        'sa-b': { pending: true },
      },
    });

    // Give microtasks time to settle for the 403 response.
    await new Promise((r) => setTimeout(r, 50));
    await element.updateComplete;

    const badges = element.shadowRoot!.querySelectorAll(
      '.profile-effective-table .effective-mapping-badge'
    );
    expect(badges.length).toBe(0);

    // Detail links are still shown for assigned accounts.
    const linkA = element.shadowRoot!.querySelector(
      '.profile-effective-table tr[data-profile="k8s-a"] a.effective-sa-link'
    );
    expect(linkA?.getAttribute('href')).toBe('/settings/service-accounts/sa-a?project=proj-1');
  });

  it('makes no status requests and renders no badge or link when no account is assigned', async () => {
    const statusRequests: string[] = [];
    element = await mount({
      settings: {
        defaultGCPIdentityMode: 'block',
      },
      statusRequests,
    });

    await new Promise((r) => setTimeout(r, 50));
    await element.updateComplete;

    expect(statusRequests).toEqual([]);
    expect(
      element.shadowRoot!.querySelectorAll('.profile-effective-table .effective-mapping-badge')
        .length
    ).toBe(0);
    expect(
      element.shadowRoot!.querySelectorAll('.profile-effective-table a.effective-sa-link').length
    ).toBe(0);
  });

  it('shows mapping status badge and detail link on flat Runtime Broker effective rows', async () => {
    setFeatureFlag(FLAT_BROKERS_FLAG, true);
    const statusRequests: string[] = [];
    element = await mount(
      {
        brokers: FLAT_BROKERS,
        settings: {
          defaultGCPIdentityMode: 'assign',
          defaultGCPIdentityServiceAccountID: 'sa-a',
          [BROKER_F]: { 'flat-k8s': 'sa-a' },
        },
        statusRequests,
        statusByAccount: {
          'sa-a': {
            body: {
              account: { id: 'sa-a', scope: 'project', email: 'sa-a@example.com' },
              mappings: [
                {
                  brokerId: 'flat-k8s',
                  brokerName: 'GKE Agents',
                  profile: '',
                  state: 'not_mapped',
                },
              ],
            },
          },
        },
      },
      '.broker-effective-table tbody tr',
      2
    );

    await vi.waitFor(async () => {
      await element!.updateComplete;
      const k8sRow = element!.shadowRoot!.querySelector(
        '.broker-effective-table tr[data-broker="flat-k8s"]'
      )!;
      const badge = k8sRow.querySelector('.effective-mapping-badge');
      expect(badge).not.toBeNull();
      expect(badge!.getAttribute('variant')).toBe('warning');
      expect(badge!.getAttribute('data-mapping-state')).toBe('not_mapped');

      const link = k8sRow.querySelector('a.effective-sa-link');
      expect(link?.getAttribute('href')).toBe('/settings/service-accounts/sa-a?project=proj-1');
    });

    // Cloud Run broker has no Kubernetes mapping entry, so no badge is rendered for it.
    const crRow = element.shadowRoot!.querySelector(
      '.broker-effective-table tr[data-broker="flat-cr"]'
    )!;
    expect(crRow.querySelector('.effective-mapping-badge')).toBeNull();
    // Shared cache: only one fetch for sa-a even though both flat broker rows reference it.
    expect(statusRequests).toEqual(['sa-a']);
  });

  it('renders creatable and unknown mapping badges', async () => {
    element = await mount({
      settings: {
        defaultGCPIdentityMode: 'assign',
        defaultGCPIdentityServiceAccountID: 'sa-a',
      },
      statusByAccount: {
        'sa-a': {
          body: {
            account: { id: 'sa-a', scope: 'project', email: 'sa-a@example.com' },
            mappings: [
              {
                brokerId: 'broker-1',
                brokerName: 'broker-1',
                profile: 'k8s-a',
                state: 'creatable',
              },
              {
                brokerId: 'broker-1',
                brokerName: 'broker-1',
                profile: 'k8s-b',
                state: 'unknown',
              },
            ],
          },
        },
      },
    });

    await vi.waitFor(async () => {
      await element!.updateComplete;
      const badgeA = element!.shadowRoot!.querySelector(
        '.profile-effective-table tr[data-profile="k8s-a"] .effective-mapping-badge'
      );
      const badgeB = element!.shadowRoot!.querySelector(
        '.profile-effective-table tr[data-profile="k8s-b"] .effective-mapping-badge'
      );
      expect(badgeA).not.toBeNull();
      expect(badgeB).not.toBeNull();
      expect(badgeA!.getAttribute('variant')).toBe('primary');
      expect(badgeA!.getAttribute('data-mapping-state')).toBe('creatable');
      expect(text(badgeA)).toBe('KSA created at start');

      expect(badgeB!.getAttribute('variant')).toBe('neutral');
      expect(badgeB!.getAttribute('data-mapping-state')).toBe('unknown');
      expect(text(badgeB)).toBe('Unknown');
    });
  });

  it('applies conservative multi-broker precedence (not_mapped over mapped, unknown over mapped)', async () => {
    element = await mount({
      settings: {
        defaultGCPIdentityMode: 'assign',
        defaultGCPIdentityServiceAccountID: 'sa-a',
      },
      statusByAccount: {
        'sa-a': {
          body: {
            account: { id: 'sa-a', scope: 'project', email: 'sa-a@example.com' },
            mappings: [
              // k8s-a: one broker mapped, another not_mapped -> not_mapped wins
              { brokerId: 'broker-1', brokerName: 'broker-1', profile: 'k8s-a', state: 'mapped' },
              {
                brokerId: 'broker-2',
                brokerName: 'broker-2',
                profile: 'k8s-a',
                state: 'not_mapped',
              },
              // k8s-b: one broker mapped, another unknown -> unknown wins
              { brokerId: 'broker-1', brokerName: 'broker-1', profile: 'k8s-b', state: 'mapped' },
              { brokerId: 'broker-2', brokerName: 'broker-2', profile: 'k8s-b', state: 'unknown' },
            ],
          },
        },
      },
    });

    await vi.waitFor(async () => {
      await element!.updateComplete;
      const badgeA = element!.shadowRoot!.querySelector(
        '.profile-effective-table tr[data-profile="k8s-a"] .effective-mapping-badge'
      );
      const badgeB = element!.shadowRoot!.querySelector(
        '.profile-effective-table tr[data-profile="k8s-b"] .effective-mapping-badge'
      );
      expect(badgeA?.getAttribute('data-mapping-state')).toBe('not_mapped');
      expect(badgeA?.getAttribute('variant')).toBe('warning');
      expect(badgeB?.getAttribute('data-mapping-state')).toBe('unknown');
      expect(badgeB?.getAttribute('variant')).toBe('neutral');
    });
  });

  it('invalidates cached status on sa-list-changed and projectId change', async () => {
    const statusRequestPairs: Array<{ projectId: string; saId: string }> = [];
    let callCount = 0;
    const jsonResp = (body: unknown): Response =>
      new Response(JSON.stringify(body), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      });

    element = await mount({
      settings: {
        defaultGCPIdentityMode: 'assign',
        defaultGCPIdentityServiceAccountID: 'sa-a',
      },
      statusRequestPairs,
      onStatusRequest: (projectId, saId) => {
        callCount++;
        const state =
          projectId === 'proj-2' ? 'creatable' : callCount === 1 ? 'not_mapped' : 'mapped';
        return Promise.resolve(
          jsonResp({
            account: { id: saId, scope: 'project', email: `${saId}@example.com` },
            mappings: [{ brokerId: 'broker-1', brokerName: 'broker-1', profile: 'k8s-a', state }],
          })
        );
      },
    });

    await vi.waitFor(async () => {
      await element!.updateComplete;
      const badge = element!.shadowRoot!.querySelector(
        '.profile-effective-table tr[data-profile="k8s-a"] .effective-mapping-badge'
      );
      expect(badge?.getAttribute('data-mapping-state')).toBe('not_mapped');
    });

    // Dispatch sa-list-changed -> invalidates sa-a and re-fetches, updating to mapped.
    const saList = element.shadowRoot!.querySelector('scion-gcp-service-account-list')!;
    saList.dispatchEvent(
      new CustomEvent('sa-list-changed', {
        detail: { action: 'verified', account: account('sa-a') },
        bubbles: true,
        composed: true,
      })
    );

    await vi.waitFor(async () => {
      await element!.updateComplete;
      const badge = element!.shadowRoot!.querySelector(
        '.profile-effective-table tr[data-profile="k8s-a"] .effective-mapping-badge'
      );
      expect(badge?.getAttribute('data-mapping-state')).toBe('mapped');
    });

    // Changing projectId clears the cache and re-fetches for proj-2.
    element.projectId = 'proj-2';
    await vi.waitFor(async () => {
      await element!.updateComplete;
      const badge = element!.shadowRoot!.querySelector(
        '.profile-effective-table tr[data-profile="k8s-a"] .effective-mapping-badge'
      );
      expect(badge?.getAttribute('data-mapping-state')).toBe('creatable');
    });

    expect(statusRequestPairs).toEqual([
      { projectId: 'proj-1', saId: 'sa-a' },
      { projectId: 'proj-1', saId: 'sa-a' },
      { projectId: 'proj-2', saId: 'sa-a' },
    ]);
  });

  it('ignores a stale in-flight status response that settles after sa-list-changed refreshes the account', async () => {
    let resolveFirst!: (res: Response) => void;
    let callCount = 0;
    const jsonResp = (body: unknown): Response =>
      new Response(JSON.stringify(body), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      });

    element = await mount({
      settings: {
        defaultGCPIdentityMode: 'assign',
        defaultGCPIdentityServiceAccountID: 'sa-a',
      },
      onStatusRequest: (_projectId, saId) => {
        callCount++;
        if (callCount === 1) {
          return new Promise<Response>((resolve) => {
            resolveFirst = resolve;
          });
        }
        return Promise.resolve(
          jsonResp({
            account: { id: saId, scope: 'project', email: `${saId}@example.com` },
            mappings: [
              { brokerId: 'broker-1', brokerName: 'broker-1', profile: 'k8s-a', state: 'mapped' },
            ],
          })
        );
      },
    });

    // Wait until the first in-flight request has been issued.
    await vi.waitFor(() => {
      expect(callCount).toBe(1);
    });

    // Trigger sa-list-changed while request #1 is still in flight; request #2 resolves with mapped.
    const saList = element.shadowRoot!.querySelector('scion-gcp-service-account-list')!;
    saList.dispatchEvent(
      new CustomEvent('sa-list-changed', {
        detail: { action: 'verified', account: account('sa-a') },
        bubbles: true,
        composed: true,
      })
    );

    await vi.waitFor(async () => {
      await element!.updateComplete;
      const badge = element!.shadowRoot!.querySelector(
        '.profile-effective-table tr[data-profile="k8s-a"] .effective-mapping-badge'
      );
      expect(badge?.getAttribute('data-mapping-state')).toBe('mapped');
    });

    // Now the stale first response settles with not_mapped — it must NOT overwrite mapped.
    resolveFirst(
      jsonResp({
        account: { id: 'sa-a', scope: 'project', email: 'sa-a@example.com' },
        mappings: [
          { brokerId: 'broker-1', brokerName: 'broker-1', profile: 'k8s-a', state: 'not_mapped' },
        ],
      })
    );
    await new Promise((r) => setTimeout(r, 30));
    await element.updateComplete;

    const badge = element.shadowRoot!.querySelector(
      '.profile-effective-table tr[data-profile="k8s-a"] .effective-mapping-badge'
    );
    expect(badge?.getAttribute('data-mapping-state')).toBe('mapped');
  });
});
