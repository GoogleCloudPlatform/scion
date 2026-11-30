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
import type { JiraConfigData, JiraConfigUpdateRequest } from './admin-jira-types.js';

interface ValidationErrorBody {
  error?: {
    code?: string;
    message?: string;
    details?: {
      field?: string;
    };
  };
}

@customElement('scion-admin-jira-site-config')
export class ScionAdminJiraSiteConfig extends LitElement {
  @property({ type: Object }) adminStatus: AdminStatus | null = null;
  @property({ type: Object }) pageData?: PageData;
  @property({ type: Object }) jiraConfig: JiraConfigData | null = null;
  @property({ type: Number }) configVersion = 0;

  @state() private loaded = false;
  @state() private configured = false;
  @state() private siteUrl = '';
  @state() private cloudId = '';
  @state() private cloudIdResolved = false;
  @state() private cloudIdDirty = false;
  @state() private mcpEnabled = false;
  @state() private mcpUrl = '';
  @state() private mcpUrlDirty = false;
  @state() private webhooksEnabled = false;
  @state() private saving = false;
  @state() private error: string | null = null;
  @state() private cloudIdError: string | null = null;
  @state() private fieldErrors: Record<string, string> = {};
  @state() private success: string | null = null;
  @state() private readOnly = false;
  @state() private loadedAdminStatus: AdminStatus | null = null;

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

