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
 * Integration tests for the chat page's "Show only participants" filter:
 * - loads conversation participants from GET /api/v1/conversations/{id}
 *   (resolving conversationId from /api/v1/chat/topics/{key} when absent)
 * - filters rail agents and @ mention autocomplete candidates to participant
 *   agents only, leaving human members unchanged
 * - clears stale participant sets on conversation switches and ignores late
 *   responses from previous conversations
 * - fails open (showing all agents, never an empty list) while loading or on
 *   fetch error
 */

import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest';
import { apiFetch } from '../../client/api.js';
import { FakeEventSource } from '../../client/__fixtures__/agent-store-harness.js';
import {
  legacyParticipantsFilterStorageKey,
  membersPrefStorageKey,
  saveChatMembersPref,
} from '../../client/chat-members-pref.js';

/* eslint-disable @typescript-eslint/no-explicit-any */

vi.mock('../../client/main.js', () => import('../../client/__fixtures__/main-stub.js'));

vi.mock('../../client/api.js', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../../client/api.js')>();
  return {
    ...actual,
    apiFetch: vi.fn(),
  };
});

import './chat.js';
import '../shared/chat/chat-members.js';
import '../shared/chat/mention-autocomplete.js';
import type { ScionMentionAutocomplete } from '../shared/chat/mention-autocomplete.js';

interface DeferredResponse {
  url: string;
  resolve: (res: Response) => void;
  reject: (err: unknown) => void;
}

function flushMicrotasks(): Promise<void> {
  return new Promise((resolve) => setTimeout(resolve, 0));
}

function makeMembers() {
  return [
    { id: 'u1', name: 'Ada', email: 'ada@example.com', kind: 'user' as const },
    { id: 'u2', name: 'Grace', email: 'grace@example.com', kind: 'user' as const },
    { id: 'a1', name: 'coder', email: '', kind: 'agent' as const, slug: 'coder' },
    { id: 'a2', name: 'reviewer', email: '', kind: 'agent' as const, slug: 'reviewer' },
    { id: 'a3', name: 'tester', email: '', kind: 'agent' as const, slug: 'tester' },
  ];
}

function makeAgentMembers() {
  return [
    { id: 'a1', kind: 'agent' as const, displayName: 'Coder', slug: 'coder', phase: 'running' },
    {
      id: 'a2',
      kind: 'agent' as const,
      displayName: 'Reviewer',
      slug: 'reviewer',
      phase: 'running',
    },
    { id: 'a3', kind: 'agent' as const, displayName: 'Tester', slug: 'tester', phase: 'running' },
  ];
}

function makeHumanMembers() {
  return [
    { id: 'u1', kind: 'user' as const, displayName: 'Ada' },
    { id: 'u2', kind: 'user' as const, displayName: 'Grace' },
  ];
}

function isParticipantEndpoint(url: string): boolean {
  return url.startsWith('/api/v1/conversations/') || url.startsWith('/api/v1/chat/topics/');
}

function installApiRouter(
  handler: (url: string, init?: RequestInit) => Promise<Response> | Response
): Array<{ url: string; init?: RequestInit }> {
  const calls: Array<{ url: string; init?: RequestInit }> = [];
  vi.mocked(apiFetch).mockImplementation((url: string, init?: RequestInit) => {
    if (isParticipantEndpoint(url)) {
      calls.push({ url, ...(init ? { init } : {}) });
      return Promise.resolve(handler(url, init));
    }
    return Promise.resolve(new Response(JSON.stringify({}), { status: 200 }));
  });
  return calls;
}

