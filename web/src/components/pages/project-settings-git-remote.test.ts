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

import type { Project } from '../../shared/types.js';
import type {
  ProjectRemoteUpdatedDetail,
  UpdateProjectGitRemoteResponse,
} from '../../client/git-remote.js';
import {
  PROJECT_SSH_KEY_FLAG,
  SCM_MULTI_PROVIDER_FLAG,
  resetServerFlagStateForTests,
  setFeatureFlag,
  setServerFlags,
} from '../../utils/feature-flags.js';

function json(body: unknown, status = 200): Promise<Response> {
  return Promise.resolve(
    new Response(JSON.stringify(body), {
      status,
      headers: { 'Content-Type': 'application/json' },
    })
  );
}

let currentProject: Project;

function mockFetch(url: string | URL | Request): Promise<Response> {
  const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
  if (path.includes('/settings/resolved')) {
    return json({ project: {}, settings: {} });
  }
  if (path.includes('/templates')) {
    return json({ templates: [], page: 1, pageSize: 100, total: 0 });
  }
  if (path.match(/\/api\/v1\/projects\/[^/?]+($|\?)/)) {
    return json(currentProject);
  }
  return json({});
}

type SettingsEl = HTMLElement & {
  projectId: string;
  updateComplete: Promise<unknown>;
};

async function mountSettings(): Promise<SettingsEl> {
  const el = document.createElement('scion-page-project-settings') as SettingsEl;
  el.projectId = currentProject.id;
  document.body.appendChild(el);
  await vi.waitFor(() => {
    const h2 = el.shadowRoot?.querySelector('h2');
    expect(h2?.textContent).toContain('Configuration');
  });
  await el.updateComplete;
  return el;
}

