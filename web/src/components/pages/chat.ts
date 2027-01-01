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
 * Chat page component — top-level chat mode.
 *
 * This is the primary entry point for Native Chat: shared spaces (one per
 * project), multi-participant threads, DMs (agent and human), a members
 * sidebar with presence indicators, typing indicators, notifications, file
 * attachments, and message search.
 *
 * Key design decisions:
 * - **Dual-dialect store**: webchat_topic, webchat_read_state, webchat_dm,
 *   webchat_user_prefs tables (SQLite + Postgres) for chat-specific state.
 *   Messages live in the existing messages table with ThreadID as the routing key.
 * - **One persistence path**: messages are persisted once via the hub's
 *   inprocess spoke; the web channel bus only updates watermarks.
 * - **SSE via stateManager**: a single multiplexed SSE connection per client
 *   replaces per-thread EventSource streams. Events are project-scoped.
 *
 * Renders inside `<scion-chat-shell>`:
 * - Space rail (chat-space-rail) with project grouping, threads, DMs
 * - Conversation view keyed by conversationKey (topic UUID or DM key)
 * - Routes: `/chat`, `/chat/space/{projectId}`, `/chat/space/{projectId}/thread/{topicId}`, `/chat/dm/{key}`
 * - Members sidebar with presence, typing indicators, search panel
 */

import { LitElement, html, css, nothing } from 'lit';
import type { TemplateResult } from 'lit';
import { customElement, eventOptions, property, state, query } from 'lit/decorators.js';

import type {
  PageData,
  Agent,
  Project,
  DeletionInfo,
  ResolvedAgentAvatar,
} from '../../shared/types.js';
import '../shared/avatars/agent-avatar.js';
import {
  isHubAvatarMotionEnabled,
  isTerminalAvatarBurstState,
  resolveAgentAvatarState,
  resolveRenderableAvatar,
} from '../shared/avatars/resolve.js';
import type { AgentAvatarAssignment, AvatarRailState } from '../shared/avatars/types.js';
import { BRANDING_UPDATED_EVENT } from '../../client/branding.js';
import {
  agentMemberBadgeStatus,
  agentStatusTooltip,
  suspendedStatusLabel,
} from '../../shared/agent-state-display.js';
import { DialogKeyboardController, keyboardSafeDialogStyles } from '../shared/dialog-keyboard.js';
import '../shared/status-badge.js';
import { apiFetch, extractApiError, parseApiError } from '../../client/api.js';
import { navigateTo, pushRoute, replaceRoute, stateManager } from '../../client/main.js';
import {
  browserPath,
  openInNewTab,
  replaceSearch,
  stripBasePath,
} from '../../client/navigation.js';
import { agentIndexOf, agentStore } from '../../client/agent-store.js';
import {
  RAIL_FILTER_STORAGE_KEY,
  dmPeerFromKey,
  hydrateRailFilterFromSearch,
  isChatConversationPath,
  messageFilterFromSearch,
  searchWithMessageFilter,
  type ChatMessageFilter,
  type ChatUrlRailFilter,
} from '../../client/chat-routes.js';
import type { AgentListSnapshot } from '../../client/agent-store.js';
import type { SeedEpochToken } from '../../client/state.js';
import { dispatchPageTitle, PAGE_TITLE_EVENT } from '../../client/page-title.js';
import type { PageTitleDetail } from '../../client/page-title.js';
import { chatNotifications } from '../../client/chat-notifications.js';
import {
  addConversationAgentParticipant,
  removeConversationAgentParticipant,
} from '../../client/chat-participants.js';
import { buildAgentCandidate } from '../../client/agent-palette-candidate.js';
import { QuickPaletteHost } from '../shared/palette/quick-palette-host.js';
import { chatUnread, type UnreadCountAnswer } from '../../client/chat-unread.js';
import { badgeCountFromLists, type ChatDMListEntry } from '../../client/chat-unread-dms.js';
// Type-only: the rail module itself is loaded lazily (loadSpaceRail).
import type { DMSelectDetail, RailFilterChangeDetail } from '../shared/chat/chat-space-rail.js';
import {
  CHAT_STARTUP_REUSE_MS,
  chatDMsLoad,
  chatLoadClock,
  chatSpacesLoad,
  type ChatDMsBody,
} from '../../client/chat-list-cache.js';
import type { SharedLoadOptions } from '../../client/chat-list-cache.js';
import { ResumeRefresh } from '../../client/resume-refresh.js';
import { coalescedRefresh, type CoalescedRefresh } from '../../client/coalesced-refresh.js';
import { visibleInterval } from '../../client/visible-interval.js';
import type { RailRefreshDetail } from '../shared/chat/chat-space-rail.js';
import { TouchPrimaryController } from '../../utils/input-modality.js';
import { isMacPlatform } from '../../utils/platform.js';
import { isMacTextFieldCtrlKey } from '../shared/text-field-keys.js';
import { CHAT_PALETTE_OPEN_REQUEST_EVENT } from '../../client/chat-palette-events.js';
import { blurElement, focusElement } from '../shared/focus-moved.js';
import type {
  GroupState,
  PaletteCandidate,
  PaletteGroup,
  PaletteQueryDetail,
  PaletteTarget,
} from '../../client/palette-types.js';
import {
  AGENTS_IDLE_TIMEOUT_MS,
  ChatPaletteDataController,
  PEOPLE_SEARCH_MIN_CHARS,
  PaletteLoadError,
  buildDocumentCandidates,
  normalizePeopleQuery,
} from '../../client/chat-palette-data.js';
import { chatRecentFiles } from '../../client/chat-recent-files.js';
import type { RecentFile, RecentFilesSnapshot } from '../../client/chat-recent-files.js';
import { artifactPagePath } from '../../client/artifacts.js';
import {
  loadRecentUsers,
  peekUser,
  resolveUser,
  searchUsers,
  userDisplayName,
  type DirectoryUser,
} from '../../client/user-directory.js';
import { onCurrentUserUpdated } from '../../client/current-user.js';
import { buildAmbiguousHumanHandles } from '../shared/chat/prose-mentions.js';
import { isProjectChimeEnabled, setProjectChimeEnabled } from '../../utils/audio.js';
import {
  horizontalScrollRoom,
  scrollerTakesDrag,
  type HorizontalScrollRoom,
} from '../../utils/horizontal-scroll.js';
import { openTerminal, terminalHref, agentGraphHref } from '../../client/open-terminal.js';
import { setChatCurrentAgent } from '../../client/terminal-workspace-events.js';
import { hasOpenModalDescendant, isOpenModalElement } from '../shared/open-modal.js';
import { deepActiveElement } from '../shared/deep-active-element.js';
import { PaletteTypeahead, primaryPointerIsTouch } from '../shared/palette/palette-typeahead.js';
import type { ScionQuickPalette } from '../shared/palette/quick-palette.js';
import '../shared/chat/chat-thread.js';
import '../shared/chat/chat-starred-list.js';
import type { StarredMessageOpenDetail } from '../shared/chat/chat-starred-list.js';
import '../shared/chat/chat-open-decisions.js';
import type { OpenDecisionOpenDetail } from '../shared/chat/chat-open-decisions.js';
import {
  conversationLifecycleEnabled,
  decisionsEnabled,
  mcpClientAuthEnabled,
  userPresenceEnabled,
} from '../../utils/feature-flags.js';
import { mcpAuthHref } from '../../client/mcp-auth.js';
import { conversationSupportsStars, fetchStarDetail } from '../../client/chat-stars.js';
import { showToast } from '../../utils/toast.js';
import {
  CONVERSATION_DELETED_TOAST,
  lookupDMConversationMeta,
  unarchiveConversation,
} from '../../client/chat-conversation-lifecycle.js';
import type {
  BulkCleanupCompletedDetail,
  BulkCleanupDeletingDetail,
} from '../shared/chat/chat-bulk-cleanup-dialog.js';
import {
  isHiddenMessageType,
  type MessageFilterChangeDetail,
  type PeerAgentResolvedDetail,
  type StarOpenDetail,
} from '../shared/chat/chat-thread.js';
import { ChatPanelHistory, type ChatPanel } from './chat-panel-history.js';
import '../shared/chat/chat-action-sheet.js';
import '../shared/chat/chat-header-status-badge.js';
import type { ActionSheetItem, ActionSheetSelectDetail } from '../shared/chat/chat-action-sheet.js';
import '../shared/chat/chat-file-preview.js';
import type { PreviewTarget } from '../shared/chat/chat-file-preview.js';
import { touchMenuItemStyles } from '../shared/touch-styles.js';
import { findDefaultAgent } from '../shared/chat/default-agent.js';
import type { ChatAgentMember } from '../shared/chat/chat-members.js';
import {
  rememberChatScrollAnchor,
  takeChatScrollAnchor,
  type ChatScrollAnchor,
} from '../shared/chat/chat-scroll-anchor.js';
import { loadChatMembersPref, saveChatMembersPref } from '../../client/chat-members-pref.js';
import { syncSingleSelectMenuChecked, type SlCheckboxMenuItem } from '../../utils/menu-checkbox.js';

/**
 * Layout density options persisted under `scion.chat.density`.
 * When no explicit preference is saved (`null`), desktop uses dense tokens
 * and mobile (`max-width: 768px`) uses the +15% mobile default scale.
 */
type ChatDensity = 'dense' | 'comfy' | 'expanded';

const CHAT_DENSITY_STORAGE_KEY = 'scion.chat.density';

const CHAT_DENSITY_OPTIONS: ReadonlyArray<{
  value: ChatDensity;
  label: string;
  icon: string;
}> = [
  { value: 'dense', label: 'Dense', icon: 'arrows-angle-contract' },
  { value: 'comfy', label: 'Comfortable', icon: 'arrows-angle-expand' },
  { value: 'expanded', label: 'Expanded', icon: 'arrows-fullscreen' },
];

/**
 * Dense layout density token values (the compact desktop default).
 * Defined once so both `:host` (desktop default) and `:host([data-density='dense'])`
 * (explicit override, including on mobile) stay in lockstep.
 */
const denseDensityTokens = css`
  --chat-fs-2xs: 0.5625rem;
  --chat-fs-xs: 0.625rem;
  --chat-fs-sm: 0.6875rem;
  --chat-fs-base: 0.75rem;
  --chat-fs-md: 0.8125rem;
  --chat-fs-lg: 0.875rem;
  --chat-fs-xl: 0.9375rem;
  --chat-fs-2xl: 1rem;
  --chat-fs-3xl: 1.125rem;
  --chat-fs-4xl: 1.25rem;
  --chat-fs-5xl: 1.5rem;
  --chat-fs-6xl: 2rem;
  --chat-fs-7xl: 2.5rem;
  --chat-lh-tight: 1.25rem;
`;

/**
 * Comfortable layout density token values (~+20-25% over dense).
 */
const comfyDensityTokens = css`
  --chat-fs-2xs: 0.6875rem;
  --chat-fs-xs: 0.75rem;
  --chat-fs-sm: 0.875rem;
  --chat-fs-base: 0.9375rem;
  --chat-fs-md: 1rem;
  --chat-fs-lg: 1.0625rem;
  --chat-fs-xl: 1.125rem;
  --chat-fs-2xl: 1.25rem;
  --chat-fs-3xl: 1.375rem;
  --chat-fs-4xl: 1.5rem;
  --chat-fs-5xl: 1.875rem;
  --chat-fs-6xl: 2.5rem;
  --chat-fs-7xl: 3.125rem;
  --chat-lh-tight: 1.5rem;
`;

/**
 * Mobile default scale (~+15% over comfortable). Applied on narrow viewports
 * (`max-width: 768px`) when the user has not explicitly picked a density.
 */
const mobileDefaultDensityTokens = css`
  --chat-fs-2xs: 0.8125rem;
  --chat-fs-xs: 0.875rem;
  --chat-fs-sm: 1rem;
  --chat-fs-base: 1.0625rem;
  --chat-fs-md: 1.15625rem;
  --chat-fs-lg: 1.21875rem;
  --chat-fs-xl: 1.3125rem;
  --chat-fs-2xl: 1.4375rem;
  --chat-fs-3xl: 1.5625rem;
  --chat-fs-4xl: 1.75rem;
  --chat-fs-5xl: 2.15625rem;
  --chat-fs-6xl: 2.875rem;
  --chat-fs-7xl: 3.5625rem;
  --chat-lh-tight: 1.75rem;
`;

/**
 * Expanded layout density token values (~+25% over comfortable).
 */
const expandedDensityTokens = css`
  --chat-fs-2xs: 0.875rem;
  --chat-fs-xs: 0.9375rem;
  --chat-fs-sm: 1.0625rem;
  --chat-fs-base: 1.1875rem;
  --chat-fs-md: 1.25rem;
  --chat-fs-lg: 1.3125rem;
  --chat-fs-xl: 1.4375rem;
  --chat-fs-2xl: 1.5625rem;
  --chat-fs-3xl: 1.75rem;
  --chat-fs-4xl: 1.875rem;
  --chat-fs-5xl: 2.375rem;
  --chat-fs-6xl: 3.125rem;
  --chat-fs-7xl: 3.9375rem;
  --chat-lh-tight: 1.875rem;
`;

// Lazy-load the space rail only when v2 is active
const loadSpaceRail = () => import('../shared/chat/chat-space-rail.js');
// Lazy-load the members sidebar only when v2 is active
const loadChatMembers = () => import('../shared/chat/chat-members.js');

/** Debounce for the members sidebar's server-side people search. */
const HUB_USER_SEARCH_DEBOUNCE_MS = 250;

/** Members panel width bounds, in px. */
const MEMBERS_WIDTH_DEFAULT = 240;
const MEMBERS_WIDTH_MIN = 180;
const MEMBERS_WIDTH_MAX = 520;
/** localStorage key for the persisted members panel width. */
const MEMBERS_WIDTH_KEY = 'scion.chat.membersWidth';
// Lazy-load the search component only when v2 is active
const loadChatSearch = () => import('../shared/chat/chat-search.js');
// Lazy-load the quick switcher component on first Cmd+K press
const loadQuickPalette = () => import('../shared/palette/quick-palette.js');
/** Longest wait for an idle moment before the quick switcher preloads on a touch device. */
const PALETTE_PRELOAD_IDLE_TIMEOUT_MS = 5000;
/** When the quick switcher preloads on a touch device without requestIdleCallback. */
const PALETTE_PRELOAD_FALLBACK_DELAY_MS = 2500;

/**
 * How long a successfully-loaded People or Threads group stays fresh across
 * a close/reopen before it is refetched. The Agents group is kept current
 * by the agent store instead.
 */
const PALETTE_GROUP_CACHE_MS = 30_000;
/** Debounce window for refreshing dirty palette groups while the palette is open. */
const PALETTE_REFRESH_DEBOUNCE_MS = 500;
/** Quiet period after the last query edit before the People group searches the hub. */
export const PALETTE_PEOPLE_SEARCH_DEBOUNCE_MS = 250;

/**
 * Convert a recent-files record into the shape `<scion-chat-file-preview>`
 * expects. `RecentFileTarget` (the store's own shape) omits the display
 * name, which the store keeps once on the record itself rather than
 * duplicated into every target variant; the preview component needs it
 * alongside the rest of the target, so this is a pure reshape, not a lookup.
 */
function recentFileToPreviewTarget(file: RecentFile): PreviewTarget {
  return file.target.kind === 'attachment'
    ? {
        kind: 'attachment',
        id: file.target.id,
        name: file.name,
        mime: file.target.mime,
        size: file.target.size,
      }
    : {
        kind: 'path',
        projectId: file.target.projectId,
        containerPath: file.target.containerPath,
        location: file.target.location,
        name: file.name,
      };
}

/**
 * Slow fallback poll for the members sidebar.
 *
 * Agent membership and status are SSE-driven (`project.{id}.agent.>`), so this
 * is not the update path for them — it only covers what SSE does not carry
 * (unread DM state, human space membership) and re-syncs after a missed event.
 */
const FALLBACK_POLL_INTERVAL_MS = 60_000;
/** Full `/members` (humans + agents) runs every 5th space fallback tick (~5 min). */
const SPACE_FULL_POLL_EVERY_TICKS = 5;

/**
 * Max age passed to `chatDMsLoad` on a 60 s fallback poll tick: skips the
 * request when an event-driven DM refresh already ran inside the interval,
 * while staying 1 s under `FALLBACK_POLL_INTERVAL_MS` so `SharedJsonLoad`'s
 * `<=` check and small `visibleInterval` timer jitter never skip an idle tick.
 */
const FALLBACK_POLL_MAX_AGE_MS = FALLBACK_POLL_INTERVAL_MS - 1_000;

/** Suppresses this tab's own SSE read-watermark echo right after a local DM read. */
const OWN_READ_ECHO_MS = 5_000;

/** Shares one `/chat/dms` request between tab-resume rail catch-up and poll catch-up. */
const RESUME_DM_MAX_AGE_MS = 2_000;

/**
 * Normalise a Hub timestamp: Go marshals a zero time as year 0001 rather than
 * omitting it, and rendering that as a date would be worse than showing
 * nothing. Returns '' for absent or zero timestamps.
 */
function realTimestamp(value?: string): string {
  return value && !value.startsWith('0001') ? value : '';
}

/**
 * Whether a chat message event can change DM unread state (the members'
 * unread dots). DM keys, user-to-user and agent alike, start with `dm:`; a
 * space thread's message cannot change a DM. An event with no key at all (a
 * lightweight one) might be a DM, so it counts.
 */
export function mayChangeDMUnread(eventData: Record<string, unknown> | undefined): boolean {
  const key = eventData?.threadId || eventData?.conversationKey || eventData?.topicId;
  if (typeof key !== 'string' || key === '') return true;
  return key.startsWith('dm:');
}

/**
 * Breakpoint below which the three chat panels become swipeable screens.
 * Mirrors the `max-width: 768px` media query in the component styles.
 */
const MOBILE_BREAKPOINT_PX = 768;

/** A horizontal swipe must cover this many px to count as a flick. */
const SWIPE_FLICK_PX = 50;

/** A flick only counts if it completes within this many ms. */
const SWIPE_FLICK_MS = 300;

/** A slow drag counts as a swipe once it covers this many px. */
const SWIPE_DRAG_PX = 100;

/** A gesture is horizontal once it moves this many px sideways. */
const SWIPE_AXIS_LOCK_PX = 10;

/**
 * A rightward swipe that starts this close to the left edge is left to the
 * browser: on iOS Safari that is the edge-swipe Back gesture (Android's
 * system back gesture claims the same strip). A panel swipe back now steps
 * back through history too, so both firing would go back twice.
 */
const BACK_EDGE_PX = 20;

/**
 * Fold a mention slug onto the form the composer inserts: lowercased, with
 * runs of whitespace as dashes. Lets `@my-agent` match a display name of
 * "My Agent" as well as the agent's own slug.
 */
function normalizeMentionSlug(value: string): string {
  return value.trim().toLowerCase().replace(/\s+/g, '-');
}

/**
 * Project a sidebar agent member onto the shared Agent shape so it can seed the
 * state manager's agent map. Only the fields SSE status deltas merge onto
 * matter — the map exists here purely to give those deltas a baseline.
 */
function agentMemberToAgent(m: import('../shared/chat/chat-members.js').ChatAgentMember): Agent {
  return {
    id: m.id,
    name: m.displayName,
    projectId: m.projectId || '',
    template: '',
    phase: (m.phase || '') as Agent['phase'],
    activity: (m.activity || '') as NonNullable<Agent['activity']>,
    ...(m.suspendReason ? { suspendReason: m.suspendReason } : {}),
    slug: m.slug || '',
    lastSeen: m.lastSeen || '',
    ...(m.detailMessage ? { detail: { message: m.detailMessage } } : {}),
    lastActivityEvent: m.lastActivityEvent || '',
    deletion: m.deletion ?? null,
    ...(m.avatar ? { avatar: m.avatar } : {}),
  };
}

/**
 * `member` with the status fields of `agent`, the store's object after a
 * seed that re-applied live changes. Returns `member` unchanged when the
 * store does not hold the agent.
 */
function withLiveAgentStatus(
  member: import('../shared/chat/chat-members.js').ChatAgentMember,
  agent: Agent | undefined
): import('../shared/chat/chat-members.js').ChatAgentMember {
  if (!agent) return member;
  return {
    ...member,
    phase: agent.phase || '',
    activity: agent.activity || '',
    suspendReason: agent.suspendReason,
    // The store row is the seeded member plus any status events, so a
    // row without a message means the message was cleared.
    detailMessage: agentDetailMessage(agent),
    lastActivityEvent: realTimestamp(agent.lastActivityEvent) || member.lastActivityEvent || '',
    deletion: agent.deletion ?? null,
  };
}

/**
 * The status detail an agent last reported. SSE deltas carry it nested under
 * `detail`; the REST list endpoints carry it flattened as `message`.
 */
function agentDetailMessage(a: { detail?: { message?: string }; message?: string }): string {
  return a.detail?.message || a.message || '';
}

/**
 * Whether a hub list snapshot holds a loaded list for the sidebar: ready, or
 * failed after a load (a failed revalidation keeps the rows, and SSE changes
 * go on applying to them). A failed first load has no rows and no
 * `fetchedAt`; a walk's progress is partial.
 */
function hubSnapshotHasRows(snapshot: AgentListSnapshot): boolean {
  return (
    snapshot.status === 'ready' || (snapshot.status === 'error' && snapshot.fetchedAt !== undefined)
  );
}

/** The agent store query behind the hub view's agent members (and the palette). */
const HUB_AGENTS_QUERY = { scope: 'hub' } as const;

/**
 * A row of the agent store's hub list as a members-sidebar agent. The hub
 * list carries no per-viewer attach decision (only the space members
 * endpoint does), so `canAttach` stays unset and the terminal control
 * hidden. `lastSeen` is left out: compact rows do not carry it, and the
 * sidebar does not read it.
 */
function hubAgentMember(a: Agent): import('../shared/chat/chat-members.js').ChatAgentMember {
  return {
    id: a.id,
    kind: 'agent' as const,
    displayName: a.name || a.slug || a.id,
    slug: a.slug || '',
    phase: a.phase || '',
    activity: a.activity || '',
    suspendReason: a.suspendReason,
    projectId: a.projectId || '',
    detailMessage: agentDetailMessage(a),
    lastActivityEvent: realTimestamp(a.lastActivityEvent) || realTimestamp(a.updated),
    deletion: a.deletion ?? null,
    canAttach: undefined,
    canInterrupt: undefined,
    avatar: a.avatar,
  };
}

// ---- V2 types ----

/** Space kept between the header's More menu and the bottom of the frame. */
const HEADER_MENU_MARGIN_PX = 8;
/** The More menu is never capped below this, even in a very short frame. */
const HEADER_MENU_MIN_PX = 120;

/** Width one header icon button takes in the actions row, gap included. */
export const HEADER_ACTION_PX = 36;
/** The least width the header keeps for the conversation's title. */
export const HEADER_TITLE_MIN_PX = 200;
/**
 * Minimum single-row width reserved for `.conv-agent-context` (status badge +
 * breadcrumb icons) when the conversation has an associated agent.
 */
export const HEADER_AGENT_CONTEXT_MIN_PX = 180;
/**
 * Single-row width reserved for the 56 px DM hero avatar and gap inside
 * `.conv-title` when deciding whether the full non-compact row fits.
 */
export const HEADER_DM_HERO_PX = 64;

/**
 * Whether a conversation header of the given measured content width (null
 * before it has been measured) should fold its secondary actions into the
 * More menu: it does when its full row of `actionCount` buttons (plus any
 * single-row `extraWidthPx` occupied by agent context or a DM hero avatar)
 * would leave the title less than its minimum. Before the first measurement
 * the mobile layout is taken as narrow, so a phone never flashes the full row.
 */
export function isCompactHeaderWidth(
  width: number | null,
  actionCount: number,
  mobileLayout: boolean,
  extraWidthPx = 0
): boolean {
  if (width === null) return mobileLayout;
  return width < actionCount * HEADER_ACTION_PX + HEADER_TITLE_MIN_PX + extraWidthPx;
}

/** One action of the conversation header's More menu. */
interface HeaderMoreAction extends ActionSheetItem {
  icon: string;
  run: () => void;
  /** Where the action goes, for an action that navigates: opens in a new tab on request. */
  href?: string;
}

interface V2ConversationState {
  conversationKey: string;
  conversationId?: string;
  archivedAt?: string;
  projectId: string;
  projectSlug: string;
  threadName: string;
  defaultAgent: string;
  isDM: boolean;
  peerName: string;
  peerId: string;
  peerKind: 'user' | 'agent';
  /**
   * The DM peer agent's own project ID, resolved from the agent record or
   * `peer-agent-resolved`. Kept separate from `projectId`, which for a DM is
   * the space project inherited from the previously open view (for uploads and
   * the members sidebar) and may belong to a different project than the peer.
   */
  peerProjectId?: string;
  /**
   * Resolved avatar of the DM peer agent when populated via `peer-agent-resolved`.
   */
  peerAvatar?: ResolvedAgentAvatar;
  /**
   * Muted state of this conversation for the current user. Resolved from the
   * DM list; a DM that does not exist yet is unmuted.
   */
  muted?: boolean;
  /**
   * A DM opened from its URL with no view to inherit a project from: the
   * peer agent's project, once known, becomes the DM's project and fills
   * the members sidebar, as opening the DM from that project's members does.
   */
  takesPeerProject?: boolean;
}

/** The parts of a thread that a URL does not carry and have to be resolved. */
interface ThreadMeta {
  threadName: string;
  defaultAgent: string;
}

interface SpaceMember {
  id: string;
  name: string;
  email: string;
  avatarUrl?: string;
  kind: 'user' | 'agent';
  /** Agent slug, so a thread default stored by slug can be matched. */
  slug?: string;
  /** Resolved agent avatar metadata from the Hub API, when present. */
  avatar?: ResolvedAgentAvatar | undefined;
}

type PromoteToastVariant = 'success' | 'warning' | 'danger';

/**
 * Icon for each promote toast variant. Callers outside the type system
 * fall back to 'exclamation-circle'.
 */
const PROMOTE_TOAST_ICONS: Readonly<Record<PromoteToastVariant, string>> = {
  success: 'check-circle',
  warning: 'exclamation-triangle',
  danger: 'exclamation-circle',
};

/**
 * A string that changes whenever a field the rail's Unread DMs list reads
 * changes, so loadUnreadDMPeers can skip replacing an unchanged list.
 */
function dmListSignature(dms: readonly ChatDMListEntry[]): string {
  return dms
    .map((d) =>
      [
        d.conversationKey,
        d.peerKind,
        d.peerName ?? '',
        d.peerSlug ?? '',
        !!d.hasUnread,
        !!d.muted,
        !!d.peerDeleted,
      ].join('\u0000')
    )
    .join('\u0001');
}

/**
 * Whether a `pointerType` is a finger or a pen: a press that should hold the
 * on-screen keyboard. A pen counts because stylus phones are among those that
 * report hover support.
 */
function isTapPointer(type: string | undefined): boolean {
  return type === 'touch' || type === 'pen';
}

@customElement('scion-page-chat')
export class ScionPageChat extends LitElement {
  readonly _dialogKeyboard = new DialogKeyboardController(this);

  @property({ type: Object })
  pageData: PageData | null = null;

  /**
   * Explicit layout density choice (`'dense'`, `'comfy'`, or `'expanded'`).
   * `null` when unset so desktop defaults to dense and mobile defaults to the
   * +15% mobile scale; setting an explicit value reflects `data-density` and
   * overrides both desktop and mobile defaults.
   */
  @property({ type: String, attribute: 'data-density', reflect: true })
  private density: ChatDensity | null = null;

  /**
   * The rail reload after chat messages: trailing, so a burst costs one
   * reload, and capped so a steady stream of messages cannot postpone it
   * forever. The reload only needs a spaces list requested after the newest
   * message of the burst, so it can share another owner's refresh for the
   * same messages rather than asking the server a second time.
   */
  private _railReload: CoalescedRefresh = coalescedRefresh(
    (startedAfter) => {
      const rail = this.shadowRoot?.querySelector('scion-chat-space-rail') as
        | import('../shared/chat/chat-space-rail.js').ScionChatSpaceRail
        | null;
      if (rail) void rail.reload({ startedAfter });
    },
    { waitMs: 2000, maxWaitMs: 6000, leading: false }
  );
  /**
   * The DM unread dots after DM messages: the first message of a burst
   * refreshes at once, the rest collapse into one trailing refresh that
   * joins a `/chat/dms` load started after the newest of them.
   */
  private _dmDotsRefresh: CoalescedRefresh = coalescedRefresh(
    (startedAfter) => this.loadUnreadDMPeers({ startedAfter }),
    { waitMs: 500, maxWaitMs: 2000, leading: true }
  );
  /**
   * The rail catch-up after an SSE reconnect or a return from the
   * background. Both typically fire together on a PWA resume, so they share
   * one coalescer and cost one rail refresh. Trailing: a refresh started on
   * the resume, before the feed reconnected, could miss events published
   * in between, so the one refresh starts after both. The 250 ms this adds
   * to an isolated catch-up is not noticeable.
   */
  private _railCatchUp: CoalescedRefresh = coalescedRefresh(() => this.refreshRail(), {
    waitMs: 250,
    maxWaitMs: 1000,
    leading: false,
  });

  // ---- V2 state ----
  @state() private v2Conversation: V2ConversationState | null = null;
  @state() private v2Members: SpaceMember[] = [];
  /** Per-project chat chime preference for the currently open conversation's project. */
  @state() private projectChimeOn = true;
  private _chimeProjectId = '';

  private mentionAgentsSource: SpaceMember[] | null = null;
  private mentionAgentsProjectId = '';
  private mentionAgents: import('../../shared/types.js').Agent[] = [];
  private filteredMentionAgentsSource: import('../../shared/types.js').Agent[] | null = null;
  private filteredMentionAgentsFilter: ReadonlySet<string> | null = null;
  private filteredMentionAgents: import('../../shared/types.js').Agent[] = [];
  private filteredMentionMembersSource: SpaceMember[] | null = null;
  private filteredMentionMembersFilter: ReadonlySet<string> | null = null;
  private filteredMentionMembers: SpaceMember[] = [];
  @state() private v2ShowOnlyParticipants = false;
  @state() private v2ParticipantAgentIds: ReadonlySet<string> | null = null;
  @state() private v2InterruptingAgentIds: ReadonlySet<string> = new Set();
  private _participantsLoadSeq = 0;
  private _participantsLoadedForKey = '';
  private _participantsFilterLoadedUser: string | null = null;
  @state() private v2MembersExpanded = true;

  /** Width of the members panel in px. Persisted per browser. */
  @state() private membersWidth = MEMBERS_WIDTH_DEFAULT;
  @state() private v2SpaceRailLoaded = false;
  /**
   * Set when initV2's lazy imports fail (for example, a deploy removed the
   * old chunks). The rail then asks for a reload instead of spinning.
   */
  @state() private v2SpaceRailLoadFailed = false;
  /** Human members for the members sidebar (from the members endpoint). */
  @state() private v2HumanMembers: import('../shared/chat/chat-members.js').ChatHumanMember[] = [];
  /**
   * Whether the hub view's humans are a bounded page of a larger user list:
   * the sidebar then offers a people search that asks the hub.
   */
  @state() private v2HumansTruncated = false;
  /** The hub view's recent-users page as last published (see `_fetchHubUsersOnce`). */
  private _hubRecentUsers: readonly DirectoryUser[] = [];
  /**
   * Users the sidebar's people search found for the current hub view, shown
   * with the recent page. Cleared whenever the view changes (see
   * {@link _resetHubSearch}), so a found row is never older than its view.
   */
  private _hubSearchedUsers = new Map<string, DirectoryUser>();
  /**
   * The sidebar's current people search query. Kept across a generation
   * change while the sidebar still shows the query (a DM opened from the hub
   * view), so the returning hub view searches again for fresh rows.
   */
  private _hubSearchQuery = '';
  /**
   * The query the current view's search last settled for (with rows, none,
   * or a failure). A view's publish searches again only for a query it has
   * not searched yet, so a query that finds nobody is not re-run each poll.
   */
  private _hubSearchedQuery = '';
  /** True from a query being typed until its server search settles. */
  @state() private v2HumanSearchPending = false;
  /** The pending (debounced) people search. */
  private _hubSearchTimer: ReturnType<typeof setTimeout> | null = null;
  /** The people search in flight, aborted by a newer query or a disconnect. */
  private _hubSearchAbort: AbortController | null = null;
  /** Agent members for the members sidebar. */
  @state() private v2AgentMembers: import('../shared/chat/chat-members.js').ChatAgentMember[] = [];
  /** Hub-level avatar motion switch from PublicBranding (`agent_avatar_motion`). */
  @state() private hubAvatarMotionEnabled = isHubAvatarMotionEnabled();
  /** True when the chat composer's editable input currently has focus. */
  @state() private _composerFocused = false;
  /** True when the primary pointer is coarse (touch phones/tablets, including landscape). */
  @state() private _isCoarsePointer = false;
  /** Agent IDs currently in a 3s activity-burst window for conversation header motion. */
  @state() private _headerBurstAgents = new Set<string>();
  /** Timers clearing `_headerBurstAgents` after the 3s burst window. */
  private _headerBurstTimers = new Map<string, ReturnType<typeof setTimeout>>();
  /** Previous `(phase, activity)` snapshots for detecting header avatar state transitions. */
  private _prevHeaderAgentStates = new Map<string, string>();
  private readonly _handleBrandingUpdated = (): void => {
    this.hubAvatarMotionEnabled = isHubAvatarMotionEnabled();
  };
  private _onChatMessage = this.handleChatMessage.bind(this);
  private _onChatTopic = this.handleChatTopic.bind(this);
  private _onChatThreadGroup = this.handleChatThreadGroup.bind(this);
  private _onChatParticipant = this.handleChatParticipant.bind(this);
  private _onPresenceUpdated = this.handlePresenceUpdated.bind(this);
  @state() private v2CanAddParticipant = false;
  @state() private v2CanRemoveParticipant = false;
  private _resolvedGroupConversationId = '';
  private _addParticipantPalette: QuickPaletteHost | null = null;
  private _participantsLoadingKey = '';
  private _unsubscribeCurrentUser: (() => void) | null = null;
  private _onChatTyping = this.handleChatTyping.bind(this);
  private _onRailLoaded = this.handleRailLoaded.bind(this);
  private _onAgentsUpdated = this._handleAgentsUpdated.bind(this);
  private _onAgentCreated = this._handleAgentCreated.bind(this);
  private _onScopeChanged = this._handleScopeChanged.bind(this);
  private _onReadStateUpdated = this._handleReadStateUpdated.bind(this);
  /**
   * Bound listener for the read-state SSE event (stateManager's
   * 'chat-read-state-updated', sourced from ChatReadStateEvent — distinct
   * from the same-tab DOM event above). Gated on the event's `unread` field,
   * not merely a userId match.
   */
  private _onOwnReadStateSSE = this._handleOwnReadStateSSE.bind(this);
  /** Bound listener for the rail's own-tab "Mark unread" notification. */
  private _onConversationMarkedUnread = this._handleConversationMarkedUnread.bind(this);
  /** Bound listener for the rail's `rail-refresh` (pull-to-refresh and resume). */
  private _onRailRefresh = this._handleRailRefresh.bind(this);
  /** Bound listener for an SSE reconnect after a drop. */
  private _onSseResync = this._handleSseResync.bind(this);
  /**
   * Refreshes the rail when the page returns after a while in the
   * background; see {@link ResumeRefresh} for why the rail is stale then.
   */
  private _resumeRefresh: ResumeRefresh | null = null;
  private _unreadDMRequestId = 0;
  /** Perf-clock instant of the latest known DM unread/mute change on this page. */
  private _dmListChangedAt = -Infinity;
  /** `chatDMsLoad` request started or joined by this page after `_dmListChangedAt`. */
  private _freshDMsLoad: { promise: Promise<ChatDMsBody | null>; startedAt: number } | null = null;
  /** Tracks wall-clock start of the last observed `chatDMsLoad` entry across system sleep. */
  private _dmLoadEntryStartedAt: number | undefined = undefined;
  private _dmLoadEntryWallAt = -Infinity;
  /** Wall-clock timestamps of local DM reads, used to suppress the immediate own-SSE echo. */
  private _localDMReadAt = new Map<string, number>();
  /** True while `refreshRail()` is synchronously initiating an automated catch-up refresh. */
  private _inCatchUpRailRefresh = false;
  /**
   * Bumped whenever the user navigates within the page (opens a thread or a
   * DM, resets the view) and when the page is removed. A lookup the user
   * started captures it and gives up if it has changed, so a late answer
   * never overrides what the user did since.
   */
  private _userNavSeq = 0;
  /**
   * Which view (a project, or the hub) last claimed the members sidebar, for
   * the two loaders that don't go through the hub walk's own guards.
   * Bumped by every call to loadV2Members (which replaces the arrays with
   * one project's members) and by every call to loadHubMembers (which
   * claims the sidebar for the hub view, whether it starts a load or joins
   * one), except a `sameView` call (the `/chat` re-parse, a reset to the
   * hub view) while the hub view already owns the sidebar. loadV2Members
   * and refreshHubMemberPresence capture it before their network await and
   * bail, after their last await, if it has moved on — a newer view has
   * claimed the sidebar and their response is stale.
   * refreshHubMemberPresence only merges fields into the existing arrays
   * rather than replacing them, so it captures this token without bumping
   * it.
   *
   * The hub loads don't check this token: their own `v2Conversation`,
   * {@link _hubMembersGeneration} and {@link _sidebarOwner} checks keep them
   * from publishing over another view. The owner check is the only guard
   * when a space claims the sidebar with no conversation open (mobile).
   */
  private _membersViewSeq = 0;
  /**
   * The sidebar's one caller of the agent store for the hub view's agents,
   * and the {@link _hubMembersGeneration} it belongs to. The store coalesces
   * the walk itself; this only keeps the page from attaching a second caller
   * for the same view. A call for a newer generation detaches this one (its
   * signal aborts). Cleared in `finally` only by the load that still owns
   * it, so a superseded load settling late cannot clear a newer one's.
   */
  private _hubAgentsLoad: { generation: number; controller: AbortController } | null = null;
  /**
   * Single-flight marker for the hub view's users load: a call for the
   * same generation joins it, a call for a newer one starts a fresh load.
   * Cleared in `finally` only by the load that still owns it.
   */
  private _hubUsersLoad: { generation: number } | null = null;
  /**
   * True once the store's hub list has been published into the sidebar for
   * the current hub view. A DM opened from the hub view keeps the hub list,
   * and keeps it live while this is set (see {@link _sidebarShowsHubView}).
   * Cleared when a space view claims the sidebar, and on disconnect.
   */
  private _hubAgentsLive = false;
  /**
   * The hub list rows last published into the sidebar and the members built
   * from them. A snapshot with the same rows does no work while the sidebar
   * still shows those members; once anything else has written
   * `v2AgentMembers`, the rows are published again.
   */
  private _hubAgentsPublished: {
    rows: readonly Agent[];
    members: import('../shared/chat/chat-members.js').ChatAgentMember[];
  } | null = null;
  /**
   * Where `v2AgentMembers` came from: the store's hub list, or the space
   * members endpoint (or SSE onto it). Hub-list rows may be compact and
   * never seed the global agent map.
   */
  private _agentMembersSource: 'none' | 'hub' | 'space' = 'none';
  /**
   * The view that last claimed the members sidebar: `loadHubMembers` (the
   * hub view) or `loadV2Members` (a space). See {@link _sidebarShowsHubView}.
   */
  private _sidebarOwner: 'none' | 'hub' | 'space' = 'none';
  /** The project whose members `loadV2Members` last loaded into the sidebar. */
  private _sidebarSpaceId = '';
  /** Fallback poll ticks elapsed since the last full `loadV2Members` call. */
  private _spacePollTicks = 0;
  /**
   * The {@link _hubMembersGeneration} whose users load last published, or
   * null. A "join" call (no `refresh`) for that same generation has nothing
   * to load: the load it would join already finished. A generation bump retires
   * it by mismatch; a space's members load clears it, since it replaces the
   * lists. `{ refresh: true }` (the fallback poll) ignores it. The agents
   * need no such mark: the store answers a finished walk from memory.
   */
  private _hubUsersLoadedGeneration: number | null = null;
  /** The in-flight project members request, aborted once another view claims the sidebar. */
  private _projectMembersAbort: AbortController | null = null;
  /**
   * The seed epoch of the space members load in flight, or null. A scope
   * change invalidates the store's epochs, so _handleScopeChanged replaces
   * the token with a fresh one; the load seeds with (and ends) whatever
   * token is current when its response lands.
   */
  private _membersSeed: { token: SeedEpochToken } | null = null;
  /**
   * The {@link _hubMembersGeneration} hub presence was last fetched for (or
   * is being fetched for). Presence then stays current over SSE, so a rail
   * reload — one per chat message — must not fetch a space's members again
   * just to re-merge it; the fallback poll resyncs it slowly instead.
   */
  private _hubPresenceGeneration: number | null = null;
  /**
   * The latest presence request's own claim token. A request that is not
   * merged releases {@link _hubPresenceGeneration} only while its token is
   * still the latest, so an older, dropped response cannot release a newer
   * request's claim for the same generation.
   */
  private _hubPresenceClaim: object | null = null;
  /**
   * Bumped by each `initV2` and by `disconnectedCallback`. An `initV2`
   * resuming after its lazy imports goes on only if it is still the latest
   * and the page is still connected. The disconnect bump and the
   * `isConnected` check overlap on purpose: either alone stops a removed
   * page, and the generation alone stops a superseded `initV2` after a
   * reconnect.
   */
  private _initV2Generation = 0;
  /**
   * Bumped on `disconnectedCallback` and whenever `v2Conversation` is
   * assigned a truthy value (see `updated()`'s `v2Conversation` branch);
   * both retire any hub-members load started before them. The latter also
   * fires for a mute toggle or a default-agent edit on the conversation
   * already open, which is harmless: a hub load is only started while no
   * conversation is open. A load's own `this.v2Conversation` check only
   * stops it from publishing *while* a conversation is open; the generation
   * also catches a conversation that opened and closed again before the
   * load settled, when `this.v2Conversation` reads clear again.
   *
   * A batch that opens and closes a conversation before `updated()` runs is
   * not seen here, which is harmless: the users load is one bounded page
   * and the agents come from the store, both for the hub view either way.
   */
  private _hubMembersGeneration = 0;
  private _onDMPromoted = this.handleDMPromoted.bind(this);
  private _onDMLifecycle = this.handleDMLifecycle.bind(this);
  @state() private unarchivingConversation = false;
  /** Conversation keys currently being deleted by this tab (suppresses own SSE delete toast). */
  private _pendingLocalDeletes = new Set<string>();
  /** Bound keydown handler for Cmd/Ctrl+K quick switcher. */
  private _onKeydown = this._handleGlobalKeydown.bind(this);
  /** Bound handler for the palette footer buttons' open-request event. */
  private _onPaletteOpenRequest = this._handlePaletteOpenRequest.bind(this);
  /** Whether the device's primary pointer is touch -- see `_selectionHandsFocusToComposer`. */
  private touchPrimary = new TouchPrimaryController(this);
  /** Map from project slug → project ID for deep-link resolution. */
  private _slugToProjectId = new Map<string, string>();
  /** Map from project ID → project slug for URL generation. */
  private _projectIdToSlug = new Map<string, string>();
  /** Map from project ID → project display name for palette artifact secondary labels. */
  private _projectIdToName = new Map<string, string>();
  /** IDs of users currently typing (for the members sidebar overlay). */
  @state() private v2TypingUserIds: string[] = [];
  /** Map of userId → expiry timer for typing indicators at page level. */
  private _typingTimers = new Map<string, ReturnType<typeof setTimeout>>();
  /** IDs of members with unread DM messages (for the unread dot on avatars). */
  @state() private v2UnreadFromIds: string[] = [];
  /**
   * The caller's DMs from `/chat/dms`, for the rail's Unread DMs list.
   * Replaced only when an entry the rail shows changes, so a poll that
   * finds nothing new does not re-render the rail.
   */
  @state() private v2DMList: ChatDMListEntry[] = [];
  /**
   * Map of DM peer ID → DM info, for members with an existing, non-empty DM.
   * Lets the members sidebar's "Mark unread" item know which conversation to
   * act on and whether it is already unread (hide itself) or muted (a
   * mark-unread there must not push a dot), and hides itself for a member
   * with no DM at all.
   */
  @state() private v2DMInfoByPeerId: Record<
    string,
    { key: string; muted: boolean; hasUnread: boolean }
  > = {};
  /**
   * Whether the quick command palette component has been lazy-loaded.
   * `@state` (not a plain field) so togglePalette's `await
   * this.updateComplete` after setting it actually waits for a real,
   * separate render: mount `<scion-quick-palette>` with open=false first, so
   * the following `v2PaletteOpen = true` is a genuine false->true transition
   * on an existing element rather than both happening in the same render
   * pass (which is indistinguishable from "born open" to Shoelace's dialog —
   * see togglePalette's comment).
   */
  @state() private v2SwitcherLoaded = false;
  /** Whether the grouped palette is open. */
  @state() private v2PaletteOpen = false;
  /**
   * True while an open is in flight but hasn't set `v2PaletteOpen` yet —
   * synchronous (set before the first `await`, unlike `v2PaletteOpen`) so a
   * second Ctrl+K press arriving during the first-open lazy import
   * (`loadQuickPalette()`) can be detected before that import resolves.
   * Without this, that second press would re-enter `togglePalette` while
   * `v2PaletteOpen` is still false and would either open a second time or
   * re-capture the invoker focus.
   */
  private _palettePendingOpen = false;
  /**
   * Captures keys typed from an open until the palette's query input has
   * focus, so they become the query instead of reaching the composer (see
   * {@link PaletteTypeahead}). Started in `_openPalette`, before the
   * first open's lazy import, or when a press queues a reopen.
   */
  private readonly _paletteTypeahead = new PaletteTypeahead({
    holdsKeyboard: () => this._paletteOpenByTouch || primaryPointerIsTouch(),
  });
  /**
   * True only while a quick-switcher button tapped with a finger or a pen sends its
   * open request (see `_handlePaletteFooterClick`), so the type-ahead holds
   * the on-screen keyboard for that tap even on a phone that does not match
   * the touch-primary query: several Android phones report hover support or
   * a fine pointer. Without the hidden field taking focus inside the tap,
   * the query input takes focus only after the palette shows, too late for
   * the browser to open the keyboard.
   */
  private _paletteOpenByTouch = false;
  /** Imports the quick switcher module (a field, so a test can make it fail). */
  private _loadQuickPalette: () => Promise<unknown> = loadQuickPalette;
  /** Cancels the idle-time preload of the quick switcher, while one is scheduled. */
  private _cancelPalettePreload: (() => void) | null = null;
  /**
   * The `pointerType` of the latest `pointerdown` on a quick-switcher button,
   * cleared by its click or a `pointercancel`. Read only for a click that
   * carries no `pointerType` of its own.
   */
  private _paletteFooterPointerType = '';
  /**
   * Bumped synchronously at the start of every `_openPalette` call (fresh or
   * dequeued). `_retargetPaletteInvokerToNewComposer` captures this value
   * before its own await and only assigns `_paletteInvoker` if it still
   * matches once that await resolves — without it, a slow composer mount
   * (this poll can take up to 2s) could still be in flight when the
   * reopened palette is closed and a *later* open captures a fresh invoker
   * of its own, and the stale poll's eventual assignment would silently
   * overwrite that fresh one out from under the next close.
   */
  private _paletteOpenEpoch = 0;
  /** Per-group palette load state for Threads, Agents and People. */
  @state()
  private v2PaletteGroups: Partial<Record<PaletteGroup, GroupState>> = {
    agents: { status: 'loading', candidates: [] },
  };
  /** Agents/DM/Threads/Documents data controller for the palette: pagination, DM join, artifacts, cancellation. */
  private _paletteDataController = new ChatPaletteDataController(
    agentStore,
    (projectId) => this._projectIdToSlug.get(projectId),
    (projectId) => this._projectIdToName.get(projectId) || this._projectIdToSlug.get(projectId)
  );
  /** Latest recent-files snapshot, merged with `_documentArtifactCandidates` into the Documents group. */
  private _recentFilesRecords: readonly RecentFile[] = [];
  /** Latest readable artifact candidates for the Documents group (empty until loaded or on silent degradation). */
  private _documentArtifactCandidates: PaletteCandidate[] = [];
  /** Epoch ms a group last finished loading successfully — the basis for the 30s per-group cache. */
  private _paletteGroupCacheAt: Partial<Record<PaletteGroup, number>> = {};
  /** Groups invalidated by an SSE event since their last successful load — forces a refetch even inside the 30s cache window. */
  private _paletteGroupDirty: Partial<Record<PaletteGroup, boolean>> = {};
  /**
   * Bumped by {@link _markPaletteGroupsDirty} for each named group. A loader
   * snapshots this at load start and only clears `_paletteGroupDirty` on
   * success if the epoch is still unchanged when the load finishes. This
   * guarantees that an invalidation arriving *during* an in-flight load is
   * never silently lost: if the epoch changed mid-load, `dirty` and the
   * cache timestamp are left untouched, so the debounced refresh that
   * invalidation already scheduled still reloads the group with current
   * data shortly after, instead of the load in flight publishing/caching a
   * possibly-stale snapshot for a full 30s.
   */
  private _paletteGroupInvalidationEpoch: Partial<Record<PaletteGroup, number>> = {};
  /**
   * The current load's own identity token for a group, keyed by
   * `PaletteGroup` — present while that group's own loader
   * (`_loadPaletteAgents`/`_loadPalettePeople`/`_loadPaletteThreads`) has a
   * fetch in flight, absent otherwise. `_refreshDirtyPaletteGroups` checks
   * presence before reloading a dirty group — see its own doc comment for
   * why.
   *
   * A token, not a boolean: a loader clears its own entry in `finally` only
   * if it is still the current token, so a load superseded by a newer one
   * for the same group (an explicit reopen/retry, or — for People
   * specifically — a newer load already past the `_resolveSelfUserId`
   * identity step, which the data controller's own `cancel()` does not reach,
   * while this one is still in it) cannot clear bookkeeping that belongs to
   * that newer load. For Agents and
   * Threads, the data controller's own generation check already turns every
   * supersede case into an AbortError before the loader's success or catch
   * branch runs at all, so those two loaders only need the token in
   * `finally`. People is the exception: its identity-resolution step runs
   * before the data controller is ever called, so a newer load can already
   * be in that step — superseding nothing the controller tracks — while an
   * older one is still resolving or has just failed. People's loader
   * therefore additionally checks the token on both its success path and its
   * catch path before publishing a result, not just before clearing it.
   */
  private _paletteGroupLoadToken: Partial<Record<PaletteGroup, object>> = {};
  /**
   * True once a `ready` Agents result has actually been published, independent
   * of the group's *current* `status` — a refresh sets `status: 'loading'`
   * and a failed/cancelled refresh can leave it `'loading'` or `'error'`
   * while still holding that same complete, DM-ranked snapshot in
   * `candidates` (see the error branch and `_closePaletteAndCancelLoad`,
   * neither of which clears `candidates`). `_loadPaletteAgents` reads this —
   * not `status` — to decide whether to wire `onProgress`: keying on
   * `status === 'ready'` instead would wire it (and so replace the complete
   * list with page one alone) for every refresh that is cancelled by a
   * close/reopen or that errors, which is most refreshes on a hub busy
   * enough to keep invalidating the group. Never reset back to `false` once
   * set — there is no event in this group's lifecycle that invalidates a
   * previously-published complete snapshot, only ones that might replace it
   * with a newer one.
   */
  private _agentsSnapshotComplete = false;
  /**
   * Set when a chat or DM change marks the Agents group's DM list stale
   * while the palette is open, so the debounced refresh re-reads recency.
   * Cleared when an Agents load starts.
   */
  private _agentDmsRefreshPending = false;
  /**
   * Identifies the current People load across its identity-resolution phase
   * (`_resolveSelfUserId`'s `/auth/me` fetch, bounded by its own idle-timeout
   * `AbortController` but not covered by `_paletteDataController.cancel()`).
   * `_loadPalettePeople` captures this counter's value at its own start and
   * bumps it again on every new call, so a load whose identity resolution is
   * still pending when a *later* People load starts (a reopen, a refresh, or
   * simply calling it twice) is superseded the moment that later call begins
   * — before either load's identity has even resolved yet.
   * `_closePaletteAndCancelLoad` also bumps it, so a load left pending when
   * the palette closes (and is never reopened) is superseded too. This must
   * be keyed to which load is current, not to `v2PaletteOpen`: a reopen sets
   * `v2PaletteOpen` back to `true`, so an open-state check alone cannot tell
   * a stale load's identity resolution apart from a newer one, and a stale
   * resolution completing after the reopen could overwrite a newer,
   * already-`ready` People state.
   */
  private _peopleLoadSeq = 0;
  /**
   * The `AbortController` backing whichever `/api/v1/auth/me` fetch
   * {@link _resolveSelfUserId} currently has in flight, so a close
   * ({@link _closePaletteAndCancelLoad}) or a newer People load (which
   * aborts the previous controller before installing its own, same as
   * {@link ChatPaletteDataController}'s own per-group abort fields) stops the
   * request immediately instead of leaving it running for up to
   * {@link AGENTS_IDLE_TIMEOUT_MS}. Purely a resource-usage fix: `_peopleLoadSeq`
   * already guarantees a stale resolution can never publish, with or without
   * this abort.
   */
  private _selfUserAbortController: AbortController | null = null;
  /** Debounce timer coalescing SSE-driven dirty-group refreshes while the palette is open. */
  private _paletteRefreshDebounce: ReturnType<typeof setTimeout> | null = null;
  /** Debounce timer for the People group's hub search (see {@link _handlePaletteQuery}). */
  private _palettePeopleSearchTimer: ReturnType<typeof setTimeout> | null = null;
  /** The deep-active element (and, for a textarea or text input, its selection) captured just before the palette opened. */
  private _paletteInvoker: HTMLElement | null = null;
  private _paletteInvokerSelection: {
    start: number | null;
    end: number | null;
    direction: 'forward' | 'backward' | 'none' | null;
  } | null = null;
  /**
   * True when the palette is closing because of a committed selection rather
   * than escape/backdrop/toggle — the `sl-after-hide` handler uses this to
   * decide whether to focus the new conversation's composer instead of
   * restoring the old invoker (never restore focus into the old composer
   * afterward).
   */
  private _paletteClosedBySelection = false;
  /**
   * True when the palette is being closed programmatically (route change
   * hiding chat, or another modal opening) rather than by the user — focus
   * must not be restored into a hidden page in that case (close it without
   * restoring focus into hidden chat).
   */
  private _paletteSkipFocusRestore = false;
  /**
   * True from the moment a close is requested (`_closePaletteAndCancelLoad`)
   * until that close's `sl-after-hide` actually fires. Shoelace's dialog
   * does not handle `open` flipping back to `true` while its hide animation
   * is still running — the panel stays visually hidden even though `open`
   * (and `v2PaletteOpen`) says otherwise. `togglePalette` checks this flag to
   * queue a reopen instead, rather than ever setting `v2PaletteOpen = true`
   * during this window.
   */
  private _paletteCloseAnimating = false;
  /**
   * Set by `togglePalette` when a Cmd/Ctrl+K arrives while a close is still
   * animating out (see `_paletteCloseAnimating`); `_handlePaletteAfterHide`
   * consumes it once that close's `sl-after-hide` fires, opening the palette
   * fresh instead of running that close's own focus disposition (composer
   * focus or invoker restore) — the user's later request to reopen
   * supersedes it.
   */
  private _palettePendingReopen = false;
  /**
   * A Documents selection's resolved preview target, held from
   * `_handlePaletteSelect` until the palette's own close animation actually
   * finishes — see `_handlePaletteAfterHide`. Never set at the same time as
   * `_paletteClosedBySelection`: a selection is exactly one of a
   * dm/thread navigation or a document preview.
   */
  private _pendingDocumentPreviewTarget: PreviewTarget | null = null;
  /**
   * The page-level file preview's current target, or null to render nothing.
   * Mounted outside the conditional conversation rendering in `renderV2`, so
   * a Documents selection can preview a file with no thread mounted (or from
   * a different project's active conversation) without disturbing the
   * current URL, conversation, draft/selection or mobile panel.
   */
  @state() private _paletteFilePreviewTarget: PreviewTarget | null = null;
  /** Unsubscribe from `chatRecentFiles`, set once connected — see `_handleRecentFilesSnapshot`. */
  private _paletteDocumentsUnsubscribe: (() => void) | null = null;
  /** Releases the agent store's hub entry, retained while the page is connected. */
  private _paletteAgentsRelease: (() => void) | null = null;
  /** Bounded-poll watchdog closing the palette if the route/visibility guards stop passing while it's open (see `_startPaletteVisibilityWatchdog`). */
  private _paletteVisibilityWatchdog: ReturnType<typeof setInterval> | null = null;
  /** Bound handler for `sl-after-hide` bubbling up from the palette's internal sl-dialog. */
  private _onPaletteAfterHide = this._handlePaletteAfterHide.bind(this);
  /** Bound handler: close the open palette if some other dialog/drawer opens while it's open. */
  private _onDocumentModalShow = this._handleDocumentModalShow.bind(this);
  /**
   * Bound handler: close the open palette if a route change navigates away
   * from /chat, and show the mobile panel a history entry records.
   */
  private _onPopState = this._handlePopState.bind(this);

  /** The title segments this page last announced (see pushChatPath). */
  private _lastPageTitle: string[] | null = null;
  private _onOwnPageTitle = (e: Event): void => {
    const segments = (e as CustomEvent<PageTitleDetail>).detail?.segments;
    if (e.target === this && segments?.length) this._lastPageTitle = [...segments];
  };

  /**
   * Scroll position handed over by the previous chat page instance (taken
   * on connect), passed to the thread while the same conversation is open.
   * Dropped as soon as a different conversation is shown, so a destination
   * other than the one the user left — the terminal pane's jump to an agent
   * DM, a deep link — opens normally.
   */
  private _pendingScrollRestore: ChatScrollAnchor | null = null;

  /** The persistent "promoted to a thread" link toast, while it shows. */
  private _promotedThreadToast: HTMLElement | null = null;
  /** The mounted switcher/palette element, if any — excluded from the modal guard's live query. */
  @query('#quick-switcher-palette') private _switcherEl?: Element;
  @query('.add-participant-palette-mount') private _addParticipantPaletteMount?: HTMLElement;
  /** Whether the search panel is visible. */
  @state() private v2SearchActive = false;
  /** Whether the search component has been lazy-loaded. */
  @state() private v2SearchLoaded = false;
  /** Whether the promote-to-thread confirmation dialog is open. */
  @state() private promoteDialogOpen = false;
  /** Thread name entered in the promote dialog. */
  @state() private promoteThreadName = '';
  /** Whether the promote API call is in flight. */
  @state() private promoteLoading = false;
  /** Presence heartbeat interval timer. */
  private _presenceInterval: ReturnType<typeof setInterval> | null = null;
  /** Tracked project IDs for presence heartbeat. */
  private _presenceProjectIds: string[] = [];
  /** Slow fallback poll for what SSE does not cover (see FALLBACK_POLL_INTERVAL_MS). */
  private _stopFallbackPoll: (() => void) | null = null;
  /**
   * Coalesced re-fetch of members after a new agent appears via SSE, one
   * per project, so a stream of new agents cannot postpone it forever.
   */
  private _canAttachRefresh = new Map<string, CoalescedRefresh>();
  // IDs an authoritative members fetch has just left out (see loadV2Members
  // reconciliation). Blocks _handleAgentsUpdated from re-adding a stale
  // stateManager entry the server has already rejected, breaking the
  // SSE-merge/refetch feedback loop. Cleared when a legitimate SSE
  // `created` event arrives for that ID.
  private _serverOmittedAgentIds = new Set<string>();
  /**
   * Which of the three panels is on screen. Only meaningful under the mobile
   * breakpoint — on desktop all three are visible and this is inert.
   *
   * Defaults to the rail: with no conversation open the centre panel is just
   * an empty state, and the rail is the only way to pick a conversation.
   * Anything that opens a conversation switches this to 'center'.
   */
  @state() private mobilePanel: ChatPanel = 'left';
  /** Browser history entries for mobile panel changes (see chat-panel-history). */
  private _panelHistory = new ChatPanelHistory();

  /**
   * The open conversation's center message filter, from the URL
   * (`?messages=starred` on a conversation route, while the experiment is
   * on): 'starred' shows only the caller's starred messages.
   */
  @state() private centerMessageFilter: ChatMessageFilter = '';
  /**
   * The panel the history entry this page was created on records (a reload,
   * or Back/Forward to it), until the conversation its URL names opens. Read
   * at connect, before this page writes to the entry.
   */
  private _restoredPanel: ChatPanel | null = null;
  /**
   * True until the conversation the URL names first opens, or the user moves
   * to another panel or conversation. While it holds, a switch into the
   * mobile layout hands the pending open the panel the entry records.
   */
  private _routeOpenPending = true;
  /** The space whose mobile rail view this page last opened from the URL. */
  private _spaceOpenedSlug: string | null = null;
  /**
   * The project ID of the space expanded on mobile via `/chat/<slug>` (where
   * no thread is opened into `v2Conversation`). Drives the rail's
   * `selectedProjectId` so the expanded space follows the routed space on cold
   * load and space switches instead of racing rail mount/load.
   */
  @state() private v2ExpandedSpaceId = '';
  private _touchStartX = 0;
  private _touchStartY = 0;
  private _touchStartTime = 0;
  private _isSwiping = false;
  /** Which way the sideways scrollers under the current touch could still scroll. */
  private _touchScrollRoom: HorizontalScrollRoom = { rightward: false, leftward: false };
  /**
   * More than one finger has been down during the current gesture: it is a
   * pinch, not a swipe, until every finger lifts.
   */
  private _touchMulti = false;

  /**
   * Whether the viewport is under the mobile breakpoint. Driven by a
   * matchMedia listener rather than re-measured per call, so the CSS media
   * query (`@media (max-width: 768px)`, MOBILE_BREAKPOINT_PX) and this
   * reactive state always agree on the same breakpoint — `isMobileViewport()`
   * just reads it.
   */
  @state() private isMobileLayout = false;

  /** The conversation header's More menu, open as an action sheet. */
  @state() private headerSheetOpen = false;

  /**
   * Measured width of the conversation header's content box, or null
   * before the first measurement. Decides whether the header is compact.
   */
  @state() private headerWidth: number | null = null;

  private _headerResizeObserver: ResizeObserver | null = null;
  private _observedHeader: Element | null = null;
  private _mobileLayoutQuery: MediaQueryList | null = null;
  private _onMobileLayoutChange = this._handleMobileLayoutChange.bind(this);
  private _coarsePointerQuery: MediaQueryList | null = null;
  private _onCoarsePointerChange = (e: MediaQueryListEvent): void => {
    this._isCoarsePointer = e.matches;
  };

  static override styles = css`
    ${touchMenuItemStyles}
    ${keyboardSafeDialogStyles}

    :host {
      display: flex;
      height: 100%;
      overflow: hidden;

      /* Layout density: dense (desktop default when no explicit density is set) */
      ${denseDensityTokens}
    }

    /* The quick palette follows this page's density. */
    scion-quick-palette {
      --palette-fs-xs: var(--chat-fs-xs);
      --palette-fs-sm: var(--chat-fs-sm);
      --palette-fs-base: var(--chat-fs-base);
      --palette-fs-xl: var(--chat-fs-xl);
    }

    /* Mobile default scale (~+15% over comfortable) when no explicit density is
       chosen. Placed before the [data-density] rules (which also have higher
       specificity) so an explicit user choice overrides mobile default cleanly. */
    @media (max-width: 768px) {
      :host {
        ${mobileDefaultDensityTokens}
      }
    }

    :host([data-density='dense']) {
      ${denseDensityTokens}
    }

    :host([data-density='comfy']) {
      ${comfyDensityTokens}
    }

    :host([data-density='expanded']) {
      ${expandedDensityTokens}
    }

    /* ---- Shared layout ---- */

    .v2-content {
      flex: 1;
      display: flex;
      flex-direction: column;
      min-width: 0;
      overflow: hidden;
    }

    /* The thread fills what the header leaves and may shrink to nothing
       but its composer: its own 300px floor (kept for other hosts) would
       push the composer out of a short frame — a landscape phone, or a
       small one with the keyboard open. */
    .v2-content scion-chat-thread {
      flex: 1 1 0;
      min-height: 0;
    }

    .empty-state {
      flex: 1;
      display: flex;
      flex-direction: column;
      align-items: center;
      justify-content: center;
      color: var(--scion-text-muted, #64748b);
      gap: 0.75rem;
      padding: 2rem;
    }

    .empty-state sl-icon {
      font-size: var(--chat-fs-7xl);
      opacity: 0.3;
    }

    .empty-state .title {
      font-size: var(--chat-fs-2xl);
      font-weight: 500;
    }

    .empty-state .subtitle {
      font-size: var(--chat-fs-lg);
    }

    .loading-rail {
      display: flex;
      align-items: center;
      justify-content: center;
      padding: 2rem;
      color: var(--scion-text-muted, #64748b);
    }

    /* ---- V2 Layout ---- */

    /*
     * The three panels live in one track so the mobile breakpoint can slide
     * between them. On desktop the track is just a flex row filling the page.
     */
    .v2-panels {
      flex: 1;
      min-width: 0;
      display: flex;
      overflow: hidden;
      /* 'clip' wins over 'hidden' where supported (Safari 16+, Chrome 90+)
         and, unlike 'hidden', is never itself a scroll container — nothing
         (focus, scrollIntoView, native iOS reveal) can set its scrollLeft.
         Desktop has no off-screen content, so this is harmless there. */
      overflow: clip;
    }

    /*
     * Landscape phones wide enough for the side-by-side layout (the page
     * uses viewport-fit=cover): the edge columns carry the notch and
     * rounded-corner insets inside their own surface, so the surface still
     * runs to the screen edge and only the content moves in. Only the
     * outermost columns take them, and they are border-box, so each
     * absorbs its inset within its own width: were the padding added on
     * top, the conversation between them would lose both insets' worth of
     * width, which in a landscape phone is a quarter of the column. All 0
     * on devices without side insets; below the mobile breakpoint every
     * panel carries both insets instead.
     */
    .v2-rail {
      box-sizing: border-box;
      padding-left: env(safe-area-inset-left, 0px);
    }

    .v2-members {
      box-sizing: border-box;
      padding-right: env(safe-area-inset-right, 0px);
    }

    /* The conversation column has several rows with their own backgrounds
       (this header, the search and thread bars, and the composer), so
       padding the column would leave a band beside them. Instead the column
       says how far each side must move in, through --chat-inset-left and
       --chat-inset-right, and each row takes that as a transparent border
       that its background paints under. Side by side, only the right edge
       can touch the screen, and only while the members panel is hidden; in
       the mobile layout (below) the column is full width and takes both. */
    .v2-content.edge-right {
      --chat-inset-right: env(safe-area-inset-right, 0px);
    }

    .v2-thread-header {
      border-left: var(--chat-inset-left, 0px) solid transparent;
      border-right: var(--chat-inset-right, 0px) solid transparent;
    }

    .v2-rail {
      width: 260px;
      min-width: 200px;
      max-width: 320px;
      border-right: 1px solid var(--scion-border, #e2e8f0);
      background: var(--scion-surface, #ffffff);
      display: var(--chat-rail-display, flex);
      flex-direction: column;
      overflow: hidden;
    }

    .v2-rail scion-chat-space-rail,
    .v2-rail .loading-rail,
    .v2-members scion-chat-members {
      flex: 1;
      min-height: 0;
    }

    /* The palette footer below the list carries the bottom safe-area
       inset, so the list's own last-row inset is dropped (see
       chat-space-rail's .rail-body and chat-members' .members-body). The
       members column has the footer on phones only; see the mobile rules. */
    .v2-rail {
      --chat-list-inset-bottom: 0px;
    }

    /* Pinned below the list: only the list above it scrolls. Mirrors the
       terminal view's "Jump to agent" footer (terminal-workspace-root.ts,
       .terminal-rail-footer). */
    .palette-footer {
      flex: 0 0 auto;
      padding: 0.375rem;
      /* Clears the home indicator (the page uses viewport-fit=cover); the
         inset is 0 elsewhere. */
      padding-bottom: max(0.375rem, env(safe-area-inset-bottom, 0px));
      border-top: 1px solid var(--scion-border, #e2e8f0);
      background: var(--scion-surface, #ffffff);
    }

    /* Hidden on mobile while the quick switcher is open so the switcher's
       bottom search bar replaces it without reflowing the column behind it. */
    .palette-footer--hidden {
      visibility: hidden;
    }

    .palette-footer-btn {
      box-sizing: border-box;
      width: 100%;
      min-height: 2.5rem;
      display: flex;
      align-items: center;
      gap: 0.5rem;
      padding: 0 0.625rem;
      border: 0;
      border-radius: calc(var(--scion-radius) * 0.75);
      background: transparent;
      color: var(--scion-text, #1e293b);
      font: inherit;
      font-size: var(--chat-fs-base, 0.875rem);
      font-weight: 550;
      text-align: left;
      cursor: pointer;
    }

    .palette-footer-btn sl-icon {
      flex: 0 0 auto;
      font-size: 1.25rem;
      color: var(--scion-text-muted, #64748b);
    }

    .palette-footer-label {
      flex: 1;
      min-width: 0;
      overflow: hidden;
      text-overflow: ellipsis;
      white-space: nowrap;
    }

    .palette-footer-shortcut {
      flex: 0 0 auto;
      font-family: inherit;
      font-size: var(--chat-fs-xs, 0.75rem);
      color: var(--scion-text-muted, #64748b);
    }

    .palette-footer-btn:focus-visible {
      background: var(--scion-bg-subtle, #f1f5f9);
      outline: 2px solid var(--scion-primary, #3b82f6);
      outline-offset: -2px;
    }

    /* Hover only where it does not stick after a tap: on touch, :hover
       stays until the next tap lands elsewhere, so it would still show
       when the palette closes and focus returns to this button. */
    @media (hover: hover) {
      .palette-footer-btn:hover {
        background: var(--scion-bg-subtle, #f1f5f9);
      }
    }

    /* Phones and touch-primary devices: a tap target of at least 44px. */
    @media (max-width: 768px), (hover: none) and (pointer: coarse) {
      .palette-footer-btn {
        min-height: 44px;
      }
    }

    /* Touch-primary: no keyboard, so no shortcut hint. */
    @media (hover: none) and (pointer: coarse) {
      .palette-footer-shortcut {
        display: none;
      }
    }

    .v2-members {
      /* Width is driven by --members-w so the mobile rules below, which set
         width:100%, can still win — an inline width would beat them. */
      position: relative;
      width: var(--members-w, 240px);
      border-left: 1px solid var(--scion-border, #e2e8f0);
      background: var(--scion-surface, #ffffff);
      display: flex;
      flex-direction: column;
      flex-shrink: 0;
    }

    /* Grab strip on the panel's left border.
       The CSS resize property was tried first and is the wrong tool: it only
       offers a corner grabber at the element's bottom-right, so on a
       full-height right-hand panel it lands at the bottom of the viewport and
       can never drag the left edge, which is the border people reach for. */
    .v2-members-resizer {
      position: absolute;
      left: -3px;
      top: 0;
      bottom: 0;
      width: 7px;
      cursor: col-resize;
      z-index: 5;
      background: transparent;
      border: none;
      padding: 0;
      touch-action: none;
    }

    .v2-members-resizer:hover,
    .v2-members-resizer:focus-visible {
      background: var(--scion-primary, #3b82f6);
      opacity: 0.35;
      outline: none;
    }

    .v2-members.collapsed {
      display: none;
    }

    .v2-thread-header {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      padding: 0.5rem 1rem;
      border-bottom: 1px solid var(--scion-border, #e2e8f0);
      font-size: var(--chat-fs-lg);
      font-weight: 600;
      color: var(--scion-text, #1e293b);
      background: var(--scion-surface, #ffffff);
    }

    .v2-thread-header .hash {
      color: var(--scion-text-muted, #64748b);
    }

    .v2-thread-header .header-actions {
      display: flex;
      align-items: center;
      gap: 0.25rem;
      margin-left: auto;
      flex: 0 0 auto;
    }

    /* The header, not the viewport, decides how many actions fit: the
       centre column is narrow both on a phone and between the rail and
       members tray of a landscape phone or small laptop. While the header
       is narrow (the compact class, set from its measured width) the
       secondary actions fold into the More menu, leaving search and
       members in the row. A container query would do this in CSS, but a
       query container contains layout, which displaces the header's
       dropdown popups. */
    .conv-title {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      flex: 1 1 auto;
      min-width: 0;
    }

    .conv-name {
      display: flex;
      align-items: center;
      gap: 0.375rem;
      min-width: 0;
      max-width: 100%;
    }

    .conv-hero-avatar {
      flex-shrink: 0;
    }

    /* Group conversation header avatar (~30% larger than 28/32px): bleed
       vertically into the header's 0.5rem padding so the larger portrait
       does not increase the header height on desktop or compact rows. */
    .conv-title > .conv-hero-avatar {
      margin-block: -4px;
    }

    /* Right-hand agent context (project/agent breadcrumb on desktop; activity
       badge + breadcrumb left-aligned on row 2 in compact headers), rendered
       immediately left of the terminal icon for both agent DMs and group
       conversations with a default agent. A large flex-shrink ensures the
       breadcrumb absorbs overflow without taking even a subpixel from
       .conv-title while breadcrumb text can still shrink, while still
       letting .conv-title ellipsize once the context reaches its minimum. */
    .conv-agent-context {
      display: flex;
      align-items: center;
      gap: 0.375rem;
      margin-left: auto;
      flex: 0 99999 auto;
      min-width: 0;
      overflow: hidden;
    }

    .conv-agent-context + .header-actions {
      margin-left: 0;
    }

    .conv-agent-status {
      flex: none;
    }

    .conv-agent-breadcrumb {
      display: flex;
      align-items: center;
      gap: 0.25rem;
      min-width: 0;
      font-size: var(--chat-fs-md);
      font-weight: 500;
      color: var(--scion-text-muted);
    }

    .conv-crumb,
    .conv-agent-crumb {
      display: flex;
      align-items: center;
      gap: 0.25rem;
      min-width: 0;
      flex: 0 1 auto;
    }

    a.conv-crumb,
    a.conv-agent-crumb {
      color: inherit;
      text-decoration: none;
      border-radius: var(--scion-radius-sm);
    }

    a.conv-crumb:hover,
    a.conv-crumb:focus-visible,
    a.conv-agent-crumb:hover,
    a.conv-agent-crumb:focus-visible {
      color: var(--scion-primary);
    }

    a.conv-crumb:focus-visible,
    a.conv-agent-crumb:focus-visible {
      outline: 2px solid var(--scion-primary);
      outline-offset: -1px;
    }

    .conv-crumb sl-icon,
    .conv-agent-crumb sl-icon {
      flex: none;
      font-size: var(--chat-fs-base);
    }

    .conv-crumb-sep {
      flex: none;
      color: var(--scion-text-muted);
      opacity: 0.6;
      user-select: none;
    }

    .conv-text {
      min-width: 0;
      overflow: hidden;
      white-space: nowrap;
      text-overflow: ellipsis;
    }

    .header-secondary {
      display: contents;
    }

    .header-more {
      display: inline-flex;
    }

    .v2-thread-header.compact {
      flex-wrap: wrap;
      row-gap: 0.125rem;
    }

    .v2-thread-header.compact .header-secondary {
      display: none;
    }

    .v2-thread-header.compact .conv-title {
      flex: 1 1 0;
    }

    .v2-thread-header.compact .conv-agent-context {
      order: 2;
      flex: 1 0 100%;
      margin-left: 0;
    }

    .v2-thread-header.compact .conv-agent-breadcrumb {
      font-size: var(--chat-fs-xs);
    }

    .v2-thread-header.compact .conv-name {
      line-height: 1.3;
    }

    @media (max-width: 360px) {
      .v2-thread-header.compact .conv-title:has(.conv-hero-avatar) {
        order: 2;
        flex: 1 0 100%;
      }

      .v2-thread-header.compact .conv-agent-context {
        order: 3;
      }

      .v2-thread-header.compact .conv-agent-context + .header-actions {
        margin-left: auto;
      }
    }

    /*
     * Mobile-only header controls. On a narrow viewport the three panels are
     * a swipe track, so the header needs explicit affordances for moving
     * between them; the desktop members toggle is meaningless there because
     * the tray is always mounted in the track.
     */
    .mobile-back,
    .mobile-members,
    .empty-state .subtitle.mobile-only {
      display: none;
    }

    @media (max-width: 768px) {
      .mobile-back,
      .mobile-members {
        display: inline-flex;
      }

      /* Full 44px visible box: the members header only carries back, title,
         and sort, unlike the thread header's back/members buttons, which
         share a crowded row and only get the ::before hit-area treatment
         below. */
      .v2-members .mobile-back::part(base) {
        width: 44px;
        height: 44px;
      }

      /* Thread-header icon buttons: the hit area grows via an invisible,
         larger ::before box (still part of the button, so it still
         receives the click), without growing the visible button itself —
         several of these sit in one row (back, search, members, more),
         and growing the visible boxes pushes the title into a sliver. The
         horizontal inset is kept smaller than the vertical one so
         neighbouring buttons' hit areas don't overlap — the row packs them
         closer together than their own height. */
      .v2-thread-header sl-icon-button::part(base) {
        position: relative;
      }

      .v2-thread-header sl-icon-button::part(base)::before {
        content: '';
        position: absolute;
        inset: -6px -2px;
      }

      .desktop-members {
        display: none;
      }

      .empty-state .subtitle.desktop-only {
        display: none;
      }

      .empty-state .subtitle.mobile-only {
        display: inline;
      }

      /*
       * Each panel is absolutely positioned at one viewport wide and
       * translated into or out of view based on data-panel. A 300%-wide
       * sliding track does not survive the nested flex ancestors
       * (:host inside chat-shell inside app-shell), which force the width
       * back down and reveal all three panels at once.
       */
      .v2-panels {
        position: relative;
        /* 'overflow: hidden' comes from the base rule and clips the
           off-screen panels. */
      }

      .v2-panels .v2-rail,
      .v2-panels .v2-content,
      .v2-panels .v2-members {
        position: absolute;
        top: 0;
        left: 0;
        width: 100%;
        height: 100%;
        min-width: 0;
        max-width: none;
        flex: none;
        transition: transform 0.3s ease;
        /* Each panel delegates scrolling to its own inner scroller
           (.rail-body, .messages-scroll, chat-members' .members-body) —
           see the base .v2-rail/.v2-content rules above. The panel itself
           no longer scrolls, so native focus reveal and scrollIntoView
           can't drift it horizontally. */
        overflow: hidden;
        overflow: clip;
        /* The global '* { box-sizing: border-box }' does not cross the shadow
           boundary, so these panels default to content-box: the desktop
           border-right/border-left would add 1px on top of the full-viewport
           width and push content off the left edge on iOS Safari. */
        box-sizing: border-box;
        border: 0;
        /* A horizontal drag here belongs to the swipe handler above, never
           to the browser: Chromium turns a horizontal touch overscroll that
           nothing consumed into history-back navigation, which rebuilds the
           whole page. overscroll-behavior on the root does not stop it, so
           horizontal panning is taken away from the browser instead. Touch
           events still fire, so the swipe handler is unaffected, and
           pinch-zoom is kept. touch-action does not carry into a scroll
           container (each one starts over), so the panels' own scrollers
           restate it through --chat-touch-action; scrollers that really
           scroll sideways (code blocks, tables) do not, and keep panning. */
        --chat-touch-action: pan-y pinch-zoom;
        touch-action: var(--chat-touch-action);
      }

      /* Landscape: keep each full-width panel's content clear of the notch
         and rounded corners. 0 on devices without side insets. The rail and
         members panels have one surface, so they pad. */
      .v2-panels .v2-rail,
      .v2-panels .v2-members {
        padding-inline: env(safe-area-inset-left, 0px) env(safe-area-inset-right, 0px);
      }

      /* The conversation panel's rows take both insets as borders (see the
         side-by-side .v2-content.edge-right rule). Its right value is the
         same env() as that rule's, so which of the two applies does not
         matter, and the panel itself has no inline padding to add twice. */
      .v2-panels .v2-content {
        --chat-inset-left: env(safe-area-inset-left, 0px);
        --chat-inset-right: env(safe-area-inset-right, 0px);
      }

      /* ---- Left panel active ---- */
      .v2-panels[data-panel='left'] .v2-rail {
        /* 'none' rather than 'translateX(0)': a transform of any kind makes
           this panel the containing block for position:fixed descendants
           (custom context menus), offsetting them by the panel's page
           position instead of the viewport. The transition still
           interpolates to/from the translateX() values below. */
        transform: none;
      }

      .v2-panels[data-panel='left'] .v2-content {
        transform: translateX(100%);
      }

      .v2-panels[data-panel='left'] .v2-members {
        transform: translateX(200%);
      }

      /* ---- Center panel active ---- */
      .v2-panels[data-panel='center'] .v2-rail {
        transform: translateX(-100%);
      }

      .v2-panels[data-panel='center'] .v2-content {
        transform: none;
      }

      .v2-panels[data-panel='center'] .v2-members {
        transform: translateX(100%);
      }

      /* ---- Right panel active ---- */
      .v2-panels[data-panel='right'] .v2-rail {
        transform: translateX(-200%);
      }

      .v2-panels[data-panel='right'] .v2-content {
        transform: translateX(-100%);
      }

      .v2-panels[data-panel='right'] .v2-members {
        transform: none;
      }

      /* The members panel is a swipe target on mobile, so it stays in the
         track even when the desktop toggle has collapsed it. */
      .v2-panels .v2-members.collapsed {
        display: flex;
      }

      /* Full-width here, so there is nothing to drag. */
      .v2-members-resizer {
        display: none;
      }

      /* The members column has its own palette footer here, which takes
         the bottom safe-area inset from the list (see .v2-rail above). */
      .v2-panels .v2-members {
        --chat-list-inset-bottom: 0px;
      }
    }

    @media (prefers-reduced-motion: reduce) {
      .v2-panels .v2-rail,
      .v2-panels .v2-content,
      .v2-panels .v2-members {
        transition: none;
      }
    }
  `;

  /**
   * Begin dragging the members panel's left edge.
   *
   * Listeners go on window rather than the handle, because the pointer leaves
   * the 7px strip immediately on any real drag.
   */
  private startMembersResize(e: PointerEvent): void {
    e.preventDefault();
    const startX = e.clientX;
    const startWidth = this.membersWidth;

    const onMove = (ev: PointerEvent) => {
      // The panel sits on the right, so dragging left widens it.
      const next = startWidth - (ev.clientX - startX);
      this.membersWidth = Math.min(
        MEMBERS_WIDTH_MAX,
        Math.max(MEMBERS_WIDTH_MIN, Math.round(next))
      );
    };
    const onUp = () => {
      window.removeEventListener('pointermove', onMove);
      window.removeEventListener('pointerup', onUp);
      window.removeEventListener('pointercancel', onUp);
      this.persistMembersWidth();
    };
    window.addEventListener('pointermove', onMove);
    window.addEventListener('pointerup', onUp);
    window.addEventListener('pointercancel', onUp);
  }

  /** Keyboard resizing, so the panel is adjustable without a pointer. */
  private onMembersResizeKey(e: KeyboardEvent): void {
    const step = e.shiftKey ? 40 : 10;
    let next = this.membersWidth;
    if (e.key === 'ArrowLeft') next += step;
    else if (e.key === 'ArrowRight') next -= step;
    else if (e.key === 'Home') next = MEMBERS_WIDTH_DEFAULT;
    else return;
    e.preventDefault();
    this.membersWidth = Math.min(MEMBERS_WIDTH_MAX, Math.max(MEMBERS_WIDTH_MIN, next));
    this.persistMembersWidth();
  }

  private persistMembersWidth(): void {
    try {
      localStorage.setItem(MEMBERS_WIDTH_KEY, String(this.membersWidth));
    } catch {
      // Private mode or blocked storage: the width still applies for this
      // session, it just will not be remembered.
    }
  }

  /** Restore a persisted width, ignoring anything unparseable or out of range. */
  private restoreMembersWidth(): void {
    try {
      const raw = localStorage.getItem(MEMBERS_WIDTH_KEY);
      if (!raw) return;
      const parsed = Number.parseInt(raw, 10);
      if (Number.isFinite(parsed) && parsed >= MEMBERS_WIDTH_MIN && parsed <= MEMBERS_WIDTH_MAX) {
        this.membersWidth = parsed;
      }
    } catch {
      // Blocked storage: keep the default.
    }
  }

  /** Set and persist the layout density preference. */
  private setDensity(next: ChatDensity): void {
    this.density = next;
    try {
      localStorage.setItem(CHAT_DENSITY_STORAGE_KEY, next);
    } catch {
      // localStorage unavailable (private browsing, iframe sandbox)
    }
  }

  /**
   * The active density option to mark checked in menus.
   * On desktop, unset defaults to `'dense'`; on mobile, unset uses the +15%
   * mobile default scale so none of the three explicit tiers is marked active.
   */
  private checkedDensity(): ChatDensity | null {
    return this.density ?? (this.isMobileLayout ? null : 'dense');
  }

  override connectedCallback(): void {
    super.connectedCallback();
    this.hubAvatarMotionEnabled = isHubAvatarMotionEnabled();
    window.addEventListener(BRANDING_UPDATED_EVENT, this._handleBrandingUpdated);
    this._mobileLayoutQuery = window.matchMedia(`(max-width: ${MOBILE_BREAKPOINT_PX}px)`);
    this.isMobileLayout = this._mobileLayoutQuery.matches;
    this._mobileLayoutQuery.addEventListener('change', this._onMobileLayoutChange);
    this._coarsePointerQuery = window.matchMedia('(pointer: coarse)');
    this._isCoarsePointer = this._coarsePointerQuery.matches;
    this._coarsePointerQuery.addEventListener('change', this._onCoarsePointerChange);
    // A reload or Back/Forward to an entry shows the panel it recorded.
    this._restoredPanel = this.isMobileLayout
      ? (this._panelHistory.current()?.panel ?? null)
      : null;
    if (this._restoredPanel) this.mobilePanel = this._restoredPanel;
    this._panelHistory.observe();
    // Created wide on top of entries made in the mobile layout: drop back to
    // the first of them (see ChatPanelHistory.toBase).
    if (!this.isMobileLayout && this._isOnChatRoute()) this._panelHistory.toBase();
    this._schedulePalettePreload();
    this.restoreMembersWidth();
    // Restore persisted layout density preference.
    try {
      const savedDensity = localStorage.getItem(CHAT_DENSITY_STORAGE_KEY);
      if (savedDensity === 'dense' || savedDensity === 'comfy' || savedDensity === 'expanded') {
        this.density = savedDensity;
      }
    } catch {
      // localStorage unavailable (private browsing, iframe sandbox)
    }
    // Global Cmd/Ctrl+K listener for the quick switcher.
    document.addEventListener('keydown', this._onKeydown);
    // Palette footer buttons (renderPaletteFooter): a composed custom event,
    // so every open request goes through one listener and its guards.
    document.addEventListener(CHAT_PALETTE_OPEN_REQUEST_EVENT, this._onPaletteOpenRequest);
    // Reactive half of the modal/route interaction: if another modal opens
    // or route hides chat while the palette is open, close it without
    // restoring focus into hidden chat. The guard itself
    // (_isUnrelatedModalActive) queries live DOM state at keydown time, not
    // these events — see its doc comment for why.
    document.addEventListener('sl-show', this._onDocumentModalShow);
    window.addEventListener('popstate', this._onPopState);
    this.addEventListener(PAGE_TITLE_EVENT, this._onOwnPageTitle);
    this._pendingScrollRestore = takeChatScrollAnchor();
    this._handleRecentFilesSnapshot(chatRecentFiles.snapshot());
    this._paletteDocumentsUnsubscribe = chatRecentFiles.subscribe((snapshot) =>
      this._handleRecentFilesSnapshot(snapshot)
    );
    this._paletteAgentsRelease?.();
    this._paletteAgentsRelease = agentStore.retain(HUB_AGENTS_QUERY, (snapshot) =>
      this._handleHubAgentSnapshot(snapshot)
    );
    this._unsubscribeCurrentUser?.();
    this._unsubscribeCurrentUser = onCurrentUserUpdated((u) => {
      this._applyCurrentUserUpdate(u.id, u.displayName);
    });
    // While this page is up, the badge reads the lists the rail and the DM
    // dots already load for each event, not a separate count request.
    this._dmListChangedAt = chatLoadClock() - CHAT_STARTUP_REUSE_MS;
    this._freshDMsLoad = null;
    chatUnread.setSource(this._unreadCountSource);
    void this.initV2();
  }

  private _noteDMListChange(at: number = chatLoadClock()): void {
    this._dmListChangedAt = Math.max(this._dmListChangedAt, at);
    this._freshDMsLoad = null;
  }

  /**
   * Note a DM list change and schedule a coalesced `/chat/dms` reload via
   * `_dmDotsRefresh` (leading + trailing throttle) so bursts of read-state,
   * lifecycle, or message events cannot trigger a tight refetch loop.
   */
  private _scheduleDMListRefresh(at: number = chatLoadClock()): void {
    this._noteDMListChange(at);
    this._dmDotsRefresh.schedule(at);
  }

  /**
   * The unread badge's source while this page is connected: the shared
   * `/chat/spaces` and `/chat/dms` loads, joined with any request another
   * owner (the rail's reload, loadUnreadDMPeers) started after the event.
   * Space-thread activity leaves `_dmListChangedAt` untouched, so it reuses
   * the current `/chat/dms` load without refetching.
   */
  private readonly _unreadCountSource = async (
    startedAfter: number
  ): Promise<UnreadCountAnswer | null> => {
    // Each load either joins a request or starts one; read when that request
    // started right away, before a newer one can replace it. The answer is
    // as old as the older of the two.
    const spacesLoad = chatSpacesLoad.load({ startedAfter });
    const spacesAt = chatSpacesLoad.startedAt() ?? chatLoadClock();
    let dmsLoad: Promise<ChatDMsBody | null>;
    let dmsAt: number;
    const currentDMsAt = chatDMsLoad.startedAt();
    if (this._freshDMsLoad !== null && currentDMsAt === this._freshDMsLoad.startedAt) {
      dmsLoad = this._freshDMsLoad.promise;
      dmsAt = this._freshDMsLoad.startedAt;
    } else {
      dmsLoad = chatDMsLoad.load({ startedAfter: this._dmListChangedAt });
      dmsAt = chatDMsLoad.startedAt() ?? chatLoadClock();
    }
    const [spaces, dms] = await Promise.all([spacesLoad, dmsLoad]);
    const count = badgeCountFromLists(spaces, dms);
    return count === null ? null : { count, startedAt: Math.min(spacesAt, dmsAt) };
  };

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    window.removeEventListener(BRANDING_UPDATED_EVENT, this._handleBrandingUpdated);
    for (const timer of this._headerBurstTimers.values()) clearTimeout(timer);
    this._headerBurstTimers.clear();
    this._unsubscribeCurrentUser?.();
    this._unsubscribeCurrentUser = null;
    this._cancelPalettePreload?.();
    this._cancelPalettePreload = null;
    this._addParticipantPalette?.dispose();
    this._addParticipantPalette = null;
    chatUnread.setSource(null);
    this._freshDMsLoad = null;
    this._localDMReadAt.clear();
    ++this._unreadDMRequestId;
    ++this._userNavSeq;
    ++this._initV2Generation;
    ++this._hubMembersGeneration;
    this._detachHubAgentsLoad();
    this._hubAgentsLive = false;
    this._resetHubSearch({ keepQuery: false });
    this._projectMembersAbort?.abort();
    this._projectMembersAbort = null;
    this._mobileLayoutQuery?.removeEventListener('change', this._onMobileLayoutChange);
    this._mobileLayoutQuery = null;
    this._coarsePointerQuery?.removeEventListener('change', this._onCoarsePointerChange);
    this._coarsePointerQuery = null;
    this._composerFocused = false;
    this._panelHistory.dispose();
    document.removeEventListener('keydown', this._onKeydown);
    document.removeEventListener(CHAT_PALETTE_OPEN_REQUEST_EVENT, this._onPaletteOpenRequest);
    document.removeEventListener('sl-show', this._onDocumentModalShow);
    window.removeEventListener('popstate', this._onPopState);
    this._headerResizeObserver?.disconnect();
    this._headerResizeObserver = null;
    this._observedHeader = null;
    this.removeEventListener(PAGE_TITLE_EVENT, this._onOwnPageTitle);
    this.handOverScrollPosition();
    this.dismissPromotedThreadLinkToast();
    this._paletteDocumentsUnsubscribe?.();
    this._paletteDocumentsUnsubscribe = null;
    this._paletteAgentsRelease?.();
    this._paletteAgentsRelease = null;
    this._paletteDataController.cancel();
    // Same reasoning as `_closePaletteAndCancelLoad`'s own close-time
    // handling, both parts: the seq bump is the correctness guard (a
    // disconnect-time abort resolves to '', and without this an in-flight
    // People load would still publish that as a visible identity error on
    // the now-detached page); the abort itself is the resource-usage
    // measure (don't leave the fetch running for up to AGENTS_IDLE_TIMEOUT_MS
    // on a page nothing can use the result of).
    this._peopleLoadSeq++;
    this._selfUserAbortController?.abort();
    this._selfUserAbortController = null;
    this._stopPaletteVisibilityWatchdog();
    this._stopPaletteDebouncedRefresh();
    this._stopPalettePeopleSearch();
    // Without this, a disconnect landing while a first-open lazy import is
    // still in flight would leave `_palettePendingOpen` stuck true on the
    // detached page — the suspended togglePalette call would resume anyway
    // (nothing observes disconnection), setting v2PaletteOpen and issuing
    // the agents/DM GETs on a page no longer in the document. The
    // visibility watchdog would still close it shortly after
    // (off-route/invisible once detached), so nothing gets permanently
    // stuck, but this work should be aborted on controller disposal. A
    // reopen queued behind a still-animating close would otherwise resume
    // the same way once that close's sl-after-hide eventually fires. Reset
    // `_paletteCloseAnimating` too: if the page detaches mid-hide, that
    // close's own `sl-after-hide` may never arrive, leaving it stuck `true`
    // forever — every later Cmd/Ctrl+K on a reconnected page would then queue
    // behind a close that already isn't happening, instead of opening.
    this._palettePendingOpen = false;
    this._palettePendingReopen = false;
    this._paletteCloseAnimating = false;
    // A page leaving the document has nothing to give focus back to.
    this._paletteTypeahead.stop({ restoreFocus: false });
    stateManager.removeEventListener('chat-message-received', this._onChatMessage);
    stateManager.removeEventListener('chat-topic-updated', this._onChatTopic);
    stateManager.removeEventListener('chat-thread-group-updated', this._onChatThreadGroup);
    stateManager.removeEventListener('chat-participant-updated', this._onChatParticipant);
    stateManager.removeEventListener('chat-presence-updated', this._onPresenceUpdated);
    stateManager.removeEventListener('user-presence-updated', this._onPresenceUpdated);
    stateManager.removeEventListener('chat-typing-received', this._onChatTyping);
    stateManager.removeEventListener('agents-updated', this._onAgentsUpdated);
    stateManager.removeEventListener('agent-created', this._onAgentCreated);
    stateManager.removeEventListener('scope-changed', this._onScopeChanged);
    stateManager.removeEventListener('chat-dm-promoted', this._onDMPromoted);
    stateManager.removeEventListener('chat-dm-lifecycle', this._onDMLifecycle);
    stateManager.removeEventListener('chat-read-state-updated', this._onOwnReadStateSSE);
    this.removeEventListener('rail-loaded', this._onRailLoaded);
    this.removeEventListener('read-state-updated', this._onReadStateUpdated);
    this.removeEventListener('conversation-marked-unread', this._onConversationMarkedUnread);
    this.removeEventListener('rail-refresh', this._onRailRefresh);
    stateManager.removeEventListener('agents-resync', this._onSseResync);
    this._resumeRefresh?.stop();
    this._resumeRefresh = null;
    this.stopPresenceHeartbeat();
    // Clean up the fallback poll
    this._stopFallbackPoll?.();
    this._stopFallbackPoll = null;
    // Clean up the canAttach refreshes
    for (const refresh of this._canAttachRefresh.values()) refresh.cancel();
    this._canAttachRefresh.clear();
    // Clean up typing timers
    for (const timer of this._typingTimers.values()) {
      clearTimeout(timer);
    }
    this._typingTimers.clear();
    this._railReload.cancel();
    this._dmDotsRefresh.cancel();
    this._railCatchUp.cancel();
    // Nothing is on screen any more, so nothing is being actively read.
    chatNotifications.setActiveConversation(null);
    setChatCurrentAgent(null);
  }

  /**
   * Hand the open conversation's scroll position to the next chat page
   * instance: switching to the dashboard destroys this page, and the one
   * built on the way back restores it if it opens the same conversation.
   * A position that was handed to this page but never applied is passed on.
   */
  private handOverScrollPosition(): void {
    const thread = this.shadowRoot?.querySelector('scion-chat-thread') as
      | import('../shared/chat/chat-thread.js').ScionChatThread
      | null;
    rememberChatScrollAnchor(thread?.scrollAnchor ?? this._pendingScrollRestore);
    this._pendingScrollRestore = null;
  }

  /**
   * A thread has applied the handed-over position: stop offering it. The
   * thread element is re-created without a conversation change (closing
   * search re-mounts it), and a fresh one must not restore it again.
   */
  private handleScrollRestoreConsumed = (e: Event): void => {
    if ((e as CustomEvent<ChatScrollAnchor>).detail === this._pendingScrollRestore) {
      this._pendingScrollRestore = null;
    }
  };

  /** The handed-over scroll position, if it belongs to this conversation. */
  private scrollRestoreFor(conversationKey: string): ChatScrollAnchor | null {
    const pending = this._pendingScrollRestore;
    return pending?.conversationKey === conversationKey ? pending : null;
  }

  override willUpdate(changedProperties: Map<string, unknown>): void {
    super.willUpdate(changedProperties);
    // Only a move to another conversation retires the link toast; a same-key
    // update (e.g. toggling mute on the DM) keeps it.
    if (
      changedProperties.has('v2Conversation') &&
      (changedProperties.get('v2Conversation') as V2ConversationState | null | undefined)
        ?.conversationKey !== this.v2Conversation?.conversationKey
    ) {
      this.dismissPromotedThreadLinkToast();
      // Drop any participant set from the previous conversation immediately so
      // a switch never filters the new conversation against stale IDs.
      this.v2ParticipantAgentIds = null;
      this.v2CanAddParticipant = false;
      this.v2CanRemoveParticipant = false;
      this._resolvedGroupConversationId = '';
      this._participantsLoadedForKey = '';
      this._participantsLoadSeq++;
      this._addParticipantPalette?.hide();
      // Another conversation opened in place (the rail, a DM, a search
      // result): its URL decides the filter, so none is carried over.
      const filter = this.urlMessageFilter();
      if (this.centerMessageFilter !== filter) this.centerMessageFilter = filter;
    }
    // Restore the per-user, chat-mode-level "Show only participants" toggle
    // before render so hydrating or switching user data never flashes the
    // wrong state.
    const filterUserId = this.pageData?.user?.id || '';
    if (filterUserId !== this._participantsFilterLoadedUser) {
      this._participantsFilterLoadedUser = filterUserId;
      this._paletteDataController.clearDocumentArtifacts();
      if (this._documentArtifactCandidates.length > 0) {
        this._documentArtifactCandidates = [];
        this._publishDocumentsGroup();
      }
      const restored = loadChatMembersPref(filterUserId).showOnlyParticipants;
      if (this.v2ShowOnlyParticipants !== restored) {
        this.v2ShowOnlyParticipants = restored;
        if (!restored) {
          this._participantsLoadSeq++;
        }
      }
    }
    if (changedProperties.has('v2Conversation') && this.v2Conversation) {
      this.v2ExpandedSpaceId = '';
    }
    const pending = this._pendingScrollRestore;
    if (
      pending &&
      changedProperties.has('v2Conversation') &&
      this.v2Conversation &&
      this.v2Conversation.conversationKey !== pending.conversationKey
    ) {
      this._pendingScrollRestore = null;
    }
  }

  override updated(changedProperties: Map<string, unknown>): void {
    this.observeConversationHeader();
    // Panel changes this page makes itself (opening the conversation the URL
    // names, say) are recorded on the current entry, without adding one.
    if (
      (changedProperties.has('mobilePanel') || changedProperties.has('isMobileLayout')) &&
      this.ownsPanelHistory()
    ) {
      this._panelHistory.sync(this.mobilePanel);
    }
    if (changedProperties.has('pageData') && this.pageData) {
      this.parseV2Route();
    }
    if (this._pendingUrlRailFilter && this.v2SpaceRailLoaded) {
      const rail = this.shadowRoot?.querySelector('scion-chat-space-rail') as
        | (HTMLElement & { applyUrlFilter?: (f: ChatUrlRailFilter) => void })
        | null;
      if (rail?.applyUrlFilter) {
        const pending = this._pendingUrlRailFilter;
        this._pendingUrlRailFilter = null;
        rail.applyUrlFilter(pending);
      }
    }
    // A message arriving in the conversation already on screen should not
    // also pop a desktop notification about it. Reported from updated()
    // rather than from each of the many places v2Conversation is assigned.
    if (changedProperties.has('v2Conversation')) {
      chatNotifications.setActiveConversation(this.v2Conversation?.conversationKey ?? null);

      const projectId = this.v2Conversation?.projectId || '';
      if (projectId !== this._chimeProjectId) {
        this._chimeProjectId = projectId;
        this.projectChimeOn = projectId ? isProjectChimeEnabled(projectId) : true;
      }

      // Any assignment of v2Conversation to a truthy value — not only an
      // actual "open a conversation" navigation, but also e.g. a mute toggle
      // or default-agent edit on the conversation already open — retires any
      // hub-members load started before it, by generation rather than by the
      // (racy) current value of v2Conversation at publish time — see
      // _hubMembersGeneration's doc comment. Reported from updated(), the
      // same centralized spot as the notification handling above, rather
      // than from each of the many places v2Conversation is assigned.
      if (this.v2Conversation) {
        ++this._hubMembersGeneration;
        this._detachHubAgentsLoad();
        // Found users belong to the hub view just retired. The query stays:
        // a DM opened from the hub view keeps showing it in the sidebar.
        this._resetHubSearch({ keepQuery: true });
      }
    }
    if (changedProperties.has('v2Conversation') || changedProperties.has('pageData')) {
      if (!this.v2Conversation) {
        this._participantsLoadSeq++;
        this.v2ParticipantAgentIds = null;
        this.v2CanAddParticipant = false;
        this.v2CanRemoveParticipant = false;
        this._resolvedGroupConversationId = '';
        this._participantsLoadingKey = '';
        this._participantsLoadedForKey = '';
      } else if (
        (!this.v2Conversation.isDM || this.v2ShowOnlyParticipants) &&
        this._participantsLoadedForKey !== this.v2Conversation.conversationKey
      ) {
        void this.loadConversationParticipants(this.v2Conversation);
      }
    }
    if (changedProperties.has('v2AgentMembers')) {
      this.checkHeaderAgentStateChanges();
    }
    if (
      (changedProperties.has('v2AgentMembers') || changedProperties.has('v2ParticipantAgentIds')) &&
      this._addParticipantPalette?.isOpen
    ) {
      this._addParticipantPalette.setCandidates(
        this.buildAddParticipantCandidates(this.v2Conversation)
      );
    }
    if (changedProperties.has('v2Conversation') || changedProperties.has('v2AgentMembers')) {
      this.syncHeaderCurrentAgent();
    }
  }

  private checkHeaderAgentStateChanges(): void {
    const liveIds = new Set<string>();
    for (const a of this.v2AgentMembers) {
      liveIds.add(a.id);
      const currentState = `${a.phase}:${a.activity}`;
      const prevState = this._prevHeaderAgentStates.get(a.id);

      if (prevState !== undefined && prevState !== currentState) {
        if (isTerminalAvatarBurstState(a)) {
          this.stopHeaderBurst(a.id);
        } else {
          this.startHeaderBurst(a.id);
        }
      }

      this._prevHeaderAgentStates.set(a.id, currentState);
    }

    for (const id of [...this._prevHeaderAgentStates.keys()]) {
      if (!liveIds.has(id)) {
        this._prevHeaderAgentStates.delete(id);
        this.stopHeaderBurst(id);
      }
    }
  }

  private startHeaderBurst(agentId: string): void {
    const existing = this._headerBurstTimers.get(agentId);
    if (existing) clearTimeout(existing);

    const next = new Set(this._headerBurstAgents);
    next.add(agentId);
    this._headerBurstAgents = next;

    const timer = setTimeout(() => {
      this._headerBurstTimers.delete(agentId);
      const updated = new Set(this._headerBurstAgents);
      updated.delete(agentId);
      this._headerBurstAgents = updated;
    }, 3000);
    this._headerBurstTimers.set(agentId, timer);
  }

  private stopHeaderBurst(agentId: string): void {
    const existing = this._headerBurstTimers.get(agentId);
    if (existing) {
      clearTimeout(existing);
      this._headerBurstTimers.delete(agentId);
    }
    if (this._headerBurstAgents.has(agentId)) {
      const updated = new Set(this._headerBurstAgents);
      updated.delete(agentId);
      this._headerBurstAgents = updated;
    }
  }

  /**
   * Publishes the active chat conversation's target agent (DM agent peer, or
   * thread defaultAgent once resolved to a space member ID) for the header's
   * Terminals dropdown.
   */
  private syncHeaderCurrentAgent(): void {
    const conv = this.v2Conversation;
    if (!conv) {
      setChatCurrentAgent(null);
      return;
    }
    if (conv.isDM) {
      if (conv.peerKind === 'agent' && conv.peerId) {
        setChatCurrentAgent({
          agentId: conv.peerId,
          name: conv.peerName || conv.peerId,
        });
      } else {
        setChatCurrentAgent(null);
      }
      return;
    }
    const agentId = conv.defaultAgent ? this.resolveDefaultAgentId(conv.defaultAgent) : '';
    if (agentId) {
      setChatCurrentAgent({
        agentId,
        name: this.resolveDefaultAgentName(conv.defaultAgent) || agentId,
      });
    } else {
      setChatCurrentAgent(null);
    }
  }

  private toggleProjectChime(): void {
    const projectId = this.v2Conversation?.projectId;
    if (projectId) {
      this.projectChimeOn = !this.projectChimeOn;
      this._chimeProjectId = projectId;
      setProjectChimeEnabled(projectId, this.projectChimeOn);
    }
  }

  // =========================================================================
  // V2 Methods
  // =========================================================================

  private async initV2(): Promise<void> {
    const generation = ++this._initV2Generation;
    // Lazy-load the space rail and members components
    try {
      await Promise.all([loadSpaceRail(), loadChatMembers()]);
    } catch (err) {
      // initV2 is not awaited, so a failure not caught here would surface
      // as an unhandled rejection. Log it, and stop: without its
      // components the page cannot run the rest of startup.
      console.error('Chat page failed to load its components:', err);
      if (this.isConnected && generation === this._initV2Generation) {
        this.v2SpaceRailLoadFailed = true;
      }
      return;
    }
    // Removed (or removed and re-connected) while the imports were in
    // flight; disconnectedCallback already cleaned up.
    if (!this.isConnected || generation !== this._initV2Generation) return;
    this.v2SpaceRailLoadFailed = false;
    this.v2SpaceRailLoaded = true;

    // Parse initial route
    this.parseV2Route();

    // If no conversation selected, load hub-level members for the sidebar
    if (!this.v2Conversation) {
      void this.loadHubMembers();
    }

    // Load unread DM peer IDs for the blue unread dot on member avatars.
    // The rail may have asked for the same list moments ago; share it.
    void this.loadUnreadDMPeers({ maxAgeMs: CHAT_STARTUP_REUSE_MS });

    // Subscribe to SSE events
    stateManager.addEventListener('chat-message-received', this._onChatMessage);
    stateManager.addEventListener('chat-topic-updated', this._onChatTopic);
    stateManager.addEventListener('chat-thread-group-updated', this._onChatThreadGroup);
    stateManager.addEventListener('chat-participant-updated', this._onChatParticipant);
    stateManager.addEventListener('chat-presence-updated', this._onPresenceUpdated);
    stateManager.addEventListener('user-presence-updated', this._onPresenceUpdated);
    stateManager.addEventListener('chat-typing-received', this._onChatTyping);
    stateManager.addEventListener('agents-updated', this._onAgentsUpdated);
    stateManager.addEventListener('agent-created', this._onAgentCreated);
    stateManager.addEventListener('scope-changed', this._onScopeChanged);
    stateManager.addEventListener('chat-dm-promoted', this._onDMPromoted);
    stateManager.addEventListener('chat-dm-lifecycle', this._onDMLifecycle);
    stateManager.addEventListener('chat-read-state-updated', this._onOwnReadStateSSE);

    // Listen for rail-loaded to set up the SSE scope with space IDs
    this.addEventListener('rail-loaded', this._onRailLoaded);

    // The open thread advances its own read watermark; the rail and the DM
    // unread dots are separate components with no way to observe that.
    this.addEventListener('read-state-updated', this._onReadStateUpdated);

    // The rail's own "Mark unread" click, for same-tab suppression without
    // waiting on the SSE round trip. The members sidebar's equivalent
    // ('member-marked-unread') is handled inline by handleMemberMarkedUnread
    // rather than through this same listener, since it also carries the
    // peerId needed for the dot.
    this.addEventListener('conversation-marked-unread', this._onConversationMarkedUnread);

    // A full rail refresh (a pull, or one of the catch-ups below) also
    // reloads what the page shows alongside the rail.
    this.addEventListener('rail-refresh', this._onRailRefresh);
    // The hub keeps no SSE backlog, so events published while the feed was
    // down are lost. Catch the rail up when the feed comes back after a drop,
    // and when the page returns from the background (a mobile PWA is
    // suspended there, and its feed may never have been seen to drop).
    stateManager.addEventListener('agents-resync', this._onSseResync);
    this._resumeRefresh?.stop();
    this._resumeRefresh = new ResumeRefresh(() => this._railCatchUp.schedule());
    this._resumeRefresh.start();

    // Agent membership and status badges are SSE-driven: the chat scope
    // subscribes to `project.{spaceId}.agent.>`, which carries both lifecycle
    // (created/deleted) and status (phase/activity) events. See
    // _handleAgentsUpdated.
    //
    // Two things have no SSE event of their own — unread DM state, and human
    // membership of a space — so a slow fallback poll covers them and
    // re-syncs a space's member list if an SSE event was ever missed. Unread state
    // is additionally refreshed on every inbound chat message.
    // It pauses while the tab is hidden and catches up once on return.
    this._stopFallbackPoll = visibleInterval(() => {
      void this.loadUnreadDMPeers({ maxAgeMs: FALLBACK_POLL_MAX_AGE_MS });
      const spaceProjectId = this.activeSpaceSidebarProjectId();
      if (spaceProjectId) {
        // 4 of 5 ticks refresh humans + presence only; every 5th tick (~5 min)
        // runs a full reload to reconcile missed agent events and canAttach.
        // Also runs while viewing a DM whose sidebar still shows a space, so
        // missed SSE deletes do not freeze that space's sidebar indefinitely.
        if (++this._spacePollTicks >= SPACE_FULL_POLL_EVERY_TICKS) {
          void this.loadV2Members(spaceProjectId);
        } else {
          void this.refreshSpaceHumans(spaceProjectId);
        }
      } else if (!this.v2Conversation?.isDM) {
        // Human membership has no SSE event, so the users list is loaded
        // again — but only the bounded recent-users page, and only once it
        // is older than RECENT_USERS_TTL_MS: until then this re-publishes the
        // shared page with no request. The agents are kept current by the
        // agent store (SSE and its own probe), so this walks no agent list
        // while the shown list is ready.
        void this.loadHubMembers({ refresh: true });
        // Presence rides on SSE between these polls; resync it here, at the
        // poll's pace, rather than on every rail reload. It races the load
        // above: a user who first appears in that load gets presence at the
        // next poll or presence event, which is acceptable for a resync.
        void this.refreshHubMemberPresence(this._presenceProjectIds[0] ?? '');
      }
    }, FALLBACK_POLL_INTERVAL_MS);
  }

  /**
   * Project ID whose space members currently own the sidebar, if any:
   * an open non-DM thread's project, or `_sidebarSpaceId` when the sidebar is
   * space-owned (mobile expanded space, or a DM opened after viewing a space).
   */
  private activeSpaceSidebarProjectId(): string {
    if (!this.v2Conversation?.isDM && this.v2Conversation?.projectId) {
      return this.v2Conversation.projectId;
    }
    return this._sidebarOwner === 'space' ? this._sidebarSpaceId : '';
  }

  /**
   * Quietly refresh the rail and what loads with it (see the rail's
   * `refresh`): a catch-up, so no pull indicator. A refresh already running
   * is joined.
   */
  private refreshRail(): void {
    const rail = this.shadowRoot?.querySelector('scion-chat-space-rail') as
      | import('../shared/chat/chat-space-rail.js').ScionChatSpaceRail
      | null;
    if (rail) {
      this._inCatchUpRailRefresh = true;
      try {
        void rail.refresh({ quiet: true });
      } finally {
        this._inCatchUpRailRefresh = false;
      }
      return;
    }
    const spaceProjectId = this.activeSpaceSidebarProjectId();
    if (spaceProjectId) {
      void this.loadV2Members(spaceProjectId);
    }
  }

  /** The SSE feed reconnected after a drop: events sent meanwhile were lost. */
  private _handleSseResync(): void {
    this._railCatchUp.schedule();
  }

  /**
   * The rail started a full refresh. Reload the DM state the members
   * sidebar shows (a user pull-to-refresh always fetches fresh; an automated
   * catch-up joins a poll catch-up that started moments earlier), any active
   * space's member list (`parseV2Route` short-circuits when a conversation is
   * already open), and the nav badge's count, which has the same staleness.
   */
  private _handleRailRefresh(e: Event): void {
    const detail = (e as CustomEvent<RailRefreshDetail>).detail;
    if (this._inCatchUpRailRefresh) {
      this._noteDMListChange(chatLoadClock() - RESUME_DM_MAX_AGE_MS);
      detail?.waitUntil(
        this.loadUnreadDMPeers({
          maxAgeMs: RESUME_DM_MAX_AGE_MS,
          startedAfter: this._dmListChangedAt,
        })
      );
    } else {
      this._noteDMListChange();
      detail?.waitUntil(this.loadUnreadDMPeers());
    }
    const spaceProjectId = this.activeSpaceSidebarProjectId();
    if (spaceProjectId) {
      void this.loadV2Members(spaceProjectId);
    } else if (this._presenceProjectIds.length > 0) {
      void this.refreshHubMemberPresence(this._presenceProjectIds[0]);
    }
    chatUnread.scheduleRefresh();
  }

  /** Called when the space rail finishes loading its data. Sets up the SSE scope. */
  private handleRailLoaded(e: Event): void {
    const detail = (e as CustomEvent).detail as {
      spaceIds: string[];
      spaces?: Array<{
        projectId: string;
        projectSlug: string;
        projectName: string;
      }>;
    };

    // Populate slug ↔ projectId and projectId → name maps
    if (detail.spaces) {
      let slugsChanged = false;
      let namesChanged = false;
      for (const s of detail.spaces) {
        if (s.projectSlug) {
          this._slugToProjectId.set(s.projectSlug, s.projectId);
          slugsChanged ||= this._projectIdToSlug.get(s.projectId) !== s.projectSlug;
          this._projectIdToSlug.set(s.projectId, s.projectSlug);
        }
        if (s.projectName) {
          namesChanged ||= this._projectIdToName.get(s.projectId) !== s.projectName;
          this._projectIdToName.set(s.projectId, s.projectName);
        }
      }
      if (slugsChanged) {
        this._refreshPaletteAgentRows();
        // The maps are not reactive; an agent DM's project crumb reads them.
        this.requestUpdate();
      }
      if ((slugsChanged || namesChanged) && this._documentArtifactCandidates.length > 0) {
        this._documentArtifactCandidates =
          this._paletteDataController.deriveDocumentArtifactCandidates();
        this._publishDocumentsGroup();
      }
      // Re-resolve the route now that slug data is available (handles deep-link on first load)
      this.parseV2Route();
    }

    const userId = this.pageData?.user?.id || '';
    if (userId) {
      stateManager.setScope({
        type: 'chat',
        spaceIds: detail.spaceIds,
        userId,
      });
    }
    if (detail.spaceIds.length > 0 && userId) {
      // Start presence heartbeat
      this._presenceProjectIds = detail.spaceIds;
      this.startPresenceHeartbeat();

      // When in the global /chat view (no conversation selected), the hub
      // members were loaded from /api/v1/users which doesn't include presence
      // state. Now that we have space IDs, fetch presence data from the first
      // space's members endpoint and merge it into the existing list — once
      // per hub view, not on every rail reload.
      this.maybeRefreshHubPresence();
    }
  }

  /**
   * Is a non-DM thread with this project and conversation key already the
   * open conversation? `parseV2Route` calls this before rebuilding
   * `v2Conversation` and resetting `mobilePanel` to 'center' for a thread
   * route, because it runs on every re-parse of the current URL, not only
   * on a real navigation — a swipe to a different mobile panel never
   * changes the URL, so without this guard any later re-parse (the rail's
   * `rail-loaded` event, dispatched again after every SSE-triggered
   * reload) silently snaps the view back to the conversation the URL still
   * names, overriding a manual swipe away from it.
   */
  private isAlreadyViewingThread(projectId: string, threadId: string): boolean {
    return !!this.openThread(projectId, threadId);
  }

  /** The open conversation, if it is this thread; otherwise null. */
  private openThread(projectId: string, threadId: string): V2ConversationState | null {
    const conv = this.v2Conversation;
    return conv && !conv.isDM && conv.projectId === projectId && conv.conversationKey === threadId
      ? conv
      : null;
  }

  /** Does the current URL still name this readable thread route, on a mounted page? */
  private routeNamesThread(slug: string, threadId: string): boolean {
    const match = window.location.pathname.match(/\/chat\/([^/]+)\/([^/]+)$/);
    return (
      this.isConnected &&
      !!match &&
      decodeURIComponent(match[1]) === slug &&
      decodeURIComponent(match[2]) === threadId
    );
  }

  /** Does the current URL still name this space route, on a mounted page? */
  private routeNamesSpace(slug: string): boolean {
    const match = window.location.pathname.match(/\/chat\/([^/]+)$/);
    return this.isConnected && !!match && decodeURIComponent(match[1]) === slug;
  }

  /** Does the current URL still name this peer-ID DM route, on a mounted page? */
  private routeNamesDMPeer(peerId: string): boolean {
    const match = window.location.pathname.match(/\/chat\/dm\/([^/]+)$/);
    return this.isConnected && !!match && decodeURIComponent(match[1]) === peerId;
  }

  private _pendingUrlRailFilter: ChatUrlRailFilter | null = null;

  /**
   * Hydrate the rail filter from `?filter=unread|mentions|starred` on any chat
   * route, persist it to localStorage, and strip `filter` from the URL via
   * `replaceSearch` (design §7.1, §14.4). Invalid values are ignored and stripped.
   */
  private hydrateRailFilterFromUrl(): void {
    hydrateRailFilterFromSearch({
      search: window.location.search,
      replaceSearch,
      persistFilter: (filter) => {
        try {
          localStorage.setItem(RAIL_FILTER_STORAGE_KEY, filter);
        } catch {
          // Ignore storage errors.
        }
      },
      applyFilter: (filter) => {
        const rail = this.shadowRoot?.querySelector('scion-chat-space-rail') as
          | (HTMLElement & { applyUrlFilter?: (f: ChatUrlRailFilter) => void })
          | null;
        if (rail?.applyUrlFilter) {
          rail.applyUrlFilter(filter);
          this._pendingUrlRailFilter = null;
        } else {
          this._pendingUrlRailFilter = filter;
        }
      },
    });
  }

  private parseV2Route(): void {
    // Always use the browser URL as the source of truth. pushState
    // navigations (handleThreadSelect, handleMemberClick) update the
    // browser URL without updating pageData, so pageData.path can be
    // stale when this is called from handleRailLoaded after a reload.
    const path = window.location.pathname;
    this.hydrateRailFilterFromUrl();
    this.syncMessageFilterFromUrl();

    // Match legacy /chat/space/{projectId}/thread/{topicId} (backward compat)
    const legacyThreadMatch = path.match(/\/chat\/space\/([^/]+)\/thread\/([^/]+)/);
    if (legacyThreadMatch) {
      const projectId = decodeURIComponent(legacyThreadMatch[1]);
      const topicId = decodeURIComponent(legacyThreadMatch[2]);
      // Rewrite to the readable URL in place once the slug is known, then
      // parse that. navigateTo would rebuild the page (resetting the mobile
      // panel the user may have swiped to since) and push an entry that Back
      // lands on only to redirect forward again.
      const slug = this._projectIdToSlug.get(projectId);
      if (slug) {
        const open = this.openThread(projectId, topicId);
        if (open && open.projectSlug !== slug) {
          this.v2Conversation = { ...open, projectSlug: slug };
        }
        void replaceRoute(`/chat/${encodeURIComponent(slug)}/${encodeURIComponent(topicId)}`).then(
          () => {
            // The shell titles itself from the path it now records; put the
            // open thread's own title back on top.
            const conv = this.openThread(projectId, topicId);
            if (conv) {
              dispatchPageTitle(this, conv.threadName ? `#${conv.threadName}` : 'Thread', 'Chat');
            }
          }
        );
        this.parseV2Route();
        return;
      }
      // See isAlreadyViewingThread's doc comment for why this guard matters.
      if (this.isAlreadyViewingThread(projectId, topicId)) return;
      const known = this.knownThreadMeta(topicId);
      this.v2Conversation = {
        conversationKey: topicId,
        projectId,
        projectSlug: '',
        threadName: known.threadName,
        defaultAgent: known.defaultAgent,
        isDM: false,
        peerName: '',
        peerId: '',
        peerKind: 'user',
      };
      this.mobilePanel = this.takeRouteOpenPanel('center');
      void this.loadV2Members(projectId);
      this.applyThreadMeta(topicId, known);
      return;
    }

    // Match legacy /chat/space/{projectId} (backward compat)
    const legacySpaceMatch = path.match(/\/chat\/space\/([^/]+)$/);
    if (legacySpaceMatch) {
      const projectId = decodeURIComponent(legacySpaceMatch[1]);
      const slug = this._projectIdToSlug.get(projectId);
      if (slug) {
        // Rewrite to the readable URL in place, as for a legacy thread link,
        // then parse that. navigateTo would push: Back from the rail would
        // land on the legacy URL, only to be redirected forward again.
        void replaceRoute(`/chat/${encodeURIComponent(slug)}`).then(() => {
          // The shell titles itself from the path it now records; put the
          // page's own title back on top.
          if (this.isConnected && this._lastPageTitle) {
            dispatchPageTitle(this, ...this._lastPageTitle);
          }
        });
        this.parseV2Route();
        return;
      }
      if (this._projectIdToSlug.size > 0) this.clearRouteOpenPanel();
      return;
    }

    // Match /chat/dm/{keyOrPeerId}
    const dmMatch = path.match(/\/chat\/dm\/(.+)$/);
    if (dmMatch) {
      const segment = decodeURIComponent(dmMatch[1]);

      // Guard: already viewing this exact DM — skip to avoid overwriting
      // peer metadata that was populated by handleMemberClick or resolveDMByPeerId.
      if (this.v2Conversation?.isDM && this.v2Conversation.conversationKey === segment) {
        return;
      }

      // Guard: don't overwrite a valid DM key with a malformed one.
      // A bare peer ID is a legitimate DM URL (resolveDMByPeerId turns it into a
      // key), so it must pass the guard alongside full DM keys.
      const dmKeyRegex = /^dm:(user|agent):[0-9a-f-]{36}:(user|agent):[0-9a-f-]{36}$/;
      const peerIdRegex = /^[0-9a-f-]{36}$/i;
      if (
        this.v2Conversation?.isDM &&
        dmKeyRegex.test(this.v2Conversation.conversationKey) &&
        !dmKeyRegex.test(segment) &&
        !peerIdRegex.test(segment)
      ) {
        return;
      }

      if (segment.startsWith('dm:')) {
        this.mobilePanel = this.takeRouteOpenPanel('center');
        // Full DM key (e.g. dm:agent:UUID:user:UUID) — use directly. The key
        // names the peer; its name and project come from what the page
        // already holds, then the DM list and the thread's peer read.
        const peer = dmPeerFromKey(segment, this.pageData?.user?.id || '');
        const known = peer ? this.knownDMPeer(peer.peerId, peer.peerKind) : null;
        const inherited = this.inheritedProjectId();
        const projectId = inherited || known?.projectId || '';
        this.v2Conversation = {
          conversationKey: segment,
          projectId,
          projectSlug: '',
          threadName: '',
          defaultAgent: '',
          isDM: true,
          peerName: known?.displayName || '',
          peerId: peer?.peerId || '',
          peerKind: peer?.peerKind || 'user',
          ...(known?.projectId ? { peerProjectId: known.projectId } : {}),
          ...(!inherited && !projectId && peer?.peerKind === 'agent'
            ? { takesPeerProject: true }
            : {}),
        };
        dispatchPageTitle(this, known?.displayName || 'DM', 'Chat');
        if (!inherited && projectId) void this.loadV2Members(projectId);
        void this.resolveDMPeerInfo(segment);
        void this.resolveOpenDMArchivedState(segment, this._userNavSeq);
        if (!known && peer?.peerKind === 'user') {
          void this.resolveUserPeerName(segment, peer.peerId);
        }
      } else {
        // Peer ID format (/chat/dm/<peerId>) — reconstruct the full
        // composite DM key using buildDMKey (returns null if user ID
        // is not yet available, preventing broken keys).
        const isAgent = this.v2AgentMembers.some((a) => a.id === segment);
        const peerKind: 'user' | 'agent' = isAgent ? 'agent' : 'user';
        const dmKey = this.buildDMKey(segment, peerKind);

        if (dmKey) {
          // If we already have the correct DM conversation open, skip.
          if (this.v2Conversation?.conversationKey === dmKey) {
            return;
          }
          // A /chat/dm/<peerId> URL never equals the open conversation's key,
          // so a re-parse (rail-loaded) lands here for a DM that is already
          // open. If it is the same peer, the key is only being corrected
          // (the agent roster arrived after the first parse): update it in
          // place and leave the mobile panel where the user put it.
          const samePeer = !!this.v2Conversation?.isDM && this.v2Conversation.peerId === segment;
          if (!samePeer) {
            this.mobilePanel = this.takeRouteOpenPanel('center');
            dispatchPageTitle(this, 'DM', 'Chat');
          }

          let peerName: string;
          if (isAgent) {
            const agent = this.v2AgentMembers.find((a) => a.id === segment);
            peerName = agent?.displayName || '';
          } else {
            const human = this.v2HumanMembers.find((h) => h.id === segment);
            const cached = human ? undefined : peekUser(segment);
            // Fall back to email or id when a space member has an empty displayName.
            peerName = human ? userDisplayName(human) : cached ? userDisplayName(cached) : '';
          }

          this.v2Conversation = {
            conversationKey: dmKey,
            projectId: this.inheritedProjectId(),
            projectSlug: '',
            threadName: '',
            defaultAgent: '',
            isDM: true,
            peerName,
            peerId: segment,
            peerKind,
          };
          if (peerName) {
            dispatchPageTitle(this, peerName, 'Chat');
          } else if (peerKind === 'user') {
            void this.resolveUserPeerName(dmKey, segment);
          }
          void this.resolveOpenDMArchivedState(dmKey, this._userNavSeq);
        } else {
          // User ID not available — resolve via API
          void this.resolveDMByPeerId(segment, peerKind, '', { fromRoute: true });
        }
      }
      return;
    }

    // Match readable /chat/<slug>/<thread-id>
    const readableThreadMatch = path.match(/\/chat\/([^/]+)\/([^/]+)$/);
    if (readableThreadMatch) {
      const segment1 = decodeURIComponent(readableThreadMatch[1]);
      const threadId = decodeURIComponent(readableThreadMatch[2]);

      // Resolve slug → projectId (may need async API call on cold load)
      const projectId = this._slugToProjectId.get(segment1);
      if (projectId) {
        // See isAlreadyViewingThread's doc comment for why this guard matters.
        if (this.isAlreadyViewingThread(projectId, threadId)) return;
        const known = this.knownThreadMeta(threadId);
        this.v2Conversation = {
          conversationKey: threadId,
          projectId,
          projectSlug: segment1,
          threadName: known.threadName,
          defaultAgent: known.defaultAgent,
          isDM: false,
          peerName: '',
          peerId: '',
          peerKind: 'user',
        };
        this.mobilePanel = this.takeRouteOpenPanel('center');
        void this.loadV2Members(projectId);
        this.applyThreadMeta(threadId, known);
      } else {
        // Slug not yet in cache — resolve via API (deep-link cold load)
        void this.resolveSlugAndOpenThread(segment1, threadId);
      }
      return;
    }

    // Match readable /chat/<slug-or-agent> (single segment)
    const singleMatch = path.match(/\/chat\/([^/]+)$/);
    if (singleMatch) {
      const segment = decodeURIComponent(singleMatch[1]);

      // Check if it's a known project slug
      const projectId = this._slugToProjectId.get(segment);
      if (projectId) {
        // It's a space — select it (the rail will open #general)
        void this.selectSpaceBySlug(segment, projectId);
        return;
      }

      // If slug map isn't populated yet (cold load), try resolving via API.
      // If it turns out not to be a project slug, resolveSlugAndOpenSpace is a
      // no-op and the URL stays as-is.
      if (this._slugToProjectId.size === 0) {
        void this.resolveSlugAndOpenSpace(segment);
        return;
      }

      // Not a project slug — fall through to clear conversation state.
    }

    // /chat — no conversation selected, show hub-level members
    // A conversation closing puts the mobile view back on the rail. With none
    // open the panel stays put: this runs again on every rail reload, and the
    // page starts on the rail, or on the panel its history entry recorded.
    this.clearRouteOpenPanel();
    if (this.v2Conversation) this.mobilePanel = 'left';
    this.v2Conversation = null;
    this.v2ExpandedSpaceId = '';
    this.v2MembersExpanded = true; // Always show tray in base view (no header toggle available)
    void this.loadHubMembers({ sameView: true });
  }

  /**
   * Resolve a project slug to a project ID via the API, then open the
   * specified thread. Used for deep-link cold loads before the rail populates.
   */
  private async resolveSlugAndOpenThread(slug: string, threadId: string): Promise<void> {
    const projectId = await this.resolveProjectBySlug(slug);
    if (!projectId) {
      if (this.routeNamesThread(slug, threadId)) this.clearRouteOpenPanel();
      return;
    }
    // While the lookup was in flight the rail may have opened this thread
    // (and the user swiped away from it), or the user may have moved on to
    // another conversation. Only open it if the URL still names it and it is
    // not already open.
    if (
      !this.routeNamesThread(slug, threadId) ||
      this.isAlreadyViewingThread(projectId, threadId)
    ) {
      return;
    }

    const known = this.knownThreadMeta(threadId);
    this.v2Conversation = {
      conversationKey: threadId,
      projectId,
      projectSlug: slug,
      threadName: known.threadName,
      defaultAgent: known.defaultAgent,
      isDM: false,
      peerName: '',
      peerId: '',
      peerKind: 'user',
    };
    this.mobilePanel = this.takeRouteOpenPanel('center');
    void this.loadV2Members(projectId);
    this.applyThreadMeta(threadId, known);
  }

  /**
   * Resolve a project slug to a project ID via the API, then open the space
   * (selecting #general). Used for deep-link cold loads before the rail populates.
   */
  private async resolveSlugAndOpenSpace(slug: string): Promise<void> {
    const projectId = await this.resolveProjectBySlug(slug);
    // The rail can load during the await and the user open a thread from it,
    // or the page be rebuilt; only open the space if it is still what the
    // URL names on this page.
    if (!this.routeNamesSpace(slug)) return;
    if (projectId) {
      void this.selectSpaceBySlug(slug, projectId);
    } else {
      // If resolution fails, leave the URL in place — it's just a 404 space —
      // and clear the pending route-open marker so nothing stays armed.
      this.clearRouteOpenPanel();
    }
  }

  /**
   * Look up a project by slug via the projects API.
   * Populates the slug cache on success.
   */
  private async resolveProjectBySlug(slug: string): Promise<string> {
    // Check cache first
    const cached = this._slugToProjectId.get(slug);
    if (cached) return cached;

    try {
      const res = await apiFetch(`/api/v1/projects?slug=${encodeURIComponent(slug)}&limit=1`);
      if (res.ok) {
        const data = (await res.json()) as { projects?: Project[] };
        const project = data.projects?.[0];
        if (project?.slug) {
          this._slugToProjectId.set(project.slug, project.id);
          this._projectIdToSlug.set(project.id, project.slug);
          this._refreshPaletteAgentRows();
          return project.id;
        }
      }
    } catch {
      // Resolution failed — non-critical
    }
    return '';
  }

  /**
   * Select a space by slug: wait for the rail to be available, then open
   * #general for the given project — or, on mobile, just expand the space.
   */
  private async selectSpaceBySlug(slug: string, projectId: string): Promise<void> {
    // The rail may not have loaded yet; wait for it
    const rail = this.shadowRoot?.querySelector('scion-chat-space-rail') as
      | import('../shared/chat/chat-space-rail.js').ScionChatSpaceRail
      | null;

    // On mobile the rail is a screen of its own, so opening a space expands it
    // in place. Dropping the user into #general would slide the rail — and the
    // thread list they came to choose from — off-screen.
    if (this.isMobileViewport()) {
      this.v2ExpandedSpaceId = projectId;
      // Clear any conversation from another space (or DM) so the rail's
      // selectedProjectId/selectedKey follow the routed space instead of
      // keeping a previous space expanded.
      if (
        this.v2Conversation &&
        (this.v2Conversation.isDM || this.v2Conversation.projectId !== projectId)
      ) {
        this.v2Conversation = null;
      }
      rail?.expandSpace(projectId);
      // Once per space: this runs again on every rail reload, which must not
      // pull the view back from a panel the user has moved to since.
      if (this._spaceOpenedSlug !== slug) {
        this._spaceOpenedSlug = slug;
        this.mobilePanel = this.takeRouteOpenPanel('left');
      }
      void this.loadV2Members(projectId);
      dispatchPageTitle(this, slug, 'Chat');
      return;
    }

    if (!rail) {
      // Rail not mounted yet — the rail-loaded handler will re-parse the route
      return;
    }

    // Find #general thread (or fall back to first thread) for this space.
    // Through the rail, so its list and this lookup share one request.
    const threads = await rail.threadsFor(projectId);
    // Same as after the slug lookup: a thread opened during the await wins.
    if (!this.routeNamesSpace(slug)) return;
    const target = threads.find((t: { isGeneral: boolean }) => t.isGeneral) || threads[0];
    if (target) {
      this.v2Conversation = {
        conversationKey: target.id,
        projectId,
        projectSlug: slug,
        threadName: target.name,
        defaultAgent: target.defaultAgent || '',
        isDM: false,
        peerName: '',
        peerId: '',
        peerKind: 'user',
      };
      this.mobilePanel = this.takeRouteOpenPanel('center');
      void this.loadV2Members(projectId);
      dispatchPageTitle(this, `#${target.name}`, 'Chat');
      // Update URL to include the thread
      navigateTo(`/chat/${encodeURIComponent(slug)}/${encodeURIComponent(target.id)}`);
    } else {
      this.clearRouteOpenPanel();
    }
  }

  /**
   * setScope clears the shared agent map, and the chat scope is only set once
   * the rail reports its space IDs — which can land after the members have
   * already loaded and seeded. Re-seed so SSE status deltas keep a baseline.
   * Rows from the agent store's hub list are not seeded: they may be compact.
   */
  private _handleScopeChanged(): void {
    // A members load in flight lost its seed epoch with the scope change.
    // Open a fresh one, so a live change from the new scope that lands
    // before the response is re-applied over it instead of cleared by it.
    if (this._membersSeed) this._membersSeed.token = stateManager.beginSeedEpoch();
    if (this._agentMembersSource === 'hub') return;
    if (this.v2AgentMembers.length > 0) {
      stateManager.seedAgents(this.v2AgentMembers.map(agentMemberToAgent));
    }
  }

  /**
   * Whether the members sidebar shows the hub view: the hub view claimed it
   * last (not a space, which on mobile can be expanded with no conversation
   * open), and either no conversation is open or a DM opened from the hub
   * view (a DM keeps the previous view's members) whose hub list is live.
   */
  private _sidebarShowsHubView(): boolean {
    if (this._sidebarOwner !== 'hub') return false;
    if (!this.v2Conversation) return true;
    return !this.v2Conversation.projectId && this._hubAgentsLive;
  }

  /**
   * Update the members sidebar from SSE agent events.
   *
   * The chat scope subscribes to `project.{spaceId}.agent.>`, which the state
   * manager routes through handleAgentEvent for every agent subject —
   * `created` and `deleted` (membership) as well as `status` (phase/activity).
   * All three land here as `agents-updated`, so this rebuilds the agent member
   * list from the shared agent map rather than re-fetching over REST.
   *
   * The space members loader seeds that map (stateManager.seedAgents) so
   * status deltas have a baseline to merge onto — without a baseline the
   * state manager buffers the delta and never notifies.
   *
   * The hub view (no conversation, or a DM opened from it, which keeps the
   * hub list) reads the agent store's retained hub list instead: it covers
   * every readable project, while the chat scope covers only the rail's
   * spaces, and its rows may be compact, which never enter the global map.
   */
  private _handleAgentsUpdated(): void {
    if (this._sidebarShowsHubView()) {
      const snapshot = agentStore.peek(HUB_AGENTS_QUERY);
      if (snapshot && hubSnapshotHasRows(snapshot)) this._publishHubAgents(snapshot);
      return;
    }
    // Only adopt agents belonging to the current view: the open conversation's
    // project, the space holding the sidebar (on mobile, expanded with no
    // conversation), or every space the user can see in the base view.
    const scopeProjectId = this.activeSpaceSidebarProjectId();
    const inScope = (projectId: string): boolean =>
      scopeProjectId ? projectId === scopeProjectId : true;

    const byId = new Map(this.v2AgentMembers.map((a) => [a.id, a]));
    const addedMembers: ChatAgentMember[] = [];
    let hasNewAgent = false;

    for (const agent of stateManager.getAgents()) {
      const existing = byId.get(agent.id);
      if (!existing && !inScope(agent.projectId || '')) continue;
      // A prior authoritative refetch left this ID out of the members
      // response. Don't re-add it from stateManager's stale cache until a
      // legitimate SSE `created` event confirms it (see _handleAgentCreated) —
      // otherwise every SSE tick re-adds it and re-triggers the refetch that
      // removes it again (the flicker loop).
      if (!existing && this._serverOmittedAgentIds.has(agent.id)) continue;
      const mapped: ChatAgentMember = {
        id: agent.id,
        kind: 'agent' as const,
        displayName: agent.name || agent.slug || agent.id,
        slug: agent.slug || existing?.slug || '',
        phase: agent.phase || '',
        activity: agent.activity || '',
        suspendReason: agent.suspendReason,
        lastSeen: agent.lastSeen || existing?.lastSeen || '',
        projectId: agent.projectId || existing?.projectId || scopeProjectId,
        // A full store row: no message means the server cleared it, as
        // the hub view treats it (hubAgentMember).
        detailMessage: agentDetailMessage(agent),
        lastActivityEvent:
          realTimestamp(agent.lastActivityEvent) ||
          realTimestamp(agent.updated) ||
          existing?.lastActivityEvent ||
          '',
        deletion: agent.deletion ?? null,
        // SSE deltas carry status, not authorization. Preserve what the
        // members endpoint decided; rebuilding without it restores the
        // terminal control on every status tick.
        canAttach: existing?.canAttach,
        canInterrupt: existing?.canInterrupt,
        avatar: agent.avatar ?? existing?.avatar,
      };
      if (!existing) {
        hasNewAgent = true;
        addedMembers.push(mapped);
      }
      byId.set(agent.id, mapped);
    }

    // Drop agents removed via SSE `deleted` events.
    const deletedIds = new Set(stateManager.getDeletedAgentIds());
    const deletedRefs = new Set<string>();
    for (const id of deletedIds) {
      const removed = byId.get(id);
      if (removed?.slug) deletedRefs.add(removed.slug);
      deletedRefs.add(id);
      byId.delete(id);
    }

    this.v2AgentMembers = Array.from(byId.values());

    // Keep v2Members (@mention composer roster) in sync on SSE membership
    // changes without replacing the array reference on status-only ticks.
    const hasDeletedInRoster =
      deletedIds.size > 0 && this.v2Members.some((m) => m.kind === 'agent' && deletedIds.has(m.id));
    const hasAvatarUpdate = this.v2Members.some((m) => {
      if (m.kind !== 'agent' || deletedIds.has(m.id)) return false;
      const latest = byId.get(m.id);
      if (!latest) return false;
      return (
        latest.avatar?.family !== m.avatar?.family ||
        latest.avatar?.version !== m.avatar?.version ||
        latest.avatar?.body !== m.avatar?.body ||
        latest.avatar?.palette !== m.avatar?.palette ||
        latest.avatar?.manifest !== m.avatar?.manifest
      );
    });
    const existingRosterIds =
      addedMembers.length > 0 ? new Set(this.v2Members.map((m) => m.id)) : null;
    const newRosterEntries = existingRosterIds
      ? addedMembers
          .filter((a) => !deletedIds.has(a.id) && !existingRosterIds.has(a.id))
          .map((a) => ({
            id: a.id,
            name: a.displayName,
            email: '',
            slug: a.slug || '',
            kind: 'agent' as const,
            avatar: a.avatar,
          }))
      : [];
    if (hasDeletedInRoster || hasAvatarUpdate || newRosterEntries.length > 0) {
      let nextRoster = hasDeletedInRoster
        ? this.v2Members.filter((m) => m.kind !== 'agent' || !deletedIds.has(m.id))
        : this.v2Members;
      if (hasAvatarUpdate) {
        nextRoster = nextRoster.map((m) => {
          if (m.kind !== 'agent') return m;
          const latest = byId.get(m.id);
          return latest && latest.avatar !== m.avatar ? { ...m, avatar: latest.avatar } : m;
        });
      }
      this.v2Members =
        newRosterEntries.length > 0 ? [...nextRoster, ...newRosterEntries] : nextRoster;
    }

    // When a brand-new agent appears via SSE, its `canAttach` is unknown
    // (SSE events carry status, not per-viewer authorization). Schedule a
    // debounced re-fetch of the members endpoint so the terminal icon
    // appears without waiting for the 60-second fallback poll.
    if (hasNewAgent && this.v2Conversation && !this.v2Conversation.isDM) {
      const projectId = this.v2Conversation.projectId;
      if (projectId) {
        let refresh = this._canAttachRefresh.get(projectId);
        if (!refresh) {
          refresh = coalescedRefresh(
            () => {
              if (this.v2Conversation?.projectId === projectId) {
                void this.loadV2Members(projectId);
              }
            },
            { waitMs: 1000, maxWaitMs: 4000, leading: false }
          );
          this._canAttachRefresh.set(projectId, refresh);
        }
        refresh.schedule();
      }
    }

    // A deleted agent cannot remain the thread default. The server clears the
    // binding and emits topic-updated; this covers the open view even if that
    // event is missed. defaultAgent holds a slug or an ID, so both are checked.
    const conv = this.v2Conversation;
    if (conv?.defaultAgent && deletedRefs.has(conv.defaultAgent)) {
      this.v2Conversation = { ...conv, defaultAgent: '' };
    }
  }

  /**
   * A legitimate SSE `created` event arrived for this agent ID. Lift the
   * loop guard set by loadV2Members' reconciliation, if any, so a real
   * re-creation (or ID reuse) isn't permanently suppressed.
   */
  private _handleAgentCreated(e: Event): void {
    const detail = (e as CustomEvent).detail as Record<string, unknown> | undefined;
    const eventData = (detail?.data ?? detail) as Record<string, unknown> | undefined;
    const agentId = eventData?.agentId as string | undefined;
    if (agentId) {
      this._serverOmittedAgentIds.delete(agentId);
    }
  }

  /**
   * A conversation's read watermark moved (dispatched by chat-thread after a
   * successful POST). Clear the matching unread markers without a round trip,
   * then re-sync from the server to account for messages arriving meanwhile.
   */
  private _handleReadStateUpdated(e: Event): void {
    const detail = (e as CustomEvent).detail as { conversationKey?: string } | undefined;
    const key = detail?.conversationKey || '';
    if (!key) return;

    // The read was saved, so the unread conversation count asks again. The
    // hub also tells the reader's sessions (user.<id>.chat.read-state); an
    // echo inside the counter's debounce folds into this same refresh.
    chatUnread.scheduleRefresh();

    if (key.startsWith('dm:')) {
      // The acknowledgement belongs to its key, even if navigation changed
      // the selected conversation before this event was delivered.
      const parts = key.split(':');
      const userId = this.pageData?.user?.id;
      let peerId = '';
      if (parts.length === 5) {
        if (parts[1] === 'user' && parts[2] === userId) peerId = parts[4];
        else if (parts[3] === 'user' && parts[4] === userId) peerId = parts[2];
      }
      if (peerId && this.v2UnreadFromIds.includes(peerId)) {
        this.v2UnreadFromIds = this.v2UnreadFromIds.filter((id) => id !== peerId);
      }
      this._localDMReadAt.set(key, Date.now());
      const eventAt = e.timeStamp > 0 ? e.timeStamp : chatLoadClock();
      this._scheduleDMListRefresh(eventAt);
      return;
    }

    const rail = this.shadowRoot?.querySelector('scion-chat-space-rail') as
      | import('../shared/chat/chat-space-rail.js').ScionChatSpaceRail
      | null;
    rail?.markThreadRead(key);
  }

  /**
   * A read-state change arrived over the SSE 'chat-read-state-updated'
   * event. Only the caller's OWN watermark is this handler's concern — a DM
   * peer's "seen" receipt (a different userId) is chat-thread's.
   *
   * The `unread` field, not the userId match, is what identifies a
   * mark-unread event: the hub also tells the caller's sessions about
   * their own reads and mutes, and those must NOT re-mark the conversation
   * unread. For a mark-unread, this mirrors _handleReadStateUpdated's
   * DM-peer-ID resolution but marks the thread/DM unread rather than read.
   * For any other own event on a DM key (a read or mute in another tab, or
   * this tab's own echo), it reloads the DM list so the rail's Unread DMs
   * list follows the badge.
   */
  private _handleOwnReadStateSSE(e: Event): void {
    type ReadStateData = {
      conversationKey?: string;
      userId?: string;
      unread?: boolean;
      muted?: boolean;
    };
    const detail = (e as CustomEvent).detail as
      | ({ data?: ReadStateData } & ReadStateData)
      | undefined;
    const eventData: ReadStateData | undefined = detail?.data ?? detail;
    const key = eventData?.conversationKey || '';
    const userId = this.pageData?.user?.id;
    if (!key || !userId || eventData?.userId !== userId) return;
    if (eventData?.unread !== true) {
      // The user read or muted a DM: reload so the rail's Unread DMs list
      // follows the badge, unless this is the immediate echo of a DM read
      // already handled locally by `_handleReadStateUpdated`.
      if (key.startsWith('dm:')) {
        const isMuteChange = typeof eventData?.muted === 'boolean';
        const localReadAt = this._localDMReadAt.get(key);
        if (
          !isMuteChange &&
          localReadAt !== undefined &&
          Date.now() - localReadAt < OWN_READ_ECHO_MS
        ) {
          this._localDMReadAt.delete(key);
          return;
        }
        const eventAt = e.timeStamp > 0 ? e.timeStamp : chatLoadClock();
        this._scheduleDMListRefresh(eventAt);
      }
      return;
    }

    if (key.startsWith('dm:')) {
      const parts = key.split(':');
      let peerId = '';
      if (parts.length === 5) {
        if (parts[1] === 'user' && parts[2] === userId) peerId = parts[4];
        else if (parts[3] === 'user' && parts[4] === userId) peerId = parts[2];
      }
      this.applyDMMarkedUnread(peerId);
      this.suppressOpenThreadAutoAdvance(key);
      return;
    }

    const rail = this.shadowRoot?.querySelector('scion-chat-space-rail') as
      | import('../shared/chat/chat-space-rail.js').ScionChatSpaceRail
      | null;
    rail?.markThreadUnread(key);
    this.suppressOpenThreadAutoAdvance(key);
  }

  /**
   * Record that a DM peer's conversation was just marked unread: add it to
   * the unread-dot list unless the DM is muted (muting suppresses the dot
   * regardless of why the watermark moved — #1029 — so a mark-unread on a
   * muted DM rewinds the watermark without ever showing a dot for it), and —
   * regardless of mute — update `v2DMInfoByPeerId[peerId].hasUnread` so the
   * members sidebar's `canMarkUnread` sees the change immediately.
   *
   * Without this second part the map only refreshes on the next
   * `loadUnreadDMPeers` (on connect, an inbound message, a normal /read, or
   * the 60s fallback poll), so "Mark unread" would stay offered after a
   * successful click until that next refresh — up to 60s on a quiet DM,
   * muted or not, since `/chat/dms` reports `hasUnread` independently of
   * mute.
   *
   * It also puts the DM back in the rail's Unread DMs list (`v2DMList`) and
   * reloads the DM list, so the list moves with the badge, which refreshes
   * on the same event.
   */
  private applyDMMarkedUnread(peerId: string): void {
    if (!peerId) return;
    const info = this.v2DMInfoByPeerId[peerId];
    if (info && !info.hasUnread) {
      this.v2DMInfoByPeerId = { ...this.v2DMInfoByPeerId, [peerId]: { ...info, hasUnread: true } };
    }
    // The rail's Unread DMs list shows it again at once, as the badge does
    // on the same event; the reload then confirms from the server (and adds
    // the DM if the list did not have it yet).
    if (this.v2DMList.some((dm) => dm.peerId === peerId && !dm.hasUnread)) {
      this.v2DMList = this.v2DMList.map((dm) =>
        dm.peerId === peerId ? { ...dm, hasUnread: true } : dm
      );
    }
    this._scheduleDMListRefresh();
    if (this.v2UnreadFromIds.includes(peerId) || info?.muted) return;
    this.v2UnreadFromIds = [...this.v2UnreadFromIds, peerId];
  }

  /**
   * If `key` is the conversation currently open in the center panel, tell it
   * directly to suppress auto-advance. Used both by the SSE path above (for
   * this tab's own echo, and other tabs) and, more importantly, right after
   * this tab's own "Mark unread" POST succeeds — same-tab suppression must
   * not wait on the SSE round trip.
   */
  private suppressOpenThreadAutoAdvance(key: string): void {
    if (!key || this.v2Conversation?.conversationKey !== key) return;
    const thread = this.shadowRoot?.querySelector('scion-chat-thread') as
      | import('../shared/chat/chat-thread.js').ScionChatThread
      | null;
    thread?.suppressAutoAdvance();
  }

  /**
   * The rail's own "Mark unread" click succeeded — same-tab suppression path.
   * The DM/members equivalent is handled inline in handleMemberMarkedUnread
   * since it also needs the peerId for the dot.
   */
  private _handleConversationMarkedUnread(e: Event): void {
    const detail = (e as CustomEvent).detail as { conversationKey?: string } | undefined;
    if (detail?.conversationKey) this.suppressOpenThreadAutoAdvance(detail.conversationKey);
  }

  private handleChatMessage(e: Event): void {
    // A message can move People or Threads recency — a DM message affects
    // People, a thread message affects Threads — and the event detail
    // doesn't cheaply distinguish which without parsing the full envelope
    // this handler otherwise ignores, so mark both stale, and Agents
    // recency with them.
    this._markPaletteGroupsDirty('people', 'threads');
    this._markAgentDmsStale();

    // The sender is done typing once their message arrives — clear the avatar
    // overlay immediately instead of letting the 6s expiry run out.
    const detail = (e as CustomEvent).detail as { data?: { senderId?: string } } | undefined;
    const eventData = (detail?.data ?? detail) as Record<string, unknown> | undefined;
    this.clearTypingForUser(eventData?.senderId as string | undefined);

    // A synthetic event stamped 0 would share any request: fall back to now.
    const eventAt = e.timeStamp > 0 ? e.timeStamp : chatLoadClock();

    // A DM message may create an unread DM or clear one — refresh the dots.
    // A space message cannot change DM unread state; an event without a key
    // (a lightweight one) might be a DM, so it refreshes too.
    if (mayChangeDMUnread(eventData)) {
      this._noteDMListChange(eventAt);
      this._dmDotsRefresh.schedule(eventAt);
    }

    // Auto-unarchive (design §3.6): no separate event is published when a new
    // message arrives in an archived conversation — clear archived state locally
    // and move it back to active in the rail. Hidden message types (such as
    // `mention` fan-out copies) are never rendered in web chat and must not
    // unarchive an archived conversation until a visible message arrives.
    const msgType = typeof eventData?.type === 'string' ? eventData.type : undefined;
    const msgSender = typeof eventData?.sender === 'string' ? eventData.sender : '';
    const msgRecipient = typeof eventData?.recipient === 'string' ? eventData.recipient : '';
    const isParticipantSystemEntry =
      msgType === 'system' && msgSender === 'system' && msgRecipient.startsWith('participant:');
    const msgKey =
      (typeof eventData?.conversationKey === 'string' && eventData.conversationKey) ||
      (typeof eventData?.threadId === 'string' && eventData.threadId) ||
      (typeof eventData?.topicId === 'string' && eventData.topicId) ||
      '';
    if (msgKey && !isHiddenMessageType(msgType) && !isParticipantSystemEntry) {
      if (this.v2Conversation?.conversationKey === msgKey && this.v2Conversation.archivedAt) {
        const { archivedAt: _dropped, ...rest } = this.v2Conversation;
        this.v2Conversation = rest;
      }
      const rail = this.shadowRoot?.querySelector('scion-chat-space-rail') as
        | import('../shared/chat/chat-space-rail.js').ScionChatSpaceRail
        | null;
      if (typeof rail?.isArchivedKey === 'function' && rail.isArchivedKey(msgKey)) {
        rail.handleIncomingMessageAutoUnarchive?.(msgKey);
        if (msgKey.startsWith('dm:')) {
          this._noteDMListChange(eventAt);
          this._dmDotsRefresh.schedule(eventAt);
        }
      }
    }

    // Reload the rail (trailing and capped, see _railReload).
    this._railReload.schedule(eventAt);
  }

  private handleChatTopic(e: Event): void {
    this._markPaletteGroupsDirty('threads');
    const eventDetail = (e as CustomEvent).detail as Record<string, unknown> | undefined;
    // Unwrap the notifyWithData envelope: { state, data: { action, topic: {...} } }
    const eventData = (eventDetail?.data ?? eventDetail) as Record<string, unknown> | undefined;
    const action = eventData?.action as string | undefined;
    const topic = eventData?.topic as Record<string, unknown> | undefined;
    const topicId = (topic?.id as string) || '';
    const projectId = (eventData?.projectId as string) || (topic?.projectId as string) || '';
    const newDefault = (topic?.defaultAgent as string) ?? '';
    const rail = this.shadowRoot?.querySelector('scion-chat-space-rail') as
      | import('../shared/chat/chat-space-rail.js').ScionChatSpaceRail
      | null;

    if (action === 'deleted') {
      if (conversationLifecycleEnabled()) {
        if (projectId && topicId) {
          rail?.handleTopicLifecycleEvent?.(projectId, 'deleted', topic);
        }
        if (topicId && this.v2Conversation?.conversationKey === topicId) {
          const isLocal = this._pendingLocalDeletes.has(topicId);
          this.handleResetView({ replace: true });
          if (!isLocal) showToast(CONVERSATION_DELETED_TOAST, 'warning');
        }
      }
      if (rail) void rail.reload?.();
      return;
    }

    if ((action === 'archived' || action === 'unarchived') && conversationLifecycleEnabled()) {
      if (projectId && topicId) {
        rail?.handleTopicLifecycleEvent?.(projectId, action, topic);
      }
      if (topicId && this.v2Conversation?.conversationKey === topicId) {
        if (action === 'archived') {
          const archivedAt =
            (typeof topic?.archivedAt === 'string' && topic.archivedAt) || new Date().toISOString();
          const conversationId =
            (typeof topic?.conversationId === 'string' && topic.conversationId) ||
            this.v2Conversation.conversationId;
          const next: V2ConversationState = { ...this.v2Conversation, archivedAt };
          if (conversationId) next.conversationId = conversationId;
          this.v2Conversation = next;
        } else {
          const { archivedAt: _dropped, ...rest } = this.v2Conversation;
          this.v2Conversation = rest;
        }
      }
      return;
    }

    // If this is the currently-viewed conversation, update defaultAgent directly
    // (and sync the rail's cached thread entry) and skip the rail reload to avoid
    // the parseV2Route race that overwrites defaultAgent on subsequent changes,
    // and to prevent sidebar flash.
    if (topicId && this.v2Conversation?.conversationKey === topicId) {
      if (this.v2Conversation.defaultAgent !== newDefault) {
        this.v2Conversation = {
          ...this.v2Conversation,
          defaultAgent: newDefault,
        };
      }
      rail?.updateThreadDefaultAgent(this.v2Conversation.projectId, topicId, newDefault);
      return;
    }

    // Skip reload for topics this client just created — already handled
    // optimistically by the rail's submitCreateThread.
    if (action === 'created' && topicId && rail?._recentlyCreatedTopicIds?.has(topicId)) {
      rail._recentlyCreatedTopicIds.delete(topicId);
      return;
    }

    // For other topic changes (rename, etc.), reload rail
    if (rail) void rail.reload();
  }

  /**
   * Handle a `chat.dm.lifecycle` SSE event (`deleted`, `archived`, `unarchived`).
   */
  private handleDMLifecycle(e: Event): void {
    this._markPaletteGroupsDirty('people');
    this._markAgentDmsStale();
    const eventAt = e.timeStamp > 0 ? e.timeStamp : chatLoadClock();
    this._noteDMListChange(eventAt);

    const detail = (e as CustomEvent).detail as Record<string, unknown> | undefined;
    const eventData = (detail?.data ?? detail) as Record<string, unknown> | undefined;
    const conversationKey = (eventData?.conversationKey as string) || '';
    const conversationId = (eventData?.conversationId as string) || '';
    const action = (eventData?.action as string) || '';
    if (!conversationKey || !action) return;

    if (action === 'deleted' || action === 'archived') {
      this.v2DMList = this.v2DMList.filter((d) => d.conversationKey !== conversationKey);
    }
    this._dmDotsRefresh.schedule(eventAt);

    const rail = this.shadowRoot?.querySelector('scion-chat-space-rail') as
      | import('../shared/chat/chat-space-rail.js').ScionChatSpaceRail
      | null;
    rail?.handleDMLifecycleEvent?.({ conversationKey, conversationId, action });

    if (this.v2Conversation?.conversationKey === conversationKey) {
      if (action === 'deleted') {
        const isLocal = this._pendingLocalDeletes.has(conversationKey);
        this.handleResetView({ replace: true });
        if (!isLocal) showToast(CONVERSATION_DELETED_TOAST, 'warning');
      } else if (action === 'archived') {
        const next: V2ConversationState = {
          ...this.v2Conversation,
          archivedAt: new Date().toISOString(),
        };
        if (conversationId) next.conversationId = conversationId;
        this.v2Conversation = next;
      } else if (action === 'unarchived') {
        const { archivedAt: _dropped, ...rest } = this.v2Conversation;
        this.v2Conversation = rest;
      }
    }
  }

  private handleRailConversationDeleting = (e: CustomEvent<{ conversationKey?: string }>): void => {
    const key = e.detail?.conversationKey;
    if (key) this._pendingLocalDeletes.add(key);
  };

  private handleRailConversationDeleteSettled = (
    e: CustomEvent<{ conversationKey?: string }>
  ): void => {
    const key = e.detail?.conversationKey;
    if (key) this._pendingLocalDeletes.delete(key);
  };

  private handleBulkCleanupDeleting = (e: CustomEvent<BulkCleanupDeletingDetail>): void => {
    for (const key of e.detail?.keys ?? []) {
      if (key) this._pendingLocalDeletes.add(key);
    }
  };

  private handleBulkCleanupDeleteSettled = (e: CustomEvent<BulkCleanupDeletingDetail>): void => {
    for (const key of e.detail?.keys ?? []) {
      if (key) this._pendingLocalDeletes.delete(key);
    }
  };

  private handleBulkCleanupCompleted = (e: CustomEvent<BulkCleanupCompletedDetail>): void => {
    const { items, mode } = e.detail;
    const mutated = items.filter((i) => i.status === 'deleted' || i.status === 'archived');
    if (mutated.length === 0) return;

    if (mode === 'direct') {
      this._markPaletteGroupsDirty('people');
      this._markAgentDmsStale();
      const removedKeys = new Set(mutated.map((i) => i.key));
      this.v2DMList = this.v2DMList.filter((d) => !removedKeys.has(d.conversationKey));
      this._scheduleDMListRefresh();
    } else {
      this._markPaletteGroupsDirty('threads');
    }

    const openKey = this.v2Conversation?.conversationKey;
    if (!openKey) return;
    const openMatch = mutated.find((i) => i.key === openKey);
    if (!openMatch) return;
    if (openMatch.status === 'deleted') {
      this.handleResetView({ replace: true });
    } else if (openMatch.status === 'archived') {
      const next: V2ConversationState = {
        ...this.v2Conversation!,
        archivedAt: openMatch.archivedAt || new Date().toISOString(),
      };
      if (openMatch.conversationId) next.conversationId = openMatch.conversationId;
      this.v2Conversation = next;
    }
  };

  private handleRailConversationDeleted = (
    e: CustomEvent<{ conversationKey?: string; isDM?: boolean }>
  ): void => {
    const key = e.detail?.conversationKey;
    if (!key) return;
    if (e.detail?.isDM) {
      this._markPaletteGroupsDirty('people');
      this._markAgentDmsStale();
      this.v2DMList = this.v2DMList.filter((d) => d.conversationKey !== key);
      this._scheduleDMListRefresh();
    } else {
      this._markPaletteGroupsDirty('threads');
    }
    if (this.v2Conversation?.conversationKey === key) {
      this.handleResetView({ replace: true });
    }
  };

  private handleRailConversationArchived = (
    e: CustomEvent<{
      conversationKey?: string;
      conversationId?: string;
      archivedAt?: string;
      isDM?: boolean;
    }>
  ): void => {
    const key = e.detail?.conversationKey;
    if (!key) return;
    if (e.detail?.isDM) {
      this.v2DMList = this.v2DMList.filter((d) => d.conversationKey !== key);
      this._scheduleDMListRefresh();
    }
    if (this.v2Conversation?.conversationKey === key) {
      const next: V2ConversationState = {
        ...this.v2Conversation,
        archivedAt: e.detail?.archivedAt || new Date().toISOString(),
      };
      if (e.detail?.conversationId) next.conversationId = e.detail.conversationId;
      this.v2Conversation = next;
    }
  };

  private handleRailConversationUnarchived = (
    e: CustomEvent<{ conversationKey?: string; isDM?: boolean }>
  ): void => {
    const key = e.detail?.conversationKey;
    if (!key) return;
    if (e.detail?.isDM) {
      this._scheduleDMListRefresh();
    }
    if (this.v2Conversation?.conversationKey === key && this.v2Conversation.archivedAt) {
      const { archivedAt: _dropped, ...rest } = this.v2Conversation;
      this.v2Conversation = rest;
    }
  };

  private handleRailDMReadStateChanged = (
    e: CustomEvent<{ conversationKey?: string; hasUnread?: boolean }>
  ): void => {
    const key = e.detail?.conversationKey;
    if (!key || typeof e.detail?.hasUnread !== 'boolean') return;
    this._noteDMListChange();
    this.v2DMList = this.v2DMList.map((d) =>
      d.conversationKey === key ? { ...d, hasUnread: e.detail.hasUnread === true } : d
    );
  };

  /**
   * Resolve `conversationId` and `archivedAt` for an open DM when opened from
   * a path that does not carry archive metadata (deep link, Starred rail,
   * members sidebar, quick switcher, notification).
   */
  private async resolveOpenDMArchivedState(conversationKey: string, navSeq: number): Promise<void> {
    if (!conversationLifecycleEnabled() || !conversationKey) return;
    const rail = this.shadowRoot?.querySelector('scion-chat-space-rail') as
      | import('../shared/chat/chat-space-rail.js').ScionChatSpaceRail
      | null;
    const archivedDMs =
      typeof rail?.getArchivedDMs === 'function' ? rail.getArchivedDMs() : undefined;
    const archivedDMsLoaded =
      typeof rail?.hasLoadedArchivedDMs === 'function' ? rail.hasLoadedArchivedDMs() : false;
    const meta = await lookupDMConversationMeta(conversationKey, {
      activeDMs: this.v2DMList,
      ...(archivedDMs ? { archivedDMs } : {}),
      archivedDMsLoaded,
    });
    if (!meta) return;
    if (this._userNavSeq !== navSeq || this.v2Conversation?.conversationKey !== conversationKey) {
      return;
    }
    const conv = this.v2Conversation;
    const nextConvId = meta.conversationId || conv.conversationId;
    const nextArchivedAt = meta.archivedAt;
    if (nextConvId === conv.conversationId && nextArchivedAt === conv.archivedAt) return;
    const next: V2ConversationState = { ...conv };
    if (nextConvId) next.conversationId = nextConvId;
    if (nextArchivedAt) next.archivedAt = nextArchivedAt;
    else delete next.archivedAt;
    this.v2Conversation = next;
  }

  private handleBannerUnarchive = async (): Promise<void> => {
    const conv = this.v2Conversation;
    if (!conv || !conv.archivedAt || this.unarchivingConversation) return;
    let convId = conv.conversationId;
    if (!convId && !conv.isDM) {
      try {
        const res = await apiFetch(
          `/api/v1/chat/topics/${encodeURIComponent(conv.conversationKey)}`,
          { cache: 'no-store' }
        );
        if (res.ok) {
          const data = (await res.json()) as { conversationId?: string };
          convId = data.conversationId;
        }
      } catch {
        // handled below
      }
    } else if (!convId && conv.isDM) {
      const rail = this.shadowRoot?.querySelector('scion-chat-space-rail') as
        | import('../shared/chat/chat-space-rail.js').ScionChatSpaceRail
        | null;
      const archivedDMs =
        typeof rail?.getArchivedDMs === 'function' ? rail.getArchivedDMs() : undefined;
      const archivedDMsLoaded =
        typeof rail?.hasLoadedArchivedDMs === 'function' ? rail.hasLoadedArchivedDMs() : false;
      const meta = await lookupDMConversationMeta(conv.conversationKey, {
        activeDMs: this.v2DMList,
        ...(archivedDMs ? { archivedDMs } : {}),
        archivedDMsLoaded,
        requireConversationId: true,
      });
      convId = meta?.conversationId;
    }
    if (!convId) {
      showToast('Could not unarchive conversation.', 'danger');
      return;
    }
    this.unarchivingConversation = true;
    try {
      const result = await unarchiveConversation(convId);
      if (!result.ok) {
        showToast(result.errorMessage || 'Failed to unarchive conversation', 'danger');
        return;
      }
      if (this.v2Conversation?.conversationKey === conv.conversationKey) {
        const { archivedAt: _dropped, ...rest } = this.v2Conversation;
        this.v2Conversation = rest;
      }
      const rail = this.shadowRoot?.querySelector('scion-chat-space-rail') as
        | import('../shared/chat/chat-space-rail.js').ScionChatSpaceRail
        | null;
      rail?.markConversationUnarchived(
        conv.conversationKey,
        conv.isDM ? undefined : conv.projectId
      );
      if (conv.isDM) {
        this._scheduleDMListRefresh();
      } else if (rail) {
        void rail.reload();
      }
    } catch (err) {
      showToast(err instanceof Error ? err.message : 'Failed to unarchive conversation', 'danger');
    } finally {
      this.unarchivingConversation = false;
    }
  };

  private handleThreadMessageSent = (e: CustomEvent<{ conversationKey?: string }>): void => {
    const key = e.detail?.conversationKey;
    if (!key) return;
    if (this.v2Conversation?.conversationKey === key && !this.v2Conversation.isDM) {
      void this.loadConversationParticipants(this.v2Conversation);
    }
    if (this.v2Conversation?.conversationKey === key && this.v2Conversation.archivedAt) {
      const { archivedAt: _dropped, ...rest } = this.v2Conversation;
      this.v2Conversation = rest;
      const rail = this.shadowRoot?.querySelector('scion-chat-space-rail') as
        | import('../shared/chat/chat-space-rail.js').ScionChatSpaceRail
        | null;
      rail?.markConversationUnarchived(
        key,
        this.v2Conversation.isDM ? undefined : this.v2Conversation.projectId
      );
      if (this.v2Conversation.isDM) {
        this._scheduleDMListRefresh();
      } else if (rail) {
        void rail.reload();
      }
    }
  };

  /**
   * Handle a `chat.thread_group` SSE event: hand the group snapshot to the
   * rail, which applies it in place when project thread groups are on
   * (it ignores the event otherwise).
   */
  private handleChatThreadGroup(e: Event): void {
    const detail = (e as CustomEvent).detail as Record<string, unknown> | undefined;
    // Unwrap the notifyWithData envelope: { state, data: { projectId, action, group } }
    const data = (detail?.data ?? detail) as Record<string, unknown> | undefined;
    const projectId = typeof data?.projectId === 'string' ? data.projectId : '';
    const action = typeof data?.action === 'string' ? data.action : '';
    if (!projectId || !action) return;
    const rail = this.shadowRoot?.querySelector('scion-chat-space-rail') as
      | import('../shared/chat/chat-space-rail.js').ScionChatSpaceRail
      | null;
    rail?.applyThreadGroupEvent(projectId, action, data?.group);
  }

  /**
   * Handle a `chat.participant` SSE event: refresh active group conversation
   * participant state when the event matches the open group conversation.
   */
  private handleChatParticipant(e: Event): void {
    const conv = this.v2Conversation;
    if (!conv || conv.isDM) return;
    const detail = (e as CustomEvent).detail as Record<string, unknown> | undefined;
    const data = (detail?.data ?? detail) as Record<string, unknown> | undefined;
    const conversationId = typeof data?.conversationId === 'string' ? data.conversationId : '';
    const topicKey = typeof data?.topicKey === 'string' ? data.topicKey : '';
    const matchesConvId =
      Boolean(conversationId) &&
      (conversationId === conv.conversationId ||
        conversationId === this._resolvedGroupConversationId);
    const matchesTopicKey = Boolean(topicKey) && topicKey === conv.conversationKey;
    if (matchesConvId || matchesTopicKey) {
      void this.loadConversationParticipants(conv);
    }
  }

  /**
   * Handle a `dm.promoted` SSE event. If the currently-viewed DM was promoted
   * (possibly from another tab), navigate to the new thread and remove the DM
   * from the switcher cache.
   */
  private handleDMPromoted(e: Event): void {
    // A promoted DM disappears from People recency and appears as a new
    // Threads row, so mark both groups stale, and Agents recency with them.
    this._markPaletteGroupsDirty('people', 'threads');
    this._markAgentDmsStale();
    this._noteDMListChange();
    const detail = (e as CustomEvent).detail as Record<string, unknown> | undefined;
    const eventData = (detail?.data ?? detail) as Record<string, unknown> | undefined;
    const oldConversationKey = eventData?.oldConversationKey as string | undefined;
    const newTopic = eventData?.newTopic as
      | {
          id: string;
          projectId: string;
          name: string;
          defaultAgent?: string;
        }
      | undefined;
    if (!oldConversationKey || !newTopic) return;

    // If we're currently viewing the promoted DM, navigate to the new thread
    // — unless the user is typing in it. This event is server-pushed (the
    // promotion may come from another tab or device), so moving them would
    // pull the conversation out from under their draft; offer a link to the
    // new thread instead and leave them where they are. A promotion this
    // page started itself (still awaiting its POST) is not an interruption:
    // its own completion moves the user, so offering a link too would leave
    // a stale toast behind.
    if (this.v2Conversation?.conversationKey === oldConversationKey) {
      this.promoteDialogOpen = false;
      if (!this.promoteLoading && this.isComposingInConversation()) {
        this.showPromotedThreadLinkToast(newTopic);
      } else {
        this.navigateToPromotedThread(newTopic);
        this.showPromoteToast(`Conversation promoted to #${newTopic.name}`, 'success');
      }
    }

    // Reload the space rail so the new thread appears
    const rail = this.shadowRoot?.querySelector('scion-chat-space-rail') as
      | import('../shared/chat/chat-space-rail.js').ScionChatSpaceRail
      | null;
    if (rail) void rail.reload();
  }

  /**
   * Take down the promoted-DM link toast. It persists until dismissed, so
   * the page removes it itself once it no longer applies: the user moved
   * to another conversation, or this page is going away.
   */
  private dismissPromotedThreadLinkToast(): void {
    const toast = this._promotedThreadToast;
    this._promotedThreadToast = null;
    toast?.remove();
  }

  /** Whether the user has a draft in, or focus on, the open composer. */
  private isComposingInConversation(): boolean {
    const thread = this.shadowRoot?.querySelector('scion-chat-thread') as
      | import('../shared/chat/chat-thread.js').ScionChatThread
      | null;
    return thread?.isComposing ?? false;
  }

  /**
   * Tell the user the DM they are typing in was promoted, with a link to the
   * new thread (routed client-side by the document click handler). Built
   * from DOM nodes, not markup, since the thread name is user content.
   */
  private showPromotedThreadLinkToast(topic: {
    id: string;
    projectId: string;
    name: string;
  }): void {
    const slug = this._projectIdToSlug.get(topic.projectId);
    const path = slug
      ? `/chat/${encodeURIComponent(slug)}/${encodeURIComponent(topic.id)}`
      : `/chat/space/${encodeURIComponent(topic.projectId)}/thread/${encodeURIComponent(topic.id)}`;
    // One at a time: a newer promotion replaces any link still showing.
    this.dismissPromotedThreadLinkToast();
    const alert = Object.assign(document.createElement('sl-alert'), {
      variant: 'primary',
      closable: true,
      // Stays until dismissed or followed: the user was busy typing and
      // may not look up for a while.
      duration: Infinity,
    });
    alert.classList.add('dm-promoted-toast');
    const icon = document.createElement('sl-icon');
    icon.setAttribute('name', 'info-circle');
    icon.setAttribute('slot', 'icon');
    const link = document.createElement('a');
    link.href = path;
    link.textContent = `Open #${topic.name}`;
    link.addEventListener('click', () => (alert as unknown as { hide(): void }).hide?.());
    alert.append(icon, 'This conversation was promoted to a thread. ', link);
    this._promotedThreadToast = alert;
    document.body.appendChild(alert);
    void (alert as unknown as { toast?(): Promise<void> }).toast?.();
  }

  private handleThreadSelect(e: CustomEvent): void {
    this.navigateToThread(
      e.detail as {
        conversationKey: string;
        conversationId?: string;
        projectId: string;
        projectSlug?: string;
        threadName: string;
        defaultAgent?: string;
        archivedAt?: string;
        messageFilter?: 'starred';
      }
    );
  }

  /** The center filter a rail selection asks for. */
  private railSelectionFilter(requested: 'starred' | undefined): ChatMessageFilter {
    return requested === 'starred' ? 'starred' : '';
  }

  /**
   * The user picked a rail filter. With a conversation open, Starred shows
   * it as the starred-only center at once (its empty state when it has no
   * stars), and All or Unread return a starred-only center to full
   * context; each is a new history entry, as other filter changes are.
   */
  private handleRailFilterChange = (e: CustomEvent<RailFilterChangeDetail>): void => {
    const conv = this.v2Conversation;
    if (!conv) return;
    const path = stripBasePath(window.location.pathname);
    if (!isChatConversationPath(path)) return;
    const filter = this.railSelectionFilter(e.detail?.filter === 'starred' ? 'starred' : undefined);
    if (filter === this.centerMessageFilter) return;
    ++this._userNavSeq;
    this.pushChatPath(`${path}${searchWithMessageFilter(window.location.search, filter)}`);
    this.centerMessageFilter = filter;
  };

  /**
   * In-page thread navigation shared by the space rail's `thread-select`
   * event and the palette's Threads group selection
   * (`_handlePaletteSelect`) — the one routine both callers share, so they
   * route identically. Prefers
   * `detail.projectSlug` (the target's own known slug) over a locally cached
   * one for the same project ID, then falls back to the `_projectIdToSlug`
   * map; when neither exists, routes by project ID rather than guessing
   * another project's slug — `_slugToProjectId`'s own keys are never
   * consulted here as a fallback.
   */
  private navigateToThread(detail: {
    conversationKey: string;
    conversationId?: string;
    projectId: string;
    projectSlug?: string;
    threadName: string;
    defaultAgent?: string;
    archivedAt?: string;
    messageFilter?: 'starred';
  }): void {
    ++this._userNavSeq;
    // Determine the slug for the readable URL
    const slug = detail.projectSlug || this._projectIdToSlug.get(detail.projectId) || '';

    // Cache the mapping if we received a slug
    if (slug && detail.projectId) {
      this._slugToProjectId.set(slug, detail.projectId);
      const slugChanged = this._projectIdToSlug.get(detail.projectId) !== slug;
      this._projectIdToSlug.set(detail.projectId, slug);
      if (slugChanged) this._refreshPaletteAgentRows();
    }

    // Set up conversation state directly (avoid page recreation from navigateTo
    // which destroys and recreates the page element, causing visible flicker).
    const nextConv: V2ConversationState = {
      conversationKey: detail.conversationKey,
      projectId: detail.projectId,
      projectSlug: slug,
      threadName: detail.threadName,
      defaultAgent: detail.defaultAgent || '',
      isDM: false,
      peerName: '',
      peerId: '',
      peerKind: 'user',
    };
    if (detail.conversationId) nextConv.conversationId = detail.conversationId;
    if (detail.archivedAt) nextConv.archivedAt = detail.archivedAt;
    this.v2Conversation = nextConv;
    this.mobilePanel = 'center';

    // Update the URL in place to avoid page recreation flicker
    let threadPath: string;
    if (slug) {
      threadPath = `/chat/${encodeURIComponent(slug)}/${encodeURIComponent(detail.conversationKey)}`;
    } else {
      threadPath = `/chat/space/${encodeURIComponent(detail.projectId)}/thread/${encodeURIComponent(detail.conversationKey)}`;
    }
    // A Starred rail row opens the starred-only center (the filter is part of
    // the URL); any other selection opens full context.
    const filter = this.railSelectionFilter(detail.messageFilter);
    this.pushChatPath(threadPath + searchWithMessageFilter('', filter));
    this.centerMessageFilter = filter;

    dispatchPageTitle(this, `#${detail.threadName}`, 'Chat');
    void this.loadV2Members(detail.projectId);
  }

  /** Reset to the global /chat view (no conversation selected). */
  private handleResetView(opts?: Event | { replace?: boolean }): void {
    ++this._userNavSeq;
    this.v2Conversation = null;
    this.v2ExpandedSpaceId = '';
    this.v2MembersExpanded = true; // Always show tray in base view
    // No conversation to show — put the mobile view back on the rail.
    this.mobilePanel = 'left';
    // Navigate to bare /chat (replace on deletion so Back does not return to a dead URL)
    if (opts && 'replace' in opts && opts.replace) {
      this.clearRouteOpenPanel();
      void replaceRoute('/chat');
    } else {
      this.pushChatPath('/chat');
    }
    dispatchPageTitle(this, '', 'Chat');
    // Reload hub-level members for the sidebar. A reset while the hub view
    // is already shown (a click on the rail's empty area) is the same view.
    void this.loadHubMembers({ sameView: true });
  }

  /**
   * Thread metadata already resolved for this conversation. A URL only
   * carries the topic ID, so parseV2Route rebuilds the conversation from
   * scratch on every re-parse (the rail loading triggers one) — without
   * carrying the name and default agent forward they would be dropped and
   * re-fetched each time.
   */
  private knownThreadMeta(conversationKey: string): ThreadMeta {
    const conv = this.v2Conversation;
    if (!conv || conv.isDM || conv.conversationKey !== conversationKey) {
      return { threadName: '', defaultAgent: '' };
    }
    return { threadName: conv.threadName, defaultAgent: conv.defaultAgent };
  }

  /** Title the page for a thread and fetch whatever the route did not carry. */
  private applyThreadMeta(conversationKey: string, known: ThreadMeta): void {
    dispatchPageTitle(this, known.threadName ? `#${known.threadName}` : 'Thread', 'Chat');
    if (!known.threadName || !known.defaultAgent) {
      void this.fetchThreadDetails(conversationKey);
    }
  }

  /**
   * Fetch a thread's name and default agent from the topic detail endpoint.
   * Deep links, reloads and Forward arrive with only the topic ID in the URL,
   * so this is the only source of the name the header renders.
   */
  private async fetchThreadDetails(conversationKey: string): Promise<void> {
    try {
      const res = await apiFetch(`/api/v1/chat/topics/${encodeURIComponent(conversationKey)}`, {
        cache: 'no-store',
      });
      if (!res.ok) return;
      const data = (await res.json()) as {
        name?: string;
        defaultAgent?: string;
        conversationId?: string;
        archivedAt?: string;
      };
      const conv = this.v2Conversation;
      // The user may have moved on while the request was in flight.
      if (!conv || conv.conversationKey !== conversationKey) return;
      const updated: V2ConversationState = {
        ...conv,
        threadName: data.name || conv.threadName,
        defaultAgent: data.defaultAgent ?? '',
      };
      if (data.conversationId) updated.conversationId = data.conversationId;
      if (data.archivedAt) updated.archivedAt = data.archivedAt;
      else delete updated.archivedAt;
      this.v2Conversation = updated;
      if (data.name) {
        dispatchPageTitle(this, `#${data.name}`, 'Chat');
      }
    } catch {
      // Non-critical — the thread still works without its metadata
    }
  }

  /** Handle default-agent-changed from the thread component. Updates local state and cached rail entry in place. */
  private handleDefaultAgentChanged(e: CustomEvent): void {
    const detail = e.detail as { defaultAgent: string };
    const newDefault = detail.defaultAgent || '';
    if (this.v2Conversation) {
      this.v2Conversation = {
        ...this.v2Conversation,
        defaultAgent: newDefault,
      };
      const rail = this.shadowRoot?.querySelector('scion-chat-space-rail') as
        | import('../shared/chat/chat-space-rail.js').ScionChatSpaceRail
        | null;
      rail?.updateThreadDefaultAgent(
        this.v2Conversation.projectId,
        this.v2Conversation.conversationKey,
        newDefault
      );
      this._markPaletteGroupsDirty('threads');
    }
  }

  /**
   * Name an open user DM whose peer the page does not hold (the hub view
   * lists only a bounded page of users): look the user up by id, once per
   * id (see `resolveUser`), and apply the name only while that DM is still
   * open with no name from elsewhere (the DM list may have named it first).
   */
  private async resolveUserPeerName(conversationKey: string, peerId: string): Promise<void> {
    const user = await resolveUser(peerId);
    if (!user) return;
    const conv = this.v2Conversation;
    if (!conv?.isDM || conv.conversationKey !== conversationKey || conv.peerName) return;
    const peerName = userDisplayName(user);
    this.v2Conversation = { ...conv, peerName };
    dispatchPageTitle(this, peerName, 'Chat');
  }

  /**
   * Resolve DM peer info from the DM list endpoint. This handles the case
   * where the user navigates directly to /chat/dm/{key} (e.g., page refresh)
   * and the peer metadata is not populated from the rail click event.
   */
  private async resolveDMPeerInfo(key: string): Promise<void> {
    try {
      // Peer metadata does not change under a DM, so a list loaded moments
      // ago (at startup, by the page) answers this as well.
      const body = await chatDMsLoad.load({ maxAgeMs: CHAT_STARTUP_REUSE_MS });
      if (!body) return;
      const data = body as {
        dms?: Array<{
          conversationKey: string;
          peerName?: string;
          peerEmail?: string;
          peerId: string;
          peerKind: 'user' | 'agent';
          peerSlug?: string;
          muted?: boolean;
        }>;
      };
      const dm = data.dms?.find((d) => d.conversationKey === key);
      if (dm && this.v2Conversation?.conversationKey === key) {
        const peerName =
          dm.peerName || dm.peerSlug || dm.peerEmail || this.v2Conversation.peerName || dm.peerId;
        this.v2Conversation = {
          ...this.v2Conversation,
          peerName,
          peerId: dm.peerId,
          peerKind: dm.peerKind,
          muted: dm.muted === true,
        };
        dispatchPageTitle(this, peerName, 'Chat');
      }
    } catch {
      // Non-critical — the DM will still work, just without a resolved peer name.
    }
  }

  /**
   * Resolve a DM by peer ID. Used when the URL is /chat/dm/<peerId>
   * (the clean peer-ID format) on page refresh or back-button navigation.
   * Fetches the DM list to find a matching DM, or determines the peer kind
   * from the agents/users API to construct the DM key.
   */
  private async resolveDMByPeerId(
    peerId: string,
    peerKind: 'user' | 'agent' = 'user',
    displayName = '',
    opts: { fromRoute?: boolean } = {}
  ): Promise<void> {
    // A lookup can be overtaken while it awaits. A route-driven one opens the
    // DM only if the URL still names this peer and its DM is not already open
    // (a re-parse on rail-loaded starts another); one the user started opens
    // it only if they have not navigated since, including by opening another
    // DM. Either way a late answer never moves the panel the user has since
    // moved. The URL alone cannot tell this for a user-started lookup: an
    // earlier lookup's own push changes it without the user doing anything.
    const startSeq = this._userNavSeq;
    const superseded = (): boolean =>
      opts?.fromRoute
        ? !this.routeNamesDMPeer(peerId) ||
          (!!this.v2Conversation?.isDM && this.v2Conversation.peerId === peerId)
        : this._userNavSeq !== startSeq;
    // A DM the user opened gets its own URL, as openDM gives it when the key
    // is known; otherwise the next re-parse of the old route would close it.
    const pushIfOpenedByUser = (dmKey: string): void => {
      if (!opts?.fromRoute) this.pushDMPath(dmKey);
    };

    // 1. Try to find an existing DM via the DM list API (no user ID needed).
    try {
      // A route-driven lookup (startup, deep link, the re-parse after
      // rail-loaded) shares the list loaded moments ago; a DM missing from
      // it falls through to the steps below, which build the key without
      // the list. A DM the user opens fetches afresh: it may be brand new.
      const body = await chatDMsLoad.load(
        opts?.fromRoute ? { maxAgeMs: CHAT_STARTUP_REUSE_MS } : {}
      );
      if (body) {
        const data = body as {
          dms?: Array<{
            conversationKey: string;
            peerName?: string;
            peerEmail?: string;
            peerId: string;
            peerKind: 'user' | 'agent';
            peerSlug?: string;
            muted?: boolean;
          }>;
        };
        const dm = data.dms?.find((d) => d.peerId === peerId);
        if (dm) {
          if (superseded()) return;
          const peerName = dm.peerName || dm.peerSlug || dm.peerEmail || displayName || dm.peerId;
          this.v2Conversation = {
            conversationKey: dm.conversationKey,
            projectId: this.inheritedProjectId(),
            projectSlug: '',
            threadName: '',
            defaultAgent: '',
            isDM: true,
            peerName,
            peerId: dm.peerId,
            peerKind: dm.peerKind,
            muted: dm.muted === true,
          };
          this.mobilePanel = opts?.fromRoute ? this.takeRouteOpenPanel('center') : 'center';
          pushIfOpenedByUser(dm.conversationKey);
          dispatchPageTitle(this, peerName, 'Chat');
          void this.resolveOpenDMArchivedState(dm.conversationKey, this._userNavSeq);
          return;
        }
      }
    } catch {
      // continue to fallback
    }

    // 2. Try fetching user ID from /api/v1/auth/me (handles token-based auth).
    if (!this.pageData?.user?.id) {
      try {
        const authRes = await apiFetch('/api/v1/auth/me');
        if (authRes.ok) {
          const authData = (await authRes.json()) as { id?: string };
          if (authData.id && this.pageData) {
            if (this.pageData.user) {
              this.pageData.user.id = authData.id;
            } else {
              this.pageData = {
                ...this.pageData,
                user: { id: authData.id, email: '', name: '' },
              };
            }
          }
        }
      } catch {
        // continue
      }
    }

    // 3. Retry key construction with the potentially-refreshed user ID. A
    // lookup overtaken by now stops here, so it neither opens the DM nor
    // reports a missing identity.
    if (superseded()) return;
    const key = this.buildDMKey(peerId, peerKind);
    if (key) {
      this.v2Conversation = {
        conversationKey: key,
        projectId: this.inheritedProjectId(),
        projectSlug: '',
        threadName: '',
        defaultAgent: '',
        isDM: true,
        peerName: displayName,
        peerId,
        peerKind,
      };
      this.mobilePanel = opts?.fromRoute ? this.takeRouteOpenPanel('center') : 'center';
      pushIfOpenedByUser(key);
      dispatchPageTitle(this, displayName || 'DM', 'Chat');
      return;
    }

    // 4. Unable to resolve — log error.
    if (opts?.fromRoute) this.clearRouteOpenPanel();
    console.error('Unable to open DM — user identity not available. Please refresh the page.');
  }

  /**
   * Load hub-level members for the members sidebar when no specific
   * space/project is selected: the most recently seen users (one bounded,
   * shared `/api/v1/users` page; see `loadRecentUsers`) and every agent (the
   * agent store's hub list).
   *
   * Synchronous and fire-and-forget. Both loads start on a microtask, with
   * the generation captured here, so a disconnect landing right after the
   * call (which bumps the generation) starts nothing. Calls for the same
   * generation join the loads already running.
   *
   * The agents: the store coalesces the walk with every other caller (the
   * palettes), answers from memory once loaded, and keeps the list current
   * over SSE; the page retains the hub entry while connected, so every
   * ready snapshot after the first publish updates the sidebar (see
   * {@link _handleHubAgentSnapshot}). `options.refresh` (the fallback poll)
   * therefore asks the store only while the store's list is not ready (a
   * failed first load or revalidation), so in steady state it requests no
   * agent list. A ready list is shown: the snapshot listener publishes it.
   *
   * `options.sameView` marks a caller that re-shows `/chat`: the route
   * re-parse (which every rail reload runs) and a reset to the hub view.
   * When the hub view already owns the sidebar that is the same view, so
   * the view token is kept: a presence response still in flight is for this
   * view and merges, rather than being dropped with no trigger left to ask
   * again before the fallback poll. Coming from a space, it is bumped as
   * for any other call.
   */
  private loadHubMembers(options?: { refresh?: boolean; sameView?: boolean }): void {
    // Claim the sidebar for the hub view before anything else, so a project
    // or presence response still in flight from the view the user just left
    // is discarded even when this call only joins a load. A sameView call
    // while the hub already owns the sidebar keeps the token (see above):
    // nothing in flight belongs to another view.
    if (!options?.sameView || this._sidebarOwner !== 'hub') ++this._membersViewSeq;
    this._sidebarOwner = 'hub';
    // A space's members request still in flight can no longer publish (its
    // view token moved on); stop it.
    this._projectMembersAbort?.abort();
    this._projectMembersAbort = null;
    const generation = this._hubMembersGeneration;
    // A join call after this view's users load finished has nothing to load.
    const loadUsers = options?.refresh || this._hubUsersLoadedGeneration !== generation;
    const loadAgents = !options?.refresh || agentStore.peek(HUB_AGENTS_QUERY)?.status !== 'ready';
    queueMicrotask(() => {
      if (generation !== this._hubMembersGeneration) return;
      if (loadUsers) this._loadHubUsers(generation);
      if (loadAgents) void this._loadHubAgents(generation);
    });
  }

  /**
   * The hub view's agents from the agent store. Drops the result when the
   * hub view this load is for is no longer on screen: a conversation is
   * open, or the generation moved on (a conversation opened, or the page
   * disconnected). A failed or aborted load keeps the current list; the
   * next trigger (the fallback poll, a view re-parse) asks again.
   */
  private async _loadHubAgents(generation: number): Promise<void> {
    if (this._hubAgentsLoad?.generation === generation) return;
    this._hubAgentsLoad?.controller.abort();
    const load = { generation, controller: new AbortController() };
    this._hubAgentsLoad = load;
    try {
      const snapshot = await agentStore.ensure(HUB_AGENTS_QUERY, {
        signal: load.controller.signal,
      });
      // Every generation bump detaches this load; its signal rejects it
      // unless the store had already answered, and the generation check
      // catches that case. The conversation check covers the lag between a
      // conversation's assignment and updated()'s bump: a DM opened from the
      // hub view keeps the hub's claim, so in that window only this term
      // drops the result.
      if (this.v2Conversation || generation !== this._hubMembersGeneration) return;
      // A space claimed the sidebar meanwhile (on mobile, with no
      // conversation and no generation bump): its members stay.
      if (this._sidebarOwner !== 'hub') return;
      this._publishHubAgents(snapshot);
    } catch {
      // Non-critical — the sidebar keeps whatever it already had.
    } finally {
      if (this._hubAgentsLoad === load) this._hubAgentsLoad = null;
    }
  }

  /** Detach the sidebar's agent-store caller, if any; the walk goes on for other callers. */
  private _detachHubAgentsLoad(): void {
    this._hubAgentsLoad?.controller.abort();
    this._hubAgentsLoad = null;
  }

  /**
   * Every snapshot of the retained hub list: the palette's Agents group, and
   * the members sidebar while it shows the hub view. Snapshots holding a
   * loaded list reach the sidebar (see {@link hubSnapshotHasRows}); a walk's
   * progress and a failed first load leave it as it is.
   */
  private _handleHubAgentSnapshot(snapshot: AgentListSnapshot): void {
    this._handlePaletteAgentSnapshot(snapshot);
    if (!hubSnapshotHasRows(snapshot) || !this._sidebarShowsHubView()) return;
    this._publishHubAgents(snapshot);
  }

  /** Show the store's hub list as the sidebar's agents. Never seeds the global agent map. */
  private _publishHubAgents(snapshot: AgentListSnapshot): void {
    this._hubAgentsLive = true;
    const shown = this._hubAgentsPublished;
    if (shown && shown.rows === snapshot.agents && shown.members === this.v2AgentMembers) return;
    const members = snapshot.agents.map(hubAgentMember);
    this._hubAgentsPublished = { rows: snapshot.agents, members };
    this._agentMembersSource = 'hub';
    this.v2AgentMembers = members;
    this._rebuildHubRoster();
  }

  /**
   * The hub view's users, single-flight per generation: one bounded page of
   * the most recently seen users (see `loadRecentUsers`), shared page-wide
   * and reused for a few minutes, so neither a return to the hub view nor
   * the fallback poll walks the hub's whole user list. Users beyond that
   * page are reached through the sidebar's server-side search
   * ({@link _handleMemberSearch}) and kept in {@link _hubSearchedUsers}.
   */
  private _loadHubUsers(generation: number): void {
    if (this._hubUsersLoad?.generation === generation) return;
    const load = { generation };
    this._hubUsersLoad = load;
    void (async (): Promise<void> => {
      try {
        await this._fetchHubUsersOnce(generation);
      } finally {
        if (this._hubUsersLoad === load) this._hubUsersLoad = null;
      }
    })();
  }

  /**
   * Load the recent-users page and publish it. Publishes only on success —
   * a failed load leaves the list exactly as it was, so the sidebar never
   * blanks on error. Skips publishing if a conversation is open, the
   * generation moved on or a space claimed the sidebar by the time it lands.
   */
  private async _fetchHubUsersOnce(generation: number): Promise<void> {
    const page = await loadRecentUsers();
    if (!page) return;
    if (this.v2Conversation || generation !== this._hubMembersGeneration) return;
    // A space claimed the sidebar meanwhile: its members stay.
    if (this._sidebarOwner !== 'hub') return;
    this._hubRecentUsers = page.users;
    this.v2HumansTruncated = page.truncated;
    this._publishHubUsers();
    // A query still in the sidebar from before a view change searches again
    // for this view (its earlier results were cleared with that view).
    if (
      page.truncated &&
      this._hubSearchQuery &&
      this._hubSearchQuery !== this._hubSearchedQuery &&
      !this.v2HumanSearchPending
    ) {
      this.v2HumanSearchPending = true;
      void this._runHubUserSearch(this._hubSearchQuery);
    }
    this._hubUsersLoadedGeneration = generation;
    // The rail may have loaded first; presence waited for this list.
    this.maybeRefreshHubPresence();
  }

  /**
   * Show the recent-users page plus every user found by search as the hub
   * view's humans. Presence is carried over: the users endpoint has none.
   */
  private _publishHubUsers(): void {
    const currentPresence = new Map<string, 'active' | 'away' | 'idle'>();
    for (const h of this.v2HumanMembers) {
      if (h.presenceState) currentPresence.set(h.id, h.presenceState);
    }
    // De-dupe by id (keeping the first occurrence): a searched user may
    // also be on the recent page.
    const seenUserIds = new Set<string>();
    this.v2HumanMembers = [...this._hubRecentUsers, ...this._hubSearchedUsers.values()]
      .filter((u) => {
        if (seenUserIds.has(u.id)) return false;
        seenUserIds.add(u.id);
        return true;
      })
      // A deactivated user's hub status is 'suspended' (pkg/store/models.go
      // UserStatus*); the hub has no 'disabled' user status.
      .filter((u) => u.status !== 'suspended')
      .map((u) => ({
        id: u.id,
        kind: 'user' as const,
        displayName: userDisplayName(u),
        email: u.email || '',
        avatarUrl: u.avatarUrl || '',
        role: u.role || '',
        presenceState: currentPresence.get(u.id) || ('' as const),
      }));
    this._rebuildHubRoster();
  }

  /**
   * The members sidebar's people search, debounced. While the hub view
   * shows a truncated users list, a query asks the hub's server-side search
   * and adds the users it finds to the list (the sidebar filters what it
   * shows by the query itself). An empty query cancels a pending search.
   * `v2HumanSearchPending` is set from the keystroke until the search
   * settles, so the sidebar shows "Searching…" rather than "No matches".
   */
  private _handleMemberSearch(e: CustomEvent<{ query: string }>): void {
    const query = (e.detail?.query ?? '').trim();
    this._cancelHubUserSearch();
    this._hubSearchQuery = query;
    if (!query || !this.v2HumansTruncated) return;
    this.v2HumanSearchPending = true;
    this._hubSearchTimer = setTimeout(() => {
      this._hubSearchTimer = null;
      void this._runHubUserSearch(query);
    }, HUB_USER_SEARCH_DEBOUNCE_MS);
  }

  private async _runHubUserSearch(query: string): Promise<void> {
    this._hubSearchAbort?.abort();
    const controller = new AbortController();
    this._hubSearchAbort = controller;
    const generation = this._hubMembersGeneration;
    let users: DirectoryUser[] = [];
    try {
      users = await searchUsers(query, { signal: controller.signal });
    } catch {
      // Aborted: a newer query, a view change or a disconnect took over.
    } finally {
      if (this._hubSearchAbort === controller) {
        this._hubSearchAbort = null;
        this.v2HumanSearchPending = false;
      }
    }
    // A superseded search, or one for a view that is gone, adds nothing.
    if (controller.signal.aborted) return;
    if (this.v2Conversation || generation !== this._hubMembersGeneration) return;
    if (this._sidebarOwner !== 'hub') return;
    // Settled for this view, rows or not: not re-run until the view changes.
    this._hubSearchedQuery = query;
    if (!users.length) return;
    let added = false;
    for (const u of users) {
      if (!this._hubSearchedUsers.has(u.id)) added = true;
      this._hubSearchedUsers.set(u.id, u);
    }
    if (added) this._publishHubUsers();
  }

  /** Cancel a pending or in-flight people search. */
  private _cancelHubUserSearch(): void {
    if (this._hubSearchTimer !== null) clearTimeout(this._hubSearchTimer);
    this._hubSearchTimer = null;
    this._hubSearchAbort?.abort();
    this._hubSearchAbort = null;
    this.v2HumanSearchPending = false;
  }

  /**
   * Forget the people search's results and cancel it: on a generation
   * change, a space claiming the sidebar, and a disconnect. `keepQuery`
   * keeps the query, so the next hub view publish searches again.
   */
  private _resetHubSearch(options: { keepQuery: boolean }): void {
    this._cancelHubUserSearch();
    this._hubSearchedUsers.clear();
    this._hubSearchedQuery = '';
    if (!options.keepQuery) this._hubSearchQuery = '';
  }

  /**
   * The legacy `v2Members` roster (thread @-mention support) for the hub
   * view, rebuilt from whatever `v2HumanMembers` and `v2AgentMembers` are,
   * so a list that failed to load (kept as it was) is reflected too.
   */
  private _rebuildHubRoster(): void {
    this.v2Members = [
      ...this.v2HumanMembers.map((h) => ({
        id: h.id,
        name: h.displayName,
        email: h.email || '',
        avatarUrl: h.avatarUrl || '',
        kind: 'user' as const,
      })),
      ...this.v2AgentMembers.map((a) => ({
        id: a.id,
        name: a.displayName,
        email: '',
        slug: a.slug || '',
        kind: 'agent' as const,
        avatar: a.avatar,
      })),
    ];
  }

  /**
   * Fetch hub presence once per hub view: when both the hub users list
   * (which presence merges into; a space's members load clears its mark)
   * and the space IDs (which name the members endpoint to ask) are known,
   * whichever arrives second triggers it.
   */
  private maybeRefreshHubPresence(): void {
    const projectId = this._presenceProjectIds[0];
    if (this.v2Conversation || !projectId) return;
    if (this._hubUsersLoadedGeneration !== this._hubMembersGeneration) return;
    if (this._hubPresenceGeneration === this._hubMembersGeneration) return;
    void this.refreshHubMemberPresence(projectId);
  }

  /**
   * Fetch presence data from a space's members endpoint and merge it into the
   * hub-level human members list, so presence indicators render in the
   * global /chat view (the hub view's `/api/v1/users` page carries none). Called
   * by {@link maybeRefreshHubPresence} (once per hub view) and by the
   * fallback poll (a slow resync of what SSE keeps current in between).
   */
  private async refreshHubMemberPresence(projectId: string): Promise<void> {
    if (!projectId) return;
    // Claimed up front so a second trigger during the request does not ask
    // again; released below if the merge does not happen and no newer
    // request has claimed it since.
    this._hubPresenceGeneration = this._hubMembersGeneration;
    const claim = {};
    this._hubPresenceClaim = claim;
    let merged = false;
    // Captured, not bumped: this only merges presence fields into whatever
    // loadHubMembers/loadV2Members last populated, it doesn't replace that
    // view's arrays. If the view has since moved on, bail instead of
    // merging hub presence onto another view's members.
    const seq = this._membersViewSeq;
    try {
      const res = await apiFetch(
        `/api/v1/chat/spaces/${encodeURIComponent(projectId)}/members?include=humans`
      );
      if (!res.ok) return;
      const data = (await res.json()) as {
        humans?: Array<{ id: string; presenceState?: 'active' | 'away' | 'idle' | 'offline' | '' }>;
      };
      // Check after the last await, immediately before the first write —
      // a newer load could otherwise land in the window between the body
      // resolving and this check.
      if (seq !== this._membersViewSeq) return;
      merged = true;
      if (!data.humans?.length) return;

      // Build a lookup of userId → presenceState. Members present in the
      // response are authoritative — including those with no presence, so a
      // user who went offline loses their indicator instead of keeping a
      // stale one.
      const presenceMap = new Map<string, 'active' | 'away' | 'idle' | ''>();
      for (const h of data.humans) {
        const normalized =
          h.presenceState === 'active' || h.presenceState === 'away' || h.presenceState === 'idle'
            ? h.presenceState
            : '';
        presenceMap.set(h.id, normalized);
      }

      // Merge presence into existing hub members
      const updated = this.v2HumanMembers.map((m) => {
        const ps = presenceMap.get(m.id);
        return ps !== undefined && ps !== m.presenceState ? { ...m, presenceState: ps } : m;
      });

      if (updated.some((m, i) => m.presenceState !== this.v2HumanMembers[i].presenceState)) {
        this.v2HumanMembers = updated;
      }
    } catch {
      // Non-critical — presence will still update via SSE events
    } finally {
      // Not applied (failed, or the view moved on) and still the latest
      // request: let the next trigger retry.
      if (!merged && this._hubPresenceClaim === claim) {
        this._hubPresenceGeneration = null;
      }
    }
  }

  /**
   * Fetch DM conversations and extract peer IDs with unread messages
   * for the blue unread dot on member avatars. Resolves to whether the
   * list loaded (a pull-to-refresh reports a failure).
   */
  private async loadUnreadDMPeers(options: SharedLoadOptions = {}): Promise<boolean> {
    const requestId = ++this._unreadDMRequestId;
    try {
      const wallNow = Date.now();
      if (
        options.maxAgeMs !== undefined &&
        chatDMsLoad.startedAt() !== undefined &&
        chatDMsLoad.startedAt() === this._dmLoadEntryStartedAt &&
        wallNow - this._dmLoadEntryWallAt > options.maxAgeMs
      ) {
        chatDMsLoad.invalidate();
      }
      const beforeAt = chatDMsLoad.startedAt();
      const load = chatDMsLoad.load(options);
      const startedAt = chatDMsLoad.startedAt() ?? chatLoadClock();
      if (startedAt !== this._dmLoadEntryStartedAt) {
        this._dmLoadEntryStartedAt = startedAt;
        this._dmLoadEntryWallAt = wallNow;
      }
      // Record `_freshDMsLoad` only when `chatDMsLoad` started a new request
      // right now (same-tick post-change load) or joined an entry strictly
      // newer than `_dmListChangedAt`. A `maxAgeMs` poll joining an older
      // entry must not pin `_unreadCountSource` to pre-change data.
      const startedNow =
        beforeAt === undefined ||
        (options.maxAgeMs === undefined && options.startedAfter === undefined) ||
        (options.startedAfter !== undefined && beforeAt <= options.startedAfter) ||
        startedAt !== beforeAt;
      if (startedNow || startedAt > this._dmListChangedAt) {
        this._freshDMsLoad = { promise: load, startedAt };
      }
      const body = await load;
      if (!body) {
        if (this._freshDMsLoad?.promise === load) this._freshDMsLoad = null;
        return false;
      }
      const data = body as {
        dms?: Array<{
          conversationKey: string;
          peerId: string;
          peerKind: string;
          peerName?: string;
          peerSlug?: string;
          hasUnread: boolean;
          muted?: boolean;
          peerDeleted?: boolean;
          lastMessageId?: string;
        }>;
      };
      // A muted DM raises no dot: muting is the user saying "stop telling me
      // about this", and the avatar dot is the telling (#1029).
      // A newer call owns the dots; this one still loaded.
      if (requestId !== this._unreadDMRequestId) return true;
      const dmList: ChatDMListEntry[] = data?.dms || [];
      if (dmListSignature(dmList) !== dmListSignature(this.v2DMList)) {
        this.v2DMList = dmList;
      }
      const unreadIds = (data?.dms || [])
        .filter((dm) => dm.hasUnread && !dm.muted)
        .map((dm) => dm.peerId);
      // Only update if changed to avoid unnecessary re-renders
      if (
        unreadIds.length !== this.v2UnreadFromIds.length ||
        unreadIds.some((id, i) => id !== this.v2UnreadFromIds[i])
      ) {
        this.v2UnreadFromIds = unreadIds;
      }
      // Which members have an existing, non-empty DM, its key, mute state,
      // and real (mute-independent) unread state — the members sidebar's
      // "Mark unread" needs this to know what to act on, to hide itself for
      // a member with no DM (or a DM with no messages yet, which
      // mark-unread has nothing to do to) or one that is already unread
      // regardless of mute, and to know whether marking it unread should
      // push a dot at all.
      this.v2DMInfoByPeerId = Object.fromEntries(
        (data?.dms || [])
          .filter((dm) => !!dm.lastMessageId)
          .map((dm) => [
            dm.peerId,
            { key: dm.conversationKey, muted: dm.muted === true, hasUnread: dm.hasUnread === true },
          ])
      );
      return true;
    } catch {
      // Non-critical — unread dots just won't show
      return false;
    }
  }

  /**
   * Lightweight 60 s space fallback poll: fetches `?include=humans` and merges
   * only human membership + presence, preserving `v2AgentMembers` (kept live
   * via SSE and reconciled in full every 5th tick / on reconnect).
   */
  private async refreshSpaceHumans(projectId: string): Promise<void> {
    if (!projectId) return;
    const seq = this._membersViewSeq;
    try {
      const res = await apiFetch(
        `/api/v1/chat/spaces/${encodeURIComponent(projectId)}/members?include=humans`
      );
      if (!res.ok) return;
      const data = (await res.json()) as {
        humans?: Array<{
          id: string;
          displayName: string;
          email?: string;
          avatarUrl?: string;
          role?: string;
          presenceState?: 'active' | 'away' | 'idle' | 'offline' | '';
        }>;
      };
      if (seq !== this._membersViewSeq) return;
      if (this._sidebarOwner !== 'space' || this._sidebarSpaceId !== projectId) return;
      const humans = data.humans || [];
      this.v2HumanMembers = humans.map((h) => ({
        id: h.id,
        kind: 'user' as const,
        displayName: h.displayName,
        email: h.email || '',
        avatarUrl: h.avatarUrl || '',
        role: h.role || '',
        presenceState:
          h.presenceState === 'active' || h.presenceState === 'away' || h.presenceState === 'idle'
            ? h.presenceState
            : '',
      }));
      this.v2Members = [
        ...humans.map((h) => ({
          id: h.id,
          name: h.displayName,
          email: h.email || '',
          avatarUrl: h.avatarUrl || '',
          kind: 'user' as const,
        })),
        ...this.v2Members.filter((m) => m.kind === 'agent'),
      ];
    } catch {
      // Non-critical — next tick or reconnect will catch up
    }
  }

  private async loadV2Members(projectId: string): Promise<void> {
    if (!projectId) return;
    this._spacePollTicks = 0;
    const seq = ++this._membersViewSeq;
    // The sidebar is this project's now: the hub list stops updating it.
    this._sidebarOwner = 'space';
    this._sidebarSpaceId = projectId;
    // Defence in depth: the hub view also requires the hub's claim (see
    // _sidebarShowsHubView).
    this._hubAgentsLive = false;
    // This replaces the hub lists, so the next hub view loads the users
    // again (from the shared recent-users page while it is fresh) and fetches
    // their presence again.
    this._hubUsersLoadedGeneration = null;
    this.v2HumansTruncated = false;
    // The sidebar drops its query along with the truncated list.
    this._resetHubSearch({ keepQuery: false });
    this._hubPresenceGeneration = null;
    // The previous view's member load can no longer publish (see the seq
    // check below); stop it instead of letting it finish the work.
    this._projectMembersAbort?.abort();
    const controller = new AbortController();
    this._projectMembersAbort = controller;
    // A live status change that lands while the members request is in
    // flight is re-applied over the (older) response when it is seeded.
    // A scope change while it is in flight replaces the token (see
    // _handleScopeChanged).
    const seed = { token: stateManager.beginSeedEpoch() };
    this._membersSeed = seed;
    try {
      const res = await apiFetch(`/api/v1/chat/spaces/${encodeURIComponent(projectId)}/members`, {
        signal: controller.signal,
      });
      if (res.ok) {
        const data = (await res.json()) as {
          humans?: Array<{
            id: string;
            displayName: string;
            email?: string;
            avatarUrl?: string;
            role?: string;
            presenceState?: 'active' | 'away' | 'idle' | 'offline' | '';
          }>;
          agents?: Array<{
            id: string;
            displayName: string;
            slug?: string;
            phase?: string;
            activity?: string;
            suspendReason?: string;
            message?: string;
            lastActivityEvent?: string;
            deletion?: DeletionInfo | null;
            canAttach?: boolean;
            canInterrupt?: boolean;
            avatar?: import('../../shared/types.js').ResolvedAgentAvatar;
          }>;
          members?: SpaceMember[];
        };
        // The view may have moved on while this was in flight — to another
        // project, or to the hub — so a later loadV2Members/loadHubMembers
        // call has already claimed the sidebar. Check after the last await,
        // immediately before the first write, so applying this response
        // can't overwrite that current view with stale data.
        if (seq !== this._membersViewSeq) return;

        // Filter out agents tombstoned via SSE `deleted` while this request
        // was in flight (`stateManager.seedAgents` skips tombstones, so
        // `withLiveAgentStatus(m, undefined)` would otherwise resurrect them).
        const deletedIds = new Set(stateManager.getDeletedAgentIds());
        const droppedRefs = new Set<string>();
        const liveAgents = (data.agents || []).filter((a) => {
          if (!deletedIds.has(a.id)) return true;
          droppedRefs.add(a.id);
          if (a.slug) droppedRefs.add(a.slug);
          return false;
        });

        // Populate the sidebar member arrays
        this._agentMembersSource = 'space';
        this.v2HumanMembers = (data.humans || []).map((h) => ({
          id: h.id,
          kind: 'user' as const,
          displayName: h.displayName,
          email: h.email || '',
          avatarUrl: h.avatarUrl || '',
          role: h.role || '',
          presenceState:
            h.presenceState === 'active' || h.presenceState === 'away' || h.presenceState === 'idle'
              ? h.presenceState
              : '',
        }));
        this.v2AgentMembers = liveAgents.map((a) => ({
          id: a.id,
          kind: 'agent' as const,
          displayName: a.displayName,
          slug: a.slug || '',
          phase: a.phase || '',
          activity: a.activity || '',
          suspendReason: a.suspendReason,
          lastSeen: '',
          projectId,
          detailMessage: agentDetailMessage(a),
          lastActivityEvent: realTimestamp(a.lastActivityEvent),
          deletion: a.deletion ?? null,
          // Carry the Hub attach decision through. These mappers rebuild the
          // member objects field by field, so anything not named here is
          // dropped before the sidebar sees it.
          canAttach: a.canAttach,
          canInterrupt: a.canInterrupt,
          avatar: a.avatar,
        }));
        // Reconcile stateManager: remove agents the server no longer returns
        // for this project. This handles agents deleted while the client was
        // disconnected (e.g., Safari backgrounded, missed SSE `deleted`
        // event) — stateManager.seedAgents is add-only, so a stale entry
        // would otherwise linger and get re-added by every SSE tick,
        // triggering this same refetch in a loop (see _handleAgentsUpdated).
        const serverAgentIds = new Set(liveAgents.map((a) => a.id));
        // If an agent the server now returns was previously marked as omitted,
        // lift the suppression — it is active and should not be blocked.
        for (const id of serverAgentIds) {
          this._serverOmittedAgentIds.delete(id);
        }
        const staleIds: string[] = [];
        for (const agent of stateManager.getAgents()) {
          if (agent.projectId === projectId && !serverAgentIds.has(agent.id)) {
            staleIds.push(agent.id);
          }
        }
        for (const id of staleIds) {
          stateManager.removeAgent(id);
          this._serverOmittedAgentIds.add(id);
        }
        // Seed the shared agent map so SSE status deltas have a baseline to
        // merge onto — otherwise they are buffered and never notify.
        stateManager.seedAgents(this.v2AgentMembers.map(agentMemberToAgent), {
          token: seed.token,
        });
        this.v2AgentMembers = this.v2AgentMembers.map((m) =>
          withLiveAgentStatus(m, stateManager.getAgent(m.id))
        );
        // Also populate the legacy v2Members for the thread component
        this.v2Members = [
          ...(data.humans || []).map((h) => ({
            id: h.id,
            name: h.displayName,
            email: h.email || '',
            avatarUrl: h.avatarUrl || '',
            kind: 'user' as const,
          })),
          ...liveAgents.map((a) => ({
            id: a.id,
            name: a.displayName,
            email: '',
            slug: a.slug || '',
            kind: 'agent' as const,
            avatar: a.avatar,
          })),
          ...(data.members || []).filter((m) => m.kind !== 'agent' || !deletedIds.has(m.id)),
        ];
        const conv = this.v2Conversation;
        if (conv?.defaultAgent && droppedRefs.has(conv.defaultAgent)) {
          this.v2Conversation = { ...conv, defaultAgent: '' };
        }
      }
    } catch {
      // Non-critical (an abort lands here too: a newer view took over)
    } finally {
      stateManager.endSeedEpoch(seed.token);
      if (this._membersSeed === seed) this._membersSeed = null;
      if (this._projectMembersAbort === controller) this._projectMembersAbort = null;
    }
  }

  /** Handle presence SSE events to update member presence in real-time. */
  private handlePresenceUpdated(e: Event): void {
    const detail = (e as CustomEvent).detail as {
      data?: { userId?: string; state?: string; displayName?: string };
      userId?: string;
      state?: string;
    };
    const eventData = detail?.data || detail;
    const userId = (eventData as Record<string, unknown>).userId as string | undefined;
    const rawState = (eventData as Record<string, unknown>).state as string | undefined;

    if (!userId || rawState === undefined) return;

    let normalized: 'active' | 'away' | 'idle' | '';
    if (rawState === 'active' || rawState === 'away' || rawState === 'idle') {
      normalized = rawState;
    } else if (rawState === 'offline' || rawState === '') {
      normalized = '';
    } else {
      return;
    }

    // Update the human member's presence state
    const updatedHumans = this.v2HumanMembers.map((h) => {
      if (h.id === userId) {
        return { ...h, presenceState: normalized };
      }
      return h;
    });

    // Only trigger re-render if something actually changed
    const changed = updatedHumans.some(
      (h, i) => h.presenceState !== this.v2HumanMembers[i].presenceState
    );
    if (changed) {
      this.v2HumanMembers = updatedHumans;
    }
  }

  /** Handle typing SSE events to show typing overlay on member avatars. */
  private handleChatTyping(e: Event): void {
    const detail = (e as CustomEvent).detail as {
      data?: { userId?: string; displayName?: string };
      userId?: string;
    };
    const eventData = detail?.data || detail;
    const userId = (eventData as Record<string, unknown>).userId as string | undefined;

    if (!userId) return;

    // Skip self
    const currentUserId = this.pageData?.user?.id || '';
    if (userId === currentUserId) return;

    // Clear existing timer for this user
    const existing = this._typingTimers.get(userId);
    if (existing) {
      clearTimeout(existing);
    }

    // Set a new timer to expire the typing indicator after 6s
    const timer = setTimeout(() => {
      this._typingTimers.delete(userId);
      this.v2TypingUserIds = this.v2TypingUserIds.filter((id) => id !== userId);
    }, 6000);
    this._typingTimers.set(userId, timer);

    // Add to typing list if not already present
    if (!this.v2TypingUserIds.includes(userId)) {
      this.v2TypingUserIds = [...this.v2TypingUserIds, userId];
    }
  }

  /** Drop a user's typing overlay (and its expiry timer), if one is active. */
  private clearTypingForUser(userId: string | undefined): void {
    if (!userId) return;
    const timer = this._typingTimers.get(userId);
    if (timer) {
      clearTimeout(timer);
      this._typingTimers.delete(userId);
    }
    if (this.v2TypingUserIds.includes(userId)) {
      this.v2TypingUserIds = this.v2TypingUserIds.filter((id) => id !== userId);
    }
  }

  /** Start sending presence heartbeats every 60s while the tab is focused. */
  private startPresenceHeartbeat(): void {
    // Stop any existing heartbeat
    this.stopPresenceHeartbeat();

    // When Scion-wide user presence is enabled, PresenceController in main.ts
    // owns app-wide presence reporting; skip legacy Chat-only heartbeats.
    if (userPresenceEnabled()) {
      return;
    }

    // Send initial heartbeat
    this.sendPresenceHeartbeat();

    // Send heartbeat every 60 seconds
    this._presenceInterval = setInterval(() => {
      if (document.hasFocus()) {
        this.sendPresenceHeartbeat();
      }
    }, 60000);

    // Send heartbeat on focus regain
    window.addEventListener('focus', this._onFocusPresence);
  }

  /** Stop the presence heartbeat interval. */
  private stopPresenceHeartbeat(): void {
    if (this._presenceInterval) {
      clearInterval(this._presenceInterval);
      this._presenceInterval = null;
    }
    window.removeEventListener('focus', this._onFocusPresence);
  }

  /** Focus handler for presence heartbeat. */
  private _onFocusPresence = (): void => {
    this.sendPresenceHeartbeat();
  };

  /** Send a presence heartbeat to the server. */
  private sendPresenceHeartbeat(): void {
    void apiFetch('/api/v1/chat/presence', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ projectIds: this._presenceProjectIds }),
    });
  }

  /** Open a DM picked from the rail's Unread DMs or Archived DMs list. */
  private handleRailDMSelect(e: CustomEvent<DMSelectDetail>): void {
    const detail = e.detail;
    if (!detail?.peerId) return;
    const filter = this.railSelectionFilter(detail.messageFilter);
    if (filter && detail.conversationKey) {
      this.openStarredDM(detail, filter);
      return;
    }
    this.openDM(detail.peerId, detail.peerKind, detail.displayName, {
      ...(detail.conversationId ? { conversationId: detail.conversationId } : {}),
      ...(detail.archivedAt ? { archivedAt: detail.archivedAt } : {}),
    });
  }

  /**
   * Open a DM chosen in the Starred rail as its starred-only center. The
   * row carries the DM's key, so nothing needs resolving.
   */
  private openStarredDM(detail: DMSelectDetail, filter: ChatMessageFilter): void {
    ++this._userNavSeq;
    const known = detail.peerKind === 'agent' ? this.knownDMPeer(detail.peerId, 'agent') : null;
    this.v2Conversation = {
      conversationKey: detail.conversationKey,
      projectId: this.inheritedProjectId(),
      projectSlug: '',
      threadName: '',
      defaultAgent: '',
      isDM: true,
      peerName: detail.displayName,
      peerId: detail.peerId,
      peerKind: detail.peerKind,
      ...(known?.projectId ? { peerProjectId: known.projectId } : {}),
    };
    this.mobilePanel = 'center';
    this.pushChatPath(
      `/chat/dm/${encodeURIComponent(detail.conversationKey)}${searchWithMessageFilter('', filter)}`
    );
    this.centerMessageFilter = filter;
    dispatchPageTitle(this, detail.displayName, 'Chat');
    void this.resolveOpenDMArchivedState(detail.conversationKey, this._userNavSeq);
  }

  /** Handle member click from the members sidebar to open a DM. */
  private handleMemberClick(e: CustomEvent): void {
    const detail = e.detail as {
      memberId: string;
      memberKind: 'user' | 'agent';
      displayName: string;
    };
    if (!detail) return;

    this.openDM(detail.memberId, detail.memberKind, detail.displayName);
  }

  /**
   * A member's DM was marked unread from the members sidebar's context menu.
   * The sidebar already confirmed the request succeeded — this reflects it
   * in the unread-dot state the page owns (respecting mute, same as
   * loadUnreadDMPeers) and in `v2DMInfoByPeerId`, so the sidebar's own
   * "Mark unread" item hides right away instead of staying offered until the
   * next refresh. If that DM happens to be the conversation currently open,
   * this also suppresses its auto-advance immediately rather than waiting on
   * the SSE round trip.
   */
  private handleMemberMarkedUnread(e: CustomEvent): void {
    const detail = e.detail as { peerId?: string; conversationKey?: string } | undefined;
    const peerId = detail?.peerId || '';
    this.applyDMMarkedUnread(peerId);
    if (detail?.conversationKey) {
      this.suppressOpenThreadAutoAdvance(detail.conversationKey);
    }
  }

  // ---- Mobile swipe navigation ----

  /** Input types that do not accept text / caret dragging. */
  private static readonly NON_TEXT_INPUT_TYPES = new Set([
    'button',
    'checkbox',
    'color',
    'file',
    'hidden',
    'image',
    'radio',
    'reset',
    'submit',
  ]);

  /** True when `node` is an editable control (textarea, text-like input, contenteditable, or Shoelace text field). */
  private isEditableElement(node: Element): boolean {
    if (node instanceof HTMLTextAreaElement) return true;
    if (node instanceof HTMLInputElement) {
      const type = (node.type || 'text').toLowerCase();
      if (!ScionPageChat.NON_TEXT_INPUT_TYPES.has(type)) return true;
    }
    const tag = node.tagName.toLowerCase();
    if (tag === 'sl-textarea' || tag === 'sl-input') return true;
    if (node instanceof HTMLElement) {
      if (node.isContentEditable) return true;
      const ce = node.getAttribute('contenteditable');
      if (ce !== null && ce.toLowerCase() !== 'false') return true;
    }
    return false;
  }

  /**
   * True when a touch event's composed path originates inside an editable
   * control (native `<textarea>`, text-like `<input>`, `[contenteditable]`, or
   * Shoelace `<sl-textarea>` / `<sl-input>`). Horizontal drags inside these
   * controls belong to text selection / caret dragging, never to panel swipes.
   */
  private isEditableTouchTarget(path: readonly EventTarget[]): boolean {
    for (const node of path) {
      if (node instanceof Element && this.isEditableElement(node)) return true;
    }
    return false;
  }

  /** True when an event path originates inside an editable control within `<scion-chat-composer>`. */
  private isComposerEditablePath(path: readonly EventTarget[]): boolean {
    let inComposer = false;
    let isEditable = false;
    for (const node of path) {
      if (!(node instanceof Element)) continue;
      if (node.tagName.toLowerCase() === 'scion-chat-composer') inComposer = true;
      if (!isEditable && this.isEditableElement(node)) isEditable = true;
      if (inComposer && isEditable) return true;
    }
    return false;
  }

  /** True when `el` is inside a `<scion-chat-composer>` ancestor across shadow boundaries. */
  private isInsideComposer(el: Element): boolean {
    let node: Node | null = el;
    while (node) {
      if (node instanceof Element && node.tagName.toLowerCase() === 'scion-chat-composer') {
        return true;
      }
      if (node.parentNode) {
        node = node.parentNode;
      } else if (node instanceof ShadowRoot) {
        node = node.host;
      } else {
        node = null;
      }
    }
    return false;
  }

  private handleContentFocusIn(e: FocusEvent): void {
    const path = typeof e.composedPath === 'function' ? e.composedPath() : [];
    this._composerFocused = this.isComposerEditablePath(path);
  }

  private handleContentFocusOut(e: FocusEvent): void {
    const next = e.relatedTarget;
    if (next instanceof Element && this.isEditableElement(next) && this.isInsideComposer(next)) {
      this._composerFocused = true;
      return;
    }
    this._composerFocused = false;
  }

  /**
   * Whether the conversation-header `<scion-agent-avatar>` may animate.
   *
   * On mobile viewports or coarse-pointer touch devices (phones in portrait or
   * landscape, tablets), pause header SVG animations while the chat composer
   * has focus so iOS Safari's caret-drag / spacebar-trackpad loupe does not
   * collide with continuous SVG compositing.
   */
  private get conversationHeaderAvatarAnimated(): boolean {
    if (!this.hubAvatarMotionEnabled) return false;
    if (this._composerFocused && (this.isMobileLayout || this._isCoarsePointer)) {
      return false;
    }
    return true;
  }

  @eventOptions({ passive: true })
  private handleTouchStart(e: TouchEvent): void {
    if (e.touches.length > 1) {
      this.abandonTouchForPinch();
      return;
    }
    const touch = e.touches[0];
    if (!touch) return;
    const path = typeof e.composedPath === 'function' ? e.composedPath() : [];
    if (this.isEditableTouchTarget(path)) {
      this._touchStartTime = 0;
      this._isSwiping = false;
      this._touchScrollRoom = { rightward: false, leftward: false };
      return;
    }
    this._touchMulti = false;
    this._touchStartX = touch.clientX;
    this._touchStartY = touch.clientY;
    this._touchStartTime = Date.now();
    this._isSwiping = false;
    // Measured before the drag moves anything: a code block or wide table
    // under the finger that can still scroll in the drag direction keeps the
    // gesture, and only once it is at that end does the panel swipe apply.
    // Without the mobile panels there is no swipe, so nothing to measure.
    this._touchScrollRoom = this.isMobileViewport()
      ? horizontalScrollRoom(path)
      : { rightward: false, leftward: false };
  }

  private handleTouchMove(e: TouchEvent): void {
    if (!this._touchStartTime || this._touchMulti) return;
    if (e.touches.length > 1) {
      this.abandonTouchForPinch();
      return;
    }
    const touch = e.touches[0];
    if (!touch) return;

    const dx = touch.clientX - this._touchStartX;
    const dy = touch.clientY - this._touchStartY;

    // The panels' touch-action keeps sideways drags from the browser, but a
    // sideways scroller (code block, table) starts its own touch-action
    // chain. Dragged past its end, the browser hands the unused pan to its
    // history swipe. When the scroller under the touch has no room in this
    // direction, cancel the move before the browser claims the pan; the
    // panel swipe still reads these events.
    const room = this._touchScrollRoom;
    if (
      this.isMobileViewport() &&
      (room.rightward || room.leftward) &&
      e.cancelable &&
      Math.abs(dx) > Math.abs(dy) &&
      !scrollerTakesDrag(room, dx)
    ) {
      e.preventDefault();
    }

    // Horizontal only — a vertical drag is the message list scrolling.
    if (Math.abs(dx) > Math.abs(dy) && Math.abs(dx) > SWIPE_AXIS_LOCK_PX) {
      this._isSwiping = true;
    }
  }

  @eventOptions({ passive: true })
  private handleTouchEnd(e: TouchEvent): void {
    if (this._touchMulti) {
      // A pinch ends only when its last finger lifts; until then a finger
      // left on the screen must not turn into a swipe.
      if (e.touches.length === 0) this._touchMulti = false;
      this._touchStartTime = 0;
      this._isSwiping = false;
      return;
    }
    const wasSwiping = this._isSwiping;
    const startX = this._touchStartX;
    const elapsed = Date.now() - this._touchStartTime;
    this._touchStartTime = 0;
    this._isSwiping = false;

    if (!wasSwiping || !this.isMobileViewport()) return;

    const touch = e.changedTouches[0];
    if (!touch) return;

    const dx = touch.clientX - startX;
    if (scrollerTakesDrag(this._touchScrollRoom, dx)) return;
    if (dx > 0 && startX < BACK_EDGE_PX) return;
    const isSwipe =
      (Math.abs(dx) > SWIPE_FLICK_PX && elapsed < SWIPE_FLICK_MS) || Math.abs(dx) > SWIPE_DRAG_PX;
    if (!isSwipe) return;

    if (dx > 0) {
      this.handleSwipeRight();
    } else {
      this.handleSwipeLeft();
    }
  }

  @eventOptions({ passive: true })
  private handleTouchCancel(): void {
    this._touchStartTime = 0;
    this._isSwiping = false;
    this._touchMulti = false;
    this._touchScrollRoom = { rightward: false, leftward: false };
  }

  /**
   * A second finger turned the gesture into a pinch. Leave it to the browser
   * for the rest of the gesture: no swipe, and no cancelled moves (cancelling
   * a touchmove would cancel the pinch zoom).
   */
  private abandonTouchForPinch(): void {
    this._touchMulti = true;
    this._touchStartTime = 0;
    this._isSwiping = false;
    this._touchScrollRoom = { rightward: false, leftward: false };
  }

  /**
   * Drop focus so iOS retracts the software keyboard. The composer input lives
   * several shadow roots down, and `document.activeElement` only reports the
   * outermost host, so descend to the real focused element before blurring.
   */
  private dismissKeyboard(): void {
    const el = deepActiveElement();
    if (el instanceof HTMLElement || el instanceof SVGElement) blurElement(el);
  }

  /**
   * Lower the keyboard only if a text field has it up. Opening a menu from a
   * button leaves that button focused, so the menu can hand focus back to
   * it when it closes.
   */
  private dismissKeyboardForTextEntry(): void {
    const el = deepActiveElement();
    if (!(el instanceof HTMLElement)) return;
    if (el.matches('input, textarea') || el.isContentEditable) blurElement(el);
  }

  /** Swiping right reveals the panel to the left of the current one. */
  private handleSwipeRight(): void {
    if (this.mobilePanel === 'center') {
      // Leaving the composer behind: the keyboard would otherwise stay up and
      // cover the panel being swiped in.
      this.dismissKeyboard();
      this.goToPanel('left');
    } else if (this.mobilePanel === 'right') {
      this.goToPanel('center');
    }
  }

  /** Swiping left reveals the panel to the right of the current one. */
  private handleSwipeLeft(): void {
    if (this.mobilePanel === 'center') {
      this.dismissKeyboard();
      this.goToPanel('right');
    } else if (this.mobilePanel === 'left') {
      this.goToPanel('center');
    }
  }

  /** Are we under the breakpoint where panels behave as separate screens? */
  private isMobileViewport(): boolean {
    return this.isMobileLayout;
  }

  private _handleMobileLayoutChange(e: MediaQueryListEvent): void {
    this.isMobileLayout = e.matches;
    // Back in the mobile layout on an entry made there earlier: show the
    // panel it records, so it and the entries around it hold again.
    if (e.matches && this.ownsPanelHistory()) {
      const entry = this._panelHistory.current();
      if (entry) {
        this.mobilePanel = entry.panel;
        // A conversation the URL names may still be opening (a slug lookup in
        // flight): it should land on this panel too, not on its fallback.
        if (this._routeOpenPending) this._restoredPanel = entry.panel;
      }
      this._panelHistory.observe();
    }
  }

  /**
   * The user moved to another mobile panel on the same conversation (a
   * swipe, the back control, the members button). Moving deeper adds a
   * history entry, so Back returns; moving back goes back through history
   * when an entry beneath shows the target, and the panel follows on
   * `popstate`. See chat-panel-history.
   */
  toggleConversationList(): void {
    this.goToPanel(this.mobilePanel === 'left' && this.v2Conversation ? 'center' : 'left');
  }

  private goToPanel(target: ChatPanel): void {
    this.clearRouteOpenPanel();
    if (target === this.mobilePanel) return;
    const move =
      this.isMobileViewport() && this.ownsPanelHistory()
        ? this._panelHistory.move(this.mobilePanel, target)
        : 'set';
    if (move === 'set') this.mobilePanel = target;
  }

  /**
   * Clear any pending route-open panel state so a later layout change or
   * route open falls back to its normal default instead of using a stale
   * restored panel.
   */
  private clearRouteOpenPanel(): void {
    this._restoredPanel = null;
    this._routeOpenPending = false;
  }

  /**
   * The panel to show for a conversation opened from the URL: the one the
   * history entry recorded, the first time, otherwise `fallback`.
   */
  private takeRouteOpenPanel(fallback: ChatPanel): ChatPanel {
    const panel = this._restoredPanel ?? fallback;
    this.clearRouteOpenPanel();
    return panel;
  }

  /**
   * Is the current URL (path and query) the one the router last recorded
   * for this page's shell? The same check the router makes before leaving a
   * `popstate` to the page; on any other URL the router replaces the page.
   */
  private routeShowsCurrentUrl(): boolean {
    const shell: (HTMLElement & { currentPath?: unknown }) | null = this.parentElement;
    if (typeof shell?.currentPath !== 'string') return false;
    const appPath = stripBasePath(window.location.pathname) + window.location.search;
    return shell.currentPath.split('#')[0] === appPath;
  }

  /**
   * May this page write panel entries to browser history? Only while its
   * route is the current one (not hidden behind the terminal workspace,
   * which has its own URL) and in the mobile layout.
   */
  private ownsPanelHistory(): boolean {
    return this.isConnected && this.isMobileLayout && this._isOnChatRoute();
  }

  /**
   * Back/Forward. Closes the palette if the route left chat, and, for an
   * entry of the URL this page shows, shows the panel the entry records (in
   * the wide layout, steps over it: see ChatPanelHistory.popped). A
   * different URL is left alone: the router renders it afresh.
   */
  private _handlePopState(e: PopStateEvent): void {
    this._handlePopStateForPalette();
    if (!this._isOnChatRoute() || !this.routeShowsCurrentUrl()) {
      this._panelHistory.settle();
      return;
    }
    const panel = this._panelHistory.popped(e.state, !this.isMobileLayout);
    if (!panel) return;
    this.clearRouteOpenPanel();
    if (panel === this.mobilePanel) return;
    if (this.mobilePanel === 'center') this.dismissKeyboard();
    this.mobilePanel = panel;
  }

  /**
   * Fallback for browsers that don't support `overflow: clip` on
   * `.v2-panels`: it is still a scroll container there, so a native focus
   * reveal or `scrollIntoView` can set its scroll offset. Resetting it on
   * every scroll event costs nothing where `clip` is supported, because
   * those engines never let the container become scrollable in the first
   * place.
   */
  private _handleV2PanelsScroll(e: Event): void {
    const el = e.currentTarget as HTMLElement;
    if (el.scrollLeft !== 0 || el.scrollTop !== 0) {
      el.scrollLeft = 0;
      el.scrollTop = 0;
    }
  }

  /** Open the DM conversation with a member in the centre panel. */
  private openDM(
    memberId: string,
    memberKind: 'user' | 'agent',
    displayName: string,
    meta?: { conversationId?: string; archivedAt?: string }
  ): void {
    ++this._userNavSeq;
    const dmKey = this.buildDMKey(memberId, memberKind);
    if (dmKey) {
      const known = memberKind === 'agent' ? this.knownDMPeer(memberId, 'agent') : null;
      const next: V2ConversationState = {
        conversationKey: dmKey,
        projectId: this.inheritedProjectId(),
        projectSlug: '',
        threadName: '',
        defaultAgent: '',
        isDM: true,
        peerName: displayName,
        peerId: memberId,
        peerKind: memberKind,
        ...(known?.projectId ? { peerProjectId: known.projectId } : {}),
      };
      if (meta?.conversationId) next.conversationId = meta.conversationId;
      if (meta?.archivedAt) next.archivedAt = meta.archivedAt;
      this.v2Conversation = next;
      this.mobilePanel = 'center';

      this.pushDMPath(dmKey);

      dispatchPageTitle(this, displayName, 'Chat');
      if (!meta?.archivedAt) {
        void this.resolveOpenDMArchivedState(dmKey, this._userNavSeq);
      }
      return;
    }

    // User ID not available — resolve via API
    void this.resolveDMByPeerId(memberId, memberKind, displayName);
  }

  /** Push the DM's full-key URL, which parseV2Route matches directly. */
  private pushDMPath(dmKey: string): void {
    this.pushChatPath(`/chat/dm/${encodeURIComponent(dmKey)}`);
  }

  /**
   * Push the URL of a conversation this page has already switched to in
   * place. Going through the router keeps the shell's record of the current
   * path in step with the URL: the header's mode switch returns to that
   * path, and coming back from the terminal view only reuses this page when
   * it matches. A raw pushState left both on the previously rendered path,
   * so switching modes and back landed on the wrong conversation.
   *
   * The shell re-titles itself from the path it records, so the page's own
   * latest title is put back on top once that has happened.
   */
  private pushChatPath(path: string): void {
    const seq = this._userNavSeq;
    this.clearRouteOpenPanel();
    // Reopening what the URL already names (the open thread picked again,
    // the open DM's peer clicked) adds no entry: Back would only land on the
    // same conversation. In the mobile layout the panel change it makes is
    // an ordinary panel move.
    // The query is part of what the URL names: the starred-only center and
    // the full conversation are separate entries, so Back returns between them.
    if (path === stripBasePath(window.location.pathname) + window.location.search) {
      const entry = this.ownsPanelHistory() ? this._panelHistory.current() : null;
      if (entry && entry.panel !== this.mobilePanel) {
        this._panelHistory.move(entry.panel, this.mobilePanel);
      }
      return;
    }
    // In the mobile layout the entry also records its panel; leaving the
    // rail for a conversation moves the rail's entry to the new URL first,
    // so Back from the conversation slides back to the rail.
    const pushed = this.ownsPanelHistory()
      ? pushRoute(
          path,
          this._panelHistory.stateForPush(
            this.mobilePanel,
            // A legacy thread URL is rewritten to the readable one later,
            // in place; a rail entry moved to it would be left behind on it.
            path.startsWith('/chat/space/') ? null : browserPath(path)
          )
        )
      : pushRoute(path);
    void pushed.then(() => {
      if (!this.isConnected || seq !== this._userNavSeq || !this._lastPageTitle) return;
      dispatchPageTitle(this, ...this._lastPageTitle);
    });
  }

  /**
   * Clicking an @mention in a message opens the DM with that entity. The slug
   * is what the composer inserted: an agent slug, a display name lowercased
   * with spaces turned into dashes, or a user's email address (see
   * mention-autocomplete).
   */
  private handleMentionClick(e: CustomEvent): void {
    const slug = (e.detail as { slug?: string } | null)?.slug;
    if (!slug) return;

    const lower = slug.trim().toLowerCase();
    if (!lower) return;
    const wanted = normalizeMentionSlug(slug);

    const agent = this.v2AgentMembers.find(
      (a) =>
        normalizeMentionSlug(a.slug || '') === wanted ||
        normalizeMentionSlug(a.displayName) === wanted
    );
    if (agent) {
      this.openDM(agent.id, 'agent', agent.displayName);
      return;
    }

    const agentSlugs = this.v2AgentMembers.flatMap((a) => [a.slug || '', a.displayName || '']);
    const ambiguous = buildAmbiguousHumanHandles(this.v2HumanMembers, agentSlugs);
    if (ambiguous.has(wanted) || ambiguous.has(lower)) {
      return;
    }

    const human = this.v2HumanMembers.find(
      (h) =>
        normalizeMentionSlug(h.displayName) === wanted ||
        normalizeMentionSlug(h.email?.split('@')[0] || '') === wanted ||
        (h.email || '').trim().toLowerCase() === lower
    );
    if (human) {
      this.openDM(human.id, 'user', human.displayName || human.email || human.id);
    }
    // Unknown mention (e.g. a stale name): leave the view as it is.
  }

  /**
   * Patch in-memory member arrays and current-user name when the signed-in user
   * updates their display name (from Profile -> Settings in this tab or another
   * same-origin tab).
   */
  private _applyCurrentUserUpdate(userId: string, displayName: string): void {
    if (!userId) return;
    if (this.pageData?.user && (!this.pageData.user.id || this.pageData.user.id === userId)) {
      this.pageData = {
        ...this.pageData,
        user: { ...this.pageData.user, name: displayName },
      };
    }
    if (this.v2HumanMembers.some((h) => h.id === userId)) {
      this.v2HumanMembers = this.v2HumanMembers.map((h) =>
        h.id === userId ? { ...h, displayName } : h
      );
    }
    if (this.v2Members.some((m) => m.kind !== 'agent' && m.id === userId)) {
      this.v2Members = this.v2Members.map((m) =>
        m.kind !== 'agent' && m.id === userId ? { ...m, name: displayName } : m
      );
    }
    if (this._hubRecentUsers.some((u) => u.id === userId)) {
      this._hubRecentUsers = this._hubRecentUsers.map((u) =>
        u.id === userId ? { ...u, displayName } : u
      );
    }
    const searched = this._hubSearchedUsers.get(userId);
    if (searched) {
      this._hubSearchedUsers.set(userId, { ...searched, displayName });
    }
  }

  /**
   * Safely construct a DM conversation key. Returns null if the current user
   * ID is not available, preventing broken keys with empty segments.
   */
  private buildDMKey(peerId: string, peerKind: 'user' | 'agent'): string | null {
    const userId = this.pageData?.user?.id;
    if (!userId) return null;

    if (peerKind === 'agent') {
      return `dm:agent:${peerId}:user:${userId}`;
    }
    const ids = [peerId, userId].sort();
    return `dm:user:${ids[0]}:user:${ids[1]}`;
  }

  /**
   * What the page already holds about a DM peer, with no request: the
   * members sidebar, then for an agent the global agent map and the agent
   * store's hub list. Null when none of them has the peer.
   */
  private knownDMPeer(
    peerId: string,
    peerKind: 'user' | 'agent'
  ): { displayName: string; projectId: string } | null {
    if (peerKind === 'user') {
      const human = this.v2HumanMembers.find((h) => h.id === peerId);
      if (human) return { displayName: userDisplayName(human), projectId: '' };
      // The hub view lists only a bounded page of users; a user seen by any
      // earlier read (search, a by-id lookup) is still known by name.
      const cached = peekUser(peerId);
      return cached ? { displayName: userDisplayName(cached), projectId: '' } : null;
    }
    const member = this.v2AgentMembers.find((a) => a.id === peerId);
    if (member) return { displayName: member.displayName, projectId: member.projectId || '' };
    const hub = agentStore.peek(HUB_AGENTS_QUERY);
    const agent =
      stateManager.getAgent(peerId) ?? (hub ? agentIndexOf(hub).get(peerId) : undefined);
    if (!agent) return null;
    return { displayName: agent.name || agent.slug || '', projectId: agent.projectId || '' };
  }

  /**
   * The thread reported the open agent DM's peer: name the DM after it if
   * nothing else has, and give a DM opened from its URL the agent's project
   * and that project's members (see `takesPeerProject`).
   */
  private handlePeerAgentResolved = (e: CustomEvent<PeerAgentResolvedDetail>): void => {
    const detail = e.detail;
    const conv = this.v2Conversation;
    if (!detail || !conv?.isDM || conv.conversationKey !== detail.conversationKey) return;
    // The DM list falls back to the raw id when its row has no name; a
    // real name replaces that.
    const named = conv.peerName !== (conv.peerId || detail.agentId) ? conv.peerName : '';
    const peerName = named || detail.name || conv.peerName;
    const takeProject = !!conv.takesPeerProject && !!detail.projectId;
    const nextPeerProjectId = detail.projectId || conv.peerProjectId || '';
    const peerProjectChanged =
      !!nextPeerProjectId && nextPeerProjectId !== (conv.peerProjectId || '');
    const peerAvatarChanged =
      Boolean(detail.avatar) &&
      (detail.avatar?.family !== conv.peerAvatar?.family ||
        detail.avatar?.version !== conv.peerAvatar?.version ||
        detail.avatar?.body !== conv.peerAvatar?.body ||
        detail.avatar?.palette !== conv.peerAvatar?.palette);
    if (peerName === conv.peerName && !takeProject && !peerProjectChanged && !peerAvatarChanged) {
      return;
    }
    this.v2Conversation = {
      ...conv,
      peerName,
      peerId: conv.peerId || detail.agentId,
      peerKind: 'agent',
      ...(nextPeerProjectId ? { peerProjectId: nextPeerProjectId } : {}),
      ...(detail.avatar ? { peerAvatar: detail.avatar } : {}),
      ...(takeProject ? { projectId: detail.projectId, takesPeerProject: false } : {}),
    };
    if (peerName !== conv.peerName) dispatchPageTitle(this, peerName, 'Chat');
    if (takeProject) void this.loadV2Members(detail.projectId);
  };

  /**
   * The project a DM inherits: the one the user was already looking at when
   * they opened it. A DM belongs to no space, but its attachments still have
   * to be stored somewhere, and a project-scoped upload is what puts the file
   * where an agent in that space can read it. Empty on a cold load straight
   * into a DM, which the upload endpoint accepts.
   */
  private inheritedProjectId(): string {
    return this.v2Conversation?.projectId || '';
  }

  // =========================================================================
  // Quick command palette (Cmd/Ctrl-K)  — #1048
  // =========================================================================

  /**
   * Global keydown handler: open the grouped quick command palette on
   * Cmd/Ctrl+K. This is the single shortcut owner — every guard below runs
   * before it does.
   */
  private _handleGlobalKeydown(e: KeyboardEvent): void {
    if (e.defaultPrevented || e.repeat || e.isComposing) return;
    // Escape while a reopen is queued behind a still-animating close — the
    // palette's own, or the document preview's — cancels the queue. The
    // dialog is already hiding, so this press never reaches its
    // sl-request-close and nothing else would clear the queue; without this
    // the palette would reopen even though the last keystroke asked to close
    // it. togglePalette gives Cmd/Ctrl+K the same even-presses-end-closed
    // behaviour by toggling the queue.
    if (
      e.key === 'Escape' &&
      (this._paletteCloseAnimating || this._paletteFilePreviewTarget) &&
      this._palettePendingReopen
    ) {
      this._palettePendingReopen = false;
      this._paletteTypeahead.stop();
      return;
    }
    if (e.altKey || e.shiftKey) return;
    // Exactly one of Ctrl/Meta — not both (e.g. some IMEs), not neither.
    if (e.metaKey === e.ctrlKey) return;
    if (e.key.toLowerCase() !== 'k') return;

    // Ctrl+K must keep reaching the terminal's PTY untouched, and a chat page
    // hidden behind the terminal workspace must perform zero palette state
    // changes or fetches even though it stays mounted.
    if (this._eventFromTerminalSurface(e)) return;
    // On macOS, Ctrl+K in a text field deletes to the end of the line; the
    // palette's shortcut there is Cmd+K.
    if (isMacTextFieldCtrlKey(e)) return;
    if (!this._paletteOpenGuardsHold()) return;

    e.preventDefault();
    void this.togglePalette();
  }

  /**
   * The palette footer buttons' open-request handler (see
   * `renderPaletteFooter`). Shares the same route/visibility/modal guard as
   * the shortcut, but skips `_eventFromTerminalSurface`: that guard exists
   * to let Ctrl+K keep reaching the terminal's PTY, which only makes sense
   * for a keystroke — a click on the button is never a keypress the
   * terminal could want.
   * Opens with `{ mode: 'open' }` rather than toggling: see `togglePalette`'s
   * doc comment for why the button must never close an already-open palette.
   */
  private _handlePaletteOpenRequest(): void {
    if (!this._paletteOpenGuardsHold()) return;
    void this.togglePalette({ mode: 'open' });
  }

  /**
   * The conditions that must hold for the palette to actually be allowed
   * open: on the chat route, the page actually visible, and no unrelated
   * modal already up. Shared between a fresh Cmd/Ctrl+K
   * (`_handleGlobalKeydown`, above) and the moment a reopen queued behind a
   * still-animating close (`_palettePendingReopen`) is about to actually run
   * (`_handlePaletteAfterHide`) — real time passes between the press that
   * queues a reopen and the later moment it runs, so whatever made that
   * press valid is not guaranteed to still hold once the deferred close
   * finally settles.
   */
  private _paletteOpenGuardsHold(): boolean {
    return this._isOnChatRoute() && this._isPageVisible() && !this._isUnrelatedModalActive();
  }

  /** True when the event's real (composedPath) origin is inside a terminal pane / xterm surface. */
  private _eventFromTerminalSurface(e: KeyboardEvent): boolean {
    return e.composedPath().some((node) => {
      if (!(node instanceof Element)) return false;
      if (node.tagName === 'SCION-TERMINAL-PANE') return true;
      return node.classList?.contains('xterm') ?? false;
    });
  }

  /** Is the current URL (relative to BASE_URL) `/chat` or a route below it? */
  private _isOnChatRoute(): boolean {
    const base = (import.meta.env.BASE_URL || '/').replace(/\/$/, '');
    let path = window.location.pathname;
    if (base && path.startsWith(base)) {
      path = path.slice(base.length) || '/';
    }
    return path === '/chat' || path.startsWith('/chat/');
  }

  /**
   * Is this page actually visible? The chat page stays mounted (and its
   * document keydown listener stays live) while the terminal workspace hides
   * the route outlet via an ancestor `hidden` attribute, not on this element
   * itself — so this walks up through light DOM and shadow-root hosts,
   * preferring the standard `checkVisibility()` where available.
   */
  private _isPageVisible(): boolean {
    if (document.hidden) return false;
    const checkVisibility = (
      this as unknown as { checkVisibility?: (opts?: Record<string, boolean>) => boolean }
    ).checkVisibility;
    if (typeof checkVisibility === 'function') {
      try {
        return checkVisibility.call(this, { checkOpacity: false, checkVisibilityCSS: true });
      } catch {
        // Fall through to the manual walk below (e.g. not implemented in this environment).
      }
    }
    // eslint-disable-next-line @typescript-eslint/no-unnecessary-type-assertion -- cast through unknown keeps no-this-alias from reporting the loop variable that starts at this element.
    let node: Node | null = this as unknown as Node;
    while (node) {
      const el = node as HTMLElement;
      if (el.hidden) return false;
      if (typeof getComputedStyle === 'function' && node instanceof Element) {
        try {
          const style = getComputedStyle(el);
          if (style.display === 'none' || style.visibility === 'hidden') return false;
        } catch {
          // Ignore — environments without a real layout engine (e.g. some test DOMs).
        }
      }
      const parent: Element | null = (node as Element).parentElement;
      if (parent) {
        node = parent;
        continue;
      }
      const root = node.getRootNode();
      node = root instanceof ShadowRoot ? root.host : null;
    }
    return true;
  }

  /**
   * Is some dialog/drawer other than our own switcher/palette currently
   * open? Queried live at keydown time rather than tracked from `sl-show`/
   * `sl-after-hide` events, for two reasons:
   *
   * 1. Shoelace only fires `sl-show` on an `open` false->true *transition*.
   *    Every real dialog in this app that renders as `<sl-dialog open>`
   *    behind a `when(...)`/ternary (the attachment preview, the interagent
   *    marker overlay, the space rail's emoji picker) is "born open" and
   *    never fires it at all — an event-tracked set would never see them.
   * 2. An event-tracked set only removes an entry on `sl-after-hide`. A
   *    dialog that is *disconnected* while still open (conditional
   *    re-render, conversation switch, back navigation) never fires that
   *    event, so the entry — and the guard it feeds — would leak forever,
   *    permanently killing Ctrl+K for every v2 user.
   *
   * A live query has neither failure mode: it only ever reports what is
   * actually open and connected right now.
   */
  private _isUnrelatedModalActive(): boolean {
    return hasOpenModalDescendant(document, this._switcherEl ?? null);
  }

  /**
   * If another modal opens while the palette is open, close it without
   * restoring focus into hidden chat. `composedPath()[0]` is the
   * real element that emitted `sl-show`, even from inside a shadow root.
   * Only actual modal surfaces close the palette — `sl-show`
   * also fires (bubbling + composed) from non-modal Shoelace elements like
   * `sl-alert` toasts, `sl-tooltip`, `sl-dropdown`, `sl-details` and
   * `sl-select`, none of which should steal focus from an open palette.
   */
  private _handleDocumentModalShow(e: Event): void {
    if (!this.v2PaletteOpen) return;
    const path = e.composedPath();
    if (this._switcherEl && path.includes(this._switcherEl)) return; // our own dialog opening
    const origin = path[0];
    if (!(origin instanceof Element) || !isOpenModalElement(origin)) return;
    this._closePaletteWithoutFocusRestore();
  }

  /**
   * If a route change hides chat while the palette is open, close it
   * without restoring focus into hidden chat. `navigateTo`/`pushState`
   * callers don't fire `popstate` themselves, but the browser does for
   * back/forward, and main.ts's terminal-workspace transition uses
   * `pushState` directly — this covers the case a route change leaves the
   * page non-current while the palette is still open.
   */
  private _handlePopStateForPalette(): void {
    if (!this.v2PaletteOpen) return;
    if (!this._isOnChatRoute() || !this._isPageVisible()) {
      this._closePaletteWithoutFocusRestore();
    }
  }

  private _closePaletteWithoutFocusRestore(): void {
    this._paletteSkipFocusRestore = true;
    this._closePaletteAndCancelLoad();
  }

  // =========================================================================
  // Grouped palette (native chat quick command palette)
  // =========================================================================

  /**
   * Open (or, on a repeat press, close) the grouped palette. Closing here —
   * the "toggle" dismiss path — does not unmount the switcher element; it
   * only flips `open`, so Shoelace's own close animation runs and
   * `sl-after-hide` fires exactly as it does for escape/backdrop, which is
   * what restores deep focus and cursor/selection on every dismissal path.
   *
   * A press that arrives while a previous close is still animating out is
   * queued (`_paletteCloseAnimating`) rather than opened immediately: see
   * `_handlePaletteAfterHide`, which runs the deferred open once that close
   * actually finishes.
   *
   * `mode` defaults to `'toggle'` (the shortcut's behaviour, unchanged byte
   * for byte). `'open'` is the footer button's contract: it never closes an
   * already-open palette and never cancels an in-flight open, so a double
   * tap or double click — common on touch, and not reliably distinguishable
   * from two deliberate presses — can only ever leave the palette open,
   * never toggle it shut. It differs from `'toggle'` at exactly three
   * points, every one of them a no-op or an unconditional set in place of a
   * toggle; everything else (`_openPalette`, the epoch, the watchdog, the
   * lazy load, the after-hide queue and the focus handoff) runs through the
   * same code for both modes.
   */
  private async togglePalette(options: { mode?: 'toggle' | 'open' } = {}): Promise<void> {
    const mode = options.mode ?? 'toggle';
    if (this.v2PaletteOpen) {
      // 'open': the palette is already open and visible — nothing to do.
      if (mode === 'open') return;
      this._closePaletteAndCancelLoad();
      return;
    }
    if (this._palettePendingOpen) {
      // 'open': a first-open lazy import is already in flight from an
      // earlier press — let it finish rather than cancelling it (a 'toggle'
      // here would cancel it instead, see below). This is exactly the race
      // a double tap on the button hits during the very first open.
      if (mode === 'open') return;
      // A second Ctrl+K arrived while the first press's lazy import was
      // still in flight — cancel the pending open rather
      // than opening a second time (or doing nothing, which would silently
      // eat the press). The suspended first call below observes this flag
      // once its await resolves and backs out.
      this._palettePendingOpen = false;
      return;
    }
    if (this._paletteFilePreviewTarget) {
      // The document preview is open, or (Escape already flipped its own
      // `sl-dialog`'s `open` to `false`, so `_isUnrelatedModalActive` no
      // longer sees it) still running its own ~250ms hide animation before
      // `chat-file-preview-close` actually arrives. Opening the palette now
      // would re-capture whatever is focused mid-hide inside the dying
      // preview, which the preview's own delayed close then discards when it
      // restores focus — leaving the just-opened palette with no focus at
      // all. Queue it instead, the same way a still-animating palette close
      // is queued; `_closePaletteFilePreview` serves it once that close
      // actually arrives. Toggled, not set, for the same even-presses-end-
      // closed reason as the palette's own queue below — except for 'open',
      // which sets the queue unconditionally: a button press can only ever
      // ask for open, never cancel a previously queued one.
      this._palettePendingReopen = mode === 'open' ? true : !this._palettePendingReopen;
      this._syncPaletteTypeaheadToQueuedReopen();
      return;
    }
    if (this._paletteCloseAnimating) {
      // A prior close (selection, escape, backdrop, toggle...) hasn't
      // actually finished yet. Flipping `v2PaletteOpen` back to `true` here
      // would set `open` on a dialog Shoelace is still mid-hide-animation
      // on — the panel would stay visibly hidden regardless, and that
      // close's own stale `sl-after-hide` would still fire afterward and run
      // its focus disposition (e.g. focusing the composer) out from under
      // the "reopened" palette. Queue it instead; the open runs once that
      // `sl-after-hide` actually arrives. Toggled, not just set to `true`:
      // the shortcut is a toggle, so a second press during the same pending
      // close cancels the first press's queued reopen rather than leaving it
      // queued — an even number of presses while closing must still end
      // closed, the same as it would with no close in flight at all. 'open'
      // sets it unconditionally instead, for the same reason as above.
      this._palettePendingReopen = mode === 'open' ? true : !this._palettePendingReopen;
      this._syncPaletteTypeaheadToQueuedReopen();
      return;
    }
    await this._openPalette();
  }

  /**
   * On a touch-primary device, imports and mounts the quick switcher (closed)
   * once the page is idle, so a tap can open it and focus its query input
   * inside the tap (see `_openPalette`). Elsewhere it still loads on its
   * first open, so a desktop first load does not fetch it.
   */
  private _schedulePalettePreload(): void {
    if (this.v2SwitcherLoaded || this._cancelPalettePreload || !primaryPointerIsTouch()) return;
    const run = (): void => {
      this._cancelPalettePreload = null;
      if (!this.isConnected || this.v2SwitcherLoaded) return;
      this._loadQuickPalette().then(
        () => {
          if (this.isConnected) this.v2SwitcherLoaded = true;
        },
        // The first open imports it again, and fails loudly if it still can't.
        (err: unknown) => console.debug('[chat] quick switcher preload failed', err)
      );
    };
    const idle = (window as { requestIdleCallback?: typeof requestIdleCallback })
      .requestIdleCallback;
    if (typeof idle === 'function') {
      const handle = idle(run, { timeout: PALETTE_PRELOAD_IDLE_TIMEOUT_MS });
      this._cancelPalettePreload = () => window.cancelIdleCallback(handle);
    } else {
      // Safari has no requestIdleCallback.
      const timer = setTimeout(run, PALETTE_PRELOAD_FALLBACK_DELAY_MS);
      this._cancelPalettePreload = () => clearTimeout(timer);
    }
  }

  /**
   * A queued reopen is an open request too: keys typed until it runs become
   * its query. Cancelling the queue stops the capture.
   */
  private _syncPaletteTypeaheadToQueuedReopen(): void {
    if (this._palettePendingReopen) this._paletteTypeahead.start();
    else this._paletteTypeahead.stop();
  }

  /**
   * The actual open sequence, shared by a fresh `togglePalette` press and a
   * reopen deferred past a pending close. `skipInvokerCapture` is set only
   * by the deferred-reopen path: that call already decided what a later
   * close should restore (see `_handlePaletteAfterHide`'s pending-reopen
   * branch), and capturing again here would overwrite it with whatever is
   * focused mid-animation instead.
   */
  private async _openPalette(options: { skipInvokerCapture?: boolean } = {}): Promise<void> {
    this._palettePendingOpen = true;
    this._paletteOpenEpoch++;
    try {
      // The invoker is read first: on touch, starting the type-ahead moves
      // focus to a hidden field that holds the on-screen keyboard.
      if (!options.skipInvokerCapture) this._capturePaletteInvokerFocus();
      this._paletteTypeahead.start();
      const mountedAtStart = this.v2SwitcherLoaded;
      if (!this.v2SwitcherLoaded) {
        await this._loadQuickPalette();
        this.v2SwitcherLoaded = true;
        // Let <scion-quick-palette> mount and render with open=false first.
        // Shoelace's dialog reacts to `open` transitioning false -> true to
        // run its show animation and fire sl-initial-focus/sl-show; created
        // already-open, it skips that lifecycle entirely — a real Shoelace
        // quirk, confirmed against a real sl-dialog.
        await this.updateComplete;
      }
      if (!this._palettePendingOpen) {
        // Cancelled by a second press while we were awaiting above.
        this._paletteTypeahead.stop();
        return;
      }
      this.v2PaletteOpen = true;
      // A tap with the palette already mounted (this call has not awaited
      // anything): open it and focus its query input now, inside the tap,
      // which is the only focus a home-screen web app on iOS opens the
      // on-screen keyboard for. A first tap before the palette loaded keeps
      // the hidden field that the type-ahead focused above.
      if (this._paletteOpenByTouch && mountedAtStart) {
        (this._switcherEl as ScionQuickPalette | undefined)?.openAndFocusNow();
      }
      this._startPaletteVisibilityWatchdog();
      this._loadPaletteGroupsOnOpen();
    } catch (err) {
      this._paletteTypeahead.stop();
      throw err;
    } finally {
      this._palettePendingOpen = false;
    }
  }

  /**
   * Keep the Documents group in sync with `chatRecentFiles`, combined with
   * any readable artifacts loaded lazily on palette open. Documents stays
   * immediately `'ready'` with recent files so artifact loading never blocks
   * the palette or other groups.
   */
  private _handleRecentFilesSnapshot(snapshot: RecentFilesSnapshot): void {
    this._recentFilesRecords = snapshot.records;
    this._publishDocumentsGroup();
  }

  private _publishDocumentsGroup(): void {
    this.v2PaletteGroups = {
      ...this.v2PaletteGroups,
      documents: {
        status: 'ready',
        candidates: [
          ...buildDocumentCandidates(this._recentFilesRecords),
          ...this._documentArtifactCandidates,
        ],
      },
    };
  }

  /**
   * Lazily fetch readable artifacts for the Documents group on palette open.
   * Never blocks other groups; loading, error (including disabled/unconfigured
   * artifacts), and empty states degrade silently to the recent-files list.
   */
  private async _loadPaletteDocumentArtifacts(): Promise<void> {
    try {
      const userId = this.pageData?.user?.id || '';
      const candidates = await this._paletteDataController.loadDocumentArtifacts(userId);
      if (!this.v2PaletteOpen) return;
      this._documentArtifactCandidates = candidates;
      this._publishDocumentsGroup();
    } catch (err) {
      if (err instanceof DOMException && err.name === 'AbortError') return;
      if (this._documentArtifactCandidates.length > 0) {
        this._documentArtifactCandidates = [];
        this._publishDocumentsGroup();
      }
    }
  }

  /**
   * Keep the open palette's Agents group current with the agent store:
   * every ready hub snapshot (an SSE change, a revalidation) re-derives the
   * candidates against the DM recency of the last load, with no request.
   * Progress snapshots are left to the load that asked for them, and
   * nothing is published while the palette is closed (the next open
   * rebuilds the group), while an Agents load is in flight, or before one
   * succeeded.
   */
  private _handlePaletteAgentSnapshot(snapshot: AgentListSnapshot): void {
    if (!this.v2PaletteOpen) return;
    if (snapshot.status !== 'ready') return;
    if (this._paletteGroupLoadToken.agents !== undefined) return;
    const candidates = this._paletteDataController.deriveAgentCandidates(snapshot);
    if (!candidates) return;
    this.v2PaletteGroups = { ...this.v2PaletteGroups, agents: { status: 'ready', candidates } };
  }

  /**
   * Rebuild the open palette's Agents rows from the store's current hub
   * snapshot after the project ID to slug map changed, so a row whose
   * project slug just became known shows it. Same guards as
   * {@link _handlePaletteAgentSnapshot}.
   */
  private _refreshPaletteAgentRows(): void {
    const snapshot = agentStore.peek(HUB_AGENTS_QUERY);
    if (snapshot) this._handlePaletteAgentSnapshot(snapshot);
  }

  /**
   * On open, reuse a People or Threads snapshot when it is still inside the
   * 30s cache window and nothing has invalidated it since; a group that has
   * never loaded, is stale, or was marked dirty by an SSE event gets a fresh
   * fetch instead. Agents always loads: its rows come from the agent store
   * (from memory once loaded) and its DM recency is fetched only when the
   * last DM list is stale (see `_loadPaletteAgents`). Documents
   * is not fetched here — see `_handleRecentFilesSnapshot`.
   */
  private _loadPaletteGroupsOnOpen(): void {
    // The query starts empty: drop the last open's search hits.
    this._publishPalettePeopleSearch(this._paletteDataController.clearPeopleSearch());
    void this._loadPaletteAgents();
    if (!this._shouldUseCachedPaletteGroup('people')) void this._loadPalettePeople();
    if (!this._shouldUseCachedPaletteGroup('threads')) void this._loadPaletteThreads();
    void this._loadPaletteDocumentArtifacts();
  }

  private _shouldUseCachedPaletteGroup(group: PaletteGroup): boolean {
    const state = this.v2PaletteGroups[group];
    if (!state || state.status !== 'ready') return false;
    if (this._paletteGroupDirty[group]) return false;
    const cachedAt = this._paletteGroupCacheAt[group];
    if (!cachedAt) return false;
    return Date.now() - cachedAt < PALETTE_GROUP_CACHE_MS;
  }

  /**
   * Mark one or more palette groups stale: their cached snapshot (if any) is
   * no longer trusted for a future open, and — if the palette is currently
   * open — a 500ms debounced refresh reloads them shortly. Safe to call
   * whether or not the palette is loaded/open.
   */
  private _markPaletteGroupsDirty(...groups: PaletteGroup[]): void {
    for (const group of groups) {
      this._paletteGroupDirty[group] = true;
      this._paletteGroupInvalidationEpoch[group] =
        (this._paletteGroupInvalidationEpoch[group] ?? 0) + 1;
    }
    if (this.v2PaletteOpen) this._schedulePaletteDebouncedRefresh();
  }

  /**
   * Mark the Agents group's DM list stale. While the palette is open, the
   * debounced refresh re-reads it, so recency follows new messages; when
   * closed, the next open does.
   */
  private _markAgentDmsStale(): void {
    this._paletteDataController.markAgentDmsStale();
    if (!this.v2PaletteOpen) return;
    this._agentDmsRefreshPending = true;
    this._schedulePaletteDebouncedRefresh();
  }

  /** Snapshot the invalidation epoch for `group` at load start — pass the result to {@link _finishPaletteGroupLoad}. */
  private _beginPaletteGroupLoad(group: PaletteGroup): number {
    return this._paletteGroupInvalidationEpoch[group] ?? 0;
  }

  /**
   * Mark a successful load's group fresh — but only if nothing invalidated
   * it since {@link _beginPaletteGroupLoad} captured `epochAtStart`. If an
   * invalidation landed mid-load, leave `dirty=true` and the cache timestamp
   * untouched: the debounced refresh that invalidation already scheduled (or
   * the next open, since a dirty group is never cache-eligible) will pick up
   * the real, current data instead of the possibly-stale snapshot this load
   * just fetched.
   */
  private _finishPaletteGroupLoad(group: PaletteGroup, epochAtStart: number): void {
    if ((this._paletteGroupInvalidationEpoch[group] ?? 0) !== epochAtStart) return;
    this._paletteGroupDirty[group] = false;
    this._paletteGroupCacheAt[group] = Date.now();
  }

  private _schedulePaletteDebouncedRefresh(): void {
    if (this._paletteRefreshDebounce) clearTimeout(this._paletteRefreshDebounce);
    this._paletteRefreshDebounce = setTimeout(() => {
      this._paletteRefreshDebounce = null;
      this._refreshDirtyPaletteGroups();
    }, PALETTE_REFRESH_DEBOUNCE_MS);
  }

  private _stopPaletteDebouncedRefresh(): void {
    if (this._paletteRefreshDebounce) {
      clearTimeout(this._paletteRefreshDebounce);
      this._paletteRefreshDebounce = null;
    }
  }

  /**
   * Reload every group an SSE event invalidated while the palette is open. A
   * group not currently dirty is left untouched.
   *
   * A dirty group whose own loader is still mid-flight (see
   * `_paletteGroupLoadToken`'s doc comment) is *not* reloaded here — doing so
   * would call straight into the data controller's own supersede logic and
   * abort that still-running fetch, and on a hub where invalidations arrive
   * more often than one fetch takes to finish, every restart would cancel
   * the last one's progress before it could ever land, so the group would
   * never resolve. Instead this reschedules another debounced check: once
   * the in-flight load finally settles, a later tick here finds it no longer
   * in flight (still dirty, since that load's own epoch check leaves `dirty`
   * set) and reloads it then — one coalesced follow-up fetch per burst of
   * invalidations, just deferred until the fetch already running is done.
   */
  private _refreshDirtyPaletteGroups(): void {
    if (!this.v2PaletteOpen) return;
    let deferred = false;
    // The groups refreshed on invalidation; Agents follows the agent store
    // and `documents` is never dirtied.
    for (const group of ['people', 'threads'] as const) {
      if (!this._paletteGroupDirty[group]) continue;
      if (this._paletteGroupLoadToken[group] !== undefined) {
        deferred = true;
        continue;
      }
      if (group === 'people') void this._loadPalettePeople();
      else void this._loadPaletteThreads();
    }
    // Agents rows follow the agent store; only their DM recency is re-read.
    if (this._agentDmsRefreshPending) {
      if (this._paletteGroupLoadToken.agents !== undefined) deferred = true;
      else void this._loadPaletteAgents({ keepReady: true });
    }
    if (deferred) this._schedulePaletteDebouncedRefresh();
  }

  /**
   * Bounded polling for the "route hides chat" case while the palette
   * is open. `popstate` alone is not enough: the terminal-workspace
   * transition (and other in-page navigations) change the route via
   * `history.pushState` directly, which — by design of the History API —
   * does not fire `popstate` itself; only actual back/forward navigation
   * does. A short interval catches that case (and any other way the page
   * could stop being the current route/visible) without depending on how
   * the transition happens, at the cost of a small close delay instead of
   * an instant one. The popstate listener still gives instant closing for
   * real back/forward.
   */
  private _startPaletteVisibilityWatchdog(): void {
    this._stopPaletteVisibilityWatchdog();
    this._paletteVisibilityWatchdog = setInterval(() => {
      if (!this.v2PaletteOpen) {
        this._stopPaletteVisibilityWatchdog();
        return;
      }
      if (!this._isOnChatRoute() || !this._isPageVisible()) {
        this._closePaletteWithoutFocusRestore();
      }
    }, 250);
  }

  private _stopPaletteVisibilityWatchdog(): void {
    if (this._paletteVisibilityWatchdog) {
      clearInterval(this._paletteVisibilityWatchdog);
      this._paletteVisibilityWatchdog = null;
    }
  }

  /**
   * Close the palette and cancel any in-flight group load — closing the
   * palette cancels in-flight first-open work but retains completed groups.
   * `cancel()` on an already-settled controller is a harmless no-op, so this
   * is safe to call from every close path uniformly. `v2PaletteOpen` flips
   * synchronously here, but the dialog itself is still playing its hide
   * animation — `_paletteCloseAnimating` marks that window until this
   * close's own `sl-after-hide` arrives (see `togglePalette`).
   */
  private _closePaletteAndCancelLoad(): void {
    this._paletteDataController.cancel();
    // Supersede a People load still resolving identity when the palette
    // closes — the data controller's own cancel() above doesn't reach
    // `_resolveSelfUserId`'s `/auth/me` fetch.
    this._peopleLoadSeq++;
    // Stop that fetch immediately rather than leaving it running for up to
    // AGENTS_IDLE_TIMEOUT_MS — `_peopleLoadSeq` above already guarantees its
    // (eventual) result can't publish, so this is a resource-usage fix, not
    // a correctness one.
    this._selfUserAbortController?.abort();
    this._selfUserAbortController = null;
    this._stopPaletteVisibilityWatchdog();
    this._stopPaletteDebouncedRefresh();
    this._stopPalettePeopleSearch();
    // A close that must not touch focus (see _paletteSkipFocusRestore) drops
    // a pending open's hidden keyboard field without refocusing anything.
    this._paletteTypeahead.stop({ restoreFocus: !this._paletteSkipFocusRestore });
    this.v2PaletteOpen = false;
    this._paletteCloseAnimating = true;
  }

  /**
   * Load the Agents group: the agent store's hub list joined with the DM
   * list for recency. Between loads the group follows the store through
   * {@link _handlePaletteAgentSnapshot}.
   *
   * Until a complete snapshot has been published (see
   * {@link _agentsSnapshotComplete}), publishes candidates progressively as
   * each agents page arrives (see
   * {@link ChatPaletteDataController.loadAgentsGroup}'s `onProgress`) —
   * recency not yet known for any of them, since the DM list a page's
   * recency depends on is only fetched once the whole agents list is in —
   * rather than holding every row back until the last page lands: a hub
   * with a long agent list can take a while to finish paginating, and the
   * group should show *something* well before that.
   *
   * A refresh of a group that already holds a complete snapshot (see
   * {@link _agentsSnapshotComplete}) does **not** wire `onProgress`: a
   * progress tick would replace that complete, DM-ranked list with page one
   * alone — recency reset to unknown, a manually-selected row past page one
   * gone — for the whole reload. The previous snapshot is left on screen
   * untouched (see the `loading` state set below, which keeps
   * `previous?.candidates`) until the refreshed result actually displaces
   * it.
   *
   * With `keepReady`, a ready group stays ready, showing its rows, while the
   * load re-reads recency.
   *
   * `token` identifies this call for {@link _paletteGroupLoadToken}'s
   * `finally` check only: a load superseded by a newer one for this group
   * cannot clear bookkeeping that belongs to that newer load. Nothing else
   * here needs to check it — the data controller's own generation check
   * already filters a superseded call's `onProgress` ticks and turns its
   * eventual resolution into an `AbortError`, which the catch branch below
   * handles directly.
   */
  private async _loadPaletteAgents(options: { keepReady?: boolean } = {}): Promise<void> {
    const token = {};
    this._paletteGroupLoadToken.agents = token;
    this._agentDmsRefreshPending = false;
    // With a ready store snapshot and a fresh DM list the group is shown at
    // once; the load below then only confirms (or revalidates) it.
    const instant = this._paletteDataController.peekAgentsGroup();
    const previous = this.v2PaletteGroups.agents;
    if (instant) {
      this.v2PaletteGroups = {
        ...this.v2PaletteGroups,
        agents: { status: 'ready', candidates: instant },
      };
    } else if (!options.keepReady || previous?.status !== 'ready') {
      this.v2PaletteGroups = {
        ...this.v2PaletteGroups,
        agents: { status: 'loading', candidates: previous?.candidates ?? [] },
      };
    }
    try {
      const candidates = await this._paletteDataController.loadAgentsGroup(
        this._agentsSnapshotComplete
          ? undefined
          : (partial) => {
              this.v2PaletteGroups = {
                ...this.v2PaletteGroups,
                agents: { status: 'loading', candidates: partial },
              };
            }
      );
      this.v2PaletteGroups = { ...this.v2PaletteGroups, agents: { status: 'ready', candidates } };
      this._agentsSnapshotComplete = true;
    } catch (err) {
      if (err instanceof DOMException && err.name === 'AbortError') return;
      const message = err instanceof PaletteLoadError || err instanceof Error ? err.message : '';
      // Keep whatever candidates are already on screen (partial progress, or
      // an untouched previous-ready snapshot) rather than wiping them: an
      // idle timeout on a hub whose list is simply bigger than expected
      // should read as "partial list, Retry for the rest", not an empty
      // error.
      this.v2PaletteGroups = {
        ...this.v2PaletteGroups,
        agents: {
          status: 'error',
          candidates: this.v2PaletteGroups.agents?.candidates ?? [],
          ...(message ? { error: message } : {}),
        },
      };
    } finally {
      if (this._paletteGroupLoadToken.agents === token) {
        delete this._paletteGroupLoadToken.agents;
      }
    }
  }

  /**
   * Resolve the authenticated self ID for the palette's People group,
   * fetching `/api/v1/auth/me` when `pageData.user.id` isn't known yet (the
   * same fallback `resolveDMByPeerId` already uses for token-based auth) and
   * caching the result onto `pageData.user`. Returns `''` if identity truly
   * cannot be resolved right now — the caller must not publish or cache a
   * `ready` People group in that case: a `''` self ID excludes nothing, so a
   * real self row — and a nonsensical self-DM target — could otherwise leak
   * into the list and get cached for 30s with no way to self-correct once
   * identity does resolve.
   *
   * Does not mark People dirty itself: its only caller,
   * {@link _loadPalettePeople}, uses the resolved ID immediately within the
   * very same load, so a self-triggered dirty mark would only bump the
   * group's own invalidation epoch out from under its own
   * {@link _finishPaletteGroupLoad} check and schedule a pointless second
   * reload 500ms later. A genuinely external resolver (one that is not
   * itself in the middle of a People load) is responsible for marking
   * People dirty if it wants a still-open palette to retry.
   *
   * Bounded by {@link AGENTS_IDLE_TIMEOUT_MS} (shared with the Agents
   * group's own idle bound): a hung `/api/v1/auth/me` would otherwise never
   * let this function return at all, which would in turn hold
   * {@link _loadPalettePeople}'s load token forever — its `finally` can't run
   * until this `await` settles one way or another. A timeout here settles it
   * with the same `''`-means-unresolved outcome as any other failure.
   *
   * Also aborted directly — not only by the idle timeout — on close
   * ({@link _closePaletteAndCancelLoad}) and on a newer People load, which
   * aborts the previous call's still-pending fetch first via
   * {@link _selfUserAbortController}, same abort-the-predecessor pattern as
   * {@link ChatPaletteDataController}'s own per-group loaders, so the old
   * request doesn't keep running for up to {@link AGENTS_IDLE_TIMEOUT_MS}
   * after nothing can use its result. That abort is a resource-usage measure
   * only, not the correctness guard — a stale resolution (abort-triggered or
   * not) can still only return `''`, and {@link _peopleLoadSeq} is what
   * actually keeps a stale result from publishing, with or without it.
   *
   * The predecessor abort runs even when this call resolves synchronously
   * from `known` below, since a previous call's own fetch may still be
   * in flight regardless of whether this one needs to make one of its own.
   */
  private async _resolveSelfUserId(): Promise<string> {
    this._selfUserAbortController?.abort();
    const known = this.pageData?.user?.id;
    if (known) return known;
    const timeoutController = new AbortController();
    this._selfUserAbortController = timeoutController;
    const timeoutId = setTimeout(() => timeoutController.abort(), AGENTS_IDLE_TIMEOUT_MS);
    try {
      const authRes = await apiFetch('/api/v1/auth/me', { signal: timeoutController.signal });
      if (authRes.ok) {
        const authData = (await authRes.json()) as { id?: string };
        if (authData.id && this.pageData) {
          // A plain field write, not a `pageData` reassignment. `updated()`
          // re-parses the current route whenever `changedProperties`
          // contains `pageData` — that path exists so the page parses its
          // route when `main.ts` hands a freshly created element its
          // `pageData` (alongside the parse `connectedCallback` does); it is
          // not a response to an identity change. Resolving identity here,
          // in the background, while a conversation may already be open,
          // must not re-trigger that parse and revert it to whatever the
          // URL happens to read right now. `requestUpdate()` with no
          // property name still schedules the render every pageData-bound
          // binding (e.g. currentUserId) needs, without adding `pageData`
          // to that set.
          if (this.pageData.user) {
            this.pageData.user.id = authData.id;
          } else {
            this.pageData.user = { id: authData.id, email: '', name: '' };
          }
          this.requestUpdate();
          return authData.id;
        }
      }
    } catch {
      // Identity truly unavailable right now — a timeout abort, a
      // close/supersede abort, or a genuine fetch failure are all treated
      // alike: the caller gets '' and treats it as failure.
    } finally {
      clearTimeout(timeoutId);
      // Only clear the field if it's still this call's own controller — a
      // newer call's abort-the-predecessor step above may already have
      // replaced it with its own, and this (now-superseded) call's finally
      // must not null out a newer call's live controller out from under it.
      if (this._selfUserAbortController === timeoutController) {
        this._selfUserAbortController = null;
      }
    }
    return '';
  }

  /**
   * Load the People group. Requires the authenticated self ID (resolved via
   * {@link _resolveSelfUserId}) to exclude the current user from the list and
   * to build the deterministic sorted-user DM key on selection
   * (`openDM`/`buildDMKey`). If identity cannot be resolved, the group is
   * published as a retryable error — never as a self-inclusive `ready` list,
   * and never cached.
   */
  private async _loadPalettePeople(): Promise<void> {
    const token = {};
    this._paletteGroupLoadToken.people = token;
    this.v2PaletteGroups = {
      ...this.v2PaletteGroups,
      people: { status: 'loading', candidates: this.v2PaletteGroups.people?.candidates ?? [] },
    };
    const epochAtStart = this._beginPaletteGroupLoad('people');
    try {
      const mySeq = ++this._peopleLoadSeq;
      const selfId = await this._resolveSelfUserId();
      // The identity fetch above is aborted directly on close/supersede as
      // well as bounded by its own idle-timeout signal, but that abort is a
      // resource-usage measure, not what keeps a stale result from
      // publishing — this manual guard, keyed on this load's own sequence
      // token, is. Not `v2PaletteOpen`: closing and reopening sets
      // `v2PaletteOpen` back to `true`, which would let a stale load's
      // identity resolution overwrite a newer, already-`ready` People state.
      // A newer People load (from a reopen, a refresh, or another call) or a
      // close in the meantime bumps `_peopleLoadSeq`, superseding this one.
      // This return still runs the `finally` below, which is exactly why
      // that `finally` must check `token` itself rather than clearing
      // unconditionally — see `_paletteGroupLoadToken`'s doc comment.
      if (mySeq !== this._peopleLoadSeq) {
        return;
      }
      if (!selfId) {
        this.v2PaletteGroups = {
          ...this.v2PaletteGroups,
          people: {
            status: 'error',
            candidates: [],
            error: 'Could not resolve your identity yet.',
          },
        };
        return;
      }
      // Unlike Agents/Threads (see their own loaders' doc comments), this
      // check is reachable: a newer People load (B) can already be awaiting
      // its own `_resolveSelfUserId` — not covered by the data controller's
      // generation check — while this load (A) is still inside
      // `loadPeopleGroup`, which nothing has superseded from the data
      // controller's point of view. Without
      // this, A resolving after B has taken over would publish a stale
      // `ready` list over B's own in-progress (or already-`ready`) state.
      const candidates = await this._paletteDataController.loadPeopleGroup(selfId);
      if (this._paletteGroupLoadToken.people !== token) return;
      this.v2PaletteGroups = { ...this.v2PaletteGroups, people: { status: 'ready', candidates } };
      this._finishPaletteGroupLoad('people', epochAtStart);
    } catch (err) {
      if (err instanceof DOMException && err.name === 'AbortError') return;
      // Reachable for the same reason as the success-path check above: a
      // newer People load (B) can already be awaiting its own identity while
      // this load (A) fails for a real (non-abort) reason inside
      // `loadPeopleGroup` — nothing the data controller tracks has
      // superseded A, since B has not called `loadPeopleGroup` yet, so A's
      // failure is not reclassified as an abort. Without this, A's failure
      // would publish a stale `error` (wiping candidates) over B's own
      // in-progress or already-`ready` state.
      if (this._paletteGroupLoadToken.people !== token) return;
      const message = err instanceof PaletteLoadError || err instanceof Error ? err.message : '';
      this.v2PaletteGroups = {
        ...this.v2PaletteGroups,
        people: { status: 'error', candidates: [], ...(message ? { error: message } : {}) },
      };
    } finally {
      if (this._paletteGroupLoadToken.people === token) {
        delete this._paletteGroupLoadToken.people;
      }
    }
  }

  /**
   * Load (or, with `retryOnly`, re-fetch only the previously-failed spaces
   * of) the Threads group. A partial failure keeps the group `'ready'` with
   * its successful rows selectable and `incomplete: true`, rather than
   * hiding them behind an `'error'` state.
   *
   * `token` identifies this call for {@link _paletteGroupLoadToken}'s
   * `finally` check only — see `_loadPaletteAgents`'s doc comment for why
   * nothing else here needs it.
   */
  private async _loadPaletteThreads(retryOnly = false): Promise<void> {
    const token = {};
    this._paletteGroupLoadToken.threads = token;
    const previous = this.v2PaletteGroups.threads;
    this.v2PaletteGroups = {
      ...this.v2PaletteGroups,
      threads: {
        status: 'loading',
        candidates: previous?.candidates ?? [],
        ...(previous?.incomplete ? { incomplete: true } : {}),
      },
    };
    const epochAtStart = this._beginPaletteGroupLoad('threads');
    try {
      const result = retryOnly
        ? await this._paletteDataController.retryThreadsGroup()
        : await this._paletteDataController.loadThreadsGroup();
      this.v2PaletteGroups = {
        ...this.v2PaletteGroups,
        threads: {
          status: 'ready',
          candidates: result.candidates,
          ...(result.incomplete ? { incomplete: true } : {}),
        },
      };
      this._finishPaletteGroupLoad('threads', epochAtStart);
    } catch (err) {
      if (err instanceof DOMException && err.name === 'AbortError') return;
      const message = err instanceof PaletteLoadError || err instanceof Error ? err.message : '';
      this.v2PaletteGroups = {
        ...this.v2PaletteGroups,
        threads: { status: 'error', candidates: [], ...(message ? { error: message } : {}) },
      };
    } finally {
      if (this._paletteGroupLoadToken.threads === token) {
        delete this._paletteGroupLoadToken.threads;
      }
    }
  }

  /**
   * Follow the palette's query for the People group, whose rows otherwise
   * hold only the hub's recently seen users. Every edit aborts an
   * in-flight search; a query of {@link PEOPLE_SEARCH_MIN_CHARS} or more
   * characters searches the hub once edits pause for
   * {@link PALETTE_PEOPLE_SEARCH_DEBOUNCE_MS}, and a shorter one drops the
   * hits. The palette ranks whatever rows the group holds.
   */
  private _handlePaletteQuery(e: CustomEvent<PaletteQueryDetail>): void {
    if (!this.v2PaletteOpen) return;
    this._stopPalettePeopleSearch();
    const query = normalizePeopleQuery(e.detail?.query ?? '');
    if (query.length < PEOPLE_SEARCH_MIN_CHARS) {
      this._publishPalettePeopleSearch(this._paletteDataController.clearPeopleSearch());
      return;
    }
    this._palettePeopleSearchTimer = setTimeout(() => {
      this._palettePeopleSearchTimer = null;
      void this._searchPalettePeople(query);
    }, PALETTE_PEOPLE_SEARCH_DEBOUNCE_MS);
  }

  private async _searchPalettePeople(query: string): Promise<void> {
    let candidates: PaletteCandidate[] | null;
    try {
      candidates = await this._paletteDataController.searchPeople(query);
    } catch {
      // Superseded by a later edit or a close (an AbortError), which owns the
      // group from here; `searchPeople` reports any other failure as no hits.
      return;
    }
    if (!this.v2PaletteOpen) return;
    this._publishPalettePeopleSearch(candidates);
  }

  /**
   * Publish a People group rebuilt around search hits. Only over a `ready`
   * group: a load in flight includes the hits when it finishes, and an
   * error stays until retried.
   */
  private _publishPalettePeopleSearch(candidates: PaletteCandidate[] | null): void {
    if (!candidates) return;
    if (this.v2PaletteGroups.people?.status !== 'ready') return;
    this.v2PaletteGroups = { ...this.v2PaletteGroups, people: { status: 'ready', candidates } };
  }

  /** Cancel a pending or in-flight People search, keeping the hits already shown. */
  private _stopPalettePeopleSearch(): void {
    if (this._palettePeopleSearchTimer) {
      clearTimeout(this._palettePeopleSearchTimer);
      this._palettePeopleSearchTimer = null;
    }
    this._paletteDataController.abortPeopleSearch();
  }

  /**
   * Retry a failed (or partially failed) palette group. Threads retries only
   * its own previously-failed spaces via
   * {@link ChatPaletteDataController.retryThreadsGroup}.
   */
  private _handlePaletteRetry(e: CustomEvent<{ group: PaletteGroup }>): void {
    const group = e.detail?.group;
    if (group === 'agents') void this._loadPaletteAgents();
    else if (group === 'people') void this._loadPalettePeople();
    else if (group === 'threads') void this._loadPaletteThreads(true);
  }

  /**
   * A palette selection is untrusted stale UI state until checked against
   * the freshly loaded group: verify the candidate is still present before
   * navigating. A `dm` target reuses the existing `openDM` — same typed
   * peerKind and deterministic DM key as a member-click or mention-click
   * selection. A `thread` target reuses the rail's own in-page navigation
   * path (`navigateToThread`), which already routes correctly when a
   * project has no known slug. A `document` target does not navigate at all:
   * it records a pending preview target that `_handlePaletteAfterHide` opens
   * once the palette's own close animation actually finishes, so the preview
   * dialog is never fighting the palette dialog for focus at the same time.
   */
  private _handlePaletteSelect(e: CustomEvent<{ target: PaletteTarget }>): void {
    const target = e.detail?.target;
    this._closePaletteAndCancelLoad();
    // Chat builds no `agent` candidates (its agent rows open a DM), so an
    // `agent` target can only be stale or foreign UI state.
    if (!target || target.kind === 'agent') return;
    if (target.kind === 'dm') {
      const group = target.peerKind === 'agent' ? 'agents' : 'people';
      const stillPresent = (this.v2PaletteGroups[group]?.candidates ?? []).some(
        (c) =>
          c.target.kind === 'dm' &&
          c.target.peerKind === target.peerKind &&
          c.target.peerId === target.peerId
      );
      // A rejected stale candidate falls through to the normal (invoker-
      // restoring) dismissal path below — only an actual navigation takes
      // the "focus the new composer" path. The flag is set only once a
      // navigation is confirmed, so sl-after-hide never points at a composer
      // that was never opened.
      if (!stillPresent) return;
      this._paletteClosedBySelection = true;
      this.openDM(target.peerId, target.peerKind, target.displayName);
      return;
    }
    if (target.kind === 'document') {
      const stillPresent = (this.v2PaletteGroups.documents?.candidates ?? []).some(
        (c) => c.target.kind === 'document' && c.target.file.key === target.file.key
      );
      // Same untrusted-stale-UI-state check as the dm/thread branches. A
      // rejected stale candidate falls through to the normal invoker-
      // restoring dismissal below — the pending-preview flag is set only
      // once a preview target is confirmed, so sl-after-hide never opens a
      // preview for a document the refresh already dropped.
      if (!stillPresent) return;
      this._pendingDocumentPreviewTarget = recentFileToPreviewTarget(target.file);
      return;
    }
    if (target.kind === 'artifact') {
      const stillPresent = (this.v2PaletteGroups.documents?.candidates ?? []).some(
        (c) =>
          c.target.kind === 'artifact' &&
          c.target.artifactId === target.artifactId &&
          c.target.scopeRef === target.scopeRef
      );
      if (!stillPresent) return;
      this._paletteClosedBySelection = true;
      navigateTo(artifactPagePath({ id: target.artifactId, scopeRef: target.scopeRef }));
      return;
    }
    const stillPresent = (this.v2PaletteGroups.threads?.candidates ?? []).some(
      (c) =>
        c.target.kind === 'thread' &&
        c.target.projectId === target.projectId &&
        c.target.threadId === target.threadId
    );
    if (!stillPresent) return;
    this._paletteClosedBySelection = true;
    this.navigateToThread({
      conversationKey: target.threadId,
      projectId: target.projectId,
      ...(target.projectSlug ? { projectSlug: target.projectSlug } : {}),
      threadName: target.threadName,
      ...(target.defaultAgent ? { defaultAgent: target.defaultAgent } : {}),
    });
  }

  /**
   * Escape/backdrop/close-button: Shoelace is already animating its own
   * close in parallel (we never preventDefault its sl-request-close), so
   * this just syncs our `open` truth to match — see togglePalette's doc
   * comment for why this doesn't unmount the element. The reason itself
   * doesn't change what happens next — sl-after-hide always restores the
   * invoker for a non-selection dismissal — so it isn't threaded further.
   */
  private _handlePaletteDismiss(): void {
    this._closePaletteAndCancelLoad();
  }

  /**
   * Fires once Shoelace's close animation actually completes, regardless of
   * how the palette closed. A conversation selection focuses the new
   * composer; a document selection opens the page-level preview (the
   * invoker stays captured for the preview to restore later, so exactly one
   * modal owns focus at a time); a reopen queued during this close
   * (`_palettePendingReopen`) takes over instead of running this close's own
   * disposition; every other dismissal restores the captured invoker.
   */
  private _handlePaletteAfterHide(e: Event): void {
    // Focus/close handlers must be filtered to the owned dialog, not nested
    // bubbling events. This listener sits on <scion-quick-palette> itself,
    // one shadow-root boundary away from the actual sl-dialog that emits
    // sl-after-hide — any *other* Shoelace modal a future change nests
    // inside the switcher would otherwise bubble through here and wrongly
    // trigger a focus restore/composer-focus that this dismissal was never
    // about.
    const origin = e.composedPath()[0] as Element | undefined;
    if (!origin || !origin.classList?.contains('palette-dialog')) return;
    this._paletteCloseAnimating = false;
    if (this._palettePendingReopen) {
      // A Cmd/Ctrl+K arrived while this close was still animating out — see
      // togglePalette. This close's own disposition (composer focus, a
      // pending document preview, or an invoker restore) never ran and never
      // will: the user has already asked to reopen, which takes over focus
      // itself — provided the reopen is still actually allowed.
      const wasClosedBySelection = this._paletteClosedBySelection;
      this._palettePendingReopen = false;
      this._paletteClosedBySelection = false;
      this._paletteSkipFocusRestore = false;
      this._pendingDocumentPreviewTarget = null;
      if (this._paletteOpenGuardsHold()) {
        // The reopened palette owns focus right now — it must not re-capture
        // "whatever happens to be focused mid-animation" (likely nothing
        // useful) as what a *later* close on it should restore. The
        // superseded close's own would-be disposition is what that later
        // close should still land on: the composer a selection was about to
        // focus, or — for every other dismissal kind (escape, backdrop,
        // toggle, a discarded document preview) — whatever invoker was
        // already captured when the palette was first opened, left
        // untouched rather than re-captured.
        // Open first: `_openPalette` bumps `_paletteOpenEpoch` synchronously
        // before its own first `await`, so the value read right after this
        // call already reflects *this* open — not a later one that might
        // start (and bump it again) before the retarget's own await below
        // resolves.
        void this._openPalette({ skipInvokerCapture: true });
        if (wasClosedBySelection && this._selectionHandsFocusToComposer()) {
          void this._retargetPaletteInvokerToNewComposer(this._paletteOpenEpoch);
        }
      } else {
        // Real time passed between the press that queued this reopen and
        // this moment: another modal can have opened, or the route/
        // visibility can have changed. Whatever now blocks a fresh
        // Cmd/Ctrl+K blocks this deferred one too — opening anyway would
        // stack the palette over that modal, or open it invisibly on a page
        // that just stopped being current. Whatever now owns the page
        // (the new modal, the new route) owns focus too, so the old invoker
        // is discarded rather than restored into a page it may no longer
        // belong to.
        this._paletteInvoker = null;
        this._paletteInvokerSelection = null;
        this._paletteTypeahead.stop({ restoreFocus: false });
      }
      return;
    }
    if (this._paletteSkipFocusRestore) {
      // Closed programmatically (route change hid chat, or another modal
      // opened) — the invoker may now be hidden or gone; do not touch focus.
      this._paletteSkipFocusRestore = false;
      this._paletteInvoker = null;
      this._paletteInvokerSelection = null;
      return;
    }
    if (this._pendingDocumentPreviewTarget) {
      const target = this._pendingDocumentPreviewTarget;
      this._pendingDocumentPreviewTarget = null;
      if (!this._paletteOpenGuardsHold()) {
        // Real time passed between the selection and this moment: another
        // modal can have opened, or the route/visibility can have changed.
        // Opening the preview anyway would stack it over that modal, or open
        // it on a page that is no longer current — the same reasoning as the
        // queued-reopen branch above. The old invoker is discarded rather
        // than restored into a page it may no longer belong to.
        this._paletteInvoker = null;
        this._paletteInvokerSelection = null;
        return;
      }
      // The invoker deliberately stays captured: the preview dialog is about
      // to become the sole modal in control of focus, and
      // _closePaletteFilePreview restores the invoker once it closes.
      this._paletteFilePreviewTarget = target;
      void this._focusIntoFilePreview();
      return;
    }
    if (this._paletteClosedBySelection) {
      this._paletteClosedBySelection = false;
      if (this._selectionHandsFocusToComposer()) {
        void this._focusComposerAfterPaletteSelection();
      } else {
        this._focusPaletteFallback();
      }
      return;
    }
    this._restorePaletteInvokerFocus();
  }

  /**
   * The page-level preview's `chat-file-preview-close`: clear the target,
   * then either serve a Cmd/Ctrl+K queued behind this close (see
   * `togglePalette`) or restore the focus captured when the palette
   * originally opened.
   */
  private _closePaletteFilePreview(): void {
    this._paletteFilePreviewTarget = null;
    if (this._palettePendingReopen) {
      this._palettePendingReopen = false;
      if (this._paletteOpenGuardsHold()) {
        // The original invoker (the composer a document selection closed the
        // palette from, with its selection) stays captured for the reopened
        // palette's own later close to restore — the same
        // skipInvokerCapture reasoning as the palette's own queued reopen.
        void this._openPalette({ skipInvokerCapture: true });
        return;
      }
      // Real time passed between the press that queued this reopen and this
      // moment: another modal can have opened, or the route/visibility can
      // have changed. Whatever now blocks a fresh Cmd/Ctrl+K blocks this
      // deferred one too, so the old invoker is discarded rather than
      // restored into a page it may no longer belong to.
      this._paletteInvoker = null;
      this._paletteInvokerSelection = null;
      this._paletteTypeahead.stop({ restoreFocus: false });
      return;
    }
    this._restorePaletteInvokerFocus();
  }

  /**
   * `<scion-chat-file-preview>` is mounted once, always `<sl-dialog open>` —
   * a target change never flips `open` `false -> true`, so Shoelace's own
   * `sl-initial-focus` (which only fires on that transition) never runs for
   * it, and focus is left on whatever was focused before the palette closed
   * (typically nothing, since the palette's own input was just hidden).
   * Moves focus into the newly-opened preview's own close button — the one
   * control every preview state renders regardless of load status — so a
   * keyboard or screen-reader user lands inside the one dialog now actually
   * in control, the same guarantee the palette itself already gives.
   */
  private async _focusIntoFilePreview(): Promise<void> {
    await this.updateComplete;
    const preview = this.shadowRoot?.querySelector('scion-chat-file-preview');
    if (!(preview instanceof HTMLElement)) return;
    await (preview as unknown as { updateComplete: Promise<boolean> }).updateComplete;
    const dialog = preview.shadowRoot?.querySelector('sl-dialog');
    if (!(dialog instanceof HTMLElement)) return;
    await (dialog as unknown as { updateComplete: Promise<boolean> }).updateComplete;
    const closeButton = dialog.shadowRoot?.querySelector<HTMLElement>('[part~="close-button"]');
    focusElement(closeButton);
  }

  private _capturePaletteInvokerFocus(): void {
    const el = deepActiveElement();
    this._paletteInvoker = el instanceof HTMLElement ? el : null;
    this._paletteInvokerSelection =
      el instanceof HTMLTextAreaElement || el instanceof HTMLInputElement
        ? this._readInvokerSelection(el)
        : null;
  }

  /**
   * Some `<input>` types (`number`, `email`, ...) don't support a text
   * selection at all: per the current spec their `selectionStart`/
   * `selectionEnd`/`selectionDirection` getters just return `null`. Older
   * engines (pre-2016 spec) instead threw an `InvalidStateError` from these
   * getters. Either way there's nothing to restore, so treat both the same
   * rather than letting the throwing case crash capture.
   */
  private _readInvokerSelection(el: HTMLTextAreaElement | HTMLInputElement): {
    start: number | null;
    end: number | null;
    direction: 'forward' | 'backward' | 'none' | null;
  } | null {
    try {
      return { start: el.selectionStart, end: el.selectionEnd, direction: el.selectionDirection };
    } catch {
      return null;
    }
  }

  /**
   * `offsetParent` is null both for an actually-hidden element and for a
   * `position: fixed` one, so it can't tell those two cases apart — a
   * visible invoker pinned with `position: fixed` (e.g. inside a docked
   * toolbar) would be wrongly treated as hidden. `checkVisibility()` tests
   * true visibility (display, visibility, and content-visibility) without
   * that false negative, once both `visibilityProperty` and its older alias
   * `checkVisibilityCSS` are passed — without them the CSS `visibility`
   * property is not checked by default, so a `visibility: hidden` invoker
   * would count as visible. `opacity` is deliberately left unchecked: an
   * `opacity: 0` element is still focusable and should get focus back.
   * Where `checkVisibility` isn't implemented, an element with no client
   * rects has no layout box at all, which covers `display: none` and a
   * disconnected element the same way `offsetParent === null` did.
   */
  private _isInvokerVisible(el: HTMLElement): boolean {
    const checkVisibility = (
      el as unknown as { checkVisibility?: (opts?: Record<string, boolean>) => boolean }
    ).checkVisibility;
    if (typeof checkVisibility === 'function') {
      return checkVisibility.call(el, { visibilityProperty: true, checkVisibilityCSS: true });
    }
    return el.getClientRects().length > 0;
  }

  private _restorePaletteInvokerFocus(): void {
    const el = this._paletteInvoker;
    const selection = this._paletteInvokerSelection;
    this._paletteInvoker = null;
    this._paletteInvokerSelection = null;
    if (!el || !el.isConnected || !this._isInvokerVisible(el)) {
      this._focusPaletteFallback();
      return;
    }
    focusElement(el);
    if (selection && (el instanceof HTMLTextAreaElement || el instanceof HTMLInputElement)) {
      try {
        el.setSelectionRange(selection.start, selection.end, selection.direction ?? undefined);
      } catch {
        // Some input types (number, email, ...) throw on setSelectionRange
        // regardless of arguments — selection restore is best-effort; focus
        // already succeeded above.
      }
    }
  }

  /**
   * The invoker disappeared (e.g. its panel was swiped away) or no composer
   * ever mounted — fall back to the page's own conversation container,
   * which is always present and visible whenever v2 renders at all (unlike
   * a generic "first `[tabindex]` element", which could be an offscreen or
   * `display:none` control elsewhere in the shadow root).
   */
  private _focusPaletteFallback(): void {
    const fallback = this.shadowRoot?.querySelector<HTMLElement>('#palette-focus-fallback');
    if (!fallback) return;
    const checkVisibility = (fallback as unknown as { checkVisibility?: () => boolean })
      .checkVisibility;
    if (typeof checkVisibility === 'function' && !checkVisibility.call(fallback)) return;
    focusElement(fallback);
  }

  /**
   * Whether a palette selection should hand focus to the newly-selected
   * conversation's composer. False on touch: focusing the composer would
   * raise the on-screen keyboard immediately after the user just dismissed
   * the palette, which is not what tapping a result is for on a phone.
   * Shared by the ordinary selection-close path below and the queued-reopen
   * path that can supersede it (`_handlePaletteAfterHide`'s
   * `_palettePendingReopen` branch) — without sharing it, a reopen queued
   * during a touch selection's close animation would silently re-target the
   * invoker to the composer anyway, bypassing the touch rule the direct path
   * enforces.
   */
  private _selectionHandsFocusToComposer(): boolean {
    return !this.touchPrimary.isTouch;
  }

  /**
   * After a DM selection, `openDM` has already updated `v2Conversation` and
   * pushed the new URL without recreating the page. Wait for this page (and
   * the newly (re)rendered thread/composer beneath it) to settle, then focus
   * the new composer — never the old one.
   */
  private async _focusComposerAfterPaletteSelection(): Promise<void> {
    const slTextarea = await this._pollForNewComposerTextarea();
    if (slTextarea) {
      focusElement(slTextarea);
      return;
    }
    // The composer never became available (e.g. read-only) — fall back to a
    // focusable heading/container rather than leaving focus lost.
    this._focusPaletteFallback();
  }

  /**
   * When a reopen queued behind a superseded *selection* close is dequeued
   * (see `_handlePaletteAfterHide`), the reopened palette itself owns focus
   * right now — this does not focus the new composer, it only holds it as
   * the invoker a *later* close on the reopened palette should land on,
   * mirroring what `_focusComposerAfterPaletteSelection` would have focused
   * had the reopen not superseded it.
   *
   * `epoch` is the value of `_paletteOpenEpoch` captured by the caller right
   * after starting *this* open — the assignment below only applies if that
   * open is still the current one once the poll resolves, and the palette
   * is still open at all. Without this, the poll below (which can take up
   * to 2s on a slow thread mount) could still be in flight when the
   * reopened palette is closed and a later open captures a fresh invoker of
   * its own — this stale result would then silently overwrite that fresh
   * one out from under the next close.
   */
  private async _retargetPaletteInvokerToNewComposer(epoch: number): Promise<void> {
    const slTextarea = await this._pollForNewComposerTextarea();
    if (slTextarea && epoch === this._paletteOpenEpoch && this.v2PaletteOpen) {
      this._paletteInvoker = slTextarea;
      this._paletteInvokerSelection = null;
    }
  }

  /**
   * Poll briefly for the current conversation's composer textarea, shared by
   * {@link _focusComposerAfterPaletteSelection} and
   * {@link _retargetPaletteInvokerToNewComposer}. `scion-chat-thread`/
   * `scion-chat-composer` mount as a consequence of a just-committed
   * property update, but their own nested render passes are separate async
   * update cycles this page's `updateComplete` does not wait for — a single
   * rAF check can lose that race under load, so this polls for up to 2s
   * instead. Returns `null` if the composer never became available (e.g.
   * read-only).
   */
  private async _pollForNewComposerTextarea(): Promise<HTMLElement | null> {
    await this.updateComplete;
    const deadline = Date.now() + 2000;
    let slTextarea: Element | null;
    do {
      const thread = this.shadowRoot?.querySelector('scion-chat-thread');
      const composer = thread?.shadowRoot?.querySelector('scion-chat-composer');
      slTextarea = composer?.shadowRoot?.querySelector('sl-textarea') ?? null;
      if (slTextarea) break;
      await new Promise<void>((resolve) => requestAnimationFrame(() => resolve()));
    } while (Date.now() < deadline);
    return slTextarea instanceof HTMLElement ? slTextarea : null;
  }

  // =========================================================================
  // Render
  // =========================================================================

  override render() {
    return this.renderV2();
  }

  // ---- V2 Render ----

  private renderV2() {
    return html`
      ${this.v2SwitcherLoaded
        ? html`
            <scion-quick-palette
              id="quick-switcher-palette"
              label="Quick switcher"
              placeholder="Search threads, agents, people, documents…"
              .open=${this.v2PaletteOpen}
              .groups=${this.v2PaletteGroups}
              .typeahead=${this._paletteTypeahead}
              @palette-select=${this._handlePaletteSelect}
              @palette-retry=${this._handlePaletteRetry}
              @palette-query=${this._handlePaletteQuery}
              @palette-dismiss=${this._handlePaletteDismiss}
              @sl-after-hide=${this._onPaletteAfterHide}
            ></scion-quick-palette>
          `
        : nothing}
      <div class="add-participant-palette-mount"></div>
      <scion-chat-file-preview
        .target=${this._paletteFilePreviewTarget}
        @chat-file-preview-close=${() => this._closePaletteFilePreview()}
      ></scion-chat-file-preview>
      <div
        id="palette-focus-fallback"
        tabindex="-1"
        class="v2-panels"
        data-panel=${this.mobilePanel}
        @touchstart=${this.handleTouchStart}
        @touchmove=${this.handleTouchMove}
        @touchend=${this.handleTouchEnd}
        @touchcancel=${this.handleTouchCancel}
        @mention-click=${this.handleMentionClick}
        @scroll=${this._handleV2PanelsScroll}
      >
        <div class="v2-rail" ?inert=${this.isMobileLayout && this.mobilePanel !== 'left'}>
          ${this.renderV2Rail()} ${this.renderPaletteFooter()}
        </div>

        <div
          class="v2-content ${this.v2MembersExpanded ? '' : 'edge-right'}"
          ?inert=${this.isMobileLayout && this.mobilePanel !== 'center'}
          @focusin=${this.handleContentFocusIn}
          @focusout=${this.handleContentFocusOut}
        >
          ${this.v2Conversation
            ? this.renderV2Conversation()
            : html`
                <div class="empty-state">
                  <sl-icon name="chat-dots"></sl-icon>
                  <span class="title">Select a conversation</span>
                  <span class="subtitle desktop-only"
                    >Choose a thread from the left, or click a member to start a DM</span
                  >
                  <span class="subtitle mobile-only">Choose a thread to start chatting</span>
                </div>
              `}
        </div>

        <div
          class="v2-members ${this.v2MembersExpanded ? '' : 'collapsed'}"
          style="--members-w: ${this.membersWidth}px"
          ?inert=${this.isMobileLayout && this.mobilePanel !== 'right'}
        >
          <button
            class="v2-members-resizer"
            role="separator"
            aria-orientation="vertical"
            aria-label="Resize members panel"
            aria-valuenow=${this.membersWidth}
            aria-valuemin=${MEMBERS_WIDTH_MIN}
            aria-valuemax=${MEMBERS_WIDTH_MAX}
            @pointerdown=${this.startMembersResize}
            @keydown=${this.onMembersResizeKey}
          ></button>
          <scion-chat-members
            .humans=${this.v2HumanMembers}
            .humansTruncated=${this.v2HumansTruncated}
            .searching=${this.v2HumanSearchPending}
            .agents=${this.v2AgentMembers}
            .showOnlyParticipants=${this.v2ShowOnlyParticipants}
            .participantAgentIds=${this.v2ParticipantAgentIds}
            .interruptingAgentIds=${this.v2InterruptingAgentIds}
            .isGroupConversation=${Boolean(this.v2Conversation && !this.v2Conversation.isDM)}
            .canAddParticipant=${this.v2CanAddParticipant}
            .canRemoveParticipant=${this.v2CanRemoveParticipant}
            .typingUserIds=${this.v2TypingUserIds}
            .unreadFromIds=${this.v2UnreadFromIds}
            .dmInfoByPeerId=${this.v2DMInfoByPeerId}
            current-user-id="${this.pageData?.user?.id || ''}"
            dm-peer-id="${this.v2Conversation?.isDM ? this.v2Conversation.peerId : ''}"
            default-agent-slug="${this.resolveDefaultAgentSlug(
              this.v2Conversation?.defaultAgent || ''
            )}"
            @member-click=${this.handleMemberClick}
            @member-marked-unread=${this.handleMemberMarkedUnread}
            @member-interrupt=${this.handleMemberInterrupt}
            @member-add-participant-request=${this.handleMemberAddParticipantRequest}
            @member-remove-participant=${this.handleMemberRemoveParticipant}
            @member-search=${this._handleMemberSearch}
            @participants-filter-change=${this.handleParticipantsFilterChange}
          >
            ${this.renderMobileBackButton('center', 'header-prefix')}
          </scion-chat-members>
          ${this.isMobileLayout ? this.renderPaletteFooter() : nothing}
        </div>
      </div>
    `;
  }

  /** Look up the project slug for an agent (DM peer or thread default agent). */
  private getAgentProjectSlug(
    peerId: string,
    conv: V2ConversationState | null = this.v2Conversation
  ): string {
    const projectId = this.getAgentProjectId(peerId, conv);
    if (projectId) {
      const slug = this._projectIdToSlug.get(projectId);
      if (slug) return slug;
    }

    // For a DM, never fall back to the inherited conversation's project or a
    // single-project guess — show nothing until the peer's own project is known.
    if (conv?.isDM) {
      return '';
    }

    if (conv?.projectSlug) {
      return conv.projectSlug;
    }
    // Fallback: check if we have a single project
    if (this._projectIdToSlug.size === 1) {
      return Array.from(this._projectIdToSlug.values())[0];
    }
    return '';
  }

  /** Look up the project ID for an agent (DM peer or thread default agent). */
  private getAgentProjectId(
    peerId: string,
    conv: V2ConversationState | null = this.v2Conversation
  ): string {
    if (peerId) {
      const agent = this.v2AgentMembers.find((a) => a.id === peerId);
      if (agent?.projectId) return agent.projectId;
      const liveAgent = stateManager.getAgent(peerId);
      if (liveAgent?.projectId) return liveAgent.projectId;
      const hub = agentStore.peek(HUB_AGENTS_QUERY);
      const hubAgent = hub ? agentIndexOf(hub).get(peerId) : undefined;
      if (hubAgent?.projectId) return hubAgent.projectId;
      if (conv?.isDM && conv.peerKind === 'agent' && conv.peerId === peerId && conv.peerProjectId) {
        return conv.peerProjectId;
      }
    }
    // For a DM, `conv.projectId` is the inherited space/sidebar project (which
    // may belong to the previously open conversation), so never fall back to it
    // when the peer agent's own project has not resolved yet.
    if (conv && !conv.isDM) {
      return conv.projectId || '';
    }
    return '';
  }

  /**
   * Resolve a thread's `defaultAgent` (which holds either an agent ID or a
   * slug) to the agent's ID, so it can be used wherever DM code expects
   * `conv.peerId`. Empty string when the agent isn't a known space member.
   */
  private resolveDefaultAgentId(defaultAgent: string): string {
    return this.findDefaultAgentMember(defaultAgent)?.id || '';
  }

  /**
   * The space agent member a thread's `defaultAgent` names, matched by ID,
   * then slug, then display name (see default-agent.ts).
   */
  private findDefaultAgentMember(defaultAgent: string): ChatAgentMember | undefined {
    return findDefaultAgent(defaultAgent, this.v2AgentMembers, (a) => a.displayName);
  }

  /**
   * Resolve a thread's `defaultAgent` to the agent's slug, for the members
   * panel, which pins the default by slug. Falls back to the stored value
   * when the agent isn't a known space member or has no slug.
   */
  private resolveDefaultAgentSlug(defaultAgent: string): string {
    if (!defaultAgent) return '';
    return this.findDefaultAgentMember(defaultAgent)?.slug || defaultAgent;
  }

  /**
   * Resolve a thread's `defaultAgent` to a name to show. Falls back to the
   * stored value when the agent isn't a known space member.
   */
  private resolveDefaultAgentName(defaultAgent: string): string {
    if (!defaultAgent) return '';
    const agent = this.findDefaultAgentMember(defaultAgent);
    return agent?.displayName || agent?.slug || defaultAgent;
  }

  /**
   * Terminal + graph icon buttons for an agent, shared by the DM header and
   * the thread header (when the thread has a default agent). Graph link is
   * omitted when the agent's project can't be resolved.
   */
  private renderAgentToolbarButtons(
    agentId: string,
    conv: V2ConversationState | null = this.v2Conversation
  ): TemplateResult | typeof nothing {
    if (!agentId) return nothing;
    const projectId = this.getAgentProjectId(agentId, conv);
    return html`
      <sl-tooltip content="Open terminal">
        <sl-icon-button
          name="terminal"
          label="Open terminal"
          href=${terminalHref(agentId)}
          @click=${(e: MouseEvent) => {
            if (e.button !== 0 || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return;
            e.preventDefault();
            openTerminal(agentId);
          }}
        ></sl-icon-button>
      </sl-tooltip>
      ${projectId
        ? html`
            <sl-tooltip content="Open in graph">
              <sl-icon-button
                name="diagram-3"
                label="Open in graph"
                href=${agentGraphHref(projectId, agentId)}
                @click=${(e: MouseEvent) => {
                  if (e.button !== 0 || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return;
                  e.preventDefault();
                  navigateTo(agentGraphHref(projectId, agentId));
                }}
              ></sl-icon-button>
            </sl-tooltip>
          `
        : nothing}
    `;
  }

  /**
   * The quick switcher's open button, pinned below a column's list: the
   * spaces rail at every width, and the members column too on phones, where
   * each column fills the screen on its own. The column is a flex column
   * whose list alone scrolls, so the footer stays put however long the list
   * grows; it carries the bottom safe-area inset, which the lists above it
   * then drop (--chat-list-inset-bottom). The shortcut hint, the title and
   * aria-keyshortcuts are left out on touch-primary devices, where there is
   * no keyboard to press the shortcut; the hint is also hidden by CSS there
   * so it follows the media query without waiting for a render.
   */
  private renderPaletteFooter(): TemplateResult {
    const isTouch = this.touchPrimary.isTouch;
    const isMac = isMacPlatform();
    const shortcutLabel = isMac ? '⌘K' : 'Ctrl+K';
    const keyShortcuts = isMac ? 'Meta+K' : 'Control+K';
    const hidden = this.isMobileLayout && this.v2PaletteOpen;
    return html`
      <div class=${hidden ? 'palette-footer palette-footer--hidden' : 'palette-footer'}>
        <button
          type="button"
          class="palette-footer-btn"
          aria-label="Open quick switcher"
          aria-haspopup="dialog"
          aria-keyshortcuts=${isTouch ? nothing : keyShortcuts}
          title=${isTouch ? nothing : `Quick switcher (${shortcutLabel})`}
          @pointerdown=${this._handlePaletteFooterPointerDown}
          @pointercancel=${this._handlePaletteFooterPointerCancel}
          @click=${this._handlePaletteFooterClick}
        >
          <sl-icon name="compass" aria-hidden="true"></sl-icon>
          <span class="palette-footer-label">Quick switcher</span>
          <kbd class="palette-footer-shortcut" aria-hidden="true">${shortcutLabel}</kbd>
        </button>
      </div>
    `;
  }

  /**
   * iOS and macOS Safari do not focus a `<button>` on click, so without
   * this the deep active element `_openPalette` captures as "what to
   * restore focus to" would be whatever was focused before the tap, which
   * could be the composer, popping the on-screen keyboard back open the
   * instant the palette closes. Focusing the button first makes capture
   * see this button. The request then goes through the open-request event
   * and its guards (`_handlePaletteOpenRequest`).
   */
  private _handlePaletteFooterClick(e: Event): void {
    const btn = e.currentTarget as HTMLElement;
    // A click is a PointerEvent in current engines, but WebKit/iOS Safari
    // dispatches the compatibility click after a touch tap with
    // pointerType === 'mouse' (and detail === 1), while older engines use a
    // MouseEvent with no pointerType. Treat the click as a tap if either the
    // click itself reports touch/pen, or it is a pointer click (detail > 0)
    // paired with a touch/pen pointerdown on this button. A subsequent mouse
    // click overwrites _paletteFooterPointerType on its own pointerdown, and
    // a keyboard click has detail === 0.
    const clickType = (e as Partial<PointerEvent>).pointerType;
    const byTouch =
      isTapPointer(clickType) ||
      ((e as MouseEvent).detail > 0 && isTapPointer(this._paletteFooterPointerType));
    this._paletteFooterPointerType = '';
    btn.focus({ preventScroll: true });
    this._paletteOpenByTouch = byTouch;
    try {
      btn.dispatchEvent(
        new CustomEvent(CHAT_PALETTE_OPEN_REQUEST_EVENT, { bubbles: true, composed: true })
      );
    } finally {
      this._paletteOpenByTouch = false;
    }
  }

  private _handlePaletteFooterPointerDown(e: PointerEvent): void {
    this._paletteFooterPointerType = e.pointerType;
  }

  /** A cancelled press (the page scrolled, the finger slid away) never clicks. */
  private _handlePaletteFooterPointerCancel(): void {
    this._paletteFooterPointerType = '';
  }

  /** Project ID the space rail should treat as selected/expanded. */
  private selectedRailProjectId(): string {
    if (this.v2Conversation && !this.v2Conversation.isDM) {
      return this.v2Conversation.projectId;
    }
    return this.v2ExpandedSpaceId;
  }

  /** The left rail: the space rail once loaded, else a spinner or a load error. */
  private renderV2Rail(): TemplateResult {
    if (this.v2SpaceRailLoaded) {
      return html`
        <scion-chat-space-rail
          selectedKey=${this.v2Conversation?.conversationKey || ''}
          selectedProjectId=${this.selectedRailProjectId()}
          currentUserId=${this.pageData?.user?.id || ''}
          .dms=${this.v2DMList}
          .centerFilter=${this.v2Conversation ? this.centerMessageFilter : ''}
          @thread-select=${this.handleThreadSelect}
          @dm-select=${this.handleRailDMSelect}
          @reset-view=${this.handleResetView}
          @rail-filter-change=${this.handleRailFilterChange}
          @conversation-deleting=${this.handleRailConversationDeleting}
          @conversation-delete-settled=${this.handleRailConversationDeleteSettled}
          @conversation-deleted=${this.handleRailConversationDeleted}
          @conversation-archived=${this.handleRailConversationArchived}
          @conversation-unarchived=${this.handleRailConversationUnarchived}
          @conversation-read-state-changed=${this.handleRailDMReadStateChanged}
          @bulk-cleanup-deleting=${this.handleBulkCleanupDeleting}
          @bulk-cleanup-delete-settled=${this.handleBulkCleanupDeleteSettled}
          @bulk-cleanup-completed=${this.handleBulkCleanupCompleted}
        ></scion-chat-space-rail>
      `;
    }
    if (this.v2SpaceRailLoadFailed) {
      return html`<div class="loading-rail" role="alert">
        Chat failed to load. Reload the page to try again.
      </div>`;
    }
    return html`<div class="loading-rail"><sl-spinner></sl-spinner></div>`;
  }

  /**
   * Back chevron shown only on mobile, where the neighbouring panels are
   * off-screen and otherwise reachable only by an undiscoverable swipe.
   * The conversation header steps back to the rail; the members header
   * steps back to the conversation.
   */
  private renderMobileBackButton(target: 'left' | 'center' = 'left', slot?: string) {
    return html`
      <sl-icon-button
        slot=${slot ?? nothing}
        class="mobile-back"
        name="chevron-left"
        label="Back"
        @click=${() => {
          this.dismissKeyboard();
          this.goToPanel(target);
        }}
      ></sl-icon-button>
    `;
  }

  /**
   * Members control for the conversation header. On desktop it collapses the
   * members tray; on mobile the tray is a swipe panel, so the button slides
   * the track to it instead.
   */
  private renderMembersButtons() {
    return html`
      <sl-tooltip class="desktop-members" content="Show/Hide members">
        <sl-icon-button
          name="people"
          label="Show/Hide members"
          @click=${() => {
            this.v2MembersExpanded = !this.v2MembersExpanded;
          }}
        ></sl-icon-button>
      </sl-tooltip>
      <sl-icon-button
        class="mobile-members"
        name="people"
        label="Members"
        @click=${() => {
          this.dismissKeyboard();
          this.goToPanel('right');
        }}
      ></sl-icon-button>
    `;
  }

  /**
   * Flip the open DM's muted state. Applied locally first and rolled back if
   * the server refuses, so the menu item never claims a state the server does
   * not have.
   */
  private async toggleDMMute(): Promise<void> {
    const conv = this.v2Conversation;
    if (!conv) return;
    const previous = conv.muted === true;
    const next = !previous;
    this.v2Conversation = { ...conv, muted: next };
    try {
      const res = await apiFetch(
        `/api/v1/chat/conversations/${encodeURIComponent(conv.conversationKey)}/mute`,
        {
          method: 'PUT',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ muted: next }),
        }
      );
      if (!res.ok) throw new Error('mute failed');
      // Muting changes what counts as unread and what may pop up.
      chatNotifications.invalidateConversationInfo();
      this._noteDMListChange();
      chatUnread.scheduleRefresh();
      const data = (await res.json().catch(() => ({}))) as { muted?: boolean };
      if (typeof data.muted === 'boolean' && data.muted !== next) {
        // The user may have switched conversations while the request was in
        // flight; only reconcile if this DM is still the one on screen.
        if (this.v2Conversation?.conversationKey === conv.conversationKey) {
          this.v2Conversation = { ...this.v2Conversation, muted: data.muted };
        }
      }
    } catch {
      if (this.v2Conversation?.conversationKey === conv.conversationKey) {
        this.v2Conversation = { ...this.v2Conversation, muted: previous };
      }
    }
  }

  /**
   * Resolve the conversation hero portrait for an agent DM peer or a group's
   * visible default agent. Returns null for human DMs, groups without a
   * default agent, or when the target agent is deleted, invisible, or has no
   * renderable avatar.
   */
  private resolveConversationHero(
    conv: V2ConversationState
  ): { avatar: AgentAvatarAssignment; seed: string; state: AvatarRailState } | null {
    if (conv.isDM) {
      if (conv.peerKind !== 'agent') return null;
      const peerId = conv.peerId || '';
      if (peerId && stateManager.getDeletedAgentIds?.().has(peerId)) return null;
      const member = peerId ? this.v2AgentMembers.find((a) => a.id === peerId) : undefined;
      const liveAgent = peerId ? stateManager.getAgent?.(peerId) : undefined;
      const raw = member?.avatar ?? liveAgent?.avatar ?? conv.peerAvatar;
      const resolved = resolveRenderableAvatar(raw);
      const stateTarget = member ?? liveAgent;
      const animated = this.conversationHeaderAvatarAnimated;
      const isActivityBurst = animated && !!peerId && this._headerBurstAgents.has(peerId);
      return resolved
        ? {
            avatar: resolved,
            seed: peerId || conv.peerName,
            state: resolveAgentAvatarState(stateTarget, {
              animated,
              isActivityBurst,
            }),
          }
        : null;
    }
    if (!conv.defaultAgent) return null;
    const member = this.findDefaultAgentMember(conv.defaultAgent);
    if (!member || stateManager.getDeletedAgentIds?.().has(member.id)) return null;
    const resolved = resolveRenderableAvatar(member.avatar);
    const animated = this.conversationHeaderAvatarAnimated;
    const isActivityBurst = animated && this._headerBurstAgents.has(member.id);
    return resolved
      ? {
          avatar: resolved,
          seed: member.id,
          state: resolveAgentAvatarState(member, {
            animated,
            isActivityBurst,
          }),
        }
      : null;
  }

  /**
   * Render the left-aligned agent activity status badge adjacent to the agent
   * avatar on row 1 for agent DMs (between avatar and agent name) and group
   * conversations with a default agent (immediately right of the avatar).
   * Shows icon plus state text on desktop/wide headers and collapses to an
   * icon-only pill in compact/narrow headers. Full state text (including
   * retained suspended activity/reason) is preserved via tooltip and
   * accessible name in both modes. Omitted for user DMs and group
   * conversations without a default agent.
   */
  private renderHeaderAgentStatusBadge(
    conv: V2ConversationState,
    compact = false
  ): TemplateResult | typeof nothing {
    let agent: ChatAgentMember | undefined;

    if (conv.isDM && conv.peerKind === 'agent') {
      const agentId = conv.peerId || '';
      agent = agentId ? this.v2AgentMembers.find((a) => a.id === agentId) : undefined;
      const projectSlug = agentId ? this.getAgentProjectSlug(agentId, conv) : '';
      if (!conv.peerName && !projectSlug) return nothing;
    } else if (!conv.isDM && conv.defaultAgent) {
      agent = this.findDefaultAgentMember(conv.defaultAgent);
    } else {
      return nothing;
    }

    const badgeStatus = agentMemberBadgeStatus(agent);
    if (!badgeStatus) return nothing;

    const lowerActivity = (agent?.activity || '').toLowerCase();
    const suspendedLabel = agent
      ? suspendedStatusLabel({
          phase: agent.phase,
          activity: lowerActivity || undefined,
          suspendReason: agent.suspendReason,
        })
      : undefined;
    const tooltip = agent
      ? agentStatusTooltip(
          {
            name: agent.displayName || agent.slug || '',
            phase: agent.phase as Agent['phase'],
            ...(lowerActivity ? { activity: lowerActivity as NonNullable<Agent['activity']> } : {}),
            ...(agent.suspendReason ? { suspendReason: agent.suspendReason } : {}),
            ...(agent.detailMessage ? { message: agent.detailMessage } : {}),
            ...(conv.projectSlug ? { projectSlug: conv.projectSlug } : {}),
          },
          badgeStatus
        )
      : undefined;

    return html`<scion-chat-header-status-badge
      class="conv-agent-status"
      status=${badgeStatus}
      label=${suspendedLabel ?? ''}
      tooltip=${tooltip ?? ''}
      ?icon-only=${compact}
    ></scion-chat-header-status-badge>`;
  }

  /**
   * Render the agent context cluster immediately left of the terminal icon
   * (project/agent breadcrumb links; wraps onto row 2 in compact headers).
   * Shared by agent DMs and group conversations with a default agent; omitted
   * for user DMs and group conversations without a default agent.
   */
  private renderHeaderAgentContext(conv: V2ConversationState): TemplateResult | typeof nothing {
    let agentId: string;
    let agentName: string;
    let projectId: string;
    let projectSlug: string;

    if (conv.isDM && conv.peerKind === 'agent') {
      agentId = conv.peerId || '';
      agentName = conv.peerName;
      projectId = this.getAgentProjectId(agentId, conv);
      projectSlug = agentId ? this.getAgentProjectSlug(agentId, conv) : '';
      if (!agentName && !projectSlug) return nothing;
    } else if (!conv.isDM && conv.defaultAgent) {
      const agent = this.findDefaultAgentMember(conv.defaultAgent);
      agentId = agent?.id || '';
      agentName = this.resolveDefaultAgentName(conv.defaultAgent);
      projectId = this.getAgentProjectId(agentId, conv);
      projectSlug = this.getAgentProjectSlug(agentId, conv);
    } else {
      return nothing;
    }

    const projectHref = projectId ? `/projects/${encodeURIComponent(projectId)}` : '';
    const agentHref = agentId ? `/agents/${encodeURIComponent(agentId)}` : '';

    return html`
      <div class="conv-agent-context">
        <nav class="conv-agent-breadcrumb" aria-label="Breadcrumb">
          ${projectSlug
            ? projectHref
              ? html`<a class="conv-crumb" href=${projectHref} title=${projectSlug}>
                  <sl-icon name="folder" aria-hidden="true"></sl-icon>
                  <span class="conv-text">${projectSlug}</span>
                </a>`
              : html`<span class="conv-crumb" title=${projectSlug}>
                  <sl-icon name="folder" aria-hidden="true"></sl-icon>
                  <span class="conv-text">${projectSlug}</span>
                </span>`
            : nothing}
          ${projectSlug && agentName
            ? html`<span class="conv-crumb-sep" aria-hidden="true">/</span>`
            : nothing}
          ${agentName
            ? agentHref
              ? html`<a class="conv-agent-crumb" href=${agentHref} title=${agentName}>
                  <sl-icon name="robot" aria-hidden="true"></sl-icon>
                  <span class="conv-text">${agentName}</span>
                </a>`
              : html`<span class="conv-agent-crumb" title=${agentName}>
                  <sl-icon name="robot" aria-hidden="true"></sl-icon>
                  <span class="conv-text">${agentName}</span>
                </span>`
            : nothing}
        </nav>
      </div>
    `;
  }

  private renderV2Conversation() {
    if (!this.v2Conversation) return nothing;
    const conv = this.v2Conversation;
    const compact = this.isHeaderCompact(conv);
    const heroSize = compact ? 44 : 56;
    const groupHeroSize = compact ? 42 : 36;
    const hero = this.resolveConversationHero(conv);
    // Keep the DM hero avatar to the left of the agent slug in `.conv-title`
    // at both desktop (56 px) and compact/mobile (44 px) widths, and keep
    // `.conv-agent-crumb` icon-only so the wrapped context row does not
    // duplicate the avatar. For group conversations with a dedicated agent,
    // render the portrait immediately to the right of `# conversation-name`
    // (36 px desktop, 42 px compact/mobile) with the breadcrumb icon-only,
    // followed by the left-aligned agent activity status badge.
    const dmTitleHero = conv.isDM ? hero : null;
    const groupTitleHero = !conv.isDM ? hero : null;

    // The header renders for every open conversation, not only once the name
    // has resolved: on a deep link or reload the name arrives from the topic
    // endpoint a moment later, and until then the back / search / members
    // controls are the only way out of the conversation on mobile.
    return html`
      <div class="v2-thread-header ${compact ? 'compact' : ''}">
        ${this.renderMobileBackButton()}
        ${conv.isDM
          ? html`<div class="conv-title">
              <span class="conv-name" title=${conv.peerName}>
                ${conv.peerKind === 'user'
                  ? html`<sl-icon
                      name="person"
                      style="font-size: var(--chat-fs-lg); color: var(--scion-text-muted)"
                    ></sl-icon>`
                  : dmTitleHero
                    ? html`<scion-agent-avatar
                        class="conv-hero-avatar"
                        family=${dmTitleHero.avatar.family}
                        version=${dmTitleHero.avatar.version ?? ''}
                        body=${dmTitleHero.avatar.body}
                        finish=${dmTitleHero.avatar.finish}
                        .manifest=${dmTitleHero.avatar.manifest ?? null}
                        placement="conversation"
                        size=${heroSize}
                        state=${dmTitleHero.state}
                        ?animated=${this.conversationHeaderAvatarAnimated}
                        phase-seed=${dmTitleHero.seed}
                      ></scion-agent-avatar>`
                    : nothing}
                ${this.renderHeaderAgentStatusBadge(conv, compact)}
                <span class="conv-text">${conv.peerName}</span>
              </span>
            </div>`
          : html`
              ${conv.threadName
                ? html`<div class="conv-title">
                    <span class="conv-name" title=${'#' + conv.threadName}>
                      <span class="hash">#</span>
                      <span class="conv-text">${conv.threadName}</span>
                    </span>
                    ${groupTitleHero
                      ? html`<scion-agent-avatar
                          class="conv-hero-avatar"
                          family=${groupTitleHero.avatar.family}
                          version=${groupTitleHero.avatar.version ?? ''}
                          body=${groupTitleHero.avatar.body}
                          finish=${groupTitleHero.avatar.finish}
                          .manifest=${groupTitleHero.avatar.manifest ?? null}
                          placement="conversation"
                          size=${groupHeroSize}
                          state=${groupTitleHero.state}
                          ?animated=${this.conversationHeaderAvatarAnimated}
                          phase-seed=${groupTitleHero.seed}
                        ></scion-agent-avatar>`
                      : nothing}
                    ${this.renderHeaderAgentStatusBadge(conv, compact)}
                  </div>`
                : nothing}
            `}
        ${this.renderHeaderAgentContext(conv)}
        <div class="header-actions">
          <span class="header-secondary">
            ${conv.isDM && conv.peerKind === 'agent' && conv.peerId
              ? this.renderAgentToolbarButtons(conv.peerId, conv)
              : nothing}
            ${!conv.isDM && conv.defaultAgent
              ? this.renderAgentToolbarButtons(this.resolveDefaultAgentId(conv.defaultAgent), conv)
              : nothing}
          </span>
          ${this.headerShowsOpenDecisions(conv)
            ? html`<scion-chat-open-decisions
                conversationKey=${conv.conversationKey}
                projectSlug=${conv.projectSlug || conv.projectId}
                @open-decision-open=${this.handleOpenDecisionOpen}
              ></scion-chat-open-decisions>`
            : nothing}
          ${this.headerShowsStars(conv)
            ? html`<scion-chat-starred-list
                conversationKey=${conv.conversationKey}
                @starred-message-open=${this.handleStarredMessageOpen}
              ></scion-chat-starred-list>`
            : nothing}
          ${compact
            ? nothing
            : html`<sl-tooltip content="Search messages">
                <sl-icon-button
                  name="search"
                  label="Search messages"
                  @click=${() => void this.openSearch()}
                ></sl-icon-button>
              </sl-tooltip>`}
          ${this.renderHeaderMore(conv)} ${this.renderMembersButtons()}
        </div>
      </div>
      ${this.v2SearchActive && this.v2SearchLoaded
        ? html`
            <scion-chat-search
              projectId=${conv.projectId}
              conversationKey=${conv.conversationKey}
              conversationName=${conv.isDM
                ? conv.peerName
                : conv.threadName
                  ? '#' + conv.threadName
                  : ''}
              @search-close=${this.handleSearchClose}
              @search-navigate=${this.handleSearchNavigate}
            ></scion-chat-search>
          `
        : html`
            <scion-chat-thread
              conversationKey=${conv.conversationKey}
              projectId=${conv.projectId}
              projectName=${conv.projectSlug || ''}
              threadName=${conv.threadName}
              .defaultAgent=${conv.defaultAgent}
              ?isDM=${conv.isDM}
              peerName=${conv.peerName}
              currentUserId=${this.pageData?.user?.id || ''}
              ?canSend=${true}
              .members=${this.v2Members}
              .agentMembers=${this.v2AgentMembers}
              .agents=${this.getAgentsFromMembers()}
              .mentionAgents=${this.getMentionAgents()}
              .mentionMembers=${this.getMentionMembers()}
              .restoreScrollAnchor=${this.scrollRestoreFor(conv.conversationKey)}
              .messageFilter=${this.centerMessageFilter}
              ?archived=${Boolean(conv.archivedAt)}
              ?unarchiving=${this.unarchivingConversation}
              @unarchive-conversation=${this.handleBannerUnarchive}
              @chat-message-sent=${this.handleThreadMessageSent}
              @chat-message-filter-change=${this.handleMessageFilterChange}
              @chat-star-open=${this.handleStarOpen}
              @scroll-restore-consumed=${this.handleScrollRestoreConsumed}
              @default-agent-changed=${this.handleDefaultAgentChanged}
              @peer-agent-resolved=${this.handlePeerAgentResolved}
            ></scion-chat-thread>
          `}
      ${this.renderPromoteDialog()}
      <scion-action-sheet
        .items=${this.headerSheetOpen ? this.headerMoreActions(conv) : []}
        heading="More actions"
        .open=${this.headerSheetOpen}
        @action-sheet-select=${(e: CustomEvent<ActionSheetSelectDetail>): void =>
          this.runHeaderMoreAction(e.detail.id)}
        @action-sheet-close=${(): void => {
          this.headerSheetOpen = false;
        }}
      ></scion-action-sheet>
    `;
  }

  /**
   * Whether the header shows the open-decisions button: `web.decisions` is on
   * and the conversation can hold decisions (topics and agent DMs; never
   * user-to-user DMs). Always visible when shown, just before the star.
   */
  private headerShowsOpenDecisions(conv: V2ConversationState): boolean {
    if (!decisionsEnabled() || !conv.conversationKey) return false;
    return !conv.isDM || conv.peerKind === 'agent';
  }

  /**
   * Whether the header shows the starred-messages button: the conversation
   * supports stars (threads and both DM kinds). It sits in the
   * always-visible action area, not the secondary span.
   */
  private headerShowsStars(conv: V2ConversationState): boolean {
    return conversationSupportsStars(conv.conversationKey);
  }

  /**
   * Jumps to `messageId` in the currently open conversation, exiting search
   * and the starred-only filter if active. Shared by the starred-messages list
   * and the open-decisions list.
   */
  private async jumpToMessage(messageId: string): Promise<void> {
    this.v2SearchActive = false;
    await this.updateComplete;
    const thread = this.threadElement();
    if (this.centerMessageFilter) thread?.openInFullContext(messageId);
    else void thread?.scrollToMessageById(messageId, true, true);
  }

  /** An open-decisions header entry was chosen: jump to its prompt message. */
  private handleOpenDecisionOpen = (e: CustomEvent<OpenDecisionOpenDetail>): void => {
    const messageId = e.detail?.messageId;
    if (!messageId) return;
    ++this.starJumpSeq;
    void this.jumpToMessage(messageId);
  };

  /** Bumped by every header star jump; a newer jump supersedes older ones. */
  private starJumpSeq = 0;

  /**
   * A header star entry was chosen: resolve the star's current target
   * first, then jump with the existing around-message navigation. A star
   * that is no longer available leaves the current conversation as it is.
   */
  private handleStarredMessageOpen = (e: CustomEvent<StarredMessageOpenDetail>): void => {
    const messageId = e.detail?.messageId;
    if (!messageId) return;
    void this.openStarredMessage(messageId, this.v2Conversation?.conversationKey ?? '');
  };

  /**
   * Open a starred message chosen while `originKey` was open. Newer
   * navigation wins: if the user opened another conversation, or chose
   * another entry, while the detail request ran, nothing happens. A Retry
   * from the error toast keeps the original conversation, so it does
   * nothing either once the user has moved on.
   */
  private async openStarredMessage(messageId: string, originKey: string): Promise<void> {
    const seq = ++this.starJumpSeq;
    // A jump inside the open thread (search, reply preview) made while the
    // detail request runs is newer navigation too.
    const threadJumps = (): number => this.threadElement()?.jumpSequence ?? 0;
    const threadJump = threadJumps();
    const superseded = (): boolean =>
      seq !== this.starJumpSeq ||
      (this.v2Conversation?.conversationKey ?? '') !== originKey ||
      threadJumps() !== threadJump;
    let item;
    try {
      item = await fetchStarDetail(messageId);
    } catch {
      if (superseded()) return;
      this.refocusStarredTrigger();
      showToast('Could not open the starred message', 'danger', {
        action: {
          label: 'Retry',
          run: (): void => {
            if ((this.v2Conversation?.conversationKey ?? '') !== originKey) return;
            void this.openStarredMessage(messageId, originKey);
          },
        },
      });
      return;
    }
    if (superseded()) return;
    if (!item) {
      this.refocusStarredTrigger();
      showToast('This starred message is no longer available', 'warning');
      return;
    }
    this.v2SearchActive = false;
    if (item.conversationKey === this.v2Conversation?.conversationKey) {
      await this.jumpToMessage(item.messageId);
      return;
    }
    navigateTo(item.permalink);
  }

  /**
   * A header entry could not be opened: the list closed before the jump,
   * so give focus back to its star button, unless focus already moved on.
   */
  private refocusStarredTrigger(): void {
    const focused = deepActiveElement();
    if (focused && focused !== document.body) return;
    this.shadowRoot?.querySelector('scion-chat-starred-list')?.focusTrigger();
  }

  /**
   * The center message filter the current URL asks for, if it may apply:
   * only on a conversation route.
   */
  private urlMessageFilter(): ChatMessageFilter {
    const requested = messageFilterFromSearch(window.location.search);
    if (!requested) return '';
    const path = stripBasePath(window.location.pathname);
    return isChatConversationPath(path) ? requested : '';
  }

  /**
   * Take the center message filter from the URL. A filter on a route that
   * is not one conversation is dropped from the URL in place, so it is
   * never carried on to another route.
   */
  private syncMessageFilterFromUrl(): void {
    const filter = this.urlMessageFilter();
    if (this.centerMessageFilter !== filter) this.centerMessageFilter = filter;
    if (filter || !messageFilterFromSearch(window.location.search)) return;
    const path = stripBasePath(window.location.pathname);
    const search = searchWithMessageFilter(window.location.search, '');
    window.history.replaceState(
      window.history.state,
      '',
      browserPath(path) + search + window.location.hash
    );
    void replaceRoute(path);
  }

  /**
   * The thread asks to show the conversation under another filter (a jump
   * to a message, Show all, Reply or Edit from the starred-only center).
   * The change is a new history entry, so Back returns to the filtered
   * view; a jump also names the message in the fragment, like a permalink.
   */
  private handleMessageFilterChange = (e: Event): void => {
    const detail = (e as CustomEvent<MessageFilterChangeDetail>).detail;
    const path = stripBasePath(window.location.pathname);
    if (!detail || !isChatConversationPath(path)) return;
    const filter = detail.filter === 'starred' ? 'starred' : '';
    const search = searchWithMessageFilter(window.location.search, filter);
    const hash = detail.messageId ? `#msg-${encodeURIComponent(detail.messageId)}` : '';
    ++this._userNavSeq;
    this.pushChatPath(`${path}${search}${hash}`);
    this.centerMessageFilter = filter;
  };

  /** A starred message from the filtered center now lives elsewhere: open it there. */
  private handleStarOpen = (e: Event): void => {
    const item = (e as CustomEvent<StarOpenDetail>).detail?.item;
    if (item?.permalink) navigateTo(item.permalink);
  };

  /** The open conversation's thread element, if rendered. */
  private threadElement(): import('../shared/chat/chat-thread.js').ScionChatThread | null {
    return this.shadowRoot?.querySelector('scion-chat-thread') ?? null;
  }

  /** Whether the conversation header folds its secondary actions into the More menu. */
  private isHeaderCompact(conv: V2ConversationState): boolean {
    return isCompactHeaderWidth(
      this.headerWidth,
      this.fullHeaderActionCount(conv),
      this.isMobileLayout,
      this.headerExtraWidthPx(conv)
    );
  }

  /**
   * Extra single-row width consumed by agent context (status badge +
   * breadcrumb) and the desktop DM hero avatar before `.conv-title` text
   * starts shrinking. Folding into compact mode when this width would crowd
   * the title keeps agent names untruncated on landscape phones and tablets.
   */
  private headerExtraWidthPx(conv: V2ConversationState): number {
    let extra = 0;
    const hasAgentContext =
      (conv.isDM && conv.peerKind === 'agent') || (!conv.isDM && Boolean(conv.defaultAgent));
    if (hasAgentContext) extra += HEADER_AGENT_CONTEXT_MIN_PX;
    if (conv.isDM && this.resolveConversationHero(conv)) extra += HEADER_DM_HERO_PX;
    return extra;
  }

  /**
   * How many buttons the header's full row holds for `conv`, the mobile
   * back button included: mirrors renderV2Conversation.
   */
  private fullHeaderActionCount(conv: V2ConversationState): number {
    const agentId =
      conv.isDM && conv.peerKind === 'agent'
        ? conv.peerId
        : !conv.isDM && conv.defaultAgent
          ? this.resolveDefaultAgentId(conv.defaultAgent)
          : '';
    let count = 3; // search, more, members
    if (this.headerShowsOpenDecisions(conv)) count += 1; // open decisions
    if (this.headerShowsStars(conv)) count += 1; // starred messages
    if (agentId) count += this.getAgentProjectId(agentId, conv) ? 2 : 1; // terminal, graph
    if (this.isMobileLayout) count += 1; // back
    return count;
  }

  /** Track the width of the conversation header, which mounts and unmounts. */
  private observeConversationHeader(): void {
    const header = this.renderRoot.querySelector('.v2-thread-header');
    if (header === this._observedHeader) return;
    if (typeof ResizeObserver === 'undefined') return;
    this._headerResizeObserver ??= new ResizeObserver((entries) => {
      const entry = entries[entries.length - 1];
      if (entry) this.headerWidth = Math.round(entry.contentRect.width);
    });
    if (this._observedHeader) this._headerResizeObserver.unobserve(this._observedHeader);
    this._observedHeader = header;
    if (header) this._headerResizeObserver.observe(header);
  }

  /**
   * The actions hosted in the always-visible More menu. At narrow widths
   * (compact header), search, terminal, and graph fold here too (Search first).
   */
  private headerMoreActions(conv: V2ConversationState): HeaderMoreAction[] {
    const actions: HeaderMoreAction[] = [];
    const compact = this.isHeaderCompact(conv);
    if (compact) {
      actions.push({
        id: 'search',
        label: 'Search messages',
        icon: 'search',
        run: () => void this.openSearch(),
      });
    }
    const agentId =
      conv.isDM && conv.peerKind === 'agent'
        ? conv.peerId
        : !conv.isDM && conv.defaultAgent
          ? this.resolveDefaultAgentId(conv.defaultAgent)
          : '';
    if (agentId && compact) {
      actions.push({
        id: 'terminal',
        label: 'Open terminal',
        icon: 'terminal',
        run: () => openTerminal(agentId),
        href: terminalHref(agentId),
      });
      const agentProjectId = this.getAgentProjectId(agentId, conv);
      if (agentProjectId) {
        actions.push({
          id: 'graph',
          label: 'Open in graph',
          icon: 'diagram-3',
          run: () => navigateTo(agentGraphHref(agentProjectId, agentId)),
          href: agentGraphHref(agentProjectId, agentId),
        });
      }
    }
    if (agentId && mcpClientAuthEnabled()) {
      const href = mcpAuthHref(agentId, {
        returnTo: stripBasePath(window.location.pathname),
        conversationKey: this.v2Conversation?.conversationKey ?? null,
      });
      actions.push({
        id: 'mcp-auth',
        label: 'MCP Authorization',
        icon: 'shield-lock',
        run: () => navigateTo(href),
        href,
      });
    }
    const activeDensity = this.checkedDensity();
    for (const opt of CHAT_DENSITY_OPTIONS) {
      const checked = activeDensity === opt.value;
      actions.push({
        id: `density-${opt.value}`,
        label: `Density: ${opt.label}`,
        icon: checked ? 'check-lg' : opt.icon,
        checked,
        run: () => this.setDensity(opt.value),
      });
    }
    if (conv.isDM && conv.peerKind === 'agent') {
      actions.push({
        id: 'promote',
        label: 'Promote to thread',
        icon: 'box-arrow-up-right',
        run: () => void this.openPromoteDialog(),
      });
    }
    if (conv.isDM) {
      const muted = conv.muted === true;
      actions.push({
        id: 'mute',
        label: muted ? 'Unmute conversation' : 'Mute conversation',
        icon: muted ? 'bell-slash' : 'bell',
        run: () => void this.toggleDMMute(),
      });
    }
    if (conv.projectId) {
      actions.push({
        id: 'chime',
        label: this.projectChimeOn ? 'Chime on' : 'Chime off',
        icon: this.projectChimeOn ? 'volume-up' : 'volume-mute',
        run: () => this.toggleProjectChime(),
      });
    }
    actions.push(
      {
        id: 'export-md',
        label: 'Download as Markdown',
        icon: 'filetype-md',
        run: () => this.exportMarkdown(),
      },
      {
        id: 'export-print',
        label: 'Print / Save as PDF',
        icon: 'printer',
        run: () => this.exportPrint(),
      },
      {
        id: 'export-clipboard',
        label: 'Copy to clipboard',
        icon: 'clipboard',
        run: () => void this.exportClipboard(),
      }
    );
    return actions;
  }

  private runHeaderMoreAction(id: string): void {
    const conv = this.v2Conversation;
    this.headerSheetOpen = false;
    if (!conv) return;
    this.headerMoreActions(conv)
      .find((a) => a.id === id)
      ?.run();
  }

  /**
   * A modified or middle click on a More menu item that navigates opens its
   * page in a new tab, as it would on the full row's link buttons, instead
   * of running the action here. An Alt-click is left to the browser, as the
   * row leaves it, so it doesn't run the action here either.
   */
  private openHeaderMoreInNewTab(e: MouseEvent, href: string | undefined): void {
    if (!href) return;
    if (e.type === 'click' && e.button === 0 && e.altKey) {
      // Keep the menu from selecting the item, which would navigate here.
      e.stopPropagation();
      return;
    }
    const newTab =
      e.type === 'auxclick'
        ? e.button === 1
        : e.button === 0 && (e.metaKey || e.ctrlKey || e.shiftKey);
    if (!newTab) return;
    e.preventDefault();
    // Keep the menu from selecting the item, which would also navigate here.
    e.stopPropagation();
    openInNewTab(href);
    const dropdown = (e.currentTarget as HTMLElement).closest('sl-dropdown');
    void (dropdown as (HTMLElement & { hide?: () => Promise<void> }) | null)?.hide?.();
  }

  /**
   * Cap the More dropdown's menu to the room below its trigger, so that in
   * a short frame (a landscape phone) every item stays reachable by
   * scrolling the menu rather than running past the bottom of the screen.
   */
  private fitHeaderMoreMenu(dropdown: HTMLElement): void {
    const menu = dropdown.querySelector<HTMLElement>('sl-menu');
    const trigger = dropdown.querySelector<HTMLElement>('[slot="trigger"]');
    if (!menu || !trigger) return;
    const frame = window.visualViewport?.height ?? window.innerHeight;
    const room = frame - trigger.getBoundingClientRect().bottom - HEADER_MENU_MARGIN_PX;
    menu.style.maxHeight = `${Math.max(room, HEADER_MENU_MIN_PX)}px`;
    menu.style.overflowY = 'auto';
    menu.style.boxSizing = 'border-box';
  }

  /**
   * The always-visible More button, placed between the visible tools and
   * the members toggle. In the mobile layout it opens the action sheet, as
   * the other chat menus do there; otherwise a dropdown.
   */
  private renderHeaderMore(conv: V2ConversationState): TemplateResult {
    if (this.isMobileLayout) {
      return html`
        <sl-icon-button
          class="header-more"
          name="three-dots-vertical"
          label="More actions"
          @click=${(): void => {
            this.dismissKeyboardForTextEntry();
            this.headerSheetOpen = true;
          }}
        ></sl-icon-button>
      `;
    }
    return html`
      <sl-tooltip content="More actions">
        <sl-dropdown
          class="header-more"
          placement="bottom-end"
          @sl-show=${(e: Event): void => {
            if (e.target !== e.currentTarget) return;
            const dropdown = e.currentTarget as HTMLElement;
            this.fitHeaderMoreMenu(dropdown);
            const parent = dropdown.parentElement;
            if (parent?.localName === 'sl-tooltip') {
              const tip = parent as HTMLElement & {
                disabled: boolean;
                hide?: () => Promise<void>;
              };
              tip.disabled = true;
              void tip.hide?.();
            }
          }}
          @sl-hide=${(e: Event): void => {
            if (e.target !== e.currentTarget) return;
            const parent = (e.currentTarget as HTMLElement).parentElement;
            if (parent?.localName === 'sl-tooltip') {
              const tip = parent as HTMLElement & {
                disabled: boolean;
                open: boolean;
              };
              tip.disabled = false;
              tip.open = false;
            }
          }}
        >
          <sl-icon-button
            slot="trigger"
            name="three-dots-vertical"
            label="More actions"
          ></sl-icon-button>
          <sl-menu
            @sl-select=${(e: CustomEvent<{ item?: SlCheckboxMenuItem }>): void => {
              const item = e.detail?.item;
              const id = item?.getAttribute('value');
              if (id) {
                this.runHeaderMoreAction(id);
                if (item?.getAttribute('type') === 'checkbox') {
                  const updated = this.v2Conversation
                    ? this.headerMoreActions(this.v2Conversation).find((a) => a.id === id)
                    : undefined;
                  syncSingleSelectMenuChecked(item, updated?.checked === true);
                }
              }
            }}
          >
            ${this.headerMoreActions(conv).map((a) =>
              a.checked !== undefined
                ? html`
                    <sl-menu-item
                      type="checkbox"
                      ?checked=${a.checked}
                      value=${a.id}
                      @click=${(e: MouseEvent): void => this.openHeaderMoreInNewTab(e, a.href)}
                      @auxclick=${(e: MouseEvent): void => this.openHeaderMoreInNewTab(e, a.href)}
                    >
                      ${a.label}
                    </sl-menu-item>
                  `
                : html`
                    <sl-menu-item
                      value=${a.id}
                      @click=${(e: MouseEvent): void => this.openHeaderMoreInNewTab(e, a.href)}
                      @auxclick=${(e: MouseEvent): void => this.openHeaderMoreInNewTab(e, a.href)}
                    >
                      <sl-icon slot="prefix" name=${a.icon}></sl-icon>
                      ${a.label}
                    </sl-menu-item>
                  `
            )}
          </sl-menu>
        </sl-dropdown>
      </sl-tooltip>
    `;
  }

  /**
   * Render the promote-to-thread confirmation dialog. Displayed inline when
   * the user clicks the promote button on an agent DM header.
   */
  private renderPromoteDialog() {
    if (!this.promoteDialogOpen || !this.v2Conversation) return nothing;
    const conv = this.v2Conversation;
    const displaySlug =
      conv.projectSlug || this._projectIdToSlug.get(conv.projectId) || 'this project';
    return html`
      <sl-dialog
        class="promote-dialog"
        label="Promote DM to Thread"
        ?open=${this.promoteDialogOpen}
        @sl-after-hide=${(e: Event) => {
          if (e.target !== e.currentTarget) return;
          this.promoteDialogOpen = false;
        }}
      >
        <p>
          This will move your conversation with
          <strong>${conv.peerName}</strong> into a shared thread visible to all members of
          <strong>${displaySlug}</strong>. This cannot be undone.
        </p>
        <sl-input
          label="Thread name"
          value=${this.promoteThreadName}
          @sl-input=${(e: Event) => {
            this.promoteThreadName = (e.target as HTMLInputElement).value;
          }}
          maxlength="100"
          required
        ></sl-input>
        <div slot="footer">
          <sl-button
            @click=${() => {
              this.promoteDialogOpen = false;
            }}
            >Cancel</sl-button
          >
          <sl-button
            variant="danger"
            ?loading=${this.promoteLoading}
            ?disabled=${!this.promoteThreadName.trim()}
            @click=${() => void this.executePromote()}
            >Promote</sl-button
          >
        </div>
      </sl-dialog>
    `;
  }

  /** Open the promote dialog, pre-filling the thread name with the peer name. */
  private openPromoteDialog(): void {
    const conv = this.v2Conversation;
    if (!conv || !conv.isDM || conv.peerKind !== 'agent') return;
    this.promoteThreadName = conv.peerName || '';
    this.promoteDialogOpen = true;
  }

  /**
   * Execute the DM-to-thread promotion: POST to the promote endpoint, then
   * navigate to the newly created thread on success.
   */
  private async executePromote(): Promise<void> {
    const conv = this.v2Conversation;
    if (!conv) return;
    const conversationKey = conv.conversationKey;
    this.promoteLoading = true;
    try {
      const res = await apiFetch(
        `/api/v1/chat/conversations/${encodeURIComponent(conv.conversationKey)}/promote`,
        {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ name: this.promoteThreadName }),
        }
      );
      if (!res.ok) {
        const err = await parseApiError(res, `Promotion failed (${res.status})`);
        if (res.status === 409) {
          const msg =
            err.code === 'IN_FLIGHT_MESSAGES'
              ? 'Agent is still responding. Try again in a few seconds.'
              : err.code === 'NAME_CONFLICT'
                ? 'A thread with that name already exists.'
                : err.message || 'Conflict — please try again.';
          this.showPromoteToast(msg, 'warning');
        } else {
          this.showPromoteToast(err.message, 'danger');
        }
        return;
      }

      const topic = (await res.json()) as {
        id: string;
        projectId: string;
        name: string;
        defaultAgent?: string;
      };

      // Always close the dialog on success, even if the SSE dm.promoted
      // handler already navigated us away before this fetch resolved.
      this.promoteDialogOpen = false;

      // Guard: SSE dm.promoted may have already navigated us away
      if (this.v2Conversation?.conversationKey !== conversationKey) return;

      // Navigate to the new thread
      this.navigateToPromotedThread(topic);
      this.showPromoteToast(`Conversation promoted to #${topic.name}`, 'success');
    } finally {
      this.promoteLoading = false;
    }
  }

  /**
   * Navigate to a newly promoted thread, updating conversation state and URL.
   */
  private navigateToPromotedThread(topic: {
    id: string;
    projectId: string;
    name: string;
    defaultAgent?: string;
  }): void {
    ++this._userNavSeq;
    const slug = this._projectIdToSlug.get(topic.projectId) || '';
    this.v2Conversation = {
      conversationKey: topic.id,
      projectId: topic.projectId,
      projectSlug: slug,
      threadName: topic.name,
      defaultAgent: topic.defaultAgent || '',
      isDM: false,
      peerName: '',
      peerId: '',
      peerKind: 'user',
    };
    this.mobilePanel = 'center';

    // Update URL
    let threadPath: string;
    if (slug) {
      threadPath = `/chat/${encodeURIComponent(slug)}/${encodeURIComponent(topic.id)}`;
    } else {
      threadPath = `/chat/space/${encodeURIComponent(topic.projectId)}/thread/${encodeURIComponent(topic.id)}`;
    }
    this.pushChatPath(threadPath);

    dispatchPageTitle(this, `#${topic.name}`, 'Chat');
    void this.loadV2Members(topic.projectId);

    // Reload the space rail so the new thread appears
    const rail = this.shadowRoot?.querySelector('scion-chat-space-rail') as
      | import('../shared/chat/chat-space-rail.js').ScionChatSpaceRail
      | null;
    if (rail) void rail.reload();
  }

  /** Show a toast notification for promote results. */
  private showPromoteToast(message: string, variant: PromoteToastVariant = 'success'): void {
    // Build the content from DOM nodes and text so the message is never
    // parsed as HTML.
    const alert = Object.assign(document.createElement('sl-alert'), {
      variant,
      closable: true,
      duration: 4000,
    });
    const icon = document.createElement('sl-icon');
    icon.setAttribute('name', PROMOTE_TOAST_ICONS[variant] ?? 'exclamation-circle');
    icon.setAttribute('slot', 'icon');
    alert.append(icon, document.createTextNode(message));
    document.body.appendChild(alert);
    void (alert as unknown as { toast(): Promise<void> }).toast();
  }

  /** Open the search panel, lazy-loading the component if needed. */
  private async openSearch(): Promise<void> {
    if (!this.v2SearchLoaded) {
      await loadChatSearch();
      this.v2SearchLoaded = true;
    }
    this._composerFocused = false;
    this.v2SearchActive = true;
    // Focus the search input after render.
    requestAnimationFrame(() => {
      const search = this.shadowRoot?.querySelector('scion-chat-search') as
        | import('../shared/chat/chat-search.js').ScionChatSearch
        | null;
      search?.open();
    });
  }

  /** Handle search panel close. */
  private handleSearchClose(): void {
    this.v2SearchActive = false;
  }

  /** Handle navigation from a search result click. */
  private handleSearchNavigate(e: CustomEvent): void {
    const detail = e.detail as {
      conversationKey: string;
      messageId: string;
      projectId: string;
    };
    if (!detail) return;

    const msgFragment = detail.messageId ? `#msg-${encodeURIComponent(detail.messageId)}` : '';

    this.v2SearchActive = false;

    // If the result is in a different conversation, navigate to it.
    if (detail.conversationKey !== this.v2Conversation?.conversationKey) {
      const isDM = detail.conversationKey.startsWith('dm:');
      if (isDM) {
        navigateTo(`/chat/dm/${encodeURIComponent(detail.conversationKey)}${msgFragment}`);
      } else if (detail.projectId) {
        const slug = this._projectIdToSlug.get(detail.projectId);
        if (slug) {
          navigateTo(
            `/chat/${encodeURIComponent(slug)}/${encodeURIComponent(detail.conversationKey)}${msgFragment}`
          );
        } else {
          navigateTo(
            `/chat/space/${encodeURIComponent(detail.projectId)}/thread/${encodeURIComponent(detail.conversationKey)}${msgFragment}`
          );
        }
      }
    } else if (detail.messageId) {
      // Same conversation: scroll directly to the message.
      void this.updateComplete.then(() => {
        const thread = this.shadowRoot?.querySelector('scion-chat-thread') as
          | import('../shared/chat/chat-thread.js').ScionChatThread
          | null;
        void thread?.scrollToMessageById(detail.messageId);
      });
    }
  }

  /** Extract agent members as Agent-like objects for the mention autocomplete. */
  private getAgentsFromMembers(): import('../../shared/types.js').Agent[] {
    const projectId = this.v2Conversation?.projectId || '';
    if (this.mentionAgentsSource === this.v2Members && this.mentionAgentsProjectId === projectId) {
      return this.mentionAgents;
    }
    this.mentionAgentsSource = this.v2Members;
    this.mentionAgentsProjectId = projectId;
    this.mentionAgents = this.v2Members
      .filter((m) => m.kind === 'agent')
      .map((m) => ({
        id: m.id,
        name: m.name,
        slug: m.name,
        projectId,
        template: '',
        phase: 'running' as const,
        status: 'active' as const,
      }));
    return this.mentionAgents;
  }

  /**
   * Agent candidates for composer `@` autocomplete: filtered to current
   * conversation participants when the toggle is on and the participant set is
   * loaded, failing open to all agents while loading or on error.
   */
  private getMentionAgents(): import('../../shared/types.js').Agent[] {
    const allAgents = this.getAgentsFromMembers();
    const filter = this.v2ShowOnlyParticipants ? this.v2ParticipantAgentIds : null;
    if (filter === null) return allAgents;
    if (
      this.filteredMentionAgentsSource === allAgents &&
      this.filteredMentionAgentsFilter === filter
    ) {
      return this.filteredMentionAgents;
    }
    this.filteredMentionAgentsSource = allAgents;
    this.filteredMentionAgentsFilter = filter;
    this.filteredMentionAgents = allAgents.filter((a) => filter.has(a.id));
    return this.filteredMentionAgents;
  }

  /**
   * Member candidates for composer `@` autocomplete: humans are unchanged;
   * agent entries are filtered to participants when the toggle is on and the
   * participant set is loaded.
   */
  private getMentionMembers(): SpaceMember[] {
    const filter = this.v2ShowOnlyParticipants ? this.v2ParticipantAgentIds : null;
    if (filter === null) return this.v2Members;
    if (
      this.filteredMentionMembersSource === this.v2Members &&
      this.filteredMentionMembersFilter === filter
    ) {
      return this.filteredMentionMembers;
    }
    this.filteredMentionMembersSource = this.v2Members;
    this.filteredMentionMembersFilter = filter;
    this.filteredMentionMembers = this.v2Members.filter(
      (m) => m.kind !== 'agent' || filter.has(m.id)
    );
    return this.filteredMentionMembers;
  }

  private handleParticipantsFilterChange = (
    e: CustomEvent<{ showOnlyParticipants: boolean }>
  ): void => {
    const next = Boolean(e.detail?.showOnlyParticipants);
    this.v2ShowOnlyParticipants = next;
    saveChatMembersPref(this.pageData?.user?.id || '', { showOnlyParticipants: next });
    if (next) {
      const convKey = this.v2Conversation?.conversationKey || '';
      if (
        (!convKey || this._participantsLoadingKey !== convKey) &&
        (this._participantsLoadedForKey !== convKey || this.v2ParticipantAgentIds === null)
      ) {
        void this.loadConversationParticipants(this.v2Conversation);
      }
    } else if (this.v2Conversation?.isDM) {
      this._participantsLoadSeq++;
      this._participantsLoadingKey = '';
    }
  };

  private buildAddParticipantCandidates(conv: V2ConversationState | null): PaletteCandidate[] {
    if (!conv || conv.isDM) return [];
    const existing = this.v2ParticipantAgentIds;
    if (!existing) return [];
    const candidates: PaletteCandidate[] = [];
    for (const agent of this.v2AgentMembers) {
      if (!agent.id) continue;
      if (existing.has(agent.id)) continue;
      if (conv.projectId && agent.projectId && agent.projectId !== conv.projectId) continue;
      candidates.push(
        buildAgentCandidate(
          {
            id: agent.id,
            name: agent.displayName,
            ...(agent.slug ? { slug: agent.slug } : {}),
            ...(agent.projectId ? { projectId: agent.projectId } : {}),
          },
          (projectId) => this._projectIdToSlug.get(projectId)
        )
      );
    }
    return candidates;
  }

  private handleMemberAddParticipantRequest = (): void => {
    const conv = this.v2Conversation;
    if (!conv || conv.isDM || !this.v2CanAddParticipant) return;
    const mount = this._addParticipantPaletteMount;
    if (!mount) return;
    this._addParticipantPalette ??= new QuickPaletteHost({
      mount,
      label: 'Add participant',
      placeholder: 'Search agents…',
      load: () => Promise.resolve(this.buildAddParticipantCandidates(this.v2Conversation)),
      onSelect: (target) => {
        void this.addAgentParticipantToConversation(this.v2Conversation, target.agentId);
      },
    });
    this._addParticipantPalette.open();
  };

  private async addAgentParticipantToConversation(
    conv: V2ConversationState | null,
    agentId: string
  ): Promise<void> {
    if (!conv || conv.isDM || !agentId) return;
    const convId = conv.conversationId || this._resolvedGroupConversationId;
    if (!convId) {
      showToast('Unable to add participant: conversation ID unavailable.', 'danger');
      return;
    }
    const result = await addConversationAgentParticipant(convId, agentId);
    if (!result.ok) {
      showToast(result.errorMessage, 'danger');
      return;
    }
    if (this.v2Conversation?.conversationKey !== conv.conversationKey) return;
    if (this.v2ParticipantAgentIds) {
      const next = new Set(this.v2ParticipantAgentIds);
      next.add(agentId);
      this.v2ParticipantAgentIds = next;
    }
    void this.loadConversationParticipants(this.v2Conversation);
  }

  private handleMemberInterrupt = async (
    e: CustomEvent<{ agentId?: string; displayName?: string; slug?: string }>
  ): Promise<void> => {
    const agentId = e.detail?.agentId;
    if (!agentId || this.v2InterruptingAgentIds.has(agentId)) return;

    const next = new Set(this.v2InterruptingAgentIds);
    next.add(agentId);
    this.v2InterruptingAgentIds = next;

    const label = e.detail?.displayName || e.detail?.slug || agentId;
    try {
      const res = await apiFetch(`/api/v1/agents/${encodeURIComponent(agentId)}/interrupt`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: '{}',
      });
      if (!res.ok) {
        const msg = await extractApiError(res, 'Failed to interrupt agent');
        showToast(msg, 'danger');
        return;
      }
      showToast(`Interrupted ${label}`, 'neutral');
    } catch {
      showToast('Failed to interrupt agent', 'danger');
    } finally {
      const cleared = new Set(this.v2InterruptingAgentIds);
      cleared.delete(agentId);
      this.v2InterruptingAgentIds = cleared;
    }
  };

  private handleMemberRemoveParticipant = async (
    e: CustomEvent<{ agentId?: string; displayName?: string; slug?: string }>
  ): Promise<void> => {
    const conv = this.v2Conversation;
    const agentId = e.detail?.agentId;
    if (!conv || conv.isDM || !agentId) return;
    const convId = conv.conversationId || this._resolvedGroupConversationId;
    if (!convId) {
      showToast('Unable to remove participant: conversation ID unavailable.', 'danger');
      return;
    }
    const result = await removeConversationAgentParticipant(convId, agentId);
    if (!result.ok) {
      showToast(result.errorMessage, 'danger');
      return;
    }
    if (this.v2Conversation?.conversationKey !== conv.conversationKey) return;
    if (this.v2ParticipantAgentIds) {
      const next = new Set(this.v2ParticipantAgentIds);
      next.delete(agentId);
      this.v2ParticipantAgentIds = next;
    }
    const currentDefault = conv.defaultAgent || '';
    const resolvedDefaultSlug = this.resolveDefaultAgentSlug(currentDefault);
    const removedSlug = e.detail?.slug || '';
    if (
      currentDefault &&
      (currentDefault === agentId ||
        (removedSlug && (currentDefault === removedSlug || resolvedDefaultSlug === removedSlug)))
    ) {
      this.v2Conversation = { ...this.v2Conversation, defaultAgent: '' };
    }
    void this.loadConversationParticipants(this.v2Conversation);
  };

  /**
   * Load the agent participant IDs for `conv` via `GET /api/v1/conversations/{id}`.
   * For DMs, the canonical participants are known directly from `peerKind`/`peerId`.
   * On error or missing conversation ID, fails open (`null`) so all members remain
   * visible rather than collapsing the rail to an empty list.
   */
  private async loadConversationParticipants(conv: V2ConversationState | null): Promise<void> {
    const seq = ++this._participantsLoadSeq;
    if (!conv || !conv.conversationKey) {
      this.v2ParticipantAgentIds = null;
      this.v2CanAddParticipant = false;
      this.v2CanRemoveParticipant = false;
      this._resolvedGroupConversationId = '';
      this._participantsLoadingKey = '';
      this._participantsLoadedForKey = '';
      return;
    }
    const targetKey = conv.conversationKey;

    if (conv.isDM) {
      this.v2CanAddParticipant = false;
      this.v2CanRemoveParticipant = false;
      this._resolvedGroupConversationId = '';
      this._participantsLoadingKey = '';
      if (conv.peerKind === 'agent' && conv.peerId) {
        this.v2ParticipantAgentIds = new Set([conv.peerId]);
        this._participantsLoadedForKey = targetKey;
      } else if (conv.peerKind === 'user') {
        this.v2ParticipantAgentIds = new Set();
        this._participantsLoadedForKey = targetKey;
      } else {
        this.v2ParticipantAgentIds = null;
      }
      return;
    }

    const isStale = (): boolean =>
      seq !== this._participantsLoadSeq || this.v2Conversation?.conversationKey !== targetKey;

    this._participantsLoadingKey = targetKey;
    try {
      let convId = conv.conversationId;
      if (!convId) {
        const topicRes = await apiFetch(`/api/v1/chat/topics/${encodeURIComponent(targetKey)}`, {
          cache: 'no-store',
        });
        if (isStale()) return;
        if (!topicRes.ok) {
          this.v2ParticipantAgentIds = null;
          this.v2CanAddParticipant = false;
          this.v2CanRemoveParticipant = false;
          this._resolvedGroupConversationId = '';
          return;
        }
        const topicData = (await topicRes.json()) as { conversationId?: unknown };
        if (isStale()) return;
        convId = typeof topicData?.conversationId === 'string' ? topicData.conversationId : '';
        if (!convId) {
          this.v2ParticipantAgentIds = null;
          this.v2CanAddParticipant = false;
          this.v2CanRemoveParticipant = false;
          this._resolvedGroupConversationId = '';
          return;
        }
      }

      const res = await apiFetch(`/api/v1/conversations/${encodeURIComponent(convId)}`, {
        cache: 'no-store',
      });
      if (isStale()) return;
      if (!res.ok) {
        this.v2ParticipantAgentIds = null;
        this.v2CanAddParticipant = false;
        this.v2CanRemoveParticipant = false;
        this._resolvedGroupConversationId = '';
        return;
      }
      const data = (await res.json()) as {
        participants?: Array<{
          principalKind?: unknown;
          principalId?: unknown;
          leftAt?: unknown;
        }>;
        _capabilities?: {
          actions?: unknown;
        };
      } | null;
      if (isStale()) return;
      if (
        !data ||
        typeof data !== 'object' ||
        (data.participants !== undefined && !Array.isArray(data.participants))
      ) {
        this.v2ParticipantAgentIds = null;
        this.v2CanAddParticipant = false;
        this.v2CanRemoveParticipant = false;
        this._resolvedGroupConversationId = '';
        return;
      }

      const currentUserId = this.pageData?.user?.id || '';
      const agentIds = new Set<string>();
      let currentUserIsParticipant = false;
      for (const p of data.participants ?? []) {
        if (!p || p.leftAt || typeof p.principalId !== 'string' || !p.principalId) continue;
        if (p.principalKind === 'agent') {
          agentIds.add(p.principalId);
        } else if (p.principalKind === 'user' && currentUserId && p.principalId === currentUserId) {
          currentUserIsParticipant = true;
        }
      }
      const actions = Array.isArray(data._capabilities?.actions) ? data._capabilities.actions : [];
      const hasAddCap = actions.includes('add_participant');
      const hasRemoveCap = actions.includes('remove_participant');

      this._resolvedGroupConversationId = convId;
      this.v2ParticipantAgentIds = agentIds;
      this.v2CanAddParticipant = hasAddCap && currentUserIsParticipant;
      this.v2CanRemoveParticipant = hasRemoveCap && currentUserIsParticipant;
      this._participantsLoadedForKey = targetKey;
    } catch {
      if (!isStale()) {
        this.v2ParticipantAgentIds = null;
        this.v2CanAddParticipant = false;
        this.v2CanRemoveParticipant = false;
        this._resolvedGroupConversationId = '';
      }
    } finally {
      if (seq === this._participantsLoadSeq) {
        this._participantsLoadingKey = '';
      }
    }
  }

  // ---------------------------------------------------------------------------
  // Export helpers — delegate to the thread component (#1570)
  // ---------------------------------------------------------------------------

  /** Get a reference to the active scion-chat-thread component. */
  private get chatThread(): import('../shared/chat/chat-thread.js').ScionChatThread | null {
    return this.shadowRoot?.querySelector('scion-chat-thread') as
      | import('../shared/chat/chat-thread.js').ScionChatThread
      | null;
  }

  /** Download the current conversation as Markdown. */
  private exportMarkdown(): void {
    this.chatThread?.exportAsMarkdown();
  }

  /** Open a print-friendly view of the conversation. */
  private exportPrint(): void {
    this.chatThread?.printConversation();
  }

  /** Copy the conversation to the clipboard as formatted text. */
  private async exportClipboard(): Promise<void> {
    await this.chatThread?.copyAsFormattedText();
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-page-chat': ScionPageChat;
  }
}
