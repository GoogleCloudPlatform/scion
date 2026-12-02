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
 * Regression tests for ptone/scion#10577:
 * Switching between DMs of agents in different projects must not show the
 * previous DM's project in the header breadcrumb while the next DM's peer
 * agent / member list is still loading, and must show each agent's own project
 * once resolved.
 */

import { describe, it, expect, vi, beforeAll, beforeEach, afterEach } from 'vitest';
import { render } from 'lit';
import { stateManager } from '../../client/state.js';
import { agentStore } from '../../client/agent-store.js';

vi.mock('../../client/main.js', () => import('../../client/__fixtures__/main-stub.js'));

vi.mock('../../client/api.js', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../../client/api.js')>();
  return {
    ...actual,
    apiFetch: vi.fn(() => Promise.resolve(new Response('{}', { status: 200 }))),
  };
});

// eslint-disable-next-line @typescript-eslint/no-explicit-any
type ChatInternals = HTMLElement & Record<string, any>;

function renderToFragment(tpl: unknown): DocumentFragment {
  const container = document.createElement('div');
  render(tpl, container);
  const frag = document.createDocumentFragment();
  while (container.firstChild) frag.appendChild(container.firstChild);
  return frag;
}

function createChatPage(): ChatInternals {
  const el = document.createElement('scion-page-chat') as ChatInternals;
  el.pageData = { user: { id: 'user-me', email: 'me@example.com', name: 'Me' } };
  el.isMobileLayout = false;
  el._projectIdToSlug.set('proj-alpha', 'alpha');
  el._projectIdToSlug.set('proj-beta', 'beta');
  el._slugToProjectId.set('alpha', 'proj-alpha');
  el._slugToProjectId.set('beta', 'proj-beta');
  return el;
}

function getHeaderBreadcrumb(el: ChatInternals): {
  projectSlug: string | null;
  projectHref: string | null;
  hasSep: boolean;
  agentName: string | null;
  graphHref: string | null;
} {
  const header = renderToFragment(el.renderV2Conversation()).querySelector('.v2-thread-header');
  const breadcrumb = header?.querySelector('.conv-agent-breadcrumb');
  const projectEl = breadcrumb?.querySelector('.conv-crumb');
  const agentEl = breadcrumb?.querySelector('.conv-agent-crumb');
  const graphBtn = header?.querySelector('sl-icon-button[name="diagram-3"]');
  return {
    projectSlug: projectEl?.querySelector('.conv-text')?.textContent?.trim() ?? null,
    projectHref: projectEl?.getAttribute('href') ?? null,
    hasSep: breadcrumb?.querySelector('.conv-crumb-sep') !== null && breadcrumb !== null,
    agentName: agentEl?.querySelector('.conv-text')?.textContent?.trim() ?? null,
    graphHref: graphBtn?.getAttribute('href') ?? null,
  };
}

