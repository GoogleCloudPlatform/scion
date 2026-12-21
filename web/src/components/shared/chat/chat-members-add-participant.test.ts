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

async function mountMembers(overrides: Record<string, unknown> = {}): Promise<any> {
  const el = document.createElement('scion-chat-members') as any;
  el.humans = [HUMAN];
  el.agents = [AGENT_IN, AGENT_OUT];
  el.currentUserId = 'user-1';
  el.showOnlyParticipants = true;
  el.isGroupConversation = true;
  el.canAddParticipant = true;
  el.participantAgentIds = new Set([AGENT_IN.id]);
  el.dmInfoByPeerId = {};
  Object.assign(el, overrides);
  document.body.appendChild(el);
  await el.updateComplete;
  return el;
}

function addButton(el: any): HTMLButtonElement | null {
  return el.shadowRoot?.querySelector('.add-participant-footer > .add-participant-btn') ?? null;
}

beforeAll(async () => {
  await import('./chat-members.js');
});

afterEach(() => {
  vi.clearAllMocks();
  document.body.innerHTML = '';
});

describe('members sidebar — "+ Add participant" footer action', () => {
  it('renders at the bottom of the rail in participants-only mode when viewer may add participants', async () => {
    const el = await mountMembers();
    const btn = addButton(el);

    expect(btn).not.toBeNull();
    expect(btn?.getAttribute('type')).toBe('button');
    expect(btn?.getAttribute('aria-label')).toBe('Add participant');
    expect(btn?.getAttribute('aria-haspopup')).toBe('dialog');
    expect(btn?.querySelector('sl-icon')?.getAttribute('name')).toBe('plus-lg');
    expect(btn?.querySelector('.add-participant-label')?.textContent?.trim()).toBe(
      'Add participant'
    );
  });

  it('still renders when participants-only mode has zero participating agents', async () => {
    const el = await mountMembers({ participantAgentIds: new Set() });
    expect(addButton(el)).not.toBeNull();
  });

  it('hides when showOnlyParticipants is false', async () => {
    const el = await mountMembers({ showOnlyParticipants: false });
    expect(addButton(el)).toBeNull();
  });

  it('hides when canAddParticipant is false', async () => {
    const el = await mountMembers({ canAddParticipant: false });
    expect(addButton(el)).toBeNull();
  });

  it('hides in DM or no-conversation views (isGroupConversation is false)', async () => {
    const el = await mountMembers({ isGroupConversation: false });
    expect(addButton(el)).toBeNull();
  });

  it('hides when participantAgentIds is null (loading / error fail-open)', async () => {
    const el = await mountMembers({ participantAgentIds: null });
    expect(addButton(el)).toBeNull();
  });

  it('focuses the button and dispatches member-add-participant-request on click', async () => {
    const el = await mountMembers();
    const btn = addButton(el)!;
    const order: string[] = [];
    let received: CustomEvent | undefined;

    vi.spyOn(btn, 'focus').mockImplementation((opts?: FocusOptions) => {
      order.push(`focus:${JSON.stringify(opts)}`);
    });
    el.addEventListener('member-add-participant-request', (e: Event) => {
      order.push('dispatch');
      received = e as CustomEvent;
    });

    btn.click();

    expect(order).toEqual(['focus:{"preventScroll":true}', 'dispatch']);
    expect(received?.bubbles).toBe(true);
    expect(received?.composed).toBe(true);
  });
});
