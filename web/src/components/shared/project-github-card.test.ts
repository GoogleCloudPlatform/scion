/**
 * Tests for Project GitHub App card (M1.1, extracted in M1.5):
 * - Read-only permissions table rendering including cap reasons
 * - Bind installation button shown only when can.bind is true
 * - Client-side candidate filtering (active + case-insensitive owner match)
 * - Confirm dialog copy and PUT /projects/{id}/github-installation
 */

import { describe, it, expect, vi, beforeAll, afterEach } from 'vitest';
import type { ProjectGitHubInfo, GitHubInstallation } from '../../shared/types.js';
import {
  filterBindableGitHubInstallations,
  formatGitHubCapReason,
  formatMissingTriggerPermissions,
  type ScionProjectGithubCard,
} from './project-github-card.js';

vi.mock('./confirm-dialog.js', () => ({
  showConfirm: vi.fn(),
}));

import { showConfirm } from './confirm-dialog.js';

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
      basis: 'creator_pull',
      write_allowed: false,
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
      mode: 'custom',
      app_grant_known: true,
      requested: { contents: 'write', issues: 'write', metadata: 'read' },
      app_granted: { contents: 'write', issues: 'read', metadata: 'read' },
      effective: { contents: 'read', issues: 'read', metadata: 'read' },
      capped: ['contents', 'issues'],
      cap_reasons: {
        contents: 'association_read_only',
        issues: 'app_grant',
      },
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

function createFetchHandler(opts: {
  githubInfo: ProjectGitHubInfo;
  installations?: GitHubInstallation[];
  onBindPut?: (body: { installation_id: number }) => void;
}) {
  return (url: string | URL | Request, init?: RequestInit): Promise<Response> => {
    const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;

    if (init?.method === 'PUT' && path.includes('/github-installation')) {
      const body = JSON.parse(init.body as string) as { installation_id: number };
      opts.onBindPut?.(body);
      return Promise.resolve(
        new Response(
          JSON.stringify({
            project_id: 'proj-gh-1',
            installation_id: body.installation_id,
            status: 'associated',
          }),
          { status: 200, headers: { 'Content-Type': 'application/json' } }
        )
      );
    }

    if (path.includes('/api/v1/github-app/installations')) {
      return Promise.resolve(
        new Response(
          JSON.stringify({
            installations: opts.installations ?? [],
            total: (opts.installations ?? []).length,
          }),
          { status: 200, headers: { 'Content-Type': 'application/json' } }
        )
      );
    }

    if (path.endsWith('/api/v1/projects/proj-gh-1/github')) {
      return Promise.resolve(
        new Response(JSON.stringify(opts.githubInfo), {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        })
      );
    }

    return Promise.resolve(
      new Response(JSON.stringify({}), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      })
    );
  };
}

async function mountCard(
  fetchHandler: (url: string | URL | Request, init?: RequestInit) => Promise<Response>
): Promise<ScionProjectGithubCard> {
  vi.stubGlobal('fetch', vi.fn(fetchHandler));
  const el = document.createElement('scion-project-github-card') as ScionProjectGithubCard;
  el.projectId = 'proj-gh-1';
  document.body.appendChild(el);
  await el.updateComplete;
  await new Promise((resolve) => setTimeout(resolve, 250));
  await el.updateComplete;
  return el;
}

