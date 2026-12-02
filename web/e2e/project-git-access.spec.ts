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

/**
 * Project Git access card E2E spec (ptone/scion#1421, Track B P7c).
 *
 * Runs against the real Go Hub started by global-setup (--dev-auth + --test-login):
 * - Enables `git.project_ssh_key` for the duration of the test and restores it in finally.
 * - Verifies `project-create` SSH remote hint when the experiment is enabled.
 * - Verifies admin flows on Project -> Settings -> Git access:
 *   empty state, generate key, copy public key, scan host keys + explicit confirm pin,
 *   rotate key, and remove key.
 * - Verifies a non-admin project viewer sees a read-only view with no mutating controls.
 */

import * as fs from 'node:fs';
import * as path from 'node:path';
import { test, expect, type Page } from '@playwright/test';
import { getE2EEnv } from './harness/env.js';
import { createSession } from './harness/auth.js';

const EXPERIMENT_NAME = 'git.project_ssh_key';
const SCREENSHOT_DIR = process.env.P7C_SCREENSHOT_DIR || '';

interface AdminExperimentsResponse {
  revision: number;
  experiments: Array<{ name: string; override: boolean | null; enabled: boolean }>;
}

interface AssignableRole {
  id: string;
  slug: string;
  name: string;
}

async function getAdminExperiments(
  baseURL: string,
  devToken: string
): Promise<AdminExperimentsResponse> {
  const res = await fetch(`${baseURL}/api/v1/admin/experiments`, {
    headers: { Authorization: `Bearer ${devToken}` },
  });
  if (!res.ok) {
    throw new Error(`GET /api/v1/admin/experiments failed (${res.status}): ${await res.text()}`);
  }
  return (await res.json()) as AdminExperimentsResponse;
}

async function setExperimentOverride(
  baseURL: string,
  devToken: string,
  value: boolean | null
): Promise<void> {
  const latest = await getAdminExperiments(baseURL, devToken);
  const res = await fetch(`${baseURL}/api/v1/admin/experiments`, {
    method: 'PUT',
    headers: {
      Authorization: `Bearer ${devToken}`,
      'Content-Type': 'application/json',
    },
    body: JSON.stringify({
      overrides: { [EXPERIMENT_NAME]: value },
      expected_revision: latest.revision,
    }),
  });
  if (!res.ok) {
    throw new Error(`PUT /api/v1/admin/experiments failed (${res.status}): ${await res.text()}`);
  }
}

async function maybeScreenshot(page: Page, filename: string, fullPage = false): Promise<void> {
  if (!SCREENSHOT_DIR) return;
  fs.mkdirSync(SCREENSHOT_DIR, { recursive: true });
  await page.screenshot({ path: path.join(SCREENSHOT_DIR, filename), fullPage });
}

