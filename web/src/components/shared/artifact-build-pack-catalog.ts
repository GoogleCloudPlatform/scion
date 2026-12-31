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
 * Reusable HTML Artifact Kits Catalog Administration Component.
 *
 * Mounted in both Hub Resources (/settings?tab=artifact-kits) and Project
 * Resources (/projects/:id/settings?tab=artifact-kits) with a fixed, visible
 * destination and audience. Switching scope or projectId discards the selected
 * File, cached validation report, in-flight responses, and install
 * acknowledgment.
 */

import { LitElement, html, css, nothing, type PropertyValues } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';
import { apiFetch, extractApiError } from '../../client/api.js';
import { formatRelativeTime } from '../../utils/time.js';

export interface BuildPackSummary {
  scope: 'hub' | 'project';
  projectId?: string;
  id: string;
  version: string;
  title: string;
  kind: 'html' | 'review' | 'app';
  entry: string;
  digest: string;
  installedBy?: string;
  installedAt: string;
  retiredAt?: string;
}

export interface BuildPackValidationIssue {
  path: string;
  code: string;
  message: string;
}

export interface BuildPackValidateResponse {
  valid: boolean;
  scope: string;
  projectId?: string;
  descriptor?: {
    schemaVersion: number;
    id: string;
    version: string;
    title: string;
    kind: string;
    entry: string;
  };
  digest?: string;
  files?: Array<{ path: string; size: number }>;
  hasScripts: boolean;
  scriptFiles?: string[];
  officialHelper: boolean;
  warnings?: BuildPackValidationIssue[];
  collisionStatus?: 'none' | 'identical' | 'conflict' | 'retired';
  existingDigest?: string;
  errors?: BuildPackValidationIssue[];
}

@customElement('scion-artifact-build-pack-catalog')
export class ScionArtifactBuildPackCatalog extends LitElement {
  @property({ type: String })
  scope: 'hub' | 'project' = 'hub';

  @property({ type: String, attribute: 'project-id' })
  projectId = '';

  @state()
  private packs: BuildPackSummary[] = [];

  @state()
  private loading = false;

  @state()
  private loadError: string | null = null;

  /**
   * Set when the server rejects catalog access (403/404, e.g. a Hub admin who
   * is not a member of the project, or the experiment is disabled). Hides the
   * catalog and upload controls so no catalog UI is exposed without permission.
   */
  @state()
  private accessDenied = false;

  /** Monotonic counter incremented on scope/projectId changes to drop stale async replies. */
  private scopeEpoch = 0;

  /** Monotonic counter for loadPacks() calls within a scope to drop out-of-order refreshes. */
  private loadSeq = 0;

  /** Whether initial mount has triggered its first loadPacks() call. */
  private hasLoadedOnce = false;

  @state()
  private selectedFile: File | null = null;

  @state()
  private validating = false;

  @state()
  private validationResult: BuildPackValidateResponse | null = null;

  @state()
  private acknowledged = false;

  @state()
  private installing = false;

  @state()
  private actionError: string | null = null;

  @state()
  private actionSuccess: string | null = null;

  @state()
  private retiringKey: string | null = null;

  @state()
  private confirmRetirePack: BuildPackSummary | null = null;

