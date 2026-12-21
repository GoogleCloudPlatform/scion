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
 * Agent badges on the project page (ptone/scion#5503, ptone/scion#12252):
 * the agent card and table row show `scion-agent-badges` in place of the
 * cpu icon while the Appearance `agent_harness_badge` / `agent_model_badge`
 * settings are on, and nothing
 * changes while it is off.
 */

import { describe, it, expect, vi, beforeAll, beforeEach, afterEach } from 'vitest';
import type { Agent, PageData } from '../../shared/types.js';
import { applyBranding } from '../../client/branding.js';
import { resetHubProjectCapabilitiesCache } from '../../client/hub-capabilities.js';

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

const PROJECT_ID = 'p-1';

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
    projectId: PROJECT_ID,
    template: 't',
    phase: 'running',
    created: '2026-01-01T00:00:00Z',
    updated: '2026-01-01T00:00:00Z',
    messageMode: 'project',
    _capabilities: { actions: ['read'] },
    ...overrides,
  } as Agent;
}

const AGENTS = [
  agent('a1', {
    harnessVendor: 'anthropic',
    modelSize: 'small',
    appliedConfig: { harness: 'claude' } as Agent['appliedConfig'],
  }),
];

function fetchHandler(url: string | URL | Request): Promise<Response> {
  const path = typeof url === 'string' ? url : url instanceof URL ? url.href : url.url;
  if (path.includes('/api/v1/projects?limit=1')) {
    return Promise.resolve(jsonResponse({ projects: [] }));
  }
  if (path.includes(`/api/v1/projects/${PROJECT_ID}/agents`)) {
    // The sorted list response (the page asks sort=updated&stats=1).
    return Promise.resolve(
      jsonResponse({
        agents: AGENTS,
        totalCount: AGENTS.length,
        complete: true,
        stats: {
          total: AGENTS.length,
          running: AGENTS.length,
          agents: AGENTS.map((a) => [a.id, a.phase]),
        },
        _capabilities: { actions: [] },
      })
    );
  }
  if (path.endsWith(`/api/v1/projects/${PROJECT_ID}`)) {
    return Promise.resolve(
      jsonResponse({
        id: PROJECT_ID,
        name: 'Project One',
        slug: 'project-one',
        _capabilities: { actions: ['read'] },
      })
    );
  }
  return Promise.resolve(jsonResponse({}, 404));
}

async function createComponent(): Promise<HTMLElement> {
  vi.stubGlobal('fetch', vi.fn(fetchHandler));
  const el = document.createElement('scion-page-project-detail') as HTMLElement & {
    updateComplete: Promise<boolean>;
    pageData: PageData | null;
    projectId: string;
  };
  el.projectId = PROJECT_ID;
  el.pageData = {
    path: `/projects/${PROJECT_ID}`,
    title: 'Project',
    user: { id: 'u', email: 'u@example.com', name: 'U', role: 'member' },
  };
  document.body.appendChild(el);
  for (let i = 0; i < 4; i++) {
    await el.updateComplete;
    await new Promise((resolve) => setTimeout(resolve, 50));
  }
  await el.updateComplete;
  return el;
}

/** The composite Type element in the card (.agent-meta) or row (Type td) of the agent for `id`. */
function typeFor(el: HTMLElement, id: string): HTMLElement | null {
  const link = Array.from(el.shadowRoot!.querySelectorAll('a')).find(
    (a) => a.getAttribute('href') === `/agents/${id}`
  );
  const rowOrCard = link?.closest('.agent-card, tr');
  const slot = rowOrCard?.matches('tr')
    ? rowOrCard.querySelector('td[data-label="Type"]')
    : rowOrCard?.querySelector('.agent-meta');
  return (slot?.querySelector('scion-agent-type') as HTMLElement | null) ?? null;
}

/** The container (card heading or name cell) of the agent link for `id`. */
function containerFor(el: HTMLElement, id: string): Element | null {
  const link = Array.from(el.shadowRoot!.querySelectorAll('a')).find(
    (a) => a.getAttribute('href') === `/agents/${id}`
  );
  return link?.closest('h3, .name-cell') ?? null;
}

