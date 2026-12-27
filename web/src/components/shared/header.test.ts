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
 * Tests for the project-context helpers used by the dashboard ↔ chat mode
 * switch in scion-header. These are pure functions — no DOM needed.
 */

import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';

// Mounting <scion-header> also mounts its tray child
// (<scion-notification-tray>), which fetches on connect —
// stubbed here so the DOM-mounting tests below don't make real network
// calls. Mocked by resolved path, so this also covers the trays' own import
// of the same module.
vi.mock('../../client/api.js', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../../client/api.js')>();
  return {
    ...actual,
    apiFetch: vi.fn(() => Promise.resolve(new Response('{}', { status: 200 }))),
  };
});

import {
  formatBadgeCount,
  preloadHeaderTerminalsMenu,
  projectIdFromDashboardPath,
  projectIdFromChatSpacePath,
  slugFromChatPath,
  type ScionHeader,
} from './header.js';
import { CHAT_UNREAD_COUNT_EVENT, chatUnread } from '../../client/chat-unread.js';
import { getVoiceProactiveStore } from '../../client/voice-proactive.js';
import {
  TERMINAL_DROPDOWN_SELECT_EVENT,
  TERMINAL_SESSION_COUNT_EVENT,
  publishTerminalWorkspaceSnapshot,
  resetTerminalWorkspaceEventsForTests,
  setAgentPageCurrentAgent,
  setChatCurrentAgent,
  type TerminalDropdownSelectDetail,
} from '../../client/terminal-workspace-events.js';
import { dispatchTeardown } from '../../utils/auth.js';
import { resetServerFlagStateForTests, setServerFlags } from '../../utils/feature-flags.js';
import { TOUCH_PRIMARY_QUERY } from '../../utils/input-modality.js';
import { CHAT_PALETTE_OPEN_REQUEST_EVENT } from '../../client/chat-palette-events.js';
import {
  GRAPH_PALETTE_AVAILABILITY_EVENT,
  GRAPH_PALETTE_OPEN_REQUEST_EVENT,
  setGraphPaletteAvailable,
} from '../../client/graph-palette-events.js';
import type { User } from '../../shared/types.js';
import { apiFetch } from '../../client/api.js';
import { stateManager } from '../../client/state.js';
import { setViewModeShortcutsEnabled } from '../../client/view-mode-shortcuts.js';
import { VOICE_MODE_FLAG } from '../../utils/feature-flags.js';
import {
  publishVoiceChromeSnapshot,
  resetVoiceEventsStateForTests,
  setVoiceCapabilities,
  setVoicePreferences,
} from '../../client/voice-events.js';
import './voice-mic-button.js';
import type { ScionVoiceMicButton } from './voice-mic-button.js';
import {
  loadVoiceController,
  resetVoiceLoaderForTests,
  type VoiceControllerModule,
} from '../../client/voice-controller-loader.js';

describe('projectIdFromDashboardPath', () => {
  it('extracts the project ID from /projects/:id', () => {
    expect(projectIdFromDashboardPath('/projects/abc-123')).toBe('abc-123');
  });

  it('extracts the project ID from /projects/:id/settings', () => {
    expect(projectIdFromDashboardPath('/projects/abc-123/settings')).toBe('abc-123');
  });

  it('extracts the project ID from /projects/:id/schedules', () => {
    expect(projectIdFromDashboardPath('/projects/abc-123/schedules')).toBe('abc-123');
  });

  it('extracts the project ID from /projects/:id/metrics', () => {
    expect(projectIdFromDashboardPath('/projects/abc-123/metrics')).toBe('abc-123');
  });

  it('returns null for /projects/new (creation form)', () => {
    expect(projectIdFromDashboardPath('/projects/new')).toBeNull();
  });

  it('returns null for /projects (list page)', () => {
    expect(projectIdFromDashboardPath('/projects')).toBeNull();
  });

  it('returns null for the root path', () => {
    expect(projectIdFromDashboardPath('/')).toBeNull();
  });

  it('returns null for unrelated paths', () => {
    expect(projectIdFromDashboardPath('/agents/foo')).toBeNull();
    expect(projectIdFromDashboardPath('/chat')).toBeNull();
  });

  it('ignores query parameters and hash fragments', () => {
    expect(projectIdFromDashboardPath('/projects/abc-123?foo=bar')).toBe('abc-123');
    expect(projectIdFromDashboardPath('/projects/abc-123#hash')).toBe('abc-123');
  });
});

describe('projectIdFromChatSpacePath', () => {
  it('extracts project ID from /chat/space/:id', () => {
    expect(projectIdFromChatSpacePath('/chat/space/proj-42')).toBe('proj-42');
  });

  it('extracts project ID from /chat/space/:id/thread/:tid', () => {
    expect(projectIdFromChatSpacePath('/chat/space/proj-42/thread/topic-7')).toBe('proj-42');
  });

  it('returns null for /chat/:slug paths', () => {
    expect(projectIdFromChatSpacePath('/chat/my-project')).toBeNull();
  });

  it('returns null for /chat/dm paths', () => {
    expect(projectIdFromChatSpacePath('/chat/dm/abc')).toBeNull();
  });

  it('returns null for bare /chat', () => {
    expect(projectIdFromChatSpacePath('/chat')).toBeNull();
  });

  it('ignores query parameters and hash fragments', () => {
    expect(projectIdFromChatSpacePath('/chat/space/proj-42?thread=topic-7')).toBe('proj-42');
    expect(projectIdFromChatSpacePath('/chat/space/proj-42#hash')).toBe('proj-42');
  });
});

describe('slugFromChatPath', () => {
  it('extracts the slug from /chat/:slug', () => {
    expect(slugFromChatPath('/chat/my-project')).toBe('my-project');
  });

  it('extracts the slug from /chat/:slug/:threadId', () => {
    expect(slugFromChatPath('/chat/my-project/thread-1')).toBe('my-project');
  });

  it('returns null for /chat/space/:id (handled by projectIdFromChatSpacePath)', () => {
    expect(slugFromChatPath('/chat/space/proj-42')).toBeNull();
  });

  it('returns null for /chat/dm/:key (DMs have no project context)', () => {
    expect(slugFromChatPath('/chat/dm/abc')).toBeNull();
  });

  it('returns null for bare /chat', () => {
    expect(slugFromChatPath('/chat')).toBeNull();
  });

  it('returns null for non-chat paths', () => {
    expect(slugFromChatPath('/')).toBeNull();
    expect(slugFromChatPath('/projects/abc')).toBeNull();
  });

  it('ignores query parameters and hash fragments', () => {
    expect(slugFromChatPath('/chat/my-project?foo=bar')).toBe('my-project');
    expect(slugFromChatPath('/chat/my-project#hash')).toBe('my-project');
  });
});

// ---------------------------------------------------------------------------
// The header palette button: render conditions, click dispatch, and the
// touch-modality-dependent tooltip/aria-keyshortcuts affordances.
// ---------------------------------------------------------------------------

const TEST_USER: User = { id: 'u1', email: 'u1@example.com', name: 'User One' };

/** Stubs `window.matchMedia` so `TouchPrimaryController` sees a fixed touch/desktop result. Must be called before the header is connected (the controller reads it in `hostConnected`). */
function stubTouchPrimary(isTouch: boolean): void {
  vi.stubGlobal(
    'matchMedia',
    vi.fn((query: string) => ({
      matches: query === TOUCH_PRIMARY_QUERY && isTouch,
      media: query,
      addEventListener: () => {},
      removeEventListener: () => {},
    }))
  );
}

async function mountHeader(
  overrides: Partial<{ user: User | null; currentPath: string }> = {}
): Promise<ScionHeader> {
  // Only checks whether matchMedia is already a mock; it is never called here.
  // eslint-disable-next-line @typescript-eslint/unbound-method
  if (!vi.isMockFunction(window.matchMedia)) stubTouchPrimary(false);
  await preloadHeaderTerminalsMenu();
  const el = document.createElement('scion-header');
  el.user = 'user' in overrides ? overrides.user! : TEST_USER;
  el.currentPath = overrides.currentPath ?? '/chat';
  document.body.appendChild(el);
  await el.updateComplete;
  return el;
}

function paletteButton(el: ScionHeader): Element | null | undefined {
  return el.shadowRoot?.querySelector('.palette-button');
}

function paletteTooltip(el: ScionHeader): Element | null | undefined {
  return paletteButton(el)?.closest('sl-tooltip');
}

afterEach(() => {
  document.body.innerHTML = '';
  vi.unstubAllGlobals();
});

describe('palette button: render conditions (route x graph availability x user)', () => {
  const graphOwner = {};

  afterEach(() => {
    setGraphPaletteAvailable(graphOwner, false);
  });

  it('is absent on every chat route: the quick switcher opens from the spaces rail footer', async () => {
    // The chat page pins its quick-switcher button to the bottom of the
    // spaces rail (and of the members column on phones), so the header
    // must not duplicate it on bare /chat, a DM route or a thread route,
    // even while a graph elsewhere has reported the palette available.
    setGraphPaletteAvailable(graphOwner, true);
    for (const currentPath of ['/chat', '/chat/dm/some-key', '/chat/my-project/thread-123']) {
      const el = await mountHeader({ currentPath });
      expect(paletteButton(el)).toBeNull();
      el.remove();
    }
  });

  it('is absent on a non-chat route while no graph offers the palette', async () => {
    const el = await mountHeader({ currentPath: '/projects/abc' });
    expect(paletteButton(el)).toBeNull();
  });

  it('is absent when no user is signed in', async () => {
    setGraphPaletteAvailable(graphOwner, true);
    const el = await mountHeader({ user: null, currentPath: '/agents' });
    expect(paletteButton(el)).toBeNull();
  });

  it('is absent on every terminal route: Jump to agent lives in the terminal list footer', async () => {
    // The terminal view's palette opener is a labelled button pinned to
    // the bottom of its Open terminals column (TerminalWorkspaceRoot), so
    // the header must not duplicate it on /terminals, a per-agent route,
    // or the multi-pane URL form (whose currentPath keeps its query).
    setGraphPaletteAvailable(graphOwner, true);
    for (const currentPath of [
      '/terminals',
      '/terminals/00000000-0000-0000-0000-000000000001',
      '/terminals?lv=1&lp=two-columns&s0=&s1=',
    ]) {
      const el = await mountHeader({ currentPath });
      expect(paletteButton(el)).toBeNull();
      el.remove();
    }
  });
});

describe('palette button: graph views', () => {
  const graphOwner = {};

  afterEach(() => {
    setGraphPaletteAvailable(graphOwner, false);
  });

  it('is absent on a dashboard route while no graph offers the palette', async () => {
    const el = await mountHeader({ currentPath: '/agents' });
    expect(paletteButton(el)).toBeNull();
  });

  it('renders as "Jump to agent" while a graph offers the palette, and goes when it stops', async () => {
    setGraphPaletteAvailable(graphOwner, true);
    const el = await mountHeader({ currentPath: '/agents' });
    const button = paletteButton(el);
    expect(button?.getAttribute('aria-label')).toBe('Open Jump to agent');
    expect(button?.getAttribute('aria-label')).not.toBe('Jump to agent');
    expect(paletteTooltip(el)?.getAttribute('content')).toMatch(/^Jump to agent \((⌘K|Ctrl\+K)\)$/);

    setGraphPaletteAvailable(graphOwner, false);
    await el.updateComplete;
    expect(paletteButton(el)).toBeNull();
  });

  it('appears when a graph starts offering the palette after the header mounted', async () => {
    const el = await mountHeader({ currentPath: '/projects/abc' });
    expect(paletteButton(el)).toBeNull();

    setGraphPaletteAvailable(graphOwner, true);
    await el.updateComplete;

    expect(paletteButton(el)?.getAttribute('aria-label')).toBe('Open Jump to agent');
  });

  it('dispatches GRAPH_PALETTE_OPEN_REQUEST_EVENT, not the chat event, after focusing the button', async () => {
    setGraphPaletteAvailable(graphOwner, true);
    const el = await mountHeader({ currentPath: '/agents' });
    const button = paletteButton(el) as HTMLElement;
    const focusSpy = vi.spyOn(button, 'focus');
    const received: string[] = [];
    let graphEvent: CustomEvent | undefined;
    el.addEventListener(CHAT_PALETTE_OPEN_REQUEST_EVENT, () => received.push('chat'));
    el.addEventListener(GRAPH_PALETTE_OPEN_REQUEST_EVENT, (e) => {
      received.push('graph');
      graphEvent = e as CustomEvent;
    });

    button.dispatchEvent(new MouseEvent('click', { bubbles: true, composed: true }));

    expect(focusSpy).toHaveBeenCalledWith({ preventScroll: true });
    expect(received).toEqual(['graph']);
    expect(graphEvent!.bubbles).toBe(true);
    expect(graphEvent!.composed).toBe(true);
  });

  it('calls focus() before dispatching the event, not after', async () => {
    // Order matters, not just that both happen: the graph palette host
    // captures the deep active element synchronously when it opens. On
    // Safari, which does not focus a clicked button on its own, a
    // dispatch-then-focus ordering would still capture whatever was
    // focused *before* the click. A real click/focus round-trip can't
    // distinguish the two orderings in Chromium (it focuses on click
    // regardless), so this records call order directly instead.
    setGraphPaletteAvailable(graphOwner, true);
    const el = await mountHeader({ currentPath: '/agents' });
    const button = paletteButton(el) as HTMLElement;
    const order: string[] = [];
    vi.spyOn(button, 'focus').mockImplementation(() => {
      order.push('focus');
    });
    el.addEventListener(GRAPH_PALETTE_OPEN_REQUEST_EVENT, () => {
      order.push('dispatch');
    });

    button.dispatchEvent(new MouseEvent('click', { bubbles: true, composed: true }));

    expect(order).toEqual(['focus', 'dispatch']);
  });

  it('stops following availability once disconnected', async () => {
    const el = await mountHeader({ currentPath: '/agents' });
    const added = vi.spyOn(window, 'addEventListener');
    const removed = vi.spyOn(window, 'removeEventListener');
    el.remove();
    document.body.append(el);
    await el.updateComplete;
    const handler = added.mock.calls.find(
      ([type]) => type === GRAPH_PALETTE_AVAILABILITY_EVENT
    )?.[1];
    expect(handler).toBeDefined();
    expect(removed).toHaveBeenCalledWith(GRAPH_PALETTE_AVAILABILITY_EVENT, handler);
  });
});

