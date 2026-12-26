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
 * Shared authentication utilities.
 *
 * Extracted from the individual shell components so all shells use the same
 * logout logic (design doc Section 4.1: "fix in place and share").
 */

import { browserPath, loadPage } from '../client/navigation.js';

/**
 * Custom event dispatched on `window` before the logout POST begins.
 * Listeners must run synchronously or queue microtask-level cleanup;
 * the redirect follows as soon as the POST resolves.
 */
export const ACCOUNT_TEARDOWN_EVENT = 'scion:account-teardown';

/** Header sent on POST /auth/logout to clear this browser's presence lease. */
export const PRESENCE_CLIENT_HEADER = 'X-Scion-Presence-Client';

const PRESENCE_CLIENT_ID_RE = /^[A-Za-z0-9_-]{1,64}$/;
const BROWSER_ID_KEY = 'scion:sse:browser-id';
const TAB_ID_KEY = 'scion:sse:tab-id';

let activePresenceClientId: string | null = null;

/** Registers the active presence clientId (cleared on controller stop/teardown). */
export function setActivePresenceClientId(clientId: string | null): void {
  activePresenceClientId = clientId && PRESENCE_CLIENT_ID_RE.test(clientId) ? clientId : null;
}

function readStoredPresenceClientId(): string | null {
  try {
    if (typeof BroadcastChannel !== 'undefined') {
      if (typeof localStorage !== 'undefined') {
        const stored = localStorage.getItem(BROWSER_ID_KEY);
        if (stored && PRESENCE_CLIENT_ID_RE.test(stored)) return stored;
      }
      return null;
    }
    if (typeof sessionStorage !== 'undefined') {
      const stored = sessionStorage.getItem(TAB_ID_KEY);
      if (stored && PRESENCE_CLIENT_ID_RE.test(stored)) return stored;
    }
  } catch {
    // Storage may be unavailable in private/sandboxed contexts.
  }
  return null;
}

function resolvePresenceClientId(): string | null {
  return activePresenceClientId ?? readStoredPresenceClientId();
}

export interface AccountTeardownDetail {
  /** Reason the teardown was triggered. */
  readonly reason: 'logout' | 'auth-expired';
}

/**
 * Perform a logout by POSTing to the auth endpoint and redirecting to login.
 * The paths get the Vite BASE_URL (browserPath) so they work behind a reverse proxy.
 *
 * Before the POST, dispatches a `scion:account-teardown` event so that
 * cross-tab terminal coordinators and other subsystems can dispose resources
 * while the document is still alive.
 */
export function performLogout(): void {
  // Capture before dispatchTeardown('logout') clears the active controller's clientId.
  const presenceClientId = resolvePresenceClientId();
  dispatchTeardown('logout');
  const init: RequestInit = {
    method: 'POST',
    credentials: 'include',
  };
  if (presenceClientId) {
    init.headers = { [PRESENCE_CLIENT_HEADER]: presenceClientId };
  }
  // Direct: client/api.ts imports this module for dispatchTeardown, so
  // using apiFetch here would make an import cycle.
  // eslint-disable-next-line no-restricted-globals -- client/api.ts imports this module (import cycle)
  fetch(browserPath('/auth/logout'), init)
    .then(() => {
      loadPage('/auth/login');
    })
    .catch((error) => {
      console.error('Logout failed:', error);
    });
}

/**
 * Dispatch the teardown event for external callers (e.g. auth-expiry detection).
 * Does not trigger logout itself — the caller is responsible for any redirect.
 */
export function dispatchTeardown(reason: AccountTeardownDetail['reason']): void {
  window.dispatchEvent(
    new CustomEvent<AccountTeardownDetail>(ACCOUNT_TEARDOWN_EVENT, {
      detail: { reason },
    })
  );
}
