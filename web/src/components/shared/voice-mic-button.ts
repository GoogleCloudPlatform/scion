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
 * Lazy-loaded global Voice Mode toolbar microphone button + adjacent status dot
 * (<scion-voice-mic-button>).
 *
 * Mounted in <scion-header> (and handed off to <scion-terminal-pane> phoneChrome
 * on narrow /terminals viewports when the phone drawer is closed) so exactly one
 * visible, focusable, operable microphone control exists at all widths.
 *
 * Lazy-loaded when hub.voice_mode is enabled so assets/main.js stays within
 * bundle-budget.json; lazy-loads VoiceController on first user activation.
 */

import { LitElement, html, css, nothing, type TemplateResult } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';

import {
  VOICE_CAPABILITIES_CHANGED_EVENT,
  VOICE_EXPERIMENT_CHANGED_EVENT,
  VOICE_PREFERENCES_CHANGED_EVENT,
  VOICE_STATE_CHANGED_EVENT,
  getEffectiveVoiceMode,
  getVoiceChromeSnapshot,
  getVoicePreferences,
  type VoiceActivationMode,
  type VoiceChromeSnapshot,
  type VoicePreferencesState,
} from '../../client/voice-events.js';
import {
  getLoadedVoiceControllerModule,
  loadVoiceController,
} from '../../client/voice-controller-loader.js';
import {
  HOTWORD_ENABLE_BUTTON_COPY,
  hotwordWaitingCopy,
  resolveHotwordPhraseState,
} from '../../client/voice-hotword-phrases.js';
import { inputStatusText } from '../../client/voice-input-meter.js';
import { isInHiddenSubtree } from '../../client/view-mode-shortcuts.js';
import {
  VOICE_PROVIDER_REFRESH_EVENT,
  VOICE_PROVIDER_STATUS_CHANGED_EVENT,
  getVoiceProviderStatus,
  refreshVoiceProviderStatus,
  type VoiceProviderStatus,
} from '../../client/voice-provider-status.js';
import {
  getVoiceProactiveStore,
  type VoiceProactiveChromeState,
  type VoiceProactiveStore,
} from '../../client/voice-proactive.js';
import { voiceModeEnabled } from '../../utils/feature-flags.js';

/**
 * `waiting`: mic open, no speech yet (orange hollow ring). `capturing`: speech
 * is being captured (red solid dot). The shape differs so color is not the only cue.
 */
export type VoiceDotState = 'disconnected' | 'connected' | 'waiting' | 'capturing';

/**
 * Labels for the four toolbar dot meanings, in key order. The Voice page key
 * renders this list and marks the entry `getVoiceToolbarPresentation` reports.
 */
export const VOICE_DOT_LEGEND: ReadonlyArray<{ readonly state: VoiceDotState; label: string }> = [
  { state: 'disconnected', label: 'Disconnected' },
  { state: 'connected', label: 'Connected' },
  { state: 'waiting', label: 'Listening' },
  { state: 'capturing', label: 'Sending audio' },
];

/** Exact tooltip and accessible description for a confirmed unconfigured provider. */
export const VOICE_NO_PROVIDER_TEXT = 'No voice provider is configured.';

/** How long a touch-opened explanation stays visible. */
const NO_PROVIDER_TIP_MS = 5000;

export interface VoiceToolbarPresentation {
  /** Confirmed no voice provider: the whole control is grayed, inert and explained. */
  readonly noProvider: boolean;
  /** Accessible description (and tooltip text) when `noProvider`; '' otherwise. */
  readonly description: string;
  readonly iconName: 'mic' | 'mic-mute';
  readonly dotState: VoiceDotState;
  readonly ariaLabel: string;
  readonly title: string;
  readonly ariaPressed: 'true' | 'false';
  readonly unavailable: boolean;
  readonly capturing: boolean;
  /** Local capture level (0..1) driving the mic glyph fill; null when no meter is active. */
  readonly meterLevel: number | null;
  /** Local input status for styling; null when no meter is active. */
  readonly meterStatus: string | null;
  /** Content-free accessible meter status text; empty when nothing should be announced. */
  readonly meterText: string;
  /** Hands-free listening is active (the single mic control finishes; Escape discards). */
  readonly handsFree: boolean;
  /** Short visible status next to the mic (listening / hearing / processing / why it stopped). */
  readonly turnLabel: string;
  /** Visible warning for a message that will soon be stopped unsent; empty when none. */
  readonly longMessageText: string;
}

/** Shown from 90 s of continuous speech; the controller stops, unsent, at 110 s (1:50). */
export const VOICE_LONG_MESSAGE_TEXT =
  'Long message \u2014 finish to send; recording stops at 1:50';

/**
 * Derives the polite live-region announcement for a snapshot transition, or ''
 * when nothing should be spoken. Announces only meaningful transitions (listening
 * started, a turn is processing, processing finished, long-message warning, mic
 * stopped and why) so a hands-free session is not narrated per utterance.
 */
