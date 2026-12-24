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
 * Lazy-loaded Voice Mode Draft card (<scion-voice-draft-card>).
 *
 * Loaded dynamically from <scion-page-voice> on first draft so assets/main.js
 * never grows. Displays exact destination, project, and message body from Hub
 * draft.update snapshots with Send, Cancel, Check status, and Dismiss controls.
 */

import { LitElement, html, css, nothing, type PropertyValues, type TemplateResult } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';
import type { VoiceDraftRecord } from '../../client/voice-feed.js';

const SLOW_SEND_MS = 10_000;

export interface DraftActionDetail {
  readonly draftId: string;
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

  /** When true (continuity negotiated and not degraded), uses the unified post-30s unconfirmed copy. */
  @property({ type: Boolean })
  continuityActive = false;

  @state()
  private slowSending = false;

  @state()
  private politeAnnouncement = '';

  @state()
  private alertAnnouncement = '';

  private slowTimer: ReturnType<typeof setTimeout> | null = null;
  private userInitiatedSend = false;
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

    .action-btn[aria-disabled='true'] {
      opacity: 0.55;
      cursor: not-allowed;
    }

    .action-btn--primary {
      background: var(--scion-primary);
      border-color: var(--scion-primary);
      color: var(--scion-primary-text);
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

    .draft-status-notice {
      margin: 0;
      padding: 0.5rem 0.75rem;
      border-radius: var(--scion-radius-sm);
      border: 1px solid var(--scion-border);
      background: var(--scion-bg-subtle);
      color: var(--scion-text);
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
      this.syncAnnouncement(prev, next);
      this.syncSlowTimer(next);
    } else if (prev?.inlineRejection !== next.inlineRejection && next.inlineRejection) {
      this.politeAnnouncement = next.inlineRejection;
    } else if (prev?.statusNotice !== next.statusNotice && next.statusNotice) {
      this.politeAnnouncement = next.statusNotice;
    }
  }

  protected override updated(changed: PropertyValues<this>): void {
    if (!changed.has('draft') || !this.draft) return;
    const prev = changed.get('draft');
    const next = this.draft;

    // Never steal focus on initial arrival; never move focus on Hub-initiated cancel/supersede/withdraw
    // or disconnect/timeout transitions.
    const focusInside = this.focusWasInsideBeforeUpdate || this.isFocusInsideCard();
    if (next.inlineRejection && prev?.inlineRejection !== next.inlineRejection) {
      this.userInitiatedSend = false;
      this.userInitiatedCancel = false;
      if (focusInside) {
        this.focusSelector('[data-draft-rejection]');
      }
      return;
    }

    if (prev && prev.state !== next.state) {
      if (next.state === 'delivery_unconfirmed') {
        this.userInitiatedSend = false;
        this.userInitiatedCancel = false;
        return;
      }
      if (isTerminalState(next.state)) {
        if (next.state === 'canceled') {
          const isUserCancel =
            this.userInitiatedCancel ||
            next.cancelReason === 'user' ||
            Object.values(prev.pendingActions).some((a) => a.action === 'cancel');
          this.userInitiatedSend = false;
          this.userInitiatedCancel = false;
          if (focusInside && isUserCancel) {
            this.focusSelector('[data-draft-container]');
          }
          return;
        }
        if (next.state === 'accepted' || next.state === 'failed') {
          const isUserSendOrCheck =
            this.userInitiatedSend ||
            Object.values(prev.pendingActions).some(
              (a) => a.action === 'send' || a.action === 'check_status'
            );
          this.userInitiatedSend = false;
          this.userInitiatedCancel = false;
          if (focusInside && isUserSendOrCheck) {
            this.focusSelector('[data-draft-container]');
          }
          return;
        }
        this.userInitiatedSend = false;
        this.userInitiatedCancel = false;
      }
    }
  }

  private isFocusInsideCard(): boolean {
    try {
      const active = this.shadowRoot?.activeElement ?? null;
      return active !== null;
    } catch {
      return false;
    }
  }

  private focusSelector(selector: string): void {
    const el = this.shadowRoot?.querySelector<HTMLElement>(selector);
    el?.focus();
  }

  private hasPendingKind(draft: VoiceDraftRecord, kind: string): boolean {
    return Object.values(draft.pendingActions).some((a) => a.action === kind);
  }

  private syncSlowTimer(draft: VoiceDraftRecord): void {
    this.clearSlowTimer();
    if (draft.state !== 'sending') {
      this.slowSending = false;
      return;
    }
    this.slowSending = false;
    this.slowTimer = setTimeout(() => {
      this.slowTimer = null;
      if (this.draft?.state === 'sending') {
        this.slowSending = true;
      }
    }, SLOW_SEND_MS);
  }

