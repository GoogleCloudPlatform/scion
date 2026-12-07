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

import { LitElement, html, css, nothing } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';

import { apiFetch } from '../../client/api.js';
import { loadAdminStatus } from '../../client/admin-status.js';
import { pushUrl, replaceUrl } from '../../client/navigation.js';
import { hasAnyPermission, type AdminStatus } from '../../lib/admin-permissions.js';
import type { PageData } from '../../shared/types.js';
import {
  FEATURE_FLAGS_CHANGED_EVENT,
  jiraIntegrationEnabled,
  scimProvisioningEnabled,
  scmMultiProviderEnabled,
} from '../../utils/feature-flags.js';
import {
  INTEGRATION_TABS,
  legacyIntegrationRedirect,
  parseIntegrationsRoute,
  type IntegrationTab,
} from './admin-integrations-tabs.js';

export { integrationSettingsPayload } from './admin-integrations-chat.js';
export {
  INTEGRATION_TABS,
  legacyIntegrationRedirect,
  parseIntegrationsRoute,
} from './admin-integrations-tabs.js';

@customElement('scion-page-admin-integrations')
export class ScionPageAdminIntegrations extends LitElement {
  /** Page data from the router (provides current user id for admin-status lookup). */
  @property({ type: Object }) pageData?: PageData;

  @state() private statusResolved = false;
  @state() private probingGitHub = true;
  @state() private probingJira = false;
  @state() private probingSCIM = false;
  @state() private probingSCMProviders = false;
  @state() private canReadIntegrations = true;
  @state() private canReadGitHubApp = false;
  @state() private canReadJira = false;
  @state() private canReadSCIM = false;
  @state() private canReadSCMProviders = false;
  @state() private canRegisterSkills = false;
  @state() private activeTabId = 'chat';
  @state() private subPath: string | null = null;
  @state() private loadedTabs = new Set<string>();
  @state() private loadErrors = new Map<string, string>();

