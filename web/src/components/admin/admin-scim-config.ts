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
import type { SCIMConfig, SCIMConfigUpdateRequest, SCIMDeleteMode } from './admin-scim-types.js';

interface ValidationErrorBody {
  error?: {
    code?: string;
    message?: string;
    details?: {
      field?: string;
    };
  };
}

@customElement('scion-admin-scim-config')
export class ScionAdminSCIMConfig extends LitElement {
  @property({ type: Object }) adminStatus: AdminStatus | null = null;
  @property({ type: Object }) pageData?: PageData;

  @state() private loaded = false;
  @state() private enabled = false;
  @state() private deleteMode: SCIMDeleteMode = 'deactivate';
  @state() private maxTokensInput = '10';
  @state() private tokenMaxExpiryDaysInput = '365';
  @state() private rateLimitPerMinuteInput = '120';
  @state() private saving = false;
  @state() private error: string | null = null;
  @state() private conflictError: string | null = null;
  @state() private fileBackedNotice: string | null = null;
  @state() private fieldErrors: Record<string, string> = {};
  @state() private success: string | null = null;
  @state() private readOnly = false;
  @state() private copiedBaseUrl = false;
  @state() private loadedAdminStatus: AdminStatus | null = null;

  private originalConfig: SCIMConfig | null = null;
  private adminStatusUserId: string | null = null;
  private copyTimer: ReturnType<typeof setTimeout> | null = null;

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

    .form-grid {
      display: grid;
      grid-template-columns: 1fr 1fr;
      gap: 1rem;
    }

    @media (max-width: 768px) {
      .form-grid {
        grid-template-columns: 1fr;
      }
    }

    .form-field {
      display: flex;
      flex-direction: column;
      gap: 0.375rem;
    }

    .form-field.full-width {
      grid-column: 1 / -1;
    }