describe('scion-page-project-detail agent badges', () => {
  let element: HTMLElement | null = null;

  beforeAll(async () => {
    await import('./project-detail.js');
  }, 60_000);

  beforeEach(() => {
    vi.stubGlobal('EventSource', FakeEventSource);
    const store = new Map<string, string>();
    vi.stubGlobal('localStorage', {
      getItem: (k: string) => store.get(k) ?? null,
      setItem: (k: string, v: string) => void store.set(k, String(v)),
      removeItem: (k: string) => void store.delete(k),
      clear: () => store.clear(),
    });
    resetHubProjectCapabilitiesCache();
  });

  afterEach(() => {
    element?.remove();
    element = null;
    applyBranding(null);
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
  });

  for (const view of ['grid', 'list'] as const) {
    it(`${view}: shows composite Type in ${view === 'grid' ? '.agent-meta' : 'Type column'} and keeps Name free of badges`, async () => {
      setBadges('on');
      localStorage.setItem('scion-view-project-agents', view);
      element = await createComponent();

      const container = containerFor(element, 'a1');
      expect(container).not.toBeNull();
      expect(container!.querySelector('scion-agent-badges, scion-agent-type')).toBeNull();
      expect(container!.querySelector('sl-icon[name="cpu"]')).not.toBeNull();

      const typeEl = typeFor(element, 'a1');
      expect(typeEl).not.toBeNull();
      expect(typeEl?.getAttribute('vendor')).toBe('anthropic');
      expect(typeEl?.getAttribute('size')).toBe('small');
      expect(typeEl?.getAttribute('harness')).toBe('claude');
      expect(typeEl?.getAttribute('template')).toBe('t');
    });

    it(`${view}: keeps the cpu icon and creates no composite Type element when off`, async () => {
      setBadges('off');
      localStorage.setItem('scion-view-project-agents', view);
      element = await createComponent();

      const container = containerFor(element, 'a1');
      expect(container).not.toBeNull();
      expect(element.shadowRoot!.querySelector('scion-agent-type')).toBeNull();
      expect(element.shadowRoot!.querySelector('scion-agent-badges')).toBeNull();
      expect(container!.querySelector('sl-icon[name="cpu"]')).not.toBeNull();
    });

    it(`${view}: honors harness-only and model-only toggles independently`, async () => {
      setBadges('on', 'off');
      localStorage.setItem('scion-view-project-agents', view);
      element = await createComponent();

      const typeEl = typeFor(element, 'a1') as
        | (HTMLElement & { updateComplete: Promise<unknown> })
        | null;
      expect(typeEl).not.toBeNull();
      await typeEl!.updateComplete;
      expect(typeEl!.shadowRoot?.querySelector('img.mark')).not.toBeNull();
      expect(typeEl!.shadowRoot?.querySelector('.size')).toBeNull();

      setBadges('off', 'on');
      await (element as unknown as { updateComplete: Promise<unknown> }).updateComplete;
      await typeEl!.updateComplete;
      expect(typeEl!.shadowRoot?.querySelector('img.mark')).toBeNull();
      expect(typeEl!.shadowRoot?.querySelector('.size')?.textContent).toBe('S');
      if (view === 'grid') {
        expect(typeEl!.shadowRoot?.querySelector('sl-icon[name="code-square"]')).not.toBeNull();
      } else {
        expect(typeEl!.shadowRoot?.querySelector('sl-icon[name="code-square"]')).toBeNull();
      }
    });
  }

  it('grid: the status badge row sits between the name and the metadata (miller79/scion#112)', async () => {
    localStorage.setItem('scion-view-project-agents', 'grid');
    element = await createComponent();

    const card = element.shadowRoot!.querySelector('.agent-card')!;
    expect(card).not.toBeNull();
    const name = card.querySelector('h3')!;
    const status = card.querySelector('.agent-header > scion-status-badge')!;
    const meta = card.querySelector('.agent-meta')!;
    expect(status).not.toBeNull();
    expect(meta).not.toBeNull();
    expect(name.compareDocumentPosition(status) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(status.compareDocumentPosition(meta) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(meta.closest('.agent-header')).toBeNull();
  });

  it('grid: bottom-aligns .agent-actions in a flex-column .agent-card without extra wrapper DOM (ptone/scion#12430)', async () => {
    localStorage.setItem('scion-view-project-agents', 'grid');
    element = await createComponent();

    const card = element.shadowRoot!.querySelector('.agent-card')!;
    expect(card).not.toBeNull();
    const directChildren = Array.from(card.children);
    expect(directChildren.map((c) => c.classList[0])).toEqual([
      'agent-header',
      'agent-meta',
      'agent-actions',
    ]);
    expect(card.querySelector('.agent-card-body')).toBeNull();

    const ctor = element.constructor as unknown as { styles: Array<{ cssText?: string }> };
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

  it('sizes avatars at 32px in grid and regular list and 24px in compact list', async () => {
    localStorage.setItem('scion-view-project-agents', 'grid');
    element = await createComponent();

    const withAvatar = agent('a-av', {
      harnessVendor: 'anthropic',
      modelSize: 'small',
      avatar: { family: 'pocket-bots', version: '1', body: 'pip', palette: 'jade' },
    });
    (element as unknown as { agents: Agent[] }).agents = [withAvatar];
    await (element as unknown as { updateComplete: Promise<boolean> }).updateComplete;

    const getAvatar = () =>
      element.shadowRoot!.querySelector<HTMLElement & { size: number; placement: string }>(
        'scion-agent-avatar'
      );

    // Card view: 32px
    expect(getAvatar()?.size).toBe(32);
    expect(getAvatar()?.placement).toBe('list');

    // Compact list view (default compact=true -> 24px)
    (element as unknown as { viewMode: string }).viewMode = 'list';
    await (element as unknown as { updateComplete: Promise<boolean> }).updateComplete;
    expect(getAvatar()?.size).toBe(24);
    expect(getAvatar()?.placement).toBe('list');

    // Regular list view (compact=false -> 32px)
    (element as unknown as { controls: { compact: boolean } }).controls.compact = false;
    (element as unknown as { requestUpdate: () => void }).requestUpdate();
    await (element as unknown as { updateComplete: Promise<boolean> }).updateComplete;
    expect(getAvatar()?.size).toBe(32);
    expect(getAvatar()?.placement).toBe('list');
  });
});
