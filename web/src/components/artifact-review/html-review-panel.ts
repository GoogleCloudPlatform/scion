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
 * <scion-html-review-panel>: Lazy-loaded HTML artifact discussion gutter and
 * floating bottom toolbar (ptone/scion#11659).
 *
 * Intentionally does NOT import Milkdown or ReviewController so HTML-only
 * navigation never downloads the Markdown editor chunk.
 */

import { LitElement, css, html, nothing } from 'lit';
import type { TemplateResult } from 'lit';
import { customElement, property, query, state } from 'lit/decorators.js';

import {
  createHTMLPending,
  deleteHTMLPending,
  getHTMLDiscussion,
  getHTMLThread,
  HTMLDiscussionAPIError,
  listHTMLPending,
  submitHTMLDiscussion,
  subscribeHTMLDiscussionChanges,
  updateHTMLPending,
} from '../../client/artifacts-html.js';
import type {
  HTMLAnchor,
  HTMLChangesSubscription,
  HTMLDiscussionResponse,
  HTMLPendingItem,
  HTMLReviewTarget,
  HTMLThreadDetailResponse,
  HTMLThreadSummaryDTO,
} from '../../client/artifacts-html.js';
import { findQuoteInBlockText } from './html-review-bridge.js';
import type {
  HTMLBlockTextEvent,
  HTMLGeometryEvent,
  HTMLLocateRequest,
  HTMLReviewThemeChoice,
  HTMLSelectionEvent,
  HTMLTextSelectionEvent,
} from './html-review-bridge.js';
import type { Agent } from '../../shared/types.js';
import type { MentionMember } from '../shared/chat/mention-autocomplete.js';
import './review-note-dialog.js';
import type { ScionReviewNoteDialog } from './review-note-dialog.js';
import '../shared/artifact-review-submit-dialog.js';
import type { ScionReviewSubmitDialog } from '../shared/artifact-review-submit-dialog.js';

function newUUID(): string {
  if (typeof crypto !== 'undefined' && typeof crypto.randomUUID === 'function') {
    return crypto.randomUUID();
  }
  const b = new Uint8Array(16);
  if (typeof crypto !== 'undefined' && typeof crypto.getRandomValues === 'function') {
    crypto.getRandomValues(b);
  }
  b[6] = (b[6] & 0x0f) | 0x40;
  b[8] = (b[8] & 0x3f) | 0x80;
  const h = Array.from(b, (x) => x.toString(16).padStart(2, '0')).join('');
  return `${h.slice(0, 8)}-${h.slice(8, 12)}-${h.slice(12, 16)}-${h.slice(16, 20)}-${h.slice(20)}`;
}

interface PendingTargetChoice {
  heading: string;
  description: string;
  options: Array<{
    label: string;
    badge: string;
    anchor: HTMLAnchor;
    quote?: string | undefined;
  }>;
}

export function anchorContinuityBadge(
  anchor: HTMLAnchor,
  originalSeq: number,
  followingTag?: string
): { label: string; styleClass: 'durable' | 'local' | 'untagged' } {
  if (followingTag || anchor.tag) {
    return { label: 'Follows this element', styleClass: 'durable' };
  }
  if (anchor.kind === 'text') {
    return { label: `Only on v${originalSeq}`, styleClass: 'local' };
  }
  return { label: 'Not following · No durable tag', styleClass: 'untagged' };
}

export function formatDetachReason(reason?: string): string {
  switch (reason) {
    case 'duplicate_tag':
      return 'Duplicate tag on this version';
    case 'missing_tag':
      return 'Original tag not found on this version';
    case 'local_anchor':
      return 'No durable tag (version-local anchor)';
    default:
      return 'Target unavailable on this version';
  }
}

@customElement('scion-html-review-panel')
export class ScionHtmlReviewPanel extends LitElement {
  @property({ type: String }) artifactId = '';
  @property({ type: Number }) viewedSeq = 0;
  @property({ type: String }) entryPath = 'index.html';
  @property({ type: String }) ownerLabel = 'the artifact owner';
  @property({ type: Boolean }) armed = false;
  @property({ type: Boolean }) helperReady = false;
  @property({ type: String }) themeChoice: HTMLReviewThemeChoice = 'system';
  @property({ type: Boolean }) mentionsEnabled = false;
  @property({ attribute: false }) activeTextSelection: HTMLTextSelectionEvent | null = null;
  @property({ attribute: false }) agents: Agent[] = [];
  @property({ attribute: false }) members: MentionMember[] = [];

  @state() private loading = true;
  @state() private error = '';
  @state() private reconnecting = false;
  @state() private discussion: HTMLDiscussionResponse | null = null;
  @state() private pendingItems: HTMLPendingItem[] = [];
  @state() private activeThread: HTMLThreadDetailResponse | null = null;
  @state() private quoteChanged = false;
  @state() private targetChoice: PendingTargetChoice | null = null;
  @state() private busy = false;
  @state() private notice = '';
  @state() private srAnnouncement = '';

  @query('scion-review-note-dialog') private noteDialog?: ScionReviewNoteDialog;
  @query('scion-review-submit-dialog') private submitDialog?: ScionReviewSubmitDialog;

  private sseSub: HTMLChangesSubscription | null = null;
  private pollTimer: ReturnType<typeof setInterval> | null = null;
  private loadGen = 0;

  static override styles = css`
    :host {
      display: flex;
      flex-direction: column;
      gap: 0.75rem;
      min-width: 0;
    }
    .sr-only {
      position: absolute;
      width: 1px;
      height: 1px;
      padding: 0;
      margin: -1px;
      overflow: hidden;
      clip: rect(0, 0, 0, 0);
      white-space: nowrap;
      border: 0;
    }
    .gutter {
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      background: var(--scion-surface);
      padding: 0.75rem;
      display: flex;
      flex-direction: column;
      gap: 0.75rem;
      max-height: 70vh;
      overflow-y: auto;
    }
    .gutter-header {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 0.5rem;
      border-bottom: 1px solid var(--scion-border);
      padding-bottom: 0.5rem;
    }
    .gutter-title {
      font-size: 0.875rem;
      font-weight: 600;
      color: var(--scion-text);
      margin: 0;
    }
    .status-pill {
      font-size: 0.75rem;
      color: var(--scion-text-muted);
    }
    .section-label {
      font-size: 0.75rem;
      font-weight: 600;
      text-transform: uppercase;
      letter-spacing: 0.03em;
      color: var(--scion-text-muted);
      margin: 0.25rem 0 0 0;
    }
    .card {
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      background: var(--scion-surface);
      padding: 0.6rem 0.75rem;
      display: flex;
      flex-direction: column;
      gap: 0.35rem;
    }
    .card.pending {
      border-style: dashed;
    }
    .card.detached {
      background: var(--scion-bg-subtle);
      border-style: dashed;
    }
    .card.choice {
      border-color: var(--scion-primary);
      background: var(--scion-primary-tint);
    }
    .card-head {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 0.5rem;
      font-size: 0.75rem;
      color: var(--scion-text-muted);
      flex-wrap: wrap;
    }
    .card-target {
      font-weight: 600;
      color: var(--scion-text);
    }
    .anchor-badge {
      display: inline-flex;
      align-items: center;
      gap: 0.25rem;
      font-size: 0.7rem;
      padding: 0.1rem 0.4rem;
      border-radius: var(--scion-radius-sm);
      color: var(--scion-text-secondary);
      border: 1px solid var(--scion-border);
      background: var(--scion-surface);
    }
    .anchor-badge.durable {
      border-style: solid;
      border-color: var(--scion-primary);
      color: var(--scion-text);
    }
    .anchor-badge.local {
      border-style: dashed;
      border-color: var(--scion-primary);
    }
    .anchor-badge.untagged {
      border-style: dotted;
      border-color: var(--scion-border-hover);
    }
    .quote-block {
      margin: 0.2rem 0;
      padding: 0.35rem 0.5rem;
      border-left: 3px solid var(--scion-border-hover);
      background: var(--scion-bg-subtle);
      font-size: 0.8125rem;
      color: var(--scion-text-secondary);
      overflow-wrap: anywhere;
    }
    .quote-changed-badge {
      font-size: 0.75rem;
      font-weight: 600;
      color: var(--scion-warning-text);
      background: var(--scion-warning-bg);
      border: 1px solid var(--scion-warning-border);
      border-radius: var(--scion-radius-sm);
      padding: 0.2rem 0.45rem;
    }
    .detach-meta {
      font-size: 0.75rem;
      color: var(--scion-text-muted);
      display: flex;
      flex-direction: column;
      gap: 0.15rem;
    }
    .card-body {
      font-size: 0.875rem;
      color: var(--scion-text);
      white-space: pre-wrap;
      overflow-wrap: anywhere;
    }
    .card-actions {
      display: flex;
      align-items: center;
      gap: 0.4rem;
      flex-wrap: wrap;
      margin-top: 0.25rem;
    }
    .thread-btn {
      all: unset;
      cursor: pointer;
      display: flex;
      flex-direction: column;
      gap: 0.25rem;
      width: 100%;
    }
    .thread-btn:focus-visible {
      outline: 2px solid var(--scion-primary);
      outline-offset: 2px;
      border-radius: var(--scion-radius-sm);
    }
    .toolbar {
      display: flex;
      align-items: center;
      flex-wrap: wrap;
      gap: 0.5rem;
      padding: 0.5rem 0.75rem;
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      background: var(--scion-surface);
    }
    .toolbar-spacer {
      flex: 1;
    }
    .theme-group {
      display: inline-flex;
      gap: 0.25rem;
    }
    .theme-btn {
      font: inherit;
      font-size: 0.75rem;
      padding: 0.25rem 0.5rem;
      border-radius: var(--scion-radius-sm);
      border: 1px solid var(--scion-border);
      background: var(--scion-surface);
      color: var(--scion-text);
      cursor: pointer;
    }
    .theme-btn[aria-pressed='true'] {
      border-color: var(--scion-primary);
      color: var(--scion-primary);
      font-weight: 600;
    }
    .theme-btn:focus-visible {
      outline: 2px solid var(--scion-primary);
      outline-offset: 2px;
    }
    .empty {
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
      margin: 0.25rem 0;
    }
    .error-msg {
      font-size: 0.8125rem;
      color: var(--sl-color-danger-600);
      margin: 0;
    }
    .notice-msg {
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
      margin: 0;
    }
    @media (max-width: 768px) {
      .gutter {
        max-height: 45vh;
        border-radius: var(--scion-radius) var(--scion-radius) 0 0;
      }
      .toolbar {
        position: sticky;
        bottom: 0;
        z-index: 10;
      }
    }
  `;

  override connectedCallback(): void {
    super.connectedCallback();
    if (this.artifactId && this.viewedSeq > 0) {
      void this.refreshAll(true);
    }
  }

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    this.teardownLive();
  }

  override updated(changed: Map<string, unknown>): void {
    if (
      (changed.has('artifactId') || changed.has('viewedSeq')) &&
      this.artifactId &&
      this.viewedSeq > 0
    ) {
      this.discussion = null;
      this.pendingItems = [];
      this.activeThread = null;
      this.quoteChanged = false;
      this.targetChoice = null;
      this.teardownLive();
      void this.refreshAll(true);
    }
  }

  private announce(text: string): void {
    this.srAnnouncement = '';
    queueMicrotask(() => {
      this.srAnnouncement = text;
    });
  }

  /** Called by artifact-detail when the sandboxed iframe reports an element selection. */
  async handleFrameSelection(sel: HTMLSelectionEvent): Promise<void> {
    if (!this.discussion?.allowedActions.canComment) return;
    this.targetChoice = null;
    if (this.pendingItems.length >= 1) {
      this.notice = 'One pending comment at a time is supported. Submit or discard it first.';
      return;
    }

    if (sel.tag) {
      const target = this.findTarget(sel.tag, sel.file);
      if (target) {
        await this.composeNewRoot(
          {
            kind: 'element',
            file: target.file,
            tag: target.tag,
            label: target.label,
            excerpt: sel.excerpt,
          },
          `Follows this element · ${target.label}`,
          sel.excerpt
        );
        return;
      }
    }

    // Untagged element (or unvalidated/duplicate tag): offer nearest validated tagged container as alternative.
    const untaggedAnchor: HTMLAnchor = {
      kind: 'element',
      file: sel.file,
      elementPath: sel.elementPath,
      point: sel.point,
      label: sel.elementPath && sel.elementPath.length > 0 ? 'Untagged element' : 'Page area',
      excerpt: sel.excerpt,
    };
    const nearest = sel.nearestTag ? this.findTarget(sel.nearestTag, sel.file) : undefined;
    if (nearest) {
      this.targetChoice = {
        heading: 'Choose comment target',
        description:
          'This element has no durable tag. You can follow its nearest tagged container or comment on this exact untagged element (it will stay open in Detached after a republish).',
        options: [
          {
            label: `Follow ${nearest.label}`,
            badge: 'Follows this element',
            anchor: {
              kind: 'element',
              file: nearest.file,
              tag: nearest.tag,
              label: nearest.label,
              excerpt: sel.nearestTagExcerpt || sel.excerpt,
            },
          },
          {
            label: 'Comment on this untagged element',
            badge: 'Not following · No durable tag',
            anchor: untaggedAnchor,
          },
        ],
      };
      this.announce(
        'Choose whether to follow the nearest tagged container or comment on the untagged element.'
      );
      return;
    }

    await this.composeNewRoot(
      untaggedAnchor,
      'Not following · No durable tag (stays open in Detached after a republish)',
      sel.excerpt
    );
  }

  /**
   * Called by artifact-detail ONLY after a trusted activation of the floating
   * Add comment button or the toolbar fallback action.
   */
  async handleTextSelectionAction(sel: HTMLTextSelectionEvent): Promise<void> {
    if (!this.discussion?.allowedActions.canComment) return;
    this.targetChoice = null;
    if (this.pendingItems.length >= 1) {
      this.notice = 'One pending comment at a time is supported. Submit or discard it first.';
      return;
    }
    if (sel.tooLong) {
      this.notice = `Selection is too long (${sel.scalarLength ?? '>1024'} characters). Please select up to 1,024 characters.`;
      this.announce(this.notice);
      return;
    }
    if (sel.multiBlock && sel.file) {
      const nearest = sel.nearestTag ? this.findTarget(sel.nearestTag, sel.file) : undefined;
      const options: PendingTargetChoice['options'] = [];
      if (nearest) {
        options.push({
          label: `Comment on ${nearest.label}`,
          badge: 'Follows this element',
          anchor: {
            kind: 'element',
            file: nearest.file,
            tag: nearest.tag,
            label: nearest.label,
            excerpt: sel.excerpt,
          },
        });
      }
      options.push({
        label: 'Comment on enclosing element',
        badge: 'Not following · No durable tag',
        anchor: {
          kind: 'element',
          file: sel.file,
          elementPath: sel.elementPath,
          label: 'Enclosing element',
          excerpt: sel.excerpt,
        },
      });
      this.targetChoice = {
        heading: 'Selection spans multiple blocks',
        description:
          'Select text within one block to quote it directly, or comment on the common enclosing element.',
        options,
      };
      this.announce(
        'Selection spans multiple blocks. Choose the enclosing element or select within one block.'
      );
      return;
    }

    if (!sel.file || !sel.quote || sel.startOffset === undefined || sel.endOffset === undefined) {
      return;
    }
    const localTextAnchor: HTMLAnchor = {
      kind: 'text',
      file: sel.file,
      elementPath: sel.elementPath,
      quote: sel.quote,
      prefix: sel.prefix ?? '',
      suffix: sel.suffix ?? '',
      startOffset: sel.startOffset,
      endOffset: sel.endOffset,
      excerpt: sel.quote.slice(0, 240),
    };
    const nearest = sel.nearestTag ? this.findTarget(sel.nearestTag, sel.file) : undefined;
    if (nearest) {
      this.targetChoice = {
        heading: 'Comment on selected text',
        description:
          'Attach this quote to the nearest tagged container so it follows across versions, or keep it local to this version.',
        options: [
          {
            label: `Follow ${nearest.label} (with quote)`,
            badge: 'Follows this element',
            anchor: {
              ...localTextAnchor,
              tag: nearest.tag,
              label: nearest.label,
            },
            quote: sel.quote,
          },
          {
            label: `Quote only on v${this.viewedSeq}`,
            badge: `Only on v${this.viewedSeq}`,
            anchor: localTextAnchor,
            quote: sel.quote,
          },
          {
            label: `Whole ${nearest.label} element`,
            badge: 'Follows this element',
            anchor: {
              kind: 'element',
              file: nearest.file,
              tag: nearest.tag,
              label: nearest.label,
              excerpt: sel.quote.slice(0, 240),
            },
          },
        ],
      };
      this.announce(
        'Choose whether to follow the tagged container or keep the text comment on this version.'
      );
      return;
    }

    await this.composeNewRoot(localTextAnchor, `Only on v${this.viewedSeq}`, sel.quote);
  }

  /** Called by artifact-detail when the helper returns block text for a durable text-range thread on a later version. */
  handleBlockTextForVerification(ev: HTMLBlockTextEvent): void {
    const t = this.activeThread;
    if (!t || t.anchor.kind !== 'text' || !t.anchor.quote) return;
    const tag = t.followingTag || t.anchor.tag;
    if (!tag || ev.tag !== tag) return;
    if (ev.missing || ev.ambiguous) {
      this.quoteChanged = false;
      return;
    }
    const match = findQuoteInBlockText(
      ev.text,
      t.anchor.quote,
      t.anchor.prefix ?? '',
      t.anchor.suffix ?? ''
    );
    if (match) {
      this.quoteChanged = false;
      this.emitLocate({
        tag,
        startOffset: match.startOffset,
        endOffset: match.endOffset,
        scrollIntoView: true,
      });
    } else {
      // Original text changed: attach to tagged element without highlighting unrelated words.
      this.quoteChanged = true;
      this.emitLocate({ tag, scrollIntoView: true });
    }
  }

  /** Called by artifact-detail when geometry feedback arrives for an active thread. */
  handleGeometryFeedback(ev: HTMLGeometryEvent): void {
    const t = this.activeThread;
    if (!t || t.anchor.kind !== 'text' || !t.anchor.quote) return;
    if (t.originalSeq === this.viewedSeq && ev.verifiedText !== undefined) {
      if (ev.verifiedText !== t.anchor.quote) {
        this.quoteChanged = true;
      } else {
        this.quoteChanged = false;
      }
    }
  }

  private findTarget(tag: string, file: string): HTMLReviewTarget | undefined {
    return this.discussion?.targets.find((t) => t.tag === tag && t.file === file);
  }

  private async refreshAll(connectLive: boolean): Promise<void> {
    const gen = ++this.loadGen;
    this.loading = !this.discussion;
    this.error = '';
    try {
      const disc = await getHTMLDiscussion(this.artifactId, this.viewedSeq);
      if (gen !== this.loadGen) return;
      this.discussion = disc;
      if (disc.allowedActions.canComment) {
        const pend = await listHTMLPending(this.artifactId, this.viewedSeq);
        if (gen !== this.loadGen) return;
        this.pendingItems = pend.items;
      } else {
        this.pendingItems = [];
      }
      if (this.activeThread) {
        const updatedThread = await getHTMLThread(
          this.artifactId,
          this.activeThread.id,
          this.viewedSeq
        );
        if (gen !== this.loadGen) return;
        this.activeThread = updatedThread;
      }
      if (connectLive) {
        this.connectLive(disc.revision);
      }
    } catch (err) {
      if (gen !== this.loadGen) return;
      this.error = err instanceof Error ? err.message : 'Failed to load HTML discussion';
    } finally {
      if (gen === this.loadGen) {
        this.loading = false;
      }
    }
  }

  private connectLive(afterRev: number): void {
    this.teardownLive();
    this.reconnecting = false;
    this.sseSub = subscribeHTMLDiscussionChanges(
      this.artifactId,
      afterRev,
      (ev) => {
        if (ev.type === 'init') {
          this.reconnecting = false;
          return;
        }
        if (ev.type === 'revision' || ev.type === 'publication') {
          this.reconnecting = false;
          void this.refreshAll(false);
          return;
        }
        if (ev.type === 'revoked') {
          this.teardownLive();
          this.discussion = null;
          this.pendingItems = [];
          this.activeThread = null;
          this.error = 'Access to this discussion ended.';
        }
      },
      () => {
        this.reconnecting = true;
        this.startFallbackPolling();
      }
    );
  }

  private startFallbackPolling(): void {
    if (this.pollTimer) return;
    this.pollTimer = setInterval(() => {
      void this.refreshAll(false);
    }, 5000);
  }

  private teardownLive(): void {
    if (this.sseSub) {
      this.sseSub.close();
      this.sseSub = null;
    }
    if (this.pollTimer) {
      clearInterval(this.pollTimer);
      this.pollTimer = null;
    }
  }

  private async composePageComment(): Promise<void> {
    if (!this.discussion?.allowedActions.canComment) return;
    if (this.pendingItems.length >= 1) {
      this.notice = 'One pending comment at a time is supported. Submit or discard it first.';
      return;
    }
    await this.composeNewRoot(
      {
        kind: 'page',
        file: this.entryPath || 'index.html',
        label: 'Page comment',
      },
      `Only on v${this.viewedSeq} · Page-level comment`,
      undefined
    );
  }

  private async composeNewRoot(
    anchor: HTMLAnchor,
    targetBadge: string,
    quote?: string
  ): Promise<void> {
    if (!this.noteDialog) return;
    const res = await this.noteDialog.askHTML({
      title: 'Add comment',
      targetBadge,
      quote: quote || undefined,
      context: anchor.file,
      note: '',
    });
    if (!res || !res.body.trim()) return;
    this.busy = true;
    this.error = '';
    this.notice = '';
    try {
      const saved = await createHTMLPending(this.artifactId, {
        operationId: newUUID(),
        viewedSeq: this.viewedSeq,
        anchor,
        body: res.body.trim(),
      });
      this.pendingItems = [...this.pendingItems, saved];
      this.notice = 'Saved privately (Pending · only you).';
      this.announce('Comment saved privately.');
    } catch (err) {
      this.error = err instanceof Error ? err.message : 'Could not save comment';
    } finally {
      this.busy = false;
    }
  }

  private async composeReply(thread: HTMLThreadDetailResponse): Promise<void> {
    if (!this.noteDialog || !this.discussion?.allowedActions.canComment) return;
    if (this.pendingItems.length >= 1) {
      this.notice = 'One pending item at a time is supported. Submit or discard it first.';
      return;
    }
    const lastComment = thread.comments[thread.comments.length - 1];
    const res = await this.noteDialog.askHTML({
      title: 'Add reply',
      targetBadge: `Reply on ${thread.anchor.label || thread.anchor.tag || thread.anchor.file}`,
      note: '',
    });
    if (!res || !res.body.trim()) return;
    this.busy = true;
    this.error = '';
    try {
      const saved = await createHTMLPending(this.artifactId, {
        operationId: newUUID(),
        viewedSeq: this.viewedSeq,
        threadId: thread.id,
        replyToId: lastComment?.id,
        body: res.body.trim(),
      });
      this.pendingItems = [...this.pendingItems, saved];
      this.notice = 'Reply saved privately (Pending · only you).';
    } catch (err) {
      this.error = err instanceof Error ? err.message : 'Could not save reply';
    } finally {
      this.busy = false;
    }
  }

  private async editPending(item: HTMLPendingItem): Promise<void> {
    if (!this.noteDialog) return;
    const badge = item.anchor
      ? anchorContinuityBadge(item.anchor, item.startedSeq, item.anchor.tag).label
      : 'Pending reply';
    const res = await this.noteDialog.askHTML({
      title: 'Edit pending comment',
      targetBadge: badge,
      quote: item.anchor?.quote || undefined,
      note: item.body,
      editing: true,
    });
    if (res === null) return;
    if (!res.body.trim()) {
      await this.discardPending(item);
      return;
    }
    this.busy = true;
    this.error = '';
    try {
      const updated = await updateHTMLPending(this.artifactId, item.id, item.rev, res.body.trim());
      this.pendingItems = this.pendingItems.map((p) => (p.id === updated.id ? updated : p));
    } catch (err) {
      this.error = err instanceof Error ? err.message : 'Could not update pending comment';
    } finally {
      this.busy = false;
    }
  }

  private async discardPending(item: HTMLPendingItem): Promise<void> {
    this.busy = true;
    this.error = '';
    try {
      await deleteHTMLPending(this.artifactId, item.id, item.rev);
      this.pendingItems = this.pendingItems.filter((p) => p.id !== item.id);
    } catch (err) {
      this.error = err instanceof Error ? err.message : 'Could not discard pending comment';
    } finally {
      this.busy = false;
    }
  }

  private async submitPending(): Promise<void> {
    if (!this.discussion || this.pendingItems.length === 0 || !this.submitDialog) return;
    const item = this.pendingItems[0];
    const confirmed = await this.submitDialog.askHTMLPreview({
      viewedSeq: this.viewedSeq,
      ownerLabel: this.ownerLabel,
      items: [
        {
          id: item.id,
          targetLabel:
            item.anchor?.label ||
            item.anchor?.tag ||
            (item.anchor?.kind === 'text' ? 'Selected text' : item.initialAnchor.file),
          body: item.body,
          isReply: Boolean(item.threadId),
        },
      ],
    });
    if (!confirmed) return;

    this.busy = true;
    this.error = '';
    this.notice = '';
    try {
      await submitHTMLDiscussion(this.artifactId, {
        operationId: newUUID(),
        viewedSeq: this.viewedSeq,
        expectedCurrentSeq: this.discussion.currentSeq,
        items: [{ id: item.id, expectedRev: item.rev }],
      });
      this.pendingItems = [];
      this.notice = 'Comment posted.';
      this.announce('Comment posted.');
      await this.refreshAll(false);
    } catch (err) {
      if (err instanceof HTMLDiscussionAPIError && err.code === 'stale_publication') {
        this.error = `A newer publication (v${err.currentSeq ?? ''}) exists. Refresh and review before submitting.`;
      } else {
        this.error = err instanceof Error ? err.message : 'Could not submit comment';
      }
    } finally {
      this.busy = false;
    }
  }

  private locateSummary(summary: HTMLThreadSummaryDTO, scrollIntoView: boolean): void {
    if (summary.attachment === 'detached') {
      this.emitLocate({});
      return;
    }
    const tag = summary.followingTag || summary.anchor.tag;
    if (summary.anchor.kind === 'text') {
      if (summary.originalSeq === this.viewedSeq) {
        this.emitLocate({
          tag: tag || undefined,
          elementPath: summary.anchor.elementPath,
          startOffset: summary.anchor.startOffset,
          endOffset: summary.anchor.endOffset,
          scrollIntoView,
        });
      } else if (tag) {
        this.emitRequestBlockText(tag);
      }
      return;
    }
    if (tag) {
      this.emitLocate({ tag, scrollIntoView });
      return;
    }
    if (summary.originalSeq === this.viewedSeq && summary.anchor.elementPath?.length) {
      this.emitLocate({ elementPath: summary.anchor.elementPath, scrollIntoView });
      return;
    }
    this.emitLocate({});
  }

  private async openThread(summary: HTMLThreadSummaryDTO): Promise<void> {
    this.quoteChanged = false;
    this.locateSummary(summary, true);
    try {
      const detail = await getHTMLThread(this.artifactId, summary.id, this.viewedSeq);
      this.activeThread = detail;
      if (
        detail.attachment === 'attached' &&
        detail.anchor.kind === 'text' &&
        detail.originalSeq !== this.viewedSeq &&
        (detail.followingTag || detail.anchor.tag)
      ) {
        this.emitRequestBlockText(detail.followingTag || detail.anchor.tag || '');
      }
    } catch (err) {
      this.error = err instanceof Error ? err.message : 'Could not open thread';
    }
  }

  private emitLocate(req: HTMLLocateRequest): void {
    this.dispatchEvent(
      new CustomEvent('html-review-locate', {
        detail: req,
        bubbles: true,
        composed: true,
      })
    );
  }

  private emitRequestBlockText(tag: string): void {
    if (!tag) return;
    this.dispatchEvent(
      new CustomEvent('html-review-request-block-text', {
        detail: { tag },
        bubbles: true,
        composed: true,
      })
    );
  }

  private emitNavigateVersion(seq: number): void {
    this.dispatchEvent(
      new CustomEvent('html-review-navigate-version', {
        detail: { seq },
        bubbles: true,
        composed: true,
      })
    );
  }

  private emitToggleArm(): void {
    this.dispatchEvent(
      new CustomEvent('html-review-arm-toggle', { bubbles: true, composed: true })
    );
  }

  private emitTheme(theme: HTMLReviewThemeChoice): void {
    this.dispatchEvent(
      new CustomEvent('html-review-theme', { detail: { theme }, bubbles: true, composed: true })
    );
  }

  private emitCollapse(): void {
    this.dispatchEvent(new CustomEvent('html-review-close', { bubbles: true, composed: true }));
  }

  private renderTargetChoice(): TemplateResult | typeof nothing {
    const choice = this.targetChoice;
    if (!choice) return nothing;
    return html`
      <div class="card choice" role="region" aria-label=${choice.heading}>
        <div class="card-head">
          <span class="card-target">${choice.heading}</span>
        </div>
        <p class="notice-msg">${choice.description}</p>
        <div class="card-actions">
          ${choice.options.map(
            (opt) => html`
              <sl-button
                size="small"
                variant="default"
                @click=${() => {
                  this.targetChoice = null;
                  void this.composeNewRoot(opt.anchor, opt.badge, opt.quote);
                }}
              >
                ${opt.label}
              </sl-button>
            `
          )}
          <sl-button
            size="small"
            variant="text"
            @click=${() => {
              this.targetChoice = null;
            }}
          >
            Cancel
          </sl-button>
        </div>
      </div>
    `;
  }

  private renderPendingSection(): TemplateResult | typeof nothing {
    if (this.pendingItems.length === 0) return nothing;
    return html`
      <p class="section-label">Pending · only you (${this.pendingItems.length})</p>
      ${this.pendingItems.map((p) => {
        const badge = p.anchor ? anchorContinuityBadge(p.anchor, p.startedSeq, p.anchor.tag) : null;
        return html`
          <div class="card pending" data-pending-id=${p.id}>
            <div class="card-head">
              <span class="card-target">
                ${p.threadId
                  ? 'Pending reply'
                  : p.anchor?.label ||
                    p.anchor?.tag ||
                    (p.anchor?.kind === 'text' ? 'Selected text' : 'Element')}
              </span>
              <span>Pending · only you</span>
            </div>
            ${badge
              ? html`<span class="anchor-badge ${badge.styleClass}">${badge.label}</span>`
              : nothing}
            ${p.anchor?.quote
              ? html`<blockquote class="quote-block">“${p.anchor.quote}”</blockquote>`
              : nothing}
            <div class="card-body">${p.body}</div>
            <div class="card-actions">
              <sl-button
                size="small"
                ?disabled=${this.busy}
                @click=${() => void this.editPending(p)}
              >
                Edit
              </sl-button>
              <sl-button
                size="small"
                variant="text"
                ?disabled=${this.busy}
                @click=${() => void this.discardPending(p)}
              >
                Discard
              </sl-button>
            </div>
          </div>
        `;
      })}
    `;
  }

  private renderThreadDetail(t: HTMLThreadDetailResponse): TemplateResult {
    const badge = anchorContinuityBadge(t.anchor, t.originalSeq, t.followingTag);
    const upgraded = t.followingTag && t.followingFromSeq && t.followingFromSeq !== t.originalSeq;
    return html`
      <div class="card-actions">
        <sl-button
          size="small"
          variant="text"
          @click=${() => {
            this.activeThread = null;
            this.quoteChanged = false;
            this.emitLocate({});
          }}
        >
          ← All threads
        </sl-button>
      </div>
      <div class="card ${t.attachment === 'detached' ? 'detached' : ''}">
        <div class="card-head">
          <span class="card-target">
            ${t.anchor.label ||
            t.anchor.tag ||
            (t.anchor.kind === 'text' ? 'Selected text' : t.anchor.file)}
          </span>
          <span class="anchor-badge ${badge.styleClass}">${badge.label}</span>
        </div>
        <div class="detach-meta">
          <span>Origin: ${t.anchor.file} · v${t.originalSeq}</span>
          ${upgraded
            ? html`<span>Following ${t.followingTag} since v${t.followingFromSeq}</span>`
            : nothing}
          ${t.attachment === 'detached'
            ? html`<span>Detached: ${formatDetachReason(t.detachReason)}</span>`
            : nothing}
        </div>
        ${this.quoteChanged
          ? html`<div class="quote-changed-badge" role="status">
              Original text changed — showing saved quote without highlighting new words
            </div>`
          : nothing}
        ${t.anchor.quote
          ? html`<blockquote class="quote-block">“${t.anchor.quote}”</blockquote>`
          : t.anchor.excerpt
            ? html`<blockquote class="quote-block">${t.anchor.excerpt}</blockquote>`
            : nothing}
        ${t.originalSeq !== this.viewedSeq
          ? html`<div class="card-actions">
              <sl-button
                size="small"
                variant="text"
                @click=${() => this.emitNavigateVersion(t.originalSeq)}
              >
                View origin v${t.originalSeq}
              </sl-button>
            </div>`
          : nothing}
        ${t.comments.map(
          (c) => html`
            <div class="card" data-comment-id=${c.id}>
              <div class="card-head">
                <strong>${c.authorDisplayName || `${c.authorKind}:${c.authorRef}`}</strong>
                <span>v${c.viewedSeq}</span>
              </div>
              <div class="card-body">${c.body}</div>
            </div>
          `
        )}
        ${this.discussion?.allowedActions.canComment
          ? html`<div class="card-actions">
              <sl-button
                size="small"
                ?disabled=${this.busy}
                @click=${() => void this.composeReply(t)}
              >
                Reply
              </sl-button>
            </div>`
          : nothing}
      </div>
    `;
  }

  private renderThreadCard(ts: HTMLThreadSummaryDTO): TemplateResult {
    const badge = anchorContinuityBadge(ts.anchor, ts.originalSeq, ts.followingTag);
    const isDetached = ts.attachment === 'detached';
    return html`
      <div
        class="card ${isDetached ? 'detached' : ''}"
        data-thread-id=${ts.id}
        data-attachment=${ts.attachment}
        @mouseenter=${() => this.locateSummary(ts, false)}
        @focusin=${() => this.locateSummary(ts, false)}
        @mouseleave=${() => this.emitLocate({})}
      >
        <button type="button" class="thread-btn" @click=${() => void this.openThread(ts)}>
          <div class="card-head">
            <span class="card-target">
              ${ts.anchor.label ||
              ts.anchor.tag ||
              (ts.anchor.kind === 'text' ? 'Selected text' : ts.anchor.file)}
            </span>
            <span>${ts.replyCount} ${ts.replyCount === 1 ? 'reply' : 'replies'}</span>
          </div>
          <div class="card-head">
            <span class="anchor-badge ${badge.styleClass}">${badge.label}</span>
            <span>${ts.anchor.file} · v${ts.originalSeq}</span>
          </div>
          ${ts.anchor.quote
            ? html`<blockquote class="quote-block">“${ts.anchor.quote}”</blockquote>`
            : ts.anchor.excerpt
              ? html`<blockquote class="quote-block">${ts.anchor.excerpt}</blockquote>`
              : nothing}
          ${isDetached
            ? html`<div class="detach-meta">
                <span>${formatDetachReason(ts.detachReason)}</span>
                ${ts.followingTag || ts.anchor.tag
                  ? html`<span>Original ID: ${ts.followingTag || ts.anchor.tag}</span>`
                  : nothing}
              </div>`
            : nothing}
          <div class="card-body">${ts.root.body}</div>
        </button>
        ${isDetached && ts.originalSeq !== this.viewedSeq
          ? html`<div class="card-actions">
              <sl-button
                size="small"
                variant="text"
                @click=${() => this.emitNavigateVersion(ts.originalSeq)}
              >
                View v${ts.originalSeq}
              </sl-button>
            </div>`
          : nothing}
      </div>
    `;
  }

  override render(): TemplateResult {
    const canComment = Boolean(this.discussion?.allowedActions.canComment);
    const pendingCount = this.pendingItems.length;
    const allThreads = this.discussion?.threads ?? [];
    const attachedThreads = allThreads.filter((t) => t.attachment !== 'detached');
    const detachedThreads = allThreads.filter((t) => t.attachment === 'detached');

    return html`
      <div class="sr-only" aria-live="polite">${this.srAnnouncement}</div>

      <div class="gutter" aria-label="HTML review discussion">
        <div class="gutter-header">
          <h3 class="gutter-title">Discussion</h3>
          <span class="status-pill">
            ${this.reconnecting
              ? 'Reconnecting…'
              : this.discussion
                ? `v${this.discussion.viewedSeq} · rev ${this.discussion.revision}`
                : ''}
          </span>
        </div>

        ${this.error ? html`<p class="error-msg" role="alert">${this.error}</p>` : nothing}
        ${this.notice ? html`<p class="notice-msg">${this.notice}</p>` : nothing}
        ${this.renderTargetChoice()} ${this.renderPendingSection()}
        ${this.loading
          ? html`<sl-spinner></sl-spinner>`
          : this.activeThread
            ? this.renderThreadDetail(this.activeThread)
            : html`
                <p class="section-label">Open threads (${attachedThreads.length})</p>
                ${attachedThreads.length === 0
                  ? html`<p class="empty">
                      No attached comments on this version.
                      ${canComment
                        ? this.helperReady
                          ? 'Right-click an element, select text, or click Add comment.'
                          : 'Use Add page comment to start a page-level thread.'
                        : ''}
                    </p>`
                  : attachedThreads.map((ts) => this.renderThreadCard(ts))}
                ${detachedThreads.length > 0
                  ? html`
                      <p class="section-label" data-section="detached">
                        Detached (${detachedThreads.length})
                      </p>
                      ${detachedThreads.map((ts) => this.renderThreadCard(ts))}
                    `
                  : nothing}
              `}
      </div>

      <div class="toolbar" role="toolbar" aria-label="HTML review toolbar">
        ${canComment
          ? this.helperReady
            ? html`<sl-button
                size="small"
                variant=${this.armed ? 'primary' : 'default'}
                ?disabled=${this.busy}
                @click=${this.emitToggleArm}
              >
                ${this.armed ? 'Click an element…' : 'Add comment'}
              </sl-button>`
            : html`<sl-button
                size="small"
                variant="default"
                ?disabled=${this.busy}
                @click=${() => void this.composePageComment()}
              >
                Add page comment
              </sl-button>`
          : nothing}
        ${canComment && this.activeTextSelection && !this.activeTextSelection.cleared
          ? html`<sl-button
              size="small"
              variant="primary"
              ?disabled=${this.busy}
              @click=${() => {
                if (this.activeTextSelection) {
                  void this.handleTextSelectionAction(this.activeTextSelection);
                }
              }}
            >
              Comment on selection
            </sl-button>`
          : nothing}

        <div class="theme-group" role="group" aria-label="Preview theme">
          ${(['system', 'light', 'dark'] as HTMLReviewThemeChoice[]).map(
            (mode) => html`
              <button
                type="button"
                class="theme-btn"
                aria-pressed=${this.themeChoice === mode ? 'true' : 'false'}
                @click=${() => this.emitTheme(mode)}
              >
                ${mode[0].toUpperCase() + mode.slice(1)}
              </button>
            `
          )}
        </div>

        <span class="toolbar-spacer"></span>

        ${canComment && pendingCount > 0
          ? html`<sl-button
              size="small"
              variant="primary"
              ?disabled=${this.busy}
              @click=${() => void this.submitPending()}
            >
              Submit ${pendingCount}
            </sl-button>`
          : nothing}

        <sl-button size="small" variant="default" @click=${this.emitCollapse}
          >Close review</sl-button
        >
      </div>

      <scion-review-note-dialog
        ?mentionsEnabled=${this.mentionsEnabled}
        .agents=${this.agents}
        .members=${this.members}
      ></scion-review-note-dialog>
      <scion-review-submit-dialog></scion-review-submit-dialog>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-html-review-panel': ScionHtmlReviewPanel;
  }
}