export function getVoiceTurnAnnouncement(
  prev: VoiceChromeSnapshot,
  next: VoiceChromeSnapshot
): string {
  const wasOn = prev.micState !== 'mic_off';
  const isOn = next.micState !== 'mic_off';
  const handsFree = (s: VoiceChromeSnapshot): boolean =>
    s.micState !== 'mic_off' && (s.turnPhase ?? 'idle') !== 'idle';
  if (wasOn && !isOn && (next.turnPhase ?? 'idle') === 'idle') {
    if (next.micOffReason) return next.micOffReason;
    if (handsFree(prev)) return 'Microphone off';
  }
  if (next.longMessageWarning && !prev.longMessageWarning && handsFree(next)) {
    return VOICE_LONG_MESSAGE_TEXT;
  }
  const prevPending = prev.pendingTurns ?? 0;
  const nextPending = next.pendingTurns ?? 0;
  if (nextPending > prevPending && (isOn || wasOn)) return 'Processing your request';
  if (prevPending > 0 && nextPending === 0) return 'Finished processing';
  if (isOn && !handsFree(prev) && handsFree(next)) {
    return 'Listening for speech. Pause to send. Select the microphone to stop, or press Escape to discard.';
  }
  return '';
}

/** Visible text beside the mic: only why the mic stopped on its own; '' otherwise. */
function turnLabelFor(snapshot: VoiceChromeSnapshot): string {
  if (snapshot.micState === 'mic_off') return snapshot.micOffReason ?? '';
  // Listening, hearing and processing are shown by the status dot alone.
  return '';
}

const definitive = (status: string): boolean => status === 'muted' || status === 'ended';

/**
 * Computes the single toolbar microphone button's icon, status dot, and
 * accessible text equivalents for state and action (D-12).
 */
export function getVoiceToolbarPresentation(
  snapshot: VoiceChromeSnapshot = getVoiceChromeSnapshot(),
  prefs: VoicePreferencesState = getVoicePreferences(),
  effectiveMode: VoiceActivationMode | null = getEffectiveVoiceMode(),
  providerStatus: VoiceProviderStatus = getVoiceProviderStatus()
): VoiceToolbarPresentation {
  if (providerStatus === 'unconfigured' && snapshot.micState === 'mic_off') {
    // Confirmed no provider: no dot, no meter, no error badge, one explanation.
    return {
      noProvider: true,
      description: VOICE_NO_PROVIDER_TEXT,
      iconName: 'mic-mute',
      dotState: 'disconnected',
      ariaLabel: 'Voice microphone unavailable',
      title: VOICE_NO_PROVIDER_TEXT,
      ariaPressed: 'false',
      unavailable: true,
      capturing: false,
      meterLevel: null,
      meterStatus: null,
      meterText: '',
      handsFree: false,
      turnLabel: '',
      longMessageText: '',
    };
  }
  const speechDetected = snapshot.micState === 'sending';
  const capturing =
    speechDetected || (snapshot.micState === 'on_device' && !snapshot.localListening);
  const localListening = !capturing && snapshot.localListening;
  const iconName: 'mic' | 'mic-mute' = capturing || localListening ? 'mic' : 'mic-mute';
  const dotState: VoiceDotState = speechDetected
    ? 'capturing'
    : capturing
      ? 'waiting'
      : snapshot.connectionState === 'connected'
        ? 'connected'
        : 'disconnected';
  const connText =
    snapshot.connectionState === 'connected'
      ? 'Connected'
      : snapshot.connectionState === 'connecting'
        ? 'Connecting'
        : 'Disconnected';
  const phraseState = resolveHotwordPhraseState(prefs.hotwordPhrases);
  const customHotwordUnavailable = effectiveMode === 'hotword' && !phraseState.supported;
  const unavailable = effectiveMode === null || customHotwordUnavailable;

  let text: string;
  if (capturing) {
    const handsFreeNow = (snapshot.turnPhase ?? 'idle') !== 'idle';
    if (effectiveMode === 'hotword' && speechDetected) {
      text = `Listening (${connText}). Click or press Escape to stop`;
    } else {
      const stateText = speechDetected
        ? handsFreeNow
          ? 'Voice microphone hearing speech'
          : 'Voice microphone sending'
        : handsFreeNow
          ? 'Voice microphone listening for speech'
          : 'Voice microphone capturing';
      const actionText =
        effectiveMode === 'toggle_talk'
          ? handsFreeNow
            ? 'Hands-free: pauses end your message. Click or press Space to finish and stop. Press Escape to discard'
            : 'Click or press Space to stop'
          : 'Release to send';
      text = `${stateText} (${connText}). ${actionText}`;
    }
  } else if (unavailable) {
    if (customHotwordUnavailable) {
      text = `Voice microphone off (${connText}). Saved phrase '${phraseState.activePhrase}' is unavailable`;
    } else {
      const modeLabel =
        prefs.mode === 'hotword'
          ? 'Hotword'
          : prefs.mode === 'toggle_talk'
            ? 'Press-to-toggle'
            : 'Voice';
      text = `Voice microphone off (${connText}). ${modeLabel} mode unavailable`;
    }
  } else if (localListening) {
    text = `${hotwordWaitingCopy(phraseState.activePhrase)} (${connText}). Click to stop`;
  } else {
    const actionText =
      effectiveMode === 'toggle_talk'
        ? 'Click or press Space to start talking'
        : effectiveMode === 'hotword'
          ? HOTWORD_ENABLE_BUTTON_COPY
          : 'Hold or press Space to talk';
    text = `Voice microphone off (${connText}). ${actionText}`;
  }

  const meter = capturing ? (snapshot.inputMeter ?? null) : null;
  const meterText = meter ? inputStatusText(meter) : '';
  const ariaLabel = meterText ? `${text}. Input: ${meterText}` : text;
  const title = meter?.deviceLabel ? `${ariaLabel} (${meter.deviceLabel})` : ariaLabel;

  return {
    noProvider: false,
    description: '',
    iconName,
    dotState,
    ariaLabel,
    title,
    ariaPressed: capturing ? 'true' : 'false',
    unavailable,
    capturing,
    meterLevel: meter ? meter.level : null,
    meterStatus: meter && !(meter.warmingUp && !definitive(meter.status)) ? meter.status : null,
    meterText,
    handsFree: snapshot.micState !== 'mic_off' && (snapshot.turnPhase ?? 'idle') !== 'idle',
    turnLabel: turnLabelFor(snapshot),
    longMessageText:
      snapshot.longMessageWarning &&
      snapshot.micState !== 'mic_off' &&
      (snapshot.turnPhase ?? 'idle') !== 'idle'
        ? VOICE_LONG_MESSAGE_TEXT
        : '',
  };
}

