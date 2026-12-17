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
 * floating bottom toolbar (ptone/scion#11659, Phase 1 ptone/scion#11944).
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
  HTMLChangesSubscription,
  HTMLDiscussionResponse,
  HTMLPendingItem,
  HTMLReviewTarget,
  HTMLThreadDetailResponse,
  HTMLThreadSummaryDTO,
} from '../../client/artifacts-html.js';
import type { HTMLReviewThemeChoice, HTMLSelectionEvent } from './html-review-bridge.js';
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

@customElement('scion-html-review-panel')
export class ScionHtmlReviewPanel extends LitElement {
  @property({ type: String }) artifactId = '';
  @property({ type: Number }) viewedSeq = 0;
  @property({ type: String }) ownerLabel = 'the artifact owner';
  @property({ type: Boolean }) armed = false;
  @property({ type: String }) themeChoice: HTMLReviewThemeChoice = 'system';
  @property({ type: Boolean }) mentionsEnabled = false;
  @property({ attribute: false }) agents: Agent[] = [];
  @property({ attribute: false }) members: MentionMember[] = [];

  @state() private loading = true;
  @state() private error = '';
  @state() private reconnecting = false;
  @state() private discussion: HTMLDiscussionResponse | null = null;
  @state() private pendingItems: HTMLPendingItem[] = [];
  @state() private activeThread: HTMLThreadDetailResponse | null = null;
  @state() private busy = false;
  @state() private notice = '';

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
      margin: 0;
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
    .card-head {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 0.5rem;
      font-size: 0.75rem;
      color: var(--scion-text-muted);
    }
    .card-target {
      font-weight: 600;
      color: var(--scion-text);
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
      this.teardownLive();
      void this.refreshAll(true);
    }
  }

  /** Called by artifact-detail when the sandboxed iframe reports a tagged element selection. */
  async handleFrameSelection(sel: HTMLSelectionEvent): Promise<void> {
    if (!this.discussion?.allowedActions.canComment) return;
    const target = this.findTarget(sel.tag, sel.file);
    if (!target) {
      this.notice = 'That element does not have a validated review tag in scion-review.json.';
      return;
    }
    if (this.pendingItems.length >= 1) {
      this.notice = 'Phase 1 supports one pending comment at a time. Submit or discard it first.';
      return;
    }
    await this.composeNewRoot(target, sel.excerpt);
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

  private async composeNewRoot(target: HTMLReviewTarget, excerpt: string): Promise<void> {
    if (!this.noteDialog) return;
    const res = await this.noteDialog.askHTML({
      title: 'Add comment',
      targetBadge: `Follows this element · ${target.label}`,
      quote: excerpt || undefined,
      context: target.file,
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
        anchor: {
          kind: 'element',
          file: target.file,
          tag: target.tag,
          label: target.label,
          excerpt,
        },
        body: res.body.trim(),
      });
      this.pendingItems = [...this.pendingItems, saved];
      this.notice = 'Saved privately (Pending · only you).';
    } catch (err) {
      this.error = err instanceof Error ? err.message : 'Could not save comment';
    } finally {
      this.busy = false;
    }
  }

  private async composeReply(thread: HTMLThreadDetailResponse): Promise<void> {
    if (!this.noteDialog || !this.discussion?.allowedActions.canComment) return;
    if (this.pendingItems.length >= 1) {
      this.notice = 'Phase 1 supports one pending item at a time. Submit or discard it first.';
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
    const res = await this.noteDialog.askHTML({
      title: 'Edit pending comment',
      targetBadge: item.anchor?.label
        ? `Follows this element · ${item.anchor.label}`
        : 'Pending reply',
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
          targetLabel: item.anchor?.label || item.anchor?.tag || item.initialAnchor.file,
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

  private async openThread(summary: HTMLThreadSummaryDTO): Promise<void> {
    this.emitLocate(summary.followingTag || summary.anchor.tag || '', true);
    try {
      this.activeThread = await getHTMLThread(this.artifactId, summary.id, this.viewedSeq);
    } catch (err) {
      this.error = err instanceof Error ? err.message : 'Could not open thread';
    }
  }

  private emitLocate(tag: string, scrollIntoView = false): void {
    this.dispatchEvent(
      new CustomEvent('html-review-locate', {
        detail: { tag, scrollIntoView },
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

  private renderPendingSection(): TemplateResult | typeof nothing {
    if (this.pendingItems.length === 0) return nothing;
    return html`
      <p class="section-label">Pending · only you (${this.pendingItems.length})</p>
      ${this.pendingItems.map(
        (p) => html`
          <div class="card pending" data-pending-id=${p.id}>
            <div class="card-head">
              <span class="card-target">
                ${p.threadId ? 'Pending reply' : p.anchor?.label || p.anchor?.tag || 'Element'}
              </span>
              <span>Pending · only you</span>
            </div>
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
        `
      )}
    `;
  }

  private renderThreadDetail(t: HTMLThreadDetailResponse): TemplateResult {
    return html`
      <div class="card-actions">
        <sl-button
          size="small"
          variant="text"
          @click=${() => {
            this.activeThread = null;
            this.emitLocate('');
          }}
        >
          ← All threads
        </sl-button>
      </div>
      <div class="card">
        <div class="card-head">
          <span class="card-target">${t.anchor.label || t.anchor.tag || t.anchor.file}</span>
          <span>Follows this element · v${t.originalSeq}</span>
        </div>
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

  override render(): TemplateResult {
    const canComment = Boolean(this.discussion?.allowedActions.canComment);
    const pendingCount = this.pendingItems.length;
    return html`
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
        ${this.renderPendingSection()}
        ${this.loading
          ? html`<sl-spinner></sl-spinner>`
          : this.activeThread
            ? this.renderThreadDetail(this.activeThread)
            : html`
                <p class="section-label">Open threads (${this.discussion?.threads.length ?? 0})</p>
                ${(this.discussion?.threads.length ?? 0) === 0
                  ? html`<p class="empty">
                      No comments yet.
                      ${canComment ? 'Right-click a tagged element or click Add comment.' : ''}
                    </p>`
                  : this.discussion!.threads.map(
                      (ts) => html`
                        <div
                          class="card"
                          data-thread-id=${ts.id}
                          @mouseenter=${() =>
                            this.emitLocate(ts.followingTag || ts.anchor.tag || '', false)}
                          @mouseleave=${() => this.emitLocate('', false)}
                        >
                          <button
                            type="button"
                            class="thread-btn"
                            @click=${() => void this.openThread(ts)}
                          >
                            <div class="card-head">
                              <span class="card-target">
                                ${ts.anchor.label || ts.anchor.tag || ts.anchor.file}
                              </span>
                              <span
                                >${ts.replyCount} ${ts.replyCount === 1 ? 'reply' : 'replies'}</span
                              >
                            </div>
                            <div class="card-body">${ts.root.body}</div>
                          </button>
                        </div>
                      `
                    )}
              `}
      </div>

      <div class="toolbar" role="toolbar" aria-label="HTML review toolbar">
        ${canComment
          ? html`<sl-button
              size="small"
              variant=${this.armed ? 'primary' : 'default'}
              ?disabled=${this.busy}
              @click=${this.emitToggleArm}
            >
              ${this.armed ? 'Click an element…' : 'Add comment'}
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
