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

import { test, expect, type Page } from '@playwright/test';
import { agentA, agentB, defaultAgents, projectId, setup } from './fixtures.js';

async function setupRows(page: Page): Promise<void> {
  await page.addInitScript(() => {
    localStorage.setItem('scion-view-agents', 'list');
    localStorage.setItem('scion-view-project-agents', 'list');
  });
  const agents = [
    { ...defaultAgents[agentA], activity: 'waiting_for_input' },
    {
      ...defaultAgents[agentB],
      phase: 'suspended',
      activity: 'idle',
      suspendReason: 'idle',
      name: 'beta'.repeat(16),
    },
  ].map((a) => ({ ...a, _capabilities: { actions: ['attach', 'lifecycle', 'delete'] } }));
  await setup(page, { agents: Object.fromEntries(agents.map((a) => [a.id, a])) });
}

for (const path of ['/agents', '/projects/' + projectId]) {
  test('agent actions on ' + path, async ({ page }) => {
    const errors: string[] = [];
    const deletes: string[] = [];
    page.on('request', (request) => {
      if (request.method() === 'DELETE') deletes.push(request.url());
    });
    page.on('pageerror', (e) => errors.push(e.message));
    await setupRows(page);
    const requests: string[] = [];
    await page.route('**/api/v1/agents/*/message', (route) => {
      requests.push(route.request().url());
      return route.fulfill({ json: { status: 'delivered' } });
    });
    await page.goto(path, { waitUntil: 'domcontentloaded' });
    const more = page.locator('.agent-more[data-agent-id="' + agentA + '"]');
    await expect(page.locator('.agent-play[title="Resume"]')).toHaveCount(1);
    await more.scrollIntoViewIfNeeded();
    await more.click();
    const menu = page.locator('.agent-menu');
    await expect(menu.locator('[data-action="suspend"]')).toBeFocused();
    await page.keyboard.press('ArrowDown');
    await expect(menu.locator('[data-action="stop"]')).toBeFocused();
    await page.keyboard.press('Escape');
    await expect(more).toBeFocused();
    await more.click();
    await page.evaluate(() => window.dispatchEvent(new Event('scroll')));
    await expect(menu).toHaveCount(0);
    await more.click();
    await menu.locator('[data-action="delete"]').click();
    const cancel = page.locator('body > sl-dialog sl-button').first();
    await expect(cancel.locator('button')).toBeFocused();
    // Shoelace's Close button lives inside the dialog's shadow root.
    await page.keyboard.press('Shift+Tab');
    await expect(page.locator('body > sl-dialog sl-icon-button button')).toBeFocused();
    await page.keyboard.press('Enter');
    await expect(page.locator('body > sl-dialog')).toHaveCount(0);
    const msg = page.getByRole('button', { name: 'Message alpha-agent', exact: true });
    await msg.click();
    const input = page.locator('scion-quick-message-dialog textarea');
    await input.focus();
    await page.keyboard.press('Escape');
    await expect(msg).toBeFocused();
    await msg.click();
    await input.fill('checking in');
    await input.press('Enter');
    await expect(msg).toBeFocused();
    expect(deletes).toEqual([]);
    expect(requests).toHaveLength(1);
    expect(requests[0]).toContain(agentA);
    await expect(page.getByText('Message sent to alpha-agent')).toBeVisible();

    await page.getByRole('button', { name: 'Waiting', exact: true }).click();
    await expect(
      page.locator('button[aria-pressed="true"]').filter({ hasText: 'Waiting' })
    ).toHaveCount(1);
    await page.getByRole('button', { name: 'Waiting', exact: true }).click();
    await page.locator('.agent-options sl-button').click();
    const colors = page.locator('.agent-options [value="colors"]');
    const compact = page.locator('.agent-options [value="compact"]');
    await colors.click();
    await expect(page.locator('.row-tools.colored')).toHaveCount(0);
    await compact.click();
    await expect(page.locator('.agent-list.compact')).toHaveCount(0);
    await colors.click();
    await compact.click();
    await page.keyboard.press('Escape');
    for (const width of [1280, 1024, 900, 760, 390, 320]) {
      await page.setViewportSize({ width, height: 800 });
      await more.scrollIntoViewIfNeeded();
      await expect
        .poll(() => page.locator('.agent-list').evaluate((e) => e.scrollWidth - e.clientWidth))
        .toBeLessThanOrEqual(1);
      await expect
        .poll(() =>
          page
            .locator('.filter-bar .scope-toggle')
            .first()
            .evaluate((e) => e.scrollWidth - e.clientWidth)
        )
        .toBeLessThanOrEqual(1);
    }
    expect(errors).toEqual([]);
  });

  test('message outcomes and delayed responses on ' + path, async ({ page }) => {
    const errors: string[] = [];
    page.on('pageerror', (e) => errors.push(e.message));
    await setupRows(page);
    await page.goto(path, { waitUntil: 'domcontentloaded' });
    const msg = page.getByRole('button', { name: 'Message alpha-agent', exact: true });
    const input = page.locator('scion-quick-message-dialog textarea');
    let release!: () => void;
    const pending = new Promise<void>((resolve) => {
      release = resolve;
    });
    await page.route('**/api/v1/agents/*/message', async (route) => {
      await pending;
      return route.fulfill({ status: 202, json: { status: 'deferred' } });
    });
    await msg.click();
    await input.fill('deferred message');
    const started = page.waitForRequest('**/api/v1/agents/*/message');
    await input.press('Enter');
    await started;
    await page.keyboard.press('Escape');
    await expect(msg).toBeFocused();
    await page.locator('.agent-message[data-agent-id="' + agentB + '"]').click();
    await input.fill('keep this draft');
    release();
    await expect(page.getByText('Message for alpha-agent deferred')).toBeVisible();
    await expect(input).toHaveValue('keep this draft');
    await page.keyboard.press('Escape');
    await page.route('**/api/v1/agents/*/message', (route) =>
      route.fulfill({ json: { status: 'delivered', held: true } })
    );
    await msg.click();
    await input.fill('held message');
    await input.press('Enter');
    await expect(page.getByText('Message for alpha-agent held')).toBeVisible();
    await expect(msg).toBeFocused();
    await page.route('**/api/v1/agents/*/message', (route) =>
      route.fulfill({ status: 202, json: { status: 'ambiguous' } })
    );
    await msg.click();
    await input.fill('uncertain message');
    await input.press('Enter');
    await expect(page.getByText('Delivery to alpha-agent unconfirmed')).toBeVisible();
    await expect(msg).toBeFocused();
    expect(errors).toEqual([]);
  });
}

