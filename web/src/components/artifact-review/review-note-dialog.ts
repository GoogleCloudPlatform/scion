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
 * The note dialog of the review editor: "Add comment" for a new comment,
 * "Edit comment N" for an existing one. Enter saves, Shift+Enter adds a
 * line, Esc cancels. Saving an empty note deletes the comment.
 */

import { LitElement, css, html, nothing } from 'lit';
import type { TemplateResult } from 'lit';
import { customElement, eventOptions, property, query, state } from 'lit/decorators.js';

import type { HTMLMention } from '../../client/artifacts-html.js';
import { scalarToUtf16Offset, utf16ToScalarOffset } from '../../client/artifacts-html.js';
import type { NoteRequest } from './editor/controller.js';
import type { Agent } from '../../shared/types.js';
import { DialogKeyboardController, keyboardSafeDialogStyles } from '../shared/dialog-keyboard.js';
import type {
  MentionAcceptDetail,
  MentionMember,
  ScionMentionAutocomplete,
} from '../shared/chat/mention-autocomplete.js';

let mentionAutocompletePromise: Promise<unknown> | null = null;
function loadMentionAutocomplete(): Promise<unknown> {
  if (!mentionAutocompletePromise) {
    mentionAutocompletePromise = import('../shared/chat/mention-autocomplete.js');
  }
  return mentionAutocompletePromise;
}

export interface HTMLNoteRequest {
  title: string;
  targetBadge?: string | undefined;
  context?: string | undefined;
  quote?: string | undefined;
  note: string;
  mentions?: HTMLMention[] | undefined;
  editing?: boolean | undefined;
  onDismiss?: ((draft: HTMLNoteResult) => void) | undefined;
}

export interface HTMLNoteResult {
  body: string;
  mentions: HTMLMention[];
}

interface TrackedMentionChip {
  kind: 'agent' | 'user';
  ref: string;
  label: string;
  startUtf16: number;
  endUtf16: number;
}

@customElement('scion-review-note-dialog')
export class ScionReviewNoteDialog extends LitElement {
  private readonly dialogKeyboard = new DialogKeyboardController(this);

  /** Enables @mention autocomplete inside the note textarea. */
  @property({ type: Boolean }) mentionsEnabled = false;
  /** Readable agents available for @mention autocomplete. */
  @property({ attribute: false }) agents: Agent[] = [];
  /** Readable users available for @mention autocomplete. */
  @property({ attribute: false }) members: MentionMember[] = [];

  @state() private req: NoteRequest | null = null;
  @state() private htmlReq: HTMLNoteRequest | null = null;
  @state() private open = false;
  @state() private value = '';
  @state() private mentionAutocompleteReady = false;
  @state() private trackedMentions: TrackedMentionChip[] = [];

  @query('textarea') private textarea?: HTMLTextAreaElement;
  @query('scion-mention-autocomplete') private autocomplete?: ScionMentionAutocomplete;

  private resolve: ((note: string | null) => void) | null = null;
  private resolveHTML: ((result: HTMLNoteResult | null) => void) | null = null;

  static override styles = [
    keyboardSafeDialogStyles,
    css`
      sl-dialog::part(panel) {
        width: min(32rem, calc(100vw - 1.5rem));
      }
      .quote {
        border-left: 3px solid var(--scion-review-hl-line, #ca8a04);
        background: var(--scion-review-hl-bg, #fef08a);
        color: var(--scion-review-hl-text, #0f172a);
        padding: 0.3rem 0.55rem;
        border-radius: 0 var(--scion-radius-sm) var(--scion-radius-sm) 0;
        margin-bottom: 0.6rem;
        font-size: 0.8125rem;
        overflow-wrap: anywhere;
      }
      .context {
        color: var(--scion-text-muted, #64748b);
        font-size: 0.8125rem;
        margin-bottom: 0.6rem;
      }
      textarea {
        box-sizing: border-box;
        width: 100%;
        min-height: 5.5rem;
        font: inherit;
        font-size: 0.875rem;
        padding: 0.45rem 0.6rem;
        border: 1px solid var(--sl-input-border-color, #cbd5e1);
        border-radius: var(--sl-input-border-radius-medium, 0.3rem);
        background: var(--sl-input-background-color, #fff);
        color: var(--sl-input-color, #0f172a);
        resize: vertical;
      }
      /* 16px or more on a touch screen: iOS Safari zooms in on a field
       under 16px when it takes focus and keeps the zoom after the keyboard
       closes, leaving the pinned review toolbar above the visible area
       (viewport.ts stands down while the page is zoomed). */
      @media (pointer: coarse) {
        textarea {
          font-size: max(16px, 0.875rem);
        }
      }
      textarea:focus {
        outline: none;
        border-color: var(--sl-color-primary-600, #0284c7);
        box-shadow: 0 0 0 3px var(--sl-focus-ring-color, rgba(2, 132, 199, 0.25));
      }
      .help {
        display: flex;
        flex-wrap: wrap;
        gap: 0.75rem;
        margin-top: 0.4rem;
        font-size: 0.75rem;
        color: var(--scion-text-muted, #64748b);
      }
      .mention-chips {
        display: flex;
        flex-wrap: wrap;
        gap: 0.35rem;
        margin-top: 0.45rem;
      }
      .mention-chip {
        display: inline-flex;
        align-items: center;
        gap: 0.25rem;
        font-size: 0.75rem;
        padding: 0.1rem 0.45rem;
        border-radius: var(--scion-radius-sm);
        border: 1px solid var(--scion-border, #cbd5e1);
        background: var(--scion-bg-subtle, var(--scion-surface));
        color: var(--scion-text);
      }
      .mention-chip-kind {
        font-size: 0.6875rem;
        color: var(--scion-text-muted, #64748b);
      }
      kbd {
        font-family: var(--scion-font-mono, ui-monospace, monospace);
        font-size: 0.6875rem;
        border: 1px solid var(--scion-border, #cbd5e1);
        border-bottom-width: 2px;
        border-radius: var(--scion-radius-sm);
        padding: 0 0.3rem;
      }
      .footer {
        display: flex;
        gap: 0.5rem;
        align-items: center;
        width: 100%;
      }
      .footer .delete {
        margin-right: auto;
      }
      .footer .delete::part(base) {
        color: var(--sl-color-danger-600, #dc2626);
      }
    `,
  ];