describe('palette button: tooltip and aria-keyshortcuts follow the mocked modality', () => {
  const graphOwner = {};
  const originalPlatform = Object.getOwnPropertyDescriptor(window.navigator, 'platform');

  beforeEach(() => {
    setGraphPaletteAvailable(graphOwner, true);
  });

  afterEach(() => {
    setGraphPaletteAvailable(graphOwner, false);
    if (originalPlatform) {
      Object.defineProperty(window.navigator, 'platform', originalPlatform);
    }
  });

  function setPlatform(platform: string): void {
    Object.defineProperty(window.navigator, 'platform', { value: platform, configurable: true });
  }

  it('on touch: tooltip is disabled and the button has no aria-keyshortcuts', async () => {
    stubTouchPrimary(true);
    const el = await mountHeader({ currentPath: '/agents' });

    expect(paletteTooltip(el)?.hasAttribute('disabled')).toBe(true);
    expect(paletteButton(el)?.hasAttribute('aria-keyshortcuts')).toBe(false);
  });

  it('on desktop (non-Mac): tooltip is enabled and reads "(Ctrl+K)"; aria-keyshortcuts is "Control+K"', async () => {
    setPlatform('Linux x86_64');
    stubTouchPrimary(false);
    const el = await mountHeader({ currentPath: '/agents' });

    const tooltip = paletteTooltip(el);
    expect(tooltip?.hasAttribute('disabled')).toBe(false);
    expect(tooltip?.getAttribute('content')).toBe('Jump to agent (Ctrl+K)');
    expect(paletteButton(el)?.getAttribute('aria-keyshortcuts')).toBe('Control+K');
  });

  it('on desktop (Mac): tooltip reads "(⌘K)"; aria-keyshortcuts is "Meta+K"', async () => {
    setPlatform('MacIntel');
    stubTouchPrimary(false);
    const el = await mountHeader({ currentPath: '/agents' });

    const tooltip = paletteTooltip(el);
    expect(tooltip?.getAttribute('content')).toBe('Jump to agent (⌘K)');
    expect(paletteButton(el)?.getAttribute('aria-keyshortcuts')).toBe('Meta+K');
  });

  it('the button always has aria-haspopup="dialog", on both touch and desktop', async () => {
    stubTouchPrimary(true);
    let el = await mountHeader({ currentPath: '/agents' });
    expect(paletteButton(el)?.getAttribute('aria-haspopup')).toBe('dialog');
    el.remove();

    stubTouchPrimary(false);
    el = await mountHeader({ currentPath: '/agents' });
    expect(paletteButton(el)?.getAttribute('aria-haspopup')).toBe('dialog');
  });
});

// ---------------------------------------------------------------------------
// Tray badge counts follow the signed-in user.
// ---------------------------------------------------------------------------

describe('tray badge counts: user switch', () => {
  /** How many unread items each tray list request returns. */
  let unread = 0;

  function serveUnread(): void {
    vi.mocked(apiFetch).mockImplementation((url: string) => {
      const items = Array.from({ length: unread }, (_, i) => ({
        id: `item-${i}`,
        status: 'COMPLETED',
        message: `item ${i}`,
        sender: 'agent:helper',
        msg: `item ${i}`,
        type: 'instruction',
        agentId: 'agent-1',
        createdAt: new Date().toISOString(),
      }));
      let body: unknown = {};
      if (url.startsWith('/api/v1/notifications')) body = items;
      return Promise.resolve(new Response(JSON.stringify(body), { status: 200 }));
    });
  }

  /** The notification count shown on the wide-layout trigger badge. */
  function badges(el: ScionHeader): string[] {
    return [...(el.shadowRoot?.querySelectorAll('.wide-right .trigger-badge') ?? [])].map(
      (b) => b.textContent?.trim() ?? ''
    );
  }

  async function switchUser(el: ScionHeader, u: User): Promise<void> {
    el.user = u;
    await el.updateComplete;
  }

  /** Gives late tray fetches and timers time to run before re-checking. */
  async function afterLateUpdates(): Promise<void> {
    await new Promise((r) => setTimeout(r, 700));
  }

  afterEach(() => {
    vi.mocked(apiFetch).mockImplementation(() =>
      Promise.resolve(new Response('{}', { status: 200 }))
    );
  });

  it('shows the next user counts after a user switch', async () => {
    unread = 2;
    serveUnread();
    const el = await mountHeader({ user: { id: 'u1', email: 'u1@example.com', name: 'U1' } });
    await vi.waitFor(() => expect(badges(el)).toEqual(['2']), { timeout: 3000 });

    unread = 0;
    await switchUser(el, { id: 'u2', email: 'u2@example.com', name: 'U2' });
    expect(badges(el)).toEqual([]);
    await afterLateUpdates();
    expect(badges(el)).toEqual([]);

    unread = 1;
    await switchUser(el, { id: 'u3', email: 'u3@example.com', name: 'U3' });
    await vi.waitFor(() => expect(badges(el)).toEqual(['1']), { timeout: 3000 });
  });

  it('keeps the counts when the same user is handed over as a new object', async () => {
    unread = 2;
    serveUnread();
    const el = await mountHeader({ user: { id: 'u1', email: 'u1@example.com', name: 'U1' } });
    await vi.waitFor(() => expect(badges(el)).toEqual(['2']), { timeout: 3000 });

    await switchUser(el, { id: 'u1', email: 'u1@example.com', name: 'U1' });
    expect(badges(el)).toEqual(['2']);
    await afterLateUpdates();
    expect(badges(el)).toEqual(['2']);
  });

  it('clears the counts after sign-out and signing back in', async () => {
    unread = 2;
    serveUnread();
    const el = await mountHeader({ user: { id: 'u1', email: 'u1@example.com', name: 'U1' } });
    await vi.waitFor(() => expect(badges(el)).toEqual(['2']), { timeout: 3000 });

    unread = 0;
    el.user = null;
    await el.updateComplete;

    await switchUser(el, { id: 'u1', email: 'u1@example.com', name: 'U1' });
    expect(badges(el)).toEqual([]);
    await afterLateUpdates();
    expect(badges(el)).toEqual([]);
  });

  it('never renders the next user with the previous user counts', async () => {
    unread = 2;
    serveUnread();
    const el = await mountHeader({ user: { id: 'u1', email: 'u1@example.com', name: 'U1' } });
    await vi.waitFor(() => expect(badges(el)).toEqual(['2']), { timeout: 3000 });

    // The counts are private; read them through a structural view.
    const counts = el as unknown as { notificationCount: number };
    const renders: { id: string | undefined; notif: number }[] = [];
    const originalRender = el.render.bind(el);
    el.render = (): ReturnType<typeof originalRender> => {
      renders.push({ id: el.user?.id, notif: counts.notificationCount });
      return originalRender();
    };

    unread = 0;
    await switchUser(el, { id: 'u2', email: 'u2@example.com', name: 'U2' });

    const u2Renders = renders.filter((r) => r.id === 'u2');
    expect(u2Renders.length).toBeGreaterThan(0);
    for (const r of u2Renders) {
      expect(r).toEqual({ id: 'u2', notif: 0 });
    }
  });
});

// ---------------------------------------------------------------------------
// Tray badge counts follow the trays' count events, however slow a fetch is.
// ---------------------------------------------------------------------------

describe('tray badge counts: slow fetches', () => {
  interface Held {
    url: string;
    method: string;
    release: (count: number) => void;
  }

  /** Requests the trays made that have not been answered yet. */
  let held: Held[] = [];

  function itemsOf(count: number): unknown[] {
    return Array.from({ length: count }, (_, i) => ({
      id: `item-${i}`,
      status: 'COMPLETED',
      message: `item ${i}`,
      sender: 'agent:helper',
      msg: `item ${i}`,
      type: 'instruction',
      agentId: 'agent-1',
      createdAt: new Date().toISOString(),
    }));
  }

  function holdRequests(): void {
    vi.mocked(apiFetch).mockImplementation(
      (url: string, init?: RequestInit) =>
        new Promise<Response>((resolve) => {
          held.push({
            url,
            method: init?.method ?? 'GET',
            release: (count) => {
              let body: unknown = {};
              if (url.startsWith('/api/v1/notifications')) body = itemsOf(count);
              resolve(new Response(JSON.stringify(body), { status: 200 }));
            },
          });
        })
    );
  }

  /** Takes every held list request, leaving action requests in place. */
  function takeLists(): Held[] {
    const lists = held.filter((h) => h.method === 'GET');
    held = held.filter((h) => h.method !== 'GET');
    return lists;
  }

  /** Answers every held list request with count items. */
  async function releaseLists(count: number): Promise<void> {
    const lists = takeLists();
    expect(lists.length).toBeGreaterThan(0);
    for (const h of lists) h.release(count);
    await settle();
  }

  /** Lets response chains and the resulting Lit updates run. */
  async function settle(): Promise<void> {
    for (let i = 0; i < 10; i++) await vi.advanceTimersByTimeAsync(0);
  }

  function badges(el: ScionHeader): string[] {
    return [...(el.shadowRoot?.querySelectorAll('.wide-right .trigger-badge') ?? [])].map(
      (b) => b.textContent?.trim() ?? ''
    );
  }

  /** The tray's private actions, read through a structural view. */
  interface TrayActions {
    ackOne(id: string): Promise<void>;
  }

  function tray(el: ScionHeader, tag: string): TrayActions {
    return el.shadowRoot?.querySelector(tag) as unknown as TrayActions;
  }

  beforeEach(() => {
    held = [];
    holdRequests();
    vi.useFakeTimers({
      toFake: ['setTimeout', 'clearTimeout', 'setInterval', 'clearInterval'],
    });
  });

  afterEach(() => {
    vi.useRealTimers();
    vi.mocked(apiFetch).mockImplementation(() =>
      Promise.resolve(new Response('{}', { status: 200 }))
    );
  });

  async function mount(id: string): Promise<ScionHeader> {
    const el = await mountHeader({ user: { id, email: `${id}@example.com`, name: id } });
    await settle();
    return el;
  }

  it('shows the badges when a slow first fetch resolves', async () => {
    const el = await mount('u1');
    await vi.advanceTimersByTimeAsync(600);
    expect(badges(el)).toEqual([]);

    await releaseLists(2);
    expect(badges(el)).toEqual(['2']);
  });

  it('shows the next user counts when a slow fetch after a user switch resolves', async () => {
    const el = await mount('u1');
    await releaseLists(2);
    expect(badges(el)).toEqual(['2']);

    el.user = { id: 'u2', email: 'u2@example.com', name: 'u2' };
    await el.updateComplete;
    await settle();
    expect(badges(el)).toEqual([]);

    await vi.advanceTimersByTimeAsync(600);
    expect(badges(el)).toEqual([]);

    await releaseLists(1);
    expect(badges(el)).toEqual(['1']);
  });

  it('ignores a response for the previous user', async () => {
    const el = await mount('u1');
    const stale = takeLists();
    expect(stale.length).toBeGreaterThan(0);

    el.user = { id: 'u2', email: 'u2@example.com', name: 'u2' };
    await el.updateComplete;
    await settle();

    for (const h of stale) h.release(3);
    await settle();
    expect(badges(el)).toEqual([]);

    await releaseLists(1);
    expect(badges(el)).toEqual(['1']);

    // A late response for the previous user changes no badge either.
    el.user = { id: 'u3', email: 'u3@example.com', name: 'u3' };
    await el.updateComplete;
    await settle();
    const staleU3 = takeLists();
    el.user = { id: 'u2', email: 'u2@example.com', name: 'u2' };
    await el.updateComplete;
    await settle();
    await releaseLists(1);
    expect(badges(el)).toEqual(['1']);
    for (const h of staleU3) h.release(4);
    await settle();
    expect(badges(el)).toEqual(['1']);
  });

  it('updates the badge when an item is acknowledged', async () => {
    const el = await mount('u1');
    await releaseLists(2);
    expect(badges(el)).toEqual(['2']);

    const ack = tray(el, 'scion-notification-tray').ackOne('item-0');
    await settle();
    for (const h of held.splice(0)) h.release(0);
    await ack;
    await settle();
    expect(badges(el)).toEqual(['1']);
    const notifBadge = el.shadowRoot?.querySelector(
      '.wide-right sl-icon-button[name="bell"] + .trigger-badge'
    );
    expect(notifBadge?.textContent?.trim()).toBe('1');
  });

  it('keeps updating the badges after the header is detached and attached again', async () => {
    const el = await mount('u1');
    await releaseLists(1);
    expect(badges(el)).toEqual(['1']);

    el.remove();
    await settle();
    document.body.appendChild(el);
    await el.updateComplete;
    await settle();
    // The trays fetch again when they reconnect.
    await releaseLists(1);
    expect(badges(el)).toEqual(['1']);

    stateManager.dispatchEvent(new CustomEvent('notification-created'));
    await settle();
    await releaseLists(4);
    expect(badges(el)).toEqual(['4']);
    el.remove();
  });
});

// ---------------------------------------------------------------------------
// Chat unread badge on the chat mode selector, and no envelope.
// ---------------------------------------------------------------------------

describe('chat unread badge', () => {
  function setChatUnread(count: number): void {
    window.dispatchEvent(new CustomEvent(CHAT_UNREAD_COUNT_EVENT, { detail: { count } }));
  }

  /** Badge text on the segmented chat buttons (wide and medium tiers). */
  function segmentBadges(el: ScionHeader): string[] {
    return [
      ...(el.shadowRoot?.querySelectorAll(
        '.mode-switch button[data-mode="chat"] .chat-unread-badge'
      ) ?? []),
    ].map((b) => b.textContent?.trim() ?? '');
  }

  function dropdownTriggerBadge(el: ScionHeader): Element | null | undefined {
    return el.shadowRoot?.querySelector('.compact-mode-dropdown .mode-trigger .chat-unread-badge');
  }

  function dropdownChatCount(el: ScionHeader): Element | null | undefined {
    return el.shadowRoot?.querySelector(
      '.compact-mode-dropdown sl-menu-item[value="chat"] .chat-count'
    );
  }

  beforeEach(() => {
    setServerFlags({ 'web.native_chat': true });
  });

  afterEach(() => {
    setChatUnread(0);
    resetServerFlagStateForTests();
  });

  it('shows the unread conversation count on every chat selector', async () => {
    const el = await mountHeader({ currentPath: '/' });
    setChatUnread(3);
    await el.updateComplete;

    // The wide and the medium (icon-only) segmented controls.
    expect(segmentBadges(el)).toEqual(['3', '3']);
    // The narrow tier: on the dropdown trigger and on its Chat item.
    expect(dropdownTriggerBadge(el)?.textContent?.trim()).toBe('3');
    expect(dropdownChatCount(el)?.textContent?.trim()).toBe('3');
    expect(dropdownChatCount(el)?.getAttribute('slot')).toBe('suffix');
  });

  it('keeps the badge out of the Chat label', async () => {
    const el = await mountHeader({ currentPath: '/' });
    setChatUnread(2);
    await el.updateComplete;

    const button = el.shadowRoot?.querySelector('.wide-center button[data-mode="chat"]');
    const badge = button?.querySelector('.chat-unread-badge');
    // The badge sits in the icon wrapper, not in the label.
    expect(badge?.parentElement?.classList.contains('mode-icon')).toBe(true);
    expect(button?.querySelector('.mode-label')?.textContent?.trim()).toBe('Chat');
  });

  it('is hidden at zero', async () => {
    const el = await mountHeader({ currentPath: '/' });
    setChatUnread(4);
    await el.updateComplete;
    setChatUnread(0);
    await el.updateComplete;

    expect(segmentBadges(el)).toEqual([]);
    expect(dropdownTriggerBadge(el)).toBeNull();
    expect(dropdownChatCount(el)).toBeNull();
  });

  it('caps the count at 99+', async () => {
    expect(formatBadgeCount(99)).toBe('99');
    expect(formatBadgeCount(100)).toBe('99+');

    const el = await mountHeader({ currentPath: '/' });
    setChatUnread(250);
    await el.updateComplete;
    expect(segmentBadges(el)).toEqual(['99+', '99+']);
    expect(dropdownChatCount(el)?.textContent?.trim()).toBe('99+');
  });

  it('names the count in the accessible label', async () => {
    const el = await mountHeader({ currentPath: '/' });
    setChatUnread(1);
    await el.updateComplete;
    const button = el.shadowRoot?.querySelector('.wide-center button[data-mode="chat"]');
    expect(button?.getAttribute('aria-label')).toBe('Chat, 1 unread conversation');
    expect(button?.querySelector('.chat-unread-badge')?.getAttribute('aria-hidden')).toBe('true');

    setChatUnread(5);
    await el.updateComplete;
    expect(button?.getAttribute('aria-label')).toBe('Chat, 5 unread conversations');
    expect(
      el.shadowRoot
        ?.querySelector('.compact-mode-dropdown .mode-trigger')
        ?.getAttribute('aria-label')
    ).toBe('Switch view mode, 5 unread conversations');
  });

  it('shows no badge when signed out', async () => {
    const el = await mountHeader({ user: null, currentPath: '/' });
    setChatUnread(3);
    await el.updateComplete;
    expect(segmentBadges(el)).toEqual([]);
    expect(dropdownTriggerBadge(el)).toBeNull();
  });

  it('stops following the count once disconnected', async () => {
    const el = await mountHeader({ currentPath: '/' });
    el.remove();
    setChatUnread(6);
    // Read the private state directly: reconnecting would re-seed it from
    // the counter and hide whether the listener was removed.
    expect((el as unknown as { chatUnreadCount: number }).chatUnreadCount).toBe(0);
  });

  it('shows a count the counter already holds when it mounts late', async () => {
    const count = vi.spyOn(chatUnread, 'count', 'get').mockReturnValue(7);
    try {
      const el = await mountHeader({ currentPath: '/' });
      expect(segmentBadges(el)).toEqual(['7', '7']);
    } finally {
      count.mockRestore();
    }
  });

  it('re-reads the counter when it reconnects', async () => {
    const el = await mountHeader({ currentPath: '/' });
    el.remove();
    const count = vi.spyOn(chatUnread, 'count', 'get').mockReturnValue(2);
    try {
      document.body.appendChild(el);
      await el.updateComplete;
      expect(segmentBadges(el)).toEqual(['2', '2']);
    } finally {
      count.mockRestore();
    }
  });
});

