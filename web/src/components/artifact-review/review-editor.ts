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
 * <scion-review-editor>: the graphical view of a Markdown review.
 * It shows the rendered document
 * with its CriticMarkup marks inline; typing, deleting and replacing are
 * recorded as suggestions, and Comment adds a note. The page owns the text
 * and the save: this element reports the text with review-change and
 * returns it from flush().
 *
 * Loaded lazily by the artifact page (review-editor-loader.ts), so the
 * editor stays out of every other page's download.
 *
 * Events:
 * - review-change {text, blur}: the text after an edit (150 ms after typing
 *   pauses, and on blur); blur is true when focus leaving the editor sent it;
 * - review-hint {kind}: an edit was refused (policy.ts HintKind);
 * - review-ready: the document is shown;
 * - review-load-failed: the document cannot be shown here.
 */

import { LitElement, css, html, nothing } from 'lit';
import type { PropertyValues, TemplateResult } from 'lit';
import { customElement, property, query, state } from 'lit/decorators.js';
import { styleMap } from 'lit/directives/style-map.js';

import type { ArtifactFile } from '../../client/artifacts.js';
import type { Agent } from '../../shared/types.js';
import type { MentionMember } from '../shared/chat/mention-autocomplete.js';
import type { OutOfMarkEdit } from '../../utils/critic-unmarked.js';
import { ReviewController, followsLink } from './editor/controller.js';
import type { ActiveLink, NoteRequest } from './editor/controller.js';
import { isMacPlatform } from '../../utils/platform.js';
import type { HintKind } from './editor/policy.js';
import { commentNumber } from './editor/review.js';
import type { ReviewChangeDetail } from './review-editor-loader.js';
import { reviewEditorStyles } from './review-editor-styles.js';
import './review-note-dialog.js';
import type { ScionReviewNoteDialog } from './review-note-dialog.js';

/** How long review-change waits after typing pauses. */
export const REVIEW_CHANGE_DELAY_MS = 150;

interface CardState {
  anchor: Element;
  title: string;
  note: string;
  /** How the comment can be edited, or why it cannot (ptone/scion#6850). */
  hint: string;
}

interface LinkCardState {
  anchor: Element;
  href: string;
}

/** Space kept between the pinned toolbar and a caret scrolled into view. */
const SCROLL_GAP_PX = 8;
/** ProseMirror's default scroll margin, kept on every other side. */
const PM_SCROLL_MARGIN_PX = 5;
/** The card's hint on the reviewer's own comment (design 4.5, ptone/scion#6850). */
export const OWN_COMMENT_HINT = 'Click or press Enter to edit';
/** The card's hint on an earlier comment (design 4.4, E5 S-b). */
export const EARLIER_COMMENT_HINT = 'Earlier comment: read-only';

@customElement('scion-review-editor')
export class ScionReviewEditor extends LitElement {
  /** The review text to open (Markdown with CriticMarkup, LF line ends). */
  @property({ type: String }) content = '';
  /**
   * The unmodified base version text (LF line ends). When provided, marks
   * absent from baseContent are restored as this reviewer's own (editable)
   * while marks present in baseContent stay earlier (read-only).
   */
  @property({ type: String }) baseContent?: string;
  @property({ type: String }) artifactId = '';
  /** Version whose files links and images resolve in. */
  @property({ type: Number }) seq = 0;
  @property({ type: String }) entryPath = '';
  @property({ attribute: false }) files: ArtifactFile[] = [];
  /** Home project ID; enables container file-path auto-linking when non-empty. */
  @property({ type: String }) projectId = '';
  /** Shown as the author of comments already in the text. */
  @property({ type: String }) noteAuthor = '';
  /**
   * Height in px of what is pinned over the top of the scrolled page (the
   * sticky review toolbar). The editor keeps the caret and selection
   * below it when it scrolls them into view.
   */
  @property({ attribute: false }) scrollInset = 0;
  /** Out-of-mark edits to highlight and flag in the right margin (ptone/scion#7506). */
  @property({ attribute: false }) outOfMarkEdits: OutOfMarkEdit[] = [];
  /** 0-based index of the currently focused out-of-mark edit, or -1. */
  @property({ type: Number }) activeOutOfMarkIndex = -1;
  /** Enables @mention autocomplete inside the review comment dialog. */
  @property({ type: Boolean }) mentionsEnabled = false;
  /** Readable agents available for @mention autocomplete. */
  @property({ attribute: false }) mentionAgents: Agent[] = [];
  /** Readable users available for @mention autocomplete. */
  @property({ attribute: false }) mentionMembers: MentionMember[] = [];

