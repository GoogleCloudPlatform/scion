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
import { formatInstantWithZone } from '../../utils/time.js';
import type { JiraConfigData, JiraWebhookSecretRotateResponse } from './admin-jira-types.js';

@customElement('scion-admin-jira-webhook')
export class ScionAdminJiraWebhook extends LitElement {
  @property({ type: Object }) adminStatus: AdminStatus | null = null;
  @property({ type: Object }) pageData?: PageData;
  @property({ type: Object }) jiraConfig: JiraConfigData | null = null;
  @property({ type: Number }) configVersion = 0;

  @state() private loaded = false;
  @state() private refreshing = false;
  @state() private webhooksEnabled = false;
  @state() private webhookUrl = '';
  @state() private webhookSecretSet = false;
  @state() private previousSecretExpiresAt: string | null = null;
  @state() private lastDeliveryAt: string | null = null;
  @state() private lastDeliveryResult: string | null = null;
  @state() private confirmRotateOpen = false;
  @state() private rotating = false;
  @state() private rotatedSecret: string | null = null;
  @state() private copiedField: 'url' | 'secret' | null = null;
  @state() private error: string | null = null;
  @state() private readOnly = false;
  @state() private loadedAdminStatus: AdminStatus | null = null;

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

    .field-stack {
      display: flex;
      flex-direction: column;
      gap: 1.25rem;
    }

