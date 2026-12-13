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
 * Project GitHub page (`/projects/:id/github`, M1.5).
 *
 * Hosts the unified project-scoped GitHub UI:
 * - Shared status header (connected repo, App handle, readiness/routing extension points)
 * - Tabs: Agent access and Connection (plus a clean extension point for M5.1's Automation tab)
 * - Disconnected projects land on Connection with other tabs disabled ("connect first")
 * - Hidden (renders 404) when the remote is not on the App host or the App is not configured
 */

import { LitElement, html, css, nothing, type TemplateResult } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';

import type { PageData, ProjectGitHubInfo } from '../../shared/types.js';
import { apiFetch, extractApiError } from '../../client/api.js';
import {
  fetchProjectGitHubResult,
  isProjectGitHubConnected,
  isProjectGitHubVisible,
} from '../../client/project-github.js';
import { current, projectTrail, projectsRoot, type Named } from '../../client/crumbs.js';
import { replaceSearch } from '../../client/navigation.js';
import { dispatchPageTitle } from '../../client/page-title.js';
import { projectDisplayName, projectLabelNow } from '../../client/project-label.js';
import {
  FEATURE_FLAGS_CHANGED_EVENT,
  githubTriggersEnabled,
  isFeatureEnabled,
} from '../../utils/feature-flags.js';
import '../shared/breadcrumb.js';
import '../shared/integration-readiness.js';
import type { IntegrationReadiness } from '../shared/integration-readiness.js';
import '../shared/project-github-card.js';
import {
  formatGitHubAssociationSummary,
  formatGitHubInstallationLabel,
} from '../shared/project-github-card.js';
import './not-found.js';
import type {
  ProjectGitHubTriggerRoutingView,
  ProjectGitHubTriggerSettings,
} from '../triggers/github/source-settings-types.js';
import {
  clearProjectGitHubTabsForTests,
  getRegisteredProjectGitHubTabs,
  registerProjectGitHubTab,
  resolveGitHubAssociationDisplay,
  subscribeProjectGitHubTabs,
  type ProjectGitHubSummary,
  type ProjectGitHubTabContext,
  type ProjectGitHubTabExtension,
} from './project-github-tabs.js';

export {
  clearProjectGitHubTabsForTests,
  registerProjectGitHubTab,
  type ProjectGitHubTabContext,
  type ProjectGitHubTabExtension,
};

type ProjectSummary = ProjectGitHubSummary;

/** Matches `WarningGitHubTriggersMultiProjectRepo` in `pkg/hub/handlers_github_trigger_settings.go`. */
const WARNING_MULTI_PROJECT_REPO = 'multi_project_repo';

interface GitHubRoutingSummary {
  text: string;
  isWarning: boolean;
}

/**
 * Formats the project-scoped repository routing view for the Project GitHub
 * page header (`GET /api/v1/projects/{id}/trigger-sources/github`).
 * Kept page-local so `project-github.ts` has no value import into the
 * Automation tab chunk (avoiding a shared Rollup chunk in `main.js`).
 */
function formatGitHubRoutingSummary(
  repo: string,
  routing: ProjectGitHubTriggerRoutingView | null | undefined,
  warnings?: string[]
): GitHubRoutingSummary | null {
  if (!routing) return null;
  const otherProjects = Array.isArray(routing.other_projects) ? routing.other_projects : [];
  const repoLabel = repo || 'this repository';

  if (routing.primary_project?.name) {
    const primaryName = routing.primary_project.name;
    const suffix = routing.is_primary ? ' (primary project)' : '';
    return {
      text: `Events for ${repoLabel} go to ${primaryName}${suffix}`,
      isWarning: false,
    };
  }

  const hasMultiProjectWarning =
    (Array.isArray(warnings) && warnings.includes(WARNING_MULTI_PROJECT_REPO)) ||
    otherProjects.length > 0;
  if (hasMultiProjectWarning) {
    return {
      text: `Multiple projects share ${repoLabel} — events fan out to all`,
      isWarning: true,
    };
  }

  if (routing.status === 'none') {
    return {
      text: `Events for ${repoLabel} go to this project`,
      isWarning: false,
    };
  }

  return null;
}

@customElement('scion-page-project-github')
export class ScionPageProjectGithub extends LitElement {
  @property({ type: Object })
  pageData: PageData | null = null;

  @property({ type: String })
  projectId = '';

  /**
   * When true, renders embedded inside `<scion-page-project-integrations>`:
   * omits the standalone breadcrumb and page H1, skips dispatching the
   * `'GitHub'` page title, and renders a compact segmented sub-nav instead of
   * a nested `<sl-tab-group>`.
   */
  @property({ type: Boolean })
  embedded = false;

  /** Optional pre-fetched project summary supplied by the Integrations shell. */
  @property({ attribute: false })
  initialProject: ProjectSummary | null = null;

  /** Optional pre-fetched GitHub info supplied by the Integrations shell. */
  @property({ attribute: false })
  initialGitHubInfo: ProjectGitHubInfo | null = null;

  @state() private project: ProjectSummary | null = null;
  @state() private githubInfo: ProjectGitHubInfo | null = null;
  @state() private loading = true;
  @state() private error: string | null = null;
  @state() private notFound = false;
  @state() private activeTab = 'agent-access';
  @state() private triggerReadiness: IntegrationReadiness | null = null;
  @state() private triggerRouting: ProjectGitHubTriggerRoutingView | null = null;
  @state() private triggerWarnings: string[] = [];

  private requestedTabParam: string | null = null;
  private userSelectedTab = false;
  private unsubscribeTabs: (() => void) | null = null;
  private automationRegisterRequested = false;
  private extraReposModuleRequested = false;

  private maybeLoadAutomationTab(): void {
    if (this.automationRegisterRequested || !githubTriggersEnabled()) return;
    this.automationRegisterRequested = true;
    void import('../triggers/github/register.js').catch(() => {
      this.automationRegisterRequested = false;
    });
  }

  private maybeLoadExtraReposSection(): void {
    if (this.extraReposModuleRequested || !isFeatureEnabled('hub.github_extra_repos')) return;
    this.extraReposModuleRequested = true;
    void import('../shared/project-github-extra-repos.js')
      .then(() => {
        this.requestUpdate();
      })
      .catch(() => {
        this.extraReposModuleRequested = false;
      });
  }

  private boundOnTabsOrFlagsChanged = (): void => {
    this.maybeLoadAutomationTab();
    this.maybeLoadExtraReposSection();
    if (!githubTriggersEnabled()) {
      this.triggerReadiness = null;
      this.triggerRouting = null;
      this.triggerWarnings = [];
    }
    if (this.githubInfo) {
      const tabs = this.getTabs();
      const activeStillExists = tabs.some((t) => t.id === this.activeTab);
      if (!this.userSelectedTab || !activeStillExists) {
        this.activeTab = this.resolveActiveTab(this.githubInfo, this.requestedTabParam);
      }
    }
    this.requestUpdate();
  };

  static override styles = css`
    :host {
      display: block;
    }

    .header {
      display: flex;
      align-items: center;
      flex-wrap: wrap;
      gap: 0.75rem;
      margin-bottom: 0.75rem;
    }

    .header sl-icon {
      font-size: 1.5rem;
      color: var(--scion-text);
    }

    .header h1 {
      font-size: 1.5rem;
      font-weight: 700;
      color: var(--scion-text);
      margin: 0;
    }

    .status-header {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 1rem 1.5rem;
      padding: 0.875rem 1.25rem;
      margin-bottom: 1.25rem;
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-lg);
    }

    .status-header-item {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      font-size: 0.875rem;
      color: var(--scion-text);
    }

    .status-header-label {
      font-size: 0.75rem;
      color: var(--scion-text-muted);
    }

    .status-dot {
      display: inline-block;
      width: 10px;
      height: 10px;
      border-radius: var(--scion-radius-full, 9999px);
      flex-shrink: 0;
    }

    .status-dot.ok {
      background: var(--sl-color-success-600);
    }

    .status-dot.degraded {
      background: var(--sl-color-yellow-500);
    }

    .status-dot.error {
      background: var(--sl-color-danger-600);
    }

    .status-dot.disconnected {
      background: var(--scion-text-disabled);
    }

    .header-chip {
      font-size: 0.75rem;
      padding: 0.125rem 0.5rem;
      border-radius: var(--scion-radius-full, 9999px);
      background: var(--scion-bg-subtle);
      color: var(--scion-text-muted);
      border: 1px solid var(--scion-border);
      white-space: nowrap;
    }

    .routing-warning-chip {
      font-size: 0.75rem;
      padding: 0.125rem 0.5rem;
      border-radius: var(--scion-radius-full, 9999px);
      background: var(--scion-badge-warning-bg);
      color: var(--scion-warning-text);
      border: 1px solid var(--scion-warning-border);
    }

    .tab-disabled-hint {
      font-size: 0.75rem;
      color: var(--scion-text-muted);
      margin-left: 0.375rem;
    }

    .tab-panel-body {
      padding-top: 1rem;
    }

    .segmented-bar {
      display: inline-flex;
      flex-wrap: wrap;
      background: var(--scion-bg-subtle);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      padding: 0.1875rem;
      gap: 0.1875rem;
      margin-bottom: 1rem;
    }

    .seg-btn {
      border: none;
      background: transparent;
      color: var(--scion-text-secondary);
      padding: 0.375rem 0.8125rem;
      border-radius: var(--scion-radius-sm);
      font-family: inherit;
      font-weight: 500;
      font-size: 0.8125rem;
      cursor: pointer;
      display: inline-flex;
      align-items: center;
      gap: 0.375rem;
    }

    .seg-btn:hover:not(:disabled) {
      color: var(--scion-text);
    }

    .seg-btn.active {
      background: var(--scion-surface);
      color: var(--scion-text);
      font-weight: 600;
      box-shadow: var(--scion-shadow-sm);
    }

    .seg-btn:disabled {
      opacity: 0.5;
      cursor: not-allowed;
    }

    .seg-panel-body {
      padding-top: 0.25rem;
    }

    .loading-state {
      display: flex;
      flex-direction: column;
      align-items: center;
      justify-content: center;
      padding: 4rem 2rem;
      color: var(--scion-text-muted);
    }

    .loading-state sl-spinner {
      font-size: 2rem;
      margin-bottom: 1rem;
    }

    .error-state {
      text-align: center;
      padding: 3rem 2rem;
      background: var(--scion-surface);
      border: 1px solid var(--sl-color-danger-200);
      border-radius: var(--scion-radius-lg);
    }

    .error-state > sl-icon {
      font-size: 3rem;
      color: var(--sl-color-danger-500);
      margin-bottom: 1rem;
    }

    .error-state h2 {
      font-size: 1.25rem;
      font-weight: 600;
      color: var(--scion-text);
      margin: 0 0 0.5rem 0;
    }

    .error-details {
      font-family: var(--scion-font-mono);
      font-size: 0.875rem;
      background: var(--scion-bg-subtle);
      padding: 0.75rem 1rem;
      border-radius: var(--scion-radius);
      color: var(--sl-color-danger-700);
      margin-bottom: 1rem;
    }
  `;

  private isGitHubRoutePathname(pathname: string): boolean {
    return /\/projects\/[^/]+\/(?:github|integrations(?:\/github)?)\/?$/.test(pathname);
  }

  private boundOnPopState = (): void => {
    if (!this.isGitHubRoutePathname(window.location.pathname)) return;
    const params = new URLSearchParams(window.location.search);
    const tabParam = params.get('tab');
    this.requestedTabParam = tabParam;
    if (!this.githubInfo) return;
    const resolved = this.resolveActiveTab(this.githubInfo, tabParam);
    this.userSelectedTab = Boolean(tabParam);
    if (resolved !== this.activeTab) {
      this.activeTab = resolved;
    }
  };

  /**
   * Switches the active tab and keeps `?tab=<id>` in sync via `replaceState`
   * (so browser Back leaves the page instead of stepping through every tab click).
   * Used by tab clicks and header links (e.g. readiness → Automation).
   */
  selectTab(tabId: string): boolean {
    if (!tabId) return false;
    const tabs = this.getTabs();
    const targetTab = tabs.find((t) => t.id === tabId);
    if (!targetTab) return false;
    if (this.githubInfo) {
      const connected = isProjectGitHubConnected(this.githubInfo);
      if (!connected && targetTab.requiresConnection !== false) return false;
    }
    this.userSelectedTab = true;
    this.requestedTabParam = tabId;
    this.activeTab = tabId;
    this.syncTabInUrl(tabId);
    return true;
  }

  private syncTabInUrl(tabId: string): void {
    try {
      const url = new URL(window.location.href);
      if (!this.isGitHubRoutePathname(url.pathname)) return;
      if (url.searchParams.get('tab') === tabId) return;
      url.searchParams.set('tab', tabId);
      replaceSearch(url.searchParams);
    } catch {
      // Ignore invalid location URLs in constrained test environments.
    }
  }

  override connectedCallback(): void {
    super.connectedCallback();
    this.unsubscribeTabs = subscribeProjectGitHubTabs(this.boundOnTabsOrFlagsChanged);
    window.addEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.boundOnTabsOrFlagsChanged);
    window.addEventListener('popstate', this.boundOnPopState);
    this.maybeLoadAutomationTab();
    this.maybeLoadExtraReposSection();
    this.extractRouteParams();
    if (this.githubInfo) {
      // Preserve in-session mutations across reconnects (e.g. tab switches).
      this.loading = false;
    } else if (this.initialProject && this.initialGitHubInfo) {
      this.project = this.initialProject;
      if (!isProjectGitHubVisible(this.initialGitHubInfo)) {
        this.notFound = true;
      } else {
        this.githubInfo = this.initialGitHubInfo;
        this.activeTab = this.resolveActiveTab(this.initialGitHubInfo, this.requestedTabParam);
      }
      this.loading = false;
    } else {
      void this.loadData();
    }
  }

  override disconnectedCallback(): void {
    this.unsubscribeTabs?.();
    this.unsubscribeTabs = null;
    window.removeEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.boundOnTabsOrFlagsChanged);
    window.removeEventListener('popstate', this.boundOnPopState);
    super.disconnectedCallback();
  }

  override updated(changed: Map<string, unknown>): void {
    if (changed.has('pageData') && this.githubInfo) {
      const params = new URLSearchParams(window.location.search);
      const tabParam = params.get('tab');
      if (tabParam !== this.requestedTabParam) {
        this.requestedTabParam = tabParam;
        this.activeTab = this.resolveActiveTab(this.githubInfo, tabParam);
      }
    }
  }

  private extractRouteParams(): void {
    if (!this.projectId) {
      const path = this.pageData?.path || window.location.pathname;
      const match = path.match(/\/projects\/([^/]+)\/(?:github|integrations(?:\/github)?)/);
      if (match?.[1]) {
        try {
          this.projectId = decodeURIComponent(match[1]);
        } catch {
          this.error = 'Invalid project ID in URL';
        }
      }
    }

    const params = new URLSearchParams(window.location.search);
    this.requestedTabParam = params.get('tab');
  }

  private getTabs(): ProjectGitHubTabExtension[] {
    const builtIn: ProjectGitHubTabExtension[] = [
      {
        id: 'agent-access',
        label: 'Agent Access',
        order: 20,
        requiresConnection: true,
        render: (ctx) => html`
          <scion-project-github-card
            .projectId=${ctx.projectId}
            .info=${ctx.info}
            section="permissions"
            @github-info-changed=${(e: CustomEvent<{ info: ProjectGitHubInfo }>) => {
              ctx.onInfoChanged(e.detail.info);
            }}
          ></scion-project-github-card>
          ${isFeatureEnabled('hub.github_extra_repos') && ctx.info.extra_repos
            ? html`
                <scion-project-github-extra-repos
                  .projectId=${ctx.projectId}
                  .info=${ctx.info}
                  @github-info-changed=${(e: CustomEvent<{ info: ProjectGitHubInfo }>) => {
                    ctx.onInfoChanged(e.detail.info);
                  }}
                ></scion-project-github-extra-repos>
              `
            : nothing}
        `,
      },
      {
        id: 'connection',
        label: 'Connection',
        order: 30,
        requiresConnection: false,
        render: (ctx) => html`
          <scion-project-github-card
            .projectId=${ctx.projectId}
            .projectSlug=${ctx.project?.slug || ''}
            .info=${ctx.info}
            section="connection"
            @github-info-changed=${(e: CustomEvent<{ info: ProjectGitHubInfo }>) => {
              ctx.onInfoChanged(e.detail.info);
            }}
          ></scion-project-github-card>
        `,
      },
    ];

    const extras = getRegisteredProjectGitHubTabs();
    return [...extras, ...builtIn].sort((a, b) => a.order - b.order);
  }

  private resolveActiveTab(info: ProjectGitHubInfo, preferred?: string | null): string {
    const connected = isProjectGitHubConnected(info);
    if (!connected) {
      return 'connection';
    }
    const tabs = this.getTabs();
    if (preferred && tabs.some((t) => t.id === preferred)) {
      return preferred;
    }
    return tabs[0]?.id ?? 'agent-access';
  }

  private async loadData(): Promise<void> {
    if (!this.projectId) {
      this.error = 'No project ID found in URL';
      this.loading = false;
      return;
    }

    this.loading = true;
    this.error = null;
    this.notFound = false;

    try {
      const [projRes, ghRes] = await Promise.all([
        apiFetch(`/api/v1/projects/${encodeURIComponent(this.projectId)}`),
        fetchProjectGitHubResult(this.projectId),
      ]);

      if (!this.isConnected) return;

      if (projRes.status === 404) {
        this.notFound = true;
        return;
      }
      if (!projRes.ok) {
        throw new Error(await extractApiError(projRes, `HTTP ${projRes.status}`));
      }

      this.project = (await projRes.json()) as ProjectSummary;

      if (!ghRes.ok) {
        if (ghRes.status === 404) {
          this.notFound = true;
          return;
        }
        throw new Error(ghRes.error || 'Failed to load GitHub integration');
      }

      if (!isProjectGitHubVisible(ghRes.info)) {
        this.notFound = true;
        return;
      }

      this.githubInfo = ghRes.info;
      this.activeTab = this.resolveActiveTab(ghRes.info, this.requestedTabParam);
      if (!this.embedded) {
        dispatchPageTitle(this, 'GitHub', this.project.name || this.projectId);
      }
    } catch (err) {
      if (!this.isConnected) return;
      this.error = err instanceof Error ? err.message : 'Failed to load GitHub integration';
    } finally {
      this.loading = false;
    }
  }

  private handleInfoChanged(nextInfo: ProjectGitHubInfo): void {
    this.githubInfo = nextInfo;
    this.dispatchEvent(
      new CustomEvent<{ info: ProjectGitHubInfo }>('project-github-info-changed', {
        detail: { info: nextInfo },
        bubbles: true,
        composed: true,
      })
    );
    if (!isProjectGitHubVisible(nextInfo)) {
      this.notFound = true;
      return;
    }
    if (!isProjectGitHubConnected(nextInfo)) {
      this.activeTab = 'connection';
    }
  }

  private projectNamed(allowPending: boolean): Named | null {
    if (!this.projectId) return null;
    if (this.project) {
      return {
        id: this.projectId,
        label: projectDisplayName(this.project, this.projectId),
      };
    }
    const cached = projectLabelNow(this.projectId);
    return allowPending ? cached : { id: cached.id, label: cached.label };
  }

  private ancestorCrumbs(allowPending: boolean) {
    const project = this.projectNamed(allowPending);
    return project ? projectTrail(project) : [projectsRoot()];
  }

  private handleReadinessLinkClick(e: Event): void {
    if (e instanceof MouseEvent) {
      if (e.button !== 0 || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) {
        return;
      }
    }
    const target = e
      .composedPath()
      .find((n): n is HTMLAnchorElement => n instanceof HTMLAnchorElement);
    if (!target) return;
    if (!this.githubInfo || !isProjectGitHubConnected(this.githubInfo)) return;
    if (this.getTabs().some((t) => t.id === 'automation')) {
      e.preventDefault();
      this.selectTab('automation');
    }
  }

  private handleTriggerSettingsChanged(settings: ProjectGitHubTriggerSettings): void {
    if (!githubTriggersEnabled()) return;
    this.triggerReadiness = settings.readiness ?? null;
    this.triggerRouting = settings.routing ?? null;
    this.triggerWarnings = Array.isArray(settings.warnings) ? settings.warnings : [];
  }

  private renderStatusHeader(info: ProjectGitHubInfo): TemplateResult {
    const connected = isProjectGitHubConnected(info);
    const repo =
      info.remote.owner && info.remote.repo ? `${info.remote.owner}/${info.remote.repo}` : '';
    const associationSummary = connected ? formatGitHubAssociationSummary(info.association) : '';
    const installationLabel = connected ? formatGitHubInstallationLabel(info.association) : '';
    const effectiveReadiness = this.triggerReadiness ?? info.triggers_readiness ?? null;
    const routingSummary =
      connected && githubTriggersEnabled()
        ? formatGitHubRoutingSummary(repo, this.triggerRouting, this.triggerWarnings)
        : null;
    const { dotClass, statusText } = resolveGitHubAssociationDisplay(info);

    return html`
      <div
        class="status-header"
        data-testid="github-status-header"
        @select-github-tab=${
          /* Forward hook for M1.4 header readiness link; no emitter yet. */ (
            e: CustomEvent<{ tab?: string }>
          ) => {
            const tab = e.detail?.tab;
            if (tab) this.selectTab(tab);
          }
        }
      >
        <div class="status-header-item" data-testid="github-header-connection">
          <span class="status-dot ${dotClass}"></span>
          <strong>${statusText}</strong>
        </div>

        ${repo
          ? html`
              <div class="status-header-item" data-testid="github-header-repo">
                <span class="status-header-label">Repository</span>
                <code>${repo}</code>
              </div>
            `
          : nothing}
        ${info.app.slug
          ? html`
              <div class="status-header-item" data-testid="github-header-app">
                <span class="status-header-label">App</span>
                <span class="header-chip">@${info.app.slug}</span>
              </div>
            `
          : nothing}
        ${connected && (installationLabel || associationSummary)
          ? html`
              <div class="status-header-item" data-testid="github-header-association">
                <span class="status-header-label">Installation</span>
                ${installationLabel ? html`<code>${installationLabel}</code>` : nothing}
                ${associationSummary
                  ? html`<span data-testid="github-header-association-basis"
                      >${associationSummary}</span
                    >`
                  : nothing}
              </div>
            `
          : nothing}
        ${effectiveReadiness
          ? (() => {
              const showAutomationLink =
                connected &&
                this.activeTab !== 'automation' &&
                this.getTabs().some((t) => t.id === 'automation');
              return html`
                <div class="status-header-item" data-testid="github-header-readiness">
                  <scion-integration-readiness
                    compact
                    label="Triggers"
                    .readiness=${effectiveReadiness}
                    linkHref=${showAutomationLink
                      ? this.embedded
                        ? `/projects/${encodeURIComponent(this.projectId)}/integrations/github?tab=automation`
                        : `/projects/${encodeURIComponent(this.projectId)}/github?tab=automation`
                      : ''}
                    linkLabel=${showAutomationLink ? 'Automation →' : ''}
                    @click=${(e: Event) => this.handleReadinessLinkClick(e)}
                  ></scion-integration-readiness>
                </div>
              `;
            })()
          : html`<div
              class="status-header-item"
              data-testid="github-header-readiness"
              hidden
            ></div>`}
        <div
          class="status-header-item"
          data-testid="github-header-routing"
          ?hidden=${!routingSummary}
        >
          ${routingSummary
            ? html`
                <span class="status-header-label">Routing</span>
                ${routingSummary.isWarning
                  ? html`<span
                      class="routing-warning-chip"
                      data-testid="github-header-routing-warning"
                      >${routingSummary.text}</span
                    >`
                  : html`<span data-testid="github-header-routing-text"
                      >${routingSummary.text}</span
                    >`}
              `
            : nothing}
        </div>
      </div>
    `;
  }

  private handleSegmentedKeyDown(e: KeyboardEvent, tabs: ProjectGitHubTabExtension[]): void {
    if (e.key !== 'ArrowLeft' && e.key !== 'ArrowRight') return;
    const connected = isProjectGitHubConnected(this.githubInfo);
    const enabledTabs = tabs.filter((t) => connected || t.requiresConnection === false);
    if (enabledTabs.length <= 1) return;
    const idx = enabledTabs.findIndex((t) => t.id === this.activeTab);
    if (idx < 0) return;
    e.preventDefault();
    const delta = e.key === 'ArrowRight' ? 1 : -1;
    const next = enabledTabs[(idx + delta + enabledTabs.length) % enabledTabs.length];
    if (next) {
      this.selectTab(next.id);
      void this.updateComplete.then(() => {
        const btn = this.shadowRoot?.querySelector<HTMLButtonElement>(
          `[data-testid="github-tab-${next.id}"]`
        );
        btn?.focus();
      });
    }
  }

  override render() {
    if (this.notFound) {
      return html`<scion-page-404></scion-page-404>`;
    }

    if (this.loading) {
      return html`
        ${this.embedded
          ? nothing
          : html`<scion-breadcrumb .crumbs=${this.ancestorCrumbs(true)}></scion-breadcrumb>`}
        <div class="loading-state">
          <sl-spinner></sl-spinner>
          <p>Loading GitHub integration...</p>
        </div>
      `;
    }

    if (this.error || !this.githubInfo) {
      return html`
        ${this.embedded
          ? nothing
          : html`<scion-breadcrumb .crumbs=${this.ancestorCrumbs(false)}></scion-breadcrumb>`}
        <div class="error-state">
          <sl-icon name="exclamation-triangle"></sl-icon>
          <h2>Failed to Load</h2>
          <div class="error-details">${this.error || 'Unable to load GitHub integration'}</div>
          <sl-button variant="primary" @click=${() => this.loadData()}>
            <sl-icon slot="prefix" name="arrow-clockwise"></sl-icon>
            Retry
          </sl-button>
        </div>
      `;
    }

    const info = this.githubInfo;
    const connected = isProjectGitHubConnected(info);
    const tabs = this.getTabs();
    const ctx: ProjectGitHubTabContext = {
      projectId: this.projectId,
      project: this.project,
      info,
      onInfoChanged: (next) => this.handleInfoChanged(next),
    };

    if (this.embedded) {
      const activeTabDef = tabs.find((t) => t.id === this.activeTab) ?? tabs[0];
      return html`
        ${this.renderStatusHeader(info)}

        <div
          class="segmented-bar"
          role="tablist"
          aria-label="GitHub sections"
          data-testid="github-tabs"
          @keydown=${(e: KeyboardEvent) => this.handleSegmentedKeyDown(e, tabs)}
        >
          ${tabs.map((tab) => {
            const disabled = !connected && tab.requiresConnection !== false;
            const isActive = this.activeTab === tab.id;
            return html`
              <button
                type="button"
                role="tab"
                class=${isActive ? 'seg-btn active' : 'seg-btn'}
                aria-selected=${isActive ? 'true' : 'false'}
                tabindex=${isActive ? '0' : '-1'}
                data-testid=${`github-tab-${tab.id}`}
                ?active=${isActive}
                ?disabled=${disabled}
                @click=${() => {
                  if (!disabled) this.selectTab(tab.id);
                }}
              >
                ${tab.label}
                ${disabled ? html`<span class="tab-disabled-hint">(connect first)</span>` : nothing}
              </button>
            `;
          })}
        </div>

        <div
          class="seg-panel-body"
          role="tabpanel"
          data-testid=${activeTabDef ? `github-panel-${activeTabDef.id}` : 'github-panel'}
          @github-trigger-settings-changed=${(
            e: CustomEvent<{ settings: ProjectGitHubTriggerSettings }>
          ) => {
            if (e.detail?.settings) {
              this.handleTriggerSettingsChanged(e.detail.settings);
            }
          }}
        >
          ${activeTabDef ? activeTabDef.render(ctx) : nothing}
        </div>
      `;
    }

    return html`
      <scion-breadcrumb
        .crumbs=${[...this.ancestorCrumbs(false), current('GitHub')]}
      ></scion-breadcrumb>

      <div class="header">
        <sl-icon name="github"></sl-icon>
        <h1>GitHub</h1>
      </div>

      ${this.renderStatusHeader(info)}

      <sl-tab-group
        data-testid="github-tabs"
        @github-trigger-settings-changed=${(
          e: CustomEvent<{ settings: ProjectGitHubTriggerSettings }>
        ) => {
          if (e.detail?.settings) {
            this.handleTriggerSettingsChanged(e.detail.settings);
          }
        }}
        @sl-tab-show=${(e: CustomEvent<{ name: string }>) => {
          if (e.target !== e.currentTarget) return;
          const name = e.detail?.name;
          if (!name) return;
          this.selectTab(name);
        }}
      >
        ${tabs.map((tab) => {
          const disabled = !connected && tab.requiresConnection !== false;
          return html`
            <sl-tab
              slot="nav"
              panel=${tab.id}
              data-testid=${`github-tab-${tab.id}`}
              ?active=${this.activeTab === tab.id}
              ?disabled=${disabled}
            >
              ${tab.label}
              ${disabled ? html`<span class="tab-disabled-hint">(connect first)</span>` : nothing}
            </sl-tab>
          `;
        })}
        ${tabs.map(
          (tab) => html`
            <sl-tab-panel
              name=${tab.id}
              data-testid=${`github-panel-${tab.id}`}
              ?active=${this.activeTab === tab.id}
            >
              <div class="tab-panel-body">${tab.render(ctx)}</div>
            </sl-tab-panel>
          `
        )}
      </sl-tab-group>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-page-project-github': ScionPageProjectGithub;
  }
}
