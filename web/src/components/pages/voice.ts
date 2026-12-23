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
 * - Displays live voice status, page-wide transport/session errors, and a
 *   single unified interaction feed combining dispatch receipts, live
 *   captions, correlated reply groups, and standalone turns/replies.
 * - Microphone activation and connection status live in the single global
 *   toolbar control (<scion-header> / narrow phoneChrome); unmounting this
 *   view does not cancel an active toggle-talk turn.
 */

import { LitElement, html, css, nothing, type TemplateResult } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';
import type { PageData } from '../../shared/types.js';
import { VOICE_LISTENING_FOR_SPEECH_LABEL, voiceMicStateLabel } from '../../client/voice-events.js';
import {
  getVoiceController,
  type VoiceCaptionEntry,
  type VoiceController,
  type VoiceControllerState,
  type VoiceDispatchGroupItem,
  type VoiceFeedItem,
  type VoiceFeedReplyEntry,
  type VoiceStandaloneReplyItem,
  type VoiceStandaloneTurnItem,
} from '../../client/voice-controller.js';
import type { ReplyCardMessage } from '../../client/voice-protocol.js';
import type { VoiceInputDiagnostics } from '../../client/voice-input-meter.js';
import { formatInstant } from '../../utils/time.js';

/** Content-free local readback: integer counters and local input-level enums/numbers only. */
interface VoiceStats {
  midSpeechUnderruns: number;
  inputMeter: VoiceInputDiagnostics | null;
}

