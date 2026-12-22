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
 * Tests for contextual project sidebar navigation on agent detail pages
 * (ptone/scion#12478):
 * - Agent detail publishes its project context so the sidebar swaps
 *   Orchestration for the agent's Project section (name, sub-items, Settings
 *   targeted to the agent's project when permitted).
 * - Active-item highlighting marks the project section's Overview as active
 *   and removes the global Agents item.
 * - Loading and no-project states keep global nav without leaking stale state.
 * - Navigating away (including to /terminals where the page stays connected
 *   but hidden, or disconnecting mid-load) does not leak project nav state.
 */

import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from 'vitest';

import { clearAdminStatus } from '../../client/admin-status.js';
import { resetProjectGitHubRequestsForTests } from '../../client/project-github.js';
import { resetProjectNavContextForTests } from '../../client/project-nav-context.js';
import { requestUrl } from '../../client/__fixtures__/request-url.js';
import {
  DECISIONS_FLAG,
  resetServerFlagStateForTests,
  setFeatureFlag,
  TRIGGERS_FLAG,
} from '../../utils/feature-flags.js';
import type { Agent, Project, User } from '../../shared/types.js';
import type { ScionPageAgentDetail } from '../pages/agent-detail.js';
import type { ScionNav } from './nav.js';

const TEST_USER: User = {
  id: 'u-agent-nav-1',
  email: 'dev@example.com',
  name: 'Dev User',
  role: 'member',
};

function makeAgent(overrides: Partial<Agent> = {}): Agent {
  return {
    id: 'agent-1',
    name: 'worker-alpha',
    status: 'running',
    phase: 'running',
    projectId: 'proj-alpha',
    created: '2026-01-01T00:00:00Z',
    updated: '2026-01-01T00:00:00Z',
    ...overrides,
  } as Agent;
}

function makeProject(overrides: Partial<Project> = {}): Project {
  return {
    id: 'proj-alpha',
    name: 'Alpha Project',
    slug: 'alpha-project',
    path: '/tmp/alpha-project',
    status: 'active',
    agentCount: 1,
    _capabilities: {
      actions: ['read', 'update', 'delete', 'manage'],
    },
    ...overrides,
  };
}

function sectionTitles(el: ScionNav): string[] {
  return Array.from(el.shadowRoot!.querySelectorAll('.nav-section-title')).map(
    (node) => node.textContent?.trim() ?? ''
  );
}

function projectSectionLinks(el: ScionNav): string[] {
  const section = el.shadowRoot!.querySelector('[data-testid="nav-project-section"]');
  if (!section) return [];
  return Array.from(section.querySelectorAll('ul.nav-list a.nav-link')).map(
    (a) => a.getAttribute('href') ?? ''
  );
}

describe('scion-nav contextual project sidebar on agent detail (ptone/scion#12478)', () => {
  let fetchedUrls: string[] = [];
  let agentsById: Record<string, Agent> = {};
  let projectsById: Record<string, Project> = {};
  let pendingAgentResolvers: Record<string, () => void> = {};

  beforeAll(async () => {
    await import('./nav.js');
    await import('../pages/agent-detail.js');
  });

  beforeEach(() => {
    fetchedUrls = [];
    agentsById = {
      'agent-1': makeAgent(),
    };
    projectsById = {
      'proj-alpha': makeProject(),
    };
    pendingAgentResolvers = {};

    clearAdminStatus();
    resetProjectGitHubRequestsForTests();
    resetProjectNavContextForTests();
    delete window.__SCION_FEATURES__;
    resetServerFlagStateForTests();

    vi.stubGlobal(
      'EventSource',
      class FakeEventSource extends EventTarget {
        readyState = 1;
        close(): void {}
      }
    );

    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL) => {
        const url = requestUrl(input);
        fetchedUrls.push(url);

        if (url.includes('/api/v1/auth/admin-status')) {
          return new Response(
            JSON.stringify({ isAdmin: false, isSuperAdmin: false, permissions: [] }),
            { status: 200 }
          );
        }
        if (url.includes('/api/v1/auth/me')) {
          return new Response(JSON.stringify({ id: TEST_USER.id }), { status: 200 });
        }

        const agentMatch = url.match(/\/api\/v1\/agents\/([^/?#]+)$/);
        if (agentMatch) {
          const id = decodeURIComponent(agentMatch[1]);
          if (pendingAgentResolvers[id]) {
            await new Promise<void>((resolve) => {
              pendingAgentResolvers[id] = resolve;
            });
          }
          const agent = agentsById[id];
          if (agent) {
            return new Response(JSON.stringify(agent), { status: 200 });
          }
          return new Response('{}', { status: 404 });
        }

        const projectMatch = url.match(/\/api\/v1\/projects\/([^/?#]+)$/);
        if (projectMatch) {
          const id = decodeURIComponent(projectMatch[1]);
          const project = projectsById[id];
          if (project) {
            return new Response(JSON.stringify(project), { status: 200 });
          }
          return new Response('{}', { status: 404 });
        }

        if (url.includes('/decisions')) {
          return new Response(JSON.stringify({ counts: { waitingOnYou: 0, waitingOnOthers: 0 } }), {
            status: 200,
          });
        }
        if (url.includes('/api/v1/secrets')) {
          return new Response(JSON.stringify({ secrets: [] }), { status: 200 });
        }

        return new Response('{}', { status: 404 });
      })
    );
  });

  afterEach(() => {
    document.body.innerHTML = '';
    clearAdminStatus();
    resetProjectGitHubRequestsForTests();
    resetProjectNavContextForTests();
    delete window.__SCION_FEATURES__;
    resetServerFlagStateForTests();
    vi.unstubAllGlobals();
  });

  it('shows the agent project contextual sidebar, highlights project Overview, targets Settings to the agent project, and hides global Agents', async () => {
    setFeatureFlag(DECISIONS_FLAG, true);
    setFeatureFlag(TRIGGERS_FLAG, true);

    const nav = document.createElement('scion-nav') as ScionNav;
    nav.user = TEST_USER;
    nav.currentPath = '/agents/agent-1';
    document.body.appendChild(nav);

    const detail = document.createElement('scion-page-agent-detail') as ScionPageAgentDetail;
    detail.agentId = 'agent-1';
    document.body.appendChild(detail);

    await vi.waitFor(() => {
      expect(nav.shadowRoot!.querySelector('[data-testid="nav-project-section"]')).not.toBeNull();
    });

    expect(sectionTitles(nav)).not.toContain('Orchestration');
    expect(nav.shadowRoot!.querySelector('a.nav-link[href="/agents"]')).toBeNull();

    expect(
      nav.shadowRoot!.querySelector('[data-testid="nav-project-name"]')?.textContent?.trim()
    ).toBe('Alpha Project');

    expect(projectSectionLinks(nav)).toEqual([
      '/projects/proj-alpha',
      '/projects/proj-alpha/decisions',
      '/projects/proj-alpha/triggers',
      '/projects/proj-alpha/metrics',
      '/projects/proj-alpha/settings',
    ]);

    const overviewLink = nav.shadowRoot!.querySelector('a.nav-link[href="/projects/proj-alpha"]');
    expect(overviewLink?.classList.contains('active')).toBe(true);
    expect(overviewLink?.getAttribute('aria-current')).toBe('page');

    const settingsLink = nav.shadowRoot!.querySelector(
      'a.nav-link[href="/projects/proj-alpha/settings"]'
    );
    expect(settingsLink).not.toBeNull();
    expect(settingsLink?.classList.contains('active')).toBe(false);

    // Project metadata was seeded by agent-detail, so nav must not issue a duplicate fetch
    const projectFetches = fetchedUrls.filter((u) => u.endsWith('/api/v1/projects/proj-alpha'));
    expect(projectFetches).toHaveLength(1);
  });

  it('hides Settings when the viewer lacks project update/delete/manage capability', async () => {
    setFeatureFlag(DECISIONS_FLAG, false);
    setFeatureFlag(TRIGGERS_FLAG, false);
    projectsById['proj-alpha'] = makeProject({
      _capabilities: { actions: ['read'] },
    });

    const nav = document.createElement('scion-nav') as ScionNav;
    nav.user = TEST_USER;
    nav.currentPath = '/agents/agent-1';
    document.body.appendChild(nav);

    const detail = document.createElement('scion-page-agent-detail') as ScionPageAgentDetail;
    detail.agentId = 'agent-1';
    document.body.appendChild(detail);

    await vi.waitFor(() => {
      expect(nav.shadowRoot!.querySelector('[data-testid="nav-project-section"]')).not.toBeNull();
    });

    expect(projectSectionLinks(nav)).toEqual([
      '/projects/proj-alpha',
      '/projects/proj-alpha/metrics',
    ]);
    expect(
      nav.shadowRoot!.querySelector('a.nav-link[href="/projects/proj-alpha/settings"]')
    ).toBeNull();
  });

  it('keeps global nav while loading and swaps to project sidebar once agent detail loads', async () => {
    pendingAgentResolvers['agent-1'] = () => {};

    const nav = document.createElement('scion-nav') as ScionNav;
    nav.user = TEST_USER;
    nav.currentPath = '/agents/agent-1';
    document.body.appendChild(nav);

    const detail = document.createElement('scion-page-agent-detail') as ScionPageAgentDetail;
    detail.agentId = 'agent-1';
    document.body.appendChild(detail);
    await nav.updateComplete;

    // Still loading: no project section yet
    expect(nav.shadowRoot!.querySelector('[data-testid="nav-project-section"]')).toBeNull();
    expect(sectionTitles(nav)).toContain('Orchestration');

    // Finish loading the agent
    pendingAgentResolvers['agent-1']();

    await vi.waitFor(() => {
      expect(nav.shadowRoot!.querySelector('[data-testid="nav-project-section"]')).not.toBeNull();
    });
    expect(
      nav.shadowRoot!.querySelector('[data-testid="nav-project-name"]')?.textContent?.trim()
    ).toBe('Alpha Project');
  });

  it('keeps global nav when the agent has no projectId', async () => {
    agentsById['agent-solo'] = makeAgent({
      id: 'agent-solo',
      name: 'solo-agent',
      projectId: '',
    });

    const nav = document.createElement('scion-nav') as ScionNav;
    nav.user = TEST_USER;
    nav.currentPath = '/agents/agent-solo';
    document.body.appendChild(nav);

    const detail = document.createElement('scion-page-agent-detail') as ScionPageAgentDetail;
    detail.agentId = 'agent-solo';
    document.body.appendChild(detail);

    await vi.waitFor(() => {
      expect(fetchedUrls.some((u) => u.endsWith('/api/v1/agents/agent-solo'))).toBe(true);
    });
    await detail.updateComplete;
    await nav.updateComplete;

    expect(nav.shadowRoot!.querySelector('[data-testid="nav-project-section"]')).toBeNull();
    expect(sectionTitles(nav)).toContain('Orchestration');
  });

  it('does not leak project nav state after navigating away or hiding behind /terminals', async () => {
    const nav = document.createElement('scion-nav') as ScionNav;
    nav.user = TEST_USER;
    nav.currentPath = '/agents/agent-1';
    document.body.appendChild(nav);

    const detail = document.createElement('scion-page-agent-detail') as ScionPageAgentDetail;
    detail.agentId = 'agent-1';
    document.body.appendChild(detail);

    await vi.waitFor(() => {
      expect(nav.shadowRoot!.querySelector('[data-testid="nav-project-section"]')).not.toBeNull();
    });

    // Navigating to /terminals keeps agent-detail connected-but-hidden: project nav must NOT leak
    nav.currentPath = '/terminals';
    await nav.updateComplete;
    expect(nav.shadowRoot!.querySelector('[data-testid="nav-project-section"]')).toBeNull();
    expect(sectionTitles(nav)).toContain('Orchestration');

    // Returning from /terminals to the same agent route restores the project sidebar
    nav.currentPath = '/agents/agent-1';
    await nav.updateComplete;
    expect(nav.shadowRoot!.querySelector('[data-testid="nav-project-section"]')).not.toBeNull();

    // Navigating away to /agents disconnects agent-detail and restores global Agents active state
    detail.remove();
    nav.currentPath = '/agents';
    await nav.updateComplete;
    expect(nav.shadowRoot!.querySelector('[data-testid="nav-project-section"]')).toBeNull();
    expect(sectionTitles(nav)).toContain('Orchestration');
    const agentsLink = nav.shadowRoot!.querySelector('a.nav-link[href="/agents"]');
    expect(agentsLink?.classList.contains('active')).toBe(true);
    expect(agentsLink?.getAttribute('aria-current')).toBe('page');
  });

  it('does not leak previous agent project when navigating to another agent detail route', async () => {
    agentsById['agent-2'] = makeAgent({
      id: 'agent-2',
      name: 'worker-beta',
      projectId: '',
    });

    const nav = document.createElement('scion-nav') as ScionNav;
    nav.user = TEST_USER;
    nav.currentPath = '/agents/agent-1';
    document.body.appendChild(nav);

    const detail1 = document.createElement('scion-page-agent-detail') as ScionPageAgentDetail;
    detail1.agentId = 'agent-1';
    document.body.appendChild(detail1);

    await vi.waitFor(() => {
      expect(nav.shadowRoot!.querySelector('[data-testid="nav-project-section"]')).not.toBeNull();
    });

    // Navigate to agent-2 (before detail1 disconnects and after it disconnects)
    nav.currentPath = '/agents/agent-2';
    await nav.updateComplete;
    expect(nav.shadowRoot!.querySelector('[data-testid="nav-project-section"]')).toBeNull();

    detail1.remove();
    const detail2 = document.createElement('scion-page-agent-detail') as ScionPageAgentDetail;
    detail2.agentId = 'agent-2';
    document.body.appendChild(detail2);
    await vi.waitFor(() => {
      expect(fetchedUrls.some((u) => u.endsWith('/api/v1/agents/agent-2'))).toBe(true);
    });
    await nav.updateComplete;

    expect(nav.shadowRoot!.querySelector('[data-testid="nav-project-section"]')).toBeNull();
    expect(sectionTitles(nav)).toContain('Orchestration');
  });

  it('does not leak project nav state if agent detail disconnects while loading', async () => {
    pendingAgentResolvers['agent-1'] = () => {};

    const nav = document.createElement('scion-nav') as ScionNav;
    nav.user = TEST_USER;
    nav.currentPath = '/agents/agent-1';
    document.body.appendChild(nav);

    const detail = document.createElement('scion-page-agent-detail') as ScionPageAgentDetail;
    detail.agentId = 'agent-1';
    document.body.appendChild(detail);
    await nav.updateComplete;

    // User navigates away before agent-1 finishes loading
    detail.remove();
    nav.currentPath = '/brokers';
    await nav.updateComplete;

    // In-flight load resolves after disconnect
    pendingAgentResolvers['agent-1']();
    await vi.waitFor(() => {
      expect(fetchedUrls.some((u) => u.endsWith('/api/v1/projects/proj-alpha'))).toBe(true);
    });
    await nav.updateComplete;

    expect(nav.shadowRoot!.querySelector('[data-testid="nav-project-section"]')).toBeNull();
    expect(sectionTitles(nav)).toContain('Orchestration');
  });
});
