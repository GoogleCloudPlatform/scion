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
 * Tests for two chat page navigation paths that have no server round-trip:
 *
 *  1. Clicking an @mention opens the DM with that member. The slug the
 *     composer inserts is not always the member's own slug — it can be a
 *     display name lowercased with dashes — so resolution has to fold both.
 *  2. Mobile swipe navigation between the rail / conversation / members
 *     panels, which must ignore vertical scrolling and desktop viewports.
 *
 * Most elements are created but never appended, so connectedCallback (and
 * its network calls) never runs. The few tests that do append a page rely
 * on the beforeAll below, which warms the lazily imported modules first.
 */

import {
  describe,
  it,
  expect,
  vi,
  beforeAll,
  beforeEach,
  afterEach,
  onTestFinished,
  type MockInstance,
} from 'vitest';
import { html, nothing, render, type TemplateResult } from 'lit';
import { apiFetch } from '../../client/api.js';
import { navigateTo, pushRoute, replaceRoute, stateManager } from '../../client/main.js';
import {
  rememberChatScrollAnchor,
  takeChatScrollAnchor,
} from '../shared/chat/chat-scroll-anchor.js';
import { PAGE_TITLE_EVENT } from '../../client/page-title.js';
import { chatDMsLoad, chatSpacesLoad } from '../../client/chat-list-cache.js';
import { chatUnread } from '../../client/chat-unread.js';
import { chatNotifications } from '../../client/chat-notifications.js';
import { FakeEventSource } from '../../client/__fixtures__/agent-store-harness.js';
import { stateManager as realStateManager } from '../../client/state.js';
import { RESUME_REFRESH_AFTER_MS } from '../../client/resume-refresh.js';
import { resetServerFlagStateForTests, setServerFlags } from '../../utils/feature-flags.js';

/* eslint-disable @typescript-eslint/no-explicit-any */

vi.mock('../../client/main.js', () => import('../../client/__fixtures__/main-stub.js'));

/**
 * Stop functions visibleInterval has handed out and nobody has called yet:
 * the page's live polls, whatever timers the helper uses underneath.
 */
const { livePolls } = vi.hoisted(() => ({ livePolls: new Set<() => void>() }));

vi.mock('../../client/visible-interval.js', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../../client/visible-interval.js')>();
  return {
    ...actual,
    visibleInterval: (...args: Parameters<typeof actual.visibleInterval>): (() => void) => {
      const stop = actual.visibleInterval(...args);
      const tracked = (): void => {
        livePolls.delete(tracked);
        stop();
      };
      livePolls.add(tracked);
      return tracked;
    },
  };
});

vi.mock('../../client/api.js', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../../client/api.js')>();
  return {
    ...actual,
    apiFetch: vi.fn(() => Promise.resolve(new Response('{}', { status: 200 }))),
  };
});

let ScionPageChat: any;
const createdPages: any[] = [];

// A connected page retains the agent store's hub list, which opens the
// store's feed; it never connects here.
beforeEach(() => {
  vi.stubGlobal('EventSource', FakeEventSource);
  // Page-wide shared list loads: one test's DM list must not answer the next.
  chatDMsLoad.reset();
  chatSpacesLoad.reset();
});

/**
 * Let a few macrotask turns of pending callbacks run. Use this only when
 * the work stays inside the test's own timers and promises. A fixed number
 * of turns cannot wait out a dynamic import or a mocked request, which may
 * take any number of turns under load. Wait on the outcome with vi.waitFor,
 * or on the work's own promise with trackAsyncCalls, instead.
 */
async function flush(): Promise<void> {
  for (let i = 0; i < 5; i++) await new Promise((r) => setTimeout(r, 0));
}

/**
 * Record the promises that the named async methods return, on this page
 * instance only. A test can then await the work a held request releases
 * before asserting that the work changed nothing.
 */
function trackAsyncCalls(
  page: unknown,
  ...names: string[]
): { call: (i: number) => Promise<void>; settled: () => Promise<void> } {
  const el = page as Record<string, unknown>;
  const calls: Promise<void>[] = [];
  for (const name of names) {
    const original = el[name];
    if (typeof original !== 'function') {
      throw new Error(`${name} is not a function on the chat page. Was it renamed or removed?`);
    }
    // Deliberately shadows the private method on this instance only.
    el[name] = function (this: unknown, ...args: unknown[]): Promise<void> {
      const result = (original as (...a: unknown[]) => Promise<void>).apply(this, args);
      calls.push(result);
      return result;
    };
  }
  return {
    call: (i: number): Promise<void> => {
      const result = calls[i];
      if (result === undefined)
        throw new Error(`no call #${i} of ${names.join(', ')} was recorded`);
      return result;
    },
    // Waits for every recorded call, including calls that the awaited ones
    // start. It throws when nothing was called, so the assertions after it
    // cannot pass vacuously.
    settled: async (): Promise<void> => {
      if (calls.length === 0) throw new Error(`${names.join(', ')} was never called`);
      let seen: number;
      do {
        seen = calls.length;
        await Promise.all(calls);
      } while (calls.length !== seen);
    },
  };
}

describe('chat mention roster stability', () => {
  it('reuses agent props until the member roster or project changes', () => {
    const page = createPage();
    page.v2Conversation = { projectId: 'p1' };
    page.v2Members = [{ id: 'a', kind: 'agent', name: 'Coder', email: '' }];
    const agents = page.getAgentsFromMembers();
    page.v2TypingUserIds = ['someone'];
    expect(page.getAgentsFromMembers()).toBe(agents);
    page.v2Conversation = { projectId: 'p2' };
    expect(page.getAgentsFromMembers()[0].projectId).toBe('p2');
    page.v2Members = [{ id: 'a', kind: 'agent', name: 'Renamed', email: '' }];
    expect(page.getAgentsFromMembers()[0].name).toBe('Renamed');
  });
});

/** A page instance with a signed-in user and a small member roster. */
function createPage(): any {
  const el = document.createElement('scion-page-chat') as any;
  el.pageData = { user: { id: 'user-me' } };
  el.v2AgentMembers = [
    { id: 'agent-1', kind: 'agent', displayName: 'Coder One', slug: 'coder-one' },
    { id: 'agent-2', kind: 'agent', displayName: 'Review Bot' },
  ];
  el.v2HumanMembers = [
    { id: 'user-1', kind: 'user', displayName: 'Ada Lovelace', email: 'ada@example.com' },
  ];
  createdPages.push(el);
  return el;
}

/**
 * A page instance parked on the conversation panel — the state mobile reaches
 * once a thread or DM has been opened. The panel default is the rail, so the
 * swipe tests that start mid-track have to say so explicitly.
 */
function createPageOnConversation(): any {
  const el = createPage();
  el.mobilePanel = 'center';
  return el;
}

/** Render a template on its own so header fragments can be queried. */
function renderToFragment(tpl: TemplateResult): HTMLElement {
  const host = document.createElement('div');
  render(tpl, host);
  return host;
}

/**
 * Answer the topic detail endpoint with a thread's metadata. Every other
 * request the route parse fires (members, agents) gets an empty object.
 */
function serveTopic(topic: { name?: string; defaultAgent?: string }): void {
  vi.mocked(apiFetch).mockImplementation((path: string) =>
    Promise.resolve(
      new Response(path.startsWith('/api/v1/chat/topics/') ? JSON.stringify(topic) : '{}', {
        status: 200,
      })
    )
  );
}

/** Fire a mention click at the page as the message component would. */
function clickMention(el: any, slug: string): void {
  el.handleMentionClick(new CustomEvent('mention-click', { detail: { slug } }));
}

/**
 * Drive one touch gesture through the page's swipe handlers. `path` is the
 * touch's composed path (what sits under the finger); the return value says
 * whether the page cancelled the move.
 */
function swipe(
  el: any,
  opts: { dx: number; dy?: number; durationMs?: number; path?: EventTarget[]; startX?: number }
): { moveCancelled: boolean } {
  const dy = opts.dy ?? 0;
  const start = opts.startX ?? 200;
  const now = Date.now();
  vi.setSystemTime(now);
  let moveCancelled = false;

  el.handleTouchStart({
    touches: [{ clientX: start, clientY: 100 }],
    composedPath: () => opts.path ?? [],
  });
  el.handleTouchMove({
    touches: [{ clientX: start + opts.dx, clientY: 100 + dy }],
    cancelable: true,
    preventDefault: () => {
      moveCancelled = true;
    },
  });
  vi.setSystemTime(now + (opts.durationMs ?? 100));
  el.handleTouchEnd({ changedTouches: [{ clientX: start + opts.dx, clientY: 100 + dy }] });
  return { moveCancelled };
}

/**
 * Drive a two-finger pinch through the page's swipe handlers. The first
 * finger lands alone (on `path`), the second lands `secondAfterMove` moves
 * later (0 = both land together), both move sideways by `dx`, then the
 * second lifts and the first keeps moving before it lifts too. Returns
 * whether any move from the second finger landing on was cancelled (before
 * that, it is still a one-finger drag).
 */
function pinch(
  el: any,
  opts: { dx: number; path?: EventTarget[]; secondAfterMove?: number }
): { moveCancelled: boolean } {
  const now = Date.now();
  vi.setSystemTime(now);
  let moveCancelled = false;
  let pinching = false;
  const path = () => opts.path ?? [];
  const finger = (x: number) => ({ clientX: x, clientY: 100 });
  const move = (touches: unknown[]) =>
    el.handleTouchMove({
      touches,
      cancelable: true,
      preventDefault: () => {
        if (pinching) moveCancelled = true;
      },
    });
  const together = (opts.secondAfterMove ?? 1) === 0;

  pinching = together;
  el.handleTouchStart({
    touches: together ? [finger(200), finger(260)] : [finger(200)],
    composedPath: path,
  });
  if (!together) {
    for (let i = 1; i <= (opts.secondAfterMove ?? 1); i++) {
      move([finger(200 + (opts.dx / 8) * i)]);
    }
    pinching = true;
    el.handleTouchStart({ touches: [finger(200), finger(260)], composedPath: path });
  }
  for (let i = 1; i <= 8; i++) {
    move([finger(200 + opts.dx * (i / 8)), finger(260 - opts.dx * (i / 8))]);
  }
  vi.setSystemTime(now + 100);
  // The second finger lifts; the first is still down and keeps moving.
  el.handleTouchEnd({ touches: [finger(200 + opts.dx)], changedTouches: [finger(260 - opts.dx)] });
  move([finger(200 + opts.dx * 2)]);
  el.handleTouchEnd({ touches: [], changedTouches: [finger(200 + opts.dx * 2)] });
  return { moveCancelled };
}

/** A sideways scroller 500px wider than its box, scrolled to `scrollLeft`. */
function wideScroller(scrollLeft: number): HTMLElement {
  const el = document.createElement('pre');
  el.style.overflowX = 'auto';
  Object.defineProperty(el, 'scrollWidth', { value: 800 });
  Object.defineProperty(el, 'clientWidth', { value: 300 });
  Object.defineProperty(el, 'scrollLeft', { value: scrollLeft });
  document.body.appendChild(el);
  return el;
}

beforeAll(async () => {
  const mod = await import('./chat.js');
  ScionPageChat = mod.ScionPageChat;
  expect(ScionPageChat).toBeDefined();
  // Mounting a page runs connectedCallback's unawaited initV2(), which
  // lazily imports chat-space-rail and chat-members (and through them
  // confirm-dialog, status-badge and agent-state-display). If a first-time
  // module load is still running when this file finishes, the worker
  // tears down with the import pending and Vitest reports an
  // EnvironmentTeardownError. Loading them here, awaited, warms the module
  // cache so the in-test imports resolve from it.
  await Promise.all([
    import('../shared/chat/chat-space-rail.js'),
    import('../shared/chat/chat-members.js'),
  ]);
});

afterEach(() => {
  // Most tests create pages without appending them, so disconnectedCallback
  // never runs. Cancel their coalesced-refresh and typing timers before
  // switching back to real timers so a leaked real setTimeout (e.g. from
  // _dmDotsRefresh) cannot fire inside a later fake-timer test and inject
  // a spurious /api/v1/chat/dms fetch.
  for (const el of createdPages.splice(0)) {
    el._railReload.cancel();
    el._dmDotsRefresh.cancel();
    el._railCatchUp.cancel();
    for (const refresh of el._canAttachRefresh.values()) refresh.cancel();
    el._canAttachRefresh.clear();
    for (const timer of el._typingTimers.values()) clearTimeout(timer);
    el._typingTimers.clear();
  }
  vi.useRealTimers();
  vi.restoreAllMocks();
});

describe('chat page — @mention click opens a DM', () => {
  it('resolves an agent by its slug', () => {
    const el = createPage();
    clickMention(el, 'coder-one');

    expect(el.v2Conversation).toMatchObject({
      isDM: true,
      peerId: 'agent-1',
      peerKind: 'agent',
      peerName: 'Coder One',
      conversationKey: 'dm:agent:agent-1:user:user-me',
    });
  });

  it('resolves an agent by its display name when it has no slug', () => {
    const el = createPage();
    clickMention(el, 'review-bot');

    expect(el.v2Conversation).toMatchObject({ peerId: 'agent-2', peerKind: 'agent' });
  });

  it('resolves a human by display name, email prefix, or full email', () => {
    const byName = createPage();
    clickMention(byName, 'ada-lovelace');
    expect(byName.v2Conversation).toMatchObject({ peerId: 'user-1', peerKind: 'user' });

    const byEmailPrefix = createPage();
    clickMention(byEmailPrefix, 'ada');
    expect(byEmailPrefix.v2Conversation).toMatchObject({ peerId: 'user-1', peerKind: 'user' });

    const byFullEmail = createPage();
    clickMention(byFullEmail, 'Ada@Example.com');
    expect(byFullEmail.v2Conversation).toMatchObject({
      peerId: 'user-1',
      peerKind: 'user',
      peerName: 'Ada Lovelace',
    });

    const noDisplayName = createPage();
    noDisplayName.v2HumanMembers = [
      { id: 'user-2', kind: 'user', displayName: '', email: 'grace@example.com' },
    ];
    clickMention(noDisplayName, 'grace@example.com');
    expect(noDisplayName.v2Conversation).toMatchObject({
      peerId: 'user-2',
      peerKind: 'user',
      peerName: 'grace@example.com',
    });
  });

  it('leaves the view alone for an unknown mention', () => {
    const el = createPage();
    clickMention(el, 'nobody');

    expect(el.v2Conversation).toBeNull();
  });

  it('brings the mobile view back to the conversation panel', () => {
    const el = createPage();
    el.mobilePanel = 'right';
    clickMention(el, 'coder-one');

    expect(el.mobilePanel).toBe('center');
  });
});

describe('chat page — mobile panel history', () => {
  /**
   * A page in the given layout that may write panel entries. Pages here are
   * never connected (see the file doc comment), so the route check that
   * gates history writes is stood in for, and `popstate` is relayed by hand.
   */
  function historyPage(mobile = true): any {
    const el = createPage();
    el.isMobileLayout = mobile;
    el.ownsPanelHistory = (): boolean => el.isMobileLayout;
    el.routeShowsCurrentUrl = (): boolean => true;
    const relay = (e: PopStateEvent): void => el._handlePopState(e);
    window.addEventListener('popstate', relay);
    relays.push(relay);
    return el;
  }
  const relays: Array<(e: PopStateEvent) => void> = [];
  let goSpy: MockInstance | null = null;
  const panelOf = (state: unknown): unknown =>
    (state as Record<string, { panel?: string }> | null)?.scionInPage?.panel;

  beforeEach(() => {
    window.history.replaceState({}, '', '/chat/alpha/topic-1');
    // Browsers traverse history asynchronously: `popstate` arrives in a later
    // task, not inside `history.go()` as happy-dom dispatches it.
    const go = window.history.go.bind(window.history);
    goSpy = vi.spyOn(window.history, 'go').mockImplementation((delta?: number) => {
      setTimeout(() => go(delta), 0);
    });
  });
  afterEach(() => {
    for (const relay of relays.splice(0)) window.removeEventListener('popstate', relay);
    goSpy?.mockRestore();
    goSpy = null;
    vi.mocked(pushRoute).mockClear();
  });

  it('Back goes from members to the conversation to the rail, and Forward redoes it', async () => {
    const el = historyPage();
    const start = window.history.length;

    el.goToPanel('center'); // a swipe from the rail
    el.goToPanel('right'); // the members button
    expect(window.history.length).toBe(start + 2);
    expect(panelOf(window.history.state)).toBe('right');

    window.history.back();
    await vi.waitFor(() => expect(el.mobilePanel).toBe('center'));
    window.history.back();
    await vi.waitFor(() => expect(el.mobilePanel).toBe('left'));
    // Popping never pushes: the entries are all still there to go forward to.
    expect(window.history.length).toBe(start + 2);
    expect(window.location.pathname).toBe('/chat/alpha/topic-1');

    window.history.forward();
    await vi.waitFor(() => expect(el.mobilePanel).toBe('center'));
    window.history.forward();
    await vi.waitFor(() => expect(el.mobilePanel).toBe('right'));
    expect(window.history.length).toBe(start + 2);
  });

  it("the app's own back controls step back through history instead of adding entries", async () => {
    const el = historyPage();
    el.goToPanel('center');
    el.goToPanel('right');
    const length = window.history.length;

    el.goToPanel('center'); // the members panel's back button
    // The panel follows the popstate.
    await vi.waitFor(() => expect(el.mobilePanel).toBe('center'));
    el.mobilePanel = 'center';
    swipe(el, { dx: 120 }); // a swipe back to the rail
    await vi.waitFor(() => expect(el.mobilePanel).toBe('left'));

    expect(window.history.length).toBe(length);
    expect(panelOf(window.history.state)).toBe('left');
  });

  it('a swipe and a tap landing together go back one panel, not two', async () => {
    const el = historyPage();
    el.goToPanel('center');
    el.goToPanel('right');
    const length = window.history.length;

    el.goToPanel('center'); // the back button
    el.goToPanel('center'); // tapped twice
    el.handleSwipeRight(); // and a swipe, before the first popstate

    expect(goSpy).toHaveBeenCalledTimes(1);
    expect(goSpy).toHaveBeenCalledWith(-1);
    await vi.waitFor(() => expect(el.mobilePanel).toBe('center'));
    // go() was called once, and its stub only defers the traversal by one
    // timer: no import or request is pending. A fixed flush is enough for
    // any further popstate that call queued to land.
    await flush();
    expect(el.mobilePanel).toBe('center');
    expect(window.history.length).toBe(length);
  });

  it('opening a thread from the rail puts the rail entry beneath it, on its URL', async () => {
    const el = historyPage();
    window.history.replaceState(
      { scionInPage: { panel: 'left', below: [] } },
      '',
      '/chat/alpha/topic-1'
    );
    const start = window.history.length;

    el.navigateToThread({
      conversationKey: 'topic-2',
      projectId: 'p-alpha',
      projectSlug: 'alpha',
      threadName: 'two',
    });

    expect(el.mobilePanel).toBe('center');
    expect(window.history.length).toBe(start + 1);
    expect(window.location.pathname).toBe('/chat/alpha/topic-2');
    expect(panelOf(window.history.state)).toBe('center');

    window.history.back();
    await vi.waitFor(() => expect(el.mobilePanel).toBe('left'));
    // Back slid to the rail without leaving the thread's URL.
    expect(window.location.pathname).toBe('/chat/alpha/topic-2');
    expect(el.v2Conversation.conversationKey).toBe('topic-2');
  });

  it('a rail reload on a space URL leaves the panel and its entry alone; another space opens on the rail', () => {
    const el = historyPage();
    // Pages here are never connected: stand in a rail for selectSpaceBySlug.
    const rail = { expandSpace: vi.fn() };
    Object.defineProperty(el, 'shadowRoot', {
      value: { querySelector: (sel: string) => (sel === 'scion-chat-space-rail' ? rail : null) },
    });
    el._slugToProjectId.set('alpha', 'p-alpha');
    el._slugToProjectId.set('beta', 'p-beta');
    window.history.replaceState({}, '', '/chat/alpha');

    el.parseV2Route(); // the space opens: the rail
    expect(el.mobilePanel).toBe('left');
    el.goToPanel('center'); // the user swipes to the (empty) conversation panel
    const length = window.history.length;

    el.parseV2Route(); // the rail reloads and re-parses the route
    // What updated() does with the panel the re-parse left.
    el._panelHistory.sync(el.mobilePanel);

    expect(el.mobilePanel).toBe('center');
    expect(window.history.state.scionInPage).toMatchObject({ panel: 'center', below: ['left'] });
    expect(window.history.length).toBe(length);
    expect(rail.expandSpace).toHaveBeenCalledTimes(2);

    // Another space still opens on the rail.
    window.history.replaceState(window.history.state, '', '/chat/beta');
    el.parseV2Route();
    expect(el.mobilePanel).toBe('left');
  });

  it('opening a thread by its legacy URL leaves the rail entry on its own URL', () => {
    const el = historyPage();
    window.history.replaceState(
      { scionInPage: { panel: 'left', below: [], run: 1 } },
      '',
      '/chat/alpha/topic-1'
    );
    const start = window.history.length;

    // No slug known: the page pushes the legacy URL and rewrites it later.
    el.navigateToThread({ conversationKey: 'topic-2', projectId: 'p-other', threadName: 'two' });

    expect(window.location.pathname).toBe('/chat/space/p-other/thread/topic-2');
    expect(window.history.length).toBe(start + 1);
    expect(window.history.state.scionInPage).toMatchObject({ panel: 'center', below: [] });
    window.history.back();
    // The entry beneath is still the rail on the URL it had.
    expect(window.location.pathname).toBe('/chat/alpha/topic-1');
    expect(window.history.state.scionInPage).toMatchObject({ panel: 'left', below: [] });
  });

  it('picking the open thread again adds no entry', () => {
    const el = historyPage();
    el.v2Conversation = { conversationKey: 'topic-1', projectId: 'p-alpha', isDM: false };
    el.mobilePanel = 'center';
    const start = window.history.length;
    vi.mocked(pushRoute).mockClear();

    el.navigateToThread({
      conversationKey: 'topic-1',
      projectId: 'p-alpha',
      projectSlug: 'alpha',
      threadName: 'one',
    });

    expect(pushRoute).not.toHaveBeenCalled();
    expect(window.history.length).toBe(start);
    expect(el.mobilePanel).toBe('center');
  });

  it('reopening the open DM from the members panel steps back instead of adding an entry', async () => {
    const el = historyPage();
    const dmKey = 'dm:agent:agent-1:user:user-me';
    window.history.replaceState({}, '', `/chat/dm/${encodeURIComponent(dmKey)}`);
    el.goToPanel('center');
    el.goToPanel('right');
    const length = window.history.length;
    vi.mocked(pushRoute).mockClear();

    el.openDM('agent-1', 'agent', 'Coder One');

    expect(pushRoute).not.toHaveBeenCalled();
    expect(goSpy).toHaveBeenCalledWith(-1);
    await vi.waitFor(() => expect(window.history.state.scionInPage.panel).toBe('center'));
    expect(el.mobilePanel).toBe('center');
    expect(window.history.length).toBe(length);
  });

  it('adds no entries for panel changes on desktop, and pushes thread URLs as before', () => {
    const el = historyPage(false);
    el.mobilePanel = 'center';
    const start = window.history.length;

    el.goToPanel('right');
    el.goToPanel('center');
    expect(window.history.length).toBe(start);
    expect(window.history.state).toEqual({});

    el.navigateToThread({
      conversationKey: 'topic-2',
      projectId: 'p-alpha',
      projectSlug: 'alpha',
      threadName: 'two',
    });
    expect(pushRoute).toHaveBeenLastCalledWith('/chat/alpha/topic-2');
    expect(window.history.length).toBe(start + 1);
  });

  it('a popstate on desktop leaves the panel alone', () => {
    const el = historyPage(false);
    el.mobilePanel = 'center';
    el._handlePopState(
      new PopStateEvent('popstate', { state: { scionInPage: { panel: 'left', below: [] } } })
    );
    expect(el.mobilePanel).toBe('center');
  });

  it('on desktop, Back onto panel entries left from the mobile layout leaves the URL in one press', async () => {
    window.history.replaceState({}, '', '/before');
    window.history.pushState({}, '', '/chat/alpha/topic-1');
    const el = historyPage();
    el.goToPanel('center');
    el.goToPanel('right');
    // The window widens (or the page is next used on a wide screen).
    el.isMobileLayout = false;
    el._panelHistory.observe();

    window.history.back();
    await vi.waitFor(() => expect(window.location.pathname).toBe('/before'));
    expect(goSpy).toHaveBeenLastCalledWith(-2);
  });

  it('a page created wide on top of panel entries skips them on Back too', async () => {
    window.history.replaceState({}, '', '/before');
    window.history.pushState({}, '', '/chat/alpha/topic-1');
    historyPage().goToPanel('center');
    // A reload or a return to the URL, now wide: the page starts on the entry.
    for (const relay of relays.splice(0)) window.removeEventListener('popstate', relay);
    const wide = historyPage(false);
    wide._panelHistory.observe();

    window.history.back();
    await vi.waitFor(() => expect(window.location.pathname).toBe('/before'));
  });

  it('back in the mobile layout, shows the panel the current entry records', () => {
    const el = historyPage(false);
    el.mobilePanel = 'center';
    window.history.replaceState(
      { scionInPage: { panel: 'right', below: ['left', 'center'] } },
      '',
      '/chat/alpha/topic-1'
    );

    el._handleMobileLayoutChange({ matches: true });

    expect(el.mobilePanel).toBe('right');
    // The entry keeps its record; nothing was pushed or rewritten.
    expect(window.history.state).toEqual({
      scionInPage: { panel: 'right', below: ['left', 'center'] },
    });
  });

  it('leaves a popstate on another URL to the router, without moving its own panel', () => {
    const el = historyPage();
    el.mobilePanel = 'center';
    el.routeShowsCurrentUrl = (): boolean => false;
    el._handlePopState(
      new PopStateEvent('popstate', { state: { scionInPage: { panel: 'right', below: [] } } })
    );
    expect(el.mobilePanel).toBe('center');
  });

  it("leaves a rightward swipe from the screen's left edge to the browser's back gesture", () => {
    vi.useFakeTimers();
    const el = historyPage();
    el.mobilePanel = 'center';
    const length = window.history.length;

    swipe(el, { dx: 150, startX: 10 });
    expect(el.mobilePanel).toBe('center');
    expect(goSpy).not.toHaveBeenCalled();
    expect(window.history.length).toBe(length);

    // Just inside the edge strip it is the app's swipe again.
    swipe(el, { dx: 150, startX: 30 });
    expect(el.mobilePanel).toBe('left');
    // A leftward swipe from the edge is not a back gesture.
    swipe(el, { dx: -150, startX: 10 });
    expect(el.mobilePanel).toBe('center');
  });

  it('a reloaded entry opens its conversation on the panel it recorded', () => {
    const el = createPage();
    el.isMobileLayout = true;
    el._slugToProjectId.set('alpha', 'p-alpha');
    el._restoredPanel = 'right';

    el.parseV2Route();

    expect(el.v2Conversation.conversationKey).toBe('topic-1');
    expect(el.mobilePanel).toBe('right');

    // Only the first time: a later open from the URL lands on the conversation.
    el.v2Conversation = null;
    el.parseV2Route();
    expect(el.mobilePanel).toBe('center');
  });

  it('a deep link with no recorded panel opens on the conversation', () => {
    const el = createPage();
    el.isMobileLayout = true;
    el._slugToProjectId.set('alpha', 'p-alpha');

    el.parseV2Route();

    expect(el.mobilePanel).toBe('center');
  });
});

