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

import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest';
import {
  CHAT_REACTIONS_FLAG,
  resetServerFlagStateForTests,
  setFeatureFlag,
} from '../../../utils/feature-flags.js';

const stateManager = vi.hoisted(() =>
  Object.assign(new EventTarget(), {
    currentScope: { userId: 'u1' },
    isConnected: false,
    getAgent: (): undefined => undefined,
    seedAgents: (): void => {},
  })
);

const apiFetch = vi.hoisted(() => vi.fn<(path: string, init?: RequestInit) => Promise<Response>>());
const showToast = vi.hoisted(() => vi.fn());

vi.mock('../../../client/main.js', async () => ({
  ...(await import('../../../client/__fixtures__/main-stub.js')),
  stateManager,
}));

vi.mock('../../../client/api.js', () => ({
  apiFetch,
  extractApiError: async (res: Response, fallback: string): Promise<string> => {
    try {
      const body = (await res.json()) as { error?: { message?: string } };
      return body?.error?.message || fallback;
    } catch {
      return fallback;
    }
  },
}));

vi.mock('../../../utils/toast.js', () => ({ showToast }));

await import('./chat-thread.js');
type ScionChatThread = import('./chat-thread.js').ScionChatThread;
type ScionChatMessage = import('./chat-message.js').ScionChatMessage;

function json(body: unknown, status = 200): Response {
  return {
    ok: status >= 200 && status < 300,
    status,
    json: () => Promise.resolve(body),
  } as unknown as Response;
}

let history: Record<string, unknown>;
let reactionResponder: (path: string, method: string) => Promise<Response>;

async function settle(): Promise<void> {
  for (let i = 0; i < 10; i++) await new Promise((resolve) => setTimeout(resolve, 0));
}

async function open(key: string, isDM = false): Promise<ScionChatThread> {
  const thread = document.createElement('scion-chat-thread') as ScionChatThread;
  thread.conversationKey = key;
  thread.isDM = isDM;
  thread.projectId = 'proj-1';
  thread.currentUserId = 'u1';
  document.body.appendChild(thread);
  await thread.updateComplete;
  await vi.waitFor(() =>
    expect(apiFetch.mock.calls.some(([path]) => path.includes('/messages?'))).toBe(true)
  );
  await settle();
  await thread.updateComplete;
  return thread;
}

function messageEls(thread: ScionChatThread): ScionChatMessage[] {
  return Array.from(
    thread.shadowRoot?.querySelectorAll<ScionChatMessage>('scion-chat-message') ?? []
  );
}

beforeEach(() => {
  delete window.__SCION_FEATURES__;
  resetServerFlagStateForTests();
  setFeatureFlag(CHAT_REACTIONS_FLAG, true);
  history = { messages: [] };
  reactionResponder = () =>
    Promise.resolve(json({ changed: true, reactions: { rev: 1, items: [] } }));
  apiFetch.mockReset();
  showToast.mockReset();
  apiFetch.mockImplementation((path, init) => {
    const method = init?.method ?? 'GET';
    if (path.includes('/reactions/')) return reactionResponder(path, method);
    if (path.includes('/messages?')) return Promise.resolve(json(history));
    return Promise.resolve(json({ items: [] }));
  });
});

afterEach(() => {
  document.body.innerHTML = '';
  delete window.__SCION_FEATURES__;
  resetServerFlagStateForTests();
});