declare global {
  interface Window {
    /** Content-free voice diagnostics readback (integer counters only). */
    __scionVoiceStats?: () => VoiceStats;
  }
}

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
    historyHydration: 'idle',
    receipts: [],
    captions: [],
    receiptWarnings: {},
    playbackMessageIds: {},
    feedItems: [],
    midSpeechUnderruns: 0,
    inputMeter: null,
    turnPhase: 'idle',
    pendingTurns: 0,
    micOffReason: null,
    longMessageWarning: false,
  };

  private unsubscribe: (() => void) | null = null;
  private statsFn: (() => VoiceStats) | null = null;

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

    .state-pill[data-listening='true'] {
      border-color: var(--scion-success-500);
      color: var(--scion-success-600);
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
      flex-wrap: wrap;
      align-items: flex-start;
      justify-content: space-between;
      gap: 0.75rem;
      padding: 0.875rem 1rem;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-error-border);
      background: var(--scion-error-bg);
      color: var(--scion-error-text);
      font-size: 0.875rem;
      overflow-wrap: break-word;
    }

    .notice-banner {
      padding: 0.75rem 1rem;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-border);
      background: var(--scion-bg-subtle);
      color: var(--scion-text);
      font-size: 0.875rem;
      overflow-wrap: break-word;
    }

    @media (max-width: 480px) {
      :host {
        padding: 0.75rem;
      }

      .voice-card {
        padding: 1rem;
      }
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

    .feed-list {
      display: flex;
      flex-direction: column;
      gap: 0.875rem;
      list-style: none;
      margin: 0;
      padding: 0;
    }

    .feed-group,
    .feed-standalone {
      padding: 0.875rem;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-border);
      background: var(--scion-bg-subtle);
      display: flex;
      flex-direction: column;
      gap: 0.625rem;
    }

    .dispatch-header {
      display: flex;
      flex-direction: column;
      gap: 0.25rem;
    }

    .item-meta {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      justify-content: space-between;
      gap: 0.5rem;
      font-size: 0.75rem;
      color: var(--scion-text-muted);
    }

    .meta-left {
      display: inline-flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0.375rem;
    }

    .outcome-badge {
      display: inline-flex;
      align-items: center;
      padding: 0.125rem 0.5rem;
      border-radius: var(--scion-radius-full);
      border: 1px solid var(--scion-border);
      background: var(--scion-surface);
      color: var(--scion-text);
      font-size: 0.6875rem;
      font-weight: 600;
      text-transform: uppercase;
      letter-spacing: 0.02em;
    }

    .outcome-badge[data-outcome='accepted'] {
      border-color: var(--scion-success-500);
    }

    .outcome-badge[data-outcome='ambiguous'] {
      border-color: var(--scion-warning-500);
      color: var(--scion-warning-600);
    }

    .outcome-badge[data-outcome='denied'],
    .outcome-badge[data-outcome='unknown'] {
      border-color: var(--scion-danger-500);
      color: var(--scion-danger-600);
    }

    .item-body {
      margin: 0;
      font-size: 0.875rem;
      color: var(--scion-text);
    }

    .scoped-warning {
      padding: 0.5rem 0.75rem;
      border-radius: var(--scion-radius-sm);
      border: 1px solid var(--scion-warning-500);
      background: var(--scion-surface);
      color: var(--scion-warning-600);
      font-size: 0.8125rem;
    }

    .caption-list {
      display: flex;
      flex-direction: column;
      gap: 0.375rem;
      list-style: none;
      margin: 0;
      padding: 0;
    }

    .caption-item {
      padding: 0.5rem 0.75rem;
      border-radius: var(--scion-radius-sm);
      border-left: 2px solid var(--scion-border);
      background: var(--scion-surface);
    }

    .reply-sublist {
      display: flex;
      flex-direction: column;
      gap: 0.5rem;
      list-style: none;
      margin: 0;
      padding: 0 0 0 0.875rem;
      border-left: 2px solid var(--scion-border);
    }

    .reply-card {
      padding: 0.75rem;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-border);
      background: var(--scion-surface);
      display: flex;
      flex-direction: column;
      gap: 0.375rem;
    }

    .card-actions {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0.5rem;
      margin-top: 0.25rem;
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
        if (card.playback_state !== 'completed') {
          ctrl.markCardDisplayed(card.message_id);
        }
      }
    });
    void ctrl.hydratePendingReplies();
    void ctrl.hydrateInteractionHistory();
    // Content-free readback for diagnostics: window.__scionVoiceStats?.().midSpeechUnderruns
    this.statsFn = () => ({
      midSpeechUnderruns: ctrl.midSpeechUnderrunCount,
      inputMeter: ctrl.inputDiagnostics,
    });
    window.__scionVoiceStats = this.statsFn;
  }

  override disconnectedCallback(): void {
    this.unsubscribe?.();
    this.unsubscribe = null;
    // A newer page may already have replaced the hook; only remove our own.
    if (window.__scionVoiceStats === this.statsFn) delete window.__scionVoiceStats;
    this.statsFn = null;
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
        return 'Completed';
      case 'speech_failed':
        return 'Audio unavailable';
      case 'pending':
      case 'queued':
      default:
        return isConnected ? 'Ready' : 'Disconnected';
    }
  }

  private renderCaptionItem(c: VoiceCaptionEntry): TemplateResult {
    return html`
      <li class="caption-item" data-caption-span=${c.spanId}>
        <div class="item-meta">
          <strong>${c.speaker === 'user' ? 'You' : 'Assistant'}</strong>
          <span>${c.interrupted ? 'Interrupted' : c.final ? 'Final' : 'Live'}</span>
        </div>
        <p class="item-body">${c.text}</p>
      </li>
    `;
  }

  private renderReplyCardBody(entry: VoiceFeedReplyEntry, standalone: boolean): TemplateResult {
    const { card, captions, historyOnly } = entry;
    const safeLink = this.isSafeInAppLink(card.link) ? card.link : null;
    const isConnected = this.voiceState.connectionState === 'connected';
    const statusLabel = this.renderCardStatusLabel(card, isConnected);
    const showLiveActions = !historyOnly;
    return html`
      <div
        class="reply-card"
        data-reply-card=${card.message_id}
        data-playback-state=${card.playback_state}
        ?data-standalone-reply=${standalone}
        ?data-history-readonly=${Boolean(historyOnly)}
      >
        <div class="item-meta">
          <span class="meta-left">
            <strong>${card.sender}</strong>
            ${standalone ? html`<span>· Standalone reply</span>` : nothing}
          </span>
          <span>${card.project ? `${card.project} · ` : ''}${statusLabel}</span>
        </div>
        <p class="item-body">${card.summary}</p>
        ${card.playback_state === 'speech_failed'
          ? html`
              <div class="scoped-warning" role="status" data-reply-speech-failed=${card.message_id}>
                Unable to play audio for this reply. Text summary is preserved above.
              </div>
            `
          : nothing}
        ${captions.length > 0
          ? html`
              <ul class="caption-list" aria-label="Reply captions">
                ${captions.map((c) => this.renderCaptionItem(c))}
              </ul>
            `
          : nothing}
        ${showLiveActions || safeLink
          ? html`
              <div class="card-actions">
                ${showLiveActions
                  ? html`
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
                    `
                  : nothing}
                ${safeLink ? html`<a class="card-link" href=${safeLink}>Open thread</a>` : nothing}
              </div>
            `
          : nothing}
      </div>
    `;
  }

  private renderDispatchGroup(item: VoiceDispatchGroupItem): TemplateResult {
    const timeLabel = item.dispatchedAt ? formatInstant(item.dispatchedAt, 'time') : '';
    return html`
      <li
        class="feed-group"
        data-feed-item="dispatch"
        data-dispatch-id=${item.id}
        data-dispatch-message-id=${item.messageId ?? ''}
        data-receipt-outcome=${item.outcome}
      >
        <div class="dispatch-header">
          <div class="item-meta">
            <span class="meta-left">
              <span class="outcome-badge" data-outcome=${item.outcome}>
                ${item.outcome.toUpperCase()}
              </span>
              ${item.recipient ? html`<strong>${item.recipient}</strong>` : nothing}
              ${item.project ? html`<span>${item.project}</span>` : nothing}
            </span>
            ${timeLabel ? html`<span>${timeLabel}</span>` : nothing}
          </div>
          <p class="item-body">
            ${item.outcome === 'accepted'
              ? html`Sent to <strong>${item.recipient ?? 'agent'}</strong>`
              : item.outcome === 'ambiguous'
                ? html`Multiple candidates:
                  ${(item.candidates ?? [])
                    .map((c) => c.display_name || `${c.agent_id} (${c.project})`)
                    .join(', ')}`
                : item.reason || `Dispatch ${item.outcome}`}
          </p>
        </div>

        ${item.warning
          ? html`
              <div
                class="scoped-warning"
                role="status"
                data-receipt-warning=${item.warning.requestId}
              >
                ${item.warning.message}
              </div>
            `
          : nothing}
        ${item.captions.length > 0
          ? html`
              <ul class="caption-list" aria-label="Receipt captions">
                ${item.captions.map((c) => this.renderCaptionItem(c))}
              </ul>
            `
          : nothing}
        ${item.replies.length > 0
          ? html`
              <ul class="reply-sublist" aria-label="Correlated replies">
                ${item.replies.map(
                  (entry) => html`<li>${this.renderReplyCardBody(entry, false)}</li>`
                )}
              </ul>
            `
          : nothing}
      </li>
    `;
  }

  private renderStandaloneReply(item: VoiceStandaloneReplyItem): TemplateResult {
    return html`
      <li class="feed-standalone" data-feed-item="standalone-reply">
        ${this.renderReplyCardBody(item.reply, true)}
      </li>
    `;
  }

  private renderStandaloneTurn(item: VoiceStandaloneTurnItem): TemplateResult {
    return html`
      <li
        class="feed-standalone"
        data-feed-item="standalone-turn"
        data-utterance-id=${item.utteranceId ?? ''}
      >
        <ul class="caption-list" aria-label="Turn captions">
          ${item.captions.map((c) => this.renderCaptionItem(c))}
        </ul>
      </li>
    `;
  }

  private renderFeedItem(item: VoiceFeedItem): TemplateResult {
    switch (item.kind) {
      case 'dispatch':
        return this.renderDispatchGroup(item);
      case 'standalone_reply':
        return this.renderStandaloneReply(item);
      case 'standalone_turn':
        return this.renderStandaloneTurn(item);
    }
  }

  private renderUnifiedFeed(): TemplateResult {
    const { hydration, historyHydration, connectionState, feedItems, replyCards } = this.voiceState;
    if (feedItems.length === 0) {
      if (hydration === 'loading' || historyHydration === 'loading') {
        return html`<p class="empty-note" data-pending-state="loading" role="status">
          Loading interaction feed…
        </p>`;
      }
      if (hydration === 'error') {
        return html`<p class="empty-note" data-pending-state="error" role="alert">
          Couldn't load replies.
          <button
            type="button"
            class="secondary-button"
            @click=${(): void => {
              const ctrl = this.activeController();
              void ctrl.hydratePendingReplies();
              void ctrl.hydrateInteractionHistory();
            }}
          >
            Retry
          </button>
        </p>`;
      }
      return html`<p class="empty-note" data-pending-state="empty">No voice interactions yet.</p>`;
    }

    const hasActionableReplies = replyCards.some((c) => c.playback_state !== 'completed');

    return html`
      ${hasActionableReplies && connectionState !== 'connected'
        ? html`<p class="hint-text" data-pending-hint="offline">
            Activate the microphone to connect before selecting or dismissing replies.
          </p>`
        : nothing}
      <ul class="feed-list" data-voice-feed>
        ${feedItems.map((item) => this.renderFeedItem(item))}
      </ul>
    `;
  }

  override render(): TemplateResult {
    const { micState, connectionState, localListening, error } = this.voiceState;
    const isMicActive = micState !== 'mic_off' || localListening;
    const stateLabel = voiceMicStateLabel(micState, this.voiceState.turnPhase);

    return html`
      <div class="voice-layout" data-mid-speech-underruns=${this.voiceState.midSpeechUnderruns}>
        <section class="voice-card" aria-label="Voice status">
          <div class="status-bar">
            <div class="status-pills">
              <span
                class="state-pill"
                data-state=${micState}
                data-listening=${stateLabel === VOICE_LISTENING_FOR_SPEECH_LABEL ? 'true' : nothing}
                role="status"
                aria-live="polite"
              >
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
                ${error.providerUnconfigured && this.pageData?.user?.role === 'admin'
                  ? html`<a class="card-link" href="/admin/voice" data-admin-voice-link
                      >Open Voice settings</a
                    >`
                  : nothing}
              </div>
            `
          : this.voiceState.micOffReason
            ? html`
                <div class="notice-banner" role="status" data-mic-off-notice>
                  ${this.voiceState.micOffReason}
                </div>
              `
            : nothing}

        <section class="voice-card" aria-label="Interaction feed">
          <h2 class="section-heading">
            Interaction Feed
            <span class="section-note">Dispatches, live captions, and correlated replies</span>
          </h2>
          ${this.renderUnifiedFeed()}
        </section>
      </div>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-page-voice': ScionPageVoice;
  }
}
