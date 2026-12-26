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
 * MCP OAuth 2.1 Consent Page (/oauth/consent/:id)
 *
 * Fetches GET /api/v1/oauth/consent/{id}, displays client verification badge,
 * redirect host, plain-language scope summary, and Hub vs. single-project
 * boundary picker, and submits POST /api/v1/oauth/consent/{id}.
 */

import { LitElement, html, css, nothing } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';
import { apiFetch } from '../../client/api.js';
import { loadPage } from '../../client/navigation.js';
import type { PageData, Project } from '../../shared/types.js';

export interface OAuthConsentView {
  id: string;
  client_id: string;
  client_name: string;
  client_kind: string;
  redirect_host: string;
  scopes: string[];
  resource: string;
  expires_at: string;
}

export interface OAuthClientBadge {
  label: string;
  variant: 'success' | 'neutral' | 'primary';
}

export function clientKindBadge(kind: string): OAuthClientBadge {
  switch (kind) {
    case 'cimd':
      return { label: 'Verified CIMD domain', variant: 'success' };
    case 'dcr':
      return { label: 'Dynamic client', variant: 'neutral' };
    case 'static':
      return { label: 'Preregistered', variant: 'primary' };
    default:
      return { label: kind || 'Unknown client', variant: 'neutral' };
  }
}

export const ARTIFACT_INVOKE_SCOPE = 'mcp:artifact:invoke';
export const ARTIFACT_READ_SCOPE = 'mcp:artifact:read';
export const ARTIFACT_INVOKE_TITLE = 'Interact with MCP apps';
export const ARTIFACT_INVOKE_HELP_TEXT =
  "Allow this client to run actions in MCP apps and view your requests and results. It can run actions directly, even if you don't click a button in the app.";

export function scopeSummary(scope: string): string {
  switch (scope) {
    case 'mcp:messaging:read':
      return 'Read your projects, list agents, and read conversations and messages';
    case 'mcp:messaging':
      return 'Read your projects, list agents, read conversations and messages, and send messages to agents and conversations';
    case 'mcp:artifact:read':
      return 'Preview artifacts you can read.';
    case 'mcp:artifact:invoke':
      return ARTIFACT_INVOKE_HELP_TEXT;
    default:
      return scope;
  }
}

export function isSafeRedirectURL(raw: unknown): raw is string {
  if (typeof raw !== 'string') return false;
  const trimmed = raw.trim();
  if (!trimmed) return false;
  try {
    const parsed = new URL(trimmed);
    return parsed.protocol === 'https:' || parsed.protocol === 'http:';
  } catch {
    return false;
  }
}

@customElement('scion-page-oauth-consent')
export class ScionPageOAuthConsent extends LitElement {
  @property({ type: Object })
  pageData: PageData | null = null;

  /** Optional explicit request ID (defaults to parsing /oauth/consent/:id from location). */
  @property({ type: String })
  requestId = '';

  /** Injectable navigation callback for testability (defaults to loadPage). */
  navigateToRedirect: (url: string) => void = (url: string) => {
    loadPage(url);
  };

  @state()
  private loading = true;

  @state()
  private submitting = false;

  @state()
  private consent: OAuthConsentView | null = null;

  @state()
  private projects: Project[] = [];

  @state()
  private boundaryKind: 'hub' | 'project' = 'hub';

  @state()
  private selectedProjectId = '';

  @state()
  private approveArtifactInvoke = false;

  @state()
  private expiredMessage: string | null = null;

  @state()
  private errorMessage: string | null = null;

