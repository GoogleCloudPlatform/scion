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
 * Structured editor for per-agent MCP server configurations (`config.mcp_servers`).
 *
 * Shared by Agent Create and Agent Edit via `<scion-agent-config-form>`.
 * Supports per-server add, edit, remove, and enable/disable across all three
 * transports (`stdio`, `sse`, `streamable-http`).
 */

import { LitElement, html, css, nothing } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';
import { repeat } from 'lit/directives/repeat.js';
import type {
  AgentMCPServerConfig,
  CapabilityField,
  HarnessAdvancedCapabilities,
  MCPScope,
  MCPTransport,
} from '../../shared/types.js';
import type { EnvEntry } from './env-editor.js';
import './env-editor.js';

export interface MCPServersChangeDetail {
  servers: Record<string, AgentMCPServerConfig>;
  valid: boolean;
  errors: string[];
}

export interface MCPServerDraftRow {
  id: string;
  name: string;
  enabled: boolean;
  transport: MCPTransport;
  command: string;
  argsText: string;
  url: string;
  env: EnvEntry[];
  headers: EnvEntry[];
  scope: '' | MCPScope;
}

const VALID_MCP_NAME_RE = /^[a-zA-Z0-9]([a-zA-Z0-9_-]*[a-zA-Z0-9])?$/;
const VALID_TRANSPORTS: ReadonlySet<string> = new Set(['stdio', 'sse', 'streamable-http']);

/** Mirrors Go `api.isValidMCPName`. */
export function isValidMCPServerName(name: string): boolean {
  return VALID_MCP_NAME_RE.test(name);
}

function normalizeTransport(t: string | undefined): MCPTransport {
  if (t === 'sse' || t === 'streamable-http') return t;
  return 'stdio';
}

function normalizeScope(s: string | undefined): '' | MCPScope {
  if (s === 'global' || s === 'project') return s;
  return '';
}

function recordToEntries(rec: Record<string, string> | undefined): EnvEntry[] {
  if (!rec) return [];
  return Object.entries(rec).map(([key, value]) => ({ key, value }));
}

function entriesToRecord(entries: ReadonlyArray<EnvEntry>): Record<string, string> | undefined {
  const out: Record<string, string> = {};
  let count = 0;
  for (const e of entries) {
    const k = e.key.trim();
    if (!k) continue;
    out[k] = e.value;
    count++;
  }
  return count > 0 ? out : undefined;
}

function parseArgsText(text: string): string[] | undefined {
  const args = text.split(/\r?\n/).filter((line) => line.length > 0);
  return args.length > 0 ? args : undefined;
}

let nextRowId = 1;
function allocRowId(): string {
  return `mcp-row-${nextRowId++}`;
}

export function serversToDraftRows(
  servers: Record<string, AgentMCPServerConfig> | undefined
): MCPServerDraftRow[] {
  if (!servers) return [];
  return Object.entries(servers).map(([name, srv]) => ({
    id: allocRowId(),
    name,
    enabled: !srv.disabled,
    transport: normalizeTransport(srv.transport),
    command: srv.command ?? '',
    argsText: (srv.args ?? []).join('\n'),
    url: srv.url ?? '',
    env: recordToEntries(srv.env),
    headers: recordToEntries(srv.headers),
    scope: normalizeScope(srv.scope),
  }));
}

