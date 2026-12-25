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
 * Unit tests for Create Agent broker selection parity with CLI:
 * project-scoped broker list, "Automatic — <preview>" labels, omitting
 * runtimeBrokerId unless user-selected, and brokerSelectionTier info toast.
 */

import { describe, it, expect, vi, beforeAll, beforeEach, afterEach } from 'vitest';
import { requestUrl } from '../../client/__fixtures__/request-url.js';
import { invalidatePublicSettings } from '../../client/server-feature-flags.js';
import { createInternals } from './__fixtures__/agent-create-internals.js';

const { showToast } = vi.hoisted(() => ({ showToast: vi.fn() }));
vi.mock('../../utils/toast.js', () => ({ showToast }));

interface MockBroker {
  id: string;
  name: string;
  slug: string;
  status: 'online' | 'offline';
}

interface MockProject {
  id: string;
  name: string;
  defaultRuntimeBrokerId?: string;
}

interface CreateResponseStub {
  agent: {
    id: string;
    phase: string;
    runtimeBrokerId?: string;
    runtimeBrokerName?: string;
  };
  brokerSelectionTier?: 'explicit' | 'project_default' | 'hub_default' | 'auto';
  warnings?: string[];
}

type MountedEl = HTMLElement & { updateComplete: Promise<unknown> };

function stubFetch(opts: {
  projects: MockProject[];
  brokersByProject: Record<string, MockBroker[]>;
  hubDefaultRuntimeBroker?: string;
  createResponse?: CreateResponseStub;
}) {
  const brokerFetchUrls: string[] = [];
  const createBodies: Array<Record<string, unknown>> = [];

  vi.stubGlobal(
    'fetch',
    vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
      const raw = requestUrl(input);
      const url = new URL(raw, 'http://hub.example.com');
      const ok = (body: unknown, status = 200) =>
        Promise.resolve(
          new Response(JSON.stringify(body), {
            status,
            headers: { 'Content-Type': 'application/json' },
          })
        );

      if (url.pathname === '/api/v1/projects') {
        return ok({ projects: opts.projects });
      }
      if (url.pathname === '/api/v1/runtime-brokers') {
        brokerFetchUrls.push(url.pathname + url.search);
        const pid = url.searchParams.get('projectId') ?? '';
        return ok({ brokers: opts.brokersByProject[pid] ?? [] });
      }
      if (url.pathname === '/api/v1/settings/public') {
        return ok({
          defaultRuntimeBroker: opts.hubDefaultRuntimeBroker ?? '',
        });
      }
      if (url.pathname === '/api/v1/agents' && (init?.method ?? 'GET').toUpperCase() === 'POST') {
        if (typeof init?.body === 'string') {
          createBodies.push(JSON.parse(init.body) as Record<string, unknown>);
        }
        return ok(
          opts.createResponse ?? {
            agent: {
              id: 'agent-1',
              phase: 'running',
              runtimeBrokerId: 'b-1',
              runtimeBrokerName: 'Alpha',
            },
            brokerSelectionTier: 'hub_default',
          },
          201
        );
      }
      if (url.pathname.endsWith('/settings/resolved')) {
        return ok({}, 404);
      }
      return ok({ templates: [], harnessConfigs: [], items: [] });
    })
  );

  return { brokerFetchUrls, createBodies };
}

async function settle(el: MountedEl): Promise<void> {
  for (let i = 0; i < 4; i++) {
    await new Promise((r) => setTimeout(r, 0));
    await el.updateComplete;
  }
}

async function mountPage(): Promise<MountedEl> {
  const el = document.createElement('scion-page-agent-create') as MountedEl;
  document.body.appendChild(el);
  await settle(el);
  return el;
}

function automaticOptionText(el: MountedEl): string {
  const opt = el.shadowRoot?.querySelector('#broker sl-option[value=""]');
  return (opt?.textContent ?? '').replace(/\s+/g, ' ').trim();
}

