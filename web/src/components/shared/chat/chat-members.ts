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
 * Members sidebar component for the chat view.
 *
 * Renders two sections:
 * - **Humans** — project members with presence indicators
 *   (green dot = active, moon = idle)
 * - **Agents** — project agents with status badges
 *
 * Listens to `chat.presence` SSE events (via the parent passing updated
 * presence state) to update presence indicators in real time.
 *
 * Clicking a member opens a DM in the centre panel.
 */

import { LitElement, html, css, nothing } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';
import type { PropertyValues, TemplateResult } from 'lit';
import {
  agentMemberBadgeStatus,
  activityTooltip,
  stateLabel,
  suspendReasonHint,
  suspendedStatusLabel,
} from '../../../shared/agent-state-display.js';
import {
  isTerminalActivity,
  type DeletionInfo,
  type ResolvedAgentAvatar,
} from '../../../shared/types.js';
import { apiFetch } from '../../../client/api.js';
import { navigateTo } from '../../../client/main.js';
import { openTerminal, terminalHref, agentGraphHref } from '../../../client/open-terminal.js';
import { touchMenuItemStyles } from '../touch-styles.js';
import { RECENT_USERS_LIMIT, userDisplayName } from '../../../client/user-directory.js';
import {
  loadChatMembersPref,
  saveChatMembersPref,
  type MemberSort,
} from '../../../client/chat-members-pref.js';
import { LongPressController, type LongPressPoint } from './long-press.js';
import {
  MenuFocus,
  placeMenuInViewport,
  renderMenu,
  runMenuAction,
  shouldUseMenuSheet,
  type MenuAction,
} from './context-menu.js';
import type { ActionSheetSelectDetail } from './chat-action-sheet.js';
import './chat-action-sheet.js';
import './chat-avatar.js';
import '../avatars/agent-avatar.js';
import { isHubAvatarMotionEnabled, resolveRenderableAvatar } from '../avatars/resolve.js';
import type { AvatarRailState } from '../avatars/types.js';
import { BRANDING_UPDATED_EVENT } from '../../../client/branding.js';
import '../status-badge.js';
import { DeletionLeaseController } from '../deletion-badge.js';
import '../deletion-badge.js';
import { formatInstantWithZone, formatRelative } from '../../../utils/time.js';
import { DisplayZoneController } from '../../../utils/display-zone-controller.js';

/** Ages under this are shown relative; older ones as an absolute date. */
const WEEK_MS = 7 * 24 * 60 * 60 * 1000;

/**
 * Statuses that represent a settled agent. Entering one of these is the end of
 * an activity burst, so the avatar must not wobble — it would otherwise draw
 * the eye to an agent that has just gone quiet.
 */
const TERMINAL_STATUSES = new Set([
  'blocked',
  'completed',
  'idle',
  'stalled',
  'error',
  'waiting_for_input',
  'limits_exceeded',
  'harness_error',
  'quota_exhausted',
  'degenerate_output',
  'offline',
  'stopped',
  'suspended',
]);

/** How long an agent avatar wobbles after a state change. */
const WOBBLE_DURATION_MS = 3000;

const ERROR_STATUSES = new Set([
  'error',
  'harness_error',
  'limits_exceeded',
  'quota_exhausted',
  'degenerate_output',
  'stalled',
]);

const WAITING_STATUSES = new Set(['waiting_for_input', 'blocked']);

const STATIC_SETTLED_STATUSES = new Set(['completed', 'stopped', 'offline', 'created']);

/**
 * Resolve an agent's chat-rail avatar state from its phase/activity and
 * whether an activity burst window is active. Explicit error, suspended,
 * waiting, and completed/stopped states take precedence over an activity burst.
 */
export function resolveAgentRailState(
  a: Pick<ChatAgentMember, 'phase' | 'activity'>,
  isActivityBurst: boolean
): AvatarRailState {
  const phase = (a.phase || '').toLowerCase();
  const activity = (a.activity || '').toLowerCase();
  const badgeStatus = (agentMemberBadgeStatus(a) || '').toLowerCase();

  if (phase === 'error' || ERROR_STATUSES.has(activity) || ERROR_STATUSES.has(badgeStatus)) {
    return 'error';
  }
  if (phase === 'suspended' || badgeStatus === 'suspended') {
    return 'suspended';
  }
  if (WAITING_STATUSES.has(activity) || WAITING_STATUSES.has(badgeStatus)) {
    return 'waiting';
  }
  if (
    STATIC_SETTLED_STATUSES.has(activity) ||
    STATIC_SETTLED_STATUSES.has(phase) ||
    STATIC_SETTLED_STATUSES.has(badgeStatus)
  ) {
    return 'static';
  }
  if (isActivityBurst) {
    return 'active';
  }
  if (!phase && !activity) {
    return 'static';
  }
  return 'idle';
}

/** A foldable section of the members sidebar. */
export type MembersSection = 'people' | 'agents';

/**
 * localStorage key for the folded members sections, scoped to the user like
 * the space rail's thread-group collapse key (chat-space-rail.ts).
 */
const MEMBERS_COLLAPSE_STORAGE_KEY = 'scion-chat-members-collapse';

function membersCollapseKey(userId: string): string {
  return userId ? `${MEMBERS_COLLAPSE_STORAGE_KEY}:${userId}` : MEMBERS_COLLAPSE_STORAGE_KEY;
}

/**
 * Read the folded sections. Missing or unavailable storage, a parse error or
 * an unexpected shape fall back to nothing folded: folding is a nicety and
 * must never hide the members list by accident.
 */
function loadCollapsedSections(userId: string): Set<MembersSection> {
  try {
    const raw = localStorage.getItem(membersCollapseKey(userId));
    if (!raw) return new Set();
    const parsed: unknown = JSON.parse(raw);
    if (!Array.isArray(parsed)) return new Set();
    return new Set(parsed.filter((s): s is MembersSection => s === 'people' || s === 'agents'));
  } catch {
    return new Set();
  }
}

function saveCollapsedSections(userId: string, sections: Set<MembersSection>): void {
  try {
    localStorage.setItem(membersCollapseKey(userId), JSON.stringify([...sections]));
  } catch {
    // Storage unavailable (private browsing) or full: the fold just won't
    // survive a reload this time.
  }
}

/** Presence indicator state rendered for human members. */
export type ChatPresenceState = 'active' | 'away' | 'idle' | '';

/** A human member from the GET /chat/spaces/{id}/members endpoint. */
export interface ChatHumanMember {
  id: string;
  kind: 'user';
  displayName: string;
  email?: string;
  avatarUrl?: string;
  role?: string;
  presenceState?: ChatPresenceState;
}

