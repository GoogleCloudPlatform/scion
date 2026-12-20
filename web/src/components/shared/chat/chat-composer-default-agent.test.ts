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
 * Tests for the composer's thread-default destination chip.
 *
 * A thread's default agent may be stored as an agent ID (a DM promoted to a
 * thread stores the UUID) or as a slug. The chip must show the agent's name
 * either way, never the raw ID.
 */

import { describe, it, expect, vi, beforeAll, afterEach } from 'vitest';

/* eslint-disable @typescript-eslint/no-explicit-any */

vi.mock('../../../client/api.js', () => ({
  apiFetch: vi.fn(() => Promise.resolve(new Response('{}', { status: 200 }))),
}));
vi.mock('../../../utils/toast.js', () => ({ showToast: vi.fn() }));

import { apiFetch } from '../../../client/api.js';

const AGENT_ID = '3f2a9c1e-7b4d-4e8a-9c2f-1a2b3c4d5e6f';

const SAMPLE_AVATAR = {
  family: 'pocket-bots',
  version: 1,
  body: 'pip',
  palette: 'jade',
};

const SECOND_AVATAR = {
  family: 'pocket-bots',
  version: 1,
  body: 'rotor',
  palette: 'copper',
};

const MEMBERS = [
  { id: 'user-1', name: 'Ada', email: 'ada@example.com', kind: 'user' },
  { id: AGENT_ID, name: 'Code Reviewer', email: '', slug: 'code-reviewer', kind: 'agent' },
  { id: 'agent-2', name: 'Other Agent', email: '', slug: 'other-agent', kind: 'agent' },
];

beforeAll(async () => {
  await import('./chat-composer.js');
});

afterEach(() => {
  document.body.innerHTML = '';
  vi.clearAllMocks();
});

async function renderComposer(
  defaultAgent: string,
  members: unknown[] = MEMBERS,
  agents: unknown[] = []
): Promise<any> {
  const el = document.createElement('scion-chat-composer') as any;
  el.conversationMode = 'thread';
  el.projectId = 'proj-1';
  el.members = members;
  el.agents = agents;
  el.defaultAgent = defaultAgent;
  document.body.appendChild(el);
  await el.updateComplete;
  return el;
}

function chipName(el: any): string {
  const name = el.shadowRoot.querySelector('.destination-chip .agent-name');
  return name?.textContent?.trim() ?? '';
}

function checkedItems(el: any): string[] {
  return [...el.shadowRoot.querySelectorAll('sl-menu-item[checked]')].map((i: Element) =>
    i.getAttribute('value')
  );
}

describe('composer — thread default chip', () => {
  it('shows the agent name when the default is stored as an agent ID', async () => {
    const el = await renderComposer(AGENT_ID);
    expect(chipName(el)).toBe('Code Reviewer');
    expect(el.shadowRoot.innerHTML).not.toContain(AGENT_ID);
    expect(checkedItems(el)).toEqual(['Code Reviewer']);
  });

  it('shows the agent name when the default is stored as a slug', async () => {
    const el = await renderComposer('code-reviewer');
    expect(chipName(el)).toBe('Code Reviewer');
    expect(checkedItems(el)).toEqual(['Code Reviewer']);
  });

  it('marks the menu item checked when the default is stored as a display name', async () => {
    const el = await renderComposer('Code Reviewer');
    expect(chipName(el)).toBe('Code Reviewer');
    expect(checkedItems(el)).toEqual(['Code Reviewer']);
  });

  it("picks the slug match when the slug equals another agent's name", async () => {
    const members = [
      { id: 'agent-a', name: 'helper', email: '', slug: 'agent-a-slug', kind: 'agent' },
      { id: 'agent-b', name: 'Helper Prime', email: '', slug: 'helper', kind: 'agent' },
    ];
    const el = await renderComposer('helper', members);
    expect(chipName(el)).toBe('Helper Prime');
    expect(checkedItems(el)).toEqual(['Helper Prime']);
  });

  it('falls back to the stored value when the agent is not a member', async () => {
    const el = await renderComposer('gone-agent');
    expect(chipName(el)).toBe('gone-agent');
  });

  it('does not report a change when the current default is picked again', async () => {
    const el = await renderComposer(AGENT_ID);
    const changes: unknown[] = [];
    el.addEventListener('default-agent-change', (e: CustomEvent) => changes.push(e.detail));
    const item = document.createElement('sl-menu-item');
    item.setAttribute('value', 'Code Reviewer');
    el.handleAgentMenuSelect(new CustomEvent('sl-select', { detail: { item } }));
    expect(changes).toEqual([]);

    const other = document.createElement('sl-menu-item');
    other.setAttribute('value', 'Other Agent');
    el.handleAgentMenuSelect(new CustomEvent('sl-select', { detail: { item: other } }));
    expect(changes).toEqual([{ defaultAgent: 'Other Agent' }]);
  });

  it('clears the default agent when "No agent" is selected from the chip menu', async () => {
    const el = await renderComposer('code-reviewer');
    const changes: unknown[] = [];
    el.addEventListener('default-agent-change', (e: CustomEvent) => changes.push(e.detail));

    const clearItem = el.shadowRoot.querySelector('sl-menu-item[value="__clear__"]');
    expect(clearItem).not.toBeNull();
    el.handleAgentMenuSelect(new CustomEvent('sl-select', { detail: { item: clearItem } }));
    expect(changes).toEqual([{ defaultAgent: '' }]);
  });

  it('sends slash-prefixed text as an ordinary chat-send message with no slash autocomplete', async () => {
    const el = await renderComposer('code-reviewer');
    expect(el.shadowRoot.querySelector('scion-slash-autocomplete')).toBeNull();

    const sent: Array<{ text: string }> = [];
    el.addEventListener('chat-send', (e: CustomEvent<{ text: string }>) => {
      sent.push({ text: e.detail.text });
    });

    el.text = '/default other-agent';
    await el.updateComplete;
    el.handleSend();

    expect(sent).toEqual([{ text: '/default other-agent' }]);
  });
});

