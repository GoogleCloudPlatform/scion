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
 * Sidebar Navigation Component
 *
 * Provides the main sidebar navigation with Shoelace integration
 */

import { LitElement, html, css, nothing, type TemplateResult } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';

import { can, canAny, type Capabilities, type User } from '../../shared/types.js';
import { stateManager } from '../../client/state.js';
import { loadAdminStatus } from '../../client/admin-status.js';
import {
  fetchProjectGitHub,
  getProjectGitHubVisibility,
  isProjectGitHubVisible,
  PROJECT_GITHUB_VISIBILITY_EVENT,
  type ProjectGitHubVisibilityDetail,
} from '../../client/project-github.js';
import {
  ensureProjectNavContext,
  ensureProjectNavDecisionsCount,
  getActiveNavProject,
  getProjectNavContext,
  normalizeNavPathname,
  PROJECT_NAV_CONTEXT_EVENT,
  subscribeProjectNavDecisions,
  type ProjectNavContext,
} from '../../client/project-nav-context.js';
import {
  INBOX_SUMMARY_CHANGED_EVENT,
  ensureInboxSummaryStarted,
  formatInboxSummaryBadge,
} from '../../client/inbox-summary-loader.js';
import {
  ACCESS_CONSTRAINTS_FLAG,
  DECISIONS_FLAG,
  decisionsEnabled,
  DESKTOPS_FLAG,
  FEATURE_FLAGS_CHANGED_EVENT,
  INBOX_DASHBOARD_FLAG,
  isFeatureEnabled,
  isInboxDashboardEnabled,
  jiraIntegrationEnabled,
  MESSAGE_POLICIES_FLAG,
  projectSshKeyEnabled,
  scmMultiProviderEnabled,
  ARTIFACT_BUILD_PACKS_FLAG,
  SYSTEM_ONE_FLAG,
  systemOneEnabled,
  TOKENOMICS_PRICING_FLAG,
  TRIGGERS_FLAG,
} from '../../utils/feature-flags.js';
import {
  type AdminStatus,
  hasAnyPermission,
  NAV_PERMISSION_MAP,
} from '../../lib/admin-permissions.js';
import {
  brandMarkStyles,
  observeBranding,
  renderAttribution,
  renderSidebarBrand,
} from './brand-mark.js';

interface NavItem {
  path: string;
  label: string;
  icon: string;
  /** Feature flag the item needs; the item is hidden while it is off. */
  flag?: string;
  /** Gate permissions (OR). Omitted = no permission gate (main sections) or looked up in NAV_PERMISSION_MAP (admin groups). */
  requires?: string[];
  /** True when the item is visible only to super-admins. */
  superAdminOnly?: boolean;
  /** Optional badge text rendered on the right of the link; hidden when null. */
  badge?: () => string | null;
  /** True when active matching should require an exact pathname match. */
  exact?: boolean;
  /** True when the item is active regardless of URL path (e.g. contextual project route). */
  active?: boolean;
}

interface NavSection {
  title: string;
  items: NavItem[];
}

interface AdminGroup {
  id: 'access' | 'configuration' | 'operations';
  title: string;
  items: NavItem[];
}

/**
 * Navigation sections configuration
 */
const NAV_SECTIONS: NavSection[] = [
  {
    title: 'Workspace',
    items: [
      { path: '/', label: 'Overview', icon: 'house', exact: true },
      {
        path: '/profile/inbox',
        label: 'Inbox',
        icon: 'inbox',
        flag: INBOX_DASHBOARD_FLAG,
        badge: () => formatInboxSummaryBadge(),
      },
    ],
  },
  {
    title: 'Orchestration',
    items: [
      { path: '/projects', label: 'Projects', icon: 'folder' },
      { path: '/agents', label: 'Agents', icon: 'cpu' },
      { path: '/brokers', label: 'Brokers', icon: 'hdd-rack' },
      { path: '/skills', label: 'Skills', icon: 'book' },
      {
        path: '/artifacts',
        label: 'Artifacts',
        icon: 'file-earmark-richtext',
      },
      {
        path: '/settings',
        label: 'Hub Resources',
        icon: 'gear',
        requires: NAV_PERMISSION_MAP['/settings'],
      },
    ],
  },
];

