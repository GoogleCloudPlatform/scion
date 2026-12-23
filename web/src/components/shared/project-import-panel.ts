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
 * Reusable project template bundle inspection panel (<scion-project-import-panel>).
 *
 * Used by New Project ("From exported template…") and reusable by Hub Templates
 * Import dialog (P6) with `asTemplate: true`.
 *
 * Enforces security controls S8 (expanded pre-start hook script + sha256 directly
 * above required acknowledgement checkbox), S9 (executable & instruction content
 * acknowledgement), and S13 (sanitized markdown README via getMarkdownRenderer).
 */

import { LitElement, html, css, nothing, type PropertyValues, type TemplateResult } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';

import {
  dryRunImportApplication,
  dryRunImportBundle,
  dryRunImportBundleFromUrl,
  shortCommit as shortBundleCommit,
  shortDigest,
  validateBundleSlug,
  validateImportSourceUrl,
  type ImportPlan,
  type ImportRequest,
  type PlanAcknowledgement,
  type PlanConflict,
  type PlanItem,
} from '../../client/project-bundle.js';
import { buildApplicationSourceUrl, shortCommit } from '../../client/project-app.js';
import { getMarkdownRenderer } from '../../utils/markdown.js';
import './bundle-item-tree.js';

export type BundleInputMode = 'file' | 'url';

export interface ImportPanelStateDetail {
  canSubmit: boolean;
  blockReason: string | null;
  file: File | null;
  sourceUrl: string | null;
  plan: ImportPlan | null;
  request: ImportRequest;
}

interface ConflictChoice {
  action: 'rename' | 'skip';
  renameTo: string;
  error: string | null;
}

