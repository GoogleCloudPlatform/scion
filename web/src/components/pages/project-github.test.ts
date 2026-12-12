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
 * Tests for Project GitHub page shell (M1.5):
 * - Route renders `/projects/{id}/github` and page title
 * - Shared status header (connected repo, App handle, status/auth mapping, readiness/routing placeholders)
 * - Tabs (Agent access, Connection) and clean tab extension point
 * - Disconnected projects land on Connection with other tabs disabled ("connect first")
 * - Gate: hidden when remote is not on App host or App is not configured (ungated by hub.github_triggers)
 * - Transient read-model failures (5xx / network error) show retryable error state, not 404
 * - Sidebar nav entry (both fetch and visibility-event paths) and Project Detail header button
 * - Project Settings one-line link (connected / Not connected — Set up → / hidden)
 */

import { describe, it, expect, beforeAll, beforeEach, afterEach, vi } from 'vitest';
import { html } from 'lit';
import type { ProjectGitHubInfo } from '../../shared/types.js';
import {
  resetProjectGitHubRequestsForTests,
  setProjectGitHubVisibility,
} from '../../client/project-github.js';
import {
  resetProjectNavContextForTests,
  seedProjectNavContext,
} from '../../client/project-nav-context.js';
import { resetServerFlagStateForTests, setServerFlags } from '../../utils/feature-flags.js';
import {
  clearProjectGitHubTabsForTests,
  registerProjectGitHubTab,
  type ScionPageProjectGithub,
} from './project-github.js';
import type { ScionNav } from '../shared/nav.js';
import type { ScionPageProjectDetail } from './project-detail.js';
import type { ScionPageProjectSettings } from './project-settings.js';
import type { ScionApp } from '../app-shell.js';

vi.mock('../shared/confirm-dialog.js', () => ({
  showConfirm: vi.fn(),
}));

import { showConfirm } from '../shared/confirm-dialog.js';

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

