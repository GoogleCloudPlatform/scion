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
 * Main Application Shell Component
 *
 * Provides the overall layout structure with sidebar navigation and content area.
 * Uses Shoelace components for UI and integrates with shared Scion components.
 */

import { LitElement, html, css, nothing, type TemplateResult } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';
import { keyed } from 'lit/directives/keyed.js';

// Import shared components
import './shared/nav.js';
import './shared/header.js';
import type { User } from '../shared/types.js';
import type { AccessDeniedDetail } from '../client/api.js';
import { showAccessDeniedToast } from '../utils/access-denied.js';
import { performLogout } from '../utils/auth.js';
import { setDocumentTitle, PAGE_TITLE_EVENT } from '../client/page-title.js';
import type { PageTitleDetail } from '../client/page-title.js';
import { onCurrentUserUpdated } from '../client/current-user.js';
import { apiFetch } from '../client/api.js';
import { stateManager } from '../client/state.js';
import { enterAppFrame, exitAppFrame } from './shared/app-frame.js';
import {
  agentSecretsEnabled,
  commandRequestsEnabled,
  decisionsEnabled,
  mcpClientAuthEnabled,
  messagePoliciesEnabled,
  triggersEnabled,
} from '../utils/feature-flags.js';
import {
  TestHubBannerController,
  renderTestHubBanner,
  testHubBannerStyles,
} from './shared/test-hub-banner.js';
import { renderTestIdentityChip, testIdentityChipStyles } from './shared/test-identity-chip.js';

type ViewAsMemberBannerModule = typeof import('./shared/view-as-member-banner.js');
let viewAsMemberBannerModule: ViewAsMemberBannerModule | null = null;
let viewAsMemberBannerPromise: Promise<ViewAsMemberBannerModule> | null = null;

function loadViewAsMemberBanner(): Promise<ViewAsMemberBannerModule> {
  if (viewAsMemberBannerModule) return Promise.resolve(viewAsMemberBannerModule);
  if (!viewAsMemberBannerPromise) {
    const load = import('./shared/view-as-member-banner.js')
      .then((mod) => {
        viewAsMemberBannerModule = mod;
        return mod;
      })
      .catch((err) => {
        if (viewAsMemberBannerPromise === load) viewAsMemberBannerPromise = null;
        throw err;
      });
    viewAsMemberBannerPromise = load;
  }
  return viewAsMemberBannerPromise;
}

/**
 * Page title configuration
 */
const PAGE_TITLES: Record<string, string> = {
  '/': 'Overview',
  '/projects': 'Projects',
  '/agents': 'Agents',
  '/terminals': 'Terminals',
  '/voice': 'Live Assistant',
  '/brokers': 'Brokers',
  '/settings': 'Hub Resources',
  '/admin/scheduler': 'Scheduler',
  '/admin/users': 'Users',
  '/admin/groups': 'Groups',
  '/admin/server-config': 'Server Config',
  '/admin/access-settings': 'Access Settings',
  '/admin/operations-settings': 'Operations Settings',
  '/admin/branding': 'Appearance',
  '/admin/artifact-build-packs': 'Artifact Build Packs',
  '/admin/voice': 'Voice',
  '/profile/voice': 'Microphone / Voice',
  '/admin/federation': 'Federation',
  '/admin/integrations': 'Integrations',
  '/admin/integrations/chat': 'Integrations',
  '/admin/integrations/github': 'Integrations',
  '/admin/integrations/jira': 'Integrations',
  '/admin/integrations/scim': 'Integrations',
  '/admin/integrations/scm-providers': 'Integrations',
  '/admin/integrations/skill-registries': 'Integrations',
  '/admin/system-one': 'System One Providers',
  '/admin/roles': 'Roles',
  '/admin/role-bindings': 'Role Bindings',
  '/admin/access-boundaries': 'Access Constraints',
  '/admin/quotas': 'Quotas',
  '/admin/pricing': 'Pricing',
  '/admin/monitoring': 'Monitoring',
  '/admin/monitoring/health': 'Monitoring',
  '/admin/monitoring/metrics': 'Monitoring',
  '/admin/monitoring/diagnostics': 'Monitoring',
  '/admin/maintenance': 'Maintenance',
  '/skills': 'Skills',
  '/github-app/installed': 'GitHub App Setup',
  '/onboarding': 'Setup',
};

