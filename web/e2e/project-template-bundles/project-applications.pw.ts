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

import { test, expect, type Page } from '@playwright/test';

const PROJECT_ID = 'proj-p84-1';

const BASE_BINDING = {
  id: 'bind-p84-1',
  projectId: PROJECT_ID,
  sourceKind: 'scm',
  sourceUrl: 'https://github.com/acme/scion-code-review',
  ref: 'main',
  commit: 'a1b2c3d4e5f60001',
  digest: 'sha256:8f41c09e2a1b0000000000000000000000000000000000000000000000000001',
  name: 'Code Review Suite',
  version: 'v1.3.0',
  mountName: 'code-review',
  pathOnPath: true,
  applyState: 'ok',
  revision: 4,
  history: [
    {
      digest: 'sha256:5b10e42a99990000000000000000000000000000000000000000000000000002',
      commit: '9d8e7f601234',
      ref: 'main',
      version: 'v1.2.0',
      at: '2026-12-08T10:00:00Z',
      by: 'alice@acme.dev',
    },
  ],
  createdAt: '2026-12-01T10:00:00Z',
  updatedAt: '2026-12-10T10:00:00Z',
};

const UPGRADE_PLAN_RESPONSE = {
  dryRun: true,
  snapshotDigest: 'sha256:3c92b71f00000000000000000000000000000000000000000000000000000003',
  sourceCommit: 'e4f5g6h78901',
  plan: {
    from: { digest: BASE_BINDING.digest, commit: BASE_BINDING.commit, version: 'v1.3.0' },
    to: {
      digest: 'sha256:3c92b71f00000000000000000000000000000000000000000000000000000003',
      commit: 'e4f5g6h78901',
      version: 'v1.4.0',
    },
    items: [
      { kind: 'skill', slug: 'security-audit', op: 'add' },
      { kind: 'template', slug: 'reviewer', op: 'update' },
      { kind: 'template', slug: 'legacy-linter', op: 'remove' },
    ],
    settings: [
      {
        key: 'defaultModel',
        oldDefault: 'sonnet-4',
        newDefault: 'opus-4',
        current: 'sonnet-4',
        outcome: 'follow',
        effective: 'opus-4',
      },
      {
        key: 'defaultMaxTurns',
        oldDefault: '50',
        newDefault: '75',
        current: '120',
        outcome: 'keep-override',
        effective: '120',
      },
    ],
    newRequirements: [
      { kind: 'secret', key: 'SEMGREP_API_TOKEN', description: 'Required Semgrep token' },
    ],
    executableChanges: [
      {
        kind: 'bin',
        target: 'bin/review-cli',
        op: 'update',
        summary: 'Updated review-cli binary',
        hasBinary: true,
      },
    ],
    affectedAgents: ['reviewer-1', 'coder-2'],
  },
};

const ROLLBACK_PLAN_RESPONSE = {
  dryRun: true,
  snapshotDigest: BASE_BINDING.history[0].digest,
  sourceCommit: BASE_BINDING.history[0].commit,
  plan: {
    from: { digest: BASE_BINDING.digest, commit: BASE_BINDING.commit, version: 'v1.3.0' },
    to: {
      digest: BASE_BINDING.history[0].digest,
      commit: BASE_BINDING.history[0].commit,
      version: 'v1.2.0',
    },
    items: [{ kind: 'template', slug: 'reviewer', op: 'update' }],
    executableChanges: [
      {
        kind: 'bin',
        target: 'bin/review-cli',
        op: 'update',
        summary: 'Restores v1.2.0 binary',
        hasBinary: true,
      },
    ],
    affectedAgents: ['reviewer-1'],
  },
};

