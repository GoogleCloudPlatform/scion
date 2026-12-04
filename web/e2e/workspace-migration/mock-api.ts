// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

import type { Page, Route } from '@playwright/test';

export const PROJECT_ID = 'proj-wm-e2e';

export interface MockState {
  migrated: boolean;
  dryRunCount: number;
  startCount: number;
  pollCount: number;
}

function json(route: Route, body: unknown, status = 200) {
  return route.fulfill({
    status,
    contentType: 'application/json',
    body: JSON.stringify(body),
  });
}

export async function installApiMocks(page: Page): Promise<MockState> {
  const state: MockState = {
    migrated: false,
    dryRunCount: 0,
    startCount: 0,
    pollCount: 0,
  };

  await page.route('**/events*', (route) =>
    route.fulfill({ status: 200, contentType: 'text/event-stream', body: '' })
  );

  await page.route('**/api/v1/**', (route) => {
    const req = route.request();
    const url = new URL(req.url());
    const { pathname } = url;

    if (pathname === '/api/v1/auth/admin-status') {
      return json(route, { isAdmin: false, isSuperAdmin: false, permissions: [] });
    }

    if (pathname === '/api/v1/projects' && url.searchParams.get('limit') === '1') {
      return json(route, { projects: [], _capabilities: { actions: ['create'] } });
    }

    if (pathname === `/api/v1/projects/${PROJECT_ID}`) {
      if (state.migrated) {
        return json(route, {
          id: PROJECT_ID,
          name: 'Shared Demo',
          slug: 'shared-demo',
          path: '/workspace',
          status: 'active',
          projectType: 'hub-managed',
          gitRemote: 'https://github.com/org/demo-repo',
          labels: {
            'scion.dev/workspace-mode': 'per-agent',
            'scion.dev/default-branch': 'main',
          },
          sharedDirs: [{ name: 'orig-workspace', readOnly: false }],
          agentCount: 1,
          _capabilities: { actions: ['read', 'update'] },
        });
      }
      return json(route, {
        id: PROJECT_ID,
        name: 'Shared Demo',
        slug: 'shared-demo',
        path: '/workspace',
        status: 'active',
        projectType: 'hub-managed',
        agentCount: 1,
        _capabilities: { actions: ['read', 'update'] },
      });
    }

    if (pathname === `/api/v1/projects/${PROJECT_ID}/agents`) {
      return json(route, {
        agents: [
          {
            id: 'agent-1',
            name: 'worker-1',
            slug: 'worker-1',
            phase: 'running',
            status: 'running',
          },
        ],
        totalCount: 1,
        complete: true,
        stats: { total: 1, running: 1, agents: [['agent-1', 'running']] },
        _capabilities: { actions: [] },
      });
    }

    if (
      pathname === `/api/v1/projects/${PROJECT_ID}/workspace-migrations` &&
      req.method() === 'POST'
    ) {
      const body = JSON.parse(req.postData() ?? '{}') as {
        dryRun?: boolean;
        gitRemote?: string;
        reincarnate?: string;
      };
      if (body.dryRun) {
        state.dryRunCount++;
        return json(route, {
          migration: {
            id: '',
            projectId: PROJECT_ID,
            fromMode: 'shared-plain',
            toMode: 'clone-per-agent',
            gitRemote: body.gitRemote ?? 'https://github.com/org/demo-repo',
            defaultBranch: 'main',
            preserveAs: 'orig-workspace',
            state: 'dry_run',
            createdAt: '2026-12-04T08:00:00Z',
            updatedAt: '2026-12-04T08:00:00Z',
          },
          preflight: [
            { check: 'linked_project', status: 'ok' },
            { check: 'not_shared_workspace', status: 'ok' },
            { check: 'remote_invalid', status: 'ok' },
            { check: 'remote_unreachable', status: 'ok' },
            { check: 'branch_missing', status: 'ok' },
            { check: 'migration_active', status: 'ok' },
            { check: 'storage_migration_running', status: 'ok' },
            { check: 'agents_transitioning', status: 'ok' },
            { check: 'running_unsupported_runtime', status: 'ok' },
            { check: 'preserve_dir_conflict', status: 'ok' },
            { check: 'source_missing', status: 'ok' },
            { check: 'cross_filesystem', status: 'ok' },
            {
              check: 'running_agents',
              status: 'warn',
              detail: '1 running agent will keep the old workspace until restarted or reincarnated',
              agents: ['worker-1'],
            },
            {
              check: 'local_backend_single_broker',
              status: 'warn',
              detail: 'orig-workspace exists only on the local hub host',
            },
          ],
        });
      }
      state.startCount++;
      return json(
        route,
        {
          migration: {
            id: 'mig-e2e-1',
            projectId: PROJECT_ID,
            fromMode: 'shared-plain',
            toMode: 'clone-per-agent',
            gitRemote: body.gitRemote ?? 'https://github.com/org/demo-repo',
            defaultBranch: 'main',
            preserveAs: 'orig-workspace',
            state: 'claimed',
            step: 'claimed',
            reincarnateScope: body.reincarnate ?? 'running',
            createdAt: '2026-12-04T08:00:00Z',
            updatedAt: '2026-12-04T08:00:00Z',
          },
        },
        202
      );
    }

    if (pathname === `/api/v1/projects/${PROJECT_ID}/workspace-migrations/latest`) {
      if (state.startCount === 0) {
        return json(route, { error: 'not found' }, 404);
      }
      state.pollCount++;
      if (state.pollCount === 1) {
        return json(route, {
          migration: {
            id: 'mig-e2e-1',
            projectId: PROJECT_ID,
            fromMode: 'shared-plain',
            toMode: 'clone-per-agent',
            gitRemote: 'https://github.com/org/demo-repo',
            defaultBranch: 'main',
            preserveAs: 'orig-workspace',
            state: 'moving',
            step: 'moving',
            reincarnateScope: 'running',
            createdAt: '2026-12-04T08:00:00Z',
            updatedAt: '2026-12-04T08:00:01Z',
          },
        });
      }
      state.migrated = true;
      return json(route, {
        migration: {
          id: 'mig-e2e-1',
          projectId: PROJECT_ID,
          fromMode: 'shared-plain',
          toMode: 'clone-per-agent',
          gitRemote: 'https://github.com/org/demo-repo',
          defaultBranch: 'main',
          preserveAs: 'orig-workspace',
          state: 'completed',
          step: 'completed',
          reincarnateScope: 'running',
          reincarnations: [{ agentId: 'agent-1', outcome: 'completed' }],
          staleAgentCount: 0,
          createdAt: '2026-12-04T08:00:00Z',
          updatedAt: '2026-12-04T08:00:02Z',
          completedAt: '2026-12-04T08:00:02Z',
        },
      });
    }

    return json(route, {}, 404);
  });

  return state;
}