export function validateMCPServerRows(rows: ReadonlyArray<MCPServerDraftRow>): {
  rowErrors: Map<string, string[]>;
  errors: string[];
} {
  const rowErrors = new Map<string, string[]>();
  const errors: string[] = [];
  const nameCounts = new Map<string, number>();

  for (const row of rows) {
    const name = row.name.trim();
    if (name) {
      nameCounts.set(name, (nameCounts.get(name) ?? 0) + 1);
    }
  }

  rows.forEach((row, idx) => {
    const errs: string[] = [];
    const name = row.name.trim();
    const label = name ? `MCP server "${name}"` : `MCP server #${idx + 1}`;

    if (!name) {
      errs.push('Server name is required.');
    } else if (!isValidMCPServerName(name)) {
      errs.push('Name must be alphanumeric with optional interior hyphens or underscores.');
    } else if ((nameCounts.get(name) ?? 0) > 1) {
      errs.push(`Duplicate server name "${name}".`);
    }

    if (!VALID_TRANSPORTS.has(row.transport)) {
      errs.push('Transport must be stdio, sse, or streamable-http.');
    } else if (row.transport === 'stdio') {
      if (!row.command.trim()) {
        errs.push('Command is required for stdio transport.');
      }
    } else {
      if (!row.url.trim()) {
        errs.push(`URL is required for ${row.transport} transport.`);
      }
    }

    if (errs.length > 0) {
      rowErrors.set(row.id, errs);
      for (const e of errs) {
        errors.push(`${label}: ${e}`);
      }
    }
  });

  return { rowErrors, errors };
}

export function draftRowsToServers(
  rows: ReadonlyArray<MCPServerDraftRow>
): Record<string, AgentMCPServerConfig> {
  const out: Record<string, AgentMCPServerConfig> = {};
  for (const row of rows) {
    const name = row.name.trim();
    if (!name) continue;
    const cfg: AgentMCPServerConfig = {
      transport: row.transport,
    };
    if (row.transport === 'stdio') {
      const cmd = row.command.trim();
      if (cmd) cfg.command = cmd;
      const args = parseArgsText(row.argsText);
      if (args) cfg.args = args;
      const env = entriesToRecord(row.env);
      if (env) cfg.env = env;
    } else {
      const url = row.url.trim();
      if (url) cfg.url = url;
      const headers = entriesToRecord(row.headers);
      if (headers) cfg.headers = headers;
    }
    if (row.scope) {
      cfg.scope = row.scope;
    }
    if (!row.enabled) {
      cfg.disabled = true;
    }
    out[name] = cfg;
  }
  return out;
}

@customElement('scion-mcp-servers-editor')
export class ScionMcpServersEditor extends LitElement {
  @property({ attribute: false })
  servers: Record<string, AgentMCPServerConfig> = {};

  @property({ type: Boolean })
  disabled = false;

  @property({ type: Boolean })
  readOnly = false;

  @property({ type: Boolean })
  envVisible = true;

  @property({ attribute: false })
  mcpCapabilities: HarnessAdvancedCapabilities['mcp'] | null = null;

  @state()
  private rows: MCPServerDraftRow[] = [];

  private lastEmittedServers: Record<string, AgentMCPServerConfig> | null = null;