  static override styles = css`
    :host {
      display: block;
      color: var(--scion-text);
    }

    .catalog-shell {
      display: flex;
      flex-direction: column;
      gap: 1.25rem;
    }

    .audience-banner {
      display: flex;
      align-items: flex-start;
      gap: 0.75rem;
      padding: 0.875rem 1rem;
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
    }

    .audience-banner > sl-icon {
      font-size: 1.25rem;
      color: var(--scion-primary);
      flex-shrink: 0;
      margin-top: 0.125rem;
    }

    .audience-title {
      font-weight: 600;
      font-size: 0.9375rem;
      margin-bottom: 0.25rem;
    }

    .audience-desc {
      font-size: 0.875rem;
      color: var(--scion-text-muted);
      line-height: 1.45;
    }

    .card {
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      padding: 1rem 1.25rem;
    }

    .card-header {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      justify-content: space-between;
      gap: 0.75rem;
      margin-bottom: 0.875rem;
    }

    .card-title {
      margin: 0;
      font-size: 1rem;
      font-weight: 600;
    }

    .upload-row {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0.75rem;
    }

    .file-input {
      font-size: 0.875rem;
      max-width: 100%;
    }

    .preview-box {
      margin-top: 1rem;
      padding: 0.875rem 1rem;
      background: var(--scion-bg-subtle);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      display: flex;
      flex-direction: column;
      gap: 0.75rem;
    }

    .meta-grid {
      display: grid;
      grid-template-columns: repeat(auto-fit, minmax(180px, 1fr));
      gap: 0.5rem 1rem;
      font-size: 0.875rem;
    }

    .meta-label {
      font-size: 0.75rem;
      color: var(--scion-text-muted);
      text-transform: uppercase;
      letter-spacing: 0.03em;
    }

    .mono {
      font-family: var(--scion-font-mono);
      font-size: 0.8125rem;
      word-break: break-all;
    }

    .file-list {
      margin: 0;
      padding-left: 1.25rem;
      font-size: 0.8125rem;
      max-height: 12rem;
      overflow-y: auto;
    }

    .issue-list {
      margin: 0;
      padding-left: 1.25rem;
      font-size: 0.875rem;
    }

    .alert-box {
      padding: 0.75rem 0.875rem;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-border);
      font-size: 0.875rem;
      line-height: 1.45;
    }

    .alert-error {
      border-color: var(--scion-error-border);
      background: var(--scion-error-bg);
      color: var(--scion-error-text);
    }

    .alert-warning {
      border-color: var(--scion-warning-border);
      background: var(--scion-warning-bg);
      color: var(--scion-warning-text);
    }

    .alert-success {
      border-color: var(--scion-success-border);
      background: var(--scion-success-bg);
      color: var(--scion-success-text);
    }

    .install-confirm {
      display: flex;
      flex-direction: column;
      gap: 0.75rem;
      padding-top: 0.5rem;
      border-top: 1px solid var(--scion-border);
    }

    .ack-label {
      display: flex;
      align-items: flex-start;
      gap: 0.5rem;
      font-size: 0.875rem;
      cursor: pointer;
    }

    .table-wrap {
      width: 100%;
      overflow-x: auto;
    }

    table {
      width: 100%;
      border-collapse: collapse;
      font-size: 0.875rem;
    }

    th,
    td {
      text-align: left;
      padding: 0.625rem 0.5rem;
      border-bottom: 1px solid var(--scion-border);
      vertical-align: middle;
    }

    th {
      font-size: 0.75rem;
      text-transform: uppercase;
      letter-spacing: 0.03em;
      color: var(--scion-text-muted);
    }

    .row-actions {
      display: flex;
      flex-wrap: wrap;
      gap: 0.5rem;
    }

    .retire-panel {
      margin-top: 0.75rem;
      padding: 0.875rem 1rem;
      border: 1px solid var(--scion-warning-border);
      border-radius: var(--scion-radius);
      background: var(--scion-warning-bg);
      color: var(--scion-warning-text);
      display: flex;
      flex-direction: column;
      gap: 0.625rem;
      font-size: 0.875rem;
    }

    .empty-state {
      color: var(--scion-text-muted);
      font-size: 0.875rem;
      padding: 0.5rem 0;
    }
  `;

  private get apiBase(): string {
    if (this.scope === 'project' && this.projectId) {
      return `/api/v1/projects/${encodeURIComponent(this.projectId)}/admin/artifact-build-packs`;
    }
    return '/api/v1/admin/artifact-build-packs';
  }

  protected override willUpdate(changed: PropertyValues<this>): void {
    if (changed.has('scope') || changed.has('projectId')) {
      // Switching project or scope must discard selected file, cached responses,
      // in-flight async replies, and install acknowledgment.
      this.scopeEpoch++;
      this.packs = [];
      this.loading = false;
      this.loadError = null;
      this.accessDenied = false;
      this.validating = false;
      this.installing = false;
      this.retiringKey = null;
      this.resetUploadState();
      this.confirmRetirePack = null;
      this.actionError = null;
      this.actionSuccess = null;
    }
  }

