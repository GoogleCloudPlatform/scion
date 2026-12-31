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
 * Shows sanitized Hub MCP connection info ("Connect an MCP client") from
 * GET /api/v1/mcp/connection-info, and when OAuth 2.1 is enabled lists
 * authorized MCP clients via GET /api/v1/users/me/oauth-grants with
 * revocation via DELETE /api/v1/users/me/oauth-grants/{id}.
 */

import { LitElement, html, css, nothing } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';
import { apiFetch } from '../../client/api.js';
import type { PageData, Project } from '../../shared/types.js';
import { copyToClipboard, showCopyFailedToast } from '../../utils/clipboard.js';
import { formatInstantWithZone } from '../../utils/time.js';
import { clientKindBadge, scopeSummary } from './oauth-consent.js';

export interface MCPConnectionInfo {
  enabled: boolean;
  oauth_enabled: boolean;
  endpoint?: string;
  listener_enabled?: boolean;
}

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
  private connectionInfo: MCPConnectionInfo | null = null;

  @state()
  private grants: OAuthGrantItem[] = [];

  @state()
  private projectNames = new Map<string, string>();

  @state()
  private revokingId: string | null = null;

  @state()
  private errorMessage: string | null = null;

  @state()
  private copiedKey: string | null = null;

  private copiedTimer: ReturnType<typeof setTimeout> | null = null;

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

    .connect-card {
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-lg);
      padding: 1.25rem;
      margin-bottom: 1.5rem;
    }

    .section-heading {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 0.75rem;
      flex-wrap: wrap;
      margin: 0 0 0.375rem 0;
    }

    .section-heading h2 {
      font-size: 1.125rem;
      font-weight: 600;
      color: var(--scion-text);
      margin: 0;
    }

    .section-subtitle {
      font-size: 0.875rem;
      color: var(--scion-text-muted);
      margin: 0 0 1rem 0;
    }

    .connect-field {
      margin-bottom: 1rem;
    }

    .connect-field-label {
      font-size: 0.75rem;
      font-weight: 600;
      text-transform: uppercase;
      letter-spacing: 0.04em;
      color: var(--scion-text-muted);
      margin-bottom: 0.375rem;
    }

    .endpoint-row {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      flex-wrap: wrap;
    }

    .endpoint-value {
      flex: 1 1 16rem;
      min-width: 0;
      padding: 0.5rem 0.75rem;
      background: var(--scion-bg-subtle);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      font-family: var(--scion-font-mono);
      font-size: 0.8125rem;
      color: var(--scion-text);
      word-break: break-all;
    }

    .auth-badges {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      flex-wrap: wrap;
      margin-bottom: 0.5rem;
    }

    .auth-note {
      font-size: 0.875rem;
      color: var(--scion-text-muted);
      margin: 0;
      line-height: 1.5;
    }

    .auth-note a {
      color: var(--scion-primary);
      text-decoration: none;
    }

    .auth-note a:hover {
      text-decoration: underline;
    }

    .setup-steps {
      margin-top: 1rem;
      padding-top: 1rem;
      border-top: 1px solid var(--scion-border);
    }

    .snippet-wrap {
      position: relative;
      margin-top: 0.5rem;
    }

    .snippet-header {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 0.5rem;
      margin-bottom: 0.375rem;
    }

    .snippet-caption {
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
    }

    .snippet-code {
      margin: 0;
      padding: 0.75rem 1rem;
      background: var(--scion-bg-subtle);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      font-family: var(--scion-font-mono);
      font-size: 0.8125rem;
      color: var(--scion-text);
      overflow-x: auto;
      white-space: pre;
      line-height: 1.5;
    }

    .snippet-hint {
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
      margin: 0.5rem 0 0 0;
    }

    .grants-section-title {
      font-size: 1.125rem;
      font-weight: 600;
      color: var(--scion-text);
      margin: 0 0 0.75rem 0;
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

    .empty-state > sl-icon {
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
      max-width: 34rem;
      line-height: 1.5;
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
    void this.loadPageData();
  }

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    if (this.copiedTimer !== null) {
      clearTimeout(this.copiedTimer);
      this.copiedTimer = null;
    }
  }

  private async copyValue(text: string, key: string): Promise<void> {
    const ok = await copyToClipboard(text);
    if (!ok) {
      showCopyFailedToast();
      return;
    }
    this.copiedKey = key;
    if (this.copiedTimer !== null) {
      clearTimeout(this.copiedTimer);
    }
    this.copiedTimer = setTimeout(() => {
      this.copiedKey = null;
      this.copiedTimer = null;
    }, 2000);
  }

  private async loadPageData(): Promise<void> {
    this.loading = true;
    this.errorMessage = null;

    try {
      const infoResp = await apiFetch('/api/v1/mcp/connection-info');
      if (!infoResp.ok) {
        this.errorMessage = `Failed to load MCP connection details (HTTP ${infoResp.status}).`;
        this.connectionInfo = null;
        this.grants = [];
        return;
      }

      const info = (await infoResp.json()) as MCPConnectionInfo;
      this.connectionInfo = {
        enabled: Boolean(info?.enabled),
        oauth_enabled: Boolean(info?.oauth_enabled),
        endpoint: typeof info?.endpoint === 'string' ? info.endpoint : '',
        listener_enabled: Boolean(info?.listener_enabled),
      };

      if (!this.connectionInfo.enabled || !this.connectionInfo.oauth_enabled) {
        this.grants = [];
        return;
      }

      const [grantsResp, projectsResp] = await Promise.all([
        apiFetch('/api/v1/users/me/oauth-grants'),
        apiFetch('/api/v1/projects').catch(() => null),
      ]);

      if (!grantsResp.ok) {
        this.errorMessage = `Failed to load connected MCP apps (HTTP ${grantsResp.status}).`;
        this.grants = [];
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
    return formatInstantWithZone(iso) || iso;
  }

  private buildClaudeCodeSnippet(endpoint: string, oauthEnabled: boolean): string {
    if (oauthEnabled) {
      return `claude mcp add --transport http scion ${endpoint}`;
    }
    return `claude mcp add --transport http scion ${endpoint} --header "Authorization: Bearer \${SCION_MCP_TOKEN}"`;
  }

  private buildOpenCodeSnippet(endpoint: string, oauthEnabled: boolean): string {
    if (oauthEnabled) {
      return JSON.stringify(
        {
          mcp: {
            scion: {
              type: 'remote',
              url: endpoint,
              oauth: {},
            },
          },
        },
        null,
        2
      );
    }
    return JSON.stringify(
      {
        mcp: {
          scion: {
            type: 'remote',
            url: endpoint,
            headers: {
              Authorization: 'Bearer {env:SCION_MCP_TOKEN}',
            },
          },
        },
      },
      null,
      2
    );
  }

  private buildGenericSnippet(endpoint: string, oauthEnabled: boolean): string {
    if (oauthEnabled) {
      return JSON.stringify(
        {
          mcpServers: {
            scion: {
              type: 'http',
              url: endpoint,
            },
          },
        },
        null,
        2
      );
    }
    return JSON.stringify(
      {
        mcpServers: {
          scion: {
            type: 'http',
            url: endpoint,
            headers: {
              Authorization: 'Bearer ${SCION_MCP_TOKEN}',
            },
          },
        },
      },
      null,
      2
    );
  }

  private renderCopyButton(text: string, key: string, testAttr: string) {
    const copied = this.copiedKey === key;
    return html`
      <sl-button
        size="small"
        variant="default"
        data-copy-mcp=${testAttr}
        @click=${() => void this.copyValue(text, key)}
      >
        <sl-icon slot="prefix" name=${copied ? 'clipboard-check' : 'clipboard'}></sl-icon>
        ${copied ? 'Copied' : 'Copy'}
      </sl-button>
    `;
  }

  private renderConnectSection(info: MCPConnectionInfo) {
    const endpoint = info.endpoint || '';
    const oauthEnabled = info.oauth_enabled;

    const claudeSnippet = endpoint ? this.buildClaudeCodeSnippet(endpoint, oauthEnabled) : '';
    const openCodeSnippet = endpoint ? this.buildOpenCodeSnippet(endpoint, oauthEnabled) : '';
    const genericSnippet = endpoint ? this.buildGenericSnippet(endpoint, oauthEnabled) : '';

    return html`
      <section class="connect-card" data-mcp-connect-section>
        <div class="section-heading">
          <h2>Connect an MCP client</h2>
          <sl-badge variant="success">MCP Enabled</sl-badge>
        </div>
        <p class="section-subtitle">
          Connect external MCP clients (such as Claude Code, OpenCode, or any Streamable HTTP MCP
          client) to message Scion agents on this Hub.
        </p>

        <div class="connect-field" data-mcp-endpoint-row>
          <div class="connect-field-label">MCP Endpoint (Streamable HTTP)</div>
          ${endpoint
            ? html`
                <div class="endpoint-row">
                  <div class="endpoint-value" data-mcp-endpoint-url>${endpoint}</div>
                  ${this.renderCopyButton(endpoint, 'endpoint', 'endpoint')}
                </div>
              `
            : html`
                <sl-alert variant="warning" open data-mcp-endpoint-unset>
                  <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                  The Hub's public MCP endpoint URL (<code>server.mcp.public_url</code>) is not
                  configured yet.
                  ${info.listener_enabled
                    ? 'Ask a Hub administrator to set Public URL under Admin → Server Config → MCP Server.'
                    : 'Ask a Hub administrator to enable the MCP listener or standalone service and set Public URL under Admin → Server Config → MCP Server.'}
                </sl-alert>
              `}
        </div>

        <div class="connect-field" data-mcp-auth-section>
          <div class="connect-field-label">Authentication</div>
          ${oauthEnabled
            ? html`
                <div class="auth-badges">
                  <sl-badge variant="success" data-mcp-auth-oauth-badge>OAuth 2.1</sl-badge>
                  <sl-badge variant="neutral">Personal Access Token (optional)</sl-badge>
                </div>
                <p class="auth-note">
                  OAuth 2.1 is enabled. OAuth-capable clients automatically discover this Hub's
                  authorization metadata and open your browser to approve access. For headless or
                  scripted clients, you can also authenticate with a
                  <a href="/profile/tokens">Personal Access Token</a>.
                </p>
              `
            : html`
                <div class="auth-badges">
                  <sl-badge variant="neutral" data-mcp-auth-oauth-disabled-badge
                    >OAuth 2.1 disabled</sl-badge
                  >
                  <sl-badge variant="primary">Personal Access Token</sl-badge>
                </div>
                <p class="auth-note">
                  OAuth 2.1 is not enabled on this
                  Hub${endpoint
                    ? html` (the <code>hub.mcp_oauth</code> experiment is off)`
                    : html` (requires <code>hub.mcp_oauth</code> and a configured Public URL)`}.
                  Authenticate clients with a
                  <a href="/profile/tokens">Personal Access Token</a> passed in the
                  <code>Authorization: Bearer</code> header.
                </p>
              `}
        </div>

        ${endpoint
          ? html`
              <div class="setup-steps" data-mcp-setup-steps>
                <div class="connect-field-label">Client Setup</div>
                <sl-tab-group>
                  <sl-tab slot="nav" panel="claude-code">Claude Code</sl-tab>
                  <sl-tab slot="nav" panel="opencode">OpenCode</sl-tab>
                  <sl-tab slot="nav" panel="generic">Generic MCP Client</sl-tab>

                  <sl-tab-panel name="claude-code">
                    <div class="snippet-wrap">
                      <div class="snippet-header">
                        <span class="snippet-caption">Run in your terminal</span>
                        ${this.renderCopyButton(claudeSnippet, 'claude-code', 'claude-code')}
                      </div>
                      <pre
                        class="snippet-code"
                        data-mcp-snippet="claude-code"
                      ><code>${claudeSnippet}</code></pre>
                      <p class="snippet-hint">
                        ${oauthEnabled
                          ? 'After adding the server, run /mcp in Claude Code to complete OAuth sign-in.'
                          : 'Set SCION_MCP_TOKEN in your environment to a Personal Access Token before starting Claude Code.'}
                      </p>
                    </div>
                  </sl-tab-panel>

                  <sl-tab-panel name="opencode">
                    <div class="snippet-wrap">
                      <div class="snippet-header">
                        <span class="snippet-caption">Add to opencode.json</span>
                        ${this.renderCopyButton(openCodeSnippet, 'opencode', 'opencode')}
                      </div>
                      <pre
                        class="snippet-code"
                        data-mcp-snippet="opencode"
                      ><code>${openCodeSnippet}</code></pre>
                      <p class="snippet-hint">
                        ${oauthEnabled
                          ? 'OpenCode will prompt you to authorize via OAuth on first connect.'
                          : 'Set SCION_MCP_TOKEN in your environment to a Personal Access Token.'}
                      </p>
                    </div>
                  </sl-tab-panel>

                  <sl-tab-panel name="generic">
                    <div class="snippet-wrap">
                      <div class="snippet-header">
                        <span class="snippet-caption">Streamable HTTP MCP configuration</span>
                        ${this.renderCopyButton(genericSnippet, 'generic', 'generic')}
                      </div>
                      <pre
                        class="snippet-code"
                        data-mcp-snippet="generic"
                      ><code>${genericSnippet}</code></pre>
                      <p class="snippet-hint">
                        ${oauthEnabled
                          ? 'Point any Streamable HTTP MCP client at the endpoint above; OAuth 2.1 metadata is discovered automatically.'
                          : 'Pass your Personal Access Token in the Authorization: Bearer header via an environment variable.'}
                      </p>
                    </div>
                  </sl-tab-panel>
                </sl-tab-group>
              </div>
            `
          : nothing}
      </section>
    `;
  }

  private renderGrantsSection(info: MCPConnectionInfo) {
    if (!info.oauth_enabled) {
      return html`
        <div class="empty-state" data-oauth-disabled-note>
          <sl-icon name="shield-lock"></sl-icon>
          <h2>OAuth 2.1 app grants are unavailable</h2>
          <p>
            Authorized OAuth apps appear here when <code>hub.mcp_oauth</code> and a public MCP URL
            are enabled on this Hub.
          </p>
        </div>
      `;
    }

    return html`
      <h2 class="grants-section-title">Authorized OAuth Apps</h2>
      ${this.grants.length === 0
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

  override render() {
    return html`
      <div class="page-header">
        <h1>Connected MCP Apps</h1>
        <p>
          Connect external MCP clients to this Hub and manage applications you have authorized via
          OAuth 2.1.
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
              <span>Loading MCP connection details...</span>
            </div>
          `
        : this.connectionInfo && !this.connectionInfo.enabled
          ? html`
              <div class="empty-state" data-mcp-disabled-state>
                <sl-icon name="plug"></sl-icon>
                <h2>MCP Server is Disabled</h2>
                <p>
                  This Hub's MCP server is currently turned off. A Hub administrator can enable it
                  by turning on the <code>hub.mcp_server</code> experiment in Admin → Operations
                  Settings → Experiments and configuring <code>server.mcp</code> in Admin → Server
                  Config.
                </p>
              </div>
            `
          : this.connectionInfo
            ? html`
                ${this.renderConnectSection(this.connectionInfo)}
                ${this.renderGrantsSection(this.connectionInfo)}
              `
            : nothing}
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-page-profile-connected-apps': ScionPageProfileConnectedApps;
  }
}