describe('chat page — mobile panel default and header navigation', () => {
  it('starts on the space rail so a conversation can be picked', () => {
    expect(createPage().mobilePanel).toBe('left');
  });

  it('returns to the rail when the route clears the conversation', () => {
    const el = createPageOnConversation();
    el.v2Conversation = { conversationKey: 'topic-1', projectId: 'p1', isDM: false };
    window.history.replaceState({}, '', '/chat');

    el.parseV2Route();

    expect(el.v2Conversation).toBeNull();
    expect(el.mobilePanel).toBe('left');
  });

  it('leaves the panel alone when /chat is parsed again with nothing open', () => {
    // The rail reloads re-parse the route; a user on the (empty) centre
    // panel stays there instead of being pulled back to the rail.
    const el = createPageOnConversation();
    window.history.replaceState({}, '', '/chat');

    el.parseV2Route();

    expect(el.v2Conversation).toBeNull();
    expect(el.mobilePanel).toBe('center');
  });

  it('opens the conversation panel for a deep-linked DM', () => {
    const el = createPage();
    window.history.replaceState({}, '', '/chat/dm/dm:agent:agent-1:user:user-me');

    el.parseV2Route();

    expect(el.mobilePanel).toBe('center');
  });

  it('opens a DM linked by peer ID on the conversation panel', () => {
    const el = createPage();
    window.history.replaceState({}, '', '/chat/dm/agent-1');

    el.parseV2Route();

    expect(el.v2Conversation).toMatchObject({
      conversationKey: 'dm:agent:agent-1:user:user-me',
      peerId: 'agent-1',
    });
    expect(el.mobilePanel).toBe('center');
  });

  it('leaves the panel alone when a peer-ID DM route is re-parsed while that DM is open', () => {
    const el = createPage();
    window.history.replaceState({}, '', '/chat/dm/agent-1');
    el.parseV2Route();
    const opened = el.v2Conversation;
    // The user swipes back to the rail; the URL stays on the DM.
    el.mobilePanel = 'left';

    el.parseV2Route();

    expect(el.mobilePanel).toBe('left');
    expect(el.v2Conversation).toBe(opened);
  });

  it('corrects a peer-ID DM opened before the agents loaded, without moving the panel', () => {
    const el = createPage();
    el.v2AgentMembers = [];
    window.history.replaceState({}, '', '/chat/dm/agent-1');
    el.parseV2Route();
    // With no agents known yet, the peer is taken for a user.
    expect(el.v2Conversation.conversationKey).toBe('dm:user:agent-1:user:user-me');
    el.mobilePanel = 'left';

    // The agents arrive and the rail reload re-parses the same route.
    el.v2AgentMembers = [{ id: 'agent-1', kind: 'agent', displayName: 'Coder One' }];
    el.parseV2Route();

    expect(el.v2Conversation).toMatchObject({
      conversationKey: 'dm:agent:agent-1:user:user-me',
      peerId: 'agent-1',
      peerKind: 'agent',
    });
    expect(el.mobilePanel).toBe('left');
  });

  it('leaves the panel alone when a full-key DM route is re-parsed while that DM is open', () => {
    const el = createPage();
    window.history.replaceState({}, '', '/chat/dm/dm:agent:agent-1:user:user-me');
    el.parseV2Route();
    el.mobilePanel = 'left';

    el.parseV2Route();

    expect(el.mobilePanel).toBe('left');
  });

  it('rewrites a legacy thread URL in place without reopening the open thread', () => {
    const el = createPage();
    window.history.replaceState({}, '', '/chat/space/p1/thread/topic-1#msg-m1');
    el.parseV2Route();
    expect(el.mobilePanel).toBe('center');
    const opened = el.v2Conversation;
    el.mobilePanel = 'left';
    const historyLength = window.history.length;

    // The rail's first load makes the slug known and re-parses the route.
    el._slugToProjectId.set('alpha', 'p1');
    el._projectIdToSlug.set('p1', 'alpha');
    el.parseV2Route();

    expect(replaceRoute).toHaveBeenCalledWith('/chat/alpha/topic-1');
    expect(window.location.pathname).toBe('/chat/alpha/topic-1');
    expect(window.location.hash).toBe('#msg-m1');
    expect(window.history.length).toBe(historyLength);
    // Same thread, now carrying the slug the URL names.
    expect(el.v2Conversation).toEqual({ ...opened, projectSlug: 'alpha' });
    expect(el.mobilePanel).toBe('left');
  });

  it('rewrites a legacy space URL in place instead of pushing a redirect', () => {
    // A push would leave the legacy URL beneath the rail, and Back to it
    // would redirect forward again.
    const el = createPage();
    window.history.replaceState({}, '', '/chat/space/p1?x=1');
    el._slugToProjectId.set('alpha', 'p1');
    el._projectIdToSlug.set('p1', 'alpha');
    vi.mocked(navigateTo).mockClear();
    const selectSpace = vi.spyOn(el, 'selectSpaceBySlug').mockResolvedValue(undefined);
    const historyLength = window.history.length;

    el.parseV2Route();

    expect(replaceRoute).toHaveBeenCalledWith('/chat/alpha');
    expect(navigateTo).not.toHaveBeenCalled();
    expect(window.location.pathname).toBe('/chat/alpha');
    expect(window.location.search).toBe('?x=1');
    expect(window.history.length).toBe(historyLength);
    // The readable URL is then parsed on the same page: the space opens.
    expect(selectSpace).toHaveBeenCalledWith('alpha', 'p1');
  });

  it('re-titles the thread once the router has caught up with the rewrite', async () => {
    const el = createPage();
    window.history.replaceState({}, '', '/chat/space/p1/thread/topic-1');
    el.parseV2Route();
    el.v2Conversation = { ...el.v2Conversation, threadName: 'general' };
    const titles: string[][] = [];
    el.addEventListener(PAGE_TITLE_EVENT, (e: Event) =>
      titles.push((e as CustomEvent).detail.segments)
    );

    el._slugToProjectId.set('alpha', 'p1');
    el._projectIdToSlug.set('p1', 'alpha');
    el.parseV2Route();
    await Promise.resolve();
    await Promise.resolve();

    expect(titles.at(-1)).toEqual(['#general', 'Chat']);
  });

  it('renders a back button that returns to the rail', () => {
    const el = createPageOnConversation();
    const back = renderToFragment(el.renderMobileBackButton()).querySelector('.mobile-back');

    expect(back?.getAttribute('name')).toBe('chevron-left');
    back?.dispatchEvent(new Event('click'));
    expect(el.mobilePanel).toBe('left');
  });

  it('renders a members button that opens the members panel', () => {
    const el = createPageOnConversation();
    const members = renderToFragment(el.renderMembersButtons()).querySelector('.mobile-members');

    expect(members?.getAttribute('name')).toBe('people');
    members?.dispatchEvent(new Event('click'));
    expect(el.mobilePanel).toBe('right');
  });

  it('keeps the desktop members toggle separate from the mobile one', () => {
    const el = createPageOnConversation();
    el.v2MembersExpanded = true;
    const frag = renderToFragment(el.renderMembersButtons());

    frag.querySelector('.desktop-members sl-icon-button')?.dispatchEvent(new Event('click'));

    expect(el.v2MembersExpanded).toBe(false);
    // The desktop toggle must not move the mobile track.
    expect(el.mobilePanel).toBe('center');
  });

  it('gives the members panel a back button to the conversation', () => {
    const el = createPage();
    el.mobilePanel = 'right';
    const back = renderToFragment(el.renderMobileBackButton('center')).querySelector(
      '.mobile-back'
    );

    back?.dispatchEvent(new Event('click'));

    expect(el.mobilePanel).toBe('center');
  });
});

describe('chat page — deep-linked thread header', () => {
  /** Open /chat/<slug>/<threadId> with the slug already resolved. */
  function deepLinkToThread(el: any): void {
    el._slugToProjectId.set('chat-test', 'proj-1');
    window.history.replaceState({}, '', '/chat/chat-test/topic-1');
    el.parseV2Route();
  }

  it('renders the header before the thread name has resolved', () => {
    serveTopic({});
    const el = createPage();
    deepLinkToThread(el);
    expect(el.v2Conversation.threadName).toBe('');

    const header = renderToFragment(el.renderV2Conversation()).querySelector('.v2-thread-header');

    // No name yet, but the way out of the conversation must still be there.
    expect(header).not.toBeNull();
    expect(header?.querySelector('.mobile-back')).not.toBeNull();
  });

  it('fills the thread name in from the topic endpoint', async () => {
    serveTopic({ name: 'general', defaultAgent: 'coder-one' });
    const el = createPage();

    deepLinkToThread(el);

    await vi.waitFor(() => expect(el.v2Conversation.threadName).toBe('general'));
    expect(el.v2Conversation.defaultAgent).toBe('coder-one');
    const header = renderToFragment(el.renderV2Conversation()).querySelector('.v2-thread-header');
    expect(header?.textContent).toContain('general');
  });

  it('keeps a resolved name across a re-parse of the same route', async () => {
    serveTopic({ name: 'general' });
    const el = createPage();
    deepLinkToThread(el);
    await vi.waitFor(() => expect(el.v2Conversation.threadName).toBe('general'));

    // The rail finishing its load re-parses the route.
    el.parseV2Route();

    expect(el.v2Conversation.threadName).toBe('general');
  });

  it('renders the header for a DM whose peer has not resolved yet', () => {
    const el = createPage();
    window.history.replaceState({}, '', '/chat/dm/dm:agent:agent-9:user:user-me');

    el.parseV2Route();

    const header = renderToFragment(el.renderV2Conversation()).querySelector('.v2-thread-header');
    expect(header).not.toBeNull();
  });
});

describe('chat page — a DM opened from its URL', () => {
  const membersRequests = (projectId: string): number =>
    vi
      .mocked(apiFetch)
      .mock.calls.filter(
        ([path]) => path === `/api/v1/chat/spaces/${encodeURIComponent(projectId)}/members`
      ).length;

  const peerResolved = (detail: Record<string, string>): CustomEvent =>
    new CustomEvent('peer-agent-resolved', { detail });

  beforeEach(() => {
    vi.mocked(apiFetch).mockClear();
  });

  it("takes an agent DM's peer from its key, and its name and project from the members held", () => {
    const el = createPage();
    el.v2AgentMembers = [
      { id: 'agent-1', kind: 'agent', displayName: 'Coder One', projectId: 'p1' },
    ];
    window.history.replaceState({}, '', '/chat/dm/dm:agent:agent-1:user:user-me');

    el.parseV2Route();

    expect(el.v2Conversation).toMatchObject({
      conversationKey: 'dm:agent:agent-1:user:user-me',
      isDM: true,
      peerId: 'agent-1',
      peerKind: 'agent',
      peerName: 'Coder One',
      projectId: 'p1',
    });
    expect(membersRequests('p1')).toBe(1);
  });

  it("takes a user DM's peer from its key: the other participant", () => {
    const el = createPage();
    window.history.replaceState({}, '', '/chat/dm/dm:user:user-1:user:user-me');

    el.parseV2Route();

    expect(el.v2Conversation).toMatchObject({
      peerId: 'user-1',
      peerKind: 'user',
      peerName: 'Ada Lovelace',
      projectId: '',
    });
  });

  it('falls back to email on DM routes when a space human has an empty displayName', () => {
    const byKey = createPage();
    byKey.v2HumanMembers = [
      { id: 'user-2', kind: 'user', displayName: '', email: 'grace@example.com' },
    ];
    window.history.replaceState({}, '', '/chat/dm/dm:user:user-2:user:user-me');
    byKey.parseV2Route();
    expect(byKey.v2Conversation).toMatchObject({
      peerId: 'user-2',
      peerKind: 'user',
      peerName: 'grace@example.com',
    });

    const byId = createPage();
    byId.v2HumanMembers = [
      { id: 'user-2', kind: 'user', displayName: '', email: 'grace@example.com' },
    ];
    window.history.replaceState({}, '', '/chat/dm/user-2');
    byId.parseV2Route();
    expect(byId.v2Conversation).toMatchObject({
      peerId: 'user-2',
      peerKind: 'user',
      peerName: 'grace@example.com',
    });
  });

  it("names an unknown agent peer and loads its project's members from the thread's peer read", () => {
    const el = createPage();
    el.v2AgentMembers = [];
    window.history.replaceState({}, '', '/chat/dm/dm:agent:agent-9:user:user-me');
    el.parseV2Route();
    expect(el.v2Conversation).toMatchObject({
      peerId: 'agent-9',
      peerKind: 'agent',
      peerName: '',
      projectId: '',
    });
    expect(vi.mocked(apiFetch).mock.calls.some(([p]) => String(p).includes('/members'))).toBe(
      false
    );

    el.handlePeerAgentResolved(
      peerResolved({
        conversationKey: 'dm:agent:agent-9:user:user-me',
        agentId: 'agent-9',
        name: 'Nine',
        projectId: 'p9',
      })
    );

    expect(el.v2Conversation).toMatchObject({ peerName: 'Nine', projectId: 'p9' });
    expect(membersRequests('p9')).toBe(1);

    // A second report (a reload of the conversation) changes nothing more.
    el.handlePeerAgentResolved(
      peerResolved({
        conversationKey: 'dm:agent:agent-9:user:user-me',
        agentId: 'agent-9',
        name: 'Nine',
        projectId: 'p9',
      })
    );
    expect(membersRequests('p9')).toBe(1);
  });

  it("replaces a raw id the DM list gave as the name with the peer's name", () => {
    const el = createPage();
    el.v2AgentMembers = [];
    window.history.replaceState({}, '', '/chat/dm/dm:agent:agent-9:user:user-me');
    el.parseV2Route();
    // A DM list row with no name, slug or email names the peer by its id.
    el.v2Conversation = { ...el.v2Conversation, peerName: 'agent-9' };

    el.handlePeerAgentResolved(
      peerResolved({
        conversationKey: 'dm:agent:agent-9:user:user-me',
        agentId: 'agent-9',
        name: 'Nine',
        projectId: 'p9',
      })
    );

    expect(el.v2Conversation.peerName).toBe('Nine');
  });

  it('keeps a real name over the reported one', () => {
    const el = createPage();
    el.v2AgentMembers = [];
    window.history.replaceState({}, '', '/chat/dm/dm:agent:agent-9:user:user-me');
    el.parseV2Route();
    el.v2Conversation = { ...el.v2Conversation, peerName: 'Nine From List' };

    el.handlePeerAgentResolved(
      peerResolved({
        conversationKey: 'dm:agent:agent-9:user:user-me',
        agentId: 'agent-9',
        name: 'Nine',
        projectId: 'p9',
      })
    );

    expect(el.v2Conversation.peerName).toBe('Nine From List');
  });

  it('a DM that inherits a project keeps it and its members when the peer read lands', () => {
    const el = createPage();
    el.v2AgentMembers = [];
    el.v2Conversation = {
      conversationKey: 'topic-1',
      projectId: 'p1',
      projectSlug: 'alpha',
      threadName: 'general',
      defaultAgent: '',
      isDM: false,
      peerName: '',
      peerId: '',
      peerKind: 'user',
    };
    window.history.replaceState({}, '', '/chat/dm/dm:agent:agent-9:user:user-me');
    el.parseV2Route();
    expect(el.v2Conversation.projectId).toBe('p1');

    el.handlePeerAgentResolved(
      peerResolved({
        conversationKey: 'dm:agent:agent-9:user:user-me',
        agentId: 'agent-9',
        name: 'Nine',
        projectId: 'p9',
      })
    );

    expect(el.v2Conversation).toMatchObject({ peerName: 'Nine', projectId: 'p1' });
    expect(membersRequests('p9')).toBe(0);
  });

  it('ignores a peer read for a conversation no longer open', () => {
    const el = createPage();
    el.v2AgentMembers = [];
    window.history.replaceState({}, '', '/chat/dm/dm:agent:agent-9:user:user-me');
    el.parseV2Route();
    const open = el.v2Conversation;

    el.handlePeerAgentResolved(
      peerResolved({
        conversationKey: 'dm:agent:agent-8:user:user-me',
        agentId: 'agent-8',
        name: 'Eight',
        projectId: 'p8',
      })
    );

    expect(el.v2Conversation).toBe(open);
    expect(membersRequests('p8')).toBe(0);
  });
});

describe('chat page — project slugs from the rail', () => {
  it('re-renders when the rail makes a project slug known, for the DM project crumb', () => {
    const el = createPage();
    window.history.replaceState({}, '', '/chat/dm/dm:agent:agent-1:user:user-me');
    el.parseV2Route();
    const update = vi.spyOn(el, 'requestUpdate');
    const railLoaded = (): void =>
      el.handleRailLoaded(
        new CustomEvent('rail-loaded', {
          detail: {
            spaceIds: [],
            spaces: [{ projectId: 'p1', projectSlug: 'alpha', projectName: 'Alpha' }],
          },
        })
      );

    railLoaded();
    expect(update).toHaveBeenCalled();

    update.mockClear();
    railLoaded();
    expect(update).not.toHaveBeenCalled();
  });
});

describe('chat page — mobile swipe navigation', () => {
  afterEach(() => {
    // The scroller helpers attach their elements to measure them.
    document.body.replaceChildren();
  });

  // The element is never connected (see the file doc comment), so the
  // connectedCallback matchMedia listener that drives `isMobileLayout` in
  // real usage never runs — set it directly here, the same way `mobilePanel`
  // is set directly below, instead of mutating `window.innerWidth`.
  it('swipes right from the conversation to the rail, and back left', () => {
    vi.useFakeTimers();
    const el = createPageOnConversation();
    el.isMobileLayout = true;

    swipe(el, { dx: 120 });
    expect(el.mobilePanel).toBe('left');

    swipe(el, { dx: -120 });
    expect(el.mobilePanel).toBe('center');
  });

  it('swipes left from the conversation to the members panel, and back right', () => {
    vi.useFakeTimers();
    const el = createPageOnConversation();
    el.isMobileLayout = true;

    swipe(el, { dx: -120 });
    expect(el.mobilePanel).toBe('right');

    swipe(el, { dx: 120 });
    expect(el.mobilePanel).toBe('center');
  });

  it('does not run past the outermost panels', () => {
    vi.useFakeTimers();
    const el = createPage();
    el.isMobileLayout = true;
    el.mobilePanel = 'left';

    swipe(el, { dx: 120 });
    expect(el.mobilePanel).toBe('left');

    el.mobilePanel = 'right';
    swipe(el, { dx: -120 });
    expect(el.mobilePanel).toBe('right');
  });

  it('accepts a short fast flick but not a short slow drag', () => {
    vi.useFakeTimers();
    const flick = createPageOnConversation();
    flick.isMobileLayout = true;
    swipe(flick, { dx: 60, durationMs: 150 });
    expect(flick.mobilePanel).toBe('left');

    const slow = createPageOnConversation();
    slow.isMobileLayout = true;
    swipe(slow, { dx: 60, durationMs: 900 });
    expect(slow.mobilePanel).toBe('center');
  });

  it('ignores a mostly vertical drag — that is the message list scrolling', () => {
    vi.useFakeTimers();
    const el = createPageOnConversation();
    el.isMobileLayout = true;

    swipe(el, { dx: 120, dy: 200 });

    expect(el.mobilePanel).toBe('center');
  });

  it('leaves a drag to a sideways scroller that can still scroll that way', () => {
    vi.useFakeTimers();
    const el = createPageOnConversation();
    el.isMobileLayout = true;

    // At its start: a leftward drag scrolls it, and is not a swipe.
    const left = swipe(el, { dx: -120, path: [wideScroller(0)] });
    expect(el.mobilePanel).toBe('center');
    expect(left.moveCancelled, 'the scroller keeps the pan').toBe(false);

    // Part-way along: the same holds for a rightward drag.
    const right = swipe(el, { dx: 120, path: [wideScroller(200)] });
    expect(el.mobilePanel).toBe('center');
    expect(right.moveCancelled).toBe(false);
  });

  it('swipes panels from a sideways scroller already at its end, and keeps the pan from the browser', () => {
    vi.useFakeTimers();
    const el = createPageOnConversation();
    el.isMobileLayout = true;

    // At its start a rightward drag has nothing to scroll: it is a panel
    // swipe, and the move is cancelled so the browser cannot claim the pan
    // as a history swipe.
    const atStart = swipe(el, { dx: 120, path: [wideScroller(0)] });
    expect(el.mobilePanel).toBe('left');
    expect(atStart.moveCancelled).toBe(true);

    el.mobilePanel = 'center';
    const atEnd = swipe(el, { dx: -120, path: [wideScroller(500)] });
    expect(el.mobilePanel).toBe('right');
    expect(atEnd.moveCancelled).toBe(true);
  });

  it('never cancels a move with no sideways scroller under the touch', () => {
    vi.useFakeTimers();
    const el = createPageOnConversation();
    el.isMobileLayout = true;
    expect(swipe(el, { dx: 120 }).moveCancelled).toBe(false);
    expect(swipe(el, { dx: -120 }).moveCancelled).toBe(false);
  });

  it('leaves a pinch to the browser, even one starting on a scroller at its end', () => {
    vi.useFakeTimers();
    const el = createPageOnConversation();
    el.isMobileLayout = true;

    // The first finger lands alone on a code block at its start and moves
    // right (a move that would be cancelled for one finger), then a second
    // finger lands: the pinch must never be cancelled, nor swipe panels.
    expect(pinch(el, { dx: 120, path: [wideScroller(0)] }).moveCancelled).toBe(false);
    expect(el.mobilePanel).toBe('center');

    // Both fingers landing together, on a scroller at its end.
    expect(
      pinch(el, { dx: -120, path: [wideScroller(500)], secondAfterMove: 0 }).moveCancelled
    ).toBe(false);
    expect(el.mobilePanel).toBe('center');

    // Away from any scroller.
    expect(pinch(el, { dx: 120 }).moveCancelled).toBe(false);
    expect(el.mobilePanel).toBe('center');

    // The next one-finger gesture swipes again.
    expect(swipe(el, { dx: 120, path: [wideScroller(0)] }).moveCancelled).toBe(true);
    expect(el.mobilePanel).toBe('left');
  });

  it('never cancels a move on desktop viewports, even on a scroller at its end', () => {
    vi.useFakeTimers();
    const el = createPageOnConversation();
    el.isMobileLayout = false;
    expect(swipe(el, { dx: 120, path: [wideScroller(0)] }).moveCancelled).toBe(false);
    expect(swipe(el, { dx: -120, path: [wideScroller(500)] }).moveCancelled).toBe(false);
    expect(el.mobilePanel).toBe('center');
  });

  it('ignores swipes on desktop viewports', () => {
    vi.useFakeTimers();
    const el = createPageOnConversation();
    el.isMobileLayout = false;

    swipe(el, { dx: 200 });

    expect(el.mobilePanel).toBe('center');
  });

  it('ignores touches originating inside editable controls', () => {
    vi.useFakeTimers();

    const editableControls = (): HTMLElement[] => {
      const textarea = document.createElement('textarea');
      const textInput = document.createElement('input');
      textInput.type = 'text';
      const searchInput = document.createElement('input');
      searchInput.type = 'search';
      const editableDiv = document.createElement('div');
      editableDiv.setAttribute('contenteditable', 'true');
      const bareEditableDiv = document.createElement('div');
      bareEditableDiv.setAttribute('contenteditable', '');
      const slTextarea = document.createElement('sl-textarea');
      const slInput = document.createElement('sl-input');
      return [textarea, textInput, searchInput, editableDiv, bareEditableDiv, slTextarea, slInput];
    };

    for (const control of editableControls()) {
      for (const dx of [-200, 200]) {
        const el = createPageOnConversation();
        el.isMobileLayout = true;
        // Include a sideways scroller at its end in the path to verify that
        // handleTouchMove also returns immediately without cancelling.
        const scroller = dx < 0 ? wideScroller(500) : wideScroller(0);
        const res = swipe(el, { dx, durationMs: 600, path: [control, scroller] });
        expect(el.mobilePanel, `panel unchanged for ${control.tagName} (dx=${dx})`).toBe('center');
        expect(res.moveCancelled, `move not cancelled for ${control.tagName} (dx=${dx})`).toBe(
          false
        );
        expect(el._touchStartTime, `touch start unarmed for ${control.tagName} (dx=${dx})`).toBe(0);
      }
    }
  });

  it('still allows swipes starting on non-text inputs or contenteditable="false"', () => {
    vi.useFakeTimers();

    const checkbox = document.createElement('input');
    checkbox.type = 'checkbox';
    const button = document.createElement('input');
    button.type = 'button';
    const nonEditable = document.createElement('div');
    nonEditable.setAttribute('contenteditable', 'false');

    for (const target of [checkbox, button, nonEditable]) {
      const el = createPageOnConversation();
      el.isMobileLayout = true;
      swipe(el, { dx: -150, path: [target] });
      expect(el.mobilePanel, `panel swipes for ${target.tagName}`).toBe('right');
    }
  });

  it('clears active swipe and pinch state on touchcancel', () => {
    vi.useFakeTimers();
    const el = createPageOnConversation();
    el.isMobileLayout = true;

    const now = Date.now();
    vi.setSystemTime(now);
    el.handleTouchStart({
      touches: [{ clientX: 200, clientY: 100 }],
      composedPath: () => [wideScroller(0)],
    });
    el.handleTouchMove({
      touches: [{ clientX: 350, clientY: 100 }],
      cancelable: true,
      preventDefault: () => {},
    });
    expect(el._touchStartTime).toBeGreaterThan(0);
    expect(el._isSwiping).toBe(true);

    el.handleTouchCancel();
    expect(el._touchStartTime).toBe(0);
    expect(el._isSwiping).toBe(false);
    expect(el._touchMulti).toBe(false);
    expect(el._touchScrollRoom).toEqual({ rightward: false, leftward: false });

    // A stray touchend after touchcancel must not trigger a swipe.
    vi.setSystemTime(now + 100);
    el.handleTouchEnd({ changedTouches: [{ clientX: 350, clientY: 100 }] });
    expect(el.mobilePanel).toBe('center');

    // Also clears pinch state so the next single-finger gesture works.
    el.handleTouchStart({
      touches: [
        { clientX: 200, clientY: 100 },
        { clientX: 260, clientY: 100 },
      ],
      composedPath: () => [],
    });
    expect(el._touchMulti).toBe(true);
    el.handleTouchCancel();
    expect(el._touchMulti).toBe(false);

    swipe(el, { dx: -150 });
    expect(el.mobilePanel).toBe('right');
  });
});

