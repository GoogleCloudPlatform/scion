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
 * Component tests for the "Show only participants" toggle in <scion-chat-members>.
 */

import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest';

vi.mock('../../../client/main.js', () => import('../../../client/__fixtures__/main-stub.js'));

import './chat-members.js';
import type { ScionChatMembers, ChatAgentMember, ChatHumanMember } from './chat-members.js';
import {
  legacyParticipantsFilterStorageKey,
  membersPrefStorageKey,
  saveChatMembersPref,
} from '../../../client/chat-members-pref.js';

function human(id: string, displayName: string): ChatHumanMember {
  return { id, kind: 'user', displayName };
}

function agent(id: string, displayName: string, lastActivityEvent?: string): ChatAgentMember {
  return {
    id,
    kind: 'agent',
    displayName,
    slug: displayName.toLowerCase(),
    phase: 'running',
    ...(lastActivityEvent ? { lastActivityEvent } : {}),
  };
}

async function mount(
  opts: {
    currentUserId?: string;
    showOnlyParticipants?: boolean;
    participantAgentIds?: ReadonlySet<string> | null;
    defaultAgentSlug?: string;
    agents?: ChatAgentMember[];
  } = {}
): Promise<ScionChatMembers> {
  const el = document.createElement('scion-chat-members') as ScionChatMembers;
  el.currentUserId = opts.currentUserId ?? 'me';
  el.humans = [human('u1', 'Ada'), human('u2', 'Grace')];
  el.agents = opts.agents ?? [
    agent('a1', 'Coder', '2026-01-01T00:00:00Z'),
    agent('a2', 'Reviewer', '2026-01-03T00:00:00Z'),
    agent('a3', 'Tester', '2026-01-02T00:00:00Z'),
  ];
  if (opts.showOnlyParticipants !== undefined) el.showOnlyParticipants = opts.showOnlyParticipants;
  if (opts.participantAgentIds !== undefined) el.participantAgentIds = opts.participantAgentIds;
  if (opts.defaultAgentSlug !== undefined) el.defaultAgentSlug = opts.defaultAgentSlug;
  document.body.appendChild(el);
  await el.updateComplete;
  return el;
}

function renderedNames(el: ScionChatMembers): string[] {
  return Array.from(el.shadowRoot?.querySelectorAll('.member-name') ?? []).map(
    (n) => n.textContent?.trim() ?? ''
  );
}

function sectionText(el: ScionChatMembers, section: 'people' | 'agents'): string {
  return (
    el.shadowRoot
      ?.querySelector(`.section-toggle[data-section="${section}"]`)
      ?.textContent?.trim() ?? ''
  );
}

function selectMenuItem(el: ScionChatMembers, value: string): void {
  const menu = el.shadowRoot?.querySelector('sl-menu');
  const item = el.shadowRoot?.querySelector<HTMLElement>(`sl-menu-item[value="${value}"]`);
  if (!menu || !item) throw new Error(`missing menu or item "${value}"`);
  menu.dispatchEvent(new CustomEvent('sl-select', { detail: { item }, bubbles: true }));
}

