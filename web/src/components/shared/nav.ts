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

import type { User } from '../../shared/types.js';
import { loadAdminStatus } from '../../client/admin-status.js';
import {
  fetchProjectGitHub,
  getProjectGitHubVisibility,
  isProjectGitHubVisible,
  PROJECT_GITHUB_VISIBILITY_EVENT,
  type ProjectGitHubVisibilityDetail,
} from '../../client/project-github.js';
import {
  INBOX_SUMMARY_CHANGED_EVENT,
  ensureInboxSummaryStarted,
  formatInboxSummaryBadge,
} from '../../client/inbox-summary-loader.js';
import {
  ACCESS_CONSTRAINTS_FLAG,
  ARTIFACTS_FLAG,
  FEATURE_FLAGS_CHANGED_EVENT,
  INBOX_DASHBOARD_FLAG,
  isFeatureEnabled,
  isInboxDashboardEnabled,
  SYSTEM_ONE_FLAG,
  TOKENOMICS_PRICING_FLAG,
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
    title: 'Overview',
    items: [
      { path: '/', label: 'Dashboard', icon: 'house' },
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
    title: 'Management',
    items: [
      { path: '/projects', label: 'Projects', icon: 'folder' },
      { path: '/agents', label: 'Agents', icon: 'cpu' },
      { path: '/brokers', label: 'Brokers', icon: 'hdd-rack' },
      { path: '/skills', label: 'Skills', icon: 'book' },
      {
        path: '/artifacts',
        label: 'Artifacts',
        icon: 'file-earmark-richtext',
        flag: ARTIFACTS_FLAG,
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
      { path: '/admin/branding', label: 'Branding', icon: 'palette' },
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
   * Hide the collapse toggle (e.g. inside mobile drawer)
   */
  @property({ type: Boolean })
  hideCollapse = false;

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

  private readonly onFeatureFlagsChanged = (): void => {
    if (isInboxDashboardEnabled()) {
      ensureInboxSummaryStarted(this.user?.id || undefined);
    }
    this.requestUpdate();
  };

  private readonly onInboxSummaryChanged = (): void => {
    this.requestUpdate();
  };

  private readonly onProjectGitHubVisibility = (e: Event): void => {
    const detail = (e as CustomEvent<ProjectGitHubVisibilityDetail>).detail;
    if (!detail) return;
    const activeProjectId = projectIdFromNavPath(this.currentPath);
    if (activeProjectId && detail.projectId === activeProjectId) {
      this.githubNavProjectId = detail.visible ? activeProjectId : null;
    }
  };

  override connectedCallback(): void {
    super.connectedCallback();
    window.addEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.onFeatureFlagsChanged);
    window.addEventListener(INBOX_SUMMARY_CHANGED_EVENT, this.onInboxSummaryChanged);
    window.addEventListener(PROJECT_GITHUB_VISIBILITY_EVENT, this.onProjectGitHubVisibility);
    if (isInboxDashboardEnabled()) {
      ensureInboxSummaryStarted(this.user?.id || undefined);
    }
  }

  override disconnectedCallback(): void {
    window.removeEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.onFeatureFlagsChanged);
    window.removeEventListener(INBOX_SUMMARY_CHANGED_EVENT, this.onInboxSummaryChanged);
    window.removeEventListener(PROJECT_GITHUB_VISIBILITY_EVENT, this.onProjectGitHubVisibility);
    super.disconnectedCallback();
  }

  override willUpdate(changedProperties: Map<PropertyKey, unknown>): void {
    if (changedProperties.has('currentPath')) {
      const projectId = projectIdFromNavPath(this.currentPath);
      if (projectId !== this.githubCheckProjectId) {
        this.githubNavProjectId =
          projectId && getProjectGitHubVisibility(projectId) ? projectId : null;
      }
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
      void this.checkProjectGitHubNav();
    }
  }

  private async checkProjectGitHubNav(): Promise<void> {
    const projectId = projectIdFromNavPath(this.currentPath);
    if (projectId === this.githubCheckProjectId) return;
    this.githubCheckProjectId = projectId;
    if (!projectId) return;

    const known = getProjectGitHubVisibility(projectId);
    if (known !== undefined) {
      this.githubNavProjectId = known ? projectId : null;
      return;
    }

    // Only fetch directly from nav when on the GitHub subpage itself; other
    // project pages (detail, settings) resolve visibility when the project has
    // a git remote and broadcast via PROJECT_GITHUB_VISIBILITY_EVENT so
    // hub-managed projects without a remote make zero extra requests.
    const pathname = this.currentPath.split(/[?#]/, 1)[0];
    if (!pathname.match(/^\/projects\/[^/]+\/github$/)) {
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
      opacity: 1;
      transition: opacity var(--scion-transition-normal, 250ms ease);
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

    .nav-section-title {
      font-size: 0.6875rem;
      font-weight: 600;
      text-transform: uppercase;
      letter-spacing: 0.05em;
      color: var(--scion-text-muted, #64748b);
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
      font-weight: 600;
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

    .nav-link.active {
      background: var(--scion-primary, #3b82f6);
      color: var(--scion-primary-text, #ffffff);
    }

    .nav-link.active:hover {
      background: var(--scion-primary-hover, #2563eb);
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

    .nav-link.active .nav-badge {
      background: color-mix(in srgb, var(--scion-primary-text, #ffffff) 22%, transparent);
      color: var(--scion-primary-text, #ffffff);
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

    /* Collapse toggle */
    .collapse-toggle {
      display: flex;
      align-items: center;
      justify-content: center;
      gap: 0.75rem;
      margin: 0.5rem;
      padding: 0.5rem;
      border: 1px solid var(--scion-border, #e2e8f0);
      border-radius: var(--scion-radius, 0.5rem);
      background: transparent;
      color: var(--scion-text-muted, #64748b);
      cursor: pointer;
      font-size: 0.875rem;
      font-weight: 500;
      transition: all 0.15s ease;
    }

    .collapse-toggle:hover {
      background: var(--scion-bg-subtle, #f1f5f9);
      color: var(--scion-text, #1e293b);
    }

    .collapse-toggle sl-icon {
      font-size: 1.125rem;
      flex-shrink: 0;
      transition: transform var(--scion-transition-normal, 250ms ease);
    }

    :host([collapsed]) .collapse-toggle sl-icon {
      transform: rotate(180deg);
    }

    .collapse-toggle-text {
      overflow: hidden;
      text-overflow: ellipsis;
      white-space: nowrap;
      opacity: 1;
      transition: opacity var(--scion-transition-normal, 250ms ease);
    }

    :host([collapsed]) .collapse-toggle-text {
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

    /* Smooth width transition */
    :host {
      transition: width var(--scion-transition-normal, 250ms ease);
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

  override render() {
    return html`
      <div class="logo">
        ${renderSidebarBrand({
          collapsed: this.collapsed,
          subtitleFallback: 'Agent Orchestration',
        })}
      </div>

      <nav class="nav-container" aria-label="Main">
        ${NAV_SECTIONS.map(
          (section) => html`
            <div class="nav-section">
              <div class="nav-section-title">${section.title}</div>
              <ul class="nav-list">
                ${visibleItems(section.items, this.adminStatus).map((item) =>
                  this.renderNavItem(item)
                )}
              </ul>
            </div>
          `
        )}
        ${this.githubNavProjectId
          ? html`
              <div class="nav-section project-section" data-testid="nav-project-section">
                <div class="nav-section-title">Project</div>
                <ul class="nav-list">
                  ${this.renderNavItem({
                    path: `/projects/${encodeURIComponent(this.githubNavProjectId)}/github`,
                    label: 'GitHub',
                    icon: 'github',
                  })}
                </ul>
              </div>
            `
          : nothing}
        ${this.renderAdminSection()}
      </nav>

      ${renderAttribution('sidebar-attribution')}
      ${this.hideCollapse
        ? ''
        : html`
            <button
              class="collapse-toggle"
              @click=${(): void => this.handleCollapseToggle()}
              aria-label=${this.collapsed ? 'Expand sidebar' : 'Collapse sidebar'}
              title=${this.collapsed ? 'Expand sidebar' : 'Collapse sidebar'}
            >
              <sl-icon name="chevron-left"></sl-icon>
              <span class="collapse-toggle-text">Collapse</span>
            </button>
          `}
    `;
  }

  private renderNavItem(item: NavItem): TemplateResult {
    const badge = item.badge?.() ?? null;
    const tooltipContent = badge ? `${item.label} (${badge})` : item.label;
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
            class="nav-link ${this.isActive(item.path) ? 'active' : ''}"
            aria-label=${badge ? `${item.label} (${badge} waiting)` : nothing}
            @click=${(e: Event) => this.handleNavClick(e, item.path)}
          >
            <sl-icon name="${item.icon}"></sl-icon>
            <span class="nav-link-text">${item.label}</span>
            ${badge
              ? html`<span class="nav-badge" data-nav-badge aria-hidden="true">${badge}</span>`
              : nothing}
          </a>
        </sl-tooltip>
      </li>
    `;
  }

  /**
   * Check if a path is currently active
   */
  private isActive(path: string): boolean {
    if (path === '/') {
      return this.currentPath === '/';
    }
    return this.currentPath.startsWith(path);
  }

  private handleCollapseToggle(): void {
    this.dispatchEvent(
      new CustomEvent('sidebar-toggle', {
        bubbles: true,
        composed: true,
      })
    );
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