describe('chat page — conversation-header avatar animation during mobile composer focus', () => {
  function createPageWithAgentAvatar(): any {
    const el = createPageOnConversation();
    el.hubAvatarMotionEnabled = true;
    el.v2AgentMembers = [
      {
        id: 'agent-1',
        kind: 'agent',
        displayName: 'Coder One',
        slug: 'coder-one',
        phase: 'running',
        activity: 'working',
        avatar: { family: 'pocket-bots', body: 'crab', finish: 'honey' },
      },
    ];
    el.v2Conversation = {
      isDM: true,
      peerId: 'agent-1',
      peerKind: 'agent',
      peerName: 'Coder One',
      projectId: 'proj-1',
      projectSlug: 'alpha',
      conversationKey: 'dm:agent:agent-1:user:user-me',
      threadName: '',
      defaultAgent: '',
      muted: false,
    };
    return el;
  }

  function focusComposer(el: any): void {
    const textarea = document.createElement('textarea');
    const slTextarea = document.createElement('sl-textarea');
    const composer = document.createElement('scion-chat-composer');
    el.handleContentFocusIn({
      composedPath: () => [textarea, slTextarea, composer],
    });
  }

  function blurComposer(el: any): void {
    el.handleContentFocusOut({ relatedTarget: null });
  }

  it('pauses header avatar animation on mobile composer focus, suppresses activity bursts, and resumes on blur', () => {
    const el = createPageWithAgentAvatar();
    el.isMobileLayout = true;
    el._isCoarsePointer = false;

    expect(el.conversationHeaderAvatarAnimated).toBe(true);
    expect(el.resolveConversationHero(el.v2Conversation)?.state).toBe('idle');

    focusComposer(el);
    expect(el.conversationHeaderAvatarAnimated).toBe(false);

    // An activity burst arriving while typing must not re-enable animations.
    el._headerBurstAgents = new Set(['agent-1']);
    expect(el.conversationHeaderAvatarAnimated).toBe(false);
    // Static mode maps working activity to static alert pose while animated=false.
    expect(el.resolveConversationHero(el.v2Conversation)?.state).toBe('active');

    blurComposer(el);
    expect(el.conversationHeaderAvatarAnimated).toBe(true);
  });

  it('pauses header avatar animation on coarse-pointer wide viewports (landscape phone / tablet)', () => {
    const el = createPageWithAgentAvatar();
    el.isMobileLayout = false;
    el._isCoarsePointer = true;

    expect(el.conversationHeaderAvatarAnimated).toBe(true);
    focusComposer(el);
    expect(el.conversationHeaderAvatarAnimated).toBe(false);
    blurComposer(el);
    expect(el.conversationHeaderAvatarAnimated).toBe(true);
  });

  it('keeps header avatar animation unchanged on desktop non-touch viewports', () => {
    const el = createPageWithAgentAvatar();
    el.isMobileLayout = false;
    el._isCoarsePointer = false;

    expect(el.conversationHeaderAvatarAnimated).toBe(true);
    focusComposer(el);
    expect(el.conversationHeaderAvatarAnimated).toBe(true);
    blurComposer(el);
    expect(el.conversationHeaderAvatarAnimated).toBe(true);
  });

  it('stays static when hubAvatarMotionEnabled is false', () => {
    const el = createPageWithAgentAvatar();
    el.isMobileLayout = true;
    el.hubAvatarMotionEnabled = false;

    expect(el.conversationHeaderAvatarAnimated).toBe(false);
    focusComposer(el);
    expect(el.conversationHeaderAvatarAnimated).toBe(false);
    blurComposer(el);
    expect(el.conversationHeaderAvatarAnimated).toBe(false);
  });
});

describe('chat page — DM mute toggle', () => {
  /** A page with an open DM conversation in the given muted state. */
  function pageOnDM(muted: boolean): any {
    const el = createPage();
    el.v2Conversation = {
      conversationKey: 'dm:user-me:user-1',
      projectId: 'proj-1',
      threadName: '',
      peerName: 'Ada Lovelace',
      peerId: 'user-1',
      peerKind: 'user',
      isDM: true,
      muted,
    };
    return el;
  }

  it('PUTs the mute endpoint for the open DM and flips the local state', async () => {
    const el = pageOnDM(false);
    vi.mocked(apiFetch).mockResolvedValue(
      new Response(JSON.stringify({ muted: true }), { status: 200 })
    );

    await el.toggleDMMute();

    expect(apiFetch).toHaveBeenCalledWith(
      '/api/v1/chat/conversations/dm%3Auser-me%3Auser-1/mute',
      expect.objectContaining({ method: 'PUT', body: JSON.stringify({ muted: true }) })
    );
    expect(el.v2Conversation.muted).toBe(true);
  });

  it('unmutes a muted DM', async () => {
    const el = pageOnDM(true);
    vi.mocked(apiFetch).mockResolvedValue(
      new Response(JSON.stringify({ muted: false }), { status: 200 })
    );

    await el.toggleDMMute();

    expect(apiFetch).toHaveBeenCalledWith(
      expect.stringContaining('/mute'),
      expect.objectContaining({ body: JSON.stringify({ muted: false }) })
    );
    expect(el.v2Conversation.muted).toBe(false);
  });

  it('rolls back when the server refuses', async () => {
    const el = pageOnDM(false);
    vi.mocked(apiFetch).mockResolvedValue(new Response('{}', { status: 403 }));

    await el.toggleDMMute();

    expect(el.v2Conversation.muted).toBe(false);
  });

  it('refreshes the unread count and popup info after a saved DM mute', async () => {
    const invalidate = vi.spyOn(chatNotifications, 'invalidateConversationInfo');
    const refresh = vi.spyOn(chatUnread, 'scheduleRefresh').mockImplementation(() => {});
    const el = pageOnDM(false);
    vi.mocked(apiFetch).mockResolvedValue(
      new Response(JSON.stringify({ muted: true }), { status: 200 })
    );

    await el.toggleDMMute();

    expect(invalidate).toHaveBeenCalledOnce();
    expect(refresh).toHaveBeenCalledOnce();
    invalidate.mockRestore();
    refresh.mockRestore();
  });

  it('refreshes neither when the server refuses the DM mute', async () => {
    const invalidate = vi.spyOn(chatNotifications, 'invalidateConversationInfo');
    const refresh = vi.spyOn(chatUnread, 'scheduleRefresh').mockImplementation(() => {});
    const el = pageOnDM(false);
    vi.mocked(apiFetch).mockResolvedValue(new Response('{}', { status: 403 }));

    await el.toggleDMMute();

    expect(invalidate).not.toHaveBeenCalled();
    expect(refresh).not.toHaveBeenCalled();
    invalidate.mockRestore();
    refresh.mockRestore();
  });

  it('does not reconcile onto a DM the user switched to mid-request', async () => {
    const el = pageOnDM(false);
    // The server disagrees with the optimistic value, so the success path wants
    // to write back — but by the time it resolves the user is reading another DM.
    vi.mocked(apiFetch).mockImplementation(() => {
      el.v2Conversation = { ...el.v2Conversation, conversationKey: 'dm:user-me:user-2' };
      return Promise.resolve(new Response(JSON.stringify({ muted: false }), { status: 200 }));
    });

    await el.toggleDMMute();

    expect(el.v2Conversation.conversationKey).toBe('dm:user-me:user-2');
    expect(el.v2Conversation.muted).toBe(true);
  });

  it('renders the mute action with bell-slash only while muted', () => {
    const quietPage = pageOnDM(true);
    const quietMute = quietPage
      .headerMoreActions(quietPage.v2Conversation)
      .find((a: { id: string }) => a.id === 'mute');
    expect(quietMute?.icon).toBe('bell-slash');
    expect(quietMute?.label).toBe('Unmute conversation');

    const loudPage = pageOnDM(false);
    const loudMute = loudPage
      .headerMoreActions(loudPage.v2Conversation)
      .find((a: { id: string }) => a.id === 'mute');
    expect(loudMute?.icon).toBe('bell');
    expect(loudMute?.label).toBe('Mute conversation');
  });
});

describe('chat page — muted DMs raise no unread dot', () => {
  it('ignores an older unread response after a newer refresh clears the dot', async () => {
    const el = createPage();
    el.v2UnreadFromIds = ['agent-1', 'agent-2'];
    let resolveOld!: (response: Response) => void;
    vi.mocked(apiFetch)
      .mockImplementationOnce(
        () =>
          new Promise<Response>((resolve) => {
            resolveOld = resolve;
          })
      )
      .mockResolvedValueOnce(
        new Response(
          JSON.stringify({
            dms: [
              { peerId: 'agent-1', hasUnread: false },
              { peerId: 'agent-2', hasUnread: true },
            ],
          })
        )
      );
    const oldRequest = el.loadUnreadDMPeers();
    await el.loadUnreadDMPeers();
    expect(el.v2UnreadFromIds).toEqual(['agent-2']);
    resolveOld(
      new Response(
        JSON.stringify({
          dms: [
            { peerId: 'agent-1', hasUnread: true },
            { peerId: 'agent-2', hasUnread: true },
          ],
        })
      )
    );
    await oldRequest;
    expect(el.v2UnreadFromIds).toEqual(['agent-2']);
  });

  it.each(['dm:agent:agent-1:user:user-me', 'dm:user:user-me:agent:agent-1'])(
    'clears the acknowledged peer, not the selected conversation (%s)',
    (key) => {
      const el = createPage();
      el.v2UnreadFromIds = ['agent-1', 'agent-2'];
      el.v2Conversation = { peerId: 'agent-2' };
      const refresh = vi.spyOn(el, 'loadUnreadDMPeers').mockResolvedValue(undefined);
      el._handleReadStateUpdated(
        new CustomEvent('read-state-updated', {
          detail: { conversationKey: key },
        })
      );
      expect(el.v2UnreadFromIds).toEqual(['agent-2']);
      expect(refresh).toHaveBeenCalledOnce();
    }
  );

  it.each(['dm:agent:agent-1:user:user-me', 'thread-1'])(
    'asks the unread conversation count again after a read is saved (%s)',
    (key) => {
      const el = createPage();
      vi.spyOn(el, 'loadUnreadDMPeers').mockResolvedValue(undefined);
      const refresh = vi.spyOn(chatUnread, 'scheduleRefresh').mockImplementation(() => {});
      el._handleReadStateUpdated(
        new CustomEvent('read-state-updated', { detail: { conversationKey: key } })
      );
      expect(refresh).toHaveBeenCalledOnce();
      refresh.mockRestore();
    }
  );

  /** Answer GET /api/v1/chat/dms with the given entries. */
  function serveDMs(dms: Array<Record<string, unknown>>): void {
    vi.mocked(apiFetch).mockImplementation((url: string) => {
      if (url.startsWith('/api/v1/chat/dms')) {
        return Promise.resolve(new Response(JSON.stringify({ dms }), { status: 200 }));
      }
      return Promise.resolve(new Response('{}', { status: 200 }));
    });
  }

  it('leaves a muted DM out of the unread peers', async () => {
    const el = createPage();
    serveDMs([
      { peerId: 'user-1', hasUnread: true, muted: true },
      { peerId: 'user-2', hasUnread: true, muted: false },
    ]);

    await el.loadUnreadDMPeers();

    expect(el.v2UnreadFromIds).toEqual(['user-2']);
  });

  it('keeps unmuted unread DMs when muted is absent from the payload', async () => {
    const el = createPage();
    serveDMs([{ peerId: 'user-1', hasUnread: true }]);

    await el.loadUnreadDMPeers();

    expect(el.v2UnreadFromIds).toEqual(['user-1']);
  });

  it('drops every dot when the only unread DMs are muted', async () => {
    const el = createPage();
    el.v2UnreadFromIds = ['user-1'];
    serveDMs([{ peerId: 'user-1', hasUnread: true, muted: true }]);

    await el.loadUnreadDMPeers();

    expect(el.v2UnreadFromIds).toEqual([]);
  });
});

/**
 * Page-level coverage for mark-unread's SSE unread gate, mute check, and
 * same-tab suppression. These tests exercise `_handleOwnReadStateSSE`,
 * `handleMemberMarkedUnread` and `_handleConversationMarkedUnread` directly,
 * stubbing the rail/thread elements `shadowRoot.querySelector` would
 * otherwise find, rather than mounting the full page (which would fire its
 * own network calls).
 */
describe('chat page — mark-unread page-level handling', () => {
  /** A page with an open DM conversation with the given peer. */
  function pageOnDM(peerId: string, conversationKey: string): any {
    const el = createPage();
    el.v2Conversation = {
      conversationKey,
      projectId: 'proj-1',
      threadName: '',
      peerName: 'Peer',
      peerId,
      peerKind: 'user',
      isDM: true,
    };
    return el;
  }

  /**
   * These pages are never appended to the document (by this file's own
   * design — see the file header — so connectedCallback's network calls
   * never fire), which means Lit never creates a real shadowRoot to query.
   * Replace the accessor with a fake one backed by a selector→element map, so
   * more than one stub (rail and thread) can coexist on the same page — a
   * single-selector version would silently resolve every other selector to
   * null, letting a test assert less than its title claims.
   */
  function stubShadowRoot(el: any, found: Record<string, unknown>): void {
    const fakeShadowRoot = { querySelector: (sel: string) => found[sel] ?? null };
    Object.defineProperty(el, 'shadowRoot', { value: fakeShadowRoot, configurable: true });
  }

  /** Stub the open thread element so suppressOpenThreadAutoAdvance has something to call. */
  function stubThread(el: any): { suppressAutoAdvance: ReturnType<typeof vi.fn> } {
    const thread = { suppressAutoAdvance: vi.fn() };
    stubShadowRoot(el, { 'scion-chat-thread': thread });
    return thread;
  }

  /** Stub the rail element so markThreadUnread calls are observable. */
  function stubRail(el: any): { markThreadUnread: ReturnType<typeof vi.fn> } {
    const rail = { markThreadUnread: vi.fn() };
    stubShadowRoot(el, { 'scion-chat-space-rail': rail });
    return rail;
  }

  /**
   * Stub both the rail and the open thread on the same page — needed for the
   * topic branch of _handleOwnReadStateSSE, which looks up both: the rail to
   * mark the thread unread, and (if it is the open conversation) the thread
   * to suppress its auto-advance.
   */
  function stubRailAndThread(el: any): {
    rail: { markThreadUnread: ReturnType<typeof vi.fn> };
    thread: { suppressAutoAdvance: ReturnType<typeof vi.fn> };
  } {
    const rail = { markThreadUnread: vi.fn() };
    const thread = { suppressAutoAdvance: vi.fn() };
    stubShadowRoot(el, { 'scion-chat-space-rail': rail, 'scion-chat-thread': thread });
    return { rail, thread };
  }

  describe('_handleOwnReadStateSSE unread gate', () => {
    it('a self event without unread:true adds no dot and does not mark the rail thread unread', () => {
      const el = createPage();
      el.v2UnreadFromIds = [];
      const rail = stubRail(el);

      el._handleOwnReadStateSSE(
        new CustomEvent('chat-read-state-updated', {
          detail: { data: { conversationKey: 'topic-1', userId: 'user-me', messageId: 'm1' } },
        })
      );

      expect(el.v2UnreadFromIds).toEqual([]);
      expect(rail.markThreadUnread).not.toHaveBeenCalled();
    });

    it('a self event with unread:true for a topic marks the rail thread unread and suppresses the open thread', () => {
      const el = createPage();
      el.v2Conversation = { conversationKey: 'topic-1' };
      const { rail, thread } = stubRailAndThread(el);

      el._handleOwnReadStateSSE(
        new CustomEvent('chat-read-state-updated', {
          detail: {
            data: { conversationKey: 'topic-1', userId: 'user-me', messageId: '', unread: true },
          },
        })
      );

      expect(rail.markThreadUnread).toHaveBeenCalledWith('topic-1');
      expect(thread.suppressAutoAdvance).toHaveBeenCalledTimes(1);
    });

    it('a self event with unread:true for a DM updates the dot, hasUnread, and suppresses if open', () => {
      const dmKey = 'dm:user:user-me:user:user-1';
      const el = pageOnDM('user-1', dmKey);
      el.v2DMInfoByPeerId = { 'user-1': { key: dmKey, muted: false, hasUnread: false } };
      const thread = stubThread(el);

      el._handleOwnReadStateSSE(
        new CustomEvent('chat-read-state-updated', {
          detail: {
            data: { conversationKey: dmKey, userId: 'user-me', messageId: '', unread: true },
          },
        })
      );

      expect(el.v2UnreadFromIds).toEqual(['user-1']);
      expect(el.v2DMInfoByPeerId['user-1'].hasUnread).toBe(true);
      expect(thread.suppressAutoAdvance).toHaveBeenCalledTimes(1);
    });
  });

  describe('applyDMMarkedUnread mute check and hasUnread state', () => {
    it('a muted peer gets no dot, but hasUnread flips so the members item hides', () => {
      const el = createPage();
      el.v2DMInfoByPeerId = {
        'user-1': { key: 'dm:user:user-me:user:user-1', muted: true, hasUnread: false },
      };
      el.v2UnreadFromIds = [];

      el.handleMemberMarkedUnread(
        new CustomEvent('member-marked-unread', { detail: { peerId: 'user-1' } })
      );

      expect(el.v2UnreadFromIds).toEqual([]);
      expect(el.v2DMInfoByPeerId['user-1'].hasUnread).toBe(true);
    });

    it('an unmuted peer gets a dot, and hasUnread flips so the members item hides', () => {
      const el = createPage();
      el.v2DMInfoByPeerId = {
        'user-1': { key: 'dm:user:user-me:user:user-1', muted: false, hasUnread: false },
      };
      el.v2UnreadFromIds = [];

      el.handleMemberMarkedUnread(
        new CustomEvent('member-marked-unread', { detail: { peerId: 'user-1' } })
      );

      expect(el.v2UnreadFromIds).toEqual(['user-1']);
      expect(el.v2DMInfoByPeerId['user-1'].hasUnread).toBe(true);
    });

    it('leaves the info map alone for a peer with no existing entry', () => {
      const el = createPage();
      el.v2DMInfoByPeerId = {};
      el.v2UnreadFromIds = [];

      el.handleMemberMarkedUnread(
        new CustomEvent('member-marked-unread', { detail: { peerId: 'user-1' } })
      );

      expect(el.v2DMInfoByPeerId).toEqual({});
      // No mute info to check against, so the dot still goes on — a peer
      // loadUnreadDMPeers hasn't captured yet is self-correcting on the next load.
      expect(el.v2UnreadFromIds).toEqual(['user-1']);
    });

    // Pins the `v2UnreadFromIds.includes(peerId)` duplicate guard. Not
    // user-visible (a Set-like list either way), but cheap to pin: the local
    // click and the SSE echo of the same mark-unread both call this, and a
    // duplicate id would be a real (if harmless) bug.
    it('does not duplicate the dot when applied twice for the same peer', () => {
      const el = createPage();
      el.v2DMInfoByPeerId = {
        'user-1': { key: 'dm:user:user-me:user:user-1', muted: false, hasUnread: false },
      };
      el.v2UnreadFromIds = [];

      el.handleMemberMarkedUnread(
        new CustomEvent('member-marked-unread', { detail: { peerId: 'user-1' } })
      );
      el.handleMemberMarkedUnread(
        new CustomEvent('member-marked-unread', { detail: { peerId: 'user-1' } })
      );

      expect(el.v2UnreadFromIds).toEqual(['user-1']);
    });
  });

  describe('same-tab suppression calls', () => {
    it('member-marked-unread for the open conversation suppresses its auto-advance', () => {
      const dmKey = 'dm:user:user-me:user:user-1';
      const el = pageOnDM('user-1', dmKey);
      const thread = stubThread(el);

      el.handleMemberMarkedUnread(
        new CustomEvent('member-marked-unread', {
          detail: { peerId: 'user-1', conversationKey: dmKey },
        })
      );

      expect(thread.suppressAutoAdvance).toHaveBeenCalledTimes(1);
    });

    it('member-marked-unread for a DM that is not open does not suppress', () => {
      const el = pageOnDM('user-1', 'dm:user:user-me:user:user-1');
      const thread = stubThread(el);

      el.handleMemberMarkedUnread(
        new CustomEvent('member-marked-unread', {
          detail: { peerId: 'user-2', conversationKey: 'dm:user:user-me:user:user-2' },
        })
      );

      expect(thread.suppressAutoAdvance).not.toHaveBeenCalled();
    });

    it('conversation-marked-unread for the open conversation suppresses its auto-advance', () => {
      const el = createPage();
      el.v2Conversation = { conversationKey: 'topic-1' };
      const thread = stubThread(el);

      el._handleConversationMarkedUnread(
        new CustomEvent('conversation-marked-unread', { detail: { conversationKey: 'topic-1' } })
      );

      expect(thread.suppressAutoAdvance).toHaveBeenCalledTimes(1);
    });

    it('conversation-marked-unread for a different conversation does not suppress', () => {
      const el = createPage();
      el.v2Conversation = { conversationKey: 'topic-1' };
      const thread = stubThread(el);

      el._handleConversationMarkedUnread(
        new CustomEvent('conversation-marked-unread', { detail: { conversationKey: 'topic-2' } })
      );

      expect(thread.suppressAutoAdvance).not.toHaveBeenCalled();
    });
  });
});

