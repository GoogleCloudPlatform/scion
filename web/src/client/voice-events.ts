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
 * Zero-dependency event constants, preference/capability seam, and chrome
 * snapshot types for Voice Mode (VM-3A <-> VM-3B).
 *
 * Imported statically by header.ts, feature-flags.ts, and main.ts; keeps all
 * protocol, audio, UI, and controller logic out of the initial entry bundle.
 */

import type { VoiceInputMeterView } from './voice-input-meter.js';

/** Canonical three-state microphone privacy states matching pkg/voiceproto. */
export type VoiceMicState = 'mic_off' | 'on_device' | 'sending';

/** Supported Voice Mode activation modes. */
export type VoiceActivationMode = 'push_to_talk' | 'toggle_talk' | 'hotword';

/** User's saved voice activation preferences (hydrated by VM-3B / /auth/me). */
export interface VoicePreferencesState {
  readonly mode: VoiceActivationMode;
  readonly hotwordPhrases: readonly string[];
}

/** Client/browser voice activation capability flags. */
export interface VoiceCapabilitiesState {
  readonly hotwordAvailable: boolean;
  readonly toggleTalkAvailable: boolean;
}

/** Voice WebSocket transport connection states. */
export type VoiceConnectionState = 'disconnected' | 'connecting' | 'connected';

/** Exact user-visible labels for each VoiceMicState. */
export const VOICE_MIC_STATE_LABELS: Readonly<Record<VoiceMicState, string>> = {
  mic_off: 'Mic off',
  on_device: 'On device',
  sending: 'Sending',
};

/** Visible label for hands-free waiting, replacing the ambiguous "On device". */
export const VOICE_LISTENING_FOR_SPEECH_LABEL = 'Listening for speech';

/** Label for the mic state pill; hands-free capture before speech reads "Listening for speech". */
export function voiceMicStateLabel(
  micState: VoiceMicState,
  turnPhase: VoiceTurnPhase = 'idle'
): string {
  if (micState === 'on_device' && turnPhase !== 'idle') return VOICE_LISTENING_FOR_SPEECH_LABEL;
  return VOICE_MIC_STATE_LABELS[micState];
}

/** Listening phase for hands-free turn detection (orthogonal to `VoiceMicState`). */
export type VoiceTurnPhase = 'idle' | 'listening' | 'hearing' | 'finalizing';

/** How turn boundaries are decided in toggle-talk mode. */
export type VoiceTurnDetection = 'manual' | 'auto';

/** Compact snapshot published to app-shell chrome (e.g. voice-mic-button.ts). */
export interface VoiceChromeSnapshot {
  readonly micState: VoiceMicState;
  readonly connectionState: VoiceConnectionState;
  readonly localListening: boolean;
  readonly pendingReplyCount: number;
  readonly playbackActive: boolean;
  readonly errorMessage: string | null;
  /** Browser-local capture level for the toolbar mic glyph; null/absent when not capturing. */
  readonly inputMeter?: VoiceInputMeterView | null | undefined;
  /** Hands-free listening phase; absent or `idle` outside automatic turn detection. */
  readonly turnPhase?: VoiceTurnPhase | undefined;
  /** Committed turns that have not yet produced a receipt. */
  readonly pendingTurns?: number | undefined;
  /** Why the microphone stopped on its own (hidden tab, idle, connection loss...); null otherwise. */
  readonly micOffReason?: string | null | undefined;
  /** True once the current message is long enough that recording will soon stop unsent. */
  readonly longMessageWarning?: boolean | undefined;
}

export const VOICE_STATE_CHANGED_EVENT = 'scion:voice-state-changed';
export const VOICE_REQUEST_MIC_OFF_EVENT = 'scion:voice-request-mic-off';
export const VOICE_PREFERENCES_CHANGED_EVENT = 'scion:voice-preferences-changed';
export const VOICE_CAPABILITIES_CHANGED_EVENT = 'scion:voice-capabilities-changed';
export const VOICE_EXPERIMENT_CHANGED_EVENT = 'scion:voice-experiment-changed';

export interface VoiceExperimentChangedDetail {
  readonly enabled: boolean;
}

const DEFAULT_SNAPSHOT: VoiceChromeSnapshot = Object.freeze({
  micState: 'mic_off',
  connectionState: 'disconnected',
  localListening: false,
  pendingReplyCount: 0,
  playbackActive: false,
  errorMessage: null,
});

const DEFAULT_PREFS: VoicePreferencesState = Object.freeze({
  mode: 'push_to_talk',
  hotwordPhrases: Object.freeze([]),
});

const DEFAULT_CAPS: VoiceCapabilitiesState = Object.freeze({
  hotwordAvailable: false,
  toggleTalkAvailable: true,
});

let latestSnapshot: VoiceChromeSnapshot = DEFAULT_SNAPSHOT;
let prefs: VoicePreferencesState = DEFAULT_PREFS;
let caps: VoiceCapabilitiesState = DEFAULT_CAPS;

function emit<T>(name: string, detail?: T): void {
  if (typeof window !== 'undefined' && typeof window.dispatchEvent === 'function') {
    window.dispatchEvent(
      detail === undefined ? new CustomEvent(name) : new CustomEvent(name, { detail })
    );
  }
}

