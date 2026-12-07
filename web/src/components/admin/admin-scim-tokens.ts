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
import type { PageData } from '../../shared/types.js';
import { DisplayZoneController } from '../../utils/display-zone-controller.js';
import { formatInstantWithZone, formatRelative } from '../../utils/time.js';
import { DialogKeyboardController, keyboardSafeDialogStyles } from '../shared/dialog-keyboard.js';
import type {
  SCIMToken,
  SCIMTokenCreateRequest,
  SCIMTokenCreateResponse,
  SCIMTokenListResponse,
} from './admin-scim-types.js';

interface ValidationErrorBody {
  error?: {
    code?: string;
    message?: string;
    details?: {
      field?: string;
    };
  };
}

type TokenStatus = 'active' | 'expired' | 'revoked';

@customElement('scion-admin-scim-tokens')
export class ScionAdminSCIMTokens extends LitElement {
  readonly _dialogKeyboard = new DialogKeyboardController(this);
  readonly _zone = new DisplayZoneController(this);

  @property({ type: Object }) adminStatus: AdminStatus | null = null;
  @property({ type: Object }) pageData?: PageData;
  @property({ type: Number }) tokenMaxExpiryDays = 365;

  @state() private loading = true;
  @state() private loadingMore = false;
  @state() private tokens: SCIMToken[] = [];
  @state() private totalCount = 0;
  @state() private nextCursor: string | null = null;
  @state() private includeRevoked = false;
  @state() private error: string | null = null;
  @state() private readOnly = false;
  @state() private loadedAdminStatus: AdminStatus | null = null;

  // One-time created token secret state — cleared on dismiss & disconnectedCallback()
  @state() private createdToken: SCIMTokenCreateResponse | null = null;
  @state() private copiedSecret = false;

  // Create dialog state
  @state() private createDialogOpen = false;
  @state() private createName = '';
  @state() private createExpiresInDays = '';
  @state() private creating = false;
  @state() private createError: string | null = null;
  @state() private createFieldErrors: Record<string, string> = {};

  // Confirm dialogs state
  @state() private revokeTarget: SCIMToken | null = null;
  @state() private revoking = false;
  @state() private deleteTarget: SCIMToken | null = null;
  @state() private deleting = false;

  private adminStatusUserId: string | null = null;
  private copyTimer: ReturnType<typeof setTimeout> | null = null;
  private loadSeq = 0;

