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
 * Unit tests for Project Settings → Brokers "Add Broker" modal and non-owner
 * helper text (ptone/scion#11760, ptone/scion#2915).
 */

import { describe, it, expect, vi, beforeAll, beforeEach, afterEach } from 'vitest';
import { requestUrl } from '../../client/__fixtures__/request-url.js';
import { invalidatePublicSettings } from '../../client/server-feature-flags.js';
import {
  ADMIN_MANAGED_BROKERS_FLAG,
  FEATURE_FLAGS_CHANGED_EVENT,
} from '../../utils/feature-flags.js';
import type { ScionPageProjectSettings } from './project-settings.js';

interface MockBroker {
  id: string;
  name: string;
  slug: string;
  version?: string;
  status: 'online' | 'offline' | 'degraded';
  connectionState: string;
  lastHeartbeat: string;
  autoProvide: boolean;
  policyEligible?: boolean;
  runtimeTarget?: { id: string; type: string; displayName?: string };
  _capabilities?: { actions: string[] };
}

interface MockProject {
  id: string;
  name: string;
  slug: string;
  defaultRuntimeBrokerId?: string;
  _capabilities: { actions: string[] };
}

interface FetchHarness {
  project: MockProject;
  linkedBrokers: MockBroker[];
  allBrokers: MockBroker[];
  linkCalls: Array<Record<string, unknown>>;
  linkError?: { status: number; body: unknown };
  allBrokersError?: { status: number; body: unknown };
  autoSetDefaultOnLink?: boolean;
  hubDefaultRuntimeBroker?: string;
}

function makeBroker(overrides: Partial<MockBroker> & { id: string; name: string }): MockBroker {
  return {
    slug: overrides.id,
    version: '1.0.0',
    status: 'online',
    connectionState: 'connected',
    lastHeartbeat: '2026-12-13T19:00:00Z',
    autoProvide: false,
    policyEligible: true,
    runtimeTarget: { id: `rt-${overrides.id}`, type: 'docker' },
    _capabilities: { actions: ['read', 'update'] },
    ...overrides,
  };
}

function stubFetch(harness: FetchHarness): void {
  const json = (body: unknown, status = 200): Promise<Response> =>
    Promise.resolve(
      new Response(JSON.stringify(body), {
        status,
        headers: { 'Content-Type': 'application/json' },
      })
    );

  vi.stubGlobal(
    'fetch',
    vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
      const url = new URL(requestUrl(input), 'http://hub.example.com');
      const path = url.pathname;
      const method = (init?.method ?? 'GET').toUpperCase();

      if (method === 'POST' && path === `/api/v1/projects/${harness.project.id}/providers`) {
        const body =
          typeof init?.body === 'string' ? (JSON.parse(init.body) as Record<string, unknown>) : {};
        harness.linkCalls.push(body);
        if (harness.linkError) {
          return json(harness.linkError.body, harness.linkError.status);
        }
        const brokerId = typeof body['brokerId'] === 'string' ? body['brokerId'] : '';
        const found = harness.allBrokers.find((b) => b.id === brokerId);
        if (found && !harness.linkedBrokers.some((b) => b.id === brokerId)) {
          harness.linkedBrokers = [...harness.linkedBrokers, found];
        }
        if (harness.autoSetDefaultOnLink && !harness.project.defaultRuntimeBrokerId) {
          harness.project = { ...harness.project, defaultRuntimeBrokerId: brokerId };
        }
        return json({ brokerId, projectId: harness.project.id }, 201);
      }

      if (method === 'GET' && path === '/api/v1/runtime-brokers') {
        if (url.searchParams.get('projectId') === harness.project.id) {
          return json({ brokers: harness.linkedBrokers });
        }
        if (harness.allBrokersError) {
          return json(harness.allBrokersError.body, harness.allBrokersError.status);
        }
        return json({ brokers: harness.allBrokers });
      }

      if (method === 'GET' && path === '/api/v1/settings/public') {
        return json({ defaultRuntimeBroker: harness.hubDefaultRuntimeBroker ?? '' });
      }
      if (method === 'GET' && path === `/api/v1/projects/${harness.project.id}`) {
        return json(harness.project);
      }
      if (path.endsWith('/settings')) return json({ revision: 1 });
      if (path.endsWith('/gcp-service-accounts')) return json({ items: [] });
      if (path.endsWith('/templates')) return json({ templates: [] });
      if (path.endsWith('/harness-configs')) return json({ harnessConfigs: [] });
      if (path.endsWith('/env')) return json({ envVars: [] });
      if (path.endsWith('/secrets')) return json({ secrets: [] });
      if (path.endsWith('/github-app')) return json({ installed: false });
      if (path.endsWith('/access-boundary')) return json({ groups: [] });
      if (path.endsWith('/messaging-policy')) return json({});
      return json({});
    })
  );
}

