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
 * Lazy-loaded Voice Mode Draft confirmation card (<scion-voice-draft-card>).
 *
 * Loaded dynamically from <scion-page-voice> on first draft so assets/main.js
 * never grows. Implements the exact copy, state machine presentation, keyboard
 * focus rules, live regions, reduced-motion, and narrow-width layout from
 * vm-pg-design §5.
 */

import { LitElement, html, css, nothing, type PropertyValues, type TemplateResult } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';
import type { VoiceDraftRecord } from '../../client/voice-feed.js';
import { MAX_DRAFT_BODY_BYTES, utf8ByteLength } from '../../client/voice-protocol.js';

const SLOW_SEND_MS = 10_000;

export interface DraftActionDetail {
  readonly draftId: string;
  readonly body?: string;
}

function isTerminalState(state: VoiceDraftRecord['state']): boolean {
  return (
    state === 'accepted' ||
    state === 'canceled' ||
    state === 'expired' ||
    state === 'failed' ||
    state === 'unavailable'
  );
}

@customElement('scion-voice-draft-card')
export class ScionVoiceDraftCard extends LitElement {
  @property({ attribute: false })
  draft!: VoiceDraftRecord;

  @state()
  private editing = false;

  @state()
  private editBody = '';

  @state()
  private slowSending = false;

  @state()
  private politeAnnouncement = '';

  @state()
  private alertAnnouncement = '';

  private slowTimer: ReturnType<typeof setTimeout> | null = null;
  private awaitingEditSaveFocus = false;
  private userInitiatedCancel = false;
  private focusWasInsideBeforeUpdate = false;

  static override styles = css`
    :host {
      display: block;
    }

    .draft-card {
      padding: 1rem;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-border);
      background: var(--scion-surface);
      display: flex;
      flex-direction: column;
      gap: 0.75rem;
      color: var(--scion-text);
    }

    .draft-card:focus {
      outline: 2px solid var(--scion-primary);
      outline-offset: 2px;
    }

    .draft-card[data-draft-state='draft'] {
      border-color: var(--scion-warning-500);
    }

    .draft-card[data-draft-state='accepted'] {
      border-color: var(--scion-success-500);
    }

    .draft-card[data-draft-state='delivery_unconfirmed'],
    .draft-card[data-draft-state='failed'] {
      border-color: var(--scion-danger-500);
    }

    .draft-header {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      font-size: 0.9375rem;
      font-weight: 600;
      margin: 0;
    }

    .draft-header > sl-icon {
      flex-shrink: 0;
      font-size: 1rem;
    }

    .draft-header[data-tone='warning'] {
      color: var(--scion-warning-600);
    }

    .draft-header[data-tone='danger'] {
      color: var(--scion-danger-600);
    }

    .draft-header[data-tone='muted'] {
      color: var(--scion-text-muted);
    }

    .draft-meta {
      display: flex;
      flex-wrap: wrap;
      gap: 0.5rem 1.25rem;
      font-size: 0.875rem;
    }

    .draft-field-label {
      color: var(--scion-text-muted);
      font-weight: 500;
      margin-right: 0.25rem;
    }

    .draft-body {
      margin: 0;
      padding: 0.625rem 0.75rem;
      border-radius: var(--scion-radius-sm);
      border: 1px solid var(--scion-border);
      background: var(--scion-bg-subtle);
      font-size: 0.875rem;
      line-height: 1.45;
      white-space: pre-wrap;
      overflow-wrap: anywhere;
    }

    .edit-field {
      display: flex;
      flex-direction: column;
      gap: 0.375rem;
    }

    .edit-label {
      font-size: 0.8125rem;
      font-weight: 600;
      color: var(--scion-text);
    }

    .edit-textarea {
      width: 100%;
      min-height: 5rem;
      box-sizing: border-box;
      padding: 0.625rem 0.75rem;
      border-radius: var(--scion-radius-sm);
      border: 1px solid var(--scion-border);
      background: var(--scion-surface);
      color: var(--scion-text);
      font: inherit;
      font-size: 0.875rem;
      line-height: 1.45;
      resize: vertical;
    }

    .draft-actions {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0.5rem;
    }

    .action-btn {
      display: inline-flex;
      align-items: center;
      justify-content: center;
      gap: 0.375rem;
      padding: 0.5rem 0.875rem;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-border);
      background: var(--scion-surface);
      color: var(--scion-text);
      font: inherit;
      font-size: 0.875rem;
      font-weight: 500;
      cursor: pointer;
    }

    .action-btn-primary {
      border-color: var(--scion-primary);
      background: var(--scion-primary);
      color: var(--scion-surface);
    }

    .action-btn[aria-disabled='true'] {
      opacity: 0.55;
      cursor: not-allowed;
    }

    .draft-helper {
      margin: 0;
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
    }

    .draft-rejection {
      margin: 0;
      padding: 0.5rem 0.75rem;
      border-radius: var(--scion-radius-sm);
      border: 1px solid var(--scion-warning-500);
      background: var(--scion-bg-subtle);
      color: var(--scion-warning-600);
      font-size: 0.8125rem;
    }

    .draft-rejection:focus {
      outline: 2px solid var(--scion-primary);
      outline-offset: 2px;
    }

    .sending-spinner {
      display: inline-block;
      width: 0.875rem;
      height: 0.875rem;
      border: 2px solid var(--scion-border);
      border-top-color: var(--scion-primary);
      border-radius: var(--scion-radius-full);
      animation: scion-draft-spin 0.8s linear infinite;
    }

    @keyframes scion-draft-spin {
      to {
        transform: rotate(360deg);
      }
    }

    .sr-only {
      position: absolute;
      width: 1px;
      height: 1px;
      overflow: hidden;
      clip-path: inset(50%);
      white-space: nowrap;
    }

    @media (max-width: 600px) {
      .draft-actions {
        flex-direction: column;
        align-items: stretch;
      }

      .action-btn {
        width: 100%;
        min-height: 44px;
      }
    }

    @media (prefers-reduced-motion: reduce) {
      .sending-spinner {
        display: none;
        animation: none;
      }
    }
  `;