function makeProjectGitHub(overrides?: Partial<ProjectGitHubInfo>): ProjectGitHubInfo {
  return {
    project_id: 'proj-gh-1',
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

const GITHUB_PROJECT = {
  id: 'proj-gh-1',
  name: 'Acme API',
  slug: 'acme-api',
  gitRemote: 'https://github.com/Acme/api.git',
  status: 'active',
  _capabilities: { actions: ['read', 'update', 'manage'] },
};

function stubProjectFetch(
  githubInfo: ProjectGitHubInfo | null,
  project = GITHUB_PROJECT
): ReturnType<typeof vi.fn> {
  const fetchMock = vi.fn().mockImplementation((url: string | URL | Request) => {
    const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
    if (path.endsWith(`/api/v1/projects/${project.id}/github`)) {
      if (!githubInfo) {
        return Promise.resolve(jsonResponse({ message: 'not found' }, 404));
      }
      return Promise.resolve(jsonResponse(githubInfo));
    }
    if (path.includes('/settings/resolved')) {
      return Promise.resolve(jsonResponse({ project: {}, settings: {} }));
    }
    if (path.includes('/agents')) {
      return Promise.resolve(jsonResponse({ agents: [] }));
    }
    if (path.match(/\/api\/v1\/projects\/[^/]+(\?.*)?$/)) {
      return Promise.resolve(jsonResponse(project));
    }
    return Promise.resolve(jsonResponse({}));
  });
  vi.stubGlobal('fetch', fetchMock);
  return fetchMock;
}

async function flushMicrotasks(): Promise<void> {
  for (let i = 0; i < 6; i++) {
    await Promise.resolve();
  }
}

describe('Project GitHub page shell (M1.5)', () => {
  beforeAll(async () => {
    await Promise.all([
      import('./project-github.js'),
      import('../shared/nav.js'),
      import('./project-detail.js'),
      import('./project-settings.js'),
      import('../app-shell.js'),
    ]);
  }, 30_000);

  beforeEach(() => {
    clearProjectGitHubTabsForTests();
    resetProjectGitHubRequestsForTests();
    resetServerFlagStateForTests();
    delete window.__SCION_FEATURES__;
    window.history.replaceState({}, '', '/projects/proj-gh-1/github');
  });

  afterEach(() => {
    clearProjectGitHubTabsForTests();
    resetProjectGitHubRequestsForTests();
    vi.restoreAllMocks();
    document.body.innerHTML = '';
  });

  it('renders status header and Agent access + Connection tabs for a connected project even with hub.github_triggers off', async () => {
    setServerFlags({ 'hub.github_triggers': false });
    stubProjectFetch(makeProjectGitHub());

    const el = document.createElement('scion-page-project-github') as ScionPageProjectGithub;
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-testid="github-status-header"]')).not.toBeNull();
    });
    await el.updateComplete;

    const root = el.shadowRoot!;
    expect(root.querySelector('scion-page-404')).toBeNull();

    // Shared status header contents
    const header = root.querySelector('[data-testid="github-status-header"]')!;
    expect(header.textContent).toContain('Connected');
    expect(header.querySelector('.status-dot.ok')).not.toBeNull();
    expect(root.querySelector('[data-testid="github-header-repo"]')?.textContent).toContain(
      'Acme/api'
    );
    expect(root.querySelector('[data-testid="github-header-app"]')?.textContent).toContain(
      '@scion-bot'
    );
    expect(root.querySelector('[data-testid="github-header-readiness"]')).not.toBeNull();
    expect(root.querySelector('[data-testid="github-header-routing"]')).not.toBeNull();

    // Tabs: Agent access (active by default) and Connection, no Automation stub
    const agentTab = root.querySelector('[data-testid="github-tab-agent-access"]');
    const connTab = root.querySelector('[data-testid="github-tab-connection"]');
    expect(agentTab).not.toBeNull();
    expect(connTab).not.toBeNull();
    expect(root.querySelector('[data-testid="github-tab-automation"]')).toBeNull();
    expect(agentTab!.hasAttribute('active')).toBe(true);
    expect(agentTab!.hasAttribute('disabled')).toBe(false);
    expect(connTab!.hasAttribute('disabled')).toBe(false);

    // Extracted components mounted in each tab panel
    const agentCard = root.querySelector(
      '[data-testid="github-panel-agent-access"] scion-project-github-card'
    );
    const connCard = root.querySelector(
      '[data-testid="github-panel-connection"] scion-project-github-card'
    );
    expect(agentCard?.getAttribute('section')).toBe('permissions');
    expect(connCard?.getAttribute('section')).toBe('connection');
  });

  it('maps header status consistently for unchecked, missing status, unverified, not authorized, degraded, and error states', async () => {
    const cases: Array<{
      name: string;
      overrides: Partial<ProjectGitHubInfo>;
      wantText: string;
      wantDotClass: string;
    }> = [
      {
        name: 'unchecked status',
        overrides: {
          status: { state: 'unchecked', last_checked: '' },
        },
        wantText: 'Unchecked',
        wantDotClass: 'disconnected',
      },
      {
        name: 'missing status',
        overrides: {
          status: null,
        },
        wantText: 'Unchecked',
        wantDotClass: 'disconnected',
      },
      {
        name: 'unverified association',
        overrides: {
          association: {
            installation_id: 4412,
            account_login: 'acme',
            basis: null,
            write_allowed: false,
            authorized: false,
            verified: false,
            error_code: 'association_unverified',
            reason: 'Could not verify',
          },
        },
        wantText: 'Unverified',
        wantDotClass: 'disconnected',
      },
      {
        name: 'unauthorized association',
        overrides: {
          association: {
            installation_id: 4412,
            account_login: 'acme',
            basis: null,
            write_allowed: false,
            authorized: false,
            verified: true,
            error_code: 'association_unauthorized',
            reason: 'Creator lacks access',
          },
        },
        wantText: 'Not authorized',
        wantDotClass: 'error',
      },
      {
        name: 'degraded status',
        overrides: {
          status: { state: 'degraded', last_checked: '2026-11-25T10:00:00Z' },
        },
        wantText: 'Degraded',
        wantDotClass: 'degraded',
      },
      {
        name: 'error status',
        overrides: {
          status: { state: 'error', last_checked: '2026-11-25T10:00:00Z' },
        },
        wantText: 'Error',
        wantDotClass: 'error',
      },
    ];

    for (const tc of cases) {
      resetProjectGitHubRequestsForTests();
      stubProjectFetch(makeProjectGitHub(tc.overrides));

      const el = document.createElement('scion-page-project-github') as ScionPageProjectGithub;
      document.body.appendChild(el);
      await vi.waitFor(() => {
        expect(
          el.shadowRoot?.querySelector('[data-testid="github-header-connection"]')
        ).not.toBeNull();
      });
      await el.updateComplete;

      const connEl = el.shadowRoot!.querySelector('[data-testid="github-header-connection"]')!;
      expect(connEl.textContent?.trim(), tc.name).toBe(tc.wantText);
      expect(connEl.querySelector(`.status-dot.${tc.wantDotClass}`), tc.name).not.toBeNull();
      expect(connEl.querySelector('.status-dot.ok'), tc.name).toBeNull();
      el.remove();
    }
  });

  it('lands disconnected projects on Connection with other tabs disabled ("connect first")', async () => {
    window.history.replaceState({}, '', '/projects/proj-gh-1/github?tab=agent-access');
    stubProjectFetch(
      makeProjectGitHub({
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
        status: null,
      })
    );

    const el = document.createElement('scion-page-project-github') as ScionPageProjectGithub;
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-testid="github-tabs"]')).not.toBeNull();
    });
    await el.updateComplete;

    const root = el.shadowRoot!;
    expect(root.querySelector('[data-testid="github-header-connection"]')?.textContent).toContain(
      'Not connected'
    );

    const agentTab = root.querySelector('[data-testid="github-tab-agent-access"]')!;
    const connTab = root.querySelector('[data-testid="github-tab-connection"]')!;
    expect(connTab.hasAttribute('active')).toBe(true);
    expect(connTab.hasAttribute('disabled')).toBe(false);
    expect(agentTab.hasAttribute('active')).toBe(false);
    expect(agentTab.hasAttribute('disabled')).toBe(true);
    expect(agentTab.textContent).toContain('connect first');
  });

  it('supports registering an extension tab (e.g. M5.1 Automation) and disables it while disconnected', async () => {
    registerProjectGitHubTab({
      id: 'automation',
      label: 'Automation',
      order: 10,
      requiresConnection: true,
      render: () => html`<div data-testid="ext-automation">Automation body</div>`,
    });

    stubProjectFetch(
      makeProjectGitHub({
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
      })
    );

    const el = document.createElement('scion-page-project-github') as ScionPageProjectGithub;
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-testid="github-tab-automation"]')).not.toBeNull();
    });

    const autoTab = el.shadowRoot!.querySelector('[data-testid="github-tab-automation"]')!;
    expect(autoTab.hasAttribute('disabled')).toBe(true);
    expect(autoTab.textContent).toContain('connect first');
    expect(
      el.shadowRoot!.querySelector('[data-testid="github-tab-connection"]')?.hasAttribute('active')
    ).toBe(true);
  });

  it('reactively renders and activates a lower-order tab registered after initial render', async () => {
    stubProjectFetch(makeProjectGitHub());

    const el = document.createElement('scion-page-project-github') as ScionPageProjectGithub;
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(
        el.shadowRoot?.querySelector('[data-testid="github-tab-agent-access"]')
      ).not.toBeNull();
    });
    expect(el.shadowRoot!.querySelector('[data-testid="github-tab-automation"]')).toBeNull();
    expect(
      el
        .shadowRoot!.querySelector('[data-testid="github-tab-agent-access"]')
        ?.hasAttribute('active')
    ).toBe(true);

    // Register Automation after the page has already rendered
    registerProjectGitHubTab({
      id: 'automation',
      label: 'Automation',
      order: 10,
      requiresConnection: true,
      render: () => html`<div data-testid="late-automation">Late automation</div>`,
    });

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-testid="github-tab-automation"]')).not.toBeNull();
    });
    await el.updateComplete;
    expect(
      el.shadowRoot!.querySelector('[data-testid="github-tab-automation"]')?.hasAttribute('active')
    ).toBe(true);
    expect(el.shadowRoot!.querySelector('[data-testid="late-automation"]')).not.toBeNull();
  });

  it('renders no Automation tab and makes zero trigger or preset requests when hub.github_triggers is off', async () => {
    setServerFlags({ 'hub.triggers': true, 'hub.github_triggers': false });
    const fetchMock = stubProjectFetch(makeProjectGitHub());

    const el = document.createElement('scion-page-project-github') as ScionPageProjectGithub;
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-testid="github-tabs"]')).not.toBeNull();
    });
    await el.updateComplete;

    expect(el.shadowRoot!.querySelector('[data-testid="github-tab-automation"]')).toBeNull();
    expect(el.shadowRoot!.querySelector('scion-github-automation-tab')).toBeNull();

    const requestedUrls = fetchMock.mock.calls.map(([url]) =>
      typeof url === 'string' ? url : url instanceof URL ? url.pathname : (url as Request).url
    );
    expect(
      requestedUrls.some((u) => u.includes('/triggers') || u.includes('/trigger-presets'))
    ).toBe(false);
  });

  it('keeps ?tab=<id> in sync via replaceState on tab changes, header readiness switch, and restores on popstate', async () => {
    registerProjectGitHubTab({
      id: 'automation',
      label: 'Automation',
      order: 10,
      requiresConnection: true,
      render: () => html`<div data-testid="sync-automation">Automation body</div>`,
    });
    stubProjectFetch(makeProjectGitHub());

    window.history.replaceState({}, '', '/projects/proj-gh-1/github?ref=header');
    const replaceSpy = vi.spyOn(window.history, 'replaceState');

    const el = document.createElement('scion-page-project-github') as ScionPageProjectGithub;
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-testid="github-tab-automation"]')).not.toBeNull();
    });
    await el.updateComplete;

    // 1. Clicking/showing another tab updates ?tab= via replaceState while preserving other params
    const tabGroup = el.shadowRoot!.querySelector('[data-testid="github-tabs"]')!;
    tabGroup.dispatchEvent(
      new CustomEvent('sl-tab-show', { detail: { name: 'connection' }, bubbles: true })
    );
    await el.updateComplete;

    expect(
      el.shadowRoot!.querySelector('[data-testid="github-tab-connection"]')?.hasAttribute('active')
    ).toBe(true);
    expect(window.location.search).toBe('?ref=header&tab=connection');
    expect(replaceSpy).toHaveBeenCalled();

    // 2. Header readiness link switching to Automation uses the same mechanism (select-github-tab)
    const readinessSlot = el.shadowRoot!.querySelector('[data-testid="github-header-readiness"]')!;
    readinessSlot.dispatchEvent(
      new CustomEvent('select-github-tab', {
        detail: { tab: 'automation' },
        bubbles: true,
        composed: true,
      })
    );
    await el.updateComplete;

    expect(
      el.shadowRoot!.querySelector('[data-testid="github-tab-automation"]')?.hasAttribute('active')
    ).toBe(true);
    expect(window.location.search).toBe('?ref=header&tab=automation');

    // 3. Browser Back / popstate restores the tab from ?tab= (and defaults when absent)
    window.history.replaceState({}, '', '/projects/proj-gh-1/github?tab=agent-access');
    window.dispatchEvent(new PopStateEvent('popstate'));
    await el.updateComplete;

    expect(
      el
        .shadowRoot!.querySelector('[data-testid="github-tab-agent-access"]')
        ?.hasAttribute('active')
    ).toBe(true);

    window.history.replaceState({}, '', '/projects/proj-gh-1/github');
    window.dispatchEvent(new PopStateEvent('popstate'));
    await el.updateComplete;

    expect(
      el.shadowRoot!.querySelector('[data-testid="github-tab-automation"]')?.hasAttribute('active')
    ).toBe(true);
  });

  it('renders 404 when the project remote is not on the App host', async () => {
    stubProjectFetch(
      makeProjectGitHub({
        remote: { owner: 'Acme', repo: 'api', on_app_host: false },
      })
    );

    const el = document.createElement('scion-page-project-github') as ScionPageProjectGithub;
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('scion-page-404')).not.toBeNull();
    });
    expect(el.shadowRoot?.querySelector('[data-testid="github-tabs"]')).toBeNull();
  });

  it('renders 404 when the GitHub App is not configured', async () => {
    stubProjectFetch(
      makeProjectGitHub({
        app: { configured: false, slug: '', web_host: 'github.com' },
      })
    );

    const el = document.createElement('scion-page-project-github') as ScionPageProjectGithub;
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('scion-page-404')).not.toBeNull();
    });
    expect(el.shadowRoot?.querySelector('[data-testid="github-tabs"]')).toBeNull();
  });

  it('shows a retryable error state (not 404) on 5xx or network failures from the read model', async () => {
    // 500 error -> error state with Retry -> Retry recovers on 200
    let githubAttempts = 0;
    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string | URL | Request) => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
        if (path.endsWith('/api/v1/projects/proj-gh-1/github')) {
          githubAttempts++;
          if (githubAttempts === 1) {
            return Promise.resolve(jsonResponse({ message: 'upstream unavailable' }, 503));
          }
          return Promise.resolve(jsonResponse(makeProjectGitHub()));
        }
        return Promise.resolve(jsonResponse(GITHUB_PROJECT));
      })
    );

    const el503 = document.createElement('scion-page-project-github') as ScionPageProjectGithub;
    document.body.appendChild(el503);
    await vi.waitFor(() => {
      expect(el503.shadowRoot?.querySelector('.error-state')).not.toBeNull();
    });
    expect(el503.shadowRoot?.querySelector('scion-page-404')).toBeNull();
    expect(el503.shadowRoot?.querySelector('.error-details')?.textContent).toContain(
      'upstream unavailable'
    );

    const retryBtn = el503.shadowRoot!.querySelector('.error-state sl-button') as HTMLElement;
    expect(retryBtn).not.toBeNull();
    retryBtn.click();
    await vi.waitFor(() => {
      expect(
        el503.shadowRoot?.querySelector('[data-testid="github-status-header"]')
      ).not.toBeNull();
    });
    expect(el503.shadowRoot?.querySelector('.error-state')).toBeNull();
    el503.remove();

    // Network rejection -> error state (not 404)
    resetProjectGitHubRequestsForTests();
    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string | URL | Request) => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
        if (path.endsWith('/api/v1/projects/proj-gh-1/github')) {
          return Promise.reject(new TypeError('Failed to fetch'));
        }
        return Promise.resolve(jsonResponse(GITHUB_PROJECT));
      })
    );

    const elNet = document.createElement('scion-page-project-github') as ScionPageProjectGithub;
    document.body.appendChild(elNet);
    await vi.waitFor(() => {
      expect(elNet.shadowRoot?.querySelector('.error-state')).not.toBeNull();
    });
    expect(elNet.shadowRoot?.querySelector('scion-page-404')).toBeNull();
    expect(elNet.shadowRoot?.querySelector('.error-details')?.textContent).toContain(
      'Failed to fetch'
    );
  });

  it('registers GitHub page title in scion-app for /projects/:id/github', async () => {
    stubProjectFetch(makeProjectGitHub());
    const app = document.createElement('scion-app') as ScionApp;
    app.currentPath = '/projects/proj-gh-1/github';
    document.body.appendChild(app);
    await app.updateComplete;

    const header = app.shadowRoot?.querySelector('scion-header') as
      | (HTMLElement & { pageTitle: string })
      | null;
    expect(header?.pageTitle).toBe('GitHub');
  });

  it('shows the contextual Integrations nav entry in scion-nav for owners/admins only when remote is on App host and App is configured', async () => {
    resetProjectNavContextForTests();
    stubProjectFetch(makeProjectGitHub());
    const nav = document.createElement('scion-nav') as ScionNav;
    nav.currentPath = '/projects/proj-gh-1/integrations/github';
    document.body.appendChild(nav);

    await vi.waitFor(() => {
      expect(
        nav.shadowRoot?.querySelector('a[href="/projects/proj-gh-1/integrations"]')
      ).not.toBeNull();
    });
    const link = nav.shadowRoot!.querySelector('a[href="/projects/proj-gh-1/integrations"]')!;
    expect(link.classList.contains('active')).toBe(true);
    expect(link.textContent).toContain('Integrations');
    expect(link.querySelector('sl-icon')?.getAttribute('name')).toBe('plug');
    expect(nav.shadowRoot?.querySelector('a[href="/projects/proj-gh-1/github"]')).toBeNull();

    // Leaving project routes hides the contextual section
    nav.currentPath = '/projects';
    await nav.updateComplete;
    expect(nav.shadowRoot?.querySelector('[data-testid="nav-project-section"]')).toBeNull();
    nav.remove();

    // Member/viewer capability gate: Integrations must remain hidden even when GitHub is visible
    resetProjectGitHubRequestsForTests();
    resetProjectNavContextForTests();
    seedProjectNavContext({
      ...GITHUB_PROJECT,
      path: '/tmp/acme-api',
      agentCount: 0,
      _capabilities: { actions: ['read'] },
    });
    setProjectGitHubVisibility('proj-gh-1', true);
    const navMember = document.createElement('scion-nav') as ScionNav;
    navMember.currentPath = '/projects/proj-gh-1';
    document.body.appendChild(navMember);
    await navMember.updateComplete;
    expect(
      navMember.shadowRoot?.querySelector('a[href="/projects/proj-gh-1/integrations"]')
    ).toBeNull();
    expect(navMember.shadowRoot?.querySelector('a[href="/projects/proj-gh-1/github"]')).toBeNull();
    navMember.remove();

    // Negative fetch path: mount on /projects/proj-gh-1/integrations/github so nav resolves via project context
    resetProjectGitHubRequestsForTests();
    resetProjectNavContextForTests();
    const fetchMockHidden = stubProjectFetch(
      makeProjectGitHub({
        app: { configured: false, slug: '', web_host: 'github.com' },
      })
    );
    const navHiddenFetch = document.createElement('scion-nav') as ScionNav;
    navHiddenFetch.currentPath = '/projects/proj-gh-1/integrations/github';
    document.body.appendChild(navHiddenFetch);
    await vi.waitFor(() => {
      expect(fetchMockHidden).toHaveBeenCalledWith(
        expect.stringContaining('/projects/proj-gh-1/github'),
        expect.anything()
      );
    });
    await flushMicrotasks();
    await navHiddenFetch.updateComplete;
    expect(
      navHiddenFetch.shadowRoot?.querySelector('a[href="/projects/proj-gh-1/integrations"]')
    ).toBeNull();
    navHiddenFetch.remove();

    // Negative visibility-event path: mount on /projects/proj-gh-1 with owner caps and toggle event
    resetProjectGitHubRequestsForTests();
    resetProjectNavContextForTests();
    seedProjectNavContext({
      ...GITHUB_PROJECT,
      path: '/tmp/acme-api',
      agentCount: 0,
    });
    const navHiddenEvent = document.createElement('scion-nav') as ScionNav;
    navHiddenEvent.currentPath = '/projects/proj-gh-1';
    document.body.appendChild(navHiddenEvent);
    await navHiddenEvent.updateComplete;

    setProjectGitHubVisibility('proj-gh-1', false);
    await navHiddenEvent.updateComplete;
    expect(
      navHiddenEvent.shadowRoot?.querySelector('a[href="/projects/proj-gh-1/integrations"]')
    ).toBeNull();

    // Positive then negative toggle via event
    setProjectGitHubVisibility('proj-gh-1', true);
    await navHiddenEvent.updateComplete;
    expect(
      navHiddenEvent.shadowRoot?.querySelector('a[href="/projects/proj-gh-1/integrations"]')
    ).not.toBeNull();

    setProjectGitHubVisibility('proj-gh-1', false);
    await navHiddenEvent.updateComplete;
    expect(
      navHiddenEvent.shadowRoot?.querySelector('a[href="/projects/proj-gh-1/integrations"]')
    ).toBeNull();
  });

  it('resolves GitHub visibility on project-detail for sidebar nav without rendering a duplicate header button', async () => {
    resetProjectNavContextForTests();
    window.history.replaceState({}, '', '/projects/proj-gh-1');
    class MockEventSource {
      addEventListener(): void {}
      removeEventListener(): void {}
      close(): void {}
    }
    vi.stubGlobal('EventSource', MockEventSource);

    // Visible case: project-detail resolves GitHub visibility -> sidebar shows Integrations, header has no duplicate button
    stubProjectFetch(makeProjectGitHub());
    const nav = document.createElement('scion-nav') as ScionNav;
    nav.currentPath = '/projects/proj-gh-1';
    document.body.appendChild(nav);

    const detail = document.createElement('scion-page-project-detail') as ScionPageProjectDetail;
    detail.projectId = 'proj-gh-1';
    document.body.appendChild(detail);

    await vi.waitFor(() => {
      expect(
        nav.shadowRoot?.querySelector('a[href="/projects/proj-gh-1/integrations"]')
      ).not.toBeNull();
    });
    expect(detail.shadowRoot?.querySelector('[data-github-link]')).toBeNull();
    detail.remove();
    nav.remove();

    // Hidden case (remote not on App host): wait deterministically on the /github fetch
    resetProjectGitHubRequestsForTests();
    resetProjectNavContextForTests();
    const fetchMockHidden = stubProjectFetch(
      makeProjectGitHub({
        remote: { owner: 'Acme', repo: 'api', on_app_host: false },
      })
    );
    const navHidden = document.createElement('scion-nav') as ScionNav;
    navHidden.currentPath = '/projects/proj-gh-1';
    document.body.appendChild(navHidden);

    const detailHidden = document.createElement(
      'scion-page-project-detail'
    ) as ScionPageProjectDetail;
    detailHidden.projectId = 'proj-gh-1';
    document.body.appendChild(detailHidden);
    await vi.waitFor(() => {
      expect(fetchMockHidden).toHaveBeenCalledWith(
        expect.stringContaining('/projects/proj-gh-1/github'),
        expect.anything()
      );
    });
    await flushMicrotasks();
    await detailHidden.updateComplete;
    await navHidden.updateComplete;
    expect(detailHidden.shadowRoot?.querySelector('[data-github-link]')).toBeNull();
    expect(
      navHidden.shadowRoot?.querySelector('a[href="/projects/proj-gh-1/integrations"]')
    ).toBeNull();
    detailHidden.remove();
    navHidden.remove();
  });

  it('renders a one-line GitHub link in Project Settings (connected, disconnected, and hidden states)', async () => {
    // Connected
    stubProjectFetch(makeProjectGitHub());
    const settingsConn = document.createElement(
      'scion-page-project-settings'
    ) as ScionPageProjectSettings;
    settingsConn.projectId = 'proj-gh-1';
    document.body.appendChild(settingsConn);

    await vi.waitFor(() => {
      expect(
        settingsConn.shadowRoot?.querySelector('[data-testid="project-settings-github-link"]')
      ).not.toBeNull();
    });
    const connBlock = settingsConn.shadowRoot!.querySelector(
      '[data-testid="project-settings-github-link"]'
    )!;
    expect(connBlock.textContent?.replace(/\s+/g, ' ')).toContain(
      'GitHub: connected to Acme/api — Manage →'
    );
    const manageLink = settingsConn.shadowRoot!.querySelector(
      '[data-testid="project-settings-github-manage-link"]'
    ) as HTMLAnchorElement;
    expect(manageLink.getAttribute('href')).toBe('/projects/proj-gh-1/github');
    expect(settingsConn.shadowRoot!.querySelector('scion-project-github-card')).toBeNull();
    settingsConn.remove();

    // Disconnected
    resetProjectGitHubRequestsForTests();
    stubProjectFetch(
      makeProjectGitHub({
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
      })
    );
    const settingsDisconn = document.createElement(
      'scion-page-project-settings'
    ) as ScionPageProjectSettings;
    settingsDisconn.projectId = 'proj-gh-1';
    document.body.appendChild(settingsDisconn);

    await vi.waitFor(() => {
      expect(
        settingsDisconn.shadowRoot?.querySelector(
          '[data-testid="project-settings-github-connect-link"]'
        )
      ).not.toBeNull();
    });
    const disconnBlock = settingsDisconn.shadowRoot!.querySelector(
      '[data-testid="project-settings-github-link"]'
    )!;
    expect(disconnBlock.textContent?.replace(/\s+/g, ' ')).toContain(
      'GitHub: Not connected — Set up →'
    );
    settingsDisconn.remove();

    // Hidden when App not configured: wait deterministically on the /github fetch
    resetProjectGitHubRequestsForTests();
    const fetchMockHidden = stubProjectFetch(
      makeProjectGitHub({
        app: { configured: false, slug: '', web_host: 'github.com' },
      })
    );
    const settingsHidden = document.createElement(
      'scion-page-project-settings'
    ) as ScionPageProjectSettings;
    settingsHidden.projectId = 'proj-gh-1';
    document.body.appendChild(settingsHidden);
    await vi.waitFor(() => {
      expect(fetchMockHidden).toHaveBeenCalledWith(
        expect.stringContaining('/projects/proj-gh-1/github'),
        expect.anything()
      );
    });
    await flushMicrotasks();
    await settingsHidden.updateComplete;
    expect(
      settingsHidden.shadowRoot?.querySelector('[data-testid="project-settings-github-link"]')
    ).toBeNull();
  });

  it('updates header and tab enablement when binding and removing on the Connection tab (github-info-changed round trip)', async () => {
    vi.mocked(showConfirm).mockResolvedValue(true);
    let currentInfo = makeProjectGitHub({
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
      status: null,
    });

    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string | URL | Request, init?: RequestInit) => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
        if (init?.method === 'PUT' && path.includes('/github-installation')) {
          currentInfo = makeProjectGitHub();
          return Promise.resolve(jsonResponse({ project_id: 'proj-gh-1', installation_id: 4412 }));
        }
        if (init?.method === 'DELETE' && path.includes('/github-installation')) {
          currentInfo = makeProjectGitHub({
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
            status: null,
          });
          return Promise.resolve(jsonResponse({ status: 'removed' }));
        }
        if (path.includes('/api/v1/github-app/installations')) {
          return Promise.resolve(
            jsonResponse({
              installations: [
                {
                  installation_id: 4412,
                  account_login: 'acme',
                  account_type: 'Organization',
                  app_id: 1,
                  status: 'active',
                },
              ],
              total: 1,
            })
          );
        }
        if (path.endsWith('/api/v1/projects/proj-gh-1/github')) {
          return Promise.resolve(jsonResponse(currentInfo));
        }
        return Promise.resolve(jsonResponse(GITHUB_PROJECT));
      })
    );

    const el = document.createElement('scion-page-project-github') as ScionPageProjectGithub;
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-testid="github-tabs"]')).not.toBeNull();
    });
    await el.updateComplete;

    const root = el.shadowRoot!;
    expect(
      root.querySelector('[data-testid="github-tab-agent-access"]')?.hasAttribute('disabled')
    ).toBe(true);
    expect(root.querySelector('[data-testid="github-header-connection"]')?.textContent).toContain(
      'Not connected'
    );

    // Click Bind installation inside the Connection panel's card
    const connCard = root.querySelector(
      '[data-testid="github-panel-connection"] scion-project-github-card'
    ) as HTMLElement;
    await vi.waitFor(() => {
      expect(
        connCard.shadowRoot?.querySelector('[data-testid="github-bind-button"]')
      ).not.toBeNull();
    });
    (
      connCard.shadowRoot!.querySelector('[data-testid="github-bind-button"]') as HTMLElement
    ).click();

    // Header transitions to Connected and Agent access tab becomes enabled
    await vi.waitFor(() => {
      expect(
        root.querySelector('[data-testid="github-tab-agent-access"]')?.hasAttribute('disabled')
      ).toBe(false);
      expect(
        root.querySelector('[data-testid="github-header-connection"]')?.textContent?.trim()
      ).toBe('Connected');
    });

    // Click Remove inside the Connection panel's card -> returns to Connection & disables Agent access
    await vi.waitFor(() => {
      expect(
        connCard.shadowRoot?.querySelector('[data-testid="github-remove-button"]')
      ).not.toBeNull();
    });
    (
      connCard.shadowRoot!.querySelector('[data-testid="github-remove-button"]') as HTMLElement
    ).click();

    await vi.waitFor(() => {
      expect(
        root.querySelector('[data-testid="github-tab-agent-access"]')?.hasAttribute('disabled')
      ).toBe(true);
      expect(
        root.querySelector('[data-testid="github-tab-connection"]')?.hasAttribute('active')
      ).toBe(true);
      expect(
        root.querySelector('[data-testid="github-header-connection"]')?.textContent?.trim()
      ).toBe('Not connected');
    });
  });

  it('makes zero GET /github requests for a project without a git remote (detail, settings, and nav)', async () => {
    const noRemoteProject = {
      id: 'proj-no-remote',
      name: 'Hub Workspace',
      slug: 'hub-workspace',
      status: 'active',
      _capabilities: { actions: ['read', 'update', 'manage'] },
    };

    class MockEventSource {
      addEventListener(): void {}
      removeEventListener(): void {}
      close(): void {}
    }
    vi.stubGlobal('EventSource', MockEventSource);

    const requestedUrls: string[] = [];
    const fetchMock = vi.fn().mockImplementation((url: string | URL | Request) => {
      const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
      requestedUrls.push(path);
      if (path.includes('/settings/resolved')) {
        return Promise.resolve(jsonResponse({ project: {}, settings: {} }));
      }
      if (path.includes('/agents')) {
        return Promise.resolve(jsonResponse({ agents: [] }));
      }
      if (path.match(/\/api\/v1\/projects\/proj-no-remote(\?.*)?$/)) {
        return Promise.resolve(jsonResponse(noRemoteProject));
      }
      return Promise.resolve(jsonResponse({}));
    });
    vi.stubGlobal('fetch', fetchMock);

    // 1. Project Detail page
    window.history.replaceState({}, '', '/projects/proj-no-remote');
    const detail = document.createElement('scion-page-project-detail') as ScionPageProjectDetail;
    detail.projectId = 'proj-no-remote';
    document.body.appendChild(detail);
    await vi.waitFor(() => {
      expect(detail.shadowRoot?.textContent).toContain('Hub Workspace');
    });
    await flushMicrotasks();
    await detail.updateComplete;
    expect(detail.shadowRoot?.querySelector('[data-github-link]')).toBeNull();
    detail.remove();

    // 2. Project Settings page
    const settings = document.createElement(
      'scion-page-project-settings'
    ) as ScionPageProjectSettings;
    settings.projectId = 'proj-no-remote';
    document.body.appendChild(settings);
    await vi.waitFor(() => {
      expect(settings.shadowRoot?.textContent).toContain('Hub Workspace Settings');
    });
    await flushMicrotasks();
    await settings.updateComplete;
    expect(
      settings.shadowRoot?.querySelector('[data-testid="project-settings-github-link"]')
    ).toBeNull();
    settings.remove();

    // 3. Sidebar nav on project detail path: swaps in PROJECT section, omits GitHub link, zero /github fetches
    resetProjectGitHubRequestsForTests();
    const nav = document.createElement('scion-nav') as ScionNav;
    nav.currentPath = '/projects/proj-no-remote';
    document.body.appendChild(nav);
    await nav.updateComplete;
    await flushMicrotasks();
    await nav.updateComplete;
    expect(nav.shadowRoot?.querySelector('[data-testid="nav-project-section"]')).not.toBeNull();
    expect(nav.shadowRoot?.querySelector('a[href="/projects/proj-no-remote/github"]')).toBeNull();
    nav.remove();

    expect(requestedUrls.filter((u) => u.includes('/github'))).toEqual([]);
  });

  it('hides the header readiness slot when triggers_readiness is absent', async () => {
    stubProjectFetch(makeProjectGitHub());

    const el = document.createElement('scion-page-project-github') as ScionPageProjectGithub;
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-testid="github-status-header"]')).not.toBeNull();
    });
    await el.updateComplete;

    const slot = el.shadowRoot!.querySelector('[data-testid="github-header-readiness"]')!;
    expect(slot.hasAttribute('hidden')).toBe(true);
    expect(slot.querySelector('scion-integration-readiness')).toBeNull();
  });

  it('renders the header readiness summary without the Automation link when no automation tab is registered', async () => {
    stubProjectFetch(
      makeProjectGitHub({
        triggers_readiness: {
          ready: false,
          missing_events: ['issue_comment'],
          missing_permissions: ['issues:write', 'pull_requests:write'],
        },
      })
    );

    const el = document.createElement('scion-page-project-github') as ScionPageProjectGithub;
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('scion-integration-readiness')).not.toBeNull();
    });
    await el.updateComplete;

    const slot = el.shadowRoot!.querySelector('[data-testid="github-header-readiness"]')!;
    expect(slot.hasAttribute('hidden')).toBe(false);

    const renderer = slot.querySelector('scion-integration-readiness') as HTMLElement & {
      updateComplete: Promise<boolean>;
    };
    await renderer.updateComplete;

    const summary = renderer.shadowRoot!.querySelector(
      '[data-testid="integration-readiness-summary"]'
    )!;
    expect(summary.getAttribute('data-state')).toBe('missing');
    expect(
      renderer.shadowRoot!.querySelector('[data-testid="integration-readiness-summary-text"]')
        ?.textContent
    ).toBe('Missing 1 event, 2 permissions');

    // Until M5.1 registers the automation tab, no Automation link is shown.
    expect(
      renderer.shadowRoot!.querySelector('[data-testid="integration-readiness-link"]')
    ).toBeNull();
  });

  it('shows the Automation link and switches tabs on plain click, while letting modified/middle clicks through', async () => {
    registerProjectGitHubTab({
      id: 'automation',
      label: 'Automation',
      order: 10,
      requiresConnection: true,
      render: () => html`<div data-testid="automation-panel">Automation content</div>`,
    });

    stubProjectFetch(
      makeProjectGitHub({
        triggers_readiness: {
          ready: true,
          missing_events: [],
          missing_permissions: [],
        },
      })
    );

    window.history.replaceState({}, '', '/projects/proj-gh-1/github?tab=connection');
    const el = document.createElement('scion-page-project-github') as ScionPageProjectGithub;
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('scion-integration-readiness')).not.toBeNull();
    });
    await el.updateComplete;

    const connTab = el.shadowRoot!.querySelector('[data-testid="github-tab-connection"]')!;
    expect(connTab.hasAttribute('active')).toBe(true);

    const renderer = el.shadowRoot!.querySelector('scion-integration-readiness') as HTMLElement & {
      updateComplete: Promise<boolean>;
    };
    await renderer.updateComplete;
    const link = renderer.shadowRoot!.querySelector(
      '[data-testid="integration-readiness-link"]'
    ) as HTMLAnchorElement;
    expect(link).not.toBeNull();
    expect(link.getAttribute('href')).toBe('/projects/proj-gh-1/github?tab=automation');
    expect(link.textContent?.trim()).toBe('Automation →');

    // Ctrl, Cmd (meta), Shift, and middle-clicks must not call preventDefault or switch tabs.
    const modifiedCases: Array<{ name: string; init: MouseEventInit }> = [
      { name: 'ctrl+click', init: { button: 0, ctrlKey: true } },
      { name: 'meta+click', init: { button: 0, metaKey: true } },
      { name: 'shift+click', init: { button: 0, shiftKey: true } },
      { name: 'middle-click', init: { button: 1 } },
    ];
    for (const tc of modifiedCases) {
      const ev = new MouseEvent('click', {
        bubbles: true,
        composed: true,
        cancelable: true,
        ...tc.init,
      });
      link.dispatchEvent(ev);
      await el.updateComplete;
      expect(ev.defaultPrevented, tc.name).toBe(false);
      expect(connTab.hasAttribute('active'), tc.name).toBe(true);
    }

    // Reset URL after HappyDOM's native anchor navigation during un-prevented modified clicks,
    // then verify plain primary click calls preventDefault, switches tabs, and syncs ?tab=automation.
    window.history.replaceState({}, '', '/projects/proj-gh-1/github?tab=connection');
    const plainClick = new MouseEvent('click', {
      bubbles: true,
      composed: true,
      cancelable: true,
      button: 0,
    });
    link.dispatchEvent(plainClick);
    await el.updateComplete;

    expect(plainClick.defaultPrevented).toBe(true);
    const autoTab = el.shadowRoot!.querySelector('[data-testid="github-tab-automation"]')!;
    expect(autoTab.hasAttribute('active')).toBe(true);
    expect(window.location.search).toBe('?tab=automation');
    await renderer.updateComplete;
    expect(
      renderer.shadowRoot!.querySelector('[data-testid="integration-readiness-link"]')
    ).toBeNull();
  });

  it('hides the Automation readiness link on the Automation tab and when disconnected, and shows it on Agent access and Connection tabs', async () => {
    registerProjectGitHubTab({
      id: 'automation',
      label: 'Automation',
      order: 10,
      requiresConnection: true,
      render: () => html`<div data-testid="automation-panel">Automation content</div>`,
    });

    stubProjectFetch(
      makeProjectGitHub({
        triggers_readiness: {
          ready: true,
          missing_events: [],
          missing_permissions: [],
        },
      })
    );

    window.history.replaceState({}, '', '/projects/proj-gh-1/github');
    const el = document.createElement('scion-page-project-github') as ScionPageProjectGithub;
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('scion-integration-readiness')).not.toBeNull();
    });
    await el.updateComplete;

    const renderer = el.shadowRoot!.querySelector('scion-integration-readiness') as HTMLElement & {
      updateComplete: Promise<boolean>;
    };
    await renderer.updateComplete;

    // Default tab is Automation when connected -> link is hidden
    expect(
      el.shadowRoot!.querySelector('[data-testid="github-tab-automation"]')!.hasAttribute('active')
    ).toBe(true);
    expect(
      renderer.shadowRoot!.querySelector('[data-testid="integration-readiness-link"]')
    ).toBeNull();

    // Switch to Agent access -> link is shown and clicking it switches back to Automation
    const tabGroup = el.shadowRoot!.querySelector('[data-testid="github-tabs"]')!;
    tabGroup.dispatchEvent(
      new CustomEvent('sl-tab-show', {
        detail: { name: 'agent-access' },
        bubbles: true,
        composed: true,
      })
    );
    await el.updateComplete;
    await renderer.updateComplete;

    const accessLink = renderer.shadowRoot!.querySelector(
      '[data-testid="integration-readiness-link"]'
    ) as HTMLAnchorElement | null;
    expect(accessLink).not.toBeNull();
    expect(accessLink!.textContent?.trim()).toBe('Automation →');
    accessLink!.dispatchEvent(
      new MouseEvent('click', { bubbles: true, composed: true, cancelable: true, button: 0 })
    );
    await el.updateComplete;
    await renderer.updateComplete;
    expect(
      el.shadowRoot!.querySelector('[data-testid="github-tab-automation"]')!.hasAttribute('active')
    ).toBe(true);
    expect(
      renderer.shadowRoot!.querySelector('[data-testid="integration-readiness-link"]')
    ).toBeNull();

    // Switch to Connection -> link is shown and clicking it switches back to Automation
    tabGroup.dispatchEvent(
      new CustomEvent('sl-tab-show', {
        detail: { name: 'connection' },
        bubbles: true,
        composed: true,
      })
    );
    await el.updateComplete;
    await renderer.updateComplete;

    const connLink = renderer.shadowRoot!.querySelector(
      '[data-testid="integration-readiness-link"]'
    ) as HTMLAnchorElement | null;
    expect(connLink).not.toBeNull();
    connLink!.dispatchEvent(
      new MouseEvent('click', { bubbles: true, composed: true, cancelable: true, button: 0 })
    );
    await el.updateComplete;
    await renderer.updateComplete;
    expect(
      el.shadowRoot!.querySelector('[data-testid="github-tab-automation"]')!.hasAttribute('active')
    ).toBe(true);
    expect(
      renderer.shadowRoot!.querySelector('[data-testid="integration-readiness-link"]')
    ).toBeNull();

    // Disconnected project -> link is hidden even on Connection tab
    el.remove();
    stubProjectFetch(
      makeProjectGitHub({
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
        status: null,
        triggers_readiness: {
          ready: false,
          missing_events: ['issues'],
          missing_permissions: [],
        },
      })
    );
    window.history.replaceState({}, '', '/projects/proj-gh-1/github');
    const disconnectedEl = document.createElement(
      'scion-page-project-github'
    ) as ScionPageProjectGithub;
    document.body.appendChild(disconnectedEl);
    await vi.waitFor(() => {
      expect(
        disconnectedEl.shadowRoot?.querySelector('scion-integration-readiness')
      ).not.toBeNull();
    });
    await disconnectedEl.updateComplete;
    const discRenderer = disconnectedEl.shadowRoot!.querySelector(
      'scion-integration-readiness'
    ) as HTMLElement & { updateComplete: Promise<boolean> };
    await discRenderer.updateComplete;
    expect(
      discRenderer.shadowRoot!.querySelector('[data-testid="integration-readiness-link"]')
    ).toBeNull();
  });

  it('renders the Connection tab with both §3.5 paths for a non-admin project reader on an unassociated project with no admin API calls', async () => {
    const requestedUrls: string[] = [];
    const readerInfo = makeProjectGitHub({
      app: {
        configured: true,
        slug: 'scion-bot',
        web_host: 'github.com',
      },
      remote: { owner: 'Acme', repo: 'api', on_app_host: true },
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
      status: null,
      can: {
        bind: false,
        unbind: false,
        check: false,
        edit_permissions: false,
        edit_extra_repos: false,
        discover: false,
      },
    });
    const readerProject = {
      ...GITHUB_PROJECT,
      _capabilities: { actions: ['read'] },
    };

    const fetchMock = vi
      .fn()
      .mockImplementation((url: string | URL | Request, init?: RequestInit) => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
        requestedUrls.push(`${init?.method ?? 'GET'} ${path}`);
        if (path.endsWith(`/api/v1/projects/${readerProject.id}/github`)) {
          return Promise.resolve(jsonResponse(readerInfo));
        }
        if (path.match(/\/api\/v1\/projects\/[^/]+(\?.*)?$/)) {
          return Promise.resolve(jsonResponse(readerProject));
        }
        return Promise.resolve(jsonResponse({}));
      });
    vi.stubGlobal('fetch', fetchMock);

    const el = document.createElement('scion-page-project-github') as ScionPageProjectGithub;
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-testid="github-status-header"]')).not.toBeNull();
    });
    await el.updateComplete;

    const connTab = el.shadowRoot!.querySelector('[data-testid="github-tab-connection"]')!;
    expect(connTab.hasAttribute('active')).toBe(true);

    const connCard = el.shadowRoot!.querySelector(
      '[data-testid="github-panel-connection"] scion-project-github-card'
    ) as HTMLElement & { updateComplete: Promise<boolean> };
    expect(connCard).not.toBeNull();
    await connCard.updateComplete;

    const cardRoot = connCard.shadowRoot!;
    expect(cardRoot.querySelector('[data-testid="github-how-to-connect"]')).not.toBeNull();
    expect(
      cardRoot.querySelector('[data-testid="github-connect-option-admin"]')?.textContent
    ).toContain('scion project github bind --project acme-api');
    expect(
      cardRoot.querySelector('[data-testid="github-connect-option-creator"]')?.textContent
    ).toContain("Only the project creator's token counts.");
    expect(cardRoot.querySelector('[data-testid="github-bind-button"]')).toBeNull();
    expect(requestedUrls.some((u) => u.includes('/api/v1/github-app/installations'))).toBe(false);
    expect(requestedUrls.some((u) => u.includes('/discover'))).toBe(false);
  });

  it('shows association and readiness in the header consistent with the Connection tab (M5.3b)', async () => {
    setServerFlags({ 'hub.triggers': true, 'hub.github_triggers': true });
    const info = makeProjectGitHub({
      triggers_readiness: {
        ready: false,
        missing_events: ['pull_request_review'],
        missing_permissions: ['issues:write'],
      },
    });
    stubProjectFetch(info);

    const el = document.createElement('scion-page-project-github') as ScionPageProjectGithub;
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(
        el.shadowRoot?.querySelector('[data-testid="github-header-association"]')
      ).not.toBeNull();
    });
    await el.updateComplete;

    const assocEl = el.shadowRoot!.querySelector('[data-testid="github-header-association"]')!;
    expect(assocEl.textContent).toContain('acme · #4412');
    expect(assocEl.textContent).toContain('Bound by Dana Admin');

    // Connection tab renders the same association basis
    const connCard = el.shadowRoot!.querySelector(
      '[data-testid="github-panel-connection"] scion-project-github-card'
    ) as HTMLElement & { updateComplete: Promise<boolean> };
    await connCard.updateComplete;
    expect(connCard.shadowRoot!.textContent).toContain('Bound by Dana Admin');

    // Header readiness uses the M1.4 shared renderer with the same readiness payload
    const readinessEl = el.shadowRoot!.querySelector(
      '[data-testid="github-header-readiness"] scion-integration-readiness'
    ) as HTMLElement & { readiness?: unknown; compact?: boolean };
    expect(readinessEl).not.toBeNull();
    expect(readinessEl.compact).toBe(true);
    expect(readinessEl.readiness).toEqual(info.triggers_readiness);
  });

  it('populates header routing summary and multi-project warning from Automation tab settings event when flag is on, and hides it when flag is off (M5.3b)', async () => {
    setServerFlags({ 'hub.triggers': true, 'hub.github_triggers': true });
    stubProjectFetch(makeProjectGitHub());

    const el = document.createElement('scion-page-project-github') as ScionPageProjectGithub;
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-testid="github-tabs"]')).not.toBeNull();
    });
    await el.updateComplete;

    const tabGroup = el.shadowRoot!.querySelector('[data-testid="github-tabs"]')!;
    // Primary project routing
    tabGroup.dispatchEvent(
      new CustomEvent('github-trigger-settings-changed', {
        detail: {
          settings: {
            unmatched_command_reply: false,
            unmatched_command_text: '',
            readiness: { ready: true },
            routing: {
              primary_project: { id: 'proj-gh-1', name: 'api' },
              is_primary: true,
              other_projects: ['api-staging'],
              status: 'ok',
            },
          },
        },
        bubbles: true,
        composed: true,
      })
    );
    await el.updateComplete;

    const routingSlot = el.shadowRoot!.querySelector('[data-testid="github-header-routing"]')!;
    expect(routingSlot.hasAttribute('hidden')).toBe(false);
    expect(
      el.shadowRoot!.querySelector('[data-testid="github-header-routing-text"]')?.textContent
    ).toContain('Events for Acme/api go to api (primary project)');

    // Multi-project warning
    tabGroup.dispatchEvent(
      new CustomEvent('github-trigger-settings-changed', {
        detail: {
          settings: {
            unmatched_command_reply: false,
            unmatched_command_text: '',
            readiness: { ready: true },
            routing: {
              primary_project: null,
              is_primary: false,
              other_projects: ['api-staging'],
              status: 'none',
            },
            warnings: ['multi_project_repo'],
          },
        },
        bubbles: true,
        composed: true,
      })
    );
    await el.updateComplete;

    expect(
      el.shadowRoot!.querySelector('[data-testid="github-header-routing-warning"]')?.textContent
    ).toContain('Multiple projects share Acme/api');

    // Single candidate (status === 'none', primary_project null, other_projects empty) -> "go to this project"
    tabGroup.dispatchEvent(
      new CustomEvent('github-trigger-settings-changed', {
        detail: {
          settings: {
            unmatched_command_reply: false,
            unmatched_command_text: '',
            readiness: { ready: true },
            routing: {
              primary_project: null,
              is_primary: false,
              other_projects: [],
              status: 'none',
            },
          },
        },
        bubbles: true,
        composed: true,
      })
    );
    await el.updateComplete;

    expect(
      el.shadowRoot!.querySelector('[data-testid="github-header-routing"]')?.hasAttribute('hidden')
    ).toBe(false);
    expect(
      el.shadowRoot!.querySelector('[data-testid="github-header-routing-text"]')?.textContent
    ).toContain('Events for Acme/api go to this project');

    // Non-candidate project (empty status, primary_project null, other_projects empty) -> routing hidden
    tabGroup.dispatchEvent(
      new CustomEvent('github-trigger-settings-changed', {
        detail: {
          settings: {
            unmatched_command_reply: false,
            unmatched_command_text: '',
            readiness: { ready: true },
            routing: {
              primary_project: null,
              is_primary: false,
              other_projects: [],
              status: '',
            },
          },
        },
        bubbles: true,
        composed: true,
      })
    );
    await el.updateComplete;

    expect(
      el.shadowRoot!.querySelector('[data-testid="github-header-routing"]')?.hasAttribute('hidden')
    ).toBe(true);
    expect(el.shadowRoot!.querySelector('[data-testid="github-header-routing-text"]')).toBeNull();

    // Flag off clears and hides routing
    setServerFlags({ 'hub.triggers': true, 'hub.github_triggers': false });
    await el.updateComplete;
    expect(
      el.shadowRoot!.querySelector('[data-testid="github-header-routing"]')?.hasAttribute('hidden')
    ).toBe(true);
  });
});
