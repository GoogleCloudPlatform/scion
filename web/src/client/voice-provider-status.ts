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
 * Toolbar-level knowledge of whether the Hub has a voice provider configured
 * (ptone/scion#12639).
 *
 * Reads GET /api/v1/voice/voices, which is a plain catalog read: it never
 * touches the microphone, an AudioContext or the voice WebSocket. Only a
 * successful response whose `provider` is the empty string means "confirmed no
 * provider". Everything else (loading, network failure, policy denial, rate
 * limit, a 5xx, an unparsable or incomplete body, `status: "unavailable"` for a
 * configured provider with missing credentials) stays `unknown` so the normal
 * controls remain and any real error surfaces on activation. Credential
 * details are never read or retained.
 */

import { apiFetch } from './api.js';

export type VoiceProviderStatus = 'unknown' | 'configured' | 'unconfigured';

export const VOICE_PROVIDER_STATUS_CHANGED_EVENT = 'scion:voice-provider-status-changed';
/** Dispatch to force a re-check (for example after the admin saves Voice settings). */
export const VOICE_PROVIDER_REFRESH_EVENT = 'scion:voice-provider-refresh';

let status: VoiceProviderStatus = 'unknown';
let token = 0;
let inFlight: Promise<void> | null = null;
let rerun = false;

export function getVoiceProviderStatus(): VoiceProviderStatus {
  return status;
}

function setStatus(next: VoiceProviderStatus): void {
  if (next === status) return;
  status = next;
  if (typeof window !== 'undefined') {
    window.dispatchEvent(new CustomEvent(VOICE_PROVIDER_STATUS_CHANGED_EVENT, { detail: next }));
  }
}

/** Classifies a catalog response body. Strict: only a string `provider` counts. */
export function classifyVoiceProviderBody(body: unknown): VoiceProviderStatus {
  if (body === null || typeof body !== 'object') return 'unknown';
  const provider = (body as { provider?: unknown }).provider;
  if (typeof provider !== 'string') return 'unknown';
  return provider === '' ? 'unconfigured' : 'configured';
}

async function fetchOnce(): Promise<void> {
  const mine = ++token;
  let next: VoiceProviderStatus = 'unknown';
  try {
    const res = await apiFetch('/api/v1/voice/voices', { suppressAccessDeniedToast: true });
    if (res.ok) next = classifyVoiceProviderBody(await res.json());
  } catch {
    next = 'unknown';
  }
  if (mine !== token) return;
  setStatus(next);
}

/**
 * Re-checks the provider. Concurrent calls coalesce; a call made while a check
 * is in flight schedules exactly one follow-up so a newer configuration wins.
 */
export function refreshVoiceProviderStatus(): Promise<void> {
  if (inFlight) {
    rerun = true;
    return inFlight;
  }
  inFlight = (async () => {
    try {
      do {
        rerun = false;
        await fetchOnce();
      } while (rerun);
    } finally {
      inFlight = null;
    }
  })();
  return inFlight;
}

/** Clears the confirmed state (account change, sign-out, tests). */
export function resetVoiceProviderStatus(): void {
  token++;
  rerun = false;
  inFlight = null;
  setStatus('unknown');
}
