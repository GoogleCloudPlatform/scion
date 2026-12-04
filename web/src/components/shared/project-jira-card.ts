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
import { formatInstantWithZone, formatRelative } from '../../utils/time.js';
import type {
  JiraAccessLevel,
  JiraProjectBinding,
  JiraProjectBindingCreateRequest,
  JiraProjectBindingCreateResponse,
  JiraProjectLinkAssignRequest,
  JiraServiceAccount,
  JiraServiceAccountListResponse,
  ProjectJiraReadModel,
} from '../admin/admin-jira-types.js';
import {
  formatJiraAccessLevel,
  formatJiraBindingError,
  formatJiraLinkApiError,
  formatSharedWithSummary,
  getBindingLastErrorCode,
  getEffectiveBindingState,
  getEffectiveJiraLinkPill,
  hasWriteJiraWorkScope,
  PREVIOUS_SITE_BINDING_GUIDANCE,
  REPROOF_REQUIRED_BINDING_GUIDANCE,
  type JiraLinkApiErrorDetails,
} from './jira-link-helpers.js';

interface JiraApiErrorBody {
  error?: {
    code?: string;
    message?: string;
    details?: JiraLinkApiErrorDetails;
  };
}

@customElement('scion-project-jira-card')
export class ScionProjectJiraCard extends LitElement {
  @property({ type: String }) projectId = '';

  @state() private loading = true;
  @state() private data: ProjectJiraReadModel | null = null;
  @state() private cardHidden = false;
  @state() private error: string | null = null;
  @state() private notice: { variant: 'success' | 'warning' | 'error'; message: string } | null =
    null;

  // Inline assign state (hub admin when unlinked)
  @state() private serviceAccounts: JiraServiceAccount[] = [];
  @state() private serviceAccountsLoading = false;
  @state() private serviceAccountsLoaded = false;
  @state() private assignAsaId = '';
  @state() private assignAccessLevel: JiraAccessLevel = 'read';
  @state() private assignSubmitting = false;
  @state() private assignError: string | null = null;

  // Verify state
  @state() private verifying = false;

  // Binding add / remove state
  @state() private newBindingKey = '';
  @state() private bindingSubmitting = false;
  @state() private bindingError: string | null = null;
  @state() private removingBindingId: string | null = null;