describe('project-settings git remote field & next steps banner', () => {
  beforeAll(async () => {
    await import('./project-settings.js');
  });

  beforeEach(() => {
    resetServerFlagStateForTests();
    setServerFlags({});
    currentProject = {
      id: 'proj-remote-1',
      name: 'Acme Repo',
      slug: 'acme-repo',
      path: '/tmp/acme-repo',
      gitRemote: 'github.com/acme/repo',
      labels: {
        'scion.dev/clone-url': 'https://github.com/acme/repo.git',
        'scion.dev/default-branch': 'main',
      },
      status: 'active',
      agentCount: 0,
      _capabilities: { actions: ['read', 'update', 'delete', 'manage'] },
    };
    window.history.replaceState({}, '', `/projects/${currentProject.id}/settings`);
    vi.spyOn(globalThis, 'fetch').mockImplementation(mockFetch);
  });

  afterEach(() => {
    vi.restoreAllMocks();
    document.body.innerHTML = '';
    resetServerFlagStateForTests();
  });

  it('renders Git Remote field directly above Default Branch with provider/transport badges and Change Remote button', async () => {
    setFeatureFlag(SCM_MULTI_PROVIDER_FLAG, true);
    const el = await mountSettings();

    const remoteField = el.shadowRoot?.querySelector('[data-testid="git-remote-field"]');
    const branchField = el.shadowRoot?.querySelector('[data-testid="default-branch-field"]');
    expect(remoteField).not.toBeNull();
    expect(branchField).not.toBeNull();
    expect(
      Boolean(
        remoteField &&
        branchField &&
        remoteField.compareDocumentPosition(branchField) & Node.DOCUMENT_POSITION_FOLLOWING
      )
    ).toBe(true);

    expect(
      el.shadowRoot?.querySelector('[data-testid="git-remote-value"]')?.textContent?.trim()
    ).toBe('https://github.com/acme/repo.git');
    expect(
      el.shadowRoot?.querySelector('[data-testid="git-remote-provider-badge"]')?.textContent
    ).toContain('GitHub');
    expect(
      el.shadowRoot
        ?.querySelector('[data-testid="git-remote-transport-badge"]')
        ?.textContent?.trim()
    ).toBe('HTTPS');
    expect(el.shadowRoot?.querySelector('[data-testid="change-remote-btn"]')).not.toBeNull();
  });

  it('hides Git Remote field for non-git projects and hides Change Remote button without update capability', async () => {
    currentProject = { ...currentProject, gitRemote: '' };
    const el1 = await mountSettings();
    expect(el1.shadowRoot?.querySelector('[data-testid="git-remote-field"]')).toBeNull();
    el1.remove();

    currentProject = {
      ...currentProject,
      gitRemote: 'github.com/acme/repo',
      _capabilities: { actions: ['read'] },
    };
    const el2 = await mountSettings();
    expect(el2.shadowRoot?.querySelector('[data-testid="git-remote-field"]')).not.toBeNull();
    expect(el2.shadowRoot?.querySelector('[data-testid="change-remote-btn"]')).toBeNull();
  });

  it('opens the dialog on ?action=change-remote and cleans the query param', async () => {
    window.history.replaceState(
      {},
      '',
      `/projects/${currentProject.id}/settings?action=change-remote`
    );
    const el = await mountSettings();

    await vi.waitFor(() => {
      const dialog = el.shadowRoot?.querySelector('scion-project-git-remote-dialog');
      const slDialog = dialog?.shadowRoot?.querySelector('sl-dialog');
      expect(slDialog?.hasAttribute('open')).toBe(true);
    });
    expect(window.location.search).toBe('');
  });

  it('renders dismissible Next Steps banner with applicable links after project-remote-updated', async () => {
    setFeatureFlag(SCM_MULTI_PROVIDER_FLAG, true);
    setFeatureFlag(PROJECT_SSH_KEY_FLAG, true);

    const el = await mountSettings();
    const dialog = el.shadowRoot?.querySelector('scion-project-git-remote-dialog') as HTMLElement;

    const response: UpdateProjectGitRemoteResponse = {
      applied: true,
      changeKind: 'same_owner',
      previous: {
        gitRemote: 'github.com/acme/repo',
        cloneUrl: 'https://github.com/acme/repo.git',
        sourceUrl: 'https://github.com/acme/repo',
        defaultBranch: 'main',
        provider: 'github',
        transport: 'https',
      },
      next: {
        gitRemote: 'github.com/acme/repo-v2',
        cloneUrl: 'git@github.com:acme/repo-v2.git',
        sourceUrl: 'git@github.com:acme/repo-v2.git',
        defaultBranch: 'main',
        provider: 'github',
        transport: 'ssh',
      },
      githubApp: {
        previouslyAssociated: true,
        previousInstallationId: 123,
        willUnbind: true,
        autoAssociateCandidate: null,
        bindableInstallations: [],
        extraReposCleared: [],
        activeTriggerCount: 0,
        newInstallationId: null,
      },
      scm: {
        provider: 'github',
        transport: 'ssh',
        matchingSecretKeys: [],
        expectedSecretKeys: [],
        sshKeyConfigured: false,
        sshHost: 'github.com',
        sshPort: 22,
        sshHostPinned: false,
      },
      agents: { total: 0, running: 0, matchingOldRemote: 0, reconciled: 0, stale: 0 },
      workspace: {
        sharingMode: 'worktree-per-agent',
        projectType: 'linked',
        localCheckoutPath: '/Users/dev/acme-repo',
        warnings: [],
      },
      project: {
        ...currentProject,
        gitRemote: 'github.com/acme/repo-v2',
        labels: {
          'scion.dev/clone-url': 'git@github.com:acme/repo-v2.git',
          'scion.dev/default-branch': 'main',
        },
      },
    };

    const detail: ProjectRemoteUpdatedDetail = {
      response,
      ...(response.project ? { project: response.project } : {}),
    };
    dialog.dispatchEvent(
      new CustomEvent('project-remote-updated', { detail, bubbles: true, composed: true })
    );
    await el.updateComplete;

    expect(
      el.shadowRoot?.querySelector('[data-testid="git-remote-value"]')?.textContent?.trim()
    ).toBe('git@github.com:acme/repo-v2.git');
    expect(
      el.shadowRoot
        ?.querySelector('[data-testid="git-remote-transport-badge"]')
        ?.textContent?.trim()
    ).toBe('SSH');

    const banner = el.shadowRoot?.querySelector('[data-testid="remote-next-steps-banner"]');
    expect(banner).not.toBeNull();
    expect(
      banner?.querySelector('[data-testid="next-step-github-link"]')?.getAttribute('href')
    ).toBe('/projects/proj-remote-1/integrations/github');
    expect(banner?.querySelector('[data-testid="next-step-scm-link"]')?.getAttribute('href')).toBe(
      '/projects/proj-remote-1/integrations/scm'
    );
    expect(banner?.querySelector('[data-testid="next-step-local-cmd"]')?.textContent).toContain(
      'git remote set-url origin git@github.com:acme/repo-v2.git'
    );

    // Dismiss clears the banner
    (banner?.querySelector('[data-testid="dismiss-next-steps-btn"]') as HTMLElement).click();
    await el.updateComplete;
    expect(el.shadowRoot?.querySelector('[data-testid="remote-next-steps-banner"]')).toBeNull();
  });
});
