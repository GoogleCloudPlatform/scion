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
 * Project System One instance allowlist panel (`<scion-project-system-one-instances-panel>`).
 *
 * Lives under Project Settings → Resources → "System One instances"
 * (`/projects/<project>/settings?tab=system-one-instances`, ptone/scion#10188).
 *
 * Contract:
 * - Reads `GET /api/v1/projects/{id}/system-one/available-instances` (discovery)
 *   and `GET /api/v1/projects/{id}/system-one/instances` (project allowlist).
 * - Toggles ALWAYS use single-instance `PUT` / `DELETE`
 *   (`/api/v1/projects/{id}/system-one/instances/{name}`) followed by a refresh.
 *   NEVER uses the full-list `PUT /api/v1/projects/{id}/system-one/instances`.
 * - Distinguishes enabled, allowed, disabled, and discovery-missing (unavailable)
 *   instances. Preserves discovery-missing allowlist entries until explicitly removed.
 * - Surfaces failed writes without mutating local allowlist state.
 * - Supports concurrent per-instance toggles cleanly (per-instance pending set +
 *   refresh after each completed write).
 */

import { LitElement, html, css, nothing, type PropertyValues } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';

import { apiFetch, extractApiError } from '../../client/api.js';
import {
  classifyProjectInstances,
  type ClassifiedSystemOneInstance,
  type SystemOneAvailableInstance,
} from './system-one/instance-picker.js';

interface ProjectAllowlistResponse {
  projectId?: string;
  instances?: string[];
}

interface ProjectAvailableInstancesResponse {
  projectId?: string;
  instances?: SystemOneAvailableInstance[];
}

@customElement('scion-project-system-one-instances-panel')
export class ScionProjectSystemOneInstancesPanel extends LitElement {
  @property({ type: String })
  projectId = '';

  @state() private loading = false;
  @state() private instances: ClassifiedSystemOneInstance[] = [];
  @state() private loadError: string | null = null;
  @state() private unavailableReason: string | null = null;
  @state() private discoveryUnavailable = false;
  @state() private writeError: string | null = null;
  @state() private pendingInstances: ReadonlySet<string> = new Set();

  private loadSeq = 0;

  static override styles = css`
    :host {
      display: block;
    }

    .panel-header {
      display: flex;
      align-items: flex-start;
      justify-content: space-between;
      gap: 1rem;
      margin-bottom: 1rem;
      flex-wrap: wrap;
    }

    .panel-header h3 {
      margin: 0 0 0.25rem 0;
      font-size: 1rem;
      font-weight: 600;
      color: var(--scion-text);
    }

    .panel-header p {
      margin: 0;
      font-size: 0.875rem;
      color: var(--scion-text-muted);
      max-width: 680px;
    }

    .alert-stack {
      display: flex;
      flex-direction: column;
      gap: 0.75rem;
      margin-bottom: 1rem;
    }

    .loading-state,
    .empty-state {
      display: flex;
      flex-direction: column;
      align-items: center;
      justify-content: center;
      gap: 0.5rem;
      padding: 2.5rem 1.5rem;
      text-align: center;
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      color: var(--scion-text-muted);
      font-size: 0.875rem;
    }

    .empty-state sl-icon {
      font-size: 2rem;
    }

    .table-wrap {
      overflow-x: auto;
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
    }

    table {
      width: 100%;
      border-collapse: collapse;
      font-size: 0.875rem;
    }

    th,
    td {
      padding: 0.75rem 1rem;
      text-align: left;
      border-bottom: 1px solid var(--scion-border);
      vertical-align: middle;
    }

    th {
      font-size: 0.75rem;
      font-weight: 600;
      text-transform: uppercase;
      letter-spacing: 0.04em;
      color: var(--scion-text-muted);
      background: var(--scion-bg-subtle);
    }

    tr:last-child td {
      border-bottom: none;
    }

    .instance-name {
      font-family: var(--scion-font-mono);
      font-weight: 600;
      color: var(--scion-text);
    }

    .instance-meta {
      font-size: 0.75rem;
      color: var(--scion-text-muted);
      margin-top: 0.125rem;
    }

    .badge-row {
      display: flex;
      align-items: center;
      gap: 0.375rem;
      flex-wrap: wrap;
    }

    .action-cell {
      text-align: right;
      white-space: nowrap;
    }
  `;

  override connectedCallback(): void {
    super.connectedCallback();
    if (this.projectId) {
      void this.load();
    }
  }

  protected override updated(changed: PropertyValues): void {
    if (changed.has('projectId') && this.projectId) {
      void this.load();
    }
  }

  public async load(opts?: { silent?: boolean }): Promise<void> {
    const projectId = this.projectId;
    if (!projectId) {
      this.instances = [];
      this.loading = false;
      return;
    }

    const seq = ++this.loadSeq;
    if (!opts?.silent) {
      this.loading = true;
    }
    this.loadError = null;
    this.unavailableReason = null;
    this.discoveryUnavailable = false;

    const encodedId = encodeURIComponent(projectId);
    const availableUrl = `/api/v1/projects/${encodedId}/system-one/available-instances`;
    const allowlistUrl = `/api/v1/projects/${encodedId}/system-one/instances`;

    try {
      const [availRes, allowRes] = await Promise.all([
        apiFetch(availableUrl),
        apiFetch(allowlistUrl),
      ]);
      if (!this.isConnected || seq !== this.loadSeq || this.projectId !== projectId) return;

      if (allowRes.status === 403 || availRes.status === 403) {
        this.instances = [];
        this.unavailableReason =
          'You do not have permission to manage System One instances for this project.';
        return;
      }

      if (allowRes.status === 404) {
        this.instances = [];
        this.unavailableReason = 'System One instance management is not enabled on this hub.';
        return;
      }

      if (!allowRes.ok) {
        this.loadError = await extractApiError(
          allowRes,
          `Failed to load project allowlist (HTTP ${allowRes.status})`
        );
        return;
      }

      const allowBody = (await allowRes.json()) as ProjectAllowlistResponse;
      const allowNames = Array.isArray(allowBody.instances) ? allowBody.instances : [];

      let availableList: SystemOneAvailableInstance[] | null = null;
      if (availRes.status === 404) {
        // Discovery requires both hub.system_one and hub.message_policies;
        // degrade gracefully and still show/manage existing allowlist entries.
        this.discoveryUnavailable = true;
      } else if (!availRes.ok) {
        this.loadError = await extractApiError(
          availRes,
          `Failed to load available System One instances (HTTP ${availRes.status})`
        );
        return;
      } else {
        const availBody = (await availRes.json()) as ProjectAvailableInstancesResponse;
        availableList = Array.isArray(availBody.instances) ? availBody.instances : [];
      }

      if (!this.isConnected || seq !== this.loadSeq || this.projectId !== projectId) return;
      this.instances = classifyProjectInstances(availableList, allowNames);
    } catch (err) {
      if (!this.isConnected || seq !== this.loadSeq || this.projectId !== projectId) return;
      this.loadError = err instanceof Error ? err.message : 'Failed to load System One instances';
    } finally {
      if (this.isConnected && seq === this.loadSeq) {
        this.loading = false;
      }
    }
  }

  private setPending(name: string, pending: boolean): void {
    const next = new Set(this.pendingInstances);
    if (pending) {
      next.add(name);
    } else {
      next.delete(name);
    }
    this.pendingInstances = next;
  }

  public async allowInstance(name: string): Promise<void> {
    if (!this.projectId || !name || this.pendingInstances.has(name)) return;
    await this.mutateSingleInstance(name, 'PUT');
  }

  public async removeInstance(name: string): Promise<void> {
    if (!this.projectId || !name || this.pendingInstances.has(name)) return;
    await this.mutateSingleInstance(name, 'DELETE');
  }

  private async mutateSingleInstance(name: string, method: 'PUT' | 'DELETE'): Promise<void> {
    const projectId = this.projectId;
    this.writeError = null;
    this.setPending(name, true);

    const url = `/api/v1/projects/${encodeURIComponent(projectId)}/system-one/instances/${encodeURIComponent(name)}`;

    try {
      const res = await apiFetch(url, { method });
      if (!this.isConnected || this.projectId !== projectId) return;

      if (!res.ok) {
        const fallback =
          method === 'PUT'
            ? `Failed to allow instance "${name}" (HTTP ${res.status})`
            : `Failed to remove instance "${name}" (HTTP ${res.status})`;
        this.writeError = await extractApiError(res, fallback);
        return;
      }

      await this.load({ silent: true });
      if (!this.isConnected || this.projectId !== projectId) return;

      this.dispatchEvent(
        new CustomEvent<{ instance: string; action: 'allowed' | 'removed' }>(
          'system-one-allowlist-changed',
          {
            detail: { instance: name, action: method === 'PUT' ? 'allowed' : 'removed' },
            bubbles: true,
            composed: true,
          }
        )
      );
    } catch (err) {
      if (!this.isConnected || this.projectId !== projectId) return;
      this.writeError =
        err instanceof Error ? err.message : `Failed to update System One instance "${name}"`;
    } finally {
      if (this.isConnected) {
        this.setPending(name, false);
      }
    }
  }

  private renderStatusBadges(item: ClassifiedSystemOneInstance) {
    if (!item.discovered) {
      return html`
        <div class="badge-row" data-instance-status=${item.name}>
          <sl-badge variant="warning" data-badge-unavailable>Unavailable</sl-badge>
          ${item.allowlisted
            ? html`<sl-badge variant="primary" data-badge-allowed>Allowed</sl-badge>`
            : nothing}
        </div>
        <div class="instance-meta" data-missing-discovery-note=${item.name}>
          Missing from hub discovery — preserved in allowlist until removed.
        </div>
      `;
    }

    return html`
      <div class="badge-row" data-instance-status=${item.name}>
        ${item.enabled
          ? html`<sl-badge variant="success" data-badge-enabled>Enabled</sl-badge>`
          : html`<sl-badge variant="warning" data-badge-disabled>Disabled</sl-badge>`}
        ${item.allowlisted
          ? html`<sl-badge variant="primary" data-badge-allowed>Allowed</sl-badge>`
          : html`<sl-badge variant="neutral" data-badge-not-allowed>Not allowed</sl-badge>`}
        ${!item.enabled
          ? html`<sl-badge variant="neutral" data-badge-unavailable>Unavailable</sl-badge>`
          : nothing}
      </div>
      ${!item.enabled
        ? html`
            <div class="instance-meta">
              Disabled on this hub — cannot be used for evaluations until re-enabled.
            </div>
          `
        : nothing}
    `;
  }

  override render() {
    return html`
      <div class="panel-header">
        <div>
          <h3>System One instances</h3>
          <p>
            Choose which Hub System One instances this project may use for triggers and message
            policies. Changes apply per instance; entries missing from hub discovery are preserved
            until explicitly removed.
          </p>
        </div>
        <sl-button
          size="small"
          variant="default"
          ?loading=${this.loading}
          data-refresh-instances
          @click=${() => void this.load()}
        >
          <sl-icon slot="prefix" name="arrow-clockwise"></sl-icon>
          Refresh
        </sl-button>
      </div>

      <div class="alert-stack">
        ${this.unavailableReason
          ? html`
              <sl-alert variant="warning" open data-unavailable-banner>
                <sl-icon slot="icon" name="shield-lock"></sl-icon>
                ${this.unavailableReason}
              </sl-alert>
            `
          : nothing}
        ${this.discoveryUnavailable
          ? html`
              <sl-alert variant="primary" open data-discovery-unavailable-banner>
                <sl-icon slot="icon" name="info-circle"></sl-icon>
                Instance discovery is unavailable on this hub. Existing allowlist entries are shown
                below and can still be removed.
              </sl-alert>
            `
          : nothing}
        ${this.loadError
          ? html`
              <sl-alert variant="danger" open data-load-error>
                <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                ${this.loadError}
              </sl-alert>
            `
          : nothing}
        ${this.writeError
          ? html`
              <sl-alert
                variant="danger"
                open
                closable
                data-write-error
                @sl-hide=${() => {
                  this.writeError = null;
                }}
              >
                <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                ${this.writeError}
              </sl-alert>
            `
          : nothing}
      </div>

      ${this.unavailableReason
        ? nothing
        : this.loading && this.instances.length === 0
          ? html`
              <div class="loading-state" data-loading>
                <sl-spinner></sl-spinner>
                <span>Loading System One instances...</span>
              </div>
            `
          : !this.loadError && this.instances.length === 0
            ? html`
                <div class="empty-state" data-empty>
                  <sl-icon name="info-circle"></sl-icon>
                  <div>No System One instances are available or allowlisted for this project.</div>
                </div>
              `
            : !this.loadError
              ? html`
                  <div class="table-wrap">
                    <table data-instances-table>
                      <thead>
                        <tr>
                          <th>Instance</th>
                          <th>Adapter / Model</th>
                          <th>Status</th>
                          <th class="action-cell">Allowlist</th>
                        </tr>
                      </thead>
                      <tbody>
                        ${this.instances.map((item) => {
                          const busy = this.pendingInstances.has(item.name);
                          return html`
                            <tr data-instance-row=${item.name}>
                              <td>
                                <div class="instance-name">${item.name}</div>
                              </td>
                              <td>
                                ${item.adapter
                                  ? html`<span>
                                      ${item.model
                                        ? `${item.adapter} / ${item.model}`
                                        : item.adapter}
                                    </span>`
                                  : html`<span class="instance-meta">—</span>`}
                              </td>
                              <td>${this.renderStatusBadges(item)}</td>
                              <td class="action-cell">
                                ${item.allowlisted
                                  ? html`
                                      <sl-button
                                        size="small"
                                        variant="danger"
                                        outline
                                        ?loading=${busy}
                                        ?disabled=${busy}
                                        data-remove-instance=${item.name}
                                        @click=${() => void this.removeInstance(item.name)}
                                      >
                                        <sl-icon slot="prefix" name="trash"></sl-icon>
                                        Remove
                                      </sl-button>
                                    `
                                  : html`
                                      <sl-button
                                        size="small"
                                        variant="primary"
                                        ?loading=${busy}
                                        ?disabled=${busy || !item.discovered || !item.enabled}
                                        data-allow-instance=${item.name}
                                        @click=${() => void this.allowInstance(item.name)}
                                      >
                                        <sl-icon slot="prefix" name="plus-lg"></sl-icon>
                                        Allow
                                      </sl-button>
                                    `}
                              </td>
                            </tr>
                          `;
                        })}
                      </tbody>
                    </table>
                  </div>
                `
              : nothing}
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-project-system-one-instances-panel': ScionProjectSystemOneInstancesPanel;
  }
}