describe('envelope removed', () => {
  it('renders no Messages button, menu item or inbox tray', async () => {
    const el = await mountHeader({ currentPath: '/' });
    const root = el.shadowRoot;
    expect(root?.querySelector('sl-icon-button[name="envelope"]')).toBeNull();
    expect(root?.querySelector('sl-menu-item[value="messages"]')).toBeNull();
    expect(root?.querySelector('scion-inbox-tray')).toBeNull();
    // The bell stays.
    expect(root?.querySelector('sl-icon-button[name="bell"]')).not.toBeNull();
    expect(root?.querySelector('sl-menu-item[value="notifications"]')).not.toBeNull();
  });
});

describe('mode switch: remembered chat path', () => {
  async function modeSwitchTarget(el: ScionHeader, mode: 'dashboard' | 'chat'): Promise<string> {
    let target = '';
    el.addEventListener('nav-click', ((e: CustomEvent<{ path: string }>) => {
      target = e.detail.path;
    }) as EventListener);
    await (el as unknown as { handleModeSwitch(m: string): Promise<void> }).handleModeSwitch(mode);
    return target;
  }

  it('returns to the thread the shell last recorded', async () => {
    const el = await mountHeader({ currentPath: '/chat/alpha/topic-1' });
    el.currentPath = '/chat/alpha/topic-2';
    await el.updateComplete;
    el.currentPath = '/';
    await el.updateComplete;
    expect(await modeSwitchTarget(el, 'chat')).toBe('/chat/alpha/topic-2');
  });

  it('drops a message jump fragment so the return does not replay the jump', async () => {
    const el = await mountHeader({ currentPath: '/chat/alpha/topic-3#msg-m1' });
    el.currentPath = '/terminals';
    await el.updateComplete;
    expect(await modeSwitchTarget(el, 'chat')).toBe('/chat/alpha/topic-3');
  });
});

describe('project lookup by chat slug', () => {
  function resolve(el: ScionHeader, slug: string): Promise<string> {
    return (
      el as unknown as { resolveProjectIdBySlug(s: string): Promise<string> }
    ).resolveProjectIdBySlug(slug);
  }

  it('returns the ID of the project the hub lists for the slug', async () => {
    const el = await mountHeader({ currentPath: '/chat/alpha/topic-1' });
    vi.mocked(apiFetch).mockClear();
    vi.mocked(apiFetch).mockResolvedValueOnce(
      new Response(
        JSON.stringify({ projects: [{ id: 'p1', slug: 'alpha', name: 'A' }], totalCount: 1 }),
        { status: 200 }
      )
    );

    expect(await resolve(el, 'alpha')).toBe('p1');
    expect(vi.mocked(apiFetch)).toHaveBeenCalledWith('/api/v1/projects?slug=alpha&limit=1');
  });

  it('returns an empty ID when the hub lists no project for the slug', async () => {
    const el = await mountHeader({ currentPath: '/chat/alpha/topic-1' });
    vi.mocked(apiFetch).mockResolvedValueOnce(
      new Response(JSON.stringify({ projects: [], totalCount: 0 }), { status: 200 })
    );

    expect(await resolve(el, 'alpha')).toBe('');
  });
});

// ---------------------------------------------------------------------------
// View-mode keyboard shortcuts: Cmd+1/2/3 on macOS, Ctrl+1/2/3 elsewhere.
// ---------------------------------------------------------------------------

describe('view mode shortcuts', () => {
  const originalPlatform = Object.getOwnPropertyDescriptor(window.navigator, 'platform');
  let navTargets: string[] = [];
  const onNav = ((e: CustomEvent<{ path: string }>): void => {
    navTargets.push(e.detail.path);
  }) as EventListener;

  function setPlatform(platform: string): void {
    Object.defineProperty(window.navigator, 'platform', { value: platform, configurable: true });
  }

  beforeEach(() => {
    navTargets = [];
    document.addEventListener('nav-click', onNav);
    setPlatform('Linux x86_64');
  });

  afterEach(() => {
    document.removeEventListener('nav-click', onNav);
    if (originalPlatform) {
      Object.defineProperty(window.navigator, 'platform', originalPlatform);
    }
    localStorage.clear();
    delete (window as { __SCION_FEATURES__?: Record<string, boolean> }).__SCION_FEATURES__;
  });

  /** Dispatches a keydown on `target` the way a browser would: bubbling and composed. */
  function press(target: EventTarget, init: KeyboardEventInit): KeyboardEvent {
    const e = new KeyboardEvent('keydown', {
      bubbles: true,
      composed: true,
      cancelable: true,
      ...init,
    });
    target.dispatchEvent(e);
    return e;
  }

  /** A focused text input with a keydown spy, standing in for a composer or terminal textarea. */
  function focusedInput(): { input: HTMLInputElement; seen: ReturnType<typeof vi.fn> } {
    const input = document.createElement('input');
    const seen = vi.fn();
    input.addEventListener('keydown', seen);
    document.body.appendChild(input);
    input.focus();
    return { input, seen };
  }

  async function settled(): Promise<void> {
    await new Promise((resolve) => setTimeout(resolve, 0));
  }

  it('Ctrl+1, Ctrl+2 and Ctrl+3 switch to Console, Chat and Terminals', async () => {
    await mountHeader({ currentPath: '/projects/p1' });

    press(document.body, { code: 'Digit2', key: '2', ctrlKey: true });
    await settled();
    press(document.body, { code: 'Digit3', key: '3', ctrlKey: true });
    await settled();
    press(document.body, { code: 'Digit1', key: '1', ctrlKey: true });
    await settled();

    expect(navTargets).toHaveLength(3);
    expect(navTargets[0]).toMatch(/^\/chat/);
    expect(navTargets[1]).toBe('/terminals');
    expect(navTargets[2]).not.toMatch(/^\/(chat|terminals)/);
  });

  it('uses Cmd on macOS and leaves Ctrl+digit alone there', async () => {
    setPlatform('MacIntel');
    await mountHeader({ currentPath: '/projects/p1' });

    const ctrl = press(document.body, { code: 'Digit3', key: '3', ctrlKey: true });
    await settled();
    expect(ctrl.defaultPrevented).toBe(false);
    expect(navTargets).toEqual([]);

    const cmd = press(document.body, { code: 'Digit3', key: '3', metaKey: true });
    await settled();
    expect(cmd.defaultPrevented).toBe(true);
    expect(navTargets).toEqual(['/terminals']);
  });

  it('switches with focus in a text input, and the input never receives the key', async () => {
    await mountHeader({ currentPath: '/projects/p1' });
    const { input, seen } = focusedInput();

    const e = press(input, { code: 'Digit3', key: '3', ctrlKey: true });
    await settled();

    expect(navTargets).toEqual(['/terminals']);
    expect(e.defaultPrevented).toBe(true);
    expect(seen).not.toHaveBeenCalled();
    expect(input.value).toBe('');
  });

  it('switches with focus inside a shadow root, as in a terminal pane', async () => {
    await mountHeader({ currentPath: '/projects/p1' });
    const host = document.createElement('div');
    const textarea = document.createElement('textarea');
    const seen = vi.fn();
    textarea.addEventListener('keydown', seen);
    host.attachShadow({ mode: 'open' }).appendChild(textarea);
    document.body.appendChild(host);

    const e = press(textarea, { code: 'Digit2', key: '2', ctrlKey: true });
    await settled();

    expect(navTargets).toHaveLength(1);
    expect(navTargets[0]).toMatch(/^\/chat/);
    expect(e.defaultPrevented).toBe(true);
    expect(seen).not.toHaveBeenCalled();
  });

  it('leaves unrelated keys untouched', async () => {
    await mountHeader({ currentPath: '/projects/p1' });
    const { input, seen } = focusedInput();

    const unrelated: KeyboardEventInit[] = [
      { code: 'Digit1', key: '1' },
      { code: 'Digit4', key: '4', ctrlKey: true },
      { code: 'Digit1', key: '!', ctrlKey: true, shiftKey: true },
      { code: 'Digit1', key: '1', ctrlKey: true, altKey: true },
      { code: 'Digit1', key: '1', metaKey: true },
      { code: 'KeyK', key: 'k', ctrlKey: true },
      { code: 'Digit1', key: '1', ctrlKey: true, isComposing: true },
    ];
    for (const init of unrelated) {
      const e = press(input, init);
      expect(e.defaultPrevented, JSON.stringify(init)).toBe(false);
    }
    await settled();

    expect(seen).toHaveBeenCalledTimes(unrelated.length);
    expect(navTargets).toEqual([]);

    // Control: the real chord from the same input is handled.
    press(input, { code: 'Digit3', key: '3', ctrlKey: true });
    await settled();
    expect(navTargets).toEqual(['/terminals']);
  });

  it('switches once for a held chord and keeps repeats from the browser', async () => {
    await mountHeader({ currentPath: '/projects/p1' });

    press(document.body, { code: 'Digit3', key: '3', ctrlKey: true });
    const repeat = press(document.body, { code: 'Digit3', key: '3', ctrlKey: true, repeat: true });
    await settled();

    expect(repeat.defaultPrevented).toBe(true);
    expect(navTargets).toEqual(['/terminals']);
  });

  it('passes the key through when its mode is not offered', async () => {
    window.__SCION_FEATURES__ = { 'web.native_chat': false };
    await mountHeader({ currentPath: '/projects/p1' });
    const { input, seen } = focusedInput();

    const e = press(input, { code: 'Digit2', key: '2', ctrlKey: true });
    await settled();

    expect(e.defaultPrevented).toBe(false);
    expect(seen).toHaveBeenCalledTimes(1);
    expect(navTargets).toEqual([]);

    // Control: an offered mode still switches.
    press(input, { code: 'Digit3', key: '3', ctrlKey: true });
    await settled();
    expect(navTargets).toEqual(['/terminals']);
  });

  it('leaves the keys to the header that is on screen', async () => {
    const hiddenWrapper = document.createElement('div');
    hiddenWrapper.hidden = true;
    document.body.appendChild(hiddenWrapper);
    const hiddenHeader = document.createElement('scion-header');
    hiddenHeader.user = TEST_USER;
    hiddenHeader.currentPath = '/projects/p1';
    hiddenWrapper.appendChild(hiddenHeader);
    await hiddenHeader.updateComplete;

    const e = press(document.body, { code: 'Digit3', key: '3', ctrlKey: true });
    await settled();
    expect(e.defaultPrevented).toBe(false);
    expect(navTargets).toEqual([]);

    await mountHeader({ currentPath: '/terminals' });
    press(document.body, { code: 'Digit2', key: '2', ctrlKey: true });
    await settled();
    expect(navTargets).toHaveLength(1);
  });

  it('stops listening once the header is removed', async () => {
    const el = await mountHeader({ currentPath: '/projects/p1' });
    press(document.body, { code: 'Digit3', key: '3', ctrlKey: true });
    await settled();
    expect(navTargets).toEqual(['/terminals']);
    navTargets = [];
    el.remove();

    const e = press(document.body, { code: 'Digit3', key: '3', ctrlKey: true });
    await settled();

    expect(e.defaultPrevented).toBe(false);
    expect(navTargets).toEqual([]);
  });

  describe('with the setting off', () => {
    it('does nothing and the key reaches the input and the browser', async () => {
      setViewModeShortcutsEnabled(false);
      await mountHeader({ currentPath: '/projects/p1' });
      const { input, seen } = focusedInput();

      const e = press(input, { code: 'Digit3', key: '3', ctrlKey: true });
      await settled();

      expect(e.defaultPrevented).toBe(false);
      expect(seen).toHaveBeenCalledTimes(1);
      expect(navTargets).toEqual([]);

      // Control: turning it back on restores the shortcut.
      setViewModeShortcutsEnabled(true);
      press(input, { code: 'Digit3', key: '3', ctrlKey: true });
      await settled();
      expect(navTargets).toEqual(['/terminals']);
    });

    it('takes effect in a mounted header without a reload, both ways', async () => {
      await mountHeader({ currentPath: '/projects/p1' });

      setViewModeShortcutsEnabled(false);
      const off = press(document.body, { code: 'Digit3', key: '3', ctrlKey: true });
      await settled();
      expect(off.defaultPrevented).toBe(false);
      expect(navTargets).toEqual([]);

      setViewModeShortcutsEnabled(true);
      const on = press(document.body, { code: 'Digit3', key: '3', ctrlKey: true });
      await settled();
      expect(on.defaultPrevented).toBe(true);
      expect(navTargets).toEqual(['/terminals']);
    });
  });

  describe('with the setting changed in another tab', () => {
    /** Writes the store directly and fires the storage event another tab's write would. */
    function writeFromOtherTab(value: string | null): void {
      if (value === null) {
        localStorage.removeItem('scion-view-mode-shortcuts');
      } else {
        localStorage.setItem('scion-view-mode-shortcuts', value);
      }
      window.dispatchEvent(
        new StorageEvent('storage', {
          key: 'scion-view-mode-shortcuts',
          newValue: value,
          storageArea: localStorage,
        })
      );
    }

    it('updates a mounted header both ways without a remount', async () => {
      await mountHeader({ currentPath: '/projects/p1' });

      writeFromOtherTab('false');
      const off = press(document.body, { code: 'Digit3', key: '3', ctrlKey: true });
      await settled();
      expect(off.defaultPrevented).toBe(false);
      expect(navTargets).toEqual([]);

      writeFromOtherTab(null);
      const on = press(document.body, { code: 'Digit3', key: '3', ctrlKey: true });
      await settled();
      expect(on.defaultPrevented).toBe(true);
      expect(navTargets).toEqual(['/terminals']);
    });

    it('updates the hints in a mounted header', async () => {
      const el = await mountHeader({ currentPath: '/projects/p1' });
      const hints = (): number => el.shadowRoot?.querySelectorAll('.mode-shortcut').length ?? 0;
      expect(hints()).toBe(3);

      writeFromOtherTab('false');
      await el.updateComplete;
      expect(hints()).toBe(0);
    });

    it('stops listening for storage events once the header is removed', async () => {
      const el = await mountHeader({ currentPath: '/projects/p1' });
      const removeSpy = vi.spyOn(window, 'removeEventListener');
      try {
        el.remove();
        expect(removeSpy.mock.calls.some(([type]) => type === 'storage')).toBe(true);
      } finally {
        removeSpy.mockRestore();
      }
    });
  });

  describe('with a modal dialog', () => {
    function dialog(open: boolean): HTMLElement {
      const el = document.createElement('sl-dialog') as HTMLElement & { open: boolean };
      el.open = open;
      return el;
    }

    it('leaves the key to an open dialog and does not switch', async () => {
      await mountHeader({ currentPath: '/projects/p1' });
      const dlg = dialog(true);
      const input = document.createElement('input');
      const seen = vi.fn();
      input.addEventListener('keydown', seen);
      dlg.appendChild(input);
      document.body.appendChild(dlg);

      const e = press(input, { code: 'Digit3', key: '3', ctrlKey: true });
      await settled();

      expect(e.defaultPrevented).toBe(false);
      expect(seen).toHaveBeenCalledTimes(1);
      expect(navTargets).toEqual([]);
    });

    it('sees an open dialog inside a shadow root', async () => {
      await mountHeader({ currentPath: '/projects/p1' });
      const host = document.createElement('div');
      host.attachShadow({ mode: 'open' }).appendChild(dialog(true));
      document.body.appendChild(host);

      const e = press(document.body, { code: 'Digit2', key: '2', ctrlKey: true });
      await settled();

      expect(e.defaultPrevented).toBe(false);
      expect(navTargets).toEqual([]);
    });

    it('switches when the dialog is closed', async () => {
      await mountHeader({ currentPath: '/projects/p1' });
      document.body.appendChild(dialog(false));

      const e = press(document.body, { code: 'Digit3', key: '3', ctrlKey: true });
      await settled();

      expect(e.defaultPrevented).toBe(true);
      expect(navTargets).toEqual(['/terminals']);
    });
  });

  describe('hints', () => {
    function modeTooltips(el: ScionHeader): string[] {
      // The switch renders once per layout tier; the first is representative.
      const sw = el.shadowRoot?.querySelector('.mode-switch');
      return Array.from(sw?.querySelectorAll('sl-tooltip') ?? []).map(
        (t) => t.getAttribute('content') ?? ''
      );
    }

    function modeButtons(el: ScionHeader): Array<string | null> {
      const sw = el.shadowRoot?.querySelector('.mode-switch');
      return Array.from(sw?.querySelectorAll('button:not(.terminals-menu-trigger)') ?? []).map(
        (b) => b.getAttribute('aria-keyshortcuts')
      );
    }

    function menuHints(el: ScionHeader): string[] {
      const menu = el.shadowRoot?.querySelector('.compact-mode-dropdown sl-menu');
      return Array.from(menu?.querySelectorAll('.mode-shortcut') ?? []).map(
        (k) => k.textContent ?? ''
      );
    }

    it('shows Ctrl+N in the mode tooltips, aria-keyshortcuts and menu off macOS', async () => {
      const el = await mountHeader({ currentPath: '/projects/p1' });

      expect(modeTooltips(el)).toEqual([
        'Console · Ctrl+1',
        'Chat · Ctrl+2',
        'Terminals (0) · Ctrl+3',
      ]);
      expect(modeButtons(el)).toEqual(['Control+1', 'Control+2', 'Control+3']);
      expect(menuHints(el)).toEqual(['Ctrl+1', 'Ctrl+2', 'Ctrl+3']);
    });

    it('keeps the unread count alongside the hints', async () => {
      const el = await mountHeader({ currentPath: '/projects/p1' });
      window.dispatchEvent(new CustomEvent(CHAT_UNREAD_COUNT_EVENT, { detail: { count: 3 } }));
      await el.updateComplete;
      try {
        expect(modeTooltips(el)).toEqual([
          'Console · Ctrl+1',
          'Chat, 3 unread conversations · Ctrl+2',
          'Terminals (0) · Ctrl+3',
        ]);
        const chatButton = el.shadowRoot?.querySelector('.mode-switch button[data-mode="chat"]');
        expect(chatButton?.getAttribute('aria-label')).toBe('Chat, 3 unread conversations');
        expect(chatButton?.getAttribute('aria-keyshortcuts')).toBe('Control+2');

        // The menu item carries both suffix nodes: the count, then the hint.
        const item = el.shadowRoot?.querySelector('sl-menu-item[value="chat"]');
        const suffixes = Array.from(item?.querySelectorAll('[slot="suffix"]') ?? []);
        expect(suffixes.map((n) => n.className)).toEqual([
          'count-badge chat-count',
          'mode-shortcut',
        ]);
        expect(suffixes.map((n) => n.textContent?.trim())).toEqual(['3', 'Ctrl+2']);
        expect(suffixes[0]?.getAttribute('aria-label')).toBe('3 unread conversations');
      } finally {
        window.dispatchEvent(new CustomEvent(CHAT_UNREAD_COUNT_EVENT, { detail: { count: 0 } }));
      }
    });

    it('shows the command symbol on macOS', async () => {
      setPlatform('MacIntel');
      const el = await mountHeader({ currentPath: '/projects/p1' });

      expect(modeTooltips(el)).toEqual(['Console · ⌘1', 'Chat · ⌘2', 'Terminals (0) · ⌘3']);
      expect(modeButtons(el)).toEqual(['Meta+1', 'Meta+2', 'Meta+3']);
      expect(menuHints(el)).toEqual(['⌘1', '⌘2', '⌘3']);
    });

    it('drops the hints when the setting is off', async () => {
      setViewModeShortcutsEnabled(false);
      const el = await mountHeader({ currentPath: '/projects/p1' });

      expect(modeTooltips(el)).toEqual(['Console', 'Chat', 'Terminals (0)']);
      expect(modeButtons(el)).toEqual([null, null, null]);
      expect(menuHints(el)).toEqual([]);

      // Control: turning it on brings the hints back without a remount.
      setViewModeShortcutsEnabled(true);
      await el.updateComplete;
      expect(menuHints(el)).toEqual(['Ctrl+1', 'Ctrl+2', 'Ctrl+3']);
    });

    it('drops the hints on a touch-primary device', async () => {
      stubTouchPrimary(true);
      const el = await mountHeader({ currentPath: '/projects/p1' });

      expect(modeTooltips(el)).toEqual(['Console', 'Chat', 'Terminals (0)']);
      expect(menuHints(el)).toEqual([]);

      // Control: the shortcut itself still works for a hardware keyboard.
      press(document.body, { code: 'Digit3', key: '3', ctrlKey: true });
      await settled();
      expect(navTargets).toEqual(['/terminals']);
    });
  });
});