  override connectedCallback(): void {
    super.connectedCallback();
    if (this.draft) {
      this.syncAnnouncement(undefined, this.draft);
      this.syncSlowTimer(this.draft);
    }
  }

  override disconnectedCallback(): void {
    this.clearSlowTimer();
    super.disconnectedCallback();
  }

  protected override willUpdate(changed: PropertyValues<this>): void {
    this.focusWasInsideBeforeUpdate = this.isFocusInsideCard();
    if (!changed.has('draft') || !this.draft) return;
    const prev = changed.get('draft');
    const next = this.draft;

    if (prev?.state !== next.state || prev?.revision !== next.revision) {
      if (this.editing && (next.state !== 'draft' || next.revision !== prev?.revision)) {
        this.editing = false;
      }
      this.syncAnnouncement(prev, next);
      this.syncSlowTimer(next);
    } else if (prev?.inlineRejection !== next.inlineRejection && next.inlineRejection) {
      this.politeAnnouncement = next.inlineRejection;
    }
  }

  protected override updated(changed: PropertyValues<this>): void {
    if (!changed.has('draft') || !this.draft) return;
    const prev = changed.get('draft');
    const next = this.draft;

    // Focus transitions (§5.4): never focus on initial arrival; never leave focus on a removed node.
    const focusInside = this.focusWasInsideBeforeUpdate || this.isFocusInsideCard();
    if (
      this.awaitingEditSaveFocus &&
      prev &&
      next.revision > prev.revision &&
      next.state === 'draft'
    ) {
      this.awaitingEditSaveFocus = false;
      this.focusSelector('[data-draft-send]');
    } else if (
      next.inlineRejection &&
      prev?.inlineRejection !== next.inlineRejection &&
      focusInside
    ) {
      this.focusSelector('[data-draft-rejection]');
    } else if (
      prev &&
      prev.state !== 'canceled' &&
      next.state === 'canceled' &&
      focusInside &&
      (this.userInitiatedCancel ||
        next.cancelReason === 'user' ||
        Object.values(prev.pendingActions).some((a) => a.action === 'cancel'))
    ) {
      this.userInitiatedCancel = false;
      this.focusSelector('[data-draft-container]');
    } else if (prev && prev.state !== next.state && isTerminalState(next.state) && focusInside) {
      this.userInitiatedCancel = false;
      this.focusSelector('[data-draft-container]');
    }
  }

