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

import { afterEach, describe, expect, it, vi } from 'vitest';

import { findOutOfMarkEdits } from '../../utils/critic-unmarked.js';
import type { OutOfMarkEdit } from '../../utils/critic-unmarked.js';
import './review-editor.js';
import { EARLIER_COMMENT_HINT, OWN_COMMENT_HINT, REVIEW_CHANGE_DELAY_MS } from './review-editor.js';
import type { ScionReviewEditor } from './review-editor.js';
import type { ReviewController } from './editor/controller.js';
import type { ReviewChangeDetail } from './review-editor-loader.js';

afterEach(() => {
  document.body.replaceChildren();
  vi.unstubAllGlobals();
});

async function mount(content: string): Promise<{ el: ScionReviewEditor; changes: string[] }> {
  const el = document.createElement('scion-review-editor') as ScionReviewEditor;
  el.content = content;
  el.entryPath = 'doc.md';
  const changes: string[] = [];
  el.addEventListener('review-change', (e) =>
    changes.push((e as CustomEvent<{ text: string }>).detail.text)
  );
  document.body.append(el);
  await el.updateComplete;
  await el.ready;
  return { el, changes };
}

const controllerOf = (el: ScionReviewEditor): ReviewController =>
  (el as unknown as { controller: ReviewController }).controller;

const pause = (): Promise<void> => new Promise((r) => setTimeout(r, REVIEW_CHANGE_DELAY_MS + 50));

/** A composition that replaces "dog" (refused: compositions may only insert). */
function refusedComposition(c: ReviewController): void {
  const view = c.view;
  let p = -1;
  view.state.doc.descendants((n, pos) => {
    if (p < 0 && n.isText && n.text!.includes('code')) p = pos + n.text!.indexOf('code');
  });
  c.beginComposition();
  const tr = view.state.tr.insertText('犬', p, p + 4);
  tr.setMeta('composition', 1);
  view.dispatch(tr);
  c.endComposition();
  c.settleComposition();
}