describe('Project GitHub App card (M1.1)', () => {
  beforeAll(async () => {
    await import('./project-github-card.js');
  });

  afterEach(() => {
    document.body.innerHTML = '';
    vi.restoreAllMocks();
    vi.clearAllMocks();
  });

  it('filters installations to active ones matching remote owner case-insensitively', () => {
    const installs: GitHubInstallation[] = [
      {
        installation_id: 1,
        account_login: 'other',
        account_type: 'Organization',
        app_id: 1,
        status: 'active',
      },
      {
        installation_id: 2,
        account_login: 'acme',
        account_type: 'Organization',
        app_id: 1,
        status: 'suspended',
      },
      {
        installation_id: 3,
        account_login: 'acme',
        account_type: 'Organization',
        app_id: 1,
        status: 'active',
      },
      {
        installation_id: 4,
        account_login: 'ACME',
        account_type: 'Organization',
        app_id: 1,
        status: 'active',
      },
    ];
    const filtered = filterBindableGitHubInstallations(installs, 'Acme');
    expect(filtered.map((i) => i.installation_id)).toEqual([3, 4]);
  });

  it('formats cap reasons clearly', () => {
    expect(formatGitHubCapReason('app_grant', 'write')).toContain('App not granted write');
    expect(formatGitHubCapReason('association_read_only', 'write')).toContain(
      'Association is read-only'
    );
  });

  it('renders the read-only permissions table with cap reasons and mode badge', async () => {
    const el = await mountCard(createFetchHandler({ githubInfo: makeProjectGitHub() }));
    const root = el.shadowRoot!;

    const table = root.querySelector('[data-testid="github-permissions-table"]');
    expect(table).not.toBeNull();
    expect(root.querySelector('[data-testid="github-perm-mode"]')?.textContent?.trim()).toBe(
      'Custom'
    );

    const contentsRow = table!.querySelector('tr[data-permission="contents"]')!;
    expect(contentsRow.textContent).toContain('Contents');
    expect(contentsRow.textContent).toContain('write');
    expect(contentsRow.textContent).toContain('read');
    expect(contentsRow.textContent).toContain('Association is read-only — ask a hub admin to bind');

    const issuesRow = table!.querySelector('tr[data-permission="issues"]')!;
    expect(issuesRow.textContent).toContain('App not granted write — update the App on GitHub');
  });

  it('shows Bind installation button only when can.bind is true', async () => {
    const elDenied = await mountCard(
      createFetchHandler({
        githubInfo: makeProjectGitHub({
          can: {
            bind: false,
            unbind: true,
            check: true,
            edit_permissions: true,
            edit_extra_repos: true,
            discover: false,
          },
        }),
      })
    );
    expect(elDenied.shadowRoot!.querySelector('[data-testid="github-bind-button"]')).toBeNull();
    elDenied.remove();

    const elAllowed = await mountCard(
      createFetchHandler({
        githubInfo: makeProjectGitHub({
          can: {
            bind: true,
            unbind: true,
            check: true,
            edit_permissions: true,
            edit_extra_repos: true,
            discover: true,
          },
        }),
      })
    );
    expect(
      elAllowed.shadowRoot!.querySelector('[data-testid="github-bind-button"]')
    ).not.toBeNull();
  });

  it('hides all write buttons on a connected project when can flags are all false', async () => {
    const el = await mountCard(
      createFetchHandler({
        githubInfo: makeProjectGitHub({
          can: {
            bind: false,
            unbind: false,
            check: false,
            edit_permissions: false,
            edit_extra_repos: false,
            discover: false,
          },
        }),
      })
    );
    const root = el.shadowRoot!;
    expect(root.querySelector('[data-testid="github-app-section"]')).not.toBeNull();
    expect(root.querySelector('[data-testid="github-bind-button"]')).toBeNull();
    expect(root.querySelector('[data-testid="github-check-button"]')).toBeNull();
    expect(root.querySelector('[data-testid="github-remove-button"]')).toBeNull();
    expect(root.querySelector('[data-testid="github-configure-link"]')).toBeNull();
  });

  it('shows unloaded App permissions note, neutral unverified copy, bound_by_name, and install link', async () => {
    const elUnloaded = await mountCard(
      createFetchHandler({
        githubInfo: makeProjectGitHub({
          association: {
            installation_id: 4412,
            account_login: 'acme',
            basis: null,
            write_allowed: false,
            authorized: false,
            verified: false,
            error_code: 'association_unverified',
            reason: 'GitHub App association could not be verified.',
          },
          permissions: {
            mode: 'default',
            app_grant_known: false,
            requested: { contents: 'write', metadata: 'read' },
            app_granted: null,
            effective: {},
            capped: [],
            cap_reasons: {},
          },
        }),
      })
    );
    const rootUnloaded = elUnloaded.shadowRoot!;
    expect(
      rootUnloaded.querySelector('[data-testid="github-app-perms-unloaded"]')?.textContent
    ).toContain('App permissions not yet loaded');
    const unverifiedEl = rootUnloaded.querySelector(
      '[data-testid="github-association-unverified"]'
    );
    expect(unverifiedEl?.textContent).toContain('Unverified');
    expect(rootUnloaded.textContent).not.toContain('Not authorized');
    expect(rootUnloaded.textContent).not.toContain('App not granted');
    elUnloaded.remove();

    const elBound = await mountCard(
      createFetchHandler({
        githubInfo: makeProjectGitHub({
          association: {
            installation_id: 4412,
            account_login: 'acme',
            basis: 'admin_binding',
            write_allowed: true,
            bound_by: 'user-uuid-123',
            bound_by_name: 'Dana Admin',
            bound_at: '2026-11-20T12:00:00Z',
            authorized: true,
            verified: true,
            error_code: '',
            reason: '',
          },
        }),
      })
    );
    expect(elBound.shadowRoot!.textContent?.replace(/\s+/g, ' ')).toContain(
      'Bound by Dana Admin on'
    );
    elBound.remove();

    const elUnassoc = await mountCard(
      createFetchHandler({
        githubInfo: makeProjectGitHub({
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
        }),
      })
    );
    const installLink = elUnassoc.shadowRoot!.querySelector(
      '[data-testid="github-install-link"]'
    ) as HTMLAnchorElement | null;
    expect(installLink).not.toBeNull();
    expect(installLink?.href).toBe('https://github.com/apps/scion-bot/installations/new');
  });

  it('filters candidates, prompts with confirm dialog copy, and sends PUT bind', async () => {
    const boundBodies: Array<{ installation_id: number }> = [];
    vi.mocked(showConfirm).mockResolvedValueOnce(true);

    const el = await mountCard(
      createFetchHandler({
        githubInfo: makeProjectGitHub({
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
        }),
        installations: [
          {
            installation_id: 100,
            account_login: 'wrong-org',
            account_type: 'Organization',
            app_id: 1,
            status: 'active',
          },
          {
            installation_id: 200,
            account_login: 'acme',
            account_type: 'Organization',
            app_id: 1,
            status: 'suspended',
          },
          {
            installation_id: 4412,
            account_login: 'acme',
            account_type: 'Organization',
            app_id: 1,
            status: 'active',
          },
        ],
        onBindPut: (body) => boundBodies.push(body),
      })
    );

    const bindBtn = el.shadowRoot!.querySelector(
      '[data-testid="github-bind-button"]'
    ) as HTMLElement;
    expect(bindBtn).not.toBeNull();
    bindBtn.click();
    await new Promise((resolve) => setTimeout(resolve, 100));
    await el.updateComplete;

    expect(showConfirm).toHaveBeenCalledTimes(1);
    const confirmMsg = vi.mocked(showConfirm).mock.calls[0][0];
    expect(confirmMsg).toContain('acme');
    expect(confirmMsg).toContain('#4412');
    expect(confirmMsg).toContain(
      "authorized by your hub-admin binding, not the creator's GitHub access"
    );
    expect(boundBodies).toEqual([{ installation_id: 4412 }]);
  });

  it('shows multi-candidate bind picker when multiple active installations match owner', async () => {
    const boundBodies: Array<{ installation_id: number }> = [];
    vi.mocked(showConfirm).mockResolvedValueOnce(true);

    const el = await mountCard(
      createFetchHandler({
        githubInfo: makeProjectGitHub({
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
        }),
        installations: [
          {
            installation_id: 100,
            account_login: 'wrong-org',
            account_type: 'Organization',
            app_id: 1,
            status: 'active',
          },
          {
            installation_id: 4412,
            account_login: 'acme',
            account_type: 'Organization',
            app_id: 1,
            status: 'active',
          },
          {
            installation_id: 5512,
            account_login: 'ACME',
            account_type: 'Organization',
            app_id: 1,
            status: 'active',
          },
        ],
        onBindPut: (body) => boundBodies.push(body),
      })
    );

    const bindBtn = el.shadowRoot!.querySelector(
      '[data-testid="github-bind-button"]'
    ) as HTMLElement;
    bindBtn.click();
    await new Promise((resolve) => setTimeout(resolve, 100));
    await el.updateComplete;

    const picker = el.shadowRoot!.querySelector('[data-testid="github-bind-picker"]');
    expect(picker).not.toBeNull();
    expect(picker!.textContent).toContain('#4412');
    expect(picker!.textContent).toContain('#5512');
    expect(showConfirm).not.toHaveBeenCalled();

    const candidateButtons = picker!.querySelectorAll('sl-button');
    expect(candidateButtons.length).toBe(2);
    (candidateButtons[1] as HTMLElement).click();
    await new Promise((resolve) => setTimeout(resolve, 100));
    await el.updateComplete;

    expect(showConfirm).toHaveBeenCalledTimes(1);
    expect(vi.mocked(showConfirm).mock.calls[0][0]).toContain('#5512');
    expect(boundBodies).toEqual([{ installation_id: 5512 }]);
  });

  it('renders section="permissions" and section="connection" from pre-supplied .info without fetching /github', async () => {
    const fetchMock = vi.fn(() =>
      Promise.resolve(
        new Response(JSON.stringify({}), {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        })
      )
    );
    vi.stubGlobal('fetch', fetchMock);

    // Agent access tab: section="permissions" with pre-supplied .info
    const permCard = document.createElement('scion-project-github-card') as ScionProjectGithubCard;
    permCard.projectId = 'proj-gh-1';
    permCard.section = 'permissions';
    permCard.info = makeProjectGitHub();
    document.body.appendChild(permCard);
    await permCard.updateComplete;

    const permRoot = permCard.shadowRoot!;
    expect(permRoot.querySelector('[data-testid="github-permissions-section"]')).not.toBeNull();
    expect(permRoot.querySelector('[data-testid="github-permissions-table"]')).not.toBeNull();
    expect(permRoot.querySelector('[data-testid="github-bind-button"]')).toBeNull();
    expect(permRoot.querySelector('[data-testid="github-check-button"]')).toBeNull();
    expect(fetchMock).not.toHaveBeenCalled();
    permCard.remove();

    // Connection tab: section="connection" with pre-supplied .info
    const connCard = document.createElement('scion-project-github-card') as ScionProjectGithubCard;
    connCard.projectId = 'proj-gh-1';
    connCard.section = 'connection';
    connCard.info = makeProjectGitHub();
    document.body.appendChild(connCard);
    await connCard.updateComplete;

    const connRoot = connCard.shadowRoot!;
    expect(connRoot.querySelector('[data-testid="github-app-section"]')).not.toBeNull();
    expect(connRoot.querySelector('[data-testid="github-bind-button"]')).not.toBeNull();
    expect(connRoot.querySelector('[data-testid="github-check-button"]')).not.toBeNull();
    expect(connRoot.querySelector('[data-testid="github-remove-button"]')).not.toBeNull();
    expect(connRoot.querySelector('[data-testid="github-permissions-table"]')).toBeNull();
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it('hides permissions editor controls when can.edit_permissions is false', async () => {
    const el = await mountCard(
      createFetchHandler({
        githubInfo: makeProjectGitHub({
          can: {
            bind: false,
            unbind: false,
            check: false,
            edit_permissions: false,
            edit_extra_repos: false,
            discover: false,
          },
        }),
      })
    );
    const root = el.shadowRoot!;
    expect(root.querySelector('[data-testid="github-permissions-table"]')).not.toBeNull();
    expect(root.querySelector('[data-testid="github-perm-mode-toggle"]')).toBeNull();
    expect(root.querySelector('[data-testid="github-perm-actions"]')).toBeNull();
    expect(root.querySelector('[data-testid="github-perm-select-contents"]')).toBeNull();
    // Custom-beyond-App-grant warning still shows in read-only view for issues (write > read).
    expect(
      root.querySelector('[data-testid="github-perm-beyond-grant-issues"]')?.textContent
    ).toContain('The App does not grant this; tokens will fail until the App is updated');
    expect(root.querySelector('[data-testid="github-perm-beyond-grant-contents"]')).toBeNull();
  });

  it('round-trips custom permissions save (PUT) and reset (DELETE) and shows beyond-grant warnings', async () => {
    const putPayloads: Array<Record<string, string>> = [];
    let deleteCount = 0;
    let currentInfo = makeProjectGitHub({
      permissions: {
        mode: 'default',
        app_grant_known: true,
        requested: { contents: 'write', pull_requests: 'write', issues: 'write', metadata: 'read' },
        app_granted: { contents: 'write', pull_requests: 'read', issues: 'read', metadata: 'read' },
        effective: { contents: 'write', pull_requests: 'read', issues: 'read', metadata: 'read' },
        capped: ['pull_requests', 'issues'],
        cap_reasons: { pull_requests: 'app_grant', issues: 'app_grant' },
      },
    });

    const fetchHandler = (url: string | URL | Request, init?: RequestInit): Promise<Response> => {
      const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
      if (
        init?.method === 'PUT' &&
        path.endsWith('/api/v1/projects/proj-gh-1/github-permissions')
      ) {
        const body = JSON.parse(init.body as string) as Record<string, string>;
        putPayloads.push(body);
        currentInfo = makeProjectGitHub({
          permissions: {
            mode: 'custom',
            app_grant_known: true,
            requested: body,
            app_granted: {
              contents: 'write',
              pull_requests: 'read',
              issues: 'read',
              metadata: 'read',
            },
            effective: body,
            capped: [],
            cap_reasons: {},
          },
        });
        return Promise.resolve(
          new Response(JSON.stringify(body), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        );
      }
      if (
        init?.method === 'DELETE' &&
        path.endsWith('/api/v1/projects/proj-gh-1/github-permissions')
      ) {
        deleteCount++;
        currentInfo = makeProjectGitHub({
          permissions: {
            mode: 'default',
            app_grant_known: true,
            requested: {
              contents: 'write',
              pull_requests: 'write',
              issues: 'write',
              metadata: 'read',
            },
            app_granted: {
              contents: 'write',
              pull_requests: 'read',
              issues: 'read',
              metadata: 'read',
            },
            effective: {
              contents: 'write',
              pull_requests: 'read',
              issues: 'read',
              metadata: 'read',
            },
            capped: ['pull_requests', 'issues'],
            cap_reasons: { pull_requests: 'app_grant', issues: 'app_grant' },
          },
        });
        return Promise.resolve(new Response(null, { status: 204 }));
      }
      if (path.endsWith('/api/v1/projects/proj-gh-1/github')) {
        return Promise.resolve(
          new Response(JSON.stringify(currentInfo), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        );
      }
      return Promise.resolve(new Response('{}', { status: 200 }));
    };

    const el = await mountCard(fetchHandler);
    el.section = 'permissions';
    await el.updateComplete;
    const root = el.shadowRoot!;

    // Initially in default mode: no selects, no reset button, no beyond-grant warning.
    expect(root.querySelector('[data-testid="github-perm-select-contents"]')).toBeNull();
    expect(root.querySelector('[data-testid="github-perm-reset-button"]')).toBeNull();
    expect(root.querySelector('[data-testid="github-perm-beyond-grant-issues"]')).toBeNull();

    // Switch mode toggle to Custom.
    const modeGroup = root.querySelector(
      '[data-testid="github-perm-mode-toggle"]'
    ) as HTMLElement & {
      value: string;
    };
    expect(modeGroup).not.toBeNull();
    modeGroup.value = 'custom';
    modeGroup.dispatchEvent(new CustomEvent('sl-change', { bubbles: true, composed: true }));
    await el.updateComplete;

    // Now selects render, seeded from effective (capped) defaults so issues is 'read' (no beyond-grant warning yet).
    const issuesSelect = root.querySelector('[data-testid="github-perm-select-issues"]') as
      | (HTMLElement & { value: string })
      | null;
    const prSelect = root.querySelector('[data-testid="github-perm-select-pull_requests"]') as
      | (HTMLElement & { value: string })
      | null;
    const checksSelect = root.querySelector('[data-testid="github-perm-select-checks"]') as
      | (HTMLElement & { value: string })
      | null;
    expect(issuesSelect).not.toBeNull();
    expect(issuesSelect!.getAttribute('value')).toBe('read');
    expect(root.querySelector('[data-testid="github-perm-beyond-grant-issues"]')).toBeNull();

    // Edit: set pull_requests=none, issues=read, checks=write (exceeds App grant of none).
    prSelect!.value = '';
    prSelect!.dispatchEvent(new CustomEvent('sl-change', { bubbles: true, composed: true }));
    issuesSelect!.value = 'read';
    issuesSelect!.dispatchEvent(new CustomEvent('sl-change', { bubbles: true, composed: true }));
    checksSelect!.value = 'write';
    checksSelect!.dispatchEvent(new CustomEvent('sl-change', { bubbles: true, composed: true }));
    await el.updateComplete;

    expect(root.querySelector('[data-testid="github-perm-beyond-grant-issues"]')).toBeNull();
    expect(
      root.querySelector('[data-testid="github-perm-beyond-grant-checks"]')?.textContent
    ).toContain('The App does not grant this; tokens will fail until the App is updated');

    // Save -> PUT /github-permissions.
    const saveBtn = root.querySelector('[data-testid="github-perm-save-button"]') as HTMLElement;
    expect(saveBtn).not.toBeNull();
    saveBtn.click();
    await vi.waitFor(async () => {
      await el.updateComplete;
      expect(putPayloads).toHaveLength(1);
      expect(root.querySelector('[data-testid="github-perm-mode"]')?.textContent?.trim()).toBe(
        'Custom'
      );
    });

    expect(putPayloads[0]).toEqual({
      contents: 'write',
      issues: 'read',
      checks: 'write',
      metadata: 'read',
    });

    // Reset to defaults -> DELETE /github-permissions.
    const resetBtn = root.querySelector('[data-testid="github-perm-reset-button"]') as HTMLElement;
    expect(resetBtn).not.toBeNull();
    resetBtn.click();
    await vi.waitFor(async () => {
      await el.updateComplete;
      expect(deleteCount).toBe(1);
      expect(root.querySelector('[data-testid="github-perm-mode"]')?.textContent?.trim()).toBe(
        'Default'
      );
    });
  });

  it('shows a Workflows row whose selector offers only none/write and saves workflows: write', async () => {
    const putPayloads: Array<Record<string, string>> = [];
    const info = makeProjectGitHub({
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
      permissions: {
        mode: 'default',
        app_grant_known: true,
        requested: { contents: 'write', pull_requests: 'write', issues: 'write', metadata: 'read' },
        app_granted: {
          contents: 'write',
          pull_requests: 'write',
          issues: 'write',
          metadata: 'read',
          workflows: 'write',
        },
        effective: { contents: 'write', pull_requests: 'write', issues: 'write', metadata: 'read' },
        capped: [],
        cap_reasons: {},
      },
    });

    const el = await mountCard((url, init) => {
      const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
      if (
        init?.method === 'PUT' &&
        path.endsWith('/api/v1/projects/proj-gh-1/github-permissions')
      ) {
        const body = JSON.parse(init.body as string) as Record<string, string>;
        putPayloads.push(body);
        return Promise.resolve(
          new Response(JSON.stringify(body), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        );
      }
      if (path.endsWith('/api/v1/projects/proj-gh-1/github')) {
        return Promise.resolve(
          new Response(JSON.stringify(info), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        );
      }
      return Promise.resolve(new Response('{}', { status: 200 }));
    });
    el.section = 'permissions';
    await el.updateComplete;
    const root = el.shadowRoot!;

    // Default mode: the Workflows row is listed, not requested, and shows the App grant.
    const workflowsRow = root.querySelector('tr[data-permission="workflows"]');
    expect(workflowsRow).not.toBeNull();
    const cells = Array.from(workflowsRow!.querySelectorAll('td')).map((td) =>
      td.textContent?.trim()
    );
    expect(cells.slice(0, 4)).toEqual(['Workflows', '—', 'write', '—']);
    // Not requested: no caution.
    expect(root.querySelector('[data-testid="github-perm-caution-workflows"]')).toBeNull();
    const rowKeys = Array.from(root.querySelectorAll('tr[data-permission]')).map((tr) =>
      tr.getAttribute('data-permission')
    );
    expect(rowKeys).toEqual([
      'contents',
      'pull_requests',
      'issues',
      'checks',
      'actions',
      'workflows',
      'metadata',
    ]);

    const modeGroup = root.querySelector(
      '[data-testid="github-perm-mode-toggle"]'
    ) as HTMLElement & { value: string };
    modeGroup.value = 'custom';
    modeGroup.dispatchEvent(new CustomEvent('sl-change', { bubbles: true, composed: true }));
    await el.updateComplete;

    const optionValues = (key: string): Array<string | null> =>
      Array.from(root.querySelectorAll(`[data-testid="github-perm-select-${key}"] sl-option`)).map(
        (o) => o.getAttribute('value')
      );
    expect(optionValues('workflows')).toEqual(['', 'write']);
    expect(optionValues('contents')).toEqual(['', 'read', 'write']);

    const workflowsSelect = root.querySelector('[data-testid="github-perm-select-workflows"]') as
      | (HTMLElement & { value: string })
      | null;
    expect(workflowsSelect).not.toBeNull();
    // Seeded from the defaults, which never include workflows.
    expect(workflowsSelect!.getAttribute('value')).toBe('');

    // A read value (not offered, but settable programmatically) is normalized away.
    workflowsSelect!.value = 'read';
    workflowsSelect!.dispatchEvent(new CustomEvent('sl-change', { bubbles: true, composed: true }));
    await el.updateComplete;
    expect(workflowsSelect!.getAttribute('value')).toBe('');
    expect(root.querySelector('[data-testid="github-perm-caution-workflows"]')).toBeNull();

    workflowsSelect!.value = 'write';
    workflowsSelect!.dispatchEvent(new CustomEvent('sl-change', { bubbles: true, composed: true }));
    await el.updateComplete;
    expect(workflowsSelect!.getAttribute('value')).toBe('write');
    // The App grants workflows, so no beyond-grant warning, but selecting
    // write shows the CI caution in the Note column.
    expect(root.querySelector('[data-testid="github-perm-beyond-grant-workflows"]')).toBeNull();
    const caution = root.querySelector('[data-testid="github-perm-caution-workflows"]');
    expect(caution).not.toBeNull();
    expect(caution!.textContent).toContain('CI workflows');
    expect(caution!.closest('tr')?.getAttribute('data-permission')).toBe('workflows');
    // Only the Workflows row carries it.
    expect(root.querySelectorAll('[data-testid^="github-perm-caution-"]')).toHaveLength(1);

    const saveBtn = root.querySelector('[data-testid="github-perm-save-button"]') as HTMLElement;
    saveBtn.click();
    await vi.waitFor(() => {
      expect(putPayloads).toHaveLength(1);
    });
    expect(putPayloads[0]).toEqual({
      contents: 'write',
      pull_requests: 'write',
      issues: 'write',
      metadata: 'read',
      workflows: 'write',
    });
  });

  it('renders triggers missing_permissions hint only when present', async () => {
    expect(formatMissingTriggerPermissions(['issues:write', 'contents:read'])).toBe(
      'Issues: write, Contents: read'
    );

    // Absent triggers_readiness -> no hint.
    const elWithout = await mountCard(createFetchHandler({ githubInfo: makeProjectGitHub() }));
    expect(
      elWithout.shadowRoot!.querySelector('[data-testid="github-triggers-missing-perms"]')
    ).toBeNull();
    elWithout.remove();

    // Present with non-empty missing_permissions -> renders hint.
    const elWith = await mountCard(
      createFetchHandler({
        githubInfo: makeProjectGitHub({
          triggers_readiness: {
            ready: false,
            missing_permissions: ['issues:write'],
          },
        }),
      })
    );
    const hint = elWith.shadowRoot!.querySelector('[data-testid="github-triggers-missing-perms"]');
    expect(hint?.textContent?.trim()).toBe('Triggers also need Issues: write');
  });

  it('seeds Custom draft from effective (capped) permissions on a git-only App', async () => {
    const putPayloads: Array<Record<string, string>> = [];
    const gitOnlyInfo = makeProjectGitHub({
      permissions: {
        mode: 'default',
        app_grant_known: true,
        requested: {
          contents: 'write',
          pull_requests: 'write',
          issues: 'write',
          metadata: 'read',
        },
        app_granted: {
          contents: 'write',
          metadata: 'read',
        },
        effective: {
          contents: 'write',
          metadata: 'read',
        },
        capped: ['pull_requests', 'issues'],
        cap_reasons: {
          pull_requests: 'app_grant',
          issues: 'app_grant',
        },
      },
    });

    const el = await mountCard((url, init) => {
      const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
      if (
        init?.method === 'PUT' &&
        path.endsWith('/api/v1/projects/proj-gh-1/github-permissions')
      ) {
        const body = JSON.parse(init.body as string) as Record<string, string>;
        putPayloads.push(body);
        return Promise.resolve(
          new Response(JSON.stringify(body), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        );
      }
      if (path.endsWith('/api/v1/projects/proj-gh-1/github')) {
        return Promise.resolve(
          new Response(JSON.stringify(gitOnlyInfo), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        );
      }
      return Promise.resolve(new Response('{}', { status: 200 }));
    });
    el.section = 'permissions';
    await el.updateComplete;
    const root = el.shadowRoot!;

    // Switch to Custom and immediately Save without edits.
    const modeGroup = root.querySelector(
      '[data-testid="github-perm-mode-toggle"]'
    ) as HTMLElement & {
      value: string;
    };
    modeGroup.value = 'custom';
    modeGroup.dispatchEvent(new CustomEvent('sl-change', { bubbles: true, composed: true }));
    await el.updateComplete;

    // No beyond-grant warnings should appear on the seeded draft, and stale cap reasons on capped rows are suppressed.
    expect(root.querySelector('[data-testid="github-perm-beyond-grant-issues"]')).toBeNull();
    expect(root.querySelector('[data-testid="github-perm-beyond-grant-pull_requests"]')).toBeNull();

    const saveBtn = root.querySelector('[data-testid="github-perm-save-button"]') as HTMLElement;
    saveBtn.click();
    await vi.waitFor(() => {
      expect(putPayloads).toHaveLength(1);
    });

    // PUT body must contain only the App-granted effective permissions (not issues or pull_requests).
    expect(putPayloads[0]).toEqual({
      contents: 'write',
      metadata: 'read',
    });
  });
});

describe('Project GitHub App card — non-admin connect experience (M1.3)', () => {
  beforeAll(async () => {
    await import('./project-github-card.js');
  });

  afterEach(() => {
    document.body.innerHTML = '';
    vi.restoreAllMocks();
    vi.clearAllMocks();
  });

  function makeUnassociatedInfo(overrides?: Partial<ProjectGitHubInfo>): ProjectGitHubInfo {
    return makeProjectGitHub({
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
      ...overrides,
    });
  }

  it('shows How to connect with both §3.5 paths for a non-admin project reader, never offers Bind, and makes no discovery or installation-list requests', async () => {
    const requestedUrls: string[] = [];
    const readerInfo = makeUnassociatedInfo({
      app: {
        configured: true,
        slug: 'scion-bot',
        web_host: 'github.com',
        installation_url: 'https://github.com/apps/scion-bot/installations/new',
      },
      remote: { owner: 'acme', repo: 'web', on_app_host: true },
      can: {
        bind: false,
        unbind: false,
        check: false,
        edit_permissions: false,
        edit_extra_repos: false,
        discover: false,
      },
    });

    const el = await mountCard((url, init) => {
      const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
      requestedUrls.push(`${init?.method ?? 'GET'} ${path}`);
      return createFetchHandler({ githubInfo: readerInfo })(url, init);
    });
    el.projectSlug = 'web-alice';
    el.section = 'connection';
    await el.updateComplete;

    const root = el.shadowRoot!;
    expect(root.querySelector('[data-testid="github-app-section"]')).not.toBeNull();
    const howToConnect = root.querySelector('[data-testid="github-how-to-connect"]');
    expect(howToConnect).not.toBeNull();

    // Option 1: hub admin bind with exact CLI command using project slug
    const optAdmin = root.querySelector('[data-testid="github-connect-option-admin"]');
    expect(optAdmin?.textContent).toContain('scion project github bind --project web-alice');

    // Option 2: creator personal GitHub token in user secrets
    const optCreator = root.querySelector('[data-testid="github-connect-option-creator"]');
    expect(optCreator?.textContent).toContain('GITHUB_TOKEN');
    expect(optCreator?.textContent).toContain('acme/web');
    expect(optCreator?.textContent).toContain("Only the project creator's token counts.");
    const secretsLink = optCreator?.querySelector('a[href="/profile/secrets"]');
    expect(secretsLink).not.toBeNull();

    // Never offered Bind or Discover
    expect(root.querySelector('[data-testid="github-bind-button"]')).toBeNull();
    expect(root.querySelector('[data-testid="github-discover-button"]')).toBeNull();
    expect(root.querySelector('[data-testid="github-install-link"]')).toBeNull();

    // Request log must contain no discovery or installation-list calls
    expect(requestedUrls.some((u) => u.includes('/api/v1/github-app/installations'))).toBe(false);
    expect(requestedUrls.some((u) => u.includes('/discover'))).toBe(false);
  });

  it('shows Discover button and install link alongside the two paths when can.bind is false and can.discover is true', async () => {
    const discoverOnlyInfo = makeUnassociatedInfo({
      app: {
        configured: true,
        slug: 'scion-bot',
        web_host: 'github.com',
        installation_url: 'https://github.com/apps/scion-bot/installations/new',
      },
      remote: { owner: 'acme', repo: 'web', on_app_host: true },
      can: {
        bind: false,
        unbind: false,
        check: false,
        edit_permissions: false,
        edit_extra_repos: false,
        discover: true,
      },
    });

    const el = await mountCard(createFetchHandler({ githubInfo: discoverOnlyInfo }));
    el.projectSlug = 'web-alice';
    el.section = 'connection';
    await el.updateComplete;

    const root = el.shadowRoot!;
    expect(root.querySelector('[data-testid="github-how-to-connect"]')).not.toBeNull();
    expect(root.querySelector('[data-testid="github-discover-button"]')).not.toBeNull();
    expect(root.querySelector('[data-testid="github-install-link"]')).not.toBeNull();
    expect(root.querySelector('[data-testid="github-bind-button"]')).toBeNull();
  });

  it('shows Bind installation (and not the non-admin paths) when can.bind is true on an unassociated project', async () => {
    const binderInfo = makeUnassociatedInfo({
      can: {
        bind: true,
        unbind: true,
        check: true,
        edit_permissions: true,
        edit_extra_repos: true,
        discover: true,
      },
    });

    const el = await mountCard(createFetchHandler({ githubInfo: binderInfo }));
    el.projectSlug = 'acme-api';
    el.section = 'connection';
    await el.updateComplete;

    const root = el.shadowRoot!;
    expect(root.querySelector('[data-testid="github-bind-button"]')).not.toBeNull();
    expect(root.querySelector('[data-testid="github-how-to-connect"]')).toBeNull();
  });

  it('stays hidden for non-GitHub remotes and makes no admin endpoint requests', async () => {
    const requestedUrls: string[] = [];
    const nonGitHubInfo = makeUnassociatedInfo({
      remote: { owner: '', repo: '', on_app_host: false },
      can: {
        bind: false,
        unbind: false,
        check: false,
        edit_permissions: false,
        edit_extra_repos: false,
        discover: false,
      },
    });

    const el = await mountCard((url, init) => {
      const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
      requestedUrls.push(`${init?.method ?? 'GET'} ${path}`);
      return createFetchHandler({ githubInfo: nonGitHubInfo })(url, init);
    });
    el.section = 'connection';
    await el.updateComplete;

    expect(el.shadowRoot!.querySelector('[data-testid="github-app-section"]')).toBeNull();
    expect(requestedUrls.some((u) => u.includes('/api/v1/github-app/installations'))).toBe(false);
  });
});
