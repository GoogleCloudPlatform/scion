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

// @vitest-environment happy-dom

import { describe, it, expect, vi, beforeAll, beforeEach, afterEach } from 'vitest';
import { apiFetch } from '../../../client/api.js';
import { showConfirm } from '../confirm-dialog.js';
import { showToast } from '../../../utils/toast.js';
import {
  CONVERSATION_LIFECYCLE_FLAG,
  resetServerFlagStateForTests,
  setFeatureFlag,
} from '../../../utils/feature-flags.js';
import type { ChatDMListEntry } from '../../../client/chat-unread-dms.js';
import type { ChatSpace, ChatSpaceThread } from './chat-space-rail.js';

/* eslint-disable @typescript-eslint/no-explicit-any -- `el` is the rail
   custom element accessed through its private fields, matching sibling
   chat-space-rail-*.test.ts files. */

vi.mock('../../../client/api.js', async () => {
  const actual =
    await vi.importActual<typeof import('../../../client/api.js')>('../../../client/api.js');
  return {
    ...actual,
    apiFetch: vi.fn(() => Promise.resolve(new Response('{}', { status: 200 }))),
  };
});

vi.mock('../confirm-dialog.js', () => ({
  showConfirm: vi.fn(() => Promise.resolve(true)),
}));

vi.mock('../../../utils/toast.js', () => ({
  showToast: vi.fn(),
}));

const apiFetchMock = vi.mocked(apiFetch);
const showConfirmMock = vi.mocked(showConfirm);
const showToastMock = vi.mocked(showToast);

const SPACE: ChatSpace = {
  projectId: 'proj-1',
  projectName: 'Alpha',
  projectSlug: 'alpha',
  unreadCount: 0,
  hasUnreadMention: false,
};

const THREAD_ACTIVE: ChatSpaceThread = {
  id: 'topic-1',
  name: 'general',
  isGeneral: true,
  pinned: false,
  conversationId: 'conv-topic-1',
  hasUnread: false,
  hasUnreadMention: false,
};

const DM_AGENT: ChatDMListEntry = {
  conversationKey: 'dm:user:u1:agent:a1',
  conversationId: 'conv-dm-agent',
  peerId: 'a1',
  peerKind: 'agent',
  peerName: 'worker-bot',
  lastMessageId: 'msg-1',
  hasUnread: true,
  muted: false,
};

const DM_USER: ChatDMListEntry = {
  conversationKey: 'dm:user:u1:user:u2',
  conversationId: 'conv-dm-user',
  peerId: 'u2',
  peerKind: 'user',
  peerName: 'Alice',
  lastMessageId: 'msg-2',
  hasUnread: true,
  muted: false,
};

async function mountRail(opts?: {
  spaces?: ChatSpace[];
  threads?: ChatSpaceThread[];
  dms?: ChatDMListEntry[];
  filter?: 'all' | 'unread';
  selectedProjectId?: string;
}): Promise<any> {
  const el = document.createElement('scion-chat-space-rail') as any;
  document.body.appendChild(el);
  await new Promise((r) => setTimeout(r, 0));
  el.currentUserId = 'u1';
  el.spaces = opts?.spaces ?? [SPACE];
  el.threadsBySpace = new Map([[SPACE.projectId, opts?.threads ?? [THREAD_ACTIVE]]]);
  el.collapsedSpaces = new Set<string>();
  el.loading = false;
  el.dms = opts?.dms ?? [DM_AGENT, DM_USER];
  el.selectedProjectId = opts?.selectedProjectId ?? SPACE.projectId;
  if (opts?.filter) el.spaceFilter = opts.filter;
  await el.updateComplete;
  return el;
}