@customElement('scion-app')
export class ScionApp extends LitElement {
  /**
   * Current authenticated user
   */
  @property({ type: Object })
  user: User | null = null;

  /**
   * Current URL path for navigation highlighting
   */
  @property({ type: String })
  currentPath = '/';

  /**
   * Whether the mobile drawer is open
   */
  @state()
  _drawerOpen = false;

  @state()
  _sidebarCollapsed = false;

  @state()
  private _viewAsMemberBanner: ViewAsMemberBannerModule | null = viewAsMemberBannerModule;

  /** Bound listener references for cleanup */
  private _accessDeniedHandler = this.handleAccessDenied.bind(this);
  private _pageTitleHandler = this.handlePageTitle.bind(this);
  private _ssePausedHandler = (): void => {
    this._ssePaused = stateManager.isSsePaused;
  };

  @state()
  private _ssePaused = false;

  /** The test-hub banner's status (shared/test-hub-banner.ts). */
  private _testHubBanner = new TestHubBannerController(this);

  static override styles = css`
    ${testHubBannerStyles}
    ${testIdentityChipStyles}

    :host {
      display: flex;
      flex-direction: column;
      height: var(--scion-app-height, 100dvh);
      background: var(--scion-bg, #f8fafc);
      touch-action: manipulation;
    }

    .sse-paused-banner {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 0.75rem;
      padding: 0.375rem 1rem;
      background: var(--scion-surface);
      border-bottom: 1px solid var(--scion-border);
      color: var(--scion-text-muted);
      font-size: 0.8125rem;
    }

    .sse-paused-resume {
      background: transparent;
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      color: var(--scion-text);
      font-size: 0.75rem;
      padding: 0.1875rem 0.625rem;
      cursor: pointer;
    }

    .sse-paused-resume:hover {
      border-color: var(--scion-primary);
      color: var(--scion-primary);
    }

    /* Desktop sidebar */
    :host([immersive]) scion-header,
    :host([immersive]) .sidebar {
      display: none;
    }
    :host([immersive]) .content {
      padding: 0;
      overflow: hidden;
    }
    :host([immersive]) .content-inner {
      max-width: none;
      width: 100%;
      height: 100%;
      display: flex;
      flex-direction: column;
      min-height: 0;
    }
    .sidebar {
      display: flex;
      flex-shrink: 0;
      min-height: 0;
      /* Landscape on a notched phone (the page uses viewport-fit=cover):
         the nav moves clear of the notch and the home indicator, and the
         sidebar paints the nav's surface under the gaps. 0 elsewhere. */
      box-sizing: border-box;
      padding-left: env(safe-area-inset-left, 0px);
      padding-bottom: env(safe-area-inset-bottom, 0px);
      background: var(--scion-surface, #ffffff);
    }

    scion-header {
      flex-shrink: 0;
    }
    @media (max-width: 768px) {
      .sidebar {
        display: none;
      }
    }

    /* Hide mobile drawer until Shoelace is loaded */
    /* This prevents SSR from rendering a visible duplicate nav */
    sl-drawer:not(:defined) {
      display: none;
    }

    /* Mobile drawer */
    /* The drawer grows by the left inset and pads it, so the nav keeps its
       width and clears the notch in landscape. 0 elsewhere. */
    .mobile-drawer {
      --size: calc(280px + env(safe-area-inset-left, 0px));
    }

    .mobile-drawer::part(body) {
      padding: 0;
    }
    .mobile-drawer::part(panel) {
      background: var(--scion-surface, #ffffff);
      padding-left: env(safe-area-inset-left, 0px);
      box-sizing: border-box;
    }

    .mobile-drawer::part(close-button) {
      color: var(--scion-text, #1e293b);
    }

    .mobile-drawer::part(close-button):hover {
      color: var(--scion-primary, #3b82f6);
    }

    /* Main content area */
    .main {
      flex: 1;
      display: flex;
      min-height: 0;
      min-width: 0; /* Prevent flex overflow */
    }

    /* Content wrapper */
    .content {
      flex: 1;
      /* The artifact page's sticky review toolbar (.g-sticky) offsets its top
         by this top padding, and by the 1rem at 640px below: change both. */
      padding: 1.5rem;
      /* The last of the scrolled content clears the home indicator (the
         page uses viewport-fit=cover); the inset is 0 elsewhere. */
      padding-bottom: max(1.5rem, env(safe-area-inset-bottom, 0px));
      /* Likewise clear of the notch and rounded corners in landscape. The
         right edge always meets the screen; the left only once the sidebar
         gives way to the drawer (below), as the sidebar takes the left
         inset itself. */
      padding-right: max(1.5rem, env(safe-area-inset-right, 0px));
      overflow: auto;
      overscroll-behavior: contain;
      display: flex;
      flex-direction: column;
    }

    @media (max-width: 768px) {
      .content {
        padding-left: max(1.5rem, env(safe-area-inset-left, 0px));
      }
    }

    @media (max-width: 640px) {
      .content {
        padding: 1rem;
        padding-bottom: max(1rem, env(safe-area-inset-bottom, 0px));
        padding-inline: max(1rem, env(safe-area-inset-left, 0px))
          max(1rem, env(safe-area-inset-right, 0px));
      }
    }

    /* Max width container */
    .content-inner {
      max-width: var(--scion-content-max-width, 1400px);
      margin: 0 auto;
      width: 100%;
      flex: 1;
      display: flex;
      flex-direction: column;
    }

    /* Loading overlay */
    .loading-overlay {
      position: fixed;
      inset: 0;
      display: flex;
      align-items: center;
      justify-content: center;
      background: rgba(255, 255, 255, 0.8);
      z-index: 9999;
      opacity: 0;
      visibility: hidden;
      transition:
        opacity 0.2s ease,
        visibility 0.2s ease;
    }

    .loading-overlay.visible {
      opacity: 1;
      visibility: visible;
    }

    @media (prefers-color-scheme: dark) {
      .loading-overlay {
        background: rgba(15, 23, 42, 0.8);
      }
    }
  `;