/** The items whose feature flag and optional permission gate are satisfied. */
function visibleItems(items: NavItem[], adminStatus: AdminStatus | null): NavItem[] {
  return items.filter((item) => {
    if (item.flag && !isFeatureEnabled(item.flag)) return false;
    if (item.superAdminOnly) return adminStatus?.isSuperAdmin === true;
    if (item.requires) return hasAnyPermission(adminStatus, item.requires);
    return true;
  });
}

/**
 * Admin nav items that belong to the non-admin "Directory" set.
 * When every visible admin item is in this set, the section renders flat
 * under the title "Directory" instead of "Admin".
 */
const DIRECTORY_PATHS = new Set(['/admin/users', '/admin/groups', '/admin/roles', '/admin/quotas']);

/**
 * Admin nav sub-groups in display order (Access & Identity, Configuration, Operations).
 * Each item is gated by `superAdminOnly`, `requires`, or `NAV_PERMISSION_MAP[item.path]`.
 */
const ADMIN_GROUPS: AdminGroup[] = [
  {
    id: 'access',
    title: 'Access & Identity',
    items: [
      { path: '/admin/access-settings', label: 'Access Settings', icon: 'key' },
      { path: '/admin/users', label: 'Users', icon: 'people' },
      { path: '/admin/groups', label: 'Groups', icon: 'diagram-3' },
      { path: '/admin/roles', label: 'Roles', icon: 'shield-lock' },
      { path: '/admin/role-bindings', label: 'Role Bindings', icon: 'link-45deg' },
      {
        path: '/admin/access-boundaries',
        label: 'Access Constraints',
        icon: 'shield-check',
        flag: ACCESS_CONSTRAINTS_FLAG,
      },
      { path: '/admin/federation', label: 'Federation', icon: 'globe' },
    ],
  },
  {
    id: 'configuration',
    title: 'Configuration',
    items: [
      { path: '/admin/server-config', label: 'Server Config', icon: 'sliders' },
      { path: '/admin/branding', label: 'Appearance', icon: 'palette' },
      {
        path: '/admin/artifact-build-packs',
        label: 'Build Packs',
        icon: 'archive',
        flag: ARTIFACT_BUILD_PACKS_FLAG,
      },
      { path: '/admin/voice', label: 'Voice', icon: 'mic' },
      { path: '/admin/integrations', label: 'Integrations', icon: 'plug' },
      {
        path: '/admin/system-one',
        label: 'System One',
        icon: 'robot',
        flag: SYSTEM_ONE_FLAG,
      },
      { path: '/admin/quotas', label: 'Quotas', icon: 'speedometer2' },
      {
        path: '/admin/pricing',
        label: 'Pricing',
        icon: 'currency-dollar',
        flag: TOKENOMICS_PRICING_FLAG,
      },
    ],
  },
  {
    id: 'operations',
    title: 'Operations',
    items: [
      { path: '/admin/operations-settings', label: 'Operations Settings', icon: 'toggles' },
      { path: '/admin/monitoring', label: 'Monitoring', icon: 'activity' },
      { path: '/admin/scheduler', label: 'Scheduler', icon: 'clock' },
      {
        path: '/admin/maintenance',
        label: 'Maintenance',
        icon: 'wrench-adjustable',
        superAdminOnly: true,
      },
    ],
  },
];

