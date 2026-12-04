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
import { apiFetch } from '../../client/api.js';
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

const apiFetchMock = vi.mocked(apiFetch);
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

  it('does not auto-unarchive an archived DM on hidden message types like mention', () => {
    setFeatureFlag(CONVERSATION_LIFECYCLE_FLAG, true);
    const dmKey = 'dm:user:u1:agent:a1';
    const page = document.createElement('scion-page-chat') as any;
    page.v2Conversation = {
      conversationKey: dmKey,
      conversationId: 'conv-1',
      projectId: '',
      projectSlug: '',
      threadName: '',
      defaultAgent: '',
      isDM: true,
      peerName: 'bot',
      peerId: 'a1',
      peerKind: 'agent',
      archivedAt: '2026-12-04T00:00:00Z',
    };
    vi.spyOn(page, 'loadUnreadDMPeers').mockResolvedValue(undefined);

    const fakeRail = {
      isArchivedKey: vi.fn((key: string) => key === dmKey),
      handleIncomingMessageAutoUnarchive: vi.fn(),
    };
    Object.defineProperty(page, 'shadowRoot', {
      value: {
        querySelector: (selector: string) =>
          selector === 'scion-chat-space-rail' ? fakeRail : null,
      },
      configurable: true,
    });

    // Hidden message types (`mention`, `reaction`, `reaction-notice`) must not
    // unarchive the open conversation or the archived rail item.
    for (const hiddenType of ['mention', 'reaction', 'reaction-notice']) {
      page.handleChatMessage(
        new CustomEvent('chat-message-received', {
          detail: {
            data: {
              conversationKey: dmKey,
              senderId: 'u1',
              type: hiddenType,
            },
          },
        })
      );
      expect(page.v2Conversation.archivedAt).toBe('2026-12-04T00:00:00Z');
      expect(fakeRail.handleIncomingMessageAutoUnarchive).not.toHaveBeenCalled();
    }

    // A visible message still auto-unarchives both the open conversation and rail item.
    page.handleChatMessage(
      new CustomEvent('chat-message-received', {
        detail: {
          data: {
            conversationKey: dmKey,
            senderId: 'a1',
            type: 'message',
          },
        },
      })
    );
    expect(page.v2Conversation.archivedAt).toBeUndefined();
    expect(fakeRail.handleIncomingMessageAutoUnarchive).toHaveBeenCalledTimes(1);
    expect(fakeRail.handleIncomingMessageAutoUnarchive).toHaveBeenCalledWith(dmKey);
  });

  it('does not reset view or toast on topic deleted SSE when flag is off (R3)', () => {
    setFeatureFlag(CONVERSATION_LIFECYCLE_FLAG, false);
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
    const resetSpy = vi.spyOn(page, 'handleResetView');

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

    expect(resetSpy).not.toHaveBeenCalled();
    expect(showToastMock).not.toHaveBeenCalled();
    expect(page.v2Conversation?.conversationKey).toBe('topic-9');
  });

  it('resolves archivedAt on deep-link and starred DM opens even before Archived list loads (R2)', async () => {
    setFeatureFlag(CONVERSATION_LIFECYCLE_FLAG, true);
    const dmKey = 'dm:user:u1:user:u2';
    apiFetchMock.mockImplementation((url: string) => {
      if (url === '/api/v1/chat/dms?archived=include') {
        return Promise.resolve(
          new Response(
            JSON.stringify({
              dms: [
                {
                  conversationKey: dmKey,
                  conversationId: 'conv-dm-arch',
                  peerId: 'u2',
                  peerKind: 'user',
                  peerName: 'Alice',
                  archivedAt: '2026-11-28T12:00:00Z',
                },
              ],
            }),
            { status: 200 }
          )
        );
      }
      return Promise.resolve(new Response('{}', { status: 200 }));
    });

    const page = document.createElement('scion-page-chat') as any;
    page.pageData = { user: { id: 'u1', email: 'u1@example.com', name: 'Me' } };
    page.v2DMList = [];

    // 1. Deep-link route path
    window.history.replaceState({}, '', `/chat/dm/${encodeURIComponent(dmKey)}`);
    page.parseV2Route();
    await vi.waitFor(() => {
      expect(page.v2Conversation?.archivedAt).toBe('2026-11-28T12:00:00Z');
      expect(page.v2Conversation?.conversationId).toBe('conv-dm-arch');
    });

    // 2. Starred DM open path
    page.v2Conversation = null;
    page.openStarredDM(
      {
        conversationKey: dmKey,
        peerId: 'u2',
        peerKind: 'user',
        displayName: 'Alice',
        messageFilter: 'starred',
      },
      'starred'
    );
    await vi.waitFor(() => {
      expect(page.v2Conversation?.archivedAt).toBe('2026-11-28T12:00:00Z');
    });

    // 3. Stale lookup after navigating away is ignored
    let resolveDelayed!: (r: Response) => void;
    apiFetchMock.mockImplementationOnce(() => new Promise<Response>((r) => (resolveDelayed = r)));
    page.openDM('u2', 'user', 'Alice');
    // Immediately navigate away before the lookup settles
    page._userNavSeq++;
    page.v2Conversation = {
      conversationKey: 'dm:user:u1:user:u3',
      projectId: '',
      projectSlug: '',
      threadName: '',
      defaultAgent: '',
      isDM: true,
      peerName: 'Bob',
      peerId: 'u3',
      peerKind: 'user',
    };
    resolveDelayed(
      new Response(
        JSON.stringify({
          dms: [
            {
              conversationKey: dmKey,
              conversationId: 'conv-dm-arch',
              archivedAt: '2026-11-28T12:00:00Z',
            },
          ],
        }),
        { status: 200 }
      )
    );
    await new Promise((r) => setTimeout(r, 10));
    expect(page.v2Conversation?.conversationKey).toBe('dm:user:u1:user:u3');
    expect(page.v2Conversation?.archivedAt).toBeUndefined();
  });

  it('updates v2DMList immutably on conversation-read-state-changed from rail', () => {
    const page = document.createElement('scion-page-chat') as any;
    const orig = [
      { conversationKey: 'dm:user:u1:agent:a1', peerId: 'a1', peerKind: 'agent', hasUnread: true },
    ];
    page.v2DMList = orig;
    page.handleRailDMReadStateChanged(
      new CustomEvent('conversation-read-state-changed', {
        detail: { conversationKey: 'dm:user:u1:agent:a1', hasUnread: false },
      })
    );
    expect(page.v2DMList[0].hasUnread).toBe(false);
    expect(page.v2DMList).not.toBe(orig);
  });

  it('suppresses deleted toast when SSE arrives before the acting tab DELETE resolves, and uses replaceRoute on delete reset', () => {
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

    // Local tab initiates delete -> SSE arrives before DELETE resolves
    page.handleRailConversationDeleting(
      new CustomEvent('conversation-deleting', {
        detail: { conversationKey: 'dm:user:u1:user:u2' },
      })
    );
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
    expect(resetSpy).toHaveBeenCalledWith({ replace: true });
    expect(showToastMock).not.toHaveBeenCalled();

    // Settling clears pending state so a future remote delete still toasts
    page.handleRailConversationDeleteSettled(
      new CustomEvent('conversation-delete-settled', {
        detail: { conversationKey: 'dm:user:u1:user:u2' },
      })
    );
    page.v2Conversation = {
      conversationKey: 'dm:user:u1:user:u2',
      conversationId: 'conv-2',
      projectId: '',
      projectSlug: '',
      threadName: '',
      defaultAgent: '',
      isDM: true,
      peerName: 'Alice',
      peerId: 'u2',
      peerKind: 'user',
    };
    page.handleDMLifecycle(
      new CustomEvent('chat-dm-lifecycle', {
        detail: {
          data: {
            conversationKey: 'dm:user:u1:user:u2',
            conversationId: 'conv-2',
            action: 'deleted',
          },
        },
      })
    );
    expect(resetSpy).toHaveBeenLastCalledWith({ replace: true });
    expect(showToastMock).toHaveBeenCalledWith(CONVERSATION_DELETED_TOAST, 'warning');
  });

  it('suppresses duplicate delete toast during bulk delete in the acting tab', () => {
    setFeatureFlag(CONVERSATION_LIFECYCLE_FLAG, true);
    const page = document.createElement('scion-page-chat') as any;
    const resetSpy = vi.spyOn(page, 'handleResetView').mockImplementation(() => {
      page.v2Conversation = null;
    });
    vi.spyOn(page, 'loadUnreadDMPeers').mockResolvedValue(undefined);
    page.v2Conversation = {
      conversationKey: 'dm:user:u1:agent:a1',
      conversationId: 'conv-1',
      projectId: '',
      projectSlug: '',
      threadName: '',
      defaultAgent: '',
      isDM: true,
      peerName: 'old-bot',
      peerId: 'a1',
      peerKind: 'agent',
    };

    page.handleBulkCleanupDeleting(
      new CustomEvent('bulk-cleanup-deleting', {
        detail: { keys: ['dm:user:u1:agent:a1'] },
      })
    );

    // SSE arrives while bulk delete is in flight: resets view, no toast
    page.handleDMLifecycle(
      new CustomEvent('chat-dm-lifecycle', {
        detail: {
          data: {
            conversationKey: 'dm:user:u1:agent:a1',
            conversationId: 'conv-1',
            action: 'deleted',
          },
        },
      })
    );
    expect(resetSpy).toHaveBeenCalledWith({ replace: true });
    expect(showToastMock).not.toHaveBeenCalled();

    page.handleBulkCleanupDeleteSettled(
      new CustomEvent('bulk-cleanup-delete-settled', {
        detail: { keys: ['dm:user:u1:agent:a1'] },
      })
    );
  });

  it('still toasts when a different open conversation is deleted remotely during a bulk delete run (O1)', () => {
    setFeatureFlag(CONVERSATION_LIFECYCLE_FLAG, true);
    const page = document.createElement('scion-page-chat') as any;
    const resetSpy = vi.spyOn(page, 'handleResetView').mockImplementation(() => {
      page.v2Conversation = null;
    });
    vi.spyOn(page, 'loadUnreadDMPeers').mockResolvedValue(undefined);
    page.v2Conversation = {
      conversationKey: 'dm:user:u1:user:u2',
      conversationId: 'conv-open',
      projectId: '',
      projectSlug: '',
      threadName: '',
      defaultAgent: '',
      isDM: true,
      peerName: 'Alice',
      peerId: 'u2',
      peerKind: 'user',
    };

    // Bulk delete is in flight for a DIFFERENT conversation key
    page.handleBulkCleanupDeleting(
      new CustomEvent('bulk-cleanup-deleting', {
        detail: { keys: ['dm:user:u1:agent:a1'] },
      })
    );

    // Remote session deletes the currently open conversation -> MUST still toast!
    page.handleDMLifecycle(
      new CustomEvent('chat-dm-lifecycle', {
        detail: {
          data: {
            conversationKey: 'dm:user:u1:user:u2',
            conversationId: 'conv-open',
            action: 'deleted',
          },
        },
      })
    );
    expect(resetSpy).toHaveBeenCalledWith({ replace: true });
    expect(showToastMock).toHaveBeenCalledWith(CONVERSATION_DELETED_TOAST, 'warning');

    page.handleBulkCleanupDeleteSettled(
      new CustomEvent('bulk-cleanup-delete-settled', {
        detail: { keys: ['dm:user:u1:agent:a1'] },
      })
    );
  });
});
