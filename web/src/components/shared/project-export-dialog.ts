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
 * 3-step Project Template Export Wizard (<scion-project-export-dialog>).
 *
 * Step 1 (Details): metadata prefilled from GET /export-inventory.
 * Step 2 (Contents): grouped checkbox tree with tri-state headers,
 *   declaration-only key badges, excluded item tooltips, and inline
 *   dependency warnings.
 * Step 3 (Review): counts, requirements, warnings, read-only YAML manifest
 *   preview (manifestOnly), and browser Download (.tgz).
 */

import { LitElement, html, css, nothing, type PropertyValues, type TemplateResult } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';

import {
  defaultBundleFilename,
  exportProjectArchive,
  exportProjectManifest,
  fetchExportInventory,
  shortDigest,
  validateBundleSlug,
  type BundleSelection,
  type ExportInventory,
  type ExportMetadataOverride,
  type ExportProjectRequest,
} from '../../client/project-bundle.js';
import { copyToClipboard, showCopyFailedToast } from '../../utils/clipboard.js';
import { showToast } from '../../utils/toast.js';
import { DialogKeyboardController, keyboardSafeDialogStyles } from './dialog-keyboard.js';
import './bundle-item-tree.js';

type WizardStep = 1 | 2 | 3;

const KNOWN_INTEGRATIONS: ReadonlyArray<{ value: string; label: string }> = [
  { value: 'github', label: 'GitHub' },
  { value: 'gitlab', label: 'GitLab' },
  { value: 'slack', label: 'Slack' },
  { value: 'discord', label: 'Discord' },
  { value: 'jira', label: 'Jira' },
  { value: 'linear', label: 'Linear' },
];

@customElement('scion-project-export-dialog')
export class ScionProjectExportDialog extends LitElement {
  readonly _dialogKeyboard = new DialogKeyboardController(this);

  @property({ type: Boolean }) open = false;
  @property({ type: String }) projectId = '';
  @property({ type: String }) projectName = '';

  @state() private step: WizardStep = 1;
  @state() private loading = false;
  @state() private error: string | null = null;
  @state() private inventory: ExportInventory | null = null;

  // Step 1 metadata fields
  @state() private bundleName = '';
  @state() private bundleNameError: string | null = null;
  @state() private displayName = '';
  @state() private version = '1.0.0';
  @state() private license = '';
  @state() private description = '';
  @state() private homepage = '';
  @state() private tags: string[] = [];
  @state() private tagDraft = '';
  @state() private integrations: string[] = [];

  // Step 2 selection (exclude-only so all defaultSelected items minus unchecked are exported)
  @state() private excludedIds: string[] = [];
  @state() private refreshingInventory = false;

  // Step 3 review & manifest preview
  @state() private manifestVisible = false;
  @state() private manifestLoading = false;
  @state() private manifestYaml = '';
  @state() private manifestDigest = '';
  @state() private manifestError: string | null = null;
  @state() private downloading = false;
  @state() private downloadError: string | null = null;

  private loadGeneration = 0;

