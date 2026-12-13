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
 * Project sidebar Decisions nav entry & live badge (moved from project-detail header
 * to contextual project sidebar in ptone/scion#10990).
 */

import { describe, it, expect, vi, beforeAll, beforeEach, afterEach } from 'vitest';
import { stateManager } from '../../client/state.js';
import { resetHubProjectCapabilitiesCache } from '../../client/hub-capabilities.js';
import {
  ensureProjectNavDecisionsCount,
  getProjectNavContext,
  resetProjectNavContextForTests,
} from '../../client/project-nav-context.js';
import {
  DECISIONS_FLAG,
  FEATURE_FLAGS_CHANGED_EVENT,
  resetServerFlagStateForTests,
  setFeatureFlag,
} from '../../utils/feature-flags.js';

class FakeEventSource extends EventTarget {
  static readonly CONNECTING = 0;
  static readonly OPEN = 1;
  static readonly CLOSED = 2;
  readyState = FakeEventSource.CONNECTING;
  onopen: ((ev: Event) => void) | null = null;
  onerror: ((ev: Event) => void) | null = null;
  constructor(readonly url: string) {
    super();
    setTimeout(() => {
      if (this.readyState === FakeEventSource.CLOSED) return;
      this.readyState = FakeEventSource.OPEN;
      this.onopen?.(new Event('open'));
    }, 0);
  }
  close(): void {
    this.readyState = FakeEventSource.CLOSED;
  }
}

function jsonResponse(body: unknown, status = 200): Promise<Response> {
  return Promise.resolve(
    new Response(JSON.stringify(body), {
      status,
      headers: { 'Content-Type': 'application/json' },
    })
  );
}

await import('../shared/nav.js');
await import('./project-detail.js');
type ScionNav = import('../shared/nav.js').ScionNav;
type ScionPageProjectDetail = import('./project-detail.js').ScionPageProjectDetail;

async function settle(el: ScionNav | ScionPageProjectDetail, ms = 10): Promise<void> {
  await new Promise((r) => setTimeout(r, ms));
  await el.updateComplete;
  await new Promise((r) => setTimeout(r, 0));
  await el.updateComplete;
}

describe('<scion-nav> project Decisions item & live badge', () => {
  let decisionsUrls: string[] = [];
  let waitingOnYouCount = 3;

  beforeAll(() => {
    vi.stubGlobal('EventSource', FakeEventSource);
  });

  beforeEach(() => {
    decisionsUrls = [];
    waitingOnYouCount = 3;
    resetHubProjectCapabilitiesCache();
    resetProjectNavContextForTests();
    delete window.__SCION_FEATURES__;
    resetServerFlagStateForTests();

    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL): Promise<Response> => {
        const raw =
          typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
        const url = new URL(raw, 'http://localhost');
        if (url.pathname === '/api/v1/projects/p-1') {
          return jsonResponse({
            id: 'p-1',
            name: 'scion',
            slug: 'scion',
            _capabilities: { actions: ['read', 'update'] },
          });
        }
        if (url.pathname === '/api/v1/projects/p-1/agents') {
          return jsonResponse({
            agents: [],
            totalCount: 0,
            complete: true,
            stats: { total: 0, running: 0 },
            _capabilities: { actions: ['read'] },
          });
        }
        if (url.pathname === '/api/v1/projects') {
          return jsonResponse({ projects: [], _capabilities: { actions: [] } });
        }
        if (url.pathname === '/api/v1/projects/p-1/decisions') {
          decisionsUrls.push(url.pathname + url.search);
          return jsonResponse({
            counts: { waitingOnYou: waitingOnYouCount, waitingOnOthers: 1 },
            prompts: [],
            agents: [],
            answerers: [],
          });
        }
        if (
          url.pathname.endsWith('/metrics-summary') ||
          url.pathname.endsWith('/session-metrics')
        ) {
          return jsonResponse({ available: false });
        }
        return jsonResponse({}, 404);
      })
    );
  });

  afterEach(() => {
    document.body.innerHTML = '';
    resetProjectNavContextForTests();
    delete window.__SCION_FEATURES__;
    resetServerFlagStateForTests();
    vi.unstubAllGlobals();
    vi.stubGlobal('EventSource', FakeEventSource);
  });

  async function mountNav(): Promise<ScionNav> {
    const el = document.createElement('scion-nav');
    el.currentPath = '/projects/p-1';
    document.body.appendChild(el);
    await settle(el, 20);
    return el;
  }

  it('hides Decisions nav item and makes zero /decisions requests when web.decisions is disabled', async () => {
    setFeatureFlag(DECISIONS_FLAG, false);
    const nav = await mountNav();
    expect(nav.shadowRoot?.querySelector('a.nav-link[href="/projects/p-1/decisions"]')).toBeNull();
    expect(decisionsUrls).toEqual([]);

    // Project detail header also has no Decisions button.
    const detail = document.createElement('scion-page-project-detail');
    detail.projectId = 'p-1';
    document.body.appendChild(detail);
    await settle(detail, 20);
    expect(detail.shadowRoot?.querySelector('[data-decisions-button]')).toBeNull();
  });

  it('renders Decisions nav item, fetches limit=0 count, hides badge at 0, and updates live on decision-updated', async () => {
    setFeatureFlag(DECISIONS_FLAG, true);
    waitingOnYouCount = 3;

    const nav = await mountNav();
    const link = nav.shadowRoot?.querySelector<HTMLAnchorElement>(
      'a.nav-link[href="/projects/p-1/decisions"]'
    );
    expect(link).not.toBeNull();
    expect(decisionsUrls).toEqual(['/api/v1/projects/p-1/decisions?tab=pending&limit=0']);

    const badge = link?.querySelector('[data-nav-badge]');
    expect(badge?.textContent?.trim()).toBe('3');

    // Decision updated in another project is ignored
    stateManager.dispatchEvent(
      new CustomEvent('decision-updated', {
        detail: { data: { projectId: 'other-proj', messageId: 'm-other' } },
      })
    );
    await settle(nav, 150);
    expect(decisionsUrls).toHaveLength(1);

    // Decision updated in this project decrements count to 1
    waitingOnYouCount = 1;
    stateManager.dispatchEvent(
      new CustomEvent('decision-updated', {
        detail: { data: { projectId: 'p-1', messageId: 'm-1' } },
      })
    );
    await settle(nav, 150);
    expect(decisionsUrls).toHaveLength(2);
    expect(
      nav.shadowRoot
        ?.querySelector('a.nav-link[href="/projects/p-1/decisions"] [data-nav-badge]')
        ?.textContent?.trim()
    ).toBe('1');

    // DM decision-updated (no projectId) decrements count to 0 -> badge hidden
    waitingOnYouCount = 0;
    stateManager.dispatchEvent(
      new CustomEvent('decision-updated', {
        detail: { data: { messageId: 'm-dm' } },
      })
    );
    await settle(nav, 150);
    expect(decisionsUrls).toHaveLength(3);
    expect(
      nav.shadowRoot?.querySelector('a.nav-link[href="/projects/p-1/decisions"] [data-nav-badge]')
    ).toBeNull();
  });

  it('refreshes badge on chat-message-received for decision-prompt only, and ignores plain messages or other projects', async () => {
    setFeatureFlag(DECISIONS_FLAG, true);
    waitingOnYouCount = 1;

    const nav = await mountNav();
    expect(decisionsUrls).toHaveLength(1);
    expect(
      nav.shadowRoot
        ?.querySelector('a.nav-link[href="/projects/p-1/decisions"] [data-nav-badge]')
        ?.textContent?.trim()
    ).toBe('1');

    // Other project decision-prompt is ignored
    stateManager.dispatchEvent(
      new CustomEvent('chat-message-received', {
        detail: { data: { projectId: 'other-proj', type: 'decision-prompt' } },
      })
    );
    // Legacy choice-prompt in this project is ignored (S2 clean break)
    stateManager.dispatchEvent(
      new CustomEvent('chat-message-received', {
        detail: { data: { projectId: 'p-1', type: 'choice-prompt' } },
      })
    );
    // Plain chat message in this project is ignored
    stateManager.dispatchEvent(
      new CustomEvent('chat-message-received', {
        detail: { data: { projectId: 'p-1', type: 'message' } },
      })
    );
    await settle(nav, 150);
    expect(decisionsUrls).toHaveLength(1);

    // New decision-prompt in this project triggers debounced count refresh
    waitingOnYouCount = 4;
    stateManager.dispatchEvent(
      new CustomEvent('chat-message-received', {
        detail: { data: { projectId: 'p-1', type: 'decision-prompt' } },
      })
    );
    await settle(nav, 150);
    expect(decisionsUrls).toHaveLength(2);
    expect(
      nav.shadowRoot
        ?.querySelector('a.nav-link[href="/projects/p-1/decisions"] [data-nav-badge]')
        ?.textContent?.trim()
    ).toBe('4');
  });

  it('dynamically mounts and tears down Decisions nav item on FEATURE_FLAGS_CHANGED_EVENT', async () => {
    setFeatureFlag(DECISIONS_FLAG, false);
    waitingOnYouCount = 2;
    const nav = await mountNav();
    expect(nav.shadowRoot?.querySelector('a.nav-link[href="/projects/p-1/decisions"]')).toBeNull();
    expect(decisionsUrls).toEqual([]);

    // Enable web.decisions dynamically and verify item + badge appear
    window.__SCION_FEATURES__ = {
      [DECISIONS_FLAG]: true,
    };
    window.dispatchEvent(new Event(FEATURE_FLAGS_CHANGED_EVENT));
    await settle(nav, 30);

    const link = nav.shadowRoot?.querySelector('a.nav-link[href="/projects/p-1/decisions"]');
    expect(link).not.toBeNull();
    expect(decisionsUrls).toEqual(['/api/v1/projects/p-1/decisions?tab=pending&limit=0']);
    expect(link?.querySelector('[data-nav-badge]')?.textContent?.trim()).toBe('2');

    // Disable web.decisions dynamically -> item and badge disappear
    setFeatureFlag(DECISIONS_FLAG, false);
    await settle(nav, 20);
    expect(nav.shadowRoot?.querySelector('a.nav-link[href="/projects/p-1/decisions"]')).toBeNull();
  });
});