let micCapsuleSeq = 0;

@customElement('scion-voice-mic-button')
export class ScionVoiceMicButton extends LitElement {
  /**
   * When true, prevents activation (e.g. while host toolbar is suppressed or inert).
   */
  @property({ type: Boolean })
  inertHost = false;

  /** Injectable proactive store seam for unit tests; defaults to app singleton. */
  @property({ attribute: false })
  proactiveStore: VoiceProactiveStore | null = null;

  @state()
  private voiceChrome: VoiceChromeSnapshot = getVoiceChromeSnapshot();

  @state()
  private providerStatus: VoiceProviderStatus = getVoiceProviderStatus();

  /** Touch/tap-opened explanation for the grayed control. */
  @state()
  private tipOpen = false;

  private tipTimer: ReturnType<typeof setTimeout> | null = null;
  private lastProviderCheck = 0;

  @state()
  private proactiveState: VoiceProactiveChromeState = getVoiceProactiveStore().getState();

  private unsubscribeProactive: (() => void) | null = null;

  /** Unique per instance so clip-path references never collide across shadow roots. */
  private readonly capsuleClipId = `voice-mic-capsule-${++micCapsuleSeq}`;

  /** Polite live-region text for the most recent hands-free transition. */
  @state()
  private turnAnnouncement = '';

  private activePointerId: number | null = null;
  private keyHeld = false;
  private pttHeld = false;
  private activationSeq = 0;

