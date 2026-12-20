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

import { describe, it, expect, vi, beforeAll, beforeEach, afterEach } from 'vitest';

vi.mock('../../client/main.js', () => import('../../client/__fixtures__/main-stub.js'));

const showToastMock = vi.fn();
vi.mock('../../utils/toast.js', () => ({
  showToast: (...args: unknown[]) => showToastMock(...args),
}));

vi.mock('../../client/api.js', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../../client/api.js')>();
  return {
    ...actual,
    apiFetch: vi.fn(() => Promise.resolve(new Response('{}', { status: 200 }))),
  };
});

import { apiFetch } from '../../client/api.js';

const apiFetchMock = vi.mocked(apiFetch);

/* eslint-disable @typescript-eslint/no-explicit-any */

beforeAll(async () => {
  await import('./chat.js');
});

beforeEach(() => {
  vi.clearAllMocks();
});

afterEach(() => {
  document.body.innerHTML = '';
});

function createChatPage(overrides: Record<string, unknown> = {}): any {
  const el = document.createElement('scion-page-chat') as any;
  el.pageData = { user: { id: 'user-1', email: 'u1@test.com', name: 'Alice' } };
  el.v2ShowOnlyParticipants = false;
  el.v2Conversation = {
    conversationKey: 'topic-1',
    conversationId: 'conv-1',
    projectId: 'proj-1',
    projectSlug: 'proj-one',
    threadName: 'general',
    defaultAgent: 'coder',
    isDM: false,
    peerName: '',
    peerId: '',
    peerKind: 'agent',
  };
  Object.assign(el, overrides);
  return el;
}

describe('chat page — eager participants, SSE refresh, and remove participant', () => {
  it('eagerly loads participants and derives canRemoveParticipant even when showOnlyParticipants is false', async () => {
    apiFetchMock.mockResolvedValueOnce(
      new Response(
        JSON.stringify({
          participants: [
            { principalKind: 'user', principalId: 'user-1' },
            { principalKind: 'agent', principalId: 'agent-1' },
            { principalKind: 'agent', principalId: 'agent-left', leftAt: '2026-12-20T00:00:00Z' },
          ],
          _capabilities: { actions: ['read', 'post', 'remove_participant'] },
        }),
        { status: 200, headers: { 'Content-Type': 'application/json' } }
      )
    );

    const el = createChatPage();
    await el.loadConversationParticipants(el.v2Conversation);

    expect(apiFetchMock).toHaveBeenCalledWith('/api/v1/conversations/conv-1', {
      cache: 'no-store',
    });
    expect(el.v2ParticipantAgentIds).toEqual(new Set(['agent-1']));
    expect(el.v2CanRemoveParticipant).toBe(true);
  });

  it('sets canRemoveParticipant to false when user is not an active participant or lacks capability', async () => {
    // Missing capability (read-only viewer)
    apiFetchMock.mockResolvedValueOnce(
      new Response(
        JSON.stringify({
          participants: [
            { principalKind: 'user', principalId: 'user-1' },
            { principalKind: 'agent', principalId: 'agent-1' },
          ],
          _capabilities: { actions: ['read'], reason: 'read_only' },
        }),
        { status: 200, headers: { 'Content-Type': 'application/json' } }
      )
    );

    const el = createChatPage();
    await el.loadConversationParticipants(el.v2Conversation);
    expect(el.v2CanRemoveParticipant).toBe(false);

    // Has capability, but current user is NOT an active participant
    apiFetchMock.mockResolvedValueOnce(
      new Response(
        JSON.stringify({
          participants: [{ principalKind: 'agent', principalId: 'agent-1' }],
          _capabilities: { actions: ['read', 'post', 'remove_participant'] },
        }),
        { status: 200, headers: { 'Content-Type': 'application/json' } }
      )
    );

    await el.loadConversationParticipants(el.v2Conversation);
    expect(el.v2CanRemoveParticipant).toBe(false);
  });

  it('refreshes participants on matching chat-participant-updated SSE event', () => {
    const el = createChatPage();
    const loadSpy = vi.spyOn(el, 'loadConversationParticipants').mockResolvedValue(undefined);

    // Non-matching conversation is ignored.
    el.handleChatParticipant(
      new CustomEvent('chat-participant-updated', {
        detail: { data: { conversationId: 'conv-other', topicKey: 'topic-other' } },
      })
    );
    expect(loadSpy).not.toHaveBeenCalled();

    // Matching conversationId triggers reload.
    el.handleChatParticipant(
      new CustomEvent('chat-participant-updated', {
        detail: { data: { conversationId: 'conv-1', action: 'removed' } },
      })
    );
    expect(loadSpy).toHaveBeenCalledTimes(1);
    expect(loadSpy).toHaveBeenCalledWith(el.v2Conversation);
  });

  it('removes agent, clears local defaultAgent if matched, and reloads on success', async () => {
    const el = createChatPage();
    el.v2ParticipantAgentIds = new Set(['agent-1', 'agent-2']);
    const loadSpy = vi.spyOn(el, 'loadConversationParticipants').mockResolvedValue(undefined);
    apiFetchMock.mockResolvedValueOnce(new Response(null, { status: 204 }));

    await el.handleMemberRemoveParticipant(
      new CustomEvent('member-remove-participant', {
        detail: { agentId: 'agent-1', displayName: 'Coder', slug: 'coder' },
      })
    );

    expect(apiFetchMock).toHaveBeenCalledWith(
      '/api/v1/conversations/conv-1/participants/agent/agent-1',
      { method: 'DELETE', suppressAccessDeniedToast: true }
    );
    expect(el.v2ParticipantAgentIds).toEqual(new Set(['agent-2']));
    expect(el.v2Conversation.defaultAgent).toBe('');
    expect(loadSpy).toHaveBeenCalledTimes(1);
    expect(showToastMock).not.toHaveBeenCalled();
  });

  it('shows an error toast and keeps local state when DELETE fails', async () => {
    const el = createChatPage();
    el.v2ParticipantAgentIds = new Set(['agent-1']);
    apiFetchMock.mockResolvedValueOnce(
      new Response(JSON.stringify({ error: { message: 'cannot remove participant' } }), {
        status: 403,
        headers: { 'Content-Type': 'application/json' },
      })
    );

    await el.handleMemberRemoveParticipant(
      new CustomEvent('member-remove-participant', {
        detail: { agentId: 'agent-1', displayName: 'Coder', slug: 'coder' },
      })
    );

    expect(showToastMock).toHaveBeenCalledWith('cannot remove participant', 'danger');
    expect(el.v2ParticipantAgentIds).toEqual(new Set(['agent-1']));
    expect(el.v2Conversation.defaultAgent).toBe('coder');
  });
});