describe('scion-review-editor review-change', () => {
  it('is not sent for a refused composition in an unedited document', async () => {
    const { el, changes } = await mount('```\ncode\n```\n');
    const c = controllerOf(el);
    refusedComposition(c);
    await pause();
    expect(c.dirty).toBe(false);
    expect(changes).toEqual([]);
  });

  it('is sent after an edit (positive control)', async () => {
    const { el, changes } = await mount('a dog\n');
    const c = controllerOf(el);
    const view = c.view;
    view.dispatch(view.state.tr.insertText('big ', 3));
    await pause();
    expect(changes).toEqual(['a {++big ++}dog\n']);
  });

  it('says whether focus leaving the editor sent it (ptone/scion#6952)', async () => {
    const sentBy = (el: ScionReviewEditor): ReviewChangeDetail[] => {
      const sent: ReviewChangeDetail[] = [];
      el.addEventListener('review-change', (e) =>
        sent.push((e as CustomEvent<ReviewChangeDetail>).detail)
      );
      return sent;
    };
    // After typing pauses: blur false.
    const paused = await mount('a dog\n');
    const afterPause = sentBy(paused.el);
    let view = controllerOf(paused.el).view;
    view.dispatch(view.state.tr.insertText('big ', 3));
    await pause();
    expect(afterPause).toEqual([{ text: 'a {++big ++}dog\n', blur: false }]);
    paused.el.remove();
    // An edit, then focus leaves within the pause: sent once, by the blur
    // (the page keeps its hint for it).
    const left = await mount('a dog\n');
    const onBlur = sentBy(left.el);
    view = controllerOf(left.el).view;
    view.dispatch(view.state.tr.insertText('big ', 3));
    view.dom.dispatchEvent(new FocusEvent('blur'));
    await pause();
    expect(onBlur).toEqual([{ text: 'a {++big ++}dog\n', blur: true }]);
  });

  it('does not re-emit on blur when nothing changed since the last report (ptone/scion#7044)', async () => {
    const { el } = await mount('a dog\n');
    const sent: ReviewChangeDetail[] = [];
    el.addEventListener('review-change', (e) =>
      sent.push((e as CustomEvent<ReviewChangeDetail>).detail)
    );
    const view = controllerOf(el).view;

    // First edit reported after typing pauses.
    view.dispatch(view.state.tr.insertText('big ', 3));
    await pause();
    expect(sent).toEqual([{ text: 'a {++big ++}dog\n', blur: false }]);

    // Focus leaving repeatedly with no new edits sends nothing.
    view.dom.dispatchEvent(new FocusEvent('blur'));
    view.dom.dispatchEvent(new FocusEvent('blur'));
    expect(sent).toHaveLength(1);

    // A new edit followed by blur reports only the new change, once.
    view.dispatch(view.state.tr.insertText('very ', 3));
    view.dom.dispatchEvent(new FocusEvent('blur'));
    await pause();
    expect(sent).toEqual([
      { text: 'a {++big ++}dog\n', blur: false },
      { text: 'a {++very big ++}dog\n', blur: true },
    ]);

    // Another blur with no further edits sends nothing.
    view.dom.dispatchEvent(new FocusEvent('blur'));
    expect(sent).toHaveLength(2);
  });

  it('keeps direct flush() reads accurate between reports (ptone/scion#7044)', async () => {
    const { el } = await mount('a dog\n');
    const sent: ReviewChangeDetail[] = [];
    el.addEventListener('review-change', (e) =>
      sent.push((e as CustomEvent<ReviewChangeDetail>).detail)
    );
    const view = controllerOf(el).view;

    // Edit 1 reported after pause; direct flush() still sees controller.dirty and returns edited text.
    view.dispatch(view.state.tr.insertText('big ', 3));
    await pause();
    expect(sent).toEqual([{ text: 'a {++big ++}dog\n', blur: false }]);
    expect(el.flush()).toBe('a {++big ++}dog\n');

    // Blur after direct flush() of already-reported text emits nothing.
    view.dom.dispatchEvent(new FocusEvent('blur'));
    expect(sent).toHaveLength(1);

    // Edit 2 read directly by flush() before the debounce timer fires:
    // flush() returns the new text, and a subsequent blur still reports it once.
    view.dispatch(view.state.tr.insertText('very ', 3));
    expect(el.flush()).toBe('a {++very big ++}dog\n');
    await pause();
    expect(sent).toHaveLength(1);

    view.dom.dispatchEvent(new FocusEvent('blur'));
    expect(sent).toEqual([
      { text: 'a {++big ++}dog\n', blur: false },
      { text: 'a {++very big ++}dog\n', blur: true },
    ]);
    view.dom.dispatchEvent(new FocusEvent('blur'));
    expect(sent).toHaveLength(2);
  });

  it('reports an IME composition committed by blur before settle once, with blur: true (ptone/scion#7044)', async () => {
    const { el } = await mount('a dog\n');
    const sent: ReviewChangeDetail[] = [];
    el.addEventListener('review-change', (e) =>
      sent.push((e as CustomEvent<ReviewChangeDetail>).detail)
    );
    const c = controllerOf(el);
    const view = c.view;

    c.beginComposition();
    const tr = view.state.tr.insertText('犬', 3);
    tr.setMeta('composition', 1);
    view.dispatch(tr);
    c.endComposition();

    // Focus leaves before the deferred settleComposition() runs.
    view.dom.dispatchEvent(new FocusEvent('blur'));
    expect(sent).toEqual([{ text: 'a {++犬++}dog\n', blur: true }]);

    // No trailing duplicate after the settle timer and debounce elapse.
    await pause();
    expect(sent).toHaveLength(1);
  });

  it('does not re-emit when an edit is reverted back to the last reported text (ptone/scion#7044)', async () => {
    const { el } = await mount('a dog\n');
    const sent: ReviewChangeDetail[] = [];
    el.addEventListener('review-change', (e) =>
      sent.push((e as CustomEvent<ReviewChangeDetail>).detail)
    );
    const view = controllerOf(el).view;

    // Initial edit is reported after typing pauses.
    view.dispatch(view.state.tr.insertText('big ', 3));
    await pause();
    expect(sent).toEqual([{ text: 'a {++big ++}dog\n', blur: false }]);

    // Edit then revert back to the reported text before debounce fires.
    view.dispatch(view.state.tr.insertText('very ', 3));
    view.dispatch(view.state.tr.delete(3, 8));
    await pause();
    expect(sent).toHaveLength(1);

    // Edit then revert back to the reported text before blur fires.
    view.dispatch(view.state.tr.insertText('very ', 3));
    view.dispatch(view.state.tr.delete(3, 8));
    view.dom.dispatchEvent(new FocusEvent('blur'));
    await pause();
    expect(sent).toHaveLength(1);
    expect(el.flush()).toBe('a {++big ++}dog\n');
  });
});