  static override styles = css`
    :host {
      display: block;
    }

    .section {
      background: var(--scion-surface, #ffffff);
      border: 1px solid var(--scion-border, #e2e8f0);
      border-radius: var(--scion-radius-lg, 0.75rem);
      padding: 1.5rem;
      margin-bottom: 1.5rem;
    }

    .card-header {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 0.75rem;
      flex-wrap: wrap;
      margin: 0 0 1rem 0;
      padding-bottom: 0.75rem;
      border-bottom: 1px solid var(--scion-border, #e2e8f0);
    }

    .card-header-left {
      display: flex;
      align-items: center;
      gap: 0.5rem;
    }

    .card-title {
      font-size: 1.125rem;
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

    .status-banner {
      font-size: 0.875rem;
      padding: 0.75rem 1rem;
      border-radius: var(--scion-radius, 0.5rem);
      margin-bottom: 1rem;
      line-height: 1.45;
    }

    .status-banner.success {
      background: var(--scion-success-bg, #dcfce7);
      color: var(--scion-success-text, #166534);
      border: 1px solid var(--scion-success-border, #86efac);
    }

    .status-banner.warning {
      background: var(--scion-warning-bg, #fefce8);
      color: var(--scion-warning-text, #854d0e);
      border: 1px solid var(--scion-warning-border, #fde047);
    }

    .status-banner.error {
      background: var(--scion-error-bg, #fef2f2);
      color: var(--scion-error-text, #991b1b);
      border: 1px solid var(--scion-error-border, #fca5a5);
    }

    .status-banner.info {
      background: var(--scion-bg-subtle, #f8fafc);
      color: var(--scion-text, #1e293b);
      border: 1px solid var(--scion-border, #e2e8f0);
    }

    .muted {
      font-size: 0.875rem;
      color: var(--scion-text-muted, #64748b);
      margin: 0;
      line-height: 1.5;
    }

    .hint {
      font-size: 0.75rem;
      color: var(--scion-text-muted, #64748b);
      line-height: 1.4;
    }

    .mono {
      font-family: var(--scion-font-mono, monospace);
      word-break: break-all;
    }

    .meta-grid {
      display: grid;
      grid-template-columns: repeat(auto-fit, minmax(12rem, 1fr));
      gap: 1rem;
      margin-bottom: 1rem;
    }

    .meta-item {
      display: flex;
      flex-direction: column;
      gap: 0.25rem;
    }

    .meta-label {
      font-size: 0.75rem;
      font-weight: 600;
      text-transform: uppercase;
      letter-spacing: 0.03em;
      color: var(--scion-text-muted, #64748b);
    }

    .meta-value {
      font-size: 0.875rem;
      font-weight: 500;
      color: var(--scion-text, #1e293b);
    }

    .shared-with-box {
      font-size: 0.8125rem;
      padding: 0.75rem 1rem;
      border-radius: var(--scion-radius, 0.5rem);
      background: var(--scion-bg-subtle, #f8fafc);
      border: 1px solid var(--scion-border, #e2e8f0);
      color: var(--scion-text, #1e293b);
      margin-bottom: 1rem;
      display: flex;
      flex-direction: column;
      gap: 0.25rem;
      line-height: 1.45;
    }

    .status-explanation {
      font-size: 0.8125rem;
      padding: 0.625rem 0.875rem;
      border-radius: var(--scion-radius, 0.5rem);
      margin-bottom: 1rem;
      line-height: 1.45;
    }

    .status-explanation.danger {
      background: var(--scion-error-bg, #fef2f2);
      color: var(--scion-error-text, #991b1b);
      border: 1px solid var(--scion-error-border, #fca5a5);
    }

    .status-explanation.warning {
      background: var(--scion-warning-bg, #fefce8);
      color: var(--scion-warning-text, #854d0e);
      border: 1px solid var(--scion-warning-border, #fde047);
    }

    .assign-form {
      margin-top: 1rem;
      padding-top: 1rem;
      border-top: 1px solid var(--scion-border, #e2e8f0);
      display: flex;
      flex-direction: column;
      gap: 0.875rem;
    }

    .assign-row {
      display: grid;
      grid-template-columns: repeat(auto-fit, minmax(14rem, 1fr));
      gap: 0.75rem;
      align-items: start;
    }

    .form-field {
      display: flex;
      flex-direction: column;
      gap: 0.375rem;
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

    .bindings-section {
      margin-top: 1rem;
      padding-top: 1rem;
      border-top: 1px solid var(--scion-border, #e2e8f0);
    }

    .bindings-title {
      font-size: 0.875rem;
      font-weight: 600;
      color: var(--scion-text, #1e293b);
      margin: 0 0 0.75rem 0;
    }

    .binding-items {
      display: flex;
      flex-direction: column;
      gap: 0.5rem;
      margin-bottom: 0.875rem;
    }

    .binding-row {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 0.75rem;
      flex-wrap: wrap;
      padding: 0.5rem 0.75rem;
      border-radius: var(--scion-radius, 0.5rem);
      background: var(--scion-bg-subtle, #f8fafc);
      border: 1px solid var(--scion-border, #e2e8f0);
    }

    .binding-row.has-error {
      background: var(--scion-error-bg, #fef2f2);
      border-color: var(--scion-error-border, #fca5a5);
    }

    .binding-row.previous-site {
      background: var(--scion-warning-bg, #fefce8);
      border-color: var(--scion-warning-border, #fde047);
    }

    .binding-main {
      display: flex;
      flex-direction: column;
      gap: 0.25rem;
      min-width: 0;
      flex: 1;
    }

    .binding-guidance {
      font-size: 0.75rem;
      line-height: 1.4;
      color: var(--scion-warning-text, #854d0e);
    }

    .binding-info {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      flex-wrap: wrap;
    }

    .binding-key {
      font-family: var(--scion-font-mono, monospace);
      font-weight: 600;
      font-size: 0.875rem;
      color: var(--scion-text, #1e293b);
    }

    .add-binding-form {
      display: flex;
      align-items: flex-end;
      gap: 0.5rem;
      flex-wrap: wrap;
    }

    .add-binding-input {
      flex: 1;
      min-width: 12rem;
      max-width: 20rem;
    }

    .link-inline {
      color: var(--scion-primary, #3b82f6);
      text-decoration: none;
      font-weight: 500;
    }

    .link-inline:hover {
      text-decoration: underline;
    }
  `;

