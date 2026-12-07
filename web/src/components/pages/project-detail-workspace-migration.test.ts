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
 * Tests for workspace migration menu visibility and banners on project-detail.ts
 * (ptone/scion#10857, design §5 & §6).
 */

import { describe, it, expect, vi, beforeAll, beforeEach, afterEach } from 'vitest';

vi.mock('../../utils/toast.js', () => ({
  showToast: vi.fn(),
}));

import { showToast } from '../../utils/toast.js';
import type { Capabilities, PageData, Project, UserRole } from '../../shared/types.js';
import type { ProjectWorkspaceMigration } from '../../client/workspace-migration.js';
import { clearAdminStatus } from '../../client/admin-status.js';
import { resetHubProjectCapabilitiesCache } from '../../client/hub-capabilities.js';
import {
  WORKSPACE_MIGRATION_FLAG,
  resetServerFlagStateForTests,
  setFeatureFlag,
} from '../../utils/feature-flags.js';

class FakeEventSource extends EventTarget {
  static readonly CONNECTING = 0;
  static readonly OPEN = 1;
  static readonly CLOSED = 2;
  readyState = FakeEventSource.CONNECTING;
  onopen: ((ev: Event) => void) | null = null;
  onerror: ((ev: Event) => void) | null = null;
  constructor(readonly url: string) {
    super();
  }
  close(): void {
    this.readyState = FakeEventSource.CLOSED;
  }
}

const PROJECT_ID = 'proj-wm-1';

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

interface FixtureOpts {
  project?: Partial<Project>;
  hubCaps?: Capabilities;
  adminStatus?: { isAdmin: boolean; isSuperAdmin: boolean; permissions: string[] };
  latestMigration?: ProjectWorkspaceMigration | null;
  onResolve?: (action: string) => ProjectWorkspaceMigration;
  onReincarnate?: (scope: string) => ProjectWorkspaceMigration;
}

async function mountProjectDetail(
  opts: FixtureOpts,
  role: UserRole = 'member'
): Promise<{ el: HTMLElement; fetchMock: ReturnType<typeof vi.fn> }> {
  const fetchMock = vi.fn((url: string | URL | Request, init?: RequestInit) => {
    const path = typeof url === 'string' ? url : url instanceof URL ? url.href : url.url;
    if (path.includes('/api/v1/auth/admin-status')) {
      const isAdmin = role === 'admin';
      return Promise.resolve(
        jsonResponse(opts.adminStatus ?? { isAdmin, isSuperAdmin: isAdmin, permissions: [] })
      );
    }
    if (path.includes('/api/v1/projects?limit=1')) {
      return Promise.resolve(
        jsonResponse({ projects: [], ...(opts.hubCaps ? { _capabilities: opts.hubCaps } : {}) })
      );
    }
    if (path.includes(`/api/v1/projects/${PROJECT_ID}/workspace-migrations/latest`)) {
      if (!opts.latestMigration) {
        return Promise.resolve(jsonResponse({ error: 'not found' }, 404));
      }
      return Promise.resolve(jsonResponse({ migration: opts.latestMigration }));
    }
    if (path.includes('/resolve') && init?.method === 'POST') {
      const body = JSON.parse(typeof init.body === 'string' ? init.body : '{}') as {
        action: string;
      };
      const mig = opts.onResolve ? opts.onResolve(body.action) : opts.latestMigration!;
      return Promise.resolve(jsonResponse({ migration: mig }));
    }
    if (path.includes('/reincarnate') && init?.method === 'POST') {
      const body = JSON.parse(typeof init.body === 'string' ? init.body : '{}') as {
        scope: string;
      };
      const mig = opts.onReincarnate ? opts.onReincarnate(body.scope) : opts.latestMigration!;
      return Promise.resolve(jsonResponse({ migration: mig }, 202));
    }
    if (path.includes(`/api/v1/projects/${PROJECT_ID}/agents`)) {
      return Promise.resolve(
        jsonResponse({
          agents: [],
          totalCount: 0,
          complete: true,
          stats: { total: 0, running: 0, agents: [] },
          _capabilities: { actions: [] },
        })
      );
    }
    if (path.endsWith(`/api/v1/projects/${PROJECT_ID}`)) {
      return Promise.resolve(
        jsonResponse({
          id: PROJECT_ID,
          name: 'Shared Project',
          slug: 'shared-project',
          path: '/workspace',
          status: 'active',
          agentCount: 0,
          projectType: 'hub-managed',
          _capabilities: { actions: ['read', 'update'] },
          ...opts.project,
        })
      );
    }
    return Promise.resolve(jsonResponse({}, 404));
  });

  vi.stubGlobal('fetch', fetchMock);
  const el = document.createElement('scion-page-project-detail') as HTMLElement & {
    updateComplete: Promise<boolean>;
    pageData: PageData | null;
    projectId: string;
  };
  el.projectId = PROJECT_ID;
  el.pageData = {
    path: `/projects/${PROJECT_ID}`,
    title: 'Project',
    user: { id: 'u-1', email: 'u@example.com', name: 'U', role },
  };
  document.body.appendChild(el);
  await vi.waitFor(() => {
    expect(el.shadowRoot?.querySelector('.header-actions')).not.toBeNull();
  });
  await el.updateComplete;
  return { el, fetchMock };
}

describe('project-detail workspace migration menu and banners', () => {
  beforeAll(async () => {
    vi.stubGlobal('EventSource', FakeEventSource);
    await import('./project-detail.js');
  });

  beforeEach(() => {
    vi.stubGlobal('EventSource', FakeEventSource);
    clearAdminStatus();
    resetHubProjectCapabilitiesCache();
    resetServerFlagStateForTests();
    delete window.__SCION_FEATURES__;
  });

  afterEach(() => {
    document.body.innerHTML = '';
    clearAdminStatus();
    resetHubProjectCapabilitiesCache();
    resetServerFlagStateForTests();
    delete window.__SCION_FEATURES__;
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
  });

  it('hides the migrate menu item and skips /workspace-migrations/latest when flag is off', async () => {
    const { el, fetchMock } = await mountProjectDetail({
      hubCaps: { actions: ['create'] },
    });

    expect(el.shadowRoot?.querySelector('[data-migrate-workspace-item]')).toBeNull();
    const calledLatest = fetchMock.mock.calls.some(([u]) =>
      String(u).includes('/workspace-migrations/latest')
    );
    expect(calledLatest).toBe(false);
  });

  it('shows the migrate menu item for project.update holder even without hub project.create', async () => {
    setFeatureFlag(WORKSPACE_MIGRATION_FLAG, true);
    const { el } = await mountProjectDetail({
      hubCaps: { actions: ['read'] }, // no project.create
    });

    const item = el.shadowRoot?.querySelector('[data-migrate-workspace-item]');
    expect(item).not.toBeNull();
    expect(item?.textContent).toContain('Migrate to Git (clone per agent)');
  });

  it('turns Clone button into a dropdown with Clone Project and Migrate when both capabilities hold', async () => {
    setFeatureFlag(WORKSPACE_MIGRATION_FLAG, true);
    const { el } = await mountProjectDetail({
      hubCaps: { actions: ['create'] },
    });

    const dropdown = el.shadowRoot?.querySelector('[data-clone-actions-dropdown]');
    expect(dropdown).not.toBeNull();
    const items = Array.from(dropdown?.querySelectorAll('sl-menu-item') ?? []).map((n) =>
      n.textContent?.trim()
    );
    expect(items).toContain('Clone Project');
    expect(items.some((t) => t?.includes('Migrate to Git (clone per agent)'))).toBe(true);
  });

  it('hides the migrate menu item for clone-per-agent, linked, or read-only projects', async () => {
    setFeatureFlag(WORKSPACE_MIGRATION_FLAG, true);

    const cloneProj = await mountProjectDetail({
      project: {
        gitRemote: 'https://github.com/org/repo',
        labels: { 'scion.dev/workspace-mode': 'per-agent' },
      },
    });
    expect(cloneProj.el.shadowRoot?.querySelector('[data-migrate-workspace-item]')).toBeNull();
    cloneProj.el.remove();

    const linkedProj = await mountProjectDetail({
      project: { projectType: 'linked' },
    });
    expect(linkedProj.el.shadowRoot?.querySelector('[data-migrate-workspace-item]')).toBeNull();
    linkedProj.el.remove();

    const readOnlyProj = await mountProjectDetail({
      project: { _capabilities: { actions: ['read'] } },
    });
    expect(readOnlyProj.el.shadowRoot?.querySelector('[data-migrate-workspace-item]')).toBeNull();
  });

  it('gates needs_attention Retry/Abandon controls on hub.maintenance.execute (not hub-admin)', async () => {
    setFeatureFlag(WORKSPACE_MIGRATION_FLAG, true);
    const needsAttentionMig: ProjectWorkspaceMigration = {
      id: 'mig-99',
      projectId: PROJECT_ID,
      fromMode: 'shared-plain',
      toMode: 'clone-per-agent',
      gitRemote: 'https://github.com/org/repo',
      defaultBranch: 'main',
      preserveAs: 'orig-workspace',
      state: 'needs_attention',
      errorCode: 'rollback_failed',
      errorDetail: 'src=/ws dest=/sd/orig-workspace',
      createdAt: '2026-12-04T08:00:00Z',
      updatedAt: '2026-12-04T08:00:00Z',
    };

    // hub-admin without hub.maintenance.execute does NOT see Retry/Abandon controls
    const hubAdmin = await mountProjectDetail(
      {
        latestMigration: needsAttentionMig,
        adminStatus: { isAdmin: true, isSuperAdmin: false, permissions: [] },
      },
      'admin'
    );
    await vi.waitFor(() => {
      expect(
        hubAdmin.el.shadowRoot?.querySelector('[data-migration-needs-attention-banner]')
      ).not.toBeNull();
    });
    expect(hubAdmin.el.shadowRoot?.querySelector('[data-migration-resolve-retry]')).toBeNull();
    expect(hubAdmin.el.shadowRoot?.querySelector('[data-migration-resolve-abandon]')).toBeNull();
    hubAdmin.el.remove();
    clearAdminStatus();

    // Custom-role holder with hub.maintenance.execute sees Retry/Abandon and can call resolve
    const resolveActions: string[] = [];
    const operator = await mountProjectDetail(
      {
        latestMigration: needsAttentionMig,
        adminStatus: {
          isAdmin: false,
          isSuperAdmin: false,
          permissions: ['hub.maintenance.execute'],
        },
        onResolve: (action) => {
          resolveActions.push(action);
          return { ...needsAttentionMig, state: 'failed' };
        },
      },
      'member'
    );

    await vi.waitFor(() => {
      expect(
        operator.el.shadowRoot?.querySelector('[data-migration-resolve-abandon]')
      ).not.toBeNull();
    });
    const banner = operator.el.shadowRoot?.querySelector('[data-migration-needs-attention-banner]');
    expect(banner?.textContent).toContain('src=/ws dest=/sd/orig-workspace');

    const abandonBtn = operator.el.shadowRoot?.querySelector(
      '[data-migration-resolve-abandon]'
    ) as HTMLElement;
    abandonBtn.click();

    await vi.waitFor(() => {
      expect(resolveActions).toEqual(['abandon']);
    });
    operator.el.remove();
    clearAdminStatus();

    // Synchronous rollback completion from Resolve(retry) shows a status toast
    const toastSpy = vi.mocked(showToast);
    toastSpy.mockClear();
    const retryOp = await mountProjectDetail(
      {
        latestMigration: needsAttentionMig,
        adminStatus: {
          isAdmin: false,
          isSuperAdmin: true,
          permissions: [],
        },
        onResolve: (action) => {
          resolveActions.push(action);
          return { ...needsAttentionMig, state: 'failed' };
        },
      },
      'admin'
    );
    await vi.waitFor(() => {
      expect(retryOp.el.shadowRoot?.querySelector('[data-migration-resolve-retry]')).not.toBeNull();
    });
    (retryOp.el.shadowRoot?.querySelector('[data-migration-resolve-retry]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(resolveActions).toEqual(['abandon', 'retry']);
      expect(toastSpy).toHaveBeenCalledWith(
        'Workspace migration rolled back to the original workspace.',
        'primary'
      );
    });
  });

  it('renders stale-agents banner and calls POST .../{mid}/reincarnate', async () => {
    setFeatureFlag(WORKSPACE_MIGRATION_FLAG, true);
    const completedMig: ProjectWorkspaceMigration = {
      id: 'mig-42',
      projectId: PROJECT_ID,
      fromMode: 'shared-plain',
      toMode: 'clone-per-agent',
      gitRemote: 'https://github.com/org/repo',
      defaultBranch: 'main',
      preserveAs: 'orig-workspace',
      state: 'completed',
      staleAgentCount: 3,
      staleAgentIds: ['a-1', 'a-2', 'a-3'],
      createdAt: '2026-12-04T08:00:00Z',
      updatedAt: '2026-12-04T08:00:00Z',
      completedAt: '2026-12-04T08:01:00Z',
    };

    const scopes: string[] = [];
    const { el } = await mountProjectDetail({
      latestMigration: completedMig,
      onReincarnate: (scope) => {
        scopes.push(scope);
        return { ...completedMig, staleAgentCount: 0, staleAgentIds: [] };
      },
    });

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-migration-stale-agents-banner]')).not.toBeNull();
    });
    const banner = el.shadowRoot?.querySelector('[data-migration-stale-agents-banner]');
    expect(banner?.textContent).toContain('Reincarnate 3 agents still on the old workspace');

    const btn = el.shadowRoot?.querySelector('[data-reincarnate-stale-btn]') as HTMLElement;
    btn.click();
    await vi.waitFor(() => {
      expect(scopes).toEqual(['running']);
    });
  });

  it('renders reincarnate_requires_user banner when staleAgentCount is 0 and invokes reincarnate with saved scope', async () => {
    setFeatureFlag(WORKSPACE_MIGRATION_FLAG, true);
    const mig: ProjectWorkspaceMigration = {
      id: 'mig-77',
      projectId: PROJECT_ID,
      fromMode: 'shared-plain',
      toMode: 'clone-per-agent',
      gitRemote: 'https://github.com/org/repo',
      defaultBranch: 'main',
      preserveAs: 'orig-workspace',
      state: 'completed_with_warnings',
      reincarnateScope: 'all',
      errorCode: 'reincarnate_requires_user',
      errorDetail: 'migration committed during background recovery without a user context',
      staleAgentCount: 0,
      createdAt: '2026-12-07T08:00:00Z',
      updatedAt: '2026-12-07T08:01:00Z',
      completedAt: '2026-12-07T08:01:00Z',
    };

    const scopes: string[] = [];
    const { el } = await mountProjectDetail({
      latestMigration: mig,
      onReincarnate: (scope) => {
        scopes.push(scope);
        return { ...mig, state: 'completed', errorCode: undefined, errorDetail: undefined };
      },
    });

    await vi.waitFor(() => {
      expect(
        el.shadowRoot?.querySelector('[data-migration-reincarnate-requires-user-banner]')
      ).not.toBeNull();
    });
    const banner = el.shadowRoot?.querySelector(
      '[data-migration-reincarnate-requires-user-banner]'
    );
    expect(banner?.textContent).toContain('background recovery without a user context');

    const btn = el.shadowRoot?.querySelector('[data-reincarnate-requires-user-btn]') as HTMLElement;
    btn.click();
    await vi.waitFor(() => {
      expect(scopes).toEqual(['all']);
    });
  });

  it('prioritizes reincarnate_requires_user banner over stale-agents banner when staleAgentCount > 0 and preserves scope all', async () => {
    setFeatureFlag(WORKSPACE_MIGRATION_FLAG, true);
    const mig: ProjectWorkspaceMigration = {
      id: 'mig-78',
      projectId: PROJECT_ID,
      fromMode: 'shared-plain',
      toMode: 'clone-per-agent',
      gitRemote: 'https://github.com/org/repo',
      defaultBranch: 'main',
      preserveAs: 'orig-workspace',
      state: 'completed_with_warnings',
      reincarnateScope: 'all',
      errorCode: 'reincarnate_requires_user',
      errorDetail: 'migration committed during background recovery without a user context',
      staleAgentCount: 2,
      staleAgentIds: ['a-1', 'a-2'],
      createdAt: '2026-12-07T08:00:00Z',
      updatedAt: '2026-12-07T08:01:00Z',
      completedAt: '2026-12-07T08:01:00Z',
    };

    const scopes: string[] = [];
    const { el } = await mountProjectDetail({
      latestMigration: mig,
      onReincarnate: (scope) => {
        scopes.push(scope);
        return {
          ...mig,
          state: 'completed',
          staleAgentCount: 0,
          errorCode: undefined,
          errorDetail: undefined,
        };
      },
    });

    await vi.waitFor(() => {
      expect(
        el.shadowRoot?.querySelector('[data-migration-reincarnate-requires-user-banner]')
      ).not.toBeNull();
    });
    expect(el.shadowRoot?.querySelector('[data-migration-stale-agents-banner]')).toBeNull();
    const banner = el.shadowRoot?.querySelector(
      '[data-migration-reincarnate-requires-user-banner]'
    );
    expect(banner?.textContent).toContain('2 running agents still on the old workspace');
    expect(banner?.textContent).toContain('background recovery without a user context');

    const btn = el.shadowRoot?.querySelector('[data-reincarnate-requires-user-btn]') as HTMLElement;
    btn.click();
    await vi.waitFor(() => {
      expect(scopes).toEqual(['all']);
    });
  });

  it('renders fallback warning banner for completed_with_warnings (reincarnation_failed) when staleAgentCount is 0', async () => {
    setFeatureFlag(WORKSPACE_MIGRATION_FLAG, true);
    const mig: ProjectWorkspaceMigration = {
      id: 'mig-79',
      projectId: PROJECT_ID,
      fromMode: 'shared-plain',
      toMode: 'clone-per-agent',
      gitRemote: 'https://github.com/org/repo',
      defaultBranch: 'main',
      preserveAs: 'orig-workspace',
      state: 'completed_with_warnings',
      reincarnateScope: 'all',
      errorCode: 'reincarnation_failed',
      errorDetail: '1 agent failed to reincarnate',
      staleAgentCount: 0,
      reincarnations: [{ agentId: 'ag-stopped', outcome: 'failed', detail: 'broker error' }],
      createdAt: '2026-12-07T08:00:00Z',
      updatedAt: '2026-12-07T08:01:00Z',
      completedAt: '2026-12-07T08:01:00Z',
    };

    const scopes: string[] = [];
    const { el } = await mountProjectDetail({
      latestMigration: mig,
      onReincarnate: (scope) => {
        scopes.push(scope);
        return { ...mig, state: 'completed', errorCode: undefined, errorDetail: undefined };
      },
    });

    await vi.waitFor(() => {
      expect(
        el.shadowRoot?.querySelector('[data-migration-completed-with-warnings-banner]')
      ).not.toBeNull();
    });
    const banner = el.shadowRoot?.querySelector('[data-migration-completed-with-warnings-banner]');
    expect(banner?.textContent).toContain('1 agent failed to reincarnate');
    expect(el.shadowRoot?.querySelector('[data-migration-view-warnings-btn]')).not.toBeNull();

    const retryBtn = el.shadowRoot?.querySelector(
      '[data-migration-retry-warnings-btn]'
    ) as HTMLElement;
    retryBtn.click();
    await vi.waitFor(() => {
      expect(scopes).toEqual(['all']);
    });
  });
});
