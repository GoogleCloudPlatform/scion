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
 * Profile Sidebar Navigation Component
 *
 * Provides navigation for user profile/settings pages with a
 * prominent "Return to Hub" link at the top.
 */

import { LitElement, html, css, nothing, type TemplateResult } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';
import { apiFetch } from '../../client/api.js';
import { onCurrentUserUpdated } from '../../client/current-user.js';
import {
  PENDING_SECRETS_CHANGED_EVENT,
  fetchPendingSecretCount,
} from '../../client/pending-secrets.js';
import {
  PROFILE_DECISIONS_COUNT_CHANGED_EVENT,
  fetchProfileDecisionProbe,
  getInitialProfileDecisionVisibility,
  isDecisionPromptMessageEvent,
  resolveProfileDecisionVisibility,
  scheduleSharedProfileDecisionProbeRefresh,
  type ProfileDecisionVisibility,
} from '../../client/profile-decisions.js';
import { stateManager } from '../../client/state.js';
import { INBOX_SUMMARY_CHANGED_EVENT, inboxSummaryStore } from '../../client/inbox-summary.js';
import { loadAdminStatus } from '../../client/admin-status.js';
import { toggleViewAsMember } from '../../client/view-as-member.js';
import type { AdminStatus } from '../../lib/admin-permissions.js';
import {
  FEATURE_FLAGS_CHANGED_EVENT,
  VIEW_AS_MEMBER_FLAG,
  agentSecretsEnabled,
  commandRequestsEnabled,
  decisionsEnabled,
  hubCliReleasesEnabled,
  isFeatureEnabled,
  isInboxDashboardEnabled,
  mcpOAuthEnabled,
  tokenBudgetsEnabled,
} from '../../utils/feature-flags.js';
import { fetchActiveCLIManifest, openDownloadCLIDialog } from '../shared/download-cli-dialog.js';
import { showToast } from '../../utils/toast.js';

import type { User, Project } from '../../shared/types.js';
import {
  brandMarkStyles,
  observeBranding,
  renderAttribution,
  renderSidebarBrand,
} from '../shared/brand-mark.js';
import { INBOX_CHILD_ROUTES } from '../shared/inbox-tabs.js';

interface NavItem {
  path: string;
  label: string;
  icon: string;
}

interface NavSection {
  title: string;
  items: NavItem[];
}

/** Page size for the GitHub App project check (see checkGitHubApp). */
const PROJECT_PAGE_SIZE = 100;

/**
 * Most projects the GitHub App check reads: the hub's default list limit
 * (listProjects in pkg/hub/handlers_projects_core.go), which is what the
 * check's former single request without a limit returned.
 */
const GITHUB_APP_PROJECT_SCAN = 500;

const PROFILE_SECTIONS: NavSection[] = [
  {
    title: 'Settings',
    items: [
      { path: '/profile/settings', label: 'Settings', icon: 'gear' },
      { path: '/profile/voice', label: 'Microphone / Voice', icon: 'mic' },
    ],
  },
  {
    title: 'Configuration',
    items: [
      { path: '/profile/env', label: 'Environment Variables', icon: 'terminal' },
      { path: '/profile/secrets', label: 'Secrets', icon: 'shield-lock' },
      { path: '/profile/tokens', label: 'Access Tokens', icon: 'key' },
      { path: '/profile/skills', label: 'Skills', icon: 'book' },
      { path: '/profile/templates', label: 'Templates', icon: 'file-earmark-code' },
    ],
  },
  {
    title: 'Integrations',
    items: [
      { path: '/profile/telegram', label: 'Telegram', icon: 'send' },
      { path: '/profile/teams', label: 'Microsoft Teams', icon: 'chat-square' },
      { path: '/profile/slack', label: 'Slack', icon: 'hash' },
    ],
  },
];

/**
 * Badge text and one-line meaning for each hub role (design §5.G). These are
 * hub roles, not project roles, hence the "Hub" prefix.
 */
const HUB_ROLE_BADGES = new Map<string, { label: string; description: string }>([
  ['admin', { label: 'Hub Admin', description: 'Full administrative access to this hub.' }],
  ['member', { label: 'Hub Member', description: 'Can create projects and agents.' }],
  [
    'viewer',
    {
      label: 'Hub Viewer',
      description: "Can use projects you've been added to, but cannot create new projects.",
    },
  ],
]);

@customElement('scion-profile-nav')
export class ScionProfileNav extends LitElement {
  @property({ type: Object })
  user: User | null = null;

  @state()
  private cliDownloadAvailable = false;

  @property({ type: String })
  currentPath = '/profile';

  @property({ type: Boolean, reflect: true })
  collapsed = false;

  @property({ type: Boolean })
  drawer = false;

  @state()
  private githubAppUrl: string | null = null;

  /** The user's pending secrets, shown as a badge on the Secrets link. */
  @state()
  private pendingSecretCount = 0;