  static override styles = [
    keyboardSafeDialogStyles,
    css`
      :host {
        display: contents;
      }

      sl-dialog::part(panel) {
        width: min(820px, 94vw);
        max-width: 94vw;
      }

      sl-dialog::part(body) {
        padding: 0;
      }

      .dialog-title {
        display: inline-flex;
        align-items: center;
        gap: 0.5rem;
        font-weight: 600;
      }

      .dialog-title sl-icon {
        color: var(--scion-primary);
      }

      .stepper {
        display: flex;
        align-items: center;
        padding: 0.75rem 1.5rem;
        background: var(--scion-bg-subtle);
        border-bottom: 1px solid var(--scion-border);
      }

      .step {
        display: inline-flex;
        align-items: center;
        gap: 0.5rem;
        font-size: var(--scion-font-size-sm);
        font-weight: 500;
        color: var(--scion-text-muted);
      }

      .step.active {
        color: var(--scion-primary-hover);
        font-weight: 600;
      }

      .step.done {
        color: var(--scion-success-text);
      }

      .step-num {
        width: 1.375rem;
        height: 1.375rem;
        border-radius: var(--scion-radius-full);
        display: inline-flex;
        align-items: center;
        justify-content: center;
        font-size: var(--scion-font-size-xs);
        font-weight: 600;
        background: var(--scion-border);
        color: var(--scion-text-secondary);
      }

      .step.active .step-num {
        background: var(--scion-primary);
        color: var(--scion-primary-text);
      }

      .step.done .step-num {
        background: var(--scion-status-success);
        color: var(--scion-primary-text);
      }

      .step-line {
        flex: 1;
        height: 1px;
        background: var(--scion-border);
        margin: 0 0.75rem;
      }

      .step-line.done {
        background: var(--scion-status-success);
      }

      .step-body {
        padding: 1.25rem 1.5rem;
        max-height: 62vh;
        overflow-y: auto;
      }

      .loading-state {
        display: flex;
        align-items: center;
        justify-content: center;
        gap: 0.75rem;
        padding: 2.5rem;
        color: var(--scion-text-muted);
      }

      .field-grid {
        display: grid;
        grid-template-columns: repeat(2, minmax(0, 1fr));
        gap: 0.875rem 1rem;
      }

      .field {
        margin-bottom: 0.875rem;
      }

      .field-error {
        color: var(--scion-error-text);
        font-size: var(--scion-font-size-xs);
        margin-top: 0.25rem;
      }

      .tags-box {
        display: flex;
        flex-wrap: wrap;
        align-items: center;
        gap: 0.375rem;
        padding: 0.375rem 0.5rem;
        border: 1px solid var(--scion-border);
        border-radius: var(--scion-radius);
        background: var(--scion-surface);
        min-height: 2.375rem;
      }

      .tag-input-inline {
        flex: 1 1 6rem;
        min-width: 5rem;
        border: none;
        outline: none;
        background: transparent;
        color: var(--scion-text);
        font-family: inherit;
        font-size: var(--scion-font-size-sm);
      }

      .field-label {
        display: block;
        font-size: var(--scion-font-size-sm);
        font-weight: 600;
        color: var(--scion-text);
        margin-bottom: 0.375rem;
      }

      .hint {
        font-size: var(--scion-font-size-xs);
        color: var(--scion-text-muted);
        margin-top: 0.25rem;
      }

      .contents-toolbar {
        display: flex;
        align-items: center;
        justify-content: space-between;
        gap: 0.75rem;
        margin-bottom: 0.75rem;
        font-size: var(--scion-font-size-sm);
        color: var(--scion-text-secondary);
      }

      .reset-btn {
        border: none;
        background: transparent;
        color: var(--scion-primary);
        font-size: var(--scion-font-size-xs);
        font-weight: 600;
        cursor: pointer;
        padding: 0.125rem 0.25rem;
      }

      .reset-btn:hover {
        text-decoration: underline;
      }

      .stats-grid {
        display: grid;
        grid-template-columns: 1.5fr 1fr 1fr;
        gap: 0.75rem;
        margin-bottom: 1rem;
      }

      .stat-card {
        background: var(--scion-bg-subtle);
        border: 1px solid var(--scion-border);
        border-radius: var(--scion-radius);
        padding: 0.625rem 0.875rem;
      }

      .stat-label {
        font-size: 0.6875rem;
        font-weight: 600;
        text-transform: uppercase;
        letter-spacing: 0.03em;
        color: var(--scion-text-muted);
      }

      .stat-value {
        font-size: var(--scion-font-size-base);
        font-weight: 700;
        color: var(--scion-text);
        margin-top: 0.25rem;
        word-break: break-word;
      }

      .mono {
        font-family: var(--scion-font-mono);
        font-size: var(--scion-font-size-xs);
      }

      .review-cols {
        display: grid;
        grid-template-columns: repeat(2, minmax(0, 1fr));
        gap: 0.75rem;
        margin-bottom: 1rem;
      }

      .panel-box {
        border: 1px solid var(--scion-border);
        border-radius: var(--scion-radius);
        padding: 0.75rem 0.875rem;
        background: var(--scion-surface);
      }

      .panel-title {
        display: flex;
        align-items: center;
        justify-content: space-between;
        font-size: var(--scion-font-size-sm);
        font-weight: 600;
        margin-bottom: 0.5rem;
        color: var(--scion-text);
      }

      .req-list {
        list-style: none;
        margin: 0;
        padding: 0;
        display: flex;
        flex-direction: column;
        gap: 0.375rem;
        font-size: var(--scion-font-size-xs);
      }

      .req-list li {
        display: flex;
        justify-content: space-between;
        gap: 0.5rem;
        color: var(--scion-text-secondary);
      }

      .req-list code {
        background: var(--scion-bg-subtle);
        padding: 0.0625rem 0.375rem;
        border-radius: var(--scion-radius-sm);
        color: var(--scion-text);
        font-family: var(--scion-font-mono);
      }

      .warn-list {
        display: flex;
        flex-direction: column;
        gap: 0.5rem;
      }

      .warn-item {
        display: flex;
        align-items: flex-start;
        gap: 0.5rem;
        padding: 0.5rem 0.625rem;
        border-radius: var(--scion-radius);
        background: var(--scion-warning-bg);
        border: 1px solid var(--scion-warning-border);
        color: var(--scion-warning-text);
        font-size: var(--scion-font-size-xs);
        line-height: 1.4;
      }

      .manifest-viewer {
        border: 1px solid var(--scion-border);
        border-radius: var(--scion-radius);
        overflow: hidden;
        margin-top: 0.75rem;
      }

      .manifest-header {
        display: flex;
        align-items: center;
        justify-content: space-between;
        padding: 0.5rem 0.75rem;
        background: var(--scion-bg-subtle);
        border-bottom: 1px solid var(--scion-border);
        font-size: var(--scion-font-size-xs);
        font-family: var(--scion-font-mono);
        color: var(--scion-text-secondary);
      }

      .manifest-pre {
        margin: 0;
        padding: 0.75rem 1rem;
        background: var(--scion-bg);
        color: var(--scion-text);
        font-family: var(--scion-font-mono);
        font-size: var(--scion-font-size-xs);
        line-height: 1.5;
        max-height: 16rem;
        overflow: auto;
        white-space: pre;
      }

      .footer-row {
        display: flex;
        align-items: center;
        justify-content: space-between;
        width: 100%;
        gap: 0.75rem;
      }

      .footer-right {
        display: flex;
        align-items: center;
        gap: 0.625rem;
      }

      .footer-meta {
        font-size: var(--scion-font-size-xs);
        color: var(--scion-text-muted);
      }

      @media (max-width: 640px) {
        .field-grid,
        .stats-grid,
        .review-cols {
          grid-template-columns: 1fr;
        }
      }
    `,
  ];

