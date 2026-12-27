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
  /** Stable identity: the receipt request id. */
  readonly requestId: string;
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

/**
 * A dispatch is routine only when it is an accepted receipt with a request
 * identity, no warning, and nothing awaiting the user.
 */
export function isRoutineDispatch(item: VoiceDispatchGroupItem): boolean {
  return (
    item.outcome === 'accepted' &&
    item.source === 'live' &&
    !!item.requestId &&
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

/** Splits activity items into caption turns, cards, and per-request history. */
export function projectFeedPresentation(
  items: readonly VoiceFeedItem[]
): VoiceFeedPresentationProjection {
  const captionTurns: VoiceStandaloneTurnItem[] = [];
  const cardItems: VoiceFeedItem[] = [];
  const historyByRequest = new Map<string, VoiceFeedHistoryEntry>();
  for (const item of items) {
    const presentation = classifyFeedItem(item);
    if (presentation === 'caption' && item.kind === 'standalone_turn') {
      captionTurns.push(item);
    } else if (presentation === 'history' && item.kind === 'dispatch' && item.requestId) {
      // One entry per request identity; an unrelated request is never merged.
      if (!historyByRequest.has(item.requestId)) {
        historyByRequest.set(item.requestId, { requestId: item.requestId, item });
      }
    } else {
      cardItems.push(item);
    }
  }
  return { captionTurns, cardItems, historyEntries: [...historyByRequest.values()] };
}
