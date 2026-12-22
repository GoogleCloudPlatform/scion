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
 * The review editor without its UI: the Milkdown core, the suggest-mode
 * plugins (policy, tracking, paste, shortcuts) and the session. The Lit
 * element (review-editor.ts) supplies the note dialog and shows hints.
 */

import { keymap } from '@milkdown/prose/keymap';
import { Fragment } from '@milkdown/prose/model';
import type { Node, Slice } from '@milkdown/prose/model';
import { Transform } from '@milkdown/prose/transform';
import { NodeSelection, Plugin, PluginKey, TextSelection } from '@milkdown/prose/state';
import type { EditorState, Transaction } from '@milkdown/prose/state';
import type { EditorView } from '@milkdown/prose/view';

import { artifactLinkTarget } from '../../../client/artifact-preview.js';
import type { ArtifactPreviewOpenDetail, LinkTarget } from '../../../client/artifact-preview.js';
import { formatAttachmentRef } from '../../../client/artifacts.js';
import type { PathLinkTarget } from '../../../client/artifacts.js';
import { openInNewTab } from '../../../client/navigation.js';
import { isMacPlatform } from '../../../utils/platform.js';
import { autolinkAtPos, autolinkAtSelection, autolinksPlugin } from './autolinks.js';
import { createCore } from './create.js';
import type { Core } from './create.js';
import { reviewKeymap } from './keymap.js';
import { guardTransfers, pastePlugin } from './paste.js';
import { containerClass, policyPlugin, touchesEarlier } from './policy.js';
import type { HintKind } from './policy.js';
import { addComment, commentNumber, editComment, planComment, selectedComment } from './review.js';
import type { RenderContext } from './safe-render.js';
import { COMMENT, CRITIC_MARK_NAMES } from './schema.js';
import { ReviewSession } from './session.js';
import { SKIP_TRACK, reconcileComposition, snapshotComposition, trackPlugin } from './track.js';
import type { CompositionSnapshot } from './track.js';
import type { OutOfMarkEdit } from '../../../utils/critic-unmarked.js';
import { SET_UNMARKED_META, unmarkedPlugin, unmarkedRanges } from './unmarked.js';

/** What the note dialog is asked to show. */
export interface NoteRequest {
  /** Existing note when editing, '' for a new comment. */
  note: string;
  /** The comment's number when editing, 0 for a new one. */
  number: number;
  /** Selected text for a new comment that highlights it, or '' . */
  quote: string;
  /** Text describing where a comment without highlight goes. */
  context: string;
}

/** The note dialog's answer: a note, or null when cancelled. */
export type AskNote = (req: NoteRequest) => Promise<string | null>;

/** Resolved followable link target in the review editor (explicit mark or auto-link). */
export type ReviewLinkTarget =
  | { kind: 'external'; href: string }
  | { kind: 'file'; href: string }
  | { kind: 'attachment'; id: string; href: string }
  | { kind: 'path'; containerPath: string; location: PathLinkTarget; name: string; href: string };

/** A followable link the cursor is currently inside (ptone/scion#6874). */
export interface ActiveLink {
  /** The link DOM element to anchor the link card to. */
  anchor: Element;
  /** The resolved link target (external, file, attachment, or container path). */
  target: ReviewLinkTarget;
}

export interface ControllerOptions {
  root: HTMLElement;
  render: () => RenderContext;
  askNote: AskNote;
  onHint: (hint: HintKind) => void;
  /** Called after each change of the document by the reviewer. */
  onChange: () => void;
  /** Called when the active followable link at the cursor changes (ptone/scion#6874). */
  onLinkChange?: ((link: ActiveLink | null) => void) | undefined;
  /** Called when the reviewer opens an attachment or container-path link. */
  onOpenPreview?: ((detail: ArtifactPreviewOpenDetail) => void) | undefined;
}

/** A heading's fragment id, as GitHub writes it: lower case, punctuation dropped, spaces as hyphens. */
export function headingSlug(text: string): string {
  return text
    .trim()
    .toLowerCase()
    .replace(/[^\p{L}\p{N}\s_-]/gu, '')
    .replace(/\s/g, '-');
}

