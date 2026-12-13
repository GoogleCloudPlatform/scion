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
 * Project Integrations page shell (`/projects/:id/integrations[/:tab]`).
 *
 * Mirrors `/admin/integrations/*` (`admin-integrations.ts`) with horizontal
 * top tabs, landing directly on the first enabled tab. Gated to project
 * owners/admins (`canAny(caps, 'update', 'delete', 'manage')`); members and
 * viewers receive a clean permission-required state without issuing
 * restricted integration API calls.
 */

import { LitElement, html, css, nothing, type PropertyValues } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';

import {
  can,
  canAny,
  type PageData,
  type Project,
  type ProjectGitHubInfo,
} from '../../shared/types.js';
import { apiFetch, extractApiError } from '../../client/api.js';
import { current, projectTrail, projectsRoot, type Named } from '../../client/crumbs.js';
import { navigateTo, pushUrl, replaceUrl } from '../../client/navigation.js';
import { dispatchPageTitle } from '../../client/page-title.js';
import {
  fetchProjectGitHubResult,
  isProjectGitHubVisible,
  setProjectGitHubVisibility,
} from '../../client/project-github.js';
import { projectDisplayName, projectLabelNow } from '../../client/project-label.js';
import { seedProjectNavContext } from '../../client/project-nav-context.js';
import {
  FEATURE_FLAGS_CHANGED_EVENT,
  jiraIntegrationEnabled,
  projectSshKeyEnabled,
  scmMultiProviderEnabled,
  systemOneEnabled,
} from '../../utils/feature-flags.js';
import '../shared/breadcrumb.js';
import {
  PROJECT_REMOTE_UPDATED_EVENT,
  type ProjectRemoteUpdatedDetail,
} from '../../client/git-remote.js';
import './not-found.js';
import {
  PROJECT_INTEGRATION_TABS,
  legacyProjectIntegrationRedirect,
  parseProjectIntegrationsRoute,
  type ProjectIntegrationTab,
} from './project-integrations-tabs.js';

export {
  PROJECT_INTEGRATION_TABS,
  legacyProjectIntegrationRedirect,
  parseProjectIntegrationsRoute,
} from './project-integrations-tabs.js';

@customElement('scion-page-project-integrations')
export class ScionPageProjectIntegrations extends LitElement {
  @property({ type: Object })
  pageData?: PageData;

  @property({ type: String })
  projectId = '';

  @state() private project: Project | null = null;
  @state() private githubInfo: ProjectGitHubInfo | null = null;
  @state() private canReadJira = false;
  @state() private probingJira = false;
  @state() private loading = true;
  @state() private error: string | null = null;
  @state() private notFound = false;
  @state() private permissionDenied = false;
  @state() private activeTabId = '';
  @state() private loadedTabs = new Set<string>();
  @state() private loadErrors = new Map<string, string>();

  private tabElements = new Map<string, HTMLElement>();
  private loadSeq = 0;

  private popstateHandler = (): void => {
    this.syncFromLocation();
    if (!this.loading && !this.permissionDenied && !this.notFound && !this.error) {
      this.reconcileActiveTab(false);
      void this.ensureActiveTabLoaded();
    }
  };

  private remoteUpdatedHandler = (e: Event): void => {
    const detail = (e as CustomEvent<ProjectRemoteUpdatedDetail>).detail;
    if (!this.projectId || this.loading || this.permissionDenied || this.notFound || this.error) {
      return;
    }
    if (detail?.project && detail.project.id && detail.project.id !== this.projectId) {
      return;
    }
    void this.handleRemoteUpdated(detail);
  };

  private async handleRemoteUpdated(detail?: ProjectRemoteUpdatedDetail): Promise<void> {
    if (detail?.project) {
      const caps = detail.project._capabilities ?? this.project?._capabilities;
      this.project = caps ? { ...detail.project, _capabilities: caps } : detail.project;
    } else if (detail?.response && this.project) {
      this.project = {
        ...this.project,
        gitRemote: detail.response.next.gitRemote,
        labels: {
          ...(this.project.labels ?? {}),
          'scion.dev/clone-url': detail.response.next.cloneUrl,
        },
      };
    }

    if (this.project?.gitRemote) {
      const ghRes = await fetchProjectGitHubResult(this.projectId);
      if (!this.isConnected) return;
      if (ghRes.ok) {
        this.githubInfo = ghRes.info;
      } else if (ghRes.status === 404) {
        this.githubInfo = null;
        setProjectGitHubVisibility(this.projectId, false);
      }
    } else {
      setProjectGitHubVisibility(this.projectId, false);
      this.githubInfo = null;
    }

    this.reconcileActiveTab(true);
    for (const tab of this.visibleTabs) {
      this.syncMountedElementProps(tab);
    }
    await this.ensureActiveTabLoaded();
  }

