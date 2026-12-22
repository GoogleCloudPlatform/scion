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
 * Lazy-loaded Voice Mode Blank Composer (<scion-voice-blank-composer>).
 *
 * Opened ONLY on explicit user click (toolbar "Compose message" or a content-free
 * Hub composer offer card). Reads authorized agents from GET /api/v1/agents with
 * zero preselection and zero invented text, enforces MAX_DRAFT_BODY_BYTES UTF-8
 * bytes with zero silent truncation, and emits submit/cancel events handled by
 * VoiceController over the Voice WebSocket (never REST /api/v1/delegate/messages).
 */

import { LitElement, html, css, nothing, type PropertyValues, type TemplateResult } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';
import { apiFetch } from '../../client/api.js';
import { MAX_DRAFT_BODY_BYTES, utf8ByteLength } from '../../client/voice-protocol.js';
import type { VoiceComposerMachineState } from '../../client/voice-draft-reducer.js';
import { formatNumber } from '../../utils/format-number.js';

export interface ComposerAgentOption {
  readonly id: string;
  readonly name: string;
  readonly projectLabel: string;
}

export interface ComposerSubmitDetail {
  readonly agentId: string;
  readonly body: string;
  readonly recipientLabel: string;
  readonly projectLabel: string;
  readonly offerDraftId?: string;
}

interface RawAgentItem {
  readonly id?: unknown;
  readonly name?: unknown;
  readonly projectSlug?: unknown;
  readonly project?: unknown;
  readonly projectId?: unknown;
}

function normalizeAgentList(payload: unknown): ComposerAgentOption[] {
  const rawList: unknown[] = Array.isArray(payload)
    ? payload
    : payload &&
        typeof payload === 'object' &&
        Array.isArray((payload as { agents?: unknown }).agents)
      ? ((payload as { agents: unknown[] }).agents ?? [])
      : [];

  const options: ComposerAgentOption[] = [];
  const seen = new Set<string>();
  for (const item of rawList) {
    if (!item || typeof item !== 'object') continue;
    const raw = item as RawAgentItem;
    const id = typeof raw.id === 'string' ? raw.id.trim() : '';
    const name = typeof raw.name === 'string' ? raw.name.trim() : '';
    if (!id || !name || seen.has(id)) continue;
    seen.add(id);
    const projectLabel =
      (typeof raw.projectSlug === 'string' && raw.projectSlug.trim()) ||
      (typeof raw.project === 'string' && raw.project.trim()) ||
      (typeof raw.projectId === 'string' && raw.projectId.trim()) ||
      'Unknown project';
    options.push({ id, name, projectLabel });
  }
  return options;
}

async function fetchAuthorizedAgents(): Promise<ComposerAgentOption[]> {
  const res = await apiFetch('/api/v1/agents');
  if (!res.ok) {
    throw new Error(`Failed to load authorized agents (${res.status})`);
  }
  const data: unknown = await res.json();
  return normalizeAgentList(data);
}

@customElement('scion-voice-blank-composer')
export class ScionVoiceBlankComposer extends LitElement {
  @property({ attribute: false })
  composer!: VoiceComposerMachineState;

  @property({ type: Boolean })
  connected = false;

  @property({ type: Boolean })
  draftGranted = false;

  /** Injectable read-only loader seam for tests; defaults to GET /api/v1/agents. */
  @property({ attribute: false })
  loadAgents: (() => Promise<readonly ComposerAgentOption[]>) | null = null;

  @state()
  private agents: readonly ComposerAgentOption[] = [];

  @state()
  private agentsState: 'idle' | 'loading' | 'ready' | 'error' = 'idle';

  @state()
  private selectedAgentId = '';

  @state()
  private draftBody = '';

  @state()
  private validationNotice = '';

  private loadToken = 0;

