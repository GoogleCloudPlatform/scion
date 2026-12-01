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
import { DialogKeyboardController, keyboardSafeDialogStyles } from '../shared/dialog-keyboard.js';

import { apiFetch, extractApiError } from '../../client/api.js';
import { loadAdminStatus } from '../../client/admin-status.js';
import { hasAnyPermission, type AdminStatus } from '../../lib/admin-permissions.js';
import type { PageData } from '../../shared/types.js';
import { formatInstantWithZone, formatRelative } from '../../utils/time.js';
import type {
  JiraConfigData,
  JiraServiceAccount,
  JiraServiceAccountCreateRequest,
  JiraServiceAccountListResponse,
  JiraServiceAccountUpdateRequest,
} from './admin-jira-types.js';

interface JiraApiErrorDetails {
  field?: string;
  existing_name?: string;
  assigned_projects?: string[];
}

interface JiraApiErrorBody {
  error?: {
    code?: string;
    message?: string;
    details?: JiraApiErrorDetails;
  };
}

export function formatJiraMcpErrorHint(code?: string): string {
  switch (code) {
    case 'mcp_api_token_auth_disabled':
      return 'Rovo MCP authentication via API token is disabled. Enable "Authentication via API token" in Atlassian Administration → Rovo → Rovo MCP server.';
    case 'mcp_forbidden':
      return 'Rovo MCP returned 403 Forbidden. Check the API key scopes or Atlassian org policy.';
    default:
      return code
        ? `Rovo MCP probe failed (${code}).`
        : 'Rovo MCP probe failed. Check the stored MCP API key and Rovo MCP settings.';
  }
}

export function formatJiraAsaErrorCode(
  code?: string,
  fallbackMessage?: string,
  details?: JiraApiErrorDetails
): string {
  switch (code) {
    case 'jira_site_not_configured':
      return 'Jira Cloud site is not configured with a resolved Cloud ID. Configure the Jira Site section above first.';
    case 'asa_auth_failed':
      return 'Atlassian rejected the OAuth credentials. Verify the Client ID and Client Secret for this Atlassian service account.';
    case 'invalid_scope':
      return 'Atlassian rejected the requested OAuth scope. Verify the scopes granted to this Atlassian service account.';
    case 'atlassian_timeout':
      return 'Timed out contacting Atlassian. Try again in a moment.';
    case 'atlassian_network_error':
      return 'Could not reach Atlassian over the network. Check hub connectivity and try again.';
    case 'atlassian_upstream_error':
      return 'Atlassian returned an upstream error. Try again in a moment.';
    case 'asa_name_conflict':
      return (
        fallbackMessage || 'An Atlassian service account with this name already exists in the pool.'
      );
    case 'asa_account_id_conflict':
      return details?.existing_name
        ? `This Atlassian service account is already registered in the pool as "${details.existing_name}".`
        : 'This Atlassian service account is already registered in the pool.';
    case 'asa_account_id_mismatch':
      return 'These credentials authenticate as a different Atlassian service account. Register a new Atlassian service account instead.';
    case 'version_conflict':
      return 'This Atlassian service account was modified concurrently. Refresh the list and try again.';
    case 'updated_required':
      return 'Missing concurrency timestamp. Refresh the list and try again.';
    default:
      return fallbackMessage || 'Atlassian service account request failed.';
  }
}

@customElement('scion-admin-jira-service-accounts')
export class ScionAdminJiraServiceAccounts extends LitElement {
  readonly _dialogKeyboard = new DialogKeyboardController(this);
  @property({ type: Object }) adminStatus: AdminStatus | null = null;
  @property({ type: Object }) pageData?: PageData;
  @property({ type: Object }) jiraConfig: JiraConfigData | null = null;
  @property({ type: Number }) configVersion = 0;
  @property({ type: Number }) linksVersion = 0;

  @state() private loading = true;
  @state() private loaded = false;
  @state() private accounts: JiraServiceAccount[] = [];
  @state() private error: string | null = null;
  @state() private notice: { variant: 'success' | 'warning' | 'error'; message: string } | null =
    null;
  @state() private readOnly = false;
  @state() private loadedAdminStatus: AdminStatus | null = null;
  @state() private verifyingId: string | null = null;

  // Add / Edit dialog state
  @state() private formMode: 'add' | 'edit' | null = null;
  @state() private editingAccount: JiraServiceAccount | null = null;
  @state() private formName = '';
  @state() private formClientId = '';
  @state() private formClientSecret = '';
  @state() private formMcpApiKey = '';
  @state() private formMcpReadApiKey = '';
  @state() private formClearMcpApiKey = false;
  @state() private formClearMcpReadApiKey = false;
  @state() private formSubmitting = false;
  @state() private formError: string | null = null;
  @state() private formFieldErrors: Record<string, string> = {};

