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
 * Pure presentation projection for the Live feed (ptone/scion#12998).
 *
 * Classifies activity items by structured state only (never by wording) into:
 * - `caption`: an ordinary conversational turn that stays in the caption stream;
 * - `card`: an item that carries an action, a pending state, a warning, a
 *   source, or an unresolved prompt, and stays visible;
 * - `history`: a routine accepted receipt, collapsed into optional history and
 *   keyed by its request identity.
 *
 * The projection never reads or writes playback, correlation, or reply state;
 * it only decides where an already-built item is rendered. Anything that lacks
 * the structure needed to prove it is routine stays a card.
 *
 * Not grouped (tracked in ptone/scion#12998): correlated reply cards. Replies
 * carry no structural routine marker, so each stays an individual Pending or
 * Previously played card with its own controls and counts.
 *
 * Lazy-only module: never imported from `main.ts`, `state.ts`, `login.ts`, or
 * `home.ts`.
 */

import type {
  VoiceDispatchGroupItem,
  VoiceFeedItem,
  VoiceStandaloneTurnItem,
} from './voice-feed.js';

export type FeedPresentation = 'caption' | 'card' | 'history';

export interface VoiceFeedHistoryEntry {
  /**
   * Stable identity: live `requestId` when present, or `parent:<messageId>`
   * for hydrated accepted dispatches.
   */
  readonly key: string;
  /** Live receipt request id when present (omitted for hydrated dispatches). */
  readonly requestId?: string;
  readonly item: VoiceDispatchGroupItem;
}

export interface VoiceFeedPresentationProjection {
  /** Ordinary turns, in feed order (newest first). */
  readonly captionTurns: readonly VoiceStandaloneTurnItem[];
  /** Items that need attention or carry content worth keeping, in feed order. */
  readonly cardItems: readonly VoiceFeedItem[];
  /** Routine accepted receipts, one per request, newest first. */
  readonly historyEntries: readonly VoiceFeedHistoryEntry[];
}

/**
 * True when the answer record carries something the user can act on or revisit:
 * sources, an update action, memory use, an inbox card, or any state other than
 * a plain verified answer.
 */
function answerNeedsCard(answer: NonNullable<VoiceStandaloneTurnItem['answer']>): boolean {
  const msg = answer.message;
  if (msg.state !== 'verified') return true;
  if ((msg.sources?.length ?? 0) > 0) return true;
  if (msg.ask_update) return true;
  if ((msg.memory_used?.length ?? 0) > 0) return true;
  if (msg.inbox || msg.answer_kind === 'inbox') return true;
  return false;
}

export function classifyStandaloneTurn(item: VoiceStandaloneTurnItem): 'caption' | 'card' {
  if (item.answer && answerNeedsCard(item.answer)) return 'card';
  if (item.memoryUsed && item.memoryUsed.length > 0) return 'card';
  // A clarification is an open prompt with no reliable resolution state, and
  // unverifiable delivery is uncertain: both stay visible as one item.
  if (item.outcomeKind === 'clarification' || item.outcomeKind === 'unverifiable') return 'card';
  return 'caption';
}

const CLEARED_HISTORY_STORAGE_PREFIX = 'scion:voice:cleared-history:v1';
const MAX_CLEARED_HISTORY_TOKENS = 500;
const RECEIPT_TOKEN_RE = /^(?:req|msg):[^\s]{1,256}$/;

/**
 * Returns the stable History entry key for a dispatch item, or `''` when the
 * item lacks the structured identity needed to prove it is a routine receipt.
 */
export function historyEntryKey(item: VoiceDispatchGroupItem): string {
  if (item.source === 'live' && item.requestId) return item.requestId;
  if (item.source === 'hydrated' && item.messageId) return `parent:${item.messageId}`;
  return '';
}

/**
 * Returns the opaque receipt tokens (`req:<requestId>`, `msg:<messageId>`)
 * associated with a dispatch item. Never includes message text, recipients, or
 * other user content.
 */
export function historyReceiptTokens(item: VoiceDispatchGroupItem): string[] {
  const tokens: string[] = [];
  if (item.requestId && RECEIPT_TOKEN_RE.test(`req:${item.requestId}`)) {
    tokens.push(`req:${item.requestId}`);
  }
  if (item.messageId && RECEIPT_TOKEN_RE.test(`msg:${item.messageId}`)) {
    tokens.push(`msg:${item.messageId}`);
  }
  return tokens;
}

export function isHistoryEntryCleared(
  item: VoiceDispatchGroupItem,
  clearedReceipts?: ReadonlySet<string>
): boolean {
  if (!clearedReceipts || clearedReceipts.size === 0) return false;
  return historyReceiptTokens(item).some((token) => clearedReceipts.has(token));
}

/**
 * Builds the `localStorage` key for device-local cleared History receipts,
 * scoped strictly by Hub origin and signed-in user id. Returns `null` when
 * either scope component is missing so cleared state never leaks across
 * accounts or unauthenticated sessions.
 */
export function clearedHistoryStorageKey(
  hubOrigin: string,
  userId: string | null | undefined
): string | null {
  const origin = hubOrigin.trim();
  const uid = userId?.trim() ?? '';
  if (!origin || !uid) return null;
  return `${CLEARED_HISTORY_STORAGE_PREFIX}:${encodeURIComponent(origin)}:${encodeURIComponent(uid)}`;
}

function resolveStorage(storage?: Storage | null): Storage | null {
  if (storage !== undefined) return storage;
  try {
    return typeof window !== 'undefined' && window.localStorage ? window.localStorage : null;
  } catch {
    return null;
  }
}

export function loadClearedHistoryReceipts(
  hubOrigin: string,
  userId: string | null | undefined,
  storage?: Storage | null
): Set<string> {
  const storageKey = clearedHistoryStorageKey(hubOrigin, userId);
  const store = resolveStorage(storage);
  if (!storageKey || !store) return new Set();
  try {
    const raw = store.getItem(storageKey);
    if (!raw) return new Set();
    const parsed = JSON.parse(raw) as { v?: unknown; keys?: unknown };
    if (!parsed || typeof parsed !== 'object' || parsed.v !== 1 || !Array.isArray(parsed.keys)) {
      return new Set();
    }
    const result = new Set<string>();
    for (const token of parsed.keys) {
      if (typeof token === 'string' && RECEIPT_TOKEN_RE.test(token)) {
        result.add(token);
        if (result.size >= MAX_CLEARED_HISTORY_TOKENS) break;
      }
    }
    return result;
  } catch {
    return new Set();
  }
}

export function saveClearedHistoryReceipts(
  hubOrigin: string,
  userId: string | null | undefined,
  receipts: ReadonlySet<string>,
  storage?: Storage | null
): void {
  const storageKey = clearedHistoryStorageKey(hubOrigin, userId);
  const store = resolveStorage(storage);
  if (!storageKey || !store) return;
  const valid: string[] = [];
  for (const token of receipts) {
    if (RECEIPT_TOKEN_RE.test(token)) {
      valid.push(token);
    }
  }
  const bounded =
    valid.length > MAX_CLEARED_HISTORY_TOKENS
      ? valid.slice(valid.length - MAX_CLEARED_HISTORY_TOKENS)
      : valid;
  try {
    if (bounded.length === 0) {
      store.removeItem(storageKey);
    } else {
      store.setItem(storageKey, JSON.stringify({ v: 1, keys: bounded }));
    }
  } catch {
    // Ignore storage quota or security errors.
  }
}

/**
 * A dispatch is routine only when it is an accepted receipt with a stable
 * identity (live `requestId` or hydrated `messageId`), no warning, and nothing
 * awaiting the user.
 */
export function isRoutineDispatch(item: VoiceDispatchGroupItem): boolean {
  return (
    item.outcome === 'accepted' &&
    historyEntryKey(item) !== '' &&
    !item.warning &&
    item.replies.length === 0
  );
}

export function classifyFeedItem(item: VoiceFeedItem): FeedPresentation {
  switch (item.kind) {
    case 'standalone_turn':
      return classifyStandaloneTurn(item);
    case 'dispatch':
      return isRoutineDispatch(item) ? 'history' : 'card';
    case 'standalone_reply':
      return 'card';
  }
}

/** Splits activity items into caption turns, cards, and per-receipt history. */
export function projectFeedPresentation(
  items: readonly VoiceFeedItem[],
  clearedHistoryReceipts?: ReadonlySet<string>
): VoiceFeedPresentationProjection {
  const captionTurns: VoiceStandaloneTurnItem[] = [];
  const cardItems: VoiceFeedItem[] = [];
  const historyByKey = new Map<string, VoiceFeedHistoryEntry>();
  for (const item of items) {
    const presentation = classifyFeedItem(item);
    if (presentation === 'caption' && item.kind === 'standalone_turn') {
      captionTurns.push(item);
    } else if (presentation === 'history' && item.kind === 'dispatch') {
      const key = historyEntryKey(item);
      if (!key) {
        cardItems.push(item);
        continue;
      }
      if (isHistoryEntryCleared(item, clearedHistoryReceipts)) {
        continue;
      }
      // One entry per receipt identity; unrelated receipts are never merged.
      if (!historyByKey.has(key)) {
        historyByKey.set(key, {
          key,
          ...(item.requestId ? { requestId: item.requestId } : {}),
          item,
        });
      }
    } else {
      cardItems.push(item);
    }
  }
  return { captionTurns, cardItems, historyEntries: [...historyByKey.values()] };
}