async function mountPage(
  opts: {
    userId?: string;
    conversationKey?: string;
    conversationId?: string | undefined;
    isDM?: boolean;
    peerId?: string;
    peerKind?: 'user' | 'agent';
    peerName?: string;
  } = {}
) {
  const page = document.createElement('scion-page-chat') as any;
  page.initV2 = async () => {};
  page.parseV2Route = () => {};
  if (opts.userId !== undefined) {
    page.pageData = { user: { id: opts.userId } };
  }
  page.v2Members = makeMembers();
  page.v2AgentMembers = makeAgentMembers();
  page.v2HumanMembers = makeHumanMembers();
  page.v2Conversation = {
    conversationKey: opts.conversationKey ?? 'project:p1:topic:general',
    conversationId: 'conversationId' in opts ? opts.conversationId : 'conv-1',
    projectId: 'p1',
    projectSlug: 'alpha',
    threadName: 'general',
    defaultAgent: '',
    isDM: opts.isDM ?? false,
    peerName: opts.peerName ?? '',
    peerId: opts.peerId ?? '',
    peerKind: opts.peerKind ?? 'agent',
  };
  document.body.appendChild(page);
  await page.updateComplete;
  return page;
}

function toggleParticipantsFilter(page: any, showOnlyParticipants: boolean): void {
  page.handleParticipantsFilterChange(
    new CustomEvent('participants-filter-change', {
      detail: { showOnlyParticipants },
    })
  );
}

async function autocompleteSlugs(page: any): Promise<string[]> {
  const thread = page.shadowRoot?.querySelector('scion-chat-thread') as any;
  if (thread) await thread.updateComplete;
  const composer = thread?.shadowRoot?.querySelector('scion-chat-composer') as any;
  if (composer) await composer.updateComplete;
  const ac = composer?.shadowRoot?.querySelector(
    'scion-mention-autocomplete'
  ) as ScionMentionAutocomplete | null;
  if (!ac) throw new Error('expected scion-mention-autocomplete inside composer');
  await ac.updateComplete;
  const textarea = document.createElement('textarea');
  ac.handleInput('@', 1, textarea);
  await ac.updateComplete;
  const items = Array.from(ac.shadowRoot?.querySelectorAll('.dropdown-item .slug') ?? []).map(
    (el) => el.textContent?.trim() ?? ''
  );
  ac.dismiss();
  return items;
}