test('Display preferences still work when storage is unavailable', async ({ page }) => {
  const errors: string[] = [];
  page.on('pageerror', (e) => errors.push(e.message));
  await setupRows(page);
  await page.addInitScript(() => {
    const read = Storage.prototype.getItem.bind(localStorage);
    const write = Storage.prototype.setItem.bind(localStorage);
    const readSession = Storage.prototype.getItem.bind(sessionStorage);
    const writeSession = Storage.prototype.setItem.bind(sessionStorage);
    Storage.prototype.getItem = function (key: string): string | null {
      if (this === sessionStorage) return readSession(key);
      if (key === 'scion-agent-compact') throw new DOMException('Blocked', 'SecurityError');
      return read(key);
    };
    Storage.prototype.setItem = function (key: string, value: string): void {
      if (this === sessionStorage) return writeSession(key, value);
      if (key === 'scion-agent-colors') throw new DOMException('Full', 'QuotaExceededError');
      write(key, value);
    };
  });
  await page.goto('/agents', { waitUntil: 'domcontentloaded' });
  await expect(page.locator('.agent-list.compact')).toBeVisible();
  await expect(page.locator('.row-tools.colored').first()).toBeVisible();
  await page.locator('.agent-options sl-button').click();
  await page.locator('.agent-options [value="colors"]').click();
  await expect(page.locator('.row-tools.colored')).toHaveCount(0);
  expect(await page.evaluate(() => localStorage.getItem('scion-agent-colors'))).toBeNull();
  expect(errors).toEqual([]);
});

test('project list keeps suspended actions beside the status on phones', async ({ page }) => {
  const errors: string[] = [];
  page.on('pageerror', (e) => errors.push(e.message));
  await setupRows(page);
  await page.addInitScript(() => localStorage.setItem('scion-theme', 'dark'));
  await page.goto('/projects/' + projectId, { waitUntil: 'domcontentloaded' });
  const row = page.locator('tbody tr').filter({ has: page.locator('.agent-play[title="Resume"]') });
  const badge = row.locator('scion-status-badge');
  await expect(badge).toHaveAttribute('label', 'suspended · idle (idle)');
  await page.evaluate(() => document.fonts.ready);
  for (const width of [402, 390, 375, 360, 320]) {
    await page.setViewportSize({ width, height: 874 });
    await row.scrollIntoViewIfNeeded();
    const status = await badge.boundingBox();
    expect(status!.height).toBeLessThanOrEqual(44);
    const buttons = row.locator('.agent-message, .agent-terminal, .agent-play, .agent-more');
    await expect(buttons).toHaveCount(4);
    let previousRight = status!.x + status!.width;
    for (const button of await buttons.all()) {
      const box = await button.boundingBox();
      expect(box!.width).toBe(36);
      expect(box!.height).toBeGreaterThanOrEqual(44);
      expect(box!.x).toBeGreaterThanOrEqual(previousRight);
      previousRight = box!.x + box!.width;
      expect(Math.abs(box!.y + box!.height / 2 - status!.y - status!.height / 2)).toBeLessThan(5);
    }
  }
  expect(errors).toEqual([]);
});
