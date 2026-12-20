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

import { test, expect, type Page, type Route } from '@playwright/test';

const PROJECT_ID = 'proj-p5-1';
const BUNDLE_DIGEST = 'sha256:3fa19c08e4b29999888877776666555544443333222211110000aaaa';
const REMOTE_SOURCE_URL = 'https://github.com/example/templates/tree/main/web-dev-team';
const REMOTE_SOURCE_COMMIT = '4b825dc642cb6eb9a060e54bf8d69288fbee4904';

function parseImportRequest(route: Route): Record<string, unknown> {
  const ct = route.request().headers()['content-type'] || '';
  const raw = route.request().postData() || '';
  if (ct.includes('application/json')) {
    return raw ? (JSON.parse(raw) as Record<string, unknown>) : {};
  }
  const jsonMatch = /name="request"\r?\n\r?\n([^\r\n]+)/.exec(raw);
  return jsonMatch?.[1] ? (JSON.parse(jsonMatch[1]) as Record<string, unknown>) : {};
}

interface DetailMockOptions {
  isAdmin?: boolean;
  hubCreate?: boolean;
  imported?: boolean;
  checklistItems?: Array<{
    kind: string;
    key: string;
    secretType?: string;
    target?: string;
    description?: string;
  }>;
  onExport?: (body: Record<string, unknown>) => void;
}

async function installDetailMocks(page: Page, opts: DetailMockOptions = {}): Promise<void> {
  const {
    isAdmin = false,
    hubCreate = true,
    imported = false,
    checklistItems = [],
    onExport,
  } = opts;

  await page.route('**/events**', async (route) => {
    await route.fulfill({
      status: 200,
      contentType: 'text/event-stream',
      body: ': ok\n\n',
    });
  });

  await page.route('**/api/v1/**', async (route: Route) => {
    const url = new URL(route.request().url());
    const path = url.pathname;
    const method = route.request().method();

    if (path === '/api/v1/auth/admin-status') {
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({ isAdmin, permissions: isAdmin ? ['*'] : [] }),
      });
      return;
    }

    if (path === '/api/v1/projects' && method === 'GET') {
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          projects: [],
          _capabilities: { actions: hubCreate ? ['create', 'read'] : ['read'] },
        }),
      });
      return;
    }

    if (path === `/api/v1/projects/${PROJECT_ID}` && method === 'GET') {
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          id: PROJECT_ID,
          name: 'Web Dev Team',
          slug: 'web-dev-team',
          gitRemote: 'https://github.com/example/web-dev-team.git',
          labels: { 'scion.dev/workspace-mode': 'per-agent' },
          annotations: imported
            ? {
                'scion.io/bundle-name': 'Web Dev Team',
                'scion.io/bundle-version': '1.2.0',
                'scion.io/bundle-digest': BUNDLE_DIGEST,
                'scion.io/bundle-requirements': '{"requiredSecrets":[{"key":"OPENAI_API_KEY"}]}',
              }
            : {},
          _capabilities: { actions: ['read', 'update', 'delete'] },
        }),
      });
      return;
    }

    if (path === `/api/v1/projects/${PROJECT_ID}/export-inventory` && method === 'GET') {
      const excluded = url.searchParams.getAll('exclude');
      const coderExcluded = excluded.includes('template/coder');
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          metadataDefaults: {
            name: 'web-dev-team',
            displayName: 'Web Dev Team',
            description: 'Designer + coder + QA agents',
          },
          requirements: {
            minScionVersion: 'v0.42.0',
            globalHarnessConfigs: ['claude'],
            profiles: ['vertex'],
          },
          warnings: coderExcluded
            ? [
                'Unchecking template/coder clears setting/defaultTemplate from the exported manifest.',
              ]
            : [],
          items: [
            {
              id: 'template/coder',
              kind: 'template',
              slug: 'coder',
              description: 'Full-stack coding agent',
              mode: 'full',
              defaultSelected: true,
              selected: !coderExcluded,
              fileCount: 4,
            },
            {
              id: 'template/reviewer',
              kind: 'template',
              slug: 'reviewer',
              description: 'Code review agent',
              mode: 'full',
              defaultSelected: true,
              selected: true,
              fileCount: 3,
            },
            {
              id: 'setting/defaultTemplate',
              kind: 'setting',
              slug: 'defaultTemplate',
              mode: 'full',
              defaultSelected: true,
              selected: true,
              dependsOn: ['template/coder'],
            },
            {
              id: 'secret/OPENAI_API_KEY',
              kind: 'secret',
              slug: 'OPENAI_API_KEY',
              description: 'environment',
              mode: 'declaration',
              defaultSelected: true,
              selected: true,
            },
            {
              id: 'gcp-sa/sa-hub',
              kind: 'gcp-sa',
              slug: 'GCP Service Accounts',
              mode: 'excluded',
              defaultSelected: false,
              selected: false,
              reason: 'GCP service accounts are specific to this Hub',
            },
          ],
        }),
      });
      return;
    }

    if (path === `/api/v1/projects/${PROJECT_ID}/export` && method === 'POST') {
      const body = JSON.parse(route.request().postData() || '{}') as Record<string, unknown>;
      onExport?.(body);
      if (body.manifestOnly) {
        await route.fulfill({
          status: 200,
          contentType: 'application/yaml',
          headers: { 'X-Scion-Bundle-Digest': BUNDLE_DIGEST },
          body: 'apiVersion: scion.dev/v1alpha1\nkind: ProjectTemplateBundle\nmetadata:\n  name: web-dev-team\n',
        });
        return;
      }
      await route.fulfill({
        status: 200,
        contentType: 'application/gzip',
        headers: {
          'X-Scion-Bundle-Digest': BUNDLE_DIGEST,
          'Content-Disposition': 'attachment; filename="web-dev-team-1.0.0.scion-project.tgz"',
        },
        body: Buffer.from([0x1f, 0x8b, 0x08, 0x00]),
      });
      return;
    }

    if (path === `/api/v1/projects/${PROJECT_ID}/import-checklist` && method === 'GET') {
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({ checklist: checklistItems }),
      });
      return;
    }

    // Default benign responses for background project-detail calls
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({ agents: [], providers: [], items: [], count: 0 }),
    });
  });
}