describe('chat page participants filter & mention candidates', () => {
  const origEventSource = (globalThis as any).EventSource;

  beforeEach(() => {
    localStorage.clear();
    (globalThis as any).EventSource = FakeEventSource;
    vi.mocked(apiFetch).mockReset();
  });

  afterEach(() => {
    document.body.innerHTML = '';
    localStorage.clear();
    (globalThis as any).EventSource = origEventSource;
    vi.restoreAllMocks();
  });

  it('fetches conversation participants when toggled on and filters rail + @ autocomplete to participant agents only', async () => {
    const calls = installApiRouter(
      () =>
        new Response(
          JSON.stringify({
            id: 'conv-1',
            participants: [
              { principalKind: 'user', principalId: 'u1' },
              { principalKind: 'agent', principalId: 'a2' },
              { principalKind: 'agent', principalId: 'a3', leftAt: '2026-01-01T00:00:00Z' },
            ],
          }),
          { status: 200 }
        )
    );

    const page = await mountPage();

    // Default off: all agents and humans offered.
    expect(page.getMentionAgents().map((a: any) => a.id)).toEqual(['a1', 'a2', 'a3']);
    expect(await autocompleteSlugs(page)).toEqual([
      '@coder',
      '@reviewer',
      '@tester',
      '@ada',
      '@grace',
    ]);

    toggleParticipantsFilter(page, true);
    await flushMicrotasks();
    await page.updateComplete;

    expect(calls).toEqual([{ url: '/api/v1/conversations/conv-1', init: { cache: 'no-store' } }]);

    // Mention candidates: only active participant agent (a2); humans unchanged.
    expect(page.getMentionAgents().map((a: any) => a.id)).toEqual(['a2']);
    expect(page.getMentionMembers().map((m: any) => m.id)).toEqual(['u1', 'u2', 'a2']);
    expect(await autocompleteSlugs(page)).toEqual(['@reviewer', '@ada', '@grace']);

    // Members rail receives the same filter state and participant set.
    const rail = page.shadowRoot?.querySelector('scion-chat-members') as any;
    await rail.updateComplete;
    expect(rail.showOnlyParticipants).toBe(true);
    expect([...(rail.participantAgentIds ?? [])]).toEqual(['a2']);
    const railNames = Array.from(rail.shadowRoot?.querySelectorAll('.member-name') ?? []).map(
      (n: any) => n.textContent?.trim() ?? ''
    );
    expect(railNames).toEqual(['Ada', 'Grace', 'Reviewer']);

    // Turning off restores all agents.
    toggleParticipantsFilter(page, false);
    await page.updateComplete;
    expect(page.getMentionAgents().map((a: any) => a.id)).toEqual(['a1', 'a2', 'a3']);
    expect(await autocompleteSlugs(page)).toEqual([
      '@coder',
      '@reviewer',
      '@tester',
      '@ada',
      '@grace',
    ]);
  });

  it('resolves conversationId via /api/v1/chat/topics/{key} when v2Conversation omits it', async () => {
    const calls = installApiRouter((url) => {
      if (url.startsWith('/api/v1/chat/topics/')) {
        return new Response(JSON.stringify({ conversationId: 'conv-resolved' }), { status: 200 });
      }
      return new Response(
        JSON.stringify({
          id: 'conv-resolved',
          participants: [{ principalKind: 'agent', principalId: 'a1' }],
        }),
        { status: 200 }
      );
    });

    const page = await mountPage({ conversationId: undefined });

    toggleParticipantsFilter(page, true);
    await flushMicrotasks();
    await page.updateComplete;

    expect(calls.map((c) => c.url)).toEqual([
      '/api/v1/chat/topics/project%3Ap1%3Atopic%3Ageneral',
      '/api/v1/conversations/conv-resolved',
    ]);
    expect(page.getMentionAgents().map((a: any) => a.id)).toEqual(['a1']);
    expect(await autocompleteSlugs(page)).toEqual(['@coder', '@ada', '@grace']);
  });

  it('clears stale participant set on conversation switch, fails open while loading, and ignores late responses', async () => {
    const deferred: DeferredResponse[] = [];
    installApiRouter(
      (url) =>
        new Promise<Response>((resolve, reject) => {
          deferred.push({ url, resolve, reject });
        })
    );

    const page = await mountPage();
    toggleParticipantsFilter(page, true);
    await page.updateComplete;

    // While conv-1 is loading, fail open to all agents.
    expect(page.getMentionAgents().map((a: any) => a.id)).toEqual(['a1', 'a2', 'a3']);
    expect(deferred).toHaveLength(1);
    expect(deferred[0].url).toBe('/api/v1/conversations/conv-1');

    // Switch to conv-2 before conv-1 resolves (the chat-mode-level toggle stays
    // on across conversations and immediately loads conv-2's participants).
    page.v2Conversation = {
      ...page.v2Conversation,
      conversationKey: 'project:p1:topic:design',
      conversationId: 'conv-2',
      threadName: 'design',
    };
    await page.updateComplete;

    expect(deferred).toHaveLength(2);
    expect(deferred[1].url).toBe('/api/v1/conversations/conv-2');

    // Resolve conv-2 first with [a3].
    deferred[1].resolve(
      new Response(
        JSON.stringify({
          id: 'conv-2',
          participants: [{ principalKind: 'agent', principalId: 'a3' }],
        }),
        { status: 200 }
      )
    );
    await flushMicrotasks();
    await page.updateComplete;
    expect(page.getMentionAgents().map((a: any) => a.id)).toEqual(['a3']);

    // Late conv-1 response arrives with [a1] — must be ignored!
    deferred[0].resolve(
      new Response(
        JSON.stringify({
          id: 'conv-1',
          participants: [{ principalKind: 'agent', principalId: 'a1' }],
        }),
        { status: 200 }
      )
    );
    await flushMicrotasks();
    await page.updateComplete;
    expect(page.getMentionAgents().map((a: any) => a.id)).toEqual(['a3']);

    // Switch to conv-3 — conv-2's participant set must be cleared immediately while conv-3 loads.
    page.v2Conversation = {
      ...page.v2Conversation,
      conversationKey: 'project:p1:topic:ops',
      conversationId: 'conv-3',
      threadName: 'ops',
    };
    await page.updateComplete;
    expect(page.getMentionAgents().map((a: any) => a.id)).toEqual(['a1', 'a2', 'a3']);
  });

  it('fails open to all agents when loading participants returns an HTTP error or rejects', async () => {
    let mode: 'http-500' | 'reject' = 'http-500';
    installApiRouter(() => {
      if (mode === 'http-500') return new Response('boom', { status: 500 });
      return Promise.reject(new Error('network down'));
    });

    const page = await mountPage();

    toggleParticipantsFilter(page, true);
    await flushMicrotasks();
    await page.updateComplete;
    expect(page.getMentionAgents().map((a: any) => a.id)).toEqual(['a1', 'a2', 'a3']);
    expect(await autocompleteSlugs(page)).toEqual([
      '@coder',
      '@reviewer',
      '@tester',
      '@ada',
      '@grace',
    ]);

    mode = 'reject';
    page.v2Conversation = {
      ...page.v2Conversation,
      conversationKey: 'project:p1:topic:other',
      conversationId: 'conv-err',
    };
    await page.updateComplete;
    await flushMicrotasks();
    await page.updateComplete;
    expect(page.getMentionAgents().map((a: any) => a.id)).toEqual(['a1', 'a2', 'a3']);
  });

  it('handles agent DMs and human DMs without requiring a network round trip', async () => {
    const calls = installApiRouter(() => new Response('{}', { status: 200 }));
    const page = await mountPage({
      conversationKey: 'dm:user:me:agent:a2',
      conversationId: undefined,
      isDM: true,
      peerId: 'a2',
      peerKind: 'agent',
      peerName: 'Reviewer',
    });

    toggleParticipantsFilter(page, true);
    await flushMicrotasks();
    await page.updateComplete;
    expect(calls).toEqual([]);
    expect(page.getMentionAgents().map((a: any) => a.id)).toEqual(['a2']);
    expect(await autocompleteSlugs(page)).toEqual(['@reviewer', '@ada', '@grace']);

    page.v2Conversation = {
      ...page.v2Conversation,
      conversationKey: 'dm:user:me:user:u1',
      conversationId: undefined,
      isDM: true,
      peerId: 'u1',
      peerKind: 'user',
      peerName: 'Ada',
    };
    await page.updateComplete;
    await flushMicrotasks();
    await page.updateComplete;
    expect(calls).toEqual([]);
    expect(page.getMentionAgents()).toEqual([]);
    expect(await autocompleteSlugs(page)).toEqual(['@ada', '@grace']);
  });

  it('refreshes participants when a message is sent in a topic while the filter is on', async () => {
    let fetchCount = 0;
    installApiRouter(() => {
      fetchCount++;
      const participants =
        fetchCount === 1
          ? [{ principalKind: 'agent', principalId: 'a1' }]
          : [
              { principalKind: 'agent', principalId: 'a1' },
              { principalKind: 'agent', principalId: 'a3' },
            ];
      return new Response(JSON.stringify({ id: 'conv-1', participants }), { status: 200 });
    });

    const page = await mountPage();
    toggleParticipantsFilter(page, true);
    await flushMicrotasks();
    await page.updateComplete;
    expect(page.getMentionAgents().map((a: any) => a.id)).toEqual(['a1']);

    page.handleThreadMessageSent(
      new CustomEvent('chat-message-sent', {
        detail: { conversationKey: 'project:p1:topic:general' },
      })
    );
    await flushMicrotasks();
    await page.updateComplete;
    expect(page.getMentionAgents().map((a: any) => a.id)).toEqual(['a1', 'a3']);
  });

  it('persists the toggle across re-render and reload for the same conversation and restores @ autocomplete', async () => {
    installApiRouter(
      () =>
        new Response(
          JSON.stringify({
            id: 'conv-1',
            participants: [{ principalKind: 'agent', principalId: 'a2' }],
          }),
          { status: 200 }
        )
    );

    const first = await mountPage({ userId: 'u1' });
    toggleParticipantsFilter(first, true);
    await flushMicrotasks();
    await first.updateComplete;
    expect(first.getMentionAgents().map((a: any) => a.id)).toEqual(['a2']);

    // Simulate leaving chat mode / full page reload by unmounting and mounting fresh.
    document.body.innerHTML = '';
    const reloaded = await mountPage({ userId: 'u1' });
    await flushMicrotasks();
    await reloaded.updateComplete;

    const rail = reloaded.shadowRoot?.querySelector('scion-chat-members') as any;
    await rail.updateComplete;
    expect(rail.showOnlyParticipants).toBe(true);
    expect(reloaded.getMentionAgents().map((a: any) => a.id)).toEqual(['a2']);
    expect(await autocompleteSlugs(reloaded)).toEqual(['@reviewer', '@ada', '@grace']);

    // Turning it back off persists the off state across reload too.
    toggleParticipantsFilter(reloaded, false);
    await reloaded.updateComplete;
    document.body.innerHTML = '';

    const afterOff = await mountPage({ userId: 'u1' });
    await flushMicrotasks();
    await afterOff.updateComplete;
    const railAfterOff = afterOff.shadowRoot?.querySelector('scion-chat-members') as any;
    await railAfterOff.updateComplete;
    expect(railAfterOff.showOnlyParticipants).toBe(false);
    expect(afterOff.getMentionAgents().map((a: any) => a.id)).toEqual(['a1', 'a2', 'a3']);
  });

  it('applies both participants-only and sort across conversations and survives reload as one per-user preference', async () => {
    installApiRouter((url) => {
      if (url.endsWith('/conv-1')) {
        return new Response(
          JSON.stringify({
            id: 'conv-1',
            participants: [{ principalKind: 'agent', principalId: 'a1' }],
          }),
          { status: 200 }
        );
      }
      return new Response(
        JSON.stringify({
          id: 'conv-2',
          participants: [{ principalKind: 'agent', principalId: 'a3' }],
        }),
        { status: 200 }
      );
    });

    // Seed legacy per-conversation key to verify it is ignored on read and
    // dropped on first write.
    const legacyKey = legacyParticipantsFilterStorageKey('u1')!;
    const prefKey = membersPrefStorageKey('u1')!;
    localStorage.setItem(legacyKey, JSON.stringify(['project:p1:topic:general']));

    const page = await mountPage({ userId: 'u1' });
    const rail = page.shadowRoot?.querySelector('scion-chat-members') as any;
    await rail.updateComplete;
    // Legacy key is ignored: defaults remain off + alpha.
    expect(rail.showOnlyParticipants).toBe(false);
    expect(
      rail.shadowRoot?.querySelector('sl-menu-item[value="alpha"]')?.hasAttribute('checked')
    ).toBe(true);
    expect(localStorage.getItem(legacyKey)).not.toBeNull();

    // Change sort to activity and enable participants-only in conv-1.
    const menu = rail.shadowRoot?.querySelector('sl-menu');
    const activityItem = rail.shadowRoot?.querySelector('sl-menu-item[value="activity"]');
    menu?.dispatchEvent(
      new CustomEvent('sl-select', { detail: { item: activityItem }, bubbles: true })
    );
    toggleParticipantsFilter(page, true);
    await flushMicrotasks();
    await page.updateComplete;
    await rail.updateComplete;

    expect(localStorage.getItem(legacyKey)).toBeNull();
    expect(JSON.parse(localStorage.getItem(prefKey) ?? '{}')).toEqual({
      sort: 'activity',
      showOnlyParticipants: true,
    });
    expect(page.getMentionAgents().map((a: any) => a.id)).toEqual(['a1']);
    expect(await autocompleteSlugs(page)).toEqual(['@coder', '@ada', '@grace']);

    // Switching to conv-2 keeps both participants-only and activity sort,
    // filtering rail and @ autocomplete to conv-2's participants.
    page.v2Conversation = {
      ...page.v2Conversation,
      conversationKey: 'project:p1:topic:design',
      conversationId: 'conv-2',
      threadName: 'design',
    };
    await flushMicrotasks();
    await page.updateComplete;
    await rail.updateComplete;
    expect(rail.showOnlyParticipants).toBe(true);
    expect(
      rail.shadowRoot?.querySelector('sl-menu-item[value="activity"]')?.hasAttribute('checked')
    ).toBe(true);
    expect(page.getMentionAgents().map((a: any) => a.id)).toEqual(['a3']);
    expect(await autocompleteSlugs(page)).toEqual(['@tester', '@ada', '@grace']);

    // Reloading directly into conv-2 restores both settings and @ restriction.
    document.body.innerHTML = '';
    const reloaded = await mountPage({
      userId: 'u1',
      conversationKey: 'project:p1:topic:design',
      conversationId: 'conv-2',
    });
    await flushMicrotasks();
    await reloaded.updateComplete;
    const reloadedRail = reloaded.shadowRoot?.querySelector('scion-chat-members') as any;
    await reloadedRail.updateComplete;
    expect(reloadedRail.showOnlyParticipants).toBe(true);
    expect(
      reloadedRail.shadowRoot
        ?.querySelector('sl-menu-item[value="activity"]')
        ?.hasAttribute('checked')
    ).toBe(true);
    expect(reloaded.getMentionAgents().map((a: any) => a.id)).toEqual(['a3']);
    expect(await autocompleteSlugs(reloaded)).toEqual(['@tester', '@ada', '@grace']);

    // Turning participants-only off in conv-2 applies back in conv-1 too.
    toggleParticipantsFilter(reloaded, false);
    await reloaded.updateComplete;
    reloaded.v2Conversation = {
      ...reloaded.v2Conversation,
      conversationKey: 'project:p1:topic:general',
      conversationId: 'conv-1',
      threadName: 'general',
    };
    await flushMicrotasks();
    await reloaded.updateComplete;
    await reloadedRail.updateComplete;
    expect(reloadedRail.showOnlyParticipants).toBe(false);
    expect(reloaded.getMentionAgents().map((a: any) => a.id)).toEqual(['a1', 'a2', 'a3']);
  });

  it('does not leak one user choice to another user in the same browser', async () => {
    installApiRouter(
      () =>
        new Response(
          JSON.stringify({
            id: 'conv-1',
            participants: [{ principalKind: 'agent', principalId: 'a2' }],
          }),
          { status: 200 }
        )
    );

    const user1Page = await mountPage({ userId: 'u1' });
    toggleParticipantsFilter(user1Page, true);
    await flushMicrotasks();
    await user1Page.updateComplete;
    expect(user1Page.getMentionAgents().map((a: any) => a.id)).toEqual(['a2']);
    document.body.innerHTML = '';

    // Different user opening the same conversation in the same browser sees default off.
    const user2Page = await mountPage({ userId: 'u2' });
    await flushMicrotasks();
    await user2Page.updateComplete;
    const rail2 = user2Page.shadowRoot?.querySelector('scion-chat-members') as any;
    await rail2.updateComplete;
    expect(rail2.showOnlyParticipants).toBe(false);
    expect(user2Page.getMentionAgents().map((a: any) => a.id)).toEqual(['a1', 'a2', 'a3']);

    // Switching pageData.user in-place also loads the new user's preference.
    user2Page.pageData = { user: { id: 'u1' } };
    await flushMicrotasks();
    await user2Page.updateComplete;
    await rail2.updateComplete;
    expect(rail2.showOnlyParticipants).toBe(true);
    expect(user2Page.getMentionAgents().map((a: any) => a.id)).toEqual(['a2']);
  });

  it('loads stored sort and filter once user ID hydrates after mounting without a user', async () => {
    installApiRouter(
      () =>
        new Response(
          JSON.stringify({
            id: 'conv-1',
            participants: [{ principalKind: 'agent', principalId: 'a2' }],
          }),
          { status: 200 }
        )
    );
    saveChatMembersPref('u1', { sort: 'activity', showOnlyParticipants: true });

    // Mount before pageData.user hydrates: defaults apply and nothing is written.
    const page = await mountPage();
    const rail = page.shadowRoot?.querySelector('scion-chat-members') as any;
    await rail.updateComplete;
    expect(rail.showOnlyParticipants).toBe(false);
    expect(
      rail.shadowRoot?.querySelector('sl-menu-item[value="alpha"]')?.hasAttribute('checked')
    ).toBe(true);

    // Hydrate pageData.user: stored preferences load instead of defaults sticking.
    page.pageData = { user: { id: 'u1' } };
    await flushMicrotasks();
    await page.updateComplete;
    await rail.updateComplete;
    expect(rail.showOnlyParticipants).toBe(true);
    expect(
      rail.shadowRoot?.querySelector('sl-menu-item[value="activity"]')?.hasAttribute('checked')
    ).toBe(true);
    expect(page.getMentionAgents().map((a: any) => a.id)).toEqual(['a2']);
    expect(await autocompleteSlugs(page)).toEqual(['@reviewer', '@ada', '@grace']);
  });

  it('falls back to default off without errors when storage is corrupt or unavailable', async () => {
    installApiRouter(
      () =>
        new Response(
          JSON.stringify({
            id: 'conv-1',
            participants: [{ principalKind: 'agent', principalId: 'a2' }],
          }),
          { status: 200 }
        )
    );

    const consoleError = vi.spyOn(console, 'error').mockImplementation(() => {});

    // Corrupt JSON in localStorage.
    localStorage.setItem(membersPrefStorageKey('u1')!, '{corrupt json');
    const corruptPage = await mountPage({ userId: 'u1' });
    await flushMicrotasks();
    await corruptPage.updateComplete;
    const corruptRail = corruptPage.shadowRoot?.querySelector('scion-chat-members') as any;
    await corruptRail.updateComplete;
    expect(corruptRail.showOnlyParticipants).toBe(false);
    expect(corruptPage.getMentionAgents().map((a: any) => a.id)).toEqual(['a1', 'a2', 'a3']);
    document.body.innerHTML = '';

    // Storage throws on getItem and setItem for the preference key.
    const prefKey = membersPrefStorageKey('u1')!;
    const origGetItem = localStorage.getItem.bind(localStorage);
    vi.spyOn(localStorage, 'getItem').mockImplementation((key: string) => {
      if (key === prefKey) throw new Error('storage unavailable');
      return origGetItem(key);
    });
    vi.spyOn(localStorage, 'setItem').mockImplementation(() => {
      throw new Error('quota exceeded');
    });
    const throwingPage = await mountPage({ userId: 'u1' });
    await flushMicrotasks();
    await throwingPage.updateComplete;
    expect(throwingPage.getMentionAgents().map((a: any) => a.id)).toEqual(['a1', 'a2', 'a3']);

    // Toggling still works in-memory for the session when setItem throws.
    toggleParticipantsFilter(throwingPage, true);
    await flushMicrotasks();
    await throwingPage.updateComplete;
    expect(throwingPage.getMentionAgents().map((a: any) => a.id)).toEqual(['a2']);
    expect(consoleError).not.toHaveBeenCalled();
  });
});
