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
 * Access tokens URL prefill E2E journey (ptone/scion#12193):
 * - Deep-linking to /profile/tokens?... opens the create dialog with validated
 *   values, immediately strips prefill query parameters via replaceSearch(),
 *   displays the untrusted-source notice and above-the-fold review summary,
 *   never auto-submits, allows editing any field, and creates the token only
 *   on explicit human submission.
 * - Unauthenticated requests to /profile/tokens?... redirect to
 *   /login?returnTo=... preserving the prefill query string intact.
 */

import { test, expect } from '@playwright/test';
import { getE2EEnv } from '../harness/env.js';
import { signInWithDevLink } from '../harness/auth.js';

interface ListedToken {
  name: string;
  boundary?: { kind: string; projectId?: string };
  purpose?: string;
  labels?: Record<string, string>;
  scopes: string[];
  revoked: boolean;
}

test.describe('Access tokens: URL prefill', () => {
  const env = getE2EEnv();
  test.use({ storageState: env.adminStorageState, baseURL: env.baseURL });

  test('deep-link prefills dialog, cleans URL, requires manual review and edit, and creates token on click', async ({
    page,
  }) => {
    const initialName = `e2e-prefill-${test.info().project.name}-${Date.now()}`;
    const editedName = `${initialName}-edited`;

    const params = new URLSearchParams({
      boundary: 'hub',
      scopes: 'agent:list,agent:read',
      name: initialName,
      expiry: '30',
      purpose: 'prefill browser journey',
      label: 'suite=prefill',
    });

    // 1. Navigate to the prefilled URL.
    await page.goto(`/profile/tokens?${params.toString()}`, { waitUntil: 'domcontentloaded' });

    const dialog = page.locator('sl-dialog[label="Create Access Token"]');
    await expect(dialog).toBeVisible();

    // 2. Consumed prefill query params are immediately stripped from the URL bar.
    await expect(page).toHaveURL(/\/profile\/tokens$/);

    // 3. Untrusted-source notice and above-the-fold review summary are shown.
    await expect(dialog.locator('[data-testid="prefill-untrusted-notice"]')).toBeVisible();
    const summary = dialog.locator('[data-testid="prefill-review-summary"]');
    await expect(summary).toBeVisible();
    await expect(summary).toContainText('Hub — all accessible projects');
    await expect(summary).toContainText('agent:list');
    await expect(summary).toContainText('agent:read');
    await expect(summary).toContainText('30 days');

    // 4. Never auto-submits: reveal dialog is not open.
    await expect(page.locator('sl-dialog[label="Token Created"]')).toBeHidden();

    // 5. User can edit prefilled fields before manually submitting.
    const nameInput = dialog.locator('sl-input[label="Name"] input');
    await expect(nameInput).toHaveValue(initialName);
    await nameInput.fill(editedName);

    // 6. Manual submit creates the token.
    await dialog.locator('sl-button[slot="footer"][variant="primary"]').click();
    const reveal = page.locator('sl-dialog[label="Token Created"]');
    await expect(reveal.locator('.token-value')).not.toBeEmpty();
    await reveal.getByRole('button', { name: 'Done' }).click();

    // 7. Created token appears with edited name, Hub boundary, purpose, and label.
    const row = page.locator('tbody tr', { hasText: editedName });
    await expect(row.locator('.boundary-hub')).toHaveText('Hub');
    await expect(row.locator('.token-purpose')).toHaveText('prefill browser journey');
    await expect(row.locator('.label-chip')).toHaveText('suite=prefill');

    // 8. Revoke to keep state tidy and verify server record.
    await row.locator('sl-icon-button[label="Revoke"]').click();
    await page.getByRole('button', { name: 'Confirm' }).click();
    await expect(row.locator('.status-revoked')).toBeVisible();

    const res = await page.request.get('/api/v1/auth/tokens');
    expect(res.ok()).toBe(true);
    const items = ((await res.json()) as { items?: ListedToken[] }).items ?? [];
    const token = items.find((t) => t.name === editedName);
    expect(token?.boundary).toEqual({ kind: 'hub' });
    expect(token?.purpose).toBe('prefill browser journey');
    expect(token?.labels).toEqual({ suite: 'prefill' });
    expect(token?.scopes).toEqual(expect.arrayContaining(['agent:list', 'agent:read']));
    expect(token?.revoked).toBe(true);
  });
});

test.describe('Access tokens: unauthenticated prefill redirect', () => {
  const env = getE2EEnv();
  test.use({
    storageState: { cookies: [], origins: [] },
    baseURL: env.baseURL,
  });

  test('redirects unauthenticated prefill deep-link to /login and preserves prefill params across sign-in redirect', async ({
    page,
  }) => {
    const prefillPath = '/profile/tokens?boundary=hub&scopes=agent:list&name=login-check&expiry=7';

    // Unauthenticated navigation redirects to /login without opening the dialog.
    await page.goto(prefillPath, { waitUntil: 'domcontentloaded' });
    await expect(page).toHaveURL(/\/login/);
    await expect(page.locator('sl-dialog[label="Create Access Token"]')).toHaveCount(0);

    // Completing sign-in with the prefill path as the post-login destination
    // preserves the query parameters intact and opens the prefilled dialog.
    await signInWithDevLink(page, env.baseURL, env.devToken, prefillPath);

    const dialog = page.locator('sl-dialog[label="Create Access Token"]');
    await expect(dialog).toBeVisible();
    await expect(page).toHaveURL(/\/profile\/tokens$/);
    await expect(dialog.locator('[data-testid="prefill-untrusted-notice"]')).toBeVisible();
    const summary = dialog.locator('[data-testid="prefill-review-summary"]');
    await expect(summary).toContainText('Hub — all accessible projects');
    await expect(summary).toContainText('agent:list');
    await expect(summary).toContainText('7 days');
    await expect(dialog.locator('sl-input[label="Name"] input')).toHaveValue('login-check');
  });
});
