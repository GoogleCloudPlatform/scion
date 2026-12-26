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
 * Tests for the <scion-chat-members> status badge and wobble animation.
 *
 * An agent avatar wobbles for 3s whenever the agent moves into a non-terminal
 * state; moving into a terminal state (blocked, completed, stopped, ...) stops
 * the wobble instead, because the agent has just gone quiet.
 *
 * The wobble state lives in a `@state()` Set, which Lit compares by reference —
 * so it must be replaced, never mutated in place, or no re-render is scheduled
 * and the wobble is invisible.
 */

import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest';

// chat-members imports navigateTo from the app entry. Loading the real
// main.ts registers every Shoelace component and runs the app bootstrap,
// so happy-dom tries to fetch icons from localhost:3000 and logs
// ECONNREFUSED on stderr. These tests only need a stub; it matches the
// one in pages/chat.test.ts.
vi.mock('../../../client/main.js', () => import('../../../client/__fixtures__/main-stub.js'));

// The real tooltip renders the markup test's message. It is defined before
// any member renders: a row first rendered while sl-tooltip is undefined
// fails to upgrade once it is defined.
import '@shoelace-style/shoelace/dist/components/tooltip/tooltip.js';
import './chat-members.js';
import type {
  ScionChatMembers,
  ChatAgentMember,
  ChatHumanMember,
  MemberClickDetail,
} from './chat-members.js';
import type { ScionAgentAvatar } from '../avatars/agent-avatar.js';

function agent(overrides: Partial<ChatAgentMember> = {}): ChatAgentMember {
  return {
    id: 'agent-1',
    kind: 'agent',
    displayName: 'Coder',
    slug: 'coder',
    phase: 'running',
    activity: 'working',
    ...overrides,
  };
}

async function mount(agents: ChatAgentMember[]): Promise<ScionChatMembers> {
  const el = document.createElement('scion-chat-members') as ScionChatMembers;
  el.agents = agents;
  document.body.appendChild(el);
  await el.updateComplete;
  return el;
}

/** Does the agent row's avatar carry the wobble class? */
function isWobbling(el: ScionChatMembers): boolean {
  return !!el.shadowRoot?.querySelector('.avatar-wrapper.active');
}

/** The status shown on the agent's badge. */
function badgeStatus(el: ScionChatMembers): string | null {
  return el.shadowRoot?.querySelector('scion-status-badge')?.getAttribute('status') ?? null;
}

describe('scion-chat-members status badge', () => {
  afterEach(() => {
    document.body.innerHTML = '';
  });

  it('shows the fine-grained activity while the agent is running', async () => {
    const el = await mount([agent({ phase: 'running', activity: 'thinking' })]);
    expect(badgeStatus(el)).toBe('thinking');
  });

  it('shows the phase when the agent is not running', async () => {
    const el = await mount([agent({ phase: 'provisioning', activity: 'working' })]);
    expect(badgeStatus(el)).toBe('provisioning');
  });

  it('falls back to the phase for an unrecognised activity', async () => {
    const el = await mount([agent({ phase: 'running', activity: 'napping' })]);
    expect(badgeStatus(el)).toBe('running');
  });
});

