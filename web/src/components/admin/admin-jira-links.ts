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

import { apiFetch, extractApiError } from '../../client/api.js';
import { loadAdminStatus } from '../../client/admin-status.js';
import { hasAnyPermission, type AdminStatus } from '../../lib/admin-permissions.js';
import type { PageData, Project } from '../../shared/types.js';
import { formatInstantWithZone, formatRelative } from '../../utils/time.js';
import {
  formatJiraAccessLevel,
  formatJiraBindingError,
  formatJiraLinkApiError,
  getBindingLastErrorCode,
  getEffectiveBindingState,
  getEffectiveJiraLinkPill,
  hasWriteJiraWorkScope,
  PREVIOUS_SITE_BINDING_GUIDANCE,
  REPROOF_REQUIRED_BINDING_GUIDANCE,
} from '../shared/jira-link-helpers.js';
import type {
  JiraAccessLevel,
  JiraAdminLinkItem,
  JiraAdminLinksResponse,
  JiraConfigData,
  JiraProjectLinkAssignRequest,
  JiraServiceAccount,
  JiraServiceAccountListResponse,
  ProjectJiraReadModel,
} from './admin-jira-types.js';

interface JiraApiErrorBody {
  error?: {
    code?: string;
    message?: string;
  };
}

interface ProjectListResponse {
  projects?: Project[];
}

@customElement('scion-admin-jira-links')
export class ScionAdminJiraLinks extends LitElement {
  @property({ type: Object }) adminStatus: AdminStatus | null = null;
  @property({ type: Object }) pageData?: PageData;
  @property({ type: Object }) jiraConfig: JiraConfigData | null = null;
  @property({ type: Number }) configVersion = 0;

  @state() private loading = true;
  @state() private loaded = false;
  @state() private links: JiraAdminLinkItem[] = [];
  @state() private error: string | null = null;
  @state() private notice: { variant: 'success' | 'warning' | 'error'; message: string } | null =
    null;
  @state() private readOnly = false;
  @state() private loadedAdminStatus: AdminStatus | null = null;

  // Link / Edit dialog state
  @state() private formMode: 'add' | 'edit' | null = null;
  @state() private editingLink: JiraAdminLinkItem | null = null;
  @state() private dialogLoading = false;
  @state() private availableProjects: Project[] = [];
  @state() private serviceAccounts: JiraServiceAccount[] = [];
  @state() private formProjectId = '';
  @state() private formServiceAccountId = '';
  @state() private formAccessLevel: JiraAccessLevel = 'read';
  @state() private formSubmitting = false;
  @state() private formError: string | null = null;

  // Unlink confirmation dialog state
  @state() private unlinkingLink: JiraAdminLinkItem | null = null;
  @state() private unlinkSubmitting = false;
  @state() private unlinkError: string | null = null;

  private adminStatusUserId: string | null = null;