async function selectControl(el: MountedEl, selector: string, value: string): Promise<void> {
  const select = el.shadowRoot?.querySelector(selector);
  if (!select) throw new Error(`${selector} not rendered`);
  (select as HTMLElement & { value: string }).value = value;
  select.dispatchEvent(new Event('sl-change', { bubbles: true, composed: true }));
  await settle(el);
}

describe('Create Agent: broker selection parity & tier toast', () => {
  beforeAll(async () => {
    await import('./agent-create.js');
  });

  beforeEach(() => {
    showToast.mockClear();
    invalidatePublicSettings();
  });

  afterEach(() => {
    vi.unstubAllGlobals();
    invalidatePublicSettings();
    document.body.innerHTML = '';
  });

  it('fetches project-scoped brokers on load and re-fetches when switching projects', async () => {
    const { brokerFetchUrls } = stubFetch({
      projects: [
        { id: 'proj-a', name: 'Alpha Project' },
        { id: 'proj-b', name: 'Beta Project' },
      ],
      brokersByProject: {
        'proj-a': [{ id: 'b-a', name: 'Broker A', slug: 'broker-a', status: 'online' }],
        'proj-b': [{ id: 'b-b', name: 'Broker B', slug: 'broker-b', status: 'online' }],
      },
    });

    const el = await mountPage();
    expect(brokerFetchUrls).toEqual(['/api/v1/runtime-brokers?projectId=proj-a']);
    expect(automaticOptionText(el)).toBe('Automatic — Broker A (only online broker)');

    await selectControl(el, '#project', 'proj-b');
    expect(brokerFetchUrls).toEqual([
      '/api/v1/runtime-brokers?projectId=proj-a',
      '/api/v1/runtime-brokers?projectId=proj-b',
    ]);
    expect(automaticOptionText(el)).toBe('Automatic — Broker B (only online broker)');
  });

  it('renders all four Automatic preview labels accurately', async () => {
    const b1: MockBroker = { id: 'b-1', name: 'Broker One', slug: 'broker-one', status: 'online' };
    const b2: MockBroker = { id: 'b-2', name: 'Broker Two', slug: 'broker-two', status: 'online' };
    const b3: MockBroker = {
      id: 'b-3',
      name: 'Broker Three',
      slug: 'broker-three',
      status: 'offline',
    };

    // 1. Project default
    stubFetch({
      projects: [{ id: 'p1', name: 'P1', defaultRuntimeBrokerId: 'b-2' }],
      brokersByProject: { p1: [b1, b2] },
      hubDefaultRuntimeBroker: 'b-1',
    });
    let el = await mountPage();
    expect(automaticOptionText(el)).toBe('Automatic — Broker Two (project default)');
    el.remove();
    invalidatePublicSettings();

    // 2. Hub default matching an online project provider (case-insensitive slug match)
    stubFetch({
      projects: [{ id: 'p1', name: 'P1' }],
      brokersByProject: { p1: [b1, b2] },
      hubDefaultRuntimeBroker: 'BROKER-TWO',
    });
    el = await mountPage();
    expect(automaticOptionText(el)).toBe('Automatic — Broker Two (hub default)');
    el.remove();
    invalidatePublicSettings();

    // 3. Exactly 1 online project provider (hub default offline or not serving)
    stubFetch({
      projects: [{ id: 'p1', name: 'P1' }],
      brokersByProject: { p1: [b1, b3] },
      hubDefaultRuntimeBroker: 'b-3',
    });
    el = await mountPage();
    expect(automaticOptionText(el)).toBe('Automatic — Broker One (only online broker)');
    el.remove();
    invalidatePublicSettings();

    // 4. Multiple online project providers with no project or hub default
    stubFetch({
      projects: [{ id: 'p1', name: 'P1' }],
      brokersByProject: { p1: [b1, b2] },
      hubDefaultRuntimeBroker: '',
    });
    el = await mountPage();
    expect(automaticOptionText(el)).toBe('Automatic (select a broker if multiple are online)');
  });

  it('omits runtimeBrokerId when Automatic is unchanged, sends it when user-selected, and resets on project switch', async () => {
    const { createBodies } = stubFetch({
      projects: [
        { id: 'proj-a', name: 'Alpha Project' },
        { id: 'proj-b', name: 'Beta Project' },
      ],
      brokersByProject: {
        'proj-a': [
          { id: 'b-1', name: 'Broker One', slug: 'broker-one', status: 'online' },
          { id: 'b-2', name: 'Broker Two', slug: 'broker-two', status: 'online' },
        ],
        'proj-b': [{ id: 'b-3', name: 'Broker Three', slug: 'broker-three', status: 'online' }],
      },
      hubDefaultRuntimeBroker: 'b-1',
    });

    const el = await mountPage();
    const page = createInternals<{ name: string; handleSubmit: (e: Event) => Promise<void> }>(el);
    page.name = 'auto-agent';

    // Submit without touching broker dropdown -> omits runtimeBrokerId
    await page.handleSubmit(new Event('submit'));
    expect(createBodies).toHaveLength(1);
    expect(createBodies[0]).not.toHaveProperty('runtimeBrokerId');

    // User selects a specific broker -> sends runtimeBrokerId
    await selectControl(el, '#broker', 'b-2');
    await page.handleSubmit(new Event('submit'));
    expect(createBodies).toHaveLength(2);
    expect(createBodies[1].runtimeBrokerId).toBe('b-2');

    // User switches project -> resets to Automatic and omits runtimeBrokerId again
    await selectControl(el, '#project', 'proj-b');
    await page.handleSubmit(new Event('submit'));
    expect(createBodies).toHaveLength(3);
    expect(createBodies[2]).not.toHaveProperty('runtimeBrokerId');
  });

  it('shows tier info toast for non-explicit tiers, omits it for explicit, and surfaces warnings', async () => {
    const brokers = [
      { id: 'b-1', name: 'Broker One', slug: 'broker-one', status: 'online' as const },
    ];

    for (const tc of [
      { tier: 'project_default' as const, want: 'Broker selected: Broker One (project default)' },
      { tier: 'hub_default' as const, want: 'Broker selected: Broker One (hub default)' },
      { tier: 'auto' as const, want: 'Broker selected: Broker One (auto-selected)' },
    ]) {
      showToast.mockClear();
      invalidatePublicSettings();
      stubFetch({
        projects: [{ id: 'p1', name: 'P1' }],
        brokersByProject: { p1: brokers },
        createResponse: {
          agent: {
            id: 'a-1',
            phase: 'running',
            runtimeBrokerId: 'b-1',
            runtimeBrokerName: 'Broker One',
          },
          brokerSelectionTier: tc.tier,
          warnings:
            tc.tier === 'auto'
              ? [
                  'Hub default runtime broker does not serve this project (or is unavailable); fell back to automatic selection.',
                ]
              : undefined,
        },
      });
      const el = await mountPage();
      const page = createInternals<{ name: string; handleSubmit: (e: Event) => Promise<void> }>(el);
      page.name = 'tier-agent';
      await page.handleSubmit(new Event('submit'));

      expect(showToast).toHaveBeenCalledWith(tc.want, 'primary');
      if (tc.tier === 'auto') {
        expect(showToast).toHaveBeenCalledWith(
          'Hub default runtime broker does not serve this project (or is unavailable); fell back to automatic selection.',
          'warning',
          expect.anything()
        );
      }
      el.remove();
    }

    // Explicit tier does not show broker-selected info toast
    showToast.mockClear();
    invalidatePublicSettings();
    stubFetch({
      projects: [{ id: 'p1', name: 'P1' }],
      brokersByProject: { p1: brokers },
      createResponse: {
        agent: {
          id: 'a-1',
          phase: 'running',
          runtimeBrokerId: 'b-1',
          runtimeBrokerName: 'Broker One',
        },
        brokerSelectionTier: 'explicit',
      },
    });
    const el = await mountPage();
    const page = createInternals<{ name: string; handleSubmit: (e: Event) => Promise<void> }>(el);
    page.name = 'explicit-agent';
    await page.handleSubmit(new Event('submit'));
    expect(showToast).not.toHaveBeenCalledWith(
      expect.stringContaining('Broker selected'),
      'primary'
    );
  });
});
