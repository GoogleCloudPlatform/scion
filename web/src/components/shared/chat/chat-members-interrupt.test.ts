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

const RUNNING_INTERRUPTIBLE = {
  id: 'agent-1',
  kind: 'agent' as const,
  displayName: 'Coder',
  slug: 'coder',
  phase: 'running',
  activity: 'working',
  canInterrupt: true,
};

const RUNNING_NO_PERM = {
  id: 'agent-2',
  kind: 'agent' as const,
  displayName: 'Restricted',
  slug: 'restricted',
  phase: 'running',
  activity: 'working',
  canInterrupt: false,
};

const RUNNING_UNSET = {
  id: 'agent-3',
  kind: 'agent' as const,
  displayName: 'HubView',
  slug: 'hubview',
  phase: 'running',
  activity: 'working',
};

const RUNNING_INIT = {
  id: 'agent-4',
  kind: 'agent' as const,
  displayName: 'Booting',
  slug: 'booting',
  phase: 'running',
  activity: 'initializing',
  canInterrupt: true,
};

const STOPPED_AGENT = {
  id: 'agent-5',
  kind: 'agent' as const,
  displayName: 'Stopped',
  slug: 'stopped',
  phase: 'stopped',
  activity: 'idle',
  canInterrupt: true,
};

const HUMAN = { id: 'user-2', kind: 'user' as const, displayName: 'Bob' };

function createMembers(overrides: Record<string, unknown> = {}): any {
  const el = document.createElement('scion-chat-members') as any;
  el.humans = [HUMAN];
  el.agents = [RUNNING_INTERRUPTIBLE, RUNNING_NO_PERM, RUNNING_UNSET, RUNNING_INIT, STOPPED_AGENT];
  el.currentUserId = 'user-1';
  el.isGroupConversation = false;
  el.canRemoveParticipant = false;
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

describe('members sidebar — interrupt menu action', () => {
  it('shows Interrupt only when running, not initializing, and canInterrupt is explicitly true', () => {
    const el = createMembers();

    const actions = el.memberMenuActions(RUNNING_INTERRUPTIBLE.id);
    expect(actions.map((a: { id: string }) => a.id)).toEqual(['interrupt']);
    expect(actions[0].label).toBe('Interrupt');
    expect(actions[0].icon).toBe('slash-circle');
    expect(actions[0].destructive).toBeFalsy();
    expect(actions[0].disabled).toBe(false);

    expect(el.hasMemberMenuActions(RUNNING_INTERRUPTIBLE.id)).toBe(true);
    expect(el.hasMemberMenuActions(RUNNING_NO_PERM.id)).toBe(false);
    expect(el.hasMemberMenuActions(RUNNING_UNSET.id)).toBe(false);
    expect(el.hasMemberMenuActions(RUNNING_INIT.id)).toBe(false);
    expect(el.hasMemberMenuActions(STOPPED_AGENT.id)).toBe(false);
    expect(el.hasMemberMenuActions(HUMAN.id)).toBe(false);
  });

  it('disables Interrupt while the agent ID is in interruptingAgentIds', () => {
    const el = createMembers({
      interruptingAgentIds: new Set([RUNNING_INTERRUPTIBLE.id]),
    });
    const actions = el.memberMenuActions(RUNNING_INTERRUPTIBLE.id);
    expect(actions).toHaveLength(1);
    expect(actions[0].id).toBe('interrupt');
    expect(actions[0].disabled).toBe(true);

    const events: CustomEvent[] = [];
    el.addEventListener('member-interrupt', (e: Event) => events.push(e as CustomEvent));
    el.handleInterruptAgent(RUNNING_INTERRUPTIBLE.id);
    expect(events).toHaveLength(0);
  });

  it('dispatches member-interrupt with agentId, displayName, and slug and closes menu', () => {
    const el = createMembers();
    document.body.appendChild(el);
    el.contextMenuTarget = { peerId: RUNNING_INTERRUPTIBLE.id };

    const events: CustomEvent[] = [];
    el.addEventListener('member-interrupt', (e: Event) => events.push(e as CustomEvent));

    const [action] = el.memberMenuActions(RUNNING_INTERRUPTIBLE.id);
    action.run();

    expect(el.contextMenuTarget).toBeNull();
    expect(events).toHaveLength(1);
    expect(events[0].detail).toEqual({
      agentId: RUNNING_INTERRUPTIBLE.id,
      displayName: RUNNING_INTERRUPTIBLE.displayName,
      slug: RUNNING_INTERRUPTIBLE.slug,
    });
  });

  it('orders Interrupt between Mark unread and Remove participant when all apply', () => {
    const el = createMembers({
      isGroupConversation: true,
      canRemoveParticipant: true,
      participantAgentIds: new Set([RUNNING_INTERRUPTIBLE.id]),
      dmInfoByPeerId: {
        [RUNNING_INTERRUPTIBLE.id]: {
          key: 'dm:agent:agent-1:user:user-1',
          muted: false,
          hasUnread: false,
        },
      },
    });
    const actions = el.memberMenuActions(RUNNING_INTERRUPTIBLE.id);
    expect(actions.map((a: { id: string }) => a.id)).toEqual([
      'mark-unread',
      'interrupt',
      'remove-participant',
    ]);
  });
});
