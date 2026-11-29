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
 * Tests for github-app-setup.ts: the "Get Started" card links to
 * /projects/new, so it is hidden without hub-scope project.create.
 */

import { describe, it, expect, vi, beforeAll, beforeEach, afterEach } from 'vitest';

import type { Capabilities, PageData, Project } from '../../shared/types.js';
import { resetHubProjectCapabilitiesCache } from '../../client/hub-capabilities.js';
import { clearAdminStatus } from '../../client/admin-status.js';
import type { AdminStatus } from '../../lib/admin-permissions.js';

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

interface SetupTestOpts {
  hubCaps?: Capabilities;
  hubStatus?: number;
  adminStatus?: AdminStatus | null;
  projects?: Project[];
  discoverResult?: { installations: Array<{ matched_projects?: string[] }>; total: number };
  pageData?: PageData;
  onRequest?: (method: string, path: string) => void;
}

function createFetchHandler(opts: SetupTestOpts) {
  return (url: string | URL | Request, init?: RequestInit): Promise<Response> => {
    const path = typeof url === 'string' ? url : url instanceof URL ? url.href : url.url;
    opts.onRequest?.(init?.method ?? 'GET', path);
    if (path.includes('/api/v1/auth/admin-status')) {
      if (opts.adminStatus === null) {
        return Promise.resolve(jsonResponse({ error: { code: 'forbidden' } }, 403));
      }
      return Promise.resolve(
        jsonResponse(opts.adminStatus ?? { isAdmin: false, isSuperAdmin: false, permissions: [] })
      );
    }
    if (path.includes('/api/v1/projects?limit=1')) {
      if (opts.hubStatus && opts.hubStatus !== 200) {
        return Promise.resolve(jsonResponse({ error: { code: 'x' } }, opts.hubStatus));
      }
      return Promise.resolve(
        jsonResponse({ projects: [], ...(opts.hubCaps ? { _capabilities: opts.hubCaps } : {}) })
      );
    }
    if (path.includes('/api/v1/github-app/installations/discover')) {
      return Promise.resolve(jsonResponse(opts.discoverResult ?? { installations: [], total: 0 }));
    }
    if (path.includes('/api/v1/projects?mine=true')) {
      return Promise.resolve(jsonResponse({ projects: opts.projects ?? [] }));
    }
    return Promise.resolve(jsonResponse({}));
  };
}

async function createComponent(opts: SetupTestOpts): Promise<HTMLElement> {
  vi.stubGlobal('fetch', vi.fn(createFetchHandler(opts)));
  const el = document.createElement('scion-page-github-app-setup') as HTMLElement & {
    pageData?: PageData;
    updateComplete: Promise<boolean>;
  };
  if (opts.pageData) {
    el.pageData = opts.pageData;
  }
  document.body.appendChild(el);
  await el.updateComplete;
  await new Promise((resolve) => setTimeout(resolve, 50));
  await el.updateComplete;
  return el;
}

function shadowText(el: HTMLElement): string {
  return (el.shadowRoot?.textContent ?? '').replace(/\s+/g, ' ');
}

describe('scion-page-github-app-setup — Create New Project gate', () => {
  let element: HTMLElement | null = null;

  beforeAll(async () => {
    await import('./github-app-setup.js');
  }, 60_000);

  beforeEach(() => {
    resetHubProjectCapabilitiesCache();
    clearAdminStatus();
    window.history.replaceState({}, '', '/github-app/installed');
  });

  afterEach(() => {
    element?.remove();
    element = null;
    clearAdminStatus();
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
  });

  it('shows the Get Started card with hub create', async () => {
    element = await createComponent({ hubCaps: { actions: ['list', 'create'] } });

    expect(element.shadowRoot?.querySelector('.actions-card')).not.toBeNull();
    expect(shadowText(element)).toContain('Create New Project');
  });

  it('hides the Get Started card without hub create (viewer)', async () => {
    element = await createComponent({ hubCaps: { actions: ['list'] } });

    expect(element.shadowRoot?.querySelector('.actions-card')).toBeNull();
    expect(shadowText(element)).not.toContain('Create New Project');
    // The rest of the page still renders.
    expect(element.shadowRoot?.querySelector('.projects-card')).not.toBeNull();
  });

  it('fails closed when hub capabilities cannot be loaded', async () => {
    element = await createComponent({ hubStatus: 500 });

    expect(element.shadowRoot?.querySelector('.actions-card')).toBeNull();
  });
});