  private ensureMentionAutocomplete(): void {
    if (this.mentionAutocompleteReady) return;
    void loadMentionAutocomplete().then(() => {
      this.mentionAutocompleteReady = true;
    });
  }

  override updated(changed: Map<string, unknown>): void {
    if (changed.has('mentionsEnabled') && this.mentionsEnabled) {
      this.ensureMentionAutocomplete();
    }
    if (
      this.open &&
      this.mentionsEnabled &&
      this.mentionAutocompleteReady &&
      (changed.has('members') ||
        changed.has('agents') ||
        changed.has('mentionAutocompleteReady')) &&
      this.textarea &&
      this.autocomplete
    ) {
      const cursorPos = this.textarea.selectionStart ?? this.textarea.value.length;
      this.autocomplete.handleInput?.(this.textarea.value, cursorPos, this.textarea);
    }
  }

  /** Opens the dialog for req; resolves with the note, or null when cancelled. */
  ask(req: NoteRequest): Promise<string | null> {
    if (this.mentionsEnabled) {
      this.ensureMentionAutocomplete();
    }
    this.finish(null);
    this.htmlReq = null;
    this.trackedMentions = [];
    this.req = req;
    this.value = req.note;
    this.open = true;
    return new Promise((resolve) => {
      this.resolve = resolve;
    });
  }

  /** Opens the dialog for an HTML pending item with target context. */
  askHTML(req: HTMLNoteRequest): Promise<HTMLNoteResult | null> {
    if (this.mentionsEnabled) {
      this.ensureMentionAutocomplete();
    }
    this.finish(null);
    this.req = null;
    this.htmlReq = req;
    this.value = req.note;
    this.trackedMentions = (req.mentions ?? [])
      .filter(
        (m): m is HTMLMention & { kind: 'agent' | 'user' } =>
          (m.kind === 'agent' || m.kind === 'user') && Boolean(m.ref)
      )
      .map((m) => {
        const startUtf16 = scalarToUtf16Offset(req.note, m.start);
        const endUtf16 = scalarToUtf16Offset(req.note, m.end);
        const text = req.note.slice(startUtf16, endUtf16);
        return {
          kind: m.kind,
          ref: m.ref,
          label: m.displayName || text.replace(/^@/, ''),
          startUtf16,
          endUtf16,
        };
      })
      .filter((c) => c.endUtf16 > c.startUtf16 && req.note[c.startUtf16] === '@');
    this.open = true;
    return new Promise((resolve) => {
      this.resolveHTML = resolve;
    });
  }

  private buildHTMLResult(note: string): HTMLNoteResult {
    // Trim leading/trailing whitespace safely while shifting mention offsets
    // so serialized spans match the trimmed body submitted to the server.
    const leadingTrim = note.length - note.trimStart().length;
    const trimmed = note.trim();
    const mentions: HTMLMention[] = [];
    for (const chip of this.trackedMentions) {
      const s16 = chip.startUtf16 - leadingTrim;
      const e16 = chip.endUtf16 - leadingTrim;
      if (s16 < 0 || e16 <= s16 || e16 > trimmed.length) continue;
      if (trimmed[s16] !== '@') continue;
      mentions.push({
        kind: chip.kind,
        ref: chip.ref,
        start: utf16ToScalarOffset(trimmed, s16),
        end: utf16ToScalarOffset(trimmed, e16),
      });
    }
    mentions.sort((a, b) => a.start - b.start || a.end - b.end);
    return { body: trimmed, mentions };
  }

