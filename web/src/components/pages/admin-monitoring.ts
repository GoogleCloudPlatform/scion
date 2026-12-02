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

import { loadAdminStatus } from '../../client/admin-status.js';
import { pushUrl, replaceUrl, stripBasePath } from '../../client/navigation.js';
import { hasAnyPermission } from '../../lib/admin-permissions.js';
import type { PageData } from '../../shared/types.js';
import {
  MONITORING_TABS,
  legacyMonitoringRedirect,
  parseMonitoringRoute,
  type MonitoringTab,
  type MonitoringTabId,
} from './admin-monitoring-tabs.js';

export {
  MONITORING_TABS,
  legacyMonitoringRedirect,
  parseMonitoringRoute,
} from './admin-monitoring-tabs.js';

@customElement('scion-page-admin-monitoring')
export class ScionPageAdminMonitoring extends LitElement {
  /** Page data from the router (provides current user id for admin-status lookup). */
  @property({ type: Object }) pageData?: PageData;

  @state() private statusResolved = false;
  @state() private canReadHealth = false;
  @state() private canReadMetrics = false;
  @state() private isSuperAdmin = false;
  @state() private activeTabId: MonitoringTabId = 'health';
  @state() private loadedTabs = new Set<MonitoringTabId>();
  @state() private loadErrors = new Map<MonitoringTabId, string>();

  private popstateHandler = () => {
    this.syncFromLocation();
    this.clampActiveTab();
    void this.ensureActiveTabLoaded();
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
      justify-content: center;
      align-items: center;
      padding: 3rem;
    }

    .status-message.error {
      font-size: 0.875rem;
      padding: 0.75rem 1rem;
      border-radius: var(--scion-radius);
      margin-bottom: 1rem;
      background: var(--scion-badge-danger-bg);
      color: var(--scion-badge-danger-text);
      border: 1px solid var(--scion-border);
    }
  `;

  override connectedCallback(): void {
    super.connectedCallback();
    window.addEventListener('popstate', this.popstateHandler);
    this.syncFromLocation();
    void this.initTabs();
  }

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    window.removeEventListener('popstate', this.popstateHandler);
  }

  private get visibleTabs(): MonitoringTab[] {
    const ctx = {
      canReadHealth: this.canReadHealth,
      canReadMetrics: this.canReadMetrics,
      isSuperAdmin: this.isSuperAdmin,
    };
    return MONITORING_TABS.filter((tab) => tab.visible(ctx));
  }

  private currentAppPath(): string {
    return stripBasePath(window.location.pathname);
  }

  private syncFromLocation(): void {
    const pathname = this.currentAppPath();
    const redirected = legacyMonitoringRedirect(pathname);
    if (redirected) {
      replaceUrl(redirected);
    }
    const tabId = parseMonitoringRoute(this.currentAppPath());
    if (tabId) {
      this.activeTabId = tabId;
    } else {
      const first = this.visibleTabs[0];
      this.activeTabId = first ? first.id : 'health';
    }
  }

  private clampActiveTab(): void {
    const visible = this.visibleTabs;
    if (visible.length === 0) return;
    if (!visible.some((t) => t.id === this.activeTabId)) {
      const first = visible[0];
      this.activeTabId = first.id;
      const pathname = this.currentAppPath();
      if (pathname !== `/admin/monitoring/${first.id}` && pathname !== '/admin/monitoring') {
        replaceUrl(`/admin/monitoring/${first.id}`);
      }
    }
  }

  private async initTabs(): Promise<void> {
    const userId = this.pageData?.user?.id;
    const adminStatus = await loadAdminStatus(userId);
    if (adminStatus) {
      this.canReadHealth = hasAnyPermission(adminStatus, ['hub.health.read']);
      this.canReadMetrics = hasAnyPermission(adminStatus, ['hub.metrics.read']);
      this.isSuperAdmin = adminStatus.isSuperAdmin === true;
    }
    this.statusResolved = true;
    this.clampActiveTab();
    await this.ensureActiveTabLoaded();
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
        nextErrors.set(tab.id, `Failed to load ${tab.label} panel.`);
        this.loadErrors = nextErrors;
      }
    }
  }

  private handleTabShow(e: CustomEvent<{ name: string }>): void {
    // Guard against bubbled sl-tab-show events from nested tab groups
    // (e.g. Metrics' Summary / Sessions / Model Calls / Tokens sub-tabs).
    if (e.target !== e.currentTarget) return;
    const nextTabId = e.detail?.name as MonitoringTabId | undefined;
    if (!nextTabId || nextTabId === this.activeTabId) return;
    if (!this.visibleTabs.some((t) => t.id === nextTabId)) return;

    this.activeTabId = nextTabId;
    const targetPath = `/admin/monitoring/${nextTabId}`;
    if (this.currentAppPath() !== targetPath) {
      pushUrl(targetPath);
    }
    void this.ensureActiveTabLoaded();
  }

  private renderTabContent(tab: MonitoringTab) {
    const err = this.loadErrors.get(tab.id);
    if (err) {
      return html`<div class="status-message error">${err}</div>`;
    }
    if (!this.loadedTabs.has(tab.id)) {
      return html`<div class="loading-container"><sl-spinner></sl-spinner></div>`;
    }
    switch (tab.id) {
      case 'health':
        return html`<scion-page-health-dashboard .embedded=${true}></scion-page-health-dashboard>`;
      case 'metrics':
        return html`<scion-page-metrics .embedded=${true}></scion-page-metrics>`;
      case 'diagnostics':
        return html`<scion-page-diagnostics .embedded=${true}></scion-page-diagnostics>`;
    }
  }

  override render() {
    if (!this.statusResolved) {
      return html`<div class="loading-container"><sl-spinner></sl-spinner></div>`;
    }

    const tabs = this.visibleTabs;

    return html`
      <div class="header">
        <sl-icon name="activity"></sl-icon>
        <h1>Monitoring</h1>
      </div>
      <p class="header-description">Live health, usage and logs for this hub.</p>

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
    'scion-page-admin-monitoring': ScionPageAdminMonitoring;
  }
}