describe('scion-chat-thread reactions (ptone/scion#10495)', () => {
  it('renders reaction chips, toggles optimistically via PUT, and reconciles server rev', async () => {
    history = {
      _capabilities: { actions: ['read', 'post', 'react'] },
      messages: [
        {
          id: 'm1',
          conversationId: 'conv-uuid-1',
          projectId: 'proj-1',
          sender: 'user:bob@test.com',
          senderId: 'u2',
          recipient: '',
          recipientId: '',
          msg: 'Hello world',
          type: 'chat',
          agentId: '',
          createdAt: '2026-12-01T18:00:00Z',
          reactions: {
            rev: 1,
            items: [
              {
                emoji: '👍',
                name: '+1',
                count: 1,
                mine: false,
                actors: [
                  { kind: 'user', id: 'u2', name: 'Bob', reactedAt: '2026-12-01T18:01:00Z' },
                ],
              },
            ],
          },
        },
      ],
    };

    const serverReconciled = {
      rev: 2,
      items: [
        {
          emoji: '👍',
          name: '+1',
          count: 2,
          mine: true,
          actors: [
            { kind: 'user', id: 'u2', name: 'Bob', reactedAt: '2026-12-01T18:01:00Z' },
            { kind: 'user', id: 'u1', name: 'Alice', reactedAt: '2026-12-01T18:02:00Z' },
          ],
        },
      ],
    };
    reactionResponder = () => Promise.resolve(json({ changed: true, reactions: serverReconciled }));

    const thread = await open('topic-reactions-1');
    const msgs = messageEls(thread);
    expect(msgs).toHaveLength(1);
    await msgs[0].updateComplete;

    const chip = msgs[0].shadowRoot?.querySelector<HTMLButtonElement>(
      '.reaction-chip[data-emoji="👍"]'
    );
    expect(chip).not.toBeNull();
    expect(chip?.disabled).toBe(false);
    expect(chip?.getAttribute('aria-pressed')).toBe('false');
    expect(chip?.getAttribute('aria-label')).toBe('👍 1 reaction');

    chip!.click();
    await settle();
    await thread.updateComplete;
    await msgs[0].updateComplete;

    expect(apiFetch).toHaveBeenCalledWith(
      `/api/v1/conversations/conv-uuid-1/messages/m1/reactions/${encodeURIComponent('👍')}`,
      { method: 'PUT' }
    );
    const updatedChip = msgs[0].shadowRoot?.querySelector<HTMLButtonElement>(
      '.reaction-chip[data-emoji="👍"]'
    );
    expect(updatedChip?.getAttribute('aria-pressed')).toBe('true');
    expect(updatedChip?.getAttribute('aria-label')).toBe('👍 2 reactions, including you');
    expect(msgs[0].reactions).toBe(serverReconciled);
  });

  it('disables chips and hides add-reaction buttons for read-only members', async () => {
    history = {
      _capabilities: { actions: ['read'], reason: 'read_only' },
      messages: [
        {
          id: 'm1',
          conversationId: 'conv-uuid-1',
          projectId: 'proj-1',
          sender: 'user:bob@test.com',
          senderId: 'u2',
          recipient: '',
          recipientId: '',
          msg: 'Read-only thread message',
          type: 'chat',
          agentId: '',
          createdAt: '2026-12-01T18:00:00Z',
          reactions: {
            rev: 1,
            items: [
              {
                emoji: '👍',
                name: '+1',
                count: 1,
                mine: false,
                actors: [
                  { kind: 'user', id: 'u2', name: 'Bob', reactedAt: '2026-12-01T18:01:00Z' },
                ],
              },
            ],
          },
        },
      ],
    };

    const thread = await open('topic-reactions-ro');
    const [msg] = messageEls(thread);
    await msg.updateComplete;

    const chip = msg.shadowRoot?.querySelector<HTMLButtonElement>(
      '.reaction-chip[data-emoji="👍"]'
    );
    expect(chip).not.toBeNull();
    expect(chip?.disabled).toBe(true);
    expect(msg.shadowRoot?.querySelector('.msg-react-btn')).toBeNull();
    expect(msg.shadowRoot?.querySelector('.reaction-add-chip')).toBeNull();

    chip!.click();
    await settle();
    expect(apiFetch.mock.calls.some(([path]) => path.includes('/reactions/'))).toBe(false);
  });

  it('defensively drops type=reaction and type=reaction-notice rows from history and SSE', async () => {
    history = {
      _capabilities: { actions: ['read', 'post', 'react'] },
      messages: [
        {
          id: 'm1',
          conversationId: 'conv-uuid-1',
          projectId: 'proj-1',
          sender: 'user:bob@test.com',
          senderId: 'u2',
          recipient: '',
          recipientId: '',
          msg: 'Visible message',
          type: 'chat',
          agentId: '',
          createdAt: '2026-12-01T18:00:00Z',
        },
        {
          id: 'm-reaction-history',
          conversationId: 'conv-uuid-1',
          projectId: 'proj-1',
          sender: 'user:bob@test.com',
          senderId: 'u2',
          recipient: '',
          recipientId: '',
          msg: 'Bob reacted 👍',
          type: 'reaction',
          agentId: '',
          createdAt: '2026-12-01T18:01:00Z',
        },
        {
          id: 'm-reaction-notice',
          conversationId: 'conv-uuid-1',
          projectId: 'proj-1',
          sender: 'user:bob@test.com',
          senderId: 'u2',
          recipient: 'agent:dev',
          recipientId: 'a1',
          msg: 'Bob reacted 👍 to your message',
          type: 'reaction-notice',
          agentId: 'a1',
          createdAt: '2026-12-01T18:02:00Z',
        },
      ],
    };

    const thread = await open('topic-reactions-filter');
    expect(messageEls(thread).map((m) => m.messageId)).toEqual(['m1']);

    // Also drop a live SSE chat-message-received event with type=reaction.
    stateManager.dispatchEvent(
      new CustomEvent('chat-message-received', {
        detail: {
          data: {
            id: 'm-sse-reaction',
            conversationKey: 'topic-reactions-filter',
            projectId: 'proj-1',
            sender: 'user:bob@test.com',
            senderId: 'u2',
            msg: 'Bob reacted 🚀',
            type: 'reaction',
            createdAt: '2026-12-01T18:03:00Z',
          },
        },
      })
    );
    await settle();
    await thread.updateComplete;
    expect(messageEls(thread).map((m) => m.messageId)).toEqual(['m1']);
  });

  it('disables react affordance and ignores toggles on pending optimistic messages', async () => {
    history = {
      _capabilities: { actions: ['read', 'post', 'react'] },
      messages: [
        {
          id: 'temp-idempotency-1',
          conversationId: 'conv-uuid-1',
          projectId: 'proj-1',
          sender: 'user:alice@test.com',
          senderId: 'u1',
          recipient: '',
          recipientId: '',
          msg: 'Optimistic message still in flight',
          type: 'chat',
          agentId: '',
          createdAt: '2026-12-01T18:00:00Z',
        },
      ],
    };

    const thread = await open('topic-reactions-pending');
    (thread as unknown as { _pendingIdempotencyKeys: Set<string> })._pendingIdempotencyKeys.add(
      'temp-idempotency-1'
    );
    thread.requestUpdate();
    await thread.updateComplete;

    const [msg] = messageEls(thread);
    await msg.updateComplete;
    expect(msg.canReact).toBe(false);
    expect(msg.shadowRoot?.querySelector('.msg-react-btn')).toBeNull();

    msg.dispatchEvent(
      new CustomEvent('reaction-toggle', {
        detail: { messageId: 'temp-idempotency-1', emoji: '👍' },
        bubbles: true,
        composed: true,
      })
    );
    await settle();
    expect(apiFetch.mock.calls.some(([path]) => path.includes('/reactions/'))).toBe(false);
  });

  it('shows 12-emoji quick-react row in mobile action sheet and toggles via PUT on tap', async () => {
    history = {
      _capabilities: { actions: ['read', 'post', 'react'] },
      messages: [
        {
          id: 'm1',
          conversationId: 'conv-uuid-1',
          projectId: 'proj-1',
          sender: 'user:bob@test.com',
          senderId: 'u2',
          recipient: '',
          recipientId: '',
          msg: 'Mobile sheet target',
          type: 'chat',
          agentId: '',
          createdAt: '2026-12-01T18:00:00Z',
          reactions: {
            rev: 1,
            items: [
              {
                emoji: '👍',
                name: '+1',
                count: 1,
                mine: true,
                actors: [
                  { kind: 'user', id: 'u1', name: 'Alice', reactedAt: '2026-12-01T18:01:00Z' },
                ],
              },
            ],
          },
        },
      ],
    };

    const thread = await open('topic-reactions-mobile');
    const internals = thread as unknown as {
      contextMenuAsSheet: boolean;
      contextMenuMessage: unknown;
      messages: unknown[];
    };
    internals.contextMenuAsSheet = true;
    internals.contextMenuMessage = internals.messages[0];
    thread.requestUpdate();
    await thread.updateComplete;

    const sheet = thread.shadowRoot!.querySelector('scion-action-sheet') as HTMLElement & {
      quickReactions: Array<{ emoji: string; name: string; mine?: boolean }>;
      updateComplete: Promise<boolean>;
    };
    await sheet.updateComplete;
    expect(sheet.quickReactions).toHaveLength(12);
    expect(sheet.quickReactions[0]).toMatchObject({ emoji: '👍', name: '+1', mine: true });
    expect(sheet.quickReactions[9]).toMatchObject({ emoji: '🚀', name: 'rocket', mine: false });

    const rocketBtn = sheet.shadowRoot!.querySelector<HTMLButtonElement>(
      '.quick-react-btn[data-emoji="🚀"]'
    );
    expect(rocketBtn).not.toBeNull();
    rocketBtn!.click();
    await settle();

    expect(apiFetch).toHaveBeenCalledWith(
      `/api/v1/conversations/conv-uuid-1/messages/m1/reactions/${encodeURIComponent('🚀')}`,
      { method: 'PUT' }
    );
  });

  it('hides mobile quick-react row for read-only, deleted, pending messages, and when experiment is off', async () => {
    const baseMsg = {
      id: 'm1',
      conversationId: 'conv-uuid-1',
      projectId: 'proj-1',
      sender: 'user:bob@test.com',
      senderId: 'u2',
      recipient: '',
      recipientId: '',
      msg: 'Guarded message',
      type: 'chat',
      agentId: '',
      createdAt: '2026-12-01T18:00:00Z',
    };

    const inspectSheet = async (): Promise<number> => {
      const thread = await open('topic-reactions-sheet-guards');
      const internals = thread as unknown as {
        contextMenuAsSheet: boolean;
        contextMenuMessage: unknown;
        messages: unknown[];
        _pendingIdempotencyKeys: Set<string>;
      };
      internals.contextMenuAsSheet = true;
      internals.contextMenuMessage = internals.messages[0];
      thread.requestUpdate();
      await thread.updateComplete;
      const sheet = thread.shadowRoot!.querySelector('scion-action-sheet') as HTMLElement & {
        quickReactions: unknown[];
      };
      const len = sheet.quickReactions.length;
      thread.remove();
      return len;
    };

    // 1. Read-only member
    history = {
      _capabilities: { actions: ['read'], reason: 'read_only' },
      messages: [baseMsg],
    };
    expect(await inspectSheet()).toBe(0);

    // 2. Deleted message (via messageExtensions)
    history = {
      _capabilities: { actions: ['read', 'post', 'react'] },
      messages: [baseMsg],
      messageExtensions: { m1: { messageId: 'm1', deletedAt: '2026-12-01T18:05:00Z' } },
    };
    expect(await inspectSheet()).toBe(0);

    // 3. Pending optimistic message
    history = {
      _capabilities: { actions: ['read', 'post', 'react'] },
      messages: [baseMsg],
    };
    const pendingThread = await open('topic-reactions-sheet-pending');
    const pendingInternals = pendingThread as unknown as {
      contextMenuAsSheet: boolean;
      contextMenuMessage: unknown;
      messages: unknown[];
      _pendingIdempotencyKeys: Set<string>;
    };
    pendingInternals._pendingIdempotencyKeys.add('m1');
    pendingInternals.contextMenuAsSheet = true;
    pendingInternals.contextMenuMessage = pendingInternals.messages[0];
    pendingThread.requestUpdate();
    await pendingThread.updateComplete;
    const pendingSheet = pendingThread.shadowRoot!.querySelector(
      'scion-action-sheet'
    ) as HTMLElement & { quickReactions: unknown[] };
    expect(pendingSheet.quickReactions).toHaveLength(0);
    pendingThread.remove();

    // 4. Experiment off
    setFeatureFlag(CHAT_REACTIONS_FLAG, false);
    history = {
      _capabilities: { actions: ['read', 'post', 'react'] },
      messages: [baseMsg],
    };
    expect(await inspectSheet()).toBe(0);
  });

  it('filters messageMenuActions to only Copy link when a message is deleted (desktop and mobile, #6566)', async () => {
    history = {
      _capabilities: { actions: ['read', 'post', 'react'] },
      messages: [
        {
          id: 'm-deleted',
          conversationId: 'conv-uuid-1',
          projectId: 'proj-1',
          sender: 'user:alice@test.com',
          senderId: 'u1',
          recipient: '',
          recipientId: '',
          msg: 'Removed content',
          type: 'chat',
          agentId: '',
          createdAt: '2026-12-01T18:00:00Z',
        },
        {
          id: 'm-live',
          conversationId: 'conv-uuid-1',
          projectId: 'proj-1',
          sender: 'user:alice@test.com',
          senderId: 'u1',
          recipient: '',
          recipientId: '',
          msg: 'Live content',
          type: 'chat',
          agentId: '',
          createdAt: '2026-12-01T18:01:00Z',
        },
      ],
      messageExtensions: {
        'm-deleted': { messageId: 'm-deleted', deletedAt: '2026-12-01T18:02:00Z' },
      },
    };

    const thread = await open('topic-deleted-menu');
    const internals = thread as unknown as {
      messageMenuActions(msg: unknown): Array<{ id: string; label: string }>;
      contextMenuAsSheet: boolean;
      contextMenuMessage: unknown;
      messages: unknown[];
    };

    // Deleted message: only copy-link (desktop menu).
    const deletedActions = internals.messageMenuActions(internals.messages[0]);
    expect(deletedActions.map((a) => a.id)).toEqual(['copy-link']);

    // Live message: full action set (positive control).
    const liveActions = internals.messageMenuActions(internals.messages[1]);
    expect(liveActions.map((a) => a.id)).toContain('reply');
    expect(liveActions.map((a) => a.id)).toContain('copy-text');
    expect(liveActions.map((a) => a.id)).toContain('copy-link');

    // Mobile sheet for deleted message: only copy-link and no quickReactions.
    internals.contextMenuAsSheet = true;
    internals.contextMenuMessage = internals.messages[0];
    thread.requestUpdate();
    await thread.updateComplete;
    const sheet = thread.shadowRoot!.querySelector('scion-action-sheet') as HTMLElement & {
      items: Array<{ id: string }>;
      quickReactions: unknown[];
    };
    expect(sheet.items.map((i) => i.id)).toEqual(['copy-link']);
    expect(sheet.quickReactions).toHaveLength(0);
  });

  it('renders a 4x3 quick-reaction grid at the bottom of the desktop context menu and toggles via PUT (ptone/scion#10932)', async () => {
    history = {
      _capabilities: { actions: ['read', 'post', 'react'] },
      messages: [
        {
          id: 'm-desktop-ctx',
          conversationId: 'conv-uuid-1',
          projectId: 'proj-1',
          sender: 'agent:cl-dev',
          senderId: 'a1',
          recipient: '',
          recipientId: '',
          msg: 'Agent message ready for context menu reaction',
          type: 'chat',
          agentId: 'a1',
          createdAt: '2026-12-01T18:00:00Z',
          reactions: {
            rev: 1,
            items: [
              {
                emoji: '👍',
                name: '+1',
                count: 1,
                mine: true,
                actors: [
                  { kind: 'user', id: 'u1', name: 'Alice', reactedAt: '2026-12-01T18:00:05Z' },
                ],
              },
            ],
          },
        },
      ],
    };

    const thread = await open('topic-desktop-ctx-reactions');
    const internals = thread as unknown as {
      contextMenuAsSheet: boolean;
      contextMenuMessage: unknown;
      messages: unknown[];
    };

    // Open desktop popup context menu.
    internals.contextMenuAsSheet = false;
    internals.contextMenuMessage = internals.messages[0];
    thread.requestUpdate();
    await thread.updateComplete;

    const menu = thread.shadowRoot!.querySelector<HTMLElement>('.context-menu');
    expect(menu).not.toBeNull();
    // Quick-reaction grid sits at the bottom of the context menu (last child, after menu items).
    const grid = menu!.lastElementChild as HTMLElement | null;
    expect(grid?.classList.contains('context-menu-reactions')).toBe(true);

    const btns = Array.from(grid!.querySelectorAll<HTMLButtonElement>('.context-menu-react-btn'));
    expect(btns).toHaveLength(12);
    expect(btns[0].dataset.emoji).toBe('👍');
    expect(btns[0].classList.contains('mine')).toBe(true);
    expect(btns[0].getAttribute('aria-checked')).toBe('true');
    expect(btns[9].dataset.emoji).toBe('🚀');
    expect(btns[9].getAttribute('aria-checked')).toBe('false');

    // Clicking 🚀 closes the menu and dispatches PUT .../reactions/🚀.
    btns[9].click();
    await settle();
    await thread.updateComplete;
    expect(thread.shadowRoot!.querySelector('.context-menu')).toBeNull();
    expect(
      apiFetch.mock.calls.some(
        ([path, init]) =>
          path.includes('/messages/m-desktop-ctx/reactions/%F0%9F%9A%80') &&
          (init as { method?: string } | undefined)?.method === 'PUT'
      )
    ).toBe(true);
  });

  it('omits inline react button on human bubbles while keeping desktop context-menu grid and mobile sheet (ptone/scion#11363)', async () => {
    history = {
      _capabilities: { actions: ['read', 'post', 'react'] },
      messages: [
        {
          id: 'm-human-own',
          conversationId: 'conv-uuid-1',
          projectId: 'proj-1',
          sender: 'user:alice@test.com',
          senderId: 'u1',
          recipient: '',
          recipientId: '',
          msg: 'Own human message',
          type: 'chat',
          agentId: '',
          createdAt: '2026-12-01T18:00:00Z',
        },
      ],
    };

    const thread = await open('topic-human-ctx-reactions');
    const [msg] = messageEls(thread);
    await msg.updateComplete;
    expect(msg.fromAgent).toBe(false);
    expect(msg.shadowRoot!.querySelector('.msg-react-btn')).toBeNull();

    const internals = thread as unknown as {
      contextMenuAsSheet: boolean;
      contextMenuMessage: unknown;
      messages: unknown[];
    };

    // Desktop context menu shows the 4x3 reaction grid for the human bubble.
    internals.contextMenuAsSheet = false;
    internals.contextMenuMessage = internals.messages[0];
    thread.requestUpdate();
    await thread.updateComplete;

    const menu = thread.shadowRoot!.querySelector<HTMLElement>('.context-menu');
    expect(menu).not.toBeNull();
    const btns = Array.from(menu!.querySelectorAll<HTMLButtonElement>('.context-menu-react-btn'));
    expect(btns).toHaveLength(12);
    btns[0].click();
    await settle();
    await thread.updateComplete;
    expect(
      apiFetch.mock.calls.some(
        ([path, init]) =>
          path.includes('/messages/m-human-own/reactions/%F0%9F%91%8D') &&
          (init as { method?: string } | undefined)?.method === 'PUT'
      )
    ).toBe(true);

    // Mobile action sheet also exposes all 12 quick reactions for the human bubble.
    internals.contextMenuAsSheet = true;
    internals.contextMenuMessage = internals.messages[0];
    thread.requestUpdate();
    await thread.updateComplete;
    const sheet = thread.shadowRoot!.querySelector('scion-action-sheet') as HTMLElement & {
      quickReactions: unknown[];
    };
    expect(sheet.quickReactions).toHaveLength(12);
  });

  it('cancels pending live trigger-reaction timers when thread disconnects', async () => {
    history = {
      _capabilities: { actions: ['read', 'post', 'react'] },
      messages: [
        {
          id: 'm-trig-disconnect',
          conversationId: 'conv-uuid-1',
          projectId: 'proj-1',
          sender: 'user:alice@test.com',
          senderId: 'u1',
          recipient: '',
          recipientId: '',
          msg: 'hello',
          type: 'chat',
          agentId: '',
          createdAt: '2026-12-20T12:00:00Z',
        },
      ],
    };

    const thread = await open('topic-trig-disconnect');
    vi.useFakeTimers();
    try {
      const internals = thread as unknown as {
        handleV2MessageReactions(e: Event): void;
        reactionsStore: { get(id: string): { items: unknown[] } | undefined };
      };
      internals.handleV2MessageReactions(
        new CustomEvent('chat-message-reactions', {
          detail: {
            conversationKey: 'topic-trig-disconnect',
            conversationId: 'conv-uuid-1',
            messageId: 'm-trig-disconnect',
            rev: 1,
            op: 'add',
            emoji: '👍',
            actor: { kind: 'agent', id: 'agent-1', name: 'Helper', source: 'trigger:trig-1' },
            reactions: {
              rev: 1,
              items: [
                {
                  emoji: '👍',
                  name: '+1',
                  count: 1,
                  actors: [
                    {
                      kind: 'agent',
                      id: 'agent-1',
                      name: 'Helper',
                      reactedAt: '2026-12-20T12:00:01Z',
                      source: 'trigger:trig-1',
                    },
                  ],
                },
              ],
            },
          },
        })
      );

      expect(internals.reactionsStore.get('m-trig-disconnect')?.items).toEqual([]);
      expect(vi.getTimerCount()).toBeGreaterThan(0);

      // Disconnecting the thread cancels pending timers cleanly.
      thread.remove();
      expect(vi.getTimerCount()).toBe(0);
    } finally {
      vi.useRealTimers();
    }
  });

  it('reveals held trigger-placed reaction when stopStream cancels pending delays while thread stays alive', async () => {
    history = {
      _capabilities: { actions: ['read', 'post', 'react'] },
      messages: [
        {
          id: 'm-trig-stopstream',
          conversationId: 'conv-uuid-1',
          projectId: 'proj-1',
          sender: 'user:alice@test.com',
          senderId: 'u1',
          recipient: '',
          recipientId: '',
          msg: 'hello',
          type: 'chat',
          agentId: '',
          createdAt: '2026-12-20T12:00:00Z',
        },
      ],
    };

    const thread = await open('topic-trig-stopstream');
    vi.useFakeTimers();
    try {
      const internals = thread as unknown as {
        handleV2MessageReactions(e: Event): void;
        reactionsStore: {
          get(id: string): { items: Array<{ emoji: string; count: number }> } | undefined;
        };
      };
      internals.handleV2MessageReactions(
        new CustomEvent('chat-message-reactions', {
          detail: {
            conversationKey: 'topic-trig-stopstream',
            conversationId: 'conv-uuid-1',
            messageId: 'm-trig-stopstream',
            rev: 1,
            op: 'add',
            emoji: '👍',
            actor: { kind: 'agent', id: 'agent-1', name: 'Helper', source: 'trigger:trig-1' },
            reactions: {
              rev: 1,
              items: [
                {
                  emoji: '👍',
                  name: '+1',
                  count: 1,
                  actors: [
                    {
                      kind: 'agent',
                      id: 'agent-1',
                      name: 'Helper',
                      reactedAt: '2026-12-20T12:00:01Z',
                      source: 'trigger:trig-1',
                    },
                  ],
                },
              ],
            },
          },
        })
      );

      expect(internals.reactionsStore.get('m-trig-stopstream')?.items).toEqual([]);
      expect(vi.getTimerCount()).toBeGreaterThan(0);

      // Stopping the stream while the thread stays alive cancels pending delays and reveals the held reaction without any further event.
      thread.stopStream();
      await thread.updateComplete;
      const [msg] = messageEls(thread);
      await msg.updateComplete;

      expect(vi.getTimerCount()).toBe(0);
      expect(internals.reactionsStore.get('m-trig-stopstream')?.items).toHaveLength(1);
      expect(internals.reactionsStore.get('m-trig-stopstream')?.items[0]).toMatchObject({
        emoji: '👍',
        count: 1,
      });
      const chip = msg.shadowRoot?.querySelector<HTMLButtonElement>(
        '.reaction-chip[data-emoji="👍"]'
      );
      expect(chip).not.toBeNull();
      expect(chip?.getAttribute('aria-label')).toBe('👍 1 reaction, automated');
      expect(chip?.getAttribute('title')).toBe('Helper (auto)');
    } finally {
      vi.useRealTimers();
    }
  });

  it('holds live SSE trigger reaction behind web-delay timer and shows provenance marker after fake-timer flush', async () => {
    const triggerUuid = '550e8400-e29b-41d4-a716-446655440000';
    history = {
      _capabilities: { actions: ['read', 'post', 'react'] },
      messages: [
        {
          id: 'm-trig-flush',
          conversationId: 'conv-uuid-1',
          projectId: 'proj-1',
          sender: 'user:alice@test.com',
          senderId: 'u1',
          recipient: '',
          recipientId: '',
          msg: 'hello',
          type: 'chat',
          agentId: '',
          createdAt: '2026-12-20T12:00:00Z',
        },
      ],
    };

    const thread = await open('topic-trig-flush');
    vi.useFakeTimers();
    try {
      const internals = thread as unknown as {
        handleV2MessageReactions(e: Event): void;
        reactionsStore: { get(id: string): { items: unknown[] } | undefined };
      };
      internals.handleV2MessageReactions(
        new CustomEvent('chat-message-reactions', {
          detail: {
            conversationKey: 'topic-trig-flush',
            conversationId: 'conv-uuid-1',
            messageId: 'm-trig-flush',
            rev: 1,
            op: 'add',
            emoji: '👍',
            actor: {
              kind: 'agent',
              id: 'agent-1',
              name: 'agent-alpha',
              source: `trigger:${triggerUuid}`,
            },
            reactions: {
              rev: 1,
              items: [
                {
                  emoji: '👍',
                  name: '+1',
                  count: 1,
                  actors: [
                    {
                      kind: 'agent',
                      id: 'agent-1',
                      name: 'agent-alpha',
                      reactedAt: '2026-12-20T12:00:01Z',
                      source: `trigger:${triggerUuid}`,
                    },
                  ],
                },
              ],
            },
          },
        })
      );

      // Held back behind the display-delay timer before flush.
      await thread.updateComplete;
      const [msg] = messageEls(thread);
      await msg.updateComplete;
      expect(internals.reactionsStore.get('m-trig-flush')?.items).toEqual([]);
      expect(msg.shadowRoot?.querySelector('.reaction-chip[data-emoji="👍"]')).toBeNull();
      expect(vi.getTimerCount()).toBeGreaterThan(0);

      // Flush the fake timer and confirm the chip renders with the subtle provenance marker.
      vi.advanceTimersByTime(1500);
      await thread.updateComplete;
      await msg.updateComplete;

      expect(vi.getTimerCount()).toBe(0);
      const chip = msg.shadowRoot?.querySelector<HTMLButtonElement>(
        '.reaction-chip[data-emoji="👍"]'
      );
      expect(chip).not.toBeNull();
      const title = chip?.getAttribute('title') ?? '';
      const aria = chip?.getAttribute('aria-label') ?? '';
      expect(title).toBe('agent-alpha (auto)');
      expect(aria).toBe('👍 1 reaction, automated');
      expect(title).not.toContain('trigger:');
      expect(title).not.toContain(triggerUuid);
      expect(aria).not.toContain('trigger:');
      expect(aria).not.toContain(triggerUuid);
    } finally {
      vi.useRealTimers();
    }
  });
});