async function installCreateMocks(
  page: Page,
  onRealImport?: (req: Record<string, unknown>) => void,
  onDryRun?: (req: Record<string, unknown>) => void
): Promise<void> {
  await page.route('**/events**', async (route) => {
    await route.fulfill({ status: 200, contentType: 'text/event-stream', body: ': ok\n\n' });
  });

  await page.route('**/api/v1/**', async (route: Route) => {
    const url = new URL(route.request().url());
    const path = url.pathname;
    const method = route.request().method();

    if (path === '/api/v1/projects' && method === 'GET') {
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          projects: [],
          _capabilities: { actions: ['create', 'read'] },
        }),
      });
      return;
    }

    if (path === '/api/v1/projects/import' && method === 'POST') {
      const parsed = parseImportRequest(route);
      const sourceUrl = typeof parsed.sourceUrl === 'string' ? parsed.sourceUrl : '';

      if (sourceUrl.includes('disallowed.example.com')) {
        await route.fulfill({
          status: 400,
          contentType: 'application/json',
          body: JSON.stringify({
            error: {
              code: 'invalid_request',
              message: 'import source host "disallowed.example.com" is not allowed by Hub policy',
            },
          }),
        });
        return;
      }

      if (parsed.dryRun) {
        onDryRun?.(parsed);
        // Mirror pkg/hub/projecttransfer/planner.go faithfully:
        // - reject unknown IDs in selection.exclude with 422
        // - omit excluded items from plan.items and plan.conflicts
        // - rewrite renamed item IDs and omit resolved conflicts when resolutions are sent
        const baseItems = [
          { id: 'template/default', kind: 'template', slug: 'default', mode: 'full' },
          { id: 'harness-config/claude', kind: 'harness-config', slug: 'claude', mode: 'full' },
          { id: 'hook/setup', kind: 'hook', slug: 'setup', mode: 'full' },
        ];
        const baseConflicts = [
          {
            itemId: 'template/default',
            kind: 'template',
            slug: 'default',
            reason: 'Shadows existing global template "default"',
          },
          {
            itemId: 'harness-config/claude',
            kind: 'harness-config',
            slug: 'claude',
            reason: 'Shadows existing global harness config "claude"',
          },
        ];
        const knownIds = new Set(baseItems.map((i) => i.id));
        const selection = parsed.selection as { exclude?: string[] } | undefined;
        const excluded = new Set(selection?.exclude ?? []);
        for (const id of excluded) {
          if (!knownIds.has(id)) {
            await route.fulfill({
              status: 422,
              contentType: 'application/json',
              body: JSON.stringify({ error: `selection references unknown item ${id}` }),
            });
            return;
          }
        }
        const resolutions = (parsed.resolutions as Record<string, string> | undefined) ?? {};
        const filteredItems = baseItems
          .filter((i) => !excluded.has(i.id) && resolutions[i.id] !== 'skip')
          .map((i) => {
            const res = resolutions[i.id];
            if (res?.startsWith('rename:')) {
              const newSlug = res.slice('rename:'.length);
              return { ...i, slug: newSlug, id: `${i.kind}/${newSlug}` };
            }
            return i;
          });
        const filteredConflicts = baseConflicts.filter(
          (c) => !excluded.has(c.itemId) && !resolutions[c.itemId]
        );

        await route.fulfill({
          status: 200,
          contentType: 'application/json',
          body: JSON.stringify({
            digest: BUNDLE_DIGEST,
            ...(sourceUrl ? { sourceCommit: REMOTE_SOURCE_COMMIT } : {}),
            name: 'Web Dev Team',
            slug: 'web-dev-team',
            manifest: {
              apiVersion: 'scion.dev/v1alpha1',
              name: 'web-dev-team',
              displayName: 'Web Dev Team',
              version: '1.2.0',
              authors: [{ name: 'Jane Doe' }],
              license: 'Apache-2.0',
              tags: ['web', 'frontend'],
              templateCount: 2,
              hasPreStartHook: true,
            },
            readme: '# Web Dev Team\n\nSafe text.<script>window.__xss=1</script>',
            project: {
              workspace: {
                mode: 'git',
                gitRemote: 'https://github.com/example/app.git',
                defaultBranch: 'main',
              },
            },
            items: filteredItems,
            conflicts: filteredConflicts,
            acknowledgements: excluded.has('hook/setup')
              ? [
                  {
                    itemId: 'template/default',
                    kind: 'mcp_servers',
                    title: 'MCP servers in template/default',
                    description: 'github-mcp',
                  },
                ]
              : [
                  {
                    itemId: 'hook/setup',
                    kind: 'pre_start_hook',
                    title: 'hooks/pre-start/setup.sh',
                    script: '#!/usr/bin/env bash\nnpm ci --prefer-offline',
                    sha256: 'sha256:9d4a2b71c0ef123456',
                  },
                  {
                    itemId: 'template/default',
                    kind: 'mcp_servers',
                    title: 'MCP servers in template/default',
                    description: 'github-mcp',
                  },
                ],
            warnings: ['Profile "vertex" is not configured on this Hub.'],
          }),
        });
        return;
      }

      onRealImport?.(parsed);
      await route.fulfill({
        status: 201,
        contentType: 'application/json',
        body: JSON.stringify({
          project: { id: 'proj-imported-99', name: 'Acme Web', slug: 'acme-web' },
          digest: BUNDLE_DIGEST,
          ...(sourceUrl ? { sourceCommit: REMOTE_SOURCE_COMMIT } : {}),
          checklist: [{ kind: 'secret', key: 'OPENAI_API_KEY', secretType: 'environment' }],
        }),
      });
      return;
    }

    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({ workstation: false, brokers: [] }),
    });
  });
}

