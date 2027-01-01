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
 * Real-Hub Chromium E2E coverage for HTML discussion navigation and thread
 * actions (ptone/scion#12164):
 * - Two unrelated reviewers + read-only principal on a real Hub
 * - Non-author participant closes another reviewer's thread (co-located Reply + Close thread)
 * - Private draft create & discard on closed thread leaves it closed
 * - Submitting a reply from Closed atomically reopens the same thread live on both viewers
 * - Zero reply counts omitted; positive reply counts rendered bottom-right
 * - Flat detail (no nested card outlines), distinct list card surface in light & dark themes
 * - Multi-thread bubble (> 3 preview limit + private note) opens scoped rail directly (no chooser)
 */

import { readFileSync } from 'node:fs';
import { dirname, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';

import { expect, test } from '@playwright/test';

import { createSession } from '../harness/auth.js';
import {
  admin,
  artifactPage,
  collectPageErrors,
  createProject,
  hub,
  publish,
  scrollFrameTargetIntoView,
} from './fixtures.js';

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

test.describe('HTML discussion navigation and thread actions (#12164)', () => {
  test.describe.configure({ mode: 'serial' });

  let projectId = '';
  let artifactId = '';
  let reviewerAState = '';
  let reviewerBState = '';
  let readOnlyState = '';
  const errors: string[] = [];

  test.afterEach(() => {
    const found = errors.splice(0);
    expect(found, 'no page errors or review console errors').toEqual([]);
  });

  test.beforeAll(async () => {
    await setHtmlReviewsExperiment(true);
    const stamp = Date.now().toString(36);
    projectId = await createProject(`html-review-12164-${stamp}`);

    const emailA = `rev-a-${stamp}@e2e.test`;
    const emailB = `rev-b-${stamp}@e2e.test`;
    const emailRO = `ro-${stamp}@e2e.test`;

    const sessA = await createSession(hub().baseURL, {
      email: emailA,
      role: 'member',
      displayName: 'Alice Reviewer',
    });
    const sessB = await createSession(hub().baseURL, {
      email: emailB,
      role: 'member',
      displayName: 'Bob Reviewer',
    });
    const sessRO = await createSession(hub().baseURL, {
      email: emailRO,
      role: 'member',
      displayName: 'Charlie Viewer',
    });
    reviewerAState = sessA.storageStatePath;
    reviewerBState = sessB.storageStatePath;
    readOnlyState = sessRO.storageStatePath;

    const roles = await admin('GET', `/api/v1/projects/${projectId}/members/assignable-roles`);
    const memberRole = (
      (roles.body as { items?: Array<{ id: string; name: string }> }).items ?? []
    ).find((r) => r.name === 'project-member');
    expect(memberRole).toBeTruthy();

    for (const principalId of [emailA, emailB]) {
      const added = await admin('POST', `/api/v1/projects/${projectId}/members`, {
        roleDefinitionId: memberRole!.id,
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
      title: 'Discussion Actions 12164',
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

    // Grant review to Reviewer A and Reviewer B, and read-only to Charlie Viewer.
    for (const uid of [sessA.user.id, sessB.user.id]) {
      const grant = await admin('POST', `/api/v1/artifacts/${artifactId}/grants`, {
        subjectKind: 'principal',
        subjectRef: `user:${uid}`,
        permission: 'review',
      });
      expect([200, 201]).toContain(grant.status);
    }
    const roGrant = await admin('POST', `/api/v1/artifacts/${artifactId}/grants`, {
      subjectKind: 'principal',
      subjectRef: `user:${sessRO.user.id}`,
      permission: 'read',
    });
    expect([200, 201]).toContain(roGrant.status);
  });

  test.afterAll(async () => {
    await setHtmlReviewsExperiment(null);
  });

  test('participant closes another reviewer thread, private discard keeps it closed, reply submit reopens live; read-only denied', async ({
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
    const ctxRO = await browser.newContext({
      baseURL: hub().baseURL,
      storageState: readOnlyState,
      viewport: { width: 1280, height: 900 },
    });

    try {
      const pageA = await ctxA.newPage();
      const pageB = await ctxB.newPage();
      const pageRO = await ctxRO.newPage();
      collectPageErrors(pageA, errors);
      collectPageErrors(pageB, errors);
      collectPageErrors(pageRO, errors);

      // 1. Reviewer A creates a thread on pricing-annual.
      await pageA.goto(artifactPage(projectId, artifactId), { waitUntil: 'domcontentloaded' });
      await pageA.locator('.html-review-toggle').click();
      await expect(pageA.locator('scion-html-review-panel .gutter')).toContainText('Open threads');

      const frameA = pageA.frameLocator('.untrusted iframe');
      const noteA = pageA.locator('scion-review-note-dialog');
      const targetA = frameA.locator('[data-review-id="pricing-annual"]');
      await scrollFrameTargetIntoView(pageA, targetA);
      await targetA.click({ button: 'right', position: { x: 8, y: 8 } });
      await noteA.locator('textarea').first().fill('Check annual discount percentage');
      await noteA.locator('sl-button[variant="primary"]').click();
      await pageA
        .locator('scion-html-review-panel .toolbar')
        .getByRole('button', { name: /^Submit 1$/ })
        .click();
      await pageA.locator('scion-review-submit-dialog sl-button[variant="primary"]').click();
      await expect(pageA.locator('scion-html-review-panel [data-pending-id]')).toHaveCount(0);

      // Zero reply count is omitted completely; card surface is distinct from rail in light & dark themes.
      const cardA = pageA.locator('scion-html-review-panel [data-thread-id]').first();
      await expect(cardA).toBeVisible();
      await expect(cardA.locator('[data-reply-count]')).toHaveCount(0);
      expect(await cardA.textContent()).not.toContain('0 replies');

      for (const theme of ['light', 'dark'] as const) {
        await pageA.evaluate((t) => {
          document.documentElement.setAttribute('data-theme', t);
          document.documentElement.classList.toggle('sl-theme-dark', t === 'dark');
        }, theme);
        const gutterBg = await pageA
          .locator('scion-html-review-panel .gutter')
          .evaluate((el) => getComputedStyle(el).backgroundColor);
        const cardBg = await pageA
          .locator('scion-html-review-panel .thread-card')
          .first()
          .evaluate((el) => getComputedStyle(el).backgroundColor);
        expect(gutterBg, `${theme} theme gutter bg`).not.toBe('');
        expect(cardBg, `${theme} theme card bg`).not.toBe(gutterBg);
      }

      // 2. Reviewer B (unrelated participant who never posted) opens Reviewer A's thread.
      await pageB.goto(artifactPage(projectId, artifactId), { waitUntil: 'domcontentloaded' });
      await pageB.locator('.html-review-toggle').click();
      const cardB = pageB.locator('scion-html-review-panel [data-thread-id]', {
        hasText: 'Check annual discount percentage',
      });
      await expect(cardB).toBeVisible({ timeout: 15_000 });
      await cardB.click();

      const detailB = pageB.locator('scion-html-review-panel [data-active-thread]');
      await expect(detailB).toBeVisible();
      // Flat detail: no enclosing .card outline, no .card message boxes.
      expect(await detailB.evaluate((el) => el.classList.contains('card'))).toBe(false);
      await expect(detailB.locator('.thread-message')).toHaveCount(1);
      // Reply and Close thread co-located after last message.
      const footerB = detailB.locator('[data-detail-footer-actions]');
      await expect(footerB).toContainText('Reply');
      await expect(footerB).toContainText('Close thread');

      // Reviewer B closes Reviewer A's thread -> Close thread gone, Reopen thread NOT shown, reopen hint shown.
      await footerB.getByRole('button', { name: 'Close thread' }).click();
      await expect(detailB.locator('[data-reopen-hint]')).toContainText(
        'Submitting a reply reopens this thread'
      );
      await expect(footerB).not.toContainText('Reopen thread');
      await expect(footerB).toContainText('Reply');

      // 3. Reviewer B saves a private reply draft on the closed thread, then discards it -> stays closed!
      const noteB = pageB.locator('scion-review-note-dialog');
      await footerB.getByRole('button', { name: 'Reply', exact: true }).click();
      await noteB.locator('textarea').first().fill('Temporary private draft');
      await noteB.locator('sl-button[variant="primary"]').click();
      const pendingB = pageB.locator('scion-html-review-panel [data-pending-id]').first();
      await expect(pendingB).toBeVisible();
      await pendingB.getByRole('button', { name: 'Discard' }).click();
      await expect(pageB.locator('scion-html-review-panel [data-pending-id]')).toHaveCount(0);
      await expect(detailB).toContainText('Closed ·');

      // 4. Reviewer B navigates to Closed list, opens the thread, drafts & submits a reply ->
      // atomically reopens live on BOTH Reviewer B and Reviewer A with "1 reply" at bottom-right!
      await pageB.locator('scion-html-review-panel .filter-btn', { hasText: 'Closed' }).click();
      const closedCardB = pageB.locator('scion-html-review-panel [data-thread-id]', {
        hasText: 'Check annual discount percentage',
      });
      await expect(closedCardB).toBeVisible();
      await closedCardB.click();
      await pageB
        .locator('scion-html-review-panel [data-detail-footer-actions]')
        .getByRole('button', { name: 'Reply', exact: true })
        .click();
      await noteB.locator('textarea').first().fill('Reopening with updated numbers');
      await noteB.locator('sl-button[variant="primary"]').click();
      await pageB
        .locator('scion-html-review-panel .toolbar')
        .getByRole('button', { name: /^Submit 1$/ })
        .click();
      await pageB.locator('scion-review-submit-dialog sl-button[variant="primary"]').click();
      await expect(pageB.locator('scion-html-review-panel [data-pending-id]')).toHaveCount(0);

      // Thread reopened live on Reviewer A's Open list with bottom-right "1 reply".
      const reopenedCardA = pageA.locator('scion-html-review-panel [data-thread-id]', {
        hasText: 'Check annual discount percentage',
      });
      await expect(reopenedCardA.locator('.card-footer [data-reply-count]')).toHaveText('1 reply', {
        timeout: 15_000,
      });

      // 5. Read-only viewer Charlie sees the reopened thread but has NO Reply or Close thread controls.
      await pageRO.goto(artifactPage(projectId, artifactId), { waitUntil: 'domcontentloaded' });
      await pageRO.locator('.html-review-toggle').click();
      const cardRO = pageRO.locator('scion-html-review-panel [data-thread-id]', {
        hasText: 'Check annual discount percentage',
      });
      await expect(cardRO).toBeVisible({ timeout: 15_000 });
      await cardRO.click();
      const detailRO = pageRO.locator('scion-html-review-panel [data-active-thread]');
      await expect(detailRO).toBeVisible();
      await expect(detailRO.locator('[data-detail-footer-actions]')).toHaveCount(0);

      await pageA.close();
      await pageB.close();
      await pageRO.close();
    } finally {
      await ctxA.close();
      await ctxB.close();
      await ctxRO.close();
    }
  });

  test('multi-thread bubble (> 3 preview limit + private pending) opens scoped rail directly with no chooser on desktop and 390px mobile', async ({
    browser,
  }) => {
    const ctxA = await browser.newContext({
      baseURL: hub().baseURL,
      storageState: reviewerAState,
      viewport: { width: 1280, height: 900 },
    });

    try {
      const page = await ctxA.newPage();
      collectPageErrors(page, errors);

      await page.goto(artifactPage(projectId, artifactId), { waitUntil: 'domcontentloaded' });
      await page.locator('.html-review-toggle').click();
      await expect(page.locator('scion-html-review-panel .gutter')).toContainText('Open threads');

      const frame = page.frameLocator('.untrusted iframe');
      const target = frame.locator('[data-review-id="pricing-annual"]');
      const note = page.locator('scion-review-note-dialog');
      const ta = note.locator('textarea').first();

      // Add 3 more threads on pricing-annual (total 4 shared > 3-item preview limit).
      for (const body of ['Second annual note', 'Third annual note', 'Fourth annual note']) {
        await scrollFrameTargetIntoView(page, target);
        await target.click({ button: 'right', position: { x: 8, y: 8 } });
        await expect(ta).toBeVisible();
        await ta.fill(body);
        await note.locator('sl-button[variant="primary"]').click();
        await expect(ta).toBeHidden();
      }
      await page
        .locator('scion-html-review-panel .toolbar')
        .getByRole('button', { name: /^Submit 3$/ })
        .click();
      const submitConfirm = page.locator('scion-review-submit-dialog sl-button[variant="primary"]');
      await submitConfirm.click();
      await expect(submitConfirm).toBeHidden();
      await expect(page.locator('scion-html-review-panel [data-pending-id]')).toHaveCount(0);
      await expect(page.locator('scion-html-review-panel [data-thread-id]')).toHaveCount(4);

      // Add 1 private pending note on pricing-annual.
      await scrollFrameTargetIntoView(page, target);
      await target.click({ button: 'right', position: { x: 8, y: 8 } });
      await expect(ta).toBeVisible();
      await ta.fill('Private scratch note');
      await note.locator('sl-button[variant="primary"]').click();
      await expect(ta).toBeHidden();

      const bubble = page.locator('.html-comment-bubble[data-bubble-id="tag:pricing-annual"]');
      await expect(bubble).toHaveAttribute('data-shared-count', '4', { timeout: 15_000 });
      await expect(bubble).toHaveAttribute('data-private-count', '1');

      // Click bubble -> NO chooser; opens scoped rail with all 4 shared threads + private pending separate.
      await bubble.click();
      await expect(page.locator('.html-bubble-popover[data-popover-mode="chooser"]')).toHaveCount(
        0
      );
      const heading = page.locator('scion-html-review-panel [data-target-scope-heading]');
      await expect(heading).toBeVisible();
      await expect(heading).toContainText('4 threads');
      await expect(page.locator('scion-html-review-panel [data-thread-id]')).toHaveCount(4);
      await expect(page.locator('scion-html-review-panel [data-pending-id]')).toHaveCount(1);

      // Select one thread, then Back returns to scoped list; All threads restores full list.
      await page
        .locator('scion-html-review-panel [data-thread-id]', { hasText: 'Fourth annual note' })
        .click();
      await expect(page.locator('scion-html-review-panel [data-active-thread]')).toContainText(
        'Fourth annual note'
      );
      await page.locator('scion-html-review-panel [data-action="back-from-detail"]').click();
      await expect(heading).toBeVisible();
      await page.locator('scion-html-review-panel [data-action="all-threads"]').click();
      await expect(heading).toHaveCount(0);

      // Narrow 390px viewport: clicking multi-thread bubble opens mobile rail drawer directly, no chooser.
      // Wait for the mobile breakpoint and the iframe's throttled visibleLayout update to settle
      // before clicking so the bubble does not jump underneath the pointer mid-click.
      await page.setViewportSize({ width: 390, height: 844 });
      await expect(page.locator('.html-rail-sheet-toggle')).toBeVisible();
      await expect(bubble).toBeVisible();
      await expect(async () => {
        const [frameBox, targetBox, bubbleBox] = await Promise.all([
          page.locator('.untrusted iframe').boundingBox(),
          frame.locator('[data-review-id="pricing-annual"]').boundingBox(),
          bubble.boundingBox(),
        ]);
        expect(frameBox).not.toBeNull();
        expect(targetBox).not.toBeNull();
        expect(bubbleBox).not.toBeNull();
        const expectedTop =
          frameBox!.y +
          Math.max(6, Math.min(frameBox!.height - 30, targetBox!.y - frameBox!.y - 8));
        expect(Math.abs(bubbleBox!.y - expectedTop)).toBeLessThanOrEqual(4);
        expect(bubbleBox!.x + bubbleBox!.width).toBeLessThanOrEqual(
          frameBox!.x + frameBox!.width + 2
        );
      }).toPass({ timeout: 5_000 });
      await bubble.click();
      await expect(page.locator('.html-bubble-popover[data-popover-mode="chooser"]')).toHaveCount(
        0
      );
      await expect(page.locator('.html-review-rail.sheet-open')).toBeVisible();
      await expect(heading).toBeVisible();
      await expect(heading).toContainText('4 threads');

      await page.close();
    } finally {
      await ctxA.close();
    }
  });
});