  static override styles = css`
    :host {
      display: block;
    }

    .composer-card {
      padding: 1rem;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-primary);
      background: var(--scion-surface);
      display: flex;
      flex-direction: column;
      gap: 0.75rem;
      color: var(--scion-text);
    }

    .composer-card[data-composer-phase='unconfirmed'] {
      border-color: var(--scion-danger-500);
    }

    .composer-card[data-composer-late-status='sent'] {
      border-color: var(--scion-success-500);
    }

    .composer-header {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      font-size: 0.9375rem;
      font-weight: 600;
      margin: 0;
    }

    .composer-header > sl-icon {
      flex-shrink: 0;
      font-size: 1rem;
    }

    .composer-field {
      display: flex;
      flex-direction: column;
      gap: 0.375rem;
    }

    .composer-label {
      font-size: 0.8125rem;
      font-weight: 600;
      color: var(--scion-text);
    }

    .composer-select,
    .composer-textarea {
      width: 100%;
      box-sizing: border-box;
      padding: 0.5rem 0.625rem;
      border-radius: var(--scion-radius-sm);
      border: 1px solid var(--scion-border);
      background: var(--scion-bg-subtle);
      color: var(--scion-text);
      font: inherit;
      font-size: 0.875rem;
    }

    .composer-textarea {
      min-height: 5.5rem;
      resize: vertical;
      line-height: 1.45;
    }

    .composer-select:focus,
    .composer-textarea:focus,
    .action-btn:focus {
      outline: 2px solid var(--scion-primary);
      outline-offset: 2px;
    }

    .composer-meta-row {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      justify-content: space-between;
      gap: 0.5rem;
      font-size: 0.75rem;
      color: var(--scion-text-muted);
    }

    .byte-counter[data-over-limit='true'] {
      color: var(--scion-danger-600);
      font-weight: 600;
    }

    .composer-preview {
      margin: 0;
      padding: 0.5rem 0.75rem;
      border-radius: var(--scion-radius-sm);
      border: 1px solid var(--scion-border);
      background: var(--scion-bg-subtle);
      font-size: 0.8125rem;
      line-height: 1.45;
      white-space: pre-wrap;
      overflow-wrap: anywhere;
    }

    .composer-notice {
      margin: 0;
      padding: 0.5rem 0.75rem;
      border-radius: var(--scion-radius-sm);
      border: 1px solid var(--scion-warning-500);
      background: var(--scion-bg-subtle);
      color: var(--scion-warning-600);
      font-size: 0.8125rem;
    }

    .composer-notice[data-tone='danger'] {
      border-color: var(--scion-danger-500);
      color: var(--scion-danger-600);
    }

    .composer-notice[data-tone='success'] {
      border-color: var(--scion-success-500);
      color: var(--scion-text);
    }

    .composer-helper {
      margin: 0;
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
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
      text-decoration: none;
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

    .sending-spinner {
      display: inline-block;
      width: 0.875rem;
      height: 0.875rem;
      border: 2px solid var(--scion-border);
      border-top-color: var(--scion-primary);
      border-radius: var(--scion-radius-full);
      animation: scion-composer-spin 0.8s linear infinite;
    }

    @keyframes scion-composer-spin {
      to {
        transform: rotate(360deg);
      }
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

    @media (prefers-reduced-motion: reduce) {
      .sending-spinner {
        display: none;
        animation: none;
      }
    }
  `;

  override connectedCallback(): void {
    super.connectedCallback();
    if (this.composer && this.composer.phase === 'open') {
      void this.refreshAgents();
    }
  }

  protected override willUpdate(changed: PropertyValues<this>): void {
    if (!changed.has('composer') || !this.composer) return;
    const prev = changed.get('composer');
    const next = this.composer;

    if (next.phase === 'open' && prev?.phase !== 'open') {
      if (prev?.phase === 'submitting') {
        // Returning from a denied submit: preserve user's entered text and selection so they can adjust.
        this.selectedAgentId = next.agentId;
        this.draftBody = next.body;
      } else {
        // Fresh open: strictly blank — zero preselection, zero invented text.
        this.selectedAgentId = '';
        this.draftBody = '';
        this.validationNotice = '';
      }
      void this.refreshAgents();
    }
  }