test.describe('P5 Project Template Bundles — User Persona E2E', () => {
  test('AC-U2: Clone/Export dropdown shows correct items for admin, owner, and update-only users', async ({
    page,
  }) => {
    // 1. Admin sees Clone Project, Export Template, Create Template
    await installDetailMocks(page, { isAdmin: true, hubCreate: true });
    await page.goto('/e2e/project-template-bundles/fixture.html?page=detail&role=admin', {
      waitUntil: 'domcontentloaded',
    });
    const dropdown = page.locator('[data-clone-actions-dropdown]');
    await expect(dropdown).toBeVisible();
    await dropdown.locator('sl-button[slot="trigger"]').click();
    await expect(dropdown.locator('sl-menu-item', { hasText: 'Clone Project' })).toBeVisible();
    await expect(dropdown.locator('sl-menu-item', { hasText: 'Export Template' })).toBeVisible();
    await expect(dropdown.locator('sl-menu-item', { hasText: 'Create Template' })).toBeVisible();

    // 2. Non-admin project owner sees Clone Project + Export Template (no Create Template)
    await page.unrouteAll();
    await installDetailMocks(page, { isAdmin: false, hubCreate: true });
    await page.goto('/e2e/project-template-bundles/fixture.html?page=detail&role=owner', {
      waitUntil: 'domcontentloaded',
    });
    await expect(dropdown).toBeVisible();
    await dropdown.locator('sl-button[slot="trigger"]').click();
    await expect(dropdown.locator('sl-menu-item', { hasText: 'Clone Project' })).toBeVisible();
    await expect(dropdown.locator('sl-menu-item', { hasText: 'Export Template' })).toBeVisible();
    await expect(dropdown.locator('sl-menu-item', { hasText: 'Create Template' })).toHaveCount(0);

    // 3. Update-only user without hub create sees plain Export Template button
    await page.unrouteAll();
    await installDetailMocks(page, { isAdmin: false, hubCreate: false });
    await page.goto('/e2e/project-template-bundles/fixture.html?page=detail&role=owner', {
      waitUntil: 'domcontentloaded',
    });
    await expect(page.locator('[data-export-template-btn]')).toBeVisible();
    await expect(page.locator('[data-clone-actions-dropdown]')).toHaveCount(0);
  });

  test('Export wizard: unchecking an item shows dependency warning, previews manifest, and excludes item from download', async ({
    page,
  }) => {
    const exportRequests: Array<Record<string, unknown>> = [];
    await installDetailMocks(page, {
      isAdmin: false,
      hubCreate: true,
      onExport: (body) => exportRequests.push(body),
    });

    await page.goto('/e2e/project-template-bundles/fixture.html?page=detail&role=owner', {
      waitUntil: 'domcontentloaded',
    });

    const dropdown = page.locator('[data-clone-actions-dropdown]');
    await dropdown.locator('sl-button[slot="trigger"]').click();
    await dropdown.locator('[data-export-template-item]').click();

    const dialog = page.locator('scion-project-export-dialog');
    await expect(dialog.locator('[data-export-name]')).toBeVisible();

    // Advance Step 1 -> Step 2
    await dialog.locator('[data-export-next]').click();
    await expect(dialog.locator('[data-item-checkbox="template/coder"]')).toBeVisible();
    await expect(dialog.locator('[data-declaration-badge]')).toContainText('Value not exported');

    // Uncheck template/coder -> dependency warning appears
    await dialog.locator('[data-item-checkbox="template/coder"]').click();
    await expect(dialog.locator('[data-dep-warning="template/coder"]').first()).toBeVisible();

    // Advance Step 2 -> Step 3
    await dialog.locator('[data-export-next]').click();

    // View manifest preview
    await dialog.locator('[data-export-view-manifest]').click();
    await expect(dialog.locator('[data-manifest-viewer]')).toContainText(
      'kind: ProjectTemplateBundle'
    );

    // Download (.tgz)
    await dialog.locator('[data-export-download]').click();
    await expect.poll(() => exportRequests.find((r) => r.manifestOnly === false)).toBeTruthy();

    const downloadReq = exportRequests.find((r) => r.manifestOnly === false) as {
      selection?: { exclude?: string[] };
    };
    expect(downloadReq.selection?.exclude).toContain('template/coder');
  });

  test('New project import: conflict rename/skip, expanded hook + acknowledgement gating Create, sanitized README, and navigation', async ({
    page,
  }) => {
    let capturedImport: Record<string, unknown> | null = null;
    await installCreateMocks(page, (req) => {
      capturedImport = req;
    });

    await page.goto('/e2e/project-template-bundles/fixture.html?page=create', {
      waitUntil: 'domcontentloaded',
    });

    // Pick "From exported template…"
    const startFrom = page.locator('#startFrom');
    await expect(startFrom).toBeVisible();
    await startFrom.click();
    await page.locator('[data-start-from-exported-template]').click();

    // Upload a .tgz file into the drop zone
    const fileInput = page.locator('[data-bundle-file-input]');
    await fileInput.setInputFiles({
      name: 'web-dev-team-1.2.0.scion-project.tgz',
      mimeType: 'application/gzip',
      buffer: Buffer.from([0x1f, 0x8b, 0x08, 0x00]),
    });

    // Inspection panel renders metadata, sanitized README, conflicts, and expanded pre-start hook
    await expect(page.locator('[data-import-inspection-panel]')).toBeVisible();
    await expect(page.locator('[data-bundle-digest]')).toContainText('sha256:3fa19c08e4b2');
    await expect(page.locator('[data-pre-start-hook-preview]')).toContainText(
      'npm ci --prefer-offline'
    );
    // S13: script tag in README must be stripped
    const xssFlag = await page.evaluate(() => (window as unknown as { __xss?: number }).__xss);
    expect(xssFlag).toBeUndefined();

    // Submit button MUST be disabled before acknowledgement checkbox is checked
    const submitBtn = page.locator('[data-create-project-submit]');
    await expect(submitBtn).toHaveAttribute('disabled', '');

    // Selective import: expand Contents to Import and Conflicts disclosures first, then
    // uncheck harness-config/claude -> item stays visible in tree unchecked, its conflict
    // drops out while template/default conflict stays editable, and re-checking it restores
    // the conflict cleanly without 422 unknown-ID errors.
    await page.locator('[data-import-contents-details] [part="header"]').first().click();
    await page.locator('[data-import-conflicts-details] [part="header"]').first().click();

    const hcCheckbox = page.locator('[data-item-checkbox="harness-config/claude"]');
    await hcCheckbox.click();
    await expect(hcCheckbox).toBeVisible();
    await expect(page.locator('[data-conflict-row="harness-config/claude"]')).toHaveCount(0);
    await expect(page.locator('[data-conflict-row="template/default"]')).toBeVisible();
    await hcCheckbox.click();
    await expect(page.locator('[data-conflict-row="harness-config/claude"]')).toBeVisible();

    // Resolve second conflict with Skip (first stays Rename -> default-2)
    await page.locator('[data-conflict-skip-btn="harness-config/claude"]').click();

    // Check executable content acknowledgement -> submit button becomes enabled
    await page.locator('[data-ack-executable-checkbox]').click();
    await expect(submitBtn).not.toHaveAttribute('disabled', '');

    // Submit import and verify payload + navigation
    await submitBtn.click();
    await expect.poll(() => capturedImport).not.toBeNull();
    expect(capturedImport).toMatchObject({
      dryRun: false,
      expectedDigest: BUNDLE_DIGEST,
      acknowledgeExecutableContent: true,
      resolutions: {
        'template/default': 'rename:default-2',
        'harness-config/claude': 'skip',
      },
    });
    await expect(page).toHaveURL(/\/projects\/proj-imported-99$/);
  });

  test('P7: New project remote URL import previews sourceUrl, handles disallowed host error, and pins expectedSourceCommit + expectedDigest', async ({
    page,
  }) => {
    let capturedDryRun: Record<string, unknown> | null = null;
    let capturedImport: Record<string, unknown> | null = null;
    await installCreateMocks(
      page,
      (req) => {
        capturedImport = req;
      },
      (req) => {
        capturedDryRun = req;
      }
    );

    await page.goto('/e2e/project-template-bundles/fixture.html?page=create', {
      waitUntil: 'domcontentloaded',
    });

    // Pick "From exported template…"
    const startFrom = page.locator('#startFrom');
    await expect(startFrom).toBeVisible();
    await startFrom.click();
    await page.locator('[data-start-from-exported-template]').click();

    // Switch to "Import from URL"
    await page.locator('[data-import-source-url]').click();
    const urlInput = page.locator('[data-bundle-url-input] input');
    await expect(urlInput).toBeVisible();

    // Disallowed host shows Hub error cleanly and keeps submit disabled
    await urlInput.fill('https://disallowed.example.com/bundle.tgz');
    await page.locator('[data-bundle-url-inspect]').click();
    await expect(
      page.locator('scion-project-import-panel sl-alert[variant="danger"]')
    ).toContainText('not allowed by Hub policy');
    const submitBtn = page.locator('[data-create-project-submit]');
    await expect(submitBtn).toHaveAttribute('disabled', '');

    // Valid remote SCM URL dry-run previews bundle and shows commit badge
    await urlInput.fill(REMOTE_SOURCE_URL);
    await page.locator('[data-bundle-url-inspect]').click();

    await expect(page.locator('[data-import-inspection-panel]')).toBeVisible();
    await expect.poll(() => capturedDryRun).not.toBeNull();
    expect(capturedDryRun).toMatchObject({
      dryRun: true,
      sourceUrl: REMOTE_SOURCE_URL,
    });
    await expect(page.locator('[data-bundle-source-commit]')).toContainText('4b825dc642cb');
    await expect(page.locator('[data-bundle-digest]')).toContainText('sha256:3fa19c08e4b2');

    // Submit remains gated until executable content is acknowledged
    await expect(submitBtn).toHaveAttribute('disabled', '');
    await page.locator('[data-import-conflicts-details] [part="header"]').first().click();
    await page.locator('[data-conflict-skip-btn="harness-config/claude"]').click();
    await page.locator('[data-ack-executable-checkbox]').click();
    await expect(submitBtn).not.toHaveAttribute('disabled', '');

    // Confirm import sends JSON with sourceUrl, expectedDigest, and expectedSourceCommit
    await submitBtn.click();
    await expect.poll(() => capturedImport).not.toBeNull();
    expect(capturedImport).toMatchObject({
      dryRun: false,
      sourceUrl: REMOTE_SOURCE_URL,
      expectedDigest: BUNDLE_DIGEST,
      expectedSourceCommit: REMOTE_SOURCE_COMMIT,
      acknowledgeExecutableContent: true,
      resolutions: {
        'template/default': 'rename:default-2',
        'harness-config/claude': 'skip',
      },
    });
    await expect(page).toHaveURL(/\/projects\/proj-imported-99$/);
  });

  test('Post-import checklist banner: deep-links, localStorage dismiss, and auto-hide when satisfied', async ({
    page,
  }) => {
    await installDetailMocks(page, {
      imported: true,
      checklistItems: [
        {
          kind: 'secret',
          key: 'OPENAI_API_KEY',
          secretType: 'environment',
          description: 'OpenAI key',
        },
        { kind: 'env', key: 'API_BASE_URL', description: 'Staging URL' },
        { kind: 'requirement', key: 'default', description: 'Missing global template' },
      ],
    });

    await page.goto('/e2e/project-template-bundles/fixture.html?page=detail', {
      waitUntil: 'domcontentloaded',
    });

    const banner = page.locator('[data-import-checklist-banner]');
    await expect(banner).toBeVisible();
    await expect(banner).toContainText('3 setup steps remaining');

    const secretLink = banner.locator('[data-checklist-item="secret:OPENAI_API_KEY"] a');
    await expect(secretLink).toHaveAttribute(
      'href',
      /\/projects\/proj-p5-1\/settings\?tab=secrets&addSecret=OPENAI_API_KEY/
    );
    const envLink = banner.locator('[data-checklist-item="env:API_BASE_URL"] a');
    await expect(envLink).toHaveAttribute(
      'href',
      /\/projects\/proj-p5-1\/settings\?tab=env-vars&addEnvVar=API_BASE_URL/
    );

    // Dismiss persists in localStorage across reload
    await banner.locator('[data-checklist-dismiss]').click();
    await expect(banner).toHaveCount(0);
    await page.reload({ waitUntil: 'domcontentloaded' });
    await expect(banner).toHaveCount(0);

    // Clear storage and return empty checklist -> auto-hides
    await page.evaluate(() => localStorage.clear());
    await page.unrouteAll();
    await installDetailMocks(page, { imported: true, checklistItems: [] });
    await page.reload({ waitUntil: 'domcontentloaded' });
    await expect(banner).toHaveCount(0);
  });

  test('AC-F12: Experiment-off hides Export Template, checklist banner, and From exported template option', async ({
    page,
  }) => {
    await installDetailMocks(page, {
      isAdmin: false,
      hubCreate: true,
      imported: true,
      checklistItems: [{ kind: 'secret', key: 'OPENAI_API_KEY' }],
    });
    await page.goto('/e2e/project-template-bundles/fixture.html?page=detail&flag=off', {
      waitUntil: 'domcontentloaded',
    });
    await expect(page.locator('[data-export-template-btn]')).toHaveCount(0);
    await expect(page.locator('[data-export-template-item]')).toHaveCount(0);
    await expect(page.locator('[data-import-checklist-banner]')).toHaveCount(0);

    await page.unrouteAll();
    await installCreateMocks(page);
    await page.goto('/e2e/project-template-bundles/fixture.html?page=create&flag=off', {
      waitUntil: 'domcontentloaded',
    });
    await expect(page.locator('#startFrom')).toBeVisible();
    await expect(page.locator('[data-start-from-exported-template]')).toHaveCount(0);
  });
});