  static override styles = css`
    :host {
      position: relative;
      display: inline-flex;
      align-items: center;
      flex-shrink: 0;
    }

    .voice-toolbar-control {
      display: inline-flex;
      align-items: center;
      gap: 0.375rem;
    }

    .voice-mic-btn {
      display: inline-flex;
      align-items: center;
      justify-content: center;
      width: 2rem;
      height: 2rem;
      padding: 0;
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-full);
      background: var(--scion-surface);
      color: var(--scion-text);
      font-size: 1rem;
      cursor: pointer;
      user-select: none;
      touch-action: none;
      transition:
        background 0.15s ease,
        border-color 0.15s ease,
        color 0.15s ease;
    }

    @media (hover: none) and (pointer: coarse) {
      .voice-mic-btn {
        min-width: 44px;
        min-height: 44px;
      }
    }

    .voice-mic-btn:hover:not([aria-disabled='true']) {
      background: var(--scion-bg-subtle);
      border-color: var(--scion-text-muted);
    }

    .voice-mic-btn[aria-pressed='true'] {
      border-color: var(--scion-danger-500);
      background: var(--scion-danger-50);
      color: var(--scion-danger-600);
    }

    .voice-mic-btn[aria-disabled='true'] {
      opacity: 0.55;
      cursor: not-allowed;
    }

    .voice-mic-btn[data-no-provider='true'] {
      opacity: 0.45;
      color: var(--scion-text-muted);
      background: var(--scion-bg-subtle);
    }

    .voice-no-provider-tip {
      display: none;
      position: absolute;
      top: calc(100% + 0.375rem);
      right: 0;
      z-index: 50;
      width: max-content;
      max-width: min(16rem, calc(100vw - 1rem));
      padding: 0.375rem 0.625rem;
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-md, 0.375rem);
      background: var(--scion-surface);
      color: var(--scion-text);
      box-shadow: var(--scion-shadow-md);
      font-size: var(--scion-font-size-xs);
      line-height: 1.4;
      pointer-events: none;
    }

    :host(:hover) .voice-no-provider-tip,
    .voice-toolbar-control:focus-within .voice-no-provider-tip,
    .voice-toolbar-control[data-tip-open='true'] .voice-no-provider-tip {
      display: block;
    }

    .voice-mic-glyph {
      width: 1em;
      height: 1em;
      overflow: visible;
    }

    .voice-mic-fill {
      fill: currentColor;
      stroke: none;
      transition:
        y 50ms linear,
        height 50ms linear;
    }

    .voice-meter-status {
      position: absolute;
      width: 1px;
      height: 1px;
      overflow: hidden;
      clip-path: inset(50%);
      white-space: nowrap;
    }

    .voice-turn-label {
      font-size: var(--scion-font-size-xs);
      color: var(--scion-text-muted);
      max-width: 14rem;
      overflow: hidden;
      text-overflow: ellipsis;
      white-space: nowrap;
    }

    .voice-turn-label[data-warning='true'] {
      color: var(--scion-warning-600, var(--scion-text));
      font-weight: 600;
    }

    @media (max-width: 768px) {
      .voice-turn-label {
        position: absolute;
        width: 1px;
        height: 1px;
        padding: 0;
        margin: -1px;
        overflow: hidden;
        clip-path: inset(50%);
        white-space: nowrap;
        border: 0;
      }
    }

    .voice-status-dot {
      display: inline-block;
      width: 0.5rem;
      height: 0.5rem;
      border-radius: var(--scion-radius-full);
      background: var(--scion-text-muted);
      flex-shrink: 0;
    }

    .voice-status-dot[data-dot-state='connected'] {
      background: var(--scion-success-500);
    }

    .voice-status-dot[data-dot-state='waiting'] {
      width: 0.625rem;
      height: 0.625rem;
      box-sizing: border-box;
      background: transparent;
      border: 2px solid var(--scion-warning-500);
    }

    .voice-status-dot[data-dot-state='capturing'] {
      width: 0.625rem;
      height: 0.625rem;
      background: var(--scion-danger-500);
      box-shadow: 0 0 0 2px color-mix(in srgb, var(--scion-danger-500) 35%, transparent);
      animation: scion-voice-dot-pulse 1.1s ease-in-out infinite;
    }

    .voice-proactive-controls {
      display: inline-flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0.375rem;
      padding-left: 0.5rem;
      margin-left: 0.25rem;
      border-left: 1px solid var(--scion-border);
    }

    .voice-updates-badge {
      display: inline-flex;
      align-items: center;
      gap: 0.25rem;
      padding: 0.1875rem 0.5rem;
      border-radius: var(--scion-radius-full);
      border: 1px solid var(--scion-primary);
      background: var(--scion-badge-primary-bg);
      color: var(--scion-badge-primary-text);
      font-size: var(--scion-font-size-xs);
      font-weight: 600;
      text-decoration: none;
      white-space: nowrap;
    }

    .voice-updates-badge:hover {
      background: var(--scion-bg-subtle);
    }

    .voice-proactive-btn,
    .voice-stop-btn,
    .voice-retry-sync-btn {
      display: inline-flex;
      align-items: center;
      gap: 0.25rem;
      padding: 0.25rem 0.5rem;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-border);
      background: var(--scion-surface);
      color: var(--scion-text);
      font-size: var(--scion-font-size-xs);
      font-weight: 500;
      cursor: pointer;
      white-space: nowrap;
      transition:
        background 0.15s ease,
        border-color 0.15s ease;
    }

    .voice-proactive-btn:hover,
    .voice-stop-btn:hover,
    .voice-retry-sync-btn:hover {
      background: var(--scion-bg-subtle);
    }

    .voice-proactive-btn[aria-pressed='true'] {
      border-color: var(--scion-warning-500);
      color: var(--scion-warning-600);
    }

    .voice-retry-sync-btn {
      border-color: var(--scion-warning-500);
      color: var(--scion-warning-600);
    }

    .voice-stop-btn {
      border-color: var(--scion-danger-500);
      color: var(--scion-danger-600);
      font-weight: 600;
    }

    @media (hover: none) and (pointer: coarse) {
      .voice-updates-badge,
      .voice-proactive-btn,
      .voice-stop-btn,
      .voice-retry-sync-btn {
        min-width: 44px;
        min-height: 44px;
      }
    }

    @keyframes scion-voice-dot-pulse {
      0%,
      100% {
        transform: scale(1);
        opacity: 1;
      }
      50% {
        transform: scale(1.28);
        opacity: 0.72;
      }
    }

    @media (prefers-reduced-motion: reduce) {
      .voice-mic-fill {
        transition: none;
      }

      .voice-proactive-btn,
      .voice-stop-btn,
      .voice-retry-sync-btn {
        transition: none;
      }

      .voice-status-dot[data-dot-state='capturing'] {
        animation: none;
        transform: none;
        opacity: 1;
        box-shadow: 0 0 0 3px color-mix(in srgb, var(--scion-danger-500) 45%, transparent);
      }
    }
  `;

