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
 * Profile Connected MCP Apps page (/profile/connected-apps)
 *
 * Lists authorized MCP OAuth 2.1 clients via GET /api/v1/users/me/oauth-grants
 * and lets the user immediately revoke any grant via
 * DELETE /api/v1/users/me/oauth-grants/{id}.
 */

import { LitElement, html, css, nothing } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';
import { apiFetch } from '../../client/api.js';
import type { PageData, Project } from '../../shared/types.js';
import { clientKindBadge, scopeSummary } from './oauth-consent.js';

export interface OAuthGrantItem {
  id: string;
  client_id: string;
  client_name: string;
  client_kind: string;
  scopes: string[];
  boundary_kind: string;
  project_id?: string;
  created_at: string;
  last_used_at?: string;
}

@customElement('scion-page-profile-connected-apps')
export class ScionPageProfileConnectedApps extends LitElement {
  @property({ type: Object })
  pageData: PageData | null = null;

  @state()
  private loading = true;

  @state()
  private grants: OAuthGrantItem[] = [];

  @state()
  private projectNames = new Map<string, string>();

  @state()
  private revokingId: string | null = null;

  @state()
  private errorMessage: string | null = null;

  static override styles = css`
    :host {
      display: block;
    }

    .page-header {
      margin-bottom: 1.5rem;
    }

    .page-header h1 {
      font-size: 1.5rem;
      font-weight: 700;
      color: var(--scion-text);
      margin: 0 0 0.25rem 0;
    }

    .page-header p {
      color: var(--scion-text-muted);
      font-size: 0.875rem;
      margin: 0;
    }

    .error-banner {
      margin-bottom: 1rem;
    }

    .loading-state,
    .empty-state {
      display: flex;
      flex-direction: column;
      align-items: center;
      justify-content: center;
      text-align: center;
      gap: 0.5rem;
      padding: 2.5rem 1.5rem;
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-lg);
      color: var(--scion-text-muted);
    }

    .empty-state sl-icon {
      font-size: 2rem;
    }

    .empty-state h2 {
      margin: 0.25rem 0 0 0;
      font-size: 1rem;
      font-weight: 600;
      color: var(--scion-text);
    }

    .empty-state p {
      margin: 0;
      font-size: 0.875rem;
    }

    .grant-list {
      display: flex;
      flex-direction: column;
      gap: 0.875rem;
    }

    .grant-card {
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-lg);
      padding: 1rem 1.25rem;
    }

    .grant-top {
      display: flex;
      align-items: flex-start;
      justify-content: space-between;
      gap: 1rem;
      flex-wrap: wrap;
    }

    .grant-title-row {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      flex-wrap: wrap;
    }

    .grant-name {
      font-size: 1rem;
      font-weight: 600;
      color: var(--scion-text);
    }

    .grant-client-id {
      font-family: var(--scion-font-mono);
      font-size: 0.75rem;
      color: var(--scion-text-muted);
      margin-top: 0.25rem;
      word-break: break-all;
    }

    .grant-meta {
      display: flex;
      flex-wrap: wrap;
      gap: 1rem;
      margin-top: 0.75rem;
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
    }

    .meta-item {
      display: inline-flex;
      align-items: center;
      gap: 0.375rem;
    }

    .scope-tags {
      display: flex;
      flex-wrap: wrap;
      gap: 0.375rem;
      margin-top: 0.75rem;
    }
  `;

  override connectedCallback(): void {
    super.connectedCallback();
    void this.loadGrants();
  }

  private async loadGrants(): Promise<void> {
    this.loading = true;
    this.errorMessage = null;

    try {
      const [grantsResp, projectsResp] = await Promise.all([
        apiFetch('/api/v1/users/me/oauth-grants'),
        apiFetch('/api/v1/projects').catch(() => null),
      ]);

      if (!grantsResp.ok) {
        this.errorMessage = `Failed to load connected MCP apps (HTTP ${grantsResp.status}).`;
        this.grants = [];
        this.loading = false;
        return;
      }

      const body = (await grantsResp.json()) as { grants?: OAuthGrantItem[] };
      this.grants = Array.isArray(body?.grants) ? body.grants : [];

      if (projectsResp && projectsResp.ok) {
        const payload = (await projectsResp.json().catch(() => null)) as
          | { projects?: Project[] }
          | Project[]
          | null;
        const list = Array.isArray(payload) ? payload : payload?.projects || [];
        const names = new Map<string, string>();
        for (const p of list) {
          if (p.id && p.name) {
            names.set(p.id, p.name);
          }
        }
        this.projectNames = names;
      }
    } catch {
      this.errorMessage = 'Network error while loading connected MCP apps.';
      this.grants = [];
    } finally {
      this.loading = false;
    }
  }

