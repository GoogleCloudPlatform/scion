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

import { LitElement, html, css, nothing, type TemplateResult } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';

import { apiFetch, extractApiError } from '../../client/api.js';
import { FEATURE_FLAGS_CHANGED_EVENT, githubTriggersEnabled } from '../../utils/feature-flags.js';
import { formatInstantWithZone } from '../../utils/time.js';
import {
  resolveIntegrationReadinessState,
  type IntegrationReadiness,
} from '../shared/integration-readiness.js';
import '../shared/integration-readiness.js';

export interface GitHubTriggersReadiness extends IntegrationReadiness {
  webhooks_enabled?: boolean;
  has_webhook_secret?: boolean;
  app_slug?: string;
  checked_at?: string;
}

interface GitHubAppReadinessResponse {
  triggers?: GitHubTriggersReadiness | null;
}

@customElement('scion-admin-github-readiness')
export class ScionAdminGitHubReadiness extends LitElement {
  @property({ type: Number }) configSaveCounter = 0;

  @state() private enabled = false;
  @state() private triggers: GitHubTriggersReadiness | null = null;
  @state() private loading = false;
  @state() private refreshing = false;
  @state() private error: string | null = null;
  @state() private missingTriggersPayload = false;

  private loadedOnce = false;
  private loadSeq = 0;
  private flagsChangedHandler = (): void => {
    this.syncEnabledState();
  };

  static override styles = css`
    :host {
      display: block;
    }

    :host([hidden]) {
      display: none;
    }

    .section {
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-lg);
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
      border-bottom: 1px solid var(--scion-border);
    }

    .section-title {
      font-size: 1rem;
      font-weight: 600;
      color: var(--scion-text);
      margin: 0;
    }

    .loading-row {
      text-align: center;
      padding: 1.5rem;
    }

    .empty-hint {
      color: var(--scion-text-muted);
      font-size: 0.875rem;
      margin: 0;
    }

    .status-message.error {
      font-size: 0.875rem;
      padding: 0.75rem 1rem;
      border-radius: var(--scion-radius);
      background: var(--scion-bg-subtle);
      color: var(--sl-color-danger-700);
      border: 1px solid var(--sl-color-danger-200);
    }

    .admin-hints {
      margin: 0.75rem 0 0 0;
      padding-left: 1.25rem;
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
      display: flex;
      flex-direction: column;
      gap: 0.25rem;
    }

    .meta-footer {
      margin-top: 0.75rem;
      display: flex;
      flex-wrap: wrap;
      gap: 0.75rem;
      font-size: 0.75rem;
      color: var(--scion-text-muted);
    }

    .mono {
      font-family: var(--scion-font-mono);
    }
  `;

