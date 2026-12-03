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
 * The rail's space badge as a whole (ptone/scion#1105).
 *
 * The badge is the server's rollup of a space's unread, unmuted threads
 * (chatSpaceRollupsMode in pkg/hub/handlers_chat_v2.go). The rail adjusts
 * its copy locally after each action rather than reloading it, and every
 * defect in that arithmetic showed up the same way: after some action the
 * rail's number no longer matched what a reload would show.
 *
 * So these tests do not assert hard-coded numbers. A fake server keeps the
 * read and mute state of every thread and answers the rail's requests, and
 * after every action the rail's badge must equal the rollup recomputed from
 * that state.
 */

import { describe, it, expect, vi, beforeAll, beforeEach, afterEach } from 'vitest';
import { apiFetch } from '../../../client/api.js';
import { chatUnread } from '../../../client/chat-unread.js';
import { requestBodyText } from '../../../client/__fixtures__/request-url.js';
import type { BulkCleanupCompletedDetail } from './chat-bulk-cleanup-dialog.js';
import type { ChatSpace, ChatSpaceThread } from './chat-space-rail.js';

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

const PROJECT = 'proj-1';

/** The server's state for one thread. */
interface ServerThread {
  id: string;
  conversationId: string;
  lastMessageId: string;
  lastReadMessageId: string;
  muted: boolean;
  mentioned: boolean;
  archived: boolean;
  deleted: boolean;
}

/**
 * A fake hub: thread state, the rollup computed from it, and handlers for the
 * requests the rail's actions make. While `refusing`, every request is
 * answered 403 and changes nothing.
 */
class FakeHub {
  threads = new Map<string, ServerThread>();
  refusing = false;

  constructor(seed: Array<Partial<ServerThread> & { id: string; unread: boolean }>) {
    for (const t of seed) {
      const lastMessageId = `${t.id}-m2`;
      this.threads.set(t.id, {
        id: t.id,
        conversationId: `conv-${t.id}`,
        lastMessageId,
        lastReadMessageId: t.unread ? `${t.id}-m1` : lastMessageId,
        muted: t.muted ?? false,
        mentioned: t.mentioned ?? false,
        archived: t.archived ?? false,
        deleted: t.deleted ?? false,
      });
    }
  }

  private active(t: ServerThread): boolean {
    return !t.archived && !t.deleted;
  }

  private unread(t: ServerThread): boolean {
    return t.lastMessageId !== '' && t.lastMessageId !== t.lastReadMessageId;
  }

  /** The space's unreadCount, as GET /api/v1/chat/spaces computes it. */
  rollup(): number {
    let n = 0;
    for (const t of this.threads.values()) {
      if (this.active(t) && !t.muted && this.unread(t)) n++;
    }
    return n;
  }

  /** The space as GET /api/v1/chat/spaces reports it. */
  space(): ChatSpace {
    return {
      projectId: PROJECT,
      projectName: 'Chat Test',
      projectSlug: 'chat-test',
      unreadCount: this.rollup(),
      hasUnreadMention: [...this.threads.values()].some(
        (t) => this.active(t) && !t.muted && t.mentioned && this.unread(t)
      ),
    };
  }

  /** The space's threads as GET /api/v1/chat/spaces/{id}/threads reports them. */
  threadList(): ChatSpaceThread[] {
    return [...this.threads.values()]
      .filter((t) => this.active(t))
      .map((t) => ({
        id: t.id,
        conversationId: t.conversationId,
        name: t.id,
        isGeneral: false,
        pinned: false,
        muted: t.muted,
        lastMessageId: t.lastMessageId,
        hasUnread: this.unread(t),
        hasUnreadMention: this.unread(t) && t.mentioned,
      }));
  }

  /** Mark read from another view (the open thread advancing the watermark). */
  read(id: string): void {
    const t = this.threads.get(id)!;
    t.lastReadMessageId = t.lastMessageId;
  }

  /** Mark unread (the endpoint moves the watermark back one message). */
  unreadAgain(id: string): void {
    const t = this.threads.get(id)!;
    t.lastReadMessageId = `${id}-m1`;
  }

  /** Archive from another tab/agent. */
  archive(id: string): void {
    const t = this.threads.get(id)!;
    t.archived = true;
  }

  /** Delete from another tab/agent. */
  deleteThread(id: string): void {
    const t = this.threads.get(id)!;
    t.deleted = true;
  }