describe('scion-chat-space-rail conversation lifecycle', () => {
  beforeAll(async () => {
    await import('./chat-space-rail.js');
  });

  beforeEach(() => {
    vi.clearAllMocks();
    resetServerFlagStateForTests();
    delete window.__SCION_FEATURES__;
    apiFetchMock.mockResolvedValue(new Response('{}', { status: 200 }));
    showConfirmMock.mockResolvedValue(true);
  });

  afterEach(() => {
    delete window.__SCION_FEATURES__;
    resetServerFlagStateForTests();
    document.body.innerHTML = '';
  });

  it('hides all lifecycle affordances when hub.conversation_lifecycle is off (criterion 18)', async () => {
    setFeatureFlag(CONVERSATION_LIFECYCLE_FLAG, false);
    const el = await mountRail({ filter: 'unread' });

    expect(el.shadowRoot.querySelector('[data-archived-section]')).toBeNull();
    expect(el.shadowRoot.querySelector('[data-dm-menu-btn]')).toBeNull();

    // Right-clicking a DM row opens no menu
    const dmRow = el.shadowRoot.querySelector('.dm-item') as HTMLElement;
    expect(dmRow).not.toBeNull();
    dmRow.dispatchEvent(new MouseEvent('contextmenu', { bubbles: true, cancelable: true }));
    await el.updateComplete;
    expect(el.shadowRoot.querySelector('.context-menu')).toBeNull();

    // Thread menu does not offer Archive
    const actions = el.threadMenuActions(THREAD_ACTIVE, SPACE.projectId);
    expect(actions.some((a: { id: string }) => a.id === 'archive' || a.id === 'unarchive')).toBe(
      false
    );
  });

  it('offers DM menu actions and deletes agent/user DMs with peer-specific copy (criterion 14)', async () => {
    setFeatureFlag(CONVERSATION_LIFECYCLE_FLAG, true);
    const el = await mountRail({ filter: 'unread' });

    const menuBtns = el.shadowRoot.querySelectorAll('[data-dm-menu-btn]');
    expect(menuBtns.length).toBe(2);

    // Open menu on agent DM
    (menuBtns[0] as HTMLButtonElement).click();
    await el.updateComplete;
    const menuItems = Array.from(
      el.shadowRoot.querySelectorAll('.context-menu .context-menu-item')
    ).map((n) => (n as HTMLElement).textContent?.trim());
    expect(menuItems).toContain('Mark as read');
    expect(menuItems).toContain('Archive');
    expect(menuItems).toContain('Copy as Markdown');
    expect(menuItems).toContain('Download as Markdown');
    expect(menuItems).toContain('Delete');

    // Delete agent DM
    apiFetchMock.mockResolvedValueOnce(new Response(null, { status: 204 }));
    const deletedEvents: CustomEvent[] = [];
    el.addEventListener('conversation-deleted', (e: Event) => deletedEvents.push(e as CustomEvent));
    const deleteBtn = Array.from(
      el.shadowRoot.querySelectorAll('.context-menu .context-menu-item')
    ).find((n) => (n as HTMLElement).textContent?.includes('Delete')) as HTMLElement;
    deleteBtn.click();
    await vi.waitFor(() => {
      expect(apiFetchMock).toHaveBeenCalledWith('/api/v1/conversations/conv-dm-agent', {
        method: 'DELETE',
      });
    });
    expect(showConfirmMock).toHaveBeenCalledWith(
      "Delete your conversation with worker-bot? It's removed for everyone in it. This can't be undone.",
      expect.objectContaining({ variant: 'danger' })
    );
    // Rail emits conversation-deleted and leaves parent-owned `dms` prop unmutated.
    expect(deletedEvents).toHaveLength(1);
    expect(deletedEvents[0].detail.conversationKey).toBe(DM_AGENT.conversationKey);
    expect(el.dms).toHaveLength(2);
    // Simulate parent updating `dms` prop after handling conversation-deleted.
    el.dms = el.dms.filter((d: ChatDMListEntry) => d.conversationKey !== DM_AGENT.conversationKey);
    await el.updateComplete;

    // Delete user-to-user DM checks peer-named copy
    apiFetchMock.mockResolvedValueOnce(new Response(null, { status: 204 }));
    const remainingBtn = el.shadowRoot.querySelector('[data-dm-menu-btn]') as HTMLButtonElement;
    remainingBtn.click();
    await el.updateComplete;
    const deleteBtn2 = Array.from(
      el.shadowRoot.querySelectorAll('.context-menu .context-menu-item')
    ).find((n) => (n as HTMLElement).textContent?.includes('Delete')) as HTMLElement;
    deleteBtn2.click();
    await vi.waitFor(() => {
      expect(apiFetchMock).toHaveBeenCalledWith('/api/v1/conversations/conv-dm-user', {
        method: 'DELETE',
      });
    });
    expect(showConfirmMock).toHaveBeenLastCalledWith(
      "Delete your conversation with Alice? It's also removed for Alice. This can't be undone.",
      expect.objectContaining({ variant: 'danger' })
    );
  });

  it('adds Archive to thread menu and shows last_thread message on 409', async () => {
    setFeatureFlag(CONVERSATION_LIFECYCLE_FLAG, true);
    const el = await mountRail({ filter: 'all' });

    const actions = el.threadMenuActions(THREAD_ACTIVE, SPACE.projectId);
    const archiveAction = actions.find((a: { id: string }) => a.id === 'archive');
    expect(archiveAction).toBeDefined();

    apiFetchMock.mockResolvedValueOnce(
      new Response(
        JSON.stringify({ error: { code: 'last_thread', message: 'cannot archive last' } }),
        { status: 409 }
      )
    );
    archiveAction.run();
    await vi.waitFor(() => {
      expect(showToastMock).toHaveBeenCalledWith(
        'A project needs at least one active thread.',
        'danger'
      );
    });
  });

  it('lazily loads archived DMs and threads in the collapsed Archived disclosure and unarchives (criterion 15)', async () => {
    setFeatureFlag(CONVERSATION_LIFECYCLE_FLAG, true);
    const el = await mountRail({ filter: 'all' });

    // Collapsed by default — no archived fetches yet
    const toggle = el.shadowRoot.querySelector('[data-archived-toggle]') as HTMLButtonElement;
    expect(toggle).not.toBeNull();
    expect(toggle.getAttribute('aria-expanded')).toBe('false');
    expect(apiFetchMock).not.toHaveBeenCalledWith('/api/v1/chat/dms?archived=only');

    apiFetchMock.mockImplementation((url: string) => {
      if (url === '/api/v1/chat/dms?archived=only') {
        return Promise.resolve(
          new Response(
            JSON.stringify({
              dms: [
                {
                  conversationKey: 'dm:user:u1:agent:a9',
                  conversationId: 'conv-arch-dm',
                  peerId: 'a9',
                  peerKind: 'agent',
                  peerName: 'archived-bot',
                  archivedAt: '2026-11-28T00:00:00Z',
                },
              ],
            }),
            { status: 200 }
          )
        );
      }
      if (url === '/api/v1/chat/spaces/proj-1/threads?archived=only') {
        return Promise.resolve(
          new Response(
            JSON.stringify({
              threads: [
                {
                  id: 'topic-arch-1',
                  name: 'old-topic',
                  isGeneral: false,
                  pinned: false,
                  conversationId: 'conv-arch-topic',
                  archivedAt: '2026-11-28T00:00:00Z',
                  hasUnread: false,
                  hasUnreadMention: false,
                },
              ],
            }),
            { status: 200 }
          )
        );
      }
      if (url === '/api/v1/conversations/conv-arch-dm/unarchive') {
        return Promise.resolve(new Response('{}', { status: 200 }));
      }
      return Promise.resolve(new Response('{}', { status: 200 }));
    });

    toggle.click();
    await vi.waitFor(() => {
      expect(
        el.shadowRoot.querySelector('[data-archived-dm-key="dm:user:u1:agent:a9"]')
      ).not.toBeNull();
      expect(
        el.shadowRoot.querySelector('[data-archived-thread-id="topic-arch-1"]')
      ).not.toBeNull();
    });

    // Unarchive the DM via its kebab menu
    const archDmRow = el.shadowRoot.querySelector(
      '[data-archived-dm-key="dm:user:u1:agent:a9"]'
    ) as HTMLElement;
    const archDmMenuBtn = archDmRow.querySelector('[data-dm-menu-btn]') as HTMLButtonElement;
    archDmMenuBtn.click();
    await el.updateComplete;

    const unarchiveBtn = Array.from(
      el.shadowRoot.querySelectorAll('.context-menu .context-menu-item')
    ).find((n) => (n as HTMLElement).textContent?.includes('Unarchive')) as HTMLElement;
    expect(unarchiveBtn).toBeDefined();
    unarchiveBtn.click();

    await vi.waitFor(() => {
      expect(apiFetchMock).toHaveBeenCalledWith('/api/v1/conversations/conv-arch-dm/unarchive', {
        method: 'POST',
      });
    });
    await el.updateComplete;
    expect(el.shadowRoot.querySelector('[data-archived-dm-key="dm:user:u1:agent:a9"]')).toBeNull();
  });

  it('updates archived lists on live DM lifecycle events without mutating dms prop and auto-unarchives on message', async () => {
    setFeatureFlag(CONVERSATION_LIFECYCLE_FLAG, true);
    const el = await mountRail({ filter: 'unread' });
    el.archivedDMs = [{ ...DM_AGENT, archivedAt: '2026-11-28T00:00:00Z' }];

    el.handleDMLifecycleEvent({
      conversationKey: DM_AGENT.conversationKey,
      conversationId: DM_AGENT.conversationId,
      action: 'deleted',
    });
    expect(el.archivedDMs).toHaveLength(0);
    // Parent-owned `dms` prop is untouched by rail
    expect(el.dms).toHaveLength(2);

    // Seed archived DM and simulate incoming message auto-unarchive
    el.archivedDMs = [{ ...DM_USER, archivedAt: '2026-11-28T00:00:00Z' }];
    expect(el.isArchivedKey(DM_USER.conversationKey)).toBe(true);
    el.handleIncomingMessageAutoUnarchive(DM_USER.conversationKey);
    expect(el.isArchivedKey(DM_USER.conversationKey)).toBe(false);
  });

  it('keeps kebab buttons keyboard-operable on Enter and Space across all four row types (R1)', async () => {
    setFeatureFlag(CONVERSATION_LIFECYCLE_FLAG, true);
    const el = await mountRail({ filter: 'unread' });
    const dmSelects: Event[] = [];
    const threadSelects: Event[] = [];
    el.addEventListener('dm-select', (e: Event) => dmSelects.push(e));
    el.addEventListener('thread-select', (e: Event) => threadSelects.push(e));

    const assertKebabKeydownIgnoredByRow = (btn: HTMLButtonElement): void => {
      for (const key of ['Enter', ' ']) {
        const ev = new KeyboardEvent('keydown', { key, bubbles: true, cancelable: true });
        btn.dispatchEvent(ev);
        expect(ev.defaultPrevented).toBe(false);
      }
    };

    // 1. Unread DM row kebab
    const unreadBtn = el.shadowRoot.querySelector(
      '.dm-item [data-dm-menu-btn]'
    ) as HTMLButtonElement;
    expect(unreadBtn).not.toBeNull();
    assertKebabKeydownIgnoredByRow(unreadBtn);
    expect(dmSelects).toHaveLength(0);

    // 2. Archived DM & 3. Archived thread kebabs
    el.archivedExpanded = true;
    el.archivedDMs = [{ ...DM_USER, archivedAt: '2026-11-28T00:00:00Z' }];
    el.archivedThreadsBySpace = new Map([
      [
        SPACE.projectId,
        [{ ...THREAD_ACTIVE, id: 'topic-arch', name: 'old', archivedAt: '2026-11-28T00:00:00Z' }],
      ],
    ]);
    await el.updateComplete;

    const archDmBtn = el.shadowRoot.querySelector(
      '[data-archived-dm-key] [data-dm-menu-btn]'
    ) as HTMLButtonElement;
    const archThreadBtn = el.shadowRoot.querySelector(
      '[data-archived-thread-id] [data-thread-menu-btn]'
    ) as HTMLButtonElement;
    expect(archDmBtn).not.toBeNull();
    expect(archThreadBtn).not.toBeNull();
    assertKebabKeydownIgnoredByRow(archDmBtn);
    assertKebabKeydownIgnoredByRow(archThreadBtn);
    expect(dmSelects).toHaveLength(0);
    expect(threadSelects).toHaveLength(0);

    // 4. Starred DM row kebab
    el.spaceFilter = 'starred';
    el.starred.status = 'ready';
    el.starred.rows = [
      {
        conversationKey: DM_USER.conversationKey,
        conversationKind: 'dm',
        conversationName: 'Alice',
      },
    ];
    el.starredVersion++;
    await el.updateComplete;
    const starredBtn = el.shadowRoot.querySelector(
      '[data-starred-key] [data-dm-menu-btn]'
    ) as HTMLButtonElement;
    expect(starredBtn).not.toBeNull();
    assertKebabKeydownIgnoredByRow(starredBtn);
    expect(dmSelects).toHaveLength(0);
  });

  it('emits conversation-read-state-changed on DM mark-read instead of mutating dms prop', async () => {
    setFeatureFlag(CONVERSATION_LIFECYCLE_FLAG, true);
    const el = await mountRail({ filter: 'unread' });
    const events: CustomEvent[] = [];
    el.addEventListener('conversation-read-state-changed', (e: Event) =>
      events.push(e as CustomEvent)
    );
    apiFetchMock.mockResolvedValueOnce(new Response('{}', { status: 200 }));

    const menuBtn = el.shadowRoot.querySelector('[data-dm-menu-btn]') as HTMLButtonElement;
    menuBtn.click();
    await el.updateComplete;
    const markReadBtn = Array.from(
      el.shadowRoot.querySelectorAll('.context-menu .context-menu-item')
    ).find((n) => (n as HTMLElement).textContent?.includes('Mark as read')) as HTMLElement;
    markReadBtn.click();

    await vi.waitFor(() => {
      expect(events).toHaveLength(1);
    });
    expect(events[0].detail).toEqual({
      conversationKey: DM_AGENT.conversationKey,
      hasUnread: false,
    });
    expect(el.dms[0].hasUnread).toBe(true);
  });

  it('sets archivedError when space-switch archived thread load rejects', async () => {
    setFeatureFlag(CONVERSATION_LIFECYCLE_FLAG, true);
    const el = await mountRail({ filter: 'all', selectedProjectId: 'proj-1' });
    el.archivedExpanded = true;
    await el.updateComplete;

    apiFetchMock.mockResolvedValueOnce(new Response('boom', { status: 500 }));
    el.selectedProjectId = 'proj-2';
    await el.updateComplete;
    await vi.waitFor(() => {
      expect(el.archivedError).toBe(true);
    });
  });

  it('keeps Archived thread list fresh when archiving while disclosure is collapsed (menu and SSE)', async () => {
    setFeatureFlag(CONVERSATION_LIFECYCLE_FLAG, true);
    const secondThread: ChatSpaceThread = {
      id: 'topic-2',
      name: 'release',
      isGeneral: false,
      pinned: false,
      conversationId: 'conv-topic-2',
      hasUnread: false,
      hasUnreadMention: false,
    };
    const thirdThread: ChatSpaceThread = {
      id: 'topic-3',
      name: 'ops',
      isGeneral: false,
      pinned: false,
      conversationId: 'conv-topic-3',
      hasUnread: false,
      hasUnreadMention: false,
    };
    const el = await mountRail({
      filter: 'all',
      threads: [THREAD_ACTIVE, secondThread, thirdThread],
    });

    // 1. Expand Archived (initial load returns empty, marks space loaded)
    let archivedThreadsServer: ChatSpaceThread[] = [];
    apiFetchMock.mockImplementation((url: string) => {
      if (url === '/api/v1/chat/dms?archived=only') {
        return Promise.resolve(new Response(JSON.stringify({ dms: [] }), { status: 200 }));
      }
      if (url === '/api/v1/chat/spaces/proj-1/threads?archived=only') {
        return Promise.resolve(
          new Response(JSON.stringify({ threads: archivedThreadsServer }), { status: 200 })
        );
      }
      if (url === '/api/v1/conversations/conv-topic-2/archive') {
        return Promise.resolve(
          new Response(
            JSON.stringify({
              conversation: { id: 'conv-topic-2', archivedAt: '2026-11-29T00:00:00Z' },
            }),
            { status: 200 }
          )
        );
      }
      return Promise.resolve(new Response('{}', { status: 200 }));
    });

    const toggle = el.shadowRoot.querySelector('[data-archived-toggle]') as HTMLButtonElement;
    toggle.click();
    await vi.waitFor(() => {
      expect(el.hasLoadedArchivedDMs()).toBe(true);
    });
    await el.updateComplete;

    // 2. Collapse Archived
    toggle.click();
    await el.updateComplete;
    expect(el.archivedExpanded).toBe(false);

    // 3. Archive topic-2 via menu while collapsed
    const archiveAction = el
      .threadMenuActions(secondThread, SPACE.projectId)
      .find((a: { id: string }) => a.id === 'archive');
    archiveAction.run();
    await vi.waitFor(() => {
      expect(apiFetchMock).toHaveBeenCalledWith('/api/v1/conversations/conv-topic-2/archive', {
        method: 'POST',
      });
    });

    // 4. Expand Archived -> topic-2 must appear!
    toggle.click();
    await vi.waitFor(() => {
      expect(el.shadowRoot.querySelector('[data-archived-thread-id="topic-2"]')).not.toBeNull();
    });

    // 5. Collapse again, then receive SSE `archived` for topic-3 while collapsed
    toggle.click();
    await el.updateComplete;
    archivedThreadsServer = [
      { ...secondThread, archivedAt: '2026-11-29T00:00:00Z' },
      { ...thirdThread, archivedAt: '2026-11-29T00:01:00Z' },
    ];
    el.handleTopicLifecycleEvent(SPACE.projectId, 'archived', {
      id: thirdThread.id,
      projectId: SPACE.projectId,
      name: thirdThread.name,
      archivedAt: '2026-11-29T00:01:00Z',
    });

    // 6. Expand Archived -> topic-3 must appear too!
    toggle.click();
    await vi.waitFor(() => {
      expect(el.shadowRoot.querySelector('[data-archived-thread-id="topic-3"]')).not.toBeNull();
    });
  });

  it('hides bulk cleanup menu items and dialog when experiment is off', async () => {
    setFeatureFlag(CONVERSATION_LIFECYCLE_FLAG, false);
    const el = await mountRail({ filter: 'unread' });
    expect(el.shadowRoot.querySelectorAll('[data-bulk-cleanup-menu-item]').length).toBe(0);
    expect(el.shadowRoot.querySelector('scion-chat-bulk-cleanup-dialog')).toBeNull();
  });

  it('exposes bulk cleanup menu items in DM header, rail header, and space header when experiment is on', async () => {
    setFeatureFlag(CONVERSATION_LIFECYCLE_FLAG, true);
    const el = await mountRail({ filter: 'unread' });

    // DM section header menu opens direct bulk cleanup
    const dmHeaderMenu = el.shadowRoot.querySelector('.dm-header sl-menu') as HTMLElement;
    expect(dmHeaderMenu).not.toBeNull();
    const dmItem = dmHeaderMenu.querySelector('[value="bulk-cleanup"]') as HTMLElement;
    expect(dmItem?.textContent).toContain('Clean up inactive conversations');
    dmHeaderMenu.dispatchEvent(new CustomEvent('sl-select', { detail: { item: dmItem } }));
    await el.updateComplete;

    const dialog = el.shadowRoot.querySelector('scion-chat-bulk-cleanup-dialog') as any;
    expect(dialog).not.toBeNull();
    expect(dialog.open).toBe(true);
    expect(dialog.mode).toBe('direct');

    // Close and switch to All filter, then open from space header menu -> group mode with projectId
    dialog.dispatchEvent(new CustomEvent('bulk-cleanup-close', { bubbles: true, composed: true }));
    el.spaceFilter = 'all';
    await el.updateComplete;
    expect(dialog.open).toBe(false);

    const spaceMenu = el.shadowRoot.querySelector(
      '.space-section:not(.dm-section) .space-header sl-menu'
    ) as HTMLElement;
    const spaceItem = spaceMenu.querySelector('[value="bulk-cleanup"]') as HTMLElement;
    expect(spaceItem?.textContent).toContain('Clean up inactive conversations');
    spaceMenu.dispatchEvent(new CustomEvent('sl-select', { detail: { item: spaceItem } }));
    await el.updateComplete;

    expect(dialog.open).toBe(true);
    expect(dialog.mode).toBe('group');
    expect(dialog.projectId).toBe(SPACE.projectId);
    expect(dialog.projectName).toBe(SPACE.projectName);
  });

  it('settles in-flight bulk delete keys from the rail when the experiment flag flips off mid-run (O1)', async () => {
    setFeatureFlag(CONVERSATION_LIFECYCLE_FLAG, true);
    const el = await mountRail({ filter: 'all' });

    const events: Array<{ type: string; keys: string[] }> = [];
    el.addEventListener('bulk-cleanup-deleting', (e: Event) => {
      events.push({ type: 'deleting', keys: (e as CustomEvent<{ keys: string[] }>).detail.keys });
    });
    el.addEventListener('bulk-cleanup-delete-settled', (e: Event) => {
      events.push({ type: 'settled', keys: (e as CustomEvent<{ keys: string[] }>).detail.keys });
    });

    const dialog = el.shadowRoot.querySelector('scion-chat-bulk-cleanup-dialog') as any;
    expect(dialog).not.toBeNull();
    // Simulate active delete key tracked inside the dialog
    dialog.addActiveDeleteKeys(['dm:user:u1:agent:a1']);
    expect(events).toEqual([{ type: 'deleting', keys: ['dm:user:u1:agent:a1'] }]);

    // Flipping the flag off unmounts the dialog; rail stays mounted and must emit settled
    setFeatureFlag(CONVERSATION_LIFECYCLE_FLAG, false);
    await el.updateComplete;
    expect(el.shadowRoot.querySelector('scion-chat-bulk-cleanup-dialog')).toBeNull();
    expect(events).toEqual([
      { type: 'deleting', keys: ['dm:user:u1:agent:a1'] },
      { type: 'settled', keys: ['dm:user:u1:agent:a1'] },
    ]);
  });
});