describe('scion-chat-members agent tooltip', () => {
  afterEach(() => {
    document.body.innerHTML = '';
  });

  /** The content bound onto the agent row's tooltip. */
  function tooltipContent(el: ScionChatMembers): string {
    const tip = el.shadowRoot?.querySelector('sl-tooltip') as { content?: string } | null;
    return tip?.content ?? '';
  }

  it('shows the status detail message, not the bare activity word', async () => {
    const el = await mount([
      agent({ activity: 'blocked', detailMessage: 'Waiting for user decision on c34' }),
    ]);
    expect(tooltipContent(el)).toContain('Waiting for user decision on c34');
    expect(tooltipContent(el).split('\n')[0]).toBe('Waiting for user decision on c34');
  });

  it('renders a detail message holding markup as text, not HTML', async () => {
    // The detail message is free text the agent reports, so it must render
    // as text whatever it holds.
    const message = '<img src=x onerror="window.__pwned=1"><b>bold</b>';
    const el = await mount([agent({ detailMessage: message })]);
    expect(tooltipContent(el)).toBe(message);

    const tip = el.shadowRoot?.querySelector('sl-tooltip') as
      | (HTMLElement & { updateComplete: Promise<unknown> })
      | null;
    await tip?.updateComplete;
    const body = tip?.shadowRoot?.querySelector('[part~="body"]');
    expect(body?.textContent).toContain(message);
    expect(body?.querySelector('img, b')).toBeNull();
    expect(el.shadowRoot?.querySelector('img, b')).toBeNull();
    expect((window as unknown as { __pwned?: number }).__pwned).toBeUndefined();
  });

  it('falls back to the activity when no detail message was reported', async () => {
    const el = await mount([agent({ activity: 'thinking' })]);
    expect(tooltipContent(el)).toBe('thinking');
  });

  it('falls back to the display label, not the raw state name (ptone/scion#1571)', async () => {
    const blocked = await mount([agent({ activity: 'blocked' })]);
    expect(tooltipContent(blocked).split('\n')[0]).toBe('waiting on others');
    expect(tooltipContent(blocked)).toContain('expecting to hear back');
    document.body.innerHTML = '';
    const waiting = await mount([agent({ activity: 'waiting_for_input' })]);
    expect(tooltipContent(waiting)).toBe('waiting on parent');
    document.body.innerHTML = '';
    // Matched case-insensitively, like resolveAgentStatus (the badge's status source).
    const upper = await mount([agent({ activity: 'BLOCKED' as never })]);
    expect(tooltipContent(upper).split('\n')[0]).toBe('waiting on others');
    expect(tooltipContent(upper)).toContain('expecting to hear back');
  });

  it('shows the last activity event as the updated time', async () => {
    const tenMinAgo = new Date(Date.now() - 10 * 60_000).toISOString();
    const el = await mount([
      agent({ detailMessage: 'Running tests', lastActivityEvent: tenMinAgo, lastSeen: '' }),
    ]);
    expect(tooltipContent(el)).toBe('Running tests\nUpdated: 10m ago');
  });

  it('ignores the heartbeat time — only the activity event drives "Updated"', async () => {
    const el = await mount([
      agent({ detailMessage: 'Running tests', lastSeen: new Date().toISOString() }),
    ]);
    expect(tooltipContent(el)).toBe('Running tests');
  });

  it('shows suspended · <activity> for retained suspend activities and plain phase otherwise', async () => {
    const suspDone = await mount([agent({ phase: 'suspended', activity: 'completed' })]);
    expect(tooltipContent(suspDone)).toBe('suspended · completed');
    expect(badgeStatus(suspDone)).toBe('suspended');
    document.body.innerHTML = '';

    const suspIdle = await mount([agent({ phase: 'suspended', activity: 'idle' })]);
    expect(tooltipContent(suspIdle)).toBe('suspended · idle');
    document.body.innerHTML = '';

    const suspHarnessErr = await mount([agent({ phase: 'suspended', activity: 'harness_error' })]);
    expect(tooltipContent(suspHarnessErr)).toBe('suspended · harness error');
    expect(badgeStatus(suspHarnessErr)).toBe('suspended');
    document.body.innerHTML = '';

    const suspStaleBlocked = await mount([agent({ phase: 'suspended', activity: 'blocked' })]);
    expect(tooltipContent(suspStaleBlocked)).toBe('suspended');
    document.body.innerHTML = '';

    const stoppedStaleWork = await mount([agent({ phase: 'stopped', activity: 'working' })]);
    expect(tooltipContent(stoppedStaleWork)).toBe('stopped');
    document.body.innerHTML = '';

    const stoppedCrashed = await mount([agent({ phase: 'stopped', activity: 'crashed' as never })]);
    expect(tooltipContent(stoppedCrashed)).toBe('crashed');
    document.body.innerHTML = '';

    const stoppedLimits = await mount([agent({ phase: 'stopped', activity: 'limits_exceeded' })]);
    expect(tooltipContent(stoppedLimits)).toBe('limits exceeded');
  });
});