  static override styles = css`
    :host {
      display: block;
    }

    .intro-note {
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
      margin-bottom: 0.75rem;
      line-height: 1.4;
    }

    .readonly-banner {
      padding: 0.625rem 0.75rem;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-border);
      background: var(--scion-bg-subtle);
      color: var(--scion-text-secondary);
      font-size: 0.8125rem;
      margin-bottom: 0.75rem;
    }

    .server-list {
      display: flex;
      flex-direction: column;
      gap: 0.75rem;
    }

    .server-card {
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      background: var(--scion-surface);
      padding: 0.875rem;
      transition: opacity 150ms ease;
    }

    .server-card.is-disabled {
      opacity: 0.72;
      background: var(--scion-bg-subtle);
    }

    .server-card.has-error {
      border-color: var(--scion-error-border);
    }

    .server-header {
      display: grid;
      grid-template-columns: auto 1fr 180px auto;
      gap: 0.75rem;
      align-items: end;
      margin-bottom: 0.75rem;
    }

    @media (max-width: 640px) {
      .server-header {
        grid-template-columns: 1fr;
        align-items: stretch;
      }
    }

    .enable-cell {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      padding-bottom: 0.375rem;
    }

    .remove-cell {
      display: flex;
      align-items: center;
      padding-bottom: 0.125rem;
    }

    .server-body {
      display: flex;
      flex-direction: column;
      gap: 0.75rem;
    }

    .field-row {
      display: grid;
      grid-template-columns: 1fr 180px;
      gap: 0.75rem;
      align-items: start;
    }

    @media (max-width: 640px) {
      .field-row {
        grid-template-columns: 1fr;
      }
    }

    .sub-section {
      display: flex;
      flex-direction: column;
      gap: 0.375rem;
    }

    .sub-label {
      font-size: 0.75rem;
      font-weight: 600;
      color: var(--scion-text-secondary);
    }

    .sub-hint {
      font-size: 0.75rem;
      color: var(--scion-text-muted);
    }

    .kv-header,
    .kv-row {
      display: grid;
      grid-template-columns: 1fr 1fr 36px;
      gap: 0.5rem;
      align-items: center;
    }

    .kv-header {
      font-size: 0.75rem;
      font-weight: 600;
      color: var(--scion-text-muted);
      text-transform: uppercase;
      letter-spacing: 0.04em;
    }

    .kv-readonly {
      font-family: var(--scion-font-mono);
      font-size: 0.8125rem;
      color: var(--scion-text-secondary);
      display: flex;
      flex-direction: column;
      gap: 0.25rem;
    }

    .kv-hidden {
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
      font-style: italic;
    }

    .cap-warning {
      display: flex;
      align-items: center;
      gap: 0.375rem;
      font-size: 0.75rem;
      color: var(--scion-warning-text);
      background: var(--scion-warning-bg);
      border: 1px solid var(--scion-warning-border);
      border-radius: var(--scion-radius-sm);
      padding: 0.375rem 0.5rem;
    }

    .row-errors {
      margin-top: 0.5rem;
      padding: 0.5rem 0.625rem;
      border-radius: var(--scion-radius-sm);
      background: var(--scion-error-bg);
      border: 1px solid var(--scion-error-border);
      color: var(--scion-error-text);
      font-size: 0.8125rem;
      display: flex;
      flex-direction: column;
      gap: 0.25rem;
    }

    .empty-state {
      padding: 1rem;
      border: 1px dashed var(--scion-border);
      border-radius: var(--scion-radius);
      color: var(--scion-text-muted);
      font-size: 0.875rem;
      text-align: center;
    }

    .add-server-btn {
      margin-top: 0.75rem;
    }
  `;

  override willUpdate(changed: Map<string, unknown>): void {
    super.willUpdate(changed);
    if (changed.has('servers') && this.servers !== this.lastEmittedServers) {
      this.rows = serversToDraftRows(this.servers);
    }
  }

  /** Returns current validation error messages across all rows. */
  validate(): string[] {
    return validateMCPServerRows(this.rows).errors;
  }

  private get effectiveReadOnly(): boolean {
    return this.readOnly || this.disabled || !this.envVisible;
  }

  private emitChange(): void {
    const { errors } = validateMCPServerRows(this.rows);
    const servers = draftRowsToServers(this.rows);
    this.lastEmittedServers = servers;
    this.dispatchEvent(
      new CustomEvent<MCPServersChangeDetail>('mcp-servers-change', {
        detail: {
          servers,
          valid: errors.length === 0,
          errors,
        },
        bubbles: true,
        composed: true,
      })
    );
  }

  private updateRow(id: string, patch: Partial<MCPServerDraftRow>): void {
    this.rows = this.rows.map((r) => (r.id === id ? { ...r, ...patch } : r));
    this.emitChange();
  }

  private addServer(): void {
    this.rows = [
      ...this.rows,
      {
        id: allocRowId(),
        name: '',
        enabled: true,
        transport: 'stdio',
        command: '',
        argsText: '',
        url: '',
        env: [],
        headers: [],
        scope: '',
      },
    ];
    this.emitChange();
  }

  private removeServer(id: string): void {
    this.rows = this.rows.filter((r) => r.id !== id);
    this.emitChange();
  }

  private addHeaderRow(rowId: string): void {
    const row = this.rows.find((r) => r.id === rowId);
    if (!row) return;
    this.updateRow(rowId, { headers: [...row.headers, { key: '', value: '' }] });
  }