/** The link or auto-link element of the editor an event's target is in (a text node's parent counts). */
function linkElementAt(view: EditorView, target: EventTarget | null): Element | null {
  const el =
    target instanceof Element ? target : target instanceof Text ? target.parentElement : null;
  const match = el?.closest('a, [data-autolink-kind]') ?? null;
  return match && view.dom.contains(match) ? match : null;
}

/** The parts of a mouse event the link gestures read. */
type Gesture = Pick<MouseEvent, 'type' | 'button' | 'metaKey' | 'ctrlKey'>;

/**
 * Whether a click follows a link (ptone/scion#6848): a click of the main
 * button with Mod (Meta on macOS, Ctrl elsewhere), or a middle click.
 */
export function followsLink(e: Gesture, mac: boolean): boolean {
  const mod = mac ? e.metaKey : e.ctrlKey;
  return (e.type === 'click' && e.button === 0 && mod) || (e.type === 'auxclick' && e.button === 1);
}

/** Whether a press is a Mod press of the main button. */
export function isModPress(e: Gesture, mac: boolean): boolean {
  return e.button === 0 && (mac ? e.metaKey : e.ctrlKey);
}

/**
 * Whether a press on a link is held back: a Mod press of the main button
 * (no caret move, no added selection range) or a middle press (no paste of
 * the PRIMARY selection where the middle button pastes, as on Linux).
 */
export function holdsLinkPress(e: Gesture, mac: boolean): boolean {
  return e.button === 1 || isModPress(e, mac);
}

function toReviewLinkTarget(target: LinkTarget): ReviewLinkTarget | null {
  if (target.kind === 'external' || target.kind === 'file') return target;
  if (target.kind === 'attachment') {
    return { kind: 'attachment', id: target.id, href: formatAttachmentRef(target.id) };
  }
  return null;
}

/**
 * Where the link mark or auto-link decoration at a DOM element points,
 * read from the document rather than the DOM.
 */
export function linkMarkTarget(
  view: EditorView,
  a: Element,
  rc: RenderContext
): LinkTarget | ReviewLinkTarget | null {
  let pos: number;
  try {
    pos = view.posAtDOM(a, 0);
  } catch {
    return null;
  }
  const link = view.state.doc.nodeAt(pos)?.marks.find((m) => m.type.name === 'link');
  if (link) return artifactLinkTarget(String(link.attrs.href ?? ''), rc);
  const auto = autolinkAtPos(view.state.doc, pos, rc);
  return auto ? auto.target : null;
}

/** Moves the cursor to the heading whose fragment id is id; false if none. */
export function scrollToHeading(view: EditorView, id: string): boolean {
  let want: string;
  try {
    want = decodeURIComponent(id).toLowerCase();
  } catch {
    return false;
  }
  let at = -1;
  view.state.doc.descendants((n, pos) => {
    if (at >= 0) return false;
    if (n.type.name === 'heading' && headingSlug(n.textContent) === want) at = pos + 1;
    return n.isBlock && !n.isTextblock;
  });
  if (at < 0) return false;
  view.dispatch(
    view.state.tr.setSelection(TextSelection.create(view.state.doc, at)).scrollIntoView()
  );
  view.focus();
  return true;
}

/**
 * Follows a resolved link target (ptone/scion#6848, ptone/scion#6874):
 * external and file targets open in a new tab with noopener,noreferrer;
 * attachment and container-path targets invoke onOpenPreview;
 * a fragment target scrolls to its heading; anything else does nothing.
 */
export function openLinkTarget(
  view: EditorView,
  target: LinkTarget | ReviewLinkTarget | null,
  onOpenPreview?: (detail: ArtifactPreviewOpenDetail) => void
): boolean {
  if (target?.kind === 'external' || target?.kind === 'file') {
    openInNewTab(target.href, 'noopener,noreferrer');
    return true;
  }
  if (target?.kind === 'attachment') {
    onOpenPreview?.({ kind: 'attachment', id: target.id });
    return true;
  }
  if (target?.kind === 'path') {
    onOpenPreview?.({
      kind: 'path',
      containerPath: target.containerPath,
      location: target.location,
      name: target.name,
    });
    return true;
  }
  if (target?.kind === 'fragment') return scrollToHeading(view, target.id);
  return false;
}