  @state() private version = '';

  private async loadVersion(): Promise<void> {
    try {
      const res = await apiFetch('/healthz', { authErrors: 'caller' });
      if (!res.ok) return;
      const data = (await res.json()) as { scionVersion?: string };
      if (typeof data.scionVersion === 'string') this.version = data.scionVersion;
    } catch {
      // A missing health endpoint should not block navigation.
    }
  }

  private _unsubscribeCurrentUser: (() => void) | null = null;

  private _immersiveHandler = (e: CustomEvent<{ active: boolean }>): void => {
    const active = Boolean(e.detail?.active);
    if (active) {
      this.setAttribute('immersive', '');
      this._drawerOpen = false;
    } else {
      this.removeAttribute('immersive');
    }
  };

  override connectedCallback(): void {
    super.connectedCallback();
    enterAppFrame();
    if (this.user && !this.version) void this.loadVersion();
    this._ssePaused = stateManager.isSsePaused;
    stateManager.addEventListener('sse-paused', this._ssePausedHandler);
    window.addEventListener('scion:access-denied', this._accessDeniedHandler as EventListener);
    this.addEventListener(PAGE_TITLE_EVENT, this._pageTitleHandler as EventListener);
    this.addEventListener('scion-immersive-mode', this._immersiveHandler as EventListener);
    this._unsubscribeCurrentUser = onCurrentUserUpdated((u) => {
      if (this.user && this.user.id === u.id) {
        this.user = { ...this.user, name: u.displayName };
      }
    });
    this.updateDocumentTitle();
    try {
      this._sidebarCollapsed = localStorage.getItem('scion-sidebar-collapsed') === 'true';
    } catch {
      // localStorage may be unavailable (SecurityError in restricted contexts)
    }
  }

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    exitAppFrame();
    stateManager.removeEventListener('sse-paused', this._ssePausedHandler);
    window.removeEventListener('scion:access-denied', this._accessDeniedHandler as EventListener);
    this.removeEventListener(PAGE_TITLE_EVENT, this._pageTitleHandler as EventListener);
    this.removeEventListener('scion-immersive-mode', this._immersiveHandler as EventListener);
    this.removeAttribute('immersive');
    this._unsubscribeCurrentUser?.();
    this._unsubscribeCurrentUser = null;
  }

  override updated(changedProperties: Map<string, unknown>): void {
    if (changedProperties.has('currentPath')) {
      this.updateDocumentTitle();
      // Retry a status fetch that failed earlier; a no-op once it is known.
      this._testHubBanner.ensure();
    }
    if (changedProperties.has('user') && this.user?.viewAsMember && !this._viewAsMemberBanner) {
      void loadViewAsMemberBanner()
        .then((mod) => {
          this._viewAsMemberBanner = mod;
        })
        .catch((err: unknown) => {
          console.error('Failed to load View as member banner:', err);
        });
    }
  }

  /**
   * Handle page-title events from detail page components to refine the
   * document title with entity-specific context (project name, agent name, etc.).
   */
  private handlePageTitle(event: CustomEvent<PageTitleDetail>): void {
    const segments = event.detail?.segments;
    if (segments && segments.length > 0) {
      setDocumentTitle(...segments);
    }
  }

  /**
   * Set the document title from the current path-based page title.
   * Detail page components will refine this further via scion:page-title events.
   */
  private updateDocumentTitle(): void {
    const title = this.getPageTitle();
    setDocumentTitle(title);
  }

  private handleAccessDenied(event: CustomEvent<AccessDeniedDetail>): void {
    const detail = event.detail || {};
    // Mark as handled to prevent duplicate toasts if chat-shell is also mounted.
    (detail as Record<string, unknown>)._handled = true;
    showAccessDeniedToast(detail);
  }

  override render(): TemplateResult {
    const pageTitle = this.getPageTitle();

    return html`
      <!-- Test-hub banner: keyed on the path, so every navigation renders
             a fresh element even if the previous one was removed. -->
      ${keyed(this.currentPath, renderTestHubBanner(this._testHubBanner.status))}
      ${this.user?.viewAsMember && this._viewAsMemberBanner
        ? html`<style>
              ${this._viewAsMemberBanner.viewAsMemberBannerStyles.cssText}</style
            >${this._viewAsMemberBanner.renderViewAsMemberBanner(this.user)}`
        : nothing}
      ${renderTestIdentityChip(this.user)}
      ${this._ssePaused
        ? html`<div class="sse-paused-banner" role="status" aria-live="polite">
            <span>Live updates paused (stream limit reached). Refreshing every 60s.</span>
            <button
              type="button"
              class="sse-paused-resume"
              @click=${(): void => stateManager.resumeSseFromPause()}
            >
              Resume
            </button>
          </div>`
        : nothing}
      <scion-header
        .user=${this.user}
        .currentPath=${this.currentPath}
        .pageTitle=${pageTitle}
        .showMobileMenu=${true}
        .railCollapsed=${this._sidebarCollapsed}
        @sidebar-toggle=${(): void => this.handleSidebarToggle()}
        @mobile-menu-toggle=${(): void => this.handleMobileMenuToggle()}
        @logout=${(): void => this.handleLogout()}
      ></scion-header>

      <main class="main">
        <aside class="sidebar">
          <scion-nav
            .version=${this.version}
            .user=${this.user}
            .currentPath=${this.currentPath}
            ?collapsed=${this._sidebarCollapsed}
          ></scion-nav>
        </aside>

        <!-- Mobile Drawer -->
        <sl-drawer
          class="mobile-drawer"
          ?open=${this._drawerOpen}
          placement="start"
          @sl-hide=${(e: Event): void => {
            if (e.target !== e.currentTarget) return;
            this.handleDrawerClose();
          }}
        >
          <scion-nav
            .version=${this.version}
            .user=${this.user}
            .currentPath=${this.currentPath}
            .drawer=${true}
            @nav-click=${(): void => this.handleNavClick()}
          ></scion-nav>
        </sl-drawer>

        <!-- Main Content -->
        <div class="content">
          <div class="content-inner">
            <slot></slot>
          </div>
        </div>
      </main>
    `;
  }

  /**
   * Get the page title based on current path. Matches on the pathname only:
   * currentPath carries the query string (and may carry a hash), which must
   * not turn a valid route into "Page Not Found".
   */
  private getPageTitle(): string {
    const path = this.currentPath.split(/[?#]/, 1)[0];
    // Check for exact match
    if (PAGE_TITLES[path]) {
      return PAGE_TITLES[path];
    }

    // Check for pattern matches
    if (path === '/projects/new') {
      return 'Create Project';
    }
    if (path.match(/^\/projects\/[^/]+\/settings$/)) {
      return 'Project Settings';
    }
    if (path.match(/^\/projects\/[^/]+\/schedules$/)) {
      return 'Schedules';
    }
    if (path.match(/^\/projects\/[^/]+\/integrations(\/.*)?$/)) {
      return 'Integrations';
    }
    if (path.match(/^\/oauth\/consent\/[^/]+$/)) {
      return 'Authorize MCP App';
    }
    if (path.match(/^\/projects\/[^/]+\/github$/)) {
      return 'GitHub';
    }
    if (path.match(/^\/projects\/[^/]+\/triggers$/)) {
      return triggersEnabled() ? 'Triggers' : 'Page Not Found';
    }
    if (path.match(/^\/projects\/[^/]+\/message-policies$/)) {
      return messagePoliciesEnabled() ? 'Message Policies' : 'Page Not Found';
    }
    if (path.match(/^\/projects\/[^/]+\/decisions$/)) {
      return decisionsEnabled() ? 'Decisions' : 'Page Not Found';
    }
    if (path.match(/^\/secret-requests\/[^/]+$/)) {
      return agentSecretsEnabled() ? 'Secret Request' : 'Page Not Found';
    }
    if (path.match(/^\/command-requests\/[^/]+$/)) {
      return commandRequestsEnabled() ? 'Command Request' : 'Page Not Found';
    }
    if (path.match(/^\/projects\/[^/]+\/metrics$/)) {
      return 'Project Metrics';
    }
    if (path.match(/^\/projects\/[^/]+\/artifacts\/[^/]+$/)) {
      return 'Artifact';
    }
    if (path === '/artifacts') {
      return 'Artifacts';
    }
    if (path.match(/^\/projects\/[^/]+\/templates\/[^/]+$/)) {
      return 'Template';
    }
    if (path.startsWith('/projects/')) {
      return 'Project';
    }
    if (path === '/agents/new') {
      return 'Create Agent';
    }
    if (path.match(/^\/agents\/[^/]+\/terminal$/)) {
      return 'Terminal';
    }
    if (path === '/terminals' || path.match(/^\/terminals\/[^/]+$/)) {
      return 'Terminals';
    }
    if (path.match(/^\/agents\/[^/]+\/edit$/)) {
      return 'Edit Agent';
    }
    if (path.match(/^\/agents\/[^/]+\/mcp-auth$/)) {
      return mcpClientAuthEnabled() ? 'MCP Authorization' : 'Page Not Found';
    }
    if (path.startsWith('/agents/')) {
      return 'Agent';
    }
    if (path.startsWith('/brokers/')) {
      return 'Broker';
    }
    if (path.match(/^\/settings\/harness-configs\/[^/]+$/)) {
      return 'Harness Config';
    }
    if (path.match(/^\/settings\/templates\/[^/]+$/)) {
      return 'Template';
    }
    if (path.match(/^\/admin\/groups\/[^/]+$/)) {
      return 'Group';
    }
    if (path.match(/^\/admin\/roles\/[^/]+$/)) {
      return 'Role';
    }
    if (path === '/admin/access-boundaries/new') {
      return 'New Access Constraint';
    }
    if (path.match(/^\/admin\/access-boundaries\/[^/]+\/edit$/)) {
      return 'Edit Access Constraint';
    }
    if (path.match(/^\/admin\/access-boundaries\/[^/]+$/)) {
      return 'Access Constraint';
    }
    if (path.match(/^\/admin\/integrations\/chat\/[^/]+$/)) {
      return 'Integration';
    }
    if (path.match(/^\/admin\/integrations\/skill-registries\/[^/]+$/)) {
      return 'Skill Registry';
    }
    if (path.match(/^\/admin\/integrations\/[^/]+$/)) {
      return 'Integration';
    }
    if (path === '/skills/new') {
      return 'Create Skill';
    }
    if (path.startsWith('/skills/')) {
      return 'Skill';
    }

    return 'Page Not Found';
  }

  private handleSidebarToggle(): void {
    this._sidebarCollapsed = !this._sidebarCollapsed;
    try {
      localStorage.setItem('scion-sidebar-collapsed', String(this._sidebarCollapsed));
    } catch {
      // localStorage may be unavailable (SecurityError in restricted contexts)
    }
  }

  private handleMobileMenuToggle(): void {
    this._drawerOpen = !this._drawerOpen;
  }

  /**
   * Handle drawer close event
   */
  private handleDrawerClose(): void {
    this._drawerOpen = false;
  }

  /**
   * Handle navigation click from nav component
   */
  private handleNavClick(): void {
    // Close drawer on navigation in mobile
    this._drawerOpen = false;
  }

  /**
   * Handle logout action.
   * Delegates to shared performLogout() utility (design doc Section 4.1).
   */
  private handleLogout(): void {
    performLogout();
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-app': ScionApp;
  }
}
