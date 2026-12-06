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
 * Deduplication window for the inline "Not delivered to any agent" notice on
 * unmentioned thread messages (ptone/scion#10880).
 *
 * In human-to-human threads, repeating the full inline notice under every
 * message becomes visual noise. We show the full inline notice on the first
 * unmentioned message from a user in a conversation, then suppress the inline
 * text (keeping a subtle per-message icon + tooltip) for subsequent
 * unmentioned messages from that user in that conversation for
 * {@link NO_RECIPIENT_NOTICE_WINDOW_MS}, or until the user sends a message
 * targeting an agent (which resets the window).
 *
 * State is derived deterministically from the conversation's messages and
 * backed by per-user, per-conversation `localStorage` so suppression remains
 * consistent across reloads and paginated history.
 */

/** How long the inline notice is suppressed after being shown once (30 minutes). */
export const NO_RECIPIENT_NOTICE_WINDOW_MS = 30 * 60 * 1000;

/** Prefix for per-user, per-conversation localStorage entries. */
export const NO_RECIPIENT_NOTICE_STORAGE_PREFIX = 'scion-chat-no-recipient-notice:';

/** Persisted anchor for the active suppression window. */
export interface NoRecipientNoticeState {
  /** Epoch ms timestamp of the message that opened the current notice window. */
  shownAtMs: number;
  /** ID of the message that opened the current notice window. */
  shownMessageId: string;
}

/** Minimal message fields needed to evaluate notice deduplication. */
export interface NoRecipientNoticeCandidate {
  id: string;
  senderId: string;
  type: string;
  createdAt: string;
  dispatchState?: string;
  recipient?: string;
}

/** Result of evaluating whether a target message should suppress the inline notice. */
export interface NoRecipientNoticeEvaluation {
  /** True when the target `no_recipient` message should show only the subtle indicator. */
  suppressed: boolean;
  /** Latest active window state, or `null` if no window is active / it was reset. */
  nextState: NoRecipientNoticeState | null;
  /** True when at least one settled own non-system message was observed in `messages`. */
  hasSettledOwnMessages: boolean;
}

/**
 * Settled dispatch states that indicate the message targeted an agent (as
 * opposed to `no_recipient` or an unsettled optimistic `pending` send).
 */
const AGENT_DELIVERY_STATES = new Set([
  'dispatched',
  'delivered',
  'deferred',
  'not_applicable',
  'failed',
  'partial',
  'waking',
  'resuming',
]);

/**
 * Build the `localStorage` key scoped to a specific user and conversation.
 * URI-encoding prevents `:` delimiters inside conversation keys (e.g.
 * `dm:user:a:user:b`) or user IDs from colliding.
 */
export function noRecipientNoticeStorageKey(userId: string, conversationKey: string): string {
  return `${NO_RECIPIENT_NOTICE_STORAGE_PREFIX}${encodeURIComponent(userId)}:${encodeURIComponent(conversationKey)}`;
}

/** Read the persisted notice window state for `(userId, conversationKey)`. */
export function loadNoRecipientNoticeState(
  userId: string,
  conversationKey: string
): NoRecipientNoticeState | null {
  if (!userId || !conversationKey) return null;
  try {
    const raw = localStorage.getItem(noRecipientNoticeStorageKey(userId, conversationKey));
    if (!raw) return null;
    const parsed: unknown = JSON.parse(raw);
    if (
      typeof parsed === 'object' &&
      parsed !== null &&
      typeof (parsed as NoRecipientNoticeState).shownAtMs === 'number' &&
      Number.isFinite((parsed as NoRecipientNoticeState).shownAtMs) &&
      typeof (parsed as NoRecipientNoticeState).shownMessageId === 'string' &&
      (parsed as NoRecipientNoticeState).shownMessageId.length > 0
    ) {
      return {
        shownAtMs: (parsed as NoRecipientNoticeState).shownAtMs,
        shownMessageId: (parsed as NoRecipientNoticeState).shownMessageId,
      };
    }
    return null;
  } catch {
    // localStorage may throw in private browsing mode or hold corrupt JSON.
    return null;
  }
}

/** Persist the notice window state for `(userId, conversationKey)`. */
export function saveNoRecipientNoticeState(
  userId: string,
  conversationKey: string,
  state: NoRecipientNoticeState
): void {
  if (!userId || !conversationKey) return;
  try {
    localStorage.setItem(
      noRecipientNoticeStorageKey(userId, conversationKey),
      JSON.stringify(state)
    );
  } catch {
    // localStorage may throw in private browsing mode — silently ignore.
  }
}

/** Clear the persisted notice window state for `(userId, conversationKey)`. */
export function clearNoRecipientNoticeState(userId: string, conversationKey: string): void {
  if (!userId || !conversationKey) return;
  try {
    localStorage.removeItem(noRecipientNoticeStorageKey(userId, conversationKey));
  } catch {
    // localStorage may throw in private browsing mode — silently ignore.
  }
}

/**
 * Whether `msg` targeted/mentioned an agent (and therefore resets the
 * `no_recipient` suppression window).
 */
export function isAgentTargetedMessage(msg: NoRecipientNoticeCandidate): boolean {
  if (msg.dispatchState === 'no_recipient') return false;
  if (msg.dispatchState && AGENT_DELIVERY_STATES.has(msg.dispatchState)) return true;
  if (msg.recipient && msg.recipient.startsWith('agent:')) return true;
  return false;
}

/**
 * Deterministically evaluate whether `targetMessageId` should suppress the
 * full inline "Not delivered to any agent" notice.
 *
 * Walks the current user's non-system messages in chronological order:
 * - The first `no_recipient` message opens a suppression window anchored at
 *   its timestamp (`suppressed = false`).
 * - Subsequent `no_recipient` messages within `windowMs` of the anchor are
 *   suppressed (`suppressed = true`); the anchor does not slide.
 * - A `no_recipient` message at or after `anchor + windowMs` opens a new
 *   window (`suppressed = false`).
 * - Any message targeting an agent resets the window to `null`, so the next
 *   `no_recipient` message shows the full inline notice again.
 * - `priorState` (loaded from `localStorage`) seeds the walk only when its
 *   opening message is not in the loaded buffer and strictly predates the
 *   earliest loaded own message (e.g., paginated out or deleted).
 */
export function evaluateNoRecipientNotice(options: {
  messages: readonly NoRecipientNoticeCandidate[];
  targetMessageId: string;
  currentUserId: string;
  priorState?: NoRecipientNoticeState | null;
  systemMessageTypes?: ReadonlySet<string>;
  windowMs?: number;
}): NoRecipientNoticeEvaluation {
  const { messages, targetMessageId, currentUserId, systemMessageTypes } = options;
  const priorState = options.priorState ?? null;
  const windowMs = options.windowMs ?? NO_RECIPIENT_NOTICE_WINDOW_MS;

  if (!currentUserId) {
    return { suppressed: false, nextState: priorState, hasSettledOwnMessages: false };
  }

  const ownMessages: NoRecipientNoticeCandidate[] = [];
  let priorInBuffer = false;
  let hasSettledOwnMessages = false;

  for (const msg of messages) {
    if (msg.senderId !== currentUserId) continue;
    if (systemMessageTypes?.has(msg.type)) continue;
    ownMessages.push(msg);
    if (priorState && msg.id === priorState.shownMessageId) {
      priorInBuffer = true;
    }
    if (msg.dispatchState === 'no_recipient' || isAgentTargetedMessage(msg)) {
      hasSettledOwnMessages = true;
    }
  }

  if (ownMessages.length === 0) {
    return { suppressed: false, nextState: priorState, hasSettledOwnMessages: false };
  }

  const firstOwnMs = Date.parse(ownMessages[0].createdAt);
  let windowState: NoRecipientNoticeState | null =
    priorState && !priorInBuffer && Number.isFinite(firstOwnMs) && priorState.shownAtMs < firstOwnMs
      ? priorState
      : null;

  let targetSuppressed = false;

  for (const msg of ownMessages) {
    if (msg.dispatchState === 'no_recipient') {
      const msgMs = Date.parse(msg.createdAt);
      const suppressed =
        windowState !== null &&
        Number.isFinite(msgMs) &&
        msgMs >= windowState.shownAtMs &&
        msgMs - windowState.shownAtMs < windowMs;

      if (!suppressed && Number.isFinite(msgMs)) {
        windowState = { shownAtMs: msgMs, shownMessageId: msg.id };
      }
      if (msg.id === targetMessageId) {
        targetSuppressed = suppressed;
      }
    } else if (isAgentTargetedMessage(msg)) {
      windowState = null;
    }
  }

  return {
    suppressed: targetSuppressed,
    nextState: windowState,
    hasSettledOwnMessages,
  };
}