  protected override updated(changed: PropertyValues<this>): void {
    if (!changed.has('composer') || !this.composer) return;
    const prev = changed.get('composer');
    const next = this.composer;
    if (next.phase === 'open' && prev?.phase !== 'open' && prev?.phase !== 'submitting') {
      this.shadowRoot?.querySelector<HTMLElement>('[data-composer-recipient]')?.focus();
    }
  }

  async refreshAgents(): Promise<void> {
    const token = ++this.loadToken;
    this.agentsState = 'loading';
    try {
      const loader = this.loadAgents ?? fetchAuthorizedAgents;
      const list = await loader();
      if (token !== this.loadToken) return;
      this.agents = list;
      this.agentsState = 'ready';
      // Never auto-preselect a recipient; if a previously selected agent disappeared, clear it.
      if (this.selectedAgentId && !list.some((a) => a.id === this.selectedAgentId)) {
        this.selectedAgentId = '';
      }
    } catch {
      if (token !== this.loadToken) return;
      this.agents = [];
      this.agentsState = 'error';
    }
  }

  private selectedAgent(): ComposerAgentOption | undefined {
    if (!this.selectedAgentId) return undefined;
    return this.agents.find((a) => a.id === this.selectedAgentId);
  }

  private readonly handleKeyDown = (e: KeyboardEvent): void => {
    if (e.key === 'Escape') {
      e.preventDefault();
      this.emitCancel();
    }
  };

  private readonly handleRecipientChange = (e: Event): void => {
    const select = e.target as HTMLSelectElement;
    this.selectedAgentId = select.value;
    this.validationNotice = '';
  };

  private readonly handleBodyInput = (e: Event): void => {
    const textarea = e.target as HTMLTextAreaElement;
    this.draftBody = textarea.value;
    this.validationNotice = '';
  };

  private emitCancel(): void {
    this.dispatchEvent(
      new CustomEvent('voice-composer-cancel', {
        bubbles: true,
        composed: true,
      })
    );
  }

  private readonly handleSubmitClick = (): void => {
    if (!this.composer || this.composer.phase !== 'open') return;
    if (!this.connected || !this.draftGranted) {
      this.validationNotice = !this.connected
        ? 'Not connected. Activate the microphone to connect before sending.'
        : "Draft review isn't available here. Sending requires an updated Hub.";
      return;
    }
    const agent = this.selectedAgent();
    if (!agent) {
      this.validationNotice = 'Choose an authorized recipient before sending.';
      return;
    }
    const body = this.draftBody;
    if (!body.trim()) {
      this.validationNotice = 'Enter a message before sending.';
      return;
    }
    const bytes = utf8ByteLength(body);
    if (bytes > MAX_DRAFT_BODY_BYTES) {
      this.validationNotice = `Message exceeds the ${formatNumber(MAX_DRAFT_BODY_BYTES)}-byte limit (${formatNumber(bytes)} / ${formatNumber(MAX_DRAFT_BODY_BYTES)} bytes). Shorten the message before sending.`;
      return;
    }
    this.validationNotice = '';
    this.dispatchEvent(
      new CustomEvent<ComposerSubmitDetail>('voice-composer-submit', {
        detail: {
          agentId: agent.id,
          body,
          recipientLabel: agent.name,
          projectLabel: agent.projectLabel,
          ...(this.composer.offerDraftId ? { offerDraftId: this.composer.offerDraftId } : {}),
        },
        bubbles: true,
        composed: true,
      })
    );
  };

  private conversationHref(agentId: string): string {
    return agentId ? `/agents/${encodeURIComponent(agentId)}` : '/chat';
  }