describe('chat page — promote DM dialog', () => {
  function pageOnAgentDM(): any {
    const el = createPage();
    el.v2Conversation = {
      conversationKey: 'dm:agent:agent-1:user:user-me',
      projectId: 'proj-1',
      projectSlug: '',
      threadName: '',
      peerName: 'Coder One',
      peerId: 'agent-1',
      peerKind: 'agent',
      isDM: true,
    };
    el.promoteDialogOpen = true;
    el.promoteThreadName = 'coder-one';
    return el;
  }

  it('looks up the project slug when the DM does not carry one', () => {
    const el = pageOnAgentDM();
    el._projectIdToSlug.set('proj-1', 'chat-test');

    const dialog = renderToFragment(el.renderPromoteDialog());
    const projectName = dialog.querySelectorAll('strong')[1];

    expect(projectName?.textContent).toBe('chat-test');
  });

  it('uses a readable fallback when the project slug is unavailable', () => {
    const el = pageOnAgentDM();

    const dialog = renderToFragment(el.renderPromoteDialog());
    const projectName = dialog.querySelectorAll('strong')[1];

    expect(projectName?.textContent).toBe('this project');
  });

  it('shows the nested backend error message instead of coercing the error object', async () => {
    const el = pageOnAgentDM();
    const showPromoteToast = vi.spyOn(el, 'showPromoteToast').mockImplementation(() => undefined);
    vi.mocked(apiFetch).mockResolvedValue(
      new Response(
        JSON.stringify({ error: { code: 'PROMOTION_FAILED', message: 'Promotion unavailable' } }),
        { status: 422 }
      )
    );

    await el.executePromote();

    expect(showPromoteToast).toHaveBeenCalledWith('Promotion unavailable', 'danger');
  });

  it('shows a string backend error message', async () => {
    const el = pageOnAgentDM();
    const showPromoteToast = vi.spyOn(el, 'showPromoteToast').mockImplementation(() => undefined);
    vi.mocked(apiFetch).mockResolvedValue(
      new Response(JSON.stringify({ error: 'Promotion unavailable' }), { status: 422 })
    );

    await el.executePromote();

    expect(showPromoteToast).toHaveBeenCalledWith('Promotion unavailable', 'danger');
  });

  it('uses the nested backend error code for conflict guidance', async () => {
    const el = pageOnAgentDM();
    const showPromoteToast = vi.spyOn(el, 'showPromoteToast').mockImplementation(() => undefined);
    vi.mocked(apiFetch).mockResolvedValue(
      new Response(
        JSON.stringify({
          error: { code: 'IN_FLIGHT_MESSAGES', message: 'agent has pending replies' },
        }),
        { status: 409 }
      )
    );

    await el.executePromote();

    expect(showPromoteToast).toHaveBeenCalledWith(
      'Agent is still responding. Try again in a few seconds.',
      'warning'
    );
  });
});

describe('chat page — promote toast', () => {
  let toast: ReturnType<typeof vi.fn>;

  beforeEach(() => {
    toast = vi.fn(() => Promise.resolve());
    (HTMLElement.prototype as any).toast = toast;
  });

  afterEach(() => {
    delete (HTMLElement.prototype as any).toast;
    document.body.querySelectorAll('sl-alert').forEach((a) => a.remove());
  });

  function lastAlert(): HTMLElement {
    const alerts = document.body.querySelectorAll('sl-alert');
    return alerts[alerts.length - 1] as HTMLElement;
  }

  it('renders markup in the message as literal text', () => {
    const el = createPage();
    const message = 'Topic <b>bold</b> <img src=x onerror="alert(1)">';

    el.showPromoteToast(message, 'danger');

    const alert = lastAlert();
    expect(alert.textContent).toBe(message);
    expect(alert.children).toHaveLength(1);
    expect(alert.children[0]?.tagName.toLowerCase()).toBe('sl-icon');
    expect(alert.querySelector('b, img')).toBeNull();
    expect(alert.children[0]?.getAttribute('name')).toBe('exclamation-circle');
    expect(toast).toHaveBeenCalledTimes(1);
  });

  it('renders a normal message with the variant icon', () => {
    const el = createPage();

    el.showPromoteToast('Conversation promoted to #general', 'success');

    const alert = lastAlert() as HTMLElement & {
      variant: string;
      closable: boolean;
      duration: number;
    };
    const icon = alert.querySelector('sl-icon');
    expect(alert.textContent).toBe('Conversation promoted to #general');
    expect(icon?.getAttribute('name')).toBe('check-circle');
    expect(icon?.getAttribute('slot')).toBe('icon');
    expect(alert.variant).toBe('success');
    expect(alert.closable).toBe(true);
    expect(alert.duration).toBe(4000);
    expect(toast).toHaveBeenCalledTimes(1);
  });

  it('uses the warning icon for warnings', () => {
    const el = createPage();

    el.showPromoteToast('Try again', 'warning');

    expect(lastAlert().querySelector('sl-icon')?.getAttribute('name')).toBe('exclamation-triangle');
  });

  it('falls back to the danger icon for an unknown variant', () => {
    const el = createPage();

    el.showPromoteToast('Odd', 'neutral' as never);

    expect(lastAlert().querySelector('sl-icon')?.getAttribute('name')).toBe('exclamation-circle');
  });
});

describe('chat page — late route lookups', () => {
  /**
   * Hold the project-by-slug lookup until `release` is called; every other
   * request gets an empty object.
   */
  function holdSlugLookup(): () => void {
    let release: () => void = () => {};
    const held = new Promise<void>((resolve) => {
      release = resolve;
    });
    vi.mocked(apiFetch).mockImplementation(async (path: string) => {
      if (path.startsWith('/api/v1/projects?slug=')) {
        await held;
        return new Response(
          JSON.stringify({ projects: [{ id: 'p1', slug: 'alpha', name: 'A' }], totalCount: 1 }),
          { status: 200 }
        );
      }
      return new Response('{}', { status: 200 });
    });
    return release;
  }

  /** A page that reports itself mounted, as one the router shows does. */
  function mountedPage(): any {
    const el = createPage();
    Object.defineProperty(el, 'isConnected', { get: () => true, configurable: true });
    return el;
  }

  /**
   * A rail reload landing, as one does after each inbound message: the rail
   * knows no slug for the route yet, so every re-parse starts its own lookup.
   */
  function railReloaded(el: any): void {
    el.handleRailLoaded(new CustomEvent('rail-loaded', { detail: { spaceIds: [], spaces: [] } }));
  }

  it('a late slug lookup leaves the panel alone once the rail has opened the thread', async () => {
    const release = holdSlugLookup();
    const el = mountedPage();
    const lookups = trackAsyncCalls(el, 'resolveSlugAndOpenThread');
    window.history.replaceState({}, '', '/chat/alpha/topic-1');
    el.parseV2Route();
    // The rail loads first and opens the thread through the known slug.
    el._slugToProjectId.set('alpha', 'p1');
    el._projectIdToSlug.set('p1', 'alpha');
    el.parseV2Route();
    expect(el.mobilePanel).toBe('center');
    el.mobilePanel = 'left';

    release();
    await lookups.settled();

    expect(el.mobilePanel).toBe('left');
    expect(el.v2Conversation).toMatchObject({ conversationKey: 'topic-1', projectSlug: 'alpha' });
  });

  it('a late slug lookup does not pull the user back from a thread they opened since', async () => {
    const release = holdSlugLookup();
    const el = mountedPage();
    const lookups = trackAsyncCalls(el, 'resolveSlugAndOpenThread');
    window.history.replaceState({}, '', '/chat/alpha/topic-1');
    el.parseV2Route();
    el.navigateToThread({
      conversationKey: 'topic-2',
      projectId: 'p1',
      projectSlug: 'alpha',
      threadName: 'two',
    });

    release();
    await lookups.settled();

    expect(el.v2Conversation.conversationKey).toBe('topic-2');
    expect(window.location.pathname).toBe('/chat/alpha/topic-2');
  });

  it('a slug lookup still opens a cold-loaded thread', async () => {
    const release = holdSlugLookup();
    const el = mountedPage();
    window.history.replaceState({}, '', '/chat/alpha/topic-1');
    el.parseV2Route();

    release();
    await vi.waitFor(() =>
      expect(el.v2Conversation).toMatchObject({ conversationKey: 'topic-1', projectId: 'p1' })
    );
    expect(el.mobilePanel).toBe('center');
  });

  it('a slug lookup asks the hub for that slug and records the project it names', async () => {
    const release = holdSlugLookup();
    const el = mountedPage();
    window.history.replaceState({}, '', '/chat/alpha/topic-1');
    el.parseV2Route();

    release();
    await vi.waitFor(() => expect(el._slugToProjectId.get('alpha')).toBe('p1'));
    expect(el._projectIdToSlug.get('p1')).toBe('alpha');
    expect(vi.mocked(apiFetch)).toHaveBeenCalledWith('/api/v1/projects?slug=alpha&limit=1');
  });

  it.each([
    {
      name: 'an empty projects list',
      answer: () =>
        Promise.resolve(
          new Response(JSON.stringify({ projects: [], totalCount: 0 }), { status: 200 })
        ),
    },
    {
      name: 'a non-OK response',
      answer: () => Promise.resolve(new Response('{}', { status: 500 })),
    },
    {
      name: 'a failed request',
      answer: (): Promise<Response> => Promise.reject(new TypeError('Failed to fetch')),
    },
  ])('a slug lookup answered by $name resolves nothing and asks again', async ({ answer }) => {
    vi.mocked(apiFetch).mockClear();
    vi.mocked(apiFetch).mockImplementation(answer);
    onTestFinished(() => {
      vi.mocked(apiFetch).mockImplementation(() =>
        Promise.resolve(new Response('{}', { status: 200 }))
      );
    });
    const el = createPage();

    expect(await el.resolveProjectBySlug('alpha')).toBe('');
    expect(el._slugToProjectId.size).toBe(0);
    expect(el._projectIdToSlug.size).toBe(0);

    expect(await el.resolveProjectBySlug('alpha')).toBe('');
    const lookups = vi
      .mocked(apiFetch)
      .mock.calls.filter(([path]) => path === '/api/v1/projects?slug=alpha&limit=1');
    expect(lookups).toHaveLength(2);
  });

  it('a burst of rail reloads does not pull the user back to the thread the URL named before', async () => {
    const release = holdSlugLookup();
    const el = mountedPage();
    const lookups = trackAsyncCalls(el, 'resolveSlugAndOpenThread');
    window.history.replaceState({}, '', '/chat/alpha/topic-1');
    el.parseV2Route();
    railReloaded(el);
    railReloaded(el);
    // The user opens another thread and starts typing in it.
    el.navigateToThread({
      conversationKey: 'topic-2',
      projectId: 'p1',
      projectSlug: 'alpha',
      threadName: 'two',
    });

    release();
    await lookups.settled();

    expect(el.v2Conversation.conversationKey).toBe('topic-2');
    expect(window.location.pathname).toBe('/chat/alpha/topic-2');
    expect(pushRoute).toHaveBeenLastCalledWith('/chat/alpha/topic-2');
  });

  it('a burst of rail reloads still opens the thread the URL names', async () => {
    const release = holdSlugLookup();
    const el = mountedPage();
    window.history.replaceState({}, '', '/chat/alpha/topic-1');
    el.parseV2Route();
    railReloaded(el);
    railReloaded(el);

    release();
    await vi.waitFor(() =>
      expect(el.v2Conversation).toMatchObject({ conversationKey: 'topic-1', projectSlug: 'alpha' })
    );
    expect(window.location.pathname).toBe('/chat/alpha/topic-1');
  });

  /** The window narrowing into the mobile layout. */
  function narrowed(el: any): void {
    el._handleMobileLayoutChange({ matches: true } as MediaQueryListEvent);
  }

  it('a slug lookup landing after a switch to the mobile layout keeps the panel the entry records', async () => {
    const release = holdSlugLookup();
    const el = mountedPage();
    const lookups = trackAsyncCalls(el, 'resolveSlugAndOpenThread');
    // Created wide: the entry records the rail and nothing is restored.
    window.history.replaceState(
      { scionInPage: { panel: 'left', below: [], run: 1 } },
      '',
      '/chat/alpha/topic-1'
    );
    el.parseV2Route();
    narrowed(el);
    expect(el.mobilePanel).toBe('left');

    release();
    await lookups.settled();

    expect(el.v2Conversation).toMatchObject({ conversationKey: 'topic-1', projectId: 'p1' });
    expect(el.mobilePanel).toBe('left');
    expect(window.history.state.scionInPage).toMatchObject({ panel: 'left' });
  });

  it('a switch to the mobile layout after the route has opened does not carry over to a later open', () => {
    const el = mountedPage();
    window.history.replaceState(
      { scionInPage: { panel: 'left', below: [], run: 1 } },
      '',
      '/chat/alpha/topic-1'
    );
    el._slugToProjectId.set('alpha', 'p1');
    el.parseV2Route();
    expect(el.mobilePanel).toBe('center');
    narrowed(el);
    expect(el._restoredPanel).toBeNull();

    // A later open from the URL lands on the conversation.
    el.v2Conversation = null;
    el.parseV2Route();
    expect(el.mobilePanel).toBe('center');
  });

  it('falling through to /chat clears route-open state on both connect and layout-change paths', () => {
    // Connect path (mobile with restored panel): /chat clears the pending state
    // so a later route open falls back to 'center' instead of the stale panel.
    const mobile = mountedPage();
    mobile.isMobileLayout = true;
    mobile._restoredPanel = 'right';
    mobile.mobilePanel = 'right';
    window.history.replaceState(
      { scionInPage: { panel: 'right', below: ['left', 'center'], run: 1 } },
      '',
      '/chat'
    );
    mobile.parseV2Route();
    expect(mobile._restoredPanel).toBeNull();
    expect(mobile._routeOpenPending).toBe(false);

    mobile._slugToProjectId.set('alpha', 'p1');
    window.history.replaceState({}, '', '/chat/alpha/topic-1');
    mobile.parseV2Route();
    expect(mobile.mobilePanel).toBe('center');

    // Layout-change path (created wide on /chat, then narrowed): nothing stays armed.
    const wide = mountedPage();
    window.history.replaceState(
      { scionInPage: { panel: 'right', below: ['left', 'center'], run: 1 } },
      '',
      '/chat'
    );
    wide.parseV2Route();
    expect(wide._routeOpenPending).toBe(false);
    narrowed(wide);
    expect(wide._restoredPanel).toBeNull();
  });

  it('a failed thread slug lookup clears route-open state on connect and layout-change paths', async () => {
    vi.mocked(apiFetch).mockImplementation((path: string) => {
      if (path.startsWith('/api/v1/projects?slug=')) {
        return Promise.resolve(
          new Response(JSON.stringify({ projects: [], totalCount: 0 }), { status: 200 })
        );
      }
      return Promise.resolve(new Response('{}', { status: 200 }));
    });

    // Connect path: restored panel is cleared when the routed thread cannot be found.
    const mobile = mountedPage();
    mobile.isMobileLayout = true;
    mobile._restoredPanel = 'right';
    mobile.mobilePanel = 'right';
    const mobileLookups = trackAsyncCalls(mobile, 'resolveSlugAndOpenThread');
    window.history.replaceState({}, '', '/chat/missing/topic-1');
    mobile.parseV2Route();
    await mobileLookups.settled();

    expect(mobile.v2Conversation).toBeNull();
    expect(mobile._restoredPanel).toBeNull();
    expect(mobile._routeOpenPending).toBe(false);

    // A later route open falls back to 'center', not the stale 'right'.
    mobile._slugToProjectId.set('alpha', 'p1');
    window.history.replaceState({}, '', '/chat/alpha/topic-1');
    mobile.parseV2Route();
    expect(mobile.mobilePanel).toBe('center');

    // Layout-change path: narrowing while the failing lookup is in flight also clears on failure.
    let release!: () => void;
    const held = new Promise<void>((resolve) => {
      release = resolve;
    });
    vi.mocked(apiFetch).mockImplementation(async (path: string) => {
      if (path.startsWith('/api/v1/projects?slug=')) {
        await held;
        return new Response(JSON.stringify({ projects: [], totalCount: 0 }), { status: 200 });
      }
      return new Response('{}', { status: 200 });
    });

    const wide = mountedPage();
    const wideLookups = trackAsyncCalls(wide, 'resolveSlugAndOpenThread');
    window.history.replaceState(
      { scionInPage: { panel: 'left', below: [], run: 1 } },
      '',
      '/chat/missing/topic-1'
    );
    wide.parseV2Route();
    narrowed(wide);
    expect(wide._restoredPanel).toBe('left');

    release();
    await wideLookups.settled();

    expect(wide._restoredPanel).toBeNull();
    expect(wide._routeOpenPending).toBe(false);

    wide._slugToProjectId.set('alpha', 'p1');
    window.history.replaceState({}, '', '/chat/alpha/topic-1');
    wide.parseV2Route();
    expect(wide.mobilePanel).toBe('center');
  });

  it('a failed DM peer lookup from route clears route-open state', async () => {
    vi.mocked(apiFetch).mockImplementation(() =>
      Promise.resolve(new Response('{}', { status: 404 }))
    );
    const errSpy = vi.spyOn(console, 'error').mockImplementation(() => {});
    try {
      const el = mountedPage();
      el.isMobileLayout = true;
      el.pageData = { user: null };
      el._restoredPanel = 'right';
      el.mobilePanel = 'right';
      const lookups = trackAsyncCalls(el, 'resolveDMByPeerId');
      window.history.replaceState({}, '', '/chat/dm/peer-missing');
      el.parseV2Route();
      await lookups.settled();

      expect(el.v2Conversation).toBeNull();
      expect(el._restoredPanel).toBeNull();
      expect(el._routeOpenPending).toBe(false);
    } finally {
      errSpy.mockRestore();
    }
  });

  it('a late slug lookup on a page that is no longer mounted does nothing', async () => {
    const release = holdSlugLookup();
    const el = mountedPage();
    const lookups = trackAsyncCalls(el, 'resolveSlugAndOpenThread');
    window.history.replaceState({}, '', '/chat/alpha/topic-1');
    el.parseV2Route();
    // The router replaced this page with a new one for the same URL.
    Object.defineProperty(el, 'isConnected', { get: () => false });

    release();
    await lookups.settled();

    expect(el.v2Conversation).toBeNull();
  });
});