describe('scion-chat-members idle and suspend reason (ptone/scion#7826)', () => {
  afterEach(() => {
    document.body.innerHTML = '';
  });

  function tooltipContent(el: ScionChatMembers): string {
    const tip = el.shadowRoot?.querySelector('sl-tooltip') as { content?: string } | null;
    return tip?.content ?? '';
  }

  function badgeLabel(el: ScionChatMembers): string | null {
    return el.shadowRoot?.querySelector('scion-status-badge')?.getAttribute('label') ?? null;
  }

  it('shows a running idle agent with the idle badge', async () => {
    const el = await mount([agent({ phase: 'running', activity: 'idle' })]);
    expect(badgeStatus(el)).toBe('idle');
    expect(tooltipContent(el).split('\n')[0]).toBe('idle');
    expect(tooltipContent(el)).toContain('Done with any known work.');
  });

  it('labels a suspended agent like the agent list, with the reason explained', async () => {
    const el = await mount([
      agent({ phase: 'suspended', activity: 'completed', suspendReason: 'idle' }),
    ]);
    expect(badgeStatus(el)).toBe('suspended');
    expect(badgeLabel(el)).toBe('suspended · completed (idle)');
    const lines = tooltipContent(el).split('\n');
    expect(lines[0]).toBe('suspended · completed (idle)');
    expect(lines[1]).toMatch(/idle/);
    document.body.innerHTML = '';

    const user = await mount([agent({ phase: 'suspended', activity: '', suspendReason: 'user' })]);
    expect(badgeLabel(user)).toBe('suspended (user)');
    document.body.innerHTML = '';

    const budget = await mount([
      agent({ phase: 'suspended', activity: '', suspendReason: 'budget_exhausted' }),
    ]);
    expect(badgeLabel(budget)).toBe('suspended (token budget exhausted)');
    expect(tooltipContent(budget)).toMatch(/token budget/i);
  });

  it('ignores a stale reason once the agent runs again', async () => {
    const el = await mount([
      agent({ phase: 'running', activity: 'working', suspendReason: 'idle' }),
    ]);
    expect(badgeStatus(el)).toBe('working');
    expect(badgeLabel(el)).toBe('');
    expect(tooltipContent(el)).toBe('working');
  });
});

describe('scion-chat-members thread default', () => {
  afterEach(() => {
    document.body.innerHTML = '';
  });

  /** Display names of the agent rows in DOM order. */
  function rowNames(el: ScionChatMembers): string[] {
    return [...(el.shadowRoot?.querySelectorAll('.member-item .member-name') ?? [])].map(
      (n) => n.textContent?.trim() ?? ''
    );
  }

  function subheading(el: ScionChatMembers): Element | null {
    return el.shadowRoot?.querySelector('.agent-subsection-label') ?? null;
  }

  function divider(el: ScionChatMembers): Element | null {
    return el.shadowRoot?.querySelector('.agent-default-divider') ?? null;
  }

  it('pins the default agent first under a sub-heading, then a divider, then the rest', async () => {
    const el = await mount([
      agent({ id: 'agent-2', displayName: 'Reviewer', slug: 'reviewer' }),
      agent({ id: 'agent-1', displayName: 'Coder', slug: 'coder' }),
    ]);
    el.defaultAgentSlug = 'reviewer';
    await el.updateComplete;

    expect(subheading(el)?.textContent?.trim()).toBe('Thread default');
    expect(divider(el)).not.toBeNull();
    expect(rowNames(el)).toEqual(['Reviewer', 'Coder']);
    expect(el.shadowRoot?.querySelector('.default-agent-label')).toBeNull();
  });

  it('renders no sub-heading and no divider when there is no default agent', async () => {
    const el = await mount([
      agent({ id: 'agent-1', displayName: 'Coder', slug: 'coder' }),
      agent({ id: 'agent-2', displayName: 'Reviewer', slug: 'reviewer' }),
    ]);
    await el.updateComplete;

    expect(subheading(el)).toBeNull();
    expect(divider(el)).toBeNull();
  });

  it('renders no sub-heading and no divider when the default agent is not a member', async () => {
    const el = await mount([
      agent({ id: 'agent-1', displayName: 'Coder', slug: 'coder' }),
      agent({ id: 'agent-2', displayName: 'Reviewer', slug: 'reviewer' }),
    ]);
    el.defaultAgentSlug = 'planner';
    await el.updateComplete;

    expect(subheading(el)).toBeNull();
    expect(divider(el)).toBeNull();
    expect(rowNames(el)).toEqual(['Coder', 'Reviewer']);
  });

  it('shows the sub-heading with no divider when the default is the only agent', async () => {
    const el = await mount([agent({ id: 'agent-1', displayName: 'Coder', slug: 'coder' })]);
    el.defaultAgentSlug = 'coder';
    await el.updateComplete;

    expect(subheading(el)?.textContent?.trim()).toBe('Thread default');
    expect(divider(el)).toBeNull();
    expect(rowNames(el)).toEqual(['Coder']);
  });
});