function linkMarkHref(node: Node | null | undefined): string | null {
  const mark = node?.marks.find((m) => m.type.name === 'link');
  return mark ? String(mark.attrs.href ?? '') : null;
}

/**
 * The raw href and a document position/side inside the link mark at the
 * current text selection, or null when the selection is not inside a single
 * link mark.
 */
function linkMarkAtSelection(
  state: EditorState
): { href: string; pos: number; side: -1 | 1 } | null {
  const sel = state.selection;
  if (!(sel instanceof TextSelection)) return null;
  if (sel.empty) {
    const before = linkMarkHref(sel.$from.nodeBefore);
    if (before !== null) return { href: before, pos: sel.from, side: -1 };
    const after = linkMarkHref(sel.$from.nodeAfter);
    if (after !== null) return { href: after, pos: sel.from, side: 1 };
    return null;
  }
  // A range selection counts as inside a link only when every inline node it
  // covers carries the same link mark.
  let href: string | null = null;
  let valid = true;
  state.doc.nodesBetween(sel.from, sel.to, (node) => {
    if (!valid) return false;
    if (!node.isInline) return true;
    const h = linkMarkHref(node);
    if (h === null) {
      valid = false;
      return false;
    }
    if (href === null) href = h;
    else if (href !== h) {
      valid = false;
      return false;
    }
    return false;
  });
  return valid && href !== null ? { href, pos: sel.from, side: 1 } : null;
}

function linkAnchorAt(view: EditorView, pos: number, side: -1 | 1): Element | null {
  let dom: { node: globalThis.Node; offset: number };
  try {
    dom = view.domAtPos(pos, side);
  } catch {
    return null;
  }
  const direct = linkElementAt(view, dom.node);
  if (direct) return direct;
  if (dom.node instanceof Element) {
    const idx = side < 0 ? dom.offset - 1 : dom.offset;
    return linkElementAt(view, dom.node.childNodes[idx] ?? null);
  }
  return null;
}

/**
 * The followable link at the current cursor position (ptone/scion#6874),
 * validated by artifactLinkTarget (design S3) or the auto-link recognizer,
 * or null when the cursor is not inside a followable link.
 */
export function activeLinkAt(view: EditorView, rc: RenderContext): ActiveLink | null {
  const found = linkMarkAtSelection(view.state);
  if (found) {
    const target = toReviewLinkTarget(artifactLinkTarget(found.href, rc));
    if (!target) return null;
    const anchor = linkAnchorAt(view, found.pos, found.side);
    if (!anchor) return null;
    return { anchor, target };
  }
  const auto = autolinkAtSelection(view.state, rc);
  if (!auto) return null;
  const anchor = linkAnchorAt(view, auto.from, 1);
  if (!anchor) return null;
  return { anchor, target: auto.target };
}

export class ReviewController {
  private core!: Core;
  private session!: ReviewSession;
  private loading = false;
  private readonly uiKey = new PluginKey<unknown>('criticUi');
  private composing: CompositionSnapshot | null = null;
  private ended: CompositionSnapshot | null = null;
  /** Whether the document had changed since load when each snapshot was taken. */
  private dirtyAt = new WeakMap<CompositionSnapshot, boolean>();
  private endedTimer: ReturnType<typeof setTimeout> | null = null;
  private unguard: () => void = () => {};
  /** A note dialog of editNote is open. */
  private noteOpen = false;

  private constructor(private readonly opts: ControllerOptions) {}

  static async create(opts: ControllerOptions): Promise<ReviewController> {
    const c = new ReviewController(opts);
    await c.init();
    return c;
  }

  get view(): EditorView {
    return this.core.view;
  }