  /** Whether `web.decisions` is enabled. */
  @state()
  private decisionsEnabled = false;

  /** Whether `hub.agent_secrets` is enabled. */
  @state()
  private agentSecretsFlagEnabled = false;

  /** Whether `hub.command_requests` is enabled. */
  @state()
  private commandRequestsFlagEnabled = false;

  /** Whether `web.inbox_dashboard` is enabled. */
  @state()
  private inboxEnabled = false;

  /** Whether `tokenomics.token_budgets` (and `usage_ledger`) is enabled. */
  @state()
  private tokenBudgetsFlagEnabled = false;

  /** Whether `hub.mcp_server` and `hub.mcp_oauth` are both enabled. */
  @state()
  private mcpOAuthFlagEnabled = false;

  private unsubscribeCurrentUser: (() => void) | null = null;

  /** Formatted total badge for the Inbox nav link (`N` / `N+` / null). */
  @state()
  private inboxBadge: string | null = null;

  /**
   * Visibility of the top-level Decisions nav entry (§7):
   * - `'unknown'`: initial probe has not resolved yet -> hidden (prevents flash on older 404 hubs)
   * - `'visible'`: Hub supports `/api/v1/users/me/decisions` (or probe failed transiently per §7)
   * - `'hidden'`: Hub returned 404 on `/api/v1/users/me/decisions`
   */
  @state()
  private decisionsNavVisibility: ProfileDecisionVisibility = 'unknown';

  /** Unfiltered `counts.waitingOnYou` across member projects (R1). */
  @state()
  private decisionsWaitingCount = 0;

  /** Whether `hub.view_as_member` is enabled. */
  @state()
  private viewAsMemberFlagEnabled = false;

  /** Loaded admin status for the current user (gates the "View as member" switch). */
  @state()
  private adminStatus: AdminStatus | null = null;

  /** True while a POST /auth/view-as-member toggle request is in flight. */
  @state()
  private viewAsMemberBusy = false;

  private adminStatusUserId: string | null = null;

  private boundOnPendingSecretsChanged = (e: Event): void => {
    const count = (e as CustomEvent<{ count?: number }>).detail?.count;
    if (typeof count === 'number') this.pendingSecretCount = count;
    else void this.loadPendingSecretCount();
  };

  private boundOnInboxSummaryChanged = (): void => {
    this.inboxBadge = inboxSummaryStore.formatBadge();
  };

  private boundOnFeatureFlagsChanged = (): void => {
    void this.syncCLIDownloadAvailability();
    const nextVam = isFeatureEnabled(VIEW_AS_MEMBER_FLAG);
    if (nextVam !== this.viewAsMemberFlagEnabled) {
      this.viewAsMemberFlagEnabled = nextVam;
      if (nextVam) {
        void this.loadAdminStatusForUser();
      }
    }
    const nextDecisions = decisionsEnabled();
    if (nextDecisions !== this.decisionsEnabled) {
      this.decisionsEnabled = nextDecisions;
      if (nextDecisions) {
        this.ensureProfileStateScope();
        this.syncOrProbeDecisionsCount();
      } else {
        this.decisionsWaitingCount = 0;
        this.decisionsNavVisibility = 'unknown';
      }
    }
    const nextAgentSecrets = agentSecretsEnabled();
    if (nextAgentSecrets !== this.agentSecretsFlagEnabled) {
      this.agentSecretsFlagEnabled = nextAgentSecrets;
    }
    const nextCommandRequests = commandRequestsEnabled();
    if (nextCommandRequests !== this.commandRequestsFlagEnabled) {
      this.commandRequestsFlagEnabled = nextCommandRequests;
    }
    const nextInbox = isInboxDashboardEnabled();
    if (nextInbox !== this.inboxEnabled) {
      this.inboxEnabled = nextInbox;
      if (nextInbox) {
        this.ensureProfileStateScope();
        inboxSummaryStore.ensureStarted(this.user?.id || undefined);
        this.inboxBadge = inboxSummaryStore.formatBadge();
      } else {
        this.inboxBadge = null;
      }
    }
    const nextTokenBudgets = tokenBudgetsEnabled();
    if (nextTokenBudgets !== this.tokenBudgetsFlagEnabled) {
      this.tokenBudgetsFlagEnabled = nextTokenBudgets;
    }
    const nextMcpOAuth = mcpOAuthEnabled();
    if (nextMcpOAuth !== this.mcpOAuthFlagEnabled) {
      this.mcpOAuthFlagEnabled = nextMcpOAuth;
    }
  };

  private boundOnProfileDecisionsCountChanged = (e: Event): void => {
    const detail = (e as CustomEvent<{ available?: boolean; waitingOnYou?: number }>).detail;
    if (detail?.available === false) {
      this.decisionsNavVisibility = 'hidden';
      this.decisionsWaitingCount = 0;
      return;
    }
    if (typeof detail?.waitingOnYou === 'number') {
      this.decisionsWaitingCount = Math.max(0, detail.waitingOnYou);
      this.decisionsNavVisibility = 'visible';
    } else {
      scheduleSharedProfileDecisionProbeRefresh();
    }
  };

