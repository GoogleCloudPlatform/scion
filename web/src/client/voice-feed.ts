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
 * Pure, deterministic builder for the unified Voice Mode interaction feed.
 *
 * Correlation invariants (zero heuristics):
 * - Replies attach to a dispatch group strictly when `reply.reply_to_message_id`
 *   matches an accepted live `tool.result` receipt's `message_id` or a verified
 *   hydrated `parent.messageId` (`parent.accepted === true`).
 * - Replies with missing or unmatched `reply_to_message_id` render standalone.
 * - Receipt captions bind strictly by `caption.requestId === receipt.request_id`.
 * - Reply captions bind strictly via `caption.playbackId` -> `playback.message_ids`.
 * - Clarification / no-dispatch captions bind by `caption.utteranceId` as
 *   standalone turns without inventing a dispatch receipt.
 * - Feed items sort newest dispatch first; replies within a dispatch group sort
 *   chronologically in place (oldest-to-newest) without reordering the group.
 */

import { validInteractionRef } from './voice-interaction-ref.js';
import type {
  AnswerSourceMessage,
  DirectOutcomeKind,
  DraftActionKind,
  DraftCancelReason,
  DraftFailureCode,
  DraftLastAction,
  DraftState,
  MemoryUsedRef,
  PendingReplyParentView,
  RecipientCandidate,
  RenditionKind,
  ReplyCardMessage,
  SessionErrorStage,
  ToolOutcome,
  ToolResultMessage,
} from './voice-protocol.js';

export type VoiceDraftDisplayState = DraftState | 'unavailable';

export interface VoicePendingDraftAction {
  readonly actionId: string;
  readonly action: DraftActionKind;
  readonly revision: number;
  /** Non-empty derived request_id expected on tool.result; empty string never matches any receipt. */
  readonly expectedRequestId: string;
  readonly sentAtMs: number;
}

export interface VoiceDraftRecord {
  readonly draftId: string;
  readonly revision: number;
  readonly seq: number;
  readonly state: VoiceDraftDisplayState;
  readonly recipientLabel: string;
  readonly projectLabel: string;
  readonly body: string;
  readonly reasonCategory?: string;
  readonly expiresAt?: string;
  readonly actions: readonly DraftActionKind[];
  readonly token: string;
  /** Per-revision token retained only while sending so Cancel stays available without restoring send authority. */
  readonly cancelToken?: string | undefined;
  readonly requestId: string;
  readonly messageId?: string;
  readonly failureCode?: DraftFailureCode;
  readonly cancelReason?: DraftCancelReason;
  readonly lastAction?: DraftLastAction;
  /** In-flight client actions keyed by exact action_id so concurrent actions never overwrite one another. */
  readonly pendingActions: Readonly<Record<string, VoicePendingDraftAction>>;
  readonly inlineRejection?: string | undefined;
  readonly statusNotice?: string | undefined;
  readonly dismissed?: boolean | undefined;
  readonly receivedAtMs: number;
  readonly orderSeq: number;
}

export interface VoiceCaptionEntry {
  readonly epoch: number;
  readonly spanId: string;
  readonly speaker: 'user' | 'assistant';
  readonly text: string;
  readonly final: boolean;
  readonly interrupted: boolean;
  readonly seq: number;
  readonly playbackId?: string;
  readonly generation?: number;
  readonly requestId?: string;
  readonly utteranceId?: string;
  readonly rendition?: RenditionKind;
  readonly attemptId?: string;
  readonly outcomeKind?: DirectOutcomeKind;
  /** Opaque diagnostics turn_ref of this caption's turn (diag_v1 only). */
  readonly turnRef?: string;
  /** True when the client completed audio playback for this caption's playbackId. */
  readonly playbackCompleted?: boolean;
}

export interface VoiceReceiptWarning {
  readonly requestId: string;
  readonly stage: SessionErrorStage;
  readonly message: string;
  readonly committed: boolean;
}

export interface VoiceReceiptRecord {
  readonly receipt: ToolResultMessage;
  readonly receivedAtMs: number;
  readonly dispatchedAt: string;
  readonly orderSeq: number;
}

