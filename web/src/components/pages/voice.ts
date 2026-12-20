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
 * Push-to-talk Voice Mode page (<scion-page-voice>).
 *
 * View-only subscriber to the app-shell VoiceController singleton:
 * - Native <button> push-to-talk control with pointer-capture and focused
 *   Space/Enter hold semantics (never <sl-button>, per ARIA rules).
 * - Exact visible mic states: Mic off, On device, Sending.
 * - Immediately cancels active capture on disconnect/blur/pointer-loss while
 *   preserving pending reply cards and dispatch receipts in the singleton.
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
    sessionId: null,
    epoch: 0,
    playbackActive: false,
    error: null,
    replyCards: [],
    receipts: [],
    captions: [],
  };

  private unsubscribe: (() => void) | null = null;
  private activePointerId: number | null = null;
  private keyHeld = false;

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
      margin-bottom: 1rem;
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

    .controls-row {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0.75rem;
    }

    .ptt-button {
      display: inline-flex;
      align-items: center;
      justify-content: center;
      gap: 0.5rem;
      min-width: 13rem;
      padding: 0.875rem 1.5rem;
      border-radius: var(--scion-radius-full);
      border: 2px solid var(--scion-primary);
      background: var(--scion-primary);
      color: var(--scion-surface);
      font-size: 1rem;
      font-weight: 600;
      cursor: pointer;
      user-select: none;
      touch-action: none;
    }

    .ptt-button[aria-pressed='true'] {
      border-color: var(--scion-danger-500);
      background: var(--scion-danger-600);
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

    .mic-off-button {
      border-color: var(--scion-danger-500);
      color: var(--scion-danger-600);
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
  }

  override disconnectedCallback(): void {
    this.activePointerId = null;
    this.keyHeld = false;
    this.activeController().cancelActiveInput('focus_lost');
    this.unsubscribe?.();
    this.unsubscribe = null;
    super.disconnectedCallback();
  }

  private readonly handlePointerDown = (e: PointerEvent): void => {
    if (!e.isPrimary || e.button !== 0) return;
    const target = e.currentTarget as HTMLButtonElement | null;
    this.activePointerId = e.pointerId;
    try {
      target?.setPointerCapture?.(e.pointerId);
    } catch {
      // Ignore synthetic events without an active pointer ID.
    }
    void this.activeController().beginPushToTalk();
  };

  private readonly handlePointerUp = (e: PointerEvent): void => {
    if (this.activePointerId !== null && e.pointerId !== this.activePointerId) return;
    this.activePointerId = null;
    this.activeController().endPushToTalk('release', 'commit');
  };

  private readonly handlePointerCancel = (): void => {
    this.activePointerId = null;
    this.activeController().endPushToTalk('cancel', 'discard');
  };

  private readonly handleLostPointerCapture = (): void => {
    if (this.activePointerId === null && this.voiceState.micState === 'mic_off') return;
    this.activePointerId = null;
    this.activeController().endPushToTalk('focus_lost', 'discard');
  };

  private readonly handleKeyDown = (e: KeyboardEvent): void => {
    if (e.key === 'Escape') {
      if (this.keyHeld || this.voiceState.micState !== 'mic_off') {
        e.preventDefault();
        this.keyHeld = false;
        this.activeController().endPushToTalk('cancel', 'discard');
      }
      return;
    }
    if (e.key === ' ' || e.key === 'Enter') {
      e.preventDefault();
      if (e.repeat || this.keyHeld) return;
      this.keyHeld = true;
      void this.activeController().beginPushToTalk();
    }
  };

  private readonly handleKeyUp = (e: KeyboardEvent): void => {
    if (e.key === ' ' || e.key === 'Enter') {
      if (!this.keyHeld && this.voiceState.micState === 'mic_off') return;
      e.preventDefault();
      this.keyHeld = false;
      this.activeController().endPushToTalk('release', 'commit');
    }
  };

  private readonly handlePttBlur = (): void => {
    this.activePointerId = null;
    this.keyHeld = false;
    this.activeController().endPushToTalk('focus_lost', 'discard');
  };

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

  private renderReplyCard(card: ReplyCardMessage): TemplateResult {
    const safeLink = this.isSafeInAppLink(card.link) ? card.link : null;
    return html`
      <li class="list-item" data-reply-card=${card.message_id}>
        <div class="item-meta">
          <strong>${card.sender}</strong>
          <span>${card.project} · ${card.playback_state}</span>
        </div>
        <p class="item-body">${card.summary}</p>
        <div class="card-actions">
          <button
            type="button"
            class="secondary-button"
            @click=${(): void => this.activeController().selectCard(card.message_id)}
          >
            Select
          </button>
          <button
            type="button"
            class="secondary-button"
            @click=${(): void => this.activeController().dismissCard(card.message_id)}
          >
            Dismiss
          </button>
          ${safeLink ? html`<a class="card-link" href=${safeLink}>Open thread</a>` : nothing}
        </div>
      </li>
    `;
  }

  override render(): TemplateResult {
    const { micState, connectionState, playbackActive, error, replyCards, receipts, captions } =
      this.voiceState;
    const isCapturing = micState !== 'mic_off';
    const showMicOff = isCapturing || playbackActive;
    const stateLabel = VOICE_MIC_STATE_LABELS[micState];

    return html`
      <div class="voice-layout">
        <section class="voice-card" aria-label="Voice push-to-talk controls">
          <div class="status-bar">
            <div class="status-pills">
              <span class="state-pill" data-state=${micState} role="status" aria-live="polite">
                <sl-icon name=${isCapturing ? 'mic' : 'mic-mute'} aria-hidden="true"></sl-icon>
                ${stateLabel}
              </span>
              <span class="conn-pill" data-connection=${connectionState}>
                ${this.renderConnectionLabel()}
              </span>
            </div>
            ${connectionState === 'disconnected'
              ? html`
                  <button
                    type="button"
                    class="secondary-button"
                    @click=${(): void => {
                      void this.activeController().connect();
                    }}
                  >
                    Reconnect
                  </button>
                `
              : nothing}
          </div>

          <div class="controls-row">
            <button
              type="button"
              class="ptt-button"
              aria-pressed=${isCapturing ? 'true' : 'false'}
              @pointerdown=${this.handlePointerDown}
              @pointerup=${this.handlePointerUp}
              @pointercancel=${this.handlePointerCancel}
              @lostpointercapture=${this.handleLostPointerCapture}
              @keydown=${this.handleKeyDown}
              @keyup=${this.handleKeyUp}
              @blur=${this.handlePttBlur}
            >
              <sl-icon name="mic" aria-hidden="true"></sl-icon>
              <span>${isCapturing ? 'Release to send' : 'Hold to talk'}</span>
            </button>

            ${showMicOff
              ? html`
                  <button
                    type="button"
                    class="secondary-button mic-off-button"
                    @click=${(): void => this.activeController().micOff()}
                  >
                    <sl-icon name="mic-mute" aria-hidden="true"></sl-icon>
                    <span>Mic off</span>
                  </button>
                `
              : nothing}
          </div>

          <p class="hint-text">
            Hold the button or press and hold Space / Enter while focused. Releasing sends your
            utterance; Escape, blur, or switching tabs cancels capture immediately.
          </p>
        </section>

        ${error
          ? html`
              <div class="error-banner" role="alert" data-error-kind=${error.kind}>
                <span>${error.message}</span>
                ${error.recoverable && connectionState === 'disconnected'
                  ? html`
                      <button
                        type="button"
                        class="secondary-button"
                        @click=${(): void => {
                          void this.activeController().connect();
                        }}
                      >
                        Reconnect
                      </button>
                    `
                  : nothing}
              </div>
            `
          : nothing}

        <section class="voice-card" aria-label="Pending reply cards">
          <h2 class="section-heading">Pending Replies (${replyCards.length})</h2>
          ${replyCards.length === 0
            ? html`<p class="empty-note">No pending agent replies.</p>`
            : html`<ul class="item-list">
                ${replyCards.map((c) => this.renderReplyCard(c))}
              </ul>`}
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