  private loadedProjectId: string | null = null;

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    this.loadedProjectId = null;
  }

  override updated(changed: Map<string, unknown>): void {
    super.updated(changed);
    if (changed.has('projectId') && this.projectId && this.projectId !== this.loadedProjectId) {
      void this.loadProjectJira();
    }
  }

  private get selectedAssignAsa(): JiraServiceAccount | null {
    if (!this.assignAsaId) return null;
    return this.serviceAccounts.find((a) => a.id === this.assignAsaId) ?? null;
  }

  private get canChooseReadWrite(): boolean {
    const asa = this.selectedAssignAsa;
    if (!asa) return true;
    return hasWriteJiraWorkScope(asa);
  }

  private get showReadMcpWarning(): boolean {
    const asa = this.selectedAssignAsa;
    return this.assignAccessLevel === 'read' && asa !== null && !asa.mcp_read_key_present;
  }

  async loadProjectJira(): Promise<void> {
    const pid = this.projectId;
    if (!pid) return;
    this.loadedProjectId = pid;
    this.loading = true;
    this.cardHidden = false;
    try {
      const res = await apiFetch(`/api/v1/projects/${encodeURIComponent(pid)}/jira`, {
        suppressAccessDeniedToast: true,
      });
      if (this.projectId !== pid) return;
      if (res.status === 404) {
        this.cardHidden = true;
        this.data = null;
        this.error = null;
        return;
      }
      if (!res.ok) {
        this.error = await extractApiError(res, 'Failed to load Jira integration status');
        this.data = null;
        return;
      }
      const model = (await res.json()) as ProjectJiraReadModel;
      this.data = model;
      this.error = null;

      if (
        model.site_configured &&
        model.cloud_id_resolved &&
        !model.linked &&
        model.can_assign &&
        !this.serviceAccountsLoaded
      ) {
        void this.loadServiceAccountsForAssign();
      }
    } catch {
      if (this.projectId !== pid) return;
      this.error = 'Failed to load Jira integration status';
    } finally {
      if (this.projectId === pid) {
        this.loading = false;
      }
    }
  }

  private async loadServiceAccountsForAssign(): Promise<void> {
    if (this.serviceAccountsLoading) return;
    this.serviceAccountsLoading = true;
    try {
      const res = await apiFetch('/api/v1/jira/service-accounts', {
        suppressAccessDeniedToast: true,
      });
      if (res.ok) {
        const data = (await res.json()) as JiraServiceAccountListResponse;
        this.serviceAccounts = Array.isArray(data.service_accounts) ? data.service_accounts : [];
        this.serviceAccountsLoaded = true;
      }
    } catch {
      // Leave list empty; user can retry or use Admin → Integrations → Jira.
    } finally {
      this.serviceAccountsLoading = false;
    }
  }

  private async parseErrorResponse(
    res: Response,
    fallback: string,
    context?: { newKey?: string }
  ): Promise<{ code?: string | undefined; message: string }> {
    let body: JiraApiErrorBody | null;
    try {
      body = (await res.clone().json()) as JiraApiErrorBody;
    } catch {
      body = null;
    }
    const code = body?.error?.code;
    const serverMessage = body?.error?.message;
    const details = body?.error?.details;
    if (code) {
      return {
        code,
        message: formatJiraLinkApiError(code, serverMessage, details, context),
      };
    }
    return { message: await extractApiError(res, fallback) };
  }

  private handleAssignAsaChange(asaId: string): void {
    this.assignAsaId = asaId;
    if (this.assignAccessLevel === 'read_write' && !this.canChooseReadWrite) {
      this.assignAccessLevel = 'read';
    }
  }

  private async handleAssignSubmit(e: Event): Promise<void> {
    e.preventDefault();
    if (!this.data?.can_assign || this.assignSubmitting) return;
    this.assignError = null;
    this.notice = null;

    if (!this.assignAsaId.trim()) {
      this.assignError = 'Select an Atlassian service account.';
      return;
    }
    if (this.assignAccessLevel === 'read_write' && !this.canChooseReadWrite) {
      this.assignError =
        'Read-write access requires the write:jira-work scope on the selected Atlassian service account.';
      return;
    }

    const payload: JiraProjectLinkAssignRequest = {
      service_account_id: this.assignAsaId.trim(),
      access_level: this.assignAccessLevel,
    };

    this.assignSubmitting = true;
    try {
      const res = await apiFetch(`/api/v1/projects/${encodeURIComponent(this.projectId)}/jira`, {
        method: 'PUT',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(payload),
        suppressAccessDeniedToast: true,
      });
      if (!res.ok) {
        const parsed = await this.parseErrorResponse(
          res,
          'Failed to assign Atlassian service account'
        );
        this.assignError = parsed.message;
        return;
      }
      const updated = (await res.json()) as ProjectJiraReadModel;
      this.data = updated;
      this.assignAsaId = '';
      this.assignAccessLevel = 'read';
      this.notice = {
        variant: 'success',
        message: 'Linked project to Jira.',
      };
    } catch {
      this.assignError = 'Failed to assign Atlassian service account';
    } finally {
      this.assignSubmitting = false;
    }
  }

  private async handleVerify(): Promise<void> {
    if (!this.data?.can_bind || this.verifying) return;
    this.verifying = true;
    this.notice = null;
    this.bindingError = null;
    try {
      const res = await apiFetch(
        `/api/v1/projects/${encodeURIComponent(this.projectId)}/jira/verify`,
        {
          method: 'POST',
          suppressAccessDeniedToast: true,
        }
      );
      if (!res.ok) {
        const parsed = await this.parseErrorResponse(res, 'Failed to verify Jira bindings');
        this.notice = { variant: 'error', message: parsed.message };
        return;
      }
      const updated = (await res.json()) as ProjectJiraReadModel;
      this.data = updated;
      const pill = getEffectiveJiraLinkPill(
        updated.status?.state,
        updated.service_account?.status?.state,
        updated.bindings,
        updated.status
      );
      this.notice = {
        variant:
          pill.variant === 'success'
            ? 'success'
            : pill.variant === 'warning' || pill.variant === 'neutral'
              ? 'warning'
              : 'error',
        message: pill.stateKey === 'ok' ? pill.message : pill.message,
      };
    } catch {
      this.notice = { variant: 'error', message: 'Failed to verify Jira bindings' };
    } finally {
      this.verifying = false;
    }
  }

  private async handleAddBinding(e: Event): Promise<void> {
    e.preventDefault();
    if (!this.data?.can_bind || this.bindingSubmitting) return;
    const key = this.newBindingKey.trim();
    this.bindingError = null;
    this.notice = null;
    if (!key) {
      this.bindingError = 'Enter a Jira project key (for example, ENG).';
      return;
    }

    const payload: JiraProjectBindingCreateRequest = {
      jira_project_key: key,
    };

    this.bindingSubmitting = true;
    try {
      const res = await apiFetch(
        `/api/v1/projects/${encodeURIComponent(this.projectId)}/jira/bindings`,
        {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify(payload),
          suppressAccessDeniedToast: true,
        }
      );
      if (!res.ok) {
        const parsed = await this.parseErrorResponse(res, 'Failed to bind Jira project', {
          newKey: key.toUpperCase(),
        });
        this.bindingError = parsed.message;
        return;
      }
      let body: Partial<JiraProjectBindingCreateResponse> | null = null;
      try {
        body = (await res.json()) as Partial<JiraProjectBindingCreateResponse>;
      } catch {
        body = null;
      }
      const boundKey = body?.binding?.jira_project_key || key.toUpperCase();
      let message: string;
      if (body?.updated) {
        message = `Re-verified Jira project ${boundKey} on the current site.`;
      } else if (res.status === 201 || body?.created) {
        message = `Bound Jira project ${boundKey}.`;
      } else {
        message = `Jira project ${boundKey} is already bound.`;
      }
      this.newBindingKey = '';
      this.notice = {
        variant: 'success',
        message,
      };
      await this.loadProjectJira();
    } catch {
      this.bindingError = 'Failed to bind Jira project';
    } finally {
      this.bindingSubmitting = false;
    }
  }

  private async handleRemoveBinding(binding: JiraProjectBinding): Promise<void> {
    if (!this.data?.can_bind || this.removingBindingId !== null) return;
    this.removingBindingId = binding.jira_project_id;
    this.bindingError = null;
    this.notice = null;
    try {
      const res = await apiFetch(
        `/api/v1/projects/${encodeURIComponent(this.projectId)}/jira/bindings/${encodeURIComponent(binding.jira_project_id)}`,
        {
          method: 'DELETE',
          suppressAccessDeniedToast: true,
        }
      );
      if (!res.ok) {
        const parsed = await this.parseErrorResponse(res, 'Failed to remove Jira binding');
        this.bindingError = parsed.message;
        return;
      }
      this.notice = {
        variant: 'success',
        message: `Removed Jira project binding ${binding.jira_project_key}.`,
      };
      await this.loadProjectJira();
    } catch {
      this.bindingError = 'Failed to remove Jira binding';
    } finally {
      this.removingBindingId = null;
    }
  }

  private renderUnlinkedContent(model: ProjectJiraReadModel) {
    const rwDisabled = !this.canChooseReadWrite;

    return html`
      <p class="muted" data-project-jira-unlinked>Ask a hub admin to link this project to Jira.</p>

      ${model.can_assign
        ? html`
            <form
              class="assign-form"
              data-project-jira-assign-form
              @submit=${(e: Event) => void this.handleAssignSubmit(e)}
            >
              ${this.assignError
                ? html`<div class="status-banner error" data-project-jira-assign-error>
                    ${this.assignError}
                  </div>`
                : nothing}
              ${this.serviceAccountsLoading && !this.serviceAccountsLoaded
                ? html`<sl-spinner></sl-spinner>`
                : html`
                    <div class="assign-row">
                      <div class="form-field">
                        <sl-select
                          label="Atlassian Service Account"
                          placeholder="Select an Atlassian service account"
                          data-field="assign_service_account_id"
                          .value=${this.assignAsaId}
                          ?disabled=${this.assignSubmitting || this.serviceAccounts.length === 0}
                          @sl-change=${(e: Event) => {
                            this.handleAssignAsaChange((e.target as HTMLSelectElement).value);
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
                        ${this.serviceAccountsLoaded && this.serviceAccounts.length === 0
                          ? html`<span class="hint">
                              No Atlassian service accounts in the pool. Configure one in
                              <a class="link-inline" href="/admin/integrations/jira"
                                >Admin → Integrations → Jira</a
                              >.
                            </span>`
                          : nothing}
                      </div>

                      <div class="form-field">
                        <sl-select
                          label="Access Level"
                          data-field="assign_access_level"
                          .value=${this.assignAccessLevel}
                          ?disabled=${this.assignSubmitting}
                          @sl-change=${(e: Event) => {
                            this.assignAccessLevel = (e.target as HTMLSelectElement)
                              .value as JiraAccessLevel;
                          }}
                        >
                          <sl-option value="read">Read</sl-option>
                          <sl-option value="read_write" ?disabled=${rwDisabled}
                            >Read-write</sl-option
                          >
                        </sl-select>
                        ${rwDisabled
                          ? html`
                              <span class="hint" data-project-jira-rw-disabled>
                                Read-write is disabled because the selected Atlassian service
                                account lacks the <code>write:jira-work</code> scope.
                              </span>
                            `
                          : nothing}
                      </div>
                    </div>

                    ${this.showReadMcpWarning
                      ? html`
                          <div class="inline-warning" data-project-jira-mcp-warning>
                            <sl-icon name="exclamation-triangle"></sl-icon>
                            <span>
                              This Atlassian service account has no read-only MCP API key
                              configured. Agents on this project will not receive Rovo MCP access at
                              the <code>read</code> access level.
                            </span>
                          </div>
                        `
                      : nothing}

                    <div>
                      <sl-button
                        size="small"
                        variant="primary"
                        type="submit"
                        data-action="assign-project-jira"
                        ?loading=${this.assignSubmitting}
                        ?disabled=${this.serviceAccounts.length === 0}
                      >
                        Link Project to Jira
                      </sl-button>
                    </div>
                  `}
            </form>
          `
        : nothing}
    `;
  }

  private renderAssignedContent(model: ProjectJiraReadModel) {
    const asa = model.service_account!;
    const bindings = Array.isArray(model.bindings) ? model.bindings : [];
    const pill = getEffectiveJiraLinkPill(
      model.status?.state,
      asa.status?.state,
      bindings,
      model.status
    );
    const hasMixedBindings =
      pill.stateKey === 'ok' &&
      bindings.some((b) => getEffectiveBindingState(b, model.status) !== 'ok');
    const sharedSummary = formatSharedWithSummary(
      model.shared_with,
      model.shared_with_hidden_count
    );
    const checkedAt = model.status?.checked_at;

    return html`
      <div class="meta-grid">
        <div class="meta-item">
          <span class="meta-label">Atlassian Service Account</span>
          <span class="meta-value" data-project-jira-asa-name>${asa.name}</span>
          <span class="hint" data-project-jira-asa-account>
            ${asa.display_name || '—'}
            ${asa.account_id ? html`<span class="mono">(${asa.account_id})</span>` : nothing}
          </span>
        </div>

        <div class="meta-item">
          <span class="meta-label">Access Level</span>
          <span class="meta-value" data-project-jira-access-level>
            ${formatJiraAccessLevel(model.access_level)}
          </span>
        </div>

        <div class="meta-item">
          <span class="meta-label">Rovo MCP</span>
          <span class="meta-value" data-project-jira-mcp>
            ${model.mcp_available
              ? html`<sl-badge variant="success">Available</sl-badge>`
              : html`<sl-badge variant="neutral">Not available</sl-badge>`}
          </span>
        </div>

        <div class="meta-item">
          <span class="meta-label">Status</span>
          <div class="meta-value">
            <sl-badge variant=${pill.variant} data-project-jira-status-pill=${pill.stateKey}>
              ${pill.label}
            </sl-badge>
          </div>
          ${checkedAt
            ? html`<span class="hint" title=${formatInstantWithZone(checkedAt)}>
                Checked ${formatRelative(checkedAt, { style: 'short' })}
              </span>`
            : nothing}
        </div>
      </div>

      ${(pill.stateKey !== 'ok' && pill.stateKey !== 'no_bindings') || hasMixedBindings
        ? html`
            <div
              class="status-explanation ${pill.variant === 'danger' ? 'danger' : 'warning'}"
              data-project-jira-status-message
            >
              ${pill.message}
            </div>
          `
        : nothing}
      ${sharedSummary
        ? html`
            <div class="shared-with-box" data-project-jira-shared-with>
              <div><strong>Shared with:</strong> ${sharedSummary}</div>
              <span class="hint">
                Projects sharing an Atlassian service account share its Jira access reach. Use a
                dedicated Atlassian service account to isolate sensitive projects.
              </span>
            </div>
          `
        : nothing}

      <div class="bindings-section">
        <h3 class="bindings-title">Jira Project Bindings</h3>

        ${this.bindingError
          ? html`<div class="status-banner error" data-project-jira-binding-error>
              ${this.bindingError}
            </div>`
          : nothing}
        ${bindings.length === 0
          ? html`<p class="muted" data-project-jira-bindings-empty>No Jira projects bound yet.</p>`
          : html`
              <div class="binding-items" data-project-jira-bindings-list>
                ${bindings.map((binding) => {
                  const bState = getEffectiveBindingState(binding, model.status);
                  const lastErr = getBindingLastErrorCode(binding, model.status);
                  const isPreviousSite = bState === 'site_mismatch';
                  const isReproofRequired = bState === 'reproof_required';
                  const isProofFailed = bState === 'proof_failed';
                  const rowClass =
                    isPreviousSite || isReproofRequired
                      ? 'previous-site'
                      : isProofFailed
                        ? 'has-error'
                        : '';
                  return html`
                    <div
                      class="binding-row ${rowClass}"
                      data-binding-row=${binding.jira_project_id}
                      data-binding-state=${bState}
                    >
                      <div class="binding-main">
                        <div class="binding-info">
                          <span class="binding-key">${binding.jira_project_key}</span>
                          ${isPreviousSite
                            ? html`
                                <sl-badge
                                  variant="warning"
                                  data-binding-error-badge="site_mismatch"
                                  data-binding-previous-site
                                >
                                  Previous site
                                </sl-badge>
                              `
                            : isReproofRequired
                              ? html`
                                  <sl-badge
                                    variant="warning"
                                    data-binding-error-badge=${lastErr || 'reproof_required'}
                                    data-binding-reproof-required
                                  >
                                    Re-proof required
                                  </sl-badge>
                                  ${lastErr
                                    ? html`
                                        <sl-badge
                                          variant="danger"
                                          data-binding-last-error=${lastErr}
                                        >
                                          ${formatJiraBindingError(lastErr)}
                                        </sl-badge>
                                      `
                                    : nothing}
                                `
                              : isProofFailed
                                ? html`
                                    <sl-badge
                                      variant="danger"
                                      data-binding-error-badge=${lastErr || 'proof_failed'}
                                    >
                                      ${formatJiraBindingError(lastErr || 'proof_failed')}
                                    </sl-badge>
                                  `
                                : binding.verified_at
                                  ? html`
                                      <span
                                        class="hint"
                                        title=${formatInstantWithZone(binding.verified_at)}
                                      >
                                        Verified
                                        ${formatRelative(binding.verified_at, { style: 'short' })}
                                      </span>
                                    `
                                  : nothing}
                        </div>
                        ${isPreviousSite
                          ? html`
                              <span class="binding-guidance" data-binding-previous-site-guidance>
                                ${PREVIOUS_SITE_BINDING_GUIDANCE}
                              </span>
                            `
                          : isReproofRequired
                            ? html`
                                <span
                                  class="binding-guidance"
                                  data-binding-reproof-required-guidance
                                >
                                  ${REPROOF_REQUIRED_BINDING_GUIDANCE}
                                </span>
                              `
                            : nothing}
                      </div>
                      ${model.can_bind
                        ? html`
                            <sl-button
                              size="small"
                              variant="danger"
                              outline
                              data-action="remove-jira-binding"
                              data-jira-project-id=${binding.jira_project_id}
                              ?loading=${this.removingBindingId === binding.jira_project_id}
                              ?disabled=${this.removingBindingId !== null}
                              @click=${() => void this.handleRemoveBinding(binding)}
                            >
                              <sl-icon slot="prefix" name="trash"></sl-icon>
                              Remove
                            </sl-button>
                          `
                        : nothing}
                    </div>
                  `;
                })}
              </div>
            `}
        ${model.can_bind
          ? html`
              <form
                class="add-binding-form"
                data-project-jira-add-binding-form
                @submit=${(e: Event) => void this.handleAddBinding(e)}
              >
                <sl-input
                  class="add-binding-input"
                  label="Add Jira project key"
                  placeholder="e.g. ENG"
                  size="small"
                  data-field="jira_project_key"
                  .value=${this.newBindingKey}
                  ?disabled=${this.bindingSubmitting}
                  @sl-input=${(e: Event) => {
                    this.newBindingKey = (e.target as HTMLInputElement).value;
                  }}
                ></sl-input>
                <sl-button
                  size="small"
                  variant="primary"
                  type="submit"
                  data-action="add-jira-binding"
                  ?loading=${this.bindingSubmitting}
                >
                  <sl-icon slot="prefix" name="plus-lg"></sl-icon>
                  Add
                </sl-button>
              </form>
            `
          : nothing}
      </div>
    `;
  }

  override render() {
    if (this.cardHidden) return nothing;
    if (this.loading && !this.data && !this.error) {
      return nothing;
    }

    if (this.error && !this.data) {
      return html`
        <div class="section" data-testid="project-settings-jira-card">
          <div class="card-header">
            <div class="card-header-left">
              <sl-icon name="link-45deg"></sl-icon>
              <h2 class="card-title">Jira</h2>
            </div>
          </div>
          <div class="status-banner error" data-project-jira-error>${this.error}</div>
        </div>
      `;
    }

    const model = this.data;
    if (!model) return nothing;

    const siteReady = model.site_configured && model.cloud_id_resolved;
    if (!siteReady) {
      if (!model.can_assign) return nothing;
      return html`
        <div class="section" data-testid="project-settings-jira-card">
          <div class="card-header">
            <div class="card-header-left">
              <sl-icon name="link-45deg"></sl-icon>
              <h2 class="card-title">Jira</h2>
            </div>
          </div>
          <div class="status-banner info" data-project-jira-site-unconfigured>
            Jira Cloud site is not configured yet. Configure the site in
            <a class="link-inline" href="/admin/integrations/jira">Admin → Integrations → Jira</a>.
          </div>
        </div>
      `;
    }

    return html`
      <div class="section" data-testid="project-settings-jira-card">
        <div class="card-header">
          <div class="card-header-left">
            <sl-icon name="link-45deg"></sl-icon>
            <h2 class="card-title">Jira</h2>
          </div>
          <div class="header-actions">
            ${model.linked && model.can_bind
              ? html`
                  <sl-button
                    size="small"
                    variant="default"
                    data-action="verify-project-jira"
                    ?loading=${this.verifying}
                    @click=${() => void this.handleVerify()}
                  >
                    <sl-icon slot="prefix" name="arrow-clockwise"></sl-icon>
                    Verify
                  </sl-button>
                `
              : nothing}
          </div>
        </div>

        ${this.notice
          ? html`<div class="status-banner ${this.notice.variant}" data-project-jira-notice>
              ${this.notice.message}
            </div>`
          : nothing}
        ${model.linked && model.service_account
          ? this.renderAssignedContent(model)
          : this.renderUnlinkedContent(model)}
      </div>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-project-jira-card': ScionProjectJiraCard;
  }
}