export interface VoiceReplyMeta {
  readonly receivedAtMs: number;
  readonly createdAt?: string;
  readonly orderSeq: number;
  readonly replyId?: string;
  readonly firstCompletedAt?: string;
  readonly createdRevision?: number;
  readonly updatedRevision?: number;
}

export interface VoiceFeedLinkedQuestion {
  readonly messageId?: string;
  readonly recipient: string;
  readonly project?: string;
  readonly dispatchedAt?: string;
}

/** Latest answer.source for one utterance; a terminal state is final (idempotent). */
export interface VoiceAnswerSourceRecord {
  readonly utteranceId: string;
  readonly message: AnswerSourceMessage;
  /** Checking only: true once the debounce elapsed so the "Checking" copy may show. */
  readonly checkingVisible: boolean;
  readonly receivedAtMs: number;
  readonly orderSeq: number;
}

export interface VoiceCaptionMeta {
  readonly receivedAtMs: number;
  readonly orderSeq: number;
}

export interface VoiceFeedReplyEntry {
  readonly card: ReplyCardMessage;
  readonly replyId?: string;
  readonly createdAt?: string;
  readonly firstCompletedAt?: string;
  readonly createdRevision?: number;
  readonly updatedRevision?: number;
  readonly linkedQuestion?: VoiceFeedLinkedQuestion;
  readonly captions: readonly VoiceCaptionEntry[];
  /** True when restored as read-only completed history from GET /api/v1/delegate/interactions. */
  readonly historyOnly?: boolean;
}

export interface VoiceReplyListsProjection {
  readonly pendingItems: readonly VoiceFeedReplyEntry[];
  readonly previouslyPlayedItems: readonly VoiceFeedReplyEntry[];
  readonly activityItems: readonly VoiceFeedItem[];
}

export interface VoiceDispatchGroupItem {
  readonly kind: 'dispatch';
  readonly id: string;
  readonly source: 'live' | 'hydrated';
  readonly outcome: ToolOutcome;
  readonly messageId?: string;
  readonly requestId?: string;
  readonly utteranceId?: string;
  /** Complete turn_ref of the receipt's own turn (diag_v1 only). */
  readonly interactionRef?: string;
  readonly recipient?: string;
  readonly project?: string;
  readonly dispatchedAt?: string;
  readonly candidates?: readonly RecipientCandidate[];
  readonly reason?: string;
  readonly warning?: VoiceReceiptWarning;
  readonly captions: readonly VoiceCaptionEntry[];
  readonly replies: readonly VoiceFeedReplyEntry[];
  readonly sortTimestampMs: number;
  readonly sortOrderSeq: number;
}

export interface VoiceStandaloneReplyItem {
  readonly kind: 'standalone_reply';
  readonly id: string;
  readonly reply: VoiceFeedReplyEntry;
  readonly sortTimestampMs: number;
  readonly sortOrderSeq: number;
}

export interface VoiceFeedMemoryUsedEntry {
  readonly ref: MemoryUsedRef;
  readonly invalidated: boolean;
}

export interface VoiceStandaloneTurnItem {
  readonly kind: 'standalone_turn';
  readonly id: string;
  readonly utteranceId?: string;
  /** turn_ref of the newest caption in this turn only (diag_v1 only). */
  readonly interactionRef?: string;
  readonly captions: readonly VoiceCaptionEntry[];
  /** Non-dispatch outcome classification when direct_answers is negotiated. */
  readonly outcomeKind?: DirectOutcomeKind;
  /** Source attribution for a direct (recall) answer in this turn. */
  readonly answer?: VoiceAnswerSourceRecord;
  readonly memoryUsed?: readonly VoiceFeedMemoryUsedEntry[];
  readonly sortTimestampMs: number;
  readonly sortOrderSeq: number;
}

export interface VoiceDraftFeedItem {
  readonly kind: 'draft';
  readonly id: string;
  readonly draft: VoiceDraftRecord;
  readonly sortTimestampMs: number;
  readonly sortOrderSeq: number;
}

export type VoiceFeedItem =
  | VoiceDraftFeedItem
  | VoiceDispatchGroupItem
  | VoiceStandaloneReplyItem
  | VoiceStandaloneTurnItem;