async function mountPage(): Promise<ScionPageProjectSettings> {
  const el = document.createElement('scion-page-project-settings') as ScionPageProjectSettings;
  el.projectId = 'proj-1';
  document.body.appendChild(el);
  await vi.waitFor(() => {
    const header = el.shadowRoot?.querySelector('.brokers-header');
    expect(header).not.toBeNull();
  });
  return el;
}

describe('Project Settings → Brokers Add Broker modal', () => {
  beforeAll(async () => {
    await import('./project-settings.js');
  });

  beforeEach(() => {
    invalidatePublicSettings();
    window.__SCION_FEATURES__ = {
      ...(window.__SCION_FEATURES__ ?? {}),
      [ADMIN_MANAGED_BROKERS_FLAG]: true,
    };
    window.dispatchEvent(new Event(FEATURE_FLAGS_CHANGED_EVENT));
  });

  afterEach(() => {
    vi.unstubAllGlobals();
    invalidatePublicSettings();
    document.body.innerHTML = '';
  });

  it('sorts unlinked candidates (linkable online, linkable offline, non-linkable), filters linked ones, and shows no Flat badge', async () => {
    const linked = makeBroker({ id: 'b-linked', name: 'Already Linked' });
    const nonLinkablePerm = makeBroker({
      id: 'b-noperm',
      name: 'Alpha No Perm',
      status: 'online',
      _capabilities: { actions: ['read'] },
      runtimeTarget: { id: 'rt-np', type: 'docker' },
    });
    const nonLinkablePolicy = makeBroker({
      id: 'b-policy',
      name: 'Beta Policy Blocked',
      status: 'online',
      policyEligible: false,
      _capabilities: { actions: ['read', 'update'] },
      runtimeTarget: { id: 'rt-pol', type: 'kubernetes' },
    });
    const linkableOffline = makeBroker({
      id: 'b-offline',
      name: 'Charlie Offline',
      status: 'offline',
      runtimeTarget: { id: 'rt-off', type: 'docker' },
    });
    const linkableOnline = makeBroker({
      id: 'b-online',
      name: 'Delta Online',
      status: 'online',
      runtimeTarget: { id: 'rt-on', type: 'kubernetes' },
    });

    stubFetch({
      project: {
        id: 'proj-1',
        name: 'Demo',
        slug: 'demo',
        defaultRuntimeBrokerId: 'b-linked',
        _capabilities: { actions: ['update', 'manage'] },
      },
      linkedBrokers: [linked],
      allBrokers: [nonLinkablePerm, linkableOffline, linked, nonLinkablePolicy, linkableOnline],
      linkCalls: [],
    });

    const el = await mountPage();
    const addBtn = el.shadowRoot!.querySelector<HTMLElement>('[data-testid="add-broker-button"]');
    expect(addBtn).not.toBeNull();
    addBtn!.click();

    await vi.waitFor(() => {
      const rows = el.shadowRoot!.querySelectorAll('[data-testid="add-broker-row"]');
      expect(rows.length).toBe(4);
    });

    const rows = Array.from(
      el.shadowRoot!.querySelectorAll<HTMLElement>('[data-testid="add-broker-row"]')
    );
    expect(rows.map((r) => r.dataset['brokerId'])).toEqual([
      'b-online',
      'b-offline',
      'b-noperm',
      'b-policy',
    ]);

    // Runtime target types shown without any "Flat" badge
    const targetBadges = Array.from(
      el.shadowRoot!.querySelectorAll('[data-testid="add-broker-target-type"]')
    ).map((n) => n.textContent?.trim());
    expect(targetBadges).toEqual(['kubernetes', 'docker', 'docker', 'kubernetes']);
    const dialogText =
      el.shadowRoot!.querySelector('[data-testid="add-broker-dialog"]')?.textContent ?? '';
    expect(dialogText).not.toContain('Flat');

    // Linkable rows have enabled Link button
    const onlineBtn = rows[0].querySelector('[data-testid="link-broker-button"]');
    expect(onlineBtn?.hasAttribute('disabled')).toBe(false);

    // Missing broker.update row is disabled with permission hint & tooltip
    const noPermBtn = rows[2].querySelector('[data-testid="link-broker-button"]');
    expect(noPermBtn?.hasAttribute('disabled')).toBe(true);
    expect(
      rows[2].querySelector('[data-testid="add-broker-disabled-hint"]')?.textContent?.trim()
    ).toBe('Requires broker owner or admin permission to link');
    expect(rows[2].querySelector('sl-tooltip')?.getAttribute('content')).toBe(
      'Requires broker owner or admin permission to link'
    );

    // Policy-blocked row is disabled with policy tag, hint & tooltip
    const policyBtn = rows[3].querySelector('[data-testid="link-broker-button"]');
    expect(policyBtn?.hasAttribute('disabled')).toBe(true);
    expect(rows[3].querySelector('[data-testid="policy-blocked-tag"]')).not.toBeNull();
    expect(
      rows[3].querySelector('[data-testid="add-broker-disabled-hint"]')?.textContent?.trim()
    ).toBe('Blocked by broker policy');
    expect(rows[3].querySelector('sl-tooltip')?.getAttribute('content')).toBe(
      'Blocked by broker policy'
    );
  });

  it('links a broker without localPath and does not auto-set project defaultRuntimeBrokerId', async () => {
    const candidate = makeBroker({ id: 'b-new', name: 'New Docker Broker' });
    const harness: FetchHarness = {
      project: {
        id: 'proj-1',
        name: 'Demo',
        slug: 'demo',
        defaultRuntimeBrokerId: '',
        _capabilities: { actions: ['update', 'manage'] },
      },
      linkedBrokers: [],
      allBrokers: [candidate],
      linkCalls: [],
      autoSetDefaultOnLink: false,
    };
    stubFetch(harness);

    const el = await mountPage();

    // Empty state renders Add Broker button too
    const emptyAddBtn = el.shadowRoot!.querySelector<HTMLElement>(
      '[data-testid="empty-add-broker-button"]'
    );
    expect(emptyAddBtn).not.toBeNull();
    emptyAddBtn!.click();

    await vi.waitFor(() => {
      const btn = el.shadowRoot!.querySelector('[data-testid="link-broker-button"]');
      expect(btn).not.toBeNull();
    });

    const linkBtn = el.shadowRoot!.querySelector<HTMLElement>(
      '[data-testid="link-broker-button"]'
    )!;
    linkBtn.click();

    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelectorAll('.broker-item').length).toBe(1);
    });

    // POST body contains only { brokerId } (omits localPath)
    expect(harness.linkCalls).toEqual([{ brokerId: 'b-new' }]);

    // Modal closed and linking does not auto-assign a project Default badge
    const dialog = el.shadowRoot!.querySelector('[data-testid="add-broker-dialog"]');
    expect(dialog?.hasAttribute('open')).toBe(false);
    expect(el.shadowRoot!.querySelector('.broker-default-badge')).toBeNull();
  });

  it('surfaces link API errors inline in the modal without closing it', async () => {
    const candidate = makeBroker({ id: 'b-err', name: 'Denied Broker' });
    stubFetch({
      project: {
        id: 'proj-1',
        name: 'Demo',
        slug: 'demo',
        _capabilities: { actions: ['update', 'manage'] },
      },
      linkedBrokers: [],
      allBrokers: [candidate],
      linkCalls: [],
      linkError: {
        status: 403,
        body: { error: { code: 'forbidden', message: 'Broker consent denied' } },
      },
    });

    const el = await mountPage();
    el.shadowRoot!.querySelector<HTMLElement>('[data-testid="add-broker-button"]')!.click();

    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('[data-testid="link-broker-button"]')).not.toBeNull();
    });

    el.shadowRoot!.querySelector<HTMLElement>('[data-testid="link-broker-button"]')!.click();

    await vi.waitFor(() => {
      const errEl = el.shadowRoot!.querySelector('[data-testid="add-broker-link-error"]');
      expect(errEl?.textContent).toContain('Broker consent denied');
    });

    const dialog = el.shadowRoot!.querySelector('[data-testid="add-broker-dialog"]');
    expect(dialog?.hasAttribute('open')).toBe(true);
  });

  it('shows empty state in modal when all visible brokers are already linked', async () => {
    const linked = makeBroker({ id: 'b-1', name: 'Only Broker' });
    stubFetch({
      project: {
        id: 'proj-1',
        name: 'Demo',
        slug: 'demo',
        defaultRuntimeBrokerId: 'b-1',
        _capabilities: { actions: ['update', 'manage'] },
      },
      linkedBrokers: [linked],
      allBrokers: [linked],
      linkCalls: [],
    });

    const el = await mountPage();
    el.shadowRoot!.querySelector<HTMLElement>('[data-testid="add-broker-button"]')!.click();

    await vi.waitFor(() => {
      const empty = el.shadowRoot!.querySelector('[data-testid="add-broker-empty"]');
      expect(empty?.textContent).toContain('No additional Runtime Brokers are available to link.');
    });
  });

  it('hides Add Broker button and shows muted helper text for non-owners', async () => {
    const linked = makeBroker({ id: 'b-1', name: 'Linked Broker' });
    stubFetch({
      project: {
        id: 'proj-1',
        name: 'Demo',
        slug: 'demo',
        defaultRuntimeBrokerId: 'b-1',
        _capabilities: { actions: ['read'] },
      },
      linkedBrokers: [linked],
      allBrokers: [linked],
      linkCalls: [],
    });

    const el = await mountPage();

    expect(el.shadowRoot!.querySelector('[data-testid="add-broker-button"]')).toBeNull();
    expect(el.shadowRoot!.querySelector('[data-testid="empty-add-broker-button"]')).toBeNull();
    expect(el.shadowRoot!.querySelector('[data-testid="add-broker-dialog"]')).toBeNull();
    expect(
      el.shadowRoot!.querySelector('[data-testid="brokers-non-owner-hint"]')?.textContent?.trim()
    ).toBe('Ask a project owner to add or remove Runtime Brokers.');
  });

  it('ignores bubbled sl-after-hide events from nested tooltips', async () => {
    const noPerm = makeBroker({
      id: 'b-np',
      name: 'No Perm Broker',
      _capabilities: { actions: ['read'] },
    });
    stubFetch({
      project: {
        id: 'proj-1',
        name: 'Demo',
        slug: 'demo',
        _capabilities: { actions: ['update', 'manage'] },
      },
      linkedBrokers: [],
      allBrokers: [noPerm],
      linkCalls: [],
    });

    const el = await mountPage();
    el.shadowRoot!.querySelector<HTMLElement>('[data-testid="add-broker-button"]')!.click();

    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('sl-tooltip')).not.toBeNull();
    });

    const tooltip = el.shadowRoot!.querySelector('sl-tooltip')!;
    tooltip.dispatchEvent(new CustomEvent('sl-after-hide', { bubbles: true, composed: true }));
    await el.updateComplete;

    const dialog = el.shadowRoot!.querySelector('[data-testid="add-broker-dialog"]')!;
    expect(dialog.hasAttribute('open')).toBe(true);

    dialog.dispatchEvent(new CustomEvent('sl-after-hide', { bubbles: true, composed: true }));
    await el.updateComplete;
    expect(dialog.hasAttribute('open')).toBe(false);
  });

  it('shows active Hub Default badge when hub default serves the project and no project default is set', async () => {
    const b1 = makeBroker({ id: 'b-1', name: 'Broker Alpha', slug: 'broker-alpha' });
    const b2 = makeBroker({ id: 'b-2', name: 'Broker Beta', slug: 'broker-beta' });
    stubFetch({
      project: {
        id: 'proj-1',
        name: 'Demo',
        slug: 'demo',
        defaultRuntimeBrokerId: '',
        _capabilities: { actions: ['update', 'manage'] },
      },
      linkedBrokers: [b1, b2],
      allBrokers: [b1, b2],
      linkCalls: [],
      hubDefaultRuntimeBroker: 'BROKER-BETA',
    });

    const el = await mountPage();
    await vi.waitFor(() => {
      const badge = el.shadowRoot!.querySelector('[data-testid="broker-hub-default-badge"]');
      expect(badge?.textContent?.trim()).toBe('Hub Default (active)');
    });
    const badge = el.shadowRoot!.querySelector('[data-testid="broker-hub-default-badge"]')!;
    expect(badge.classList.contains('muted')).toBe(false);
    expect(
      el.shadowRoot!.querySelector('[data-testid="hub-default-non-serving-callout"]')
    ).toBeNull();
  });

  it('shows overridden Hub Default badge when a different project default is set, and Hub Default alongside Default when same', async () => {
    const b1 = makeBroker({ id: 'b-1', name: 'Broker Alpha', slug: 'broker-alpha' });
    const b2 = makeBroker({ id: 'b-2', name: 'Broker Beta', slug: 'broker-beta' });
    stubFetch({
      project: {
        id: 'proj-1',
        name: 'Demo',
        slug: 'demo',
        defaultRuntimeBrokerId: 'b-1',
        _capabilities: { actions: ['update', 'manage'] },
      },
      linkedBrokers: [b1, b2],
      allBrokers: [b1, b2],
      linkCalls: [],
      hubDefaultRuntimeBroker: 'b-2',
    });

    let el = await mountPage();
    await vi.waitFor(() => {
      const badge = el.shadowRoot!.querySelector('[data-testid="broker-hub-default-badge"]');
      expect(badge?.textContent?.trim()).toBe('Hub Default (overridden by project default)');
    });
    expect(
      el
        .shadowRoot!.querySelector('[data-testid="broker-hub-default-badge"]')
        ?.classList.contains('muted')
    ).toBe(true);
    el.remove();
    invalidatePublicSettings();

    // Same broker is both project default and hub default
    stubFetch({
      project: {
        id: 'proj-1',
        name: 'Demo',
        slug: 'demo',
        defaultRuntimeBrokerId: 'b-1',
        _capabilities: { actions: ['update', 'manage'] },
      },
      linkedBrokers: [b1, b2],
      allBrokers: [b1, b2],
      linkCalls: [],
      hubDefaultRuntimeBroker: 'b-1',
    });

    el = await mountPage();
    await vi.waitFor(() => {
      const badge = el.shadowRoot!.querySelector('[data-testid="broker-hub-default-badge"]');
      expect(badge?.textContent?.trim()).toBe('Hub Default');
    });
    expect(el.shadowRoot!.querySelector('.broker-default-badge')?.textContent?.trim()).toBe(
      'Default'
    );
  });

  it('shows non-serving info callout without leaking raw hub default name when hub default does not serve this project', async () => {
    const b1 = makeBroker({ id: 'b-1', name: 'Broker Alpha', slug: 'broker-alpha' });
    const secretBrokerName = 'private-gpu-fleet-secret-99';

    // Without project default
    stubFetch({
      project: {
        id: 'proj-1',
        name: 'Demo',
        slug: 'demo',
        defaultRuntimeBrokerId: '',
        _capabilities: { actions: ['update', 'manage'] },
      },
      linkedBrokers: [b1],
      allBrokers: [b1],
      linkCalls: [],
      hubDefaultRuntimeBroker: secretBrokerName,
    });

    let el = await mountPage();
    await vi.waitFor(() => {
      const callout = el.shadowRoot!.querySelector(
        '[data-testid="hub-default-non-serving-callout"]'
      );
      expect(callout).not.toBeNull();
      expect(callout!.textContent).toContain(
        'A hub default runtime broker is configured, but it does not serve this project.'
      );
      expect(callout!.textContent).not.toContain(secretBrokerName);
    });
    el.remove();
    invalidatePublicSettings();

    // With project default
    stubFetch({
      project: {
        id: 'proj-1',
        name: 'Demo',
        slug: 'demo',
        defaultRuntimeBrokerId: 'b-1',
        _capabilities: { actions: ['update', 'manage'] },
      },
      linkedBrokers: [b1],
      allBrokers: [b1],
      linkCalls: [],
      hubDefaultRuntimeBroker: secretBrokerName,
    });

    el = await mountPage();
    await vi.waitFor(() => {
      const callout = el.shadowRoot!.querySelector(
        '[data-testid="hub-default-non-serving-callout"]'
      );
      expect(callout).not.toBeNull();
      expect(callout!.textContent).toContain(
        'This project uses its own default broker (the hub default does not serve this project).'
      );
      expect(callout!.textContent).not.toContain(secretBrokerName);
    });
  });
});