describe('mode switcher: Console label and distinct icon', () => {
  it('labels the segmented mode button Console with grid-1x2 in wide and medium tiers', async () => {
    const el = await mountHeader({ currentPath: '/projects/p1' });
    const switches = Array.from(el.shadowRoot?.querySelectorAll('.mode-switch') ?? []);
    expect(switches).toHaveLength(2);

    for (const sw of switches) {
      const firstButton = sw.querySelector('button');
      expect(firstButton?.getAttribute('aria-label')).toBe('Console');
      expect(firstButton?.querySelector('.mode-label')?.textContent?.trim()).toBe('Console');
      expect(firstButton?.querySelector('sl-icon')?.getAttribute('name')).toBe('grid-1x2');
      expect(firstButton?.querySelector('sl-icon')?.getAttribute('name')).not.toBe('house');
    }
  });

  it('labels the narrow-tier dropdown trigger and menu item Console with grid-1x2 while keeping value="dashboard"', async () => {
    const el = await mountHeader({ currentPath: '/' });
    const dropdown = el.shadowRoot?.querySelector('.compact-mode-dropdown');
    const triggerIcon = dropdown?.querySelector('.mode-trigger .mode-icon sl-icon');
    const triggerLabel = dropdown?.querySelector('.mode-trigger .mode-dropdown-label');
    expect(triggerIcon?.getAttribute('name')).toBe('grid-1x2');
    expect(triggerLabel?.textContent?.trim()).toBe('Console');

    const item = dropdown?.querySelector('sl-menu-item[value="dashboard"]');
    expect(item).not.toBeNull();
    expect(item?.querySelector('sl-icon[slot="prefix"]')?.getAttribute('name')).toBe('grid-1x2');
    // Text content excluding the suffix <kbd> shortcut hint
    const directText = Array.from(item?.childNodes ?? [])
      .filter((n) => n.nodeType === Node.TEXT_NODE)
      .map((n) => n.textContent ?? '')
      .join('')
      .trim();
    expect(directText).toBe('Console');
  });

  it('names the left-nav landing page Overview with the house icon', async () => {
    await import('./nav.js');
    const nav = document.createElement('scion-nav');
    nav.user = TEST_USER;
    nav.currentPath = '/';
    document.body.appendChild(nav);
    await nav.updateComplete;

    const homeLink = nav.shadowRoot?.querySelector('a.nav-link[href="/"]');
    expect(homeLink?.querySelector('.nav-link-text')?.textContent?.trim()).toBe('Overview');
    expect(homeLink?.querySelector('sl-icon')?.getAttribute('name')).toBe('house');
  });
});

describe('mode switcher: Voice navigation icon', () => {
  afterEach(() => {
    document.body.innerHTML = '';
    delete window.__SCION_FEATURES__;
    resetServerFlagStateForTests();
  });

  it('uses the speaking-head icon, not the mic, in wide, narrow and selected-mode paths with Live naming', async () => {
    setServerFlags({ [VOICE_MODE_FLAG]: true });
    for (const currentPath of ['/projects/p1', '/voice']) {
      const el = await mountHeader({ currentPath });

      const switches = Array.from(el.shadowRoot?.querySelectorAll('.mode-switch') ?? []);
      expect(switches).toHaveLength(2);
      for (const sw of switches) {
        const button = sw.querySelector('button[data-mode="voice"]');
        expect(button?.getAttribute('aria-label')).toBe('Live Assistant');
        expect(button?.querySelector('.mode-label')?.textContent?.trim()).toBe('Live');
        expect(button?.querySelector('sl-icon')?.getAttribute('name')).toBe('voice-cadence');
      }

      const dropdown = el.shadowRoot?.querySelector('.compact-mode-dropdown');
      const item = dropdown?.querySelector('sl-menu-item[value="voice"]');
      expect(item?.querySelector('sl-icon[slot="prefix"]')?.getAttribute('name')).toBe(
        'voice-cadence'
      );
      expect(item?.textContent?.trim()).toContain('Live');
      el.remove();
    }

    const selected = await mountHeader({ currentPath: '/voice' });
    const dropdown = selected.shadowRoot?.querySelector('.compact-mode-dropdown');
    expect(dropdown?.querySelector('.mode-trigger .mode-icon sl-icon')?.getAttribute('name')).toBe(
      'voice-cadence'
    );
    expect(dropdown?.querySelector('.mode-trigger .mode-dropdown-label')?.textContent?.trim()).toBe(
      'Live'
    );
    // No mode-switcher icon uses the mic; the toolbar mic control is a separate component.
    expect(
      selected.shadowRoot?.querySelectorAll(
        '.mode-switch sl-icon[name^="mic"], .compact-mode-dropdown sl-icon[name^="mic"]'
      )
    ).toHaveLength(0);
  });
});

describe('mode switcher: Terminals label', () => {
  afterEach(() => {
    window.dispatchEvent(new CustomEvent(TERMINAL_SESSION_COUNT_EVENT, { detail: { count: 0 } }));
  });

  it('labels the segmented mode button Terminals in wide and medium tiers', async () => {
    const el = await mountHeader({ currentPath: '/projects/p1' });
    const switches = Array.from(el.shadowRoot?.querySelectorAll('.mode-switch') ?? []);
    expect(switches).toHaveLength(2);

    for (const sw of switches) {
      const terminalsButton = sw.querySelector('button[data-mode="terminals"]');
      expect(terminalsButton?.getAttribute('aria-label')).toBe('Terminals (0)');
      expect(terminalsButton?.querySelector('.mode-label')?.textContent?.trim()).toBe('Terminals');
      expect(terminalsButton?.querySelector('sl-icon')?.getAttribute('name')).toBe('terminal');
    }

    window.dispatchEvent(new CustomEvent(TERMINAL_SESSION_COUNT_EVENT, { detail: { count: 2 } }));
    await el.updateComplete;

    for (const sw of switches) {
      const terminalsButton = sw.querySelector('button[data-mode="terminals"]');
      expect(terminalsButton?.getAttribute('aria-label')).toBe('Terminals (2)');
      expect(terminalsButton?.querySelector('.mode-label')?.textContent?.trim()).toBe('Terminals');
    }
  });

  it('labels the narrow-tier dropdown trigger and menu item Terminals across terminal routes while keeping value="terminals"', async () => {
    for (const currentPath of [
      '/terminals',
      '/terminals/00000000-0000-0000-0000-000000000001',
      '/terminals?lv=1&lp=two-columns&s0=&s1=',
    ]) {
      const el = await mountHeader({ currentPath });
      const dropdown = el.shadowRoot?.querySelector('.compact-mode-dropdown');
      const triggerIcon = dropdown?.querySelector('.mode-trigger .mode-icon sl-icon');
      const triggerLabel = dropdown?.querySelector('.mode-trigger .mode-dropdown-label');
      expect(triggerIcon?.getAttribute('name')).toBe('terminal');
      expect(triggerLabel?.textContent?.trim()).toBe('Terminals');

      const item = dropdown?.querySelector('sl-menu-item[value="terminals"]');
      expect(item).not.toBeNull();
      expect(item?.querySelector('sl-icon[slot="prefix"]')?.getAttribute('name')).toBe('terminal');
      const directText = Array.from(item?.childNodes ?? [])
        .filter((n) => n.nodeType === Node.TEXT_NODE)
        .map((n) => n.textContent ?? '')
        .join('')
        .trim();
      expect(directText).toBe('Terminals');
      el.remove();
    }

    // Also verify the menu item direct text stays "Terminals" when the suffix count badge renders.
    const el = await mountHeader({ currentPath: '/' });
    window.dispatchEvent(new CustomEvent(TERMINAL_SESSION_COUNT_EVENT, { detail: { count: 3 } }));
    await el.updateComplete;
    const item = el.shadowRoot?.querySelector(
      '.compact-mode-dropdown sl-menu-item[value="terminals"]'
    );
    const directText = Array.from(item?.childNodes ?? [])
      .filter((n) => n.nodeType === Node.TEXT_NODE)
      .map((n) => n.textContent ?? '')
      .join('')
      .trim();
    expect(directText).toBe('Terminals');
    expect(item?.querySelector('.count-badge')?.textContent?.trim()).toBe('3');
  });
});

