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

import { describe, it, expect, vi, beforeAll, beforeEach, afterEach } from 'vitest';
import type { ProjectGitHubInfo } from '../../shared/types.js';
import type { ScionProjectGithubExtraRepos } from './project-github-extra-repos.js';
import type { ScionPageProjectGithub } from '../pages/project-github.js';
import { resetServerFlagStateForTests, setFeatureFlag } from '../../utils/feature-flags.js';
import { resetProjectGitHubRequestsForTests } from '../../client/project-github.js';
import { formatExtraReposApiError } from './project-github-extra-repos.js';

function makeProjectGitHubInfo(overrides?: Partial<ProjectGitHubInfo>): ProjectGitHubInfo {
  return {
    project_id: 'proj-1',
    app: {
      configured: true,
      slug: 'scion-bot',
      web_host: 'github.com',
    },
    remote: {
      owner: 'acme',
      repo: 'api',
      on_app_host: true,
    },
    association: {
      installation_id: 4412,
      account_login: 'acme',
      basis: 'admin_binding',
      write_allowed: true,
      authorized: true,
      verified: true,
      error_code: '',
      reason: '',
    },
    status: {
      state: 'ok',
    },
    permissions: {
      mode: 'default',
      app_grant_known: true,
      requested: { contents: 'write', metadata: 'read' },
      app_granted: { contents: 'write', metadata: 'read' },
      effective: { contents: 'write', metadata: 'read' },
      capped: [],
      cap_reasons: {},
    },
    extra_repos: {
      policy: 'project_admin',
      max: 20,
      version: 'ver-1',
      repos: [
        {
          repo: 'acme/shared-lib',
          status: 'ok',
          added_by: 'alice',
          added_at: '2026-11-21T10:00:00Z',
        },
        {
          repo: 'acme/skills',
          status: 'removed_from_installation',
          added_by: 'bob',
          added_at: '2026-11-18T10:00:00Z',
        },
      ],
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

function mockJsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

describe('ScionProjectGithubExtraRepos', () => {
  let fetchMock: ReturnType<typeof vi.fn>;

  beforeAll(async () => {
    await import('./project-github-extra-repos.js');
  });

  beforeEach(() => {
    resetProjectGitHubRequestsForTests();
    fetchMock = vi.fn();
    vi.stubGlobal('fetch', fetchMock);
  });

  afterEach(() => {
    vi.unstubAllGlobals();
    resetProjectGitHubRequestsForTests();
    document.body.innerHTML = '';
  });

  async function mountCard(info: ProjectGitHubInfo): Promise<ScionProjectGithubExtraRepos> {
    const el = document.createElement(
      'scion-project-github-extra-repos'
    ) as ScionProjectGithubExtraRepos;
    el.projectId = 'proj-1';
    el.info = info;
    document.body.appendChild(el);
    await el.updateComplete;
    return el;
  }

  it('lists configured repos with status labels, count, and policy state', async () => {
    const info = makeProjectGitHubInfo({
      extra_repos: {
        policy: 'project_admin',
        max: 20,
        version: 'ver-1',
        repos: [
          {
            repo: 'acme/shared-lib',
            status: 'ok',
            added_by: 'alice',
            added_at: '2026-11-21T00:00:00Z',
          },
          {
            repo: 'acme/skills',
            status: 'removed_from_installation',
            added_at: '2026-11-18T00:00:00Z',
          },
          { repo: 'acme/private', status: 'creator_no_access', added_at: '2026-11-19T00:00:00Z' },
        ],
      },
    });
    const el = await mountCard(info);
    const root = el.shadowRoot!;

    expect(root.querySelector('[data-testid="extra-repos-count"]')?.textContent?.trim()).toBe(
      '3 of 20'
    );
    expect(root.querySelector('[data-testid="extra-repos-policy"]')?.textContent?.trim()).toContain(
      'Project admins'
    );

    const rows = Array.from(root.querySelectorAll('[data-testid="extra-repo-row"]'));
    expect(rows).toHaveLength(3);
    expect(rows[0].textContent).toContain('acme/shared-lib');
    expect(rows[0].textContent).toContain('ok');
    expect(rows[1].textContent).toContain('acme/skills');
    expect(rows[1].textContent).toContain('removed from installation');
    expect(rows[2].textContent).toContain('acme/private');
    expect(rows[2].textContent).toContain('creator lacks access');
  });

  it('adds a repository via PUT with expected_version and emits github-info-changed', async () => {
    const updatedExtra = {
      policy: 'project_admin' as const,
      max: 20,
      version: 'ver-2',
      repos: [
        {
          repo: 'acme/shared-lib',
          status: 'ok' as const,
          added_by: 'alice',
          added_at: '2026-11-21T10:00:00Z',
        },
        {
          repo: 'acme/skills',
          status: 'removed_from_installation' as const,
          added_by: 'bob',
          added_at: '2026-11-18T10:00:00Z',
        },
        {
          repo: 'acme/protos',
          status: 'ok' as const,
          added_by: 'alice',
          added_at: '2026-11-29T10:00:00Z',
        },
      ],
    };
    fetchMock.mockResolvedValueOnce(mockJsonResponse(updatedExtra, 200));

    const el = await mountCard(makeProjectGitHubInfo());
    const changed = vi.fn();
    el.addEventListener('github-info-changed', changed);

    const input = el.shadowRoot!.querySelector(
      '[data-testid="extra-repo-input"]'
    ) as HTMLElement & {
      value: string;
    };
    input.value = 'acme/protos';
    input.dispatchEvent(new Event('sl-input', { bubbles: true }));
    await el.updateComplete;

    const form = el.shadowRoot!.querySelector(
      '[data-testid="extra-repos-add-form"]'
    ) as HTMLFormElement;
    form.dispatchEvent(new Event('submit', { cancelable: true }));

    await vi.waitFor(() => {
      expect(fetchMock).toHaveBeenCalledTimes(1);
    });

    const [url, init] = fetchMock.mock.calls[0] as [string, RequestInit];
    expect(url).toBe('/api/v1/projects/proj-1/github-extra-repos');
    expect(init.method).toBe('PUT');
    expect(JSON.parse(init.body as string)).toEqual({
      repos: ['acme/shared-lib', 'acme/skills', 'acme/protos'],
      expected_version: 'ver-1',
    });

    await vi.waitFor(() => {
      expect(changed).toHaveBeenCalledTimes(1);
    });
    const detail = (changed.mock.calls[0][0] as CustomEvent<{ info: ProjectGitHubInfo }>).detail;
    expect(detail.info.extra_repos?.repos).toHaveLength(3);
    expect(detail.info.extra_repos?.version).toBe('ver-2');
  });

  it('removes a repository via PUT when others remain and via DELETE when last', async () => {
    const afterFirstRemove = {
      policy: 'project_admin' as const,
      max: 20,
      version: 'ver-2',
      repos: [
        {
          repo: 'acme/skills',
          status: 'removed_from_installation' as const,
          added_by: 'bob',
          added_at: '2026-11-18T10:00:00Z',
        },
      ],
    };
    const afterLastRemove = {
      policy: 'project_admin' as const,
      max: 20,
      version: 'ver-3',
      repos: [],
    };
    fetchMock
      .mockResolvedValueOnce(mockJsonResponse(afterFirstRemove, 200))
      .mockResolvedValueOnce(mockJsonResponse(afterLastRemove, 200));

    const el = await mountCard(makeProjectGitHubInfo());
    el.addEventListener('github-info-changed', (e: Event) => {
      el.info = (e as CustomEvent<{ info: ProjectGitHubInfo }>).detail.info;
    });

    const firstRemoveBtn = el.shadowRoot!.querySelector(
      '[data-repo="acme/shared-lib"] [data-testid="extra-repo-remove"]'
    ) as HTMLElement;
    firstRemoveBtn.click();

    await vi.waitFor(() => {
      expect(fetchMock).toHaveBeenCalledTimes(1);
    });
    const [url1, init1] = fetchMock.mock.calls[0] as [string, RequestInit];
    expect(url1).toBe('/api/v1/projects/proj-1/github-extra-repos');
    expect(init1.method).toBe('PUT');
    expect(JSON.parse(init1.body as string)).toEqual({
      repos: ['acme/skills'],
      expected_version: 'ver-1',
    });

    await vi.waitFor(() => {
      expect(el.info?.extra_repos?.repos).toHaveLength(1);
    });
    await el.updateComplete;
    const lastRemoveBtn = el.shadowRoot!.querySelector(
      '[data-repo="acme/skills"] [data-testid="extra-repo-remove"]'
    ) as HTMLElement;
    lastRemoveBtn.click();

    await vi.waitFor(() => {
      expect(fetchMock).toHaveBeenCalledTimes(2);
    });
    const [url2, init2] = fetchMock.mock.calls[1] as [string, RequestInit];
    expect(url2).toBe('/api/v1/projects/proj-1/github-extra-repos?expected_version=ver-2');
    expect(init2.method).toBe('DELETE');
  });

  it('maps per-code 422/403/409 errors to clear messages', async () => {
    const cases: Array<{ code: string; status: number; expectedFragment: string }> = [
      { code: 'owner_mismatch', status: 422, expectedFragment: 'installation account (acme)' },
      {
        code: 'repo_not_in_installation',
        status: 422,
        expectedFragment: 'not accessible by this project',
      },
      {
        code: 'creator_no_access',
        status: 422,
        expectedFragment: 'project creator does not have read access',
      },
      { code: 'extra_repos_disabled', status: 403, expectedFragment: 'disabled by hub policy' },
      { code: 'conflict', status: 409, expectedFragment: 'list has been refreshed' },
    ];

    for (const tc of cases) {
      fetchMock.mockResolvedValueOnce(
        mockJsonResponse({ error: { code: tc.code, message: 'raw server message' } }, tc.status)
      );
      if (tc.status === 409) {
        fetchMock.mockResolvedValueOnce(mockJsonResponse(makeProjectGitHubInfo(), 200));
      }
      const el = await mountCard(makeProjectGitHubInfo());
      const input = el.shadowRoot!.querySelector(
        '[data-testid="extra-repo-input"]'
      ) as HTMLElement & {
        value: string;
      };
      input.value = 'acme/candidate';
      input.dispatchEvent(new Event('sl-input', { bubbles: true }));
      await el.updateComplete;

      const form = el.shadowRoot!.querySelector(
        '[data-testid="extra-repos-add-form"]'
      ) as HTMLFormElement;
      form.dispatchEvent(new Event('submit', { cancelable: true }));

      await vi.waitFor(() => {
        const banner = el.shadowRoot!.querySelector('[data-testid="extra-repos-error"]');
        expect(banner?.textContent).toContain(tc.expectedFragment);
      });
      el.remove();
    }

    expect(formatExtraReposApiError('unknown_code', 'Primary repo not allowed', 'acme')).toBe(
      'Primary repo not allowed'
    );
  });

  it('re-reads after 409 conflict so the next add succeeds with the fresh expected_version', async () => {
    const refreshedInfo = makeProjectGitHubInfo({
      extra_repos: {
        policy: 'project_admin',
        max: 20,
        version: 'ver-2',
        repos: [
          {
            repo: 'acme/shared-lib',
            status: 'ok',
            added_by: 'alice',
            added_at: '2026-11-21T10:00:00Z',
          },
          {
            repo: 'acme/other',
            status: 'ok',
            added_by: 'carol',
            added_at: '2026-11-29T10:00:00Z',
          },
        ],
      },
    });
    const afterRetryAdd = {
      policy: 'project_admin' as const,
      max: 20,
      version: 'ver-3',
      repos: [
        ...refreshedInfo.extra_repos!.repos,
        {
          repo: 'acme/protos',
          status: 'ok' as const,
          added_by: 'alice',
          added_at: '2026-11-29T10:05:00Z',
        },
      ],
    };

    fetchMock
      // 1. First PUT fails with 409 conflict.
      .mockResolvedValueOnce(
        mockJsonResponse({ error: { code: 'conflict', message: 'stale version' } }, 409)
      )
      // 2. Card re-reads GET /api/v1/projects/proj-1/github.
      .mockResolvedValueOnce(mockJsonResponse(refreshedInfo, 200))
      // 3. Second PUT succeeds with fresh expected_version ver-2.
      .mockResolvedValueOnce(mockJsonResponse(afterRetryAdd, 200));

    const el = await mountCard(makeProjectGitHubInfo());
    const changed = vi.fn();
    el.addEventListener('github-info-changed', changed);

    const input = el.shadowRoot!.querySelector(
      '[data-testid="extra-repo-input"]'
    ) as HTMLElement & {
      value: string;
    };
    input.value = 'acme/protos';
    input.dispatchEvent(new Event('sl-input', { bubbles: true }));
    await el.updateComplete;

    const form = el.shadowRoot!.querySelector(
      '[data-testid="extra-repos-add-form"]'
    ) as HTMLFormElement;
    form.dispatchEvent(new Event('submit', { cancelable: true }));

    // Wait for 409 + refetch + re-render with server's new list and conflict banner.
    await vi.waitFor(() => {
      expect(fetchMock).toHaveBeenCalledTimes(2);
      expect(
        el.shadowRoot!.querySelector('[data-testid="extra-repos-error"]')?.textContent
      ).toContain('list has been refreshed');
    });
    expect(fetchMock.mock.calls[1][0]).toBe('/api/v1/projects/proj-1/github');
    expect(changed).toHaveBeenCalledTimes(1);
    await el.updateComplete;
    expect(el.shadowRoot!.querySelector('[data-repo="acme/other"]')).not.toBeNull();

    // Retry adding acme/protos without reloading the page; must carry ver-2.
    form.dispatchEvent(new Event('submit', { cancelable: true }));
    await vi.waitFor(() => {
      expect(fetchMock).toHaveBeenCalledTimes(3);
    });
    const [retryUrl, retryInit] = fetchMock.mock.calls[2] as [string, RequestInit];
    expect(retryUrl).toBe('/api/v1/projects/proj-1/github-extra-repos');
    expect(retryInit.method).toBe('PUT');
    expect(JSON.parse(retryInit.body as string)).toEqual({
      repos: ['acme/shared-lib', 'acme/other', 'acme/protos'],
      expected_version: 'ver-2',
    });
  });

  it('re-reads after 409 conflict on remove so the next remove succeeds with the fresh expected_version', async () => {
    const refreshedInfo = makeProjectGitHubInfo({
      extra_repos: {
        policy: 'project_admin',
        max: 20,
        version: 'ver-2',
        repos: [
          {
            repo: 'acme/shared-lib',
            status: 'ok',
            added_by: 'alice',
            added_at: '2026-11-21T10:00:00Z',
          },
          {
            repo: 'acme/other',
            status: 'ok',
            added_by: 'carol',
            added_at: '2026-11-29T10:00:00Z',
          },
        ],
      },
    });
    const afterRetryRemove = {
      policy: 'project_admin' as const,
      max: 20,
      version: 'ver-3',
      repos: [
        {
          repo: 'acme/other',
          status: 'ok' as const,
          added_by: 'carol',
          added_at: '2026-11-29T10:00:00Z',
        },
      ],
    };

    fetchMock
      // 1. First remove PUT fails with 409 conflict.
      .mockResolvedValueOnce(
        mockJsonResponse({ error: { code: 'conflict', message: 'stale version' } }, 409)
      )
      // 2. Card re-reads GET /api/v1/projects/proj-1/github.
      .mockResolvedValueOnce(mockJsonResponse(refreshedInfo, 200))
      // 3. Second remove PUT succeeds with fresh expected_version ver-2.
      .mockResolvedValueOnce(mockJsonResponse(afterRetryRemove, 200));

    const el = await mountCard(makeProjectGitHubInfo());
    const changed = vi.fn();
    el.addEventListener('github-info-changed', changed);

    const removeBtn = el.shadowRoot!.querySelector(
      '[data-repo="acme/shared-lib"] [data-testid="extra-repo-remove"]'
    ) as HTMLElement;
    removeBtn.click();

    await vi.waitFor(() => {
      expect(fetchMock).toHaveBeenCalledTimes(2);
      expect(
        el.shadowRoot!.querySelector('[data-testid="extra-repos-error"]')?.textContent
      ).toContain('list has been refreshed');
    });
    expect(fetchMock.mock.calls[1][0]).toBe('/api/v1/projects/proj-1/github');
    expect(changed).toHaveBeenCalledTimes(1);
    await el.updateComplete;
    expect(el.shadowRoot!.querySelector('[data-repo="acme/other"]')).not.toBeNull();

    // Retry removing acme/shared-lib without reloading the page; must carry ver-2.
    const retryRemoveBtn = el.shadowRoot!.querySelector(
      '[data-repo="acme/shared-lib"] [data-testid="extra-repo-remove"]'
    ) as HTMLElement;
    retryRemoveBtn.click();

    await vi.waitFor(() => {
      expect(fetchMock).toHaveBeenCalledTimes(3);
    });
    const [retryUrl, retryInit] = fetchMock.mock.calls[2] as [string, RequestInit];
    expect(retryUrl).toBe('/api/v1/projects/proj-1/github-extra-repos');
    expect(retryInit.method).toBe('PUT');
    expect(JSON.parse(retryInit.body as string)).toEqual({
      repos: ['acme/other'],
      expected_version: 'ver-2',
    });
  });

  it('renders read-only when caller lacks edit_extra_repos or policy is off', async () => {
    const readOnly = await mountCard(
      makeProjectGitHubInfo({
        can: {
          bind: false,
          unbind: false,
          check: false,
          edit_permissions: false,
          edit_extra_repos: false,
          discover: false,
        },
      })
    );
    expect(readOnly.shadowRoot!.querySelector('[data-testid="extra-repos-add-form"]')).toBeNull();
    expect(readOnly.shadowRoot!.querySelector('[data-testid="extra-repo-remove"]')).toBeNull();
    readOnly.remove();

    const policyOff = await mountCard(
      makeProjectGitHubInfo({
        extra_repos: {
          policy: 'off',
          max: 20,
          version: 'ver-1',
          repos: [{ repo: 'acme/shared-lib', status: 'ok', added_at: '2026-11-21T10:00:00Z' }],
        },
      })
    );
    expect(
      policyOff.shadowRoot!.querySelector('[data-testid="extra-repos-policy-off"]')
    ).not.toBeNull();
    expect(policyOff.shadowRoot!.querySelector('[data-testid="extra-repos-add-form"]')).toBeNull();
    expect(policyOff.shadowRoot!.querySelector('[data-testid="extra-repo-remove"]')).toBeNull();
  });
});

function fetchInputUrl(input: RequestInfo | URL): string {
  if (typeof input === 'string') return input;
  if (input instanceof URL) return input.toString();
  return input.url;
}

describe('ProjectGitHub page extra-repos experiment gating', () => {
  let fetchMock: ReturnType<typeof vi.fn<typeof fetch>>;

  beforeAll(async () => {
    await import('../pages/project-github.js');
  });

  beforeEach(() => {
    resetServerFlagStateForTests();
    resetProjectGitHubRequestsForTests();
    delete window.__SCION_FEATURES__;
    fetchMock = vi.fn<typeof fetch>();
    vi.stubGlobal('fetch', fetchMock);
  });

  afterEach(() => {
    vi.unstubAllGlobals();
    resetServerFlagStateForTests();
    resetProjectGitHubRequestsForTests();
    delete window.__SCION_FEATURES__;
    document.body.innerHTML = '';
  });

  it('hides the extra-repos section and makes no extra requests when hub.github_extra_repos is off', async () => {
    setFeatureFlag('hub.github_extra_repos', false);
    // Keep extra_repos present in the payload so the test proves the feature
    // flag gate itself hides the section rather than an absent payload field.
    const info = makeProjectGitHubInfo();

    fetchMock.mockImplementation((input) => {
      const url = fetchInputUrl(input);
      if (url.endsWith('/api/v1/projects/proj-1')) {
        return Promise.resolve(mockJsonResponse({ id: 'proj-1', name: 'API', slug: 'api' }));
      }
      if (url.endsWith('/api/v1/projects/proj-1/github')) {
        return Promise.resolve(mockJsonResponse(info));
      }
      return Promise.resolve(mockJsonResponse({}, 404));
    });

    const page = document.createElement('scion-page-project-github') as ScionPageProjectGithub;
    page.projectId = 'proj-1';
    document.body.appendChild(page);

    await vi.waitFor(() => {
      expect(
        page.shadowRoot!.querySelector('[data-testid="github-panel-agent-access"]')
      ).not.toBeNull();
    });

    expect(page.shadowRoot!.querySelector('scion-project-github-extra-repos')).toBeNull();
    const urls = fetchMock.mock.calls.map((c) => fetchInputUrl(c[0]));
    expect(urls.some((u) => u.includes('github-extra-repos'))).toBe(false);
  });

  it('lazily loads and renders extra-repos section on Agent access tab when hub.github_extra_repos is on', async () => {
    setFeatureFlag('hub.github_extra_repos', true);
    const info = makeProjectGitHubInfo();

    fetchMock.mockImplementation((input) => {
      const url = fetchInputUrl(input);
      if (url.endsWith('/api/v1/projects/proj-1')) {
        return Promise.resolve(mockJsonResponse({ id: 'proj-1', name: 'API', slug: 'api' }));
      }
      if (url.endsWith('/api/v1/projects/proj-1/github')) {
        return Promise.resolve(mockJsonResponse(info));
      }
      return Promise.resolve(mockJsonResponse({}, 404));
    });

    const page = document.createElement('scion-page-project-github') as ScionPageProjectGithub;
    page.projectId = 'proj-1';
    document.body.appendChild(page);

    await vi.waitFor(() => {
      const card = page.shadowRoot!.querySelector(
        '[data-testid="github-panel-agent-access"] scion-project-github-extra-repos'
      ) as ScionProjectGithubExtraRepos | null;
      expect(card).not.toBeNull();
      expect(card?.shadowRoot?.querySelector('[data-testid="extra-repos-card"]')).not.toBeNull();
    });
  });
});