  override updated(changed: PropertyValues): void {
    super.updated(changed);
    if (changed.has('open') && this.open && this.projectId) {
      this.resetAndLoad();
    }
  }

  private resetAndLoad(): void {
    this.step = 1;
    this.error = null;
    this.inventory = null;
    this.excludedIds = [];
    this.manifestVisible = false;
    this.manifestYaml = '';
    this.manifestDigest = '';
    this.manifestError = null;
    this.downloadError = null;
    this.tags = [];
    this.tagDraft = '';
    this.integrations = [];
    this.version = '1.0.0';
    this.license = '';
    this.homepage = '';
    void this.loadInventory(true);
  }

  private async loadInventory(prefillMetadata: boolean): Promise<void> {
    const gen = ++this.loadGeneration;
    if (prefillMetadata) {
      this.loading = true;
    } else {
      this.refreshingInventory = true;
    }
    this.error = null;

    try {
      const sel: BundleSelection | undefined =
        this.excludedIds.length > 0 ? { exclude: this.excludedIds } : undefined;
      const inv = await fetchExportInventory(this.projectId, sel);
      if (gen !== this.loadGeneration) return;
      this.inventory = inv;
      if (prefillMetadata) {
        this.bundleName = inv.metadataDefaults.name || '';
        this.bundleNameError = validateBundleSlug(this.bundleName);
        this.displayName = inv.metadataDefaults.displayName || this.projectName || '';
        this.description = inv.metadataDefaults.description || '';
        this.excludedIds = inv.items
          .filter((i) => i.mode !== 'excluded' && !i.defaultSelected)
          .map((i) => i.id);
      }
    } catch (err) {
      if (gen !== this.loadGeneration) return;
      const msg = err instanceof Error ? err.message : 'Failed to load export inventory.';
      if (prefillMetadata) {
        this.error = msg;
      } else {
        showToast(msg, 'danger');
      }
    } finally {
      if (gen === this.loadGeneration) {
        this.loading = false;
        this.refreshingInventory = false;
      }
    }
  }