  private isFocusInsideCard(): boolean {
    const active = this.shadowRoot?.activeElement ?? null;
    return active !== null;
  }

  private focusSelector(selector: string): void {
    const el = this.shadowRoot?.querySelector<HTMLElement>(selector);
    el?.focus();
  }

  private hasAnyPending(draft: VoiceDraftRecord): boolean {
    return Object.keys(draft.pendingActions).length > 0;
  }

  private hasPendingKind(draft: VoiceDraftRecord, kind: string): boolean {
    return Object.values(draft.pendingActions).some((a) => a.action === kind);
  }

  private pendingSendTimestamp(draft: VoiceDraftRecord): number | undefined {
    for (const action of Object.values(draft.pendingActions)) {
      if (action.action === 'send') return action.sentAtMs;
    }
    return undefined;
  }

  private syncSlowTimer(draft: VoiceDraftRecord): void {
    this.clearSlowTimer();
    if (draft.state !== 'sending') {
      this.slowSending = false;
      return;
    }
    const sendStart = this.pendingSendTimestamp(draft);
    const elapsed = sendStart ? Date.now() - sendStart : 0;
    const remaining = Math.max(0, SLOW_SEND_MS - elapsed);
    if (remaining === 0) {
      this.slowSending = true;
      return;
    }
    this.slowSending = false;
    this.slowTimer = setTimeout(() => {
      this.slowTimer = null;
      if (this.draft?.state === 'sending') {
        this.slowSending = true;
      }
    }, remaining);
  }

  private clearSlowTimer(): void {
    if (this.slowTimer !== null) {
      clearTimeout(this.slowTimer);
      this.slowTimer = null;
    }
  }

  private syncAnnouncement(prev: VoiceDraftRecord | undefined, next: VoiceDraftRecord): void {
    if (!prev && next.state === 'draft') {
      this.politeAnnouncement = `Draft to ${next.recipientLabel} in ${next.projectLabel}. Not sent. Send, Edit or Cancel available. Press Tab to review.`;
      this.alertAnnouncement = '';
      return;
    }
    if (!prev && next.state === 'composer') {
      this.politeAnnouncement =
        'Nothing sent. Choose Compose message to pick an authorized recipient and write your message.';
      this.alertAnnouncement = '';
      return;
    }
    switch (next.state) {
      case 'composer':
        break;
      case 'draft':
        if (prev && next.revision > prev.revision) {
          this.politeAnnouncement = `Draft updated. Ready to send to ${next.recipientLabel} in ${next.projectLabel}.`;
        }
        break;
      case 'sending':
        this.politeAnnouncement = `Sending to ${next.recipientLabel} in ${next.projectLabel}.`;
        break;
      case 'accepted':
        this.politeAnnouncement = 'Sent.';
        break;
      case 'delivery_unconfirmed':
        this.alertAnnouncement = 'Delivery unconfirmed. It may or may not have been sent.';
        break;
      case 'canceled':
        this.politeAnnouncement = 'Canceled. Nothing sent.';
        break;
      case 'expired':
        this.politeAnnouncement = 'Draft expired. Nothing sent.';
        break;
      case 'failed':
        this.alertAnnouncement = this.failureHeading(next);
        break;
      case 'unavailable':
        this.politeAnnouncement = 'Not sent. This draft is no longer available.';
        break;
    }
  }