test.describe('Project Git access card (P7c)', () => {
  const env = getE2EEnv();
  test.use({ storageState: env.adminStorageState, baseURL: env.baseURL });

  test('admin flows, non-admin read-only view, and project-create SSH hint', async ({
    page,
    browser,
    context,
  }) => {
    const unique = `${test.info().project.name}-${Date.now()}`;
    let projectId = '';

    await setExperimentOverride(env.baseURL, env.devToken, true);

    try {
      // Create a project with an SSH remote for the Git access card tests.
      const createRes = await fetch(`${env.baseURL}/api/v1/projects`, {
        method: 'POST',
        headers: {
          Authorization: `Bearer ${env.devToken}`,
          'Content-Type': 'application/json',
        },
        body: JSON.stringify({
          name: `SSH Key Demo ${unique}`,
          gitRemote: 'git@git.example.com:acme/ssh-demo.git',
        }),
      });
      expect(createRes.ok, `create project failed: ${createRes.status}`).toBe(true);
      const created = (await createRes.json()) as { id: string };
      projectId = created.id;

      // 1. project-create SSH hint
      await page.goto('/projects/new', { waitUntil: 'domcontentloaded' });
      const modeSelect = page.locator('#mode');
      await expect(modeSelect).toBeVisible();
      // Select Git Repository workspace type
      await modeSelect.click();
      await page.locator('sl-option[value="git"]').click();

      const remoteInput = page.locator('#gitRemote input');
      await expect(remoteInput).toBeVisible();
      await remoteInput.fill('https://github.com/acme/demo.git');
      await expect(page.getByTestId('ssh-remote-hint')).toHaveCount(0);

      await remoteInput.fill('git@github.com:acme/demo.git');
      await expect(page.getByTestId('ssh-remote-hint')).toBeVisible();
      await expect(page.getByTestId('ssh-remote-hint')).toContainText('Git access');
      if (test.info().project.name === 'desktop-chromium') {
        await maybeScreenshot(page, '06-project-create-ssh-hint.png');
      }

      // 2. Project Settings -> Git access (empty state)
      await context.grantPermissions(['clipboard-read', 'clipboard-write'], {
        origin: env.baseURL,
      });
      await page.goto(`/projects/${projectId}/settings`, { waitUntil: 'domcontentloaded' });
      const card = page.getByTestId('project-git-access-card');
      await expect(card).toBeVisible();
      await expect(card.getByTestId('git-access-ssh-empty')).toBeVisible();
      await card.scrollIntoViewIfNeeded();
      if (test.info().project.name === 'desktop-chromium') {
        await maybeScreenshot(page, '01-empty-state.png');
      }

      // 3. Generate SSH key
      await card.getByTestId('generate-ssh-key-btn').click();
      await expect(card.getByTestId('git-access-ssh-configured')).toBeVisible();
      const firstFingerprint = (
        await card.getByTestId('ssh-key-fingerprint').textContent()
      )?.trim();
      expect(firstFingerprint).toMatch(/^SHA256:/);
      await expect(card.getByTestId('ssh-public-key')).toContainText('ssh-ed25519 ');
      await expect(card.getByTestId('known-hosts-source-badge')).toContainText('Bundled SaaS keys');
      await card.scrollIntoViewIfNeeded();
      if (test.info().project.name === 'desktop-chromium') {
        await maybeScreenshot(page, '02-generated-key.png');
      }

      // 4. Copy public key
      const copyBtn = card.getByTestId('copy-public-key-btn');
      await copyBtn.click();
      await expect(copyBtn).toContainText('Copied');

      // 5. Scan host keys + explicit confirmation (intercept only the network scan call so CI/containers stay offline-safe)
      const scannedKnownHosts =
        'git.example.com ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl';
      await page.route(
        `**/api/v1/projects/${projectId}/git/ssh-known-hosts/scan`,
        async (route) => {
          await route.fulfill({
            status: 200,
            contentType: 'application/json',
            body: JSON.stringify({
              host: 'git.example.com',
              port: 22,
              keys: [
                {
                  key_type: 'ssh-ed25519',
                  fingerprint: 'SHA256:+DiY3wvvV6TuJJhbpZisF/zLDA0zPMSvHdkr4UvCOqU',
                  public_key:
                    'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl',
                  known_hosts_line: scannedKnownHosts,
                },
              ],
              known_hosts: scannedKnownHosts,
            }),
          });
        }
      );

      await card.getByTestId('scan-host-key-btn').click();
      const scanDialog = page.getByTestId('scan-host-key-dialog');
      await expect(scanDialog).toBeVisible();
      await expect(scanDialog.locator('[data-testid="scan-host-input"] input')).toHaveValue(
        'git.example.com'
      );

      await scanDialog.getByTestId('run-scan-btn').click();
      await expect(scanDialog.getByTestId('scanned-keys-list')).toBeVisible();
      await expect(scanDialog.getByTestId('scanned-keys-list')).toContainText(
        'SHA256:+DiY3wvvV6TuJJhbpZisF/zLDA0zPMSvHdkr4UvCOqU'
      );
      if (test.info().project.name === 'desktop-chromium') {
        await maybeScreenshot(page, '03-scan-confirm-dialog.png');
      }

      // Confirm pin -> real Hub PUT /git/ssh-known-hosts
      await scanDialog.getByTestId('confirm-scan-pin-btn').click();
      await expect(scanDialog).toBeHidden();
      await expect(card.getByTestId('known-hosts-source-badge')).toContainText('Pinned (scanned)');
      await expect(card.getByTestId('known-hosts-value')).toContainText(scannedKnownHosts);
      await card.scrollIntoViewIfNeeded();
      if (test.info().project.name === 'desktop-chromium') {
        await maybeScreenshot(page, '04-pinned-state.png');
      }

      // 6. Non-admin read-only view
      const viewerSession = await createSession(env.baseURL, {
        email: `viewer-${unique}@example.com`,
        role: 'viewer',
        displayName: 'Project Viewer',
      });
      const rolesRes = await fetch(
        `${env.baseURL}/api/v1/projects/${projectId}/members/assignable-roles`,
        { headers: { Authorization: `Bearer ${env.devToken}` } }
      );
      expect(rolesRes.ok).toBe(true);
      const rolesBody = (await rolesRes.json()) as {
        roles?: AssignableRole[];
        items?: AssignableRole[];
      };
      const allRoles = rolesBody.roles ?? rolesBody.items ?? [];
      const viewerRole =
        allRoles.find((r) => r.slug === 'project-viewer') ??
        allRoles.find((r) => /viewer/i.test(r.name) || /viewer/i.test(r.slug));
      expect(viewerRole, 'project viewer role must exist').toBeTruthy();

      const bindRes = await fetch(
        `${env.baseURL}/api/v1/projects/${projectId}/members/principals/user/${viewerSession.user.id}`,
        {
          method: 'PUT',
          headers: {
            Authorization: `Bearer ${env.devToken}`,
            'Content-Type': 'application/json',
          },
          body: JSON.stringify({
            roleDefinitionIds: [viewerRole!.id],
            expectedRoleDefinitionIds: [],
          }),
        }
      );
      expect(bindRes.ok, `assign viewer role failed: ${bindRes.status}`).toBe(true);

      const viewerContext = await browser.newContext({
        storageState: viewerSession.storageStatePath,
        baseURL: env.baseURL,
        viewport:
          test.info().project.name === 'desktop-chromium'
            ? { width: 1440, height: 900 }
            : { width: 390, height: 844 },
      });
      try {
        const viewerPage = await viewerContext.newPage();
        await viewerPage.goto(`/projects/${projectId}/settings`, {
          waitUntil: 'domcontentloaded',
        });
        const viewerCard = viewerPage.getByTestId('project-git-access-card');
        await expect(viewerCard).toBeVisible();
        await expect(viewerCard.getByTestId('ssh-public-key')).toContainText('ssh-ed25519 ');
        await expect(viewerCard.getByTestId('copy-public-key-btn')).toBeVisible();
        await expect(viewerCard.getByTestId('known-hosts-source-badge')).toContainText(
          'Pinned (scanned)'
        );
        await expect(viewerCard.getByTestId('git-access-readonly-note')).toBeVisible();

        // No mutating controls for non-admin
        await expect(viewerCard.getByTestId('rotate-ssh-key-btn')).toHaveCount(0);
        await expect(viewerCard.getByTestId('remove-ssh-key-btn')).toHaveCount(0);
        await expect(viewerCard.getByTestId('scan-host-key-btn')).toHaveCount(0);
        await expect(viewerCard.getByTestId('paste-known-hosts-btn')).toHaveCount(0);
        await expect(viewerCard.getByTestId('clear-known-hosts-btn')).toHaveCount(0);

        await viewerCard.scrollIntoViewIfNeeded();
        if (test.info().project.name === 'desktop-chromium') {
          await maybeScreenshot(viewerPage, '05-non-admin-readonly.png');
        }
      } finally {
        await viewerContext.close();
      }

      // 7. Rotate key as admin
      await card.getByTestId('rotate-ssh-key-btn').click();
      const rotateDialog = page.getByTestId('ssh-key-dialog');
      await expect(rotateDialog).toBeVisible();
      await rotateDialog.getByTestId('ssh-key-dialog-submit').click();
      await expect(card.getByTestId('ssh-key-rotated')).toBeVisible();
      const rotatedFingerprint = (
        await card.getByTestId('ssh-key-fingerprint').textContent()
      )?.trim();
      expect(rotatedFingerprint).toMatch(/^SHA256:/);
      expect(rotatedFingerprint).not.toBe(firstFingerprint);

      // 8. Remove key as admin
      await card.getByTestId('remove-ssh-key-btn').click();
      const removeDialog = page.getByTestId('remove-ssh-key-dialog');
      await expect(removeDialog).toBeVisible();
      await removeDialog.getByTestId('confirm-remove-ssh-key-btn').click();
      await expect(card.getByTestId('git-access-ssh-empty')).toBeVisible();

      // Confirm server agrees key is deleted
      const checkRes = await fetch(`${env.baseURL}/api/v1/projects/${projectId}/git/ssh-key`, {
        headers: { Authorization: `Bearer ${env.devToken}` },
      });
      expect(checkRes.status).toBe(404);
    } finally {
      if (projectId) {
        await fetch(`${env.baseURL}/api/v1/projects/${projectId}`, {
          method: 'DELETE',
          headers: { Authorization: `Bearer ${env.devToken}` },
        }).catch(() => {});
      }
      await setExperimentOverride(env.baseURL, env.devToken, null).catch(() => {});
    }
  });
});