describe('scion-review-editor scrollInset', () => {
  type Sides = { top: number; right: number; bottom: number; left: number };
  const props = (el: ScionReviewEditor): { margin: Sides; threshold: Sides } => {
    const view = controllerOf(el).view;
    return {
      margin: view.someProp('scrollMargin') as Sides,
      threshold: view.someProp('scrollThreshold') as Sides,
    };
  };

  it('keeps a caret scrolled into view clear of the pinned toolbar', async () => {
    const { el } = await mount('a dog\n');
    el.scrollInset = 100;
    await el.updateComplete;
    // A caret under the toolbar counts as out of view, and lands below it.
    expect(props(el).margin.top).toBe(108);
    expect(props(el).threshold.top).toBe(108);
    el.scrollInset = 40.4;
    await el.updateComplete;
    expect(props(el).margin.top).toBe(49);
    expect(props(el).margin.bottom).toBe(5);
  });

  it('keeps focused comment badges and links clear of the pinned toolbar', async () => {
    const { el } = await mount('a {==dog==}{>>Why?<<} and [a link](https://example.com)\n');
    el.scrollInset = 100;
    await el.updateComplete;
    // Focus scrolling reads scroll-margin, which reads this height.
    const root = el.shadowRoot!.querySelector<HTMLElement>('.editor-root')!;
    expect(root.style.getPropertyValue('--review-scroll-inset')).toBe('108px');
    const badge = root.querySelector<HTMLElement>('.critic-comment')!;
    expect(badge.getAttribute('tabindex')).toBe('0');
    const css = Array.from(el.shadowRoot!.adoptedStyleSheets ?? [])
      .flatMap((sheet) => Array.from(sheet.cssRules))
      .map((r) => r.cssText)
      .join('\n');
    expect(css).toMatch(
      /\.editor-root \[tabindex\],\s*\.editor-root a\[href\]\s*\{\s*scroll-margin-top: var\(--review-scroll-inset, 0px\);/
    );
    // 0, nothing pinned: today's behaviour, ProseMirror's defaults and a 0
    // scroll-margin (the CSS default).
    el.scrollInset = 0;
    await el.updateComplete;
    // Always set here, so an inherited value cannot act as a second input.
    expect(root.style.getPropertyValue('--review-scroll-inset')).toBe('0px');
    expect(props(el).margin).toEqual({ top: 5, right: 5, bottom: 5, left: 5 });
    expect(props(el).threshold).toEqual({ top: 0, right: 0, bottom: 0, left: 0 });
  });

  it('treats a negative, NaN or infinite inset as nothing pinned', async () => {
    const { el } = await mount('a dog\n');
    const root = el.shadowRoot!.querySelector<HTMLElement>('.editor-root')!;
    for (const bad of [-40, Number.NaN, Number.POSITIVE_INFINITY, Number.NEGATIVE_INFINITY]) {
      el.scrollInset = 100;
      await el.updateComplete;
      el.scrollInset = bad;
      await el.updateComplete;
      expect(root.style.getPropertyValue('--review-scroll-inset'), String(bad)).toBe('0px');
      expect(props(el).margin.top, String(bad)).toBe(5);
      expect(props(el).threshold.top, String(bad)).toBe(0);
    }
  });

  it('applies an inset set before the editor started', async () => {
    const el = document.createElement('scion-review-editor') as ScionReviewEditor;
    el.content = 'a dog\n';
    el.entryPath = 'doc.md';
    el.scrollInset = 60;
    document.body.append(el);
    await el.updateComplete;
    await el.ready;
    expect(props(el).margin.top).toBe(68);
  });
});

/**
 * The comment card (ptone/scion#6850): a read-only tooltip whose last line
 * says how the reviewer's own comment is edited, or that an earlier one is
 * read-only.
 */
describe('scion-review-editor comment card hint', () => {
  async function cardFor(el: ScionReviewEditor, index: number): Promise<Element | null> {
    const badge = controllerOf(el).view.dom.querySelectorAll('.critic-comment')[index];
    expect(badge).toBeDefined();
    badge.dispatchEvent(new MouseEvent('mouseover', { bubbles: true }));
    await el.updateComplete;
    return el.shadowRoot!.querySelector('sl-popup .card');
  }

  it('says an earlier comment is read-only, and the own one is edited by click or Enter', async () => {
    const { el } = await mount('one two {>>earlier<<}\n');
    const earlier = await cardFor(el, 0);
    expect(earlier?.querySelector('.card-note')?.textContent).toBe('earlier');
    expect(earlier?.querySelector('.card-hint')?.textContent).toBe(EARLIER_COMMENT_HINT);

    // Add the reviewer's own comment on "two" through the note dialog.
    const dialog = el.shadowRoot!.querySelector('scion-review-note-dialog') as unknown as {
      ask: () => Promise<string>;
    };
    dialog.ask = () => Promise.resolve('mine');
    const c = controllerOf(el);
    let p = -1;
    c.view.state.doc.descendants((n, pos) => {
      if (p < 0 && n.isText && n.text!.includes('two')) p = pos + n.text!.indexOf('two');
    });
    // The editor's own selection class (no ProseMirror import outside the editor).
    type Sel = Parameters<typeof c.view.state.tr.setSelection>[0];
    const TextSel = c.view.state.selection.constructor as unknown as {
      create(doc: unknown, from: number, to: number): Sel;
    };
    c.view.dispatch(c.view.state.tr.setSelection(TextSel.create(c.view.state.doc, p, p + 3)));
    await el.comment();
    await el.updateComplete;
    expect(el.flush()).toBe('one {==two==}{>>mine<<} {>>earlier<<}\n');
    const own = await cardFor(el, 0);
    expect(own?.querySelector('.card-note')?.textContent).toBe('mine');
    expect(own?.querySelector('.card-hint')?.textContent).toBe(OWN_COMMENT_HINT);
    // The card stays a read-only tooltip: no control in it.
    expect(el.shadowRoot!.querySelector('sl-popup')?.getAttribute('role')).toBe('tooltip');
    expect(own?.querySelector('button, sl-button, a, input')).toBeNull();
  });
});

/**
 * An edit made from a comment badge (ptone/scion#6850) is a document change
 * like any other: the element sends review-change with the new text.
 */
describe('scion-review-editor review-change after an edit from a badge', () => {
  /** Mounts "one two three" with the reviewer's own comment "old" on "two". */
  async function withOwnComment(): Promise<{
    el: ScionReviewEditor;
    changes: string[];
    answer: { note: string };
  }> {
    const { el, changes } = await mount('one two three\n');
    const answer = { note: 'old' };
    const dialog = el.shadowRoot!.querySelector('scion-review-note-dialog') as unknown as {
      ask: () => Promise<string>;
    };
    dialog.ask = () => Promise.resolve(answer.note);
    const c = controllerOf(el);
    let p = -1;
    c.view.state.doc.descendants((n, pos) => {
      if (p < 0 && n.isText && n.text!.includes('two')) p = pos + n.text!.indexOf('two');
    });
    // The editor's own selection class (no ProseMirror import outside the editor).
    type Sel = Parameters<typeof c.view.state.tr.setSelection>[0];
    const TextSel = c.view.state.selection.constructor as unknown as {
      create(doc: unknown, from: number, to: number): Sel;
    };
    c.view.dispatch(c.view.state.tr.setSelection(TextSel.create(c.view.state.doc, p, p + 3)));
    await el.comment();
    await pause();
    expect(changes.at(-1)).toBe('one {==two==}{>>old<<} three\n');
    return { el, changes, answer };
  }

  /** Clicks the comment badge as ProseMirror does: handleClickOn on the atom. */
  function clickBadge(el: ScionReviewEditor): boolean {
    const view = controllerOf(el).view;
    let at = -1;
    view.state.doc.descendants((n, pos) => {
      if (at < 0 && n.type.name === 'critic_comment') at = pos;
    });
    expect(at).toBeGreaterThanOrEqual(0);
    const node = view.state.doc.nodeAt(at)!;
    const e = new MouseEvent('click', { bubbles: true, cancelable: true, button: 0 });
    return !!view.someProp('handleClickOn', (f) => f(view, at, node, at, e, true));
  }

  it('is sent with the changed note', async () => {
    const { el, changes, answer } = await withOwnComment();
    const before = changes.length;
    answer.note = 'new';
    expect(clickBadge(el)).toBe(true);
    await pause();
    expect(changes.length).toBeGreaterThan(before);
    expect(changes.at(-1)).toBe('one {==two==}{>>new<<} three\n');
  });

  it('is sent without the comment and its highlight after an empty save', async () => {
    const { el, changes, answer } = await withOwnComment();
    const before = changes.length;
    answer.note = '';
    expect(clickBadge(el)).toBe(true);
    await pause();
    expect(changes.length).toBeGreaterThan(before);
    expect(changes.at(-1)).toBe('one two three\n');
  });
});

describe('scion-review-editor baseContent ownership restoration', () => {
  it('shows OWN_COMMENT_HINT on restored own comments and EARLIER_COMMENT_HINT on earlier comments', async () => {
    const el = document.createElement('scion-review-editor') as ScionReviewEditor;
    el.baseContent = 'one two {>>earlier<<}\n';
    el.content = 'one {==two==}{>>mine<<} {>>earlier<<}\n';
    el.noteAuthor = 'Alice';
    el.entryPath = 'doc.md';
    document.body.append(el);
    await el.updateComplete;
    await el.ready;

    const badges = controllerOf(el).view.dom.querySelectorAll('.critic-comment');
    expect(badges).toHaveLength(2);

    badges[0].dispatchEvent(new MouseEvent('mouseover', { bubbles: true }));
    await el.updateComplete;
    const ownCard = el.shadowRoot!.querySelector('sl-popup .card');
    expect(ownCard?.querySelector('.card-title')?.textContent).toContain('Comment 1 · You');
    expect(ownCard?.querySelector('.card-hint')?.textContent).toBe(OWN_COMMENT_HINT);

    badges[1].dispatchEvent(new MouseEvent('mouseover', { bubbles: true }));
    await el.updateComplete;
    const earlierCard = el.shadowRoot!.querySelector('sl-popup .card');
    expect(earlierCard?.querySelector('.card-title')?.textContent).toContain('Comment 2 · Alice');
    expect(earlierCard?.querySelector('.card-hint')?.textContent).toBe(EARLIER_COMMENT_HINT);
  });

  it('emits unmarked-source hint when baseContent has marks and clean text changed', async () => {
    const hints: string[] = [];
    const el = document.createElement('scion-review-editor') as ScionReviewEditor;
    el.baseContent = 'one {>>earlier<<} two\n';
    el.content = 'one changed {>>earlier<<} two {++own++}\n';
    el.entryPath = 'doc.md';
    el.addEventListener('review-hint', (e) =>
      hints.push((e as CustomEvent<{ kind: string }>).detail.kind)
    );
    document.body.append(el);
    await el.updateComplete;
    await el.ready;

    expect(hints).toEqual(['unmarked-source']);
    expect(el.hasOwnMarks()).toBe(false);
  });
});

/**
 * The link card (ptone/scion#6874): anchored to a followable link when the
 * cursor is inside it, showing the resolved address as plain text and an Open
 * button that uses the same validation and open path as Mod-click, reachable
 * by keyboard.
 */
describe('scion-review-editor link card (ptone/scion#6874)', () => {
  const LINK_DOC =
    'See [the site](https://example.com/page) and [notes](notes.md) and ' +
    '[bad](javascript:alert(1)) and [missing](nope.md) here.\n';

  async function mountWithLinks(content = LINK_DOC): Promise<{
    el: ScionReviewEditor;
    opened: unknown[][];
  }> {
    const opened: unknown[][] = [];
    vi.stubGlobal(
      'open',
      vi.fn((...args: unknown[]) => {
        opened.push(args);
        return null;
      })
    );
    const el = document.createElement('scion-review-editor') as ScionReviewEditor;
    el.content = content;
    el.artifactId = 'art1';
    el.seq = 3;
    el.entryPath = 'docs/guide.md';
    el.files = [
      { path: 'docs/guide.md', size: 10, sha256: 'a', mediaType: 'text/markdown' },
      { path: 'docs/notes.md', size: 10, sha256: 'b', mediaType: 'text/markdown' },
    ];
    document.body.append(el);
    await el.updateComplete;
    await el.ready;
    return { el, opened };
  }

  function moveCursorTo(el: ScionReviewEditor, needle: string): void {
    const c = controllerOf(el);
    let at = -1;
    c.view.state.doc.descendants((n, pos) => {
      if (at < 0 && n.isText && n.text!.includes(needle)) {
        at = pos + n.text!.indexOf(needle) + 1;
      }
    });
    expect(at, `text "${needle}"`).toBeGreaterThanOrEqual(0);
    type Sel = Parameters<typeof c.view.state.tr.setSelection>[0];
    const TextSel = c.view.state.selection.constructor as unknown as {
      create(doc: unknown, from: number, to?: number): Sel;
    };
    c.view.dispatch(c.view.state.tr.setSelection(TextSel.create(c.view.state.doc, at)));
  }

  function linkAnchor(el: ScionReviewEditor, text: string): HTMLAnchorElement {
    const a = Array.from(controllerOf(el).view.dom.querySelectorAll('a')).find(
      (x) => x.textContent === text
    );
    if (!a) throw new Error(`no link ${text}`);
    return a;
  }

  it('shows the link card for followable links only (disallowed scheme and missing file show no card)', async () => {
    const { el } = await mountWithLinks();

    // Positive control: allowed external link shows card anchored to the link.
    moveCursorTo(el, 'the site');
    await el.updateComplete;
    const popup = el.shadowRoot!.querySelector('sl-popup.link-popup') as
      | (Element & { anchor?: Element })
      | null;
    expect(popup).not.toBeNull();
    expect(popup?.anchor).toBe(linkAnchor(el, 'the site'));
    expect(popup?.querySelector('.link-card-url')?.textContent).toBe('https://example.com/page');
    expect(popup?.querySelector('.link-card-open')?.textContent?.trim()).toBe('Open');

    // Allowed relative version file link shows the resolved file route.
    moveCursorTo(el, 'notes');
    await el.updateComplete;
    expect(el.shadowRoot!.querySelector('.link-card-url')?.textContent).toBe(
      '/api/v1/artifacts/art1/versions/3/files/docs/notes.md'
    );

    // Disallowed javascript: scheme: no link card and no Open action.
    moveCursorTo(el, 'bad');
    await el.updateComplete;
    expect(el.shadowRoot!.querySelector('sl-popup.link-popup')).toBeNull();
    expect(el.shadowRoot!.querySelector('.link-card-open')).toBeNull();

    // Missing relative file: no link card and no Open action.
    moveCursorTo(el, 'missing');
    await el.updateComplete;
    expect(el.shadowRoot!.querySelector('sl-popup.link-popup')).toBeNull();

    // Plain text: no link card.
    moveCursorTo(el, 'here');
    await el.updateComplete;
    expect(el.shadowRoot!.querySelector('sl-popup.link-popup')).toBeNull();
  });

  it('clicking Open opens exactly one new tab with the resolved address and leaves the document unchanged', async () => {
    const { el, opened } = await mountWithLinks();
    const before = el.flush();

    moveCursorTo(el, 'the site');
    await el.updateComplete;
    const openBtn = el.shadowRoot!.querySelector<HTMLButtonElement>('.link-card-open')!;
    expect(openBtn).not.toBeNull();
    openBtn.click();
    expect(opened).toEqual([['https://example.com/page', '_blank', 'noopener,noreferrer']]);

    moveCursorTo(el, 'notes');
    await el.updateComplete;
    el.shadowRoot!.querySelector<HTMLButtonElement>('.link-card-open')!.click();
    expect(opened).toEqual([
      ['https://example.com/page', '_blank', 'noopener,noreferrer'],
      ['/api/v1/artifacts/art1/versions/3/files/docs/notes.md', '_blank', 'noopener,noreferrer'],
    ]);

    expect(el.flush()).toBe(before);
  });

  it('prevents mousedown default on Open so non-focusing browsers (Safari/Firefox macOS) keep the card and open once', async () => {
    const { el, opened } = await mountWithLinks();
    const view = controllerOf(el).view;

    moveCursorTo(el, 'the site');
    await el.updateComplete;
    const openBtn = el.shadowRoot!.querySelector<HTMLButtonElement>('.link-card-open')!;
    expect(openBtn).not.toBeNull();

    // Pressing Open must prevent mousedown default so the editor does not blur.
    const down = new MouseEvent('mousedown', { bubbles: true, cancelable: true, button: 0 });
    openBtn.dispatchEvent(down);
    // Simulate browsers (Safari and Firefox on macOS) that do not focus a
    // <button> on mouse press and blur the editor with relatedTarget === null
    // whenever mousedown is not prevented.
    if (!down.defaultPrevented) {
      view.dom.dispatchEvent(new FocusEvent('focusout', { bubbles: true, relatedTarget: null }));
      await el.updateComplete;
    }

    expect(down.defaultPrevented).toBe(true);
    expect(openBtn.isConnected).toBe(true);

    openBtn.click();
    expect(opened).toEqual([['https://example.com/page', '_blank', 'noopener,noreferrer']]);
  });

  it('is keyboard reachable: Tab moves focus to Open, activating it opens once, and Escape dismisses', async () => {
    const { el, opened } = await mountWithLinks();
    const view = controllerOf(el).view;

    // Cursor enters the link via keyboard selection.
    moveCursorTo(el, 'the site');
    await el.updateComplete;
    const openBtn = el.shadowRoot!.querySelector<HTMLButtonElement>('.link-card-open')!;
    expect(openBtn).not.toBeNull();

    // Pressing Tab in the editor moves focus directly to the Open button.
    const tab = new KeyboardEvent('keydown', { key: 'Tab', bubbles: true, cancelable: true });
    view.dom.dispatchEvent(tab);
    expect(tab.defaultPrevented).toBe(true);
    expect(el.shadowRoot!.activeElement).toBe(openBtn);

    // Focus leaving view.dom into the link card keeps the card open.
    view.dom.dispatchEvent(new FocusEvent('focusout', { bubbles: true, relatedTarget: openBtn }));
    await el.updateComplete;
    expect(el.shadowRoot!.querySelector('.link-card-open')).toBe(openBtn);

    // Activating the focused Open button opens exactly one new tab.
    openBtn.click();
    expect(opened).toEqual([['https://example.com/page', '_blank', 'noopener,noreferrer']]);

    // Pressing Escape on the link card dismisses it and returns focus to the editor.
    const esc = new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true });
    openBtn.dispatchEvent(esc);
    await el.updateComplete;
    expect(esc.defaultPrevented).toBe(true);
    expect(el.shadowRoot!.querySelector('sl-popup.link-popup')).toBeNull();
  });

  it('shows the link card on focusin to an anchor and opens via Ctrl+Enter', async () => {
    const { el, opened } = await mountWithLinks();
    const site = linkAnchor(el, 'the site');

    site.dispatchEvent(new FocusEvent('focusin', { bubbles: true }));
    await el.updateComplete;
    expect(el.shadowRoot!.querySelector('.link-card-url')?.textContent).toBe(
      'https://example.com/page'
    );

    const modEnter = new KeyboardEvent('keydown', {
      key: 'Enter',
      ctrlKey: true,
      bubbles: true,
      cancelable: true,
    });
    site.dispatchEvent(modEnter);
    expect(modEnter.defaultPrevented).toBe(true);
    expect(opened).toEqual([['https://example.com/page', '_blank', 'noopener,noreferrer']]);
  });
});