  private boundOnDecisionUpdated = (): void => {
    if (!this.decisionsEnabled || this.decisionsNavVisibility === 'hidden') return;
    if (this.isActive('/profile/decisions')) return;
    scheduleSharedProfileDecisionProbeRefresh();
  };

  private boundOnChatMessageReceived = (e: Event): void => {
    if (!this.decisionsEnabled || this.decisionsNavVisibility === 'hidden') return;
    if (this.isActive('/profile/decisions')) return;
    if (!isDecisionPromptMessageEvent(e)) return;
    scheduleSharedProfileDecisionProbeRefresh();
  };

  static override styles = css`
    ${brandMarkStyles}

    :host {
      display: flex;
      flex-direction: column;
      height: 100%;
      width: var(--scion-sidebar-width, 260px);
      background: var(--scion-surface, #ffffff);
      border-right: 1px solid var(--scion-border, #e2e8f0);
    }

    .logo {
      padding: 1.25rem 1rem;
      border-bottom: 1px solid var(--scion-border, #e2e8f0);
      display: flex;
      align-items: center;
      gap: 0.75rem;
    }

    .logo-icon {
      width: 2rem;
      height: 2rem;
      display: flex;
      align-items: center;
      justify-content: center;
      font-size: 1.5rem;
      flex-shrink: 0;
      line-height: 1;
    }

    .logo-text {
      display: flex;
      flex-direction: column;
      overflow: hidden;
      opacity: 1;
      transition: opacity var(--scion-transition-normal, 250ms ease);
    }

    .logo-text h1 {
      font-size: 1.125rem;
      font-weight: 700;
      color: var(--scion-text, #1e293b);
      margin: 0;
      line-height: 1.2;
    }

    .logo-text span {
      font-size: 0.6875rem;
      color: var(--scion-text-muted, #64748b);
      white-space: nowrap;
    }

    .return-link {
      display: flex;
      align-items: center;
      gap: 0.75rem;
      padding: 0.875rem 1rem;
      margin: 0.75rem;
      border-radius: var(--scion-radius, 0.5rem);
      color: var(--scion-primary, #3b82f6);
      text-decoration: none;
      font-size: 0.875rem;
      font-weight: 600;
      background: var(--sl-color-primary-50, #eff6ff);
      border: 1px solid var(--sl-color-primary-200, #bfdbfe);
      transition: all 0.15s ease;
    }

    .return-link:hover {
      background: var(--sl-color-primary-100, #dbeafe);
      border-color: var(--scion-primary, #3b82f6);
    }

    .return-link sl-icon {
      font-size: 1.125rem;
      flex-shrink: 0;
    }

    .return-link span {
      overflow: hidden;
      white-space: nowrap;
      opacity: 1;
      transition: opacity var(--scion-transition-normal, 250ms ease);
    }

    .user-info {
      padding: 1rem;
      border-bottom: 1px solid var(--scion-border, #e2e8f0);
      display: flex;
      align-items: center;
      gap: 0.75rem;
    }

    .user-avatar {
      width: 2.25rem;
      height: 2.25rem;
      border-radius: 50%;
      background: var(--scion-bg-subtle, #f1f5f9);
      display: flex;
      align-items: center;
      justify-content: center;
      color: var(--scion-text-muted, #64748b);
      flex-shrink: 0;
    }

    .user-avatar sl-icon {
      font-size: 1.125rem;
    }

    .user-details {
      display: flex;
      flex-direction: column;
      min-width: 0;
      overflow: hidden;
      opacity: 1;
      transition: opacity var(--scion-transition-normal, 250ms ease);
    }

    .user-name {
      font-size: 0.875rem;
      font-weight: 600;
      color: var(--scion-text, #1e293b);
      overflow: hidden;
      text-overflow: ellipsis;
      white-space: nowrap;
    }

    .user-email {
      font-size: 0.75rem;
      color: var(--scion-text-muted, #64748b);
      overflow: hidden;
      text-overflow: ellipsis;
      white-space: nowrap;
    }

    /* Colours match .role-badge on Admin > Users. */
    .role-badge {
      display: inline-flex;
      align-items: center;
      align-self: flex-start;
      margin-top: 0.25rem;
      padding: 0.0625rem 0.5rem;
      border-radius: 9999px;
      font-size: 0.6875rem;
      font-weight: 500;
      white-space: nowrap;
      cursor: default;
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

    .view-as-member-block {
      padding: 0.75rem 1rem;
      border-bottom: 1px solid var(--scion-border, #e2e8f0);
      display: flex;
      flex-direction: column;
      gap: 0.25rem;
    }

    .view-as-member-helper {
      font-size: 0.75rem;
      line-height: 1.3;
      color: var(--scion-text-muted, #64748b);
    }

    :host([collapsed]) .view-as-member-block {
      display: none;
    }

    .nav-container {
      flex: 1;
      display: flex;
      flex-direction: column;
      padding: 1rem 0.75rem;
      overflow-y: auto;
      overflow-x: hidden;
    }

    .nav-section {
      margin-bottom: 1.5rem;
    }

    .nav-section:last-child {
      margin-bottom: 0;
    }

    .nav-section-title {
      font-size: 0.75rem;
      font-weight: 600;
      color: var(--scion-text-muted, #64748b);
      margin-bottom: 0.5rem;
      padding: 0 0.75rem;
      opacity: 1;
      overflow: hidden;
      white-space: nowrap;
      transition: opacity var(--scion-transition-normal, 250ms ease);
    }

    .nav-list {
      list-style: none;
      margin: 0;
      padding: 0;
    }

    .nav-item {
      margin-bottom: 0.25rem;
    }

    .nav-link {
      display: flex;
      align-items: center;
      gap: 0.75rem;
      padding: 0.625rem 0.75rem;
      border-radius: var(--scion-radius, 0.5rem);
      color: var(--scion-text, #1e293b);
      text-decoration: none;
      font-size: 0.875rem;
      font-weight: 500;
      transition: all 0.15s ease;
    }

    .nav-link:hover {
      background: var(--scion-bg-subtle, #f1f5f9);
    }

    :host(:not([collapsed])) .nav-link {
      margin-left: -0.75rem;
      padding-left: 1.5rem;
      border-radius: 0 var(--scion-radius-full) var(--scion-radius-full) 0;
    }
    .nav-link:focus-visible {
      outline: 2px solid var(--scion-primary);
      outline-offset: -2px;
    }
    .nav-link.active {
      background: color-mix(in srgb, var(--scion-primary) 15%, transparent);
      color: var(--scion-text);
      font-weight: 600;
    }
    .nav-link.active:hover {
      background: color-mix(in srgb, var(--scion-primary) 22%, transparent);
    }

    .nav-link sl-icon {
      font-size: 1.125rem;
      flex-shrink: 0;
    }

    .nav-link-text {
      overflow: hidden;
      text-overflow: ellipsis;
      white-space: nowrap;
      opacity: 1;
      transition: opacity var(--scion-transition-normal, 250ms ease);
    }

    .nav-badge {
      margin-left: auto;
      min-width: 1.25rem;
      padding: 0 0.375rem;
      border-radius: 9999px;
      font-size: 0.6875rem;
      font-weight: 600;
      line-height: 1.25rem;
      text-align: center;
      background: var(--sl-color-warning-100, #fef3c7);
      color: var(--sl-color-warning-700, #a16207);
    }

    :host([collapsed]) .nav-badge {
      display: none;
    }

    .nav-section-decisions {
      margin-bottom: 1rem;
      padding-bottom: 0.75rem;
      border-bottom: 1px solid var(--scion-border, #e2e8f0);
    }

    .decisions-nav-badge {
      margin-left: auto;
    }

    :host([collapsed]) .decisions-nav-badge {
      display: none;
    }

    .nav-link-external {
      display: flex;
      align-items: center;
      gap: 0.75rem;
      padding: 0.625rem 0.75rem;
      border-radius: var(--scion-radius, 0.5rem);
      color: var(--scion-text, #1e293b);
      text-decoration: none;
      font-size: 0.875rem;
      font-weight: 500;
      transition: all 0.15s ease;
    }

    .nav-link-external:hover {
      background: var(--scion-bg-subtle, #f1f5f9);
    }

    .nav-link-external sl-icon {
      font-size: 1.125rem;
      flex-shrink: 0;
    }

    .nav-link-external .external-icon {
      font-size: 0.6875rem;
      margin-left: auto;
      opacity: 0.6;
    }

    /* Collapsed state */
    :host {
      transition: width var(--scion-transition-normal, 250ms ease);
    }

    :host([collapsed]) {
      width: var(--scion-sidebar-collapsed-width, 64px);
    }

    :host([collapsed]) .logo {
      justify-content: center;
      padding: 1.25rem 0.5rem;
    }

    :host([collapsed]) .logo-text {
      opacity: 0;
      width: 0;
      pointer-events: none;
    }

    :host([collapsed]) .return-link {
      justify-content: center;
      padding: 0.5rem;
      margin: 0.5rem;
      gap: 0;
    }

    :host([collapsed]) .return-link span {
      opacity: 0;
      width: 0;
      overflow: hidden;
      pointer-events: none;
    }

    :host([collapsed]) .user-info {
      justify-content: center;
      padding: 0.5rem;
    }

    :host([collapsed]) .user-details {
      opacity: 0;
      width: 0;
      overflow: hidden;
      pointer-events: none;
    }

    :host([collapsed]) .nav-container {
      padding: 0.5rem 0.25rem;
    }

    :host([collapsed]) .nav-section-title {
      opacity: 0;
      height: 0;
      margin: 0;
      padding: 0;
      pointer-events: none;
    }

    :host([collapsed]) .nav-link {
      justify-content: center;
      padding: 0.5rem;
    }

    :host([collapsed]) .nav-link-text {
      opacity: 0;
      width: 0;
      pointer-events: none;
    }

    :host([collapsed]) .nav-link-external {
      justify-content: center;
      padding: 0.5rem;
    }

    :host([collapsed]) .nav-link-external .nav-link-text {
      opacity: 0;
      width: 0;
      pointer-events: none;
    }

    :host([collapsed]) .nav-link-external .external-icon {
      opacity: 0;
      width: 0;
      pointer-events: none;
    }

    .sidebar-attribution {
      padding: 0.25rem 0.75rem;
      font-size: 0.75rem;
      color: var(--scion-text-muted, #64748b);
      text-align: center;
      white-space: nowrap;
      overflow: hidden;
    }

    :host([collapsed]) .sidebar-attribution {
      display: none;
    }
  `;

