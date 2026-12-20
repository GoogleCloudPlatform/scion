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
 * Browser-local persistence for chat members-rail preferences (sort order and
 * "Show only participants" toggle), stored as one per-user, chat-mode-level
 * entry in localStorage.
 *
 * Follows the same per-user localStorage key pattern as
 * `scion-chat-members-collapse:<user>` in `chat-members.ts`. Missing,
 * unavailable, or corrupt storage falls back to defaults (`sort: 'alpha'`,
 * `showOnlyParticipants: false`) silently.
 */

export type MemberSort = 'alpha' | 'activity';

export interface ChatMembersPref {
  sort: MemberSort;
  showOnlyParticipants: boolean;
}

export const DEFAULT_CHAT_MEMBERS_PREF: Readonly<ChatMembersPref> = {
  sort: 'alpha',
  showOnlyParticipants: false,
};

export const MEMBERS_PREF_STORAGE_KEY = 'scion-chat-members-pref';

/**
 * Superseded per-conversation key (from ptone/scion#12184). Ignored on read
 * and removed on first write so stale per-conversation lists do not linger.
 */
export const LEGACY_PARTICIPANTS_FILTER_STORAGE_KEY = 'scion-chat-participants-filter';

export function membersPrefStorageKey(userId: string): string {
  return userId ? `${MEMBERS_PREF_STORAGE_KEY}:${userId}` : MEMBERS_PREF_STORAGE_KEY;
}

export function legacyParticipantsFilterStorageKey(userId: string): string {
  return userId
    ? `${LEGACY_PARTICIPANTS_FILTER_STORAGE_KEY}:${userId}`
    : LEGACY_PARTICIPANTS_FILTER_STORAGE_KEY;
}

/**
 * Loads the chat members-rail preference for `userId`. Returns defaults on
 * missing, unavailable, or corrupt storage.
 */
export function loadChatMembersPref(userId: string): ChatMembersPref {
  try {
    const raw = localStorage.getItem(membersPrefStorageKey(userId));
    if (!raw) return { ...DEFAULT_CHAT_MEMBERS_PREF };
    const parsed: unknown = JSON.parse(raw);
    if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) {
      return { ...DEFAULT_CHAT_MEMBERS_PREF };
    }
    const obj = parsed as Record<string, unknown>;
    return {
      sort: obj['sort'] === 'alpha' || obj['sort'] === 'activity' ? obj['sort'] : 'alpha',
      showOnlyParticipants:
        typeof obj['showOnlyParticipants'] === 'boolean' ? obj['showOnlyParticipants'] : false,
    };
  } catch {
    return { ...DEFAULT_CHAT_MEMBERS_PREF };
  }
}

/**
 * Merges `patch` into the user's chat members-rail preference and persists it
 * to localStorage, dropping the legacy per-conversation key on write.
 * Failures (private browsing, quota exceeded) are swallowed silently.
 */
export function saveChatMembersPref(
  userId: string,
  patch: Partial<ChatMembersPref>
): ChatMembersPref {
  const current = loadChatMembersPref(userId);
  const next: ChatMembersPref = {
    sort: patch.sort === 'alpha' || patch.sort === 'activity' ? patch.sort : current.sort,
    showOnlyParticipants:
      typeof patch.showOnlyParticipants === 'boolean'
        ? patch.showOnlyParticipants
        : current.showOnlyParticipants,
  };
  try {
    localStorage.setItem(membersPrefStorageKey(userId), JSON.stringify(next));
    localStorage.removeItem(legacyParticipantsFilterStorageKey(userId));
  } catch {
    // Storage unavailable (private browsing) or full: the preference just
    // won't survive a reload this time.
  }
  return next;
}
