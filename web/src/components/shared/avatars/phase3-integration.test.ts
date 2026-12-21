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

import { afterEach, describe, expect, it, vi } from 'vitest';

vi.mock('../../../client/main.js', () => ({
  navigateTo: vi.fn(),
}));

import '../chat/chat-members.js';
import {
  resolveAgentRailState,
  type ChatAgentMember,
  type ScionChatMembers,
} from '../chat/chat-members.js';
import '../chat/chat-message.js';
import type { ScionChatMessage } from '../chat/chat-message.js';
import '../agent-tree-view.js';
import type { ScionAgentTreeView } from '../agent-tree-view.js';
import '../agent-config-form.js';
import type { ScionAgentConfigForm } from '../agent-config-form.js';
import { NODE_H, NODE_W } from '../../../shared/lineage.js';
import { applyBranding } from '../../../client/branding.js';
import type { Agent, ResolvedAgentAvatar } from '../../../shared/types.js';
import type { ScionAgentAvatar } from './agent-avatar.js';

const PIP_JADE: ResolvedAgentAvatar = {
  family: 'pocket-bots',
  version: '1',
  body: 'pip',
  palette: 'jade',
};

const ROTOR_HONEY: ResolvedAgentAvatar = {
  family: 'pocket-bots',
  version: '1',
  body: 'rotor',
  palette: 'honey',
};

afterEach(() => {
  document.body.innerHTML = '';
  applyBranding(null);
  vi.useRealTimers();
  vi.restoreAllMocks();
});

describe('Phase 3: resolveAgentRailState precedence', () => {
  it('resolves error, suspended, waiting, and completed states before activity burst', () => {
    expect(resolveAgentRailState({ phase: 'error', activity: 'executing' }, true)).toBe('error');
    expect(resolveAgentRailState({ phase: 'running', activity: 'harness_error' }, true)).toBe(
      'error'
    );
    expect(resolveAgentRailState({ phase: 'suspended', activity: 'idle' }, true)).toBe('suspended');
    expect(resolveAgentRailState({ phase: 'running', activity: 'waiting_for_input' }, true)).toBe(
      'waiting'
    );
    expect(resolveAgentRailState({ phase: 'running', activity: 'blocked' }, true)).toBe('waiting');
    expect(resolveAgentRailState({ phase: 'running', activity: 'completed' }, true)).toBe('static');
    expect(resolveAgentRailState({ phase: 'stopped', activity: 'completed' }, true)).toBe('static');

    // Non-terminal states use active during burst, idle at rest
    expect(resolveAgentRailState({ phase: 'running', activity: 'executing' }, true)).toBe('active');
    expect(resolveAgentRailState({ phase: 'running', activity: 'executing' }, false)).toBe('idle');
    expect(resolveAgentRailState({ phase: 'running', activity: 'idle' }, false)).toBe('idle');
    expect(resolveAgentRailState({ phase: '', activity: '' }, false)).toBe('static');
  });
});

describe('Phase 3: chat member rail motion & overlays', () => {
  it('renders <scion-agent-avatar> for agent rows, disables legacy wobble, preserves overlays, and gates on Hub motion setting', async () => {
    vi.useFakeTimers();
    const members = document.createElement('scion-chat-members') as ScionChatMembers;
    members.humans = [{ id: 'u1', kind: 'user', displayName: 'Alice', email: 'alice@example.com' }];
    const baseAgent: ChatAgentMember = {
      id: 'a1',
      kind: 'agent',
      displayName: 'Coord',
      slug: 'coord',
      phase: 'running',
      activity: 'thinking',
      avatar: PIP_JADE,
    };
    members.agents = [baseAgent];
    members.unreadFromIds = ['a1'];
    members.typingUserIds = ['a1'];
    document.body.appendChild(members);
    await members.updateComplete;

    // Human row keeps scion-chat-avatar at 28px circle reference
    const humanAvatars = members.shadowRoot!.querySelectorAll('scion-chat-avatar');
    expect(humanAvatars).toHaveLength(1);
    expect(humanAvatars[0].getAttribute('size')).toBe('28');

    // Agent row renders scion-agent-avatar at 36px rail placement with padded viewBox, idle initially
    const avatarEl = members.shadowRoot!.querySelector<ScionAgentAvatar>('scion-agent-avatar')!;
    expect(avatarEl).not.toBeNull();
    expect(avatarEl.placement).toBe('rail');
    expect(avatarEl.size).toBe(36);
    expect(avatarEl.body).toBe('pip');
    expect(avatarEl.finish).toBe('jade');
    expect(avatarEl.state).toBe('idle');
    expect(avatarEl.animated).toBe(true);
    await avatarEl.updateComplete;
    expect(avatarEl.shadowRoot?.querySelector('svg')?.getAttribute('viewBox')).toBe(
      '-8 -8 116 116'
    );

    // Unread dot and typing overlay preserved
    const wrapper = avatarEl.closest('.avatar-wrapper')!;
    expect(wrapper.querySelector('.unread-dot')).not.toBeNull();
    expect(wrapper.querySelector('.typing-overlay')).not.toBeNull();

    // Transition thinking -> executing triggers 3s active loop WITHOUT legacy wobble class
    members.agents = [{ ...baseAgent, activity: 'executing' }];
    await members.updateComplete;
    await members.updateComplete;
    expect(wrapper.classList.contains('active')).toBe(false);
    expect(avatarEl.state).toBe('active');

    // Toggling Hub agent_avatar_motion to disabled stops motion immediately mid-burst
    applyBranding({
      name: 'Scion',
      shortName: 'Scion',
      attribution: 'shown',
      themeColor: '#3b82f6',
      agentAvatars: 'pocket-bots',
      agentAvatarMotion: 'disabled',
    });
    await members.updateComplete;
    expect(avatarEl.animated).toBe(false);

    // Re-enabling motion resumes, then 3s timeout returns to idle
    applyBranding({
      name: 'Scion',
      shortName: 'Scion',
      attribution: 'shown',
      themeColor: '#3b82f6',
      agentAvatars: 'pocket-bots',
      agentAvatarMotion: 'enabled',
    });
    await members.updateComplete;
    expect(avatarEl.animated).toBe(true);

    vi.advanceTimersByTime(3100);
    await members.updateComplete;
    expect(avatarEl.state).toBe('idle');
  });
});