  // Remove confirmation dialog state
  @state() private removingAccount: JiraServiceAccount | null = null;
  @state() private removeAssignedProjects: string[] = [];
  @state() private removeForceRequired = false;
  @state() private removeSubmitting = false;
  @state() private removeError: string | null = null;

  private adminStatusUserId: string | null = null;

  static override styles = css`
    ${keyboardSafeDialogStyles}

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

    .scope-list {
      display: flex;
      flex-wrap: wrap;
      gap: 0.25rem;
    }

    .scope-chip {
      font-family: var(--scion-font-mono, monospace);
      font-size: 0.75rem;
      padding: 0.125rem 0.375rem;
      border-radius: var(--scion-radius-sm, 0.25rem);
      background: var(--scion-bg-subtle, #f8fafc);
      border: 1px solid var(--scion-border, #e2e8f0);
      color: var(--scion-text, #1e293b);
    }

    .mcp-list {
      display: flex;
      flex-direction: column;
      gap: 0.25rem;
      font-size: 0.8125rem;
    }

    .mcp-entry {
      display: flex;
      align-items: center;
      gap: 0.375rem;
      flex-wrap: wrap;
    }

    .status-cell {
      display: flex;
      flex-direction: column;
      gap: 0.25rem;
      min-width: 10rem;
    }

    .status-badges {
      display: flex;
      align-items: center;
      gap: 0.375rem;
      flex-wrap: wrap;
    }

    .status-hint {
      font-size: 0.75rem;
      line-height: 1.4;
      color: var(--scion-text-muted, #64748b);
    }

    .status-hint.warning {
      color: var(--scion-warning-text, #854d0e);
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

    .secret-header {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 0.5rem;
    }

    .field-label {
      font-size: 0.8125rem;
      font-weight: 500;
      color: var(--scion-text, #1e293b);
    }

    .field-error {
      font-size: 0.75rem;
      color: var(--scion-error-text, #991b1b);
    }

    .hint {
      font-size: 0.75rem;
      color: var(--scion-text-muted, #64748b);
    }

    .confirm-text {
      font-size: 0.875rem;
      color: var(--scion-text, #1e293b);
      line-height: 1.5;
      margin: 0;
    }

    .assigned-warning {
      margin-top: 0.75rem;
      padding: 0.75rem 1rem;
      border-radius: var(--scion-radius, 0.5rem);
      background: var(--scion-warning-bg, #fefce8);
      color: var(--scion-warning-text, #854d0e);
      border: 1px solid var(--scion-warning-border, #fde047);
      font-size: 0.8125rem;
    }

    .assigned-projects-list {
      margin: 0.5rem 0 0 0;
      padding-left: 1.25rem;
    }
  `;