async function stubCommonDetailRoutes(
  page: Page,
  bindingState: { current: typeof BASE_BINDING | null; latestCommit?: string },
  extraHandler?: (
    path: string,
    method: string,
    body: Record<string, unknown> | null
  ) => { status?: number; json: unknown } | null
): Promise<void> {
  await page.route('**/events**', async (route) => {
    await route.fulfill({ status: 200, contentType: 'text/event-stream', body: ': ok\n\n' });
  });
  await page.route('**/api/v1/**', async (route) => {
    const url = new URL(route.request().url());
    const path = url.pathname;
    const method = route.request().method();
    let body: Record<string, unknown> | null = null;
    if (method === 'POST' || method === 'PUT' || method === 'PATCH') {
      try {
        body = route.request().postDataJSON() as Record<string, unknown>;
      } catch {
        body = null;
      }
    }

    if (extraHandler) {
      const handled = extraHandler(path, method, body);
      if (handled) {
        await route.fulfill({ status: handled.status ?? 200, json: handled.json });
        return;
      }
    }

    if (path === '/api/v1/auth/admin-status') {
      await route.fulfill({ json: { isAdmin: false, permissions: [] } });
      return;
    }
    if (path === '/api/v1/projects' && method === 'GET') {
      await route.fulfill({
        json: { projects: [], _capabilities: { actions: ['create', 'read'] } },
      });
      return;
    }
    if (path === `/api/v1/projects/${PROJECT_ID}` && method === 'GET') {
      await route.fulfill({
        json: {
          id: PROJECT_ID,
          name: 'Acme Code Review',
          slug: 'acme-code-review',
          gitRemote: 'https://github.com/acme/web-app.git',
          labels: { 'scion.dev/workspace-mode': 'per-agent' },
          annotations: {},
          createdAt: '2026-12-10T00:00:00Z',
          _capabilities: { actions: ['read', 'update', 'delete'] },
        },
      });
      return;
    }
    if (path === `/api/v1/projects/${PROJECT_ID}/app` && method === 'GET') {
      await route.fulfill({
        json: {
          binding: bindingState.current,
          latest:
            bindingState.current && bindingState.latestCommit
              ? { commit: bindingState.latestCommit, checkedAt: '2026-12-13T19:00:00Z' }
              : undefined,
        },
      });
      return;
    }
    if (path === `/api/v1/projects/${PROJECT_ID}/import-checklist`) {
      await route.fulfill({ json: { checklist: [] } });
      return;
    }
    if (path.endsWith('/agents')) {
      await route.fulfill({ json: { agents: [] } });
      return;
    }
    await route.fulfill({ json: {} });
  });
}