/** An agent member from the GET /chat/spaces/{id}/members endpoint. */
export interface ChatAgentMember {
  id: string;
  kind: 'agent';
  displayName: string;
  slug?: string;
  phase?: string;
  activity?: string;
  /**
   * Why a suspended agent was suspended (user, idle, stalled). Explicitly
   * `| undefined` because the mappers pass it through unconditionally.
   */
  suspendReason?: string | undefined;
  lastSeen?: string;
  projectId?: string;
  /** Freeform status detail — what the agent detail page shows as "Detail". */
  detailMessage?: string;
  /** When the agent last changed state (not the heartbeat in `lastSeen`). */
  lastActivityEvent?: string;
  /** Backend-driven async/failed delete view when active or within display TTL. */
  deletion?: DeletionInfo | null | undefined;
  /**
   * Whether the viewer may open a terminal on this agent, as decided by the
   * Hub. The sidebar lists every agent in the space's project, but attaching
   * is gated by authorizeAgentLifecycle, so without this the terminal control
   * appears for agents the viewer cannot open and clicking it is refused.
   *
   * The control renders only on an explicit true. Anything else - absent,
   * undefined, dropped somewhere in the client - hides it. An earlier version
   * tested `=== false` so a missing field would keep the old behaviour, and
   * that is precisely how the gate failed twice: the server omitted false via
   * omitempty, and the page's own mappers dropped the field while rebuilding
   * member objects. A permission gate should fail closed.
   *
   * Explicitly `| undefined` because exactOptionalPropertyTypes is on: the
   * mappers below pass the field through unconditionally, and "present but
   * undefined" has to be assignable for that to typecheck.
   */
  canAttach?: boolean | undefined;
  /**
   * Whether the viewer may send a message-free interrupt to this agent, as
   * decided by the Hub. Fails closed (only explicit `true` enables Interrupt).
   */
  canInterrupt?: boolean | undefined;
  /** Resolved Hub-managed agent avatar assignment when Hub agent avatars are enabled. */
  avatar?: ResolvedAgentAvatar | undefined;
}

export type ChatMember = ChatHumanMember | ChatAgentMember;

/** Detail emitted when a member is clicked (to open a DM). */
export interface MemberClickDetail {
  memberId: string;
  memberKind: 'user' | 'agent';
  displayName: string;
}

@customElement('scion-chat-members')
export class ScionChatMembers extends LitElement {
  /** Re-renders absolute activity dates when the display zone changes. */
  readonly _zone = new DisplayZoneController(this);
  private readonly deletionLease = new DeletionLeaseController(this, () =>
    (this.agents || []).map((a) => ({ deletion: a.deletion ?? null }))
  );

  /** Human members of the space. */
  @property({ type: Array })
  humans: ChatHumanMember[] = [];

  /**
   * Set when `humans` is a bounded page of a larger user list (the hub
   * view). The sidebar then shows a people search: it filters the listed
   * people and fires `member-search` so the page can ask the hub for
   * people beyond the page.
   */
  @property({ type: Boolean })
  humansTruncated = false;

  /** Set while the page's server-side people search is pending. */
  @property({ type: Boolean })
  searching = false;

  /** Agent members of the space. */
  @property({ type: Array })
  agents: ChatAgentMember[] = [];

  /**
   * When true, filter the Agents section to agents whose IDs appear in
   * `participantAgentIds` (humans are unaffected). Fails open to showing all
   * agents while `participantAgentIds` is `null` (loading, error, or no
   * conversation selected).
   */
  @property({ type: Boolean })
  showOnlyParticipants = false;

  /**
   * Agent IDs that participate in the current conversation, or `null` when
   * unavailable (loading, error, or no conversation open).
   */
  @property({ attribute: false })
  participantAgentIds: ReadonlySet<string> | null = null;

  /** Agent IDs currently with an interrupt request in flight. */
  @property({ attribute: false })
  interruptingAgentIds: ReadonlySet<string> | null = null;

  /** True when the active conversation is a group conversation (not a DM or none). */
  @property({ type: Boolean })
  isGroupConversation = false;

  /**
   * True when the current user is allowed to add agent participants to the
   * active group conversation.
   */
  @property({ type: Boolean })
  canAddParticipant = false;

  /**
   * True when the current user is allowed to remove agent participants from the
   * active group conversation.
   */
  @property({ type: Boolean })
  canRemoveParticipant = false;

  /** Current user ID — used to skip "DM yourself" on click. */
  @property({ attribute: 'current-user-id' })
  currentUserId = '';

  /** ID of the current DM peer — highlighted in the members list. */
  @property({ attribute: 'dm-peer-id' })
  dmPeerId = '';

  /** Slug of the agent used by default for the current thread. */
  @property({ attribute: 'default-agent-slug' })
  defaultAgentSlug = '';

  /** IDs of members currently typing — shows a dot overlay on their avatar. */
  @property({ type: Array })
  typingUserIds: string[] = [];

  /** IDs of members with unread messages — shows a blue dot on their avatar. */
  @property({ type: Array })
  unreadFromIds: string[] = [];

  /**
   * Map of DM peer ID → DM info, for members with an existing, non-empty DM.
   * Drives the "Mark unread" context-menu item: hidden for a member with no
   * entry here (no DM exists, or it has no messages yet), or whose DM is
   * already unread — checked here via `hasUnread` directly rather than via
   * `unreadFromIds`, which deliberately excludes muted-but-unread DMs (the
   * dot-suppression rule from #1029) and would otherwise make an
   * already-unread muted DM look eligible again.
   */
  @property({ type: Object })
  dmInfoByPeerId: Record<string, { key: string; muted: boolean; hasUnread: boolean }> = {};

  /** The people search query (shown only while `humansTruncated`). */
  @state() private peopleQuery = '';

  /** Sort mode: 'alpha' sorts A-Z by display name, 'activity' sorts by recent activity. */
  @state() private memberSort: MemberSort = 'alpha';
  /** The `currentUserId` that `memberSort` was last restored for. */
  private _prefRestoredFor: string | null = null;

  /** Sections folded down to their heading, persisted per user. */
  @state() private collapsedSections = new Set<MembersSection>();
  /** The `currentUserId` that `collapsedSections` was last restored for. */
  private _collapseRestoredFor: string | null = null;

  /** Agent IDs that recently changed state — drives wobble / active-burst animation. */
  @state() private recentlyChangedAgents = new Set<string>();
  /** Hub-level avatar motion switch from PublicBranding (`agent_avatar_motion`). */
  @state() private hubAvatarMotionEnabled = isHubAvatarMotionEnabled();
  /** Timers for clearing the recently-changed state after WOBBLE_DURATION_MS. */
  private _wobbleTimers = new Map<string, ReturnType<typeof setTimeout>>();
  /** Previous agent state snapshots for change detection. */
  private _prevAgentStates = new Map<string, string>();
  private readonly _handleBrandingUpdated = (): void => {
    this.hubAvatarMotionEnabled = isHubAvatarMotionEnabled();
  };