describe('chat page — late space lookups', () => {
  /**
   * Hold the project-by-slug lookup and the space's thread list until their
   * releases are called; every other request gets an empty object.
   */
  function holdSpaceLookups(): { slug: () => void; threads: () => void } {
    const releases = { slug: () => {}, threads: () => {} };
    const slugHeld = new Promise<void>((resolve) => {
      releases.slug = resolve;
    });
    const threadsHeld = new Promise<void>((resolve) => {
      releases.threads = resolve;
    });
    vi.mocked(apiFetch).mockImplementation(async (path: string) => {
      if (path.startsWith('/api/v1/projects?slug=')) {
        await slugHeld;
        return new Response(
          JSON.stringify({ projects: [{ id: 'p1', slug: 'alpha', name: 'A' }], totalCount: 1 }),
          { status: 200 }
        );
      }
      if (path === '/api/v1/chat/spaces/p1/threads') {
        await threadsHeld;
        return new Response(
          JSON.stringify({ threads: [{ id: 'general-1', name: 'general', isGeneral: true }] }),
          { status: 200 }
        );
      }
      return new Response('{}', { status: 200 });
    });
    return releases;
  }

  /** A mounted-looking page with a stub rail, on the mobile or desktop layout. */
  function createSpacePage(mobile: boolean): any {
    const el = createPage();
    el.isMobileLayout = mobile;
    const rail = {
      expandSpace: vi.fn(),
      // The real rail loads the list over the same endpoint; going through
      // the mocked apiFetch keeps the held thread request in control.
      threadsFor: vi.fn(async (projectId: string) => {
        const res = await apiFetch(`/api/v1/chat/spaces/${projectId}/threads`);
        return ((await res.json()) as { threads?: unknown[] }).threads ?? [];
      }),
    };
    Object.defineProperty(el, 'isConnected', { get: () => true, configurable: true });
    Object.defineProperty(el, 'shadowRoot', {
      get: () => ({
        querySelector: (sel: string) => (sel === 'scion-chat-space-rail' ? rail : null),
      }),
    });
    el.rail = rail;
    vi.mocked(navigateTo).mockClear();
    return el;
  }

  function openThreadFromRail(el: any): void {
    el.navigateToThread({
      conversationKey: 'topic-2',
      projectId: 'p1',
      projectSlug: 'alpha',
      threadName: 'two',
    });
  }

  it('on mobile, a late slug lookup leaves a thread opened since on screen', async () => {
    const releases = holdSpaceLookups();
    const el = createSpacePage(true);
    const lookups = trackAsyncCalls(el, 'resolveSlugAndOpenSpace', 'selectSpaceBySlug');
    window.history.replaceState({}, '', '/chat/alpha');
    el.parseV2Route();
    openThreadFromRail(el);
    expect(el.mobilePanel).toBe('center');

    releases.slug();
    await lookups.settled();

    expect(el.mobilePanel).toBe('center');
    expect(el.rail.expandSpace).not.toHaveBeenCalled();
  });

  it('on desktop, a late slug lookup does not move the user off a thread opened since', async () => {
    const releases = holdSpaceLookups();
    releases.threads();
    const el = createSpacePage(false);
    const lookups = trackAsyncCalls(el, 'resolveSlugAndOpenSpace', 'selectSpaceBySlug');
    window.history.replaceState({}, '', '/chat/alpha');
    el.parseV2Route();
    openThreadFromRail(el);

    releases.slug();
    await lookups.settled();

    expect(navigateTo).not.toHaveBeenCalled();
    expect(el.v2Conversation.conversationKey).toBe('topic-2');
  });

  it('on desktop, a late thread list does not move the user off a thread opened since', async () => {
    const releases = holdSpaceLookups();
    const el = createSpacePage(false);
    const lookups = trackAsyncCalls(el, 'resolveSlugAndOpenSpace', 'selectSpaceBySlug');
    el._slugToProjectId.set('alpha', 'p1');
    el._projectIdToSlug.set('p1', 'alpha');
    window.history.replaceState({}, '', '/chat/alpha');
    el.parseV2Route();
    openThreadFromRail(el);

    releases.threads();
    await lookups.settled();

    expect(navigateTo).not.toHaveBeenCalled();
    expect(el.v2Conversation.conversationKey).toBe('topic-2');
  });

  it('a late lookup on a page that is no longer mounted does nothing', async () => {
    const releases = holdSpaceLookups();
    releases.threads();
    const el = createSpacePage(false);
    const lookups = trackAsyncCalls(el, 'resolveSlugAndOpenSpace', 'selectSpaceBySlug');
    window.history.replaceState({}, '', '/chat/alpha');
    el.parseV2Route();
    Object.defineProperty(el, 'isConnected', { get: () => false });

    releases.slug();
    await lookups.settled();

    expect(navigateTo).not.toHaveBeenCalled();
    expect(el.v2Conversation).toBeNull();
  });

  /** A rail reload that knows the space, as after each inbound message. */
  function railReloadedWithSpace(el: any): void {
    el.handleRailLoaded(
      new CustomEvent('rail-loaded', {
        detail: {
          spaceIds: [],
          spaces: [{ projectId: 'p1', projectSlug: 'alpha', projectName: 'A' }],
        },
      })
    );
  }

  it('on desktop, a burst of rail reloads does not move the user off a thread opened since', async () => {
    const releases = holdSpaceLookups();
    const el = createSpacePage(false);
    const lookups = trackAsyncCalls(el, 'resolveSlugAndOpenSpace', 'selectSpaceBySlug');
    window.history.replaceState({}, '', '/chat/alpha');
    railReloadedWithSpace(el);
    railReloadedWithSpace(el);
    railReloadedWithSpace(el);
    expect(el.rail.threadsFor).toHaveBeenCalledTimes(3);
    openThreadFromRail(el);

    releases.threads();
    await lookups.settled();

    expect(navigateTo).not.toHaveBeenCalled();
    expect(el.v2Conversation.conversationKey).toBe('topic-2');
    expect(window.location.pathname).toBe('/chat/alpha/topic-2');
  });

  it('on desktop, a burst of rail reloads on a space opens its #general once', async () => {
    const releases = holdSpaceLookups();
    const el = createSpacePage(false);
    const lookups = trackAsyncCalls(el, 'resolveSlugAndOpenSpace', 'selectSpaceBySlug');
    vi.mocked(navigateTo).mockImplementationOnce((path: string) => {
      window.history.pushState({}, '', path);
    });
    window.history.replaceState({}, '', '/chat/alpha');
    railReloadedWithSpace(el);
    railReloadedWithSpace(el);
    railReloadedWithSpace(el);

    releases.threads();
    await lookups.settled();

    expect(navigateTo).toHaveBeenCalledTimes(1);
    expect(navigateTo).toHaveBeenCalledWith('/chat/alpha/general-1');
    expect(el.v2Conversation).toMatchObject({ conversationKey: 'general-1', projectSlug: 'alpha' });
  });

  it('a slug lookup still opens a cold-loaded space', async () => {
    const releases = holdSpaceLookups();
    releases.threads();
    const el = createSpacePage(false);
    window.history.replaceState({}, '', '/chat/alpha');
    el.parseV2Route();

    releases.slug();
    await vi.waitFor(() => expect(navigateTo).toHaveBeenCalledWith('/chat/alpha/general-1'));
    expect(el.v2Conversation).toMatchObject({ conversationKey: 'general-1', projectSlug: 'alpha' });
  });

  it('on desktop, opening a space consumes the route-open marker', async () => {
    const releases = holdSpaceLookups();
    releases.threads();
    const el = createSpacePage(false);
    const lookups = trackAsyncCalls(el, 'selectSpaceBySlug');
    el._slugToProjectId.set('alpha', 'p1');
    el._projectIdToSlug.set('p1', 'alpha');
    window.history.replaceState(
      { scionInPage: { panel: 'left', below: [], run: 1 } },
      '',
      '/chat/alpha'
    );

    el.parseV2Route();
    await lookups.settled();

    expect(el.v2Conversation).toMatchObject({ conversationKey: 'general-1', projectSlug: 'alpha' });
    expect(el.mobilePanel).toBe('center');
    expect(el._routeOpenPending).toBe(false);
    expect(el._restoredPanel).toBeNull();

    // Narrowing afterwards does not arm a restored panel for a later route open.
    el._handleMobileLayoutChange({ matches: true } as MediaQueryListEvent);
    expect(el._restoredPanel).toBeNull();
  });

  it('on desktop, a space with no threads clears the route-open marker', async () => {
    vi.mocked(apiFetch).mockImplementation((path: string) => {
      if (path === '/api/v1/chat/spaces/p1/threads') {
        return Promise.resolve(new Response(JSON.stringify({ threads: [] }), { status: 200 }));
      }
      return Promise.resolve(new Response('{}', { status: 200 }));
    });
    const el = createSpacePage(false);
    const lookups = trackAsyncCalls(el, 'selectSpaceBySlug');
    el._slugToProjectId.set('alpha', 'p1');
    el._projectIdToSlug.set('p1', 'alpha');
    window.history.replaceState({}, '', '/chat/alpha');

    el.parseV2Route();
    await lookups.settled();

    expect(el.v2Conversation).toBeNull();
    expect(el._routeOpenPending).toBe(false);
    expect(el._restoredPanel).toBeNull();
  });

  it('a failed space slug lookup clears the route-open marker', async () => {
    vi.mocked(apiFetch).mockImplementation((path: string) => {
      if (path.startsWith('/api/v1/projects?slug=')) {
        return Promise.resolve(
          new Response(JSON.stringify({ projects: [], totalCount: 0 }), { status: 200 })
        );
      }
      return Promise.resolve(new Response('{}', { status: 200 }));
    });
    const el = createSpacePage(true);
    el._restoredPanel = 'right';
    el.mobilePanel = 'right';
    const lookups = trackAsyncCalls(el, 'resolveSlugAndOpenSpace');
    window.history.replaceState({}, '', '/chat/missing-space');

    el.parseV2Route();
    await lookups.settled();

    expect(el.v2Conversation).toBeNull();
    expect(el._restoredPanel).toBeNull();
    expect(el._routeOpenPending).toBe(false);
  });

  it('an unknown legacy space route clears the route-open marker once the rail has loaded', () => {
    const el = createSpacePage(true);
    el._restoredPanel = 'right';
    el.mobilePanel = 'right';
    window.history.replaceState({}, '', '/chat/space/missing-id');

    // Before the rail populates the slug map, the route stays pending.
    el.parseV2Route();
    expect(el._restoredPanel).toBe('right');
    expect(el._routeOpenPending).toBe(true);

    // Once the rail has loaded with known spaces, an unknown legacy space ID clears the marker.
    el._projectIdToSlug.set('p1', 'alpha');
    el.parseV2Route();
    expect(el._restoredPanel).toBeNull();
    expect(el._routeOpenPending).toBe(false);
  });

  function renderedRailProjectId(el: any): string {
    el.v2SpaceRailLoaded = true;
    const host = document.createElement('div');
    render(el.renderV2Rail(), host);
    return host.querySelector('scion-chat-space-rail')?.getAttribute('selectedProjectId') ?? '';
  }

  it('on mobile, a cold load by space slug drives selectedProjectId on the rail even before the rail mounts', async () => {
    vi.mocked(apiFetch).mockImplementation((path: string) => {
      if (path.startsWith('/api/v1/projects?slug=beta')) {
        return Promise.resolve(
          new Response(JSON.stringify({ projects: [{ id: 'p-beta', slug: 'beta' }] }), {
            status: 200,
          })
        );
      }
      return Promise.resolve(new Response('{}', { status: 200 }));
    });

    const el = createPage();
    el.isMobileLayout = true;
    Object.defineProperty(el, 'isConnected', { get: () => true, configurable: true });
    // Before the rail mounts, shadowRoot has no scion-chat-space-rail yet.
    Object.defineProperty(el, 'shadowRoot', {
      get: () => ({ querySelector: () => null }),
      configurable: true,
    });
    const lookups = trackAsyncCalls(el, 'resolveSlugAndOpenSpace', 'selectSpaceBySlug');
    window.history.replaceState({}, '', '/chat/beta');

    el.parseV2Route();
    await lookups.settled();

    expect(renderedRailProjectId(el)).toBe('p-beta');
    expect(el.mobilePanel).toBe('left');
  });

  it('on mobile, switching to another space by slug updates selectedProjectId and clears a previous space thread', () => {
    const el = createSpacePage(true);
    el._slugToProjectId.set('alpha', 'p-alpha');
    el._projectIdToSlug.set('p-alpha', 'alpha');
    el._slugToProjectId.set('beta', 'p-beta');
    el._projectIdToSlug.set('p-beta', 'beta');

    // Start with a thread open in alpha so selectedProjectId is p-alpha.
    el.v2Conversation = {
      conversationKey: 'topic-alpha-1',
      projectId: 'p-alpha',
      projectSlug: 'alpha',
      threadName: 'general',
      defaultAgent: '',
      isDM: false,
      peerName: '',
      peerId: '',
      peerKind: 'user',
    };
    expect(renderedRailProjectId(el)).toBe('p-alpha');

    // Navigate to space beta on mobile.
    window.history.replaceState({}, '', '/chat/beta');
    el.parseV2Route();

    expect(renderedRailProjectId(el)).toBe('p-beta');
    expect(el.v2Conversation).toBeNull();
    expect(el.rail.expandSpace).toHaveBeenCalledWith('p-beta');
    expect(el.mobilePanel).toBe('left');

    // Switching back to alpha updates selectedProjectId to p-alpha.
    window.history.replaceState({}, '', '/chat/alpha');
    el.parseV2Route();

    expect(renderedRailProjectId(el)).toBe('p-alpha');
    expect(el.rail.expandSpace).toHaveBeenCalledWith('p-alpha');

    // Resetting to /chat clears selectedProjectId.
    window.history.replaceState({}, '', '/chat');
    el.parseV2Route();
    expect(renderedRailProjectId(el)).toBe('');
  });

  it('on mobile, opening a DM after a space route clears the space selection from selectedProjectId', () => {
    const el = createSpacePage(true);
    el._slugToProjectId.set('beta', 'p-beta');
    el._projectIdToSlug.set('p-beta', 'beta');
    window.history.replaceState({}, '', '/chat/beta');

    el.parseV2Route();
    expect(renderedRailProjectId(el)).toBe('p-beta');

    // Opening a DM should not keep p-beta as the rail's selectedProjectId.
    const prev = el.v2Conversation;
    el.v2Conversation = {
      conversationKey:
        'dm:user:11111111-1111-1111-1111-111111111111:user:22222222-2222-2222-2222-222222222222',
      projectId: 'p-beta',
      projectSlug: '',
      threadName: '',
      defaultAgent: '',
      isDM: true,
      peerName: 'Bob',
      peerId: '22222222-2222-2222-2222-222222222222',
      peerKind: 'user',
    };
    el.willUpdate(new Map([['v2Conversation', prev]]));

    expect(renderedRailProjectId(el)).toBe('');
  });

  it('on desktop, a cold load by space slug still opens #general without using mobile space-only expansion', async () => {
    const releases = holdSpaceLookups();
    releases.threads();
    const el = createSpacePage(false);
    const lookups = trackAsyncCalls(el, 'resolveSlugAndOpenSpace', 'selectSpaceBySlug');
    window.history.replaceState({}, '', '/chat/alpha');

    el.parseV2Route();
    releases.slug();
    await lookups.settled();

    expect(el.rail.expandSpace).not.toHaveBeenCalled();
    expect(navigateTo).toHaveBeenCalledWith('/chat/alpha/general-1');
    expect(el.v2Conversation).toMatchObject({
      conversationKey: 'general-1',
      projectId: 'p1',
      projectSlug: 'alpha',
    });
    expect(renderedRailProjectId(el)).toBe('p1');
  });
});

describe('chat page — rail reload after a message', () => {
  it('asks the rail for spaces requested after the newest message of the burst', async () => {
    vi.useFakeTimers();
    try {
      const el = createPage();
      const rail = { reload: vi.fn(() => Promise.resolve()) };
      Object.defineProperty(el, 'shadowRoot', {
        get: () => ({
          querySelector: (sel: string) => (sel === 'scion-chat-space-rail' ? rail : null),
        }),
      });
      const first = new CustomEvent('chat-message-received', { detail: {} });
      vi.advanceTimersByTime(5);
      const second = new CustomEvent('chat-message-received', { detail: {} });
      el.handleChatMessage(first);
      el.handleChatMessage(second);

      await vi.advanceTimersByTimeAsync(2000);

      expect(rail.reload).toHaveBeenCalledTimes(1);
      expect(rail.reload).toHaveBeenCalledWith({ startedAfter: second.timeStamp });
      expect(second.timeStamp).toBeGreaterThan(first.timeStamp);
    } finally {
      vi.useRealTimers();
    }
  });
});

describe('chat page — coalesced event refetches', () => {
  const SPACE_KEY = '6f1c2a54-0000-4000-8000-000000000001';
  const DM_KEY = 'dm:user:user-me:user:user-1';

  function dmListLoads(): number {
    return vi.mocked(apiFetch).mock.calls.filter(([path]) => path === '/api/v1/chat/dms').length;
  }

  /** An unconnected page whose shadow root answers with a stub rail. */
  function pageWithRail(): { el: any; rail: { reload: MockInstance } } {
    const el = createPage();
    const rail = { reload: vi.fn(() => Promise.resolve()) };
    Object.defineProperty(el, 'shadowRoot', {
      get: () => ({
        querySelector: (sel: string) => (sel === 'scion-chat-space-rail' ? rail : null),
      }),
    });
    return { el, rail };
  }

  function chatMessage(data: Record<string, unknown> | undefined): CustomEvent {
    return new CustomEvent('chat-message-received', { detail: { state: {}, data } });
  }

  beforeEach(() => {
    vi.useFakeTimers();
    vi.mocked(apiFetch).mockClear();
  });

  afterEach(() => {
    vi.useRealTimers();
  });

  it('space message does not fetch /chat/dms', async () => {
    const { el, rail } = pageWithRail();
    el.handleChatMessage(chatMessage({ projectId: 'p1', threadId: SPACE_KEY, id: 'm1' }));
    await vi.advanceTimersByTimeAsync(5000);

    expect(dmListLoads()).toBe(0);
    // The rail still reloads for it.
    expect(rail.reload).toHaveBeenCalledTimes(1);
    el._dmDotsRefresh.cancel();
  });

  it('DM and keyless messages refresh the DM dots', async () => {
    const { el } = pageWithRail();
    el.handleChatMessage(chatMessage({ threadId: DM_KEY, id: 'm1' }));
    await vi.advanceTimersByTimeAsync(0);
    expect(dmListLoads()).toBe(1);

    // A lightweight event names no conversation: it might be a DM.
    await vi.advanceTimersByTimeAsync(5000);
    chatDMsLoad.invalidate();
    el.handleChatMessage(chatMessage(undefined));
    await vi.advanceTimersByTimeAsync(0);
    expect(dmListLoads()).toBe(2);
    el._railReload.cancel();
    el._dmDotsRefresh.cancel();
  });

  it('DM message burst fetches /chat/dms at most twice', async () => {
    const { el } = pageWithRail();
    // 20 DM events in 1 s.
    for (let i = 0; i < 20; i++) {
      el.handleChatMessage(chatMessage({ threadId: DM_KEY, id: `m${i}` }));
      await vi.advanceTimersByTimeAsync(50);
    }
    await vi.advanceTimersByTimeAsync(5000);

    expect(dmListLoads()).toBeGreaterThanOrEqual(1);
    expect(dmListLoads()).toBeLessThanOrEqual(2);
    el._railReload.cancel();
  });

  it('rail reload not starved by steady messages', async () => {
    const { el, rail } = pageWithRail();
    // One message a second for 10 s never leaves 2 s of quiet.
    let reloadedBy = -1;
    for (let t = 0; t < 10_000; t += 1000) {
      el.handleChatMessage(chatMessage({ projectId: 'p1', threadId: SPACE_KEY, id: `m${t}` }));
      await vi.advanceTimersByTimeAsync(1000);
      if (reloadedBy < 0 && rail.reload.mock.calls.length > 0) reloadedBy = t + 1000;
    }

    expect(reloadedBy).toBeGreaterThan(0);
    expect(reloadedBy).toBeLessThanOrEqual(6000);
    el._railReload.cancel();
  });

  it('new-agent burst triggers one members fetch within maxWait', async () => {
    const el = createPage();
    el.v2Conversation = { conversationKey: SPACE_KEY, projectId: 'p1', isDM: false };
    el._sidebarOwner = 'space';
    const loadMembers = vi.fn(() => Promise.resolve());
    el.loadV2Members = loadMembers;
    const agents: Array<{ id: string; projectId: string; name: string }> = [];
    const sm = stateManager as unknown as Record<string, unknown>;
    sm.getAgents = () => agents;
    sm.getDeletedAgentIds = () => [];
    onTestFinished(() => {
      delete sm.getAgents;
      delete sm.getDeletedAgentIds;
    });

    // A new agent every 500 ms never leaves the 1 s quiet period.
    for (let t = 0; t < 4000; t += 500) {
      agents.push({ id: `new-${t}`, projectId: 'p1', name: `new ${t}` });
      el._handleAgentsUpdated();
      await vi.advanceTimersByTimeAsync(500);
    }

    expect(loadMembers).toHaveBeenCalledTimes(1);
    expect(loadMembers).toHaveBeenCalledWith('p1');
    el._canAttachRefresh.get('p1')?.cancel();
  });
});

describe('chat page — late DM peer lookups', () => {
  /**
   * Hold each DM-list request until its own release is called, in order;
   * every other request gets an empty object.
   */
  function holdDMLists(): Array<() => void> {
    const releases: Array<() => void> = [];
    vi.mocked(apiFetch).mockImplementation(async (path: string) => {
      if (path === '/api/v1/chat/dms') {
        await new Promise<void>((resolve) => releases.push(resolve));
        return new Response(
          JSON.stringify({
            dms: [
              {
                conversationKey: 'dm:agent:agent-1:user:user-me',
                peerId: 'agent-1',
                peerKind: 'agent',
                peerName: 'Coder One',
              },
              {
                conversationKey: 'dm:agent:agent-2:user:user-me',
                peerId: 'agent-2',
                peerKind: 'agent',
                peerName: 'Review Bot',
              },
            ],
          }),
          { status: 200 }
        );
      }
      return new Response('{}', { status: 200 });
    });
    return releases;
  }

  /**
   * A mounted page whose user ID is unknown, so a peer-ID DM route is
   * resolved over the API.
   */
  function createPageWithoutUserId(): any {
    const el = createPage();
    el.pageData = {};
    Object.defineProperty(el, 'isConnected', { get: () => true, configurable: true });
    return el;
  }

  it('a second lookup for a DM that is already open leaves the panel alone', async () => {
    const releases = holdDMLists();
    const el = createPageWithoutUserId();
    const lookups = trackAsyncCalls(el, 'resolveDMByPeerId');
    window.history.replaceState({}, '', '/chat/dm/agent-1');
    // The first parse and the rail-loaded re-parse each start a lookup.
    // Back to back they would share one DM-list request; forget it in
    // between so the second answers on its own, as it does once the shared
    // list has aged out.
    el.parseV2Route();
    chatDMsLoad.invalidate();
    el.parseV2Route();
    await vi.waitFor(() => expect(releases).toHaveLength(2));

    releases[0]();
    await vi.waitFor(() =>
      expect(el.v2Conversation.conversationKey).toBe('dm:agent:agent-1:user:user-me')
    );
    expect(el.mobilePanel).toBe('center');
    el.mobilePanel = 'left';

    releases[1]();
    await lookups.settled();

    expect(el.mobilePanel).toBe('left');
  });

  it('the first parse and the rail-loaded re-parse share one DM-list request and open the DM once', async () => {
    const releases = holdDMLists();
    const el = createPageWithoutUserId();
    const lookups = trackAsyncCalls(el, 'resolveDMByPeerId');
    window.history.replaceState({}, '', '/chat/dm/agent-1');
    const titles: string[] = [];
    el.addEventListener(PAGE_TITLE_EVENT, (e: Event) =>
      titles.push(((e as CustomEvent).detail.segments as string[])[0])
    );
    el.parseV2Route();
    el.parseV2Route();
    await vi.waitFor(() => expect(releases).toHaveLength(1));

    releases[0]();
    await lookups.settled();
    expect(releases).toHaveLength(1);

    expect(el.v2Conversation.conversationKey).toBe('dm:agent:agent-1:user:user-me');
    expect(el.mobilePanel).toBe('center');
    // Opened by one lookup; the other found it already open and left it.
    expect(titles.filter((t) => t === 'Coder One')).toHaveLength(1);
  });

  it('a lookup that returns after the route moved on opens nothing', async () => {
    const releases = holdDMLists();
    const el = createPageWithoutUserId();
    const lookups = trackAsyncCalls(el, 'resolveDMByPeerId');
    window.history.replaceState({}, '', '/chat/dm/agent-1');
    el.parseV2Route();
    // The lookup's DM-list request is out and held.
    await vi.waitFor(() => expect(releases).toHaveLength(1));
    window.history.replaceState({}, '', '/chat');
    el.parseV2Route();

    releases[0]();
    await lookups.settled();

    expect(el.v2Conversation).toBeNull();
    expect(el.mobilePanel).toBe('left');
  });

  it('a DM opened from the members list without a user ID gets its own URL', async () => {
    const releases = holdDMLists();
    const el = createPageWithoutUserId();
    window.history.replaceState({}, '', '/chat');
    el.parseV2Route();
    el.openDM('agent-1', 'agent', 'Coder One');
    // The lookup's DM-list request is out and held.
    await vi.waitFor(() => expect(releases).toHaveLength(1));

    releases[0]();
    await vi.waitFor(() =>
      expect(window.location.pathname).toBe(
        `/chat/dm/${encodeURIComponent('dm:agent:agent-1:user:user-me')}`
      )
    );
    // The rail's next reload re-parses the route; the DM must stay open.
    el.parseV2Route();
    expect(el.v2Conversation).toMatchObject({ conversationKey: 'dm:agent:agent-1:user:user-me' });
    expect(el.mobilePanel).toBe('center');
  });

  it('a DM opened without a user ID is dropped if the user moves on first', async () => {
    const releases = holdDMLists();
    const el = createPageWithoutUserId();
    const lookups = trackAsyncCalls(el, 'resolveDMByPeerId');
    window.history.replaceState({}, '', '/chat');
    el.parseV2Route();
    el.openDM('agent-1', 'agent', 'Coder One');
    // The lookup's DM-list request is out and held.
    await vi.waitFor(() => expect(releases).toHaveLength(1));
    el.navigateToThread({
      conversationKey: 'topic-2',
      projectId: 'p1',
      projectSlug: 'alpha',
      threadName: 'two',
    });

    releases[0]();
    await lookups.settled();

    expect(el.v2Conversation.conversationKey).toBe('topic-2');
    expect(window.location.pathname).toBe('/chat/alpha/topic-2');
  });

  it('of two DMs opened quickly without a user ID, the last one opened wins', async () => {
    const releases = holdDMLists();
    const el = createPageWithoutUserId();
    const lookups = trackAsyncCalls(el, 'resolveDMByPeerId');
    window.history.replaceState({}, '', '/chat');
    el.parseV2Route();
    el.openDM('agent-1', 'agent', 'Coder One');
    el.openDM('agent-2', 'agent', 'Review Bot');
    await vi.waitFor(() => expect(releases).toHaveLength(2));

    releases[0]();
    await lookups.call(0);
    releases[1]();
    await lookups.call(1);

    expect(el.v2Conversation).toMatchObject({ conversationKey: 'dm:agent:agent-2:user:user-me' });
    expect(window.location.pathname).toBe(
      `/chat/dm/${encodeURIComponent('dm:agent:agent-2:user:user-me')}`
    );
  });

  it('of two DMs opened quickly, the last one opened wins even if its answer comes first', async () => {
    const releases = holdDMLists();
    const el = createPageWithoutUserId();
    const lookups = trackAsyncCalls(el, 'resolveDMByPeerId');
    window.history.replaceState({}, '', '/chat');
    el.parseV2Route();
    const historyBefore = window.history.length;
    el.openDM('agent-1', 'agent', 'Coder One');
    el.openDM('agent-2', 'agent', 'Review Bot');
    await vi.waitFor(() => expect(releases).toHaveLength(2));

    releases[1]();
    await lookups.call(1);
    releases[0]();
    await lookups.call(0);

    expect(el.v2Conversation).toMatchObject({ conversationKey: 'dm:agent:agent-2:user:user-me' });
    expect(window.location.pathname).toBe(
      `/chat/dm/${encodeURIComponent('dm:agent:agent-2:user:user-me')}`
    );
    expect(window.history.length).toBe(historyBefore + 1);
  });

  it('a DM opened without a user ID is dropped if the router replaces the page first', async () => {
    const releases = holdDMLists();
    const el = createPageWithoutUserId();
    const lookups = trackAsyncCalls(el, 'resolveDMByPeerId');
    window.history.replaceState({}, '', '/chat');
    document.body.appendChild(el);
    // Connecting fires a DM-list request of its own (the unread dots), but
    // only once the lazy rail and members imports resolve, which can take
    // longer than one flush on a slow runner. Those imports resolving is
    // what issues it, so wait for that before taking the baseline.
    await vi.waitFor(() => expect(el.v2SpaceRailLoaded).toBe(true), { timeout: 5000 });
    await vi.waitFor(() => expect(releases.length).toBeGreaterThan(0));
    const pending = releases.length;
    el.openDM('agent-1', 'agent', 'Coder One');
    await vi.waitFor(() => expect(releases).toHaveLength(pending + 1));
    // The router navigates elsewhere and removes this page.
    window.history.pushState({}, '', '/chat/alpha/topic-2');
    el.remove();
    const historyBefore = window.history.length;

    releases.forEach((release) => release());
    await lookups.settled();

    expect(window.location.pathname).toBe('/chat/alpha/topic-2');
    expect(window.history.length).toBe(historyBefore);
  });

  it('a DM opened without a user ID is dropped if the user promotes a thread first', async () => {
    const releases = holdDMLists();
    const el = createPageWithoutUserId();
    const lookups = trackAsyncCalls(el, 'resolveDMByPeerId');
    el._projectIdToSlug.set('p1', 'alpha');
    window.history.replaceState({}, '', '/chat');
    el.parseV2Route();
    el.openDM('agent-1', 'agent', 'Coder One');
    // The lookup's DM-list request is out and held.
    await vi.waitFor(() => expect(releases).toHaveLength(1));
    el.navigateToPromotedThread({ id: 'topic-9', projectId: 'p1', name: 'promoted' });

    releases[0]();
    await lookups.settled();

    expect(el.v2Conversation).toMatchObject({ conversationKey: 'topic-9', isDM: false });
    expect(window.location.pathname).toBe('/chat/alpha/topic-9');
  });

  it('a DM opened without a user ID is dropped if the user resets the view first', async () => {
    const releases = holdDMLists();
    const el = createPageWithoutUserId();
    const lookups = trackAsyncCalls(el, 'resolveDMByPeerId');
    window.history.replaceState({}, '', '/chat');
    el.parseV2Route();
    el.openDM('agent-1', 'agent', 'Coder One');
    // The lookup's DM-list request is out and held.
    await vi.waitFor(() => expect(releases).toHaveLength(1));
    el.handleResetView();

    releases[0]();
    await lookups.settled();

    expect(el.v2Conversation).toBeNull();
    expect(window.location.pathname).toBe('/chat');
  });

  it('a lookup still opens a cold-loaded DM', async () => {
    const releases = holdDMLists();
    const el = createPageWithoutUserId();
    window.history.replaceState({}, '', '/chat/dm/agent-1');
    el.parseV2Route();
    // The lookup's DM-list request is out and held.
    await vi.waitFor(() => expect(releases).toHaveLength(1));

    releases[0]();
    await vi.waitFor(() =>
      expect(el.v2Conversation).toMatchObject({
        conversationKey: 'dm:agent:agent-1:user:user-me',
        peerName: 'Coder One',
      })
    );
    expect(el.mobilePanel).toBe('center');
  });

  it('a lookup on a page that is no longer mounted opens nothing', async () => {
    const releases = holdDMLists();
    const el = createPageWithoutUserId();
    const lookups = trackAsyncCalls(el, 'resolveDMByPeerId');
    window.history.replaceState({}, '', '/chat/dm/agent-1');
    el.parseV2Route();
    // The lookup's DM-list request is out and held.
    await vi.waitFor(() => expect(releases).toHaveLength(1));
    // The router replaced this page with a new one for the same URL.
    Object.defineProperty(el, 'isConnected', { get: () => false });

    releases[0]();
    await lookups.settled();

    expect(el.v2Conversation).toBeNull();
  });

  it('a lookup overtaken during the user refresh builds no key and logs no error', async () => {
    // The DM list has no match, so the lookup falls back to fetching the
    // user, and that request is held until released.
    let releaseMe: () => void = () => {};
    vi.mocked(apiFetch).mockImplementation(async (path: string) => {
      if (path === '/api/v1/chat/dms') {
        return new Response(JSON.stringify({ dms: [] }), { status: 200 });
      }
      if (path === '/api/v1/auth/me') {
        await new Promise<void>((resolve) => (releaseMe = resolve));
        // No ID, so a key could not be built had the lookup gone on.
        return new Response('{}', { status: 200 });
      }
      return new Response('{}', { status: 200 });
    });
    // Calls from earlier tests must not satisfy the wait for /auth/me below.
    vi.mocked(apiFetch).mockClear();
    const errorSpy = vi.spyOn(console, 'error').mockImplementation(() => {});
    const el = createPageWithoutUserId();
    const lookups = trackAsyncCalls(el, 'resolveDMByPeerId');
    const buildKey = vi.spyOn(el, 'buildDMKey');
    window.history.replaceState({}, '', '/chat');
    el.parseV2Route();
    el.openDM('agent-1', 'agent', 'Coder One');
    // openDM tries the key once itself before it starts the lookup.
    buildKey.mockClear();
    // The lookup has reached the held user request.
    await vi.waitFor(() => expect(apiFetch).toHaveBeenCalledWith('/api/v1/auth/me'));
    el.navigateToThread({
      conversationKey: 'topic-2',
      projectId: 'p1',
      projectSlug: 'alpha',
      threadName: 'two',
    });

    releaseMe();
    await lookups.settled();

    expect(buildKey).not.toHaveBeenCalled();
    expect(errorSpy).not.toHaveBeenCalled();
    expect(el.v2Conversation.conversationKey).toBe('topic-2');
    errorSpy.mockRestore();
  });
});