    .field-group {
      display: flex;
      flex-direction: column;
      gap: 0.375rem;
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

    .meta-row {
      display: flex;
      flex-wrap: wrap;
      gap: 1.5rem;
    }

    .meta-item {
      display: flex;
      flex-direction: column;
      gap: 0.25rem;
    }

    .meta-value {
      font-size: 0.875rem;
      color: var(--scion-text, #1e293b);
    }

    .delivery-row {
      display: inline-flex;
      align-items: center;
      flex-wrap: wrap;
      gap: 0.5rem;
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

    .secret-reveal {
      background: var(--scion-warning-bg, #fefce8);
      border: 1px solid var(--scion-warning-border, #fde047);
      border-radius: var(--scion-radius, 0.5rem);
      padding: 1rem 1.25rem;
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

    .checklist {
      margin: 0;
      padding-left: 1.25rem;
      font-size: 0.8125rem;
      color: var(--scion-text, #1e293b);
      line-height: 1.6;
    }

    .checklist-heading {
      font-size: 0.8125rem;
      font-weight: 600;
      color: var(--scion-text, #1e293b);
      margin: 0;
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

    .confirm-text {
      font-size: 0.875rem;
      color: var(--scion-text, #1e293b);
      line-height: 1.5;
    }

    .actions {
      display: flex;
      align-items: center;
      gap: 1rem;
      padding-top: 1rem;
      border-top: 1px solid var(--scion-border, #e2e8f0);
      margin-top: 0.5rem;
    }
  `;

  override connectedCallback(): void {
    super.connectedCallback();
    void this.loadAdminStatusForUser();
    if (this.jiraConfig) {
      this.applyConfig(this.jiraConfig);
    } else {
      void this.loadConfig();
    }
  }

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    // Drop the one-time secret immediately when navigated away or unmounted.
    this.rotatedSecret = null;
    this.confirmRotateOpen = false;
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
    if (changed.has('jiraConfig') && this.jiraConfig) {
      this.applyConfig(this.jiraConfig);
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
    this.webhooksEnabled = Boolean(data.webhooks_enabled);
    this.webhookUrl = data.webhook_url || '';
    this.webhookSecretSet = Boolean(data.webhook_secret_set);
    this.previousSecretExpiresAt = data.previous_secret_expires_at || null;
    this.lastDeliveryAt = data.readiness?.last_delivery_at || null;
    this.lastDeliveryResult = data.readiness?.last_delivery_result || null;
    this.loaded = true;
  }

  private renderDeliveryResultBadge(result: string) {
    const normalized = result.trim();
    if (!normalized) return nothing;
    let variant: 'success' | 'warning' | 'danger' | 'neutral' | null = null;
    let label: string | null = null;
    switch (normalized) {
      case 'queued':
      case 'enqueued':
        variant = 'success';
        label = normalized;
        break;
      case 'duplicate':
      case 'ignored':
      case 'ignored_self':
      case 'skipped':
        variant = 'neutral';
        label = normalized;
        break;
      case 'no_project':
      case 'unknown_installation':
        variant = 'warning';
        label = normalized;
        break;
      case 'rejected':
      case 'error':
        variant = 'danger';
        label = normalized;
        break;
      default:
        break;
    }
    if (variant && label) {
      return html`<sl-badge variant=${variant} data-jira-last-delivery-result>${label}</sl-badge>`;
    }
    return html`<span class="hint" data-jira-last-delivery-result>${normalized}</span>`;
  }

  async loadConfig(): Promise<void> {
    this.refreshing = true;
    try {
      const res = await apiFetch('/api/v1/jira', { suppressAccessDeniedToast: true });
      if (res.ok) {
        this.error = null;
        const data = (await res.json()) as JiraConfigData;
        this.applyConfig(data);
      } else {
        this.loaded = false;
        this.error = await extractApiError(res, 'Failed to load Jira webhook configuration');
      }
    } catch {
      this.loaded = false;
      this.error = 'Failed to load Jira webhook configuration';
    } finally {
      this.refreshing = false;
    }
  }

  private async copyToClipboard(text: string, field: 'url' | 'secret'): Promise<void> {
    try {
      await navigator.clipboard.writeText(text);
      this.copiedField = field;
      if (this.copyTimer !== null) {
        clearTimeout(this.copyTimer);
      }
      this.copyTimer = setTimeout(() => {
        if (this.copiedField === field) {
          this.copiedField = null;
        }
        this.copyTimer = null;
      }, 2000);
    } catch {
      // Clipboard may be unavailable in non-secure contexts
    }
  }

  private dismissRotatedSecret(): void {
    this.rotatedSecret = null;
    if (this.copiedField === 'secret') {
      this.copiedField = null;
    }
  }

  private async handleConfirmRotate(): Promise<void> {
    if (this.isReadOnly || this.rotating) return;
    this.rotating = true;
    this.error = null;
    try {
      const res = await apiFetch('/api/v1/jira/webhook-secret/rotate', {
        method: 'POST',
        suppressAccessDeniedToast: true,
      });
      if (!res.ok) {
        if (res.status === 403) {
          this.readOnly = true;
          this.error = await extractApiError(
            res,
            'Insufficient permissions: requires hub.jira.update'
          );
        } else {
          this.error = await extractApiError(res, 'Failed to rotate Jira webhook secret');
        }
        this.confirmRotateOpen = false;
        return;
      }
      const data = (await res.json()) as JiraWebhookSecretRotateResponse;
      this.rotatedSecret = data.secret;
      this.webhookSecretSet = true;
      this.previousSecretExpiresAt = data.previous_secret_expires_at || null;
      this.confirmRotateOpen = false;
    } catch {
      this.error = 'Failed to rotate Jira webhook secret';
      this.confirmRotateOpen = false;
    } finally {
      this.rotating = false;
    }
  }

  private renderRotateConfirmDialog() {
    if (!this.confirmRotateOpen) return nothing;
    return html`
      <sl-dialog
        label=${this.webhookSecretSet ? 'Rotate Webhook Secret' : 'Generate Webhook Secret'}
        data-dialog="confirm-rotate-secret"
        ?open=${this.confirmRotateOpen}
        @sl-request-close=${(e: Event) => {
          if (e.target !== e.currentTarget) return;
          this.confirmRotateOpen = false;
        }}
      >
        <div class="confirm-text">
          ${this.webhookSecretSet
            ? 'Generating a new webhook secret replaces the active secret. The previous secret stays valid for 24 hours so you can update the webhook in Jira without dropping deliveries. The new secret will be shown once. Continue?'
            : 'This will generate a new signing secret for Jira webhooks. The secret will be shown once so you can paste it into Jira. Continue?'}
        </div>
        <sl-button
          slot="footer"
          variant="default"
          data-action="cancel-rotate-secret"
          @click=${() => {
            this.confirmRotateOpen = false;
          }}
        >
          Cancel
        </sl-button>
        <sl-button
          slot="footer"
          variant="primary"
          data-action="confirm-rotate-secret"
          ?loading=${this.rotating}
          @click=${() => void this.handleConfirmRotate()}
        >
          ${this.webhookSecretSet ? 'Rotate secret' : 'Generate secret'}
        </sl-button>
      </sl-dialog>
    `;
  }

  override render() {
    const formattedPrevExpiry = this.previousSecretExpiresAt
      ? formatInstantWithZone(this.previousSecretExpiresAt) || this.previousSecretExpiresAt
      : null;
    const formattedLastDelivery = this.lastDeliveryAt
      ? formatInstantWithZone(this.lastDeliveryAt) || this.lastDeliveryAt
      : null;

    return html`
      ${this.renderRotateConfirmDialog()}
      ${this.error
        ? html`<div class="status-message error" data-jira-webhook-error>${this.error}</div>`
        : nothing}

      <div class="section">
        <div class="section-header">
          <div class="section-header-left">
            <h3 class="section-title">Webhook</h3>
            ${this.loaded
              ? html`
                  ${this.webhooksEnabled
                    ? html`<sl-badge variant="success" data-jira-webhooks-enabled-status
                        >Webhooks enabled</sl-badge
                      >`
                    : html`<sl-badge variant="neutral" data-jira-webhooks-enabled-status
                        >Webhooks disabled</sl-badge
                      >`}
                  ${this.webhookSecretSet
                    ? html`<sl-badge variant="success" data-jira-secret-status
                        >Secret configured</sl-badge
                      >`
                    : html`<sl-badge variant="neutral" data-jira-secret-status
                        >No secret configured</sl-badge
                      >`}
                `
              : nothing}
          </div>
          <sl-button
            size="small"
            variant="default"
            ?loading=${this.refreshing}
            data-action="refresh-webhook-status"
            @click=${() => void this.loadConfig()}
          >
            <sl-icon slot="prefix" name="arrow-clockwise"></sl-icon>
            Refresh
          </sl-button>
        </div>

        ${this.isReadOnly
          ? html`
              <div class="readonly-notice" data-jira-webhook-readonly>
                <sl-icon name="lock"></sl-icon>
                <span>
                  Read-only: requires <code>hub.jira.update</code> permission to rotate the webhook
                  secret.
                </span>
              </div>
            `
          : nothing}

        <div class="field-stack">
          <div class="field-group">
            <span class="field-label">Webhook URL</span>
            <span class="hint">
              Paste this URL into your Jira Cloud admin webhook configuration.
            </span>
            <div class="copy-row">
              <div class="code-box" data-jira-webhook-url>${this.webhookUrl || '—'}</div>
              <sl-button
                size="small"
                variant="default"
                ?disabled=${!this.webhookUrl}
                data-action="copy-webhook-url"
                @click=${() => void this.copyToClipboard(this.webhookUrl, 'url')}
              >
                <sl-icon
                  slot="prefix"
                  name=${this.copiedField === 'url' ? 'clipboard-check' : 'clipboard'}
                ></sl-icon>
                ${this.copiedField === 'url' ? 'Copied' : 'Copy'}
              </sl-button>
            </div>
          </div>

          ${this.rotatedSecret !== null
            ? html`
                <div class="secret-reveal" data-jira-rotated-secret>
                  <div class="secret-reveal-header">
                    <span class="secret-reveal-title">
                      <sl-icon name="exclamation-triangle"></sl-icon>
                      New webhook secret (shown once)
                    </span>
                    <sl-button
                      size="small"
                      variant="default"
                      data-action="dismiss-rotated-secret"
                      @click=${() => this.dismissRotatedSecret()}
                    >
                      Dismiss
                    </sl-button>
                  </div>
                  <p class="secret-reveal-note">
                    Copy this secret now. Once dismissed or after navigating away, it cannot be
                    retrieved again — you will need to rotate it.
                  </p>
                  <div class="copy-row">
                    <div class="code-box" data-jira-rotated-secret-value>${this.rotatedSecret}</div>
                    <sl-button
                      size="small"
                      variant="primary"
                      data-action="copy-rotated-secret"
                      @click=${() =>
                        this.rotatedSecret &&
                        void this.copyToClipboard(this.rotatedSecret, 'secret')}
                    >
                      <sl-icon
                        slot="prefix"
                        name=${this.copiedField === 'secret' ? 'clipboard-check' : 'clipboard'}
                      ></sl-icon>
                      ${this.copiedField === 'secret' ? 'Copied' : 'Copy secret'}
                    </sl-button>
                  </div>
                  <p class="checklist-heading">Paste into Jira → System → Webhooks</p>
                  <ol class="checklist" data-jira-webhook-checklist>
                    <li>Open Jira Settings → System → Webhooks and create or edit your webhook.</li>
                    <li>Paste the Webhook URL above into the URL field.</li>
                    <li>Paste this secret into the Secret field.</li>
                    <li>Save the webhook in Jira, then dismiss this panel.</li>
                  </ol>
                </div>
              `
            : nothing}

          <div class="meta-row">
            <div class="meta-item">
              <span class="field-label">Signing secret</span>
              <span class="meta-value" data-jira-secret-summary>
                ${this.webhookSecretSet ? 'Configured' : 'Not configured'}
              </span>
              ${formattedPrevExpiry
                ? html`<span class="hint" data-jira-previous-secret-expiry>
                    Previous secret accepted until ${formattedPrevExpiry}
                  </span>`
                : nothing}
            </div>

            <div class="meta-item">
              <span class="field-label">Last delivery</span>
              <span class="meta-value delivery-row" data-jira-last-delivery>
                ${formattedLastDelivery
                  ? html`
                      <span>${formattedLastDelivery}</span>
                      ${this.lastDeliveryResult
                        ? this.renderDeliveryResultBadge(this.lastDeliveryResult)
                        : nothing}
                    `
                  : 'No deliveries yet'}
              </span>
            </div>
          </div>

          ${this.isReadOnly
            ? nothing
            : html`
                <div class="actions">
                  <sl-button
                    variant="default"
                    ?disabled=${!this.loaded || this.rotating}
                    data-action="rotate-webhook-secret"
                    @click=${() => {
                      this.confirmRotateOpen = true;
                    }}
                  >
                    <sl-icon slot="prefix" name="key"></sl-icon>
                    ${this.webhookSecretSet ? 'Rotate secret' : 'Generate secret'}
                  </sl-button>
                </div>
              `}
        </div>
      </div>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-admin-jira-webhook': ScionAdminJiraWebhook;
  }
}