describe('mode switcher: wide Terminals chevron dropdown (ptone/scion#8284)', () => {
  const AGENT_1 = '11111111-1111-4111-8111-111111111111';
  const AGENT_2 = '22222222-2222-4222-8222-222222222222';
  const AGENT_3 = '33333333-3333-4333-8333-333333333333';
  const AGENT_CUR = '44444444-4444-4444-8444-444444444444';

  let navTargets: string[] = [];
  const onNav = (e: Event): void => {
    navTargets.push((e as CustomEvent<{ path: string }>).detail.path);
  };

  beforeEach(() => {
    navTargets = [];
    resetTerminalWorkspaceEventsForTests();
    document.addEventListener('nav-click', onNav);
  });

  afterEach(() => {
    document.removeEventListener('nav-click', onNav);
    resetTerminalWorkspaceEventsForTests();
  });

  function wideChevron(el: ScionHeader): HTMLButtonElement | null {
    return (
      el.shadowRoot?.querySelector<HTMLButtonElement>('.wide-center .terminals-menu-trigger') ??
      null
    );
  }

  function wideMenu(el: ScionHeader): HTMLElement | null {
    return el.shadowRoot?.querySelector<HTMLElement>('.wide-center .terminals-menu') ?? null;
  }

  async function openWideMenu(el: ScionHeader): Promise<void> {
    if (!wideMenu(el)) {
      wideChevron(el)?.click();
      await Promise.resolve();
      await el.updateComplete;
    }
  }

  function menuRows(el: ScionHeader): Array<{
    value: string | null;
    name: string;
    status: string;
    dot: string | null;
    disabled: boolean;
  }> {
    const items = Array.from(wideMenu(el)?.querySelectorAll('sl-menu-item') ?? []);
    return items.map((item) => ({
      value: item.getAttribute('value'),
      name:
        item.querySelector('.terminal-row-name')?.textContent?.trim() ??
        item.textContent?.trim() ??
        '',
      status: item.querySelector('.terminal-row-status')?.textContent?.trim() ?? '',
      dot: item.querySelector<HTMLElement>('.terminal-row-dot')?.dataset.dot ?? null,
      disabled: item.hasAttribute('disabled'),
    }));
  }

  it('renders the split-button chevron in wide and medium tiers and keeps dropdowns lazily unmounted', async () => {
    const el = await mountHeader({ currentPath: '/projects/p1' });

    const chevron = wideChevron(el);
    expect(chevron).not.toBeNull();
    expect(chevron?.getAttribute('aria-label')).toBe('Open terminals menu');
    expect(chevron?.getAttribute('aria-haspopup')).toBe('menu');
    expect(chevron?.getAttribute('aria-expanded')).toBe('false');
    expect(chevron?.hasAttribute('aria-keyshortcuts')).toBe(false);
    expect(chevron?.querySelector('sl-icon')?.getAttribute('name')).toBe('chevron-down');

    // Natural tab order inside the wide and medium segmented groups: Console -> Chat -> Terminals -> Open terminals menu.
    for (const scope of ['.wide-center', '.compact-mode-segments']) {
      const buttons = Array.from(
        el.shadowRoot?.querySelectorAll<HTMLButtonElement>(`${scope} .mode-switch button`) ?? []
      );
      expect(buttons.map((b) => b.getAttribute('aria-label'))).toEqual([
        'Console',
        'Chat',
        'Terminals (0)',
        'Open terminals menu',
      ]);
      // Dropdown and menu stay unmounted until the user opens the chevron (keeps closed DOM lean).
      expect(el.shadowRoot?.querySelector(`${scope} .terminals-dropdown`)).toBeNull();
      expect(el.shadowRoot?.querySelector(`${scope} .terminals-menu`)).toBeNull();
    }

    // Narrow mode dropdown stays unmounted of the Open terminals section until first sl-show.
    expect(el.shadowRoot?.querySelector('.compact-mode-dropdown sl-menu-label')).toBeNull();
    expect(wideMenu(el)).toBeNull();
  });

  it('gives the chevron a separate click target from the main Terminals button', async () => {
    const el = await mountHeader({ currentPath: '/projects/p1' });

    const chevron = wideChevron(el)!;
    chevron.click();
    await Promise.resolve();
    await el.updateComplete;
    await Promise.resolve();
    const dropdown = el.shadowRoot?.querySelector<HTMLElement>('.wide-center .terminals-dropdown');
    expect(dropdown).not.toBeNull();
    // Replacing the placeholder button with the mounted dropdown must keep focus on the trigger.
    expect(wideChevron(el)).not.toBe(chevron);
    expect(el.shadowRoot?.activeElement).toBe(wideChevron(el));
    dropdown?.dispatchEvent(new CustomEvent('sl-show'));
    await el.updateComplete;

    expect(navTargets).toEqual([]);
    expect(wideChevron(el)?.getAttribute('aria-expanded')).toBe('true');
    expect(wideChevron(el)?.getAttribute('aria-haspopup')).toBe('menu');

    dropdown?.dispatchEvent(new CustomEvent('sl-hide'));
    await el.updateComplete;
    expect(wideChevron(el)?.getAttribute('aria-expanded')).toBe('false');

    const mainBtn = el.shadowRoot?.querySelector<HTMLButtonElement>(
      '.wide-center .mode-switch button[data-mode="terminals"]'
    );
    mainBtn?.click();
    await new Promise((r) => setTimeout(r, 0));
    expect(navTargets).toEqual(['/terminals']);
  });

  it('shows the disabled empty state when no terminal is open and there is no current agent', async () => {
    const el = await mountHeader({ currentPath: '/projects/p1' });
    await openWideMenu(el);

    expect(menuRows(el)).toEqual([
      {
        value: null,
        name: 'No open terminals',
        status: '',
        dot: null,
        disabled: true,
      },
    ]);

    // Selecting the disabled empty item navigates nowhere.
    const emptyItem = wideMenu(el)?.querySelector('sl-menu-item') as HTMLElement;
    wideMenu(el)?.dispatchEvent(
      new CustomEvent('sl-select', { detail: { item: emptyItem }, bubbles: true })
    );
    expect(navTargets).toEqual([]);
  });

  it('lists open rail terminals in rail order with status indicators on dashboard and project routes', async () => {
    for (const currentPath of ['/', '/projects/p1']) {
      const el = await mountHeader({ currentPath });
      publishTerminalWorkspaceSnapshot({
        count: 2,
        sessions: [
          {
            agentId: AGENT_1,
            name: 'worker-alpha',
            dot: { colour: 'green', meaning: 'Connected' },
          },
          {
            agentId: AGENT_2,
            name: 'worker-beta',
            dot: { colour: 'grey', meaning: 'Not connected' },
          },
        ],
        focusedAgentId: AGENT_1,
      });
      await openWideMenu(el);
      await el.updateComplete;

      expect(menuRows(el)).toEqual([
        {
          value: AGENT_1,
          name: 'worker-alpha',
          status: 'Connected',
          dot: 'green',
          disabled: false,
        },
        {
          value: AGENT_2,
          name: 'worker-beta',
          status: 'Not connected',
          dot: 'grey',
          disabled: false,
        },
      ]);
      el.remove();
    }
  });

  it('lists the current agent first as "not open" when absent from the rail, and deduplicates it first when open', async () => {
    publishTerminalWorkspaceSnapshot({
      count: 2,
      sessions: [
        {
          agentId: AGENT_1,
          name: 'worker-alpha',
          dot: { colour: 'green', meaning: 'Connected' },
        },
        {
          agentId: AGENT_2,
          name: 'worker-beta',
          dot: { colour: 'amber', meaning: 'Connecting' },
        },
      ],
      focusedAgentId: null,
    });
    setAgentPageCurrentAgent({ agentId: AGENT_CUR, name: 'current-dev' });

    // Agent detail route where current agent is NOT in the rail: listed first as "not open".
    const el = await mountHeader({ currentPath: `/agents/${AGENT_CUR}` });
    await openWideMenu(el);
    expect(menuRows(el)).toEqual([
      {
        value: AGENT_CUR,
        name: 'current-dev',
        status: 'not open',
        dot: null,
        disabled: false,
      },
      {
        value: AGENT_1,
        name: 'worker-alpha',
        status: 'Connected',
        dot: 'green',
        disabled: false,
      },
      {
        value: AGENT_2,
        name: 'worker-beta',
        status: 'Connecting',
        dot: 'amber',
        disabled: false,
      },
    ]);

    // Agent detail/edit route where current agent IS in the rail (2nd item): lifted to row 1 and deduplicated.
    el.currentPath = `/agents/${AGENT_2}/edit`;
    setAgentPageCurrentAgent({ agentId: AGENT_2, name: 'worker-beta' });
    await el.updateComplete;
    expect(menuRows(el)).toEqual([
      {
        value: AGENT_2,
        name: 'worker-beta',
        status: 'Connecting',
        dot: 'amber',
        disabled: false,
      },
      {
        value: AGENT_1,
        name: 'worker-alpha',
        status: 'Connected',
        dot: 'green',
        disabled: false,
      },
    ]);

    // Collection/create/graph routes under /agents have no current agent.
    for (const nonDetail of ['/agents', '/agents/new', `/agents/graph?focus=${AGENT_CUR}`]) {
      el.currentPath = nonDetail;
      await el.updateComplete;
      expect(menuRows(el).map((r) => r.value)).toEqual([AGENT_1, AGENT_2]);
    }
  });

  it('resolves current agent across chat DM, thread defaultAgent, user DM, space, and terminals focused pane', async () => {
    publishTerminalWorkspaceSnapshot({
      count: 3,
      sessions: [
        { agentId: AGENT_1, name: 'one', dot: { colour: 'green', meaning: 'Connected' } },
        { agentId: AGENT_2, name: 'two', dot: { colour: 'green', meaning: 'Connected' } },
        { agentId: AGENT_3, name: 'three', dot: { colour: 'grey', meaning: 'Not connected' } },
      ],
      focusedAgentId: AGENT_3,
    });

    // Chat agent DM (URL key fallback before chat page publishes, then with published name).
    const dmPath = `/chat/dm/${encodeURIComponent(`dm:agent:${AGENT_CUR}:user:u1`)}`;
    const el = await mountHeader({ currentPath: dmPath });
    await openWideMenu(el);
    expect(menuRows(el)[0]).toMatchObject({
      value: AGENT_CUR,
      name: AGENT_CUR,
      status: 'not open',
    });

    setChatCurrentAgent({ agentId: AGENT_CUR, name: 'dm-helper' });
    await el.updateComplete;
    expect(menuRows(el)[0]).toMatchObject({
      value: AGENT_CUR,
      name: 'dm-helper',
      status: 'not open',
    });

    // Human-to-human DM resolves to null even if chat state had not cleared yet.
    el.currentPath = `/chat/dm/${encodeURIComponent('dm:user:u1:user:u2')}`;
    await el.updateComplete;
    expect(menuRows(el).map((r) => r.value)).toEqual([AGENT_1, AGENT_2, AGENT_3]);

    // Thread with resolved defaultAgent (AGENT_2, already open in rail -> lifted to row 1).
    setChatCurrentAgent({ agentId: AGENT_2, name: 'two' });
    el.currentPath = '/chat/my-project/thread-general';
    await el.updateComplete;
    expect(menuRows(el).map((r) => r.value)).toEqual([AGENT_2, AGENT_1, AGENT_3]);

    // Bare /chat and /chat/space/:id resolve to null.
    for (const noAgentChat of ['/chat', '/chat/space/proj-1']) {
      el.currentPath = noAgentChat;
      await el.updateComplete;
      expect(menuRows(el).map((r) => r.value)).toEqual([AGENT_1, AGENT_2, AGENT_3]);
    }

    // Terminals view uses focusedAgentId (AGENT_3 -> lifted to row 1).
    el.currentPath = '/terminals?lv=1&lp=two-columns&s0=1&s1=3';
    await el.updateComplete;
    expect(menuRows(el).map((r) => r.value)).toEqual([AGENT_3, AGENT_1, AGENT_2]);
  });

  it('selecting a row navigates via openTerminal and notifies the terminal workspace', async () => {
    publishTerminalWorkspaceSnapshot({
      count: 1,
      sessions: [
        { agentId: AGENT_1, name: 'worker-alpha', dot: { colour: 'green', meaning: 'Connected' } },
      ],
      focusedAgentId: null,
    });
    const el = await mountHeader({ currentPath: '/projects/p1' });
    await openWideMenu(el);

    const selectedEvents: string[] = [];
    const onDropdownSelect = (e: Event): void => {
      selectedEvents.push((e as CustomEvent<TerminalDropdownSelectDetail>).detail.agentId);
    };
    window.addEventListener(TERMINAL_DROPDOWN_SELECT_EVENT, onDropdownSelect);
    try {
      const item = wideMenu(el)?.querySelector(`sl-menu-item[value="${AGENT_1}"]`) as HTMLElement;
      wideMenu(el)?.dispatchEvent(
        new CustomEvent('sl-select', { detail: { item }, bubbles: true })
      );
      await Promise.resolve();

      expect(navTargets).toEqual([`/terminals/${AGENT_1}`]);
      expect(selectedEvents).toEqual([AGENT_1]);
    } finally {
      window.removeEventListener(TERMINAL_DROPDOWN_SELECT_EVENT, onDropdownSelect);
    }
  });

  it('focuses and sets currentItem on the first menu item when Enter or Space opens sl-dropdown', async () => {
    publishTerminalWorkspaceSnapshot({
      count: 2,
      sessions: [
        { agentId: AGENT_1, name: 'worker-alpha', dot: { colour: 'green', meaning: 'Connected' } },
        {
          agentId: AGENT_2,
          name: 'worker-beta',
          dot: { colour: 'grey', meaning: 'Not connected' },
        },
      ],
      focusedAgentId: null,
    });
    const el = await mountHeader({ currentPath: '/projects/p1' });
    await openWideMenu(el);
    const chevron = wideChevron(el)!;
    const dropdown = el.shadowRoot?.querySelector('.wide-center .terminals-dropdown') as
      | (HTMLElement & {
          open?: boolean;
          updateComplete?: Promise<boolean>;
          getMenu?: () => { setCurrentItem: (item: HTMLElement) => void };
        })
      | null;
    const items = Array.from(wideMenu(el)!.querySelectorAll<HTMLElement>('sl-menu-item'));
    expect(items).toHaveLength(2);
    // No hardcoded tabindex="0" on items; Shoelace SlMenu manages roving tabindex.
    expect(items[0].hasAttribute('tabindex')).toBe(false);

    const setCurrentItem = vi.fn((item: HTMLElement) => {
      for (const it of items) it.tabIndex = it === item ? 0 : -1;
    });
    dropdown!.updateComplete = Promise.resolve(true);
    dropdown!.getMenu = (): { setCurrentItem: (item: HTMLElement) => void } => ({
      setCurrentItem,
    });
    // Simulate SlDropdown's bubble-phase keydown toggling `open` on Enter/Space.
    dropdown!.addEventListener('keydown', (e: KeyboardEvent): void => {
      if (e.key === 'Enter' || e.key === ' ') dropdown!.open = !dropdown!.open;
    });

    const waitAfterOpen = async (): Promise<void> => {
      await Promise.resolve();
      await Promise.resolve();
      await new Promise((r) => requestAnimationFrame(() => r(undefined)));
    };

    for (const key of ['Enter', ' ']) {
      dropdown!.open = false;
      chevron.focus();
      chevron.dispatchEvent(new KeyboardEvent('keydown', { key, bubbles: true, cancelable: true }));
      await waitAfterOpen();
      expect(el.shadowRoot?.activeElement).toBe(items[0]);
      expect(setCurrentItem).toHaveBeenLastCalledWith(items[0]);
    }

    // When Enter/Space closes an already-open dropdown, focus stays on the trigger.
    setCurrentItem.mockClear();
    dropdown!.open = true;
    chevron.focus();
    chevron.dispatchEvent(
      new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true })
    );
    await waitAfterOpen();
    expect(el.shadowRoot?.activeElement).toBe(chevron);
    expect(setCurrentItem).not.toHaveBeenCalled();
  });

  it('hydrates from the retained snapshot on late mount and clears on ACCOUNT_TEARDOWN_EVENT', async () => {
    publishTerminalWorkspaceSnapshot({
      count: 2,
      sessions: [
        { agentId: AGENT_1, name: 'worker-alpha', dot: { colour: 'green', meaning: 'Connected' } },
        {
          agentId: AGENT_2,
          name: 'worker-beta',
          dot: { colour: 'grey', meaning: 'Not connected' },
        },
      ],
      focusedAgentId: AGENT_1,
    });

    // Late-mounted header (e.g. new shell created when switching to Chat) sees snapshot immediately.
    const el = await mountHeader({ currentPath: '/chat' });
    const mainBtn = el.shadowRoot?.querySelector(
      '.wide-center .mode-switch button[data-mode="terminals"]'
    );
    expect(mainBtn?.getAttribute('aria-label')).toBe('Terminals (2)');
    await openWideMenu(el);
    expect(menuRows(el).map((r) => r.name)).toEqual(['worker-alpha', 'worker-beta']);

    // Account teardown clears both the mounted header and future mounts.
    dispatchTeardown('logout');
    await el.updateComplete;
    expect(mainBtn?.getAttribute('aria-label')).toBe('Terminals (0)');
    expect(menuRows(el)).toEqual([
      { value: null, name: 'No open terminals', status: '', dot: null, disabled: true },
    ]);
  });

  it('defines a >=44px coarse-pointer touch target rule for the chevron and narrow mode triggers', () => {
    const cssText = String((customElements.get('scion-header') as { styles?: unknown })?.styles);
    expect(cssText).toContain('.terminals-menu-trigger');
    expect(cssText).toContain('.mode-trigger');
    expect(cssText).toContain('min-width: 44px');
    expect(cssText).toContain('min-height: 44px');
  });

  it('supports the medium-tier split-button chevron dropdown (ptone/scion#8440)', async () => {
    publishTerminalWorkspaceSnapshot({
      count: 1,
      sessions: [
        { agentId: AGENT_1, name: 'worker-alpha', dot: { colour: 'green', meaning: 'Connected' } },
      ],
      focusedAgentId: null,
    });
    setAgentPageCurrentAgent({ agentId: AGENT_CUR, name: 'current-dev' });

    const el = await mountHeader({ currentPath: `/agents/${AGENT_CUR}` });
    const mediumChevron = (): HTMLButtonElement | null =>
      el.shadowRoot?.querySelector<HTMLButtonElement>(
        '.compact-mode-segments .terminals-menu-trigger'
      ) ?? null;
    const mediumMenu = (): HTMLElement | null =>
      el.shadowRoot?.querySelector<HTMLElement>('.compact-mode-segments .terminals-menu') ?? null;

    const initialTrigger = mediumChevron()!;
    expect(initialTrigger).not.toBeNull();
    expect(mediumMenu()).toBeNull();

    initialTrigger.click();
    await Promise.resolve();
    await el.updateComplete;
    await Promise.resolve();

    expect(mediumMenu()).not.toBeNull();
    expect(el.shadowRoot?.activeElement).toBe(mediumChevron());

    const items = Array.from(mediumMenu()!.querySelectorAll<HTMLElement>('sl-menu-item'));
    expect(items.map((i) => i.getAttribute('value'))).toEqual([AGENT_CUR, AGENT_1]);
    expect(items[0].getAttribute('aria-label')).toBe('current-dev, not open');
    expect(items[1].getAttribute('aria-label')).toBe('worker-alpha, Connected');

    const selectedEvents: string[] = [];
    const onDropdownSelect = (e: Event): void => {
      selectedEvents.push((e as CustomEvent<TerminalDropdownSelectDetail>).detail.agentId);
    };
    window.addEventListener(TERMINAL_DROPDOWN_SELECT_EVENT, onDropdownSelect);
    try {
      mediumMenu()!.dispatchEvent(
        new CustomEvent('sl-select', { detail: { item: items[0] }, bubbles: true })
      );
      await Promise.resolve();
      expect(navTargets).toEqual([`/terminals/${AGENT_CUR}`]);
      expect(selectedEvents).toEqual([AGENT_CUR]);
    } finally {
      window.removeEventListener(TERMINAL_DROPDOWN_SELECT_EVENT, onDropdownSelect);
    }
  });

  it('renders the narrow-tier Open terminals section lazily with current agent first, empty state, and selection (ptone/scion#8440)', async () => {
    const el = await mountHeader({ currentPath: '/projects/p1' });
    const narrowDd = el.shadowRoot?.querySelector('.compact-mode-dropdown sl-dropdown');
    const narrowMenu = el.shadowRoot?.querySelector('.compact-mode-dropdown sl-menu');
    expect(narrowMenu?.querySelector('sl-menu-label')).toBeNull();

    // First sl-show lazily mounts the section with the disabled empty state.
    narrowDd?.dispatchEvent(new CustomEvent('sl-show'));
    await Promise.resolve();
    await el.updateComplete;

    expect(narrowMenu?.querySelector('sl-divider')).not.toBeNull();
    expect(narrowMenu?.querySelector('sl-menu-label')?.textContent?.trim()).toBe('Open terminals');
    const emptyItem = narrowMenu?.querySelector('sl-menu-item.terminals-empty-item');
    expect(emptyItem?.hasAttribute('disabled')).toBe(true);
    expect(emptyItem?.textContent?.trim()).toBe('No open terminals');

    // Populating snapshot + current agent lists current agent first as not open, then open rail sessions.
    publishTerminalWorkspaceSnapshot({
      count: 1,
      sessions: [
        { agentId: AGENT_1, name: 'worker-alpha', dot: { colour: 'green', meaning: 'Connected' } },
      ],
      focusedAgentId: null,
    });
    setAgentPageCurrentAgent({ agentId: AGENT_CUR, name: 'current-dev' });
    el.currentPath = `/agents/${AGENT_CUR}`;
    await el.updateComplete;

    const terminalItems = Array.from(
      narrowMenu?.querySelectorAll<HTMLElement>('sl-menu-item[value^="terminal:"]') ?? []
    );
    expect(terminalItems.map((i) => i.getAttribute('value'))).toEqual([
      `terminal:${AGENT_CUR}`,
      `terminal:${AGENT_1}`,
    ]);
    expect(terminalItems[0].getAttribute('aria-label')).toBe('current-dev, not open');
    expect(terminalItems[1].getAttribute('aria-label')).toBe('worker-alpha, Connected');

    const selectedEvents: string[] = [];
    const onDropdownSelect = (e: Event): void => {
      selectedEvents.push((e as CustomEvent<TerminalDropdownSelectDetail>).detail.agentId);
    };
    window.addEventListener(TERMINAL_DROPDOWN_SELECT_EVENT, onDropdownSelect);
    try {
      narrowMenu?.dispatchEvent(
        new CustomEvent('sl-select', {
          detail: { item: { value: `terminal:${AGENT_1}` } },
          bubbles: true,
        })
      );
      await Promise.resolve();
      expect(navTargets).toEqual([`/terminals/${AGENT_1}`]);
      expect(selectedEvents).toEqual([AGENT_1]);
    } finally {
      window.removeEventListener(TERMINAL_DROPDOWN_SELECT_EVENT, onDropdownSelect);
    }
  });

  it('hides the narrow-tier Open terminals section in Terminals mode and keeps it in Console and Chat modes (ptone/scion#12153)', async () => {
    publishTerminalWorkspaceSnapshot({
      count: 2,
      sessions: [
        { agentId: AGENT_1, name: 'worker-alpha', dot: { colour: 'green', meaning: 'Connected' } },
        { agentId: AGENT_2, name: 'worker-beta', dot: { colour: 'amber', meaning: 'Connecting' } },
      ],
      focusedAgentId: AGENT_1,
    });

    // Opened directly on Terminals routes: Open terminals section stays absent.
    for (const currentPath of [
      '/terminals',
      `/terminals/${AGENT_1}`,
      '/terminals?lv=1&lp=two-columns&s0=&s1=',
    ]) {
      const el = await mountHeader({ currentPath });
      const dd = el.shadowRoot?.querySelector('.compact-mode-dropdown sl-dropdown');
      const menu = el.shadowRoot?.querySelector('.compact-mode-dropdown sl-menu');
      dd?.dispatchEvent(new CustomEvent('sl-show'));
      await Promise.resolve();
      await el.updateComplete;

      expect(menu?.querySelector('sl-divider')).toBeNull();
      expect(menu?.querySelector('sl-menu-label')).toBeNull();
      expect(menu?.querySelectorAll('sl-menu-item[value^="terminal:"]')).toHaveLength(0);
      expect(menu?.querySelector('sl-menu-item[value="dashboard"]')).not.toBeNull();
      expect(menu?.querySelector('sl-menu-item[value="chat"]')).not.toBeNull();
      expect(menu?.querySelector('sl-menu-item[value="terminals"]')).not.toBeNull();
      el.remove();
    }

    // Opened in Console mode: section is present; navigating to Terminals hides it;
    // navigating to Chat shows it again.
    const el = await mountHeader({ currentPath: '/projects/p1' });
    const dd = el.shadowRoot?.querySelector('.compact-mode-dropdown sl-dropdown');
    const menu = el.shadowRoot?.querySelector('.compact-mode-dropdown sl-menu');
    dd?.dispatchEvent(new CustomEvent('sl-show'));
    await Promise.resolve();
    await el.updateComplete;

    expect(menu?.querySelector('sl-divider')).not.toBeNull();
    expect(menu?.querySelector('sl-menu-label')?.textContent?.trim()).toBe('Open terminals');
    expect(
      Array.from(menu?.querySelectorAll('sl-menu-item[value^="terminal:"]') ?? []).map((i) =>
        i.getAttribute('value')
      )
    ).toEqual([`terminal:${AGENT_1}`, `terminal:${AGENT_2}`]);

    el.currentPath = `/terminals/${AGENT_1}`;
    await el.updateComplete;
    expect(menu?.querySelector('sl-divider')).toBeNull();
    expect(menu?.querySelector('sl-menu-label')).toBeNull();
    expect(menu?.querySelectorAll('sl-menu-item[value^="terminal:"]')).toHaveLength(0);

    el.currentPath = '/chat/space/p1';
    await el.updateComplete;
    expect(menu?.querySelector('sl-divider')).not.toBeNull();
    expect(menu?.querySelector('sl-menu-label')?.textContent?.trim()).toBe('Open terminals');
    expect(menu?.querySelectorAll('sl-menu-item[value^="terminal:"]')).toHaveLength(2);
  });

  it('keeps aria-expanded scoped per tier so opening medium does not mark wide expanded', async () => {
    const el = await mountHeader({ currentPath: '/projects/p1' });
    const medTrigger = (): HTMLButtonElement | null =>
      el.shadowRoot?.querySelector<HTMLButtonElement>(
        '.compact-mode-segments .terminals-menu-trigger'
      ) ?? null;

    medTrigger()!.click();
    await Promise.resolve();
    await el.updateComplete;
    await Promise.resolve();

    const medDd = el.shadowRoot?.querySelector('.compact-mode-segments .terminals-dropdown');
    const wideDd = el.shadowRoot?.querySelector('.wide-center .terminals-dropdown');
    medDd?.dispatchEvent(new CustomEvent('sl-show'));
    await el.updateComplete;

    expect(medTrigger()?.getAttribute('aria-expanded')).toBe('true');
    expect(wideChevron(el)?.getAttribute('aria-expanded')).toBe('false');

    wideDd?.dispatchEvent(new CustomEvent('sl-show'));
    await el.updateComplete;
    expect(wideChevron(el)?.getAttribute('aria-expanded')).toBe('true');
    expect(medTrigger()?.getAttribute('aria-expanded')).toBe('false');

    wideDd?.dispatchEvent(new CustomEvent('sl-hide'));
    await el.updateComplete;
    expect(wideChevron(el)?.getAttribute('aria-expanded')).toBe('false');
  });

  it('unsubscribes on disconnect and resubscribes once when the same header instance reconnects after mount (O1)', async () => {
    setAgentPageCurrentAgent({ agentId: AGENT_CUR, name: 'initial-name' });
    const el = await mountHeader({ currentPath: `/agents/${AGENT_CUR}` });
    await openWideMenu(el);
    expect(menuRows(el)[0].name).toBe('initial-name');

    // Disconnect: current-agent events while detached must not trigger updates.
    const updateSpy = vi.spyOn(el, 'requestUpdate');
    try {
      el.remove();
      updateSpy.mockClear();
      setAgentPageCurrentAgent({ agentId: AGENT_CUR, name: 'while-disconnected' });
      expect(updateSpy).not.toHaveBeenCalled();

      // Reconnect the exact same header instance.
      document.body.appendChild(el);
      await el.updateComplete;
      updateSpy.mockClear();

      // A CURRENT_AGENT_CHANGED_EVENT after reconnect must trigger exactly one update (no double subscribe).
      setAgentPageCurrentAgent({ agentId: AGENT_CUR, name: 'renamed-after-reconnect' });
      expect(updateSpy).toHaveBeenCalledTimes(1);
      await el.updateComplete;
      expect(menuRows(el)[0].name).toBe('renamed-after-reconnect');
    } finally {
      updateSpy.mockRestore();
    }
  });
});

