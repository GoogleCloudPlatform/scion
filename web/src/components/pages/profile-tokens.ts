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
 * Profile Access Tokens page
 *
 * Thin wrapper around the shared <scion-token-list> component,
 * providing the page header and description. When the hub has a
 * GitHub App configured and the current user owns projects that have
 * an active GitHub App installation, a link to manage the GitHub App
 * installation is shown below the header.
 */

import { LitElement, html, css, nothing } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';
import { apiFetch } from '../../client/api.js';
import { replaceSearch } from '../../client/navigation.js';

import type { PageData, Project } from '../../shared/types.js';
import { SCM_PROVIDERS, matchProviderSecretKeys } from '../../shared/scm.js';
import { FEATURE_FLAGS_CHANGED_EVENT, scmMultiProviderEnabled } from '../../utils/feature-flags.js';
import { parseTokenPrefillFromSearch, type TokenPrefill } from '../shared/token-prefill.js';

import '../shared/token-list.js';

interface GitHubAppInfo {
  configured: boolean;
  installation_url?: string;
}

@customElement('scion-page-profile-tokens')
export class ScionPageProfileTokens extends LitElement {
  @property({ type: Object })
  pageData: PageData | null = null;

  @state()
  private githubAppLink: string | null = null;

  @state()
  private userSecretKeys: string[] = [];

  @state()
  private userSecretsLoading = false;

  @state()
  private userSecretsLoaded = false;

  @state()
  private userSecretsError = false;

  @state()
  private pendingPrefill: TokenPrefill | null = null;

  private featureFlagsHandler = () => {
    if (scmMultiProviderEnabled() && !this.userSecretsLoaded && !this.userSecretsLoading) {
      void this.loadUserSecretMetadata();
    }
    this.requestUpdate();
  };

  static override styles = css`
    :host {
      display: block;
    }

    .page-header {
      display: flex;
      align-items: flex-start;
      justify-content: space-between;
      margin-bottom: 1.5rem;
      gap: 1rem;
    }

    .page-header-info h1 {
      font-size: 1.5rem;
      font-weight: 700;
      color: var(--scion-text, #1e293b);
      margin: 0 0 0.25rem 0;
    }

    .page-header-info p {
      color: var(--scion-text-muted, #64748b);
      font-size: 0.875rem;
      margin: 0;
    }

    .github-app-card {
      display: flex;
      align-items: center;
      gap: 0.75rem;
      padding: 0.75rem 1rem;
      margin-bottom: 1.5rem;
      background: var(--scion-bg-subtle, #f8fafc);
      border: 1px solid var(--scion-border, #e2e8f0);
      border-radius: var(--scion-radius, 0.5rem);
      font-size: 0.875rem;
      color: var(--scion-text, #1e293b);
    }

    .github-app-card sl-icon {
      font-size: 1.25rem;
      flex-shrink: 0;
      color: var(--scion-text-muted, #64748b);
    }

    .github-app-card span {
      flex: 1;
      color: var(--scion-text-muted, #64748b);
    }

    .provider-tokens-card {
      margin-bottom: 1.5rem;
      padding: 1.25rem;
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-lg);
    }

    .provider-tokens-header {
      display: flex;
      align-items: flex-start;
      justify-content: space-between;
      gap: 1rem;
      margin-bottom: 0.875rem;
      flex-wrap: wrap;
    }

    .provider-tokens-title {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      font-size: 1rem;
      font-weight: 600;
      color: var(--scion-text);
      margin: 0 0 0.25rem 0;
    }

    .provider-tokens-title sl-icon {
      color: var(--scion-text-secondary);
    }

    .provider-tokens-desc {
      margin: 0;
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
    }

    .provider-tokens-grid {
      display: grid;
      grid-template-columns: repeat(auto-fit, minmax(260px, 1fr));
      gap: 0.625rem;
    }

    .provider-token-item {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 0.75rem;
      padding: 0.625rem 0.75rem;
      background: var(--scion-bg-subtle);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
    }

    .provider-token-meta {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      min-width: 0;
    }

    .provider-token-meta sl-icon {
      font-size: 1.125rem;
      color: var(--scion-text-secondary);
      flex-shrink: 0;
    }

    .provider-token-labels {
      display: flex;
      flex-direction: column;
      gap: 0.125rem;
      min-width: 0;
    }

    .provider-token-name {
      font-size: 0.875rem;
      font-weight: 600;
      color: var(--scion-text);
    }

    .provider-token-env {
      font-family: var(--scion-font-mono);
      font-size: 0.75rem;
      color: var(--scion-text-secondary);
      word-break: break-all;
    }

    .provider-tokens-note {
      margin: 0.75rem 0 0 0;
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
    }
  `;

