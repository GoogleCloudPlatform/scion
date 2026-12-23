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
 * Tab-scoped identity and continuation persistence for Voice Mode continuity
 * (ptone/scion#12550).
 *
 * - `continuation_id` (`vc_...`) lives in `sessionStorage` so it survives page
 *   reloads and Hub failover without leaking across unrelated browser tabs.
 * - `device_id` (`vd_<uuid>`) lives in `sessionStorage` per tab, with a
 *   `BroadcastChannel('scion-voice-device')` clone-detection handshake so
 *   duplicated tabs regenerate a fresh `device_id` and drop the copied
 *   `continuation_id`.
 * - `installation_id` (`vi_<uuid>`) lives in `localStorage` as an optional
 *   opaque browser-profile identifier (<= 128 chars) for per-device preferences.
 */

export const CONTINUATION_STORAGE_KEY = 'scion-voice-continuation-id';
export const DEVICE_ID_STORAGE_KEY = 'scion-voice-device-id';
export const INSTALLATION_ID_STORAGE_KEY = 'scion-voice-installation-id';
export const VOICE_DEVICE_CHANNEL_NAME = 'scion-voice-device';

function randomTokenSuffix(): string {
  if (typeof crypto !== 'undefined' && typeof crypto.randomUUID === 'function') {
    return crypto.randomUUID();
  }
  return `${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 12)}`;
}

function sanitizeIdentifier(value: string | null | undefined, maxLen = 128): string | null {
  if (typeof value !== 'string') return null;
  const trimmed = value.trim();
  if (!trimmed || trimmed.length > maxLen) return null;
  for (let i = 0; i < trimmed.length; i++) {
    const code = trimmed.charCodeAt(i);
    if (code < 0x20 || code === 0x7f) return null;
  }
  return trimmed;
}

function safeStorageGet(storage: Storage | null | undefined, key: string): string | null {
  try {
    return storage?.getItem(key) ?? null;
  } catch {
    return null;
  }
}

function safeStorageSet(storage: Storage | null | undefined, key: string, value: string): void {
  try {
    storage?.setItem(key, value);
  } catch {
    // Private browsing or quota errors must not crash Voice Mode.
  }
}

function safeStorageRemove(storage: Storage | null | undefined, key: string): void {
  try {
    storage?.removeItem(key);
  } catch {
    // Ignore storage removal errors.
  }
}

export interface VoiceContinuityStorageOptions {
  readonly sessionStorage?: Storage | null;
  readonly localStorage?: Storage | null;
  readonly broadcastChannelFactory?: (name: string) => BroadcastChannel;
  readonly onDeviceCloned?: (nextDeviceId: string) => void;
}

interface DeviceChannelMessage {
  kind: 'hello' | 'dup';
  deviceId: string;
  nonce: string;
}

export class VoiceContinuityStorage {
  private readonly sessionStore: Storage | null;
  private readonly localStore: Storage | null;
  private readonly onDeviceCloned: ((nextDeviceId: string) => void) | undefined;
  private readonly instanceNonce: string;
  private deviceId: string;
  private continuationId: string | null;
  private installationId: string;
  private channel: BroadcastChannel | null = null;

  constructor(options: VoiceContinuityStorageOptions = {}) {
    this.sessionStore =
      options.sessionStorage !== undefined
        ? options.sessionStorage
        : typeof window !== 'undefined'
          ? window.sessionStorage
          : null;
    this.localStore =
      options.localStorage !== undefined
        ? options.localStorage
        : typeof window !== 'undefined'
          ? window.localStorage
          : null;
    this.onDeviceCloned = options.onDeviceCloned;
    this.instanceNonce = randomTokenSuffix();

    const storedDevice = sanitizeIdentifier(
      safeStorageGet(this.sessionStore, DEVICE_ID_STORAGE_KEY)
    );
    this.deviceId = storedDevice ?? `vd_${randomTokenSuffix()}`;
    if (!storedDevice) {
      safeStorageSet(this.sessionStore, DEVICE_ID_STORAGE_KEY, this.deviceId);
    }

    this.continuationId = sanitizeIdentifier(
      safeStorageGet(this.sessionStore, CONTINUATION_STORAGE_KEY),
      96
    );

    const storedInstall = sanitizeIdentifier(
      safeStorageGet(this.localStore, INSTALLATION_ID_STORAGE_KEY)
    );
    this.installationId = storedInstall ?? `vi_${randomTokenSuffix()}`;
    if (!storedInstall) {
      safeStorageSet(this.localStore, INSTALLATION_ID_STORAGE_KEY, this.installationId);
    }

    this.attachBroadcastChannel(options.broadcastChannelFactory);
  }

  getDeviceId(): string {
    return this.deviceId;
  }

  getContinuationId(): string | null {
    return this.continuationId;
  }

  getInstallationId(): string {
    return this.installationId;
  }

  setContinuationId(token: string | null | undefined): void {
    const clean = sanitizeIdentifier(token, 96);
    this.continuationId = clean;
    if (clean) {
      safeStorageSet(this.sessionStore, CONTINUATION_STORAGE_KEY, clean);
    } else {
      safeStorageRemove(this.sessionStore, CONTINUATION_STORAGE_KEY);
    }
  }

  /** Clears the tab's continuation token (e.g. on account teardown or user switch). */
  clearContinuationId(): void {
    this.setContinuationId(null);
  }

  /** Regenerates device_id and clears any copied continuation token (tab clone guard). */
  regenerateDeviceIdentity(): string {
    this.deviceId = `vd_${randomTokenSuffix()}`;
    safeStorageSet(this.sessionStore, DEVICE_ID_STORAGE_KEY, this.deviceId);
    this.clearContinuationId();
    this.onDeviceCloned?.(this.deviceId);
    return this.deviceId;
  }

  destroy(): void {
    if (this.channel) {
      try {
        this.channel.close();
      } catch {
        // Ignore close errors.
      }
      this.channel = null;
    }
  }

  private attachBroadcastChannel(factory?: (name: string) => BroadcastChannel): void {
    try {
      const ch = factory
        ? factory(VOICE_DEVICE_CHANNEL_NAME)
        : typeof BroadcastChannel !== 'undefined'
          ? new BroadcastChannel(VOICE_DEVICE_CHANNEL_NAME)
          : null;
      if (!ch) return;
      this.channel = ch;
      ch.onmessage = (event: MessageEvent) => {
        const data = event.data as Partial<DeviceChannelMessage> | null;
        if (!data || typeof data !== 'object') return;
        if (data.nonce === this.instanceNonce) return;
        if (data.kind === 'hello' && data.deviceId === this.deviceId) {
          // Existing live tab owns this deviceId: notify the newly opened clone.
          try {
            ch.postMessage({
              kind: 'dup',
              deviceId: this.deviceId,
              nonce: this.instanceNonce,
            } satisfies DeviceChannelMessage);
          } catch {
            // Ignore postMessage failures.
          }
        } else if (data.kind === 'dup' && data.deviceId === this.deviceId) {
          // Another live tab already owns our copied sessionStorage deviceId.
          this.regenerateDeviceIdentity();
        }
      };
      ch.postMessage({
        kind: 'hello',
        deviceId: this.deviceId,
        nonce: this.instanceNonce,
      } satisfies DeviceChannelMessage);
    } catch {
      // BroadcastChannel unavailable in this environment; continue safely.
    }
  }
}
