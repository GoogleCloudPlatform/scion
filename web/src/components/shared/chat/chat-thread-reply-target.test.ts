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
 * Regression tests: switching conversations on a reused <scion-chat-thread>
 * clears any active reply target or in-progress edit so the new conversation's
 * composer starts clean instead of carrying cross-conversation state.
 */

import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest';

class FakeStateManager extends EventTarget {
  currentScope: { type: string; userId: string } | null = null;
  isConnected = false;
  getAgent(): undefined {
    return undefined;
  }
  seedAgents(): void {}
}
const fakeStateManager = new FakeStateManager();

const apiFetch = vi.fn();

vi.mock('../../../client/main.js', async () => ({
  ...(await import('../../../client/__fixtures__/main-stub.js')),
  navigateTo: vi.fn(),
  get stateManager(): FakeStateManager {
    return fakeStateManager;
  },
}));

vi.mock('../../../client/api.js', () => ({
  apiFetch: (...args: unknown[]): unknown => apiFetch(...args) as unknown,
  extractApiError: (_res: unknown, fallback: string): Promise<string> => Promise.resolve(fallback),
}));

vi.mock('../../../utils/toast.js', () => ({
  showToast: vi.fn(),
}));

await import('./chat-thread.js');
type ScionChatThread = import('./chat-thread.js').ScionChatThread;
type ScionChatComposer = import('./chat-composer.js').ScionChatComposer;
type Message = import('../../../shared/types.js').Message;

interface ThreadInternals {
  seedReply(msg: Message): void;
  seedEdit(msg: Message): void;
}

function jsonResponse(body: unknown, status = 200): Response {
  return {
    ok: status >= 200 && status < 300,
    status,
    json: () => Promise.resolve(body),
  } as unknown as Response;
}

async function settle(): Promise<void> {
  for (let i = 0; i < 6; i++) {
    await new Promise((r) => setTimeout(r, 0));
  }
}

