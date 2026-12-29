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
 * Admin Group detail page component
 *
 * Shows group info and delegates member management to the shared
 * group-member-editor component.
 *
 * Capability-gated actions:
 *   - Edit button: visible iff `_capabilities.actions` contains `update`.
 *   - Delete group: inside overflow dropdown, visible iff `delete` capability.
 *   - project_agents groups: no Edit/Delete + system-managed notice.
 *
 * Owner display resolves UUID to display name via /api/v1/users/{id}.
 */

import { LitElement, html, css, nothing } from 'lit';
import { customElement, state, query } from 'lit/decorators.js';

import type { AdminGroup } from '../../shared/types.js';
import type { AccessBoundarySummary } from '../../shared/access-boundaries.js';
import type { BoundarySummaryGroup } from '../shared/boundary-summary-notice.js';
import { canGroup } from '../../shared/groups.js';
import '../shared/detail-header.js';
import '../shared/group-member-editor.js';
import '../shared/boundary-summary-notice.js';
import '../shared/group-form-dialog.js';
import '../shared/group-delete-dialog.js';
import '../shared/token-budgets-panel.js';
import type { ScionGroupFormDialog } from '../shared/group-form-dialog.js';
import type { ScionGroupDeleteDialog } from '../shared/group-delete-dialog.js';
import type { GroupUpdatedDetail } from '../shared/group-form-dialog.js';
import type { GroupDeletedDetail } from '../shared/group-delete-dialog.js';
import { apiFetch, extractApiError } from '../../client/api.js';
import { current } from '../../client/crumbs.js';
import { dispatchPageTitle } from '../../client/page-title.js';
import { navigateTo } from '../../client/navigation.js';
import { getGroup, listMembers, GroupsApiError } from '../../client/groups-api.js';
import type {
  GroupBudgetItem,
  GroupUsageBudgetsResponse,
  QuotaContributionRevision,
  UsageBudgetEntry,
} from '../../shared/usage-budgets.js';
import { formatRelativeTime } from '../../utils/time.js';
import {
  accessConstraintsEnabled,
  FEATURE_FLAGS_CHANGED_EVENT,
  operationalQuotasEnabled,
  tokenBudgetsEnabled,
} from '../../utils/feature-flags.js';

@customElement('scion-page-admin-group-detail')
export class ScionPageAdminGroupDetail extends LitElement {
  @state()
  private groupId = '';

  @state()
  private loading = true;

  @state()
  private group: AdminGroup | null = null;

  @state()
  private error: string | null = null;

  // Access boundary state
  @state()
  private boundaryGroups: BoundarySummaryGroup[] = [];

  @state()
  private boundaryLoading = false;

  @state()
  private boundaryError = '';

  // Owner display name resolution
  @state()
  private ownerDisplayName = '';

  // Member count (for delete dialog impact copy)
  @state()
  private memberCount = 0;

  // Pooled group token budgets state
  @state()
  private tokenBudgetsFlagEnabled = tokenBudgetsEnabled();

  @state()
  private groupBudgets: GroupBudgetItem[] = [];

  @state()
  private groupBudgetsLoading = false;

  @state()
  private groupBudgetsError: string | null = null;

  @state()
  private groupBudgetsForbidden = false;

  private boundOnFeatureFlagsChanged = (): void => {
    const next = tokenBudgetsEnabled();
    if (next !== this.tokenBudgetsFlagEnabled) {
      this.tokenBudgetsFlagEnabled = next;
      if (next && this.group && this.group.groupType !== 'project_agents') {
        void this.loadGroupBudgets();
      } else if (!next) {
        this.groupBudgets = [];
        this.groupBudgetsError = null;
      }
    }
  };

  // Dialog refs
  @query('scion-group-form-dialog')
  private editDialog!: ScionGroupFormDialog;

  @query('scion-group-delete-dialog')
  private deleteDialog!: ScionGroupDeleteDialog;