describe('lazy notification tray loading (ptone/scion#10290)', () => {
  afterEach(() => {
    document.body.innerHTML = '';
  });

  it('upgrades <scion-notification-tray>, hides its internal trigger, and opens its panel on bell click', async () => {
    const el = await mountHeader({
      user: { id: 'u1', email: 'u1@example.com', name: 'User One' },
    });

    await vi.waitFor(() => {
      const trayEl = el.shadowRoot?.querySelector('scion-notification-tray');
      const innerBtn = trayEl?.shadowRoot?.querySelector<HTMLElement>('.bell-btn');
      expect(innerBtn).not.toBeNull();
      expect(innerBtn?.style.display).toBe('none');
    });

    const bellBtn = el.shadowRoot?.querySelector<HTMLElement>(
      '.wide-right sl-icon-button[name="bell"]'
    );
    expect(bellBtn).not.toBeNull();
    bellBtn!.click();

    await vi.waitFor(() => {
      const trayEl = el.shadowRoot?.querySelector('scion-notification-tray');
      expect(trayEl?.shadowRoot?.querySelector('[role="dialog"]')).not.toBeNull();
    });
  });
});

describe('shared frame', () => {
  it('keeps a single account menu and an initial when the profile image fails', async () => {
    const el = await mountHeader({ user: { ...TEST_USER, avatar: '/photo' } });
    const root = el.shadowRoot!;
    expect(root.querySelectorAll('.user-trigger')).toHaveLength(1);
    const img = root.querySelector<HTMLImageElement>('.user-trigger img')!;
    img.dispatchEvent(new Event('error'));
    expect(img.hidden).toBe(true);
    expect(root.querySelector('.user-trigger')?.textContent?.trim()).toBe('U');
    expect(root.querySelector('sl-menu-item[value="logout"]')).not.toBeNull();
  });
  it('moves the desktop collapse action to the header', async () => {
    const el = await mountHeader({ currentPath: '/agents' });
    el.showMobileMenu = true;
    const toggle = vi.fn();
    el.addEventListener('sidebar-toggle', toggle);
    await el.updateComplete;
    const button = el.shadowRoot!.querySelector('button.mobile-menu-btn') as HTMLButtonElement;
    expect(button.getAttribute('aria-expanded')).toBe('true');
    button.click();
    expect(toggle).toHaveBeenCalledOnce();
    el.railCollapsed = true;
    await el.updateComplete;
    expect(button.getAttribute('aria-expanded')).toBe('false');
  });
});

