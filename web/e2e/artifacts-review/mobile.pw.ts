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
 * The graphical review on a phone (ptone/scion#6929): in a long document
 * the review toolbar stays pinned to the top of the content area, Comment
 * there opens the note dialog, a caret moved under the toolbar is scrolled
 * clear of it, and a refusal hint stays in view with the toolbar.
 *
 * Phone viewports and touch are emulated (Pixel and iPhone), in whichever
 * engine runs the suite. Firefox cannot emulate a mobile browser (isMobile),
 * so there it runs with the phone's viewport and touch only. A desktop-width
 * case checks the same pinning, caret and focus clearance with a mouse.
 * Emulation shows no soft keyboard: how a pinned toolbar behaves with the
 * iOS keyboard open is a device check. What emulation can check is that no
 * field typed in during a review is under 16px on a touch screen, the size
 * below which iOS zooms in on focus and leaves the toolbar out of view.
 */

import { devices, expect, test } from '@playwright/test';
import type { Locator, Page } from '@playwright/test';

import {
  admin,
  createProject,
  editorText,
  openArtifact,
  publish,
  setExperiments,
  startGraphicalReview,
} from './fixtures.js';

/**
 * A device's viewport, touch and user agent, without its default engine
 * (the suite's project picks the engine).
 */
function phone(name: string): Omit<(typeof devices)[string], 'defaultBrowserType'> {
  const { defaultBrowserType: _engine, ...rest } = devices[name];
  return rest;
}

const PARAGRAPHS = 60;
const DOC = [
  '# A long review',
  '',
  ...Array.from({ length: PARAGRAPHS }, (_, i) => [`Paragraph ${i + 1} line.`, '']).flat(),
].join('\n');

/** Opens the narrow sticky review overflow menu, clicks an item, and waits for it to close. */
async function selectOverflowItem(page: Page, itemSelector: string): Promise<void> {
  const dropdown = toolbar(page).locator('sl-dropdown.review-actions-overflow');
  const trigger = dropdown.locator('sl-icon-button.review-actions-overflow-btn');
  const item = dropdown.locator(itemSelector);
  await expect(dropdown).not.toHaveAttribute('open', '');
  await trigger.click();
  await expect(dropdown).toHaveAttribute('open', '');
  await expect(item).toBeVisible();
  await expect(item).not.toHaveAttribute('disabled', '');
  await item.click();
  await expect(dropdown).not.toHaveAttribute('open', '');
  await expect(item).toBeHidden();
}

const editor = (page: Page): Locator => page.locator('scion-review-editor .ProseMirror');
const toolbar = (page: Page): Locator =>
  page.locator('scion-page-artifact-detail .g-sticky .g-toolbar');
const sticky = (page: Page): Locator => page.locator('scion-page-artifact-detail .g-sticky');
const hint = (page: Page): Locator =>
  page.locator('scion-page-artifact-detail .g-sticky .hint-strip');

/**
 * Scrolls the page's scroll container (the app shell's content area,
 * through the shadow roots) so paragraph n sits under the pinned toolbar.
 * Returns the container's top edge in viewport pixels.
 */
async function scrollUnderToolbar(page: Page, n: number): Promise<number> {
  return page.locator('scion-review-editor').evaluate((host, n) => {
    let scroller: Element | null = null;
    for (let node: Node | null = host; node; ) {
      if (node instanceof Element) {
        const o = getComputedStyle(node).overflowY;
        if ((o === 'auto' || o === 'scroll') && node.scrollHeight > node.clientHeight) {
          scroller = node;
          break;
        }
      }
      // Up the flattened tree: slotted content into its slot, a shadow
      // root to its host.
      node =
        (node instanceof Element ? node.assignedSlot : null) ??
        node.parentNode ??
        (node instanceof ShadowRoot ? node.host : null);
    }
    if (!scroller) throw new Error('no scroll container');
    const p = Array.from(host.shadowRoot!.querySelectorAll('.ProseMirror p')).find(
      (e) => e.textContent === `Paragraph ${n} line.`
    )!;
    const top = scroller.getBoundingClientRect().top;
    scroller.scrollTop += p.getBoundingClientRect().top - top - 4;
    return top;
  }, n);
}

/** The viewport rectangle of text in the editor. */
async function textBox(page: Page, text: string): Promise<{ x: number; y: number; top: number }> {
  const box = await page.locator('scion-review-editor').evaluate((host, t) => {
    const root = host.shadowRoot!.querySelector('.ProseMirror')!;
    const walker = document.createTreeWalker(root, NodeFilter.SHOW_TEXT);
    for (let n = walker.nextNode(); n; n = walker.nextNode()) {
      const i = n.textContent!.indexOf(t);
      if (i < 0) continue;
      const r = document.createRange();
      r.setStart(n, i);
      r.setEnd(n, i + t.length);
      const b = r.getBoundingClientRect();
      return { x: b.x + 2, y: b.y + b.height / 2, top: b.top };
    }
    return null;
  }, text);
  if (!box) throw new Error(`${text} not in the editor`);
  return box;
}

/** The top edge of the review toolbar, in viewport pixels, rounded. */
async function toolbarTop(page: Page): Promise<number> {
  return toolbar(page).evaluate((e) => Math.round(e.getBoundingClientRect().top));
}

/** The bottom edge of the pinned block, in viewport pixels. */
async function stickyBottom(page: Page): Promise<number> {
  return sticky(page).evaluate((e) => e.getBoundingClientRect().bottom);
}

/** The computed font size, in px, of the element at selector in host's shadow root. */
async function shadowFontPx(host: Locator, selector: string): Promise<number> {
  return host.evaluate(
    (e, sel) => Number.parseFloat(getComputedStyle(e.shadowRoot!.querySelector(sel)!).fontSize),
    selector
  );
}

/** Whether the page's primary pointer is coarse (a touch screen). */
async function coarsePointer(page: Page): Promise<boolean> {
  return page.evaluate(() => matchMedia('(pointer: coarse)').matches);
}

/**
 * The page's visual viewport and where the pinned toolbar and its Comment
 * button sit in it, in CSS px.
 */
async function pinnedInView(page: Page): Promise<{
  scale: number;
  offsetTop: number;
  toolbarTop: number;
  commentTop: number;
  commentBottom: number;
  viewportHeight: number;
}> {
  return toolbar(page).evaluate((bar) => {
    const vv = window.visualViewport!;
    const comment = bar.querySelector('sl-button.comment')!.getBoundingClientRect();
    return {
      scale: vv.scale,
      offsetTop: vv.offsetTop,
      // Layout-viewport coordinates, made relative to the visual viewport.
      toolbarTop: bar.getBoundingClientRect().top - vv.offsetTop,
      commentTop: comment.top - vv.offsetTop,
      commentBottom: comment.bottom - vv.offsetTop,
      viewportHeight: vv.height,
    };
  });
}

/**
 * The keyboard flow of the pinned header bug: every place text is typed in
 * a review is 16px or more on a touch screen, so iOS Safari never zooms in
 * on focus (and so never leaves the page zoomed, with the toolbar out of
 * view, once the keyboard closes); and after typing in the note dialog,
 * closing it and scrolling on, the toolbar and Comment are still in view.
 * Emulation shows no soft keyboard and does not zoom on focus: the font
 * sizes are what decide whether iOS zooms.
 */
async function keyboardHideJourney(page: Page, title: string, engine: string): Promise<void> {
  const a = await publish({
    project,
    title,
    entry: 'index.md',
    files: { 'index.md': Buffer.from(DOC) },
  });
  await openArtifact(page, project, a.id);
  await startGraphicalReview(page);
  const coarse = await coarsePointer(page);
  // Chromium's phone emulation reports a coarse pointer, so there the 16px
  // checks cannot pass vacuously. Firefox (no isMobile) and WebKit are not
  // held to it here; where they report a fine pointer the floor does not
  // apply and is not checked.
  if (engine === 'chromium') expect(coarse, 'phone emulation has a coarse pointer').toBe(true);
  const floor = (px: number, what: string): void => {
    if (coarse) expect(px, what).toBeGreaterThanOrEqual(16);
  };

  floor(await shadowFontPx(page.locator('scion-review-editor'), '.ProseMirror'), 'review text');

  // Select a word below the pinned block and open the note dialog.
  await scrollUnderToolbar(page, 20);
  const target = await firstClear(page, 21);
  const word = await textBox(page, `Paragraph ${target} line.`);
  await page.touchscreen.tap(word.x, word.y);
  await expect(editor(page)).toBeFocused();
  await settleAfterFocus(page);
  await page.keyboard.press('Home');
  for (let i = 0; i < 'Paragraph'.length; i++) await page.keyboard.press('Shift+ArrowRight');
  await toolbar(page).locator('sl-button.comment').tap();
  const dialog = page.locator('scion-review-note-dialog sl-dialog');
  await expect(dialog).toHaveAttribute('open', '');
  const note = page.locator('scion-review-note-dialog textarea');
  await expect(note).toBeFocused();
  floor(await shadowFontPx(page.locator('scion-review-note-dialog'), 'textarea'), 'note');
  await page.keyboard.type('Keyboard');

  // Save, which blurs the field and so hides the keyboard on a phone.
  await page.keyboard.press('Enter');
  await expect(dialog.locator('div.dialog[part="base"]')).toBeHidden();
  await expect(note).not.toBeFocused();
  expect(await editorText(page)).toContain(`{==Paragraph==}{>>Keyboard<<} ${target} line.`);

  // Scroll on: the toolbar is pinned at the top of the visible area, not
  // zoomed or panned above it, and Comment is fully in view.
  await scrollUnderToolbar(page, 45);
  await expect(toolbar(page)).toBeInViewport();
  const view = await pinnedInView(page);
  expect(view.scale).toBeCloseTo(1, 2);
  expect(view.offsetTop).toBeCloseTo(0, 0);
  expect(view.toolbarTop).toBeGreaterThanOrEqual(0);
  expect(view.commentTop).toBeGreaterThanOrEqual(0);
  expect(view.commentBottom).toBeLessThanOrEqual(view.viewportHeight);

  // The Source view's editor is typed in too (switched via overflow menu on narrow screens).
  await selectOverflowItem(page, 'sl-menu-item.view-source-menu-item');
  const source = page.locator('scion-page-artifact-detail scion-code-editor.review-editor');
  await expect(source).toBeVisible();
  await expect
    .poll(() => source.evaluate((e) => !!e.shadowRoot?.querySelector('.cm-content')))
    .toBe(true);
  // The element that takes focus, and so decides whether iOS zooms, is
  // .cm-content, not the .cm-editor wrapper around it.
  const typed = await source.evaluate((e) => {
    const content = e.shadowRoot!.querySelector<HTMLElement>('.cm-content')!;
    content.focus();
    return {
      focused: e.shadowRoot!.activeElement === content,
      px: Number.parseFloat(getComputedStyle(content).fontSize),
    };
  });
  expect(typed.focused, 'the source text takes focus').toBe(true);
  floor(typed.px, 'source text');
}

let project = '';
const errors: string[] = [];

test.describe.configure({ mode: 'serial' });

test.beforeAll(async () => {
  await setExperiments(true);
  project = await createProject(`e2e-review-mobile-${Date.now().toString(36)}`);
});

test.afterAll(async () => {
  await setExperiments(null);
});

test.beforeEach(({ page }) => {
  page.on('pageerror', (e) => errors.push(`pageerror: ${e.message}`));
  page.on('console', (m) => {
    if (m.type() !== 'error') return;
    if (m.text().includes('review editor') || m.location().url.includes('review-editor')) {
      errors.push(`console: ${m.text()}`);
    }
  });
});

test.afterEach(() => {
  const found = errors.splice(0);
  expect(found, 'no page errors or console errors').toEqual([]);
});

/**
 * Waits out the editor's settling after it takes focus. On focus,
 * prosemirror-view (handlers.focus) schedules a 20ms timer that writes its
 * own selection back to the DOM (selectionToDOM) if the two differ, and it
 * reads selectionchange asynchronously; a key pressed sooner (a test's
 * speed, not a person's) can be undone by that write. Waits until the
 * selection has been quiet, with no selectionchange, for longer than that
 * timer: a write-back fires selectionchange and restarts the wait.
 */
async function settleAfterFocus(page: Page): Promise<void> {
  await page.evaluate(
    () =>
      new Promise<void>((resolve) => {
        const QUIET_MS = 30; // longer than prosemirror-view's 20ms focus timer
        let timer = setTimeout(done, QUIET_MS);
        const giveUp = setTimeout(done, 2000);
        function onChange(): void {
          clearTimeout(timer);
          timer = setTimeout(done, QUIET_MS);
        }
        function done(): void {
          clearTimeout(timer);
          clearTimeout(giveUp);
          document.removeEventListener('selectionchange', onChange);
          resolve();
        }
        document.addEventListener('selectionchange', onChange);
      })
  );
}

/** The first paragraph from n on whose text is fully below the pinned block. */
async function firstClear(page: Page, n: number): Promise<number> {
  const below = await stickyBottom(page);
  while ((await textBox(page, `Paragraph ${n} line.`)).top < below + 2) n++;
  return n;
}

/**
 * Scrolls paragraph n, which holds the comment badge, under the pinned
 * toolbar and moves keyboard focus to the badge from elsewhere (as Tab or
 * Shift+Tab does; sequential focus through the nested shadow roots is not
 * reliable under emulation). The badge is inside the scrolled view but
 * under the toolbar, so only its scroll-margin tells the browser to scroll
 * it clear. Returns the badge's top and the pinned block's bottom edge.
 */
async function focusBadgeUnderToolbar(
  page: Page,
  n: number
): Promise<{ badge: number; bar: number }> {
  const badge = editor(page).locator('.critic-comment').first();
  await page.evaluate(() => {
    let a: Element | null = document.activeElement;
    while (a?.shadowRoot?.activeElement) a = a.shadowRoot.activeElement;
    (a as HTMLElement | null)?.blur();
  });
  await expect(badge).not.toBeFocused();
  // Blurring closes the comment card: let that render finish first.
  await page
    .locator('scion-review-editor')
    .evaluate((e) => (e as HTMLElement & { updateComplete: Promise<boolean> }).updateComplete);
  await scrollUnderToolbar(page, n);
  expect(await badge.evaluate((e) => e.getBoundingClientRect().top)).toBeLessThan(
    await stickyBottom(page)
  );
  await badge.focus();
  await expect(badge).toBeFocused();
  return {
    badge: await badge.evaluate((e) => e.getBoundingClientRect().top),
    bar: await stickyBottom(page),
  };
}

/**
 * The journey: the toolbar pins flush at the top while the document scrolls
 * under it, Comment there opens the note dialog, a caret moved up under the
 * toolbar is scrolled clear of it, a refusal hint shows with the toolbar,
 * and a comment badge given keyboard focus lands below the toolbar.
 */
async function pinnedJourney(page: Page, title: string, touch: boolean): Promise<void> {
  const a = await publish({
    project,
    title,
    entry: 'index.md',
    files: { 'index.md': Buffer.from(DOC) },
  });
  await openArtifact(page, project, a.id);
  await startGraphicalReview(page);
  // One toolbar, never a second, pinned copy.
  await expect(page.locator('scion-page-artifact-detail [role="toolbar"]')).toHaveCount(1);
  const comment = toolbar(page).locator('sl-button.comment');
  /** Taps (or clicks) into the editor and waits until keys apply there. */
  const tapIntoEditor = async (x: number, y: number): Promise<void> => {
    await (touch ? page.touchscreen.tap(x, y) : page.mouse.click(x, y));
    await expect(editor(page)).toBeFocused();
    await settleAfterFocus(page);
  };

  // Scrolled well down, the toolbar sits flush at the top of the content area.
  const scrollerTop = await scrollUnderToolbar(page, 30);
  await expect.poll(() => toolbarTop(page)).toBe(Math.round(scrollerTop));
  await expect(editor(page).locator('h1')).not.toBeInViewport();
  await expect(comment).toBeInViewport();
  if (touch) {
    // A tap target of at least 44px.
    const height = await comment.evaluate((e) => e.getBoundingClientRect().height);
    expect(height).toBeGreaterThanOrEqual(44);
  }

  // Select by tap and keyboard, then use the pinned Comment.
  const target = await firstClear(page, 31);
  const word = await textBox(page, `Paragraph ${target} line.`);
  await tapIntoEditor(word.x, word.y);
  await page.keyboard.press('Home');
  for (let i = 0; i < 'Paragraph'.length; i++) await page.keyboard.press('Shift+ArrowRight');
  await (touch ? comment.tap() : comment.click());
  const dialog = page.locator('scion-review-note-dialog sl-dialog');
  await expect(dialog).toHaveAttribute('open', '');
  await expect(page.locator('scion-review-note-dialog .quote')).toHaveText('Paragraph');
  await page.locator('scion-review-note-dialog textarea').fill('Pinned');
  await page.keyboard.press('Enter');
  await expect(dialog.locator('div.dialog[part="base"]')).toBeHidden();
  expect(await editorText(page)).toContain(`{==Paragraph==}{>>Pinned<<} ${target} line.`);

  // A caret moved up under the toolbar is scrolled clear of it.
  await scrollUnderToolbar(page, 40);
  const n = await firstClear(page, 40);
  const start = await textBox(page, `Paragraph ${n} line.`);
  await tapIntoEditor(start.x, start.y);
  await page.keyboard.press('Home');
  await page.keyboard.press('ArrowUp');
  await page.keyboard.press('ArrowUp');
  await page.keyboard.type('ZQ');
  await expect.poll(() => editorText(page)).toContain(`{++ZQ++}Paragraph ${n - 2} line.`);
  const typed = await textBox(page, 'ZQ');
  expect(typed.top).toBeGreaterThanOrEqual(await stickyBottom(page));

  // Keyboard focus scrolled into view is not hidden by the toolbar (WCAG
  // 2.4.11): a comment badge under the toolbar is scrolled clear of it
  // when it takes focus.
  const cleared = await focusBadgeUnderToolbar(page, target);
  expect(cleared.badge).toBeGreaterThanOrEqual(cleared.bar);
  // Control: with the editor's inset at 0 (its one input), the same focus
  // stays under the toolbar. The page sets it back when the toolbar next
  // changes size (the hint below).
  await page.locator('scion-review-editor').evaluate(async (e) => {
    const el = e as HTMLElement & { scrollInset: number; updateComplete: Promise<boolean> };
    el.scrollInset = 0;
    await el.updateComplete;
  });
  const hidden = await focusBadgeUnderToolbar(page, target);
  expect(hidden.badge).toBeLessThan(hidden.bar);
  // Back into the text for the hint check (after the commented paragraph,
  // whose text the highlight splits).
  const again = await textBox(page, `Paragraph ${await firstClear(page, target + 1)} line.`);
  await tapIntoEditor(again.x, again.y);

  // A refusal hint shows in the pinned block, in view.
  await page.keyboard.press('End');
  await page.keyboard.press('Enter');
  await expect(hint(page)).toContainText("Paragraph breaks can't be suggested here yet.");
  await expect(hint(page)).toBeInViewport();
  await expect(toolbar(page)).toBeInViewport();
}

type VisualViewportWindow = Window & {
  __setReviewVisualViewport?: (height: number | null, offsetTop?: number) => void;
};

/**
 * Installs a controllable `window.visualViewport` before the page loads so
 * mobile-keyboard resize and offsetTop panning can be exercised in Chromium.
 */
async function installControllableVisualViewport(page: Page): Promise<void> {
  await page.addInitScript(() => {
    const vv = Object.assign(new EventTarget(), {
      scale: 1,
      offsetTop: 0,
      offsetLeft: 0,
      pageTop: 0,
      pageLeft: 0,
      width: window.innerWidth,
      height: window.innerHeight,
    });
    Object.defineProperty(window, 'visualViewport', { configurable: true, get: () => vv });
    (window as unknown as VisualViewportWindow).__setReviewVisualViewport = (
      height,
      offsetTop = 0
    ): void => {
      vv.height = height ?? window.innerHeight;
      vv.offsetTop = offsetTop;
      vv.dispatchEvent(new Event('resize'));
      vv.dispatchEvent(new Event('scroll'));
    };
  });
}

/**
 * Opens the Add comment dialog on a mobile viewport, simulates an on-screen
 * keyboard reducing `window.visualViewport.height` (and shifting `offsetTop`),
 * and verifies that the entire dialog (panel, textarea, hint row, actions)
 * stays inside the visual viewport above the keyboard.
 */
async function noteDialogKeyboardJourney(page: Page, title: string): Promise<void> {
  await installControllableVisualViewport(page);
  const a = await publish({
    project,
    title,
    entry: 'index.md',
    files: { 'index.md': Buffer.from(DOC) },
  });
  await openArtifact(page, project, a.id);
  await startGraphicalReview(page);

  await scrollUnderToolbar(page, 10);
  const target = await firstClear(page, 11);
  const word = await textBox(page, `Paragraph ${target} line.`);
  await page.touchscreen.tap(word.x, word.y);
  await expect(editor(page)).toBeFocused();
  await settleAfterFocus(page);
  await page.keyboard.press('Home');
  for (let i = 0; i < 'Paragraph'.length; i++) await page.keyboard.press('Shift+ArrowRight');
  await toolbar(page).locator('sl-button.comment').tap();

  const dialog = page.locator('scion-review-note-dialog sl-dialog');
  await expect(dialog).toHaveAttribute('open', '');
  const note = page.locator('scion-review-note-dialog textarea');
  await expect(note).toBeFocused();
  await note.fill('Mobile keyboard comment');

  const measureDialog = (): Promise<{
    panelTop: number;
    panelBottom: number;
    bodyTop: number;
    bodyBottom: number;
    textareaTop: number;
    textareaBottom: number;
    helpTop: number;
    helpBottom: number;
    footerTop: number;
    footerBottom: number;
  }> =>
    page.locator('scion-review-note-dialog').evaluate((host) => {
      const slDialog = host.shadowRoot!.querySelector('sl-dialog')!;
      const panel = slDialog.shadowRoot!.querySelector('[part="panel"]')!.getBoundingClientRect();
      const body = slDialog.shadowRoot!.querySelector('[part="body"]')!.getBoundingClientRect();
      const textarea = host.shadowRoot!.querySelector('textarea')!.getBoundingClientRect();
      const help = host.shadowRoot!.querySelector('.help')!.getBoundingClientRect();
      const footer = host.shadowRoot!.querySelector('.footer')!.getBoundingClientRect();
      return {
        panelTop: panel.top,
        panelBottom: panel.bottom,
        bodyTop: body.top,
        bodyBottom: body.bottom,
        textareaTop: textarea.top,
        textareaBottom: textarea.bottom,
        helpTop: help.top,
        helpBottom: help.bottom,
        footerTop: footer.top,
        footerBottom: footer.bottom,
      };
    });

  // 1. Typical iOS/Android keyboard open (370px visual viewport above keyboard).
  await page.evaluate(() =>
    (window as unknown as VisualViewportWindow).__setReviewVisualViewport?.(370, 0)
  );
  const normalKb = await measureDialog();
  expect(normalKb.panelTop).toBeGreaterThanOrEqual(0);
  expect(normalKb.panelBottom).toBeLessThanOrEqual(370);
  expect(normalKb.textareaBottom).toBeLessThanOrEqual(370);
  expect(normalKb.helpBottom).toBeLessThanOrEqual(370);
  expect(normalKb.footerBottom).toBeLessThanOrEqual(370);

  // 2. Visual viewport panned down by Safari (non-zero offsetTop).
  await page.evaluate(() =>
    (window as unknown as VisualViewportWindow).__setReviewVisualViewport?.(350, 44)
  );
  const pannedKb = await measureDialog();
  expect(pannedKb.panelTop).toBeGreaterThanOrEqual(44);
  expect(pannedKb.panelBottom).toBeLessThanOrEqual(394);
  expect(pannedKb.footerBottom).toBeLessThanOrEqual(394);

  // 3. Very short visual viewport (e.g. landscape / small phone): panel clamps,
  //    footer remains above keyboard, and focused textarea is scrolled into view.
  await page.evaluate(() =>
    (window as unknown as VisualViewportWindow).__setReviewVisualViewport?.(240, 0)
  );
  const shortKb = await measureDialog();
  expect(shortKb.panelTop).toBeGreaterThanOrEqual(0);
  expect(shortKb.panelBottom).toBeLessThanOrEqual(240);
  expect(shortKb.footerBottom).toBeLessThanOrEqual(240);
  expect(shortKb.textareaTop).toBeGreaterThanOrEqual(shortKb.bodyTop - 1);
  expect(shortKb.textareaBottom).toBeLessThanOrEqual(shortKb.bodyBottom + 1);

  // Closing clears inline visual-viewport CSS properties.
  await page.keyboard.press('Escape');
  await expect(dialog.locator('div.dialog[part="base"]')).toBeHidden();
  const clearedVars = await page.locator('scion-review-note-dialog').evaluate((host) => ({
    h: (host as HTMLElement).style.getPropertyValue('--scion-dialog-vv-height'),
    t: (host as HTMLElement).style.getPropertyValue('--scion-dialog-vv-top'),
  }));
  expect(clearedVars).toEqual({ h: '', t: '' });
}

for (const device of ['Pixel 7', 'iPhone 13']) {
  test.describe(device, () => {
    const emulated = phone(device);
    test.use({
      ...emulated,
      // Firefox has no isMobile: it runs with the phone's viewport and touch.
      isMobile: async ({ browserName }, use) => {
        await use(browserName !== 'firefox' && emulated.isMobile);
      },
    });

    test('the review toolbar stays pinned while the document scrolls under it', async ({
      page,
    }) => {
      await pinnedJourney(page, `Mobile ${device}`, true);
    });

    test('the toolbar stays in view after typing a comment and hiding the keyboard', async ({
      page,
      browserName,
    }) => {
      await keyboardHideJourney(page, `Keyboard ${device}`, browserName);
    });

    test('the Add comment dialog stays above the simulated mobile keyboard', async ({ page }) => {
      await noteDialogKeyboardJourney(page, `NoteDialogKeyboard ${device}`);
    });

    test('the review header shows Comment, Submit Review (disabled then enabled), and Close on one row without duplicating Submit in the overflow menu', async ({
      page,
    }) => {
      await setReviewDrafts(true);
      try {
        const a = await publish({
          project,
          title: `Mobile Submit Button ${device}`,
          entry: 'index.md',
          files: { 'index.md': Buffer.from(DOC) },
        });
        await openArtifact(page, project, a.id);
        await startGraphicalReview(page);

        const bar = toolbar(page);
        const submitBtn = bar.locator('.g-review-actions sl-button.submit-review-btn');
        await expect(submitBtn).toBeVisible();
        await expect(submitBtn.locator('button')).toBeDisabled();
        await assertStickyToolbarMobileLayout(page, `${device} graphical (submit disabled)`, {
          maxRows: 1,
          expectedToolButtons: 1,
        });

        await editor(page).click();
        await expect(editor(page)).toBeFocused();
        await settleAfterFocus(page);
        await page.keyboard.type('Phone edit ');

        await expect(submitBtn.locator('button')).toBeEnabled();
        await assertStickyToolbarMobileLayout(page, `${device} graphical (submit enabled)`, {
          maxRows: 1,
          expectedToolButtons: 1,
        });

        await submitBtn.tap();
        await expect(page.locator('scion-review-editor')).toHaveCount(0);
        await expect(
          page.locator('scion-page-artifact-detail .header-actions sl-button', {
            hasText: 'Review',
          })
        ).toBeVisible({ timeout: 15_000 });
      } finally {
        await setReviewDrafts(null);
      }
    });
  });
}

test.describe('desktop width', () => {
  test('the review toolbar stays pinned flush with the top', async ({ page }) => {
    await pinnedJourney(page, 'Desktop', false);
  });

  test('the Add comment dialog keeps standard centered desktop layout', async ({ page }) => {
    await installControllableVisualViewport(page);
    const a = await publish({
      project,
      title: 'Desktop NoteDialog',
      entry: 'index.md',
      files: { 'index.md': Buffer.from(DOC) },
    });
    await openArtifact(page, project, a.id);
    await startGraphicalReview(page);

    const word = await textBox(page, 'Paragraph 1 line.');
    await page.mouse.click(word.x, word.y);
    await expect(editor(page)).toBeFocused();
    await settleAfterFocus(page);
    await page.keyboard.press('Home');
    for (let i = 0; i < 'Paragraph'.length; i++) await page.keyboard.press('Shift+ArrowRight');
    await toolbar(page).locator('sl-button.comment').click();

    const dialog = page.locator('scion-review-note-dialog sl-dialog');
    await expect(dialog).toHaveAttribute('open', '');
    const note = page.locator('scion-review-note-dialog textarea');
    await expect(note).toBeFocused();

    // Even if visualViewport shrinks on desktop, desktop CSS ignores mobile
    // --scion-dialog-vv-* rules so sl-dialog::part(base) stays full-viewport centered.
    await page.evaluate(() =>
      (window as unknown as VisualViewportWindow).__setReviewVisualViewport?.(400, 50)
    );
    const desktopMetrics = await page.locator('scion-review-note-dialog').evaluate((host) => {
      const slDialog = host.shadowRoot!.querySelector('sl-dialog')!;
      const base = slDialog.shadowRoot!.querySelector('[part="base"]')!.getBoundingClientRect();
      const panel = slDialog.shadowRoot!.querySelector('[part="panel"]')!.getBoundingClientRect();
      return {
        innerHeight: window.innerHeight,
        baseTop: Math.round(base.top),
        baseHeight: Math.round(base.height),
        panelCenterY: Math.round((panel.top + panel.bottom) / 2),
      };
    });
    expect(desktopMetrics.baseTop).toBe(0);
    expect(desktopMetrics.baseHeight).toBe(desktopMetrics.innerHeight);
    expect(Math.abs(desktopMetrics.panelCenterY - desktopMetrics.innerHeight / 2)).toBeLessThan(20);

    await page.keyboard.press('Escape');
    await expect(dialog.locator('div.dialog[part="base"]')).toBeHidden();
  });

  test('wide-screen review header keeps view toggle, Save Draft, Submit Review, and single-item Abandon overflow menu', async ({
    page,
  }) => {
    await setReviewDrafts(true);
    try {
      const a = await publish({
        project,
        title: 'Desktop Review Header Unchanged',
        entry: 'index.md',
        files: { 'index.md': Buffer.from(DOC) },
      });
      await openArtifact(page, project, a.id);
      await startGraphicalReview(page);

      const bar = toolbar(page);
      await expect(bar.locator('.view-toggle sl-radio-button[value="graphical"]')).toBeVisible();
      await expect(bar.locator('.view-toggle sl-radio-button[value="source"]')).toBeVisible();
      await expect(bar.locator('.g-review-actions sl-button.cancel-review-btn')).toBeVisible();
      await expect(bar.locator('.g-review-actions sl-button.save-draft-btn')).toBeVisible();
      await expect(bar.locator('.g-review-actions sl-button.submit-review-btn')).toBeVisible();

      const overflowBtn = bar.locator('sl-icon-button.review-actions-overflow-btn');
      await expect(overflowBtn).toBeVisible();
      await overflowBtn.click();

      const menuItems = bar.locator('.review-actions-overflow sl-menu sl-menu-item');
      await expect(menuItems).toHaveCount(1);
      await expect(menuItems.first()).toHaveAttribute('value', 'abandon');
      await expect(menuItems.first()).toBeVisible();

      await page.keyboard.press('Escape');
      await expect(menuItems.first()).toBeHidden();
    } finally {
      await setReviewDrafts(null);
    }
  });
});

const REVIEW_DRAFTS_FLAG = 'hub.artifacts_review_drafts';

async function setReviewDrafts(value: boolean | null): Promise<void> {
  const read = await admin('GET', '/api/v1/admin/experiments');
  expect(read.status).toBe(200);
  const revision = (read.body as { revision: number }).revision;
  const res = await admin('PUT', '/api/v1/admin/experiments', {
    overrides: { [REVIEW_DRAFTS_FLAG]: value },
    expected_revision: revision,
  });
  expect(res.status).toBe(200);
}

/**
 * Verifies real browser geometry of the sticky review toolbar on phone widths
 * (ptone/scion#9488, ptone/scion#11079, ptone/scion#12648, ptone/scion#13350, ptone/scion#13392):
 * - Graphical view fits on a single row with Comment, Close, Submit Review
 *   (plus optional draft status / Download in error states) and the overflow trigger.
 * - View switch and Save Draft are not rendered as toolbar buttons on narrow
 *   viewports (they live inside the overflow menu), and Submit Review is NOT
 *   duplicated inside the overflow menu.
 * - No horizontal overflow (`scrollWidth <= clientWidth`), every toolbar button
 *   meets the 44x44 CSS px minimum touch target with consistent height, rows
 *   share a top/left edge with no staggered offset, overflow matches the
 *   bordered secondary button style, and every control sits inside the toolbar
 *   and viewport.
 */
async function assertStickyToolbarMobileLayout(
  page: Page,
  contextLabel: string,
  options?: { maxRows?: number; expectedToolButtons?: number; expectDownload?: boolean }
): Promise<void> {
  const bar = toolbar(page);
  await expect(bar).toBeVisible();
  await expect(async () => {
    const metrics = await bar.evaluate((el) => {
      const cs = getComputedStyle(el);
      const barRect = el.getBoundingClientRect();
      const toBox = (
        node: Element
      ): {
        cls: string;
        tag: string;
        left: number;
        right: number;
        top: number;
        bottom: number;
        width: number;
        height: number;
        midY: number;
      } => {
        const r = node.getBoundingClientRect();
        return {
          cls:
            node.className ||
            node.getAttribute('label') ||
            node.textContent?.trim() ||
            node.tagName,
          tag: node.tagName.toLowerCase(),
          left: r.left,
          right: r.right,
          top: r.top,
          bottom: r.bottom,
          width: r.width,
          height: r.height,
          midY: (r.top + r.bottom) / 2,
        };
      };
      const partStyle = (
        node: Element | null,
        part: string
      ): { borderTopWidth: number; borderTopStyle: string; backgroundColor: string } | null => {
        const inner = node?.shadowRoot?.querySelector(`[part~="${part}"]`);
        if (!inner) return null;
        const s = getComputedStyle(inner);
        return {
          borderTopWidth: parseFloat(s.borderTopWidth) || 0,
          borderTopStyle: s.borderTopStyle,
          backgroundColor: s.backgroundColor,
        };
      };
      const toolGroup = Array.from(el.querySelectorAll('.g-tools sl-button'))
        .map(toBox)
        .filter((r) => r.width > 0 && r.height > 0);
      const actions = Array.from(el.querySelectorAll('.g-review-actions sl-button')).map(toBox);
      const actionGroup = Array.from(
        el.querySelectorAll('.g-review-actions sl-button, .g-review-actions sl-icon-button')
      )
        .map(toBox)
        .filter((r) => r.width > 0 && r.height > 0);
      const viewToggleCount = el.querySelectorAll('.view-toggle').length;
      const saveDraftBtnCount = el.querySelectorAll(
        '.g-review-actions sl-button.save-draft-btn'
      ).length;
      const submitBtnCount = el.querySelectorAll(
        '.g-review-actions sl-button.submit-review-btn'
      ).length;
      const submitMenuItemCount = el.querySelectorAll(
        '.review-actions-overflow sl-menu-item.submit-review-menu-item, .review-actions-overflow sl-menu-item[value="submit-review"]'
      ).length;
      const allToolbarButtons = Array.from(el.querySelectorAll('sl-button'))
        .map(toBox)
        .filter((r) => r.width > 0 && r.height > 0);
      const visibleControls = Array.from(
        el.querySelectorAll('sl-button, sl-radio-button, sl-icon-button')
      )
        .map(toBox)
        .filter((r) => r.width > 0 && r.height > 0);
      const visibleRowItems = Array.from(
        el.querySelectorAll('sl-button, sl-radio-button, sl-icon-button, .draft-status-icon')
      )
        .map(toBox)
        .filter((r) => r.width > 0 && r.height > 0);
      const trackControls = el.querySelectorAll('.track-wrap, sl-switch.track').length;
      const cancelStyle = partStyle(el.querySelector('sl-button.cancel-review-btn'), 'base');
      const overflowStyle = partStyle(
        el.querySelector('sl-icon-button.review-actions-overflow-btn'),
        'base'
      );
      const downloadStyle = partStyle(el.querySelector('sl-button.draft-download-btn'), 'base');
      return {
        display: cs.display,
        flexWrap: cs.flexWrap,
        clientWidth: el.clientWidth,
        scrollWidth: el.scrollWidth,
        barLeft: barRect.left,
        barRight: barRect.right,
        barTop: barRect.top,
        barBottom: barRect.bottom,
        viewportWidth: window.innerWidth,
        toolGroup,
        actions,
        actionGroup,
        viewToggleCount,
        saveDraftBtnCount,
        submitBtnCount,
        submitMenuItemCount,
        allToolbarButtons,
        visibleControls,
        visibleRowItems,
        trackControls,
        cancelStyle,
        overflowStyle,
        downloadStyle,
      };
    });

    expect(metrics.trackControls, `${contextLabel}: no track-changes toggle`).toBe(0);
    expect(metrics.flexWrap, `${contextLabel}: flex-wrap`).toBe('wrap');
    expect(metrics.scrollWidth, `${contextLabel}: scrollWidth <= clientWidth`).toBeLessThanOrEqual(
      metrics.clientWidth
    );
    // Moved controls are not rendered in the narrow toolbar; Submit Review stays
    // in the toolbar and is not duplicated inside the overflow menu.
    expect(metrics.viewToggleCount, `${contextLabel}: no view-toggle in narrow toolbar`).toBe(0);
    expect(
      metrics.saveDraftBtnCount,
      `${contextLabel}: no Save Draft button in narrow toolbar`
    ).toBe(0);
    expect(metrics.submitBtnCount, `${contextLabel}: Submit Review button in narrow toolbar`).toBe(
      1
    );
    expect(
      metrics.submitMenuItemCount,
      `${contextLabel}: Submit Review not duplicated in overflow menu`
    ).toBe(0);
    // Cancel (Close) and Submit Review are <sl-button>s in .g-review-actions; overflow is the icon-button.
    expect(
      metrics.actions.length,
      `${contextLabel}: Close + Submit buttons in review actions`
    ).toBe(2);
    expect(metrics.actionGroup.length, `${contextLabel}: Close + Submit + overflow trigger`).toBe(
      3
    );
    const expectedToolButtons = options?.expectedToolButtons ?? 1;
    expect(metrics.toolGroup.length, `${contextLabel}: tool buttons count`).toBe(
      expectedToolButtons
    );
    const expectedTotalButtons = expectedToolButtons + 2 + (options?.expectDownload ? 1 : 0);
    expect(metrics.allToolbarButtons.length, `${contextLabel}: total toolbar buttons`).toBe(
      expectedTotalButtons
    );

    const heights = metrics.visibleControls.map((c) => c.height);
    expect(
      Math.max(...heights) - Math.min(...heights),
      `${contextLabel}: consistent control height`
    ).toBeLessThanOrEqual(1);

    // Group visible row items (controls + draft status indicator) into visual rows by top edge.
    const sortedByTop = [...metrics.visibleRowItems].sort(
      (a, b) => a.top - b.top || a.left - b.left
    );
    const rows: (typeof metrics.visibleRowItems)[] = [];
    for (const ctrl of sortedByTop) {
      const existing = rows.find((row) => Math.abs(row[0].top - ctrl.top) <= 6);
      if (existing) existing.push(ctrl);
      else rows.push([ctrl]);
    }
    expect(rows.length, `${contextLabel}: at least one toolbar row`).toBeGreaterThanOrEqual(1);
    if (options?.maxRows !== undefined) {
      expect(rows.length, `${contextLabel}: at most ${options.maxRows} rows`).toBeLessThanOrEqual(
        options.maxRows
      );
    }

    // Every control on a row shares the same top edge (no vertical stagger).
    const rowLefts: number[] = [];
    for (const [idx, row] of rows.entries()) {
      const tops = row.map((c) => c.top);
      expect(
        Math.max(...tops) - Math.min(...tops),
        `${contextLabel} (row ${idx + 1}): controls share a top edge`
      ).toBeLessThanOrEqual(1.5);
      rowLefts.push(Math.min(...row.map((c) => c.left)));
    }

    // Every row starts at the same left edge (no staggered right-shifted row).
    if (rowLefts.length > 1) {
      expect(
        Math.max(...rowLefts) - Math.min(...rowLefts),
        `${contextLabel}: rows share a left edge (no staggered offset)`
      ).toBeLessThanOrEqual(1.5);
    }

    // Consistent outline treatment: overflow (and download when visible) match
    // the bordered secondary button style. WebKit snaps CSS 1px borders to
    // device pixels (floor(dpr) / dpr, e.g. 2 / 2.625 = 0.761905px on Pixel 7),
    // which is always >= 0.5px for dpr >= 1.
    expect(metrics.cancelStyle, `${contextLabel}: cancel style`).not.toBeNull();
    expect(metrics.overflowStyle, `${contextLabel}: overflow style`).not.toBeNull();
    expect(metrics.cancelStyle!.borderTopStyle, `${contextLabel}: cancel border style`).toBe(
      'solid'
    );
    expect(
      metrics.cancelStyle!.borderTopWidth,
      `${contextLabel}: cancel has outline border`
    ).toBeGreaterThanOrEqual(0.5);
    expect(
      metrics.overflowStyle!.borderTopWidth,
      `${contextLabel}: overflow has outline border`
    ).toBeGreaterThanOrEqual(0.5);
    expect(metrics.overflowStyle!.borderTopStyle, `${contextLabel}: overflow border style`).toBe(
      metrics.cancelStyle!.borderTopStyle
    );
    if (metrics.downloadStyle) {
      expect(metrics.downloadStyle.borderTopStyle, `${contextLabel}: download border style`).toBe(
        'solid'
      );
      expect(
        metrics.downloadStyle.borderTopWidth,
        `${contextLabel}: download has outline border`
      ).toBeGreaterThanOrEqual(0.5);
    }

    if (metrics.actionGroup.length > 1) {
      const midYs = metrics.actionGroup.map((c) => c.midY);
      expect(
        Math.max(...midYs) - Math.min(...midYs),
        `${contextLabel} (g-review-actions): vertical alignment`
      ).toBeLessThanOrEqual(2);
    }

    for (const btn of metrics.visibleControls) {
      expect(btn.width, `${contextLabel} (${btn.cls}): min touch width`).toBeGreaterThanOrEqual(
        43.5
      );
      expect(btn.height, `${contextLabel} (${btn.cls}): min touch height`).toBeGreaterThanOrEqual(
        43.5
      );
      expect(btn.left, `${contextLabel} (${btn.cls}): inside toolbar left`).toBeGreaterThanOrEqual(
        metrics.barLeft - 0.5
      );
      expect(btn.right, `${contextLabel} (${btn.cls}): inside toolbar right`).toBeLessThanOrEqual(
        metrics.barRight + 0.5
      );
      expect(btn.top, `${contextLabel} (${btn.cls}): inside toolbar top`).toBeGreaterThanOrEqual(
        metrics.barTop - 0.5
      );
      expect(btn.bottom, `${contextLabel} (${btn.cls}): inside toolbar bottom`).toBeLessThanOrEqual(
        metrics.barBottom + 0.5
      );
      expect(btn.left, `${contextLabel} (${btn.cls}): inside viewport left`).toBeGreaterThanOrEqual(
        0
      );
      expect(btn.right, `${contextLabel} (${btn.cls}): inside viewport right`).toBeLessThanOrEqual(
        metrics.viewportWidth + 0.5
      );
    }
  }).toPass({ timeout: 5_000 });
}

test.describe('sticky review toolbar touch-target geometry on phone widths', () => {
  test.beforeAll(async () => {
    await setReviewDrafts(true);
  });

  test.afterAll(async () => {
    await setReviewDrafts(null);
  });

  for (const theme of ['light', 'dark'] as const) {
    for (const width of [320, 375, 390, 430]) {
      test(`single-row header with >=44px targets, consistent outlines, and no overflow at ${width}px (${theme})`, async ({
        page,
      }) => {
        await page.addInitScript((t) => {
          localStorage.setItem('scion-theme', t);
        }, theme);
        await page.setViewportSize({ width, height: 740 });
        const a = await publish({
          project,
          title: `Sticky Toolbar ${width}px ${theme}`,
          entry: 'index.md',
          files: { 'index.md': Buffer.from(DOC) },
        });
        await openArtifact(page, project, a.id);
        await expect(page.locator('html')).toHaveAttribute('data-theme', theme);
        await startGraphicalReview(page);

        await assertStickyToolbarMobileLayout(page, `${width}px ${theme} graphical (idle)`, {
          maxRows: 1,
          expectedToolButtons: 1,
        });

        // Edit and save a draft via the overflow menu so the draft-status
        // indicator appears on the single-row header.
        await editor(page).click();
        await expect(editor(page)).toBeFocused();
        await settleAfterFocus(page);
        await page.keyboard.type('X');

        await selectOverflowItem(page, 'sl-menu-item.save-draft-menu-item');
        await expect(toolbar(page).locator('.draft-status-icon')).toBeVisible();

        await assertStickyToolbarMobileLayout(page, `${width}px ${theme} graphical (saved draft)`, {
          maxRows: 1,
          expectedToolButtons: 1,
        });

        // Simulate on-screen keyboard open (reduced viewport height).
        await page.setViewportSize({ width, height: 420 });
        await assertStickyToolbarMobileLayout(
          page,
          `${width}px ${theme} graphical (keyboard open)`,
          { maxRows: 1, expectedToolButtons: 1 }
        );
        await page.setViewportSize({ width, height: 740 });

        // Switch to Source view via the overflow menu and re-verify geometry.
        await selectOverflowItem(page, 'sl-menu-item.view-source-menu-item');
        await expect(
          page.locator('scion-page-artifact-detail scion-code-editor.review-editor')
        ).toBeVisible();
        await assertStickyToolbarMobileLayout(page, `${width}px ${theme} source`, {
          maxRows: 2,
          expectedToolButtons: 4,
        });

        // Trigger a source-view reviewHint (Delete with no selection) and verify
        // it renders in .hint-strip without overflowing .g-toolbar.
        await toolbar(page).locator('sl-button', { hasText: 'Delete' }).click();
        await expect(hint(page)).toBeVisible();
        await assertStickyToolbarMobileLayout(page, `${width}px ${theme} source + reviewHint`, {
          maxRows: 2,
          expectedToolButtons: 4,
        });
      });
    }
  }

  test('overflow menu holds view switch, Save Draft, and Abandon while Submit Review stays in the toolbar with keyboard navigation and focus return on close', async ({
    page,
  }) => {
    await page.setViewportSize({ width: 390, height: 740 });
    const a = await publish({
      project,
      title: 'Narrow Overflow Menu A11y',
      entry: 'index.md',
      files: { 'index.md': Buffer.from(DOC) },
    });
    await openArtifact(page, project, a.id);
    await startGraphicalReview(page);

    const bar = toolbar(page);
    const submitBtn = bar.locator('.g-review-actions sl-button.submit-review-btn');
    const overflowBtn = bar.locator('sl-icon-button.review-actions-overflow-btn');
    const menuItems = bar.locator('.review-actions-overflow sl-menu sl-menu-item');

    // Submit Review is visible in the toolbar and initially disabled (no changes).
    await expect(submitBtn).toBeVisible();
    await expect(submitBtn.locator('button')).toBeDisabled();

    // Keyboard open, arrow navigation, and Escape focus return.
    await overflowBtn.locator('button').focus();
    await expect(overflowBtn.locator('button')).toBeFocused();
    await page.keyboard.press('Enter');
    await expect(menuItems.first()).toBeVisible();

    // Order, roles, initial checked/disabled states, and >=44px touch targets (no duplicate Submit).
    await expect(menuItems).toHaveCount(4);
    const expectedValues = ['view:graphical', 'view:source', 'save-draft', 'abandon'];
    for (const [i, val] of expectedValues.entries()) {
      const item = menuItems.nth(i);
      await expect(item).toHaveAttribute('value', val);
      await expect
        .poll(async () => (await item.boundingBox())?.height ?? 0, {
          message: `menu item ${val} min touch height`,
        })
        .toBeGreaterThanOrEqual(43.5);
    }

    await expect(menuItems.nth(0)).toHaveAttribute('role', 'menuitemcheckbox');
    await expect(menuItems.nth(0)).toHaveAttribute('aria-checked', 'true');
    await expect(menuItems.nth(1)).toHaveAttribute('role', 'menuitemcheckbox');
    await expect(menuItems.nth(1)).toHaveAttribute('aria-checked', 'false');
    await expect(menuItems.nth(2)).toHaveAttribute('role', 'menuitem');
    await expect(menuItems.nth(2)).toHaveAttribute('aria-disabled', 'true');
    await expect(menuItems.nth(3)).toHaveAttribute('role', 'menuitem');
    await expect(menuItems.nth(3)).toHaveAttribute('aria-disabled', 'false');

    // Arrow down into menu (Graphical -> Source) and close with Escape; focus returns to overflow trigger.
    await page.keyboard.press('ArrowDown');
    await expect(menuItems.nth(0)).toBeFocused();
    await page.keyboard.press('ArrowDown');
    await expect(menuItems.nth(1)).toBeFocused();
    await page.keyboard.press('Escape');
    await expect(menuItems.first()).toBeHidden();
    await expect(overflowBtn.locator('button')).toBeFocused();

    // Switch to Source via keyboard and confirm active view state updates.
    await page.keyboard.press('ArrowDown');
    await expect(menuItems.nth(0)).toBeFocused();
    await page.keyboard.press('ArrowDown');
    await expect(menuItems.nth(1)).toBeFocused();
    await page.keyboard.press('Enter');
    await expect(menuItems.first()).toBeHidden();
    await expect(
      page.locator('scion-page-artifact-detail scion-code-editor.review-editor')
    ).toBeVisible();

    await overflowBtn.click();
    await expect(menuItems.first()).toBeVisible();
    await expect(menuItems.nth(0)).toHaveAttribute('aria-checked', 'false');
    await expect(menuItems.nth(1)).toHaveAttribute('aria-checked', 'true');
    await menuItems.nth(0).click();
    await expect(menuItems.first()).toBeHidden();
    await expect(editor(page)).toBeVisible();

    // Make an edit, verify Save Draft in menu and Submit Review in toolbar become enabled,
    // save draft, verify Abandon confirmation dialog opens, then Submit Review from toolbar succeeds.
    await editor(page).click();
    await expect(editor(page)).toBeFocused();
    await settleAfterFocus(page);
    await page.keyboard.type('Mobile edit ');

    await expect(submitBtn.locator('button')).toBeEnabled();

    await overflowBtn.click();
    await expect(menuItems.first()).toBeVisible();
    await expect(menuItems.nth(2)).toHaveAttribute('aria-disabled', 'false');
    await menuItems.nth(2).click();
    await expect(menuItems.first()).toBeHidden();
    await expect(bar.locator('.draft-status-icon')).toBeVisible();
    await expect(submitBtn.locator('button')).toBeEnabled();

    // Abandon opens confirmation dialog (cancel it to proceed to Submit).
    await overflowBtn.click();
    await expect(menuItems.first()).toBeVisible();
    await menuItems.nth(3).click();
    await expect(menuItems.first()).toBeHidden();
    const abandonDialog = page.locator('scion-page-artifact-detail sl-dialog.draft-abandon-dialog');
    await expect(abandonDialog).toHaveAttribute('open', '');
    await page.keyboard.press('Escape');
    await expect(abandonDialog.locator('div.dialog[part="base"]')).toBeHidden();

    // Submit Review from toolbar publishes review and exits review mode.
    await submitBtn.click();
    await expect(page.locator('scion-review-editor')).toHaveCount(0);
    await expect(
      page.locator('scion-page-artifact-detail .header-actions sl-button', { hasText: 'Review' })
    ).toBeVisible({ timeout: 15_000 });
  });

  test('switches cleanly between narrow and wide review headers across the 639/640/641px boundary', async ({
    page,
  }) => {
    await page.setViewportSize({ width: 639, height: 740 });
    const a = await publish({
      project,
      title: 'Narrow Wide Boundary 639-641',
      entry: 'index.md',
      files: { 'index.md': Buffer.from(DOC) },
    });
    await openArtifact(page, project, a.id);
    await startGraphicalReview(page);

    const bar = toolbar(page);
    const overflowBtn = bar.locator('sl-icon-button.review-actions-overflow-btn');
    const menuItems = bar.locator('.review-actions-overflow sl-menu sl-menu-item');

    for (const narrowWidth of [639, 640]) {
      await page.setViewportSize({ width: narrowWidth, height: 740 });
      await expect(bar.locator('.view-toggle')).toHaveCount(0);
      await expect(bar.locator('.g-review-actions sl-button.save-draft-btn')).toHaveCount(0);
      await expect(bar.locator('.g-review-actions sl-button.submit-review-btn')).toBeVisible();
      await assertStickyToolbarMobileLayout(page, `${narrowWidth}px boundary`, {
        maxRows: 1,
        expectedToolButtons: 1,
      });
      await overflowBtn.click();
      await expect(menuItems).toHaveCount(4);
      await expect(menuItems.nth(0)).toHaveAttribute('value', 'view:graphical');
      await expect(menuItems.nth(1)).toHaveAttribute('value', 'view:source');
      await expect(menuItems.nth(2)).toHaveAttribute('value', 'save-draft');
      await expect(menuItems.nth(3)).toHaveAttribute('value', 'abandon');
      await page.keyboard.press('Escape');
      await expect(menuItems.first()).toBeHidden();
    }

    await page.setViewportSize({ width: 641, height: 740 });
    await expect(bar.locator('.view-toggle sl-radio-button[value="graphical"]')).toBeVisible();
    await expect(bar.locator('.view-toggle sl-radio-button[value="source"]')).toBeVisible();
    await expect(bar.locator('.g-review-actions sl-button.cancel-review-btn')).toBeVisible();
    await expect(bar.locator('.g-review-actions sl-button.save-draft-btn')).toBeVisible();
    await expect(bar.locator('.g-review-actions sl-button.submit-review-btn')).toBeVisible();
    await overflowBtn.click();
    await expect(menuItems).toHaveCount(1);
    await expect(menuItems.first()).toHaveAttribute('value', 'abandon');
    await page.keyboard.press('Escape');
    await expect(menuItems.first()).toBeHidden();
  });

  for (const draftCase of [
    {
      name: 'too_large',
      status: 413,
      body: { code: 'draft_too_large', error: 'draft too large' },
    },
    {
      name: 'no_access',
      status: 403,
      body: { error: 'forbidden' },
    },
  ]) {
    test(`wraps cleanly with >=44px touch targets in ${draftCase.name} draft state at 320px, 375px, and 414px`, async ({
      page,
    }) => {
      await page.setViewportSize({ width: 320, height: 740 });
      const a = await publish({
        project,
        title: `Sticky Toolbar ${draftCase.name}`,
        entry: 'index.md',
        files: { 'index.md': Buffer.from(DOC) },
      });
      await openArtifact(page, project, a.id);
      await startGraphicalReview(page);

      await page.route('**/review-draft*', async (route) => {
        if (route.request().method() === 'PUT') {
          await route.fulfill({
            status: draftCase.status,
            contentType: 'application/json',
            body: JSON.stringify(draftCase.body),
          });
          return;
        }
        await route.continue();
      });

      await editor(page).click();
      await expect(editor(page)).toBeFocused();
      await settleAfterFocus(page);
      await page.keyboard.type('X');

      await selectOverflowItem(page, 'sl-menu-item.save-draft-menu-item');

      const downloadBtn = toolbar(page).locator('sl-button.draft-download-btn');
      await expect(downloadBtn).toBeVisible();

      for (const width of [320, 375, 414]) {
        await page.setViewportSize({ width, height: 740 });
        await expect(downloadBtn).toBeVisible();
        await assertStickyToolbarMobileLayout(page, `${width}px ${draftCase.name} graphical`, {
          maxRows: width === 320 ? 2 : 1,
          expectedToolButtons: 1,
          expectDownload: true,
        });
      }

      await selectOverflowItem(page, 'sl-menu-item.view-source-menu-item');
      await expect(
        page.locator('scion-page-artifact-detail scion-code-editor.review-editor')
      ).toBeVisible();

      for (const width of [320, 375, 414]) {
        await page.setViewportSize({ width, height: 740 });
        await expect(downloadBtn).toBeVisible();
        await assertStickyToolbarMobileLayout(page, `${width}px ${draftCase.name} source`, {
          maxRows: 2,
          expectedToolButtons: 4,
          expectDownload: true,
        });
      }
    });
  }
});

test.describe('version menu on phone widths', () => {
  test.beforeAll(async () => {
    await setReviewDrafts(true);
  });

  test.afterAll(async () => {
    await setReviewDrafts(null);
  });

  for (const width of [375, 430]) {
    test(`opening version menu causes no horizontal overflow at ${width}px`, async ({ page }) => {
      await page.setViewportSize({ width, height: 740 });
      const v1 = await publish({
        project,
        title: `Version Menu Mobile ${width}px`,
        note: 'Initial publication note with enough words to exceed a narrow mobile viewport width',
        entry: 'index.md',
        files: { 'index.md': Buffer.from('# Version 1\n\nInitial content.\n') },
      });
      await publish({
        artifactId: v1.id,
        note: 'Follow-up revision note describing layout changes across narrow phone viewports',
        entry: 'index.md',
        files: { 'index.md': Buffer.from('# Version 2\n\nUpdated content.\n') },
      });

      // Save a review draft on v2 so the Draft badge renders in the Version menu.
      await openArtifact(page, project, v1.id);
      await startGraphicalReview(page);
      await editor(page).click();
      await expect(editor(page)).toBeFocused();
      await settleAfterFocus(page);
      await page.keyboard.type('X');
      await selectOverflowItem(page, 'sl-menu-item.save-draft-menu-item');
      await expect(toolbar(page).locator('.draft-status-icon')).toBeVisible();

      // Reopen the artifact detail view (outside review mode) so the header
      // Version menu is visible with the saved draft attached to v2.
      await openArtifact(page, project, v1.id);
      const dropdown = page.locator('scion-page-artifact-detail sl-dropdown.version-menu');
      const trigger = dropdown.locator('sl-button[slot="trigger"]');
      await expect(trigger).toBeVisible();

      const beforeOverflow = await page.evaluate(() => ({
        scrollWidth: document.documentElement.scrollWidth,
        innerWidth: window.innerWidth,
      }));
      expect(beforeOverflow.scrollWidth).toBeLessThanOrEqual(beforeOverflow.innerWidth);

      await trigger.click();
      await expect(dropdown).toHaveAttribute('open', '');
      const menu = dropdown.locator('sl-menu');
      await expect(menu).toBeVisible();

      const layout = await dropdown.evaluate((dd) => {
        const m = dd.querySelector('sl-menu')!;
        const menuRect = m.getBoundingClientRect();
        const checkedItem = m.querySelector('sl-menu-item[value="2"]')!;
        const checkedRect = checkedItem.getBoundingClientRect();
        const checkIcon = checkedItem.shadowRoot?.querySelector('.menu-item__check');
        const checkStyle = checkIcon ? getComputedStyle(checkIcon) : null;
        const checkRect = checkIcon ? checkIcon.getBoundingClientRect() : null;
        const labelEl = checkedItem.shadowRoot?.querySelector('.menu-item__label');
        const labelStyle = labelEl ? getComputedStyle(labelEl) : null;
        const badge = checkedItem.querySelector('sl-badge.draft-chip-badge');
        const badgeRect = badge ? badge.getBoundingClientRect() : null;
        const note = checkedItem.querySelector('.menu-note');
        const noteRect = note ? note.getBoundingClientRect() : null;
        return {
          scrollWidth: document.documentElement.scrollWidth,
          innerWidth: window.innerWidth,
          menuLeft: menuRect.left,
          menuRight: menuRect.right,
          menuWidth: menuRect.width,
          checkedAttr: checkedItem.hasAttribute('checked'),
          checkedRight: checkedRect.right,
          checkVisible: checkStyle?.visibility === 'visible',
          checkWidth: checkRect?.width ?? 0,
          labelWhiteSpace: labelStyle?.whiteSpace ?? '',
          labelScrollWidth: labelEl?.scrollWidth ?? 0,
          labelClientWidth: labelEl?.clientWidth ?? 0,
          badgeText: badge?.textContent?.trim() ?? '',
          badgeRight: badgeRect?.right ?? 0,
          badgeWidth: badgeRect?.width ?? 0,
          noteText: note?.textContent?.trim() ?? '',
          noteRight: noteRect?.right ?? 0,
          noteHeight: noteRect?.height ?? 0,
        };
      });

      expect(layout.scrollWidth, `${width}px: document scrollWidth`).toBeLessThanOrEqual(
        layout.innerWidth
      );
      expect(layout.menuLeft, `${width}px: menu left inside viewport`).toBeGreaterThanOrEqual(-0.5);
      expect(layout.menuRight, `${width}px: menu right inside viewport`).toBeLessThanOrEqual(
        layout.innerWidth + 0.5
      );
      expect(layout.menuWidth, `${width}px: menu width capped to viewport`).toBeLessThanOrEqual(
        layout.innerWidth
      );
      expect(layout.checkedAttr, `${width}px: current version checked`).toBe(true);
      expect(layout.checkVisible, `${width}px: check icon visible`).toBe(true);
      expect(layout.checkWidth, `${width}px: check icon rendered`).toBeGreaterThan(0);
      expect(layout.labelWhiteSpace, `${width}px: label wraps`).toBe('normal');
      expect(
        layout.labelScrollWidth,
        `${width}px: label has no horizontal overflow`
      ).toBeLessThanOrEqual(layout.labelClientWidth + 1);
      expect(layout.checkedRight, `${width}px: item fits inside menu`).toBeLessThanOrEqual(
        layout.menuRight + 0.5
      );
      expect(layout.badgeText, `${width}px: Draft badge text`).toBe('Draft');
      expect(layout.badgeWidth, `${width}px: Draft badge rendered`).toBeGreaterThan(0);
      expect(layout.badgeRight, `${width}px: Draft badge inside menu`).toBeLessThanOrEqual(
        layout.menuRight + 0.5
      );
      expect(layout.noteText, `${width}px: note text present`).toContain('Follow-up revision note');
      expect(layout.noteHeight, `${width}px: note rendered`).toBeGreaterThan(0);
      expect(layout.noteRight, `${width}px: note inside menu`).toBeLessThanOrEqual(
        layout.menuRight + 0.5
      );
    });
  }
});
