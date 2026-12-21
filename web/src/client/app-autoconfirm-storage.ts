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
 * Minimal zero-dependency sessionStorage purge hook for interactive artifact
 * app auto-confirm preferences (ptone/scion#12472).
 *
 * Kept minimal so `main.ts` and `artifact-detail.ts` can purge stored keys on
 * `ACCOUNT_TEARDOWN_EVENT` without pulling `components/artifact-app/*` into
 * the static entry closure.
 */

export const AUTO_CONFIRM_STORAGE_PREFIX = 'scion:app:autoconfirm:';

/**
 * Removes all interactive app auto-confirm keys from sessionStorage.
 * Called on ACCOUNT_TEARDOWN_EVENT (logout, auth expiry, identity change) and 401 errors.
 */
export function clearAllAutoConfirmStorage(): void {
  try {
    const s = window.sessionStorage;
    for (let i = s.length - 1; i >= 0; i--) {
      const k = s.key(i);
      if (k && k.startsWith(AUTO_CONFIRM_STORAGE_PREFIX)) {
        s.removeItem(k);
      }
    }
  } catch {
    // ignore unavailable sessionStorage
  }
}
