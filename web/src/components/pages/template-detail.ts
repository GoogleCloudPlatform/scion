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
 * Template detail page component
 *
 * Displays a template's metadata and file browser with inline editing.
 * Route: /projects/{projectId}/templates/{templateId}
 */

import { LitElement, html, css, nothing, type PropertyValues } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';

import type { PageData, Template } from '../../shared/types.js';
import { can } from '../../shared/types.js';
import {
  commitTreeUrl,
  describeSourceUrl,
  isTemplateSourceRefreshable,
} from '../../shared/source-url.js';
import { apiFetch, extractApiError } from '../../client/api.js';
import {
  current,
  scopedResourceTrail,
  type Named,
  type ResourceScope,
} from '../../client/crumbs.js';
import { dispatchPageTitle } from '../../client/page-title.js';
import { addLeaveGuard } from '../../client/navigation.js';
import { projectLabelNow, resolveProjectLabel } from '../../client/project-label.js';
import type { Crumb } from '../shared/breadcrumb.js';
import '../shared/detail-header.js';
import '../shared/avatars/agent-avatar.js';
import type { AvatarPackManifest } from '../shared/avatars/manifest.js';
import '../shared/file-browser.js';
import '../shared/file-editor.js';
import { TemplateFileBrowserDataSource } from '../shared/file-browser.js';
import type { FileBrowserDataSource } from '../shared/file-browser.js';
import { TemplateFileEditorDataSource } from '../shared/file-editor.js';
import type { FileEditorDataSource, ScionFileEditor } from '../shared/file-editor.js';
import '../shared/hash-display.js';
import '../shared/message-mode-badge.js';

@customElement('scion-page-template-detail')
export class ScionPageTemplateDetail extends LitElement {
  @property({ type: Object })
  pageData: PageData | null = null;

  @property({ type: String })
  projectId = '';

  @property({ type: String })
  templateId = '';

  @state()
  private scope: 'project' | 'hub' | 'user' = 'hub';

  @state()
  private loading = true;

  @state()
  private template: Template | null = null;

  @state()
  private error: string | null = null;

  @state()
  private projectNamed: Named | null = null;

  private resolvedProjectId = '';

  /**
   * Path of the file currently open in the editor (null = editor closed, '' = new file)
   */
  @state()
  private editingFilePath: string | null = null;

  /**
   * Whether to open the editor initially in preview mode (for .md eye icon)
   */
  @state()
  private editorInitialPreview = false;

  /** Whether a refresh from the template's source is in progress. */
  @state()
  private reimportRunning = false;

  @state()
  private reimportStatus = '';

  @state()
  private reimportWarning = '';

  @state()
  private reimportError = '';

  private fileBrowserDataSource: FileBrowserDataSource | null = null;
  private fileEditorDataSource: FileEditorDataSource | null = null;
  private removeLeaveGuard: (() => void) | null = null;

