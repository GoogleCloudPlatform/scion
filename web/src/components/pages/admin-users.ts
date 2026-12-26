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
 * Admin Users page component
 *
 * View of all users with admin actions: promote/demote, suspend/reactivate, delete.
 * Supports invite-based user creation and status filtering (invited/active/suspended).
 */

import { LitElement, html, css, nothing, type TemplateResult } from 'lit';
import { customElement, state } from 'lit/decorators.js';
import { DialogKeyboardController, keyboardSafeDialogStyles } from '../shared/dialog-keyboard.js';
import { keyed } from 'lit/directives/keyed.js';

import { can, type AdminUser, type UserRole } from '../../shared/types.js';
import type { SecurityReviewDetail } from '../shared/security-review-dialog.js';
import {
  parseSecurityReviewResponse,
  parseLockoutResponse,
} from '../shared/security-review-dialog.js';
import '../shared/status-badge.js';
import '../shared/effective-role-provenance.js';
import '../shared/effective-access-boundary-notice.js';
import '../shared/effective-permissions-view.js';
import type { ScionEffectivePermissionsView } from '../shared/effective-permissions-view.js';
import '../shared/security-review-dialog.js';
import '../shared/invite-users-dialog.js';
import '../shared/admin-user-identities-dialog.js';
import '../shared/admin-user-merge-dialog.js';
import type {
  ListUserMergesResponse,
  MergeCommitResponse,
  UserMergeRecord,
} from '../../shared/multi-identity-types.js';
import type {
  InviteCompletedDetail,
  InviteDialogMode,
  InviteFeedbackDetail,
} from '../shared/invite-users-dialog.js';
export { provisionWarningText } from '../shared/invite-batch-utils.js';
import { invitedStatusTagStyles } from '../shared/styles.js';
import { formatRelative } from '../../utils/time.js';
import { apiFetch, extractApiError } from '../../client/api.js';
import { loadAdminStatus } from '../../client/admin-status.js';
import { stateManager } from '../../client/state.js';
import { hasAnyPermission } from '../../lib/admin-permissions.js';
import {
  EFFECTIVE_PERMISSIONS_FLAG,
  FEATURE_FLAGS_CHANGED_EVENT,
  isFeatureEnabled,
  multiIdentityEnabled,
  USER_DELETE_FORCE_CASCADE_FLAG,
} from '../../utils/feature-flags.js';
import { copyToClipboard, showCopyFailedToast } from '../../utils/clipboard.js';

type SortField = 'name' | 'created';
type SortDir = 'asc' | 'desc';
type AdminTab = 'users' | 'invites' | 'merges';
type StatusFilter = 'all' | 'invited' | 'active' | 'suspended';
type RoleFilter = 'all' | UserRole;

interface ConfirmAction {
  title: string;
  message: string;
  variant: 'primary' | 'danger' | 'warning';
  confirmLabel: string;
  user: AdminUser;
  /**
   * Runs on confirm. The dialog closes afterwards, unless the action
   * replaced confirmAction with a new dialog state (kept open to show it).
   */
  action: () => Promise<void>;
  /** Delete dialogs only: what blocks the delete, once known. */
  blockers?: UserDeleteBlockers;
  /** Delete dialogs only: Force delete was clicked once and awaits confirmation. */
  forceConfirm?: boolean;
}

/** An agent of the user that blocks the delete. */
export interface UserDeleteBlockingAgent {
  id: string;
  slug: string;
  projectId: string;
  /** '' when no delete was asked for, otherwise deleting, finalizing or failed. */
  deletionState: string;
}

/** An active delegation from the user that blocks the delete. */
export interface UserDeleteBlockingEdge {
  id: string;
  delegateType: string;
  delegateId: string;
  scopeType: string;
  scopeId: string;
}

/**
 * What blocks deleting a user: the body of
 * GET /api/v1/users/{id}/delete-blockers and the details of a 409
 * user_delete_blocked refusal. Each list holds at most 50 entries.
 */
export interface UserDeleteBlockers {
  agents: UserDeleteBlockingAgent[];
  edges: UserDeleteBlockingEdge[];
  truncated: boolean;
}

/**
 * Reads blocker lists from a delete-blockers body or 409 details. Returns
 * null for anything that is not that shape.
 */
export function parseUserDeleteBlockers(value: unknown): UserDeleteBlockers | null {
  if (!value || typeof value !== 'object') return null;
  const v = value as Record<string, unknown>;
  if (!Array.isArray(v.agents) && !Array.isArray(v.edges)) return null;
  const str = (x: unknown): string => (typeof x === 'string' ? x : '');
  const agents = (Array.isArray(v.agents) ? v.agents : []).map((a) => {
    const r = (a ?? {}) as Record<string, unknown>;
    return {
      id: str(r.id),
      slug: str(r.slug),
      projectId: str(r.projectId),
      deletionState: str(r.deletionState),
    };
  });
  const edges = (Array.isArray(v.edges) ? v.edges : []).map((e) => {
    const r = (e ?? {}) as Record<string, unknown>;
    return {
      id: str(r.id),
      delegateType: str(r.delegateType),
      delegateId: str(r.delegateId),
      scopeType: str(r.scopeType),
      scopeId: str(r.scopeId),
    };
  });
  return { agents, edges, truncated: v.truncated === true };
}

function hasDeleteBlockers(b: UserDeleteBlockers | undefined): b is UserDeleteBlockers {
  return !!b && (b.agents.length > 0 || b.edges.length > 0);
}

/** The confirming label of the Force delete button, naming the agents stopped. */
function forceDeleteConfirmLabel(b: UserDeleteBlockers | undefined): string {
  const n = b?.agents.length ?? 0;
  if (n === 0) return 'Confirm force delete';
  return `Stop ${n} ${n === 1 ? 'agent' : 'agents'} and delete`;
}

/**
 * One agent of a forced user deletion. outcome is pending, stopping,
 * failed, stopped (the agent delete confirmed its teardown) or removed
 * (its record is gone without that confirmation).
 */
export interface UserDeletionAgent {
  id: string;
  slug: string;
  projectId: string;
  outcome: string;
  attempts: number;
  lastError: string;
}

/** Agent counts of a forced user deletion, by outcome. */
export interface UserDeletionCounts {
  pending: number;
  stopping: number;
  failed: number;
  stopped: number;
  removed: number;
}

/**
 * A forced user deletion: the body of GET /api/v1/users/{id}/deletion and
 * of the 202 answer to DELETE /api/v1/users/{id}?force=true. state is
 * stopping until every agent is stopped or removed, then completed.
 */
export interface UserDeletion {
  deletionId: string;
  userId: string;
  state: string;
  requestedAt: string;
  completedAt: string | null;
  lastError: string;
  agents: UserDeletionAgent[];
  counts: UserDeletionCounts;
}

/** Display labels for deletion agent outcomes. */
export const USER_DELETION_OUTCOME_LABELS: Record<string, string> = {
  pending: 'Waiting',
  stopping: 'Stopping',
  failed: 'Failed',
  stopped: 'Stopped',
  removed: 'Removed (stop not confirmed)',
};

/** Reads a deletion resource. Returns null for anything that is not one. */
export function parseUserDeletion(value: unknown): UserDeletion | null {
  if (!value || typeof value !== 'object') return null;
  const v = value as Record<string, unknown>;
  if (typeof v.deletionId !== 'string' || typeof v.state !== 'string') return null;
  const str = (x: unknown): string => (typeof x === 'string' ? x : '');
  const num = (x: unknown): number => (typeof x === 'number' ? x : 0);
  const c = (v.counts ?? {}) as Record<string, unknown>;
  return {
    deletionId: str(v.deletionId),
    userId: str(v.userId),
    state: str(v.state),
    requestedAt: str(v.requestedAt),
    completedAt: typeof v.completedAt === 'string' ? v.completedAt : null,
    lastError: str(v.lastError),
    agents: (Array.isArray(v.agents) ? v.agents : []).map((a) => {
      const r = (a ?? {}) as Record<string, unknown>;
      return {
        id: str(r.id),
        slug: str(r.slug),
        projectId: str(r.projectId),
        outcome: str(r.outcome),
        attempts: num(r.attempts),
        lastError: str(r.lastError),
      };
    }),
    counts: {
      pending: num(c.pending),
      stopping: num(c.stopping),
      failed: num(c.failed),
      stopped: num(c.stopped),
      removed: num(c.removed),
    },
  };
}

/** How often an open deletion panel reloads a deletion in state stopping. */
export const DELETION_POLL_INTERVAL_MS = 5000;

/** The deletion panel's error when its deletion cannot be loaded. */
const DELETION_STATUS_UNAVAILABLE =
  'The deletion status is not available. Use Refresh to try again.';

/** The deletion panel's state. */
interface DeletionPanel {
  user: AdminUser;
  deletion: UserDeletion | null;
  loading: boolean;
  error: string | null;
}

interface InviteCodeEntry {
  id: string;
  codePrefix: string;
  maxUses: number;
  useCount: number;
  expiresAt: string;
  revoked: boolean;
  createdBy: string;
  note: string;
  created: string;
}

interface InviteCreateResult {
  code: string;
  inviteUrl: string;
  invite: InviteCodeEntry;
}

const EXPIRY_PRESETS = [
  { label: '5 minutes', value: '5m' },
  { label: '15 minutes', value: '15m' },
  { label: '30 minutes', value: '30m' },
  { label: '1 hour', value: '1h' },
  { label: '4 hours', value: '4h' },
  { label: '12 hours', value: '12h' },
  { label: '24 hours', value: '24h' },
  { label: '3 days', value: '72h' },
  { label: '5 days', value: '120h' },
];

const PAGE_SIZE = 50;

/** Hub roles offered in the "Change role" submenu, in display order. */
export const HUB_ROLE_OPTIONS: readonly UserRole[] = ['admin', 'member', 'viewer'];

/** Display labels for hub roles. */
export const HUB_ROLE_LABELS: Record<UserRole, string> = {
  admin: 'Admin',
  member: 'Member',
  viewer: 'Viewer',
};

/** One-line meaning of each hub role, shown when confirming a role change. */
export const HUB_ROLE_DESCRIPTIONS: Record<UserRole, string> = {
  admin: 'Full administrative access to this hub.',
  member: 'Can create projects, and works in any project they are added to.',
  viewer:
    'The same as Member, but cannot create projects (including cloning). Viewers can still be added to projects and work there according to their project role.',
};

/** How long a non-warning action feedback alert stays open. */
const FEEDBACK_AUTO_CLOSE_MS = 5000;

/** Variants of the page's action feedback alert. */
type FeedbackVariant = 'success' | 'danger' | 'warning' | 'primary';

@customElement('scion-page-admin-users')
export class ScionPageAdminUsers extends LitElement {
  readonly _dialogKeyboard = new DialogKeyboardController(this);
  @state()
  private loading = true;

  @state()
  private users: AdminUser[] = [];

  @state()
  private error: string | null = null;

  @state()
  private sortField: SortField = 'name';

  @state()
  private sortDir: SortDir = 'asc';

  @state()
  private totalCount = 0;

  @state()
  private currentPage = 1;

  @state()
  private nextCursor: string | null = null;

  @state()
  private cursorHistory: string[] = [];

  @state()
  private currentUserId: string | null = null;

  @state()
  private canReadRoleBindings = false;

  /**
   * Whether the signed-in viewer holds `user.invite` (from `/api/v1/auth/admin-status`).
   * Gates user invite controls and the Invite Codes tab, failing closed until verified.
   */
  @state()
  private canInviteUsers = false;

  /**
   * Whether the signed-in viewer holds `user.read` (from `/api/v1/auth/admin-status`).
   * Gates optional project memberships in the batch invite dialog.
   */
  @state()
  private canReadUsers = false;

  @state()
  private canUpdateUsers = false;

  @state()
  private canMergeUsers = false;

  /** User for which we are showing the linked identities dialog. */
  @state()
  private viewIdentitiesUser: AdminUser | null = null;

  /** Admin two-step duplicate-user merge modal state. */
  @state()
  private showMergeDialog = false;

  @state()
  private mergeInitialSourceUserId = '';

  // Merge history tab state
  @state()
  private merges: UserMergeRecord[] = [];

  @state()
  private mergesLoading = false;

  @state()
  private mergesError: string | null = null;

  @state()
  private mergesTotalCount = 0;

  private readonly _onFeatureFlagsChanged = (): void => {
    if (!multiIdentityEnabled() && this.activeTab === 'merges') {
      this.activeTab = 'users';
    }
    this.requestUpdate();
  };

  @state()
  private confirmAction: ConfirmAction | null = null;

  @state()
  private actionInProgress = false;

  @state()
  private actionFeedback: { message: string; variant: FeedbackVariant } | null = null;