describe('header theme control', () => {
  beforeEach(() => {
    localStorage.removeItem('scion-theme');
    document.documentElement.removeAttribute('data-theme');
    document.documentElement.classList.remove('sl-theme-dark');
  });

  afterEach(() => {
    localStorage.removeItem('scion-theme');
    document.documentElement.removeAttribute('data-theme');
    document.documentElement.classList.remove('sl-theme-dark');
  });

  it('omits the standalone toolbar theme button when signed in and renders the slide toggle in the account menu', async () => {
    const el = await mountHeader();
    const root = el.shadowRoot!;

    expect(root.querySelector('.header-right > sl-icon-button')).toBeNull();
    expect(root.querySelector('[value="theme"]')).toBeNull();

    const dropdown = root.querySelector('.user-dropdown');
    const menu = dropdown?.querySelector('sl-menu');
    const toggle = menu?.querySelector<HTMLButtonElement>(':scope > button.theme-switch-row');
    expect(toggle).not.toBeNull();
    expect(toggle!.type).toBe('button');
    expect(toggle!.getAttribute('role')).toBe('menuitemcheckbox');
    expect(toggle!.getAttribute('aria-label')).toBe('Theme, toggle dark mode');
    expect(toggle!.getAttribute('aria-checked')).toBe('false');
    const track = toggle!.querySelector('.toggle-track');
    expect(track?.classList.contains('dark')).toBe(false);

    const sun = toggle!.querySelector('.theme-switch sl-icon[name="sun"]');
    const moon = toggle!.querySelector('.theme-switch sl-icon[name="moon"]');
    expect(sun?.classList.contains('active-icon')).toBe(true);
    expect(sun?.getAttribute('aria-hidden')).toBe('true');
    expect(moon?.classList.contains('active-icon')).toBe(false);
    expect(moon?.getAttribute('aria-hidden')).toBe('true');
  });

  it('toggles theme, persists to localStorage, and does not close the dropdown or navigate', async () => {
    const el = await mountHeader();
    const root = el.shadowRoot!;
    const dropdown = root.querySelector('.user-dropdown') as HTMLElement & { hide?: () => void };
    const menu = dropdown.querySelector('sl-menu')!;
    const toggle = menu.querySelector<HTMLButtonElement>('button.theme-switch-row')!;

    const hideSpy = vi.fn();
    dropdown.hide = hideSpy;
    const selectSpy = vi.fn();
    menu.addEventListener('sl-select', selectSpy);
    const navSpy = vi.fn();
    el.addEventListener('nav-click', navSpy);
    const themeEvents: string[] = [];
    el.addEventListener('theme-change', (e: Event) => {
      themeEvents.push((e as CustomEvent<{ theme: string }>).detail.theme);
    });

    toggle.click();
    await el.updateComplete;

    expect(toggle.getAttribute('aria-checked')).toBe('true');
    expect(toggle.querySelector('.toggle-track')?.classList.contains('dark')).toBe(true);
    expect(document.documentElement.getAttribute('data-theme')).toBe('dark');
    expect(document.documentElement.classList.contains('sl-theme-dark')).toBe(true);
    expect(localStorage.getItem('scion-theme')).toBe('dark');
    expect(themeEvents).toEqual(['dark']);
    expect(
      dropdown
        .querySelector('.theme-switch sl-icon[name="moon"]')
        ?.classList.contains('active-icon')
    ).toBe(true);
    expect(
      dropdown.querySelector('.theme-switch sl-icon[name="sun"]')?.classList.contains('active-icon')
    ).toBe(false);
    expect(hideSpy).not.toHaveBeenCalled();
    expect(selectSpy).not.toHaveBeenCalled();
    expect(navSpy).not.toHaveBeenCalled();

    // Toggling back restores light mode.
    toggle.click();
    await el.updateComplete;

    expect(toggle.getAttribute('aria-checked')).toBe('false');
    expect(toggle.querySelector('.toggle-track')?.classList.contains('dark')).toBe(false);
    expect(document.documentElement.getAttribute('data-theme')).toBe('light');
    expect(document.documentElement.classList.contains('sl-theme-dark')).toBe(false);
    expect(localStorage.getItem('scion-theme')).toBe('light');
    expect(themeEvents).toEqual(['dark', 'light']);
  });

  it('prevents Enter and Space on the slide toggle from bubbling to sl-menu', async () => {
    const el = await mountHeader();
    const root = el.shadowRoot!;
    const menu = root.querySelector('.user-dropdown sl-menu')!;
    const toggle = root.querySelector<HTMLButtonElement>('.user-dropdown button.theme-switch-row')!;

    const menuKeydownSpy = vi.fn();
    menu.addEventListener('keydown', menuKeydownSpy);

    toggle.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }));
    toggle.dispatchEvent(new KeyboardEvent('keydown', { key: ' ', bubbles: true }));
    expect(menuKeydownSpy).not.toHaveBeenCalled();

    // Escape still bubbles so sl-dropdown can close the menu.
    toggle.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }));
    expect(menuKeydownSpy).toHaveBeenCalledTimes(1);
  });

  it('preserves saved dark theme state on mount', async () => {
    localStorage.setItem('scion-theme', 'dark');
    const el = await mountHeader();
    const toggle = el.shadowRoot!.querySelector<HTMLButtonElement>(
      '.user-dropdown button.theme-switch-row'
    )!;
    expect(toggle.getAttribute('aria-checked')).toBe('true');
    expect(toggle.querySelector('.toggle-track')?.classList.contains('dark')).toBe(true);
    expect(document.documentElement.getAttribute('data-theme')).toBe('dark');
  });

  it('keeps Profile as the first menu item on wide screens', async () => {
    vi.stubGlobal(
      'matchMedia',
      vi.fn((query: string) => ({
        matches: query === '(min-width: 1101px)',
        media: query,
        addEventListener: () => {},
        removeEventListener: () => {},
      }))
    );
    const el = await mountHeader();
    const firstItem = el.shadowRoot!.querySelector('.user-dropdown sl-menu sl-menu-item');
    expect(firstItem?.getAttribute('value')).toBe('profile');
  });

  it('keeps a standalone theme control in the toolbar when signed out', async () => {
    const el = await mountHeader({ user: null });
    const root = el.shadowRoot!;

    expect(root.querySelector('.user-dropdown')).toBeNull();
    expect(root.querySelector('.sign-in-link')).not.toBeNull();

    const button = root.querySelector<HTMLElement>('.header-right > sl-icon-button');
    expect(button).not.toBeNull();
    expect(button!.getAttribute('name')).toBe('moon');
    expect(button!.getAttribute('label')).toBe('Switch to dark mode');

    button!.click();
    await el.updateComplete;

    expect(button!.getAttribute('name')).toBe('sun');
    expect(button!.getAttribute('label')).toBe('Switch to light mode');
    expect(document.documentElement.getAttribute('data-theme')).toBe('dark');
    expect(localStorage.getItem('scion-theme')).toBe('dark');
  });
});

describe('account avatar rendering', () => {
  afterEach(() => {
    document.body.innerHTML = '';
  });

  it('renders the profile image when user.avatar is set', async () => {
    const avatarUrl = 'https://lh3.googleusercontent.com/a/example-photo';
    const el = await mountHeader({
      user: { id: 'u1', email: 'preston@example.com', name: 'Preston', avatar: avatarUrl },
    });
    const trigger = el.shadowRoot!.querySelector('.user-trigger');
    expect(trigger).not.toBeNull();
    expect(trigger?.textContent?.trim()).toBe('P');

    const img = trigger?.querySelector<HTMLImageElement>('img');
    expect(img).not.toBeNull();
    expect(img?.getAttribute('src')).toBe(avatarUrl);
    expect(img?.getAttribute('referrerpolicy')).toBe('no-referrer');
    expect(img?.hidden).toBe(false);

    img!.dispatchEvent(new Event('error'));
    expect(img!.hidden).toBe(true);

    img!.dispatchEvent(new Event('load'));
    expect(img!.hidden).toBe(false);
  });

  it('renders only the initial without an img when user.avatar is absent', async () => {
    const el = await mountHeader({
      user: { id: 'u2', email: 'proxy@example.com', name: 'Proxy User' },
    });
    const trigger = el.shadowRoot!.querySelector('.user-trigger');
    expect(trigger).not.toBeNull();
    expect(trigger?.textContent?.trim()).toBe('P');
    expect(trigger?.querySelector('img')).toBeNull();
  });
});