  private activeProactiveStore(): VoiceProactiveStore {
    return this.proactiveStore ?? getVoiceProactiveStore();
  }

  override connectedCallback(): void {
    super.connectedCallback();
    this.voiceChrome = getVoiceChromeSnapshot();
    const store = this.activeProactiveStore();
    this.unsubscribeProactive = store.subscribe((next) => {
      this.proactiveState = next;
    });
    window.addEventListener(VOICE_STATE_CHANGED_EVENT, this.handleVoiceStateChanged);
    window.addEventListener(VOICE_PREFERENCES_CHANGED_EVENT, this.handleVoiceConfigChanged);
    window.addEventListener(VOICE_CAPABILITIES_CHANGED_EVENT, this.handleVoiceConfigChanged);
    window.addEventListener(VOICE_EXPERIMENT_CHANGED_EVENT, this.handleVoiceConfigChanged);
    window.addEventListener(VOICE_PROVIDER_STATUS_CHANGED_EVENT, this.handleProviderStatusChanged);
    window.addEventListener(VOICE_PROVIDER_REFRESH_EVENT, this.handleProviderRefreshRequested);
    window.addEventListener('focus', this.handleProviderRecheck);
    document.addEventListener('visibilitychange', this.handleProviderRecheck);
    document.addEventListener('pointerdown', this.handleDocumentPointerDown, true);
    this.providerStatus = getVoiceProviderStatus();
    void this.checkProvider(true).then(() => {
      if (this.isConnected && voiceModeEnabled() && getVoiceProviderStatus() !== 'unconfigured') {
        void store.hydrateDevicePermission();
        void store.hydrateUnreadCount();
      }
    });
  }

  override disconnectedCallback(): void {
    // Always invalidate any in-flight lazy-load activation and cancel held PTT
    // safely without sending; active toggle-talk survives shell swaps and
    // phoneChrome handoffs in the VoiceController singleton.
    this.activationSeq++;
    this.cancelHeldPushToTalk();
    this.unsubscribeProactive?.();
    this.unsubscribeProactive = null;
    window.removeEventListener(VOICE_STATE_CHANGED_EVENT, this.handleVoiceStateChanged);
    window.removeEventListener(VOICE_PREFERENCES_CHANGED_EVENT, this.handleVoiceConfigChanged);
    window.removeEventListener(VOICE_CAPABILITIES_CHANGED_EVENT, this.handleVoiceConfigChanged);
    window.removeEventListener(VOICE_EXPERIMENT_CHANGED_EVENT, this.handleVoiceConfigChanged);
    window.removeEventListener(
      VOICE_PROVIDER_STATUS_CHANGED_EVENT,
      this.handleProviderStatusChanged
    );
    window.removeEventListener(VOICE_PROVIDER_REFRESH_EVENT, this.handleProviderRefreshRequested);
    window.removeEventListener('focus', this.handleProviderRecheck);
    document.removeEventListener('visibilitychange', this.handleProviderRecheck);
    document.removeEventListener('pointerdown', this.handleDocumentPointerDown, true);
    this.closeTip();
    super.disconnectedCallback();
  }

  /** Reads the provider catalog (no mic, capture or socket). Throttled unless forced. */
  private checkProvider(force: boolean): Promise<void> {
    if (!voiceModeEnabled() || this.inertHost) return Promise.resolve();
    const now = Date.now();
    if (!force && now - this.lastProviderCheck < 5000) return Promise.resolve();
    this.lastProviderCheck = now;
    return refreshVoiceProviderStatus();
  }

  private readonly handleProviderStatusChanged = (): void => {
    this.providerStatus = getVoiceProviderStatus();
    if (this.providerStatus !== 'unconfigured') this.closeTip();
  };

  private readonly handleProviderRefreshRequested = (): void => {
    void this.checkProvider(true);
  };

  private readonly handleProviderRecheck = (): void => {
    if (document.visibilityState === 'hidden') return;
    void this.checkProvider(false);
  };

  private readonly handleDocumentPointerDown = (e: PointerEvent): void => {
    if (!this.tipOpen) return;
    if (e.composedPath().includes(this)) return;
    this.closeTip();
  };

  private noProvider(): boolean {
    return (
      this.providerStatus === 'unconfigured' && getVoiceChromeSnapshot().micState === 'mic_off'
    );
  }

  private openTip(): void {
    this.tipOpen = true;
    if (this.tipTimer) clearTimeout(this.tipTimer);
    this.tipTimer = setTimeout(() => this.closeTip(), NO_PROVIDER_TIP_MS);
  }

  private closeTip(): void {
    if (this.tipTimer) clearTimeout(this.tipTimer);
    this.tipTimer = null;
    this.tipOpen = false;
  }

  private canInteract(): boolean {
    return !this.inertHost && !isInHiddenSubtree(this);
  }

