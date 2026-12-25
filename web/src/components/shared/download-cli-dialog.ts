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
 * Authenticated user-facing "Download CLI" dialog (ptone/scion#12743).
 *
 * Lazily loaded from the header user menu when `hub.cli_releases` is enabled
 * and the Hub has active CLI release hosting. All release metadata is rendered
 * with safe Lit bindings only (no innerHTML / unsafeHTML).
 */

import { LitElement, html, css, nothing } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';

import { apiFetch, extractApiError } from '../../client/api.js';
import { DialogKeyboardController, keyboardSafeDialogStyles } from './dialog-keyboard.js';

export interface CLIReleaseManifestAsset {
  filename: string;
  size: number;
  sha256: string;
  url: string;
}

export interface CLIReleaseManifest {
  schema_version: number;
  hub_version: string;
  version: string;
  channel: string;
  published_at?: string;
  origin: string;
  checksums_url: string;
  assets: Record<string, CLIReleaseManifestAsset>;
}

interface AllowedTargetMeta {
  key: string;
  os: string;
  arch: string;
  label: string;
}

const ALLOWED_TARGETS: readonly AllowedTargetMeta[] = [
  { key: 'darwin/arm64', os: 'darwin', arch: 'arm64', label: 'macOS (Apple Silicon / arm64)' },
  { key: 'darwin/amd64', os: 'darwin', arch: 'amd64', label: 'macOS (Intel / amd64)' },
  { key: 'linux/amd64', os: 'linux', arch: 'amd64', label: 'Linux (x86_64 / amd64)' },
  { key: 'linux/arm64', os: 'linux', arch: 'arm64', label: 'Linux (ARM64 / arm64)' },
  { key: 'windows/amd64', os: 'windows', arch: 'amd64', label: 'Windows (x86_64 / amd64)' },
  { key: 'windows/arm64', os: 'windows', arch: 'arm64', label: 'Windows (ARM64 / arm64)' },
];

/**
 * Best-effort detection of the user's likely OS/arch target key from browser
 * userAgent/platform strings. Returns null when uncertain.
 */
export function detectLikelyPlatform(userAgent = '', platform = ''): string | null {
  const ua = userAgent.toLowerCase();
  const plat = platform.toLowerCase();
  const combined = `${ua} ${plat}`;

  const isArm =
    combined.includes('arm64') ||
    combined.includes('aarch64') ||
    combined.includes('apple silicon');

  if (combined.includes('mac os') || combined.includes('macintosh') || plat.includes('mac')) {
    // Modern Safari/Chrome on Apple Silicon report Intel in UA; prefer arm64
    // when arm is explicitly indicated, otherwise arm64 on macOS is the most
    // common current target while still listing both.
    return isArm ? 'darwin/arm64' : 'darwin/arm64';
  }
  if (combined.includes('windows') || plat.includes('win')) {
    return isArm ? 'windows/arm64' : 'windows/amd64';
  }
  if (combined.includes('linux') || plat.includes('linux')) {
    return isArm ? 'linux/arm64' : 'linux/amd64';
  }
  return null;
}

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

let cachedManifest: CLIReleaseManifest | null = null;
let inflightManifestPromise: Promise<CLIReleaseManifest | null> | null = null;

/** Resets the cached active CLI manifest (for tests). */
export function resetActiveCLIManifestCache(): void {
  cachedManifest = null;
  inflightManifestPromise = null;
}

/**
 * Fetches GET /api/v1/cli-releases/manifest and returns the active manifest
 * when Hub CLI hosting is enabled with at least one asset, or null otherwise.
 * Only non-null manifests are memoized so enabling CLI hosting in Admin
 * Maintenance takes effect on subsequent navigation without a full reload.
 */
export function fetchActiveCLIManifest(): Promise<CLIReleaseManifest | null> {
  if (cachedManifest) {
    return Promise.resolve(cachedManifest);
  }
  inflightManifestPromise ??= apiFetch('/api/v1/cli-releases/manifest')
    .then(async (resp) => {
      if (!resp.ok) return null;
      const data = (await resp.json()) as CLIReleaseManifest;
      if (data?.version && data.assets && Object.keys(data.assets).length > 0) {
        cachedManifest = data;
        return data;
      }
      return null;
    })
    .catch(() => null)
    .finally(() => {
      inflightManifestPromise = null;
    });
  return inflightManifestPromise;
}

/**
 * Opens (or re-opens) a singleton `<scion-download-cli-dialog>` attached to
 * `document.body`. Kept in this lazy module so `header.ts` (`assets/main.js`)
 * pays virtually zero bundle cost.
 */
export function openDownloadCLIDialog(): void {
  if (typeof document === 'undefined') return;
  let dialog = document.querySelector<ScionDownloadCLIDialog>('scion-download-cli-dialog');
  if (!dialog) {
    dialog = document.createElement('scion-download-cli-dialog');
    document.body.appendChild(dialog);
  }
  dialog.manifest = null;
  dialog.open = true;
}

@customElement('scion-download-cli-dialog')
export class ScionDownloadCLIDialog extends LitElement {
  @property({ type: Boolean })
  open = false;

  @property({ type: Object })
  manifest: CLIReleaseManifest | null = null;

  @state()
  private loading = false;

  @state()
  private error: string | null = null;

  readonly _dialogKeyboard = new DialogKeyboardController(this);

  static override styles = [
    keyboardSafeDialogStyles,
    css`
      :host {
        display: block;
      }

      .dialog-body {
        display: flex;
        flex-direction: column;
        gap: 1rem;
      }

      .release-meta {
        display: flex;
        flex-wrap: wrap;
        align-items: center;
        gap: 0.5rem;
        font-size: 0.875rem;
        color: var(--scion-text-muted);
      }

      .release-tag {
        font-family: var(--scion-font-mono);
        font-weight: 600;
        color: var(--scion-text);
      }

      .asset-list {
        display: flex;
        flex-direction: column;
        gap: 0.5rem;
      }

      .asset-row {
        display: flex;
        align-items: center;
        justify-content: space-between;
        gap: 0.75rem;
        padding: 0.625rem 0.75rem;
        border: 1px solid var(--scion-border);
        border-radius: var(--scion-radius);
        background: var(--scion-surface);
      }

      .asset-row.recommended {
        border-color: var(--scion-primary);
        background: var(--scion-bg-subtle);
      }

      .asset-info {
        display: flex;
        flex-direction: column;
        gap: 0.125rem;
        min-width: 0;
      }

      .asset-label {
        display: flex;
        align-items: center;
        gap: 0.5rem;
        font-weight: 500;
        color: var(--scion-text);
      }

      .asset-detail {
        font-family: var(--scion-font-mono);
        font-size: 0.75rem;
        color: var(--scion-text-muted);
        overflow: hidden;
        text-overflow: ellipsis;
        white-space: nowrap;
      }

      .download-link {
        display: inline-flex;
        align-items: center;
        gap: 0.375rem;
        padding: 0.375rem 0.75rem;
        border-radius: var(--scion-radius);
        background: var(--scion-primary);
        color: var(--scion-primary-contrast, var(--scion-bg));
        text-decoration: none;
        font-size: 0.8125rem;
        font-weight: 500;
        white-space: nowrap;
      }

      .download-link:hover {
        opacity: 0.9;
      }

      .checksums-row {
        display: flex;
        align-items: center;
        justify-content: space-between;
        gap: 0.5rem;
        padding-top: 0.5rem;
        border-top: 1px solid var(--scion-border);
        font-size: 0.8125rem;
      }

      .checksums-link {
        display: inline-flex;
        align-items: center;
        gap: 0.375rem;
        color: var(--scion-primary);
        text-decoration: none;
        font-family: var(--scion-font-mono);
      }

      .checksums-link:hover {
        text-decoration: underline;
      }

      .post-download-hint {
        padding: 0.75rem;
        border-radius: var(--scion-radius);
        background: var(--scion-bg-subtle);
        border: 1px solid var(--scion-border);
        font-size: 0.8125rem;
        color: var(--scion-text-muted);
      }

      .post-download-hint code {
        display: block;
        margin-top: 0.375rem;
        padding: 0.375rem 0.5rem;
        border-radius: var(--scion-radius-sm);
        background: var(--scion-surface);
        color: var(--scion-text);
        font-family: var(--scion-font-mono);
        font-size: 0.8125rem;
      }

      .loading-box,
      .error-box {
        display: flex;
        align-items: center;
        gap: 0.5rem;
        padding: 1rem 0;
        font-size: 0.875rem;
        color: var(--scion-text-muted);
      }

      .error-box {
        color: var(--scion-danger);
      }
    `,
  ];

  override updated(changed: Map<string, unknown>): void {
    if (changed.has('open') && this.open && !this.manifest && !this.loading) {
      void this.loadManifest();
    }
  }

  async loadManifest(): Promise<void> {
    this.loading = true;
    this.error = null;
    try {
      const resp = await apiFetch('/api/v1/cli-releases/manifest');
      if (!resp.ok) {
        this.error = await extractApiError(resp, 'Failed to load CLI release manifest');
        return;
      }
      this.manifest = (await resp.json()) as CLIReleaseManifest;
    } catch (err) {
      this.error = err instanceof Error ? err.message : 'Failed to load CLI release manifest';
    } finally {
      this.loading = false;
    }
  }

  private handleDialogHide(e: Event): void {
    if (e.target !== e.currentTarget) return;
    this.open = false;
    this.dispatchEvent(new CustomEvent('dialog-close', { bubbles: true, composed: true }));
  }

  private getRecommendedKey(): string | null {
    if (typeof navigator === 'undefined') return null;
    return detectLikelyPlatform(navigator.userAgent || '', navigator.platform || '');
  }

  override render() {
    const manifest = this.manifest;
    const recommendedKey = this.getRecommendedKey();

    return html`
      <sl-dialog
        label="Download Scion CLI"
        ?open=${this.open}
        @sl-hide=${this.handleDialogHide}
        @sl-after-hide=${this.handleDialogHide}
      >
        <div class="dialog-body">
          ${this.loading
            ? html`<div class="loading-box">
                <sl-spinner></sl-spinner>
                <span>Loading available CLI binaries...</span>
              </div>`
            : this.error
              ? html`<div class="error-box">
                  <sl-icon name="exclamation-triangle"></sl-icon>
                  <span>${this.error}</span>
                </div>`
              : manifest
                ? this.renderManifest(manifest, recommendedKey)
                : html`<div class="loading-box">
                    No CLI release is currently hosted by this Hub.
                  </div>`}
        </div>

        <sl-button slot="footer" variant="neutral" @click=${() => (this.open = false)}>
          Close
        </sl-button>
      </sl-dialog>
    `;
  }

  private renderManifest(manifest: CLIReleaseManifest, recommendedKey: string | null) {
    const tag = manifest.version;
    const encodedTag = encodeURIComponent(tag);
    const available = ALLOWED_TARGETS.filter((t) => Boolean(manifest.assets?.[t.key]));
    // Sort recommended platform first for quick bootstrapping.
    const sorted = [...available].sort((a, b) => {
      if (a.key === recommendedKey) return -1;
      if (b.key === recommendedKey) return 1;
      return 0;
    });

    return html`
      <div class="release-meta">
        <span>Release:</span>
        <span class="release-tag">${tag}</span>
        ${manifest.channel
          ? html`<sl-badge variant="neutral">${manifest.channel}</sl-badge>`
          : nothing}
        ${manifest.origin
          ? html`<sl-badge variant="primary">${manifest.origin}</sl-badge>`
          : nothing}
      </div>

      ${sorted.length === 0
        ? html`<div class="loading-box">No platform archives are available for ${tag}.</div>`
        : html`
            <div class="asset-list">
              ${sorted.map((target) => {
                const asset = manifest.assets[target.key];
                const isRec = target.key === recommendedKey;
                const downloadHref = `/api/v1/cli-releases/${encodedTag}/assets/${encodeURIComponent(target.os)}/${encodeURIComponent(target.arch)}`;
                return html`
                  <div class="asset-row ${isRec ? 'recommended' : ''}">
                    <div class="asset-info">
                      <div class="asset-label">
                        <span>${target.label}</span>
                        ${isRec
                          ? html`<sl-badge variant="primary" pill>Recommended</sl-badge>`
                          : nothing}
                      </div>
                      <div class="asset-detail">
                        ${asset.filename} · ${formatBytes(asset.size)}
                        ${asset.sha256 ? ` · sha256:${asset.sha256.slice(0, 12)}…` : ''}
                      </div>
                    </div>
                    <a class="download-link" href=${downloadHref} download=${asset.filename}>
                      <sl-icon name="download"></sl-icon>
                      Download
                    </a>
                  </div>
                `;
              })}
            </div>
          `}

      <div class="checksums-row">
        <span>Verify archive integrity:</span>
        <a
          class="checksums-link"
          href=${`/api/v1/cli-releases/${encodedTag}/SHA256SUMS`}
          download="SHA256SUMS"
        >
          <sl-icon name="shield-check"></sl-icon>
          SHA256SUMS
        </a>
      </div>

      <div class="post-download-hint">
        After installing the binary, configure future CLI updates to stay in sync with this Hub:
        <code>scion config set cli.update.source hub</code>
      </div>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-download-cli-dialog': ScionDownloadCLIDialog;
  }
}