  override connectedCallback(): void {
    super.connectedCallback();
    window.addEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.flagsChangedHandler);
    this.syncEnabledState();
  }

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    window.removeEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.flagsChangedHandler);
  }

  override updated(changed: Map<string, unknown>): void {
    super.updated(changed);
    const configSaved =
      this.enabled &&
      changed.has('configSaveCounter') &&
      changed.get('configSaveCounter') !== undefined &&
      this.configSaveCounter > 0;
    if (configSaved) {
      void this.loadReadiness({ refresh: true });
    }
  }

  private syncEnabledState(): void {
    const nextEnabled = githubTriggersEnabled();
    this.enabled = nextEnabled;
    this.hidden = !nextEnabled;
    if (nextEnabled && !this.loadedOnce) {
      this.loadedOnce = true;
      void this.loadReadiness();
    } else if (!nextEnabled) {
      this.loadedOnce = false;
    }
  }

  async loadReadiness(options?: { refresh?: boolean }): Promise<void> {
    if (!this.enabled) return;
    const seq = ++this.loadSeq;
    const isRefresh = Boolean(options?.refresh);
    if (isRefresh) {
      this.refreshing = true;
    } else {
      this.loading = true;
    }
    this.error = null;
    try {
      const res = await apiFetch('/api/v1/github-app', {
        suppressAccessDeniedToast: true,
      });
      if (seq !== this.loadSeq) return;
      if (!res.ok) {
        this.triggers = null;
        this.missingTriggersPayload = false;
        this.error = await extractApiError(res, 'Failed to load GitHub triggers readiness');
        return;
      }
      const data = (await res.json()) as GitHubAppReadinessResponse;
      if (seq !== this.loadSeq) return;
      if (data && data.triggers) {
        this.triggers = data.triggers;
        this.missingTriggersPayload = false;
      } else {
        this.triggers = null;
        this.missingTriggersPayload = true;
      }
    } catch {
      if (seq !== this.loadSeq) return;
      this.triggers = null;
      this.missingTriggersPayload = false;
      this.error = 'Failed to load GitHub triggers readiness';
    } finally {
      if (seq === this.loadSeq) {
        this.loading = false;
        this.refreshing = false;
      }
    }
  }

  private getAdminHints(triggers: GitHubTriggersReadiness): string[] {
    const state = resolveIntegrationReadinessState(triggers);
    if (state === 'ready') {
      return [];
    }
    const hints: string[] = [];
    if (triggers.webhooks_enabled === false) {
      hints.push('Webhooks are disabled. Enable webhooks in the App configuration section above.');
    }
    if (triggers.has_webhook_secret === false) {
      hints.push(
        'Webhook secret is not configured. Add a webhook secret in the App configuration section above.'
      );
    }
    const hasMissingAppItems =
      (Array.isArray(triggers.missing_events) && triggers.missing_events.length > 0) ||
      (Array.isArray(triggers.missing_permissions) && triggers.missing_permissions.length > 0);
    if (hasMissingAppItems) {
      hints.push(
        'Update the GitHub App subscribed events and permissions in GitHub, then click "Sync Permissions" in the Installations section above (or wait for the new_permissions_accepted webhook) and click Refresh.'
      );
    }
    return hints;
  }

  private renderMetaFooter(triggers: GitHubTriggersReadiness): TemplateResult | typeof nothing {
    const appSlug = triggers.app_slug?.trim() ?? '';
    const checkedAt = triggers.checked_at?.trim() ?? '';
    if (!appSlug && !checkedAt) {
      return nothing;
    }
    return html`
      <div class="meta-footer" data-testid="admin-readiness-meta">
        ${appSlug ? html`<span>App: <span class="mono">@${appSlug}</span></span>` : nothing}
        ${checkedAt
          ? html`<span>Last checked: ${formatInstantWithZone(checkedAt) || checkedAt}</span>`
          : nothing}
      </div>
    `;
  }

  private renderBody(): TemplateResult | typeof nothing {
    if (this.loading && !this.triggers) {
      return html`<div class="loading-row"><sl-spinner></sl-spinner></div>`;
    }
    if (this.error) {
      return html`
        <div class="status-message error" data-testid="admin-readiness-error">${this.error}</div>
      `;
    }
    if (this.missingTriggersPayload) {
      return html`
        <p class="empty-hint" data-testid="admin-readiness-unavailable">
          Triggers readiness was not returned by the hub. Ensure
          <span class="mono">hub.github_triggers</span> is enabled on the server.
        </p>
      `;
    }
    if (!this.triggers) {
      return nothing;
    }
    const hints = this.getAdminHints(this.triggers);
    return html`
      <scion-integration-readiness
        .readiness=${this.triggers}
        label="GitHub Triggers"
      ></scion-integration-readiness>
      ${hints.length > 0
        ? html`
            <ul class="admin-hints" data-testid="admin-readiness-hints">
              ${hints.map((hint) => html`<li>${hint}</li>`)}
            </ul>
          `
        : nothing}
      ${this.renderMetaFooter(this.triggers)}
    `;
  }

  override render(): TemplateResult | typeof nothing {
    if (!this.enabled) {
      return nothing;
    }
    return html`
      <div class="section">
        <div class="section-header">
          <h3 class="section-title">Triggers Readiness</h3>
          <sl-button
            size="small"
            variant="default"
            ?loading=${this.refreshing}
            ?disabled=${this.loading || this.refreshing}
            data-action="refresh-readiness"
            @click=${(): void => {
              void this.loadReadiness({ refresh: true });
            }}
          >
            <sl-icon slot="prefix" name="arrow-clockwise"></sl-icon>
            Refresh
          </sl-button>
        </div>
        ${this.renderBody()}
      </div>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-admin-github-readiness': ScionAdminGitHubReadiness;
  }
}
