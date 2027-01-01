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
 * Pure chronological merger for the unified Live Interactions history
 * (ptone/scion#13352).
 *
 * Invariants:
 * - Merges delegate replies (pending + previously played) and legacy proactive
 *   agent updates into one newest-first chronological list ordered by original
 *   event time (`createdAt` / `created_at`), with a deterministic tie-break.
 * - Uses one stable canonical identity (`msg:<message_id>`) whenever a proven
 *   message ID is present, so update-first-then-reply and reply-first-then-update
 *   converge on the exact same keyed row without DOM teardown or focus loss.
 * - Coalesces cross-source entries ONLY when a proactive update carries an
 *   explicit, non-empty `source_message_id` that matches a reply's `message_id`.
 *   Never merges on text, timestamp, or sender alone.
 * - Pending strictly wins over Played for the same ID across simultaneous
 *   pending+completed snapshots and across coalesced reply+update pairs.
 * - Keeps unread status (`!seen_at`) strictly distinct from playback status
 *   (`Pending` vs `Played`).
 *
 * Lazy-only module: never imported from `main.ts`, `state.ts`, `login.ts`, or
 * `home.ts`.
 */

import type { VoiceFeedReplyEntry, VoiceReplyMeta } from './voice-feed.js';
import type { VoiceFeedHistoryEntry } from './voice-feed-classify.js';
import type { VoiceProactiveUpdate } from './voice-proactive.js';
import { normalizeSourceRef, type AuthorizedSourceRef } from './voice-protocol.js';

export type UnifiedInteractionSource = 'reply' | 'proactive' | 'sent';

export interface UnifiedReplyInteraction {
  readonly kind: 'reply';
  /** Stable canonical keyed identity (`msg:<message_id>`). */
  readonly key: string;
  /** Canonical Live message ID used to re-authorize cross-conversation source refs. */
  readonly liveMessageId: string;
  /** Hub-resolved cross-conversation source reference, normalized once across lifecycle transitions. */
  readonly sourceRef?: AuthorizedSourceRef;
  readonly entry: VoiceFeedReplyEntry;
  readonly section: 'pending' | 'played';
  readonly isPending: boolean;
  /** Optional proactive update proven to share `source_message_id === card.message_id`. */
  readonly coalescedUpdate?: VoiceProactiveUpdate;
  readonly isUnread: boolean;
  readonly eventTimeIso?: string;
  readonly eventTimeMs: number;
  readonly tieSeq: number;
}

export interface UnifiedProactiveInteraction {
  readonly kind: 'proactive';
  /** Stable canonical keyed identity (`msg:<source_message_id>` when unique, else `update:<id>`). */
  readonly key: string;
  /** Canonical Live message ID (`update.source_message_id`), required to expose `"In reply to"`. */
  readonly liveMessageId?: string;
  /** Hub-resolved cross-conversation source reference (suppressed if `liveMessageId` is absent). */
  readonly sourceRef?: AuthorizedSourceRef;
  readonly update: VoiceProactiveUpdate;
  readonly isPending: boolean;
  readonly isUnread: boolean;
  readonly eventTimeIso?: string;
  readonly eventTimeMs: number;
  readonly tieSeq: number;
}

export interface UnifiedSentInteraction {
  readonly kind: 'sent';
  /** Stable keyed identity (`sent:<entry.key>`). */
  readonly key: string;
  readonly entry: VoiceFeedHistoryEntry;
  readonly isPending: false;
  readonly isUnread: false;
  readonly eventTimeIso?: string;
  readonly eventTimeMs: number;
  readonly tieSeq: number;
}

export type UnifiedInteractionItem =
  | UnifiedReplyInteraction
  | UnifiedProactiveInteraction
  | UnifiedSentInteraction;

export interface BuildUnifiedInteractionsInput {
  readonly pendingReplies: readonly VoiceFeedReplyEntry[];
  readonly playedReplies: readonly VoiceFeedReplyEntry[];
  readonly replyMeta: Readonly<Record<string, VoiceReplyMeta>>;
  readonly proactiveUpdates: readonly VoiceProactiveUpdate[];
  /** Optional sent-via-delegate accepted dispatches interleaved chronologically with received rows. */
  readonly sentDispatches?: readonly VoiceFeedHistoryEntry[];
  /** Live message IDs whose source_ref was cleared after a 404/revocation. */
  readonly clearedSourceRefIds?: ReadonlySet<string>;
}

export interface UnifiedInteractionsProjection {
  /** Single newest-first chronological list of all visible interactions. */
  readonly items: readonly UnifiedInteractionItem[];
  /** Total pending interactions (pending replies + unplayed open proactive updates). */
  readonly pendingCount: number;
  /** Keys of pending items in display (newest-first) order, for jump-to-next-pending. */
  readonly pendingKeys: readonly string[];
}

function parseIsoMs(iso: string | undefined | null): number {
  if (!iso) return 0;
  const ms = Date.parse(iso);
  return Number.isFinite(ms) ? ms : 0;
}

/**
 * True when a proactive update has not yet been spoken/completed and remains
 * open and awaiting playback or review.
 */
export function isProactiveUpdatePending(update: VoiceProactiveUpdate): boolean {
  if (update.topic_state !== 'open') return false;
  return (
    update.delivery_status === 'pending' ||
    update.delivery_status === 'claiming' ||
    update.delivery_status === 'interrupted' ||
    update.delivery_status === 'card_only' ||
    update.delivery_status === 'catch_up'
  );
}

/**
 * True when a proactive update has not yet been marked seen on the Hub.
 * Strictly distinct from playback status (`Played` / `Pending`).
 */
export function isProactiveUpdateUnread(update: VoiceProactiveUpdate): boolean {
  return (
    !update.seen_at &&
    (update.delivery_status === 'pending' ||
      update.delivery_status === 'card_only' ||
      update.delivery_status === 'catch_up')
  );
}

function normalizeForComparison(text: string): string {
  return text
    .trim()
    .toLowerCase()
    .replace(/[\s]+/g, ' ')
    .replace(/[.,!?;:'"()[\]{}]+/g, '');
}

/**
 * True when spoken caption text is materially different from the written card
 * body (and therefore warrants an accessible disclosure rather than repeating
 * the body verbatim).
 */
export function isSpokenTextMateriallyDifferent(body: string, spoken: string): boolean {
  const trimmedSpoken = spoken.trim();
  if (!trimmedSpoken) return false;
  const normBody = normalizeForComparison(body);
  const normSpoken = normalizeForComparison(trimmedSpoken);
  if (!normSpoken) return false;
  if (!normBody) return true;
  return normBody !== normSpoken;
}

/**
 * Builds the unified newest-first chronological Interactions projection from
 * delegate reply lists and legacy proactive agent updates.
 */
export function buildUnifiedInteractions(
  input: BuildUnifiedInteractionsInput
): UnifiedInteractionsProjection {
  const {
    pendingReplies,
    playedReplies,
    replyMeta,
    proactiveUpdates,
    sentDispatches = [],
    clearedSourceRefIds,
  } = input;

  const resolveSourceRef = (
    liveMessageId: string,
    ...candidates: ReadonlyArray<
      AuthorizedSourceRef | import('./voice-protocol.js').SourceRefWire | null | undefined
    >
  ): AuthorizedSourceRef | undefined => {
    if (!liveMessageId || clearedSourceRefIds?.has(liveMessageId)) {
      return undefined;
    }
    for (const c of candidates) {
      const normalized = normalizeSourceRef(c);
      if (normalized) return normalized;
    }
    return undefined;
  };

  const replyRowsByMsgId = new Map<string, UnifiedReplyInteraction>();

  const addReply = (entry: VoiceFeedReplyEntry, section: 'pending' | 'played'): void => {
    const msgId = entry.card.message_id?.trim();
    if (!msgId) return;
    // Pending strictly wins over Played for the same ID (pendingReplies are
    // processed first, so a simultaneous played snapshot never overrides pending).
    if (replyRowsByMsgId.has(msgId)) return;
    const meta = replyMeta[msgId];
    const eventTimeIso = entry.createdAt ?? meta?.createdAt ?? entry.firstCompletedAt;
    const eventTimeMs =
      parseIsoMs(entry.createdAt) ||
      parseIsoMs(meta?.createdAt) ||
      meta?.receivedAtMs ||
      parseIsoMs(entry.firstCompletedAt) ||
      0;
    const tieSeq = meta?.orderSeq ?? entry.card.arrival_seq;
    const sourceRef = resolveSourceRef(msgId, entry.card.source_ref);
    replyRowsByMsgId.set(msgId, {
      kind: 'reply',
      key: `msg:${msgId}`,
      liveMessageId: msgId,
      ...(sourceRef ? { sourceRef } : {}),
      entry,
      section,
      isPending: section === 'pending',
      isUnread: false,
      ...(eventTimeIso ? { eventTimeIso } : {}),
      eventTimeMs,
      tieSeq,
    });
  };

  for (const entry of pendingReplies) {
    addReply(entry, 'pending');
  }
  for (const entry of playedReplies) {
    addReply(entry, 'played');
  }

  const standaloneProactiveRows: UnifiedProactiveInteraction[] = [];
  const seenUpdateIds = new Set<string>();
  const usedStandaloneMsgKeys = new Set<string>();

  for (const update of proactiveUpdates) {
    if (!update?.id || seenUpdateIds.has(update.id)) continue;
    seenUpdateIds.add(update.id);
    if (update.delivery_status === 'dismissed') continue;

    // Proven shared identity only: coalesce strictly when source_message_id
    // matches an existing delegate reply's message_id. Never merge on text,
    // time, or sender alone.
    const sharedMsgId = update.source_message_id?.trim() || '';
    if (sharedMsgId && replyRowsByMsgId.has(sharedMsgId)) {
      const existing = replyRowsByMsgId.get(sharedMsgId)!;
      if (!existing.coalescedUpdate) {
        // Two-case completion precedence (bbfc9353):
        // 1. A spoken legacy summary/preview does NOT prove full original playback,
        //    so a pending original reply stays Pending even if the legacy preview was spoken.
        // 2. A verified full original completion (existing.isPending === false) survives
        //    a stale pending legacy preview, while preserving Review decision / Later / Mute / Unread.
        const combinedPending = existing.isPending;
        const updateMs = parseIsoMs(update.created_at);
        const earliestMs =
          existing.eventTimeMs > 0 && updateMs > 0
            ? Math.min(existing.eventTimeMs, updateMs)
            : existing.eventTimeMs || updateMs;
        const earliestIso =
          existing.eventTimeMs > 0 && (updateMs === 0 || existing.eventTimeMs <= updateMs)
            ? existing.eventTimeIso
            : update.created_at || existing.eventTimeIso;
        const mergedSourceRef = resolveSourceRef(
          sharedMsgId,
          existing.entry.card.source_ref,
          update.source_ref
        );
        replyRowsByMsgId.set(sharedMsgId, {
          ...existing,
          ...(mergedSourceRef ? { sourceRef: mergedSourceRef } : {}),
          section: combinedPending ? 'pending' : 'played',
          isPending: combinedPending,
          coalescedUpdate: update,
          isUnread: isProactiveUpdateUnread(update),
          ...(earliestIso ? { eventTimeIso: earliestIso } : {}),
          eventTimeMs: earliestMs,
        });
      }
      continue;
    }

    const eventTimeMs = parseIsoMs(update.created_at);
    // Use canonical `msg:<source_message_id>` when unique so update-first-then-reply
    // keeps the exact same DOM key and preserves focus on arrival.
    let key = `update:${update.id}`;
    if (sharedMsgId && !usedStandaloneMsgKeys.has(sharedMsgId)) {
      usedStandaloneMsgKeys.add(sharedMsgId);
      key = `msg:${sharedMsgId}`;
    }
    const standaloneSourceRef = resolveSourceRef(sharedMsgId, update.source_ref);
    standaloneProactiveRows.push({
      kind: 'proactive',
      key,
      ...(sharedMsgId ? { liveMessageId: sharedMsgId } : {}),
      ...(standaloneSourceRef ? { sourceRef: standaloneSourceRef } : {}),
      update,
      isPending: isProactiveUpdatePending(update),
      isUnread: isProactiveUpdateUnread(update),
      ...(update.created_at ? { eventTimeIso: update.created_at } : {}),
      eventTimeMs,
      tieSeq: update.cursor_seq,
    });
  }

  const sentRows: UnifiedSentInteraction[] = [];
  const seenSentKeys = new Set<string>();
  for (const entry of sentDispatches) {
    if (!entry?.key || seenSentKeys.has(entry.key)) continue;
    seenSentKeys.add(entry.key);
    const eventTimeMs = parseIsoMs(entry.item.dispatchedAt) || entry.item.sortTimestampMs || 0;
    sentRows.push({
      kind: 'sent',
      key: `sent:${entry.key}`,
      entry,
      isPending: false,
      isUnread: false,
      ...(entry.item.dispatchedAt ? { eventTimeIso: entry.item.dispatchedAt } : {}),
      eventTimeMs,
      tieSeq: entry.item.sortOrderSeq,
    });
  }

  const items: UnifiedInteractionItem[] = [
    ...replyRowsByMsgId.values(),
    ...standaloneProactiveRows,
    ...sentRows,
  ];

  items.sort((a, b) => {
    if (a.eventTimeMs !== b.eventTimeMs) {
      return b.eventTimeMs - a.eventTimeMs;
    }
    if (a.tieSeq !== b.tieSeq) {
      return b.tieSeq - a.tieSeq;
    }
    return a.key.localeCompare(b.key);
  });

  const pendingKeys: string[] = [];
  for (const item of items) {
    if (item.isPending) {
      pendingKeys.push(item.key);
    }
  }

  return {
    items,
    pendingCount: pendingKeys.length,
    pendingKeys,
  };
}