    .field-label {
      font-size: 0.8125rem;
      font-weight: 500;
      color: var(--scion-text, #1e293b);
    }

    .hint {
      font-size: 0.75rem;
      color: var(--scion-text-muted, #64748b);
    }

    .field-error {
      font-size: 0.75rem;
      color: var(--scion-error-text, #991b1b);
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
      background: var(--scion-bg-subtle, #f8fafc);
      border: 1px solid var(--scion-border, #e2e8f0);
      border-radius: var(--scion-radius, 0.5rem);
      color: var(--scion-text, #1e293b);
      word-break: break-all;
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

    .status-message.error {
      background: var(--scion-error-bg, #fef2f2);
      color: var(--scion-error-text, #991b1b);
      border: 1px solid var(--scion-error-border, #fca5a5);
    }

    .status-message.warning {
      background: var(--scion-warning-bg, #fefce8);
      color: var(--scion-warning-text, #854d0e);
      border: 1px solid var(--scion-warning-border, #fde047);
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 0.75rem;
      flex-wrap: wrap;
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

    .actions {
      display: flex;
      align-items: center;
      gap: 1rem;
      padding-top: 1rem;
      border-top: 1px solid var(--scion-border, #e2e8f0);
      margin-top: 1rem;
    }
  `;

  override connectedCallback(): void {
    super.connectedCallback();
    void this.loadAdminStatusForUser();
    void this.loadConfig();
  }

  override disconnectedCallback(): void {
    super.disconnectedCallback();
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

  private get scimBaseUrl(): string {
    const origin =
      typeof window !== 'undefined' && window.location?.origin && window.location.origin !== 'null'
        ? window.location.origin.replace(/\/$/, '')
        : '';
    return `${origin}/scim/v2`;
  }

  private applyConfig(data: SCIMConfig): void {
    this.originalConfig = { ...data };
    this.enabled = Boolean(data.enabled);
    this.deleteMode = data.delete_mode === 'safe_delete' ? 'safe_delete' : 'deactivate';
    this.maxTokensInput = String(data.max_tokens);
    this.tokenMaxExpiryDaysInput = String(data.token_max_expiry_days);
    this.rateLimitPerMinuteInput = String(data.rate_limit_per_minute);
    this.loaded = true;
  }

  async loadConfig(): Promise<void> {
    this.conflictError = null;
    try {
      const res = await apiFetch('/api/v1/admin/scim/config', {
        suppressAccessDeniedToast: true,
      });
      if (res.ok) {
        this.error = null;
        const data = (await res.json()) as SCIMConfig;
        this.applyConfig(data);
        this.dispatchConfigChanged(data);
      } else {
        this.loaded = false;
        this.error = await extractApiError(res, 'Failed to load SCIM configuration');
      }
    } catch {
      this.loaded = false;
      this.error = 'Failed to load SCIM configuration';
    }
  }

  private dispatchConfigChanged(config: SCIMConfig): void {
    this.dispatchEvent(
      new CustomEvent('scim-config-changed', {
        detail: { config },
        bubbles: true,
        composed: true,
      })
    );
  }

  private async copyBaseUrl(): Promise<void> {
    try {
      await navigator.clipboard.writeText(this.scimBaseUrl);
      this.copiedBaseUrl = true;
      if (this.copyTimer !== null) {
        clearTimeout(this.copyTimer);
      }
      this.copyTimer = setTimeout(() => {
        this.copiedBaseUrl = false;
        this.copyTimer = null;
      }, 2000);
    } catch {
      // Clipboard may be unavailable in non-secure contexts
    }
  }

  private parseIntegerInput(
    raw: string,
    field: string,
    label: string,
    min: number,
    max: number,
    errors: Record<string, string>
  ): number | null {
    const trimmed = raw.trim();
    if (!trimmed) {
      errors[field] = `${label} is required`;
      return null;
    }
    const parsed = Number(trimmed);
    if (!Number.isInteger(parsed)) {
      errors[field] = `${label} must be a whole number`;
      return null;
    }
    if (parsed < min || parsed > max) {
      errors[field] = `${label} must be between ${min} and ${max}`;
      return null;
    }
    return parsed;
  }

  private buildPartialPayload(): {
    payload: SCIMConfigUpdateRequest;
    errors: Record<string, string>;
  } {
    const errors: Record<string, string> = {};
    const payload: SCIMConfigUpdateRequest = {};
    const orig = this.originalConfig;

    const maxTokens = this.parseIntegerInput(
      this.maxTokensInput,
      'max_tokens',
      'Max active tokens',
      1,
      50,
      errors
    );
    const tokenMaxExpiryDays = this.parseIntegerInput(
      this.tokenMaxExpiryDaysInput,
      'token_max_expiry_days',
      'Max token expiry (days)',
      1,
      365,
      errors
    );
    const rateLimitPerMinute = this.parseIntegerInput(
      this.rateLimitPerMinuteInput,
      'rate_limit_per_minute',
      'Rate limit (requests/min)',
      1,
      10000,
      errors
    );

    if (!orig || this.enabled !== orig.enabled) {
      payload.enabled = this.enabled;
    }
    if (!orig || this.deleteMode !== orig.delete_mode) {
      payload.delete_mode = this.deleteMode;
    }
    if (maxTokens !== null && (!orig || maxTokens !== orig.max_tokens)) {
      payload.max_tokens = maxTokens;
    }
    if (
      tokenMaxExpiryDays !== null &&
      (!orig || tokenMaxExpiryDays !== orig.token_max_expiry_days)
    ) {
      payload.token_max_expiry_days = tokenMaxExpiryDays;
    }
    if (
      rateLimitPerMinute !== null &&
      (!orig || rateLimitPerMinute !== orig.rate_limit_per_minute)
    ) {
      payload.rate_limit_per_minute = rateLimitPerMinute;
    }

    return { payload, errors };
  }

  private async handleSave(): Promise<void> {
    if (!this.loaded || this.isReadOnly || this.saving) return;
    this.error = null;
    this.conflictError = null;
    this.fileBackedNotice = null;
    this.fieldErrors = {};
    this.success = null;

    const { payload, errors } = this.buildPartialPayload();
    if (Object.keys(errors).length > 0) {
      this.fieldErrors = errors;
      this.error = Object.values(errors)[0];
      return;
    }

    this.saving = true;
    try {
      const res = await apiFetch('/api/v1/admin/scim/config', {
        method: 'PUT',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(payload),
        suppressAccessDeniedToast: true,
      });

      if (!res.ok) {
        if (res.status === 403) {
          this.readOnly = true;
          this.error = await extractApiError(
            res,
            'Insufficient permissions: requires hub.scim.update'
          );
          return;
        }
        if (res.status === 409) {
          this.conflictError = await extractApiError(
            res,
            'The SCIM configuration was modified concurrently. Reload to see the latest values.'
          );
          return;
        }
        if (res.status === 501) {
          this.fileBackedNotice = await extractApiError(
            res,
            'Updating SCIM settings requires DB-backed operational settings.'
          );
          return;
        }
        await this.handleValidationOrGenericError(res);
        return;
      }

      const data = (await res.json()) as SCIMConfig;
      this.applyConfig(data);
      this.dispatchConfigChanged(data);
      this.success = 'SCIM configuration saved.';
    } catch {
      this.error = 'Failed to save SCIM configuration';
    } finally {
      this.saving = false;
    }
  }

  private async handleValidationOrGenericError(res: Response): Promise<void> {
    let body: ValidationErrorBody | null;
    try {
      body = (await res.clone().json()) as ValidationErrorBody;
    } catch {
      body = null;
    }
    const field = body?.error?.details?.field;
    const message = body?.error?.message;
    if (field && message) {
      this.fieldErrors = { [field]: message };
      this.error = message;
      return;
    }
    this.error = await extractApiError(res, 'Failed to save SCIM configuration');
  }

  private renderFieldError(field: string) {
    const msg = this.fieldErrors[field];
    if (!msg) return nothing;
    return html`<span class="field-error" data-field-error=${field}>${msg}</span>`;
  }

  override render() {
    const controlsDisabled = this.isReadOnly || !this.loaded;
    return html`
      ${this.error
        ? html`<div class="status-message error" data-scim-config-error>${this.error}</div>`
        : nothing}
      ${this.conflictError
        ? html`
            <div class="status-message warning" data-scim-config-conflict>
              <span>${this.conflictError}</span>
              <sl-button
                size="small"
                variant="default"
                data-action="reload-scim-config"
                @click=${() => void this.loadConfig()}
              >
                <sl-icon slot="prefix" name="arrow-clockwise"></sl-icon>
                Reload
              </sl-button>
            </div>
          `
        : nothing}
      ${this.fileBackedNotice
        ? html`
            <div class="status-message warning" data-scim-config-not-implemented>
              <span>${this.fileBackedNotice}</span>
            </div>
          `
        : nothing}
      ${this.success
        ? html`<div class="status-message success" data-scim-config-success>${this.success}</div>`
        : nothing}

      <div class="section">
        <div class="section-header">
          <div class="section-header-left">
            <h3 class="section-title">SCIM 2.0 Provisioning</h3>
            ${this.loaded
              ? this.enabled
                ? html`<sl-badge variant="success" data-scim-enabled-badge>Enabled</sl-badge>`
                : html`<sl-badge variant="neutral" data-scim-enabled-badge>Disabled</sl-badge>`
              : nothing}
          </div>
        </div>

        ${this.isReadOnly
          ? html`
              <div class="readonly-notice" data-scim-config-readonly>
                <sl-icon name="lock"></sl-icon>
                <span>
                  Read-only: requires <code>hub.scim.update</code> permission to modify SCIM
                  configuration.
                </span>
              </div>
            `
          : nothing}

        <div class="form-grid">
          <div class="form-field full-width">
            <span class="field-label">SCIM Base URL</span>
            <span class="hint">
              Configure your identity provider (Okta, Entra ID, Google Workspace, OneLogin) with
              this SCIM 2.0 base URL and a bearer token created below.
            </span>
            <div class="copy-row">
              <div class="code-box" data-scim-base-url>${this.scimBaseUrl}</div>
              <sl-button
                size="small"
                variant="default"
                data-action="copy-scim-base-url"
                @click=${() => void this.copyBaseUrl()}
              >
                <sl-icon
                  slot="prefix"
                  name=${this.copiedBaseUrl ? 'clipboard-check' : 'clipboard'}
                ></sl-icon>
                ${this.copiedBaseUrl ? 'Copied' : 'Copy'}
              </sl-button>
            </div>
          </div>

          <div class="form-field full-width">
            <span class="field-label">Enable SCIM 2.0 Provisioning</span>
            <span class="hint">
              Master switch for accepting SCIM 2.0 user and group provisioning requests on this hub.
            </span>
            <sl-switch
              data-field="enabled"
              .checked=${this.enabled}
              ?disabled=${controlsDisabled}
              @sl-change=${(e: Event) => {
                this.enabled = (e.target as HTMLInputElement).checked;
              }}
            >
              ${this.enabled ? 'Enabled' : 'Disabled'}
            </sl-switch>
          </div>

          <div class="form-field full-width">
            <sl-select
              label="Delete Mode"
              data-field="delete_mode"
              .value=${this.deleteMode}
              ?disabled=${controlsDisabled}
              help-text=${this.deleteMode === 'safe_delete'
                ? 'Safe delete removes the user if they have no active agents or delegations, otherwise falls back to deactivating (suspending) the account.'
                : 'Deactivate suspends the user and revokes active sessions and tokens while preserving audit history.'}
              @sl-change=${(e: Event) => {
                const value = (e.target as HTMLSelectElement).value;
                this.deleteMode = value === 'safe_delete' ? 'safe_delete' : 'deactivate';
              }}
            >
              <sl-option value="deactivate"
                >Deactivate (suspend user &amp; revoke sessions)</sl-option
              >
              <sl-option value="safe_delete"
                >Safe delete (delete when unblocked, else deactivate)</sl-option
              >
            </sl-select>
            ${this.renderFieldError('delete_mode')}
          </div>

          <div class="form-field">
            <sl-input
              type="number"
              label="Max Active Tokens"
              help-text="Maximum number of active SCIM bearer tokens allowed at once (1–50)."
              data-field="max_tokens"
              min="1"
              max="50"
              .value=${this.maxTokensInput}
              ?disabled=${controlsDisabled}
              @sl-input=${(e: Event) => {
                this.maxTokensInput = (e.target as HTMLInputElement).value;
              }}
            ></sl-input>
            ${this.renderFieldError('max_tokens')}
          </div>

          <div class="form-field">
            <sl-input
              type="number"
              label="Max Token Expiry (Days)"
              help-text="Upper limit for newly created SCIM token lifetimes in days (1–365)."
              data-field="token_max_expiry_days"
              min="1"
              max="365"
              .value=${this.tokenMaxExpiryDaysInput}
              ?disabled=${controlsDisabled}
              @sl-input=${(e: Event) => {
                this.tokenMaxExpiryDaysInput = (e.target as HTMLInputElement).value;
              }}
            ></sl-input>
            ${this.renderFieldError('token_max_expiry_days')}
          </div>

          <div class="form-field">
            <sl-input
              type="number"
              label="Rate Limit (Requests / Minute)"
              help-text="Maximum SCIM 2.0 API requests accepted per minute (1–10000)."
              data-field="rate_limit_per_minute"
              min="1"
              max="10000"
              .value=${this.rateLimitPerMinuteInput}
              ?disabled=${controlsDisabled}
              @sl-input=${(e: Event) => {
                this.rateLimitPerMinuteInput = (e.target as HTMLInputElement).value;
              }}
            ></sl-input>
            ${this.renderFieldError('rate_limit_per_minute')}
          </div>
        </div>

        <div class="actions">
          ${this.isReadOnly
            ? nothing
            : html`
                <sl-button
                  variant="primary"
                  ?loading=${this.saving}
                  ?disabled=${!this.loaded}
                  data-action="save-scim-config"
                  @click=${() => void this.handleSave()}
                >
                  <sl-icon slot="prefix" name="check-lg"></sl-icon>
                  Save SCIM Configuration
                </sl-button>
              `}
          ${!this.loaded
            ? html`<span class="hint" data-scim-config-not-loaded>
                Cannot save: the SCIM configuration did not load. Reload the page.
              </span>`
            : nothing}
        </div>
      </div>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-admin-scim-config': ScionAdminSCIMConfig;
  }
}
