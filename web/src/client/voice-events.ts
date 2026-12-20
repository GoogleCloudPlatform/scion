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
 * Zero-dependency event constants and header-visible snapshot types for Voice Mode.
 * Imported statically by header.ts and main.ts; keeps all protocol, audio, and
 * controller logic out of the initial entry bundle.
 */

/** Canonical three-state microphone privacy states matching pkg/voiceproto. */
export type VoiceMicState = 'mic_off' | 'on_device' | 'sending';

/** Exact user-visible labels for each VoiceMicState. */
export const VOICE_MIC_STATE_LABELS: Readonly<Record<VoiceMicState, string>> = {
  mic_off: 'Mic off',
  on_device: 'On device',
  sending: 'Sending',
};

/** Compact snapshot published to app-shell chrome (e.g. header.ts). */
export interface VoiceChromeSnapshot {
  readonly micState: VoiceMicState;
  readonly pendingReplyCount: number;
  readonly playbackActive: boolean;
}

/** Dispatched on window whenever Voice Mode chrome state changes. */
export const VOICE_STATE_CHANGED_EVENT = 'scion:voice-state-changed';

/**
 * Dispatched on window by header.ts (or any app-shell control) to immediately
 * stop microphone capture while preserving pending replies and cards.
 */
export const VOICE_REQUEST_MIC_OFF_EVENT = 'scion:voice-request-mic-off';

let latestChromeSnapshot: VoiceChromeSnapshot = {
  micState: 'mic_off',
  pendingReplyCount: 0,
  playbackActive: false,
};

/** Returns the latest Voice chrome snapshot for newly mounted header elements. */
export function getVoiceChromeSnapshot(): VoiceChromeSnapshot {
  return latestChromeSnapshot;
}

/** Publishes a new Voice chrome snapshot to window listeners. */
export function publishVoiceChromeSnapshot(snapshot: VoiceChromeSnapshot): void {
  latestChromeSnapshot = snapshot;
  if (typeof window !== 'undefined' && typeof window.dispatchEvent === 'function') {
    window.dispatchEvent(
      new CustomEvent<VoiceChromeSnapshot>(VOICE_STATE_CHANGED_EVENT, { detail: snapshot })
    );
  }
}

/** Requests immediate microphone teardown from any view without importing the controller. */
export function requestVoiceMicOff(): void {
  if (typeof window !== 'undefined' && typeof window.dispatchEvent === 'function') {
    window.dispatchEvent(new CustomEvent(VOICE_REQUEST_MIC_OFF_EVENT));
  }
}