  private closeDialog(): void {
    this.open = false;
    this.dispatchEvent(new CustomEvent('dialog-close', { bubbles: true, composed: true }));
  }

  private handleDialogAfterHide(e: Event): void {
    const dialog = this.shadowRoot?.querySelector('sl-dialog');
    if (e.composedPath()[0] !== dialog) return;
    if (this.open) {
      this.closeDialog();
    }
  }

  private onBundleNameInput(e: Event): void {
    this.bundleName = (e.target as HTMLElement & { value: string }).value;
    this.bundleNameError = validateBundleSlug(this.bundleName);
  }

  private commitTagDraft(): void {
    const parts = this.tagDraft
      .split(',')
      .map((s) => s.trim())
      .filter(Boolean);
    if (parts.length > 0) {
      const next = new Set(this.tags);
      for (const p of parts) next.add(p);
      this.tags = [...next];
    }
    this.tagDraft = '';
  }

  private onTagKeyDown(e: KeyboardEvent): void {
    if (e.key === 'Enter' || e.key === ',') {
      e.preventDefault();
      this.commitTagDraft();
    } else if (e.key === 'Backspace' && !this.tagDraft && this.tags.length > 0) {
      this.tags = this.tags.slice(0, -1);
    }
  }

  private removeTag(tag: string): void {
    this.tags = this.tags.filter((t) => t !== tag);
  }

  private onSelectionChange(e: CustomEvent<{ excludedIds: string[] }>): void {
    this.excludedIds = e.detail.excludedIds;
    this.manifestYaml = '';
    this.manifestVisible = false;
    void this.loadInventory(false);
  }

  private resetSelectionToDefaults(): void {
    if (!this.inventory) return;
    this.excludedIds = this.inventory.items
      .filter((i) => i.mode !== 'excluded' && !i.defaultSelected)
      .map((i) => i.id);
    this.manifestYaml = '';
    this.manifestVisible = false;
    void this.loadInventory(false);
  }

  private buildExportRequest(): ExportProjectRequest {
    const metadata: ExportMetadataOverride = {
      name: this.bundleName.trim(),
    };
    if (this.displayName.trim()) metadata.displayName = this.displayName.trim();
    if (this.version.trim()) metadata.version = this.version.trim();
    if (this.description.trim()) metadata.description = this.description.trim();
    if (this.license.trim()) metadata.license = this.license.trim();
    if (this.homepage.trim()) metadata.homepage = this.homepage.trim();
    if (this.tags.length > 0) metadata.tags = [...this.tags];
    if (this.integrations.length > 0) metadata.integrations = [...this.integrations];

    const req: ExportProjectRequest = { metadata };
    if (this.excludedIds.length > 0) {
      req.selection = { exclude: [...this.excludedIds] };
    }
    return req;
  }

  private async toggleManifestPreview(): Promise<void> {
    if (this.manifestVisible) {
      this.manifestVisible = false;
      return;
    }
    this.manifestVisible = true;
    if (this.manifestYaml) return;

    this.manifestLoading = true;
    this.manifestError = null;
    try {
      const res = await exportProjectManifest(this.projectId, this.buildExportRequest());
      this.manifestYaml = res.yaml;
      this.manifestDigest = res.digest;
    } catch (err) {
      this.manifestError = err instanceof Error ? err.message : 'Failed to load manifest preview.';
    } finally {
      this.manifestLoading = false;
    }
  }

