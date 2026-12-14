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

import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from 'vitest';

import type { Project, ProjectGitHubInfo } from '../../shared/types.js';
import {
  PROJECT_REMOTE_UPDATED_EVENT,
  type ProjectRemoteUpdatedDetail,
} from '../../client/git-remote.js';
import { resetProjectGitHubRequestsForTests } from '../../client/project-github.js';
import { resetProjectNavContextForTests } from '../../client/project-nav-context.js';
import {
  PROJECT_SSH_KEY_FLAG,
  SCM_MULTI_PROVIDER_FLAG,
  resetServerFlagStateForTests,
  setFeatureFlag,
  setServerFlags,
} from '../../utils/feature-flags.js';
import type { ScionProjectGithubCard } from '../shared/project-github-card.js';
import type { ScionProjectGitAccessCard } from '../shared/project-git-access-card.js';
import type { ScionPageProjectIntegrations } from './project-integrations.js';

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

function makeGitHubInfo(onAppHost: boolean): ProjectGitHubInfo {
  return {
    project_id: 'proj-int-remote',
    app: {
      configured: true,
      slug: 'scion-bot',
      web_host: 'github.com',
    },
    remote: {
      owner: onAppHost ? 'acme' : '',
      repo: onAppHost ? 'api' : '',
      on_app_host: onAppHost,
    },
    association: {
      installation_id: onAppHost ? 42 : null,
      account_login: onAppHost ? 'acme' : '',
      basis: onAppHost ? 'admin_binding' : null,
      write_allowed: onAppHost,
      authorized: onAppHost,
      verified: onAppHost,
      error_code: '',
      reason: '',
    },
    status: onAppHost ? { state: 'ok' } : null,
    permissions: {
      mode: 'default',
      app_grant_known: true,
      requested: {},
      app_granted: {},
      effective: {},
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
  };
}

describe('Integrations git-remote cross-links and tab reconciliation', () => {
  beforeAll(async () => {
    await Promise.all([
      import('../shared/project-github-card.js'),
      import('../shared/project-git-access-card.js'),
      import('./project-integrations.js'),
    ]);
  });

  beforeEach(() => {
    resetServerFlagStateForTests();
    resetProjectGitHubRequestsForTests();
    resetProjectNavContextForTests();
    setServerFlags({});
  });

  afterEach(() => {
    vi.restoreAllMocks();
    document.body.innerHTML = '';
    resetServerFlagStateForTests();
    resetProjectGitHubRequestsForTests();
    resetProjectNavContextForTests();
  });

  it('renders Change remote cross-link in scion-project-github-card', async () => {
    const card = document.createElement('scion-project-github-card') as ScionProjectGithubCard;
    card.projectId = 'proj-int-remote';
    card.info = makeGitHubInfo(true);
    document.body.appendChild(card);
    await card.updateComplete;

    const row = card.shadowRoot?.querySelector('[data-testid="github-remote-header-row"]');
    expect(row?.textContent).toContain('github.com/acme/api');
    const link = card.shadowRoot?.querySelector('[data-testid="github-change-remote-link"]');
    expect(link?.getAttribute('href')).toBe(
      '/projects/proj-int-remote/settings?action=change-remote'
    );
  });

  it('renders Change remote cross-link in scion-project-git-access-card only when canEdit is true', async () => {
    vi.spyOn(globalThis, 'fetch').mockResolvedValue(
      jsonResponse({ error: { message: 'Project SSH key not found' } }, 404)
    );

    const card = document.createElement(
      'scion-project-git-access-card'
    ) as ScionProjectGitAccessCard;
    card.projectId = 'proj-int-remote';
    card.gitRemote = 'gitlab.com/acme/api';
    card.canEdit = true;
    card.showSSHKey = true;
    card.showProviderTokens = false;
    document.body.appendChild(card);
    await card.updateComplete;

    const row = card.shadowRoot?.querySelector('[data-testid="git-access-remote-header-row"]');
    expect(row?.textContent).toContain('gitlab.com/acme/api');
    const link = card.shadowRoot?.querySelector('[data-testid="git-access-change-remote-link"]');
    expect(link?.getAttribute('href')).toBe(
      '/projects/proj-int-remote/settings?action=change-remote'
    );

    card.canEdit = false;
    await card.updateComplete;
    expect(
      card.shadowRoot?.querySelector('[data-testid="git-access-change-remote-link"]')
    ).toBeNull();
  });

  it('reconciles active tab and redirects off /integrations/github when remote moves off GitHub', async () => {
    setFeatureFlag(SCM_MULTI_PROVIDER_FLAG, true);
    setFeatureFlag(PROJECT_SSH_KEY_FLAG, true);

    let onGitHub = true;
    const project: Project = {
      id: 'proj-int-remote',
      name: 'Acme API',
      slug: 'acme-api',
      path: '/tmp/acme-api',
      gitRemote: 'github.com/acme/api',
      status: 'active',
      agentCount: 0,
      _capabilities: { actions: ['read', 'update', 'delete', 'manage'] },
    };

    vi.spyOn(globalThis, 'fetch').mockImplementation((input) => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
      if (url.includes('/api/v1/projects/proj-int-remote/github')) {
        return Promise.resolve(jsonResponse(makeGitHubInfo(onGitHub)));
      }
      if (url.includes('/api/v1/projects/proj-int-remote/git/ssh-key')) {
        return Promise.resolve(
          jsonResponse({ error: { message: 'Project SSH key not found' } }, 404)
        );
      }
      if (url.includes('/api/v1/projects/proj-int-remote/secrets')) {
        return Promise.resolve(jsonResponse({ secrets: [] }));
      }
      if (url.includes('/api/v1/projects/proj-int-remote')) {
        return Promise.resolve(jsonResponse(project));
      }
      return Promise.resolve(jsonResponse({}));
    });

    window.history.replaceState({}, '', '/projects/proj-int-remote/integrations/github');
    const page = document.createElement(
      'scion-page-project-integrations'
    ) as ScionPageProjectIntegrations;
    page.projectId = 'proj-int-remote';
    document.body.appendChild(page);

    await vi.waitFor(() => {
      expect(
        page.shadowRoot?.querySelector('[data-testid="project-integrations-tab-github"]')
      ).not.toBeNull();
    });

    // Simulate remote moving off GitHub to GitLab
    onGitHub = false;
    resetProjectGitHubRequestsForTests();
    const detail: ProjectRemoteUpdatedDetail = {
      response: {
        applied: true,
        changeKind: 'provider_changed',
        previous: {
          gitRemote: 'github.com/acme/api',
          cloneUrl: 'https://github.com/acme/api.git',
          sourceUrl: 'https://github.com/acme/api',
          defaultBranch: 'main',
          provider: 'github',
          transport: 'https',
        },
        next: {
          gitRemote: 'gitlab.com/acme/api',
          cloneUrl: 'https://gitlab.com/acme/api.git',
          sourceUrl: 'https://gitlab.com/acme/api',
          defaultBranch: 'main',
          provider: 'gitlab',
          transport: 'https',
        },
        githubApp: {
          previouslyAssociated: true,
          previousInstallationId: 42,
          willUnbind: true,
          autoAssociateCandidate: null,
          bindableInstallations: [],
          extraReposCleared: [],
          activeTriggerCount: 0,
          newInstallationId: null,
        },
        scm: {
          provider: 'gitlab',
          transport: 'https',
          matchingSecretKeys: [],
          expectedSecretKeys: ['GITLAB_TOKEN'],
          sshKeyConfigured: false,
          sshHost: '',
          sshPort: 0,
          sshHostPinned: false,
        },
        agents: { total: 0, running: 0, matchingOldRemote: 0, reconciled: 0, stale: 0 },
        workspace: {
          sharingMode: 'clone-per-agent',
          projectType: 'hub-managed',
          localCheckoutPath: '',
          warnings: [],
        },
      },
      project: { ...project, gitRemote: 'gitlab.com/acme/api' },
    };

    window.dispatchEvent(new CustomEvent(PROJECT_REMOTE_UPDATED_EVENT, { detail }));

    await vi.waitFor(() => {
      expect(
        page.shadowRoot?.querySelector('[data-testid="project-integrations-tab-github"]')
      ).toBeNull();
      expect(window.location.pathname).toBe('/projects/proj-int-remote/integrations/scm');
    });
  });
});
