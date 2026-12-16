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
 * Brokers area detail page.
 *
 * Rendered for /brokers/{id} (client/broker-routes.ts). Tabs (?tab=):
 *
 * - overview: runtime target card, capacity, capabilities, and the read-only
 *   project storage card;
 * - agents: the projects this broker provides for, with their agents;
 * - health: shown only to a user holding hub.health.read, exactly the set
 *   the health summary endpoint authorizes; also hidden on a 401/403;
 * - configure: shown when the broker's capabilities allow update or delete.
 */

import { LitElement, css, html, nothing } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';

import { can } from '../../shared/types.js';
import type { Agent, BrokerSettingsResponse, PageData, RuntimeBroker } from '../../shared/types.js';
import type { HealthSummaryBroker } from './health-broker-table.js';
import { runtimeTargetLabel } from '../../shared/runtime-target.js';
import { hostIdentityWarning } from '../../shared/broker-host-identity.js';
import { apiFetch, extractApiError } from '../../client/api.js';
import { current } from '../../client/crumbs.js';
import { loadAdminStatus } from '../../client/admin-status.js';
import { hasAnyPermission } from '../../lib/admin-permissions.js';
import { dispatchPageTitle } from '../../client/page-title.js';
import { navigateTo, replaceSearch } from '../../client/navigation.js';
import { stateManager } from '../../client/state.js';
import { brokerTypeBadgeStyles } from '../shared/resource-styles.js';
import { brokerAreaStyles } from '../shared/broker-area-styles.js';
import { DialogKeyboardController, keyboardSafeDialogStyles } from '../shared/dialog-keyboard.js';
import {
  brokerApprovalTooltip,
  brokerPolicyStyles,
  canManageBrokerApproval,
  renderAdminManagedBadge,
  renderPolicyBlockedTag,
  updateBrokerAdminManaged,
} from '../shared/broker-policy-badges.js';
import { showToast } from '../../utils/toast.js';
import { HEALTH_READ_PERMISSION } from '../../shared/broker-area-filters.js';
import type { BrokerAreaProject } from './broker-area-agents.js';
import '../shared/status-badge.js';
import '../shared/detail-header.js';
import './broker-area-overview.js';
import './broker-area-agents.js';
import './broker-area-health.js';
import './broker-area-configure.js';
import '../shared/broker-storage-card.js';

export type BrokerAreaTab = 'overview' | 'agents' | 'health' | 'configure';

/** Parses ?tab=; anything unknown is "overview". */
export function parseBrokerAreaTab(value: string | null | undefined): BrokerAreaTab {
  switch (value) {
    case 'agents':
    case 'health':
    case 'configure':
      return value;
    default:
      return 'overview';
  }
}

@customElement('scion-page-broker-area-detail')
export class ScionPageBrokerAreaDetail extends LitElement {
  readonly _dialogKeyboard = new DialogKeyboardController(this);

  @property({ type: Object })
  pageData: PageData | null = null;

  @property({ type: String })
  brokerId = '';

  @state() private loading = true;
  @state() private error: string | null = null;
  @state() private broker: RuntimeBroker | null = null;
  @state() private approvalLoading = false;
  @state() private deregisterOpen = false;
  @state() private deregistering = false;
  @state() private deregisterError: string | null = null;
  @state() private projects: BrokerAreaProject[] = [];
  @state() private agents: Agent[] = [];
  @state() private settings: BrokerSettingsResponse | null = null;
  @state() private defaultFor: ReadonlySet<string> = new Set();
  @state() private tab: BrokerAreaTab = 'overview';

  /** Whether the Health tab is shown (hub.health.read and a readable summary). */
  @state() private healthAvailable = false;
  @state() private healthRow: HealthSummaryBroker | null = null;
  @state() private healthTruncated = false;

  private boundOnBrokersUpdated = this.onBrokersUpdated.bind(this);

  static override styles = [
    brokerTypeBadgeStyles,
    brokerAreaStyles,
    brokerPolicyStyles,
    keyboardSafeDialogStyles,
    css`
      .deregister-consequences {
        margin: 0.75rem 0;
        padding-left: 1.25rem;
        color: var(--scion-text-muted, #64748b);
        font-size: 0.875rem;
      }

      .deregister-consequences li {
        margin-bottom: 0.25rem;
      }

      .deregister-error {
        margin-top: 0.75rem;
      }

      .dialog-footer {
        display: flex;
        justify-content: flex-end;
        gap: 0.5rem;
      }
    `,
  ];

