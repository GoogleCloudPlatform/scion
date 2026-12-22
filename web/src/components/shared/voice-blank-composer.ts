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
 * Lazy-loaded user-initiated blank message composer (<scion-voice-blank-composer>).
 *
 * Opened ONLY by explicit user action (never by silence, background noise, or
 * a model proposal). Provides an authorized recipient picker (no preselection,
 * fed from GET /api/v1/agents) and an empty editable message box (no invented
 * text), submitting through the Voice session's Hub-guarded compose action.
 */

import { LitElement, html, css, nothing, type TemplateResult } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';
import { apiFetch } from '../../client/api.js';
import type { ComposedSendResult } from '../../client/voice-controller.js';
import { MAX_DRAFT_BODY_BYTES, utf8ByteLength } from '../../client/voice-protocol.js';

export interface AuthorizedRecipientOption {
  readonly id: string;
  readonly name: string;
  readonly project: string;
}

export interface BlankComposerSubmitParams {
  readonly agentId: string;
  readonly body: string;
  readonly recipientLabel: string;
  readonly projectLabel?: string;
  readonly offerDraftId?: string;
}

export interface BlankComposerSentDetail {
  readonly requestId: string;
  readonly messageId: string;
  readonly recipient: string;
  readonly project?: string;
}

interface RawAgentItem {
  id?: string;
  name?: string;
  slug?: string;
  projectName?: string;
  projectSlug?: string;
  projectId?: string;
}

@customElement('scion-voice-blank-composer')
export class ScionVoiceBlankComposer extends LitElement {
  /** Submits the composed message over the Voice session (draft.action compose). */
  @property({ attribute: false })
  submitMessage: ((params: BlankComposerSubmitParams) => Promise<ComposedSendResult>) | null = null;

  /** Optional content-free composer offer draft_id being fulfilled by this submission. */
  @property({ type: String })
  offerDraftId = '';

  @state()
  private recipients: AuthorizedRecipientOption[] = [];

  @state()
  private loadingRecipients = false;

  @state()
  private loadError = '';

  @state()
  private selectedRecipientId = '';

  @state()
  private messageBody = '';

  @state()
  private submitting = false;

  @state()
  private submitError = '';

  @state()
  private unconfirmed = false;

  @state()
  private liveStatus = '';

  private submitSeq = 0;

  static override styles = css`
    :host {
      display: block;
    }

    .composer-card {
      padding: 1rem;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-border);
      background: var(--scion-surface);
      display: flex;
      flex-direction: column;
      gap: 0.75rem;
      color: var(--scion-text);
    }

    .composer-heading {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      margin: 0;
      font-size: 0.9375rem;
      font-weight: 600;
    }

    .composer-heading > sl-icon {
      flex-shrink: 0;
    }

    .field {
      display: flex;
      flex-direction: column;
      gap: 0.375rem;
    }

    .field-label {
      font-size: 0.8125rem;
      font-weight: 600;
      color: var(--scion-text);
    }

    .field-select,
    .field-textarea {
      width: 100%;
      box-sizing: border-box;
      padding: 0.5rem 0.75rem;
      border-radius: var(--scion-radius-sm);
      border: 1px solid var(--scion-border);
      background: var(--scion-surface);
      color: var(--scion-text);
      font: inherit;
      font-size: 0.875rem;
    }

    .field-textarea {
      min-height: 5rem;
      line-height: 1.45;
      resize: vertical;
    }

    .composer-actions {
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

    .composer-note {
      margin: 0;
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
    }

    .composer-error {
      margin: 0;
      padding: 0.5rem 0.75rem;
      border-radius: var(--scion-radius-sm);
      border: 1px solid var(--scion-danger-500);
      background: var(--scion-bg-subtle);
      color: var(--scion-danger-600);
      font-size: 0.8125rem;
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
      .composer-actions {
        flex-direction: column;
        align-items: stretch;
      }

      .action-btn {
        width: 100%;
        min-height: 44px;
      }
    }
  `;

  override connectedCallback(): void {
    super.connectedCallback();
    // Always start blank: no preselected recipient, no invented message text.
    this.selectedRecipientId = '';
    this.messageBody = '';
    this.submitError = '';
    void this.loadRecipients();
  }

