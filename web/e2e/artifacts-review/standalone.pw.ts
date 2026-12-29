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
 * Standalone PWA artifact navigation (ptone/scion#11723):
 *
 * - Normal browser mode keeps target="_blank" for "Open in new tab" and
 *   "Open raw", opening a new tab as before.
 * - In `display-mode: standalone` (and iOS `navigator.standalone`), HTML
 *   artifact views and raw inline files open in the same window inside the
 *   app's full-screen viewer with a fixed "Back to Scion" control, never
 *   stranding the user in a chrome-less window.
 * - Navigating directly to `?fullscreen=1` in standalone mode opens the
 *   full-screen artifact view with the fixed "Back to Scion" control.
 */

import { readFileSync } from 'node:fs';
import { dirname, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';

import { expect, test } from '@playwright/test';
import type { BrowserContext, Page } from '@playwright/test';

import { createSession } from '../harness/auth.js';
import {
  admin,
  artifactPage,
  createProject,
  hub,
  openArtifact,
  publish,
  setExperiments,
} from './fixtures.js';

const HERE = dirname(fileURLToPath(import.meta.url));
const KIT_DIR = resolve(HERE, '../../../pkg/artifacts/testdata/html-review');

const REVIEWABLE_HTML_DOC = `<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <title>Standalone Review Dashboard</title>
  <link rel="stylesheet" href="./scion-review.css">
</head>
<body>
  <main>
    <h1 data-review-id="title">Operations Dashboard</h1>
    <button
      type="button"
      id="metric-btn"
      data-review-id="metric-latency"
      data-clicks="0"
      style="display:block;padding:16px;margin:16px 0;font-size:16px;"
    >
      P95 Latency: 142ms
    </button>
  </main>
  <script>
    (function () {
      var btn = document.getElementById('metric-btn');
      if (!btn) return;
      btn.addEventListener('click', function () {
        var n = Number(btn.getAttribute('data-clicks') || '0') + 1;
        btn.setAttribute('data-clicks', String(n));
      });
    })();
  </script>
  <script src="./scion-review-helper.js"></script>
</body>
</html>`;

const REVIEWABLE_MANIFEST = JSON.stringify({
  schemaVersion: 1,
  files: [
    {
      path: 'index.html',
      targets: [
        { id: 'title', label: 'Operations Dashboard' },
        { id: 'metric-latency', label: 'P95 Latency metric' },
      ],
    },
  ],
});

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

const HTML_DOC = '<!doctype html><html><body><h1>Standalone HTML Artifact</h1></body></html>';
const APP_HTML_DOC = `<!doctype html>
<html>
<body>
<h1>Standalone Interactive App</h1>
<script>
window.addEventListener('message', (e) => {
  if (!e.data || e.data.type !== 'scion.app.v1:bootstrap' || !e.ports || !e.ports[0]) return;
  const port = e.ports[0];
  port.start();
  port.postMessage({
    protocol: 'scion.app.v1',
    mountId: e.data.mountId,
    generation: e.data.generation,
    type: 'ready',
    correlationId: 'frame:ready',
    payload: { file: 'index.html', channels: ['app'] },
  });
});
</script>
</body>
</html>`;
const LONG_RAW = [
  '# Standalone Raw File',
  '',
  ...Array.from({ length: 80 }, (_, i) => `Line ${i + 1}: raw content for scroll check.`),
].join('\n');
const EXTRA_JSON = '{"standalone":true}\n';

async function emulateDisplayModeStandalone(context: BrowserContext): Promise<void> {
  await context.addInitScript(() => {
    const origMatchMedia = window.matchMedia.bind(window);
    window.matchMedia = (query: string): MediaQueryList => {
      if (query === '(display-mode: standalone)') {
        return {
          matches: true,
          media: query,
          onchange: null,
          addListener: () => {},
          removeListener: () => {},
          addEventListener: () => {},
          removeEventListener: () => {},
          dispatchEvent: () => false,
        } as MediaQueryList;
      }
      return origMatchMedia(query);
    };
  });
}

async function emulateIosStandalone(context: BrowserContext): Promise<void> {
  await context.addInitScript(() => {
    Object.defineProperty(window.navigator, 'standalone', {
      value: true,
      configurable: true,
    });
  });
}

async function settledPages(context: BrowserContext, page: Page): Promise<number> {
  await page.waitForTimeout(400);
  return context.pages().length;
}

let project = '';
let htmlArtifactId = '';
let appArtifactId = '';
let mdArtifactId = '';

test.describe.configure({ mode: 'serial' });

test.beforeAll(async () => {
  await setExperiments(true);
  project = await createProject(`e2e-standalone-${Date.now().toString(36)}`);
  const htmlArt = await publish({
    project,
    title: 'Standalone HTML',
    entry: 'index.html',
    files: { 'index.html': Buffer.from(HTML_DOC) },
  });
  htmlArtifactId = htmlArt.id;

  const appArt = await publish({
    project,
    title: 'Standalone Interactive App',
    entry: 'index.html',
    files: {
      'index.html': Buffer.from(APP_HTML_DOC),
      'scion-app.json': Buffer.from(
        JSON.stringify({
          schemaVersion: 1,
          actions: {
            move: {
              label: 'Move',
              mode: 'typed',
              input: {},
              output: { ok: { kind: 'boolean' } },
            },
          },
          state: { scope: 'shared' },
        })
      ),
    },
  });
  appArtifactId = appArt.id;

  const mdArt = await publish({
    project,
    title: 'Standalone Markdown',
    entry: 'notes.md',
    files: {
      'notes.md': Buffer.from(LONG_RAW),
      'data.json': Buffer.from(EXTRA_JSON),
    },
  });
  mdArtifactId = mdArt.id;
});

test.afterAll(async () => {
  await setExperiments(null);
});

test('normal browser mode keeps Open in new tab and Open raw opening new tabs', async ({
  page,
  context,
}) => {
  await openArtifact(page, project, htmlArtifactId);

  const openNewTab = page.locator('scion-page-artifact-detail .entry-bar sl-button', {
    hasText: 'Open in new tab',
  });
  await expect(openNewTab).toBeVisible();
  await expect(openNewTab).toHaveAttribute('target', '_blank');

  const htmlPopupPromise = context.waitForEvent('page');
  await openNewTab.click();
  const htmlPopup = await htmlPopupPromise;
  await htmlPopup.waitForLoadState('domcontentloaded');
  expect(htmlPopup.url()).toContain('/api/v1/artifacts/view/');
  await htmlPopup.close();

  await openArtifact(page, project, mdArtifactId);
  const openRaw = page.locator('scion-page-artifact-detail .entry-bar sl-button', {
    hasText: 'Open raw',
  });
  await expect(openRaw).toBeVisible();
  await expect(openRaw).toHaveAttribute('target', '_blank');

  const rawPopupPromise = context.waitForEvent('page');
  await openRaw.click();
  const rawPopup = await rawPopupPromise;
  await rawPopup.waitForLoadState('domcontentloaded');
  expect(rawPopup.url()).toContain('/files/notes.md');
  await rawPopup.close();
});

test('display-mode: standalone opens HTML and raw artifact views in-app with fixed Back to Scion', async ({
  browser,
}) => {
  const context = await browser.newContext({
    viewport: { width: 390, height: 844 },
  });
  await emulateDisplayModeStandalone(context);
  const page = await context.newPage();

  try {
    // 1. HTML artifact: "Open in full view" opens in-app without a new tab.
    await openArtifact(page, project, htmlArtifactId);
    const startPages = context.pages().length;

    const openFullView = page.locator('scion-page-artifact-detail .standalone-open-view');
    await expect(openFullView).toBeVisible();
    await expect(openFullView).not.toHaveAttribute('target', '_blank');

    await openFullView.click();
    expect(await settledPages(context, page)).toBe(startPages);

    const shell = page.locator('scion-artifact-standalone-view .standalone-shell');
    await expect(shell).toBeVisible();
    const backBtn = page.locator('scion-artifact-standalone-view .back-to-scion-btn');
    await expect(backBtn).toBeVisible();
    await expect(backBtn).toContainText('Back to Scion');
    await expect(page.locator('scion-artifact-standalone-view .close-btn')).toHaveCount(0);

    // Filename is visually hidden on small screens (390px) while remaining in DOM for assistive tech.
    const titleEl = page.locator('scion-artifact-standalone-view .standalone-title');
    await expect(titleEl).toHaveText('index.html');
    const titleBox = await titleEl.boundingBox();
    expect(titleBox === null || (titleBox.width <= 1 && titleBox.height <= 1)).toBe(true);

    // Header bar has no horizontal overflow on narrow mobile viewport.
    const mobileBarOverflow = await page
      .locator('scion-artifact-standalone-view .standalone-bar')
      .evaluate((el) => el.scrollWidth > el.clientWidth);
    expect(mobileBarOverflow).toBe(false);

    const iframe = page.locator('scion-artifact-standalone-view .untrusted iframe');
    await expect(iframe).toHaveAttribute('sandbox', 'allow-scripts');
    await expect(iframe).toHaveAttribute('src', /\/api\/v1\/artifacts\/view\//);

    const standaloneBody = page.locator('scion-artifact-standalone-view .standalone-body');
    const untrustedBar = page.locator('scion-artifact-standalone-view .untrusted-bar');
    const frameWrap = page.locator('scion-artifact-standalone-view .untrusted-frame-wrap');
    await expect(frameWrap).toBeVisible();
    await expect(iframe).toBeVisible();

    const [bodyBox, barBox, wrapBox, iframeBox] = await Promise.all([
      standaloneBody.boundingBox(),
      untrustedBar.boundingBox(),
      frameWrap.boundingBox(),
      iframe.boundingBox(),
    ]);
    expect(bodyBox).not.toBeNull();
    expect(barBox).not.toBeNull();
    expect(wrapBox).not.toBeNull();
    expect(iframeBox).not.toBeNull();

    const expectedMinHeight = bodyBox!.height - barBox!.height - 8;
    expect(wrapBox!.height).toBeGreaterThanOrEqual(expectedMinHeight);
    expect(iframeBox!.height).toBeGreaterThanOrEqual(expectedMinHeight);
    expect(iframeBox!.height).toBeGreaterThan(bodyBox!.height * 0.85);

    await backBtn.click();
    await expect(shell).toBeHidden();

    // 2. Markdown artifact: Preview "Open raw" opens in-app and Back to Scion stays fixed on scroll.
    await openArtifact(page, project, mdArtifactId);
    const openRaw = page.locator('scion-page-artifact-detail .standalone-open-raw');
    await expect(openRaw).toBeVisible();
    await expect(openRaw).not.toHaveAttribute('target', '_blank');

    await openRaw.click();
    expect(await settledPages(context, page)).toBe(startPages);

    const rawText = page.locator('scion-artifact-standalone-view .raw-text');
    await expect(rawText).toContainText('# Standalone Raw File');
    await expect(rawText).toContainText('Line 80: raw content for scroll check.');

    // Scroll body down and verify Back to Scion remains pinned near top of viewport.
    await page.locator('scion-artifact-standalone-view .standalone-body').evaluate((el) => {
      el.scrollTop = el.scrollHeight;
    });
    const backBox = await backBtn.boundingBox();
    expect(backBox).not.toBeNull();
    expect(backBox!.y).toBeGreaterThanOrEqual(0);
    expect(backBox!.y).toBeLessThan(80);

    await backBtn.click();
    await expect(shell).toBeHidden();

    // 3. Files tab "Open raw data.json" also opens in-app without a new tab.
    await page.locator('scion-page-artifact-detail sl-tab[panel="files"]').click();
    const fileRawBtn = page.locator(
      'scion-page-artifact-detail sl-icon-button[label="Open raw data.json"]'
    );
    await expect(fileRawBtn).toBeVisible();
    await expect(fileRawBtn).not.toHaveAttribute('target', '_blank');
    await fileRawBtn.click();
    expect(await settledPages(context, page)).toBe(startPages);
    await expect(rawText).toContainText('{"standalone":true}');
    await backBtn.click();
    await expect(shell).toBeHidden();

    // 4. Files tab preview eye icon -> chat-file-preview dialog -> Open raw in standalone viewer
    //    must keep keyboard focus inside the standalone viewer (not trapped by <sl-dialog>).
    const previewEyeBtn = page.locator(
      'scion-page-artifact-detail sl-icon-button[label="View data.json"]'
    );
    await expect(previewEyeBtn).toBeVisible();
    await previewEyeBtn.click();

    const previewDialog = page.locator('scion-chat-file-preview sl-dialog.file-preview-dialog');
    await expect(previewDialog).toBeVisible();
    const previewOpenRaw = page.locator('scion-chat-file-preview .standalone-open-raw');
    await expect(previewOpenRaw).toBeVisible();
    await previewOpenRaw.click();
    expect(await settledPages(context, page)).toBe(startPages);

    const previewStandaloneBack = page.locator(
      'scion-chat-file-preview scion-artifact-standalone-view .back-to-scion-btn'
    );
    const previewStandaloneShell = page.locator(
      'scion-chat-file-preview scion-artifact-standalone-view .standalone-shell'
    );
    await expect(previewStandaloneShell).toBeVisible();
    await expect(previewDialog).toBeHidden();
    await expect(
      page.locator('scion-chat-file-preview scion-artifact-standalone-view .raw-text')
    ).toContainText('{"standalone":true}');

    // Focus the Back to Scion button and verify focus stays inside the standalone viewer
    // across focus and Tab (not trapped back into <sl-dialog>).
    await previewStandaloneBack.locator('button').focus();
    const isFocusedInStandalone = (): Promise<boolean> =>
      page.evaluate(() => {
        let active: Element | null = document.activeElement;
        let sawStandalone = false;
        while (active) {
          if (active.tagName.toLowerCase() === 'scion-artifact-standalone-view') {
            sawStandalone = true;
          }
          const next: Element | null = active.shadowRoot?.activeElement ?? null;
          if (!next || next === active) break;
          active = next;
        }
        return sawStandalone;
      });
    expect(await isFocusedInStandalone()).toBe(true);
    await page.keyboard.press('Tab');
    expect(await isFocusedInStandalone()).toBe(true);

    // Keyboard activation on Back to Scion closes the standalone viewer and restores the preview dialog.
    await previewStandaloneBack.locator('button').focus();
    await page.keyboard.press('Enter');
    await expect(previewStandaloneShell).toBeHidden();
    await expect(previewDialog).toBeVisible();
    await page.keyboard.press('Escape');
    await expect(previewDialog).toBeHidden();

    // 5. Direct ?fullscreen=1 URL in standalone mode opens full-screen view with Back to Scion.
    await page.goto(
      new URL(`${artifactPage(project, htmlArtifactId)}?fullscreen=1`, page.url()).toString(),
      { waitUntil: 'domcontentloaded' }
    );
    await expect(shell).toBeVisible({ timeout: 30_000 });
    await expect(backBtn).toBeVisible();
    await backBtn.click();
    await expect(shell).toBeHidden();
    expect(new URL(page.url()).searchParams.has('fullscreen')).toBe(false);
  } finally {
    await context.close();
  }
});

test('iOS navigator.standalone opens raw artifact view in-app with Back to Scion', async ({
  browser,
}) => {
  const context = await browser.newContext({
    viewport: { width: 390, height: 844 },
  });
  await emulateIosStandalone(context);
  const page = await context.newPage();

  try {
    await openArtifact(page, project, mdArtifactId);
    const startPages = context.pages().length;

    const openRaw = page.locator('scion-page-artifact-detail .standalone-open-raw');
    await expect(openRaw).toBeVisible();
    await openRaw.click();
    expect(await settledPages(context, page)).toBe(startPages);

    const backBtn = page.locator('scion-artifact-standalone-view .back-to-scion-btn');
    await expect(backBtn).toBeVisible();
    await expect(backBtn).toContainText('Back to Scion');
    await expect(page.locator('scion-artifact-standalone-view .raw-text')).toContainText(
      '# Standalone Raw File'
    );

    await backBtn.click();
    await expect(page.locator('scion-artifact-standalone-view .standalone-shell')).toBeHidden();
  } finally {
    await context.close();
  }
});

test('desktop standalone HTML artifact view fills the standalone body height', async ({
  browser,
}) => {
  const context = await browser.newContext({
    viewport: { width: 1280, height: 900 },
  });
  await emulateDisplayModeStandalone(context);
  const page = await context.newPage();

  try {
    await openArtifact(page, project, htmlArtifactId);

    const openFullView = page.locator('scion-page-artifact-detail .standalone-open-view');
    await expect(openFullView).toBeVisible();
    await openFullView.click();

    const shell = page.locator('scion-artifact-standalone-view .standalone-shell');
    await expect(shell).toBeVisible();

    const standaloneBody = page.locator('scion-artifact-standalone-view .standalone-body');
    const untrustedBar = page.locator('scion-artifact-standalone-view .untrusted-bar');
    const frameWrap = page.locator('scion-artifact-standalone-view .untrusted-frame-wrap');
    const iframe = page.locator('scion-artifact-standalone-view .untrusted iframe');

    await expect(frameWrap).toBeVisible();
    await expect(iframe).toBeVisible();

    const [bodyBox, barBox, wrapBox, iframeBox] = await Promise.all([
      standaloneBody.boundingBox(),
      untrustedBar.boundingBox(),
      frameWrap.boundingBox(),
      iframe.boundingBox(),
    ]);
    expect(bodyBox).not.toBeNull();
    expect(barBox).not.toBeNull();
    expect(wrapBox).not.toBeNull();
    expect(iframeBox).not.toBeNull();

    // Wrapper and iframe must fill the standalone body below the untrusted bar
    // (not collapse to the default 150px replaced-element height).
    const expectedMinHeight = bodyBox!.height - barBox!.height - 8;
    expect(wrapBox!.height).toBeGreaterThanOrEqual(expectedMinHeight);
    expect(iframeBox!.height).toBeGreaterThanOrEqual(expectedMinHeight);
    expect(iframeBox!.height).toBeGreaterThan(bodyBox!.height * 0.85);
  } finally {
    await context.close();
  }
});

test('standalone HTML Review at 390x844: full-view handoff, one-tap selection without activation, repeat-entry draft preservation, read-only, and experiment-off', async ({
  browser,
}) => {
  await setHtmlReviewsExperiment(true);
  const helperJs = readFileSync(resolve(KIT_DIR, 'scion-review-helper.js'));
  const reviewCss = readFileSync(resolve(KIT_DIR, 'scion-review.css'));
  const reviewArt = await publish({
    project,
    title: 'Standalone Reviewable Dashboard',
    entry: 'index.html',
    files: {
      'index.html': Buffer.from(REVIEWABLE_HTML_DOC),
      'scion-review-helper.js': helperJs,
      'scion-review.css': reviewCss,
      'scion-review.json': Buffer.from(REVIEWABLE_MANIFEST),
    },
  });

  const stamp = Date.now().toString(36);
  const readOnlyEmail = `standalone-ro-${stamp}@e2e.test`;
  const roSession = await createSession(hub().baseURL, {
    email: readOnlyEmail,
    role: 'member',
    displayName: 'Read Only Viewer',
  });
  const grantRes = await admin('POST', `/api/v1/artifacts/${reviewArt.id}/grants`, {
    subjectKind: 'principal',
    subjectRef: `user:${roSession.user.id}`,
    permission: 'read',
  });
  expect([200, 201]).toContain(grantRes.status);

  const reviewerCtx = await browser.newContext({
    viewport: { width: 390, height: 844 },
    hasTouch: true,
    isMobile: true,
  });
  await emulateDisplayModeStandalone(reviewerCtx);
  const page = await reviewerCtx.newPage();

  const roCtx = await browser.newContext({
    baseURL: hub().baseURL,
    storageState: roSession.storageStatePath,
    viewport: { width: 390, height: 844 },
    hasTouch: true,
    isMobile: true,
  });
  await emulateDisplayModeStandalone(roCtx);

  try {
    // 1. Direct ?fullscreen=1 opens standalone full view with Review button.
    await openArtifact(page, project, reviewArt.id);
    await page.goto(
      new URL(`${artifactPage(project, reviewArt.id)}?fullscreen=1`, page.url()).toString(),
      { waitUntil: 'domcontentloaded' }
    );

    const shell = page.locator('scion-artifact-standalone-view .standalone-shell');
    const standaloneReviewBtn = page.locator(
      'scion-artifact-standalone-view [data-testid="standalone-review-btn"]'
    );
    await expect(shell).toBeVisible({ timeout: 30_000 });
    await expect(standaloneReviewBtn).toBeVisible();

    // Clicking Review in standalone bar closes standalone, strips ?fullscreen=1,
    // and opens the Preview Review panel on the same version and entry.
    await standaloneReviewBtn.click();
    await expect(shell).toBeHidden();
    expect(new URL(page.url()).searchParams.has('fullscreen')).toBe(false);
    await expect(page.locator('scion-html-review-panel')).toHaveCount(1);
    await expect(page.locator('.html-review-toggle')).toContainText('Review on');

    // Check zero horizontal overflow at 390px.
    const overflow = await page.evaluate(
      () => document.documentElement.scrollWidth - window.innerWidth
    );
    expect(overflow).toBeLessThanOrEqual(1);

    // 2. Arm Add comment -> one tap on clickable metric selects target without activating it.
    const addCommentBtn = page.locator('.html-toolbar-add-comment');
    await expect(addCommentBtn).toBeVisible();
    await expect(addCommentBtn).toContainText('Add comment');
    await addCommentBtn.click();
    await expect(addCommentBtn).toContainText('Click an element');

    const metricBtn = page.frameLocator('.untrusted iframe').locator('#metric-btn');
    await expect(metricBtn).toBeVisible();
    await metricBtn.click();
    await expect(metricBtn).toHaveAttribute('data-clicks', '0');

    // Composer opens with the selected target; type an unsaved draft and cancel to preserve it.
    const noteDialog = page.locator('scion-review-note-dialog');
    const noteTextarea = noteDialog.locator('textarea').first();
    await expect(noteTextarea).toBeVisible();
    await noteTextarea.fill('Latency threshold looks high');
    await noteDialog.locator('sl-button', { hasText: 'Cancel' }).click();
    await expect(noteTextarea).toBeHidden();

    const unsavedCard = page.locator('scion-html-review-panel [data-unsaved-draft="true"]');
    await expect(unsavedCard).toBeVisible();
    await expect(unsavedCard).toContainText('Latency threshold looks high');

    // Close discussion drawer, open full view, then repeat-enter Review from standalone bar.
    await page
      .locator('.html-rail-sheet-header button[aria-label="Close discussion sheet"]')
      .click();
    await expect(page.locator('.html-review-rail.sheet-open')).toHaveCount(0);

    await page.locator('scion-page-artifact-detail .standalone-open-view').click();
    await expect(shell).toBeVisible();
    await expect(standaloneReviewBtn).toBeVisible();

    // Repeat entry keeps Review open (never toggles it off) and preserves the draft.
    await standaloneReviewBtn.click();
    await expect(shell).toBeHidden();
    await expect(page.locator('scion-html-review-panel')).toHaveCount(1);
    await expect(page.locator('.html-review-toggle')).toContainText('Review on');

    await page.locator('.html-rail-sheet-toggle').click();
    await expect(page.locator('.html-review-rail.sheet-open')).toBeVisible();
    await expect(unsavedCard).toBeVisible();
    await expect(unsavedCard).toContainText('Latency threshold looks high');

    // Complete saving and submitting the comment on the Review target.
    await unsavedCard.locator('sl-button', { hasText: 'Resume editing' }).click();
    await expect(noteTextarea).toHaveValue('Latency threshold looks high');
    await noteDialog.locator('sl-button[variant="primary"]').click();
    await expect(page.locator('scion-html-review-panel [data-pending-id]')).toHaveCount(1);

    const submitBtn = page
      .locator('scion-html-review-panel .toolbar')
      .getByRole('button', { name: /^Submit 1$/ });
    await submitBtn.click();
    await page.locator('scion-review-submit-dialog sl-button[variant="primary"]').click();
    await expect(page.locator('scion-html-review-panel [data-pending-id]')).toHaveCount(0);
    await expect(page.locator('scion-html-review-panel')).toContainText(
      'Latency threshold looks high'
    );

    // 3. Read-only viewer in standalone mode can view Review (from Preview and full view)
    //    but cannot add or submit comments.
    const roPage = await roCtx.newPage();
    await roPage.goto(artifactPage(project, reviewArt.id), { waitUntil: 'domcontentloaded' });
    await expect(roPage.locator('.html-review-toggle')).toBeVisible({ timeout: 30_000 });
    await roPage.locator('scion-page-artifact-detail .standalone-open-view').click();
    await expect(roPage.locator('scion-artifact-standalone-view .standalone-shell')).toBeVisible();
    await roPage
      .locator('scion-artifact-standalone-view [data-testid="standalone-review-btn"]')
      .click();
    await expect(roPage.locator('scion-artifact-standalone-view .standalone-shell')).toBeHidden();
    await expect(roPage.locator('scion-html-review-panel')).toHaveCount(1);
    await expect(roPage.locator('.html-toolbar-add-comment')).toHaveCount(0);
    await roPage.locator('.html-rail-sheet-toggle').click();
    await expect(roPage.locator('scion-html-review-panel')).toContainText(
      'Latency threshold looks high'
    );

    // 4. Experiment-off hides Review on both installed Preview and standalone full view.
    await setHtmlReviewsExperiment(false);
    await page.goto(new URL(artifactPage(project, reviewArt.id), page.url()).toString(), {
      waitUntil: 'domcontentloaded',
    });
    await expect(page.locator('scion-page-artifact-detail .standalone-open-view')).toBeVisible({
      timeout: 30_000,
    });
    await expect(page.locator('.html-review-toggle')).toHaveCount(0);

    await page.locator('scion-page-artifact-detail .standalone-open-view').click();
    await expect(shell).toBeVisible();
    await expect(standaloneReviewBtn).toHaveCount(0);
    await page.locator('scion-artifact-standalone-view .back-to-scion-btn').click();
    await expect(shell).toBeHidden();
  } finally {
    await setHtmlReviewsExperiment(null);
    await roCtx.close();
    await reviewerCtx.close();
  }
});

test('interactive app standalone header shows one Back control, hides filename on 390x844, keeps Confirm: Off visible, and preserves closed panel', async ({
  browser,
}) => {
  const loadResp = {
    seq: 1,
    ownerDisplayName: 'Game Agent',
    ownerAvailability: 'available',
    digest: 'sha256-standalone-app',
    actions: [
      {
        name: 'move',
        label: 'Move',
        mode: 'typed',
        input: {},
        output: { ok: { kind: 'boolean' } },
      },
    ],
    enabled: true,
    binding: 'binding-standalone-app',
    expiresAt: new Date(Date.now() + 300_000).toISOString(),
    stateScope: 'shared',
    state: { board: '---------' },
    stateRevision: 1,
  };

  for (const vp of [
    { width: 390, height: 844, mobile: true },
    { width: 1280, height: 800, mobile: false },
  ]) {
    const context = await browser.newContext({ viewport: { width: vp.width, height: vp.height } });
    await emulateDisplayModeStandalone(context);
    await context.addInitScript(() => {
      const w = window as unknown as { __SCION_FEATURES__?: Record<string, boolean> };
      w.__SCION_FEATURES__ = { ...(w.__SCION_FEATURES__ ?? {}), 'hub.artifacts_apps': true };
    });
    const page = await context.newPage();

    try {
      await page.route('**/api/v1/artifacts/*/app/load', async (route) => {
        await route.fulfill({
          status: 200,
          contentType: 'application/json',
          body: JSON.stringify(loadResp),
        });
      });

      await openArtifact(page, project, appArtifactId);
      const openFullView = page.locator('scion-page-artifact-detail .standalone-open-view');
      await expect(openFullView).toBeVisible();
      await openFullView.click();

      const shell = page.locator('scion-artifact-standalone-view .standalone-shell');
      await expect(shell).toBeVisible();

      const backBtn = page.locator('scion-artifact-standalone-view .back-to-scion-btn');
      await expect(backBtn).toBeVisible();
      await expect(backBtn).toContainText('Back to Scion');
      await expect(page.locator('scion-artifact-standalone-view .close-btn')).toHaveCount(0);

      // Stateful app starts with panel closed.
      const appToggle = page.locator('scion-artifact-standalone-view .app-mode-toggle');
      await expect(appToggle).toBeVisible();
      await expect(page.locator('scion-artifact-standalone-view scion-app-panel')).toHaveCount(0);

      // Open panel, turn Confirm: Off, then close panel.
      await appToggle.click();
      const panel = page.locator('scion-artifact-standalone-view scion-app-panel');
      await expect(panel).toBeVisible();
      const autoConfirmToggle = panel.locator('[data-app-autoconfirm-toggle]');
      await expect(autoConfirmToggle).toBeVisible();
      await autoConfirmToggle.focus();
      await page.keyboard.press('Enter');
      const confirmOffBtn = page.locator(
        'scion-artifact-standalone-view [data-app-toolbar-confirm-off]'
      );
      await expect(confirmOffBtn).toBeVisible();
      await appToggle.click();
      await expect(panel).toHaveCount(0);

      // Verify filename visibility, Confirm: Off visibility, and zero header overflow.
      const titleEl = page.locator('scion-artifact-standalone-view .standalone-title');
      await expect(titleEl).toHaveText('index.html');
      const titleBox = await titleEl.boundingBox();
      if (vp.mobile) {
        expect(titleBox === null || (titleBox.width <= 1 && titleBox.height <= 1)).toBe(true);
      } else {
        expect(titleBox).not.toBeNull();
        expect(titleBox!.width).toBeGreaterThan(20);
        expect(titleBox!.height).toBeGreaterThan(10);
      }

      const bar = page.locator('scion-artifact-standalone-view .standalone-bar');
      const hasOverflow = await bar.evaluate((el) => el.scrollWidth > el.clientWidth);
      expect(hasOverflow).toBe(false);

      for (const btn of [backBtn, appToggle, confirmOffBtn]) {
        const box = await btn.boundingBox();
        expect(box).not.toBeNull();
        expect(box!.x).toBeGreaterThanOrEqual(0);
        expect(box!.x + box!.width).toBeLessThanOrEqual(vp.width + 1);
      }

      // Close via Back to Scion and reopen: closed panel state and Confirm: Off are preserved.
      await backBtn.click();
      await expect(shell).toBeHidden();
      await openFullView.click();
      await expect(shell).toBeVisible();
      await expect(confirmOffBtn).toBeVisible();
      await expect(panel).toHaveCount(0);

      // Escape also closes the standalone view and returns to artifact detail.
      await page.keyboard.press('Escape');
      await expect(shell).toBeHidden();
      await expect(openFullView).toBeVisible();
    } finally {
      await context.close();
    }
  }
});