describe('chat page — startup after the page is removed', () => {
  /**
   * Load initV2's lazy modules up front. Its own imports then come from the
   * module cache, but initV2 still resumes only after an await, so a page
   * removed in the same task as it was connected is removed first.
   */
  async function loadLazyModules(): Promise<void> {
    await Promise.all([
      import('../shared/chat/chat-space-rail.js'),
      import('../shared/chat/chat-members.js'),
    ]);
  }

  /**
   * A page that never renders: these tests are about initV2's side effects,
   * and happy-dom mishandles the members element a disconnected page renders
   * (it calls attribute callbacks on the never-upgraded instance).
   */
  function createUnrenderedPage(): any {
    const el = createPage();
    el.shouldUpdate = () => false;
    return el;
  }

  /**
   * Record every initV2 the page starts, so a test can await all of them
   * settling — the superseded ones included. A fixed flush() is not enough:
   * initV2 resumes only once the test runner has answered its imports,
   * which may take any number of macrotask turns under load.
   */
  function trackStartups(page: unknown): {
    count: () => number;
    settled: () => Promise<void>;
  } {
    const el = page as { initV2: () => Promise<void> };
    const startups: Promise<void>[] = [];
    const initV2 = el.initV2;
    if (typeof initV2 !== 'function') {
      throw new Error('initV2 is not a function on the chat page. Was it renamed or removed?');
    }
    // Deliberately shadows the private initV2 on this instance only.
    el.initV2 = function (this: unknown): Promise<void> {
      const startup = initV2.call(this);
      startups.push(startup);
      return startup;
    };
    return {
      count: () => startups.length,
      settled: async (): Promise<void> => {
        await Promise.all(startups);
      },
    };
  }

  function dmListLoads(): number {
    return vi.mocked(apiFetch).mock.calls.filter(([path]) => path === '/api/v1/chat/dms').length;
  }

  type IntervalHandle = ReturnType<typeof setInterval>;

  /**
   * Spy on setInterval and clearInterval, so a test can tell which intervals
   * it started and whether each was cleared. Intervals are told apart by
   * handle, not by delay: the presence heartbeat shares the poll's delay.
   */
  function trackIntervals(): { live: () => IntervalHandle[] } {
    const setSpy = vi.spyOn(globalThis, 'setInterval');
    const clearSpy = vi.spyOn(globalThis, 'clearInterval');
    return {
      live: () => {
        const cleared = new Set(clearSpy.mock.calls.map(([h]) => h));
        return setSpy.mock.results
          .map((r) => r.value as IntervalHandle)
          .filter((h) => !cleared.has(h));
      },
    };
  }

  it('a page removed before its lazy imports resolve loads nothing and starts no poll', async () => {
    vi.mocked(apiFetch).mockClear();
    livePolls.clear();
    const intervals = trackIntervals();
    await loadLazyModules();
    const el = createUnrenderedPage();
    const startups = trackStartups(el);
    window.history.replaceState({}, '', '/chat');
    document.body.appendChild(el);
    // The router replaces the page before initV2's imports come back.
    el.remove();

    // Startup really ran, so the assertions below cannot pass vacuously.
    expect(startups.count()).toBe(1);
    await startups.settled();

    expect(dmListLoads()).toBe(0);
    expect(el._stopFallbackPoll).toBeNull();
    expect(livePolls.size).toBe(0);
    // No raw setInterval left running either (livePolls covers the poll).
    expect(intervals.live()).toEqual([]);
    expect(el.v2SpaceRailLoaded).toBe(false);
  });

  it('a page removed and connected again before its imports resolve initialises once', async () => {
    vi.mocked(apiFetch).mockClear();
    livePolls.clear();
    const intervals = trackIntervals();
    await loadLazyModules();
    const el = createUnrenderedPage();
    const startups = trackStartups(el);
    window.history.replaceState({}, '', '/chat');
    try {
      document.body.appendChild(el);
      el.remove();
      document.body.appendChild(el);

      // Both startups: the superseded one must have given up, not just
      // not yet arrived.
      await startups.settled();

      expect(el.v2SpaceRailLoaded).toBe(true);
      expect(dmListLoads()).toBe(1);
      // Exactly one live poll, and it is the connected page's: the first
      // initV2 started nothing its disconnect could no longer clear.
      expect(el._stopFallbackPoll).not.toBeNull();
      expect(livePolls.size).toBe(1);
      // ...and that poll is the page's: stopping the page's poll ends it.
      el._stopFallbackPoll();
      expect(livePolls.size).toBe(0);

      el.remove();
      // No raw setInterval left running either (livePolls covers the poll).
      expect(intervals.live()).toEqual([]);
    } finally {
      el.remove();
    }
  });

  describe('rail catch-up and pull-to-refresh', () => {
    /** A started (unrendered) page with its rail refresh stubbed. */
    async function startedPage(): Promise<any> {
      await loadLazyModules();
      const el = createUnrenderedPage();
      const startups = trackStartups(el);
      window.history.replaceState({}, '', '/chat');
      document.body.appendChild(el);
      await startups.settled();
      // Deliberately shadows the private method on this instance only.
      el.refreshRail = vi.fn();
      return el;
    }

    afterEach(() => {
      vi.restoreAllMocks();
    });

    it('refreshes the rail when the SSE feed reconnects after a drop, until removed', async () => {
      const el = await startedPage();
      vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
      try {
        stateManager.dispatchEvent(new CustomEvent('agents-resync'));
        await vi.advanceTimersByTimeAsync(250);
        expect(el.refreshRail).toHaveBeenCalledTimes(1);
        el.remove();
        stateManager.dispatchEvent(new CustomEvent('agents-resync'));
        await vi.advanceTimersByTimeAsync(5000);
        expect(el.refreshRail).toHaveBeenCalledTimes(1);
      } finally {
        vi.useRealTimers();
        el.remove();
      }
    });

    it('refreshes the rail when the page returns from a long time in the background', async () => {
      let visibility: DocumentVisibilityState = 'visible';
      vi.spyOn(document, 'visibilityState', 'get').mockImplementation(() => visibility);
      let now = 5_000_000;
      vi.spyOn(Date, 'now').mockImplementation(() => now);
      const el = await startedPage();
      vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
      try {
        visibility = 'hidden';
        document.dispatchEvent(new Event('visibilitychange'));
        now += RESUME_REFRESH_AFTER_MS;
        visibility = 'visible';
        document.dispatchEvent(new Event('visibilitychange'));
        await vi.advanceTimersByTimeAsync(250);
        expect(el.refreshRail).toHaveBeenCalledTimes(1);

        el.remove();
        visibility = 'hidden';
        document.dispatchEvent(new Event('visibilitychange'));
        now += RESUME_REFRESH_AFTER_MS;
        visibility = 'visible';
        document.dispatchEvent(new Event('visibilitychange'));
        await vi.advanceTimersByTimeAsync(5000);
        expect(el.refreshRail).toHaveBeenCalledTimes(1);
      } finally {
        vi.useRealTimers();
        el.remove();
      }
    });

    it('resume plus resync triggers one rail refresh', async () => {
      let visibility: DocumentVisibilityState = 'visible';
      vi.spyOn(document, 'visibilityState', 'get').mockImplementation(() => visibility);
      let now = 5_000_000;
      vi.spyOn(Date, 'now').mockImplementation(() => now);
      const el = await startedPage();
      vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
      try {
        // A PWA resume: the page becomes visible after a long time hidden,
        // and the feed it had lost reconnects moments later.
        visibility = 'hidden';
        document.dispatchEvent(new Event('visibilitychange'));
        now += RESUME_REFRESH_AFTER_MS;
        visibility = 'visible';
        document.dispatchEvent(new Event('visibilitychange'));
        await vi.advanceTimersByTimeAsync(100);
        stateManager.dispatchEvent(new CustomEvent('agents-resync'));

        // Well past the coalescing window: one refresh.
        await vi.advanceTimersByTimeAsync(5000);
        expect(el.refreshRail).toHaveBeenCalledTimes(1);
      } finally {
        vi.useRealTimers();
        el.remove();
      }
    });

    it("a rail refresh reloads the DM list fresh and the nav badge's count", async () => {
      const el = await startedPage();
      try {
        const scheduled = vi.spyOn(chatUnread, 'scheduleRefresh').mockImplementation(() => {});
        const before = dmListLoads();
        const waited: Promise<unknown>[] = [];
        el.dispatchEvent(
          new CustomEvent('rail-refresh', {
            detail: { waitUntil: (p: Promise<unknown>) => waited.push(p) },
          })
        );
        // The startup load moments ago is not reused.
        expect(dmListLoads()).toBe(before + 1);
        expect(waited).toHaveLength(1);
        await Promise.all(waited);
        expect(scheduled).toHaveBeenCalledTimes(1);
      } finally {
        el.remove();
      }
    });

    it('a failed DM list load fails the rail refresh', async () => {
      const el = await startedPage();
      try {
        vi.spyOn(chatUnread, 'scheduleRefresh').mockImplementation(() => {});
        vi.mocked(apiFetch).mockImplementation((path) =>
          Promise.resolve(
            new Response('{}', { status: String(path) === '/api/v1/chat/dms' ? 503 : 200 })
          )
        );
        const waited: Promise<unknown>[] = [];
        el.dispatchEvent(
          new CustomEvent('rail-refresh', {
            detail: { waitUntil: (p: Promise<unknown>) => waited.push(p) },
          })
        );
        expect(await Promise.all(waited)).toEqual([false]);
      } finally {
        el.remove();
        vi.mocked(apiFetch).mockImplementation(() =>
          Promise.resolve(new Response('{}', { status: 200 }))
        );
      }
    });
  });

  describe('/chat/dms request deduplication', () => {
    const SPACE_KEY = '6f1c2a54-0000-4000-8000-000000000001';
    const DM_KEY = 'dm:user:user-me:user:user-1';
    const OTHER_DM_KEY = 'dm:user:user-me:user:user-2';

    function spacesListLoads(): number {
      return vi.mocked(apiFetch).mock.calls.filter(([path]) => path === '/api/v1/chat/spaces')
        .length;
    }

    /**
     * Dispatch one SSE CustomEvent to both `chatUnread` (`client/state.js`)
     * and the chat page (`client/main.js` stub), in `main.ts` listener order
     * (`chatUnread` first, then `chat.ts`) with the same `timeStamp`.
     */
    function dispatchSSE(type: string, detail: unknown): void {
      const ev = new CustomEvent(type, { detail });
      realStateManager.dispatchEvent(ev);
      stateManager.dispatchEvent(ev);
    }

    /**
     * Start a connected chat page with the real `chatUnread` counter active
     * (started before connecting the page, matching `main.ts` listener order)
     * and a stub rail whose `reload`/`refresh` exercise the real shared loads
     * and `rail-refresh` event.
     */
    async function connectedPageWithUnread(): Promise<{
      el: any;
      rail: { reload: MockInstance; refresh: MockInstance };
      setDMs: (dms: Array<Record<string, unknown>>) => void;
      setSpaces: (spaces: Array<Record<string, unknown>>) => void;
    }> {
      await loadLazyModules();
      let currentDMs: Array<Record<string, unknown>> = [
        {
          conversationKey: DM_KEY,
          peerId: 'user-1',
          peerKind: 'user',
          hasUnread: true,
          lastMessageId: 'm1',
        },
      ];
      let currentSpaces: Array<Record<string, unknown>> = [{ unreadCount: 1 }];
      vi.mocked(apiFetch).mockImplementation((path) => {
        const url = String(path);
        if (url === '/api/v1/chat/dms') {
          return Promise.resolve(
            new Response(JSON.stringify({ dms: currentDMs }), { status: 200 })
          );
        }
        if (url === '/api/v1/chat/spaces') {
          return Promise.resolve(
            new Response(JSON.stringify({ spaces: currentSpaces }), { status: 200 })
          );
        }
        return Promise.resolve(new Response('{}', { status: 200 }));
      });

      const el = createUnrenderedPage();
      const rail = {
        reload: vi.fn((opts?: { startedAfter?: number }) =>
          chatSpacesLoad.load(opts ? { startedAfter: opts.startedAfter } : {})
        ),
        refresh: vi.fn(async () => {
          const waited: Promise<unknown>[] = [];
          el.dispatchEvent(
            new CustomEvent('rail-refresh', {
              detail: { waitUntil: (p: Promise<unknown>) => waited.push(p) },
            })
          );
          await Promise.all([chatSpacesLoad.load(), ...waited]);
        }),
      };
      Object.defineProperty(el, 'shadowRoot', {
        configurable: true,
        get: () => ({
          querySelector: (sel: string) => (sel === 'scion-chat-space-rail' ? rail : null),
        }),
      });
      // Stub sidebar member loaders so poll ticks isolate /chat/dms behavior.
      el.loadHubMembers = vi.fn(() => Promise.resolve());
      el.refreshHubMemberPresence = vi.fn(() => Promise.resolve());

      const startups = trackStartups(el);
      window.history.replaceState({}, '', '/chat');
      // Register chatUnread's SSE listeners BEFORE the page's, as main.ts does.
      chatUnread.start({ immediate: false, userId: 'user-me' });
      document.body.appendChild(el);
      await startups.settled();
      // Settle the initial badge refresh before clearing request counters.
      await chatUnread.refresh();
      expect(chatUnread.count).toBe(2);
      vi.mocked(apiFetch).mockClear();
      return {
        el,
        rail,
        setDMs: (dms) => {
          currentDMs = dms;
        },
        setSpaces: (spaces) => {
          currentSpaces = spaces;
        },
      };
    }

    afterEach(() => {
      chatUnread.stop();
      localStorage.removeItem('scion-chat-unread-share');
      vi.useRealTimers();
      vi.restoreAllMocks();
    });

    it('space-thread message bursts with chatUnread running produce 0 /chat/dms fetches and refresh /chat/spaces', async () => {
      vi.useFakeTimers();
      const { el, setSpaces } = await connectedPageWithUnread();
      try {
        setSpaces([{ unreadCount: 4 }]);
        for (let i = 0; i < 6; i++) {
          dispatchSSE('chat-message-received', {
            state: {},
            data: { projectId: 'p1', threadId: SPACE_KEY, id: `m${i}` },
          });
          await vi.advanceTimersByTimeAsync(100);
        }
        await vi.advanceTimersByTimeAsync(5_000);

        expect(dmListLoads()).toBe(0);
        expect(spacesListLoads()).toBeGreaterThanOrEqual(1);
        expect(chatUnread.count).toBe(5);
      } finally {
        el.remove();
      }
    });

    it('a DM message with chatUnread running produces exactly 1 /chat/dms fetch', async () => {
      vi.useFakeTimers();
      const { el, setDMs } = await connectedPageWithUnread();
      try {
        setDMs([
          {
            conversationKey: DM_KEY,
            peerId: 'user-1',
            peerKind: 'user',
            hasUnread: true,
            lastMessageId: 'm1',
          },
          {
            conversationKey: OTHER_DM_KEY,
            peerId: 'user-2',
            peerKind: 'user',
            hasUnread: true,
            lastMessageId: 'm2',
          },
        ]);
        dispatchSSE('chat-message-received', {
          state: {},
          data: { threadId: OTHER_DM_KEY, id: 'dm-1' },
        });
        await vi.advanceTimersByTimeAsync(5_000);

        expect(dmListLoads()).toBe(1);
        expect(chatUnread.count).toBe(3);
      } finally {
        el.remove();
      }
    });

    it('a poll tick during a DM message burst does not pin the badge to the pre-burst DM list', async () => {
      vi.useFakeTimers();
      const { el, setDMs } = await connectedPageWithUnread();
      try {
        // Event 1 at t=0: leading _dmDotsRefresh starts L1 (1 unread DM).
        dispatchSSE('chat-message-received', {
          state: {},
          data: { threadId: DM_KEY, id: 'dm-1' },
        });
        await vi.advanceTimersByTimeAsync(300);

        // Event 2 at t=300 ms (inside the 500 ms coalescing window): server now has 2 unread DMs.
        setDMs([
          {
            conversationKey: DM_KEY,
            peerId: 'user-1',
            peerKind: 'user',
            hasUnread: true,
            lastMessageId: 'm1',
          },
          {
            conversationKey: OTHER_DM_KEY,
            peerId: 'user-2',
            peerKind: 'user',
            hasUnread: true,
            lastMessageId: 'm2',
          },
        ]);
        dispatchSSE('chat-message-received', {
          state: {},
          data: { threadId: OTHER_DM_KEY, id: 'dm-2' },
        });
        await vi.advanceTimersByTimeAsync(100);

        // Fallback poll tick at t=400 ms joins L1 via maxAgeMs; must NOT mark L1 fresh for event 2.
        await el.loadUnreadDMPeers({ maxAgeMs: 59_000 });
        await vi.advanceTimersByTimeAsync(10_000);

        expect(dmListLoads()).toBe(2);
        expect(el.v2UnreadFromIds).toEqual(['user-1', 'user-2']);
        expect(chatUnread.count).toBe(3);
      } finally {
        el.remove();
      }
    });

    it('a local DM read plus its own SSE echo produces 1 /chat/dms fetch, while other-tab reads and mutes still reload', async () => {
      vi.useFakeTimers();
      const { el, setDMs } = await connectedPageWithUnread();
      try {
        setDMs([
          {
            conversationKey: DM_KEY,
            peerId: 'user-1',
            peerKind: 'user',
            hasUnread: false,
            lastMessageId: 'm1',
          },
        ]);
        el.dispatchEvent(
          new CustomEvent('read-state-updated', {
            detail: { conversationKey: DM_KEY, messageId: 'm1' },
          })
        );
        await vi.advanceTimersByTimeAsync(50);
        dispatchSSE('chat-read-state-updated', {
          data: { conversationKey: DM_KEY, userId: 'user-me', messageId: 'm1' },
        });
        await vi.advanceTimersByTimeAsync(5_000);
        expect(dmListLoads()).toBe(1);
        expect(chatUnread.count).toBe(1);

        // Reading a different DM in another tab still reloads.
        dispatchSSE('chat-read-state-updated', {
          data: { conversationKey: OTHER_DM_KEY, userId: 'user-me', messageId: 'm2' },
        });
        await vi.advanceTimersByTimeAsync(5_000);
        expect(dmListLoads()).toBe(2);

        // A mute SSE event right after a local read is not suppressed as a read echo.
        el.dispatchEvent(
          new CustomEvent('read-state-updated', {
            detail: { conversationKey: DM_KEY, messageId: 'm3' },
          })
        );
        await vi.advanceTimersByTimeAsync(50);
        expect(dmListLoads()).toBe(3);
        dispatchSSE('chat-read-state-updated', {
          data: { conversationKey: DM_KEY, userId: 'user-me', muted: true },
        });
        await vi.advanceTimersByTimeAsync(5_000);
        expect(dmListLoads()).toBe(4);
      } finally {
        el.remove();
      }
    });

    it('skips a 60 s poll tick after a recent DM-event load, and fetches once per 60 s when idle', async () => {
      vi.useFakeTimers();
      const { el } = await connectedPageWithUnread();
      try {
        // Idle first tick at 60 s fetches once.
        await vi.advanceTimersByTimeAsync(60_000);
        expect(dmListLoads()).toBe(1);

        // Idle second tick at 120 s fetches once.
        await vi.advanceTimersByTimeAsync(60_000);
        expect(dmListLoads()).toBe(2);

        // A DM message 20 s into the next interval refreshes immediately...
        await vi.advanceTimersByTimeAsync(20_000);
        dispatchSSE('chat-message-received', {
          state: {},
          data: { threadId: DM_KEY, id: 'dm-recent' },
        });
        await vi.advanceTimersByTimeAsync(1_000);
        expect(dmListLoads()).toBe(3);

        // ...so the 180 s poll tick (39 s after the DM load) issues no request.
        await vi.advanceTimersByTimeAsync(39_000);
        expect(dmListLoads()).toBe(3);

        // The following idle 240 s poll tick fetches again.
        await vi.advanceTimersByTimeAsync(60_000);
        expect(dmListLoads()).toBe(4);
      } finally {
        el.remove();
      }
    });

    it('tab resume after >= 60 s hidden shares 1 /chat/dms request between poll catch-up and rail catch-up', async () => {
      let hidden = false;
      vi.spyOn(document, 'hidden', 'get').mockImplementation(() => hidden);
      vi.spyOn(document, 'visibilityState', 'get').mockImplementation(() =>
        hidden ? 'hidden' : 'visible'
      );
      vi.useFakeTimers();
      const { el, rail, setDMs } = await connectedPageWithUnread();
      try {
        hidden = true;
        document.dispatchEvent(new Event('visibilitychange'));
        await vi.advanceTimersByTimeAsync(90_000);
        expect(dmListLoads()).toBe(0);

        setDMs([
          {
            conversationKey: DM_KEY,
            peerId: 'user-1',
            peerKind: 'user',
            hasUnread: true,
            lastMessageId: 'm1',
          },
          {
            conversationKey: OTHER_DM_KEY,
            peerId: 'user-2',
            peerKind: 'user',
            hasUnread: true,
            lastMessageId: 'm2',
          },
        ]);
        hidden = false;
        document.dispatchEvent(new Event('visibilitychange'));
        await vi.advanceTimersByTimeAsync(5_000);

        expect(rail.refresh).toHaveBeenCalledTimes(1);
        expect(dmListLoads()).toBe(1);
        expect(chatUnread.count).toBe(3);
      } finally {
        el.remove();
      }
    });

    it('coalesces a burst of DM read-state and lifecycle events instead of refetching in a tight loop', async () => {
      vi.useFakeTimers();
      const { el } = await connectedPageWithUnread();
      try {
        // 20 rapid DM read-state + lifecycle SSE events inside 1 second.
        for (let i = 0; i < 10; i++) {
          dispatchSSE('chat-read-state-updated', {
            data: { conversationKey: OTHER_DM_KEY, userId: 'user-me', messageId: `m${i}` },
          });
          dispatchSSE('chat-dm-lifecycle', {
            data: { conversationKey: OTHER_DM_KEY, action: 'unarchived' },
          });
          await vi.advanceTimersByTimeAsync(50);
        }
        await vi.advanceTimersByTimeAsync(5_000);

        // Leading + single trailing refresh, never 20 un-coalesced fetches.
        expect(dmListLoads()).toBeLessThanOrEqual(2);
        expect(dmListLoads()).toBeGreaterThanOrEqual(1);
      } finally {
        el.remove();
      }
    });

    it('dedupes concurrent /chat/dms requests while one is in flight', async () => {
      vi.useFakeTimers();
      const { el } = await connectedPageWithUnread();
      try {
        let active = 0;
        let maxActive = 0;
        const resolvers: Array<() => void> = [];
        vi.mocked(apiFetch).mockImplementation((path) => {
          const url = String(path);
          if (url === '/api/v1/chat/dms') {
            active++;
            maxActive = Math.max(maxActive, active);
            return new Promise<Response>((resolve) => {
              resolvers.push(() => {
                active--;
                resolve(new Response(JSON.stringify({ dms: [] }), { status: 200 }));
              });
            });
          }
          return Promise.resolve(new Response(JSON.stringify({ spaces: [] }), { status: 200 }));
        });

        // Fire a leading event, then more events while the first /chat/dms is still slow/in flight.
        dispatchSSE('chat-read-state-updated', {
          data: { conversationKey: DM_KEY, userId: 'user-me', messageId: 'm-slow-1' },
        });
        expect(dmListLoads()).toBe(1);
        expect(maxActive).toBe(1);

        // Even after the 500 ms coalescer fires and more DM events arrive,
        // no second concurrent /chat/dms request starts while the first is in flight.
        dispatchSSE('chat-read-state-updated', {
          data: { conversationKey: OTHER_DM_KEY, userId: 'user-me', messageId: 'm-slow-2' },
        });
        await vi.advanceTimersByTimeAsync(2_000);
        dispatchSSE('chat-dm-lifecycle', {
          data: { conversationKey: OTHER_DM_KEY, action: 'unarchived' },
        });
        await vi.advanceTimersByTimeAsync(2_000);
        expect(dmListLoads()).toBe(1);
        expect(maxActive).toBe(1);

        // Resolving the first request allows at most one trailing follow-up.
        resolvers.shift()?.();
        await vi.advanceTimersByTimeAsync(0);
        expect(dmListLoads()).toBe(2);
        expect(maxActive).toBe(1);

        resolvers.shift()?.();
        await vi.advanceTimersByTimeAsync(5_000);
        expect(dmListLoads()).toBe(2);
      } finally {
        el.remove();
      }
    });

    it('recovers DM list and unread dots after a 429 without waiting for the 60s fallback poll', async () => {
      vi.useFakeTimers();
      const { el } = await connectedPageWithUnread();
      try {
        let dmAttempts = 0;
        vi.mocked(apiFetch).mockImplementation((path) => {
          const url = String(path);
          if (url === '/api/v1/chat/dms') {
            dmAttempts++;
            if (dmAttempts === 1) {
              return Promise.resolve(
                new Response('{}', { status: 429, headers: { 'Retry-After': '1' } })
              );
            }
            return Promise.resolve(
              new Response(
                JSON.stringify({
                  dms: [
                    {
                      conversationKey: OTHER_DM_KEY,
                      peerId: 'peer-carol',
                      peerKind: 'user',
                      peerName: 'Carol',
                      hasUnread: true,
                      lastMessageId: 'm-carol-1',
                    },
                  ],
                }),
                { status: 200 }
              )
            );
          }
          return Promise.resolve(new Response(JSON.stringify({ spaces: [] }), { status: 200 }));
        });

        // A single DM event arrives; the hub rejects the initial refresh with 429.
        dispatchSSE('chat-dm-lifecycle', {
          data: { conversationKey: OTHER_DM_KEY, action: 'unarchived' },
        });
        await Promise.resolve();
        await Promise.resolve();
        expect(dmAttempts).toBe(1);

        // Inside the 1s Retry-After cooldown, no retry fires yet.
        await vi.advanceTimersByTimeAsync(900);
        expect(dmAttempts).toBe(1);

        // Once the 1s cooldown expires, one deferred fetch runs and updates DM list + unread dots
        // without advancing to the 60s fallback poll.
        await vi.advanceTimersByTimeAsync(200);
        expect(dmAttempts).toBe(2);
        const page = el as unknown as {
          v2DMList: Array<{ peerId: string }>;
          v2UnreadFromIds: string[];
        };
        expect(page.v2DMList.map((d) => d.peerId)).toEqual(['peer-carol']);
        expect(page.v2UnreadFromIds).toEqual(['peer-carol']);
      } finally {
        chatDMsLoad.reset();
        el.remove();
      }
    });
  });

  describe('when a lazy import fails', () => {
    const chunkError = new Error('Failed to fetch dynamically imported module');
    let unhandled: unknown[];
    const onUnhandled = (reason: unknown) => unhandled.push(reason);

    /**
     * Wait until initV2 has caught the failed import, by the log its catch
     * writes. The rejection's timing is up to the test runner: a vi.doMock
     * is resolved by the runner's main process, which may answer after any
     * number of macrotask turns, so a fixed flush() is not enough.
     */
    async function untilStartupFails(errorSpy: MockInstance): Promise<void> {
      await vi.waitFor(() =>
        expect(errorSpy).toHaveBeenCalledWith(
          'Chat page failed to load its components:',
          // Vitest wraps an error thrown by a mock factory.
          expect.objectContaining({ cause: chunkError })
        )
      );
    }

    beforeEach(async () => {
      // Load the real modules first, so these tests time the same whether
      // or not an earlier test already did: only the mocked import differs.
      await loadLazyModules();
      unhandled = [];
      process.on('unhandledRejection', onUnhandled);
      // A deploy purged the old chunk: the members import rejects.
      vi.doMock('../shared/chat/chat-members.js', () => {
        throw chunkError;
      });
      // Vitest applies a vi.doMock or vi.doUnmock at the next import, and
      // drops any queued while that import is still being resolved. Importing
      // here applies the mock before the test starts, and proves it is active.
      await expect(import('../shared/chat/chat-members.js')).rejects.toMatchObject({
        cause: chunkError,
      });
    });

    afterEach(async () => {
      vi.doUnmock('../shared/chat/chat-members.js');
      // Apply the unmock now, so the throwing mock cannot leak into the next
      // test; a failure here means the real module did not load back.
      await import('../shared/chat/chat-members.js');
      process.off('unhandledRejection', onUnhandled);
    });

    it('logs the error, starts nothing, and flags the rail as failed', async () => {
      vi.mocked(apiFetch).mockClear();
      livePolls.clear();
      const intervals = trackIntervals();
      const errorSpy = vi.spyOn(console, 'error').mockImplementation(() => {});
      const el = createUnrenderedPage();
      window.history.replaceState({}, '', '/chat');
      try {
        document.body.appendChild(el);

        await untilStartupFails(errorSpy);

        expect(unhandled).toEqual([]);
        expect(el.v2SpaceRailLoaded).toBe(false);
        expect(el.v2SpaceRailLoadFailed).toBe(true);
        expect(dmListLoads()).toBe(0);
        expect(el._stopFallbackPoll).toBeNull();
        expect(livePolls.size).toBe(0);
        // No raw setInterval left running either (livePolls covers the poll).
        expect(intervals.live()).toEqual([]);
      } finally {
        el.remove();
        errorSpy.mockRestore();
      }
    });

    it('on a page removed meanwhile, logs the error and changes nothing', async () => {
      const errorSpy = vi.spyOn(console, 'error').mockImplementation(() => {});
      const el = createUnrenderedPage();
      window.history.replaceState({}, '', '/chat');
      try {
        document.body.appendChild(el);
        el.remove();

        await untilStartupFails(errorSpy);

        expect(unhandled).toEqual([]);
        expect(el.v2SpaceRailLoadFailed).toBe(false);
        expect(el.v2SpaceRailLoaded).toBe(false);
      } finally {
        errorSpy.mockRestore();
      }
    });

    it('a connected page renders a reload message in the rail', async () => {
      const errorSpy = vi.spyOn(console, 'error').mockImplementation(() => {});
      // Renders the rail's template, not the whole page: happy-dom breaks
      // on the members element once its module is defined (see above).
      const el = createUnrenderedPage();
      window.history.replaceState({}, '', '/chat');
      try {
        document.body.appendChild(el);
        await untilStartupFails(errorSpy);

        expect(unhandled).toEqual([]);
        const rail = renderToFragment(el.renderV2Rail());
        const alert = rail.querySelector('[role="alert"]');
        expect(alert).not.toBeNull();
        expect(alert?.textContent).toContain('Reload the page to try again.');
        expect(rail.querySelector('sl-spinner')).toBeNull();
      } finally {
        el.remove();
        errorSpy.mockRestore();
      }
    });

    it('clears the failure once a later startup loads its imports', async () => {
      const errorSpy = vi.spyOn(console, 'error').mockImplementation(() => {});
      const el = createUnrenderedPage();
      window.history.replaceState({}, '', '/chat');
      try {
        document.body.appendChild(el);
        await vi.waitFor(() => expect(el.v2SpaceRailLoadFailed).toBe(true));

        // The page is removed and added again, and this time the chunk loads.
        el.remove();
        vi.doUnmock('../shared/chat/chat-members.js');
        await loadLazyModules();
        document.body.appendChild(el);
        await vi.waitFor(() => expect(el.v2SpaceRailLoaded).toBe(true));

        expect(unhandled).toEqual([]);
        expect(el.v2SpaceRailLoadFailed).toBe(false);
      } finally {
        el.remove();
        errorSpy.mockRestore();
      }
    });
  });
});

