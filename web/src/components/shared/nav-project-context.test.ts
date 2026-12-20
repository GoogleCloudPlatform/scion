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
 * Tests for the Console & Project Navigation Redesign (ptone/scion#10990):
 * - Separate workspace and project Overview links
 * - In-place MANAGEMENT <-> PROJECT sidebar swap on /projects/:id/* routes
 * - In-sidebar `← All Projects` exit link and active project name (expanded & collapsed)
 * - Feature-flag and capability gating of project nav items
 * - Exact active matching for Overview (/projects/:id) vs sub-pages
 * - Project nav context seeding & deep-link loading
 */

import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from 'vitest';

import { clearAdminStatus } from '../../client/admin-status.js';
import {
  resetProjectGitHubRequestsForTests,
  setProjectGitHubVisibility,
} from '../../client/project-github.js';
import {
  resetProjectNavContextForTests,
  seedProjectNavContext,
  setProjectNavDecisionsCount,
} from '../../client/project-nav-context.js';
import { requestUrl } from '../../client/__fixtures__/request-url.js';
import {
  DECISIONS_FLAG,
  MESSAGE_POLICIES_FLAG,
  resetServerFlagStateForTests,
  setFeatureFlag,
  TRIGGERS_FLAG,
} from '../../utils/feature-flags.js';
import type { Project, User } from '../../shared/types.js';
import type { ScionNav } from './nav.js';

const TEST_USER: User = {
  id: 'u-nav-1',
  email: 'dev@example.com',
  name: 'Dev User',
  role: 'member',
};

function makeProject(overrides: Partial<Project> = {}): Project {
  return {
    id: 'proj-alpha',
    name: 'trigger-demo-frontend',
    slug: 'trigger-demo-frontend',
    path: '/tmp/trigger-demo-frontend',
    status: 'active',
    agentCount: 0,
    _capabilities: {
      actions: ['read', 'update', 'delete', 'manage', 'read_message_policies'],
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

describe('scion-nav contextual project swap (ptone/scion#10990)', () => {
  let fetchedUrls: string[] = [];
  let mockProject: Project | null = null;

  beforeAll(async () => {
    await import('./nav.js');
  });

  beforeEach(() => {
    fetchedUrls = [];
    mockProject = makeProject();
    clearAdminStatus();
    resetProjectGitHubRequestsForTests();
    resetProjectNavContextForTests();
    delete window.__SCION_FEATURES__;
    resetServerFlagStateForTests();

    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL) => {
        const url = requestUrl(input);
        fetchedUrls.push(url);
        if (url.includes('/api/v1/auth/admin-status')) {
          return Promise.resolve(
            new Response(JSON.stringify({ isAdmin: false, isSuperAdmin: false, permissions: [] }), {
              status: 200,
            })
          );
        }
        if (url.match(/\/api\/v1\/projects\/[^/]+$/) && mockProject) {
          return Promise.resolve(new Response(JSON.stringify(mockProject), { status: 200 }));
        }
        if (url.includes('/decisions')) {
          return Promise.resolve(
            new Response(JSON.stringify({ counts: { waitingOnYou: 2, waitingOnOthers: 0 } }), {
              status: 200,
            })
          );
        }
        return Promise.resolve(new Response('{}', { status: 404 }));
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

  it('renders Overview with house icon and aria-current="page" on /', async () => {
    const nav = document.createElement('scion-nav') as ScionNav;
    nav.user = TEST_USER;
    nav.currentPath = '/';
    document.body.appendChild(nav);
    await nav.updateComplete;

    const homeLink = nav.shadowRoot!.querySelector('a.nav-link[href="/"]');
    expect(homeLink?.querySelector('.nav-link-text')?.textContent?.trim()).toBe('Overview');
    expect(homeLink?.querySelector('sl-icon')?.getAttribute('name')).toBe('house');
    expect(homeLink?.classList.contains('active')).toBe(true);
    expect(homeLink?.getAttribute('aria-current')).toBe('page');
  });

  it('swaps Orchestration for PROJECT on /projects/:id and all /projects/:id/* sub-routes, and restores on non-project routes', async () => {
    seedProjectNavContext(makeProject());
    const nav = document.createElement('scion-nav') as ScionNav;
    nav.user = TEST_USER;
    nav.currentPath = '/';
    document.body.appendChild(nav);
    await nav.updateComplete;

    // Outside project: Orchestration present, Project absent
    expect(sectionTitles(nav)).toContain('Orchestration');
    expect(nav.shadowRoot!.querySelector('[data-testid="nav-project-section"]')).toBeNull();

    // Non-project routes keep Orchestration
    for (const nonProjectPath of ['/projects', '/projects/new', '/agents', '/admin/users']) {
      nav.currentPath = nonProjectPath;
      await nav.updateComplete;
      expect(sectionTitles(nav)).toContain('Orchestration');
      expect(nav.shadowRoot!.querySelector('[data-testid="nav-project-section"]')).toBeNull();
    }

    // Inside project and sub-routes: Orchestration replaced by Project
    for (const projectPath of [
      '/projects/proj-alpha',
      '/projects/proj-alpha/decisions',
      '/projects/proj-alpha/triggers',
      '/projects/proj-alpha/integrations',
      '/projects/proj-alpha/integrations/github',
      '/projects/proj-alpha/github',
      '/projects/proj-alpha/message-policies',
      '/projects/proj-alpha/metrics',
      '/projects/proj-alpha/settings',
    ]) {
      nav.currentPath = projectPath;
      await nav.updateComplete;
      expect(sectionTitles(nav)).not.toContain('Orchestration');
      expect(nav.shadowRoot!.querySelector('[data-testid="nav-project-section"]')).not.toBeNull();
    }

    // Returning to / restores Orchestration
    nav.currentPath = '/';
    await nav.updateComplete;
    expect(sectionTitles(nav)).toContain('Orchestration');
    expect(nav.shadowRoot!.querySelector('[data-testid="nav-project-section"]')).toBeNull();
  });

  it('highlights Overview only on exact /projects/:id and highlights sub-pages accurately', async () => {
    seedProjectNavContext(makeProject());
    setFeatureFlag(TRIGGERS_FLAG, true);
    const nav = document.createElement('scion-nav') as ScionNav;
    nav.user = TEST_USER;
    nav.currentPath = '/projects/proj-alpha';
    document.body.appendChild(nav);
    await nav.updateComplete;

    const overviewOnRoot = nav.shadowRoot!.querySelector('a.nav-link[href="/projects/proj-alpha"]');
    expect(overviewOnRoot?.getAttribute('aria-label')).toBe('Project overview');
    expect(nav.shadowRoot!.querySelector('a[href="/"]')?.getAttribute('aria-label')).toBe(
      'Workspace overview'
    );
    expect(overviewOnRoot?.classList.contains('active')).toBe(true);
    expect(overviewOnRoot?.getAttribute('aria-current')).toBe('page');

    // On sub-route /settings, Overview must NOT be active
    nav.currentPath = '/projects/proj-alpha/settings';
    await nav.updateComplete;
    const overviewOnSettings = nav.shadowRoot!.querySelector(
      'a.nav-link[href="/projects/proj-alpha"]'
    );
    const settingsLink = nav.shadowRoot!.querySelector(
      'a.nav-link[href="/projects/proj-alpha/settings"]'
    );
    expect(overviewOnSettings?.classList.contains('active')).toBe(false);
    expect(overviewOnSettings?.getAttribute('aria-current')).toBeNull();
    expect(settingsLink?.classList.contains('active')).toBe(true);
    expect(settingsLink?.getAttribute('aria-current')).toBe('page');
  });

  it('gates Decisions, Triggers, Integrations, Message Policies, and Settings by flags and capabilities', async () => {
    setFeatureFlag(DECISIONS_FLAG, false);
    setProjectGitHubVisibility('proj-alpha', true);
    seedProjectNavContext(makeProject({ _capabilities: { actions: ['read'] } }));
    const nav = document.createElement('scion-nav') as ScionNav;
    nav.user = TEST_USER;
    nav.currentPath = '/projects/proj-alpha';
    document.body.appendChild(nav);
    await nav.updateComplete;

    // Minimal permissions (member/viewer) + all flags off -> only Overview and Metrics
    // (Integrations is owner/admin-only even when GitHub is visible)
    expect(projectSectionLinks(nav)).toEqual([
      '/projects/proj-alpha',
      '/projects/proj-alpha/metrics',
    ]);

    // Turn on all flags + grant owner/admin capabilities + GitHub visibility
    setFeatureFlag(DECISIONS_FLAG, true);
    setFeatureFlag(TRIGGERS_FLAG, true);
    setFeatureFlag(MESSAGE_POLICIES_FLAG, true);
    setProjectGitHubVisibility('proj-alpha', true);
    seedProjectNavContext(
      makeProject({
        _capabilities: { actions: ['read', 'update', 'read_message_policies'] },
      })
    );
    setProjectNavDecisionsCount('proj-alpha', 5);
    await nav.updateComplete;

    expect(projectSectionLinks(nav)).toEqual([
      '/projects/proj-alpha',
      '/projects/proj-alpha/decisions',
      '/projects/proj-alpha/triggers',
      '/projects/proj-alpha/integrations',
      '/projects/proj-alpha/message-policies',
      '/projects/proj-alpha/metrics',
      '/projects/proj-alpha/settings',
    ]);

    const integrationsLink = nav.shadowRoot!.querySelector(
      'a.nav-link[href="/projects/proj-alpha/integrations"]'
    );
    expect(integrationsLink?.querySelector('sl-icon')?.getAttribute('name')).toBe('plug');
    expect(
      nav.shadowRoot!.querySelector('a.nav-link[href="/projects/proj-alpha/github"]')
    ).toBeNull();

    const badge = nav.shadowRoot!.querySelector(
      'a.nav-link[href="/projects/proj-alpha/decisions"] [data-nav-badge]'
    );
    expect(badge?.textContent?.trim()).toBe('5');
  });

  it('renders All Projects exit link and active project name in expanded and collapsed rail modes', async () => {
    seedProjectNavContext(makeProject({ name: 'trigger-demo-frontend' }));
    setFeatureFlag(DECISIONS_FLAG, true);
    setProjectNavDecisionsCount('proj-alpha', 2);

    const nav = document.createElement('scion-nav') as ScionNav;
    nav.user = TEST_USER;
    nav.currentPath = '/projects/proj-alpha';
    document.body.appendChild(nav);
    await nav.updateComplete;

    const backLink = nav.shadowRoot!.querySelector<HTMLAnchorElement>(
      '[data-testid="nav-all-projects"]'
    );
    expect(backLink?.getAttribute('href')).toBe('/projects');
    expect(backLink?.querySelector('sl-icon')?.getAttribute('name')).toBe('arrow-left');
    expect(backLink?.querySelector('.nav-link-text')?.textContent?.trim()).toBe('All Projects');

    const nameEl = nav.shadowRoot!.querySelector('[data-testid="nav-project-name"]');
    expect(nameEl?.textContent?.trim()).toBe('trigger-demo-frontend');
    const titleEl = nav.shadowRoot!.querySelector('.project-section-title');
    expect(titleEl?.getAttribute('title')).toBe('trigger-demo-frontend');
    expect(nav.shadowRoot!.querySelector('.project-section .nav-group-rule')).toBeNull();

    // Collapse to icon rail
    nav.collapsed = true;
    await nav.updateComplete;

    expect(nav.shadowRoot!.querySelector('.project-section .nav-group-rule')).not.toBeNull();
    const backTooltip = nav.shadowRoot!.querySelector('.project-section > sl-tooltip');
    expect(backTooltip?.getAttribute('content')).toBe('All Projects');
    expect(backTooltip?.hasAttribute('disabled')).toBe(false);
    expect(backLink?.getAttribute('aria-label')).toBe('All Projects');

    // Decisions tooltip includes badge count in collapsed mode
    const decisionsTooltip = nav.shadowRoot!.querySelector(
      'a.nav-link[href="/projects/proj-alpha/decisions"]'
    )?.parentElement;
    expect(decisionsTooltip?.tagName.toLowerCase()).toBe('sl-tooltip');
    expect(decisionsTooltip?.getAttribute('content')).toBe('Decisions (2)');
  });

  it('fetches project metadata on deep link when not seeded, and skips duplicate fetch when seeded', async () => {
    // Deep link to /projects/proj-alpha/triggers without project-detail mounted
    const nav = document.createElement('scion-nav') as ScionNav;
    nav.user = TEST_USER;
    nav.currentPath = '/projects/proj-alpha/triggers';
    document.body.appendChild(nav);

    await vi.waitFor(() => {
      expect(
        nav.shadowRoot!.querySelector('[data-testid="nav-project-name"]')?.textContent?.trim()
      ).toBe('trigger-demo-frontend');
    });
    expect(
      nav.shadowRoot!.querySelector('a.nav-link[href="/projects/proj-alpha/settings"]')
    ).not.toBeNull();
    const projectFetches = fetchedUrls.filter((u) => u.endsWith('/api/v1/projects/proj-alpha'));
    expect(projectFetches).toHaveLength(1);
    nav.remove();

    // Seeded project skips extra fetch
    resetProjectNavContextForTests();
    fetchedUrls = [];
    seedProjectNavContext(makeProject({ name: 'seeded-project' }));
    const navSeeded = document.createElement('scion-nav') as ScionNav;
    navSeeded.user = TEST_USER;
    navSeeded.currentPath = '/projects/proj-alpha';
    document.body.appendChild(navSeeded);
    await navSeeded.updateComplete;

    expect(
      navSeeded.shadowRoot!.querySelector('[data-testid="nav-project-name"]')?.textContent?.trim()
    ).toBe('seeded-project');
    expect(fetchedUrls.filter((u) => u.endsWith('/api/v1/projects/proj-alpha'))).toHaveLength(0);
  });

  it('shows only the total agent count on the Agents nav item and tooltip', async () => {
    const { stateManager } = await import('../../client/state.js');
    const counts = vi
      .spyOn(stateManager, 'dashboardCounts', 'get')
      .mockReturnValue({ projects: 4, agents: 33, running: 6 });
    const nav = document.createElement('scion-nav') as ScionNav;
    nav.user = TEST_USER;
    try {
      document.body.appendChild(nav);
      await nav.updateComplete;
      const agentsTotal = () =>
        nav.shadowRoot!.querySelector('a[href="/agents"] .nav-total')?.textContent;
      const agentsTooltip = () =>
        nav
          .shadowRoot!.querySelector('a[href="/agents"]')
          ?.closest('sl-tooltip')
          ?.getAttribute('content');
      const projectsTotal = () =>
        nav.shadowRoot!.querySelector('a[href="/projects"] .nav-total')?.textContent;
      const projectsTooltip = () =>
        nav
          .shadowRoot!.querySelector('a[href="/projects"]')
          ?.closest('sl-tooltip')
          ?.getAttribute('content');

      expect(projectsTotal()).toBe('4');
      expect(projectsTooltip()).toBe('Projects · 4');
      expect(agentsTotal()).toBe('33');
      expect(agentsTotal()).not.toContain('running');
      expect(agentsTooltip()).toBe('Agents · 33');

      counts.mockReturnValue({ projects: 4, agents: 33, running: 1 });
      stateManager.dispatchEvent(new Event('agents-updated'));
      await nav.updateComplete;
      expect(agentsTotal()).toBe('33');
      expect(agentsTooltip()).toBe('Agents · 33');

      counts.mockReturnValue({ projects: 4, agents: 12, running: 1 });
      stateManager.dispatchEvent(new Event('agents-updated'));
      await nav.updateComplete;
      expect(agentsTotal()).toBe('12');
      expect(agentsTooltip()).toBe('Agents · 12');

      counts.mockReturnValue({});
      stateManager.dispatchEvent(new Event('agents-updated'));
      await nav.updateComplete;
      expect(agentsTotal()).toBeUndefined();
      expect(agentsTooltip()).toBe('Agents');
    } finally {
      nav.remove();
      counts.mockRestore();
    }
  });
});
