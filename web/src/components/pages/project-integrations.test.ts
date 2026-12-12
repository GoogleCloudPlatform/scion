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
 * Unit tests for Project Integrations (ptone/scion#11652 Phase 1):
 * - Tab registry (`PROJECT_INTEGRATION_TABS`, `parseProjectIntegrationsRoute`)
 * - Legacy `/projects/:id/github` redirect preserving `?tab=` and `?add=` query params
 * - `<scion-page-project-integrations>` shell:
 *   - First enabled tab landing (GitHub) with horizontal top tabs
 *   - Embedded GitHub segmented sub-nav (`Automation`, `Agent Access`, `Connection`)
 *   - Owner/admin-only gate: `project-member` / `project-viewer` receive permission-required
 *     state with zero restricted API calls
 *   - Empty state when no integration tabs apply
 */

import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from 'vitest';
import { html } from 'lit';
import type { Project, ProjectGitHubInfo } from '../../shared/types.js';
import { resetProjectGitHubRequestsForTests } from '../../client/project-github.js';
import { resetProjectNavContextForTests } from '../../client/project-nav-context.js';
import { requestUrl } from '../../client/__fixtures__/request-url.js';
import { resetServerFlagStateForTests } from '../../utils/feature-flags.js';
import { clearProjectGitHubTabsForTests, registerProjectGitHubTab } from './project-github-tabs.js';
import {
  isProjectIntegrationTabId,
  legacyProjectIntegrationRedirect,
  parseProjectIntegrationsRoute,
  PROJECT_INTEGRATION_TABS,
} from './project-integrations-tabs.js';
import type { ScionPageProjectIntegrations } from './project-integrations.js';
import type { ScionPageProjectGithub } from './project-github.js';

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

function makeProject(overrides: Partial<Project> = {}): Project {
  return {
    id: 'proj-int-1',
    name: 'Acme API',
    slug: 'acme-api',
    path: '/tmp/acme-api',
    gitRemote: 'https://github.com/Acme/api.git',
    status: 'active',
    agentCount: 0,
    _capabilities: { actions: ['read', 'update', 'delete', 'manage'] },
    ...overrides,
  };
}

function makeGitHubInfo(overrides?: Partial<ProjectGitHubInfo>): ProjectGitHubInfo {
  return {
    project_id: 'proj-int-1',
    app: {
      configured: true,
      slug: 'scion-bot',
      web_host: 'github.com',
      installation_url: 'https://github.com/apps/scion-bot/installations/new',
    },
    remote: { owner: 'Acme', repo: 'api', on_app_host: true },
    association: {
      installation_id: 4412,
      account_login: 'acme',
      basis: 'admin_binding',
      write_allowed: true,
      bound_by: 'user-1',
      bound_by_name: 'Dana Admin',
      bound_at: '2026-11-20T12:00:00Z',
      authorized: true,
      verified: true,
      error_code: '',
      reason: '',
    },
    status: {
      state: 'ok',
      last_checked: '2026-11-25T10:00:00Z',
    },
    permissions: {
      mode: 'default',
      app_grant_known: true,
      requested: { contents: 'write', pull_requests: 'write', metadata: 'read' },
      app_granted: { contents: 'write', pull_requests: 'write', metadata: 'read' },
      effective: { contents: 'write', pull_requests: 'write', metadata: 'read' },
      capped: [],
      cap_reasons: {},
    },
    can: {
      bind: true,
      unbind: true,
      check: true,
      edit_permissions: true,
      edit_extra_repos: true,
      discover: true,
    },
    ...overrides,
  };
}

describe('project-integrations-tabs registry & routing helpers', () => {
  it('registers the github tab and checks tab visibility by capability and GitHub eligibility', () => {
    expect(PROJECT_INTEGRATION_TABS.map((t) => t.id)).toContain('github');
    expect(isProjectIntegrationTabId('github')).toBe(true);
    expect(isProjectIntegrationTabId('nonexistent')).toBe(false);

    const ghTab = PROJECT_INTEGRATION_TABS.find((t) => t.id === 'github')!;
    expect(ghTab.visible({ canManageProject: true, canShowGitHub: true })).toBe(true);
    expect(ghTab.visible({ canManageProject: false, canShowGitHub: true })).toBe(false);
    expect(ghTab.visible({ canManageProject: true, canShowGitHub: false })).toBe(false);
  });

  it('parses /projects/:id/integrations and /projects/:id/integrations/:tab routes', () => {
    expect(parseProjectIntegrationsRoute('/projects/p-1/integrations')).toEqual({
      projectId: 'p-1',
      tabId: null,
    });
    expect(parseProjectIntegrationsRoute('/projects/p-1/integrations/github')).toEqual({
      projectId: 'p-1',
      tabId: 'github',
    });
    expect(
      parseProjectIntegrationsRoute('/projects/p-1/integrations/github?tab=automation&add=foo')
    ).toEqual({
      projectId: 'p-1',
      tabId: 'github',
    });
    expect(parseProjectIntegrationsRoute('/projects/p%201/integrations/github/')).toEqual({
      projectId: 'p 1',
      tabId: 'github',
    });
    expect(parseProjectIntegrationsRoute('/projects/%E0%A4%A/integrations/github')).toEqual({
      projectId: null,
      tabId: null,
    });
    expect(parseProjectIntegrationsRoute('/projects/p-1/settings')).toEqual({
      projectId: null,
      tabId: null,
    });
  });

  it('redirects legacy /projects/:id/github routes while preserving ?tab= and ?add= query params', () => {
    expect(legacyProjectIntegrationRedirect('/projects/p-1/github')).toBe(
      '/projects/p-1/integrations/github'
    );
    expect(
      legacyProjectIntegrationRedirect('/projects/p-1/github', '?tab=automation&add=github.command')
    ).toBe('/projects/p-1/integrations/github?tab=automation&add=github.command');
    expect(
      legacyProjectIntegrationRedirect('/projects/p-1/github?tab=agent-access&add=github.pr_opened')
    ).toBe('/projects/p-1/integrations/github?tab=agent-access&add=github.pr_opened');
    expect(legacyProjectIntegrationRedirect('/projects/p-1/github/', '?tab=connection')).toBe(
      '/projects/p-1/integrations/github?tab=connection'
    );
    expect(legacyProjectIntegrationRedirect('/projects/%E0%A4%A/github')).toBeNull();
    expect(legacyProjectIntegrationRedirect('/projects/p-1/integrations/github')).toBeNull();
    expect(legacyProjectIntegrationRedirect('/projects/p-1/settings')).toBeNull();
  });
});

describe('scion-page-project-integrations shell', () => {
  beforeAll(async () => {
    await import('./project-integrations.js');
  });

  beforeEach(() => {
    resetProjectGitHubRequestsForTests();
    resetProjectNavContextForTests();
    resetServerFlagStateForTests();
    clearProjectGitHubTabsForTests();
    window.history.replaceState({}, '', '/projects/proj-int-1/integrations');
  });

  afterEach(() => {
    document.body.innerHTML = '';
    resetProjectGitHubRequestsForTests();
    resetProjectNavContextForTests();
    resetServerFlagStateForTests();
    clearProjectGitHubTabsForTests();
    vi.unstubAllGlobals();
  });

  it('lands on the first enabled tab (GitHub) with segmented sub-nav and preserves ?tab= & ?add=', async () => {
    const requestedUrls: string[] = [];
    const project = makeProject();
    const ghInfo = makeGitHubInfo({
      triggers_readiness: {
        ready: true,
        missing_events: [],
        missing_permissions: [],
      },
    });

    registerProjectGitHubTab({
      id: 'automation',
      label: 'Automation',
      order: 10,
      requiresConnection: true,
      render: () => html`<div data-testid="automation-stub">Automation panel</div>`,
    });

    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL) => {
        const url = requestUrl(input);
        requestedUrls.push(url);
        if (url.endsWith('/api/v1/projects/proj-int-1')) {
          return Promise.resolve(jsonResponse(project));
        }
        if (url.endsWith('/api/v1/projects/proj-int-1/github')) {
          return Promise.resolve(jsonResponse(ghInfo));
        }
        return Promise.resolve(jsonResponse({}, 404));
      })
    );

    window.history.replaceState(
      {},
      '',
      '/projects/proj-int-1/integrations/github?tab=connection&add=github.command'
    );
    const el = document.createElement(
      'scion-page-project-integrations'
    ) as ScionPageProjectIntegrations;
    document.body.appendChild(el);

    await vi.waitFor(() => {
      const ghEl = el.shadowRoot?.querySelector(
        'scion-page-project-github'
      ) as ScionPageProjectGithub | null;
      expect(ghEl).not.toBeNull();
      expect(ghEl!.shadowRoot?.querySelector('[data-testid="github-tabs"]')).not.toBeNull();
    });

    // Shell header & top-level horizontal tab bar
    expect(el.shadowRoot!.querySelector('.header h1')?.textContent?.trim()).toBe('Integrations');
    const topTab = el.shadowRoot!.querySelector('[data-testid="project-integrations-tab-github"]');
    expect(topTab?.hasAttribute('active')).toBe(true);

    // Embedded GitHub uses segmented sub-nav (no nested sl-tab-group, no duplicate H1/breadcrumb)
    const ghEl = el.shadowRoot!.querySelector(
      'scion-page-project-github'
    ) as ScionPageProjectGithub;
    expect(ghEl.embedded).toBe(true);
    expect(ghEl.shadowRoot!.querySelector('scion-breadcrumb')).toBeNull();
    expect(ghEl.shadowRoot!.querySelector('.header h1')).toBeNull();
    expect(ghEl.shadowRoot!.querySelector('sl-tab-group')).toBeNull();

    const segBar = ghEl.shadowRoot!.querySelector('[data-testid="github-tabs"]')!;
    expect(segBar.getAttribute('role')).toBe('tablist');

    const labels = Array.from(segBar.querySelectorAll('button[role="tab"]')).map((b) =>
      b.textContent?.trim()
    );
    expect(labels).toEqual(['Automation', 'Agent Access', 'Connection']);

    // Requested ?tab=connection is active
    const connBtn = ghEl.shadowRoot!.querySelector<HTMLButtonElement>(
      '[data-testid="github-tab-connection"]'
    )!;
    expect(connBtn.getAttribute('aria-selected')).toBe('true');

    // Readiness link points to canonical /integrations/github?tab=automation
    const readiness = ghEl.shadowRoot!.querySelector(
      'scion-integration-readiness'
    ) as HTMLElement & {
      updateComplete: Promise<boolean>;
    };
    await readiness.updateComplete;
    const readinessLink = readiness.shadowRoot!.querySelector<HTMLAnchorElement>(
      '[data-testid="integration-readiness-link"]'
    );
    expect(readinessLink?.getAttribute('href')).toBe(
      '/projects/proj-int-1/integrations/github?tab=automation'
    );

    // Clicking Agent Access updates ?tab= while preserving ?add=github.command
    const agentBtn = ghEl.shadowRoot!.querySelector<HTMLButtonElement>(
      '[data-testid="github-tab-agent-access"]'
    )!;
    agentBtn.click();
    await ghEl.updateComplete;
    expect(agentBtn.getAttribute('aria-selected')).toBe('true');
    const params = new URLSearchParams(window.location.search);
    expect(params.get('tab')).toBe('agent-access');
    expect(params.get('add')).toBe('github.command');

    // Shell pre-fetched project and GitHub info once — embedded GitHub did not duplicate requests
    expect(requestedUrls.filter((u) => u.endsWith('/api/v1/projects/proj-int-1'))).toHaveLength(1);
    expect(
      requestedUrls.filter((u) => u.endsWith('/api/v1/projects/proj-int-1/github'))
    ).toHaveLength(1);
  });

  it('redirects legacy /projects/:id/github URL inside shell and preserves query params', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL) => {
        const url = requestUrl(input);
        if (url.endsWith('/api/v1/projects/proj-int-1')) {
          return Promise.resolve(jsonResponse(makeProject()));
        }
        if (url.endsWith('/api/v1/projects/proj-int-1/github')) {
          return Promise.resolve(jsonResponse(makeGitHubInfo()));
        }
        return Promise.resolve(jsonResponse({}, 404));
      })
    );

    window.history.replaceState(
      {},
      '',
      '/projects/proj-int-1/github?tab=connection&add=github.pr_opened'
    );
    const el = document.createElement(
      'scion-page-project-integrations'
    ) as ScionPageProjectIntegrations;
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(window.location.pathname).toBe('/projects/proj-int-1/integrations/github');
    });
    const params = new URLSearchParams(window.location.search);
    expect(params.get('tab')).toBe('connection');
    expect(params.get('add')).toBe('github.pr_opened');
  });

  it('renders a clean permission-required state for project-member and project-viewer without calling restricted APIs', async () => {
    for (const roleCaps of [['read'], []]) {
      const requestedUrls: string[] = [];
      vi.stubGlobal(
        'fetch',
        vi.fn((input: RequestInfo | URL) => {
          const url = requestUrl(input);
          requestedUrls.push(url);
          if (url.endsWith('/api/v1/projects/proj-int-1')) {
            return Promise.resolve(
              jsonResponse(makeProject({ _capabilities: { actions: roleCaps } }))
            );
          }
          return Promise.resolve(jsonResponse({}, 403));
        })
      );

      window.history.replaceState({}, '', '/projects/proj-int-1/integrations/github');
      const el = document.createElement(
        'scion-page-project-integrations'
      ) as ScionPageProjectIntegrations;
      document.body.appendChild(el);

      await vi.waitFor(() => {
        expect(
          el.shadowRoot?.querySelector('[data-testid="integrations-permission-required"]')
        ).not.toBeNull();
      });

      const card = el.shadowRoot!.querySelector(
        '[data-testid="integrations-permission-required"]'
      )!;
      expect(card.textContent).toContain('Permission Required');
      expect(card.querySelector('a.back-link')?.getAttribute('href')).toBe('/projects/proj-int-1');
      // Must NOT issue any /github or other integration API calls
      expect(requestedUrls.some((u) => u.includes('/github'))).toBe(false);
      expect(requestedUrls.some((u) => u.includes('/secrets'))).toBe(false);
      expect(requestedUrls.some((u) => u.includes('/system-one'))).toBe(false);

      el.remove();
      resetProjectNavContextForTests();
    }
  });

  it('renders an empty state with zero /github calls for a hub-managed project without a git remote', async () => {
    const requestedUrls: string[] = [];
    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL) => {
        const url = requestUrl(input);
        requestedUrls.push(url);
        if (url.endsWith('/api/v1/projects/proj-int-1')) {
          return Promise.resolve(jsonResponse(makeProject({ gitRemote: '' })));
        }
        return Promise.resolve(jsonResponse({}, 404));
      })
    );

    const el = document.createElement(
      'scion-page-project-integrations'
    ) as ScionPageProjectIntegrations;
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(
        el.shadowRoot?.querySelector('[data-testid="integrations-empty-state"]')
      ).not.toBeNull();
    });
    expect(requestedUrls.some((u) => u.includes('/github'))).toBe(false);
  });

  it('normalizes unknown tab path segments to the first enabled tab', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL) => {
        const url = requestUrl(input);
        if (url.endsWith('/api/v1/projects/proj-int-1')) {
          return Promise.resolve(jsonResponse(makeProject()));
        }
        if (url.endsWith('/api/v1/projects/proj-int-1/github')) {
          return Promise.resolve(jsonResponse(makeGitHubInfo()));
        }
        return Promise.resolve(jsonResponse({}, 404));
      })
    );

    window.history.replaceState({}, '', '/projects/proj-int-1/integrations/unknown-tab');
    const el = document.createElement(
      'scion-page-project-integrations'
    ) as ScionPageProjectIntegrations;
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(window.location.pathname).toBe('/projects/proj-int-1/integrations/github');
    });
    expect(
      el.shadowRoot
        ?.querySelector('[data-testid="project-integrations-tab-github"]')
        ?.hasAttribute('active')
    ).toBe(true);
  });
});