  private async revokeGrant(grant: OAuthGrantItem): Promise<void> {
    if (this.revokingId) return;
    this.revokingId = grant.id;
    this.errorMessage = null;

    try {
      const resp = await apiFetch(`/api/v1/users/me/oauth-grants/${encodeURIComponent(grant.id)}`, {
        method: 'DELETE',
      });
      if (!resp.ok && resp.status !== 204) {
        this.errorMessage = `Failed to revoke "${grant.client_name}" (HTTP ${resp.status}).`;
        return;
      }
      this.grants = this.grants.filter((g) => g.id !== grant.id);
    } catch {
      this.errorMessage = `Network error while revoking "${grant.client_name}".`;
    } finally {
      this.revokingId = null;
    }
  }

  private formatBoundary(grant: OAuthGrantItem): string {
    if (grant.boundary_kind === 'project') {
      const projName = grant.project_id
        ? this.projectNames.get(grant.project_id) || grant.project_id
        : 'Single project';
      return `Project: ${projName}`;
    }
    return 'All projects (Hub)';
  }

  private formatTimestamp(iso?: string): string {
    if (!iso) return 'Never';
    const d = new Date(iso);
    if (Number.isNaN(d.getTime())) return iso;
    return d.toLocaleString();
  }

  override render() {
    return html`
      <div class="page-header">
        <h1>Connected MCP Apps</h1>
        <p>
          MCP clients you have authorized via OAuth 2.1. Revoking an app immediately invalidates its
          access and refresh tokens.
        </p>
      </div>

      ${this.errorMessage
        ? html`
            <sl-alert class="error-banner" variant="danger" open>
              <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
              ${this.errorMessage}
            </sl-alert>
          `
        : nothing}
      ${this.loading
        ? html`
            <div class="loading-state">
              <sl-spinner></sl-spinner>
              <span>Loading connected MCP apps...</span>
            </div>
          `
        : this.grants.length === 0
          ? html`
              <div class="empty-state" data-empty-grants>
                <sl-icon name="plug"></sl-icon>
                <h2>No connected MCP apps</h2>
                <p>Applications you authorize through MCP OAuth will appear here.</p>
              </div>
            `
          : html`
              <div class="grant-list" data-grant-list>
                ${this.grants.map((grant) => {
                  const badge = clientKindBadge(grant.client_kind);
                  const isRevoking = this.revokingId === grant.id;
                  return html`
                    <div class="grant-card" data-grant-id=${grant.id}>
                      <div class="grant-top">
                        <div>
                          <div class="grant-title-row">
                            <span class="grant-name">${grant.client_name}</span>
                            <sl-badge variant=${badge.variant}>${badge.label}</sl-badge>
                          </div>
                          <div class="grant-client-id">${grant.client_id}</div>
                        </div>
                        <sl-button
                          variant="danger"
                          size="small"
                          outline
                          ?loading=${isRevoking}
                          ?disabled=${this.revokingId !== null}
                          @click=${() => void this.revokeGrant(grant)}
                          data-revoke-grant=${grant.id}
                        >
                          <sl-icon slot="prefix" name="trash"></sl-icon>
                          Revoke
                        </sl-button>
                      </div>

                      <div class="scope-tags">
                        ${grant.scopes.map(
                          (s) => html` <sl-tag size="small" title=${scopeSummary(s)}>${s}</sl-tag> `
                        )}
                      </div>

                      <div class="grant-meta">
                        <span class="meta-item">
                          <sl-icon
                            name=${grant.boundary_kind === 'project' ? 'folder' : 'globe'}
                          ></sl-icon>
                          ${this.formatBoundary(grant)}
                        </span>
                        <span class="meta-item">
                          Authorized: ${this.formatTimestamp(grant.created_at)}
                        </span>
                        <span class="meta-item">
                          Last used: ${this.formatTimestamp(grant.last_used_at)}
                        </span>
                      </div>
                    </div>
                  `;
                })}
              </div>
            `}
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-page-profile-connected-apps': ScionPageProfileConnectedApps;
  }
}