  protected override updated(changed: PropertyValues<this>): void {
    if (!this.hasLoadedOnce || changed.has('scope') || changed.has('projectId')) {
      if (this.scope === 'hub' || this.projectId) {
        this.hasLoadedOnce = true;
        void this.loadPacks();
      }
    }
  }

  private resetUploadState(): void {
    this.selectedFile = null;
    this.validationResult = null;
    this.acknowledged = false;
    const input = this.shadowRoot?.querySelector<HTMLInputElement>('input[type="file"]');
    if (input) {
      input.value = '';
    }
  }

  async loadPacks(): Promise<void> {
    const epoch = this.scopeEpoch;
    const seq = ++this.loadSeq;
    this.loading = true;
    this.loadError = null;
    this.accessDenied = false;
    try {
      const res = await apiFetch(this.apiBase);
      if (epoch !== this.scopeEpoch || seq !== this.loadSeq) return;
      if (!res.ok) {
        if (res.status === 403 || res.status === 404) {
          this.accessDenied = true;
        }
        this.loadError = await extractApiError(res, 'Failed to load artifact kits catalog');
        this.packs = [];
        return;
      }
      const data = (await res.json()) as { packs?: BuildPackSummary[] };
      if (epoch !== this.scopeEpoch || seq !== this.loadSeq) return;
      this.packs = data.packs ?? [];
    } catch (err) {
      if (epoch !== this.scopeEpoch || seq !== this.loadSeq) return;
      this.loadError = err instanceof Error ? err.message : 'Failed to load artifact kits catalog';
      this.packs = [];
    } finally {
      if (epoch === this.scopeEpoch && seq === this.loadSeq) {
        this.loading = false;
      }
    }
  }

  private handleFileChange(e: Event): void {
    const input = e.target as HTMLInputElement;
    const file = input.files && input.files.length > 0 ? input.files[0] : null;
    this.selectedFile = file;
    this.validationResult = null;
    this.acknowledged = false;
    this.actionError = null;
    this.actionSuccess = null;
  }