  constructor() {
    super();
    observeBranding(this);
  }

  override connectedCallback(): void {
    super.connectedCallback();
    void this.checkGitHubApp();
    void this.loadPendingSecretCount();
    void this.syncCLIDownloadAvailability();
    this.viewAsMemberFlagEnabled = isFeatureEnabled(VIEW_AS_MEMBER_FLAG);
    if (this.viewAsMemberFlagEnabled) {
      void this.loadAdminStatusForUser();
    }
    this.decisionsEnabled = decisionsEnabled();
    this.agentSecretsFlagEnabled = agentSecretsEnabled();
    this.commandRequestsFlagEnabled = commandRequestsEnabled();
    this.inboxEnabled = isInboxDashboardEnabled();
    this.tokenBudgetsFlagEnabled = tokenBudgetsEnabled();
    this.mcpOAuthFlagEnabled = mcpOAuthEnabled();
    this.unsubscribeCurrentUser = onCurrentUserUpdated((u) => {
      if (this.user && this.user.id === u.id) {
        this.user = { ...this.user, name: u.displayName };
      }
    });
    if (this.decisionsEnabled || this.inboxEnabled) {
      this.ensureProfileStateScope();
    }
    if (this.decisionsEnabled) {
      this.syncOrProbeDecisionsCount();
    }
    if (this.inboxEnabled) {
      inboxSummaryStore.ensureStarted(this.user?.id || undefined);
      this.inboxBadge = inboxSummaryStore.formatBadge();
    }
    window.addEventListener(PENDING_SECRETS_CHANGED_EVENT, this.boundOnPendingSecretsChanged);
    window.addEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.boundOnFeatureFlagsChanged);
    window.addEventListener(INBOX_SUMMARY_CHANGED_EVENT, this.boundOnInboxSummaryChanged);
    window.addEventListener(
      PROFILE_DECISIONS_COUNT_CHANGED_EVENT,
      this.boundOnProfileDecisionsCountChanged
    );
    stateManager.addEventListener('decision-updated', this.boundOnDecisionUpdated);
    stateManager.addEventListener('chat-message-received', this.boundOnChatMessageReceived);
  }

  override updated(changedProperties: Map<string, unknown>): void {
    if (changedProperties.has('user')) {
      if (this.decisionsEnabled || this.inboxEnabled) {
        this.ensureProfileStateScope();
        if (this.inboxEnabled && this.user?.id) {
          inboxSummaryStore.ensureStarted(this.user.id);
        }
      }
      if (this.viewAsMemberFlagEnabled) {
        void this.loadAdminStatusForUser();
      }
    }
  }

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    window.removeEventListener(PENDING_SECRETS_CHANGED_EVENT, this.boundOnPendingSecretsChanged);
    window.removeEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.boundOnFeatureFlagsChanged);
    window.removeEventListener(INBOX_SUMMARY_CHANGED_EVENT, this.boundOnInboxSummaryChanged);
    window.removeEventListener(
      PROFILE_DECISIONS_COUNT_CHANGED_EVENT,
      this.boundOnProfileDecisionsCountChanged
    );
    stateManager.removeEventListener('decision-updated', this.boundOnDecisionUpdated);
    stateManager.removeEventListener('chat-message-received', this.boundOnChatMessageReceived);
    this.unsubscribeCurrentUser?.();
    this.unsubscribeCurrentUser = null;
  }

  private ensureProfileStateScope(): void {
    const uid = this.user?.id || stateManager.getCurrentUserId();
    if (uid) {
      stateManager.setCurrentUserId(uid);
    }
    if (typeof EventSource !== 'undefined') {
      stateManager.setScope(uid ? { type: 'profile', userId: uid } : { type: 'profile' });
    }
  }

  private syncOrProbeDecisionsCount(): void {
    const initial = getInitialProfileDecisionVisibility();
    this.decisionsNavVisibility = initial.visibility;
    this.decisionsWaitingCount = initial.waitingOnYou;
    if (!initial.needsProbe) {
      return;
    }
    if (this.isActive('/profile/decisions')) {
      // Let <scion-page-profile-decisions> start its page fetch first in the same
      // mount tick so the nav piggybacks on it instead of issuing a second ?limit=0 probe.
      queueMicrotask(() => {
        if (this.isConnected && this.decisionsEnabled) {
          void this.loadProfileDecisionsCount();
        }
      });
      return;
    }
    void this.loadProfileDecisionsCount();
  }

  private async loadProfileDecisionsCount(): Promise<void> {
    if (!this.decisionsEnabled) return;
    const probe = await fetchProfileDecisionProbe();
    if (!this.isConnected || !this.decisionsEnabled) return;
    const resolved = resolveProfileDecisionVisibility(this.decisionsNavVisibility, probe);
    this.decisionsNavVisibility = resolved.visibility;
    if (resolved.waitingOnYou !== null) {
      this.decisionsWaitingCount = resolved.waitingOnYou;
    }
  }

  private renderDecisionsBadge(): TemplateResult | typeof nothing {
    if (this.decisionsWaitingCount <= 0) return nothing;
    const n = this.decisionsWaitingCount;
    const label = n === 1 ? '1 decision waiting on you' : `${n} decisions waiting on you`;
    return html`<sl-badge
      variant="primary"
      pill
      class="decisions-nav-badge"
      data-decisions-nav-badge
      title=${label}
      aria-label=${label}
      >${n}</sl-badge
    >`;
  }

  private async loadPendingSecretCount(): Promise<void> {
    const n = await fetchPendingSecretCount();
    if (n !== null) this.pendingSecretCount = n;
  }

  private renderItemBadge(item: NavItem): TemplateResult | typeof nothing {
    if (item.path !== '/profile/secrets' || this.pendingSecretCount <= 0) return nothing;
    const n = this.pendingSecretCount;
    const label = n === 1 ? '1 secret awaits approval' : `${n} secrets await approval`;
    return html`<span class="nav-badge" title=${label} aria-label=${label}>${n}</span>`;
  }

  /**
   * Shows the GitHub App link when the app is configured and at least one of
   * the user's projects has an installation.
   *
   * The project list is only read when the app is configured (the common
   * unconfigured hub sends no projects request at all), and it is read in
   * pages of PROJECT_PAGE_SIZE that stop at the first match (ptone/scion#5311).
   * The walk covers at most GITHUB_APP_PROJECT_SCAN projects, the same window
   * the old single unbounded request saw (the hub's default list limit), so
   * the link appears in exactly the cases it did before.
   */
  private async checkGitHubApp(): Promise<void> {
    try {
      const appRes = await apiFetch('/api/v1/github-app');
      if (!appRes.ok) return;
      const appData = (await appRes.json()) as { configured: boolean; installation_url?: string };
      if (!appData.configured || !appData.installation_url) return;

      if (await this.hasProjectWithGitHubInstallation()) {
        this.githubAppUrl = appData.installation_url;
      }
    } catch {
      // Non-fatal
    }
  }

  private async hasProjectWithGitHubInstallation(): Promise<boolean> {
    let cursor = '';
    for (let seen = 0; seen < GITHUB_APP_PROJECT_SCAN; seen += PROJECT_PAGE_SIZE) {
      const url =
        `/api/v1/projects?mine=true&limit=${PROJECT_PAGE_SIZE}` +
        (cursor ? `&cursor=${encodeURIComponent(cursor)}` : '');
      const res = await apiFetch(url);
      if (!res.ok) return false;
      const data = (await res.json()) as { projects?: Project[]; nextCursor?: string };
      const projects = data.projects || [];
      // An empty page ends the scan even if it carries a cursor. The hub only
      // sets nextCursor when more rows follow, so this is a guard against a
      // cursor that would loop, not a change in what is found.
      if (projects.length === 0) return false;
      if (projects.some((p) => p.githubInstallationId)) return true;
      cursor = (typeof data.nextCursor === 'string' && data.nextCursor) || '';
      if (!cursor) return false;
    }
    return false;
  }

  override render(): TemplateResult {
    return html`
      ${this.drawer
        ? html`<div class="logo">
            ${renderSidebarBrand({
              collapsed: this.collapsed,
              subtitleFallback: 'Profile & Settings',
              alwaysShowSubtitle: true,
            })}
          </div>`
        : nothing}

      <a href="/" class="return-link" aria-label="Return to Hub" title="Return to Hub">
        <sl-icon name="arrow-left-circle"></sl-icon>
        <span>Return to Hub</span>
      </a>

      ${this.user
        ? html`
            <div class="user-info">
              <div class="user-avatar">
                <sl-icon name="person-circle"></sl-icon>
              </div>
              <div class="user-details">
                <span class="user-name">${this.user.name || 'User'}</span>
                <span class="user-email">${this.user.email}</span>
                ${this.renderRoleBadge(this.user.role)}
              </div>
            </div>
            ${this.renderViewAsMemberToggle()}
          `
        : ''}

      <nav class="nav-container" aria-label="Profile">
        ${this.inboxEnabled
          ? html`
              <div class="nav-section nav-section-inbox" data-inbox-nav-section>
                <div class="nav-section-title">Inbox</div>
                <ul class="nav-list">
                  <li class="nav-item">
                    <a
                      href="/profile/inbox"
                      data-inbox-nav-link
                      class="nav-link ${this.isInboxActive() ? 'active' : ''}"
                    >
                      <sl-icon name="inbox"></sl-icon>
                      <span class="nav-link-text">Inbox</span>
                      ${this.inboxBadge
                        ? html`<sl-badge
                            variant="primary"
                            pill
                            class="decisions-nav-badge"
                            data-inbox-nav-badge
                            title=${`${this.inboxBadge} items waiting in Inbox`}
                            aria-label=${`${this.inboxBadge} items waiting in Inbox`}
                            >${this.inboxBadge}</sl-badge
                          >`
                        : nothing}
                    </a>
                  </li>
                </ul>
              </div>
            `
          : (this.decisionsEnabled && this.decisionsNavVisibility === 'visible') ||
              this.agentSecretsFlagEnabled ||
              this.commandRequestsFlagEnabled
            ? html`
                <div class="nav-section nav-section-decisions">
                  <ul class="nav-list">
                    ${this.decisionsEnabled && this.decisionsNavVisibility === 'visible'
                      ? html`
                          <li class="nav-item">
                            <a
                              href="/profile/decisions"
                              data-decisions-nav-link
                              class="nav-link ${this.isActive('/profile/decisions')
                                ? 'active'
                                : ''}"
                            >
                              <sl-icon name="signpost-split"></sl-icon>
                              <span class="nav-link-text">Decisions</span>
                              ${this.renderDecisionsBadge()}
                            </a>
                          </li>
                        `
                      : nothing}
                    ${this.agentSecretsFlagEnabled
                      ? html`
                          <li class="nav-item">
                            <a
                              href="/profile/agent-secrets"
                              data-agent-secrets-nav-link
                              class="nav-link ${this.isActive('/profile/agent-secrets')
                                ? 'active'
                                : ''}"
                            >
                              <sl-icon name="shield-lock"></sl-icon>
                              <span class="nav-link-text">Agent Secrets</span>
                            </a>
                          </li>
                        `
                      : nothing}
                    ${this.commandRequestsFlagEnabled
                      ? html`
                          <li class="nav-item">
                            <a
                              href="/profile/agent-executions"
                              data-agent-executions-nav-link
                              class="nav-link ${this.isActive('/profile/agent-executions')
                                ? 'active'
                                : ''}"
                            >
                              <sl-icon name="terminal"></sl-icon>
                              <span class="nav-link-text">Agent Executions</span>
                            </a>
                          </li>
                        `
                      : nothing}
                  </ul>
                </div>
              `
            : nothing}
        ${PROFILE_SECTIONS.map(
          (section) => html`
            <div class="nav-section">
              <div class="nav-section-title">${section.title}</div>
              <ul class="nav-list">
                ${section.items.map(
                  (item) => html`
                    <li class="nav-item">
                      <a
                        href="${item.path}"
                        class="nav-link ${this.isActive(item.path) ? 'active' : ''}"
                      >
                        <sl-icon name="${item.icon}"></sl-icon>
                        <span class="nav-link-text">${item.label}</span>
                        ${this.renderItemBadge(item)}
                      </a>
                    </li>
                  `
                )}
                ${section.title === 'Configuration' && this.mcpOAuthFlagEnabled
                  ? html`
                      <li class="nav-item" data-connected-mcp-apps-nav-item>
                        <a
                          href="/profile/connected-apps"
                          data-connected-mcp-apps-nav-link
                          class="nav-link ${this.isActive('/profile/connected-apps')
                            ? 'active'
                            : ''}"
                        >
                          <sl-icon name="plug"></sl-icon>
                          <span class="nav-link-text">Connected MCP Apps</span>
                        </a>
                      </li>
                    `
                  : nothing}
                ${section.title === 'Integrations' && this.githubAppUrl
                  ? html`
                      <li class="nav-item">
                        <a
                          href=${this.githubAppUrl}
                          target="_blank"
                          rel="noopener"
                          class="nav-link-external"
                        >
                          <sl-icon name="github"></sl-icon>
                          <span class="nav-link-text">GitHub Application</span>
                          <sl-icon name="box-arrow-up-right" class="external-icon"></sl-icon>
                        </a>
                      </li>
                    `
                  : nothing}
              </ul>
            </div>
          `
        )}
        ${this.tokenBudgetsFlagEnabled
          ? html`
              <div class="nav-section" data-token-budgets-nav-section>
                <div class="nav-section-title">Usage</div>
                <ul class="nav-list">
                  <li class="nav-item">
                    <a
                      href="/profile/budgets"
                      data-token-budgets-nav-link
                      class="nav-link ${this.isActive('/profile/budgets') ? 'active' : ''}"
                    >
                      <sl-icon name="speedometer2"></sl-icon>
                      <span class="nav-link-text">My Budgets</span>
                    </a>
                  </li>
                </ul>
              </div>
            `
          : nothing}
        ${this.cliDownloadAvailable && hubCliReleasesEnabled()
          ? html`
              <div class="nav-section" data-cli-download-nav-section>
                <div class="nav-section-title">CLI</div>
                <ul class="nav-list">
                  <li class="nav-item">
                    <button
                      type="button"
                      class="nav-link"
                      data-cli-download-btn
                      @click=${(): void => openDownloadCLIDialog()}
                    >
                      <sl-icon name="download"></sl-icon>
                      <span class="nav-link-text">Download CLI</span>
                    </button>
                  </li>
                </ul>
              </div>
            `
          : nothing}
      </nav>

      ${renderAttribution('sidebar-attribution')}
    `;
  }

  private async syncCLIDownloadAvailability(): Promise<void> {
    if (!hubCliReleasesEnabled()) {
      this.cliDownloadAvailable = false;
      return;
    }
    const manifest = await fetchActiveCLIManifest();
    this.cliDownloadAvailable = Boolean(manifest);
  }

  private async loadAdminStatusForUser(): Promise<void> {
    const userId = this.user?.id ?? null;
    if (!userId) {
      this.adminStatusUserId = null;
      this.adminStatus = null;
      return;
    }
    if (userId === this.adminStatusUserId) return;
    this.adminStatusUserId = userId;
    const status = await loadAdminStatus(userId);
    if (this.adminStatusUserId === userId) {
      this.adminStatus = status;
    }
  }

  private renderViewAsMemberToggle(): TemplateResult | typeof nothing {
    if (this.collapsed || !this.user) return nothing;
    const active = this.user.viewAsMember === true;
    const canShow = active || (this.viewAsMemberFlagEnabled && this.adminStatus?.isAdmin === true);
    if (!canShow) return nothing;

    return html`
      <div class="view-as-member-block" data-testid="view-as-member-block">
        <sl-switch
          size="small"
          class="view-as-member-switch"
          data-testid="view-as-member-switch"
          ?checked=${active}
          ?disabled=${this.viewAsMemberBusy}
          @sl-change=${this.handleViewAsMemberChange}
          >View as member</sl-switch
        >
        <span class="view-as-member-helper">Drop hub admin access in this browser session</span>
      </div>
    `;
  }

  private handleViewAsMemberChange = async (e: Event): Promise<void> => {
    const target = e.currentTarget as (HTMLElement & { checked?: boolean }) | null;
    const next = Boolean(target?.checked);
    const current = this.user?.viewAsMember === true;
    if (next === current || this.viewAsMemberBusy) return;

    this.viewAsMemberBusy = true;
    try {
      await toggleViewAsMember(next);
    } catch (err) {
      console.error('Failed to toggle View as member mode:', err);
      if (target) target.checked = current;
      this.viewAsMemberBusy = false;
      showToast(
        err instanceof Error ? err.message : 'Failed to toggle "View as member" mode',
        'danger'
      );
    }
  };

  /**
   * The user's own hub role as a badge, with its meaning in a tooltip.
   * Display only: no authorization decision reads the role string. Unknown or
   * missing roles render nothing. Hidden while the sidebar is collapsed, like
   * the rest of the user details, so the badge cannot take keyboard focus.
   */
  private renderRoleBadge(role: string | undefined): TemplateResult | typeof nothing {
    if (this.collapsed) return nothing;
    if (this.user?.viewAsMember) {
      const description =
        'Viewing as a hub member in this browser session. Hub admin access is temporarily off.';
      return html`
        <sl-tooltip content=${description} placement="bottom-start" hoist>
          <span class="role-badge member" tabindex="0">Hub Member (viewing as member)</span>
        </sl-tooltip>
      `;
    }
    const info = role ? HUB_ROLE_BADGES.get(role) : undefined;
    if (!info) return nothing;
    return html`
      <sl-tooltip content=${info.description} placement="bottom-start" hoist>
        <span class="role-badge ${role}" tabindex="0">${info.label}</span>
      </sl-tooltip>
    `;
  }

  private isInboxActive(): boolean {
    return INBOX_CHILD_ROUTES.some((route) => this.isActive(route));
  }

  private isActive(path: string): boolean {
    const pathname = this.currentPath.split(/[?#]/, 1)[0] || '';
    return pathname === path || pathname.startsWith(path + '/');
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-profile-nav': ScionProfileNav;
  }
}
