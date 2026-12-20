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

import { describe, it, expect, vi, beforeAll, afterEach } from 'vitest';

vi.mock('../../../client/main.js', () => import('../../../client/__fixtures__/main-stub.js'));
vi.mock('../../../client/api.js', () => ({
  apiFetch: vi.fn(() => Promise.resolve(new Response('{}', { status: 200 }))),
}));

/* eslint-disable @typescript-eslint/no-explicit-any */

const AGENT_IN = { id: 'agent-1', kind: 'agent' as const, displayName: 'Coder', slug: 'coder' };
const AGENT_OUT = {
  id: 'agent-2',
  kind: 'agent' as const,
  displayName: 'Reviewer',
  slug: 'reviewer',
};
const HUMAN = { id: 'user-2', kind: 'user' as const, displayName: 'Bob' };

function createMembers(overrides: Record<string, unknown> = {}): any {
  const el = document.createElement('scion-chat-members') as any;
  el.humans = [HUMAN];
  el.agents = [AGENT_IN, AGENT_OUT];
  el.currentUserId = 'user-1';
  el.isGroupConversation = true;
  el.canRemoveParticipant = true;
  el.participantAgentIds = new Set([AGENT_IN.id]);
  el.dmInfoByPeerId = {};
  Object.assign(el, overrides);
  return el;
}

beforeAll(async () => {
  await import('./chat-members.js');
});

afterEach(() => {
  vi.clearAllMocks();
  document.body.innerHTML = '';
});

describe('members sidebar — remove participant menu action', () => {
  it('shows "Remove participant" for a participating agent in a group conversation when allowed', () => {
    const el = createMembers();
    const actions = el.memberMenuActions(AGENT_IN.id);
    expect(actions.map((a: { id: string }) => a.id)).toEqual(['remove-participant']);
    expect(actions[0].label).toBe('Remove participant');
    expect(actions[0].icon).toBe('person-x');
    expect(actions[0].destructive).toBe(true);
  });

  it('shows both "Mark unread" and "Remove participant" when both apply', () => {
    const el = createMembers({
      dmInfoByPeerId: {
        [AGENT_IN.id]: { key: 'dm:agent:agent-1:user:user-1', muted: false, hasUnread: false },
      },
    });
    const actions = el.memberMenuActions(AGENT_IN.id);
    expect(actions.map((a: { id: string }) => a.id)).toEqual(['mark-unread', 'remove-participant']);
  });

  it('hides "Remove participant" for non-participating agents', () => {
    const el = createMembers();
    expect(el.memberMenuActions(AGENT_OUT.id)).toEqual([]);
  });

  it('hides "Remove participant" when participantAgentIds is null', () => {
    const el = createMembers({ participantAgentIds: null });
    expect(el.memberMenuActions(AGENT_IN.id)).toEqual([]);
  });

  it('hides "Remove participant" for humans even in a group conversation', () => {
    const el = createMembers({ participantAgentIds: new Set([AGENT_IN.id, HUMAN.id]) });
    expect(el.memberMenuActions(HUMAN.id)).toEqual([]);
  });

  it('hides "Remove participant" in DM or no-conversation views', () => {
    const el = createMembers({ isGroupConversation: false });
    expect(el.memberMenuActions(AGENT_IN.id)).toEqual([]);
  });

  it('hides "Remove participant" when canRemoveParticipant is false', () => {
    const el = createMembers({ canRemoveParticipant: false });
    expect(el.memberMenuActions(AGENT_IN.id)).toEqual([]);
  });

  it('opens the context menu on right-click even when Mark unread is unavailable', async () => {
    const el = createMembers();
    document.body.appendChild(el);
    await el.updateComplete;

    const evt = new MouseEvent('contextmenu', {
      bubbles: true,
      cancelable: true,
      clientX: 120,
      clientY: 80,
    });
    el.handleContextMenu(evt, AGENT_IN.id);
    await el.updateComplete;

    expect(evt.defaultPrevented).toBe(true);
    expect(el.contextMenuTarget).toEqual({ peerId: AGENT_IN.id });
  });

  it('dispatches member-remove-participant with agent metadata when selected', () => {
    const el = createMembers();
    const listener = vi.fn();
    el.addEventListener('member-remove-participant', listener);

    const actions = el.memberMenuActions(AGENT_IN.id);
    actions[0].run();

    expect(listener).toHaveBeenCalledTimes(1);
    expect((listener.mock.calls[0]?.[0] as CustomEvent).detail).toEqual({
      agentId: AGENT_IN.id,
      displayName: AGENT_IN.displayName,
      slug: AGENT_IN.slug,
    });
  });
});