  private clearSlowTimer(): void {
    if (this.slowTimer !== null) {
      clearTimeout(this.slowTimer);
      this.slowTimer = null;
    }
  }

  private syncAnnouncement(prev: VoiceDraftRecord | undefined, next: VoiceDraftRecord): void {
    if (!prev && next.state === 'draft') {
      this.politeAnnouncement = `Draft to ${next.recipientLabel} in ${next.projectLabel}. Not sent. Send, Cancel, or Dismiss available. Press Tab to review.`;
      this.alertAnnouncement = '';
      return;
    }
    if (!prev && next.state === 'composer') {
      this.politeAnnouncement = 'Nothing sent.';
      this.alertAnnouncement = '';
      return;
    }
    switch (next.state) {
      case 'composer':
        break;
      case 'draft':
        if (prev && next.revision > prev.revision) {
          this.politeAnnouncement = `Draft updated for ${next.recipientLabel} in ${next.projectLabel}.`;
        }
        break;
      case 'sending':
        this.politeAnnouncement = `Sending to ${next.recipientLabel} in ${next.projectLabel}.`;
        break;
      case 'accepted':
        this.politeAnnouncement = 'Sent.';
        break;
      case 'delivery_unconfirmed':
        this.alertAnnouncement = this.continuityActive
          ? 'Delivery unconfirmed. It may or may not have been sent. Check the conversation before sending again.'
          : 'Delivery unconfirmed. It may or may not have been sent.';
        break;
      case 'canceled':
        this.politeAnnouncement =
          next.cancelReason === 'superseded'
            ? 'Replaced by a newer draft. Nothing sent.'
            : next.cancelReason === 'withdrawn'
              ? 'Draft withdrawn. Nothing sent.'
              : 'Canceled. Nothing sent.';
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
    switch (draft.failureCode) {
      case 'rate_limited':
        return 'Not sent · Too many messages, try again shortly';
      case 'stale_destination':
        return 'Not sent · Recipient could not be matched';
      case 'denied':
        return 'Not sent · Send denied';
      default:
        return 'Not sent · Recipient unavailable';
    }
  }

  private statePresentation(draft: VoiceDraftRecord): {
    label: string;
    icon: string;
    tone: 'default' | 'warning' | 'danger' | 'muted';
  } {
    switch (draft.state) {
      case 'composer':
        return {
          label: 'Nothing sent',
          icon: 'chat-square-text',
          tone: 'muted',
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
          label: draft.projectLabel
            ? `Sent to ${draft.recipientLabel} · ${draft.projectLabel}`
            : `Sent to ${draft.recipientLabel}`,
          icon: 'check-circle',
          tone: 'default',
        };
      case 'delivery_unconfirmed':
        return {
          label: this.continuityActive
            ? 'Delivery unconfirmed. It may or may not have been sent. Check the conversation before sending again.'
            : 'Delivery unconfirmed. It may or may not have been sent.',
          icon: 'exclamation-triangle',
          tone: 'danger',
        };
      case 'canceled':
        return {
          label:
            draft.cancelReason === 'superseded'
              ? 'Replaced by a newer draft · Not sent'
              : draft.cancelReason === 'withdrawn'
                ? 'Withdrawn · Not sent'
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

  private emitAction(name: string): void {
    this.dispatchEvent(
      new CustomEvent<DraftActionDetail>(name, {
        detail: { draftId: this.draft.draftId },
        bubbles: true,
        composed: true,
      })
    );
  }

  private readonly handleSendClick = (): void => {
    if (
      this.draft.state !== 'draft' ||
      !this.draft.actions.includes('send') ||
      !this.draft.token ||
      this.hasPendingKind(this.draft, 'send') ||
      this.hasPendingKind(this.draft, 'cancel')
    ) {
      return;
    }
    this.userInitiatedSend = true;
    this.emitAction('voice-draft-send');
  };

  private readonly handleCancelClick = (): void => {
    const hasCancelToken = Boolean(
      this.draft.state === 'sending' ? this.draft.token || this.draft.cancelToken : this.draft.token
    );
    if (
      (this.draft.state !== 'draft' && this.draft.state !== 'sending') ||
      !hasCancelToken ||
      this.hasPendingKind(this.draft, 'cancel')
    ) {
      return;
    }
    this.userInitiatedCancel = true;
    this.emitAction('voice-draft-cancel');
  };

  private readonly handleCheckStatusClick = (): void => {
    if (
      this.draft.state !== 'delivery_unconfirmed' ||
      !this.draft.actions.includes('check_status') ||
      this.hasPendingKind(this.draft, 'check_status')
    ) {
      return;
    }
    this.emitAction('voice-draft-check-status');
  };

  private readonly handleComposeClick = (): void => {
    if (this.draft.state !== 'composer' || !this.draft.actions.includes('compose')) return;
    this.emitAction('voice-draft-compose');
  };

  private readonly handleDismissClick = (): void => {
    if (isTerminalState(this.draft.state)) return;
    this.emitAction('voice-draft-dismiss');
  };

  override render(): TemplateResult {
    const draft = this.draft;
    if (!draft) return html``;

    const pres = this.statePresentation(draft);
    const headingId = `draft-heading-${draft.draftId}`;
    const isSending = draft.state === 'sending';
    const isComposerOffer = draft.state === 'composer';
    const isTerminal = isTerminalState(draft.state);
    const hasSnapshot = Boolean(draft.recipientLabel || draft.projectLabel || draft.body);
    const sendPending = this.hasPendingKind(draft, 'send');
    const cancelPending = this.hasPendingKind(draft, 'cancel');
    const showSend =
      (draft.state === 'draft' && draft.actions.includes('send') && Boolean(draft.token)) ||
      (isSending && sendPending);
    const sendDisabled = isSending || sendPending || cancelPending;
    const showCancel =
      (draft.state === 'draft' && Boolean(draft.token)) ||
      (isSending && Boolean(draft.token || draft.cancelToken));
    const showCheckStatus =
      draft.state === 'delivery_unconfirmed' && draft.actions.includes('check_status');
    const checkStatusPending = this.hasPendingKind(draft, 'check_status');
    const showCompose = isComposerOffer && draft.actions.includes('compose');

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
            ? html`<span class="sending-spinner" data-draft-spinner aria-hidden="true"></span>`
            : html`<sl-icon name=${pres.icon} aria-hidden="true"></sl-icon>`}
          <span>${pres.label}</span>
        </div>

        ${isComposerOffer
          ? html`<p class="draft-helper" data-draft-composer-offer-note>
              Nothing was sent. Open the blank composer to choose an authorized recipient and write
              your message.
            </p>`
          : !hasSnapshot
            ? html`
                <p class="draft-helper" data-draft-generic-notice>
                  ${draft.state === 'delivery_unconfirmed'
                    ? 'Message details are unavailable in this session.'
                    : 'Message details are no longer available.'}
                </p>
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

                <p class="draft-body" data-draft-body>
                  <span class="draft-field-label">Message:</span> ${draft.body}
                </p>
              `}
        ${!isTerminal
          ? html`
              <div class="draft-actions">
                ${showSend
                  ? html`
                      <button
                        type="button"
                        class="action-btn action-btn--primary"
                        data-draft-send
                        aria-disabled=${sendDisabled ? 'true' : nothing}
                        @click=${this.handleSendClick}
                      >
                        ${isSending
                          ? html`${this.slowSending ? 'Still sending…' : 'Sending…'}`
                          : html`<sl-icon name="send" aria-hidden="true"></sl-icon> Send`}
                      </button>
                    `
                  : nothing}
                ${showCancel
                  ? html`
                      <button
                        type="button"
                        class="action-btn"
                        data-draft-cancel
                        aria-disabled=${cancelPending ? 'true' : nothing}
                        @click=${this.handleCancelClick}
                      >
                        ${cancelPending ? 'Canceling…' : 'Cancel'}
                      </button>
                    `
                  : nothing}
                ${showCheckStatus
                  ? html`
                      <button
                        type="button"
                        class="action-btn"
                        data-draft-check-status
                        aria-disabled=${checkStatusPending ? 'true' : nothing}
                        @click=${this.handleCheckStatusClick}
                      >
                        ${checkStatusPending
                          ? html`<span
                                class="sending-spinner"
                                data-draft-spinner
                                aria-hidden="true"
                              ></span>
                              Checking…`
                          : html`<sl-icon name="arrow-clockwise" aria-hidden="true"></sl-icon>
                              ${draft.statusNotice ? 'Check again' : 'Check status'}`}
                      </button>
                    `
                  : nothing}
                ${showCompose
                  ? html`
                      <button
                        type="button"
                        class="action-btn action-btn--primary"
                        data-draft-compose
                        @click=${this.handleComposeClick}
                      >
                        <sl-icon name="pencil-square" aria-hidden="true"></sl-icon>
                        Compose message
                      </button>
                    `
                  : nothing}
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
                Expires in about 2 minutes. Review the recipient, project, and message before
                sending.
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
        ${draft.statusNotice
          ? html`
              <p
                class="draft-status-notice"
                data-draft-status-notice
                role="status"
                aria-live="polite"
              >
                ${draft.statusNotice}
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