  private featureFlagsHandler = (): void => {
    if (!this.loading && !this.permissionDenied && !this.notFound && !this.error) {
      if (
        jiraIntegrationEnabled() &&
        !this.canReadJira &&
        !this.probingJira &&
        this.canManageProject
      ) {
        void this.probeJira().then(() => {
          this.reconcileActiveTab(false);
          void this.ensureActiveTabLoaded();
        });
        return;
      }
      this.reconcileActiveTab(false);
      void this.ensureActiveTabLoaded();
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
      gap: 0.75rem;
      margin-bottom: 0.5rem;
    }

    .header sl-icon {
      color: var(--scion-primary);
      font-size: 1.5rem;
    }

    .header h1 {
      font-size: 1.5rem;
      font-weight: 700;
      color: var(--scion-text);
      margin: 0;
    }

    .header-description {
      color: var(--scion-text-muted);
      font-size: 0.875rem;
      margin: 0 0 1.25rem 0;
    }

    sl-tab-group::part(base) {
      gap: 0;
    }

    sl-tab-group::part(tabs) {
      border-bottom: 1px solid var(--scion-border);
      margin-bottom: 1.25rem;
    }

    sl-tab::part(base) {
      display: inline-flex;
      align-items: center;
      gap: 0.5rem;
    }

    .loading-container {
      display: flex;
      flex-direction: column;
      justify-content: center;
      align-items: center;
      padding: 3rem;
      color: var(--scion-text-muted);
    }

    .loading-container sl-spinner {
      font-size: 2rem;
      margin-bottom: 0.75rem;
    }

    .status-message.error {
      font-size: 0.875rem;
      padding: 0.75rem 1rem;
      border-radius: var(--scion-radius);
      margin-bottom: 1rem;
      background: var(--scion-error-bg);
      color: var(--scion-error-text);
      border: 1px solid var(--scion-error-border);
    }

    .state-card {
      text-align: center;
      padding: 3rem 2rem;
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-lg);
    }

    .state-card.error-card {
      border-color: var(--sl-color-danger-200);
    }

    .state-card > sl-icon {
      font-size: 2.5rem;
      color: var(--scion-text-muted);
      margin-bottom: 0.75rem;
    }

    .state-card.error-card > sl-icon {
      color: var(--sl-color-danger-500);
    }

    .state-card h2 {
      font-size: 1.25rem;
      font-weight: 600;
      color: var(--scion-text);
      margin: 0 0 0.5rem 0;
    }

    .state-card p {
      font-size: 0.875rem;
      color: var(--scion-text-muted);
      margin: 0 auto 1.25rem auto;
      max-width: 32rem;
    }

    .back-link {
      display: inline-flex;
      align-items: center;
      gap: 0.5rem;
      padding: 0.5rem 1rem;
      font-size: 0.875rem;
      font-weight: 500;
      color: var(--scion-text);
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      text-decoration: none;
    }

    .back-link:hover {
      background: var(--scion-bg-subtle);
      border-color: var(--scion-border-hover);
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

  override connectedCallback(): void {
    super.connectedCallback();
    window.addEventListener('popstate', this.popstateHandler);
    window.addEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.featureFlagsHandler);
    this.addEventListener(PROJECT_REMOTE_UPDATED_EVENT, this.remoteUpdatedHandler);
    window.addEventListener(PROJECT_REMOTE_UPDATED_EVENT, this.remoteUpdatedHandler);
    this.syncFromLocation();
    void this.loadData();
  }