  private async init(): Promise<void> {
    const opts = this.opts;
    const onRefuse = (hint: HintKind): void => opts.onHint(hint);
    const unitCheck = (doc: Node, first: number, last: number): HintKind | null =>
      this.session.unitCheck(doc, first, last);
    const keys = reviewKeymap(onRefuse);
    let parse: (md: string) => Node = () => {
      throw new Error('editor not ready');
    };
    this.core = await createCore({
      root: opts.root,
      render: opts.render,
      plugins: () => [
        pastePlugin((md) => parse(md), onRefuse),
        policyPlugin(onRefuse, unitCheck, (block) => this.session.earlierHint(block)),
        trackPlugin(),
        unmarkedPlugin(),
        autolinksPlugin(opts.render),
        this.uiPlugin(),
        keymap({
          ...keys,
          'Mod-Alt-m': () => {
            void this.comment();
            return true;
          },
          'Ctrl-Alt-m': () => {
            void this.comment();
            return true;
          },
          Enter: (state, dispatch, view) => {
            const c = selectedComment(state);
            if (!c) return keys.Enter(state, dispatch, view);
            void this.editNote(c.pos);
            return true;
          },
        }),
      ],
    });
    parse = this.core.parse;
    this.session = new ReviewSession(this.core);
    this.unguard = guardTransfers(opts.root, () => this.core.view, this.core.parse, onRefuse);
  }

  /**
   * A click on a link in the editor (ptone/scion#6848). No click follows a
   * link natively: its default is always prevented, which leaves caret
   * placement (done on mousedown and mouseup) to ProseMirror. A Mod-click
   * (Meta on macOS, Ctrl elsewhere, ProseMirror's Mod) or a middle click
   * follows it, by the link mark at the clicked link: artifactLinkTarget
   * decides, as in the preview (design S3). A followable target opens in a
   * new tab, a fragment scrolls to its heading, anything else does nothing.
   */
  private onLinkClick(view: EditorView, event: MouseEvent): boolean {
    const a = linkElementAt(view, event.target);
    if (!a) return false;
    event.preventDefault();
    if (!followsLink(event, isMacPlatform())) return false;
    const target = linkMarkTarget(view, a, this.opts.render());
    const opened = openLinkTarget(view, target, this.opts.onOpenPreview);
    return target?.kind === 'fragment' ? opened : true;
  }

  /** The followable link at the current cursor position, or null. */
  activeLink(): ActiveLink | null {
    return activeLinkAt(this.core.view, this.opts.render());
  }

  /**
   * The followable link for a DOM element inside the editor (e.g. an <a>
   * reached with Tab), validated from the document's link mark or auto-link.
   */
  activeLinkForElement(el: EventTarget | null): ActiveLink | null {
    const view = this.core.view;
    const a = linkElementAt(view, el);
    if (!a) return null;
    const raw = linkMarkTarget(view, a, this.opts.render());
    if (!raw) return null;
    const target = raw.kind === 'path' ? raw : toReviewLinkTarget(raw);
    if (!target) return null;
    return { anchor: a, target };
  }

  /**
   * Opens the link at the current selection (Mod-Enter, ptone/scion#6874),
   * using the exact same link rule and open path as Mod-click.
   */
  openLinkAtSelection(): boolean {
    const view = this.core.view;
    this.syncSelection();
    const rc = this.opts.render();
    const found = linkMarkAtSelection(view.state);
    if (found) {
      const target = artifactLinkTarget(found.href, rc);
      return openLinkTarget(view, target, this.opts.onOpenPreview);
    }
    const auto = autolinkAtSelection(view.state, rc);
    if (auto) {
      return openLinkTarget(view, auto.target, this.opts.onOpenPreview);
    }
    return false;
  }

  /**
   * Opens the followable link for anchor (the link card's Open button,
   * ptone/scion#6874), re-reading and validating the link mark or auto-link
   * from the document and using the exact same open path as Mod-click.
   */
  openActiveLink(anchor?: Element | null): boolean {
    const view = this.core.view;
    if (anchor && view.dom.contains(anchor)) {
      const target = linkMarkTarget(view, anchor, this.opts.render());
      return openLinkTarget(view, target, this.opts.onOpenPreview);
    }
    return this.openLinkAtSelection();
  }