  private adminStatus: AdminStatus | null = null;
  private tabElements = new Map<string, HTMLElement>();
  private popstateHandler = () => {
    this.syncFromLocation();
    void this.ensureActiveTabLoaded();
  };
  private featureFlagsHandler = () => {
    let triggeredProbe = false;
    if (
      jiraIntegrationEnabled() &&
      this.canReadIntegrations &&
      !this.canReadJira &&
      !this.probingJira
    ) {
      triggeredProbe = true;
      void this.probeJira();
    }
    if (
      scimProvisioningEnabled() &&
      this.hasSCIMReadPermission &&
      !this.canReadSCIM &&
      !this.probingSCIM
    ) {
      triggeredProbe = true;
      void this.probeSCIM().then(() => {
        if (this.canReadSCIM && this.activeTabId === 'scim') {
          void this.ensureActiveTabLoaded();
        }
      });
    }
    if (
      scmMultiProviderEnabled() &&
      this.canReadIntegrations &&
      !this.canReadSCMProviders &&
      !this.probingSCMProviders
    ) {
      triggeredProbe = true;
      void this.probeSCMProviders();
    }
    if (!triggeredProbe) {
      this.requestUpdate();
    }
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
      color: var(--scion-primary, #3b82f6);
      font-size: 1.5rem;
    }

    .header h1 {
      font-size: 1.5rem;
      font-weight: 700;
      color: var(--scion-text, #1e293b);
      margin: 0;
    }

    .header-description {
      color: var(--scion-text-muted, #64748b);
      font-size: 0.875rem;
      margin: 0 0 1.25rem 0;
    }

    sl-tab-group::part(base) {
      gap: 0;
    }

    sl-tab-group::part(tabs) {
      border-bottom: 1px solid var(--scion-border, #e2e8f0);
      margin-bottom: 1.25rem;
    }

    sl-tab::part(base) {
      display: inline-flex;
      align-items: center;
      gap: 0.5rem;
    }

    .loading-container {
      display: flex;
      justify-content: center;
      align-items: center;
      padding: 3rem;
    }

    .status-message.error {
      font-size: 0.875rem;
      padding: 0.75rem 1rem;
      border-radius: var(--scion-radius, 0.5rem);
      margin-bottom: 1rem;
      background: var(--scion-error-bg, #fef2f2);
      color: var(--scion-error-text, #991b1b);
      border: 1px solid var(--scion-error-border, #fca5a5);
    }
  `;

  override connectedCallback(): void {
    super.connectedCallback();
    window.addEventListener('popstate', this.popstateHandler);
    window.addEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.featureFlagsHandler);
    this.syncFromLocation();
    void this.initTabs();
  }

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    window.removeEventListener('popstate', this.popstateHandler);
    window.removeEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.featureFlagsHandler);
  }

  private get hasSCIMReadPermission(): boolean {
    return this.adminStatus === null || hasAnyPermission(this.adminStatus, ['hub.scim.read']);
  }

  private get visibleTabs(): IntegrationTab[] {
    const ctx = {
      canReadIntegrations: this.canReadIntegrations,
      canReadGitHubApp: this.canReadGitHubApp,
      canReadJira: this.canReadJira,
      canReadSCIM: this.canReadSCIM,
      canReadSCMProviders: this.canReadSCMProviders,
      canRegisterSkills: this.canRegisterSkills,
    };
    return INTEGRATION_TABS.filter((tab) => tab.visible(ctx));
  }

  private syncFromLocation(): void {
    const pathname = window.location.pathname;
    const redirected = legacyIntegrationRedirect(pathname);
    if (redirected) {
      replaceUrl(redirected);
    }
    const { tabId, subPath } = parseIntegrationsRoute(window.location.pathname);
    this.subPath = tabId === 'chat' || tabId === 'skill-registries' ? subPath : null;
    if (tabId) {
      this.activeTabId = tabId;
    } else {
      const first = this.visibleTabs[0];
      this.activeTabId = first ? first.id : 'chat';
    }
  }

  private async initTabs(): Promise<void> {
    const userId = this.pageData?.user?.id;
    if (userId) {
      const adminStatus = await loadAdminStatus(userId);
      this.adminStatus = adminStatus;
      if (adminStatus) {
        this.canReadIntegrations = hasAnyPermission(adminStatus, ['hub.integrations.read']);
        this.canRegisterSkills = hasAnyPermission(adminStatus, ['skill.register']);
      }
    }
    this.statusResolved = true;

    // On a detail sub-route (/admin/integrations/chat/{name} or
    // /admin/integrations/skill-registries/{id}) the tab bar is not rendered,
    // so skip the GitHub and Jira probes and load the detail view immediately.
    if (
      this.subPath !== null &&
      ((this.activeTabId === 'chat' && this.canReadIntegrations) ||
        (this.activeTabId === 'skill-registries' && this.canRegisterSkills))
    ) {
      this.probingGitHub = false;
      this.probingJira = false;
      this.probingSCIM = false;
      this.probingSCMProviders = false;
      await this.ensureActiveTabLoaded();
      return;
    }

    // If the currently requested tab is already visible (e.g. Chat), start
    // loading and rendering it immediately without waiting for the GitHub/Jira/SCIM probes.
    const activeAlreadyVisible = this.visibleTabs.some((t) => t.id === this.activeTabId);
    const preloadPromise = activeAlreadyVisible ? this.ensureActiveTabLoaded() : null;

    await Promise.all([
      this.probeGitHub(),
      this.probeJira(),
      this.probeSCIM(),
      this.probeSCMProviders(),
    ]);

    // Ensure activeTabId is actually visible to the caller; fall back to first visible tab.
    const visible = this.visibleTabs;
    if (!visible.some((t) => t.id === this.activeTabId)) {
      const first = visible[0];
      if (first) {
        this.activeTabId = first.id;
        this.subPath = null;
        if (
          window.location.pathname !== `/admin/integrations/${first.id}` &&
          window.location.pathname !== '/admin/integrations'
        ) {
          replaceUrl(`/admin/integrations/${first.id}`);
        }
      }
    }

    if (preloadPromise) {
      await preloadPromise;
    }
    await this.ensureActiveTabLoaded();
  }

  private async probeGitHub(): Promise<void> {
    this.probingGitHub = true;
    try {
      const res = await apiFetch('/api/v1/github-app', { suppressAccessDeniedToast: true });
      // Hide the GitHub tab only when the caller is unauthorized (401/403).
      // Transient 5xx or network errors keep the tab visible so the card can
      // render its own load error and save guard.
      this.canReadGitHubApp = res.status !== 401 && res.status !== 403;
    } catch {
      this.canReadGitHubApp = true;
    } finally {
      this.probingGitHub = false;
    }
  }

  private async probeJira(): Promise<void> {
    if (!jiraIntegrationEnabled() || !this.canReadIntegrations) {
      this.canReadJira = false;
      this.probingJira = false;
      return;
    }
    this.probingJira = true;
    try {
      const res = await apiFetch('/api/v1/jira', { suppressAccessDeniedToast: true });
      // Hide the Jira tab on 401/403 (unauthorized) or 404 (experiment off on hub).
      // Transient 5xx or network errors keep the tab visible so the card can
      // render its own load error and save guard.
      this.canReadJira = res.status !== 401 && res.status !== 403 && res.status !== 404;
    } catch {
      this.canReadJira = true;
    } finally {
      this.probingJira = false;
    }
  }

  private async probeSCIM(): Promise<void> {
    if (!scimProvisioningEnabled() || !this.hasSCIMReadPermission) {
      this.canReadSCIM = false;
      this.probingSCIM = false;
      return;
    }
    this.probingSCIM = true;
    try {
      const res = await apiFetch('/api/v1/admin/scim/config', {
        suppressAccessDeniedToast: true,
      });
      // Hide the SCIM tab on 401/403 (unauthorized) or 404 (experiment off on hub).
      // Transient 5xx or network errors keep the tab visible so the card can
      // render its own load error and save guard.
      this.canReadSCIM = res.status !== 401 && res.status !== 403 && res.status !== 404;
    } catch {
      this.canReadSCIM = true;
    } finally {
      this.probingSCIM = false;
    }
  }

  private async probeSCMProviders(): Promise<void> {
    if (!scmMultiProviderEnabled() || !this.canReadIntegrations) {
      this.canReadSCMProviders = false;
      this.probingSCMProviders = false;
      return;
    }
    this.probingSCMProviders = true;
    try {
      const res = await apiFetch('/api/v1/scm/providers', { suppressAccessDeniedToast: true });
      // Hide the Git Providers tab on 401/403 (unauthorized) or 404 (experiment off on hub).
      // Transient 5xx or network errors keep the tab visible so the card can render its error.
      this.canReadSCMProviders = res.status !== 401 && res.status !== 403 && res.status !== 404;
    } catch {
      this.canReadSCMProviders = true;
    } finally {
      this.probingSCMProviders = false;
    }
  }

  private isTabDetailMode(tab: IntegrationTab): boolean {
    return this.subPath !== null && Boolean(tab.detailTag && tab.detailLoad);
  }

  private tabContentKey(tab: IntegrationTab): string {
    return this.isTabDetailMode(tab) ? `${tab.id}:detail` : tab.id;
  }

  private async ensureActiveTabLoaded(): Promise<void> {
    const tab = this.visibleTabs.find((t) => t.id === this.activeTabId);
    if (!tab) return;

    const key = this.tabContentKey(tab);
    const loader = this.isTabDetailMode(tab) ? tab.detailLoad! : tab.load;

    if (!this.loadedTabs.has(key)) {
      try {
        await loader();
        const nextLoaded = new Set(this.loadedTabs);
        nextLoaded.add(key);
        this.loadedTabs = nextLoaded;
        if (this.loadErrors.has(key)) {
          const nextErrors = new Map(this.loadErrors);
          nextErrors.delete(key);
          this.loadErrors = nextErrors;
        }
      } catch {
        const nextErrors = new Map(this.loadErrors);
        nextErrors.set(key, `Failed to load ${tab.label} integration panel.`);
        this.loadErrors = nextErrors;
      }
    }

    this.syncMountedElementProps(tab);
  }

  private getOrCreateTabElement(tab: IntegrationTab): HTMLElement {
    const key = this.tabContentKey(tab);
    const tag = this.isTabDetailMode(tab) ? tab.detailTag! : tab.tag;
    let el = this.tabElements.get(key);
    if (!el) {
      el = document.createElement(tag);
      this.tabElements.set(key, el);
    }
    this.syncElementSubPath(tab, el);
    return el;
  }

  private syncMountedElementProps(tab: IntegrationTab): void {
    const el = this.tabElements.get(this.tabContentKey(tab));
    if (el) {
      this.syncElementSubPath(tab, el);
    }
  }

  private syncElementSubPath(tab: IntegrationTab, el: HTMLElement): void {
    if (tab.id === 'chat') {
      (el as HTMLElement & { integrationName?: string | null }).integrationName = this.subPath;
    } else if (tab.id === 'skill-registries') {
      if (this.isTabDetailMode(tab)) {
        (el as HTMLElement & { registryId?: string }).registryId = this.subPath ?? '';
      } else {
        (el as HTMLElement & { embedded?: boolean }).embedded = true;
      }
    } else if (tab.id === 'github' || tab.id === 'jira' || tab.id === 'scim') {
      const target = el as HTMLElement & {
        adminStatus?: AdminStatus | null;
        pageData?: PageData | undefined;
      };
      target.adminStatus = this.adminStatus;
      target.pageData = this.pageData;
    }
  }

  private handleTabShow(e: CustomEvent<{ name: string }>): void {
    if (e.target !== e.currentTarget) return;
    const nextTabId = e.detail?.name;
    if (!nextTabId || nextTabId === this.activeTabId) return;
    if (!this.visibleTabs.some((t) => t.id === nextTabId)) return;

    this.activeTabId = nextTabId;
    this.subPath = null;
    const targetPath = `/admin/integrations/${nextTabId}`;
    if (window.location.pathname !== targetPath) {
      pushUrl(targetPath);
    }
    void this.ensureActiveTabLoaded();
  }

  private renderTabContent(tab: IntegrationTab) {
    const key = this.tabContentKey(tab);
    const err = this.loadErrors.get(key);
    if (err) {
      return html`<div class="status-message error">${err}</div>`;
    }
    if (!this.loadedTabs.has(key)) {
      return html`<div class="loading-container"><sl-spinner></sl-spinner></div>`;
    }
    return this.getOrCreateTabElement(tab);
  }

  override render() {
    const tabs = this.visibleTabs;
    const activeTab = tabs.find((t) => t.id === this.activeTabId) ?? tabs[0];

    // Wait only until we know whether the active tab can render (e.g. a
    // GitHub-only caller waiting for the GitHub probe, or a deep-link to
    // /admin/integrations/jira waiting for the Jira probe). Chat list/detail
    // views render immediately without waiting on probes.
    if (
      !this.statusResolved ||
      ((this.probingGitHub || this.probingJira || this.probingSCIM || this.probingSCMProviders) &&
        (!activeTab || activeTab.id !== this.activeTabId))
    ) {
      return html`<div class="loading-container"><sl-spinner></sl-spinner></div>`;
    }

    // Detail sub-route (e.g. /admin/integrations/chat/{name} or
    // /admin/integrations/skill-registries/{id}): render the detail view
    // directly so its breadcrumb sits at the top of the page.
    if (
      this.subPath !== null &&
      (activeTab?.id === 'chat' || activeTab?.id === 'skill-registries')
    ) {
      return this.renderTabContent(activeTab);
    }

    return html`
      <div class="header">
        <sl-icon name="plug"></sl-icon>
        <h1>Integrations</h1>
      </div>
      <p class="header-description">
        Connect this hub to chat platforms, code hosts and skill registries.
      </p>

      <sl-tab-group @sl-tab-show=${(e: CustomEvent<{ name: string }>) => this.handleTabShow(e)}>
        ${tabs.map(
          (tab) => html`
            <sl-tab slot="nav" panel=${tab.id} ?active=${this.activeTabId === tab.id}>
              <sl-icon name=${tab.icon}></sl-icon>
              ${tab.label}
            </sl-tab>
          `
        )}
        ${tabs.map(
          (tab) => html`
            <sl-tab-panel name=${tab.id}>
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
    'scion-page-admin-integrations': ScionPageAdminIntegrations;
  }
}