  private updateHeaderRow(
    rowId: string,
    index: number,
    field: 'key' | 'value',
    value: string
  ): void {
    const row = this.rows.find((r) => r.id === rowId);
    if (!row) return;
    const headers = row.headers.map((h, i) => (i === index ? { ...h, [field]: value } : h));
    this.updateRow(rowId, { headers });
  }

  private removeHeaderRow(rowId: string, index: number): void {
    const row = this.rows.find((r) => r.id === rowId);
    if (!row) return;
    this.updateRow(rowId, { headers: row.headers.filter((_, i) => i !== index) });
  }

  private transportCapability(transport: MCPTransport): CapabilityField | undefined {
    const caps = this.mcpCapabilities;
    if (!caps) return undefined;
    switch (transport) {
      case 'stdio':
        return caps.stdio;
      case 'sse':
        return caps.sse;
      case 'streamable-http':
        return caps.streamable_http;
    }
  }

  private renderHeadersSection(row: MCPServerDraftRow, isReadOnly: boolean) {
    if (!this.envVisible) {
      return html`
        <div class="sub-section">
          <span class="sub-label">Headers</span>
          <div class="kv-hidden" data-testid="mcp-headers-hidden">Headers are hidden from you.</div>
        </div>
      `;
    }
    if (isReadOnly) {
      return html`
        <div class="sub-section">
          <span class="sub-label">Headers</span>
          <div class="kv-readonly">
            ${row.headers.length === 0
              ? html`<span class="sub-hint">No headers configured.</span>`
              : row.headers.map((h) => html`<div><code>${h.key}</code>: ${h.value}</div>`)}
          </div>
        </div>
      `;
    }
    return html`
      <div class="sub-section">
        <span class="sub-label">Headers</span>
        <span class="sub-hint">Values support \${VAR_NAME} interpolation.</span>
        ${row.headers.length > 0
          ? html`
              <div class="kv-header">
                <span>Header</span>
                <span>Value</span>
                <span></span>
              </div>
              ${row.headers.map(
                (h, idx) => html`
                  <div class="kv-row">
                    <sl-input
                      size="small"
                      placeholder="Authorization"
                      .value=${h.key}
                      @sl-input=${(e: Event) =>
                        this.updateHeaderRow(
                          row.id,
                          idx,
                          'key',
                          (e.target as HTMLElement & { value: string }).value
                        )}
                    ></sl-input>
                    <sl-input
                      size="small"
                      placeholder="Bearer \${API_TOKEN}"
                      .value=${h.value}
                      @sl-input=${(e: Event) =>
                        this.updateHeaderRow(
                          row.id,
                          idx,
                          'value',
                          (e.target as HTMLElement & { value: string }).value
                        )}
                    ></sl-input>
                    <sl-icon-button
                      name="x-lg"
                      label="Remove header"
                      @click=${() => this.removeHeaderRow(row.id, idx)}
                    ></sl-icon-button>
                  </div>
                `
              )}
            `
          : nothing}
        <div>
          <sl-button
            size="small"
            variant="default"
            data-testid="mcp-add-header"
            @click=${() => this.addHeaderRow(row.id)}
          >
            <sl-icon slot="prefix" name="plus-lg"></sl-icon>
            Add Header
          </sl-button>
        </div>
      </div>
    `;
  }

  private renderEnvSection(row: MCPServerDraftRow, isReadOnly: boolean) {
    if (!this.envVisible) {
      return html`
        <div class="sub-section">
          <span class="sub-label">Environment Variables</span>
          <div class="kv-hidden" data-testid="mcp-env-hidden">
            Environment variables are hidden from you.
          </div>
        </div>
      `;
    }
    if (isReadOnly) {
      return html`
        <div class="sub-section">
          <span class="sub-label">Environment Variables</span>
          <div class="kv-readonly">
            ${row.env.length === 0
              ? html`<span class="sub-hint">No environment variables configured.</span>`
              : row.env.map((e) => html`<div><code>${e.key}</code>=${e.value}</div>`)}
          </div>
        </div>
      `;
    }
    return html`
      <div class="sub-section">
        <span class="sub-label">Environment Variables</span>
        <span class="sub-hint">Values support \${VAR_NAME} interpolation.</span>
        <scion-env-editor
          .entries=${row.env}
          @env-change=${(e: CustomEvent<{ entries: EnvEntry[] }>) => {
            e.stopPropagation();
            this.updateRow(row.id, { env: e.detail.entries });
          }}
        ></scion-env-editor>
      </div>
    `;
  }