/** Extract a project ID from a dashboard project path (`/projects/:id/...`), excluding `/projects/new`. */
function projectIdFromNavPath(path: string): string | null {
  const pathname = path.split(/[?#]/, 1)[0];
  const m = pathname.match(/^\/projects\/([^/]+)/);
  if (!m || m[1] === 'new') return null;
  try {
    return decodeURIComponent(m[1]);
  } catch {
    return null;
  }
}

@customElement('scion-nav')
export class ScionNav extends LitElement {
  /**
   * Current authenticated user
   */
  @property({ type: Object })
  user: User | null = null;

  /**
   * Current active path for highlighting
   */
  @property({ type: String })
  currentPath = '/';

  /**
   * Whether the navigation is collapsed (mobile/tablet)
   */
  @property({ type: Boolean, reflect: true })
  collapsed = false;

  /**
   * Show the brand inside a mobile drawer
   */
  @property({ type: Boolean })
  drawer = false;

  /**
   * The current user's admin status including per-resource permissions.
   * null when there is no user or the status has not been loaded.
   * The nav uses this to show only the admin items the user has permissions for.
   */
  @state()
  private adminStatus: AdminStatus | null = null;

  /** Tracks the user ID for which admin capabilities were last checked. */
  private adminCheckUserId: string | null = null;

  /** Project ID for which the contextual GitHub nav entry is visible, or null. */
  @state()
  private githubNavProjectId: string | null = null;

  /** Tracks the last project ID checked for GitHub nav visibility. */
  private githubCheckProjectId: string | null = null;

  /** Cached metadata, capabilities, and decisions count for the active project route. */
  @state()
  private projectNavContext: ProjectNavContext | null = null;

  /** Tracks the last project ID synchronized with `project-nav-context`. */
  private projectNavCheckId: string | null = null;

  /** Unsubscribe handle for SSE decision count updates on the active project. */
  private unsubscribeProjectDecisions: (() => void) | null = null;

  private get activeProjectId(): string | null {
    return projectIdFromNavPath(this.currentPath) ?? getActiveNavProject(this.currentPath);
  }

  private readonly onFeatureFlagsChanged = (): void => {
    if (isInboxDashboardEnabled()) {
      ensureInboxSummaryStarted(this.user?.id || undefined);
    }
    const activeProjectId = this.activeProjectId;
    if (activeProjectId && decisionsEnabled()) {
      void ensureProjectNavDecisionsCount(activeProjectId, true);
    }
    this.requestUpdate();
  };

  private readonly onInboxSummaryChanged = (): void => {
    this.requestUpdate();
  };

  private readonly onProjectGitHubVisibility = (e: Event): void => {
    const detail = (e as CustomEvent<ProjectGitHubVisibilityDetail>).detail;
    if (!detail) return;
    const activeProjectId = this.activeProjectId;
    if (activeProjectId && detail.projectId === activeProjectId) {
      this.githubNavProjectId = detail.visible ? activeProjectId : null;
    }
  };

  private readonly onProjectNavContextChanged = (e: Event): void => {
    const detail = (e as CustomEvent<ProjectNavContext | null>).detail;
    const activeProjectId = this.activeProjectId;
    if (detail) {
      if (activeProjectId && detail.projectId === activeProjectId) {
        this.projectNavContext = detail;
      }
      return;
    }
    this.syncActiveProjectPreview(activeProjectId);
    this.syncProjectNavContext();
    void this.checkProjectGitHubNav();
    this.requestUpdate();
  };

  private syncActiveProjectPreview(projectId: string | null): void {
    if (projectId !== this.githubCheckProjectId) {
      this.githubNavProjectId =
        projectId && getProjectGitHubVisibility(projectId) ? projectId : null;
    }
    if (projectId !== this.projectNavCheckId) {
      this.projectNavContext = projectId ? (getProjectNavContext(projectId) ?? null) : null;
    }
  }

  @state() private totals = stateManager.dashboardCounts;
  private readonly refreshTotals = (): void => {
    const next = stateManager.dashboardCounts;
    if (next.projects !== this.totals.projects || next.agents !== this.totals.agents)
      this.totals = next;
  };
  private readonly countEvents = [
    'dashboard-counts',
    'agents-updated',
    'projects-updated',
    'scope-changed',
  ] as const;

  @property() version = '';

  override connectedCallback(): void {
    super.connectedCallback();
    this.refreshTotals();
    for (const event of this.countEvents) stateManager.addEventListener(event, this.refreshTotals);
    window.addEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.onFeatureFlagsChanged);
    window.addEventListener(INBOX_SUMMARY_CHANGED_EVENT, this.onInboxSummaryChanged);
    window.addEventListener(PROJECT_GITHUB_VISIBILITY_EVENT, this.onProjectGitHubVisibility);
    window.addEventListener(PROJECT_NAV_CONTEXT_EVENT, this.onProjectNavContextChanged);
    if (isInboxDashboardEnabled()) {
      ensureInboxSummaryStarted(this.user?.id || undefined);
    }
    this.syncProjectNavContext();
  }

  override disconnectedCallback(): void {
    window.removeEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.onFeatureFlagsChanged);
    window.removeEventListener(INBOX_SUMMARY_CHANGED_EVENT, this.onInboxSummaryChanged);
    window.removeEventListener(PROJECT_GITHUB_VISIBILITY_EVENT, this.onProjectGitHubVisibility);
    window.removeEventListener(PROJECT_NAV_CONTEXT_EVENT, this.onProjectNavContextChanged);
    this.unsubscribeProjectDecisions?.();
    this.unsubscribeProjectDecisions = null;
    this.projectNavCheckId = null;
    for (const event of this.countEvents)
      stateManager.removeEventListener(event, this.refreshTotals);
    super.disconnectedCallback();
  }

  override willUpdate(changedProperties: Map<PropertyKey, unknown>): void {
    if (changedProperties.has('currentPath')) {
      this.syncActiveProjectPreview(this.activeProjectId);
    }
  }

  override updated(changedProperties: Map<PropertyKey, unknown>): void {
    if (changedProperties.has('user')) {
      void this.checkAdminCapabilities();
      if (isInboxDashboardEnabled() && this.user?.id) {
        ensureInboxSummaryStarted(this.user.id);
      }
    }
    if (changedProperties.has('currentPath')) {
      this.syncProjectNavContext();
      void this.checkProjectGitHubNav();
    }
  }

  private syncProjectNavContext(): void {
    const projectId = this.activeProjectId;
    if (projectId && decisionsEnabled()) {
      void ensureProjectNavDecisionsCount(projectId, true);
    }
    if (projectId === this.projectNavCheckId) return;
    this.projectNavCheckId = projectId;
    this.unsubscribeProjectDecisions?.();
    this.unsubscribeProjectDecisions = null;

    if (!projectId) {
      this.projectNavContext = null;
      return;
    }

    const cached = getProjectNavContext(projectId);
    if (cached) {
      this.projectNavContext = cached;
    }

    this.unsubscribeProjectDecisions = subscribeProjectNavDecisions(projectId);
    // On the project detail route (`/projects/:id`), `project-detail.ts` owns
    // fetching `GET /api/v1/projects/:id` and calls `seedProjectNavContext()`
    // on load. Only fetch metadata directly from nav on sub-routes
    // (`/projects/:id/*`) so project detail makes zero duplicate requests.
    const pathname = normalizeNavPathname(this.currentPath);
    if (!/^\/projects\/[^/]+$/.test(pathname)) {
      void ensureProjectNavContext(projectId).then((ctx) => {
        if (this.projectNavCheckId === projectId) {
          this.projectNavContext = ctx;
        }
      });
    }
  }

  private async checkProjectGitHubNav(): Promise<void> {
    const projectId = this.activeProjectId;
    if (projectId === this.githubCheckProjectId) return;
    this.githubCheckProjectId = projectId;
    if (!projectId) return;

    const known = getProjectGitHubVisibility(projectId);
    if (known !== undefined) {
      this.githubNavProjectId = known ? projectId : null;
      return;
    }

    // Only fetch directly from nav when on the Integrations or legacy GitHub
    // subpage itself and the caller has owner/admin capabilities; other project
    // pages (detail, settings) resolve visibility when the project has a git
    // remote and broadcast via PROJECT_GITHUB_VISIBILITY_EVENT so hub-managed
    // projects without a remote (and non-admin members) make zero extra requests.
    const pathname = normalizeNavPathname(this.currentPath);
    if (!pathname.match(/^\/projects\/[^/]+\/(?:github|integrations(?:\/.*)?)$/)) {
      return;
    }
    const caps = this.projectNavContext?.capabilities;
    if (!canAny(caps, 'update', 'delete', 'manage')) {
      return;
    }

    const info = await fetchProjectGitHub(projectId);
    if (this.githubCheckProjectId === projectId && isProjectGitHubVisible(info)) {
      this.githubNavProjectId = projectId;
    }
  }

  /**
   * Load the current user's admin status from the dedicated admin-status
   * endpoint, which returns hub-admin and super-admin flags plus the
   * user's system-scoped permissions.
   *
   * Every signed-in user reads from admin-status (never `user.role === 'admin'`)
   * so there is one source of truth for admin UI visibility, including while
   * "View as member" mode is active.
   */
  private async checkAdminCapabilities(): Promise<void> {
    const userId = this.user?.id ?? null;

    // Skip if we already checked for this user
    if (userId === this.adminCheckUserId) return;
    this.adminCheckUserId = userId;

    // No user = no admin access
    if (!this.user) {
      this.adminStatus = null;
      return;
    }

    // The admin-status response decides which admin items show for super-admins,
    // hub-admins, and custom-role users. The request is shared with the other
    // nav instance and the startup code (client/admin-status.ts).
    const status = await loadAdminStatus(userId);
    // Only apply the result if the user hasn't changed during the fetch.
    if (this.adminCheckUserId === userId) {
      this.adminStatus = status;
    }
  }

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

    :host([collapsed]) {
      width: var(--scion-sidebar-collapsed-width, 64px);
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

    .nav-container {
      flex: 1;
      display: flex;
      flex-direction: column;
      padding: 1rem 0.75rem;
      overflow-y: auto;
      overflow-x: hidden;
      overscroll-behavior: contain;
    }

    .nav-section {
      margin-bottom: 1.5rem;
    }

    .nav-section:last-child {
      margin-bottom: 0;
    }

    .nav-section.admin-section {
      margin-top: auto;
      padding-top: 1rem;
      border-top: 1px solid var(--scion-border, #e2e8f0);
    }

    .nav-section.project-section {
      padding-top: 0.75rem;
      border-top: 1px solid var(--scion-border, #e2e8f0);
    }

    :host([collapsed]) .nav-section.project-section {
      padding-top: 0.375rem;
    }

    .project-back-link {
      padding: 0.375rem 0.75rem;
      margin-bottom: 0.5rem;
      font-size: 0.8125rem;
      color: var(--scion-text-muted, #64748b);
    }

    .project-back-link:hover {
      color: var(--scion-text, #1e293b);
    }

    :host([collapsed]) .project-back-link {
      margin-bottom: 0;
    }

    .project-section-title {
      display: flex;
      align-items: center;
      gap: 0.375rem;
      min-width: 0;
    }

    .project-section-prefix,
    .project-section-sep {
      flex-shrink: 0;
    }

    .project-section-sep {
      opacity: 0.6;
    }

    .project-section-name {
      text-transform: none;
      letter-spacing: normal;
      font-weight: 450;
      color: var(--scion-text-secondary, #475569);
      overflow: hidden;
      text-overflow: ellipsis;
      white-space: nowrap;
      min-width: 0;
    }

    .nav-section-title {
      font-size: 0.8125rem;
      font-weight: 650;
      color: var(--scion-text, #1e293b);
      margin-bottom: 0.5rem;
      padding: 0 0.75rem;
      opacity: 1;
      overflow: hidden;
      white-space: nowrap;
      transition: opacity var(--scion-transition-normal, 250ms ease);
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

    .nav-subheading {
      font-size: 0.75rem;
      font-weight: 500;
      color: var(--scion-text-secondary, #475569);
      padding: 0 0.75rem;
      margin: 0.75rem 0 0.375rem;
      white-space: nowrap;
      overflow: hidden;
    }

    .nav-group:first-of-type .nav-subheading {
      margin-top: 0.25rem;
    }

    .nav-group + .nav-group {
      margin-top: 0.25rem;
    }

    .nav-group-rule {
      height: 1px;
      background: var(--scion-border, #e2e8f0);
      margin: 0.375rem 0.5rem;
    }

    :host([collapsed]) .nav-subheading {
      display: none;
    }

    :host([collapsed]) .nav-group + .nav-group {
      margin-top: 0;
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
      position: relative;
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

    :host([collapsed]) .nav-link {
      justify-content: center;
      padding: 0.5rem;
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

    :host([collapsed]) .nav-link-text {
      opacity: 0;
      width: 0;
      pointer-events: none;
    }

    .nav-total {
      margin-left: auto;
      color: var(--scion-text-muted);
      font-variant-numeric: tabular-nums;
      font-size: 0.8125rem;
    }
    .version {
      padding: 0.5rem 1.5rem;
      color: var(--scion-text-muted);
      font-size: 0.6875rem;
      overflow-wrap: anywhere;
    }
    .nav-badge {
      margin-left: auto;
      min-width: 1.25rem;
      padding: 0 0.375rem;
      border-radius: var(--scion-radius-full, 9999px);
      font-size: 0.6875rem;
      font-weight: 600;
      line-height: 1.25rem;
      text-align: center;
      flex-shrink: 0;
      background: var(--sl-color-primary-100, #dbeafe);
      color: var(--sl-color-primary-700, #1d4ed8);
    }

    :host([collapsed]) .nav-badge {
      position: absolute;
      top: 0.125rem;
      right: 0.25rem;
      margin-left: 0;
      min-width: 1rem;
      padding: 0 0.25rem;
      font-size: 0.625rem;
      line-height: 1rem;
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

    @media (prefers-reduced-motion: no-preference) {
      :host {
        transition: width var(--scion-transition-normal, 250ms ease);
      }
    }
  `;

  constructor() {
    super();
    observeBranding(this);
  }

  private isAdminItemVisible(item: NavItem): boolean {
    if (!this.adminStatus) return false;
    if (item.flag && !isFeatureEnabled(item.flag)) return false;
    if (item.superAdminOnly) return this.adminStatus.isSuperAdmin === true;
    const perms = item.requires ?? NAV_PERMISSION_MAP[item.path];
    return Boolean(perms && hasAnyPermission(this.adminStatus, perms));
  }

  private renderAdminSection(): TemplateResult | typeof nothing {
    if (!this.adminStatus) return nothing;

    const visibleGroups = ADMIN_GROUPS.map((group) => ({
      ...group,
      items: group.items.filter((item) => this.isAdminItemVisible(item)),
    })).filter((group) => group.items.length > 0);

    const allItems = visibleGroups.flatMap((group) => group.items);
    if (allItems.length === 0) return nothing;

    const isDirectory = allItems.every((item) => DIRECTORY_PATHS.has(item.path));

    if (isDirectory) {
      return html`
        <div class="nav-section admin-section">
          <div class="nav-section-title">Directory</div>
          <ul class="nav-list">
            ${allItems.map((item) => this.renderNavItem(item))}
          </ul>
        </div>
      `;
    }

    if (visibleGroups.length === 1) {
      return html`
        <div class="nav-section admin-section">
          <div class="nav-section-title">Admin</div>
          <ul class="nav-list">
            ${allItems.map((item) => this.renderNavItem(item))}
          </ul>
        </div>
      `;
    }

    return html`
      <div class="nav-section admin-section">
        <div class="nav-section-title">Admin</div>
        ${visibleGroups.map(
          (group, index) => html`
            ${this.collapsed && index > 0
              ? html`<div class="nav-group-rule" aria-hidden="true"></div>`
              : nothing}
            <div class="nav-group" data-group="${group.id}">
              <div class="nav-subheading" role="heading" aria-level="3">${group.title}</div>
              <ul class="nav-list">
                ${group.items.map((item) => this.renderNavItem(item))}
              </ul>
            </div>
          `
        )}
      </div>
    `;
  }

  private hasVisibleProjectIntegrations(projectId: string, caps?: Capabilities): boolean {
    if (!canAny(caps, 'update', 'delete', 'manage')) return false;
    if (this.githubNavProjectId === projectId) return true;
    if (projectSshKeyEnabled() || scmMultiProviderEnabled()) return true;
    if (jiraIntegrationEnabled()) return true;
    if (systemOneEnabled() && can(caps, 'manage_system_one_instances')) return true;
    return false;
  }

  private renderProjectSection(projectId: string): TemplateResult {
    const encodedId = encodeURIComponent(projectId);
    const base = `/projects/${encodedId}`;
    const caps = this.projectNavContext?.capabilities;
    const projectName = this.projectNavContext?.name ?? '';
    const waitingCount = this.projectNavContext?.waitingOnYouDecisionsCount ?? 0;

    const projectItems: NavItem[] = [
      {
        path: base,
        label: 'Overview',
        icon: 'grid',
        exact: true,
        active: !projectIdFromNavPath(this.currentPath),
      },
      {
        path: `${base}/decisions`,
        label: 'Decisions',
        icon: 'signpost-split',
        flag: DECISIONS_FLAG,
        badge: () => (waitingCount > 0 ? String(waitingCount) : null),
      },
      {
        path: `${base}/desktops`,
        label: 'Desktops',
        icon: 'window',
        flag: DESKTOPS_FLAG,
      },
      {
        path: `${base}/triggers`,
        label: 'Triggers',
        icon: 'lightning-charge',
        flag: TRIGGERS_FLAG,
      },
    ];

    if (this.hasVisibleProjectIntegrations(projectId, caps)) {
      projectItems.push({
        path: `${base}/integrations`,
        label: 'Integrations',
        icon: 'plug',
      });
    }

    if (canAny(caps, 'read_message_policies', 'manage_message_policies')) {
      projectItems.push({
        path: `${base}/message-policies`,
        label: 'Message Policies',
        icon: 'shield-check',
        flag: MESSAGE_POLICIES_FLAG,
      });
    }

    projectItems.push({
      path: `${base}/metrics`,
      label: 'Metrics',
      icon: 'graph-up',
    });

    if (canAny(caps, 'update', 'delete', 'manage')) {
      projectItems.push({
        path: `${base}/settings`,
        label: 'Settings',
        icon: 'gear',
      });
    }

    const items = visibleItems(projectItems, this.adminStatus);

    return html`
      <div class="nav-section project-section" data-testid="nav-project-section">
        <sl-tooltip
          style="display: block;"
          content="All Projects"
          placement="right"
          ?disabled=${!this.collapsed}
          hoist
        >
          <a
            href="/projects"
            class="nav-link project-back-link"
            data-testid="nav-all-projects"
            aria-label=${this.collapsed ? 'All Projects' : nothing}
            @click=${(e: Event) => this.handleNavClick(e, '/projects')}
          >
            <sl-icon name="arrow-left"></sl-icon>
            <span class="nav-link-text">All Projects</span>
          </a>
        </sl-tooltip>
        ${this.collapsed ? html`<div class="nav-group-rule" aria-hidden="true"></div>` : nothing}
        <div class="nav-section-title project-section-title" title=${projectName || nothing}>
          <span class="project-section-prefix">Project</span>${projectName
            ? html`<span class="project-section-sep" aria-hidden="true">·</span
                ><span class="project-section-name" data-testid="nav-project-name"
                  >${projectName}</span
                >`
            : nothing}
        </div>
        <ul class="nav-list">
          ${items.map((item) => this.renderNavItem(item))}
        </ul>
      </div>
    `;
  }

  override render() {
    const activeProjectId = this.activeProjectId;
    const overviewSection = NAV_SECTIONS[0];
    const managementSection = NAV_SECTIONS[1];

    return html`
      ${this.drawer
        ? html`<div class="logo">
            ${renderSidebarBrand({
              collapsed: this.collapsed,
              subtitleFallback: 'Agent Orchestration',
            })}
          </div>`
        : nothing}

      <nav class="nav-container" aria-label="Main">
        <div class="nav-section">
          <div class="nav-section-title">${overviewSection.title}</div>
          <ul class="nav-list">
            ${visibleItems(overviewSection.items, this.adminStatus).map((item) =>
              this.renderNavItem(item)
            )}
          </ul>
        </div>
        ${activeProjectId
          ? this.renderProjectSection(activeProjectId)
          : html`
              <div class="nav-section">
                <div class="nav-section-title">${managementSection.title}</div>
                <ul class="nav-list">
                  ${visibleItems(managementSection.items, this.adminStatus).map((item) =>
                    this.renderNavItem(item)
                  )}
                </ul>
              </div>
            `}
        ${this.renderAdminSection()}
      </nav>

      ${renderAttribution('sidebar-attribution')}
      ${this.version && !this.collapsed
        ? html`<div class="version">${this.version}</div>`
        : nothing}
    `;
  }

  private renderNavItem(item: NavItem): TemplateResult {
    const total =
      item.path === '/projects'
        ? this.totals.projects
        : item.path === '/agents'
          ? this.totals.agents
          : undefined;
    const badge = item.badge?.() ?? null;
    const overview =
      item.label === 'Overview'
        ? item.path === '/'
          ? 'Workspace overview'
          : 'Project overview'
        : undefined;
    const tooltipContent =
      total !== undefined
        ? `${item.label} · ${total}`
        : badge
          ? `${item.label} (${badge})`
          : (overview ?? item.label);
    const active = this.isActive(item);
    return html`
      <li class="nav-item">
        <sl-tooltip
          style="display: block;"
          content="${tooltipContent}"
          placement="right"
          ?disabled=${!this.collapsed}
          hoist
        >
          <a
            href="${item.path}"
            class="nav-link ${active ? 'active' : ''}"
            aria-current=${active ? 'page' : nothing}
            aria-label=${badge ? `${item.label} (${badge} waiting)` : (overview ?? nothing)}
            @click=${(e: Event) => this.handleNavClick(e, item.path)}
          >
            <sl-icon name="${item.icon}"></sl-icon>
            <span class="nav-link-text">${item.label}</span>
            ${total !== undefined && !this.collapsed
              ? html`<span class="nav-total">${total}</span>`
              : nothing}
            ${badge
              ? html`<span class="nav-badge" data-nav-badge aria-hidden="true">${badge}</span>`
              : nothing}
          </a>
        </sl-tooltip>
      </li>
    `;
  }

  /**
   * Check if a nav item is currently active
   */
  private isActive(item: NavItem): boolean {
    if (item.active) return true;
    const pathname = normalizeNavPathname(this.currentPath);
    const target = item.path.replace(/\/+$/, '') || '/';
    if (item.exact || target === '/') {
      return pathname === target;
    }
    return pathname === target || pathname.startsWith(`${target}/`);
  }

  private handleNavClick(e: Event, path: string): void {
    e.preventDefault();
    // Dispatch a custom event for the app shell and router to handle
    this.dispatchEvent(
      new CustomEvent('nav-click', {
        detail: { path },
        bubbles: true,
        composed: true,
      })
    );
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-nav': ScionNav;
  }
}
