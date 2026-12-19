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
 * Real-browser E2E touch & responsive coverage for mobile HTML review
 * (ptone/scion#12135, design §Mobile HTML review follow-up):
 * - Unified Add comment (floating + toolbar) revealing the narrow drawer on text selection
 * - Iframe selection never auto-opening the drawer; element picking preserved when no selection
 * - Unsaved draft preservation on dismissal, X and backdrop dismissal independently, focus restoration
 * - Private save isolation (no disclosure to second viewer) -> explicit submit -> second-viewer readback
 * - Multi-thread target chooser & list human-readable labels (duplicate author names, no UID labels)
 * - Responsive viewports (320px, 390px, 960/961 boundary, 1280px) with long filenames and zero overflow
 */

import { readFileSync } from 'node:fs';
import { dirname, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';

import { expect, test } from '@playwright/test';
import type { Page } from '@playwright/test';

import { createSession } from '../harness/auth.js';
import { admin, artifactPage, collectPageErrors, createProject, hub, publish } from './fixtures.js';

const HERE = dirname(fileURLToPath(import.meta.url));
const KIT_DIR = resolve(HERE, '../../../pkg/artifacts/testdata/html-review');
const UUID_RE = /[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}/i;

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

async function selectParagraphText(page: Page, selector: string): Promise<void> {
  const frameLocator = page.frameLocator('.untrusted iframe');
  const p = frameLocator.locator(selector).first();
  await p.scrollIntoViewIfNeeded();
  const box = (await p.boundingBox())!;
  expect(box).toBeTruthy();
  const y = box.y + Math.min(14, Math.max(4, box.height / 2));
  // Click once to collapse any pre-existing selection in the iframe before dragging.
  await page.mouse.click(box.x + 4, y);
  await page.mouse.move(box.x + 8, y);
  await page.mouse.down();
  await page.mouse.move(box.x + Math.min(box.width - 12, 160), y, { steps: 8 });
  await page.mouse.up();
}

async function assertNoHorizontalOverflow(page: Page, label: string): Promise<void> {
  const metrics = await page.evaluate(() => ({
    scrollWidth: document.documentElement.scrollWidth,
    innerWidth: window.innerWidth,
  }));
  expect(
    metrics.scrollWidth,
    `${label}: document scrollWidth (${metrics.scrollWidth}) must not exceed innerWidth (${metrics.innerWidth})`
  ).toBeLessThanOrEqual(metrics.innerWidth + 1);
}

async function assertToolbarButtonsWithinViewport(
  page: Page,
  containerSelector: string,
  label: string
): Promise<void> {
  const vw = page.viewportSize()!.width;
  const buttons = page.locator(`${containerSelector} sl-button, ${containerSelector} button`);
  const count = await buttons.count();
  expect(count, `${label}: expected visible controls in ${containerSelector}`).toBeGreaterThan(0);
  for (let i = 0; i < count; i++) {
    const btn = buttons.nth(i);
    if (!(await btn.isVisible())) continue;
    const box = await btn.boundingBox();
    expect(box, `${label}: visible control ${i} should have boundingBox`).toBeTruthy();
    expect(box!.x, `${label}: control ${i} left edge >= 0`).toBeGreaterThanOrEqual(-1);
    expect(box!.x + box!.width, `${label}: control ${i} right edge <= ${vw}`).toBeLessThanOrEqual(
      vw + 1
    );
  }
}

test.describe('Mobile HTML review follow-up (#12135)', () => {
  test.describe.configure({ mode: 'serial' });

  let projectId = '';
  let artifactId = '';
  let longFileArtifactId = '';
  let reviewerAState = '';
  let reviewerAId = '';
  let reviewerBState = '';
  let reviewerBId = '';
  const errors: string[] = [];

  test.afterEach(() => {
    const found = errors.splice(0);
    expect(found, 'no page errors or review console errors').toEqual([]);
  });

  test.beforeAll(async () => {
    await setHtmlReviewsExperiment(true);
    const stamp = Date.now().toString(36);
    projectId = await createProject(`html-review-12135-${stamp}`);

    // Create two reviewers with the same display name to exercise duplicate-author disambiguation.
    const emailA = `ada-a-${stamp}@e2e.test`;
    const sessA = await createSession(hub().baseURL, {
      email: emailA,
      role: 'member',
      displayName: 'Ada Reviewer',
    });
    reviewerAState = sessA.storageStatePath;
    reviewerAId = sessA.user.id;

    const emailB = `ada-b-${stamp}@e2e.test`;
    const sessB = await createSession(hub().baseURL, {
      email: emailB,
      role: 'member',
      displayName: 'Ada Reviewer',
    });
    reviewerBState = sessB.storageStatePath;
    reviewerBId = sessB.user.id;

    const roles = await admin('GET', `/api/v1/projects/${projectId}/members/assignable-roles`);
    const role = ((roles.body as { items?: Array<{ id: string; name: string }> }).items ?? []).find(
      (r) => r.name === 'project-member'
    );
    expect(role).toBeTruthy();
    for (const principalId of [emailA, emailB]) {
      const added = await admin('POST', `/api/v1/projects/${projectId}/members`, {
        roleDefinitionId: role!.id,
        principalType: 'user',
        principalId,
      });
      expect([200, 201]).toContain(added.status);
    }

    const helperJs = readFileSync(resolve(KIT_DIR, 'scion-review-helper.js'));
    const reviewCss = readFileSync(resolve(KIT_DIR, 'scion-review.css'));
    const indexHtml = readFileSync(resolve(KIT_DIR, 'index.html'));
    const detailsHtml = readFileSync(resolve(KIT_DIR, 'details.html'));
    const reviewJson = readFileSync(resolve(KIT_DIR, 'scion-review.json'));

    const pub = await publish({
      project: projectId,
      title: 'Mobile Review Proposal 12135',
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

    const longEntry = 'very-long-quarterly-financial-report-section-overview-2026.html';
    const longReviewJson = Buffer.from(
      reviewJson.toString('utf8').replaceAll('"index.html"', JSON.stringify(longEntry))
    );
    const pubLong = await publish({
      project: projectId,
      title: 'Quarterly Financial Report With A Very Long Title For Mobile Wrap Checks',
      entry: longEntry,
      files: {
        [longEntry]: indexHtml,
        'details.html': detailsHtml,
        'scion-review-helper.js': helperJs,
        'scion-review.css': reviewCss,
        'scion-review.json': longReviewJson,
      },
    });
    longFileArtifactId = pubLong.id;

    for (const artId of [artifactId, longFileArtifactId]) {
      for (const uid of [reviewerAId, reviewerBId]) {
        const grant = await admin('POST', `/api/v1/artifacts/${artId}/grants`, {
          subjectKind: 'principal',
          subjectRef: `user:${uid}`,
          permission: 'review',
        });
        expect([200, 201]).toContain(grant.status);
      }
    }
  });

  test.afterAll(async () => {
    await setHtmlReviewsExperiment(null);
  });

  test('390x844 touch journey: closed drawer -> text selection -> Add comment -> private save -> submit -> second-viewer readback -> reopen right thread', async ({
    browser,
  }) => {
    const ctxA = await browser.newContext({
      baseURL: hub().baseURL,
      storageState: reviewerAState,
      viewport: { width: 390, height: 844 },
      hasTouch: true,
      isMobile: true,
    });
    const ctxB = await browser.newContext({
      baseURL: hub().baseURL,
      storageState: reviewerBState,
      viewport: { width: 390, height: 844 },
      hasTouch: true,
      isMobile: true,
    });

    try {
      const pageA = await ctxA.newPage();
      collectPageErrors(pageA, errors);
      await pageA.goto(artifactPage(projectId, artifactId), { waitUntil: 'domcontentloaded' });
      await expect(pageA.locator('.html-review-toggle')).toBeVisible({ timeout: 30_000 });

      // Enter ordinary Review at 390x844: drawer starts closed, single panel instance, zero overflow.
      await pageA.locator('.html-review-toggle').click();
      await expect(pageA.locator('scion-html-review-panel')).toHaveCount(1);
      await expect(pageA.locator('.html-review-rail.sheet-open')).toHaveCount(0);
      await expect(pageA.locator('.html-rail-sheet-toggle')).toBeVisible();
      await expect(pageA.locator('.html-toolbar-add-comment')).toContainText('Add comment');
      await assertNoHorizontalOverflow(pageA, 'ordinary 390px');
      await assertToolbarButtonsWithinViewport(pageA, '.entry-bar .buttons', 'ordinary 390px');

      // 1. Select text in iframe -> iframe selection event alone MUST NOT open the drawer.
      await selectParagraphText(pageA, '[data-review-id="pricing-monthly"] p');
      const floatingAdd = pageA.locator('.html-floating-add-btn');
      await expect(floatingAdd).toBeVisible();
      await expect(pageA.locator('.html-review-rail.sheet-open')).toHaveCount(0);

      // 2. Tap floating Add comment -> reveals drawer, opens target choice / composer.
      await floatingAdd.click();
      await expect(pageA.locator('.html-review-rail.sheet-open')).toBeVisible();
      const choiceCard = pageA.locator('scion-html-review-panel .card.choice');
      await expect(choiceCard).toBeVisible();
      await choiceCard.locator('sl-button').first().click();

      const noteDialog = pageA.locator('scion-review-note-dialog');
      const noteTextarea = noteDialog.locator('textarea').first();
      await expect(noteTextarea).toBeVisible();

      // Dismiss composer with unsaved text -> unsaved text is preserved on dismissal.
      await noteTextarea.fill('Mobile draft preserved on dismiss');
      await noteDialog.locator('sl-button', { hasText: 'Cancel' }).click();
      await expect(noteTextarea).toBeHidden();
      const unsavedCard = pageA.locator('scion-html-review-panel [data-unsaved-draft="true"]');
      await expect(unsavedCard).toBeVisible();
      await expect(unsavedCard).toContainText('Mobile draft preserved on dismiss');

      // Verify X button dismissal closes drawer without losing unsaved text and restores focus.
      await pageA
        .locator('.html-rail-sheet-header button[aria-label="Close discussion sheet"]')
        .click();
      await expect(pageA.locator('.html-review-rail.sheet-open')).toHaveCount(0);
      const focusAfterX = await pageA.evaluate(() => {
        const host = document.querySelector('scion-page-artifact-detail');
        return host?.shadowRoot?.activeElement?.className ?? '';
      });
      expect(focusAfterX).toBeTruthy();

      // Reopen drawer -> unsaved text is still present; resume editing and save privately.
      await pageA.locator('.html-rail-sheet-toggle').click();
      await expect(pageA.locator('.html-review-rail.sheet-open')).toBeVisible();
      await expect(unsavedCard).toBeVisible();
      await unsavedCard.locator('sl-button', { hasText: 'Resume editing' }).click();
      await expect(noteTextarea).toBeVisible();
      await expect(noteTextarea).toHaveValue('Mobile draft preserved on dismiss');
      await noteTextarea.fill('Clarify monthly billing anchor');

      // Simulate reduced viewport height (virtual keyboard visible) and confirm Save stays reachable.
      await pageA.setViewportSize({ width: 390, height: 500 });
      const saveBtn = noteDialog.locator('sl-button[variant="primary"]');
      await expect(saveBtn).toBeVisible();
      const saveBox = (await saveBtn.boundingBox())!;
      expect(saveBox.y + saveBox.height).toBeLessThanOrEqual(500 + 2);
      await saveBtn.click();
      await expect(noteTextarea).toBeHidden();

      // Private pending card appears; Submit remains reachable even at keyboard height.
      await expect(pageA.locator('scion-html-review-panel [data-pending-id]')).toHaveCount(1);
      const submitToolbarBtn = pageA
        .locator('scion-html-review-panel .toolbar')
        .getByRole('button', { name: /^Submit 1$/ });
      await expect(submitToolbarBtn).toBeVisible();
      const subBox = (await submitToolbarBtn.boundingBox())!;
      expect(subBox.y + subBox.height).toBeLessThanOrEqual(500 + 2);
      await pageA.setViewportSize({ width: 390, height: 844 });

      // 3. Second viewer (Context B) MUST NOT see Reviewer A's private pending draft.
      const pageB = await ctxB.newPage();
      collectPageErrors(pageB, errors);
      await pageB.goto(artifactPage(projectId, artifactId), { waitUntil: 'domcontentloaded' });
      await expect(pageB.locator('.html-review-toggle')).toBeVisible({ timeout: 30_000 });
      await pageB.locator('.html-review-toggle').click();
      await pageB.locator('.html-rail-sheet-toggle').click();
      await expect(pageB.locator('.html-review-rail.sheet-open')).toBeVisible();
      await expect(pageB.locator('scion-html-review-panel')).not.toContainText(
        'Clarify monthly billing anchor'
      );
      await expect(pageB.locator('scion-html-review-panel [data-pending-id]')).toHaveCount(0);

      // 4. Verify backdrop dismissal closes drawer independently in ordinary Review and preserves scroll/focus.
      const scrollBeforeBackdrop = await pageA.evaluate(() => {
        const shellMain = document
          .querySelector('scion-app-shell')
          ?.shadowRoot?.querySelector('main');
        return { mainTop: shellMain?.scrollTop ?? 0, winY: window.scrollY };
      });
      await pageA.locator('.html-rail-sheet-backdrop').click({ position: { x: 10, y: 100 } });
      await expect(pageA.locator('.html-review-rail.sheet-open')).toHaveCount(0);
      const scrollAfterBackdrop = await pageA.evaluate(() => {
        const shellMain = document
          .querySelector('scion-app-shell')
          ?.shadowRoot?.querySelector('main');
        const host = document.querySelector('scion-page-artifact-detail');
        return {
          mainTop: shellMain?.scrollTop ?? 0,
          winY: window.scrollY,
          focusedClass: host?.shadowRoot?.activeElement?.className ?? '',
        };
      });
      expect(scrollAfterBackdrop.mainTop).toBe(scrollBeforeBackdrop.mainTop);
      expect(scrollAfterBackdrop.winY).toBe(scrollBeforeBackdrop.winY);
      expect(scrollAfterBackdrop.focusedClass).toBeTruthy();

      // 4b. Exiting Review with pending work from a closed narrow drawer reveals the drawer & leave prompt.
      await pageA.locator('.html-review-toggle').click();
      await expect(pageA.locator('.html-review-rail.sheet-open')).toBeVisible();
      const leaveDialog = pageA.locator(
        'scion-html-review-panel [role="dialog"][aria-label="Pending comments"]'
      );
      await expect(leaveDialog).toBeVisible();
      await leaveDialog.locator('sl-button', { hasText: 'Stay' }).click();
      await expect(leaveDialog).toHaveCount(0);
      await pageA.locator('.html-rail-sheet-backdrop').click({ position: { x: 10, y: 100 } });
      await expect(pageA.locator('.html-review-rail.sheet-open')).toHaveCount(0);

      // 4c. Clicking toolbar Submit N from a closed narrow drawer reveals the drawer & opens submit dialog.
      await pageA.locator('.html-toolbar-submit').click();
      await expect(pageA.locator('.html-review-rail.sheet-open')).toBeVisible();
      const confirmSubmit = pageA
        .locator('scion-review-submit-dialog')
        .locator('sl-button[variant="primary"]');
      await expect(confirmSubmit).toBeVisible();
      await confirmSubmit.click();
      await expect(pageA.locator('scion-html-review-panel [data-pending-id]')).toHaveCount(0);
      await expect(pageA.locator('scion-html-review-panel [data-thread-id]')).toHaveCount(1);

      // 5. Second viewer reads back the submitted thread and sees the text anchor + display name.
      await expect(pageB.locator('scion-html-review-panel [data-thread-id]')).toHaveCount(1, {
        timeout: 15_000,
      });
      const threadCardB = pageB.locator('scion-html-review-panel [data-thread-id]').first();
      await expect(threadCardB).toContainText('Clarify monthly billing anchor');
      await expect(threadCardB).toContainText('Ada Reviewer');
      await expect(threadCardB.locator('.quote-block')).toBeVisible();
      await threadCardB.locator('.thread-btn').click();
      await expect(pageB.locator('scion-html-review-panel [data-active-thread]')).toContainText(
        'Clarify monthly billing anchor'
      );

      // 6. Verify unarmed iframe selection cannot open closed narrow drawer, while armed picking works.
      await pageA
        .locator('.html-rail-sheet-header button[aria-label="Close discussion sheet"]')
        .click();
      await expect(pageA.locator('.html-review-rail.sheet-open')).toHaveCount(0);

      const frameA = pageA.frameLocator('.untrusted iframe');
      await frameA
        .locator('[data-review-id="pricing-annual"]')
        .click({ button: 'right', position: { x: 8, y: 8 } });
      await expect(pageA.locator('.html-review-rail.sheet-open')).toHaveCount(0);
      await expect(noteTextarea).toBeHidden();

      // Ordinary layout: toolbar Add comment with NO selection arms element picking and reveals drawer on tap.
      await pageA.locator('.html-toolbar-add-comment').click();
      await expect(pageA.locator('.html-toolbar-add-comment')).toContainText('Click an element');
      await frameA.locator('.callout h2').click();
      await expect(pageA.locator('.html-review-rail.sheet-open')).toBeVisible();
      await expect(noteTextarea).toBeVisible();
      await noteDialog.locator('sl-button', { hasText: 'Cancel' }).click();
      await expect(noteTextarea).toBeHidden();
      await pageA
        .locator('.html-rail-sheet-header button[aria-label="Close discussion sheet"]')
        .click();
      await expect(pageA.locator('.html-review-rail.sheet-open')).toHaveCount(0);

      // Ordinary layout: select text -> toolbar Add comment reveals drawer & opens choice.
      await selectParagraphText(pageA, '[data-review-id="pricing-annual"] p');
      await expect(floatingAdd).toBeVisible();
      await expect(pageA.locator('.html-review-rail.sheet-open')).toHaveCount(0);
      await pageA.locator('.html-toolbar-add-comment').click();
      await expect(pageA.locator('.html-review-rail.sheet-open')).toBeVisible();
      await expect(choiceCard).toBeVisible();
      await choiceCard.locator('sl-button', { hasText: 'Cancel' }).click();
      await pageA
        .locator('.html-rail-sheet-header button[aria-label="Close discussion sheet"]')
        .click();

      // Expanded narrow layout: test floating Add comment, toolbar Add comment, X & backdrop dismissal.
      await pageA.locator('.html-expand-toggle').click();
      await expect(pageA.locator('.html-expanded-toolbar')).toBeVisible();
      await expect(pageA.locator('scion-html-review-panel')).toHaveCount(1);
      await assertNoHorizontalOverflow(pageA, 'expanded 390px');
      await assertToolbarButtonsWithinViewport(pageA, '.html-expanded-actions', 'expanded 390px');

      await selectParagraphText(pageA, '[data-review-id="pricing-annual"] p');
      await expect(floatingAdd).toBeVisible();
      await expect(pageA.locator('.html-review-rail.sheet-open')).toHaveCount(0);
      await pageA.locator('.html-toolbar-add-comment').click();
      await expect(pageA.locator('.html-review-rail.sheet-open')).toBeVisible();
      await expect(choiceCard).toBeVisible();
      await choiceCard.locator('sl-button', { hasText: 'Cancel' }).click();

      // Expanded narrow layout: floating Add comment also reveals drawer on text selection.
      await pageA
        .locator('.html-rail-sheet-header button[aria-label="Close discussion sheet"]')
        .click();
      await expect(pageA.locator('.html-review-rail.sheet-open')).toHaveCount(0);
      await selectParagraphText(pageA, '[data-review-id="pricing-annual"] p');
      await expect(floatingAdd).toBeVisible();
      await expect(pageA.locator('.html-review-rail.sheet-open')).toHaveCount(0);
      await floatingAdd.click();
      await expect(pageA.locator('.html-review-rail.sheet-open')).toBeVisible();
      await expect(choiceCard).toBeVisible();
      await choiceCard.locator('sl-button', { hasText: 'Cancel' }).click();

      // Expanded X dismissal + backdrop dismissal independently.
      await pageA
        .locator('.html-rail-sheet-header button[aria-label="Close discussion sheet"]')
        .click();
      await expect(pageA.locator('.html-review-rail.sheet-open')).toHaveCount(0);
      await pageA.locator('.html-rail-sheet-toggle').click();
      await expect(pageA.locator('.html-review-rail.sheet-open')).toBeVisible();
      await pageA.locator('.html-rail-sheet-backdrop').click({ position: { x: 10, y: 100 } });
      await expect(pageA.locator('.html-review-rail.sheet-open')).toHaveCount(0);

      await pageA.close();
      await pageB.close();
    } finally {
      await ctxA.close();
      await ctxB.close();
    }
  });

  test('multi-thread target chooser & list show human-readable labels (duplicate authors, private note, no UIDs) and reopen right thread', async ({
    browser,
  }) => {
    const ctxA = await browser.newContext({
      baseURL: hub().baseURL,
      storageState: reviewerAState,
      viewport: { width: 1280, height: 900 },
    });
    const ctxB = await browser.newContext({
      baseURL: hub().baseURL,
      storageState: reviewerBState,
      viewport: { width: 1280, height: 900 },
    });

    try {
      const pageA = await ctxA.newPage();
      const pageB = await ctxB.newPage();
      collectPageErrors(pageA, errors);
      collectPageErrors(pageB, errors);

      // Reviewer A posts two threads on pricing-annual (same text -> identical label disambiguation)
      // and Reviewer B (also named "Ada Reviewer") posts a third distinct thread on pricing-annual.
      await pageA.goto(artifactPage(projectId, artifactId), { waitUntil: 'domcontentloaded' });
      await pageA.locator('.html-review-toggle').click();
      await expect(pageA.locator('scion-html-review-panel .gutter')).toContainText('Open threads');

      const frameA = pageA.frameLocator('.untrusted iframe');
      const noteDialogA = pageA.locator('scion-review-note-dialog');
      const noteTaA = noteDialogA.locator('textarea').first();

      for (const body of ['Verify annual discount', 'Verify annual discount']) {
        await frameA
          .locator('[data-review-id="pricing-annual"]')
          .click({ button: 'right', position: { x: 8, y: 8 } });
        await expect(noteTaA).toBeVisible();
        await noteTaA.fill(body);
        await noteDialogA.locator('sl-button[variant="primary"]').click();
        await expect(noteTaA).toBeHidden();
      }
      await pageA
        .locator('scion-html-review-panel .toolbar')
        .getByRole('button', { name: /^Submit 2$/ })
        .click();
      await pageA.locator('scion-review-submit-dialog sl-button[variant="primary"]').click();
      await expect(pageA.locator('scion-html-review-panel [data-pending-id]')).toHaveCount(0);

      // Reviewer B posts a distinct thread on pricing-annual.
      await pageB.goto(artifactPage(projectId, artifactId), { waitUntil: 'domcontentloaded' });
      await pageB.locator('.html-review-toggle').click();
      await expect(pageB.locator('scion-html-review-panel .gutter')).toContainText('Open threads');
      const frameB = pageB.frameLocator('.untrusted iframe');
      const noteDialogB = pageB.locator('scion-review-note-dialog');
      const noteTaB = noteDialogB.locator('textarea').first();
      await frameB
        .locator('[data-review-id="pricing-annual"]')
        .click({ button: 'right', position: { x: 8, y: 8 } });
      await expect(noteTaB).toBeVisible();
      await noteTaB.fill('Confirm enterprise seat cap');
      await noteDialogB.locator('sl-button[variant="primary"]').click();
      await pageB
        .locator('scion-html-review-panel .toolbar')
        .getByRole('button', { name: /^Submit 1$/ })
        .click();
      await pageB.locator('scion-review-submit-dialog sl-button[variant="primary"]').click();
      await expect(pageB.locator('scion-html-review-panel [data-pending-id]')).toHaveCount(0);

      // Reviewer A also adds a personal pending note on pricing-annual (labeled private).
      await frameA
        .locator('[data-review-id="pricing-annual"]')
        .click({ button: 'right', position: { x: 8, y: 8 } });
      await expect(noteTaA).toBeVisible();
      await noteTaA.fill('My private reminder');
      await noteDialogA.locator('sl-button[variant="primary"]').click();
      await expect(noteTaA).toBeHidden();

      // Clicking the multi-thread bubble on pricing-annual opens the scoped rail directly
      // with NO intermediate chooser popover (ptone/scion#12164).
      const annualBubble = pageA.locator(
        '.html-comment-bubble[data-bubble-id="tag:pricing-annual"]'
      );
      await expect(annualBubble).toHaveAttribute('data-shared-count', '3', { timeout: 15_000 });
      await expect(annualBubble).toHaveAttribute('data-private-count', '1');
      await annualBubble.click();

      await expect(pageA.locator('.html-bubble-popover[data-popover-mode="chooser"]')).toHaveCount(
        0
      );
      const scopeHeading = pageA.locator('scion-html-review-panel [data-target-scope-heading]');
      await expect(scopeHeading).toBeVisible();
      await expect(scopeHeading).toContainText('3 threads');
      await expect(scopeHeading).toBeFocused();

      const scopedGutter = pageA.locator('scion-html-review-panel .gutter');
      const scopedText = (await scopedGutter.textContent()) ?? '';
      expect(scopedText).toContain('Ada Reviewer (#1)');
      expect(scopedText).toContain('Ada Reviewer (#2)');
      expect(scopedText).toContain('Confirm enterprise seat cap');
      expect(scopedText).toContain('Pending · only you');
      expect(scopedText).not.toMatch(UUID_RE);
      expect(scopedText).not.toContain('user:');
      expect(scopedText).not.toContain('agent:');

      // Accessible names of scoped thread cards contain no raw UIDs or thread IDs.
      const scopedCards = pageA.locator('scion-html-review-panel [data-thread-id]');
      await expect(scopedCards).toHaveCount(3);
      for (let i = 0; i < 3; i++) {
        const text = (await scopedCards.nth(i).textContent()) ?? '';
        const aria = (await scopedCards.nth(i).getAttribute('aria-label')) ?? '';
        expect(`${text} ${aria}`).not.toMatch(UUID_RE);
      }

      // Click the distinct thread in the scoped rail -> opens the exact right thread.
      await scopedCards.filter({ hasText: 'Confirm enterprise seat cap' }).click();
      await expect(pageA.locator('scion-html-review-panel [data-active-thread]')).toContainText(
        'Confirm enterprise seat cap'
      );

      // Back returns to the scoped list; All threads restores the full thread list.
      await pageA.locator('scion-html-review-panel [data-action="back-from-detail"]').click();
      await expect(scopeHeading).toBeVisible();
      await pageA.locator('scion-html-review-panel [data-action="all-threads"]').click();
      await expect(scopeHeading).toHaveCount(0);
      const gutterText =
        (await pageA.locator('scion-html-review-panel .gutter').textContent()) ?? '';
      expect(gutterText).toContain('Ada Reviewer (#1)');
      expect(gutterText).toContain('Ada Reviewer (#2)');
      expect(gutterText).not.toMatch(UUID_RE);

      await pageA.close();
      await pageB.close();
    } finally {
      await ctxA.close();
      await ctxB.close();
    }
  });

  test('responsive matrix (320px, 390px, 960/961 boundary, 1280px) with long filename has zero overflow and single panel', async ({
    browser,
  }) => {
    const ctx = await browser.newContext({
      baseURL: hub().baseURL,
      storageState: reviewerAState,
      viewport: { width: 320, height: 640 },
    });

    try {
      const page = await ctx.newPage();
      collectPageErrors(page, errors);
      await page.goto(artifactPage(projectId, longFileArtifactId), {
        waitUntil: 'domcontentloaded',
      });
      await expect(page.locator('.html-review-toggle')).toBeVisible({ timeout: 30_000 });
      await page.locator('.html-review-toggle').click();
      await expect(page.locator('scion-html-review-panel')).toHaveCount(1);

      const viewports = [
        { width: 320, height: 640, narrow: true },
        { width: 390, height: 844, narrow: true },
        { width: 960, height: 800, narrow: true },
        { width: 961, height: 800, narrow: false },
        { width: 1280, height: 900, narrow: false },
      ];

      for (const vp of viewports) {
        await page.setViewportSize({ width: vp.width, height: vp.height });
        await assertNoHorizontalOverflow(page, `ordinary ${vp.width}px`);
        await assertToolbarButtonsWithinViewport(
          page,
          '.entry-bar .buttons',
          `ordinary ${vp.width}px`
        );
        await expect(page.locator('scion-html-review-panel')).toHaveCount(1);
        if (vp.narrow) {
          await expect(page.locator('.html-rail-sheet-toggle')).toBeVisible();
          await expect(page.locator('.html-review-rail')).toBeHidden();
        } else {
          await expect(page.locator('.html-rail-sheet-toggle')).toBeHidden();
          await expect(page.locator('.html-review-rail')).toBeVisible();
        }
      }

      // Check expanded layout across the same viewport matrix.
      await page.setViewportSize({ width: 1280, height: 900 });
      await page.locator('.html-expand-toggle').click();
      await expect(page.locator('.html-expanded-toolbar')).toBeVisible();

      for (const vp of viewports) {
        await page.setViewportSize({ width: vp.width, height: vp.height });
        await assertNoHorizontalOverflow(page, `expanded ${vp.width}px`);
        await assertToolbarButtonsWithinViewport(
          page,
          '.html-expanded-actions',
          `expanded ${vp.width}px`
        );
        await expect(page.locator('scion-html-review-panel')).toHaveCount(1);
        if (vp.narrow) {
          await expect(page.locator('.html-rail-sheet-toggle')).toBeVisible();
          await expect(page.locator('.html-review-rail')).toBeHidden();
        } else {
          await expect(page.locator('.html-rail-sheet-toggle')).toBeHidden();
          await expect(page.locator('.html-review-rail')).toBeVisible();
        }
      }

      await page.close();
    } finally {
      await ctx.close();
    }
  });
});