  static override styles = css`
    :host {
      display: flex;
      min-height: 100vh;
      align-items: center;
      justify-content: center;
      padding: 2rem 1rem;
      background: var(--scion-bg);
      color: var(--scion-text);
      box-sizing: border-box;
    }

    .consent-card {
      width: 100%;
      max-width: 34rem;
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-lg);
      padding: 1.75rem;
      box-sizing: border-box;
    }

    .card-header {
      display: flex;
      align-items: flex-start;
      gap: 0.75rem;
      margin-bottom: 1.25rem;
    }

    .header-icon {
      font-size: 1.5rem;
      color: var(--scion-primary);
      margin-top: 0.125rem;
      flex-shrink: 0;
    }

    .header-title {
      margin: 0 0 0.25rem 0;
      font-size: 1.25rem;
      font-weight: 700;
      color: var(--scion-text);
    }

    .header-subtitle {
      margin: 0;
      font-size: 0.875rem;
      color: var(--scion-text-muted);
    }

    .client-box {
      padding: 0.875rem 1rem;
      background: var(--scion-bg-subtle);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      margin-bottom: 1.25rem;
    }

    .client-row {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 0.75rem;
      flex-wrap: wrap;
      margin-bottom: 0.5rem;
    }

    .client-name {
      font-size: 1rem;
      font-weight: 600;
      color: var(--scion-text);
    }

    .client-meta {
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
      margin: 0.25rem 0 0 0;
      word-break: break-all;
    }

    .mono {
      font-family: var(--scion-font-mono);
      font-size: 0.8125rem;
      color: var(--scion-text);
    }

    .section-title {
      font-size: 0.875rem;
      font-weight: 600;
      color: var(--scion-text);
      margin: 0 0 0.5rem 0;
    }

    .scope-list {
      list-style: none;
      padding: 0;
      margin: 0 0 1.25rem 0;
      display: flex;
      flex-direction: column;
      gap: 0.5rem;
    }

    .scope-item {
      display: flex;
      align-items: flex-start;
      gap: 0.5rem;
      padding: 0.625rem 0.75rem;
      background: var(--scion-bg-subtle);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      font-size: 0.875rem;
    }

    .scope-item-optional {
      flex-direction: column;
      gap: 0.25rem;
    }

    .scope-checkbox-title {
      font-weight: 600;
      color: var(--scion-text);
    }

    .scope-checkbox-help {
      display: block;
      margin-top: 0.25rem;
      font-size: 0.8125rem;
      line-height: 1.4;
      color: var(--scion-text-muted);
    }

    .scope-item > sl-icon {
      color: var(--scion-primary);
      margin-top: 0.125rem;
      flex-shrink: 0;
    }

    .scope-name {
      font-family: var(--scion-font-mono);
      font-size: 0.75rem;
      color: var(--scion-text-muted);
      display: block;
      margin-top: 0.125rem;
    }

    .boundary-section {
      margin-bottom: 1.25rem;
    }

    .project-select-wrap {
      margin-top: 0.75rem;
    }

    .empty-projects-note {
      margin: 0.5rem 0 0 0;
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
    }

    .actions {
      display: flex;
      justify-content: flex-end;
      gap: 0.75rem;
      margin-top: 1.5rem;
    }

    .center-state {
      display: flex;
      flex-direction: column;
      align-items: center;
      text-align: center;
      gap: 0.75rem;
      padding: 1.5rem 0.5rem;
    }

    .center-state sl-icon {
      font-size: 2rem;
      color: var(--scion-text-muted);
    }

    .error-banner {
      margin-bottom: 1rem;
    }
  `;

  override connectedCallback(): void {
    super.connectedCallback();
    void this.loadConsent();
  }

  private resolveRequestId(): string {
    if (this.requestId.trim()) {
      return this.requestId.trim();
    }
    const match = window.location.pathname.match(/^\/oauth\/consent\/([^/]+)$/);
    return match ? decodeURIComponent(match[1]) : '';
  }

  private async loadConsent(): Promise<void> {
    this.loading = true;
    this.expiredMessage = null;
    this.errorMessage = null;

    const id = this.resolveRequestId();
    if (!id) {
      this.expiredMessage = 'Missing authorization request identifier.';
      this.loading = false;
      return;
    }

    try {
      const [consentResp, projectsResp] = await Promise.all([
        apiFetch(`/api/v1/oauth/consent/${encodeURIComponent(id)}`),
        apiFetch('/api/v1/projects').catch(() => null),
      ]);

      if (consentResp.status === 410) {
        this.expiredMessage =
          'This authorization request has expired or was already used. Start the connection again from your MCP client.';
        this.loading = false;
        return;
      }
      if (consentResp.status === 404) {
        this.expiredMessage =
          'Authorization request not found. It may have expired or MCP OAuth may be disabled.';
        this.loading = false;
        return;
      }
      if (!consentResp.ok) {
        const errBody = (await consentResp.json().catch(() => null)) as {
          error_description?: string;
          message?: string;
        } | null;
        this.errorMessage =
          errBody?.error_description ||
          errBody?.message ||
          `Unable to load authorization request (HTTP ${consentResp.status}).`;
        this.loading = false;
        return;
      }

      this.consent = (await consentResp.json()) as OAuthConsentView;
      this.approveArtifactInvoke = this.hasArtifactInvokePair(this.consent.scopes);

      if (projectsResp && projectsResp.ok) {
        const payload = (await projectsResp.json().catch(() => null)) as
          | { projects?: Project[] }
          | Project[]
          | null;
        const list = Array.isArray(payload) ? payload : payload?.projects || [];
        this.projects = list;
        if (list.length > 0 && !this.selectedProjectId) {
          this.selectedProjectId = list[0].id;
        }
      }
    } catch {
      this.errorMessage = 'Network error while loading authorization request.';
    } finally {
      this.loading = false;
    }
  }