describe('composer — thread default agent avatars', () => {
  it('renders a static small <scion-agent-avatar> in the chip when the default agent has avatar data', async () => {
    const members = [
      { id: 'user-1', name: 'Ada', email: 'ada@example.com', kind: 'user' },
      {
        id: AGENT_ID,
        name: 'Code Reviewer',
        email: '',
        slug: 'code-reviewer',
        kind: 'agent',
        avatar: SAMPLE_AVATAR,
      },
      { id: 'agent-2', name: 'Other Agent', email: '', slug: 'other-agent', kind: 'agent' },
    ];
    const el = await renderComposer(AGENT_ID, members);
    const chip = el.shadowRoot.querySelector('.destination-chip');
    expect(chip).not.toBeNull();

    const avatar = chip.querySelector('scion-agent-avatar');
    expect(avatar).not.toBeNull();
    expect(avatar.getAttribute('family')).toBe('pocket-bots');
    expect(avatar.getAttribute('body')).toBe('pip');
    expect(avatar.getAttribute('finish')).toBe('jade');
    expect(avatar.getAttribute('placement')).toBe('list');
    expect(avatar.getAttribute('size')).toBe('18');
    expect(avatar.getAttribute('state')).toBe('static');
    expect(avatar.getAttribute('phase-seed')).toBe(AGENT_ID);
    expect(avatar.hasAttribute('animated')).toBe(false);
    expect(chip.querySelector('.destination-avatar-fallback')).toBeNull();
    expect(chip.textContent).not.toContain('🤖');
    expect(apiFetch).not.toHaveBeenCalled();
  });

  it('falls back to 🤖 in the chip when the default agent has no avatar data or an unsupported avatar', async () => {
    const noAvatarEl = await renderComposer('code-reviewer', MEMBERS);
    const noAvatarChip = noAvatarEl.shadowRoot.querySelector('.destination-chip');
    expect(noAvatarChip.querySelector('scion-agent-avatar')).toBeNull();
    expect(noAvatarChip.querySelector('.destination-avatar-fallback')?.textContent).toBe('🤖');

    const unsupportedMembers = [
      {
        id: AGENT_ID,
        name: 'Code Reviewer',
        email: '',
        slug: 'code-reviewer',
        kind: 'agent',
        avatar: { family: 'unknown-pack', version: 1, body: 'ghost', palette: 'jade' },
      },
    ];
    const unsupportedEl = await renderComposer('code-reviewer', unsupportedMembers);
    const unsupportedChip = unsupportedEl.shadowRoot.querySelector('.destination-chip');
    expect(unsupportedChip.querySelector('scion-agent-avatar')).toBeNull();
    expect(unsupportedChip.querySelector('.destination-avatar-fallback')?.textContent).toBe('🤖');

    const missingEl = await renderComposer('gone-agent', MEMBERS);
    const missingChip = missingEl.shadowRoot.querySelector('.destination-chip');
    expect(missingChip.querySelector('scion-agent-avatar')).toBeNull();
    expect(missingChip.querySelector('.destination-avatar-fallback')?.textContent).toBe('🤖');
  });

  it('reuses avatar metadata from the agents prop when members omit avatar without extra fetches', async () => {
    const agents = [
      {
        id: AGENT_ID,
        name: 'Code Reviewer',
        slug: 'code-reviewer',
        projectId: 'proj-1',
        template: '',
        phase: 'running',
        avatar: SAMPLE_AVATAR,
      },
    ];
    const el = await renderComposer('code-reviewer', MEMBERS, agents);
    const chipAvatar = el.shadowRoot.querySelector('.destination-chip scion-agent-avatar');
    expect(chipAvatar).not.toBeNull();
    expect(chipAvatar.getAttribute('body')).toBe('pip');
    expect(chipAvatar.getAttribute('finish')).toBe('jade');
    expect(apiFetch).not.toHaveBeenCalled();
  });

  it('renders <scion-agent-avatar slot="prefix"> for agents with avatars, 🤖 fallback when absent, and preserves No agent icon', async () => {
    const members = [
      { id: 'user-1', name: 'Ada', email: 'ada@example.com', kind: 'user' },
      {
        id: AGENT_ID,
        name: 'Code Reviewer',
        email: '',
        slug: 'code-reviewer',
        kind: 'agent',
        avatar: SAMPLE_AVATAR,
      },
      {
        id: 'agent-2',
        name: 'No Avatar Agent',
        email: '',
        slug: 'no-avatar-agent',
        kind: 'agent',
      },
      {
        id: 'agent-3',
        name: 'Rotor Agent',
        email: '',
        slug: 'rotor-agent',
        kind: 'agent',
        avatar: SECOND_AVATAR,
      },
      {
        id: 'agent-4',
        name: 'Unsupported Avatar Agent',
        email: '',
        slug: 'unsupported-agent',
        kind: 'agent',
        avatar: { family: 'pocket-bots', version: 1, body: 'not-a-real-body', palette: 'sky' },
      },
    ];
    const el = await renderComposer(AGENT_ID, members);

    const reviewerItem = el.shadowRoot.querySelector('sl-menu-item[value="Code Reviewer"]');
    expect(reviewerItem).not.toBeNull();
    const reviewerAvatar = reviewerItem.querySelector('scion-agent-avatar[slot="prefix"]');
    expect(reviewerAvatar).not.toBeNull();
    expect(reviewerAvatar.getAttribute('family')).toBe('pocket-bots');
    expect(reviewerAvatar.getAttribute('body')).toBe('pip');
    expect(reviewerAvatar.getAttribute('finish')).toBe('jade');
    expect(reviewerAvatar.getAttribute('placement')).toBe('list');
    expect(reviewerAvatar.getAttribute('size')).toBe('18');
    expect(reviewerAvatar.getAttribute('state')).toBe('static');
    expect(reviewerAvatar.getAttribute('phase-seed')).toBe(AGENT_ID);
    expect(reviewerItem.querySelector('.agent-menu-avatar-fallback')).toBeNull();

    const rotorItem = el.shadowRoot.querySelector('sl-menu-item[value="Rotor Agent"]');
    const rotorAvatar = rotorItem.querySelector('scion-agent-avatar[slot="prefix"]');
    expect(rotorAvatar).not.toBeNull();
    expect(rotorAvatar.getAttribute('body')).toBe('rotor');
    expect(rotorAvatar.getAttribute('finish')).toBe('copper');

    const noAvatarItem = el.shadowRoot.querySelector('sl-menu-item[value="No Avatar Agent"]');
    expect(noAvatarItem.querySelector('scion-agent-avatar')).toBeNull();
    const noAvatarFallback = noAvatarItem.querySelector('span[slot="prefix"]');
    expect(noAvatarFallback?.textContent).toBe('🤖');

    const unsupportedItem = el.shadowRoot.querySelector(
      'sl-menu-item[value="Unsupported Avatar Agent"]'
    );
    expect(unsupportedItem.querySelector('scion-agent-avatar')).toBeNull();
    expect(unsupportedItem.querySelector('span[slot="prefix"]')?.textContent).toBe('🤖');

    const clearItem = el.shadowRoot.querySelector('sl-menu-item[value="__clear__"]');
    expect(clearItem).not.toBeNull();
    expect(clearItem.querySelector('scion-agent-avatar')).toBeNull();
    const clearIcon = clearItem.querySelector('sl-icon[slot="prefix"]');
    expect(clearIcon?.getAttribute('name')).toBe('x-circle');
    expect(clearItem.textContent?.trim()).toBe('No agent');
    expect(apiFetch).not.toHaveBeenCalled();
  });
});