  override render(): TemplateResult {
    const composer = this.composer;
    if (!composer || composer.phase === 'closed') return html``;

    const bytes = utf8ByteLength(this.draftBody);
    const overLimit = bytes > MAX_DRAFT_BODY_BYTES;
    const selected = this.selectedAgent();
    const isSubmitting = composer.phase === 'submitting';
    const isUnconfirmed = composer.phase === 'unconfirmed';
    const lateStatus = composer.lateStatus ?? 'delivery_unconfirmed';
    const canSend =
      composer.phase === 'open' &&
      this.connected &&
      this.draftGranted &&
      Boolean(selected) &&
      this.draftBody.trim().length > 0 &&
      !overLimit;

    const activeNotice = this.validationNotice || composer.notice || '';
    const noticeTone =
      overLimit || isUnconfirmed || composer.errorCode === 'unavailable' ? 'danger' : 'warning';
    const unconfirmedHeading =
      lateStatus === 'sent'
        ? 'Sent'
        : lateStatus === 'not_sent'
          ? 'Not sent'
          : 'Delivery unconfirmed';
    const unconfirmedIcon =
      lateStatus === 'sent'
        ? 'check-circle'
        : lateStatus === 'not_sent'
          ? 'x-circle'
          : 'exclamation-triangle';
    const unconfirmedNoticeTone = lateStatus === 'sent' ? 'success' : 'danger';
    const unconfirmedNoticeText =
      lateStatus === 'sent'
        ? composer.notice || 'Sent.'
        : lateStatus === 'not_sent'
          ? composer.notice || 'Not sent.'
          : composer.notice || 'Delivery unconfirmed. It may or may not have been sent.';
    const unconfirmedHelperText =
      lateStatus === 'sent'
        ? 'Confirmed after timeout. No resend was performed.'
        : lateStatus === 'not_sent'
          ? 'This message was not sent. No automatic retry was performed.'
          : 'No automatic retry was performed. Open the conversation to check whether the message arrived.';

    return html`
      <section
        class="composer-card"
        aria-labelledby="voice-composer-heading"
        data-composer-card
        data-composer-phase=${composer.phase}
        data-composer-late-status=${isUnconfirmed ? lateStatus : nothing}
        @keydown=${this.handleKeyDown}
      >
        <h3 class="composer-header" id="voice-composer-heading" data-composer-heading>
          ${isSubmitting
            ? html`<span class="sending-spinner" data-composer-spinner aria-hidden="true"></span>`
            : html`<sl-icon
                name=${isUnconfirmed ? unconfirmedIcon : 'pencil-square'}
                aria-hidden="true"
              ></sl-icon>`}
          <span>
            ${isSubmitting
              ? 'Sending composed message…'
              : isUnconfirmed
                ? unconfirmedHeading
                : 'Compose message'}
          </span>
        </h3>

        ${isUnconfirmed
          ? html`
              <p
                class="composer-notice"
                data-tone=${unconfirmedNoticeTone}
                role="status"
                aria-live="polite"
                data-composer-notice
              >
                ${unconfirmedNoticeText}
              </p>
              <p class="composer-preview" data-composer-summary>
                To:
                ${composer.recipientLabel}${composer.projectLabel
                  ? ` · ${composer.projectLabel}`
                  : ''}
                Message: ${composer.body}
              </p>
              <p class="composer-helper">${unconfirmedHelperText}</p>
              <div class="composer-actions">
                ${lateStatus !== 'not_sent'
                  ? html`
                      <a
                        class="action-btn action-btn--primary"
                        href=${this.conversationHref(composer.agentId)}
                        data-composer-open-conversation
                      >
                        Open conversation
                      </a>
                    `
                  : nothing}
                <button
                  type="button"
                  class="action-btn"
                  data-composer-dismiss
                  data-composer-cancel
                  @click=${(): void => this.emitCancel()}
                >
                  Dismiss
                </button>
              </div>
            `
          : html`
              <div class="composer-field">
                <label class="composer-label" for="voice-composer-recipient">
                  Authorized recipient
                </label>
                <select
                  id="voice-composer-recipient"
                  class="composer-select"
                  data-composer-recipient
                  .value=${this.selectedAgentId}
                  ?disabled=${isSubmitting}
                  @change=${this.handleRecipientChange}
                >
                  <option value="" ?selected=${this.selectedAgentId === ''}>
                    ${this.agentsState === 'loading'
                      ? 'Loading authorized agents…'
                      : this.agentsState === 'error'
                        ? "Couldn't load authorized agents"
                        : this.agents.length === 0 && this.agentsState === 'ready'
                          ? 'No authorized agents available'
                          : 'Choose an authorized agent…'}
                  </option>
                  ${this.agents.map(
                    (agent) => html`
                      <option value=${agent.id} ?selected=${this.selectedAgentId === agent.id}>
                        ${agent.name} · ${agent.projectLabel}
                      </option>
                    `
                  )}
                </select>
                ${this.agentsState === 'error'
                  ? html`
                      <p class="composer-helper" role="status" data-composer-agents-error>
                        Couldn't load authorized agents.
                        <button
                          type="button"
                          class="action-btn"
                          data-composer-agents-retry
                          @click=${(): void => {
                            void this.refreshAgents();
                          }}
                        >
                          Retry
                        </button>
                      </p>
                    `
                  : nothing}
              </div>

              <div class="composer-field">
                <label class="composer-label" for="voice-composer-body">Message</label>
                <textarea
                  id="voice-composer-body"
                  class="composer-textarea"
                  data-composer-body
                  placeholder="Write your message…"
                  .value=${this.draftBody}
                  ?disabled=${isSubmitting}
                  aria-describedby="voice-composer-byte-count"
                  @input=${this.handleBodyInput}
                ></textarea>
                <div class="composer-meta-row">
                  <span
                    id="voice-composer-byte-count"
                    class="byte-counter"
                    data-composer-byte-count
                    data-over-limit=${overLimit ? 'true' : 'false'}
                  >
                    ${formatNumber(bytes)} / ${formatNumber(MAX_DRAFT_BODY_BYTES)} bytes
                  </span>
                  ${selected
                    ? html`
                        <span data-composer-selected-destination>
                          Destination: <strong>${selected.name}</strong> · ${selected.projectLabel}
                        </span>
                      `
                    : html`<span>No recipient selected</span>`}
                </div>
              </div>

              ${overLimit
                ? html`
                    <p class="composer-notice" data-tone="danger" role="alert" data-composer-error>
                      Message exceeds the ${formatNumber(MAX_DRAFT_BODY_BYTES)}-byte limit
                      (${formatNumber(bytes)} / ${formatNumber(MAX_DRAFT_BODY_BYTES)} bytes).
                      Shorten the message before sending.
                    </p>
                  `
                : activeNotice
                  ? html`
                      <p
                        class="composer-notice"
                        data-tone=${noticeTone}
                        role="alert"
                        data-composer-notice
                      >
                        ${activeNotice}
                      </p>
                    `
                  : nothing}

              <div class="composer-actions">
                <button
                  type="button"
                  class="action-btn action-btn--primary"
                  data-composer-send
                  aria-disabled=${canSend ? nothing : 'true'}
                  @click=${this.handleSubmitClick}
                >
                  ${isSubmitting
                    ? html`Sending…`
                    : html`<sl-icon name="send" aria-hidden="true"></sl-icon> Send`}
                </button>
                <button
                  type="button"
                  class="action-btn"
                  data-composer-cancel
                  @click=${(): void => this.emitCancel()}
                >
                  ${isSubmitting ? 'Stop waiting' : 'Cancel'}
                </button>
              </div>
            `}
      </section>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-voice-blank-composer': ScionVoiceBlankComposer;
  }
}