export interface VoiceFeedInput {
  readonly drafts?: readonly VoiceDraftRecord[];
  readonly receipts: readonly VoiceReceiptRecord[];
  readonly hydratedParents: Readonly<Record<string, PendingReplyParentView>>;
  readonly hydratedDispatches?: readonly PendingReplyParentView[];
  readonly replyCards: readonly ReplyCardMessage[];
  readonly historyReplyIds?: ReadonlySet<string>;
  readonly completedReplyIds?: ReadonlySet<string>;
  readonly replyMeta: Readonly<Record<string, VoiceReplyMeta>>;
  readonly captions: readonly VoiceCaptionEntry[];
  readonly captionMeta: Readonly<Record<string, VoiceCaptionMeta>>;
  readonly playbackMessageIds: Readonly<Record<string, readonly string[]>>;
  readonly receiptWarnings: Readonly<Record<string, VoiceReceiptWarning>>;
  readonly answerSources?: Readonly<Record<string, VoiceAnswerSourceRecord>>;
  readonly invalidatedMemoryEntryIds?: ReadonlySet<string>;
  readonly completedPlaybackIds?: ReadonlySet<string>;
}

function parseIsoMs(iso: string | undefined): number {
  if (!iso) return 0;
  const ms = Date.parse(iso);
  return Number.isFinite(ms) ? ms : 0;
}

function compareRepliesChronologically(
  a: VoiceFeedReplyEntry,
  b: VoiceFeedReplyEntry,
  replyMeta: Readonly<Record<string, VoiceReplyMeta>>
): number {
  if (a.card.arrival_seq !== b.card.arrival_seq) {
    return a.card.arrival_seq - b.card.arrival_seq;
  }
  const aMs = parseIsoMs(a.createdAt) || replyMeta[a.card.message_id]?.receivedAtMs || 0;
  const bMs = parseIsoMs(b.createdAt) || replyMeta[b.card.message_id]?.receivedAtMs || 0;
  if (aMs !== bMs) {
    return aMs - bMs;
  }
  const aSeq = replyMeta[a.card.message_id]?.orderSeq ?? 0;
  const bSeq = replyMeta[b.card.message_id]?.orderSeq ?? 0;
  return aSeq - bSeq;
}

function compareFeedItemsNewestFirst(a: VoiceFeedItem, b: VoiceFeedItem): number {
  if (a.sortTimestampMs !== b.sortTimestampMs) {
    return b.sortTimestampMs - a.sortTimestampMs;
  }
  if (a.sortOrderSeq !== b.sortOrderSeq) {
    return b.sortOrderSeq - a.sortOrderSeq;
  }
  return a.id.localeCompare(b.id);
}