describe('conversation header More menu', () => {
  it('folds the actions only when the full row would squeeze the title', async () => {
    const {
      isCompactHeaderWidth,
      HEADER_ACTION_PX,
      HEADER_TITLE_MIN_PX,
      HEADER_AGENT_CONTEXT_MIN_PX,
      HEADER_DM_HERO_PX,
    } = await import('./chat.js');
    const fits = 9 * HEADER_ACTION_PX + HEADER_TITLE_MIN_PX;
    expect(isCompactHeaderWidth(fits, 9, true)).toBe(false);
    expect(isCompactHeaderWidth(fits - 1, 9, false)).toBe(true);
    // Fewer actions fit in the same width.
    expect(isCompactHeaderWidth(fits - 1, 5, false)).toBe(false);
    // Single-row agent context + DM hero avatar reserve extra width so
    // landscape phones and tablets fold into compact mode before truncating.
    const extra = HEADER_AGENT_CONTEXT_MIN_PX + HEADER_DM_HERO_PX;
    const fitsWithContext = 8 * HEADER_ACTION_PX + HEADER_TITLE_MIN_PX + extra;
    expect(isCompactHeaderWidth(fitsWithContext, 8, true, extra)).toBe(false);
    expect(isCompactHeaderWidth(fitsWithContext - 1, 8, true, extra)).toBe(true);
    // Before the header is measured, the layout decides.
    expect(isCompactHeaderWidth(null, 9, true)).toBe(true);
    expect(isCompactHeaderWidth(null, 9, false)).toBe(false);
  });

  it('offers every folded action of an agent DM, and runs the chosen one', () => {
    (window as unknown as { __SCION_FEATURES__?: Record<string, boolean> }).__SCION_FEATURES__ = {
      'web.decisions': false,
    };
    const page = createPage();
    page.isMobileLayout = true;
    page.projectChimeOn = true;
    const conv = {
      conversationKey: 'dm:agent:a:user:u',
      projectId: 'p1',
      peerProjectId: 'p1',
      isDM: true,
      peerKind: 'agent',
      peerId: 'a',
      peerName: 'Coder',
      muted: false,
    };
    page.v2Conversation = conv;
    const actions = page.headerMoreActions(conv);
    expect(actions.map((a: { id: string }) => a.id)).toEqual([
      'search',
      'terminal',
      'graph',
      'density-dense',
      'density-comfy',
      'density-expanded',
      'promote',
      'mute',
      'chime',
      'export-md',
      'export-print',
      'export-clipboard',
    ]);
    // Mobile has back + terminal + graph + stars + search + more + members.
    expect(page.fullHeaderActionCount(conv)).toBe(7);
    // Wide desktop shows terminal + graph in the toolbar, so the More menu
    // omits them while still keeping density, promote, mute, chime, and export.
    page.isMobileLayout = false;
    expect(page.headerMoreActions(conv).map((a: { id: string }) => a.id)).toEqual([
      'density-dense',
      'density-comfy',
      'density-expanded',
      'promote',
      'mute',
      'chime',
      'export-md',
      'export-print',
      'export-clipboard',
    ]);
    expect(page.fullHeaderActionCount(conv)).toBe(6);
    (window as unknown as { __SCION_FEATURES__?: Record<string, boolean> }).__SCION_FEATURES__ = {
      'web.decisions': true,
    };
    try {
      // Agent DM counts +1 when web.decisions is on.
      expect(page.fullHeaderActionCount(conv)).toBe(7);
      // User-to-user DM never renders open decisions (+0).
      expect(page.fullHeaderActionCount({ ...conv, peerKind: 'user' })).toBe(4);
    } finally {
      delete (window as unknown as { __SCION_FEATURES__?: unknown }).__SCION_FEATURES__;
    }

    const exportMarkdown = vi.spyOn(page, 'exportMarkdown').mockImplementation(() => {});
    page.headerSheetOpen = true;
    page.runHeaderMoreAction('export-md');
    expect(exportMarkdown).toHaveBeenCalledOnce();
    expect(page.headerSheetOpen).toBe(false);
  });

  it('shows only terminal, graph, decisions, star, search, More, and members at wide width, and folds terminal/graph at narrow width', () => {
    (window as unknown as { __SCION_FEATURES__?: Record<string, boolean> }).__SCION_FEATURES__ = {
      'web.decisions': true,
      'hub.mcp_client_auth': false,
    };
    try {
      const page = createPage();
      page.isMobileLayout = false;
      page.headerWidth = 1000; // wide
      page.projectChimeOn = true;
      const conv = {
        conversationKey: 'dm:agent:a:user:u',
        projectId: 'p1',
        projectSlug: 'proj-one',
        peerProjectId: 'p1',
        threadName: '',
        defaultAgent: '',
        isDM: true,
        peerKind: 'agent',
        peerId: 'a',
        peerName: 'Coder',
        muted: false,
      };
      page.v2Conversation = conv;

      // Wide header: not compact; .header-secondary holds only terminal & graph;
      // More actions sits between Search messages and Show/Hide members.
      const wideHeader = renderToFragment(page.renderV2Conversation()).querySelector(
        '.v2-thread-header'
      );
      expect(wideHeader).not.toBeNull();
      expect(wideHeader!.classList.contains('compact')).toBe(false);

      const wideSecondaryLabels = Array.from(
        wideHeader!.querySelectorAll('.header-secondary sl-icon-button')
      ).map((b) => b.getAttribute('label'));
      expect(wideSecondaryLabels).toEqual(['Open terminal', 'Open in graph']);

      // Direct toolbar children in order (decisions, star, search, More, members).
      const wideActionChildren = Array.from(wideHeader!.querySelector('.header-actions')!.children);
      const wideSummary = wideActionChildren.map((el) => {
        if (el.classList.contains('header-secondary')) return 'secondary';
        if (el.localName === 'scion-chat-open-decisions') return 'decisions';
        if (el.localName === 'scion-chat-starred-list') return 'star';
        if (el.querySelector('sl-icon-button[name="search"]')) return 'search';
        if (el.querySelector('.header-more')) return 'more';
        if (el.classList.contains('desktop-members')) return 'desktop-members';
        if (el.classList.contains('mobile-members')) return 'mobile-members';
        return el.localName;
      });
      expect(wideSummary).toEqual([
        'secondary',
        'decisions',
        'star',
        'search',
        'more',
        'desktop-members',
        'mobile-members',
      ]);

      // Old standalone toolbar buttons must not exist anywhere in the header.
      for (const removedLabel of [
        'Display density',
        'Promote to thread',
        'Mute conversation',
        'Unmute conversation',
        'Options',
        'Export conversation',
        'MCP Authorization',
      ]) {
        expect(
          wideHeader!.querySelector(`sl-icon-button[label="${removedLabel}"]`),
          `removed toolbar button: ${removedLabel}`
        ).toBeNull();
      }

      // Moved items are reachable in the always-present More menu.
      const wideMenuValues = Array.from(
        wideHeader!.querySelectorAll('.header-more sl-menu-item')
      ).map((item) => item.getAttribute('value'));
      expect(wideMenuValues).toEqual([
        'density-dense',
        'density-comfy',
        'density-expanded',
        'promote',
        'mute',
        'chime',
        'export-md',
        'export-print',
        'export-clipboard',
      ]);

      // Narrow header: compact class hides .header-secondary (terminal & graph),
      // removes the header Search button, and folds search, terminal & graph into More.
      page.headerWidth = 300;
      const narrowHeader = renderToFragment(page.renderV2Conversation()).querySelector(
        '.v2-thread-header'
      );
      expect(narrowHeader!.classList.contains('compact')).toBe(true);
      expect(narrowHeader!.querySelector('sl-icon-button[name="search"]')).toBeNull();
      const narrowMenuValues = Array.from(
        narrowHeader!.querySelectorAll('.header-more sl-menu-item')
      ).map((item) => item.getAttribute('value'));
      expect(narrowMenuValues).toEqual([
        'search',
        'terminal',
        'graph',
        'density-dense',
        'density-comfy',
        'density-expanded',
        'promote',
        'mute',
        'chime',
        'export-md',
        'export-print',
        'export-clipboard',
      ]);
      // Decisions, star, search, More, and members remain outside .header-secondary.
      expect(narrowHeader!.querySelector('scion-chat-open-decisions')).not.toBeNull();
      expect(narrowHeader!.querySelector('scion-chat-starred-list')).not.toBeNull();
      expect(narrowHeader!.querySelector('sl-icon-button[label="Search messages"]')).toBeNull();
      expect(narrowHeader!.querySelector('.header-more')).not.toBeNull();
      expect(narrowHeader!.querySelector('.desktop-members')).not.toBeNull();
    } finally {
      delete (window as unknown as { __SCION_FEATURES__?: unknown }).__SCION_FEATURES__;
    }
  });

  it('preserves existing gating for More menu items across conversation types and feature flags', () => {
    const page = createPage();
    page.isMobileLayout = false;
    page.headerWidth = 1000;

    // User-to-user DM without projectId: only density, mute, and export.
    const userDM = {
      conversationKey: 'dm:user:u2:user:u1',
      projectId: '',
      projectSlug: '',
      threadName: '',
      defaultAgent: '',
      isDM: true,
      peerKind: 'user',
      peerId: 'u2',
      peerName: 'Ada',
      muted: false,
    };
    page.v2Conversation = userDM;
    expect(page.headerMoreActions(userDM).map((a: { id: string }) => a.id)).toEqual([
      'density-dense',
      'density-comfy',
      'density-expanded',
      'mute',
      'export-md',
      'export-print',
      'export-clipboard',
    ]);

    // Group thread without default agent: density, chime, and export (no promote, no mute).
    const thread = {
      conversationKey: 'thread:p1:general',
      projectId: 'p1',
      projectSlug: 'p1',
      threadName: 'general',
      defaultAgent: '',
      isDM: false,
      peerKind: 'user',
      peerId: '',
      peerName: '',
    };
    page.v2Conversation = thread;
    expect(page.headerMoreActions(thread).map((a: { id: string }) => a.id)).toEqual([
      'density-dense',
      'density-comfy',
      'density-expanded',
      'chime',
      'export-md',
      'export-print',
      'export-clipboard',
    ]);

    // Agent DM with web.mcp_client_auth enabled surfaces MCP Authorization in the More menu only.
    const agentDM = {
      conversationKey: 'dm:agent:a:user:u',
      projectId: 'p1',
      peerProjectId: 'p1',
      threadName: '',
      defaultAgent: '',
      isDM: true,
      peerKind: 'agent',
      peerId: 'a',
      peerName: 'Coder',
      muted: false,
    };
    page.v2Conversation = agentDM;
    (window as unknown as { __SCION_FEATURES__?: Record<string, boolean> }).__SCION_FEATURES__ = {
      'hub.mcp_client_auth': true,
    };
    try {
      expect(page.headerMoreActions(agentDM).map((a: { id: string }) => a.id)).toContain(
        'mcp-auth'
      );
      const header = renderToFragment(page.renderV2Conversation()).querySelector(
        '.v2-thread-header'
      );
      expect(header?.querySelector('.header-secondary [label="MCP Authorization"]')).toBeNull();
    } finally {
      delete (window as unknown as { __SCION_FEATURES__?: unknown }).__SCION_FEATURES__;
    }
  });

  it('persists density dropdown selections and supports mobile default + explicit switching', async () => {
    localStorage.removeItem('scion.chat.density');
    const page = createPage();
    document.body.appendChild(page);
    try {
      await page.updateComplete;
      const conv = {
        conversationKey: 'thread:p1:general',
        projectId: 'p1',
        projectSlug: 'p1',
        threadName: 'general',
        defaultAgent: '',
        isDM: false,
        peerName: '',
        peerId: '',
        peerKind: 'user' as const,
      };
      page.isMobileLayout = false;
      page.v2Conversation = conv;
      await page.updateComplete;

      // Unset on desktop: no data-density attribute (falls back to :host dense),
      // and Dense is marked checked in the toolbar menu.
      expect(page.getAttribute('data-density')).toBeNull();
      expect(page.checkedDensity()).toBe('dense');

      // Unset on mobile: uses the +15% mobile default scale, so none of the
      // three explicit tiers is marked checked until chosen.
      page.isMobileLayout = true;
      expect(page.checkedDensity()).toBeNull();
      const mobileInitial = page
        .headerMoreActions(conv)
        .filter((a: { id: string }) => a.id.startsWith('density-'));
      expect(mobileInitial.every((a: { checked?: boolean }) => a.checked === false)).toBe(true);

      // Selecting Expanded via the mobile More sheet persists and marks it checked.
      page.runHeaderMoreAction('density-expanded');
      await page.updateComplete;
      expect(page.getAttribute('data-density')).toBe('expanded');
      expect(localStorage.getItem('scion.chat.density')).toBe('expanded');
      const mobileAfter = page
        .headerMoreActions(conv)
        .filter((a: { id: string }) => a.id.startsWith('density-'));
      expect(mobileAfter.map((a: { id: string; checked?: boolean }) => [a.id, a.checked])).toEqual([
        ['density-dense', false],
        ['density-comfy', false],
        ['density-expanded', true],
      ]);

      // Selecting Dense explicitly on mobile persists 'dense' and reflects data-density="dense".
      page.runHeaderMoreAction('density-dense');
      await page.updateComplete;
      expect(page.getAttribute('data-density')).toBe('dense');
      expect(localStorage.getItem('scion.chat.density')).toBe('dense');

      // Selecting Comfortable via the More dropdown menu works and persists.
      page.isMobileLayout = false;
      await page.updateComplete;
      const moreMenu = page.shadowRoot?.querySelector('.header-more sl-menu');
      expect(moreMenu).not.toBeNull();
      const comfyItem = moreMenu?.querySelector('sl-menu-item[value="density-comfy"]');
      expect(comfyItem).not.toBeNull();
      moreMenu!.dispatchEvent(
        new CustomEvent('sl-select', { detail: { item: comfyItem }, bubbles: true, composed: true })
      );
      await page.updateComplete;
      expect(page.getAttribute('data-density')).toBe('comfy');
      expect(localStorage.getItem('scion.chat.density')).toBe('comfy');

      // Restoring persisted 'expanded' on mount sets data-density="expanded".
      localStorage.setItem('scion.chat.density', 'expanded');
      const restored = createPage();
      document.body.appendChild(restored);
      try {
        await restored.updateComplete;
        expect(restored.getAttribute('data-density')).toBe('expanded');
      } finally {
        restored.remove();
      }

      // Invalid persisted values are ignored so defaults stay intact.
      localStorage.setItem('scion.chat.density', 'bogus');
      const fallback = createPage();
      document.body.appendChild(fallback);
      try {
        await fallback.updateComplete;
        expect(fallback.getAttribute('data-density')).toBeNull();
      } finally {
        fallback.remove();
      }
    } finally {
      page.remove();
      localStorage.removeItem('scion.chat.density');
    }
  });

  it('keeps the active density item checked when Shoelace pre-toggles it before sl-select', async () => {
    localStorage.removeItem('scion.chat.density');
    const page = createPage();
    document.body.appendChild(page);
    try {
      await page.updateComplete;
      page.isMobileLayout = false;
      page.v2Conversation = {
        conversationKey: 'thread:p1:general',
        projectId: 'p1',
        projectSlug: 'p1',
        threadName: 'general',
        defaultAgent: '',
        isDM: false,
        peerName: '',
        peerId: '',
        peerKind: 'user' as const,
      };
      await page.updateComplete;

      // Header More dropdown: re-clicking the already-active density item
      // while unset on desktop (already checked as the desktop default).
      // Simulate Shoelace 2.x flipping checked to false before firing sl-select.
      const moreMenu = page.shadowRoot?.querySelector('.header-more sl-menu');
      expect(moreMenu).not.toBeNull();
      const moreDenseItem = moreMenu?.querySelector('sl-menu-item[value="density-dense"]') as
        | (HTMLElement & { checked?: boolean })
        | null;
      expect(moreDenseItem).not.toBeNull();
      expect(moreDenseItem!.hasAttribute('checked')).toBe(true);
      moreDenseItem!.checked = false;
      moreDenseItem!.removeAttribute('checked');
      moreMenu!.dispatchEvent(
        new CustomEvent('sl-select', {
          detail: { item: moreDenseItem },
          bubbles: true,
          composed: true,
        })
      );
      await page.updateComplete;
      expect(moreDenseItem!.checked).toBe(true);
      expect(moreDenseItem!.hasAttribute('checked')).toBe(true);
    } finally {
      page.remove();
      localStorage.removeItem('scion.chat.density');
    }
  });

  it('orders mobile default scale before explicit density overrides in CSS', async () => {
    const { ScionPageChat } = await import('./chat.js');
    const stylesText = Array.isArray(ScionPageChat.styles)
      ? ScionPageChat.styles.map((s) => s.cssText).join('\n')
      : ScionPageChat.styles.cssText;
    const mobileDefaultIdx = stylesText.indexOf('--chat-fs-lg: 1.21875rem');
    const denseAttrIdx = stylesText.indexOf(":host([data-density='dense'])");
    const comfyAttrIdx = stylesText.indexOf(":host([data-density='comfy'])");
    const expandedAttrIdx = stylesText.indexOf(":host([data-density='expanded'])");
    expect(mobileDefaultIdx).toBeGreaterThan(-1);
    expect(denseAttrIdx).toBeGreaterThan(mobileDefaultIdx);
    expect(comfyAttrIdx).toBeGreaterThan(mobileDefaultIdx);
    expect(expandedAttrIdx).toBeGreaterThan(mobileDefaultIdx);
    expect(stylesText).toContain('--chat-fs-lg: 1.3125rem');
  });

  it('stops watching the header width once the page is removed', async () => {
    const instances: { targets: Element[]; disconnects: number }[] = [];
    const original = globalThis.ResizeObserver;
    globalThis.ResizeObserver = class {
      private readonly record = { targets: [] as Element[], disconnects: 0 };
      constructor() {
        instances.push(this.record);
      }
      observe(target: Element): void {
        this.record.targets.push(target);
      }
      unobserve(): void {}
      disconnect(): void {
        this.record.disconnects++;
      }
    } as unknown as typeof ResizeObserver;
    try {
      const page = createPage();
      // Only the header watch is under test: skip the lazy imports and the
      // full render a mount would start.
      page.initV2 = vi.fn(() => Promise.resolve());
      page.render = () => html`<div class="v2-thread-header"></div>`;
      document.body.appendChild(page);
      await page.updateComplete;
      const watch = instances.find((r) =>
        r.targets.some((t) => t.classList.contains('v2-thread-header'))
      );
      expect(watch, 'the header is watched while mounted').toBeDefined();
      const before = watch!.disconnects;

      page.remove();

      expect(watch!.disconnects).toBe(before + 1);
      expect(page._headerResizeObserver).toBeNull();
      expect(page._observedHeader).toBeNull();
    } finally {
      globalThis.ResizeObserver = original;
      document.body.innerHTML = '';
    }
  });
});