describe('scion-chat-members unread', () => {
  afterEach(() => {
    document.body.innerHTML = '';
  });

  function memberRow(el: ScionChatMembers, name: string): Element | undefined {
    return [...(el.shadowRoot?.querySelectorAll('.member-item') ?? [])].find(
      (row) => row.querySelector('.member-name')?.textContent?.trim() === name
    );
  }

  it('shows the unread dot on members in unreadFromIds and lists every member', async () => {
    const el = await mount([
      agent({ id: 'agent-1', displayName: 'Coder', slug: 'coder' }),
      agent({ id: 'agent-2', displayName: 'Reviewer', slug: 'reviewer' }),
    ]);
    el.humans = [
      { id: 'user-1', kind: 'user', displayName: 'Ada' },
      { id: 'user-2', kind: 'user', displayName: 'Bob' },
    ];
    el.unreadFromIds = ['agent-1', 'user-2'];
    await el.updateComplete;

    expect(memberRow(el, 'Coder')?.querySelector('.unread-dot')).not.toBeNull();
    expect(memberRow(el, 'Reviewer')?.querySelector('.unread-dot')).toBeNull();
    expect(memberRow(el, 'Ada')?.querySelector('.unread-dot')).toBeNull();
    expect(memberRow(el, 'Bob')?.querySelector('.unread-dot')).not.toBeNull();
  });

  it('renders no All/Unread filter control, only the sort menu in the Members header row', async () => {
    const el = await mount([agent()]);
    el.unreadFromIds = ['agent-1'];
    await el.updateComplete;

    expect(el.shadowRoot?.querySelector('.members-toolbar')).toBeNull();
    const header = el.shadowRoot?.querySelector('.members-header');
    expect(header).not.toBeNull();
    expect(header?.querySelector('.members-title')?.textContent?.trim()).toBe('Members');
    expect(header?.querySelector('slot[name="header-prefix"]')).not.toBeNull();
    const dropdown = header?.querySelector('sl-dropdown');
    expect(dropdown?.getAttribute('placement')).toBe('bottom-end');
    expect(header?.querySelector('.sort-btn')).not.toBeNull();
    expect(el.shadowRoot?.querySelector('.filter-toggle')).toBeNull();
    const labels = [...(el.shadowRoot?.querySelectorAll('button') ?? [])].map((b) =>
      b.textContent?.trim()
    );
    expect(labels).not.toContain('All');
    expect(labels).not.toContain('Unread');
  });

  it('sorts members from the heading-row sort menu', async () => {
    const el = await mount([
      agent({
        id: 'agent-b',
        displayName: 'Bravo',
        lastActivityEvent: '2026-04-01T10:00:00Z',
      }),
      agent({
        id: 'agent-a',
        displayName: 'Alpha',
        lastActivityEvent: '2026-04-01T09:00:00Z',
      }),
    ]);

    const names = () =>
      [...(el.shadowRoot?.querySelectorAll('.member-name') ?? [])].map((n) =>
        n.textContent?.trim()
      );
    expect(names()).toEqual(['Alpha', 'Bravo']);

    const menu = el.shadowRoot?.querySelector('.members-header sl-menu');
    const activityItem = menu?.querySelector('sl-menu-item[value="activity"]') as HTMLElement;
    expect(activityItem).not.toBeNull();
    menu?.dispatchEvent(
      new CustomEvent('sl-select', { detail: { item: activityItem }, bubbles: true })
    );
    await el.updateComplete;

    expect(names()).toEqual(['Bravo', 'Alpha']);
  });
});

describe('scion-chat-members host clicks', () => {
  afterEach(() => {
    document.body.innerHTML = '';
  });

  it('does not reset the current conversation when empty space is clicked', async () => {
    const el = await mount([]);
    const onResetView = vi.fn();
    el.addEventListener('reset-view', onResetView);

    el.click();

    expect(onResetView).not.toHaveBeenCalled();
  });
});