  static override styles = [
    keyboardSafeDialogStyles,
    css`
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

      .section-header-right {
        display: flex;
        align-items: center;
        gap: 0.75rem;
        flex-wrap: wrap;
      }

      .section-title {
        font-size: 1rem;
        font-weight: 600;
        color: var(--scion-text, #1e293b);
        margin: 0;
      }

      .token-count {
        font-size: 0.8125rem;
        color: var(--scion-text-muted, #64748b);
      }

      .status-message {
        font-size: 0.875rem;
        padding: 0.75rem 1rem;
        border-radius: var(--scion-radius, 0.5rem);
        margin-bottom: 1rem;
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

      .secret-reveal {
        background: var(--scion-warning-bg, #fefce8);
        border: 1px solid var(--scion-warning-border, #fde047);
        border-radius: var(--scion-radius, 0.5rem);
        padding: 1rem 1.25rem;
        margin-bottom: 1rem;
        display: flex;
        flex-direction: column;
        gap: 0.75rem;
      }

      .secret-reveal-header {
        display: flex;
        align-items: center;
        justify-content: space-between;
        gap: 0.5rem;
        color: var(--scion-warning-text, #854d0e);
        font-weight: 600;
        font-size: 0.875rem;
      }

      .secret-reveal-title {
        display: inline-flex;
        align-items: center;
        gap: 0.5rem;
      }

      .secret-reveal-note {
        font-size: 0.8125rem;
        color: var(--scion-warning-text, #854d0e);
        margin: 0;
      }

      .copy-row {
        display: flex;
        align-items: center;
        gap: 0.5rem;
        flex-wrap: wrap;
      }

      .code-box {
        flex: 1;
        min-width: 14rem;
        font-family: var(--scion-font-mono, monospace);
        font-size: 0.8125rem;
        padding: 0.5rem 0.75rem;
        background: var(--scion-surface, #ffffff);
        border: 1px solid var(--scion-border, #e2e8f0);
        border-radius: var(--scion-radius, 0.5rem);
        color: var(--scion-text, #1e293b);
        word-break: break-all;
        user-select: all;
      }

      .table-wrapper {
        overflow-x: auto;
        border: 1px solid var(--scion-border, #e2e8f0);
        border-radius: var(--scion-radius, 0.5rem);
      }

      table {
        width: 100%;
        border-collapse: collapse;
      }

      th {
        text-align: left;
        padding: 0.625rem 0.875rem;
        font-size: 0.75rem;
        font-weight: 600;
        text-transform: uppercase;
        letter-spacing: 0.04em;
        color: var(--scion-text-secondary, #475569);
        background: var(--scion-bg-subtle, #f8fafc);
        border-bottom: 1px solid var(--scion-border, #e2e8f0);
      }

      td {
        padding: 0.625rem 0.875rem;
        font-size: 0.8125rem;
        color: var(--scion-text, #1e293b);
        border-bottom: 1px solid var(--scion-border, #e2e8f0);
        vertical-align: middle;
      }

      tr:last-child td {
        border-bottom: none;
      }

      .token-name {
        font-weight: 500;
        color: var(--scion-text, #1e293b);
      }

      .token-meta {
        font-size: 0.75rem;
        color: var(--scion-text-muted, #64748b);
      }

      .prefix-code {
        font-family: var(--scion-font-mono, monospace);
        font-size: 0.75rem;
        padding: 0.125rem 0.375rem;
        border-radius: var(--scion-radius-sm, 0.25rem);
        background: var(--scion-bg-subtle, #f1f5f9);
        color: var(--scion-text-secondary, #475569);
      }

      .actions-cell {
        text-align: right;
        white-space: nowrap;
      }

      .row-actions {
        display: inline-flex;
        align-items: center;
        gap: 0.375rem;
      }

      .loading-container {
        display: flex;
        justify-content: center;
        align-items: center;
        padding: 2rem;
      }

      .empty-state {
        text-align: center;
        padding: 2rem 1rem;
        color: var(--scion-text-muted, #64748b);
        font-size: 0.875rem;
        border: 1px dashed var(--scion-border, #e2e8f0);
        border-radius: var(--scion-radius, 0.5rem);
      }

      .load-more-row {
        display: flex;
        justify-content: center;
        margin-top: 1rem;
      }

      .dialog-form {
        display: flex;
        flex-direction: column;
        gap: 1rem;
      }

      .field-error {
        font-size: 0.75rem;
        color: var(--scion-error-text, #991b1b);
        margin-top: 0.25rem;
        display: block;
      }

      .confirm-text {
        font-size: 0.875rem;
        color: var(--scion-text, #1e293b);
        line-height: 1.5;
      }

      @media (max-width: 768px) {
        .hide-mobile {
          display: none;
        }
      }
    `,
  ];