  private readonly handleVoiceStateChanged = (event: Event): void => {
    const detail = (event as CustomEvent<VoiceChromeSnapshot>).detail;
    if (!detail) return;
    const announcement = getVoiceTurnAnnouncement(this.voiceChrome, detail);
    if (announcement) this.turnAnnouncement = announcement;
    this.voiceChrome = detail;
  };

  private readonly handleVoiceConfigChanged = (): void => {
    this.activationSeq++;
    if (getEffectiveVoiceMode() !== 'push_to_talk') {
      this.cancelHeldPushToTalk();
    }
    this.requestUpdate();
  };

  private readonly handlePointerDown = (e: PointerEvent): void => {
    if (!e.isPrimary || e.button !== 0 || !this.canInteract()) return;
    if (this.noProvider()) {
      // Touch has no hover or focus ring: a tap reveals the explanation. Never capture.
      e.preventDefault();
      if (e.pointerType !== 'mouse') this.openTip();
      return;
    }
    if (getEffectiveVoiceMode() !== 'push_to_talk') return;

    const target = e.currentTarget as HTMLButtonElement | null;
    this.activePointerId = e.pointerId;
    try {
      target?.setPointerCapture?.(e.pointerId);
    } catch {
      // Ignore synthetic events without an active pointer ID.
    }
    this.startPushToTalk();
  };

  private readonly handlePointerUp = (e: PointerEvent): void => {
    if (this.activePointerId !== null && e.pointerId !== this.activePointerId) return;
    this.activePointerId = null;
    if (!this.pttHeld) return;
    this.finishPushToTalk('release', 'commit');
  };

  private readonly handlePointerCancel = (): void => {
    this.activePointerId = null;
    if (!this.pttHeld) return;
    this.finishPushToTalk('cancel', 'discard');
  };

  private readonly handleLostPointerCapture = (): void => {
    if (this.activePointerId === null && !this.pttHeld) return;
    this.activePointerId = null;
    if (!this.pttHeld) return;
    this.finishPushToTalk('focus_lost', 'discard');
  };

  private readonly handleKeyDown = (e: KeyboardEvent): void => {
    if (!this.canInteract()) return;
    if (this.noProvider()) {
      if (e.key === 'Escape') this.closeTip();
      else if (e.key === ' ' || e.key === 'Enter') {
        e.preventDefault();
        this.openTip();
      }
      return;
    }
    const mode = getEffectiveVoiceMode();

    if (e.key === 'Escape') {
      const snap = getVoiceChromeSnapshot();
      if (this.keyHeld || this.pttHeld || snap.micState !== 'mic_off' || snap.localListening) {
        e.preventDefault();
        this.keyHeld = false;
        this.activePointerId = null;
        if (this.pttHeld) {
          this.finishPushToTalk('cancel', 'discard');
        } else if (mode === 'hotword') {
          getLoadedVoiceControllerModule()?.getVoiceController().disarmHotword('stop');
        } else {
          getLoadedVoiceControllerModule()?.getVoiceController().cancelActiveInput('cancel');
        }
      }
      return;
    }

    if (e.key !== ' ' && e.key !== 'Enter') return;

    if (mode === null) {
      e.preventDefault();
      return;
    }

    if (mode === 'push_to_talk') {
      e.preventDefault();
      if (e.repeat || this.keyHeld || this.pttHeld) return;
      this.keyHeld = true;
      this.startPushToTalk();
      return;
    }

    // In toggle_talk, prevent key-repeat from firing multiple clicks.
    if (e.repeat) {
      e.preventDefault();
    }
  };

  private readonly handleKeyUp = (e: KeyboardEvent): void => {
    if (e.key !== ' ' && e.key !== 'Enter') return;
    if (this.noProvider()) {
      e.preventDefault();
      return;
    }
    if (!this.keyHeld && !this.pttHeld) return;
    e.preventDefault();
    this.keyHeld = false;
    this.finishPushToTalk('release', 'commit');
  };

  private readonly handleBlur = (): void => {
    this.activePointerId = null;
    this.keyHeld = false;
    if (!this.pttHeld) return;
    this.finishPushToTalk('focus_lost', 'discard');
  };

  private readonly handleClick = (e: MouseEvent): void => {
    if (!this.canInteract()) return;
    if (this.noProvider()) {
      e.preventDefault();
      return;
    }
    const mode = getEffectiveVoiceMode();
    if (mode === null) {
      e.preventDefault();
      return;
    }
    if (mode === 'push_to_talk') {
      e.preventDefault();
      return;
    }
    if (mode === 'hotword') {
      const phraseState = resolveHotwordPhraseState(getVoicePreferences().hotwordPhrases);
      if (!phraseState.supported) {
        e.preventDefault();
        return;
      }
      const seq = ++this.activationSeq;
      const mod = getLoadedVoiceControllerModule();
      if (mod) {
        void mod.getVoiceController().toggleHotword();
        return;
      }
      void loadVoiceController().then((loaded) => {
        if (
          seq !== this.activationSeq ||
          !this.isConnected ||
          !this.canInteract() ||
          !voiceModeEnabled() ||
          getEffectiveVoiceMode() !== 'hotword'
        ) {
          return;
        }
        void loaded.getVoiceController().toggleHotword();
      });
      return;
    }
    const seq = ++this.activationSeq;
    const mod = getLoadedVoiceControllerModule();
    if (mod) {
      void mod.getVoiceController().toggleTalk();
      return;
    }
    void loadVoiceController().then((loaded) => {
      if (
        seq !== this.activationSeq ||
        !this.isConnected ||
        !this.canInteract() ||
        !voiceModeEnabled() ||
        getEffectiveVoiceMode() !== 'toggle_talk'
      ) {
        return;
      }
      void loaded.getVoiceController().toggleTalk();
    });
  };