  private failureHeading(draft: VoiceDraftRecord): string {
    if (draft.failureCode === 'rate_limited') {
      return 'Not sent · Too many messages, try again shortly';
    }
    return 'Not sent · Recipient unavailable';
  }

  private statePresentation(draft: VoiceDraftRecord): {
    label: string;
    icon: string;
    tone: 'default' | 'warning' | 'danger' | 'muted';
  } {
    if (this.editing && draft.state === 'draft') {
      return { label: 'Draft · Not sent (editing)', icon: 'pencil-square', tone: 'warning' };
    }
    switch (draft.state) {
      case 'composer':
        return {
          label: 'Compose a message · Nothing sent',
          icon: 'chat-square-text',
          tone: 'default',
        };
      case 'draft':
        return { label: 'Draft · Not sent', icon: 'pencil-square', tone: 'warning' };
      case 'sending':
        return {
          label: this.slowSending ? 'Still sending…' : 'Sending…',
          icon: 'clock',
          tone: 'default',
        };
      case 'accepted':
        return {
          label: `Sent to ${draft.recipientLabel} · ${draft.projectLabel}`,
          icon: 'check-circle',
          tone: 'default',
        };
      case 'delivery_unconfirmed':
        return {
          label: 'Delivery unconfirmed. It may or may not have been sent.',
          icon: 'exclamation-triangle',
          tone: 'danger',
        };
      case 'canceled':
        return {
          label:
            draft.cancelReason === 'superseded'
              ? 'Replaced by a newer draft · Not sent'
              : 'Canceled · Not sent',
          icon: 'x-circle',
          tone: 'muted',
        };
      case 'expired':
        return { label: 'Expired · Not sent', icon: 'clock', tone: 'muted' };
      case 'failed':
        return { label: this.failureHeading(draft), icon: 'exclamation-triangle', tone: 'danger' };
      case 'unavailable':
        return {
          label: 'Not sent · This draft is no longer available',
          icon: 'slash-circle',
          tone: 'muted',
        };
    }
  }

  private emitAction(name: string, body?: string): void {
    this.dispatchEvent(
      new CustomEvent<DraftActionDetail>(name, {
        detail: { draftId: this.draft.draftId, ...(body !== undefined ? { body } : {}) },
        bubbles: true,
        composed: true,
      })
    );
  }

  private readonly handleSendClick = (): void => {
    if (this.draft.state !== 'draft' || this.hasAnyPending(this.draft)) return;
    this.emitAction('voice-draft-send');
    void this.updateComplete.then(() => this.focusSelector('[data-draft-container]'));
  };

  private readonly handleEditClick = (): void => {
    if (this.draft.state !== 'draft' || this.hasAnyPending(this.draft)) return;
    this.editing = true;
    this.editBody = this.draft.body;
    this.politeAnnouncement = 'Editing message.';
    void this.updateComplete.then(() => this.focusSelector('[data-draft-edit-input]'));
  };

  private readonly handleCancelClick = (): void => {
    // Cancel is allowed on draft even while editing or while an Edit is pending; blocked only if sending or a Cancel is already in flight.
    if (this.draft.state !== 'draft' || this.hasPendingKind(this.draft, 'cancel')) {
      return;
    }
    this.userInitiatedCancel = true;
    this.editing = false;
    this.emitAction('voice-draft-cancel');
  };

  private readonly handleSaveEdit = (): void => {
    const trimmed = this.editBody.trim();
    if (
      !trimmed ||
      utf8ByteLength(trimmed) > MAX_DRAFT_BODY_BYTES ||
      this.draft.state !== 'draft' ||
      this.hasAnyPending(this.draft)
    ) {
      return;
    }
    this.awaitingEditSaveFocus = true;
    this.emitAction('voice-draft-edit', trimmed);
  };