describe('Phase 3: chat message static portrait', () => {
  it('renders static 35px flat avatar for agent messages and falls back to initials when absent or human', async () => {
    const msg = document.createElement('scion-chat-message') as ScionChatMessage;
    msg.messageId = 'm1';
    msg.body = 'Hello world';
    msg.sender = 'agent:coord';
    msg.senderId = 'a1';
    msg.senderName = 'Coord';
    msg.fromAgent = true;
    msg.senderIsAgent = true;
    msg.showHeader = true;
    msg.senderAvatar = ROTOR_HONEY;
    document.body.appendChild(msg);
    await msg.updateComplete;

    const av = msg.shadowRoot!.querySelector<ScionAgentAvatar>('scion-agent-avatar')!;
    expect(av).not.toBeNull();
    expect(av.placement).toBe('message');
    expect(av.size).toBe(35);
    expect(av.state).toBe('static');
    expect(av.animated).toBe(false);
    expect(av.body).toBe('rotor');
    expect(av.finish).toBe('honey');

    // Removing avatar falls back to initials
    msg.senderAvatar = undefined;
    await msg.updateComplete;
    expect(msg.shadowRoot!.querySelector('scion-agent-avatar')).toBeNull();
    expect(msg.shadowRoot!.querySelector('.avatar')).not.toBeNull();

    // Human sender never renders agent avatar even if senderAvatar were somehow set
    msg.senderIsAgent = false;
    msg.senderAvatar = ROTOR_HONEY;
    await msg.updateComplete;
    expect(msg.shadowRoot!.querySelector('scion-agent-avatar')).toBeNull();
  });
});