  override connectedCallback(): void {
    super.connectedCallback();
    if (!this.brokerId && typeof window !== 'undefined') {
      const match = window.location.pathname.match(/\/brokers\/([^/]+)/);
      if (match) this.brokerId = match[1];
    }
    if (typeof window !== 'undefined') {
      this.tab = parseBrokerAreaTab(new URLSearchParams(window.location.search).get('tab'));
    }
    void this.loadData();
    void this.loadHealth();
    if (this.brokerId) {
      stateManager.setScope({ type: 'broker-detail', brokerId: this.brokerId });
    }
    stateManager.addEventListener('brokers-updated', this.boundOnBrokersUpdated);
  }

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    stateManager.removeEventListener('brokers-updated', this.boundOnBrokersUpdated);
  }

  private onBrokersUpdated(): void {
    const updated = stateManager.getBroker(this.brokerId);
    if (updated && this.broker) {
      this.broker = { ...this.broker, ...updated };
    }
  }

  private async loadData(): Promise<void> {
    this.loading = true;
    this.error = null;
    try {
      const id = this.brokerId;
      const [brokerRes, projectsRes, agentsRes, settingsRes] = await Promise.all([
        apiFetch(`/api/v1/runtime-brokers/${id}`),
        apiFetch(`/api/v1/runtime-brokers/${id}/projects`),
        apiFetch(`/api/v1/agents?runtimeBrokerId=${id}`),
        apiFetch(`/api/v1/runtime-brokers/${id}/settings`),
      ]);
      if (!brokerRes.ok) {
        throw new Error(
          await extractApiError(brokerRes, `HTTP ${brokerRes.status}: ${brokerRes.statusText}`)
        );
      }
      this.broker = (await brokerRes.json()) as RuntimeBroker;
      dispatchPageTitle(this, this.broker.name || id, 'Brokers');

      if (projectsRes.ok) {
        const data = (await projectsRes.json()) as { projects?: BrokerAreaProject[] };
        this.projects = data.projects || [];
        // The providers listing marks the projects whose default Runtime
        // Broker is this broker (ptone/scion#5413).
        this.defaultFor = new Set(this.projects.filter((p) => p.isDefault).map((p) => p.projectId));
      }
      if (agentsRes.ok) {
        const data = (await agentsRes.json()) as { agents?: Agent[] } | Agent[];
        this.agents = Array.isArray(data) ? data : data.agents || [];
      }
      if (settingsRes.ok) {
        this.settings = (await settingsRes.json()) as BrokerSettingsResponse;
      }
      stateManager.seedBrokers([this.broker]);
    } catch (err) {
      console.error('Failed to load broker:', err);
      this.error = err instanceof Error ? err.message : 'Failed to load broker';
    } finally {
      this.loading = false;
    }
  }

  /**
   * Loads this broker's health row, only for a user holding
   * hub.health.read. A 401/403 hides the Health tab.
   */
  private async loadHealth(): Promise<void> {
    const status = await loadAdminStatus(stateManager.getCurrentUserId());
    const canReadHealth = hasAnyPermission(status, [HEALTH_READ_PERMISSION]);
    if (!canReadHealth) return;
    try {
      const res = await apiFetch('/api/v1/admin/health/summary', { authErrors: 'caller' });
      // A 401/403, or any other failure, leaves the Health tab hidden.
      if (!res.ok) return;
      const body = (await res.json()) as {
        runtime_brokers?: { items?: HealthSummaryBroker[]; truncated?: boolean };
      };
      const list = body.runtime_brokers;
      this.healthRow = list?.items?.find((b) => b.id === this.brokerId) ?? null;
      this.healthTruncated = !!list?.truncated;
      this.healthAvailable = true;
    } catch (err) {
      console.error('Failed to load broker health:', err);
    }
  }

  /**
   * The hub's layout comparison for this broker. null when the comparison is
   * not available: the health summary is not available to this user, has no
   * row for this broker (for example a truncated summary), or the row has no
   * workspace storage (the hub compares only a reported layout). [] when the
   * hub lists no difference; that is not a confirmed match, because the
   * summary also omits the list when the hub's own layout is not shared or
   * could not be read.
   */
  private get storageMismatch(): string[] | null {
    if (!this.healthAvailable || !this.healthRow?.workspace_storage) return null;
    return this.healthRow.workspace_storage.layout_mismatch ?? [];
  }

  private get configureVisible(): boolean {
    const caps = this.broker?._capabilities;
    return can(caps, 'update') || can(caps, 'delete');
  }

  private onTabShow(e: CustomEvent<{ name: string }>): void {
    this.tab = parseBrokerAreaTab(e.detail.name);
    const params = new URLSearchParams(window.location.search);
    if (this.tab === 'overview') {
      params.delete('tab');
    } else {
      params.set('tab', this.tab);
    }
    replaceSearch(params);
  }

  /** Configure saved and re-read the broker: the fresh record replaces the row. */
  private onBrokerUpdated(e: CustomEvent<RuntimeBroker>): void {
    if (!this.broker) return;
    this.broker = e.detail;
    stateManager.seedBrokers([this.broker]);
    dispatchPageTitle(this, this.broker.name || this.brokerId, 'Brokers');
  }

  private onSettingsUpdated(e: CustomEvent<BrokerSettingsResponse>): void {
    this.settings = e.detail;
  }

  /**
   * A deep link to ?tab=health: the Health tab exists only once the health load
   * resolves, after the first render, so show it then.
   */
  override updated(changed: Map<PropertyKey, unknown>): void {
    if (changed.has('healthAvailable') && this.healthAvailable && this.tab === 'health') {
      const group = this.shadowRoot?.querySelector('sl-tab-group') as
        | (HTMLElement & { show?: (panel: string) => void })
        | null;
      group?.show?.('health');
    }
  }

  private getStatusVariant(status: string): 'success' | 'warning' | 'danger' | 'neutral' {
    switch (status) {
      case 'online':
        return 'success';
      case 'degraded':
        return 'warning';
      case 'error':
        return 'danger';
      default:
        return 'neutral';
    }
  }

  private async handleToggleApproval(): Promise<void> {
    if (!this.broker || this.approvalLoading) return;
    const next = !this.broker.adminManaged;
    this.approvalLoading = true;
    try {
      const updated = await updateBrokerAdminManaged(this.broker.id, next);
      this.broker = { ...this.broker, ...updated };
      stateManager.seedBrokers([this.broker]);
    } catch (err) {
      console.error('Failed to update broker approval:', err);
      showToast(err instanceof Error ? err.message : 'Failed to update broker approval', 'danger');
    } finally {
      this.approvalLoading = false;
    }
  }

  private openDeregisterDialog(): void {
    this.deregisterOpen = true;
    this.deregisterError = null;
  }

  private closeDeregisterDialog(): void {
    if (this.deregistering) return;
    this.deregisterOpen = false;
    this.deregisterError = null;
  }

  private async confirmDeregister(): Promise<void> {
    const broker = this.broker;
    if (!broker || this.deregistering) return;
    this.deregistering = true;
    this.deregisterError = null;
    try {
      const res = await apiFetch(`/api/v1/runtime-brokers/${encodeURIComponent(broker.id)}`, {
        method: 'DELETE',
      });
      if (!res.ok) {
        this.deregisterError = await extractApiError(
          res,
          `Failed to de-register broker (HTTP ${res.status})`
        );
        return;
      }
      this.deregisterOpen = false;
      this.deregisterError = null;
      showToast(`De-registered Runtime Broker "${broker.name}".`, 'success');
      navigateTo('/brokers');
    } catch (err) {
      this.deregisterError =
        err instanceof Error ? err.message : 'Failed to de-register Runtime Broker';
    } finally {
      this.deregistering = false;
    }
  }

  private renderDeregisterDialog(broker: RuntimeBroker) {
    return html`
      <sl-dialog
        data-testid="broker-deregister-dialog"
        label="De-register Runtime Broker"
        ?open=${this.deregisterOpen}
        @sl-request-close=${(e: CustomEvent) => {
          if (e.target !== e.currentTarget) return;
          if (this.deregistering) {
            e.preventDefault();
            return;
          }
          this.closeDeregisterDialog();
        }}
        @sl-after-hide=${(e: Event) => {
          if (e.target !== e.currentTarget) return;
          if (!this.deregistering) {
            this.deregisterOpen = false;
            this.deregisterError = null;
          }
        }}
      >
        <p>De-register Runtime Broker <strong>${broker.name}</strong> from the Hub?</p>
        <ul class="deregister-consequences">
          <li>Removes all project provider links for this broker.</li>
          <li>Clears any project default Runtime Broker references pointing to it.</li>
          <li>Disconnects any active broker control-channel session.</li>
          <li>Deletes the broker registration from the Hub.</li>
        </ul>
        ${this.deregisterError
          ? html`
              <sl-alert variant="danger" open class="deregister-error">
                <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                ${this.deregisterError}
              </sl-alert>
            `
          : nothing}
        <div slot="footer" class="dialog-footer">
          <sl-button
            variant="default"
            ?disabled=${this.deregistering}
            @click=${() => this.closeDeregisterDialog()}
          >
            Cancel
          </sl-button>
          <sl-button
            variant="danger"
            data-testid="broker-deregister-confirm"
            ?loading=${this.deregistering}
            ?disabled=${this.deregistering}
            @click=${() => this.confirmDeregister()}
          >
            De-register Broker
          </sl-button>
        </div>
      </sl-dialog>
    `;
  }

  private renderBrokerTypeBadge(broker: RuntimeBroker) {
    const brokerType = broker.labels?.['scion.io/broker-type'];
    if (!brokerType) return nothing;
    const label = brokerType.charAt(0).toUpperCase() + brokerType.slice(1);
    const cssClass = brokerType === 'hosted' ? 'broker-type-badge hosted' : 'broker-type-badge';
    return html`<span class=${cssClass}>${label}</span>`;
  }

  /**
   * The host identity warning (mismatch or pinned_absent), shown above the
   * tabs whatever tab is open; account names only for callers allowed to
   * update (hostIdentityWarning).
   */
  private renderHostIdentityAlert(broker: RuntimeBroker) {
    const warning = hostIdentityWarning(broker);
    if (!warning) return nothing;
    const where = can(broker._capabilities, 'update') ? ' Change it on the Configure tab.' : '';
    return html`
      <sl-alert variant="warning" open class="host-identity-alert">
        <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
        <strong>${warning.message}</strong>
        ${warning.configured ? html`<div>Configured: ${warning.configured}</div>` : nothing}
        ${warning.observed ? html`<div>Host reports: ${warning.observed}</div>` : nothing}
        <div>The configured value is used.${where}</div>
      </sl-alert>
    `;
  }

  override render() {
    if (this.loading) {
      return html`
        <scion-breadcrumb .crumbs=${[{ label: 'Brokers', href: '/brokers' }]}></scion-breadcrumb>
        <div class="loading-state">
          <sl-spinner></sl-spinner>
          <p>Loading broker...</p>
        </div>
      `;
    }
    const broker = this.broker;
    if (this.error || !broker) {
      return html`
        <scion-breadcrumb .crumbs=${[{ label: 'Brokers', href: '/brokers' }]}></scion-breadcrumb>
        <div class="error-state">
          <sl-icon name="exclamation-triangle"></sl-icon>
          <h2>Failed to Load Broker</h2>
          <div class="error-details">${this.error || 'Broker not found'}</div>
          <sl-button variant="primary" @click=${() => this.loadData()}>
            <sl-icon slot="prefix" name="arrow-clockwise"></sl-icon>
            Retry
          </sl-button>
        </div>
      `;
    }
    const targetLabel = runtimeTargetLabel(broker);
    const canDelete = can(broker._capabilities, 'delete');
    const showApproval = canManageBrokerApproval(broker);
    const subtitle = [broker.version ? `v${broker.version}` : '', broker.endpoint ?? '']
      .filter((s) => s)
      .join(' · ');
    const tab =
      (this.tab === 'health' && !this.healthAvailable) ||
      (this.tab === 'configure' && !this.configureVisible)
        ? 'overview'
        : this.tab;
    return html`
      <scion-detail-header heading=${broker.name}>
        <scion-breadcrumb
          slot="back"
          .crumbs=${[{ label: 'Brokers', href: '/brokers' }, current(broker.name || this.brokerId)]}
        ></scion-breadcrumb>
        <sl-icon slot="icon" name="hdd-rack"></sl-icon>
        ${targetLabel ? html`<span class="kind-badge">${targetLabel}</span>` : nothing}
        ${broker.hostedByThisServer
          ? html`<sl-icon
              class="hosted-marker"
              name="house"
              label="Runs in this server's process"
              title="Runs in this server's process"
            ></sl-icon>`
          : nothing}
        ${this.renderBrokerTypeBadge(broker)} ${renderAdminManagedBadge(broker)}
        ${renderPolicyBlockedTag(broker)}
        <scion-status-badge
          status=${this.getStatusVariant(broker.status)}
          label="Connection: ${broker.status}"
          size="small"
        ></scion-status-badge>
        ${subtitle ? html`<div slot="meta" class="header-subtitle">${subtitle}</div>` : nothing}
        ${showApproval || canDelete
          ? html`
              <div slot="actions" class="header-actions">
                ${showApproval
                  ? html`
                      <sl-tooltip
                        content=${brokerApprovalTooltip(Boolean(broker.adminManaged))}
                        hoist
                      >
                        <sl-button
                          size="small"
                          variant=${broker.adminManaged ? 'default' : 'primary'}
                          data-testid="broker-approval-action"
                          ?loading=${this.approvalLoading}
                          ?disabled=${this.approvalLoading}
                          @click=${() => this.handleToggleApproval()}
                        >
                          <sl-icon
                            slot="prefix"
                            name=${broker.adminManaged ? 'shield-x' : 'shield-check'}
                          ></sl-icon>
                          ${broker.adminManaged ? 'Revoke' : 'Approve'}
                        </sl-button>
                      </sl-tooltip>
                    `
                  : nothing}
                ${canDelete
                  ? html`
                      <sl-button
                        size="small"
                        variant="danger"
                        outline
                        data-testid="broker-deregister-action"
                        @click=${() => this.openDeregisterDialog()}
                      >
                        <sl-icon slot="prefix" name="trash"></sl-icon>
                        De-register
                      </sl-button>
                    `
                  : nothing}
              </div>
            `
          : nothing}
      </scion-detail-header>

      ${this.renderHostIdentityAlert(broker)}

      <sl-tab-group @sl-tab-show=${this.onTabShow}>
        <sl-tab slot="nav" panel="overview" ?active=${tab === 'overview'}>Overview</sl-tab>
        <sl-tab slot="nav" panel="agents" ?active=${tab === 'agents'}>Agents & projects</sl-tab>
        ${this.healthAvailable
          ? html`<sl-tab slot="nav" panel="health" ?active=${tab === 'health'}>
              <sl-icon name="heart-pulse"></sl-icon> Health
            </sl-tab>`
          : nothing}
        ${this.configureVisible
          ? html`<sl-tab slot="nav" panel="configure" ?active=${tab === 'configure'}>
              <sl-icon name="sliders"></sl-icon> Configure
            </sl-tab>`
          : nothing}

        <sl-tab-panel name="overview">
          <scion-broker-area-overview
            .broker=${broker}
            .settings=${this.settings}
          ></scion-broker-area-overview>
          <scion-broker-storage-card
            .storage=${broker.workspaceStorage}
            .mismatch=${this.storageMismatch}
          ></scion-broker-storage-card>
        </sl-tab-panel>
        <sl-tab-panel name="agents">
          <scion-broker-area-agents
            .projects=${this.projects}
            .agents=${this.agents}
            .defaultFor=${this.defaultFor}
          ></scion-broker-area-agents>
        </sl-tab-panel>
        ${this.healthAvailable
          ? html`<sl-tab-panel name="health">
              <scion-broker-area-health
                .row=${this.healthRow}
                ?truncated=${this.healthTruncated}
              ></scion-broker-area-health>
            </sl-tab-panel>`
          : nothing}
        ${this.configureVisible
          ? html`<sl-tab-panel name="configure">
              <scion-broker-area-configure
                .broker=${broker}
                .settings=${this.settings}
                .projectCount=${this.projects.length}
                .agentCount=${this.agents.length}
                @broker-updated=${this.onBrokerUpdated}
                @broker-settings-updated=${this.onSettingsUpdated}
              ></scion-broker-area-configure>
            </sl-tab-panel>`
          : nothing}
      </sl-tab-group>
      ${this.renderDeregisterDialog(broker)}
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-page-broker-area-detail': ScionPageBrokerAreaDetail;
  }
}
