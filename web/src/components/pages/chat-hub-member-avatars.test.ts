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

/**
 * End-to-end unit test verifying that `<scion-page-chat>` renders assigned
 * `<scion-agent-avatar>` elements in `<scion-chat-members>` when no
 * conversation is selected (`v2Conversation === null`), including live rail
 * state/motion updates.
 */

import { describe, it, expect, vi, beforeAll, beforeEach, afterEach } from 'vitest';
import { apiFetch } from '../../client/api.js';
import type { AgentStore } from '../../client/agent-store.js';
import { agent, createHarness, settle } from '../../client/__fixtures__/agent-store-harness.js';
import type { Harness } from '../../client/__fixtures__/agent-store-harness.js';
import { applyBranding } from '../../client/branding.js';
import { resetUserDirectory } from '../../client/user-directory.js';
import type { Agent, ResolvedAgentAvatar } from '../../shared/types.js';
import type { ScionChatMembers } from '../shared/chat/chat-members.js';
import type { ScionAgentAvatar } from '../shared/avatars/agent-avatar.js';

const PIP_JADE: ResolvedAgentAvatar = {
  family: 'pocket-bots',
  version: '1',
  body: 'pip',
  palette: 'jade',
};

const globalMap = vi.hoisted(() => {
  const agents = new Map<string, Agent>();
  const target = new EventTarget();
  return {
    agents,
    stateManager: Object.assign(target, {
      seedAgents: (list: Agent[]): void => {
        for (const a of list) agents.set(a.id, a);
      },
      getAgent: (id: string): Agent | undefined => agents.get(id),
      getAgents: (): Agent[] => Array.from(agents.values()),
      getDeletedAgentIds: (): Set<string> => new Set<string>(),
      removeAgent: (id: string): void => {
        agents.delete(id);
      },
      setScope: (): void => {},
      scopeGeneration: 0,
      beginSeedEpoch: (): symbol => Symbol('seed-epoch'),
      endSeedEpoch: (): void => {},
    }),
  };
});

vi.mock('../../client/main.js', async () => ({
  ...(await import('../../client/__fixtures__/main-stub.js')),
  replaceRoute: vi.fn((path: string) => {
    window.history.replaceState({}, '', path);
    return Promise.resolve();
  }),
  stateManager: globalMap.stateManager,
}));

vi.mock('../../client/api.js', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../../client/api.js')>();
  return { ...actual, apiFetch: vi.fn() };
});

let harness: Harness;

vi.mock('../../client/agent-store.js', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../../client/agent-store.js')>();
  const agentStore = new Proxy({} as AgentStore, {
    get: (_target, key): unknown => {
      const store = harness.store;
      const value: unknown = Reflect.get(store, key);
      return typeof value === 'function' ? (value as () => unknown).bind(store) : value;
    },
  });
  return { ...actual, agentStore };
});

// Space rail is not under test; keep real chat-members & agent-avatar mounted.
vi.mock('../shared/chat/chat-space-rail.js', () => ({}));

interface ChatPageEl extends HTMLElement {
  pageData: unknown;
  v2Conversation: unknown;
  updateComplete: Promise<boolean>;
}

beforeAll(async () => {
  await Promise.all([import('./chat.js'), import('../shared/chat/chat-members.js')]);
});

beforeEach(() => {
  vi.useFakeTimers();
  vi.mocked(apiFetch).mockReset();
  vi.mocked(apiFetch).mockImplementation((url) => {
    if (url.startsWith('/api/v1/users')) {
      return Promise.resolve(
        new Response(JSON.stringify({ users: [{ id: 'u1', displayName: 'Alice' }] }), {
          status: 200,
        })
      );
    }
    return Promise.resolve(new Response('{}', { status: 200 }));
  });
  resetUserDirectory();
  globalMap.agents.clear();
  applyBranding(null);
});

afterEach(() => {
  harness.store.destroy();
  document.body.innerHTML = '';
  applyBranding(null);
  vi.useRealTimers();
});