  private uiPlugin(): Plugin {
    return new Plugin({
      key: this.uiKey,
      props: {
        // Shortcuts act on the selection the reviewer sees, even if the
        // browser has not reported its latest move yet.
        handleKeyDown: (view, event): boolean => {
          // Enter on a comment badge reached with Tab edits that comment.
          const badge = (event.target as Element | null)?.closest?.('.critic-comment');
          if (
            event.key === 'Enter' &&
            !event.shiftKey &&
            !event.ctrlKey &&
            !event.metaKey &&
            !event.altKey &&
            badge &&
            view.dom.contains(badge)
          ) {
            const pos = this.badgePos(badge);
            if (pos !== null) {
              event.preventDefault();
              void this.editNote(pos);
              return true;
            }
          }
          // Mod-Enter on a link (focused <a> or cursor inside a link) opens it
          // by the same rule and open path as Mod-click (ptone/scion#6874).
          const mod = isMacPlatform() ? event.metaKey : event.ctrlKey;
          if (event.key === 'Enter' && mod && !event.shiftKey && !event.altKey) {
            const a = linkElementAt(view, event.target);
            if (a ? this.openActiveLink(a) : this.openLinkAtSelection()) {
              event.preventDefault();
              return true;
            }
          }
          if (!view.composing && event.keyCode !== 229) this.syncSelection();
          // Comment by the key's position (KeyM), so layouts where
          // Ctrl+Alt (AltGr) + M types a character still comment.
          if ((event.ctrlKey || event.metaKey) && event.altKey && event.code === 'KeyM') {
            event.preventDefault();
            void this.comment();
            return true;
          }
          return false;
        },
        // A copy puts the editor's own Markdown of the selection on the
        // clipboard (marks of the review left out), so a paste, which reads
        // text as Markdown, gets back what was copied.
        clipboardTextSerializer: (slice): string => this.sliceMarkdown(slice),
        handleDoubleClickOn: (_view, pos, node): boolean => {
          if (node.type.name !== COMMENT) return false;
          void this.editNote(pos);
          return true;
        },
        // A single click on a comment badge edits it (ptone/scion#6850,
        // design 4.5): the reviewer's own comment opens the note dialog, an
        // earlier one stays read-only and says why (editNote). A click in
        // highlighted text places the caret as on any text.
        handleClickOn: (_view, _pos, node, nodePos, event, direct): boolean => {
          if (!direct || node.type.name !== COMMENT) return false;
          const modified = event.metaKey || event.ctrlKey || event.shiftKey || event.altKey;
          if (event.button !== 0 || modified) return false;
          void this.editNote(nodePos);
          return true;
        },
        handleDOMEvents: {
          // Links are followed by click events only (ptone/scion#6848): a
          // Mod-click (Cmd on macOS, Ctrl elsewhere) or a middle click.
          click: (view, event): boolean => this.onLinkClick(view, event),
          auxclick: (view, event): boolean => this.onLinkClick(view, event),
          // A Mod press on a link neither moves the caret nor (Firefox, Ctrl)
          // adds a selection range, and a middle press pastes nothing: the
          // click or auxclick that follows opens the link.
          mousedown: (view, event): boolean => {
            if (!holdsLinkPress(event, isMacPlatform())) return false;
            if (!linkElementAt(view, event.target)) return false;
            event.preventDefault();
            return true;
          },
          compositionstart: (): boolean => {
            this.beginComposition();
            return false;
          },
          compositionend: (): boolean => {
            this.endComposition();
            return false;
          },
        },
      },
      // A composition whose start the editor did not see (focus entering
      // mid-composition, some mobile keyboards) is snapshotted from the
      // state before its first transaction.
      filterTransaction: (tr, state): boolean => {
        if (
          tr.getMeta('composition') !== undefined &&
          !tr.getMeta(SKIP_TRACK) &&
          !this.composing &&
          !this.ended
        ) {
          this.composing = this.snapshot(state);
        }
        return true;
      },
      state: {
        init: (): unknown => undefined,
        // The id of the latest composition transaction, for endComposition.
        apply: (tr, value): unknown => tr.getMeta('composition') ?? value,
      },
      view: () => ({
        update: (view, prev): void => {
          if (this.loading) return;
          if (!view.state.selection.eq(prev.selection) || !view.state.doc.eq(prev.doc)) {
            this.opts.onLinkChange?.(activeLinkAt(view, this.opts.render()));
          }
          if (view.state.doc.eq(prev.doc)) return;
          this.session.markDirty();
          // Text being composed is not tracked until the composition
          // settles; the settle step's own change is reported then.
          if (view.composing || this.composing || this.ended) return;
          this.opts.onChange();
        },
      }),
    });
  }