  private async copyManifest(): Promise<void> {
    if (!this.manifestYaml) return;
    const ok = await copyToClipboard(this.manifestYaml);
    if (ok) {
      showToast('Manifest YAML copied to clipboard', 'success');
    } else {
      showCopyFailedToast();
    }
  }

  private async handleDownload(): Promise<void> {
    this.downloading = true;
    this.downloadError = null;
    try {
      const res = await exportProjectArchive(this.projectId, this.buildExportRequest());
      const url = URL.createObjectURL(res.blob);
      const a = document.createElement('a');
      a.href = url;
      a.download = res.filename;
      document.body.appendChild(a);
      a.click();
      a.remove();
      setTimeout(() => URL.revokeObjectURL(url), 1000);
      const digestSuffix = res.digest ? ` (${shortDigest(res.digest)})` : '';
      showToast(`Exported ${res.filename}${digestSuffix}`, 'success');
      this.closeDialog();
    } catch (err) {
      this.downloadError = err instanceof Error ? err.message : 'Failed to download bundle.';
    } finally {
      this.downloading = false;
    }
  }

  private goNext(): void {
    if (this.step === 1) {
      this.commitTagDraft();
      this.bundleNameError = validateBundleSlug(this.bundleName);
      if (this.bundleNameError) return;
      this.step = 2;
    } else if (this.step === 2) {
      this.manifestYaml = '';
      this.manifestDigest = '';
      this.manifestVisible = false;
      this.step = 3;
    }
  }

  private goBack(): void {
    if (this.step === 2) this.step = 1;
    else if (this.step === 3) this.step = 2;
  }

  private get selectableCount(): number {
    return (this.inventory?.items ?? []).filter((i) => i.mode !== 'excluded').length;
  }

  private get selectedItems() {
    const excluded = new Set(this.excludedIds);
    return (this.inventory?.items ?? []).filter(
      (i) => i.mode !== 'excluded' && !excluded.has(i.id)
    );
  }

  private get excludedItemCount(): number {
    return (this.inventory?.items ?? []).filter((i) => i.mode === 'excluded').length;
  }

  private renderStepper(): TemplateResult {
    const stepClass = (n: WizardStep) =>
      this.step === n ? 'step active' : this.step > n ? 'step done' : 'step';
    return html`
      <div class="stepper" role="list" aria-label="Export steps">
        <div class=${stepClass(1)} role="listitem">
          <span class="step-num">${this.step > 1 ? '✓' : '1'}</span> Details
        </div>
        <div class="step-line ${this.step > 1 ? 'done' : ''}"></div>
        <div class=${stepClass(2)} role="listitem">
          <span class="step-num">${this.step > 2 ? '✓' : '2'}</span> Contents
        </div>
        <div class="step-line ${this.step > 2 ? 'done' : ''}"></div>
        <div class=${stepClass(3)} role="listitem">
          <span class="step-num">3</span> Review &amp; Download
        </div>
      </div>
    `;
  }