  @state() private card: CardState | null = null;
  @state() private linkCard: LinkCardState | null = null;
  @state() private flagTops: number[] = [];
  @state() private openOomIndex: number | null = null;

  @query('.editor-root') private root?: HTMLElement;
  @query('.link-card') private linkCardEl?: HTMLElement;
  @query('.link-card-open') private linkCardOpenBtn?: HTMLButtonElement;
  @query('scion-review-note-dialog') private dialog?: ScionReviewNoteDialog;

  private controller: ReviewController | null = null;
  /** The text last loaded or flushed, to tell outside changes from echoes. */
  private known = '';
  /** The text last loaded or emitted in review-change. */
  private lastReported = '';
  private changeTimer: ReturnType<typeof setTimeout> | null = null;
  private starting: Promise<void> | null = null;
  /** Prevents focus returning after Escape from immediately re-opening the link card. */
  private suppressLinkCardOnFocus = false;

  static override styles = [
    reviewEditorStyles,
    css`
      :host {
        display: block;
      }
      /* Focus scrolled into view stays below the pinned review toolbar. */
      .editor-root [tabindex],
      .editor-root a[href] {
        scroll-margin-top: var(--review-scroll-inset, 0px);
      }
    `,
  ];

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    this.clearTimer();
    void this.controller?.destroy();
    this.controller = null;
    this.starting = null;
  }

  override firstUpdated(): void {
    this.starting = this.start();
  }

  override updated(changed: PropertyValues<this>): void {
    if (
      (changed.has('content') || changed.has('baseContent')) &&
      this.controller &&
      (this.content !== this.known || changed.has('baseContent'))
    ) {
      this.open(this.content);
    }
    if (changed.has('scrollInset')) this.applyScrollInset();
    if ((changed.has('outOfMarkEdits') || changed.has('activeOutOfMarkIndex')) && this.controller) {
      if (this.openOomIndex !== null && this.openOomIndex >= this.outOfMarkEdits.length) {
        this.openOomIndex = null;
      }
      this.syncOutOfMarkEdits();
    }
  }

  /**
   * The top scroll margin in whole px for the pinned inset: 0 when nothing
   * is pinned (a negative, NaN or infinite inset counts as nothing), so 0
   * keeps ProseMirror's and the browser's defaults.
   */
  private get insetTop(): number {
    const inset = Number.isFinite(this.scrollInset) ? Math.ceil(this.scrollInset) : 0;
    return inset > 0 ? inset + SCROLL_GAP_PX : 0;
  }

  /**
   * ProseMirror scrolls the selection into view itself and ignores CSS
   * scroll-padding, so the pinned toolbar's height goes into its scroll
   * margin and threshold: a caret under the toolbar counts as out of view.
   * The browser scrolls focus (Tab to a comment badge or a link) by CSS
   * scroll-margin instead, which reads the same number from
   * --review-scroll-inset, set on .editor-root in render().
   */
  private applyScrollInset(): void {
    if (!this.controller) return;
    const top = this.insetTop;
    this.controller.view.setProps({
      scrollMargin: {
        top: top || PM_SCROLL_MARGIN_PX,
        right: PM_SCROLL_MARGIN_PX,
        bottom: PM_SCROLL_MARGIN_PX,
        left: PM_SCROLL_MARGIN_PX,
      },
      scrollThreshold: { top, right: 0, bottom: 0, left: 0 },
    });
  }

  private async start(): Promise<void> {
    if (!this.root) return;
    try {
      this.controller = await ReviewController.create({
        root: this.root,
        render: () => ({
          id: this.artifactId,
          seq: this.seq,
          entryPath: this.entryPath,
          files: this.files,
          projectId: this.projectId,
        }),
        askNote: (req) => this.askNote(req),
        onHint: (kind) => this.emit('review-hint', { kind }),
        onChange: () => this.scheduleChange(),
        onLinkChange: (link) => this.setLinkCard(link),
        onOpenPreview: (detail) => this.emit('artifact-open-preview', detail),
      });
    } catch (err) {
      console.error('review editor: could not start', err);
      this.emit('review-load-failed', {});
      return;
    }
    if (!this.isConnected) {
      // Removed while the editor was starting (a quick toggle): nothing uses it.
      void this.controller.destroy();
      this.controller = null;
      return;
    }
    const view = this.controller.view;
    view.dom.setAttribute('role', 'textbox');
    view.dom.setAttribute('aria-multiline', 'true');
    view.dom.setAttribute('aria-label', `Review editor: ${this.entryPath.split('/').pop() ?? ''}`);
    view.dom.setAttribute('aria-describedby', 'mode-note');
    view.dom.addEventListener('blur', () => this.flushChange(true));
    view.dom.addEventListener('mouseover', this.onPointer);
    view.dom.addEventListener('focusin', this.onEditorFocusIn);
    view.dom.addEventListener('mouseleave', this.hideCard);
    view.dom.addEventListener('focusout', this.onEditorFocusOut);
    view.dom.addEventListener('click', this.onEditorClick);
    view.dom.addEventListener('keydown', this.onEditorKeyDown);
    this.applyScrollInset();
    this.open(this.content);
  }

  private open(text: string): void {
    if (!this.controller) return;
    this.clearTimer();
    this.known = text;
    this.lastReported = text;
    if (this.controller.load(text, this.baseContent)) {
      this.syncOutOfMarkEdits();
      this.emit('review-ready', {});
      if (this.controller.baseFailClosed) {
        this.emit('review-hint', { kind: 'unmarked-source' });
      }
    } else {
      this.emit('review-load-failed', {});
    }
  }

  /** Resolves once the editor has opened its document (or failed to). */
  get ready(): Promise<void> {
    return this.starting ?? Promise.resolve();
  }

  /** Whether the reviewer has made a suggestion or comment here since the text was opened. */
  hasOwnMarks(): boolean {
    return this.controller?.hasOwnMarks() ?? false;
  }

  /** Whether an input method composition is still running (flush() gives null until it ends). */
  isComposing(): boolean {
    return this.controller?.isComposing ?? false;
  }

  /** The current text; serializes only after an edit. Null if it cannot be written. */
  flush(): string | null {
    if (!this.controller) return this.content;
    this.clearTimer();
    const text = this.controller.flush();
    if (text !== null) this.known = text;
    return text;
  }

  /** Comment on the selection (toolbar button). */
  async comment(): Promise<void> {
    await this.controller?.comment();
  }

  /** Moves keyboard focus into the document. */
  focusEditor(): void {
    this.controller?.focus();
  }

  /**
   * Scrolls the i-th out-of-mark edit into view, highlights it, and opens its
   * per-flag revert popover (ptone/scion#7506).
   */
  revealOutOfMarkEdit(index: number): void {
    if (index < 0 || index >= this.outOfMarkEdits.length) return;
    this.activeOutOfMarkIndex = index;
    this.openOomIndex = index;
    if (this.controller) {
      this.syncOutOfMarkEdits();
      this.controller.revealOutOfMarkEdit(index);
    }
  }

  private syncOutOfMarkEdits(): void {
    if (!this.controller) return;
    const source = this.known || this.content;
    this.controller.setOutOfMarkEdits(this.outOfMarkEdits, source, this.activeOutOfMarkIndex);
    this.measureFlagTops();
  }

  private measureFlagTops(): void {
    const count = this.outOfMarkEdits.length;
    if (count === 0) {
      if (this.flagTops.length > 0) this.flagTops = [];
      return;
    }
    const rootRect = this.root?.getBoundingClientRect();
    const tops: number[] = [];
    let prevBottom = -Infinity;
    for (let i = 0; i < count; i++) {
      const marker = this.root?.querySelector(`[data-oom-index="${i}"]`) as HTMLElement | null;
      let y = i * 32 + 12;
      if (marker && rootRect && rootRect.height > 0) {
        const r = marker.getBoundingClientRect();
        if (r.height > 0 || r.top > 0) {
          y = Math.max(4, Math.round(r.top - rootRect.top));
        }
      }
      if (y < prevBottom + 4) y = prevBottom + 4;
      tops.push(y);
      prevBottom = y + 28;
    }
    this.flagTops = tops;
  }

  private onFlagClick(index: number): void {
    this.openOomIndex = this.openOomIndex === index ? null : index;
    this.emit('review-select-unmarked', { index });
    if (this.openOomIndex !== null) {
      this.controller?.revealOutOfMarkEdit(index);
    }
  }

  private onRevertFlag(index: number): void {
    const edit = this.outOfMarkEdits[index];
    if (!edit) return;
    this.openOomIndex = null;
    this.emit('review-revert-unmarked', { edit, index });
  }

  private oomSummary(edit: OutOfMarkEdit): { title: string; detail: string } {
    const clip = (s: string): string => {
      const oneLine = s.replace(/\n/g, '↵');
      return oneLine.length > 48 ? `${oneLine.slice(0, 47)}…` : oneLine;
    };
    if (edit.kind === 'deleted') {
      return {
        title: `Deleted text outside marks (line ${edit.line})`,
        detail: `Removed: "${clip(edit.expected)}"`,
      };
    }
    if (edit.kind === 'inserted') {
      return {
        title: `Added text outside marks (line ${edit.line})`,
        detail: `Added: "${clip(edit.actual)}"`,
      };
    }
    return {
      title: `Changed text outside marks (line ${edit.line})`,
      detail: `"${clip(edit.expected)}" → "${clip(edit.actual)}"`,
    };
  }

  private emit(name: string, detail: object): void {
    this.dispatchEvent(new CustomEvent(name, { detail, bubbles: true, composed: true }));
  }

  private clearTimer(): void {
    if (this.changeTimer) clearTimeout(this.changeTimer);
    this.changeTimer = null;
  }

  private scheduleChange(): void {
    this.clearTimer();
    this.changeTimer = setTimeout(() => this.flushChange(), REVIEW_CHANGE_DELAY_MS);
  }

  /** Sends review-change; blur says focus leaving the editor sent it. */
  private flushChange(blur = false): void {
    if (!this.controller?.dirty) return;
    const text = this.flush();
    if (text === null || text === this.lastReported) return;
    this.lastReported = text;
    const detail: ReviewChangeDetail = { text, blur };
    this.emit('review-change', detail);
  }

  private askNote(req: NoteRequest): Promise<string | null> {
    this.card = null;
    this.linkCard = null;
    return this.dialog ? this.dialog.ask(req) : Promise.resolve(null);
  }

  private setLinkCard(link: ActiveLink | null): void {
    if (!link) {
      if (this.linkCard) this.linkCard = null;
      return;
    }
    if (this.linkCard?.anchor === link.anchor && this.linkCard.href === link.target.href) return;
    this.linkCard = { anchor: link.anchor, href: link.target.href };
  }

  private syncLinkCard(target?: EventTarget | null): void {
    if (!this.controller) return;
    const elLink = target ? this.controller.activeLinkForElement(target) : null;
    this.setLinkCard(elLink ?? this.controller.activeLink());
  }

  private onEditorClick = (e: Event): void => {
    if (e instanceof MouseEvent && followsLink(e, isMacPlatform())) return;
    this.syncLinkCard(e.target);
  };

  private onEditorFocusIn = (e: Event): void => {
    this.onPointer(e);
    if (this.suppressLinkCardOnFocus) return;
    this.syncLinkCard(e.target);
  };

  private onEditorFocusOut = (e: FocusEvent): void => {
    this.hideCard();
    const next = e.relatedTarget as Node | null;
    if (next && (this.linkCardEl?.contains(next) || this.controller?.view.dom.contains(next))) {
      return;
    }
    this.linkCard = null;
  };

  /**
   * Keyboard reachability for the link card (ptone/scion#6874): while the
   * link card is visible and ProseMirror did not claim the key (tables and
   * lists handle Tab first), unmodified Tab moves focus directly to the
   * Open button and Escape dismisses the card.
   */
  private onEditorKeyDown = (e: KeyboardEvent): void => {
    if (e.defaultPrevented || !this.linkCard) return;
    if (e.key === 'Tab' && !e.shiftKey && !e.ctrlKey && !e.metaKey && !e.altKey) {
      const btn = this.linkCardOpenBtn;
      if (btn) {
        e.preventDefault();
        btn.focus();
      }
      return;
    }
    if (e.key === 'Escape' && !e.shiftKey && !e.ctrlKey && !e.metaKey && !e.altKey) {
      e.preventDefault();
      this.linkCard = null;
    }
  };

  private onLinkCardMouseDown = (e: MouseEvent): void => {
    // Keep focus and selection in the editor on mouse press so browsers that
    // do not focus <button> on click (Safari/Firefox on macOS) do not blur the
    // editor with relatedTarget === null and unmount the card before click fires.
    e.preventDefault();
  };

  private onOpenLink = (): void => {
    if (!this.controller || !this.linkCard) return;
    this.controller.openActiveLink(this.linkCard.anchor);
  };

  private onLinkCardKeyDown = (e: KeyboardEvent): void => {
    if (e.key === 'Escape' && !e.shiftKey && !e.ctrlKey && !e.metaKey && !e.altKey) {
      e.preventDefault();
      this.linkCard = null;
      this.suppressLinkCardOnFocus = true;
      try {
        this.focusEditor();
      } finally {
        this.suppressLinkCardOnFocus = false;
      }
      return;
    }
    if (e.key === 'Tab' && e.shiftKey && !e.ctrlKey && !e.metaKey && !e.altKey) {
      e.preventDefault();
      this.focusEditor();
    }
  };

  private onLinkCardFocusOut = (e: FocusEvent): void => {
    const next = e.relatedTarget as Node | null;
    if (next && (this.linkCardEl?.contains(next) || this.controller?.view.dom.contains(next))) {
      return;
    }
    this.linkCard = null;
  };

  /** Shows the comment card for a comment badge under the pointer or focus. */
  private onPointer = (e: Event): void => {
    const el = (e.target as Element | null)?.closest?.('.critic-comment');
    if (!el || !this.controller) {
      // The card shows only while a comment badge is hovered or focused.
      if (this.card) this.card = null;
      return;
    }
    if (this.card?.anchor === el) return;
    const view = this.controller.view;
    let pos: number;
    try {
      pos = view.posAtDOM(el, 0);
    } catch {
      return;
    }
    const node = view.state.doc.nodeAt(pos);
    if (node?.type.name !== 'critic_comment') return;
    const number = commentNumber(view.state, pos);
    const who = node.attrs.mine ? 'You' : this.noteAuthor;
    this.card = {
      anchor: el,
      title: who ? `Comment ${number} · ${who}` : `Comment ${number}`,
      note: String(node.attrs.note),
      hint: node.attrs.mine === true ? OWN_COMMENT_HINT : EARLIER_COMMENT_HINT,
    };
  };

  private hideCard = (): void => {
    this.card = null;
  };

  override render(): TemplateResult {
    const hasOom = this.outOfMarkEdits.length > 0;
    const openEdit =
      this.openOomIndex !== null ? (this.outOfMarkEdits[this.openOomIndex] ?? null) : null;
    const openFlagAnchor =
      this.openOomIndex !== null
        ? this.renderRoot.querySelector(`.oom-flag[data-flag-index="${this.openOomIndex}"]`)
        : null;
    const openSummary = openEdit ? this.oomSummary(openEdit) : null;
    return html`
      <span id="mode-note" class="visually-hidden"
        >Suggest mode: your edits are recorded as suggestions.</span
      >
      <div class="editor-shell ${hasOom ? 'has-oom' : ''}">
        <div
          class="editor-root"
          style=${styleMap({ '--review-scroll-inset': `${this.insetTop}px` })}
        ></div>
        ${hasOom
          ? html`<div class="oom-margin" role="region" aria-label="Out-of-mark edit flags">
              ${this.outOfMarkEdits.map((edit, idx) => {
                const top = this.flagTops[idx] ?? idx * 32 + 12;
                const active = idx === this.activeOutOfMarkIndex;
                return html`<button
                  type="button"
                  class="oom-flag ${active ? 'active' : ''}"
                  data-flag-index=${idx}
                  style=${styleMap({ top: `${top}px` })}
                  aria-label=${`Out-of-mark edit ${idx + 1} of ${this.outOfMarkEdits.length} on line ${edit.line}`}
                  aria-current=${active ? 'location' : nothing}
                  @click=${(): void => this.onFlagClick(idx)}
                >
                  <sl-icon name="flag-fill" aria-hidden="true"></sl-icon>
                </button>`;
              })}
            </div>`
          : nothing}
      </div>
      ${openEdit && openSummary
        ? html`<sl-popup
            class="oom-popup"
            active
            placement="left-start"
            distance="6"
            flip
            shift
            .anchor=${openFlagAnchor ?? undefined}
          >
            <div class="oom-card" role="dialog" aria-label="Out-of-mark edit">
              <div class="oom-card-title">
                <sl-icon name="flag-fill" aria-hidden="true"></sl-icon>
                ${openSummary.title}
              </div>
              <div class="oom-card-detail">${openSummary.detail}</div>
              <div class="oom-card-actions">
                <button
                  type="button"
                  class="oom-revert-btn"
                  @click=${(): void => this.onRevertFlag(this.openOomIndex!)}
                >
                  <sl-icon name="arrow-counterclockwise" aria-hidden="true"></sl-icon>
                  Revert
                </button>
              </div>
            </div>
          </sl-popup>`
        : nothing}
      ${this.card
        ? html`<sl-popup
            class="comment-popup"
            active
            placement="bottom-start"
            distance="6"
            .anchor=${this.card.anchor}
            role="tooltip"
          >
            <div class="card">
              <div class="card-title">
                <sl-icon name="chat-text" aria-hidden="true"></sl-icon>${this.card.title}
              </div>
              <div class="card-note">${this.card.note}</div>
              <div class="card-hint">${this.card.hint}</div>
            </div>
          </sl-popup>`
        : nothing}
      ${this.linkCard
        ? html`<sl-popup
            class="link-popup"
            active
            placement="bottom-start"
            distance="6"
            flip
            shift
            .anchor=${this.linkCard.anchor}
          >
            <div
              class="link-card"
              role="group"
              aria-label="Link"
              @mousedown=${this.onLinkCardMouseDown}
              @keydown=${this.onLinkCardKeyDown}
              @focusout=${this.onLinkCardFocusOut}
            >
              <span class="link-card-url">${this.linkCard.href}</span>
              <button type="button" class="link-card-open" @click=${this.onOpenLink}>
                Open
                <sl-icon name="box-arrow-up-right" aria-hidden="true"></sl-icon>
              </button>
            </div>
          </sl-popup>`
        : nothing}
      <scion-review-note-dialog
        ?mentionsEnabled=${this.mentionsEnabled}
        .agents=${this.mentionAgents}
        .members=${this.mentionMembers}
      ></scion-review-note-dialog>
    `;
  }
}

export type { HintKind };

declare global {
  interface HTMLElementTagNameMap {
    'scion-review-editor': ScionReviewEditor;
  }
}
