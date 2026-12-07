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

import { test, expect } from '@playwright/test';
import { installApiMocks } from './mock-api.js';

test.describe('workspace migration happy path (mocked API)', () => {
  test('opens dialog from Clone menu, runs dryRun, migrates, polls to completed, and reloads project', async ({
    page,
  }) => {
    const state = await installApiMocks(page);
    await page.goto('/e2e/workspace-migration/fixture.html', { waitUntil: 'domcontentloaded' });

    // Open Clone dropdown and click Migrate to Git (clone per agent)…
    const dropdown = page.locator('[data-clone-actions-dropdown]');
    await expect(dropdown).toBeVisible({ timeout: 10_000 });
    await dropdown.locator('sl-button[slot="trigger"]').click();

    const migrateItem = page.locator('[data-migrate-workspace-item]');
    await expect(migrateItem).toBeVisible();
    await migrateItem.click();

    // Dialog opens with reincarnate defaulting to running (1 running agent)
    const dialog = page.locator('scion-workspace-migration-dialog sl-dialog');
    await expect(dialog).toHaveAttribute('open', '');

    // Fill Git remote URL -> triggers dryRun
    const remoteInput = page.locator('[data-remote-input] input');
    await remoteInput.fill('https://github.com/org/demo-repo');

    await expect.poll(() => state.dryRunCount).toBeGreaterThanOrEqual(1);
    await expect(page.locator('[data-check-code="running_agents"]')).toBeVisible();
    await expect(page.locator('[data-check-code="local_backend_single_broker"]')).toBeVisible();

    // Passing checks are collapsed behind a disclosure with neutral copy and no remediation buttons
    const disclosure = page.locator('[data-passed-checks-disclosure]');
    await expect(disclosure).toBeVisible();
    await expect(disclosure).toHaveAttribute('summary', '11 checks passed');
    await disclosure.locator('summary').click();
    const remoteOk = page.locator('[data-check-code="remote_unreachable"][data-check-status="ok"]');
    await expect(remoteOk).toBeVisible();
    await expect(remoteOk).toContainText('Git remote is reachable');
    await expect(remoteOk.locator('a, sl-button')).toHaveCount(0);
    // Collapsing sl-details inside sl-dialog must not close the dialog
    await disclosure.locator('summary').click();
    await expect(dialog).toHaveAttribute('open', '');

    // Confirm checkbox and click Migrate
    await page.locator('[data-confirm-checkbox]').click();
    const submitBtn = page.locator('[data-migrate-submit]');
    await expect(submitBtn).not.toHaveAttribute('disabled', '');
    await submitBtn.click();

    // Polls through moving -> completed, closes dialog, reloads project as clone-per-agent
    await expect.poll(() => state.startCount).toBe(1);
    await expect.poll(() => state.migrated, { timeout: 10_000 }).toBe(true);
    await expect(dialog).not.toHaveAttribute('open', '', { timeout: 10_000 });

    // Migrate menu item is now hidden because project is clone-per-agent
    await expect(page.locator('[data-migrate-workspace-item]')).toHaveCount(0);
  });
});