  /** The document position of a comment badge element, or null. */
  private badgePos(el: Element): number | null {
    const view = this.core.view;
    let pos: number;
    try {
      pos = view.posAtDOM(el, 0);
    } catch {
      return null;
    }
    for (const p of [pos, pos - 1]) {
      if (p >= 0 && view.state.doc.nodeAt(p)?.type.name === COMMENT) return p;
    }
    return null;
  }

  /** The Markdown of a slice, without review marks or comments. */
  sliceMarkdown(slice: Slice): string {
    const schema = this.core.view.state.schema;
    let content = slice.content;
    let inline = true;
    content.forEach((n) => {
      if (!n.isInline) inline = false;
    });
    if (inline) content = Fragment.from(schema.nodes.paragraph.create(null, content));
    const doc = schema.topNodeType.createAndFill(null, content);
    if (!doc) return slice.content.textBetween(0, slice.content.size, '\n\n');
    const tr = new Transform(doc);
    for (const name of CRITIC_MARK_NAMES) tr.removeMark(0, tr.doc.content.size, schema.marks[name]);
    const comments: number[] = [];
    tr.doc.descendants((n, pos) => {
      if (n.type.name === COMMENT) comments.push(pos);
      return true;
    });
    for (const pos of comments.reverse()) tr.delete(pos, pos + 1);
    return this.core.serialize(tr.doc).replace(/\n+$/, '');
  }

  /**
   * Snapshots the document as a composition starts. A composition that
   * ended but is not settled yet (its settle step is deferred one tick) is
   * settled first, so back-to-back compositions (Korean syllables, some
   * Android keyboards) each get their own snapshot.
   */
  beginComposition(): void {
    this.settleComposition();
    // Still composing in the view (settle kept the older snapshot): that
    // snapshot covers this composition too.
    this.composing ??= this.snapshot(this.core.view.state);
  }

  /**
   * At compositionend: takes the snapshot now and settles it one tick
   * later, after ProseMirror has applied the composition's last change.
   */
  endComposition(): void {
    const snap = this.composing;
    this.composing = null;
    if (!snap) return;
    this.settleComposition();
    this.ended = snap;
    this.endedTimer = setTimeout(() => {
      this.endedTimer = null;
      this.settleComposition();
    }, 0);
  }

  /**
   * Records the ended composition as an insertion, or restores the
   * document from before it (with a hint) when it cannot be recorded.
   * Never runs while a composition is in progress.
   */
  settleComposition(): void {
    if (this.endedTimer) clearTimeout(this.endedTimer);
    this.endedTimer = null;
    const snap = this.ended;
    this.ended = null;
    if (!snap) return;
    const view = this.core.view;
    if (view.composing) {
      // A new composition is running in the same block: keep the oldest
      // snapshot, so its end settles both.
      this.composing = snap;
      return;
    }
    const docBefore = view.state.doc;
    const id: unknown = this.uiKey.getState(view.state);
    const refused = reconcileComposition(view, snap, id, (doc, pos, from, to, before) => {
      // Composed text in a list item or a table cell is tracked like
      // any other inline edit; code takes no suggestions.
      if (containerClass(view.state.doc.resolve(pos + 1)) === 'code') return 'code';
      // The same hint as for typing/replacing at that place.
      if (touchesEarlier(before, from, to))
        return this.session.earlierHint(before.resolve(from).index(0));
      const i = doc.resolve(pos).index(0);
      return this.session.unitCheck(doc, i, i);
    });
    if (refused) this.opts.onHint(refused as HintKind);
    if (view.state.doc.eq(snap.doc)) {
      // The document has the content it had before the composition (it
      // changed nothing, or it was restored): it is as edited as it was
      // then. Compared by content, since a restore builds a new document.
      this.session.setDirty(this.dirtyAt.get(snap) ?? true);
      if (view.state.doc === docBefore) this.opts.onChange();
    }
  }

