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
import {
  CONVERSATION_LIFECYCLE_FLAG,
  resetServerFlagStateForTests,
  setFeatureFlag,
} from '../../utils/feature-flags.js';
import { showToast } from '../../utils/toast.js';
import {
  ARCHIVED_BANNER_TEXT,
  CONVERSATION_DELETED_TOAST,
} from '../../client/chat-conversation-lifecycle.js';

/* eslint-disable @typescript-eslint/no-explicit-any -- accesses private
   chat/thread fields, matching sibling chat-*.test.ts files. */

vi.mock('../../client/api.js', async () => {
  const actual = await vi.importActual<typeof import('../../client/api.js')>('../../client/api.js');
  return {
    ...actual,
    apiFetch: vi.fn(() => Promise.resolve(new Response('{}', { status: 200 }))),
  };
});

vi.mock('../../utils/toast.js', () => ({
  showToast: vi.fn(),
}));

const showToastMock = vi.mocked(showToast);

describe('chat archived banner and live lifecycle events', () => {
  beforeAll(async () => {
    await import('../shared/chat/chat-thread.js');
    await import('./chat.js');
  });

  beforeEach(() => {
    vi.clearAllMocks();
    resetServerFlagStateForTests();
    delete window.__SCION_FEATURES__;
  });

  afterEach(() => {
    delete window.__SCION_FEATURES__;
    resetServerFlagStateForTests();
    document.body.innerHTML = '';
  });

  it('renders archived banner with Unarchive button only when experiment is on', async () => {
    const thread = document.createElement('scion-chat-thread') as any;
    thread.conversationKey = 'topic-1';
    thread.projectId = 'proj-1';
    thread.archived = true;
    document.body.appendChild(thread);
    await thread.updateComplete;

    // Experiment off -> no banner
    expect(thread.shadowRoot.querySelector('[data-archived-banner]')).toBeNull();

    // Experiment on -> banner renders with copy and Unarchive button
    setFeatureFlag(CONVERSATION_LIFECYCLE_FLAG, true);
    thread.requestUpdate();
    await thread.updateComplete;

    const banner = thread.shadowRoot.querySelector('[data-archived-banner]') as HTMLElement;
    expect(banner).not.toBeNull();
    expect(banner.textContent).toContain(ARCHIVED_BANNER_TEXT);

    const events: Event[] = [];
    thread.addEventListener('unarchive-conversation', (e: Event) => events.push(e));
    const btn = banner.querySelector('[data-unarchive-btn]') as HTMLElement;
    expect(btn).not.toBeNull();
    btn.click();
    expect(events).toHaveLength(1);
  });

  it('navigates away with toast when open DM is deleted via SSE (criterion 17)', () => {
    setFeatureFlag(CONVERSATION_LIFECYCLE_FLAG, true);
    const page = document.createElement('scion-page-chat') as any;
    page.v2Conversation = {
      conversationKey: 'dm:user:u1:user:u2',
      conversationId: 'conv-1',
      projectId: '',
      projectSlug: '',
      threadName: '',
      defaultAgent: '',
      isDM: true,
      peerName: 'Alice',
      peerId: 'u2',
      peerKind: 'user',
    };
    const resetSpy = vi.spyOn(page, 'handleResetView').mockImplementation(() => {
      page.v2Conversation = null;
    });
    vi.spyOn(page, 'loadUnreadDMPeers').mockResolvedValue(undefined);

    page.handleDMLifecycle(
      new CustomEvent('chat-dm-lifecycle', {
        detail: {
          data: {
            conversationKey: 'dm:user:u1:user:u2',
            conversationId: 'conv-1',
            action: 'deleted',
          },
        },
      })
    );

    expect(resetSpy).toHaveBeenCalledTimes(1);
    expect(showToastMock).toHaveBeenCalledWith(CONVERSATION_DELETED_TOAST, 'warning');
  });

  it('navigates away with toast when open thread is deleted via SSE (criterion 17)', () => {
    setFeatureFlag(CONVERSATION_LIFECYCLE_FLAG, true);
    const page = document.createElement('scion-page-chat') as any;
    page.v2Conversation = {
      conversationKey: 'topic-9',
      conversationId: 'conv-topic-9',
      projectId: 'proj-1',
      projectSlug: 'alpha',
      threadName: 'release',
      defaultAgent: '',
      isDM: false,
      peerName: '',
      peerId: '',
      peerKind: 'user',
    };
    const resetSpy = vi.spyOn(page, 'handleResetView').mockImplementation(() => {
      page.v2Conversation = null;
    });

    page.handleChatTopic(
      new CustomEvent('chat-topic-updated', {
        detail: {
          data: {
            projectId: 'proj-1',
            action: 'deleted',
            topic: { id: 'topic-9', projectId: 'proj-1', name: 'release' },
          },
        },
      })
    );

    expect(resetSpy).toHaveBeenCalledTimes(1);
    expect(showToastMock).toHaveBeenCalledWith(CONVERSATION_DELETED_TOAST, 'warning');
  });

  it('updates archivedAt on archive/unarchive SSE and clears it on incoming message', () => {
    setFeatureFlag(CONVERSATION_LIFECYCLE_FLAG, true);
    const page = document.createElement('scion-page-chat') as any;
    page.v2Conversation = {
      conversationKey: 'dm:user:u1:agent:a1',
      conversationId: 'conv-1',
      projectId: '',
      projectSlug: '',
      threadName: '',
      defaultAgent: '',
      isDM: true,
      peerName: 'bot',
      peerId: 'a1',
      peerKind: 'agent',
    };
    vi.spyOn(page, 'loadUnreadDMPeers').mockResolvedValue(undefined);

    page.handleDMLifecycle(
      new CustomEvent('chat-dm-lifecycle', {
        detail: {
          data: {
            conversationKey: 'dm:user:u1:agent:a1',
            conversationId: 'conv-1',
            action: 'archived',
          },
        },
      })
    );
    expect(page.v2Conversation.archivedAt).toBeTruthy();

    // Incoming message auto-unarchives locally
    page.handleChatMessage(
      new CustomEvent('chat-message-received', {
        detail: {
          data: {
            conversationKey: 'dm:user:u1:agent:a1',
            senderId: 'a1',
          },
        },
      })
    );
    expect(page.v2Conversation.archivedAt).toBeUndefined();
  });
});