describe('scion-chat-members "Show only participants" toggle', () => {
  beforeEach(() => {
    localStorage.clear();
  });

  afterEach(() => {
    vi.restoreAllMocks();
    document.body.innerHTML = '';
    localStorage.clear();
  });

  it('renders the checkbox item in the sort menu consistent with neighbor items, unchecked by default', async () => {
    const el = await mount();
    const alphaItem = el.shadowRoot?.querySelector('sl-menu-item[value="alpha"]');
    const activityItem = el.shadowRoot?.querySelector('sl-menu-item[value="activity"]');
    const participantsItem = el.shadowRoot?.querySelector(
      'sl-menu-item[value="participants-only"]'
    );

    expect(alphaItem?.getAttribute('type')).toBe('checkbox');
    expect(activityItem?.getAttribute('type')).toBe('checkbox');
    expect(participantsItem).not.toBeNull();
    expect(participantsItem?.getAttribute('type')).toBe('checkbox');
    expect(participantsItem?.textContent?.trim()).toBe('Show only participants');
    expect(participantsItem?.hasAttribute('checked')).toBe(false);
    expect(el.showOnlyParticipants).toBe(false);
  });

  it('toggles checked state and emits participants-filter-change on selection', async () => {
    const el = await mount();
    const events: boolean[] = [];
    el.addEventListener('participants-filter-change', (e: Event) => {
      events.push(
        (e as CustomEvent<{ showOnlyParticipants: boolean }>).detail.showOnlyParticipants
      );
    });

    selectMenuItem(el, 'participants-only');
    await el.updateComplete;
    expect(el.showOnlyParticipants).toBe(true);
    expect(
      el.shadowRoot
        ?.querySelector('sl-menu-item[value="participants-only"]')
        ?.hasAttribute('checked')
    ).toBe(true);

    selectMenuItem(el, 'participants-only');
    await el.updateComplete;
    expect(el.showOnlyParticipants).toBe(false);
    expect(
      el.shadowRoot
        ?.querySelector('sl-menu-item[value="participants-only"]')
        ?.hasAttribute('checked')
    ).toBe(false);
    expect(events).toEqual([true, false]);
  });

  it('shows all agents and humans when toggle is off even if participantAgentIds is set', async () => {
    const el = await mount({
      showOnlyParticipants: false,
      participantAgentIds: new Set(['a2']),
    });
    expect(sectionText(el, 'people')).toContain('People — 2');
    expect(sectionText(el, 'agents')).toContain('Agents — 3');
    expect(renderedNames(el)).toEqual(['Ada', 'Grace', 'Coder', 'Reviewer', 'Tester']);
  });

  it('filters only agents to participantAgentIds when toggle is on, leaving humans unchanged', async () => {
    const el = await mount({
      showOnlyParticipants: true,
      participantAgentIds: new Set(['a2']),
    });
    expect(sectionText(el, 'people')).toContain('People — 2');
    expect(sectionText(el, 'agents')).toContain('Agents — 1');
    expect(renderedNames(el)).toEqual(['Ada', 'Grace', 'Reviewer']);
  });

  it('fails open to showing all agents when toggle is on and participantAgentIds is null (loading/error)', async () => {
    const el = await mount({
      showOnlyParticipants: true,
      participantAgentIds: null,
    });
    expect(sectionText(el, 'agents')).toContain('Agents — 3');
    expect(renderedNames(el)).toEqual(['Ada', 'Grace', 'Coder', 'Reviewer', 'Tester']);
  });

  it('shows empty state for agents when toggle is on and participant set is empty while keeping humans visible', async () => {
    const el = await mount({
      showOnlyParticipants: true,
      participantAgentIds: new Set(),
    });
    expect(sectionText(el, 'people')).toContain('People — 2');
    expect(sectionText(el, 'agents')).toContain('Agents — 0');
    expect(renderedNames(el)).toEqual(['Ada', 'Grace']);
    expect(el.shadowRoot?.querySelector('.empty-note')?.textContent?.trim()).toBe(
      'No participant agents'
    );
  });

  it('omits Thread default subheading when default agent is filtered out, and keeps it when included', async () => {
    const el = await mount({
      showOnlyParticipants: true,
      participantAgentIds: new Set(['a2']),
      defaultAgentSlug: 'coder',
    });
    expect(el.shadowRoot?.querySelector('.agent-subsection-label')).toBeNull();
    expect(renderedNames(el)).toEqual(['Ada', 'Grace', 'Reviewer']);

    el.participantAgentIds = new Set(['a1', 'a2']);
    await el.updateComplete;
    expect(el.shadowRoot?.querySelector('.agent-subsection-label')?.textContent?.trim()).toBe(
      'Thread default'
    );
    expect(renderedNames(el)).toEqual(['Ada', 'Grace', 'Coder', 'Reviewer']);
  });

  it('persists sort order per user across remounts and preserves showOnlyParticipants in the same entry', async () => {
    saveChatMembersPref('me', { showOnlyParticipants: true });
    const legacyKey = legacyParticipantsFilterStorageKey('me')!;
    const prefKey = membersPrefStorageKey('me')!;
    localStorage.setItem(legacyKey, JSON.stringify(['project:p1:topic:general']));

    const first = await mount();
    expect(renderedNames(first)).toEqual(['Ada', 'Grace', 'Coder', 'Reviewer', 'Tester']);

    selectMenuItem(first, 'activity');
    await first.updateComplete;
    expect(renderedNames(first)).toEqual(['Ada', 'Grace', 'Reviewer', 'Tester', 'Coder']);
    expect(JSON.parse(localStorage.getItem(prefKey) ?? '{}')).toEqual({
      sort: 'activity',
      showOnlyParticipants: true,
    });
    // First write drops the old per-conversation key.
    expect(localStorage.getItem(legacyKey)).toBeNull();

    // Remounting restores 'activity' sort order.
    document.body.innerHTML = '';
    const reloaded = await mount();
    expect(
      reloaded.shadowRoot?.querySelector('sl-menu-item[value="activity"]')?.hasAttribute('checked')
    ).toBe(true);
    expect(renderedNames(reloaded)).toEqual(['Ada', 'Grace', 'Reviewer', 'Tester', 'Coder']);

    // Another user in the same browser gets the default alphabetical sort.
    reloaded.currentUserId = 'other';
    await reloaded.updateComplete;
    expect(
      reloaded.shadowRoot?.querySelector('sl-menu-item[value="alpha"]')?.hasAttribute('checked')
    ).toBe(true);
    expect(renderedNames(reloaded)).toEqual(['Ada', 'Grace', 'Coder', 'Reviewer', 'Tester']);
  });

  it('falls back to alphabetical sort when stored preference is corrupt', async () => {
    localStorage.setItem(membersPrefStorageKey('me')!, '{not json');
    const el = await mount();
    expect(
      el.shadowRoot?.querySelector('sl-menu-item[value="alpha"]')?.hasAttribute('checked')
    ).toBe(true);
    expect(renderedNames(el)).toEqual(['Ada', 'Grace', 'Coder', 'Reviewer', 'Tester']);
  });
});