export function getVoiceChromeSnapshot(): VoiceChromeSnapshot {
  return latestSnapshot;
}

export function publishVoiceChromeSnapshot(snapshot: VoiceChromeSnapshot): void {
  latestSnapshot = snapshot;
  emit(VOICE_STATE_CHANGED_EVENT, snapshot);
}

export function getVoicePreferences(): VoicePreferencesState {
  return prefs;
}

export function setVoicePreferences(next: Partial<VoicePreferencesState> | null | undefined): void {
  const mode =
    next?.mode === 'push_to_talk' || next?.mode === 'toggle_talk' || next?.mode === 'hotword'
      ? next.mode
      : next == null
        ? 'push_to_talk'
        : prefs.mode;
  const phrases =
    next == null
      ? DEFAULT_PREFS.hotwordPhrases
      : Array.isArray(next.hotwordPhrases)
        ? Object.freeze(next.hotwordPhrases.filter((p): p is string => typeof p === 'string'))
        : prefs.hotwordPhrases;

  if (
    mode === prefs.mode &&
    phrases.length === prefs.hotwordPhrases.length &&
    phrases.every((v, i) => v === prefs.hotwordPhrases[i])
  ) {
    return;
  }
  prefs = Object.freeze({ mode, hotwordPhrases: phrases });
  emit(VOICE_PREFERENCES_CHANGED_EVENT, prefs);
}

/**
 * Hydrates Voice preferences from a UserPreferences payload (e.g. /auth/me).
 * Only defaults to 'push_to_talk' when the preference is absent/empty.
 */
export function hydrateVoicePreferences(
  raw?: {
    voiceMode?: string | undefined;
    voiceHotwordPhrases?: readonly string[] | undefined;
    voiceTurnDetection?: string | undefined;
  } | null
): void {
  const mode: VoiceActivationMode =
    raw?.voiceMode === 'push_to_talk' ||
    raw?.voiceMode === 'toggle_talk' ||
    raw?.voiceMode === 'hotword'
      ? raw.voiceMode
      : 'push_to_talk';
  const hotwordPhrases = Array.isArray(raw?.voiceHotwordPhrases)
    ? raw.voiceHotwordPhrases.filter((p): p is string => typeof p === 'string')
    : [];
  setVoicePreferences({ mode, hotwordPhrases });
  // setVoiceTurnDetection maps anything but 'auto' to 'manual'.
  setVoiceTurnDetection(raw?.voiceTurnDetection as VoiceTurnDetection);
}

let turnDetection: VoiceTurnDetection = 'manual';

/** Saved turn-detection preference. Automatic only takes effect while its experiment is enabled. */
export function getVoiceTurnDetection(): VoiceTurnDetection {
  return turnDetection;
}

export function setVoiceTurnDetection(next: VoiceTurnDetection): void {
  const value: VoiceTurnDetection = next === 'auto' ? 'auto' : 'manual';
  if (value === turnDetection) return;
  turnDetection = value;
  emit(VOICE_PREFERENCES_CHANGED_EVENT, prefs);
}

export function getVoiceCapabilities(): VoiceCapabilitiesState {
  return caps;
}

export function setVoiceCapabilities(next: Partial<VoiceCapabilitiesState>): void {
  const hotwordAvailable =
    typeof next.hotwordAvailable === 'boolean' ? next.hotwordAvailable : caps.hotwordAvailable;
  const toggleTalkAvailable =
    typeof next.toggleTalkAvailable === 'boolean'
      ? next.toggleTalkAvailable
      : caps.toggleTalkAvailable;
  if (
    hotwordAvailable === caps.hotwordAvailable &&
    toggleTalkAvailable === caps.toggleTalkAvailable
  ) {
    return;
  }
  caps = Object.freeze({ hotwordAvailable, toggleTalkAvailable });
  emit(VOICE_CAPABILITIES_CHANGED_EVENT, caps);
}

/**
 * Returns the effective activation mode, or `null` when the saved mode is
 * currently unavailable. Defaults to `'push_to_talk'` only when preferences
 * are absent. Never substitutes another live mode or arms the microphone.
 */
export function getEffectiveVoiceMode(): VoiceActivationMode | null {
  if (prefs.mode === 'hotword' && !caps.hotwordAvailable) return null;
  if (prefs.mode === 'toggle_talk' && !caps.toggleTalkAvailable) return null;
  return prefs.mode;
}

export function publishVoiceExperimentChanged(enabled: boolean): void {
  emit<VoiceExperimentChangedDetail>(VOICE_EXPERIMENT_CHANGED_EVENT, { enabled });
}

export function requestVoiceMicOff(): void {
  emit(VOICE_REQUEST_MIC_OFF_EVENT);
}

/** @internal test-only: resets all voice-events module state to defaults. */
export function resetVoiceEventsStateForTests(): void {
  latestSnapshot = DEFAULT_SNAPSHOT;
  prefs = DEFAULT_PREFS;
  caps = DEFAULT_CAPS;
  turnDetection = 'manual';
}