  private hasArtifactInvokePair(scopes: string[] | undefined): boolean {
    if (!scopes) return false;
    return scopes.includes(ARTIFACT_READ_SCOPE) && scopes.includes(ARTIFACT_INVOKE_SCOPE);
  }

  private handleInvokeToggle(e: Event): void {
    const target = e.target as HTMLInputElement & { checked?: boolean };
    this.approveArtifactInvoke = Boolean(target?.checked);
  }

  private handleBoundaryChange(e: Event): void {
    const target = e.target as HTMLInputElement & { value?: string };
    const val = target?.value === 'project' ? 'project' : 'hub';
    this.boundaryKind = val;
  }

  private handleProjectChange(e: Event): void {
    const target = e.target as HTMLSelectElement & { value?: string };
    this.selectedProjectId = String(target?.value || '');
  }

  private async submitDecision(decision: 'approve' | 'deny'): Promise<void> {
    if (!this.consent || this.submitting) return;
    if (decision === 'approve' && this.boundaryKind === 'project' && !this.selectedProjectId) {
      this.errorMessage = 'Please select a project for single-project access.';
      return;
    }

    this.submitting = true;
    this.errorMessage = null;

    const payload: Record<string, unknown> = { decision };
    if (decision === 'approve') {
      payload.boundary_kind = this.boundaryKind;
      if (this.boundaryKind === 'project') {
        payload.project_id = this.selectedProjectId;
      }
      if (this.hasArtifactInvokePair(this.consent.scopes)) {
        payload.approve_artifact_invoke = this.approveArtifactInvoke;
      }
    }

    try {
      const resp = await apiFetch(`/api/v1/oauth/consent/${encodeURIComponent(this.consent.id)}`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(payload),
      });

      if (resp.status === 409 || resp.status === 410) {
        this.consent = null;
        this.expiredMessage =
          'This authorization request has expired or was already used. Start the connection again from your MCP client.';
        return;
      }

      const data = (await resp.json().catch(() => null)) as {
        redirect_url?: string;
        error_description?: string;
        message?: string;
      } | null;

      if (!resp.ok) {
        this.errorMessage =
          data?.error_description || data?.message || `Authorization failed (HTTP ${resp.status}).`;
        return;
      }

      if (!isSafeRedirectURL(data?.redirect_url)) {
        this.errorMessage = 'The server returned an invalid redirect URL.';
        return;
      }

      this.navigateToRedirect(data.redirect_url);
    } catch {
      this.errorMessage = 'Network error while submitting your decision.';
    } finally {
      this.submitting = false;
    }
  }

  override render() {
    if (this.loading) {
      return html`
        <div class="consent-card">
          <div class="center-state">
            <sl-spinner></sl-spinner>
            <p class="header-subtitle">Loading authorization request...</p>
          </div>
        </div>
      `;
    }

    if (this.expiredMessage) {
      return html`
        <div class="consent-card" data-consent-state="expired">
          <div class="center-state">
            <sl-icon name="exclamation-triangle"></sl-icon>
            <h1 class="header-title">Authorization Request Unavailable</h1>
            <p class="header-subtitle">${this.expiredMessage}</p>
            <a href="/">Return to Scion</a>
          </div>
        </div>
      `;
    }

    if (!this.consent) {
      return html`
        <div class="consent-card" data-consent-state="error">
          <div class="center-state">
            <sl-icon name="exclamation-triangle"></sl-icon>
            <h1 class="header-title">Unable to Authorize</h1>
            <p class="header-subtitle">${this.errorMessage || 'Unknown error.'}</p>
            <a href="/">Return to Scion</a>
          </div>
        </div>
      `;
    }

    const badge = clientKindBadge(this.consent.client_kind);
    const approveDisabled =
      this.submitting || (this.boundaryKind === 'project' && !this.selectedProjectId);

    return html`
      <div class="consent-card" data-consent-state="ready">
        <div class="card-header">
          <sl-icon class="header-icon" name="shield-check"></sl-icon>
          <div>
            <h1 class="header-title">Authorize MCP Application</h1>
            <p class="header-subtitle">
              An external MCP client is requesting access to your Scion account.
            </p>
          </div>
        </div>

        ${this.errorMessage
          ? html`
              <sl-alert class="error-banner" variant="danger" open>
                <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                ${this.errorMessage}
              </sl-alert>
            `
          : nothing}

        <div class="client-box">
          <div class="client-row">
            <span class="client-name" data-client-name>${this.consent.client_name}</span>
            <sl-badge variant=${badge.variant} data-client-badge>${badge.label}</sl-badge>
          </div>
          <p class="client-meta">
            Client ID: <span class="mono" data-client-id>${this.consent.client_id}</span>
          </p>
          <p class="client-meta">
            Redirects to:
            <span class="mono" data-redirect-host>${this.consent.redirect_host}</span>
          </p>
        </div>

        <h2 class="section-title">Requested permissions</h2>
        <ul class="scope-list" data-scope-list>
          ${this.consent.scopes.map((scope) =>
            scope === ARTIFACT_INVOKE_SCOPE && this.hasArtifactInvokePair(this.consent?.scopes)
              ? html`
                  <li class="scope-item scope-item-optional" data-invoke-consent-item>
                    <sl-checkbox
                      name="approve_artifact_invoke"
                      .checked=${this.approveArtifactInvoke}
                      @sl-change=${this.handleInvokeToggle}
                      data-invoke-checkbox
                    >
                      <span class="scope-checkbox-title">${ARTIFACT_INVOKE_TITLE}</span>
                      <span slot="help-text" class="scope-checkbox-help">
                        ${ARTIFACT_INVOKE_HELP_TEXT}
                      </span>
                    </sl-checkbox>
                    <span class="scope-name">${scope}</span>
                  </li>
                `
              : html`
                  <li class="scope-item">
                    <sl-icon name="check-circle"></sl-icon>
                    <div>
                      <span>${scopeSummary(scope)}</span>
                      <span class="scope-name">${scope}</span>
                    </div>
                  </li>
                `
          )}
        </ul>

        <div class="boundary-section">
          <sl-radio-group
            label="Access boundary"
            name="boundary_kind"
            .value=${this.boundaryKind}
            @sl-change=${this.handleBoundaryChange}
            data-boundary-group
          >
            <sl-radio value="hub">All projects I can access (Hub)</sl-radio>
            <sl-radio value="project">One specific project</sl-radio>
          </sl-radio-group>

          ${this.boundaryKind === 'project'
            ? html`
                <div class="project-select-wrap">
                  ${this.projects.length > 0
                    ? html`
                        <sl-select
                          label="Select project"
                          placeholder="Choose a project"
                          .value=${this.selectedProjectId}
                          @sl-change=${this.handleProjectChange}
                          data-project-select
                        >
                          ${this.projects.map(
                            (p) => html`<sl-option value=${p.id}>${p.name}</sl-option>`
                          )}
                        </sl-select>
                      `
                    : html`
                        <p class="empty-projects-note">
                          You are not currently a member of any projects.
                        </p>
                      `}
                </div>
              `
            : nothing}
        </div>

        <div class="actions">
          <sl-button
            variant="default"
            ?disabled=${this.submitting}
            @click=${() => void this.submitDecision('deny')}
            data-consent-deny
          >
            Deny
          </sl-button>
          <sl-button
            variant="primary"
            ?loading=${this.submitting}
            ?disabled=${approveDisabled}
            @click=${() => void this.submitDecision('approve')}
            data-consent-approve
          >
            Approve
          </sl-button>
        </div>
      </div>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-page-oauth-consent': ScionPageOAuthConsent;
  }
}