    .field-header {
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

    .hint {
      font-size: 0.75rem;
      color: var(--scion-text-muted, #64748b);
    }

    .field-error {
      font-size: 0.75rem;
      color: var(--scion-error-text, #991b1b);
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

    .status-configured {
      font-size: 0.75rem;
      color: var(--scion-success-text, #166534);
    }
  `;

  override connectedCallback(): void {
    super.connectedCallback();
    void this.loadAdminStatusForUser();
    void this.loadConfig();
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
    return status !== null && !hasAnyPermission(status, ['hub.jira.update']);
  }

  private applyConfig(data: JiraConfigData): void {
    this.configured = Boolean(data.configured);
    this.siteUrl = data.site_url || '';
    this.cloudId = data.cloud_id || '';
    this.cloudIdResolved = Boolean(data.readiness?.cloud_id_resolved);
    this.cloudIdDirty = false;
    this.mcpEnabled = Boolean(data.mcp_enabled);
    this.mcpUrl = data.mcp_url || '';
    this.mcpUrlDirty = false;
    this.webhooksEnabled = Boolean(data.webhooks_enabled);
    this.cloudIdError = data.cloud_id_error || null;
    this.loaded = true;
  }

  async loadConfig(): Promise<void> {
    try {
      const res = await apiFetch('/api/v1/jira', { suppressAccessDeniedToast: true });
      if (res.ok) {
        this.error = null;
        const data = (await res.json()) as JiraConfigData;
        this.applyConfig(data);
        this.dispatchConfigChanged(data);
      } else {
        this.loaded = false;
        this.error = await extractApiError(res, 'Failed to load Jira site configuration');
      }
    } catch {
      this.loaded = false;
      this.error = 'Failed to load Jira site configuration';
    }
  }

  private dispatchConfigChanged(config: JiraConfigData): void {
    this.dispatchEvent(
      new CustomEvent('jira-config-changed', {
        detail: { config },
        bubbles: true,
        composed: true,
      })
    );
  }

  private async handleSave(): Promise<void> {
    if (!this.loaded || this.isReadOnly) return;
    this.saving = true;
    this.error = null;
    this.cloudIdError = null;
    this.fieldErrors = {};
    this.success = null;

    try {
      const trimmedSiteUrl = this.siteUrl.trim();
      const payload: JiraConfigUpdateRequest = {
        site_url: trimmedSiteUrl,
        mcp_enabled: this.mcpEnabled,
        webhooks_enabled: this.webhooksEnabled,
      };
      if (this.cloudIdDirty) {
        payload.cloud_id = this.cloudId.trim();
      }
      if (this.mcpUrlDirty) {
        payload.mcp_url = this.mcpUrl.trim();
      }

      const res = await apiFetch('/api/v1/jira', {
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
            'Insufficient permissions: requires hub.jira.update'
          );
          return;
        }
        await this.handleValidationOrGenericError(res);
        return;
      }

      const data = (await res.json()) as JiraConfigData;
      this.applyConfig(data);
      this.dispatchConfigChanged(data);
      this.success = data.cloud_id_error
        ? 'Jira site configuration saved, but Cloud ID could not be resolved automatically.'
        : 'Jira site configuration saved.';
    } catch {
      this.error = 'Failed to save Jira site configuration';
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
    this.error = await extractApiError(res, 'Failed to save Jira site configuration');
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
        ? html`<div class="status-message error" data-jira-site-error>${this.error}</div>`
        : nothing}
      ${this.success
        ? html`<div class="status-message success" data-jira-site-success>${this.success}</div>`
        : nothing}

      <div class="section">
        <div class="section-header">
          <div class="section-header-left">
            <h3 class="section-title">Jira Site</h3>
            ${this.loaded
              ? this.configured
                ? html`<sl-badge variant="success">Configured</sl-badge>`
                : html`<sl-badge variant="neutral">Not configured</sl-badge>`
              : nothing}
          </div>
        </div>

        ${this.isReadOnly
          ? html`
              <div class="readonly-notice" data-jira-site-readonly>
                <sl-icon name="lock"></sl-icon>
                <span>
                  Read-only: requires <code>hub.jira.update</code> permission to modify Jira site
                  configuration.
                </span>
              </div>
            `
          : nothing}
        ${this.cloudIdError
          ? html`
              <div class="status-message warning" data-jira-cloud-id-error>
                <strong>Cloud ID resolution failed:</strong> ${this.cloudIdError}. You can verify
                the site URL and retry, or enter a Cloud ID UUID override below.
              </div>
            `
          : nothing}

        <div class="form-grid">
          <div class="form-field">
            <sl-input
              label="Site URL"
              help-text="Jira Cloud site URL (HTTPS, *.atlassian.net)"
              data-field="site_url"
              .value=${this.siteUrl}
              placeholder="https://your-site.atlassian.net"
              ?disabled=${controlsDisabled}
              @sl-input=${(e: Event) => {
                this.siteUrl = (e.target as HTMLInputElement).value;
              }}
            ></sl-input>
            ${this.renderFieldError('site_url')}
          </div>

          <div class="form-field">
            <div class="field-header">
              <span class="field-label">Cloud ID</span>
              ${this.loaded && this.configured
                ? this.cloudIdResolved
                  ? html`<sl-badge variant="success" data-jira-cloud-id-status>Resolved</sl-badge>`
                  : html`<sl-badge variant="warning" data-jira-cloud-id-status
                      >Unresolved</sl-badge
                    >`
                : nothing}
            </div>
            <sl-input
              help-text="Auto-resolved from {site_url}/_edge/tenant_info on save. Enter a UUID to override, or clear to re-resolve."
              data-field="cloud_id"
              .value=${this.cloudId}
              placeholder="Auto-resolved on save (UUID)"
              ?disabled=${controlsDisabled}
              @sl-input=${(e: Event) => {
                this.cloudId = (e.target as HTMLInputElement).value;
                this.cloudIdDirty = true;
              }}
            ></sl-input>
            ${this.renderFieldError('cloud_id')}
          </div>

          <div class="form-field">
            <span class="field-label">Rovo MCP</span>
            <span class="hint">
              Inject the <code>scion-jira</code> Rovo MCP server into agents in Jira-linked
              projects.
            </span>
            <sl-switch
              data-field="mcp_enabled"
              .checked=${this.mcpEnabled}
              ?disabled=${controlsDisabled}
              @sl-change=${(e: Event) => {
                this.mcpEnabled = (e.target as HTMLInputElement).checked;
              }}
            >
              ${this.mcpEnabled ? 'Enabled' : 'Disabled'}
            </sl-switch>
          </div>

          <div class="form-field">
            <sl-input
              label="MCP URL"
              help-text="Atlassian Rovo MCP server endpoint (HTTPS only)"
              data-field="mcp_url"
              .value=${this.mcpUrl}
              placeholder="https://mcp.atlassian.com/v2/mcp"
              ?disabled=${controlsDisabled}
              @sl-input=${(e: Event) => {
                this.mcpUrl = (e.target as HTMLInputElement).value;
                this.mcpUrlDirty = true;
              }}
            ></sl-input>
            ${this.renderFieldError('mcp_url')}
          </div>

          <div class="form-field full-width">
            <span class="field-label">Webhooks</span>
            <span class="hint">
              Master switch for accepting incoming Jira webhook deliveries on this hub.
            </span>
            <sl-switch
              data-field="webhooks_enabled"
              .checked=${this.webhooksEnabled}
              ?disabled=${controlsDisabled}
              @sl-change=${(e: Event) => {
                this.webhooksEnabled = (e.target as HTMLInputElement).checked;
              }}
            >
              ${this.webhooksEnabled ? 'Enabled' : 'Disabled'}
            </sl-switch>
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
                  data-action="save-jira-site"
                  @click=${() => void this.handleSave()}
                >
                  <sl-icon slot="prefix" name="check-lg"></sl-icon>
                  Save Jira Site Configuration
                </sl-button>
              `}
          ${!this.loaded
            ? html`<span class="hint" data-jira-site-not-loaded>
                Cannot save: the Jira site configuration did not load. Reload the page.
              </span>`
            : this.configured
              ? html`<span class="status-configured">Configured</span>`
              : html`<span class="hint">Not configured</span>`}
        </div>
      </div>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-admin-jira-site-config': ScionAdminJiraSiteConfig;
  }
}