  /** A composition snapshot, remembering whether the document was edited then. */
  private snapshot(state: EditorState): CompositionSnapshot {
    const snap = snapshotComposition(state);
    this.dirtyAt.set(snap, this.session.isDirty);
    return snap;
  }

  /**
   * Opens md; false when it cannot be shown in this editor. When base is
   * provided (the unmodified base version text), marks absent from base are
   * restored as this reviewer's own (editable); when omitted, every mark of
   * the opened text is earlier (read-only). A composition still pending from
   * the previous text is dropped.
   */
  load(md: string, base?: string): boolean {
    if (this.endedTimer) clearTimeout(this.endedTimer);
    this.endedTimer = null;
    this.composing = null;
    this.ended = null;
    this.loading = true;
    try {
      const ok = this.session.load(md, base);
      this.opts.onLinkChange?.(null);
      return ok;
    } finally {
      this.loading = false;
    }
  }

  /** Whether the last load(md, base) failed closed due to unmarked edits against a marked base. */
  get baseFailClosed(): boolean {
    return this.session.baseFailClosed;
  }

  /**
   * The current text, serializing only after an edit; null when it cannot
   * be written faithfully (every unit written must read back as the
   * document and keep every earlier mark, design 4.6 item 3 and E5). A
   * composition that has ended but whose settle step is still pending is
   * settled first, so Save or a switch to Source right after it keeps the
   * composed text as a suggestion; while a composition runs, the text
   * cannot be written (null).
   */
  flush(): string | null {
    if (this.ended && !this.core.view.composing) this.settleComposition();
    return this.session.save();
  }

  /** Whether a mark or comment made in this editor since the last load is in the document. */
  hasOwnMarks(): boolean {
    return this.session.hasOwnMarks();
  }

  /** Top-level blocks that are read-only and saved from their source. */
  readOnlyBlocks(): number[] {
    return this.session.readOnlyBlocks();
  }

  get dirty(): boolean {
    return this.session.isDirty;
  }

  /** Whether the opened text gets the whole-text check on every edit (design E7). */
  get isHazardous(): boolean {
    return this.session.isHazardous;
  }

  /** Whether an input method composition is running in the view. */
  get isComposing(): boolean {
    return this.core.view.composing || this.composing !== null;
  }

  /** Updates the out-of-mark edit decorations in the editor (ptone/scion#7506). */
  setOutOfMarkEdits(edits: readonly OutOfMarkEdit[], source: string, activeIndex: number): void {
    const view = this.core.view;
    const tr = view.state.tr
      .setMeta(SKIP_TRACK, true)
      .setMeta(SET_UNMARKED_META, { edits, source, activeIndex });
    view.dispatch(tr);
  }

  /**
   * Moves selection to and scrolls the i-th out-of-mark edit into view
   * (respecting ProseMirror's scrollMargin for the pinned review toolbar).
   */
  revealOutOfMarkEdit(index: number): boolean {
    const view = this.core.view;
    const ranges = unmarkedRanges(view.state);
    const range = ranges[index];
    if (!range) return false;
    const size = view.state.doc.content.size;
    const from = Math.max(0, Math.min(range.from, size));
    const to = Math.max(from, Math.min(range.to, size));
    try {
      const sel = TextSelection.create(view.state.doc, from, to);
      view.dispatch(view.state.tr.setSelection(sel).scrollIntoView().setMeta(SKIP_TRACK, true));
    } catch {
      const sel = TextSelection.near(view.state.doc.resolve(from));
      view.dispatch(view.state.tr.setSelection(sel).scrollIntoView().setMeta(SKIP_TRACK, true));
    }
    return true;
  }