describe('chat page — thread and scroll position across mode switches', () => {
  const THREAD_ANCHOR = {
    conversationKey: 'topic-1',
    pinnedToBottom: false,
    messageId: 'm4',
    offset: -20,
  };
  const AGENT_ID = '11111111-1111-4111-8111-111111111111';
  const USER_ID = '99999999-9999-4999-8999-999999999999';
  const AGENT_DM_KEY = `dm:agent:${AGENT_ID}:user:${USER_ID}`;

  afterEach(() => {
    // Detaching a page hands its position over, so clear the memory after.
    document.body.innerHTML = '';
    takeChatScrollAnchor();
    window.history.replaceState({}, '', '/');
  });

  it('a mounting page takes the handed-over position, once', () => {
    rememberChatScrollAnchor(THREAD_ANCHOR);
    const el = createPage();
    // Only the connect/disconnect hand-over is under test: skip the lazy
    // rail/members imports, route parse and full render a mount would start
    // (this file's module mocks cannot support the rendered children).
    el.initV2 = vi.fn(() => Promise.resolve());
    el.render = () => nothing;
    window.history.replaceState({}, '', '/chat/alpha/topic-1');
    document.body.appendChild(el);
    expect(el._pendingScrollRestore).toEqual(THREAD_ANCHOR);
    expect(takeChatScrollAnchor()).toBeNull();
  });

  it('offers the position to the thread only for the conversation it belongs to', () => {
    const el = createPage();
    el._pendingScrollRestore = THREAD_ANCHOR;
    expect(el.scrollRestoreFor('topic-1')).toBe(THREAD_ANCHOR);
    expect(el.scrollRestoreFor(AGENT_DM_KEY)).toBeNull();
  });

  it('drops the position when the route opens another conversation (terminal chat button)', () => {
    const el = createPage();
    el.pageData = { user: { id: USER_ID } };
    el._pendingScrollRestore = THREAD_ANCHOR;
    window.history.replaceState({}, '', `/chat/dm/${encodeURIComponent(AGENT_DM_KEY)}`);
    el.parseV2Route();
    expect(el.v2Conversation).toMatchObject({ conversationKey: AGENT_DM_KEY, isDM: true });
    el.willUpdate(new Map([['v2Conversation', null]]));
    expect(el._pendingScrollRestore).toBeNull();
    expect(el.scrollRestoreFor('topic-1')).toBeNull();
  });

  it('keeps the position while the same conversation is shown', () => {
    const el = createPage();
    el._pendingScrollRestore = THREAD_ANCHOR;
    el.v2Conversation = { conversationKey: 'topic-1', projectId: 'p1' };
    el.willUpdate(new Map([['v2Conversation', null]]));
    expect(el._pendingScrollRestore).toBe(THREAD_ANCHOR);
  });

  it('stops offering the position once a thread has taken it (search close re-mounts the thread)', () => {
    const el = createPage();
    el._pendingScrollRestore = THREAD_ANCHOR;
    // Some other anchor object being reported leaves this one alone.
    el.handleScrollRestoreConsumed(
      new CustomEvent('scroll-restore-consumed', { detail: { ...THREAD_ANCHOR } })
    );
    expect(el._pendingScrollRestore).toBe(THREAD_ANCHOR);
    el.handleScrollRestoreConsumed(
      new CustomEvent('scroll-restore-consumed', { detail: THREAD_ANCHOR })
    );
    expect(el._pendingScrollRestore).toBeNull();
    // The thread element built when search closes is offered nothing.
    expect(el.scrollRestoreFor('topic-1')).toBeNull();
  });

  it('the rendered thread reporting it took the position clears it on the page', () => {
    const el = createPage();
    el.v2Conversation = {
      conversationKey: 'topic-1',
      projectId: 'p1',
      projectSlug: 'alpha',
      threadName: 'one',
      defaultAgent: '',
      isDM: false,
      peerName: '',
      peerId: '',
      peerKind: 'user',
    };
    el._pendingScrollRestore = THREAD_ANCHOR;
    const thread = renderToFragment(el.renderV2Conversation()).querySelector(
      'scion-chat-thread'
    ) as HTMLElement & { restoreScrollAnchor: unknown };
    expect(thread.restoreScrollAnchor).toBe(THREAD_ANCHOR);
    thread.dispatchEvent(new CustomEvent('scroll-restore-consumed', { detail: THREAD_ANCHOR }));
    expect(el.scrollRestoreFor('topic-1')).toBeNull();
  });

  it("hands the open thread's live position to the next page", () => {
    const el = createPage();
    const live = { ...THREAD_ANCHOR, messageId: 'm7', offset: 3 };
    Object.defineProperty(el, 'shadowRoot', {
      value: { querySelector: () => ({ scrollAnchor: live }) },
    });
    el._pendingScrollRestore = THREAD_ANCHOR;
    el.handOverScrollPosition();
    expect(takeChatScrollAnchor()).toEqual(live);
    expect(el._pendingScrollRestore).toBeNull();
  });

  it('passes on a handed-over position it never got to apply', () => {
    const el = createPage();
    el._pendingScrollRestore = THREAD_ANCHOR;
    el.handOverScrollPosition();
    expect(takeChatScrollAnchor()).toEqual(THREAD_ANCHOR);
  });

  it('records an in-place thread switch with the router, keeping the page title', async () => {
    // Detached on purpose: a full mount renders the thread and its children,
    // which this file's module mocks cannot support. The title re-apply
    // only checks `isConnected`, so report connected and wire the listener
    // connectedCallback would add.
    const el = createPage();
    Object.defineProperty(el, 'isConnected', { value: true });
    el.addEventListener(PAGE_TITLE_EVENT, el._onOwnPageTitle);
    window.history.replaceState({}, '', '/chat');
    const titles: string[][] = [];
    el.addEventListener(PAGE_TITLE_EVENT, (e: Event) =>
      titles.push((e as CustomEvent<{ segments: string[] }>).detail.segments)
    );
    el.navigateToThread({
      conversationKey: 'topic-2',
      projectId: 'p1',
      projectSlug: 'alpha',
      threadName: 'design',
    });
    expect(pushRoute).toHaveBeenLastCalledWith('/chat/alpha/topic-2');
    await vi.waitFor(() => expect(titles.length).toBeGreaterThanOrEqual(2));
    expect(titles[titles.length - 1]).toEqual(['#design', 'Chat']);
  });
});

describe('chat page — late conversation switches while composing', () => {
  const DM_KEY = 'dm:agent:agent-1:user:user-me';
  const NEW_TOPIC = { id: 'topic-9', projectId: 'p1', name: 'promoted <b>name</b>' };

  /** A page showing the agent DM, whose thread reports `composing`. */
  function pageOnDM(composing: boolean): any {
    const el = createPage();
    el._projectIdToSlug.set('p1', 'alpha');
    el.v2Conversation = { conversationKey: DM_KEY, isDM: true, peerId: 'agent-1', projectId: '' };
    Object.defineProperty(el, 'shadowRoot', {
      value: {
        querySelector: (sel: string) =>
          sel === 'scion-chat-thread' ? { isComposing: composing } : null,
      },
    });
    return el;
  }

  function promoted(oldConversationKey = DM_KEY): CustomEvent {
    return new CustomEvent('chat-dm-promoted', {
      detail: { data: { oldConversationKey, newTopic: NEW_TOPIC } },
    });
  }

  afterEach(() => {
    document.body.innerHTML = '';
    window.history.replaceState({}, '', '/');
  });

  it('a promotion pushed while typing in the DM leaves the user there, with a link', () => {
    const el = pageOnDM(true);
    window.history.replaceState({}, '', `/chat/dm/${encodeURIComponent(DM_KEY)}`);
    el.handleDMPromoted(promoted());

    expect(el.v2Conversation.conversationKey).toBe(DM_KEY);
    expect(window.location.pathname).toBe(`/chat/dm/${encodeURIComponent(DM_KEY)}`);
    const link = document.querySelector('.dm-promoted-toast a') as HTMLAnchorElement;
    expect(link.getAttribute('href')).toBe('/chat/alpha/topic-9');
    // The thread name is user content: rendered as text, never as markup.
    expect(link.textContent).toBe('Open #promoted <b>name</b>');
    expect(document.querySelector('.dm-promoted-toast b')).toBeNull();
    // It stays until dismissed: the user was busy typing.
    expect((document.querySelector('.dm-promoted-toast') as any).duration).toBe(Infinity);
  });

  it('a newer promotion replaces the link toast rather than stacking', () => {
    const el = pageOnDM(true);
    el.handleDMPromoted(promoted());
    el.handleDMPromoted(promoted());
    expect(document.querySelectorAll('.dm-promoted-toast')).toHaveLength(1);
  });

  it('the link toast goes away once the user moves to another conversation', () => {
    const el = pageOnDM(true);
    el.handleDMPromoted(promoted());
    expect(document.querySelector('.dm-promoted-toast')).not.toBeNull();
    const previous = el.v2Conversation;
    el.v2Conversation = { conversationKey: 'topic-3', projectId: 'p1' };
    el.willUpdate(new Map([['v2Conversation', previous]]));
    expect(document.querySelector('.dm-promoted-toast')).toBeNull();
  });

  it('the link toast survives a same-conversation update such as a mute toggle', () => {
    const el = pageOnDM(true);
    el.handleDMPromoted(promoted());
    const previous = el.v2Conversation;
    el.v2Conversation = { ...previous, muted: true };
    el.willUpdate(new Map([['v2Conversation', previous]]));
    expect(document.querySelector('.dm-promoted-toast')).not.toBeNull();
  });

  it('the link toast goes away with the page', () => {
    const el = pageOnDM(true);
    el.handleDMPromoted(promoted());
    el.disconnectedCallback();
    expect(document.querySelector('.dm-promoted-toast')).toBeNull();
  });

  it("this page's own promotion still moves the user even with a draft", () => {
    const el = pageOnDM(true);
    el.promoteLoading = true; // the promote POST has not resolved yet
    const toast = vi.spyOn(el, 'showPromoteToast').mockImplementation(() => {});
    el.handleDMPromoted(promoted());
    expect(el.v2Conversation.conversationKey).toBe('topic-9');
    expect(document.querySelector('.dm-promoted-toast')).toBeNull();
    expect(toast).toHaveBeenCalledTimes(1);
  });

  it('a promotion of the DM on screen moves an idle user to the new thread', () => {
    const el = pageOnDM(false);
    const toast = vi.spyOn(el, 'showPromoteToast').mockImplementation(() => {});
    el.handleDMPromoted(promoted());
    expect(el.v2Conversation.conversationKey).toBe('topic-9');
    expect(toast).toHaveBeenCalledWith('Conversation promoted to #promoted <b>name</b>', 'success');
    expect(pushRoute).toHaveBeenLastCalledWith('/chat/alpha/topic-9');
    expect(document.querySelector('.dm-promoted-toast')).toBeNull();
  });

  it('a promotion of some other DM changes nothing', () => {
    const el = pageOnDM(false);
    el.handleDMPromoted(promoted('dm:agent:agent-2:user:user-me'));
    expect(el.v2Conversation.conversationKey).toBe(DM_KEY);
  });

  it('a peer-ID DM route still resolving does not pull the user out of a thread they opened', async () => {
    // The DM list has no match and the user ID is not cached, so the lookup
    // waits on /auth/me — the slow path that used to land late.
    let releaseMe: () => void = () => {};
    vi.mocked(apiFetch).mockImplementation(async (path: string) => {
      if (path === '/api/v1/chat/dms') {
        return new Response(JSON.stringify({ dms: [] }), { status: 200 });
      }
      if (path === '/api/v1/auth/me') {
        await new Promise<void>((resolve) => (releaseMe = resolve));
        return new Response(JSON.stringify({ id: 'user-me' }), { status: 200 });
      }
      return new Response('{}', { status: 200 });
    });
    // Calls from earlier tests must not satisfy the wait for /auth/me below.
    vi.mocked(apiFetch).mockClear();
    const el = createPage();
    const lookups = trackAsyncCalls(el, 'resolveDMByPeerId');
    el.pageData = {};
    window.history.replaceState({}, '', '/chat/dm/agent-1');
    el.parseV2Route();
    // The lookup has reached the held user request.
    await vi.waitFor(() => expect(apiFetch).toHaveBeenCalledWith('/api/v1/auth/me'));
    // The user picks a thread from the rail and starts typing in it.
    el.navigateToThread({
      conversationKey: 'topic-2',
      projectId: 'p1',
      projectSlug: 'alpha',
      threadName: 'two',
    });

    releaseMe();
    await lookups.settled();

    expect(el.v2Conversation.conversationKey).toBe('topic-2');
    expect(window.location.pathname).toBe('/chat/alpha/topic-2');
  });
});

describe('chat page — thread default agent resolution', () => {
  const AGENT_ID = '3f2a9c1e-7b4d-4e8a-9c2f-1a2b3c4d5e6f';

  function pageWithAgents(): any {
    const el = createPage();
    el.v2AgentMembers = [
      { id: AGENT_ID, kind: 'agent', displayName: 'Code Writer', slug: 'coder' },
      { id: 'agent-2', kind: 'agent', displayName: 'Review Bot', slug: 'reviewer' },
      { id: 'agent-3', kind: 'agent', displayName: 'coder-ish' },
    ];
    return el;
  }

  it('names the default agent for the header tooltip by ID, slug, or name', () => {
    const el = pageWithAgents();
    expect(el.resolveDefaultAgentName(AGENT_ID)).toBe('Code Writer');
    expect(el.resolveDefaultAgentName('reviewer')).toBe('Review Bot');
    expect(el.resolveDefaultAgentName('coder-ish')).toBe('coder-ish');
    expect(el.resolveDefaultAgentName('gone')).toBe('gone');
    expect(el.resolveDefaultAgentName('')).toBe('');
  });

  it('resolves the members-panel pin slug by ID, slug, or name', () => {
    const el = pageWithAgents();
    expect(el.resolveDefaultAgentSlug(AGENT_ID)).toBe('coder');
    expect(el.resolveDefaultAgentSlug('reviewer')).toBe('reviewer');
    expect(el.resolveDefaultAgentSlug('Review Bot')).toBe('reviewer');
    expect(el.resolveDefaultAgentSlug('gone')).toBe('gone');
    expect(el.resolveDefaultAgentSlug('')).toBe('');
  });

  it('prefers a slug match over another agent whose name equals the slug', () => {
    const el = createPage();
    el.v2AgentMembers = [
      { id: 'agent-a', kind: 'agent', displayName: 'helper', slug: 'a-slug' },
      { id: 'agent-b', kind: 'agent', displayName: 'Helper Prime', slug: 'helper' },
    ];
    expect(el.resolveDefaultAgentId('helper')).toBe('agent-b');
    expect(el.resolveDefaultAgentName('helper')).toBe('Helper Prime');
  });
});

describe('chat page — cross-conversation star jump closes search', () => {
  it('clears v2SearchActive before navigating to a starred message in another conversation', async () => {
    vi.mocked(apiFetch).mockImplementation((path: string) => {
      if (path === '/api/v1/chat/stars/msg-other') {
        return Promise.resolve(
          new Response(
            JSON.stringify({
              messageId: 'msg-other',
              conversationKey: 'topic-2',
              permalink: '/chat/alpha/topic-2?msg=msg-other',
            }),
            { status: 200 }
          )
        );
      }
      return Promise.resolve(new Response('{}', { status: 200 }));
    });
    vi.mocked(navigateTo).mockClear();

    const el = createPage();
    el.v2Conversation = { conversationKey: 'topic-1', projectId: 'p1', isDM: false };
    el.v2SearchActive = true;

    await el.openStarredMessage('msg-other', 'topic-1');

    expect(el.v2SearchActive).toBe(false);
    expect(navigateTo).toHaveBeenCalledWith('/chat/alpha/topic-2?msg=msg-other');
  });

  it('routes handleOpenDecisionOpen through jumpToMessage (scrollToMessageById and openInFullContext)', async () => {
    const scrollToMessageById = vi.fn().mockResolvedValue(undefined);
    const openInFullContext = vi.fn();
    const threadStub = { scrollToMessageById, openInFullContext, jumpSequence: 0 };

    const el = createPage();
    el.v2Conversation = { conversationKey: 'topic-1', projectId: 'p1', isDM: false };
    el.v2SearchActive = true;
    Object.defineProperty(el, 'updateComplete', { get: () => Promise.resolve(true) });
    Object.defineProperty(el, 'shadowRoot', {
      value: {
        querySelector: (sel: string) => (sel === 'scion-chat-thread' ? threadStub : null),
      },
    });

    // Normal full-context branch -> scrollToMessageById(id, true, true).
    el.handleOpenDecisionOpen(
      new CustomEvent('open-decision-open', { detail: { messageId: 'msg-dec-1' } })
    );
    await flush();
    expect(el.v2SearchActive).toBe(false);
    expect(scrollToMessageById).toHaveBeenCalledWith('msg-dec-1', true, true);
    expect(openInFullContext).not.toHaveBeenCalled();

    // Starred-only centre branch -> openInFullContext(id).
    scrollToMessageById.mockClear();
    el.centerMessageFilter = 'starred';
    el.handleOpenDecisionOpen(
      new CustomEvent('open-decision-open', { detail: { messageId: 'msg-dec-2' } })
    );
    await flush();
    expect(openInFullContext).toHaveBeenCalledWith('msg-dec-2');
    expect(scrollToMessageById).not.toHaveBeenCalled();
  });

  it('routes same-conversation openStarredMessage through jumpToMessage', async () => {
    vi.mocked(apiFetch).mockImplementation((path: string) => {
      if (path === '/api/v1/chat/stars/msg-same') {
        return Promise.resolve(
          new Response(
            JSON.stringify({
              messageId: 'msg-same',
              conversationKey: 'topic-1',
              permalink: '/chat/alpha/topic-1?msg=msg-same',
            }),
            { status: 200 }
          )
        );
      }
      return Promise.resolve(new Response('{}', { status: 200 }));
    });
    vi.mocked(navigateTo).mockClear();

    const scrollToMessageById = vi.fn().mockResolvedValue(undefined);
    const openInFullContext = vi.fn();
    const threadStub = { scrollToMessageById, openInFullContext, jumpSequence: 0 };

    const el = createPage();
    el.v2Conversation = { conversationKey: 'topic-1', projectId: 'p1', isDM: false };
    el.v2SearchActive = true;
    Object.defineProperty(el, 'updateComplete', { get: () => Promise.resolve(true) });
    Object.defineProperty(el, 'shadowRoot', {
      value: {
        querySelector: (sel: string) => (sel === 'scion-chat-thread' ? threadStub : null),
      },
    });

    await el.openStarredMessage('msg-same', 'topic-1');

    expect(el.v2SearchActive).toBe(false);
    expect(navigateTo).not.toHaveBeenCalled();
    expect(scrollToMessageById).toHaveBeenCalledWith('msg-same', true, true);
  });

  it('anchors the More actions dropdown directly on sl-icon-button instead of a display:contents sl-tooltip', () => {
    const el = createPage();
    el.isMobileLayout = false;
    el.v2Conversation = {
      conversationKey: 'topic-1',
      projectId: 'p1',
      threadName: 'general',
      isDM: false,
    };

    const header = renderToFragment(el.renderV2Conversation()).querySelector('.v2-thread-header');
    expect(header).not.toBeNull();
    // No sl-tooltip may serve as a dropdown slot="trigger" (sl-tooltip uses display: contents).
    expect(header?.querySelector('sl-tooltip[slot="trigger"]')).toBeNull();

    const trigger = header?.querySelector(
      'sl-dropdown.header-more > sl-icon-button[slot="trigger"][name="three-dots-vertical"][label="More actions"]'
    );
    expect(trigger).not.toBeNull();

    const dropdown = trigger?.closest('sl-dropdown') as HTMLElement | null;
    expect(dropdown).not.toBeNull();
    expect(dropdown?.getAttribute('placement')).toBe('bottom-end');

    const tooltip = dropdown?.parentElement as
      | (HTMLElement & { disabled?: boolean; open?: boolean; hide?: () => Promise<void> })
      | null;
    expect(tooltip?.localName).toBe('sl-tooltip');
    expect(tooltip?.getAttribute('content')).toBe('More actions');

    // Opening the dropdown disables/hides the wrapping tooltip; closing re-enables it.
    const hideSpy = vi.fn().mockResolvedValue(undefined);
    tooltip!.hide = hideSpy;
    tooltip!.open = true;
    dropdown!.dispatchEvent(new Event('sl-show', { bubbles: true }));
    expect(tooltip!.disabled).toBe(true);
    expect(hideSpy).toHaveBeenCalledOnce();

    dropdown!.dispatchEvent(new Event('sl-hide', { bubbles: true }));
    expect(tooltip!.disabled).toBe(false);
    expect(tooltip!.open).toBe(false);
  });

  it('skips legacy startPresenceHeartbeat when hub.user_presence is enabled and handles user-presence-updated states', () => {
    const el = createPage();
    el._presenceProjectIds = ['p1'];
    el.v2HumanMembers = [
      { id: 'u1', kind: 'user', displayName: 'Alice', presenceState: '' },
      { id: 'u2', kind: 'user', displayName: 'Bob', presenceState: 'active' },
    ];

    vi.mocked(apiFetch).mockClear();
    setServerFlags({ 'hub.user_presence': true });
    try {
      el.startPresenceHeartbeat();
      expect(apiFetch).not.toHaveBeenCalledWith('/api/v1/chat/presence', expect.anything());
    } finally {
      resetServerFlagStateForTests();
      el.stopPresenceHeartbeat();
    }

    // Active -> Away -> Offline updates v2HumanMembers in place.
    el.handlePresenceUpdated(
      new CustomEvent('user-presence-updated', {
        detail: { data: { projectId: 'p1', userId: 'u1', state: 'active' } },
      })
    );
    expect(el.v2HumanMembers[0].presenceState).toBe('active');

    el.handlePresenceUpdated(
      new CustomEvent('user-presence-updated', {
        detail: { data: { projectId: 'p1', userId: 'u1', state: 'away' } },
      })
    );
    expect(el.v2HumanMembers[0].presenceState).toBe('away');

    el.handlePresenceUpdated(
      new CustomEvent('user-presence-updated', {
        detail: { data: { projectId: 'p1', userId: 'u1', state: 'offline' } },
      })
    );
    expect(el.v2HumanMembers[0].presenceState).toBe('');
  });
});
