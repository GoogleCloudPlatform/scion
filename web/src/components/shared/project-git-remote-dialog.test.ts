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

vi.mock('../../utils/toast.js', () => ({
  showToast: vi.fn(),
}));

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
import type { ScionProjectGitRemoteDialog } from './project-git-remote-dialog.js';

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

function makeProject(overrides: Partial<Project> = {}): Project {
  return {
    id: 'proj-1',
    name: 'Acme Widgets',
    slug: 'acme-widgets',
    path: '/tmp/acme-widgets',
    gitRemote: 'github.com/acme/widgets',
    labels: {
      'scion.dev/clone-url': 'https://github.com/acme/widgets.git',
      'scion.dev/default-branch': 'main',
    },
    status: 'active',
    agentCount: 2,
    _capabilities: { actions: ['read', 'update', 'delete', 'manage'] },
    ...overrides,
  };
}

function makePreviewResponse(
  overrides: Partial<UpdateProjectGitRemoteResponse> = {}
): UpdateProjectGitRemoteResponse {
  return {
    applied: false,
    changeKind: 'provider_changed',
    previous: {
      gitRemote: 'github.com/acme/widgets',
      cloneUrl: 'https://github.com/acme/widgets.git',
      sourceUrl: 'https://github.com/acme/widgets',
      defaultBranch: 'main',
      provider: 'github',
      transport: 'https',
    },
    next: {
      gitRemote: 'gitlab.com/acme/widgets',
      cloneUrl: 'https://gitlab.com/acme/widgets.git',
      sourceUrl: 'https://gitlab.com/acme/widgets',
      defaultBranch: 'main',
      provider: 'gitlab',
      transport: 'https',
    },
    githubApp: {
      previouslyAssociated: true,
      previousInstallationId: 9876,
      willUnbind: true,
      autoAssociateCandidate: null,
      bindableInstallations: [],
      extraReposCleared: ['acme/shared-lib'],
      activeTriggerCount: 2,
      newInstallationId: null,
    },
    scm: {
      provider: 'gitlab',
      transport: 'https',
      matchingSecretKeys: [],
      expectedSecretKeys: ['GL_ACME__WIDGETS', 'GL_ACME', 'GITLAB_TOKEN'],
      sshKeyConfigured: false,
      sshHost: '',
      sshPort: 0,
      sshHostPinned: false,
    },
    agents: {
      total: 3,
      running: 1,
      matchingOldRemote: 2,
      reconciled: 2,
      stale: 0,
    },
    workspace: {
      sharingMode: 'clone-per-agent',
      projectType: 'hub-managed',
      localCheckoutPath: '',
      warnings: [],
    },
    ...overrides,
  };
}

