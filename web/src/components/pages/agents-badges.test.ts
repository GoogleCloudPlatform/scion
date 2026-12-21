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
 * Composite agent Type on the /agents page (ptone/scion#12433):
 * the grid card (.agent-meta) and the table row (Type column) show
 * `scion-agent-type` while the Appearance `agent_harness_badge` /
 * `agent_model_badge` settings are on, leaving the Name cell / card heading
 * with the avatar or cpu icon. With both settings off no `scion-agent-type`
 * element is created. Exercises the real `stateManager`; only `fetch`,
 * `localStorage` and `EventSource` are faked.
 */

import { describe, it, expect, beforeAll, beforeEach, afterEach, vi } from 'vitest';
vi.mock('../../utils/toast.js', () => ({ showToast: vi.fn() }));

import './agents.js';
import type { ScionPageAgents } from './agents.js';
import { applyBranding } from '../../client/branding.js';
import { stateManager } from '../../client/state.js';
import type { Agent } from '../../shared/types.js';
import { requestUrl } from '../../client/__fixtures__/request-url.js';
import { resetServerFlagStateForTests } from '../../utils/feature-flags.js';

function setBadges(harness: 'on' | 'off', model: 'on' | 'off' = harness): void {
  applyBranding({
    name: 'Scion',
    shortName: 'Scion',
    attribution: 'shown',
    themeColor: '#1e293b',
    agentHarnessBadge: harness,
    agentModelBadge: model,
  });
}

/** happy-dom has no EventSource; setScope opens one. */
class FakeEventSource extends EventTarget {
  static readonly CONNECTING = 0;
  static readonly OPEN = 1;
  static readonly CLOSED = 2;
  readyState = FakeEventSource.CONNECTING;
  onopen: ((ev: Event) => void) | null = null;
  onerror: ((ev: Event) => void) | null = null;
  constructor(readonly url: string) {
    super();
  }
  close(): void {
    this.readyState = FakeEventSource.CLOSED;
  }
}

beforeAll(() => {
  const store = new Map<string, string>();
  vi.stubGlobal('localStorage', {
    getItem: (k: string) => store.get(k) ?? null,
    setItem: (k: string, v: string) => void store.set(k, String(v)),
    removeItem: (k: string) => void store.delete(k),
    clear: () => store.clear(),
  });
});

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

function agent(id: string, overrides: Partial<Agent> = {}): Agent {
  return {
    id,
    name: id,
    projectId: 'p1',
    template: 't',
    phase: 'running',
    created: '2026-01-01T00:00:00Z',
    updated: '2026-01-01T00:00:00Z',
    messageMode: 'project',
    _capabilities: { actions: ['read'] },
    ...overrides,
  } as Agent;
}

function handleUpdate(subject: string, data: unknown): void {
  (
    stateManager as unknown as { handleUpdate(u: { subject: string; data: unknown }): void }
  ).handleUpdate({ subject, data });
}

async function flush(): Promise<void> {
  // state.ts flushes after 100ms with no animation frame.
  await new Promise((r) => setTimeout(r, 150));
}

type TestEl = ScionPageAgents & { agents: Agent[] };

const requests: string[] = [];

async function mount(initial: Agent[]): Promise<TestEl> {
  vi.stubGlobal(
    'fetch',
    vi.fn((input: string | URL | Request) => {
      requests.push(requestUrl(input));
      return Promise.resolve(jsonResponse({ agents: initial, _capabilities: { actions: [] } }));
    })
  );
  const el = document.createElement('scion-page-agents') as TestEl;
  document.body.appendChild(el);
  await el.updateComplete;
  await flush();
  await el.updateComplete;
  return el;
}

/** The composite Type element in the card (.agent-meta) or row (Type td) of the agent named `name`. */
function typeFor(el: TestEl, name: string): HTMLElement | null {
  const root = el.shadowRoot!;
  const link = Array.from(root.querySelectorAll<HTMLAnchorElement>('a')).find(
    (a) => a.getAttribute('href') === `/agents/${name}`
  );
  const rowOrCard = link?.closest('.agent-card, tr');
  const slot = rowOrCard?.matches('tr')
    ? rowOrCard.querySelector('td[data-label="Type"]')
    : rowOrCard?.querySelector('.agent-meta');
  return (slot?.querySelector('scion-agent-type') as HTMLElement | null) ?? null;
}

function nameContainerFor(el: TestEl, name: string): Element | null {
  const link = Array.from(el.shadowRoot!.querySelectorAll('a')).find(
    (a) => a.getAttribute('href') === `/agents/${name}`
  );
  return link?.closest('h3, .name-cell') ?? null;
}

function cpuIconFor(el: TestEl, name: string): Element | null {
  return nameContainerFor(el, name)?.querySelector('sl-icon[name="cpu"]') ?? null;
}

describe('scion-page-agents agent badges', () => {
  beforeEach(() => {
    vi.stubGlobal('EventSource', FakeEventSource);
    // Force a real scope change so rows from another test do not leak in.
    stateManager.setScope({ type: 'brokers-list' });
    requests.length = 0;
    resetServerFlagStateForTests();
  });

  afterEach(() => {
    document.body.querySelectorAll('scion-page-agents').forEach((n) => n.remove());
    applyBranding(null);
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
    localStorage.clear();
  });

  for (const view of ['grid', 'list'] as const) {
    it(`${view}: shows composite Type in ${view === 'grid' ? '.agent-meta' : 'Type column'} and keeps Name free of badges`, async () => {
      setBadges('on');
      localStorage.setItem('scion-view-agents', view);
      const el = await mount([agent('a1', { harnessVendor: 'anthropic', modelSize: 'large' })]);

      const typeEl = typeFor(el, 'a1');
      expect(typeEl).not.toBeNull();
      expect(typeEl?.getAttribute('vendor')).toBe('anthropic');
      expect(typeEl?.getAttribute('size')).toBe('large');
      expect(typeEl?.getAttribute('template')).toBe('t');
      expect(
        nameContainerFor(el, 'a1')?.querySelector('scion-agent-badges, scion-agent-type')
      ).toBeNull();
      expect(cpuIconFor(el, 'a1')).not.toBeNull();
      await (typeEl as unknown as { updateComplete: Promise<unknown> }).updateComplete;
      expect(typeEl?.shadowRoot?.querySelector('img.mark')).not.toBeNull();
      expect(typeEl?.shadowRoot?.querySelector('.template')?.textContent).toBe('t');
      expect(typeEl?.shadowRoot?.querySelector('.size')?.textContent).toBe('L');
    });

    it(`${view}: creates no scion-agent-type elements when both toggles are off`, async () => {
      setBadges('off');
      localStorage.setItem('scion-view-agents', view);
      const el = await mount([agent('a1', { harnessVendor: 'anthropic', modelSize: 'large' })]);

      expect(el.shadowRoot!.querySelector('scion-agent-type')).toBeNull();
      expect(el.shadowRoot!.querySelector('scion-agent-badges')).toBeNull();
      expect(cpuIconFor(el, 'a1')).not.toBeNull();
    });

    it(`${view}: honors harness-only and model-only toggles independently`, async () => {
      setBadges('on', 'off');
      localStorage.setItem('scion-view-agents', view);
      const el = await mount([agent('a1', { harnessVendor: 'anthropic', modelSize: 'large' })]);

      const typeEl = typeFor(el, 'a1');
      expect(typeEl).not.toBeNull();
      await (typeEl as unknown as { updateComplete: Promise<unknown> }).updateComplete;
      expect(typeEl?.shadowRoot?.querySelector('img.mark')).not.toBeNull();
      expect(typeEl?.shadowRoot?.querySelector('.size')).toBeNull();

      setBadges('off', 'on');
      await el.updateComplete;
      await (typeEl as unknown as { updateComplete: Promise<unknown> }).updateComplete;
      expect(typeEl?.shadowRoot?.querySelector('img.mark')).toBeNull();
      expect(typeEl?.shadowRoot?.querySelector('.size')?.textContent).toBe('L');
      if (view === 'grid') {
        expect(typeEl?.shadowRoot?.querySelector('sl-icon[name="code-square"]')).not.toBeNull();
      } else {
        expect(typeEl?.shadowRoot?.querySelector('sl-icon[name="code-square"]')).toBeNull();
      }
    });
  }

  it('grid: the status badge row sits between the name and the metadata (miller79/scion#112)', async () => {
    localStorage.setItem('scion-view-agents', 'grid');
    const el = await mount([agent('a1', { project: 'One', runtimeBrokerId: 'b1' })]);

    const card = el.shadowRoot!.querySelector('.agent-card')!;
    expect(card).not.toBeNull();
    const name = card.querySelector('h3')!;
    const status = card.querySelector('.agent-header > scion-status-badge')!;
    const meta = card.querySelector('.agent-meta')!;
    expect(status).not.toBeNull();
    expect(meta).not.toBeNull();
    // Name, then status, then configuration, in document order.
    expect(name.compareDocumentPosition(status) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(status.compareDocumentPosition(meta) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    // The metadata is no longer in the header's name column.
    expect(meta.closest('.agent-header')).toBeNull();
  });

  it('grid: bottom-aligns .agent-actions in a flex-column .agent-card without extra wrapper DOM (ptone/scion#12430)', async () => {
    localStorage.setItem('scion-view-agents', 'grid');
    const el = await mount([
      agent('a1', {
        project: 'One',
        runtimeBrokerId: 'b1',
        taskSummary: 'Running verification checks',
        labels: { area: 'ui' },
      }),
    ]);

    const card = el.shadowRoot!.querySelector('.agent-card')!;
    expect(card).not.toBeNull();
    const directChildren = Array.from(card.children);
    expect(directChildren.map((c) => c.classList[0])).toEqual([
      'agent-header',
      'agent-meta',
      'agent-task',
      'agent-labels',
      'agent-actions',
    ]);
    expect(card.querySelector('.agent-card-body')).toBeNull();

    const ctor = el.constructor as unknown as { styles: Array<{ cssText?: string }> };
    const cssText = ctor.styles.map((s) => s.cssText ?? '').join('\n');
    expect(cssText).toMatch(
      /\.agent-card\s*\{[^}]*display:\s*flex;[^}]*flex-direction:\s*column;[^}]*min-width:\s*0;/s
    );
    expect(cssText).toMatch(
      /\.agent-card\s*>\s*:nth-last-child\(2\)\s*\{[^}]*margin-bottom:\s*1rem;/s
    );
    expect(cssText).toMatch(
      /\.agent-actions\s*\{[^}]*margin-top:\s*auto;[^}]*border-top:\s*1px solid/s
    );
  });

  it('an SSE-created agent shows its badges with no request, and a status event clears its size', async () => {
    setBadges('on');
    const el = await mount([agent('a1')]);
    expect(requests.length).toBe(1);

    handleUpdate('agent.a4.created', {
      agentId: 'a4',
      id: 'a4',
      name: 'a4',
      projectId: 'p1',
      template: 't',
      phase: 'running',
      created: '2026-01-02T00:00:00Z',
      updated: '2026-01-02T00:00:00Z',
      messageMode: 'project',
      harnessVendor: 'google',
      modelSize: 'small',
    });
    await flush();
    await el.updateComplete;

    let typeEl = typeFor(el, 'a4');
    expect(typeEl?.getAttribute('vendor')).toBe('google');
    expect(typeEl?.getAttribute('size')).toBe('small');

    // The hub sends modelSize '' on a status event to clear it.
    handleUpdate('agent.a4.status', { agentId: 'a4', phase: 'stopped', modelSize: '' });
    await flush();
    await el.updateComplete;

    typeEl = typeFor(el, 'a4');
    expect(typeEl?.getAttribute('vendor')).toBe('google');
    expect(typeEl?.getAttribute('size')).toBe('');
    // The created event's hydration read is the only other request: the
    // badges themselves fetch nothing.
    expect(requests.filter((u) => !u.startsWith('/api/v1/agents/a4')).length).toBe(1);
  });

  it('forwards live agent state pose to list and card avatars with animated=false', async () => {
    const avatar = {
      family: 'pocket-bots',
      version: '1',
      body: 'pip',
      palette: 'jade',
    } as const;
    const el = await mount([
      agent('a-wait', { phase: 'running', activity: 'waiting_for_input', avatar }),
      agent('a-susp', { phase: 'suspended', activity: 'idle', avatar }),
      agent('a-act', { phase: 'running', activity: 'executing', avatar }),
      agent('a-err', { phase: 'error', activity: 'harness_error', avatar }),
    ]);

    const avatarFor = (id: string) => {
      const link = Array.from(el.shadowRoot!.querySelectorAll<HTMLAnchorElement>('a')).find(
        (a) => a.getAttribute('href') === `/agents/${id}`
      );
      return link?.closest('.agent-card, tr')?.querySelector('scion-agent-avatar') as
        | (HTMLElement & { state: string; animated: boolean; size: number; placement: string })
        | null;
    };

    // Grid / card view (32px avatars)
    expect(avatarFor('a-wait')?.state).toBe('waiting');
    expect(avatarFor('a-wait')?.animated).toBe(false);
    expect(avatarFor('a-wait')?.size).toBe(32);
    expect(avatarFor('a-wait')?.placement).toBe('list');
    expect(avatarFor('a-susp')?.state).toBe('suspended');
    expect(avatarFor('a-susp')?.animated).toBe(false);
    expect(avatarFor('a-act')?.state).toBe('active');
    expect(avatarFor('a-act')?.animated).toBe(false);
    expect(avatarFor('a-err')?.state).toBe('error');
    expect(avatarFor('a-err')?.animated).toBe(false);

    // Table / compact list view (default compact=true -> 24px avatars)
    (el as unknown as { viewMode: string }).viewMode = 'list';
    await el.updateComplete;
    expect(avatarFor('a-wait')?.state).toBe('waiting');
    expect(avatarFor('a-wait')?.animated).toBe(false);
    expect(avatarFor('a-wait')?.size).toBe(24);
    expect(avatarFor('a-wait')?.placement).toBe('list');
    expect(avatarFor('a-susp')?.state).toBe('suspended');
    expect(avatarFor('a-act')?.state).toBe('active');
    expect(avatarFor('a-err')?.state).toBe('error');

    // Table / regular list view (compact=false -> 32px avatars)
    (el as unknown as { controls: { compact: boolean } }).controls.compact = false;
    el.requestUpdate();
    await el.updateComplete;
    expect(avatarFor('a-wait')?.size).toBe(32);
    expect(avatarFor('a-wait')?.placement).toBe('list');
  });
});