  override connectedCallback(): void {
    super.connectedCallback();
    void this.loadAdminStatusForUser();
    void this.loadTokens();
  }

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    // Drop any one-time bearer token immediately when navigated away or unmounted.
    this.createdToken = null;
    this.copiedSecret = false;
    this.createDialogOpen = false;
    this.revokeTarget = null;
    this.deleteTarget = null;
    if (this.copyTimer !== null) {
      clearTimeout(this.copyTimer);
      this.copyTimer = null;
    }
  }

  override updated(changed: Map<string, unknown>): void {
    super.updated(changed);
    if (changed.has('adminStatus') || changed.has('pageData')) {
      void this.loadAdminStatusForUser();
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
    return status !== null && !hasAnyPermission(status, ['hub.scim.update']);
  }

  private getTokenStatus(token: SCIMToken): TokenStatus {
    if (token.revoked) return 'revoked';
    if (token.expires_at) {
      const exp = new Date(token.expires_at).getTime();
      if (!Number.isNaN(exp) && exp <= Date.now()) {
        return 'expired';
      }
    }
    return 'active';
  }

  async loadTokens(): Promise<void> {
    const seq = ++this.loadSeq;
    this.loading = true;
    this.loadingMore = false;
    this.nextCursor = null;
    try {
      const params = new URLSearchParams({
        include_revoked: String(this.includeRevoked),
        limit: '100',
      });
      const res = await apiFetch(`/api/v1/admin/scim/tokens?${params.toString()}`, {
        suppressAccessDeniedToast: true,
      });
      if (seq !== this.loadSeq) return;
      if (!res.ok) {
        this.error = await extractApiError(res, 'Failed to load SCIM bearer tokens');
        return;
      }
      this.error = null;
      const data = (await res.json()) as SCIMTokenListResponse;
      if (seq !== this.loadSeq) return;
      this.tokens = data.items ?? [];
      this.totalCount = data.totalCount ?? this.tokens.length;
      this.nextCursor = data.nextCursor || null;
    } catch {
      if (seq !== this.loadSeq) return;
      this.error = 'Failed to load SCIM bearer tokens';
    } finally {
      if (seq === this.loadSeq) {
        this.loading = false;
      }
    }
  }

  private async loadMoreTokens(): Promise<void> {
    if (!this.nextCursor || this.loading || this.loadingMore) return;
    const seq = this.loadSeq;
    const cursor = this.nextCursor;
    this.loadingMore = true;
    try {
      const params = new URLSearchParams({
        include_revoked: String(this.includeRevoked),
        limit: '100',
        cursor,
      });
      const res = await apiFetch(`/api/v1/admin/scim/tokens?${params.toString()}`, {
        suppressAccessDeniedToast: true,
      });
      if (seq !== this.loadSeq) return;
      if (!res.ok) {
        this.error = await extractApiError(res, 'Failed to load more SCIM bearer tokens');
        return;
      }
      this.error = null;
      const data = (await res.json()) as SCIMTokenListResponse;
      if (seq !== this.loadSeq) return;
      const seen = new Set(this.tokens.map((t) => t.id));
      const appended = (data.items ?? []).filter((t) => !seen.has(t.id));
      this.tokens = [...this.tokens, ...appended];
      this.totalCount = data.totalCount ?? this.tokens.length;
      this.nextCursor = data.nextCursor || null;
    } catch {
      if (seq !== this.loadSeq) return;
      this.error = 'Failed to load more SCIM bearer tokens';
    } finally {
      if (seq === this.loadSeq) {
        this.loadingMore = false;
      }
    }
  }

  private openCreateDialog(): void {
    if (this.isReadOnly) return;
    this.createName = '';
    this.createExpiresInDays = '';
    this.createError = null;
    this.createFieldErrors = {};
    this.createDialogOpen = true;
  }

  private closeCreateDialog(): void {
    this.createDialogOpen = false;
    this.createError = null;
    this.createFieldErrors = {};
  }

  private async handleCreateToken(e?: Event): Promise<void> {
    e?.preventDefault();
    if (this.isReadOnly || this.creating) return;

    this.createError = null;
    this.createFieldErrors = {};

    const trimmedName = this.createName.trim();
    if (!trimmedName) {
      this.createFieldErrors = { name: 'Name is required' };
      return;
    }

    const payload: SCIMTokenCreateRequest = { name: trimmedName };
    const trimmedDays = this.createExpiresInDays.trim();
    if (trimmedDays !== '') {
      const days = Number(trimmedDays);
      if (!Number.isInteger(days) || days < 1 || days > this.tokenMaxExpiryDays) {
        this.createFieldErrors = {
          expires_in_days: `Expires in days must be between 1 and ${this.tokenMaxExpiryDays}`,
        };
        return;
      }
      payload.expires_in_days = days;
    }

    this.creating = true;
    try {
      const res = await apiFetch('/api/v1/admin/scim/tokens', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(payload),
        suppressAccessDeniedToast: true,
      });
      if (!res.ok) {
        if (res.status === 403) {
          this.readOnly = true;
          this.closeCreateDialog();
          this.error = await extractApiError(
            res,
            'Insufficient permissions: requires hub.scim.update'
          );
          return;
        }
        let body: ValidationErrorBody | null;
        try {
          body = (await res.clone().json()) as ValidationErrorBody;
        } catch {
          body = null;
        }
        const field = body?.error?.details?.field;
        const message = body?.error?.message;
        if (field && message) {
          this.createFieldErrors = { [field]: message };
          this.createError = message;
          return;
        }
        this.createError = await extractApiError(res, 'Failed to create SCIM bearer token');
        return;
      }

      const created = (await res.json()) as SCIMTokenCreateResponse;
      this.createdToken = created;
      this.copiedSecret = false;
      this.closeCreateDialog();
      await this.loadTokens();
    } catch {
      this.createError = 'Failed to create SCIM bearer token';
    } finally {
      this.creating = false;
    }
  }

  private async copyCreatedToken(): Promise<void> {
    if (!this.createdToken?.token) return;
    try {
      await navigator.clipboard.writeText(this.createdToken.token);
      this.copiedSecret = true;
      if (this.copyTimer !== null) {
        clearTimeout(this.copyTimer);
      }
      this.copyTimer = setTimeout(() => {
        this.copiedSecret = false;
        this.copyTimer = null;
      }, 2000);
    } catch {
      // Clipboard may be unavailable in non-secure contexts
    }
  }

  private dismissCreatedToken(): void {
    this.createdToken = null;
    this.copiedSecret = false;
    if (this.copyTimer !== null) {
      clearTimeout(this.copyTimer);
      this.copyTimer = null;
    }
  }

  private async handleConfirmRevoke(): Promise<void> {
    const target = this.revokeTarget;
    if (!target || this.isReadOnly || this.revoking) return;
    this.revoking = true;
    this.error = null;
    try {
      const res = await apiFetch(
        `/api/v1/admin/scim/tokens/${encodeURIComponent(target.id)}/revoke`,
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
            'Insufficient permissions: requires hub.scim.update'
          );
        } else {
          this.error = await extractApiError(res, 'Failed to revoke SCIM bearer token');
        }
        this.revokeTarget = null;
        return;
      }
      this.revokeTarget = null;
      await this.loadTokens();
    } catch {
      this.error = 'Failed to revoke SCIM bearer token';
      this.revokeTarget = null;
    } finally {
      this.revoking = false;
    }
  }

  private async handleConfirmDelete(): Promise<void> {
    const target = this.deleteTarget;
    if (!target || this.isReadOnly || this.deleting) return;
    this.deleting = true;
    this.error = null;
    try {
      const res = await apiFetch(`/api/v1/admin/scim/tokens/${encodeURIComponent(target.id)}`, {
        method: 'DELETE',
        suppressAccessDeniedToast: true,
      });
      if (!res.ok) {
        if (res.status === 403) {
          this.readOnly = true;
          this.error = await extractApiError(
            res,
            'Insufficient permissions: requires hub.scim.update'
          );
        } else {
          this.error = await extractApiError(res, 'Failed to delete SCIM bearer token');
        }
        this.deleteTarget = null;
        return;
      }
      this.deleteTarget = null;
      await this.loadTokens();
    } catch {
      this.error = 'Failed to delete SCIM bearer token';
      this.deleteTarget = null;
    } finally {
      this.deleting = false;
    }
  }

  private renderStatusBadge(token: SCIMToken) {
    const status = this.getTokenStatus(token);
    if (status === 'revoked') {
      return html`<sl-badge variant="danger" data-token-status="revoked">Revoked</sl-badge>`;
    }
    if (status === 'expired') {
      return html`<sl-badge variant="warning" data-token-status="expired">Expired</sl-badge>`;
    }
    return html`<sl-badge variant="success" data-token-status="active">Active</sl-badge>`;
  }

  private renderCreateDialog() {
    if (!this.createDialogOpen) return nothing;
    return html`
      <sl-dialog
        label="Create SCIM Bearer Token"
        data-dialog="create-scim-token"
        ?open=${this.createDialogOpen}
        @sl-request-close=${(e: Event) => {
          if (e.target !== e.currentTarget) return;
          if (this.creating) {
            e.preventDefault();
            return;
          }
          this.closeCreateDialog();
        }}
      >
        <form class="dialog-form" @submit=${(e: Event) => void this.handleCreateToken(e)}>
          ${this.createError
            ? html`<div class="status-message error" data-scim-create-error>
                ${this.createError}
              </div>`
            : nothing}

          <div>
            <sl-input
              label="Token Name"
              placeholder="e.g., Okta Production"
              help-text="Descriptive label to identify which identity provider uses this token."
              data-field="token_name"
              .value=${this.createName}
              ?disabled=${this.creating}
              required
              @sl-input=${(e: Event) => {
                this.createName = (e.target as HTMLInputElement).value;
                if (this.createFieldErrors.name) {
                  const next = { ...this.createFieldErrors };
                  delete next.name;
                  this.createFieldErrors = next;
                }
              }}
            ></sl-input>
            ${this.createFieldErrors.name
              ? html`<span class="field-error" data-field-error="name"
                  >${this.createFieldErrors.name}</span
                >`
              : nothing}
          </div>

          <div>
            <sl-input
              type="number"
              label="Expires in Days (optional)"
              placeholder="Server default"
              help-text="Leave blank to use the server default. Must be between 1 and ${this
                .tokenMaxExpiryDays} days."
              data-field="expires_in_days"
              min="1"
              max=${String(this.tokenMaxExpiryDays)}
              .value=${this.createExpiresInDays}
              ?disabled=${this.creating}
              @sl-input=${(e: Event) => {
                this.createExpiresInDays = (e.target as HTMLInputElement).value;
                if (this.createFieldErrors.expires_in_days) {
                  const next = { ...this.createFieldErrors };
                  delete next.expires_in_days;
                  this.createFieldErrors = next;
                }
              }}
            ></sl-input>
            ${this.createFieldErrors.expires_in_days
              ? html`<span class="field-error" data-field-error="expires_in_days"
                  >${this.createFieldErrors.expires_in_days}</span
                >`
              : nothing}
          </div>
        </form>

        <sl-button
          slot="footer"
          variant="default"
          data-action="cancel-create-token"
          ?disabled=${this.creating}
          @click=${() => this.closeCreateDialog()}
        >
          Cancel
        </sl-button>
        <sl-button
          slot="footer"
          variant="primary"
          data-action="submit-create-token"
          ?loading=${this.creating}
          @click=${() => void this.handleCreateToken()}
        >
          Create Token
        </sl-button>
      </sl-dialog>
    `;
  }

  private renderRevokeConfirmDialog() {
    const target = this.revokeTarget;
    if (!target) return nothing;
    return html`
      <sl-dialog
        label="Revoke SCIM Bearer Token"
        data-dialog="confirm-revoke-token"
        open
        @sl-request-close=${(e: Event) => {
          if (e.target !== e.currentTarget) return;
          if (this.revoking) {
            e.preventDefault();
            return;
          }
          this.revokeTarget = null;
        }}
      >
        <div class="confirm-text">
          Revoke token <strong>${target.name}</strong> (<code>${target.prefix}…</code>)? Any
          identity provider authenticating with this bearer token will immediately receive
          <code>401 Unauthorized</code>.
        </div>
        <sl-button
          slot="footer"
          variant="default"
          data-action="cancel-revoke-token"
          ?disabled=${this.revoking}
          @click=${() => {
            this.revokeTarget = null;
          }}
        >
          Cancel
        </sl-button>
        <sl-button
          slot="footer"
          variant="warning"
          data-action="confirm-revoke-token"
          ?loading=${this.revoking}
          @click=${() => void this.handleConfirmRevoke()}
        >
          Revoke Token
        </sl-button>
      </sl-dialog>
    `;
  }

  private renderDeleteConfirmDialog() {
    const target = this.deleteTarget;
    if (!target) return nothing;
    return html`
      <sl-dialog
        label="Delete SCIM Bearer Token"
        data-dialog="confirm-delete-token"
        open
        @sl-request-close=${(e: Event) => {
          if (e.target !== e.currentTarget) return;
          if (this.deleting) {
            e.preventDefault();
            return;
          }
          this.deleteTarget = null;
        }}
      >
        <div class="confirm-text">
          Permanently delete token <strong>${target.name}</strong> (<code>${target.prefix}…</code>)?
          This cannot be undone and immediately invalidates the token if it is still active.
        </div>
        <sl-button
          slot="footer"
          variant="default"
          data-action="cancel-delete-token"
          ?disabled=${this.deleting}
          @click=${() => {
            this.deleteTarget = null;
          }}
        >
          Cancel
        </sl-button>
        <sl-button
          slot="footer"
          variant="danger"
          data-action="confirm-delete-token"
          ?loading=${this.deleting}
          @click=${() => void this.handleConfirmDelete()}
        >
          Delete Token
        </sl-button>
      </sl-dialog>
    `;
  }

  override render() {
    return html`
      ${this.renderCreateDialog()} ${this.renderRevokeConfirmDialog()}
      ${this.renderDeleteConfirmDialog()}
      ${this.error
        ? html`<div class="status-message error" data-scim-tokens-error>${this.error}</div>`
        : nothing}

      <div class="section">
        <div class="section-header">
          <div class="section-header-left">
            <h3 class="section-title">SCIM Bearer Tokens</h3>
            ${!this.loading ? html`<span class="token-count">(${this.totalCount})</span>` : nothing}
          </div>
          <div class="section-header-right">
            <sl-switch
              size="small"
              data-action="toggle-include-revoked"
              .checked=${this.includeRevoked}
              @sl-change=${(e: Event) => {
                this.includeRevoked = (e.target as HTMLInputElement).checked;
                void this.loadTokens();
              }}
            >
              Show revoked tokens
            </sl-switch>
            ${this.isReadOnly
              ? nothing
              : html`
                  <sl-button
                    size="small"
                    variant="primary"
                    data-action="open-create-token"
                    @click=${() => this.openCreateDialog()}
                  >
                    <sl-icon slot="prefix" name="plus-lg"></sl-icon>
                    Create Token
                  </sl-button>
                `}
          </div>
        </div>

        ${this.isReadOnly
          ? html`
              <div class="readonly-notice" data-scim-tokens-readonly>
                <sl-icon name="lock"></sl-icon>
                <span>
                  Read-only: requires <code>hub.scim.update</code> permission to create, revoke, or
                  delete SCIM bearer tokens.
                </span>
              </div>
            `
          : nothing}
        ${this.createdToken !== null
          ? html`
              <div class="secret-reveal" data-scim-created-token>
                <div class="secret-reveal-header">
                  <span class="secret-reveal-title">
                    <sl-icon name="exclamation-triangle"></sl-icon>
                    New SCIM bearer token: ${this.createdToken.name} (shown once)
                  </span>
                  <sl-button
                    size="small"
                    variant="default"
                    data-action="dismiss-created-token"
                    @click=${() => this.dismissCreatedToken()}
                  >
                    Dismiss
                  </sl-button>
                </div>
                <p class="secret-reveal-note">
                  Copy this bearer token now and paste it into your identity provider's SCIM
                  provisioning settings. Once dismissed or after navigating away, the secret cannot
                  be retrieved again.
                </p>
                <div class="copy-row">
                  <div class="code-box" data-scim-created-token-value>
                    ${this.createdToken.token}
                  </div>
                  <sl-button
                    size="small"
                    variant="primary"
                    data-action="copy-created-token"
                    @click=${() => void this.copyCreatedToken()}
                  >
                    <sl-icon
                      slot="prefix"
                      name=${this.copiedSecret ? 'clipboard-check' : 'clipboard'}
                    ></sl-icon>
                    ${this.copiedSecret ? 'Copied' : 'Copy token'}
                  </sl-button>
                </div>
              </div>
            `
          : nothing}
        ${this.loading
          ? html`<div class="loading-container"><sl-spinner></sl-spinner></div>`
          : this.tokens.length === 0
            ? html`
                <div class="empty-state" data-scim-tokens-empty>
                  ${this.includeRevoked
                    ? 'No SCIM bearer tokens found.'
                    : 'No active SCIM bearer tokens. Create a token to authenticate your identity provider.'}
                </div>
              `
            : html`
                <div class="table-wrapper">
                  <table data-scim-tokens-table>
                    <thead>
                      <tr>
                        <th>Name</th>
                        <th>Prefix</th>
                        <th>Status</th>
                        <th class="hide-mobile">Created</th>
                        <th class="hide-mobile">Expires</th>
                        <th class="hide-mobile">Last Used</th>
                        ${this.isReadOnly ? nothing : html`<th class="actions-cell">Actions</th>`}
                      </tr>
                    </thead>
                    <tbody>
                      ${this.tokens.map((token) => this.renderTokenRow(token))}
                    </tbody>
                  </table>
                </div>
                ${this.nextCursor
                  ? html`
                      <div class="load-more-row">
                        <sl-button
                          size="small"
                          variant="default"
                          data-action="load-more-tokens"
                          ?loading=${this.loadingMore}
                          ?disabled=${this.loadingMore}
                          @click=${() => void this.loadMoreTokens()}
                        >
                          Load more
                        </sl-button>
                      </div>
                    `
                  : nothing}
              `}
      </div>
    `;
  }

  private renderTokenRow(token: SCIMToken) {
    const createdFormatted = formatInstantWithZone(token.created) || token.created;
    const expiresFormatted = token.expires_at
      ? formatInstantWithZone(token.expires_at) || token.expires_at
      : 'Never';
    const lastUsedText = token.last_used ? formatRelative(token.last_used) : 'Never';
    const lastUsedTitle = token.last_used ? formatInstantWithZone(token.last_used) : '';

    return html`
      <tr data-scim-token-row=${token.id}>
        <td>
          <div class="token-name">${token.name}</div>
          ${token.created_by
            ? html`<div class="token-meta">Created by ${token.created_by}</div>`
            : nothing}
        </td>
        <td>
          <code class="prefix-code">${token.prefix}…</code>
        </td>
        <td>${this.renderStatusBadge(token)}</td>
        <td class="hide-mobile">
          <span class="token-meta">${createdFormatted}</span>
        </td>
        <td class="hide-mobile">
          <span class="token-meta">${expiresFormatted}</span>
        </td>
        <td class="hide-mobile">
          <span class="token-meta" title=${lastUsedTitle}>${lastUsedText}</span>
        </td>
        ${this.isReadOnly
          ? nothing
          : html`
              <td class="actions-cell">
                <div class="row-actions">
                  ${!token.revoked
                    ? html`
                        <sl-button
                          size="small"
                          variant="default"
                          data-action="revoke-token"
                          data-token-id=${token.id}
                          @click=${() => {
                            this.revokeTarget = token;
                          }}
                        >
                          Revoke
                        </sl-button>
                      `
                    : nothing}
                  <sl-button
                    size="small"
                    variant="danger"
                    outline
                    data-action="delete-token"
                    data-token-id=${token.id}
                    @click=${() => {
                      this.deleteTarget = token;
                    }}
                  >
                    Delete
                  </sl-button>
                </div>
              </td>
            `}
      </tr>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-admin-scim-tokens': ScionAdminSCIMTokens;
  }
}
