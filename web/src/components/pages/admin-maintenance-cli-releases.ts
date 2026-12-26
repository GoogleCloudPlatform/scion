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
 * Admin Maintenance — Hub CLI Releases section (ptone/scion#12743).
 *
 * Gated by `hub.cli_releases`. Allows Hub admins to configure CLI binary
 * hosting, trigger GitHub mirroring, upload platform archives for air-gapped
 * builds, and delete cached releases. Uses safe Lit bindings exclusively.
 */

import { LitElement, html, css, nothing } from 'lit';
import { customElement, state } from 'lit/decorators.js';

import { apiFetch, extractApiError } from '../../client/api.js';
import { showToast } from '../../utils/toast.js';

export interface CLIReleasesConfig {
  enabled: boolean;
  mode: 'match_hub' | 'pinned';
  pinned_tag?: string;
  auto_mirror: boolean;
  retained_releases: number;
  updated_by?: string;
  updated_at?: string;
}

export interface CLIReleaseAssetRecord {
  filename: string;
  size: number;
  sha256: string;
  storage_key: string;
  uploaded_by?: string;
  uploaded_at?: string;
}

export interface CLIReleaseRecord {
  tag: string;
  channel?: string;
  published_at?: string;
  origin: string;
  assets: Record<string, CLIReleaseAssetRecord>;
}

export interface CLIReleasesAdminStatus {
  config: CLIReleasesConfig;
  config_revision: number;
  hub_version: string;
  active_tag: string;
  catalog_revision: number;
  releases: Record<string, CLIReleaseRecord>;
}

const ALLOWED_TARGETS = [
  { key: 'linux/amd64', os: 'linux', arch: 'amd64', label: 'linux/amd64 (.tar.gz)' },
  { key: 'linux/arm64', os: 'linux', arch: 'arm64', label: 'linux/arm64 (.tar.gz)' },
  { key: 'darwin/amd64', os: 'darwin', arch: 'amd64', label: 'darwin/amd64 (.tar.gz)' },
  { key: 'darwin/arm64', os: 'darwin', arch: 'arm64', label: 'darwin/arm64 (.tar.gz)' },
  { key: 'windows/amd64', os: 'windows', arch: 'amd64', label: 'windows/amd64 (.zip)' },
  { key: 'windows/arm64', os: 'windows', arch: 'arm64', label: 'windows/arm64 (.zip)' },
] as const;

function formatBytes(bytes: number): string {
  if (!Number.isFinite(bytes) || bytes <= 0) return '0 B';
  const units = ['B', 'KiB', 'MiB', 'GiB'];
  let val = bytes;
  let idx = 0;
  while (val >= 1024 && idx < units.length - 1) {
    val /= 1024;
    idx++;
  }
  return `${val.toFixed(idx === 0 ? 0 : 1)} ${units[idx]}`;
}

@customElement('scion-admin-cli-releases')
export class ScionAdminCLIReleases extends LitElement {
  @state()
  private status: CLIReleasesAdminStatus | null = null;

  @state()
  private loading = true;

  @state()
  private error: string | null = null;

  // Config form state
  @state()
  private formEnabled = false;

  @state()
  private formMode: 'match_hub' | 'pinned' = 'match_hub';

  @state()
  private formPinnedTag = '';

  @state()
  private formAutoMirror = false;

  @state()
  private formRetained = 3;

  @state()
  private savingConfig = false;

  // Mirror form state
  @state()
  private mirrorTag = '';

  @state()
  private mirroring = false;

  // Upload form state
  @state()
  private uploadTag = '';

  @state()
  private uploadTarget = 'linux/amd64';

  @state()
  private uploadFile: File | null = null;

  @state()
  private uploading = false;

  // Delete state
  @state()
  private deletingTag: string | null = null;

  static override styles = css`
    :host {
      display: block;
      margin-bottom: 1.5rem;
    }

    .card {
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-lg);
      padding: 1.25rem;
      display: flex;
      flex-direction: column;
      gap: 1.25rem;
    }

    .card-header {
      display: flex;
      align-items: flex-start;
      justify-content: space-between;
      gap: 1rem;
      flex-wrap: wrap;
    }

    .card-title {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      margin: 0;
      font-size: 1.125rem;
      font-weight: 600;
      color: var(--scion-text);
    }

    .card-subtitle {
      margin: 0.25rem 0 0;
      font-size: 0.875rem;
      color: var(--scion-text-muted);
    }

    .summary-strip {
      display: flex;
      flex-wrap: wrap;
      gap: 1.25rem;
      padding: 0.75rem 1rem;
      border-radius: var(--scion-radius);
      background: var(--scion-bg-subtle);
      border: 1px solid var(--scion-border);
      font-size: 0.875rem;
    }

    .summary-item {
      display: flex;
      align-items: center;
      gap: 0.5rem;
    }

    .summary-label {
      color: var(--scion-text-muted);
    }

    .mono {
      font-family: var(--scion-font-mono);
      font-size: 0.8125rem;
    }

    .section {
      display: flex;
      flex-direction: column;
      gap: 0.75rem;
      padding-top: 1rem;
      border-top: 1px solid var(--scion-border);
    }

    .section-title {
      margin: 0;
      font-size: 0.9375rem;
      font-weight: 600;
      color: var(--scion-text);
    }

    .form-grid {
      display: grid;
      grid-template-columns: repeat(auto-fit, minmax(200px, 1fr));
      gap: 0.75rem;
      align-items: end;
    }

    .switch-row {
      display: flex;
      flex-wrap: wrap;
      gap: 1.5rem;
      align-items: center;
    }

    .action-row {
      display: flex;
      flex-wrap: wrap;
      gap: 0.75rem;
      align-items: flex-end;
    }

    .file-input {
      font-size: 0.8125rem;
      color: var(--scion-text);
    }

    .catalog-table {
      width: 100%;
      border-collapse: collapse;
      font-size: 0.875rem;
    }

    .catalog-table th,
    .catalog-table td {
      text-align: left;
      padding: 0.625rem 0.75rem;
      border-bottom: 1px solid var(--scion-border);
      vertical-align: top;
    }

    .catalog-table th {
      font-weight: 600;
      color: var(--scion-text-muted);
      font-size: 0.75rem;
      text-transform: uppercase;
      letter-spacing: 0.03em;
    }

    .asset-chips {
      display: flex;
      flex-direction: column;
      gap: 0.25rem;
    }

    .asset-chip {
      font-family: var(--scion-font-mono);
      font-size: 0.75rem;
      color: var(--scion-text-muted);
    }

    .empty-state {
      color: var(--scion-text-muted);
      font-size: 0.875rem;
      padding: 0.75rem 0;
    }

    .error-banner {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      padding: 0.75rem;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-error-border);
      color: var(--scion-error-text);
      background: var(--scion-error-bg);
      font-size: 0.875rem;
    }
  `;

  override connectedCallback(): void {
    super.connectedCallback();
    void this.loadStatus();
  }

  async loadStatus(): Promise<void> {
    this.loading = true;
    this.error = null;
    try {
      const resp = await apiFetch('/api/v1/admin/maintenance/cli-releases');
      if (!resp.ok) {
        this.error = await extractApiError(resp, 'Failed to load CLI releases status');
        return;
      }
      const data = (await resp.json()) as CLIReleasesAdminStatus;
      if (data && data.config) {
        this.status = data;
        this.syncFormFromConfig(data.config);
      }
    } catch (err) {
      this.error = err instanceof Error ? err.message : 'Failed to load CLI releases status';
    } finally {
      this.loading = false;
    }
  }

  private syncFormFromConfig(cfg: CLIReleasesConfig): void {
    this.formEnabled = Boolean(cfg.enabled);
    this.formMode = cfg.mode === 'pinned' ? 'pinned' : 'match_hub';
    this.formPinnedTag = cfg.pinned_tag || '';
    this.formAutoMirror = Boolean(cfg.auto_mirror);
    this.formRetained = cfg.retained_releases > 0 ? cfg.retained_releases : 3;
  }

  private async handleSaveConfig(): Promise<void> {
    if (!this.status) return;
    this.savingConfig = true;
    this.error = null;
    try {
      const payload = {
        enabled: this.formEnabled,
        mode: this.formMode,
        pinned_tag: this.formMode === 'pinned' ? this.formPinnedTag.trim() : '',
        auto_mirror: this.formAutoMirror,
        retained_releases: Number(this.formRetained) || 3,
        expected_revision: this.status.config_revision,
      };
      const resp = await apiFetch('/api/v1/admin/maintenance/cli-releases/config', {
        method: 'PUT',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(payload),
      });
      if (!resp.ok) {
        this.error = await extractApiError(resp, 'Failed to save CLI releases configuration');
        return;
      }
      showToast('CLI releases configuration updated.', 'success');
      await this.loadStatus();
    } catch (err) {
      this.error = err instanceof Error ? err.message : 'Failed to save CLI releases configuration';
    } finally {
      this.savingConfig = false;
    }
  }

  private async handleMirror(): Promise<void> {
    this.mirroring = true;
    this.error = null;
    try {
      const body: Record<string, string> = {};
      if (this.mirrorTag.trim()) {
        body.tag = this.mirrorTag.trim();
      }
      const resp = await apiFetch('/api/v1/admin/maintenance/cli-releases/mirror', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(body),
      });
      if (!resp.ok) {
        this.error = await extractApiError(resp, 'Failed to mirror CLI release');
        return;
      }
      showToast('CLI release mirrored successfully.', 'success');
      this.mirrorTag = '';
      await this.loadStatus();
    } catch (err) {
      this.error = err instanceof Error ? err.message : 'Failed to mirror CLI release';
    } finally {
      this.mirroring = false;
    }
  }

  private async handleUpload(): Promise<void> {
    const tag = this.uploadTag.trim();
    if (!tag || !this.uploadFile) {
      this.error = 'Provide both a release tag and an archive file to upload.';
      return;
    }
    const target = ALLOWED_TARGETS.find((t) => t.key === this.uploadTarget);
    if (!target) {
      this.error = 'Select a supported platform target.';
      return;
    }
    this.uploading = true;
    this.error = null;
    try {
      const resp = await apiFetch(
        `/api/v1/admin/maintenance/cli-releases/${encodeURIComponent(tag)}/assets/${encodeURIComponent(target.os)}/${encodeURIComponent(target.arch)}`,
        {
          method: 'POST',
          headers: { 'Content-Type': 'application/octet-stream' },
          body: this.uploadFile,
        }
      );
      if (!resp.ok) {
        this.error = await extractApiError(resp, 'Failed to upload CLI archive');
        return;
      }
      showToast(`Uploaded ${target.key} archive for ${tag}.`, 'success');
      this.uploadFile = null;
      await this.loadStatus();
    } catch (err) {
      this.error = err instanceof Error ? err.message : 'Failed to upload CLI archive';
    } finally {
      this.uploading = false;
    }
  }

  private async handleDelete(tag: string, force: boolean): Promise<void> {
    this.deletingTag = tag;
    this.error = null;
    try {
      const qs = force ? '?force=true' : '';
      const resp = await apiFetch(
        `/api/v1/admin/maintenance/cli-releases/${encodeURIComponent(tag)}${qs}`,
        { method: 'DELETE' }
      );
      if (!resp.ok) {
        this.error = await extractApiError(resp, `Failed to delete release ${tag}`);
        return;
      }
      showToast(`Deleted CLI release ${tag}.`, 'success');
      await this.loadStatus();
    } catch (err) {
      this.error = err instanceof Error ? err.message : `Failed to delete release ${tag}`;
    } finally {
      this.deletingTag = null;
    }
  }

  override render() {
    return html`
      <div class="card">
        <div class="card-header">
          <div>
            <h2 class="card-title">
              <sl-icon name="terminal"></sl-icon>
              CLI Releases &amp; Hosting
            </h2>
            <p class="card-subtitle">
              Host matching Scion CLI binaries for authenticated users and
              <code>scion update --source hub</code>.
            </p>
          </div>
          <sl-button size="small" variant="neutral" @click=${() => void this.loadStatus()}>
            <sl-icon slot="prefix" name="arrow-clockwise"></sl-icon>
            Refresh
          </sl-button>
        </div>

        ${this.error
          ? html`<div class="error-banner" role="alert">
              <sl-icon name="exclamation-triangle"></sl-icon>
              <span>${this.error}</span>
            </div>`
          : nothing}
        ${this.loading && !this.status
          ? html`<div class="empty-state"><sl-spinner></sl-spinner> Loading CLI releases...</div>`
          : this.status
            ? this.renderBody(this.status)
            : nothing}
      </div>
    `;
  }

  private renderBody(status: CLIReleasesAdminStatus) {
    const releases = Object.values(status.releases || {}).sort((a, b) =>
      b.tag.localeCompare(a.tag)
    );

    return html`
      <div class="summary-strip">
        <div class="summary-item">
          <span class="summary-label">Hosting:</span>
          <sl-badge variant=${status.config.enabled ? 'success' : 'neutral'}>
            ${status.config.enabled ? 'Enabled' : 'Disabled'}
          </sl-badge>
        </div>
        <div class="summary-item">
          <span class="summary-label">Active Tag:</span>
          <span class="mono">${status.active_tag || '(none)'}</span>
        </div>
        <div class="summary-item">
          <span class="summary-label">Hub Version:</span>
          <span class="mono">${status.hub_version || 'dev'}</span>
        </div>
      </div>

      <div class="section">
        <h3 class="section-title">Configuration</h3>
        <div class="switch-row">
          <sl-switch
            ?checked=${this.formEnabled}
            @sl-change=${(e: Event) => {
              this.formEnabled = (e.target as HTMLInputElement).checked;
            }}
          >
            Enable CLI hosting
          </sl-switch>
          <sl-switch
            ?checked=${this.formAutoMirror}
            @sl-change=${(e: Event) => {
              this.formAutoMirror = (e.target as HTMLInputElement).checked;
            }}
          >
            Auto-mirror Hub releases from GitHub
          </sl-switch>
        </div>

        <div class="form-grid">
          <sl-select
            label="Version Mode"
            value=${this.formMode}
            @sl-change=${(e: Event) => {
              const v = (e.target as HTMLSelectElement).value;
              this.formMode = v === 'pinned' ? 'pinned' : 'match_hub';
            }}
          >
            <sl-option value="match_hub">Match Hub version</sl-option>
            <sl-option value="pinned">Pinned tag</sl-option>
          </sl-select>

          ${this.formMode === 'pinned'
            ? html`<sl-input
                label="Pinned Tag"
                placeholder="v0.12.0"
                value=${this.formPinnedTag}
                @sl-input=${(e: Event) => {
                  this.formPinnedTag = (e.target as HTMLInputElement).value;
                }}
              ></sl-input>`
            : nothing}

          <sl-input
            label="Retained Releases"
            type="number"
            min="1"
            max="50"
            value=${String(this.formRetained)}
            @sl-input=${(e: Event) => {
              this.formRetained = Number((e.target as HTMLInputElement).value) || 3;
            }}
          ></sl-input>

          <sl-button
            variant="primary"
            ?loading=${this.savingConfig}
            @click=${() => void this.handleSaveConfig()}
          >
            Save Configuration
          </sl-button>
        </div>
      </div>

      <div class="section">
        <h3 class="section-title">Mirror from GitHub</h3>
        <div class="action-row">
          <sl-input
            label="Release Tag (optional; defaults to Hub version)"
            placeholder=${status.hub_version || 'v0.12.0'}
            value=${this.mirrorTag}
            @sl-input=${(e: Event) => {
              this.mirrorTag = (e.target as HTMLInputElement).value;
            }}
          ></sl-input>
          <sl-button
            variant="neutral"
            ?loading=${this.mirroring}
            @click=${() => void this.handleMirror()}
          >
            <sl-icon slot="prefix" name="cloud-download"></sl-icon>
            Mirror Release
          </sl-button>
        </div>
      </div>

      <div class="section">
        <h3 class="section-title">Upload Platform Archive</h3>
        <div class="form-grid">
          <sl-input
            label="Release Tag"
            placeholder="v0.12.0"
            value=${this.uploadTag}
            @sl-input=${(e: Event) => {
              this.uploadTag = (e.target as HTMLInputElement).value;
            }}
          ></sl-input>

          <sl-select
            label="Platform Target"
            value=${this.uploadTarget}
            @sl-change=${(e: Event) => {
              this.uploadTarget = (e.target as HTMLSelectElement).value;
            }}
          >
            ${ALLOWED_TARGETS.map((t) => html`<sl-option value=${t.key}>${t.label}</sl-option>`)}
          </sl-select>

          <input
            class="file-input"
            type="file"
            accept=".tar.gz,.tgz,.zip"
            aria-label="CLI archive file"
            @change=${(e: Event) => {
              const input = e.target as HTMLInputElement;
              this.uploadFile = input.files?.[0] ?? null;
            }}
          />

          <sl-button
            variant="neutral"
            ?loading=${this.uploading}
            @click=${() => void this.handleUpload()}
          >
            <sl-icon slot="prefix" name="cloud-upload"></sl-icon>
            Upload Archive
          </sl-button>
        </div>
      </div>

      <div class="section">
        <h3 class="section-title">Hosted Release Catalog</h3>
        ${releases.length === 0
          ? html`<div class="empty-state">No CLI releases are cached on this Hub yet.</div>`
          : html`
              <table class="catalog-table">
                <thead>
                  <tr>
                    <th>Tag</th>
                    <th>Origin</th>
                    <th>Assets</th>
                    <th>Actions</th>
                  </tr>
                </thead>
                <tbody>
                  ${releases.map((rel) => {
                    const isActive = rel.tag === status.active_tag;
                    const assetEntries = Object.entries(rel.assets || {}).sort(([a], [b]) =>
                      a.localeCompare(b)
                    );
                    return html`
                      <tr>
                        <td class="mono">
                          ${rel.tag}
                          ${isActive
                            ? html`<sl-badge variant="success" pill>Active</sl-badge>`
                            : nothing}
                        </td>
                        <td>
                          <sl-badge
                            variant=${rel.origin === 'admin_upload' ? 'warning' : 'primary'}
                          >
                            ${rel.origin}
                          </sl-badge>
                        </td>
                        <td>
                          <div class="asset-chips">
                            ${assetEntries.map(
                              ([targetKey, asset]) => html`
                                <span class="asset-chip">
                                  ${targetKey} · ${formatBytes(asset.size)} ·
                                  ${asset.sha256 ? asset.sha256.slice(0, 12) : ''}
                                </span>
                              `
                            )}
                          </div>
                        </td>
                        <td>
                          <sl-button
                            size="small"
                            variant="danger"
                            outline
                            ?loading=${this.deletingTag === rel.tag}
                            @click=${() =>
                              void this.handleDelete(rel.tag, isActive && status.config.enabled)}
                          >
                            <sl-icon slot="prefix" name="trash"></sl-icon>
                            ${isActive && status.config.enabled ? 'Force Delete' : 'Delete'}
                          </sl-button>
                        </td>
                      </tr>
                    `;
                  })}
                </tbody>
              </table>
            `}
      </div>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-admin-cli-releases': ScionAdminCLIReleases;
  }
}