  /**
   * Takes the browser's selection into the editor state when it moved
   * without the editor seeing it yet (a shortcut pressed right after a
   * caret move, before the browser reported the selection change).
   */
  private syncSelection(): void {
    const view = this.core.view;
    const root = view.root as Document | (ShadowRoot & { getSelection?: () => Selection | null });
    const sel = root.getSelection?.() ?? document.getSelection();
    if (!sel?.anchorNode || !sel.focusNode) return;
    if (!view.dom.contains(sel.anchorNode) || !view.dom.contains(sel.focusNode)) return;
    let anchor: number;
    let head: number;
    try {
      anchor = view.posAtDOM(sel.anchorNode, sel.anchorOffset);
      head = view.posAtDOM(sel.focusNode, sel.focusOffset);
    } catch {
      return;
    }
    const cur = view.state.selection;
    if (cur.anchor === anchor && cur.head === head) return;
    if (cur instanceof NodeSelection && sel.isCollapsed) return;
    try {
      view.dispatch(view.state.tr.setSelection(TextSelection.create(view.state.doc, anchor, head)));
    } catch {
      // Not a text position; keep the editor's own selection.
    }
  }

  /** Comment on the selection (toolbar button and shortcut). */
  async comment(): Promise<void> {
    const view = this.core.view;
    this.syncSelection();
    const plan = planComment(view.state);
    if ('refuse' in plan) {
      this.opts.onHint(plan.refuse);
      return;
    }
    const context = plan.highlight ? '' : this.commentContext(plan.at);
    const docBefore = view.state.doc;
    const note = await this.opts.askNote({ note: '', number: 0, quote: plan.quote, context });
    view.focus();
    if (note === null || note.trim() === '') return;
    // The comment goes where it was planned; if the document changed while
    // the dialog was open, that place may have moved.
    if (view.state.doc !== docBefore) {
      this.opts.onHint('generic');
      return;
    }
    this.dispatchChecked(addComment(view.state, plan, note), plan.at);
  }

  /**
   * Edit the note of this session's comment at pos (a click on its badge,
   * Enter, double-click; ptone/scion#6850). Comments already in the text
   * are not edited here. An empty note removes the comment and this
   * session's highlight with it (editComment), as for a new comment.
   */
  async editNote(pos: number): Promise<void> {
    const view = this.core.view;
    const node = view.state.doc.nodeAt(pos);
    if (node?.type.name !== COMMENT) return;
    if (node.attrs.mine !== true) {
      // Earlier notes are read-only in this version (design E5, S-b).
      this.opts.onHint(this.session.earlierHint(view.state.doc.resolve(pos).index(0)));
      return;
    }
    // One note dialog at a time: the second click of a double-click, or
    // Enter while the dialog is open, opens no other (ptone/scion#6850).
    if (this.noteOpen) return;
    const docBefore = view.state.doc;
    const number = commentNumber(view.state, pos);
    let note: string | null;
    this.noteOpen = true;
    try {
      note = await this.opts.askNote({
        note: String(node.attrs.note),
        number,
        quote: '',
        context: this.commentContext(pos),
      });
    } finally {
      this.noteOpen = false;
    }
    view.focus();
    if (note === null) return;
    // The document may have changed while the dialog was open: the comment
    // must still be at pos, unchanged.
    if (view.state.doc !== docBefore && view.state.doc.nodeAt(pos) !== node) {
      this.opts.onHint('generic');
      return;
    }
    const tr = editComment(view.state, pos, note);
    if (tr) this.dispatchChecked(tr, pos);
  }

  /**
   * Dispatches a comment command unless its save would change text outside
   * marks or misread the marks (the same check as for typed edits); then
   * it shows the generic hint instead.
   */
  private dispatchChecked(tr: Transaction, pos: number): void {
    const view = this.core.view;
    const i = view.state.doc.resolve(Math.min(pos, view.state.doc.content.size)).index(0);
    const refused = this.session.unitCheck(tr.doc, i, i);
    if (refused) {
      this.opts.onHint(refused);
      return;
    }
    view.dispatch(tr);
  }

  /** "After “…text.”": where a comment without highlight sits. */
  private commentContext(pos: number): string {
    const $p = this.core.view.state.doc.resolve(pos);
    const before = $p.parent.textBetween(0, $p.parentOffset, ' ', ' ').trim();
    if (!before) return '';
    const tail = before.length > 40 ? `…${before.slice(-40)}` : before;
    return `After “${tail}”`;
  }

  focus(): void {
    this.core.view.focus();
  }

  async destroy(): Promise<void> {
    if (this.endedTimer) clearTimeout(this.endedTimer);
    this.unguard();
    await this.core.destroy();
  }
}
