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
 * Voice Mode conversation page (<scion-page-voice>).
 *
 * View-only subscriber to the app-shell VoiceController singleton:
 * - Displays live voice status, pending reply cards, dispatch receipts,
 *   live captions, and errors.
 * - Microphone activation and connection status live in the single global
 *   toolbar control (<scion-header> / narrow phoneChrome); unmounting this
 *   view does not cancel an active toggle-talk turn.
 */

import { LitElement, html, css, nothing, type TemplateResult } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';
import type { PageData } from '../../shared/types.js';
import { VOICE_MIC_STATE_LABELS } from '../../client/voice-events.js';
import {
  getVoiceController,
  type VoiceController,
  type VoiceControllerState,
} from '../../client/voice-controller.js';
import type { ReplyCardMessage, ToolResultMessage } from '../../client/voice-protocol.js';

@customElement('scion-page-voice')
export class ScionPageVoice extends LitElement {
  @property({ type: Object })
  pageData: PageData | null = null;

  /** Injectable controller seam for unit tests; defaults to app-shell singleton. */
  @property({ attribute: false })
  controller: VoiceController | null = null;

  @state()
  private voiceState: VoiceControllerState = {
    micState: 'mic_off',
    connectionState: 'disconnected',
    localListening: false,
    activeTrigger: null,
    sessionId: null,
    epoch: 0,
    playbackActive: false,
    error: null,
    replyCards: [],
    hydration: 'idle',
    receipts: [],
    captions: [],
  };

  private unsubscribe: (() => void) | null = null;

  static override styles = css`
    :host {
      display: block;
      max-width: 960px;
      margin: 0 auto;
      padding: 1.5rem;
      color: var(--scion-text);
    }

    .voice-layout {
      display: grid;
      gap: 1.25rem;
    }

    .voice-card {
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      padding: 1.25rem;
    }

    .status-bar {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      justify-content: space-between;
      gap: 0.75rem;
    }

    .status-pills {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0.5rem;
    }

    .state-pill {
      display: inline-flex;
      align-items: center;
      gap: 0.375rem;
      padding: 0.25rem 0.75rem;
      border-radius: var(--scion-radius-full);
      border: 1px solid var(--scion-border);
      background: var(--scion-bg-subtle);
      color: var(--scion-text);
      font-size: 0.875rem;
      font-weight: 600;
    }

    .state-pill[data-state='on_device'] {
      border-color: var(--scion-warning-500);
      color: var(--scion-warning-600);
    }

    .state-pill[data-state='sending'] {
      border-color: var(--scion-danger-500);
      color: var(--scion-danger-600);
    }

    .conn-pill {
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
    }

    .secondary-button {
      display: inline-flex;
      align-items: center;
      gap: 0.375rem;
      padding: 0.5rem 0.875rem;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-border);
      background: var(--scion-surface);
      color: var(--scion-text);
      font-size: 0.875rem;
      font-weight: 500;
      cursor: pointer;
    }

    .secondary-button:disabled {
      opacity: 0.5;
      cursor: not-allowed;
    }

    .hint-text {
      margin: 0.75rem 0 0;
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
    }

    .error-banner {
      display: flex;
      align-items: flex-start;
      justify-content: space-between;
      gap: 0.75rem;
      padding: 0.875rem 1rem;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-danger-500);
      background: var(--scion-bg-subtle);
      color: var(--scion-danger-600);
      font-size: 0.875rem;
    }

    .section-heading {
      margin: 0 0 0.75rem;
      font-size: 0.9375rem;
      font-weight: 600;
      color: var(--scion-text);
    }

    .section-note {
      font-size: 0.75rem;
      font-weight: 400;
      color: var(--scion-text-muted);
      margin-left: 0.375rem;
    }

    .two-col {
      display: grid;
      grid-template-columns: repeat(auto-fit, minmax(280px, 1fr));
      gap: 1.25rem;
    }

    .item-list {
      display: flex;
      flex-direction: column;
      gap: 0.625rem;
      list-style: none;
      margin: 0;
      padding: 0;
    }

    .list-item {
      padding: 0.75rem;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-border);
      background: var(--scion-bg-subtle);
    }

    .item-meta {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      justify-content: space-between;
      gap: 0.5rem;
      font-size: 0.75rem;
      color: var(--scion-text-muted);
      margin-bottom: 0.25rem;
    }

    .item-body {
      margin: 0;
      font-size: 0.875rem;
      color: var(--scion-text);
    }

    .card-actions {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0.5rem;
      margin-top: 0.5rem;
    }

    .card-link {
      font-size: 0.8125rem;
      color: var(--scion-primary);
      text-decoration: none;
    }

    .empty-note {
      margin: 0;
      font-size: 0.875rem;
      color: var(--scion-text-muted);
    }
  `;