/** Builds the unified interaction feed from authoritative controller state. */
export function buildVoiceFeed(input: VoiceFeedInput): VoiceFeedItem[] {
  const {
    drafts,
    receipts,
    hydratedParents,
    hydratedDispatches,
    replyCards,
    historyReplyIds,
    replyMeta,
    captions,
    captionMeta,
    playbackMessageIds,
    receiptWarnings,
    invalidatedMemoryEntryIds,
    completedPlaybackIds,
  } = input;
  const answerSources = input.answerSources ?? {};

  const replyIdSet = new Set(replyCards.map((c) => c.message_id));
  const liveReceiptRequestIds = new Set(receipts.map((r) => r.receipt.request_id));

  // 1. Bind reply captions strictly via playback_id -> playback.message_ids (reply IDs only).
  const replyCaptionsByMsgId = new Map<string, VoiceCaptionEntry[]>();
  const consumedCaptionSpans = new Set<string>();

  for (const caption of captions) {
    if (!caption.playbackId) continue;
    const msgIds = playbackMessageIds[caption.playbackId];
    if (!msgIds || msgIds.length === 0) continue;
    let matchedReply = false;
    for (const msgId of msgIds) {
      if (!replyIdSet.has(msgId)) continue;
      matchedReply = true;
      let list = replyCaptionsByMsgId.get(msgId);
      if (!list) {
        list = [];
        replyCaptionsByMsgId.set(msgId, list);
      }
      list.push(caption);
    }
    if (matchedReply) {
      consumedCaptionSpans.add(caption.spanId);
    }
  }

  // 2. Bind receipt captions strictly by request_id.
  const receiptCaptionsByRequestId = new Map<string, VoiceCaptionEntry[]>();
  for (const caption of captions) {
    if (consumedCaptionSpans.has(caption.spanId)) continue;
    if (!caption.requestId || !liveReceiptRequestIds.has(caption.requestId)) continue;
    let list = receiptCaptionsByRequestId.get(caption.requestId);
    if (!list) {
      list = [];
      receiptCaptionsByRequestId.set(caption.requestId, list);
    }
    list.push(caption);
    consumedCaptionSpans.add(caption.spanId);
  }

  // 3. Build live dispatch groups (one per live tool.result receipt).
  interface MutableDispatchGroup {
    id: string;
    source: 'live' | 'hydrated';
    outcome: ToolOutcome;
    messageId?: string;
    requestId?: string;
    utteranceId?: string;
    interactionRef?: string;
    recipient?: string;
    project?: string;
    dispatchedAt?: string;
    candidates?: readonly RecipientCandidate[];
    reason?: string;
    warning?: VoiceReceiptWarning;
    captions: VoiceCaptionEntry[];
    replies: VoiceFeedReplyEntry[];
    sortTimestampMs: number;
    sortOrderSeq: number;
  }

  const dispatchGroups: MutableDispatchGroup[] = [];
  const acceptedGroupByMsgId = new Map<string, MutableDispatchGroup>();

  for (const rec of receipts) {
    const r = rec.receipt;
    const msgId = r.message_id?.trim() || undefined;
    const group: MutableDispatchGroup = {
      id: r.request_id,
      source: 'live',
      outcome: r.outcome,
      ...(msgId ? { messageId: msgId } : {}),
      requestId: r.request_id,
      ...(r.utterance_id ? { utteranceId: r.utterance_id } : {}),
      ...(validInteractionRef(r.turn_ref) ? { interactionRef: r.turn_ref as string } : {}),
      ...(r.recipient ? { recipient: r.recipient } : {}),
      ...(r.project ? { project: r.project } : {}),
      dispatchedAt: rec.dispatchedAt,
      ...(r.candidates ? { candidates: r.candidates } : {}),
      ...(r.reason ? { reason: r.reason } : {}),
      ...(receiptWarnings[r.request_id] ? { warning: receiptWarnings[r.request_id] } : {}),
      captions: receiptCaptionsByRequestId.get(r.request_id) ?? [],
      replies: [],
      sortTimestampMs: rec.receivedAtMs,
      sortOrderSeq: rec.orderSeq,
    };
    dispatchGroups.push(group);
    if (r.outcome === 'accepted' && msgId && !acceptedGroupByMsgId.has(msgId)) {
      acceptedGroupByMsgId.set(msgId, group);
    }
  }

  // 3.5. Add standalone accepted hydrated dispatches (read-only history) when not
  // already represented by a live receipt with the same messageId.
  let hydratedParentSeq = -1;
  if (hydratedDispatches && hydratedDispatches.length > 0) {
    for (const parent of hydratedDispatches) {
      if (!parent || parent.accepted !== true || !parent.messageId) continue;
      if (acceptedGroupByMsgId.has(parent.messageId)) continue;
      const projectDisplay = parent.projectSlug || parent.projectId || undefined;
      const group: MutableDispatchGroup = {
        id: `parent:${parent.messageId}`,
        source: 'hydrated',
        outcome: 'accepted',
        messageId: parent.messageId,
        recipient: parent.recipientSlug,
        ...(projectDisplay ? { project: projectDisplay } : {}),
        ...(parent.dispatchedAt ? { dispatchedAt: parent.dispatchedAt } : {}),
        captions: [],
        replies: [],
        sortTimestampMs: parseIsoMs(parent.dispatchedAt),
        sortOrderSeq: hydratedParentSeq--,
      };
      dispatchGroups.push(group);
      acceptedGroupByMsgId.set(parent.messageId, group);
    }
  }

  // 4. Attach replies strictly by reply_to_message_id === dispatch.messageId (or verified hydrated parent).
  const standaloneReplies: VoiceStandaloneReplyItem[] = [];

  for (const card of replyCards) {
    const meta = replyMeta[card.message_id];
    const isHistoryOnly = Boolean(historyReplyIds?.has(card.message_id));
    const parentId = card.reply_to_message_id?.trim() || '';
    let linkedQuestion: VoiceFeedLinkedQuestion | undefined;
    let targetGroup: MutableDispatchGroup | undefined;

    if (parentId) {
      targetGroup = acceptedGroupByMsgId.get(parentId);
      if (!targetGroup) {
        const parent = hydratedParents[parentId];
        if (parent && parent.accepted === true && parent.messageId === parentId) {
          const projectDisplay = parent.projectSlug || parent.projectId || undefined;
          targetGroup = {
            id: `parent:${parent.messageId}`,
            source: 'hydrated',
            outcome: 'accepted',
            messageId: parent.messageId,
            recipient: parent.recipientSlug,
            ...(projectDisplay ? { project: projectDisplay } : {}),
            ...(parent.dispatchedAt ? { dispatchedAt: parent.dispatchedAt } : {}),
            captions: [],
            replies: [],
            sortTimestampMs: parseIsoMs(parent.dispatchedAt),
            sortOrderSeq: hydratedParentSeq--,
          };
          dispatchGroups.push(targetGroup);
          acceptedGroupByMsgId.set(parentId, targetGroup);
        }
      }
      if (targetGroup) {
        linkedQuestion = {
          ...(targetGroup.messageId ? { messageId: targetGroup.messageId } : {}),
          recipient: targetGroup.recipient || card.sender,
          ...(targetGroup.project ? { project: targetGroup.project } : {}),
          ...(targetGroup.dispatchedAt ? { dispatchedAt: targetGroup.dispatchedAt } : {}),
        };
      }
    }

    const replyEntry: VoiceFeedReplyEntry = {
      card,
      ...(meta?.replyId ? { replyId: meta.replyId } : {}),
      ...(meta?.createdAt ? { createdAt: meta.createdAt } : {}),
      ...(meta?.firstCompletedAt ? { firstCompletedAt: meta.firstCompletedAt } : {}),
      ...(meta?.createdRevision !== undefined ? { createdRevision: meta.createdRevision } : {}),
      ...(meta?.updatedRevision !== undefined ? { updatedRevision: meta.updatedRevision } : {}),
      ...(linkedQuestion ? { linkedQuestion } : {}),
      captions: replyCaptionsByMsgId.get(card.message_id) ?? [],
      ...(isHistoryOnly ? { historyOnly: true } : {}),
    };

    if (targetGroup) {
      targetGroup.replies.push(replyEntry);
      continue;
    }

    // Zero heuristics: missing or unmatched reply_to_message_id renders standalone.
    const sortTimestampMs = parseIsoMs(meta?.createdAt) || meta?.receivedAtMs || 0;
    const sortOrderSeq = meta?.orderSeq ?? card.arrival_seq;
    standaloneReplies.push({
      kind: 'standalone_reply',
      id: `reply:${card.message_id}`,
      reply: replyEntry,
      sortTimestampMs,
      sortOrderSeq,
    });
  }

  // Sort replies chronologically in place within each dispatch group.
  const feedItems: VoiceFeedItem[] = [];
  for (const group of dispatchGroups) {
    group.replies.sort((a, b) => compareRepliesChronologically(a, b, replyMeta));
    feedItems.push({
      kind: 'dispatch',
      id: group.id,
      source: group.source,
      outcome: group.outcome,
      ...(group.messageId ? { messageId: group.messageId } : {}),
      ...(group.requestId ? { requestId: group.requestId } : {}),
      ...(group.utteranceId ? { utteranceId: group.utteranceId } : {}),
      ...(group.interactionRef ? { interactionRef: group.interactionRef } : {}),
      ...(group.recipient ? { recipient: group.recipient } : {}),
      ...(group.project ? { project: group.project } : {}),
      ...(group.dispatchedAt ? { dispatchedAt: group.dispatchedAt } : {}),
      ...(group.candidates ? { candidates: group.candidates } : {}),
      ...(group.reason ? { reason: group.reason } : {}),
      ...(group.warning ? { warning: group.warning } : {}),
      captions: group.captions,
      replies: group.replies,
      sortTimestampMs: group.sortTimestampMs,
      sortOrderSeq: group.sortOrderSeq,
    });
  }

  feedItems.push(...standaloneReplies);

  // 5. Group remaining captions (clarification-only, no-dispatch, or legacy v1 captions)
  //    by utterance_id without inventing a receipt.
  const standaloneTurnsByUtterance = new Map<
    string,
    {
      id: string;
      utteranceId?: string;
      captions: VoiceCaptionEntry[];
      sortTimestampMs: number;
      sortOrderSeq: number;
    }
  >();

  for (const caption of captions) {
    if (consumedCaptionSpans.has(caption.spanId)) continue;
    const meta = captionMeta[caption.spanId];
    const ts = meta?.receivedAtMs ?? 0;
    const seq = meta?.orderSeq ?? caption.seq;
    const key = caption.utteranceId ? `turn:${caption.utteranceId}` : `caption:${caption.spanId}`;
    let turn = standaloneTurnsByUtterance.get(key);
    if (!turn) {
      turn = {
        id: key,
        ...(caption.utteranceId ? { utteranceId: caption.utteranceId } : {}),
        captions: [],
        sortTimestampMs: ts,
        sortOrderSeq: seq,
      };
      standaloneTurnsByUtterance.set(key, turn);
    }
    turn.captions.push(caption);
  }

  // An answer.source may arrive before (or without) any caption for its turn.
  for (const rec of Object.values(answerSources)) {
    const key = `turn:${rec.utteranceId}`;
    if (standaloneTurnsByUtterance.has(key)) continue;
    standaloneTurnsByUtterance.set(key, {
      id: key,
      utteranceId: rec.utteranceId,
      captions: [],
      sortTimestampMs: rec.receivedAtMs,
      sortOrderSeq: rec.orderSeq,
    });
  }

  for (const turn of standaloneTurnsByUtterance.values()) {
    const answer = turn.utteranceId ? answerSources[turn.utteranceId] : undefined;
    const enrichedCaptions: VoiceCaptionEntry[] = turn.captions.map((c) => {
      if (c.playbackId && completedPlaybackIds?.has(c.playbackId) && !c.playbackCompleted) {
        return { ...c, playbackCompleted: true };
      }
      return c;
    });
    let outcomeKind: DirectOutcomeKind | undefined;
    let interactionRef: string | undefined;
    for (const c of enrichedCaptions) {
      // Within this utterance the newest caption carrying a ref wins; other utterances never contribute.
      interactionRef = validInteractionRef(c.turnRef) ?? interactionRef;
    }
    for (const c of enrichedCaptions) {
      if (c.speaker === 'assistant' && c.outcomeKind) {
        outcomeKind = c.outcomeKind;
      }
    }
    const memoryUsed: VoiceFeedMemoryUsedEntry[] | undefined =
      answer?.message.memory_used && answer.message.memory_used.length > 0
        ? answer.message.memory_used.map((ref) => ({
            ref,
            invalidated: Boolean(invalidatedMemoryEntryIds?.has(ref.entry_id)),
          }))
        : undefined;
    feedItems.push({
      kind: 'standalone_turn',
      id: turn.id,
      ...(turn.utteranceId ? { utteranceId: turn.utteranceId } : {}),
      ...(interactionRef ? { interactionRef } : {}),
      captions: enrichedCaptions,
      ...(outcomeKind ? { outcomeKind } : {}),
      ...(answer ? { answer } : {}),
      ...(memoryUsed ? { memoryUsed } : {}),
      sortTimestampMs: turn.sortTimestampMs,
      sortOrderSeq: turn.sortOrderSeq,
    });
  }

  if (drafts && drafts.length > 0) {
    for (const draft of drafts) {
      if (draft.dismissed) continue;
      feedItems.push({
        kind: 'draft',
        id: `draft:${draft.draftId}`,
        draft,
        sortTimestampMs: draft.receivedAtMs,
        sortOrderSeq: draft.orderSeq,
      });
    }
  }

  feedItems.sort(compareFeedItemsNewestFirst);
  return feedItems;
}

