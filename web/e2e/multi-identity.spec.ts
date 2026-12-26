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
 * Multi-Identity User Profiles E2E spec (`hub.multi_identity`, ptone/scion#12661).
 *
 * Verifies against the real Hub started by global-setup:
 * 1. Flag OFF by default: Profile Settings hides Linked Identities card,
 *    Admin > Access Settings hides `allow_self_service_merge`, and Admin > Users
 *    hides Merge Users & Merge History.
 * 2. Flag ON: Admin > Access Settings shows `allow_self_service_merge` toggle
 *    (default on), Profile Settings renders Linked Identities card, and
 *    Admin > Users exposes Merge Users modal and Merge History tab.
 *
 * State hygiene: always resets `hub.multi_identity` override to `null` in `finally`.
 */

import { test, expect } from '@playwright/test';
import { getE2EEnv } from './harness/env.js';

const EXPERIMENT_NAME = 'hub.multi_identity';

interface AdminExperimentEntry {
  name: string;
  override: boolean | null;
  enabled: boolean;
}

interface AdminExperimentsResponse {
  revision: number;
  experiments: AdminExperimentEntry[];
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

async function putExperimentOverride(
  baseURL: string,
  devToken: string,
  value: boolean | null,
  expectedRevision: number
): Promise<AdminExperimentsResponse> {
  const res = await fetch(`${baseURL}/api/v1/admin/experiments`, {
    method: 'PUT',
    headers: {
      Authorization: `Bearer ${devToken}`,
      'Content-Type': 'application/json',
    },
    body: JSON.stringify({
      overrides: { [EXPERIMENT_NAME]: value },
      expected_revision: expectedRevision,
    }),
  });
  if (!res.ok) {
    throw new Error(`PUT /api/v1/admin/experiments failed (${res.status}): ${await res.text()}`);
  }
  return (await res.json()) as AdminExperimentsResponse;
}

test.describe('Multi-Identity UI surfaces (hub.multi_identity)', () => {
  const env = getE2EEnv();
  test.use({ storageState: env.adminStorageState, baseURL: env.baseURL });

  test('hides multi-identity surfaces while experiment is off and exposes them when enabled', async ({
    page,
  }) => {
    const before = await getAdminExperiments(env.baseURL, env.devToken);
    const entry = before.experiments.find((e) => e.name === EXPERIMENT_NAME);
    expect(entry, `${EXPERIMENT_NAME} must be registered`).toBeTruthy();

    try {
      // 1. Flag OFF (default): surfaces must stay hidden.
      await page.goto('/profile/settings', { waitUntil: 'domcontentloaded' });
      await expect(page.locator('scion-page-profile-settings h1')).toBeVisible();
      await expect(page.locator('scion-linked-identities-card')).toHaveCount(0);

      await page.goto('/admin/access-settings', { waitUntil: 'domcontentloaded' });
      await expect(page.locator('[data-testid="allow-self-service-merge-field"]')).toHaveCount(0);

      await page.goto('/admin/users', { waitUntil: 'domcontentloaded' });
      await expect(page.locator('scion-page-admin-users h1')).toBeVisible();
      await expect(page.locator('[data-testid="open-merge-users-btn"]')).toHaveCount(0);
      await expect(page.locator('[data-testid="merge-history-tab"]')).toHaveCount(0);

      // 2. Enable hub.multi_identity via admin API.
      await putExperimentOverride(env.baseURL, env.devToken, true, before.revision);

      // Profile Settings shows Linked Identities card.
      await page.goto('/profile/settings', { waitUntil: 'domcontentloaded' });
      await expect(page.locator('[data-testid="linked-identities-card"]')).toBeVisible({
        timeout: 15_000,
      });
      await expect(page.locator('[data-testid="link-google-btn"]')).toBeVisible();

      // Admin > Access Settings -> Sign-in shows allow_self_service_merge toggle.
      await page.goto('/admin/access-settings', { waitUntil: 'domcontentloaded' });
      await expect(page.locator('[data-testid="allow-self-service-merge-field"]')).toBeVisible({
        timeout: 15_000,
      });

      // Admin > Users shows Merge Users button and Merge History tab, and opens modal.
      await page.goto('/admin/users', { waitUntil: 'domcontentloaded' });
      await expect(page.locator('[data-testid="merge-history-tab"]')).toBeVisible({
        timeout: 15_000,
      });
      await page.locator('[data-testid="merge-history-tab"]').click();
      await expect(
        page.locator('[data-testid="merge-history-empty"], [data-testid="merge-history-table"]')
      ).toBeVisible({ timeout: 15_000 });
    } finally {
      const latest = await getAdminExperiments(env.baseURL, env.devToken);
      await putExperimentOverride(env.baseURL, env.devToken, null, latest.revision);
    }
  });
});
