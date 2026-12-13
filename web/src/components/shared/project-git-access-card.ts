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
 * Project Git access card (`<scion-project-git-access-card>`).
 *
 * Lives on Project -> Settings when either `git.project_ssh_key` or
 * `scm.multi_provider` is enabled (ptone/scion#1421, Track B P7c + Track A P8b).
 * Each subsection is gated independently:
 * - Provider HTTPS tokens (`showProviderTokens`, behind `scm.multi_provider`):
 *   reads secret metadata only (`GET /api/v1/projects/{id}/secrets`, never
 *   values), matches each provider's default key and convention keys
 *   (`GH_*`, `GL_*`, `ADO_*`, `BB_*`), and links admins to the Secrets tab.
 * - SSH deploy key & host-key pin (`showSSHKey`, behind `git.project_ssh_key`):
 *   - Reads `GET /api/v1/projects/{id}/git/ssh-key`.
 *     - 404 "Project SSH key not found" -> empty state (no key configured).
 *     - 404 "route not found" (experiment disabled server-side) -> hide SSH
 *       subsection (and the whole card if provider tokens are also off).
 *   - Mutates via `PUT/DELETE /api/v1/projects/{id}/git/ssh-key`,
 *     `PUT /api/v1/projects/{id}/git/ssh-known-hosts`, and
 *     `POST /api/v1/projects/{id}/git/ssh-known-hosts/scan`.
 *   - Never echoes uploaded private keys; clears private-key input on submit and
 *     dialog close.
 *   - Never auto-pins scanned host keys (no TOFU): shows fingerprints and waits
 *     for explicit confirmation before PUT.
 *   - On 409 version conflict, reloads current key state and notifies the user.
 * - Non-admins (`canEdit = false`) see a read-only view with no mutating controls.
 */

import { LitElement, html, css, nothing, type PropertyValues } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';
import { DialogKeyboardController, keyboardSafeDialogStyles } from './dialog-keyboard.js';

import { apiFetch, extractApiError } from '../../client/api.js';
import { extractGitRemoteHost } from '../../client/git-remote.js';
import { SCM_PROVIDERS, matchProviderSecretKeys } from '../../shared/scm.js';
import { copyToClipboard, showCopyFailedToast } from '../../utils/clipboard.js';
import { formatInstant } from '../../utils/time.js';
import { showToast } from '../../utils/toast.js';

export interface ProjectGitSSHKey {
  project_id: string;
  public_key: string;
  fingerprint: string;
  key_type: string;
  version: number;
  created_by?: string | undefined;
  created_at: string;
  rotated_at?: string | undefined;
  known_hosts?: string | undefined;
  known_hosts_source?: string | undefined;
}

export interface ProjectGitSSHKnownHostsResponse {
  project_id: string;
  version: number;
  known_hosts?: string | undefined;
  known_hosts_source?: string | undefined;
}

export interface ScannedSSHHostKey {
  key_type: string;
  fingerprint: string;
  public_key: string;
  known_hosts_line: string;
}

export interface ScanSSHHostKeysResponse {
  host: string;
  port: number;
  keys: ScannedSSHHostKey[];
  known_hosts: string;
}

/**
 * Returns true when a 404 response from `/git/ssh-key` indicates that no key
 * has been configured yet for the project (as opposed to the route being
 * disabled because the experiment is off).
 */
function isNoKeyConfiguredNotFound(message: string): boolean {
  return message.toLowerCase().includes('project ssh key');
}

function parseKnownHostsLineHosts(line: string): Array<{ host: string; port: number }> {
  const trimmed = line.trim();
  if (!trimmed || trimmed.startsWith('#')) return [];
  const firstToken = trimmed.split(/\s+/)[0] ?? '';
  if (!firstToken || firstToken.startsWith('@') || firstToken.startsWith('|')) return [];
  const results: Array<{ host: string; port: number }> = [];
  for (const part of firstToken.split(',')) {
    const entry = part.trim();
    if (!entry) continue;
    const bracketMatch = /^\[([^\]]+)\]:(\d+)$/.exec(entry);
    if (bracketMatch) {
      const port = Number.parseInt(bracketMatch[2] ?? '', 10);
      if (Number.isInteger(port) && port >= 1 && port <= 65535) {
        results.push({ host: (bracketMatch[1] ?? '').toLowerCase(), port });
      }
      continue;
    }
    results.push({ host: entry.toLowerCase(), port: 22 });
  }
  return results;
}

@customElement('scion-project-git-access-card')
export class ScionProjectGitAccessCard extends LitElement {
  readonly _dialogKeyboard = new DialogKeyboardController(this);
  @property({ type: String })
  projectId = '';

  @property({ type: String })
  gitRemote = '';

  @property({ type: Boolean })
  canEdit = false;

  /** Whether to show the SSH deploy key & host-key pin subsection (`git.project_ssh_key`). */
  @property({ type: Boolean })
  showSSHKey = true;

  /** Whether to show the per-provider HTTPS token status subsection (`scm.multi_provider`). */
  @property({ type: Boolean })
  showProviderTokens = false;

  @state() private loading = true;
  @state() private hiddenByServer = false;
  @state() private key: ProjectGitSSHKey | null = null;

  // Provider HTTPS token metadata state (key names only, never secret values)
  @state() private secretsLoading = false;
  @state() private secretsLoaded = false;
  @state() private secretKeys: string[] = [];
  @state() private secretsError: string | null = null;
  @state() private secretsForbidden = false;
  @state() private errorMessage: string | null = null;
  @state() private conflictMessage: string | null = null;
  @state() private savingKey = false;
  @state() private removingKey = false;
  @state() private savingKnownHosts = false;
  @state() private copiedPublicKey = false;

  // Upload / Rotate dialog state
  @state() private keyDialogOpen = false;
  @state() private keyDialogMode: 'upload' | 'rotate-generate' | 'rotate-upload' = 'upload';
  @state() private privateKeyInput = '';
  @state() private keyDialogError: string | null = null;

  // Remove confirm dialog state
  @state() private removeDialogOpen = false;

  // Host-key scan dialog state
  @state() private scanDialogOpen = false;
  @state() private scanHostInput = '';
  @state() private scanPortInput = '22';
  @state() private scanning = false;
  @state() private scanError: string | null = null;
  @state() private scanResult: ScanSSHHostKeysResponse | null = null;

  // Manual known_hosts paste dialog state
  @state() private pasteDialogOpen = false;
  @state() private knownHostsInput = '';
  @state() private pasteDialogError: string | null = null;

  // Clear pin confirm dialog state
  @state() private clearPinDialogOpen = false;

  private loadSeq = 0;
  private secretsLoadSeq = 0;
  private copiedTimer: ReturnType<typeof setTimeout> | null = null;