  /** The member the right-click/long-press context menu targets, if open. */
  @state() private contextMenuTarget: { peerId: string } | null = null;
  /** Viewport position to render the context menu at. */
  @state() private contextMenuPos = { x: 0, y: 0 };
  /** The open member menu is the mobile bottom sheet, not the popup. */
  @state() private menuAsSheet = false;
  private readonly longPress = new LongPressController(this);
  /** Bound so it can be removed with the same reference it was added with. */
  private _outsideClickHandler: ((e: Event) => void) | null = null;

  static override styles = css`
    ${touchMenuItemStyles}

    :host {
      display: flex;
      flex-direction: column;
      height: 100%;
      overflow: hidden;
      font-family: var(--sl-font-sans);
    }

    .members-body {
      flex: 1;
      min-height: 0;
      overflow-y: auto;
      overscroll-behavior: contain;
      /* Set by the chat page's mobile panels; see chat.ts. */
      touch-action: var(--chat-touch-action, auto);
      /* The last row clears the home indicator (the page uses
         viewport-fit=cover); the inset is 0 elsewhere. A host that pins
         its own footer below this list, which takes the inset, sets
         --chat-list-inset-bottom to 0px (see chat.ts's .palette-footer). */
      padding-bottom: var(--chat-list-inset-bottom, env(safe-area-inset-bottom, 0px));
    }

    .members-body--has-footer {
      padding-bottom: 0;
    }

    /* Pinned below the list in participants-only mode, matching the left
       rail's quick switcher footer (chat.ts .palette-footer). */
    .add-participant-footer {
      flex: 0 0 auto;
      padding: 0.375rem;
      padding-bottom: max(
        0.375rem,
        var(--chat-list-inset-bottom, env(safe-area-inset-bottom, 0px))
      );
      border-top: 1px solid var(--scion-border, #e2e8f0);
      background: var(--scion-surface, #ffffff);
    }

    .add-participant-btn {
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

    .add-participant-btn sl-icon {
      flex: 0 0 auto;
      font-size: 1.25rem;
      color: var(--scion-text-muted, #64748b);
    }

    .add-participant-label {
      flex: 1;
      min-width: 0;
      overflow: hidden;
      text-overflow: ellipsis;
      white-space: nowrap;
    }

    .add-participant-btn:focus-visible {
      background: var(--scion-bg-subtle, #f1f5f9);
      outline: 2px solid var(--scion-primary, #3b82f6);
      outline-offset: -2px;
    }

    @media (hover: hover) {
      .add-participant-btn:hover {
        background: var(--scion-bg-subtle, #f1f5f9);
      }
    }

    @media (max-width: 768px), (hover: none) and (pointer: coarse) {
      .add-participant-btn {
        min-height: 44px;
      }
    }

    .section-label {
      padding: 12px 16px 4px;
      font-size: var(--chat-fs-sm);
      font-weight: 600;
      text-transform: uppercase;
      letter-spacing: 0.05em;
      color: var(--scion-text-muted, #94a3b8);
    }

    /* A foldable section heading, styled like the plain label. */
    .section-toggle {
      display: flex;
      align-items: center;
      gap: 6px;
      width: 100%;
      border: none;
      background: none;
      font-family: inherit;
      text-align: left;
      cursor: pointer;
      user-select: none;
    }

    .section-toggle:hover {
      color: var(--scion-text, #1e293b);
    }

    .section-toggle:focus-visible {
      outline: 2px solid var(--scion-primary, #3b82f6);
      outline-offset: -2px;
    }

    .section-toggle .chevron {
      transition: transform 0.15s;
      font-size: 0.625rem;
      flex-shrink: 0;
    }

    .section-toggle .chevron.collapsed {
      transform: rotate(-90deg);
    }

    .section-unread-dot {
      width: 8px;
      height: 8px;
      border-radius: 50%;
      background: var(--scion-primary, #3b82f6);
      flex-shrink: 0;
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

    .member-item {
      display: flex;
      align-items: center;
      gap: 10px;
      padding: 6px 16px;
      cursor: pointer;
      border-radius: var(--scion-radius-sm);
      margin: 0 8px;
      transition: background 0.15s;
    }

    .member-item:hover {
      background: var(--scion-bg-subtle, #f1f5f9);
    }

    .member-item.active-peer {
      background: var(--scion-primary-tint, #eff6ff);
      border-left: 2px solid var(--scion-primary, #3b82f6);
      padding-left: 14px;
    }

    .member-info {
      flex: 1;
      min-width: 0;
    }

    .member-name {
      font-size: var(--chat-fs-md);
      font-weight: 500;
      color: var(--scion-text, #1e293b);
      overflow: hidden;
      text-overflow: ellipsis;
      white-space: nowrap;
    }

    .member-role {
      font-size: var(--chat-fs-sm);
      color: var(--scion-text-muted, #94a3b8);
    }

    .agent-subsection-label {
      padding: 4px 16px 2px;
      font-size: var(--chat-fs-xs, 0.625rem);
      font-weight: 500;
      text-transform: uppercase;
      letter-spacing: 0.04em;
      color: var(--scion-text-muted, #94a3b8);
    }

    .agent-default-divider {
      border: none;
      border-top: 1px solid var(--scion-border, #e2e8f0);
      margin: 6px 16px;
    }

    .agent-terminal,
    .agent-graph {
      display: inline-flex;
      align-items: center;
      color: var(--scion-text-muted, #94a3b8);
      opacity: 0;
      transition: opacity 0.15s;
      text-decoration: none;
      flex-shrink: 0;
    }

    .member-item:hover .agent-terminal,
    .member-item:hover .agent-graph {
      opacity: 1;
    }

    .agent-terminal:hover,
    .agent-graph:hover {
      color: var(--scion-primary, #3b82f6);
    }

    scion-status-badge {
      transform: scale(0.85);
      transform-origin: left center;
    }

    .member-badges {
      display: flex;
      align-items: center;
      gap: 4px;
      flex-wrap: wrap;
    }

    /*
     * The agent tooltip is two lines (detail + updated time) joined by a
     * newline. Shoelace's tooltip body collapses whitespace by default, so
     * the break has to be opted into.
     */
    sl-tooltip::part(body) {
      white-space: pre-line;
      text-align: left;
      max-width: 260px;
    }

    /* Members heading row (title + sort control) */
    .members-header {
      display: flex;
      align-items: center;
      gap: 0.25rem;
      padding: 0.5rem 0.75rem;
      border-bottom: 1px solid var(--scion-border, #e2e8f0);
      font-size: var(--chat-fs-md);
      font-weight: 600;
      color: var(--scion-text, #1e293b);
    }

    .members-title {
      flex: 1;
      min-width: 0;
    }

    .people-search {
      padding: 0.375rem 0.75rem 0;
    }

    .people-search input {
      box-sizing: border-box;
      width: 100%;
      height: 1.75rem;
      padding: 0 0.5rem;
      border: 1px solid var(--scion-border, #e2e8f0);
      border-radius: calc(var(--scion-radius) * 0.75);
      background: var(--scion-surface, #ffffff);
      color: var(--scion-text, #1e293b);
      font-size: var(--chat-fs-sm);
      font-family: inherit;
    }

    .sort-btn {
      flex-shrink: 0;
    }

    .sort-btn::part(base) {
      font-size: var(--chat-fs-base);
      padding: 0.125rem;
    }

    .empty-note {
      padding: 12px 16px;
      font-size: var(--chat-fs-base);
      color: var(--scion-text-muted, #94a3b8);
      font-style: italic;
    }

    /* Unread indicator dot — top-left of avatar */
    .unread-dot {
      position: absolute;
      top: 0;
      left: 0;
      width: 8px;
      height: 8px;
      border-radius: 50%;
      background: var(--scion-primary, #3b82f6);
      border: 2px solid var(--scion-bg, #1e293b);
      z-index: 1;
    }

    /* Typing indicator overlay on avatar */
    .avatar-wrapper {
      position: relative;
      display: inline-flex;
      align-items: center;
      justify-content: center;
      flex-shrink: 0;
    }

    .typing-overlay {
      position: absolute;
      bottom: -2px;
      right: -2px;
      display: flex;
      align-items: center;
      gap: 1.5px;
      background: var(--scion-surface, #ffffff);
      border-radius: calc(var(--scion-radius) * 0.75);
      padding: 2px 3px;
      box-shadow: 0 0 0 1.5px var(--scion-surface, #ffffff);
    }

    .typing-overlay span {
      width: 3px;
      height: 3px;
      border-radius: 50%;
      background: var(--scion-primary, #3b82f6);
      animation: typing-dot-bounce 1.4s ease-in-out infinite;
    }

    .typing-overlay span:nth-child(2) {
      animation-delay: 0.2s;
    }

    .typing-overlay span:nth-child(3) {
      animation-delay: 0.4s;
    }

    @keyframes agent-wobble {
      0%,
      100% {
        transform: translateX(0);
      }
      25% {
        transform: translateX(15%);
      }
      75% {
        transform: translateX(-15%);
      }
    }

    .avatar-wrapper.active {
      animation: agent-wobble 0.8s ease-in-out infinite;
    }

    @media (prefers-reduced-motion: reduce) {
      .avatar-wrapper.active {
        animation: none;
      }
    }

    @keyframes typing-dot-bounce {
      0%,
      60%,
      100% {
        transform: translateY(0);
        opacity: 0.4;
      }
      30% {
        transform: translateY(-2px);
        opacity: 1;
      }
    }

    /* Context menu (same look as the space rail's). It renders hidden and is
       shown once placed in the viewport. */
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
      font-size: var(--chat-fs-md, 0.875rem);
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

    .context-menu-item sl-icon {
      font-size: var(--chat-fs-lg, 1rem);
    }

    /* Long-press opens the member menu on touch: keep iOS's callout and text
       selection from taking the press first. */
    @media (hover: none) {
      .member-item {
        -webkit-touch-callout: none;
        -webkit-user-select: none;
        user-select: none;
      }
    }

    @media (max-width: 768px) {
      .members-header {
        padding: 0.375rem 0.75rem;
      }

      .sort-btn::part(base) {
        width: 44px;
        height: 44px;
      }
    }
  `;