describe('Phase 3: graph card 224x112 rework & status pill truncation', () => {
  it('syncs lineage dimensions to 224x112 and renders inline 32px static avatar with slug and mode icon on first row', async () => {
    expect(NODE_W).toBe(224);
    expect(NODE_H).toBe(112);

    const tree = document.createElement('scion-agent-tree-view') as ScionAgentTreeView;
    const agent: Agent = {
      id: 'a-susp',
      name: 'artifact-lifecycle-worker',
      slug: 'artifact-lifecycle-worker',
      projectId: 'p1',
      template: 'coordinator',
      status: 'suspended',
      phase: 'suspended',
      activity: 'idle',
      suspendReason: 'idle',
      messageMode: 'project',
      avatar: PIP_JADE,
      deletion: { state: 'deleting', startedAt: new Date().toISOString() },
    } as Agent;
    tree.agents = [agent];
    document.body.appendChild(tree);
    await tree.updateComplete;

    const node = tree.shadowRoot!.querySelector('.node')!;
    const av = node.querySelector<ScionAgentAvatar>('scion-agent-avatar.node-avatar')!;
    expect(av).not.toBeNull();
    expect(av.placement).toBe('graph');
    expect(av.size).toBe(32);
    expect(av.state).toBe('suspended');
    expect(av.animated).toBe(false);
    const nameEl = node.querySelector(':scope > .name')!;
    const modeIconEl = node.querySelector(':scope > .mode-icon')!;
    expect(nameEl).not.toBeNull();
    expect(modeIconEl).not.toBeNull();
    expect(av.compareDocumentPosition(nameEl) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(
      nameEl.compareDocumentPosition(modeIconEl) & Node.DOCUMENT_POSITION_FOLLOWING
    ).toBeTruthy();

    // Live state pose updates with animated=false across waiting, active, error, and idle
    tree.agents = [{ ...agent, phase: 'running', activity: 'waiting_for_input' }];
    await tree.updateComplete;
    expect(
      tree.shadowRoot!.querySelector<ScionAgentAvatar>('scion-agent-avatar.node-avatar')!.state
    ).toBe('waiting');
    expect(
      tree.shadowRoot!.querySelector<ScionAgentAvatar>('scion-agent-avatar.node-avatar')!.animated
    ).toBe(false);

    tree.agents = [{ ...agent, phase: 'running', activity: 'executing' }];
    await tree.updateComplete;
    expect(
      tree.shadowRoot!.querySelector<ScionAgentAvatar>('scion-agent-avatar.node-avatar')!.state
    ).toBe('active');

    tree.agents = [agent];
    await tree.updateComplete;

    // Status badge constrains pill text with ellipsis and exposes full label
    const statusBadge = tree.shadowRoot!.querySelector('scion-status-badge')!;
    await (statusBadge as unknown as { updateComplete: Promise<boolean> }).updateComplete;
    const badgeEl = statusBadge.shadowRoot!.querySelector('.badge');
    expect(badgeEl).not.toBeNull();
    expect(badgeEl!.textContent?.toLowerCase()).toContain('suspended · idle (idle)');
  });
});

describe('Phase 3: agent create & edit avatar picker', () => {
  it('defaults to Auto (omitting avatar), previews and emits explicit (body, palette) on pick, and resets to Auto', async () => {
    const form = document.createElement('scion-agent-config-form') as ScionAgentConfigForm;
    form.mode = 'create';
    document.body.appendChild(form);
    await form.updateComplete;

    // Default Auto omits avatar in payload
    expect(form.collectTopLevel()).toEqual({});
    expect(
      form.shadowRoot!.querySelector('[data-testid="avatar-picker"] scion-agent-avatar')
    ).toBeNull();

    // Select body 'fin' and finish 'sky'
    const picker = form.shadowRoot!.querySelector('[data-testid="avatar-picker"]')!;
    const select = picker.querySelector('sl-select') as HTMLElement & { value: string };
    select.value = 'fin';
    select.dispatchEvent(new Event('sl-change', { bubbles: true, composed: true }));
    await form.updateComplete;

    const skyBtn = Array.from(
      picker.querySelectorAll<HTMLButtonElement>('.avatar-finish-btn')
    ).find((b) => b.textContent?.includes('Sky'))!;
    skyBtn.click();
    await form.updateComplete;

    const preview = picker.querySelector<ScionAgentAvatar>('scion-agent-avatar')!;
    expect(preview).not.toBeNull();
    expect(preview.body).toBe('fin');
    expect(preview.finish).toBe('sky');
    expect(preview.size).toBe(56);
    expect(preview.animated).toBe(false);
    expect(skyBtn.getAttribute('aria-pressed')).toBe('true');

    expect(form.collectTopLevel()).toEqual({
      avatar: { family: 'pocket-bots', body: 'fin', palette: 'sky' },
    });

    // Reverting to Auto omits avatar again
    select.value = '';
    select.dispatchEvent(new Event('sl-change', { bubbles: true, composed: true }));
    await form.updateComplete;
    expect(form.collectTopLevel()).toEqual({});
  });

  it('displays existing avatar in edit mode untouched and emits PATCH payload only when changed', async () => {
    const form = document.createElement('scion-agent-config-form') as ScionAgentConfigForm;
    form.mode = 'edit';
    form.editValues = { name: 'Worker', avatar: PIP_JADE };
    form.editability = {
      phase: 'running',
      fields: {
        name: { tier: 'T0', disposition: 'now' },
      },
    };
    document.body.appendChild(form);
    await form.updateComplete;

    const picker = form.shadowRoot!.querySelector('[data-testid="avatar-picker"]')!;
    const preview = picker.querySelector<ScionAgentAvatar>('scion-agent-avatar')!;
    expect(preview).not.toBeNull();
    expect(preview.body).toBe('pip');
    expect(preview.finish).toBe('jade');
    expect(form.collectTopLevel()).toEqual({});

    // Picking a different finish marks touched and emits explicit avatar payload
    const irisBtn = Array.from(
      picker.querySelectorAll<HTMLButtonElement>('.avatar-finish-btn')
    ).find((b) => b.textContent?.includes('Iris'))!;
    irisBtn.click();
    await form.updateComplete;

    expect(form.collectTopLevel()).toEqual({
      avatar: { family: 'pocket-bots', body: 'pip', palette: 'iris' },
    });
  });
});