  static override styles = css`
    ${keyboardSafeDialogStyles}

    :host {
      display: block;
    }

    .section {
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-lg);
      padding: 1.5rem;
      margin-bottom: 1.5rem;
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
      margin: 0.25rem 0 0 0;
    }

    .remote-header-row {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 0.75rem;
      flex-wrap: wrap;
      padding: 0.5rem 0.75rem;
      margin-bottom: 1rem;
      background: var(--scion-bg-subtle);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      font-size: 0.8125rem;
    }

    .remote-header-value {
      display: inline-flex;
      align-items: center;
      gap: 0.4rem;
      color: var(--scion-text-secondary);
      min-width: 0;
    }

    .remote-header-value code {
      font-family: var(--scion-font-mono);
      color: var(--scion-text);
      word-break: break-all;
    }

    .change-remote-link {
      color: var(--scion-primary);
      text-decoration: none;
      font-weight: 500;
      white-space: nowrap;
    }

    .change-remote-link:hover {
      text-decoration: underline;
    }

    .subsection {
      padding-top: 1rem;
      border-top: 1px solid var(--scion-border);
    }

    .subsection:first-of-type {
      padding-top: 0;
      border-top: none;
    }

    .subsection + .subsection {
      margin-top: 1.25rem;
    }

    .subsection-header {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 0.75rem;
      flex-wrap: wrap;
      margin-bottom: 0.75rem;
    }

    .subsection-title {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      font-size: 0.9375rem;
      font-weight: 600;
      color: var(--scion-text);
      margin: 0;
    }

    .subsection-title sl-icon {
      color: var(--scion-text-muted);
    }

    .actions-row {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      flex-wrap: wrap;
    }

    .alert-stack {
      display: flex;
      flex-direction: column;
      gap: 0.75rem;
      margin-bottom: 1rem;
    }

    .loading-state {
      display: flex;
      align-items: center;
      gap: 0.625rem;
      padding: 1rem 0;
      color: var(--scion-text-muted);
      font-size: 0.875rem;
    }

    .empty-state {
      display: flex;
      flex-direction: column;
      gap: 0.75rem;
      padding: 1.25rem;
      background: var(--scion-bg-subtle);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
    }

    .empty-state p {
      margin: 0;
      font-size: 0.875rem;
      color: var(--scion-text-secondary);
    }

    .public-key-box {
      display: flex;
      align-items: flex-start;
      gap: 0.75rem;
      padding: 0.75rem 0.875rem;
      background: var(--scion-bg-subtle);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      margin-bottom: 0.5rem;
    }

    .public-key-code {
      flex: 1;
      min-width: 0;
      font-family: var(--scion-font-mono);
      font-size: 0.8125rem;
      color: var(--scion-text);
      word-break: break-all;
      white-space: pre-wrap;
      margin: 0;
      line-height: 1.45;
    }

    .deploy-hint {
      display: flex;
      align-items: center;
      gap: 0.375rem;
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
      margin: 0 0 1rem 0;
    }

    .meta-grid {
      display: grid;
      grid-template-columns: repeat(auto-fit, minmax(200px, 1fr));
      gap: 0.75rem 1.25rem;
      margin: 0;
    }

    .meta-item {
      display: flex;
      flex-direction: column;
      gap: 0.125rem;
      min-width: 0;
    }

    .meta-label {
      font-size: 0.75rem;
      font-weight: 500;
      color: var(--scion-text-muted);
      text-transform: uppercase;
      letter-spacing: 0.03em;
    }

    .meta-value {
      margin: 0;
      font-size: 0.875rem;
      color: var(--scion-text);
      word-break: break-all;
    }

    .meta-value.mono {
      font-family: var(--scion-font-mono);
      font-size: 0.8125rem;
    }

    .known-hosts-block {
      font-family: var(--scion-font-mono);
      font-size: 0.8125rem;
      background: var(--scion-bg-subtle);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      padding: 0.75rem 0.875rem;
      margin: 0.5rem 0 0 0;
      color: var(--scion-text);
      overflow-x: auto;
      white-space: pre;
      line-height: 1.45;
    }

    .known-hosts-note {
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
      margin: 0.375rem 0 0 0;
    }

    .readonly-note {
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
      margin: 0.75rem 0 0 0;
      display: flex;
      align-items: center;
      gap: 0.375rem;
    }

    .dialog-body {
      display: flex;
      flex-direction: column;
      gap: 0.875rem;
    }

    .dialog-body p {
      margin: 0;
      font-size: 0.875rem;
      color: var(--scion-text-secondary);
      line-height: 1.5;
    }

    .scan-form-row {
      display: grid;
      grid-template-columns: 1fr 100px auto;
      gap: 0.5rem;
      align-items: end;
    }

    .scanned-keys-list {
      display: flex;
      flex-direction: column;
      gap: 0.5rem;
    }

    .scanned-key-row {
      padding: 0.625rem 0.75rem;
      background: var(--scion-bg-subtle);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      display: flex;
      flex-direction: column;
      gap: 0.25rem;
    }

    .scanned-key-type {
      font-size: 0.75rem;
      font-weight: 600;
      color: var(--scion-text-secondary);
    }

    .scanned-key-fp {
      font-family: var(--scion-font-mono);
      font-size: 0.8125rem;
      color: var(--scion-text);
      word-break: break-all;
    }

    .dialog-footer {
      display: flex;
      justify-content: flex-end;
      gap: 0.5rem;
    }

    .rotate-mode-group {
      margin-bottom: 0.25rem;
    }

    sl-textarea::part(textarea) {
      font-family: var(--scion-font-mono);
      font-size: 0.8125rem;
    }

    .provider-token-list {
      display: flex;
      flex-direction: column;
      gap: 0.5rem;
    }

    .provider-token-row {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 0.75rem;
      padding: 0.625rem 0.875rem;
      background: var(--scion-bg-subtle);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      flex-wrap: wrap;
    }

    .provider-token-info {
      display: flex;
      align-items: center;
      gap: 0.625rem;
      min-width: 0;
      flex: 1;
    }

    .provider-token-info sl-icon {
      font-size: 1.125rem;
      color: var(--scion-text-secondary);
      flex-shrink: 0;
    }

    .provider-token-text {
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

    .provider-token-keys {
      font-size: 0.75rem;
      color: var(--scion-text-muted);
      display: flex;
      align-items: center;
      gap: 0.375rem;
      flex-wrap: wrap;
    }

    .provider-token-keys code {
      font-family: var(--scion-font-mono);
      font-size: 0.75rem;
      color: var(--scion-text-secondary);
    }

    .provider-token-status {
      display: flex;
      align-items: center;
      gap: 0.375rem;
      flex-wrap: wrap;
      flex-shrink: 0;
    }

    .provider-token-note {
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
      margin: 0.625rem 0 0 0;
      line-height: 1.45;
    }

    @media (max-width: 600px) {
      .scan-form-row {
        grid-template-columns: 1fr;
      }
    }
  `;

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    if (this.copiedTimer !== null) {
      clearTimeout(this.copiedTimer);
      this.copiedTimer = null;
    }
    this.privateKeyInput = '';
  }

  protected override updated(changed: PropertyValues): void {
    const projectChanged = changed.has('projectId');
    if (this.projectId && this.showSSHKey && (projectChanged || changed.has('showSSHKey'))) {
      void this.loadKey();
    } else if (changed.has('showSSHKey') && !this.showSSHKey) {
      this.loading = false;
    }
    if (
      this.projectId &&
      this.showProviderTokens &&
      (projectChanged || changed.has('showProviderTokens'))
    ) {
      this.secretsLoaded = false;
      void this.loadSecretMetadata();
    }
  }

  private get secretsUrl(): string {
    return `/api/v1/projects/${encodeURIComponent(this.projectId)}/secrets`;
  }

  private get sshKeyUrl(): string {
    return `/api/v1/projects/${encodeURIComponent(this.projectId)}/git/ssh-key`;
  }

  private get knownHostsUrl(): string {
    return `/api/v1/projects/${encodeURIComponent(this.projectId)}/git/ssh-known-hosts`;
  }

  private get knownHostsScanUrl(): string {
    return `/api/v1/projects/${encodeURIComponent(this.projectId)}/git/ssh-known-hosts/scan`;
  }

  public async loadKey(): Promise<void> {
    if (!this.projectId) return;
    const seq = ++this.loadSeq;
    this.loading = true;
    this.errorMessage = null;

    try {
      const response = await apiFetch(this.sshKeyUrl);
      if (seq !== this.loadSeq) return;

      if (response.status === 404) {
        const msg = await extractApiError(response, 'Not found');
        if (seq !== this.loadSeq) return;
        if (isNoKeyConfiguredNotFound(msg)) {
          this.hiddenByServer = false;
          this.key = null;
        } else {
          // Experiment disabled on server ("route not found") or project missing.
          this.hiddenByServer = true;
          this.key = null;
        }
        return;
      }

      if (!response.ok) {
        const msg = await extractApiError(response, 'Failed to load SSH key settings');
        if (seq !== this.loadSeq) return;
        this.errorMessage = msg;
        return;
      }

      const data = (await response.json()) as ProjectGitSSHKey;
      if (seq !== this.loadSeq) return;
      this.hiddenByServer = false;
      this.key = data;
    } catch {
      if (seq !== this.loadSeq) return;
      this.errorMessage = 'Failed to load SSH key settings.';
    } finally {
      if (seq === this.loadSeq) {
        this.loading = false;
      }
    }
  }

  private async handleConflict(): Promise<void> {
    this.conflictMessage =
      'This SSH key was modified concurrently by another request. The latest state has been loaded—please review and retry your change.';
    await this.loadKey();
  }

  private async handleCopyPublicKey(): Promise<void> {
    if (!this.key?.public_key) return;
    const ok = await copyToClipboard(this.key.public_key);
    if (!ok) {
      showCopyFailedToast();
      return;
    }
    this.copiedPublicKey = true;
    if (this.copiedTimer !== null) {
      clearTimeout(this.copiedTimer);
    }
    this.copiedTimer = setTimeout(() => {
      this.copiedPublicKey = false;
      this.copiedTimer = null;
    }, 2000);
  }

  private async handleGenerateNew(): Promise<void> {
    if (!this.canEdit || this.savingKey) return;
    this.savingKey = true;
    this.errorMessage = null;
    this.conflictMessage = null;

    try {
      const response = await apiFetch(this.sshKeyUrl, {
        method: 'PUT',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
          generate: true,
          expected_version: 0,
        }),
      });

      if (response.status === 404) {
        this.hiddenByServer = true;
        return;
      }

      if (response.status === 409) {
        await this.handleConflict();
        return;
      }

      if (!response.ok) {
        this.errorMessage = await extractApiError(response, 'Failed to generate SSH key');
        return;
      }

      this.key = (await response.json()) as ProjectGitSSHKey;
      showToast('SSH deploy key generated', 'success');
    } catch {
      this.errorMessage = 'Failed to generate SSH key.';
    } finally {
      this.savingKey = false;
    }
  }

  private openUploadDialog(): void {
    this.keyDialogMode = 'upload';
    this.privateKeyInput = '';
    this.keyDialogError = null;
    this.keyDialogOpen = true;
  }

  private openRotateDialog(): void {
    this.keyDialogMode = 'rotate-generate';
    this.privateKeyInput = '';
    this.keyDialogError = null;
    this.keyDialogOpen = true;
  }

  private closeKeyDialog(): void {
    this.keyDialogOpen = false;
    this.privateKeyInput = '';
    this.keyDialogError = null;
  }

  private async handleSubmitKeyDialog(): Promise<void> {
    if (!this.canEdit || this.savingKey) return;
    const isRotate =
      this.keyDialogMode === 'rotate-generate' || this.keyDialogMode === 'rotate-upload';
    const isGenerate = this.keyDialogMode === 'rotate-generate';
    const expectedVersion = isRotate ? (this.key?.version ?? 0) : 0;

    let payload: Record<string, unknown>;
    if (isGenerate) {
      payload = { generate: true, expected_version: expectedVersion };
    } else {
      const keyMaterial = this.privateKeyInput.trim();
      if (!keyMaterial) {
        this.keyDialogError = 'Paste an OpenSSH private key in PEM format.';
        return;
      }
      payload = { private_key: keyMaterial, expected_version: expectedVersion };
    }

    // Clear the private key field immediately on submit so key bytes never linger.
    this.privateKeyInput = '';
    this.savingKey = true;
    this.keyDialogError = null;
    this.errorMessage = null;
    this.conflictMessage = null;

    try {
      const response = await apiFetch(this.sshKeyUrl, {
        method: 'PUT',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(payload),
      });

      if (response.status === 404) {
        this.closeKeyDialog();
        this.hiddenByServer = true;
        return;
      }

      if (response.status === 409) {
        this.closeKeyDialog();
        await this.handleConflict();
        return;
      }

      if (!response.ok) {
        this.keyDialogError = await extractApiError(
          response,
          isRotate ? 'Failed to rotate SSH key' : 'Failed to upload SSH key'
        );
        return;
      }

      this.key = (await response.json()) as ProjectGitSSHKey;
      this.closeKeyDialog();
      showToast(isRotate ? 'SSH deploy key rotated' : 'SSH deploy key uploaded', 'success');
    } catch {
      this.keyDialogError = isRotate ? 'Failed to rotate SSH key.' : 'Failed to upload SSH key.';
    } finally {
      this.privateKeyInput = '';
      this.savingKey = false;
    }
  }

  private openRemoveDialog(): void {
    this.removeDialogOpen = true;
  }

  private closeRemoveDialog(): void {
    this.removeDialogOpen = false;
  }

  private async handleConfirmRemove(): Promise<void> {
    if (!this.canEdit || this.removingKey) return;
    this.removingKey = true;
    this.errorMessage = null;
    this.conflictMessage = null;

    try {
      const response = await apiFetch(this.sshKeyUrl, {
        method: 'DELETE',
      });

      if (response.status === 404) {
        const msg = await extractApiError(response, 'Not found');
        this.removeDialogOpen = false;
        if (isNoKeyConfiguredNotFound(msg)) {
          this.key = null;
        } else {
          this.hiddenByServer = true;
        }
        return;
      }

      if (!response.ok) {
        this.removeDialogOpen = false;
        this.errorMessage = await extractApiError(response, 'Failed to remove SSH key');
        return;
      }

      this.key = null;
      this.removeDialogOpen = false;
      showToast('SSH deploy key removed', 'success');
    } catch {
      this.removeDialogOpen = false;
      this.errorMessage = 'Failed to remove SSH key.';
    } finally {
      this.removingKey = false;
    }
  }

  private openScanDialog(): void {
    const parsed = this.gitRemote ? extractGitRemoteHost(this.gitRemote) : null;
    this.scanHostInput = parsed?.host ?? '';
    this.scanPortInput = String(parsed?.port ?? 22);
    this.scanError = null;
    this.scanResult = null;
    this.scanDialogOpen = true;
  }

  private closeScanDialog(): void {
    this.scanDialogOpen = false;
    this.scanError = null;
    this.scanResult = null;
  }

  private async handleRunScan(): Promise<void> {
    if (!this.canEdit || this.scanning) return;
    const host = this.scanHostInput.trim();
    if (!host) {
      this.scanError = 'Enter a hostname to scan.';
      return;
    }
    const portNum = Number.parseInt(this.scanPortInput.trim() || '22', 10);
    if (!Number.isInteger(portNum) || portNum < 1 || portNum > 65535) {
      this.scanError = 'Port must be between 1 and 65535.';
      return;
    }

    this.scanning = true;
    this.scanError = null;
    this.scanResult = null;

    try {
      const response = await apiFetch(this.knownHostsScanUrl, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ host, port: portNum }),
      });

      if (!response.ok) {
        this.scanError = await extractApiError(response, 'Failed to scan SSH host keys');
        return;
      }

      this.scanResult = (await response.json()) as ScanSSHHostKeysResponse;
    } catch {
      this.scanError = 'Failed to scan SSH host keys.';
    } finally {
      this.scanning = false;
    }
  }

  private async handleConfirmScannedPin(): Promise<void> {
    if (!this.canEdit || !this.key || !this.scanResult || this.savingKnownHosts) return;
    const scannedHost = this.scanResult.host;
    const ok = await this.saveKnownHosts(this.scanResult.known_hosts, 'scanned');
    if (ok) {
      this.closeScanDialog();
      showToast(`Pinned host keys for ${scannedHost}`, 'success');
    }
  }

  private openPasteDialog(): void {
    this.knownHostsInput = this.key?.known_hosts ?? '';
    this.pasteDialogError = null;
    this.pasteDialogOpen = true;
  }

  private closePasteDialog(): void {
    this.pasteDialogOpen = false;
    this.pasteDialogError = null;
  }

  private async handleSubmitPasteKnownHosts(): Promise<void> {
    if (!this.canEdit || !this.key || this.savingKnownHosts) return;
    const value = this.knownHostsInput.trim();
    if (!value) {
      this.pasteDialogError = 'Paste one or more known_hosts lines, or use "Clear pin" instead.';
      return;
    }
    const ok = await this.saveKnownHosts(value, 'pinned', (err) => {
      this.pasteDialogError = err;
    });
    if (ok) {
      this.closePasteDialog();
      showToast('SSH host key pin saved', 'success');
    }
  }

  private openClearPinDialog(): void {
    this.clearPinDialogOpen = true;
  }

  private closeClearPinDialog(): void {
    this.clearPinDialogOpen = false;
  }

  private async handleConfirmClearPin(): Promise<void> {
    if (!this.canEdit || !this.key || this.savingKnownHosts) return;
    const ok = await this.saveKnownHosts('', '');
    if (ok) {
      this.closeClearPinDialog();
      showToast('SSH host key pin cleared; using bundled SaaS host keys', 'success');
    }
  }

  private get remoteHostTarget(): { host: string; port: number } | null {
    if (!this.gitRemote) return null;
    const parsed = extractGitRemoteHost(this.gitRemote);
    if (!parsed) return null;
    return { host: parsed.host.toLowerCase(), port: parsed.port ?? 22 };
  }

  private get scanTargetMismatchesRemote(): boolean {
    const remote = this.remoteHostTarget;
    if (!remote) return false;
    const host = this.scanHostInput.trim().toLowerCase();
    if (!host) return false;
    const portNum = Number.parseInt(this.scanPortInput.trim() || '22', 10);
    const port = Number.isInteger(portNum) ? portNum : 22;
    return host !== remote.host || port !== remote.port;
  }

  private get pasteEntriesMismatchRemote(): boolean {
    const remote = this.remoteHostTarget;
    if (!remote) return false;
    const lines = this.knownHostsInput.split(/\r?\n/);
    for (const line of lines) {
      const parsed = parseKnownHostsLineHosts(line);
      if (
        parsed.length > 0 &&
        !parsed.some((entry) => entry.host === remote.host && entry.port === remote.port)
      ) {
        return true;
      }
    }
    return false;
  }

  private async saveKnownHosts(
    knownHosts: string,
    source: string,
    onDialogError?: (message: string) => void
  ): Promise<boolean> {
    if (!this.key) return false;
    this.savingKnownHosts = true;
    this.errorMessage = null;
    this.conflictMessage = null;

    try {
      const response = await apiFetch(this.knownHostsUrl, {
        method: 'PUT',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
          known_hosts: knownHosts,
          source: source || undefined,
          expected_version: this.key.version,
        }),
      });

      if (response.status === 404) {
        const msg = await extractApiError(response, 'Not found');
        this.closeScanDialog();
        this.closePasteDialog();
        this.closeClearPinDialog();
        if (!isNoKeyConfiguredNotFound(msg)) {
          this.hiddenByServer = true;
          return false;
        }
        await this.loadKey();
        this.errorMessage =
          'This project SSH key was removed concurrently. Configure a new key before pinning host keys.';
        return false;
      }

      if (response.status === 409) {
        this.closeScanDialog();
        this.closePasteDialog();
        this.closeClearPinDialog();
        await this.handleConflict();
        return false;
      }

      if (!response.ok) {
        const msg = await extractApiError(response, 'Failed to update known_hosts');
        if (onDialogError) {
          onDialogError(msg);
        } else {
          this.errorMessage = msg;
        }
        return false;
      }

      const updated = (await response.json()) as ProjectGitSSHKnownHostsResponse;
      this.key = {
        ...this.key,
        version: updated.version,
        known_hosts: updated.known_hosts,
        known_hosts_source: updated.known_hosts_source,
      };
      return true;
    } catch {
      const msg = 'Failed to update SSH host key pin.';
      if (onDialogError) {
        onDialogError(msg);
      } else {
        this.errorMessage = msg;
      }
      return false;
    } finally {
      this.savingKnownHosts = false;
    }
  }

  /**
   * Loads secret metadata (key names only, never values) for this project so
   * the provider HTTPS token rows can indicate which default or convention keys
   * are configured.
   */
  public async loadSecretMetadata(): Promise<void> {
    if (!this.projectId || !this.showProviderTokens) return;
    const seq = ++this.secretsLoadSeq;
    this.secretsLoading = true;
    this.secretsError = null;
    this.secretsForbidden = false;

    try {
      const response = await apiFetch(this.secretsUrl, { suppressAccessDeniedToast: true });
      if (seq !== this.secretsLoadSeq) return;

      if (response.status === 403) {
        this.secretsForbidden = true;
        this.secretKeys = [];
        return;
      }

      if (!response.ok) {
        this.secretsError = await extractApiError(response, 'Failed to load project secret status');
        return;
      }

      const data = (await response.json()) as
        | { secrets?: Array<{ key?: unknown }> }
        | Array<{ key?: unknown }>;
      if (seq !== this.secretsLoadSeq) return;

      const list = Array.isArray(data) ? data : (data.secrets ?? []);
      this.secretKeys = list
        .map((item) => (typeof item?.key === 'string' ? item.key : ''))
        .filter((k) => k.length > 0);
    } catch {
      if (seq !== this.secretsLoadSeq) return;
      this.secretsError = 'Failed to load project secret status.';
    } finally {
      if (seq === this.secretsLoadSeq) {
        this.secretsLoading = false;
        this.secretsLoaded = true;
      }
    }
  }

  private handleManageSecrets(): void {
    this.dispatchEvent(
      new CustomEvent('manage-secrets', {
        bubbles: true,
        composed: true,
      })
    );
  }

  private renderProviderTokensSection() {
    if (!this.showProviderTokens) return nothing;

    return html`
      <div class="subsection" data-testid="git-access-provider-tokens">
        <div class="subsection-header">
          <h3 class="subsection-title">
            <sl-icon name="shield-lock"></sl-icon>
            HTTPS provider tokens
          </h3>
          ${this.canEdit
            ? html`
                <div class="actions-row">
                  <sl-button
                    size="small"
                    variant="default"
                    data-testid="manage-provider-secrets-btn"
                    @click=${() => this.handleManageSecrets()}
                  >
                    <sl-icon slot="prefix" name="shield-lock"></sl-icon>
                    Manage secrets
                  </sl-button>
                </div>
              `
            : nothing}
        </div>

        ${this.secretsLoading || !this.secretsLoaded
          ? html`
              <div class="loading-state" data-testid="provider-tokens-loading">
                <sl-spinner></sl-spinner>
                <span>Loading provider token status…</span>
              </div>
            `
          : html`
              ${this.secretsError
                ? html`
                    <div class="alert-stack">
                      <sl-alert variant="danger" open data-testid="provider-tokens-error">
                        <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                        ${this.secretsError}
                      </sl-alert>
                    </div>
                  `
                : nothing}
              <div class="provider-token-list" data-testid="provider-token-list">
                ${SCM_PROVIDERS.map((entry) => {
                  const status = matchProviderSecretKeys(entry, this.secretKeys);
                  const configured = status.hasDefault || status.conventionKeys.length > 0;
                  const summaryParts: string[] = [];
                  if (status.hasDefault) {
                    summaryParts.push(entry.defaultTokenEnv);
                  }
                  if (status.conventionKeys.length > 0) {
                    summaryParts.push(
                      status.conventionKeys.length === 1
                        ? status.conventionKeys[0]
                        : `${status.conventionKeys.length} ${entry.tokenKeyPrefix}* keys`
                    );
                  }
                  return html`
                    <div
                      class="provider-token-row"
                      data-testid="provider-token-row-${entry.provider}"
                    >
                      <div class="provider-token-info">
                        <sl-icon name=${entry.icon}></sl-icon>
                        <div class="provider-token-text">
                          <span class="provider-token-name">${entry.displayName}</span>
                          <span class="provider-token-keys">
                            <code>${entry.defaultTokenEnv}</code>
                            <span>or</span>
                            <code>${entry.tokenKeyPrefix}*</code>
                            ${status.conventionKeys.length > 0
                              ? html`<span>(${status.conventionKeys.join(', ')})</span>`
                              : nothing}
                          </span>
                        </div>
                      </div>
                      <div class="provider-token-status">
                        ${this.secretsForbidden || this.secretsError
                          ? html`
                              <sl-badge
                                variant="neutral"
                                data-testid="provider-token-badge-${entry.provider}"
                                >Unavailable</sl-badge
                              >
                            `
                          : configured
                            ? html`
                                <sl-badge
                                  variant="success"
                                  data-testid="provider-token-badge-${entry.provider}"
                                  >${summaryParts.join(' + ')}</sl-badge
                                >
                              `
                            : html`
                                <sl-badge
                                  variant="neutral"
                                  data-testid="provider-token-badge-${entry.provider}"
                                  >Not set</sl-badge
                                >
                              `}
                      </div>
                    </div>
                  `;
                })}
              </div>

              <p class="provider-token-note">
                Status reflects secret metadata only; secret values are never displayed. For
                Bitbucket, repository access tokens work on all plans; workspace tokens require
                Bitbucket Premium.
              </p>

              ${!this.canEdit
                ? html`
                    <p class="readonly-note" data-testid="provider-tokens-readonly-note">
                      <sl-icon name="lock"></sl-icon>
                      ${this.secretsForbidden
                        ? 'Read-only view. Your role does not include viewing project secret metadata.'
                        : 'Read-only view. Only project admins can manage project secrets.'}
                    </p>
                  `
                : nothing}
            `}
      </div>
    `;
  }

  private renderKnownHostsSection() {
    if (!this.key) return nothing;
    const hasPinned = Boolean(this.key.known_hosts && this.key.known_hosts.trim() !== '');
    const sourceLabel = hasPinned
      ? this.key.known_hosts_source === 'scanned'
        ? 'Pinned (scanned)'
        : 'Pinned'
      : 'Bundled SaaS keys';
    const badgeVariant = hasPinned ? 'primary' : 'neutral';

    return html`
      <div class="subsection" data-testid="git-access-known-hosts">
        <div class="subsection-header">
          <h3 class="subsection-title">
            <sl-icon name="shield-check"></sl-icon>
            SSH host key pin
            <sl-badge variant=${badgeVariant} data-testid="known-hosts-source-badge"
              >${sourceLabel}</sl-badge
            >
          </h3>
          ${this.canEdit
            ? html`
                <div class="actions-row">
                  <sl-button
                    size="small"
                    variant="default"
                    data-testid="scan-host-key-btn"
                    ?disabled=${this.savingKnownHosts}
                    @click=${() => this.openScanDialog()}
                  >
                    <sl-icon slot="prefix" name="search"></sl-icon>
                    Scan host
                  </sl-button>
                  <sl-button
                    size="small"
                    variant="default"
                    data-testid="paste-known-hosts-btn"
                    ?disabled=${this.savingKnownHosts}
                    @click=${() => this.openPasteDialog()}
                  >
                    <sl-icon slot="prefix" name="pencil"></sl-icon>
                    ${hasPinned ? 'Edit pin' : 'Paste known_hosts'}
                  </sl-button>
                  ${hasPinned
                    ? html`
                        <sl-button
                          size="small"
                          variant="default"
                          data-testid="clear-known-hosts-btn"
                          ?disabled=${this.savingKnownHosts}
                          @click=${() => this.openClearPinDialog()}
                        >
                          <sl-icon slot="prefix" name="x-lg"></sl-icon>
                          Clear pin
                        </sl-button>
                      `
                    : nothing}
                </div>
              `
            : nothing}
        </div>

        ${hasPinned
          ? html`
              <pre class="known-hosts-block" data-testid="known-hosts-value">
${this.key.known_hosts}</pre
              >
              <p class="known-hosts-note">
                Only this pinned host key is trusted when authenticating SSH git operations with the
                project deploy key.
              </p>
            `
          : html`
              <p class="known-hosts-note" data-testid="known-hosts-bundled-note">
                Using Scion's bundled host keys for <code>github.com</code>,
                <code>gitlab.com</code>, <code>bitbucket.org</code>, and
                <code>ssh.dev.azure.com</code>. Custom or self-hosted SSH hosts require an explicit
                host key pin.
              </p>
            `}
      </div>
    `;
  }

  private renderSSHKeySection() {
    if (this.loading) {
      return html`
        <div class="loading-state" data-testid="git-access-loading">
          <sl-spinner></sl-spinner>
          <span>Loading Git access settings…</span>
        </div>
      `;
    }

    if (!this.key) {
      return html`
        <div class="subsection" data-testid="git-access-ssh-empty">
          <div class="subsection-header">
            <h3 class="subsection-title">
              <sl-icon name="key"></sl-icon>
              SSH deploy key
            </h3>
          </div>
          <div class="empty-state">
            <p>
              No SSH deploy key is configured for this project. Configure a project-scoped SSH key
              to clone, pull, and push SSH git remotes without using host SSH identities.
            </p>
            ${this.canEdit
              ? html`
                  <div class="actions-row">
                    <sl-button
                      variant="primary"
                      size="small"
                      data-testid="generate-ssh-key-btn"
                      ?loading=${this.savingKey}
                      @click=${() => void this.handleGenerateNew()}
                    >
                      <sl-icon slot="prefix" name="key"></sl-icon>
                      Generate SSH key
                    </sl-button>
                    <sl-button
                      variant="default"
                      size="small"
                      data-testid="upload-ssh-key-btn"
                      ?disabled=${this.savingKey}
                      @click=${() => this.openUploadDialog()}
                    >
                      <sl-icon slot="prefix" name="upload"></sl-icon>
                      Upload private key
                    </sl-button>
                  </div>
                `
              : html`
                  <p class="readonly-note" data-testid="git-access-readonly-note">
                    <sl-icon name="lock"></sl-icon>
                    Only project admins can configure SSH deploy keys.
                  </p>
                `}
          </div>
        </div>
      `;
    }

    return html`
      <div class="subsection" data-testid="git-access-ssh-configured">
        <div class="subsection-header">
          <h3 class="subsection-title">
            <sl-icon name="key"></sl-icon>
            SSH deploy key
            <sl-badge variant="success">Configured</sl-badge>
          </h3>
          ${this.canEdit
            ? html`
                <div class="actions-row">
                  <sl-button
                    size="small"
                    variant="default"
                    data-testid="rotate-ssh-key-btn"
                    ?disabled=${this.savingKey || this.removingKey}
                    @click=${() => this.openRotateDialog()}
                  >
                    <sl-icon slot="prefix" name="arrow-repeat"></sl-icon>
                    Rotate key
                  </sl-button>
                  <sl-button
                    size="small"
                    variant="danger"
                    outline
                    data-testid="remove-ssh-key-btn"
                    ?disabled=${this.savingKey || this.removingKey}
                    @click=${() => this.openRemoveDialog()}
                  >
                    <sl-icon slot="prefix" name="trash"></sl-icon>
                    Remove
                  </sl-button>
                </div>
              `
            : nothing}
        </div>

        <div class="public-key-box">
          <code class="public-key-code" data-testid="ssh-public-key">${this.key.public_key}</code>
          <sl-button
            size="small"
            variant="default"
            data-testid="copy-public-key-btn"
            @click=${() => void this.handleCopyPublicKey()}
          >
            <sl-icon slot="prefix" name=${this.copiedPublicKey ? 'check' : 'copy'}></sl-icon>
            ${this.copiedPublicKey ? 'Copied' : 'Copy'}
          </sl-button>
        </div>

        <p class="deploy-hint">
          <sl-icon name="info-circle"></sl-icon>
          Add this public key as a deploy key on your git host (enable write access if agents need
          to push).
        </p>

        <dl class="meta-grid">
          <div class="meta-item">
            <dt class="meta-label">Fingerprint</dt>
            <dd class="meta-value mono" data-testid="ssh-key-fingerprint">
              ${this.key.fingerprint}
            </dd>
          </div>
          <div class="meta-item">
            <dt class="meta-label">Key type</dt>
            <dd class="meta-value mono" data-testid="ssh-key-type">${this.key.key_type}</dd>
          </div>
          <div class="meta-item">
            <dt class="meta-label">Created</dt>
            <dd class="meta-value" data-testid="ssh-key-created">
              ${formatInstant(this.key.created_at)}
            </dd>
          </div>
          ${this.key.rotated_at
            ? html`
                <div class="meta-item">
                  <dt class="meta-label">Last rotated</dt>
                  <dd class="meta-value" data-testid="ssh-key-rotated">
                    ${formatInstant(this.key.rotated_at)}
                  </dd>
                </div>
              `
            : nothing}
        </dl>

        ${!this.canEdit
          ? html`
              <p class="readonly-note" data-testid="git-access-readonly-note">
                <sl-icon name="lock"></sl-icon>
                Read-only view. Only project admins can rotate, remove, or pin SSH keys.
              </p>
            `
          : nothing}
      </div>

      ${this.renderKnownHostsSection()}
    `;
  }

  private renderKeyDialog() {
    if (!this.canEdit) return nothing;
    const isRotate =
      this.keyDialogMode === 'rotate-generate' || this.keyDialogMode === 'rotate-upload';
    const showPrivateKeyField =
      this.keyDialogMode === 'upload' || this.keyDialogMode === 'rotate-upload';
    const title = isRotate ? 'Rotate SSH deploy key' : 'Upload SSH private key';

    return html`
      <sl-dialog
        label=${title}
        ?open=${this.keyDialogOpen}
        data-testid="ssh-key-dialog"
        @sl-after-hide=${(e: Event) => {
          if (e.target !== e.currentTarget) return;
          this.closeKeyDialog();
        }}
      >
        <div class="dialog-body">
          ${isRotate
            ? html`
                <p>
                  Rotating replaces the current deploy key. Update the deploy key on your git host
                  with the new public key afterward.
                </p>
                <sl-radio-group
                  class="rotate-mode-group"
                  label="Rotation method"
                  .value=${this.keyDialogMode}
                  @sl-change=${(e: Event) => {
                    const val = (e.target as HTMLInputElement).value;
                    if (val === 'rotate-generate' || val === 'rotate-upload') {
                      this.keyDialogMode = val;
                      this.privateKeyInput = '';
                      this.keyDialogError = null;
                    }
                  }}
                >
                  <sl-radio value="rotate-generate"
                    >Generate new ed25519 key (recommended)</sl-radio
                  >
                  <sl-radio value="rotate-upload">Upload replacement private key</sl-radio>
                </sl-radio-group>
              `
            : html`
                <p>
                  Paste an unencrypted OpenSSH private key (ed25519, ECDSA P-256/P-384, or RSA 3072+
                  bits). The private key is stored encrypted and never displayed again.
                </p>
              `}
          ${showPrivateKeyField
            ? html`
                <sl-textarea
                  label="Private key (OpenSSH PEM)"
                  placeholder="-----BEGIN OPENSSH PRIVATE KEY-----"
                  rows="7"
                  resize="vertical"
                  autocomplete="off"
                  spellcheck="false"
                  data-testid="ssh-private-key-input"
                  .value=${this.privateKeyInput}
                  @sl-input=${(e: Event) => {
                    this.privateKeyInput = (e.target as HTMLTextAreaElement).value;
                  }}
                ></sl-textarea>
              `
            : nothing}
          ${this.keyDialogError
            ? html`
                <sl-alert variant="danger" open data-testid="ssh-key-dialog-error">
                  <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                  ${this.keyDialogError}
                </sl-alert>
              `
            : nothing}
        </div>
        <div slot="footer" class="dialog-footer">
          <sl-button
            variant="default"
            data-testid="ssh-key-dialog-cancel"
            ?disabled=${this.savingKey}
            @click=${() => this.closeKeyDialog()}
          >
            Cancel
          </sl-button>
          <sl-button
            variant="primary"
            data-testid="ssh-key-dialog-submit"
            ?loading=${this.savingKey}
            @click=${() => void this.handleSubmitKeyDialog()}
          >
            ${isRotate ? 'Rotate key' : 'Upload key'}
          </sl-button>
        </div>
      </sl-dialog>
    `;
  }

  private renderRemoveDialog() {
    if (!this.canEdit) return nothing;
    return html`
      <sl-dialog
        label="Remove SSH deploy key"
        ?open=${this.removeDialogOpen}
        data-testid="remove-ssh-key-dialog"
        @sl-after-hide=${(e: Event) => {
          if (e.target !== e.currentTarget) return;
          this.closeRemoveDialog();
        }}
      >
        <div class="dialog-body">
          <p>
            Are you sure you want to remove this project's SSH deploy key and its pinned host keys?
            Agents and Hub git operations using an SSH remote for this project will fail until a new
            key is configured.
          </p>
        </div>
        <div slot="footer" class="dialog-footer">
          <sl-button
            variant="default"
            ?disabled=${this.removingKey}
            @click=${() => this.closeRemoveDialog()}
          >
            Cancel
          </sl-button>
          <sl-button
            variant="danger"
            data-testid="confirm-remove-ssh-key-btn"
            ?loading=${this.removingKey}
            @click=${() => void this.handleConfirmRemove()}
          >
            Remove key
          </sl-button>
        </div>
      </sl-dialog>
    `;
  }

  private renderScanDialog() {
    if (!this.canEdit) return nothing;
    return html`
      <sl-dialog
        label="Scan SSH host keys"
        ?open=${this.scanDialogOpen}
        data-testid="scan-host-key-dialog"
        @sl-after-hide=${(e: Event) => {
          if (e.target !== e.currentTarget) return;
          this.closeScanDialog();
        }}
      >
        <div class="dialog-body">
          <p>
            Scan a remote SSH server to retrieve its public host keys. Keys are
            <strong>not</strong> pinned automatically—verify the SHA256 fingerprints against your
            git host before confirming.
          </p>

          <div class="scan-form-row">
            <sl-input
              label="Host"
              placeholder="git.example.com"
              data-testid="scan-host-input"
              .value=${this.scanHostInput}
              @sl-input=${(e: Event) => {
                this.scanHostInput = (e.target as HTMLInputElement).value;
                this.scanResult = null;
                this.scanError = null;
              }}
            ></sl-input>
            <sl-input
              label="Port"
              type="number"
              min="1"
              max="65535"
              data-testid="scan-port-input"
              .value=${this.scanPortInput}
              @sl-input=${(e: Event) => {
                this.scanPortInput = (e.target as HTMLInputElement).value;
                this.scanResult = null;
                this.scanError = null;
              }}
            ></sl-input>
            <sl-button
              variant="default"
              data-testid="run-scan-btn"
              ?loading=${this.scanning}
              @click=${() => void this.handleRunScan()}
            >
              <sl-icon slot="prefix" name="search"></sl-icon>
              Scan
            </sl-button>
          </div>

          ${this.scanTargetMismatchesRemote && this.remoteHostTarget
            ? html`
                <sl-alert variant="warning" open data-testid="scan-host-mismatch-warning">
                  <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                  This host/port differs from the project's git remote
                  (<code>${this.remoteHostTarget.host}:${this.remoteHostTarget.port}</code>).
                  Pinning a different host replaces bundled SaaS host keys and will break SSH git
                  for this project.
                </sl-alert>
              `
            : nothing}
          ${this.scanError
            ? html`
                <sl-alert variant="danger" open data-testid="scan-error-alert">
                  <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                  ${this.scanError}
                </sl-alert>
              `
            : nothing}
          ${this.scanResult
            ? html`
                <sl-alert variant="warning" open data-testid="scan-verify-warning">
                  <sl-icon slot="icon" name="shield-exclamation"></sl-icon>
                  Verify these fingerprints for
                  <strong>${this.scanResult.host}:${this.scanResult.port}</strong> out-of-band
                  before pinning.
                </sl-alert>

                <div class="scanned-keys-list" data-testid="scanned-keys-list">
                  ${(this.scanResult.keys ?? []).map(
                    (k) => html`
                      <div class="scanned-key-row">
                        <span class="scanned-key-type">${k.key_type}</span>
                        <span class="scanned-key-fp">${k.fingerprint}</span>
                      </div>
                    `
                  )}
                </div>
              `
            : nothing}
        </div>
        <div slot="footer" class="dialog-footer">
          <sl-button
            variant="default"
            ?disabled=${this.savingKnownHosts}
            @click=${() => this.closeScanDialog()}
          >
            Cancel
          </sl-button>
          <sl-button
            variant="primary"
            data-testid="confirm-scan-pin-btn"
            ?disabled=${!this.scanResult || this.scanning}
            ?loading=${this.savingKnownHosts}
            @click=${() => void this.handleConfirmScannedPin()}
          >
            Confirm &amp; pin host keys
          </sl-button>
        </div>
      </sl-dialog>
    `;
  }

  private renderPasteDialog() {
    if (!this.canEdit) return nothing;
    return html`
      <sl-dialog
        label="Pin SSH known_hosts"
        ?open=${this.pasteDialogOpen}
        data-testid="paste-known-hosts-dialog"
        @sl-after-hide=${(e: Event) => {
          if (e.target !== e.currentTarget) return;
          this.closePasteDialog();
        }}
      >
        <div class="dialog-body">
          <p>
            Paste one or more OpenSSH <code>known_hosts</code> lines for a single host (for example,
            <code>git.example.com ssh-ed25519 AAAA...</code>). Wildcards, hashed hosts, and markers
            are not allowed.
          </p>
          <sl-textarea
            label="known_hosts entries"
            placeholder="git.example.com ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAA..."
            rows="5"
            resize="vertical"
            autocomplete="off"
            spellcheck="false"
            data-testid="known-hosts-textarea"
            .value=${this.knownHostsInput}
            @sl-input=${(e: Event) => {
              this.knownHostsInput = (e.target as HTMLTextAreaElement).value;
            }}
          ></sl-textarea>
          ${this.pasteEntriesMismatchRemote && this.remoteHostTarget
            ? html`
                <sl-alert variant="warning" open data-testid="paste-host-mismatch-warning">
                  <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                  One or more entries do not match the project's git remote host
                  (<code>${this.remoteHostTarget.host}:${this.remoteHostTarget.port}</code>).
                  Pinning a different host replaces bundled SaaS host keys and will break SSH git
                  for this project.
                </sl-alert>
              `
            : nothing}
          ${this.pasteDialogError
            ? html`
                <sl-alert variant="danger" open data-testid="paste-known-hosts-error">
                  <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                  ${this.pasteDialogError}
                </sl-alert>
              `
            : nothing}
        </div>
        <div slot="footer" class="dialog-footer">
          <sl-button
            variant="default"
            ?disabled=${this.savingKnownHosts}
            @click=${() => this.closePasteDialog()}
          >
            Cancel
          </sl-button>
          <sl-button
            variant="primary"
            data-testid="save-known-hosts-btn"
            ?loading=${this.savingKnownHosts}
            @click=${() => void this.handleSubmitPasteKnownHosts()}
          >
            Save pin
          </sl-button>
        </div>
      </sl-dialog>
    `;
  }

  private renderClearPinDialog() {
    if (!this.canEdit) return nothing;
    return html`
      <sl-dialog
        label="Clear SSH host key pin"
        ?open=${this.clearPinDialogOpen}
        data-testid="clear-known-hosts-dialog"
        @sl-after-hide=${(e: Event) => {
          if (e.target !== e.currentTarget) return;
          this.closeClearPinDialog();
        }}
      >
        <div class="dialog-body">
          <p>
            Are you sure you want to clear the pinned host keys? Scion will fall back to bundled
            SaaS host keys, which will break SSH git operations for custom or self-hosted git
            servers until a host key is pinned again.
          </p>
        </div>
        <div slot="footer" class="dialog-footer">
          <sl-button
            variant="default"
            ?disabled=${this.savingKnownHosts}
            @click=${() => this.closeClearPinDialog()}
          >
            Cancel
          </sl-button>
          <sl-button
            variant="danger"
            data-testid="confirm-clear-known-hosts-btn"
            ?loading=${this.savingKnownHosts}
            @click=${() => void this.handleConfirmClearPin()}
          >
            Clear pin
          </sl-button>
        </div>
      </sl-dialog>
    `;
  }

  override render() {
    const sshVisible = this.showSSHKey && !this.hiddenByServer;
    const tokensVisible = this.showProviderTokens;
    if (!sshVisible && !tokensVisible) return nothing;

    return html`
      <div class="section" data-testid="project-git-access-card">
        <div class="card-header">
          <div>
            <div class="card-title-row">
              <sl-icon name="git"></sl-icon>
              <h2>Git access</h2>
            </div>
            <p class="card-description">
              Credentials and host trust used by Scion and agents to access this project's git
              remote.
            </p>
          </div>
        </div>

        ${this.gitRemote
          ? html`
              <div class="remote-header-row" data-testid="git-access-remote-header-row">
                <span class="remote-header-value">
                  <sl-icon name="git"></sl-icon>
                  <code>${this.gitRemote}</code>
                </span>
                ${this.canEdit && this.projectId
                  ? html`
                      <a
                        class="change-remote-link"
                        href=${`/projects/${encodeURIComponent(this.projectId)}/settings?action=change-remote`}
                        data-testid="git-access-change-remote-link"
                      >
                        Change remote →
                      </a>
                    `
                  : nothing}
              </div>
            `
          : nothing}
        ${sshVisible && (this.conflictMessage || this.errorMessage)
          ? html`
              <div class="alert-stack">
                ${this.conflictMessage
                  ? html`
                      <sl-alert
                        variant="warning"
                        open
                        closable
                        data-testid="git-access-conflict-alert"
                        @sl-after-hide=${(e: Event) => {
                          if (e.target !== e.currentTarget) return;
                          this.conflictMessage = null;
                        }}
                      >
                        <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                        ${this.conflictMessage}
                      </sl-alert>
                    `
                  : nothing}
                ${this.errorMessage
                  ? html`
                      <sl-alert
                        variant="danger"
                        open
                        closable
                        data-testid="git-access-error-alert"
                        @sl-after-hide=${(e: Event) => {
                          if (e.target !== e.currentTarget) return;
                          this.errorMessage = null;
                        }}
                      >
                        <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                        ${this.errorMessage}
                      </sl-alert>
                    `
                  : nothing}
              </div>
            `
          : nothing}
        ${sshVisible ? this.renderSSHKeySection() : nothing} ${this.renderProviderTokensSection()}
      </div>

      ${sshVisible
        ? html`
            ${this.renderKeyDialog()} ${this.renderRemoveDialog()} ${this.renderScanDialog()}
            ${this.renderPasteDialog()} ${this.renderClearPinDialog()}
          `
        : nothing}
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-project-git-access-card': ScionProjectGitAccessCard;
  }
}