  static override styles = css`
    :host {
      display: block;
    }

    .header-slug {
      font-family: var(--scion-font-mono, monospace);
      font-size: 0.875rem;
      color: var(--scion-text-muted, #64748b);
    }

    .group-icon {
      width: 2.5rem;
      height: 2.5rem;
      border-radius: var(--scion-radius);
      display: flex;
      align-items: center;
      justify-content: center;
    }

    .group-icon.explicit {
      background: var(--sl-color-primary-100, #dbeafe);
      color: var(--sl-color-primary-600, #2563eb);
    }

    .group-icon.project_agents {
      background: var(--sl-color-success-100, #dcfce7);
      color: var(--sl-color-success-600, #16a34a);
    }

    .group-icon sl-icon {
      font-size: 1.25rem;
    }

    .type-badge {
      display: inline-flex;
      align-items: center;
      padding: 0.125rem 0.5rem;
      border-radius: 9999px;
      font-size: 0.75rem;
      font-weight: 500;
    }

    .type-badge.explicit {
      background: var(--sl-color-primary-100, #dbeafe);
      color: var(--sl-color-primary-700, #1d4ed8);
    }

    .type-badge.project_agents {
      background: var(--sl-color-success-100, #dcfce7);
      color: var(--sl-color-success-700, #15803d);
    }

    .details-card {
      background: var(--scion-surface, #ffffff);
      border: 1px solid var(--scion-border, #e2e8f0);
      border-radius: var(--scion-radius-lg, 0.75rem);
      padding: 1.25rem;
      margin-bottom: 2rem;
    }

    .details-grid {
      display: grid;
      grid-template-columns: repeat(auto-fill, minmax(200px, 1fr));
      gap: 1rem;
    }

    .detail-item {
      display: flex;
      flex-direction: column;
    }

    .detail-label {
      font-size: 0.75rem;
      color: var(--scion-text-muted, #64748b);
      text-transform: uppercase;
      letter-spacing: 0.05em;
      margin-bottom: 0.25rem;
    }

    .detail-value {
      font-size: 0.875rem;
      color: var(--scion-text, #1e293b);
    }

    .detail-value.mono {
      font-family: var(--scion-font-mono, monospace);
    }

    .labels-container {
      display: flex;
      flex-wrap: wrap;
      gap: 0.25rem;
    }

    .label-tag {
      display: inline-flex;
      align-items: center;
      padding: 0.0625rem 0.375rem;
      border-radius: var(--scion-radius, 0.5rem);
      font-size: 0.6875rem;
      font-family: var(--scion-font-mono, monospace);
      background: var(--scion-bg-subtle, #f1f5f9);
      color: var(--scion-text-secondary, #475569);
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

    .system-managed-alert {
      margin-bottom: 1.5rem;
    }

    @media (max-width: 768px) {
      .details-grid {
        grid-template-columns: 1fr 1fr;
      }
    }
  `;