  static override styles = css`
    :host {
      display: block;
      padding: 1.5rem;
      max-width: 1200px;
      margin: 0 auto;
    }

    .harness-badge {
      display: inline-block;
      padding: 0.15rem 0.5rem;
      border-radius: var(--sl-border-radius-pill);
      background: var(--sl-color-neutral-100);
      color: var(--sl-color-neutral-700);
      font-size: 0.75rem;
      font-weight: 500;
    }
    .template-description {
      color: var(--sl-color-neutral-600);
      font-size: 0.875rem;
      margin: 0;
    }
    .template-avatar-preview {
      display: flex;
      align-items: center;
      gap: 0.875rem;
      margin: 0 0 1.25rem;
      padding: 0.75rem 1rem;
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
    }
    .template-avatar-preview-meta {
      display: flex;
      flex-direction: column;
      gap: 0.25rem;
      font-size: 0.875rem;
    }
    .template-avatar-preview-title {
      font-weight: 600;
      color: var(--scion-text);
    }
    .template-avatar-preview-note {
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
    }
    .template-avatar-warning {
      margin: 0 0 1.25rem;
    }
    .template-meta-row {
      display: flex;
      gap: 1rem;
      margin-top: 0.5rem;
      font-size: 0.75rem;
      color: var(--sl-color-neutral-500);
    }
    .template-meta-row {
      flex-wrap: wrap;
    }
    .template-meta-row .source-url {
      min-width: 0;
      overflow-wrap: anywhere;
    }
    .reimport-status {
      margin: 0.5rem 0 0;
      font-size: 0.8rem;
      white-space: pre-line;
    }
    .reimport-status.success {
      color: var(--sl-color-success-700);
    }
    .reimport-status.warning {
      color: var(--sl-color-warning-700);
    }
    .reimport-status.error {
      color: var(--sl-color-danger-700);
    }
    .template-meta-row .hash-meta {
      display: inline-flex;
      align-items: baseline;
      gap: 0.25rem;
      min-width: 0;
    }

    .files-section {
      margin-top: 1.5rem;
    }
    .files-section h2 {
      font-size: 1.1rem;
      font-weight: 600;
      margin: 0 0 1rem;
    }

    .editor-back-row {
      margin-bottom: 0.5rem;
    }

    .error-state,
    .loading-state {
      text-align: center;
      padding: 3rem;
      color: var(--sl-color-neutral-500);
    }
    .error-state > sl-icon {
      font-size: 2rem;
      color: var(--sl-color-danger-500);
      margin-bottom: 0.5rem;
    }
  `;

