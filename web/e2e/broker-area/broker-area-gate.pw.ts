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
 * E1: the Brokers area routes in a real browser (broker UI Option A).
 * /brokers and /brokers/{id} render the Brokers area list and detail pages.
 */

import { test, expect } from '@playwright/test';

import { BROKER_ID, setupHub } from './mock-api.js';

const NEW_LIST = 'scion-page-brokers-area';
const NEW_DETAIL = 'scion-page-broker-area-detail';

test.describe('Brokers area routes', () => {
  test('/brokers renders the Brokers area list', async ({ page }) => {
    await setupHub(page);
    await page.goto('/brokers', { waitUntil: 'domcontentloaded' });
    await expect(page.locator(NEW_LIST)).toHaveCount(1);
    await expect(page.locator(`${NEW_LIST} tr.broker-row`)).toHaveCount(1);
  });

  test('/brokers/{id} renders the Brokers area detail', async ({ page }) => {
    await setupHub(page);
    await page.goto(`/brokers/${BROKER_ID}`, { waitUntil: 'domcontentloaded' });
    await expect(page.locator(NEW_DETAIL)).toHaveCount(1);
    await expect(page.locator(`${NEW_DETAIL} sl-tab[panel="overview"]`)).toHaveCount(1);
  });

  test('a deep link to ?tab=health opens the Health tab after health loads', async ({ page }) => {
    await setupHub(page, { canReadHealth: true });
    await page.goto(`/brokers/${BROKER_ID}?tab=health`, { waitUntil: 'domcontentloaded' });
    await expect(page.locator(`${NEW_DETAIL} sl-tab[panel="health"]`)).toHaveCount(1);
    await expect(page.locator(`${NEW_DETAIL} sl-tab[panel="health"][active]`)).toHaveCount(1);
  });
});
