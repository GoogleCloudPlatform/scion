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
 * Real-browser E2E coverage for HTML artifact visible feedback, persistent
 * inline marks/bubbles, expanded in-place layout, and review-aware Open in new
 * tab (ptone/scion#12091).
 */

import { readFileSync } from 'node:fs';
import { dirname, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';

import { expect, test } from '@playwright/test';
import type { Locator, Page } from '@playwright/test';

import { admin, createProject, openArtifact, publish } from './fixtures.js';

const HERE = dirname(fileURLToPath(import.meta.url));
const KIT_DIR = resolve(HERE, '../../../pkg/artifacts/testdata/html-review');

async function scrollFrameTargetIntoView(page: Page, target: Locator): Promise<void> {
  await target.scrollIntoViewIfNeeded();
  // Let Chromium commit the parent scroll container's compositor frame so the
  // sandboxed OOPIF hit-test rect matches the post-scroll coordinates before
  // dispatching pointer input.
  await page.evaluate(
    () =>
      new Promise<void>((resolve) =>
        requestAnimationFrame(() => requestAnimationFrame(() => resolve()))
      )
  );
}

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

test.describe('HTML review visible feedback and expanded layout (#12091)', () => {
  let projectId = '';
  let artifactId = '';
  let seq = 0;

  test.beforeAll(async () => {
    await setHtmlReviewsExperiment(true);
    projectId = await createProject(`html-review-12091-${Date.now()}`);
    const helperJs = readFileSync(resolve(KIT_DIR, 'scion-review-helper.js'));
    const reviewCss = readFileSync(resolve(KIT_DIR, 'scion-review.css'));
    const indexHtml = readFileSync(resolve(KIT_DIR, 'index.html'));
    const detailsHtml = readFileSync(resolve(KIT_DIR, 'details.html'));
    const reviewJson = readFileSync(resolve(KIT_DIR, 'scion-review.json'));

    const pub = await publish({
      project: projectId,
      title: 'Quarterly Proposal 12091',
      entry: 'index.html',
      files: {
        'index.html': indexHtml,
        'details.html': detailsHtml,
        'scion-review-helper.js': helperJs,
        'scion-review.css': reviewCss,
        'scion-review.json': reviewJson,
      },
    });
    artifactId = pub.id;
    seq = pub.seq;
  });

  test.afterAll(async () => {
    await setHtmlReviewsExperiment(null);
  });

  test('persistent marks, bubbles, interactions, Show feedback, Expand review, and review-aware Open in new tab', async ({
    page,
    context,
  }) => {
    await openArtifact(page, projectId, artifactId);

    const frameLocator = page.frameLocator('.untrusted iframe');
    await expect(frameLocator.locator('[data-review-id="pricing-annual"]')).toBeVisible();

    // 1. Review OFF: Open in new tab points to standalone view URL; right-click does not open composer.
    const openNewTabOff = page.locator('.html-open-new-tab');
    await expect(openNewTabOff).toBeVisible();
    const standaloneHref = await openNewTabOff.getAttribute('href');
    expect(standaloneHref).toContain('/api/v1/artifacts/view/');
    expect(await openNewTabOff.getAttribute('rel')).toBe('noopener noreferrer');

    await frameLocator.locator('[data-review-id="pricing-annual"]').click({ button: 'right' });
    await expect(page.locator('scion-html-review-panel')).toHaveCount(0);

    // Standalone view is view-only: right-click does not open any Scion composer.
    const standalonePage = await context.newPage();
    await standalonePage.goto(new URL(standaloneHref!, page.url()).toString(), {
      waitUntil: 'domcontentloaded',
    });
    await expect(standalonePage.locator('[data-review-id="pricing-annual"]')).toBeVisible();
    await standalonePage.locator('[data-review-id="pricing-annual"]').click({ button: 'right' });
    await expect(standalonePage.locator('scion-review-note-dialog')).toHaveCount(0);
    await standalonePage.close();

    // 2. Enable Review mode -> prominent Add comment, Show feedback, Expand review appear.
    await page.locator('.html-review-toggle').click();
    await expect(page.locator('scion-html-review-panel')).toBeVisible();
    await expect(page.locator('.html-toolbar-add-comment')).toBeVisible();
    await expect(page.locator('.html-show-feedback-toggle')).toHaveAttribute(
      'aria-pressed',
      'true'
    );
    await expect(page.locator('.html-expand-toggle')).toBeVisible();

    // Review ON: Open in new tab points to pinned expanded review route with no capability token.
    const reviewNewTabHref = await page.locator('.html-open-new-tab').getAttribute('href');
    expect(reviewNewTabHref).toBe(
      `/projects/${projectId}/artifacts/${artifactId}/v/${seq}?review=expanded`
    );
    expect(reviewNewTabHref).not.toContain('/api/v1/artifacts/view/');

    // Helper becomes ready and discussion finishes loading.
    await expect(page.locator('.html-toolbar-add-comment')).toContainText('Add comment');
    await expect(page.locator('scion-html-review-panel .gutter')).toContainText('Open threads');
    const annualTarget = frameLocator.locator('[data-review-id="pricing-annual"]');
    await scrollFrameTargetIntoView(page, annualTarget);
    await annualTarget.click({ button: 'right', position: { x: 8, y: 8 } });

    const noteDialog = page.locator('scion-review-note-dialog');
    const noteTextarea = noteDialog.locator('textarea, sl-textarea textarea').first();
    await expect(noteTextarea).toBeVisible();
    await noteTextarea.fill('Annual plan looks great');
    await noteDialog.locator('sl-button[variant="primary"]').click();

    // Immediately after private save, persistent private bubble appears on pricing-annual.
    const annualBubble = page.locator('.html-comment-bubble[data-bubble-id="tag:pricing-annual"]');
    await expect(annualBubble).toBeVisible();
    await expect(annualBubble).toHaveAttribute('data-private-count', '1');
    await expect(annualBubble).toHaveAttribute('data-shared-count', '0');

    // 3. Toolbar Add comment -> click untagged callout -> save private draft -> dashed untagged outline + bubble.
    await page.locator('.html-toolbar-add-comment').click();
    await expect(page.locator('.html-toolbar-add-comment')).toContainText('Click an element');
    await frameLocator.locator('.callout h2').click();
    await expect(noteTextarea).toBeVisible();
    await noteTextarea.fill('Consider tagging this callout');
    await noteDialog.locator('sl-button[variant="primary"]').click();
    await expect(noteTextarea).toBeHidden();

    await expect(page.locator('.html-mark-box.untagged.private').first()).toBeVisible();

    // 3b. Drag-select multiline text inside monthly plan paragraph -> click floating Add comment -> save -> persistent text mark.
    const monthlyP = frameLocator.locator('[data-review-id="pricing-monthly"] p').first();
    await monthlyP.scrollIntoViewIfNeeded();
    const mpBox = (await monthlyP.boundingBox())!;
    await page.mouse.move(mpBox.x + 12, mpBox.y + 10);
    await page.mouse.down();
    await page.mouse.move(mpBox.x + mpBox.width - 24, mpBox.y + mpBox.height - 10, { steps: 8 });
    await page.mouse.up();
    const floatingAdd = page.locator('.html-floating-add-btn');
    await expect(floatingAdd).toBeVisible();
    await floatingAdd.click();
    const choiceCard = page.locator('scion-html-review-panel .card.choice');
    if (await choiceCard.isVisible()) {
      await choiceCard.locator('sl-button').first().click();
    }
    await expect(noteTextarea).toBeVisible();
    await noteTextarea.fill('Verify monthly seat pricing text');
    await noteDialog.locator('sl-button[variant="primary"]').click();
    await expect(page.locator('.html-mark-box.text.private').first()).toBeVisible();

    // 4. Submit pending items -> private marks replaced with shared marks without duplicates.
    await page
      .locator('scion-html-review-panel .toolbar')
      .getByRole('button', { name: /^Submit \d+$/ })
      .click();
    const submitBtn = page
      .locator('scion-review-submit-dialog')
      .locator('sl-button[variant="primary"]');
    await expect(submitBtn).toBeVisible();
    await submitBtn.click();

    await expect(annualBubble).toHaveAttribute('data-shared-count', '1');
    await expect(annualBubble).toHaveAttribute('data-private-count', '0');
    await expect(page.locator('.html-mark-box.untagged').first()).toBeVisible();

    // 5. Bubble hover shows readable preview; click opens matching thread in gutter.
    await annualBubble.hover();
    const previewPopover = page.locator('.html-bubble-popover[data-popover-mode="preview"]');
    await expect(previewPopover).toBeVisible();
    await expect(previewPopover).toContainText('Annual plan looks great');

    await annualBubble.click();
    await expect(page.locator('scion-html-review-panel [data-active-thread]')).toBeVisible();

    // Return to thread list and test gutter hover + click persistent emphasis until Escape.
    // Target the pricing-annual thread explicitly: all three threads were submitted in one
    // batch (identical last_activity_at, random UUID tie-break), and clicking annualBubble
    // centered pricing-annual in the iframe, scrolling the untagged callout below the fold.
    await page
      .locator('scion-html-review-panel')
      .getByRole('button', { name: /all threads/i })
      .click();
    const annualCard = page.locator('scion-html-review-panel [data-thread-id]', {
      hasText: 'Annual plan looks great',
    });
    await expect(annualCard).toBeVisible();
    await page.mouse.move(10, 10);
    await annualCard.hover();
    await expect(page.locator('.html-mark-box.emphasized-hover').first()).toBeVisible();
    await annualCard.click();
    await page.mouse.move(10, 10);
    await expect(page.locator('.html-mark-box.emphasized-selected').first()).toBeVisible();
    await page.keyboard.press('Escape');
    await expect(page.locator('.html-mark-box.emphasized-selected')).toHaveCount(0);

    // 6. Show feedback toggle hides bubbles while keeping Review & gutter available.
    await page.locator('.html-show-feedback-toggle').click();
    await expect(page.locator('.html-show-feedback-toggle')).toHaveAttribute(
      'aria-pressed',
      'false'
    );
    await expect(page.locator('.html-comment-bubble')).toHaveCount(0);
    await page.locator('.html-show-feedback-toggle').click();
    await expect(page.locator('.html-show-feedback-toggle')).toHaveAttribute(
      'aria-pressed',
      'true'
    );
    await expect(annualBubble).toBeVisible();

    // 7. Expand review in-place: reclaims document width without reloading iframe, Escape exits & restores focus.
    const widthBefore = (await page.locator('.untrusted iframe').boundingBox())!.width;
    await page.locator('.html-expand-toggle').click();
    await expect(page.locator('.html-expanded-toolbar')).toBeVisible();
    await expect(page.locator('scion-header')).toBeHidden();
    const widthAfter = (await page.locator('.untrusted iframe').boundingBox())!.width;
    expect(widthAfter).toBeGreaterThan(widthBefore);

    // Narrow viewport collapses rail into dismissible sheet.
    await page.setViewportSize({ width: 600, height: 800 });
    const sheetToggle = page.locator('.html-rail-sheet-toggle');
    await expect(sheetToggle).toBeVisible();
    await sheetToggle.click();
    await expect(page.locator('.html-review-rail.sheet-open')).toBeVisible();
    await page.keyboard.press('Escape');
    await expect(page.locator('.html-review-rail.sheet-open')).toHaveCount(0);
    await page.setViewportSize({ width: 1280, height: 900 });

    // Escape exits expanded view without ending Review.
    await page.keyboard.press('Escape');
    await expect(page.locator('.html-expanded-toolbar')).toHaveCount(0);
    await expect(page.locator('scion-html-review-panel')).toBeVisible();

    // 8. Save a private draft, then open the Review-on new tab link -> expanded Review + draft loaded.
    const monthlyTarget = frameLocator.locator('[data-review-id="pricing-monthly"]');
    await scrollFrameTargetIntoView(page, monthlyTarget);
    await monthlyTarget.click({ button: 'right', position: { x: 8, y: 8 } });
    await expect(noteTextarea).toBeVisible();
    await noteTextarea.fill('Monthly draft persists across tabs');
    await noteDialog.locator('sl-button[variant="primary"]').click();

    const newTab = await context.newPage();
    await newTab.goto(new URL(reviewNewTabHref!, page.url()).toString(), {
      waitUntil: 'domcontentloaded',
    });
    await expect(newTab.locator('.html-expanded-toolbar')).toBeVisible();
    await expect(newTab.locator('scion-html-review-panel')).toBeVisible();
    await expect(
      newTab.locator('.html-comment-bubble[data-bubble-id="tag:pricing-monthly"]')
    ).toBeVisible();
    await newTab.close();

    // 9. Fail closed on invalid file query param in new tab.
    const badTab = await context.newPage();
    await badTab.goto(
      new URL(
        `/projects/${projectId}/artifacts/${artifactId}/v/${seq}?review=expanded&file=../etc/passwd`,
        page.url()
      ).toString(),
      { waitUntil: 'domcontentloaded' }
    );
    await expect(badTab.locator('[data-html-review-launch-error]')).toBeVisible();
    await expect(badTab.locator('scion-html-review-panel')).toHaveCount(0);
    await badTab.close();
  });

  test('renders persistent comment bubbles and marks on scrolled dense-table cells', async ({
    page,
  }) => {
    const helperJs = readFileSync(resolve(KIT_DIR, 'scion-review-helper.js'));
    const reviewCss = readFileSync(resolve(KIT_DIR, 'scion-review.css'));
    const regions = [
      'east',
      'north',
      'south',
      'west',
      'central',
      'mountain',
      'pacific',
      'atlantic',
    ];
    const rowsHtml = regions
      .map(
        (region, idx) => `
        <tr>
          <td><div class="cell-wrap"><strong>${region.toUpperCase()}</strong><br />Division ${idx + 1} regional operations summary</div></td>
          <td data-review-id="regional-units-${region}">${120 + idx * 17} units<br />Target ${115 + idx * 15} (+4.3%)</td>
          <td><div class="cell-wrap">${(94.2 + idx * 0.4).toFixed(1)}% pass<br />SLA 95.0% threshold</div></td>
          <td><div class="cell-wrap">${(18.5 + idx * 1.2).toFixed(1)}h avg<br />Median ${(16.0 + idx).toFixed(1)}h turnaround</div></td>
          <td><div class="cell-wrap">$${(420 + idx * 35).toFixed(0)}k rev<br />Q4 variance +${(2.1 + idx * 0.3).toFixed(1)}%</div></td>
          <td><div class="cell-wrap">${12 + idx} active<br />${3 + (idx % 4)} pending reviews</div></td>
        </tr>`
      )
      .join('\n');

    const denseHtml = `<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8" />
  <title>Dense Operations Table</title>
  <link rel="stylesheet" href="scion-review.css" />
  <style>
    body { font-family: system-ui, sans-serif; margin: 0; padding: 24px; }
    .hero { min-height: 920px; padding: 24px; border: 1px solid #cbd5e1; margin-bottom: 32px; }
    table { width: 100%; border-collapse: collapse; table-layout: fixed; }
    th, td { border: 1px solid #cbd5e1; padding: 10px 8px; vertical-align: top; font-size: 13px; line-height: 1.4; }
    .cell-wrap { width: 120px; }
  </style>
</head>
<body>
  <main>
    <section class="hero" data-review-id="kpi-summary">
      <h1>Operations Summary</h1>
      <p>Scroll down to inspect the regional operations breakdown table.</p>
    </section>
    <section class="table-section" data-review-id="regional-table">
      <h2>Regional Breakdown</h2>
      <div class="table-shell">
        <div class="table-inner">
          <table>
            <thead>
              <tr>
                <th>Region</th>
                <th>Units</th>
                <th>Pass Rate</th>
                <th>Turnaround</th>
                <th>Revenue</th>
                <th>Queue</th>
              </tr>
            </thead>
            <tbody>
              ${rowsHtml}
            </tbody>
          </table>
        </div>
      </div>
    </section>
  </main>
  <script src="scion-review-helper.js"></script>
</body>
</html>`;

    const denseReviewJson = JSON.stringify({
      schemaVersion: 1,
      targets: [
        { tag: 'kpi-summary', file: 'index.html', label: 'Operations Summary' },
        { tag: 'regional-table', file: 'index.html', label: 'Regional Breakdown' },
        ...regions.map((region) => ({
          tag: `regional-units-${region}`,
          file: 'index.html',
          label: `${region.toUpperCase()} Units`,
        })),
      ],
    });

    const densePub = await publish({
      project: projectId,
      title: 'Dense Operations Table',
      entry: 'index.html',
      files: {
        'index.html': Buffer.from(denseHtml, 'utf8'),
        'scion-review-helper.js': helperJs,
        'scion-review.css': reviewCss,
        'scion-review.json': Buffer.from(denseReviewJson, 'utf8'),
      },
    });

    const consoleWarnings: string[] = [];
    page.on('console', (msg) => {
      if (msg.type() === 'warning') {
        consoleWarnings.push(msg.text());
      }
    });

    await openArtifact(page, projectId, densePub.id);
    await page.locator('.html-review-toggle').click();
    await expect(page.locator('scion-html-review-panel')).toBeVisible();
    await expect(page.locator('.html-toolbar-add-comment')).toContainText('Add comment');

    const frameLocator = page.frameLocator('.untrusted iframe');
    const northCell = frameLocator.locator('[data-review-id="regional-units-north"]');
    await scrollFrameTargetIntoView(page, northCell);
    await expect(northCell).toBeVisible();

    // Add a private comment on the scrolled dense-table target.
    await northCell.click({ button: 'right', position: { x: 8, y: 8 } });
    const noteDialog = page.locator('scion-review-note-dialog');
    const noteTextarea = noteDialog.locator('textarea, sl-textarea textarea').first();
    await expect(noteTextarea).toBeVisible();
    await noteTextarea.fill('Verify North regional unit count');
    await noteDialog.locator('sl-button[variant="primary"]').click();
    await expect(noteTextarea).toBeHidden();

    // Persistent bubble and mark must render on the scrolled table cell.
    const northBubble = page.locator(
      '.html-comment-bubble[data-bubble-id="tag:regional-units-north"]'
    );
    await expect(northBubble).toBeVisible();
    await expect(northBubble).toHaveAttribute('data-private-count', '1');
    await expect(page.locator('.html-mark-box.private').first()).toBeVisible();

    // Submit the review and confirm the persistent shared bubble stays visible on the table cell.
    await page
      .locator('scion-html-review-panel .toolbar')
      .getByRole('button', { name: /^Submit \d+$/ })
      .click();
    const submitBtn = page
      .locator('scion-review-submit-dialog')
      .locator('sl-button[variant="primary"]');
    await expect(submitBtn).toBeVisible();
    await submitBtn.click();

    await expect(northBubble).toBeVisible();
    await expect(northBubble).toHaveAttribute('data-shared-count', '1');
    await expect(northBubble).toHaveAttribute('data-private-count', '0');

    // No over-budget visibleLayout drop warnings should occur for this dense table.
    expect(consoleWarnings.filter((w) => w.includes('Dropped visibleLayout'))).toHaveLength(0);
  });

  test('updates persistent marks and bubbles after quick Enter, Space, click, and held Enter on sort, filter, and reset controls', async ({
    page,
  }) => {
    const helperJs = readFileSync(resolve(KIT_DIR, 'scion-review-helper.js'));
    const reviewCss = readFileSync(resolve(KIT_DIR, 'scion-review.css'));

    const interactiveHtml = `<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8" />
  <title>Interactive Queue Controls</title>
  <link rel="stylesheet" href="scion-review.css" />
  <style>
    body { font-family: system-ui, sans-serif; margin: 0; padding: 16px; }
    .controls { display: flex; gap: 8px; margin-bottom: 16px; flex-wrap: wrap; }
    button { padding: 6px 10px; }
    table { width: 100%; border-collapse: collapse; }
    th, td { border: 1px solid #cbd5e1; padding: 12px 10px; text-align: left; }
  </style>
</head>
<body>
  <main>
    <div class="controls">
      <button type="button" id="filter-harbor">Filter Harbor</button>
      <button type="button" id="sort-desc">Sort Tickets Desc</button>
      <button type="button" id="sort-asc">Sort Site Asc</button>
      <button type="button" id="reset-filters">Reset Filters</button>
    </div>
    <table>
      <thead>
        <tr><th>Site</th><th>Open Tickets</th></tr>
      </thead>
      <tbody id="site-tbody">
        <tr data-site="harbor" data-tickets="112">
          <td>Harbor</td>
          <td data-review-id="site-tickets-harbor">112</td>
        </tr>
        <tr data-site="meadow" data-tickets="84">
          <td>Meadow</td>
          <td data-review-id="site-tickets-meadow">84</td>
        </tr>
        <tr data-site="ridge" data-tickets="148">
          <td>Ridge</td>
          <td data-review-id="site-tickets-ridge">148</td>
        </tr>
        <tr data-site="valley" data-tickets="96">
          <td>Valley</td>
          <td data-review-id="site-tickets-valley">96</td>
        </tr>
      </tbody>
    </table>
  </main>
  <script>
    (function () {
      var tbody = document.getElementById('site-tbody');
      var rows = Array.prototype.slice.call(tbody.querySelectorAll('tr[data-site]'));
      var state = { filter: 'all', sort: 'asc' };
      function render() {
        var visible = rows.filter(function (r) {
          return state.filter === 'all' || r.getAttribute('data-site') === state.filter;
        });
        visible.sort(function (a, b) {
          if (state.sort === 'desc') {
            return Number(b.getAttribute('data-tickets')) - Number(a.getAttribute('data-tickets'));
          }
          return a.getAttribute('data-site').localeCompare(b.getAttribute('data-site'));
        });
        tbody.textContent = '';
        for (var i = 0; i < visible.length; i++) {
          tbody.appendChild(visible[i]);
        }
      }
      document.getElementById('filter-harbor').addEventListener('click', function () {
        state.filter = 'harbor';
        render();
      });
      document.getElementById('sort-desc').addEventListener('click', function () {
        state.sort = 'desc';
        render();
      });
      document.getElementById('sort-asc').addEventListener('click', function () {
        state.sort = 'asc';
        render();
      });
      document.getElementById('reset-filters').addEventListener('click', function () {
        state.filter = 'all';
        state.sort = 'asc';
        render();
      });
    })();
  </script>
  <script src="scion-review-helper.js"></script>
</body>
</html>`;

    const interactiveReviewJson = JSON.stringify({
      schemaVersion: 1,
      targets: [
        { tag: 'site-tickets-harbor', file: 'index.html', label: 'Harbor Tickets' },
        { tag: 'site-tickets-meadow', file: 'index.html', label: 'Meadow Tickets' },
        { tag: 'site-tickets-ridge', file: 'index.html', label: 'Ridge Tickets' },
        { tag: 'site-tickets-valley', file: 'index.html', label: 'Valley Tickets' },
      ],
    });

    const pub = await publish({
      project: projectId,
      title: 'Interactive Queue Controls 13278',
      entry: 'index.html',
      files: {
        'index.html': Buffer.from(interactiveHtml, 'utf8'),
        'scion-review-helper.js': helperJs,
        'scion-review.css': reviewCss,
        'scion-review.json': Buffer.from(interactiveReviewJson, 'utf8'),
      },
    });

    await openArtifact(page, projectId, pub.id);
    await page.locator('.html-review-toggle').click();
    await expect(page.locator('scion-html-review-panel')).toBeVisible();
    await expect(page.locator('.html-toolbar-add-comment')).toContainText('Add comment');

    const frameLocator = page.frameLocator('.untrusted iframe');
    const ridgeCell = frameLocator.locator('[data-review-id="site-tickets-ridge"]');
    await expect(ridgeCell).toBeVisible();

    // Add a private comment on Ridge's ticket cell.
    await scrollFrameTargetIntoView(page, ridgeCell);
    await ridgeCell.click({ button: 'right', position: { x: 8, y: 8 } });
    const noteDialog = page.locator('scion-review-note-dialog');
    const noteTextarea = noteDialog.locator('textarea, sl-textarea textarea').first();
    await expect(noteTextarea).toBeVisible();
    await noteTextarea.fill('Ridge queue is above capacity cap');
    await noteDialog.locator('sl-button[variant="primary"]').click();
    await expect(noteTextarea).toBeHidden();

    const ridgeBubble = page.locator(
      '.html-comment-bubble[data-bubble-id="tag:site-tickets-ridge"]'
    );
    const ridgeMarks = page.locator('.html-mark-box');
    await expect(ridgeBubble).toHaveCount(1);
    await expect(ridgeBubble).toBeVisible();
    await expect(ridgeMarks).toHaveCount(1);

    async function assertAlignedToRidge(): Promise<void> {
      await expect(ridgeCell).toBeVisible();
      await expect(ridgeBubble).toHaveCount(1);
      await expect(ridgeBubble).toBeVisible();
      await expect(ridgeMarks).toHaveCount(1);
      await expect
        .poll(async () => {
          const cellBox = await ridgeCell.boundingBox();
          const markBox = await ridgeMarks.first().boundingBox();
          if (!cellBox || !markBox) return 9999;
          return Math.abs(cellBox.y - markBox.y);
        })
        .toBeLessThan(8);
    }

    async function assertHiddenWithNoStaleTargets(): Promise<void> {
      await expect(ridgeCell).toHaveCount(0);
      await expect(ridgeBubble).toHaveCount(0);
      await expect(ridgeMarks).toHaveCount(0);
    }

    const filterBtn = frameLocator.locator('#filter-harbor');
    const sortDescBtn = frameLocator.locator('#sort-desc');
    const resetBtn = frameLocator.locator('#reset-filters');

    const yBeforeSort = (await ridgeCell.boundingBox())!.y;

    // 1. Quick Enter on Sort moves Ridge to top row and automatically repositions mark + bubble.
    await sortDescBtn.focus();
    await page.keyboard.press('Enter');
    await expect
      .poll(async () => (await ridgeCell.boundingBox())?.y ?? 9999)
      .toBeLessThan(yBeforeSort - 20);
    await assertAlignedToRidge();

    // 2. Quick Enter on Filter hides Ridge and removes all marks/bubbles (zero stale hit targets).
    await filterBtn.focus();
    await page.keyboard.press('Enter');
    await assertHiddenWithNoStaleTargets();

    // 3. Quick Enter on Reset restores Ridge and brings back exactly one mark + bubble automatically.
    await resetBtn.focus();
    await page.keyboard.press('Enter');
    await assertAlignedToRidge();

    // 4. Space on Filter then Reset.
    await filterBtn.focus();
    await page.keyboard.press('Space');
    await assertHiddenWithNoStaleTargets();
    await resetBtn.focus();
    await page.keyboard.press('Space');
    await assertAlignedToRidge();

    // 5. Click on Filter then Reset.
    await filterBtn.click();
    await assertHiddenWithNoStaleTargets();
    await resetBtn.click();
    await assertAlignedToRidge();

    // 6. Held Enter (180 ms) on Filter then Reset.
    await filterBtn.focus();
    await page.keyboard.down('Enter');
    await page.waitForTimeout(180);
    await page.keyboard.up('Enter');
    await assertHiddenWithNoStaleTargets();
    await resetBtn.focus();
    await page.keyboard.down('Enter');
    await page.waitForTimeout(180);
    await page.keyboard.up('Enter');
    await assertAlignedToRidge();
  });
});
