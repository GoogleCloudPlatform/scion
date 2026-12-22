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
import { FakeEventSource } from '../../client/__fixtures__/agent-store-harness.js';
import type { ScionQuickPalette } from '../shared/palette/quick-palette.js';

const apiFetchMock = vi.mocked(apiFetch);

/* eslint-disable @typescript-eslint/no-explicit-any */

beforeAll(async () => {
  await Promise.all([
    import('./chat.js'),
    import('../shared/chat/chat-members.js'),
    import('../shared/palette/quick-palette.js'),
  ]);
});

beforeEach(() => {
  vi.clearAllMocks();
  localStorage.clear();
  vi.stubGlobal('EventSource', FakeEventSource);
});

afterEach(() => {
  document.body.innerHTML = '';
  localStorage.clear();
  vi.unstubAllGlobals();
});

function createUnmountedChatPage(overrides: Record<string, unknown> = {}): any {
  const el = document.createElement('scion-page-chat') as any;
  el.initV2 = async () => {};
  el.parseV2Route = () => {};
  el.pageData = { user: { id: 'user-1', email: 'u1@test.com', name: 'Alice' } };
  el.v2AgentMembers = [
    {
      id: 'agent-1',
      kind: 'agent',
      displayName: 'Coder',
      slug: 'coder',
      projectId: 'proj-1',
      phase: 'running',
    },
    {
      id: 'agent-2',
      kind: 'agent',
      displayName: 'Reviewer',
      slug: 'reviewer',
      projectId: 'proj-1',
      phase: 'running',
    },
    {
      id: 'agent-other-proj',
      kind: 'agent',
      displayName: 'Outsider',
      slug: 'outsider',
      projectId: 'proj-2',
      phase: 'running',
    },
  ];
  el.v2HumanMembers = [{ id: 'user-1', kind: 'user', displayName: 'Alice' }];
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

describe('chat page — add participant permission and searchable agent picker flow', () => {
  it('derives v2CanAddParticipant from add_participant capability and active user participation', async () => {
    apiFetchMock.mockResolvedValueOnce(
      new Response(
        JSON.stringify({
          participants: [
            { principalKind: 'user', principalId: 'user-1' },
            { principalKind: 'agent', principalId: 'agent-1' },
          ],
          _capabilities: { actions: ['read', 'post', 'add_participant', 'remove_participant'] },
        }),
        { status: 200, headers: { 'Content-Type': 'application/json' } }
      )
    );

    const el = createUnmountedChatPage();
    await el.loadConversationParticipants(el.v2Conversation);
    expect(el.v2CanAddParticipant).toBe(true);

    // Missing add_participant capability (read-only viewer)
    apiFetchMock.mockResolvedValueOnce(
      new Response(
        JSON.stringify({
          participants: [{ principalKind: 'user', principalId: 'user-1' }],
          _capabilities: { actions: ['read'], reason: 'read_only' },
        }),
        { status: 200, headers: { 'Content-Type': 'application/json' } }
      )
    );
    await el.loadConversationParticipants(el.v2Conversation);
    expect(el.v2CanAddParticipant).toBe(false);

    // Has capability, but current user is NOT an active participant
    apiFetchMock.mockResolvedValueOnce(
      new Response(
        JSON.stringify({
          participants: [{ principalKind: 'agent', principalId: 'agent-1' }],
          _capabilities: { actions: ['read', 'post', 'add_participant', 'remove_participant'] },
        }),
        { status: 200, headers: { 'Content-Type': 'application/json' } }
      )
    );
    await el.loadConversationParticipants(el.v2Conversation);
    expect(el.v2CanAddParticipant).toBe(false);
  });

  it('opens the searchable agents-only picker with only non-participating project agents and adds the chosen agent', async () => {
    apiFetchMock.mockImplementation((url: string, init?: RequestInit) => {
      if (url === '/api/v1/conversations/conv-1' && (!init?.method || init.method === 'GET')) {
        return Promise.resolve(
          new Response(
            JSON.stringify({
              participants: [
                { principalKind: 'user', principalId: 'user-1' },
                { principalKind: 'agent', principalId: 'agent-1' },
              ],
              _capabilities: {
                actions: ['read', 'post', 'add_participant', 'remove_participant'],
              },
            }),
            { status: 200, headers: { 'Content-Type': 'application/json' } }
          )
        );
      }
      if (url === '/api/v1/conversations/conv-1/participants' && init?.method === 'POST') {
        return Promise.resolve(
          new Response(
            JSON.stringify({
              id: 'part-1',
              conversationId: 'conv-1',
              principalKind: 'agent',
              principalId: 'agent-2',
            }),
            { status: 201, headers: { 'Content-Type': 'application/json' } }
          )
        );
      }
      return Promise.resolve(new Response('{}', { status: 200 }));
    });

    const el = createUnmountedChatPage();
    document.body.appendChild(el);
    await el.updateComplete;

    await vi.waitFor(() => {
      expect(el.v2CanAddParticipant).toBe(true);
      expect(el.v2ParticipantAgentIds).toEqual(new Set(['agent-1']));
    });

    el.v2ShowOnlyParticipants = true;
    await el.updateComplete;

    const members = el.shadowRoot.querySelector('scion-chat-members') as any;
    await members.updateComplete;
    const btn = members.shadowRoot.querySelector(
      '.add-participant-footer > .add-participant-btn'
    ) as HTMLButtonElement | null;
    expect(btn).not.toBeNull();

    const loadSpy = vi.spyOn(el, 'loadConversationParticipants').mockResolvedValue(undefined);
    btn!.click();

    let palette: ScionQuickPalette | null = null;
    await vi.waitFor(() => {
      palette = el.shadowRoot.querySelector(
        '.add-participant-palette-mount scion-quick-palette'
      ) as ScionQuickPalette | null;
      expect(palette).not.toBeNull();
      expect(palette!.open).toBe(true);
      expect(palette!.groups.agents?.status).toBe('ready');
    });

    expect(palette!.label).toBe('Add participant');
    expect(Object.keys(palette!.groups)).toEqual(['agents']);
    const candidates = palette!.groups.agents?.candidates ?? [];
    // Excludes agent-1 (already a participant) and agent-other-proj (different project).
    expect(candidates.map((c) => c.target)).toEqual([
      { kind: 'agent', agentId: 'agent-2', displayName: 'Reviewer' },
    ]);

    palette!.dispatchEvent(
      new CustomEvent('palette-select', {
        detail: { target: candidates[0].target },
        bubbles: true,
        composed: true,
      })
    );

    await vi.waitFor(() => {
      expect(apiFetchMock).toHaveBeenCalledWith('/api/v1/conversations/conv-1/participants', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ principalKind: 'agent', principalId: 'agent-2' }),
        suppressAccessDeniedToast: true,
      });
    });

    await vi.waitFor(() => {
      expect(el.v2ParticipantAgentIds).toEqual(new Set(['agent-1', 'agent-2']));
    });
    expect(loadSpy).toHaveBeenCalledTimes(1);
    expect(showToastMock).not.toHaveBeenCalled();
  });

  it('shows an error toast and preserves participant set when POST fails', async () => {
    const el = createUnmountedChatPage();
    el.v2ParticipantAgentIds = new Set(['agent-1']);
    vi.spyOn(el, 'loadConversationParticipants').mockResolvedValue(undefined);
    apiFetchMock.mockResolvedValueOnce(
      new Response(JSON.stringify({ error: { message: 'cannot add participant' } }), {
        status: 403,
        headers: { 'Content-Type': 'application/json' },
      })
    );

    await el.addAgentParticipantToConversation(el.v2Conversation, 'agent-2');

    expect(showToastMock).toHaveBeenCalledWith('cannot add participant', 'danger');
    expect(el.v2ParticipantAgentIds).toEqual(new Set(['agent-1']));
  });

  it('clears picker candidates when a background participant reload fails while the picker is open', async () => {
    let failReload = false;
    apiFetchMock.mockImplementation((url: string, init?: RequestInit) => {
      if (url === '/api/v1/conversations/conv-1' && (!init?.method || init.method === 'GET')) {
        if (failReload) {
          return Promise.resolve(new Response('internal error', { status: 500 }));
        }
        return Promise.resolve(
          new Response(
            JSON.stringify({
              participants: [
                { principalKind: 'user', principalId: 'user-1' },
                { principalKind: 'agent', principalId: 'agent-1' },
              ],
              _capabilities: {
                actions: ['read', 'post', 'add_participant'],
              },
            }),
            { status: 200, headers: { 'Content-Type': 'application/json' } }
          )
        );
      }
      return Promise.resolve(new Response('{}', { status: 200 }));
    });

    const el = createUnmountedChatPage();
    document.body.appendChild(el);
    await el.updateComplete;

    await vi.waitFor(() => {
      expect(el.v2CanAddParticipant).toBe(true);
      expect(el.v2ParticipantAgentIds).toEqual(new Set(['agent-1']));
    });

    el.v2ShowOnlyParticipants = true;
    await el.updateComplete;

    const members = el.shadowRoot.querySelector('scion-chat-members') as any;
    await members.updateComplete;
    const btn = members.shadowRoot.querySelector(
      '.add-participant-footer > .add-participant-btn'
    ) as HTMLButtonElement | null;
    expect(btn).not.toBeNull();
    btn!.click();

    let palette: ScionQuickPalette | null = null;
    await vi.waitFor(() => {
      palette = el.shadowRoot.querySelector(
        '.add-participant-palette-mount scion-quick-palette'
      ) as ScionQuickPalette | null;
      expect(palette).not.toBeNull();
      expect(palette!.open).toBe(true);
      expect(palette!.groups.agents?.status).toBe('ready');
    });

    expect((palette!.groups.agents?.candidates ?? []).map((c) => c.target)).toEqual([
      { kind: 'agent', agentId: 'agent-2', displayName: 'Reviewer' },
    ]);

    // Trigger a background participant reload via chat.participant SSE event that fails.
    failReload = true;
    el.handleChatParticipant(
      new CustomEvent('chat-participant-updated', {
        detail: { data: { conversationId: 'conv-1', action: 'added' } },
      })
    );

    await vi.waitFor(() => {
      expect(el.v2ParticipantAgentIds).toBeNull();
    });
    await el.updateComplete;
    await palette!.updateComplete;

    expect(palette!.groups.agents?.candidates).toEqual([]);
  });
});