interface HubTemplatesMockOptions {
  isAdmin?: boolean;
  isSuperAdmin?: boolean;
  permissions?: string[];
  hubCreate?: boolean;
  templates?: Array<{
    id: string;
    name: string;
    slug: string;
    created: string;
    _capabilities?: { actions: string[] };
  }>;
  onDryRun?: (req: Record<string, unknown>) => void;
  onRealImport?: (req: Record<string, unknown>) => void;
  onExport?: (projectId: string, body: Record<string, unknown>) => void;
}

const DEFAULT_HUB_TEMPLATES = [
  {
    id: 'tpl-hub-1',
    name: 'Alpha Starter',
    slug: 'alpha-starter',
    created: '2026-06-01T00:00:00Z',
    _capabilities: { actions: ['read', 'update', 'delete'] },
  },
  {
    id: 'tpl-hub-ro',
    name: 'Read-Only Starter',
    slug: 'read-only-starter',
    created: '2026-06-02T00:00:00Z',
    _capabilities: { actions: ['read'] },
  },
];

async function installHubTemplatesMocks(
  page: Page,
  opts: HubTemplatesMockOptions = {}
): Promise<void> {
  const {
    isAdmin = true,
    isSuperAdmin = false,
    permissions = ['hub.project_defaults.read', 'project.clone'],
    hubCreate = true,
    onDryRun,
    onRealImport,
    onExport,
  } = opts;

  const templates = [...(opts.templates ?? DEFAULT_HUB_TEMPLATES)];

  await page.route('**/events**', async (route) => {
    await route.fulfill({ status: 200, contentType: 'text/event-stream', body: ': ok\n\n' });
  });

  await page.route('**/api/v1/**', async (route: Route) => {
    const url = new URL(route.request().url());
    const path = url.pathname;
    const method = route.request().method();

    if (path === '/api/v1/auth/admin-status') {
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({ isAdmin, isSuperAdmin, permissions }),
      });
      return;
    }

    if (path === '/api/v1/projects' && method === 'GET') {
      if (url.searchParams.get('isTemplate') === 'true') {
        await route.fulfill({
          status: 200,
          contentType: 'application/json',
          body: JSON.stringify({ projects: templates }),
        });
        return;
      }
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          projects: [],
          _capabilities: { actions: hubCreate ? ['list', 'create'] : ['list'] },
        }),
      });
      return;
    }

    if (path === '/api/v1/projects/import' && method === 'POST') {
      const parsed = parseImportRequest(route);
      const sourceUrl = typeof parsed.sourceUrl === 'string' ? parsed.sourceUrl : '';

      if (parsed.dryRun) {
        onDryRun?.(parsed);
        await route.fulfill({
          status: 200,
          contentType: 'application/json',
          body: JSON.stringify({
            digest: BUNDLE_DIGEST,
            ...(sourceUrl ? { sourceCommit: REMOTE_SOURCE_COMMIT } : {}),
            name: 'Imported Hub Template',
            slug: 'imported-hub-template',
            manifest: {
              apiVersion: 'scion.dev/v1alpha1',
              name: 'imported-hub-template',
              displayName: 'Imported Hub Template',
              version: '2.0.0',
              authors: [{ name: 'Platform Team' }],
              license: 'Apache-2.0',
              templateCount: 1,
              hasPreStartHook: true,
            },
            readme: '# Hub Template\n\nSafe markdown.',
            project: {
              workspace: {
                mode: 'git',
                gitRemote: 'https://github.com/example/starter.git',
              },
            },
            items: [
              { id: 'template/coder', kind: 'template', slug: 'coder', mode: 'full' },
              { id: 'hook/setup', kind: 'hook', slug: 'setup', mode: 'full' },
            ],
            conflicts: [],
            acknowledgements: [
              {
                itemId: 'hook/setup',
                kind: 'pre_start_hook',
                title: 'hooks/pre-start/setup.sh',
                script: '#!/usr/bin/env bash\necho "bootstrap"',
                sha256: 'sha256:abcdef0123456789',
              },
            ],
          }),
        });
        return;
      }

      onRealImport?.(parsed);
      const createdName =
        typeof parsed.name === 'string' && parsed.name.trim()
          ? parsed.name.trim()
          : 'Imported Hub Template';
      const created = {
        id: 'tpl-hub-imported',
        name: createdName,
        slug: 'imported-hub-template',
        created: '2026-06-03T00:00:00Z',
        _capabilities: { actions: ['read', 'update', 'delete'] },
      };
      templates.push(created);
      await route.fulfill({
        status: 201,
        contentType: 'application/json',
        body: JSON.stringify({
          project: created,
          digest: BUNDLE_DIGEST,
          ...(sourceUrl ? { sourceCommit: REMOTE_SOURCE_COMMIT } : {}),
        }),
      });
      return;
    }

    const invMatch = /^\/api\/v1\/projects\/([^/]+)\/export-inventory$/.exec(path);
    if (invMatch && method === 'GET') {
      const tplId = decodeURIComponent(invMatch[1]);
      const tpl = templates.find((t) => t.id === tplId);
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          metadataDefaults: {
            name: tpl?.slug ?? 'alpha-starter',
            displayName: tpl?.name ?? 'Alpha Starter',
            description: 'Reusable hub template',
          },
          items: [
            {
              id: 'template/coder',
              kind: 'template',
              slug: 'coder',
              mode: 'full',
              defaultSelected: true,
              selected: true,
              fileCount: 2,
            },
          ],
        }),
      });
      return;
    }

    const expMatch = /^\/api\/v1\/projects\/([^/]+)\/export$/.exec(path);
    if (expMatch && method === 'POST') {
      const tplId = decodeURIComponent(expMatch[1]);
      const body = JSON.parse(route.request().postData() || '{}') as Record<string, unknown>;
      onExport?.(tplId, body);
      await route.fulfill({
        status: 200,
        contentType: 'application/gzip',
        headers: {
          'X-Scion-Bundle-Digest': BUNDLE_DIGEST,
          'Content-Disposition': 'attachment; filename="alpha-starter-1.0.0.scion-project.tgz"',
        },
        body: Buffer.from([0x1f, 0x8b, 0x08, 0x00]),
      });
      return;
    }

    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({}),
    });
  });
}