  private cancelHeldPushToTalk(): void {
    this.activePointerId = null;
    this.keyHeld = false;
    if (!this.pttHeld) return;
    this.finishPushToTalk('focus_lost', 'discard');
  }

  private startPushToTalk(): void {
    this.pttHeld = true;
    const seq = ++this.activationSeq;
    const mod = getLoadedVoiceControllerModule();
    if (mod) {
      void mod.getVoiceController().beginPushToTalk();
      return;
    }
    void loadVoiceController().then((loaded) => {
      if (
        seq !== this.activationSeq ||
        !this.pttHeld ||
        !this.isConnected ||
        !this.canInteract() ||
        !voiceModeEnabled() ||
        getEffectiveVoiceMode() !== 'push_to_talk'
      ) {
        return;
      }
      void loaded.getVoiceController().beginPushToTalk();
    });
  }

  private finishPushToTalk(
    reason: 'release' | 'cancel' | 'focus_lost',
    disposition: 'commit' | 'discard'
  ): void {
    this.pttHeld = false;
    this.activationSeq++;
    getLoadedVoiceControllerModule()?.getVoiceController().endPushToTalk(reason, disposition);
  }

  /**
   * Mic glyph whose capsule fills bottom-to-top with the converted-PCM level.
   * Outline, stem and base stay steady; the fill is the only moving part.
   */
  private renderMicGlyph(level: number): TemplateResult {
    const top = 1.5;
    const height = 8;
    const fill = Math.max(0, Math.min(1, level)) * height;
    return html`<svg
      class="voice-mic-glyph"
      viewBox="0 0 16 16"
      aria-hidden="true"
      focusable="false"
      data-meter-level=${String(level)}
    >
      <defs>
        <clipPath id=${this.capsuleClipId}>
          <rect x="5.5" y=${top} width="5" height=${height} rx="2.5" />
        </clipPath>
      </defs>
      <rect
        class="voice-mic-fill"
        clip-path="url(#${this.capsuleClipId})"
        x="5.5"
        y=${top + height - fill}
        width="5"
        height=${fill}
      />
      <rect
        x="5.5"
        y=${top}
        width="5"
        height=${height}
        rx="2.5"
        fill="none"
        stroke="currentColor"
        stroke-width="1"
      />
      <path
        d="M3.5 7.5v1a4.5 4.5 0 0 0 9 0v-1M8 13v2M5.5 15h5"
        fill="none"
        stroke="currentColor"
        stroke-width="1"
        stroke-linecap="round"
      />
    </svg>`;
  }

  /**
   * Confirmed no provider: one grayed, focusable (aria-disabled) button with the
   * explanation as its accessible description and a tooltip shown on hover,
   * focus and tap. No dot, meter, label or error badge; no activation path.
   */
  private renderNoProvider(p: VoiceToolbarPresentation): TemplateResult {
    return html`
      <span
        class="voice-toolbar-control"
        data-voice-no-provider
        data-tip-open=${this.tipOpen ? 'true' : 'false'}
      >
        <button
          type="button"
          class="voice-mic-btn"
          aria-label=${p.ariaLabel}
          aria-describedby="voice-no-provider-tip"
          aria-disabled="true"
          data-unavailable="true"
          data-no-provider="true"
          @pointerdown=${this.handlePointerDown}
          @keydown=${this.handleKeyDown}
          @keyup=${this.handleKeyUp}
          @click=${this.handleClick}
        >
          <sl-icon name=${p.iconName} aria-hidden="true"></sl-icon>
        </button>
        <span class="voice-no-provider-tip" id="voice-no-provider-tip" role="tooltip"
          >${p.description}</span
        >
      </span>
    `;
  }

  private readonly handleMuteUpdatesClick = (): void => {
    if (!this.canInteract()) return;
    void this.activeProactiveStore().toggleLocalMute();
  };

  private readonly handleRetryMuteSyncClick = (): void => {
    if (!this.canInteract()) return;
    void this.activeProactiveStore().retryMuteSync();
  };

  private readonly handleListenHereClick = (): void => {
    if (!this.canInteract()) return;
    this.activeProactiveStore().claimListenHere();
  };