describe('scion-chat-members wobble', () => {
  beforeEach(() => {
    vi.useFakeTimers();
  });

  afterEach(() => {
    vi.useRealTimers();
    document.body.innerHTML = '';
  });

  it('re-renders with the wobble class when an agent activity changes', async () => {
    const el = await mount([agent()]);
    expect(isWobbling(el)).toBe(false);

    // Same agent, new activity — a new array so Lit sees the property change.
    el.agents = [agent({ activity: 'thinking' })];
    await el.updateComplete;
    // The state change is detected in updated(); the resulting Set replacement
    // schedules a second render.
    await el.updateComplete;

    expect(isWobbling(el)).toBe(true);

    // Settling into idle stops the wobble just like completed/blocked.
    el.agents = [agent({ activity: 'idle' })];
    await el.updateComplete;
    await el.updateComplete;
    expect(isWobbling(el)).toBe(false);
  });

  it('re-renders without the wobble class once the 3s timer elapses', async () => {
    const el = await mount([agent()]);

    el.agents = [agent({ activity: 'executing' })];
    await el.updateComplete;
    await el.updateComplete;
    expect(isWobbling(el)).toBe(true);

    vi.advanceTimersByTime(2999);
    await el.updateComplete;
    expect(isWobbling(el)).toBe(true);

    vi.advanceTimersByTime(1);
    await el.updateComplete;

    expect(isWobbling(el)).toBe(false);
  });

  it('does not wobble when the agent enters a terminal state', async () => {
    const el = await mount([agent()]);

    el.agents = [agent({ phase: 'stopped', activity: '' })];
    await el.updateComplete;
    await el.updateComplete;

    expect(isWobbling(el)).toBe(false);
  });

  it('stops an in-flight wobble as soon as a terminal state arrives', async () => {
    const el = await mount([agent()]);

    el.agents = [agent({ activity: 'thinking' })];
    await el.updateComplete;
    await el.updateComplete;
    expect(isWobbling(el)).toBe(true);

    vi.advanceTimersByTime(500);
    el.agents = [agent({ activity: 'blocked' })];
    await el.updateComplete;
    await el.updateComplete;

    expect(isWobbling(el)).toBe(false);
  });

  it('does not wobble on first render of a previously unseen agent', async () => {
    const el = await mount([agent()]);

    el.agents = [agent(), agent({ id: 'agent-2', displayName: 'Reviewer' })];
    await el.updateComplete;
    await el.updateComplete;

    expect(isWobbling(el)).toBe(false);
  });
});

describe('scion-chat-members people search', () => {
  afterEach(() => {
    document.body.innerHTML = '';
  });

  const humans = [
    { id: 'u1', kind: 'user' as const, displayName: 'Ann', email: 'ann@example.com' },
    { id: 'u2', kind: 'user' as const, displayName: 'Bob', email: 'bob@example.com' },
  ];

  function names(el: ScionChatMembers): string[] {
    return Array.from(el.shadowRoot?.querySelectorAll('.member-name') ?? []).map(
      (n) => n.textContent?.trim() ?? ''
    );
  }

  it('is hidden while the people list is complete', async () => {
    const el = await mount([]);
    el.humans = humans;
    await el.updateComplete;
    expect(el.shadowRoot?.querySelector('.people-search input')).toBeNull();
  });

  it('on a truncated list: filters what is listed and asks the page to search the hub', async () => {
    const el = await mount([]);
    el.humans = humans;
    el.humansTruncated = true;
    await el.updateComplete;
    const queries: string[] = [];
    el.addEventListener('member-search', (e) =>
      queries.push((e as CustomEvent<{ query: string }>).detail.query)
    );
    const input = el.shadowRoot?.querySelector('.people-search input') as HTMLInputElement;
    expect(input).toBeTruthy();

    input.value = 'bob@';
    input.dispatchEvent(new Event('input'));
    await el.updateComplete;

    expect(queries).toEqual(['bob@']);
    expect(names(el)).toEqual(['Bob']);
  });

  it('says "Searching…" rather than "No matches" while the server search is pending', async () => {
    const el = await mount([]);
    el.humans = humans;
    el.humansTruncated = true;
    el.searching = true;
    await el.updateComplete;
    const input = el.shadowRoot?.querySelector('.people-search input') as HTMLInputElement;
    input.value = 'zed';
    input.dispatchEvent(new Event('input'));
    await el.updateComplete;
    const notes = (): string[] =>
      Array.from(el.shadowRoot?.querySelectorAll('.people-section .empty-note') ?? []).map(
        (n) => n.textContent?.trim() ?? ''
      );
    expect(notes()).toEqual(['Searching…']);
    // Announced to assistive technology as it changes.
    expect(el.shadowRoot?.querySelector('.people-section .empty-note')?.getAttribute('role')).toBe(
      'status'
    );

    el.searching = false;
    await el.updateComplete;
    expect(notes()).toEqual(['No matches']);
  });

  it('notes neutrally that the list is bounded while no query is typed', async () => {
    const el = await mount([]);
    el.humans = humans;
    el.humansTruncated = true;
    await el.updateComplete;
    const text = el.shadowRoot?.textContent ?? '';
    expect(text).toContain('Showing up to 100 people. Search to find others.');
  });

  it('drops the query when the list stops being truncated', async () => {
    const el = await mount([]);
    el.humans = humans;
    el.humansTruncated = true;
    await el.updateComplete;
    const input = el.shadowRoot?.querySelector('.people-search input') as HTMLInputElement;
    input.value = 'bob';
    input.dispatchEvent(new Event('input'));
    await el.updateComplete;

    el.humansTruncated = false;
    await el.updateComplete;
    expect(names(el)).toEqual(['Ann', 'Bob']);
    el.humansTruncated = true;
    await el.updateComplete;
    expect(names(el)).toEqual(['Ann', 'Bob']);
  });
});

