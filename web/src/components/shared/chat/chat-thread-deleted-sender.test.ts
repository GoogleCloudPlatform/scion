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
 * Messages authored by a deleted agent: dimmed sender name + tooltip on the
 * message bubble and reply previews, and a message context menu / action sheet
 * that announces the agent was deleted while disabling actions that require a
 * live agent.
 */

import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest';
import type { Message } from '../../../shared/types.js';
import { DELETED_SENDER_TOOLTIP } from './chat-message.js';

const deletedAgentIds = vi.hoisted(() => new Set<string>());

const stateManager = vi.hoisted(() =>
  Object.assign(new EventTarget(), {
    currentScope: null,
    isConnected: false,
    getAgent: (): undefined => undefined,
    getDeletedAgentIds: (): Set<string> => deletedAgentIds,
    seedAgents: (): void => {},
  })
);

const apiFetch = vi.hoisted(() => vi.fn<(path: string, init?: unknown) => Promise<Response>>());

vi.mock('../../../client/main.js', async () => ({
  ...(await import('../../../client/__fixtures__/main-stub.js')),
  stateManager,
}));

vi.mock('../../../client/api.js', () => ({
  apiFetch,
  extractApiError: (): Promise<string> => Promise.resolve('error'),
}));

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

async function settle(): Promise<void> {
  for (let i = 0; i < 10; i++) await new Promise((resolve) => setTimeout(resolve, 0));
}

function makeMsg(overrides: Partial<Message> = {}): Message {
  return {
    id: 'msg-1',
    projectId: 'proj-1',
    sender: 'agent:gone-bot',
    senderId: 'agent-gone',
    recipient: 'user:alice',
    recipientId: 'user-alice',
    msg: 'status update',
    type: 'assistant-reply',
    read: true,
    agentId: 'agent-gone',
    createdAt: '2026-12-15T00:00:00Z',
    ...overrides,
  };
}

async function openThread(
  opts: { filtered?: boolean; agentMembers?: ScionChatThread['agentMembers'] } = {}
): Promise<ScionChatThread> {
  const thread = document.createElement('scion-chat-thread') as ScionChatThread;
  thread.conversationKey = 'topic-1';
  thread.projectId = 'proj-1';
  thread.currentUserId = 'user-alice';
  if (opts.filtered) thread.messageFilter = 'starred';
  thread.agentMembers = opts.agentMembers ?? [];
  document.body.appendChild(thread);
  await thread.updateComplete;
  await vi.waitFor(() =>
    expect(apiFetch.mock.calls.some(([path]) => path.includes('/messages?'))).toBe(true)
  );
  await settle();
  await thread.updateComplete;
  return thread;
}

function findMessageEl(thread: ScionChatThread, id: string): ScionChatMessage {
  const el = thread.shadowRoot?.querySelector<ScionChatMessage>(`scion-chat-message#msg-${id}`);
  if (!el) throw new Error(`missing scion-chat-message#msg-${id}`);
  return el;
}

beforeEach(() => {
  deletedAgentIds.clear();
  history = { messages: [] };
  apiFetch.mockReset();
  apiFetch.mockImplementation((path) => {
    if (path.includes('/messages?')) return Promise.resolve(json(history));
    return Promise.resolve(json({ items: [] }));
  });
});

afterEach(() => {
  document.body.innerHTML = '';
});