  /** Moves focus to the recipient picker when opened by explicit user action. */
  focusRecipientPicker(): void {
    void this.updateComplete.then(() => {
      this.shadowRoot?.querySelector<HTMLElement>('[data-composer-recipient]')?.focus();
    });
  }

  async loadRecipients(): Promise<void> {
    if (this.loadingRecipients) return;
    this.loadingRecipients = true;
    this.loadError = '';
    try {
      const res = await apiFetch('/api/v1/agents', { suppressAccessDeniedToast: true });
      if (!res.ok) {
        this.loadError = "Couldn't load authorized recipients.";
        this.recipients = [];
        return;
      }
      const data = (await res.json()) as { agents?: RawAgentItem[] | null };
      const raw = Array.isArray(data?.agents) ? data.agents : [];
      this.recipients = raw
        .filter((a): a is RawAgentItem & { id: string } => typeof a?.id === 'string' && a.id !== '')
        .map((a) => ({
          id: a.id,
          name: a.name || a.slug || a.id,
          project: a.projectName || a.projectSlug || a.projectId || '',
        }));
    } catch {
      this.loadError = "Couldn't load authorized recipients.";
      this.recipients = [];
    } finally {
      this.loadingRecipients = false;
    }
  }

  private get bodyBytes(): number {
    return utf8ByteLength(this.messageBody.trim());
  }

  private get bodyTooLong(): boolean {
    return this.bodyBytes > MAX_DRAFT_BODY_BYTES;
  }

  private get canSend(): boolean {
    return (
      !this.submitting &&
      this.selectedRecipientId !== '' &&
      this.messageBody.trim().length > 0 &&
      !this.bodyTooLong &&
      this.recipients.some((r) => r.id === this.selectedRecipientId)
    );
  }

  private readonly handleSend = async (): Promise<void> => {
    if (!this.canSend || !this.submitMessage) return;
    const recipient = this.recipients.find((r) => r.id === this.selectedRecipientId);
    if (!recipient) return;

    const trimmedBody = this.messageBody.trim();
    if (!trimmedBody || utf8ByteLength(trimmedBody) > MAX_DRAFT_BODY_BYTES) return;

    const seq = ++this.submitSeq;
    this.submitting = true;
    this.submitError = '';
    this.unconfirmed = false;
    this.liveStatus = `Sending to ${recipient.name}.`;

    try {
      const result = await this.submitMessage({
        agentId: recipient.id,
        body: trimmedBody,
        recipientLabel: recipient.name,
        ...(recipient.project ? { projectLabel: recipient.project } : {}),
        ...(this.offerDraftId ? { offerDraftId: this.offerDraftId } : {}),
      });
      if (seq !== this.submitSeq) return;

      if (result.ok) {
        this.selectedRecipientId = '';
        this.messageBody = '';
        this.unconfirmed = false;
        this.liveStatus = `Sent to ${recipient.name}.`;
        this.dispatchEvent(
          new CustomEvent<BlankComposerSentDetail>('voice-composer-sent', {
            detail: {
              requestId: result.requestId,
              messageId: result.messageId,
              recipient: recipient.name,
              ...(recipient.project ? { project: recipient.project } : {}),
            },
            bubbles: true,
            composed: true,
          })
        );
        return;
      }

      if (result.code === 'rate_limited') {
        this.submitError = 'Not sent · Too many messages, try again shortly';
      } else if (result.code === 'too_long') {
        this.submitError = `Not sent · Message exceeds the ${MAX_DRAFT_BODY_BYTES}-byte limit.`;
      } else if (result.code === 'unavailable') {
        this.submitError = 'Not sent · Recipient unavailable';
      } else if (result.code === 'unsupported') {
        this.submitError = 'Not sent · Voice cannot send messages from this session.';
      } else if (result.code === 'stopped_waiting') {
        return;
      } else {
        this.unconfirmed = true;
        this.submitError = 'Delivery unconfirmed. It may or may not have been sent.';
      }
    } catch {
      if (seq !== this.submitSeq) return;
      this.unconfirmed = true;
      this.submitError = 'Delivery unconfirmed. It may or may not have been sent.';
    } finally {
      if (seq === this.submitSeq) {
        this.submitting = false;
      }
    }
  };