  private finish(note: string | null): void {
    this.autocomplete?.dismiss?.();
    const r = this.resolve;
    const rHTML = this.resolveHTML;
    const onDismiss = this.htmlReq?.onDismiss;
    const currentValue = this.value;
    this.resolve = null;
    this.resolveHTML = null;
    this.open = false;
    this.dialogKeyboard.stop();
    r?.(note);
    if (rHTML) {
      if (note === null) {
        if (onDismiss && currentValue.trim().length > 0) {
          onDismiss(this.buildHTMLResult(currentValue));
        }
        rHTML(null);
      } else {
        rHTML(this.buildHTMLResult(note));
      }
    }
  }

  private onKeydown(e: KeyboardEvent): void {
    if (this.mentionsEnabled && this.autocomplete?.handleKeydown?.(e)) {
      if (e.key === 'Escape') {
        e.stopPropagation();
      }
      return;
    }
    if (e.key === 'Enter' && !e.shiftKey && !e.isComposing) {
      e.preventDefault();
      this.finish(this.value);
    } else if (e.key === 'Escape' && !e.isComposing) {
      // Handle Escape directly rather than relying solely on sl-dialog's
      // CloseWatcher, which WebKit mobile emulation does not fire on Escape
      // from a focused textarea.
      e.preventDefault();
      e.stopPropagation();
      this.finish(null);
    }
  }

  private onInput = (e: Event): void => {
    const ta = e.target as HTMLTextAreaElement;
    const prev = this.value;
    const next = ta.value;
    this.value = next;
    if (this.htmlReq && this.trackedMentions.length > 0 && prev !== next) {
      this.reconcileTrackedMentions(prev, next);
    }
    if (!this.mentionsEnabled || !this.autocomplete) return;
    const cursorPos = ta.selectionStart ?? ta.value.length;
    this.autocomplete.handleInput?.(ta.value, cursorPos, ta);
    const before = ta.value.slice(0, cursorPos);
    const match = /(?:^|\s)@([^\s@]*)$/.exec(before);
    if (match) {
      this.dispatchEvent(
        new CustomEvent<{ query: string }>('mention-search', {
          detail: { query: match[1] },
          bubbles: true,
          composed: true,
        })
      );
    }
  };

  /**
   * Updates tracked mention chip positions after a textarea edit.
   * Any edit strictly before a chip shifts its offsets; any edit strictly after
   * leaves it untouched; any edit overlapping a chip removes its binding
   * (design §6: "Editing a chip removes the binding").
   */
  private reconcileTrackedMentions(prev: string, next: string): void {
    let prefix = 0;
    const minLen = Math.min(prev.length, next.length);
    while (prefix < minLen && prev[prefix] === next[prefix]) {
      prefix++;
    }
    let prevEnd = prev.length;
    let nextEnd = next.length;
    while (prevEnd > prefix && nextEnd > prefix && prev[prevEnd - 1] === next[nextEnd - 1]) {
      prevEnd--;
      nextEnd--;
    }
    const delta = nextEnd - prevEnd;
    const kept: TrackedMentionChip[] = [];
    for (const chip of this.trackedMentions) {
      if (prevEnd <= chip.startUtf16) {
        // Edit strictly before chip: shift both bounds.
        kept.push({
          ...chip,
          startUtf16: chip.startUtf16 + delta,
          endUtf16: chip.endUtf16 + delta,
        });
      } else if (prefix >= chip.endUtf16) {
        // Edit strictly after chip: unchanged.
        kept.push(chip);
      }
      // Otherwise edit touched inside the chip -> drop its binding.
    }
    this.trackedMentions = kept;
  }

  private onMentionAccept = (e: CustomEvent<MentionAcceptDetail>): void => {
    const ta = this.textarea;
    if (!ta) return;
    const { slug, triggerStart, principal } = e.detail;
    const cursorPos = ta.selectionStart ?? this.value.length;
    const prev = this.value;
    const before = prev.slice(0, triggerStart);
    const after = prev.slice(cursorPos);
    const token = `@${slug}`;
    const inserted = `${token} `;
    const next = `${before}${inserted}${after}`;
    if (this.htmlReq && this.trackedMentions.length > 0) {
      this.reconcileTrackedMentions(prev, next);
    }
    if (
      this.htmlReq &&
      principal &&
      (principal.kind === 'agent' || principal.kind === 'user') &&
      principal.ref
    ) {
      const startUtf16 = before.length;
      const endUtf16 = startUtf16 + token.length;
      const nextChips = this.trackedMentions.filter(
        (c) => c.endUtf16 <= startUtf16 || c.startUtf16 >= endUtf16
      );
      nextChips.push({
        kind: principal.kind,
        ref: principal.ref,
        label: slug,
        startUtf16,
        endUtf16,
      });
      nextChips.sort((a, b) => a.startUtf16 - b.startUtf16);
      this.trackedMentions = nextChips;
    }
    this.value = next;
    ta.value = this.value;
    const nextPos = before.length + inserted.length;
    ta.focus({ preventScroll: true });
    ta.setSelectionRange(nextPos, nextPos);
  };

