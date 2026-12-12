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
 * Tests for `<scion-github-entry-points>` (ptone/scion#10752):
 * - Flag off -> hidden, renders nothing, makes zero API requests
 * - Connected installation -> shows account/installation ID, repo, App handle,
 *   association basis, status badge, and manage link
 * - Disconnected / degraded / unauthorized states -> shows appropriate status
 *   and reason
 * - Non-App-host / unconfigured / 404 -> hidden, renders nothing
 */

import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest';
import type { ProjectGitHubInfo } from '../../../shared/types.js';
import { resetProjectGitHubRequestsForTests } from '../../../client/project-github.js';
import { resetServerFlagStateForTests, setServerFlags } from '../../../utils/feature-flags.js';
import './github-entry-points.js';
import { formatInstallationLabel, type ScionGithubEntryPoints } from './github-entry-points.js';

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

function makeGitHubInfo(overrides: Partial<ProjectGitHubInfo> = {}): ProjectGitHubInfo {
  return {
    project_id: 'proj-1',
    app: {
      configured: true,
      slug: 'scion-bot',
      web_host: 'github.com',
      ...overrides.app,
    },
    remote: {
      owner: 'acme',
      repo: 'api',
      on_app_host: true,
      ...overrides.remote,
    },
    association: {
      installation_id: 42,
      account_login: 'acme',
      basis: 'admin_binding',
      write_allowed: true,
      authorized: true,
      verified: true,
      error_code: '',
      reason: '',
      ...overrides.association,
    },
    status:
      'status' in overrides
        ? (overrides.status ?? null)
        : {
            state: 'ok',
            checked_at: '2026-12-03T00:00:00Z',
          },
    permissions: {
      mode: 'default',
      app_grant_known: true,
      requested: {},
      app_granted: {},
      effective: {},
      capped: [],
      cap_reasons: {},
      ...overrides.permissions,
    },
    can: {
      bind: true,
      unbind: true,
      check: true,
      edit_permissions: true,
      edit_extra_repos: false,
      discover: true,
      ...overrides.can,
    },
  };
}

describe('scion-github-entry-points', () => {
  beforeEach(() => {
    resetProjectGitHubRequestsForTests();
    resetServerFlagStateForTests();
    delete window.__SCION_FEATURES__;
  });

  afterEach(() => {
    resetProjectGitHubRequestsForTests();
    resetServerFlagStateForTests();
    delete window.__SCION_FEATURES__;
    vi.restoreAllMocks();
    document.body.innerHTML = '';
  });

  it('renders nothing, sets hidden, and makes zero requests when hub.github_triggers is off', async () => {
    setServerFlags({ 'hub.triggers': true, 'hub.github_triggers': false });
    const fetchSpy = vi.fn();
    vi.stubGlobal('fetch', fetchSpy);

    const el = document.createElement('scion-github-entry-points') as ScionGithubEntryPoints;
    el.projectId = 'proj-1';
    document.body.appendChild(el);
    await el.updateComplete;

    expect(fetchSpy).not.toHaveBeenCalled();
    expect(el.hidden).toBe(true);
    expect(el.shadowRoot?.querySelector('[data-testid="github-entry-points"]')).toBeNull();
  });

  it('renders bound GitHub App installation, basis, status, and accessible manage link without duplicating repo or app slug', async () => {
    setServerFlags({ 'hub.triggers': true, 'hub.github_triggers': true });
    const fetchSpy = vi.fn().mockResolvedValue(jsonResponse(makeGitHubInfo()));
    vi.stubGlobal('fetch', fetchSpy);

    const el = document.createElement('scion-github-entry-points') as ScionGithubEntryPoints;
    el.projectId = 'proj-1';
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-testid="github-entry-points"]')).toBeTruthy();
    });
    await el.updateComplete;

    expect(el.hidden).toBe(false);
    expect(fetchSpy).toHaveBeenCalledTimes(1);
    expect(fetchSpy.mock.calls[0][0]).toBe('/api/v1/projects/proj-1/github');

    expect(
      el.shadowRoot?.querySelector('[data-testid="github-entry-point-installation"]')?.textContent
    ).toContain('acme (#42)');
    expect(el.shadowRoot?.querySelector('[data-testid="github-entry-point-app"]')).toBeNull();
    expect(el.shadowRoot?.querySelector('[data-testid="github-entry-point-repo"]')).toBeNull();
    expect(
      el.shadowRoot?.querySelector('[data-testid="github-entry-point-basis"]')?.textContent
    ).toContain('Admin binding');

    const statusBadge = el.shadowRoot?.querySelector('[data-testid="github-entry-point-status"]');
    expect(statusBadge?.textContent?.trim()).toBe('Connected');
    expect(statusBadge?.getAttribute('variant')).toBe('success');

    const link = el.shadowRoot?.querySelector(
      '[data-testid="github-entry-point-manage-link"]'
    ) as HTMLAnchorElement | null;
    expect(link?.getAttribute('href')).toBe('/projects/proj-1/integrations/github');
    expect(link?.getAttribute('aria-label')).toBe('Manage GitHub App');
    const arrow = link?.querySelector('span[aria-hidden="true"]');
    expect(arrow?.textContent).toBe('→');
  });

  it('never renders "Installation #null" when installation_id is null', () => {
    expect(formatInstallationLabel(true, 'acme', null)).toBe('acme');
    expect(formatInstallationLabel(true, '', null)).toBe('Connected');
    expect(formatInstallationLabel(true, '  ', undefined)).toBe('Connected');
    expect(formatInstallationLabel(true, 'acme', 42)).toBe('acme (#42)');
    expect(formatInstallationLabel(true, '', 42)).toBe('Installation #42');
    expect(formatInstallationLabel(false, 'acme', null)).toBe('Not connected');
  });

  it('renders disconnected and unauthorized states with appropriate status badge and reason', async () => {
    setServerFlags({ 'hub.triggers': true, 'hub.github_triggers': true });

    // 1. Not connected (App configured + remote on App host, no installation bound)
    vi.stubGlobal(
      'fetch',
      vi.fn().mockResolvedValue(
        jsonResponse(
          makeGitHubInfo({
            association: {
              installation_id: null,
              account_login: '',
              basis: null,
              write_allowed: false,
              authorized: false,
              verified: false,
              error_code: '',
              reason: '',
            },
            status: null,
          })
        )
      )
    );

    const el1 = document.createElement('scion-github-entry-points') as ScionGithubEntryPoints;
    el1.projectId = 'proj-1';
    document.body.appendChild(el1);
    await vi.waitFor(() => {
      expect(el1.shadowRoot?.querySelector('[data-testid="github-entry-points"]')).toBeTruthy();
    });
    await el1.updateComplete;

    expect(
      el1.shadowRoot?.querySelector('[data-testid="github-entry-point-installation"]')?.textContent
    ).toContain('Not connected');
    const badge1 = el1.shadowRoot?.querySelector('[data-testid="github-entry-point-status"]');
    expect(badge1?.textContent?.trim()).toBe('Not connected');
    expect(badge1?.getAttribute('variant')).toBe('neutral');
    el1.remove();

    // 2. Bound but not authorized
    resetProjectGitHubRequestsForTests();
    vi.stubGlobal(
      'fetch',
      vi.fn().mockResolvedValue(
        jsonResponse(
          makeGitHubInfo({
            association: {
              installation_id: 99,
              account_login: '',
              basis: 'creator_push',
              write_allowed: false,
              authorized: false,
              verified: true,
              error_code: 'creator_no_access',
              reason: 'Installation lacks access to repository',
            },
          })
        )
      )
    );

    const el2 = document.createElement('scion-github-entry-points') as ScionGithubEntryPoints;
    el2.projectId = 'proj-2';
    document.body.appendChild(el2);
    await vi.waitFor(() => {
      expect(el2.shadowRoot?.querySelector('[data-testid="github-entry-points"]')).toBeTruthy();
    });
    await el2.updateComplete;

    expect(
      el2.shadowRoot?.querySelector('[data-testid="github-entry-point-installation"]')?.textContent
    ).toContain('Installation #99');
    expect(
      el2.shadowRoot?.querySelector('[data-testid="github-entry-point-basis"]')?.textContent
    ).toContain('Creator push access');
    expect(
      el2.shadowRoot?.querySelector('[data-testid="github-entry-point-reason"]')?.textContent
    ).toContain('Installation lacks access to repository');
    const badge2 = el2.shadowRoot?.querySelector('[data-testid="github-entry-point-status"]');
    expect(badge2?.textContent?.trim()).toBe('Not authorized');
    expect(badge2?.getAttribute('variant')).toBe('danger');
  });

  it('hides itself when remote is not on App host or endpoint returns 404', async () => {
    setServerFlags({ 'hub.triggers': true, 'hub.github_triggers': true });

    vi.stubGlobal(
      'fetch',
      vi.fn().mockResolvedValue(
        jsonResponse(
          makeGitHubInfo({
            remote: { owner: '', repo: '', on_app_host: false },
          })
        )
      )
    );

    const el = document.createElement('scion-github-entry-points') as ScionGithubEntryPoints;
    el.projectId = 'proj-1';
    document.body.appendChild(el);
    await new Promise((r) => setTimeout(r, 20));
    await el.updateComplete;

    expect(el.hidden).toBe(true);
    expect(el.shadowRoot?.querySelector('[data-testid="github-entry-points"]')).toBeNull();
    el.remove();

    resetProjectGitHubRequestsForTests();
    vi.stubGlobal('fetch', vi.fn().mockResolvedValue(jsonResponse({ error: 'not found' }, 404)));

    const el404 = document.createElement('scion-github-entry-points') as ScionGithubEntryPoints;
    el404.projectId = 'proj-2';
    document.body.appendChild(el404);
    await new Promise((r) => setTimeout(r, 20));
    await el404.updateComplete;

    expect(el404.hidden).toBe(true);
    expect(el404.shadowRoot?.querySelector('[data-testid="github-entry-points"]')).toBeNull();
  });
});
