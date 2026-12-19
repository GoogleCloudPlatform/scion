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
 * Browser-local persistence for the chat members-rail "Show only participants"
 * toggle, scoped per user and per conversation.
 *
 * Follows the same user-scoped, bounded-set localStorage pattern as
 * `chat-space-rail.ts`'s thread-group collapse state: one key per user holds a
 * capped JSON array of conversation keys where the toggle is enabled. Missing,
 * unavailable, or corrupt storage falls back to `false` (the default) silently.
 */

export const PARTICIPANTS_FILTER_STORAGE_KEY = 'scion-chat-participants-filter';

/** Hard cap on remembered enabled conversations per user. */
export const PARTICIPANTS_FILTER_STORAGE_LIMIT = 500;

export function participantsFilterStorageKey(userId: string): string {
  return userId ? `${PARTICIPANTS_FILTER_STORAGE_KEY}:${userId}` : PARTICIPANTS_FILTER_STORAGE_KEY;
}

function loadEnabledConversations(userId: string): Set<string> {
  try {
    const raw = localStorage.getItem(participantsFilterStorageKey(userId));
    if (!raw) return new Set();
    const parsed: unknown = JSON.parse(raw);
    if (!Array.isArray(parsed)) return new Set();
    return new Set(parsed.filter((k): k is string => typeof k === 'string' && k.length > 0));
  } catch {
    return new Set();
  }
}

/**
 * Returns whether "Show only participants" is remembered as enabled for
 * `(userId, conversationKey)`. Defaults to `false` on missing, unavailable,
 * or corrupt storage.
 */
export function loadParticipantsFilterPref(userId: string, conversationKey: string): boolean {
  if (!conversationKey) return false;
  return loadEnabledConversations(userId).has(conversationKey);
}

/**
 * Persists the "Show only participants" choice for `(userId, conversationKey)`.
 * Enabling moves the conversation key to the end of the bounded list so the
 * oldest entries are evicted first when over `limit`. Failures (private
 * browsing, quota exceeded) are swallowed silently.
 */
export function saveParticipantsFilterPref(
  userId: string,
  conversationKey: string,
  enabled: boolean,
  limit = PARTICIPANTS_FILTER_STORAGE_LIMIT
): void {
  if (!conversationKey) return;
  try {
    const set = loadEnabledConversations(userId);
    set.delete(conversationKey);
    if (enabled) {
      set.add(conversationKey);
    }
    const key = participantsFilterStorageKey(userId);
    if (set.size === 0) {
      localStorage.removeItem(key);
      return;
    }
    let list = [...set];
    if (limit > 0 && list.length > limit) {
      list = list.slice(list.length - limit);
    }
    localStorage.setItem(key, JSON.stringify(list));
  } catch {
    // Storage unavailable (private browsing) or full: the preference just
    // won't survive a reload this time.
  }
}