  static override styles = css`
    :host {
      display: block;
    }

    .section {
      background: var(--scion-surface, #ffffff);
      border: 1px solid var(--scion-border, #e2e8f0);
      border-radius: var(--scion-radius-lg, 0.75rem);
      padding: 1.5rem;
    }

    .section-header {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 0.75rem;
      flex-wrap: wrap;
      margin: 0 0 1rem 0;
      padding-bottom: 0.75rem;
      border-bottom: 1px solid var(--scion-border, #e2e8f0);
    }

    .section-header-left {
      display: flex;
      align-items: center;
      gap: 0.5rem;
    }

    .section-title {
      font-size: 1rem;
      font-weight: 600;
      color: var(--scion-text, #1e293b);
      margin: 0;
    }

    .header-actions {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      flex-wrap: wrap;
    }

    .section-description {
      font-size: 0.8125rem;
      color: var(--scion-text-muted, #64748b);
      margin: 0 0 1rem 0;
    }

    .status-message {
      font-size: 0.875rem;
      padding: 0.75rem 1rem;
      border-radius: var(--scion-radius, 0.5rem);
      margin-bottom: 1rem;
    }

    .status-message.success {
      background: var(--scion-success-bg, #dcfce7);
      color: var(--scion-success-text, #166534);
      border: 1px solid var(--scion-success-border, #86efac);
    }

    .status-message.warning {
      background: var(--scion-warning-bg, #fefce8);
      color: var(--scion-warning-text, #854d0e);
      border: 1px solid var(--scion-warning-border, #fde047);
    }

    .status-message.error {
      background: var(--scion-error-bg, #fef2f2);
      color: var(--scion-error-text, #991b1b);
      border: 1px solid var(--scion-error-border, #fca5a5);
    }

    .readonly-notice {
      font-size: 0.8125rem;
      color: var(--scion-text-muted, #64748b);
      background: var(--scion-bg-subtle, #f8fafc);
      border: 1px solid var(--scion-border, #e2e8f0);
      border-radius: var(--scion-radius, 0.5rem);
      padding: 0.625rem 0.875rem;
      margin-bottom: 1rem;
      display: flex;
      align-items: center;
      gap: 0.5rem;
    }

    .loading-state {
      display: flex;
      justify-content: center;
      padding: 2rem;
    }

    .empty-state {
      font-size: 0.875rem;
      color: var(--scion-text-muted, #64748b);
      background: var(--scion-bg-subtle, #f8fafc);
      border: 1px dashed var(--scion-border, #e2e8f0);
      border-radius: var(--scion-radius, 0.5rem);
      padding: 1.5rem;
      text-align: center;
    }

    .table-wrap {
      overflow-x: auto;
    }

    table {
      width: 100%;
      border-collapse: collapse;
      font-size: 0.875rem;
    }

    th {
      text-align: left;
      font-size: 0.75rem;
      font-weight: 600;
      text-transform: uppercase;
      letter-spacing: 0.03em;
      color: var(--scion-text-muted, #64748b);
      padding: 0.625rem 0.75rem;
      border-bottom: 1px solid var(--scion-border, #e2e8f0);
      white-space: nowrap;
    }

    td {
      padding: 0.75rem;
      border-bottom: 1px solid var(--scion-border, #e2e8f0);
      vertical-align: top;
      color: var(--scion-text, #1e293b);
    }

    tbody tr:last-child td {
      border-bottom: none;
    }

    .cell-primary {
      font-weight: 600;
      color: var(--scion-text, #1e293b);
    }

    .cell-sub {
      font-size: 0.75rem;
      color: var(--scion-text-muted, #64748b);
      margin-top: 0.125rem;
    }

    .mono {
      font-family: var(--scion-font-mono, monospace);
      word-break: break-all;
    }

    .binding-list {
      display: flex;
      flex-wrap: wrap;
      gap: 0.375rem;
    }

    .binding-chip {
      display: inline-flex;
      align-items: center;
      gap: 0.25rem;
      font-family: var(--scion-font-mono, monospace);
      font-size: 0.75rem;
      padding: 0.125rem 0.375rem;
      border-radius: var(--scion-radius-sm, 0.25rem);
      background: var(--scion-bg-subtle, #f8fafc);
      border: 1px solid var(--scion-border, #e2e8f0);
      color: var(--scion-text, #1e293b);
    }

    .binding-chip.has-error {
      background: var(--scion-error-bg, #fef2f2);
      border-color: var(--scion-error-border, #fca5a5);
      color: var(--scion-error-text, #991b1b);
    }

    .binding-chip.previous-site {
      background: var(--scion-warning-bg, #fefce8);
      border-color: var(--scion-warning-border, #fde047);
      color: var(--scion-warning-text, #854d0e);
    }

    .binding-cell {
      display: flex;
      flex-direction: column;
      gap: 0.375rem;
    }

    .status-cell {
      display: flex;
      flex-direction: column;
      gap: 0.25rem;
      min-width: 8rem;
    }

    .status-hint {
      font-size: 0.75rem;
      line-height: 1.4;
      color: var(--scion-text-muted, #64748b);
    }

    .status-hint.error {
      color: var(--scion-error-text, #991b1b);
    }

    .row-actions {
      display: flex;
      align-items: center;
      gap: 0.375rem;
      white-space: nowrap;
    }

    .dialog-form {
      display: flex;
      flex-direction: column;
      gap: 1rem;
    }

    .form-field {
      display: flex;
      flex-direction: column;
      gap: 0.375rem;
    }

    .field-label {
      font-size: 0.8125rem;
      font-weight: 500;
      color: var(--scion-text, #1e293b);
    }

    .static-value {
      font-size: 0.875rem;
      font-weight: 600;
      color: var(--scion-text, #1e293b);
      padding: 0.5rem 0.75rem;
      border-radius: var(--scion-radius, 0.5rem);
      background: var(--scion-bg-subtle, #f8fafc);
      border: 1px solid var(--scion-border, #e2e8f0);
    }

    .hint {
      font-size: 0.75rem;
      color: var(--scion-text-muted, #64748b);
    }

    .inline-warning {
      font-size: 0.8125rem;
      padding: 0.625rem 0.875rem;
      border-radius: var(--scion-radius, 0.5rem);
      background: var(--scion-warning-bg, #fefce8);
      color: var(--scion-warning-text, #854d0e);
      border: 1px solid var(--scion-warning-border, #fde047);
      display: flex;
      align-items: flex-start;
      gap: 0.5rem;
      line-height: 1.4;
    }

    .confirm-text {
      font-size: 0.875rem;
      color: var(--scion-text, #1e293b);
      line-height: 1.5;
      margin: 0;
    }
  `;

