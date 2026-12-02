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
 * Admin -> Integrations -> Git Providers panel (`<scion-admin-integrations-scm-providers>`).
 *
 * Displays the Hub's read-only list of built-in SaaS SCM providers from
 * `GET /api/v1/scm/providers` (behind the `scm.multi_provider` experiment,
 * ptone/scion#1421). Uses `web/src/shared/scm.ts` for icons and default token
 * key labels without introducing any host string matching.
 */

import { LitElement, html, css, nothing } from 'lit';
import { customElement, state } from 'lit/decorators.js';

import { apiFetch, extractApiError } from '../../client/api.js';
import { SCM_PROVIDERS, scmProviderIcon, type ScmProvider } from '../../shared/scm.js';

export interface SCMProviderInfo {
  provider: string;
  display_name: string;
  web_host: string;
  web_host_aliases?: string[] | undefined;
  git_hosts: string[];
}

export interface SCMProvidersResponse {
  providers: SCMProviderInfo[];
}

function defaultTokenEnvFor(provider: string): string | null {
  return SCM_PROVIDERS.find((e) => e.provider === provider)?.defaultTokenEnv ?? null;
}

@customElement('scion-admin-integrations-scm-providers')
export class ScionAdminIntegrationsSCMProviders extends LitElement {
  @state() private loading = true;
  @state() private providers: SCMProviderInfo[] = [];
  @state() private errorMessage: string | null = null;
  @state() private disabledByServer = false;

  static override styles = css`
    :host {
      display: block;
    }

    .card {
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-lg);
      padding: 1.5rem;
    }

    .card-header {
      display: flex;
      align-items: flex-start;
      justify-content: space-between;
      gap: 1rem;
      margin-bottom: 1rem;
      flex-wrap: wrap;
    }

    .card-title-row {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      margin-bottom: 0.25rem;
    }

    .card-title-row sl-icon {
      font-size: 1.125rem;
      color: var(--scion-text-secondary);
    }

    h2 {
      font-size: 1.125rem;
      font-weight: 600;
      color: var(--scion-text);
      margin: 0;
    }

    .card-description {
      font-size: 0.875rem;
      color: var(--scion-text-muted);
      margin: 0;
    }

    .loading-state {
      display: flex;
      align-items: center;
      gap: 0.625rem;
      padding: 1.5rem 0;
      color: var(--scion-text-muted);
      font-size: 0.875rem;
    }

    .table-wrap {
      overflow-x: auto;
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
    }

    table {
      width: 100%;
      border-collapse: collapse;
      font-size: 0.875rem;
    }

    thead {
      background: var(--scion-bg-subtle);
    }

    th {
      text-align: left;
      padding: 0.625rem 0.875rem;
      font-size: 0.75rem;
      font-weight: 600;
      text-transform: uppercase;
      letter-spacing: 0.03em;
      color: var(--scion-text-muted);
      border-bottom: 1px solid var(--scion-border);
    }

    td {
      padding: 0.75rem 0.875rem;
      vertical-align: top;
      color: var(--scion-text);
      border-bottom: 1px solid var(--scion-border);
    }

    tbody tr:last-child td {
      border-bottom: none;
    }

    .provider-cell {
      display: flex;
      align-items: center;
      gap: 0.625rem;
    }

    .provider-cell sl-icon {
      font-size: 1.125rem;
      color: var(--scion-text-secondary);
      flex-shrink: 0;
    }

    .provider-name {
      font-weight: 600;
      color: var(--scion-text);
    }

    .provider-id {
      display: block;
      font-family: var(--scion-font-mono);
      font-size: 0.75rem;
      color: var(--scion-text-muted);
    }

    .host-list {
      display: flex;
      flex-direction: column;
      gap: 0.25rem;
    }

    code {
      font-family: var(--scion-font-mono);
      font-size: 0.8125rem;
      color: var(--scion-text-secondary);
    }

    .alias-label {
      font-size: 0.75rem;
      color: var(--scion-text-muted);
    }

    .readonly-note {
      display: flex;
      align-items: center;
      gap: 0.375rem;
      margin: 1rem 0 0 0;
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
    }

    .error-actions {
      margin-top: 0.75rem;
    }
  `;

  override connectedCallback(): void {
    super.connectedCallback();
    void this.loadProviders();
  }

  public async loadProviders(): Promise<void> {
    this.loading = true;
    this.errorMessage = null;
    this.disabledByServer = false;

    try {
      const response = await apiFetch('/api/v1/scm/providers', {
        suppressAccessDeniedToast: true,
      });

      if (response.status === 404) {
        this.disabledByServer = true;
        this.providers = [];
        return;
      }

      if (!response.ok) {
        this.errorMessage = await extractApiError(response, 'Failed to load SCM providers');
        return;
      }

      const data = (await response.json()) as SCMProvidersResponse;
      this.providers = Array.isArray(data?.providers) ? data.providers : [];
    } catch {
      this.errorMessage = 'Failed to load SCM providers.';
    } finally {
      this.loading = false;
    }
  }

  override render() {
    return html`
      <div class="card" data-testid="admin-scm-providers-card">
        <div class="card-header">
          <div>
            <div class="card-title-row">
              <sl-icon name="git"></sl-icon>
              <h2>SaaS Git Providers</h2>
              <sl-badge variant="neutral" data-testid="scm-providers-readonly-badge"
                >Read-only</sl-badge
              >
            </div>
            <p class="card-description">
              Built-in SaaS code hosts recognized by this Hub for repository remotes, HTTPS token
              resolution, and resource imports.
            </p>
          </div>
        </div>

        ${this.loading
          ? html`
              <div class="loading-state" data-testid="scm-providers-loading">
                <sl-spinner></sl-spinner>
                <span>Loading Git providers…</span>
              </div>
            `
          : this.disabledByServer
            ? html`
                <sl-alert variant="neutral" open data-testid="scm-providers-disabled">
                  <sl-icon slot="icon" name="info-circle"></sl-icon>
                  Multi-provider SCM is not enabled on this Hub server.
                </sl-alert>
              `
            : this.errorMessage
              ? html`
                  <sl-alert variant="danger" open data-testid="scm-providers-error">
                    <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                    ${this.errorMessage}
                  </sl-alert>
                  <div class="error-actions">
                    <sl-button
                      size="small"
                      variant="default"
                      @click=${() => void this.loadProviders()}
                    >
                      Retry
                    </sl-button>
                  </div>
                `
              : html`
                  <div class="table-wrap">
                    <table data-testid="scm-providers-table">
                      <thead>
                        <tr>
                          <th>Provider</th>
                          <th>Web Host</th>
                          <th>Git Hosts</th>
                          <th>Default Token Key</th>
                        </tr>
                      </thead>
                      <tbody>
                        ${this.providers.map((p) => {
                          const tokenEnv = defaultTokenEnvFor(p.provider);
                          const aliases = p.web_host_aliases ?? [];
                          return html`
                            <tr data-testid="scm-provider-row-${p.provider}">
                              <td>
                                <div class="provider-cell">
                                  <sl-icon
                                    name=${scmProviderIcon(p.provider as ScmProvider)}
                                  ></sl-icon>
                                  <div>
                                    <span class="provider-name">${p.display_name}</span>
                                    <span class="provider-id">${p.provider}</span>
                                  </div>
                                </div>
                              </td>
                              <td>
                                <div class="host-list">
                                  <code>${p.web_host}</code>
                                  ${aliases.length > 0
                                    ? html`
                                        <span class="alias-label">
                                          Aliases:
                                          ${aliases.map((a) => html`<code>${a}</code> `)}
                                        </span>
                                      `
                                    : nothing}
                                </div>
                              </td>
                              <td>
                                <div class="host-list">
                                  ${(p.git_hosts ?? []).map((h) => html`<code>${h}</code>`)}
                                </div>
                              </td>
                              <td>
                                ${tokenEnv ? html`<code>${tokenEnv}</code>` : html`<span>—</span>`}
                              </td>
                            </tr>
                          `;
                        })}
                      </tbody>
                    </table>
                  </div>

                  <p class="readonly-note" data-testid="scm-providers-readonly-note">
                    <sl-icon name="lock"></sl-icon>
                    Built-in SaaS provider entries are read-only and managed by Scion.
                  </p>
                `}
      </div>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-admin-integrations-scm-providers': ScionAdminIntegrationsSCMProviders;
  }
}