  private renderStep1(): TemplateResult {
    return html`
      <div class="field-grid">
        <div class="field">
          <sl-input
            label="Bundle Name"
            required
            .value=${this.bundleName}
            placeholder="my-project-template"
            data-export-name
            @sl-input=${(e: Event) => this.onBundleNameInput(e)}
          ></sl-input>
          ${this.bundleNameError
            ? html`<div class="field-error" role="alert">${this.bundleNameError}</div>`
            : html`<div class="hint">
                URL-safe slug (≤ 63 chars). Prefilled from project slug.
              </div>`}
        </div>
        <div class="field">
          <sl-input
            label="Display Name"
            .value=${this.displayName}
            placeholder="My Project Template"
            data-export-display-name
            @sl-input=${(e: Event) => {
              this.displayName = (e.target as HTMLElement & { value: string }).value;
            }}
          ></sl-input>
          <div class="hint">Default project name suggested on import.</div>
        </div>
      </div>

      <div class="field-grid">
        <div class="field">
          <sl-input
            label="Version"
            .value=${this.version}
            placeholder="1.0.0"
            data-export-version
            @sl-input=${(e: Event) => {
              this.version = (e.target as HTMLElement & { value: string }).value;
            }}
          ></sl-input>
          <div class="hint">Author-supplied semver (informational).</div>
        </div>
        <div class="field">
          <sl-input
            label="License"
            .value=${this.license}
            placeholder="Apache-2.0"
            data-export-license
            @sl-input=${(e: Event) => {
              this.license = (e.target as HTMLElement & { value: string }).value;
            }}
          ></sl-input>
          <div class="hint">SPDX identifier or license name.</div>
        </div>
      </div>

      <div class="field">
        <sl-textarea
          label="Description"
          rows="2"
          .value=${this.description}
          placeholder="Describe what this project template sets up…"
          data-export-description
          @sl-input=${(e: Event) => {
            this.description = (e.target as HTMLElement & { value: string }).value;
          }}
        ></sl-textarea>
      </div>

      <div class="field">
        <sl-input
          label="Homepage"
          .value=${this.homepage}
          placeholder="https://github.com/example/my-template"
          data-export-homepage
          @sl-input=${(e: Event) => {
            this.homepage = (e.target as HTMLElement & { value: string }).value;
          }}
        ></sl-input>
      </div>

      <div class="field-grid">
        <div class="field">
          <label class="field-label" for="export-tags-input">Tags</label>
          <div class="tags-box">
            ${this.tags.map(
              (tag) => html`
                <sl-tag size="small" removable @sl-remove=${() => this.removeTag(tag)}>
                  ${tag}
                </sl-tag>
              `
            )}
            <input
              id="export-tags-input"
              class="tag-input-inline"
              type="text"
              placeholder="Add tag…"
              .value=${this.tagDraft}
              @input=${(e: Event) => {
                this.tagDraft = (e.target as HTMLInputElement).value;
              }}
              @keydown=${(e: KeyboardEvent) => this.onTagKeyDown(e)}
              @blur=${() => this.commitTagDraft()}
            />
          </div>
          <div class="hint">Press Enter or comma to add tags.</div>
        </div>

        <div class="field">
          <sl-select
            label="Required Integrations"
            multiple
            clearable
            hoist
            placeholder="Select integrations…"
            .value=${this.integrations}
            data-export-integrations
            @sl-change=${(e: Event) => {
              const val = (e.target as HTMLElement & { value: string[] | string }).value;
              this.integrations = Array.isArray(val) ? val : val ? [val] : [];
            }}
          >
            ${KNOWN_INTEGRATIONS.map(
              (opt) => html`<sl-option value=${opt.value}>${opt.label}</sl-option>`
            )}
          </sl-select>
          <div class="hint">
            Advisory only — integration configs &amp; secrets are never exported.
          </div>
        </div>
      </div>
    `;
  }

  private renderStep2(): TemplateResult {
    const filename = defaultBundleFilename(this.bundleName, this.version);
    return html`
      <div class="contents-toolbar">
        <span>Choose which items to include in <strong class="mono">${filename}</strong>.</span>
        <button type="button" class="reset-btn" @click=${() => this.resetSelectionToDefaults()}>
          Reset to defaults
        </button>
      </div>
      <scion-bundle-item-tree
        mode="export"
        .items=${this.inventory?.items ?? []}
        .excludedIds=${this.excludedIds}
        .warnings=${this.inventory?.warnings ?? []}
        @selection-change=${(e: CustomEvent<{ excludedIds: string[] }>) =>
          this.onSelectionChange(e)}
      ></scion-bundle-item-tree>
    `;
  }