  override connectedCallback(): void {
    super.connectedCallback();
    void this.loadAdminStatusForUser();
    void this.loadAccounts();
  }

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    this.clearSecretInputs();
    this.formMode = null;
    this.editingAccount = null;
    this.removingAccount = null;
    this.removeAssignedProjects = [];
    this.removeForceRequired = false;
  }

  override updated(changed: Map<string, unknown>): void {
    super.updated(changed);
    if (changed.has('adminStatus') || changed.has('pageData')) {
      void this.loadAdminStatusForUser();
    }
    if (changed.has('linksVersion') && changed.get('linksVersion') !== undefined) {
      void this.loadAccounts();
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

  private clearSecretInputs(): void {
    this.formClientSecret = '';
    this.formMcpApiKey = '';
    this.formMcpReadApiKey = '';
  }

  async loadAccounts(): Promise<void> {
    this.loading = true;
    try {
      const res = await apiFetch('/api/v1/jira/service-accounts', {
        suppressAccessDeniedToast: true,
      });
      if (res.ok) {
        const data = (await res.json()) as JiraServiceAccountListResponse;
        this.accounts = Array.isArray(data.service_accounts) ? data.service_accounts : [];
        this.error = null;
        this.loaded = true;
      } else {
        this.loaded = false;
        this.error = await extractApiError(res, 'Failed to load Atlassian service accounts');
      }
    } catch {
      this.loaded = false;
      this.error = 'Failed to load Atlassian service accounts';
    } finally {
      this.loading = false;
    }
  }

  private openAddDialog(): void {
    if (this.isReadOnly) return;
    this.clearSecretInputs();
    this.formMode = 'add';
    this.editingAccount = null;
    this.formName = '';
    this.formClientId = '';
    this.formClearMcpApiKey = false;
    this.formClearMcpReadApiKey = false;
    this.formError = null;
    this.formFieldErrors = {};
  }

  private openEditDialog(account: JiraServiceAccount): void {
    if (this.isReadOnly) return;
    this.clearSecretInputs();
    this.formMode = 'edit';
    this.editingAccount = account;
    this.formName = account.name;
    this.formClientId = account.client_id;
    this.formClearMcpApiKey = false;
    this.formClearMcpReadApiKey = false;
    this.formError = null;
    this.formFieldErrors = {};
  }

  private closeFormDialog(): void {
    this.clearSecretInputs();
    this.formMode = null;
    this.editingAccount = null;
    this.formName = '';
    this.formClientId = '';
    this.formClearMcpApiKey = false;
    this.formClearMcpReadApiKey = false;
    this.formError = null;
    this.formFieldErrors = {};
  }

  private openRemoveDialog(account: JiraServiceAccount): void {
    if (this.isReadOnly) return;
    this.removingAccount = account;
    const assigned = Array.isArray(account.assigned_projects) ? account.assigned_projects : [];
    this.removeAssignedProjects = assigned;
    this.removeForceRequired = account.assigned_project_count > 0 || assigned.length > 0;
    this.removeError = null;
  }

  private closeRemoveDialog(): void {
    this.removingAccount = null;
    this.removeAssignedProjects = [];
    this.removeForceRequired = false;
    this.removeError = null;
  }

  private async parseErrorResponse(
    res: Response,
    fallback: string
  ): Promise<{
    code?: string | undefined;
    message: string;
    details?: JiraApiErrorDetails | undefined;
  }> {
    let body: JiraApiErrorBody | null;
    try {
      body = (await res.clone().json()) as JiraApiErrorBody;
    } catch {
      body = null;
    }
    const code = body?.error?.code;
    const details = body?.error?.details;
    const serverMessage = body?.error?.message;
    if (code) {
      return {
        code,
        message: formatJiraAsaErrorCode(code, serverMessage, details),
        details,
      };
    }
    return {
      message: await extractApiError(res, fallback),
      details,
    };
  }

  private async handleFormSubmit(e: Event): Promise<void> {
    e.preventDefault();
    if (this.isReadOnly || this.formSubmitting || !this.formMode) return;

    this.formError = null;
    this.formFieldErrors = {};

    const trimmedName = this.formName.trim();
    const trimmedClientId = this.formClientId.trim();

    if (this.formMode === 'add') {
      const fieldErrors: Record<string, string> = {};
      if (!trimmedName) fieldErrors.name = 'Name is required.';
      if (!trimmedClientId) fieldErrors.client_id = 'Client ID is required.';
      if (!this.formClientSecret) fieldErrors.client_secret = 'Client Secret is required.';
      if (Object.keys(fieldErrors).length > 0) {
        this.formFieldErrors = fieldErrors;
        return;
      }

      const payload: JiraServiceAccountCreateRequest = {
        name: trimmedName,
        client_id: trimmedClientId,
        client_secret: this.formClientSecret,
      };
      if (this.formMcpApiKey) {
        payload.mcp_api_key = this.formMcpApiKey;
      }
      if (this.formMcpReadApiKey) {
        payload.mcp_read_api_key = this.formMcpReadApiKey;
      }

      this.formSubmitting = true;
      try {
        const res = await apiFetch('/api/v1/jira/service-accounts', {
          method: 'POST',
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
          const parsed = await this.parseErrorResponse(
            res,
            'Failed to register Atlassian service account'
          );
          if (parsed.details?.field) {
            this.formFieldErrors = { [parsed.details.field]: parsed.message };
          }
          this.formError = parsed.message;
          return;
        }
        const created = (await res.json()) as JiraServiceAccount;
        this.accounts = [...this.accounts, created].sort((a, b) => a.name.localeCompare(b.name));
        this.closeFormDialog();
        this.notice = this.buildPostSaveNotice(
          `Registered Atlassian service account "${created.name}".`,
          created
        );
      } catch {
        this.formError = 'Failed to register Atlassian service account';
      } finally {
        this.formSubmitting = false;
      }
      return;
    }

    // Edit mode
    const existing = this.editingAccount;
    if (!existing) return;

    const payload: JiraServiceAccountUpdateRequest = {
      updated: existing.updated,
    };
    let hasChanges = false;

    if (trimmedName !== existing.name) {
      if (!trimmedName) {
        this.formFieldErrors = { name: 'Name is required.' };
        return;
      }
      payload.name = trimmedName;
      hasChanges = true;
    }
    if (trimmedClientId !== existing.client_id) {
      if (!trimmedClientId) {
        this.formFieldErrors = { client_id: 'Client ID is required.' };
        return;
      }
      payload.client_id = trimmedClientId;
      hasChanges = true;
    }
    if (this.formClientSecret) {
      payload.client_secret = this.formClientSecret;
      hasChanges = true;
    }
    if (this.formClearMcpApiKey) {
      payload.clear_mcp_api_key = true;
      hasChanges = true;
    } else if (this.formMcpApiKey) {
      payload.mcp_api_key = this.formMcpApiKey;
      hasChanges = true;
    }
    if (this.formClearMcpReadApiKey) {
      payload.clear_mcp_read_api_key = true;
      hasChanges = true;
    } else if (this.formMcpReadApiKey) {
      payload.mcp_read_api_key = this.formMcpReadApiKey;
      hasChanges = true;
    }

    if (!hasChanges) {
      this.formError = 'No changes to save.';
      return;
    }

    this.formSubmitting = true;
    try {
      const res = await apiFetch(
        `/api/v1/jira/service-accounts/${encodeURIComponent(existing.id)}`,
        {
          method: 'PUT',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify(payload),
          suppressAccessDeniedToast: true,
        }
      );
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
        const parsed = await this.parseErrorResponse(
          res,
          'Failed to update Atlassian service account'
        );
        if (parsed.details?.field) {
          this.formFieldErrors = { [parsed.details.field]: parsed.message };
        }
        this.formError = parsed.message;
        return;
      }
      const updated = (await res.json()) as JiraServiceAccount;
      this.accounts = this.accounts
        .map((a) => (a.id === updated.id ? updated : a))
        .sort((a, b) => a.name.localeCompare(b.name));
      this.closeFormDialog();
      this.notice = this.buildPostSaveNotice(
        `Updated Atlassian service account "${updated.name}".`,
        updated
      );
    } catch {
      this.formError = 'Failed to update Atlassian service account';
    } finally {
      this.formSubmitting = false;
    }
  }

  private buildPostSaveNotice(
    baseMessage: string,
    account: JiraServiceAccount
  ): { variant: 'success' | 'warning'; message: string } {
    const mcpFailed = account.status.mcp_ok === false || account.status.mcp_read_ok === false;
    if (mcpFailed) {
      return {
        variant: 'warning',
        message: `${baseMessage} ${formatJiraMcpErrorHint(account.status.mcp_error_code)}`,
      };
    }
    return { variant: 'success', message: baseMessage };
  }

  private async handleVerify(account: JiraServiceAccount): Promise<void> {
    if (this.isReadOnly || this.verifyingId !== null) return;
    this.verifyingId = account.id;
    this.error = null;
    this.notice = null;
    try {
      const res = await apiFetch(
        `/api/v1/jira/service-accounts/${encodeURIComponent(account.id)}/verify`,
        {
          method: 'POST',
          suppressAccessDeniedToast: true,
        }
      );
      if (!res.ok) {
        if (res.status === 403) {
          this.readOnly = true;
          this.error = await extractApiError(
            res,
            'Insufficient permissions: requires hub.jira.update'
          );
          return;
        }
        const parsed = await this.parseErrorResponse(
          res,
          'Failed to verify Atlassian service account'
        );
        this.error = parsed.message;
        return;
      }
      const verified = (await res.json()) as JiraServiceAccount;
      this.accounts = this.accounts.map((a) => (a.id === verified.id ? verified : a));

      if (verified.status.state === 'auth_failed') {
        this.notice = {
          variant: 'error',
          message: `Verification failed for "${verified.name}": ${formatJiraAsaErrorCode(verified.status.last_error_code)}`,
        };
      } else if (verified.status.state !== 'ok') {
        this.notice = {
          variant: 'warning',
          message: `Verification incomplete for "${verified.name}": ${formatJiraAsaErrorCode(verified.status.last_error_code)}`,
        };
      } else if (verified.status.mcp_ok === false || verified.status.mcp_read_ok === false) {
        this.notice = {
          variant: 'warning',
          message: `OAuth verified for "${verified.name}", but Rovo MCP probe failed: ${formatJiraMcpErrorHint(verified.status.mcp_error_code)}`,
        };
      } else {
        this.notice = {
          variant: 'success',
          message: `Verified Atlassian service account "${verified.name}".`,
        };
      }
    } catch {
      this.error = 'Failed to verify Atlassian service account';
    } finally {
      this.verifyingId = null;
    }
  }

  private async handleConfirmRemove(): Promise<void> {
    const account = this.removingAccount;
    if (this.isReadOnly || this.removeSubmitting || !account) return;
    this.removeSubmitting = true;
    this.removeError = null;
    try {
      const qs = this.removeForceRequired ? '?force=true' : '';
      const res = await apiFetch(
        `/api/v1/jira/service-accounts/${encodeURIComponent(account.id)}${qs}`,
        {
          method: 'DELETE',
          suppressAccessDeniedToast: true,
        }
      );
      if (!res.ok) {
        if (res.status === 403) {
          this.readOnly = true;
          this.closeRemoveDialog();
          this.error = await extractApiError(
            res,
            'Insufficient permissions: requires hub.jira.update'
          );
          return;
        }
        const parsed = await this.parseErrorResponse(
          res,
          'Failed to remove Atlassian service account'
        );
        if (res.status === 409 && !this.removeForceRequired) {
          const projects = parsed.details?.assigned_projects;
          if (Array.isArray(projects) && projects.length > 0) {
            this.removeAssignedProjects = projects;
          }
          this.removeForceRequired = true;
          this.removeError =
            parsed.message ||
            'This Atlassian service account is assigned to one or more Scion projects. Confirm force removal to unlink them and delete the account.';
          return;
        }
        this.removeError = parsed.message;
        return;
      }

      this.accounts = this.accounts.filter((a) => a.id !== account.id);
      const removedName = account.name;
      this.closeRemoveDialog();
      this.notice = {
        variant: 'success',
        message: `Removed Atlassian service account "${removedName}".`,
      };
      this.dispatchEvent(new CustomEvent('jira-asa-changed', { bubbles: true, composed: true }));
    } catch {
      this.removeError = 'Failed to remove Atlassian service account';
    } finally {
      this.removeSubmitting = false;
    }
  }

  private renderFieldError(field: string) {
    const msg = this.formFieldErrors[field];
    if (!msg) return nothing;
    return html`<span class="field-error" data-field-error=${field}>${msg}</span>`;
  }

  private renderKeyAge(iso?: string | null): string {
    if (!iso) return '';
    return formatRelative(iso, { style: 'short' });
  }

  private renderMcpKeysCell(account: JiraServiceAccount) {
    if (!account.mcp_key_present && !account.mcp_read_key_present) {
      return html`<span class="hint" data-asa-mcp-keys>Not set</span>`;
    }
    const rwAge = this.renderKeyAge(account.mcp_key_set_at);
    const rwTitle = account.mcp_key_set_at ? formatInstantWithZone(account.mcp_key_set_at) : '';
    const roAge = this.renderKeyAge(account.mcp_read_key_set_at);
    const roTitle = account.mcp_read_key_set_at
      ? formatInstantWithZone(account.mcp_read_key_set_at)
      : '';

    return html`
      <div class="mcp-list" data-asa-mcp-keys>
        ${account.mcp_key_present
          ? html`
              <div class="mcp-entry" title=${rwTitle}>
                <sl-badge variant="neutral">Read-write</sl-badge>
                ${rwAge ? html`<span class="hint">set ${rwAge}</span>` : nothing}
              </div>
            `
          : nothing}
        ${account.mcp_read_key_present
          ? html`
              <div class="mcp-entry" title=${roTitle}>
                <sl-badge variant="neutral">Read-only</sl-badge>
                ${roAge ? html`<span class="hint">set ${roAge}</span>` : nothing}
              </div>
            `
          : nothing}
      </div>
    `;
  }

  private renderStatusCell(account: JiraServiceAccount) {
    const st = account.status;
    const badgeVariant =
      st.state === 'ok' ? 'success' : st.state === 'auth_failed' ? 'danger' : 'warning';
    const badgeLabel =
      st.state === 'ok' ? 'OK' : st.state === 'auth_failed' ? 'Auth failed' : 'Unverified';
    const mcpFailed = st.mcp_ok === false || st.mcp_read_ok === false;
    const mcpHealthy = !mcpFailed && (st.mcp_ok === true || st.mcp_read_ok === true);
    const checkedLabel = st.checked_at ? formatRelative(st.checked_at, { style: 'short' }) : '';
    const checkedTitle = st.checked_at ? formatInstantWithZone(st.checked_at) : '';

    return html`
      <div class="status-cell" data-asa-status=${account.id}>
        <div class="status-badges">
          <sl-badge variant=${badgeVariant} data-asa-status-pill>${badgeLabel}</sl-badge>
          ${mcpFailed
            ? html`<sl-badge variant="warning" data-asa-mcp-badge>MCP failed</sl-badge>`
            : mcpHealthy
              ? html`<sl-badge variant="success" data-asa-mcp-badge>MCP OK</sl-badge>`
              : nothing}
        </div>
        ${st.last_error_code
          ? html`
              <span
                class="status-hint ${st.state === 'auth_failed' ? 'error' : 'warning'}"
                data-asa-status-error
              >
                ${formatJiraAsaErrorCode(st.last_error_code)}
              </span>
            `
          : nothing}
        ${mcpFailed
          ? html`
              <span class="status-hint warning" data-asa-mcp-hint>
                ${formatJiraMcpErrorHint(st.mcp_error_code)}
              </span>
            `
          : nothing}
        ${checkedLabel
          ? html`<span class="status-hint" title=${checkedTitle}>Checked ${checkedLabel}</span>`
          : nothing}
      </div>
    `;
  }

  private renderFormDialog() {
    if (!this.formMode) return nothing;
    const isEdit = this.formMode === 'edit';
    const existing = this.editingAccount;

    return html`
      <sl-dialog
        label=${isEdit ? 'Edit Atlassian Service Account' : 'Add Atlassian Service Account'}
        data-dialog="asa-form"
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
            ? html`<div class="status-message error" data-asa-form-error>${this.formError}</div>`
            : nothing}

          <div class="form-field">
            <sl-input
              label="Name"
              help-text="Unique pool name for this Atlassian service account (e.g. eng-agents)."
              data-field="name"
              .value=${this.formName}
              placeholder="eng-agents"
              ?disabled=${this.formSubmitting}
              @sl-input=${(e: Event) => {
                this.formName = (e.target as HTMLInputElement).value;
              }}
            ></sl-input>
            ${this.renderFieldError('name')}
          </div>

          <div class="form-field">
            <sl-input
              label="OAuth Client ID"
              help-text="Client ID from Atlassian Administration for this Atlassian service account."
              data-field="client_id"
              .value=${this.formClientId}
              placeholder="oauth-client-id"
              ?disabled=${this.formSubmitting}
              @sl-input=${(e: Event) => {
                this.formClientId = (e.target as HTMLInputElement).value;
              }}
            ></sl-input>
            ${this.renderFieldError('client_id')}
          </div>

          <div class="form-field">
            <sl-input
              label="OAuth Client Secret"
              type="password"
              password-toggle
              autocomplete="new-password"
              help-text=${isEdit
                ? 'Write-only. Leave blank to keep the existing client secret.'
                : 'Write-only. Stored encrypted on the hub and never displayed again.'}
              data-field="client_secret"
              .value=${this.formClientSecret}
              placeholder=${isEdit ? 'Leave blank to keep existing secret' : 'Enter client secret'}
              ?disabled=${this.formSubmitting}
              @sl-input=${(e: Event) => {
                this.formClientSecret = (e.target as HTMLInputElement).value;
              }}
            ></sl-input>
            ${isEdit
              ? html`
                  <div class="secret-header">
                    <span class="hint">Stored client secret:</span>
                    <sl-badge variant="success" data-secret-state="client_secret">Set</sl-badge>
                  </div>
                `
              : nothing}
            ${this.renderFieldError('client_secret')}
          </div>

          <div class="form-field">
            <sl-input
              label="MCP API Key (optional, read-write)"
              type="password"
              password-toggle
              autocomplete="new-password"
              help-text=${isEdit
                ? 'Write-only. Enter a new API key to replace, or leave blank to keep unchanged.'
                : 'Optional Rovo MCP API key used by read-write Jira-linked projects.'}
              data-field="mcp_api_key"
              .value=${this.formMcpApiKey}
              placeholder=${isEdit
                ? existing?.mcp_key_present
                  ? 'Leave blank to keep existing key'
                  : 'Enter MCP API key'
                : 'Optional read-write MCP API key'}
              ?disabled=${this.formSubmitting || this.formClearMcpApiKey}
              @sl-input=${(e: Event) => {
                this.formMcpApiKey = (e.target as HTMLInputElement).value;
              }}
            ></sl-input>
            ${isEdit
              ? html`
                  <div class="secret-header">
                    <span class="hint">Stored MCP API key:</span>
                    ${existing?.mcp_key_present
                      ? html`<sl-badge variant="success" data-secret-state="mcp_api_key"
                          >Set</sl-badge
                        >`
                      : html`<sl-badge variant="neutral" data-secret-state="mcp_api_key"
                          >Not set</sl-badge
                        >`}
                  </div>
                `
              : nothing}
            ${isEdit && existing?.mcp_key_present
              ? html`
                  <sl-checkbox
                    data-field="clear_mcp_api_key"
                    .checked=${this.formClearMcpApiKey}
                    ?disabled=${this.formSubmitting}
                    @sl-change=${(e: Event) => {
                      this.formClearMcpApiKey = (e.target as HTMLInputElement).checked;
                      if (this.formClearMcpApiKey) {
                        this.formMcpApiKey = '';
                      }
                    }}
                  >
                    Clear stored MCP API key
                  </sl-checkbox>
                `
              : nothing}
            ${this.renderFieldError('mcp_api_key')}
          </div>

          <div class="form-field">
            <sl-input
              label="Read-only MCP API Key (optional)"
              type="password"
              password-toggle
              autocomplete="new-password"
              help-text=${isEdit
                ? 'Write-only. Enter a new read-only API key to replace, or leave blank to keep unchanged.'
                : 'Optional read-only Rovo MCP API key used by read-only Jira-linked projects.'}
              data-field="mcp_read_api_key"
              .value=${this.formMcpReadApiKey}
              placeholder=${isEdit
                ? existing?.mcp_read_key_present
                  ? 'Leave blank to keep existing key'
                  : 'Enter read-only MCP API key'
                : 'Optional read-only MCP API key'}
              ?disabled=${this.formSubmitting || this.formClearMcpReadApiKey}
              @sl-input=${(e: Event) => {
                this.formMcpReadApiKey = (e.target as HTMLInputElement).value;
              }}
            ></sl-input>
            ${isEdit
              ? html`
                  <div class="secret-header">
                    <span class="hint">Stored read-only MCP API key:</span>
                    ${existing?.mcp_read_key_present
                      ? html`<sl-badge variant="success" data-secret-state="mcp_read_api_key"
                          >Set</sl-badge
                        >`
                      : html`<sl-badge variant="neutral" data-secret-state="mcp_read_api_key"
                          >Not set</sl-badge
                        >`}
                  </div>
                `
              : nothing}
            ${isEdit && existing?.mcp_read_key_present
              ? html`
                  <sl-checkbox
                    data-field="clear_mcp_read_api_key"
                    .checked=${this.formClearMcpReadApiKey}
                    ?disabled=${this.formSubmitting}
                    @sl-change=${(e: Event) => {
                      this.formClearMcpReadApiKey = (e.target as HTMLInputElement).checked;
                      if (this.formClearMcpReadApiKey) {
                        this.formMcpReadApiKey = '';
                      }
                    }}
                  >
                    Clear stored read-only MCP API key
                  </sl-checkbox>
                `
              : nothing}
            ${this.renderFieldError('mcp_read_api_key')}
          </div>
        </form>

        <sl-button
          slot="footer"
          variant="default"
          data-action="cancel-asa-form"
          ?disabled=${this.formSubmitting}
          @click=${() => this.closeFormDialog()}
        >
          Cancel
        </sl-button>
        <sl-button
          slot="footer"
          variant="primary"
          data-action="submit-asa-form"
          ?loading=${this.formSubmitting}
          @click=${(e: Event) => void this.handleFormSubmit(e)}
        >
          ${isEdit ? 'Save Changes' : 'Add Atlassian Service Account'}
        </sl-button>
      </sl-dialog>
    `;
  }

  private renderRemoveDialog() {
    const account = this.removingAccount;
    if (!account) return nothing;

    return html`
      <sl-dialog
        label="Remove Atlassian Service Account"
        data-dialog="asa-remove"
        ?open=${this.removingAccount !== null}
        @sl-request-close=${(e: Event) => {
          if (e.target !== e.currentTarget) return;
          if (this.removeSubmitting) {
            e.preventDefault();
            return;
          }
          this.closeRemoveDialog();
        }}
      >
        ${this.removeError
          ? html`<div class="status-message error" data-asa-remove-error>${this.removeError}</div>`
          : nothing}
        <p class="confirm-text">
          Remove Atlassian service account <strong>${account.name}</strong>
          (${account.display_name || account.account_id})? Its stored credentials and MCP API keys
          will be permanently deleted from the hub.
        </p>

        ${this.removeForceRequired
          ? html`
              <div class="assigned-warning" data-asa-remove-assigned>
                <strong>Assigned Scion projects will be unlinked:</strong>
                ${this.removeAssignedProjects.length > 0
                  ? html`
                      <ul class="assigned-projects-list">
                        ${this.removeAssignedProjects.map((proj) => html`<li>${proj}</li>`)}
                      </ul>
                    `
                  : html`<span> ${account.assigned_project_count} assigned project(s).</span>`}
              </div>
            `
          : nothing}

        <sl-button
          slot="footer"
          variant="default"
          data-action="cancel-asa-remove"
          ?disabled=${this.removeSubmitting}
          @click=${() => this.closeRemoveDialog()}
        >
          Cancel
        </sl-button>
        <sl-button
          slot="footer"
          variant="danger"
          data-action="confirm-asa-remove"
          ?loading=${this.removeSubmitting}
          @click=${() => void this.handleConfirmRemove()}
        >
          ${this.removeForceRequired ? 'Force Remove' : 'Remove'}
        </sl-button>
      </sl-dialog>
    `;
  }

  override render() {
    return html`
      ${this.renderFormDialog()} ${this.renderRemoveDialog()}
      ${this.error
        ? html`<div class="status-message error" data-jira-asa-error>${this.error}</div>`
        : nothing}
      ${this.notice
        ? html`<div class="status-message ${this.notice.variant}" data-jira-asa-notice>
            ${this.notice.message}
          </div>`
        : nothing}

      <div class="section">
        <div class="section-header">
          <div class="section-header-left">
            <h3 class="section-title">Atlassian Service Accounts</h3>
            ${this.loaded
              ? html`<sl-badge variant="neutral" data-jira-asa-count
                  >${this.accounts.length}</sl-badge
                >`
              : nothing}
          </div>
          <div class="header-actions">
            <sl-button
              size="small"
              variant="default"
              data-action="refresh-asa-list"
              ?disabled=${this.loading}
              @click=${() => void this.loadAccounts()}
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
                    data-action="open-add-asa"
                    @click=${() => this.openAddDialog()}
                  >
                    <sl-icon slot="prefix" name="plus-lg"></sl-icon>
                    Add Atlassian Service Account
                  </sl-button>
                `}
          </div>
        </div>

        <p class="section-description">
          Manage the hub pool of Atlassian service accounts used to mint Jira REST tokens and
          configure Rovo MCP access for Jira-linked Scion projects.
        </p>

        ${this.isReadOnly
          ? html`
              <div class="readonly-notice" data-jira-asa-readonly>
                <sl-icon name="lock"></sl-icon>
                <span>
                  Read-only: requires <code>hub.jira.update</code> permission to manage Atlassian
                  service accounts.
                </span>
              </div>
            `
          : nothing}
        ${this.loading && !this.loaded
          ? html`<div class="loading-state"><sl-spinner></sl-spinner></div>`
          : this.accounts.length === 0
            ? html`
                <div class="empty-state" data-jira-asa-empty>
                  No Atlassian service accounts registered in the pool yet.
                </div>
              `
            : html`
                <div class="table-wrap">
                  <table data-jira-asa-table>
                    <thead>
                      <tr>
                        <th>Name</th>
                        <th>Atlassian Account</th>
                        <th>Granted Scopes</th>
                        <th>MCP Keys</th>
                        <th>Status</th>
                        <th>Assigned Projects</th>
                        ${this.isReadOnly ? nothing : html`<th>Actions</th>`}
                      </tr>
                    </thead>
                    <tbody>
                      ${this.accounts.map(
                        (account) => html`
                          <tr data-asa-row=${account.id}>
                            <td>
                              <div class="cell-primary" data-asa-name>${account.name}</div>
                              <div class="cell-sub mono">${account.client_id}</div>
                            </td>
                            <td>
                              <div class="cell-primary" data-asa-display-name>
                                ${account.display_name || '—'}
                              </div>
                              <div class="cell-sub mono" data-asa-account-id>
                                ${account.account_id}
                              </div>
                            </td>
                            <td>
                              ${account.granted_scopes.length > 0
                                ? html`
                                    <div class="scope-list" data-asa-scopes>
                                      ${account.granted_scopes.map(
                                        (scope) => html`<span class="scope-chip">${scope}</span>`
                                      )}
                                    </div>
                                  `
                                : html`<span class="hint" data-asa-scopes>—</span>`}
                            </td>
                            <td>${this.renderMcpKeysCell(account)}</td>
                            <td>${this.renderStatusCell(account)}</td>
                            <td>
                              <div class="cell-primary" data-asa-assigned-count>
                                ${account.assigned_project_count}
                              </div>
                              ${Array.isArray(account.assigned_projects) &&
                              account.assigned_projects.length > 0
                                ? html`
                                    <div class="cell-sub" data-asa-assigned-projects>
                                      ${account.assigned_projects.join(', ')}
                                    </div>
                                  `
                                : nothing}
                            </td>
                            ${this.isReadOnly
                              ? nothing
                              : html`
                                  <td>
                                    <div class="row-actions">
                                      <sl-button
                                        size="small"
                                        variant="default"
                                        data-action="verify-asa"
                                        data-asa-id=${account.id}
                                        ?loading=${this.verifyingId === account.id}
                                        ?disabled=${this.verifyingId !== null}
                                        @click=${() => void this.handleVerify(account)}
                                      >
                                        <sl-icon slot="prefix" name="arrow-clockwise"></sl-icon>
                                        Verify
                                      </sl-button>
                                      <sl-button
                                        size="small"
                                        variant="default"
                                        data-action="edit-asa"
                                        data-asa-id=${account.id}
                                        @click=${() => this.openEditDialog(account)}
                                      >
                                        <sl-icon slot="prefix" name="pencil"></sl-icon>
                                        Edit
                                      </sl-button>
                                      <sl-button
                                        size="small"
                                        variant="danger"
                                        outline
                                        data-action="remove-asa"
                                        data-asa-id=${account.id}
                                        @click=${() => this.openRemoveDialog(account)}
                                      >
                                        <sl-icon slot="prefix" name="trash"></sl-icon>
                                        Remove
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
    'scion-admin-jira-service-accounts': ScionAdminJiraServiceAccounts;
  }
}