  override connectedCallback(): void {
    super.connectedCallback();
    if (typeof window !== 'undefined') {
      const projectMatch = window.location.pathname.match(
        /\/projects\/([^/]+)\/templates\/([^/]+)/
      );
      if (projectMatch) {
        this.projectId = projectMatch[1];
        this.templateId = projectMatch[2];
        this.scope = 'project';
      } else {
        // Hub (global) scope: /settings/templates/{id}
        const hubMatch = window.location.pathname.match(/\/settings\/templates\/([^/]+)/);
        if (hubMatch) {
          this.projectId = '';
          this.templateId = hubMatch[1];
          this.scope = 'hub';
        } else {
          // User (profile) scope: /profile/templates/{id}
          const userMatch = window.location.pathname.match(/\/profile\/templates\/([^/]+)/);
          if (userMatch) {
            this.projectId = '';
            this.templateId = userMatch[1];
            this.scope = 'user';
          }
        }
      }
    }
    this.removeLeaveGuard?.();
    this.removeLeaveGuard = addLeaveGuard(
      () => !this.editorDirty || window.confirm('You have unsaved changes. Leave anyway?')
    );
    this.syncProjectLabel();
    void this.loadTemplate();
  }

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    this.removeLeaveGuard?.();
    this.removeLeaveGuard = null;
  }

  private get editorDirty(): boolean {
    if (this.editingFilePath === null) return false;
    const editor = this.shadowRoot?.querySelector<ScionFileEditor>('scion-file-editor');
    return editor?.dirty ?? false;
  }

  protected override willUpdate(changed: PropertyValues<this>): void {
    super.willUpdate(changed);
    if (changed.has('projectId')) {
      this.syncProjectLabel();
    }
  }

  private syncProjectLabel(): void {
    const id = (this.projectId ?? '').trim();
    if (!id) {
      this.projectNamed = null;
      this.resolvedProjectId = '';
      return;
    }
    if (id === this.resolvedProjectId) return;
    this.resolvedProjectId = id;
    this.projectNamed = projectLabelNow(id);
    void resolveProjectLabel(id).then((resolved) => {
      if (this.isConnected && (this.projectId ?? '').trim() === id) {
        this.projectNamed = resolved;
      }
    });
  }

  private parentCrumbs(allowPending: boolean) {
    let resourceScope: ResourceScope;
    if (this.projectId) {
      const id = this.projectId.trim();
      const resolved = this.projectNamed?.id === id ? this.projectNamed : projectLabelNow(id);
      const project: Named = allowPending ? resolved : { id: resolved.id, label: resolved.label };
      resourceScope = { kind: 'project', project };
    } else if (this.scope === 'user') {
      resourceScope = { kind: 'user' };
    } else {
      resourceScope = { kind: 'hub' };
    }
    return scopedResourceTrail(resourceScope, {
      plural: 'Templates',
      projectTab: 'templates',
      hubTab: 'templates',
      profilePath: '/profile/templates',
    });
  }

  private async loadTemplate(): Promise<void> {
    if (!this.templateId) return;
    this.loading = true;
    this.error = null;

    try {
      const response = await apiFetch(`/api/v1/templates/${this.templateId}`);
      if (!response.ok) {
        throw new Error(await extractApiError(response, `HTTP ${response.status}`));
      }
      this.template = (await response.json()) as Template;
      dispatchPageTitle(
        this,
        this.template.displayName || this.template.name || this.templateId,
        'Templates'
      );

      // Create data sources
      this.fileBrowserDataSource = new TemplateFileBrowserDataSource(this.templateId);
      this.fileEditorDataSource = new TemplateFileEditorDataSource(this.templateId);
    } catch (err) {
      console.error('Failed to load template:', err);
      this.error = err instanceof Error ? err.message : 'Failed to load template';
    } finally {
      this.loading = false;
    }
  }

  // ── File editing event handlers (mirror project-detail pattern) ──

  private handleFileEditRequested(e: CustomEvent<{ path: string }>): void {
    this.editingFilePath = e.detail.path;
    this.editorInitialPreview = false;
  }

  private handleFilePreviewRequested(e: CustomEvent<{ path: string }>): void {
    this.editingFilePath = e.detail.path;
    this.editorInitialPreview = true;
  }

  private handleFileCreateRequested(): void {
    this.editingFilePath = '';
    this.editorInitialPreview = false;
  }

  private handleEditorClosed(): void {
    this.editingFilePath = null;
    this.editorInitialPreview = false;
  }

  private async requestCloseEditor(): Promise<void> {
    const editor = this.shadowRoot?.querySelector<ScionFileEditor>('scion-file-editor');
    if (editor) {
      await editor.requestClose();
      return;
    }
    this.handleEditorClosed();
  }

  private handleFileSaved(e: CustomEvent<{ path: string }>): void {
    if (this.editingFilePath === '' && e.detail?.path) {
      this.editingFilePath = e.detail.path;
    }
    this.refreshFileBrowser();
  }

  private refreshFileBrowser(): void {
    const browser = this.shadowRoot?.querySelector('scion-file-browser') as
      | import('../shared/file-browser.js').ScionFileBrowser
      | null;
    void browser?.loadFiles();
  }

  // ── Rendering ──

  override render() {
    if (this.loading) {
      return html`
        <scion-breadcrumb .crumbs=${this.parentCrumbs(true)}></scion-breadcrumb>
        <div class="loading-state"><sl-spinner></sl-spinner></div>
      `;
    }
    if (this.error) {
      return html`
        <scion-breadcrumb .crumbs=${this.parentCrumbs(false)}></scion-breadcrumb>
        <div class="error-state">
          <sl-icon name="exclamation-triangle"></sl-icon>
          <p>${this.error}</p>
          <sl-button size="small" @click=${() => this.loadTemplate()}>Retry</sl-button>
        </div>
      `;
    }
    if (!this.template) return nothing;

    return html`${this.renderHeader()} ${this.renderAvatarPreview()} ${this.renderFilesSection()}`;
  }

  private renderAvatarPreview() {
    const preview = this.template?.avatarPreview;
    if (!preview) return nothing;

    const warnings = preview.warnings ?? [];
    const resolved = preview.resolved;
    const manifest = (preview.manifest as AvatarPackManifest | undefined) ?? null;

    return html`
      ${warnings.length > 0
        ? html`
            <sl-alert
              class="template-avatar-warning"
              variant="warning"
              open
              data-testid="template-avatar-warning"
            >
              <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
              <strong>Template avatar warning</strong>
              ${warnings.map((w) => html`<div>${w}</div>`)}
            </sl-alert>
          `
        : nothing}
      ${resolved
        ? html`
            <div class="template-avatar-preview" data-testid="template-avatar-preview">
              <scion-agent-avatar
                family=${resolved.family}
                version=${resolved.version}
                body=${resolved.body}
                finish=${resolved.palette}
                .manifest=${manifest}
                placement="conversation"
                size="56"
                state="static"
              ></scion-agent-avatar>
              <div class="template-avatar-preview-meta">
                <span class="template-avatar-preview-title">
                  Template Avatar
                  (${preview.mode === 'portrait' ? 'Bundled Portrait' : 'Pinned Pack Entry'})
                </span>
                <span class="template-avatar-preview-note">
                  ${resolved.family}@${resolved.version} · ${resolved.body} (${resolved.palette})
                </span>
                ${preview.hubOff
                  ? html`<span class="template-avatar-preview-note">
                      Hub agent avatars are currently Off — this reference is preserved and will
                      render when avatars are enabled in Appearance settings.
                    </span>`
                  : nothing}
              </div>
            </div>
          `
        : nothing}
    `;
  }

  private selfPath(t: Template): string {
    const id = encodeURIComponent((this.templateId || t.id).trim());
    if (this.projectId) {
      return `/projects/${encodeURIComponent(this.projectId.trim())}/templates/${id}`;
    }
    if (this.scope === 'user') {
      return `/profile/templates/${id}`;
    }
    return `/settings/templates/${id}`;
  }

  private headerCrumbs(t: Template): Crumb[] {
    const entityLabel = t.displayName || t.name || this.templateId;
    if (this.editingFilePath !== null) {
      return [
        ...this.parentCrumbs(true),
        {
          label: entityLabel,
          href: this.selfPath(t),
          truncate: true,
          onActivate: (e: MouseEvent) => {
            e.preventDefault();
            void this.requestCloseEditor();
          },
        },
        current(this.editingFilePath || 'New file'),
      ];
    }
    return [...this.parentCrumbs(true), current(entityLabel)];
  }

  private renderHeader() {
    const t = this.template!;
    return html`
      <scion-detail-header heading=${t.displayName || t.name}>
        <scion-breadcrumb slot="back" .crumbs=${this.headerCrumbs(t)}></scion-breadcrumb>
        <sl-icon slot="icon" name="file-earmark-code"></sl-icon>
        ${t.harness ? html`<span class="harness-badge">${t.harness}</span>` : ''}
        ${t.description
          ? html`<p slot="meta" class="template-description">${t.description}</p>`
          : ''}
        <div slot="meta" class="template-meta-row">
          <span>Scope: ${t.scope}</span>
          <span>Status: ${t.status}</span>
          ${t.contentHash
            ? html`<span class="hash-meta"
                >Hash:
                <scion-hash-display .hash=${t.contentHash} max-width="14ch"></scion-hash-display
              ></span>`
            : ''}
          ${this.renderSourceUrl(t.sourceUrl)}
          ${this.renderSourceCommit(t.sourceUrl, t.sourceCommit)}
          ${t.agentConfig?.message_mode
            ? html`<span>
                Mode:
                <scion-message-mode-badge
                  mode=${t.agentConfig.message_mode}
                  size="small"
                ></scion-message-mode-badge>
              </span>`
            : ''}
        </div>
        ${this.reimportStatus
          ? html`<p slot="meta" class="reimport-status success">${this.reimportStatus}</p>`
          : ''}
        ${this.reimportWarning
          ? html`<p slot="meta" class="reimport-status warning">${this.reimportWarning}</p>`
          : ''}
        ${this.reimportError
          ? html`<p slot="meta" class="reimport-status error">${this.reimportError}</p>`
          : ''}
        ${isTemplateSourceRefreshable(t.sourceUrl)
          ? html`
              <div slot="actions" class="header-actions">
                <sl-button
                  size="small"
                  variant="default"
                  class="refresh-from-source"
                  @click=${() => void this.startReimport()}
                  ?disabled=${this.reimportRunning}
                  ?loading=${this.reimportRunning}
                >
                  <sl-icon slot="prefix" name="arrow-repeat"></sl-icon>
                  Refresh from Source
                </sl-button>
              </div>
            `
          : nothing}
      </scion-detail-header>
    `;
  }

  private renderSourceUrl(sourceUrl: string | undefined): unknown {
    const shown = describeSourceUrl(sourceUrl);
    if (!shown) return '';
    if (!shown.href) {
      return html`<span class="source-url">Source: ${shown.text}</span>`;
    }
    return html`<span class="source-url"
      >Source:
      <a href=${shown.href} target="_blank" rel="noopener noreferrer">${shown.text}</a></span
    >`;
  }

  private renderSourceCommit(
    sourceUrl: string | undefined,
    sourceCommit: string | undefined
  ): unknown {
    if (sourceCommit) {
      const href = commitTreeUrl(sourceUrl, sourceCommit) ?? '';
      return html`<span class="hash-meta source-commit-meta"
        >Source commit:
        <scion-hash-display
          .hash=${sourceCommit}
          .displayText=${sourceCommit.slice(0, 7)}
          .href=${href}
          max-width="9ch"
        ></scion-hash-display
      ></span>`;
    }
    if (isTemplateSourceRefreshable(sourceUrl)) {
      return html`<span class="source-commit-empty"
        >Source commit: not recorded — refresh from source to record</span
      >`;
    }
    return '';
  }

  // ── Refresh from Source ──

  private async startReimport(): Promise<void> {
    if (!this.template?.id || this.reimportRunning) return;
    this.reimportRunning = true;
    this.reimportStatus = '';
    this.reimportWarning = '';
    this.reimportError = '';

    try {
      const response = await apiFetch(`/api/v1/templates/${this.template.id}/reimport`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({}),
      });

      if (!response.ok) {
        this.reimportError = await extractApiError(response, `HTTP ${response.status}`);
        return;
      }

      const result = (await response.json()) as {
        count?: number;
        templates?: string[];
        failed?: Array<{ name: string; reason: string }>;
        status?: string;
        reason?: string;
        keptCommit?: string;
        retryAfterSeconds?: number;
      };
      const failed = result?.failed ?? [];
      if (failed.length > 0) {
        this.reimportError = `Refresh failed:\n${failed.map((f) => `${f.name}: ${f.reason}`).join('\n')}`;
      } else if (result?.status === 'not_refreshed') {
        this.reimportWarning =
          result.reason ||
          (result.keptCommit
            ? `Not refreshed, keeping ${result.keptCommit.slice(0, 7)}.`
            : 'Not refreshed (rate limited).');
      } else {
        this.reimportStatus = 'Refreshed from source.';
      }
      await this.loadTemplate();
    } catch (err) {
      this.reimportError = err instanceof Error ? err.message : 'Failed to refresh from source';
    } finally {
      this.reimportRunning = false;
    }
  }

  private renderFilesSection() {
    const isEditable = can(this.template?._capabilities, 'update');
    const isEditorOpen = this.editingFilePath !== null;

    return html`
      <div class="files-section">
        <h2>Template Files</h2>

        ${isEditorOpen
          ? html`
              <div class="editor-back-row">
                <sl-button
                  size="small"
                  variant="text"
                  @click=${() => void this.requestCloseEditor()}
                >
                  <sl-icon slot="prefix" name="arrow-left"></sl-icon>
                  Back to files
                </sl-button>
              </div>
              <scion-file-editor
                .filePath=${this.editingFilePath || ''}
                .dataSource=${this.fileEditorDataSource}
                ?readonly=${!isEditable}
                ?initialPreview=${this.editorInitialPreview}
                @file-saved=${this.handleFileSaved}
                @editor-closed=${this.handleEditorClosed}
              ></scion-file-editor>
            `
          : html`
              <scion-file-browser
                .dataSource=${this.fileBrowserDataSource}
                ?editable=${isEditable}
                @file-edit-requested=${this.handleFileEditRequested}
                @file-preview-requested=${this.handleFilePreviewRequested}
                @file-create-requested=${this.handleFileCreateRequested}
              ></scion-file-browser>
            `}
      </div>
    `;
  }
}