test.describe('P8.4 Application Web Surfaces', () => {
  test('Project Detail shows Application Binding Card, Update-available badge, and Upgrade diff dialog with executable ack', async ({
    page,
  }) => {
    const bindingState = { current: { ...BASE_BINDING }, latestCommit: 'e4f5g6h78901' };
    const upgradeBodies: Array<Record<string, unknown>> = [];

    await stubCommonDetailRoutes(page, bindingState, (path, method, body) => {
      if (path === `/api/v1/projects/${PROJECT_ID}/app/upgrade` && method === 'POST' && body) {
        upgradeBodies.push(body);
        if (!body.dryRun) {
          bindingState.current = {
            ...BASE_BINDING,
            version: 'v1.4.0',
            commit: 'e4f5g6h78901',
            digest: UPGRADE_PLAN_RESPONSE.snapshotDigest,
            revision: 5,
          };
        }
        return {
          json: {
            ...UPGRADE_PLAN_RESPONSE,
            dryRun: Boolean(body.dryRun),
            binding: bindingState.current,
          },
        };
      }
      return null;
    });

    await page.goto(
      `/e2e/project-template-bundles/fixture.html?page=detail&projectId=${PROJECT_ID}&appFlag=on`,
      {
        waitUntil: 'domcontentloaded',
      }
    );

    const card = page.locator('[data-app-binding-card]');
    await expect(card).toBeVisible();
    await expect(page.locator('[data-app-name]')).toContainText('Code Review Suite');
    await expect(page.locator('[data-update-available-badge]')).toContainText('Update available');
    await expect(page.locator('[data-app-apply-state]')).toContainText('apply_state: ok');

    // Open Upgrade diff dialog
    await page.locator('[data-app-upgrade-btn]').click();
    await expect(page.locator('[data-affected-agents-notice]')).toContainText('2 agents affected');
    await expect(page.locator('[data-plan-settings-merge]')).toContainText('keep-override (120)');
    await expect(page.locator('[data-plan-new-requirements]')).toContainText('SEMGREP_API_TOKEN');
    await expect(page.locator('[data-executable-changes-section]')).toContainText('bin/review-cli');

    // Apply Upgrade is blocked until executable-change checkbox is checked
    const confirmBtn = page.locator('[data-confirm-app-diff-btn]');
    await expect(confirmBtn).toHaveAttribute('disabled', '');
    await page.locator('[data-exec-ack-checkbox]').click();
    await expect(confirmBtn).not.toHaveAttribute('disabled', '');

    await confirmBtn.click();
    await expect(page.locator('[data-app-version]')).toContainText('v1.4.0');
    await expect(page.locator('[data-update-available-badge]')).toHaveCount(0);

    expect(upgradeBodies.length).toBe(2);
    expect(upgradeBodies[1]).toMatchObject({
      dryRun: false,
      expectedRevision: 4,
      expectedDigest: UPGRADE_PLAN_RESPONSE.snapshotDigest,
      acknowledgeExecutableContent: true,
    });
  });

  test('Rollback dialog previews retained snapshot and Detach removes binding', async ({
    page,
  }) => {
    const bindingState: { current: typeof BASE_BINDING | null; latestCommit?: string } = {
      current: { ...BASE_BINDING },
      latestCommit: BASE_BINDING.commit,
    };
    const rollbackBodies: Array<Record<string, unknown>> = [];
    const detachBodies: Array<Record<string, unknown>> = [];

    await stubCommonDetailRoutes(page, bindingState, (path, method, body) => {
      if (path === `/api/v1/projects/${PROJECT_ID}/app/rollback` && method === 'POST' && body) {
        rollbackBodies.push(body);
        if (!body.dryRun && bindingState.current) {
          bindingState.current = {
            ...bindingState.current,
            version: 'v1.2.0',
            commit: BASE_BINDING.history[0].commit,
            digest: BASE_BINDING.history[0].digest,
            revision: 5,
          };
        }
        return {
          json: {
            ...ROLLBACK_PLAN_RESPONSE,
            dryRun: Boolean(body.dryRun),
            binding: bindingState.current,
          },
        };
      }
      if (path === `/api/v1/projects/${PROJECT_ID}/app/detach` && method === 'POST' && body) {
        detachBodies.push(body);
        bindingState.current = null;
        return { json: { detached: true, projectId: PROJECT_ID } };
      }
      return null;
    });

    await page.goto(
      `/e2e/project-template-bundles/fixture.html?page=detail&projectId=${PROJECT_ID}&appFlag=on`,
      {
        waitUntil: 'domcontentloaded',
      }
    );

    await expect(page.locator('[data-app-binding-card]')).toBeVisible();
    await page.locator('[data-app-rollback-btn]').click();
    await expect(page.locator('[data-executable-changes-section]')).toBeVisible();
    await page.locator('[data-exec-ack-checkbox]').click();
    await page.locator('[data-confirm-app-diff-btn]').click();

    await expect(page.locator('[data-app-version]')).toContainText('v1.2.0');
    expect(rollbackBodies[1]).toMatchObject({
      dryRun: false,
      toDigest: BASE_BINDING.history[0].digest,
      expectedRevision: 4,
      acknowledgeExecutableContent: true,
    });

    // Now Detach
    await page.locator('[data-app-detach-btn]').click();
    await expect(page.locator('[data-confirm-detach-btn]')).toBeVisible();
    await page.locator('[data-confirm-detach-btn]').click();
    await expect(page.locator('[data-app-binding-card]')).toHaveCount(0);
    expect(detachBodies[0]).toEqual({ expectedRevision: 5 });
  });

  test('New Project Start-from "From application (git)" previews and installs with application.bind=true', async ({
    page,
  }) => {
    const importBodies: Array<Record<string, unknown>> = [];
    await page.route('**/events**', async (route) => {
      await route.fulfill({ status: 200, contentType: 'text/event-stream', body: ': ok\n\n' });
    });
    await page.route('**/api/v1/**', async (route) => {
      const url = new URL(route.request().url());
      const path = url.pathname;
      const method = route.request().method();

      if (path === '/api/v1/projects' && method === 'GET') {
        await route.fulfill({
          json: { projects: [], _capabilities: { actions: ['create', 'read'] } },
        });
        return;
      }
      if (path === '/api/v1/system/status') {
        await route.fulfill({ json: { complete: true, workstation: false } });
        return;
      }
      if (path === '/api/v1/projects/import' && method === 'POST') {
        const body = route.request().postDataJSON() as Record<string, unknown>;
        importBodies.push(body);
        if (body.dryRun) {
          await route.fulfill({
            json: {
              digest: 'sha256:8f41c09e2a1b0000000000000000000000000000000000000000000000000001',
              snapshotDigest:
                'sha256:8f41c09e2a1b0000000000000000000000000000000000000000000000000001',
              sourceCommit: 'a1b2c3d4e5f6',
              name: 'Code Review Suite',
              slug: 'code-review-suite',
              manifest: {
                apiVersion: 'scion.dev/v1alpha2',
                name: 'code-review',
                displayName: 'Code Review Suite',
                version: 'v1.3.0',
                templateCount: 1,
              },
              application: {
                mountName: 'code-review',
                pathOnPath: true,
                binFiles: ['bin/review-cli'],
                hasBinaries: true,
                fileCount: 5,
                totalBytes: 20480,
              },
              items: [
                { id: 'template/reviewer', kind: 'template', slug: 'reviewer', mode: 'full' },
              ],
              acknowledgements: [
                {
                  itemId: 'pre-start-hook/setup',
                  kind: 'pre_start_hook',
                  title: 'Pre-start hook: setup',
                  script: '#!/usr/bin/env bash\nreview-cli --check-env\n',
                  sha256: '4d19c8a21b0f',
                },
              ],
            },
          });
        } else {
          await route.fulfill({
            status: 201,
            json: {
              project: {
                id: 'proj-created-app',
                name: 'Code Review Suite',
                slug: 'code-review-suite',
              },
              digest: 'sha256:8f41c09e2a1b0000000000000000000000000000000000000000000000000001',
            },
          });
        }
        return;
      }
      await route.fulfill({ json: {} });
    });

    await page.goto('/e2e/project-template-bundles/fixture.html?page=create&appFlag=on', {
      waitUntil: 'domcontentloaded',
    });

    const startFrom = page.locator('#startFrom');
    await startFrom.click();
    await page.locator('[data-start-from-application-git]').click();

    await expect(page.locator('[data-app-source-panel]')).toBeVisible();
    await page
      .locator('[data-app-repo-url] input')
      .fill('https://github.com/acme/scion-code-review');
    await page.locator('[data-app-source-ref] input').fill('v1.3.0');
    await page.locator('[data-app-fetch-preview-btn]').click();

    await expect(page.locator('[data-app-resolved-commit]')).toContainText('a1b2c3d');
    await expect(page.locator('[data-app-snapshot-summary]')).toContainText(
      '/scion-volumes/code-review'
    );

    const submitBtn = page.locator('[data-create-project-submit]');
    await expect(submitBtn).toHaveAttribute('disabled', '');

    await page.locator('[data-ack-executable-checkbox]').click();
    await expect(submitBtn).not.toHaveAttribute('disabled', '');
    await submitBtn.click();

    await expect.poll(() => importBodies.length).toBe(2);
    expect(importBodies[0]).toMatchObject({
      dryRun: true,
      sourceUrl: 'https://github.com/acme/scion-code-review/tree/v1.3.0',
      application: { bind: true },
    });
    expect(importBodies[1]).toMatchObject({
      dryRun: false,
      sourceUrl: 'https://github.com/acme/scion-code-review/tree/v1.3.0',
      expectedSourceCommit: 'a1b2c3d4e5f6',
      acknowledgeExecutableContent: true,
      application: { bind: true },
    });
  });
});