  override connectedCallback(): void {
    super.connectedCallback();
    this.tokenBudgetsFlagEnabled = tokenBudgetsEnabled();
    window.addEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.boundOnFeatureFlagsChanged);
    if (typeof window !== 'undefined') {
      const match = window.location.pathname.match(/\/admin\/groups\/([^/]+)/);
      if (match) {
        this.groupId = match[1];
      }
    }
    void this.loadGroup();
  }

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    window.removeEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.boundOnFeatureFlagsChanged);
  }

  private async loadGroup(): Promise<void> {
    this.loading = true;
    this.error = null;

    try {
      this.group = await getGroup(this.groupId);
      dispatchPageTitle(this, this.group.name || this.groupId, 'Groups');
      void this.loadBoundaries();
      void this.resolveOwnerName();
      void this.loadMemberCount();
      if (this.tokenBudgetsFlagEnabled && this.group.groupType !== 'project_agents') {
        void this.loadGroupBudgets();
      }
    } catch (err) {
      console.error('Failed to load group:', err);
      if (err instanceof GroupsApiError) {
        this.error = err.message;
      } else {
        this.error = err instanceof Error ? err.message : 'Failed to load group';
      }
    } finally {
      this.loading = false;
    }
  }

  /**
   * Resolve the owner UUID to a display name.
   * Best-effort: falls back to the raw ID on any failure.
   */
  private async resolveOwnerName(): Promise<void> {
    if (!this.group?.ownerId) {
      this.ownerDisplayName = '';
      return;
    }

    try {
      const res = await apiFetch(`/api/v1/users/${encodeURIComponent(this.group.ownerId)}`);
      if (res.ok) {
        const user = (await res.json()) as { displayName?: string; email?: string };
        this.ownerDisplayName = user.displayName || user.email || this.group.ownerId;
      } else {
        this.ownerDisplayName = this.group.ownerId;
      }
    } catch {
      this.ownerDisplayName = this.group?.ownerId ?? '';
    }
  }

  /**
   * Load member count for the delete dialog impact copy.
   */
  private async loadMemberCount(): Promise<void> {
    if (!this.group) return;
    try {
      const members = await listMembers(this.group.id);
      this.memberCount = members.length;
    } catch {
      // Non-critical — leave at 0.
      this.memberCount = 0;
    }
  }

  private async loadBoundaries(): Promise<void> {
    if (!accessConstraintsEnabled()) return;
    this.boundaryLoading = true;
    this.boundaryError = '';

    try {
      // Fetch group-closure boundaries for this group.
      const closureRes = await apiFetch(
        `/api/v1/admin/access-constraints?subjectKind=group_closure&subjectId=${encodeURIComponent(this.groupId)}`
      );

      const closureItems: AccessBoundarySummary[] = closureRes.ok
        ? (((await closureRes.json()) as { items: AccessBoundarySummary[] }).items ?? [])
        : [];

      this.boundaryGroups = [
        {
          label: 'Group closure',
          items: closureItems,
          filterUrl: `/admin/access-boundaries?subjectKind=group_closure&subjectId=${encodeURIComponent(this.groupId)}`,
        },
      ];
    } catch (err) {
      console.error('Failed to load boundaries for group:', err);
      this.boundaryError = err instanceof Error ? err.message : 'Failed to load access constraints';
    } finally {
      this.boundaryLoading = false;
    }
  }

  private readonly handleExplainGroupBudget = async (
    budget: UsageBudgetEntry
  ): Promise<QuotaContributionRevision[] | undefined> => {
    if (!this.group) return [];
    const params = new URLSearchParams({ explain_limit: budget.limit_name });
    if (budget.project_scope_id) {
      params.set('explain_project_id', budget.project_scope_id);
    }
    const res = await apiFetch(
      `/api/v1/groups/${encodeURIComponent(this.group.id)}/usage/budgets?${params.toString()}`,
      { suppressAccessDeniedToast: true }
    );
    if (!res.ok) {
      throw new Error(await extractApiError(res, `HTTP ${res.status}`));
    }
    const data = (await res.json()) as GroupUsageBudgetsResponse;
    const matched = (data.budgets ?? []).find(
      (b) =>
        b.limit_name === budget.limit_name &&
        b.scope_kind === budget.scope_kind &&
        b.scope_id === budget.scope_id &&
        (b.project_scope_id || '') === (budget.project_scope_id || '')
    );
    return matched?.contributions ?? [];
  };

  private async loadGroupBudgets(): Promise<void> {
    if (!this.tokenBudgetsFlagEnabled || !this.group || this.group.groupType === 'project_agents') {
      return;
    }
    const groupId = this.group.id;
    this.groupBudgetsLoading = true;
    this.groupBudgetsError = null;
    this.groupBudgetsForbidden = false;

    try {
      const res = await apiFetch(`/api/v1/groups/${encodeURIComponent(groupId)}/usage/budgets`, {
        suppressAccessDeniedToast: true,
      });
      if (!this.isConnected || this.group?.id !== groupId || !this.tokenBudgetsFlagEnabled) return;
      if (res.status === 403) {
        this.groupBudgets = [];
        this.groupBudgetsForbidden = true;
        return;
      }
      if (res.status === 404) {
        this.groupBudgets = [];
        return;
      }
      if (!res.ok) {
        throw new Error(await extractApiError(res, `HTTP ${res.status}`));
      }
      const data = (await res.json()) as GroupUsageBudgetsResponse;
      this.groupBudgets = data.budgets ?? [];
    } catch (err) {
      if (!this.isConnected) return;
      this.groupBudgetsError =
        err instanceof Error ? err.message : 'Failed to load pooled group token budgets';
    } finally {
      if (this.isConnected) {
        this.groupBudgetsLoading = false;
      }
    }
  }

  private formatRelativeTime(dateString: string): string {
    return formatRelativeTime(dateString);
  }

  override render() {
    if (this.loading) {
      return this.renderLoading();
    }

    if (this.error || !this.group) {
      return this.renderError();
    }

    const labels = this.group.labels ? Object.entries(this.group.labels) : [];
    const isProjectAgents = this.group.groupType === 'project_agents';
    const isScimManaged = Boolean(this.group.scimManaged);
    const canEdit = !isProjectAgents && canGroup(this.group._capabilities, 'update');
    const canDelete = !isProjectAgents && canGroup(this.group._capabilities, 'delete');
    const ownerDisplay = this.ownerDisplayName || this.group.ownerId || '\u2014';

    return html`
      <scion-detail-header heading=${this.group.name}>
        <scion-breadcrumb
          slot="back"
          .crumbs=${[
            { label: 'Groups', href: '/admin/groups' },
            current(this.group.name || this.groupId),
          ]}
        ></scion-breadcrumb>
        <div slot="icon" class="group-icon ${this.group.groupType}" aria-hidden="true">
          <sl-icon name="${isProjectAgents ? 'cpu' : 'people'}"></sl-icon>
        </div>
        <span class="type-badge ${this.group.groupType}">
          ${isProjectAgents ? 'project agents' : 'explicit'}
        </span>
        ${isScimManaged
          ? html`
              <sl-tooltip content="Managed by your identity provider via SCIM">
                <sl-badge variant="primary" pill data-scim-managed-badge>SCIM</sl-badge>
              </sl-tooltip>
            `
          : nothing}
        <span slot="meta" class="header-slug">${this.group.slug}</span>
        ${canEdit || canDelete
          ? html`
              <div slot="actions" class="header-actions">
                ${canEdit
                  ? html`
                      <sl-button
                        id="edit-group-btn"
                        variant="default"
                        size="small"
                        @click=${() => this.handleEditClick()}
                      >
                        <sl-icon slot="prefix" name="pencil" aria-hidden="true"></sl-icon>
                        Edit
                      </sl-button>
                    `
                  : nothing}
                ${canDelete
                  ? html`
                      <sl-dropdown>
                        <sl-button
                          slot="trigger"
                          variant="default"
                          size="small"
                          caret
                          aria-label="More actions"
                        >
                          <sl-icon name="three-dots-vertical" aria-hidden="true"></sl-icon>
                        </sl-button>
                        <sl-menu>
                          ${isScimManaged
                            ? html`
                                <sl-tooltip content="Managed by your identity provider via SCIM">
                                  <sl-menu-item
                                    id="delete-group-item"
                                    disabled
                                    data-scim-delete-disabled
                                  >
                                    <sl-icon
                                      slot="prefix"
                                      name="trash"
                                      aria-hidden="true"
                                    ></sl-icon>
                                    Delete group
                                  </sl-menu-item>
                                </sl-tooltip>
                              `
                            : html`
                                <sl-menu-item
                                  id="delete-group-item"
                                  @click=${() => this.handleDeleteClick()}
                                  style="color: var(--sl-color-danger-600, #dc2626);"
                                >
                                  <sl-icon slot="prefix" name="trash" aria-hidden="true"></sl-icon>
                                  Delete group
                                </sl-menu-item>
                              `}
                        </sl-menu>
                      </sl-dropdown>
                    `
                  : nothing}
              </div>
            `
          : nothing}
      </scion-detail-header>

      ${isProjectAgents
        ? html`
            <sl-alert variant="neutral" open class="system-managed-alert">
              <sl-icon slot="icon" name="info-circle" aria-hidden="true"></sl-icon>
              This group is system-managed. Its membership mirrors the agents of project
              ${this.group.projectId ?? 'unknown'} and cannot be edited.
            </sl-alert>
          `
        : isScimManaged
          ? html`
              <sl-alert variant="neutral" open class="system-managed-alert" data-scim-managed-alert>
                <sl-icon slot="icon" name="info-circle" aria-hidden="true"></sl-icon>
                This group is managed by your identity provider via SCIM. Name, description, owner,
                deletion, and human user memberships are controlled by SCIM; labels and nested group
                or agent memberships can still be managed locally.
              </sl-alert>
            `
          : nothing}

      <div class="details-card">
        <div class="details-grid">
          <div class="detail-item">
            <span class="detail-label">Description</span>
            <span class="detail-value">${this.group.description || '\u2014'}</span>
          </div>
          <div class="detail-item">
            <span class="detail-label">Owner</span>
            <span class="detail-value${this.ownerDisplayName ? '' : ' mono'}">${ownerDisplay}</span>
          </div>
          <div class="detail-item">
            <span class="detail-label">Created</span>
            <span class="detail-value">${this.formatRelativeTime(this.group.created)}</span>
          </div>
          <div class="detail-item">
            <span class="detail-label">Updated</span>
            <span class="detail-value">${this.formatRelativeTime(this.group.updated)}</span>
          </div>
          ${labels.length > 0
            ? html`
                <div class="detail-item">
                  <span class="detail-label">Labels</span>
                  <div class="labels-container">
                    ${labels.map(
                      ([key, value]) => html`<span class="label-tag">${key}=${value}</span>`
                    )}
                  </div>
                </div>
              `
            : nothing}
          ${this.group.projectId
            ? html`
                <div class="detail-item">
                  <span class="detail-label">Project</span>
                  <span class="detail-value mono">${this.group.projectId}</span>
                </div>
              `
            : nothing}
        </div>
      </div>

      ${accessConstraintsEnabled()
        ? html`
            <scion-boundary-summary-notice
              label="Access constraints"
              .groups=${this.boundaryGroups}
              ?loading=${this.boundaryLoading}
              error=${this.boundaryError}
              filterUrl="/admin/access-boundaries?subjectKind=group&subjectId=${encodeURIComponent(
                this.groupId
              )}"
            ></scion-boundary-summary-notice>
          `
        : nothing}
      ${this.tokenBudgetsFlagEnabled && !isProjectAgents && !this.groupBudgetsForbidden
        ? html`
            <div style="margin-bottom: 1.5rem;" data-testid="group-token-budgets-section">
              <scion-token-budgets-panel
                heading="Pooled Token Budgets"
                emptyMessage="No pooled token budgets configured for this group."
                .budgets=${this.groupBudgets}
                .explainBudget=${operationalQuotasEnabled()
                  ? this.handleExplainGroupBudget
                  : undefined}
                ?loading=${this.groupBudgetsLoading}
                .error=${this.groupBudgetsError}
                nonAdditive
                @budgets-refresh=${() => this.loadGroupBudgets()}
              ></scion-token-budgets-panel>
            </div>
          `
        : nothing}

      <scion-group-member-editor
        groupId=${this.group.id}
        ?readOnly=${isProjectAgents}
        .scimManaged=${isScimManaged}
        .capabilities=${this.group._capabilities}
      ></scion-group-member-editor>

      <scion-group-form-dialog
        mode="edit"
        .group=${this.group}
        @group-updated=${(e: CustomEvent<GroupUpdatedDetail>) => this.handleGroupUpdated(e)}
        @group-form-cancel=${() => this.returnFocusTo('#edit-group-btn')}
      ></scion-group-form-dialog>

      <scion-group-delete-dialog
        .group=${this.group}
        .memberCount=${this.memberCount}
        @group-deleted=${(e: CustomEvent<GroupDeletedDetail>) => this.handleGroupDeleted(e)}
        @sl-after-hide=${(e: Event) => {
          const origin = e.composedPath()[0];
          if (
            origin !== e.currentTarget &&
            !(origin instanceof Element && origin.tagName === 'SL-DIALOG')
          ) {
            return;
          }
          this.returnFocusToOverflowTrigger();
        }}
      ></scion-group-delete-dialog>
    `;
  }

  private handleEditClick(): void {
    this.editDialog?.show();
  }

  private handleDeleteClick(): void {
    if (this.group?.scimManaged) return;
    this.deleteDialog?.show();
  }

  private handleGroupUpdated(e: CustomEvent<GroupUpdatedDetail>): void {
    this.group = e.detail.group;
    dispatchPageTitle(this, this.group.name || this.groupId, 'Groups');
    void this.resolveOwnerName();
    this.returnFocusTo('#edit-group-btn');
  }

  private handleGroupDeleted(_e: CustomEvent<GroupDeletedDetail>): void {
    navigateTo('/admin/groups');
  }

  /** Return focus to the element that invoked a dialog. */
  private returnFocusTo(selector: string): void {
    requestAnimationFrame(() => {
      const el = this.shadowRoot?.querySelector<HTMLElement>(selector);
      el?.focus();
    });
  }

  /** Return focus to the overflow dropdown trigger button (for delete dialog cancel). */
  private returnFocusToOverflowTrigger(): void {
    requestAnimationFrame(() => {
      const trigger = this.shadowRoot?.querySelector<HTMLElement>(
        'sl-dropdown sl-button[slot="trigger"]'
      );
      trigger?.focus();
    });
  }

  private renderLoading() {
    return html`
      <scion-breadcrumb .crumbs=${[{ label: 'Groups', href: '/admin/groups' }]}></scion-breadcrumb>
      <div class="loading-state">
        <sl-spinner></sl-spinner>
        <p>Loading group...</p>
      </div>
    `;
  }

  private renderError() {
    return html`
      <scion-breadcrumb .crumbs=${[{ label: 'Groups', href: '/admin/groups' }]}></scion-breadcrumb>

      <div class="error-state" role="alert">
        <sl-icon name="exclamation-triangle" aria-hidden="true"></sl-icon>
        <h2>Failed to Load Group</h2>
        <p>There was a problem loading this group.</p>
        <div class="error-details">${this.error || 'Group not found'}</div>
        <sl-button variant="primary" @click=${() => this.loadGroup()}>
          <sl-icon slot="prefix" name="arrow-clockwise" aria-hidden="true"></sl-icon>
          Retry
        </sl-button>
      </div>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-page-admin-group-detail': ScionPageAdminGroupDetail;
  }
}
