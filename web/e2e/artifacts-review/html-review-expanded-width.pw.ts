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
 * Real-browser Chromium E2E coverage for expanded HTML Review full-width
 * layout across wide and narrow viewports (ptone/scion#12913):
 * - Both entry paths: in-place Expand review AND Open in new tab (?review=expanded)
 * - 1440x900 and 1920x1080 CSS px edge alignment for toolbar, iframe, and Discussion rail
 * - Live resize while expanded (1440 -> 1920 -> 1440)
 * - Centered fixed-width, fluid, and explicitly left-aligned authored HTML layouts
 * - Preservation of iframe instance (no reload), scroll position, draft, active thread,
 *   and marker alignment across expand and exit
 * - Narrow-screen drawer and overflow checks at 390, 960, and 961 CSS px (#12135)
 */

import { readFileSync } from 'node:fs';
import { dirname, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';

import { expect, test } from '@playwright/test';
import type { Page } from '@playwright/test';

import { admin, collectPageErrors, createProject, openArtifact, publish } from './fixtures.js';

const HERE = dirname(fileURLToPath(import.meta.url));
const KIT_DIR = resolve(HERE, '../../../pkg/artifacts/testdata/html-review');

async function setHtmlReviewsExperiment(value: boolean | null): Promise<void> {
  const read = await admin('GET', '/api/v1/admin/experiments');
  expect(read.status).toBe(200);
  const revision = (read.body as { revision: number }).revision;
  const put = await admin('PUT', '/api/v1/admin/experiments', {
    overrides: { 'hub.artifacts_html_reviews': value },
    expected_revision: revision,
  });
  expect(put.status).toBe(200);
}

interface ExpandedGeometry {
  usableWidth: number;
  scrollWidth: number;
  hostLeft: number;
  hostRight: number;
  toolbarLeft: number;
  toolbarRight: number;
  frameBoxLeft: number;
  frameBoxRight: number;
  iframeLeft: number;
  iframeRight: number;
  iframeWidth: number;
  railLeft: number;
  railRight: number;
  railWidth: number;
  gutterOverflowY: string;
}

async function readExpandedGeometry(page: Page): Promise<ExpandedGeometry> {
  const usableWidth = await page.evaluate(() => document.documentElement.clientWidth);
  const scrollWidth = await page.evaluate(() => document.documentElement.scrollWidth);
  const hostBox = (await page.locator('scion-page-artifact-detail').boundingBox())!;
  const toolbarBox = (await page.locator('.html-expanded-toolbar').boundingBox())!;
  const untrustedBox = (await page.locator('.untrusted').boundingBox())!;
  const iframeBox = (await page.locator('.untrusted iframe').boundingBox())!;
  const railBox = (await page.locator('.html-review-rail').boundingBox())!;
  const gutterOverflowY = await page
    .locator('scion-html-review-panel .gutter')
    .evaluate((el) => getComputedStyle(el).overflowY);

  return {
    usableWidth,
    scrollWidth,
    hostLeft: hostBox.x,
    hostRight: hostBox.x + hostBox.width,
    toolbarLeft: toolbarBox.x,
    toolbarRight: toolbarBox.x + toolbarBox.width,
    frameBoxLeft: untrustedBox.x,
    frameBoxRight: untrustedBox.x + untrustedBox.width,
    iframeLeft: iframeBox.x,
    iframeRight: iframeBox.x + iframeBox.width,
    iframeWidth: iframeBox.width,
    railLeft: railBox.x,
    railRight: railBox.x + railBox.width,
    railWidth: railBox.width,
    gutterOverflowY,
  };
}

function assertFullWidthExpanded(g: ExpandedGeometry, label: string): void {
  expect(g.scrollWidth, `${label}: no horizontal overflow`).toBeLessThanOrEqual(g.usableWidth + 1);
  expect(g.hostLeft, `${label}: host flush left`).toBeLessThanOrEqual(1);
  expect(g.hostRight, `${label}: host flush right`).toBeGreaterThanOrEqual(g.usableWidth - 1);
  expect(g.toolbarLeft, `${label}: toolbar flush left`).toBeLessThanOrEqual(1);
  expect(g.toolbarRight, `${label}: toolbar flush right`).toBeGreaterThanOrEqual(g.usableWidth - 1);
  expect(g.frameBoxLeft, `${label}: document frame flush left`).toBeLessThanOrEqual(1);
  expect(g.railRight, `${label}: Discussion rail flush right`).toBeGreaterThanOrEqual(
    g.usableWidth - 1
  );
  expect(
    Math.abs(g.frameBoxRight - g.railLeft),
    `${label}: no blank gap between document frame and Discussion rail`
  ).toBeLessThanOrEqual(1);
  expect(
    Math.abs(g.iframeWidth - (g.frameBoxRight - g.frameBoxLeft)),
    `${label}: iframe fills document frame width`
  ).toBeLessThanOrEqual(3);
  expect(['auto', 'scroll'], `${label}: Discussion gutter independently scrollable`).toContain(
    g.gutterOverflowY
  );
}

function buildFluidHtml(): string {
  return `<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <title>Fluid Layout Fixture</title>
  <style>
    *, *::before, *::after { box-sizing: border-box; }
    body { margin: 0; padding: 16px; font-family: system-ui, sans-serif; }
    main { width: 100%; max-width: none; background: #f8fafc; padding: 16px; }
    section { padding: 12px; border: 1px solid #cbd5e1; }
  </style>
</head>
<body>
  <main data-review-id="fluid-main" tabindex="0">
    <section data-review-id="fluid-section" tabindex="0">
      <h1>Fluid Wide Report</h1>
      <p>Full-width fluid content that expands with the document pane.</p>
    </section>
  </main>
  <script src="./scion-review-helper.js"></script>
</body>
</html>`;
}

function buildLeftAlignedHtml(): string {
  return `<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <title>Left-Aligned Fixed Layout Fixture</title>
  <style>
    *, *::before, *::after { box-sizing: border-box; }
    body { margin: 0; padding: 16px; font-family: system-ui, sans-serif; }
    main { width: 640px; max-width: 100%; margin: 0; background: #f8fafc; padding: 16px; }
    section { padding: 12px; border: 1px solid #cbd5e1; }
  </style>
</head>
<body>
  <main data-review-id="left-main" tabindex="0">
    <section data-review-id="left-section" tabindex="0">
      <h1>Left-Aligned Fixed Report</h1>
      <p>Explicitly left-aligned fixed-width authored layout.</p>
    </section>
  </main>
  <script src="./scion-review-helper.js"></script>
</body>
</html>`;
}

test.describe('Expanded HTML review full-width layout (#12913)', () => {
  test.describe.configure({ mode: 'serial' });

  let projectId = '';
  let centeredArtifactId = '';
  let centeredSeq = 0;
  let fluidArtifactId = '';
  let fluidSeq = 0;
  let leftArtifactId = '';
  let leftSeq = 0;
  const errors: string[] = [];

  test.afterEach(() => {
    const found = errors.splice(0);
    expect(found, 'no page errors or review console errors').toEqual([]);
  });

  test.beforeAll(async () => {
    await setHtmlReviewsExperiment(true);
    projectId = await createProject(`html-review-12913-${Date.now()}`);

    const helperJs = readFileSync(resolve(KIT_DIR, 'scion-review-helper.js'));
    const reviewCss = readFileSync(resolve(KIT_DIR, 'scion-review.css'));
    const indexHtml = readFileSync(resolve(KIT_DIR, 'index.html'));
    const detailsHtml = readFileSync(resolve(KIT_DIR, 'details.html'));
    const reviewJson = readFileSync(resolve(KIT_DIR, 'scion-review.json'));

    // Add tall filler to centered HTML so iframe scrolling is guaranteed at 900px/1080px heights.
    const tallCenteredHtml = Buffer.from(
      indexHtml
        .toString('utf8')
        .replace(
          '</main>',
          '<section class="card" style="min-height: 1400px;"><h2>Extended Appendix</h2><p>Scrollable content for state preservation checks.</p></section></main>'
        )
    );

    const pubCentered = await publish({
      project: projectId,
      title: 'Centered Fixed-Width Proposal 12913',
      entry: 'index.html',
      files: {
        'index.html': tallCenteredHtml,
        'details.html': detailsHtml,
        'scion-review-helper.js': helperJs,
        'scion-review.css': reviewCss,
        'scion-review.json': reviewJson,
      },
    });
    centeredArtifactId = pubCentered.id;
    centeredSeq = pubCentered.seq;

    const pubFluid = await publish({
      project: projectId,
      title: 'Fluid Layout Report 12913',
      entry: 'index.html',
      files: {
        'index.html': Buffer.from(buildFluidHtml()),
        'scion-review-helper.js': helperJs,
        'scion-review.json': Buffer.from(
          JSON.stringify({
            targets: [
              { tag: 'fluid-main', file: 'index.html', label: 'Fluid main' },
              { tag: 'fluid-section', file: 'index.html', label: 'Fluid section' },
            ],
          })
        ),
      },
    });
    fluidArtifactId = pubFluid.id;
    fluidSeq = pubFluid.seq;

    const pubLeft = await publish({
      project: projectId,
      title: 'Left-Aligned Layout Report 12913',
      entry: 'index.html',
      files: {
        'index.html': Buffer.from(buildLeftAlignedHtml()),
        'scion-review-helper.js': helperJs,
        'scion-review.json': Buffer.from(
          JSON.stringify({
            targets: [
              { tag: 'left-main', file: 'index.html', label: 'Left main' },
              { tag: 'left-section', file: 'index.html', label: 'Left section' },
            ],
          })
        ),
      },
    });
    leftArtifactId = pubLeft.id;
    leftSeq = pubLeft.seq;
  });

  test.afterAll(async () => {
    await setHtmlReviewsExperiment(null);
  });

  test('centered fixed-width page: 1440 & 1920 edges, equal gutters, state preservation across expand/exit, and new-tab parity', async ({
    page,
    context,
  }) => {
    collectPageErrors(page, errors);
    await page.setViewportSize({ width: 1440, height: 900 });
    await openArtifact(page, projectId, centeredArtifactId);

    const frame = page.frameLocator('.untrusted iframe');
    await expect(frame.locator('[data-review-id="pricing-annual"]')).toBeVisible();

    // Turn Review on.
    await page.locator('.html-review-toggle').click();
    await expect(page.locator('scion-html-review-panel .gutter')).toContainText('Open threads');

    // Submit one shared thread on pricing-annual and open it as active thread.
    const noteDialog = page.locator('scion-review-note-dialog');
    const noteTextarea = noteDialog.locator('textarea, sl-textarea textarea').first();
    await frame
      .locator('[data-review-id="pricing-annual"]')
      .click({ button: 'right', position: { x: 8, y: 8 } });
    await expect(noteTextarea).toBeVisible();
    await noteTextarea.fill('Shared annual pricing thread');
    await noteDialog.locator('sl-button[variant="primary"]').click();
    await page
      .locator('scion-html-review-panel .toolbar')
      .getByRole('button', { name: /^Submit 1$/ })
      .click();
    await page.locator('scion-review-submit-dialog sl-button[variant="primary"]').click();
    await expect(page.locator('scion-html-review-panel [data-pending-id]')).toHaveCount(0);

    // Save a private draft on pricing-monthly so both active thread and draft exist.
    await frame
      .locator('[data-review-id="pricing-monthly"]')
      .click({ button: 'right', position: { x: 8, y: 8 } });
    await expect(noteTextarea).toBeVisible();
    await noteTextarea.fill('Private monthly draft note');
    await noteDialog.locator('sl-button[variant="primary"]').click();
    await expect(
      page.locator('.html-comment-bubble[data-bubble-id="tag:pricing-monthly"]')
    ).toBeVisible();

    // Open the submitted thread so active thread state is set.
    const annualCard = page.locator('scion-html-review-panel [data-thread-id]', {
      hasText: 'Shared annual pricing thread',
    });
    await annualCard.click();
    await expect(page.locator('scion-html-review-panel [data-active-thread]')).toBeVisible();

    // Scroll iframe and tag the iframe DOM element to prove no reload occurs.
    const iframeHandle = await page.locator('.untrusted iframe').elementHandle();
    await page.locator('.untrusted iframe').evaluate((el) => {
      (el as HTMLIFrameElement & { __scionSameNode?: boolean }).__scionSameNode = true;
    });
    await frame.locator('main').evaluate(() => {
      window.scrollTo(0, 220);
    });
    const scrollBefore = await frame.locator('main').evaluate(() => window.scrollY);
    expect(scrollBefore).toBeGreaterThanOrEqual(200);

    // Expand in-place at 1440x900.
    await page.locator('.html-expand-toggle').click();
    await expect(page.locator('.html-expanded-toolbar')).toBeVisible();
    await expect(page.locator('scion-header')).toBeHidden();

    // Same iframe DOM node, scroll position, active thread, and private draft preserved.
    const sameNode = await page
      .locator('.untrusted iframe')
      .evaluate((el) => (el as HTMLIFrameElement & { __scionSameNode?: boolean }).__scionSameNode);
    expect(sameNode).toBe(true);
    expect(iframeHandle).toBeTruthy();

    const scrollExpanded = await frame.locator('main').evaluate(() => window.scrollY);
    expect(scrollExpanded).toBeGreaterThanOrEqual(150);
    expect(Math.abs(scrollExpanded - scrollBefore)).toBeLessThanOrEqual(40);
    await expect(page.locator('scion-html-review-panel [data-active-thread]')).toBeVisible();
    await expect(
      page.locator('.html-comment-bubble[data-bubble-id="tag:pricing-monthly"]')
    ).toBeVisible();

    // Assert 1440x900 full-width geometry and centered fixed-width equal gutters.
    const g1440 = await readExpandedGeometry(page);
    assertFullWidthExpanded(g1440, 'centered in-place 1440');

    const centered1440 = await frame.locator('main').evaluate((el) => {
      const r = el.getBoundingClientRect();
      return { width: r.width, left: r.left, rightGap: window.innerWidth - r.right };
    });
    expect(Math.abs(centered1440.width - 820)).toBeLessThanOrEqual(2);
    expect(Math.abs(centered1440.left - centered1440.rightGap)).toBeLessThanOrEqual(2);

    // Assert marker/bubble alignment with pricing-monthly inside the expanded iframe.
    await frame.locator('[data-review-id="pricing-monthly"]').scrollIntoViewIfNeeded();
    const monthlyTargetBox = (await frame
      .locator('[data-review-id="pricing-monthly"]')
      .boundingBox())!;
    const monthlyBubbleBox = (await page
      .locator('.html-comment-bubble[data-bubble-id="tag:pricing-monthly"]')
      .boundingBox())!;
    expect(monthlyBubbleBox.x).toBeGreaterThanOrEqual(monthlyTargetBox.x - 40);
    expect(monthlyBubbleBox.x).toBeLessThanOrEqual(
      monthlyTargetBox.x + monthlyTargetBox.width + 40
    );
    expect(monthlyBubbleBox.y).toBeGreaterThanOrEqual(monthlyTargetBox.y - 40);
    expect(monthlyBubbleBox.y).toBeLessThanOrEqual(
      monthlyTargetBox.y + monthlyTargetBox.height + 40
    );

    // Resize live to 1920x1080 while expanded.
    await page.setViewportSize({ width: 1920, height: 1080 });
    const g1920 = await readExpandedGeometry(page);
    assertFullWidthExpanded(g1920, 'centered in-place 1920');
    expect(g1920.iframeWidth).toBeGreaterThan(g1440.iframeWidth + 400);

    const centered1920 = await frame.locator('main').evaluate((el) => {
      const r = el.getBoundingClientRect();
      return { width: r.width, left: r.left, rightGap: window.innerWidth - r.right };
    });
    expect(Math.abs(centered1920.width - 820)).toBeLessThanOrEqual(2);
    expect(Math.abs(centered1920.left - centered1920.rightGap)).toBeLessThanOrEqual(2);

    // Resize back to 1440x900 and exit expanded view -> ordinary sizing restored without reload.
    await page.setViewportSize({ width: 1440, height: 900 });
    const g1440Back = await readExpandedGeometry(page);
    assertFullWidthExpanded(g1440Back, 'centered in-place 1440 after resize');

    await page.locator('.html-exit-expanded').click();
    await expect(page.locator('.html-expanded-toolbar')).toHaveCount(0);
    await expect(page.locator('scion-header')).toBeVisible();
    await expect(page.locator('scion-html-review-panel [data-active-thread]')).toBeVisible();

    const sameNodeAfterExit = await page
      .locator('.untrusted iframe')
      .evaluate((el) => (el as HTMLIFrameElement & { __scionSameNode?: boolean }).__scionSameNode);
    expect(sameNodeAfterExit).toBe(true);

    const ordinaryHostBox = (await page.locator('scion-page-artifact-detail').boundingBox())!;
    expect(ordinaryHostBox.width).toBeLessThanOrEqual(1200 + 49);

    // Entry path B: Open in new tab (?review=expanded) at 1440 and 1920.
    const newTabHref = await page.locator('.html-open-new-tab').getAttribute('href');
    expect(newTabHref).toContain(`/v/${centeredSeq}?review=expanded`);

    const newTab = await context.newPage();
    collectPageErrors(newTab, errors);
    await newTab.setViewportSize({ width: 1440, height: 900 });
    await newTab.goto(new URL(newTabHref!, page.url()).toString(), {
      waitUntil: 'domcontentloaded',
    });
    await expect(newTab.locator('.html-expanded-toolbar')).toBeVisible();
    await expect(newTab.locator('scion-html-review-panel .gutter')).toBeVisible();

    const nt1440 = await readExpandedGeometry(newTab);
    assertFullWidthExpanded(nt1440, 'centered new-tab 1440');

    await newTab.setViewportSize({ width: 1920, height: 1080 });
    const nt1920 = await readExpandedGeometry(newTab);
    assertFullWidthExpanded(nt1920, 'centered new-tab 1920');
    await newTab.close();
  });

  test('fluid page grows with expanded pane and left-aligned fixed page preserves left alignment in both paths', async ({
    page,
    context,
  }) => {
    collectPageErrors(page, errors);

    // 1. Fluid page: in-place expand + resize 1440 -> 1920 + new-tab path.
    await page.setViewportSize({ width: 1440, height: 900 });
    await openArtifact(page, projectId, fluidArtifactId);
    const fluidFrame = page.frameLocator('.untrusted iframe');
    await expect(fluidFrame.locator('[data-review-id="fluid-main"]')).toBeVisible();

    await page.locator('.html-review-toggle').click();
    await expect(page.locator('scion-html-review-panel .gutter')).toContainText('Open threads');
    const fluidOrdinaryWidth = await fluidFrame
      .locator('main')
      .evaluate((el) => el.getBoundingClientRect().width);

    await page.locator('.html-expand-toggle').click();
    await expect(page.locator('.html-expanded-toolbar')).toBeVisible();

    const fluidG1440 = await readExpandedGeometry(page);
    assertFullWidthExpanded(fluidG1440, 'fluid in-place 1440');
    const fluidWidth1440 = await fluidFrame
      .locator('main')
      .evaluate((el) => el.getBoundingClientRect().width);
    expect(fluidWidth1440).toBeGreaterThan(fluidOrdinaryWidth + 200);
    // Body has 16px padding on each side (32px total).
    expect(Math.abs(fluidWidth1440 - (fluidG1440.iframeWidth - 32))).toBeLessThanOrEqual(4);

    await page.setViewportSize({ width: 1920, height: 1080 });
    const fluidG1920 = await readExpandedGeometry(page);
    assertFullWidthExpanded(fluidG1920, 'fluid in-place 1920');
    const fluidWidth1920 = await fluidFrame
      .locator('main')
      .evaluate((el) => el.getBoundingClientRect().width);
    expect(fluidWidth1920).toBeGreaterThan(fluidWidth1440 + 400);
    expect(Math.abs(fluidWidth1920 - (fluidG1920.iframeWidth - 32))).toBeLessThanOrEqual(4);

    const fluidNewTab = await context.newPage();
    collectPageErrors(fluidNewTab, errors);
    await fluidNewTab.setViewportSize({ width: 1920, height: 1080 });
    await fluidNewTab.goto(
      new URL(
        `/projects/${projectId}/artifacts/${fluidArtifactId}/v/${fluidSeq}?review=expanded`,
        page.url()
      ).toString(),
      { waitUntil: 'domcontentloaded' }
    );
    await expect(fluidNewTab.locator('.html-expanded-toolbar')).toBeVisible();
    const fluidNt1920 = await readExpandedGeometry(fluidNewTab);
    assertFullWidthExpanded(fluidNt1920, 'fluid new-tab 1920');
    await fluidNewTab.close();

    // 2. Explicitly left-aligned fixed-width page (640px).
    await page.setViewportSize({ width: 1440, height: 900 });
    await openArtifact(page, projectId, leftArtifactId);
    const leftFrame = page.frameLocator('.untrusted iframe');
    await expect(leftFrame.locator('[data-review-id="left-main"]')).toBeVisible();

    await page.locator('.html-review-toggle').click();
    await expect(page.locator('scion-html-review-panel .gutter')).toContainText('Open threads');
    await page.locator('.html-expand-toggle').click();
    await expect(page.locator('.html-expanded-toolbar')).toBeVisible();

    const leftG1440 = await readExpandedGeometry(page);
    assertFullWidthExpanded(leftG1440, 'left-aligned in-place 1440');
    const leftMetrics = await leftFrame.locator('main').evaluate((el) => {
      const r = el.getBoundingClientRect();
      return { width: r.width, left: r.left, rightGap: window.innerWidth - r.right };
    });
    expect(Math.abs(leftMetrics.width - 640)).toBeLessThanOrEqual(2);
    expect(Math.abs(leftMetrics.left - 16)).toBeLessThanOrEqual(2);
    expect(leftMetrics.rightGap).toBeGreaterThan(200);

    const leftNewTab = await context.newPage();
    collectPageErrors(leftNewTab, errors);
    await leftNewTab.setViewportSize({ width: 1440, height: 900 });
    await leftNewTab.goto(
      new URL(
        `/projects/${projectId}/artifacts/${leftArtifactId}/v/${leftSeq}?review=expanded`,
        page.url()
      ).toString(),
      { waitUntil: 'domcontentloaded' }
    );
    await expect(leftNewTab.locator('.html-expanded-toolbar')).toBeVisible();
    const leftNt1440 = await readExpandedGeometry(leftNewTab);
    assertFullWidthExpanded(leftNt1440, 'left-aligned new-tab 1440');
    await leftNewTab.close();
  });

  test('narrow-screen drawer and overflow boundary checks at 390, 960, and 961 CSS px', async ({
    page,
  }) => {
    collectPageErrors(page, errors);
    await page.setViewportSize({ width: 960, height: 900 });
    await openArtifact(page, projectId, centeredArtifactId);

    await page.locator('.html-review-toggle').click();
    await expect(page.locator('scion-html-review-panel')).toHaveCount(1);
    await page.locator('.html-expand-toggle').click();
    await expect(page.locator('.html-expanded-toolbar')).toBeVisible();

    for (const width of [390, 960]) {
      await page.setViewportSize({ width, height: 844 });
      const usable = await page.evaluate(() => document.documentElement.clientWidth);
      const scrollWidth = await page.evaluate(() => document.documentElement.scrollWidth);
      expect(scrollWidth, `expanded ${width}px: no horizontal overflow`).toBeLessThanOrEqual(
        usable + 1
      );

      const toolbarBox = (await page.locator('.html-expanded-toolbar').boundingBox())!;
      expect(toolbarBox.x, `expanded ${width}px: toolbar flush left`).toBeLessThanOrEqual(1);
      expect(
        toolbarBox.x + toolbarBox.width,
        `expanded ${width}px: toolbar flush right`
      ).toBeGreaterThanOrEqual(usable - 1);

      const sheetToggle = page.locator('.html-rail-sheet-toggle');
      await expect(sheetToggle, `expanded ${width}px: drawer toggle visible`).toBeVisible();
      await expect(
        page.locator('.html-review-rail.sheet-open'),
        `expanded ${width}px: drawer starts closed`
      ).toHaveCount(0);

      await sheetToggle.click();
      await expect(
        page.locator('.html-review-rail.sheet-open'),
        `expanded ${width}px: drawer opens`
      ).toBeVisible();
      await page.keyboard.press('Escape');
      await expect(
        page.locator('.html-review-rail.sheet-open'),
        `expanded ${width}px: drawer dismisses on Escape`
      ).toHaveCount(0);
    }

    // 961px crosses the breakpoint back to inline right-docked Discussion rail.
    await page.setViewportSize({ width: 961, height: 900 });
    await expect(page.locator('.html-rail-sheet-toggle')).toBeHidden();
    const g961 = await readExpandedGeometry(page);
    assertFullWidthExpanded(g961, 'expanded 961px');
  });
});