describe('scion-project-git-remote-dialog', () => {
  beforeAll(async () => {
    await import('./project-git-remote-dialog.js');
  });

  beforeEach(() => {
    resetServerFlagStateForTests();
    setServerFlags({});
  });

  afterEach(() => {
    vi.restoreAllMocks();
    document.body.innerHTML = '';
    resetServerFlagStateForTests();
  });

  async function mountDialog(
    project: Project = makeProject()
  ): Promise<ScionProjectGitRemoteDialog> {
    const el = document.createElement(
      'scion-project-git-remote-dialog'
    ) as ScionProjectGitRemoteDialog;
    el.duplicateDebounceMs = 0;
    document.body.appendChild(el);
    el.show(project);
    await el.updateComplete;
    return el;
  }

  it('pre-fills clone URL and default branch, and shows live credential, provider, SSH, and duplicate hints', async () => {
    setFeatureFlag(SCM_MULTI_PROVIDER_FLAG, true);
    setFeatureFlag(PROJECT_SSH_KEY_FLAG, true);

    vi.spyOn(globalThis, 'fetch').mockImplementation((input) => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
      if (url.includes('/api/v1/projects?gitRemote=')) {
        return Promise.resolve(
          jsonResponse({
            projects: [
              { id: 'proj-1', name: 'Acme Widgets' },
              { id: 'proj-2', name: 'Other Widgets' },
            ],
          })
        );
      }
      return Promise.resolve(jsonResponse({}));
    });

    const el = await mountDialog();
    const urlInput = el.shadowRoot?.querySelector(
      '[data-testid="git-remote-url-input"]'
    ) as HTMLInputElement;
    const branchInput = el.shadowRoot?.querySelector(
      '[data-testid="git-remote-branch-input"]'
    ) as HTMLInputElement;

    expect(urlInput.value).toBe('https://github.com/acme/widgets.git');
    expect(branchInput.value).toBe('main');
    expect(
      el.shadowRoot?.querySelector('[data-testid="detected-provider-badge"]')?.textContent
    ).toContain('GitHub');

    // Type embedded credential URL -> shows refusal hint and disables Review Changes
    urlInput.value = 'https://user:secret@gitlab.com/acme/widgets.git';
    urlInput.dispatchEvent(new Event('sl-input'));
    await el.updateComplete;

    expect(el.shadowRoot?.querySelector('[data-testid="credential-url-hint"]')).not.toBeNull();
    const reviewBtn = el.shadowRoot?.querySelector(
      '[data-testid="git-remote-review-btn"]'
    ) as HTMLElement & { disabled?: boolean };
    expect(reviewBtn.hasAttribute('disabled')).toBe(true);

    // Type SSH GitLab URL -> shows GitLab badge, SSH hint, and duplicate advisory excluding proj-1
    urlInput.value = 'git@gitlab.com:acme/widgets.git';
    urlInput.dispatchEvent(new Event('sl-input'));
    await el.updateComplete;

    expect(el.shadowRoot?.querySelector('[data-testid="credential-url-hint"]')).toBeNull();
    expect(
      el.shadowRoot?.querySelector('[data-testid="detected-provider-badge"]')?.textContent
    ).toContain('GitLab');
    expect(el.shadowRoot?.querySelector('[data-testid="ssh-transport-hint"]')).not.toBeNull();

    await vi.waitFor(() => {
      const dup = el.shadowRoot?.querySelector('[data-testid="duplicate-remote-advisory"]');
      expect(dup?.textContent).toContain('Other Widgets');
      expect(dup?.textContent).not.toContain('Acme Widgets');
    });
  });

  it('calls dryRun=true for Step 2 review, renders impact cards, and emits project-remote-updated on save', async () => {
    setFeatureFlag(SCM_MULTI_PROVIDER_FLAG, true);
    setFeatureFlag(PROJECT_SSH_KEY_FLAG, true);

    const preview = makePreviewResponse({
      workspace: {
        sharingMode: 'worktree-per-agent',
        projectType: 'linked',
        localCheckoutPath: '/Users/dev/acme-widgets',
        warnings: ['Broker-managed base clone is not automatically re-cloned.'],
      },
    });
    const updatedProject = makeProject({
      gitRemote: 'gitlab.com/acme/widgets',
      labels: {
        'scion.dev/clone-url': 'https://gitlab.com/acme/widgets.git',
        'scion.dev/default-branch': 'develop',
      },
    });

    const putBodies: unknown[] = [];
    vi.spyOn(globalThis, 'fetch').mockImplementation((input, init) => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
      if (url.includes('/git-remote') && init?.method === 'PUT') {
        const body = JSON.parse(typeof init.body === 'string' ? init.body : '{}') as {
          dryRun?: boolean;
        };
        putBodies.push(body);
        if (body.dryRun) {
          return Promise.resolve(jsonResponse(preview));
        }
        return Promise.resolve(
          jsonResponse({ ...preview, applied: true, project: updatedProject })
        );
      }
      return Promise.resolve(jsonResponse({ projects: [] }));
    });

    const el = await mountDialog();
    const urlInput = el.shadowRoot?.querySelector(
      '[data-testid="git-remote-url-input"]'
    ) as HTMLInputElement;
    const branchInput = el.shadowRoot?.querySelector(
      '[data-testid="git-remote-branch-input"]'
    ) as HTMLInputElement;

    urlInput.value = 'https://gitlab.com/acme/widgets.git';
    urlInput.dispatchEvent(new Event('sl-input'));
    branchInput.value = 'develop';
    branchInput.dispatchEvent(new Event('sl-input'));
    await el.updateComplete;

    const reviewBtn = el.shadowRoot?.querySelector(
      '[data-testid="git-remote-review-btn"]'
    ) as HTMLElement;
    reviewBtn.click();

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-testid="git-remote-step-review"]')).not.toBeNull();
    });

    expect(putBodies[0]).toEqual({
      gitRemote: 'https://gitlab.com/acme/widgets.git',
      defaultBranch: 'develop',
      dryRun: true,
    });

    // Diff & impact cards rendered
    expect(
      el.shadowRoot?.querySelector('[data-testid="change-kind-badge"]')?.textContent?.trim()
    ).toBe('Provider change');
    const ghWarn = el.shadowRoot?.querySelector('[data-testid="github-unbind-warning"]');
    const ghWarnText = ghWarn?.textContent?.replace(/\s+/g, ' ') ?? '';
    expect(ghWarnText).toContain('#9876');
    expect(ghWarnText).toContain('acme/shared-lib');
    expect(ghWarnText).toContain('2 GitHub triggers');

    const httpsCreds = el.shadowRoot?.querySelector('[data-testid="https-expected-secrets"]');
    expect(httpsCreds?.textContent).toContain('GITLAB_TOKEN');

    expect(
      el.shadowRoot?.querySelector('[data-testid="running-agents-note"]')?.textContent
    ).toContain('1 running agent');
    expect(
      el.shadowRoot?.querySelector('[data-testid="linked-checkout-callout"]')?.textContent
    ).toContain('git remote set-url origin https://gitlab.com/acme/widgets.git');
    expect(
      el.shadowRoot?.querySelector('[data-testid="workspace-warnings"]')?.textContent
    ).toContain('Broker-managed base clone');

    // Confirm button is danger variant when willUnbind=true
    const confirmBtn = el.shadowRoot?.querySelector(
      '[data-testid="git-remote-confirm-btn"]'
    ) as HTMLElement;
    expect(confirmBtn.getAttribute('variant')).toBe('danger');

    // Uncheck reconcileAgents and confirm save
    const reconcileBox = el.shadowRoot?.querySelector(
      '[data-testid="reconcile-agents-checkbox"]'
    ) as HTMLInputElement;
    reconcileBox.checked = false;
    reconcileBox.dispatchEvent(new Event('sl-change'));
    await el.updateComplete;

    const events: ProjectRemoteUpdatedDetail[] = [];
    el.addEventListener('project-remote-updated', (e: Event) => {
      events.push((e as CustomEvent<ProjectRemoteUpdatedDetail>).detail);
    });

    confirmBtn.click();

    await vi.waitFor(() => {
      expect(events.length).toBe(1);
    });

    expect(putBodies[1]).toEqual({
      gitRemote: 'https://gitlab.com/acme/widgets.git',
      defaultBranch: 'develop',
      dryRun: false,
      reconcileAgents: false,
    });
    expect(events[0].response.applied).toBe(true);
    expect(events[0].project?.gitRemote).toBe('gitlab.com/acme/widgets');
  });

  it('pre-selects single Hub-admin bindable installation and renders SSH host pin warning', async () => {
    setFeatureFlag(PROJECT_SSH_KEY_FLAG, true);

    const preview = makePreviewResponse({
      changeKind: 'same_owner',
      next: {
        gitRemote: 'github.com/acme/widgets-v2',
        cloneUrl: 'git@github.com:acme/widgets-v2.git',
        sourceUrl: 'git@github.com:acme/widgets-v2.git',
        defaultBranch: 'main',
        provider: 'github',
        transport: 'ssh',
      },
      githubApp: {
        previouslyAssociated: false,
        previousInstallationId: null,
        willUnbind: false,
        autoAssociateCandidate: null,
        bindableInstallations: [{ installationId: 5555, accountLogin: 'acme' }],
        extraReposCleared: [],
        activeTriggerCount: 0,
        newInstallationId: null,
      },
      scm: {
        provider: 'github',
        transport: 'ssh',
        matchingSecretKeys: [],
        expectedSecretKeys: [],
        sshKeyConfigured: true,
        sshHost: 'github.com',
        sshPort: 22,
        sshHostPinned: false,
      },
    });

    const putBodies: unknown[] = [];
    vi.spyOn(globalThis, 'fetch').mockImplementation((input, init) => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
      if (url.includes('/git-remote') && init?.method === 'PUT') {
        const body = JSON.parse(typeof init.body === 'string' ? init.body : '{}') as {
          dryRun?: boolean;
        };
        putBodies.push(body);
        return Promise.resolve(jsonResponse({ ...preview, applied: !body.dryRun }));
      }
      return Promise.resolve(jsonResponse({ projects: [] }));
    });

    const el = await mountDialog();
    const urlInput = el.shadowRoot?.querySelector(
      '[data-testid="git-remote-url-input"]'
    ) as HTMLInputElement;
    urlInput.value = 'git@github.com:acme/widgets-v2.git';
    urlInput.dispatchEvent(new Event('sl-input'));
    await el.updateComplete;

    (el.shadowRoot?.querySelector('[data-testid="git-remote-review-btn"]') as HTMLElement).click();

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-testid="impact-card-ssh"]')).not.toBeNull();
    });

    expect(
      el.shadowRoot?.querySelector('[data-testid="ssh-host-pin-status"]')?.textContent
    ).toContain('github.com:22 is not pinned');

    const confirmBtn = el.shadowRoot?.querySelector(
      '[data-testid="git-remote-confirm-btn"]'
    ) as HTMLElement;
    expect(confirmBtn.getAttribute('variant')).toBe('primary');

    confirmBtn.click();

    await vi.waitFor(() => {
      expect(putBodies.length).toBe(2);
    });

    expect(putBodies[1]).toMatchObject({
      dryRun: false,
      githubInstallationId: 5555,
      reconcileAgents: true,
    });
  });
});