  @state()
  private activeTab: AdminTab = 'users';

  @state()
  private statusFilter: StatusFilter = 'all';

  /**
   * Hub role filter. Invited users have no real role yet (it is assigned at
   * first sign-in), so the server excludes them when filtering by role.
   */
  @state()
  private roleFilter: RoleFilter = 'all';

  // Invite / CSV import dialog state
  @state()
  private showInviteDialog = false;

  @state()
  private inviteDialogMode: InviteDialogMode = 'invite';

  // Invite codes tab state
  @state()
  private invites: InviteCodeEntry[] = [];

  @state()
  private invitesLoading = false;

  @state()
  private invitesTotalCount = 0;

  @state()
  private showCreateInviteDialog = false;

  @state()
  private createInviteExpiry = '1h';

  @state()
  private createInviteMaxUses = 1;

  @state()
  private createInviteNote = '';

  @state()
  private createInviteInProgress = false;

  @state()
  private createdInviteResult: InviteCreateResult | null = null;

  @state()
  private inviteCopied = false;

  /** User for which we are showing the effective roles dialog. */
  @state()
  private viewRolesUser: AdminUser | null = null;

  /** Active tab inside the Roles dialog. */
  @state()
  private viewRolesActiveTab: 'roles' | 'permissions' = 'roles';

  // Security review dialog state
  @state()
  private securityReviewDetail: SecurityReviewDetail | null = null;

  @state()
  private showSecurityReview = false;

  /** The forced deletion panel, when open. */
  @state()
  private deletionPanel: DeletionPanel | null = null;

  /** The next reload of an open deletion panel in state stopping. */
  private deletionPollTimer: ReturnType<typeof setTimeout> | null = null;

  /** Avatar URLs that failed to load, so we fall back to initials. */
  @state()
  private failedAvatarUrls: ReadonlySet<string> = new Set();

  /** Counts deletion panel sessions: each open, close and page removal starts a new one. */
  private deletionPanelSession = 0;

  /** Monotonic counter so stale /api/v1/users responses cannot overwrite a newer sort or filter fetch. */
  private loadUsersSeq = 0;

  static override styles = [
    keyboardSafeDialogStyles,
    invitedStatusTagStyles,
    css`
      :host {
        display: block;
      }

      .header {
        display: flex;
        align-items: center;
        justify-content: space-between;
        margin-bottom: 1.5rem;
      }

      .header h1 {
        font-size: 1.5rem;
        font-weight: 700;
        color: var(--scion-text, #1e293b);
        margin: 0;
      }

      .user-count {
        font-size: 0.875rem;
        color: var(--scion-text-muted, #64748b);
      }

      .table-container {
        background: var(--scion-surface, #ffffff);
        border: 1px solid var(--scion-border, #e2e8f0);
        border-radius: var(--scion-radius-lg, 0.75rem);
        overflow: hidden;
      }

      table {
        width: 100%;
        border-collapse: collapse;
      }

      th {
        text-align: left;
        padding: 0.75rem 1rem;
        font-size: 0.75rem;
        font-weight: 600;
        text-transform: uppercase;
        letter-spacing: 0.05em;
        color: var(--scion-text-muted, #64748b);
        background: var(--scion-bg-subtle, #f1f5f9);
        border-bottom: 1px solid var(--scion-border, #e2e8f0);
      }

      th.sortable {
        cursor: pointer;
        user-select: none;
      }

      th.sortable:hover {
        color: var(--scion-text, #1e293b);
      }

      .sort-indicator {
        display: inline-block;
        margin-left: 0.25rem;
        font-size: 0.625rem;
        vertical-align: middle;
        opacity: 0.4;
      }

      th.sorted .sort-indicator {
        opacity: 1;
      }

      td {
        padding: 0.75rem 1rem;
        font-size: 0.875rem;
        color: var(--scion-text, #1e293b);
        border-bottom: 1px solid var(--scion-border, #e2e8f0);
        vertical-align: middle;
      }

      tr:last-child td {
        border-bottom: none;
      }

      tr:hover td {
        background: var(--scion-bg-subtle, #f1f5f9);
      }

      .user-identity {
        display: flex;
        align-items: center;
        gap: 0.75rem;
      }

      .user-avatar {
        width: 2rem;
        height: 2rem;
        border-radius: 50%;
        background: var(--scion-primary, #3b82f6);
        color: var(--scion-primary-text, #ffffff);
        display: flex;
        align-items: center;
        justify-content: center;
        font-size: 0.75rem;
        font-weight: 600;
        flex-shrink: 0;
        overflow: hidden;
      }

      .user-avatar img {
        width: 100%;
        height: 100%;
        object-fit: cover;
      }

      .user-avatar.invited {
        background: var(--sl-color-primary-200, #bfdbfe);
        color: var(--sl-color-primary-700, #1d4ed8);
      }

      .user-info {
        display: flex;
        flex-direction: column;
        min-width: 0;
      }

      .user-name {
        font-weight: 500;
        white-space: nowrap;
        overflow: hidden;
        text-overflow: ellipsis;
      }

      .user-name-row {
        display: flex;
        align-items: center;
        gap: 0.375rem;
        min-width: 0;
      }

      .user-email {
        font-size: 0.75rem;
        color: var(--scion-text-muted, #64748b);
        white-space: nowrap;
        overflow: hidden;
        text-overflow: ellipsis;
      }

      .user-invited-by {
        font-size: 0.6875rem;
        color: var(--scion-text-muted, #64748b);
        font-style: italic;
      }

      .role-badge {
        display: inline-flex;
        align-items: center;
        padding: 0.125rem 0.5rem;
        border-radius: 9999px;
        font-size: 0.75rem;
        font-weight: 500;
      }

      .role-badge.admin {
        background: var(--sl-color-warning-100, #fef3c7);
        color: var(--sl-color-warning-700, #a16207);
      }

      .role-badge.member {
        background: var(--sl-color-primary-100, #dbeafe);
        color: var(--sl-color-primary-700, #1d4ed8);
      }

      .role-badge.viewer {
        background: var(--scion-bg-subtle, #f1f5f9);
        color: var(--scion-text-muted, #64748b);
      }

      .status-badge {
        display: inline-flex;
        align-items: center;
        padding: 0.125rem 0.5rem;
        border-radius: 9999px;
        font-size: 0.75rem;
        font-weight: 500;
      }

      .status-badge.active {
        background: var(--sl-color-success-100, #dcfce7);
        color: var(--sl-color-success-700, #15803d);
      }

      .status-badge.suspended {
        background: var(--sl-color-danger-100, #fee2e2);
        color: var(--sl-color-danger-700, #b91c1c);
      }

      .status-badge.deleting {
        background: var(--sl-color-warning-100, #fef3c7);
        color: var(--sl-color-warning-700, #b45309);
      }

      .deletion-summary {
        margin: 0 0 0.75rem;
      }

      .deletion-agents {
        margin: 0.25rem 0 0.75rem;
        padding-left: 1.25rem;
      }

      .deletion-outcome,
      .deletion-error {
        color: var(--scion-text-muted, #64748b);
      }

      .deletion-outcome.failed,
      .deletion-error.failed {
        color: var(--sl-color-danger-700, #b91c1c);
      }

      .status-cell {
        display: flex;
        flex-direction: column;
        gap: 0.125rem;
      }

      .status-dot {
        display: inline-flex;
        align-items: center;
        gap: 0.375rem;
        font-size: 0.8125rem;
      }

      .status-dot::before {
        content: '';
        width: 0.5rem;
        height: 0.5rem;
        border-radius: 50%;
        flex-shrink: 0;
      }

      .status-dot.active::before {
        background: var(--sl-color-success-500, #22c55e);
      }

      .status-dot.suspended::before {
        background: var(--sl-color-danger-500, #ef4444);
      }

      .last-seen-text {
        font-size: 0.6875rem;
        color: var(--scion-text-muted, #64748b);
        padding-left: 0.875rem;
      }

      .meta-text {
        font-size: 0.8125rem;
        color: var(--scion-text-muted, #64748b);
      }

      .role-pending {
        font-size: 0.75rem;
        font-style: italic;
        color: var(--scion-text-muted, #64748b);
      }

      .invite-role-hint {
        margin: 0;
        font-size: 0.8125rem;
        color: var(--scion-text-muted, #64748b);
      }

      .id-text {
        font-family: var(--scion-font-mono, monospace);
        font-size: 0.75rem;
        color: var(--scion-text-muted, #64748b);
      }

      .empty-state {
        text-align: center;
        padding: 4rem 2rem;
        background: var(--scion-surface, #ffffff);
        border: 1px dashed var(--scion-border, #e2e8f0);
        border-radius: var(--scion-radius-lg, 0.75rem);
      }

      .empty-state > sl-icon {
        font-size: 4rem;
        color: var(--scion-text-muted, #64748b);
        opacity: 0.5;
        margin-bottom: 1rem;
      }

      .empty-state h2 {
        font-size: 1.25rem;
        font-weight: 600;
        color: var(--scion-text, #1e293b);
        margin: 0 0 0.5rem 0;
      }

      .empty-state p {
        color: var(--scion-text-muted, #64748b);
        margin: 0;
      }

      .loading-state {
        display: flex;
        flex-direction: column;
        align-items: center;
        justify-content: center;
        padding: 4rem 2rem;
        color: var(--scion-text-muted, #64748b);
      }

      .loading-state sl-spinner {
        font-size: 2rem;
        margin-bottom: 1rem;
      }

      .error-state {
        text-align: center;
        padding: 3rem 2rem;
        background: var(--scion-surface, #ffffff);
        border: 1px solid var(--sl-color-danger-200, #fecaca);
        border-radius: var(--scion-radius-lg, 0.75rem);
      }

      .error-state > sl-icon {
        font-size: 3rem;
        color: var(--sl-color-danger-500, #ef4444);
        margin-bottom: 1rem;
      }

      .error-state h2 {
        font-size: 1.25rem;
        font-weight: 600;
        color: var(--scion-text, #1e293b);
        margin: 0 0 0.5rem 0;
      }

      .error-state p {
        color: var(--scion-text-muted, #64748b);
        margin: 0 0 1rem 0;
      }

      .error-details {
        font-family: var(--scion-font-mono, monospace);
        font-size: 0.875rem;
        background: var(--scion-bg-subtle, #f1f5f9);
        padding: 0.75rem 1rem;
        border-radius: var(--scion-radius, 0.5rem);
        color: var(--sl-color-danger-700, #b91c1c);
        margin-bottom: 1rem;
      }

      .pagination {
        display: flex;
        align-items: center;
        justify-content: space-between;
        padding: 0.75rem 1rem;
        border-top: 1px solid var(--scion-border, #e2e8f0);
        background: var(--scion-bg-subtle, #f1f5f9);
      }

      .pagination-info {
        font-size: 0.8125rem;
        color: var(--scion-text-muted, #64748b);
      }

      .pagination-controls {
        display: flex;
        align-items: center;
        gap: 0.5rem;
      }

      .pagination-controls sl-button::part(base) {
        font-size: 0.8125rem;
      }

      .page-indicator {
        font-size: 0.8125rem;
        color: var(--scion-text-muted, #64748b);
        padding: 0 0.5rem;
      }

      .actions-cell {
        text-align: right;
        width: 3rem;
      }

      sl-dropdown sl-button::part(base) {
        padding: 0.25rem;
        min-height: unset;
      }

      sl-menu-item::part(base) {
        font-size: 0.8125rem;
      }

      sl-menu-item sl-icon {
        font-size: 1rem;
      }

      .menu-item-danger::part(base) {
        color: var(--sl-color-danger-600, #dc2626);
      }

      .menu-item-danger::part(base):hover {
        background: var(--sl-color-danger-50, #fef2f2);
      }

      .confirm-body {
        font-size: 0.875rem;
        line-height: 1.5;
        color: var(--scion-text, #1e293b);
      }

      .delete-blockers ul {
        margin: 0.25rem 0 0.75rem;
        padding-left: 1.25rem;
      }

      .delete-blockers-heading {
        font-weight: 600;
      }

      .delete-blockers-state,
      .delete-blockers-more {
        color: var(--scion-text-muted, #64748b);
      }

      .confirm-user {
        display: flex;
        align-items: center;
        gap: 0.75rem;
        padding: 0.75rem;
        margin: 0.75rem 0;
        background: var(--scion-bg-subtle, #f1f5f9);
        border-radius: var(--scion-radius, 0.5rem);
      }

      .feedback-alert {
        margin-bottom: 1rem;
      }

      .tabs {
        display: flex;
        gap: 0;
        border-bottom: 1px solid var(--scion-border, #e2e8f0);
        margin-bottom: 1.5rem;
      }

      .tab-btn {
        padding: 0.625rem 1.25rem;
        font-size: 0.875rem;
        font-weight: 500;
        color: var(--scion-text-muted, #64748b);
        background: none;
        border: none;
        border-bottom: 2px solid transparent;
        cursor: pointer;
        transition:
          color 0.15s,
          border-color 0.15s;
      }

      .tab-btn:hover {
        color: var(--scion-text, #1e293b);
      }

      .tab-btn.active {
        color: var(--scion-primary, #3b82f6);
        border-bottom-color: var(--scion-primary, #3b82f6);
      }

      .users-toolbar {
        display: flex;
        align-items: center;
        justify-content: space-between;
        margin-bottom: 1rem;
        flex-wrap: wrap;
        gap: 0.5rem;
      }

      .users-toolbar-left {
        display: flex;
        align-items: center;
        gap: 0.5rem;
      }

      .users-toolbar-right {
        display: flex;
        align-items: center;
        gap: 0.5rem;
      }

      .invite-form {
        display: flex;
        flex-direction: column;
        gap: 1rem;
      }

      .invite-status {
        display: inline-flex;
        align-items: center;
        padding: 0.125rem 0.5rem;
        border-radius: 9999px;
        font-size: 0.75rem;
        font-weight: 500;
      }

      .invite-status.active {
        background: var(--sl-color-success-100, #dcfce7);
        color: var(--sl-color-success-700, #15803d);
      }

      .invite-status.expired {
        background: var(--scion-bg-subtle, #f1f5f9);
        color: var(--scion-text-muted, #64748b);
      }

      .invite-status.revoked {
        background: var(--sl-color-danger-100, #fee2e2);
        color: var(--sl-color-danger-700, #b91c1c);
      }

      .invite-status.exhausted {
        background: var(--sl-color-warning-100, #fef3c7);
        color: var(--sl-color-warning-700, #a16207);
      }

      .create-invite-form {
        display: flex;
        flex-direction: column;
        gap: 1rem;
      }

      .reveal-code {
        display: flex;
        flex-direction: column;
        gap: 1rem;
      }

      .reveal-code .code-display {
        font-family: var(--scion-font-mono, monospace);
        font-size: 0.8125rem;
        background: var(--scion-bg-subtle, #f1f5f9);
        padding: 0.75rem 1rem;
        border-radius: var(--scion-radius, 0.5rem);
        word-break: break-all;
        user-select: all;
      }

      .reveal-code .link-display {
        font-family: var(--scion-font-mono, monospace);
        font-size: 0.75rem;
        background: var(--scion-bg-subtle, #f1f5f9);
        padding: 0.75rem 1rem;
        border-radius: var(--scion-radius, 0.5rem);
        word-break: break-all;
        user-select: all;
      }

      .reveal-warning {
        font-size: 0.8125rem;
        color: var(--sl-color-warning-700, #a16207);
        background: var(--sl-color-warning-50, #fffbeb);
        padding: 0.5rem 0.75rem;
        border-radius: var(--scion-radius, 0.5rem);
        border: 1px solid var(--sl-color-warning-200, #fde68a);
      }

      .invites-header {
        display: flex;
        align-items: center;
        justify-content: space-between;
        margin-bottom: 1rem;
      }

      .invites-header span {
        font-size: 0.875rem;
        color: var(--scion-text-muted, #64748b);
      }

      .roles-dialog sl-tab-group {
        --indicator-color: var(--scion-primary, #3b82f6);
      }

      .roles-dialog sl-tab-group::part(body) {
        padding-top: 1rem;
      }

      @media (max-width: 768px) {
        .hide-mobile {
          display: none;
        }
      }
    `,
  ];