describe('scion-chat-members async/failed deletion badge', () => {
  afterEach(() => {
    document.body.innerHTML = '';
  });

  it('hides deletion badge for normal agents and renders compact badge for deleting / failed', async () => {
    const normal = await mount([agent({ canAttach: true })]);
    const hiddenBadge = normal.shadowRoot?.querySelector('scion-deletion-badge');
    expect(hiddenBadge?.hasAttribute('hidden')).toBe(true);
    expect(normal.shadowRoot?.querySelector('a.agent-terminal')).not.toBeNull();
    document.body.innerHTML = '';

    const leaseFuture = new Date(Date.now() + 60_000).toISOString();
    const deletingEl = await mount([
      agent({
        canAttach: true,
        phase: 'stopping',
        deletion: {
          state: 'deleting',
          soft: true,
          startedAt: new Date().toISOString(),
          leaseExpiresAt: leaseFuture,
        },
      } as Partial<ChatAgentMember>),
    ]);
    const delBadge = deletingEl.shadowRoot?.querySelector('scion-deletion-badge') as
      | (HTMLElement & { updateComplete: Promise<unknown> })
      | null;
    await delBadge?.updateComplete;
    expect(delBadge?.hasAttribute('hidden')).toBe(false);
    expect(delBadge?.shadowRoot?.textContent).toContain('Deleting…');
    // Terminal button is suppressed while teardown is actively running.
    expect(deletingEl.shadowRoot?.querySelector('a.agent-terminal')).toBeNull();
    document.body.innerHTML = '';

    const expFuture = new Date(Date.now() + 600_000).toISOString();
    const failedEl = await mount([
      agent({
        canAttach: true,
        phase: 'stopped',
        deletion: {
          state: 'failed',
          soft: true,
          startedAt: new Date().toISOString(),
          expiresAt: expFuture,
        },
      } as Partial<ChatAgentMember>),
    ]);
    const failBadge = failedEl.shadowRoot?.querySelector('scion-deletion-badge') as
      | (HTMLElement & { updateComplete: Promise<unknown> })
      | null;
    await failBadge?.updateComplete;
    expect(failBadge?.hasAttribute('hidden')).toBe(false);
    expect(failBadge?.shadowRoot?.textContent).toContain('Delete failed');
    // Once failed (no active delete), terminal gating reverts to canAttach.
    expect(failedEl.shadowRoot?.querySelector('a.agent-terminal')).not.toBeNull();
  });
});