  override connectedCallback(): void {
    super.connectedCallback();
    void this.loadAdminStatusForUser();
    void this.loadLinks();
  }

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    this.formMode = null;
    this.editingLink = null;
    this.unlinkingLink = null;
  }

  override updated(changed: Map<string, unknown>): void {
    super.updated(changed);
    if (changed.has('adminStatus') || changed.has('pageData')) {
      void this.loadAdminStatusForUser();
    }
    if (changed.has('configVersion') && changed.get('configVersion') !== undefined) {
      void this.loadLinks();
    }
  }

  private async loadAdminStatusForUser(): Promise<void> {
    if (this.adminStatus !== null) return;
    const userId = this.pageData?.user?.id ?? null;
    if (!userId) {
      this.adminStatusUserId = null;
      this.loadedAdminStatus = null;
      return;
    }
    if (userId === this.adminStatusUserId) return;
    this.adminStatusUserId = userId;
    const status = await loadAdminStatus(userId);
    if (this.adminStatusUserId === userId) {
      this.loadedAdminStatus = status;
    }
  }

  private get effectiveAdminStatus(): AdminStatus | null {
    return this.adminStatus ?? this.loadedAdminStatus;
  }

  private get isReadOnly(): boolean {
    if (this.readOnly) return true;
    const status = this.effectiveAdminStatus;
    return status !== null && !hasAnyPermission(status, ['hub.jira.update']);
  }

  private get selectedServiceAccount(): JiraServiceAccount | null {
    if (!this.formServiceAccountId) return null;
    return this.serviceAccounts.find((a) => a.id === this.formServiceAccountId) ?? null;
  }

  private get canChooseReadWrite(): boolean {
    const asa = this.selectedServiceAccount;
    if (!asa) return true;
    return hasWriteJiraWorkScope(asa);
  }

  private get showReadMcpWarning(): boolean {
    const asa = this.selectedServiceAccount;
    return this.formAccessLevel === 'read' && asa !== null && !asa.mcp_read_key_present;
  }

  async loadLinks(): Promise<void> {
    this.loading = true;
    try {
      const res = await apiFetch('/api/v1/jira/links', {
        suppressAccessDeniedToast: true,
      });
      if (res.ok) {
        const data = (await res.json()) as JiraAdminLinksResponse;
        this.links = Array.isArray(data.links) ? data.links : [];
        this.error = null;
        this.loaded = true;
      } else {
        this.loaded = false;
        this.error = await extractApiError(res, 'Failed to load linked projects');
      }
    } catch {
      this.loaded = false;
      this.error = 'Failed to load linked projects';
    } finally {
      this.loading = false;
    }
  }

  private async loadDialogOptions(includeProjects: boolean): Promise<void> {
    this.dialogLoading = true;
    this.formError = null;
    try {
      const requests: Promise<Response>[] = [
        apiFetch('/api/v1/jira/service-accounts', { suppressAccessDeniedToast: true }),
      ];
      if (includeProjects) {
        requests.push(apiFetch('/api/v1/projects', { suppressAccessDeniedToast: true }));
      }
      const [asaRes, projectsRes] = await Promise.all(requests);
      if (asaRes.ok) {
        const asaData = (await asaRes.json()) as JiraServiceAccountListResponse;
        this.serviceAccounts = Array.isArray(asaData.service_accounts)
          ? asaData.service_accounts
          : [];
      } else {
        this.serviceAccounts = [];
        this.formError = await extractApiError(asaRes, 'Failed to load Atlassian service accounts');
      }
      if (includeProjects && projectsRes) {
        if (projectsRes.ok) {
          const projData = (await projectsRes.json()) as ProjectListResponse;
          const linkedIds = new Set(this.links.map((l) => l.project_id));
          const allProjects = Array.isArray(projData.projects) ? projData.projects : [];
          this.availableProjects = allProjects
            .filter((p) => !linkedIds.has(p.id))
            .sort((a, b) => a.name.localeCompare(b.name));
        } else {
          this.availableProjects = [];
          this.formError =
            this.formError || (await extractApiError(projectsRes, 'Failed to load projects'));
        }
      }

      // Re-validate selected access level against fetched ASA scopes.
      if (this.formAccessLevel === 'read_write' && !this.canChooseReadWrite) {
        this.formAccessLevel = 'read';
      }
    } catch {
      this.formError = 'Failed to load link options';
    } finally {
      this.dialogLoading = false;
    }
  }

  private openAddDialog(): void {
    if (this.isReadOnly) return;
    this.formMode = 'add';
    this.editingLink = null;
    this.formProjectId = '';
    this.formServiceAccountId = '';
    this.formAccessLevel = 'read';
    this.formError = null;
    void this.loadDialogOptions(true);
  }

  private openEditDialog(link: JiraAdminLinkItem): void {
    if (this.isReadOnly) return;
    this.formMode = 'edit';
    this.editingLink = link;
    this.formProjectId = link.project_id;
    this.formServiceAccountId = link.service_account_id;
    this.formAccessLevel = link.access_level;
    this.formError = null;
    void this.loadDialogOptions(false);
  }

  private closeFormDialog(): void {
    this.formMode = null;
    this.editingLink = null;
    this.formProjectId = '';
    this.formServiceAccountId = '';
    this.formAccessLevel = 'read';
    this.formError = null;
  }

  private openUnlinkDialog(link: JiraAdminLinkItem): void {
    if (this.isReadOnly) return;
    this.unlinkingLink = link;
    this.unlinkError = null;
  }

  private closeUnlinkDialog(): void {
    this.unlinkingLink = null;
    this.unlinkError = null;
  }

  private handleServiceAccountChange(asaId: string): void {
    this.formServiceAccountId = asaId;
    if (this.formAccessLevel === 'read_write' && !this.canChooseReadWrite) {
      this.formAccessLevel = 'read';
    }
  }

  private async parseErrorResponse(res: Response, fallback: string): Promise<string> {
    let body: JiraApiErrorBody | null;
    try {
      body = (await res.clone().json()) as JiraApiErrorBody;
    } catch {
      body = null;
    }
    const code = body?.error?.code;
    const serverMessage = body?.error?.message;
    if (code) {
      return formatJiraLinkApiError(code, serverMessage);
    }
    return extractApiError(res, fallback);
  }

  private notifyLinksChanged(): void {
    this.dispatchEvent(
      new CustomEvent('jira-links-changed', {
        bubbles: true,
        composed: true,
      })
    );
  }

  private async handleFormSubmit(e: Event): Promise<void> {
    e.preventDefault();
    if (this.isReadOnly || this.formSubmitting || !this.formMode) return;
    this.formError = null;

    const projectId =
      this.formMode === 'edit' ? (this.editingLink?.project_id ?? '') : this.formProjectId.trim();
    const asaId = this.formServiceAccountId.trim();

    if (!projectId) {
      this.formError = 'Select a Scion project.';
      return;
    }
    if (!asaId) {
      this.formError = 'Select an Atlassian service account.';
      return;
    }
    if (this.formAccessLevel === 'read_write' && !this.canChooseReadWrite) {
      this.formError =
        'Read-write access requires the write:jira-work scope on the selected Atlassian service account.';
      return;
    }

    const payload: JiraProjectLinkAssignRequest = {
      service_account_id: asaId,
      access_level: this.formAccessLevel,
    };
    if (this.formMode === 'edit' && this.editingLink?.updated) {
      payload.updated = this.editingLink.updated;
    }

    const projectName =
      this.formMode === 'edit'
        ? (this.editingLink?.project_name ?? projectId)
        : (this.availableProjects.find((p) => p.id === projectId)?.name ?? projectId);

    this.formSubmitting = true;
    try {
      const res = await apiFetch(`/api/v1/projects/${encodeURIComponent(projectId)}/jira`, {
        method: 'PUT',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(payload),
        suppressAccessDeniedToast: true,
      });
      if (!res.ok) {
        if (res.status === 403) {
          this.readOnly = true;
          this.closeFormDialog();
          this.error = await extractApiError(
            res,
            'Insufficient permissions: requires hub.jira.update'
          );
          return;
        }
        this.formError = await this.parseErrorResponse(res, 'Failed to save Jira project link');
        return;
      }

      const result = (await res.json()) as ProjectJiraReadModel;
      const wasEdit = this.formMode === 'edit';
      this.closeFormDialog();

      const bindings = Array.isArray(result.bindings) ? result.bindings : [];
      const siteMismatchKeys: string[] = [];
      const proofFailedKeys: string[] = [];
      const reproofRequiredKeys: string[] = [];
      for (const b of bindings) {
        const bState = getEffectiveBindingState(b, result.status);
        const lastErr = getBindingLastErrorCode(b, result.status);
        if (bState === 'site_mismatch') {
          siteMismatchKeys.push(b.jira_project_key);
        } else if (bState === 'proof_failed' || (bState === 'reproof_required' && lastErr)) {
          proofFailedKeys.push(b.jira_project_key);
        } else if (bState === 'reproof_required') {
          reproofRequiredKeys.push(b.jira_project_key);
        }
      }

      const noticeParts: string[] = [];
      if (proofFailedKeys.length > 0) {
        noticeParts.push(
          `re-proving failed for: ${proofFailedKeys.join(', ')} (grant the assigned Atlassian service account a role in those Jira projects or remove the affected bindings)`
        );
      }
      if (reproofRequiredKeys.length > 0) {
        noticeParts.push(
          `not yet verified with the assigned Atlassian service account: ${reproofRequiredKeys.join(', ')} (click Verify or re-add the keys)`
        );
      }
      if (siteMismatchKeys.length > 0) {
        noticeParts.push(
          `verified on a previous Jira site: ${siteMismatchKeys.join(', ')} (re-add the keys on the current site or remove them)`
        );
      }

      if (noticeParts.length > 0) {
        this.notice = {
          variant: 'warning',
          message: `Updated Jira link for "${projectName}": ${noticeParts.join('; ')}.`,
        };
      } else if (
        result.status?.state === 'binding_lost' ||
        result.status?.state === 'proof_failed'
      ) {
        this.notice = {
          variant: 'warning',
          message: `Updated Jira link for "${projectName}", but one or more existing Jira project bindings could not be verified with the assigned Atlassian service account.`,
        };
      } else {
        this.notice = {
          variant: 'success',
          message: wasEdit
            ? `Updated Jira link for "${projectName}".`
            : `Linked "${projectName}" to Jira.`,
        };
      }

      await this.loadLinks();
      this.notifyLinksChanged();
    } catch {
      this.formError = 'Failed to save Jira project link';
    } finally {
      this.formSubmitting = false;
    }
  }

  private async handleConfirmUnlink(): Promise<void> {
    const link = this.unlinkingLink;
    if (this.isReadOnly || this.unlinkSubmitting || !link) return;
    this.unlinkSubmitting = true;
    this.unlinkError = null;
    try {
      const res = await apiFetch(`/api/v1/projects/${encodeURIComponent(link.project_id)}/jira`, {
        method: 'DELETE',
        suppressAccessDeniedToast: true,
      });
      if (!res.ok) {
        if (res.status === 403) {
          this.readOnly = true;
          this.closeUnlinkDialog();
          this.error = await extractApiError(
            res,
            'Insufficient permissions: requires hub.jira.update'
          );
          return;
        }
        this.unlinkError = await this.parseErrorResponse(res, 'Failed to unlink project from Jira');
        return;
      }

      const projectName = link.project_name;
      this.closeUnlinkDialog();
      this.notice = {
        variant: 'success',
        message: `Unlinked "${projectName}" from Jira.`,
      };
      await this.loadLinks();
      this.notifyLinksChanged();
    } catch {
      this.unlinkError = 'Failed to unlink project from Jira';
    } finally {
      this.unlinkSubmitting = false;
    }
  }

  private renderBindingsCell(link: JiraAdminLinkItem) {
    const bindings = Array.isArray(link.bindings) ? link.bindings : [];
    if (bindings.length === 0) {
      return html`<span class="hint" data-link-bindings>—</span>`;
    }
    const hasPreviousSite = bindings.some(
      (b) => getEffectiveBindingState(b, link.status) === 'site_mismatch'
    );
    const hasReproofRequired = bindings.some(
      (b) => getEffectiveBindingState(b, link.status) === 'reproof_required'
    );
    return html`
      <div class="binding-cell" data-link-bindings>
        <div class="binding-list">
          ${bindings.map((b) => {
            const bState = getEffectiveBindingState(b, link.status);
            const lastErr = getBindingLastErrorCode(b, link.status);
            const isPreviousSite = bState === 'site_mismatch';
            const isReproofRequired = bState === 'reproof_required';
            const isProofFailed = bState === 'proof_failed';
            const chipClass =
              isPreviousSite || isReproofRequired
                ? 'previous-site'
                : isProofFailed
                  ? 'has-error'
                  : '';
            const titleText = isPreviousSite
              ? PREVIOUS_SITE_BINDING_GUIDANCE
              : isReproofRequired
                ? lastErr
                  ? `${REPROOF_REQUIRED_BINDING_GUIDANCE} (${formatJiraBindingError(lastErr)})`
                  : REPROOF_REQUIRED_BINDING_GUIDANCE
                : isProofFailed
                  ? formatJiraBindingError(lastErr || 'proof_failed')
                  : b.jira_project_key;
            return html`
              <span
                class="binding-chip ${chipClass}"
                title=${titleText}
                data-binding-key=${b.jira_project_key}
                data-binding-state=${bState}
              >
                ${b.jira_project_key}
                ${isPreviousSite
                  ? html`<sl-badge
                      variant="warning"
                      data-binding-error="site_mismatch"
                      data-binding-previous-site
                      >Previous site</sl-badge
                    >`
                  : isReproofRequired
                    ? html`<sl-badge
                        variant="warning"
                        data-binding-error=${lastErr || 'reproof_required'}
                        data-binding-reproof-required
                        >Re-proof required</sl-badge
                      >`
                    : isProofFailed
                      ? html`<sl-badge
                          variant="danger"
                          data-binding-error=${lastErr || 'proof_failed'}
                          >Error</sl-badge
                        >`
                      : nothing}
              </span>
            `;
          })}
        </div>
        ${hasPreviousSite
          ? html`<span class="status-hint" data-link-previous-site-guidance
              >${PREVIOUS_SITE_BINDING_GUIDANCE}</span
            >`
          : nothing}
        ${hasReproofRequired
          ? html`<span class="status-hint" data-link-reproof-required-guidance
              >${REPROOF_REQUIRED_BINDING_GUIDANCE}</span
            >`
          : nothing}
      </div>
    `;
  }

  private renderStatusCell(link: JiraAdminLinkItem) {
    const pill = getEffectiveJiraLinkPill(
      link.status?.state,
      link.service_account_state,
      link.bindings,
      link.status
    );
    const hasMixedBindings =
      pill.stateKey === 'ok' &&
      Array.isArray(link.bindings) &&
      link.bindings.some((b) => getEffectiveBindingState(b, link.status) !== 'ok');
    return html`
      <div class="status-cell" data-link-status=${link.project_id}>
        <div>
          <sl-badge variant=${pill.variant} data-link-status-pill=${pill.stateKey}
            >${pill.label}</sl-badge
          >
        </div>
        ${pill.stateKey !== 'ok' || hasMixedBindings
          ? html`<span class="status-hint ${pill.variant === 'danger' ? 'error' : ''}"
              >${pill.message}</span
            >`
          : nothing}
      </div>
    `;
  }

  private renderLastCheckedCell(link: JiraAdminLinkItem) {
    const checkedAt = link.status?.checked_at;
    if (!checkedAt) {
      return html`<span class="hint" data-link-checked>Never</span>`;
    }
    return html`
      <span class="hint" title=${formatInstantWithZone(checkedAt)} data-link-checked>
        ${formatRelative(checkedAt, { style: 'short' })}
      </span>
    `;
  }

  private renderFormDialog() {
    if (!this.formMode) return nothing;
    const isEdit = this.formMode === 'edit';
    const rwDisabled = !this.canChooseReadWrite;

    return html`
      <sl-dialog
        label=${isEdit ? 'Edit Jira Project Link' : 'Link a Project to Jira'}
        data-dialog="jira-link-form"
        ?open=${this.formMode !== null}
        @sl-request-close=${(e: Event) => {
          if (e.target !== e.currentTarget) return;
          if (this.formSubmitting) {
            e.preventDefault();
            return;
          }
          this.closeFormDialog();
        }}
      >
        <form class="dialog-form" @submit=${(e: Event) => void this.handleFormSubmit(e)}>
          ${this.formError
            ? html`<div class="status-message error" data-jira-link-form-error>
                ${this.formError}
              </div>`
            : nothing}
          ${this.dialogLoading
            ? html`<div class="loading-state"><sl-spinner></sl-spinner></div>`
            : html`
                ${isEdit
                  ? html`
                      <div class="form-field">
                        <span class="field-label">Scion Project</span>
                        <div class="static-value" data-field="project_name">
                          ${this.editingLink?.project_name}
                        </div>
                      </div>
                    `
                  : html`
                      <div class="form-field">
                        <sl-select
                          label="Scion Project"
                          placeholder="Select a Scion project"
                          data-field="project_id"
                          .value=${this.formProjectId}
                          ?disabled=${this.formSubmitting || this.availableProjects.length === 0}
                          @sl-change=${(e: Event) => {
                            this.formProjectId = (e.target as HTMLSelectElement).value;
                          }}
                        >
                          ${this.availableProjects.map(
                            (p) => html`<sl-option value=${p.id}>${p.name}</sl-option>`
                          )}
                        </sl-select>
                        ${this.availableProjects.length === 0
                          ? html`<span class="hint"
                              >All accessible Scion projects are already linked to Jira.</span
                            >`
                          : nothing}
                      </div>
                    `}

                <div class="form-field">
                  <sl-select
                    label="Atlassian Service Account"
                    placeholder="Select an Atlassian service account"
                    data-field="service_account_id"
                    .value=${this.formServiceAccountId}
                    ?disabled=${this.formSubmitting || this.serviceAccounts.length === 0}
                    @sl-change=${(e: Event) => {
                      this.handleServiceAccountChange((e.target as HTMLSelectElement).value);
                    }}
                  >
                    ${this.serviceAccounts.map(
                      (asa) => html`
                        <sl-option value=${asa.id}>
                          ${asa.name}${asa.display_name ? ` (${asa.display_name})` : ''}
                        </sl-option>
                      `
                    )}
                  </sl-select>
                  ${this.serviceAccounts.length === 0
                    ? html`<span class="hint"
                        >No Atlassian service accounts in the pool. Add one above first.</span
                      >`
                    : nothing}
                </div>

                <div class="form-field">
                  <sl-select
                    label="Access Level"
                    data-field="access_level"
                    .value=${this.formAccessLevel}
                    ?disabled=${this.formSubmitting}
                    @sl-change=${(e: Event) => {
                      this.formAccessLevel = (e.target as HTMLSelectElement)
                        .value as JiraAccessLevel;
                    }}
                  >
                    <sl-option value="read">Read</sl-option>
                    <sl-option value="read_write" ?disabled=${rwDisabled}>Read-write</sl-option>
                  </sl-select>
                  ${rwDisabled
                    ? html`
                        <span class="hint" data-jira-link-rw-disabled>
                          Read-write is disabled because the selected Atlassian service account
                          lacks the <code>write:jira-work</code> scope.
                        </span>
                      `
                    : nothing}
                </div>

                ${this.showReadMcpWarning
                  ? html`
                      <div class="inline-warning" data-jira-link-mcp-warning>
                        <sl-icon name="exclamation-triangle"></sl-icon>
                        <span>
                          This Atlassian service account has no read-only MCP API key configured.
                          Agents on this project will not receive Rovo MCP access at the
                          <code>read</code> access level.
                        </span>
                      </div>
                    `
                  : nothing}
              `}
        </form>

        <sl-button
          slot="footer"
          variant="default"
          data-action="cancel-jira-link-form"
          ?disabled=${this.formSubmitting}
          @click=${() => this.closeFormDialog()}
        >
          Cancel
        </sl-button>
        <sl-button
          slot="footer"
          variant="primary"
          data-action="submit-jira-link-form"
          ?loading=${this.formSubmitting}
          ?disabled=${this.dialogLoading}
          @click=${(e: Event) => void this.handleFormSubmit(e)}
        >
          ${isEdit ? 'Save Changes' : 'Link Project'}
        </sl-button>
      </sl-dialog>
    `;
  }

  private renderUnlinkDialog() {
    const link = this.unlinkingLink;
    if (!link) return nothing;

    return html`
      <sl-dialog
        label="Unlink Project from Jira"
        data-dialog="jira-link-unlink"
        ?open=${this.unlinkingLink !== null}
        @sl-request-close=${(e: Event) => {
          if (e.target !== e.currentTarget) return;
          if (this.unlinkSubmitting) {
            e.preventDefault();
            return;
          }
          this.closeUnlinkDialog();
        }}
      >
        ${this.unlinkError
          ? html`<div class="status-message error" data-jira-link-unlink-error>
              ${this.unlinkError}
            </div>`
          : nothing}
        <p class="confirm-text">
          Unlink <strong>${link.project_name}</strong> from Atlassian service account
          <strong>${link.service_account_name}</strong>? All Jira project bindings for this Scion
          project will be removed. The Atlassian service account will remain in the pool.
        </p>

        <sl-button
          slot="footer"
          variant="default"
          data-action="cancel-jira-link-unlink"
          ?disabled=${this.unlinkSubmitting}
          @click=${() => this.closeUnlinkDialog()}
        >
          Cancel
        </sl-button>
        <sl-button
          slot="footer"
          variant="danger"
          data-action="confirm-jira-link-unlink"
          ?loading=${this.unlinkSubmitting}
          @click=${() => void this.handleConfirmUnlink()}
        >
          Unlink
        </sl-button>
      </sl-dialog>
    `;
  }

  override render() {
    return html`
      ${this.renderFormDialog()} ${this.renderUnlinkDialog()}
      ${this.error
        ? html`<div class="status-message error" data-jira-links-error>${this.error}</div>`
        : nothing}
      ${this.notice
        ? html`<div class="status-message ${this.notice.variant}" data-jira-links-notice>
            ${this.notice.message}
          </div>`
        : nothing}

      <div class="section">
        <div class="section-header">
          <div class="section-header-left">
            <h3 class="section-title">Linked Projects</h3>
            ${this.loaded
              ? html`<sl-badge variant="neutral" data-jira-links-count
                  >${this.links.length}</sl-badge
                >`
              : nothing}
          </div>
          <div class="header-actions">
            <sl-button
              size="small"
              variant="default"
              data-action="refresh-jira-links"
              ?disabled=${this.loading}
              @click=${() => void this.loadLinks()}
            >
              <sl-icon slot="prefix" name="arrow-clockwise"></sl-icon>
              Refresh
            </sl-button>
            ${this.isReadOnly
              ? nothing
              : html`
                  <sl-button
                    size="small"
                    variant="primary"
                    data-action="open-add-jira-link"
                    @click=${() => this.openAddDialog()}
                  >
                    <sl-icon slot="prefix" name="plus-lg"></sl-icon>
                    Link a Project
                  </sl-button>
                `}
          </div>
        </div>

        <p class="section-description">
          Scion projects assigned to an Atlassian service account from the pool. Projects sharing an
          Atlassian service account share its Jira access reach.
        </p>

        ${this.isReadOnly
          ? html`
              <div class="readonly-notice" data-jira-links-readonly>
                <sl-icon name="lock"></sl-icon>
                <span>
                  Read-only: requires <code>hub.jira.update</code> permission to link or unlink
                  Scion projects.
                </span>
              </div>
            `
          : nothing}
        ${this.loading && !this.loaded
          ? html`<div class="loading-state"><sl-spinner></sl-spinner></div>`
          : this.links.length === 0
            ? html`
                <div class="empty-state" data-jira-links-empty>
                  No Scion projects are linked to Jira yet.
                </div>
              `
            : html`
                <div class="table-wrap">
                  <table data-jira-links-table>
                    <thead>
                      <tr>
                        <th>Scion Project</th>
                        <th>Atlassian Service Account</th>
                        <th>Access Level</th>
                        <th>Bindings</th>
                        <th>Status</th>
                        <th>Last Checked</th>
                        ${this.isReadOnly ? nothing : html`<th>Actions</th>`}
                      </tr>
                    </thead>
                    <tbody>
                      ${this.links.map(
                        (link) => html`
                          <tr data-link-row=${link.project_id}>
                            <td>
                              <div class="cell-primary" data-link-project-name>
                                ${link.project_name}
                              </div>
                              ${link.project_slug
                                ? html`<div class="cell-sub mono">${link.project_slug}</div>`
                                : nothing}
                            </td>
                            <td>
                              <div class="cell-primary" data-link-asa-name>
                                ${link.service_account_name}
                              </div>
                              <div class="cell-sub">
                                ${link.service_account_display_name ||
                                link.service_account_account_id}
                              </div>
                            </td>
                            <td data-link-access-level>
                              <sl-badge variant="neutral"
                                >${formatJiraAccessLevel(link.access_level)}</sl-badge
                              >
                            </td>
                            <td>${this.renderBindingsCell(link)}</td>
                            <td>${this.renderStatusCell(link)}</td>
                            <td>${this.renderLastCheckedCell(link)}</td>
                            ${this.isReadOnly
                              ? nothing
                              : html`
                                  <td>
                                    <div class="row-actions">
                                      <sl-button
                                        size="small"
                                        variant="default"
                                        data-action="edit-jira-link"
                                        data-project-id=${link.project_id}
                                        @click=${() => this.openEditDialog(link)}
                                      >
                                        <sl-icon slot="prefix" name="pencil"></sl-icon>
                                        Edit
                                      </sl-button>
                                      <sl-button
                                        size="small"
                                        variant="danger"
                                        outline
                                        data-action="unlink-jira-link"
                                        data-project-id=${link.project_id}
                                        @click=${() => this.openUnlinkDialog(link)}
                                      >
                                        <sl-icon slot="prefix" name="trash"></sl-icon>
                                        Unlink
                                      </sl-button>
                                    </div>
                                  </td>
                                `}
                          </tr>
                        `
                      )}
                    </tbody>
                  </table>
                </div>
              `}
      </div>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-admin-jira-links': ScionAdminJiraLinks;
  }
}
