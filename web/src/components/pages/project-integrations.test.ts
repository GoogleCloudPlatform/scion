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
import {
  JIRA_INTEGRATION_FLAG,
  PROJECT_SSH_KEY_FLAG,
  resetServerFlagStateForTests,
  SCM_MULTI_PROVIDER_FLAG,
  setFeatureFlag,
  setServerFlags,
  SYSTEM_ONE_FLAG,
} from '../../utils/feature-flags.js';
import {
  buildEvaluationInstanceOptions,
  type ScionProjectSystemIntegrationsTab,
} from './project-integrations-system.js';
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
  it('registers github, scm, jira, and system tabs and checks visibility by capability and eligibility', () => {
    expect(PROJECT_INTEGRATION_TABS.map((t) => t.id)).toEqual(['github', 'scm', 'jira', 'system']);
    expect(isProjectIntegrationTabId('github')).toBe(true);
    expect(isProjectIntegrationTabId('scm')).toBe(true);
    expect(isProjectIntegrationTabId('jira')).toBe(true);
    expect(isProjectIntegrationTabId('system')).toBe(true);
    expect(isProjectIntegrationTabId('nonexistent')).toBe(false);

    const baseCtx = {
      canManageProject: true,
      canShowGitHub: false,
      canShowSCM: false,
      canShowJira: false,
      canShowSystemOne: false,
    };
    const ghTab = PROJECT_INTEGRATION_TABS.find((t) => t.id === 'github')!;
    expect(ghTab.visible({ ...baseCtx, canShowGitHub: true })).toBe(true);
    expect(ghTab.visible({ ...baseCtx, canManageProject: false, canShowGitHub: true })).toBe(false);
    expect(ghTab.visible(baseCtx)).toBe(false);

    const scmTab = PROJECT_INTEGRATION_TABS.find((t) => t.id === 'scm')!;
    expect(scmTab.visible({ ...baseCtx, canShowSCM: true })).toBe(true);
    expect(scmTab.visible({ ...baseCtx, canManageProject: false, canShowSCM: true })).toBe(false);

    const jiraTab = PROJECT_INTEGRATION_TABS.find((t) => t.id === 'jira')!;
    expect(jiraTab.visible({ ...baseCtx, canShowJira: true })).toBe(true);
    expect(jiraTab.visible({ ...baseCtx, canManageProject: false, canShowJira: true })).toBe(false);

    const sysTab = PROJECT_INTEGRATION_TABS.find((t) => t.id === 'system')!;
    expect(sysTab.visible({ ...baseCtx, canShowSystemOne: true })).toBe(true);
    expect(sysTab.visible({ ...baseCtx, canManageProject: false, canShowSystemOne: true })).toBe(
      false
    );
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

  it('redirects legacy /projects/:id/github and /settings?tab=system-one-instances routes without breaking other settings tabs', () => {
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
    expect(
      legacyProjectIntegrationRedirect('/projects/p-1/settings', '?tab=system-one-instances')
    ).toBe('/projects/p-1/integrations/system');
    expect(
      legacyProjectIntegrationRedirect('/projects/p-1/settings?tab=system-one-instances')
    ).toBe('/projects/p-1/integrations/system');
    expect(
      legacyProjectIntegrationRedirect(
        '/projects/p-1/settings?tab=system-one-instances&foo=bar#eval'
      )
    ).toBe('/projects/p-1/integrations/system?foo=bar#eval');
    expect(
      legacyProjectIntegrationRedirect('/projects/p-1/settings', '?tab=system-one-instances#top')
    ).toBe('/projects/p-1/integrations/system#top');
    expect(legacyProjectIntegrationRedirect('/projects/p-1/settings', '?tab=secrets')).toBeNull();
    expect(legacyProjectIntegrationRedirect('/projects/p-1/settings?tab=env-vars')).toBeNull();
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
    localStorage.clear();
    delete window.__SCION_FEATURES__;
    resetProjectGitHubRequestsForTests();
    resetProjectNavContextForTests();
    resetServerFlagStateForTests();
    clearProjectGitHubTabsForTests();
    window.history.replaceState({}, '', '/projects/proj-int-1/integrations');
  });

  afterEach(() => {
    document.body.innerHTML = '';
    localStorage.clear();
    delete window.__SCION_FEATURES__;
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

  it('mounts the Git & SCM tab and routes @manage-secrets to /projects/:id/settings?tab=secrets', async () => {
    setFeatureFlag(PROJECT_SSH_KEY_FLAG, true);
    setFeatureFlag(SCM_MULTI_PROVIDER_FLAG, true);
    setServerFlags({ [SYSTEM_ONE_FLAG]: false });

    const navTargets: string[] = [];
    const onNavClick = (e: Event): void => {
      navTargets.push((e as CustomEvent<{ path: string }>).detail.path);
    };
    window.addEventListener('nav-click', onNavClick);

    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL) => {
        const url = requestUrl(input);
        if (url.endsWith('/api/v1/projects/proj-int-1')) {
          return Promise.resolve(jsonResponse(makeProject({ gitRemote: '' })));
        }
        if (url.endsWith('/api/v1/projects/proj-int-1/secrets')) {
          return Promise.resolve(jsonResponse({ secrets: [] }));
        }
        if (url.endsWith('/api/v1/projects/proj-int-1/git/ssh-key')) {
          return Promise.resolve(jsonResponse({ error: 'Project SSH key not found' }, 404));
        }
        return Promise.resolve(jsonResponse({}, 404));
      })
    );

    window.history.replaceState({}, '', '/projects/proj-int-1/integrations/scm');
    const el = document.createElement(
      'scion-page-project-integrations'
    ) as ScionPageProjectIntegrations;
    document.body.appendChild(el);

    try {
      await vi.waitFor(() => {
        expect(el.shadowRoot?.querySelector('scion-project-git-access-card')).not.toBeNull();
      });
      const card = el.shadowRoot!.querySelector('scion-project-git-access-card')!;
      card.dispatchEvent(new CustomEvent('manage-secrets', { bubbles: true, composed: true }));
      expect(navTargets).toEqual(['/projects/proj-int-1/settings?tab=secrets']);
    } finally {
      window.removeEventListener('nav-click', onNavClick);
    }
  });

  it('hides the Jira tab when GET /api/v1/projects/:id/jira returns 404 and shows it on 200', async () => {
    setServerFlags({ [JIRA_INTEGRATION_FLAG]: true, [SYSTEM_ONE_FLAG]: false });

    // 404 -> Jira tab hidden
    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL) => {
        const url = requestUrl(input);
        if (url.endsWith('/api/v1/projects/proj-int-1')) {
          return Promise.resolve(jsonResponse(makeProject({ gitRemote: '' })));
        }
        if (url.endsWith('/api/v1/projects/proj-int-1/jira')) {
          return Promise.resolve(jsonResponse({ error: 'not found' }, 404));
        }
        return Promise.resolve(jsonResponse({}, 404));
      })
    );

    window.history.replaceState({}, '', '/projects/proj-int-1/integrations/jira');
    const elHidden = document.createElement(
      'scion-page-project-integrations'
    ) as ScionPageProjectIntegrations;
    document.body.appendChild(elHidden);

    await vi.waitFor(() => {
      expect(
        elHidden.shadowRoot?.querySelector('[data-testid="integrations-empty-state"]')
      ).not.toBeNull();
    });
    expect(
      elHidden.shadowRoot?.querySelector('[data-testid="project-integrations-tab-jira"]')
    ).toBeNull();
    elHidden.remove();

    // 200 -> Jira tab visible and mounts scion-project-jira-card
    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL) => {
        const url = requestUrl(input);
        if (url.endsWith('/api/v1/projects/proj-int-1')) {
          return Promise.resolve(jsonResponse(makeProject({ gitRemote: '' })));
        }
        if (url.endsWith('/api/v1/projects/proj-int-1/jira')) {
          return Promise.resolve(
            jsonResponse({
              project_id: 'proj-int-1',
              linked: false,
              bindings: [],
              can_assign: false,
              can_bind: true,
            })
          );
        }
        return Promise.resolve(jsonResponse({}, 404));
      })
    );

    const elShown = document.createElement(
      'scion-page-project-integrations'
    ) as ScionPageProjectIntegrations;
    document.body.appendChild(elShown);

    await vi.waitFor(() => {
      expect(elShown.shadowRoot?.querySelector('scion-project-jira-card')).not.toBeNull();
    });
    expect(
      elShown.shadowRoot
        ?.querySelector('[data-testid="project-integrations-tab-jira"]')
        ?.hasAttribute('active')
    ).toBe(true);
    elShown.remove();
  });

  it('mounts System Integrations with System One Evaluation settings, disables project-scoped instances, and saves via PUT /settings', async () => {
    // Unit-check eligibility helper directly
    const opts = buildEvaluationInstanceOptions(
      ['inst-hub', 'inst-proj', 'inst-both', 'inst-disabled'],
      [
        { name: 'inst-hub', adapter: 'gemini', model: 'flash', enabled: true, secret_scope: 'hub' },
        {
          name: 'inst-proj',
          adapter: 'openai',
          model: 'gpt-4o-mini',
          enabled: true,
          secret_scope: 'project',
        },
        {
          name: 'inst-both',
          adapter: 'anthropic',
          enabled: true,
          secretScope: 'project_or_hub',
        },
        { name: 'inst-disabled', adapter: 'gemini', enabled: false, secret_scope: 'hub' },
      ]
    );
    expect(opts.find((o) => o.name === 'inst-hub')?.eligible).toBe(true);
    expect(opts.find((o) => o.name === 'inst-proj')?.eligible).toBe(false);
    expect(opts.find((o) => o.name === 'inst-proj')?.ineligibleReason).toContain(
      'project-scoped credentials'
    );
    expect(opts.find((o) => o.name === 'inst-both')?.eligible).toBe(false);
    expect(opts.find((o) => o.name === 'inst-disabled')?.eligible).toBe(false);

    setServerFlags({ [SYSTEM_ONE_FLAG]: true });
    let savedBody: Record<string, unknown> | null = null;

    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
        const url = requestUrl(input);
        if (url.endsWith('/api/v1/projects/proj-int-1')) {
          return Promise.resolve(
            jsonResponse(
              makeProject({
                gitRemote: '',
                _capabilities: {
                  actions: ['read', 'update', 'manage', 'manage_system_one_instances'],
                },
              })
            )
          );
        }
        if (url.endsWith('/api/v1/projects/proj-int-1/settings') && init?.method === 'PUT') {
          savedBody = JSON.parse(typeof init.body === 'string' ? init.body : '{}') as Record<
            string,
            unknown
          >;
          return Promise.resolve(jsonResponse(savedBody));
        }
        if (url.endsWith('/api/v1/projects/proj-int-1/settings')) {
          return Promise.resolve(
            jsonResponse({
              systemOneEvaluation: 'users',
              systemOneEvaluationInstances: ['inst-hub'],
              systemOneEvaluationDefaultInstance: 'inst-hub',
            })
          );
        }
        if (url.endsWith('/api/v1/projects/proj-int-1/system-one/instances')) {
          return Promise.resolve(
            jsonResponse({ projectId: 'proj-int-1', instances: ['inst-hub', 'inst-proj'] })
          );
        }
        if (url.endsWith('/api/v1/projects/proj-int-1/system-one/available-instances')) {
          return Promise.resolve(
            jsonResponse({
              projectId: 'proj-int-1',
              instances: [
                {
                  name: 'inst-hub',
                  adapter: 'gemini',
                  model: 'gemini-2.5-flash',
                  enabled: true,
                  secret_scope: 'hub',
                },
                {
                  name: 'inst-proj',
                  adapter: 'openai',
                  model: 'gpt-4o-mini',
                  enabled: true,
                  secret_scope: 'project',
                },
              ],
            })
          );
        }
        return Promise.resolve(jsonResponse({}, 404));
      })
    );

    window.history.replaceState({}, '', '/projects/proj-int-1/integrations/system');
    const el = document.createElement(
      'scion-page-project-integrations'
    ) as ScionPageProjectIntegrations;
    document.body.appendChild(el);

    await vi.waitFor(() => {
      const sysTab = el.shadowRoot?.querySelector(
        'scion-project-system-integrations-tab'
      ) as ScionProjectSystemIntegrationsTab | null;
      expect(sysTab).not.toBeNull();
      expect(
        sysTab!.shadowRoot?.querySelector('[data-testid="system-one-eval-mode"]')
      ).not.toBeNull();
    });

    const sysTab = el.shadowRoot!.querySelector(
      'scion-project-system-integrations-tab'
    ) as ScionProjectSystemIntegrationsTab;
    const root = sysTab.shadowRoot!;

    // Token re-mint hint is visible
    expect(root.querySelector('[data-testid="system-one-eval-token-hint"]')?.textContent).toContain(
      'system_one:evaluate'
    );

    // Project-scoped instance is disabled with reason
    const projRow = root.querySelector('[data-eval-instance="inst-proj"]')!;
    expect(projRow.querySelector('sl-checkbox')?.hasAttribute('disabled')).toBe(true);
    expect(projRow.querySelector('[data-ineligible-reason="inst-proj"]')?.textContent).toContain(
      'project-scoped credentials'
    );

    // Hub-credentialed instance is enabled and checked
    const hubRow = root.querySelector('[data-eval-instance="inst-hub"]')!;
    expect(hubRow.querySelector('sl-checkbox')?.hasAttribute('disabled')).toBe(false);
    expect(hubRow.querySelector('sl-checkbox')?.hasAttribute('checked')).toBe(true);

    // Change mode to users_and_agents and save
    const modeSelect = root.querySelector('[data-testid="system-one-eval-mode"]') as HTMLElement & {
      value: string;
    };
    modeSelect.value = 'users_and_agents';
    modeSelect.dispatchEvent(new Event('sl-change', { bubbles: true, composed: true }));
    await sysTab.updateComplete;

    const saveBtn = root.querySelector<HTMLElement>('[data-testid="system-one-eval-save"]')!;
    saveBtn.click();

    await vi.waitFor(() => {
      expect(root.querySelector('[data-testid="system-one-eval-saved"]')).not.toBeNull();
    });
    expect(savedBody).toEqual({
      systemOneEvaluation: 'users_and_agents',
      systemOneEvaluationInstances: ['inst-hub'],
      systemOneEvaluationDefaultInstance: 'inst-hub',
    });
  });

  it('filters out stale and disabled evaluation instances on save and defaults canEdit to false', async () => {
    await import('./project-integrations-system.js');

    // Default canEdit is false when not bound by host
    const standalone = document.createElement(
      'scion-project-system-integrations-tab'
    ) as ScionProjectSystemIntegrationsTab;
    expect(standalone.canEdit).toBe(false);

    setServerFlags({ [SYSTEM_ONE_FLAG]: true });
    let savedBody: Record<string, unknown> | null = null;

    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
        const url = requestUrl(input);
        if (url.endsWith('/api/v1/projects/proj-int-1')) {
          return Promise.resolve(
            jsonResponse(
              makeProject({
                gitRemote: '',
                _capabilities: {
                  actions: ['read', 'update', 'manage', 'manage_system_one_instances'],
                },
              })
            )
          );
        }
        if (url.endsWith('/api/v1/projects/proj-int-1/settings') && init?.method === 'PUT') {
          savedBody = JSON.parse(typeof init.body === 'string' ? init.body : '{}') as Record<
            string,
            unknown
          >;
          return Promise.resolve(jsonResponse(savedBody));
        }
        if (url.endsWith('/api/v1/projects/proj-int-1/settings')) {
          return Promise.resolve(
            jsonResponse({
              systemOneEvaluation: 'users',
              systemOneEvaluationInstances: ['inst-removed', 'inst-disabled', 'inst-hub'],
              systemOneEvaluationDefaultInstance: 'inst-removed',
            })
          );
        }
        if (url.endsWith('/api/v1/projects/proj-int-1/system-one/instances')) {
          return Promise.resolve(
            jsonResponse({ projectId: 'proj-int-1', instances: ['inst-disabled', 'inst-hub'] })
          );
        }
        if (url.endsWith('/api/v1/projects/proj-int-1/system-one/available-instances')) {
          return Promise.resolve(
            jsonResponse({
              projectId: 'proj-int-1',
              instances: [
                { name: 'inst-hub', adapter: 'gemini', enabled: true, secret_scope: 'hub' },
                { name: 'inst-disabled', adapter: 'openai', enabled: false, secret_scope: 'hub' },
              ],
            })
          );
        }
        return Promise.resolve(jsonResponse({}, 404));
      })
    );

    window.history.replaceState({}, '', '/projects/proj-int-1/integrations/system');
    const el = document.createElement(
      'scion-page-project-integrations'
    ) as ScionPageProjectIntegrations;
    document.body.appendChild(el);

    await vi.waitFor(() => {
      const sysTab = el.shadowRoot?.querySelector(
        'scion-project-system-integrations-tab'
      ) as ScionProjectSystemIntegrationsTab | null;
      expect(sysTab).not.toBeNull();
      expect(
        sysTab!.shadowRoot?.querySelector('[data-testid="system-one-eval-save"]')
      ).not.toBeNull();
    });

    const sysTab = el.shadowRoot!.querySelector(
      'scion-project-system-integrations-tab'
    ) as ScionProjectSystemIntegrationsTab;
    const root = sysTab.shadowRoot!;

    const saveBtn = root.querySelector<HTMLElement>('[data-testid="system-one-eval-save"]')!;
    saveBtn.click();

    await vi.waitFor(() => {
      expect(root.querySelector('[data-testid="system-one-eval-saved"]')).not.toBeNull();
    });
    expect(savedBody).toEqual({
      systemOneEvaluation: 'users',
      systemOneEvaluationInstances: ['inst-hub'],
      systemOneEvaluationDefaultInstance: '',
    });
  });

  it('disables ineligible instances using evaluationEligible and evaluationIneligibleReason before save while preserving stale-default filtering', async () => {
    await import('./project-integrations-system.js');

    // Unit-check the closed-set evaluationEligible + evaluationIneligibleReason fields directly.
    const opts = buildEvaluationInstanceOptions(
      ['inst-hub', 'inst-proj', 'inst-disabled'],
      [
        {
          name: 'inst-hub',
          adapter: 'typesafe',
          model: 'jev-1.14.0',
          enabled: true,
          evaluationEligible: true,
        },
        {
          name: 'inst-proj',
          adapter: 'typesafe',
          model: 'jev-1.14.0',
          enabled: true,
          evaluationEligible: false,
          evaluationIneligibleReason: 'project_scoped_credential',
        },
        {
          name: 'inst-disabled',
          adapter: 'typesafe',
          model: 'jev-1.14.0',
          enabled: false,
          evaluationEligible: false,
          evaluationIneligibleReason: 'disabled',
        },
      ]
    );
    expect(opts.find((o) => o.name === 'inst-hub')).toMatchObject({ eligible: true });
    expect(opts.find((o) => o.name === 'inst-hub')?.ineligibleReason).toBeUndefined();
    expect(opts.find((o) => o.name === 'inst-proj')).toMatchObject({ eligible: false });
    expect(opts.find((o) => o.name === 'inst-proj')?.ineligibleReason).toContain(
      'project-scoped credentials'
    );
    expect(opts.find((o) => o.name === 'inst-disabled')).toMatchObject({ eligible: false });
    expect(opts.find((o) => o.name === 'inst-disabled')?.ineligibleReason).toContain('disabled');

    setServerFlags({ [SYSTEM_ONE_FLAG]: true });
    let savedBody: Record<string, unknown> | null = null;

    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
        const url = requestUrl(input);
        if (url.endsWith('/api/v1/projects/proj-int-1/settings') && init?.method === 'PUT') {
          savedBody = JSON.parse(typeof init.body === 'string' ? init.body : '{}') as Record<
            string,
            unknown
          >;
          return Promise.resolve(jsonResponse(savedBody));
        }
        if (url.endsWith('/api/v1/projects/proj-int-1/settings')) {
          return Promise.resolve(
            jsonResponse({
              systemOneEvaluation: 'users',
              systemOneEvaluationInstances: ['inst-hub', 'inst-proj', 'inst-disabled'],
              systemOneEvaluationDefaultInstance: 'inst-proj',
            })
          );
        }
        if (url.endsWith('/api/v1/projects/proj-int-1/system-one/instances')) {
          return Promise.resolve(
            jsonResponse({
              projectId: 'proj-int-1',
              instances: ['inst-hub', 'inst-proj', 'inst-disabled'],
            })
          );
        }
        if (url.endsWith('/api/v1/projects/proj-int-1/system-one/available-instances')) {
          return Promise.resolve(
            jsonResponse({
              projectId: 'proj-int-1',
              instances: [
                {
                  name: 'inst-hub',
                  adapter: 'typesafe',
                  model: 'jev-1.14.0',
                  enabled: true,
                  evaluationEligible: true,
                },
                {
                  name: 'inst-proj',
                  adapter: 'typesafe',
                  model: 'jev-1.14.0',
                  enabled: true,
                  evaluationEligible: false,
                  evaluationIneligibleReason: 'project_scoped_credential',
                },
                {
                  name: 'inst-disabled',
                  adapter: 'typesafe',
                  model: 'jev-1.14.0',
                  enabled: false,
                  evaluationEligible: false,
                  evaluationIneligibleReason: 'disabled',
                },
              ],
            })
          );
        }
        return Promise.resolve(jsonResponse({}, 404));
      })
    );

    const sysTab = document.createElement(
      'scion-project-system-integrations-tab'
    ) as ScionProjectSystemIntegrationsTab;
    sysTab.projectId = 'proj-int-1';
    sysTab.canEdit = true;
    document.body.appendChild(sysTab);

    await vi.waitFor(() => {
      expect(
        sysTab.shadowRoot?.querySelector('[data-eval-instance="inst-disabled"]')
      ).not.toBeNull();
    });
    const root = sysTab.shadowRoot!;

    // Eligible instance is selectable; ineligible instances are pre-disabled with distinct reasons.
    const hubRow = root.querySelector('[data-eval-instance="inst-hub"]')!;
    expect(hubRow.querySelector('sl-checkbox')?.hasAttribute('disabled')).toBe(false);
    expect(hubRow.querySelector('[data-ineligible-reason="inst-hub"]')).toBeNull();

    const projRow = root.querySelector('[data-eval-instance="inst-proj"]')!;
    expect(projRow.querySelector('sl-checkbox')?.hasAttribute('disabled')).toBe(true);
    expect(projRow.querySelector('[data-ineligible-reason="inst-proj"]')?.textContent).toContain(
      'project-scoped credentials'
    );

    const disabledRow = root.querySelector('[data-eval-instance="inst-disabled"]')!;
    expect(disabledRow.querySelector('sl-checkbox')?.hasAttribute('disabled')).toBe(true);
    expect(
      disabledRow.querySelector('[data-ineligible-reason="inst-disabled"]')?.textContent
    ).toContain('disabled');

    // Stale/ineligible default ("inst-proj") is cleared in the default dropdown and stripped on save.
    const defaultSelect = root.querySelector('[data-testid="system-one-eval-default"]');
    expect(defaultSelect?.getAttribute('value')).toBe('');

    const saveBtn = root.querySelector<HTMLElement>('[data-testid="system-one-eval-save"]')!;
    saveBtn.click();

    await vi.waitFor(() => {
      expect(root.querySelector('[data-testid="system-one-eval-saved"]')).not.toBeNull();
    });
    expect(savedBody).toEqual({
      systemOneEvaluation: 'users',
      systemOneEvaluationInstances: ['inst-hub'],
      systemOneEvaluationDefaultInstance: '',
    });
    sysTab.remove();
  });

  it('preserves in-session GitHub state when switching away to another tab and back', async () => {
    setFeatureFlag(PROJECT_SSH_KEY_FLAG, true);
    setServerFlags({ [SYSTEM_ONE_FLAG]: false });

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
        if (url.endsWith('/api/v1/projects/proj-int-1/git/ssh-key')) {
          return Promise.resolve(jsonResponse({ error: 'Project SSH key not found' }, 404));
        }
        return Promise.resolve(jsonResponse({}, 404));
      })
    );

    window.history.replaceState({}, '', '/projects/proj-int-1/integrations/github');
    const el = document.createElement(
      'scion-page-project-integrations'
    ) as ScionPageProjectIntegrations;
    document.body.appendChild(el);

    await vi.waitFor(() => {
      const ghEl = el.shadowRoot?.querySelector(
        'scion-page-project-github'
      ) as ScionPageProjectGithub | null;
      expect(ghEl).not.toBeNull();
      expect(
        ghEl!.shadowRoot?.querySelector('[data-testid="github-header-connection"]')
      ).not.toBeNull();
    });

    const ghEl = el.shadowRoot!.querySelector(
      'scion-page-project-github'
    ) as ScionPageProjectGithub;
    expect(
      ghEl.shadowRoot!.querySelector('[data-testid="github-header-connection"]')?.textContent
    ).toContain('Connected');

    // Simulate an in-session disconnect mutation on the GitHub card
    const disconnectedInfo = makeGitHubInfo({
      association: {
        installation_id: null,
        account_login: '',
        basis: null,
        write_allowed: false,
        authorized: false,
        verified: true,
        error_code: '',
        reason: '',
      },
    });
    const card = ghEl.shadowRoot!.querySelector('scion-project-github-card')!;
    card.dispatchEvent(
      new CustomEvent('github-info-changed', {
        detail: { info: disconnectedInfo },
        bubbles: true,
        composed: true,
      })
    );
    await ghEl.updateComplete;
    expect(
      ghEl.shadowRoot!.querySelector('[data-testid="github-header-connection"]')?.textContent
    ).toContain('Not connected');

    // Switch to Git & SCM tab, then switch back to GitHub tab
    const tabGroup = el.shadowRoot!.querySelector('[data-testid="project-integrations-tabs"]')!;
    tabGroup.dispatchEvent(
      new CustomEvent('sl-tab-show', { detail: { name: 'scm' }, bubbles: true })
    );
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('scion-project-git-access-card')).not.toBeNull();
    });

    tabGroup.dispatchEvent(
      new CustomEvent('sl-tab-show', { detail: { name: 'github' }, bubbles: true })
    );
    await vi.waitFor(() => {
      const reconnectedGh = el.shadowRoot?.querySelector(
        'scion-page-project-github'
      ) as ScionPageProjectGithub | null;
      expect(reconnectedGh).not.toBeNull();
      expect(
        reconnectedGh!.shadowRoot?.querySelector('[data-testid="github-header-connection"]')
          ?.textContent
      ).toContain('Not connected');
    });
  });

  it('populates the Integrations sidebar entry when an owner deep-links to /projects/:id/settings on a GitHub-only project', async () => {
    await import('./project-settings.js');
    await import('../shared/nav.js');
    setServerFlags({ [SYSTEM_ONE_FLAG]: false });

    const requestedUrls: string[] = [];
    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL) => {
        const url = requestUrl(input);
        requestedUrls.push(url);
        if (url.endsWith('/api/v1/projects/proj-int-1')) {
          return Promise.resolve(jsonResponse(makeProject()));
        }
        if (url.endsWith('/api/v1/projects/proj-int-1/github')) {
          return Promise.resolve(jsonResponse(makeGitHubInfo()));
        }
        return Promise.resolve(
          jsonResponse({ items: [], templates: [], brokers: [], accounts: [] })
        );
      })
    );

    window.history.replaceState({}, '', '/projects/proj-int-1/settings');
    const nav = document.createElement('scion-nav') as HTMLElement & {
      currentPath: string;
      updateComplete: Promise<boolean>;
    };
    nav.currentPath = '/projects/proj-int-1/settings';
    document.body.appendChild(nav);

    const settings = document.createElement('scion-page-project-settings') as HTMLElement & {
      projectId: string;
    };
    settings.projectId = 'proj-int-1';
    document.body.appendChild(settings);

    await vi.waitFor(() => {
      expect(
        nav.shadowRoot?.querySelector('a[href="/projects/proj-int-1/integrations"]')
      ).not.toBeNull();
    });
    settings.remove();
    nav.remove();

    // Non-admin member landing on /projects/:id/settings must NOT trigger /github fetches
    resetProjectGitHubRequestsForTests();
    resetProjectNavContextForTests();
    const memberUrls: string[] = [];
    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL) => {
        const url = requestUrl(input);
        memberUrls.push(url);
        if (url.endsWith('/api/v1/projects/proj-int-1')) {
          return Promise.resolve(
            jsonResponse(makeProject({ _capabilities: { actions: ['read'] } }))
          );
        }
        return Promise.resolve(
          jsonResponse({ items: [], templates: [], brokers: [], accounts: [] })
        );
      })
    );

    const settingsMember = document.createElement('scion-page-project-settings') as HTMLElement & {
      projectId: string;
    };
    settingsMember.projectId = 'proj-int-1';
    document.body.appendChild(settingsMember);
    await vi.waitFor(() => {
      expect(settingsMember.shadowRoot?.querySelector('h1')?.textContent).toContain('Settings');
    });
    expect(memberUrls.some((u) => u.includes('/github'))).toBe(false);
    settingsMember.remove();
  });

  it('surfaces an error instead of wiping allowlisted instances when system-one/instances fails, while tolerating 404 on available-instances', async () => {
    await import('./project-integrations-system.js');

    // 1. allowlist 500 -> renders load error, hides Save button
    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL) => {
        const url = requestUrl(input);
        if (url.endsWith('/api/v1/projects/proj-int-1/settings')) {
          return Promise.resolve(
            jsonResponse({
              systemOneEvaluation: 'users',
              systemOneEvaluationInstances: ['inst-hub'],
            })
          );
        }
        if (url.endsWith('/api/v1/projects/proj-int-1/system-one/instances')) {
          return Promise.resolve(jsonResponse({ error: 'database unavailable' }, 500));
        }
        if (url.endsWith('/api/v1/projects/proj-int-1/system-one/available-instances')) {
          return Promise.resolve(jsonResponse({ projectId: 'proj-int-1', instances: [] }));
        }
        return Promise.resolve(jsonResponse({}, 404));
      })
    );

    const errTab = document.createElement(
      'scion-project-system-integrations-tab'
    ) as ScionProjectSystemIntegrationsTab;
    errTab.projectId = 'proj-int-1';
    errTab.canEdit = true;
    document.body.appendChild(errTab);

    await vi.waitFor(() => {
      expect(errTab.shadowRoot?.querySelector('[role="alert"]')?.textContent).toContain(
        'database unavailable'
      );
    });
    expect(errTab.shadowRoot?.querySelector('[data-testid="system-one-eval-save"]')).toBeNull();
    errTab.remove();

    // 2. allowlist 200 + available-instances 404 -> graceful degradation, allowlisted instance remains selectable
    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL) => {
        const url = requestUrl(input);
        if (url.endsWith('/api/v1/projects/proj-int-1/settings')) {
          return Promise.resolve(
            jsonResponse({
              systemOneEvaluation: 'users',
              systemOneEvaluationInstances: ['inst-hub'],
            })
          );
        }
        if (url.endsWith('/api/v1/projects/proj-int-1/system-one/instances')) {
          return Promise.resolve(
            jsonResponse({ projectId: 'proj-int-1', instances: ['inst-hub'] })
          );
        }
        if (url.endsWith('/api/v1/projects/proj-int-1/system-one/available-instances')) {
          return Promise.resolve(jsonResponse({ error: 'not found' }, 404));
        }
        return Promise.resolve(jsonResponse({}, 404));
      })
    );

    const okTab = document.createElement(
      'scion-project-system-integrations-tab'
    ) as ScionProjectSystemIntegrationsTab;
    okTab.projectId = 'proj-int-1';
    okTab.canEdit = true;
    document.body.appendChild(okTab);

    await vi.waitFor(() => {
      expect(okTab.shadowRoot?.querySelector('[data-eval-instance="inst-hub"]')).not.toBeNull();
    });
    expect(okTab.shadowRoot?.querySelector('[data-testid="system-one-eval-save"]')).not.toBeNull();
    okTab.remove();
  });

  it('resets cached tabs and reloads data when projectId changes on a mounted shell', async () => {
    setServerFlags({ [SYSTEM_ONE_FLAG]: false });
    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL) => {
        const url = requestUrl(input);
        if (url.endsWith('/api/v1/projects/proj-int-1')) {
          return Promise.resolve(
            jsonResponse(makeProject({ id: 'proj-int-1', name: 'Project One' }))
          );
        }
        if (url.endsWith('/api/v1/projects/proj-int-1/github')) {
          return Promise.resolve(
            jsonResponse(
              makeGitHubInfo({
                project_id: 'proj-int-1',
                remote: { owner: 'Acme', repo: 'one', on_app_host: true },
              })
            )
          );
        }
        if (url.endsWith('/api/v1/projects/proj-int-2')) {
          return Promise.resolve(
            jsonResponse(makeProject({ id: 'proj-int-2', name: 'Project Two' }))
          );
        }
        if (url.endsWith('/api/v1/projects/proj-int-2/github')) {
          return Promise.resolve(
            jsonResponse(
              makeGitHubInfo({
                project_id: 'proj-int-2',
                remote: { owner: 'Acme', repo: 'two', on_app_host: true },
              })
            )
          );
        }
        return Promise.resolve(jsonResponse({}, 404));
      })
    );

    window.history.replaceState({}, '', '/projects/proj-int-1/integrations/github');
    const el = document.createElement(
      'scion-page-project-integrations'
    ) as ScionPageProjectIntegrations;
    el.projectId = 'proj-int-1';
    document.body.appendChild(el);

    await vi.waitFor(() => {
      const ghEl = el.shadowRoot?.querySelector(
        'scion-page-project-github'
      ) as ScionPageProjectGithub | null;
      expect(
        ghEl?.shadowRoot?.querySelector('[data-testid="github-header-repo"]')?.textContent
      ).toContain('Acme/one');
    });

    // Switch projectId on the same mounted element
    window.history.replaceState({}, '', '/projects/proj-int-2/integrations/github');
    el.projectId = 'proj-int-2';

    await vi.waitFor(() => {
      const ghEl = el.shadowRoot?.querySelector(
        'scion-page-project-github'
      ) as ScionPageProjectGithub | null;
      expect(
        ghEl?.shadowRoot?.querySelector('[data-testid="github-header-repo"]')?.textContent
      ).toContain('Acme/two');
    });
  });

  it('renders an error state when GET /api/v1/projects/:id returns null project data', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL) => {
        const url = requestUrl(input);
        if (url.endsWith('/api/v1/projects/proj-int-1')) {
          return Promise.resolve(jsonResponse(null));
        }
        return Promise.resolve(jsonResponse({}, 404));
      })
    );

    window.history.replaceState({}, '', '/projects/proj-int-1/integrations');
    const el = document.createElement(
      'scion-page-project-integrations'
    ) as ScionPageProjectIntegrations;
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('.error-details')?.textContent).toContain(
        'Invalid project data received'
      );
    });

    const styles = (el.constructor as typeof ScionPageProjectIntegrations).styles;
    const cssText = Array.isArray(styles)
      ? styles.map((s) => s.cssText).join('\n')
      : styles.cssText;
    expect(cssText).toContain('.state-card > sl-icon');
    expect(cssText).toContain('.state-card.error-card > sl-icon');
    expect(cssText).not.toMatch(/\.state-card\s+sl-icon\b/);
    expect(cssText).not.toMatch(/\.state-card\.error-card\s+sl-icon\b/);

    const card = el.shadowRoot!.querySelector('.state-card.error-card')!;
    const directIcons = Array.from(card.querySelectorAll(':scope > sl-icon'));
    const retryIcon = card.querySelector('sl-button sl-icon');
    expect(directIcons).toHaveLength(1);
    expect(retryIcon).not.toBeNull();
    expect(directIcons).not.toContain(retryIcon);
  });
});