describe('scion-review-editor out-of-mark flags and per-flag revert (#7506)', () => {
  it('renders inline decorations and right-margin red flags, and emits revert on click', async () => {
    const base = 'Q: Target date?\n\nA: [placeholder]\n\nNotes: keep.\n';
    const review = 'Q: Target DATE?\n\nA: {++2026-12-10++}\n\nNotes: keep.{>>checked<<}\n';
    const edits = findOutOfMarkEdits(review, base);
    expect(edits).toHaveLength(2);

    const { el } = await mount(review);
    const reverted: { edit: OutOfMarkEdit; index: number }[] = [];
    el.addEventListener('review-revert-unmarked', (e) => {
      reverted.push((e as CustomEvent<{ edit: OutOfMarkEdit; index: number }>).detail);
    });

    el.outOfMarkEdits = edits;
    el.activeOutOfMarkIndex = 0;
    await el.updateComplete;

    // Inline span for replacement + caret widget for deleted placeholder.
    expect(el.shadowRoot!.querySelectorAll('.oom-span').length).toBe(1);
    expect(el.shadowRoot!.querySelectorAll('.oom-caret').length).toBe(1);

    // Two right-margin red flags.
    const flags = el.shadowRoot!.querySelectorAll<HTMLButtonElement>('.oom-flag');
    expect(flags.length).toBe(2);
    expect(flags[0].classList.contains('active')).toBe(true);
    expect(flags[0].getAttribute('aria-current')).toBe('location');

    // Clicking the second flag opens its revert card with the deleted placeholder preview.
    flags[1].click();
    await el.updateComplete;
    const card = el.shadowRoot!.querySelector('.oom-card');
    expect(card).not.toBeNull();
    expect(card!.textContent).toContain('[placeholder]');

    // Clicking Revert emits review-revert-unmarked for that span only.
    const revertBtn = el.shadowRoot!.querySelector<HTMLButtonElement>('.oom-revert-btn')!;
    revertBtn.click();
    await el.updateComplete;
    expect(reverted).toHaveLength(1);
    expect(reverted[0].index).toBe(1);
    expect(reverted[0].edit.expected).toBe('[placeholder]');
  });

  it('revealOutOfMarkEdit highlights the target span and works on a mobile viewport (375px)', async () => {
    const origWidth = window.innerWidth;
    Object.defineProperty(window, 'innerWidth', { value: 375, configurable: true });
    try {
      const base = 'First line.\n\nSecond line.\n';
      const review = 'First LINE.\n\nSecond {++good ++}LINE.\n';
      const edits = findOutOfMarkEdits(review, base);
      expect(edits).toHaveLength(2);

      const { el } = await mount(review);
      el.outOfMarkEdits = edits;
      await el.updateComplete;

      el.revealOutOfMarkEdit(1);
      await el.updateComplete;

      const flags = el.shadowRoot!.querySelectorAll<HTMLButtonElement>('.oom-flag');
      expect(flags.length).toBe(2);
      expect(flags[1].classList.contains('active')).toBe(true);
      expect(el.shadowRoot!.querySelector('.oom-span-active')).not.toBeNull();
      expect(el.shadowRoot!.querySelector('.oom-card')).not.toBeNull();
      expect(el.shadowRoot!.querySelector('.oom-revert-btn')).not.toBeNull();
    } finally {
      Object.defineProperty(window, 'innerWidth', { value: origWidth, configurable: true });
    }
  });
});