  private async handleValidate(): Promise<void> {
    if (!this.selectedFile) return;
    const epoch = this.scopeEpoch;
    this.validating = true;
    this.actionError = null;
    this.actionSuccess = null;
    this.validationResult = null;
    this.acknowledged = false;

    try {
      const res = await apiFetch(`${this.apiBase}/validate`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/gzip' },
        body: this.selectedFile,
      });
      if (epoch !== this.scopeEpoch) return;
      const text = await res.text();
      if (epoch !== this.scopeEpoch) return;
      let parsed: BuildPackValidateResponse | null = null;
      try {
        parsed = JSON.parse(text) as BuildPackValidateResponse;
      } catch {
        parsed = null;
      }
      if (parsed && typeof parsed.valid === 'boolean') {
        this.validationResult = parsed;
      } else if (!res.ok) {
        this.actionError = `Validation failed (HTTP ${res.status})`;
      }
    } catch (err) {
      if (epoch !== this.scopeEpoch) return;
      this.actionError = err instanceof Error ? err.message : 'Validation request failed';
    } finally {
      if (epoch === this.scopeEpoch) {
        this.validating = false;
      }
    }
  }

  private async handleInstall(): Promise<void> {
    if (
      !this.selectedFile ||
      !this.validationResult?.valid ||
      !this.validationResult.digest ||
      !this.acknowledged
    ) {
      return;
    }
    const epoch = this.scopeEpoch;
    this.installing = true;
    this.actionError = null;
    this.actionSuccess = null;

    try {
      const res = await apiFetch(`${this.apiBase}/install`, {
        method: 'POST',
        headers: {
          'Content-Type': 'application/gzip',
          'X-Scion-Pack-Digest': this.validationResult.digest,
          'X-Scion-Pack-Acknowledge': 'install',
        },
        body: this.selectedFile,
      });
      if (epoch !== this.scopeEpoch) return;
      if (res.status === 201 || res.status === 200) {
        const data = (await res.json()) as { pack?: BuildPackSummary; idempotent?: boolean };
        if (epoch !== this.scopeEpoch) return;
        const label = data.pack ? `${data.pack.id}@${data.pack.version}` : 'artifact kit';
        this.actionSuccess = data.idempotent
          ? `${label} is already installed with identical bytes (idempotent).`
          : `Installed ${label} into ${this.scope === 'hub' ? 'Hub-wide shared' : 'project-private'} Artifact Kits catalog.`;
        this.resetUploadState();
        await this.loadPacks();
        return;
      }
      if (res.status === 422) {
        const errBody = (await res.json().catch(() => null)) as BuildPackValidateResponse | null;
        if (epoch !== this.scopeEpoch) return;
        if (errBody?.errors?.length) {
          this.validationResult = errBody;
          this.acknowledged = false;
          this.actionError = errBody.errors.map((i) => `${i.path}: ${i.message}`).join('; ');
          return;
        }
      }
      this.actionError = await extractApiError(res, `Install failed (HTTP ${res.status})`);
    } catch (err) {
      if (epoch !== this.scopeEpoch) return;
      this.actionError = err instanceof Error ? err.message : 'Install request failed';
    } finally {
      if (epoch === this.scopeEpoch) {
        this.installing = false;
      }
    }
  }

  private async handleRetireConfirm(): Promise<void> {
    const target = this.confirmRetirePack;
    if (!target) return;
    const epoch = this.scopeEpoch;
    const key = `${target.id}@${target.version}`;
    this.retiringKey = key;
    this.actionError = null;
    this.actionSuccess = null;

    try {
      const url = `${this.apiBase}/${encodeURIComponent(target.id)}/${encodeURIComponent(target.version)}/retire`;
      const res = await apiFetch(url, {
        method: 'POST',
        headers: { 'If-Match': `"${target.digest}"` },
      });
      if (epoch !== this.scopeEpoch) return;
      if (!res.ok) {
        this.actionError = await extractApiError(res, `Retire failed (HTTP ${res.status})`);
        return;
      }
      this.actionSuccess = `Retired ${key}. New author discovery is disabled; existing publications remain usable and admin export stays available.`;
      this.confirmRetirePack = null;
      await this.loadPacks();
    } catch (err) {
      if (epoch !== this.scopeEpoch) return;
      this.actionError = err instanceof Error ? err.message : 'Retire request failed';
    } finally {
      if (epoch === this.scopeEpoch) {
        this.retiringKey = null;
      }
    }
  }

  private exportURL(pack: BuildPackSummary): string {
    return `${this.apiBase}/${encodeURIComponent(pack.id)}/${encodeURIComponent(pack.version)}/export`;
  }

  private renderAudienceBanner() {
    if (this.scope === 'project') {
      return html`
        <div class="audience-banner" role="region" aria-label="Catalog destination">
          <sl-icon name="archive"></sl-icon>
          <div>
            <div class="audience-title">Destination: Project-private Artifact Kits catalog</div>
            <div class="audience-desc">
              Project UUID: <span class="mono">${this.projectId}</span>. Installed artifact kits are
              visible only to live members and delegated agents of this project. All included source
              files are readable by project readers; warn before sharing exported output outside
              this project.
            </div>
          </div>
        </div>
      `;
    }
    return html`
      <div class="audience-banner" role="region" aria-label="Catalog destination">
        <sl-icon name="archive"></sl-icon>
        <div>
          <div class="audience-title">Destination: Hub-wide shared Artifact Kits catalog</div>
          <div class="audience-desc">
            Installed artifact kits are shared across every project on this Hub. All included source
            files are visible to authenticated catalog readers; Scion does not claim arbitrary
            source has been scanned free of secrets.
          </div>
        </div>
      </div>
    `;
  }

  private renderValidationPreview() {
    const v = this.validationResult;
    if (!v) return nothing;

    if (!v.valid) {
      return html`
        <div class="preview-box" role="alert">
          <div class="alert-box alert-error">
            <strong>Validation failed.</strong> Fix the issues below and re-validate before
            installing:
            <ul class="issue-list">
              ${(v.errors ?? []).map(
                (issue) =>
                  html`<li>
                    <span class="mono">${issue.path}</span> (${issue.code}): ${issue.message}
                  </li>`
              )}
            </ul>
          </div>
        </div>
      `;
    }

    const canInstall = v.collisionStatus !== 'conflict' && v.collisionStatus !== 'retired';

    return html`
      <div class="preview-box" role="region" aria-label="Validation preview">
        <div class="meta-grid">
          <div>
            <div class="meta-label">Kit ID &amp; Version</div>
            <div class="mono">${v.descriptor?.id}@${v.descriptor?.version}</div>
          </div>
          <div>
            <div class="meta-label">Title</div>
            <div>${v.descriptor?.title}</div>
          </div>
          <div>
            <div class="meta-label">Kind / Entry</div>
            <div class="mono">${v.descriptor?.kind} · ${v.descriptor?.entry}</div>
          </div>
          <div>
            <div class="meta-label">Destination &amp; Audience</div>
            <div>
              ${this.scope === 'hub'
                ? 'Hub-wide shared catalog (all projects & catalog readers)'
                : html`Project-private catalog (<span class="mono">${this.projectId}</span>; live
                    project members &amp; delegated agents)`}
            </div>
          </div>
          <div>
            <div class="meta-label">Canonical SHA-256 Digest</div>
            <div class="mono">${v.digest}</div>
          </div>
        </div>

        ${v.collisionStatus === 'identical'
          ? html`<div class="alert-box alert-success">
              Identical version and digest are already installed in this catalog (re-install is
              idempotent).
            </div>`
          : nothing}
        ${v.collisionStatus === 'conflict'
          ? html`<div class="alert-box alert-error">
              Version conflict: different bytes (digest
              <span class="mono">${v.existingDigest}</span>) are already installed at
              ${v.descriptor?.id}@${v.descriptor?.version}. Bump the version before installing.
            </div>`
          : nothing}
        ${v.collisionStatus === 'retired'
          ? html`<div class="alert-box alert-error">
              Retired version: ${v.descriptor?.id}@${v.descriptor?.version} was retired and remains
              permanently reserved. Bump the version to install a replacement.
            </div>`
          : nothing}
        ${v.hasScripts
          ? html`<div class="alert-box alert-warning">
              <strong>Contains JavaScript:</strong> ${(v.scriptFiles ?? []).join(', ')}. Static
              checks cannot prove dynamic script behavior.
            </div>`
          : nothing}
        ${(v.warnings ?? []).length > 0
          ? html`<ul class="issue-list">
              ${(v.warnings ?? []).map((w) => html`<li>${w.message}</li>`)}
            </ul>`
          : nothing}

        <div>
          <div class="meta-label">Files (${(v.files ?? []).length})</div>
          <ul class="file-list">
            ${(v.files ?? []).map(
              (f) => html`<li><span class="mono">${f.path}</span> (${f.size} B)</li>`
            )}
          </ul>
        </div>

        ${canInstall
          ? html`
              <div class="install-confirm">
                <label class="ack-label">
                  <input
                    type="checkbox"
                    .checked=${this.acknowledged}
                    @change=${(e: Event) => {
                      this.acknowledged = (e.target as HTMLInputElement).checked;
                    }}
                  />
                  <span>
                    I have reviewed the kit identity, digest, file list, and script warnings, and
                    confirm installing into
                    ${this.scope === 'hub'
                      ? 'the Hub-wide shared catalog (all included source may be visible to all Hub catalog readers)'
                      : `the project-private catalog for ${this.projectId} (all included source may be visible to members of this project)`}.
                  </span>
                </label>
                <div>
                  <sl-button
                    variant="primary"
                    size="small"
                    ?disabled=${!this.acknowledged || this.installing}
                    ?loading=${this.installing}
                    @click=${() => void this.handleInstall()}
                  >
                    <sl-icon slot="prefix" name="upload"></sl-icon>
                    Confirm &amp; Install
                  </sl-button>
                </div>
              </div>
            `
          : nothing}
      </div>
    `;
  }

  override render() {
    if (this.accessDenied) {
      return html`
        <div class="catalog-shell">
          <div class="alert-box alert-error" role="alert">
            ${this.loadError ?? 'You do not have permission to access this Artifact Kits catalog.'}
          </div>
        </div>
      `;
    }

    return html`
      <div class="catalog-shell">
        ${this.renderAudienceBanner()}
        ${this.actionError
          ? html`<div class="alert-box alert-error" role="alert">${this.actionError}</div>`
          : nothing}
        ${this.actionSuccess
          ? html`<div class="alert-box alert-success" role="status">${this.actionSuccess}</div>`
          : nothing}

        <div class="card">
          <div class="card-header">
            <h3 class="card-title">Validate &amp; Install Artifact Kit</h3>
          </div>
          <div class="upload-row">
            <input
              class="file-input"
              type="file"
              accept=".tgz,.tar.gz,application/gzip"
              aria-label="Select artifact kit archive"
              @change=${(e: Event) => this.handleFileChange(e)}
            />
            <sl-button
              variant="default"
              size="small"
              ?disabled=${!this.selectedFile || this.validating}
              ?loading=${this.validating}
              @click=${() => void this.handleValidate()}
            >
              <sl-icon slot="prefix" name="check-circle"></sl-icon>
              Validate Archive
            </sl-button>
          </div>
          ${this.renderValidationPreview()}
        </div>

        <div class="card">
          <div class="card-header">
            <h3 class="card-title">Installed Artifact Kits</h3>
            <sl-button
              variant="default"
              size="small"
              ?loading=${this.loading}
              @click=${() => void this.loadPacks()}
            >
              Refresh
            </sl-button>
          </div>

          ${this.loadError
            ? html`<div class="alert-box alert-error" role="alert">${this.loadError}</div>`
            : nothing}
          ${this.confirmRetirePack
            ? html`
                <div class="retire-panel" role="alertdialog" aria-label="Confirm retirement">
                  <div>
                    <strong>
                      Retire ${this.confirmRetirePack.id}@${this.confirmRetirePack.version}?
                    </strong>
                    Retirement withdraws this version from new author discovery and permanently
                    reserves its ID and version. It cannot recall already-downloaded copies, and
                    existing published artifacts remain usable. Admin export remains available.
                  </div>
                  <div class="row-actions">
                    <sl-button
                      variant="warning"
                      size="small"
                      ?loading=${this.retiringKey !== null}
                      @click=${() => void this.handleRetireConfirm()}
                    >
                      Confirm Retire
                    </sl-button>
                    <sl-button
                      variant="default"
                      size="small"
                      ?disabled=${this.retiringKey !== null}
                      @click=${() => {
                        this.confirmRetirePack = null;
                      }}
                    >
                      Cancel
                    </sl-button>
                  </div>
                </div>
              `
            : nothing}
          ${!this.loading && this.packs.length === 0 && !this.loadError
            ? html`<div class="empty-state">No artifact kits installed in this catalog yet.</div>`
            : html`
                <div class="table-wrap">
                  <table>
                    <thead>
                      <tr>
                        <th>Kit</th>
                        <th>Kind</th>
                        <th>Status</th>
                        <th>Digest</th>
                        <th>Installed</th>
                        <th>Actions</th>
                      </tr>
                    </thead>
                    <tbody>
                      ${this.packs.map(
                        (p) => html`
                          <tr>
                            <td>
                              <div class="mono">${p.id}@${p.version}</div>
                              <div>${p.title}</div>
                            </td>
                            <td class="mono">${p.kind}</td>
                            <td>
                              ${p.retiredAt
                                ? html`<sl-badge variant="neutral">Retired</sl-badge>`
                                : html`<sl-badge variant="success">Active</sl-badge>`}
                            </td>
                            <td class="mono">${p.digest.slice(0, 12)}</td>
                            <td>${formatRelativeTime(p.installedAt)}</td>
                            <td>
                              <div class="row-actions">
                                <sl-button
                                  size="small"
                                  variant="default"
                                  href=${this.exportURL(p)}
                                  download="${p.id}-${p.version}.scion-build-pack.tgz"
                                >
                                  <sl-icon slot="prefix" name="download"></sl-icon>
                                  Export
                                </sl-button>
                                ${!p.retiredAt
                                  ? html`
                                      <sl-button
                                        size="small"
                                        variant="warning"
                                        @click=${() => {
                                          this.confirmRetirePack = p;
                                        }}
                                      >
                                        Retire
                                      </sl-button>
                                    `
                                  : nothing}
                              </div>
                            </td>
                          </tr>
                        `
                      )}
                    </tbody>
                  </table>
                </div>
              `}
        </div>
      </div>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-artifact-build-pack-catalog': ScionArtifactBuildPackCatalog;
  }
}