  private readonly handleStopClick = (): void => {
    if (!this.canInteract()) return;
    const ctrl = getLoadedVoiceControllerModule()?.getVoiceController();
    ctrl?.stopPlayback('user_stop');
    if (this.pttHeld) {
      this.finishPushToTalk('cancel', 'discard');
    } else if (this.voiceChrome.micState !== 'mic_off' || this.voiceChrome.localListening) {
      ctrl?.cancelActiveInput('cancel');
      ctrl?.micOff();
    }
  };

  override render(): TemplateResult {
    const p = getVoiceToolbarPresentation(
      this.voiceChrome,
      getVoicePreferences(),
      getEffectiveVoiceMode(),
      this.providerStatus
    );
    if (p.noProvider) return this.renderNoProvider(p);
    const proactive = this.proactiveState;
    const showProactiveStrip = voiceModeEnabled() && !p.handsFree;
    const showStop = this.voiceChrome.playbackActive;
    const showListenHere =
      this.voiceChrome.connectionState === 'connected' &&
      proactive.allowAnnouncements &&
      !proactive.muted &&
      proactive.playbackOwnerElsewhere;
    const updateCountLabel =
      proactive.unreadPendingCount === 1 ? '1 update' : `${proactive.unreadPendingCount} updates`;
    return html`
      <span class="voice-toolbar-control" data-voice-dot=${p.dotState}>
        <button
          type="button"
          class="voice-mic-btn"
          aria-label=${p.ariaLabel}
          title=${p.title}
          aria-pressed=${p.ariaPressed}
          data-input-status=${p.meterStatus ?? nothing}
          aria-disabled=${p.unavailable ? 'true' : nothing}
          data-unavailable=${p.unavailable ? 'true' : nothing}
          @pointerdown=${this.handlePointerDown}
          @pointerup=${this.handlePointerUp}
          @pointercancel=${this.handlePointerCancel}
          @lostpointercapture=${this.handleLostPointerCapture}
          @keydown=${this.handleKeyDown}
          @keyup=${this.handleKeyUp}
          @blur=${this.handleBlur}
          @click=${this.handleClick}
        >
          ${p.meterLevel === null
            ? html`<sl-icon name=${p.iconName} aria-hidden="true"></sl-icon>`
            : this.renderMicGlyph(p.meterLevel)}
        </button>
        <span class="voice-meter-status" role="status" data-voice-meter-status>${p.meterText}</span>
        <span
          class="voice-meter-status"
          role="status"
          aria-live="polite"
          data-voice-turn-announcement
          >${this.turnAnnouncement}</span
        >
        ${p.longMessageText
          ? html`<span class="voice-turn-label" data-voice-long-message data-warning="true"
              >${p.longMessageText}</span
            >`
          : p.turnLabel
            ? html`<span class="voice-turn-label" data-voice-turn-label title=${p.turnLabel}
                >${p.turnLabel}</span
              >`
            : nothing}
        <span class="voice-status-dot" data-dot-state=${p.dotState} aria-hidden="true"></span>

        ${showProactiveStrip
          ? html`
              <span class="voice-proactive-controls" data-voice-proactive-toolbar>
                ${proactive.unreadPendingCount > 0
                  ? html`
                      <a
                        class="voice-updates-badge"
                        href="/voice?tab=updates"
                        data-voice-updates-badge
                      >
                        <sl-icon name="bell" aria-hidden="true"></sl-icon>
                        ${updateCountLabel}
                      </a>
                    `
                  : nothing}
                <button
                  type="button"
                  class="voice-proactive-btn"
                  data-voice-mute-updates
                  aria-pressed=${proactive.muted ? 'true' : 'false'}
                  aria-label="Mute updates on this device"
                  title=${proactive.muted
                    ? 'Updates muted on this device. Click to unmute.'
                    : 'Mute updates on this device'}
                  @click=${this.handleMuteUpdatesClick}
                >
                  <sl-icon
                    name=${proactive.muted ? 'volume-mute' : 'volume-up'}
                    aria-hidden="true"
                  ></sl-icon>
                </button>
                ${proactive.muteSyncFailed
                  ? html`
                      <button
                        type="button"
                        class="voice-retry-sync-btn"
                        data-voice-mute-retry-sync
                        @click=${this.handleRetryMuteSyncClick}
                      >
                        Muted here · Retry sync
                      </button>
                    `
                  : nothing}
                ${showListenHere
                  ? html`
                      <button
                        type="button"
                        class="voice-proactive-btn"
                        data-voice-listen-here
                        @click=${this.handleListenHereClick}
                      >
                        Listen here
                      </button>
                    `
                  : nothing}
                ${showStop
                  ? html`
                      <button
                        type="button"
                        class="voice-stop-btn"
                        data-voice-stop
                        @click=${this.handleStopClick}
                      >
                        <sl-icon name="stop-circle" aria-hidden="true"></sl-icon>
                        Stop
                      </button>
                    `
                  : nothing}
              </span>
            `
          : nothing}
      </span>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-voice-mic-button': ScionVoiceMicButton;
  }
}