  private renderRow(row: MCPServerDraftRow, errors: string[] | undefined) {
    const isReadOnly = this.effectiveReadOnly;
    const transportCap = this.transportCapability(row.transport);
    const projectScopeCap =
      row.scope === 'project' ? this.mcpCapabilities?.project_scope : undefined;

    return html`
      <div
        class="server-card ${row.enabled ? '' : 'is-disabled'} ${errors?.length ? 'has-error' : ''}"
        data-testid="mcp-server-row"
        data-server-name=${row.name}
      >
        <div class="server-header">
          <div class="enable-cell">
            <sl-switch
              size="small"
              data-field="enabled"
              .checked=${row.enabled}
              ?checked=${row.enabled}
              ?disabled=${isReadOnly}
              @sl-change=${(e: Event) => {
                const sw = e.target as HTMLElement & { checked: boolean };
                this.updateRow(row.id, { enabled: sw.checked });
              }}
              >Enabled</sl-switch
            >
            ${!row.enabled
              ? html`<sl-badge variant="neutral" data-testid="mcp-disabled-badge"
                  >Disabled</sl-badge
                >`
              : nothing}
          </div>

          <sl-input
            size="small"
            data-field="name"
            label="Server name"
            placeholder="e.g. github-mcp"
            .value=${row.name}
            ?disabled=${isReadOnly}
            @sl-input=${(e: Event) =>
              this.updateRow(row.id, {
                name: (e.target as HTMLElement & { value: string }).value,
              })}
          ></sl-input>

          <sl-select
            size="small"
            data-field="transport"
            label="Transport"
            hoist
            .value=${row.transport}
            ?disabled=${isReadOnly}
            @sl-change=${(e: Event) => {
              const val = (e.target as HTMLElement & { value: string }).value;
              this.updateRow(row.id, { transport: normalizeTransport(val) });
            }}
          >
            <sl-option value="stdio">stdio</sl-option>
            <sl-option value="sse">sse</sl-option>
            <sl-option value="streamable-http">streamable-http</sl-option>
          </sl-select>

          <div class="remove-cell">
            ${!isReadOnly
              ? html`
                  <sl-icon-button
                    name="trash"
                    label="Remove MCP server"
                    data-testid="mcp-remove-server"
                    @click=${() => this.removeServer(row.id)}
                  ></sl-icon-button>
                `
              : nothing}
          </div>
        </div>

        ${transportCap?.support === 'no'
          ? html`
              <div class="cap-warning" data-testid="mcp-transport-cap-warning">
                <sl-icon name="exclamation-triangle"></sl-icon>
                <span>
                  ${transportCap.reason ||
                  `This harness does not support the ${row.transport} MCP transport.`}
                </span>
              </div>
            `
          : nothing}

        <div class="server-body">
          ${row.transport === 'stdio'
            ? html`
                <div class="field-row">
                  <sl-input
                    size="small"
                    data-field="command"
                    label="Command"
                    placeholder="e.g. npx"
                    .value=${row.command}
                    ?disabled=${isReadOnly}
                    @sl-input=${(e: Event) =>
                      this.updateRow(row.id, {
                        command: (e.target as HTMLElement & { value: string }).value,
                      })}
                  ></sl-input>

                  <sl-select
                    size="small"
                    data-field="scope"
                    label="Scope"
                    hoist
                    .value=${row.scope}
                    ?disabled=${isReadOnly}
                    @sl-change=${(e: Event) => {
                      const val = (e.target as HTMLElement & { value: string }).value;
                      this.updateRow(row.id, { scope: normalizeScope(val) });
                    }}
                  >
                    <sl-option value="">Global (default)</sl-option>
                    <sl-option value="global">Global</sl-option>
                    <sl-option value="project">Project</sl-option>
                  </sl-select>
                </div>

                <sl-textarea
                  size="small"
                  rows="2"
                  data-field="args"
                  label="Arguments"
                  help-text="One argument per line."
                  placeholder="One argument per line"
                  .value=${row.argsText}
                  ?disabled=${isReadOnly}
                  @sl-input=${(e: Event) =>
                    this.updateRow(row.id, {
                      argsText: (e.target as HTMLElement & { value: string }).value,
                    })}
                ></sl-textarea>

                ${this.renderEnvSection(row, isReadOnly)}
              `
            : html`
                <div class="field-row">
                  <sl-input
                    size="small"
                    data-field="url"
                    label="URL"
                    placeholder="https://example.com/mcp"
                    .value=${row.url}
                    ?disabled=${isReadOnly}
                    @sl-input=${(e: Event) =>
                      this.updateRow(row.id, {
                        url: (e.target as HTMLElement & { value: string }).value,
                      })}
                  ></sl-input>

                  <sl-select
                    size="small"
                    data-field="scope"
                    label="Scope"
                    hoist
                    .value=${row.scope}
                    ?disabled=${isReadOnly}
                    @sl-change=${(e: Event) => {
                      const val = (e.target as HTMLElement & { value: string }).value;
                      this.updateRow(row.id, { scope: normalizeScope(val) });
                    }}
                  >
                    <sl-option value="">Global (default)</sl-option>
                    <sl-option value="global">Global</sl-option>
                    <sl-option value="project">Project</sl-option>
                  </sl-select>
                </div>

                ${this.renderHeadersSection(row, isReadOnly)}
              `}
          ${projectScopeCap?.support === 'no'
            ? html`
                <div class="cap-warning" data-testid="mcp-scope-cap-warning">
                  <sl-icon name="exclamation-triangle"></sl-icon>
                  <span>
                    ${projectScopeCap.reason ||
                    'This harness treats project-scoped MCP servers as global.'}
                  </span>
                </div>
              `
            : nothing}
        </div>

        ${errors && errors.length > 0
          ? html`
              <div class="row-errors" data-testid="mcp-row-errors">
                ${errors.map((err) => html`<div>${err}</div>`)}
              </div>
            `
          : nothing}
      </div>
    `;
  }

