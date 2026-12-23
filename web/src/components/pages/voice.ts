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
import { voiceMicStateLabel } from '../../client/voice-events.js';
import {
  CARD_PLAY_DISCONNECTED_COPY,
  getVoiceController,
  type VoiceCaptionEntry,
  type VoiceCardPlayState,
  type VoiceController,
  type VoiceControllerState,
  type VoiceDispatchGroupItem,
  type VoiceFeedItem,
  type VoiceFeedReplyEntry,
  type VoiceStandaloneReplyItem,
  type VoiceStandaloneTurnItem,
} from '../../client/voice-controller.js';
import type {
  AnswerSourceEntry,
  AnswerSourceMessage,
  ReplyCardMessage,
} from '../../client/voice-protocol.js';
import { formatSourceExactTime, formatSourceTime } from '../../client/voice-time.js';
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
    catchupNotice: null,
    remainderNotices: {},
    feedItems: [],
    recallNegotiated: false,
    focusedMessageId: null,
    focusNotice: null,
    askUpdates: {},
    midSpeechUnderruns: 0,
    inputMeter: null,
    turnPhase: 'idle',
    pendingTurns: 0,
    micOffReason: null,
    longMessageWarning: false,
    cardPlayStates: {},
    cardPlayAnnouncement: null,
  };

  /** Text of the single polite live region (answers and the debounced checking state). */
  @state()
  private announcement = '';

  /** Text of the dedicated polite live region for card Play/Try again outcomes. */
  @state()
  private cardPlayLiveText = '';

  /** Utterances already announced; seeded on mount so restored answers stay silent. */
  private announcedAnswers = new Map<string, string>();
  private announcedChecking = new Set<string>();
  private firstSnapshot = true;
  private lastCardPlayAnnouncementSeq = 0;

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

    .secondary-button[aria-disabled='true'][aria-busy='true'] {
      opacity: 0.7;
      cursor: progress;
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

    .offer-status {
      padding: 0.625rem 0.875rem;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-border);
      background: var(--scion-bg-subtle);
      color: var(--scion-text);
      font-size: 0.8125rem;
      line-height: 1.4;
      overflow-wrap: break-word;
    }

    .offer-status--catchup {
      margin-bottom: 0.75rem;
    }

    .offer-status--remainder {
      padding: 0.5rem 0.75rem;
      border-radius: var(--scion-radius-sm);
    }

    @media (max-width: 480px) {
      :host {
        padding: 0.75rem;
      }

      .voice-card {
        padding: 1rem;
      }

      .card-actions .secondary-button {
        min-height: 44px;
        min-width: 44px;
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
      overflow-wrap: break-word;
    }

    .play-status-inline {
      display: inline-flex;
      align-items: center;
      gap: 0.5rem;
      padding: 0.5rem 0.75rem;
      border-radius: var(--scion-radius-sm);
      border: 1px solid var(--scion-border);
      background: var(--scion-bg-subtle);
      color: var(--scion-text);
      font-size: 0.8125rem;
      overflow-wrap: break-word;
    }

    .play-progress-indicator {
      display: inline-block;
      width: 0.625rem;
      height: 0.625rem;
      border-radius: var(--scion-radius-full);
      background: var(--scion-primary);
      flex-shrink: 0;
    }

    @media (prefers-reduced-motion: no-preference) {
      .play-progress-indicator {
        background: transparent;
        border: 2px solid var(--scion-border);
        border-top-color: var(--scion-primary);
        width: 0.75rem;
        height: 0.75rem;
        animation: answer-spin 0.9s linear infinite;
      }
    }

    .offline-feed-notice {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      justify-content: space-between;
      gap: 0.75rem;
      margin: 0 0 0.75rem;
      padding: 0.75rem 1rem;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-border);
      background: var(--scion-bg-subtle);
      color: var(--scion-text);
      font-size: 0.8125rem;
      overflow-wrap: break-word;
    }

    .offline-feed-notice .secondary-button {
      min-height: 44px;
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

    .sr-only {
      position: absolute;
      width: 1px;
      height: 1px;
      margin: -1px;
      padding: 0;
      overflow: hidden;
      clip: rect(0, 0, 0, 0);
      white-space: nowrap;
      border: 0;
    }

    .answer-block {
      display: flex;
      flex-direction: column;
      gap: 0.375rem;
      padding: 0.625rem 0.75rem;
      border-radius: var(--scion-radius-sm);
      border: 1px solid var(--scion-border);
      background: var(--scion-surface);
      font-size: 0.8125rem;
      min-width: 0;
    }

    .answer-block p,
    .answer-block li {
      margin: 0;
      overflow-wrap: anywhere;
    }

    .source-list {
      display: flex;
      flex-direction: column;
      gap: 0.5rem;
      list-style: none;
      margin: 0;
      padding: 0;
    }

    .source-line {
      font-weight: 600;
    }

    .muted {
      color: var(--scion-text-muted);
    }

    .answer-badge {
      display: inline-block;
      width: fit-content;
      padding: 0.125rem 0.5rem;
      border-radius: var(--scion-radius-full);
      border: 1px solid var(--scion-warning-500);
      color: var(--scion-warning-600);
      font-size: 0.6875rem;
      font-weight: 600;
    }

    .checking-spinner {
      display: none;
    }

    @media (prefers-reduced-motion: no-preference) {
      .checking-spinner {
        display: inline-block;
        width: 0.75rem;
        height: 0.75rem;
        margin-right: 0.375rem;
        border: 2px solid var(--scion-border);
        border-top-color: var(--scion-primary);
        border-radius: 50%;
        animation: answer-spin 0.9s linear infinite;
      }
    }

    @keyframes answer-spin {
      to {
        transform: rotate(360deg);
      }
    }

    .answer-actions {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0.5rem;
    }

    .answer-block .secondary-button,
    .card-actions .secondary-button {
      min-height: 44px;
      max-width: 100%;
      text-align: left;
    }

    .focus-chip {
      font-size: 0.75rem;
      font-weight: 600;
    }

    .focus-bar {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0.5rem;
      font-size: 0.8125rem;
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
      this.updateAnnouncement(next);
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

  private focusLabel(): string {
    const id = this.voiceState.focusedMessageId;
    const card = this.voiceState.replyCards.find((c) => c.message_id === id);
    return card
      ? `Discussing: ${[card.sender, card.project].filter(Boolean).join(' · ')}`
      : 'Discussing the selected conversation';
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

  /**
   * Announces each live answer once. Answers present when the page mounts
   * (navigation back to the page) are recorded as already announced.
   */
  private updateAnnouncement(next: VoiceControllerState): void {
    for (const item of next.feedItems) {
      if (item.kind !== 'standalone_turn' || !item.answer) continue;
      const id = item.answer.utteranceId;
      const msg = item.answer.message;
      if (this.firstSnapshot) {
        if (msg.state !== 'checking') this.announcedAnswers.set(id, msg.state);
        else this.announcedChecking.add(id);
        continue;
      }
      if (msg.state === 'checking') {
        if (item.answer.checkingVisible && !this.announcedChecking.has(id)) {
          this.announcedChecking.add(id);
          this.announcement = 'Checking the Hub';
        }
        continue;
      }
      if (this.announcedAnswers.has(id)) {
        // Access withdrawn after an announcement: replace the stale text.
        if (msg.state === 'access_changed' && this.announcedAnswers.get(id) !== 'access_changed') {
          this.announcedAnswers.set(id, 'access_changed');
          this.announcement = this.stateCopy(msg);
        }
        continue;
      }
      const caption = this.answerCaptionText(item.captions, msg);
      if (caption === null && msg.state !== 'access_changed') continue;
      this.announcedAnswers.set(id, msg.state);
      const sources = (msg.sources ?? []).map((src) => this.sourceSummary(src)).filter(Boolean);
      const parts = [
        caption ? `Answer: ${caption}.` : '',
        sources.length > 0 ? `Source: ${sources.join('; ')}.` : this.stateCopy(msg),
      ];
      this.announcement = parts.filter(Boolean).join(' ');
    }
    if (next.cardPlayAnnouncement) {
      if (this.firstSnapshot) {
        this.lastCardPlayAnnouncementSeq = next.cardPlayAnnouncement.seq;
      } else if (next.cardPlayAnnouncement.seq !== this.lastCardPlayAnnouncementSeq) {
        const { seq, text } = next.cardPlayAnnouncement;
        this.lastCardPlayAnnouncementSeq = seq;
        this.cardPlayLiveText = '';
        void this.updateComplete.then(() => {
          if (this.lastCardPlayAnnouncementSeq === seq) {
            this.cardPlayLiveText = text;
          }
        });
      }
    }
    this.firstSnapshot = false;
  }

  /** Final assistant caption text for a turn; never shown when access changed. */
  private answerCaptionText(
    captions: readonly VoiceCaptionEntry[],
    msg: AnswerSourceMessage
  ): string | null {
    if (msg.state === 'access_changed') return null;
    const final = captions.filter((c) => c.speaker === 'assistant' && c.final);
    return final.length > 0 ? final.map((c) => c.text).join(' ') : null;
  }

  private stateCopy(msg: AnswerSourceMessage): string {
    switch (msg.state) {
      case 'access_changed':
        return 'That source is no longer available to you.';
      case 'lookup_timeout':
        return "Couldn't check the Hub right now.";
      case 'unavailable':
        return 'No source you can view is available for this answer.';
      default:
        return '';
    }
  }

  private sourceSummary(src: AnswerSourceEntry): string {
    const when = src.recorded_at ? formatSourceTime(src.recorded_at) : '';
    return [src.label, when].filter(Boolean).join(', ');
  }

  private renderSource(src: AnswerSourceEntry): TemplateResult {
    const when = src.recorded_at ? formatSourceTime(src.recorded_at) : '';
    const prefix = src.kind === 'sent' ? 'You asked' : src.kind === 'lifecycle' ? 'Hub status' : '';
    const line = [prefix, src.label, when].filter(Boolean).join(' · ');
    const heard =
      src.heard === 'played'
        ? 'Heard'
        : src.heard === 'unheard'
          ? 'Not heard yet'
          : src.heard === 'dismissed'
            ? 'Dismissed'
            : src.heard === 'expired_unheard'
              ? 'Expired before you heard it'
              : '';
    const delivery =
      src.delivery === 'failed'
        ? 'Not delivered'
        : src.delivery === 'pending'
          ? 'Delivery pending'
          : src.delivery === 'unknown_no_receipt'
            ? 'No confirmation it was sent'
            : '';
    return html`
      <li data-answer-source=${src.ref} data-source-kind=${src.kind}>
        <p class="source-line">${line}</p>
        ${src.recorded_at
          ? html`<p class="muted" data-source-exact-time>
              Exact time:
              <time datetime=${src.recorded_at}>${formatSourceExactTime(src.recorded_at)}</time>
            </p>`
          : nothing}
        ${src.mentions && src.mentions.length > 0
          ? html`<p data-source-mentions>
              Mentions: ${src.mentions.map((m) => html`“${m}” `)}
              <span class="muted">(their words, not checked)</span>
            </p>`
          : nothing}
        ${src.lifecycle
          ? html`<p data-source-lifecycle>
                ${[src.lifecycle.phase, src.lifecycle.activity].filter(Boolean).join(' · ')}
                ${src.lifecycle.stale
                  ? html`<span class="muted">(may be out of date)</span>`
                  : nothing}
              </p>
              <p class="muted">This says nothing about whether the work is done.</p>`
          : nothing}
        ${heard || delivery
          ? html`<p class="muted">${[heard, delivery].filter(Boolean).join(' · ')}</p>`
          : nothing}
        ${src.kind === 'reply' && src.verified_link === false
          ? html`<span class="answer-badge">Not linked to a request</span>`
          : nothing}
      </li>
    `;
  }

  private renderAskUpdate(msg: AnswerSourceMessage): TemplateResult | typeof nothing {
    const ask = msg.ask_update;
    if (!ask) return nothing;
    const { recallNegotiated, connectionState, askUpdates } = this.voiceState;
    const rec = askUpdates[ask.action_id];
    const status = rec?.status;
    const connected = connectionState === 'connected' && recallNegotiated;
    // The button stays in the DOM through every state so keyboard focus is kept;
    // once a send happened it is aria-disabled and the controller refuses a resend.
    const sent = status === 'pending' || status === 'requested' || status === 'unknown';
    const label =
      status === 'pending'
        ? `Asking ${ask.label}…`
        : status === 'requested'
          ? `Update requested from ${ask.label}`
          : status === 'unknown'
            ? "Couldn't confirm the request was sent"
            : `Ask ${ask.label} for an update`;
    const messageId = rec?.messageId;
    return html`
      ${status === 'failed'
        ? html`<p class="scoped-warning" role="status" data-ask-state="failed">
            Couldn't send the request. Try again.
          </p>`
        : nothing}
      <button
        type="button"
        class="secondary-button"
        data-ask-update=${ask.action_id}
        data-ask-state=${status ?? 'idle'}
        aria-disabled=${sent ? 'true' : 'false'}
        ?disabled=${!connected && !sent}
        @click=${(): void => {
          if (!sent) this.activeController().askForUpdate(ask.action_id);
        }}
      >
        ${label}
      </button>
      ${status === 'requested' && messageId
        ? html`<button
            type="button"
            class="secondary-button"
            @click=${(): void => this.scrollToDispatch(messageId)}
          >
            View message
          </button>`
        : nothing}
      ${!connected && !sent
        ? html`<span class="muted" data-ask-offline>Reconnect to ask</span>`
        : nothing}
    `;
  }

  private scrollToDispatch(messageId: string): void {
    const target = this.renderRoot.querySelector<HTMLElement>(
      `[data-dispatch-message-id="${CSS.escape(messageId)}"]`
    );
    if (!target) return;
    const reduce = window.matchMedia?.('(prefers-reduced-motion: reduce)').matches;
    target.setAttribute('tabindex', '-1');
    target.scrollIntoView({ behavior: reduce ? 'auto' : 'smooth', block: 'center' });
    target.focus({ preventScroll: true });
  }

  private renderAnswerBlock(item: VoiceStandaloneTurnItem): TemplateResult | typeof nothing {
    const answer = item.answer;
    if (!answer) return nothing;
    const msg = answer.message;
    if (msg.state === 'checking') {
      if (!answer.checkingVisible) return nothing;
      return html`<div class="answer-block" data-answer-state="checking">
        <p><span class="checking-spinner" aria-hidden="true"></span>Checking the Hub…</p>
      </div>`;
    }
    const sources = msg.sources ?? [];
    return html`
      <div
        class="answer-block"
        role="group"
        aria-label="Answer source"
        data-answer-state=${msg.state}
      >
        ${msg.state === 'unverified_fallback'
          ? html`<span class="answer-badge">Summary unavailable</span>`
          : nothing}
        ${sources.length > 0
          ? html`<ul class="source-list">
              ${sources.map((src) => this.renderSource(src))}
            </ul>`
          : msg.state === 'verified'
            ? html`<p class="muted">No saved source for this answer.</p>`
            : html`<p data-answer-copy>${this.stateCopy(msg)}</p>`}
        ${msg.as_of
          ? html`<p class="muted" data-answer-as-of>
              Checked <time datetime=${msg.as_of}>${formatSourceTime(msg.as_of)}</time>
            </p>`
          : nothing}
        <div class="answer-actions">${this.renderAskUpdate(msg)}</div>
      </div>
    `;
  }

  private renderCardStatusLabel(
    card: ReplyCardMessage,
    isConnected: boolean,
    playState?: VoiceCardPlayState
  ): string {
    if (playState) {
      switch (playState.phase) {
        case 'preparing':
          return 'Preparing audio…';
        case 'playing':
          return isConnected ? 'Playing' : 'Interrupted';
        case 'disconnected':
          return 'Disconnected';
        case 'interrupted':
          return 'Interrupted';
        case 'failed':
        case 'refused_forbidden':
          return 'Audio unavailable';
        default:
          break;
      }
    }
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

  private getCardPlayPhase(messageId: string): string | undefined {
    const playStates = (
      this.voiceState as { cardPlayStates?: Readonly<Record<string, { phase?: string }>> }
    ).cardPlayStates;
    return playStates?.[messageId]?.phase;
  }

  private isCardBlockedForRemainderNotice(messageId: string): boolean {
    const phase = this.getCardPlayPhase(messageId);
    return (
      phase === 'preparing' ||
      phase === 'playing' ||
      phase === 'refused_forbidden' ||
      phase === 'refused_unavailable' ||
      phase === 'disconnected'
    );
  }

  private isCardPlayableForCatchupNotice(messageId: string): boolean {
    const card = this.voiceState.replyCards.find((c) => c.message_id === messageId);
    if (!card || card.playback_state === 'completed') {
      return false;
    }
    const phase = this.getCardPlayPhase(messageId);
    return (
      phase !== 'refused_forbidden' && phase !== 'refused_unavailable' && phase !== 'disconnected'
    );
  }

  private renderReplyCardBody(entry: VoiceFeedReplyEntry, standalone: boolean): TemplateResult {
    const { card, captions, historyOnly } = entry;
    const safeLink = this.isSafeInAppLink(card.link) ? card.link : null;
    const isConnected = this.voiceState.connectionState === 'connected';
    const playState = this.voiceState.cardPlayStates[card.message_id];
    const statusLabel = this.renderCardStatusLabel(card, isConnected, playState);
    const showLiveActions = !historyOnly;
    const remainderNotice =
      isConnected &&
      !historyOnly &&
      card.playback_state !== 'completed' &&
      !this.isCardBlockedForRemainderNotice(card.message_id)
        ? this.voiceState.remainderNotices[card.message_id]
        : undefined;
    const isPreparing = playState?.phase === 'preparing';
    const isHardDisabled =
      !isConnected ||
      playState?.phase === 'refused_forbidden' ||
      playState?.phase === 'refused_unavailable';
    const playButtonLabel = isPreparing
      ? 'Preparing…'
      : playState?.phase === 'failed' ||
          playState?.phase === 'refused_capture' ||
          playState?.phase === 'refused_away'
        ? 'Try again'
        : 'Play';
    const statusId = `reply-play-status-${card.message_id}`;
    const showDisconnectedSpeechCopy =
      !isConnected &&
      showLiveActions &&
      card.playback_state === 'speech_failed' &&
      !playState?.message;
    const hasInlineStatus =
      isPreparing ||
      Boolean(playState?.message) ||
      showDisconnectedSpeechCopy ||
      card.playback_state === 'speech_failed';
    return html`
      <div
        class="reply-card"
        data-reply-card=${card.message_id}
        data-playback-state=${card.playback_state}
        data-play-phase=${playState?.phase ?? 'idle'}
        ?data-standalone-reply=${standalone}
        ?data-history-readonly=${Boolean(historyOnly)}
      >
        <div class="item-meta">
          <span class="meta-left">
            <strong>${card.sender}</strong>
            ${standalone ? html`<span>· Standalone reply</span>` : nothing}
          </span>
          <span data-reply-status=${card.message_id}
            >${card.project ? `${card.project} · ` : ''}${statusLabel}</span
          >
        </div>
        <p class="item-body">${card.summary}</p>
        ${isPreparing
          ? html`
              <div
                id=${statusId}
                class="play-status-inline"
                role="status"
                data-reply-play-status=${card.message_id}
                data-play-phase="preparing"
                data-play-attempt-seq=${playState.attemptSeq}
              >
                <span class="play-progress-indicator" aria-hidden="true"></span>
                <span>${playState.message}</span>
              </div>
            `
          : playState?.message
            ? html`
                <div
                  id=${statusId}
                  class="scoped-warning"
                  role="status"
                  data-reply-play-status=${card.message_id}
                  data-play-phase=${playState.phase}
                  data-play-attempt-seq=${playState.attemptSeq}
                  ?data-reply-speech-failed=${card.playback_state === 'speech_failed' ||
                  playState.phase === 'failed'}
                >
                  ${playState.message}
                </div>
              `
            : showDisconnectedSpeechCopy
              ? html`
                  <div
                    id=${statusId}
                    class="scoped-warning"
                    role="status"
                    data-reply-play-status=${card.message_id}
                    data-play-phase="disconnected"
                    data-reply-speech-failed=${card.message_id}
                  >
                    ${CARD_PLAY_DISCONNECTED_COPY}
                  </div>
                `
              : card.playback_state === 'speech_failed'
                ? html`
                    <div
                      id=${statusId}
                      class="scoped-warning"
                      role="status"
                      data-reply-play-status=${card.message_id}
                      data-play-phase="idle"
                      data-reply-speech-failed=${card.message_id}
                    >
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
        ${remainderNotice
          ? html`
              <div
                class="offer-status offer-status--remainder"
                role="status"
                aria-live="polite"
                aria-atomic="true"
                data-offer-kind="remainder_offer"
                data-offer-message-id=${card.message_id}
                data-offer-audio-suppressed=${remainderNotice.audioSuppressed ? 'true' : 'false'}
              >
                ${remainderNotice.text}
              </div>
            `
          : nothing}
        ${showLiveActions || safeLink || this.voiceState.recallNegotiated
          ? html`
              <div class="card-actions">
                ${showLiveActions
                  ? html`
                      <button
                        type="button"
                        class="secondary-button"
                        data-reply-play-button=${card.message_id}
                        data-play-phase=${playState?.phase ?? 'idle'}
                        aria-disabled=${isPreparing || isHardDisabled ? 'true' : 'false'}
                        aria-busy=${isPreparing ? 'true' : 'false'}
                        aria-describedby=${hasInlineStatus ? statusId : nothing}
                        ?disabled=${isHardDisabled}
                        @click=${(): void => {
                          if (!isPreparing && !isHardDisabled) {
                            this.activeController().selectCard(card.message_id);
                          }
                        }}
                      >
                        ${playButtonLabel}
                      </button>
                      <button
                        type="button"
                        class="secondary-button"
                        data-reply-dismiss-button=${card.message_id}
                        ?disabled=${!isConnected}
                        @click=${(): void => this.activeController().dismissCard(card.message_id)}
                      >
                        Dismiss
                      </button>
                    `
                  : nothing}
                ${this.renderDiscussButton(card.message_id)}
                ${safeLink ? html`<a class="card-link" href=${safeLink}>Open thread</a>` : nothing}
              </div>
            `
          : nothing}
      </div>
    `;
  }

  private renderDiscussButton(messageId: string): TemplateResult | typeof nothing {
    if (!this.voiceState.recallNegotiated) return nothing;
    const focused = this.voiceState.focusedMessageId === messageId;
    return html`
      <button
        type="button"
        class="secondary-button"
        aria-pressed=${focused ? 'true' : 'false'}
        data-discuss=${messageId}
        @click=${(): void => {
          const ctrl = this.activeController();
          if (focused) ctrl.clearFocus();
          else ctrl.focusCard(messageId);
        }}
      >
        Discuss this
      </button>
      ${focused ? html`<span class="focus-chip" data-in-focus>In focus</span>` : nothing}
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
    // Once access changed, the assistant's answer text is withheld with its source.
    const withheld = item.answer?.message.state === 'access_changed';
    const visibleCaptions = withheld
      ? item.captions.filter((c) => c.speaker !== 'assistant')
      : item.captions;
    return html`
      <li
        class="feed-standalone"
        data-feed-item="standalone-turn"
        data-utterance-id=${item.utteranceId ?? ''}
      >
        ${visibleCaptions.length > 0
          ? html`<ul class="caption-list" aria-label="Turn captions">
              ${visibleCaptions.map((c) => this.renderCaptionItem(c))}
            </ul>`
          : nothing}
        ${this.renderAnswerBlock(item)}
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
    const { hydration, historyHydration, connectionState, feedItems } = this.voiceState;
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

    const hasActionableReplies = feedItems.some((item) => {
      if (item.kind === 'standalone_reply') return !item.reply.historyOnly;
      if (item.kind === 'dispatch') return item.replies.some((r) => !r.historyOnly);
      return false;
    });
    const catchupNotice =
      connectionState === 'connected' &&
      this.voiceState.catchupNotice &&
      this.voiceState.catchupNotice.messageIds.some((id) => this.isCardPlayableForCatchupNotice(id))
        ? this.voiceState.catchupNotice
        : null;

    return html`
      ${hasActionableReplies && connectionState !== 'connected'
        ? html`
            <div class="offline-feed-notice" data-pending-hint="offline" role="status">
              <span>Voice disconnected. Reconnect to play or dismiss replies.</span>
              <button
                type="button"
                class="secondary-button"
                data-voice-reconnect
                ?disabled=${connectionState === 'connecting'}
                @click=${(): void => {
                  void this.activeController().connect();
                }}
              >
                ${connectionState === 'connecting' ? 'Connecting…' : 'Reconnect'}
              </button>
            </div>
          `
        : nothing}
      ${catchupNotice
        ? html`
            <div
              class="offer-status offer-status--catchup"
              role="status"
              aria-live="polite"
              aria-atomic="true"
              data-offer-kind="catchup_offer"
              data-offer-audio-suppressed=${catchupNotice.audioSuppressed ? 'true' : 'false'}
            >
              ${catchupNotice.text}
            </div>
          `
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
                data-state=${micState !== 'mic_off' && this.voiceState.turnPhase !== 'idle'
                  ? 'on_device'
                  : micState}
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
        ${this.voiceState.focusedMessageId || this.voiceState.focusNotice
          ? html`<div class="focus-bar" data-focus-bar>
              ${this.voiceState.focusedMessageId
                ? html`<span>${this.focusLabel()}</span>
                    <button
                      type="button"
                      class="secondary-button"
                      @click=${(): void => this.activeController().clearFocus()}
                    >
                      Clear focus
                    </button>`
                : html`<span role="alert">${this.voiceState.focusNotice}</span>`}
            </div>`
          : nothing}

        <div
          class="sr-only"
          role="status"
          aria-live="polite"
          aria-atomic="true"
          data-voice-announcer
        >
          ${this.announcement}
        </div>

        <div
          class="sr-only"
          role="status"
          aria-live="polite"
          aria-atomic="true"
          data-card-play-announcer
        >
          ${this.cardPlayLiveText}
        </div>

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