  override connectedCallback(): void {
    super.connectedCallback();
    this.hubAvatarMotionEnabled = isHubAvatarMotionEnabled();
    window.addEventListener(BRANDING_UPDATED_EVENT, this._handleBrandingUpdated);
    // Close the context menu on outside click, same as the space rail's.
    this._outsideClickHandler = () => {
      if (!this.contextMenuTarget) return;
      this.contextMenuTarget = null;
      this.menuFocus.closed();
    };
    document.addEventListener('click', this._outsideClickHandler);
  }

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    window.removeEventListener(BRANDING_UPDATED_EVENT, this._handleBrandingUpdated);
    // Clean up wobble timers
    for (const timer of this._wobbleTimers.values()) clearTimeout(timer);
    this._wobbleTimers.clear();
    if (this._outsideClickHandler) {
      document.removeEventListener('click', this._outsideClickHandler);
    }
  }

  override willUpdate(changedProps: PropertyValues): void {
    super.willUpdate(changedProps);
    // The search belongs to the bounded list it was typed over: a view
    // without one (a space) drops it, and so starts clean when it returns.
    if (changedProps.has('humansTruncated') && !this.humansTruncated) this.peopleQuery = '';
    if (this._collapseRestoredFor !== this.currentUserId) {
      this._collapseRestoredFor = this.currentUserId;
      this.collapsedSections = loadCollapsedSections(this.currentUserId);
    }
    if (this._prefRestoredFor !== this.currentUserId) {
      this._prefRestoredFor = this.currentUserId;
      this.memberSort = loadChatMembersPref(this.currentUserId).sort;
    }
  }

  /** Fold or unfold a section and remember the choice. */
  private toggleSection(section: MembersSection): void {
    const next = new Set(this.collapsedSections);
    if (next.has(section)) next.delete(section);
    else next.add(section);
    this.collapsedSections = next;
    saveCollapsedSections(this.currentUserId, next);
  }

  /**
   * The heading of a foldable section: a button showing the count, with an
   * unread dot while folded so a folded section never hides new messages.
   */
  private renderSectionHeader(
    section: MembersSection,
    label: string,
    unread: boolean
  ): TemplateResult {
    const collapsed = this.collapsedSections.has(section);
    return html`<button
      type="button"
      class="section-label section-toggle"
      data-section=${section}
      aria-expanded=${collapsed ? 'false' : 'true'}
      @click=${() => this.toggleSection(section)}
    >
      <sl-icon name="chevron-down" class="chevron ${collapsed ? 'collapsed' : ''}"></sl-icon>
      <span>${label}</span>
      ${collapsed && unread
        ? html`<span class="section-unread-dot" aria-hidden="true"></span
            ><span class="sr-only">, unread messages</span>`
        : nothing}
    </button>`;
  }

  override updated(changedProps: PropertyValues): void {
    super.updated(changedProps);
    if (changedProps.has('agents')) {
      this.checkAgentStateChanges();
    }
    if (this.contextMenuTarget && !this.menuAsSheet) {
      const menu = this.renderRoot.querySelector<HTMLElement>('.context-menu');
      placeMenuInViewport(menu, this.contextMenuPos);
      this.menuFocus.afterRender(menu);
    }
  }

  /** Keyboard focus around the member popup menu. */
  private readonly menuFocus = new MenuFocus();

  /**
   * Compare current agent states against previous to detect changes for wobble.
   *
   * A change into a terminal state stops the wobble instead of starting one —
   * the agent has gone quiet and should not keep drawing attention.
   *
   * `recentlyChangedAgents` must be REPLACED, never mutated in place: Lit
   * compares `@state()` values by reference, so `Set.add()` / `Set.delete()`
   * would not schedule a re-render and the wobble would never appear.
   */
  private checkAgentStateChanges(): void {
    const liveIds = new Set<string>();
    for (const a of this.agents) {
      liveIds.add(a.id);
      const currentState = `${a.phase}:${a.activity}`;
      const prevState = this._prevAgentStates.get(a.id);

      if (prevState !== undefined && prevState !== currentState) {
        const lowerAct = (a.activity || '').toLowerCase();
        const settledStatus =
          a.phase === 'running' && lowerAct === 'idle' ? 'idle' : this.resolveAgentStatus(a);
        if (TERMINAL_STATUSES.has(settledStatus)) {
          this.stopWobble(a.id);
        } else {
          this.startWobble(a.id);
        }
      }

      this._prevAgentStates.set(a.id, currentState);
    }

    // Cancel stale timers for agents removed from the sidebar.
    for (const id of [...this._prevAgentStates.keys()]) {
      if (!liveIds.has(id)) {
        this._prevAgentStates.delete(id);
        this.stopWobble(id);
      }
    }
  }

  /** Start (or restart) the wobble for an agent, ending after WOBBLE_DURATION_MS. */
  private startWobble(agentId: string): void {
    this.recentlyChangedAgents = new Set([...this.recentlyChangedAgents, agentId]);

    const existing = this._wobbleTimers.get(agentId);
    if (existing) clearTimeout(existing);

    this._wobbleTimers.set(
      agentId,
      setTimeout(() => {
        this.stopWobble(agentId);
      }, WOBBLE_DURATION_MS)
    );
  }

  /** Stop an in-flight wobble immediately. */
  private stopWobble(agentId: string): void {
    const timer = this._wobbleTimers.get(agentId);
    if (timer) clearTimeout(timer);
    this._wobbleTimers.delete(agentId);

    if (!this.recentlyChangedAgents.has(agentId)) return;
    const next = new Set(this.recentlyChangedAgents);
    next.delete(agentId);
    this.recentlyChangedAgents = next;
  }

  private get showAddParticipantFooter(): boolean {
    return (
      this.showOnlyParticipants &&
      this.isGroupConversation &&
      this.canAddParticipant &&
      this.participantAgentIds !== null
    );
  }

  private renderAddParticipantFooter(): TemplateResult | typeof nothing {
    if (!this.showAddParticipantFooter) return nothing;
    return html`
      <div class="add-participant-footer">
        <button
          type="button"
          class="add-participant-btn"
          aria-label="Add participant"
          aria-haspopup="dialog"
          @click=${this.handleAddParticipantClick}
        >
          <sl-icon name="plus-lg" aria-hidden="true"></sl-icon>
          <span class="add-participant-label">Add participant</span>
        </button>
      </div>
    `;
  }

  private handleAddParticipantClick(e: Event): void {
    const btn = e.currentTarget as HTMLElement | null;
    btn?.focus({ preventScroll: true });
    this.dispatchEvent(
      new CustomEvent('member-add-participant-request', {
        bubbles: true,
        composed: true,
      })
    );
  }

  override render() {
    const hasFooter = this.showAddParticipantFooter;
    return html`
      ${this.renderHeader()} ${this.renderPeopleSearch()}
      <div class=${hasFooter ? 'members-body members-body--has-footer' : 'members-body'}>
        ${this.renderHumans()} ${this.renderAgents()}
      </div>
      ${this.renderAddParticipantFooter()}
      ${this.contextMenuTarget && !this.menuAsSheet ? this.renderContextMenu() : nothing}
      ${this.renderMenuSheet()}
    `;
  }

  /**
   * Whether "Mark unread" applies to this member: not the caller themselves
   * (moot for agents, and humans already exclude self from the list), an
   * existing non-empty DM must exist, and it must not already be unread —
   * checked via the DM's own `hasUnread`, not `unreadFromIds` (that list
   * excludes muted DMs regardless of their real unread state, so a muted DM
   * that is already unread must still be hidden, not offered again).
   */
  private canMarkUnread(peerId: string): boolean {
    if (peerId === this.currentUserId) return false;
    const info = this.dmInfoByPeerId[peerId];
    if (!info) return false;
    return !info.hasUnread;
  }

  private canRemoveAgentParticipant(peerId: string): boolean {
    if (!this.isGroupConversation || !this.canRemoveParticipant) return false;
    if (!this.participantAgentIds || !this.participantAgentIds.has(peerId)) return false;
    return this.agents.some((a) => a.id === peerId);
  }

  private canInterruptAgent(peerId: string): boolean {
    const agent = this.agents.find((a) => a.id === peerId);
    if (!agent) return false;
    return (
      agent.phase === 'running' && agent.activity !== 'initializing' && agent.canInterrupt === true
    );
  }

  private hasMemberMenuActions(peerId: string): boolean {
    return (
      this.canMarkUnread(peerId) ||
      this.canInterruptAgent(peerId) ||
      this.canRemoveAgentParticipant(peerId)
    );
  }

  private handleContextMenu(e: MouseEvent, peerId: string): void {
    if (this.longPress.contextMenu(e)) return;
    if (!this.hasMemberMenuActions(peerId)) return;
    e.preventDefault();
    e.stopPropagation();
    this.openMemberMenu(peerId, { x: e.clientX, y: e.clientY });
  }

  /** Long-press on a member row: opens the menu only when it has actions. */
  private handleMemberPointerDown(e: PointerEvent, peerId: string): void {
    if (!this.hasMemberMenuActions(peerId)) {
      this.longPress.cancel();
      return;
    }
    this.longPress.pointerDown(e, (at) => {
      if (this.hasMemberMenuActions(peerId)) this.openMemberMenu(peerId, at);
    });
  }

  /** Open a member's menu: the popup at `at`, or the sheet on mobile. */
  private openMemberMenu(peerId: string, at: LongPressPoint): void {
    this.contextMenuTarget = { peerId };
    this.contextMenuPos = at;
    this.menuAsSheet = shouldUseMenuSheet();
    if (!this.menuAsSheet) this.menuFocus.opened();
  }

  /** The actions of a member's menu, shared by the popup and the sheet. */
  private memberMenuActions(peerId: string): MenuAction[] {
    const actions: MenuAction[] = [];
    if (this.canMarkUnread(peerId)) {
      actions.push({
        id: 'mark-unread',
        label: 'Mark unread',
        icon: 'envelope',
        run: () => void this.handleMarkUnread(peerId),
      });
    }
    if (this.canInterruptAgent(peerId)) {
      const inFlight = Boolean(this.interruptingAgentIds?.has(peerId));
      actions.push({
        id: 'interrupt',
        label: 'Interrupt',
        icon: 'slash-circle',
        disabled: inFlight,
        run: () => this.handleInterruptAgent(peerId),
      });
    }
    if (this.canRemoveAgentParticipant(peerId)) {
      actions.push({
        id: 'remove-participant',
        label: 'Remove participant',
        icon: 'person-x',
        destructive: true,
        run: () => this.handleRemoveParticipant(peerId),
      });
    }
    return actions;
  }

  private handleInterruptAgent(peerId: string): void {
    this.contextMenuTarget = null;
    if (this.interruptingAgentIds?.has(peerId)) return;
    const agent = this.agents.find((a) => a.id === peerId);
    this.dispatchEvent(
      new CustomEvent('member-interrupt', {
        detail: {
          agentId: peerId,
          displayName: agent?.displayName || '',
          slug: agent?.slug || '',
        },
        bubbles: true,
        composed: true,
      })
    );
  }

  private handleRemoveParticipant(peerId: string): void {
    this.contextMenuTarget = null;
    const agent = this.agents.find((a) => a.id === peerId);
    this.dispatchEvent(
      new CustomEvent('member-remove-participant', {
        detail: {
          agentId: peerId,
          displayName: agent?.displayName || '',
          slug: agent?.slug || '',
        },
        bubbles: true,
        composed: true,
      })
    );
  }

  /** Display name of a member, for the sheet heading. */
  private memberName(peerId: string): string {
    const human = this.humans.find((m) => m.id === peerId);
    if (human) return userDisplayName(human);
    return this.agents.find((a) => a.id === peerId)?.displayName ?? '';
  }

  private renderContextMenu() {
    if (!this.contextMenuTarget) return nothing;
    const { peerId } = this.contextMenuTarget;
    const name = this.memberName(peerId);
    return renderMenu(this.memberMenuActions(peerId), {
      label: name ? `Actions for ${name}` : 'Member actions',
      focus: this.menuFocus,
      close: () => {
        this.contextMenuTarget = null;
      },
    });
  }

  /** The mobile presentation of the member menu. */
  private renderMenuSheet() {
    const target = this.menuAsSheet ? this.contextMenuTarget : null;
    return html`
      <scion-action-sheet
        .items=${target ? this.memberMenuActions(target.peerId) : []}
        heading=${target ? this.memberName(target.peerId) : ''}
        .open=${target !== null}
        @action-sheet-select=${(e: CustomEvent<ActionSheetSelectDetail>): void => {
          if (this.contextMenuTarget) {
            runMenuAction(this.memberMenuActions(this.contextMenuTarget.peerId), e.detail.id);
          }
        }}
        @action-sheet-close=${(): void => {
          this.contextMenuTarget = null;
        }}
      ></scion-action-sheet>
    `;
  }

  /**
   * Mark this member's DM unread. The dot itself is server-confirmed state
   * the chat page owns (unreadFromIds, respecting mute) — on success this
   * dispatches member-marked-unread with the DM key so the page can both
   * reflect the dot immediately (mute permitting) and suppress the open
   * thread's auto-advance without waiting on the SSE round trip, the same
   * way the space rail reflects its own "Mark unread" locally.
   */
  private async handleMarkUnread(peerId: string): Promise<void> {
    this.contextMenuTarget = null;
    const info = this.dmInfoByPeerId[peerId];
    if (!info) return;
    try {
      const res = await apiFetch(
        `/api/v1/chat/conversations/${encodeURIComponent(info.key)}/unread`,
        { method: 'POST' }
      );
      if (!res.ok) return;
      this.dispatchEvent(
        new CustomEvent('member-marked-unread', {
          detail: { peerId, conversationKey: info.key },
          bubbles: true,
          composed: true,
        })
      );
    } catch {
      // Non-critical
    }
  }

  /** Render the Members heading row with the right-aligned sort menu. */
  private renderHeader() {
    return html`
      <div class="members-header">
        <slot name="header-prefix"></slot>
        <span class="members-title">Members</span>
        <sl-dropdown placement="bottom-end">
          <sl-icon-button
            slot="trigger"
            name="sort-down"
            class="sort-btn"
            label="Sort members"
          ></sl-icon-button>
          <sl-menu @sl-select=${this.handleMemberSortSelect}>
            <sl-menu-label>Sort members</sl-menu-label>
            <sl-menu-item type="checkbox" value="alpha" ?checked=${this.memberSort === 'alpha'}>
              Alphabetical
            </sl-menu-item>
            <sl-menu-item
              type="checkbox"
              value="activity"
              ?checked=${this.memberSort === 'activity'}
            >
              Recent activity
            </sl-menu-item>
            <sl-divider></sl-divider>
            <sl-menu-item
              type="checkbox"
              value="participants-only"
              ?checked=${this.showOnlyParticipants}
            >
              Show only participants
            </sl-menu-item>
          </sl-menu>
        </sl-dropdown>
      </div>
    `;
  }

  /** The people search box, shown while the people list is a bounded page. */
  private renderPeopleSearch(): TemplateResult | typeof nothing {
    if (!this.humansTruncated || this.collapsedSections.has('people')) return nothing;
    return html`
      <div class="people-search">
        <input
          type="search"
          placeholder="Search people"
          aria-label="Search people"
          .value=${this.peopleQuery}
          @input=${this.handlePeopleSearchInput}
        />
      </div>
    `;
  }

  private handlePeopleSearchInput(e: Event): void {
    this.peopleQuery = (e.target as HTMLInputElement).value;
    this.dispatchEvent(
      new CustomEvent('member-search', {
        detail: { query: this.peopleQuery },
        bubbles: true,
        composed: true,
      })
    );
  }

  /** Handle sort and filter selection from the dropdown. */
  private handleMemberSortSelect(e: Event): void {
    const detail = (e as CustomEvent<{ item?: HTMLElement }>).detail;
    const value = detail?.item?.getAttribute('value');
    if (value === 'alpha' || value === 'activity') {
      this.memberSort = value;
      saveChatMembersPref(this.currentUserId, { sort: value });
    } else if (value === 'participants-only') {
      this.showOnlyParticipants = !this.showOnlyParticipants;
      this.dispatchEvent(
        new CustomEvent<{ showOnlyParticipants: boolean }>('participants-filter-change', {
          detail: { showOnlyParticipants: this.showOnlyParticipants },
          bubbles: true,
          composed: true,
        })
      );
    }
  }

  private renderHumans() {
    // Filter out the current user so they don't appear in their own
    // members sidebar.
    const others = this.humans.filter((m) => m.id !== this.currentUserId);
    let visible = others;

    // Apply the people search (only offered for a bounded people list).
    const query = this.humansTruncated ? this.peopleQuery.trim().toLowerCase() : '';
    if (query) {
      visible = visible.filter(
        (m) =>
          m.displayName.toLowerCase().includes(query) ||
          (m.email || '').toLowerCase().includes(query)
      );
    }

    const sorted = [...visible].sort((a, b) => {
      if (this.memberSort === 'activity') {
        // Active users first, away/idle second, then rest
        const aActive =
          a.presenceState === 'active'
            ? 0
            : a.presenceState === 'away' || a.presenceState === 'idle'
              ? 1
              : 2;
        const bActive =
          b.presenceState === 'active'
            ? 0
            : b.presenceState === 'away' || b.presenceState === 'idle'
              ? 1
              : 2;
        if (aActive !== bActive) return aActive - bActive;
        return userDisplayName(a).localeCompare(userDisplayName(b));
      }
      // Alphabetical
      return userDisplayName(a).localeCompare(userDisplayName(b));
    });

    // Unread counts every other person, not just the search matches, so a
    // folded section still signals messages from someone filtered out.
    const unread = others.some((m) => this.unreadFromIds.includes(m.id));
    // A folded heading hides the search box, so it counts everyone rather
    // than the matches of a search the user can no longer see.
    const collapsed = this.collapsedSections.has('people');
    const count = collapsed ? others.length : sorted.length;
    const header = this.renderSectionHeader('people', `People — ${count}`, unread);

    // The wrapper only groups the people part (it carries no styles), so it
    // can be told apart from the agents part. One template for both fold
    // states keeps the heading button, and so its focus, across a toggle.
    return html`<div class="people-section">
      ${header}
      ${collapsed
        ? nothing
        : html`${sorted.length === 0
            ? html`<div class="empty-note" role="status">
                ${query ? (this.searching ? 'Searching…' : 'No matches') : 'No members'}
              </div>`
            : sorted.map((m) => this.renderHuman(m))}
          ${query && this.searching && sorted.length > 0
            ? html`<div class="empty-note" role="status">Searching…</div>`
            : nothing}
          ${this.humansTruncated && !query
            ? html`<div class="empty-note">
                Showing up to ${RECENT_USERS_LIMIT} people. Search to find others.
              </div>`
            : nothing}`}
    </div>`;
  }

  private renderHuman(m: ChatHumanMember) {
    const isActive = this.dmPeerId === m.id;
    const isTyping = this.typingUserIds.includes(m.id);
    const hasUnread = this.unreadFromIds.includes(m.id);
    // IAP proxy users and invited accounts without a profile name have an empty displayName.
    // Reuse userDisplayName here so space members stay raw for mention disambiguation in chat.ts.
    const label = userDisplayName(m);
    return html`
      <div
        class="member-item ${isActive ? 'active-peer' : ''}"
        @click=${() => this.handleMemberClick(m.id, 'user', label)}
        @pointerdown=${(e: PointerEvent): void => this.handleMemberPointerDown(e, m.id)}
        @contextmenu=${(e: MouseEvent) => this.handleContextMenu(e, m.id)}
        title="${m.email || label}"
      >
        <div class="avatar-wrapper">
          <scion-chat-avatar
            name="${label}"
            color-seed="${m.id}"
            avatar-url="${m.avatarUrl || ''}"
            size="28"
            presence-state="${m.presenceState || ''}"
          ></scion-chat-avatar>
          ${hasUnread ? html`<div class="unread-dot"></div>` : nothing}
          ${isTyping
            ? html`<div class="typing-overlay"><span></span><span></span><span></span></div>`
            : nothing}
        </div>
        <div class="member-info">
          <div class="member-name">${label}</div>
          ${m.role ? html`<div class="member-role">${m.role}</div>` : nothing}
        </div>
      </div>
    `;
  }

  /** Sort agents per the current sort mode (alphabetical or recent activity). */
  private sortAgents(list: ChatAgentMember[]): ChatAgentMember[] {
    return [...list].sort((a, b) => {
      if (this.memberSort === 'activity') {
        // Sort by lastActivityEvent timestamp (most recent first)
        const aRaw = a.lastActivityEvent ? Date.parse(a.lastActivityEvent) : NaN;
        const aTime = Number.isNaN(aRaw) ? 0 : aRaw;
        const bRaw = b.lastActivityEvent ? Date.parse(b.lastActivityEvent) : NaN;
        const bTime = Number.isNaN(bRaw) ? 0 : bRaw;
        if (aTime !== bTime) return bTime - aTime;
        return a.displayName.localeCompare(b.displayName);
      }
      // Alphabetical
      return a.displayName.localeCompare(b.displayName);
    });
  }

  private renderAgents() {
    const participantFilterActive = this.showOnlyParticipants && this.participantAgentIds !== null;
    const agents = participantFilterActive
      ? this.agents.filter((a) => this.participantAgentIds!.has(a.id))
      : this.agents;

    // Pin the thread-default agent first, under its own sub-heading, as long
    // as it is actually present in the list — otherwise we'd show an orphaned
    // "Thread default" heading with nothing under it.
    const defaultAgent = this.defaultAgentSlug
      ? agents.find((a) => a.slug === this.defaultAgentSlug)
      : undefined;

    const rest = defaultAgent ? agents.filter((a) => a !== defaultAgent) : agents;
    const sortedRest = this.sortAgents(rest);

    const unread = agents.some((a) => this.unreadFromIds.includes(a.id));
    const header = this.renderSectionHeader('agents', `Agents — ${agents.length}`, unread);

    // One template for both fold states keeps the heading button, and so its
    // focus, across a toggle; only the body is conditional.
    return html`
      ${header}
      ${this.collapsedSections.has('agents')
        ? nothing
        : agents.length === 0
          ? html`<div class="empty-note">
              ${participantFilterActive && this.agents.length > 0
                ? 'No participant agents'
                : 'No agents'}
            </div>`
          : html`
              ${defaultAgent
                ? this.renderDefaultAgentGroup(defaultAgent, sortedRest.length > 0)
                : nothing}
              ${sortedRest.map((a) => this.renderAgent(a))}
            `}
    `;
  }

  /**
   * Render the pinned thread-default agent under its "Thread default"
   * sub-heading, followed by a divider when other agents follow it.
   */
  private renderDefaultAgentGroup(defaultAgent: ChatAgentMember, hasRest: boolean) {
    return html`
      <div class="agent-subsection-label">Thread default</div>
      ${this.renderAgent(defaultAgent)}
      ${hasRest ? html`<hr class="agent-default-divider" />` : nothing}
    `;
  }

  /** Map an agent's phase/activity to a StatusType for the badge. */
  private resolveAgentStatus(a: ChatAgentMember): string {
    return agentMemberBadgeStatus(a) || 'unknown';
  }

  private renderAgent(a: ChatAgentMember) {
    const isActive = this.dmPeerId === a.id;
    const isTyping = this.typingUserIds.includes(a.id);
    const hasUnread = this.unreadFromIds.includes(a.id);

    // Build tooltip: status detail (line 1) + updated time (line 2). The
    // detail message is the same text the agent detail page shows, and
    // "Updated" is the last state change — matching the agent list's column,
    // not the `lastSeen` heartbeat.
    const lowerActivity = a.activity ? a.activity.toLowerCase() : undefined;
    const showActivity =
      lowerActivity &&
      (a.phase === 'running' || (a.phase === 'stopped' && isTerminalActivity(lowerActivity)));
    const suspended = {
      phase: a.phase,
      activity: lowerActivity,
      suspendReason: a.suspendReason,
    };
    const suspendedLabel = suspendedStatusLabel(suspended);
    const detailText =
      a.detailMessage ||
      (showActivity ? stateLabel(lowerActivity) : '') ||
      suspendedLabel ||
      a.phase ||
      'unknown';
    const badgeStatus = this.resolveAgentStatus(a);
    const updated = a.lastActivityEvent ? this.formatRelativeTime(a.lastActivityEvent) : '';
    const updatedText = updated ? `Updated: ${updated}` : '';
    const tooltipContent = [
      detailText,
      activityTooltip(badgeStatus),
      suspendReasonHint(suspended),
      updatedText,
    ]
      .filter(Boolean)
      .join('\n');

    const resolvedAvatar = resolveRenderableAvatar(a.avatar);
    const isActivityBurst = this.recentlyChangedAgents.has(a.id);
    const useLegacyWobble = !resolvedAvatar && isActivityBurst && this.hubAvatarMotionEnabled;
    const railState = resolvedAvatar ? resolveAgentRailState(a, isActivityBurst) : 'static';

    const agentRow = html`
      <div
        class="member-item ${isActive ? 'active-peer' : ''}"
        @click=${() => this.handleMemberClick(a.id, 'agent', a.displayName)}
        @pointerdown=${(e: PointerEvent): void => this.handleMemberPointerDown(e, a.id)}
        @contextmenu=${(e: MouseEvent) => this.handleContextMenu(e, a.id)}
      >
        <div class="avatar-wrapper ${useLegacyWobble ? 'active' : ''}">
          ${resolvedAvatar
            ? html`<scion-agent-avatar
                family=${resolvedAvatar.family}
                version=${resolvedAvatar.version ?? ''}
                body=${resolvedAvatar.body}
                finish=${resolvedAvatar.finish}
                .manifest=${resolvedAvatar.manifest ?? null}
                placement="rail"
                size="36"
                state=${railState}
                ?animated=${this.hubAvatarMotionEnabled}
                phase-seed=${a.id}
              ></scion-agent-avatar>`
            : html`<scion-chat-avatar
                name="${a.slug || a.displayName}"
                color-seed="${a.id}"
                size="28"
              ></scion-chat-avatar>`}
          ${hasUnread ? html`<div class="unread-dot"></div>` : nothing}
          ${isTyping
            ? html`<div class="typing-overlay"><span></span><span></span><span></span></div>`
            : nothing}
        </div>
        <div class="member-info">
          <div class="member-name">${a.displayName}</div>
          <div class="member-badges">
            <scion-status-badge
              status=${badgeStatus}
              label=${suspendedLabel ?? ''}
              size="small"
            ></scion-status-badge>
            <scion-deletion-badge
              .deletion=${this.deletionLease.view({ deletion: a.deletion ?? null })}
              size="small"
              compact
            ></scion-deletion-badge>
          </div>
        </div>
        ${a.canAttach !== true || this.deletionLease.isDeleting({ deletion: a.deletion ?? null })
          ? nothing
          : html`<a
              href=${terminalHref(a.id)}
              class="agent-terminal"
              title="Open terminal"
              @click=${(e: MouseEvent) => {
                e.stopPropagation();
                // Leave modified and non-primary clicks to the browser so
                // Ctrl/Cmd-click, Shift-click and middle-click behave as they
                // do on any other link.
                if (e.button !== 0 || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) {
                  return;
                }
                e.preventDefault();
                openTerminal(a.id);
              }}
            >
              <sl-icon name="terminal" style="font-size: var(--chat-fs-base);"></sl-icon>
            </a>`}
        ${a.projectId
          ? html`<a
              href=${agentGraphHref(a.projectId, a.id)}
              class="agent-graph"
              title="Open in graph"
              @click=${(e: MouseEvent) => {
                e.stopPropagation();
                if (e.button !== 0 || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return;
                e.preventDefault();
                navigateTo(agentGraphHref(a.projectId!, a.id));
              }}
            >
              <sl-icon name="diagram-3" style="font-size: var(--chat-fs-base);"></sl-icon>
            </a>`
          : nothing}
      </div>
    `;

    return html`
      <sl-tooltip .content=${tooltipContent} placement="left" hoist> ${agentRow} </sl-tooltip>
    `;
  }

  /** Format an ISO timestamp as a compact relative age (e.g., "2m ago"). */
  private formatRelativeTime(iso: string): string {
    const d = new Date(iso);
    if (isNaN(d.getTime())) return '';
    const ageMs = Date.now() - d.getTime();
    // A future instant is clock skew between hub and browser.
    if (ageMs < 0) return 'now';
    // Under a week: a compact relative age.
    if (ageMs < WEEK_MS) return formatRelative(iso, { style: 'narrow' });
    // Older than a week: an absolute date in the display zone, zone named.
    return formatInstantWithZone(iso, 'date');
  }

  private handleMemberClick(id: string, kind: 'user' | 'agent', displayName: string) {
    if (kind === 'user' && id === this.currentUserId) return;

    this.dispatchEvent(
      new CustomEvent<MemberClickDetail>('member-click', {
        detail: { memberId: id, memberKind: kind, displayName },
        bubbles: true,
        composed: true,
      })
    );
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-chat-members': ScionChatMembers;
  }
}
