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
 * Pure phrase resolution and user-visible copy helpers for local hotword mode.
 *
 * Imported only by lazy-loaded voice surfaces (voice-mic-button, voice page,
 * profile-voice page, voice-hotword-engine) — never in assets/main.js.
 */

export const DEFAULT_HOTWORD_PHRASE = 'Hey Scion';
export const HOTWORD_ENABLE_BUTTON_COPY = 'Enable hotword on this device';
export const HOTWORD_SENSITIVE_HINT =
  'Sensitive may hear you more often. Similar words can wake it too.';
export const HOTWORD_NO_SPEECH_COPY = "I didn't hear a request.";

export type HotwordUiState =
  | 'disarmed'
  | 'preparing'
  | 'waiting'
  | 'listening'
  | 'stopped'
  | 'unavailable';

export interface HotwordPhraseResolution {
  /** Phrase to display in UI (either saved first phrase or default "Hey Scion"). */
  readonly activePhrase: string;
  /** True only when the active phrase is supported in this lab ("Hey Scion"). */
  readonly supported: boolean;
  /** True when the saved array is empty and we defaulted to "Hey Scion" without writing it back. */
  readonly isDefault: boolean;
  /** Any additional saved phrases after index 0 (preserved but inactive). */
  readonly inactivePhrases: readonly string[];
  /** Non-null when the user saved a custom first phrase that is unsupported in this lab. */
  readonly customUnavailablePhrase: string | null;
}

/**
 * Resolves the saved Profile phrase array without mutating or writing back to it.
 *
 * - Empty list defaults to "Hey Scion" without writing it back.
 * - Only "Hey Scion" (case-insensitive) is supported in this lab.
 * - If a custom phrase is first, marks it as saved-but-unavailable (never silently switches).
 * - If "Hey Scion" is first, marks it active and any subsequent phrases inactive.
 */
export function resolveHotwordPhraseState(
  savedPhrases: readonly string[]
): HotwordPhraseResolution {
  if (!savedPhrases || savedPhrases.length === 0) {
    return {
      activePhrase: DEFAULT_HOTWORD_PHRASE,
      supported: true,
      isDefault: true,
      inactivePhrases: [],
      customUnavailablePhrase: null,
    };
  }
  const first = savedPhrases[0].trim();
  const inactivePhrases = savedPhrases.slice(1);
  if (first.toLowerCase() === DEFAULT_HOTWORD_PHRASE.toLowerCase()) {
    return {
      activePhrase: first || DEFAULT_HOTWORD_PHRASE,
      supported: true,
      isDefault: false,
      inactivePhrases,
      customUnavailablePhrase: null,
    };
  }
  return {
    activePhrase: first,
    supported: false,
    isDefault: false,
    inactivePhrases,
    customUnavailablePhrase: first,
  };
}

export function hotwordExplanationCopy(phrase: string): string {
  return `Your microphone listens locally for '${phrase}'. Live receives audio only after activation.`;
}

export function hotwordDisarmedExplanationCopy(phrase: string): string {
  return `When enabled, your microphone listens locally for '${phrase}'. Live receives audio only after activation.`;
}

export function hotwordWaitingCopy(phrase: string): string {
  return `Waiting for '${phrase}' · On device`;
}