  private activeController(): VoiceController {
    return this.controller ?? getVoiceController();
  }

  override connectedCallback(): void {
    super.connectedCallback();
    const ctrl = this.activeController();
    this.unsubscribe = ctrl.subscribe((next) => {
      this.voiceState = next;
      for (const card of next.replyCards) {
        ctrl.markCardDisplayed(card.message_id);
      }
    });
    void ctrl.hydratePendingReplies();
  }

  override disconnectedCallback(): void {
    this.unsubscribe?.();
    this.unsubscribe = null;
    super.disconnectedCallback();
  }

  private renderConnectionLabel(): string {
    switch (this.voiceState.connectionState) {
      case 'connected':
        return 'Connected';
      case 'connecting':
        return 'Connecting…';
      default:
        return 'Disconnected';
    }
  }

  private renderReceipt(r: ToolResultMessage): TemplateResult {
    return html`
      <li class="list-item" data-receipt-outcome=${r.outcome}>
        <div class="item-meta">
          <strong>${r.outcome.toUpperCase()}</strong>
          ${r.project ? html`<span>${r.project}</span>` : nothing}
        </div>
        <p class="item-body">
          ${r.outcome === 'accepted'
            ? html`Delivered to <strong>${r.recipient}</strong> (${r.message_id})`
            : r.outcome === 'ambiguous'
              ? html`Multiple candidates:
                ${(r.candidates ?? [])
                  .map((c) => c.display_name || `${c.agent_id} (${c.project})`)
                  .join(', ')}`
              : r.reason || `Dispatch ${r.outcome}`}
        </p>
      </li>
    `;
  }

  private isSafeInAppLink(link: string | undefined): link is string {
    if (!link || !link.startsWith('/') || link.startsWith('//') || link.startsWith('/\\')) {
      return false;
    }
    try {
      const base =
        typeof window !== 'undefined' && window.location.origin !== 'null'
          ? window.location.origin
          : 'https://scion.local';
      return new URL(link, base).origin === base;
    } catch {
      return false;
    }
  }

  private renderCardStatusLabel(card: ReplyCardMessage, isConnected: boolean): string {
    switch (card.playback_state) {
      case 'playing':
        return isConnected ? 'Playing' : 'Interrupted';
      case 'interrupted':
        return 'Interrupted';
      case 'completed':
        return 'Played';
      case 'speech_failed':
        return 'Audio unavailable';
      case 'pending':
      case 'queued':
      default:
        return isConnected ? 'Ready' : 'Disconnected';
    }
  }

  private renderReplyCard(card: ReplyCardMessage): TemplateResult {
    const safeLink = this.isSafeInAppLink(card.link) ? card.link : null;
    const isConnected = this.voiceState.connectionState === 'connected';
    const statusLabel = this.renderCardStatusLabel(card, isConnected);
    return html`
      <li
        class="list-item"
        data-reply-card=${card.message_id}
        data-playback-state=${card.playback_state}
      >
        <div class="item-meta">
          <strong>${card.sender}</strong>
          <span>${card.project} · ${statusLabel}</span>
        </div>
        <p class="item-body">${card.summary}</p>
        <div class="card-actions">
          <button
            type="button"
            class="secondary-button"
            ?disabled=${!isConnected}
            @click=${(): void => this.activeController().selectCard(card.message_id)}
          >
            Play
          </button>
          <button
            type="button"
            class="secondary-button"
            ?disabled=${!isConnected}
            @click=${(): void => this.activeController().dismissCard(card.message_id)}
          >
            Dismiss
          </button>
          ${safeLink ? html`<a class="card-link" href=${safeLink}>Open thread</a>` : nothing}
        </div>
      </li>
    `;
  }