  private readonly handleDiscardEdit = (): void => {
    this.editing = false;
    this.editBody = this.draft.body;
    void this.updateComplete.then(() => this.focusSelector('[data-draft-edit]'));
  };

  private readonly handleEditKeyDown = (e: KeyboardEvent): void => {
    if (e.key === 'Escape') {
      e.preventDefault();
      e.stopPropagation();
      this.handleDiscardEdit();
    }
  };

  private readonly handleCheckStatusClick = (): void => {
    if (this.draft.state !== 'delivery_unconfirmed' || this.hasAnyPending(this.draft)) return;
    this.emitAction('voice-draft-check-status');
  };

  private readonly handleDismissClick = (): void => {
    this.emitAction('voice-draft-dismiss');
  };

  private readonly handleOpenComposerClick = (): void => {
    this.emitAction('voice-draft-open-composer');
  };

  override render(): TemplateResult {
    const draft = this.draft;
    if (!draft) return html``;

    const pres = this.statePresentation(draft);
    const headingId = `draft-heading-${draft.draftId}`;
    const isSending = draft.state === 'sending';
    const isComposerOffer = draft.state === 'composer';
    const actionsDisabled = isSending || this.hasAnyPending(draft);
    const showDraftControls = (draft.state === 'draft' && !this.editing) || isSending;

    return html`
      <div
        class="draft-card"
        role="group"
        aria-labelledby=${headingId}
        tabindex="-1"
        data-draft-container
        data-draft-card=${draft.draftId}
        data-draft-revision=${draft.revision}
        data-draft-state=${draft.state}
      >
        <div class="draft-header" id=${headingId} data-tone=${pres.tone} data-draft-heading>
          ${isSending
            ? html`<span class="sending-spinner" aria-hidden="true"></span>`
            : html`<sl-icon name=${pres.icon} aria-hidden="true"></sl-icon>`}
          <span>${pres.label}</span>
        </div>

        ${isComposerOffer
          ? html`
              <p class="draft-helper" data-draft-composer-offer-note>
                Nothing was sent. Open the blank composer to select an authorized recipient and
                write your message.
              </p>
              <div class="draft-actions">
                <button
                  type="button"
                  class="action-btn action-btn-primary"
                  data-draft-open-composer
                  @click=${this.handleOpenComposerClick}
                >
                  <sl-icon name="pencil-square" aria-hidden="true"></sl-icon>
                  Compose message
                </button>
                <button
                  type="button"
                  class="action-btn"
                  data-draft-dismiss
                  @click=${this.handleDismissClick}
                >
                  Dismiss
                </button>
              </div>
            `
          : html`
              <div class="draft-meta">
                <span data-draft-recipient>
                  <span class="draft-field-label">To:</span>
                  <strong>${draft.recipientLabel}</strong>
                </span>
                <span data-draft-project>
                  <span class="draft-field-label">Project:</span>
                  <span>${draft.projectLabel}</span>
                </span>
              </div>

              ${this.editing && draft.state === 'draft'
                ? (() => {
                    const editBytes = utf8ByteLength(this.editBody.trim());
                    const editTooLong = editBytes > MAX_DRAFT_BODY_BYTES;
                    return html`
                      <div class="edit-field">
                        <label class="edit-label" for=${`draft-body-${draft.draftId}`}
                          >Message</label
                        >
                        <textarea
                          id=${`draft-body-${draft.draftId}`}
                          class="edit-textarea"
                          data-draft-edit-input
                          .value=${this.editBody}
                          @input=${(e: Event): void => {
                            this.editBody = (e.target as HTMLTextAreaElement).value;
                          }}
                          @keydown=${this.handleEditKeyDown}
                        ></textarea>
                        <p class="draft-helper" data-draft-edit-byte-count>
                          ${editBytes} / ${MAX_DRAFT_BODY_BYTES} bytes
                        </p>
                        ${editTooLong
                          ? html`<p class="draft-rejection" role="alert" data-draft-edit-too-long>
                              Message exceeds the ${MAX_DRAFT_BODY_BYTES}-byte limit (${editBytes} /
                              ${MAX_DRAFT_BODY_BYTES} bytes). Shorten the message before saving.
                            </p>`
                          : nothing}
                      </div>
                      <div class="draft-actions">
                        <button
                          type="button"
                          class="action-btn action-btn-primary"
                          data-draft-save-edit
                          aria-disabled=${!this.editBody.trim() || editTooLong || actionsDisabled
                            ? 'true'
                            : nothing}
                          @click=${this.handleSaveEdit}
                        >
                          Save changes
                        </button>
                        <button
                          type="button"
                          class="action-btn"
                          data-draft-discard-edit
                          @click=${this.handleDiscardEdit}
                        >
                          Discard changes
                        </button>
                        <button
                          type="button"
                          class="action-btn"
                          data-draft-cancel
                          aria-disabled=${this.hasPendingKind(draft, 'cancel') ? 'true' : nothing}
                          @click=${this.handleCancelClick}
                        >
                          Cancel
                        </button>
                      </div>
                    `;
                  })()
                : html`
                    <p class="draft-body" data-draft-body>
                      <span class="draft-field-label">Message:</span> ${draft.body}
                    </p>
                  `}
            `}
        ${showDraftControls
          ? html`
              <div class="draft-actions">
                <button
                  type="button"
                  class="action-btn action-btn-primary"
                  data-draft-send
                  aria-disabled=${actionsDisabled ? 'true' : nothing}
                  @click=${this.handleSendClick}
                >
                  <sl-icon name="send" aria-hidden="true"></sl-icon>
                  Send
                </button>
                <button
                  type="button"
                  class="action-btn"
                  data-draft-edit
                  aria-disabled=${actionsDisabled ? 'true' : nothing}
                  @click=${this.handleEditClick}
                >
                  <sl-icon name="pencil" aria-hidden="true"></sl-icon>
                  Edit
                </button>
                <button
                  type="button"
                  class="action-btn"
                  data-draft-cancel
                  aria-disabled=${isSending || this.hasPendingKind(draft, 'cancel')
                    ? 'true'
                    : nothing}
                  @click=${this.handleCancelClick}
                >
                  Cancel
                </button>
              </div>
            `
          : nothing}
        ${draft.state === 'delivery_unconfirmed'
          ? html`
              <div class="draft-actions">
                <button
                  type="button"
                  class="action-btn action-btn-primary"
                  data-draft-check-status
                  aria-disabled=${this.hasAnyPending(draft) ? 'true' : nothing}
                  @click=${this.handleCheckStatusClick}
                >
                  <sl-icon name="arrow-clockwise" aria-hidden="true"></sl-icon>
                  Check status
                </button>
                <button
                  type="button"
                  class="action-btn"
                  data-draft-dismiss
                  @click=${this.handleDismissClick}
                >
                  Dismiss
                </button>
              </div>
            `
          : nothing}
        ${draft.state === 'draft'
          ? html`
              <p class="draft-helper" data-draft-helper>
                Expires in about 2 minutes. Check the recipient and message before sending.
              </p>
            `
          : nothing}
        ${draft.state === 'expired'
          ? html`
              <p class="draft-helper" data-draft-expired-note>
                Nothing was sent. Ask again by voice.
              </p>
            `
          : nothing}
        ${draft.inlineRejection
          ? html`
              <p
                class="draft-rejection"
                tabindex="-1"
                data-draft-rejection
                role="status"
                aria-live="polite"
              >
                ${draft.inlineRejection}
              </p>
            `
          : nothing}

        <span class="sr-only" role="status" aria-live="polite" data-draft-live-polite>
          ${this.politeAnnouncement}
        </span>
        <span class="sr-only" role="alert" data-draft-live-alert> ${this.alertAnnouncement} </span>
      </div>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-voice-draft-card': ScionVoiceDraftCard;
  }
}