  override render() {
    const isReadOnly = this.effectiveReadOnly;
    const { rowErrors } = validateMCPServerRows(this.rows);

    return html`
      ${!this.envVisible
        ? html`
            <div class="readonly-banner" data-testid="mcp-readonly-hidden-env">
              MCP server configuration is read-only when environment variables and headers are
              hidden from you.
            </div>
          `
        : html`
            <div class="intro-note">
              Agent-level <code>mcp_servers</code> overrides. Template-defined MCP servers continue
              to apply unless overridden by name.
            </div>
          `}
      ${this.rows.length === 0
        ? html`
            <div class="empty-state" data-testid="mcp-empty-state">
              No agent-level MCP servers configured.
            </div>
          `
        : html`
            <div class="server-list">
              ${repeat(
                this.rows,
                (row) => row.id,
                (row) => this.renderRow(row, rowErrors.get(row.id))
              )}
            </div>
          `}
      ${!isReadOnly
        ? html`
            <sl-button
              class="add-server-btn"
              size="small"
              variant="default"
              data-testid="mcp-add-server"
              ?disabled=${this.disabled}
              @click=${() => this.addServer()}
            >
              <sl-icon slot="prefix" name="plus-lg"></sl-icon>
              Add MCP Server
            </sl-button>
          `
        : nothing}
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-mcp-servers-editor': ScionMcpServersEditor;
  }
}