describe('scion-chat-thread — reply target reset on conversation switch', () => {
  beforeEach(() => {
    apiFetch.mockReset();
  });

  afterEach(() => {
    document.body.innerHTML = '';
    vi.clearAllMocks();
  });

  it('clears the reply target and shows the new conversation thread default when conversationKey changes', async () => {
    const msgFromSpecialist = {
      id: 'msg-conv-a-1',
      projectId: 'p1',
      sender: 'agent:specialist',
      senderId: 'a-spec',
      recipient: '',
      recipientId: '',
      msg: 'I can handle this part.',
      type: 'chat',
      createdAt: '2026-12-20T12:00:00Z',
    } as Message;

    apiFetch.mockImplementation((url: string) => {
      if (url.includes('/messages?')) {
        const messages = url.includes('conv-a') ? [msgFromSpecialist] : [];
        return Promise.resolve(
          jsonResponse({
            messages,
            hasMore: false,
            canPost: true,
            canReact: true,
          })
        );
      }
      return Promise.resolve(jsonResponse({}));
    });

    const el = document.createElement('scion-chat-thread') as ScionChatThread;
    el.conversationKey = 'project:p1:topic:conv-a';
    el.projectId = 'p1';
    el.currentUserId = 'u-me';
    el.defaultAgent = 'default-a';
    el.members = [
      { id: 'u-me', name: 'Me', email: 'me@example.com', kind: 'user' },
      { id: 'a-def-a', name: 'Default A', email: '', slug: 'default-a', kind: 'agent' },
      { id: 'a-spec', name: 'Specialist', email: '', slug: 'specialist', kind: 'agent' },
      { id: 'a-def-b', name: 'Default B', email: '', slug: 'default-b', kind: 'agent' },
    ];
    el.agents = [
      { id: 'a-def-a', name: 'Default A', slug: 'default-a', projectId: 'p1' },
      { id: 'a-spec', name: 'Specialist', slug: 'specialist', projectId: 'p1' },
      { id: 'a-def-b', name: 'Default B', slug: 'default-b', projectId: 'p1' },
    ] as ScionChatThread['agents'];

    document.body.appendChild(el);
    await settle();
    await el.updateComplete;

    const composer = el.shadowRoot!.querySelector('scion-chat-composer') as ScionChatComposer;
    expect(composer).not.toBeNull();
    await composer.updateComplete;

    // Trigger Reply on Specialist's message in Conversation A.
    (el as unknown as ThreadInternals).seedReply(msgFromSpecialist);
    await el.updateComplete;
    await composer.updateComplete;

    expect(composer.replyTo?.messageId).toBe('msg-conv-a-1');
    expect(
      composer.shadowRoot!.querySelector('.destination-chip .agent-name')?.textContent?.trim()
    ).toBe('Specialist');
    expect(composer.shadowRoot!.querySelector('.destination-chip .hint')?.textContent?.trim()).toBe(
      '(reply target)'
    );

    // Switch the reused <scion-chat-thread> to Conversation B.
    el.conversationKey = 'project:p1:topic:conv-b';
    el.defaultAgent = 'default-b';
    await settle();
    await el.updateComplete;
    await composer.updateComplete;

    expect(composer.replyTo).toBeNull();
    expect(composer.shadowRoot!.querySelector('.reply-bar')).toBeNull();
    expect(
      composer.shadowRoot!.querySelector('.destination-chip .agent-name')?.textContent?.trim()
    ).toBe('Default B');
    expect(composer.shadowRoot!.querySelector('.destination-chip .hint')?.textContent?.trim()).toBe(
      '(thread default)'
    );
  });

  it('clears an in-progress edit when conversationKey changes', async () => {
    const myMessageInA = {
      id: 'msg-conv-a-edit',
      projectId: 'p1',
      sender: 'user:me',
      senderId: 'u-me',
      recipient: '',
      recipientId: '',
      msg: 'Original text in conv A',
      type: 'chat',
      createdAt: '2026-12-20T12:00:00Z',
    } as Message;

    apiFetch.mockImplementation((url: string) => {
      if (url.includes('/messages?')) {
        const messages = url.includes('conv-a') ? [myMessageInA] : [];
        return Promise.resolve(
          jsonResponse({
            messages,
            hasMore: false,
            canPost: true,
            canReact: true,
          })
        );
      }
      return Promise.resolve(jsonResponse({}));
    });

    const el = document.createElement('scion-chat-thread') as ScionChatThread;
    el.conversationKey = 'project:p1:topic:conv-a';
    el.projectId = 'p1';
    el.currentUserId = 'u-me';
    el.defaultAgent = 'default-a';
    el.members = [
      { id: 'u-me', name: 'Me', email: 'me@example.com', kind: 'user' },
      { id: 'a-def-a', name: 'Default A', email: '', slug: 'default-a', kind: 'agent' },
      { id: 'a-def-b', name: 'Default B', email: '', slug: 'default-b', kind: 'agent' },
    ];
    el.agents = [
      { id: 'a-def-a', name: 'Default A', slug: 'default-a', projectId: 'p1' },
      { id: 'a-def-b', name: 'Default B', slug: 'default-b', projectId: 'p1' },
    ] as ScionChatThread['agents'];

    document.body.appendChild(el);
    await settle();
    await el.updateComplete;

    const composer = el.shadowRoot!.querySelector('scion-chat-composer') as ScionChatComposer;
    expect(composer).not.toBeNull();
    await composer.updateComplete;

    // Start editing a message in Conversation A.
    (el as unknown as ThreadInternals).seedEdit(myMessageInA);
    await el.updateComplete;
    await composer.updateComplete;

    expect(composer.editMessage?.messageId).toBe('msg-conv-a-edit');
    expect(composer.shadowRoot!.querySelector('.edit-bar')).not.toBeNull();
    expect(composer.shadowRoot!.querySelector('.send-label')?.textContent?.trim()).toBe(
      'Save Edit'
    );

    // Switch the reused <scion-chat-thread> to Conversation B.
    el.conversationKey = 'project:p1:topic:conv-b';
    el.defaultAgent = 'default-b';
    await settle();
    await el.updateComplete;
    await composer.updateComplete;

    expect(composer.editMessage).toBeNull();
    expect(composer.shadowRoot!.querySelector('.edit-bar')).toBeNull();
    expect(composer.shadowRoot!.querySelector('.send-label')?.textContent?.trim()).toBe('Send');
  });
});