/**
 * Returns true only when `spanId` is currently present as a visible caption in
 * the active feed (excluding assistant captions withheld due to access_changed).
 * Used to verify an assistant prior-answer source link before rendering or opening it.
 */
export function hasRenderedCaptionSpan(items: readonly VoiceFeedItem[], spanId: string): boolean {
  if (!spanId) return false;
  for (const item of items) {
    if (item.kind === 'standalone_turn') {
      const withheld = item.answer?.message.state === 'access_changed';
      for (const c of item.captions) {
        if (withheld && c.speaker === 'assistant') continue;
        if (c.spanId === spanId) return true;
      }
    } else if (item.kind === 'dispatch') {
      for (const c of item.captions) {
        if (c.spanId === spanId) return true;
      }
      for (const r of item.replies) {
        for (const c of r.captions) {
          if (c.spanId === spanId) return true;
        }
      }
    } else if (item.kind === 'standalone_reply') {
      for (const c of item.reply.captions) {
        if (c.spanId === spanId) return true;
      }
    }
  }
  return false;
}

function comparePlayedNewestFirst(
  a: VoiceFeedReplyEntry,
  b: VoiceFeedReplyEntry,
  replyMeta: Readonly<Record<string, VoiceReplyMeta>>
): number {
  const aMs =
    parseIsoMs(a.firstCompletedAt) ||
    parseIsoMs(a.createdAt) ||
    replyMeta[a.card.message_id]?.receivedAtMs ||
    0;
  const bMs =
    parseIsoMs(b.firstCompletedAt) ||
    parseIsoMs(b.createdAt) ||
    replyMeta[b.card.message_id]?.receivedAtMs ||
    0;
  if (aMs !== bMs) {
    return bMs - aMs;
  }
  const aSeq = replyMeta[a.card.message_id]?.orderSeq ?? a.card.arrival_seq;
  const bSeq = replyMeta[b.card.message_id]?.orderSeq ?? b.card.arrival_seq;
  if (aSeq !== bSeq) {
    return bSeq - aSeq;
  }
  return a.card.message_id.localeCompare(b.card.message_id);
}

