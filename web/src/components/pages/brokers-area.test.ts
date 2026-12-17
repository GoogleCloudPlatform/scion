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
 * V2: the Brokers area list page (broker UI Option A, slice A1): Kind and
 * Runtime target cells, the "Flat instances" stat, the hosted marker, the
 * filter chips, and the Health column, which only a user holding
 * hub.health.read sees (no summary request for anyone else).
 */

import { describe, it, expect, vi, beforeAll, beforeEach, afterEach } from 'vitest';

vi.mock('../../client/admin-status.js', () => ({
  loadAdminStatus: vi.fn(),
  clearAdminStatus: vi.fn(),
}));

import { loadAdminStatus } from '../../client/admin-status.js';
import {
  FakeEventSource,
  FLAT_DOCKER,
  FLAT_K8S,
  LEGACY,
  adminStatus,
  healthSummary,
  jsonResponse,
  settle,
} from './__fixtures__/broker-area.js';

type Page = HTMLElement & { updateComplete: Promise<boolean> };

let fetchMock: ReturnType<typeof vi.fn>;
let summaryStatus = 200;
const mounted: HTMLElement[] = [];

function requested(path: string): boolean {
  return fetchMock.mock.calls.some(([url]) => String(url).startsWith(path));
}

async function mount(): Promise<ShadowRoot> {
  const el = document.createElement('scion-page-brokers-area') as Page;
  document.body.appendChild(el);
  mounted.push(el);
  await settle(el);
  return el.shadowRoot!;
}

function row(root: ShadowRoot, id: string): HTMLElement | null {
  return root.querySelector(`tr.broker-row[data-id="${id}"]`);
}

function cellText(root: ShadowRoot, id: string, cls: string): string {
  return row(root, id)?.querySelector(`.${cls}`)?.textContent?.replace(/\s+/g, ' ').trim() ?? '';
}