describe('Voice Mode global toolbar mic control (VM-3A-toolbar)', () => {
  afterEach(() => {
    document.body.innerHTML = '';
    resetVoiceEventsStateForTests();
    resetVoiceLoaderForTests();
    delete window.__SCION_FEATURES__;
    resetServerFlagStateForTests();
  });

  function installMockVoiceModule() {
    const beginPushToTalk = vi.fn(() => Promise.resolve());
    const endPushToTalk = vi.fn();
    const toggleTalk = vi.fn(() => Promise.resolve());
    const cancelActiveInput = vi.fn();
    const micOff = vi.fn();
    const teardownVoiceController = vi.fn();
    const mockMod = {
      getVoiceController: () => ({
        beginPushToTalk,
        endPushToTalk,
        toggleTalk,
        cancelActiveInput,
        micOff,
      }),
      teardownVoiceController,
    } as unknown as VoiceControllerModule;
    return {
      mockMod,
      beginPushToTalk,
      endPushToTalk,
      toggleTalk,
      cancelActiveInput,
      micOff,
      preload: () => loadVoiceController(() => Promise.resolve(mockMod)),
    };
  }

  async function getVoiceHost(el: ScionHeader): Promise<ScionVoiceMicButton | null> {
    await el.updateComplete;
    const host = el.shadowRoot!.querySelector<ScionVoiceMicButton>('scion-voice-mic-button');
    if (host) await host.updateComplete;
    return host;
  }

  it('renders a single native mic button + adjacent status dot when hub.voice_mode is enabled (including cold entry via /chat) and hides when disabled', async () => {
    setServerFlags({ [VOICE_MODE_FLAG]: false });
    const hiddenEl = await mountHeader({ currentPath: '/chat' });
    expect(await getVoiceHost(hiddenEl)).toBeNull();

    setServerFlags({ [VOICE_MODE_FLAG]: true });
    const host = await getVoiceHost(hiddenEl);
    expect(host).not.toBeNull();
    const buttons = host!.shadowRoot!.querySelectorAll<HTMLButtonElement>('.voice-mic-btn');
    expect(buttons).toHaveLength(1);
    expect(buttons[0].tagName).toBe('BUTTON');
    expect(host!.shadowRoot!.querySelectorAll('.voice-status-dot')).toHaveLength(1);

    // Runtime Hub disable removes the toolbar control immediately
    setServerFlags({ [VOICE_MODE_FLAG]: false });
    expect(await getVoiceHost(hiddenEl)).toBeNull();
  });

  it('maps D-12 icon, dot, aria-label, title, and aria-pressed across disconnected, connected, local listening, capturing, and unavailable states', async () => {
    setServerFlags({ [VOICE_MODE_FLAG]: true });
    const el = await mountHeader({ currentPath: '/chat' });
    const host = (await getVoiceHost(el))!;
    const getBtn = () => host.shadowRoot!.querySelector<HTMLButtonElement>('.voice-mic-btn')!;
    const getIcon = () => getBtn().querySelector('sl-icon')!.getAttribute('name');
    const getDot = () =>
      host.shadowRoot!.querySelector<HTMLElement>('.voice-status-dot')!.dataset.dotState;

    // 1. Disconnected, mic off -> slashed mic-mute + gray (disconnected) dot
    publishVoiceChromeSnapshot({
      micState: 'mic_off',
      connectionState: 'disconnected',
      localListening: false,
      pendingReplyCount: 0,
      playbackActive: false,
      errorMessage: null,
    });
    await host.updateComplete;
    expect(getIcon()).toBe('mic-mute');
    expect(getDot()).toBe('disconnected');
    expect(getBtn().getAttribute('aria-pressed')).toBe('false');
    expect(getBtn().getAttribute('aria-label')).toContain('Disconnected');
    expect(getBtn().getAttribute('title')).toContain('Hold or press Space to talk');

    // 2. Connected, mic off -> slashed mic-mute + green (connected) dot
    publishVoiceChromeSnapshot({
      micState: 'mic_off',
      connectionState: 'connected',
      localListening: false,
      pendingReplyCount: 0,
      playbackActive: false,
      errorMessage: null,
    });
    await host.updateComplete;
    expect(getIcon()).toBe('mic-mute');
    expect(getDot()).toBe('connected');
    expect(getBtn().getAttribute('aria-label')).toContain('Connected');

    // 3. Listening locally for hotwords -> unslashed mic + green (connected) or gray (disconnected) dot
    setVoiceCapabilities({ hotwordAvailable: true });
    setVoicePreferences({ mode: 'hotword' });
    publishVoiceChromeSnapshot({
      micState: 'on_device',
      connectionState: 'connected',
      localListening: true,
      pendingReplyCount: 0,
      playbackActive: false,
      errorMessage: null,
    });
    await host.updateComplete;
    expect(getIcon()).toBe('mic');
    expect(getDot()).toBe('connected');
    expect(getBtn().getAttribute('aria-label')).toMatch(/Waiting for 'Hey Scion' · On device/i);

    publishVoiceChromeSnapshot({
      micState: 'on_device',
      connectionState: 'disconnected',
      localListening: true,
      pendingReplyCount: 0,
      playbackActive: false,
      errorMessage: null,
    });
    await host.updateComplete;
    expect(getIcon()).toBe('mic');
    expect(getDot()).toBe('disconnected');

    // 4. Capturing a request -> unslashed mic + prominent pulsing red (capturing) dot + aria-pressed=true
    setVoicePreferences({ mode: 'push_to_talk' });
    publishVoiceChromeSnapshot({
      micState: 'sending',
      connectionState: 'connected',
      localListening: false,
      pendingReplyCount: 0,
      playbackActive: false,
      errorMessage: null,
    });
    await host.updateComplete;
    expect(getIcon()).toBe('mic');
    expect(getDot()).toBe('capturing');
    expect(getBtn().getAttribute('aria-pressed')).toBe('true');
    expect(getBtn().getAttribute('aria-label')).toMatch(/sending/i);

    // 5. Unavailable saved mode (hotword when !hotwordAvailable) -> aria-disabled=true, blocks activation
    setVoiceCapabilities({ hotwordAvailable: false });
    setVoicePreferences({ mode: 'hotword' });
    publishVoiceChromeSnapshot({
      micState: 'mic_off',
      connectionState: 'disconnected',
      localListening: false,
      pendingReplyCount: 0,
      playbackActive: false,
      errorMessage: null,
    });
    await host.updateComplete;
    expect(getBtn().getAttribute('aria-disabled')).toBe('true');
    expect(getBtn().dataset.unavailable).toBe('true');
    expect(getBtn().getAttribute('aria-label')).toMatch(/Hotword mode unavailable/i);
  });

  it('handles pointer & keyboard hold/release, Escape/blur/lostpointercapture cancel, ignores key repeat, and never triggers from Chat typing', async () => {
    setServerFlags({ [VOICE_MODE_FLAG]: true });
    const mock = installMockVoiceModule();
    await mock.preload();

    const el = await mountHeader({ currentPath: '/chat' });
    const host = (await getVoiceHost(el))!;
    const btn = host.shadowRoot!.querySelector<HTMLButtonElement>('.voice-mic-btn')!;

    // Typing Space/Enter in a Chat composer outside the header never triggers capture
    const chatComposer = document.createElement('textarea');
    document.body.appendChild(chatComposer);
    chatComposer.dispatchEvent(new KeyboardEvent('keydown', { key: ' ', bubbles: true }));
    chatComposer.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }));
    expect(mock.beginPushToTalk).not.toHaveBeenCalled();

    // Keyboard Space hold + repeat produces a single beginPushToTalk, keyup commits
    btn.dispatchEvent(new KeyboardEvent('keydown', { key: ' ', bubbles: true }));
    btn.dispatchEvent(new KeyboardEvent('keydown', { key: ' ', repeat: true, bubbles: true }));
    expect(mock.beginPushToTalk).toHaveBeenCalledTimes(1);
    btn.dispatchEvent(new KeyboardEvent('keyup', { key: ' ', bubbles: true }));
    expect(mock.endPushToTalk).toHaveBeenCalledWith('release', 'commit');

    // Pointer hold + lostpointercapture cancels
    btn.dispatchEvent(
      new PointerEvent('pointerdown', { isPrimary: true, button: 0, pointerId: 7, bubbles: true })
    );
    expect(mock.beginPushToTalk).toHaveBeenCalledTimes(2);
    btn.dispatchEvent(new Event('lostpointercapture'));
    expect(mock.endPushToTalk).toHaveBeenLastCalledWith('focus_lost', 'discard');

    // Keyboard Enter hold + Escape cancels
    btn.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }));
    btn.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }));
    expect(mock.endPushToTalk).toHaveBeenLastCalledWith('cancel', 'discard');

    // Pointer hold + blur cancels
    btn.dispatchEvent(
      new PointerEvent('pointerdown', { isPrimary: true, button: 0, pointerId: 8, bubbles: true })
    );
    btn.dispatchEvent(new Event('blur'));
    expect(mock.endPushToTalk).toHaveBeenLastCalledWith('focus_lost', 'discard');
  });

  it('starts toggle-talk in Voice header, survives shell swap to Chat header, and stops in Chat header', async () => {
    setServerFlags({ [VOICE_MODE_FLAG]: true });
    setVoicePreferences({ mode: 'toggle_talk' });
    const mock = installMockVoiceModule();
    await mock.preload();

    const voiceHeader = await mountHeader({ currentPath: '/voice' });
    const voiceHost = (await getVoiceHost(voiceHeader))!;
    const voiceBtn = voiceHost.shadowRoot!.querySelector<HTMLButtonElement>('.voice-mic-btn')!;
    voiceBtn.click();
    expect(mock.toggleTalk).toHaveBeenCalledTimes(1);

    // Simulate active sending state and shell swap (/voice -> /chat unmounts voiceHeader)
    publishVoiceChromeSnapshot({
      micState: 'sending',
      connectionState: 'connected',
      localListening: false,
      pendingReplyCount: 0,
      playbackActive: false,
      errorMessage: null,
    });
    voiceHeader.remove();
    // Unmounting header during shell swap must NOT cancel active toggle-talk
    expect(mock.endPushToTalk).not.toHaveBeenCalled();
    expect(mock.cancelActiveInput).not.toHaveBeenCalled();

    const chatHeader = await mountHeader({ currentPath: '/chat' });
    const chatHost = (await getVoiceHost(chatHeader))!;
    const chatBtn = chatHost.shadowRoot!.querySelector<HTMLButtonElement>('.voice-mic-btn')!;
    expect(chatBtn.getAttribute('aria-pressed')).toBe('true');
    chatBtn.click();
    expect(mock.toggleTalk).toHaveBeenCalledTimes(2);
  });

  it('ignores activation on a hidden <scion-header> subtree (e.g. retained #terminal-workspace)', async () => {
    setServerFlags({ [VOICE_MODE_FLAG]: true });
    setVoicePreferences({ mode: 'toggle_talk' });
    const mock = installMockVoiceModule();
    await mock.preload();

    const hiddenHost = document.createElement('div');
    hiddenHost.hidden = true;
    document.body.appendChild(hiddenHost);
    const el = document.createElement('scion-header');
    el.currentPath = '/terminals';
    hiddenHost.appendChild(el);
    const host = (await getVoiceHost(el))!;

    const btn = host.shadowRoot!.querySelector<HTMLButtonElement>('.voice-mic-btn')!;
    btn.click();
    expect(mock.toggleTalk).not.toHaveBeenCalled();
  });

  it('prevents capture when hub.voice_mode is disabled or mode changes while loadVoiceController() is pending', async () => {
    // 1. Disabling hub.voice_mode in-tab while dynamic import is in flight
    setServerFlags({ [VOICE_MODE_FLAG]: true });
    setVoicePreferences({ mode: 'toggle_talk' });
    const mock1 = installMockVoiceModule();
    let resolveImport1!: (mod: VoiceControllerModule) => void;
    const pending1 = loadVoiceController(
      () =>
        new Promise<VoiceControllerModule>((resolve) => {
          resolveImport1 = resolve;
        })
    );

    const el1 = await mountHeader({ currentPath: '/chat' });
    const host1 = (await getVoiceHost(el1))!;
    host1.shadowRoot!.querySelector<HTMLButtonElement>('.voice-mic-btn')!.click();

    // Disable hub.voice_mode before dynamic import settles
    setServerFlags({ [VOICE_MODE_FLAG]: false });
    await el1.updateComplete;
    resolveImport1(mock1.mockMod);
    await pending1;
    await Promise.resolve();
    expect(mock1.toggleTalk).not.toHaveBeenCalled();

    // 2. Changing activation mode while dynamic import is in flight
    el1.remove();
    resetVoiceLoaderForTests();
    delete window.__SCION_FEATURES__;
    resetServerFlagStateForTests();
    setServerFlags({ [VOICE_MODE_FLAG]: true });
    setVoicePreferences({ mode: 'toggle_talk' });

    const mock2 = installMockVoiceModule();
    let resolveImport2!: (mod: VoiceControllerModule) => void;
    const pending2 = loadVoiceController(
      () =>
        new Promise<VoiceControllerModule>((resolve) => {
          resolveImport2 = resolve;
        })
    );

    const el2 = await mountHeader({ currentPath: '/chat' });
    const host2 = (await getVoiceHost(el2))!;
    host2.shadowRoot!.querySelector<HTMLButtonElement>('.voice-mic-btn')!.click();

    // Switch mode before dynamic import settles
    setVoicePreferences({ mode: 'push_to_talk' });
    resolveImport2(mock2.mockMod);
    await pending2;
    await Promise.resolve();
    expect(mock2.toggleTalk).not.toHaveBeenCalled();
    expect(mock2.beginPushToTalk).not.toHaveBeenCalled();
  });
});

describe('header wordmark narrow breakpoint', () => {
  it('hides the wordmark visually (icon-only) up to 420px', async () => {
    const { ScionHeader: Header } = await import('./header.js');
    const css = String(Header.styles instanceof Array ? Header.styles.join('') : Header.styles);
    const block = /@media \(max-width: 420px\)\s*\{\s*\.logo-text\s*\{([^}]*)\}/.exec(css);
    expect(block?.[1]).toContain('clip-path: inset(50%)');
    expect(block?.[1]).toContain('position: absolute');
  });
});

describe('mode dropdown: pending Live updates count', () => {
  const setPending = (n: number): void => {
    getVoiceProactiveStore().setUnreadPendingCount(n, false);
  };
  const liveHost = (el: ScionHeader): HTMLElement | null | undefined =>
    el.shadowRoot?.querySelector<HTMLElement>(
      '.compact-mode-dropdown sl-menu-item[value="voice"] scion-voice-live-count'
    );
  const liveBadge = (el: ScionHeader): Element | null | undefined =>
    liveHost(el)?.shadowRoot?.querySelector('.count-badge');
  const settle = async (el: ScionHeader): Promise<void> => {
    await el.updateComplete;
    await (liveHost(el) as unknown as { updateComplete?: Promise<unknown> } | null)?.updateComplete;
  };
  const mountLive = (): Promise<ScionHeader> => mountHeader({ currentPath: '/' });
  const setChat = (count: number): void => {
    window.dispatchEvent(new CustomEvent(CHAT_UNREAD_COUNT_EVENT, { detail: { count } }));
  };
  const chatBadge = (el: ScionHeader): Element | null | undefined =>
    el.shadowRoot?.querySelector('.compact-mode-dropdown sl-menu-item[value="chat"] .chat-count');

  beforeEach(() => {
    // Earlier suites can leave a pinned voice flag behind; start clean.
    delete window.__SCION_FEATURES__;
    resetServerFlagStateForTests();
    setServerFlags({ [VOICE_MODE_FLAG]: true, 'web.native_chat': true });
  });

  afterEach(() => {
    setPending(0);
    setChat(0);
    document.body.innerHTML = '';
    delete window.__SCION_FEATURES__;
    resetServerFlagStateForTests();
  });

  it('shows a Live-only count beside Live with an accessible label and no click target', async () => {
    const el = await mountLive();
    setPending(4);
    await settle(el);
    const badge = liveBadge(el)!;
    expect(badge.textContent?.trim()).toBe('4');
    expect(liveHost(el)?.getAttribute('slot')).toBe('suffix');
    expect(badge.getAttribute('aria-label')).toBe('4 pending Live updates');
    expect(liveHost(el)?.closest('a, button')).toBeNull();
    expect(badge.closest('a, button')).toBeNull();
    expect(chatBadge(el)).toBeNull();
  });

  it('shows a Chat-only count without a Live count', async () => {
    const el = await mountLive();
    setChat(2);
    await settle(el);
    expect(chatBadge(el)?.textContent?.trim()).toBe('2');
    expect(liveBadge(el)).toBeNull();
  });

  it('keeps unequal Chat and Live counts independent', async () => {
    const el = await mountLive();
    setChat(2);
    setPending(7);
    await settle(el);
    expect(chatBadge(el)?.textContent?.trim()).toBe('2');
    expect(liveBadge(el)?.textContent?.trim()).toBe('7');
  });

  it('shows no badge at zero and removes it when the count clears', async () => {
    const el = await mountLive();
    await el.updateComplete;
    expect(liveBadge(el)).toBeNull();
    setPending(3);
    await settle(el);
    expect(liveBadge(el)).not.toBeNull();
    setPending(0);
    await settle(el);
    expect(liveBadge(el)).toBeNull();
  });

  it('never shows a Live count on the closed trigger or the persistent tabs', async () => {
    const el = await mountLive();
    setPending(5);
    await settle(el);
    const root = el.shadowRoot!;
    expect(
      root.querySelector('.compact-mode-dropdown .mode-trigger scion-voice-live-count')
    ).toBeNull();
    expect(root.querySelector('.mode-trigger')?.textContent).not.toContain('5');
    for (const tab of root.querySelectorAll('.mode-switch button[data-mode="voice"]')) {
      expect(tab.textContent).not.toContain('5');
      expect(
        tab.querySelector('.count-badge, .chat-unread-badge, scion-voice-live-count')
      ).toBeNull();
      expect(tab.getAttribute('aria-label')).toBe('Live Assistant');
    }
  });

  it('does not mark anything read when the menu opens', async () => {
    const store = getVoiceProactiveStore();
    const spy = vi.spyOn(store, 'setUnreadPendingCount');
    const el = await mountLive();
    setPending(3);
    spy.mockClear();
    const dropdown = el.shadowRoot!.querySelector('.compact-mode-dropdown')!;
    dropdown.dispatchEvent(new CustomEvent('sl-show', { bubbles: true, composed: true }));
    await el.updateComplete;
    expect(spy).not.toHaveBeenCalled();
    expect(store.getState().unreadPendingCount).toBe(3);
    spy.mockRestore();
  });

  it('shows no Live count when voice mode is off', async () => {
    setServerFlags({ [VOICE_MODE_FLAG]: false });
    const el = await mountHeader({ currentPath: '/' });
    setPending(3);
    await settle(el);
    expect(liveHost(el)).toBeNull();
  });
});