describe('scion-chat-members empty displayName fallback', () => {
  afterEach(() => {
    document.body.innerHTML = '';
  });

  function humanNames(el: ScionChatMembers): string[] {
    return Array.from(el.shadowRoot?.querySelectorAll('.people-section .member-name') ?? []).map(
      (n) => n.textContent?.trim() ?? ''
    );
  }

  it('falls back to email or id for row label, avatar, DM click, and context menu', async () => {
    const alice: ChatHumanMember = {
      id: 'u-alice',
      kind: 'user',
      displayName: '',
      email: 'alice@example.com',
      role: 'project-owner',
    };
    const noEmail: ChatHumanMember = {
      id: 'u-no-email',
      kind: 'user',
      displayName: '',
    };
    const el = await mount([]);
    el.currentUserId = 'u-me';
    el.humans = [alice, noEmail];
    el.dmInfoByPeerId = {
      'u-alice': { key: 'dm:user:u-alice:user:u-me', muted: false, hasUnread: false },
    };
    await el.updateComplete;

    expect(humanNames(el)).toEqual(['alice@example.com', 'u-no-email']);

    const rows = Array.from(
      el.shadowRoot?.querySelectorAll<HTMLElement>('.people-section .member-item') ?? []
    );
    expect(rows[0]?.getAttribute('title')).toBe('alice@example.com');
    expect(rows[1]?.getAttribute('title')).toBe('u-no-email');

    const avatar = rows[0]?.querySelector('scion-chat-avatar') as
      | (HTMLElement & { updateComplete: Promise<unknown> })
      | null;
    await avatar?.updateComplete;
    expect(avatar?.getAttribute('name')).toBe('alice@example.com');
    expect(avatar?.shadowRoot?.querySelector('.avatar')?.textContent?.trim()).toBe('AL');

    const clicks: MemberClickDetail[] = [];
    el.addEventListener('member-click', (e) => {
      clicks.push((e as CustomEvent<MemberClickDetail>).detail);
    });
    rows[0]?.click();
    expect(clicks).toEqual([
      { memberId: 'u-alice', memberKind: 'user', displayName: 'alice@example.com' },
    ]);

    rows[0]?.dispatchEvent(new MouseEvent('contextmenu', { bubbles: true, cancelable: true }));
    await el.updateComplete;
    const menu = el.shadowRoot?.querySelector('[role="menu"]');
    expect(menu?.getAttribute('aria-label')).toBe('Actions for alice@example.com');
  });

  it('sorts empty-displayName humans by their fallback label', async () => {
    const el = await mount([]);
    el.humans = [
      {
        id: 'u-zoe',
        kind: 'user',
        displayName: '',
        email: 'zoe@example.com',
        presenceState: 'idle',
      },
      {
        id: 'u-bea',
        kind: 'user',
        displayName: 'bea',
        email: 'z-bea@example.com',
        presenceState: 'idle',
      },
      {
        id: 'u-ada',
        kind: 'user',
        displayName: '',
        email: 'ada@example.com',
        presenceState: 'idle',
      },
    ];
    await el.updateComplete;

    expect(humanNames(el)).toEqual(['ada@example.com', 'bea', 'zoe@example.com']);

    const menu = el.shadowRoot?.querySelector('.members-header sl-menu');
    const activityItem = menu?.querySelector('sl-menu-item[value="activity"]') as HTMLElement;
    menu?.dispatchEvent(
      new CustomEvent('sl-select', { detail: { item: activityItem }, bubbles: true })
    );
    await el.updateComplete;

    expect(humanNames(el)).toEqual(['ada@example.com', 'bea', 'zoe@example.com']);
  });

  it('sorts active before away/idle before offline in activity sort and renders away dot while omitting offline', async () => {
    const el = await mount([]);
    el.humans = [
      { id: 'u-off', kind: 'user', displayName: 'Alpha Offline', presenceState: '' },
      { id: 'u-away', kind: 'user', displayName: 'Bravo Away', presenceState: 'away' },
      { id: 'u-idle', kind: 'user', displayName: 'Charlie Idle', presenceState: 'idle' },
      { id: 'u-act', kind: 'user', displayName: 'Delta Active', presenceState: 'active' },
    ];
    await el.updateComplete;

    const menu = el.shadowRoot?.querySelector('.members-header sl-menu');
    const activityItem = menu?.querySelector('sl-menu-item[value="activity"]') as HTMLElement;
    menu?.dispatchEvent(
      new CustomEvent('sl-select', { detail: { item: activityItem }, bubbles: true })
    );
    await el.updateComplete;

    expect(humanNames(el)).toEqual(['Delta Active', 'Bravo Away', 'Charlie Idle', 'Alpha Offline']);

    const avatars = Array.from(el.shadowRoot?.querySelectorAll('scion-chat-avatar') ?? []) as Array<
      HTMLElement & { updateComplete: Promise<boolean>; shadowRoot: ShadowRoot | null }
    >;
    await Promise.all(avatars.map((a) => a.updateComplete));
    expect(avatars[0]?.shadowRoot?.querySelector('.presence-dot.active')).not.toBeNull();
    expect(avatars[1]?.shadowRoot?.querySelector('.presence-dot.away')).not.toBeNull();
    expect(avatars[2]?.shadowRoot?.querySelector('.presence-dot.idle')).not.toBeNull();
    expect(avatars[3]?.shadowRoot?.querySelector('.presence-dot')).toBeNull();
  });
});