describe('scion-page-brokers-area', () => {
  beforeAll(async () => {
    await import('./brokers-area.js');
  }, 60_000);

  beforeEach(() => {
    vi.stubGlobal('EventSource', FakeEventSource);
    localStorage.removeItem('scion-view-brokers-area');
    window.history.replaceState(null, '', '/brokers');
    summaryStatus = 200;
    fetchMock = vi.fn((url: string) => {
      if (url.startsWith('/api/v1/runtime-brokers')) {
        return jsonResponse({ brokers: [FLAT_K8S, FLAT_DOCKER, LEGACY] });
      }
      if (url.startsWith('/api/v1/admin/health/summary')) {
        if (summaryStatus !== 200) {
          const code = summaryStatus === 401 ? 'unauthorized' : 'forbidden';
          return jsonResponse({ error: { code, message: 'no' } }, summaryStatus);
        }
        const summary = healthSummary([
          { id: FLAT_K8S.id },
          { id: FLAT_DOCKER.id, checks: { runtime: 'unavailable' } },
          { id: LEGACY.id },
        ]);
        // The legacy broker reports itself unhealthy with every check passing.
        summary.runtime_brokers.items[2].health.status = 'unhealthy';
        return jsonResponse(summary);
      }
      return jsonResponse({}, 404);
    });
    vi.stubGlobal('fetch', fetchMock);
    vi.mocked(loadAdminStatus).mockResolvedValue(adminStatus(false));
  });

  afterEach(() => {
    while (mounted.length) mounted.pop()!.remove();
    vi.unstubAllGlobals();
  });

  it('shows Runtime target directly without Flat/Legacy badges', async () => {
    const root = await mount();
    expect(root.querySelector('.kind-badge')).toBeNull();
    expect(cellText(root, FLAT_K8S.id, 'target-cell')).toBe('kubernetes · Cluster A · ns agents');
    expect(cellText(root, FLAT_DOCKER.id, 'target-cell')).toBe('docker');
    expect(cellText(root, LEGACY.id, 'target-cell')).toBe('—');
    expect(root.querySelector('.flat-instances-stat')).toBeNull();
    expect(root.textContent).toContain('3 brokers');
    expect(root.textContent).toContain('not enforced');
  });

  it('marks only the broker hosted by this server', async () => {
    const root = await mount();
    expect(row(root, FLAT_K8S.id)?.querySelector('sl-icon.hosted-marker')).not.toBeNull();
    expect(row(root, FLAT_DOCKER.id)?.querySelector('sl-icon.hosted-marker')).toBeNull();
    expect(row(root, LEGACY.id)?.querySelector('sl-icon.hosted-marker')).toBeNull();
  });

  it('filters rows with the All and Needs attention chips', async () => {
    const root = await mount();
    const group = root.querySelector('sl-radio-group') as HTMLElement & { value: string };
    const choose = async (value: string) => {
      group.value = value;
      group.dispatchEvent(new Event('sl-change'));
      await (mounted[0] as Page).updateComplete;
    };
    await choose('attention');
    expect(row(root, LEGACY.id)).not.toBeNull();
    expect(row(root, FLAT_K8S.id)).toBeNull();
    expect(window.location.search).toBe('?filter=attention');
    await choose('all');
    expect(root.querySelectorAll('tr.broker-row')).toHaveLength(3);
    expect(window.location.search).toBe('');
  });

  it('without hub.health.read: no summary request and no Health column', async () => {
    const root = await mount();
    expect(requested('/api/v1/admin/health/summary')).toBe(false);
    expect(root.querySelector('th.health-col')).toBeNull();
  });

  it('with hub.health.read: the Health column with failing check counts', async () => {
    vi.mocked(loadAdminStatus).mockResolvedValue(adminStatus(true));
    const root = await mount();
    expect(requested('/api/v1/admin/health/summary')).toBe(true);
    expect(root.querySelector('th.health-col')).not.toBeNull();
    expect(row(root, FLAT_K8S.id)?.textContent).toContain('ok');
    expect(row(root, FLAT_DOCKER.id)?.querySelector('.health-warn')?.textContent?.trim()).toBe('1');
  });

  it('a status-only problem (unhealthy, no failing check) is a warning, never ok', async () => {
    vi.mocked(loadAdminStatus).mockResolvedValue(adminStatus(true));
    const root = await mount();
    const cell = row(root, LEGACY.id)?.querySelector('.health-warn');
    expect(cell?.textContent?.trim()).toBe('unhealthy');
    expect(row(root, LEGACY.id)?.querySelector('.health-ok')).toBeNull();
  });

  it('an offline broker whose last reported health was healthy never renders ok (ptone/scion#7820)', async () => {
    vi.mocked(loadAdminStatus).mockResolvedValue(adminStatus(true));
    fetchMock.mockImplementation((url: string) => {
      if (url.startsWith('/api/v1/runtime-brokers')) {
        return jsonResponse({
          brokers: [
            {
              ...FLAT_K8S,
              status: 'offline',
              connectionState: 'disconnected',
              hostedByThisServer: false,
            },
          ],
        });
      }
      if (url.startsWith('/api/v1/admin/health/summary')) {
        return jsonResponse(healthSummary([{ id: FLAT_K8S.id }]));
      }
      return jsonResponse({}, 404);
    });
    const root = await mount();
    expect(row(root, FLAT_K8S.id)?.querySelector('.health-ok')).toBeNull();
    expect(row(root, FLAT_K8S.id)?.textContent).not.toContain('ok');
  });

  it('does not flag unknown layout check as warning and hints scion doctor when layout is degraded', async () => {
    vi.mocked(loadAdminStatus).mockResolvedValue(adminStatus(true));
    fetchMock.mockImplementation((url: string) => {
      if (url.startsWith('/api/v1/runtime-brokers')) {
        return jsonResponse({ brokers: [FLAT_K8S, FLAT_DOCKER] });
      }
      if (url.startsWith('/api/v1/admin/health/summary')) {
        const summary = healthSummary([{ id: FLAT_K8S.id }, { id: FLAT_DOCKER.id }]);
        summary.runtime_brokers.items[0].health = {
          status: 'healthy',
          checks: { docker: 'available', layout: 'unknown' },
        };
        summary.runtime_brokers.items[1].health = {
          status: 'degraded',
          checks: { docker: 'available', layout: 'degraded' },
        };
        return jsonResponse(summary);
      }
      return jsonResponse({}, 404);
    });
    const root = await mount();
    expect(row(root, FLAT_K8S.id)?.querySelector('.health-ok')?.textContent?.trim()).toBe('ok');
    expect(row(root, FLAT_K8S.id)?.querySelector('.health-warn')).toBeNull();

    const warn = row(root, FLAT_DOCKER.id)?.querySelector('.health-warn');
    expect(warn?.textContent?.trim()).toBe('1');
    expect(warn?.getAttribute('title')).toContain('Run scion doctor on the broker host');
  });

  it.each([401, 403])(
    'a %i from the summary hides the Health column, with no global auth events',
    async (status) => {
      const globalAuthEvents: string[] = [];
      const record = (e: Event): void => {
        globalAuthEvents.push(e.type);
      };
      window.addEventListener('scion:access-denied', record);
      window.addEventListener('scion:account-teardown', record);
      try {
        vi.mocked(loadAdminStatus).mockResolvedValue(adminStatus(true));
        summaryStatus = status;
        const root = await mount();
        expect(requested('/api/v1/admin/health/summary')).toBe(true);
        expect(root.querySelector('th.health-col')).toBeNull();
        expect(globalAuthEvents).toEqual([]);
      } finally {
        window.removeEventListener('scion:access-denied', record);
        window.removeEventListener('scion:account-teardown', record);
      }
    }
  );

  describe('version against the hub (ptone/scion#5972)', () => {
    beforeEach(() => {
      fetchMock.mockImplementation((url: string) => {
        if (url.startsWith('/api/v1/runtime-brokers')) {
          return jsonResponse({
            brokers: [
              { ...FLAT_K8S, version: 'v1.3.0', versionStatus: 'match' },
              { ...FLAT_DOCKER, version: 'v1.2.0', versionStatus: 'mismatch' },
              { ...LEGACY, status: 'online', version: '', versionStatus: 'unknown' },
            ],
            hubVersion: 'v1.3.0',
          });
        }
        return jsonResponse({}, 404);
      });
    });

    it('shows each version next to the hub version, marking a mismatch and an unknown', async () => {
      const root = await mount();
      expect(
        root.querySelector('.hub-version-note')?.textContent?.replace(/\s+/g, ' ').trim()
      ).toBe('Hub: v1.3.0');
      const status = (id: string): string | null | undefined =>
        row(root, id)
          ?.querySelector('.version-col [data-version-status]')
          ?.getAttribute('data-version-status');
      expect(status(FLAT_K8S.id)).toBe('match');
      expect(status(FLAT_DOCKER.id)).toBe('mismatch');
      expect(status(LEGACY.id)).toBe('unknown');
      expect(cellText(root, FLAT_DOCKER.id, 'version-col')).toBe('v1.2.0');
      expect(
        row(root, FLAT_DOCKER.id)?.querySelector('.version-col sl-icon')?.getAttribute('name')
      ).toBe('exclamation-triangle');
    });

    it('the Needs attention chip includes online mismatched and unknown-version brokers when the hub has a single known version (ptone/scion#7430)', async () => {
      const root = await mount();
      const group = root.querySelector('sl-radio-group') as HTMLElement & { value: string };
      group.value = 'attention';
      group.dispatchEvent(new Event('sl-change'));
      await (mounted[0] as Page).updateComplete;
      expect(row(root, FLAT_DOCKER.id)).not.toBeNull();
      expect(row(root, LEGACY.id)).not.toBeNull();
      expect(row(root, FLAT_K8S.id)).toBeNull();
    });

    it('the Needs attention chip excludes unknown-version brokers when the hub version is mixed (ptone/scion#7430)', async () => {
      fetchMock.mockImplementation((url: string) => {
        if (url.startsWith('/api/v1/runtime-brokers')) {
          return jsonResponse({
            brokers: [
              { ...FLAT_K8S, version: 'v1.3.0', versionStatus: 'unknown' },
              { ...LEGACY, status: 'online', version: '', versionStatus: 'unknown' },
            ],
            hubVersion: 'mixed',
          });
        }
        return jsonResponse({}, 404);
      });
      const root = await mount();
      const group = root.querySelector('sl-radio-group') as HTMLElement & { value: string };
      group.value = 'attention';
      group.dispatchEvent(new Event('sl-change'));
      await (mounted[0] as Page).updateComplete;
      expect(row(root, LEGACY.id)).toBeNull();
      expect(row(root, FLAT_K8S.id)).toBeNull();
    });
  });

  describe('de-register broker action', () => {
    const OFFLINE_HUB_BROKER = {
      ...FLAT_K8S,
      id: 'b-hub-offline',
      name: 'hub-managed-offline',
      status: 'offline' as const,
      connectionState: 'disconnected',
      hostedByThisServer: true,
      _capabilities: { actions: ['read', 'update', 'delete'] },
    };
    const READ_ONLY_BROKER = {
      ...FLAT_DOCKER,
      id: 'b-readonly',
      name: 'readonly-broker',
      _capabilities: { actions: ['read'] },
    };

    it('gates De-register button on delete capability', async () => {
      fetchMock.mockImplementation((url: string) => {
        if (url.startsWith('/api/v1/runtime-brokers')) {
          return jsonResponse({ brokers: [OFFLINE_HUB_BROKER, READ_ONLY_BROKER] });
        }
        return jsonResponse({}, 404);
      });
      const root = await mount();
      expect(
        row(root, OFFLINE_HUB_BROKER.id)?.querySelector('[data-testid="broker-deregister-action"]')
      ).not.toBeNull();
      expect(
        row(root, READ_ONLY_BROKER.id)?.querySelector('[data-testid="broker-deregister-action"]')
      ).toBeNull();
    });

    it('opens confirmation dialog, calls DELETE for offline Hub-managed broker, and refreshes list on 204', async () => {
      let brokersList = [OFFLINE_HUB_BROKER, READ_ONLY_BROKER];
      fetchMock.mockImplementation((url: string, init?: RequestInit) => {
        if (
          url === `/api/v1/runtime-brokers/${OFFLINE_HUB_BROKER.id}` &&
          init?.method === 'DELETE'
        ) {
          brokersList = [READ_ONLY_BROKER];
          return new Response(null, { status: 204 });
        }
        if (url.startsWith('/api/v1/runtime-brokers')) {
          return jsonResponse({ brokers: brokersList });
        }
        return jsonResponse({}, 404);
      });
      const root = await mount();
      const btn = row(root, OFFLINE_HUB_BROKER.id)?.querySelector(
        '[data-testid="broker-deregister-action"]'
      ) as HTMLElement;
      btn.click();
      await (mounted[0] as Page).updateComplete;

      const dialog = root.querySelector(
        '[data-testid="broker-deregister-dialog"]'
      ) as HTMLElement & {
        open: boolean;
      };
      expect(dialog.hasAttribute('open')).toBe(true);
      expect(dialog.textContent).toContain(OFFLINE_HUB_BROKER.name);
      expect(dialog.textContent).toContain('project provider links');
      expect(dialog.textContent).toContain('default Runtime Broker');

      const confirmBtn = root.querySelector(
        '[data-testid="broker-deregister-confirm"]'
      ) as HTMLElement;
      confirmBtn.click();
      await vi.waitFor(async () => {
        await (mounted[0] as Page).updateComplete;
        expect(dialog.hasAttribute('open')).toBe(false);
        expect(row(root, OFFLINE_HUB_BROKER.id)).toBeNull();
        expect(row(root, READ_ONLY_BROKER.id)).not.toBeNull();
      });

      const deleteCall = fetchMock.mock.calls.find(
        ([u, init]) =>
          u === `/api/v1/runtime-brokers/${OFFLINE_HUB_BROKER.id}` && init?.method === 'DELETE'
      );
      expect(deleteCall).toBeDefined();
    });

    it('surfaces API error inline when DELETE fails and keeps dialog open', async () => {
      fetchMock.mockImplementation((url: string, init?: RequestInit) => {
        if (
          url === `/api/v1/runtime-brokers/${OFFLINE_HUB_BROKER.id}` &&
          init?.method === 'DELETE'
        ) {
          return jsonResponse(
            { error: { code: 'forbidden', message: 'not authorized to delete' } },
            403
          );
        }
        if (url.startsWith('/api/v1/runtime-brokers')) {
          return jsonResponse({ brokers: [OFFLINE_HUB_BROKER] });
        }
        return jsonResponse({}, 404);
      });
      const root = await mount();
      (
        row(root, OFFLINE_HUB_BROKER.id)?.querySelector(
          '[data-testid="broker-deregister-action"]'
        ) as HTMLElement
      ).click();
      await (mounted[0] as Page).updateComplete;

      (root.querySelector('[data-testid="broker-deregister-confirm"]') as HTMLElement).click();
      await settle(mounted[0] as Page);

      const dialog = root.querySelector('[data-testid="broker-deregister-dialog"]')!;
      expect(dialog.hasAttribute('open')).toBe(true);
      expect(dialog.querySelector('.deregister-error')?.textContent).toContain(
        'not authorized to delete'
      );
    });
  });
});
