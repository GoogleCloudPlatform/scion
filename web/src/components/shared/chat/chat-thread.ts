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
 * Chat thread orchestrator component.
 *
 * `<scion-chat-thread>` — the main chat view component.
 *
 * Responsibilities:
 * - Owns the message map (keyed by message ID for deduplication)
 * - Manages EventSource (SSE stream) for real-time messages
 * - Backfill-on-reconnect logic
 * - Scroll anchoring (anchor to bottom, "jump to latest" pill when scrolled up)
 * - Reverse-infinite-scroll upward using cursor pagination
 * - Renders chat-message and chat-system-line children
 * - 500-message buffer cap (MAX_BUFFER)
 *
 * Stream/backfill invariant (load-bearing):
 *   on mount:     GET history (limit 50) -> seed map -> open EventSource
 *   on 'message': parse UserMessageEvent -> upsert by id -> re-sort -> autoscroll if pinned
 *   on 'timeout': close stream -> GET history since lastKnownTimestamp -> merge -> reopen
 *   on error:     EventSource auto-reconnects; on 'open' after error, run same backfill
 *   on scroll-top: GET history with cursor -> prepend -> preserve scroll offset
 */

import { LitElement, html, css, nothing } from 'lit';
import type { TemplateResult } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';
import { guard } from 'lit/directives/guard.js';
import { repeat } from 'lit/directives/repeat.js';
import { apiFetch, extractApiError } from '../../../client/api.js';
import type {
  Agent,
  DecisionAnswerMode,
  DecisionResponseSetView,
  DecisionResponseView,
  DecisionUpdatedEvent,
  DecisionView,
  Message,
  ResolvedAgentAvatar,
} from '../../../shared/types.js';
import {
  ANSWERABLE,
  applyDecisionHistoryMaps,
  carryDecisionFields,
  fetchAskerAnswerability,
  patchDecisions,
  readOnlyAnswerability,
  type AskerAnswerability,
  type DecisionAnswerDeniedDetail,
  type DecisionAnsweredDetail,
  type DecisionHistoryMaps,
} from '../../../client/decision-prompts.js';
import type { ChatScheduleDetail, ChatSendDetail, ScionChatComposer } from './chat-composer.js';
import { formatDeletedAgentLabel, isDeletedUnreachableReason } from './chat-message.js';
import {
  clearNoRecipientNoticeState,
  evaluateNoRecipientNotice,
  loadNoRecipientNoticeState,
  saveNoRecipientNoticeState,
  type NoRecipientNoticeEvaluation,
} from './no-recipient-notice.js';
import {
  conversationSupportsScheduledSend,
  conversationSupportsScheduledWake,
  createScheduledMessage,
} from '../../../client/chat-scheduled.js';
import type { ScheduledRestoreDetail, ScionChatScheduledList } from './chat-scheduled-list.js';
import './chat-scheduled-list.js';
import { subscribeMessageActionUpdated } from './message-action-state.js';
import { navigateTo, stateManager } from '../../../client/main.js';
import { agentIndexOf, agentStore } from '../../../client/agent-store.js';
import { openTerminal, agentGraphHref } from '../../../client/open-terminal.js';
import { showToast } from '../../../utils/toast.js';
import { ARCHIVED_BANNER_TEXT } from '../../../client/chat-conversation-lifecycle.js';
import { conversationLifecycleEnabled } from '../../../utils/feature-flags.js';
import { copyRichToClipboard, copyToClipboard, copyWithToast } from '../../../utils/clipboard.js';
import {
  ChatStarsController,
  conversationSupportsStars,
  fetchStarDetail,
  isStarrableMessageId,
  VisibleReconciler,
  type StarItem,
} from '../../../client/chat-stars.js';
import {
  ChatReactionsStore,
  REACTION_EMOJIS,
  type ChatMessageReactionsEvent,
} from '../../../client/chat-reactions.js';
import type { ChatMessageFilter } from '../../../client/chat-routes.js';
import {
  CHAT_RETENTION_FLAG,
  FEATURE_FLAGS_CHANGED_EVENT,
  chatReactionsEnabled,
  commandRequestsEnabled,
  decisionsEnabled,
  isFeatureEnabled,
  mcpClientAuthEnabled,
} from '../../../utils/feature-flags.js';
import { mcpAuthHref } from '../../../client/mcp-auth.js';
import { stripBasePath } from '../../../client/navigation.js';
import {
  fetchCurrentUserExecContainer,
  type CommandRequestExecContainerView,
} from '../../../client/command-requests.js';
import {
  ARTIFACTS_METADATA_KEY,
  ATTACHMENT_ARTIFACTS_FLAG,
  canPublishAnywhere,
  type MessageArtifactRef,
} from '../../../client/artifacts.js';
import './attachment-save-dialog.js';
import type {
  AttachmentArtifactPostDetail,
  SaveAttachmentTarget,
} from './attachment-save-dialog.js';
import { playChimeThrottled } from '../../../utils/audio.js';
import type { ChatAgentMember } from './chat-members.js';
import {
  WAKING_DISPATCH_STATE,
  confirmWake,
  WAKE_OUTCOME_UNKNOWN_MESSAGE,
  WAKE_RETRY_DELAY_MS,
  errorMessageFromBody,
  isChatPostDeniedBody,
  chatPostDeniedReason,
  canReactFromHistory,
  postStateFromHistory,
  readOnlyNoticeText,
  type ChatCapabilities,
  type ChatPostDeniedReason,
  WakeOutcomeUnknownError,
  isAnswerAboutThisSend,
  isGatewayDrop,
  isSendInProgressBody,
  jsonResponse,
  saveDraftForConversation,
  wakeConfirmBudgetMs,
  wakeOfferFromErrorBody,
  type WakeOffer,
} from './chat-wake.js';
import './chat-message.js';
import {
  buildKnownMentionSlugs,
  buildKnownUsersByEmail,
  EMPTY_KNOWN_MENTION_SLUGS,
  knownMentionSlugsKey,
  knownUsersByEmailKey,
  selectionCoversNode,
  type MentionContextMenuDetail,
  type MentionPointerDownDetail,
  type ReplyPreviewInfo,
} from './chat-message.js';
import './chat-system-line.js';
import './chat-composer.js';
import { LongPressController } from './long-press.js';
import { resolveReplyAllTargets, toMentionSlug, type Participant } from './prose-mentions.js';
import './chat-interagent-marker.js';
import {
  formatChatDate,
  renderDateDivider,
  renderRetentionDivider,
  chatDateDividerStyles,
} from './chat-date-divider.js';
import { hasMessagesAfter, unreadDividerAfter } from './chat-unread-divider.js';
import { DisplayZoneController } from '../../../utils/display-zone-controller.js';
import {
  autoDetectedClientTimeZone,
  effectiveTimeZone,
  formatInstantWithZone,
  toWallClockInput,
} from '../../../utils/time.js';
import '../code-editor.js';
import '../markdown-preview.js';
import './chat-file-preview.js';
import type { PreviewTarget } from './chat-file-preview.js';
import './chat-action-sheet.js';
import type {
  ActionSheetReactDetail,
  ActionSheetReaction,
  ActionSheetSelectDetail,
} from './chat-action-sheet.js';
import {
  focusedElement,
  MenuFocus,
  placeMenuInViewport,
  renderMenu,
  runMenuAction,
  shouldUseMenuSheet,
  type MenuAction,
} from './context-menu.js';
import {
  parseContainerPath,
  buildFileApiUrl,
  resolveMessageProjectId,
  type PathLinkTarget,
} from '../../../utils/chat-file-links.js';
import { chatRecentFiles } from '../../../client/chat-recent-files.js';
import {
  findTopVisibleRow,
  rememberFilteredScrollAnchor,
  scrollTopForAnchor,
  takeFilteredScrollAnchor,
  type ChatScrollAnchor,
} from './chat-scroll-anchor.js';
import { ComposerRoomController, type RoomComposer } from './composer-room.js';
import { PinOnResizeController } from './pin-on-resize.js';
import { focusElement } from '../focus-moved.js';
import { findDefaultAgent } from './default-agent.js';
import { replyToContent } from './message-text.js';
import { copyableLinkHref } from './message-link.js';
import { coalescedRefresh, type CoalescedRefresh } from '../../../client/coalesced-refresh.js';

/** Result from server-side mention fan-out. */
interface MentionResult {
  slug: string;
  status: string;
  error?: string;
  interrupted?: boolean;
}

/** MentionResult statuses treated as delivery failures in the UI (#2830). */
const FAILED_MENTION_STATUSES = new Set([
  'error',
  'failed',
  'unauthorized',
  'timeout',
  'rate_limited',
  'suppressed',
  'ambiguous',
]);

/** Unused — replaced by flat interagentMessages array grouped inline. */

/** Maximum messages kept in the buffer. */
const MAX_BUFFER = 500;

/**
 * Message types that are never rendered as chat bubbles:
 * - `mention`: fan-out tracking copies for agent dispatch
 * - `reaction` / `reaction-notice`: hub-minted reaction history/notice rows
 *   (already excluded from web chat history, dropped here defensively too).
 */
export function isHiddenMessageType(type: string | undefined): boolean {
  return type === 'mention' || type === 'reaction' || type === 'reaction-notice';
}

/** Number of messages to fetch per history request. */
const HISTORY_PAGE_SIZE = 50;

/** The largest page the history endpoint serves (a starred-only refresh). */
const HISTORY_MAX_PAGE_SIZE = 200;

/** How many around targets a deep starred-only refresh tries before the newest window. */
const FILTER_AROUND_TRIES = 5;

/** The code of the history around jump's 404 for a message that cannot be shown. */
const MESSAGE_UNAVAILABLE_CODE = 'message_unavailable';

/** The toast of a jump to a message that is no longer available. */
export const MESSAGE_UNAVAILABLE_TOAST = 'That message is no longer available.';

/**
 * The toast of a choice card's "Jump to vN" whose replacement is not in
 * this conversation: an `--update` may post the new version elsewhere (a
 * DM version of a thread prompt), and the window fetch is scoped to this
 * conversation.
 */
export const DECISION_REPLACEMENT_ELSEWHERE_TOAST = 'The new version is in another conversation.';

/**
 * Detail of `chat-message-filter-change`: the thread asks the page to show
 * the conversation under `filter`. `messageId`, when set, is the message a
 * jump opens in full context (the page puts it in the URL fragment).
 */
export interface MessageFilterChangeDetail {
  filter: ChatMessageFilter;
  messageId?: string;
}

/** Detail of `chat-star-open`: a starred message now in another conversation. */
export interface StarOpenDetail {
  item: StarItem;
}

/** The answerability every card of a read-only thread shows. */
const READ_ONLY_ANSWERABILITY = readOnlyAnswerability();

/** One history response, as the thread reads it. */
interface HistoryWindow extends DecisionHistoryMaps {
  items?: Message[];
  messages?: Message[];
  nextCursor?: string;
  messageAttachments?: Record<string, import('./chat-message.js').AttachmentRefInfo[]>;
  messageArtifacts?: Record<string, MessageArtifactRef[]>;
  messageArtifactsUnavailable?: string[];
  messageExtensions?: Record<
    string,
    { messageId: string; replyToId?: string; editedAt?: string; deletedAt?: string }
  >;
  replyPreviews?: Record<string, ReplyPreviewInfo>;
  /** Agent sender IDs on this page whose agent record has been deleted. */
  deletedAgentIds?: string[];
  /** On the oldest page only: where the retention policy cut the history. */
  retention?: HistoryRetention;
}

/** A history page's retention marker (hub.chat_retention). */
interface HistoryRetention {
  /** RFC 3339 instant; messages before it are removed by the policy. */
  purgedBefore?: string;
}

/** Where the full conversation opens when the starred-only center is left. */
interface FilterExitTarget {
  /** The conversation the target belongs to; used only there. */
  conversationKey: string;
  messageId: string;
  highlight: boolean;
  /** Seed the composer with a reply to, reply-all to, or an edit of, the message. */
  action?: 'reply' | 'reply-all' | 'edit';
  /** Move focus to the message when it lands (a jump). */
  focus?: boolean;
}

/** Whether the user asked for reduced motion. */
function prefersReducedMotion(): boolean {
  return (
    typeof window !== 'undefined' &&
    typeof window.matchMedia === 'function' &&
    window.matchMedia('(prefers-reduced-motion: reduce)').matches
  );
}

/**
 * Focus a message a jump landed on, for keyboard and assistive users,
 * without putting every message in the tab order: the row is focusable
 * (tabindex -1) only until focus leaves it.
 */
function focusArrivedMessage(el: HTMLElement): void {
  if (!el.hasAttribute('tabindex')) {
    el.setAttribute('tabindex', '-1');
    el.addEventListener('blur', () => el.removeAttribute('tabindex'), { once: true });
  }
  el.focus({ preventScroll: true });
}

/** Delay that coalesces a burst of live messages with artifacts into one refresh. */
const ARTIFACT_REFRESH_DEBOUNCE_MS = 150;

/** The most messages one live artifact refresh asks history for. */
const ARTIFACT_REFRESH_MAX = 20;

const EMPTY_ATTACHMENTS: NonNullable<Message['attachments']> = [];
const EMPTY_ATTACHMENT_REFS: import('./chat-message.js').AttachmentRefInfo[] = [];
const EMPTY_ARTIFACT_REFS: MessageArtifactRef[] = [];
const EMPTY_KNOWN_USERS_BY_EMAIL: ReadonlyMap<string, string> = new Map();

/** Threshold in pixels from top to trigger upward scroll loading. */
const SCROLL_TOP_THRESHOLD = 100;

/** Threshold in pixels from bottom to consider "pinned to bottom". */
const SCROLL_BOTTOM_THRESHOLD = 80;

/** How far, in pixels, `el` is scrolled up from its bottom. */
function distanceFromBottom(el: HTMLElement): number {
  return el.scrollHeight - el.scrollTop - el.clientHeight;
}

/** Whether a view `distFromBottom` pixels up from the bottom counts as at the bottom. */
function isNearBottom(distFromBottom: number): boolean {
  return distFromBottom < SCROLL_BOTTOM_THRESHOLD;
}

/**
 * Whether the reader is pinned to the bottom after a scroll event. Near
 * the bottom always pins. Further up, the pin drops only when the reader
 * scrolled up or another scroll owner (the unread anchor, a jump to a
 * message, a view around an older message) is steering. A scroll event
 * that merely trails the list growing beneath a pinned reader, such as the
 * one queued by the previous pin write landing after an image box renders,
 * keeps the pin, so the resize catch-up still brings the reader down.
 */
export function pinnedAfterScroll(
  wasPinned: boolean,
  distFromBottom: number,
  movedUp: boolean,
  steered: boolean
): boolean {
  if (isNearBottom(distFromBottom)) return true;
  return wasPinned && !movedUp && !steered;
}

/** How long a restored scroll position is held against late layout shifts. */
const RESTORE_SETTLE_MS = 500;

/**
 * How far `scrollTop` may move from the value last written before the
 * restore watch treats it as a user scroll. Fractional device pixel ratios
 * can shift it by a sub-pixel amount with no scroll at all.
 */
const RESTORE_SCROLL_TOLERANCE_PX = 1;

/** Small margin kept above the unread divider when it is anchored to the top. */
const UNREAD_ANCHOR_MARGIN_PX = 16;

/**
 * How long to keep correcting the unread-divider anchor against late layout
 * shifts (images, markdown, attachments finishing their own load) before
 * giving up. Short-lived on purpose: a live SSE message arriving inside this
 * window changes the message count, not just element sizes, and is detected
 * separately so it never re-anchors — this timer only guards against the
 * anchor drifting while the *same* unread content is still settling.
 */
const UNREAD_ANCHOR_WINDOW_MS = 2000;

/**
 * Jump-to-message re-check (scrollend): pixel tolerance when deciding whether
 * a jump target is still "in view" after the scroll settles. A late layout
 * shift (image load, attachment height, late markdown) can move the target
 * out from under a smooth `scrollIntoView`, since Chromium's smooth scroll
 * targets the position computed when the scroll started.
 */
const JUMP_SCROLL_VIEW_TOLERANCE_PX = 24;

/** Jump-to-message re-check: cap on corrective re-scrolls to avoid a loop. */
const JUMP_SCROLL_MAX_RECHECKS = 2;

/**
 * How long after a press on a link in a message (its last pointer event) a
 * menu opening on that message still counts as raised on the link. Covers
 * menu opens whose event does not target the anchor (the reported iOS
 * long-press case is expected to be one; not verified on a device).
 */
const PRESS_LINK_WINDOW_MS = 1000;

/**
 * Jump-to-message re-check: how long the fallback poll (older Safari, no
 * `scrollend`) must see a stable `scrollTop` before treating the scroll as
 * settled. This is a stability *window*, not the sampling interval — see
 * `JUMP_SCROLL_SETTLE_POLL_INTERVAL_MS` for that.
 */
const JUMP_SCROLL_SETTLE_STABLE_MS = 150;

/** Jump-to-message re-check: fallback poll's sampling interval. */
const JUMP_SCROLL_SETTLE_POLL_INTERVAL_MS = 50;

/**
 * Jump-to-message re-check: how long the watch waits, with no `scroll` event
 * and no `scrollend`, before concluding there's nothing left to watch for —
 * either the scroll has genuinely gone idle after settling, or (screened by
 * the pre-scroll check in `scrollToMessageById` for the common cases, but
 * not every one — e.g. content still streaming in mid-jump) it never moved
 * at all. Restarted on every `scroll` event, so a long smooth scroll, which
 * fires `scroll` every frame, stays watched for however long it actually
 * takes. A *fixed* deadline from arm time doesn't: Chromium's smooth-scroll
 * duration grows with distance and exceeded a 1500ms fixed deadline on jumps
 * beyond ~8000px, tearing the watcher down before `scrollend` and silently
 * dropping the re-check on exactly the long jumps most exposed to the bug
 * (deep search results, permalinks) (review R4). `scrollend` normally fires
 * within a frame of the last `scroll`, well inside this window, so it
 * doesn't delay the normal settle path.
 */
const JUMP_SCROLL_IDLE_TIMEOUT_MS = 300;

/**
 * Jump-to-message re-check: hard cap on the watch's total lifetime,
 * regardless of `scroll`/`scrollend` activity. The idle timeout above is
 * what actually bounds the normal cases; this is only a backstop against a
 * scroller that never goes idle (e.g. a runaway continuous scroll), so it
 * can be generous.
 */
const JUMP_SCROLL_HARD_CAP_MS = 5000;

/**
 * Jump-to-message re-check: keys that scroll the page even when focus is
 * outside the scroll container — e.g. `document.activeElement` is `<body>`
 * after clicking a message, yet Chromium still scrolls the last-clicked
 * scroller on PageUp/PageDown. Filtered so unrelated typing (in a reply box,
 * say) doesn't cancel the watch.
 */
const JUMP_SCROLL_CANCEL_KEYS = new Set([
  'PageUp',
  'PageDown',
  'ArrowUp',
  'ArrowDown',
  'ArrowLeft',
  'ArrowRight',
  'Home',
  'End',
  ' ',
]);

/**
 * Whether `targetRect` counts as "in view" within `containerRect`, allowing
 * `JUMP_SCROLL_VIEW_TOLERANCE_PX` of slack. Full containment is sufficient
 * but not necessary: a target taller than the viewport (a long agent reply)
 * can never be fully contained, and `block: 'center'` deliberately puts its
 * top above the viewport, so it also counts as in view once it overlaps the
 * container's vertical midpoint — the point `center` alignment aims for.
 */
function isJumpTargetInView(containerRect: DOMRect, targetRect: DOMRect): boolean {
  const contained =
    targetRect.top >= containerRect.top - JUMP_SCROLL_VIEW_TOLERANCE_PX &&
    targetRect.bottom <= containerRect.bottom + JUMP_SCROLL_VIEW_TOLERANCE_PX;
  if (contained) return true;
  const mid = (containerRect.top + containerRect.bottom) / 2;
  return (
    targetRect.top <= mid + JUMP_SCROLL_VIEW_TOLERANCE_PX &&
    targetRect.bottom >= mid - JUMP_SCROLL_VIEW_TOLERANCE_PX
  );
}

/**
 * Whether scrolling `scrollEl` toward a target outside `containerRect` is
 * clamped — i.e. cannot move further in the needed direction because the
 * container is already scrolled to that end. `scrollIntoView` clamps to the
 * scrollable range: a reply-jump to a message near the bottom while already
 * pinned to the bottom, or a jump near the top while already at the top, has
 * nowhere further to go, so it produces no scroll and no `scrollend`.
 */
function isJumpScrollClamped(
  scrollEl: HTMLElement,
  containerRect: DOMRect,
  targetRect: DOMRect
): boolean {
  const targetAbove = targetRect.top < containerRect.top;
  const targetBelow = targetRect.bottom > containerRect.bottom;
  const atTop = scrollEl.scrollTop <= 0;
  const atBottom =
    scrollEl.scrollTop >=
    scrollEl.scrollHeight - scrollEl.clientHeight - JUMP_SCROLL_VIEW_TOLERANCE_PX;
  return (targetAbove && atTop) || (targetBelow && atBottom);
}

/**
 * Whether a key event comes from inside an open popup menu (its
 * `.context-menu` container): the menu's own keys, never a scroll gesture.
 */
function isInOpenMenu(e: Event): boolean {
  return e
    .composedPath()
    .some((n) => n instanceof HTMLElement && n.classList.contains('context-menu'));
}

/**
 * Whether `node` is (or is inside) an editable element — an input, textarea,
 * select, or contenteditable — for the purpose of ignoring scroll-shaped
 * keydowns (Space, arrows, ...) typed there as ordinary text input rather
 * than a scroll gesture. Checked against `composedPath()[0]`, the real
 * innermost element the event originated on, rather than `e.target`: at a
 * document-level listener, `e.target` is retargeted to the nearest
 * non-shadow ancestor, and Shoelace's `<sl-textarea>` (the composer) wraps
 * its native `<textarea>` in shadow DOM, so `e.target` there is the
 * `<sl-textarea>` host, not the editable element itself (review N3).
 */
function isEditableKeydownTarget(node: EventTarget | null): boolean {
  if (!(node instanceof Element)) return false;
  if (node.tagName === 'INPUT' || node.tagName === 'TEXTAREA' || node.tagName === 'SELECT') {
    return true;
  }
  return node instanceof HTMLElement && node.isContentEditable;
}

/** Grouping window: consecutive messages from same sender within 5 min. */
const GROUP_WINDOW_MS = 5 * 60 * 1000;

/** System/state-change message types. */
const SYSTEM_MESSAGE_TYPES = new Set(['state-change', 'system']);

interface ParsedParticipantActivity {
  action: 'added' | 'removed';
  principalKind: 'agent' | 'user';
  targetRef: string;
}

/**
 * Parses the structured recipient field emitted by Hub participant add/remove
 * system entries: "participant:<added|removed>:<agent|user>:<targetRef>".
 */
function parseParticipantActivityRecipient(recipient?: string): ParsedParticipantActivity | null {
  if (!recipient || !recipient.startsWith('participant:')) return null;
  const rest = recipient.slice('participant:'.length);
  const firstColon = rest.indexOf(':');
  if (firstColon <= 0) return null;
  const action = rest.slice(0, firstColon);
  if (action !== 'added' && action !== 'removed') return null;
  const afterAction = rest.slice(firstColon + 1);
  const secondColon = afterAction.indexOf(':');
  if (secondColon <= 0) return null;
  const principalKind = afterAction.slice(0, secondColon);
  if (principalKind !== 'agent' && principalKind !== 'user') return null;
  const targetRef = afterAction.slice(secondColon + 1);
  return { action, principalKind, targetRef };
}

/** Typing indicator expiry in ms. */
const TYPING_EXPIRY_MS = 6000;

/**
 * How long the "Seen" indicator stays on screen after the peer read the
 * message. Past this the delivery state is dropped entirely — a permanent
 * receipt on every conversation is noise, not information.
 */
const SEEN_VISIBLE_MS = 5 * 60 * 1000;

/** Epoch milliseconds and date label of a message, as the row model uses them. */
interface RowTime {
  /** The `createdAt` these were derived from. */
  iso: string;
  time: number;
  dateLabel: string;
}

/** A message sender's display name, kind, and profile avatar URL. */
interface SenderInfo {
  name: string;
  isAgent: boolean;
  avatarUrl: string;
  /** The message fields these were derived from. */
  sender: string;
  senderId: string | undefined;
  type: string;
}

/** Index into `members` by member id and by email (first occurrence wins). */
interface MemberIndex {
  byId: Map<string, number>;
  byEmail: Map<string, number>;
}

/** Resolved agent targeted by message or `@mention` agent menu actions. */
interface AgentMenuTarget {
  id: string;
  slug: string;
  displayName: string;
  projectId: string;
  canAttach: boolean;
  deleted?: boolean;
}

/**
 * Reactive properties that only drive controls around the transcript (the
 * context menu, the file preview, the composer's reply and edit bars), never
 * the message rows, so changing them must not rebuild the row model. Their
 * writers never mutate row metadata in place without also assigning
 * `messages`, which does rebuild.
 */
const ROW_INDEPENDENT_UI_KEYS: ReadonlySet<PropertyKey> = new Set([
  'contextMenuMessage',
  'contextMenuAgent',
  'contextMenuLinkHref',
  'contextMenuPosition',
  'contextMenuAsSheet',
  'filePreview',
  'composerReplyTo',
  'composerEditMessage',
]);

/** Match the store's ascending (created, UUID) order, not arrival order. */
function compareMessageOrder(a: Message, b: Message): number {
  const milliseconds = Date.parse(a.createdAt) - Date.parse(b.createdAt);
  if (Number.isFinite(milliseconds) && milliseconds !== 0) return milliseconds;
  // Go emits RFC3339 timestamps with up to nine fractional digits; Date
  // truncates to milliseconds. Preserve the remainder before breaking ties
  // by ID, and pad varying precision (.1 and .100000001) to the same width.
  const remainder = (timestamp: string): number => {
    const fraction = /\.(\d+)/.exec(timestamp)?.[1] || '';
    return Number(fraction.padEnd(9, '0').slice(3, 9));
  };
  const subMilliseconds = remainder(a.createdAt) - remainder(b.createdAt);
  if (subMilliseconds !== 0) return subMilliseconds;
  return a.id < b.id ? -1 : a.id > b.id ? 1 : 0;
}

/**
 * Return a copy of `msg` with `dispatchState` set to `dispatchState` and
 * `dispatchFailureReason`/`dispatchFailureCode` replaced by `reason`/`code`
 * (nc-delivery-unreachable PR #1895 review: build a fresh object instead of
 * mutating and `delete`-ing the stale fields, which deoptimizes the object's
 * V8 hidden class). Passing `undefined` for `reason`/`code` clears a stale
 * value rather than leaving it behind — callers that need a truthy check
 * instead of a nullish one should pre-convert falsy values to `undefined`
 * before calling.
 */
function withDispatchFailure(
  msg: Message,
  dispatchState: string,
  reason: string | undefined,
  code: string | undefined
): Message {
  const { dispatchFailureReason: _reason, dispatchFailureCode: _code, ...rest } = msg;
  return {
    ...rest,
    dispatchState,
    ...(reason != null ? { dispatchFailureReason: reason } : {}),
    ...(code != null ? { dispatchFailureCode: code } : {}),
  };
}

/** Typing send throttle in ms. */
const TYPING_SEND_THROTTLE_MS = 4000;

/** Error shown when a path-link click cannot resolve any project id. */
const PATH_LINK_NO_PROJECT_ERROR =
  'Cannot open file: could not determine which project this file belongs to';

// Re-exported for existing tests/consumers (#1148); the implementation now
// lives in utils/chat-file-links.ts so the recorder can share it.
export { parseContainerPath, buildFileApiUrl, type PathLinkTarget };

/** Detail of `peer-agent-resolved`: the agent DM peer, read for the open conversation. */
export interface PeerAgentResolvedDetail {
  conversationKey: string;
  agentId: string;
  /** The agent's name, or its slug; empty when the row carries neither. */
  name: string;
  projectId: string;
  avatar?: ResolvedAgentAvatar;
}

@customElement('scion-chat-thread')
export class ScionChatThread extends LitElement {
  /**
   * Re-renders the thread (date dividers, any inline times) when the
   * effective display zone changes (review R2-1).
   */
  readonly _zone = new DisplayZoneController(this);

  /**
   * Keeps the composer's text field from growing past the visible frame: see
   * composer-room.ts.
   */
  readonly _composerRoom = new ComposerRoomController(this, () => ({
    // The message list, or the column holding the empty / loading / error
    // state (and, on a phone, the typing indicator) in its place.
    messages:
      this.shadowRoot?.querySelector<HTMLElement>('.messages-scroll, .state-area, .state-msg') ??
      null,
    composer: this.shadowRoot?.querySelector<RoomComposer>('scion-chat-composer') ?? null,
  }));

  /**
   * Keeps a list pinned to the bottom there when it gets shorter (the
   * keyboard opening): see pin-on-resize.ts. Not while the open-time unread
   * anchor holds the scroll position.
   */
  readonly _pinOnResize = new PinOnResizeController(
    this,
    () => this.shadowRoot?.querySelector<HTMLElement>('.messages-scroll') ?? null,
    () => this.pinnedToBottom && !this._unreadAnchorActive
  );

  // DEPRECATED(wave-1): agentId-based mode — remove after v2 is stable and flag is permanently ON.
  @property()
  agentId = '';

  // DEPRECATED(wave-1): agentId-based mode — remove after v2 is stable and flag is permanently ON.
  @property()
  agentName = '';

  @property({ type: Boolean })
  canSend = false;

  /** Agents available for @-mention in the composer. */
  @property({ type: Array })
  agents: Agent[] = [];

  // ---- Wave-2 v2 properties ----

  /**
   * Conversation key for v2 mode (topic UUID or DM key).
   * When set, the component uses v2 conversation endpoints and SSE.
   */
  @property()
  conversationKey = '';

  /**
   * The center message filter: 'starred' shows only the signed-in user's
   * starred messages of the conversation (the starred-only center), '' the
   * whole history. The page sets it from the URL (`?messages=starred`). A
   * change reloads the conversation as a switch would, so a request made
   * under one filter never lands under the other.
   */
  @property({ attribute: false })
  messageFilter: ChatMessageFilter = '';

  /** The project ID this conversation belongs to (for v2 mode). */
  @property()
  projectId = '';

  /** Project display name for composer attachment visibility wording (v2 mode). */
  @property()
  projectName = '';

  /** Thread name for display (v2 mode). */
  @property()
  threadName = '';

  /** Default agent slug for this thread (v2 mode). */
  @property()
  defaultAgent = '';

  /** Whether this conversation is currently archived (hub.conversation_lifecycle). */
  @property({ type: Boolean })
  archived = false;

  /** Whether an unarchive request from the archived banner is in flight. */
  @property({ type: Boolean })
  unarchiving = false;

  /** Whether this is a DM conversation (v2 mode). */
  @property({ type: Boolean })
  isDM = false;

  /** Current user ID for own-message detection (v2 mode). */
  @property()
  currentUserId = '';

  /** DM peer name (v2 mode). */
  @property()
  peerName = '';

  /** Members available for @-mention in v2 mode. */
  @property({ type: Array })
  members: Array<{
    id: string;
    name: string;
    email: string;
    avatarUrl?: string;
    kind: 'user' | 'agent';
    slug?: string;
  }> = [];

  /**
   * Agent members with the richer per-agent fields (`canAttach`, `projectId`)
   * the members sidebar (chat-members.ts) already receives as `.agents`.
   * The context menu's "Open terminal" / "Open in graph" items key off this
   * list rather than `members` because they act on the message's author
   * agent, which may not be the thread's default agent or DM peer — the
   * only agents `getAgentProjectId`/`renderAgentToolbarButtons` in
   * pages/chat.ts otherwise resolve.
   */
  @property({ type: Array })
  agentMembers: ChatAgentMember[] = [];

  /**
   * Optional filtered agent candidates for composer `@` mention autocomplete.
   * Kept separate from `agents`/`members` so thread rendering, deleted-sender
   * checks, and thread-default selection still see the full project roster.
   */
  @property({ attribute: false })
  mentionAgents: Agent[] | undefined = undefined;

  /** Optional filtered member candidates for composer `@` mention autocomplete. */
  @property({ attribute: false })
  mentionMembers:
    | Array<{
        id: string;
        name: string;
        email: string;
        avatarUrl?: string;
        kind: 'user' | 'agent';
        slug?: string;
      }>
    | undefined = undefined;

  /**
   * Whether v2 mode is active. Derived from conversationKey presence.
   * Tolerates a null key (a binding can set one at runtime); it is read on
   * disconnect, before willUpdate has coerced the key.
   */
  private get isV2(): boolean {
    return (this.conversationKey?.length ?? 0) > 0;
  }

  /** Whether the starred-only center is shown. */
  private get filtered(): boolean {
    return this.isV2 && this.messageFilter === 'starred';
  }

  /** Whether starred messages are offered in this conversation. */
  private get starsActive(): boolean {
    return this.isV2 && conversationSupportsStars(this.conversationKey);
  }

  /**
   * Scroll position to restore when this conversation first loads, carried
   * over from a previous chat page instance (see chat-scroll-anchor.ts).
   * Ignored unless it names this conversation, and used at most once.
   */
  @property({ attribute: false })
  restoreScrollAnchor: ChatScrollAnchor | null = null;

  /** The restore anchor already applied, so a re-load does not reuse it. */
  private _usedRestoreAnchor: ChatScrollAnchor | null = null;

  /**
   * Bumped by each explicit jump, so a restore or an earlier jump still in
   * flight stands down, and the initial load leaves the view to the jump.
   */
  private _jumpSeq = 0;

  /** `_jumpSeq` when the current conversation was opened. */
  private _jumpSeqAtOpen = 0;

  /** The initial load left the view to a jump that has not landed yet. */
  private _openScrollDeferred = false;

  /** `_jumpSeq` of the last jump that reached its target. */
  private _landedJumpSeq = 0;

  /** Latest scroll position, kept current from scroll events. */
  private _scrollAnchor: ChatScrollAnchor | null = null;

  /** Pending rAF that refreshes `_scrollAnchor` after a scroll. */
  private _scrollAnchorRaf: number | null = null;

  /** Tears down the short watch that keeps a restored position in place. */
  private _restoreSettleCleanup: (() => void) | null = null;

  @state() private messages: Message[] = [];
  @state() private messageMap = new Map<string, Message>();
  @state() private loading = false;
  @state() private error: string | null = null;
  @state() private sending = false;
  @state() private sendError: string | null = null;
  /**
   * Whether the caller may post in this thread: the history's `canPost`
   * (project.chat_post on the thread's project), or false after a send
   * refused with chat_post_denied. When false the composer gives way to a
   * read-only notice. DMs never set it.
   */
  @state() private canPost = true;
  /** Whether the caller may add/remove reactions in this thread (`_capabilities.actions` includes `'react'`). */
  @state() private canReact = true;
  /** Why the caller may not post (`canPost` false), from the hub; '' if unknown. */
  @state() private postDeniedReason: ChatPostDeniedReason = '';
  /** Canonical conversation UUID learned from loaded messages (used for reaction write routes). */
  private canonicalConversationId = '';
  /** Thread-level reactions store holding stable per-message `MessageReactions` references. */
  private readonly reactionsStore = new ChatReactionsStore();
  /**
   * Whether the viewer can answer each choice asker's decisions, by agent
   * id (design §4.5): one agent read per asker per thread load, two when
   * the first comes back unknown.
   */
  @state() private askerAnswerability = new Map<string, AskerAnswerability>();
  /** Askers looked up (or being looked up) for this thread load. */
  private _askerLookups = new Set<string>();

  /**
   * Asker reads that came back unknown (a network error or an unexpected
   * status) this thread load. One such asker is read once more, on the
   * next update of the messages; after that its unknown stays (the card
   * stays answerable and the hub's 403 decides), so a read that keeps
   * failing is not repeated on every update.
   */
  private _askerUnknownReads = new Set<string>();
  /** Bumped per thread load: a lookup for an earlier load is dropped. */
  private _askerLookupGen = 0;
  /**
   * Conversation whose wake-and-send is in flight, or ''. Its composer is
   * blocked meanwhile (up to the hub's wake budget), so text typed during
   * the wait cannot be overwritten when a failed wake restores the draft.
   */
  @state() private wakingConversationKey = '';
  /** Conversations with a v2 send in flight (see handleChatSendV2). */
  private _sendingConversations = new Set<string>();
  /** Delay between wake-send confirmation retries; tests shorten it. */
  private wakeRetryDelayMs = WAKE_RETRY_DELAY_MS;
  /** Overrides wakeConfirmBudgetMs(recipients) when set; tests shorten it. */
  private wakeConfirmBudgetOverrideMs: number | null = null;
  @state() private pinnedToBottom = true;
  /** Whether the user expanded a one-line send error to its full text. */
  @state() private sendErrorExpanded = false;
  /** Whether the one-line send error (phone or tablet) cuts its text. */
  @state() private sendErrorTruncated = false;
  @state() private loadingOlder = false;
  @state() private hasOlderMessages = true;

  /**
   * The retention cutoff of the oldest history page (its
   * `retention.purgedBefore`), or null. Rendered as a divider at the top of
   * the thread once no older page remains.
   */
  @state() private retentionPurgedBefore: string | null = null;
  @state() private loaded = false;

  private messageRowsVersion = 0;

  override willUpdate(changedProperties: Map<string, unknown>): void {
    // The key is typed as a string, but a binding or a removed attribute
    // can set null at runtime: render and the readers below see ''.
    if ((this.conversationKey as string | null | undefined) == null) this.conversationKey = '';
    // A new (or cleared) send error starts collapsed.
    if (changedProperties.has('sendError')) {
      this.sendErrorExpanded = false;
      this.sendErrorTruncated = false;
    }
    // These updates affect controls around the transcript, not its rows.
    // Invalidate for every other property (including future ones), and for
    // explicit requestUpdate() calls such as read-receipt expiry. Metadata
    // maps are mutated in place alongside messages, so do not cache by map identity.
    if (
      changedProperties.size === 0 ||
      [...changedProperties.keys()].some(
        (key) =>
          key !== 'typingUsers' &&
          key !== 'agents' &&
          key !== 'pinnedToBottom' &&
          key !== 'sendErrorExpanded' &&
          key !== 'sendErrorTruncated' &&
          !ROW_INDEPENDENT_UI_KEYS.has(key)
      )
    ) {
      this.messageRowsVersion++;
    }
    // Sender names and kinds come from `members`: drop what was resolved
    // against the previous list (the row rebuild above re-resolves them).
    if (changedProperties.has('members')) {
      this._memberIndex = null;
      this._senderCache = new WeakMap();
    }
    if (changedProperties.has('agentMembers')) {
      this._agentAvatarIndex = null;
    }
    // Memoize the human email -> mention-slug map on its contents so agent-only
    // roster snapshots without handle collisions keep the same Map identity and
    // do not re-render every bubble's markdown.
    if (
      changedProperties.has('members') ||
      changedProperties.has('agentMembers') ||
      changedProperties.has('currentUserId')
    ) {
      const next = buildKnownUsersByEmail(this.members, this.currentUserId, this.agentMembers);
      const nextKey = knownUsersByEmailKey(next);
      if (nextKey !== this._knownUsersByEmailKey) {
        this._knownUsersByEmail = next.size === 0 ? EMPTY_KNOWN_USERS_BY_EMAIL : next;
        this._knownUsersByEmailKey = nextKey;
      }
    }
    if (
      changedProperties.has('members') ||
      changedProperties.has('agentMembers') ||
      changedProperties.has('currentUserId')
    ) {
      const nextSlugs = buildKnownMentionSlugs(this.members, this.agentMembers, this.currentUserId);
      const nextSlugsKey = knownMentionSlugsKey(nextSlugs);
      if (nextSlugsKey !== this._knownMentionSlugsKey) {
        this._knownMentionSlugs = nextSlugs.size === 0 ? EMPTY_KNOWN_MENTION_SLUGS : nextSlugs;
        this._knownMentionSlugsKey = nextSlugsKey;
      }
    }
  }

  /**
   * Per-message values the row model needs, derived once per message rather
   * than on every rebuild (webperf C9a). Keyed by the Message object: an edit
   * mutates the body in place but never `createdAt` or the sender, and a
   * replaced object simply derives again.
   */
  private _rowTimeCache = new WeakMap<Message, RowTime>();
  /** The display zone `_rowTimeCache`'s date labels were formatted in. */
  private _rowTimeZone = '';
  /** Sender name and kind per message, resolved against `members`. */
  private _senderCache = new WeakMap<Message, SenderInfo>();
  /** `members` indexed by id and by email; null until first needed. */
  private _memberIndex: MemberIndex | null = null;
  /** Cached agent avatars indexed by id and lowercase slug; null until first needed. */
  private _agentAvatarIndex: {
    byId: Map<string, ResolvedAgentAvatar>;
    bySlug: Map<string, ResolvedAgentAvatar>;
  } | null = null;
  /** Memoized lowercase-email -> canonical-mention-slug map passed to bubbles. */
  private _knownUsersByEmail: ReadonlyMap<string, string> = EMPTY_KNOWN_USERS_BY_EMAIL;
  private _knownUsersByEmailKey = '';
  /** Memoized lowercased known-mention-slug set passed to bubbles for code-span mention gating. */
  private _knownMentionSlugs: ReadonlySet<string> = EMPTY_KNOWN_MENTION_SLUGS;
  private _knownMentionSlugsKey = '';
  /** Mention results keyed by message ID (for "also notified" footer per message). */
  @state() private mentionResultsByMessageId = new Map<string, MentionResult[]>();
  @state() private interruptDowngradedIds = new Set<string>();

  /**
   * Raw inter-agent messages to render as inline markers in agent DMs.
   * Invariant: kept in compareMessageOrder order. Every writer sorts (or
   * clears) it, and renderMessages() relies on that and does not re-sort.
   */
  @state() private interagentMessages: Message[] = [];

  /** Global expand/collapse state for all inter-agent markers. */
  @state() private interagentExpandAll = false;

  /** Whether inter-agent markers are visible (eye toggle). */
  @state() private interagentVisible = true;

  /** W7: Attachment refs keyed by message ID (from history endpoint + send response). */
  private v2AttachmentMap = new Map<string, import('./chat-message.js').AttachmentRefInfo[]>();

  /**
   * Artifact refs keyed by message ID, resolved by the hub for this viewer
   * (history `messageArtifacts`, send response `artifacts`;
   * ptone/scion#3224). Not @state(): writers call requestUpdate().
   */
  private v2ArtifactMap = new Map<string, MessageArtifactRef[]>();
  /**
   * Messages whose artifact refs the hub could not load (history
   * `messageArtifactsUnavailable`, ptone/scion#4295). They show no chips and
   * the thread shows a notice; this is not the same as having no refs, so a
   * later history page that loads them clears the entry.
   */
  private _artifactRefsUnavailable = new Set<string>();
  /** Live messages whose artifact chips wait for a refresh (scheduleArtifactRefresh). */
  private _artifactRefreshIds = new Set<string>();
  private _artifactRefreshTimer: ReturnType<typeof setTimeout> | null = null;
  /** Live messages merged since the oldest queued one, itself included. */
  private _artifactRefreshWindow = 0;

  // ---- Phase-3 state ----

  /** Current user's last-read message ID (for unread divider). */
  @state() private lastReadMessageId = '';

  /** Whether the "New messages" divider is currently visible. */
  @state() private showUnreadDivider = false;

  /** Reply-to context for the composer. */
  @state() private composerReplyTo: {
    messageId: string;
    senderName: string;
    content: string;
    sender?: string;
    senderId?: string;
  } | null = null;

  /** Message IDs for which an unreachable-agent send-time toast was already shown. */
  private _toastedFailedIds = new Set<string>();

  /** Edit mode context for the composer. */
  @state() private composerEditMessage: {
    messageId: string;
    content: string;
  } | null = null;

  // ---- Phase-5: Context menu state ----

  /** The message targeted by the right-click context menu. */
  @state() private contextMenuMessage: Message | null = null;

  /** The mentioned agent targeted by a right-click / long-press / keyboard menu. */
  @state() private contextMenuAgent: {
    target: AgentMenuTarget;
    messageId: string;
  } | null = null;

  /** Touch long-press tracker for highlighted `@agent` mentions. */
  private readonly _mentionLongPress = new LongPressController(this);

  /** Position of the right-click context menu. */
  @state() private contextMenuPosition: { x: number; y: number } = { x: 0, y: 0 };

  /** The open message menu is the mobile bottom sheet, not the popup. */
  @state() private contextMenuAsSheet = false;

  /** The address of the HTML link the open menu was raised on, if any. */
  @state() private contextMenuLinkHref: string | null = null;

  /** The link under the last press inside a message, and when that press last moved. */
  private _pressLink: { messageId: string; href: string; at: number } | null = null;

  /** The message a popup menu follows, and its last viewport top. */
  private _menuAnchor: { messageId: string; top: number | null } | null = null;

  /** The user scrolled since the popup menu opened (it then closes). */
  private _menuUserScrolled = false;

  /** Keyboard focus around the popup message menu. */
  private readonly _menuFocus = new MenuFocus();

  // ---- Starred messages ----

  /** Star state of this conversation's loaded messages (in memory only). */
  private readonly stars = ((): ChatStarsController => {
    const c = new ChatStarsController();
    c.addEventListener('change', () => this.requestUpdate());
    return c;
  })();

  /** Coalesces the star-state fetch of one loaded page. */
  private _starLoadTimer: ReturnType<typeof setTimeout> | null = null;

  /** Text of the polite live region announcing a star change. */
  @state() private starAnnouncement = '';

  /** Where the full conversation opens once the page clears the filter. */
  private _filterExitTarget: FilterExitTarget | null = null;

  /** A starred-only refresh is running / is owed once more afterwards. */
  private _filterRefreshing = false;
  private _filterRefreshAgain = false;

  /** An SSE star invalidation: refetch the state of loaded messages. */
  private _starsUpdatedHandler = (): void => {
    if (!this.starsActive) return;
    this._starCenterReconciler.noteRefetched();
    void this.stars.invalidate();
    // The starred-only center lists the collection itself: refetch it.
    if (this.filtered && this.loaded) void this.refreshFilteredWindow();
  };

  /**
   * The starred-only center is a visible collection: it reconciles at most
   * once a minute while shown and the page is visible, and on returning to
   * the page, in case an invalidation was missed.
   */
  private readonly _starCenterReconciler = new VisibleReconciler(() => this._starsUpdatedHandler());

  /**
   * The full conversation is not a collection surface (no polling), but
   * returning to the page refetches the loaded messages' star state.
   */
  private readonly _starReturnReconciler = new VisibleReconciler(() => {
    if (this.starsActive && !this.filtered) void this.stars.invalidate();
  }, null);

  /** Run the reconciler that fits the current view, and stop the other. */
  private syncStarReconcilers(): void {
    const active = this.isConnected && this.starsActive;
    if (active && this.filtered) this._starCenterReconciler.start();
    else this._starCenterReconciler.stop();
    if (active && !this.filtered) this._starReturnReconciler.start();
    else this._starReturnReconciler.stop();
  }

  // ---- Path-link file preview state (#1148) ----

  /**
   * Current path preview target, or null when closed. Loading/error/download
   * state lives inside the reusable `<scion-chat-file-preview>`; this
   * component only owns which path is currently being previewed.
   */
  @state() private filePreview: PreviewTarget | null = null;

  /** Message extensions keyed by message ID. */
  private v2MessageExtMap = new Map<
    string,
    { replyToId?: string; editedAt?: string; deletedAt?: string }
  >();

  /** Reply previews keyed by reply-to message ID. */
  private v2ReplyPreviewMap = new Map<string, ReplyPreviewInfo>();
  /** Agent sender IDs reported as deleted by hub history responses. */
  private v2DeletedAgentIds = new Set<string>();

  /** Bound listener for v2 SSE message-edited events. */
  private _v2EditHandler = this.handleV2MessageEdited.bind(this);

  /** Bound listener for v2 SSE message-deleted events. */
  private _v2DeleteHandler = this.handleV2MessageDeleted.bind(this);

  /** Bound listener for v2 SSE message-reactions events. */
  private _v2ReactionsHandler = this.handleV2MessageReactions.bind(this);

  /** Unsubscribe callback for `chat.decision.updated` (via `subscribeMessageActionUpdated`). */
  private _unsubscribeDecisionUpdated: (() => void) | null = null;

  private eventSource: EventSource | null = null;
  private nextCursor: string | null = null;
  private viewingAroundMessage = false;
  private lastKnownTimestamp: string | null = null;
  private hadError = false;
  private fetchId = 0;

  // ---- Unread-divider open-to-top scroll anchor ----

  /** True while the open-time anchor to the unread divider is still in effect. */
  private _unreadAnchorActive = false;

  /** True from `scrollToUnreadDivider` until its deferred first anchor write.
   *  A 'scroll' event dispatched in that gap was queued by an earlier write
   *  (the bottom pin while the history rendered), not by the user reacting to
   *  the anchor, so it must not cancel the anchor before it is applied. */
  private _unreadAnchorPending = false;

  /** Message count captured when the anchor was applied, to tell a late layout
   *  shift of existing content (re-apply) apart from a new message arriving
   *  (stop — never re-anchor on live activity). */
  private _unreadAnchorMessageCount = 0;

  /** True for the duration of our own programmatic scrollTop write, so the
   *  resulting 'scroll' event is not mistaken for the user scrolling away. */
  private _applyingUnreadAnchor = false;

  /** Handle of the pending rAF that will clear `_applyingUnreadAnchor`. Kept
   *  so a second `applyUnreadAnchor` call within the same short window can
   *  cancel the earlier one before scheduling its own — otherwise the
   *  earlier rAF (e.g. from a ResizeObserver notification a frame apart from
   *  a second one) could clear the guard while the later write's own
   *  'scroll' event is still pending, and that event would then be
   *  misread as a user scroll. */
  private _applyingUnreadAnchorRaf: number | null = null;

  /** The value `applyUnreadAnchor` last wrote to `scrollTop` (read back after
   *  the browser clamps it), so a genuine user scroll landing in the same
   *  frame as that write — before the guard above clears on the next rAF —
   *  is still recognized as manual instead of being swallowed by the guard. */
  private _unreadAnchorWrittenScrollTop = 0;

  /** Watches `.messages-list` for late layout shifts while the anchor is active. */
  private _unreadAnchorResizeObserver: ResizeObserver | null = null;

  /** Bounds how long the short-lived resize watch stays attached. */
  private _unreadAnchorTimer: ReturnType<typeof setTimeout> | null = null;

  /** Handle of the deferred rAF, scheduled by `scrollToUnreadDivider`, that
   *  applies the initial anchor after `updateComplete`. Canceled on
   *  deactivation so a thread left before that first frame lands can't have
   *  it fire against a superseded or torn-down anchor. */
  private _unreadAnchorInitialRaf: number | null = null;

  /**
   * Cleanup for the in-flight jump-to-message scrollend re-check, if any.
   * Set by `watchJumpScrollSettle()`; calling it tears down whatever
   * listener/timer is pending and is idempotent.
   */
  private _jumpScrollCleanup: (() => void) | null = null;

  /**
   * Watches `.messages-list` for as long as the thread is open, so content
   * that grows after render (an image finishing loading, a code preview)
   * does not leave a reader who was at the bottom stranded above the newest
   * message.
   */
  private _bottomPinObserver: ResizeObserver | null = null;
  private _bottomPinTarget: Element | null = null;

  /**
   * The scroller and the furthest-down offset seen since the reader was last
   * at the very bottom, to tell whether they have moved up since. Kept as a
   * high-water mark rather than the previous event's offset, so a slow drag
   * of under a pixel per frame still adds up.
   */
  private _lastScrollEl: Element | null = null;
  private _lastScrollTop = 0;

  /** Bound listener for v2 SSE chat-message events via stateManager. */
  private _v2MessageHandler = this.handleV2ChatMessage.bind(this);
  private _v2SendProgressHandler = this.handleV2SendProgress.bind(this);

  /** True once an SSE connection has been observed while this thread listens. */
  private _sawSseConnect = false;

  /**
   * The hub keeps no event history, so anything sent while the stream was down
   * was never delivered; a reconnection refetches the latest page to fill the
   * gap. mergeMessages dedupes, so overlap with what is already shown is safe.
   */
  private _sseReconnectHandler = (): void => {
    if (!this._sawSseConnect) {
      this._sawSseConnect = true;
      return;
    }
    // Star invalidations sent while the stream was down were lost.
    this._starsUpdatedHandler();
    // The starred-only center never appends live messages; the star
    // refetch above is its catch-up.
    if (this.filtered) return;
    if (!this.loaded || this.viewingAroundMessage) return;
    void this.fetchHistoryV2().catch((err) => {
      console.warn('[chat-thread] catch-up fetch after reconnect failed:', err);
    });
  };

  /** Bound listener for v2 SSE typing events via stateManager. */
  private _v2TypingHandler = this.handleV2TypingEvent.bind(this);

  /** Bound listener for v2 SSE read-state events (DM "seen" receipts). */
  private _v2ReadStateHandler = this.handleV2ReadStateEvent.bind(this);

  /** Bound listener for SSE agents-updated events (picks up live agent deletions). */
  private _v2AgentsUpdatedHandler = (): void => {
    const deleted =
      typeof stateManager.getDeletedAgentIds === 'function'
        ? stateManager.getDeletedAgentIds()
        : null;
    if (!deleted || deleted.size === 0) return;
    let changed = false;
    for (const id of deleted) {
      if (!this.v2DeletedAgentIds.has(id)) {
        this.v2DeletedAgentIds.add(id);
        changed = true;
      }
    }
    if (changed) this.requestUpdate();
  };

  // ---- DM read receipt ("seen") state ----

  /** The peer's read watermark in this DM: the last message they have read. */
  @state() private peerReadMessageId = '';

  /** When the peer's watermark last advanced, epoch ms. 0 = unknown. */
  @state() private peerReadAt = 0;

  /** Fires when the "Seen" indicator ages out, to drop it from the render. */
  private _seenExpiryTimer: ReturnType<typeof setTimeout> | null = null;

  /** Last message ID POSTed to /read — suppresses redundant watermark writes. */
  private _lastAdvancedMessageId = '';

  /**
   * Set when this conversation was just marked unread (from the rail, the
   * members sidebar, or another of the user's own tabs) while it is open
   * here. Blocks maybeAdvanceReadWatermark so viewing the still-open
   * conversation does not immediately re-mark it read — Slack-like
   * behaviour. Cleared by a conversation switch (navigate away and back) or
   * by sending a message here.
   */
  private _autoAdvanceSuppressed = false;

  // ---- Typing indicator state ----

  /** Map of userId -> { displayName, timer } for active typing indicators. */
  @state() private typingUsers = new Map<
    string,
    { displayName: string; timer: ReturnType<typeof setTimeout> }
  >();

  /** Last time we sent a typing event (for client-side throttle). */
  private _lastTypingSent = 0;

  /**
   * This conversation's single-agent read of the DM peer, in flight or done
   * (see {@link resolvePeerAgentProject}). Kept for one conversation: a read
   * for another conversation key is not used.
   */
  private _peerAgentProject: {
    conversationKey: string;
    projectId: string;
    /** The peer's name (or slug) from the read, for reporting it again. */
    name: string;
    /** Whether the read has answered; until then it reports on its own. */
    done: boolean;
  } | null = null;

  /** Current user ID, cached from the stateManager scope once it exists. */
  private _currentUserId = '';

  /** Timer for the initial-load watermark advance (500ms or 2000ms). */
  private _initialWatermarkTimer: ReturnType<typeof setTimeout> | null = null;

  /** Read tracking: debounce timer for advancing watermark. */
  private _readDebounceTimer: ReturnType<typeof setTimeout> | null = null;

  /** Read tracking: whether the tab is focused. */
  private _tabFocused = true;

  /**
   * Cross-project: maps foreign project IDs to resolved slugs.
   * Populated in the `updated()` lifecycle when `messages` changes.
   * Reactive so that resolved slugs trigger a re-render automatically.
   */
  @state() private _projectSlugCache = new Map<string, string>();

  /** Set of project IDs currently being resolved to avoid duplicate fetches. */
  private _projectSlugPending = new Set<string>();

  /** Backfill single-flight guard: a backfill request is currently running. */
  private _backfillInFlight = false;

  /** Backfill single-flight guard: another backfill was requested while one was running. */
  private _backfillPending = false;

  /**
   * Backfills asked for by lightweight message events (no full payload).
   * The first of a burst backfills at once; the rest collapse into one
   * trailing backfill, capped so a steady stream cannot postpone it. In
   * front of backfillV2's single-flight, a burst of N events costs at most
   * two history requests per window.
   */
  private _eventBackfill: CoalescedRefresh = coalescedRefresh(() => this.backfillV2(), {
    waitMs: 300,
    maxWaitMs: 1500,
    leading: true,
  });

  /** Idempotency keys of currently in-flight optimistic messages. */
  private _pendingIdempotencyKeys = new Set<string>();

  /** Focus/blur handlers for read tracking. */
  private _focusHandler = () => {
    this._tabFocused = true;
    this.maybeAdvanceReadWatermark();
  };
  private _blurHandler = () => {
    this._tabFocused = false;
  };

  /**
   * Look up a resolved project slug from the cache. Called during render —
   * no async work happens here. Resolution is handled in `updated()`.
   */
  private resolveProjectSlug(projectId: string): string {
    if (!projectId || projectId === this.projectId) return '';
    return this._projectSlugCache.get(projectId) ?? '';
  }

  /**
   * Scan messages for foreign senderProjectId values and resolve any that
   * are not yet cached. Called from the `updated()` lifecycle so that
   * async fetches never run during render.
   */
  private resolveUnknownProjectSlugs(): void {
    const toResolve = new Set<string>();
    for (const msg of this.messages) {
      const pid = msg.senderProjectId;
      if (
        pid &&
        pid !== this.projectId &&
        !this._projectSlugCache.has(pid) &&
        !this._projectSlugPending.has(pid)
      ) {
        toResolve.add(pid);
      }
    }

    for (const projectId of toResolve) {
      this._projectSlugPending.add(projectId);
      void apiFetch(`/api/v1/projects/${encodeURIComponent(projectId)}`)
        .then(async (res) => {
          const updated = new Map(this._projectSlugCache);
          if (res.ok) {
            const data = (await res.json()) as { slug?: string; name?: string };
            updated.set(projectId, data.slug || data.name || projectId.slice(0, 8));
          } else {
            updated.set(projectId, projectId.slice(0, 8));
          }
          this._projectSlugPending.delete(projectId);
          this._projectSlugCache = updated;
        })
        .catch(() => {
          const updated = new Map(this._projectSlugCache);
          updated.set(projectId, projectId.slice(0, 8));
          this._projectSlugPending.delete(projectId);
          this._projectSlugCache = updated;
        });
    }
  }

  static override styles = [
    chatDateDividerStyles,
    css`
      :host {
        display: flex;
        flex-direction: column;
        height: 100%;
        min-height: 300px;
      }

      /* Visually hidden, announced: star changes (polite). */
      .star-live-region {
        position: absolute;
        width: 1px;
        height: 1px;
        margin: -1px;
        padding: 0;
        overflow: hidden;
        clip: rect(0 0 0 0);
        white-space: nowrap;
        border: 0;
      }

      .thread-container {
        display: flex;
        flex-direction: column;
        flex: 1;
        overflow: hidden;
      }

      /* Streaming indicator */
      .stream-bar {
        display: flex;
        align-items: center;
        justify-content: space-between;
        padding: 0.25rem 1rem;
        font-size: var(--chat-fs-base);
        color: var(--scion-text-muted, #64748b);
        border-bottom: 1px solid var(--scion-border, #e2e8f0);
        background: var(--scion-surface, #ffffff);
      }

      .stream-indicator {
        display: inline-flex;
        align-items: center;
        gap: 0.375rem;
      }

      /* Message scroll area */
      .messages-scroll {
        /* Positioned so descendants' offsetTop (used to anchor the unread
         * divider to the top of the viewport on open) is measured relative to
         * this container instead of bubbling up to an ancestor outside it. */
        position: relative;
        flex: 1;
        overflow-y: auto;
        overflow-x: hidden;
        overscroll-behavior: contain;
        /* Set by the chat page's mobile panels; see chat.ts. Code blocks
         * and tables are scrollers of their own, so they still pan sideways. */
        touch-action: var(--chat-touch-action, auto);
        /* In a tight keyboard frame inside the chat shell (it publishes
         * --scion-chat-tight) the padding goes, so the list can give up all
         * its room to the composer rather than keeping a 1rem minimum. */
        padding: calc(0.5rem * (1 - var(--scion-chat-tight, 0))) 0;
        display: flex;
        flex-direction: column;
      }

      .messages-list {
        display: flex;
        flex-direction: column;
        gap: 0;
        /*
       * flex: 0 0 auto is load-bearing. As a flex item of .messages-scroll the
       * list would otherwise shrink to the scroll container's height (the
       * explicit min-height replaces the automatic minimum), and because the
       * content is bottom-anchored with justify-content: flex-end the overflow
       * lands past the block-START edge — which is unreachable, so the thread
       * cannot be scrolled at all. Keeping the list at its content height makes
       * the overflow land at the bottom, where the scrollbar can reach it.
       */
        flex: 0 0 auto;
        min-height: 100%;
        justify-content: flex-end;
      }

      /* Loading older messages */
      .loading-older {
        display: flex;
        justify-content: center;
        padding: 0.5rem;
      }

      /* Jump to latest pill */
      .jump-to-latest {
        position: sticky;
        bottom: 0.5rem;
        align-self: center;
        z-index: 10;
      }

      .jump-btn {
        display: inline-flex;
        align-items: center;
        gap: 0.375rem;
        padding: 0.375rem 0.75rem;
        background: var(--scion-primary, #3b82f6);
        color: var(--scion-primary-text, #ffffff);
        border: none;
        border-radius: var(--scion-radius-full);
        font-size: var(--chat-fs-base);
        font-weight: 500;
        cursor: pointer;
        box-shadow: 0 2px 8px rgba(0, 0, 0, 0.15);
        transition: background 0.15s;
      }

      .jump-btn:hover {
        background: var(--scion-primary-600, #2563eb);
      }

      .jump-btn sl-icon {
        font-size: var(--chat-fs-lg);
      }

      /* Unread divider */
      .unread-divider {
        display: flex;
        align-items: center;
        gap: 0.75rem;
        padding: 0.5rem 1rem;
      }

      .unread-divider::before,
      .unread-divider::after {
        content: '';
        flex: 1;
        height: 1px;
        background: var(--scion-primary, #3b82f6);
      }

      .unread-label {
        font-size: var(--chat-fs-sm);
        font-weight: 600;
        color: var(--scion-primary, #3b82f6);
        white-space: nowrap;
      }

      /* Permalink highlight animation */
      .permalink-highlight {
        animation: permalink-fade 2s ease-out;
      }

      @keyframes permalink-fade {
        0% {
          background-color: color-mix(in srgb, var(--scion-primary, #3b82f6) 20%, transparent);
        }
        100% {
          background-color: transparent;
        }
      }

      /* Reduced motion: the same mark, held without the fade. */
      @media (prefers-reduced-motion: reduce) {
        .permalink-highlight {
          animation: none;
          background-color: color-mix(in srgb, var(--scion-primary, #3b82f6) 20%, transparent);
        }
      }

      /* A message focused on arrival from a jump. */
      scion-chat-message:focus {
        outline: none;
      }

      scion-chat-message:focus-visible {
        outline: 2px solid var(--scion-primary, #3b82f6);
        outline-offset: -2px;
      }

      /* Empty / Loading / Error states */
      .state-msg {
        display: flex;
        flex-direction: column;
        align-items: center;
        padding: 3rem 2rem;
        color: var(--scion-text-muted, #64748b);
        gap: 0.75rem;
        flex: 1;
        /* Give way to the composer: in a short frame (a landscape phone) a
           tall draft would otherwise push the composer and Send below the
           frame, since the empty state has no list to shrink. */
        min-height: 0;
        overflow-y: auto;
        justify-content: safe center;
      }

      @media (max-height: 480px) {
        .state-msg {
          padding: 1rem 2rem;
        }
      }

      .state-msg sl-spinner {
        font-size: var(--chat-fs-5xl);
      }

      .state-msg sl-icon {
        font-size: var(--chat-fs-6xl);
        opacity: 0.4;
      }

      /* Send error toast */
      .artifact-refs-notice {
        display: flex;
        align-items: center;
        gap: 0.375rem;
        padding: 0.25rem 1rem;
        font-size: var(--chat-fs-base);
        color: var(--scion-text-muted, #64748b);
        border-top: 1px solid var(--scion-border, #e2e8f0);
      }

      /* In place of the composer in a thread the caller may read but not
         post in. */
      .read-only-notice {
        flex-shrink: 0;
        padding: 0.75rem 1rem;
        font-size: var(--chat-fs-base);
        color: var(--scion-text-muted, #64748b);
        border-top: 1px solid var(--scion-border, #e2e8f0);
        text-align: center;
      }

      /* The starred-only center's filter banner, in place of the composer. */
      .star-filter-banner {
        flex-shrink: 0;
        display: flex;
        align-items: center;
        gap: 0.75rem;
        padding: 0.625rem 1rem calc(0.625rem + env(safe-area-inset-bottom, 0px));
        font-size: var(--chat-fs-base);
        border-top: 1px solid var(--scion-border, #e2e8f0);
        background: var(--scion-bg, #f8fafc);
      }

      .star-filter-banner > sl-icon {
        flex-shrink: 0;
        color: var(--sl-color-warning-500, #f59e0b);
      }

      .star-filter-text {
        flex: 1;
        min-width: 0;
        display: flex;
        flex-direction: column;
        gap: 0.125rem;
      }

      .star-filter-text span {
        color: var(--scion-text-muted, #64748b);
      }

      .star-filter-show-all {
        flex-shrink: 0;
      }

      /* Archived conversation banner, above the composer (hub.conversation_lifecycle). */
      .archived-banner {
        flex-shrink: 0;
        display: flex;
        align-items: center;
        gap: 0.75rem;
        padding: 0.5rem 1rem;
        font-size: var(--chat-fs-base);
        border-top: 1px solid var(--scion-border, #e2e8f0);
        background: var(--scion-bg-subtle, #f1f5f9);
        color: var(--scion-text, #1e293b);
      }

      .archived-banner > sl-icon {
        flex-shrink: 0;
        color: var(--scion-text-muted, #64748b);
      }

      .archived-banner-text {
        flex: 1;
        min-width: 0;
      }

      .archived-banner-action {
        flex-shrink: 0;
      }

      /* A 44 px touch target on a phone or tablet; Shoelace centres the
         label from this height. */
      @media (max-width: 768px), (pointer: coarse) {
        .star-filter-show-all {
          --sl-input-height-small: 2.75rem;
        }
      }

      .send-error {
        padding: 0.375rem 1rem;
        font-size: var(--chat-fs-base);
        color: var(--scion-danger-600, #dc2626);
        background: var(--scion-danger-50, #fef2f2);
        border-top: 1px solid var(--scion-danger-200, #fecaca);
      }

      /* The expandable form (phone or tablet, text cut): a button that
         looks like the plain row. The native button look is switched off
         explicitly (iOS also rounds buttons); the background, colour and
         padding come from .send-error above, which as an author style
         already beats the button's defaults. */
      button.send-error {
        appearance: none;
        -webkit-appearance: none;
        border-radius: 0;
        display: block;
        width: 100%;
        box-sizing: border-box;
        margin: 0;
        border: none;
        border-top: 1px solid var(--scion-danger-200, #fecaca);
        font: inherit;
        font-size: var(--chat-fs-base);
        text-align: start;
        cursor: pointer;
      }

      /* On a phone or tablet the error is one line, cut with an ellipsis,
         until the user expands it; it can shrink (and clip) rather than
         push the composer's field out of the frame. The composer may shrink
         too (see chat-composer.ts). */
      @media (max-width: 768px), (pointer: coarse) {
        .send-error {
          flex-shrink: 1;
          min-height: 0;
          overflow: hidden;
        }

        .send-error:not([data-expanded]) {
          white-space: nowrap;
          text-overflow: ellipsis;
        }

        scion-chat-composer {
          min-height: 0;
        }

        /* The empty, loading and error states stand where the list does and
           give way like it: no fixed padding, and they can shrink to nothing
           rather than push the composer out of a short frame. */
        .state-msg {
          min-height: 0;
          overflow: hidden;
          padding-top: 0;
          padding-bottom: 0;
        }

        /* The state message and the typing indicator at its foot, as one
           column standing where the list does (see renderContentAndTyping). */
        .state-area {
          display: flex;
          flex-direction: column;
          flex: 1;
          min-height: 0;
          overflow: hidden;
        }

        .state-area > .typing-indicator {
          flex: none;
        }
      }

      /* Mention results footer */
      .mention-results {
        display: flex;
        flex-wrap: wrap;
        align-items: center;
        gap: 0.375rem 0.625rem;
        padding: 0.25rem 1rem;
        font-size: var(--chat-fs-sm);
        color: var(--scion-text-muted, #64748b);
        border-top: 1px solid var(--scion-border, #e2e8f0);
      }

      .mention-results .mention-slug {
        font-weight: 600;
      }

      .mention-results .mention-badge {
        display: inline-flex;
        align-items: center;
        gap: 0.25rem;
        font-size: var(--chat-fs-xs);
      }

      .mention-results .mention-badge sl-icon {
        font-size: var(--chat-fs-sm);
      }

      .mention-results .mention-held,
      .mention-results .mention-deferred,
      .mention-results .mention-status-queued {
        color: var(--scion-warning-600);
      }

      .mention-results .mention-failed {
        color: var(--scion-danger-600);
      }

      /* Inter-agent toggle bar */
      .interagent-toggle-bar {
        display: flex;
        align-items: center;
        gap: 0.5rem;
        padding: 0.25rem 1rem;
        border-bottom: 1px solid var(--scion-border, rgba(148, 163, 184, 0.15));
      }

      .interagent-label {
        font-size: var(--chat-fs-sm);
        color: var(--scion-text-muted, #64748b);
        font-weight: 500;
      }

      .interagent-icons {
        display: flex;
        align-items: center;
        gap: 0.25rem;
      }

      .interagent-icons sl-icon-button::part(base) {
        font-size: var(--chat-fs-lg);
        color: var(--scion-text-muted, #64748b);
      }

      /* Typing indicator */
      .typing-indicator {
        display: flex;
        align-items: center;
        gap: 6px;
        padding: 4px 16px;
        font-size: var(--chat-fs-base);
        color: var(--scion-text-muted, #64748b);
        min-height: 20px;
      }

      .typing-dots {
        display: inline-flex;
        gap: 2px;
        align-items: center;
      }

      .typing-dots span {
        width: 4px;
        height: 4px;
        border-radius: 50%;
        background: var(--scion-text-muted, #64748b);
        animation: typing-bounce 1.4s ease-in-out infinite;
      }

      .typing-dots span:nth-child(2) {
        animation-delay: 0.2s;
      }

      .typing-dots span:nth-child(3) {
        animation-delay: 0.4s;
      }

      @keyframes typing-bounce {
        0%,
        60%,
        100% {
          transform: translateY(0);
          opacity: 0.4;
        }
        30% {
          transform: translateY(-3px);
          opacity: 1;
        }
      }

      /* Phase-3: Scroll-to-message highlight effect. */
      scion-chat-message.scroll-highlight {
        animation: highlight-flash 2s ease-out;
      }

      @keyframes highlight-flash {
        0%,
        20% {
          background: var(--scion-primary-tint, #eff6ff);
        }
        100% {
          background: transparent;
        }
      }

      /* Phase-5: Context menu. It renders hidden and is shown once placed in
         the viewport. */
      .context-menu-overlay {
        position: fixed;
        inset: 0;
        z-index: 149;
      }

      .context-menu {
        visibility: hidden;
        position: fixed;
        z-index: 150;
        background: var(--scion-surface, #ffffff);
        border: 1px solid var(--scion-border, #e2e8f0);
        border-radius: var(--scion-radius);
        box-shadow: 0 4px 16px rgba(0, 0, 0, 0.15);
        min-width: 180px;
        padding: 0.25rem 0;
      }

      .context-menu-notice {
        padding: 0.375rem 0.75rem;
        font-size: var(--chat-fs-sm);
        color: var(--scion-text-muted, #64748b);
        border-bottom: 1px solid var(--scion-border, #e2e8f0);
        white-space: nowrap;
        user-select: none;
      }

      .context-menu-item {
        display: flex;
        align-items: center;
        gap: 0.5rem;
        padding: 0.5rem 0.75rem;
        font-size: var(--chat-fs-md);
        cursor: pointer;
        color: var(--scion-text, #1e293b);
        white-space: nowrap;
        transition: background 0.1s;
      }

      .context-menu-item:hover,
      .context-menu-item:focus {
        background: var(--scion-primary-tint, #eff6ff);
        outline: none;
      }

      .context-menu-item:focus-visible {
        outline: 2px solid var(--scion-primary, #3b82f6);
        outline-offset: -2px;
      }

      .context-menu-item.danger {
        color: var(--scion-danger-600, #dc2626);
      }

      .context-menu-item sl-icon {
        font-size: var(--chat-fs-lg);
        color: var(--scion-text-muted, #64748b);
      }

      .context-menu-item.danger sl-icon {
        color: var(--scion-danger-600, #dc2626);
      }

      .context-menu-reactions {
        display: grid;
        grid-template-columns: repeat(4, 1fr);
        gap: 0.25rem;
        padding: 0.375rem;
        margin-top: 0.25rem;
        border-top: 1px solid var(--scion-border);
      }

      .context-menu-react-btn {
        display: inline-flex;
        align-items: center;
        justify-content: center;
        width: 2rem;
        height: 2rem;
        padding: 0;
        border: 1px solid transparent;
        border-radius: var(--scion-radius-sm);
        background: transparent;
        font-size: 1.125rem;
        line-height: 1;
        cursor: pointer;
      }

      .context-menu-react-btn.mine {
        border-color: var(--scion-primary);
        background: var(--scion-primary-tint);
      }

      .context-menu-react-btn:hover,
      .context-menu-react-btn:focus {
        background: var(--scion-bg-subtle);
        outline: none;
      }

      .context-menu-react-btn.mine:hover,
      .context-menu-react-btn.mine:focus {
        background: var(--scion-badge-primary-bg);
      }

      .context-menu-react-btn:focus-visible {
        outline: 2px solid var(--scion-primary);
        outline-offset: -2px;
      }

      /* Clear a landscape phone's notch and rounded corners (the page uses
         viewport-fit=cover) on whichever sides this column meets the screen
         edge. Each inset is a transparent border, so the row's background still
         paints to the screen edge and only its content moves in. The chat page
         sets --chat-inset-left and --chat-inset-right for the edges the
         conversation touches; both are 0 everywhere else. */
      .interagent-toggle-bar,
      .state-msg,
      .messages-scroll,
      .typing-indicator,
      .artifact-refs-notice,
      .send-error {
        border-left: var(--chat-inset-left, 0px) solid transparent;
        border-right: var(--chat-inset-right, 0px) solid transparent;
      }
    `,
  ];

  @state()
  private currentUserExecContainer: CommandRequestExecContainerView | null = null;

  private _execContainerAbort: AbortController | null = null;
  private _execContainerLoaded = false;

  private readonly _onExecContainerFlagsChanged = (): void => {
    if (commandRequestsEnabled() && !this._execContainerLoaded) {
      this.loadCurrentUserExecContainer();
    }
  };

  private loadCurrentUserExecContainer(): void {
    if (!commandRequestsEnabled() || this._execContainerLoaded) return;
    this._execContainerLoaded = true;
    this._execContainerAbort?.abort();
    const controller = new AbortController();
    this._execContainerAbort = controller;
    void fetchCurrentUserExecContainer({ signal: controller.signal }).then((ec) => {
      if (controller.signal.aborted || !this.isConnected) return;
      this.currentUserExecContainer = ec;
    });
  }

  /** Auto-trigger loadHistory when the component first renders in v2 mode. */
  override firstUpdated(): void {
    window.addEventListener(FEATURE_FLAGS_CHANGED_EVENT, this._onExecContainerFlagsChanged);
    this.loadCurrentUserExecContainer();
    if (this.isV2) {
      this.loadHistory();
    }
  }

  /**
   * Detect conversationKey changes for v2 mode.
   * When the user switches threads/DMs, the same component instance gets a
   * new conversationKey — we must tear down old state and reload.
   */
  override updated(changedProperties: Map<string, unknown>): void {
    if (changedProperties.has('messages')) this.lookupDecisionAskers();
    if (changedProperties.has('projectId') || changedProperties.has('isDM')) {
      this.refreshPublishRights();
    }
    this.syncStarReconcilers();
    this.syncActionsTabStop();
    this.measureSendErrorTruncation();
    this.observeSendError();
    // The typing indicator is in the list on a phone or tablet: when it
    // appears or goes, a list at the bottom stays at the bottom.
    if (
      changedProperties.has('typingUsers') &&
      this._composerRoom.capped &&
      this.pinnedToBottom &&
      !this._unreadAnchorActive
    ) {
      const list = this.shadowRoot?.querySelector<HTMLElement>('.messages-scroll');
      if (list) list.scrollTop = list.scrollHeight;
    }
    if ((this.contextMenuMessage || this.contextMenuAgent) && !this.contextMenuAsSheet) {
      const menu = this.renderRoot.querySelector<HTMLElement>('.context-menu');
      placeMenuInViewport(menu, this.contextMenuPosition);
      this._menuFocus.afterRender(menu);
    }
    if (
      changedProperties.has('conversationKey') &&
      changedProperties.get('conversationKey') !== undefined
    ) {
      const oldKey = changedProperties.get('conversationKey') as string;
      if (oldKey !== this.conversationKey && this.isV2) {
        // A target left for the conversation we are leaving is never used.
        this._filterExitTarget = null;
        // A reply target or in-progress edit belongs to the conversation we
        // are leaving; clear both so the reused thread/composer doesn't carry
        // cross-conversation state.
        this.composerReplyTo = null;
        this.composerEditMessage = null;
        this.resetV2State();
        this.loadHistory();
      }
    } else if (
      changedProperties.has('messageFilter') &&
      changedProperties.get('messageFilter') !== undefined &&
      changedProperties.get('messageFilter') !== this.messageFilter &&
      this.isV2
    ) {
      // Same conversation, other filter: a fresh open of it.
      this.resetV2State();
      this.loadHistory();
    }

    // Resolve foreign project slugs when messages change — keeps async work
    // out of the render phase (M1 fix).
    if (changedProperties.has('messages')) {
      this.resolveUnknownProjectSlugs();
    }

    if (changedProperties.has('messages') || changedProperties.has('currentUserId')) {
      this.syncNoRecipientNoticeStorage();
    }

    this.observeBottomPin();
  }

  /** Point the bottom-pin watch at the current `.messages-list`, if it changed. */
  private observeBottomPin(): void {
    if (typeof ResizeObserver === 'undefined') return;
    const list = this.shadowRoot?.querySelector('.messages-list') ?? null;
    if (list === this._bottomPinTarget) return;
    this._bottomPinObserver?.disconnect();
    this._bottomPinTarget = list;
    if (!list) return;
    this._bottomPinObserver ??= new ResizeObserver(() => this.keepPinnedToBottom());
    this._bottomPinObserver.observe(list);
  }

  /**
   * After the message list changes size, stay at the bottom if the reader
   * was there. Steps aside for the other scroll owners: the open-time
   * unread anchor, a jump to a message and its settle check, and a view
   * around an older message.
   */
  keepPinnedToBottom(): void {
    if (!this.pinnedToBottom || this._unreadAnchorActive) return;
    if (this._jumpScrollCleanup || this.viewingAroundMessage) return;
    const scrollEl = this.shadowRoot?.querySelector<HTMLElement>('.messages-scroll');
    if (!scrollEl) return;
    scrollEl.scrollTop = scrollEl.scrollHeight;
    // Record where this leaves the scroller, so the scroll event the change
    // queued compares against it: when the list shrank, the browser has
    // already pulled the offset up, which is not the reader scrolling away.
    this._lastScrollEl = scrollEl;
    this._lastScrollTop = scrollEl.scrollTop;
  }

  /** Tear down v2 state so a fresh load can happen. */
  private resetV2State(): void {
    this.closeContextMenu();
    // Cancel any pending jump-to-message scrollend re-check — it belongs to
    // the thread we're leaving, and a late correction must not fire against
    // the new one.
    this.cancelJumpScrollWatch();
    // Queued chip refreshes belong to the thread we're leaving too.
    this.cancelArtifactRefresh();

    // Clear initial watermark timer to prevent it from firing against wrong thread
    if (this._initialWatermarkTimer) {
      clearTimeout(this._initialWatermarkTimer);
      this._initialWatermarkTimer = null;
    }

    // A thread switch is a fresh "open" — the old anchor (and its watchers)
    // belong to the conversation we just left.
    this.deactivateUnreadAnchor();
    this.cancelScrollAnchorCapture();
    this.cancelRestoreSettleWatch();
    this._scrollAnchor = null;

    // Star state belongs to the conversation we just left.
    this.stars.setConversation('');
    if (this._starLoadTimer) {
      clearTimeout(this._starLoadTimer);
      this._starLoadTimer = null;
    }

    // Stop any active SSE listener
    stateManager.removeEventListener('connected', this._sseReconnectHandler);
    stateManager.removeEventListener('chat-stars-updated', this._starsUpdatedHandler);
    stateManager.removeEventListener('chat-message-received', this._v2MessageHandler);
    stateManager.removeEventListener('chat-send-progress', this._v2SendProgressHandler);
    stateManager.removeEventListener('chat-typing-received', this._v2TypingHandler);
    stateManager.removeEventListener('chat-read-state-updated', this._v2ReadStateHandler);
    stateManager.removeEventListener('chat-message-edited', this._v2EditHandler);
    stateManager.removeEventListener('chat-message-deleted', this._v2DeleteHandler);
    stateManager.removeEventListener('chat-message-reactions', this._v2ReactionsHandler);
    if (this.reactionsStore.cancelPendingDelays() && this.isConnected) {
      this.requestUpdate();
    }
    stateManager.removeEventListener('agents-updated', this._v2AgentsUpdatedHandler);
    this.unsubscribeDecisionUpdated();

    // Clear read-receipt state — it belongs to the conversation we just left.
    this.clearSeenState();

    // A thread switch is "navigate away" — mark-unread's suppression is
    // scoped to the conversation being open continuously, so leaving it
    // (even to come straight back) lifts it.
    this._autoAdvanceSuppressed = false;

    // Clear unread divider state.
    this.lastReadMessageId = '';
    this.showUnreadDivider = false;
    this._filterRefreshAgain = false;

    // A backfill queued by the previous conversation's events is not owed.
    this._eventBackfill.cancel();

    // Clear message state
    this._pendingIdempotencyKeys.clear();
    this.messageMap.clear();
    this.v2DeletedAgentIds.clear();
    this.reactionsStore.clear();
    this.canonicalConversationId = '';
    this._artifactRefsUnavailable.clear();
    this.messages = [];
    this.nextCursor = null;
    this.viewingAroundMessage = false;
    this.lastKnownTimestamp = null;
    this.hasOlderMessages = true;
    this.retentionPurgedBefore = null;
    this.loaded = false;
    this.error = null;
    this.sendError = null;
    this.canPost = true;
    this.canReact = true;
    this.postDeniedReason = '';
    this.resetAskerAnswerability();
    // A send still in flight belongs to the conversation we just left; its
    // completion will not touch `sending` (fetchId guard), so release the
    // composer here.
    this.sending = false;
    this.pinnedToBottom = true;
    this._lastScrollEl = null;
    this.loadingOlder = false;

    // Clear inter-agent state
    this.interagentMessages = [];
    this.interagentExpandAll = false;
    this.interagentVisible = true;

    // Clear typing state
    for (const entry of this.typingUsers.values()) {
      clearTimeout(entry.timer);
    }
    this.typingUsers = new Map();

    // Clear read tracking timer
    if (this._readDebounceTimer) {
      clearTimeout(this._readDebounceTimer);
      this._readDebounceTimer = null;
    }

    // Increment fetchId to invalidate any in-flight requests
    this.fetchId++;
    // Jumps made before this point belong to the conversation left.
    this._jumpSeqAtOpen = this._jumpSeq;
    this._openScrollDeferred = false;
  }

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    this._sendErrorObserver?.disconnect();
    this._sendErrorObserver = null;
    this._observedSendError = null;
    this.stopStream();
    this.untrackMenuAnchor();
    this._starCenterReconciler.stop();
    this._starReturnReconciler.stop();
    this.deactivateUnreadAnchor();
    this._bottomPinObserver?.disconnect();
    this._bottomPinObserver = null;
    this._bottomPinTarget = null;
    // Keep `_scrollAnchor` itself: the page reads it after we detach.
    this.cancelScrollAnchorCapture();
    this.cancelRestoreSettleWatch();
    // Cancel any pending jump-to-message scrollend re-check and its listeners/timers.
    this.cancelJumpScrollWatch();
    this.cancelArtifactRefresh();
    window.removeEventListener(FEATURE_FLAGS_CHANGED_EVENT, this._onExecContainerFlagsChanged);
    this._execContainerAbort?.abort();
    this._execContainerAbort = null;
    this._execContainerLoaded = false;
    this._eventBackfill.cancel();
    // Clean up v2 SSE listeners
    stateManager.removeEventListener('connected', this._sseReconnectHandler);
    stateManager.removeEventListener('chat-stars-updated', this._starsUpdatedHandler);
    if (this._starLoadTimer) {
      clearTimeout(this._starLoadTimer);
      this._starLoadTimer = null;
    }
    stateManager.removeEventListener('chat-message-received', this._v2MessageHandler);
    stateManager.removeEventListener('chat-send-progress', this._v2SendProgressHandler);
    stateManager.removeEventListener('chat-typing-received', this._v2TypingHandler);
    stateManager.removeEventListener('chat-read-state-updated', this._v2ReadStateHandler);
    stateManager.removeEventListener('chat-message-edited', this._v2EditHandler);
    stateManager.removeEventListener('chat-message-deleted', this._v2DeleteHandler);
    stateManager.removeEventListener('chat-message-reactions', this._v2ReactionsHandler);
    if (this.reactionsStore.cancelPendingDelays() && this.isConnected) {
      this.requestUpdate();
    }
    stateManager.removeEventListener('agents-updated', this._v2AgentsUpdatedHandler);
    this.unsubscribeDecisionUpdated();
    this.clearSeenState();
    // Clean up typing timers
    for (const entry of this.typingUsers.values()) {
      clearTimeout(entry.timer);
    }
    // Clean up read tracking
    window.removeEventListener('focus', this._focusHandler);
    window.removeEventListener('blur', this._blurHandler);
    if (this._initialWatermarkTimer) {
      clearTimeout(this._initialWatermarkTimer);
      this._initialWatermarkTimer = null;
    }
    if (this._readDebounceTimer) {
      clearTimeout(this._readDebounceTimer);
      this._readDebounceTimer = null;
    }
    // Clean up context menu keyboard listener
    this.contextMenuAgent = null;
    document.removeEventListener('keydown', this.handleContextMenuKeydown);
  }

  /** Called by the parent when the chat view is first shown. */
  loadHistory(): void {
    if (this.loaded) return;
    this.loaded = true;
    if (this.isV2) {
      void this.initialLoadV2();
    } else {
      void this.loadPrefsAndHistory();
    }
  }

  // DEPRECATED(wave-1): agentId-based load path — remove after v2 is stable and flag is permanently ON.
  /** Load history (previously loaded prefs too, but visibility prefs have been removed). */
  private async loadPrefsAndHistory(): Promise<void> {
    await this.initialLoad();
  }

  /** W7: Get attachment refs for a message (from history or send response). */
  private getMessageAttachmentRefs(
    messageId: string
  ): import('./chat-message.js').AttachmentRefInfo[] {
    return this.v2AttachmentMap.get(messageId) ?? EMPTY_ATTACHMENT_REFS;
  }

  /** Artifact refs for a message, as the hub resolved them for this viewer. */
  private getMessageArtifactRefs(messageId: string): MessageArtifactRef[] {
    return this.v2ArtifactMap.get(messageId) ?? EMPTY_ARTIFACT_REFS;
  }

  /**
   * Records which of a history page's messages could not have their
   * artifact refs loaded (`unavailable`, the page's
   * messageArtifactsUnavailable). Those lose any chips they had and are
   * marked; the page's other messages, `loadedIds`, are unmarked. Never
   * records a failed load as "no artifacts".
   */
  private applyArtifactRefsAvailability(
    loadedIds: Iterable<string>,
    unavailable: string[] | undefined
  ): void {
    const failed = new Set(unavailable ?? []);
    let changed = false;
    for (const id of loadedIds) {
      if (failed.has(id)) {
        if (this.v2ArtifactMap.delete(id)) changed = true;
        if (!this._artifactRefsUnavailable.has(id)) {
          this._artifactRefsUnavailable.add(id);
          changed = true;
        }
      } else if (this._artifactRefsUnavailable.delete(id)) {
        changed = true;
      }
    }
    if (changed) this.requestUpdate();
  }

  /** Merge a history page's messageArtifacts into the map; re-render when anything changed. */
  private mergeMessageArtifacts(map: Record<string, MessageArtifactRef[]> | undefined): void {
    if (!map) return;
    let changed = false;
    for (const [msgId, refs] of Object.entries(map)) {
      this.v2ArtifactMap.set(msgId, refs);
      changed = true;
    }
    if (changed) this.requestUpdate();
  }

  /** Merge hub-reported deleted agent sender IDs from a history page. */
  private mergeDeletedAgentIds(ids: readonly string[] | undefined): void {
    if (!ids || ids.length === 0) return;
    let changed = false;
    for (const id of ids) {
      if (id && !this.v2DeletedAgentIds.has(id)) {
        this.v2DeletedAgentIds.add(id);
        changed = true;
      }
    }
    if (changed) this.requestUpdate();
  }

  /** Whether `msg` was authored by an agent known to be deleted (hub history or live SSE). */
  private isSenderAgentDeleted(msg: Message): boolean {
    if (!this.isSenderAgent(msg) || !msg.senderId) return false;
    if (this.v2DeletedAgentIds.has(msg.senderId)) return true;
    return typeof stateManager.getDeletedAgentIds === 'function'
      ? stateManager.getDeletedAgentIds().has(msg.senderId)
      : false;
  }

  /** Check if a message sender is an agent (v2 multi-sender). */
  private isSenderAgent(msg: Message): boolean {
    return this.senderInfo(msg).isAgent;
  }

  /** Get display name for a message sender (v2 multi-sender). */
  private getSenderDisplayName(msg: Message): string {
    return this.senderInfo(msg).name;
  }

  /** The member who sent `msg`, as `members.find` by id or email would pick. */
  private findSenderMember(msg: Message): ScionChatThread['members'][number] | undefined {
    if (!this._memberIndex) {
      const byId = new Map<string, number>();
      const byEmail = new Map<string, number>();
      this.members.forEach((m, i) => {
        if (m.id && !byId.has(m.id)) byId.set(m.id, i);
        if (m.email && !byEmail.has(m.email)) byEmail.set(m.email, i);
      });
      this._memberIndex = { byId, byEmail };
    }
    const { byId, byEmail } = this._memberIndex;
    const idIdx = msg.senderId ? byId.get(msg.senderId) : undefined;
    const emailIdx = msg.sender ? byEmail.get(msg.sender) : undefined;
    // The first member matching either way wins, as in a linear find.
    const idx =
      idIdx === undefined ? emailIdx : emailIdx === undefined ? idIdx : Math.min(idIdx, emailIdx);
    return idx === undefined ? undefined : this.members[idx];
  }

  /** Sender name and kind for `msg`, cached until `members` changes. */
  private senderInfo(msg: Message): SenderInfo {
    const cached = this._senderCache.get(msg);
    if (
      cached &&
      cached.sender === msg.sender &&
      cached.senderId === msg.senderId &&
      cached.type === msg.type
    ) {
      return cached;
    }
    const member = this.findSenderMember(msg);
    let name: string;
    // Skip an empty member.name so IAP users without a display name do not mask their email.
    if (member?.name) name = member.name;
    else if (member?.email) name = member.email;
    else if (msg.sender.startsWith('agent:')) name = msg.sender.slice(6);
    else if (msg.sender.startsWith('user:')) name = msg.sender.slice(5);
    else name = msg.sender;
    // Agent messages have sender like "agent:slug"; otherwise ask the member
    // list, and failing that, the message type.
    const isAgent = msg.sender.startsWith('agent:')
      ? true
      : member
        ? member.kind === 'agent'
        : msg.type === 'assistant-reply' || msg.type === 'mention-reply';
    const avatarUrl = member && member.kind === 'user' ? member.avatarUrl || '' : '';
    const info = {
      name,
      isAgent,
      avatarUrl,
      sender: msg.sender,
      senderId: msg.senderId,
      type: msg.type,
    };
    this._senderCache.set(msg, info);
    return info;
  }

  /**
   * Epoch milliseconds and calendar-date label for `msg`, cached per message.
   * The cache is dropped when the effective display zone changes, since the
   * label (and so the date dividers) depends on it.
   */
  private rowTime(msg: Message): RowTime {
    const zone = effectiveTimeZone();
    if (zone !== this._rowTimeZone) {
      this._rowTimeZone = zone;
      this._rowTimeCache = new WeakMap();
    }
    let cached = this._rowTimeCache.get(msg);
    if (!cached || cached.iso !== msg.createdAt) {
      cached = {
        iso: msg.createdAt,
        time: new Date(msg.createdAt).getTime(),
        dateLabel: formatChatDate(msg.createdAt),
      };
      this._rowTimeCache.set(msg, cached);
    }
    return cached;
  }

  /** Derive the row-model values for newly ingested messages up front. */
  private deriveRowValues(msgs: readonly Message[]): void {
    for (const msg of msgs) {
      this.rowTime(msg);
      this.senderInfo(msg);
    }
  }

  /** Stop the SSE stream. Called on tab hide / disconnect. */
  stopStream(): void {
    if (this.eventSource) {
      this.eventSource.close();
      this.eventSource = null;
    }
    // Always remove v2 SSE listeners — clearing conversationKey before
    // stopStream() must not leak listeners registered for the earlier key.
    stateManager.removeEventListener('chat-message-received', this._v2MessageHandler);
    stateManager.removeEventListener('chat-send-progress', this._v2SendProgressHandler);
    stateManager.removeEventListener('chat-typing-received', this._v2TypingHandler);
    stateManager.removeEventListener('chat-read-state-updated', this._v2ReadStateHandler);
    stateManager.removeEventListener('chat-message-edited', this._v2EditHandler);
    stateManager.removeEventListener('chat-message-deleted', this._v2DeleteHandler);
    stateManager.removeEventListener('chat-message-reactions', this._v2ReactionsHandler);
    if (this.reactionsStore.cancelPendingDelays() && this.isConnected) {
      this.requestUpdate();
    }
    stateManager.removeEventListener('agents-updated', this._v2AgentsUpdatedHandler);
    this.unsubscribeDecisionUpdated();
  }

  // ---------------------------------------------------------------------------
  // Data loading
  // ---------------------------------------------------------------------------

  // DEPRECATED(wave-1): agentId-based load path — remove after v2 is stable and flag is permanently ON.
  private async initialLoad(): Promise<void> {
    this.loading = true;
    this.error = null;

    try {
      await this.fetchHistory();
      this.startStream();
    } catch (err) {
      this.error = err instanceof Error ? err.message : 'Failed to load messages';
    } finally {
      this.loading = false;
      this.scrollToBottomAfterRender();
    }
  }

  // DEPRECATED(wave-1): agentId-based history fetch — remove after v2 is stable and flag is permanently ON.
  private async fetchHistory(cursor?: string): Promise<void> {
    const currentId = this.fetchId;
    const params = new URLSearchParams({ limit: String(HISTORY_PAGE_SIZE) });
    if (cursor) {
      params.set('cursor', cursor);
    }

    const res = await apiFetch(
      `/api/v1/agents/${encodeURIComponent(this.agentId)}/messages?${params.toString()}`
    );

    if (currentId !== this.fetchId) return;

    if (!res.ok) {
      throw new Error(await extractApiError(res, 'Failed to fetch messages'));
    }

    const data = (await res.json()) as {
      items?: Message[];
      nextCursor?: string;
    };

    const items = data?.items ?? [];

    if (items.length < HISTORY_PAGE_SIZE) {
      this.hasOlderMessages = false;
    }

    if (data?.nextCursor) {
      this.nextCursor = data.nextCursor;
    }

    this.mergeMessages(items);
  }

  private async backfillSince(): Promise<void> {
    // Guard: skip backfill if we have no messages yet (initial load handles that).
    // Note: lastKnownTimestamp is not sent in the request — the API does not
    // support an `after`/`since` parameter (§5.1). We fetch the latest page and
    // rely on mergeMessages() to deduplicate by ID. If >50 messages arrive
    // during a single timeout gap, intermediate messages may be missed.
    if (!this.lastKnownTimestamp) return;

    const currentId = this.fetchId;
    const params = new URLSearchParams({
      limit: String(HISTORY_PAGE_SIZE),
      before: new Date().toISOString(),
    });

    const res = await apiFetch(
      `/api/v1/agents/${encodeURIComponent(this.agentId)}/messages?${params.toString()}`
    );

    if (currentId !== this.fetchId) return;
    if (!res.ok) return;

    const data = (await res.json()) as { items?: Message[] };
    const items = data?.items ?? [];
    this.mergeMessages(items);
  }

  private mergeMessages(newMessages: Message[]): void {
    // The objects this merge stores, for deriving their row values below.
    const ingested: Message[] = [];
    for (const msg of newMessages) {
      const existing = this.messageMap.get(msg.id);
      // Preserve agent recipient from existing message if incoming lacks it
      // (e.g., backfill or SSE may not carry agent routing info).
      if (existing?.recipient?.startsWith('agent:') && !msg.recipient?.startsWith('agent:')) {
        msg.recipient = existing.recipient;
        msg.recipientId = existing.recipientId;
      }
      // nc-delivery-unreachable review FYI 1 / round 4 Optional 1: `failed`
      // is terminal for a given message ID. If the entry already shown is
      // failed and an incoming update (SSE or HTTP, in either order) would
      // move it away from `failed` — including an incoming entry that omits
      // dispatchState entirely, e.g. a backfill/history row that doesn't
      // carry dispatch info — keep the failed state and its reason/code,
      // merging every other field from the incoming message so legitimate
      // edits/updates still apply.
      // A decision answered here or over SSE stays answered when an older
      // copy of its prompt arrives (design §4.4 out-of-order guard).
      carryDecisionFields(existing, msg);
      let toStore = msg;
      if (
        existing?.dispatchState === 'failed' &&
        msg.dispatchState !== 'failed' &&
        msg.dispatchState !== 'delivered'
      ) {
        // The pinned dispatchFailureReason/Code must come only from
        // `existing`, so strip any value `msg` carries for them before
        // conditionally re-adding `existing`'s.
        toStore = withDispatchFailure(
          msg,
          existing.dispatchState,
          existing.dispatchFailureReason,
          existing.dispatchFailureCode
        );
      } else if (existing?.dispatchState === 'failed' && msg.dispatchState === 'delivered') {
        // ptone/scion#9015: in the store, delivered and failed are mutually
        // terminal (MarkMessageDelivered never overwrites failed). The server
        // can only emit "delivered" (via SSE or history refetch) when the DB
        // row is actually delivered — meaning the prior "failed" was a stale
        // synchronous timeout response whose markFailed lost to delivered.
        // Converge to delivered and clear stale failure metadata.
        toStore = withDispatchFailure(msg, 'delivered', undefined, undefined);
      } else if (existing?.dispatchState === 'delivered' && msg.dispatchState !== 'delivered') {
        // ptone/scion#9015: delivery state is monotonic — never downgrade a
        // confirmed "delivered" message back to pending/waking/dispatched,
        // omitted, or a stale synchronous timeout "failed".
        toStore = withDispatchFailure(msg, 'delivered', undefined, undefined);
      } else if (
        existing?.dispatchState === 'dispatched' &&
        (msg.dispatchState === 'pending' ||
          msg.dispatchState === 'waking' ||
          msg.dispatchState === 'resuming')
      ) {
        toStore = withDispatchFailure(msg, 'dispatched', undefined, undefined);
      }
      if (toStore.conversationId && !this.canonicalConversationId) {
        this.canonicalConversationId = toStore.conversationId;
      }
      this.messageMap.set(msg.id, toStore);
      if (!isHiddenMessageType(toStore.type)) ingested.push(toStore);
    }

    this.reactionsStore.seedFromMessages(newMessages);

    // Match the server's (created, id) order so the displayed tail is also
    // the unread watermark, including tied/sub-millisecond timestamps.
    const sorted = Array.from(this.messageMap.values()).sort(compareMessageOrder);

    // Enforce buffer cap — remove oldest
    if (sorted.length > MAX_BUFFER) {
      const removed = sorted.splice(0, sorted.length - MAX_BUFFER);
      for (const msg of removed) {
        this.messageMap.delete(msg.id);
        this.reactionsStore.delete(msg.id);
        // Prune mention results for evicted messages (R1 fix).
        this.mentionResultsByMessageId.delete(msg.id);
        this.interruptDowngradedIds.delete(msg.id);
        // An evicted message no longer keeps the artifact refs notice up.
        this._artifactRefsUnavailable.delete(msg.id);
      }
    }

    // Filter out mention fan-out and reaction history/notice rows from the
    // display array. They remain in messageMap so ID-based dedup prevents a
    // later backfill from re-inserting them as real messages.
    this.messages = sorted.filter((m) => !isHiddenMessageType(m.type));
    // Only this batch: earlier messages were derived when they arrived.
    this.deriveRowValues(ingested);

    // Track last known timestamp for backfill
    if (sorted.length > 0) {
      this.lastKnownTimestamp = sorted[sorted.length - 1].createdAt;
    }
  }

  // ---------------------------------------------------------------------------
  // SSE Streaming
  // ---------------------------------------------------------------------------

  // DEPRECATED(wave-1): agentId-based SSE stream — remove after v2 is stable and flag is permanently ON.
  private startStream(): void {
    if (!this.isConnected || this.eventSource || !this.agentId) return;

    const url = `/api/v1/agents/${encodeURIComponent(this.agentId)}/messages/stream`;
    this.eventSource = new EventSource(url);

    this.eventSource.addEventListener('message', (event: Event) => {
      try {
        const msg = JSON.parse((event as MessageEvent).data as string) as Message;
        this.mergeMessages([msg]);
        if (msg.senderId && msg.senderId !== this.selfUserId()) {
          playChimeThrottled(this.projectId || msg.projectId || '');
        }
        this.scrollToBottomAfterRender();
      } catch {
        // Skip unparseable entries
      }
    });

    this.eventSource.addEventListener('timeout', () => {
      this.stopStream();
      void this.backfillSince().then(() => this.startStream());
    });

    this.eventSource.addEventListener('open', () => {
      // If reconnecting after an error, backfill
      if (this.hadError) {
        this.hadError = false;
        void this.backfillSince();
      }
    });

    this.eventSource.onerror = () => {
      this.hadError = true;
      // EventSource will auto-reconnect
    };
  }

  // ---------------------------------------------------------------------------
  // V2 mode: conversation-key-based loading + stateManager SSE
  // ---------------------------------------------------------------------------

  private async initialLoadV2(): Promise<void> {
    const loadId = this.fetchId;
    this.loading = true;
    this.error = null;

    try {
      // A switch while the history loads hands over to the next
      // conversation's own load; this one stops here.
      // A jump that has already shown the page around its target keeps
      // it: merging the latest page in as well would leave a gap.
      if (!(await this.fetchHistoryV2(undefined, () => !this.viewingAroundMessage))) return;
      this.startStreamV2();
      // The starred-only center reads nothing: no read tracking, no unread
      // divider, no inter-agent exchanges and no read receipts there.
      if (!this.filtered) {
        // Set up read tracking
        window.addEventListener('focus', this._focusHandler);
        window.addEventListener('blur', this._blurHandler);
        // Fetch inter-agent exchanges for agent DMs (non-blocking).
        if (this.isAgentDM) {
          void this.fetchInteragentExchanges();
          void this.resolvePeerAgentProject();
        }
        // Human DMs show a read receipt — seed it so "Seen" survives a reload
        // instead of waiting for the peer's next watermark advance.
        if (this.isHumanDM) {
          void this.fetchPeerReadState();
        }
        // Fetch own read watermark for the unread divider.
        await this.fetchOwnReadState();
      }
    } catch (err) {
      this.error = err instanceof Error ? err.message : 'Failed to load messages';
    } finally {
      // The loading flag, the restore anchor, the scroll target and the
      // watermark timer all belong to the conversation now on screen.
      if (loadId === this.fetchId && this.filtered) {
        this.loading = false;
        // Back to the starred-only center restores where it was left;
        // otherwise it opens at the newest starred message.
        const restore = this.takeFilteredRestore();
        if (restore) {
          void this.restoreScrollPosition(restore);
        } else {
          this.scrollToBottomAfterRender();
        }
      } else if (loadId === this.fetchId) {
        this.loading = false;
        // Determine scroll target: permalink hash > restored position >
        // unread divider > bottom. A restored position that was following the
        // bottom yields to the unread divider: messages that arrived while the
        // user was away should be met at "New messages", not scrolled past.
        // The anchor is taken (used up) even when the hash wins.
        // An explicit jump made while loading (e.g. a search result in
        // this conversation) outranks all of them, including the hash.
        const jumped = this._jumpSeq !== this._jumpSeqAtOpen;
        // Leaving the starred-only center (a jump, Show all, Reply or Edit)
        // names the message to open the full conversation at.
        const pendingExit = this._filterExitTarget;
        this._filterExitTarget = null;
        const exit =
          !jumped && pendingExit?.conversationKey === this.conversationKey ? pendingExit : null;
        const hashMsgId = jumped || exit ? '' : this.parseMessageHash();
        const restore = jumped || exit ? null : this.takeRestoreScrollAnchor();
        if (jumped) {
          // The jump owns the scroll position. Deferred only while it has
          // not landed and no earlier jump has landed since the open.
          this._openScrollDeferred =
            this._landedJumpSeq !== this._jumpSeq && this._landedJumpSeq <= this._jumpSeqAtOpen;
        } else if (exit) {
          void this.landFilterExit(exit);
        } else if (hashMsgId) {
          // A permalink (also a starred entry in another conversation)
          // lands focus on its message for keyboard and assistive users.
          void this.scrollToMessageById(hashMsgId, true, true);
        } else if (restore && !(restore.pinnedToBottom && this.showUnreadDivider)) {
          void this.restoreScrollPosition(restore);
        } else if (this.showUnreadDivider) {
          this.scrollToUnreadDivider();
        } else {
          this.scrollToBottomAfterRender();
        }
        // Advance read watermark after a delay so the blue dot clears. When
        // showUnreadDivider is true, use a longer delay so the user can see the
        // "New messages" divider before it is acknowledged. When it is false
        // (first DM open — no prior read state), a shorter settle delay is
        // enough to let the render commit.
        if (this.messages.length > 0) {
          const delay = this.showUnreadDivider ? 2000 : 500;
          if (this._initialWatermarkTimer) clearTimeout(this._initialWatermarkTimer);
          this._initialWatermarkTimer = setTimeout(() => {
            this._initialWatermarkTimer = null;
            // Same "viewing counts as reading" auto-behaviour maybeAdvanceReadWatermark
            // gates — a mark-unread landing during this delay (e.g. another tab,
            // or this one via the rail) must not be undone the instant this
            // timer fires.
            if (this._autoAdvanceSuppressed) return;
            const messageId = this.lastReadableMessageId();
            if (messageId) {
              void this.advanceReadWatermark(messageId);
            }
          }, delay);
        }
      }
    }
  }

  /**
   * Fetch a page of history and merge it. Resolves false, having changed
   * nothing, when the thread switched conversations before the page
   * arrived — including when the request then failed: that failure
   * belongs to the conversation left. Callers then leave the new
   * conversation alone too. When `shouldMerge` turns false while the page
   * loads, the page is dropped but the result is still true.
   */
  private async fetchHistoryV2(
    cursor?: string,
    shouldMerge: () => boolean = () => true
  ): Promise<boolean> {
    const currentId = this.fetchId;
    try {
      // Captured before the request starts: a response landing after the user
      // has logged out (or switched accounts) must not repopulate a store that
      // is no longer this identity's.
      const recentFilesGeneration = chatRecentFiles.scopeGeneration;
      const params = new URLSearchParams({ limit: String(HISTORY_PAGE_SIZE) });
      if (cursor) {
        params.set('cursor', cursor);
      }

      const res = await apiFetch(this.historyUrl(params));

      // Early out only: the catch below and the check after the body is
      // read would also drop a stale page, but there is no need to read it.
      if (currentId !== this.fetchId) return false;

      if (!res.ok) {
        throw new Error(await extractApiError(res, 'Failed to fetch messages'));
      }

      const data = (await res.json()) as {
        items?: Message[];
        messages?: Message[];
        nextCursor?: string;
        messageAttachments?: Record<string, import('./chat-message.js').AttachmentRefInfo[]>;
        messageArtifacts?: Record<string, MessageArtifactRef[]>;
        messageArtifactsUnavailable?: string[];
        messageExtensions?: Record<
          string,
          { messageId: string; replyToId?: string; editedAt?: string; deletedAt?: string }
        >;
        replyPreviews?: Record<string, ReplyPreviewInfo>;
        deletedAgentIds?: string[];
        retention?: HistoryRetention;
        canPost?: boolean;
        _capabilities?: ChatCapabilities;
      } & DecisionHistoryMaps;

      // The body can still be arriving after the headers; a conversation
      // switch in the meantime must not merge this page into the new one.
      if (currentId !== this.fetchId) return false;
      const postState = data ? postStateFromHistory(data) : undefined;
      if (postState) {
        this.canPost = postState.canPost;
        this.postDeniedReason = postState.reason;
      }
      const reactCap = data ? canReactFromHistory(data) : undefined;
      if (reactCap !== undefined) {
        this.canReact = reactCap;
      }
      if (!shouldMerge()) return true;

      const items = data?.items ?? data?.messages ?? [];
      if (data) applyDecisionHistoryMaps(items, data);

      this.mergeMessageArtifacts(data?.messageArtifacts);
      this.applyArtifactRefsAvailability(
        items.map((m) => m.id),
        data?.messageArtifactsUnavailable
      );

      // W7: Merge attachment refs from history response.
      if (data?.messageAttachments) {
        for (const [msgId, refs] of Object.entries(data.messageAttachments)) {
          this.v2AttachmentMap.set(msgId, refs);
        }
      }

      // Phase-3: Merge message extensions and reply previews.
      if (data?.messageExtensions) {
        for (const [msgId, ext] of Object.entries(data.messageExtensions)) {
          this.v2MessageExtMap.set(msgId, ext);
        }
      }
      if (data?.replyPreviews) {
        for (const [msgId, preview] of Object.entries(data.replyPreviews)) {
          this.v2ReplyPreviewMap.set(msgId, preview);
        }
      }
      this.mergeDeletedAgentIds(data?.deletedAgentIds);

      if (this.filtered) {
        // The starred-only variant says whether older starred messages
        // remain by its cursor alone.
        this.nextCursor = data?.nextCursor || null;
        this.hasOlderMessages = this.nextCursor !== null;
      } else {
        if (items.length < HISTORY_PAGE_SIZE) {
          this.hasOlderMessages = false;
        }

        if (data?.nextCursor) {
          this.nextCursor = data.nextCursor;
        }
      }
      if (!data?.nextCursor) {
        // The oldest page: it alone carries the retention marker.
        this.retentionPurgedBefore = data?.retention?.purgedBefore || null;
      }

      this.mergeMessages(items);
      this.afterHistoryPage(items);
      this.recordRecentFilesForHistory(items, recentFilesGeneration);
      return true;
    } catch (err) {
      if (currentId !== this.fetchId) return false;
      throw err;
    }
  }

  /** Start listening for v2 messages via stateManager instead of per-thread EventSource. */
  private startStreamV2(): void {
    this._sawSseConnect = stateManager.isConnected;
    stateManager.addEventListener('connected', this._sseReconnectHandler);
    stateManager.addEventListener('chat-stars-updated', this._starsUpdatedHandler);
    stateManager.addEventListener('chat-message-received', this._v2MessageHandler);
    stateManager.addEventListener('chat-send-progress', this._v2SendProgressHandler);
    stateManager.addEventListener('chat-typing-received', this._v2TypingHandler);
    stateManager.addEventListener('chat-read-state-updated', this._v2ReadStateHandler);
    stateManager.addEventListener('chat-message-edited', this._v2EditHandler);
    stateManager.addEventListener('chat-message-deleted', this._v2DeleteHandler);
    stateManager.addEventListener('chat-message-reactions', this._v2ReactionsHandler);
    stateManager.addEventListener('agents-updated', this._v2AgentsUpdatedHandler);
    this.unsubscribeDecisionUpdated();
    this._unsubscribeDecisionUpdated = subscribeMessageActionUpdated<Partial<DecisionUpdatedEvent>>(
      'decision',
      (data) => this.handleDecisionUpdated(data),
      {
        eventSource: stateManager,
        threadId: () => this.conversationKey,
      }
    );
    // Seed the typing self-filter. The scope may not exist yet — see selfUserId.
    const scope = stateManager.currentScope;
    if (scope && scope.type === 'chat') {
      this._currentUserId = scope.userId;
      // Also populate currentUserId if not set from the parent.
      if (!this.currentUserId && scope.userId) {
        this.currentUserId = scope.userId;
      }
    }
  }

  /**
   * Who "self" is, for filtering out our own echoed events.
   *
   * The chat scope is only configured once the space rail reports its space
   * IDs, which lands after a thread mounted from a cold load has already
   * subscribed — so resolve it lazily, and fall back to the ID the page passes
   * down. Without this a DM opened directly showed the user their own
   * "X is typing…".
   */
  private selfUserId(): string {
    if (!this._currentUserId) {
      const scope = stateManager.currentScope;
      if (scope && scope.type === 'chat' && scope.userId) {
        this._currentUserId = scope.userId;
      }
    }
    return this._currentUserId || this.currentUserId;
  }

  /**
   * Handle sender-only auto-resume progress SSE events (`user.<id>.send-progress`,
   * ptone/scion#9015) to step an in-flight optimistic bubble through
   * `Resuming agent…` -> `Sending…` before `Accepted` arrives.
   */
  private handleV2SendProgress(e: Event): void {
    type SendProgressData = {
      conversationKey?: string;
      idempotencyKey?: string;
      stage?: string;
    };
    const detail = (e as CustomEvent).detail as
      | ({ data?: SendProgressData } & SendProgressData)
      | undefined;
    const data: SendProgressData | undefined = detail?.data ?? detail;
    if (!data?.idempotencyKey || !data.stage) return;
    if (data.conversationKey && data.conversationKey !== this.conversationKey) return;
    if (!this._pendingIdempotencyKeys.has(data.idempotencyKey)) return;
    const existing = this.messageMap.get(data.idempotencyKey);
    if (!existing) return;
    const nextState =
      data.stage === 'resuming' ? 'resuming' : data.stage === 'sending' ? 'pending' : null;
    if (!nextState || existing.dispatchState === nextState) return;
    this.messageMap.set(data.idempotencyKey, { ...existing, dispatchState: nextState });
    this.messages = Array.from(this.messageMap.values())
      .filter((m) => !isHiddenMessageType(m.type))
      .sort(compareMessageOrder);
  }

  /**
   * Resolve the primary target agent member for an optimistic send so we can
   * show `Resuming agent…` immediately when it is known to be hub-suspended
   * (idle/stalled), avoiding a brief `Sending…` flash before the SSE arrives.
   */
  private resolveOptimisticTargetAgent(
    mentions: string[] | undefined,
    isReplyToAgent: boolean,
    replySender: string,
    replySenderId: string
  ): ChatAgentMember | undefined {
    if (mentions && mentions.length > 0) {
      for (const raw of mentions) {
        const lower = raw.toLowerCase();
        const found = this.agentMembers.find(
          (m) => m.slug?.toLowerCase() === lower || m.displayName.toLowerCase() === lower
        );
        if (found) return found;
      }
    }
    if (isReplyToAgent) {
      const slug = replySender.slice(6).toLowerCase();
      return this.agentMembers.find(
        (m) => (replySenderId && m.id === replySenderId) || m.slug?.toLowerCase() === slug
      );
    }
    return this.defaultAgentMember();
  }

  /** Handle v2 SSE chat message events.
   *
   * If the SSE event carries a full message payload (has `id` and content),
   * merge it directly via `mergeMessages()` instead of doing a full 50-message
   * backfill. Fall back to `backfillV2()` when the event is a lightweight
   * notification (e.g. just a threadId).
   */
  private handleV2ChatMessage(e: Event): void {
    type ChatEventData = {
      threadId?: string;
      conversationKey?: string;
      topicId?: string;
      senderId?: string;
      // Full message fields from UserMessageEvent:
      id?: string;
      msg?: string;
      sender?: string;
      recipient?: string;
      recipientId?: string;
      type?: string;
      projectId?: string;
      agentId?: string;
      createdAt?: string;
      channel?: string;
      groupId?: string;
      dispatchState?: string;
      dispatchFailureReason?: string;
      dispatchFailureCode?: string;
      urgent?: boolean;
      broadcasted?: boolean;
      read?: boolean;
      attachments?: import('./chat-message.js').AttachmentRefInfo[];
      /** metadata.artifacts: the message's artifact refs, ids and versions only. */
      metadata?: { artifacts?: string };
      // Decision fields (web.decisions; absent while off).
      decisions?: DecisionView[];
      decisionIntro?: string;
      answerMode?: DecisionAnswerMode;
      decisionResponse?: DecisionResponseView;
      decisionResponseSet?: DecisionResponseSetView;
      conversationId?: string;
    };
    const detail = (e as CustomEvent).detail as
      | ({ data?: ChatEventData } & ChatEventData)
      | undefined;
    // stateManager wraps SSE payloads as { state, data }; tolerate a flat detail too.
    const eventData: ChatEventData | undefined = detail?.data ?? detail;
    if (!eventData) {
      // No routing data at all: it may be for this conversation.
      this._eventBackfill.schedule();
      return;
    }
    // Defensive guard: never ingest hub-minted reaction rows as chat bubbles.
    if (eventData.type === 'reaction' || eventData.type === 'reaction-notice') {
      return;
    }

    // Filter: only process events for this conversation
    const eventKey = eventData.threadId || eventData.conversationKey || eventData.topicId || '';
    if (eventKey && eventKey !== this.conversationKey) {
      return; // Not for this conversation
    }
    // No conversation key, but routed to another project: a space thread
    // belongs to one project, so it cannot be this one. Not applied to a DM:
    // its projectId is inherited from the view it was opened from, while
    // its messages carry the sender agent's project (or none).
    if (
      !eventKey &&
      eventData.projectId &&
      this.projectId &&
      !this.conversationKey?.startsWith('dm:') &&
      eventData.projectId !== this.projectId
    ) {
      return;
    }
    if (this.viewingAroundMessage) return;
    // The starred-only center never appends a live message: a new message
    // is not starred, and a star made elsewhere arrives as an invalidation.
    if (this.filtered) return;

    // The sender finished typing the moment their message landed — drop the
    // indicator now rather than waiting out TYPING_EXPIRY_MS.
    this.clearTypingForUser(eventData.senderId);

    // If the event carries a full message payload, merge directly instead of
    // doing a round-trip backfill.
    // SSE events from PublishUserMessage carry the full message payload.
    // mergeMessages() deduplicates by ID (last-write-wins via Map.set), so if
    // both the POST response and the SSE event provide the same message, the
    // later arrival's fields prevail — except that `failed` is terminal for
    // dispatch fields (dispatchState/dispatchFailureReason/dispatchFailureCode):
    // once a message is failed, a later arrival can't downgrade it back to
    // dispatched/pending, though its other fields still merge normally.
    if (eventData.id && (eventData.msg !== undefined || eventData.type)) {
      const msg: Message = {
        id: eventData.id,
        projectId: eventData.projectId || '',
        sender: eventData.sender || '',
        senderId: eventData.senderId || '',
        recipient: eventData.recipient || '',
        recipientId: eventData.recipientId || '',
        msg: eventData.msg || '',
        type: eventData.type || '',
        agentId: eventData.agentId || '',
        createdAt: eventData.createdAt || new Date().toISOString(),
        ...(eventData.channel != null ? { channel: eventData.channel } : {}),
        ...(eventData.groupId != null ? { groupId: eventData.groupId } : {}),
        ...(eventData.dispatchState != null ? { dispatchState: eventData.dispatchState } : {}),
        ...(eventData.dispatchFailureReason != null
          ? { dispatchFailureReason: eventData.dispatchFailureReason }
          : {}),
        ...(eventData.dispatchFailureCode != null
          ? { dispatchFailureCode: eventData.dispatchFailureCode }
          : {}),
        ...(eventData.urgent != null ? { urgent: eventData.urgent } : {}),
        ...(eventData.broadcasted != null ? { broadcasted: eventData.broadcasted } : {}),
        ...(eventData.read != null ? { read: eventData.read } : {}),
        ...(eventData.decisions ? { decisions: eventData.decisions } : {}),
        ...(eventData.decisionIntro != null ? { decisionIntro: eventData.decisionIntro } : {}),
        ...(eventData.answerMode ? { answerMode: eventData.answerMode } : {}),
        ...(eventData.decisionResponse ? { decisionResponse: eventData.decisionResponse } : {}),
        ...(eventData.decisionResponseSet
          ? { decisionResponseSet: eventData.decisionResponseSet }
          : {}),
        ...(eventData.conversationId ? { conversationId: eventData.conversationId } : {}),
      };
      // Update attachment map BEFORE mergeMessages so the triggered re-render
      // already sees the refs. v2AttachmentMap is not @state() — writing it
      // after mergeMessages would leave the first render without attachments.
      if (eventData.attachments && eventData.attachments.length > 0) {
        this.v2AttachmentMap.set(msg.id, eventData.attachments);
      }

      // If we have a pending optimistic message and this SSE event is from us,
      // remove the temp-keyed optimistic entry to prevent a duplicate flash.
      // Exception (ptone/scion#9015 M2): a pre-dispatch `pending` self-echo
      // arrives at persist time for co-members and the sender's other tabs;
      // keep the optimistic bubble on the sender's own tab so mid-dispatch
      // `send-progress` events (`resuming` -> `sending`) still target it until
      // the settled echo or HTTP 201 arrives.
      if (this._pendingIdempotencyKeys.size > 0 && msg.senderId === this.selfUserId()) {
        if (msg.dispatchState === 'pending') {
          return;
        }
        for (const key of this._pendingIdempotencyKeys) {
          const opt = this.messageMap.get(key);
          if (opt) {
            // Preserve optimistic agent recipient if SSE version lacks it.
            if (opt.recipient?.startsWith('agent:') && !msg.recipient?.startsWith('agent:')) {
              msg.recipient = opt.recipient;
              msg.recipientId = opt.recipientId;
            }
            this.messageMap.delete(key);
            this._pendingIdempotencyKeys.delete(key);
            break;
          }
        }
      }

      this.mergeMessages([msg]);
      // A live message starts unstarred without a state request (one per
      // arriving message per viewer otherwise); a star made elsewhere
      // publishes an invalidation that corrects it.
      if (this.starsActive) this.stars.markLive([msg.id]);
      // A payload with no real createdAt would otherwise record (or, worse,
      // "correct" a pending provisional record with) a fabricated
      // viewing-time timestamp — the recent-files record must use the
      // message's own send time, never a value invented at capture time.
      // Skip capture here; the next history/backfill merge carries the
      // server's authoritative createdAt for the same message.
      if (eventData.createdAt) {
        this.recordRecentFiles(msg, this.getMessageAttachmentRefs(msg.id));
      }

      // Play a chime for messages from others — never for our own echoed
      // back to this tab.
      if (msg.senderId && msg.senderId !== this.selfUserId()) {
        playChimeThrottled(this.projectId || msg.projectId || '');
      }

      // The event names the message's artifact refs (ids and versions
      // only); what this viewer may see of each comes from history.
      if (this._artifactRefreshIds.size > 0) this._artifactRefreshWindow++;
      // The sender's own tab already has the views from its send response.
      if (eventData.metadata?.artifacts && !this.v2ArtifactMap.has(msg.id)) {
        this.scheduleArtifactRefresh(msg.id);
      }

      this.scrollToBottomAfterRender();
      this.maybeAdvanceReadWatermark();
      return;
    }

    // Lightweight notification (no full message) — fall back to backfill.
    this._eventBackfill.schedule();
  }

  /**
   * Queues a refresh of a live message's artifact chips. A burst of such
   * messages is coalesced into one history request (see
   * refreshLiveArtifacts).
   */
  private scheduleArtifactRefresh(messageId: string): void {
    if (this._artifactRefreshIds.size === 0) this._artifactRefreshWindow = 1;
    this._artifactRefreshIds.add(messageId);
    if (this._artifactRefreshTimer) return;
    this._artifactRefreshTimer = setTimeout(() => {
      void this.refreshLiveArtifacts();
    }, ARTIFACT_REFRESH_DEBOUNCE_MS);
  }

  /** Drops queued live artifact refreshes and their timer. */
  private cancelArtifactRefresh(): void {
    if (this._artifactRefreshTimer) {
      clearTimeout(this._artifactRefreshTimer);
      this._artifactRefreshTimer = null;
    }
    this._artifactRefreshIds = new Set();
    this._artifactRefreshWindow = 0;
  }

  /**
   * Fetches the artifact views of the queued live messages from chat
   * history, which resolves them under this viewer's own credential: the
   * chips show exactly what a reload would. It asks only for the newest
   * messages back to the oldest queued one (at most ARTIFACT_REFRESH_MAX),
   * and takes only the queued messages' views; the messages themselves are
   * already merged from the live events. Messages stored between the event
   * and the request can push a queued one off that page: those are asked
   * for once more with ARTIFACT_REFRESH_MAX.
   */
  private async refreshLiveArtifacts(): Promise<void> {
    this._artifactRefreshTimer = null;
    const ids = [...this._artifactRefreshIds];
    const limit = Math.min(ARTIFACT_REFRESH_MAX, Math.max(this._artifactRefreshWindow, ids.length));
    this._artifactRefreshIds = new Set();
    this._artifactRefreshWindow = 0;
    const missing = await this.fetchLiveArtifacts(ids, limit);
    if (missing.length > 0 && limit < ARTIFACT_REFRESH_MAX) {
      await this.fetchLiveArtifacts(missing, ARTIFACT_REFRESH_MAX);
    }
  }

  /**
   * One history request for the newest `limit` messages; merges the views
   * of `ids` found on the page and returns the ids that were not.
   */
  private async fetchLiveArtifacts(ids: string[], limit: number): Promise<string[]> {
    const key = this.conversationKey;
    if (ids.length === 0 || !key) return [];
    const currentId = this.fetchId;
    try {
      const res = await apiFetch(
        `/api/v1/chat/conversations/${encodeURIComponent(key)}/messages?limit=${limit}`
      );
      if (currentId !== this.fetchId || key !== this.conversationKey || !res.ok) return [];
      const data = (await res.json()) as {
        messages?: { id: string }[];
        messageArtifacts?: Record<string, MessageArtifactRef[]>;
        messageArtifactsUnavailable?: string[];
      };
      if (currentId !== this.fetchId || key !== this.conversationKey) return [];
      const onPage = new Set((data?.messages ?? []).map((m) => m.id));
      const views: Record<string, MessageArtifactRef[]> = {};
      const missing: string[] = [];
      for (const id of ids) {
        const refs = data?.messageArtifacts?.[id];
        if (refs) views[id] = refs;
        else if (!onPage.has(id)) missing.push(id);
      }
      // Messages an earlier load could not load refs for are retried by
      // any page that carries them; they are never asked for on their own
      // (not in `missing`), so a burst still costs one request.
      const queued = new Set(ids);
      const retried = [...this._artifactRefsUnavailable].filter(
        (id) => onPage.has(id) && !queued.has(id)
      );
      for (const id of retried) {
        const refs = data?.messageArtifacts?.[id];
        if (refs) views[id] = refs;
      }
      this.mergeMessageArtifacts(views);
      // A message whose refs could not be loaded is marked, not taken for
      // one with none; a later page that loads them unmarks it.
      this.applyArtifactRefsAvailability(
        [...ids.filter((id) => onPage.has(id)), ...retried],
        data?.messageArtifactsUnavailable
      );
      return missing;
    } catch {
      // The chips arrive with the next history load.
      return [];
    }
  }

  /** Drop a user's typing indicator (and its expiry timer), if one is active. */
  private clearTypingForUser(userId: string | undefined): void {
    if (!userId) return;
    const existing = this.typingUsers.get(userId);
    if (!existing) return;
    clearTimeout(existing.timer);
    const updated = new Map(this.typingUsers);
    updated.delete(userId);
    this.typingUsers = updated;
  }

  /** Handle v2 SSE typing events. Only show for this conversation, and skip self. */
  private handleV2TypingEvent(e: Event): void {
    // No typing indicators in the starred-only center.
    if (this.filtered) return;
    const detail = (e as CustomEvent).detail as {
      data?: { threadId?: string; userId?: string; displayName?: string };
    };
    const eventData = detail?.data || (detail as Record<string, unknown>);
    const threadId = (eventData as Record<string, unknown>).threadId as string | undefined;
    const userId = (eventData as Record<string, unknown>).userId as string | undefined;
    const displayName = (eventData as Record<string, unknown>).displayName as string | undefined;

    if (!threadId || !userId || !displayName) return;

    // Only show for this conversation
    if (threadId !== this.conversationKey) return;

    // Don't show own typing indicator
    if (userId === this.selfUserId()) return;

    // Clear existing timer for this user if any
    const existing = this.typingUsers.get(userId);
    if (existing) {
      clearTimeout(existing.timer);
    }

    // Set a new timer to expire the typing indicator
    const timer = setTimeout(() => {
      const updated = new Map(this.typingUsers);
      updated.delete(userId);
      this.typingUsers = updated;
    }, TYPING_EXPIRY_MS);

    const updated = new Map(this.typingUsers);
    updated.set(userId, { displayName, timer });
    this.typingUsers = updated;
  }

  /** Send a typing event to the server (client-throttled to once per 4s). */
  private sendTypingEvent(): void {
    if (!this.isV2 || !this.conversationKey) return;

    const now = Date.now();
    if (now - this._lastTypingSent < TYPING_SEND_THROTTLE_MS) return;
    this._lastTypingSent = now;

    // Fire and forget — typing is ephemeral, errors are acceptable
    void apiFetch(`/api/v1/chat/conversations/${encodeURIComponent(this.conversationKey)}/typing`, {
      method: 'POST',
    });
  }

  /**
   * Refetch the recent history window. Single-flighted: concurrent callers
   * (a burst of SSE events) collapse into one trailing refetch.
   */
  private async backfillV2(): Promise<void> {
    if (!this.conversationKey || this.viewingAroundMessage) return;
    // The starred-only center never takes the ordinary latest page; its
    // catch-up is refreshFilteredWindow.
    if (this.filtered) return;
    if (this._backfillInFlight) {
      this._backfillPending = true;
      return;
    }
    this._backfillInFlight = true;
    try {
      await this.runBackfillV2();
    } finally {
      this._backfillInFlight = false;
      if (this._backfillPending) {
        this._backfillPending = false;
        void this.backfillV2();
      }
    }
  }

  private async runBackfillV2(): Promise<void> {
    const currentId = this.fetchId;
    const recentFilesGeneration = chatRecentFiles.scopeGeneration;
    const params = new URLSearchParams({
      limit: String(HISTORY_PAGE_SIZE),
    });

    const res = await apiFetch(
      `/api/v1/chat/conversations/${encodeURIComponent(this.conversationKey)}/messages?${params.toString()}`
    );

    if (currentId !== this.fetchId || this.filtered) return;
    if (!res.ok) return;

    const data = (await res.json()) as {
      items?: Message[];
      messages?: Message[];
      messageAttachments?: Record<string, import('./chat-message.js').AttachmentRefInfo[]>;
      messageArtifacts?: Record<string, MessageArtifactRef[]>;
      messageArtifactsUnavailable?: string[];
      messageExtensions?: Record<
        string,
        { messageId: string; replyToId?: string; editedAt?: string; deletedAt?: string }
      >;
      replyPreviews?: Record<string, ReplyPreviewInfo>;
      deletedAgentIds?: string[];
    } & DecisionHistoryMaps;
    // See fetchHistoryV2: re-checked once the body has been read.
    if (currentId !== this.fetchId) return;
    const items = data?.items ?? data?.messages ?? [];
    if (data) applyDecisionHistoryMaps(items, data);

    this.mergeMessageArtifacts(data?.messageArtifacts);
    this.applyArtifactRefsAvailability(
      items.map((m) => m.id),
      data?.messageArtifactsUnavailable
    );

    // W7: Merge attachment refs from history response.
    if (data?.messageAttachments) {
      for (const [msgId, refs] of Object.entries(data.messageAttachments)) {
        this.v2AttachmentMap.set(msgId, refs);
      }
    }

    // Phase-3: Merge message extensions and reply previews from backfill.
    if (data?.messageExtensions) {
      for (const [msgId, ext] of Object.entries(data.messageExtensions)) {
        this.v2MessageExtMap.set(msgId, ext);
      }
    }
    if (data?.replyPreviews) {
      for (const [msgId, preview] of Object.entries(data.replyPreviews)) {
        this.v2ReplyPreviewMap.set(msgId, preview);
      }
    }
    this.mergeDeletedAgentIds(data?.deletedAgentIds);

    this.mergeMessages(items);
    this.scheduleStarLoad();
    this.recordRecentFilesForHistory(items, recentFilesGeneration);
    this.scrollToBottomAfterRender();
    // Advance read watermark if applicable
    this.maybeAdvanceReadWatermark();
  }

  /**
   * The index of the message the "New messages" divider follows, -1 for
   * the top of the thread (the watermark was purged by retention), or
   * null for none.
   */
  private unreadDividerIndex(): number | null {
    return unreadDividerAfter(
      this.messages.map((m) => m.id),
      this.lastReadMessageId,
      this.retentionPurgedBefore !== null
    );
  }

  /**
   * Fetch the current user's read watermark for this conversation.
   * Used to position the unread divider on thread open.
   */
  private async fetchOwnReadState(): Promise<void> {
    const currentId = this.fetchId;
    try {
      const res = await apiFetch(
        `/api/v1/chat/conversations/${encodeURIComponent(this.conversationKey)}/read`
      );
      if (!res.ok || currentId !== this.fetchId) return;
      const data = (await res.json()) as {
        lastReadMessageId?: string;
        peerLastReadMessageId?: string;
        peerLastReadAt?: string;
      };
      if (currentId !== this.fetchId) return;
      if (data?.lastReadMessageId) {
        this.lastReadMessageId = data.lastReadMessageId;
        // Show divider if there are messages after the watermark (all of
        // them when retention purged the watermark).
        if (hasMessagesAfter(this.unreadDividerIndex(), this.messages.length)) {
          this.showUnreadDivider = true;
        }
      }
    } catch {
      // Non-critical: the divider is a convenience, not essential.
    }
  }

  // ---------------------------------------------------------------------------
  // Inter-agent exchange loading
  // ---------------------------------------------------------------------------

  /** Whether this conversation is an agent DM (eligible for inter-agent markers). */
  private get isAgentDM(): boolean {
    return this.isDM && this.conversationKey?.startsWith('dm:agent:') === true;
  }

  /** Whether there are inter-agent markers to render in this conversation. */
  private get hasInteragentMessages(): boolean {
    return this.isAgentDM && this.interagentMessages.length > 0;
  }

  /** Whether this is a human-to-human DM (the only place read receipts apply). */
  private get isHumanDM(): boolean {
    return this.isDM && this.conversationKey?.startsWith('dm:user:') === true;
  }

  // ---------------------------------------------------------------------------
  // DM read receipts ("Seen")
  // ---------------------------------------------------------------------------

  /** Load the peer's read watermark for this DM. Best-effort. */
  private async fetchPeerReadState(): Promise<void> {
    const currentId = this.fetchId;
    try {
      const res = await apiFetch(
        `/api/v1/chat/conversations/${encodeURIComponent(this.conversationKey)}/read`
      );
      if (!res.ok || currentId !== this.fetchId) return;
      const data = (await res.json()) as {
        peerLastReadMessageId?: string;
        peerLastReadAt?: string;
      };
      if (currentId !== this.fetchId || !data?.peerLastReadMessageId) return;
      this.applyPeerReadState(data.peerLastReadMessageId, data.peerLastReadAt);
    } catch {
      // Non-critical: the receipt is decoration, not content.
    }
  }

  /**
   * Handle a read-watermark change arriving over SSE. This fires for two
   * different things sharing one event: a DM peer's watermark advancing
   * (render the "Seen" tick), and the caller's OWN watermark moving via
   * mark-unread. The `unread` field is the sole discriminator for the
   * latter — NOT the userId match. userId alone would also be true for any
   * future self-notifying /read, which must not be misread as mark-unread. A
   * self-targeted event without `unread: true` is neither a peer tick nor a
   * mark-unread — it is ignored, not misapplied as either.
   */
  private handleV2ReadStateEvent(e: Event): void {
    type ReadStateData = {
      conversationKey?: string;
      userId?: string;
      messageId?: string;
      readAt?: string;
      unread?: boolean;
    };
    const detail = (e as CustomEvent).detail as
      | ({ data?: ReadStateData } & ReadStateData)
      | undefined;
    const eventData: ReadStateData | undefined = detail?.data ?? detail;
    if (!eventData || eventData.conversationKey !== this.conversationKey) return;
    // selfUserId(), not the public currentUserId field directly: it lazily
    // resolves the ID from the chat scope for threads mounted before the
    // scope is configured, falling back to currentUserId once set.
    if (eventData.userId && eventData.userId === this.selfUserId()) {
      if (eventData.unread === true) {
        this.handleOwnReadStateChanged();
      }
      return;
    }
    if (!eventData.messageId) return;
    this.applyPeerReadState(eventData.messageId, eventData.readAt);
  }

  /**
   * The caller's own watermark moved via mark-unread while this conversation
   * is open (here, or in another of their tabs). Suppress auto-advance so
   * simply having it open does not immediately undo the mark-unread.
   */
  private handleOwnReadStateChanged(): void {
    this.suppressAutoAdvance();
  }

  /**
   * Suppress auto-advance immediately. Called from two places: the SSE path
   * above (other tabs, and this one on the round trip back), and directly by
   * the chat page right after this tab's own "Mark unread" POST succeeds —
   * the same-tab case must not wait on the SSE echo.
   *
   * Also cancels any debounce timer already in flight. In single-threaded
   * JS this clearTimeout always wins over a pending callback — there is no
   * "queued before the clear takes effect" race to close — so this is
   * belt-and-braces with maybeAdvanceReadWatermark's own re-check and never
   * load-bearing on its own: whichever of the two runs first already
   * prevents the stale advance.
   */
  suppressAutoAdvance(): void {
    this._autoAdvanceSuppressed = true;
    if (this._readDebounceTimer) {
      clearTimeout(this._readDebounceTimer);
      this._readDebounceTimer = null;
    }
  }

  /** Record the peer watermark and arm the auto-hide timer. */
  private applyPeerReadState(messageId: string, readAt?: string): void {
    const parsed = readAt ? new Date(readAt).getTime() : NaN;
    this.peerReadMessageId = messageId;
    this.peerReadAt = Number.isNaN(parsed) ? Date.now() : parsed;

    if (this._seenExpiryTimer) clearTimeout(this._seenExpiryTimer);
    this._seenExpiryTimer = null;
    const remaining = this.peerReadAt + SEEN_VISIBLE_MS - Date.now();
    if (remaining > 0) {
      this._seenExpiryTimer = setTimeout(() => {
        this._seenExpiryTimer = null;
        this.requestUpdate();
      }, remaining);
    }
  }

  /** Drop all read-receipt state (conversation switch / teardown). */
  private clearSeenState(): void {
    this.peerReadMessageId = '';
    this.peerReadAt = 0;
    this._lastAdvancedMessageId = '';
    if (this._seenExpiryTimer) {
      clearTimeout(this._seenExpiryTimer);
      this._seenExpiryTimer = null;
    }
  }

  /**
   * Whether the peer's watermark has reached this message.
   *
   * Message IDs are UUIDs, so they cannot be compared for ordering — the
   * watermark message is looked up in the buffer and compared by timestamp.
   * If it is not buffered (scrolled out of the window), we report "not seen"
   * rather than guess.
   */
  /** ID of the newest message sent by the current user, '' if none. */
  private lastOwnMessageId(): string {
    if (!this.currentUserId) return '';
    for (let i = this.messages.length - 1; i >= 0; i--) {
      const msg = this.messages[i];
      if (msg.senderId === this.currentUserId && !SYSTEM_MESSAGE_TYPES.has(msg.type)) {
        return msg.id;
      }
    }
    return '';
  }

  /**
   * Delivery state to render for a message.
   *
   * Only the newest own message shows a receipt, and it disappears once the
   * "Seen" indicator has aged out. Failures are the exception: they stay
   * visible on every message, because a silently dropped message is exactly
   * what the user needs to be told about.
   */
  private deliveryStateFor(msg: Message, lastOwnMessageId: string, seenExpired: boolean): string {
    const dispatchState = msg.dispatchState || '';
    // F5 (p2a-r2 review): "deferred" stays visible on every message, like
    // "failed" — the sender must be told their message was saved for
    // catch-up rather than dispatched, on every message it happened to,
    // not just the most recent one.
    if (!dispatchState || dispatchState === 'failed' || dispatchState === 'deferred') {
      return dispatchState;
    }
    if (msg.id !== lastOwnMessageId) return '';
    if (seenExpired && this.isMessageSeen(msg)) return '';
    return dispatchState;
  }

  /**
   * Evaluate whether the newest own `no_recipient` message should suppress the
   * full inline notice and render only the subtle icon indicator
   * (ptone/scion#10880). Pure read; persistence runs in `updated`.
   */
  private evaluateNoRecipientNoticeFor(lastOwnMessageId: string): NoRecipientNoticeEvaluation {
    const priorState = loadNoRecipientNoticeState(this.currentUserId, this.conversationKey);
    return evaluateNoRecipientNotice({
      messages: this.messages,
      targetMessageId: lastOwnMessageId,
      currentUserId: this.currentUserId,
      priorState,
      systemMessageTypes: SYSTEM_MESSAGE_TYPES,
    });
  }

  /**
   * Persist or clear the per-user, per-conversation `no_recipient` notice
   * window in `localStorage` after settled message updates.
   */
  private syncNoRecipientNoticeStorage(): void {
    if (this.filtered || !this.currentUserId || !this.conversationKey) return;
    const evaluation = this.evaluateNoRecipientNoticeFor(this.lastOwnMessageId());
    if (!evaluation.hasSettledOwnMessages) return;
    if (evaluation.nextState) {
      if (this._pendingIdempotencyKeys.has(evaluation.nextState.shownMessageId)) return;
      saveNoRecipientNoticeState(this.currentUserId, this.conversationKey, evaluation.nextState);
    } else {
      clearNoRecipientNoticeState(this.currentUserId, this.conversationKey);
    }
  }

  private isMessageSeen(msg: Message): boolean {
    if (!this.peerReadMessageId) return false;
    const watermark = this.messageMap.get(this.peerReadMessageId);
    if (!watermark) return false;
    return compareMessageOrder(msg, watermark) <= 0;
  }

  /** Fetch inter-agent messages for inline markers. Stores the raw flat list. */
  private async fetchInteragentExchanges(): Promise<void> {
    if (!this.isAgentDM) return;

    const params = new URLSearchParams({ limit: '200' });
    const currentId = this.fetchId;

    try {
      // Viewing inter-agent exchanges requires agent.attach, which members
      // lack on agents they did not create. The markers are optional, so a
      // 403 just hides them rather than raising the access-denied toast.
      const res = await apiFetch(
        `/api/v1/chat/conversations/${encodeURIComponent(this.conversationKey)}/interagent?${params.toString()}`,
        { suppressAccessDeniedToast: true }
      );
      if (!res.ok || currentId !== this.fetchId) return;

      const data = (await res.json()) as { messages?: Message[] };
      if (currentId !== this.fetchId) return;
      const msgs = data?.messages ?? [];
      // Store sorted flat list — grouping by DM gaps happens in renderMessages().
      // Sorted once here; renderMessages() relies on this order.
      this.interagentMessages = [...msgs].sort(compareMessageOrder);
      for (const msg of this.interagentMessages) this.rowTime(msg);
    } catch {
      // Non-critical
    }
  }

  /** Send a message in v2 mode. */
  private async handleChatSendV2(e: CustomEvent<ChatSendDetail>): Promise<void> {
    const { text, attachmentIds, artifactRefs, onError } = e.detail;
    const hasContent =
      text.length > 0 ||
      (attachmentIds && attachmentIds.length > 0) ||
      (artifactRefs && artifactRefs.length > 0);
    if (!hasContent) return;
    // One send at a time per conversation. The guard is per conversation,
    // not per thread element: chat.ts reuses one element across
    // conversations, and a wake send can stay in flight for minutes. A
    // refused send hands its draft back rather than dropping it.
    if (this._sendingConversations.has(this.conversationKey)) {
      this.sendError = 'Still sending the previous message';
      onError?.(this.sendError);
      return;
    }

    await this.sendV2(e.detail, false);
  }

  /**
   * Whether scheduled send is offered in this conversation (topics and DMs).
   */
  private get scheduleSendAvailable(): boolean {
    return conversationSupportsScheduledSend(this.conversationKey);
  }

  /**
   * Schedule the composer's message (chat-schedule). Only the sender sees
   * the pending message, in the scheduled list at the bottom of the thread.
   * On failure the composer gets its draft (and reply) back.
   */
  private readonly handleChatScheduleV2 = async (
    e: CustomEvent<ChatScheduleDetail>
  ): Promise<void> => {
    const { text, fireAt, replyToId, wake, onSuccess, onError } = e.detail;
    const key = this.conversationKey;
    const savedReplyTo = this.composerReplyTo;
    this.composerReplyTo = null;
    try {
      const scheduled = await createScheduledMessage(key, {
        content: text,
        fireAt,
        idempotencyKey: crypto.randomUUID(),
        ...(replyToId ? { replyToId } : {}),
        ...(wake ? { wake: true } : {}),
      });
      this.renderRoot
        .querySelector<ScionChatScheduledList>('scion-chat-scheduled-list')
        ?.add(scheduled);
      onSuccess();
    } catch (err) {
      if (key === this.conversationKey) this.composerReplyTo = savedReplyTo;
      const msg = err instanceof Error ? err.message : 'Failed to schedule message';
      onError?.(msg);
      showToast(msg, 'danger');
    }
  };

  /**
   * Put a scheduled message's text into the composer: after Cancel (only
   * into an empty composer) or Copy to composer.
   */
  private readonly handleScheduledRestore = (e: CustomEvent<ScheduledRestoreDetail>): void => {
    const composer = this.renderRoot.querySelector<ScionChatComposer>('scion-chat-composer');
    if (!composer) return;
    const placed = composer.restoreText(e.detail.text, { onlyIfEmpty: e.detail.onlyIfEmpty });
    if (!placed && !e.detail.onlyIfEmpty) {
      showToast(
        composer.editMessage
          ? 'Finish the message being edited first'
          : 'The message could not be copied into the composer',
        'warning'
      );
    }
  };

  /**
   * POST one v2 send. With `wake` false the request carries `offer_wake`, so
   * a suspended primary the user may wake answers with a wake offer instead
   * of a failed row; the user is then asked, and a confirmed wake resends the
   * same message with `wake` (see chat-wake.ts). The composer keeps its draft
   * (via onError) on Cancel and on any failure.
   */
  private async sendV2(detail: ChatSendDetail, wake: boolean): Promise<void> {
    const {
      text,
      interrupt,
      mentions,
      attachmentIds,
      artifactRefs,
      replyToId,
      replyToContent,
      onSuccess,
      onError,
    } = detail;
    let wakeOffer: WakeOffer | null = null;
    const inFlightKey = this.conversationKey;
    this._sendingConversations.add(inFlightKey);
    if (wake) this.wakingConversationKey = inFlightKey;
    this.sendError = null;
    // Sending is the other way mark-unread's suppression lifts (besides
    // navigating away and back): you cannot both have just marked a
    // conversation unread and be sending into it without meaning to read it.
    this._autoAdvanceSuppressed = false;

    // Generate an idempotency key so duplicate sends (e.g. network retry)
    // are collapsed server-side. Also used as the optimistic message temp ID.
    const idempotencyKey = crypto.randomUUID();

    // Save composerReplyTo before clearing it optimistically. On failure we
    // restore it so the reply bar comes back; on success it stays cleared.
    const savedReplyTo = this.composerReplyTo;
    this.composerReplyTo = null;

    // Optimistic insertion: show the message in the history immediately with
    // a "Sending" indicator, before the API call returns.
    const replyMsg = replyToId ? this.messageMap.get(replyToId) : undefined;
    const replySender = savedReplyTo?.sender || replyMsg?.sender || '';
    const replySenderId = savedReplyTo?.senderId || replyMsg?.senderId || '';
    const isReplyToAgent = !!replyToId && replySender.startsWith('agent:');
    const optimisticTarget = wake
      ? undefined
      : this.resolveOptimisticTargetAgent(mentions, isReplyToAgent, replySender, replySenderId);
    const optimisticAutoResuming =
      optimisticTarget?.phase === 'suspended' &&
      (optimisticTarget.suspendReason === 'idle' || optimisticTarget.suspendReason === 'stalled');
    const optimisticMsg: Message = {
      id: idempotencyKey,
      projectId: '',
      sender: '',
      senderId: this.selfUserId(),
      // On a reply to an agent message, match the hub's reply-target routing
      // rather than flashing the topic default agent; otherwise name the
      // default agent by slug (a promoted DM stores the UUID).
      recipient: isReplyToAgent
        ? replySender
        : this.defaultAgent
          ? 'agent:' + this.defaultAgentSlug()
          : '',
      recipientId: isReplyToAgent
        ? replySenderId
        : this.defaultAgentMember()?.id || this.defaultAgent || '',
      msg: text,
      type: replyToId ? 'reply' : 'chat',
      agentId: '',
      createdAt: new Date().toISOString(),
      // A wake resumes the agent before delivery, which takes a while:
      // say so on the bubble instead of a plain "Sending".
      dispatchState: wake ? WAKING_DISPATCH_STATE : optimisticAutoResuming ? 'resuming' : 'pending',
    };
    this.messageMap.set(optimisticMsg.id, optimisticMsg);
    this._pendingIdempotencyKeys.add(idempotencyKey);
    this.messages = Array.from(this.messageMap.values())
      .filter((m) => !isHiddenMessageType(m.type))
      .sort(compareMessageOrder);
    this.scrollToBottomAfterRender();
    const recentFilesGeneration = chatRecentFiles.scopeGeneration;
    // Snapshotted before the POST's `await`s below: a conversation switch
    // while the send is in flight must not attribute this message's files to
    // whatever conversation/project the thread has since moved on to.
    const sendConversationKey = this.conversationKey;
    const sendProjectId = this.resolvePathLinkProjectId(optimisticMsg);
    // The user may switch conversations while the send is in flight (for
    // minutes, for a wake). Its outcome must then neither touch the open
    // conversation's view nor land its draft in that conversation's composer.
    const switchedAway = (): boolean => sendConversationKey !== this.conversationKey;
    // A failure that lands after any conversation switch (even back to this
    // one) must not put this send's reply bar or error on the thread now on
    // screen: the switch reset that state.
    const sendFetchId = this.fetchId;
    const threadMovedOn = (): boolean => sendFetchId !== this.fetchId;
    const failSend = (message: string, outcomeUnknown = false): void => {
      if (switchedAway()) {
        this.returnDraftElsewhere(sendConversationKey, text, outcomeUnknown);
        return;
      }
      if (!threadMovedOn()) this.sendError = message;
      onError?.(message);
    };

    try {
      const body: Record<string, unknown> = {
        content: text,
        idempotency_key: idempotencyKey,
      };
      if (mentions && mentions.length > 0) {
        body.mentions = mentions;
      }
      // "Send with interruption": only sent when requested so ordinary sends
      // keep the minimal body.
      if (interrupt) {
        body.interrupt = true;
      }
      // Wake-on-send: either wake the suspended agent (the user confirmed)
      // or ask the hub to offer a wake rather than fail the send.
      if (wake) {
        body.wake = true;
      } else {
        body.offer_wake = true;
      }
      // W7: Include attachment IDs.
      if (attachmentIds && attachmentIds.length > 0) {
        body.attachments = attachmentIds;
      }
      // Phase-3: Include reply_to_id.
      if (replyToId) {
        body.reply_to_id = replyToId;
      }
      // nc-reply-recipient: the primary recipient for a reply is resolved
      // server-side from reply_to_id (the replied-to message's actual
      // sender) — not from a client-supplied agent slug, which would be
      // spoofable and inconsistent across clients.
      // Fix: Add RE-to metadata when replying — first 32 codepoints with ellipsis.
      // Use spread to avoid splitting UTF-16 surrogate pairs (e.g. emoji).
      if (replyToId && replyToContent) {
        const codepoints = [...replyToContent];
        const metadata: Record<string, string> = {
          'RE-to':
            codepoints.length > 32 ? codepoints.slice(0, 32).join('') + '...' : replyToContent,
        };
        body.metadata = metadata;
      }
      // ptone/scion#3224: artifact references picked in the composer. The
      // hub keeps only those the sender can read.
      if (artifactRefs && artifactRefs.length > 0) {
        body.metadata = {
          ...(body.metadata ?? {}),
          [ARTIFACTS_METADATA_KEY]: JSON.stringify(artifactRefs),
        };
      }
      // ptone/scion#10366: when the user's profile time zone is Auto, send the
      // browser-detected IANA zone so the hub can stamp sender_timezone
      // (marked auto-detected). Pinned profile zones take precedence on the hub.
      const clientTz = autoDetectedClientTimeZone();
      if (clientTz) {
        body.client_timezone = clientTz;
      }

      const res = await this.postChatSend(
        `/api/v1/chat/conversations/${encodeURIComponent(sendConversationKey)}/messages`,
        {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify(body),
        },
        wake,
        // Recipients from the composer's accepted mentions: may undercount
        // typed ones, which fails safe (see wakeConfirmBudgetMs).
        this.wakeConfirmBudgetOverrideMs ?? wakeConfirmBudgetMs(1 + new Set(mentions ?? []).size)
      );

      if (!res.ok) {
        // Remove optimistic message on failure.
        this.messageMap.delete(idempotencyKey);
        this._pendingIdempotencyKeys.delete(idempotencyKey);
        this.messages = Array.from(this.messageMap.values())
          .filter((m) => !isHiddenMessageType(m.type))
          .sort(compareMessageOrder);
        // Restore reply-to state so the reply bar comes back for retry —
        // before reading the error, so a reply picked meanwhile stands — but
        // not onto a thread a conversation switch has since reset.
        if (!threadMovedOn()) this.composerReplyTo = savedReplyTo;
        if (!wake && res.status === 409) {
          // Read the body once: it is either a wake offer or an ordinary
          // conflict whose message is shown as usual.
          const data: unknown = await res.json().catch(() => null);
          wakeOffer = wakeOfferFromErrorBody(data);
          if (!wakeOffer) {
            failSend(errorMessageFromBody(data, 'Failed to send message'));
          }
        } else if (!wake && res.status === 403) {
          // A caller that may read but not post: the composer gives way to
          // the read-only notice (the draft is handed back first). The hub
          // refuses such a caller on the first send, before any wake offer,
          // so a refused wake retry keeps the generic error below.
          const data: unknown = await res.json().catch(() => null);
          failSend(errorMessageFromBody(data, 'Failed to send message'));
          if (isChatPostDeniedBody(data) && !threadMovedOn()) {
            // The notice says it; no separate send error.
            this.canPost = false;
            this.postDeniedReason = chatPostDeniedReason(data);
            this.sendError = null;
          }
        } else {
          failSend(
            await extractApiError(res, wake ? 'Failed to wake agent' : 'Failed to send message')
          );
        }
      } else {
        // W7: Parse attachment refs from the send response.
        const resData = (await res.json().catch(() => null)) as {
          id?: string;
          attachments?: import('./chat-message.js').AttachmentRefInfo[];
          attachmentWarnings?: Array<{ id?: string; path: string; reason: string }>;
          artifacts?: MessageArtifactRef[];
          artifactWarning?: string;
          dispatchState?: string;
          dispatchFailureReason?: string;
          dispatchFailureCode?: string;
          mentions?: MentionResult[];
          interrupted?: boolean;
        } | null;
        if (resData?.id && resData?.attachments && resData.attachments.length > 0) {
          this.v2AttachmentMap.set(resData.id, resData.attachments);
        }
        if (resData?.id && resData?.artifacts && resData.artifacts.length > 0) {
          this.v2ArtifactMap.set(resData.id, resData.artifacts);
          this.requestUpdate();
        }
        if (!switchedAway() && resData?.id) {
          if (resData.mentions && resData.mentions.length > 0) {
            const updated = new Map(this.mentionResultsByMessageId);
            updated.set(resData.id, resData.mentions);
            this.mentionResultsByMessageId = updated;
          }
          if (interrupt && resData.interrupted === false) {
            const updated = new Set(this.interruptDowngradedIds);
            updated.add(resData.id);
            this.interruptDowngradedIds = updated;
          }
        }
        if (resData?.artifactWarning) {
          showToast(resData.artifactWarning, 'warning');
        }
        if (resData?.attachmentWarnings && resData.attachmentWarnings.length > 0) {
          const msg = resData.attachmentWarnings
            .map((w) => `Attachment "${w.path || w.id || 'file'}" was not attached: ${w.reason}`)
            .join('; ');
          showToast(msg, 'warning');
        }
        // nc-delivery-unreachable: the backend now reports the real dispatch
        // outcome instead of always being "dispatched" on any HTTP 2xx.
        const dispatchState = resData?.dispatchState ?? 'dispatched';

        // Update the optimistic message in-place with the server-assigned ID
        // instead of deleting it. This avoids a visible flicker (message
        // disappearing then reappearing) between the delete and the backfill
        // delivering the real message.
        if (switchedAway()) {
          // Sent, but the user has moved on: leave the open conversation's
          // view alone (its own history shows the message on return).
          this.messageMap.delete(idempotencyKey);
          this._pendingIdempotencyKeys.delete(idempotencyKey);
        } else {
          this.dispatchEvent(
            new CustomEvent('chat-message-sent', {
              detail: { conversationKey: this.conversationKey },
              bubbles: true,
              composed: true,
            })
          );
          const optimistic = this.messageMap.get(idempotencyKey);
          if (optimistic && resData?.id) {
            this.messageMap.delete(idempotencyKey);
            this._pendingIdempotencyKeys.delete(idempotencyKey);
            // If SSE already delivered the real message, keep it as the ground truth
            // to preserve all server-enriched fields (createdAt, metadata, groupId, etc.)
            const sseVersion = this.messageMap.get(resData.id);
            if (sseVersion) {
              // nc-delivery-unreachable review FYI 1: never downgrade a
              // terminal `failed` state — skip applying this HTTP response's
              // dispatch fields if the SSE-delivered version is already failed
              // and this response would move it back to dispatched/pending.
              // The same holds for terminal `no_recipient`: a replayed
              // response without dispatchState defaults to dispatched above.
              const wouldDowngrade =
                (sseVersion.dispatchState === 'delivered' && dispatchState !== 'delivered') ||
                (sseVersion.dispatchState === 'dispatched' &&
                  (dispatchState === 'pending' ||
                    dispatchState === 'waking' ||
                    dispatchState === 'resuming')) ||
                ((sseVersion.dispatchState === 'failed' ||
                  sseVersion.dispatchState === 'no_recipient') &&
                  (dispatchState === 'dispatched' || dispatchState === 'pending'));
              let updatedSseVersion = sseVersion;
              if (!wouldDowngrade) {
                // Strip any prior dispatchFailureReason/Code before
                // conditionally re-adding the response's, so a stale value is
                // dropped rather than left behind when the response omits it.
                updatedSseVersion = withDispatchFailure(
                  sseVersion,
                  dispatchState,
                  resData?.dispatchFailureReason || undefined,
                  resData?.dispatchFailureCode || undefined
                );
              }
              // Preserve optimistic agent recipient if SSE version lacks it.
              if (
                optimistic.recipient?.startsWith('agent:') &&
                !updatedSseVersion.recipient?.startsWith('agent:')
              ) {
                updatedSseVersion = {
                  ...updatedSseVersion,
                  recipient: optimistic.recipient,
                  recipientId: optimistic.recipientId,
                };
              }
              this.messageMap.set(resData.id, updatedSseVersion);
            } else {
              // Symmetric with the sseVersion branch above: a stale
              // dispatchFailureReason/Code is dropped, not left behind on this
              // reused object, when the response omits it.
              const updatedOptimistic: Message = {
                ...withDispatchFailure(
                  optimistic,
                  dispatchState,
                  resData?.dispatchFailureReason || undefined,
                  resData?.dispatchFailureCode || undefined
                ),
                id: resData.id,
              };
              this.messageMap.set(resData.id, updatedOptimistic);
            }
          } else {
            // Fallback: remove if we cannot remap (should not happen).
            this.messageMap.delete(idempotencyKey);
            this._pendingIdempotencyKeys.delete(idempotencyKey);
          }
          this.messages = Array.from(this.messageMap.values())
            .filter((m) => !isHiddenMessageType(m.type))
            .sort(compareMessageOrder);
        }

        // Notify the sender immediately when a 2xx send persisted as failed
        // because the target agent is unreachable (deleted, stopped, etc.).
        if (
          dispatchState === 'failed' &&
          resData?.dispatchFailureCode === 'agent_unreachable' &&
          (!resData.id || !this._toastedFailedIds.has(resData.id))
        ) {
          if (resData.id) {
            this._toastedFailedIds.add(resData.id);
          }
          const resolvedRecipient =
            (resData.id ? this.messageMap.get(resData.id)?.recipient : undefined) ||
            optimisticMsg.recipient ||
            '';
          const targetSlug = resolvedRecipient.startsWith('agent:')
            ? resolvedRecipient.slice(6)
            : '';
          const reason = resData.dispatchFailureReason || '';
          const toastMessage = isDeletedUnreachableReason(reason, resData.dispatchFailureCode)
            ? formatDeletedAgentLabel(targetSlug)
            : reason || 'Agent unreachable';
          showToast(toastMessage, 'warning');
        }

        // The send response never carries the server's authoritative
        // createdAt, so this is recorded "provisional": the client's own
        // send time stands in until the SSE echo or backfill (both
        // non-provisional) correct it — even if the corrected time is
        // earlier.
        if (resData?.id) {
          // The sent message's server ID: unstarred, without a request.
          if (this.starsActive) this.stars.markLive([resData.id]);
          this.recordRecentFiles({ ...optimisticMsg, id: resData.id }, resData.attachments ?? [], {
            provisional: true,
            scopeGeneration: recentFilesGeneration,
            conversationKey: sendConversationKey,
            projectId: sendProjectId,
          });
        }

        onSuccess();
        // Backfill to get the full server-enriched message. The optimistic
        // message (now keyed by the real ID) stays visible until the backfill
        // overwrites it, so there is no gap. Not once the thread moved on (a
        // filter change keeps the key): the page belongs to the view left.
        if (!threadMovedOn()) void this.backfillV2();
      }
    } catch (err) {
      // Remove optimistic message on failure.
      this.messageMap.delete(idempotencyKey);
      this._pendingIdempotencyKeys.delete(idempotencyKey);
      this.messages = Array.from(this.messageMap.values())
        .filter((m) => !isHiddenMessageType(m.type))
        .sort(compareMessageOrder);
      // Restore reply-to state so the reply bar comes back for retry (not
      // onto a thread a conversation switch has since reset).
      if (!threadMovedOn()) this.composerReplyTo = savedReplyTo;
      // For a wake send, postChatSend already retried with the same
      // idempotency key until the budget ran out: the outcome is unknown.
      if (wake) {
        failSend(WAKE_OUTCOME_UNKNOWN_MESSAGE, true);
      } else {
        failSend(err instanceof Error ? err.message : 'Failed to send message');
      }
    } finally {
      this._sendingConversations.delete(inFlightKey);
      if (wake && this.wakingConversationKey === inFlightKey) this.wakingConversationKey = '';
    }

    if (wakeOffer) {
      await this.offerWake(detail, wakeOffer, sendConversationKey);
    }
  }

  /**
   * POST a send. A wake send runs long enough that the connection can drop
   * while the hub is still working, so its outcome is confirmed by retrying
   * the identical request (same idempotency key): the hub answers with the
   * original message once that send has finished (200), sends it now if it
   * never arrived (201), or 409 send_in_progress while it is still running,
   * in which case this waits and asks again. A gateway 502/503/504 without
   * a structured hub error (the proxy lost the hub connection) is retried
   * the same way; the hub's own 502/503 answers are returned.
   *
   * Limit: the hub's idempotency cache is per hub process with a 5 minute
   * TTL, so this holds the message to at most once per hub process within
   * the TTL. A retry reaching another hub replica, or arriving after a hub
   * restart, is not recognised and sends again. budgetMs stays below the
   * TTL (wakeConfirmBudgetMs). Throws when the outcome stays unknown for
   * budgetMs.
   */
  private async postChatSend(
    url: string,
    init: RequestInit,
    wake: boolean,
    budgetMs: number
  ): Promise<Response> {
    if (!wake) return apiFetch(url, init);
    const giveUpAt = Date.now() + budgetMs;
    // Set once an attempt may have reached the hub without telling us its
    // outcome (a dropped connection, a gateway drop, or send_in_progress).
    // From then on, an answer the hub gives before looking at this send
    // (maintenance, rate limit, re-authentication) says nothing about that
    // earlier attempt, so the outcome is unknown rather than "not sent".
    let mayHaveReachedHub = false;
    for (;;) {
      let lastError: unknown = null;
      try {
        const res = await apiFetch(url, init);
        if (res.ok) return res;
        const data: unknown = await res.json().catch(() => null);
        if (res.status === 409 && isSendInProgressBody(data)) {
          mayHaveReachedHub = true;
        } else if (isGatewayDrop(res.status, data)) {
          mayHaveReachedHub = true;
        } else {
          if (mayHaveReachedHub && !isAnswerAboutThisSend(res.status, data)) {
            throw new WakeOutcomeUnknownError();
          }
          // A real answer about this send: hand it back intact.
          return jsonResponse(data, res.status);
        }
      } catch (err) {
        if (err instanceof WakeOutcomeUnknownError) throw err;
        lastError = err;
        mayHaveReachedHub = true;
      }
      if (Date.now() + this.wakeRetryDelayMs > giveUpAt) {
        const err: unknown = lastError ?? new WakeOutcomeUnknownError();
        throw err;
      }
      await new Promise((resolve) => setTimeout(resolve, this.wakeRetryDelayMs));
    }
  }

  /**
   * Ask whether to wake the suspended agent. "Wake and send" resends the
   * held message with `wake`; Cancel hands the draft back to the composer.
   * The composer stays cleared while the dialog is open, so the draft is
   * restored exactly once, by whichever path ends the send.
   */
  private async offerWake(
    detail: ChatSendDetail,
    offer: WakeOffer,
    conversationKey: string
  ): Promise<void> {
    // The offer may arrive after the user already switched away.
    if (conversationKey !== this.conversationKey) {
      this.returnDraftElsewhere(conversationKey, detail.text);
      return;
    }
    const confirmed = await confirmWake(offer);
    // A conversation switch while the dialog was open must neither deliver
    // the message nor drop the draft into the new conversation's composer.
    if (conversationKey !== this.conversationKey) {
      this.returnDraftElsewhere(conversationKey, detail.text);
      return;
    }
    if (!confirmed) {
      detail.onError?.('Wake cancelled');
      return;
    }
    // The resend saves and clears the reply bar again.
    await this.sendV2(detail, true);
  }

  /**
   * The user switched conversations while a wake send was pending: keep the
   * draft with the conversation it was written in, not the open composer.
   */
  private returnDraftElsewhere(
    conversationKey: string,
    text: string,
    outcomeUnknown = false
  ): void {
    const saved = saveDraftForConversation(conversationKey, text);
    if (outcomeUnknown) {
      // Not "not sent": a wake send whose outcome could not be confirmed
      // may well have been delivered.
      showToast(
        saved
          ? 'Could not confirm whether the message was delivered. It was kept as a draft in its conversation; check there before sending it again.'
          : WAKE_OUTCOME_UNKNOWN_MESSAGE,
        'warning'
      );
      return;
    }
    showToast(
      saved
        ? 'Message not sent: you switched conversations. It was kept as a draft there.'
        : 'Message not sent: you switched conversations.',
      'warning'
    );
  }

  /** Handle default-agent-change from the composer dropdown. */
  private async handleDefaultAgentChange(e: CustomEvent<{ defaultAgent: string }>): Promise<void> {
    const newDefault = e.detail.defaultAgent;
    if (!this.conversationKey || this.isDM) return;
    const currentId = this.fetchId;

    try {
      const body: Record<string, unknown> = {
        defaultAgent: newDefault,
      };
      const res = await apiFetch(
        `/api/v1/chat/topics/${encodeURIComponent(this.conversationKey)}`,
        {
          method: 'PATCH',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify(body),
        }
      );
      // A conversation switch mid-flight makes this response irrelevant: the
      // default agent now belongs to a topic we are no longer showing.
      if (res.ok && currentId === this.fetchId) {
        this.dispatchEvent(
          new CustomEvent('default-agent-changed', {
            detail: { defaultAgent: newDefault },
            bubbles: true,
            composed: true,
          })
        );
      }
    } catch {
      // Non-critical
    }
  }

  // ---------------------------------------------------------------------------
  // Phase-3: Message action handlers
  // ---------------------------------------------------------------------------

  /**
   * Clear the composer's reply context. The composer cannot do this itself —
   * `replyTo` is a property we own and push down, so a local assignment there
   * is overwritten on our next render.
   */
  private handleComposerCancelReply(): void {
    this.composerReplyTo = null;
  }

  /** Clear the composer's edit context. See handleComposerCancelReply. */
  private handleComposerCancelEdit(): void {
    this.composerEditMessage = null;
  }

  /** Handle chat-edit event from the composer. Calls PUT endpoint. */
  private async handleChatEditV2(
    e: CustomEvent<{ messageId: string; text: string }>
  ): Promise<void> {
    const { messageId, text } = e.detail;
    if (!text.trim()) return;

    try {
      const res = await apiFetch(
        `/api/v1/chat/conversations/${encodeURIComponent(this.conversationKey)}/messages/${encodeURIComponent(messageId)}`,
        {
          method: 'PUT',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ content: text }),
        }
      );
      if (!res.ok) {
        const errMsg = await extractApiError(res, 'Failed to edit message');
        this.sendError = errMsg;
      }
      // SSE event will update the message state.
    } catch (err) {
      this.sendError = err instanceof Error ? err.message : 'Failed to edit message';
    }
  }

  /** Handle scroll-to-message from a reply preview click or a choice card's jump link. */
  private handleScrollToMessage(e: CustomEvent<{ messageId: string }>): void {
    // From the starred-only center a reply preview opens its target in the
    // full conversation instead of adding it to the filtered list.
    if (this.filtered) {
      this.exitFilter({ messageId: e.detail.messageId, highlight: true }, true);
      return;
    }
    void this.scrollToMessageById(e.detail.messageId);
  }

  /**
   * A choice card's "Jump to vN": like any jump, except that a replacement
   * this conversation does not have is named as being elsewhere.
   */
  private handleDecisionJump(e: CustomEvent<{ messageId: string }>): void {
    if (this.filtered) {
      this.handleScrollToMessage(e);
      return;
    }
    void this.scrollToMessageById(
      e.detail.messageId,
      true,
      false,
      DECISION_REPLACEMENT_ELSEWHERE_TOAST
    );
  }

  /**
   * A secret-request card's "Jump to vN": scrolls to the replacement card
   * within the current conversation when possible, else opens the standalone
   * `/secret-requests/:messageId` route.
   */
  private handleSecretRequestJump(e: CustomEvent<{ messageId: string }>): void {
    const targetId = e.detail?.messageId;
    if (!targetId) return;
    if (this.filtered) {
      this.handleScrollToMessage(e);
      return;
    }
    void this.jumpToSecretRequest(targetId);
  }

  private async jumpToSecretRequest(targetId: string): Promise<void> {
    const startFetchId = this.fetchId;
    const scrollPromise = this.scrollToMessageById(targetId, true, false, '');
    const jumpSeq = this._jumpSeq;
    await scrollPromise;
    if (this.fetchId !== startFetchId || this._jumpSeq !== jumpSeq) return;
    const found = Boolean(this.shadowRoot?.getElementById(`msg-${targetId}`));
    if (!found) {
      navigateTo(`/secret-requests/${encodeURIComponent(targetId)}`);
    }
  }

  /**
   * A command-request card's "Jump to vN": scrolls to the replacement card
   * within the current conversation when possible, else opens the standalone
   * `/command-requests/:id` route.
   */
  private handleCommandRequestJump(e: CustomEvent<{ messageId: string }>): void {
    const targetId = e.detail?.messageId;
    if (!targetId) return;
    if (this.filtered) {
      this.handleScrollToMessage(e);
      return;
    }
    void this.jumpToCommandRequest(targetId);
  }

  private async jumpToCommandRequest(targetId: string): Promise<void> {
    const startFetchId = this.fetchId;
    const scrollPromise = this.scrollToMessageById(targetId, true, false, '');
    const jumpSeq = this._jumpSeq;
    await scrollPromise;
    if (this.fetchId !== startFetchId || this._jumpSeq !== jumpSeq) return;
    const found = Boolean(this.shadowRoot?.getElementById(`msg-${targetId}`));
    if (!found) {
      navigateTo(`/command-requests/${encodeURIComponent(targetId)}`);
    }
  }

  private unsubscribeDecisionUpdated(): void {
    if (this._unsubscribeDecisionUpdated) {
      this._unsubscribeDecisionUpdated();
      this._unsubscribeDecisionUpdated = null;
    }
  }

  /**
   * SSE handler for chat.decision.updated: patches the row of a loaded
   * prompt (design §4.4).
   */
  private handleDecisionUpdated(data: Partial<DecisionUpdatedEvent>): void {
    if (!data?.messageId || !data.decision) return;
    this.patchMessageDecisions(data.messageId, [data.decision]);
  }

  /** The card's own POST answered: hold its views like an SSE update. */
  private handleDecisionAnswered = (e: CustomEvent<DecisionAnsweredDetail>): void => {
    const { messageId, decisions } = e.detail;
    if (messageId && decisions?.length) this.patchMessageDecisions(messageId, decisions);
  };

  /** Forgets the askers' answerability: the next thread load reads them again. */
  private resetAskerAnswerability(): void {
    this._askerLookupGen++;
    this._askerLookups.clear();
    this._askerUnknownReads.clear();
    if (this.askerAnswerability.size > 0) this.askerAnswerability = new Map();
  }

  /**
   * Reads the answerability of every choice asker not yet looked up for
   * this thread load (design §4.5 step 2). Nothing to read in a read-only
   * thread: every card is blocked there anyway.
   */
  private lookupDecisionAskers(): void {
    if (!decisionsEnabled()) return;
    if (!this.isDM && !this.canPost) return;
    for (const msg of this.messages) {
      const d = msg.decisions?.[0];
      if (!d?.askerAgentId || this._askerLookups.has(d.askerAgentId)) continue;
      this._askerLookups.add(d.askerAgentId);
      const gen = this._askerLookupGen;
      void fetchAskerAnswerability(d.askerAgentId, d.askerAgentName).then((a) => {
        if (gen !== this._askerLookupGen) return;
        if (a.state === 'unknown' && !this._askerUnknownReads.has(d.askerAgentId)) {
          // First failure: allow one more read on the next update.
          this._askerUnknownReads.add(d.askerAgentId);
          this._askerLookups.delete(d.askerAgentId);
        }
        // A 403 the viewer already hit is authoritative over the read.
        if (this.askerAnswerability.get(d.askerAgentId)?.state === 'blocked') return;
        const next = new Map(this.askerAnswerability);
        next.set(d.askerAgentId, a);
        this.askerAnswerability = next;
      });
    }
  }

  /** What a choice prompt's card shows about answering (design §4.5). */
  private answerabilityFor(msg: Message): AskerAnswerability | undefined {
    const d = msg.decisions?.[0];
    if (!d) return undefined;
    if (!this.isDM && !this.canPost) return READ_ONLY_ANSWERABILITY;
    return this.askerAnswerability.get(d.askerAgentId) ?? ANSWERABLE;
  }

  /** Display label of this conversation for a decision card's dismiss dialog. */
  private get decisionConversationLabel(): string {
    if (this.isDM || this.conversationKey.startsWith('dm:')) return 'your DM';
    const name = this.threadName.trim();
    if (!name) return '';
    return name.startsWith('#') ? name : `#${name}`;
  }

  /**
   * A card's answer was refused with 403 (design §4.5 step 3):
   * chat_post_denied makes the thread read-only, message_denied blocks
   * every prompt of that asker.
   */
  private handleDecisionAnswerDenied = (e: CustomEvent<DecisionAnswerDeniedDetail>): void => {
    const { askerAgentId, code, reason, answerability } = e.detail;
    if (answerability.readOnly) {
      this.canPost = false;
      this.postDeniedReason = reason === 'token_scope' ? 'token_scope' : 'read_only';
      return;
    }
    if (code === 'message_denied' && askerAgentId) {
      const next = new Map(this.askerAnswerability);
      next.set(askerAgentId, answerability);
      this.askerAnswerability = next;
    }
  };

  /**
   * Replaces decision rows of a loaded prompt (design §4.4): an update for
   * a message not loaded is ignored, history carries its current state.
   */
  private patchMessageDecisions(messageId: string, incoming: DecisionView[]): void {
    const msg = this.messageMap.get(messageId);
    if (!msg?.decisions) return;
    const next = patchDecisions(msg.decisions, incoming);
    if (next === msg.decisions) return;
    const updated: Message = { ...msg, decisions: next };
    this.messageMap.set(messageId, updated);
    this.messages = this.messages.map((m) => (m.id === messageId ? updated : m));
  }

  /** SSE handler for message-edited events. */
  private handleV2MessageEdited(e: Event): void {
    const detail = (e as CustomEvent).detail as
      | ({
          data?: {
            conversationKey?: string;
            messageId?: string;
            content?: string;
            editedAt?: string;
          };
        } & { conversationKey?: string; messageId?: string; content?: string; editedAt?: string })
      | undefined;
    // stateManager wraps SSE payloads as { state, data }; unwrap like handleV2ChatMessage.
    const eventData = detail?.data ?? detail;
    if (!eventData || eventData.conversationKey !== this.conversationKey) return;

    const messageId = eventData.messageId;
    const content = eventData.content;
    const editedAt = eventData.editedAt;
    if (!messageId) return;

    // Update the message in messageMap.
    const msg = this.messageMap.get(messageId);
    if (msg) {
      msg.msg = content ?? msg.msg;
      // Update the extension map.
      const ext = this.v2MessageExtMap.get(messageId) || {};
      if (editedAt) ext.editedAt = editedAt;
      this.v2MessageExtMap.set(messageId, ext);
      // Force re-render by cloning messages array.
      this.messages = [...this.messages];
      if (this.filtered) void this.refreshFilteredWindow();
    }
  }

  /** Whether `msg` has been soft-deleted. */
  private isMessageDeleted(msg: Message): boolean {
    return Boolean(
      this.v2MessageExtMap.get(msg.id)?.deletedAt || (msg as { deletedAt?: string }).deletedAt
    );
  }

  /** Whether the viewer can add or remove reactions on `msg`. */
  private canReactToMessage(msg: Message): boolean {
    if (!chatReactionsEnabled()) return false;
    if (!this.isDM && !this.canReact) return false;
    if (this.isMessageDeleted(msg)) return false;
    if (this._pendingIdempotencyKeys.has(msg.id)) return false;
    return true;
  }

  /** Toggle an emoji reaction on `msg` via the thread reactions store. */
  private toggleMessageReaction(msg: Message, emoji: string): void {
    if (!this.canReactToMessage(msg)) return;
    const conversationId = msg.conversationId || this.canonicalConversationId;
    if (!conversationId) return;
    const userId = this.selfUserId();
    const selfMember = userId ? this.members.find((m) => m.id === userId) : undefined;
    const actor = userId
      ? { id: userId, name: selfMember?.name || selfMember?.email || 'You' }
      : undefined;
    void this.reactionsStore.toggle({
      conversationId,
      messageId: msg.id,
      emoji,
      ...(actor ? { actor } : {}),
      onChange: () => this.requestUpdate(),
    });
  }

  /** Handle an emoji reaction toggle from a `<scion-chat-message>` chip or picker. */
  private handleReactionToggle(
    e: CustomEvent<{ messageId: string; emoji: string }>,
    msg: Message
  ): void {
    e.stopPropagation();
    this.toggleMessageReaction(msg, e.detail.emoji);
  }

  /** SSE handler for message-deleted events. */
  private handleV2MessageDeleted(e: Event): void {
    const detail = (e as CustomEvent).detail as
      | ({ data?: { conversationKey?: string; messageId?: string; deletedAt?: string } } & {
          conversationKey?: string;
          messageId?: string;
          deletedAt?: string;
        })
      | undefined;
    // stateManager wraps SSE payloads as { state, data }; unwrap like handleV2ChatMessage.
    const eventData = detail?.data ?? detail;
    if (!eventData || eventData.conversationKey !== this.conversationKey) return;

    const messageId = eventData.messageId;
    const deletedAt = eventData.deletedAt;
    if (!messageId) return;

    // Update the extension map with deletedAt.
    const ext = this.v2MessageExtMap.get(messageId) || {};
    if (deletedAt) ext.deletedAt = deletedAt;
    this.v2MessageExtMap.set(messageId, ext);
    // A deleted message shows no artifact refs, so it no longer keeps the
    // could-not-load notice up.
    this._artifactRefsUnavailable.delete(messageId);
    // Its stars are gone too: drop the indicator without a request.
    this.stars.evict(messageId);
    // Soft-delete clears reactions atomically on the server; drop locally too.
    this.reactionsStore.delete(messageId);
    if (this.filtered && this.messageMap.has(messageId)) {
      // A deleted message leaves the starred-only center at once.
      this.messageMap.delete(messageId);
      this.messages = this.messages.filter((m) => m.id !== messageId);
      void this.refreshFilteredWindow();
      return;
    }
    // Force re-render.
    this.messages = [...this.messages];
  }

  /** SSE handler for live message-reactions events (design §3.5). */
  private handleV2MessageReactions(e: Event): void {
    if (!chatReactionsEnabled()) return;
    const detail = (e as CustomEvent).detail as
      | ({ data?: Partial<ChatMessageReactionsEvent> } & Partial<ChatMessageReactionsEvent>)
      | undefined;
    // stateManager wraps SSE payloads as { state, data }; unwrap like handleV2ChatMessage.
    const eventData = detail?.data ?? detail;
    if (!eventData || !eventData.messageId) return;

    const keyMatch =
      Boolean(eventData.conversationKey) && eventData.conversationKey === this.conversationKey;
    const idMatch =
      !eventData.conversationKey &&
      Boolean(eventData.conversationId) &&
      Boolean(this.canonicalConversationId) &&
      eventData.conversationId === this.canonicalConversationId;
    if (!keyMatch && !idMatch) return;
    if (typeof eventData.rev !== 'number' || !eventData.reactions) return;
    if (!this.messageMap.has(eventData.messageId)) return;

    const changed = this.reactionsStore.applyLiveEvent(
      eventData as ChatMessageReactionsEvent,
      this.selfUserId(),
      () => this.requestUpdate()
    );
    if (changed) {
      this.requestUpdate();
    }
  }

  /** Check if any agent has sent a message after the given message. */
  private hasAgentReplyAfter(msg: Message): boolean {
    const msgIdx = this.messages.indexOf(msg);
    if (msgIdx < 0) return false;
    for (let i = msgIdx + 1; i < this.messages.length; i++) {
      if (this.isSenderAgent(this.messages[i])) {
        return true;
      }
    }
    return false;
  }

  /**
   * The ID of the last message eligible to become the read watermark: skips
   * messages still keyed by their optimistic-send idempotency key (no SSE
   * echo or HTTP ack yet). That temporary ID names no persisted message —
   * POSTing it would advance the watermark to an ID the server (and every
   * other client) cannot resolve, and if the send is slow (e.g.
   * sendAgentRouted waiting on agent dispatch) or the SSE connection is
   * degraded, the 1s/500ms/2s timers below can fire before reconciliation
   * replaces it. Returns '' if every message is still pending.
   */
  private lastReadableMessageId(): string {
    for (let i = this.messages.length - 1; i >= 0; i--) {
      const id = this.messages[i].id;
      if (!this._pendingIdempotencyKeys.has(id)) return id;
    }
    return '';
  }

  /** Advance the read watermark if conditions are met. */
  private maybeAdvanceReadWatermark(): void {
    // The starred-only center omits messages: reading it reads nothing.
    if (this.filtered) return;
    if (!this.isV2 || !this._tabFocused || !this.pinnedToBottom) return;
    if (this._autoAdvanceSuppressed) return;
    if (this.messages.length === 0) return;

    // Debounce
    if (this._readDebounceTimer) clearTimeout(this._readDebounceTimer);
    this._readDebounceTimer = setTimeout(() => {
      this._readDebounceTimer = null;
      // Re-check: suppression can arrive after this callback is scheduled
      // but before it fires — a message arms this 1s debounce, then
      // mark-unread lands mid-flight. suppressAutoAdvance already clears an
      // in-flight timer synchronously when that is how suppression arrives,
      // so this guard is belt-and-braces for that path (there is no "queued
      // before the clear" race in single-threaded JS) and load-bearing only
      // if suppression is ever set some other way, without going through
      // suppressAutoAdvance.
      if (this._autoAdvanceSuppressed) return;
      const messageId = this.lastReadableMessageId();
      if (messageId) {
        void this.advanceReadWatermark(messageId);
      }
    }, 1000);
  }

  private async advanceReadWatermark(messageId: string): Promise<void> {
    // The watermark only moves forward and the scroll/focus triggers fire far
    // more often than it changes; re-POSTing the same ID would also re-fan the
    // read-state event out to the peer for nothing.
    if (!messageId || messageId === this._lastAdvancedMessageId) return;
    if (this.filtered) return;
    // Defence in depth: callers already filter these out via
    // lastReadableMessageId(), but never let an optimistic temp ID reach the
    // network regardless of caller.
    if (this._pendingIdempotencyKeys.has(messageId)) return;
    this._lastAdvancedMessageId = messageId;

    // Pin both to the conversation this POST is for: a switch mid-flight makes
    // the response belong to a thread we are no longer showing.
    const currentId = this.fetchId;
    const conversationKey = this.conversationKey;

    try {
      // Field name must match the server contract in handleConversationRead.
      const res = await apiFetch(
        `/api/v1/chat/conversations/${encodeURIComponent(conversationKey)}/read`,
        {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ messageId }),
        }
      );
      if (currentId !== this.fetchId) return;

      if (!res.ok) {
        // Let the next trigger retry: the watermark did not actually move.
        this._lastAdvancedMessageId = '';
        console.warn('Failed to update read state:', res.status);
        return;
      }

      // The rail and the DM list own their own unread badges and have no way
      // to learn the watermark moved — tell them.
      this.dispatchEvent(
        new CustomEvent('read-state-updated', {
          detail: { conversationKey, messageId },
          bubbles: true,
          composed: true,
        })
      );
    } catch {
      // Non-critical
      if (currentId === this.fetchId) {
        this._lastAdvancedMessageId = '';
      }
    }
  }

  // ---------------------------------------------------------------------------
  // Scroll handling
  // ---------------------------------------------------------------------------

  private handleScroll(e: Event): void {
    const el = e.target as HTMLElement;

    // Any scroll not caused by our own anchor write is the user taking over —
    // stop re-anchoring to the unread divider immediately. A genuine user
    // scroll landing in the very same frame as our write is still detected:
    // `_applyingUnreadAnchor` is true for that whole frame, but the resulting
    // scrollTop then disagrees with the value we just wrote.
    // Before the first anchor write there is nothing to take over from: a
    // scroll event then is the one the history render's bottom pin queued.
    if (
      this._unreadAnchorActive &&
      !this._unreadAnchorPending &&
      (!this._applyingUnreadAnchor || el.scrollTop !== this._unreadAnchorWrittenScrollTop)
    ) {
      this.deactivateUnreadAnchor();
    }

    const distFromBottom = distanceFromBottom(el);
    // With no earlier position to compare against, any distance counts as
    // the reader having moved away, as before.
    const sameScroller = this._lastScrollEl === el;
    const movedUp = !sameScroller || el.scrollTop < this._lastScrollTop - 1;
    // At the very bottom, or while not pinned, the offset is the new
    // reference, including when the list shrank and pulled it up. Otherwise
    // it only ever rises, so small upward steps accumulate against where the
    // pinned reader started.
    this._lastScrollTop =
      !sameScroller || distFromBottom <= 1 || !this.pinnedToBottom
        ? el.scrollTop
        : Math.max(this._lastScrollTop, el.scrollTop);
    this._lastScrollEl = el;
    this.pinnedToBottom = pinnedAfterScroll(
      this.pinnedToBottom,
      distFromBottom,
      movedUp,
      this._unreadAnchorActive || this._jumpScrollCleanup !== null || this.viewingAroundMessage
    );
    this.scheduleScrollAnchorCapture();

    // A tap-opened (or right-clicked) context menu is positioned at a fixed
    // viewport point: a user scroll dismisses it rather than leave it
    // stranded, and any other scroll moves it with its message
    // (followMenuAnchor). The mobile sheet is not anchored to the message,
    // so it stays open (a new message arriving scrolls the list underneath).
    if ((this.contextMenuMessage || this.contextMenuAgent) && !this.contextMenuAsSheet) {
      this.followMenuAnchor(el);
    }

    // Load older messages when scrolled near top
    if (
      el.scrollTop < SCROLL_TOP_THRESHOLD &&
      !this.loadingOlder &&
      this.hasOlderMessages &&
      this.nextCursor
    ) {
      if (this.isV2) {
        void this.loadOlderMessagesV2(el);
      } else {
        void this.loadOlderMessages(el);
      }
    }

    // Advance read watermark in v2 mode
    if (this.pinnedToBottom) {
      this.maybeAdvanceReadWatermark();
    }
  }

  private async loadOlderMessages(scrollEl: HTMLElement): Promise<void> {
    this.loadingOlder = true;
    const prevScrollHeight = scrollEl.scrollHeight;

    try {
      await this.fetchHistory(this.nextCursor || undefined);
    } catch {
      // Silently fail for older messages
    } finally {
      this.loadingOlder = false;
      // Preserve scroll position after prepending
      await this.updateComplete;
      const newScrollHeight = scrollEl.scrollHeight;
      scrollEl.scrollTop += newScrollHeight - prevScrollHeight;
    }
  }

  private async loadOlderMessagesV2(scrollEl: HTMLElement): Promise<void> {
    const loadId = this.fetchId;
    const jumpSeq = this._jumpSeq;
    // A jump that started after this load replaced the view with the page
    // around its target: this older page is not contiguous with it.
    const jumpedSince = (): boolean => jumpSeq !== this._jumpSeq;
    this.loadingOlder = true;
    const prevScrollHeight = scrollEl.scrollHeight;

    try {
      await this.fetchHistoryV2(this.nextCursor || undefined, () => !jumpedSince());
    } catch {
      // Silently fail for older messages
    } finally {
      // After a switch, the spinner and the height delta belong to the
      // conversation the user left.
      if (loadId === this.fetchId) {
        this.loadingOlder = false;
        await this.updateComplete;
        // No scroll correction after a jump took over the view, or while a
        // jump's smooth scroll is still settling: a scrollTop write would
        // cancel that scroll, and its settle check corrects the landing.
        if (!jumpedSince() && this._jumpScrollCleanup === null) {
          const newScrollHeight = scrollEl.scrollHeight;
          scrollEl.scrollTop += newScrollHeight - prevScrollHeight;
        }
      }
    }
  }

  /** Whether the user is typing (or has a draft) in this thread's composer. */
  get isComposing(): boolean {
    const composer = this.shadowRoot?.querySelector('scion-chat-composer') as
      | import('./chat-composer.js').ScionChatComposer
      | null;
    return composer?.isComposing ?? false;
  }

  /**
   * The current scroll position as an anchor, for a chat page that is about
   * to be destroyed to hand on to its replacement. Null until the thread has
   * been scrolled (programmatically or by the user) at least once.
   */
  get scrollAnchor(): ChatScrollAnchor | null {
    const anchor = this._scrollAnchor;
    if (!anchor || anchor.conversationKey !== this.conversationKey) return null;
    const { messageFilter: _ignored, ...rest } = anchor;
    return this.filtered ? { ...rest, messageFilter: 'starred' } : rest;
  }

  private scheduleScrollAnchorCapture(): void {
    if (this._scrollAnchorRaf !== null) return;
    this._scrollAnchorRaf = requestAnimationFrame(() => {
      this._scrollAnchorRaf = null;
      this.captureScrollAnchor();
    });
  }

  private cancelScrollAnchorCapture(): void {
    if (this._scrollAnchorRaf === null) return;
    cancelAnimationFrame(this._scrollAnchorRaf);
    this._scrollAnchorRaf = null;
  }

  /** Record the topmost visible message and its offset from the top edge. */
  private captureScrollAnchor(): void {
    if (!this.isV2) return;
    const scrollEl = this.shadowRoot?.querySelector('.messages-scroll') as HTMLElement | null;
    if (!scrollEl) return;
    const containerRect = scrollEl.getBoundingClientRect();
    // Hidden (e.g. the outlet is hidden behind the terminal view): layout
    // reads are all zero and would overwrite a good anchor with nonsense.
    if (containerRect.height === 0) return;
    const rows = scrollEl.querySelectorAll<HTMLElement>('scion-chat-message[id^="msg-"]');
    const row = findTopVisibleRow(
      rows.length,
      (i) => {
        const el = rows[i];
        const rect = el.getBoundingClientRect();
        return { id: el.id.slice('msg-'.length), top: rect.top, bottom: rect.bottom };
      },
      containerRect.top
    );
    this._scrollAnchor = {
      conversationKey: this.conversationKey,
      pinnedToBottom: this.pinnedToBottom,
      messageId: row?.id ?? '',
      offset: row ? row.top - containerRect.top : 0,
    };
  }

  /**
   * The restore anchor for this conversation, once; null otherwise. Taking
   * it fires `scroll-restore-consumed` so the page stops offering it: a
   * thread element re-created later (closing search re-mounts it) must not
   * restore a position the user has long since moved on from.
   */
  private takeRestoreScrollAnchor(): ChatScrollAnchor | null {
    const anchor = this.restoreScrollAnchor;
    if (!anchor || anchor === this._usedRestoreAnchor) return null;
    if (anchor.conversationKey !== this.conversationKey) return null;
    // A position is only restored under the filter it was taken under.
    if ((anchor.messageFilter ?? '') !== this.messageFilter) return null;
    this._usedRestoreAnchor = anchor;
    this.dispatchEvent(
      new CustomEvent<ChatScrollAnchor>('scroll-restore-consumed', { detail: anchor })
    );
    return anchor;
  }

  /**
   * Put the view back where a previous instance left it: at the bottom when
   * it was following new messages, otherwise with the anchor message at the
   * same offset — loading the history around it first if the latest page
   * does not include it. Falls back to the bottom if the message is gone.
   */
  private async restoreScrollPosition(anchor: ChatScrollAnchor): Promise<void> {
    const jumpSeq = this._jumpSeq;
    // Until a real capture replaces it, the restore target is this thread's
    // position: leaving while the restore is still loading (slow network)
    // must hand it on rather than lose it. Seeded here, not where the anchor
    // is taken, so an anchor used up by a jump is never handed on.
    this._scrollAnchor ??= { ...anchor };
    if (anchor.pinnedToBottom || !anchor.messageId) {
      this.pinnedToBottom = true;
      this.scrollToBottomAfterRender();
      return;
    }
    const fetchId = this.fetchId;
    // Not following the bottom: keep late loads (inter-agent exchanges)
    // from auto-scrolling down while the anchor is being located.
    this.pinnedToBottom = false;
    await this.updateComplete;
    let msgEl = this.shadowRoot?.getElementById(`msg-${anchor.messageId}`) ?? null;
    if (!msgEl) {
      await this.fetchAroundMessage(anchor.messageId, () => jumpSeq === this._jumpSeq);
      await this.updateComplete;
      msgEl = this.shadowRoot?.getElementById(`msg-${anchor.messageId}`) ?? null;
    }
    // Superseded by a thread switch or an explicit jump (e.g. a search
    // result in this conversation) made while the anchor was being located.
    if (fetchId !== this.fetchId || jumpSeq !== this._jumpSeq) return;
    if (!msgEl) {
      this.pinnedToBottom = true;
      this.scrollToBottomAfterRender();
      return;
    }
    const target = msgEl;
    /** Write the anchor's scrollTop; returns it as read back, or null. */
    const apply = (): number | null => {
      const scrollEl = this.shadowRoot?.querySelector('.messages-scroll') as HTMLElement | null;
      if (!scrollEl || !target.isConnected) return null;
      const containerRect = scrollEl.getBoundingClientRect();
      if (containerRect.height === 0) return null; // hidden: no layout to read
      scrollEl.scrollTop = scrollTopForAnchor(
        scrollEl.scrollTop,
        target.getBoundingClientRect().top,
        containerRect.top,
        anchor.offset
      );
      return scrollEl.scrollTop;
    };
    const written = apply();
    if (written !== null) this.watchRestoreSettle(apply, written);
  }

  /**
   * Rows can keep arriving or resizing for a moment after a restore (late
   * markdown, fonts, an agent DM's inter-agent exchanges loading), which
   * would drift the view off the anchor. Re-apply it on every resize of the
   * list for `RESTORE_SETTLE_MS`, stopping early the moment the user scrolls
   * (seen as `scrollTop` moving more than `RESTORE_SCROLL_TOLERANCE_PX`
   * from the value last written).
   */
  private watchRestoreSettle(apply: () => number | null, written: number): void {
    this.cancelRestoreSettleWatch();
    const list = this.shadowRoot?.querySelector('.messages-list');
    if (!list || typeof ResizeObserver === 'undefined') return;
    let last = written;
    const observer = new ResizeObserver(() => {
      const scrollEl = this.shadowRoot?.querySelector('.messages-scroll') as HTMLElement | null;
      if (!scrollEl || Math.abs(scrollEl.scrollTop - last) > RESTORE_SCROLL_TOLERANCE_PX) {
        this.cancelRestoreSettleWatch();
        return;
      }
      const next = apply();
      if (next !== null) last = next;
    });
    observer.observe(list);
    const timer = setTimeout(() => this.cancelRestoreSettleWatch(), RESTORE_SETTLE_MS);
    this._restoreSettleCleanup = (): void => {
      observer.disconnect();
      clearTimeout(timer);
    };
  }

  private cancelRestoreSettleWatch(): void {
    const cleanup = this._restoreSettleCleanup;
    this._restoreSettleCleanup = null;
    cleanup?.();
  }

  private scrollToBottom(): void {
    // A bottom-anchor scroll (autoscroll on new message, "Jump to latest")
    // supersedes any pending jump-to-message re-check — don't let a stale
    // correction yank the view back up once we've moved on.
    this.cancelJumpScrollWatch();
    const scrollEl = this.shadowRoot?.querySelector('.messages-scroll') as HTMLElement | null;
    if (scrollEl) {
      scrollEl.scrollTop = scrollEl.scrollHeight;
    }
  }

  /**
   * Scroll to the newest message once the pending render has committed.
   *
   * scrollToBottom() reads scrollHeight synchronously, so calling it directly
   * after a load reads the height of the still-empty (or stale) container and
   * leaves the user parked at the top of the real list (#1028). Awaiting
   * updateComplete lets Lit commit the newly loaded messages first.
   *
   * The deferred scroll respects pinnedToBottom: if the user scrolled away
   * while the load was in flight, it is skipped rather than yanking them back.
   *
   * updateComplete rejects when a reactive update throws, so the chain is
   * caught: a failed render should not also surface as an unhandled rejection,
   * and there is nothing to scroll to in that case anyway.
   */
  private scrollToBottomAfterRender(): void {
    void this.updateComplete
      .then(() => {
        if (!this.pinnedToBottom) return;
        this.scrollToBottom();
      })
      .catch(() => {});
  }

  private async handleJumpToLatest(): Promise<void> {
    // "Jump to latest" is explicit programmatic navigation too — same
    // precedence over the open-time unread anchor as scrollToMessageById.
    this.deactivateUnreadAnchor();
    if (this.viewingAroundMessage) {
      this.messageMap.clear();
      this.v2DeletedAgentIds.clear();
      this.messages = [];
      this.v2AttachmentMap.clear();
      this.v2ArtifactMap.clear();
      this._artifactRefsUnavailable.clear();
      this.v2MessageExtMap.clear();
      this.v2ReplyPreviewMap.clear();
      this.nextCursor = null;
      this.hasOlderMessages = true;
      this.retentionPurgedBefore = null;
      this.pinnedToBottom = true;

      try {
        // Switched away meanwhile: the new conversation keeps its own view.
        if (!(await this.fetchHistoryV2())) return;
        this.viewingAroundMessage = false;
      } catch (err) {
        this.error = err instanceof Error ? err.message : 'Failed to load messages';
        this.pinnedToBottom = false;
        return;
      }
    }

    this.pinnedToBottom = true;
    this.scrollToBottomAfterRender();
  }

  /**
   * Parse `#msg-{id}` from the URL hash.
   * Returns the message ID or empty string if no match.
   */
  private parseMessageHash(): string {
    const hash = window.location.hash;
    const match = hash.match(/^#msg-(.+)$/);
    return match ? decodeURIComponent(match[1]) : '';
  }

  /**
   * Bumped by every jump to a message (search, reply, deep link, a star):
   * a caller that resolves a target first can tell whether a newer jump
   * happened meanwhile.
   */
  get jumpSequence(): number {
    return this._jumpSeq;
  }

  /**
   * Scroll to a specific message by ID, with optional highlight animation.
   * Can be called externally (e.g. from search navigation on same conversation).
   * `unavailableToast` is what a message this conversation does not have
   * shows (see fetchAroundMessage).
   */
  async scrollToMessageById(
    messageId: string,
    highlight = true,
    focus = false,
    unavailableToast: string = MESSAGE_UNAVAILABLE_TOAST
  ): Promise<void> {
    // Explicit programmatic navigation (search-jump, reply-jump, deep link)
    // takes precedence over the open-time unread anchor (rule 5). Without
    // this, a same-thread search-jump made inside the anchor window is
    // overridden the moment content resizes and the ResizeObserver re-anchors
    // to the divider (R1).
    this.deactivateUnreadAnchor();
    // It also outranks a restored position: use the anchor up if the load
    // has not taken it yet, and stop a restore that is still in flight.
    this.takeRestoreScrollAnchor();
    const jumpSeq = ++this._jumpSeq;
    const fetchId = this.fetchId;
    // A newer jump, or leaving the conversation, supersedes this one.
    const isCurrent = () => jumpSeq === this._jumpSeq && fetchId === this.fetchId;
    this.cancelRestoreSettleWatch();
    await this.updateComplete;
    if (!isCurrent()) return;

    // Looked up after the target: while the initial load is still running
    // the thread shows a spinner, not the scroll container.
    let msgEl = this.shadowRoot?.getElementById(`msg-${messageId}`) ?? null;
    if (!msgEl) {
      await this.fetchAroundMessage(messageId, isCurrent, unavailableToast);
      await this.updateComplete;
      if (!isCurrent()) return;
      msgEl = this.shadowRoot?.getElementById(`msg-${messageId}`) ?? null;
    }
    const scrollEl = this.shadowRoot?.querySelector('.messages-scroll') as HTMLElement | null;
    if (!msgEl || !scrollEl) {
      this.handOpenScrollBack();
      return;
    }
    this._openScrollDeferred = false;
    this._landedJumpSeq = jumpSeq;

    const align: ScrollLogicalPosition = 'center';
    const containerRect = scrollEl.getBoundingClientRect();
    const targetRect = msgEl.getBoundingClientRect();
    // A jump that can't move the scroll position — the target is already in
    // view, or reaching it is clamped at an end of the thread (the common
    // reply-jump-while-pinned-to-bottom case) — never fires `scrollend`.
    // Arming the watcher anyway would leave it pending until the user's next
    // unrelated scroll, which it would then wrongly "correct" (review R1).
    const willScroll =
      !isJumpTargetInView(containerRect, targetRect) &&
      !isJumpScrollClamped(scrollEl, containerRect, targetRect);

    msgEl.scrollIntoView({ behavior: prefersReducedMotion() ? 'auto' : 'smooth', block: align });
    if (focus) {
      focusArrivedMessage(msgEl);
      if (this.starsActive) this.setActiveActions(messageId);
    }
    if (willScroll) {
      // A large layout shift mid-scroll (image load, late markdown,
      // attachment height) can leave the target off screen because the
      // smooth scroll's destination was computed when it started. Re-check
      // once it settles and correct if needed (#1749 review).
      this.watchJumpScrollSettle(scrollEl, messageId, align);
    } else {
      // Nothing to watch, but a previous jump's watcher — now superseded —
      // must still be torn down.
      this.cancelJumpScrollWatch();
    }
    if (highlight) {
      msgEl.classList.add('permalink-highlight');
      setTimeout(() => msgEl?.classList.remove('permalink-highlight'), 2000);
    }
  }

  /**
   * A jump that found no target gives the open-time scroll back: to the
   * initial load if it is still running, else straight to the bottom if the
   * load already left the view to this jump. Either way a later load (a
   * Retry after a failed one) no longer counts this jump as started.
   * Nothing to hand back once an earlier jump has landed since the open:
   * the view stays on it.
   */
  private handOpenScrollBack(): void {
    if (this._landedJumpSeq > this._jumpSeqAtOpen) return;
    this._jumpSeqAtOpen = this._jumpSeq;
    if (!this.loading && this._openScrollDeferred) {
      this._openScrollDeferred = false;
      this.pinnedToBottom = true;
      this.scrollToBottomAfterRender();
    }
  }

  /** Cancel any pending jump-to-message scrollend re-check. Idempotent. */
  private cancelJumpScrollWatch(): void {
    const cleanup = this._jumpScrollCleanup;
    this._jumpScrollCleanup = null;
    cleanup?.();
  }

  /**
   * Whether the `scrollend` event is supported in the current runtime.
   * Feature-detected on `window` (a single browser-wide capability, not a
   * per-element one) rather than on the scroll container: `onscrollend` is a
   * statically-known property of `HTMLElement` in our TS lib target, so
   * branching on `'onscrollend' in scrollEl` and then continuing to use
   * `scrollEl` would let TS narrow the fallback branch to `never`.
   *
   * A method (not an inlined check) so tests can stub the older-Safari path
   * without needing to fight jsdom/happy-dom's global handler properties.
   */
  private supportsScrollEndEvent(): boolean {
    return typeof window !== 'undefined' && 'onscrollend' in window;
  }

  /**
   * After starting a smooth jump-to-message scroll, wait for it to settle and
   * verify the target actually landed in view. If a mid-scroll layout shift
   * moved it, re-issue the scroll and check again, capped at
   * `JUMP_SCROLL_MAX_RECHECKS` so a target that can never settle (e.g. content
   * still streaming in) doesn't loop forever.
   *
   * "Settled" is detected via the `scrollend` event where supported. Older
   * Safari has no `scrollend`, so this falls back to polling `scrollTop` for
   * `JUMP_SCROLL_SETTLE_STABLE_MS` of no movement. Both paths, and the whole
   * watch, are additionally bounded by `JUMP_SCROLL_IDLE_TIMEOUT_MS` of
   * inactivity (no `scroll` event and no `scrollend`), restarted on every
   * `scroll`, plus a `JUMP_SCROLL_HARD_CAP_MS` backstop — a scroll that never
   * settles, or never scrolls at all, must not leave the watcher armed
   * indefinitely (review R1, R4).
   *
   * Cancelled by any subsequent manual scroll (wheel, touch, a scrollbar
   * grab/middle-click via `pointerdown`, or a scroll-relevant `keydown`
   * anywhere in the document — not just on the scroll container, since focus
   * often isn't there, and ignoring the same keys typed into an editable
   * field like the composer, review N3, or inside the open message menu),
   * another jump (scrollToMessageById
   * re-entry, or scrollToBottom for "Jump to latest" / autoscroll), or
   * thread switch/disconnect — never yanks the user back to a target they've
   * since scrolled away from on purpose.
   */
  private watchJumpScrollSettle(
    scrollEl: HTMLElement,
    messageId: string,
    align: ScrollLogicalPosition
  ): void {
    // Only one jump's re-check is ever pending at a time.
    this.cancelJumpScrollWatch();

    let recheckCount = 0;
    let pollTimer: ReturnType<typeof setTimeout> | null = null;
    let scrollEndListener: (() => void) | null = null;
    let idleTimer: ReturnType<typeof setTimeout> | null = null;
    let hardCapTimer: ReturnType<typeof setTimeout> | null = null;

    const onManualScroll = (): void => cleanup();
    const manualScrollEvents: Array<keyof HTMLElementEventMap> = [
      'wheel',
      'touchstart',
      'pointerdown',
    ];
    const onManualKeydown = (e: KeyboardEvent): void => {
      if (!JUMP_SCROLL_CANCEL_KEYS.has(e.key)) return;
      // Space and the arrow keys are ordinary typing in the composer (or any
      // other editable field), not a scroll gesture there — even though
      // they're in JUMP_SCROLL_CANCEL_KEYS for the document-wide case (review
      // N3).
      if (isEditableKeydownTarget(e.composedPath()[0])) return;
      // Keys inside the open message menu move between its items.
      if (isInOpenMenu(e)) return;
      cleanup();
    };
    // Not a cancel signal — Chromium fires `scroll` every frame of the
    // programmatic smooth scroll too — but activity all the same, so it
    // pushes the idle timeout back out (review R4).
    const onScrollActivity = (): void => scheduleIdleTimeout();

    const removeManualScrollListeners = (): void => {
      for (const type of manualScrollEvents) {
        scrollEl.removeEventListener(type, onManualScroll);
      }
      scrollEl.removeEventListener('scroll', onScrollActivity);
      document.removeEventListener('keydown', onManualKeydown, { capture: true });
    };

    const cleanup = (): void => {
      if (this._jumpScrollCleanup !== cleanup) return;
      this._jumpScrollCleanup = null;
      removeManualScrollListeners();
      if (scrollEndListener) {
        scrollEl.removeEventListener('scrollend', scrollEndListener);
        scrollEndListener = null;
      }
      if (pollTimer !== null) {
        clearTimeout(pollTimer);
        pollTimer = null;
      }
      if (idleTimer !== null) {
        clearTimeout(idleTimer);
        idleTimer = null;
      }
      if (hardCapTimer !== null) {
        clearTimeout(hardCapTimer);
        hardCapTimer = null;
      }
    };
    this._jumpScrollCleanup = cleanup;

    // Idle timeout (review R4): restarted on every `scroll` event, so a long
    // smooth scroll (which fires `scroll` every frame) stays watched for
    // however long it actually takes, instead of being torn down by a fixed
    // deadline before Chromium's `scrollend` fires. If no `scroll` and no
    // `scrollend` arrive within the window — the jump produced no scroll to
    // begin with, e.g. missed by the pre-scroll check — it fires and cleans
    // up, faster than the old fixed deadline did.
    const scheduleIdleTimeout = (): void => {
      if (idleTimer !== null) clearTimeout(idleTimer);
      idleTimer = setTimeout(() => cleanup(), JUMP_SCROLL_IDLE_TIMEOUT_MS);
    };

    for (const type of manualScrollEvents) {
      scrollEl.addEventListener(type, onManualScroll, { passive: true });
    }
    scrollEl.addEventListener('scroll', onScrollActivity, { passive: true });
    // Captured on `document`, not `scrollEl`: after clicking a message,
    // focus commonly lands on `<body>`, so a PageUp/PageDown/arrow `keydown`
    // never reaches scrollEl even though Chromium still scrolls it.
    document.addEventListener('keydown', onManualKeydown, { capture: true });

    // Hard cap (review R4): a generous backstop against a scroller that
    // never goes idle, so `scroll` events alone can't keep this watch armed
    // forever. The idle timeout above is what bounds the normal cases.
    hardCapTimer = setTimeout(() => cleanup(), JUMP_SCROLL_HARD_CAP_MS);

    const checkAndMaybeRescroll = (): void => {
      if (this._jumpScrollCleanup !== cleanup) return; // already cancelled
      const targetEl = this.shadowRoot?.getElementById(`msg-${messageId}`) ?? null;
      if (!targetEl) {
        cleanup();
        return;
      }
      const containerRect = scrollEl.getBoundingClientRect();
      const targetRect = targetEl.getBoundingClientRect();
      if (isJumpTargetInView(containerRect, targetRect)) {
        cleanup();
        return;
      }
      recheckCount++;
      if (recheckCount > JUMP_SCROLL_MAX_RECHECKS) {
        cleanup();
        return;
      }
      // Instant for the correction: it's already off screen, and stacking
      // another smooth animation only widens the window for a second shift.
      targetEl.scrollIntoView({ behavior: 'auto', block: align });
      scheduleSettleWait();
    };

    const scheduleSettleWait = (): void => {
      // Restart the idle window for this leg of the wait (the initial scroll,
      // or a re-check's corrective one): a fresh scrollIntoView here may or
      // may not itself produce `scroll` events, so don't rely solely on a
      // stale timer from an earlier leg.
      scheduleIdleTimeout();
      if (this.supportsScrollEndEvent()) {
        // Removed manually (also on cleanup) rather than `{ once: true }`:
        // cleanup() needs to be able to remove a still-pending listener
        // either way, so `once` would just be a second, redundant mechanism.
        // Bound to a local `const` (rather than reading back the mutable
        // `scrollEndListener` field) so TS narrows it to `() => void` here
        // without an `as EventListener` assertion.
        const listener = (): void => {
          scrollEl.removeEventListener('scrollend', listener);
          scrollEndListener = null;
          checkAndMaybeRescroll();
        };
        scrollEndListener = listener;
        scrollEl.addEventListener('scrollend', listener);
        return;
      }
      // Fallback: poll scrollTop until it's stable for
      // JUMP_SCROLL_SETTLE_STABLE_MS; the idle timeout and hard cap above
      // still bound this path too.
      let lastTop = scrollEl.scrollTop;
      let stableSince = Date.now();
      const poll = (): void => {
        const now = Date.now();
        const currentTop = scrollEl.scrollTop;
        if (currentTop !== lastTop) {
          lastTop = currentTop;
          stableSince = now;
        }
        if (now - stableSince >= JUMP_SCROLL_SETTLE_STABLE_MS) {
          pollTimer = null;
          checkAndMaybeRescroll();
          return;
        }
        pollTimer = setTimeout(poll, JUMP_SCROLL_SETTLE_POLL_INTERVAL_MS);
      };
      pollTimer = setTimeout(poll, JUMP_SCROLL_SETTLE_POLL_INTERVAL_MS);
    };

    scheduleSettleWait();
  }

  /**
   * `isCurrent`, when given, is re-checked once the response arrives: a
   * caller superseded in the meantime (a restore overtaken by a jump) must
   * not replace the window that the newer request loaded.
   *
   * With `unavailableToast`, a 404 with code message_unavailable (the
   * message was removed, for example by the hub's retention policy, or is
   * not in this conversation) shows that toast.
   */
  private async fetchAroundMessage(
    messageId: string,
    isCurrent: () => boolean = () => true,
    unavailableToast: string | null = null
  ): Promise<void> {
    if (!this.conversationKey) return;

    const currentId = this.fetchId;
    const recentFilesGeneration = chatRecentFiles.scopeGeneration;
    const params = new URLSearchParams({
      around: messageId,
      limit: String(HISTORY_PAGE_SIZE),
    });

    try {
      const res = await apiFetch(this.historyUrl(params));
      if (currentId !== this.fetchId || !isCurrent()) return;
      if (!res.ok) {
        if (unavailableToast && res.status === 404) {
          const body = (await res.json().catch(() => null)) as {
            error?: { code?: string };
          } | null;
          if (
            body?.error?.code === MESSAGE_UNAVAILABLE_CODE &&
            currentId === this.fetchId &&
            isCurrent()
          ) {
            showToast(unavailableToast, 'warning');
          }
        }
        return;
      }

      const data = (await res.json()) as HistoryWindow;
      if (currentId !== this.fetchId || !isCurrent()) return;

      this.replaceHistoryWindow(data, recentFilesGeneration);
      this.viewingAroundMessage = true;
      this.pinnedToBottom = false;
    } catch (err) {
      console.error('Failed to fetch around message:', err);
    }
  }

  /**
   * Replace the loaded messages with one history window (an around page,
   * or a refetched starred-only window), with its attachments, artifacts,
   * extensions and reply previews.
   */
  private replaceHistoryWindow(data: HistoryWindow, recentFilesGeneration: number): void {
    {
      const items = data.items ?? data.messages ?? [];
      applyDecisionHistoryMaps(items, data);
      this.messageMap.clear();
      this.v2DeletedAgentIds.clear();
      this.v2AttachmentMap.clear();
      this.v2MessageExtMap.clear();
      this.v2ReplyPreviewMap.clear();

      for (const [msgId, refs] of Object.entries(data.messageAttachments ?? {})) {
        this.v2AttachmentMap.set(msgId, refs);
      }
      this.v2ArtifactMap.clear();
      this._artifactRefsUnavailable.clear();
      this.mergeMessageArtifacts(data.messageArtifacts);
      this.applyArtifactRefsAvailability(
        items.map((m) => m.id),
        data.messageArtifactsUnavailable
      );
      for (const [msgId, ext] of Object.entries(data.messageExtensions ?? {})) {
        this.v2MessageExtMap.set(msgId, ext);
      }
      for (const [msgId, preview] of Object.entries(data.replyPreviews ?? {})) {
        this.v2ReplyPreviewMap.set(msgId, preview);
      }
      this.mergeDeletedAgentIds(data.deletedAgentIds);

      this.nextCursor = data.nextCursor || null;
      this.hasOlderMessages = this.nextCursor !== null;
      this.retentionPurgedBefore = this.nextCursor ? null : data.retention?.purgedBefore || null;
      this.mergeMessages(items);
      this.afterHistoryPage(items);
      this.recordRecentFilesForHistory(items, recentFilesGeneration);
    }
  }

  /**
   * Anchor the scroll position to the unread divider after render, so the
   * user opens the thread reading forward from their first unread message
   * instead of the tail.
   *
   * Only called once, at open time (initial load or a thread/conversationKey
   * switch) — never from the SSE/merge path, so a message arriving while the
   * thread is already open keeps the ordinary stick-to-bottom / "Jump to
   * latest" behavior instead of re-anchoring to the divider.
   */
  private scrollToUnreadDivider(): void {
    this._unreadAnchorActive = true;
    this._unreadAnchorPending = true;
    this._unreadAnchorMessageCount = this.messages.length;
    // Captured as a local, not stored back onto `this`: `fetchId` only bumps
    // on a thread switch, so if this open is superseded before this deferred
    // callback runs, a *new* call to scrollToUnreadDivider() would otherwise
    // overwrite a shared instance field with its own token before this one
    // fires, making the two indistinguishable. A local closure variable
    // keeps each open's token fixed to the value it had when scheduled.
    const openToken = this.fetchId;
    void this.updateComplete
      .then(() => {
        // One more frame past updateComplete: images, attachments and markdown
        // inside already-rendered rows can still change height after Lit has
        // committed the DOM, and reading geometry too early re-introduces the
        // jump-to-bottom-then-up flash this anchor exists to avoid.
        this._unreadAnchorInitialRaf = requestAnimationFrame(() => {
          this._unreadAnchorInitialRaf = null;
          if (!this._unreadAnchorActive || this.fetchId !== openToken) return;
          // This callback runs later, outside the promise chain, so the .catch
          // below never sees its throws. Stand the anchor down here too, and
          // set the bottom pin from where the view really is: applyUnreadAnchor
          // sets the pin before its scrollTop write, off when the divider is
          // above the tail, so a throw from that write could leave a view still
          // at the bottom unpinned, while a throw after it (the guard frame
          // request) leaves the view at the divider, which must stay unpinned.
          // Rethrow so the error still reaches the console.
          try {
            this._unreadAnchorPending = false;
            this.applyUnreadAnchor();
            this.observeUnreadAnchorLayout(openToken);
          } catch (err) {
            if (this.fetchId === openToken) {
              this.deactivateUnreadAnchor();
              const scrollEl = this.shadowRoot?.querySelector<HTMLElement>('.messages-scroll');
              if (scrollEl) this.pinnedToBottom = isNearBottom(distanceFromBottom(scrollEl));
            }
            throw err;
          }
        });
      })
      .catch(() => {
        // A render that throws rejects updateComplete, and a synchronous throw
        // from requestAnimationFrame itself lands here too. Either way the
        // first write never comes: stand the anchor down rather than leave the
        // bottom pins off.
        if (this.fetchId === openToken) this.deactivateUnreadAnchor();
      });
  }

  /**
   * Compute and apply the anchor scroll position: the unread divider's top
   * edge, minus a small margin, clamped to the container's maximum scroll so
   * unread content shorter than the viewport lands at the bottom instead of
   * over-scrolling.
   */
  private applyUnreadAnchor(): void {
    const scrollEl = this.shadowRoot?.querySelector('.messages-scroll') as HTMLElement | null;
    if (!scrollEl) return;

    const divider = this.shadowRoot?.querySelector('.unread-divider') as HTMLElement | null;
    if (!divider) {
      // The divider isn't in the DOM (e.g. the unread message was since
      // removed) — fall back to the ordinary bottom anchor.
      this.scrollToBottom();
      return;
    }

    const maxScroll = Math.max(0, scrollEl.scrollHeight - scrollEl.clientHeight);
    const target = Math.min(maxScroll, Math.max(0, divider.offsetTop - UNREAD_ANCHOR_MARGIN_PX));

    // Reflect where this leaves the user directly, rather than waiting on the
    // 'scroll' event this write triggers to recompute it: that event is
    // asynchronous, and an SSE message landing in the gap must already see
    // the correct state to decide whether to stick-to-bottom or show "Jump to
    // latest". Only the clamped-to-bottom case (behavior #3) counts as pinned.
    this.pinnedToBottom = target >= maxScroll;

    this._applyingUnreadAnchor = true;
    scrollEl.scrollTop = target;
    // Read back the value the browser actually committed (it may clamp
    // differently than our own `maxScroll` computation) so handleScroll can
    // tell our write apart from a real user scroll landing in the same frame.
    this._unreadAnchorWrittenScrollTop = scrollEl.scrollTop;
    // The 'scroll' event this write triggers lands asynchronously in real
    // browsers; clear the guard on the next frame rather than synchronously
    // so handleScroll still ignores it, and a genuine user scroll shortly
    // after is still detected as manual.
    //
    // Rapid successive calls (e.g. ResizeObserver firing twice in one frame
    // window) must not leave an earlier rAF racing this one: if it fired
    // first, it would clear the guard while this write's own 'scroll' event
    // is still pending, and that event could then be misread as a user
    // scroll. Canceling any previous one keeps exactly one guard-clearing
    // rAF alive at a time, tied to the most recent write.
    if (this._applyingUnreadAnchorRaf !== null) {
      cancelAnimationFrame(this._applyingUnreadAnchorRaf);
    }
    this._applyingUnreadAnchorRaf = requestAnimationFrame(() => {
      this._applyingUnreadAnchorRaf = null;
      this._applyingUnreadAnchor = false;
    });
  }

  /**
   * Re-apply the anchor while content above the divider is still settling,
   * for a short, bounded window. Stops itself — rather than fighting the live
   * thread indefinitely — the moment the message count changes (a real
   * message arrived, not a layout shift) or the window elapses.
   *
   * `openToken` is the `fetchId` this anchor belongs to, captured by the
   * caller — see the comment in `scrollToUnreadDivider`. It guards this
   * closure the same way against firing for a thread already left behind.
   */
  private observeUnreadAnchorLayout(openToken: number): void {
    if (typeof ResizeObserver === 'undefined') return;
    const list = this.shadowRoot?.querySelector('.messages-list');
    if (!list) return;

    this._unreadAnchorResizeObserver?.disconnect();
    this._unreadAnchorResizeObserver = new ResizeObserver(() => {
      if (!this._unreadAnchorActive || this.fetchId !== openToken) return;
      if (this.messages.length !== this._unreadAnchorMessageCount) {
        // New content, not late layout of the unread content itself — leave
        // it to the ordinary stick-to-bottom / "Jump to latest" behavior.
        this.deactivateUnreadAnchor();
        return;
      }
      this.applyUnreadAnchor();
    });
    this._unreadAnchorResizeObserver.observe(list);

    if (this._unreadAnchorTimer) clearTimeout(this._unreadAnchorTimer);
    this._unreadAnchorTimer = setTimeout(() => {
      this.deactivateUnreadAnchor();
    }, UNREAD_ANCHOR_WINDOW_MS);
  }

  /** Stop correcting the unread-divider anchor and tear down its watchers. */
  private deactivateUnreadAnchor(): void {
    this._unreadAnchorActive = false;
    this._unreadAnchorPending = false;
    this._applyingUnreadAnchor = false;
    if (this._unreadAnchorResizeObserver) {
      this._unreadAnchorResizeObserver.disconnect();
      this._unreadAnchorResizeObserver = null;
    }
    if (this._unreadAnchorTimer) {
      clearTimeout(this._unreadAnchorTimer);
      this._unreadAnchorTimer = null;
    }
    if (this._unreadAnchorInitialRaf !== null) {
      cancelAnimationFrame(this._unreadAnchorInitialRaf);
      this._unreadAnchorInitialRaf = null;
    }
    if (this._applyingUnreadAnchorRaf !== null) {
      cancelAnimationFrame(this._applyingUnreadAnchorRaf);
      this._applyingUnreadAnchorRaf = null;
    }
  }

  // ---------------------------------------------------------------------------
  // Phase-5: Context menu
  // ---------------------------------------------------------------------------

  /**
   * The agent member the thread default names. The stored value may be an
   * agent ID, a slug, or a display name (see default-agent.ts).
   */
  private defaultAgentMember(): ChatAgentMember | undefined {
    return findDefaultAgent(this.defaultAgent, this.agentMembers, (m) => m.displayName);
  }

  /**
   * The thread default as a slug, for places that name the agent the way
   * the server does. Falls back to the stored value when the agent isn't a
   * known member or has no slug.
   */
  private defaultAgentSlug(): string {
    return this.defaultAgentMember()?.slug || this.defaultAgent;
  }

  /** Whether `target` names the thread's default agent. */
  private isDefaultAgentTarget(target: { id: string; slug: string }): boolean {
    if (!this.defaultAgent) return false;
    const member = this.defaultAgentMember();
    if (member && target.id && target.id === member.id) return true;
    return Boolean(target.slug && target.slug === this.defaultAgentSlug());
  }

  /** Build the shared agent menu target from an agent-authored message. */
  private agentMenuTargetFromMessage(msg: Message): AgentMenuTarget | null {
    if (!this.isSenderAgent(msg)) return null;
    const member = msg.senderId ? this.agentMembers.find((m) => m.id === msg.senderId) : undefined;
    const senderSlug = msg.sender.startsWith('agent:') ? msg.sender.slice(6) : '';
    const slug = senderSlug || (member?.slug || '').trim();
    const deleted = this.isSenderAgentDeleted(msg);
    return {
      id: msg.senderId || '',
      slug,
      displayName: this.getSenderDisplayName(msg) || msg.sender,
      projectId: this.resolveAgentActionProjectId(msg),
      canAttach: !deleted && Boolean(msg.senderId && member?.canAttach === true),
      deleted,
    };
  }

  /** Resolve a highlighted `@mention` slug to a known agent target, or null. */
  private agentMenuTargetFromMention(rawSlug: string): AgentMenuTarget | null {
    const trimmed = rawSlug.trim();
    if (!trimmed) return null;
    const lower = trimmed.toLowerCase();
    const wanted = toMentionSlug(trimmed);
    if (!wanted) return null;

    const matchesSlug = (candidate: string | undefined): boolean => {
      if (!candidate) return false;
      const c = candidate.trim();
      return c !== '' && (c.toLowerCase() === lower || toMentionSlug(c) === wanted);
    };

    const agentMember = this.agentMembers.find(
      (a) => matchesSlug(a.slug) || matchesSlug(a.displayName)
    );
    if (agentMember) {
      const slug = (agentMember.slug || toMentionSlug(agentMember.displayName)).trim();
      const id = agentMember.id.trim();
      const projectId = agentMember.projectId || (!this.isDM ? this.projectId : '');
      return {
        id,
        slug,
        displayName: agentMember.displayName || slug || id,
        projectId,
        canAttach: Boolean(id && agentMember.canAttach === true),
      };
    }

    const rosterAgent = this.members.find(
      (m) => m.kind === 'agent' && (matchesSlug(m.slug) || matchesSlug(m.name))
    );
    if (rosterAgent) {
      const slug = (rosterAgent.slug || toMentionSlug(rosterAgent.name)).trim();
      const id = rosterAgent.id.trim();
      const projectId = !this.isDM ? this.projectId : '';
      return {
        id,
        slug,
        displayName: rosterAgent.name || slug || id,
        projectId,
        canAttach: false,
      };
    }

    const composerAgent = this.agents.find((a) => matchesSlug(a.slug) || matchesSlug(a.name));
    if (composerAgent) {
      const slug = (composerAgent.slug || toMentionSlug(composerAgent.name)).trim();
      const id = composerAgent.id.trim();
      const projectId = composerAgent.projectId || (!this.isDM ? this.projectId : '');
      return {
        id,
        slug,
        displayName: composerAgent.name || slug || id,
        projectId,
        canAttach: false,
      };
    }

    return null;
  }

  /** The actions of a message's menu, shared by the popup and the sheet. */
  private messageMenuActions(msg: Message): MenuAction[] {
    // Deleted messages only expose "Copy link to msg" on both desktop and mobile (#6566).
    if (this.isMessageDeleted(msg)) {
      return [
        {
          id: 'copy-link',
          label: 'Copy link to msg',
          icon: 'link-45deg',
          run: () => this.handleContextMenuCopyLink(),
        },
      ];
    }
    if (this.filtered) return this.filteredMenuActions(msg);
    const isOwnMessage = msg.senderId === (this._currentUserId || this.currentUserId);
    const canEditDelete = isOwnMessage && !this.hasAgentReplyAfter(msg);
    const senderDeleted = this.isSenderAgentDeleted(msg);
    const actions: MenuAction[] = [
      {
        id: 'reply',
        label: 'Reply',
        icon: 'reply',
        ...(senderDeleted ? { disabled: true } : {}),
        run: () => this.handleContextMenuReply(),
      },
    ];
    if ((this.isDM || this.canPost) && this.replyAllTargets(msg).length > 0) {
      actions.push({
        id: 'reply-all',
        label: 'Reply all',
        icon: 'reply-all',
        ...(senderDeleted ? { disabled: true } : {}),
        run: () => this.handleContextMenuReplyAll(msg),
      });
    }
    if (canEditDelete) {
      actions.push(
        { id: 'edit', label: 'Edit', icon: 'pencil', run: () => this.handleContextMenuEdit() },
        {
          id: 'delete',
          label: 'Delete',
          icon: 'trash',
          destructive: true,
          run: () => void this.handleContextMenuDelete(),
        }
      );
    }
    actions.push(
      {
        id: 'copy-text',
        label: 'Copy text',
        icon: 'clipboard',
        run: () => this.handleContextMenuCopyText(),
      },
      {
        id: 'copy-link',
        label: 'Copy link to msg',
        icon: 'link-45deg',
        run: () => this.handleContextMenuCopyLink(),
      }
    );
    if (this.contextMenuLinkHref) {
      actions.push(this.copyLinkAddressAction(this.contextMenuLinkHref));
    }
    // An unsent local row has no server ID yet, so it cannot be starred.
    if (this.starsActive && isStarrableMessageId(msg.id)) actions.push(this.starMenuAction(msg));
    const agentTarget = this.agentMenuTargetFromMessage(msg);
    if (agentTarget) actions.push(...this.agentMenuActionsForTarget(agentTarget, true));
    return actions;
  }

  /** "Copy link address": copies the address of the link the menu was raised on. */
  private copyLinkAddressAction(href: string): MenuAction {
    return {
      id: 'copy-link-address',
      label: 'Copy link address',
      icon: 'link',
      run: (): void => {
        this.closeContextMenu();
        void copyWithToast(href);
      },
    };
  }

  /**
   * The Star/Unstar toggle of a message menu. Until the message's state is
   * known it is disabled with a loading label (never assumed unstarred);
   * while a change is in flight it is disabled.
   */
  private starMenuAction(msg: Message): MenuAction {
    const state = this.stars.state(msg.id);
    if (state === 'unknown') {
      return {
        id: 'star',
        label: 'Star message (loading)',
        icon: 'star',
        disabled: true,
        checked: false,
        run: (): void => {},
      };
    }
    const starred = state === 'starred';
    return {
      id: 'star',
      label: starred ? 'Unstar message' : 'Star message',
      icon: starred ? 'star-fill' : 'star',
      checked: starred,
      disabled: this.stars.isPending(msg.id),
      run: (): void => {
        this.closeContextMenu();
        void this.setMessageStarred(msg.id, !starred);
      },
    };
  }

  /**
   * Send the desired star state of a message. Success is announced in the
   * polite live region; a failure restores the prior state, reconciles
   * from the hub, and offers a retry of the same desired state.
   */
  private async setMessageStarred(messageId: string, starred: boolean): Promise<void> {
    const key = this.conversationKey;
    if (!key || !this.starsActive) return;
    try {
      await this.stars.setStarred(messageId, key, starred);
      if (key !== this.conversationKey) return;
      // Unstarred in the starred-only center: it leaves the list (and the
      // conversation may be left with none); the view stays where it is.
      if (!starred && this.filtered) void this.refreshFilteredWindow();
      await this.announceStar(starred ? 'Message starred' : 'Message unstarred');
    } catch {
      if (key !== this.conversationKey) return;
      void this.stars.invalidate();
      showToast(starred ? 'Could not star message' : 'Could not unstar message', 'danger', {
        action: {
          label: 'Retry',
          // Only in the conversation the failure happened in.
          run: (): void => {
            if (key !== this.conversationKey) return;
            void this.setMessageStarred(messageId, starred);
          },
        },
      });
    }
  }

  /**
   * Announce a star change in the polite live region. The region is
   * emptied first, so the same text (star one message, then another) is
   * announced again rather than ignored as unchanged.
   */
  private async announceStar(text: string): Promise<void> {
    this.starAnnouncement = '';
    await this.updateComplete;
    this.starAnnouncement = text;
  }

  // ---- Starred-only center (?messages=starred) ----

  /** The history URL of this conversation with `params`, under the filter. */
  private historyUrl(params: URLSearchParams): string {
    if (this.filtered) params.set('starred', 'true');
    return `/api/v1/chat/conversations/${encodeURIComponent(this.conversationKey)}/messages?${params.toString()}`;
  }

  /**
   * After a history page merged: a starred-only page confirms its messages
   * are starred (no state request); an ordinary page fetches their state.
   */
  private afterHistoryPage(items: readonly Message[]): void {
    if (!this.filtered) {
      this.scheduleStarLoad();
      return;
    }
    if (!this.starsActive) return;
    this.stars.setConversation(this.conversationKey);
    this.stars.markStarred(items.map((m) => m.id));
  }

  /**
   * The position to reopen the starred-only center at: the one it was
   * left at for the full conversation (Back), else a handed-over position
   * taken under the same filter.
   */
  private takeFilteredRestore(): ChatScrollAnchor | null {
    const left = takeFilteredScrollAnchor(this.conversationKey);
    const handed = this.takeRestoreScrollAnchor();
    return left ?? handed;
  }

  /**
   * Ask the page to show the full conversation. The starred-only position
   * is kept for Back, and `target` is where the full conversation opens.
   * `jump` puts the target in the URL (a permalink-like entry).
   */
  private exitFilter(
    target: Omit<FilterExitTarget, 'conversationKey'> | null,
    jump: boolean
  ): void {
    if (!this.filtered) return;
    this.captureScrollAnchor();
    const anchor = this.scrollAnchor;
    if (anchor) rememberFilteredScrollAnchor(anchor);
    this._filterExitTarget = target ? { ...target, conversationKey: this.conversationKey } : null;
    const detail: MessageFilterChangeDetail = { filter: '' };
    if (target && jump) detail.messageId = target.messageId;
    this.dispatchEvent(
      new CustomEvent<MessageFilterChangeDetail>('chat-message-filter-change', {
        detail,
        bubbles: true,
        composed: true,
      })
    );
  }

  /**
   * Open a message of this conversation in the full conversation: from the
   * starred-only center this leaves the filter (a new history entry);
   * otherwise it is the ordinary jump.
   */
  openInFullContext(messageId: string): void {
    if (this.filtered) {
      this.exitFilter({ messageId, highlight: true, focus: true }, true);
      return;
    }
    void this.scrollToMessageById(messageId, true, true);
  }

  /** Show all messages: the full conversation at the nearest visible message. */
  private handleShowAllMessages(): void {
    this.captureScrollAnchor();
    const id = this.pinnedToBottom ? '' : (this._scrollAnchor?.messageId ?? '');
    this.exitFilter(
      id && this.messageMap.has(id) ? { messageId: id, highlight: false } : null,
      false
    );
  }

  /**
   * Jump to message in conversation: resolve the star's current target
   * first. A star that is gone is dropped from the list with a notice; one
   * whose message moved to another conversation (a promotion) opens there;
   * otherwise the full conversation opens at the message.
   */
  private async jumpToMessageInConversation(messageId: string): Promise<void> {
    const fetchId = this.fetchId;
    let item: StarItem | null;
    try {
      item = await fetchStarDetail(messageId);
    } catch {
      if (fetchId !== this.fetchId) return;
      showToast('Could not open the starred message', 'danger', {
        action: {
          label: 'Retry',
          run: (): void => {
            if (fetchId === this.fetchId) void this.jumpToMessageInConversation(messageId);
          },
        },
      });
      return;
    }
    if (fetchId !== this.fetchId || !this.filtered) return;
    if (!item) {
      showToast('This starred message is no longer available', 'warning');
      void this.refreshFilteredWindow();
      return;
    }
    if (item.conversationKey !== this.conversationKey) {
      this.dispatchEvent(
        new CustomEvent<StarOpenDetail>('chat-star-open', {
          detail: { item },
          bubbles: true,
          composed: true,
        })
      );
      return;
    }
    this.exitFilter({ messageId: item.messageId, highlight: true, focus: true }, true);
  }

  /**
   * The full conversation has loaded after leaving the starred-only
   * center: go to the message, then seed a reply or an edit if asked (an
   * edit only when it is still allowed with the full history in view).
   */
  private async landFilterExit(exit: FilterExitTarget): Promise<void> {
    const fetchId = this.fetchId;
    // A jump focuses its message; Reply and Edit focus the composer below.
    await this.scrollToMessageById(exit.messageId, exit.highlight, exit.focus === true);
    if (!exit.action || fetchId !== this.fetchId || this.filtered) return;
    const msg = this.messageMap.get(exit.messageId);
    if (!msg) return;
    if (exit.action === 'reply') {
      this.seedReply(msg);
      return;
    }
    if (exit.action === 'reply-all') {
      if (this.isDM || this.canPost) this.seedReplyAll(msg);
      return;
    }
    const isOwn = msg.senderId === (this._currentUserId || this.currentUserId);
    if (isOwn && !this.hasAgentReplyAfter(msg)) this.seedEdit(msg);
  }

  /**
   * Refetch the starred-only window after a star, edit or deletion change,
   * keeping the reader's place: the loaded size is refetched (at most the
   * largest page), and the view stays on the anchor message, or on the
   * nearest surviving one when it left. Invalidations during a refetch
   * coalesce into one more.
   */
  private async refreshFilteredWindow(): Promise<void> {
    if (!this.filtered) return;
    if (this._filterRefreshing) {
      this._filterRefreshAgain = true;
      return;
    }
    this._filterRefreshing = true;
    try {
      do {
        this._filterRefreshAgain = false;
        await this.reloadFilteredWindow();
      } while (this._filterRefreshAgain && this.filtered);
    } finally {
      this._filterRefreshing = false;
    }
  }

  private async reloadFilteredWindow(): Promise<void> {
    const fetchId = this.fetchId;
    const recentFilesGeneration = chatRecentFiles.scopeGeneration;
    this.captureScrollAnchor();
    const anchor = this._scrollAnchor ? { ...this._scrollAnchor } : null;
    const wasPinned = this.pinnedToBottom;
    const before = this.messages.map((m) => m.id);
    const limit = Math.min(HISTORY_MAX_PAGE_SIZE, Math.max(HISTORY_PAGE_SIZE, before.length));
    // A reader further up than the largest page can hold: refetch around
    // the anchor (or, if it left, its nearest loaded neighbours) instead of
    // the newest window, which would not contain it.
    const anchorAt = anchor ? before.indexOf(anchor.messageId) : -1;
    // A window already around an older message is deep too: the newest page
    // would not hold the anchor, whatever its distance in the loaded list.
    const deep =
      !wasPinned &&
      anchorAt >= 0 &&
      (this.viewingAroundMessage || before.length - anchorAt > HISTORY_MAX_PAGE_SIZE);
    const requests: URLSearchParams[] = [];
    if (deep) {
      for (let d = 0; d <= FILTER_AROUND_TRIES && requests.length < FILTER_AROUND_TRIES; d++) {
        for (const i of d === 0 ? [anchorAt] : [anchorAt + d, anchorAt - d]) {
          const id = before[i];
          if (id && requests.length < FILTER_AROUND_TRIES) {
            requests.push(new URLSearchParams({ around: id, limit: String(HISTORY_PAGE_SIZE) }));
          }
        }
      }
    }
    requests.push(new URLSearchParams({ limit: String(limit) }));
    let data: HistoryWindow | null = null;
    let around = false;
    for (const params of requests) {
      try {
        const res = await apiFetch(this.historyUrl(params));
        if (fetchId !== this.fetchId || !this.filtered) return;
        // An around target no longer starred is a 404: try the next one.
        if (res.status === 404 && params.has('around')) continue;
        if (!res.ok) {
          console.warn('[chat-thread] starred-only refresh failed:', res.status);
          return;
        }
        data = (await res.json()) as HistoryWindow;
        around = params.has('around');
        break;
      } catch (err) {
        console.warn('[chat-thread] starred-only refresh failed:', err);
        return;
      }
    }
    if (!data) return;
    if (fetchId !== this.fetchId || !this.filtered) return;
    this.replaceHistoryWindow(data, recentFilesGeneration);
    // A window around an older message is not the tail: Jump to latest and
    // the bottom pin treat it as such. The newest page is the tail again.
    if (around) {
      this.viewingAroundMessage = true;
      this.pinnedToBottom = false;
    } else {
      this.viewingAroundMessage = false;
    }
    if (wasPinned || !anchor) {
      this.scrollToBottomAfterRender();
      return;
    }
    // The anchor message, or the closest surviving one (later first, then
    // earlier), at the anchor's offset.
    let keep = anchor.messageId;
    if (!this.messageMap.has(keep)) {
      const at = before.indexOf(keep);
      keep = '';
      for (let d = 1; at >= 0 && d < before.length && !keep; d++) {
        for (const i of [at + d, at - d]) {
          const id = before[i];
          if (id && this.messageMap.has(id)) {
            keep = id;
            break;
          }
        }
      }
    }
    if (!keep) {
      // Nothing of the old window survived: follow the newest message (the
      // bottom pin, else scrollToBottomAfterRender would not move).
      this.pinnedToBottom = true;
      this.scrollToBottomAfterRender();
      return;
    }
    void this.restoreScrollPosition({
      ...anchor,
      messageId: keep,
      offset: keep === anchor.messageId ? anchor.offset : 0,
    });
  }

  /** The menu of a message in the starred-only center. */
  private filteredMenuActions(msg: Message): MenuAction[] {
    const isOwnMessage = msg.senderId === (this._currentUserId || this.currentUserId);
    const actions: MenuAction[] = [
      {
        id: 'jump',
        label: 'Jump to message in conversation',
        icon: 'box-arrow-in-right',
        run: (): void => {
          this.closeContextMenu();
          void this.jumpToMessageInConversation(msg.id);
        },
      },
      // Reply and Edit open the full conversation first, then seed the
      // composer there; the filtered center has no composer.
      {
        id: 'reply',
        label: 'Reply',
        icon: 'reply',
        ...(this.isSenderAgentDeleted(msg) ? { disabled: true } : {}),
        run: (): void => {
          this.closeContextMenu();
          this.exitFilter({ messageId: msg.id, highlight: true, action: 'reply' }, true);
        },
      },
    ];
    if ((this.isDM || this.canPost) && this.replyAllTargets(msg).length > 0) {
      actions.push({
        id: 'reply-all',
        label: 'Reply all',
        icon: 'reply-all',
        ...(this.isSenderAgentDeleted(msg) ? { disabled: true } : {}),
        run: (): void => {
          this.closeContextMenu();
          this.exitFilter({ messageId: msg.id, highlight: true, action: 'reply-all' }, true);
        },
      });
    }
    if (isOwnMessage) {
      actions.push({
        id: 'edit',
        label: 'Edit',
        icon: 'pencil',
        run: (): void => {
          this.closeContextMenu();
          this.exitFilter({ messageId: msg.id, highlight: true, action: 'edit' }, true);
        },
      });
    }
    actions.push(
      {
        id: 'copy-text',
        label: 'Copy text',
        icon: 'clipboard',
        run: () => this.handleContextMenuCopyText(),
      },
      {
        id: 'copy-link',
        label: 'Copy link to msg',
        icon: 'link-45deg',
        run: () => this.handleContextMenuCopyLink(),
      }
    );
    if (this.contextMenuLinkHref) {
      actions.push(this.copyLinkAddressAction(this.contextMenuLinkHref));
    }
    if (this.starsActive && isStarrableMessageId(msg.id)) actions.push(this.starMenuAction(msg));
    const agentTarget = this.agentMenuTargetFromMessage(msg);
    if (agentTarget) actions.push(...this.agentMenuActionsForTarget(agentTarget, false));
    return actions;
  }

  /**
   * Fetch the star state of the loaded messages not yet known, once per
   * history load (the first page, an older page, an around jump, a
   * catch-up backfill). Live appends are not fetched (markLive).
   */
  private scheduleStarLoad(): void {
    if (!this.starsActive) return;
    this.stars.setConversation(this.conversationKey);
    if (this._starLoadTimer) return;
    this._starLoadTimer = setTimeout(() => {
      this._starLoadTimer = null;
      if (!this.starsActive) return;
      void this.stars.load(this.messages.map((m) => m.id));
    }, 50);
  }

  /** The currently open message or `@agent` mention menu, or null when closed. */
  private activeContextMenu(): {
    label: string;
    heading: string;
    notice?: string;
    actions: MenuAction[];
    quickReactions?: ActionSheetReaction[];
  } | null {
    if (this.contextMenuAgent) {
      const { target } = this.contextMenuAgent;
      const actions = this.agentMenuActionsForTarget(target);
      if (actions.length === 0) return null;
      const who = target.displayName || (target.slug ? `@${target.slug}` : '');
      return {
        label: who ? `Agent actions, ${who}` : 'Agent actions',
        heading: who,
        actions,
      };
    }
    if (this.contextMenuMessage) {
      const msg = this.contextMenuMessage;
      const sender = this.getSenderDisplayName(msg) || msg.sender;
      const senderDeleted = this.isSenderAgentDeleted(msg);
      const quickReactions = this.canReactToMessage(msg)
        ? this.quickReactionsForMessage(msg)
        : undefined;
      const label = senderDeleted
        ? sender
          ? `Message actions, ${sender} (Agent deleted)`
          : 'Message actions, Agent deleted'
        : sender
          ? `Message actions, ${sender}`
          : 'Message actions';
      const heading = senderDeleted
        ? sender
          ? `${sender} — Agent deleted`
          : 'Agent deleted'
        : sender;
      return {
        label,
        heading,
        ...(senderDeleted ? { notice: 'Agent deleted' } : {}),
        actions: this.messageMenuActions(msg),
        ...(quickReactions ? { quickReactions } : {}),
      };
    }
    return null;
  }

  /** Build the 12 curated quick-react entries for the mobile action sheet. */
  private quickReactionsForMessage(msg: Message): ActionSheetReaction[] {
    const mineSet = new Set(
      (this.reactionsStore.get(msg.id)?.items ?? []).filter((it) => it.mine).map((it) => it.emoji)
    );
    return REACTION_EMOJIS.map((entry) => ({
      emoji: entry.glyph,
      name: entry.name,
      mine: mineSet.has(entry.glyph),
    }));
  }

  /** Render the context menu when a message or `@agent` mention is right-clicked or tapped. */
  private renderContextMenu() {
    if (this.contextMenuAsSheet) return nothing;
    const menu = this.activeContextMenu();
    if (!menu) return nothing;
    return html`
      <div
        class="context-menu-overlay"
        @click=${(): void => {
          this.closeContextMenu();
          this._menuFocus.closed();
        }}
      ></div>
      ${renderMenu(menu.actions, {
        label: menu.label,
        focus: this._menuFocus,
        close: () => this.closeContextMenu(),
        ...(menu.notice ? { notice: menu.notice } : {}),
        ...(menu.quickReactions && this.contextMenuMessage
          ? {
              quickReactions: menu.quickReactions,
              onReact: (emoji: string): void => {
                const msg = this.contextMenuMessage;
                if (msg) {
                  this.toggleMessageReaction(msg, emoji);
                }
              },
            }
          : {}),
      })}
    `;
  }

  /** The mobile presentation of the message or `@agent` mention menu. */
  private renderContextMenuSheet() {
    const menu = this.contextMenuAsSheet ? this.activeContextMenu() : null;
    return html`
      <scion-action-sheet
        .items=${menu?.actions ?? []}
        .quickReactions=${menu?.quickReactions ?? []}
        heading=${menu?.heading ?? ''}
        .open=${menu !== null}
        @action-sheet-select=${(e: CustomEvent<ActionSheetSelectDetail>): void => {
          const current = this.activeContextMenu();
          if (current) {
            runMenuAction(current.actions, e.detail.id);
          }
        }}
        @action-sheet-react=${(e: CustomEvent<ActionSheetReactDetail>): void => {
          const msg = this.contextMenuMessage;
          if (msg) {
            this.toggleMessageReaction(msg, e.detail.emoji);
          }
        }}
        @action-sheet-close=${(): void => this.closeContextMenu()}
      ></scion-action-sheet>
    `;
  }

  /**
   * Shared agent menu actions ("Make this agent thread default", "Open terminal",
   * "Open in graph") used both for messages authored by an agent and for
   * highlighted `@agent` mentions inside another message (ptone/scion#8419).
   */
  private agentMenuActionsForTarget(
    target: AgentMenuTarget,
    includeSetDefault = !this.filtered
  ): MenuAction[] {
    const actions: MenuAction[] = [];
    const disabled = target.deleted === true;
    if (includeSetDefault && !this.isDM && target.slug && !this.isDefaultAgentTarget(target)) {
      actions.push({
        id: 'set-default-agent',
        label: 'Make this agent thread default',
        icon: 'robot',
        ...(disabled ? { disabled: true } : {}),
        run: () => void this.handleSetDefaultAgent(target.slug),
      });
    }
    if (target.id && target.canAttach) {
      actions.push({
        id: 'open-terminal',
        label: 'Open terminal',
        icon: 'terminal',
        ...(disabled ? { disabled: true } : {}),
        run: () => this.handleOpenAgentTerminal(target.id),
      });
      if (mcpClientAuthEnabled()) {
        actions.push({
          id: 'mcp-auth',
          label: 'MCP Authorization',
          icon: 'shield-lock',
          run: () => this.handleOpenAgentMcpAuth(target.id),
        });
      }
    }
    if (target.id && target.projectId) {
      actions.push({
        id: 'open-graph',
        label: 'Open in graph',
        icon: 'diagram-3',
        ...(disabled ? { disabled: true } : {}),
        run: () => this.handleOpenAgentGraph(target.id, target.projectId),
      });
    }
    return actions;
  }

  /**
   * Project id for the author agent's graph/terminal actions. Prefers the
   * server-derived `senderProjectId` — the only signal that's correct when
   * the author belongs to a different project than this conversation, or
   * has since left the roster entirely — falling back to the roster's
   * per-agent `projectId`. Empty when `senderId` is empty — there is no
   * agent to focus the graph on.
   *
   * `senderProjectId` is not set on every agent-authored row: the
   * agent-to-user outbound path never sets it (same gap
   * `resolvePathLinkProjectId` documents), so this is current behaviour for
   * those messages, not just history. Those rows do carry the message's own
   * `projectId` — the sending agent's project — so it comes next in the
   * chain, ahead of the thread fallback: it stays correct even for a
   * departed, cross-project author.
   *
   * Only once all three are empty does a project-scoped (non-DM) thread's
   * own `projectId` kick in, as a last resort: unlike a DM's `projectId`
   * (see `resolvePathLinkProjectId`, which is only `inheritedProjectId()`
   * and unrelated to the conversation), a group thread's `projectId` is the
   * project the conversation itself belongs to. This keeps "Open in graph"
   * available instead of hiding it outright, at the cost of being a best
   * guess rather than a guarantee for the rare row with no project of its
   * own.
   */
  private resolveAgentActionProjectId(msg: Message): string {
    if (!msg.senderId) return '';
    const member = this.agentMembers.find((m) => m.id === msg.senderId);
    return (
      msg.senderProjectId ||
      member?.projectId ||
      msg.projectId ||
      (!this.isDM ? this.projectId : '')
    );
  }

  /**
   * Remember the link (if any) under a press inside a message. A press on
   * another message element replaces it (presses outside messages are not
   * seen; the message-id check and the window bound that case), and the
   * end of the press restarts its window.
   */
  private handleMessagePress(e: PointerEvent, msg: Message): void {
    if (e.type !== 'pointerdown') {
      if (this._pressLink?.messageId === msg.id) this._pressLink.at = Date.now();
      return;
    }
    const href = copyableLinkHref(e.composedPath(), e.currentTarget);
    this._pressLink = href ? { messageId: msg.id, href, at: Date.now() } : null;
  }

  /** The remembered press link for `messageId` if still fresh. Always forgets it. */
  private takePressLink(messageId: string): string | null {
    const press = this._pressLink;
    this._pressLink = null;
    if (!press || press.messageId !== messageId) return null;
    return Date.now() - press.at <= PRESS_LINK_WINDOW_MS ? press.href : null;
  }

  /**
   * Modal overlays hosted inside `<scion-chat-message>` (or its nested cards).
   * Pointer/tap/contextmenu events originating inside these overlays belong to
   * the overlay and must never trigger the underlying chat message menu.
   */
  private static readonly MESSAGE_OVERLAY_SELECTOR =
    'dialog, sl-dialog, sl-drawer, scion-command-confirm-dialog, scion-chat-file-preview';

  private static readonly MESSAGE_TAP_IGNORE_SELECTOR =
    'a, button, summary, sl-button, sl-icon-button, sl-checkbox, sl-dropdown, sl-menu, sl-menu-item, dialog, sl-dialog, sl-drawer, scion-command-confirm-dialog, scion-chat-file-preview, scion-chat-decisions, scion-chat-secret-request, scion-chat-command-request, .entity-link, .mention, .reply-preview';

  private eventMatchesInMessagePath(e: Event, selector: string): boolean {
    for (const node of e.composedPath()) {
      if (node === e.currentTarget) break;
      if (node instanceof Element && node.matches(selector)) {
        return true;
      }
    }
    return false;
  }

  /** Handle right-click on a message to show context menu. */
  private handleMessageContextMenu(e: MouseEvent, msg: Message): void {
    if (this.eventMatchesInMessagePath(e, ScionChatThread.MESSAGE_OVERLAY_SELECTOR)) {
      return;
    }
    // A context menu the keyboard raised (the ContextMenu key on a focused
    // message) may carry no pointer position: anchor it to the message.
    const noPosition = e.clientX === 0 && e.clientY === 0;
    // Chromium raises the keyboard context menu as a PointerEvent with an
    // empty pointerType (a touch long-press has 'touch', a mouse 'mouse').
    // Only a contextmenu counts: the tap path passes its click event here.
    const fromKeyboard =
      noPosition ||
      (e.type === 'contextmenu' &&
        typeof PointerEvent !== 'undefined' &&
        e instanceof PointerEvent &&
        e.pointerType === '');
    if (e.type === 'contextmenu' && !fromKeyboard) {
      const target = e.composedPath()[0];
      const msgEl = this.messageElement(msg.id);
      if (msgEl ? msgEl.hasSelectionForContextMenu(target) : selectionCoversNode(target)) {
        this._mentionLongPress.cancel();
        return;
      }
      msgEl?.clearContextPressSelection(target);
    }
    e.preventDefault();
    let at = { x: e.clientX, y: e.clientY };
    if (noPosition) {
      const el = this.shadowRoot?.getElementById(`msg-${msg.id}`);
      if (el) {
        const r = el.getBoundingClientRect();
        at = { x: r.left + 16, y: r.top + 16 };
      }
    }
    // The event's own target wins; otherwise a fresh press on a link in this
    // message (for menu opens whose event does not target the anchor).
    const own = copyableLinkHref(e.composedPath(), e.currentTarget);
    const pressed = this.takePressLink(msg.id);
    this.openMessageMenu(msg, at, own ?? (fromKeyboard ? null : pressed));
  }

  /** Track a touch long-press on a highlighted `@agent` mention. */
  private handleMentionPointerDown(ev: CustomEvent<MentionPointerDownDetail>, msg: Message): void {
    const { slug, mentionEl, originalEvent } = ev.detail;
    const target = this.agentMenuTargetFromMention(slug);
    if (!target || this.agentMenuActionsForTarget(target).length === 0) {
      this._mentionLongPress.cancel();
      return;
    }
    this._mentionLongPress.pointerDown(originalEvent, (at) => {
      const fresh = this.agentMenuTargetFromMention(slug);
      if (!fresh || this.agentMenuActionsForTarget(fresh).length === 0) return;
      this.messageElement(msg.id)?.clearContextPressSelection(mentionEl);
      this.openAgentMentionMenu(msg, mentionEl, fresh, at);
    });
  }

  /** Handle right-click / touch `contextmenu` / keyboard menu open on a `@mention`. */
  private handleMentionContextMenu(ev: CustomEvent<MentionContextMenuDetail>, msg: Message): void {
    const { slug, mentionEl, clientX, clientY, fromKeyboard, originalEvent } = ev.detail;
    if (originalEvent && this._mentionLongPress.contextMenu(originalEvent)) {
      ev.preventDefault();
      return;
    }
    const target = this.agentMenuTargetFromMention(slug);
    const actions = target ? this.agentMenuActionsForTarget(target) : [];
    if (!target || actions.length === 0) return;
    ev.preventDefault();
    let at = { x: clientX, y: clientY };
    if (fromKeyboard && clientX === 0 && clientY === 0) {
      const r = mentionEl.getBoundingClientRect();
      at = { x: r.left, y: r.bottom };
    }
    this.openAgentMentionMenu(msg, mentionEl, target, at);
  }

  /** Open the agent menu for a highlighted `@agent` mention at `at`. */
  private openAgentMentionMenu(
    msg: Message,
    mentionEl: HTMLElement,
    target: AgentMenuTarget,
    at: { x: number; y: number }
  ): void {
    this.contextMenuMessage = null;
    this.contextMenuLinkHref = null;
    this.contextMenuAgent = { target, messageId: msg.id };
    this.contextMenuPosition = at;
    this.contextMenuAsSheet = shouldUseMenuSheet();
    document.addEventListener('keydown', this.handleContextMenuKeydown);
    if (this.starsActive) this.syncActionsTabStop();
    if (!this.contextMenuAsSheet) {
      this._menuFocus.opened(mentionEl);
    }
    this.trackMenuAnchor(msg.id);
  }

  /**
   * Open the message menu at `at`. The message becomes the list's tab stop
   * (pointer or keyboard alike), and its More actions button is where
   * Escape returns focus.
   */
  private openMessageMenu(
    msg: Message,
    at: { x: number; y: number },
    linkHref: string | null = null
  ): void {
    this.contextMenuAgent = null;
    // Star states whose request failed are retried when a menu opens.
    if (this.starsActive) void this.stars.retryFailed();
    this.contextMenuMessage = msg;
    this.contextMenuLinkHref = linkHref;
    this.contextMenuPosition = at;
    this.contextMenuAsSheet = shouldUseMenuSheet();
    document.addEventListener('keydown', this.handleContextMenuKeydown);
    if (this.starsActive) this.setActiveActions(msg.id);
    if (!this.contextMenuAsSheet) {
      const el = this.messageElement(msg.id);
      this._menuFocus.opened(el?.actionsButton ?? undefined);
    }
    this.trackMenuAnchor(msg.id);
  }

  // ---- Message list tab stop (the roving More actions button) ----

  /** The message whose More actions button is the list's one tab stop. */
  private _activeActionsId = '';

  /** That message's index the last time the stop was synced. */
  private _activeActionsIndex = -1;

  /** The message whose More actions button holds focus, if any. */
  private _actionsFocusId = '';

  private messageElement(
    messageId: string
  ): (HTMLElement & import('./chat-message.js').ScionChatMessage) | null {
    return (this.shadowRoot?.getElementById(`msg-${messageId}`) ?? null) as
      | (HTMLElement & import('./chat-message.js').ScionChatMessage)
      | null;
  }

  private messageElements(): Array<import('./chat-message.js').ScionChatMessage> {
    return [...(this.shadowRoot?.querySelectorAll('scion-chat-message') ?? [])];
  }

  /** Make `messageId`'s More actions button the list's tab stop. */
  private setActiveActions(messageId: string): void {
    this._activeActionsId = messageId;
    this.syncActionsTabStop();
  }

  /**
   * Keep exactly one rendered message's More actions button in the tab
   * order, and its aria-expanded in step with the menu. An active message
   * that is still rendered keeps the stop (live messages, edits and
   * refreshes do not move it). When it left: the closest surviving
   * message takes the stop, and takes focus only if focus was on the
   * removed button (an empty starred-only center gives it to Show all).
   * With no stop yet, the last message in view takes it, without focus.
   */
  private syncActionsTabStop(): void {
    if (!this.starsActive) return;
    const els = this.messageElements();
    let index = this._activeActionsId
      ? els.findIndex((m) => m.messageId === this._activeActionsId)
      : -1;
    let repairFocus = false;
    if (index < 0) {
      if (this._activeActionsId && this._activeActionsIndex >= 0) {
        // The active message left.
        repairFocus = this._actionsFocusId === this._activeActionsId && focusedElement() === null;
        index = els.length > 0 ? Math.min(this._activeActionsIndex, els.length - 1) : -1;
      } else {
        index = this.lastVisibleMessageIndex(els);
      }
      this._activeActionsId = index >= 0 ? els[index].messageId : '';
    }
    this._activeActionsIndex = index;
    const open = this.contextMenuAsSheet ? '' : (this.contextMenuMessage?.id ?? '');
    for (let i = 0; i < els.length; i++) {
      const tab = i === index ? 0 : -1;
      if (els[i].actionsTabIndex !== tab) els[i].actionsTabIndex = tab;
      const expanded = els[i].messageId === open;
      if (els[i].actionsExpanded !== expanded) els[i].actionsExpanded = expanded;
    }
    if (!repairFocus) return;
    this._actionsFocusId = '';
    if (index >= 0) {
      const target = els[index];
      void target.updateComplete.then(() => target.actionsButton?.focus());
    } else if (this.filtered) {
      void this.updateComplete.then(() =>
        this.shadowRoot?.querySelector<HTMLElement>('.star-filter-empty sl-button')?.focus()
      );
    }
  }

  /**
   * The last rendered message whose box is inside the scroller; else the last one that overlaps
   * it (a message taller than the view); else the last.
   */
  private lastVisibleMessageIndex(
    els: Array<import('./chat-message.js').ScionChatMessage>
  ): number {
    if (els.length === 0) return -1;
    const scroller = this.shadowRoot?.querySelector<HTMLElement>('.messages-scroll');
    if (scroller) {
      const view = scroller.getBoundingClientRect();
      let overlapping = -1;
      for (let i = els.length - 1; i >= 0; i--) {
        const r = els[i].getBoundingClientRect();
        if (r.height <= 0) continue;
        if (r.top >= view.top && r.bottom <= view.bottom) return i;
        if (overlapping < 0 && r.bottom > view.top && r.top < view.bottom) overlapping = i;
      }
      if (overlapping >= 0) return overlapping;
    }
    return els.length - 1;
  }

  /** Up/Down/Home/End on a More actions button: move the tab stop and focus. */
  private handleActionsNav = (e: Event): void => {
    const { messageId, key } = (e as CustomEvent<{ messageId: string; key: string }>).detail;
    const els = this.messageElements();
    const from = els.findIndex((m) => m.messageId === messageId);
    if (from < 0) return;
    let to = from;
    if (key === 'ArrowUp') to = Math.max(0, from - 1);
    else if (key === 'ArrowDown') to = Math.min(els.length - 1, from + 1);
    else if (key === 'Home') to = 0;
    else if (key === 'End') to = els.length - 1;
    const target = els[to];
    this.setActiveActions(target.messageId);
    void target.updateComplete.then(() => target.actionsButton?.focus());
  };

  /** A More actions button was activated (or Shift+F10 / ContextMenu on it). */
  private handleActionsOpen = (e: Event): void => {
    const { messageId } = (e as CustomEvent<{ messageId: string }>).detail;
    const msg = this.messageMap.get(messageId);
    const el = this.messageElement(messageId);
    if (!msg || !el) return;
    const r = (el.actionsButton ?? el).getBoundingClientRect();
    this.openMessageMenu(msg, { x: r.left, y: r.bottom });
  };

  /** Shift+F10 / ContextMenu on a message focused by a jump opens its menu. */
  private handleMessageHostKeydown(e: KeyboardEvent, msg: Message): void {
    if (e.composedPath()[0] !== e.currentTarget) return;
    if (e.key !== 'ContextMenu' && !(e.key === 'F10' && e.shiftKey)) return;
    e.preventDefault();
    const r = (e.currentTarget as HTMLElement).getBoundingClientRect();
    this.openMessageMenu(msg, { x: r.left + 16, y: r.top + 16 });
  }

  private handleActionsFocusIn = (e: FocusEvent): void => {
    const target = e.composedPath()[0];
    if (!(target instanceof HTMLElement) || !target.classList.contains('msg-actions')) return;
    const host = (target.getRootNode() as ShadowRoot).host as
      | import('./chat-message.js').ScionChatMessage
      | undefined;
    if (host?.messageId) {
      this._actionsFocusId = host.messageId;
      if (this._activeActionsId !== host.messageId) this.setActiveActions(host.messageId);
    }
  };

  /** Focus moved somewhere else on purpose: no repair is owed. */
  private handleActionsFocusOut = (e: FocusEvent): void => {
    if (e.relatedTarget) this._actionsFocusId = '';
  };

  /**
   * Follow the message a popup menu was opened on. A scroll the user makes
   * (wheel, touch, a scroll key, a scrollbar grab) dismisses the menu, as
   * before. A scroll the user did not make (a jump's smooth scroll still
   * settling, its correction, a late layout shift) moves the menu with its
   * message instead, so a menu opened right after a jump lands is not lost;
   * it closes only if the message leaves the view.
   */
  private trackMenuAnchor(messageId: string): void {
    this.untrackMenuAnchor();
    if (this.contextMenuAsSheet) return;
    const el = this.shadowRoot?.getElementById(`msg-${messageId}`);
    this._menuAnchor = { messageId, top: el ? el.getBoundingClientRect().top : null };
    this._menuUserScrolled = false;
    for (const type of ['wheel', 'touchmove'] as const) {
      document.addEventListener(type, this.handleMenuUserScroll, { capture: true, passive: true });
    }
    document.addEventListener('keydown', this.handleMenuUserScrollKey, { capture: true });
    document.addEventListener('pointerdown', this.handleMenuScrollbarGrab, { capture: true });
  }

  private untrackMenuAnchor(): void {
    this._menuAnchor = null;
    for (const type of ['wheel', 'touchmove'] as const) {
      document.removeEventListener(type, this.handleMenuUserScroll, { capture: true });
    }
    document.removeEventListener('keydown', this.handleMenuUserScrollKey, { capture: true });
    document.removeEventListener('pointerdown', this.handleMenuScrollbarGrab, { capture: true });
  }

  private handleMenuUserScroll = (): void => {
    this._menuUserScrolled = true;
  };

  private handleMenuUserScrollKey = (e: KeyboardEvent): void => {
    if (!JUMP_SCROLL_CANCEL_KEYS.has(e.key)) return;
    if (isEditableKeydownTarget(e.composedPath()[0])) return;
    // Arrow keys, Home/End and Space inside the open menu move between its
    // items; they scroll nothing.
    if (isInOpenMenu(e)) return;
    this._menuUserScrolled = true;
  };

  /** A pointer down on the scroller itself (not a row) is a scrollbar grab. */
  private handleMenuScrollbarGrab = (e: PointerEvent): void => {
    const target = e.composedPath()[0];
    if (target instanceof HTMLElement && target.classList.contains('messages-scroll')) {
      this._menuUserScrolled = true;
    }
  };

  /**
   * The thread scrolled while a popup menu is open: dismiss it after a
   * user scroll, otherwise move it with its message (see trackMenuAnchor).
   */
  private followMenuAnchor(scrollEl: HTMLElement): void {
    const anchor = this._menuAnchor;
    const dismiss = (): void => {
      this.closeContextMenu();
      this._menuFocus.restoreIfLost();
    };
    if (this._menuUserScrolled || !anchor || anchor.top === null) {
      dismiss();
      return;
    }
    const el = this.shadowRoot?.getElementById(`msg-${anchor.messageId}`);
    if (!el) {
      dismiss();
      return;
    }
    const rect = el.getBoundingClientRect();
    const view = scrollEl.getBoundingClientRect();
    if (rect.bottom <= view.top || rect.top >= view.bottom) {
      dismiss();
      return;
    }
    const delta = rect.top - anchor.top;
    if (Math.abs(delta) < 0.5) return;
    anchor.top = rect.top;
    this.contextMenuPosition = {
      x: this.contextMenuPosition.x,
      y: this.contextMenuPosition.y + delta,
    };
  }

  /**
   * Touch devices have no right-click, and a
   * long-press (which would otherwise fire `contextmenu`) is consumed by
   * iOS's native text-selection gesture instead. A plain tap opens the same
   * context menu a desktop right-click would, positioned at the tap point,
   * so touch users have a reachable path to reply/edit/delete/copy.
   */
  private handleMessageTap(e: MouseEvent, msg: Message): void {
    // Desktop has a working right-click menu (and the always-visible More
    // actions dots) — only intervene on devices that cannot hover.
    if (!window.matchMedia('(hover: none)').matches) return;

    // Walk the composed path up to the message host so controls and overlays
    // inside nested shadow roots (<scion-chat-decisions>, <sl-dialog>,
    // <scion-command-confirm-dialog>, <sl-checkbox>, <sl-button>, <sl-icon>)
    // are recognized instead of stopping at an inner shadow boundary.
    // `summary` toggles a <details> (a set's decision-response answers).
    if (this.eventMatchesInMessagePath(e, ScionChatThread.MESSAGE_TAP_IGNORE_SELECTOR)) {
      return;
    }

    this.handleMessageContextMenu(e, msg);
  }

  /** Dismiss context menu on Escape key. */
  private handleContextMenuKeydown = (e: KeyboardEvent): void => {
    if (e.key === 'Escape') {
      this.closeContextMenu();
      this._menuFocus.restore();
    }
  };

  /** Close the context menu. */
  private closeContextMenu(): void {
    this.contextMenuAgent = null;
    this.contextMenuMessage = null;
    this.contextMenuLinkHref = null;
    document.removeEventListener('keydown', this.handleContextMenuKeydown);
    this.untrackMenuAnchor();
    if (this.starsActive) this.syncActionsTabStop();
  }

  /** Context menu: Reply to the right-clicked message. */
  private handleContextMenuReply(): void {
    const msg = this.contextMenuMessage;
    this.closeContextMenu();
    if (!msg) return;
    this.seedReply(msg);
  }

  /** Context menu: Reply all to the right-clicked message. */
  private handleContextMenuReplyAll(target?: Message): void {
    const msg = target ?? this.contextMenuMessage;
    this.closeContextMenu();
    if (!msg) return;
    this.seedReplyAll(msg);
  }

  /** Other participants @-mentioned in `msg` prose (excluding self and sender). */
  private replyAllTargets(msg: Message): Participant[] {
    return resolveReplyAllTargets(
      msg,
      { members: this.members, agentMembers: this.agentMembers },
      this.selfUserId()
    );
  }

  /** Context menu: Edit the right-clicked message. */
  private handleContextMenuEdit(): void {
    const msg = this.contextMenuMessage;
    this.closeContextMenu();
    if (!msg) return;
    this.seedEdit(msg);
  }

  /** Start a reply to `msg` in the composer. */
  private seedReply(msg: Message): void {
    this.composerEditMessage = null; // Cancel any pending edit
    this.composerReplyTo = {
      messageId: msg.id,
      senderName: this.getSenderDisplayName(msg) || msg.sender,
      content: replyToContent(msg.msg),
      sender: msg.sender,
      senderId: msg.senderId,
    };
  }

  /**
   * Start a reply to `msg` and pre-fill `@`-mentions for the other mentioned
   * participants. When `msg`'s sender is an agent, prefix with `'cc '` so the
   * hub keeps the reply-target agent instead of applying leading-mention override.
   */
  private seedReplyAll(msg: Message): void {
    const slugs = this.replyAllTargets(msg).map((p) => p.insertSlug);
    const leadIn = this.isSenderAgent(msg) ? 'cc ' : '';
    this.seedReply(msg);
    if (slugs.length === 0) return;
    void this.updateComplete.then(() => {
      const composer = this.shadowRoot?.querySelector(
        'scion-chat-composer'
      ) as ScionChatComposer | null;
      composer?.seedMentions(slugs, { leadIn });
    });
  }

  /** Start an edit of `msg` in the composer. */
  private seedEdit(msg: Message): void {
    this.composerReplyTo = null; // Cancel any pending reply
    this.composerEditMessage = { messageId: msg.id, content: msg.msg };
  }

  /** Context menu: Delete the right-clicked message. */
  private async handleContextMenuDelete(): Promise<void> {
    const msg = this.contextMenuMessage;
    this.closeContextMenu();
    if (!msg) return;

    const confirmed = window.confirm('Delete this message? This cannot be undone.');
    if (!confirmed) return;

    try {
      const res = await apiFetch(
        `/api/v1/chat/conversations/${encodeURIComponent(this.conversationKey)}/messages/${encodeURIComponent(msg.id)}`,
        { method: 'DELETE' }
      );
      if (!res.ok) {
        const errMsg = await extractApiError(res, 'Failed to delete message');
        this.sendError = errMsg;
      }
    } catch (err) {
      this.sendError = err instanceof Error ? err.message : 'Failed to delete message';
    }
  }

  /** Context menu: Copy message text to clipboard. */
  private handleContextMenuCopyText(): void {
    const msg = this.contextMenuMessage;
    this.closeContextMenu();
    if (!msg) return;
    void copyWithToast(msg.msg);
  }

  /** Context menu: Copy link to message. */
  private handleContextMenuCopyLink(): void {
    const msg = this.contextMenuMessage;
    this.closeContextMenu();
    if (!msg) return;
    const url = `${window.location.origin}${window.location.pathname}#msg-${encodeURIComponent(msg.id)}`;
    void copyWithToast(url);
  }

  /** Context menu: Set `agentSlug` as the thread default. */
  private async handleSetDefaultAgent(agentSlug: string): Promise<void> {
    this.closeContextMenu();
    if (!agentSlug || !this.conversationKey || this.isDM) return;

    try {
      const body: Record<string, unknown> = {
        defaultAgent: agentSlug,
      };
      const res = await apiFetch(
        `/api/v1/chat/topics/${encodeURIComponent(this.conversationKey)}`,
        {
          method: 'PATCH',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify(body),
        }
      );
      if (res.ok) {
        this.dispatchEvent(
          new CustomEvent('default-agent-changed', {
            detail: { defaultAgent: agentSlug },
            bubbles: true,
            composed: true,
          })
        );
      }
    } catch {
      // Non-critical
    }
  }

  /** Context menu: Open a terminal for `agentId`. */
  private handleOpenAgentTerminal(agentId: string): void {
    this.closeContextMenu();
    if (!agentId) return;
    openTerminal(agentId);
  }

  /** Context menu: Open `agentId` in `projectId`'s dependency graph. */
  private handleOpenAgentGraph(agentId: string, projectId: string): void {
    this.closeContextMenu();
    if (!agentId || !projectId) return;
    navigateTo(agentGraphHref(projectId, agentId));
  }

  /** Context menu: Open private MCP authorization review for `agentId`. */
  private handleOpenAgentMcpAuth(agentId: string): void {
    this.closeContextMenu();
    if (!agentId) return;
    navigateTo(
      mcpAuthHref(agentId, {
        returnTo: stripBasePath(window.location.pathname),
        conversationKey: this.conversationKey || null,
      })
    );
  }

  // ---------------------------------------------------------------------------
  // Path-link file preview (#1148)
  // ---------------------------------------------------------------------------

  /**
   * Resolve the best-available project id for a path-link click.
   *
   * For project-scoped threads, the thread's own `projectId` is correct and
   * takes priority. But a DM's thread-level `projectId` is not a project the
   * DM belongs to — it's whatever project the user happened to be viewing
   * before opening the DM (`inheritedProjectId()`), kept around only for
   * attachment uploads. Using it here would resolve links against an
   * unrelated project (silently opening the wrong `/workspace` file, or
   * 404ing on a scratchpad path that project doesn't declare). So in a DM we
   * never fall back to it. Order of preference in a DM:
   *
   *   1. The message's own project — `senderProjectId` (server-derived) or
   *      `projectId` (set on the agent-to-user outbound path, which never
   *      sets `senderProjectId`; also the hub's user-to-agent send path
   *      stamps this from the peer agent's project, so a persisted or
   *      SSE-delivered message in an agent DM always carries it).
   *   2. The DM peer agent's project (see {@link peerAgentProjectId}: the
   *      global agent map, the agent store's hub list, or one read of the
   *      peer per conversation). This only fills a narrow, real gap: the client's
   *      own optimistic message (`optimisticMsg.projectId = ''` above) has
   *      no project yet because it hasn't round-tripped the server. The
   *      peer agent is not an unrelated project — it is who the DM is with.
   *   3. Nothing — return '' so the caller shows the "could not determine
   *      which project" error instead of guessing at an unrelated project.
   */
  private resolvePathLinkProjectId(msg: Message | undefined): string {
    return resolveMessageProjectId({
      isDM: this.isDM,
      threadProjectId: this.projectId,
      ...(msg?.senderProjectId ? { senderProjectId: msg.senderProjectId } : {}),
      ...(msg?.projectId ? { messageProjectId: msg.projectId } : {}),
      peerAgentProjectId: this.peerAgentProjectId(),
    });
  }

  /**
   * Feed one admitted message's attachments and detected container paths to
   * the recent-files recorder. `refs` are the modern (W7) attachment refs
   * already resolved for this message; historical wave-1 paths live on
   * `msg.attachments`.
   *
   * Never called for drafts, failed sends, or the client's own optimistic
   * placeholder — every call site below only reaches this once a message is
   * either loaded from history or accepted by the server.
   */
  private recordRecentFiles(
    msg: Message,
    refs: import('./chat-message.js').AttachmentRefInfo[],
    opts: {
      provisional?: boolean;
      scopeGeneration?: number;
      /**
       * Conversation key to record under, snapshotted by the caller before
       * an `await` that could let `this.conversationKey` move on to a
       * different conversation. Defaults to the live value for callers with
       * no such gap (e.g. the synchronous SSE hook).
       */
      conversationKey?: string;
      /**
       * Resolved project id to record under, snapshotted the same way (and
       * for the same reason) as `conversationKey`. `''` is a valid, explicit
       * "no project resolved" — distinct from omitting the option, which
       * falls back to resolving fresh from `msg`.
       */
      projectId?: string;
    } = {}
  ): void {
    const conversationKey = opts.conversationKey ?? this.conversationKey;
    const projectId =
      opts.projectId !== undefined ? opts.projectId : this.resolvePathLinkProjectId(msg);
    chatRecentFiles.ingest(
      {
        id: msg.id,
        conversationKey,
        sentAt: msg.createdAt,
        text: msg.msg,
        ...(msg.attachments && msg.attachments.length > 0
          ? { legacyAttachmentPaths: msg.attachments }
          : {}),
      },
      refs,
      {
        ...(projectId ? { projectId } : {}),
        ...(opts.provisional ? { provisional: true } : {}),
      },
      opts.scopeGeneration !== undefined ? { scopeGeneration: opts.scopeGeneration } : {}
    );
  }

  /**
   * Apply {@link recordRecentFiles} to every message in a history/backfill/
   * around-message page. Excludes `type === 'mention'` fan-out copies — the
   * same filter `mergeMessages`/the message getters apply before display —
   * so a recorded file's provenance never points at a message id the thread
   * itself never shows.
   */
  private recordRecentFilesForHistory(items: Message[], scopeGeneration: number): void {
    for (const msg of items) {
      if (isHiddenMessageType(msg.type)) continue;
      this.recordRecentFiles(msg, this.getMessageAttachmentRefs(msg.id), { scopeGeneration });
    }
  }

  /** The DM peer agent's id; empty when this isn't an agent DM. */
  private peerAgentId(): string {
    if (!this.isAgentDM) return '';
    return this.conversationKey.split(':')[2] || '';
  }

  /**
   * The DM peer agent's project id, with no network call. Looked up, in
   * order, in the global agent map (the current view's own full rows, such
   * as the agent detail page's seed of its agent), in the agent store's hub
   * list, and in this conversation's single-agent read (see
   * {@link resolvePeerAgentProject}). Empty when this isn't an agent DM or
   * none of them has the peer.
   */
  private peerAgentProjectId(): string {
    const peerAgentId = this.peerAgentId();
    if (!peerAgentId) return '';
    const known = this.knownPeerAgentProjectId(peerAgentId);
    if (known) return known;
    const read = this._peerAgentProject;
    return read?.conversationKey === this.conversationKey ? read.projectId : '';
  }

  /** The peer's project from the global agent map, then the store's hub list. */
  private knownPeerAgentProjectId(peerAgentId: string): string {
    return this.knownPeerAgent(peerAgentId)?.projectId || '';
  }

  /**
   * The peer's row that carries a project: the global agent map's, then the
   * store's hub list's. Undefined when neither has one.
   */
  private knownPeerAgent(peerAgentId: string): Agent | undefined {
    const fromView = stateManager.getAgent(peerAgentId);
    if (fromView?.projectId) return fromView;
    const hub = agentStore.peek({ scope: 'hub' });
    const fromHub = hub ? agentIndexOf(hub).get(peerAgentId) : undefined;
    return fromHub?.projectId ? fromHub : undefined;
  }

  /**
   * Tell the page who the open agent DM's peer is. The page names the peer
   * and fills the members sidebar from it when it had no row for the agent
   * of its own when the DM opened (a DM opened by URL).
   */
  private resolveAgentAvatarByIdOrSlug(
    agentId?: string,
    slug?: string
  ): ResolvedAgentAvatar | undefined {
    if (!this._agentAvatarIndex) {
      const byId = new Map<string, ResolvedAgentAvatar>();
      const bySlug = new Map<string, ResolvedAgentAvatar>();
      for (const m of this.agentMembers) {
        if (!m.avatar) continue;
        byId.set(m.id, m.avatar);
        if (m.slug) bySlug.set(m.slug.toLowerCase(), m.avatar);
      }
      this._agentAvatarIndex = { byId, bySlug };
    }
    if (agentId) {
      const byId = this._agentAvatarIndex.byId.get(agentId);
      if (byId) return byId;
      const fromState = stateManager.getAgent?.(agentId)?.avatar;
      if (fromState) return fromState;
    }
    if (slug) {
      const bySlug = this._agentAvatarIndex.bySlug.get(slug.toLowerCase());
      if (bySlug) return bySlug;
    }
    return undefined;
  }

  private resolveSenderAvatar(msg: Message): ResolvedAgentAvatar | undefined {
    const slug = msg.sender?.startsWith('agent:') ? msg.sender.slice(6) : undefined;
    return this.resolveAgentAvatarByIdOrSlug(msg.senderId, slug);
  }

  private reportPeerAgent(
    conversationKey: string,
    agentId: string,
    agent: Partial<Agent>,
    projectId: string
  ): void {
    this.dispatchEvent(
      new CustomEvent<PeerAgentResolvedDetail>('peer-agent-resolved', {
        detail: {
          conversationKey,
          agentId,
          name: agent.name || agent.slug || '',
          projectId,
          ...(agent.avatar ? { avatar: agent.avatar } : {}),
        },
        bubbles: true,
        composed: true,
      })
    );
  }

  /**
   * Read the DM peer agent once per conversation (`GET /api/v1/agents/{id}`)
   * when neither the global agent map nor the store's hub list has it — the
   * thread opened directly, say, with no hub list loaded. The hub list is
   * not loaded for this: on a large hub that would walk every agent for one
   * id. A failed read is not cached, so the next open of the conversation
   * reads again. Either way the peer is reported to the page: from the row
   * already held, with no request, or from the read.
   */
  private async resolvePeerAgentProject(): Promise<void> {
    const conversationKey = this.conversationKey;
    const peerAgentId = this.peerAgentId();
    if (!peerAgentId) return;
    const known = this.knownPeerAgent(peerAgentId);
    if (known) {
      this.reportPeerAgent(conversationKey, peerAgentId, known, known.projectId || '');
      return;
    }
    const cached = this._peerAgentProject;
    if (cached?.conversationKey === conversationKey) {
      // Back on a conversation already read (after a switch away, say): the
      // page that asked may be showing it again, so report it again.
      if (cached.done) {
        this.reportPeerAgent(conversationKey, peerAgentId, { name: cached.name }, cached.projectId);
      }
      return;
    }
    const read = { conversationKey, projectId: '', name: '', done: false };
    this._peerAgentProject = read;
    try {
      const res = await apiFetch(`/api/v1/agents/${encodeURIComponent(peerAgentId)}`, {
        suppressAccessDeniedToast: true,
      });
      if (!res.ok) throw new Error(`HTTP ${res.status}`);
      const agent = (await res.json()) as Partial<Agent>;
      read.projectId = agent.projectId || '';
      read.name = agent.name || agent.slug || '';
      read.done = true;
      if (this._peerAgentProject === read && this.conversationKey === conversationKey) {
        this.reportPeerAgent(conversationKey, peerAgentId, agent, read.projectId);
      }
    } catch {
      // Non-critical: path links in this DM fall back to the message's own project.
      if (this._peerAgentProject === read) this._peerAgentProject = null;
    }
  }

  /**
   * Handle path-link-click event from a chat message. Resolution and
   * validation are synchronous now that loading/error state moved into
   * <scion-chat-file-preview>; this only ever sets which path to preview.
   */
  private handlePathLinkClick(e: CustomEvent<{ path: string }>, msg?: Message): void {
    const containerPath = e.detail.path;
    const resolvedProjectId = this.resolvePathLinkProjectId(msg);

    if (!resolvedProjectId) {
      this.sendError = PATH_LINK_NO_PROJECT_ERROR;
      setTimeout(() => {
        if (this.sendError === PATH_LINK_NO_PROJECT_ERROR) {
          this.sendError = null;
        }
      }, 4000);
      return;
    }

    const target = parseContainerPath(containerPath);
    if (!target) {
      this.sendError = 'Cannot open file: unrecognized path format';
      setTimeout(() => {
        if (this.sendError === 'Cannot open file: unrecognized path format') {
          this.sendError = null;
        }
      }, 4000);
      return;
    }

    const fileName = containerPath.split('/').pop() || containerPath;

    // Loading/error/image/binary state lives inside the reusable
    // <scion-chat-file-preview>; this component only owns which path is
    // being previewed.
    this.filePreview = {
      kind: 'path',
      projectId: resolvedProjectId,
      containerPath,
      location: target,
      name: fileName,
    };
  }

  /**
   * Handle gcs-link-click event from a chat message. Unlike a path-link
   * click, there is no project resolution and no further validation here:
   * chat-message already parsed and validated the URI, and the hub derives
   * every authorization decision itself from the message id.
   */
  private handleGcsLinkClick(
    e: CustomEvent<{ bucket: string; object: string; name: string; messageId: string }>
  ): void {
    const { bucket, object, name, messageId } = e.detail;
    this.filePreview = { kind: 'gcs', messageId, bucket, object, name };
  }

  /** Whether the caller can publish artifacts in at least one project. */
  @state() private canPublishArtifacts = true;

  /** Attachment currently open in the Save as artifact dialog, or null. */
  @state() private saveAttachmentTarget: SaveAttachmentTarget | null = null;

  private publishCheckScope = '';
  private publishCheckGen = 0;

  /**
   * Refresh whether the caller can publish artifacts anywhere (checking the
   * conversation's project first when set, then global and other readable
   * projects). Read-only members of a project can still save attachments to
   * another project they can publish in (ptone/scion#4599).
   */
  private refreshPublishRights(): void {
    if (!isFeatureEnabled(ATTACHMENT_ARTIFACTS_FLAG)) {
      this.publishCheckScope = '';
      this.canPublishArtifacts = true;
      return;
    }
    const scopeKey = this.isDM ? '__dm__' : this.projectId || '__group__';
    if (this.publishCheckScope === scopeKey) return;
    this.publishCheckScope = scopeKey;
    const gen = ++this.publishCheckGen;
    void canPublishAnywhere({ preferredProjectId: this.isDM ? '' : this.projectId })
      .then((ok) => {
        if (gen === this.publishCheckGen) this.canPublishArtifacts = ok;
      })
      .catch(() => {
        if (gen === this.publishCheckGen) this.publishCheckScope = '';
      });
  }

  /** Open the Save as artifact dialog for an attachment. */
  private handleSaveAttachmentAsArtifact = (
    e: CustomEvent<{ attachment: SaveAttachmentTarget }>
  ): void => {
    const attachment = e.detail?.attachment;
    if (!attachment) return;
    this.saveAttachmentTarget = attachment;
  };

  /** Post the newly saved artifact chip into the current conversation thread. */
  private handleAttachmentArtifactPost = (e: CustomEvent<AttachmentArtifactPostDetail>): void => {
    const ref = e.detail?.ref;
    if (!ref) return;
    void this.handleChatSendV2(
      new CustomEvent<ChatSendDetail>('chat-send', {
        detail: {
          text: '',
          interrupt: false,
          mentions: [],
          attachmentIds: [],
          artifactRefs: [ref],
          onSuccess: () => {},
          onError: (msg) => {
            showToast(msg || 'Could not post artifact', 'danger');
          },
        },
      })
    );
  };

  /** Close the file preview dialog. */
  private closeFilePreview(): void {
    this.filePreview = null;
  }

  /** Render the file preview overlay dialog and Save as artifact dialog. */
  private renderFilePreview() {
    return html`
      ${this.filePreview
        ? html`
            <scion-chat-file-preview
              .target=${this.filePreview}
              .currentUserId=${this.currentUserId}
              ?allowSaveAsArtifact=${true}
              .canPublishArtifacts=${this.canPublishArtifacts}
              @chat-file-preview-close=${() => this.closeFilePreview()}
              @save-attachment-as-artifact=${this.handleSaveAttachmentAsArtifact}
            ></scion-chat-file-preview>
          `
        : nothing}
      ${this.saveAttachmentTarget
        ? html`
            <scion-attachment-save-dialog
              .open=${this.saveAttachmentTarget !== null}
              .attachment=${this.saveAttachmentTarget}
              .defaultProjectId=${this.isDM ? '' : this.projectId}
              .canPostToThread=${this.isDM || this.canPost}
              @attachment-artifact-post=${this.handleAttachmentArtifactPost}
              @attachment-save-closed=${() => {
                this.saveAttachmentTarget = null;
              }}
            ></scion-attachment-save-dialog>
          `
        : nothing}
    `;
  }

  /** Focus the composer textarea when clicking the message area background. */
  private handleMessageAreaClick(e: MouseEvent): void {
    const target = e.target as HTMLElement;
    // Don't steal focus from interactive elements or message content
    if (
      target.closest(
        'a, button, input, textarea, sl-menu-item, sl-dropdown, scion-chat-message, scion-chat-system-line, scion-chat-interagent-marker'
      )
    ) {
      return;
    }
    const composer = this.shadowRoot?.querySelector('scion-chat-composer');
    if (composer) {
      const slTextarea = (composer as LitElement).shadowRoot?.querySelector('sl-textarea');
      if (slTextarea) {
        focusElement(slTextarea);
      }
    }
  }

  // ---------------------------------------------------------------------------
  // Send message
  // ---------------------------------------------------------------------------

  // DEPRECATED(wave-1): agentId-based send — remove after v2 is stable and flag is permanently ON.
  private async handleChatSend(e: CustomEvent<ChatSendDetail>): Promise<void> {
    const { text, interrupt, mentions, onSuccess } = e.detail;
    if (!text || this.sending) return;

    this.sending = true;
    this.sendError = null;

    try {
      // Build the POST body, including mentions when present.
      const body: Record<string, unknown> = {
        structured_message: { msg: text },
        interrupt,
      };
      if (mentions && mentions.length > 0) {
        body.mentions = mentions;
      }
      const clientTz = autoDetectedClientTimeZone();
      if (clientTz) {
        body.client_timezone = clientTz;
      }

      const res = await apiFetch(`/api/v1/agents/${encodeURIComponent(this.agentId)}/message`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(body),
      });

      if (!res.ok) {
        this.sendError = await extractApiError(res, 'Failed to send message');
      } else {
        // Only parse the JSON body when mentions were sent (O1 fix).
        if (mentions && mentions.length > 0) {
          try {
            const contentType = res.headers.get('content-type');
            if (contentType && contentType.includes('application/json')) {
              const data = (await res.json()) as {
                message_id?: string;
                mention_results?: MentionResult[];
              };
              if (data?.message_id && data?.mention_results && data.mention_results.length > 0) {
                const updated = new Map(this.mentionResultsByMessageId);
                updated.set(data.message_id, data.mention_results);
                this.mentionResultsByMessageId = updated;
              }
            }
          } catch (err) {
            console.error('Failed to parse mention results response:', err);
          }
        }
        onSuccess();
      }
    } catch (err) {
      this.sendError = err instanceof Error ? err.message : 'Failed to send message';
    } finally {
      this.sending = false;
    }
  }

  // ---------------------------------------------------------------------------
  // Render
  // ---------------------------------------------------------------------------

  override render() {
    if (this.isV2) {
      return this.renderV2();
    }
    return html`
      <div class="thread-container">
        ${this.renderContent()} ${this.renderSendError()}
        ${this.canSend
          ? html`
              <scion-chat-composer
                .agents=${this.agents}
                @chat-send=${this.handleChatSend}
              ></scion-chat-composer>
            `
          : nothing}
        ${this.renderFilePreview()}
      </div>
    `;
  }

  /**
   * The notice that some messages' artifact refs could not be loaded
   * (ptone/scion#4295): one line for the thread, not one per message,
   * since a failed load covers a whole history page.
   */
  private renderArtifactRefsNotice(): TemplateResult | typeof nothing {
    if (this._artifactRefsUnavailable.size === 0) return nothing;
    return html`<div class="artifact-refs-notice" role="status">
      <sl-icon name="info-circle"></sl-icon>
      <span>Artifact references could not be loaded. Reload to try again.</span>
    </div>`;
  }

  /**
   * The send error. On a desktop layout, the full text, as it always was.
   * On a phone or tablet it is one line with an ellipsis, so its height
   * never changes with the frame; when the text is actually cut it is a
   * button that expands to the full text (its title carries it too).
   */
  private renderSendError(): TemplateResult | typeof nothing {
    if (!this.sendError) return nothing;
    const expandable =
      this._composerRoom.capped && (this.sendErrorTruncated || this.sendErrorExpanded);
    if (!expandable) return html`<div class="send-error">${this.sendError}</div>`;
    return html`
      <button
        type="button"
        class="send-error"
        title=${this.sendError}
        aria-expanded=${this.sendErrorExpanded ? 'true' : 'false'}
        ?data-expanded=${this.sendErrorExpanded}
        @click=${(): void => {
          this.sendErrorExpanded = !this.sendErrorExpanded;
        }}
      >
        ${this.sendError}
      </button>
    `;
  }

  /** On a phone or tablet, whether the one-line send error cuts its text. */
  private measureSendErrorTruncation(): void {
    if (!this._composerRoom.capped || !this.sendError || this.sendErrorExpanded) return;
    const el = this.shadowRoot?.querySelector<HTMLElement>('.send-error');
    if (!el) return;
    const truncated = el.scrollWidth > el.clientWidth + 1;
    if (truncated !== this.sendErrorTruncated) this.sendErrorTruncated = truncated;
  }

  /** Watches the send error's width on a phone or tablet (rotation, panels). */
  private _sendErrorObserver: ResizeObserver | null = null;
  private _observedSendError: Element | null = null;

  /**
   * Re-measure the send error's truncation whenever its width changes, not
   * only when the thread renders: a rotation can make a fitting error cut,
   * or a cut one fit.
   */
  private observeSendError(): void {
    const el = this._composerRoom.capped
      ? (this.shadowRoot?.querySelector('.send-error') ?? null)
      : null;
    if (el === this._observedSendError) return;
    this._sendErrorObserver?.disconnect();
    this._observedSendError = el;
    if (!el || typeof ResizeObserver === 'undefined') return;
    this._sendErrorObserver ??= new ResizeObserver(() => this.measureSendErrorTruncation());
    this._sendErrorObserver.observe(el);
  }

  /**
   * The message list (or the state message in its place) and the typing
   * indicator. On a desktop layout the indicator follows the list, as it
   * always did. On a phone or tablet it is the list's last item (see
   * renderContent()); with no list (the empty, loading and error states) it
   * shares a column with the state message, at its foot, and the composer
   * sizes its field from that column, so a typist arriving takes room from
   * the state message, never from the field.
   */
  private renderContentAndTyping(): TemplateResult {
    if (!this._composerRoom.capped) {
      return html`${this.renderContent()} ${this.renderTypingIndicator()}`;
    }
    if (!this.showsStateMessage) return html`${this.renderContent()}`;
    return html`<div class="state-area">
      ${this.renderContent()} ${this.renderTypingIndicator()}
    </div>`;
  }

  private renderV2() {
    if (this.filtered) return this.renderFilteredV2();
    return html`
      <div class="thread-container">
        ${this.renderInteragentToggle()} ${this.renderContentAndTyping()}
        <scion-chat-scheduled-list
          .conversationKey=${this.conversationKey}
          ?enabled=${this.scheduleSendAvailable}
          @chat-scheduled-restore=${this.handleScheduledRestore}
        ></scion-chat-scheduled-list>
        ${this.renderArtifactRefsNotice()} ${this.renderSendError()} ${this.renderArchivedBanner()}
        ${this.isDM || this.canPost ? this.renderComposerV2() : this.renderReadOnlyNotice()}
        ${this.renderContextMenu()} ${this.renderContextMenuSheet()} ${this.renderFilePreview()}
        ${this.starsActive
          ? html`<div class="star-live-region" role="status" aria-live="polite">
              ${this.starAnnouncement}
            </div>`
          : nothing}
      </div>
    `;
  }

  /**
   * The starred-only center: only the caller's starred messages, each
   * standalone, with the filter banner and Show all in place of the
   * composer (a send here would vanish from the filtered list). No
   * inter-agent exchanges, typing indicator or scheduled messages.
   */
  private renderFilteredV2(): TemplateResult {
    return html`
      <div class="thread-container" data-message-filter="starred">
        ${this.renderContent()}
        <div class="star-filter-banner" role="region" aria-label="Starred messages only">
          <sl-icon name="star-fill" aria-hidden="true"></sl-icon>
          <div class="star-filter-text">
            <strong>Starred messages only</strong>
            <span>Other messages in this conversation are omitted.</span>
          </div>
          <sl-button size="small" class="star-filter-show-all" @click=${this.handleShowAllMessages}>
            Show all messages
          </sl-button>
        </div>
        ${this.renderContextMenu()} ${this.renderContextMenuSheet()} ${this.renderFilePreview()}
        ${this.starsActive
          ? html`<div class="star-live-region" role="status" aria-live="polite">
              ${this.starAnnouncement}
            </div>`
          : nothing}
      </div>
    `;
  }

  private renderArchivedBanner() {
    if (!this.archived || !conversationLifecycleEnabled()) return nothing;
    return html`
      <div
        class="archived-banner"
        data-archived-banner
        role="region"
        aria-label="Archived conversation"
      >
        <sl-icon name="archive" aria-hidden="true"></sl-icon>
        <span class="archived-banner-text">${ARCHIVED_BANNER_TEXT}</span>
        <sl-button
          size="small"
          class="archived-banner-action"
          data-unarchive-btn
          ?loading=${this.unarchiving}
          @click=${() =>
            this.dispatchEvent(
              new CustomEvent('unarchive-conversation', { bubbles: true, composed: true })
            )}
        >
          Unarchive
        </sl-button>
      </div>
    `;
  }

  /**
   * Shown in place of the composer in a thread the caller may read but not
   * post in (no post action in its _capabilities); the text follows the
   * hub's reason.
   */
  private renderReadOnlyNotice() {
    return html`<div class="read-only-notice" role="status">
      ${readOnlyNoticeText(this.postDeniedReason)}
    </div>`;
  }

  /**
   * Non-blocking reply-bar warning when replying to an agent that is no longer
   * present in the loaded project agent list. Returns empty while the agent
   * list is unloaded/empty to avoid false positives during initial load.
   */
  private replyTargetWarning(): string {
    if (!this.composerReplyTo) return '';
    if (!this.agents || this.agents.length === 0) return '';
    const replyMsg = this.messageMap.get(this.composerReplyTo.messageId);
    const sender = this.composerReplyTo.sender || replyMsg?.sender || '';
    if (!sender.startsWith('agent:')) return '';
    const slug = sender.slice(6);
    if (!slug) return '';
    const senderId = this.composerReplyTo.senderId || replyMsg?.senderId || '';
    const isLive = this.agents.some(
      (a) => a.slug === slug || (senderId !== '' && a.id === senderId)
    );
    if (isLive) return '';
    return `@${slug} was deleted — mention a live agent with @ or this reply won't be delivered.`;
  }

  private renderComposerV2() {
    return html`
      <scion-chat-composer
        .agents=${this.agents}
        .members=${this.members}
        .mentionAgents=${this.mentionAgents}
        .mentionMembers=${this.mentionMembers}
        .defaultAgent=${this.defaultAgent}
        .conversationMode=${this.isDM ? 'dm' : 'thread'}
        .peerName=${this.peerName}
        .projectId=${this.projectId}
        .projectName=${this.projectName}
        .currentUserId=${this.currentUserId}
        .conversationKey=${this.conversationKey}
        .replyTo=${this.composerReplyTo}
        .replyTargetWarning=${this.replyTargetWarning()}
        .editMessage=${this.composerEditMessage}
        ?scheduleSendEnabled=${this.scheduleSendAvailable}
        ?wakeAvailable=${conversationSupportsScheduledWake(this.conversationKey)}
        ?disabled=${this.wakingConversationKey !== '' &&
        this.wakingConversationKey === this.conversationKey}
        @chat-cancel-reply=${this.handleComposerCancelReply}
        @chat-cancel-edit=${this.handleComposerCancelEdit}
        @chat-send=${this.handleChatSendV2}
        @chat-schedule=${this.handleChatScheduleV2}
        @chat-edit=${this.handleChatEditV2}
        @chat-typing=${() => this.sendTypingEvent()}
        @default-agent-change=${this.handleDefaultAgentChange}
      ></scion-chat-composer>
    `;
  }

  /** Render the toolbar with label + eye (show/hide) + expand/collapse icons. */
  private renderInteragentToggle() {
    if (!this.hasInteragentMessages) return nothing;

    return html`
      <div class="interagent-toggle-bar">
        <span class="interagent-label">Agent-agent messages:</span>
        <div class="interagent-icons">
          <sl-tooltip content=${this.interagentVisible ? 'Hide' : 'Show'}>
            <sl-icon-button
              name=${this.interagentVisible ? 'eye' : 'eye-slash'}
              label=${this.interagentVisible ? 'Hide agent messages' : 'Show agent messages'}
              @click=${this.toggleInteragentVisibility}
            ></sl-icon-button>
          </sl-tooltip>
          <sl-tooltip content=${this.interagentExpandAll ? 'Collapse all' : 'Expand all'}>
            <sl-icon-button
              name=${this.interagentExpandAll ? 'chevron-up' : 'chevron-down'}
              label=${this.interagentExpandAll ? 'Collapse all' : 'Expand all'}
              @click=${this.toggleAllInteragent}
            ></sl-icon-button>
          </sl-tooltip>
        </div>
      </div>
    `;
  }

  /** Toggle visibility of all inter-agent markers. */
  private toggleInteragentVisibility(): void {
    this.interagentVisible = !this.interagentVisible;
  }

  /** Toggle all inter-agent markers expanded/collapsed. */
  private toggleAllInteragent(): void {
    this.interagentExpandAll = !this.interagentExpandAll;
  }

  /** Render the typing indicator below messages, above the composer. */
  private renderTypingIndicator() {
    if (this.typingUsers.size === 0) return nothing;

    const names = Array.from(this.typingUsers.values()).map((v) => v.displayName);
    let text: string;
    if (names.length === 1) {
      text = `${names[0]} is typing...`;
    } else if (names.length === 2) {
      text = `${names[0]} and ${names[1]} are typing...`;
    } else {
      text = `${names[0]} and ${names.length - 1} others are typing...`;
    }

    return html`
      <div class="typing-indicator">
        <span class="typing-dots"> <span></span><span></span><span></span> </span>
        <span class="typing-text">${text}</span>
      </div>
    `;
  }

  /**
   * Whether renderContent() shows a state message (empty, loading or load
   * error) in place of the message list.
   */
  private get showsStateMessage(): boolean {
    if (this.messages.length > 0) return false;
    return this.loading || !!this.error || !this.hasInteragentMessages;
  }

  private renderContent() {
    if (this.loading && this.messages.length === 0) {
      return html`
        <div class="state-msg" role=${this.filtered ? 'status' : nothing}>
          <sl-spinner aria-hidden=${this.filtered ? 'true' : nothing}></sl-spinner>
          <span>${this.filtered ? 'Loading starred messages...' : 'Loading messages...'}</span>
        </div>
      `;
    }

    if (this.error && this.messages.length === 0) {
      return html`
        <div class="state-msg" role=${this.filtered ? 'alert' : nothing}>
          <sl-icon name="exclamation-triangle"></sl-icon>
          <span>${this.error}</span>
          <sl-button
            size="small"
            @click=${() => {
              this.loaded = false;
              this.loadHistory();
            }}
          >
            Retry
          </sl-button>
        </div>
      `;
    }

    if (this.filtered && this.messages.length === 0) {
      return html`
        <div class="state-msg star-filter-empty" role="status">
          <sl-icon name="star" aria-hidden="true"></sl-icon>
          <span>No starred messages in this conversation</span>
          <sl-button size="small" @click=${this.handleShowAllMessages}>Show all messages</sl-button>
        </div>
      `;
    }

    // A conversation with no direct messages is not necessarily empty: an agent
    // DM can carry inter-agent exchanges, which renderMessages() emits as
    // markers. Only show the empty state when there is nothing at all to render.
    if (this.messages.length === 0 && !this.hasInteragentMessages) {
      return html`
        ${this.renderRetentionNotice()}
        <div class="state-msg">
          <sl-icon name="chat-dots"></sl-icon>
          <span>No messages yet. Start a conversation!</span>
        </div>
      `;
    }

    return html`
      <div
        class="messages-scroll"
        role=${this.filtered ? 'region' : nothing}
        aria-label=${this.filtered ? 'Starred messages' : nothing}
        aria-busy=${this.filtered && this.loading ? 'true' : nothing}
        @scroll=${this.handleScroll}
        @click=${this.handleMessageAreaClick}
        @message-actions-nav=${this.handleActionsNav}
        @message-actions-open=${this.handleActionsOpen}
        @focusin=${this.handleActionsFocusIn}
        @focusout=${this.handleActionsFocusOut}
      >
        <div class="messages-list">
          ${this.loadingOlder
            ? html`<div class="loading-older"><sl-spinner></sl-spinner></div>`
            : nothing}
          ${this.renderRetentionNotice()}
          ${guard([this.messageRowsVersion, this.seenExpired], () => this.renderMessages())}
          ${
            // On a phone or tablet the typing indicator is the last item in
            // the list, so it takes no room from the composer and someone
            // starting to type never moves it; a list at the bottom keeps
            // it in view (see updated()).
            this._composerRoom.capped ? this.renderTypingIndicator() : nothing
          }
        </div>
        ${!this.pinnedToBottom
          ? html`
              <div class="jump-to-latest">
                <button class="jump-btn" @click=${this.handleJumpToLatest}>
                  <sl-icon name="arrow-down"></sl-icon>
                  Jump to latest
                </button>
              </div>
            `
          : nothing}
      </div>
    `;
  }

  private get seenExpired(): boolean {
    return this.peerReadAt > 0 && Date.now() - this.peerReadAt >= SEEN_VISIBLE_MS;
  }

  /**
   * The divider at the top of the thread saying where the hub's retention
   * policy cut its history: shown once the oldest page (the only one that
   * carries the marker) is loaded, outside the starred-only center, with
   * hub.chat_retention on.
   */
  private renderRetentionNotice() {
    if (!this.retentionPurgedBefore || this.filtered || !isFeatureEnabled(CHAT_RETENTION_FLAG)) {
      return nothing;
    }
    return renderRetentionDivider(this.retentionPurgedBefore);
  }

  private renderMessages() {
    // Rendered with lit/directives/repeat.js and stable keys (not index
    // position) so that hiding/showing inter-agent markers — which changes
    // how many divider rows precede later rows — does not shift the
    // identity of unrelated rows. Without stable keys, Lit's default
    // positional array diffing tears down and recreates every row after the
    // point where the row count changed, which loses per-element state such
    // as a marker's expanded/collapsed toggle (R4).
    const rows: Array<{ key: string; tpl: unknown }> = [];
    let lastDate = '';
    let prevSender = '';
    let prevRoutedTo = '';
    let prevTimestamp = 0;

    // Inter-agent messages are sorted at ingest (fetchInteragentExchanges).
    const iaMessages = this.interagentMessages;
    let iaIdx = 0;
    const hasIA = this.hasInteragentMessages;

    // Delivery state is a property of the conversation's tail, not of every
    // bubble: only the newest message this user sent carries it.
    const lastOwnMessageId = this.lastOwnMessageId();
    const seenExpired = this.seenExpired;
    const suppressNoRecipientNotice =
      this.evaluateNoRecipientNoticeFor(lastOwnMessageId).suppressed;

    // Unread divider: find the position of the last-read message so we can
    // insert the divider after it.
    let unreadDividerInserted = false;
    // null: no divider; -1: before the first message.
    let lastReadIdx: number | null = null;
    if (this.showUnreadDivider && this.lastReadMessageId) {
      lastReadIdx = this.unreadDividerIndex();
    }

    // Inter-agent messages are dated items like any other row: a run of
    // consecutive messages is split into one marker per calendar day (local
    // time), with the shared date-divider inserted between them exactly as
    // it appears between normal messages. `msgs` is time-sorted, so day
    // boundaries within it are contiguous.
    const pushInteragentGroups = (msgs: Message[]): void => {
      let groupStart = 0;
      // Cache the current group's date string rather than recomputing it
      // from msgs[groupStart] on every iteration of a long run.
      let groupDateStr = msgs.length > 0 ? this.rowTime(msgs[0]).dateLabel : '';
      for (let i = 1; i <= msgs.length; i++) {
        const atBoundary = i === msgs.length || this.rowTime(msgs[i]).dateLabel !== groupDateStr;
        if (!atBoundary) continue;
        const group = msgs.slice(groupStart, i);
        // Only a visible marker actually occupies a day in the timeline —
        // when inter-agent messages are hidden, don't advance lastDate or
        // emit a divider for them, or the next human message's own divider
        // (or a divider for a day with no visible content at all) would be
        // suppressed or left dangling with nothing under it.
        if (this.interagentVisible) {
          const groupDate = groupDateStr || 'Invalid Date';
          if (groupDate !== lastDate) {
            lastDate = groupDate;
            rows.push({ key: `day:${groupDate}`, tpl: renderDateDivider(groupDate) });
          }
        }
        rows.push({
          key: `ia:${group[0].id}`,
          tpl: html`
            <scion-chat-interagent-marker
              .messageCount=${group.length}
              .messages=${group}
              ?global-expanded=${this.interagentExpandAll}
              ?hidden=${!this.interagentVisible}
              conversation-key=${this.conversationKey}
            ></scion-chat-interagent-marker>
          `,
        });
        // Reset grouping after a marker so the next message shows its header.
        prevSender = '';
        prevRoutedTo = '';
        prevTimestamp = 0;
        groupStart = i;
        if (i < msgs.length) groupDateStr = this.rowTime(msgs[i]).dateLabel;
      }
    };

    for (let mi = 0; mi < this.messages.length; mi++) {
      const msg = this.messages[mi];
      // Used for both the inter-agent cutoff below and the sender-grouping
      // window further down — not tied to any single one of them.
      const { time: msgTime, dateLabel } = this.rowTime(msg);
      const dateStr = dateLabel || 'Invalid Date';

      // Collect all inter-agent messages that fall before this DM message
      // and split them into one marker per day.
      if (hasIA) {
        const pendingIA: Message[] = [];
        while (iaIdx < iaMessages.length && this.rowTime(iaMessages[iaIdx]).time < msgTime) {
          pendingIA.push(iaMessages[iaIdx]);
          iaIdx++;
        }
        if (pendingIA.length > 0) {
          pushInteragentGroups(pendingIA);
        }
      }

      // Date divider
      if (dateStr !== lastDate) {
        lastDate = dateStr;
        prevSender = '';
        prevRoutedTo = '';
        prevTimestamp = 0;
        rows.push({ key: `day:${dateStr}`, tpl: renderDateDivider(dateStr) });
      }

      // Unread divider: insert between the last-read message and the next one.
      if (!unreadDividerInserted && lastReadIdx !== null && mi > lastReadIdx) {
        unreadDividerInserted = true;
        rows.push({
          key: 'unread',
          tpl: html`
            <div class="unread-divider">
              <span class="unread-label">New messages</span>
            </div>
          `,
        });
        // Reset grouping so the first unread message shows its header.
        prevSender = '';
        prevRoutedTo = '';
        prevTimestamp = 0;
      }

      // System/state-change messages
      if (SYSTEM_MESSAGE_TYPES.has(msg.type)) {
        prevSender = '';
        prevRoutedTo = '';
        prevTimestamp = 0;
        const participantEvent =
          msg.type === 'system' && msg.sender === 'system'
            ? parseParticipantActivityRecipient(msg.recipient)
            : null;
        if (participantEvent) {
          const agentAvatar =
            participantEvent.principalKind === 'agent'
              ? this.resolveAgentAvatarByIdOrSlug(msg.recipientId, participantEvent.targetRef)
              : undefined;
          const avatarName = participantEvent.targetRef || msg.recipientId || '';
          const avatarSeed = msg.recipientId || participantEvent.targetRef || '';
          rows.push({
            key: `msg:${msg.id}`,
            tpl: html`
              <scion-chat-system-line
                variant="participant"
                message=${msg.msg}
                timestamp=${msg.createdAt}
                .agentAvatar=${agentAvatar}
                avatar-name=${avatarName}
                avatar-seed=${avatarSeed}
              ></scion-chat-system-line>
            `,
          });
          continue;
        }
        rows.push({
          key: `msg:${msg.id}`,
          tpl: html`
            <scion-chat-system-line
              message=${msg.msg}
              timestamp=${msg.createdAt}
              category=${msg.metadata?.['system_category'] || ''}
            ></scion-chat-system-line>
          `,
        });
        continue;
      }

      // In v2 mode, use currentUserId to determine own vs. others' messages.
      // Own messages (fromAgent=false): right-aligned, no header/avatar.
      // Others' messages — both users and agents (fromAgent=true): left-aligned with header/avatar.
      const isFromAgent = this.isV2
        ? this.currentUserId
          ? msg.senderId !== this.currentUserId
          : this.isSenderAgent(msg)
        : msg.senderId === this.agentId;
      // Routing is a property of the individual message, not the current UI
      // default-agent state. Use the per-message `recipient` field (set at
      // send time) so historical messages without a default agent don't
      // retroactively show a routing header.
      const isAgentSender = this.isSenderAgent(msg);
      const msgRoutedTo =
        !isAgentSender && msg.recipient && msg.recipient.startsWith('agent:')
          ? msg.recipient.slice(6)
          : '';
      // Grouping: consecutive *visible* messages from the same sender to the
      // same shown recipient within GROUP_WINDOW_MS. A recipient change
      // starts a new group so each header names the agent its run went to.
      const sameSender = msg.sender === prevSender;
      const sameRecipient = msgRoutedTo === prevRoutedTo;
      const withinWindow = msgTime - prevTimestamp < GROUP_WINDOW_MS;
      // In the starred-only center every message stands alone, with its own
      // author and time: neighbours there need not have been consecutive.
      const showHeader = this.filtered || !sameSender || !sameRecipient || !withinWindow;
      const senderDisplayName = this.isV2
        ? this.getSenderDisplayName(msg)
        : isFromAgent
          ? this.agentName || ''
          : '';

      // Phase-3: Get extension data for this message.
      const ext = this.v2MessageExtMap.get(msg.id);
      const rawReplyPreview = ext?.replyToId
        ? (this.v2ReplyPreviewMap.get(ext.replyToId) ?? null)
        : null;
      const replyPreview =
        rawReplyPreview && !rawReplyPreview.senderDeleted && ext?.replyToId
          ? (() => {
              const refMsg = this.messageMap.get(ext.replyToId);
              return refMsg && this.isSenderAgentDeleted(refMsg)
                ? { ...rawReplyPreview, senderDeleted: true }
                : rawReplyPreview;
            })()
          : rawReplyPreview;
      const senderDeleted = this.isSenderAgentDeleted(msg);
      rows.push({
        key: `msg:${msg.id}`,
        tpl: html`
          <scion-chat-message
            @contextmenu=${(e: MouseEvent) => this.handleMessageContextMenu(e, msg)}
            @mention-pointerdown=${(e: CustomEvent<MentionPointerDownDetail>): void =>
              this.handleMentionPointerDown(e, msg)}
            @mention-contextmenu=${(e: CustomEvent<MentionContextMenuDetail>): void =>
              this.handleMentionContextMenu(e, msg)}
            @pointerdown=${(e: PointerEvent) => this.handleMessagePress(e, msg)}
            @pointerup=${(e: PointerEvent) => this.handleMessagePress(e, msg)}
            @pointercancel=${(e: PointerEvent) => this.handleMessagePress(e, msg)}
            @keydown=${(e: KeyboardEvent) => this.handleMessageHostKeydown(e, msg)}
            @click=${(e: MouseEvent) => this.handleMessageTap(e, msg)}
            id="msg-${msg.id}"
            messageId=${msg.id}
            projectId=${this.resolvePathLinkProjectId(msg)}
            body=${msg.msg}
            sender=${msg.sender}
            senderId=${msg.senderId || ''}
            senderName=${senderDisplayName}
            .senderAvatar=${isAgentSender ? this.resolveSenderAvatar(msg) : undefined}
            senderAvatarUrl=${!isAgentSender ? this.senderInfo(msg).avatarUrl : ''}
            ?fromAgent=${isFromAgent}
            ?senderIsAgent=${isAgentSender}
            ?senderDeleted=${senderDeleted}
            agentSlug=${isFromAgent ? senderDisplayName : ''}
            timestamp=${msg.createdAt}
            .showHeader=${showHeader}
            ?urgent=${msg.urgent ?? false}
            ?broadcasted=${msg.broadcasted ?? false}
            channel=${msg.channel || ''}
            messageType=${msg.type || ''}
            .decisions=${msg.decisions}
            .decisionIntro=${msg.decisionIntro}
            .answerMode=${msg.answerMode}
            .answerability=${this.answerabilityFor(msg)}
            conversationLabel=${this.decisionConversationLabel}
            .decisionResponse=${msg.decisionResponse}
            .decisionResponseSet=${msg.decisionResponseSet}
            @decision-answered=${this.handleDecisionAnswered}
            @decision-jump=${this.handleDecisionJump}
            @decision-answer-denied=${this.handleDecisionAnswerDenied}
            @secret-request-jump=${this.handleSecretRequestJump}
            @command-request-jump=${this.handleCommandRequestJump}
            dispatchState=${this.deliveryStateFor(msg, lastOwnMessageId, seenExpired)}
            ?suppressNoRecipientNotice=${msg.id === lastOwnMessageId && suppressNoRecipientNotice}
            ?seen=${msg.id === lastOwnMessageId && this.isMessageSeen(msg)}
            ?interruptDowngraded=${this.interruptDowngradedIds.has(msg.id)}
            dispatchFailureReason=${msg.dispatchFailureReason || ''}
            dispatchFailureCode=${msg.dispatchFailureCode || ''}
            .attachments=${msg.attachments || EMPTY_ATTACHMENTS}
            .attachmentRefs=${this.getMessageAttachmentRefs(msg.id)}
            .artifactRefs=${this.getMessageArtifactRefs(msg.id)}
            .canPublishArtifacts=${this.canPublishArtifacts}
            .currentUserId=${this.currentUserId}
            ?isDirectConversation=${this.isDM || this.conversationKey.startsWith('dm:')}
            recipient=${msg.recipient || ''}
            recipientId=${msg.recipientId || ''}
            .members=${this.members}
            .execContainer=${this.currentUserExecContainer}
            .knownUsersByEmail=${this._knownUsersByEmail}
            .knownMentionSlugs=${this._knownMentionSlugs}
            routedTo=${msgRoutedTo}
            .replyPreview=${replyPreview}
            editedAt=${ext?.editedAt || ''}
            deletedAt=${ext?.deletedAt || ''}
            .reactions=${this.reactionsStore.get(msg.id)}
            ?canReact=${(this.isDM || this.canReact) && !this._pendingIdempotencyKeys.has(msg.id)}
            @reaction-toggle=${(e: CustomEvent<{ messageId: string; emoji: string }>) =>
              this.handleReactionToggle(e, msg)}
            ?starred=${this.starsActive && this.stars.state(msg.id) === 'starred'}
            ?actionsEnabled=${this.starsActive}
            senderProjectSlug=${msg.senderProjectId
              ? this.resolveProjectSlug(msg.senderProjectId)
              : ''}
            authorizingUserId=${msg.authorizingUserId || ''}
            delegationGrantId=${msg.delegationGrantId || ''}
            @scroll-to-message=${this.handleScrollToMessage}
            @path-link-click=${(e: CustomEvent<{ path: string }>) =>
              this.handlePathLinkClick(e, msg)}
            @gcs-link-click=${(
              e: CustomEvent<{ bucket: string; object: string; name: string; messageId: string }>
            ) => this.handleGcsLinkClick(e)}
            @save-attachment-as-artifact=${this.handleSaveAttachmentAsArtifact}
          ></scion-chat-message>
        `,
      });

      // Render per-mention delivery results footer under the message bubble
      // only when at least one secondary mention did not fully succeed
      // (O3, ptone/scion#2830, ptone/scion#2832, ptone/scion#11169).
      const msgMentionResults = this.mentionResultsByMessageId.get(msg.id);
      if (msgMentionResults && !ext?.deletedAt) {
        const primarySlug = msg.recipient?.startsWith('agent:')
          ? msg.recipient.slice(6).toLowerCase()
          : '';
        const secondaryResults = primarySlug
          ? msgMentionResults.filter((r) => r.slug.toLowerCase() !== primarySlug)
          : msgMentionResults;
        const downgraded = secondaryResults.filter(
          (r) => r.status === 'delivered' && r.interrupted === false
        );
        const held = secondaryResults.filter((r) => r.status === 'held');
        const deferred = secondaryResults.filter((r) => r.status === 'deferred');
        const failed = secondaryResults.filter((r) => FAILED_MENTION_STATUSES.has(r.status));
        if (downgraded.length > 0 || held.length > 0 || deferred.length > 0 || failed.length > 0) {
          rows.push({
            key: `mention:${msg.id}`,
            tpl: html`
              <div class="mention-results">
                ${downgraded.map(
                  (r) => html`
                    <sl-tooltip
                      content="Agent was not running yet; interrupt was downgraded to a queued message"
                      hoist
                    >
                      <span class="mention-badge mention-status mention-status-queued">
                        <sl-icon name="clock" aria-hidden="true"></sl-icon>
                        <span class="mention-slug">@${r.slug}</span> queued (not interrupted)
                      </span>
                    </sl-tooltip>
                  `
                )}
                ${held.map(
                  (r) => html`
                    <sl-tooltip
                      content=${r.error ||
                      (r.interrupted === false
                        ? 'Agent is suspended; interrupt was downgraded and message is queued until it resumes'
                        : 'Agent is suspended; message is queued until it resumes')}
                      hoist
                    >
                      <span class="mention-badge mention-held">
                        <sl-icon name="clock" aria-hidden="true"></sl-icon>
                        <span class="mention-slug">@${r.slug}</span> ${r.interrupted === false
                          ? 'queued until it resumes (not interrupted)'
                          : 'queued until it resumes'}
                      </span>
                    </sl-tooltip>
                  `
                )}
                ${deferred.map(
                  (r) => html`
                    <sl-tooltip
                      content=${r.error ||
                      'Agent is reincarnating; message saved and will be seen on catch-up'}
                      hoist
                    >
                      <span class="mention-badge mention-deferred">
                        <sl-icon name="pause-circle" aria-hidden="true"></sl-icon>
                        <span class="mention-slug">@${r.slug}</span> deferred
                      </span>
                    </sl-tooltip>
                  `
                )}
                ${failed.map(
                  (r) => html`
                    <sl-tooltip content=${r.error || 'Mention delivery failed'} hoist>
                      <span class="mention-badge mention-failed">
                        <sl-icon name="exclamation-circle" aria-hidden="true"></sl-icon>
                        <span class="mention-slug">@${r.slug}</span> failed${r.error
                          ? ` (${r.error})`
                          : ''}
                      </span>
                    </sl-tooltip>
                  `
                )}
              </div>
            `,
          });
        }
      }

      prevSender = msg.sender;
      prevRoutedTo = msgRoutedTo;
      prevTimestamp = msgTime;
    }

    // Append any remaining inter-agent messages that come after all DM messages.
    if (hasIA && iaIdx < iaMessages.length) {
      pushInteragentGroups(iaMessages.slice(iaIdx));
    }

    return repeat(
      rows,
      (row) => row.key,
      (row) => row.tpl
    );
  }

  // ---------------------------------------------------------------------------
  // Export helpers (#1570)
  // ---------------------------------------------------------------------------

  /** Escape HTML special characters to prevent XSS. */
  private escapeHtml(text: string): string {
    const div = document.createElement('div');
    div.textContent = text;
    return div.innerHTML;
  }

  /**
   * Format an ISO timestamp for export display: 24-hour, in the effective
   * display zone, with the zone named so the exported text stands alone.
   * Falls back to the raw string when it does not parse.
   */
  private formatExportTimestamp(iso: string): string {
    return formatInstantWithZone(iso, 'datetime-full') || iso;
  }

  /** Generate a filename-safe date string (YYYY-MM-DD) in the effective display zone. */
  private filenameDateStamp(): string {
    return toWallClockInput(new Date().toISOString(), effectiveTimeZone()).slice(0, 10);
  }

  /**
   * Download the conversation as a Markdown file.
   *
   * Iterates the current message buffer, formats each message with sender,
   * timestamp, and body, then triggers a browser download.
   */
  public exportAsMarkdown(): void {
    if (this.messages.length === 0) {
      showToast('No messages to export', 'warning');
      return;
    }

    const lines = this.messages.map((m) => {
      const ts = this.formatExportTimestamp(m.createdAt);
      return `### ${m.sender} — ${ts}\n\n${m.msg}\n\n---\n`;
    });

    const content = lines.join('\n');
    const blob = new Blob([content], { type: 'text/markdown;charset=utf-8' });

    const nameBase = this.threadName
      ? this.threadName.replace(/[^a-zA-Z0-9_-]/g, '_')
      : 'conversation';
    const fileName = `${nameBase}-${this.filenameDateStamp()}.md`;

    const anchor = document.createElement('a');
    anchor.href = URL.createObjectURL(blob);
    anchor.download = fileName;
    document.body.appendChild(anchor);
    anchor.click();
    document.body.removeChild(anchor);
    URL.revokeObjectURL(anchor.href);
  }

  /**
   * Open a print-friendly window with the conversation content.
   *
   * Creates a new browser window with clean HTML formatted messages and
   * invokes the browser's print dialog (which allows saving as PDF).
   */
  public printConversation(): void {
    if (this.messages.length === 0) {
      showToast('No messages to export', 'warning');
      return;
    }

    // eslint-disable-next-line no-restricted-syntax -- blank print window needs a writable Window handle, not a URL
    const printWindow = window.open('', '_blank');
    if (!printWindow) {
      showToast('Unable to open print window — check your popup blocker.', 'warning');
      return;
    }

    const title = this.threadName ? this.escapeHtml(this.threadName) : 'Conversation';

    const messagesHtml = this.messages
      .map(
        (m) =>
          `<div style="margin-bottom: 1rem; padding-bottom: 0.5rem; border-bottom: 1px solid #eee;">
        <div style="font-weight: bold; font-size: 0.875rem;">${this.escapeHtml(m.sender)}
          <span style="color: #666; font-weight: normal;">${this.escapeHtml(this.formatExportTimestamp(m.createdAt))}</span>
        </div>
        <div style="margin-top: 0.5rem; white-space: pre-wrap;">${this.escapeHtml(m.msg)}</div>
      </div>`
      )
      .join('');

    printWindow.document.write(
      `<!DOCTYPE html><html><head><meta charset="utf-8"><title>${title}</title>` +
        `<style>body{font-family:system-ui,-apple-system,sans-serif;max-width:800px;margin:2rem auto;padding:0 1rem;color:#1a1a1a;}</style>` +
        `</head><body><h1 style="font-size:1.25rem;margin-bottom:1.5rem;">${title}</h1>${messagesHtml}</body></html>`
    );
    printWindow.document.close();
    printWindow.onafterprint = () => printWindow.close();
    printWindow.print();
    // Fallback for browsers that don't fire afterprint
    setTimeout(() => {
      if (!printWindow.closed) printWindow.close();
    }, 1000);
  }

  /**
   * Copy the conversation as formatted text to the clipboard.
   *
   * Writes both HTML and plain-text representations using the Clipboard API.
   * Falls back to plain text if the ClipboardItem API is unavailable.
   */
  public async copyAsFormattedText(): Promise<void> {
    if (this.messages.length === 0) {
      showToast('No messages to export', 'warning');
      return;
    }

    const htmlContent = this.messages
      .map(
        (m) =>
          `<p><strong>${this.escapeHtml(m.sender)}</strong> (${this.escapeHtml(this.formatExportTimestamp(m.createdAt))})</p>` +
          `<p>${this.escapeHtml(m.msg)}</p><hr>`
      )
      .join('');

    const plainText = this.messages
      .map((m) => `${m.sender} (${this.formatExportTimestamp(m.createdAt)})\n${m.msg}`)
      .join('\n\n---\n\n');

    if (await copyRichToClipboard({ 'text/html': htmlContent, 'text/plain': plainText })) {
      showToast('Conversation copied to clipboard.', 'success');
    } else if (await copyToClipboard(plainText)) {
      // Fallback: plain text copy.
      showToast('Conversation copied to clipboard (plain text).', 'success');
    } else {
      showToast('Failed to copy to clipboard.', 'danger');
    }
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-chat-thread': ScionChatThread;
  }
}
