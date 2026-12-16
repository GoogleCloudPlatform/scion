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
 * Space rail component — the left sidebar in Wave 2 chat.
 *
 * Replaces the wave-1 agent-based thread rail with a space-oriented hierarchy:
 *   - Spaces section: one per project the user can access
 *   - Each space is collapsible (chevron toggle)
 *   - Under each space: thread list (#general first, pinned, then sorted)
 *
 * Data sources:
 *   - GET /api/v1/chat/spaces — visible spaces with unread rollup
 *   - GET /api/v1/chat/spaces/{projectId}/threads — threads per space
 *   - GET /api/v1/chat/user-prefs — user preferences (sort mode, custom order)
 *
 * DMs are accessed via member-click in the members sidebar (chat-members).
 *
 * Interactions: thread select, context menu, create thread, sorting, DnD.
 */

import { LitElement, html, css, nothing } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';
import { DialogKeyboardController, keyboardSafeDialogStyles } from '../dialog-keyboard.js';
import { live } from 'lit/directives/live.js';
import { apiFetch, parseApiError } from '../../../client/api.js';
import { chatNotifications } from '../../../client/chat-notifications.js';
import { chatUnread } from '../../../client/chat-unread.js';
import {
  dmEntryToRailDM,
  railUnreadDMs,
  type ChatDMListEntry,
  type ChatRailDM,
} from '../../../client/chat-unread-dms.js';
import {
  archiveConversation,
  deleteConversation,
  dmDeleteConfirmMessage,
  isLastThreadError,
  LAST_THREAD_ERROR_MESSAGE,
  lookupDMConversationMeta,
  unarchiveConversation,
} from '../../../client/chat-conversation-lifecycle.js';
import './chat-bulk-cleanup-dialog.js';
import type { BulkCleanupCompletedDetail } from './chat-bulk-cleanup-dialog.js';
import {
  conversationLifecycleEnabled,
  FEATURE_FLAGS_CHANGED_EVENT,
} from '../../../utils/feature-flags.js';
import {
  CHAT_STARTUP_REUSE_MS,
  chatLoadClock,
  chatSpacesLoad,
  fetchChatDMsWithRetry,
} from '../../../client/chat-list-cache.js';
import { showConfirm } from '../confirm-dialog.js';
import { showToast } from '../../../utils/toast.js';
import { copyToClipboard } from '../../../utils/clipboard.js';
import { formatInstantWithZone } from '../../../utils/time.js';
import { touchMenuItemStyles } from '../touch-styles.js';
import { TouchPrimaryController } from '../../../utils/input-modality.js';
import { LongPressController, type LongPressPoint } from './long-press.js';
import { PullToRefreshController, type PullState } from './pull-to-refresh.js';
import {
  MenuFocus,
  placeMenuInViewport,
  renderMenu,
  runMenuAction,
  shouldUseMenuSheet,
  type MenuAction,
} from './context-menu.js';
import type { ActionSheetSelectDetail } from './chat-action-sheet.js';
import { stateManager } from '../../../client/state.js';
import { RAIL_FILTER_STORAGE_KEY } from '../../../client/chat-routes.js';
import { chatStarsLocalChanges } from '../../../client/chat-stars.js';
import {
  STARRED_RAIL_RECONCILE_MS,
  StarredRailController,
  groupStarredRows,
  starredRailSort,
  type StarredConversationRow,
} from '../../../client/chat-starred-rail.js';
import './chat-action-sheet.js';
import './chat-avatar.js';
import { focusElement } from '../focus-moved.js';

/** A space (project) in the rail. */
export interface ChatSpace {
  projectId: string;
  projectName: string;
  projectSlug: string;
  emoji?: string;
  unreadCount: number;
  hasUnreadMention: boolean;
  /**
   * Whether unread is counted in this space: false when the user can read
   * the project but is not an explicit member of it. The server then sends
   * unreadCount 0 and no unread threads (a mention of the user still
   * shows), and the unread badge leaves the space out. Absent from older
   * servers, meaning tracked.
   */
  unreadTracked?: boolean;
  /**
   * Newest visible-thread activity in the space, when the server sends it
   * (omitted for a space with no threads). Lets activity sort order spaces
   * without loading every space's thread list.
   */
  lastActivityAt?: string;
}

/** A thread within a space. */
export interface ChatSpaceThread {
  id: string;
  name: string;
  isGeneral: boolean;
  pinned: boolean;
  /** Muted threads raise no notifications and show no unread marker. */
  muted?: boolean;
  defaultAgent?: string;
  conversationId?: string;
  archivedAt?: string;
  lastActivityAt?: string;
  lastMessagePreview?: string;
  /** Newest message in the thread — the watermark a "mark read" must set. */
  lastMessageId?: string;
  hasUnread: boolean;
  hasUnreadMention: boolean;
}

/** A named group of threads within a space. */
interface ThreadGroup {
  id: string;
  name: string;
  threadIds: string[];
}

/**
 * A project thread group as the hub sends it, in the `/api/v1/thread-groups`
 * responses and the `chat.thread_group` SSE event, reduced to the fields
 * the rail uses: the rail's {@link ThreadGroup} shape, plus each member
 * thread's conversation ID (the remove call is keyed by it).
 */
interface ProjectThreadGroup {
  projectId: string;
  group: ThreadGroup;
  /** Member thread (topic) ID to conversation ID (members that have one). */
  conversationIds: Map<string, string>;
}

/**
 * Read one project thread group payload. Returns null for a malformed one.
 * Members with no thread (topic) ID — a group conversation from an external
 * surface — are left out: the rail only shows topics (design section 7h).
 */
function parseProjectThreadGroup(raw: unknown): ProjectThreadGroup | null {
  if (!raw || typeof raw !== 'object') return null;
  const g = raw as Record<string, unknown>;
  if (typeof g.id !== 'string' || !g.id || typeof g.name !== 'string') return null;
  const threadIds: string[] = [];
  const conversationIds = new Map<string, string>();
  if (Array.isArray(g.threads)) {
    for (const t of g.threads as unknown[]) {
      if (!t || typeof t !== 'object') continue;
      const m = t as Record<string, unknown>;
      if (typeof m.threadId !== 'string' || !m.threadId) continue;
      if (conversationIds.has(m.threadId)) continue;
      threadIds.push(m.threadId);
      // A member without a conversation ID stays a member; it is just not
      // in the map, so removing it reloads the groups first.
      if (typeof m.conversationId === 'string' && m.conversationId) {
        conversationIds.set(m.threadId, m.conversationId);
      }
    }
  }
  return {
    projectId: typeof g.projectId === 'string' ? g.projectId : '',
    group: { id: g.id, name: g.name, threadIds },
    conversationIds,
  };
}

/**
 * A top-level rail entry for a space: either an ungrouped, non-general
 * thread, or a thread group (rendered as one row, with its members nested
 * underneath). Shared between `renderThreadList` and the order-computing
 * helpers (`currentTopLevelOrder` and friends) so a drag/nudge snapshot is
 * built from exactly the same items the user is looking at.
 */
type RailItem =
  | { kind: 'thread'; id: string; thread: ChatSpaceThread }
  | { kind: 'group'; id: string; group: ThreadGroup };

/**
 * User preferences for rail display. `threadSortMode` is only ever the
 * user's alpha/recent choice for threads — a space counts as explicitly
 * ordered when and only when `threadOrder[projectId]` is non-empty; there is
 * no separate "custom" thread mode.
 */
interface RailPrefs {
  spaceSortMode: 'activity' | 'alpha' | 'custom';
  threadSortMode: 'activity' | 'alpha';
  spaceOrder: string[] | undefined;
  threadOrder: Record<string, string[]> | undefined;
  threadGroups: Record<string, ThreadGroup[]> | undefined;
}

/**
 * Read a prefs payload from the server. `spaceOrder` arrives either as a real
 * array or as a JSON array string, so both are accepted; a hand-edited or
 * truncated value has to degrade to "no custom order" rather than throwing the
 * rail's whole load away. Non-string entries are dropped either way.
 */
/** Safely parse a JSON string, returning undefined on failure. */
function safeJsonParse(value: unknown): unknown {
  if (typeof value !== 'string' || value === '') return undefined;
  try {
    return JSON.parse(value);
  } catch {
    return undefined;
  }
}

/**
 * localStorage key for persisted thread-group collapse state (#1698 follow-up).
 *
 * Project group IDs are hub-assigned UUIDs, so they are already unique
 * across every space, not just within one — a flat set of IDs is enough and
 * there is no need to nest the key under a project/space id.
 */
const GROUP_COLLAPSE_STORAGE_KEY = 'scion-chat-group-collapse';

/**
 * Hard cap on remembered collapsed-group entries. Stale entries (for groups
 * that were since deleted) are pruned opportunistically once the rail knows
 * the current set of groups, but this cap is the backstop in case pruning
 * never runs for a given session.
 */
const GROUP_COLLAPSE_STORAGE_LIMIT = 500;

/**
 * The storage key, scoped to a user when one is known. `currentUserId` comes
 * from the page's session data (see `ScionChatSpaceRail.currentUserId`) and
 * is normally available by the time this is first read — but the fallback to
 * the unscoped key (rather than, say, refusing to persist) means a moment
 * without a known user degrades to "shared across whoever's signed in",
 * not to losing the feature.
 */
function collapseStorageKey(userId: string): string {
  return userId ? `${GROUP_COLLAPSE_STORAGE_KEY}:${userId}` : GROUP_COLLAPSE_STORAGE_KEY;
}

/**
 * Read the persisted set of collapsed thread-group IDs. Missing storage,
 * unavailable storage (private browsing), a JSON parse error, or an
 * unexpected shape all fall back to an empty set silently — collapse state
 * is a nicety, not something that should ever block the rail from loading.
 */
function loadCollapsedGroupIds(userId: string): Set<string> {
  try {
    const raw = localStorage.getItem(collapseStorageKey(userId));
    if (!raw) return new Set();
    const parsed: unknown = JSON.parse(raw);
    if (!Array.isArray(parsed)) return new Set();
    return new Set(parsed.filter((id): id is string => typeof id === 'string'));
  } catch {
    return new Set();
  }
}

/**
 * Persist the given set of collapsed group IDs, bounded to the most
 * recently added entries (`Set` preserves insertion order, so re-collapsing
 * an ID that's already in the set doesn't move it — only a fresh add, after
 * an expand or on first collapse, does). Failures (storage unavailable or
 * full) are swallowed for the same reason the read side falls back silently.
 */
function saveCollapsedGroupIds(userId: string, ids: Set<string>): void {
  try {
    let list = [...ids];
    if (list.length > GROUP_COLLAPSE_STORAGE_LIMIT) {
      list = list.slice(list.length - GROUP_COLLAPSE_STORAGE_LIMIT);
    }
    localStorage.setItem(collapseStorageKey(userId), JSON.stringify(list));
  } catch {
    // Storage unavailable (private browsing) or full — collapse state just
    // won't survive a reload this time.
  }
}

/** Parse a user-prefs payload. */
function parseRailPrefs(payload: unknown): RailPrefs {
  const data = (payload ?? {}) as {
    spaceSortMode?: string;
    threadSortMode?: string;
    spaceOrder?: unknown;
    threadOrder?: unknown;
    threadGroups?: unknown;
  };
  let spaceOrder: string[] | undefined;
  if (Array.isArray(data.spaceOrder)) {
    spaceOrder = data.spaceOrder.filter((id): id is string => typeof id === 'string');
  } else if (typeof data.spaceOrder === 'string' && data.spaceOrder !== '') {
    try {
      const parsed: unknown = JSON.parse(data.spaceOrder);
      if (Array.isArray(parsed)) {
        spaceOrder = parsed.filter((id): id is string => typeof id === 'string');
      }
    } catch {
      spaceOrder = undefined;
    }
  }

  // Parse threadOrder: either already an object or a JSON string.
  let threadOrder: Record<string, string[]> | undefined;
  const rawThreadOrder =
    typeof data.threadOrder === 'string' ? safeJsonParse(data.threadOrder) : data.threadOrder;
  if (rawThreadOrder && typeof rawThreadOrder === 'object' && !Array.isArray(rawThreadOrder)) {
    threadOrder = {};
    for (const [key, val] of Object.entries(rawThreadOrder as Record<string, unknown>)) {
      if (Array.isArray(val)) {
        threadOrder[key] = val.filter((id): id is string => typeof id === 'string');
      }
    }
  }

  // Parse threadGroups: either already an object or a JSON string.
  let threadGroups: Record<string, ThreadGroup[]> | undefined;
  const rawThreadGroups =
    typeof data.threadGroups === 'string' ? safeJsonParse(data.threadGroups) : data.threadGroups;
  if (rawThreadGroups && typeof rawThreadGroups === 'object' && !Array.isArray(rawThreadGroups)) {
    threadGroups = {};
    for (const [key, val] of Object.entries(rawThreadGroups as Record<string, unknown>)) {
      if (Array.isArray(val)) {
        const groups: ThreadGroup[] = [];
        for (const g of val) {
          if (
            g &&
            typeof g === 'object' &&
            typeof (g as ThreadGroup).id === 'string' &&
            typeof (g as ThreadGroup).name === 'string' &&
            Array.isArray((g as ThreadGroup).threadIds)
          ) {
            groups.push({
              id: (g as ThreadGroup).id,
              name: (g as ThreadGroup).name,
              threadIds: (g as ThreadGroup).threadIds.filter(
                (id): id is string => typeof id === 'string'
              ),
            });
          }
        }
        threadGroups[key] = groups;
      }
    }
  }

  const spaceSortMode = data.spaceSortMode;
  const threadSortMode = data.threadSortMode;
  const resolvedSpaceSortMode: RailPrefs['spaceSortMode'] =
    spaceSortMode === 'alpha' || spaceSortMode === 'custom' ? spaceSortMode : 'activity';

  // A stored 'custom' thread mode maps to alpha when spaces sort alpha,
  // otherwise activity; threadOrder is kept. A stored 'activity' mode also
  // maps to alpha when spaces sort alpha. This build always writes the two
  // together, so only data from other clients takes this path.
  let resolvedThreadSortMode: RailPrefs['threadSortMode'];
  if (threadSortMode === 'custom') {
    resolvedThreadSortMode = resolvedSpaceSortMode === 'alpha' ? 'alpha' : 'activity';
  } else {
    resolvedThreadSortMode =
      threadSortMode === 'alpha' || resolvedSpaceSortMode === 'alpha' ? 'alpha' : 'activity';
  }

  return {
    spaceSortMode: resolvedSpaceSortMode,
    threadSortMode: resolvedThreadSortMode,
    spaceOrder,
    threadOrder,
    threadGroups,
  };
}

/** The group in a successful thread-groups API answer, or null if the body is not one. */
async function readGroupResponse(res: Response): Promise<ProjectThreadGroup | null> {
  try {
    return parseProjectThreadGroup(await res.json());
  } catch {
    return null;
  }
}

/**
 * The stored personal `threadGroups` document exactly as the server sent
 * it: '' when the field is absent or null (the hub omits an empty value,
 * and stores '' back as NULL), or undefined when it arrived as something
 * other than a string. The rail writes this back byte for byte on every
 * preferences save: the hub clears the migration marker of a user whose
 * stored `thread_groups` changes (design section 5a), so even a
 * re-serialisation of the same groups, or '{}' for none, would queue them
 * for migration again.
 */
function rawThreadGroups(payload: unknown): string | undefined {
  const value = (payload as { threadGroups?: unknown } | null | undefined)?.threadGroups;
  if (value === undefined || value === null) return '';
  return typeof value === 'string' ? value : undefined;
}

/**
 * Toast copy for a failed group edit, by HTTP status. `fallback` covers
 * any other status and a network failure. `hub400` shows the hub's own
 * message for a 400 (its group-name rules), when it sends one.
 */
interface GroupErrorMessages {
  fallback: string;
  hub400?: boolean;
  [status: number]: string;
}

/** Toast when a sidebar order cannot be saved because the preferences could not be read. */
const SAVE_ORDER_FAILED = 'Couldn’t save your sidebar order. Try again in a moment.';

/** Permission and missing-group copy shared by every group edit. */
const GROUP_EDIT_403 = 'You don’t have permission to change this space’s groups';
const GROUP_EDIT_404 = 'That group no longer exists';

/** The toast for a failed group edit's answer (see `GroupErrorMessages`). */
async function groupErrorMessage(res: Response, messages: GroupErrorMessages): Promise<string> {
  if (res.status === 400 && messages.hub400) {
    try {
      const body = (await res.json()) as { error?: { message?: unknown } };
      const message = body?.error?.message;
      if (typeof message === 'string' && message) return message;
    } catch {
      // Not JSON: use the fallback.
    }
  }
  return messages[res.status] ?? messages.fallback;
}

/** Viewport width at or below which the chat panels are separate screens. */
const MOBILE_BREAKPOINT_PX = 768;

/**
 * Concurrent background thread loads, for the spaces activity sort needs
 * but the user cannot see. Low, so they stay behind the visible spaces and
 * the conversation's own requests.
 */
const BACKGROUND_THREAD_LOADS = 2;

/** How long the pull indicator's "Updated" stays in its live region. */
const PULL_ANNOUNCE_MS = 3_000;

/** Automatic retries of a failed thread load, per space and reload. */
const THREAD_LOAD_AUTO_RETRIES = 1;

/** The accessible name of an Unread DMs row. */
export function dmRowLabel(dm: ChatRailDM): string {
  const who = dm.peerKind === 'agent' ? 'agent' : 'user';
  return `Direct message with ${who} ${dm.displayName}${dm.unread ? ', unread' : ''}`;
}

/** Detail of the rail's `dm-select` event: open the DM with this peer. */
export interface DMSelectDetail {
  conversationKey: string;
  conversationId?: string;
  peerId: string;
  peerKind: 'user' | 'agent';
  displayName: string;
  archivedAt?: string;
  /** 'starred' when chosen from the Starred rail: open the starred-only center. */
  messageFilter?: 'starred';
}

/** Event detail for thread selection. */
export interface ThreadSelectDetail {
  conversationKey: string;
  conversationId?: string;
  projectId: string;
  projectSlug: string;
  threadName: string;
  defaultAgent: string;
  archivedAt?: string;
  /** 'starred' when chosen from the Starred rail: open the starred-only center. */
  messageFilter?: 'starred';
}

/** The rail's conversation filter. */
export type RailFilter = 'all' | 'unread' | 'mentions' | 'starred';

/** Detail of the rail's `rail-filter-change` event, sent when the user picks a filter. */
export interface RailFilterChangeDetail {
  filter: RailFilter;
}

/**
 * The peer of a DM key for `userId` (the slot that is not the caller's user
 * slot), or null for a malformed key.
 */
export function dmKeyPeer(
  key: string,
  userId: string
): { kind: 'user' | 'agent'; id: string } | null {
  const parts = key.split(':');
  if (parts.length !== 5 || parts[0] !== 'dm') return null;
  let kind = parts[1];
  let id = parts[2];
  if (kind === 'user' && id === userId) {
    kind = parts[3];
    id = parts[4];
  }
  if ((kind !== 'user' && kind !== 'agent') || !id) return null;
  return { kind, id };
}

/**
 * Detail of the rail's `rail-refresh` event, sent when the rail starts a full
 * refresh (see {@link ScionChatSpaceRail.refresh}). A listener that refreshes
 * data of its own passes the promise to `waitUntil`, so the indicator stays up
 * until that finishes too. A promise that rejects or resolves to `false`
 * counts as a failed refresh.
 */
export interface RailRefreshDetail {
  waitUntil(promise: Promise<unknown>): void;
}

@customElement('scion-chat-space-rail')
export class ScionChatSpaceRail extends LitElement {
  readonly _dialogKeyboard = new DialogKeyboardController(this);
  /** Currently selected conversation key. */
  @property()
  selectedKey = '';

  /**
   * The signed-in user's ID, passed down by the chat page from its session
   * data. Used only to scope the thread-group collapse localStorage key so
   * switching accounts in the same browser doesn't prune one account's
   * collapse state because it looks stale to the other's.
   */
  @property()
  currentUserId = '';

  /**
   * The space of the open thread, from the route ('' for a DM or nothing
   * open). Its threads load first and it is expanded, before its thread
   * list is known — the rail no longer loads every space's threads to find
   * the selected one.
   */
  @property()
  selectedProjectId = '';

  /**
   * The caller's DMs (`GET /api/v1/chat/dms`). Under the Unread filter the
   * rail lists every unread one, from any space, so each DM the unread
   * badge counts can be found here.
   */
  @property({ attribute: false })
  dms: ChatDMListEntry[] = [];

  /**
   * The open conversation's center filter ('starred' for the starred-only
   * center), from the page. A change keeps the rail consistent with it: a
   * starred-only center shows the Starred rail, and leaving it for full
   * context (a jump, Show all, a permalink) returns the rail to All.
   */
  @property({ attribute: false })
  centerFilter: '' | 'starred' = '';

  @state() private spaces: ChatSpace[] = [];
  @state() private threadsBySpace = new Map<string, ChatSpaceThread[]>();
  /** Spaces whose thread list is being fetched (drives the per-space loading state). */
  @state() private loadingThreads = new Set<string>();
  @state() private collapsedSpaces = new Set<string>();
  @state() private loading = true;
  @state() private prefs: RailPrefs = {
    spaceSortMode: 'activity',
    threadSortMode: 'activity',
    spaceOrder: undefined,
    threadOrder: undefined,
    threadGroups: undefined,
  };
  @state() private creatingThread = '';
  @state() private newThreadName = '';
  @state() private contextMenuTarget:
    | {
        type: 'thread';
        thread: ChatSpaceThread;
        projectId: string;
        archived?: boolean;
      }
    | {
        type: 'dm';
        dm: ChatRailDM;
        archived?: boolean;
      }
    | null = null;
  @state() private archivedExpanded = false;
  @state() private archivedLoading = false;
  @state() private archivedError = false;
  @state() private archivedDMs: ChatDMListEntry[] = [];
  @state() private archivedThreadsBySpace = new Map<string, ChatSpaceThread[]>();
  @state() private bulkCleanupDialog: {
    mode: 'direct' | 'group';
    projectId: string;
    projectName: string;
  } | null = null;
  private _activeBulkDeleteKeys = new Set<string>();
  private _archivedDMsLoaded = false;
  private _archivedThreadsLoadedSpaces = new Set<string>();
  private _onFeatureFlagsChanged = (): void => {
    this.requestUpdate();
  };
  @state() private contextMenuPos = { x: 0, y: 0 };
  /** The open thread or group menu is the mobile bottom sheet, not the popup. */
  @state() private menuAsSheet = false;
  private readonly longPress = new LongPressController(this);
  /** Rows are draggable only for a mouse or trackpad: on touch, a long-press opens the menu. */
  private readonly touchPrimary = new TouchPrimaryController(this);
  /** The pull-to-refresh indicator, driven by {@link pullToRefresh}. */
  @state() private pull: PullState = { distance: 0, armed: false, refreshing: false };
  /** What the pull indicator's live region says once a pull finishes. */
  @state() private pullAnnouncement = '';
  /** Touch pull-to-refresh on the rail body, in both the All and Unread views. */
  private readonly pullToRefresh = new PullToRefreshController({
    scroller: () => this.shadowRoot?.querySelector<HTMLElement>('.rail-body'),
    onRefresh: () => this.runRefresh(),
    onChange: (state) => {
      this.pull = state;
    },
  });
  @state() private renamingThread: string | null = null;
  @state() private renameValue = '';
  /**
   * Space filter: 'all' shows everything, 'unread' only spaces with unread,
   * 'starred' the conversations with the user's stars (from the hub's
   * starred-conversations endpoint, never from the loaded rail).
   */
  @state() private spaceFilter: RailFilter = 'all';
  /** Active mode for the middle Unread/Mentions split button. */
  @state() private unreadMode: 'unread' | 'mentions' = 'unread';
  /** Whether the Unread/Mentions dropdown menu is currently open. */
  @state() private unreadMenuOpen = false;
  /** The Starred rail's rows and paging (active only under the Starred filter). */
  private readonly starred = new StarredRailController();
  /** Bumped by every Starred rail change, so the rail re-renders. */
  @state() private starredVersion = 0;
  private _starredPoll: ReturnType<typeof setInterval> | null = null;
  /** Project id of the space header currently being dragged, if any. */
  @state() private draggingSpaceId: string | null = null;
  /** Project id of the space header the drag is hovering over. */
  @state() private dragOverSpaceId: string | null = null;
  /** Project id for which the emoji picker is open, or null if closed. */
  @state() private emojiPickerSpaceId: string | null = null;

  // --- Thread DnD state ---
  /** Thread id currently being dragged, if any. */
  @state() private draggingThreadId: string | null = null;
  /** Thread id the drag is hovering over. */
  @state() private dragOverThreadId: string | null = null;

  // --- Thread groups state ---
  /**
   * The user's real, persisted collapse preference. This is the only thing
   * `saveCollapsedGroupIds`/`pruneCollapsedGroups` ever write — the deep-link
   * auto-expand below must never add to or remove from it, or the override
   * leaks into storage the next time anything else saves (round-2 review,
   * R2).
   */
  @state() private collapsedGroups = new Set<string>();
  /**
   * The `currentUserId` that `collapsedGroups` was last restored from
   * storage for. `null` before the first restore. Compared against
   * `currentUserId` directly (not against Lit's `changedProperties`) in
   * `willUpdate`, so it's a single check that covers the normal case
   * (already set before connect), a late-arriving ID, and a live switch
   * from one user to another — see `willUpdate` (round-4 review, N7).
   */
  private _collapseLoadedFor: string | null = null;
  /**
   * Transient, render-only override: the one group forced open because it
   * contains the selected/deep-linked thread, even though the user's real
   * preference for it (in `collapsedGroups`) is collapsed. Never persisted.
   * See `maybeAutoExpandGroupForSelectedKey`.
   */
  @state() private autoExpandedGroupId: string | null = null;
  /**
   * The `selectedKey` that `autoExpandedGroupId` was last computed for.
   * `loadData` runs on every SSE-triggered reload with the *same* selected
   * thread, and recomputing the override each time would silently pop the
   * group back open right after the user collapses it — the override must
   * be decided once per distinct thread selection, not once per reload
   * (round-2 review, R3).
   */
  private _autoExpandComputedForKey: string | null = null;
  /**
   * Whether `loadPrefs` has completed successfully at least once. On a cold
   * deep link, `selectedKey` is set as an attribute before `connectedCallback`
   * (chat.ts binds it that way), so the very first `updated()` fires and
   * would otherwise lock in "no override" while the preferences are simply
   * not loaded yet. The auto-expand decision waits for this flag and for the
   * selected thread's space's project groups (`groupsKnownForSelection`)
   * (round-3 review, R4). `savePrefs` also never writes before it is set.
   */
  private _prefsLoaded = false;
  /** Group header id the drag is hovering over. */
  @state() private dragOverGroupId: string | null = null;
  /** State for the group name prompt (inline input). */
  @state() private groupNameInput: {
    projectId: string;
    threadId?: string;
    renamingGroupId?: string;
    value: string;
  } | null = null;
  /** When creating a thread, the target group to add it to (if any). */
  private _createThreadGroupId: string | null = null;

  // --- Project thread groups ---
  /**
   * Project thread groups per space, from `/api/v1/thread-groups`, kept
   * current by the API answers to this rail's own edits and by
   * `chat.thread_group` events (see `applyThreadGroupEvent`). A space is
   * absent until its groups have loaded once. The older personal groups
   * (`prefs.threadGroups`) are hidden and never changed.
   */
  @state() private projectGroups = new Map<string, ThreadGroup[]>();
  /** Project group member thread (topic) ID to conversation ID. */
  private _groupConversationIds = new Map<string, string>();
  /** The stored personal groups document, verbatim (see `rawThreadGroups`). */
  private _threadGroupsRaw: string | undefined = undefined;
  /**
   * Per space, bumped when a group edit starts and when it ends. A groups
   * list whose request started before the latest bump is dropped, so a
   * list read before an edit landed cannot undo its optimistic state.
   */
  private _groupsMutationSeq = new Map<string, number>();
  /** Per space, the number of group edits awaiting the hub's answer. */
  private _groupsMutationsInFlight = new Map<string, number>();
  /**
   * Spaces owed a reconcile: a failed group edit left optimistic state the
   * hub never saw (a failed edit publishes no event). Invariant: an owed
   * space stays owed until a groups list is *accepted* for it (see
   * `commitProjectGroups`), and a list is only ever dropped because an edit
   * began after it was requested, whose end re-reads (see
   * `beginGroupMutation`). So a dropped reconcile is retried, never lost.
   */
  private _groupsReconcile = new Set<string>();
  /**
   * An event named a group that a space's stored order (explicit, see
   * `hasExplicitOrder`) does not record, so the stored
   * `threadOrder` may have changed since it was read (the migration writes
   * each migrated group's position into it, design section 5a rule 6, also
   * for a group it reuses). Any space counts, loaded or not, because every
   * save sends the whole map. The next save reads the preferences first
   * (`savePrefs`, and `freshPrefsForOrder` in the thread-order paths), so it
   * cannot write the migrated positions away; a debounced read also runs
   * on its own. It stops once the space's order records the group.
   */
  private _prefsStale = false;
  /** Bumped by every stale mark; a preferences read clears staleness only if none came during it. */
  private _prefsStaleGen = 0;
  /** The debounced preferences read after a stale mark. */
  private _prefsRefreshTimer: ReturnType<typeof setTimeout> | null = null;
  /** Delay of that read: the migration publishes its events around its own write. */
  private _prefsRefreshDelayMs = 2000;
  /** Spaces with a groups-only load in flight (see `loadProjectGroups`). */
  private _groupsLoading = new Set<string>();
  /** Groups-only loads in flight, aborted on detach. */
  private _groupsAborts = new Map<string, AbortController>();
  /**
   * The `_threadsEpoch` in which a space's groups last failed to load: no
   * automatic retry until the next reload starts a new epoch.
   */
  private _groupsFailedEpoch = new Map<string, number>();
  /**
   * Groups deleted while this rail is open. A `chat.thread_group` event
   * published before the delete (for example the "updated" event for the
   * group a thread just left) can arrive after it, and must not bring the
   * group back.
   */
  private _deletedProjectGroupIds = new Set<string>();

  static override styles = css`
    ${keyboardSafeDialogStyles}

    ${touchMenuItemStyles}

    :host {
      display: flex;
      flex-direction: column;
      height: 100%;
      overflow: hidden;
      background: var(--scion-surface, #ffffff);
      position: relative;
      container-type: inline-size;
    }

    /*
     * Section heading, styled like the dashboard nav's section titles
     * ("OVERVIEW", "MANAGEMENT") so chat reads as a peer of the dashboard.
     */
    .rail-header {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 0.25rem;
      padding: 0.5rem 0.75rem;
      border-bottom: 1px solid var(--scion-border, #e2e8f0);
      font-size: var(--chat-fs-md);
      font-weight: 600;
      color: var(--scion-text, #1e293b);
    }

    .rail-body {
      flex: 1;
      overflow-y: auto;
      overscroll-behavior: contain;
      /* Set by the chat page's mobile panels; see chat.ts. */
      touch-action: var(--chat-touch-action, auto);
      padding: 0.25rem 0;
      /* The last row clears the home indicator (the page uses
         viewport-fit=cover); the inset is 0 elsewhere. A host that pins
         its own footer below this list, which takes the inset, sets
         --chat-list-inset-bottom to 0px (see chat.ts's .palette-footer). */
      padding-bottom: max(0.25rem, var(--chat-list-inset-bottom, env(safe-area-inset-bottom, 0px)));
    }

    /* Space section */
    .space-section {
      margin-bottom: 0.25rem;
    }

    .space-header {
      display: flex;
      align-items: center;
      gap: 0.375rem;
      padding: 0.375rem 0.75rem;
      cursor: pointer;
      font-size: var(--chat-fs-sm);
      font-weight: 700;
      text-transform: uppercase;
      letter-spacing: 0.05em;
      color: var(--scion-text-muted, #64748b);
      user-select: none;
    }

    .space-header:hover {
      color: var(--scion-text, #1e293b);
    }

    /* Reorder affordances: the dragged header fades, the hovered one grows a
       line marking where the drop lands. */
    .space-header.dragging {
      opacity: 0.4;
    }

    .space-header.drag-over {
      box-shadow: inset 0 2px 0 0 var(--scion-primary, #3b82f6);
    }

    .space-header .chevron {
      transition: transform 0.15s;
      font-size: var(--chat-fs-base);
    }

    .space-header .chevron.collapsed {
      transform: rotate(-90deg);
    }

    .space-header .space-emoji {
      font-size: 1rem;
      text-transform: none;
      line-height: 1;
      flex-shrink: 0;
    }

    .space-header .space-name {
      flex: 1;
      overflow: hidden;
      text-overflow: ellipsis;
      white-space: nowrap;
    }

    .space-header .unread-badge {
      background: var(--scion-primary, #3b82f6);
      color: var(--scion-primary-text, #ffffff);
      font-size: var(--chat-fs-2xs);
      font-weight: 700;
      padding: 0.0625rem 0.3125rem;
      border-radius: var(--scion-radius);
      min-width: 1rem;
      text-align: center;
    }

    .space-header .unread-badge.mentions {
      background: var(--scion-danger-500, #ef4444);
      color: #fff;
    }

    .space-actions {
      display: flex;
      align-items: center;
      gap: 0.25rem;
    }

    .space-actions sl-icon-button::part(base) {
      font-size: var(--chat-fs-base);
      padding: 0.125rem;
    }

    /* The Direct messages heading has no menu. In its place it holds an
       invisible copy of a space heading's menu button, styled by the same
       rules, so its badge ends where a space heading's badge does at every
       size. No height and no visibility: the heading keeps its own height,
       and the copy is never seen, focused or announced. */
    .space-actions .menu-spacer {
      display: flex;
      flex: 0 0 auto;
      height: 0;
      overflow: hidden;
      visibility: hidden;
    }

    .space-actions sl-menu {
      min-width: 120px;
      padding: 0.125rem 0;
    }

    .space-actions sl-menu-item::part(base) {
      font-size: var(--chat-fs-base);
      padding: 0.25rem 0.5rem;
    }

    .space-actions sl-menu-item::part(label) {
      font-size: var(--chat-fs-base);
    }

    .space-actions sl-menu-item sl-icon {
      font-size: var(--chat-fs-base);
    }

    /* Thread items */
    .thread-list {
      padding-left: 0;
    }

    .thread-item {
      display: flex;
      align-items: center;
      gap: 0.375rem;
      padding: 0.3125rem 0.75rem 0.3125rem 1.75rem;
      cursor: pointer;
      font-size: var(--chat-fs-md);
      color: var(--scion-text, #1e293b);
      transition: background 0.1s;
      position: relative;
    }

    .thread-item:hover {
      background: var(--scion-bg-subtle, #f1f5f9);
    }

    .thread-item.selected {
      background: var(--scion-primary-tint, #eff6ff);
      font-weight: 600;
    }

    .thread-item .hash {
      color: var(--scion-text-muted, #64748b);
      font-size: var(--chat-fs-base);
      flex-shrink: 0;
    }

    .thread-item .thread-name {
      flex: 1;
      overflow: hidden;
      text-overflow: ellipsis;
      white-space: nowrap;
    }

    .thread-item .thread-name.unread {
      font-weight: 700;
    }

    /* Unread DMs section (Unread filter): same rows as threads, with a
       person or robot icon in place of the hash, and no drag or menu. */
    .dm-header {
      cursor: default;
    }

    /* Not a control: no hover change, unlike the clickable space headers. */
    .dm-header:hover {
      color: var(--scion-text-muted, #64748b);
    }

    .dm-item:focus-visible {
      outline: 2px solid var(--scion-primary, #3b82f6);
      outline-offset: -2px;
    }

    .thread-item .dm-icon {
      color: var(--scion-text-muted, #64748b);
      font-size: var(--chat-fs-base);
      flex-shrink: 0;
    }

    .thread-item .row-menu-btn {
      display: inline-flex;
      align-items: center;
      justify-content: center;
      border: none;
      background: transparent;
      color: var(--scion-text-muted, #64748b);
      padding: 0.125rem;
      border-radius: var(--scion-radius-sm, 0.25rem);
      cursor: pointer;
      opacity: 0;
      flex-shrink: 0;
      font-size: var(--chat-fs-sm);
    }

    .thread-item:hover .row-menu-btn,
    .thread-item:focus-within .row-menu-btn,
    .thread-item .row-menu-btn:focus-visible {
      opacity: 1;
    }

    .thread-item .row-menu-btn:hover {
      background: var(--scion-bg-subtle, #f1f5f9);
      color: var(--scion-text, #1e293b);
    }

    /* Collapsed Archived disclosure at the bottom of the rail */
    .archived-section {
      margin-top: 0.5rem;
      border-top: 1px solid var(--scion-border, #e2e8f0);
      padding-top: 0.25rem;
    }

    .archived-toggle {
      display: flex;
      align-items: center;
      gap: 0.375rem;
      width: 100%;
      padding: 0.4rem 0.75rem;
      border: none;
      background: transparent;
      color: var(--scion-text-muted, #64748b);
      font-size: var(--chat-fs-sm);
      font-weight: 600;
      text-align: left;
      cursor: pointer;
    }

    .archived-toggle:hover {
      color: var(--scion-text, #1e293b);
      background: var(--scion-bg-subtle, #f1f5f9);
    }

    .archived-toggle:focus-visible {
      outline: 2px solid var(--scion-primary, #3b82f6);
      outline-offset: -2px;
    }

    .archived-toggle .chevron {
      font-size: var(--chat-fs-xs);
      transition: transform 0.15s ease;
    }

    .archived-toggle .chevron.collapsed {
      transform: rotate(-90deg);
    }

    .archived-subheading {
      padding: 0.25rem 0.75rem 0.125rem 1.25rem;
      font-size: var(--chat-fs-xs);
      font-weight: 600;
      color: var(--scion-text-muted, #64748b);
      text-transform: uppercase;
      letter-spacing: 0.03em;
    }

    .archived-empty,
    .archived-error {
      padding: 0.375rem 0.75rem 0.5rem 1.5rem;
      font-size: var(--chat-fs-sm);
      color: var(--scion-text-muted, #64748b);
    }

    .archived-item {
      color: var(--scion-text-muted, #64748b);
    }

    .thread-item .unread-dot {
      width: 6px;
      height: 6px;
      border-radius: 50%;
      background: var(--scion-primary, #3b82f6);
      flex-shrink: 0;
    }

    .thread-item .mention-dot {
      width: 6px;
      height: 6px;
      border-radius: 50%;
      background: var(--scion-danger-500, #ef4444);
      flex-shrink: 0;
    }

    .thread-item .pin-icon {
      font-size: var(--chat-fs-xs);
      color: var(--scion-text-muted, #64748b);
      flex-shrink: 0;
    }

    .thread-item .mute-icon {
      font-size: var(--chat-fs-xs);
      color: var(--scion-text-muted, #64748b);
      flex-shrink: 0;
    }

    /* Thread DnD feedback */
    .thread-item.dragging {
      opacity: 0.4;
    }

    .thread-item.drag-over {
      box-shadow: inset 0 2px 0 0 var(--scion-primary, #3b82f6);
    }

    /* Thread group header */
    .thread-group-header {
      display: flex;
      align-items: center;
      gap: 0.375rem;
      padding: 0.375rem 0.75rem 0.375rem 1.25rem;
      cursor: pointer;
      font-size: 0.6875rem;
      font-weight: 600;
      text-transform: uppercase;
      letter-spacing: 0.04em;
      color: var(--scion-text-muted, #64748b);
      user-select: none;
    }

    .thread-group-header:hover {
      color: var(--scion-text, #1e293b);
    }

    .thread-group-header.drag-over {
      box-shadow: inset 0 2px 0 0 var(--scion-primary, #3b82f6);
    }

    .thread-group-header .chevron {
      transition: transform 0.15s;
      font-size: 0.625rem;
    }

    .thread-group-header .chevron.collapsed {
      transform: rotate(-90deg);
    }

    .thread-group-header .group-name {
      flex: 1;
      overflow: hidden;
      text-overflow: ellipsis;
      white-space: nowrap;
    }

    .thread-group-header .group-count {
      font-size: 0.625rem;
      color: var(--scion-text-muted, #64748b);
      font-weight: 400;
    }

    /* Threads inside a group get a slight indent */
    .thread-group .thread-item {
      padding-left: 2.25rem;
    }

    /* Group name inline input */
    .group-name-input {
      padding: 0.25rem 0.75rem 0.25rem 1.25rem;
    }

    .group-name-input sl-input::part(base) {
      font-size: 0.8125rem;
      min-height: 1.5rem;
      background: var(--scion-surface-raised, #ffffff);
      border-color: var(--scion-border, #e2e8f0);
    }

    .group-name-input sl-input::part(input) {
      color: var(--scion-text, #1e293b);
    }

    /* Create thread inline input */
    .create-thread {
      display: flex;
      align-items: center;
      gap: 0.375rem;
      padding: 0.25rem 0.75rem 0.25rem 1.75rem;
    }

    .create-thread sl-input::part(base) {
      font-size: var(--chat-fs-md);
      min-height: 1.75rem;
      background: var(--scion-surface-raised, #ffffff);
      border-color: var(--scion-border, #e2e8f0);
    }

    .create-thread sl-input::part(input) {
      color: var(--scion-text, #1e293b);
    }

    .rename-input::part(input) {
      color: var(--scion-text, #1e293b);
    }

    .rename-input::part(base) {
      background: var(--scion-surface-raised, #ffffff);
      border-color: var(--scion-border, #e2e8f0);
    }

    /* Context menu. It renders hidden and is shown once placed in the viewport. */
    .context-menu {
      visibility: hidden;
      position: fixed;
      z-index: 1000;
      background: var(--scion-surface, #ffffff);
      border: 1px solid var(--scion-border, #e2e8f0);
      border-radius: var(--scion-radius);
      box-shadow: 0 4px 12px rgba(0, 0, 0, 0.12);
      min-width: 160px;
      padding: 0.25rem 0;
    }

    .context-menu-item {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      padding: 0.375rem 0.75rem;
      font-size: var(--chat-fs-md);
      cursor: pointer;
      color: var(--scion-text, #1e293b);
    }

    .context-menu-item:hover,
    .context-menu-item:focus {
      background: var(--scion-bg-subtle, #f1f5f9);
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
    }

    /* Pull-to-refresh indicator, above the rail body. */
    .pull-indicator {
      display: flex;
      align-items: center;
      justify-content: center;
      flex-shrink: 0;
      overflow: hidden;
      color: var(--scion-text-muted, #64748b);
      font-size: var(--chat-fs-lg);
      transition: height 0.2s ease;
    }

    .pull-indicator.dragging {
      transition: none;
    }

    .pull-indicator sl-icon {
      transition: transform 0.15s ease;
    }

    .pull-indicator.armed sl-icon {
      transform: rotate(180deg);
    }

    @media (prefers-reduced-motion: reduce) {
      .pull-indicator,
      .pull-indicator sl-icon {
        transition: none;
      }
    }

    /* Loading / empty */
    .loading-state {
      display: flex;
      align-items: center;
      justify-content: center;
      padding: 2rem;
      color: var(--scion-text-muted, #64748b);
    }

    /* Text for assistive technology only. */
    .sr-only {
      position: absolute;
      width: 1px;
      height: 1px;
      padding: 0;
      margin: -1px;
      overflow: hidden;
      clip: rect(0, 0, 0, 0);
      white-space: nowrap;
      border: 0;
    }

    /* One space's thread list, still loading. */
    .threads-loading {
      display: flex;
      justify-content: center;
      padding: 0.5rem;
      font-size: var(--chat-fs-md, 0.875rem);
      color: var(--scion-text-muted, #64748b);
    }

    /* Filter toolbar */
    .rail-toolbar {
      display: flex;
      align-items: center;
      padding: 0.375rem 0.75rem;
      border-bottom: 1px solid var(--scion-border, #e2e8f0);
    }

    .filter-toggle {
      display: flex;
      border: 1px solid var(--scion-border, #e2e8f0);
      border-radius: calc(var(--scion-radius) * 0.75);
      flex: 1;
      width: 100%;
      min-width: 0;
    }

    .filter-toggle > button:first-child {
      border-top-left-radius: var(--scion-radius-sm);
      border-bottom-left-radius: var(--scion-radius-sm);
    }

    .filter-toggle > button:last-child {
      border-top-right-radius: var(--scion-radius-sm);
      border-bottom-right-radius: var(--scion-radius-sm);
    }

    .filter-toggle > button,
    .filter-toggle > .filter-split {
      flex: 1 1 auto;
      min-width: 0;
    }

    .filter-split {
      display: inline-flex;
      align-items: stretch;
    }

    .filter-split > .filter-dropdown {
      display: flex;
      flex: 0 0 auto;
    }

    .filter-split > .filter-dropdown::part(trigger) {
      display: flex;
    }

    .filter-toggle button {
      display: inline-flex;
      align-items: center;
      gap: 0.25rem;
      height: 1.5rem;
      border: none;
      background: var(--scion-surface, #ffffff);
      color: var(--scion-text-muted, #64748b);
      cursor: pointer;
      padding: 0 0.5rem;
      font-size: var(--chat-fs-sm);
      font-family: inherit;
      font-weight: 500;
      transition: all 150ms ease;
      white-space: nowrap;
      min-width: 0;
      justify-content: center;
    }

    /* No divider and minimal padding: the chevron sits against the icon so
       the pair reads as one split control. */
    .filter-toggle .filter-split-caret {
      flex: 0 0 auto;
      padding: 0 0.0625rem 0 0.25rem;
      border-right: none;
    }

    .filter-toggle .filter-split-main {
      flex: 1 1 auto;
      padding: 0 0.4375rem 0 0.125rem;
    }

    @container (max-width: 259px) {
      .rail-toolbar {
        padding: 0.375rem 0.5rem;
      }

      .filter-toggle button {
        padding: 0 0.25rem;
        gap: 0.125rem;
        font-size: var(--chat-fs-xs);
      }

      .filter-toggle .filter-split-caret {
        padding: 0 0.0625rem 0 0.1875rem;
      }

      .filter-toggle .filter-split-main {
        padding: 0 0.25rem 0 0.0625rem;
      }

      .filter-toggle button sl-icon:not(.filter-caret) {
        font-size: var(--chat-fs-xs);
      }
    }

    .filter-toggle > :not(:last-child) {
      border-right: 1px solid var(--scion-border, #e2e8f0);
    }

    .filter-toggle button:hover:not(.active) {
      background: var(--scion-bg-subtle, #f1f5f9);
    }

    .filter-toggle button.active {
      background: var(--scion-primary, #3b82f6);
      color: var(--scion-primary-text, #ffffff);
    }

    .filter-toggle button sl-icon {
      font-size: var(--chat-fs-sm);
      flex-shrink: 0;
    }

    .filter-toggle button .filter-caret {
      font-size: var(--chat-fs-2xs);
      flex-shrink: 0;
      transition: transform 150ms ease;
    }

    .filter-toggle button[aria-expanded='true'] .filter-caret {
      transform: rotate(180deg);
    }

    .filter-toggle button:focus-visible {
      outline: 2px solid var(--scion-primary, #3b82f6);
      outline-offset: -2px;
    }

    .starred-state {
      padding: 0.75rem;
      font-size: var(--chat-fs-sm);
      color: var(--scion-text-muted, #64748b);
    }

    .starred-state p {
      margin: 0 0 0.5rem;
    }

    .starred-empty-title {
      font-size: var(--chat-fs-md);
      color: var(--scion-text, #1e293b);
      font-weight: 500;
    }

    .starred-refresh-error {
      display: flex;
      align-items: center;
      gap: 0.25rem;
      flex-wrap: wrap;
    }

    .starred-more {
      display: flex;
      align-items: center;
      justify-content: center;
      gap: 0.5rem;
      padding: 0.5rem;
      font-size: var(--chat-fs-sm);
      color: var(--scion-text-muted, #64748b);
    }

    .sort-btn {
      flex-shrink: 0;
    }

    .sort-btn::part(base) {
      font-size: var(--chat-fs-base);
      padding: 0.125rem;
    }

    /* Sort dropdown */
    .sort-selector {
      padding: 0.375rem 0.75rem;
      border-bottom: 1px solid var(--scion-border, #e2e8f0);
    }

    /* Rename input */
    .rename-input {
      width: 100%;
    }

    .rename-input::part(base) {
      font-size: var(--chat-fs-md);
      min-height: 1.5rem;
    }

    /* Emoji picker dialog */
    .emoji-grid {
      display: grid;
      grid-template-columns: repeat(8, 1fr);
      gap: 0.25rem;
      padding: 0.5rem;
    }

    .emoji-grid button {
      background: none;
      border: 1px solid transparent;
      border-radius: var(--scion-radius-sm);
      font-size: 1.25rem;
      line-height: 1;
      padding: 0.375rem;
      cursor: pointer;
      text-align: center;
    }

    .emoji-grid button:hover {
      background: var(--scion-bg-subtle, #f1f5f9);
      border-color: var(--scion-border, #e2e8f0);
    }

    /* Stop iOS/Android focus-zoom on the rail's Shoelace inputs, whose
       local ::part(base) font-size overrides bypass the app-wide
       --sl-input-font-size-* variable, independent of layout density (an
       iPad is coarse-pointer but wider than the mobile breakpoint, so it
       still needs this). */
    @media (pointer: coarse) {
      .group-name-input sl-input::part(base),
      .create-thread sl-input::part(base),
      .rename-input::part(base) {
        font-size: max(16px, var(--chat-fs-md));
      }
    }

    /* Long-press opens the row menu on touch: keep iOS's callout and text
       selection from taking the press first. */
    @media (hover: none) {
      .thread-item,
      .thread-group-header {
        -webkit-touch-callout: none;
        -webkit-user-select: none;
        user-select: none;
      }
    }

    @media (max-width: 768px) {
      /* Beyond comfy: real-device feedback asked for rail text bigger than
         the comfy token set gives, not just comfy-forced-on-mobile. */
      .rail-header {
        font-size: 18px;
        padding: 0.375rem 0.75rem;
      }

      .thread-item {
        font-size: 17px;
        min-height: 48px;
      }

      .thread-item .unread-dot,
      .thread-item .mention-dot {
        width: 8px;
        height: 8px;
      }

      .space-header {
        font-size: 14px;
        min-height: 44px;
      }

      .space-header .unread-badge {
        font-size: 12px;
        min-width: 1.25rem;
        padding: 0.125rem 0.375rem;
      }

      /* A real 44px-tall button, not a ::before-expanded hit area: the
         rounded segmented border on .filter-toggle needs overflow: hidden,
         which clips any pseudo-element that tries to extend past the
         container's own edge — an invisible hit area here would never
         actually be reachable. */
      .filter-toggle button {
        font-size: 15px;
        min-height: 44px;
      }

      .filter-toggle .filter-split-caret {
        min-width: 32px;
      }

      .filter-dropdown sl-menu-item::part(base) {
        font-size: 16px;
      }

      .sort-btn::part(base) {
        width: 44px;
        height: 44px;
      }

      .space-actions sl-icon-button::part(base) {
        width: 44px;
        height: 44px;
      }

      .space-actions sl-menu-item::part(base) {
        font-size: 16px;
      }
    }
  `;

  override connectedCallback(): void {
    super.connectedCallback();
    // Restore persisted filter/sort from localStorage.
    const savedFilter = localStorage.getItem(RAIL_FILTER_STORAGE_KEY);
    if (savedFilter === 'unread' || savedFilter === 'mentions') {
      this.spaceFilter = savedFilter;
      this.unreadMode = savedFilter;
    }
    if (savedFilter === 'starred') this.spaceFilter = 'starred';
    this.starred.addEventListener('change', this.handleStarredChange);
    stateManager.addEventListener('chat-stars-updated', this.handleStarredInvalidate);
    stateManager.addEventListener('connected', this.handleStarredInvalidate);
    chatStarsLocalChanges.addEventListener('changed', this.handleStarredInvalidate);
    // Returning to the tab refetches once (visibilitychange covers it; a
    // window focus listener as well would refetch twice).
    document.addEventListener('visibilitychange', this.handleStarredVisibility);
    if (this.spaceFilter === 'starred') this.startStarred();
    // Collapsed thread-groups are restored in willUpdate, not here — see its
    // doc comment (round-4 review, N7).
    void this.loadData();
    // Touches inside the shadow root reach the host, so listen there: the
    // rail body is re-rendered across the first load.
    this.pullToRefresh.attach(this);
    // Close context menu on outside click
    this._outsideClickHandler = this.handleOutsideClick.bind(this);
    document.addEventListener('click', this._outsideClickHandler);
    window.addEventListener(FEATURE_FLAGS_CHANGED_EVENT, this._onFeatureFlagsChanged);
  }

  override willUpdate(_changedProperties: Map<string, unknown>): void {
    // Single home for restoring collapsedGroups, run before every render so
    // there is no expand-then-collapse flash. Comparing `currentUserId`
    // against `_collapseLoadedFor` directly — rather than inspecting Lit's
    // changedProperties old/new pair — covers every way the ID can arrive
    // in one check: already set before connect (the normal chat.ts case,
    // where the very first willUpdate sees `currentUserId !== null` and
    // restores), a late-arriving ID after connect, and even a live switch
    // from one signed-in user to another. An old version of this gated on
    // `changedProperties.get('currentUserId') === ''`, which only caught
    // the "was never set, now is" case and missed a same-tick post-append
    // set (the old value reads as `undefined`, not `''`) and any u1-to-u2
    // switch (round-4 review, N7).
    if (this.currentUserId !== this._collapseLoadedFor) {
      this._collapseLoadedFor = this.currentUserId;
      this.collapsedGroups = loadCollapsedGroupIds(this.currentUserId);
    }
    this.syncStarredFilter(_changedProperties);
    // Expanding a space is asking for its threads: one whose last load
    // failed (and is out of automatic retries) tries again.
    const wasCollapsed = _changedProperties.get('collapsedSpaces') as Set<string> | undefined;
    if (wasCollapsed) {
      for (const id of wasCollapsed) {
        // A load already in flight (the header click's own) is not a retry.
        if (this.collapsedSpaces.has(id) || this.threadsBySpace.has(id)) continue;
        if (this.loadingThreads.has(id)) continue;
        if (this._threadLoadFailures.has(id)) {
          this._threadLoadFailures.delete(id);
          this._threadLoadEpoch.delete(id);
        }
      }
    }
    // Start whatever thread loads the state now calls for: a space expanded
    // or selected since the last render, or the next background load. Run
    // here, before render, so the loading state lands in the same render.
    this.syncThreadLoads();
  }

  override updated(changedProperties: Map<string, unknown>): void {
    if ((this.contextMenuTarget || this.groupContextMenuTarget) && !this.menuAsSheet) {
      const menu = this.renderRoot.querySelector<HTMLElement>('.context-menu');
      placeMenuInViewport(menu, this.contextMenuPos);
      this.menuFocus.afterRender(menu);
    }
    if (changedProperties.has('selectedProjectId') && this.selectedProjectId) {
      this.expandSpaceForSelectedKey();
      if (
        this.archivedExpanded &&
        conversationLifecycleEnabled() &&
        !this._archivedThreadsLoadedSpaces.has(this.selectedProjectId)
      ) {
        void this.loadArchivedThreadsForSpace(this.selectedProjectId).catch(() => {
          this.archivedError = true;
        });
      }
    }
    if (changedProperties.has('selectedKey')) {
      if (this.selectedKey) {
        // Auto-expand the space and group containing the selected thread
        // (deep-link support).
        this.expandSpaceForSelectedKey();
        this.maybeAutoExpandGroupForSelectedKey();
      } else {
        // Nothing selected — no group should be forced open on its behalf.
        this.autoExpandedGroupId = null;
        this._autoExpandComputedForKey = null;
      }
    }
  }

  /**
   * Expand a space without selecting a thread in it. Mobile space navigation
   * stops here: the point is to show the thread list, not to open a thread.
   */
  expandSpace(projectId: string): void {
    if (!this.collapsedSpaces.has(projectId)) return;
    const next = new Set(this.collapsedSpaces);
    next.delete(projectId);
    this.collapsedSpaces = next;
  }

  /** Expand the space that contains the currently selected thread. */
  private expandSpaceForSelectedKey(): void {
    // The route names the space: expand it without waiting for its threads.
    // Only once the space list has it, so a reload's "collapse brand-new
    // spaces" pass cannot fold it straight back up.
    const routed = this.selectedProjectId;
    if (routed && this.spaces.some((s) => s.projectId === routed)) {
      if (this.collapsedSpaces.has(routed)) {
        const next = new Set(this.collapsedSpaces);
        next.delete(routed);
        this.collapsedSpaces = next;
      }
      return;
    }
    for (const space of this.spaces) {
      const threads = this.threadsBySpace.get(space.projectId) || [];
      const hasThread = threads.some((t) => t.id === this.selectedKey);
      if (hasThread && this.collapsedSpaces.has(space.projectId)) {
        const newSet = new Set(this.collapsedSpaces);
        newSet.delete(space.projectId);
        this.collapsedSpaces = newSet;
        break;
      }
    }
  }

  /**
   * Decide, once per distinct `selectedKey`, whether the group containing
   * the selected thread needs a transient auto-expand override (deep-link
   * support): before persisted collapse existed, a group could never hide
   * the active thread — it always started expanded. Now a reload can land
   * on a thread inside a group the user left collapsed, so it is forced
   * open for this view via `autoExpandedGroupId` — never by touching
   * `collapsedGroups`, which stays exactly what the user last set it to.
   *
   * Idempotent per key: `loadData` calls this on every reload (SSE messages,
   * topic changes, etc.), and re-deciding it each time would force the group
   * back open right after the user collapses it, seconds later, with no way
   * to keep it shut while the thread stays open (round-2 review, R3).
   *
   * Does not record a decision until `_prefsLoaded` is true — see that
   * field's doc comment for why a cold deep link would otherwise lock in
   * "no override" before the groups are even known (round-3 review, R4).
   */
  private maybeAutoExpandGroupForSelectedKey(): void {
    if (!this._prefsLoaded) return;
    if (!this.groupsKnownForSelection()) {
      // Undecided for this key, so no override from an earlier one stays.
      if (this._autoExpandComputedForKey !== this.selectedKey) this.autoExpandedGroupId = null;
      return;
    }
    if (this._autoExpandComputedForKey === this.selectedKey) return;
    this._autoExpandComputedForKey = this.selectedKey;
    this.autoExpandedGroupId = null;
    if (!this.selectedKey || this.collapsedGroups.size === 0) return;
    const allGroups = this.allGroups();
    for (const group of allGroups) {
      if (group.threadIds.includes(this.selectedKey) && this.collapsedGroups.has(group.id)) {
        this.autoExpandedGroupId = group.id;
        return;
      }
    }
  }

  /**
   * Project thread groups load per space: the auto-expand decision waits
   * until the selected thread's space (from the route, or found in a loaded
   * thread list) has its groups, for the same reason it waits for
   * `_prefsLoaded`.
   */
  private groupsKnownForSelection(): boolean {
    let projectId = this.selectedProjectId;
    if (!projectId) {
      for (const [id, threads] of this.threadsBySpace) {
        if (threads.some((t) => t.id === this.selectedKey)) {
          projectId = id;
          break;
        }
      }
    }
    return !!projectId && this.projectGroups.has(projectId);
  }

  /**
   * Clear the auto-expand override if the group it names has since stopped
   * containing the selected thread — e.g. the thread was moved to a
   * different group, or the group itself was deleted, server-side. Called
   * only after a successful `loadPrefs`, so "no longer contains" reflects
   * the server's current state rather than a stale or failed fetch.
   *
   * Deliberately does *not* pick a new group for the thread's new location:
   * `maybeAutoExpandGroupForSelectedKey` already declined to reconsider
   * once `selectedKey` is set (that's the whole R3 fix), and re-picking
   * here would reopen a group the user may have collapsed in the meantime.
   * The stale group just stops being forced open — the user's real
   * preference for every group, old and new, is left exactly as it was
   * (round-3 review, N5).
   */
  private clearStaleAutoExpand(): void {
    if (!this.autoExpandedGroupId) return;
    const allGroups = this.allGroups();
    const group = allGroups.find((g) => g.id === this.autoExpandedGroupId);
    if (!group || !group.threadIds.includes(this.selectedKey)) {
      this.autoExpandedGroupId = null;
    }
  }

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    if (this._activeBulkDeleteKeys.size > 0) {
      this.handleBulkDeleteKeys('remove', [...this._activeBulkDeleteKeys]);
    }
    this.pullToRefresh.detach();
    this.starred.removeEventListener('change', this.handleStarredChange);
    stateManager.removeEventListener('chat-stars-updated', this.handleStarredInvalidate);
    stateManager.removeEventListener('connected', this.handleStarredInvalidate);
    chatStarsLocalChanges.removeEventListener('changed', this.handleStarredInvalidate);
    document.removeEventListener('visibilitychange', this.handleStarredVisibility);
    this.stopStarred();
    if (this._pullAnnounceTimer) {
      clearTimeout(this._pullAnnounceTimer);
      this._pullAnnounceTimer = null;
    }
    this.pullAnnouncement = '';
    if (this._outsideClickHandler) {
      document.removeEventListener('click', this._outsideClickHandler);
    }
    window.removeEventListener(FEATURE_FLAGS_CHANGED_EVENT, this._onFeatureFlagsChanged);
    for (const timer of this._recentlyCreatedTimeouts.values()) {
      clearTimeout(timer);
    }
    this._recentlyCreatedTimeouts.clear();
    this._recentlyCreatedTopicIds.clear();
    // Nothing can show these lists now; stop the requests rather than let
    // them run to completion for a detached rail.
    for (const controller of this._threadAborts.values()) controller.abort();
    this._threadAborts.clear();
    this._threadLoads.clear();
    this._threadLoadEpoch.clear();
    if (this._prefsRefreshTimer) {
      clearTimeout(this._prefsRefreshTimer);
      this._prefsRefreshTimer = null;
    }
    for (const controller of this._groupsAborts.values()) controller.abort();
    this._groupsAborts.clear();
    this._groupsLoading.clear();
    this._pendingReadState.clear();
    if (this.loadingThreads.size > 0) this.loadingThreads = new Set();
  }

  private _outsideClickHandler: ((e: Event) => void) | null = null;

  private handleOutsideClick(): void {
    if (!this.contextMenuTarget && !this.groupContextMenuTarget) return;
    this.contextMenuTarget = null;
    this.groupContextMenuTarget = null;
    this.menuFocus.closed();
  }

  /** Keyboard focus around the thread and group popup menus. */
  private readonly menuFocus = new MenuFocus();

  /**
   * Reload all data (called externally when SSE events indicate changes).
   * `startedAfter` — when the triggering event was delivered, on the
   * shared loads' clock — lets the spaces load share a request another
   * owner made after that event; by default only a request started after
   * the call will do.
   */
  async reload(options: { startedAfter?: number } = {}): Promise<void> {
    // Topic and activity changes reach the rail through reload: the Starred
    // rail refetches too (coalesced by its controller).
    if (this.spaceFilter === 'starred') void this.starred.refresh();
    await this.loadData(options.startedAfter);
  }

  /**
   * Refresh everything the rail shows, as a user pull-to-refresh does: the
   * spaces with their unread rollups and the thread lists, and (through the
   * `rail-refresh` event) whatever the page loads alongside the rail, such
   * as DM state. Unlike {@link reload}, it never reuses an earlier response.
   *
   * Single-flight: a call while a refresh is running joins it. `quiet`
   * (for refreshes code starts, such as a catch-up) refreshes without the
   * pull indicator; a user pull shows it, also when it joins a quiet one.
   */
  refresh(options: { quiet?: boolean } = {}): Promise<void> {
    return this.pullToRefresh.refresh(options);
  }

  /**
   * The body of {@link refresh}. A rail load already running is joined
   * (loadData queues one trailing pass, so the answer is never older than
   * this call), then the thread lists on screen, which refetch after it;
   * the page adds its own loads through the event's `waitUntil`.
   *
   * A shown refresh reports how it went: a toast if the spaces or a page
   * load failed, otherwise a short "Updated" for assistive technology. A
   * quiet one reports nothing.
   */
  private async runRefresh(): Promise<void> {
    const extra: Promise<unknown>[] = [];
    this.dispatchEvent(
      new CustomEvent<RailRefreshDetail>('rail-refresh', {
        detail: { waitUntil: (p) => extra.push(p) },
        bubbles: true,
        composed: true,
      })
    );
    const rail = (async (): Promise<boolean> => {
      const ok = await this.loadData();
      await this.visibleThreadLoads();
      return ok;
    })();
    // Under the Starred filter a refresh refetches the starred conversations.
    if (this.spaceFilter === 'starred') {
      extra.push(
        (async (): Promise<boolean> => {
          await this.starred.refresh();
          return this.starred.error === '';
        })()
      );
    }
    const results = await Promise.allSettled([rail, ...extra]);
    if (!this.pullToRefresh.showingRefresh) return;
    const ok = results.every((r) => r.status === 'fulfilled' && r.value !== false);
    if (ok) {
      this.announcePull('Updated');
    } else {
      showToast('Couldn’t refresh. Check your connection and try again.', 'warning');
    }
  }

  /** Say `message` in the pull indicator's live region, then clear it. */
  private announcePull(message: string): void {
    if (this._pullAnnounceTimer) clearTimeout(this._pullAnnounceTimer);
    this.pullAnnouncement = message;
    this._pullAnnounceTimer = setTimeout(() => {
      this._pullAnnounceTimer = null;
      this.pullAnnouncement = '';
    }, PULL_ANNOUNCE_MS);
  }

  private _pullAnnounceTimer: ReturnType<typeof setTimeout> | null = null;

  /**
   * Wait for the thread lists on screen to be current: the reload that just
   * finished made them stale, and the next render starts their refetch. A
   * space whose list was already loading when the reload landed fetches
   * once more after that load. A failed load is waited out, not retried
   * forever.
   */
  private async visibleThreadLoads(): Promise<void> {
    const waitFor = async (id: string): Promise<void> => {
      // A few rounds cover: an older load in flight, its refetch, and one
      // automatic retry of a failure.
      for (let round = 0; round < 4 && this.isConnected; round++) {
        await this.updateComplete;
        const load = this.loadingThreads.has(id) ? this._threadLoads.get(id) : undefined;
        if (!load) return;
        await load;
      }
    };
    await this.updateComplete;
    const ids = [...this.visibleThreadSpaceIds()].filter((id) => this._knownSpaceIds.has(id));
    await Promise.allSettled(ids.map(waitFor));
  }

  /**
   * A space's thread list, loading it first if the rail has not. Lets the
   * page pick a space's #general on a deep link without a second request
   * for the list the rail is about to show.
   */
  async threadsFor(projectId: string): Promise<ChatSpaceThread[]> {
    if (!this.threadsBySpace.has(projectId)) await this.ensureThreads(projectId);
    return this.threadsBySpace.get(projectId) ?? [];
  }

  /** Returns the list of space project IDs for SSE subscription. */
  getSpaceIds(): string[] {
    return this.spaces.map((s) => s.projectId);
  }

  /**
   * Load the spaces and preferences, coalescing overlapping calls: a call
   * made while a load is running does not start a second, concurrent one —
   * it queues exactly one trailing load (the running one may have read the
   * server before whatever prompted the call) and shares its promise.
   *
   * Resolves to whether the last pass loaded the spaces: that pass answers
   * every call, the ones it absorbed included.
   */
  private loadData(startedAfter: number = chatLoadClock()): Promise<boolean> {
    if (this._loadInFlight) {
      this._reloadQueued = true;
      // The trailing pass must answer every call it absorbs.
      this._queuedStartedAfter = Math.max(this._queuedStartedAfter, startedAfter);
      return this._loadInFlight;
    }
    const run = async (): Promise<boolean> => {
      let after = startedAfter;
      try {
        let ok: boolean;
        do {
          this._reloadQueued = false;
          this._queuedStartedAfter = -Infinity;
          ok = await this.loadDataOnce(after);
          after = this._queuedStartedAfter;
        } while (this._reloadQueued && this.isConnected);
        return ok;
      } finally {
        this._loadInFlight = null;
      }
    };
    this._loadInFlight = run();
    return this._loadInFlight;
  }

  /** The running {@link loadData} pass, if any. */
  private _loadInFlight: Promise<boolean> | null = null;
  /** A {@link loadData} call arrived during the running pass; run once more after it. */
  private _reloadQueued = false;
  /** The newest `startedAfter` among the calls the trailing pass answers. */
  private _queuedStartedAfter = -Infinity;

  /** One spaces/prefs pass; resolves to whether the spaces loaded. */
  private async loadDataOnce(startedAfter: number): Promise<boolean> {
    // Only show the full-page spinner on the very first load. Subsequent
    // reloads (e.g. SSE-triggered) update data in-place without a flash.
    const initial = !this._initialLoadDone;
    if (initial) {
      this.loading = true;
    }
    try {
      const [spacesOk, prefsOk] = await Promise.all([
        this.loadSpaces(initial, startedAfter),
        this.loadPrefs(),
      ]);
      // Pruning reads this.spaces and each space's project groups to decide
      // what's stale, so it must not run unless the load was clean in this
      // pass — see pruneCollapsedGroups' doc comment for what goes wrong
      // otherwise.
      if (spacesOk && prefsOk) {
        this.pruneCollapsedGroups();
      }
      if (prefsOk) {
        this.clearStaleAutoExpand();
      }
      if (this.selectedKey) {
        this.maybeAutoExpandGroupForSelectedKey();
      }
      return spacesOk;
    } finally {
      // Names and rollup badges render now; thread lists follow per space
      // (see syncThreadLoads), so a slow thread list no longer holds the
      // whole rail behind a spinner.
      this._listsReady = true;
      this.loading = false;
      // Notify parent that rail data is ready (for SSE scope setup)
      this.dispatchEvent(
        new CustomEvent('rail-loaded', {
          detail: {
            spaceIds: this.getSpaceIds(),
            spaces: this.spaces.map((s) => ({
              projectId: s.projectId,
              projectSlug: s.projectSlug,
              projectName: s.projectName,
            })),
          },
          bubbles: true,
          composed: true,
        })
      );
    }
  }

  /** Track whether spaces have been loaded at least once. */
  private _initialLoadDone = false;

  /** Track known space IDs so we can collapse only truly new spaces on reload. */
  private _knownSpaceIds = new Set<string>();

  /**
   * Loads spaces; returns whether the load succeeded (used to gate pruning).
   * The first load shares a startup request another owner already made; a
   * reload follows a change and only shares a request that started
   * after `startedAfter` (see {@link reload}).
   */
  private async loadSpaces(initial: boolean, startedAfter: number): Promise<boolean> {
    const loading = chatSpacesLoad.load(
      initial ? { maxAgeMs: CHAT_STARTUP_REUSE_MS } : { startedAfter }
    );
    // When the request this answer comes from was sent (it may be shared).
    const requestedAt = chatSpacesLoad.startedAt() ?? chatLoadClock();
    const data = await loading;
    if (!data) return false;
    this._spacesStartedAt = requestedAt;
    this.spaces = (data.spaces ?? []) as ChatSpace[];
    const newSpaceIds = new Set(this.spaces.map((s) => s.projectId));
    if (!this._initialLoadDone) {
      // Collapse all spaces by default on first load — user expands explicitly
      this.collapsedSpaces = new Set(newSpaceIds);
      this._initialLoadDone = true;
    } else {
      // Preserve existing collapsed/expanded state on reload.
      // Remove stale entries for spaces that no longer exist.
      const updated = new Set([...this.collapsedSpaces].filter((id) => newSpaceIds.has(id)));
      // Collapse any brand-new spaces the user hasn't seen yet.
      for (const id of newSpaceIds) {
        if (!this._knownSpaceIds.has(id)) {
          updated.add(id);
        }
      }
      this.collapsedSpaces = updated;
    }
    this._knownSpaceIds = newSpaceIds;
    // On a reload, every thread list loaded so far predates whatever
    // prompted it: the ones on screen refetch on the next render, the rest
    // when next expanded (see syncThreadLoads). Not on the first load — a
    // list fetched before it (a space deep link asking `threadsFor` early)
    // is as fresh as this response and is kept.
    if (!initial) {
      this._threadsEpoch++;
      this._threadLoadFailures.clear();
    }
    // Expand the space holding the selected thread — the deep-link case on
    // the first load, and on every reload too (as before lazy loading), so a
    // reload keeps the open thread's space open.
    if (this.selectedKey || this.selectedProjectId) {
      this.expandSpaceForSelectedKey();
    }
    return true;
  }

  /** When the request behind the current spaces list was sent (`chatLoadClock`). */
  private _spacesStartedAt = -Infinity;
  /** Set once the first spaces/prefs pass has finished; thread loads wait for it. */
  private _listsReady = false;
  /** Bumped by every spaces load: a thread list fetched in an older epoch is stale. */
  private _threadsEpoch = 0;
  /** The {@link _threadsEpoch} in which each space's latest thread load started. */
  private _threadLoadEpoch = new Map<string, number>();
  /** In-flight thread loads, aborted when superseded or when the rail detaches. */
  private _threadAborts = new Map<string, AbortController>();
  /** The latest thread load per space (settled ones stay until replaced). */
  private _threadLoads = new Map<string, Promise<void>>();

  /**
   * Spaces whose thread list is needed now: expanded ones, plus the one
   * holding the open thread (it may be collapsed by the user and still
   * need its threads for the unread filter and selection).
   */
  private visibleThreadSpaceIds(): Set<string> {
    const ids = new Set<string>();
    if (this.spaceFilter === 'mentions') {
      // `/api/v1/chat/spaces` reports unreadCount per space, not a per-space
      // hasUnreadMention rollup. Load threads for every space with unread
      // activity (or a server-supplied mention flag) so client-side mentions
      // filtering can identify spaces containing an unread mention.
      for (const space of this.spaces) {
        if (space.unreadCount > 0 || space.hasUnreadMention) {
          ids.add(space.projectId);
        }
      }
    } else {
      for (const space of this.spaces) {
        if (!this.collapsedSpaces.has(space.projectId)) ids.add(space.projectId);
      }
    }
    if (this.selectedProjectId) ids.add(this.selectedProjectId);
    return ids;
  }

  /**
   * Whether space order needs every space's thread list: activity sort,
   * with a server that does not report per-space activity. Then the
   * remaining spaces load in the background, behind the visible ones.
   */
  private needsBackgroundThreadLoads(): boolean {
    const mode = this.prefs.spaceSortMode;
    if (mode === 'alpha' || mode === 'custom') return false;
    return !this.spaces.some((s) => s.lastActivityAt !== undefined);
  }

  /**
   * Whether the first round of background thread loads has finished (each
   * listed space attempted, none still loading). Latches: later reloads
   * refetch in the background too, and the rail keeps its activity order
   * through them instead of falling back to the server's order each time.
   */
  private activityOrderSettled(): boolean {
    if (this._activityOrderSettled) return true;
    const pending =
      this.loadingThreads.size > 0 ||
      this.spaces.some(
        (s) =>
          this._knownSpaceIds.has(s.projectId) &&
          (this._threadLoadEpoch.get(s.projectId) ?? -1) < this._threadsEpoch
      );
    if (!pending) this._activityOrderSettled = true;
    return this._activityOrderSettled;
  }

  /** See {@link activityOrderSettled}. */
  private _activityOrderSettled = false;

  /**
   * Start the thread loads the current state calls for. Visible spaces go
   * first and all at once; with {@link needsBackgroundThreadLoads}, the rest
   * follow at most {@link BACKGROUND_THREAD_LOADS} at a time — each finished
   * load re-renders, which calls this again for the next one.
   */
  private syncThreadLoads(): void {
    if (!this._listsReady || !this.isConnected) return;
    // A space with a load in flight is left alone even if a reload made it
    // stale: aborting it would let a busy hub (a reload every message
    // burst, slower list responses) restart it forever, so it never lands.
    // It lands, re-renders, and this runs again to fetch it once more.
    const needsLoad = (id: string): boolean =>
      !this.loadingThreads.has(id) && (this._threadLoadEpoch.get(id) ?? -1) < this._threadsEpoch;
    // Only spaces the last spaces load returned: a thread list is fetched
    // for a space the server listed, never for one that has since gone.
    const known = this._knownSpaceIds;
    const visible = this.visibleThreadSpaceIds();
    for (const id of visible) {
      if (known.has(id) && needsLoad(id)) void this.loadThreads(id);
    }
    this.syncProjectGroupLoads();
    if (!this.needsBackgroundThreadLoads()) return;
    let running = [...this.loadingThreads].filter((id) => !visible.has(id)).length;
    for (const space of this.spaces) {
      if (running >= BACKGROUND_THREAD_LOADS) break;
      const id = space.projectId;
      if (visible.has(id) || !known.has(id) || !needsLoad(id)) continue;
      void this.loadThreads(id);
      running++;
    }
  }

  /**
   * Load one space's thread list. Supersedes (aborts) an earlier load of
   * the same space — only explicit callers do that (creating a thread in an
   * unloaded space); {@link syncThreadLoads} never starts a load for a space
   * that has one in flight. Resolves when this load settles.
   */
  private loadThreads(projectId: string): Promise<void> {
    this._threadAborts.get(projectId)?.abort();
    const controller = new AbortController();
    this._threadAborts.set(projectId, controller);
    this._threadLoadEpoch.set(projectId, this._threadsEpoch);
    const startedAt = chatLoadClock();
    if (!this.loadingThreads.has(projectId)) {
      this.loadingThreads = new Set(this.loadingThreads).add(projectId);
    }
    const done = (): void => {
      if (this._threadAborts.get(projectId) !== controller) return;
      this._threadAborts.delete(projectId);
      const next = new Set(this.loadingThreads);
      next.delete(projectId);
      this.loadingThreads = next;
      if (next.size === 0) this.settlePendingReadState();
    };
    const fail = (): void => {
      // Retry automatically once per epoch (the next render's sync picks it
      // up); after that, only an explicit expand or header click, or the
      // next reload, tries again — a hub that keeps failing is not polled.
      const failures = (this._threadLoadFailures.get(projectId) ?? 0) + 1;
      this._threadLoadFailures.set(projectId, failures);
      if (failures <= THREAD_LOAD_AUTO_RETRIES) this._threadLoadEpoch.delete(projectId);
    };
    // The space's project groups load alongside its threads and land in the
    // same update, so a grouped thread never shows ungrouped first (design
    // section 5).
    const groupsLoad = this.fetchProjectGroups(projectId, controller.signal);
    const load = (async (): Promise<void> => {
      try {
        const res = await apiFetch(`/api/v1/chat/spaces/${encodeURIComponent(projectId)}/threads`, {
          signal: controller.signal,
        });
        if (!res.ok) {
          if (!controller.signal.aborted) fail();
          return;
        }
        const data = (await res.json()) as { threads?: ChatSpaceThread[] };
        if (controller.signal.aborted) return;
        const groups = await groupsLoad;
        if (controller.signal.aborted) return;
        this.commitProjectGroups(projectId, groups);
        this._threadLoadFailures.delete(projectId);
        const threads = data.threads || [];
        const newMap = new Map(this.threadsBySpace);
        newMap.set(projectId, threads);
        this.threadsBySpace = newMap;
        this.applyPendingReadState(projectId, threads, startedAt);
        // A thread deep link without a routed space resolves here.
        if (this.selectedKey && !this.selectedProjectId) this.expandSpaceForSelectedKey();
        // Project groups: the space of a thread deep link without a routed
        // space is known only now (see `groupsKnownForSelection`).
        if (this.selectedKey) this.maybeAutoExpandGroupForSelectedKey();
      } catch {
        // A network failure, or an abort (by detach or an explicit newer
        // load), which is not a failure of this space.
        if (!controller.signal.aborted) fail();
      } finally {
        done();
      }
    })();
    this._threadLoads.set(projectId, load);
    return load;
  }

  /** Consecutive failed thread loads per space, reset by a success or a reload. */
  private _threadLoadFailures = new Map<string, number>();

  /**
   * Make sure a space's threads are loaded, and wait for that. Used where
   * an action needs the list — opening #general from a collapsed space, a
   * space deep link. A load already in flight is joined rather than
   * restarted; with none and no list (never loaded, or the last attempt
   * failed), this is an explicit request and loads regardless of retries.
   */
  private async ensureThreads(projectId: string): Promise<void> {
    if (!this.loadingThreads.has(projectId)) {
      const stale = (this._threadLoadEpoch.get(projectId) ?? -1) < this._threadsEpoch;
      if (stale || !this.threadsBySpace.has(projectId)) void this.loadThreads(projectId);
    }
    // A load can be superseded while awaited; wait for whichever is current.
    let pending = this._threadLoads.get(projectId);
    while (pending) {
      await pending;
      const next = this._threadLoads.get(projectId);
      if (next === pending) break;
      pending = next;
    }
  }

  /**
   * Read-state changes (thread id → change and when it happened) for
   * threads no loaded list held while some list was still loading — the
   * usual case being the thread just opened, whose space list is still on
   * its way when the thread view advances its read watermark.
   */
  private _pendingReadState = new Map<string, { kind: 'read' | 'unread'; at: number }>();

  /**
   * Apply pending read-state changes for threads in a list that just
   * landed. A list requested before the change still shows the old state,
   * so the change is applied to it the normal way (row and badge). A list
   * requested after it already shows the new state; then only the space
   * badge can be behind, if the spaces list predates the change too.
   *
   * `at` is when the read-state event arrived, after the read POST returned,
   * so a spaces request sent while the POST was in flight counts as older
   * even if the server already rolled the read in; the badge can then drop
   * one too many (floored at zero). The window is narrow and main has the
   * same race class.
   */
  private applyPendingReadState(
    projectId: string,
    threads: ChatSpaceThread[],
    listStartedAt: number
  ): void {
    if (this._pendingReadState.size === 0) return;
    let rollupStale = false;
    for (const thread of threads) {
      const pending = this._pendingReadState.get(thread.id);
      if (!pending) continue;
      this._pendingReadState.delete(thread.id);
      const listIsOlder = listStartedAt < pending.at;
      const rollupIsOlder = this._spacesStartedAt < pending.at;
      if (listIsOlder && rollupIsOlder) {
        // Both predate the change: apply it the normal way, row and badge.
        if (pending.kind === 'read') this.markThreadRead(thread.id, projectId);
        else this.markThreadUnread(thread.id, projectId);
      } else if (listIsOlder) {
        // The badge already reflects it; only the row is behind. Where
        // unread is not tracked there is no unread dot to restore, as in
        // markThreadUnread.
        if (pending.kind === 'unread' && !this.isUnreadTracked(projectId)) continue;
        this.updateThread(
          projectId,
          thread.id,
          pending.kind === 'read'
            ? { hasUnread: false, hasUnreadMention: false }
            : { hasUnread: true }
        );
      } else if (rollupIsOlder) {
        rollupStale = true;
      }
    }
    if (rollupStale) void this.reload();
  }

  /**
   * Once nothing is loading, any pending change whose thread turned up in
   * no list (its space failed to load, say) falls back to refreshing the
   * rollup from the server.
   */
  private settlePendingReadState(): void {
    if (this._pendingReadState.size === 0) return;
    this._pendingReadState.clear();
    if (this.spaces.some((s) => !this.threadsBySpace.has(s.projectId))) void this.reload();
  }

  /** Loads prefs; returns whether the load succeeded (used to gate pruning). */
  private async loadPrefs(): Promise<boolean> {
    const staleGen = this._prefsStaleGen;
    try {
      const res = await apiFetch('/api/v1/chat/user-prefs');
      if (res.ok) {
        const payload: unknown = await res.json();
        this.prefs = parseRailPrefs(payload);
        this._threadGroupsRaw = rawThreadGroups(payload);
        this._prefsLoaded = true;
        // Read after the last reason to think the stored order changed.
        if (this._prefsStaleGen === staleGen) this._prefsStale = false;
        return true;
      }
      return false;
    } catch {
      // Use defaults
      return false;
    }
  }

  /**
   * Save user preferences. Applied locally first so the rail responds to the
   * click, then reconciled with what the server actually stored — the server
   * defaults blank modes, so its answer can differ from the request.
   */
  async savePrefs(update: Partial<RailPrefs>): Promise<void> {
    if (!this._prefsLoaded) {
      // Never written blind: a save from defaults would replace the stored
      // personal groups (hidden, see `rawThreadGroups`) and the user's
      // order. The change is dropped; the preferences are read again for
      // the next one.
      showToast(SAVE_ORDER_FAILED, 'warning');
      void this.loadPrefs();
      return;
    }
    // The one place every write goes through: never send a `threadOrder`
    // map that may predate the migration's write (see `_prefsStale`). The
    // thread-order paths read first themselves, since they compute their
    // order from the preferences before calling this. Fails closed: if the
    // read fails, nothing is written.
    if (this._prefsStale && !(await this.freshPrefsForOrder())) {
      return;
    }
    const previous = this.prefs;
    const newPrefs = { ...this.prefs, ...update };
    this.prefs = newPrefs;
    try {
      const res = await apiFetch('/api/v1/chat/user-prefs', {
        method: 'PUT',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
          spaceSortMode: newPrefs.spaceSortMode,
          threadSortMode: newPrefs.threadSortMode,
          spaceOrder: JSON.stringify(newPrefs.spaceOrder ?? []),
          threadOrder: JSON.stringify(newPrefs.threadOrder ?? {}),
          threadGroups: this.personalGroupsForSave(newPrefs),
        }),
      });
      if (!res.ok) {
        this.prefs = previous;
        return;
      }
      const payload: unknown = await res.json();
      this.prefs = parseRailPrefs(payload);
      this._threadGroupsRaw = rawThreadGroups(payload);
    } catch {
      this.prefs = previous;
    }
  }

  /**
   * The `threadGroups` value a preferences save sends. Personal groups are
   * hidden and never edited, so the stored document goes back exactly as it
   * was read (see `rawThreadGroups`).
   */
  private personalGroupsForSave(prefs: RailPrefs): string {
    if (this._threadGroupsRaw !== undefined) {
      return this._threadGroupsRaw;
    }
    return JSON.stringify(prefs.threadGroups ?? {});
  }

  // ---------------------------------------------------------------------------
  // Sorting
  // ---------------------------------------------------------------------------

  private getSortedSpaces(): ChatSpace[] {
    const spaces = [...this.spaces];
    switch (this.prefs.spaceSortMode) {
      case 'alpha':
        spaces.sort((a, b) => a.projectName.localeCompare(b.projectName));
        break;
      case 'custom':
        if (this.prefs.spaceOrder) {
          const orderMap = new Map(this.prefs.spaceOrder.map((id, i) => [id, i]));
          spaces.sort((a, b) => {
            const ai = orderMap.get(a.projectId);
            const bi = orderMap.get(b.projectId);
            if (ai === undefined && bi === undefined) return 0;
            if (ai === undefined) return 1;
            if (bi === undefined) return -1;
            return ai - bi;
          });
        }
        break;
      case 'activity':
      default:
        // Without per-space activity from the server, the order is derived
        // from thread lists that load in the background. Keep the server's
        // order until they have all landed once, rather than reshuffling
        // the rail as each one arrives.
        if (this.needsBackgroundThreadLoads() && !this.activityOrderSettled()) break;
        // activity sort: spaces with more recent activity first
        // We use the threads' lastActivityAt to derive this
        spaces.sort((a, b) => {
          const aTime = this.getSpaceLastActivity(a.projectId);
          const bTime = this.getSpaceLastActivity(b.projectId);
          return bTime - aTime;
        });
        break;
    }
    return spaces;
  }

  // ---------------------------------------------------------------------------
  // Custom ordering
  // ---------------------------------------------------------------------------

  /**
   * Persist a new space order. Dragging or nudging a space is an unambiguous
   * statement about where it belongs, so it switches the rail to custom sort
   * rather than being refused in activity or alpha mode — the check moving to
   * "Custom" in the sort menu is what tells the user the mode changed. The
   * alternative (disabling the drag outside custom mode) would make the
   * feature undiscoverable: you would have to know to pick Custom first, in a
   * menu that gives no hint of what a custom order even is.
   */
  private async applySpaceOrder(order: string[]): Promise<void> {
    await this.savePrefs({ spaceSortMode: 'custom', spaceOrder: order });
  }

  /** The order the user is currently looking at, as project ids. */
  private currentSpaceOrder(): string[] {
    return this.getSortedSpaces().map((s) => s.projectId);
  }

  /** Move a space one slot up (delta = -1) or down (delta = 1). */
  async moveSpace(spaceId: string, delta: -1 | 1): Promise<void> {
    if (this.spaceFilter !== 'all') return;
    const order = this.currentSpaceOrder();
    const idx = order.indexOf(spaceId);
    if (idx === -1) return;
    const swapIdx = idx + delta;
    if (swapIdx < 0 || swapIdx >= order.length) return;
    const next = [...order];
    [next[idx], next[swapIdx]] = [next[swapIdx], next[idx]];
    await this.applySpaceOrder(next);
  }

  /** Whether a space sits at the first or last edge of the visible list. */
  isSpaceAtEdge(spaceId: string, edge: 'first' | 'last'): boolean {
    if (this.spaceFilter !== 'all') return true;
    const order = this.currentSpaceOrder();
    const idx = order.indexOf(spaceId);
    if (idx === -1) return true;
    return edge === 'first' ? idx === 0 : idx === order.length - 1;
  }

  private handleSpaceDragStart(e: DragEvent, projectId: string): void {
    this.draggingSpaceId = projectId;
    if (e.dataTransfer) {
      e.dataTransfer.effectAllowed = 'move';
      // Firefox ignores a drag that carries no data.
      e.dataTransfer.setData('text/plain', projectId);
    }
  }

  private handleSpaceDragOver(e: DragEvent, projectId: string): void {
    if (!this.draggingSpaceId) return;
    e.preventDefault();
    if (e.dataTransfer) e.dataTransfer.dropEffect = 'move';
    if (this.dragOverSpaceId !== projectId) this.dragOverSpaceId = projectId;
  }

  private async handleSpaceDrop(e: DragEvent, targetProjectId: string): Promise<void> {
    e.preventDefault();
    const sourceId = this.draggingSpaceId;
    this.draggingSpaceId = null;
    this.dragOverSpaceId = null;
    if (!sourceId || sourceId === targetProjectId) return;

    const order = this.currentSpaceOrder();
    const from = order.indexOf(sourceId);
    const to = order.indexOf(targetProjectId);
    if (from === -1 || to === -1) return;
    const next = [...order];
    const [moved] = next.splice(from, 1);
    next.splice(to, 0, moved);
    await this.applySpaceOrder(next);
  }

  private handleSpaceDragEnd(): void {
    this.draggingSpaceId = null;
    this.dragOverSpaceId = null;
  }

  // ---------------------------------------------------------------------------
  // Thread DnD reorder
  // ---------------------------------------------------------------------------

  /** Whether thread reordering is allowed (same logic as space reorder). */
  private canReorderThreads(): boolean {
    return this.spaceFilter === 'all';
  }

  /**
   * A space is explicitly ordered iff it has a non-empty `threadOrder`
   * snapshot — independent of `threadSortMode`, which only ever holds the
   * alpha/recent choice.
   */
  private hasExplicitOrder(projectId: string): boolean {
    return !!this.prefs.threadOrder?.[projectId]?.length;
  }

  /**
   * Case-insensitive, locale-aware name comparison with an id tiebreak —
   * shared by every alpha-sort call site (threads, groups, and the mixed
   * top-level item list) so "Alphabetical" collates identically everywhere.
   */
  private compareByName(aName: string, bName: string, aId: string, bId: string): number {
    const byName = aName.localeCompare(bName, undefined, { sensitivity: 'base' });
    return byName !== 0 ? byName : aId.localeCompare(bId);
  }

  /**
   * Newest-first activity comparison with an id tiebreak — shared by every
   * activity-sort call site.
   */
  private compareByActivity(aTime: number, bTime: number, aId: string, bId: string): number {
    return aTime !== bTime ? bTime - aTime : aId.localeCompare(bId);
  }

  /**
   * Comparator for an explicit per-space snapshot: items present in `order`
   * sort by position; items missing from it sort after, keeping their
   * relative order. Shared by `sortTopLevelItems` and `getSortedThreads`.
   */
  private compareByExplicitOrder(
    order: string[]
  ): (a: { id: string }, b: { id: string }) => number {
    const orderMap = new Map(order.map((id, i) => [id, i]));
    return (a, b) => {
      const ai = orderMap.get(a.id);
      const bi = orderMap.get(b.id);
      if (ai === undefined && bi === undefined) return 0;
      if (ai === undefined) return 1;
      if (bi === undefined) return -1;
      return ai - bi;
    };
  }

  /**
   * A group's members resolved against known threads, sorted under the
   * active mode unless this space has an explicit snapshot (see
   * `hasExplicitOrder`). Shared by `currentGroupThreadOrder` and
   * `renderThreadList`; `threadMap` is scoped to whichever thread set the
   * caller needs (full space, or unread-filtered for display).
   */
  private orderGroupMembers(
    projectId: string,
    group: ThreadGroup,
    threadMap: Map<string, ChatSpaceThread>
  ): ChatSpaceThread[] {
    const members = group.threadIds
      .map((id) => threadMap.get(id))
      .filter((t): t is ChatSpaceThread => t !== undefined);
    if (!this.hasExplicitOrder(projectId)) {
      const mode = this.prefs.threadSortMode;
      members.sort((a, b) => this.compareThreadsForSort(a, b, mode));
    } else {
      // Project groups carry no order of their own (the hub lists members
      // by when they were added); a user's in-group order is their own,
      // recorded as the members' positions in the space's `threadOrder`
      // (see `expandGroupMembers`). Members not recorded there yet keep
      // the hub's order, after the recorded ones.
      members.sort(this.compareByExplicitOrder(this.prefs.threadOrder?.[projectId] ?? []));
    }
    return members;
  }

  /**
   * A group's member ids in display order: resolved known members first
   * (see `orderGroupMembers`), then any raw ids that didn't resolve to a
   * known thread, appended unchanged rather than pruned. Shared by
   * `currentGroupThreadOrder` and `freezeOtherGroupOrders`.
   */
  private displayedGroupIds(
    projectId: string,
    group: ThreadGroup,
    threadMap: Map<string, ChatSpaceThread>
  ): string[] {
    const known = this.orderGroupMembers(projectId, group, threadMap).map((t) => t.id);
    const knownSet = new Set(known);
    const unknown = group.threadIds.filter((id) => !knownSet.has(id));
    return [...known, ...unknown];
  }

  /** A group's members in the order currently on screen, as ids — see `displayedGroupIds`. */
  private currentGroupThreadOrder(projectId: string, groupId: string): string[] {
    const group = this.getGroups(projectId).find((g) => g.id === groupId);
    if (!group) return [];
    const threadMap = new Map((this.threadsBySpace.get(projectId) ?? []).map((t) => [t.id, t]));
    return this.displayedGroupIds(projectId, group, threadMap);
  }

  /**
   * Every group in a space snapshotted to its displayed order, except
   * `exceptIds` (the group(s) the caller is about to write its own order
   * for). Called whenever a drag/nudge gives a space its first explicit
   * top-level snapshot, so every other group's raw `threadIds` matches what
   * it was displaying rather than resurfacing later.
   */
  private freezeOtherGroupOrders(
    projectId: string,
    groups: ThreadGroup[],
    exceptIds: ReadonlySet<string>
  ): ThreadGroup[] {
    const threadMap = new Map((this.threadsBySpace.get(projectId) ?? []).map((t) => [t.id, t]));
    return groups.map((g) =>
      exceptIds.has(g.id) ? g : { ...g, threadIds: this.displayedGroupIds(projectId, g, threadMap) }
    );
  }

  /** The unordered top-level entries for a space: non-general, ungrouped
   * threads, plus each group as a single entry. */
  private topLevelRailItems(projectId: string, threads: ChatSpaceThread[]): RailItem[] {
    const groups = this.getGroups(projectId);
    const groupedThreadIds = new Set(groups.flatMap((g) => g.threadIds));
    const items: RailItem[] = [];
    for (const t of threads) {
      if (t.isGeneral || groupedThreadIds.has(t.id)) continue;
      items.push({ kind: 'thread', id: t.id, thread: t });
    }
    for (const g of groups) {
      items.push({ kind: 'group', id: g.id, group: g });
    }
    return items;
  }

  /** The name to sort a top-level rail item by, under alpha. */
  private railItemName(item: RailItem): string {
    return item.kind === 'thread' ? item.thread.name : item.group.name;
  }

  /**
   * Sort a space's top-level items: by the explicit snapshot when present
   * (see `hasExplicitOrder`), otherwise pinned threads first, then the
   * active alpha/activity mode. A group has no activity of its own, so under
   * Recent it sorts by its most-recently-active member.
   */
  private sortTopLevelItems(
    projectId: string,
    items: RailItem[],
    threadMap: Map<string, ChatSpaceThread>
  ): RailItem[] {
    const sorted = [...items];
    if (this.hasExplicitOrder(projectId)) {
      const order = this.prefs.threadOrder?.[projectId] ?? [];
      sorted.sort(this.compareByExplicitOrder(order));
      return sorted;
    }

    const mode = this.prefs.threadSortMode;
    sorted.sort((a, b) => {
      const aPinned = a.kind === 'thread' && a.thread.pinned ? 0 : 1;
      const bPinned = b.kind === 'thread' && b.thread.pinned ? 0 : 1;
      if (aPinned !== bPinned) return aPinned - bPinned;

      if (mode === 'alpha') {
        return this.compareByName(this.railItemName(a), this.railItemName(b), a.id, b.id);
      }
      const aTime = this.getItemLastActivity(a, threadMap);
      const bTime = this.getItemLastActivity(b, threadMap);
      return this.compareByActivity(aTime, bTime, a.id, b.id);
    });
    return sorted;
  }

  /** A space's top-level display order, as ids (ungrouped threads plus groups, each counted once). */
  private currentTopLevelOrder(projectId: string): string[] {
    const threads = this.threadsBySpace.get(projectId) ?? [];
    const threadMap = new Map(threads.map((t) => [t.id, t]));
    const items = this.topLevelRailItems(projectId, threads);
    return this.sortTopLevelItems(projectId, items, threadMap).map((i) => i.id);
  }

  /** `order` with `id` moved to sit immediately before `anchorId`, or at the end if absent. */
  private insertAdjacent(order: string[], id: string, anchorId: string): string[] {
    const result = order.filter((x) => x !== id);
    const idx = result.indexOf(anchorId);
    result.splice(idx === -1 ? result.length : idx, 0, id);
    return result;
  }

  /**
   * Writes a space's top-level order and every group's member order in one
   * save, always freezing groups (see `freezeOtherGroupOrders`) so an
   * untouched group's raw order can't resurface later. Leaves
   * `threadSortMode` untouched — only `threadOrder`'s presence makes a space
   * explicit (see `hasExplicitOrder`).
   */
  private async saveThreadOrder(
    projectId: string,
    topLevelOrder?: string[],
    updatedGroups?: ThreadGroup[]
  ): Promise<void> {
    const order = topLevelOrder ?? this.currentTopLevelOrder(projectId);
    const groups =
      updatedGroups ?? this.freezeOtherGroupOrders(projectId, this.getGroups(projectId), new Set());
    // Group membership is the hub's (the caller sends any membership
    // change through the API); only this user's order is saved here.
    if (updatedGroups) this.setProjectGroups(projectId, updatedGroups);
    await this.saveProjectThreadOrder(projectId, this.expandGroupMembers(order, groups));
  }

  private handleThreadDragStart(e: DragEvent, threadId: string): void {
    if (!this.canReorderThreads()) return;
    this.draggingThreadId = threadId;
    if (e.dataTransfer) {
      e.dataTransfer.effectAllowed = 'move';
      e.dataTransfer.setData('text/plain', threadId);
    }
  }

  private handleThreadDragOver(e: DragEvent, threadId: string): void {
    if (!this.draggingThreadId) return;
    e.preventDefault();
    if (e.dataTransfer) e.dataTransfer.dropEffect = 'move';
    if (this.dragOverThreadId !== threadId) this.dragOverThreadId = threadId;
    // Clear group highlight when over a thread
    this.dragOverGroupId = null;
  }

  private async handleThreadDrop(
    e: DragEvent,
    targetThreadId: string,
    projectId: string
  ): Promise<void> {
    e.preventDefault();
    const sourceId = this.draggingThreadId;
    this.draggingThreadId = null;
    this.dragOverThreadId = null;
    this.dragOverGroupId = null;
    if (!sourceId || sourceId === targetThreadId) return;
    if (this._prefsStale && !(await this.freshPrefsForOrder())) {
      return;
    }

    const groups = this.projectGroups.get(projectId);
    const targetGroup = groups?.find((g) => g.threadIds.includes(targetThreadId));
    const sourceGroup = groups?.find((g) => g.threadIds.includes(sourceId));

    if (groups && (targetGroup || sourceGroup) && targetGroup !== sourceGroup) {
      // Crossing a group boundary: into a group, out of one onto an
      // ungrouped thread, or between two groups. Insertion uses each
      // group's *displayed* order, not the raw `threadIds`, so the thread
      // lands where it was dropped rather than wherever raw-index math
      // happens to put it.
      const touched = new Set(
        [sourceGroup?.id, targetGroup?.id].filter((id): id is string => id !== undefined)
      );
      const updatedGroups = this.freezeOtherGroupOrders(projectId, groups, touched).map((g) => {
        if (g.id === sourceGroup?.id && g.id !== targetGroup?.id) {
          // Rebuild the source group from its displayed order too, same as the target branch below.
          const displayed = this.currentGroupThreadOrder(projectId, g.id);
          return { ...g, threadIds: displayed.filter((id) => id !== sourceId) };
        }
        if (g.id === targetGroup?.id) {
          const displayed = this.currentGroupThreadOrder(projectId, g.id);
          return { ...g, threadIds: this.insertAdjacent(displayed, sourceId, targetThreadId) };
        }
        return g;
      });
      // The membership change goes to the hub, and the drop shows at once
      // (`updatedGroups`, optimistically). The drop position is this user's
      // order: it is saved only once the hub has accepted the change, so a
      // refused move leaves the order as it was. It is saved as a move (just
      // before the target row) applied to the order as it is then, not as a
      // snapshot from the drop, so a reorder made during the round trip is
      // kept (see `saveDropPosition`).
      const accepted = targetGroup
        ? await this.addThreadToProjectGroup(
            sourceId,
            targetGroup.id,
            projectId,
            false,
            updatedGroups
          )
        : await this.removeThreadFromProjectGroup(
            sourceId,
            sourceGroup!.id,
            projectId,
            updatedGroups
          );
      if (accepted) await this.saveDropPosition(projectId, sourceId, targetThreadId);
      return;
    }

    if (targetGroup) {
      // Same group — reorder within its displayed order.
      const frozen = this.freezeOtherGroupOrders(projectId, groups!, new Set([targetGroup.id]));
      const updatedGroups = frozen.map((g) => {
        if (g.id !== targetGroup.id) return g;
        const displayed = this.currentGroupThreadOrder(projectId, g.id);
        return { ...g, threadIds: this.insertAdjacent(displayed, sourceId, targetThreadId) };
      });
      await this.saveThreadOrder(projectId, undefined, updatedGroups);
      return;
    }

    // Top-level reorder: neither thread is in a group.
    const order = this.insertAdjacent(
      this.currentTopLevelOrder(projectId).filter((id) => id !== sourceId),
      sourceId,
      targetThreadId
    );
    await this.saveThreadOrder(projectId, order);
  }

  private handleThreadDragEnd(): void {
    this.draggingThreadId = null;
    this.dragOverThreadId = null;
    this.dragOverGroupId = null;
  }

  /** Move a thread one slot up or down in its space. */
  private async moveThread(threadId: string, projectId: string, delta: -1 | 1): Promise<void> {
    if (!this.canReorderThreads()) return;
    if (this._prefsStale && !(await this.freshPrefsForOrder())) {
      return;
    }

    const groups = this.getGroups(projectId);
    const containingGroup = groups.find((g) => g.threadIds.includes(threadId));

    if (containingGroup) {
      // Reorder within the group's currently-displayed order (see
      // currentGroupThreadOrder) and save it as this space's explicit
      // snapshot; otherwise the very next render would re-sort the group and
      // silently undo the move.
      const ids = this.currentGroupThreadOrder(projectId, containingGroup.id);
      const idx = ids.indexOf(threadId);
      const swapIdx = idx + delta;
      if (idx < 0 || swapIdx < 0 || swapIdx >= ids.length) return;
      [ids[idx], ids[swapIdx]] = [ids[swapIdx], ids[idx]];

      const frozen = this.freezeOtherGroupOrders(projectId, groups, new Set([containingGroup.id]));
      const updatedGroups = frozen.map((g) =>
        g.id === containingGroup.id ? { ...g, threadIds: ids } : g
      );
      // Snapshot the unchanged top-level order alongside the frozen groups so both are pinned.
      await this.saveThreadOrder(projectId, this.currentTopLevelOrder(projectId), updatedGroups);
    } else {
      // Reorder among top-level items (ungrouped threads, and groups as
      // single units) in their currently-displayed order.
      const order = [...this.currentTopLevelOrder(projectId)];
      const idx = order.indexOf(threadId);
      const swapIdx = idx + delta;
      if (idx < 0 || swapIdx < 0 || swapIdx >= order.length) return;
      [order[idx], order[swapIdx]] = [order[swapIdx], order[idx]];

      await this.saveThreadOrder(projectId, order);
    }
  }

  private isThreadAtEdge(threadId: string, projectId: string, edge: 'first' | 'last'): boolean {
    if (!this.canReorderThreads()) return true;

    const groups = this.getGroups(projectId);
    const containingGroup = groups.find((g) => g.threadIds.includes(threadId));

    if (containingGroup) {
      // Check edges within the group's currently-displayed order.
      const ids = this.currentGroupThreadOrder(projectId, containingGroup.id);
      return edge === 'first' ? ids[0] === threadId : ids[ids.length - 1] === threadId;
    }

    // Check edges among top-level items (ungrouped threads, groups as units).
    const order = this.currentTopLevelOrder(projectId);
    if (order.length === 0) return true;
    const index = order.indexOf(threadId);
    if (index === -1) return true;
    return edge === 'first' ? index === 0 : index === order.length - 1;
  }

  // ---------------------------------------------------------------------------
  // Thread groups
  // ---------------------------------------------------------------------------

  /** Get a space's project groups, defaulting to an empty array. */
  private getGroups(projectId: string): ThreadGroup[] {
    return this.projectGroups.get(projectId) ?? [];
  }

  /** Every group the rail shows, across spaces (see `getGroups`). */
  private allGroups(): ThreadGroup[] {
    return [...this.projectGroups.values()].flat();
  }

  private toggleGroupCollapse(groupId: string): void {
    if (groupId === this.autoExpandedGroupId) {
      // This group is only *visually* expanded via the deep-link override —
      // the user's real preference (in collapsedGroups) already has it
      // collapsed. A click here means "collapse", and clearing the override
      // is the entire action; there's nothing new to save.
      this.autoExpandedGroupId = null;
      return;
    }
    const next = new Set(this.collapsedGroups);
    if (next.has(groupId)) {
      next.delete(groupId);
    } else {
      next.add(groupId);
    }
    this.collapsedGroups = next;
    saveCollapsedGroupIds(this.currentUserId, next);
  }

  /**
   * Drop stored collapse entries for groups that no longer exist (deleted,
   * or belonging to a space the user lost access to).
   *
   * The caller (`loadData`) only invokes this after both `loadSpaces` and
   * `loadPrefs` have succeeded in the same pass, and it waits until every
   * space's project groups have loaded (see below): an unloaded list would
   * make every stored ID look stale and wipe it permanently on the very
   * first page load. The `this.spaces.length === 0` check here is an extra
   * guard for the same failure mode, kept as defense in depth.
   */
  private pruneCollapsedGroups(): void {
    if (this.spaces.length === 0 || this.collapsedGroups.size === 0) return;
    const validIds = new Set<string>();
    // Project groups load per space, with its threads: until every space's
    // have loaded, an unloaded space's groups would all look stale. Groups
    // load only for spaces whose threads load: every space under activity
    // sort without per-space activity (background loads), otherwise only
    // the spaces the user has opened. Until then pruning waits and the
    // stored list only grows, up to GROUP_COLLAPSE_STORAGE_LIMIT. Pruning
    // nothing is the safe failure (a collapse ID does not say which space it
    // belongs to).
    if (this.spaces.some((space) => !this.projectGroups.has(space.projectId))) return;
    for (const space of this.spaces) {
      for (const group of this.getGroups(space.projectId)) {
        validIds.add(group.id);
      }
    }
    const next = new Set([...this.collapsedGroups].filter((id) => validIds.has(id)));
    if (next.size === this.collapsedGroups.size) return;
    this.collapsedGroups = next;
    saveCollapsedGroupIds(this.currentUserId, next);
  }

  /** Create a new thread group and optionally move a thread into it. */
  private async createGroup(projectId: string, name: string, threadId?: string): Promise<void> {
    return this.createProjectGroup(projectId, name, threadId);
  }

  /** Move a thread into an existing group. */
  private async moveThreadToGroup(
    threadId: string,
    groupId: string,
    projectId: string
  ): Promise<void> {
    await this.addThreadToProjectGroup(threadId, groupId, projectId);
  }

  /** Remove a thread from its group (move to ungrouped). */
  private async removeThreadFromGroup(threadId: string, projectId: string): Promise<void> {
    const group = this.getGroups(projectId).find((g) => g.threadIds.includes(threadId));
    if (group) await this.removeThreadFromProjectGroup(threadId, group.id, projectId);
  }

  /** Rename a thread group. */
  private async renameGroup(groupId: string, name: string, projectId: string): Promise<void> {
    return this.renameProjectGroup(groupId, name, projectId);
  }

  /** Delete a thread group, moving its threads to ungrouped. */
  private async deleteGroup(groupId: string, projectId: string): Promise<void> {
    return this.deleteProjectGroup(groupId, projectId);
  }

  // ---------------------------------------------------------------------------
  // Project thread groups (design section 5)
  // ---------------------------------------------------------------------------

  /** Replace a space's project groups. */
  private setProjectGroups(projectId: string, groups: ThreadGroup[]): void {
    this.projectGroups = new Map(this.projectGroups).set(projectId, groups);
  }

  /**
   * Start a group edit for a space. The returned function ends it. See
   * `_groupsMutationSeq` for why both ends bump the sequence.
   */
  private beginGroupMutation(projectId: string): () => void {
    const bump = (delta: number): void => {
      this._groupsMutationSeq.set(projectId, (this._groupsMutationSeq.get(projectId) ?? 0) + 1);
      const inFlight = (this._groupsMutationsInFlight.get(projectId) ?? 0) + delta;
      if (inFlight > 0) this._groupsMutationsInFlight.set(projectId, inFlight);
      else this._groupsMutationsInFlight.delete(projectId);
    };
    bump(1);
    let ended = false;
    return () => {
      if (ended) return;
      ended = true;
      bump(-1);
      // The last edit in the space has its answer: an owed reconcile can
      // read now. The read starts after the last bump, so it is accepted
      // unless yet another edit begins first, and that edit's end reads
      // again (the space stays owed until a list is accepted).
      if (!this._groupsMutationsInFlight.has(projectId) && this._groupsReconcile.has(projectId)) {
        void this.loadProjectGroups(projectId);
      }
    };
  }

  /**
   * Fetch a space's project groups. Never rejects: a failure or an abort
   * answers `ok: false`. `seq` is the space's mutation sequence when the
   * request started (see `commitProjectGroups`).
   */
  private async fetchProjectGroups(
    projectId: string,
    signal: AbortSignal
  ): Promise<{ ok: boolean; seq: number; groups: ProjectThreadGroup[] }> {
    const seq = this._groupsMutationSeq.get(projectId) ?? 0;
    try {
      const res = await apiFetch(
        `/api/v1/thread-groups?projectId=${encodeURIComponent(projectId)}`,
        {
          signal,
        }
      );
      if (!res.ok) return { ok: false, seq, groups: [] };
      const data = (await res.json()) as { threadGroups?: unknown };
      const list = Array.isArray(data?.threadGroups) ? (data.threadGroups as unknown[]) : [];
      const groups = list
        .map(parseProjectThreadGroup)
        .filter((g): g is ProjectThreadGroup => g !== null);
      return { ok: true, seq, groups };
    } catch {
      return { ok: false, seq, groups: [] };
    }
  }

  /**
   * Store a fetched groups list for a space. A failure keeps what the rail
   * had and waits for the next reload to try again. A list whose request
   * started before a group edit began or ended, or while one is still
   * awaiting the hub, is dropped: it may predate the edit, and the edit's
   * own answer (or the refetch after a failed one) brings the state.
   */
  private commitProjectGroups(
    projectId: string,
    result: { ok: boolean; seq: number; groups: ProjectThreadGroup[] }
  ): void {
    if (!result.ok) {
      this._groupsFailedEpoch.set(projectId, this._threadsEpoch);
      return;
    }
    this._groupsFailedEpoch.delete(projectId);
    if ((this._groupsMutationSeq.get(projectId) ?? 0) !== result.seq) return;
    if (this._groupsMutationsInFlight.has(projectId)) return;
    // Accepted: the hub's current state replaces any optimistic state.
    this._groupsReconcile.delete(projectId);
    for (const pg of result.groups) {
      for (const [threadId, conversationId] of pg.conversationIds) {
        this._groupConversationIds.set(threadId, conversationId);
      }
    }
    this.setProjectGroups(
      projectId,
      result.groups.map((pg) => pg.group)
    );
    this.clearStaleAutoExpand();
    if (this.selectedKey) this.maybeAutoExpandGroupForSelectedKey();
  }

  /**
   * Load a space's project groups on their own: for a space whose threads
   * loaded without them (the flag was turned on after, or the groups
   * request failed), and to reconcile after a failed group edit.
   */
  private async loadProjectGroups(projectId: string): Promise<void> {
    this._groupsAborts.get(projectId)?.abort();
    const controller = new AbortController();
    this._groupsAborts.set(projectId, controller);
    this._groupsLoading.add(projectId);
    const result = await this.fetchProjectGroups(projectId, controller.signal);
    if (this._groupsAborts.get(projectId) !== controller) return;
    this._groupsAborts.delete(projectId);
    this._groupsLoading.delete(projectId);
    if (controller.signal.aborted) return;
    this.commitProjectGroups(projectId, result);
  }

  /**
   * Start a groups-only load for each loaded space that has no groups yet
   * (see `loadProjectGroups`). Called from `syncThreadLoads`.
   */
  private syncProjectGroupLoads(): void {
    for (const id of this.threadsBySpace.keys()) {
      if (!this._knownSpaceIds.has(id) || this.projectGroups.has(id)) continue;
      if (this._groupsLoading.has(id) || this.loadingThreads.has(id)) continue;
      if (this._groupsFailedEpoch.get(id) === this._threadsEpoch) continue;
      void this.loadProjectGroups(id);
    }
  }

  /**
   * Insert or replace one project group in a loaded space, from an API
   * answer or an event. A thread is in at most one project group (design
   * section 7b), so the group's threads leave every other group.
   */
  private upsertProjectGroup(projectId: string, pg: ProjectThreadGroup): void {
    const current = this.projectGroups.get(projectId);
    if (!current) return;
    for (const [threadId, conversationId] of pg.conversationIds) {
      this._groupConversationIds.set(threadId, conversationId);
    }
    const members = new Set(pg.group.threadIds);
    let found = false;
    const next = current.map((g) => {
      if (g.id === pg.group.id) {
        found = true;
        return pg.group;
      }
      return g.threadIds.some((id) => members.has(id))
        ? { ...g, threadIds: g.threadIds.filter((id) => !members.has(id)) }
        : g;
    });
    if (!found) next.push(pg.group);
    this.setProjectGroups(projectId, next);
  }

  /** Remove one project group from a loaded space. */
  private removeProjectGroupLocally(projectId: string, groupId: string): void {
    const current = this.projectGroups.get(projectId);
    if (!current || !current.some((g) => g.id === groupId)) return;
    this.setProjectGroups(
      projectId,
      current.filter((g) => g.id !== groupId)
    );
  }

  /**
   * Apply a `chat.thread_group` SSE event (`{action, group}`, published on
   * `project.<projectId>.chat.thread_group`): a group created, renamed,
   * re-filed or deleted by anyone — another user, an agent, the migration
   * or this user in another tab — shows without a reload. A space whose
   * groups have not loaded yet is left alone; its first load reads them.
   */
  applyThreadGroupEvent(projectId: string, action: string, group: unknown): void {
    const pg = parseProjectThreadGroup(group);
    if (!pg) return;
    if (pg.projectId && projectId && pg.projectId !== projectId) return;
    const space = projectId || pg.projectId;
    if (!space) return;
    if (action !== 'created' && action !== 'updated' && action !== 'deleted') return;
    const live = action !== 'deleted' && !this._deletedProjectGroupIds.has(pg.group.id);
    // Every preferences save sends the whole `threadOrder`, all spaces
    // included, so this is decided for any space, loaded or not: a group
    // the space's stored order does not record may have just been written
    // into it (the migration, design 5a rule 6, for a new or a reused
    // group). See `_prefsStale`.
    if (
      live &&
      this.hasExplicitOrder(space) &&
      !this.prefs.threadOrder?.[space]?.includes(pg.group.id)
    ) {
      this.markPrefsStale();
    }
    if (!this.projectGroups.has(space)) return;
    if (action === 'deleted') {
      this._deletedProjectGroupIds.add(pg.group.id);
      this.removeProjectGroupLocally(space, pg.group.id);
    } else if (live) {
      this.upsertProjectGroup(space, pg);
    } else {
      return;
    }
    this.clearStaleAutoExpand();
  }

  /**
   * Send a group edit to the hub. On an error answer (or none) it says so
   * and reloads the space's groups, which undoes the optimistic change;
   * on success it returns the response.
   */
  private async groupRequest(
    projectId: string,
    path: string,
    init: RequestInit,
    messages: GroupErrorMessages
  ): Promise<Response | null> {
    const end = this.beginGroupMutation(projectId);
    try {
      const res = await apiFetch(path, init);
      if (res.ok) return res;
      // Owe the rollback before ending the edit, so the end below (or the
      // end of the last other edit in flight) starts it.
      this._groupsReconcile.add(projectId);
      showToast(await groupErrorMessage(res, { 403: GROUP_EDIT_403, ...messages }), 'warning');
    } catch {
      this._groupsReconcile.add(projectId);
      showToast(messages.fallback, 'warning');
    } finally {
      end();
    }
    return null;
  }

  /** Read a group from a successful API answer into the space, or reload the space's groups. */
  private async applyGroupResponse(projectId: string, res: Response): Promise<void> {
    const pg = await readGroupResponse(res);
    if (pg) this.upsertProjectGroup(projectId, pg);
    else void this.loadProjectGroups(projectId);
  }

  /**
   * A space's top-level order (thread and group IDs) with each group's
   * member IDs written right after the group's own ID, in the group's
   * order. This is how a user's in-group order is kept per user (design
   * section 5): the hub stores membership only.
   */
  private expandGroupMembers(topLevelOrder: string[], groups: ThreadGroup[]): string[] {
    const byId = new Map(groups.map((g) => [g.id, g]));
    const seen = new Set<string>();
    const out: string[] = [];
    const push = (id: string): void => {
      if (seen.has(id)) return;
      seen.add(id);
      out.push(id);
    };
    for (const id of topLevelOrder) {
      push(id);
      for (const member of byId.get(id)?.threadIds ?? []) push(member);
    }
    return out;
  }

  /**
   * `order` with the space's hidden personal group IDs put back where they
   * were. The migration writes each project group's ID right after the
   * personal group ID it replaced (design section 5a, rule 6); keeping the
   * personal IDs keeps that anchor for a user the migration has not reached
   * yet. Each one goes before the entry that followed it in the stored
   * order, or last if none of those is left.
   */
  private withHiddenPersonalIds(projectId: string, order: string[]): string[] {
    const stored = this.prefs.threadOrder?.[projectId] ?? [];
    const personal = new Set((this.prefs.threadGroups?.[projectId] ?? []).map((g) => g.id));
    if (personal.size === 0) return order;
    const next = [...order];
    for (let i = 0; i < stored.length; i++) {
      const id = stored[i];
      if (!personal.has(id) || next.includes(id)) continue;
      let at = next.length;
      for (let j = i + 1; j < stored.length; j++) {
        const k = next.indexOf(stored[j]);
        if (k !== -1) {
          at = k;
          break;
        }
      }
      next.splice(at, 0, id);
    }
    return next;
  }

  /** See `_prefsStale`. */
  private markPrefsStale(): void {
    this._prefsStale = true;
    this._prefsStaleGen++;
    if (this._prefsRefreshTimer) clearTimeout(this._prefsRefreshTimer);
    this._prefsRefreshTimer = setTimeout(() => {
      this._prefsRefreshTimer = null;
      if (this.isConnected && this._prefsStale) void this.loadPrefs();
    }, this._prefsRefreshDelayMs);
  }

  /**
   * Read the preferences again before an order change is computed if they
   * may be stale (see `_prefsStale`). Resolves to false, after a toast, if
   * they are stale and cannot be read: the caller must then not save (fail
   * closed).
   */
  private async freshPrefsForOrder(): Promise<boolean> {
    if (!this._prefsStale) return true;
    if (await this.loadPrefs()) return true;
    showToast(SAVE_ORDER_FAILED, 'warning');
    return false;
  }

  /**
   * Record a row drop accepted by the hub: `sourceId` just before
   * `targetId`, in the space's order as it is now (preferences read again
   * first if stale). Without an explicit order, the order on screen (with
   * each group's members, see `expandGroupMembers`) becomes the snapshot,
   * as for any drag.
   */
  private async saveDropPosition(
    projectId: string,
    sourceId: string,
    targetId: string
  ): Promise<void> {
    if (!(await this.freshPrefsForOrder())) return;
    const base = this.hasExplicitOrder(projectId)
      ? [...(this.prefs.threadOrder?.[projectId] ?? [])]
      : this.expandGroupMembers(
          this.currentTopLevelOrder(projectId),
          this.freezeOtherGroupOrders(projectId, this.getGroups(projectId), new Set())
        );
    await this.saveProjectThreadOrder(projectId, this.insertAdjacent(base, sourceId, targetId));
  }

  /** Save a space's `threadOrder` (see `withHiddenPersonalIds`). */
  private async saveProjectThreadOrder(projectId: string, order: string[]): Promise<void> {
    // The other spaces' orders are spread from `this.prefs`: read them
    // first if they may be stale, for any caller (see `_prefsStale`).
    if (!(await this.freshPrefsForOrder())) return;
    await this.savePrefs({
      threadOrder: {
        ...(this.prefs.threadOrder ?? {}),
        [projectId]: this.withHiddenPersonalIds(projectId, order),
      },
    });
  }

  /**
   * Create a project group, then file `threadId` into it. The group shows
   * once the hub has given it an ID. The group limit and name rules are
   * the hub's; a duplicate name (409), a rejected name (400, the hub's
   * message) or a full space (422) is reported.
   */
  private async createProjectGroup(
    projectId: string,
    name: string,
    threadId?: string
  ): Promise<void> {
    const res = await this.groupRequest(
      projectId,
      '/api/v1/thread-groups',
      {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ projectId, name }),
      },
      {
        fallback: 'Couldn’t create the group',
        hub400: true,
        404: 'Couldn’t create the group: this hub doesn’t serve thread groups',
        409: 'A group with that name already exists in this space',
        422: 'This space has reached its group limit',
      }
    );
    if (!res) return;
    const pg = await readGroupResponse(res);
    if (!pg) {
      void this.loadProjectGroups(projectId);
      return;
    }
    const groupId = pg.group.id;
    this.upsertProjectGroup(projectId, pg);
    // File the thread first: its place in the order depends on the hub
    // accepting it (the order below places it, hence no `recordOrder`).
    const filed = threadId
      ? await this.addThreadToProjectGroup(threadId, groupId, projectId, false)
      : false;
    // Only touch threadOrder for a space that already has its own snapshot
    // (see `hasExplicitOrder`).
    if (!this.hasExplicitOrder(projectId)) return;
    if (!(await this.freshPrefsForOrder())) return;
    const order = [...(this.prefs.threadOrder?.[projectId] ?? [])].filter((id) => id !== groupId);
    const idx = filed && threadId ? order.indexOf(threadId) : -1;
    if (idx !== -1) {
      // The group takes the thread's place, and the thread leads it.
      order.splice(idx, 1, groupId, threadId!);
    } else {
      order.push(groupId);
    }
    await this.saveProjectThreadOrder(projectId, order);
  }

  /**
   * File a thread into a project group; the hub moves it out of any other
   * group. In a space with its own order the thread joins the end of the
   * group: unless the caller records the order itself (`recordOrder` false,
   * a row drop), its ID moves to just after the group's last member in
   * `threadOrder`, once the hub has accepted the change. `optimistic`
   * replaces the default local change (append).
   * Resolves to whether the hub accepted it (or it was already done).
   */
  private async addThreadToProjectGroup(
    threadId: string,
    groupId: string,
    projectId: string,
    recordOrder = true,
    optimistic?: ThreadGroup[]
  ): Promise<boolean> {
    const groups = this.projectGroups.get(projectId) ?? [];
    const target = groups.find((g) => g.id === groupId);
    if (!target) return false;
    if (target.threadIds.includes(threadId)) return true;
    this.setProjectGroups(
      projectId,
      optimistic ??
        (this.projectGroups.get(projectId) ?? []).map((g) => {
          const filtered = g.threadIds.filter((id) => id !== threadId);
          return g.id === groupId
            ? { ...g, threadIds: [...filtered, threadId] }
            : { ...g, threadIds: filtered };
        })
    );
    const res = await this.groupRequest(
      projectId,
      `/api/v1/thread-groups/${encodeURIComponent(groupId)}/threads`,
      {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ threadId }),
      },
      {
        fallback: 'Couldn’t move the thread to the group',
        404: GROUP_EDIT_404,
        422: 'This group has reached its thread limit',
      }
    );
    if (!res) return false;
    await this.applyGroupResponse(projectId, res);
    if (recordOrder && this.hasExplicitOrder(projectId)) {
      if (!(await this.freshPrefsForOrder())) return true;
      // The group's members as they are now, after the round trip.
      const members = this.currentGroupThreadOrder(projectId, groupId).filter(
        (id) => id !== threadId
      );
      const order = (this.prefs.threadOrder?.[projectId] ?? []).filter((id) => id !== threadId);
      let at = -1;
      for (const id of [groupId, ...members]) {
        const k = order.indexOf(id);
        if (k > at) at = k;
      }
      order.splice(at === -1 ? order.length : at + 1, 0, threadId);
      await this.saveProjectThreadOrder(projectId, order);
    }
    return true;
  }

  /**
   * Reload a space's groups to undo an optimistic change the hub never
   * saw; deferred while an edit in the space awaits its answer (see
   * `_groupsReconcile`).
   */
  private reconcileProjectGroups(projectId: string): void {
    if (this._groupsMutationsInFlight.has(projectId)) {
      this._groupsReconcile.add(projectId);
    } else {
      void this.loadProjectGroups(projectId);
    }
  }

  /**
   * Take a thread out of a project group (it becomes ungrouped).
   * `optimistic` replaces the default local change. Resolves to whether
   * the hub accepted it (or it was already done).
   */
  private async removeThreadFromProjectGroup(
    threadId: string,
    groupId: string,
    projectId: string,
    optimistic?: ThreadGroup[]
  ): Promise<boolean> {
    let conversationId = this._groupConversationIds.get(threadId);
    let lookedUp = false;
    if (!conversationId) {
      // Filed a moment ago and the hub's answer is not in yet: read the
      // groups for its conversation ID.
      await this.loadProjectGroups(projectId);
      lookedUp = true;
      conversationId = this._groupConversationIds.get(threadId);
      if (!conversationId) {
        // Still unknown: nothing was sent, and nothing was shown yet. Say
        // so; the reconcile is a no-op unless something else changed.
        showToast('Couldn’t remove the thread from the group', 'warning');
        this.reconcileProjectGroups(projectId);
        return false;
      }
    }
    const groups = this.projectGroups.get(projectId) ?? [];
    const group = groups.find((g) => g.id === groupId);
    if (!group || !group.threadIds.includes(threadId)) return true;
    // After a lookup the groups were just read: `optimistic` predates that
    // read, so the default change is applied to the fresh state instead.
    this.setProjectGroups(
      projectId,
      (lookedUp ? undefined : optimistic) ??
        groups.map((g) =>
          g.id === groupId ? { ...g, threadIds: g.threadIds.filter((id) => id !== threadId) } : g
        )
    );
    const res = await this.groupRequest(
      projectId,
      `/api/v1/thread-groups/${encodeURIComponent(groupId)}/threads/${encodeURIComponent(conversationId)}`,
      { method: 'DELETE' },
      { fallback: 'Couldn’t remove the thread from the group', 404: GROUP_EDIT_404 }
    );
    return res !== null;
  }

  /** Rename a project group; a duplicate (409) or rejected (400) name is reported and undone. */
  private async renameProjectGroup(
    groupId: string,
    name: string,
    projectId: string
  ): Promise<void> {
    const groups = this.projectGroups.get(projectId) ?? [];
    if (!groups.some((g) => g.id === groupId)) return;
    this.setProjectGroups(
      projectId,
      groups.map((g) => (g.id === groupId ? { ...g, name } : g))
    );
    const res = await this.groupRequest(
      projectId,
      `/api/v1/thread-groups/${encodeURIComponent(groupId)}`,
      {
        method: 'PATCH',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ name }),
      },
      {
        fallback: 'Couldn’t rename the group',
        hub400: true,
        404: GROUP_EDIT_404,
        409: 'A group with that name already exists in this space',
      }
    );
    if (res) await this.applyGroupResponse(projectId, res);
  }

  /**
   * Delete a project group; its threads become ungrouped and are kept. In
   * a space with its own order, the threads take the group's place. The
   * order is saved only once the hub has deleted the group, so a refused
   * delete leaves the group where it was.
   */
  private async deleteProjectGroup(groupId: string, projectId: string): Promise<void> {
    const deleted = (this.projectGroups.get(projectId) ?? []).find((g) => g.id === groupId);
    if (!deleted) return;
    this._deletedProjectGroupIds.add(groupId);
    this.removeProjectGroupLocally(projectId, groupId);
    const res = await this.groupRequest(
      projectId,
      `/api/v1/thread-groups/${encodeURIComponent(groupId)}`,
      { method: 'DELETE' },
      { fallback: 'Couldn’t delete the group', 404: GROUP_EDIT_404 }
    );
    if (!res) {
      this._deletedProjectGroupIds.delete(groupId);
      return;
    }
    if (!this.hasExplicitOrder(projectId)) return;
    if (!(await this.freshPrefsForOrder())) return;
    const order = [...(this.prefs.threadOrder?.[projectId] ?? [])];
    const idx = order.indexOf(groupId);
    if (idx === -1) return;
    const existing = new Set(order);
    existing.delete(groupId);
    order.splice(idx, 1, ...deleted.threadIds.filter((id) => !existing.has(id)));
    await this.saveProjectThreadOrder(projectId, order);
  }

  /** Handle dropping a thread onto a group header. */
  private handleGroupDragOver(e: DragEvent, groupId: string): void {
    if (!this.draggingThreadId) return;
    e.preventDefault();
    if (e.dataTransfer) e.dataTransfer.dropEffect = 'move';
    this.dragOverGroupId = groupId;
    this.dragOverThreadId = null;
  }

  private async handleGroupDrop(e: DragEvent, groupId: string, projectId: string): Promise<void> {
    e.preventDefault();
    const threadId = this.draggingThreadId;
    this.draggingThreadId = null;
    this.dragOverThreadId = null;
    this.dragOverGroupId = null;
    if (!threadId) return;

    if (groupId === '__ungrouped__') {
      await this.removeThreadFromGroup(threadId, projectId);
    } else {
      await this.moveThreadToGroup(threadId, groupId, projectId);
    }
  }

  /** Start inline input for creating/renaming a group. */
  private startGroupNameInput(
    projectId: string,
    opts: { threadId?: string; renamingGroupId?: string; initialValue?: string }
  ): void {
    this.contextMenuTarget = null;
    const input: {
      projectId: string;
      threadId?: string;
      renamingGroupId?: string;
      value: string;
    } = {
      projectId,
      value: opts.initialValue ?? '',
    };
    if (opts.threadId !== undefined) input.threadId = opts.threadId;
    if (opts.renamingGroupId !== undefined) input.renamingGroupId = opts.renamingGroupId;
    this.groupNameInput = input;
  }

  private async submitGroupNameInput(): Promise<void> {
    const input = this.groupNameInput;
    if (!input || !input.value.trim()) {
      this.groupNameInput = null;
      return;
    }
    // Clear immediately to prevent double-submission (Enter + blur race).
    this.groupNameInput = null;
    if (input.renamingGroupId) {
      await this.renameGroup(input.renamingGroupId, input.value.trim(), input.projectId);
    } else {
      await this.createGroup(input.projectId, input.value.trim(), input.threadId);
    }
  }

  private getSpaceLastActivity(projectId: string): number {
    const threads = this.threadsBySpace.get(projectId) || [];
    // The server's per-space figure covers threads not loaded yet; a loaded
    // list can be newer (a local change since the spaces load), so take
    // the later of the two.
    const reported = this.spaces.find((s) => s.projectId === projectId)?.lastActivityAt;
    let maxTime = reported ? new Date(reported).getTime() || 0 : 0;
    for (const t of threads) {
      if (t.lastActivityAt) {
        const time = new Date(t.lastActivityAt).getTime();
        if (time > maxTime) maxTime = time;
      }
    }
    return maxTime;
  }

  /**
   * Compare two threads under the alpha or activity sort mode, via the
   * `compareByName`/`compareByActivity` primitives every alpha/activity sort
   * call site shares, so "Alphabetical"/"Recent" collate identically
   * everywhere.
   */
  private compareThreadsForSort(
    a: ChatSpaceThread,
    b: ChatSpaceThread,
    mode: 'alpha' | 'activity'
  ): number {
    if (mode === 'alpha') {
      return this.compareByName(a.name, b.name, a.id, b.id);
    }
    const aTime = a.lastActivityAt ? new Date(a.lastActivityAt).getTime() : 0;
    const bTime = b.lastActivityAt ? new Date(b.lastActivityAt).getTime() : 0;
    return this.compareByActivity(aTime, bTime, a.id, b.id);
  }

  private getSortedThreads(projectId: string): ChatSpaceThread[] {
    const threads = [...(this.threadsBySpace.get(projectId) || [])];

    // With an explicit snapshot, the user's order takes control. #general is
    // always first regardless.
    if (this.hasExplicitOrder(projectId)) {
      const order = this.prefs.threadOrder?.[projectId] ?? [];
      const general = threads.filter((t) => t.isGeneral);
      const rest = threads.filter((t) => !t.isGeneral);
      rest.sort(this.compareByExplicitOrder(order));
      return [...general, ...rest];
    }

    // Separate #general, pinned, and regular.
    const general = threads.filter((t) => t.isGeneral);
    const pinned = threads.filter((t) => !t.isGeneral && t.pinned);
    const regular = threads.filter((t) => !t.isGeneral && !t.pinned);

    const mode = this.prefs.threadSortMode;
    const sortFn = (a: ChatSpaceThread, b: ChatSpaceThread) =>
      this.compareThreadsForSort(a, b, mode);

    pinned.sort(sortFn);
    regular.sort(sortFn);

    return [...general, ...pinned, ...regular];
  }

  // ---------------------------------------------------------------------------
  // Actions
  // ---------------------------------------------------------------------------

  /** Clicking empty area of the rail body resets to global view. */
  private handleRailBodyClick(e: MouseEvent): void {
    // Only fire when the click target is the rail-body itself (empty space)
    const target = e.target as HTMLElement;
    if (target === e.currentTarget) {
      this.dispatchEvent(new CustomEvent('reset-view', { bubbles: true, composed: true }));
    }
  }

  private handleThreadClick(thread: ChatSpaceThread, projectId: string): void {
    const space = this.spaces.find((s) => s.projectId === projectId);
    const detail: ThreadSelectDetail = {
      conversationKey: thread.id,
      projectId,
      projectSlug: space?.projectSlug || '',
      threadName: thread.name,
      defaultAgent: thread.defaultAgent || '',
    };
    if (thread.conversationId) detail.conversationId = thread.conversationId;
    if (thread.archivedAt) detail.archivedAt = thread.archivedAt;
    this.dispatchEvent(
      new CustomEvent<ThreadSelectDetail>('thread-select', {
        detail,
        bubbles: true,
        composed: true,
      })
    );
  }

  private handleSpaceHeaderClick(space: ChatSpace): void {
    if (this.collapsedSpaces.has(space.projectId)) {
      // Expanding — do nothing special
      const newSet = new Set(this.collapsedSpaces);
      newSet.delete(space.projectId);
      this.collapsedSpaces = newSet;
    } else {
      // Collapsing
      const newSet = new Set(this.collapsedSpaces);
      newSet.add(space.projectId);
      this.collapsedSpaces = newSet;
    }
  }

  /** Are we under the breakpoint where the rail is a screen of its own? */
  private isMobileViewport(): boolean {
    return window.innerWidth <= MOBILE_BREAKPOINT_PX;
  }

  private handleCollapsedSpaceClick(space: ChatSpace): void {
    // On desktop the rail sits beside the conversation, so opening #general
    // costs the user nothing. On mobile selecting a thread slides the rail
    // off-screen, which would hide the thread list the tap was asking to
    // see — there the expansion is all this does.
    this.expandSpace(space.projectId);
    if (this.isMobileViewport()) return;
    void this.openDefaultThread(space.projectId);
  }

  /**
   * Open a space's #general (or first) thread, loading its list first if
   * the space was never expanded. Gives up if the user selected something
   * else or collapsed the space while the list loaded.
   */
  private async openDefaultThread(projectId: string): Promise<void> {
    const keyAtClick = this.selectedKey;
    if (!this.threadsBySpace.has(projectId)) {
      await this.ensureThreads(projectId);
      if (this.selectedKey !== keyAtClick || this.collapsedSpaces.has(projectId)) return;
    }
    const threads = this.threadsBySpace.get(projectId) || [];
    const target = threads.find((t) => t.isGeneral) || threads[0];
    if (target) {
      this.handleThreadClick(target, projectId);
    }
  }

  private handleContextMenu(
    e: MouseEvent,
    thread: ChatSpaceThread,
    projectId: string,
    archived = false
  ): void {
    if (this.longPress.contextMenu(e)) return;
    e.preventDefault();
    e.stopPropagation();
    this.openThreadMenu(thread, projectId, { x: e.clientX, y: e.clientY }, archived);
  }

  /** Open a thread row's menu: the popup at `at`, or the sheet on mobile. */
  private openThreadMenu(
    thread: ChatSpaceThread,
    projectId: string,
    at: LongPressPoint,
    archived = false
  ): void {
    this.groupContextMenuTarget = null;
    this.contextMenuTarget = { type: 'thread', thread, projectId, archived };
    this.contextMenuPos = at;
    this.menuAsSheet = shouldUseMenuSheet();
    if (!this.menuAsSheet) this.menuFocus.opened();
  }

  private handleDMContextMenu(e: MouseEvent, dm: ChatRailDM, archived = false): void {
    if (!conversationLifecycleEnabled()) return;
    if (this.longPress.contextMenu(e)) return;
    e.preventDefault();
    e.stopPropagation();
    this.openDMMenu(dm, { x: e.clientX, y: e.clientY }, archived);
  }

  private openDMMenu(dm: ChatRailDM, at: LongPressPoint, archived = false): void {
    if (!conversationLifecycleEnabled()) return;
    this.groupContextMenuTarget = null;
    this.contextMenuTarget = { type: 'dm', dm, archived };
    this.contextMenuPos = at;
    this.menuAsSheet = shouldUseMenuSheet();
    if (!this.menuAsSheet) this.menuFocus.opened();
  }

  private openDMMenuFromButton(e: MouseEvent, dm: ChatRailDM, archived = false): void {
    e.stopPropagation();
    e.preventDefault();
    const rect = (e.currentTarget as HTMLElement).getBoundingClientRect();
    this.openDMMenu(dm, { x: rect.right, y: rect.bottom }, archived);
  }

  private openThreadMenuFromButton(
    e: MouseEvent,
    thread: ChatSpaceThread,
    projectId: string,
    archived = false
  ): void {
    e.stopPropagation();
    e.preventDefault();
    const rect = (e.currentTarget as HTMLElement).getBoundingClientRect();
    this.openThreadMenu(thread, projectId, { x: rect.right, y: rect.bottom }, archived);
  }

  /** Close whichever row menu is open, popup or sheet. */
  private closeRowMenus(): void {
    this.contextMenuTarget = null;
    this.groupContextMenuTarget = null;
  }

  private async handleMarkRead(thread: ChatSpaceThread, projectId: string): Promise<void> {
    this.contextMenuTarget = null;
    // The server requires the watermark to move to a specific message. Without
    // an ID it rejects the request, and the dot comes back on the next reload.
    if (!thread.lastMessageId) {
      this.markThreadRead(thread.id, projectId);
      return;
    }
    try {
      const res = await apiFetch(
        `/api/v1/chat/conversations/${encodeURIComponent(thread.id)}/read`,
        {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ messageId: thread.lastMessageId }),
        }
      );
      if (!res.ok) return;
      // Update locally through the same helper the no-watermark path above
      // uses. The badge arithmetic lives there and nowhere else: doing it
      // inline here is how "Mark as read" on an already-read thread came to
      // decrement the badge on every click (#1029).
      this.markThreadRead(thread.id, projectId);
    } catch {
      // Non-critical
    }
  }

  /** Lazily rebuilt `threadId -> projectId` index for `this.threadsBySpace`. */
  private _threadProjectIndex = new Map<string, string>();
  private _threadProjectIndexSource: Map<string, ChatSpaceThread[]> | null = null;

  private getThreadProjectIndex(): Map<string, string> {
    if (this._threadProjectIndexSource !== this.threadsBySpace) {
      const index = new Map<string, string>();
      for (const [projectId, threads] of this.threadsBySpace) {
        for (const t of threads) {
          index.set(t.id, projectId);
        }
      }
      this._threadProjectIndex = index;
      this._threadProjectIndexSource = this.threadsBySpace;
    }
    return this._threadProjectIndex;
  }

  /**
   * Look up a loaded thread directly in `projectId` when the caller knows it,
   * or via the `threadId -> projectId` index otherwise.
   */
  private findLoadedThread(
    threadId: string,
    projectId?: string
  ): { projectId: string; thread: ChatSpaceThread } | null {
    const resolvedProjectId = projectId ?? this.getThreadProjectIndex().get(threadId);
    if (!resolvedProjectId) return null;
    const thread = this.threadsBySpace.get(resolvedProjectId)?.find((t) => t.id === threadId);
    return thread ? { projectId: resolvedProjectId, thread } : null;
  }

  /**
   * Clear a thread's unread markers without talking to the server. Called when
   * the thread view itself advanced the watermark — the rail has no other way
   * to learn that happened — and by "Mark as read" once the server has moved
   * the watermark for it.
   *
   * The space badge is a server-side rollup of unread, unmuted threads, so a
   * thread only leaves it if it was in it: an already-read thread and a muted
   * one both take nothing off, or they would eat another thread's unread.
   */
  markThreadRead(threadId: string, projectId?: string): void {
    const found = this.findLoadedThread(threadId, projectId);
    if (found) {
      if (!found.thread.hasUnread && !found.thread.hasUnreadMention) return;
      this.updateThread(found.projectId, threadId, { hasUnread: false, hasUnreadMention: false });
      if (!found.thread.muted && found.thread.hasUnread && this.isUnreadTracked(found.projectId)) {
        this.adjustSpaceUnread(found.projectId, -1);
      }
      return;
    }
    this.refreshRollupForUnloadedThread(threadId, 'read', projectId);
  }

  /**
   * A read-state change for a thread no loaded list holds. Its space's list
   * may simply not have loaded yet (lists load lazily), so the space badge
   * cannot be adjusted locally. While lists are loading, the change waits
   * for the one holding the thread (see `applyPendingReadState`); with none
   * loading, the rollup is refreshed from the server (reloads coalesce).
   * With the target space (or every space) already loaded, the thread is in
   * no space the rail shows and there is nothing to fix.
   */
  private refreshRollupForUnloadedThread(
    threadId: string,
    kind: 'read' | 'unread',
    projectId?: string
  ): void {
    if (projectId !== undefined) {
      if (this.threadsBySpace.has(projectId)) return;
    } else if (this.spaces.every((s) => this.threadsBySpace.has(s.projectId))) {
      return;
    }
    const waitingOnList =
      projectId !== undefined ? this.loadingThreads.has(projectId) : this.loadingThreads.size > 0;
    if (waitingOnList) {
      // The list holding it is probably on its way (the thread just opened);
      // apply the change when it lands instead of reloading the whole rail.
      this._pendingReadState.set(threadId, { kind, at: chatLoadClock() });
      return;
    }
    void this.reload();
  }

  /**
   * Whether the space counts unread: its project is one the user is an
   * explicit member of. A server that predates the flag tracks every space.
   */
  private isUnreadTracked(projectId: string): boolean {
    return this.spaces.find((s) => s.projectId === projectId)?.unreadTracked !== false;
  }

  /** Nudge a space's unread badge, floored at zero. */
  private adjustSpaceUnread(projectId: string, delta: number): void {
    if (delta === 0) return;
    this.spaces = this.spaces.map((s) =>
      s.projectId === projectId
        ? { ...s, unreadCount: Math.max(0, (s.unreadCount || 0) + delta) }
        : s
    );
  }

  /**
   * Mark a thread unread from the context menu. Hidden/disabled by the
   * render guard for an already-unread or empty thread, but this also
   * no-ops defensively for the same reasons handleMarkRead does.
   */
  private async handleMarkUnread(thread: ChatSpaceThread, projectId: string): Promise<void> {
    this.contextMenuTarget = null;
    if (thread.hasUnread || !thread.lastMessageId) return;
    try {
      const res = await apiFetch(
        `/api/v1/chat/conversations/${encodeURIComponent(thread.id)}/unread`,
        { method: 'POST' }
      );
      if (!res.ok) return;
      this.markThreadUnread(thread.id, projectId);
      // Same-tab suppression must not wait on the SSE round trip: if this
      // thread is the one currently open, the page needs to know right now,
      // not once its own echo comes back.
      this.dispatchEvent(
        new CustomEvent('conversation-marked-unread', {
          detail: { conversationKey: thread.id },
          bubbles: true,
          composed: true,
        })
      );
    } catch {
      // Non-critical
    }
  }

  /**
   * Set a thread's unread markers locally without talking to the server —
   * the inverse of markThreadRead. Called once the server confirms
   * "Mark unread" here, and by the chat page when another of this user's
   * tabs reports the same change over the read-state SSE event (see
   * chat.ts's _handleOwnReadStateSSE).
   */
  markThreadUnread(threadId: string, projectId?: string): void {
    const found = this.findLoadedThread(threadId, projectId);
    if (found) {
      if (found.thread.hasUnread) return;
      // Where unread is not tracked the server reports no unread, and the
      // badge leaves the space out: a local dot would disagree with both.
      if (!this.isUnreadTracked(found.projectId)) return;
      this.updateThread(found.projectId, threadId, { hasUnread: true });
      if (!found.thread.muted) this.adjustSpaceUnread(found.projectId, 1);
      return;
    }
    this.refreshRollupForUnloadedThread(threadId, 'unread', projectId);
  }

  /**
   * Apply a mute decision locally, keeping the space badge in step with it.
   * The server's rollup does not count muted threads, so an unread thread
   * leaves the badge when it is muted and rejoins it when it is unmuted —
   * without this the badge only tells the truth again after a reload.
   */
  private setThreadMuted(projectId: string, threadId: string, muted: boolean): void {
    const target = (this.threadsBySpace.get(projectId) || []).find((t) => t.id === threadId);
    if (!target || (target.muted === true) === muted) return;
    this.updateThread(projectId, threadId, { muted });
    if (target.hasUnread && this.isUnreadTracked(projectId)) {
      this.adjustSpaceUnread(projectId, muted ? -1 : 1);
    }
  }

  private async handleMarkSpaceRead(projectId: string): Promise<void> {
    this.contextMenuTarget = null;
    try {
      const res = await apiFetch(`/api/v1/chat/spaces/${encodeURIComponent(projectId)}/read`, {
        method: 'POST',
      });
      // A refused request leaves every watermark where it was, so clearing the
      // dots here would show the space as read until the next reload (#1029).
      if (!res.ok) return;
      // Update all threads in this space locally (if its list is loaded —
      // the badge below is the space's own and always updates).
      this.patchThreads(projectId, (threads) =>
        threads.map((t) => ({ ...t, hasUnread: false, hasUnreadMention: false }))
      );
      this.spaces = this.spaces.map((s) =>
        s.projectId === projectId ? { ...s, unreadCount: 0, hasUnreadMention: false } : s
      );
      chatUnread.scheduleRefresh();
    } catch {
      // Non-critical
    }
  }

  /**
   * Toggle a thread's pinned state. Applied locally first so the rail reorders
   * on the click, and rolled back if the server refuses — a pin the server
   * does not have would silently survive until the next reload otherwise.
   */
  private async handleTogglePin(thread: ChatSpaceThread, projectId: string): Promise<void> {
    this.contextMenuTarget = null;
    const next = !thread.pinned;
    this.updateThread(projectId, thread.id, { pinned: next });
    try {
      const res = await apiFetch(
        `/api/v1/chat/conversations/${encodeURIComponent(thread.id)}/pin`,
        {
          method: 'PUT',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ pinned: next }),
        }
      );
      if (!res.ok) {
        this.updateThread(projectId, thread.id, { pinned: thread.pinned });
        return;
      }
      const data = (await res.json().catch(() => ({}))) as { pinned?: boolean };
      if (typeof data.pinned === 'boolean' && data.pinned !== next) {
        this.updateThread(projectId, thread.id, { pinned: data.pinned });
      }
    } catch {
      this.updateThread(projectId, thread.id, { pinned: thread.pinned });
    }
  }

  /** Toggle a thread's muted state, with the same optimistic-then-reconcile shape as pin. */
  private async handleToggleMute(thread: ChatSpaceThread, projectId: string): Promise<void> {
    this.contextMenuTarget = null;
    const next = !thread.muted;
    this.setThreadMuted(projectId, thread.id, next);
    try {
      const res = await apiFetch(
        `/api/v1/chat/conversations/${encodeURIComponent(thread.id)}/mute`,
        {
          method: 'PUT',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ muted: next }),
        }
      );
      if (!res.ok) {
        this.setThreadMuted(projectId, thread.id, thread.muted === true);
        return;
      }
      // Muting changes what counts as unread and what may pop up.
      chatNotifications.invalidateConversationInfo();
      chatUnread.scheduleRefresh();
      const data = (await res.json().catch(() => ({}))) as { muted?: boolean };
      if (typeof data.muted === 'boolean' && data.muted !== next) {
        this.setThreadMuted(projectId, thread.id, data.muted);
      }
    } catch {
      this.setThreadMuted(projectId, thread.id, thread.muted === true);
    }
  }

  // ---------------------------------------------------------------------------
  // Thread export (#1064)
  // ---------------------------------------------------------------------------

  /** Message shape returned by the conversations messages endpoint. */
  private async fetchThreadMessages(threadId: string): Promise<
    Array<{
      sender?: string;
      msg?: string;
      createdAt?: string;
      attachments?: string[];
    }>
  > {
    try {
      const res = await apiFetch(
        `/api/v1/chat/conversations/${encodeURIComponent(threadId)}/messages`
      );
      if (!res.ok) return [];
      const data = (await res.json()) as { messages?: unknown[] };
      return (data.messages ?? []) as Array<{
        sender?: string;
        msg?: string;
        createdAt?: string;
        attachments?: string[];
      }>;
    } catch {
      return [];
    }
  }

  /** Format conversation messages into a markdown document. */
  private formatConversationAsMarkdown(
    heading: string,
    messages: Array<{
      sender?: string;
      msg?: string;
      createdAt?: string;
      attachments?: string[];
    }>
  ): string {
    const lines: string[] = [];
    lines.push(heading);
    lines.push(`Exported: ${formatInstantWithZone(new Date().toISOString())}`);
    lines.push('');
    lines.push('---');

    for (const msg of messages) {
      const rawSender = msg.sender ?? 'Unknown';
      const sender = rawSender.replace(/^(user|agent):/, '');
      const ts = msg.createdAt ?? '';
      const content = msg.msg ?? '';
      const formattedTs = ts ? formatInstantWithZone(ts) || ts : '';

      lines.push('');
      lines.push(`**${sender}** (${formattedTs}):`);
      lines.push(content);

      // Include attachments as markdown links
      if (msg.attachments && msg.attachments.length > 0) {
        lines.push('');
        for (const att of msg.attachments) {
          const basename = att.split('/').pop() ?? att;
          lines.push(`- [${basename}](${att})`);
        }
      }

      lines.push('');
      lines.push('---');
    }

    return lines.join('\n');
  }

  /** Format thread messages into a markdown document. */
  private formatThreadAsMarkdown(
    thread: ChatSpaceThread,
    messages: Array<{
      sender?: string;
      msg?: string;
      createdAt?: string;
      attachments?: string[];
    }>
  ): string {
    return this.formatConversationAsMarkdown(`# Thread: ${thread.name}`, messages);
  }

  /** Copy thread content as markdown to clipboard. */
  private async handleExportThread(thread: ChatSpaceThread): Promise<void> {
    this.contextMenuTarget = null;
    const messages = await this.fetchThreadMessages(thread.id);
    const markdown = this.formatThreadAsMarkdown(thread, messages);

    if (await copyToClipboard(markdown)) {
      this.showExportToast('Copied to clipboard');
    } else {
      // Fallback: if clipboard fails, still offer the download
      this.showExportToast('Clipboard unavailable — use Download instead');
    }
  }

  /** Download thread content as a markdown file. */
  private async handleDownloadThread(thread: ChatSpaceThread): Promise<void> {
    this.contextMenuTarget = null;
    const messages = await this.fetchThreadMessages(thread.id);
    const markdown = this.formatThreadAsMarkdown(thread, messages);
    this.downloadMarkdownFile(`${thread.name.replace(/[^a-zA-Z0-9_-]/g, '-')}.md`, markdown);
  }

  /** Copy DM content as markdown to clipboard. */
  private async handleExportDM(dm: ChatRailDM): Promise<void> {
    this.contextMenuTarget = null;
    const messages = await this.fetchThreadMessages(dm.conversationKey);
    const markdown = this.formatConversationAsMarkdown(
      `# Direct message: ${dm.displayName}`,
      messages
    );
    if (await copyToClipboard(markdown)) {
      this.showExportToast('Copied to clipboard');
    } else {
      this.showExportToast('Clipboard unavailable — use Download instead');
    }
  }

  /** Download DM content as a markdown file. */
  private async handleDownloadDM(dm: ChatRailDM): Promise<void> {
    this.contextMenuTarget = null;
    const messages = await this.fetchThreadMessages(dm.conversationKey);
    const markdown = this.formatConversationAsMarkdown(
      `# Direct message: ${dm.displayName}`,
      messages
    );
    this.downloadMarkdownFile(`dm-${dm.displayName.replace(/[^a-zA-Z0-9_-]/g, '-')}.md`, markdown);
  }

  private downloadMarkdownFile(filename: string, markdown: string): void {
    const blob = new Blob([markdown], { type: 'text/markdown;charset=utf-8' });
    const url = URL.createObjectURL(blob);
    const anchor = document.createElement('a');
    anchor.href = url;
    anchor.download = filename;
    document.body.appendChild(anchor);
    anchor.click();
    document.body.removeChild(anchor);
    URL.revokeObjectURL(url);
  }

  /** Show a brief toast notification for export actions. */
  private showExportToast(message: string): void {
    this.dispatchEvent(
      new CustomEvent('show-toast', {
        bubbles: true,
        composed: true,
        detail: { message, variant: 'primary', duration: 3000 },
      })
    );
  }

  private startRename(thread: ChatSpaceThread): void {
    this.contextMenuTarget = null;
    this.renamingThread = thread.id;
    this.renameValue = thread.name;
  }

  private async submitRename(projectId: string): Promise<void> {
    if (!this.renamingThread || !this.renameValue.trim()) {
      this.renamingThread = null;
      return;
    }
    try {
      await apiFetch(`/api/v1/chat/topics/${encodeURIComponent(this.renamingThread)}`, {
        method: 'PATCH',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ name: this.renameValue.trim() }),
      });
      this.updateThread(projectId, this.renamingThread, { name: this.renameValue.trim() });
    } catch {
      // Non-critical
    }
    this.renamingThread = null;
  }

  private async handleDeleteThread(thread: ChatSpaceThread, projectId: string): Promise<void> {
    this.contextMenuTarget = null;
    const confirmed = await showConfirm(`Delete #${thread.name}? This cannot be undone.`, {
      title: 'Delete Thread',
      confirmText: 'Delete',
      variant: 'danger',
    });
    if (!confirmed) return;
    this.dispatchEvent(
      new CustomEvent('conversation-deleting', {
        detail: { conversationKey: thread.id },
        bubbles: true,
        composed: true,
      })
    );
    try {
      const res = await apiFetch(`/api/v1/chat/topics/${encodeURIComponent(thread.id)}`, {
        method: 'DELETE',
      });
      if (res.status === 404) {
        // Already deleted concurrently: treat like a successful removal in UI.
        this.removeThreadLocally(projectId, thread.id);
        this.dispatchLifecycleEvent('conversation-deleted', {
          conversationKey: thread.id,
          projectId,
        });
        return;
      }
      if (!res.ok) {
        const err = await parseApiError(res, 'Failed to delete thread');
        showToast(
          isLastThreadError(res.status, err.code) ? LAST_THREAD_ERROR_MESSAGE : err.message,
          'danger'
        );
        return;
      }
      this.removeThreadLocally(projectId, thread.id);
      this.dispatchLifecycleEvent('conversation-deleted', {
        conversationKey: thread.id,
        projectId,
      });
    } catch (err) {
      showToast(err instanceof Error ? err.message : 'Failed to delete thread', 'danger');
    } finally {
      this.dispatchEvent(
        new CustomEvent('conversation-delete-settled', {
          detail: { conversationKey: thread.id },
          bubbles: true,
          composed: true,
        })
      );
    }
  }

  /**
   * Remove active threads from a space (archived or deleted) and keep the
   * space's unread badge in step with the server rollup, which excludes
   * archived and deleted topics. When the space's thread list is not loaded,
   * reload if the space currently shows unread.
   */
  private removeActiveThreads(projectId: string, threadIds: ReadonlySet<string>): void {
    if (threadIds.size === 0) return;
    const threads = this.threadsBySpace.get(projectId);
    if (!threads) {
      const space = this.spaces.find((s) => s.projectId === projectId);
      if (space && (space.unreadCount > 0 || space.hasUnreadMention)) {
        void this.reload();
      }
      return;
    }
    let removedUnread = 0;
    const remaining: ChatSpaceThread[] = [];
    for (const t of threads) {
      if (threadIds.has(t.id)) {
        if (!t.muted && t.hasUnread) removedUnread++;
      } else {
        remaining.push(t);
      }
    }
    if (remaining.length === threads.length) return;
    this.patchThreads(projectId, () => remaining);
    if (removedUnread > 0 && this.isUnreadTracked(projectId)) {
      this.adjustSpaceUnread(projectId, -removedUnread);
    }
  }

  private removeThreadLocally(projectId: string, threadId: string): void {
    this.removeActiveThreads(projectId, new Set([threadId]));
    const archived = this.archivedThreadsBySpace.get(projectId);
    if (archived && archived.some((t) => t.id === threadId)) {
      const next = new Map(this.archivedThreadsBySpace);
      next.set(
        projectId,
        archived.filter((t) => t.id !== threadId)
      );
      this.archivedThreadsBySpace = next;
    }
  }

  private dispatchLifecycleEvent(
    name: 'conversation-deleted' | 'conversation-archived' | 'conversation-unarchived',
    detail: {
      conversationKey: string;
      conversationId?: string;
      projectId?: string;
      archivedAt?: string;
      isDM?: boolean;
    }
  ): void {
    this.dispatchEvent(new CustomEvent(name, { detail, bubbles: true, composed: true }));
  }

  private async handleArchiveThread(thread: ChatSpaceThread, projectId: string): Promise<void> {
    this.contextMenuTarget = null;
    if (!thread.conversationId) {
      showToast('This thread cannot be archived.', 'danger');
      return;
    }
    try {
      const result = await archiveConversation(thread.conversationId);
      if (!result.ok) {
        showToast(result.errorMessage || 'Failed to archive thread', 'danger');
        return;
      }
      const archivedAt = result.archivedAt || new Date().toISOString();
      this.removeActiveThreads(projectId, new Set([thread.id]));
      if (this._archivedThreadsLoadedSpaces.has(projectId)) {
        const existing = this.archivedThreadsBySpace.get(projectId) ?? [];
        const next = new Map(this.archivedThreadsBySpace);
        next.set(projectId, [
          { ...thread, archivedAt },
          ...existing.filter((t) => t.id !== thread.id),
        ]);
        this.archivedThreadsBySpace = next;
      }
      chatUnread.scheduleRefresh();
      this.dispatchLifecycleEvent('conversation-archived', {
        conversationKey: thread.id,
        conversationId: thread.conversationId,
        projectId,
        archivedAt,
        isDM: false,
      });
    } catch (err) {
      showToast(err instanceof Error ? err.message : 'Failed to archive thread', 'danger');
    }
  }

  private async handleUnarchiveThread(thread: ChatSpaceThread, projectId: string): Promise<void> {
    this.contextMenuTarget = null;
    if (!thread.conversationId) {
      showToast('This thread cannot be unarchived.', 'danger');
      return;
    }
    try {
      const result = await unarchiveConversation(thread.conversationId);
      if (!result.ok) {
        showToast(result.errorMessage || 'Failed to unarchive thread', 'danger');
        return;
      }
      this.markConversationUnarchived(thread.id, projectId);
      void this.reload();
      this.dispatchLifecycleEvent('conversation-unarchived', {
        conversationKey: thread.id,
        conversationId: thread.conversationId,
        projectId,
        isDM: false,
      });
    } catch (err) {
      showToast(err instanceof Error ? err.message : 'Failed to unarchive thread', 'danger');
    }
  }

  private async handleMarkDMRead(dm: ChatRailDM): Promise<void> {
    this.contextMenuTarget = null;
    if (!dm.lastMessageId) return;
    try {
      const res = await apiFetch(
        `/api/v1/chat/conversations/${encodeURIComponent(dm.conversationKey)}/read`,
        {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ messageId: dm.lastMessageId }),
        }
      );
      if (!res.ok) return;
      this.dispatchEvent(
        new CustomEvent('conversation-read-state-changed', {
          detail: { conversationKey: dm.conversationKey, hasUnread: false },
          bubbles: true,
          composed: true,
        })
      );
      chatUnread.scheduleRefresh();
    } catch {
      // Non-critical
    }
  }

  private async handleMarkDMUnread(dm: ChatRailDM): Promise<void> {
    this.contextMenuTarget = null;
    if (!dm.lastMessageId) return;
    try {
      const res = await apiFetch(
        `/api/v1/chat/conversations/${encodeURIComponent(dm.conversationKey)}/unread`,
        { method: 'POST' }
      );
      if (!res.ok) return;
      this.dispatchEvent(
        new CustomEvent('conversation-read-state-changed', {
          detail: { conversationKey: dm.conversationKey, hasUnread: true },
          bubbles: true,
          composed: true,
        })
      );
      chatUnread.scheduleRefresh();
      this.dispatchEvent(
        new CustomEvent('conversation-marked-unread', {
          detail: { conversationKey: dm.conversationKey },
          bubbles: true,
          composed: true,
        })
      );
    } catch {
      // Non-critical
    }
  }

  private async resolveDMConversationId(dm: ChatRailDM): Promise<string | null> {
    if (dm.conversationId) return dm.conversationId;
    const meta = await lookupDMConversationMeta(dm.conversationKey, {
      activeDMs: this.dms,
      archivedDMs: this.archivedDMs,
      archivedDMsLoaded: this._archivedDMsLoaded,
      requireConversationId: true,
    });
    return meta?.conversationId ?? null;
  }

  private async handleArchiveDM(dm: ChatRailDM): Promise<void> {
    this.contextMenuTarget = null;
    const convId = await this.resolveDMConversationId(dm);
    if (!convId) {
      showToast('This conversation cannot be archived.', 'danger');
      return;
    }
    try {
      const result = await archiveConversation(convId);
      if (!result.ok) {
        showToast(result.errorMessage || 'Failed to archive conversation', 'danger');
        return;
      }
      const archivedAt = result.archivedAt || new Date().toISOString();
      const entry = this.dms.find((d) => d.conversationKey === dm.conversationKey);
      if (this._archivedDMsLoaded) {
        const archivedEntry: ChatDMListEntry = entry
          ? { ...entry, conversationId: convId, archivedAt }
          : {
              conversationKey: dm.conversationKey,
              conversationId: convId,
              peerId: dm.peerId,
              peerKind: dm.peerKind,
              peerName: dm.displayName,
              archivedAt,
            };
        this.archivedDMs = [
          archivedEntry,
          ...this.archivedDMs.filter((d) => d.conversationKey !== dm.conversationKey),
        ];
      }
      chatUnread.scheduleRefresh();
      this.dispatchLifecycleEvent('conversation-archived', {
        conversationKey: dm.conversationKey,
        conversationId: convId,
        archivedAt,
        isDM: true,
      });
    } catch (err) {
      showToast(err instanceof Error ? err.message : 'Failed to archive conversation', 'danger');
    }
  }

  private async handleUnarchiveDM(dm: ChatRailDM): Promise<void> {
    this.contextMenuTarget = null;
    const convId = await this.resolveDMConversationId(dm);
    if (!convId) {
      showToast('This conversation cannot be unarchived.', 'danger');
      return;
    }
    try {
      const result = await unarchiveConversation(convId);
      if (!result.ok) {
        showToast(result.errorMessage || 'Failed to unarchive conversation', 'danger');
        return;
      }
      this.archivedDMs = this.archivedDMs.filter((d) => d.conversationKey !== dm.conversationKey);
      chatUnread.scheduleRefresh();
      this.dispatchLifecycleEvent('conversation-unarchived', {
        conversationKey: dm.conversationKey,
        conversationId: convId,
        isDM: true,
      });
    } catch (err) {
      showToast(err instanceof Error ? err.message : 'Failed to unarchive conversation', 'danger');
    }
  }

  private async handleDeleteDM(dm: ChatRailDM): Promise<void> {
    this.contextMenuTarget = null;
    const convId = await this.resolveDMConversationId(dm);
    if (!convId) {
      showToast('This conversation cannot be deleted.', 'danger');
      return;
    }
    const confirmed = await showConfirm(dmDeleteConfirmMessage(dm.displayName, dm.peerKind), {
      title: 'Delete Conversation',
      confirmText: 'Delete',
      variant: 'danger',
    });
    if (!confirmed) return;
    this.dispatchEvent(
      new CustomEvent('conversation-deleting', {
        detail: { conversationKey: dm.conversationKey },
        bubbles: true,
        composed: true,
      })
    );
    try {
      const result = await deleteConversation(convId);
      if (!result.ok) {
        showToast(result.errorMessage || 'Failed to delete conversation', 'danger');
        return;
      }
      this.archivedDMs = this.archivedDMs.filter((d) => d.conversationKey !== dm.conversationKey);
      chatUnread.scheduleRefresh();
      if (this.spaceFilter === 'starred') void this.starred.refresh();
      this.dispatchLifecycleEvent('conversation-deleted', {
        conversationKey: dm.conversationKey,
        conversationId: convId,
        isDM: true,
      });
    } catch (err) {
      showToast(err instanceof Error ? err.message : 'Failed to delete conversation', 'danger');
    } finally {
      this.dispatchEvent(
        new CustomEvent('conversation-delete-settled', {
          detail: { conversationKey: dm.conversationKey },
          bubbles: true,
          composed: true,
        })
      );
    }
  }

  // ---------------------------------------------------------------------------
  // Archived disclosure & live lifecycle events (hub.conversation_lifecycle)
  // ---------------------------------------------------------------------------

  private currentArchivedSpaceId(): string {
    if (this.selectedProjectId) return this.selectedProjectId;
    const fromSelected = this.findProjectIdForSelectedThread();
    if (fromSelected) return fromSelected;
    if (this.spaces.length === 1) return this.spaces[0].projectId;
    return '';
  }

  private toggleArchivedSection(): void {
    this.archivedExpanded = !this.archivedExpanded;
    if (this.archivedExpanded) {
      void this.loadArchived();
    }
  }

  private async loadArchived(force = false): Promise<void> {
    if (!conversationLifecycleEnabled()) return;
    const spaceId = this.currentArchivedSpaceId();
    const needDMs = force || !this._archivedDMsLoaded;
    const needThreads =
      Boolean(spaceId) && (force || !this._archivedThreadsLoadedSpaces.has(spaceId));
    if (!needDMs && !needThreads) return;

    this.archivedLoading = true;
    this.archivedError = false;
    try {
      const tasks: Promise<void>[] = [];
      if (needDMs) tasks.push(this.loadArchivedDMs());
      if (needThreads && spaceId) tasks.push(this.loadArchivedThreadsForSpace(spaceId));
      await Promise.all(tasks);
    } catch {
      this.archivedError = true;
    } finally {
      this.archivedLoading = false;
    }
  }

  private async loadArchivedDMs(): Promise<void> {
    const res = await fetchChatDMsWithRetry('/api/v1/chat/dms?archived=only');
    if (!res.ok) throw new Error('failed to load archived DMs');
    const body = (await res.json()) as { dms?: ChatDMListEntry[] };
    this.archivedDMs = body.dms ?? [];
    this._archivedDMsLoaded = true;
  }

  private async loadArchivedThreadsForSpace(projectId: string): Promise<void> {
    const res = await apiFetch(
      `/api/v1/chat/spaces/${encodeURIComponent(projectId)}/threads?archived=only`
    );
    if (!res.ok) throw new Error('failed to load archived threads');
    const body = (await res.json()) as { threads?: ChatSpaceThread[] };
    const next = new Map(this.archivedThreadsBySpace);
    next.set(projectId, body.threads ?? []);
    this.archivedThreadsBySpace = next;
    this._archivedThreadsLoadedSpaces.add(projectId);
  }

  /** Read-only view of loaded archived DMs for parent conversation metadata lookup. */
  getArchivedDMs(): readonly ChatDMListEntry[] {
    return this.archivedDMs;
  }

  /** Whether archived DMs have been loaded at least once. */
  hasLoadedArchivedDMs(): boolean {
    return this._archivedDMsLoaded;
  }

  /** Apply a `chat.dm.lifecycle` SSE event to archived DM state (parent owns active `dms`). */
  handleDMLifecycleEvent(ev: {
    conversationKey: string;
    conversationId?: string;
    action: string;
  }): void {
    const key = ev.conversationKey;
    if (!key) return;
    if (ev.action === 'deleted') {
      this.archivedDMs = this.archivedDMs.filter((d) => d.conversationKey !== key);
      if (this.spaceFilter === 'starred') void this.starred.refresh();
    } else if (ev.action === 'archived') {
      if (this.archivedExpanded || this._archivedDMsLoaded) {
        void this.loadArchivedDMs().catch(() => {});
      }
    } else if (ev.action === 'unarchived') {
      this.archivedDMs = this.archivedDMs.filter((d) => d.conversationKey !== key);
    }
  }

  /** Apply a `chat.topic` lifecycle SSE event (`archived`, `unarchived`, `deleted`). */
  handleTopicLifecycleEvent(
    projectId: string,
    action: string,
    topic?: Record<string, unknown>
  ): void {
    const topicId = (topic?.id as string) || '';
    if (!projectId || !topicId) return;
    if (action === 'deleted') {
      this.removeThreadLocally(projectId, topicId);
      if (this.spaceFilter === 'starred') void this.starred.refresh();
    } else if (action === 'archived') {
      this.removeActiveThreads(projectId, new Set([topicId]));
      if (this._archivedThreadsLoadedSpaces.has(projectId)) {
        void this.loadArchivedThreadsForSpace(projectId).catch(() => {});
      }
    } else if (action === 'unarchived') {
      this.markConversationUnarchived(topicId, projectId);
      void this.reload();
    }
  }

  /** Whether `conversationKey` is currently in the rail's archived lists. */
  isArchivedKey(conversationKey: string): boolean {
    if (!conversationKey) return false;
    if (this.archivedDMs.some((d) => d.conversationKey === conversationKey)) return true;
    for (const threads of this.archivedThreadsBySpace.values()) {
      if (threads.some((t) => t.id === conversationKey)) return true;
    }
    return false;
  }

  /** Remove a conversation from archived lists after unarchive or auto-unarchive. */
  markConversationUnarchived(conversationKey: string, projectId?: string): void {
    if (this.archivedDMs.some((d) => d.conversationKey === conversationKey)) {
      this.archivedDMs = this.archivedDMs.filter((d) => d.conversationKey !== conversationKey);
    }
    if (projectId) {
      const archived = this.archivedThreadsBySpace.get(projectId);
      if (archived && archived.some((t) => t.id === conversationKey)) {
        const next = new Map(this.archivedThreadsBySpace);
        next.set(
          projectId,
          archived.filter((t) => t.id !== conversationKey)
        );
        this.archivedThreadsBySpace = next;
      }
      return;
    }
    for (const [pid, threads] of this.archivedThreadsBySpace.entries()) {
      if (threads.some((t) => t.id === conversationKey)) {
        const next = new Map(this.archivedThreadsBySpace);
        next.set(
          pid,
          threads.filter((t) => t.id !== conversationKey)
        );
        this.archivedThreadsBySpace = next;
      }
    }
  }

  /** Move an archived conversation back to active when a new message arrives. */
  handleIncomingMessageAutoUnarchive(conversationKey: string): void {
    if (!this.isArchivedKey(conversationKey)) return;
    this.markConversationUnarchived(conversationKey);
    void this.reload();
  }

  /**
   * Open the new-thread name entry for a space. `groupId` is the group the
   * thread is filed into once created; every request sets it, so a target
   * left by an earlier group-menu request cannot carry over.
   */
  private startCreateThread(projectId: string, groupId: string | null = null): void {
    this._createThreadGroupId = groupId;
    // The name-entry row renders inside the space's thread list, so a
    // collapsed space must open for the row to be visible.
    this.expandSpace(projectId);
    // Asking again for the space whose row is already open keeps the typed
    // name; only a fresh entry starts empty.
    if (this.creatingThread !== projectId) {
      this.creatingThread = projectId;
      this.newThreadName = '';
    }
    // Focus on every request, not only when the row first opens, so a repeat
    // New thread brings focus back from the menu that issued it.
    void this.updateComplete.then(() => this.focusCreateThreadInput());
  }

  /**
   * Focus the new-thread name input. Native focus also scrolls the input
   * into view, so no separate scroll is needed.
   */
  private async focusCreateThreadInput(): Promise<void> {
    const input = this.shadowRoot?.querySelector<
      HTMLElement & { updateComplete?: Promise<unknown> }
    >('.create-thread sl-input');
    if (!input) return;
    await input.updateComplete;
    focusElement(input);
  }

  /** Close the new-thread name entry without creating a thread. */
  private cancelCreateThread(): void {
    this.creatingThread = '';
    this._createThreadGroupId = null;
  }

  /** IDs of topics created by this client — suppresses SSE-triggered reloads. */
  _recentlyCreatedTopicIds = new Set<string>();

  /** Timers for clearing _recentlyCreatedTopicIds entries — cleared on disconnect. */
  private _recentlyCreatedTimeouts = new Map<string, ReturnType<typeof setTimeout>>();

  private async submitCreateThread(projectId: string): Promise<void> {
    const threadName = this.newThreadName.trim();
    if (!threadName) {
      this.creatingThread = '';
      this._createThreadGroupId = null;
      return;
    }
    const targetGroupId = this._createThreadGroupId;
    try {
      const res = await apiFetch(`/api/v1/chat/spaces/${encodeURIComponent(projectId)}/threads`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ name: threadName }),
      });
      if (res.ok) {
        const data = (await res.json()) as Record<string, unknown>;
        const id = data.id as string;
        const name = data.name as string;
        if (!id || typeof id !== 'string' || !name || typeof name !== 'string') {
          // Fallback to full reload if response is malformed
          await this.loadThreads(projectId);
          this.creatingThread = '';
          return;
        }
        const newThread: ChatSpaceThread = {
          id,
          name,
          isGeneral: false,
          pinned: false,
          hasUnread: false,
          hasUnreadMention: false,
          defaultAgent: (data.defaultAgent as string) || '',
          lastActivityAt: (data.lastActivityAt as string) || new Date().toISOString(),
        };
        // Optimistic local state update — no re-fetch needed once the list
        // is loaded. If it is not, appending would publish a one-thread list
        // as the whole space; load it instead (superseding any older load,
        // which may predate the new thread).
        if (this.threadsBySpace.has(projectId)) {
          this.patchThreads(projectId, (threads) => [...threads, newThread]);
        } else {
          void this.loadThreads(projectId);
        }
        // Track this topic so the SSE reload is suppressed
        this._recentlyCreatedTopicIds.add(newThread.id);
        const timer = setTimeout(() => {
          this._recentlyCreatedTopicIds.delete(newThread.id);
          this._recentlyCreatedTimeouts.delete(newThread.id);
        }, 5000);
        this._recentlyCreatedTimeouts.set(newThread.id, timer);
        // If creating in a group, move the thread into it.
        if (targetGroupId && newThread.id) {
          await this.moveThreadToGroup(newThread.id, targetGroupId, projectId);
        }
        // Auto-select the new thread
        this.creatingThread = '';
        this._createThreadGroupId = null;
        this.handleThreadClick(newThread, projectId);
        return;
      }
    } catch {
      // Non-critical
    }
    this.creatingThread = '';
    this._createThreadGroupId = null;
  }

  /** Update a cached thread's defaultAgent in place so subsequent rail selections carry the latest value. */
  public updateThreadDefaultAgent(projectId: string, threadId: string, defaultAgent: string): void {
    this.updateThread(projectId, threadId, { defaultAgent });
  }

  private updateThread(
    projectId: string,
    threadId: string,
    update: Partial<ChatSpaceThread>
  ): void {
    this.patchThreads(projectId, (threads) =>
      threads.map((t) => (t.id === threadId ? { ...t, ...update } : t))
    );
  }

  /**
   * Rewrite a space's loaded thread list. A space whose list has never
   * loaded is left alone: writing a derived list there would make it look
   * loaded — and empty — so expanding it would skip the fetch and find no
   * #general to open.
   */
  private patchThreads(
    projectId: string,
    update: (threads: ChatSpaceThread[]) => ChatSpaceThread[]
  ): void {
    const threads = this.threadsBySpace.get(projectId);
    if (!threads) return;
    const newMap = new Map(this.threadsBySpace);
    newMap.set(projectId, update(threads));
    this.threadsBySpace = newMap;
  }

  // ---------------------------------------------------------------------------
  // Emoji picker
  // ---------------------------------------------------------------------------

  private openEmojiPicker(projectId: string): void {
    this.emojiPickerSpaceId = projectId;
  }

  private closeEmojiPicker(): void {
    this.emojiPickerSpaceId = null;
  }

  private async selectEmoji(emoji: string): Promise<void> {
    const projectId = this.emojiPickerSpaceId;
    if (!projectId) return;

    // Optimistic update.
    this.spaces = this.spaces.map((s) => {
      if (s.projectId !== projectId) return s;
      const updated = { ...s };
      if (emoji) {
        updated.emoji = emoji;
      } else {
        delete updated.emoji;
      }
      return updated;
    });
    this.emojiPickerSpaceId = null;

    try {
      const res = await apiFetch(`/api/v1/chat/spaces/${encodeURIComponent(projectId)}/emoji`, {
        method: 'PUT',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ emoji }),
      });
      if (!res.ok) {
        showToast('Failed to update emoji', 'warning');
        await this.reload();
      }
    } catch {
      showToast('Failed to update emoji', 'warning');
      await this.reload();
    }
  }

  /** Compute last-activity time for a unified rail item (thread or group). */
  private getItemLastActivity(
    item: { kind: 'thread'; thread: ChatSpaceThread } | { kind: 'group'; group: ThreadGroup },
    threadMap: Map<string, ChatSpaceThread>
  ): number {
    if (item.kind === 'thread') {
      return item.thread.lastActivityAt ? new Date(item.thread.lastActivityAt).getTime() : 0;
    }
    let maxTime = 0;
    for (const id of item.group.threadIds) {
      const t = threadMap.get(id);
      if (t?.lastActivityAt) {
        const time = new Date(t.lastActivityAt).getTime();
        if (time > maxTime) maxTime = time;
      }
    }
    return maxTime;
  }

  // ---------------------------------------------------------------------------
  // Render
  // ---------------------------------------------------------------------------

  override render() {
    // prettier-ignore
    return html`
      <div class="rail-header">
        <span>Projects</span>
        ${this.loading ? nothing : this.renderSortMenu()}
      </div>

      ${
        this.loading
          ? html`<div class="loading-state"><sl-spinner></sl-spinner></div>`
          : html`
              ${this.renderToolbar()} ${this.renderPullIndicator()}
              <div class="rail-body" @click=${this.handleRailBodyClick}>
                ${this.renderSpaces()}${this.renderArchivedSection()}
              </div>
            `
      }
      ${this.contextMenuTarget && !this.menuAsSheet ? this.renderContextMenu() : nothing}
      ${this.groupContextMenuTarget && !this.menuAsSheet ? this.renderGroupContextMenu() : nothing}
      ${this.renderMenuSheet()} ${this.emojiPickerSpaceId ? this.renderEmojiPicker() : nothing}
      ${conversationLifecycleEnabled()
        ? html`<scion-chat-bulk-cleanup-dialog
            ?open=${this.bulkCleanupDialog !== null}
            .mode=${this.bulkCleanupDialog?.mode ?? 'direct'}
            .projectId=${this.bulkCleanupDialog?.projectId ?? ''}
            .projectName=${this.bulkCleanupDialog?.projectName ?? ''}
            .onBulkDeleteKeys=${this.handleBulkDeleteKeys}
            @bulk-cleanup-close=${this.handleBulkCleanupClose}
            @bulk-cleanup-completed=${this.handleBulkCleanupCompleted}
          ></scion-chat-bulk-cleanup-dialog>`
        : nothing}
    `;
  }

  private readonly handleBulkDeleteKeys = (op: 'add' | 'remove', keys: string[]): void => {
    if (keys.length === 0) return;
    if (op === 'add') {
      for (const k of keys) this._activeBulkDeleteKeys.add(k);
      this.dispatchEvent(
        new CustomEvent('bulk-cleanup-deleting', {
          detail: { keys },
          bubbles: true,
          composed: true,
        })
      );
    } else {
      for (const k of keys) this._activeBulkDeleteKeys.delete(k);
      this.dispatchEvent(
        new CustomEvent('bulk-cleanup-delete-settled', {
          detail: { keys },
          bubbles: true,
          composed: true,
        })
      );
    }
  };

  private openBulkCleanup(mode: 'direct' | 'group', projectId = '', projectName = ''): void {
    if (!conversationLifecycleEnabled()) return;
    this.bulkCleanupDialog = { mode, projectId, projectName };
  }

  private readonly handleBulkCleanupClose = (): void => {
    this.bulkCleanupDialog = null;
  };

  private readonly handleBulkCleanupCompleted = (
    e: CustomEvent<BulkCleanupCompletedDetail>
  ): void => {
    const { action, items, mode, projectId } = e.detail;
    const mutated = items.filter((i) => i.status === 'deleted' || i.status === 'archived');
    if (mutated.length === 0) return;

    chatUnread.scheduleRefresh();
    if (this.spaceFilter === 'starred') void this.starred.refresh();

    if (mode === 'direct') {
      const deletedKeys = new Set(mutated.filter((i) => i.status === 'deleted').map((i) => i.key));
      if (deletedKeys.size > 0 && this.archivedDMs.length > 0) {
        this.archivedDMs = this.archivedDMs.filter((d) => !deletedKeys.has(d.conversationKey));
      }
      if (action === 'archive' && this._archivedDMsLoaded) {
        void this.loadArchivedDMs();
      }
    } else if (mode === 'group' && projectId) {
      const deletedKeys = new Set(mutated.filter((i) => i.status === 'deleted').map((i) => i.key));
      const archivedKeys = new Set(
        mutated.filter((i) => i.status === 'archived').map((i) => i.key)
      );
      const removedFromActive = new Set([...deletedKeys, ...archivedKeys]);
      if (removedFromActive.size > 0) {
        this.removeActiveThreads(projectId, removedFromActive);
      }
      if (this._archivedThreadsLoadedSpaces.has(projectId)) {
        void this.loadArchivedThreadsForSpace(projectId);
      }
    }
  };

  /** The pull-to-refresh indicator: an arrow while pulling, a spinner while refreshing. */
  private renderPullIndicator() {
    const { distance, armed, refreshing } = this.pull;
    const dragging = distance > 0 && !refreshing;
    return html`<div
      class="pull-indicator ${armed ? 'armed' : ''} ${dragging ? 'dragging' : ''}"
      style="height: ${distance}px"
      role="status"
      aria-live="polite"
    >
      ${refreshing
        ? html`<sl-spinner></sl-spinner><span class="sr-only">Refreshing</span>`
        : distance > 0
          ? html`<sl-icon name="arrow-down" aria-hidden="true"></sl-icon>`
          : nothing}
      ${!refreshing && this.pullAnnouncement
        ? html`<span class="sr-only">${this.pullAnnouncement}</span>`
        : nothing}
    </div>`;
  }

  private isUnreadMode(): boolean {
    return this.spaceFilter === 'unread' || this.spaceFilter === 'mentions';
  }

  private handleUnreadMenuShow = (e: Event): void => {
    if (e.target !== e.currentTarget) return;
    this.unreadMenuOpen = true;
  };

  private handleUnreadMenuHide = (e: Event): void => {
    if (e.target !== e.currentTarget) return;
    this.unreadMenuOpen = false;
  };

  private handleUnreadFilterSelect = (e: Event): void => {
    const detail = (e as CustomEvent<{ item?: HTMLElement }>).detail;
    const value = detail?.item?.getAttribute('value');
    if (value === 'unread' || value === 'mentions') {
      const unchanged = this.spaceFilter === value;
      this.unreadMode = value;
      this.setSpaceFilter(value, true);
      if (unchanged) this.requestUpdate();
    }
  };

  /**
   * Render the sort dropdown menu in the rail header. The sort menu
   * also holds Refresh spaces, the same refresh as a pull.
   */
  private renderSortMenu() {
    return html`
      <sl-dropdown placement="bottom-end">
        <sl-icon-button
          slot="trigger"
          name="sort-down"
          class="sort-btn"
          label="Sort"
        ></sl-icon-button>
        <sl-menu data-sort-menu @sl-select=${this.handleSortSelect}>
          <sl-menu-label>Sort</sl-menu-label>
          <sl-menu-item
            type="checkbox"
            value="activity"
            ?checked=${live(this.prefs.spaceSortMode === 'activity')}
          >
            Recent activity
          </sl-menu-item>
          <sl-menu-item
            type="checkbox"
            value="alpha"
            ?checked=${live(this.prefs.spaceSortMode === 'alpha')}
          >
            Alphabetical
          </sl-menu-item>
          <sl-menu-item
            type="checkbox"
            value="custom"
            ?checked=${live(this.prefs.spaceSortMode === 'custom')}
          >
            Custom
          </sl-menu-item>
          <sl-divider></sl-divider>
          <sl-menu-item value="refresh">
            <sl-icon slot="prefix" name="arrow-clockwise" aria-hidden="true"></sl-icon>
            Refresh spaces
          </sl-menu-item>
          ${conversationLifecycleEnabled()
            ? html`
                <sl-divider></sl-divider>
                <sl-menu-item value="bulk-cleanup" data-bulk-cleanup-menu-item>
                  <sl-icon slot="prefix" name="clock-history" aria-hidden="true"></sl-icon>
                  Clean up inactive conversations…
                </sl-menu-item>
              `
            : nothing}
        </sl-menu>
      </sl-dropdown>
    `;
  }

  /**
   * Render the full-width 3-way filter toolbar below the rail header.
   * The middle Unread/Mentions control uses a split-button pattern: clicking
   * the left chevron opens the mode menu, while clicking the main icon+label
   * button selects the current mode directly without opening the menu.
   */
  private renderToolbar() {
    const unreadActive = this.isUnreadMode();
    const mentionsMode = this.unreadMode === 'mentions';
    return html`
      <div class="rail-toolbar">
        <div class="filter-toggle" role="group" aria-label="Show conversations">
          <button
            type="button"
            class=${this.spaceFilter === 'all' ? 'active' : ''}
            aria-pressed=${this.spaceFilter === 'all' ? 'true' : 'false'}
            @click=${() => this.setSpaceFilter('all', true)}
          >
            All
          </button>
          <div class="filter-split ${unreadActive ? 'active' : ''}">
            <sl-dropdown
              class="filter-dropdown"
              placement="bottom-start"
              @sl-show=${this.handleUnreadMenuShow}
              @sl-hide=${this.handleUnreadMenuHide}
            >
              <button
                slot="trigger"
                type="button"
                class="filter-split-caret ${unreadActive ? 'active' : ''}"
                data-unread-dropdown-trigger
                aria-label="Choose Unread or Mentions filter"
                aria-haspopup="menu"
                aria-expanded=${this.unreadMenuOpen ? 'true' : 'false'}
              >
                <sl-icon name="chevron-down" class="filter-caret" aria-hidden="true"></sl-icon>
              </button>
              <sl-menu data-unread-filter-menu @sl-select=${this.handleUnreadFilterSelect}>
                <sl-menu-item
                  type="checkbox"
                  value="unread"
                  ?checked=${live(this.spaceFilter === 'unread')}
                >
                  <sl-icon slot="prefix" name="envelope" aria-hidden="true"></sl-icon>
                  Unread
                </sl-menu-item>
                <sl-menu-item
                  type="checkbox"
                  value="mentions"
                  ?checked=${live(this.spaceFilter === 'mentions')}
                >
                  <sl-icon slot="prefix" name="at" aria-hidden="true"></sl-icon>
                  Mentions
                </sl-menu-item>
              </sl-menu>
            </sl-dropdown>
            <button
              type="button"
              class="filter-split-main ${unreadActive ? 'active' : ''}"
              data-unread-filter-main
              aria-pressed=${unreadActive ? 'true' : 'false'}
              @click=${() => this.setSpaceFilter(this.unreadMode, true)}
            >
              <sl-icon name=${mentionsMode ? 'at' : 'envelope'} aria-hidden="true"></sl-icon>
              <span>${mentionsMode ? 'Mentions' : 'Unread'}</span>
            </button>
          </div>
          <button
            type="button"
            class=${this.spaceFilter === 'starred' ? 'active' : ''}
            aria-pressed=${this.spaceFilter === 'starred' ? 'true' : 'false'}
            @click=${() => this.setSpaceFilter('starred', true)}
          >
            <sl-icon name="star" aria-hidden="true"></sl-icon>
            Starred
          </button>
        </div>
      </div>
    `;
  }

  /**
   * Set the space filter. `fromUser` is a pick in the filter control: only
   * that is persisted to localStorage (the only thing the rail persists),
   * and the page is told (`rail-filter-change`) so it can apply or clear
   * the starred-only center of an open conversation. A change the page
   * drives (a full-context permalink, a jump) leaves the stored preference
   * alone.
   */
  private setSpaceFilter(filter: RailFilter, fromUser = false): void {
    if (filter === 'unread' || filter === 'mentions') {
      this.unreadMode = filter;
    }
    if (this.spaceFilter === filter) return;
    this.spaceFilter = filter;
    if (fromUser) {
      if (filter === 'all') {
        localStorage.removeItem(RAIL_FILTER_STORAGE_KEY);
      } else {
        localStorage.setItem(RAIL_FILTER_STORAGE_KEY, filter);
      }
    }
    if (filter === 'starred') this.startStarred();
    else this.stopStarred();
    if (fromUser) {
      this.dispatchEvent(
        new CustomEvent<RailFilterChangeDetail>('rail-filter-change', {
          detail: { filter },
          bubbles: true,
          composed: true,
        })
      );
    }
  }

  /** The current filter (the page reads it to keep the center consistent). */
  get filter(): RailFilter {
    return this.spaceFilter;
  }

  /**
   * Apply a rail filter hydrated from `?filter=unread|mentions|starred`,
   * persisting it to localStorage just like clicking the control (design §7.1, §14.4).
   */
  applyUrlFilter(filter: RailFilter): void {
    if (this.spaceFilter === filter) {
      if (filter === 'all') {
        localStorage.removeItem(RAIL_FILTER_STORAGE_KEY);
      } else {
        localStorage.setItem(RAIL_FILTER_STORAGE_KEY, filter);
      }
      return;
    }
    this.setSpaceFilter(filter, true);
  }

  /**
   * Show every conversation: the page calls this when the open conversation
   * leaves the starred-only center for full context.
   */
  showAllConversations(): void {
    if (this.spaceFilter === 'starred') this.setSpaceFilter('all');
  }

  // ---------------------------------------------------------------------------
  // Starred rail
  // ---------------------------------------------------------------------------

  private startStarred(): void {
    void this.starred.start(starredRailSort(this.prefs.spaceSortMode));
    if (!this._starredPoll) {
      // Visibility-aware reconcile while the Starred rail shows; no request
      // while the page is hidden.
      this._starredPoll = setInterval(() => {
        if (document.visibilityState === 'visible' && this.spaceFilter === 'starred') {
          void this.starred.refresh();
        }
      }, STARRED_RAIL_RECONCILE_MS);
    }
  }

  /**
   * Keep the filter consistent with the page, reacting only to changes from
   * the page (the open conversation or its center filter), never to the
   * user's own pick: an open starred-only center shows the Starred rail;
   * an open conversation in full context never does (it returns to All).
   * A user switch restarts the Starred rail, and a sort preference loaded or
   * changed after it started applies to it.
   */
  private syncStarredFilter(changed: Map<string, unknown>): void {
    if (changed.has('centerFilter') || changed.has('selectedKey')) {
      if (this.selectedKey && this.centerFilter === 'starred' && this.spaceFilter !== 'starred') {
        this.setSpaceFilter('starred');
      } else if (this.selectedKey && this.centerFilter === '' && this.spaceFilter === 'starred') {
        this.setSpaceFilter('all');
      }
    }
    if (this.spaceFilter !== 'starred') return;
    if (changed.has('currentUserId') && changed.get('currentUserId') !== undefined) {
      this.starred.stop();
      this.startStarred();
      return;
    }
    if (changed.has('prefs')) {
      const sort = starredRailSort(this.prefs.spaceSortMode);
      if (sort !== this.starred.sort) void this.starred.start(sort);
    }
  }

  private stopStarred(): void {
    if (this._starredPoll) {
      clearInterval(this._starredPoll);
      this._starredPoll = null;
    }
    if (this.starred.isActive) this.starred.stop();
  }

  private handleStarredChange = (): void => {
    // The hub turned the experiment off: leave Starred and stop polling.
    if (this.starred.unavailable && this.spaceFilter === 'starred') {
      this.setSpaceFilter('all');
      return;
    }
    this.starredVersion++;
  };

  /** A stars invalidation, a local star change, reconnect or focus: refetch. */
  private handleStarredInvalidate = (): void => {
    if (this.spaceFilter === 'starred') void this.starred.refresh();
  };

  private handleStarredVisibility = (): void => {
    if (document.visibilityState === 'visible') this.handleStarredInvalidate();
  };

  /**
   * Alphabetical/Recent is a single, rail-wide choice: it sets
   * `spaceSortMode` and `threadSortMode` together, and clears every space's
   * `threadOrder` snapshot so the choice actually discards custom thread
   * arrangements (see `hasExplicitOrder`) instead of leaving them to
   * resurface on a later drag. Custom applies to space order only —
   * per-space thread order has its own trigger: dragging or nudging a
   * thread.
   */
  private handleSortSelect(e: Event): void {
    const detail = (e as CustomEvent<{ item?: HTMLElement }>).detail;
    const item = detail?.item;
    const value = item?.getAttribute('value');

    // The keyboard and screen-reader way to do what a pull does; a refresh
    // already running is joined, not restarted.
    if (value === 'refresh') {
      void this.refresh();
      return;
    }

    if (value === 'bulk-cleanup') {
      this.openBulkCleanup('direct');
      return;
    }

    // Space + thread sort modes
    if (value === 'activity' || value === 'alpha') {
      void this.savePrefs({ spaceSortMode: value, threadSortMode: value, threadOrder: {} });
      if (this.spaceFilter === 'starred') void this.starred.start(value);
      return;
    }
    if (value === 'custom') {
      void this.savePrefs({
        spaceSortMode: 'custom',
        spaceOrder: this.prefs.spaceOrder?.length
          ? this.prefs.spaceOrder
          : this.getSortedSpaces().map((s) => s.projectId),
      });
    }
  }

  /**
   * Whether a space currently has at least one unmuted thread with an unread
   * mention. Uses loaded threads when available (since `/api/v1/chat/spaces`
   * omits a per-space mention rollup) and falls back to `space.hasUnreadMention`.
   */
  private spaceHasUnreadMention(space: ChatSpace): boolean {
    const threads = this.threadsBySpace.get(space.projectId);
    if (threads) {
      return threads.some((t) => !t.muted && t.hasUnreadMention);
    }
    return Boolean(space.hasUnreadMention);
  }

  /** Whether a space currently has any unread count or unread mention. */
  private spaceHasUnread(space: ChatSpace): boolean {
    return space.unreadCount > 0 || this.spaceHasUnreadMention(space);
  }

  /** Get filtered spaces based on current filter. */
  private getFilteredSpaces(): ChatSpace[] {
    const sorted = this.getSortedSpaces();
    if (this.spaceFilter === 'unread') {
      // The space holding the open conversation stays even at zero unread —
      // otherwise reading the last unread thread in a space (including via
      // auto-advance) would make the whole space, open thread and all,
      // vanish out from under the user.
      const openProjectId = this.findProjectIdForSelectedThread();
      return sorted.filter(
        (s) => s.unreadCount > 0 || this.spaceHasUnreadMention(s) || s.projectId === openProjectId
      );
    }
    if (this.spaceFilter === 'mentions') {
      const openProjectId = this.findProjectIdForSelectedThread();
      return sorted.filter((s) => this.spaceHasUnreadMention(s) || s.projectId === openProjectId);
    }
    return sorted;
  }

  /** The space containing the currently selected thread, if any. */
  private findProjectIdForSelectedThread(): string | null {
    if (!this.selectedKey) return null;
    if (this.selectedProjectId) return this.selectedProjectId;
    for (const [projectId, threads] of this.threadsBySpace) {
      if (threads.some((t) => t.id === this.selectedKey)) return projectId;
    }
    return null;
  }

  /**
   * Whether a thread counts as unread for the rail's filter — the same
   * definition the dots and space rollup use: a muted thread never counts,
   * mention or not.
   */
  private isThreadUnreadForFilter(thread: ChatSpaceThread): boolean {
    return !thread.muted && (thread.hasUnread || thread.hasUnreadMention);
  }

  /**
   * Threads to show within a shown space under the current filter. The
   * open conversation is always kept, even once read, so the user reading
   * it (or auto-advance marking it read) does not pull it out from under
   * them; every other thread is held to the unread/mentions definition above.
   */
  private getVisibleThreads(threads: ChatSpaceThread[]): ChatSpaceThread[] {
    if (this.spaceFilter === 'mentions') {
      return threads.filter((t) => t.id === this.selectedKey || (!t.muted && t.hasUnreadMention));
    }
    if (this.spaceFilter !== 'unread') return threads;
    return threads.filter((t) => t.id === this.selectedKey || this.isThreadUnreadForFilter(t));
  }

  private renderSpaces() {
    if (this.spaceFilter === 'starred') return this.renderStarred();
    const filtered = this.getFilteredSpaces();
    if (this.spaceFilter === 'mentions') {
      if (filtered.length === 0) {
        const pendingMentionCheck = this.spaces.some(
          (s) =>
            (s.unreadCount > 0 || s.hasUnreadMention) &&
            !this.threadsBySpace.has(s.projectId) &&
            this.loadingThreads.has(s.projectId)
        );
        if (pendingMentionCheck) {
          return html`<div class="loading-state" role="status">
            <sl-spinner></sl-spinner>
          </div>`;
        }
        return html`<div class="loading-state" style="font-size: var(--chat-fs-md)">
          No unread mentions
        </div>`;
      }
      return filtered.map((space) => this.renderSpace(space));
    }
    if (this.spaceFilter === 'unread') {
      const dmRows = railUnreadDMs(this.dms, this.selectedKey);
      if (filtered.length === 0 && dmRows.length === 0) {
        return html`<div class="loading-state" style="font-size: var(--chat-fs-md)">
          All caught up!
        </div>`;
      }
      return html`${this.renderUnreadDMs(dmRows)}${filtered.map((space) => this.renderSpace(space))}`;
    }
    if (filtered.length === 0) {
      return html`<div class="loading-state" style="font-size: var(--chat-fs-md)">
        No spaces available
      </div>`;
    }
    return filtered.map((space) => this.renderSpace(space));
  }

  /** DM section header actions menu (shown only when `hub.conversation_lifecycle` is enabled). */
  private renderDMHeaderMenu() {
    return html`
      <sl-dropdown>
        <sl-icon-button
          slot="trigger"
          name="three-dots-vertical"
          label="Direct messages actions"
          data-dm-header-menu-btn
        ></sl-icon-button>
        <sl-menu
          @sl-select=${(e: Event) => {
            const detail = (e as CustomEvent<{ item?: HTMLElement }>).detail;
            if (detail?.item?.getAttribute('value') === 'bulk-cleanup') {
              this.openBulkCleanup('direct');
            }
          }}
        >
          <sl-menu-item value="bulk-cleanup" data-bulk-cleanup-menu-item>
            <sl-icon slot="prefix" name="clock-history" aria-hidden="true"></sl-icon>
            Clean up inactive conversations…
          </sl-menu-item>
        </sl-menu>
      </sl-dropdown>
    `;
  }

  /**
   * The Unread DMs section, shown under the Unread filter: every DM the
   * unread badge counts, whatever space its peer is in (or none, for a
   * deleted agent), plus the open DM. The badge's number is the space
   * badges plus this section's count.
   */
  private renderUnreadDMs(rows: ChatRailDM[]) {
    if (rows.length === 0) return nothing;
    const unread = rows.filter((r) => r.unread).length;
    const lifecycleOn = conversationLifecycleEnabled();
    return html`
      <div class="space-section dm-section">
        <div class="space-header dm-header">
          <span class="space-name">Direct messages</span>
          <div class="space-actions" @click=${(e: Event) => e.stopPropagation()}>
            ${unread > 0 ? html`<span class="unread-badge">${unread}</span>` : nothing}
            ${lifecycleOn
              ? this.renderDMHeaderMenu()
              : html`<span class="menu-spacer" aria-hidden="true" inert>
                  <sl-icon-button name="three-dots-vertical" tabindex="-1"></sl-icon-button>
                </span>`}
          </div>
        </div>
        <div class="thread-list">
          ${rows.map(
            (dm) => html`
              <div
                class="thread-item dm-item ${dm.conversationKey === this.selectedKey
                  ? 'selected'
                  : ''}"
                role="button"
                tabindex="0"
                aria-label=${dmRowLabel(dm)}
                aria-current=${dm.conversationKey === this.selectedKey ? 'true' : nothing}
                data-dm-key=${dm.conversationKey}
                @click=${() => this.handleDMClick(dm)}
                @keydown=${(e: KeyboardEvent) => this.handleDMKeydown(e, dm)}
                @pointerdown=${lifecycleOn
                  ? (e: PointerEvent): void =>
                      this.longPress.pointerDown(e, (at) => this.openDMMenu(dm, at))
                  : nothing}
                @contextmenu=${lifecycleOn
                  ? (e: MouseEvent) => this.handleDMContextMenu(e, dm)
                  : nothing}
              >
                <sl-icon
                  class="dm-icon"
                  name=${dm.peerKind === 'agent' ? 'robot' : 'person'}
                ></sl-icon>
                <span class="thread-name ${dm.unread ? 'unread' : ''}">${dm.displayName}</span>
                ${dm.unread ? html`<span class="unread-dot"></span>` : nothing}
                ${lifecycleOn
                  ? html`<button
                      type="button"
                      class="row-menu-btn"
                      data-dm-menu-btn
                      aria-label=${`Actions for ${dm.displayName}`}
                      @click=${(e: MouseEvent) => this.openDMMenuFromButton(e, dm)}
                    >
                      <sl-icon name="three-dots-vertical" aria-hidden="true"></sl-icon>
                    </button>`
                  : nothing}
              </div>
            `
          )}
        </div>
      </div>
    `;
  }

  /**
   * The Starred rail: the DMs section and project headings of the
   * conversations with the user's stars, from the hub's endpoint. Loading,
   * a retryable error, a continuation (more rows, or more to scan) and the
   * empty collection are distinct states.
   */
  private renderStarred() {
    void this.starredVersion;
    const st = this.starred;
    if (st.status === 'idle' || st.status === 'loading') {
      return html`<div class="loading-state" role="status">
        <sl-spinner></sl-spinner><span class="sr-only">Loading starred conversations</span>
      </div>`;
    }
    if (st.status === 'error') {
      return html`<div class="starred-state" role="alert">
        <p>Couldn’t load starred conversations.</p>
        <sl-button size="small" @click=${() => void this.starred.refresh()}>Retry</sl-button>
      </div>`;
    }
    if (st.rows.length === 0 && !st.nextCursor) {
      return html`<div class="starred-state starred-empty">
        <p class="starred-empty-title">No starred conversations yet</p>
        <p>
          Choose <strong>Star message</strong> in a message’s menu to save it. Its conversation
          appears here.
        </p>
      </div>`;
    }
    const groups = groupStarredRows(st.rows, st.sort, {
      byName: (a, b, ai, bi) => this.compareByName(a, b, ai, bi),
      byActivity: (a, b, ai, bi) => this.compareByActivity(a, b, ai, bi),
    });
    const spaces = new Map(this.spaces.map((sp) => [sp.projectId, sp]));
    return html`
      ${st.error
        ? html`<div class="starred-state starred-refresh-error" role="alert">
            <span>Couldn’t refresh starred conversations.</span>
            <sl-button size="small" variant="text" @click=${() => void this.starred.refresh()}
              >Retry</sl-button
            >
          </div>`
        : nothing}
      ${groups.dms.length > 0
        ? html`<div class="space-section dm-section">
            <div class="space-header dm-header">
              <span class="space-name">Direct messages</span>
              ${conversationLifecycleEnabled()
                ? html`<div class="space-actions" @click=${(e: Event) => e.stopPropagation()}>
                    ${this.renderDMHeaderMenu()}
                  </div>`
                : nothing}
            </div>
            <div class="thread-list">${groups.dms.map((row) => this.renderStarredDM(row))}</div>
          </div>`
        : nothing}
      ${groups.projects.map((p) => {
        const space = spaces.get(p.projectId);
        return html`<div class="space-section" data-starred-project=${p.projectId}>
          <div class="space-header starred-project-header">
            ${space?.emoji ? html`<span class="space-emoji">${space.emoji}</span>` : nothing}
            <span class="space-name">${space?.projectName || p.projectName}</span>
          </div>
          <div class="thread-list">
            ${p.rows.map((row) => this.renderStarredThread(row, space?.projectSlug ?? ''))}
          </div>
        </div>`;
      })}
      ${st.rows.length === 0
        ? html`<div class="starred-state" role="status">No starred conversations found yet.</div>`
        : nothing}
      ${st.nextCursor ? this.renderStarredMore() : nothing}
    `;
  }

  private renderStarredMore() {
    const st = this.starred;
    if (st.moreStatus === 'error') {
      return html`<div class="starred-more" role="alert">
        <span>Couldn’t load more conversations.</span>
        <sl-button size="small" @click=${() => void this.loadMoreStarred()}>Retry</sl-button>
      </div>`;
    }
    return html`<div class="starred-more">
      <sl-button
        size="small"
        ?loading=${st.moreStatus === 'loading'}
        @click=${() => void this.loadMoreStarred()}
        >Load more conversations</sl-button
      >
    </div>`;
  }

  /**
   * Load the next Starred page, keeping the first visible row where it was:
   * rows of the new page can be grouped above it.
   */
  private async loadMoreStarred(): Promise<void> {
    const body = this.shadowRoot?.querySelector<HTMLElement>('.rail-body');
    let anchorKey = '';
    let anchorTop = 0;
    if (body) {
      const top = body.getBoundingClientRect().top;
      for (const el of body.querySelectorAll<HTMLElement>('[data-starred-key]')) {
        const r = el.getBoundingClientRect();
        if (r.bottom > top) {
          anchorKey = el.dataset.starredKey ?? '';
          anchorTop = r.top;
          break;
        }
      }
    }
    await this.starred.loadMore();
    await this.updateComplete;
    if (!body || !anchorKey) return;
    const el = [...body.querySelectorAll<HTMLElement>('[data-starred-key]')].find(
      (e) => e.dataset.starredKey === anchorKey
    );
    if (el) body.scrollTop += el.getBoundingClientRect().top - anchorTop;
  }

  private renderStarredThread(row: StarredConversationRow, projectSlug: string) {
    const selected = row.conversationKey === this.selectedKey;
    const projectId = row.projectId ?? '';
    // The thread's existing menu, when the rail has loaded the thread (no
    // conversation-wide star action is added).
    const known = this.threadsBySpace.get(projectId)?.find((t) => t.id === row.conversationKey);
    return html`<div
      class="thread-item ${selected ? 'selected' : ''}"
      role="button"
      tabindex="0"
      aria-current=${selected ? 'true' : nothing}
      data-starred-key=${row.conversationKey}
      @click=${() => this.handleStarredThreadClick(row, projectSlug)}
      @keydown=${(e: KeyboardEvent) => {
        if (e.key !== 'Enter' && e.key !== ' ') return;
        e.preventDefault();
        this.handleStarredThreadClick(row, projectSlug);
      }}
      @pointerdown=${known
        ? (e: PointerEvent): void =>
            this.longPress.pointerDown(e, (at) => this.openThreadMenu(known, projectId, at))
        : nothing}
      @contextmenu=${known
        ? (e: MouseEvent) => this.handleContextMenu(e, known, projectId)
        : nothing}
    >
      <span class="hash">#</span>
      <span class="thread-name">${row.conversationName}</span>
    </div>`;
  }

  private resolveStarredDM(row: StarredConversationRow): { dm: ChatRailDM; archived: boolean } {
    const active = this.dms.find((d) => d.conversationKey === row.conversationKey);
    if (active) return { dm: dmEntryToRailDM(active), archived: false };
    const archived = this.archivedDMs.find((d) => d.conversationKey === row.conversationKey);
    if (archived) return { dm: dmEntryToRailDM(archived, false), archived: true };
    const peer = dmKeyPeer(row.conversationKey, this.currentUserId);
    return {
      dm: {
        conversationKey: row.conversationKey,
        peerId: peer?.id ?? '',
        peerKind: peer?.kind === 'agent' ? 'agent' : 'user',
        displayName: row.conversationName,
        unread: false,
      },
      archived: false,
    };
  }

  private renderStarredDM(row: StarredConversationRow) {
    const selected = row.conversationKey === this.selectedKey;
    const peer = dmKeyPeer(row.conversationKey, this.currentUserId);
    const who = peer?.kind === 'agent' ? 'agent' : 'user';
    const lifecycleOn = conversationLifecycleEnabled();
    const resolved = lifecycleOn ? this.resolveStarredDM(row) : null;
    return html`<div
      class="thread-item dm-item ${selected ? 'selected' : ''}"
      role="button"
      tabindex="0"
      aria-label=${`Direct message with ${who} ${row.conversationName}`}
      aria-current=${selected ? 'true' : nothing}
      data-starred-key=${row.conversationKey}
      data-dm-key=${row.conversationKey}
      @click=${() => this.handleStarredDMClick(row)}
      @keydown=${(e: KeyboardEvent) => {
        if (e.target !== e.currentTarget) return;
        if (e.key !== 'Enter' && e.key !== ' ') return;
        e.preventDefault();
        this.handleStarredDMClick(row);
      }}
      @pointerdown=${resolved
        ? (e: PointerEvent): void =>
            this.longPress.pointerDown(e, (at) =>
              this.openDMMenu(resolved.dm, at, resolved.archived)
            )
        : nothing}
      @contextmenu=${resolved
        ? (e: MouseEvent) => this.handleDMContextMenu(e, resolved.dm, resolved.archived)
        : nothing}
    >
      <sl-icon class="dm-icon" name=${peer?.kind === 'agent' ? 'robot' : 'person'}></sl-icon>
      <span class="thread-name">${row.conversationName}</span>
      ${resolved
        ? html`<button
            type="button"
            class="row-menu-btn"
            data-dm-menu-btn
            aria-label=${`Actions for ${row.conversationName}`}
            @click=${(e: MouseEvent) =>
              this.openDMMenuFromButton(e, resolved.dm, resolved.archived)}
          >
            <sl-icon name="three-dots-vertical" aria-hidden="true"></sl-icon>
          </button>`
        : nothing}
    </div>`;
  }

  /** Collapsed Archived disclosure at the bottom of the rail (hub.conversation_lifecycle). */
  private renderArchivedSection() {
    if (!conversationLifecycleEnabled()) return nothing;
    const spaceId = this.currentArchivedSpaceId();
    const archivedThreads = spaceId ? (this.archivedThreadsBySpace.get(spaceId) ?? []) : [];
    const archivedDMList = this.archivedDMs.map((d) => dmEntryToRailDM(d, false));
    const hasAny = archivedDMList.length > 0 || archivedThreads.length > 0;
    return html`
      <div class="archived-section" data-archived-section>
        <button
          type="button"
          class="archived-toggle"
          data-archived-toggle
          aria-expanded=${this.archivedExpanded ? 'true' : 'false'}
          @click=${() => this.toggleArchivedSection()}
        >
          <sl-icon
            name="chevron-down"
            class="chevron ${this.archivedExpanded ? '' : 'collapsed'}"
            aria-hidden="true"
          ></sl-icon>
          <sl-icon name="archive" aria-hidden="true"></sl-icon>
          <span>Archived</span>
        </button>
        ${this.archivedExpanded
          ? html`
              <div class="archived-content" data-archived-content>
                ${this.archivedLoading
                  ? html`<div class="threads-loading" role="status">
                      <sl-spinner aria-hidden="true"></sl-spinner>
                      <span class="sr-only">Loading archived conversations</span>
                    </div>`
                  : this.archivedError
                    ? html`<div class="archived-error" role="alert">
                        <span>Couldn’t load archived conversations.</span>
                        <sl-button
                          size="small"
                          variant="text"
                          @click=${() => void this.loadArchived(true)}
                          >Retry</sl-button
                        >
                      </div>`
                    : !hasAny
                      ? html`<div class="archived-empty">No archived conversations</div>`
                      : html`
                          ${archivedDMList.length > 0
                            ? html`
                                <div class="archived-subheading">Direct messages</div>
                                <div class="thread-list">
                                  ${archivedDMList.map(
                                    (dm) => html`
                                      <div
                                        class="thread-item dm-item archived-item ${dm.conversationKey ===
                                        this.selectedKey
                                          ? 'selected'
                                          : ''}"
                                        role="button"
                                        tabindex="0"
                                        aria-label=${dmRowLabel(dm)}
                                        aria-current=${dm.conversationKey === this.selectedKey
                                          ? 'true'
                                          : nothing}
                                        data-archived-dm-key=${dm.conversationKey}
                                        data-dm-key=${dm.conversationKey}
                                        @click=${() => this.handleDMClick(dm)}
                                        @keydown=${(e: KeyboardEvent) =>
                                          this.handleDMKeydown(e, dm)}
                                        @pointerdown=${(e: PointerEvent): void =>
                                          this.longPress.pointerDown(e, (at) =>
                                            this.openDMMenu(dm, at, true)
                                          )}
                                        @contextmenu=${(e: MouseEvent) =>
                                          this.handleDMContextMenu(e, dm, true)}
                                      >
                                        <sl-icon
                                          class="dm-icon"
                                          name=${dm.peerKind === 'agent' ? 'robot' : 'person'}
                                        ></sl-icon>
                                        <span class="thread-name">${dm.displayName}</span>
                                        <button
                                          type="button"
                                          class="row-menu-btn"
                                          data-dm-menu-btn
                                          aria-label=${`Actions for ${dm.displayName}`}
                                          @click=${(e: MouseEvent) =>
                                            this.openDMMenuFromButton(e, dm, true)}
                                        >
                                          <sl-icon
                                            name="three-dots-vertical"
                                            aria-hidden="true"
                                          ></sl-icon>
                                        </button>
                                      </div>
                                    `
                                  )}
                                </div>
                              `
                            : nothing}
                          ${archivedThreads.length > 0 && spaceId
                            ? html`
                                <div class="archived-subheading">Threads</div>
                                <div class="thread-list">
                                  ${archivedThreads.map(
                                    (thread) => html`
                                      <div
                                        class="thread-item archived-item ${thread.id ===
                                        this.selectedKey
                                          ? 'selected'
                                          : ''}"
                                        role="button"
                                        tabindex="0"
                                        aria-current=${thread.id === this.selectedKey
                                          ? 'true'
                                          : nothing}
                                        data-archived-thread-id=${thread.id}
                                        @click=${() => this.handleThreadClick(thread, spaceId)}
                                        @keydown=${(e: KeyboardEvent) => {
                                          if (e.target !== e.currentTarget) return;
                                          if (e.key !== 'Enter' && e.key !== ' ') return;
                                          e.preventDefault();
                                          this.handleThreadClick(thread, spaceId);
                                        }}
                                        @pointerdown=${(e: PointerEvent): void =>
                                          this.longPress.pointerDown(e, (at) =>
                                            this.openThreadMenu(thread, spaceId, at, true)
                                          )}
                                        @contextmenu=${(e: MouseEvent) =>
                                          this.handleContextMenu(e, thread, spaceId, true)}
                                      >
                                        <span class="hash">#</span>
                                        <span class="thread-name">${thread.name}</span>
                                        <button
                                          type="button"
                                          class="row-menu-btn"
                                          data-thread-menu-btn
                                          aria-label=${`Actions for #${thread.name}`}
                                          @click=${(e: MouseEvent) =>
                                            this.openThreadMenuFromButton(e, thread, spaceId, true)}
                                        >
                                          <sl-icon
                                            name="three-dots-vertical"
                                            aria-hidden="true"
                                          ></sl-icon>
                                        </button>
                                      </div>
                                    `
                                  )}
                                </div>
                              `
                            : nothing}
                        `}
              </div>
            `
          : nothing}
      </div>
    `;
  }

  /** A Starred thread row opens the conversation's starred-only center. */
  private handleStarredThreadClick(row: StarredConversationRow, projectSlug: string): void {
    const known = this.threadsBySpace
      .get(row.projectId ?? '')
      ?.find((t) => t.id === row.conversationKey);
    this.dispatchEvent(
      new CustomEvent<ThreadSelectDetail>('thread-select', {
        detail: {
          conversationKey: row.conversationKey,
          projectId: row.projectId ?? '',
          projectSlug,
          threadName: row.conversationName,
          defaultAgent: known?.defaultAgent ?? '',
          messageFilter: 'starred',
        },
        bubbles: true,
        composed: true,
      })
    );
  }

  /** A Starred DM row opens the DM's starred-only center. */
  private handleStarredDMClick(row: StarredConversationRow): void {
    const peer = dmKeyPeer(row.conversationKey, this.currentUserId);
    if (!peer) return;
    this.dispatchEvent(
      new CustomEvent<DMSelectDetail>('dm-select', {
        detail: {
          conversationKey: row.conversationKey,
          peerId: peer.id,
          peerKind: peer.kind,
          displayName: row.conversationName,
          messageFilter: 'starred',
        },
        bubbles: true,
        composed: true,
      })
    );
  }

  /** Enter or Space on a focused DM row opens it, as a click does. */
  private handleDMKeydown(e: KeyboardEvent, dm: ChatRailDM): void {
    if (e.target !== e.currentTarget) return;
    if (e.key !== 'Enter' && e.key !== ' ') return;
    e.preventDefault();
    this.handleDMClick(dm);
  }

  private handleDMClick(dm: ChatRailDM): void {
    const detail: DMSelectDetail = {
      conversationKey: dm.conversationKey,
      peerId: dm.peerId,
      peerKind: dm.peerKind,
      displayName: dm.displayName,
    };
    if (dm.conversationId) detail.conversationId = dm.conversationId;
    if (dm.archivedAt) detail.archivedAt = dm.archivedAt;
    this.dispatchEvent(
      new CustomEvent<DMSelectDetail>('dm-select', {
        detail,
        bubbles: true,
        composed: true,
      })
    );
  }

  private renderSpace(space: ChatSpace) {
    const isCollapsed = this.collapsedSpaces.has(space.projectId);
    const threads = this.getSortedThreads(space.projectId);
    const hasUnread = this.spaceHasUnread(space);

    return html`
      <div class="space-section">
        <div
          class="space-header ${this.draggingSpaceId === space.projectId ? 'dragging' : ''} ${this
            .dragOverSpaceId === space.projectId && this.draggingSpaceId !== space.projectId
            ? 'drag-over'
            : ''}"
          draggable=${this.touchPrimary.isTouch ? nothing : 'true'}
          @dragstart=${(e: DragEvent): void => this.handleSpaceDragStart(e, space.projectId)}
          @dragover=${(e: DragEvent): void => this.handleSpaceDragOver(e, space.projectId)}
          @drop=${(e: DragEvent): void => void this.handleSpaceDrop(e, space.projectId)}
          @dragend=${(): void => this.handleSpaceDragEnd()}
          @click=${() =>
            isCollapsed
              ? this.handleCollapsedSpaceClick(space)
              : this.handleSpaceHeaderClick(space)}
        >
          <sl-icon name="chevron-down" class="chevron ${isCollapsed ? 'collapsed' : ''}"></sl-icon>
          ${space.emoji ? html`<span class="space-emoji">${space.emoji}</span>` : nothing}
          <span class="space-name">${space.projectName}</span>
          <div class="space-actions" @click=${(e: Event) => e.stopPropagation()}>
            ${space.unreadCount > 0
              ? html`<span class="unread-badge ${this.spaceFilter === 'mentions' ? 'mentions' : ''}"
                  >${space.unreadCount}</span
                >`
              : nothing}
            <sl-dropdown>
              <sl-icon-button
                slot="trigger"
                name="three-dots-vertical"
                label="Space actions"
              ></sl-icon-button>
              <sl-menu
                @sl-select=${(e: Event) => {
                  const detail = (e as CustomEvent<{ item?: HTMLElement }>).detail;
                  const value = detail?.item?.getAttribute('value');
                  if (value === 'new-thread') {
                    this.startCreateThread(space.projectId);
                  } else if (value === 'new-group') {
                    this.startGroupNameInput(space.projectId, {});
                  } else if (value === 'mark-space-read') {
                    if (this.spaceHasUnread(space)) {
                      void this.handleMarkSpaceRead(space.projectId);
                    }
                  } else if (value === 'set-emoji') {
                    this.openEmojiPicker(space.projectId);
                  } else if (value === 'move-up') {
                    void this.moveSpace(space.projectId, -1);
                  } else if (value === 'move-down') {
                    void this.moveSpace(space.projectId, 1);
                  } else if (value === 'bulk-cleanup') {
                    this.openBulkCleanup('group', space.projectId, space.projectName);
                  }
                }}
              >
                <sl-menu-item value="new-thread">
                  <sl-icon slot="prefix" name="plus-lg"></sl-icon>
                  New thread
                </sl-menu-item>
                <sl-menu-item value="new-group">
                  <sl-icon slot="prefix" name="folder-plus"></sl-icon>
                  New thread group
                </sl-menu-item>
                <sl-menu-item
                  class="mark-space-read"
                  value="mark-space-read"
                  ?disabled=${!hasUnread}
                >
                  <sl-icon slot="prefix" name="check-lg" aria-hidden="true"></sl-icon>
                  Mark all as read
                </sl-menu-item>
                <sl-menu-item value="set-emoji">
                  <sl-icon slot="prefix" name="emoji-smile"></sl-icon>
                  Set emoji
                </sl-menu-item>
                <sl-menu-item
                  class="move-up"
                  value="move-up"
                  ?disabled=${this.isSpaceAtEdge(space.projectId, 'first')}
                >
                  <sl-icon slot="prefix" name="arrow-up"></sl-icon>
                  Move up
                </sl-menu-item>
                <sl-menu-item
                  class="move-down"
                  value="move-down"
                  ?disabled=${this.isSpaceAtEdge(space.projectId, 'last')}
                >
                  <sl-icon slot="prefix" name="arrow-down"></sl-icon>
                  Move down
                </sl-menu-item>
                ${conversationLifecycleEnabled()
                  ? html`
                      <sl-divider></sl-divider>
                      <sl-menu-item value="bulk-cleanup" data-bulk-cleanup-menu-item>
                        <sl-icon slot="prefix" name="clock-history" aria-hidden="true"></sl-icon>
                        Clean up inactive conversations…
                      </sl-menu-item>
                    `
                  : nothing}
              </sl-menu>
            </sl-dropdown>
          </div>
        </div>
        ${!isCollapsed
          ? html`
              <div
                class="thread-list"
                aria-busy=${this.loadingThreads.has(space.projectId) ? 'true' : 'false'}
              >
                ${this.creatingThread === space.projectId
                  ? this.renderCreateThread(space.projectId)
                  : nothing}
                ${this.loadingThreads.has(space.projectId) &&
                !this.threadsBySpace.has(space.projectId)
                  ? html`<div class="threads-loading" role="status">
                      <sl-spinner aria-hidden="true"></sl-spinner>
                      <span class="sr-only">Loading threads for ${space.projectName}</span>
                    </div>`
                  : this.renderThreadList(threads, space.projectId)}
              </div>
            `
          : nothing}
      </div>
    `;
  }

  /**
   * Render the thread list for a space. Groups and ungrouped threads are
   * co-mingled in a single ordered list — no separate "THREADS" heading.
   */
  private renderThreadList(threads: ChatSpaceThread[], projectId: string) {
    const visibleThreads = this.getVisibleThreads(threads);
    const groups = this.getGroups(projectId);
    if (groups.length === 0) {
      // No groups — render flat list, but still show group-name input if active
      return html`
        ${visibleThreads.map((t) => this.renderThread(t, projectId))}
        ${this.groupNameInput?.projectId === projectId ? this.renderGroupNameInput() : nothing}
      `;
    }

    // Build lookups. threadMap is built from the filtered list, so a group
    // whose threads are all filtered out resolves to zero members below —
    // that is what lets the unread filter hide it without a separate check.
    const threadMap = new Map(visibleThreads.map((t) => [t.id, t]));

    // #general threads always come first
    const generalThreads = visibleThreads.filter((t) => t.isGeneral);

    // Build and sort the unified item list: ungrouped non-general threads,
    // plus each group as a single entry — see `topLevelRailItems` and
    // `sortTopLevelItems`.
    const items = this.sortTopLevelItems(
      projectId,
      this.topLevelRailItems(projectId, visibleThreads),
      threadMap
    );

    return html`
      ${generalThreads.map((t) => this.renderThread(t, projectId))}
      ${items.map((item) => {
        if (item.kind === 'thread') {
          return this.renderThread(item.thread, projectId);
        }
        const group = item.group;
        // Alpha/activity apply within group membership too, unless this
        // space has an explicit snapshot (see `hasExplicitOrder`).
        const groupThreads = this.orderGroupMembers(projectId, group, threadMap);
        // Under the unread filter, a group left with no visible threads
        // (empty, or every member read) is noise — hide it entirely rather
        // than showing a bare "(0)" header.
        if (this.isUnreadMode() && groupThreads.length === 0) {
          return nothing;
        }
        const collapsed =
          this.collapsedGroups.has(group.id) && group.id !== this.autoExpandedGroupId;
        // prettier-ignore
        return html`
          <div
            class="thread-group-header ${this.dragOverGroupId === group.id ? 'drag-over' : ''}"
            @click=${() => this.toggleGroupCollapse(group.id)}
            @dragover=${(e: DragEvent) => this.handleGroupDragOver(e, group.id)}
            @drop=${(e: DragEvent) => void this.handleGroupDrop(e, group.id, projectId)}
            @pointerdown=${(e: PointerEvent): void =>
              this.longPress.pointerDown(e, (at) => this.openGroupMenu(group, projectId, at))}
            @contextmenu=${(e: MouseEvent): void => {
              if (this.longPress.contextMenu(e)) return;
              e.preventDefault();
              e.stopPropagation();
              this.openGroupMenu(group, projectId, { x: e.clientX, y: e.clientY });
            }}
          >
            <sl-icon name="chevron-down" class="chevron ${collapsed ? 'collapsed' : ''}"></sl-icon>
            <span class="group-name">${group.name}</span>
            <span class="group-count">(${groupThreads.length})</span>
          </div>
          ${
            !collapsed
              ? html`<div class="thread-group">
                  ${groupThreads.map((t) => this.renderThread(t, projectId))}
                </div>`
              : nothing
          }
        `;
      })}
      ${this.groupNameInput?.projectId === projectId ? this.renderGroupNameInput() : nothing}
    `;
  }

  /** Render inline input for creating or renaming a group. */
  private renderGroupNameInput() {
    if (!this.groupNameInput) return nothing;
    return html`
      <div class="group-name-input">
        <sl-input
          size="small"
          placeholder="Group name"
          .value=${this.groupNameInput.value}
          @sl-input=${(e: Event) => {
            if (this.groupNameInput) {
              this.groupNameInput = {
                ...this.groupNameInput,
                value: (e.target as HTMLInputElement).value,
              };
            }
          }}
          @keydown=${(e: KeyboardEvent) => {
            if (e.key === 'Enter') {
              e.preventDefault();
              void this.submitGroupNameInput();
            }
            if (e.key === 'Escape') {
              this.groupNameInput = null;
            }
          }}
          @sl-blur=${() => void this.submitGroupNameInput()}
        ></sl-input>
      </div>
    `;
  }

  /** Show a context menu for a group header. Reuses the same context-menu position mechanism. */
  @state() private groupContextMenuTarget: {
    group: ThreadGroup;
    projectId: string;
  } | null = null;

  private openGroupMenu(group: ThreadGroup, projectId: string, at: LongPressPoint): void {
    this.contextMenuTarget = null;
    this.groupContextMenuTarget = { group, projectId };
    this.contextMenuPos = at;
    this.menuAsSheet = shouldUseMenuSheet();
    if (!this.menuAsSheet) this.menuFocus.opened();
  }

  /**
   * Render one thread row. The trailing badge is a single choice, not two: a
   * muted thread shows the bell and deliberately does not advertise its unread
   * state with a dot, so mute is the first branch of one chain.
   */
  private renderThread(thread: ChatSpaceThread, projectId: string) {
    const isSelected = thread.id === this.selectedKey;

    if (this.renamingThread === thread.id) {
      return html`
        <div class="thread-item">
          <span class="hash">#</span>
          <sl-input
            class="rename-input"
            size="small"
            .value=${this.renameValue}
            @sl-input=${(e: Event) => {
              this.renameValue = (e.target as HTMLInputElement).value;
            }}
            @keydown=${(e: KeyboardEvent) => {
              if (e.key === 'Enter') {
                e.preventDefault();
                void this.submitRename(projectId);
              }
              if (e.key === 'Escape') {
                this.renamingThread = null;
              }
            }}
            @sl-blur=${() => void this.submitRename(projectId)}
          ></sl-input>
        </div>
      `;
    }

    // Every thread is draggable except #general; dragging gives its space an
    // explicit order regardless of the active sort mode. Not on a touch
    // device, where a press-and-hold opens the thread's menu instead.
    const isDraggable = !thread.isGeneral && !this.touchPrimary.isTouch;
    const isDragging = this.draggingThreadId === thread.id;
    const isDragOver = this.dragOverThreadId === thread.id && this.draggingThreadId !== thread.id;

    return html`
      <div
        class="thread-item ${isSelected ? 'selected' : ''} ${isDragging
          ? 'dragging'
          : ''} ${isDragOver ? 'drag-over' : ''}"
        draggable=${isDraggable ? 'true' : nothing}
        @dragstart=${isDraggable
          ? (e: DragEvent) => this.handleThreadDragStart(e, thread.id)
          : nothing}
        @dragover=${isDraggable
          ? (e: DragEvent) => this.handleThreadDragOver(e, thread.id)
          : nothing}
        @drop=${isDraggable
          ? (e: DragEvent) => void this.handleThreadDrop(e, thread.id, projectId)
          : nothing}
        @dragend=${isDraggable ? () => this.handleThreadDragEnd() : nothing}
        @click=${() => this.handleThreadClick(thread, projectId)}
        @pointerdown=${(e: PointerEvent): void =>
          this.longPress.pointerDown(e, (at) => this.openThreadMenu(thread, projectId, at))}
        @contextmenu=${(e: MouseEvent) => this.handleContextMenu(e, thread, projectId)}
      >
        <span class="hash">#</span>
        <span class="thread-name ${!thread.muted && thread.hasUnread ? 'unread' : ''}"
          >${thread.name}</span
        >
        ${thread.pinned ? html`<sl-icon name="star-fill" class="pin-icon"></sl-icon>` : nothing}
        ${thread.muted
          ? html`<sl-icon name="bell-slash" class="mute-icon" title="Muted"></sl-icon>`
          : thread.hasUnreadMention
            ? html`<span class="mention-dot"></span>`
            : thread.hasUnread
              ? html`<span class="unread-dot"></span>`
              : nothing}
      </div>
    `;
  }

  private renderCreateThread(projectId: string) {
    return html`
      <div class="create-thread">
        <span class="hash" style="color: var(--scion-text-muted)">#</span>
        <sl-input
          size="small"
          placeholder="thread-name"
          .value=${this.newThreadName}
          @sl-input=${(e: Event) => {
            this.newThreadName = (e.target as HTMLInputElement).value;
          }}
          @keydown=${(e: KeyboardEvent) => {
            if (e.key === 'Enter') {
              e.preventDefault();
              void this.submitCreateThread(projectId);
            }
            if (e.key === 'Escape') {
              this.cancelCreateThread();
            }
          }}
          @sl-blur=${() => {
            if (!this.newThreadName.trim()) this.cancelCreateThread();
          }}
          style="flex: 1"
        ></sl-input>
      </div>
    `;
  }

  /** Curated emoji set for the space emoji picker. */
  private static readonly EMOJI_LIST = [
    '🚀',
    '⚡',
    '🔥',
    '⭐',
    '💡',
    '🎯',
    '🔧',
    '⚙️',
    '🌐',
    '🛡️',
    '📦',
    '🧪',
    '🔬',
    '📊',
    '📈',
    '🏗️',
    '🎨',
    '✨',
    '💎',
    '🔑',
    '🏠',
    '📚',
    '🗂️',
    '💬',
    '🤖',
    '🧠',
    '🎮',
    '🌱',
    '🌊',
    '☁️',
    '🔒',
    '📡',
    '🎵',
    '❤️',
    '🐛',
    '🦊',
    '🐍',
    '🦀',
    '🐳',
    '🦅',
  ];

  private renderEmojiPicker() {
    const space = this.spaces.find((s) => s.projectId === this.emojiPickerSpaceId);
    if (!space) return nothing;

    return html`
      <sl-dialog
        label="Set emoji for ${space.projectName}"
        open
        @sl-after-hide=${(e: Event) => {
          if (e.target !== e.currentTarget) return;
          this.closeEmojiPicker();
        }}
      >
        <div class="emoji-grid">
          ${ScionChatSpaceRail.EMOJI_LIST.map(
            (emoji) => html`
              <button @click=${() => void this.selectEmoji(emoji)} title=${emoji}>${emoji}</button>
            `
          )}
        </div>
        <sl-button
          slot="footer"
          variant="text"
          size="small"
          @click=${() => void this.selectEmoji('')}
          >Remove emoji</sl-button
        >
        <sl-button
          slot="footer"
          variant="default"
          size="small"
          @click=${() => this.closeEmojiPicker()}
          >Cancel</sl-button
        >
      </sl-dialog>
    `;
  }

  /** The actions of a thread row's menu, shared by the popup and the sheet. */
  private threadMenuActions(
    thread: ChatSpaceThread,
    projectId: string,
    archived = false
  ): MenuAction[] {
    if (archived && conversationLifecycleEnabled()) {
      return [
        {
          id: 'unarchive',
          label: 'Unarchive',
          icon: 'arrow-counterclockwise',
          disabled: !thread.conversationId,
          run: () => void this.handleUnarchiveThread(thread, projectId),
        },
        {
          id: 'copy-markdown',
          label: 'Copy as Markdown',
          icon: 'file-earmark-text',
          run: () => void this.handleExportThread(thread),
        },
        {
          id: 'download-markdown',
          label: 'Download as Markdown',
          icon: 'download',
          run: () => void this.handleDownloadThread(thread),
        },
        {
          id: 'delete',
          label: 'Delete',
          icon: 'trash',
          destructive: true,
          run: () => void this.handleDeleteThread(thread, projectId),
        },
      ];
    }
    const actions: MenuAction[] = [
      {
        id: 'mark-read',
        label: 'Mark as read',
        icon: 'check-circle',
        run: () => void this.handleMarkRead(thread, projectId),
      },
    ];
    // Unread is not tracked in a space whose project the user is not a
    // member of, so there is nothing to mark unread there.
    if (!thread.hasUnread && thread.lastMessageId && this.isUnreadTracked(projectId)) {
      actions.push({
        id: 'mark-unread',
        label: 'Mark unread',
        icon: 'envelope',
        run: () => void this.handleMarkUnread(thread, projectId),
      });
    }
    actions.push(
      {
        id: 'mark-space-read',
        label: 'Mark space read',
        icon: 'check-lg',
        run: () => void this.handleMarkSpaceRead(projectId),
      },
      {
        id: 'pin',
        // The glyph reports the current state, the label offers the action —
        // the filled star means pinned everywhere else in this rail, and a
        // menu that used it for "will be pinned" would make the row indicator
        // ambiguous.
        label: thread.pinned ? 'Unpin' : 'Pin to top',
        icon: thread.pinned ? 'star-fill' : 'star',
        className: 'pin-toggle',
        run: () => void this.handleTogglePin(thread, projectId),
      },
      {
        id: 'mute',
        label: thread.muted ? 'Unmute' : 'Mute',
        icon: thread.muted ? 'bell-slash' : 'bell',
        className: 'mute-toggle',
        run: () => void this.handleToggleMute(thread, projectId),
      }
    );
    if (!thread.isGeneral) {
      actions.push(
        {
          id: 'move-up',
          label: 'Move up',
          icon: 'arrow-up',
          disabled: this.isThreadAtEdge(thread.id, projectId, 'first'),
          run: () => void this.moveThread(thread.id, projectId, -1),
        },
        {
          id: 'move-down',
          label: 'Move down',
          icon: 'arrow-down',
          disabled: this.isThreadAtEdge(thread.id, projectId, 'last'),
          run: () => void this.moveThread(thread.id, projectId, 1),
        }
      );
      const groups = this.getGroups(projectId);
      for (const group of groups.filter((g) => !g.threadIds.includes(thread.id))) {
        actions.push({
          id: `move-to-group:${group.id}`,
          label: `Move to ${group.name}`,
          icon: 'folder',
          run: () => {
            this.contextMenuTarget = null;
            void this.moveThreadToGroup(thread.id, group.id, projectId);
          },
        });
      }
      if (groups.some((g) => g.threadIds.includes(thread.id))) {
        actions.push({
          id: 'remove-from-group',
          label: 'Remove from group',
          icon: 'folder-minus',
          run: () => {
            this.contextMenuTarget = null;
            void this.removeThreadFromGroup(thread.id, projectId);
          },
        });
      }
    }
    actions.push(
      {
        id: 'copy-markdown',
        label: 'Copy as Markdown',
        icon: 'file-earmark-text',
        run: () => void this.handleExportThread(thread),
      },
      {
        id: 'download-markdown',
        label: 'Download as Markdown',
        icon: 'download',
        run: () => void this.handleDownloadThread(thread),
      },
      {
        id: 'rename',
        label: 'Rename',
        icon: 'pencil',
        run: () => this.startRename(thread),
      }
    );
    if (conversationLifecycleEnabled()) {
      const isArchived = Boolean(thread.archivedAt);
      actions.push({
        id: isArchived ? 'unarchive' : 'archive',
        label: isArchived ? 'Unarchive' : 'Archive',
        icon: isArchived ? 'arrow-counterclockwise' : 'archive',
        disabled: !thread.conversationId,
        run: () =>
          void (isArchived
            ? this.handleUnarchiveThread(thread, projectId)
            : this.handleArchiveThread(thread, projectId)),
      });
    }
    actions.push({
      id: 'delete',
      label: 'Delete',
      icon: 'trash',
      destructive: true,
      run: () => void this.handleDeleteThread(thread, projectId),
    });
    return actions;
  }

  /** The actions of a DM row's menu, shared by the popup and the sheet. */
  private dmMenuActions(dm: ChatRailDM, archived = false): MenuAction[] {
    const actions: MenuAction[] = [];
    if (!archived) {
      if (dm.unread && dm.lastMessageId) {
        actions.push({
          id: 'mark-read',
          label: 'Mark as read',
          icon: 'check-circle',
          run: () => void this.handleMarkDMRead(dm),
        });
      } else if (!dm.unread && dm.lastMessageId) {
        actions.push({
          id: 'mark-unread',
          label: 'Mark unread',
          icon: 'envelope',
          run: () => void this.handleMarkDMUnread(dm),
        });
      }
      actions.push({
        id: 'archive',
        label: 'Archive',
        icon: 'archive',
        run: () => void this.handleArchiveDM(dm),
      });
    } else {
      actions.push({
        id: 'unarchive',
        label: 'Unarchive',
        icon: 'arrow-counterclockwise',
        run: () => void this.handleUnarchiveDM(dm),
      });
    }
    actions.push(
      {
        id: 'copy-markdown',
        label: 'Copy as Markdown',
        icon: 'file-earmark-text',
        run: () => void this.handleExportDM(dm),
      },
      {
        id: 'download-markdown',
        label: 'Download as Markdown',
        icon: 'download',
        run: () => void this.handleDownloadDM(dm),
      },
      {
        id: 'delete',
        label: 'Delete',
        icon: 'trash',
        destructive: true,
        run: () => void this.handleDeleteDM(dm),
      }
    );
    return actions;
  }

  /** The actions of a group header's menu, shared by the popup and the sheet. */
  private groupMenuActions(group: ThreadGroup, projectId: string): MenuAction[] {
    return [
      {
        id: 'new-thread',
        label: 'New thread',
        icon: 'plus-lg',
        run: () => {
          this.groupContextMenuTarget = null;
          this.startCreateThread(projectId, group.id);
        },
      },
      {
        id: 'rename-group',
        label: 'Rename group',
        icon: 'pencil',
        run: () => {
          this.groupContextMenuTarget = null;
          this.startGroupNameInput(projectId, {
            renamingGroupId: group.id,
            initialValue: group.name,
          });
        },
      },
      {
        id: 'delete-group',
        label: 'Delete group',
        icon: 'trash',
        destructive: true,
        run: () => {
          this.groupContextMenuTarget = null;
          void this.deleteGroup(group.id, projectId);
        },
      },
    ];
  }

  /** The open row menu's heading and actions, or null when none is open. */
  private openMenu(): { heading: string; actions: MenuAction[] } | null {
    if (this.contextMenuTarget) {
      if (this.contextMenuTarget.type === 'dm') {
        const { dm, archived } = this.contextMenuTarget;
        return { heading: dm.displayName, actions: this.dmMenuActions(dm, archived) };
      }
      const { thread, projectId, archived } = this.contextMenuTarget;
      return {
        heading: `#${thread.name}`,
        actions: this.threadMenuActions(thread, projectId, archived),
      };
    }
    if (this.groupContextMenuTarget) {
      const { group, projectId } = this.groupContextMenuTarget;
      return { heading: group.name, actions: this.groupMenuActions(group, projectId) };
    }
    return null;
  }

  private renderContextMenu() {
    if (!this.contextMenuTarget) return nothing;
    if (this.contextMenuTarget.type === 'dm') {
      const { dm, archived } = this.contextMenuTarget;
      return renderMenu(this.dmMenuActions(dm, archived), {
        label: `Actions for ${dm.displayName}`,
        focus: this.menuFocus,
        close: () => this.closeRowMenus(),
      });
    }
    const { thread, projectId, archived } = this.contextMenuTarget;
    return renderMenu(this.threadMenuActions(thread, projectId, archived), {
      label: `Actions for #${thread.name}`,
      focus: this.menuFocus,
      close: () => this.closeRowMenus(),
    });
  }

  /** Render context menu for a group header. */
  private renderGroupContextMenu() {
    if (!this.groupContextMenuTarget) return nothing;
    const { group, projectId } = this.groupContextMenuTarget;
    return renderMenu(this.groupMenuActions(group, projectId), {
      label: `Actions for ${group.name}`,
      focus: this.menuFocus,
      close: () => this.closeRowMenus(),
    });
  }

  /** The mobile presentation of the thread and group menus. */
  private renderMenuSheet() {
    const menu = this.menuAsSheet ? this.openMenu() : null;
    return html`
      <scion-action-sheet
        .items=${menu?.actions ?? []}
        heading=${menu?.heading ?? ''}
        .open=${menu !== null}
        @action-sheet-select=${(e: CustomEvent<ActionSheetSelectDetail>): void => {
          const current = this.openMenu();
          if (current) runMenuAction(current.actions, e.detail.id);
        }}
        @action-sheet-close=${(): void => this.closeRowMenus()}
      ></scion-action-sheet>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-chat-space-rail': ScionChatSpaceRail;
  }
}
