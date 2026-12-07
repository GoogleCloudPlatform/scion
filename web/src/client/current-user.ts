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
 * Own-tab and same-origin cross-tab propagation for current-user profile
 * updates (e.g., display name edits on Profile -> Settings).
 */

export interface CurrentUserUpdate {
  id: string;
  displayName: string;
}

export const CURRENT_USER_UPDATED_EVENT = 'scion:user-updated';
const BROADCAST_CHANNEL_NAME = 'scion:user';

interface BroadcastPayload {
  type: 'user-updated';
  id: string;
  displayName: string;
}

declare global {
  interface Window {
    __SCION_DATA__?: {
      user?: {
        id?: string;
        name?: string;
        [key: string]: unknown;
      };
      [key: string]: unknown;
    };
  }
}

let channel: BroadcastChannel | null = null;
let channelInitialized = false;

function patchBootUser(u: CurrentUserUpdate): void {
  if (typeof window === 'undefined') return;
  const bootUser = window.__SCION_DATA__?.user;
  if (bootUser && (!bootUser.id || bootUser.id === u.id)) {
    bootUser.name = u.displayName;
  }
}

function dispatchWindowEvent(u: CurrentUserUpdate): void {
  if (typeof window === 'undefined' || typeof window.dispatchEvent !== 'function') return;
  window.dispatchEvent(
    new CustomEvent<CurrentUserUpdate>(CURRENT_USER_UPDATED_EVENT, { detail: u })
  );
}

function ensureChannel(): BroadcastChannel | null {
  if (channelInitialized) return channel;
  channelInitialized = true;
  if (typeof BroadcastChannel === 'undefined') return null;
  try {
    channel = new BroadcastChannel(BROADCAST_CHANNEL_NAME);
    channel.addEventListener('message', (event: MessageEvent<unknown>) => {
      const data = event.data as Partial<BroadcastPayload> | null;
      if (
        !data ||
        data.type !== 'user-updated' ||
        typeof data.id !== 'string' ||
        typeof data.displayName !== 'string'
      ) {
        return;
      }
      const update: CurrentUserUpdate = { id: data.id, displayName: data.displayName };
      patchBootUser(update);
      dispatchWindowEvent(update);
    });
  } catch {
    channel = null;
  }
  return channel;
}

/**
 * Subscribe to current-user profile updates from this tab or other same-origin
 * tabs via BroadcastChannel. Returns an unsubscribe function.
 */
export function onCurrentUserUpdated(cb: (u: CurrentUserUpdate) => void): () => void {
  ensureChannel();
  if (typeof window === 'undefined' || typeof window.addEventListener !== 'function') {
    return () => {};
  }
  const listener = (e: Event): void => {
    const detail = (e as CustomEvent<CurrentUserUpdate>).detail;
    if (detail && typeof detail.id === 'string' && typeof detail.displayName === 'string') {
      cb(detail);
    }
  };
  window.addEventListener(CURRENT_USER_UPDATED_EVENT, listener);
  return () => {
    window.removeEventListener(CURRENT_USER_UPDATED_EVENT, listener);
  };
}

/**
 * Publish a current-user display name update to this tab and other same-origin
 * tabs. Updates `window.__SCION_DATA__.user.name` when present, dispatches the
 * `scion:user-updated` window event, and posts to `BroadcastChannel('scion:user')`.
 */
export function publishCurrentUserUpdated(u: CurrentUserUpdate): void {
  patchBootUser(u);
  dispatchWindowEvent(u);
  const ch = ensureChannel();
  if (ch) {
    try {
      const payload: BroadcastPayload = {
        type: 'user-updated',
        id: u.id,
        displayName: u.displayName,
      };
      ch.postMessage(payload);
    } catch {
      // Ignore BroadcastChannel post failures in restricted environments.
    }
  }
}

/** @internal test-only: closes and resets the BroadcastChannel singleton. */
export function resetCurrentUserChannelForTests(): void {
  try {
    channel?.close();
  } catch {
    // Ignore close errors.
  }
  channel = null;
  channelInitialized = false;
}