test.describe('P6 Project Template Bundles — Admin Persona (Hub Templates View) E2E', () => {
  test('AC-F8 & AC-F12: Import Template and row Export respect capabilities and experiment flag', async ({
    page,
  }) => {
    // 1. Admin with project.create + project.clone + flag ON sees Import Template and row Export on updatable template only
    await installHubTemplatesMocks(page, {
      permissions: ['hub.project_defaults.read', 'project.clone'],
      hubCreate: true,
    });
    await page.goto(
      '/e2e/project-template-bundles/fixture.html?page=settings&tab=project-templates&role=admin',
      { waitUntil: 'domcontentloaded' }
    );
    await expect(page.locator('[data-import-template-btn]')).toBeVisible();

    const rows = page.locator('.template-row');
    await expect(rows).toHaveCount(2);

    // Updatable row ("Alpha Starter") has Export in 3-dot menu
    const alphaRow = rows.filter({ hasText: 'Alpha Starter' });
    await alphaRow.locator('sl-dropdown sl-button[slot="trigger"]').click();
    await expect(alphaRow.locator('[data-export-template-item]')).toBeVisible();

    // Read-only row ("Read-Only Starter") does NOT have Export
    const roRow = rows.filter({ hasText: 'Read-Only Starter' });
    await expect(roRow.locator('[data-export-template-item]')).toHaveCount(0);

    // 2. Missing project.clone hides Import Template while keeping Create Template and row Export
    await page.unrouteAll();
    await installHubTemplatesMocks(page, {
      isAdmin: false,
      isSuperAdmin: false,
      permissions: ['hub.project_defaults.read'],
      hubCreate: true,
    });
    await page.goto(
      '/e2e/project-template-bundles/fixture.html?page=settings&tab=project-templates',
      { waitUntil: 'domcontentloaded' }
    );
    await expect(
      page.locator('.create-btn sl-button', { hasText: 'Create Template' })
    ).toBeVisible();
    await expect(page.locator('[data-import-template-btn]')).toHaveCount(0);
    await expect(page.locator('[data-export-template-item]')).toHaveCount(1);

    // 3. Missing hub project.create hides Import Template even with project.clone
    await page.unrouteAll();
    await installHubTemplatesMocks(page, {
      permissions: ['hub.project_defaults.read', 'project.clone'],
      hubCreate: false,
    });
    await page.goto(
      '/e2e/project-template-bundles/fixture.html?page=settings&tab=project-templates&role=admin',
      { waitUntil: 'domcontentloaded' }
    );
    await expect(page.locator('[data-import-template-btn]')).toHaveCount(0);

    // 4. Experiment OFF hides both Import Template and row Export even for super-admin
    await page.unrouteAll();
    await installHubTemplatesMocks(page, {
      isAdmin: true,
      isSuperAdmin: true,
      permissions: ['hub.project_defaults.read', 'project.clone'],
      hubCreate: true,
    });
    await page.goto(
      '/e2e/project-template-bundles/fixture.html?page=settings&tab=project-templates&role=admin&flag=off',
      { waitUntil: 'domcontentloaded' }
    );
    await expect(
      page.locator('.create-btn sl-button', { hasText: 'Create Template' })
    ).toBeVisible();
    await expect(page.locator('[data-import-template-btn]')).toHaveCount(0);
    await expect(page.locator('[data-export-template-item]')).toHaveCount(0);
  });

  test('AC-F8: Import Template dialog imports bundle with asTemplate=true and refreshes templates list', async ({
    page,
  }) => {
    let capturedDryRun: Record<string, unknown> | null = null;
    let capturedRealImport: Record<string, unknown> | null = null;
    await installHubTemplatesMocks(page, {
      onDryRun: (req) => {
        capturedDryRun = req;
      },
      onRealImport: (req) => {
        capturedRealImport = req;
      },
    });

    await page.goto(
      '/e2e/project-template-bundles/fixture.html?page=settings&tab=project-templates&role=admin',
      { waitUntil: 'domcontentloaded' }
    );

    await page.locator('[data-import-template-btn]').click();
    const dialog = page.locator('[data-import-template-dialog]');
    await expect(dialog).toBeVisible();

    // Submit disabled before bundle upload
    const submitBtn = dialog.locator('[data-import-template-submit]');
    await expect(submitBtn).toHaveAttribute('disabled', '');

    // Upload .tgz into scion-project-import-panel inside dialog
    await dialog.locator('[data-bundle-file-input]').setInputFiles({
      name: 'imported-hub-template-2.0.0.scion-project.tgz',
      mimeType: 'application/gzip',
      buffer: Buffer.from([0x1f, 0x8b, 0x08, 0x00]),
    });

    await expect(dialog.locator('[data-import-inspection-panel]')).toBeVisible();
    await expect.poll(() => capturedDryRun).not.toBeNull();
    expect(capturedDryRun).toMatchObject({ dryRun: true, asTemplate: true });

    // Toggling nested sl-details (Contents to Import) must NOT close the outer sl-dialog
    const contentsDetails = dialog.locator('[data-import-contents-details]');
    await expect(contentsDetails).toBeVisible();
    await contentsDetails.locator('summary, [part="header"]').first().click();
    await expect(dialog).toBeVisible();

    // Submit still disabled before acknowledging executable content
    await expect(submitBtn).toHaveAttribute('disabled', '');

    // Acknowledge executable content -> submit becomes enabled
    await dialog.locator('[data-ack-executable-checkbox]').click();
    await expect(submitBtn).not.toHaveAttribute('disabled', '');

    // Submit -> real import with asTemplate: true -> dialog closes and list refreshes
    await submitBtn.click();
    await expect.poll(() => capturedRealImport).not.toBeNull();
    expect(capturedRealImport).toMatchObject({
      dryRun: false,
      asTemplate: true,
      expectedDigest: BUNDLE_DIGEST,
      acknowledgeExecutableContent: true,
      name: 'Imported Hub Template',
    });

    await expect(dialog).toHaveCount(0);
    await expect(page.locator('.template-row', { hasText: 'Imported Hub Template' })).toBeVisible();
  });

  test('P7: Import Template dialog supports remote URL with asTemplate=true and pins expectedSourceCommit + expectedDigest', async ({
    page,
  }) => {
    let capturedDryRun: Record<string, unknown> | null = null;
    let capturedRealImport: Record<string, unknown> | null = null;
    await installHubTemplatesMocks(page, {
      onDryRun: (req) => {
        capturedDryRun = req;
      },
      onRealImport: (req) => {
        capturedRealImport = req;
      },
    });

    await page.goto(
      '/e2e/project-template-bundles/fixture.html?page=settings&tab=project-templates&role=admin',
      { waitUntil: 'domcontentloaded' }
    );

    await page.locator('[data-import-template-btn]').click();
    const dialog = page.locator('[data-import-template-dialog]');
    await expect(dialog).toBeVisible();

    await dialog.locator('[data-import-source-url]').click();
    await dialog.locator('[data-bundle-url-input] input').fill(REMOTE_SOURCE_URL);
    await dialog.locator('[data-bundle-url-inspect]').click();

    await expect(dialog.locator('[data-import-inspection-panel]')).toBeVisible();
    await expect.poll(() => capturedDryRun).not.toBeNull();
    expect(capturedDryRun).toMatchObject({
      dryRun: true,
      asTemplate: true,
      sourceUrl: REMOTE_SOURCE_URL,
    });
    await expect(dialog.locator('[data-bundle-source-commit]')).toContainText('4b825dc642cb');

    const submitBtn = dialog.locator('[data-import-template-submit]');
    await expect(submitBtn).toHaveAttribute('disabled', '');
    await dialog.locator('[data-ack-executable-checkbox]').click();
    await expect(submitBtn).not.toHaveAttribute('disabled', '');

    await submitBtn.click();
    await expect.poll(() => capturedRealImport).not.toBeNull();
    expect(capturedRealImport).toMatchObject({
      dryRun: false,
      asTemplate: true,
      sourceUrl: REMOTE_SOURCE_URL,
      expectedDigest: BUNDLE_DIGEST,
      expectedSourceCommit: REMOTE_SOURCE_COMMIT,
      acknowledgeExecutableContent: true,
      name: 'Imported Hub Template',
    });

    await expect(dialog).toHaveCount(0);
    await expect(page.locator('.template-row', { hasText: 'Imported Hub Template' })).toBeVisible();
  });

  test('AC-U1: Row 3-dot menu Export opens export wizard for the selected template project', async ({
    page,
  }) => {
    const exported: Array<{ projectId: string; body: Record<string, unknown> }> = [];
    await installHubTemplatesMocks(page, {
      onExport: (projectId, body) => exported.push({ projectId, body }),
    });

    await page.goto(
      '/e2e/project-template-bundles/fixture.html?page=settings&tab=project-templates&role=admin',
      { waitUntil: 'domcontentloaded' }
    );

    const alphaRow = page.locator('.template-row', { hasText: 'Alpha Starter' });
    await alphaRow.locator('sl-dropdown sl-button[slot="trigger"]').click();
    await alphaRow.locator('[data-export-template-item]').click();

    const exportDialog = page.locator('scion-project-export-dialog');
    await expect(exportDialog.locator('[data-export-name]')).toBeVisible();
    await expect(exportDialog.locator('[data-export-name] input')).toHaveValue('alpha-starter');

    // Step 1 -> Step 2 -> Step 3 -> Download
    await exportDialog.locator('[data-export-next]').click();
    await expect(exportDialog.locator('[data-item-checkbox="template/coder"]')).toBeVisible();
    await exportDialog.locator('[data-export-next]').click();
    await exportDialog.locator('[data-export-download]').click();

    await expect.poll(() => exported.length).toBe(1);
    expect(exported[0].projectId).toBe('tpl-hub-1');
    expect(exported[0].body.manifestOnly).toBe(false);
  });
});
