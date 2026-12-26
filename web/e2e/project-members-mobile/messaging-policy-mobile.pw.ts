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

import { test, expect, type Locator, type Page } from '@playwright/test';

import { PROJECT_ID, setupProjectMembersHub } from './mock-api.js';

interface Rect {
  left: number;
  right: number;
  top: number;
  bottom: number;
  width: number;
  height: number;
}

async function rectOf(locator: Locator): Promise<Rect> {
  const box = await locator.boundingBox();
  if (!box) throw new Error(`Expected bounding box for ${locator.toString()}`);
  return {
    left: box.x,
    right: box.x + box.width,
    top: box.y,
    bottom: box.y + box.height,
    width: box.width,
    height: box.height,
  };
}

interface OverflowMetrics {
  docScrollWidth: number;
  docClientWidth: number;
  mainScrollWidth: number;
  mainClientWidth: number;
  sectionScrollWidth: number;
  sectionClientWidth: number;
  groupWidth: number;
}

async function measureOverflow(page: Page, section: Locator): Promise<OverflowMetrics> {
  const [doc, sec] = await Promise.all([
    page.evaluate(() => ({
      scrollWidth: document.documentElement.scrollWidth,
      clientWidth: document.documentElement.clientWidth,
    })),
    section.evaluate((el) => {
      const group = el.querySelector('sl-radio-group');
      let node: Node | null = el;
      let mainEl: Element | null = null;
      while (node) {
        if (node instanceof Element && node.tagName === 'MAIN') {
          mainEl = node;
          break;
        }
        const parent: Node | null = node.parentNode;
        if (parent) {
          node = parent;
        } else if (node instanceof ShadowRoot) {
          node = node.host;
        } else {
          node = null;
        }
      }
      return {
        mainScrollWidth: mainEl?.scrollWidth ?? 0,
        mainClientWidth: mainEl?.clientWidth ?? 0,
        scrollWidth: el.scrollWidth,
        clientWidth: el.clientWidth,
        groupWidth: group ? Math.round(group.getBoundingClientRect().width) : 0,
      };
    }),
  ]);
  return {
    docScrollWidth: doc.scrollWidth,
    docClientWidth: doc.clientWidth,
    mainScrollWidth: sec.mainScrollWidth,
    mainClientWidth: sec.mainClientWidth,
    sectionScrollWidth: sec.scrollWidth,
    sectionClientWidth: sec.clientWidth,
    groupWidth: sec.groupWidth,
  };
}

function messagingSection(page: Page): Locator {
  return page
    .locator('scion-page-project-settings')
    .locator('.section', { hasText: 'Cross-Project Messaging' });
}