  handle(path: string, init?: RequestInit): Response {
    if (path === '/api/v1/chat/spaces') {
      return new Response(JSON.stringify({ spaces: [this.space()] }), { status: 200 });
    }
    const conv = /^\/api\/v1\/chat\/conversations\/([^/]+)\/(read|unread|mute)$/.exec(path);
    const space = /^\/api\/v1\/chat\/spaces\/([^/]+)\/read$/.exec(path);
    const archive = /^\/api\/v1\/conversations\/([^/]+)\/archive$/.exec(path);
    const topicDelete = /^\/api\/v1\/chat\/topics\/([^/]+)$/.exec(path);
    if (!conv && !space && !archive && !topicDelete) return new Response('{}', { status: 200 });
    if (this.refusing) return new Response('{}', { status: 403 });
    if (space) {
      for (const t of this.threads.values()) t.lastReadMessageId = t.lastMessageId;
      return new Response('{}', { status: 200 });
    }
    if (archive) {
      const convId = decodeURIComponent(archive[1]);
      const t = [...this.threads.values()].find((x) => x.conversationId === convId);
      if (!t) return new Response('{}', { status: 404 });
      t.archived = true;
      return new Response(
        JSON.stringify({ conversation: { archivedAt: '2026-12-03T12:00:00Z' } }),
        { status: 200 }
      );
    }
    if (topicDelete && init?.method === 'DELETE') {
      const id = decodeURIComponent(topicDelete[1]);
      const t = this.threads.get(id);
      if (!t || t.deleted) return new Response('{}', { status: 404 });
      t.deleted = true;
      return new Response('{}', { status: 200 });
    }
    if (!conv) return new Response('{}', { status: 200 });
    const id = decodeURIComponent(conv[1]);
    const t = this.threads.get(id);
    if (!t) return new Response('{}', { status: 404 });
    switch (conv[2]) {
      case 'read': {
        const body = JSON.parse(requestBodyText(init?.body)) as { messageId?: string };
        if (!body.messageId) return new Response('{}', { status: 400 });
        t.lastReadMessageId = body.messageId;
        return new Response('{}', { status: 200 });
      }
      case 'unread':
        this.unreadAgain(id);
        return new Response('{}', { status: 200 });
      default: {
        const body = JSON.parse(requestBodyText(init?.body)) as { muted?: boolean };
        t.muted = body.muted === true;
        return new Response(JSON.stringify({ muted: t.muted }), { status: 200 });
      }
    }
  }
}

/** The rail's private surface these tests drive, as the context menu does. */
interface RailInternals {
  spaces: ChatSpace[];
  threadsBySpace: Map<string, ChatSpaceThread[]>;
  archivedThreadsBySpace: Map<string, ChatSpaceThread[]>;
  collapsedSpaces: Set<string>;
  loading: boolean;
  spaceFilter: 'all' | 'unread' | 'mentions' | 'starred';
  selectedKey: string;
  handleMarkRead(thread: ChatSpaceThread, projectId: string): Promise<void>;
  handleMarkUnread(thread: ChatSpaceThread, projectId: string): Promise<void>;
  handleToggleMute(thread: ChatSpaceThread, projectId: string): Promise<void>;
  handleMarkSpaceRead(projectId: string): Promise<void>;
  handleArchiveThread(thread: ChatSpaceThread, projectId: string): Promise<void>;
  handleDeleteThread(thread: ChatSpaceThread, projectId: string): Promise<void>;
  handleTopicLifecycleEvent(
    projectId: string,
    action: string,
    topic?: Record<string, unknown>
  ): void;
  handleBulkCleanupCompleted(e: CustomEvent<BulkCleanupCompletedDetail>): void;
  markThreadRead(threadId: string, projectId?: string): void;
  markThreadUnread(threadId: string, projectId?: string): void;
  getFilteredSpaces(): ChatSpace[];
  reload(): Promise<void>;
}

/** A rail showing the hub's space with its thread list loaded. */
function createRail(hub: FakeHub): RailInternals {
  const el = document.createElement('scion-chat-space-rail') as unknown as RailInternals;
  el.spaces = [hub.space()];
  el.threadsBySpace = new Map([[PROJECT, hub.threadList()]]);
  el.collapsedSpaces = new Set<string>();
  el.loading = false;
  return el;
}

function badge(rail: RailInternals): number {
  return rail.spaces.find((s) => s.projectId === PROJECT)!.unreadCount;
}

/** The thread as the rail holds it now: what a context menu opened on it gets. */
function shown(rail: RailInternals, id: string): ChatSpaceThread {
  return rail.threadsBySpace.get(PROJECT)!.find((t) => t.id === id)!;
}