type ScionPageProjectDecisions = import('./project-decisions.js').ScionPageProjectDecisions;

function makeWaitingPrompt(rowId: string, promptMessageId: string, question: string) {
  return {
    promptMessageId,
    chatKey: 'topic:general',
    conversationId: 'c-1',
    conversationLabel: 'general',
    askerAgentId: 'a-1',
    askerAgentName: 'builder',
    createdAt: '2026-12-13T20:00:00Z',
    promptExists: true,
    waitingOnYou: true,
    decisions: [
      {
        rowId,
        key: rowId,
        version: 1,
        question,
        choices: [
          { id: 'yes', label: 'Yes' },
          { id: 'no', label: 'No' },
        ],
        status: 'pending',
        createdAt: '2026-12-13T20:00:00Z',
        askerAgentId: 'a-1',
        askerAgentName: 'builder',
      },
    ],
  };
}

describe('<scion-nav> and <scion-page-project-decisions> badge agreement', () => {
  let navBadgeFetches = 0;
  let serverWaitingCount = 8;
  let failMode: 'none' | '502' | 'network' = 'none';
  let serverPrompts = [
    makeWaitingPrompt('d-1', 'm-1', 'Ship v1?'),
    makeWaitingPrompt('d-2', 'm-2', 'Run migration?'),
  ];
  let serverFilteredCount: number | null = null;

  beforeAll(async () => {
    vi.stubGlobal('EventSource', FakeEventSource);
    await import('../shared/nav.js');
    await import('./project-decisions.js');
  });

  beforeEach(() => {
    navBadgeFetches = 0;
    serverWaitingCount = 8;
    failMode = 'none';
    serverFilteredCount = null;
    serverPrompts = [
      makeWaitingPrompt('d-1', 'm-1', 'Ship v1?'),
      makeWaitingPrompt('d-2', 'm-2', 'Run migration?'),
    ];
    resetHubProjectCapabilitiesCache();
    resetProjectNavContextForTests();
    delete window.__SCION_FEATURES__;
    resetServerFlagStateForTests();
    setFeatureFlag(DECISIONS_FLAG, true);
    window.history.replaceState({}, '', '/projects/p-1/decisions');

    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL): Promise<Response> => {
        const raw =
          typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
        const url = new URL(raw, 'http://localhost');
        if (url.pathname === '/api/v1/projects/p-1') {
          return jsonResponse({
            id: 'p-1',
            name: 'scion',
            slug: 'scion',
            _capabilities: { actions: ['read', 'update'] },
          });
        }
        if (url.pathname === '/api/v1/projects/p-1/decisions') {
          const isBadgeProbe = url.searchParams.get('limit') === '0';
          if (isBadgeProbe) {
            navBadgeFetches++;
            if (failMode === '502') {
              return Promise.resolve(new Response('Bad Gateway', { status: 502 }));
            }
            if (failMode === 'network') {
              return Promise.reject(new TypeError('Failed to fetch'));
            }
          }
          return jsonResponse({
            counts: { waitingOnYou: serverWaitingCount, waitingOnOthers: 0 },
            ...(serverFilteredCount !== null
              ? { filteredCounts: { waitingOnYou: serverFilteredCount, waitingOnOthers: 0 } }
              : {}),
            prompts: isBadgeProbe ? [] : serverPrompts,
            agents: [{ id: 'a-1', name: 'builder' }],
            answerers: [],
            conversations: [{ key: 'topic:general', label: 'general' }],
          });
        }
        return jsonResponse({}, 404);
      })
    );
  });

  afterEach(() => {
    document.body.innerHTML = '';
    resetProjectNavContextForTests();
    delete window.__SCION_FEATURES__;
    resetServerFlagStateForTests();
    window.history.replaceState({}, '', '/');
    vi.unstubAllGlobals();
    vi.stubGlobal('EventSource', FakeEventSource);
  });

  function navBadgeText(nav: ScionNav): string | null {
    return (
      nav.shadowRoot
        ?.querySelector('a.nav-link[href="/projects/p-1/decisions"] [data-nav-badge]')
        ?.textContent?.trim() ?? null
    );
  }

  function pageTabBadgeText(page: ScionPageProjectDecisions): string | null {
    return (
      page.shadowRoot
        ?.querySelector('sl-tab[data-tab="pending"] [data-waiting-badge]')
        ?.textContent?.trim() ?? null
    );
  }

  it('re-syncs the sidebar badge on SSE connected and agents-resync (poll-resync) so badge and page agree', async () => {
    serverWaitingCount = 8;
    const nav = document.createElement('scion-nav');
    nav.currentPath = '/projects/p-1';
    document.body.appendChild(nav);
    await vi.waitFor(() => {
      expect(navBadgeText(nav)).toBe('8');
    });

    // Hub restarts / SSE drops while 7 decisions are resolved elsewhere.
    serverWaitingCount = 1;
    serverPrompts = [makeWaitingPrompt('d-1', 'm-1', 'Ship v1?')];
    stateManager.dispatchEvent(new Event('connected'));
    await vi.waitFor(() => {
      expect(navBadgeText(nav)).toBe('1');
    });

    const page = document.createElement('scion-page-project-decisions');
    page.projectId = 'p-1';
    page.pageData = {
      title: 'Decisions',
      path: '/projects/p-1/decisions',
      user: { id: 'u-1', email: 'u@example.com', name: 'U', role: 'member' },
    };
    document.body.appendChild(page);
    await vi.waitFor(() => {
      expect(pageTabBadgeText(page)).toBe('1');
    });
    expect(navBadgeText(nav)).toBe(pageTabBadgeText(page));

    // Poll-resync (forwarded as agents-resync by stateManager) also force-refreshes the badge.
    serverWaitingCount = 2;
    stateManager.dispatchEvent(new Event('agents-resync'));
    await vi.waitFor(() => {
      expect(navBadgeText(nav)).toBe('2');
    });
  });

  it('invalidates cached count on HTTP 502 and network errors and recovers on next fetch to match the page', async () => {
    serverWaitingCount = 8;
    const nav = document.createElement('scion-nav');
    nav.currentPath = '/projects/p-1';
    document.body.appendChild(nav);
    await vi.waitFor(() => {
      expect(navBadgeText(nav)).toBe('8');
    });

    // HTTP 502 during a hub restart must NOT retain the stale 8 or leave decisionsLoaded=true.
    failMode = '502';
    const after502 = await ensureProjectNavDecisionsCount('p-1', true);
    await nav.updateComplete;
    expect(after502).toBe(0);
    expect(getProjectNavContext('p-1')?.decisionsLoaded).toBe(false);
    expect(navBadgeText(nav)).toBeNull();

    // Once the hub recovers, even a non-forced read fetches the live count (1) and matches the page.
    failMode = 'none';
    serverWaitingCount = 1;
    serverPrompts = [makeWaitingPrompt('d-1', 'm-1', 'Ship v1?')];
    const recovered = await ensureProjectNavDecisionsCount('p-1');
    await nav.updateComplete;
    expect(recovered).toBe(1);
    expect(navBadgeText(nav)).toBe('1');

    const page = document.createElement('scion-page-project-decisions');
    page.projectId = 'p-1';
    page.pageData = {
      title: 'Decisions',
      path: '/projects/p-1/decisions',
      user: { id: 'u-1', email: 'u@example.com', name: 'U', role: 'member' },
    };
    document.body.appendChild(page);
    await vi.waitFor(() => {
      expect(pageTabBadgeText(page)).toBe('1');
    });
    expect(navBadgeText(nav)).toBe(pageTabBadgeText(page));

    // Network error also invalidates the cache instead of keeping stale data.
    failMode = 'network';
    const afterNetErr = await ensureProjectNavDecisionsCount('p-1', true);
    await nav.updateComplete;
    expect(afterNetErr).toBe(0);
    expect(getProjectNavContext('p-1')?.decisionsLoaded).toBe(false);
    expect(navBadgeText(nav)).toBeNull();
  });

  it('pushes unfiltered Decisions page counts into nav cache and stays in sync after answering a decision on the page', async () => {
    // Load initial count of 8 in nav, then server count drops to 2 (with filteredCounts=1)
    // before the Decisions page mounts.
    serverWaitingCount = 8;
    const nav = document.createElement('scion-nav');
    nav.currentPath = '/projects/p-1/decisions';
    document.body.appendChild(nav);
    await vi.waitFor(() => {
      expect(navBadgeText(nav)).toBe('8');
    });

    serverWaitingCount = 2;
    serverFilteredCount = 1;
    window.history.replaceState({}, '', '/projects/p-1/decisions?tab=pending&q=ship');

    const page = document.createElement('scion-page-project-decisions');
    page.projectId = 'p-1';
    page.pageData = {
      title: 'Decisions',
      path: '/projects/p-1/decisions?tab=pending&q=ship',
      user: { id: 'u-1', email: 'u@example.com', name: 'U', role: 'member' },
    };
    document.body.appendChild(page);

    // Negative case: filteredCounts (1) must NOT overwrite the sidebar badge; unfiltered counts (2) must win.
    await vi.waitFor(() => {
      expect(navBadgeText(nav)).toBe('2');
      expect(pageTabBadgeText(page)).toBe('1 of 2');
    });

    // Answer decision d-1 on the Decisions page -> both page and sidebar badge drop to 1.
    serverWaitingCount = 1;
    serverFilteredCount = null;
    serverPrompts = [makeWaitingPrompt('d-2', 'm-2', 'Run migration?')];
    const card = page.shadowRoot?.querySelector('scion-chat-decisions');
    expect(card).not.toBeNull();
    card!.dispatchEvent(
      new CustomEvent('decision-answered', {
        bubbles: true,
        composed: true,
        detail: {
          messageId: 'm-1',
          decisions: [
            {
              ...makeWaitingPrompt('d-1', 'm-1', 'Ship v1?').decisions[0],
              status: 'decided',
              answers: [
                {
                  id: 'ans-1',
                  choiceId: 'yes',
                  choiceLabel: 'Yes',
                  provenance: 'direct',
                  outcome: 'answer',
                  userId: 'u-1',
                  createdAt: '2026-12-13T20:05:00Z',
                },
              ],
            },
          ],
        },
      })
    );

    await vi.waitFor(() => {
      expect(navBadgeText(nav)).toBe('1');
      expect(pageTabBadgeText(page)).toBe('1');
    });
  });

  it('revalidates the sidebar badge on within-project and cross-route navigation instead of serving cache indefinitely', async () => {
    serverWaitingCount = 8;
    const nav = document.createElement('scion-nav');
    nav.currentPath = '/projects/p-1';
    document.body.appendChild(nav);
    await vi.waitFor(() => {
      expect(navBadgeText(nav)).toBe('8');
    });
    expect(navBadgeFetches).toBe(1);

    // Count drops to 1 without any SSE event; navigating to another sub-route in the same project revalidates.
    serverWaitingCount = 1;
    nav.currentPath = '/projects/p-1/triggers';
    await vi.waitFor(() => {
      expect(navBadgeText(nav)).toBe('1');
    });
    expect(navBadgeFetches).toBe(2);

    // Leave the project and return after count changes to 3 -> revalidates instead of serving cached 1.
    nav.currentPath = '/projects';
    await nav.updateComplete;
    serverWaitingCount = 3;
    nav.currentPath = '/projects/p-1';
    await vi.waitFor(() => {
      expect(navBadgeText(nav)).toBe('3');
    });
    expect(navBadgeFetches).toBe(3);
  });
});