test.describe('Project Settings > Cross-Project Messaging responsive layout', () => {
  for (const width of [360, 390, 430] as const) {
    test.describe(`mobile ${width}px viewport`, () => {
      test.use({ viewport: { width, height: 844 } });

      test('stacks radio options vertically with no horizontal scroll and allows selection', async ({
        page,
      }) => {
        await setupProjectMembersHub(page, {
          messagingPolicy: {
            crossProjectInbound: 'none',
            hubCrossProjectEnabled: true,
            canManage: true,
          },
        });
        await page.goto(`/projects/${PROJECT_ID}/settings`, { waitUntil: 'domcontentloaded' });

        const section = messagingSection(page);
        await expect(section).toBeVisible({ timeout: 10_000 });

        const buttons = section.locator('sl-radio-button');
        await expect(buttons).toHaveCount(3);

        const metrics = await measureOverflow(page, section);
        expect(
          metrics.docScrollWidth,
          `document overflow at ${width}px: ${JSON.stringify(metrics)}`
        ).toBeLessThanOrEqual(metrics.docClientWidth + 1);
        expect(
          metrics.mainScrollWidth,
          `main overflow at ${width}px: ${JSON.stringify(metrics)}`
        ).toBeLessThanOrEqual(metrics.mainClientWidth + 1);
        expect(
          metrics.sectionScrollWidth,
          `section overflow at ${width}px: ${JSON.stringify(metrics)}`
        ).toBeLessThanOrEqual(metrics.sectionClientWidth + 1);

        const sectionRect = await rectOf(section);
        expect(sectionRect.right).toBeLessThanOrEqual(width + 1);

        const btnRects = [
          await rectOf(buttons.nth(0)),
          await rectOf(buttons.nth(1)),
          await rectOf(buttons.nth(2)),
        ];

        for (const r of btnRects) {
          expect(r.left).toBeGreaterThanOrEqual(sectionRect.left - 1);
          expect(r.right).toBeLessThanOrEqual(sectionRect.right + 1);
          expect(r.right).toBeLessThanOrEqual(width + 1);
        }

        // Stacked vertically: each option sits below the previous.
        expect(btnRects[1].top).toBeGreaterThanOrEqual(btnRects[0].bottom - 2);
        expect(btnRects[2].top).toBeGreaterThanOrEqual(btnRects[1].bottom - 2);

        // Select the second option and verify PUT + help text update.
        await buttons.nth(1).click();
        await expect(section).toContainText('Messaging policy saved.');
        await expect(section).toContainText(
          'Accepts messages from agents in other projects whose originating user is a current member of this project'
        );
      });
    });
  }

  test.describe('tablet 780px viewport (sidebar visible, narrow card)', () => {
    test.use({ viewport: { width: 780, height: 800 } });

    test('stacks radio options vertically without overflowing the narrowed card', async ({
      page,
    }) => {
      await setupProjectMembersHub(page, {
        messagingPolicy: {
          crossProjectInbound: 'none',
          hubCrossProjectEnabled: true,
          canManage: true,
        },
      });
      await page.goto(`/projects/${PROJECT_ID}/settings`, { waitUntil: 'domcontentloaded' });

      const section = messagingSection(page);
      await expect(section).toBeVisible({ timeout: 10_000 });

      const metrics = await measureOverflow(page, section);
      expect(metrics.docScrollWidth).toBeLessThanOrEqual(metrics.docClientWidth + 1);
      expect(metrics.mainScrollWidth).toBeLessThanOrEqual(metrics.mainClientWidth + 1);
      expect(metrics.sectionScrollWidth).toBeLessThanOrEqual(metrics.sectionClientWidth + 1);

      const sectionRect = await rectOf(section);
      const buttons = section.locator('sl-radio-button');
      for (let i = 0; i < 3; i++) {
        const r = await rectOf(buttons.nth(i));
        expect(r.left).toBeGreaterThanOrEqual(sectionRect.left - 1);
        expect(r.right).toBeLessThanOrEqual(sectionRect.right + 1);
      }
    });
  });

  test.describe('desktop 1280px viewport', () => {
    test.use({ viewport: { width: 1280, height: 800 } });

    test('keeps desktop horizontal segmented radio button row unchanged', async ({ page }) => {
      await setupProjectMembersHub(page, {
        messagingPolicy: {
          crossProjectInbound: 'none',
          hubCrossProjectEnabled: true,
          canManage: true,
        },
      });
      await page.goto(`/projects/${PROJECT_ID}/settings`, { waitUntil: 'domcontentloaded' });

      const section = messagingSection(page);
      await expect(section).toBeVisible({ timeout: 10_000 });

      const metrics = await measureOverflow(page, section);
      expect(metrics.docScrollWidth).toBeLessThanOrEqual(metrics.docClientWidth + 1);
      expect(metrics.mainScrollWidth).toBeLessThanOrEqual(metrics.mainClientWidth + 1);
      expect(metrics.sectionScrollWidth).toBeLessThanOrEqual(metrics.sectionClientWidth + 1);

      const buttons = section.locator('sl-radio-button');
      const [b0, b1, b2] = [
        await rectOf(buttons.nth(0)),
        await rectOf(buttons.nth(1)),
        await rectOf(buttons.nth(2)),
      ];

      // Horizontal single row: tops align and each sits to the right of the previous.
      expect(Math.abs(b1.top - b0.top)).toBeLessThanOrEqual(2);
      expect(Math.abs(b2.top - b0.top)).toBeLessThanOrEqual(2);
      expect(b1.left).toBeGreaterThanOrEqual(b0.right - 2);
      expect(b2.left).toBeGreaterThanOrEqual(b1.right - 2);
    });
  });

  test.describe('disabled and saving states at 390px', () => {
    test.use({ viewport: { width: 390, height: 844 } });

    test('renders disabled options and read-only notice when user lacks manage permission', async ({
      page,
    }) => {
      await setupProjectMembersHub(page, {
        messagingPolicy: {
          crossProjectInbound: 'members',
          hubCrossProjectEnabled: true,
          canManage: false,
        },
      });
      await page.goto(`/projects/${PROJECT_ID}/settings`, { waitUntil: 'domcontentloaded' });

      const section = messagingSection(page);
      await expect(section).toBeVisible({ timeout: 10_000 });
      await expect(section).toContainText('Only project owners can change the messaging policy.');

      const buttons = section.locator('sl-radio-button');
      for (let i = 0; i < 3; i++) {
        await expect(buttons.nth(i)).toHaveAttribute('disabled', '');
      }

      const metrics = await measureOverflow(page, section);
      expect(metrics.docScrollWidth).toBeLessThanOrEqual(metrics.docClientWidth + 1);
      expect(metrics.mainScrollWidth).toBeLessThanOrEqual(metrics.mainClientWidth + 1);
      expect(metrics.sectionScrollWidth).toBeLessThanOrEqual(metrics.sectionClientWidth + 1);
    });

    test('disables options while saving and re-enables after save completes', async ({ page }) => {
      await setupProjectMembersHub(page, {
        messagingPolicy: {
          crossProjectInbound: 'none',
          hubCrossProjectEnabled: true,
          canManage: true,
          putDelayMs: 400,
        },
      });
      await page.goto(`/projects/${PROJECT_ID}/settings`, { waitUntil: 'domcontentloaded' });

      const section = messagingSection(page);
      await expect(section).toBeVisible({ timeout: 10_000 });

      const buttons = section.locator('sl-radio-button');
      await buttons.nth(2).click();

      // While PUT is in-flight, all radio buttons are disabled.
      for (let i = 0; i < 3; i++) {
        await expect(buttons.nth(i)).toHaveAttribute('disabled', '');
      }

      // After PUT resolves, options re-enable and success notice is shown.
      await expect(section).toContainText('Messaging policy saved.');
      for (let i = 0; i < 3; i++) {
        await expect(buttons.nth(i)).not.toHaveAttribute('disabled', '');
      }
    });
  });
});