  private renderPendingReplies(replyCards: readonly ReplyCardMessage[]): TemplateResult {
    const { hydration, connectionState } = this.voiceState;
    if (replyCards.length === 0) {
      if (hydration === 'loading') {
        return html`<p class="empty-note" data-pending-state="loading" role="status">
          Loading replies…
        </p>`;
      }
      if (hydration === 'error') {
        return html`<p class="empty-note" data-pending-state="error" role="alert">
          Couldn't load replies.
          <button
            type="button"
            class="secondary-button"
            @click=${(): void => void this.activeController().hydratePendingReplies()}
          >
            Retry
          </button>
        </p>`;
      }
      return html`<p class="empty-note" data-pending-state="empty">No agent replies.</p>`;
    }
    return html`${connectionState !== 'connected'
        ? html`<p class="hint-text" data-pending-hint="offline">
            Activate the microphone to connect before selecting or dismissing replies.
          </p>`
        : nothing}
      <ul class="item-list">
        ${replyCards.map((c) => this.renderReplyCard(c))}
      </ul>`;
  }

  override render(): TemplateResult {
    const { micState, connectionState, localListening, error, replyCards, receipts, captions } =
      this.voiceState;
    const isMicActive = micState !== 'mic_off' || localListening;
    const stateLabel = VOICE_MIC_STATE_LABELS[micState];

    return html`
      <div class="voice-layout">
        <section class="voice-card" aria-label="Voice status">
          <div class="status-bar">
            <div class="status-pills">
              <span class="state-pill" data-state=${micState} role="status" aria-live="polite">
                <sl-icon name=${isMicActive ? 'mic' : 'mic-mute'} aria-hidden="true"></sl-icon>
                ${stateLabel}
              </span>
              <span class="conn-pill" data-connection=${connectionState}>
                ${this.renderConnectionLabel()}
              </span>
            </div>
          </div>

          <p class="hint-text">
            Use the microphone button in the top toolbar to talk from any view. Voice connects
            automatically when you activate the microphone.
          </p>
        </section>

        ${error
          ? html`
              <div class="error-banner" role="alert" data-error-kind=${error.kind}>
                <span>${error.message}</span>
              </div>
            `
          : nothing}

        <section class="voice-card" aria-label="Replies">
          <h2 class="section-heading">Replies</h2>
          ${this.renderPendingReplies(replyCards)}
        </section>

        <div class="two-col">
          <section class="voice-card" aria-label="Dispatch receipts">
            <h2 class="section-heading">
              Dispatch Receipts
              <span class="section-note">Authoritative Hub outcomes</span>
            </h2>
            ${receipts.length === 0
              ? html`<p class="empty-note">No dispatch receipts yet.</p>`
              : html`<ul class="item-list">
                  ${receipts.map((r) => this.renderReceipt(r))}
                </ul>`}
          </section>

          <section class="voice-card" aria-label="Live captions">
            <h2 class="section-heading">
              Live Captions
              <span class="section-note">Informational only — not delivery proof</span>
            </h2>
            ${captions.length === 0
              ? html`<p class="empty-note">No captions yet.</p>`
              : html`<ul class="item-list">
                  ${captions.map(
                    (c) => html`
                      <li class="list-item" data-caption-span=${c.spanId}>
                        <div class="item-meta">
                          <strong>${c.speaker === 'user' ? 'You' : 'Assistant'}</strong>
                          <span>${c.final ? 'Final' : 'Live'}</span>
                        </div>
                        <p class="item-body">${c.text}</p>
                      </li>
                    `
                  )}
                </ul>`}
          </section>
        </div>
      </div>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-page-voice': ScionPageVoice;
  }
}