  override disconnectedCallback(): void {
    window.removeEventListener('popstate', this.popstateHandler);
    window.removeEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.featureFlagsHandler);
    this.removeEventListener(PROJECT_REMOTE_UPDATED_EVENT, this.remoteUpdatedHandler);
    window.removeEventListener(PROJECT_REMOTE_UPDATED_EVENT, this.remoteUpdatedHandler);
    super.disconnectedCallback();
  }

  override updated(changedProperties: PropertyValues): void {
    super.updated(changedProperties);
    if (
      changedProperties.has('projectId') &&
      changedProperties.get('projectId') !== undefined &&
      changedProperties.get('projectId') !== this.projectId
    ) {
      this.tabElements.clear();
      this.loadedTabs = new Set();
      this.loadErrors = new Map();
      this.project = null;
      this.githubInfo = null;
      this.canReadJira = false;
      this.syncFromLocation();
      void this.loadData();
    }
  }

  private get canManageProject(): boolean {
    return canAny(this.project?._capabilities, 'update', 'delete', 'manage');
  }

  private get visibleTabs(): ProjectIntegrationTab[] {
    const ctx = {
      canManageProject: this.canManageProject,
      canShowGitHub: isProjectGitHubVisible(this.githubInfo),
      canShowSCM: projectSshKeyEnabled() || scmMultiProviderEnabled(),
      canShowJira: jiraIntegrationEnabled() && this.canReadJira,
      canShowSystemOne:
        systemOneEnabled() && can(this.project?._capabilities, 'manage_system_one_instances'),
    };
    return PROJECT_INTEGRATION_TABS.filter((tab) => tab.visible(ctx));
  }

  private syncFromLocation(): void {
    const redirected = legacyProjectIntegrationRedirect(
      window.location.pathname,
      window.location.search
    );
    if (redirected) {
      replaceUrl(redirected);
    }

    const fromLocation = parseProjectIntegrationsRoute(window.location.pathname);
    const { projectId, tabId } = fromLocation.projectId
      ? fromLocation
      : parseProjectIntegrationsRoute(this.pageData?.path || window.location.pathname);
    if (!this.projectId && projectId) {
      this.projectId = projectId;
    }
    if (tabId) {
      this.activeTabId = tabId;
    } else if (!this.activeTabId) {
      const first = this.visibleTabs[0];
      this.activeTabId = first ? first.id : '';
    }
  }

  private reconcileActiveTab(allowUrlReplace: boolean): void {
    const visible = this.visibleTabs;
    if (visible.length === 0) {
      this.activeTabId = '';
      return;
    }
    if (visible.some((t) => t.id === this.activeTabId)) {
      return;
    }
    const first = visible[0];
    this.activeTabId = first.id;
    if (allowUrlReplace && this.projectId) {
      const encodedId = encodeURIComponent(this.projectId);
      const targetPath = `/projects/${encodedId}/integrations/${first.id}`;
      const basePath = `/projects/${encodedId}/integrations`;
      if (window.location.pathname !== targetPath && window.location.pathname !== basePath) {
        const search = window.location.search;
        replaceUrl(search ? `${targetPath}${search}` : targetPath);
      }
    }
  }

  private async loadData(): Promise<void> {
    if (!this.projectId) {
      this.error = 'No project ID found in URL';
      this.loading = false;
      return;
    }

    const seq = ++this.loadSeq;
    const projectId = this.projectId;
    this.loading = true;
    this.error = null;
    this.notFound = false;
    this.permissionDenied = false;

    try {
      const projRes = await apiFetch(`/api/v1/projects/${encodeURIComponent(projectId)}`, {
        authErrors: 'caller',
        suppressAccessDeniedToast: true,
      });

      if (!this.isConnected || seq !== this.loadSeq) return;

      if (projRes.status === 404) {
        this.notFound = true;
        return;
      }
      if (projRes.status === 403) {
        this.permissionDenied = true;
        dispatchPageTitle(this, 'Integrations', projectId);
        return;
      }
      if (!projRes.ok) {
        throw new Error(await extractApiError(projRes, `HTTP ${projRes.status}`));
      }

      const raw = (await projRes.json()) as Project | { project?: Project } | null;
      const project =
        raw && typeof raw === 'object' && 'project' in raw && raw.project
          ? raw.project
          : (raw as Project | null);
      if (!project || typeof project !== 'object') {
        throw new Error('Invalid project data received');
      }

      this.project = project;
      seedProjectNavContext(project);
      dispatchPageTitle(this, 'Integrations', project.name || projectId);

      // Gate strictly to project owners/admins before issuing any integration API calls.
      if (!canAny(project._capabilities, 'update', 'delete', 'manage')) {
        this.permissionDenied = true;
        return;
      }

      const probes: Promise<void>[] = [];

      if (project.gitRemote) {
        probes.push(
          fetchProjectGitHubResult(this.projectId).then((ghRes) => {
            if (!this.isConnected) return;
            if (ghRes.ok) {
              this.githubInfo = ghRes.info;
            } else if (ghRes.status === 404) {
              this.githubInfo = null;
            } else {
              throw new Error(ghRes.error || 'Failed to load GitHub integration');
            }
          })
        );
      } else {
        setProjectGitHubVisibility(this.projectId, false);
        this.githubInfo = null;
      }

      if (jiraIntegrationEnabled()) {
        probes.push(this.probeJira());
      } else {
        this.canReadJira = false;
      }

      await Promise.all(probes);
      if (!this.isConnected || seq !== this.loadSeq) return;

      this.reconcileActiveTab(true);
      await this.ensureActiveTabLoaded();
    } catch (err) {
      if (!this.isConnected || seq !== this.loadSeq) return;
      this.error = err instanceof Error ? err.message : 'Failed to load project integrations';
    } finally {
      if (seq === this.loadSeq) {
        this.loading = false;
      }
    }
  }

  private async probeJira(): Promise<void> {
    if (!this.projectId || !jiraIntegrationEnabled()) {
      this.canReadJira = false;
      this.probingJira = false;
      return;
    }
    this.probingJira = true;
    try {
      const res = await apiFetch(`/api/v1/projects/${encodeURIComponent(this.projectId)}/jira`, {
        suppressAccessDeniedToast: true,
      });
      if (!this.isConnected) return;
      this.canReadJira = res.status !== 404 && res.status !== 401 && res.status !== 403;
    } catch {
      if (!this.isConnected) return;
      this.canReadJira = true;
    } finally {
      this.probingJira = false;
    }
  }

  private async ensureActiveTabLoaded(): Promise<void> {
    const tab = this.visibleTabs.find((t) => t.id === this.activeTabId);
    if (!tab) return;

    if (!this.loadedTabs.has(tab.id)) {
      try {
        await tab.load();
        const nextLoaded = new Set(this.loadedTabs);
        nextLoaded.add(tab.id);
        this.loadedTabs = nextLoaded;
        if (this.loadErrors.has(tab.id)) {
          const nextErrors = new Map(this.loadErrors);
          nextErrors.delete(tab.id);
          this.loadErrors = nextErrors;
        }
      } catch {
        const nextErrors = new Map(this.loadErrors);
        nextErrors.set(tab.id, `Failed to load ${tab.label} integration panel.`);
        this.loadErrors = nextErrors;
      }
    }

    this.syncMountedElementProps(tab);
  }

  private getOrCreateTabElement(tab: ProjectIntegrationTab): HTMLElement {
    let el = this.tabElements.get(tab.id);
    if (!el) {
      el = document.createElement(tab.tag);
      if (tab.id === 'github') {
        el.addEventListener('project-github-info-changed', (e: Event) => {
          const info = (e as CustomEvent<{ info?: ProjectGitHubInfo }>).detail?.info;
          if (info) {
            this.githubInfo = info;
          }
        });
      } else if (tab.id === 'scm') {
        el.addEventListener('manage-secrets', () => {
          if (this.projectId) {
            navigateTo(`/projects/${encodeURIComponent(this.projectId)}/settings?tab=secrets`);
          }
        });
      }
      this.tabElements.set(tab.id, el);
    }
    this.syncElementProps(tab, el);
    return el;
  }

  private syncMountedElementProps(tab: ProjectIntegrationTab): void {
    const el = this.tabElements.get(tab.id);
    if (el) {
      this.syncElementProps(tab, el);
    }
  }

  private syncElementProps(tab: ProjectIntegrationTab, el: HTMLElement): void {
    if (tab.id === 'github') {
      const target = el as HTMLElement & {
        projectId?: string;
        embedded?: boolean;
        pageData?: PageData | null;
        initialProject?: Project | null;
        initialGitHubInfo?: ProjectGitHubInfo | null;
      };
      target.projectId = this.projectId;
      target.embedded = true;
      target.pageData = this.pageData ?? null;
      target.initialProject = this.project;
      target.initialGitHubInfo = this.githubInfo;
    } else if (tab.id === 'scm') {
      const target = el as HTMLElement & {
        projectId?: string;
        gitRemote?: string;
        canEdit?: boolean;
        showSSHKey?: boolean;
        showProviderTokens?: boolean;
      };
      target.projectId = this.projectId;
      target.gitRemote = this.project?.gitRemote || '';
      target.canEdit = canAny(this.project?._capabilities, 'update', 'manage');
      target.showSSHKey = projectSshKeyEnabled();
      target.showProviderTokens = scmMultiProviderEnabled();
    } else if (tab.id === 'jira') {
      const target = el as HTMLElement & { projectId?: string };
      target.projectId = this.projectId;
    } else if (tab.id === 'system') {
      const target = el as HTMLElement & { projectId?: string; canEdit?: boolean };
      target.projectId = this.projectId;
      target.canEdit = canAny(this.project?._capabilities, 'update', 'manage');
    }
  }

  private handleTabShow(e: CustomEvent<{ name: string }>): void {
    if (e.target !== e.currentTarget) return;
    const nextTabId = e.detail?.name;
    if (!nextTabId || nextTabId === this.activeTabId) return;
    if (!this.visibleTabs.some((t) => t.id === nextTabId)) return;

    this.activeTabId = nextTabId;
    const targetPath = `/projects/${encodeURIComponent(this.projectId)}/integrations/${nextTabId}`;
    if (window.location.pathname !== targetPath) {
      pushUrl(targetPath);
    }
    void this.ensureActiveTabLoaded();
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

  private renderTabContent(tab: ProjectIntegrationTab) {
    const err = this.loadErrors.get(tab.id);
    if (err) {
      return html`<div class="status-message error">${err}</div>`;
    }
    if (!this.loadedTabs.has(tab.id)) {
      return html`<div class="loading-container"><sl-spinner></sl-spinner></div>`;
    }
    return this.getOrCreateTabElement(tab);
  }

  override render() {
    if (this.notFound) {
      return html`<scion-page-404></scion-page-404>`;
    }

    if (this.loading) {
      return html`
        <scion-breadcrumb .crumbs=${this.ancestorCrumbs(true)}></scion-breadcrumb>
        <div class="loading-container">
          <sl-spinner></sl-spinner>
          <p>Loading integrations...</p>
        </div>
      `;
    }

    if (this.permissionDenied) {
      const overviewHref = this.projectId
        ? `/projects/${encodeURIComponent(this.projectId)}`
        : '/projects';
      return html`
        <scion-breadcrumb
          .crumbs=${[...this.ancestorCrumbs(false), current('Integrations')]}
        ></scion-breadcrumb>
        <div class="state-card" data-testid="integrations-permission-required">
          <sl-icon name="shield-lock"></sl-icon>
          <h2>Permission Required</h2>
          <p>
            Project integrations are only available to project owners and admins. Contact a project
            administrator if you need to configure integrations for this project.
          </p>
          <a class="back-link" href=${overviewHref}>
            <sl-icon name="arrow-left"></sl-icon>
            Back to Project
          </a>
        </div>
      `;
    }

    if (this.error) {
      return html`
        <scion-breadcrumb
          .crumbs=${[...this.ancestorCrumbs(false), current('Integrations')]}
        ></scion-breadcrumb>
        <div class="state-card error-card">
          <sl-icon name="exclamation-triangle"></sl-icon>
          <h2>Failed to Load</h2>
          <div class="error-details">${this.error}</div>
          <sl-button variant="primary" @click=${() => this.loadData()}>
            <sl-icon slot="prefix" name="arrow-clockwise"></sl-icon>
            Retry
          </sl-button>
        </div>
      `;
    }

    const tabs = this.visibleTabs;

    if (tabs.length === 0) {
      return html`
        <scion-breadcrumb
          .crumbs=${[...this.ancestorCrumbs(false), current('Integrations')]}
        ></scion-breadcrumb>
        <div class="header">
          <sl-icon name="plug"></sl-icon>
          <h1>Integrations</h1>
        </div>
        <div class="state-card" data-testid="integrations-empty-state">
          <sl-icon name="plug"></sl-icon>
          <h2>No Integrations Available</h2>
          <p>
            No project integrations are currently enabled or applicable for this project. Configure
            a GitHub App on the hub or link a repository hosted on the configured GitHub App host to
            manage GitHub integration here.
          </p>
        </div>
      `;
    }

    return html`
      <scion-breadcrumb
        .crumbs=${[...this.ancestorCrumbs(false), current('Integrations')]}
      ></scion-breadcrumb>

      <div class="header">
        <sl-icon name="plug"></sl-icon>
        <h1>Integrations</h1>
      </div>
      <p class="header-description">
        Connect this project to external code hosts, issue trackers, and platform services.
      </p>

      <sl-tab-group
        data-testid="project-integrations-tabs"
        @sl-tab-show=${(e: CustomEvent<{ name: string }>) => this.handleTabShow(e)}
      >
        ${tabs.map(
          (tab) => html`
            <sl-tab
              slot="nav"
              panel=${tab.id}
              data-testid=${`project-integrations-tab-${tab.id}`}
              ?active=${this.activeTabId === tab.id}
            >
              <sl-icon name=${tab.icon}></sl-icon>
              ${tab.label}
            </sl-tab>
          `
        )}
        ${tabs.map(
          (tab) => html`
            <sl-tab-panel
              name=${tab.id}
              data-testid=${`project-integrations-panel-${tab.id}`}
              ?active=${this.activeTabId === tab.id}
            >
              ${this.activeTabId === tab.id ? this.renderTabContent(tab) : nothing}
            </sl-tab-panel>
          `
        )}
      </sl-tab-group>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-page-project-integrations': ScionPageProjectIntegrations;
  }
}