  private readonly handleCancel = (): void => {
    this.submitSeq++;
    this.submitting = false;
    this.unconfirmed = false;
    this.selectedRecipientId = '';
    this.messageBody = '';
    this.submitError = '';
    this.dispatchEvent(
      new CustomEvent('voice-composer-cancel', {
        bubbles: true,
        composed: true,
      })
    );
  };

  private readonly handleKeyDown = (e: KeyboardEvent): void => {
    if (e.key === 'Escape') {
      e.preventDefault();
      e.stopPropagation();
      this.handleCancel();
    }
  };

  override render(): TemplateResult {
    return html`
      <section
        class="composer-card"
        aria-labelledby="voice-composer-heading"
        data-voice-blank-composer
        @keydown=${this.handleKeyDown}
      >
        <h3 class="composer-heading" id="voice-composer-heading">
          <sl-icon name="chat-square-text" aria-hidden="true"></sl-icon>
          <span>Compose message</span>
        </h3>

        <p class="composer-note">
          Choose an authorized recipient and enter your message. Nothing is sent until you select
          Send.
        </p>

        ${this.loadError
          ? html`
              <div class="composer-error" role="alert" data-composer-load-error>
                ${this.loadError}
                <button
                  type="button"
                  class="action-btn"
                  data-composer-retry
                  @click=${(): void => {
                    void this.loadRecipients();
                  }}
                >
                  Retry
                </button>
              </div>
            `
          : nothing}

        <div class="field">
          <label class="field-label" for="voice-composer-recipient">Recipient</label>
          <select
            id="voice-composer-recipient"
            class="field-select"
            data-composer-recipient
            ?disabled=${this.loadingRecipients || this.submitting}
            .value=${this.selectedRecipientId}
            @change=${(e: Event): void => {
              this.selectedRecipientId = (e.target as HTMLSelectElement).value;
              this.submitError = '';
            }}
          >
            <option value="">
              ${this.loadingRecipients
                ? 'Loading authorized recipients…'
                : 'Select an authorized recipient…'}
            </option>
            ${this.recipients.map(
              (r) =>
                html`<option value=${r.id}>
                  ${r.project ? `${r.name} (${r.project})` : r.name}
                </option>`
            )}
          </select>
        </div>

        <div class="field">
          <label class="field-label" for="voice-composer-body">Message</label>
          <textarea
            id="voice-composer-body"
            class="field-textarea"
            data-composer-body
            placeholder="Write your message…"
            ?disabled=${this.submitting}
            .value=${this.messageBody}
            @input=${(e: Event): void => {
              this.messageBody = (e.target as HTMLTextAreaElement).value;
              this.submitError = '';
              this.unconfirmed = false;
            }}
          ></textarea>
          <p class="composer-note" data-composer-byte-count>
            ${this.bodyBytes} / ${MAX_DRAFT_BODY_BYTES} bytes
          </p>
        </div>

        ${this.bodyTooLong
          ? html`<p class="composer-error" role="alert" data-composer-length-error>
              Message exceeds the ${MAX_DRAFT_BODY_BYTES}-byte limit (${this.bodyBytes} /
              ${MAX_DRAFT_BODY_BYTES} bytes). Shorten the message before sending.
            </p>`
          : nothing}
        ${this.submitError
          ? html`<p class="composer-error" role="alert" data-composer-error>${this.submitError}</p>`
          : nothing}

        <div class="composer-actions">
          <button
            type="button"
            class="action-btn action-btn-primary"
            data-composer-send
            aria-disabled=${!this.canSend ? 'true' : nothing}
            @click=${(): void => {
              void this.handleSend();
            }}
          >
            <sl-icon name="send" aria-hidden="true"></sl-icon>
            ${this.submitting ? 'Sending…' : 'Send'}
          </button>
          <button type="button" class="action-btn" data-composer-cancel @click=${this.handleCancel}>
            ${this.submitting ? 'Stop waiting' : this.unconfirmed ? 'Dismiss' : 'Cancel'}
          </button>
        </div>
        ${this.submitting
          ? html`<p class="composer-note" data-composer-submitting-note role="status">
              Sending… Selecting Stop waiting closes this form, but the message may still be sent.
            </p>`
          : nothing}

        <span class="sr-only" role="status" aria-live="polite" data-composer-live>
          ${this.liveStatus}
        </span>
      </section>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-voice-blank-composer': ScionVoiceBlankComposer;
  }
}