/**
 * Splits reply entries into strictly disjoint Pending and Previously played lists
 * while preserving linked questions, captions, source links, and unrelated send
 * warnings without duplicating any reply card.
 */
export function splitVoiceReplyLists(
  feedItems: readonly VoiceFeedItem[],
  replyMeta: Readonly<Record<string, VoiceReplyMeta>>,
  completedReplyIds?: ReadonlySet<string>
): VoiceReplyListsProjection {
  const pendingItems: VoiceFeedReplyEntry[] = [];
  const previouslyPlayedItems: VoiceFeedReplyEntry[] = [];
  const activityItems: VoiceFeedItem[] = [];
  const seenReplyIds = new Set<string>();

  const classifyReply = (entry: VoiceFeedReplyEntry): void => {
    const msgId = entry.card.message_id;
    if (seenReplyIds.has(msgId)) return;
    seenReplyIds.add(msgId);
    const isPlayed =
      Boolean(entry.firstCompletedAt) ||
      Boolean(completedReplyIds?.has(msgId)) ||
      entry.card.playback_state === 'completed';
    if (isPlayed) {
      previouslyPlayedItems.push(entry);
    } else {
      pendingItems.push(entry);
    }
  };

  for (const item of feedItems) {
    if (item.kind === 'standalone_reply') {
      classifyReply(item.reply);
      continue;
    }
    if (item.kind === 'standalone_turn' || item.kind === 'draft') {
      activityItems.push(item);
      continue;
    }
    for (const reply of item.replies) {
      classifyReply(reply);
    }
    // Keep unrelated send warnings, non-accepted dispatches, receipt captions, or
    // dispatches with no correlated replies visible in the activity list without
    // duplicating any reply cards already rendered in Pending / Previously played.
    if (
      item.warning ||
      item.outcome !== 'accepted' ||
      item.captions.length > 0 ||
      item.replies.length === 0
    ) {
      activityItems.push({
        ...item,
        replies: [],
      });
    }
  }

  pendingItems.sort((a, b) => compareRepliesChronologically(a, b, replyMeta));
  previouslyPlayedItems.sort((a, b) => comparePlayedNewestFirst(a, b, replyMeta));

  return {
    pendingItems,
    previouslyPlayedItems,
    activityItems,
  };
}