describe('scion-chat-members agent avatar slot sizing & offscreen pause', () => {
  afterEach(() => {
    document.body.innerHTML = '';
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
  });

  it('renders 36px <scion-agent-avatar> with padded viewBox for agents while keeping 28px user circles and overlays', async () => {
    const el = await mount([
      agent({
        id: 'agent-1',
        displayName: 'FinBot',
        slug: 'finbot',
        avatar: { family: 'pocket-bots', version: '1', body: 'fin', palette: 'sky' },
      }),
    ]);
    el.humans = [{ id: 'user-1', kind: 'user', displayName: 'Alice' }];
    el.unreadFromIds = ['agent-1', 'user-1'];
    el.typingUserIds = ['agent-1', 'user-1'];
    await el.updateComplete;

    const userAvatar = el.shadowRoot?.querySelector('scion-chat-avatar');
    expect(userAvatar?.getAttribute('size')).toBe('28');

    const agentAvatar = el.shadowRoot?.querySelector<ScionAgentAvatar>('scion-agent-avatar');
    expect(agentAvatar).not.toBeNull();
    expect(agentAvatar?.getAttribute('size')).toBe('36');
    expect(agentAvatar?.size).toBe(36);
    expect(agentAvatar?.placement).toBe('rail');
    await agentAvatar?.updateComplete;
    expect(agentAvatar?.shadowRoot?.querySelector('svg')?.getAttribute('viewBox')).toBe(
      '-8 -8 116 116'
    );

    const agentWrapper = agentAvatar?.closest('.avatar-wrapper');
    expect(agentWrapper?.querySelector('.unread-dot')).not.toBeNull();
    expect(agentWrapper?.querySelector('.typing-overlay')).not.toBeNull();
  });

  it('suspends animated rail avatar motion via IntersectionObserver when scrolled offscreen', async () => {
    const observerHolder: { cb: IntersectionObserverCallback | null } = { cb: null };
    const observe = vi.fn();

    class MockIntersectionObserver {
      constructor(cb: IntersectionObserverCallback) {
        observerHolder.cb = cb;
      }
      observe = observe;
      unobserve = vi.fn();
      disconnect = vi.fn();
    }

    vi.stubGlobal('IntersectionObserver', MockIntersectionObserver);

    const el = await mount([
      agent({
        id: 'agent-1',
        displayName: 'FinBot',
        slug: 'finbot',
        avatar: { family: 'pocket-bots', version: '1', body: 'fin', palette: 'sky' },
      }),
    ]);
    const agentAvatar = el.shadowRoot?.querySelector<ScionAgentAvatar>('scion-agent-avatar');
    expect(agentAvatar).not.toBeNull();
    await agentAvatar?.updateComplete;

    const svgEl = agentAvatar?.shadowRoot?.querySelector('svg');
    expect(observe).toHaveBeenCalledWith(agentAvatar);
    expect(svgEl?.classList.contains('offscreen')).toBe(false);

    observerHolder.cb?.(
      [{ target: agentAvatar!, isIntersecting: false } as unknown as IntersectionObserverEntry],
      {} as IntersectionObserver
    );
    await agentAvatar?.updateComplete;
    expect(svgEl?.classList.contains('offscreen')).toBe(true);

    observerHolder.cb?.(
      [{ target: agentAvatar!, isIntersecting: true } as unknown as IntersectionObserverEntry],
      {} as IntersectionObserver
    );
    await agentAvatar?.updateComplete;
    expect(svgEl?.classList.contains('offscreen')).toBe(false);
  });
});