function formatBytes(bytes: number): string {
  if (bytes < 1024) return `${bytes} B`;
  if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(1)} KiB`;
  return `${(bytes / (1024 * 1024)).toFixed(1)} MiB`;
}

function workspaceModeLabel(mode: string | undefined): string {
  switch (mode) {
    case 'git':
      return 'Git Repository';
    case 'shared':
      return 'Shared workspace directory';
    case 'empty-per-agent':
      return 'Empty directory per agent';
    case 'unspecified':
    case '':
    case undefined:
      return 'Unspecified (choose below)';
    default:
      return mode;
  }
}

const DEFAULT_UNSPECIFIED_WORKSPACE_MODE = 'shared';

@customElement('scion-project-import-panel')
export class ScionProjectImportPanel extends LitElement {
  @property({ type: Boolean }) asTemplate = false;
  @property({ type: String }) sourceMode: 'archive' | 'application' = 'archive';

  @state() private bundleInputMode: BundleInputMode = 'file';
  @state() private file: File | null = null;
  @state() private repoUrl = '';
  @state() private sourceRef = '';
  @state() private subPath = '';
  @state() private resolvedSourceUrl = '';
  @state() private sourceUrlInput = '';
  @state() private inspectedSourceUrl = '';
  @state() private urlError: string | null = null;
  @state() private dragOver = false;
  @state() private loading = false;
  @state() private error: string | null = null;
  @state() private plan: ImportPlan | null = null;
  @state() private allItems: PlanItem[] = [];

  @state() private excludedIds: string[] = [];
  @state() private conflictChoices: Record<string, ConflictChoice> = {};
  @state() private decidedConflictIds: string[] = [];
  @state() private acknowledged = false;
  @state() private gitRemoteOverride = '';
  @state() private workspaceModeChoice = DEFAULT_UNSPECIFIED_WORKSPACE_MODE;
  @state() private readmeExpanded = false;
  @state() private readmeOverflows = false;
  @state() private contentsOpen = false;
  @state() private conflictsOpen = false;
  @state() private executableOpen = false;

  private dryRunGeneration = 0;
  private renderedReadmeSource = '';
  private readmeResizeObserver: ResizeObserver | null = null;
  private observedReadmeHost: HTMLElement | null = null;

  static override styles = css`
    :host {
      display: block;
    }

    .source-switcher {
      margin-bottom: 0.75rem;
    }

    .source-switcher sl-radio-group::part(form-control-label) {
      position: absolute;
      width: 1px;
      height: 1px;
      padding: 0;
      margin: -1px;
      overflow: hidden;
      clip: rect(0, 0, 0, 0);
      white-space: nowrap;
      border: 0;
    }

    .url-import-box {
      padding: 1rem 1.25rem;
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      background: var(--scion-bg-subtle);
      margin-bottom: 1rem;
    }

    .url-input-row {
      display: flex;
      align-items: flex-end;
      gap: 0.5rem;
    }

    .url-input-row sl-input {
      flex: 1 1 auto;
      min-width: 0;
    }

    .dropzone {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 1rem;
      padding: 1rem 1.25rem;
      border: 1.5px dashed var(--scion-border-hover);
      border-radius: var(--scion-radius);
      background: var(--scion-bg-subtle);
      cursor: pointer;
      transition:
        border-color var(--scion-transition-fast),
        background var(--scion-transition-fast);
      margin-bottom: 1rem;
    }

    .dropzone.drag-over,
    .dropzone.has-file {
      border-color: var(--scion-primary);
      background: var(--scion-primary-tint);
    }

    .dropzone-left {
      display: flex;
      align-items: center;
      gap: 0.75rem;
      min-width: 0;
    }

    .dz-icon {
      width: 2.25rem;
      height: 2.25rem;
      border-radius: var(--scion-radius);
      background: var(--scion-badge-primary-bg);
      color: var(--scion-badge-primary-text);
      display: inline-flex;
      align-items: center;
      justify-content: center;
      font-size: 1.125rem;
      flex-shrink: 0;
    }

    .dz-title {
      font-size: var(--scion-font-size-sm);
      font-weight: 600;
      color: var(--scion-text);
      word-break: break-word;
    }

    .dz-sub {
      font-size: var(--scion-font-size-xs);
      color: var(--scion-text-muted);
      margin-top: 0.125rem;
    }

    .app-source-card {
      border: 1px solid var(--scion-primary-200);
      border-radius: var(--scion-radius);
      background: var(--scion-primary-tint);
      padding: 0.875rem 1rem;
      margin-bottom: 1rem;
    }

    .app-source-head {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 0.5rem;
      flex-wrap: wrap;
      margin-bottom: 0.625rem;
    }

    .app-source-title {
      display: inline-flex;
      align-items: center;
      gap: 0.4rem;
      font-size: var(--scion-font-size-sm);
      font-weight: 700;
      color: var(--scion-text);
    }

    .app-source-grid {
      display: grid;
      grid-template-columns: minmax(220px, 2fr) minmax(110px, 0.9fr) minmax(120px, 1fr) auto;
      gap: 0.625rem;
      align-items: end;
    }

    @media (max-width: 720px) {
      .app-source-grid {
        grid-template-columns: 1fr;
      }
    }

    .app-source-meta {
      display: flex;
      flex-wrap: wrap;
      gap: 0.5rem 1rem;
      margin-top: 0.625rem;
      font-size: var(--scion-font-size-xs);
      color: var(--scion-text-secondary);
    }

    .app-snapshot-bar {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 0.75rem;
      flex-wrap: wrap;
      padding: 0.625rem 0.75rem;
      margin-top: 0.625rem;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-primary-200);
      background: var(--scion-primary-tint);
      font-size: var(--scion-font-size-xs);
      color: var(--scion-text);
    }

    .file-input-hidden {
      display: none;
    }

    .mono {
      font-family: var(--scion-font-mono);
    }

    .loading-box {
      display: flex;
      align-items: center;
      gap: 0.75rem;
      padding: 1.25rem;
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      background: var(--scion-surface);
      color: var(--scion-text-muted);
      font-size: var(--scion-font-size-sm);
    }

    .sections {
      display: flex;
      flex-direction: column;
      gap: 1rem;
    }

    .section-card {
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      padding: 0.875rem 1rem;
      background: var(--scion-surface);
    }

    .section-card.meta-card {
      background: var(--scion-bg-subtle);
    }

    .section-card.exec-card {
      border-color: var(--scion-error-border);
    }

    .section-card--disclosure {
      padding: 0;
      overflow: hidden;
    }

    .section-disclosure::part(base) {
      border: none;
      border-radius: 0;
      background: transparent;
    }

    .section-disclosure::part(header) {
      padding: 0.75rem 1rem;
    }

    .section-disclosure::part(summary) {
      flex: 1 1 auto;
      min-width: 0;
    }

    .section-disclosure::part(content) {
      padding: 0 1rem 0.875rem 1rem;
    }

    .disclosure-summary {
      display: flex;
      align-items: center;
      justify-content: space-between;
      flex-wrap: wrap;
      gap: 0.5rem;
      width: 100%;
    }

    .disclosure-title {
      display: inline-flex;
      align-items: center;
      gap: 0.4rem;
      font-size: var(--scion-font-size-sm);
      font-weight: 700;
      color: var(--scion-text);
    }

    .disclosure-summary.warn-head .disclosure-title {
      color: var(--scion-warning-text);
    }

    .disclosure-summary.danger-head .disclosure-title {
      color: var(--scion-error-text);
    }

    .disclosure-meta {
      margin: 0;
    }

    .section-head {
      display: flex;
      align-items: center;
      justify-content: space-between;
      flex-wrap: wrap;
      gap: 0.5rem;
      margin-bottom: 0.625rem;
    }

    .section-head h3 {
      margin: 0;
      font-size: var(--scion-font-size-sm);
      font-weight: 700;
      color: var(--scion-text);
      display: inline-flex;
      align-items: center;
      gap: 0.4rem;
    }

    .meta-title-row {
      display: flex;
      align-items: center;
      flex-wrap: wrap;
      gap: 0.5rem;
    }

    .meta-title {
      font-size: var(--scion-font-size-base);
      font-weight: 700;
      color: var(--scion-text);
    }

    .meta-sub {
      margin-top: 0.25rem;
      font-size: var(--scion-font-size-xs);
      color: var(--scion-text-secondary);
    }

    .readme-box {
      margin-top: 0.5rem;
    }

    .readme-content {
      position: relative;
      padding: 0.625rem 0.75rem;
      border-radius: var(--scion-radius);
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
      font-size: var(--scion-font-size-xs);
      line-height: 1.55;
      color: var(--scion-text-secondary);
      overflow-x: auto;
    }

    .readme-content.is-collapsed {
      max-height: 9rem;
      overflow: hidden;
    }

    .readme-content.is-collapsed.has-overflow::after {
      content: '';
      position: absolute;
      left: 0;
      right: 0;
      bottom: 0;
      height: 2.5rem;
      background: linear-gradient(to bottom, transparent, var(--scion-surface));
      pointer-events: none;
    }

    .readme-content.is-expanded {
      max-height: none;
    }

    .readme-actions {
      margin-top: 0.375rem;
    }

    .readme-toggle-btn {
      background: none;
      border: none;
      padding: 0;
      color: var(--scion-primary);
      font-size: var(--scion-font-size-xs);
      font-weight: 600;
      cursor: pointer;
    }

    .readme-toggle-btn:hover {
      text-decoration: underline;
    }

    .readme-content :first-child {
      margin-top: 0;
    }

    .readme-content :last-child {
      margin-bottom: 0;
    }

    .conflict-list {
      display: flex;
      flex-direction: column;
      gap: 0.625rem;
    }

    .conflict-row {
      display: flex;
      align-items: center;
      justify-content: space-between;
      flex-wrap: wrap;
      gap: 0.75rem;
      padding: 0.625rem 0.75rem;
      border-radius: var(--scion-radius);
      background: var(--scion-warning-bg);
      border: 1px solid var(--scion-warning-border);
    }

    .conflict-info {
      min-width: 12rem;
      flex: 1 1 12rem;
    }

    .conflict-id {
      font-family: var(--scion-font-mono);
      font-size: var(--scion-font-size-xs);
      font-weight: 600;
      color: var(--scion-text);
    }

    .conflict-reason {
      font-size: var(--scion-font-size-xs);
      color: var(--scion-warning-text);
      margin-top: 0.125rem;
    }

    .conflict-controls {
      display: flex;
      align-items: center;
      flex-wrap: wrap;
      gap: 0.5rem;
    }

    .rename-input {
      width: 11rem;
    }

    .field-error {
      color: var(--scion-error-text);
      font-size: var(--scion-font-size-xs);
      margin-top: 0.25rem;
    }

    .exec-other-list {
      display: flex;
      flex-direction: column;
      gap: 0.5rem;
      margin-bottom: 0.75rem;
    }

    .hook-box {
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      overflow: hidden;
      margin-bottom: 0.75rem;
    }

    .hook-header {
      display: flex;
      align-items: center;
      justify-content: space-between;
      flex-wrap: wrap;
      gap: 0.5rem;
      padding: 0.5rem 0.75rem;
      background: var(--scion-bg-subtle);
      border-bottom: 1px solid var(--scion-border);
      font-size: var(--scion-font-size-xs);
      color: var(--scion-text);
    }

    .hook-script {
      margin: 0;
      padding: 0.75rem 1rem;
      background: var(--scion-bg);
      color: var(--scion-text);
      font-family: var(--scion-font-mono);
      font-size: var(--scion-font-size-xs);
      line-height: 1.5;
      max-height: 14rem;
      overflow: auto;
      white-space: pre;
    }

    .ack-box {
      padding: 0.75rem;
      border-radius: var(--scion-radius);
      background: var(--scion-error-bg);
      border: 1px solid var(--scion-error-border);
    }

    .exec-card .ack-box {
      margin: 0 1rem 0.875rem 1rem;
    }

    .ack-hint {
      margin: 0.25rem 0 0 1.625rem;
      font-size: var(--scion-font-size-xs);
      color: var(--scion-error-text);
    }

    .two-col {
      display: grid;
      grid-template-columns: repeat(2, minmax(0, 1fr));
      gap: 0.875rem;
    }

    .kv-grid {
      display: grid;
      grid-template-columns: auto 1fr;
      gap: 0.25rem 0.75rem;
      margin: 0 0 0.75rem 0;
      font-size: var(--scion-font-size-xs);
    }

    .kv-grid dt {
      color: var(--scion-text-muted);
      font-weight: 500;
    }

    .kv-grid dd {
      margin: 0;
      color: var(--scion-text);
      font-weight: 600;
    }

    .warn-stack {
      display: flex;
      flex-direction: column;
      gap: 0.5rem;
    }

    .warn-note {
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

    .hint {
      font-size: var(--scion-font-size-xs);
      color: var(--scion-text-muted);
      margin-top: 0.25rem;
    }

    @media (max-width: 640px) {
      .two-col {
        grid-template-columns: 1fr;
      }
    }
  `;

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    this.disconnectReadmeObserver();
  }

  override updated(changed: PropertyValues): void {
    super.updated(changed);
    if (this.plan?.readme) {
      this.syncReadmeObserver();
      if (this.renderedReadmeSource !== this.plan.readme) {
        void this.renderSanitizedReadme(this.plan.readme);
      } else if (changed.has('readmeExpanded') && !this.readmeExpanded) {
        this.measureReadmeOverflow();
      }
    } else {
      this.disconnectReadmeObserver();
      if (this.readmeOverflows) {
        this.readmeOverflows = false;
      }
    }
  }

  private disconnectReadmeObserver(): void {
    this.readmeResizeObserver?.disconnect();
    this.readmeResizeObserver = null;
    this.observedReadmeHost = null;
  }

  private syncReadmeObserver(): void {
    if (typeof ResizeObserver === 'undefined') return;
    const host = this.shadowRoot?.querySelector<HTMLElement>('[data-readme-host]') ?? null;
    if (!host) {
      this.disconnectReadmeObserver();
      return;
    }
    if (this.observedReadmeHost === host) return;
    this.disconnectReadmeObserver();
    this.readmeResizeObserver = new ResizeObserver(() => {
      this.measureReadmeOverflow();
    });
    this.readmeResizeObserver.observe(host);
    this.observedReadmeHost = host;
  }

  private measureReadmeOverflow(): void {
    if (this.readmeExpanded) return;
    const host = this.shadowRoot?.querySelector<HTMLElement>('[data-readme-host]');
    if (!host || !this.plan?.readme) {
      if (this.readmeOverflows) this.readmeOverflows = false;
      return;
    }
    const overflows = host.scrollHeight > host.clientHeight + 1;
    if (overflows !== this.readmeOverflows) {
      this.readmeOverflows = overflows;
    }
  }

  private async renderSanitizedReadme(markdown: string): Promise<void> {
    const renderer = await getMarkdownRenderer();
    if (this.plan?.readme !== markdown) return;
    const host = this.shadowRoot?.querySelector<HTMLElement>('[data-readme-host]');
    if (!host) return;
    const inert = renderer.renderInertFragment(markdown, { sameOriginImagesOnly: true });
    const adopted = document.adoptNode(inert);
    host.replaceChildren(adopted);
    this.renderedReadmeSource = markdown;
    this.syncReadmeObserver();
    this.measureReadmeOverflow();
  }

  private buildResolutionsMap(): Record<string, string> {
    const out: Record<string, string> = {};
    const activeConflictIds = new Set((this.plan?.conflicts ?? []).map((c) => c.itemId));
    for (const [itemId, choice] of Object.entries(this.conflictChoices)) {
      if (!activeConflictIds.has(itemId)) continue;
      if (choice.action === 'skip') {
        out[itemId] = 'skip';
      } else if (choice.action === 'rename' && choice.renameTo.trim()) {
        out[itemId] = `rename:${choice.renameTo.trim()}`;
      }
    }
    return out;
  }

  private effectiveWorkspaceMode(): string {
    const bundleWsMode = this.plan?.project?.workspace?.mode;
    if (!bundleWsMode || bundleWsMode === 'unspecified') {
      return this.workspaceModeChoice;
    }
    return bundleWsMode;
  }

  private isWorkspaceModeRequiringGitRemote(mode: string): boolean {
    return mode === 'git' || mode === 'worktree-per-agent';
  }

  private isMissingRequiredGitRemote(): boolean {
    if (!this.plan) return false;
    const mode = this.effectiveWorkspaceMode();
    if (!this.isWorkspaceModeRequiringGitRemote(mode)) return false;
    const bundleRemote = this.plan.project?.workspace?.gitRemote?.trim() ?? '';
    const overrideRemote = this.gitRemoteOverride.trim();
    return !bundleRemote && !overrideRemote;
  }

  private isInvalidEmptyPerAgentWithGitRemote(): boolean {
    if (!this.plan) return false;
    if (this.effectiveWorkspaceMode() !== 'empty-per-agent') return false;
    return Boolean(this.plan.project?.workspace?.gitRemote?.trim());
  }

  private buildImportRequest(): ImportRequest {
    const req: ImportRequest = {};
    if (this.sourceMode === 'application') {
      if (this.resolvedSourceUrl) {
        req.sourceUrl = this.resolvedSourceUrl;
      }
      req.application = { bind: true };
      if (this.plan?.sourceCommit) {
        req.expectedSourceCommit = this.plan.sourceCommit;
      }
    }
    if (this.asTemplate) req.asTemplate = true;
    if (this.acknowledged) req.acknowledgeExecutableContent = true;
    if (this.plan?.digest) req.expectedDigest = this.plan.digest;
    if (this.sourceMode !== 'application' && this.bundleInputMode === 'url') {
      if (this.inspectedSourceUrl) req.sourceUrl = this.inspectedSourceUrl;
      if (this.plan?.sourceCommit) req.expectedSourceCommit = this.plan.sourceCommit;
    }
    if (this.excludedIds.length > 0) {
      req.selection = { exclude: [...this.excludedIds] };
    }
    const resolutions = this.buildResolutionsMap();
    if (Object.keys(resolutions).length > 0) {
      req.resolutions = resolutions;
    }
    const effectiveMode = this.effectiveWorkspaceMode();
    if (this.isWorkspaceModeRequiringGitRemote(effectiveMode) && this.gitRemoteOverride.trim()) {
      req.gitRemote = this.gitRemoteOverride.trim();
    }
    const bundleWsMode = this.plan?.project?.workspace?.mode;
    if (!bundleWsMode || bundleWsMode === 'unspecified') {
      req.workspaceMode = this.workspaceModeChoice;
    }
    return req;
  }

  private computeSubmitGate(): { canSubmit: boolean; blockReason: string | null } {
    if (this.sourceMode === 'application') {
      if (!this.resolvedSourceUrl) {
        return {
          canSubmit: false,
          blockReason: 'Enter a git repository URL and fetch preview first.',
        };
      }
    } else if (this.bundleInputMode === 'file') {
      if (!this.file) {
        return { canSubmit: false, blockReason: 'Upload a .scion-project.tgz bundle first.' };
      }
    } else if (!this.inspectedSourceUrl) {
      return {
        canSubmit: false,
        blockReason: this.loading
          ? 'Inspecting bundle…'
          : 'Enter and inspect a remote bundle URL first.',
      };
    }
    if (this.loading) {
      return { canSubmit: false, blockReason: 'Inspecting bundle…' };
    }
    if (this.error || !this.plan) {
      return { canSubmit: false, blockReason: this.error || 'Bundle inspection failed.' };
    }
    if ((this.plan.violations?.length ?? 0) > 0) {
      return {
        canSubmit: false,
        blockReason: 'Resolve or deselect items with policy violations before importing.',
      };
    }
    for (const conflict of this.plan.conflicts ?? []) {
      const choice = this.conflictChoices[conflict.itemId];
      if (!choice) {
        return {
          canSubmit: false,
          blockReason: `Choose rename or skip for conflict ${conflict.itemId}.`,
        };
      }
      if (choice.action === 'rename') {
        const slugErr = validateBundleSlug(choice.renameTo);
        if (slugErr) {
          return {
            canSubmit: false,
            blockReason: `Invalid rename slug for ${conflict.itemId}: ${slugErr}`,
          };
        }
      }
    }
    if ((this.plan.acknowledgements?.length ?? 0) > 0 && !this.acknowledged) {
      return {
        canSubmit: false,
        blockReason: 'Acknowledge executable content to continue.',
      };
    }
    if (this.isMissingRequiredGitRemote()) {
      const bundleWsMode = this.plan.project?.workspace?.mode;
      const isUnspecified = !bundleWsMode || bundleWsMode === 'unspecified';
      return {
        canSubmit: false,
        blockReason: isUnspecified
          ? 'Enter a Git remote URL for git workspace mode, or choose a non-git workspace mode.'
          : 'Enter a Git remote URL for git workspace mode.',
      };
    }
    if (this.isInvalidEmptyPerAgentWithGitRemote()) {
      const bundleWsMode = this.plan.project?.workspace?.mode;
      const isUnspecified = !bundleWsMode || bundleWsMode === 'unspecified';
      return {
        canSubmit: false,
        blockReason: isUnspecified
          ? 'Empty directory per agent is only valid for non-git projects; choose Git Repository or Shared workspace directory.'
          : 'Workspace mode "empty-per-agent" is only valid for non-git projects.',
      };
    }
    return { canSubmit: true, blockReason: null };
  }

  private emitState(): void {
    const { canSubmit, blockReason } = this.computeSubmitGate();
    const isArchiveFile = this.sourceMode !== 'application' && this.bundleInputMode === 'file';
    const isArchiveUrl = this.sourceMode !== 'application' && this.bundleInputMode === 'url';
    this.dispatchEvent(
      new CustomEvent<ImportPanelStateDetail>('import-state-change', {
        detail: {
          canSubmit,
          blockReason,
          file: isArchiveFile ? this.file : null,
          sourceUrl: isArchiveUrl && this.inspectedSourceUrl ? this.inspectedSourceUrl : null,
          plan: this.plan,
          request: this.buildImportRequest(),
        },
        bubbles: true,
        composed: true,
      })
    );
  }

  private resetInspectionState(): void {
    this.plan = null;
    this.allItems = [];
    this.excludedIds = [];
    this.conflictChoices = {};
    this.decidedConflictIds = [];
    this.acknowledged = false;
    this.gitRemoteOverride = '';
    this.workspaceModeChoice = DEFAULT_UNSPECIFIED_WORKSPACE_MODE;
    this.readmeExpanded = false;
    this.readmeOverflows = false;
    this.contentsOpen = false;
    this.conflictsOpen = false;
    this.executableOpen = false;
    this.renderedReadmeSource = '';
    this.error = null;
  }

  private setBundleInputMode(mode: BundleInputMode): void {
    if (this.bundleInputMode === mode) return;
    ++this.dryRunGeneration;
    this.bundleInputMode = mode;
    this.loading = false;
    this.urlError = null;
    this.resetInspectionState();
    if (mode === 'url') {
      this.file = null;
    } else {
      this.inspectedSourceUrl = '';
    }
    this.emitState();
  }

  private async runDryRun(resetChoices: boolean): Promise<void> {
    const isApp = this.sourceMode === 'application';
    const inputMode = this.bundleInputMode;
    const targetUrl =
      !isApp && inputMode === 'url'
        ? (resetChoices ? this.sourceUrlInput : this.inspectedSourceUrl).trim()
        : '';

    if (isApp) {
      if (!this.resolvedSourceUrl) return;
    } else if (inputMode === 'file') {
      if (!this.file) return;
    } else {
      const validationError = validateImportSourceUrl(targetUrl);
      if (validationError) {
        this.urlError = validationError;
        this.emitState();
        return;
      }
      this.urlError = null;
    }

    const gen = ++this.dryRunGeneration;
    this.loading = true;
    this.error = null;
    this.emitState();

    try {
      const req: ImportRequest = {
        dryRun: true,
      };
      if (this.asTemplate) req.asTemplate = true;
      if (!resetChoices && this.excludedIds.length > 0) {
        req.selection = { exclude: [...this.excludedIds] };
      }

      const plan = isApp
        ? await dryRunImportApplication({
            ...req,
            sourceUrl: this.resolvedSourceUrl,
            application: { bind: true },
          })
        : inputMode === 'file'
          ? await dryRunImportBundle(this.file!, req)
          : await dryRunImportBundleFromUrl(targetUrl, req);
      if (gen !== this.dryRunGeneration) return;

      if (!isApp && inputMode === 'url') {
        this.inspectedSourceUrl = targetUrl;
      }
      this.plan = plan;
      this.renderedReadmeSource = '';

      if (resetChoices) {
        this.allItems = [...plan.items];
        this.excludedIds = [];
        this.decidedConflictIds = [];
        this.acknowledged = false;
        this.gitRemoteOverride = '';
        this.workspaceModeChoice = DEFAULT_UNSPECIFIED_WORKSPACE_MODE;
        this.readmeExpanded = false;
        this.readmeOverflows = false;
        this.contentsOpen = false;
        this.conflictsOpen = false;
        this.executableOpen = false;
        const initialConflicts: Record<string, ConflictChoice> = {};
        for (const c of plan.conflicts ?? []) {
          initialConflicts[c.itemId] = {
            action: 'rename',
            renameTo: `${c.slug}-2`,
            error: null,
          };
        }
        this.conflictChoices = initialConflicts;
      } else {
        // Ensure any newly surfaced conflicts have a default choice
        const nextConflicts = { ...this.conflictChoices };
        for (const c of plan.conflicts ?? []) {
          if (!nextConflicts[c.itemId]) {
            nextConflicts[c.itemId] = {
              action: 'rename',
              renameTo: `${c.slug}-2`,
              error: null,
            };
          }
        }
        this.conflictChoices = nextConflicts;
      }
    } catch (err) {
      if (gen !== this.dryRunGeneration) return;
      this.error = err instanceof Error ? err.message : 'Failed to inspect template bundle.';
      if (resetChoices) {
        this.plan = null;
        this.allItems = [];
        if (!isApp && inputMode === 'url') {
          this.inspectedSourceUrl = '';
        }
      }
    } finally {
      if (gen === this.dryRunGeneration) {
        this.loading = false;
        this.emitState();
      }
    }
  }

  private handleUrlInputChange(value: string): void {
    this.sourceUrlInput = value;
    this.urlError = null;
    if (this.inspectedSourceUrl && value.trim() !== this.inspectedSourceUrl) {
      ++this.dryRunGeneration;
      this.loading = false;
      this.inspectedSourceUrl = '';
      this.resetInspectionState();
      this.emitState();
    } else if (this.error) {
      this.error = null;
      this.emitState();
    }
  }

  private handleUrlClear(): void {
    ++this.dryRunGeneration;
    this.loading = false;
    this.sourceUrlInput = '';
    this.inspectedSourceUrl = '';
    this.urlError = null;
    this.resetInspectionState();
    this.emitState();
  }

  private handleUrlInspect(): void {
    void this.runDryRun(true);
  }

  private handleFilePicked(file: File | null): void {
    if (!file) return;
    this.file = file;
    void this.runDryRun(true);
  }

  private onFileInputChange(e: Event): void {
    const input = e.target as HTMLInputElement;
    const picked = input.files?.[0] ?? null;
    this.handleFilePicked(picked);
  }

  private onDrop(e: DragEvent): void {
    e.preventDefault();
    this.dragOver = false;
    const dropped = e.dataTransfer?.files?.[0] ?? null;
    this.handleFilePicked(dropped);
  }

  private triggerFilePicker(): void {
    const input = this.shadowRoot?.querySelector('input[type="file"]') as HTMLInputElement | null;
    input?.click();
  }

  private onSelectionChange(e: CustomEvent<{ excludedIds: string[] }>): void {
    this.excludedIds = e.detail.excludedIds;
    void this.runDryRun(false);
  }

  private markConflictDecided(itemId: string): void {
    if (!this.decidedConflictIds.includes(itemId)) {
      this.decidedConflictIds = [...this.decidedConflictIds, itemId];
    }
  }

  private countConflictsNeedingDecision(conflicts: PlanConflict[]): number {
    let count = 0;
    for (const c of conflicts) {
      const choice = this.conflictChoices[c.itemId];
      const hasValidChoice =
        Boolean(choice) &&
        (choice.action === 'skip' ||
          (choice.action === 'rename' && !validateBundleSlug(choice.renameTo)));
      if (!hasValidChoice || !this.decidedConflictIds.includes(c.itemId)) {
        count += 1;
      }
    }
    return count;
  }

  private setConflictAction(conflict: PlanConflict, action: 'rename' | 'skip'): void {
    const prev = this.conflictChoices[conflict.itemId];
    const renameTo = prev?.renameTo || `${conflict.slug}-2`;
    this.conflictChoices = {
      ...this.conflictChoices,
      [conflict.itemId]: {
        action,
        renameTo,
        error: action === 'rename' ? validateBundleSlug(renameTo) : null,
      },
    };
    this.markConflictDecided(conflict.itemId);
    this.emitState();
  }

  private setConflictRename(conflict: PlanConflict, value: string): void {
    this.conflictChoices = {
      ...this.conflictChoices,
      [conflict.itemId]: {
        action: 'rename',
        renameTo: value,
        error: validateBundleSlug(value),
      },
    };
    this.markConflictDecided(conflict.itemId);
    this.emitState();
  }

  private invalidateApplicationPlan(): void {
    if (
      this.resolvedSourceUrl ||
      this.plan ||
      this.allItems.length > 0 ||
      this.acknowledged ||
      this.loading
    ) {
      this.dryRunGeneration++;
      this.loading = false;
      this.resolvedSourceUrl = '';
      this.resetInspectionState();
      this.emitState();
    }
  }

  private handleFetchApplication(): void {
    const trimmed = this.repoUrl.trim();
    if (!trimmed) {
      this.error = 'Repository URL is required.';
      this.emitState();
      return;
    }
    this.resolvedSourceUrl = buildApplicationSourceUrl(trimmed, this.sourceRef, this.subPath);
    void this.runDryRun(true);
  }

  private renderApplicationSourceBox(): TemplateResult {
    const app = this.plan?.application;
    return html`
      <div class="app-source-card" data-app-source-panel>
        <div class="app-source-head">
          <div class="app-source-title">
            <sl-icon name="git"></sl-icon>
            Application Git Source
          </div>
          ${this.plan?.sourceCommit
            ? html`
                <sl-badge variant="success" pill data-app-resolved-commit>
                  Resolved · ${shortCommit(this.plan.sourceCommit)}
                </sl-badge>
              `
            : nothing}
        </div>
        <div class="app-source-grid">
          <sl-input
            size="small"
            label="Repository URL"
            placeholder="https://github.com/org/my-scion-app"
            .value=${this.repoUrl}
            data-app-repo-url
            @sl-input=${(e: Event) => {
              this.repoUrl = (e.target as HTMLElement & { value: string }).value;
              this.invalidateApplicationPlan();
            }}
          ></sl-input>
          <sl-input
            size="small"
            label="Ref (branch, tag, SHA)"
            placeholder="main"
            .value=${this.sourceRef}
            data-app-source-ref
            @sl-input=${(e: Event) => {
              this.sourceRef = (e.target as HTMLElement & { value: string }).value;
              this.invalidateApplicationPlan();
            }}
          ></sl-input>
          <sl-input
            size="small"
            label="Sub-path (optional)"
            placeholder="apps/my-app"
            .value=${this.subPath}
            data-app-source-subpath
            @sl-input=${(e: Event) => {
              this.subPath = (e.target as HTMLElement & { value: string }).value;
              this.invalidateApplicationPlan();
            }}
          ></sl-input>
          <sl-button
            size="small"
            variant="primary"
            outline
            ?loading=${this.loading}
            ?disabled=${!this.repoUrl.trim()}
            data-app-fetch-preview-btn
            @click=${() => this.handleFetchApplication()}
          >
            Fetch &amp; Preview
          </sl-button>
        </div>
        <div class="app-source-meta">
          <span><strong>Live bind:</strong> <code>application.bind = true</code></span>
          ${app
            ? html`
                <span>
                  <strong>Mount:</strong> <code>/scion-volumes/${app.mountName}</code> (RO)
                </span>
                ${app.pathOnPath
                  ? html`<span><strong>PATH:</strong> <code>bin/</code> appended</span>`
                  : nothing}
              `
            : html`<span>Pins resolved commit SHA into an immutable read-only snapshot.</span>`}
        </div>
      </div>
    `;
  }

  private renderSourceSwitcher(): TemplateResult {
    return html`
      <div class="source-switcher">
        <sl-radio-group
          label="Bundle source"
          size="small"
          .value=${this.bundleInputMode}
          data-import-source-mode
          @sl-change=${(e: Event) => {
            const val = (e.target as HTMLElement & { value: string }).value;
            if (val === 'file' || val === 'url') {
              this.setBundleInputMode(val);
            }
          }}
        >
          <sl-radio-button value="file" data-import-source-file>
            <sl-icon slot="prefix" name="upload"></sl-icon>
            Upload file
          </sl-radio-button>
          <sl-radio-button value="url" data-import-source-url>
            <sl-icon slot="prefix" name="link-45deg"></sl-icon>
            Import from URL
          </sl-radio-button>
        </sl-radio-group>
      </div>
    `;
  }

  private renderUrlInput(): TemplateResult {
    return html`
      <div class="url-import-box" data-bundle-url-box>
        <div class="url-input-row">
          <sl-input
            label="Bundle URL"
            size="small"
            clearable
            placeholder="https://github.com/org/repo/tree/main/templates/my-bundle"
            .value=${this.sourceUrlInput}
            ?disabled=${this.loading}
            data-bundle-url-input
            @sl-input=${(e: Event) =>
              this.handleUrlInputChange((e.target as HTMLElement & { value: string }).value)}
            @sl-clear=${() => this.handleUrlClear()}
            @keydown=${(e: KeyboardEvent) => {
              if (e.key === 'Enter' && !this.loading) {
                e.preventDefault();
                this.handleUrlInspect();
              }
            }}
          >
            <sl-icon slot="prefix" name="link-45deg"></sl-icon>
          </sl-input>
          <sl-button
            size="small"
            variant="default"
            type="button"
            data-bundle-url-inspect
            ?loading=${this.loading}
            ?disabled=${this.loading || !this.sourceUrlInput.trim()}
            @click=${() => this.handleUrlInspect()}
          >
            Inspect
          </sl-button>
        </div>
        ${this.urlError
          ? html`<div class="field-error" data-bundle-url-error>${this.urlError}</div>`
          : nothing}
        <div class="hint">
          Remote repository or archive URL (<code>https://</code>, <code>http://</code>, or rclone
          remote). The Hub fetches and verifies the bundle before import.
        </div>
      </div>
    `;
  }

  private renderDropZone(): TemplateResult {
    return html`
      <div
        class="dropzone ${this.dragOver ? 'drag-over' : ''} ${this.file ? 'has-file' : ''}"
        data-bundle-dropzone
        @dragover=${(e: DragEvent) => {
          e.preventDefault();
          this.dragOver = true;
        }}
        @dragleave=${() => {
          this.dragOver = false;
        }}
        @drop=${(e: DragEvent) => this.onDrop(e)}
        @click=${() => this.triggerFilePicker()}
      >
        <input
          class="file-input-hidden"
          type="file"
          accept=".tgz,.tar.gz,application/gzip,application/x-gzip"
          data-bundle-file-input
          @change=${(e: Event) => this.onFileInputChange(e)}
        />
        <div class="dropzone-left">
          <span class="dz-icon">
            <sl-icon name=${this.file ? 'file-earmark-zip' : 'upload'}></sl-icon>
          </span>
          <div>
            ${this.file
              ? html`
                  <div class="dz-title mono">${this.file.name}</div>
                  <div class="dz-sub">
                    ${formatBytes(this.file.size)} · Drop another <code>.tgz</code> file to replace
                  </div>
                `
              : html`
                  <div class="dz-title">Drop a <code>.scion-project.tgz</code> bundle here</div>
                  <div class="dz-sub">or click to browse your computer</div>
                `}
          </div>
        </div>
        <sl-button
          size="small"
          type="button"
          @click=${(e: Event) => {
            e.stopPropagation();
            this.triggerFilePicker();
          }}
        >
          ${this.file ? 'Change file' : 'Choose file'}
        </sl-button>
      </div>
    `;
  }

  private renderMetadataCard(plan: ImportPlan): TemplateResult {
    const m = plan.manifest;
    const authors = (m.authors ?? []).map((a) => a.name).filter(Boolean);
    return html`
      <div class="section-card meta-card" data-import-metadata>
        <div class="section-head">
          <div>
            <div class="meta-title-row">
              <span class="meta-title">${m.displayName || m.name}</span>
              ${m.version
                ? html`<sl-badge variant="primary" pill class="mono">v${m.version}</sl-badge>`
                : nothing}
              <sl-badge variant="neutral" pill class="mono" data-bundle-digest>
                ${shortDigest(plan.digest)}
              </sl-badge>
              ${plan.sourceCommit
                ? html`<sl-badge variant="neutral" pill class="mono" data-bundle-source-commit>
                    <sl-icon name="git" style="margin-right: 0.25rem;"></sl-icon>
                    ${shortBundleCommit(plan.sourceCommit)}
                  </sl-badge>`
                : nothing}
            </div>
            <div class="meta-sub">
              ${authors.length > 0 ? html`By <strong>${authors.join(', ')}</strong> · ` : nothing}
              ${m.license ? html`${m.license} · ` : nothing}
              ${m.tags?.length
                ? html`Tags: <span class="mono">${m.tags.join(', ')}</span>`
                : nothing}
            </div>
          </div>
          ${(plan.violations?.length ?? 0) > 0 || this.isInvalidEmptyPerAgentWithGitRemote()
            ? html`
                <sl-badge variant="danger" pill data-import-validity-badge>
                  <sl-icon name="exclamation-octagon" style="margin-right: 0.25rem;"></sl-icon>
                  Validation failed
                </sl-badge>
              `
            : this.isMissingRequiredGitRemote()
              ? html`
                  <sl-badge variant="warning" pill data-import-validity-badge>
                    <sl-icon name="exclamation-triangle" style="margin-right: 0.25rem;"></sl-icon>
                    Git remote required
                  </sl-badge>
                `
              : html`
                  <sl-badge variant="success" pill data-import-validity-badge>
                    <sl-icon name="check-circle" style="margin-right: 0.25rem;"></sl-icon>
                    Valid bundle
                  </sl-badge>
                `}
        </div>

        ${m.description
          ? html`<div class="hint" style="margin-bottom: 0.5rem;">${m.description}</div>`
          : nothing}
        ${plan.readme
          ? html`
              <div class="readme-box" data-readme-box>
                <div
                  class="readme-content ${this.readmeExpanded
                    ? 'is-expanded'
                    : this.readmeOverflows
                      ? 'is-collapsed has-overflow'
                      : 'is-collapsed'}"
                  data-readme-host
                ></div>
                ${this.readmeOverflows || this.readmeExpanded
                  ? html`
                      <div class="readme-actions">
                        <button
                          type="button"
                          class="readme-toggle-btn"
                          aria-expanded=${this.readmeExpanded ? 'true' : 'false'}
                          data-readme-toggle
                          @click=${() => {
                            this.readmeExpanded = !this.readmeExpanded;
                          }}
                        >
                          ${this.readmeExpanded ? 'Show less' : 'Read all…'}
                        </button>
                      </div>
                    `
                  : nothing}
              </div>
            `
          : nothing}
      </div>
    `;
  }

  private renderConflictsSection(conflicts: PlanConflict[]): TemplateResult | typeof nothing {
    if (conflicts.length === 0) return nothing;
    const needsDecision = this.countConflictsNeedingDecision(conflicts);
    const decisionSummary =
      needsDecision > 0
        ? needsDecision === 1
          ? '1 needs a decision'
          : `${needsDecision} need a decision`
        : 'All decided';
    return html`
      <div class="section-card section-card--disclosure" data-import-conflicts>
        <sl-details
          class="section-disclosure"
          ?open=${this.conflictsOpen}
          data-import-conflicts-details
          @sl-show=${(e: Event) => {
            if (e.target !== e.currentTarget) return;
            this.conflictsOpen = true;
          }}
          @sl-hide=${(e: Event) => {
            if (e.target !== e.currentTarget) return;
            this.conflictsOpen = false;
          }}
        >
          <div class="disclosure-summary warn-head" slot="summary" data-import-conflicts-summary>
            <span class="disclosure-title">
              <sl-icon name="exclamation-triangle"></sl-icon>
              Conflicts (${conflicts.length})
            </span>
            <sl-badge
              variant=${needsDecision > 0 ? 'warning' : 'success'}
              pill
              data-import-conflicts-decision-count
            >
              ${decisionSummary}
            </sl-badge>
          </div>
          <div class="hint" style="margin: 0 0 0.625rem 0;">
            Global-shadowing items must be renamed or skipped
          </div>
          <div class="conflict-list">
            ${conflicts.map((c) => {
              const choice = this.conflictChoices[c.itemId] ?? {
                action: 'rename' as const,
                renameTo: `${c.slug}-2`,
                error: null,
              };
              return html`
                <div class="conflict-row" data-conflict-row=${c.itemId}>
                  <div class="conflict-info">
                    <div class="conflict-id">${c.itemId}</div>
                    <div class="conflict-reason">${c.reason}</div>
                  </div>
                  <div class="conflict-controls">
                    <sl-button-group>
                      <sl-button
                        size="small"
                        variant=${choice.action === 'rename' ? 'primary' : 'default'}
                        data-conflict-rename-btn=${c.itemId}
                        @click=${() => this.setConflictAction(c, 'rename')}
                      >
                        Rename
                      </sl-button>
                      <sl-button
                        size="small"
                        variant=${choice.action === 'skip' ? 'primary' : 'default'}
                        data-conflict-skip-btn=${c.itemId}
                        @click=${() => this.setConflictAction(c, 'skip')}
                      >
                        Skip
                      </sl-button>
                    </sl-button-group>
                    ${choice.action === 'rename'
                      ? html`
                          <div>
                            <sl-input
                              class="rename-input"
                              size="small"
                              placeholder="new-slug"
                              .value=${choice.renameTo}
                              data-conflict-rename-input=${c.itemId}
                              @sl-input=${(e: Event) =>
                                this.setConflictRename(
                                  c,
                                  (e.target as HTMLElement & { value: string }).value
                                )}
                            ></sl-input>
                            ${choice.error
                              ? html`<div class="field-error">${choice.error}</div>`
                              : nothing}
                          </div>
                        `
                      : html`<span class="hint" style="margin: 0;"
                          >Will be omitted from import</span
                        >`}
                  </div>
                </div>
              `;
            })}
          </div>
        </sl-details>
      </div>
    `;
  }

  private renderExecutableSection(acks: PlanAcknowledgement[]): TemplateResult | typeof nothing {
    if (acks.length === 0) return nothing;
    const totalCount = acks.length;
    const itemLabel = totalCount === 1 ? '1 item' : `${totalCount} items`;
    const hooks = acks.filter((a) => a.kind === 'pre_start_hook');
    const others = acks.filter((a) => a.kind !== 'pre_start_hook');

    return html`
      <div class="section-card section-card--disclosure exec-card" data-import-executable>
        <sl-details
          class="section-disclosure"
          ?open=${this.executableOpen}
          data-import-executable-details
          @sl-show=${(e: Event) => {
            if (e.target !== e.currentTarget) return;
            this.executableOpen = true;
          }}
          @sl-hide=${(e: Event) => {
            if (e.target !== e.currentTarget) return;
            this.executableOpen = false;
          }}
        >
          <div class="disclosure-summary danger-head" slot="summary" data-import-executable-summary>
            <span class="disclosure-title">
              <sl-icon name="shield-exclamation"></sl-icon>
              Executable &amp; Instruction Content (${itemLabel})
            </span>
            <sl-badge variant="danger" pill data-import-executable-badge>Review required</sl-badge>
          </div>

          ${others.length > 0
            ? html`
                <div class="exec-other-list">
                  ${others.map(
                    (a) => html`
                      <sl-details
                        summary="${a.title}${a.files?.length ? ` (${a.files.length} files)` : ''}"
                      >
                        ${a.description
                          ? html`<div class="hint" style="margin-top:0;">${a.description}</div>`
                          : nothing}
                        ${a.files?.length
                          ? html`<ul
                              class="mono"
                              style="margin:0.375rem 0 0 1rem; padding:0; font-size:0.75rem;"
                            >
                              ${a.files.map((f) => html`<li>${f}</li>`)}
                            </ul>`
                          : nothing}
                      </sl-details>
                    `
                  )}
                </div>
              `
            : nothing}
          ${hooks.map(
            (hook) => html`
              <div class="hook-box" data-pre-start-hook-preview>
                <div class="hook-header">
                  <span>
                    <sl-icon name="terminal"></sl-icon>
                    <strong>Pre-start hook (imported active):</strong> ${hook.title}
                  </span>
                  ${hook.sha256
                    ? html`<sl-badge variant="neutral" pill class="mono">
                        ${shortDigest(hook.sha256)}
                      </sl-badge>`
                    : nothing}
                </div>
                <pre class="hook-script">${hook.script || '(empty script)'}</pre>
              </div>
            `
          )}
        </sl-details>

        <div class="ack-box">
          <sl-checkbox
            ?checked=${this.acknowledged}
            data-ack-executable-checkbox
            @sl-change=${(e: Event) => {
              this.acknowledged = (e.target as HTMLElement & { checked: boolean }).checked;
              this.emitState();
            }}
          >
            <strong>I have reviewed the scripts and instructions in this template</strong>
          </sl-checkbox>
          <div class="ack-hint">
            Required before creating the project. Once imported, agents in this project run this
            content with the project's credentials.
          </div>
        </div>
      </div>
    `;
  }

  private renderWorkspaceAndRequirements(plan: ImportPlan): TemplateResult {
    const ws = plan.project?.workspace;
    const isUnspecified = !ws?.mode || ws.mode === 'unspecified';
    const isGit = this.isWorkspaceModeRequiringGitRemote(this.effectiveWorkspaceMode());
    const requiresRemote = isGit && !ws?.gitRemote?.trim();
    const missingRemote = requiresRemote && !this.gitRemoteOverride.trim();
    const invalidEmptyWithRemote = this.isInvalidEmptyPerAgentWithGitRemote();
    const warnings = plan.warnings ?? [];

    return html`
      <div class="two-col">
        <div class="section-card">
          <div class="section-head">
            <h3>Workspace</h3>
            <sl-badge variant="neutral" pill>
              <sl-icon name="lock" style="margin-right: 0.25rem;"></sl-icon>
              ${isUnspecified ? 'Choose mode' : 'From bundle'}
            </sl-badge>
          </div>
          ${isUnspecified
            ? html`
                <sl-select
                  label="Workspace Mode"
                  size="small"
                  aria-invalid=${invalidEmptyWithRemote ? 'true' : 'false'}
                  .value=${this.workspaceModeChoice}
                  data-import-workspace-mode
                  @sl-change=${(e: Event) => {
                    this.workspaceModeChoice = (e.target as HTMLElement & { value: string }).value;
                    this.emitState();
                  }}
                >
                  <sl-option value="git">Git Repository</sl-option>
                  <sl-option value="shared">Shared workspace directory</sl-option>
                  <sl-option value="empty-per-agent">Empty directory per agent</sl-option>
                </sl-select>
              `
            : html`
                <dl class="kv-grid">
                  <dt>Mode</dt>
                  <dd>${workspaceModeLabel(ws?.mode)}</dd>
                  ${ws?.defaultBranch
                    ? html`<dt>Default branch</dt>
                        <dd class="mono">${ws.defaultBranch}</dd>`
                    : nothing}
                </dl>
              `}
          ${invalidEmptyWithRemote
            ? html`
                <div class="field-error" data-import-workspace-mode-error>
                  ${isUnspecified
                    ? html`Empty directory per agent is only valid for non-git projects (bundle
                        defines git remote <span class="mono">${ws?.gitRemote}</span>). Choose Git
                        Repository or Shared workspace directory.`
                    : 'Empty directory per agent is only valid for non-git projects.'}
                </div>
              `
            : nothing}
          ${isGit
            ? html`
                <div style="margin-top: 0.625rem;">
                  <sl-input
                    label=${requiresRemote
                      ? 'Git Remote URL'
                      : 'Git Remote URL (optional override)'}
                    size="small"
                    clearable
                    ?required=${requiresRemote}
                    aria-invalid=${missingRemote ? 'true' : 'false'}
                    placeholder=${ws?.gitRemote || 'https://github.com/org/repo.git'}
                    .value=${this.gitRemoteOverride}
                    data-import-git-remote
                    @sl-input=${(e: Event) => {
                      this.gitRemoteOverride = (e.target as HTMLElement & { value: string }).value;
                      this.emitState();
                    }}
                    @sl-clear=${() => {
                      this.gitRemoteOverride = '';
                      this.emitState();
                    }}
                  ></sl-input>
                  ${missingRemote
                    ? html`
                        <div class="field-error" data-import-git-remote-error>
                          ${isUnspecified
                            ? 'Required for git workspace mode. Enter a repository URL, or choose a non-git workspace mode.'
                            : 'Required for git workspace mode.'}
                        </div>
                      `
                    : html`
                        <div class="hint">
                          ${ws?.gitRemote
                            ? html`Leave blank to use bundle default (<span class="mono"
                                  >${ws.gitRemote}</span
                                >).`
                            : 'Repository URL for the imported project.'}
                        </div>
                      `}
                </div>
              `
            : nothing}
        </div>

        <div class="section-card">
          <div class="section-head">
            <h3>Requirements &amp; Warnings</h3>
            ${warnings.length > 0
              ? html`<sl-badge variant="warning" pill>${warnings.length}</sl-badge>`
              : html`<sl-badge variant="success" pill>Ready</sl-badge>`}
          </div>
          ${warnings.length > 0
            ? html`
                <div class="warn-stack">
                  ${warnings.map(
                    (w) => html`
                      <div class="warn-note">
                        <sl-icon name="exclamation-triangle"></sl-icon>
                        <span>${w}</span>
                      </div>
                    `
                  )}
                </div>
              `
            : html`<div class="hint">All declared Hub requirements are satisfied.</div>`}
        </div>
      </div>
    `;
  }

  override render(): TemplateResult {
    const plannedApp = this.plan?.application;
    return html`
      ${this.sourceMode === 'application'
        ? this.renderApplicationSourceBox()
        : html`${this.renderSourceSwitcher()}
          ${this.bundleInputMode === 'file' ? this.renderDropZone() : this.renderUrlInput()}`}
      ${this.loading
        ? html`<div class="loading-box">
            <sl-spinner></sl-spinner>
            ${this.sourceMode === 'application'
              ? 'Fetching and inspecting application…'
              : 'Inspecting template bundle…'}
          </div>`
        : nothing}
      ${this.error
        ? html`
            <sl-alert variant="danger" open style="margin-bottom: 1rem;">
              <sl-icon slot="icon" name="exclamation-octagon"></sl-icon>
              ${this.error}
            </sl-alert>
          `
        : nothing}
      ${this.plan
        ? html`
            <div class="sections" data-import-inspection-panel>
              ${(this.plan.violations?.length ?? 0) > 0
                ? html`
                    <sl-alert variant="danger" open data-import-violations>
                      <sl-icon slot="icon" name="exclamation-octagon"></sl-icon>
                      <strong>Policy violations prevent import:</strong>
                      <ul style="margin: 0.375rem 0 0 1.25rem; padding: 0;">
                        ${this.plan.violations!.map(
                          (v) =>
                            html`<li>
                              ${v.itemId ? html`<code>${v.itemId}</code>: ` : nothing}${v.message}
                            </li>`
                        )}
                      </ul>
                    </sl-alert>
                  `
                : nothing}
              ${this.renderMetadataCard(this.plan)}

              <div class="section-card section-card--disclosure" data-import-contents>
                <sl-details
                  class="section-disclosure"
                  ?open=${this.contentsOpen}
                  data-import-contents-details
                  @sl-show=${(e: Event) => {
                    if (e.target !== e.currentTarget) return;
                    this.contentsOpen = true;
                  }}
                  @sl-hide=${(e: Event) => {
                    if (e.target !== e.currentTarget) return;
                    this.contentsOpen = false;
                  }}
                >
                  <div class="disclosure-summary" slot="summary" data-import-contents-summary>
                    <span class="disclosure-title">Contents to Import</span>
                    <span class="hint disclosure-meta">
                      ${this.allItems.length - this.excludedIds.length} of ${this.allItems.length}
                      items selected
                    </span>
                  </div>
                  <scion-bundle-item-tree
                    mode="import"
                    .items=${this.allItems}
                    .excludedIds=${this.excludedIds}
                    .warnings=${this.plan.warnings ?? []}
                    @selection-change=${(e: CustomEvent<{ excludedIds: string[] }>) =>
                      this.onSelectionChange(e)}
                  ></scion-bundle-item-tree>
                  ${plannedApp
                    ? html`
                        <div class="app-snapshot-bar" data-app-snapshot-summary>
                          <span>
                            <strong>Read-Only Snapshot:</strong>
                            <code>/scion-volumes/${plannedApp.mountName}</code>
                            ${plannedApp.binFiles?.length
                              ? ` · bin/ (${plannedApp.binFiles.length})`
                              : ''}
                            ${plannedApp.scriptFiles?.length
                              ? ` · scripts/ (${plannedApp.scriptFiles.length})`
                              : ''}
                          </span>
                          <span>
                            ${plannedApp.fileCount ?? 0} files
                            ${plannedApp.totalBytes
                              ? ` · ${formatBytes(plannedApp.totalBytes)}`
                              : ''}
                            ${plannedApp.hasBinaries
                              ? html` <sl-badge variant="danger" pill
                                  >Binary (ELF/Mach-O)</sl-badge
                                >`
                              : nothing}
                          </span>
                        </div>
                      `
                    : nothing}
                </sl-details>
              </div>

              ${this.renderConflictsSection(this.plan.conflicts ?? [])}
              ${this.renderExecutableSection(this.plan.acknowledgements ?? [])}
              ${this.renderWorkspaceAndRequirements(this.plan)}
            </div>
          `
        : nothing}
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-project-import-panel': ScionProjectImportPanel;
  }
}
