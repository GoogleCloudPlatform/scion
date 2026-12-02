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
 * Native chat emoji reactions client (ptone/scion#1039, design §3.2 & §3.6).
 *
 * Owns:
 * - The curated 12-emoji allowlist mirroring `pkg/hub/webchat/reaction_emoji.go`
 *   (cross-language parity checked via `pkg/hub/webchat/testdata/reaction_emoji.json`).
 * - REST helpers for `PUT` and `DELETE` on `/api/v1/conversations/{id}/messages/{messageId}/reactions/{emoji}`.
 * - A thread-level `ChatReactionsStore` that keeps a stable `MessageReactions`
 *   object reference per message, performs optimistic toggles, reconciles with
 *   the server's monotonic `rev`, and rolls back with a toast on error.
 */

import type { MessageReactions, ReactionActorView, ReactionSummary } from '../shared/types.js';
import { showToast } from '../utils/toast.js';
import { apiFetch, extractApiError } from './api.js';

export type { MessageReactions, ReactionActorView, ReactionSummary };

/** One curated emoji entry in the native chat reaction allowlist. */
export interface ReactionEmoji {
  readonly glyph: string;
  readonly name: string;
}

/**
 * Curated v1 allowlist of 12 emoji in canonical display order.
 * Must stay in exact parity with `pkg/hub/webchat/reaction_emoji.go`
 * (verified via `pkg/hub/webchat/testdata/reaction_emoji.json`).
 */
export const REACTION_EMOJIS: readonly ReactionEmoji[] = Object.freeze([
  Object.freeze({ glyph: '\u{1F44D}', name: '+1' }),
  Object.freeze({ glyph: '\u{1F44E}', name: '-1' }),
  Object.freeze({ glyph: '\u2764\uFE0F', name: 'heart' }),
  Object.freeze({ glyph: '\u{1F389}', name: 'tada' }),
  Object.freeze({ glyph: '\u{1F604}', name: 'smile' }),
  Object.freeze({ glyph: '\u{1F615}', name: 'confused' }),
  Object.freeze({ glyph: '\u{1F440}', name: 'eyes' }),
  Object.freeze({ glyph: '\u2705', name: 'white_check_mark' }),
  Object.freeze({ glyph: '\u274C', name: 'x' }),
  Object.freeze({ glyph: '\u{1F680}', name: 'rocket' }),
  Object.freeze({ glyph: '\u{1F64F}', name: 'pray' }),
  Object.freeze({ glyph: '\u{1F6D1}', name: 'stop_sign' }),
]);

const EMOJI_BY_GLYPH = new Map<string, ReactionEmoji>(REACTION_EMOJIS.map((e) => [e.glyph, e]));
const EMOJI_BY_NAME = new Map<string, ReactionEmoji>(REACTION_EMOJIS.map((e) => [e.name, e]));

/** Look up a curated reaction emoji by canonical glyph or shortcode name. */
export function findReactionEmoji(glyphOrName: string): ReactionEmoji | undefined {
  if (!glyphOrName) return undefined;
  return EMOJI_BY_GLYPH.get(glyphOrName) ?? EMOJI_BY_NAME.get(glyphOrName.toLowerCase());
}

/** Response returned by `PUT` and `DELETE .../reactions/{emoji}`. */
export interface ReactionChangeResponse {
  changed: boolean;
  reactions: MessageReactions;
  historyMessageId?: string;
}

/** Thrown by reaction API helpers with the hub's error message and HTTP status. */
export class ReactionsError extends Error {
  constructor(
    message: string,
    readonly status: number
  ) {
    super(message);
    this.name = 'ReactionsError';
  }
}

function reactionPath(conversationId: string, messageId: string, emoji: string): string {
  return (
    `/api/v1/conversations/${encodeURIComponent(conversationId)}` +
    `/messages/${encodeURIComponent(messageId)}` +
    `/reactions/${encodeURIComponent(emoji)}`
  );
}

/** Idempotently add a reaction to a message. */
export async function putReaction(
  conversationId: string,
  messageId: string,
  emoji: string
): Promise<ReactionChangeResponse> {
  const res = await apiFetch(reactionPath(conversationId, messageId, emoji), { method: 'PUT' });
  if (!res.ok) {
    throw new ReactionsError(await extractApiError(res, 'Could not add reaction'), res.status);
  }
  return (await res.json()) as ReactionChangeResponse;
}

/** Idempotently remove the caller's reaction from a message. */
export async function deleteReaction(
  conversationId: string,
  messageId: string,
  emoji: string
): Promise<ReactionChangeResponse> {
  const res = await apiFetch(reactionPath(conversationId, messageId, emoji), { method: 'DELETE' });
  if (!res.ok) {
    throw new ReactionsError(await extractApiError(res, 'Could not remove reaction'), res.status);
  }
  return (await res.json()) as ReactionChangeResponse;
}

/** Minimal actor identity used for optimistic updates. */
export interface OptimisticReactionActor {
  id: string;
  name: string;
}

/**
 * Compute the next optimistic `MessageReactions` for toggling `emoji`.
 * Returns the new immutable `MessageReactions` and whether the toggle is an add
 * (`true`) or a remove (`false`).
 */
export function computeOptimisticToggle(
  current: MessageReactions | undefined,
  emoji: string,
  actor?: OptimisticReactionActor
): { next: MessageReactions; adding: boolean } {
  const rev = current?.rev ?? 0;
  const items = current?.items ?? [];
  const idx = items.findIndex((it) => it.emoji === emoji);
  const existing = idx >= 0 ? items[idx] : undefined;
  const adding = !existing?.mine;

  if (adding) {
    const actorEntry: ReactionActorView | null =
      actor && actor.id
        ? {
            kind: 'user',
            id: actor.id,
            name: actor.name || 'You',
            reactedAt: new Date().toISOString(),
          }
        : null;

    if (existing) {
      const hasActor = actorEntry ? existing.actors.some((a) => a.id === actorEntry.id) : false;
      const nextActors =
        actorEntry && !hasActor && existing.actors.length < 10
          ? [...existing.actors, actorEntry]
          : existing.actors;
      const nextItem: ReactionSummary = {
        ...existing,
        count: existing.count + 1,
        mine: true,
        actors: nextActors,
      };
      const nextItems = items.map((it, i) => (i === idx ? nextItem : it));
      return { next: { rev, items: nextItems }, adding: true };
    }

    const entry = findReactionEmoji(emoji);
    const nextItem: ReactionSummary = {
      emoji: entry?.glyph ?? emoji,
      name: entry?.name ?? '',
      count: 1,
      mine: true,
      actors: actorEntry ? [actorEntry] : [],
    };
    return { next: { rev, items: [...items, nextItem] }, adding: true };
  }

  // Removing caller's own reaction.
  const nextCount = Math.max(0, existing.count - 1);
  if (nextCount === 0) {
    return {
      next: { rev, items: items.filter((_, i) => i !== idx) },
      adding: false,
    };
  }
  const nextActors =
    actor && actor.id ? existing.actors.filter((a) => a.id !== actor.id) : existing.actors;
  const nextItem: ReactionSummary = {
    ...existing,
    count: nextCount,
    mine: false,
    actors: nextActors,
  };
  return {
    next: { rev, items: items.map((it, i) => (i === idx ? nextItem : it)) },
    adding: false,
  };
}

/** Format the accessible label for a reaction chip (e.g. "👍 3 reactions, including you"). */
export function formatReactionAriaLabel(item: ReactionSummary): string {
  const unit = item.count === 1 ? 'reaction' : 'reactions';
  const base = `${item.emoji} ${item.count} ${unit}`;
  return item.mine ? `${base}, including you` : base;
}

/** Format the tooltip text listing actors who reacted (up to 10 names + "and N others"). */
export function formatReactionTooltip(item: ReactionSummary): string {
  const shown = item.actors
    .map((a) => a.name.trim())
    .filter((n) => n.length > 0)
    .slice(0, 10);
  const remaining = Math.max(0, item.count - shown.length);
  if (shown.length === 0) {
    return item.count === 1 ? '1 reaction' : `${item.count} reactions`;
  }
  if (remaining > 0) {
    const suffix = remaining === 1 ? '1 other' : `${remaining} others`;
    return `${shown.join(', ')}, and ${suffix}`;
  }
  return shown.join(', ');
}

export interface ToggleReactionOptions {
  conversationId: string;
  messageId: string;
  emoji: string;
  actor?: OptimisticReactionActor;
  onChange: () => void;
}

/** Actor metadata carried on a live `chat.message.reactions` SSE event. */
export interface ChatReactionEventActor {
  kind: string;
  id: string;
  name: string;
}

/**
 * Payload of a live `chat.message.reactions` SSE event (design §3.5).
 * `reactions.items` omits per-viewer `mine`; the client resolves `mine`
 * locally from `actor.id` and its prior state.
 */
export interface ChatMessageReactionsEvent {
  conversationKey: string;
  conversationId?: string;
  messageId: string;
  rev: number;
  op: 'add' | 'remove' | 'clear';
  emoji?: string;
  actor?: ChatReactionEventActor;
  reactions: MessageReactions;
}

interface PendingReactionOp {
  seq: number;
  emoji: string;
  adding: boolean;
  actor?: OptimisticReactionActor;
}

function applyOptimisticOp(
  current: MessageReactions | undefined,
  op: PendingReactionOp
): MessageReactions {
  const rev = current?.rev ?? 0;
  const items = current?.items ?? [];
  const idx = items.findIndex((it) => it.emoji === op.emoji);
  const existing = idx >= 0 ? items[idx] : undefined;

  if (op.adding) {
    if (existing?.mine) {
      return current ?? { rev, items };
    }
    const actorEntry: ReactionActorView | null =
      op.actor && op.actor.id
        ? {
            kind: 'user',
            id: op.actor.id,
            name: op.actor.name || 'You',
            reactedAt: new Date().toISOString(),
          }
        : null;
    if (existing) {
      const hasActor = actorEntry ? existing.actors.some((a) => a.id === actorEntry.id) : false;
      const nextActors =
        actorEntry && !hasActor && existing.actors.length < 10
          ? [...existing.actors, actorEntry]
          : existing.actors;
      const nextItem: ReactionSummary = {
        ...existing,
        count: existing.count + 1,
        mine: true,
        actors: nextActors,
      };
      return { rev, items: items.map((it, i) => (i === idx ? nextItem : it)) };
    }
    const entry = findReactionEmoji(op.emoji);
    const nextItem: ReactionSummary = {
      emoji: entry?.glyph ?? op.emoji,
      name: entry?.name ?? '',
      count: 1,
      mine: true,
      actors: actorEntry ? [actorEntry] : [],
    };
    return { rev, items: [...items, nextItem] };
  }

  // Removing caller's own reaction.
  if (!existing?.mine) {
    return current ?? { rev, items };
  }
  const nextCount = Math.max(0, existing.count - 1);
  if (nextCount === 0) {
    return { rev, items: items.filter((_, i) => i !== idx) };
  }
  const nextActors =
    op.actor && op.actor.id
      ? existing.actors.filter((a) => a.id !== op.actor!.id)
      : existing.actors;
  const nextItem: ReactionSummary = {
    ...existing,
    count: nextCount,
    mine: false,
    actors: nextActors,
  };
  return { rev, items: items.map((it, i) => (i === idx ? nextItem : it)) };
}

/**
 * Thread-level reactions store.
 *
 * Keeps a stable `MessageReactions` object reference per `messageId` so
 * `<scion-chat-message>` only receives a new `.reactions` identity when that
 * message's reactions actually change (design §3.6).
 */
export class ChatReactionsStore {
  private readonly byMessage = new Map<string, MessageReactions>();
  /** Highest server-confirmed `rev` observed per message. */
  private readonly serverRev = new Map<string, number>();
  /** Last server-confirmed `MessageReactions` snapshot per message (confirmed `mine` only). */
  private readonly serverSnapshot = new Map<string, MessageReactions>();
  /** In-flight optimistic toggles overlaid on top of `serverSnapshot`. */
  private readonly pendingOps = new Map<string, PendingReactionOp[]>();
  /** Monotonic local request sequence per message. */
  private readonly reqSeq = new Map<string, number>();
  /** Incremented on `clear()` so in-flight responses from a previous conversation are ignored. */
  private clearGen = 0;

  /** Return the stable `MessageReactions` object for a message, or `undefined`. */
  get(messageId: string): MessageReactions | undefined {
    return this.byMessage.get(messageId);
  }

  /** Clear all state (call when switching conversations). */
  clear(): void {
    this.clearGen += 1;
    this.byMessage.clear();
    this.serverRev.clear();
    this.serverSnapshot.clear();
    this.pendingOps.clear();
    this.reqSeq.clear();
  }

  /** Remove state for a single message (e.g. evicted or soft-deleted). */
  delete(messageId: string): boolean {
    this.serverRev.delete(messageId);
    this.serverSnapshot.delete(messageId);
    this.pendingOps.delete(messageId);
    this.reqSeq.delete(messageId);
    return this.byMessage.delete(messageId);
  }

  /** Recompute the visible `byMessage` entry by overlaying `pendingOps` on `serverSnapshot`. */
  private recompute(messageId: string): void {
    const base = this.serverSnapshot.get(messageId);
    const ops = this.pendingOps.get(messageId);
    if (!ops || ops.length === 0) {
      if (base === undefined) {
        this.byMessage.delete(messageId);
      } else {
        this.byMessage.set(messageId, base);
      }
      return;
    }
    let current = base;
    for (const op of ops) {
      current = applyOptimisticOp(current, op);
    }
    if (current === undefined) {
      this.byMessage.delete(messageId);
    } else {
      this.byMessage.set(messageId, current);
    }
  }

  private removePendingOp(messageId: string, seq: number): void {
    const ops = this.pendingOps.get(messageId);
    if (!ops) return;
    const next = ops.filter((op) => op.seq !== seq);
    if (next.length === 0) {
      this.pendingOps.delete(messageId);
    } else {
      this.pendingOps.set(messageId, next);
    }
  }

  /**
   * Seed or reconcile reactions from server-loaded history messages.
   * Only replaces an entry when the incoming `rev` is strictly newer than the
   * last server-confirmed `rev` (or when no entry exists yet), preserving
   * object identity for unchanged messages.
   */
  seedFromMessages(messages: ReadonlyArray<{ id: string; reactions?: MessageReactions }>): boolean {
    let changed = false;
    for (const msg of messages) {
      if (!msg.reactions) continue;
      const prevRev = this.serverRev.get(msg.id);
      if (prevRev !== undefined && msg.reactions.rev <= prevRev) {
        continue;
      }
      const normalized = Array.isArray(msg.reactions.items)
        ? msg.reactions
        : { rev: msg.reactions.rev, items: [] };
      this.serverRev.set(msg.id, msg.reactions.rev);
      this.serverSnapshot.set(msg.id, normalized);
      this.recompute(msg.id);
      changed = true;
    }
    return changed;
  }

  /**
   * Apply a server-authoritative `MessageReactions` snapshot if its `rev` is
   * strictly newer than the last confirmed `rev` for the message, preserving
   * object identity on same-rev replays and rejecting out-of-order lower revs.
   * Returns `true` if the stored reference changed.
   */
  reconcile(messageId: string, incoming: MessageReactions): boolean {
    const prevRev = this.serverRev.get(messageId);
    if (prevRev !== undefined && incoming.rev <= prevRev) {
      return false;
    }
    const normalized = Array.isArray(incoming.items) ? incoming : { rev: incoming.rev, items: [] };
    this.serverRev.set(messageId, incoming.rev);
    this.serverSnapshot.set(messageId, normalized);
    this.recompute(messageId);
    return true;
  }

  /**
   * Apply a live `chat.message.reactions` SSE event (design §3.5).
   *
   * Rejects any event with `rev <= localRev` so out-of-order events never
   * regress state and same-rev replays keep object identity. Because the
   * broadcast payload omits per-viewer `mine`, carries `mine` over strictly
   * from the last confirmed `serverSnapshot` (never from unconfirmed optimistic
   * state), overriding `evt.emoji` when `evt.actor.id === selfUserId` (for
   * human user actors), then re-overlays any in-flight optimistic toggles.
   *
   * Returns `true` if the stored reference changed.
   */
  applyLiveEvent(evt: ChatMessageReactionsEvent, selfUserId?: string): boolean {
    if (!evt.messageId || typeof evt.rev !== 'number' || evt.rev <= 0) {
      return false;
    }
    const localRev = this.serverRev.get(evt.messageId) ?? 0;
    if (evt.rev <= localRev) {
      return false;
    }

    const prevConfirmed = this.serverSnapshot.get(evt.messageId);
    const confirmedMineByEmoji = new Map<string, boolean>();
    if (prevConfirmed?.items) {
      for (const item of prevConfirmed.items) {
        if (item.mine) {
          confirmedMineByEmoji.set(item.emoji, true);
        }
      }
    }

    const isSelfActor =
      Boolean(selfUserId) && evt.actor?.id === selfUserId && evt.actor?.kind !== 'agent';

    const rawItems = Array.isArray(evt.reactions?.items) ? evt.reactions.items : [];
    const nextItems: ReactionSummary[] = rawItems.map((item) => {
      let mine: boolean;
      if (isSelfActor && evt.emoji && item.emoji === evt.emoji) {
        mine = evt.op === 'add';
      } else {
        mine = confirmedMineByEmoji.get(item.emoji) ?? false;
      }
      return {
        ...item,
        mine,
        actors: Array.isArray(item.actors) ? item.actors : [],
      };
    });

    const next: MessageReactions = {
      rev: evt.rev,
      items: nextItems,
    };
    this.serverRev.set(evt.messageId, evt.rev);
    this.serverSnapshot.set(evt.messageId, next);
    this.recompute(evt.messageId);
    return true;
  }

  /**
   * Optimistically toggle `emoji` on `messageId`, send `PUT` or `DELETE`,
   * reconcile with the server response's `rev`, and roll back + toast on error.
   */
  async toggle(opts: ToggleReactionOptions): Promise<void> {
    const { conversationId, messageId, emoji, actor, onChange } = opts;
    if (!conversationId || !messageId || !emoji) return;

    const gen = this.clearGen;
    const prevVisible = this.byMessage.get(messageId);
    const adding = !prevVisible?.items.find((it) => it.emoji === emoji)?.mine;
    const seq = (this.reqSeq.get(messageId) ?? 0) + 1;
    this.reqSeq.set(messageId, seq);

    const op: PendingReactionOp = {
      seq,
      emoji,
      adding,
      ...(actor ? { actor } : {}),
    };
    const ops = this.pendingOps.get(messageId) ?? [];
    ops.push(op);
    this.pendingOps.set(messageId, ops);

    this.recompute(messageId);
    onChange();

    try {
      const res = adding
        ? await putReaction(conversationId, messageId, emoji)
        : await deleteReaction(conversationId, messageId, emoji);

      if (this.clearGen !== gen) return;
      this.removePendingOp(messageId, seq);

      const latestServerRev = this.serverRev.get(messageId) ?? -1;
      if (res.reactions.rev > latestServerRev) {
        this.serverRev.set(messageId, res.reactions.rev);
        this.serverSnapshot.set(messageId, res.reactions);
      } else if (res.reactions.rev === latestServerRev) {
        this.serverSnapshot.set(messageId, res.reactions);
      }
      this.recompute(messageId);
      onChange();
    } catch (err) {
      if (this.clearGen === gen) {
        this.removePendingOp(messageId, seq);
        this.recompute(messageId);
        onChange();
      }
      const fallback = adding ? 'Could not add reaction' : 'Could not remove reaction';
      const message = err instanceof Error && err.message ? err.message : fallback;
      showToast(message, 'danger');
    }
  }
}