describe('scion-page-github-app-setup — non-admin and matched=0 experience (M1.3)', () => {
  let element: HTMLElement | null = null;

  beforeAll(async () => {
    await import('./github-app-setup.js');
  }, 60_000);

  beforeEach(() => {
    resetHubProjectCapabilitiesCache();
    clearAdminStatus();
    window.history.replaceState({}, '', '/github-app/installed?installation_id=42&matched=0');
  });

  afterEach(() => {
    element?.remove();
    element = null;
    clearAdminStatus();
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
  });

  function mountSetupPage(opts: SetupTestOpts): HTMLElement {
    vi.stubGlobal('fetch', vi.fn(createFetchHandler(opts)));
    const el = document.createElement('scion-page-github-app-setup') as HTMLElement & {
      pageData?: PageData;
    };
    if (opts.pageData) {
      el.pageData = opts.pageData;
    }
    document.body.appendChild(el);
    return el;
  }

  it('shows both connect paths for a non-admin with no error and no discovery call', async () => {
    const requests: string[] = [];
    const visibleProject = {
      id: 'proj-1',
      name: 'Web Alice',
      slug: 'web-alice',
      gitRemote: 'https://github.com/acme/web.git',
    } as Project;

    element = mountSetupPage({
      pageData: {
        path: '/github-app/installed',
        title: 'GitHub App Setup',
        user: { id: 'member-1', email: 'alice@example.com', name: 'Alice', role: 'member' },
      },
      adminStatus: { isAdmin: false, isSuperAdmin: false, permissions: [] },
      projects: [visibleProject],
      onRequest: (method, path) => requests.push(`${method} ${path}`),
    });

    await vi.waitFor(() => {
      expect(
        element?.shadowRoot?.querySelector('[data-testid="github-how-to-connect"]')
      ).not.toBeNull();
    });

    const root = element.shadowRoot!;
    expect(root.querySelector('[data-testid="github-setup-error"]')).toBeNull();
    expect(
      root.querySelector('[data-testid="github-connect-option-admin"]')?.textContent
    ).toContain('scion project github bind --project <slug>');
    const optCreator = root.querySelector('[data-testid="github-connect-option-creator"]');
    expect(optCreator?.textContent).toContain('GITHUB_TOKEN');
    expect(optCreator?.textContent).toContain("Only the project creator's token counts.");
    expect(optCreator?.querySelector('a[href="/profile/secrets"]')).not.toBeNull();

    // Admin integrations link is hidden for non-admins.
    expect(root.querySelector('a[href="/admin/integrations/github"]')).toBeNull();

    // Listed project has a Connection button.
    expect(root.querySelector('[data-testid="project-connection-button"]')).not.toBeNull();

    // No discovery or installation-list calls were made.
    expect(requests.some((r) => r.includes('/api/v1/github-app/installations'))).toBe(false);
    expect(requests.some((r) => r.includes('/discover'))).toBe(false);
  });

  it('shows both connect paths with admin Option 1 copy and no error for an admin when matched=0', async () => {
    const requests: string[] = [];
    element = mountSetupPage({
      pageData: {
        path: '/github-app/installed',
        title: 'GitHub App Setup',
        user: { id: 'admin-1', email: 'admin@example.com', name: 'Admin', role: 'admin' },
      },
      adminStatus: {
        isAdmin: true,
        isSuperAdmin: false,
        permissions: ['hub.github_app.update', 'hub.github_app.read'],
      },
      discoverResult: { installations: [{ matched_projects: [] }], total: 1 },
      onRequest: (method, path) => requests.push(`${method} ${path}`),
    });

    await vi.waitFor(() => {
      expect(
        element?.shadowRoot?.querySelector('[data-testid="github-how-to-connect"]')
      ).not.toBeNull();
    });

    const root = element.shadowRoot!;
    expect(root.querySelector('[data-testid="github-setup-error"]')).toBeNull();
    expect(root.querySelector('[data-testid="github-setup-matched-banner"]')).toBeNull();
    const howTo = root.querySelector('[data-testid="github-how-to-connect"]');
    expect(howTo?.textContent).toContain('No existing projects were automatically connected');
    const optAdmin = root.querySelector('[data-testid="github-connect-option-admin"]');
    expect(optAdmin?.textContent?.replace(/\s+/g, ' ')).toContain(
      "Open the project's Connection tab and click Bind installation"
    );
    expect(optAdmin?.textContent).not.toContain('ask a hub admin');
    expect(root.querySelector('[data-testid="github-connect-option-creator"]')).not.toBeNull();
    expect(root.querySelector('a[href="/admin/integrations/github"]')).not.toBeNull();

    // Admin did run discovery.
    expect(requests.some((r) => r.includes('/api/v1/github-app/installations/discover'))).toBe(
      true
    );
  });

  it('shows matched banner and hides connect paths for an admin when setup redirect carries matched=1', async () => {
    window.history.replaceState({}, '', '/github-app/installed?installation_id=42&matched=1');
    element = mountSetupPage({
      pageData: {
        path: '/github-app/installed',
        title: 'GitHub App Setup',
        user: { id: 'admin-1', email: 'admin@example.com', name: 'Admin', role: 'admin' },
      },
      adminStatus: {
        isAdmin: true,
        isSuperAdmin: true,
        permissions: [],
      },
      discoverResult: { installations: [{ matched_projects: [] }], total: 1 },
    });

    await vi.waitFor(() => {
      expect(
        element?.shadowRoot?.querySelector('[data-testid="github-setup-matched-banner"]')
      ).not.toBeNull();
    });

    const root = element.shadowRoot!;
    expect(root.querySelector('[data-testid="github-setup-error"]')).toBeNull();
    const banner = root.querySelector('[data-testid="github-setup-matched-banner"]');
    expect(banner?.textContent?.replace(/\s+/g, ' ')).toContain(
      'Auto-matched 1 project with the GitHub App installation.'
    );
    expect(root.querySelector('[data-testid="github-how-to-connect"]')).toBeNull();
  });

  it('keeps the match banner singular when total installations > 1 but only one installation matched projects', async () => {
    window.history.replaceState({}, '', '/github-app/installed?installation_id=42&matched=0');
    element = mountSetupPage({
      pageData: {
        path: '/github-app/installed',
        title: 'GitHub App Setup',
        user: { id: 'admin-1', email: 'admin@example.com', name: 'Admin', role: 'admin' },
      },
      adminStatus: {
        isAdmin: true,
        isSuperAdmin: true,
        permissions: [],
      },
      discoverResult: {
        installations: [{ matched_projects: ['p1', 'p2'] }, { matched_projects: [] }],
        total: 2,
      },
    });

    await vi.waitFor(() => {
      expect(
        element?.shadowRoot?.querySelector('[data-testid="github-setup-matched-banner"]')
      ).not.toBeNull();
    });

    const root = element.shadowRoot!;
    const banner = root.querySelector('[data-testid="github-setup-matched-banner"]');
    expect(banner?.textContent?.replace(/\s+/g, ' ')).toContain(
      'Auto-matched 2 projects with the GitHub App installation.'
    );
    expect(root.querySelector('[data-testid="github-how-to-connect"]')).toBeNull();
  });

  it('pluralises the match banner when discovery matches projects across multiple installations', async () => {
    window.history.replaceState({}, '', '/github-app/installed?installation_id=42&matched=0');
    element = mountSetupPage({
      pageData: {
        path: '/github-app/installed',
        title: 'GitHub App Setup',
        user: { id: 'admin-1', email: 'admin@example.com', name: 'Admin', role: 'admin' },
      },
      adminStatus: {
        isAdmin: true,
        isSuperAdmin: true,
        permissions: [],
      },
      discoverResult: {
        installations: [{ matched_projects: ['p1'] }, { matched_projects: ['p2'] }],
        total: 2,
      },
    });

    await vi.waitFor(() => {
      expect(
        element?.shadowRoot?.querySelector('[data-testid="github-setup-matched-banner"]')
      ).not.toBeNull();
    });

    const root = element.shadowRoot!;
    const banner = root.querySelector('[data-testid="github-setup-matched-banner"]');
    expect(banner?.textContent?.replace(/\s+/g, ' ')).toContain(
      'Auto-matched 2 projects with GitHub App installations.'
    );
    expect(root.querySelector('[data-testid="github-how-to-connect"]')).toBeNull();
  });
});