  private renderStep3(): TemplateResult {
    const filename = defaultBundleFilename(this.bundleName, this.version);
    const selected = this.selectedItems;
    const declCount = selected.filter((i) => i.mode === 'declaration').length;
    const totalFiles = selected.reduce((acc, i) => acc + (i.fileCount ?? 0), 0);
    const reqs = this.inventory?.requirements;
    const allIntegrations = [...new Set([...(reqs?.integrations ?? []), ...this.integrations])];
    const warnings = this.inventory?.warnings ?? [];

    return html`
      <div class="stats-grid">
        <div class="stat-card">
          <div class="stat-label">Archive Filename</div>
          <div class="stat-value mono">${filename}</div>
        </div>
        <div class="stat-card">
          <div class="stat-label">Included Items</div>
          <div class="stat-value">
            ${selected.length}
            ${declCount > 0
              ? html`<span class="hint">(${declCount} declaration-only)</span>`
              : nothing}
          </div>
        </div>
        <div class="stat-card">
          <div class="stat-label">Bundled Files</div>
          <div class="stat-value">${totalFiles} <span class="hint">+ manifest</span></div>
        </div>
      </div>

      <div class="review-cols">
        <div class="panel-box">
          <div class="panel-title">
            <span>Declared Requirements</span>
            <sl-badge variant="neutral" pill>Advisory</sl-badge>
          </div>
          <ul class="req-list">
            ${reqs?.minScionVersion
              ? html`<li><span>Min Scion version</span><code>${reqs.minScionVersion}</code></li>`
              : nothing}
            ${reqs?.globalTemplates?.length
              ? html`<li>
                  <span>Global templates</span>
                  <code>${reqs.globalTemplates.join(', ')}</code>
                </li>`
              : nothing}
            ${reqs?.globalHarnessConfigs?.length
              ? html`<li>
                  <span>Global harness configs</span>
                  <code>${reqs.globalHarnessConfigs.join(', ')}</code>
                </li>`
              : nothing}
            ${reqs?.skills?.length
              ? html`<li><span>External skills</span><code>${reqs.skills.join(', ')}</code></li>`
              : nothing}
            ${reqs?.profiles?.length
              ? html`<li><span>Profiles</span><code>${reqs.profiles.join(', ')}</code></li>`
              : nothing}
            ${allIntegrations.length
              ? html`<li><span>Integrations</span><code>${allIntegrations.join(', ')}</code></li>`
              : nothing}
            ${!reqs?.minScionVersion &&
            !reqs?.globalTemplates?.length &&
            !reqs?.globalHarnessConfigs?.length &&
            !reqs?.skills?.length &&
            !reqs?.profiles?.length &&
            allIntegrations.length === 0
              ? html`<li style="color: var(--scion-text-muted);">
                  No external Hub requirements declared.
                </li>`
              : nothing}
          </ul>
        </div>

        <div class="panel-box">
          <div class="panel-title">
            <span>Export Warnings</span>
            ${warnings.length > 0
              ? html`<sl-badge variant="warning" pill>${warnings.length}</sl-badge>`
              : html`<sl-badge variant="success" pill>None</sl-badge>`}
          </div>
          ${warnings.length > 0
            ? html`
                <div class="warn-list">
                  ${warnings.map(
                    (w) => html`
                      <div class="warn-item">
                        <sl-icon name="exclamation-triangle"></sl-icon>
                        <span>${w}</span>
                      </div>
                    `
                  )}
                </div>
              `
            : html`<div class="hint">
                No warnings. Secret and sensitive values are never included in exported bundles.
              </div>`}
        </div>
      </div>

      ${this.downloadError
        ? html`
            <sl-alert variant="danger" open style="margin-bottom: 0.75rem;">
              <sl-icon slot="icon" name="exclamation-octagon"></sl-icon>
              ${this.downloadError}
            </sl-alert>
          `
        : nothing}
      ${this.manifestVisible
        ? html`
            <div class="manifest-viewer" data-manifest-viewer>
              <div class="manifest-header">
                <span>
                  <sl-icon name="file-earmark-code"></sl-icon>
                  scion-project.yaml
                  ${this.manifestDigest ? `(${shortDigest(this.manifestDigest)})` : ''}
                </span>
                ${this.manifestYaml
                  ? html`
                      <sl-button
                        size="small"
                        variant="text"
                        @click=${() => void this.copyManifest()}
                      >
                        <sl-icon slot="prefix" name="copy"></sl-icon>
                        Copy YAML
                      </sl-button>
                    `
                  : nothing}
              </div>
              ${this.manifestLoading
                ? html`<div class="loading-state">
                    <sl-spinner></sl-spinner> Rendering manifest…
                  </div>`
                : this.manifestError
                  ? html`<div class="field-error" style="padding: 0.75rem;">
                      ${this.manifestError}
                    </div>`
                  : html`<pre class="manifest-pre">${this.manifestYaml}</pre>`}
            </div>
          `
        : nothing}
    `;
  }