  override connectedCallback(): void {
    super.connectedCallback();
    const { prefill, remainingParams } = parseTokenPrefillFromSearch(window.location.search);
    if (prefill) {
      replaceSearch(remainingParams);
      this.pendingPrefill = prefill;
    }
    window.addEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.featureFlagsHandler);
    void this.checkGitHubApp();
    if (scmMultiProviderEnabled()) {
      void this.loadUserSecretMetadata();
    }
  }

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    window.removeEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.featureFlagsHandler);
  }

  private async loadUserSecretMetadata(): Promise<void> {
    this.userSecretsLoading = true;
    this.userSecretsError = false;
    try {
      const res = await apiFetch('/api/v1/secrets?scope=user', { suppressAccessDeniedToast: true });
      if (!res.ok) {
        this.userSecretsError = true;
        return;
      }
      const data = (await res.json()) as
        | { secrets?: Array<{ key?: unknown }> }
        | Array<{ key?: unknown }>;
      const list = Array.isArray(data) ? data : (data.secrets ?? []);
      this.userSecretKeys = list
        .map((item) => (typeof item?.key === 'string' ? item.key : ''))
        .filter((k) => k.length > 0);
      this.userSecretsLoaded = true;
    } catch {
      this.userSecretsError = true;
    } finally {
      this.userSecretsLoading = false;
    }
  }

  private renderProviderTokensCard() {
    if (!scmMultiProviderEnabled()) return nothing;

    return html`
      <section class="provider-tokens-card" data-testid="profile-provider-tokens">
        <div class="provider-tokens-header">
          <div>
            <h2 class="provider-tokens-title">
              <sl-icon name="git"></sl-icon>
              Git provider tokens
            </h2>
            <p class="provider-tokens-desc">
              Your default provider secret keys, used for user-scope imports and injected into
              agents you start. Project-scoped secrets take precedence where applicable.
            </p>
          </div>
          <sl-button
            size="small"
            variant="default"
            href="/profile/secrets"
            data-testid="profile-manage-secrets-link"
          >
            <sl-icon slot="prefix" name="shield-lock"></sl-icon>
            Manage secrets
          </sl-button>
        </div>

        <div class="provider-tokens-grid" data-testid="profile-provider-tokens-grid">
          ${SCM_PROVIDERS.map((entry) => {
            const status = matchProviderSecretKeys(entry, this.userSecretKeys);
            const configured = status.hasDefault || status.conventionKeys.length > 0;
            const badgeText = status.hasDefault
              ? 'Configured'
              : status.conventionKeys.length > 0
                ? `${status.conventionKeys.length} ${entry.tokenKeyPrefix}*`
                : 'Not set';
            return html`
              <div
                class="provider-token-item"
                data-testid="profile-provider-token-${entry.provider}"
              >
                <div class="provider-token-meta">
                  <sl-icon name=${entry.icon}></sl-icon>
                  <div class="provider-token-labels">
                    <span class="provider-token-name">${entry.displayName}</span>
                    <code class="provider-token-env">${entry.defaultTokenEnv}</code>
                  </div>
                </div>
                ${this.userSecretsLoading
                  ? html`<sl-spinner></sl-spinner>`
                  : this.userSecretsError
                    ? html`
                        <sl-badge
                          variant="neutral"
                          data-testid="profile-provider-badge-${entry.provider}"
                          >Unavailable</sl-badge
                        >
                      `
                    : html`
                        <sl-badge
                          variant=${configured ? 'success' : 'neutral'}
                          data-testid="profile-provider-badge-${entry.provider}"
                          >${badgeText}</sl-badge
                        >
                      `}
              </div>
            `;
          })}
        </div>

        <p class="provider-tokens-note">
          Values are stored encrypted in Profile → Secrets and are never shown here. For Bitbucket,
          repository access tokens work on all plans; workspace tokens require Bitbucket Premium.
        </p>
      </section>
    `;
  }
  private async checkGitHubApp(): Promise<void> {
    try {
      const [appRes, projectsRes] = await Promise.all([
        apiFetch('/api/v1/github-app'),
        apiFetch('/api/v1/projects?mine=true'),
      ]);

      if (!appRes.ok || !projectsRes.ok) return;

      const appData = (await appRes.json()) as GitHubAppInfo;
      if (!appData.configured || !appData.installation_url) return;

      const projectsData = (await projectsRes.json()) as { projects: Project[] };
      const hasInstallation = (projectsData.projects || []).some((p) => p.githubInstallationId);
      if (hasInstallation) {
        this.githubAppLink = appData.installation_url;
      }
    } catch {
      // Non-fatal — the link is a convenience feature
    }
  }

  override render() {
    return html`
      <div class="page-header">
        <div class="page-header-info">
          <h1>Access Tokens</h1>
          <p>
            Create and manage user access tokens for CI/CD and automation. A token works in one
            project, or across every project you can currently access (hub).
          </p>
          <p>
            Scopes set the most a token can do. Each request is allowed only if the token has the
            scope and your account currently has that access. If your access changes, the token's
            reach changes with it.
          </p>
        </div>
      </div>

      ${this.githubAppLink
        ? html`
            <div class="github-app-card">
              <sl-icon name="github"></sl-icon>
              <span>Manage repository access and permissions for the GitHub App integration.</span>
              <sl-button size="small" variant="default" href=${this.githubAppLink} target="_blank">
                <sl-icon slot="prefix" name="box-arrow-up-right"></sl-icon>
                Configure GitHub App
              </sl-button>
            </div>
          `
        : nothing}
      ${this.renderProviderTokensCard()}

      <scion-token-list
        ?viewAsMember=${this.pageData?.user?.viewAsMember === true}
        .prefill=${this.pendingPrefill}
      ></scion-token-list>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-page-profile-tokens': ScionPageProfileTokens;
  }
}
