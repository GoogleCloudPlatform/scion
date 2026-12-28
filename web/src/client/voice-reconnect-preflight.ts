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
 * Same-user `/auth/me` preflight for an explicit Voice reconnect.
 *
 * This is a preflight only: it does not renew credentials and does not prove
 * the WebSocket will be authorized. A pass allows exactly one fresh handshake;
 * the caller must still wait for `session.ready` before showing connected.
 *
 * Every failure (identity mismatch, malformed body, any HTTP status, network
 * error, cancellation) is the same fail-closed result, so a caller cannot infer
 * or display a cause. The helper starts no timers, no retries, no socket, and
 * never touches the microphone.
 */

import { apiFetch, type ApiFetchOptions } from './api.js';

/** The only copy shown after a failed or refused preflight. */
export const RECONNECT_PREFLIGHT_COPY = 'Live disconnected. Reconnect to check your access.';

export type ReconnectPreflightResult =
  | {
      ok: true;
      /** Returns true exactly once: the permit for one fresh handshake. */
      consumeHandshake: () => boolean;
    }
  | { ok: false; copy: typeof RECONNECT_PREFLIGHT_COPY };

export type FetchAuthMe = (path: string, init: ApiFetchOptions) => Promise<Response>;

export interface ReconnectPreflight {
  /**
   * Checks that the current session still belongs to `expectedUserId`.
   * Concurrent calls share one request and one handshake permit; the request is cancelled only when
   * every waiting caller's signal has aborted.
   */
  run(expectedUserId: string, signal?: AbortSignal): Promise<ReconnectPreflightResult>;
}

function denied(): ReconnectPreflightResult {
  return { ok: false, copy: RECONNECT_PREFLIGHT_COPY };
}

/**
 * One permit per successful flight, shared by every caller that joined it.
 * A caller whose own signal has aborted cannot spend it, and failing to spend
 * it leaves the permit for a surviving caller.
 */
function allowed(permit: { spent: boolean }, signal?: AbortSignal): ReconnectPreflightResult {
  return {
    ok: true,
    consumeHandshake: (): boolean => {
      if (signal?.aborted || permit.spent) return false;
      permit.spent = true;
      return true;
    },
  };
}

export function createReconnectPreflight(
  fetchAuthMe: FetchAuthMe = (path, init) => apiFetch(path, init)
): ReconnectPreflight {
  interface Flight {
    expectedUserId: string;
    controller: AbortController;
    waiters: number;
    permit: { spent: boolean };
    promise: Promise<boolean>;
  }
  let flight: Flight | null = null;

  async function check(expectedUserId: string, signal: AbortSignal): Promise<boolean> {
    try {
      const res = await fetchAuthMe('/auth/me', {
        cache: 'no-store',
        authErrors: 'caller',
        signal,
      });
      if (signal.aborted || !res.ok) return false;
      const body: unknown = await res.json();
      if (signal.aborted) return false;
      if (typeof body !== 'object' || body === null) return false;
      const id = (body as { id?: unknown }).id;
      return typeof id === 'string' && id !== '' && id === expectedUserId;
    } catch {
      return false;
    }
  }

  return {
    async run(expectedUserId, signal): Promise<ReconnectPreflightResult> {
      if (!expectedUserId || signal?.aborted) return denied();

      // A different expected user, or a flight already aborted, must not be joined.
      if (!flight || flight.expectedUserId !== expectedUserId || flight.controller.signal.aborted) {
        const controller = new AbortController();
        const current: Flight = {
          expectedUserId,
          controller,
          waiters: 0,
          permit: { spent: false },
          promise: check(expectedUserId, controller.signal),
        };
        flight = current;
        void current.promise.finally(() => {
          if (flight === current) flight = null;
        });
      }
      const joined = flight;
      joined.waiters += 1;

      let onAbort: (() => void) | undefined;
      const cancelled = new Promise<false>((resolve): void => {
        onAbort = (): void => {
          joined.waiters -= 1;
          if (joined.waiters <= 0) joined.controller.abort();
          resolve(false);
        };
        signal?.addEventListener('abort', onAbort, { once: true });
      });
      try {
        const ok = await Promise.race([joined.promise, cancelled]);
        return ok && !signal?.aborted ? allowed(joined.permit, signal) : denied();
      } finally {
        if (onAbort) signal?.removeEventListener('abort', onAbort);
      }
    },
  };
}