  override render(): TemplateResult {
    return html`
      <sl-dialog ?open=${this.open} @sl-after-hide=${(e: Event) => this.handleDialogAfterHide(e)}>
        <span slot="label" class="dialog-title">
          <sl-icon name="box-arrow-up"></sl-icon>
          Export Project Template
        </span>

        ${this.renderStepper()}

        <div class="step-body">
          ${this.loading
            ? html`<div class="loading-state">
                <sl-spinner></sl-spinner> Loading export inventory…
              </div>`
            : this.error
              ? html`
                  <sl-alert variant="danger" open>
                    <sl-icon slot="icon" name="exclamation-octagon"></sl-icon>
                    ${this.error}
                  </sl-alert>
                `
              : this.step === 1
                ? this.renderStep1()
                : this.step === 2
                  ? this.renderStep2()
                  : this.renderStep3()}
        </div>

        <div slot="footer" class="footer-row">
          ${this.step === 1
            ? html`<sl-button @click=${() => this.closeDialog()}>Cancel</sl-button>`
            : html`<sl-button @click=${() => this.goBack()}>← Back</sl-button>`}

          <div class="footer-right">
            ${this.step === 1
              ? html`
                  <span class="footer-meta">Step 1 of 3</span>
                  <sl-button
                    variant="primary"
                    ?disabled=${this.loading ||
                    Boolean(this.error) ||
                    Boolean(this.bundleNameError)}
                    data-export-next
                    @click=${() => this.goNext()}
                  >
                    Next: Contents
                    <sl-icon slot="suffix" name="arrow-right"></sl-icon>
                  </sl-button>
                `
              : this.step === 2
                ? html`
                    <span class="footer-meta">
                      ${this.selectedItems.length} of ${this.selectableCount} exportable selected
                      ${this.excludedItemCount > 0 ? ` · ${this.excludedItemCount} excluded` : ''}
                      ${this.refreshingInventory ? ' · updating…' : ''}
                    </span>
                    <sl-button
                      variant="primary"
                      ?disabled=${this.refreshingInventory}
                      data-export-next
                      @click=${() => this.goNext()}
                    >
                      Next: Review
                      <sl-icon slot="suffix" name="arrow-right"></sl-icon>
                    </sl-button>
                  `
                : html`
                    <sl-button
                      variant=${this.manifestVisible ? 'default' : 'neutral'}
                      ?loading=${this.manifestLoading}
                      data-export-view-manifest
                      @click=${() => void this.toggleManifestPreview()}
                    >
                      <sl-icon slot="prefix" name="file-earmark-code"></sl-icon>
                      ${this.manifestVisible ? 'Hide manifest' : 'View manifest'}
                    </sl-button>
                    <sl-button
                      variant="primary"
                      ?loading=${this.downloading}
                      ?disabled=${this.downloading}
                      data-export-download
                      @click=${() => void this.handleDownload()}
                    >
                      <sl-icon slot="prefix" name="download"></sl-icon>
                      Download (.tgz)
                    </sl-button>
                  `}
          </div>
        </div>
      </sl-dialog>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-project-export-dialog': ScionProjectExportDialog;
  }
}