  override connectedCallback(): void {
    super.connectedCallback();
    window.addEventListener(FEATURE_FLAGS_CHANGED_EVENT, this._onFeatureFlagsChanged);
    void this.loadCurrentUser();
    void this.loadUsers();
  }

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    window.removeEventListener(FEATURE_FLAGS_CHANGED_EVENT, this._onFeatureFlagsChanged);
    // Ends the panel session too, so a request in flight that answers
    // after the page is removed neither changes the panel nor polls again.
    this.closeDeletionPanel();
  }

  private async loadCurrentUser(): Promise<void> {
    const knownUserId = stateManager.getCurrentUserId();
    if (knownUserId) {
      this.currentUserId = knownUserId;
      void this.loadInvitePermission(knownUserId);
    }
    try {
      const res = await apiFetch('/auth/me');
      if (res.ok) {
        const data = (await res.json()) as { id?: string };
        const userId = data.id || null;
        this.currentUserId = userId;
        if (userId && userId !== knownUserId) {
          void this.loadInvitePermission(userId);
        } else if (!userId) {
          this.canInviteUsers = false;
          this.canReadUsers = false;
          this.canUpdateUsers = false;
          this.canMergeUsers = false;
          if (this.activeTab === 'invites' || this.activeTab === 'merges') {
            this.activeTab = 'users';
          }
        }
      }
    } catch {
      // Non-critical — actions will still work, just can't prevent self-actions
    }
    try {
      const status = await loadAdminStatus(this.currentUserId || stateManager.getCurrentUserId());
      this.canReadRoleBindings = hasAnyPermission(status, ['role_binding.read']);
    } catch {
      this.canReadRoleBindings = false;
    }
  }

  private async loadInvitePermission(userId: string): Promise<void> {
    const status = await loadAdminStatus(userId);
    if (!this.isConnected || userId !== this.currentUserId) return;
    this.canInviteUsers = hasAnyPermission(status, ['user.invite']);
    this.canReadUsers = hasAnyPermission(status, ['user.read']);
    this.canUpdateUsers = hasAnyPermission(status, ['user.update']);
    this.canMergeUsers = hasAnyPermission(status, ['user.merge']);
    if (!this.canInviteUsers && this.activeTab === 'invites') {
      this.activeTab = 'users';
    }
    if (!this.canUpdateUsers && this.activeTab === 'merges') {
      this.activeTab = 'users';
    }
  }

  private async loadMerges(): Promise<void> {
    if (!this.canUpdateUsers) return;
    this.mergesLoading = true;
    this.mergesError = null;
    try {
      const response = await apiFetch('/api/v1/admin/users/merges?limit=50');
      if (!response.ok) {
        throw new Error(
          await extractApiError(response, `HTTP ${response.status}: ${response.statusText}`)
        );
      }
      const data = (await response.json()) as ListUserMergesResponse;
      this.merges = Array.isArray(data.merges) ? data.merges : [];
      this.mergesTotalCount = data.totalCount ?? this.merges.length;
    } catch (err) {
      this.mergesError = err instanceof Error ? err.message : 'Failed to load merge history';
    } finally {
      this.mergesLoading = false;
    }
  }

  private async loadUsers(cursor?: string): Promise<void> {
    const seq = ++this.loadUsersSeq;
    this.loading = true;
    this.error = null;

    try {
      const params = new URLSearchParams({
        limit: String(PAGE_SIZE),
        sort: this.sortField,
        dir: this.sortDir,
      });
      if (cursor) {
        params.set('cursor', cursor);
      }
      if (this.statusFilter !== 'all') {
        params.set('status', this.statusFilter);
      }
      const roleFilterActive = this.roleFilterActive;
      if (roleFilterActive) {
        params.set('role', this.roleFilter);
      }

      const response = await apiFetch(`/api/v1/users?${params.toString()}`);
      if (seq !== this.loadUsersSeq) return;

      if (!response.ok) {
        throw new Error(
          await extractApiError(response, `HTTP ${response.status}: ${response.statusText}`)
        );
      }

      const data = (await response.json()) as {
        users?: AdminUser[];
        nextCursor?: string;
        totalCount?: number;
      };
      if (seq !== this.loadUsersSeq) return;
      const users: AdminUser[] = Array.isArray(data) ? (data as AdminUser[]) : data.users || [];
      this.users = users;
      this.nextCursor = (data as { nextCursor?: string }).nextCursor || null;
      this.totalCount = (data as { totalCount?: number }).totalCount ?? users.length;
    } catch (err) {
      if (seq !== this.loadUsersSeq) return;
      console.error('Failed to load users:', err);
      this.error = err instanceof Error ? err.message : 'Failed to load users';
    } finally {
      if (seq === this.loadUsersSeq) {
        this.loading = false;
      }
    }
  }

  private goToNextPage(): void {
    if (!this.nextCursor) return;
    this.cursorHistory = [...this.cursorHistory, this.nextCursor];
    this.currentPage++;
    void this.loadUsers(this.nextCursor);
  }

  private goToPrevPage(): void {
    if (this.currentPage <= 1) return;
    this.currentPage--;
    // Remove the last cursor from history; the one before it is what we navigate to
    const history = [...this.cursorHistory];
    history.pop();
    this.cursorHistory = history;
    const cursor = this.currentPage === 1 ? undefined : history[history.length - 1];
    void this.loadUsers(cursor);
  }

  private async updateUser(
    userId: string,
    updates: { role?: string; status?: string },
    userLabel?: string
  ): Promise<{ securityReview: boolean }> {
    const response = await apiFetch(`/api/v1/users/${userId}`, {
      method: 'PATCH',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(updates),
    });
    if (!response.ok) {
      const errorBody = (await response.json().catch(() => null)) as Record<string, unknown> | null;
      if (errorBody) {
        const label = userLabel ?? userId;

        const lockout = parseLockoutResponse(errorBody);
        if (lockout) {
          this.securityReviewDetail = {
            entityLabel: label,
            contextLabel: 'system',
            boundaries: [],
            canCommit: false,
            lockout,
          };
          this.showSecurityReview = true;
          return { securityReview: true };
        }

        const reviewDetail = parseSecurityReviewResponse(errorBody, label, 'system');
        if (reviewDetail) {
          this.securityReviewDetail = reviewDetail;
          this.showSecurityReview = true;
          return { securityReview: true };
        }

        const msg = (errorBody.error as Record<string, unknown>)?.message as string | undefined;
        throw new Error(msg ?? `HTTP ${response.status}`);
      }
      throw new Error(`HTTP ${response.status}`);
    }
    return { securityReview: false };
  }

  private async deleteUser(
    userId: string,
    userLabel?: string
  ): Promise<{ securityReview: boolean; blockers?: UserDeleteBlockers; inProgress?: boolean }> {
    const response = await apiFetch(`/api/v1/users/${userId}`, {
      method: 'DELETE',
    });
    if (!response.ok) {
      const errorBody = (await response.json().catch(() => null)) as Record<string, unknown> | null;
      if (errorBody) {
        const label = userLabel ?? userId;

        const apiError = errorBody.error as Record<string, unknown> | undefined;
        if (response.status === 409 && apiError?.code === 'user_delete_blocked') {
          const blockers = parseUserDeleteBlockers(apiError.details);
          if (blockers) return { securityReview: false, blockers };
        }
        if (response.status === 409 && apiError?.code === 'user_deletion_in_progress') {
          return { securityReview: false, inProgress: true };
        }

        const lockout = parseLockoutResponse(errorBody);
        if (lockout) {
          this.securityReviewDetail = {
            entityLabel: label,
            contextLabel: 'system',
            boundaries: [],
            canCommit: false,
            lockout,
          };
          this.showSecurityReview = true;
          return { securityReview: true };
        }

        const reviewDetail = parseSecurityReviewResponse(errorBody, label, 'system');
        if (reviewDetail) {
          this.securityReviewDetail = reviewDetail;
          this.showSecurityReview = true;
          return { securityReview: true };
        }

        const msg = (errorBody.error as Record<string, unknown>)?.message as string | undefined;
        throw new Error(msg ?? `HTTP ${response.status}`);
      }
      throw new Error(`HTTP ${response.status}`);
    }
    return { securityReview: false };
  }

  private promptChangeRole(user: AdminUser, newRole: UserRole): void {
    const label = HUB_ROLE_LABELS[newRole];
    const currentLabel = HUB_ROLE_LABELS[user.role] ?? user.role;
    const name = user.displayName || user.email;
    this.confirmAction = {
      title: `Change role to ${label}`,
      message: `Change ${name}'s hub role from ${currentLabel} to ${label}? ${label}: ${HUB_ROLE_DESCRIPTIONS[newRole]} Permissions change immediately.`,
      variant: newRole === 'admin' ? 'warning' : 'primary',
      confirmLabel: `Make ${label}`,
      user,
      action: async () => {
        const result = await this.updateUser(user.id, { role: newRole }, name);
        if (result.securityReview) return;
        this.showFeedback(
          'success',
          `${name} is now ${newRole === 'admin' ? 'an' : 'a'} ${label}.`
        );
        void this.loadUsers(
          this.currentPage > 1 ? this.cursorHistory[this.cursorHistory.length - 1] : undefined
        );
      },
    };
  }

  private renderChangeRoleMenu(user: AdminUser) {
    return html`<sl-menu-item class="change-role-item">
      <sl-icon slot="prefix" name="people"></sl-icon>
      Change role
      <sl-menu
        slot="submenu"
        class="change-role-menu"
        @sl-select=${(
          e: CustomEvent<{ item: HTMLElement & { value: string; checked: boolean } }>
        ) => this.handleChangeRoleSelect(user, e)}
      >
        ${HUB_ROLE_OPTIONS.map((role) => {
          const current = user.role === role;
          return html`<sl-menu-item
            type="checkbox"
            value=${role}
            ?checked=${current}
            ?disabled=${current}
          >
            ${HUB_ROLE_LABELS[role]}
          </sl-menu-item>`;
        })}
      </sl-menu>
    </sl-menu-item>`;
  }

  private handleChangeRoleSelect(
    user: AdminUser,
    e: CustomEvent<{ item: HTMLElement & { value: string; checked: boolean } }>
  ): void {
    const item = e.detail.item;
    const role = item.value as UserRole;
    // sl-menu toggles checkbox items before emitting sl-select. The check
    // mark must keep showing the user's current role until the change is
    // confirmed and the list reloads, so undo the toggle.
    item.checked = role === user.role;
    if (role !== user.role && HUB_ROLE_OPTIONS.includes(role)) {
      this.promptChangeRole(user, role);
    }
  }

  private isReactivateBlockedByScim(user: AdminUser): boolean {
    return user.status === 'suspended' && Boolean(user.scimReactivateBlocked);
  }

  private promptToggleSuspend(user: AdminUser): void {
    if (this.isReactivateBlockedByScim(user)) return;
    const suspending = user.status === 'active';
    this.confirmAction = {
      title: suspending ? 'Suspend user' : 'Reactivate user',
      message: suspending
        ? 'This user will be unable to sign in or use the system while suspended.'
        : "This will restore the user's access to the system.",
      variant: suspending ? 'warning' : 'primary',
      confirmLabel: suspending ? 'Suspend' : 'Reactivate',
      user,
      action: async () => {
        const newStatus = suspending ? 'suspended' : 'active';
        const result = await this.updateUser(
          user.id,
          { status: newStatus },
          user.displayName || user.email
        );
        if (result.securityReview) return;
        this.showFeedback(
          'success',
          `${user.displayName || user.email} has been ${suspending ? 'suspended' : 'reactivated'}.`
        );
        void this.loadUsers(
          this.currentPage > 1 ? this.cursorHistory[this.cursorHistory.length - 1] : undefined
        );
      },
    };
  }

  private promptRevokeSession(user: AdminUser): void {
    this.confirmAction = {
      title: 'Revoke Sessions',
      message: `Force ${user.email} to re-authenticate? This will sign them out of all active sessions.`,
      variant: 'warning',
      confirmLabel: 'Revoke Sessions',
      user,
      action: async () => {
        const res = await apiFetch(`/api/v1/users/${user.id}/revoke-sessions`, {
          method: 'POST',
        });
        if (!res.ok) throw new Error('Failed to revoke sessions');
        this.showFeedback(
          'success',
          `All sessions for ${user.displayName || user.email} have been revoked.`
        );
      },
    };
  }

  private promptDelete(user: AdminUser): void {
    const label = user.status === 'invited' ? 'Remove invited user' : 'Delete user';
    const message =
      user.status === 'invited'
        ? 'This will remove the invitation. The user will no longer be able to sign in.'
        : 'This action is permanent and cannot be undone. All data associated with this user will be removed.';
    const confirm: ConfirmAction = {
      title: label,
      message,
      variant: 'danger',
      confirmLabel: user.status === 'invited' ? 'Remove' : 'Delete',
      user,
      action: async () => {
        const result = await this.deleteUser(user.id, user.displayName || user.email);
        if (result.blockers) {
          this.confirmAction = { ...confirm, blockers: result.blockers };
          return;
        }
        if (result.inProgress) {
          void this.openDeletionPanel(user);
          return;
        }
        if (result.securityReview) return;
        this.showFeedback(
          'success',
          `${user.displayName || user.email} has been ${user.status === 'invited' ? 'removed' : 'deleted'}.`
        );
        void this.loadUsers(
          this.currentPage > 1 ? this.cursorHistory[this.cursorHistory.length - 1] : undefined
        );
      },
    };
    this.confirmAction = confirm;
    void this.loadDeleteBlockers(confirm);
  }

  /** Whether the hub offers the forced delete (presentation only). */
  private forceDeleteEnabled(): boolean {
    return isFeatureEnabled(USER_DELETE_FORCE_CASCADE_FLAG);
  }

  /** Whether the hub offers the Effective permissions tab (presentation only). */
  private effectivePermissionsEnabled(): boolean {
    return isFeatureEnabled(EFFECTIVE_PERMISSIONS_FLAG);
  }

  /**
   * Sends DELETE /api/v1/users/{id}?force=true. Returns the deletion in
   * progress (202), or null when the user was deleted at once (204).
   * Throws with the hub's message otherwise; a 403
   * user_delete_force_forbidden names the agents the caller may not delete,
   * by slug when slugs knows it. The caller shows the error inline, so the
   * global access-denied toast is suppressed.
   */
  private async requestForceDelete(
    user: AdminUser,
    slugs?: Map<string, string>
  ): Promise<UserDeletion | null> {
    const response = await apiFetch(`/api/v1/users/${user.id}?force=true`, {
      method: 'DELETE',
      suppressAccessDeniedToast: true,
    });
    if (response.status === 204) return null;
    const body = (await response.json().catch(() => null)) as Record<string, unknown> | null;
    if (response.ok) {
      const deletion = parseUserDeletion(body);
      if (!deletion) throw new Error('Unexpected response to the force delete');
      return deletion;
    }
    const apiError = (body?.error ?? {}) as Record<string, unknown>;
    if (apiError.code === 'user_delete_force_forbidden') {
      const details = (apiError.details ?? {}) as Record<string, unknown>;
      const names = (Array.isArray(details.agents) ? details.agents : [])
        .map((a) => ((a ?? {}) as Record<string, unknown>).id)
        .filter((id): id is string => typeof id === 'string')
        .map((id) => slugs?.get(id) || id);
      const list = names.length ? `: ${names.join(', ')}` : '';
      throw new Error(`You may not delete some of this user's agents${list}.`);
    }
    const msg = typeof apiError.message === 'string' ? apiError.message : undefined;
    throw new Error(msg ?? `HTTP ${response.status}`);
  }

  /** Reloads the users list at the current page. */
  private reloadUsersPage(): void {
    void this.loadUsers(
      this.currentPage > 1 ? this.cursorHistory[this.cursorHistory.length - 1] : undefined
    );
  }

  /**
   * The Force delete button of the delete dialog: the first click asks for
   * confirmation, naming how many agents are stopped; the second runs the
   * forced delete.
   */
  private onForceDeleteClick(): void {
    const current = this.confirmAction;
    if (!current) return;
    if (!current.forceConfirm) {
      this.confirmAction = { ...current, forceConfirm: true };
      return;
    }
    void this.executeForceDelete();
  }

  /** Runs the forced delete from the delete dialog. */
  private async executeForceDelete(): Promise<void> {
    const current = this.confirmAction;
    if (!current) return;
    const user = current.user;
    const label = user.displayName || user.email;
    const slugs = new Map<string, string>(
      (current.blockers?.agents ?? []).map((a): [string, string] => [a.id, a.slug])
    );
    this.actionInProgress = true;
    let failed = false;
    try {
      const deletion = await this.requestForceDelete(user, slugs);
      if (this.confirmAction === current) this.confirmAction = null;
      if (deletion) {
        this.showDeletionPanel({ user, deletion, loading: false, error: null });
        this.scheduleDeletionPoll();
        this.showFeedback('primary', `Deleting ${label}: stopping the user's agents.`);
      } else {
        this.showFeedback('success', `${label} has been deleted.`);
      }
      this.reloadUsersPage();
    } catch (err) {
      failed = true;
      this.showFeedback('danger', err instanceof Error ? err.message : 'Force delete failed');
    } finally {
      this.actionInProgress = false;
    }
    if (failed && this.confirmAction === current) {
      // The confirmation named the agents as they were; ask again, with
      // the blockers reloaded, before another force request.
      const reset: ConfirmAction = { ...current, forceConfirm: false };
      this.confirmAction = reset;
      void this.loadDeleteBlockers(reset);
    }
  }

  /**
   * Shows a deletion panel, starting a new panel session: a request of an
   * earlier session that answers late changes nothing.
   */
  private showDeletionPanel(panel: DeletionPanel): void {
    this.stopDeletionPoll();
    this.deletionPanelSession += 1;
    this.deletionPanel = panel;
  }

  /**
   * Whether the panel of session is the one shown on a connected page. Every
   * step that resumes after a request checks it before changing the panel
   * or arming the poll.
   */
  private deletionPanelCurrent(session: number): boolean {
    return this.isConnected && this.deletionPanel !== null && this.deletionPanelSession === session;
  }

  /** Opens the deletion panel of a user and loads its deletion. */
  private async openDeletionPanel(user: AdminUser): Promise<void> {
    this.showDeletionPanel({ user, deletion: null, loading: true, error: null });
    await this.refreshDeletionPanel();
  }

  /** Closes the deletion panel and stops reloading it. */
  private closeDeletionPanel(): void {
    this.stopDeletionPoll();
    this.deletionPanelSession += 1;
    this.deletionPanel = null;
  }

  private stopDeletionPoll(): void {
    if (this.deletionPollTimer !== null) {
      clearTimeout(this.deletionPollTimer);
      this.deletionPollTimer = null;
    }
  }

  /**
   * Reloads the open panel after DELETION_POLL_INTERVAL_MS while its
   * deletion is stopping. Stops on a terminal state, when the panel closes
   * and when the page is removed.
   */
  private scheduleDeletionPoll(): void {
    this.stopDeletionPoll();
    const session = this.deletionPanelSession;
    if (!this.deletionPanelCurrent(session)) return;
    if (this.deletionPanel?.deletion?.state !== 'stopping') return;
    this.deletionPollTimer = setTimeout(() => {
      this.deletionPollTimer = null;
      if (this.deletionPanelCurrent(session)) void this.refreshDeletionPanel(true);
    }, DELETION_POLL_INTERVAL_MS);
  }

  /**
   * Reloads the open deletion panel from GET /api/v1/users/{id}/deletion.
   * quiet (a poll) keeps the buttons as they are. When the deletion turns
   * completed, the users list is reloaded. A failed load shows the error
   * and stops the poll; Refresh tries again and resumes it.
   */
  private async refreshDeletionPanel(quiet = false): Promise<void> {
    const panel = this.deletionPanel;
    if (!panel) return;
    const session = this.deletionPanelSession;
    if (!quiet) this.deletionPanel = { ...panel, loading: true, error: null };
    let next: DeletionPanel;
    let loaded = false;
    try {
      const res = await apiFetch(`/api/v1/users/${panel.user.id}/deletion`, {
        suppressAccessDeniedToast: true,
      });
      const body: unknown = await res.json().catch(() => null);
      const deletion = res.ok ? parseUserDeletion(body) : null;
      loaded = deletion !== null;
      next = deletion
        ? { ...panel, deletion, loading: false, error: null }
        : { ...panel, loading: false, error: DELETION_STATUS_UNAVAILABLE };
    } catch {
      next = { ...panel, loading: false, error: DELETION_STATUS_UNAVAILABLE };
    }
    if (!this.deletionPanelCurrent(session)) return;
    this.deletionPanel = next;
    if (panel.deletion?.state !== 'completed' && next.deletion?.state === 'completed') {
      this.reloadUsersPage();
    }
    if (loaded) {
      this.scheduleDeletionPoll();
    } else {
      this.stopDeletionPoll();
    }
  }

  /**
   * Asks the hub to retry the deletion: a repeated force request joins
   * the deletion in progress and retries its agents. A 204, or an error
   * (a deletion that completed since the panel loaded answers 404), is
   * followed by a reload of the panel, which then shows what the hub
   * reports; the error stays shown unless the deletion is completed.
   */
  private async retryDeletion(): Promise<void> {
    const panel = this.deletionPanel;
    if (!panel) return;
    const session = this.deletionPanelSession;
    this.deletionPanel = { ...panel, loading: true, error: null };
    const slugs = new Map<string, string>(
      (panel.deletion?.agents ?? []).map((a): [string, string] => [a.id, a.slug])
    );
    let retryError: string | null = null;
    try {
      const deletion = await this.requestForceDelete(panel.user, slugs);
      if (!this.deletionPanelCurrent(session)) return;
      if (deletion) {
        this.deletionPanel = { ...panel, deletion, loading: false, error: null };
        this.scheduleDeletionPoll();
        return;
      }
    } catch (err) {
      retryError = err instanceof Error ? err.message : 'Retry failed';
    }
    if (!this.deletionPanelCurrent(session)) return;
    await this.refreshDeletionPanel(true);
    const latest = this.deletionPanel;
    if (
      retryError &&
      latest &&
      this.deletionPanelCurrent(session) &&
      latest.deletion?.state !== 'completed'
    ) {
      this.deletionPanel = { ...latest, error: retryError };
    }
  }

  /**
   * Fetches what blocks deleting the dialog's user and shows it in the
   * dialog, if that same dialog is open. A failed lookup shows nothing:
   * the delete itself refuses and lists the blockers.
   */
  private async loadDeleteBlockers(confirm: ConfirmAction): Promise<void> {
    let blockers: UserDeleteBlockers | null = null;
    try {
      const res = await apiFetch(`/api/v1/users/${confirm.user.id}/delete-blockers`);
      if (res.ok) blockers = parseUserDeleteBlockers(await res.json());
    } catch {
      blockers = null;
    }
    if (!blockers || this.confirmAction !== confirm || this.actionInProgress) return;
    this.confirmAction = { ...confirm, blockers };
  }

  private async executeConfirmedAction(): Promise<void> {
    const current = this.confirmAction;
    if (!current) return;
    this.actionInProgress = true;
    try {
      await current.action();
    } catch (err) {
      this.showFeedback('danger', err instanceof Error ? err.message : 'Action failed');
    } finally {
      this.actionInProgress = false;
      if (this.confirmAction === current) this.confirmAction = null;
    }
  }

  /**
   * Shows the action feedback alert. The alert closes itself: every
   * variant except `warning` after 5 seconds (the alert's `duration`); a
   * warning (for example, sign-in for an invited email will be refused)
   * stays until the admin closes it or another notice replaces it. Each
   * notice renders a fresh alert element (see render), so an earlier
   * notice's timer cannot close a newer one.
   */
  private showFeedback(variant: FeedbackVariant, message: string): void {
    this.actionFeedback = { variant, message };
  }

  /**
   * Renders one feedback notice. keyed() gives each notice its own alert
   * element, and with it its own auto-close timer, so an earlier notice
   * cannot hide a newer one.
   */
  private renderFeedbackAlert(feedback: { message: string; variant: FeedbackVariant }) {
    return keyed(
      feedback,
      html`
        <sl-alert
          class="feedback-alert"
          variant=${feedback.variant}
          open
          closable
          .duration=${feedback.variant === 'warning' ? Infinity : FEEDBACK_AUTO_CLOSE_MS}
          @sl-after-hide=${(): void => {
            // Clear only this notice, never a newer one that replaced it.
            if (this.actionFeedback === feedback) this.actionFeedback = null;
          }}
        >
          <sl-icon
            slot="icon"
            name=${feedback.variant === 'success'
              ? 'check-circle'
              : feedback.variant === 'primary'
                ? 'info-circle'
                : 'exclamation-triangle'}
          ></sl-icon>
          ${feedback.message}
        </sl-alert>
      `
    );
  }

  private isSelf(user: AdminUser): boolean {
    return !!this.currentUserId && user.id === this.currentUserId;
  }

  private formatRelativeTime(dateString: string | undefined): string {
    if (!dateString || Number.isNaN(new Date(dateString).getTime())) return 'Never';
    return formatRelative(dateString);
  }

  private getInitials(name: string): string {
    return name
      .split(/\s+/)
      .map((w) => w[0])
      .join('')
      .toUpperCase()
      .slice(0, 2);
  }

  private toggleSort(field: SortField): void {
    if (this.sortField === field) {
      this.sortDir = this.sortDir === 'asc' ? 'desc' : 'asc';
    } else {
      this.sortField = field;
      this.sortDir = field === 'name' ? 'asc' : 'desc';
    }
    // Reset pagination and re-fetch with new sort applied server-side
    this.currentPage = 1;
    this.cursorHistory = [];
    this.nextCursor = null;
    void this.loadUsers();
  }

  private sortIndicator(field: SortField): string {
    return this.sortField === field ? (this.sortDir === 'asc' ? '▲' : '▼') : '▲';
  }

  /** True when the role filter applies to the loaded list (never for Status: Invited). */
  private get roleFilterActive(): boolean {
    return this.roleFilter !== 'all' && this.statusFilter !== 'invited';
  }

  /** True when there is more than one page, judged from the cursors as well as the total. */
  private get hasMultiplePages(): boolean {
    return this.totalCount > PAGE_SIZE || this.currentPage > 1 || !!this.nextCursor;
  }

  /** Count shown in the toolbar. */
  private get displayedCount(): string {
    return `${this.totalCount} user${this.totalCount !== 1 ? 's' : ''}`;
  }

  private get totalPages(): number {
    return Math.max(1, Math.ceil(this.totalCount / PAGE_SIZE));
  }

  private get rangeStart(): number {
    return (this.currentPage - 1) * PAGE_SIZE + 1;
  }

  private get rangeEnd(): number {
    return Math.min(this.currentPage * PAGE_SIZE, this.totalCount);
  }

  private setStatusFilter(filter: StatusFilter): void {
    if (this.statusFilter === filter) return;
    this.statusFilter = filter;
    // Invited users have no role, so a role filter cannot apply to them.
    if (filter === 'invited') this.roleFilter = 'all';
    this.resetPagingAndReload();
  }

  private setRoleFilter(filter: RoleFilter): void {
    if (this.roleFilter === filter) return;
    this.roleFilter = filter;
    this.resetPagingAndReload();
  }

  private resetPagingAndReload(): void {
    this.currentPage = 1;
    this.cursorHistory = [];
    this.nextCursor = null;
    void this.loadUsers();
  }

  // ==================== Invite Codes Tab ====================

  private async loadInvites(): Promise<void> {
    if (!this.canInviteUsers) return;
    this.invitesLoading = true;
    try {
      const response = await apiFetch('/api/v1/admin/invites');
      if (!response.ok) {
        throw new Error(await extractApiError(response, `HTTP ${response.status}`));
      }
      const data = (await response.json()) as {
        items?: InviteCodeEntry[];
        totalCount?: number;
      } | null;
      this.invites = data?.items || [];
      this.invitesTotalCount = data?.totalCount ?? 0;
    } catch (err) {
      this.showFeedback('danger', err instanceof Error ? err.message : 'Failed to load invites');
    } finally {
      this.invitesLoading = false;
    }
  }

  private getInviteStatus(invite: InviteCodeEntry): string {
    if (invite.revoked) return 'revoked';
    if (new Date() > new Date(invite.expiresAt)) return 'expired';
    if (invite.maxUses > 0 && invite.useCount >= invite.maxUses) return 'exhausted';
    return 'active';
  }

  private async createInvite(): Promise<void> {
    this.createInviteInProgress = true;
    try {
      const body: Record<string, unknown> = {
        expiresIn: this.createInviteExpiry,
        maxUses: this.createInviteMaxUses,
        note: this.createInviteNote,
      };
      const response = await apiFetch('/api/v1/admin/invites', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(body),
      });
      if (!response.ok) {
        throw new Error(await extractApiError(response, `HTTP ${response.status}`));
      }
      const result = (await response.json()) as InviteCreateResult;
      this.createdInviteResult = result;
      this.showCreateInviteDialog = false;
      this.createInviteExpiry = '1h';
      this.createInviteMaxUses = 1;
      this.createInviteNote = '';
      void this.loadInvites();
    } catch (err) {
      this.showFeedback('danger', err instanceof Error ? err.message : 'Failed to create invite');
    } finally {
      this.createInviteInProgress = false;
    }
  }

  private async revokeInvite(id: string): Promise<void> {
    try {
      const response = await apiFetch(`/api/v1/admin/invites/${encodeURIComponent(id)}/revoke`, {
        method: 'POST',
      });
      if (!response.ok) {
        throw new Error(await extractApiError(response, `HTTP ${response.status}`));
      }
      this.showFeedback('success', 'Invite code revoked.');
      void this.loadInvites();
    } catch (err) {
      this.showFeedback('danger', err instanceof Error ? err.message : 'Failed to revoke invite');
    }
  }

  private async deleteInvite(id: string): Promise<void> {
    try {
      const response = await apiFetch(`/api/v1/admin/invites/${encodeURIComponent(id)}`, {
        method: 'DELETE',
      });
      if (!response.ok) {
        throw new Error(await extractApiError(response, `HTTP ${response.status}`));
      }
      this.showFeedback('success', 'Invite code deleted.');
      void this.loadInvites();
    } catch (err) {
      this.showFeedback('danger', err instanceof Error ? err.message : 'Failed to delete invite');
    }
  }

  private async copyInviteLink(): Promise<void> {
    if (!this.createdInviteResult) return;
    const url = this.createdInviteResult.inviteUrl;
    if (!(await copyToClipboard(url)) && !this.copyViaSelection(url)) {
      showCopyFailedToast();
      return;
    }
    this.inviteCopied = true;
    setTimeout(() => {
      this.inviteCopied = false;
    }, 2000);
  }

  /**
   * Fallback copy through a temporary input and execCommand, for browsers
   * without the Clipboard API. Returns whether the browser reported a copy.
   */
  private copyViaSelection(text: string): boolean {
    const input = document.createElement('input');
    input.value = text;
    document.body.appendChild(input);
    input.select();
    let ok: boolean;
    try {
      ok = typeof document.execCommand === 'function' && document.execCommand('copy');
    } catch {
      ok = false;
    }
    document.body.removeChild(input);
    return ok;
  }

  // ==================== Render Methods ====================

  override render() {
    const showMultiIdentity = multiIdentityEnabled();
    const activeTab: AdminTab =
      this.activeTab === 'invites' && this.canInviteUsers
        ? 'invites'
        : this.activeTab === 'merges' && showMultiIdentity && this.canUpdateUsers
          ? 'merges'
          : 'users';

    return html`
      <div class="header">
        <h1>Users</h1>
      </div>

      ${this.actionFeedback ? this.renderFeedbackAlert(this.actionFeedback) : nothing}

      <div class="tabs" role="tablist">
        <button
          role="tab"
          aria-selected=${activeTab === 'users'}
          aria-controls="panel-users"
          class="tab-btn ${activeTab === 'users' ? 'active' : ''}"
          @click=${() => {
            this.activeTab = 'users';
          }}
        >
          Users ${!this.loading ? `(${this.totalCount})` : ''}
        </button>
        ${this.canInviteUsers
          ? html`
              <button
                role="tab"
                aria-selected=${activeTab === 'invites'}
                aria-controls="panel-invites"
                class="tab-btn ${activeTab === 'invites' ? 'active' : ''}"
                @click=${() => {
                  this.activeTab = 'invites';
                  void this.loadInvites();
                }}
              >
                Invite Codes ${this.invitesTotalCount > 0 ? `(${this.invitesTotalCount})` : ''}
              </button>
            `
          : nothing}
        ${showMultiIdentity && this.canUpdateUsers
          ? html`
              <button
                role="tab"
                data-testid="merge-history-tab"
                aria-selected=${activeTab === 'merges'}
                aria-controls="panel-merges"
                class="tab-btn ${activeTab === 'merges' ? 'active' : ''}"
                @click=${() => {
                  this.activeTab = 'merges';
                  void this.loadMerges();
                }}
              >
                Merge History ${this.mergesTotalCount > 0 ? `(${this.mergesTotalCount})` : ''}
              </button>
            `
          : nothing}
      </div>

      ${activeTab === 'users'
        ? this.loading
          ? this.renderLoading()
          : this.error
            ? this.renderError()
            : this.renderUsers()
        : activeTab === 'invites'
          ? this.renderInvitesTab()
          : this.renderMergesTab()}
      ${this.renderConfirmDialog()} ${this.renderDeletionPanel()}
      ${this.canInviteUsers
        ? html`
            <scion-invite-users-dialog
              ?open=${this.showInviteDialog}
              .mode=${this.inviteDialogMode}
              ?canReadUsers=${this.canReadUsers}
              @invite-dialog-close=${() => {
                this.showInviteDialog = false;
              }}
              @invite-completed=${(e: CustomEvent<InviteCompletedDetail>) => {
                if (e.detail.feedback) {
                  this.showFeedback(e.detail.feedback.variant, e.detail.feedback.message);
                }
                if (e.detail.reload) {
                  void this.loadUsers(
                    this.currentPage > 1
                      ? this.cursorHistory[this.cursorHistory.length - 1]
                      : undefined
                  );
                }
              }}
              @invite-feedback=${(e: CustomEvent<InviteFeedbackDetail>) => {
                this.showFeedback(e.detail.variant, e.detail.message);
              }}
            ></scion-invite-users-dialog>
          `
        : nothing}
      ${this.renderCreateInviteDialog()} ${this.renderInviteRevealDialog()}
      ${this.renderViewRolesDialog()}
      ${showMultiIdentity
        ? html`
            <scion-admin-user-identities-dialog
              .user=${this.viewIdentitiesUser}
              ?canUnlink=${this.canUpdateUsers}
              @dialog-close=${() => {
                this.viewIdentitiesUser = null;
              }}
              @admin-identities-changed=${(
                e: CustomEvent<{ userId: string; unlinkedEmail: string }>
              ) => {
                this.showFeedback('success', `Unlinked ${e.detail.unlinkedEmail}.`);
                void this.loadUsers(
                  this.currentPage > 1
                    ? this.cursorHistory[this.cursorHistory.length - 1]
                    : undefined
                );
              }}
            ></scion-admin-user-identities-dialog>
            <scion-admin-user-merge-dialog
              ?open=${this.showMergeDialog}
              .users=${this.users}
              .initialSourceUserId=${this.mergeInitialSourceUserId}
              @dialog-close=${() => {
                this.showMergeDialog = false;
                this.mergeInitialSourceUserId = '';
              }}
              @user-merged=${(
                e: CustomEvent<{
                  result: MergeCommitResponse;
                  sourceEmail: string;
                  targetEmail: string;
                }>
              ) => {
                this.showMergeDialog = false;
                this.mergeInitialSourceUserId = '';
                this.showFeedback(
                  'success',
                  `Merged ${e.detail.sourceEmail} into ${e.detail.targetEmail}.`
                );
                void this.loadUsers(
                  this.currentPage > 1
                    ? this.cursorHistory[this.cursorHistory.length - 1]
                    : undefined
                );
              }}
            ></scion-admin-user-merge-dialog>
          `
        : nothing}
      <scion-security-review-dialog
        ?open=${this.showSecurityReview}
        .detail=${this.securityReviewDetail}
        @security-review-cancel=${() => {
          this.showSecurityReview = false;
          this.securityReviewDetail = null;
        }}
      ></scion-security-review-dialog>
    `;
  }

  private renderLoading() {
    return html`
      <div class="loading-state">
        <sl-spinner></sl-spinner>
        <p>Loading users...</p>
      </div>
    `;
  }

  private renderError() {
    return html`
      <div class="error-state">
        <sl-icon name="exclamation-triangle"></sl-icon>
        <h2>Failed to Load Users</h2>
        <p>There was a problem connecting to the API.</p>
        <div class="error-details">${this.error}</div>
        <sl-button variant="primary" @click=${() => this.loadUsers()}>
          <sl-icon slot="prefix" name="arrow-clockwise"></sl-icon>
          Retry
        </sl-button>
      </div>
    `;
  }

  private renderStatusFilter() {
    const filters: { label: string; value: StatusFilter }[] = [
      { label: 'All', value: 'all' },
      { label: 'Invited', value: 'invited' },
      { label: 'Active', value: 'active' },
      { label: 'Suspended', value: 'suspended' },
    ];
    return html`
      <sl-select
        size="small"
        value=${this.statusFilter}
        @sl-change=${(e: Event) => {
          this.setStatusFilter((e.target as HTMLSelectElement).value as StatusFilter);
        }}
        style="min-width: 8rem"
      >
        ${filters.map((f) => html`<sl-option value=${f.value}>${f.label}</sl-option>`)}
      </sl-select>
    `;
  }

  private renderRoleFilter() {
    const filters: { label: string; value: RoleFilter }[] = [
      { label: 'All roles', value: 'all' },
      ...HUB_ROLE_OPTIONS.map((role) => ({ label: HUB_ROLE_LABELS[role], value: role })),
    ];
    const disabled = this.statusFilter === 'invited';
    return html`
      <sl-select
        class="role-filter"
        size="small"
        value=${this.roleFilter}
        ?disabled=${disabled}
        title=${disabled
          ? 'Invited users are assigned a role at first sign-in'
          : 'Filter by hub role'}
        @sl-change=${(e: Event) => {
          this.setRoleFilter((e.target as HTMLSelectElement).value as RoleFilter);
        }}
        style="min-width: 8rem"
      >
        ${filters.map((f) => html`<sl-option value=${f.value}>${f.label}</sl-option>`)}
      </sl-select>
    `;
  }

  private renderUsers() {
    if (this.users.length === 0 && this.statusFilter === 'all' && this.roleFilter === 'all') {
      return html`
        <div class="empty-state">
          <sl-icon name="people"></sl-icon>
          <h2>No Users Found</h2>
          <p>
            ${this.canInviteUsers
              ? 'There are no users registered in the system. Invite users to get started.'
              : 'There are no users registered in the system.'}
          </p>
          ${this.canInviteUsers
            ? html`
                <sl-button
                  variant="primary"
                  style="margin-top: 1rem"
                  @click=${() => {
                    this.inviteDialogMode = 'invite';
                    this.showInviteDialog = true;
                  }}
                >
                  <sl-icon slot="prefix" name="person-plus"></sl-icon>
                  Invite User
                </sl-button>
              `
            : nothing}
        </div>
      `;
    }

    const hasPagination = this.hasMultiplePages;

    return html`
      <div class="users-toolbar">
        <div class="users-toolbar-left">
          ${this.renderStatusFilter()} ${this.renderRoleFilter()}
          <span class="meta-text user-count">${this.displayedCount}</span>
        </div>
        ${this.canInviteUsers || (multiIdentityEnabled() && this.canMergeUsers)
          ? html`
              <div class="users-toolbar-right">
                ${multiIdentityEnabled() && this.canMergeUsers
                  ? html`
                      <sl-button
                        size="small"
                        variant="default"
                        data-testid="open-merge-users-btn"
                        @click=${() => {
                          this.mergeInitialSourceUserId = '';
                          this.showMergeDialog = true;
                        }}
                      >
                        <sl-icon slot="prefix" name="arrow-left-right"></sl-icon>
                        Merge Users
                      </sl-button>
                    `
                  : nothing}
                ${this.canInviteUsers
                  ? html`
                      <sl-button
                        size="small"
                        variant="default"
                        @click=${() => {
                          this.inviteDialogMode = 'csv';
                          this.showInviteDialog = true;
                        }}
                      >
                        <sl-icon slot="prefix" name="upload"></sl-icon>
                        Import CSV
                      </sl-button>
                      <sl-button
                        size="small"
                        variant="primary"
                        @click=${() => {
                          this.inviteDialogMode = 'invite';
                          this.showInviteDialog = true;
                        }}
                      >
                        <sl-icon slot="prefix" name="person-plus"></sl-icon>
                        Invite User
                      </sl-button>
                    `
                  : nothing}
              </div>
            `
          : nothing}
      </div>

      ${this.users.length === 0
        ? html`
            <div class="empty-state">
              <sl-icon name="people"></sl-icon>
              <h2>No Users Found</h2>
              <p>
                ${hasPagination
                  ? 'No matching users on this page.'
                  : 'No users match the selected filter.'}
              </p>
            </div>
            ${hasPagination ? this.renderPagination() : ''}
          `
        : html`
            <div class="table-container">
              <table>
                <thead>
                  <tr>
                    <th
                      class="sortable ${this.sortField === 'name' ? 'sorted' : ''}"
                      @click=${() => this.toggleSort('name')}
                    >
                      User
                      <span class="sort-indicator">${this.sortIndicator('name')}</span>
                    </th>
                    <th>Role</th>
                    <th>Status</th>
                    <th class="hide-mobile">Last Login</th>
                    <th
                      class="hide-mobile sortable ${this.sortField === 'created' ? 'sorted' : ''}"
                      @click=${() => this.toggleSort('created')}
                    >
                      Created
                      <span class="sort-indicator">${this.sortIndicator('created')}</span>
                    </th>
                    <th class="actions-cell"></th>
                  </tr>
                </thead>
                <tbody>
                  ${this.users.map((user) => this.renderUserRow(user))}
                </tbody>
              </table>
              ${hasPagination ? this.renderPagination() : ''}
            </div>
          `}
    `;
  }

  private renderPagination() {
    return html`
      <div class="pagination">
        <span class="pagination-info">
          Showing ${this.rangeStart}-${this.rangeEnd} of ${this.totalCount}
        </span>
        <div class="pagination-controls">
          <sl-button
            size="small"
            variant="default"
            ?disabled=${this.currentPage <= 1}
            @click=${() => this.goToPrevPage()}
          >
            <sl-icon slot="prefix" name="chevron-left"></sl-icon>
            Previous
          </sl-button>
          <span class="page-indicator">Page ${this.currentPage} of ${this.totalPages}</span>
          <sl-button
            size="small"
            variant="default"
            ?disabled=${!this.nextCursor}
            @click=${() => this.goToNextPage()}
          >
            Next
            <sl-icon slot="suffix" name="chevron-right"></sl-icon>
          </sl-button>
        </div>
      </div>
    `;
  }

  private handleAvatarError(avatarUrl: string): void {
    if (this.failedAvatarUrls.has(avatarUrl)) return;
    const next = new Set(this.failedAvatarUrls);
    next.add(avatarUrl);
    this.failedAvatarUrls = next;
  }

  private renderUserAvatar(user: AdminUser) {
    if (user.status === 'invited') {
      return html`
        <div class="user-avatar invited">
          <sl-icon name="envelope"></sl-icon>
        </div>
      `;
    }
    const avatarUrl = user.avatarUrl;
    const showImage = Boolean(avatarUrl && !this.failedAvatarUrls.has(avatarUrl));
    return html`
      <div class="user-avatar">
        ${showImage && avatarUrl
          ? html`<img
              src="${avatarUrl}"
              alt="${user.displayName}"
              referrerpolicy="no-referrer"
              @error=${(): void => this.handleAvatarError(avatarUrl)}
            />`
          : this.getInitials(user.displayName || user.email)}
      </div>
    `;
  }

  private renderUserRow(user: AdminUser) {
    const self = this.isSelf(user);
    const isInvited = user.status === 'invited';
    return html`
      <tr>
        <td>
          <div class="user-identity">
            ${this.renderUserAvatar(user)}
            <div class="user-info">
              <div class="user-name-row">
                <span class="user-name"
                  >${isInvited ? user.email : user.displayName || user.email}</span
                >
                ${user.scimManaged
                  ? html`
                      <sl-tooltip content="Managed by your identity provider via SCIM">
                        <sl-badge variant="primary" pill data-scim-managed-badge>SCIM</sl-badge>
                      </sl-tooltip>
                    `
                  : nothing}
              </div>
              ${!isInvited && user.displayName
                ? html`<span class="user-email">${user.email}</span>`
                : nothing}
              ${isInvited && user.invitedBy
                ? html`<span class="user-invited-by">Invited by ${user.invitedBy}</span>`
                : nothing}
            </div>
          </div>
        </td>
        <td>
          ${isInvited
            ? html`<span
                class="role-pending"
                title="The hub default role is applied at first sign-in"
                >Assigned at sign-in</span
              >`
            : html`<span class="role-badge ${user.role}">${user.role}</span>`}
        </td>
        <td>
          <span class="status-badge ${user.status}">${user.status}</span>
        </td>
        <td class="hide-mobile">
          <span class="meta-text"
            >${isInvited ? '—' : this.formatRelativeTime(user.lastLogin)}</span
          >
        </td>
        <td class="hide-mobile">
          <span class="meta-text">${this.formatRelativeTime(user.created)}</span>
        </td>
        <td class="actions-cell">${this.renderUserActions(user, self)}</td>
      </tr>
    `;
  }

  private renderRolesMenuItem(user: AdminUser) {
    return html`
      <sl-menu-item
        @click=${() => {
          this.viewRolesActiveTab = 'roles';
          this.viewRolesUser = user;
        }}
      >
        <sl-icon slot="prefix" name="shield"></sl-icon>
        Roles
      </sl-menu-item>
    `;
  }

  private renderIdentitiesMenuItem(user: AdminUser) {
    return html`
      <sl-menu-item
        data-testid="view-identities-menu-item"
        @click=${() => {
          this.viewIdentitiesUser = user;
        }}
      >
        <sl-icon slot="prefix" name="link-45deg"></sl-icon>
        Linked Identities
      </sl-menu-item>
    `;
  }

  private renderMergeMenuItem(user: AdminUser) {
    return html`
      <sl-menu-item
        data-testid="merge-user-menu-item"
        @click=${() => {
          this.mergeInitialSourceUserId = user.id;
          this.showMergeDialog = true;
        }}
      >
        <sl-icon slot="prefix" name="arrow-left-right"></sl-icon>
        Merge into another user…
      </sl-menu-item>
    `;
  }

  private renderUserActions(user: AdminUser, self = false) {
    const canViewRoles = this.canReadRoleBindings;
    const canViewIdentities = multiIdentityEnabled() && this.canUpdateUsers;
    const canMergeThisUser =
      multiIdentityEnabled() &&
      this.canMergeUsers &&
      !self &&
      (user.status === 'active' || user.status === 'invited');

    if (self) {
      if (!canViewRoles && !canViewIdentities) return nothing;
      return html`
        <sl-dropdown placement="bottom-end" hoist>
          <sl-button slot="trigger" size="small" variant="text" caret>
            <sl-icon name="three-dots-vertical"></sl-icon>
          </sl-button>
          <sl-menu>
            ${canViewRoles ? this.renderRolesMenuItem(user) : nothing}
            ${canViewIdentities ? this.renderIdentitiesMenuItem(user) : nothing}
          </sl-menu>
        </sl-dropdown>
      `;
    }

    const caps = user._capabilities;
    const canPromote = can(caps, 'promote');
    const canSuspend = can(caps, 'suspend');
    const canDelete = can(caps, 'delete');

    if (user.status === 'invited') {
      // Invited users: Roles (when role_binding.read), Linked Identities, Merge, and Remove (requires delete
      // capability). No Change role: the role is assigned at first sign-in (PATCH role → 409).
      const hasInspectOrMerge = canViewRoles || canViewIdentities || canMergeThisUser;
      if (!hasInspectOrMerge && !canDelete) return nothing;
      return html`
        <sl-dropdown placement="bottom-end" hoist>
          <sl-button slot="trigger" size="small" variant="text" caret>
            <sl-icon name="three-dots-vertical"></sl-icon>
          </sl-button>
          <sl-menu>
            ${canViewRoles ? this.renderRolesMenuItem(user) : nothing}
            ${canViewIdentities ? this.renderIdentitiesMenuItem(user) : nothing}
            ${canMergeThisUser ? this.renderMergeMenuItem(user) : nothing}
            ${hasInspectOrMerge && canDelete ? html`<sl-divider></sl-divider>` : nothing}
            ${canDelete
              ? html`<sl-menu-item class="menu-item-danger" @click=${() => this.promptDelete(user)}>
                  <sl-icon slot="prefix" name="trash"></sl-icon>
                  Remove
                </sl-menu-item>`
              : nothing}
          </sl-menu>
        </sl-dropdown>
      `;
    }

    if (user.status === 'deleting') {
      // A forced deletion is in progress: Roles (when role_binding.read) and deletion status (requires delete).
      if (!canViewRoles && !canDelete) return nothing;
      return html`
        <sl-dropdown placement="bottom-end" hoist>
          <sl-button slot="trigger" size="small" variant="text" caret>
            <sl-icon name="three-dots-vertical"></sl-icon>
          </sl-button>
          <sl-menu>
            ${canViewRoles ? this.renderRolesMenuItem(user) : nothing}
            ${canViewRoles && canDelete ? html`<sl-divider></sl-divider>` : nothing}
            ${canDelete
              ? html`<sl-menu-item
                  class="menu-item-deletion"
                  @click=${() => void this.openDeletionPanel(user)}
                >
                  <sl-icon slot="prefix" name="hourglass-split"></sl-icon>
                  Deletion status
                </sl-menu-item>`
              : nothing}
          </sl-menu>
        </sl-dropdown>
      `;
    }

    if (user.status === 'suspended') {
      // Suspended users: Roles, Linked Identities, Reactivate, Delete
      const hasInspect = canViewRoles || canViewIdentities;
      if (!hasInspect && !canSuspend && !canDelete) return nothing;
      return html`
        <sl-dropdown placement="bottom-end" hoist>
          <sl-button slot="trigger" size="small" variant="text" caret>
            <sl-icon name="three-dots-vertical"></sl-icon>
          </sl-button>
          <sl-menu>
            ${canViewRoles ? this.renderRolesMenuItem(user) : nothing}
            ${canViewIdentities ? this.renderIdentitiesMenuItem(user) : nothing}
            ${hasInspect && (canSuspend || canDelete) ? html`<sl-divider></sl-divider>` : nothing}
            ${canSuspend
              ? this.isReactivateBlockedByScim(user)
                ? html`<sl-tooltip
                    content="Managed by SCIM. Reactivate this user in your identity provider."
                  >
                    <sl-menu-item disabled data-scim-reactivate-disabled>
                      <sl-icon slot="prefix" name="check-circle"></sl-icon>
                      Reactivate
                    </sl-menu-item>
                  </sl-tooltip>`
                : html`<sl-menu-item @click=${() => this.promptToggleSuspend(user)}>
                    <sl-icon slot="prefix" name="check-circle"></sl-icon>
                    Reactivate
                  </sl-menu-item>`
              : nothing}
            ${canSuspend && canDelete ? html`<sl-divider></sl-divider>` : nothing}
            ${canDelete
              ? html`<sl-menu-item class="menu-item-danger" @click=${() => this.promptDelete(user)}>
                  <sl-icon slot="prefix" name="trash"></sl-icon>
                  Delete
                </sl-menu-item>`
              : nothing}
          </sl-menu>
        </sl-dropdown>
      `;
    }

    // Active users: Roles, Linked Identities, Merge, Change role, Suspend, Delete
    const hasInspectOrMerge = canViewRoles || canViewIdentities || canMergeThisUser;
    const hasOtherActions = canPromote || canSuspend || canDelete;
    if (!hasInspectOrMerge && !hasOtherActions) return nothing;
    return html`
      <sl-dropdown placement="bottom-end" hoist>
        <sl-button slot="trigger" size="small" variant="text" caret>
          <sl-icon name="three-dots-vertical"></sl-icon>
        </sl-button>
        <sl-menu>
          ${canViewRoles ? this.renderRolesMenuItem(user) : nothing}
          ${canViewIdentities ? this.renderIdentitiesMenuItem(user) : nothing}
          ${canMergeThisUser ? this.renderMergeMenuItem(user) : nothing}
          ${hasInspectOrMerge && hasOtherActions ? html`<sl-divider></sl-divider>` : nothing}
          ${canPromote ? this.renderChangeRoleMenu(user) : nothing}
          ${canSuspend
            ? html`${canPromote ? html`<sl-divider></sl-divider>` : nothing}
                <sl-menu-item @click=${() => this.promptToggleSuspend(user)}>
                  <sl-icon slot="prefix" name="slash-circle"></sl-icon>
                  Suspend
                </sl-menu-item>
                <sl-menu-item @click=${() => this.promptRevokeSession(user)}>
                  <sl-icon slot="prefix" name="door-open"></sl-icon>
                  Revoke Sessions
                </sl-menu-item>`
            : nothing}
          ${canDelete
            ? html`${canPromote || canSuspend ? html`<sl-divider></sl-divider>` : nothing}
                <sl-menu-item class="menu-item-danger" @click=${() => this.promptDelete(user)}>
                  <sl-icon slot="prefix" name="trash"></sl-icon>
                  Delete
                </sl-menu-item>`
            : nothing}
        </sl-menu>
      </sl-dropdown>
    `;
  }

  private renderConfirmDialog() {
    const action = this.confirmAction;
    if (!action) return nothing;
    const forceLabel = action.forceConfirm
      ? forceDeleteConfirmLabel(action.blockers)
      : 'Force delete';
    const forceAgents = action.blockers?.agents.length ?? 0;
    const userLabel = action.user.displayName || action.user.email;
    return html`
      <sl-dialog
        label=${action.title}
        open
        @sl-request-close=${() => {
          if (!this.actionInProgress) this.confirmAction = null;
        }}
      >
        <div class="confirm-body">
          <div class="confirm-user">
            ${this.renderUserAvatar(action.user)}
            <div class="user-info">
              <span class="user-name">${action.user.displayName || action.user.email}</span>
              <span class="user-email">${action.user.email}</span>
            </div>
          </div>
          ${hasDeleteBlockers(action.blockers)
            ? this.renderDeleteBlockers(action.blockers)
            : html`<p>${action.message}</p>`}
          ${action.forceConfirm
            ? html`<sl-alert class="force-delete-confirm" variant="danger" open>
                Force delete ends the access of ${userLabel} at once, stops ${forceAgents} of their
                agents, then deletes the user. This cannot be undone.
              </sl-alert>`
            : nothing}
        </div>
        <sl-button
          slot="footer"
          variant="default"
          ?disabled=${this.actionInProgress}
          @click=${() => {
            this.confirmAction = null;
          }}
          >Cancel</sl-button
        >
        ${hasDeleteBlockers(action.blockers) && this.forceDeleteEnabled()
          ? html`<sl-button
              slot="footer"
              class="force-delete-button"
              variant="danger"
              ?outline=${!action.forceConfirm}
              ?loading=${this.actionInProgress}
              @click=${() => this.onForceDeleteClick()}
              >${forceLabel}</sl-button
            >`
          : nothing}
        <sl-button
          slot="footer"
          variant=${action.variant}
          ?loading=${this.actionInProgress}
          ?disabled=${hasDeleteBlockers(action.blockers)}
          @click=${() => this.executeConfirmedAction()}
          >${action.confirmLabel}</sl-button
        >
      </sl-dialog>
    `;
  }

  /** The forced deletion panel: state, counts and each agent's outcome. */
  private renderDeletionPanel() {
    const panel = this.deletionPanel;
    if (!panel) return nothing;
    const d = panel.deletion;
    const stopping = d?.state === 'stopping';
    return html`
      <sl-dialog
        label="User deletion"
        class="deletion-panel"
        open
        @sl-request-close=${() => {
          this.closeDeletionPanel();
        }}
      >
        <div class="confirm-body">
          <div class="user-info">
            <span class="user-name">${panel.user.displayName || panel.user.email}</span>
            <span class="user-email">${panel.user.email}</span>
          </div>
          ${panel.error
            ? html`<p class="deletion-error failed" role="alert">${panel.error}</p>`
            : nothing}
          ${d
            ? html`
                <p class="deletion-summary">
                  ${stopping
                    ? 'Deleting: the user cannot sign in, and is removed once every agent below has stopped or been removed.'
                    : 'Deleted.'}
                </p>
                <p class="deletion-counts">
                  Stopped ${d.counts.stopped} · Removed (stop not confirmed) ${d.counts.removed} ·
                  Failed ${d.counts.failed} · Stopping ${d.counts.stopping} · Waiting
                  ${d.counts.pending}
                </p>
                ${d.lastError
                  ? html`<p class="deletion-error failed" role="alert">${d.lastError}</p>`
                  : nothing}
                ${d.agents.length > 0
                  ? html`<ul class="deletion-agents">
                      ${d.agents.map(
                        (a) => html`
                          <li>
                            <a href="/agents/${a.id}">${a.slug || a.id}</a>
                            <span class="deletion-outcome ${a.outcome}"
                              >${USER_DELETION_OUTCOME_LABELS[a.outcome] ?? a.outcome}</span
                            >
                            ${a.lastError
                              ? html`<span class="deletion-error ${a.outcome}"
                                  >— ${a.lastError}</span
                                >`
                              : nothing}
                          </li>
                        `
                      )}
                    </ul>`
                  : nothing}
                ${stopping && d.counts.failed > 0
                  ? html`<p class="deletion-help">
                      An agent whose Runtime Broker is gone stays failed until you delete it with
                      force from its page; it is then reported as removed.
                    </p>`
                  : nothing}
              `
            : nothing}
        </div>
        <sl-button
          slot="footer"
          variant="default"
          @click=${() => {
            this.closeDeletionPanel();
          }}
          >Close</sl-button
        >
        <sl-button
          slot="footer"
          variant="default"
          ?loading=${panel.loading}
          @click=${() => void this.refreshDeletionPanel()}
          >Refresh</sl-button
        >
        ${stopping
          ? html`<sl-button
              slot="footer"
              class="retry-deletion-button"
              variant="primary"
              ?loading=${panel.loading}
              @click=${() => void this.retryDeletion()}
            >
              <sl-icon slot="prefix" name="arrow-clockwise"></sl-icon>
              Retry
            </sl-button>`
          : nothing}
      </sl-dialog>
    `;
  }

  /** Lists what blocks a user delete inside the confirm dialog. */
  private renderDeleteBlockers(blockers: UserDeleteBlockers): TemplateResult {
    return html`
      <div class="delete-blockers">
        <p>
          This user cannot be deleted while these exist. Delete these agents first, including agents
          started by them; the user's delegations end with them.
        </p>
        ${this.forceDeleteEnabled()
          ? html`<p class="force-delete-help">
              Force delete ends this user's access at once (sign-in, roles, tokens, delegations),
              stops these agents, and removes the user once every agent has stopped. It needs
              permission to delete each of these agents.
            </p>`
          : nothing}
        ${blockers.agents.length > 0
          ? html`
              <div class="delete-blockers-heading">Agents</div>
              <ul class="delete-blockers-agents">
                ${blockers.agents.map(
                  (a) => html`
                    <li>
                      <a href="/agents/${a.id}">${a.slug || a.id}</a>
                      ${a.deletionState
                        ? html`<span class="delete-blockers-state"
                            >(delete ${a.deletionState})</span
                          >`
                        : nothing}
                    </li>
                  `
                )}
              </ul>
            `
          : nothing}
        ${blockers.edges.length > 0
          ? html`
              <div class="delete-blockers-heading">Active delegations</div>
              <ul class="delete-blockers-edges">
                ${blockers.edges.map(
                  (e) => html`
                    <li>
                      ${e.delegateType === 'agent'
                        ? html`to agent <a href="/agents/${e.delegateId}">${e.delegateId}</a>`
                        : html`to ${e.delegateType} ${e.delegateId}`}
                      ${e.scopeId ? html`in ${e.scopeType} ${e.scopeId}` : nothing}
                    </li>
                  `
                )}
              </ul>
            `
          : nothing}
        ${blockers.truncated
          ? html`<p class="delete-blockers-more">More are not shown.</p>`
          : nothing}
      </div>
    `;
  }

  // ==================== Merge History Tab Rendering ====================

  private renderMergesTab() {
    if (this.mergesLoading) {
      return html`
        <div class="loading-state">
          <sl-spinner></sl-spinner>
          <p>Loading merge history...</p>
        </div>
      `;
    }

    if (this.mergesError) {
      return html`
        <div class="error-state">
          <sl-icon name="exclamation-triangle"></sl-icon>
          <h2>Failed to Load Merge History</h2>
          <div class="error-details">${this.mergesError}</div>
          <sl-button variant="primary" @click=${() => void this.loadMerges()}>
            <sl-icon slot="prefix" name="arrow-clockwise"></sl-icon>
            Retry
          </sl-button>
        </div>
      `;
    }

    if (this.merges.length === 0) {
      return html`
        <div class="empty-state" data-testid="merge-history-empty">
          <sl-icon name="clock-history"></sl-icon>
          <h2>No Completed Merges</h2>
          <p>Duplicate-user merges will appear here once committed.</p>
        </div>
      `;
    }

    return html`
      <div class="table-container" data-testid="merge-history-table">
        <table>
          <thead>
            <tr>
              <th>Source Account</th>
              <th>Target Profile</th>
              <th>Mode</th>
              <th>Status</th>
              <th class="hide-mobile">Merged</th>
            </tr>
          </thead>
          <tbody>
            ${this.merges.map(
              (m) => html`
                <tr>
                  <td>${m.sourceEmailSnapshot || m.sourceUserId}</td>
                  <td>${m.targetEmailSnapshot || m.targetUserId}</td>
                  <td>
                    <sl-badge variant=${m.mode === 'admin' ? 'primary' : 'neutral'} pill>
                      ${m.mode === 'admin' ? 'Admin' : 'Self-service'}
                    </sl-badge>
                  </td>
                  <td>
                    <span class="status-badge ${m.status}">${m.status}</span>
                  </td>
                  <td class="hide-mobile">
                    <span class="meta-text">${this.formatRelativeTime(m.mergedAt)}</span>
                  </td>
                </tr>
              `
            )}
          </tbody>
        </table>
      </div>
    `;
  }

  // ==================== Invite Codes Tab Rendering ====================

  private renderInvitesTab() {
    if (this.invitesLoading) {
      return html`
        <div class="loading-state">
          <sl-spinner></sl-spinner>
          <p>Loading invite codes...</p>
        </div>
      `;
    }

    return html`
      <div class="invites-header">
        <span>${this.invitesTotalCount} invite code${this.invitesTotalCount !== 1 ? 's' : ''}</span>
        <sl-button
          size="small"
          variant="primary"
          @click=${() => {
            this.showCreateInviteDialog = true;
          }}
        >
          <sl-icon slot="prefix" name="plus-lg"></sl-icon>
          Create Invite Code
        </sl-button>
      </div>

      ${this.invites.length === 0
        ? html`
            <div class="empty-state">
              <sl-icon name="envelope-open"></sl-icon>
              <h2>No Invite Codes</h2>
              <p>Create invite codes to allow new users to join the hub.</p>
            </div>
          `
        : html`
            <div class="table-container">
              <table>
                <thead>
                  <tr>
                    <th>Code</th>
                    <th>Status</th>
                    <th>Uses</th>
                    <th class="hide-mobile">Expires</th>
                    <th class="hide-mobile">Note</th>
                    <th class="actions-cell"></th>
                  </tr>
                </thead>
                <tbody>
                  ${this.invites.map((invite) => this.renderInviteRow(invite))}
                </tbody>
              </table>
            </div>
          `}
    `;
  }

  private renderInviteRow(invite: InviteCodeEntry) {
    const status = this.getInviteStatus(invite);
    const uses = invite.maxUses > 0 ? `${invite.useCount}/${invite.maxUses}` : `${invite.useCount}`;
    return html`
      <tr>
        <td>
          <code style="font-size: 0.8125rem">${invite.codePrefix}...</code>
        </td>
        <td>
          <span class="invite-status ${status}">${status}</span>
        </td>
        <td><span class="meta-text">${uses}</span></td>
        <td class="hide-mobile">
          <span class="meta-text">${this.formatRelativeTime(invite.expiresAt)}</span>
        </td>
        <td class="hide-mobile">
          <span class="meta-text">${invite.note || '-'}</span>
        </td>
        <td class="actions-cell">
          <sl-dropdown placement="bottom-end" hoist>
            <sl-button slot="trigger" size="small" variant="text" caret>
              <sl-icon name="three-dots-vertical"></sl-icon>
            </sl-button>
            <sl-menu>
              ${status === 'active'
                ? html`<sl-menu-item @click=${() => this.revokeInvite(invite.id)}>
                      <sl-icon slot="prefix" name="slash-circle"></sl-icon>
                      Revoke
                    </sl-menu-item>
                    <sl-divider></sl-divider>`
                : nothing}
              <sl-menu-item class="menu-item-danger" @click=${() => this.deleteInvite(invite.id)}>
                <sl-icon slot="prefix" name="trash"></sl-icon>
                Delete
              </sl-menu-item>
            </sl-menu>
          </sl-dropdown>
        </td>
      </tr>
    `;
  }

  private renderCreateInviteDialog() {
    if (!this.showCreateInviteDialog) return nothing;
    return html`
      <sl-dialog
        label="Create Invite Code"
        open
        @sl-request-close=${() => {
          if (!this.createInviteInProgress) this.showCreateInviteDialog = false;
        }}
      >
        <div class="create-invite-form">
          <sl-select
            label="Expiration"
            .value=${this.createInviteExpiry}
            @sl-change=${(e: Event) => {
              this.createInviteExpiry = (e.target as HTMLSelectElement).value;
            }}
          >
            ${EXPIRY_PRESETS.map((p) => html` <sl-option value=${p.value}>${p.label}</sl-option> `)}
          </sl-select>
          <sl-select
            label="Max uses"
            .value=${String(this.createInviteMaxUses)}
            @sl-change=${(e: Event) => {
              this.createInviteMaxUses = parseInt((e.target as HTMLSelectElement).value, 10);
            }}
          >
            <sl-option value="1">Single use</sl-option>
            <sl-option value="5">5 uses</sl-option>
            <sl-option value="10">10 uses</sl-option>
            <sl-option value="25">25 uses</sl-option>
            <sl-option value="0">Unlimited</sl-option>
          </sl-select>
          <sl-input
            label="Note (optional)"
            placeholder="e.g., Workshop, new team member"
            .value=${this.createInviteNote}
            @sl-input=${(e: Event) => {
              this.createInviteNote = (e.target as HTMLInputElement).value;
            }}
          ></sl-input>
        </div>
        <sl-button
          slot="footer"
          variant="default"
          ?disabled=${this.createInviteInProgress}
          @click=${() => {
            this.showCreateInviteDialog = false;
          }}
          >Cancel</sl-button
        >
        <sl-button
          slot="footer"
          variant="primary"
          ?loading=${this.createInviteInProgress}
          @click=${() => this.createInvite()}
          >Create</sl-button
        >
      </sl-dialog>
    `;
  }

  private renderInviteRevealDialog() {
    if (!this.createdInviteResult) return nothing;
    return html`
      <sl-dialog
        label="Invite Created"
        open
        @sl-request-close=${() => {
          this.createdInviteResult = null;
          this.inviteCopied = false;
        }}
      >
        <div class="reveal-code">
          <p style="margin: 0; font-size: 0.875rem">
            Your invite link has been created. Copy it now — it will not be shown again.
          </p>
          <div>
            <label style="font-size: 0.75rem; font-weight: 600; color: var(--scion-text-muted)"
              >Invite Link</label
            >
            <div class="link-display">${this.createdInviteResult.inviteUrl}</div>
          </div>
          <div class="reveal-warning">
            This link will not be shown again. Make sure to copy it before closing.
          </div>
        </div>
        <sl-button
          slot="footer"
          variant="default"
          @click=${() => {
            this.createdInviteResult = null;
            this.inviteCopied = false;
          }}
          >Close</sl-button
        >
        <sl-button slot="footer" variant="primary" @click=${() => this.copyInviteLink()}>
          <sl-icon slot="prefix" name=${this.inviteCopied ? 'check' : 'clipboard'}></sl-icon>
          ${this.inviteCopied ? 'Copied!' : 'Copy Link'}
        </sl-button>
      </sl-dialog>
    `;
  }

  private renderViewRolesDialog() {
    if (!this.viewRolesUser) return nothing;
    const user = this.viewRolesUser;
    const showEffectivePermissions = this.effectivePermissionsEnabled();
    return html`
      <sl-dialog
        class="roles-dialog"
        label="Roles — ${user.displayName || user.email}"
        open
        style="--width: 48rem;"
        @sl-request-close=${(e: Event) => {
          if (e.target !== e.currentTarget) return;
          this.viewRolesUser = null;
          this.viewRolesActiveTab = 'roles';
        }}
      >
        ${showEffectivePermissions
          ? html`
              <sl-tab-group
                @sl-tab-show=${(e: CustomEvent<{ name: string }>) => {
                  const name = e.detail?.name;
                  if (name === 'roles' || name === 'permissions') {
                    this.viewRolesActiveTab = name;
                  }
                }}
              >
                <sl-tab
                  slot="nav"
                  panel="roles"
                  ?active=${this.viewRolesActiveTab === 'roles'}
                  @click=${() => {
                    this.viewRolesActiveTab = 'roles';
                  }}
                >
                  Effective roles
                </sl-tab>
                <sl-tab
                  slot="nav"
                  panel="permissions"
                  ?active=${this.viewRolesActiveTab === 'permissions'}
                  @click=${() => {
                    this.viewRolesActiveTab = 'permissions';
                  }}
                >
                  Effective permissions
                </sl-tab>

                <sl-tab-panel name="roles" ?active=${this.viewRolesActiveTab === 'roles'}>
                  <scion-effective-role-provenance
                    principalType="user"
                    principalId=${user.id}
                    sectionTitle="Effective Roles"
                    @role-bindings-changed=${(e: Event) => {
                      if (e.target !== e.currentTarget) return;
                      this.shadowRoot
                        ?.querySelector<ScionEffectivePermissionsView>(
                          'scion-effective-permissions-view'
                        )
                        ?.invalidate();
                    }}
                  ></scion-effective-role-provenance>
                  <scion-effective-access-boundary-notice
                    contextType="user"
                    contextId=${user.id}
                  ></scion-effective-access-boundary-notice>
                </sl-tab-panel>

                <sl-tab-panel
                  name="permissions"
                  ?active=${this.viewRolesActiveTab === 'permissions'}
                >
                  <scion-effective-permissions-view
                    principalType="user"
                    principalId=${user.id}
                    ?active=${this.viewRolesActiveTab === 'permissions'}
                  ></scion-effective-permissions-view>
                </sl-tab-panel>
              </sl-tab-group>
            `
          : html`
              <scion-effective-role-provenance
                principalType="user"
                principalId=${user.id}
                sectionTitle="Effective Roles"
              ></scion-effective-role-provenance>
              <scion-effective-access-boundary-notice
                contextType="user"
                contextId=${user.id}
              ></scion-effective-access-boundary-notice>
            `}
        <sl-button
          slot="footer"
          variant="default"
          @click=${() => {
            this.viewRolesUser = null;
            this.viewRolesActiveTab = 'roles';
          }}
          >Close</sl-button
        >
      </sl-dialog>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-page-admin-users': ScionPageAdminUsers;
  }
}
