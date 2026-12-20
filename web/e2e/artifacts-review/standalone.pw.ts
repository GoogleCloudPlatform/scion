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

import { expect, test } from '@playwright/test';
import type { BrowserContext, Page } from '@playwright/test';

import { artifactPage, createProject, openArtifact, publish, setExperiments } from './fixtures.js';

const HTML_DOC = '<!doctype html><html><body><h1>Standalone HTML Artifact</h1></body></html>';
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