describe('chat deleted agent sender rendering and context menu', () => {
  it('dims deleted agent sender name + avatar with tooltip, and leaves live agent + human senders untouched', async () => {
    const goneMsg = makeMsg({ id: 'm-gone', sender: 'agent:gone-bot', senderId: 'agent-gone' });
    const liveMsg = makeMsg({
      id: 'm-live',
      sender: 'agent:live-bot',
      senderId: 'agent-live',
      agentId: 'agent-live',
      createdAt: '2026-12-15T00:05:00Z',
    });
    const humanReply = makeMsg({
      id: 'm-reply',
      sender: 'user:bob',
      senderId: 'user-bob',
      type: 'chat',
      agentId: '',
      msg: 'thanks',
      createdAt: '2026-12-15T00:10:00Z',
    });

    history = {
      messages: [goneMsg, liveMsg, humanReply],
      deletedAgentIds: ['agent-gone'],
      messageExtensions: {
        'm-reply': { messageId: 'm-reply', replyToId: 'm-gone' },
      },
      replyPreviews: {
        'm-gone': {
          messageId: 'm-gone',
          senderName: 'agent:gone-bot',
          content: 'status update',
          senderDeleted: true,
        },
      },
    };

    // Intentionally pass empty agentMembers to verify we rely on the hub signal,
    // not absence from the member roster.
    const thread = await openThread({ agentMembers: [] });

    const goneEl = findMessageEl(thread, 'm-gone');
    await goneEl.updateComplete;
    expect(goneEl.senderDeleted).toBe(true);
    const goneName = goneEl.shadowRoot?.querySelector('.sender-name');
    const goneAvatar = goneEl.shadowRoot?.querySelector('.avatar');
    expect(goneName?.classList.contains('deleted')).toBe(true);
    expect(goneName?.getAttribute('title')).toBe(DELETED_SENDER_TOOLTIP);
    expect(goneAvatar?.classList.contains('deleted')).toBe(true);

    const liveEl = findMessageEl(thread, 'm-live');
    await liveEl.updateComplete;
    expect(liveEl.senderDeleted).toBe(false);
    const liveName = liveEl.shadowRoot?.querySelector('.sender-name');
    const liveAvatar = liveEl.shadowRoot?.querySelector('.avatar');
    expect(liveName?.classList.contains('deleted')).toBe(false);
    expect(liveName?.getAttribute('title')).toBeNull();
    expect(liveAvatar?.classList.contains('deleted')).toBe(false);

    const replyEl = findMessageEl(thread, 'm-reply');
    await replyEl.updateComplete;
    expect(replyEl.senderDeleted).toBe(false);
    const replySender = replyEl.shadowRoot?.querySelector('.reply-sender');
    expect(replySender?.classList.contains('deleted')).toBe(true);
    expect(replySender?.getAttribute('title')).toBe(DELETED_SENDER_TOOLTIP);
  });

  it('shows Agent deleted notice and disables live-agent actions in desktop context menu', async () => {
    const goneMsg = makeMsg({
      id: 'm-gone',
      sender: 'agent:gone-bot',
      senderId: 'agent-gone',
      msg: 'cc @live-bot',
    });
    const liveMsg = makeMsg({
      id: 'm-live',
      sender: 'agent:live-bot',
      senderId: 'agent-live',
      agentId: 'agent-live',
      createdAt: '2026-12-15T00:05:00Z',
    });

    history = {
      messages: [goneMsg, liveMsg],
      deletedAgentIds: ['agent-gone'],
    };

    const thread = await openThread({
      agentMembers: [
        {
          id: 'agent-live',
          displayName: 'live-bot',
          slug: 'live-bot',
          projectId: 'proj-1',
          canAttach: true,
        },
      ],
    });

    const goneEl = findMessageEl(thread, 'm-gone');
    goneEl.dispatchEvent(
      new MouseEvent('contextmenu', { bubbles: true, composed: true, clientX: 50, clientY: 50 })
    );
    await thread.updateComplete;

    const menu = thread.shadowRoot?.querySelector<HTMLElement>('.context-menu');
    expect(menu).not.toBeNull();
    expect(menu?.querySelector('.context-menu-notice')?.textContent?.trim()).toBe('Agent deleted');
    expect(menu?.getAttribute('aria-label')).toContain('Agent deleted');

    const byLabel = new Map<string, HTMLElement>();
    for (const item of menu?.querySelectorAll<HTMLElement>('.context-menu-item') ?? []) {
      byLabel.set(item.textContent?.trim() ?? '', item);
    }

    expect(byLabel.get('Reply')?.getAttribute('aria-disabled')).toBe('true');
    expect(byLabel.get('Reply all')?.getAttribute('aria-disabled')).toBe('true');
    expect(byLabel.get('Make this agent thread default')?.getAttribute('aria-disabled')).toBe(
      'true'
    );
    expect(byLabel.get('Open in graph')?.getAttribute('aria-disabled')).toBe('true');
    expect(byLabel.has('Open terminal')).toBe(false);

    expect(byLabel.get('Copy text')?.getAttribute('aria-disabled')).toBeNull();
    expect(byLabel.get('Copy link to msg')?.getAttribute('aria-disabled')).toBeNull();

    // Negative case: live agent message has no notice and live actions stay enabled.
    const liveEl = findMessageEl(thread, 'm-live');
    liveEl.dispatchEvent(
      new MouseEvent('contextmenu', { bubbles: true, composed: true, clientX: 50, clientY: 50 })
    );
    await thread.updateComplete;

    const liveMenu = thread.shadowRoot?.querySelector<HTMLElement>('.context-menu');
    expect(liveMenu?.querySelector('.context-menu-notice')).toBeNull();
    const liveByLabel = new Map<string, HTMLElement>();
    for (const item of liveMenu?.querySelectorAll<HTMLElement>('.context-menu-item') ?? []) {
      liveByLabel.set(item.textContent?.trim() ?? '', item);
    }
    expect(liveByLabel.get('Reply')?.getAttribute('aria-disabled')).toBeNull();
    expect(
      liveByLabel.get('Make this agent thread default')?.getAttribute('aria-disabled')
    ).toBeNull();
    expect(liveByLabel.get('Open terminal')?.getAttribute('aria-disabled')).toBeNull();
    expect(liveByLabel.get('Open in graph')?.getAttribute('aria-disabled')).toBeNull();
  });

  it('disables live-agent actions and sets deleted heading in mobile action sheet and filtered mode', async () => {
    const goneMsg = makeMsg({ id: 'm-gone', sender: 'agent:gone-bot', senderId: 'agent-gone' });
    history = {
      messages: [goneMsg],
      deletedAgentIds: ['agent-gone'],
    };

    const thread = await openThread({ filtered: true });
    const internals = thread as unknown as {
      contextMenuMessage: Message | null;
      contextMenuAsSheet: boolean;
      filteredMenuActions: (msg: Message) => { id: string; disabled?: boolean }[];
    };

    const filteredActions = internals.filteredMenuActions(goneMsg);
    const byId = new Map(filteredActions.map((a) => [a.id, a]));
    expect(byId.get('jump')).toBeDefined();
    expect(byId.get('jump')?.disabled).toBeUndefined();
    expect(byId.get('reply')?.disabled).toBe(true);
    expect(byId.get('open-graph')?.disabled).toBe(true);
    expect(byId.get('copy-text')?.disabled).toBeUndefined();
    expect(byId.get('copy-link')?.disabled).toBeUndefined();

    internals.contextMenuMessage = goneMsg;
    internals.contextMenuAsSheet = true;
    await thread.updateComplete;

    const sheet = thread.shadowRoot?.querySelector('scion-action-sheet') as
      | (HTMLElement & { heading: string; items: { id: string; disabled?: boolean }[] })
      | null;
    expect(sheet?.heading).toContain('Agent deleted');
    expect(sheet?.items.find((i) => i.id === 'reply')?.disabled).toBe(true);
  });

  it('updates senderDeleted reactively when an agent is deleted live via SSE', async () => {
    const liveMsg = makeMsg({
      id: 'm-live',
      sender: 'agent:live-bot',
      senderId: 'agent-live',
      agentId: 'agent-live',
    });
    history = { messages: [liveMsg] };

    const thread = await openThread();
    const liveEl = findMessageEl(thread, 'm-live');
    await liveEl.updateComplete;
    expect(liveEl.senderDeleted).toBe(false);

    deletedAgentIds.add('agent-live');
    stateManager.dispatchEvent(new CustomEvent('agents-updated'));
    await thread.updateComplete;
    await liveEl.updateComplete;

    expect(liveEl.senderDeleted).toBe(true);
    expect(liveEl.shadowRoot?.querySelector('.sender-name')?.classList.contains('deleted')).toBe(
      true
    );
  });
});