describe('chat page — DM header project breadcrumb across cross-project switches (ptone/scion#10577)', () => {
  beforeAll(async () => {
    await import('./chat.js');
  });

  beforeEach(() => {
    for (const a of stateManager.getAgents()) {
      stateManager.removeAgent(a.id);
    }
    agentStore.reset('test');
    window.history.replaceState({}, '', '/chat');
  });

  afterEach(() => {
    document.body.innerHTML = '';
    for (const a of stateManager.getAgents()) {
      stateManager.removeAgent(a.id);
    }
    agentStore.reset('test');
  });

  it('shows no stale project breadcrumb mid-load when switching between cross-project DMs, then updates when peer-agent-resolved arrives', () => {
    const el = createChatPage();

    // Start in Project Alpha with Agent A in the members list.
    el.v2AgentMembers = [
      {
        id: 'agent-a',
        kind: 'agent',
        displayName: 'Agent A',
        slug: 'agent-a',
        projectId: 'proj-alpha',
        phase: 'running',
        activity: 'idle',
      },
    ];
    el.v2Conversation = {
      conversationKey: 'dm:agent:agent-a:user:user-me',
      projectId: 'proj-alpha',
      projectSlug: '',
      threadName: '',
      defaultAgent: '',
      isDM: true,
      peerName: 'Agent A',
      peerId: 'agent-a',
      peerKind: 'agent',
    };

    expect(getHeaderBreadcrumb(el)).toEqual({
      projectSlug: 'alpha',
      projectHref: '/projects/proj-alpha',
      hasSep: true,
      agentName: 'Agent A',
      graphHref: '/agents/graph?project=proj-alpha&focus=agent-a',
    });

    // Switch to Agent B (in Project Beta) while v2AgentMembers is still scoped
    // to Project Alpha and peer-agent-resolved has not arrived yet.
    el.handleRailDMSelect(
      new CustomEvent('dm-select', {
        detail: {
          peerId: 'agent-b',
          peerKind: 'agent',
          displayName: 'Agent B',
        },
      })
    );

    // Mid-load: must NOT show Project Alpha (the previous DM's project).
    expect(getHeaderBreadcrumb(el)).toEqual({
      projectSlug: null,
      projectHref: null,
      hasSep: false,
      agentName: 'Agent B',
      graphHref: null,
    });

    // Once the thread resolves the peer agent record for DM B, the header
    // renders Project Beta (while keeping the inherited space projectId).
    el.handlePeerAgentResolved(
      new CustomEvent('peer-agent-resolved', {
        detail: {
          conversationKey: 'dm:agent:agent-b:user:user-me',
          agentId: 'agent-b',
          name: 'Agent B',
          projectId: 'proj-beta',
        },
      })
    );

    expect(getHeaderBreadcrumb(el)).toEqual({
      projectSlug: 'beta',
      projectHref: '/projects/proj-beta',
      hasSep: true,
      agentName: 'Agent B',
      graphHref: '/agents/graph?project=proj-beta&focus=agent-b',
    });
    expect(el.v2Conversation.projectId).toBe('proj-alpha');

    // Switch back to Agent A while v2AgentMembers is empty/loading.
    el.v2AgentMembers = [];
    el.handleRailDMSelect(
      new CustomEvent('dm-select', {
        detail: {
          peerId: 'agent-a',
          peerKind: 'agent',
          displayName: 'Agent A',
        },
      })
    );

    // Mid-load: must NOT show Project Beta or Project Alpha until resolved.
    expect(getHeaderBreadcrumb(el)).toEqual({
      projectSlug: null,
      projectHref: null,
      hasSep: false,
      agentName: 'Agent A',
      graphHref: null,
    });

    // A stale peer-agent-resolved event for DM B arriving late is ignored.
    el.handlePeerAgentResolved(
      new CustomEvent('peer-agent-resolved', {
        detail: {
          conversationKey: 'dm:agent:agent-b:user:user-me',
          agentId: 'agent-b',
          name: 'Agent B',
          projectId: 'proj-beta',
        },
      })
    );
    expect(getHeaderBreadcrumb(el).projectSlug).toBeNull();

    // When peer-agent-resolved arrives for DM A, the header shows Project Alpha.
    el.handlePeerAgentResolved(
      new CustomEvent('peer-agent-resolved', {
        detail: {
          conversationKey: 'dm:agent:agent-a:user:user-me',
          agentId: 'agent-a',
          name: 'Agent A',
          projectId: 'proj-alpha',
        },
      })
    );
    expect(getHeaderBreadcrumb(el)).toEqual({
      projectSlug: 'alpha',
      projectHref: '/projects/proj-alpha',
      hasSep: true,
      agentName: 'Agent A',
      graphHref: '/agents/graph?project=proj-alpha&focus=agent-a',
    });
  });

  it('updates the breadcrumb once v2AgentMembers finishes loading for the peer agent', () => {
    const el = createChatPage();
    el.v2AgentMembers = [
      {
        id: 'agent-a',
        kind: 'agent',
        displayName: 'Agent A',
        slug: 'agent-a',
        projectId: 'proj-alpha',
      },
    ];
    el.v2Conversation = {
      conversationKey: 'dm:agent:agent-a:user:user-me',
      projectId: 'proj-alpha',
      projectSlug: '',
      threadName: '',
      defaultAgent: '',
      isDM: true,
      peerName: 'Agent A',
      peerId: 'agent-a',
      peerKind: 'agent',
    };

    // Switch to Agent B while members are still loading.
    el.openDM('agent-b', 'agent', 'Agent B');
    expect(getHeaderBreadcrumb(el).projectSlug).toBeNull();

    // Members list arrives containing Agent B in Project Beta.
    el.v2AgentMembers = [
      {
        id: 'agent-b',
        kind: 'agent',
        displayName: 'Agent B',
        slug: 'agent-b',
        projectId: 'proj-beta',
      },
    ];
    expect(getHeaderBreadcrumb(el)).toEqual({
      projectSlug: 'beta',
      projectHref: '/projects/proj-beta',
      hasSep: true,
      agentName: 'Agent B',
      graphHref: '/agents/graph?project=proj-beta&focus=agent-b',
    });
  });

  it('does not guess a single-project slug for an unresolved DM peer', () => {
    const el = document.createElement('scion-page-chat') as ChatInternals;
    el.pageData = { user: { id: 'user-me', email: 'me@example.com', name: 'Me' } };
    el.isMobileLayout = false;
    el._projectIdToSlug.set('proj-alpha', 'alpha');
    el.v2AgentMembers = [];
    el.v2Conversation = {
      conversationKey: 'dm:agent:agent-b:user:user-me',
      projectId: 'proj-alpha',
      projectSlug: '',
      threadName: '',
      defaultAgent: '',
      isDM: true,
      peerName: 'Agent B',
      peerId: 'agent-b',
      peerKind: 'agent',
    };

    expect(getHeaderBreadcrumb(el)).toEqual({
      projectSlug: null,
      projectHref: null,
      hasSep: false,
      agentName: 'Agent B',
      graphHref: null,
    });
  });

  it('still falls back to the thread project for a group conversation with a default agent while members load', () => {
    const el = createChatPage();
    el.v2AgentMembers = [];
    el.v2Conversation = {
      conversationKey: 'topic:proj-alpha:general',
      projectId: 'proj-alpha',
      projectSlug: 'alpha',
      threadName: 'general',
      defaultAgent: 'agent-a',
      isDM: false,
      peerName: '',
      peerId: '',
      peerKind: 'user',
    };

    expect(getHeaderBreadcrumb(el)).toEqual({
      projectSlug: 'alpha',
      projectHref: '/projects/proj-alpha',
      hasSep: true,
      agentName: 'agent-a',
      graphHref: null,
    });
  });
});