describe('chat member rail avatars with no conversation selected', () => {
  it('renders assigned <scion-agent-avatar> with live state and motion when v2Conversation is null', async () => {
    harness = createHarness([
      agent('a1', {
        name: 'Coord',
        slug: 'coord',
        phase: 'running',
        activity: 'thinking',
        avatar: PIP_JADE,
      }),
      agent('a2', {
        name: 'NoAvatar',
        slug: 'no-avatar',
        phase: 'running',
        activity: 'idle',
      }),
    ]);

    window.history.pushState({}, '', '/chat');
    const page = document.createElement('scion-page-chat') as unknown as ChatPageEl;
    page.pageData = { user: { id: 'user-me' } };
    document.body.appendChild(page);
    await settle();
    harness.stream().open();
    await settle();
    await page.updateComplete;

    expect(page.v2Conversation).toBeNull();

    const members = page.shadowRoot!.querySelector<ScionChatMembers>('scion-chat-members')!;
    expect(members).not.toBeNull();
    await members.updateComplete;

    // Agent a1 renders its assigned <scion-agent-avatar> at rail placement.
    const agentAvatars =
      members.shadowRoot!.querySelectorAll<ScionAgentAvatar>('scion-agent-avatar');
    expect(agentAvatars).toHaveLength(1);
    const av = agentAvatars[0]!;
    expect(av.family).toBe('pocket-bots');
    expect(av.body).toBe('pip');
    expect(av.finish).toBe('jade');
    expect(av.placement).toBe('rail');
    expect(av.size).toBe(28);
    expect(av.state).toBe('idle');
    expect(av.animated).toBe(true);

    // Human u1 and avatar-less agent a2 keep <scion-chat-avatar>.
    expect(members.shadowRoot!.querySelectorAll('scion-chat-avatar')).toHaveLength(2);

    // Live state transition via SSE while still on empty conversation triggers active state.
    await harness.emitAgent('status', {
      agentId: 'a1',
      projectId: 'p1',
      phase: 'running',
      activity: 'executing',
    });
    await page.updateComplete;
    await members.updateComplete;
    await members.updateComplete;
    expect(av.state).toBe('active');

    // Hub motion disable stops animation immediately.
    applyBranding({
      name: 'Scion',
      shortName: 'Scion',
      attribution: 'shown',
      themeColor: '#3b82f6',
      agentAvatars: 'pocket-bots',
      agentAvatarMotion: 'disabled',
    });
    await members.updateComplete;
    expect(av.animated).toBe(false);

    // Burst settles back to idle after 3s.
    vi.advanceTimersByTime(3100);
    await members.updateComplete;
    expect(av.state).toBe('idle');
  });

  it('reverts to <scion-chat-avatar> when a hub compact revalidation clears the avatar', async () => {
    harness = createHarness([
      agent('a1', {
        name: 'Coord',
        slug: 'coord',
        phase: 'running',
        activity: 'idle',
        avatar: PIP_JADE,
      }),
    ]);

    window.history.pushState({}, '', '/chat');
    const page = document.createElement('scion-page-chat') as unknown as ChatPageEl;
    page.pageData = { user: { id: 'user-me' } };
    document.body.appendChild(page);
    await settle();
    harness.stream().open();
    await settle();
    await page.updateComplete;

    const members = page.shadowRoot!.querySelector<ScionChatMembers>('scion-chat-members')!;
    await members.updateComplete;
    expect(members.shadowRoot!.querySelectorAll('scion-agent-avatar')).toHaveLength(1);

    // Hub disables or clears the avatar; compact revalidation clears it on the row.
    harness.server.agents = [
      agent('a1', {
        name: 'Coord',
        slug: 'coord',
        phase: 'running',
        activity: 'idle',
      }),
    ];
    harness.store.invalidate('manual');
    await settle();
    await page.updateComplete;
    await members.updateComplete;

    expect(members.shadowRoot!.querySelectorAll('scion-agent-avatar')).toHaveLength(0);
    // Human u1 + agent a1 fallback
    expect(members.shadowRoot!.querySelectorAll('scion-chat-avatar')).toHaveLength(2);
  });
});