type Action =
  | 'mark read'
  | 'mark unread'
  | 'toggle mute'
  | 'mark space read'
  | 'read in the thread view'
  | 'unread in another tab';

const ACTIONS: Action[] = [
  'mark read',
  'mark unread',
  'toggle mute',
  'mark space read',
  'read in the thread view',
  'unread in another tab',
];

/** Run one action the way the UI does: the request, then the rail's update. */
async function act(rail: RailInternals, hub: FakeHub, action: Action, id: string): Promise<void> {
  switch (action) {
    case 'mark read':
      return rail.handleMarkRead(shown(rail, id), PROJECT);
    case 'mark unread':
      return rail.handleMarkUnread(shown(rail, id), PROJECT);
    case 'toggle mute':
      return rail.handleToggleMute(shown(rail, id), PROJECT);
    case 'mark space read':
      return rail.handleMarkSpaceRead(PROJECT);
    case 'read in the thread view':
      // The thread view's own POST is not refused here: it reports to the
      // rail only once it has succeeded.
      hub.read(id);
      rail.markThreadRead(id);
      return;
    case 'unread in another tab':
      hub.unreadAgain(id);
      rail.markThreadUnread(id);
      return;
  }
}

/** Every combination of read state, mute and mention a thread can start in. */
const SEED = [
  { id: 'unread', unread: true },
  { id: 'read', unread: false },
  { id: 'muted-unread', unread: true, muted: true },
  { id: 'muted-read', unread: false, muted: true },
  { id: 'mentioned', unread: true, mentioned: true },
  { id: 'muted-mentioned', unread: true, muted: true, mentioned: true },
];

/** Deterministic pseudo-random numbers (mulberry32), so a failure replays. */
function prng(seed: number): () => number {
  let a = seed >>> 0;
  return () => {
    a = (a + 0x6d2b79f5) >>> 0;
    let t = a;
    t = Math.imul(t ^ (t >>> 15), t | 1);
    t ^= t + Math.imul(t ^ (t >>> 7), t | 61);
    return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
  };
}

let hub: FakeHub;

beforeAll(async () => {
  await import('./chat-space-rail.js');
});

beforeEach(() => {
  hub = new FakeHub(SEED);
  apiFetchMock.mockImplementation((path: string, init?: RequestInit) =>
    Promise.resolve(hub.handle(path, init))
  );
  // A saved mute schedules a refresh of the global unread count; it is not
  // what these tests are about.
  vi.spyOn(chatUnread, 'scheduleRefresh').mockImplementation(() => {});
});

afterEach(() => {
  vi.restoreAllMocks();
  document.body.innerHTML = '';
});