  private onTextareaFocus = (): void => {
    if (!this.open) return;
    this.dialogKeyboard.sync();
    this.dialogKeyboard.scrollFocusedFieldIntoView(this.textarea);
  };

  private focusTextarea(): void {
    if (!this.open || !this.textarea) return;
    if (this.shadowRoot?.activeElement !== this.textarea) {
      this.textarea.focus({ preventScroll: true });
      this.textarea.select();
    }
  }

  private onInitialFocus = (e: Event): void => {
    if (e.target !== e.currentTarget) return;
    e.preventDefault();
    this.focusTextarea();
  };

  private onAfterShow = (e: Event): void => {
    if (e.target !== e.currentTarget || !this.open) return;
    this.dialogKeyboard.sync();
    this.focusTextarea();
  };

  @eventOptions({ capture: true })
  private onDialogClickCapture(e: MouseEvent): void {
    // Ignore the second click of a double-click on a comment badge whose
    // coordinates fall outside the centered dialog panel onto the overlay.
    if (e.detail < 2) return;
    const target = e.composedPath()[0];
    if (target instanceof Element && target.getAttribute('part') === 'overlay') {
      e.stopPropagation();
    }
  }

  private onRequestClose = (e: CustomEvent<{ source?: string }>): void => {
    if (e.target !== e.currentTarget) return;
    this.finish(null);
  };

  override render(): TemplateResult {
    const req = this.req;
    const hreq = this.htmlReq;
    const editing = hreq ? Boolean(hreq.editing) : !!req && req.number > 0;
    const label = hreq ? hreq.title : editing ? `Edit comment ${req!.number}` : 'Add comment';
    const quote = hreq ? hreq.quote : req?.quote;
    const context = hreq ? hreq.context : req?.context;
    return html`<sl-dialog
      label=${label}
      ?open=${this.open}
      @click=${this.onDialogClickCapture}
      @sl-initial-focus=${this.onInitialFocus}
      @sl-after-show=${this.onAfterShow}
      @sl-request-close=${this.onRequestClose}
    >
      ${hreq?.targetBadge
        ? html`<div class="context"><strong>${hreq.targetBadge}</strong></div>`
        : nothing}
      ${quote
        ? html`<div class="quote">${quote}</div>`
        : context
          ? html`<div class="context">${context}</div>`
          : nothing}
      <textarea
        aria-label="Note"
        .value=${this.value}
        @focus=${this.onTextareaFocus}
        @input=${this.onInput}
        @keydown=${this.onKeydown}
      ></textarea>
      ${this.mentionsEnabled && this.mentionAutocompleteReady
        ? html`<scion-mention-autocomplete
            placement="auto"
            .agents=${this.agents}
            .members=${this.members}
            @mention-accept=${this.onMentionAccept}
          ></scion-mention-autocomplete>`
        : nothing}
      ${hreq && this.trackedMentions.length > 0
        ? html`<div class="mention-chips" aria-label="Mentioned recipients">
            ${this.trackedMentions.map(
              (chip) => html`
                <span class="mention-chip" data-mention-ref=${`${chip.kind}:${chip.ref}`}>
                  @${chip.label}
                  <span class="mention-chip-kind">(${chip.kind})</span>
                </span>
              `
            )}
          </div>`
        : nothing}
      <div class="help">
        <span><kbd>Enter</kbd> saves</span><span><kbd>Shift+Enter</kbd> new line</span
        ><span><kbd>Esc</kbd> cancels</span>
      </div>
      ${editing
        ? html`<div class="help">Saving an empty note deletes the comment and its highlight.</div>`
        : nothing}
      <div slot="footer" class="footer">
        ${editing
          ? html`<sl-button
              class="delete"
              variant="text"
              size="small"
              @click=${(): void => this.finish('')}
            >
              <sl-icon slot="prefix" name="trash"></sl-icon>
              Delete comment
            </sl-button>`
          : nothing}
        <sl-button size="small" @click=${(): void => this.finish(null)}>Cancel</sl-button>
        <sl-button size="small" variant="primary" @click=${(): void => this.finish(this.value)}
          >${editing ? 'Save' : 'Add comment'}</sl-button
        >
      </div>
    </sl-dialog>`;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-review-note-dialog': ScionReviewNoteDialog;
  }
}