describe('space rail — the badge equals the server rollup', () => {
  it('starts equal to the rollup', () => {
    const rail = createRail(hub);
    expect(badge(rail)).toBe(hub.rollup());
    expect(hub.rollup()).toBe(2);
  });

  describe.each(ACTIONS)('after %s', (action) => {
    it.each(SEED.map((t) => t.id))('on a thread that starts %s', async (id) => {
      const rail = createRail(hub);
      await act(rail, hub, action, id);
      expect(badge(rail)).toBe(hub.rollup());
      // The same action again (a second click, a repeated event).
      await act(rail, hub, action, id);
      expect(badge(rail)).toBe(hub.rollup());
    });

    it.each(SEED.map((t) => t.id))('refused, on a thread that starts %s', async (id) => {
      const rail = createRail(hub);
      hub.refusing = true;
      await act(rail, hub, action, id);
      hub.refusing = false;
      expect(badge(rail)).toBe(hub.rollup());
    });
  });

  it.each([1, 2, 3, 4, 5, 6, 7, 8])('through a random run of actions (seed %i)', async (seed) => {
    const next = prng(seed);
    const pick = <T>(xs: readonly T[]): T => xs[Math.floor(next() * xs.length)];
    const rail = createRail(hub);
    const log: string[] = [];
    for (let step = 0; step < 60; step++) {
      const action = pick(ACTIONS);
      const id = pick(SEED).id;
      hub.refusing = next() < 0.15 && action !== 'read in the thread view';
      log.push(`${action} ${id}${hub.refusing ? ' (refused)' : ''}`);
      await act(rail, hub, action, id);
      hub.refusing = false;
      expect(badge(rail), log.join(' → ')).toBe(hub.rollup());
    }
  });

  describe('archive and delete lifecycle transitions', () => {
    it.each(SEED.map((t) => t.id))(
      'handleArchiveThread on %s matches server rollup (and SSE echo is idempotent)',
      async (id) => {
        const rail = createRail(hub);
        await rail.handleArchiveThread(shown(rail, id), PROJECT);
        expect(badge(rail)).toBe(hub.rollup());
        // SSE echo arriving after the local archive must not double-decrement.
        rail.handleTopicLifecycleEvent(PROJECT, 'archived', { id });
        expect(badge(rail)).toBe(hub.rollup());
      }
    );

    it.each(SEED.map((t) => t.id))(
      'handleArchiveThread refused on %s leaves badge unchanged',
      async (id) => {
        const rail = createRail(hub);
        hub.refusing = true;
        await rail.handleArchiveThread(shown(rail, id), PROJECT);
        hub.refusing = false;
        expect(badge(rail)).toBe(hub.rollup());
      }
    );

    it.each(SEED.map((t) => t.id))(
      'handleDeleteThread on %s matches server rollup (and SSE echo is idempotent)',
      async (id) => {
        const rail = createRail(hub);
        await rail.handleDeleteThread(shown(rail, id), PROJECT);
        expect(badge(rail)).toBe(hub.rollup());
        // SSE echo arriving after the local delete must not double-decrement.
        rail.handleTopicLifecycleEvent(PROJECT, 'deleted', { id });
        expect(badge(rail)).toBe(hub.rollup());
      }
    );

    it.each(SEED.map((t) => t.id))(
      'handleDeleteThread refused on %s leaves badge unchanged',
      async (id) => {
        const rail = createRail(hub);
        hub.refusing = true;
        await rail.handleDeleteThread(shown(rail, id), PROJECT);
        hub.refusing = false;
        expect(badge(rail)).toBe(hub.rollup());
      }
    );

    it.each(SEED.map((t) => t.id))('SSE archived event on %s matches server rollup', (id) => {
      const rail = createRail(hub);
      hub.archive(id);
      rail.handleTopicLifecycleEvent(PROJECT, 'archived', { id });
      expect(badge(rail)).toBe(hub.rollup());
    });

    it.each(SEED.map((t) => t.id))('SSE deleted event on %s matches server rollup', (id) => {
      const rail = createRail(hub);
      hub.deleteThread(id);
      rail.handleTopicLifecycleEvent(PROJECT, 'deleted', { id });
      expect(badge(rail)).toBe(hub.rollup());
    });

    it('deleting an already-archived unread thread does not decrement active badge', async () => {
      const rail = createRail(hub);
      const target = shown(rail, 'unread');
      await rail.handleArchiveThread(target, PROJECT);
      expect(badge(rail)).toBe(hub.rollup());
      // Place in archivedThreadsBySpace as if the archived section were loaded, then delete it.
      rail.archivedThreadsBySpace = new Map([
        [PROJECT, [{ ...target, archivedAt: '2026-12-03T12:00:00Z' }]],
      ]);
      await rail.handleDeleteThread(target, PROJECT);
      expect(badge(rail)).toBe(hub.rollup());
    });

    it('bulk cleanup of mixed active threads matches server rollup', () => {
      const rail = createRail(hub);
      hub.archive('unread');
      hub.deleteThread('mentioned');
      hub.archive('muted-unread');
      hub.deleteThread('read');
      const detail: BulkCleanupCompletedDetail = {
        action: 'archive',
        mode: 'group',
        projectId: PROJECT,
        items: [
          {
            conversationId: 'conv-unread',
            kind: 'group',
            key: 'unread',
            displayName: 'unread',
            lastActivityAt: '2026-12-01T00:00:00Z',
            status: 'archived',
          },
          {
            conversationId: 'conv-mentioned',
            kind: 'group',
            key: 'mentioned',
            displayName: 'mentioned',
            lastActivityAt: '2026-12-01T00:00:00Z',
            status: 'deleted',
          },
          {
            conversationId: 'conv-muted-unread',
            kind: 'group',
            key: 'muted-unread',
            displayName: 'muted-unread',
            lastActivityAt: '2026-12-01T00:00:00Z',
            status: 'archived',
          },
          {
            conversationId: 'conv-read',
            kind: 'group',
            key: 'read',
            displayName: 'read',
            lastActivityAt: '2026-12-01T00:00:00Z',
            status: 'deleted',
          },
          {
            conversationId: 'conv-muted-mentioned',
            kind: 'group',
            key: 'muted-mentioned',
            displayName: 'muted-mentioned',
            lastActivityAt: '2026-12-01T00:00:00Z',
            status: 'skipped',
          },
        ],
      };
      rail.handleBulkCleanupCompleted(new CustomEvent('bulk-cleanup-completed', { detail }));
      expect(badge(rail)).toBe(hub.rollup());
      expect(badge(rail)).toBe(0);
    });

    it.each(['archived', 'deleted'] as const)(
      'SSE %s event for an unloaded space with unread triggers reload',
      (action) => {
        const rail = createRail(hub);
        rail.threadsBySpace = new Map();
        const reloadSpy = vi.spyOn(rail, 'reload').mockResolvedValue(undefined);
        rail.handleTopicLifecycleEvent(PROJECT, action, { id: 'unread' });
        expect(reloadSpy).toHaveBeenCalledTimes(1);
      }
    );

    it('bulk cleanup for an unloaded space with unread triggers reload', () => {
      const rail = createRail(hub);
      rail.threadsBySpace = new Map();
      const reloadSpy = vi.spyOn(rail, 'reload').mockResolvedValue(undefined);
      const detail: BulkCleanupCompletedDetail = {
        action: 'archive',
        mode: 'group',
        projectId: PROJECT,
        items: [
          {
            conversationId: 'conv-unread',
            kind: 'group',
            key: 'unread',
            displayName: 'unread',
            lastActivityAt: '2026-12-01T00:00:00Z',
            status: 'archived',
          },
        ],
      };
      rail.handleBulkCleanupCompleted(new CustomEvent('bulk-cleanup-completed', { detail }));
      expect(reloadSpy).toHaveBeenCalledTimes(1);
    });
  });

  describe('defensive guards and clamping', () => {
    it('markThreadRead with hasUnread=false and hasUnreadMention=true clears mention without decrementing badge', () => {
      const rail = createRail(hub);
      const list = rail.threadsBySpace.get(PROJECT)!;
      list.push({
        id: 'mention-only',
        conversationId: 'conv-mention-only',
        name: 'mention-only',
        isGeneral: false,
        pinned: false,
        muted: false,
        lastMessageId: 'mention-only-m2',
        hasUnread: false,
        hasUnreadMention: true,
      });
      rail.threadsBySpace = new Map([[PROJECT, list]]);
      const before = badge(rail);
      rail.markThreadRead('mention-only', PROJECT);
      expect(shown(rail, 'mention-only').hasUnreadMention).toBe(false);
      expect(badge(rail)).toBe(before);
    });

    it('unmuting a thread in an untracked space (unreadTracked=false) keeps badge at 0', async () => {
      const rail = createRail(hub);
      rail.spaces = [{ ...hub.space(), unreadCount: 0, unreadTracked: false }];
      await rail.handleToggleMute(shown(rail, 'muted-unread'), PROJECT);
      expect(badge(rail)).toBe(0);
    });

    it('never drives badge below 0 even if local count starts at 0', async () => {
      const rail = createRail(hub);
      rail.spaces = [{ ...hub.space(), unreadCount: 0 }];
      rail.markThreadRead('unread', PROJECT);
      expect(badge(rail)).toBe(0);
      await rail.handleArchiveThread(shown(rail, 'mentioned'), PROJECT);
      expect(badge(rail)).toBe(0);
    });

    it('unread filter drops a space once its last unread+mentioned thread is read, muted, archived, or deleted', async () => {
      for (const transition of ['read', 'mute', 'archive', 'delete'] as const) {
        const singleHub = new FakeHub([{ id: 'only-mention', unread: true, mentioned: true }]);
        apiFetchMock.mockImplementation((path: string, init?: RequestInit) =>
          Promise.resolve(singleHub.handle(path, init))
        );
        const rail = createRail(singleHub);
        rail.spaceFilter = 'unread';
        rail.selectedKey = '';
        expect(rail.getFilteredSpaces().map((s) => s.projectId)).toEqual([PROJECT]);

        const thread = shown(rail, 'only-mention');
        if (transition === 'read') await rail.handleMarkRead(thread, PROJECT);
        else if (transition === 'mute') await rail.handleToggleMute(thread, PROJECT);
        else if (transition === 'archive') await rail.handleArchiveThread(thread, PROJECT);
        else await rail.handleDeleteThread(thread, PROJECT);

        expect(badge(rail), transition).toBe(0);
        expect(
          rail.getFilteredSpaces().map((s) => s.projectId),
          transition
        ).toEqual([]);
      }
    });
  });
});
