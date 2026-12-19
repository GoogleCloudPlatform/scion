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
 * ATIF Session Viewer Drawer Component
 *
 * Fetches an audit-logged signed URL for a converted ATIF session, decodes
 * gzip/identity JSON in-browser, and renders a safe, paginated step timeline
 * (all agent-derived strings are rendered via Lit text bindings only; never
 * unsafeHTML).
 */

import { LitElement, html, css, nothing } from 'lit';
import type { TemplateResult } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';

import type { TrajectorySessionSummary } from '../../shared/types.js';
import type {
  AtifContentPart,
  AtifMessageContent,
  AtifSubagentTrajectoryRef,
  NormalizedAtifAction,
  NormalizedAtifContentBlock,
  NormalizedAtifStep,
  NormalizedAtifTrajectory,
} from '../../shared/atif-types.js';
import {
  AtifTooLargeError,
  DEFAULT_MAX_RENDER_CHARS,
  DEFAULT_STEPS_PAGE_SIZE,
  MAX_EXPANDED_RENDER_CHARS,
  TrajectoryApiError,
  buildAtifDownloadFilename,
  fetchAndDecodeAtifFromSignedUrl,
  fetchTrajectorySessionDownload,
  filterAtifSteps,
  formatAtifCost,
  isSafeDownloadUrl,
  paginateAtifSteps,
  resolveEmbeddedSubagent,
  safeJsonPretty,
  truncateText,
} from '../../utils/trajectory-atif.js';
import { DisplayZoneController } from '../../utils/display-zone-controller.js';
import { formatInstantWithZone } from '../../utils/time.js';
import { formatNumber } from '../../utils/format-number.js';

interface SubagentFrame {
  label: string;
  trajectory: NormalizedAtifTrajectory;
}

@customElement('scion-trajectory-atif-viewer')
export class ScionTrajectoryAtifViewer extends LitElement {
  readonly _zone = new DisplayZoneController(this);

  @property({ type: Boolean, reflect: true })
  open = false;

  @property({ type: Number })
  pageSize = DEFAULT_STEPS_PAGE_SIZE;

  @property({ type: Number })
  maxRenderChars = DEFAULT_MAX_RENDER_CHARS;

  @state()
  private agentId = '';

  @state()
  private runId = '';

  @state()
  private session: TrajectorySessionSummary | null = null;

  @state()
  private siblingSessions: TrajectorySessionSummary[] = [];

  @state()
  private rootTrajectory: NormalizedAtifTrajectory | null = null;

  @state()
  private selectedTrajectoryId: string | null = null;

  @state()
  private subagentStack: SubagentFrame[] = [];

  @state()
  private loading = false;

  @state()
  private error: string | null = null;

  @state()
  private errorKind: 'forbidden' | 'not_found' | 'too_large' | 'error' = 'error';

  @state()
  private downloadError: string | null = null;

  @state()
  private downloading = false;

  @state()
  private sourceFilter = 'all';

  @state()
  private currentPage = 1;

  @state()
  private jumpStepInput = '';

  @state()
  private expandedTextKeys: Set<string> = new Set();

  private jsonPrettyCache: Map<string, string> = new Map();
  private loadGeneration = 0;
  private activeAbortController: AbortController | null = null;

  static override styles = css`
    :host {
      display: block;
    }

    sl-drawer {
      --size: min(94vw, 960px);
    }

    .drawer-header-actions {
      display: flex;
      align-items: center;
      gap: 0.5rem;
    }

    .meta-strip {
      display: flex;
      flex-direction: column;
      gap: 0.5rem;
      padding: 0.75rem 1rem;
      margin-bottom: 1rem;
      background: var(--scion-bg-subtle);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      font-size: 0.8125rem;
    }

    .meta-row {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0.5rem 1rem;
      color: var(--scion-text-secondary);
    }

    .meta-row strong {
      color: var(--scion-text);
    }

    .mono {
      font-family: var(--scion-font-mono);
    }

    .subagent-breadcrumb {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0.5rem;
      padding: 0.5rem 0.75rem;
      margin-bottom: 0.875rem;
      background: var(--scion-primary-tint);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      font-size: 0.8125rem;
      color: var(--scion-text);
    }

    .controls-bar {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      justify-content: space-between;
      gap: 0.75rem;
      margin-bottom: 1rem;
    }

    .filter-pills {
      display: flex;
      flex-wrap: wrap;
      gap: 0.375rem;
    }

    .filter-pill {
      appearance: none;
      border: 1px solid var(--scion-border);
      background: var(--scion-surface);
      color: var(--scion-text-secondary);
      border-radius: var(--scion-radius);
      padding: 0.3125rem 0.625rem;
      font-size: 0.8125rem;
      font-family: inherit;
      cursor: pointer;
    }

    .filter-pill:hover {
      border-color: var(--scion-border-hover);
      color: var(--scion-text);
    }

    .filter-pill[aria-pressed='true'] {
      background: var(--scion-primary);
      border-color: var(--scion-primary);
      color: var(--scion-primary-text);
      font-weight: 600;
    }

    .jump-form {
      display: flex;
      align-items: center;
      gap: 0.375rem;
      font-size: 0.8125rem;
      color: var(--scion-text-secondary);
    }

    .jump-input {
      width: 5.5rem;
      padding: 0.25rem 0.5rem;
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      background: var(--scion-surface);
      color: var(--scion-text);
      font-family: var(--scion-font-mono);
      font-size: 0.8125rem;
    }

    .trajectory-selector {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0.5rem;
      margin-bottom: 0.875rem;
      font-size: 0.8125rem;
      color: var(--scion-text-secondary);
    }

    .trajectory-select {
      padding: 0.25rem 0.5rem;
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      background: var(--scion-surface);
      color: var(--scion-text);
      font-family: var(--scion-font-mono);
      font-size: 0.8125rem;
    }

    .action-output {
      margin-top: 0.375rem;
      padding-left: 0.75rem;
      border-left: 2px solid var(--scion-border);
    }

    .action-error {
      margin-top: 0.375rem;
      color: var(--scion-danger-600);
      font-family: var(--scion-font-mono);
      font-size: 0.75rem;
      word-break: break-word;
    }

    .pagination-bar {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      justify-content: space-between;
      gap: 0.75rem;
      padding: 0.5rem 0;
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
    }

    .pagination-actions {
      display: flex;
      align-items: center;
      gap: 0.5rem;
    }

    .step-list {
      display: flex;
      flex-direction: column;
      gap: 0.75rem;
    }

    .step-card {
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-lg);
      padding: 0.875rem 1rem;
    }

    .step-header {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      justify-content: space-between;
      gap: 0.5rem;
      margin-bottom: 0.625rem;
      padding-bottom: 0.5rem;
      border-bottom: 1px solid var(--scion-border-subtle);
      font-size: 0.8125rem;
    }

    .step-header-left,
    .step-header-right {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0.375rem 0.5rem;
    }

    .step-id {
      font-family: var(--scion-font-mono);
      font-weight: 600;
      color: var(--scion-text);
    }

    .step-timestamp,
    .step-metrics {
      font-size: 0.75rem;
      color: var(--scion-text-muted);
      font-variant-numeric: tabular-nums;
    }

    .text-block {
      margin: 0;
      white-space: pre-wrap;
      word-break: break-word;
      font-family: var(--scion-font-mono);
      font-size: 0.8125rem;
      line-height: 1.5;
      color: var(--scion-text);
      background: var(--scion-bg-subtle);
      border: 1px solid var(--scion-border-subtle);
      border-radius: var(--scion-radius);
      padding: 0.625rem 0.75rem;
    }

    .message-text {
      margin: 0;
      white-space: pre-wrap;
      word-break: break-word;
      font-size: 0.875rem;
      line-height: 1.5;
      color: var(--scion-text);
    }

    .media-part {
      display: inline-flex;
      align-items: center;
      gap: 0.375rem;
      padding: 0.25rem 0.5rem;
      margin: 0.25rem 0;
      background: var(--scion-bg-subtle);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      font-size: 0.8125rem;
      color: var(--scion-text-secondary);
    }

    .expand-btn {
      appearance: none;
      margin-top: 0.375rem;
      padding: 0.1875rem 0.5rem;
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      background: var(--scion-surface);
      color: var(--scion-primary);
      font-size: 0.75rem;
      font-family: inherit;
      cursor: pointer;
    }

    .expand-btn:hover {
      border-color: var(--scion-primary);
    }

    .step-details {
      margin-top: 0.625rem;
    }

    .step-details sl-details {
      margin-bottom: 0.375rem;
    }

    .step-details sl-details:last-child {
      margin-bottom: 0;
    }

    .tool-item,
    .obs-item {
      padding: 0.5rem 0;
      border-bottom: 1px solid var(--scion-border-subtle);
    }

    .tool-item:last-child,
    .obs-item:last-child {
      border-bottom: none;
      padding-bottom: 0;
    }

    .tool-item:first-child,
    .obs-item:first-child {
      padding-top: 0;
    }

    .item-meta {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0.375rem;
      margin-bottom: 0.375rem;
      font-size: 0.8125rem;
      color: var(--scion-text-secondary);
    }

    .subagent-refs {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0.5rem;
      margin-top: 0.5rem;
    }

    .loading-state {
      display: flex;
      align-items: center;
      gap: 0.625rem;
      padding: 2rem 0;
      color: var(--scion-text-muted);
      font-size: 0.875rem;
    }

    .error-state {
      padding: 0.875rem 1rem;
      background: var(--scion-bg-subtle);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      color: var(--scion-danger-600);
      font-size: 0.875rem;
      line-height: 1.45;
    }

    .download-error-banner {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 0.75rem;
      padding: 0.625rem 0.875rem;
      margin-bottom: 0.875rem;
      background: var(--scion-bg-subtle);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      color: var(--scion-danger-600);
      font-size: 0.8125rem;
    }

    .too-large-state {
      display: flex;
      flex-direction: column;
      align-items: flex-start;
      gap: 0.75rem;
      padding: 1rem 1.25rem;
      background: var(--scion-bg-subtle);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-lg);
      color: var(--scion-text);
      font-size: 0.875rem;
      line-height: 1.5;
    }

    .too-large-detail {
      color: var(--scion-text-secondary);
      font-size: 0.8125rem;
    }

    .expanded-cap-note {
      margin-top: 0.375rem;
      font-size: 0.75rem;
      color: var(--scion-text-muted);
    }

    .empty-steps {
      padding: 1.25rem;
      background: var(--scion-bg-subtle);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      color: var(--scion-text-muted);
      font-size: 0.875rem;
    }

    .converter-error {
      color: var(--scion-danger-600);
      font-family: var(--scion-font-mono);
      font-size: 0.75rem;
      word-break: break-word;
    }
  `;

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    this.activeAbortController?.abort();
    this.activeAbortController = null;
  }

  /**
   * Opens the viewer drawer and loads a session's ATIF artifact via an
   * audit-logged signed URL from the Hub.
   */
  public async openSession(
    agentId: string,
    runId: string,
    session: TrajectorySessionSummary,
    siblingSessions: TrajectorySessionSummary[] = []
  ): Promise<void> {
    this.activeAbortController?.abort();
    const controller = new AbortController();
    this.activeAbortController = controller;
    const gen = ++this.loadGeneration;

    this.agentId = agentId;
    this.runId = runId;
    this.session = session;
    this.siblingSessions = siblingSessions;
    this.rootTrajectory = null;
    this.selectedTrajectoryId = null;
    this.subagentStack = [];
    this.error = null;
    this.errorKind = 'error';
    this.downloadError = null;
    this.sourceFilter = 'all';
    this.currentPage = 1;
    this.jumpStepInput = '';
    this.expandedTextKeys = new Set();
    this.jsonPrettyCache.clear();
    this.loading = true;
    this.open = true;

    try {
      const download = await fetchTrajectorySessionDownload(agentId, runId, session.session_id, {
        parserVersion: session.parser_version,
        inventorySeq: session.inventory_seq,
        mode: 'view',
        signal: controller.signal,
      });
      if (gen !== this.loadGeneration) return;

      const trajectory = await fetchAndDecodeAtifFromSignedUrl(download, {
        signal: controller.signal,
      });
      if (gen !== this.loadGeneration) return;
      this.rootTrajectory = trajectory;
      this.selectedTrajectoryId = trajectory.trajectoryId ?? null;
    } catch (err) {
      if (gen !== this.loadGeneration) return;
      if (err instanceof DOMException && err.name === 'AbortError') return;
      if (err instanceof AtifTooLargeError) {
        this.errorKind = 'too_large';
        this.error = err.message;
      } else if (err instanceof TrajectoryApiError) {
        this.errorKind = err.kind;
        this.error =
          err.kind === 'forbidden'
            ? 'You do not have permission to view this ATIF trajectory (403).'
            : err.kind === 'not_found'
              ? 'This converted ATIF session could not be found or trajectory capture is disabled (404).'
              : err.message;
      } else {
        this.errorKind = 'error';
        this.error = err instanceof Error ? err.message : 'Failed to load ATIF trajectory';
      }
    } finally {
      if (gen === this.loadGeneration) {
        this.loading = false;
      }
    }
  }

  public close(): void {
    this.activeAbortController?.abort();
    this.activeAbortController = null;
    this.open = false;
  }

  private get activeTrajectory(): NormalizedAtifTrajectory | null {
    if (this.subagentStack.length > 0) {
      return this.subagentStack[this.subagentStack.length - 1].trajectory;
    }
    if (
      this.rootTrajectory &&
      Array.isArray(this.rootTrajectory.trajectories) &&
      this.rootTrajectory.trajectories.length > 1 &&
      this.selectedTrajectoryId
    ) {
      const found = this.rootTrajectory.trajectories.find(
        (t) => t.trajectoryId === this.selectedTrajectoryId
      );
      if (found) return found;
    }
    return this.rootTrajectory;
  }

  private handleSelectTrajectory(e: Event): void {
    const val = (e.target as HTMLSelectElement).value;
    this.selectedTrajectoryId = val || null;
    this.sourceFilter = 'all';
    this.currentPage = 1;
    this.expandedTextKeys = new Set();
    this.jsonPrettyCache.clear();
  }

  private handleDrawerAfterHide(e: Event): void {
    if (e.target !== e.currentTarget) return;
    this.close();
  }

  private handleDrawerRequestClose(e: Event): void {
    if (e.target !== e.currentTarget) return;
    this.close();
  }

  private async handleDownloadCurrent(): Promise<void> {
    if (!this.agentId || !this.runId || !this.session || this.downloading) return;
    this.downloading = true;
    this.downloadError = null;
    try {
      // Always request a fresh signed download URL so links never expire after
      // reading a trajectory and every explicit download is audit-logged.
      const dl = await fetchTrajectorySessionDownload(
        this.agentId,
        this.runId,
        this.session.session_id,
        {
          parserVersion: this.session.parser_version,
          inventorySeq: this.session.inventory_seq,
        }
      );
      if (!dl.url || !isSafeDownloadUrl(dl.url)) {
        throw new Error('Download response did not include a valid signed URL');
      }
      this.triggerBrowserDownload(dl.url, buildAtifDownloadFilename(this.session.session_id, dl));
    } catch (err) {
      this.downloadError = err instanceof Error ? err.message : 'Failed to download ATIF artifact';
    } finally {
      this.downloading = false;
    }
  }

  private triggerBrowserDownload(signedUrl: string, filename: string): void {
    const link = document.createElement('a');
    link.href = signedUrl;
    link.download = filename;
    link.rel = 'noopener noreferrer';
    link.style.display = 'none';
    document.body.appendChild(link);
    link.click();
    link.remove();
  }

  private toggleExpanded(key: string): void {
    const next = new Set(this.expandedTextKeys);
    if (next.has(key)) {
      next.delete(key);
    } else {
      next.add(key);
    }
    this.expandedTextKeys = next;
  }

  private setSourceFilter(source: string): void {
    this.sourceFilter = source;
    this.currentPage = 1;
  }

  private handleJumpToStep(e: Event, filteredSteps: NormalizedAtifStep[]): void {
    e.preventDefault();
    const targetStepId = Number.parseInt(this.jumpStepInput.trim(), 10);
    if (!Number.isFinite(targetStepId) || targetStepId < 1) return;
    const idx = filteredSteps.findIndex((s) => s.step_id === targetStepId);
    if (idx >= 0) {
      this.currentPage = Math.floor(idx / Math.max(1, this.pageSize)) + 1;
    }
  }

  private pushEmbeddedSubagent(label: string, trajectory: NormalizedAtifTrajectory): void {
    this.subagentStack = [...this.subagentStack, { label, trajectory }];
    this.sourceFilter = 'all';
    this.currentPage = 1;
    this.expandedTextKeys = new Set();
    this.jsonPrettyCache.clear();
  }

  private popSubagentTo(depth: number): void {
    this.subagentStack = this.subagentStack.slice(0, depth);
    this.sourceFilter = 'all';
    this.currentPage = 1;
    this.expandedTextKeys = new Set();
    this.jsonPrettyCache.clear();
  }

  private renderTruncatableText(
    key: string,
    text: string,
    className: 'message-text' | 'text-block'
  ): TemplateResult {
    const expanded = this.expandedTextKeys.has(key);
    const trunc = truncateText(text, this.maxRenderChars);
    const expandedTrunc = expanded ? truncateText(text, MAX_EXPANDED_RENDER_CHARS) : null;
    const displayText = expandedTrunc ? expandedTrunc.text : trunc.text;

    return html`
      <div>
        <pre class=${className}>${displayText}</pre>
        ${expandedTrunc?.truncated
          ? html`
              <div class="expanded-cap-note">
                Showing first ${formatNumber(MAX_EXPANDED_RENDER_CHARS)} of
                ${formatNumber(trunc.totalChars)} characters. Download the ATIF file to inspect the
                full text.
              </div>
            `
          : nothing}
        ${trunc.truncated
          ? html`
              <button
                type="button"
                class="expand-btn"
                aria-expanded=${expanded ? 'true' : 'false'}
                data-testid="atif-expand-btn"
                @click=${(): void => this.toggleExpanded(key)}
              >
                ${expanded ? 'Show less' : `Show more (${formatNumber(trunc.totalChars)} chars)`}
              </button>
            `
          : nothing}
      </div>
    `;
  }

  private renderTruncatableJson(key: string, value: unknown): TemplateResult {
    let cached = this.jsonPrettyCache.get(key);
    if (cached === undefined) {
      cached = safeJsonPretty(value, MAX_EXPANDED_RENDER_CHARS + 1).text;
      this.jsonPrettyCache.set(key, cached);
    }
    return this.renderTruncatableText(key, cached, 'text-block');
  }

  private renderContentPart(key: string, part: AtifContentPart): TemplateResult {
    if (part.type === 'text' && typeof part.text === 'string') {
      return this.renderTruncatableText(key, part.text, 'message-text');
    }
    if (part.type === 'image' && part.source) {
      return html`
        <div class="media-part" data-testid="atif-media-part">
          <sl-icon name="image"></sl-icon>
          <span>Image (${part.source.media_type}):</span>
          <span class="mono">${part.source.path}</span>
        </div>
      `;
    }
    if (part.type === 'audio' && part.source) {
      const dur =
        'duration_sec' in part.source && typeof part.source.duration_sec === 'number'
          ? ` · ${part.source.duration_sec}s`
          : '';
      return html`
        <div class="media-part" data-testid="atif-media-part">
          <sl-icon name="volume-up"></sl-icon>
          <span>Audio (${part.source.media_type}${dur}):</span>
          <span class="mono">${part.source.path}</span>
        </div>
      `;
    }
    return this.renderTruncatableJson(key, part);
  }

  private renderMessageContent(key: string, content: AtifMessageContent): TemplateResult {
    if (typeof content === 'string') {
      if (content === '') {
        return html`<span class="step-timestamp">(empty message)</span>`;
      }
      return this.renderTruncatableText(key, content, 'message-text');
    }
    if (Array.isArray(content)) {
      if (content.length === 0) {
        return html`<span class="step-timestamp">(empty content)</span>`;
      }
      return html`${content.map((part, idx) => this.renderContentPart(`${key}-p${idx}`, part))}`;
    }
    return this.renderTruncatableJson(key, content);
  }

  private renderNormalizedContentBlock(
    key: string,
    block: NormalizedAtifContentBlock
  ): TemplateResult {
    switch (block.kind) {
      case 'text':
        return this.renderTruncatableText(key, block.text, 'message-text');
      case 'reasoning':
        return html`
          <div class="step-details">
            <sl-details
              summary=${`Reasoning${block.summarized ? ' (summarized)' : ''} · ${formatNumber(block.text.length)} chars`}
              data-testid="atif-step-reasoning"
            >
              ${this.renderTruncatableText(key, block.text, 'text-block')}
            </sl-details>
          </div>
        `;
      case 'media': {
        const iconName =
          block.mediaKind === 'image'
            ? 'image'
            : block.mediaKind === 'audio'
              ? 'volume-up'
              : 'file-earmark';
        const label = block.mediaKind.charAt(0).toUpperCase() + block.mediaKind.slice(1);
        const dur = typeof block.durationSec === 'number' ? ` · ${block.durationSec}s` : '';
        return html`
          <div class="media-part" data-testid="atif-media-part">
            <sl-icon name=${iconName}></sl-icon>
            <span>${label}${block.mediaType ? ` (${block.mediaType}${dur})` : ''}:</span>
            <span class="mono">${block.path ?? '(embedded)'}</span>
          </div>
        `;
      }
      case 'data':
        return this.renderTruncatableJson(key, block.data);
      case 'action_ref':
        return html`<sl-badge variant="neutral" class="mono">action ${block.actionId}</sl-badge>`;
      case 'json':
        return this.renderTruncatableJson(key, block.value);
    }
  }

  private renderNormalizedContentBlocks(
    key: string,
    blocks: readonly NormalizedAtifContentBlock[]
  ): TemplateResult {
    if (blocks.length === 0) {
      return html`<span class="step-timestamp">(empty message)</span>`;
    }
    return html`${blocks.map((b, idx) => this.renderNormalizedContentBlock(`${key}-b${idx}`, b))}`;
  }

  private renderV2Action(key: string, action: NormalizedAtifAction): TemplateResult {
    const hasError = Boolean(action.errored || action.error);
    return html`
      <div class="tool-item" data-testid="atif-v2-action">
        <div class="item-meta">
          <sl-icon name="terminal"></sl-icon>
          <strong class="mono">${action.name}</strong>
          <span class="mono">(${action.actionId})</span>
          ${action.executor
            ? html`<sl-badge variant="neutral">${action.executor}</sl-badge>`
            : nothing}
          ${hasError
            ? html`<sl-badge variant="danger" data-testid="atif-action-error-badge"
                >error</sl-badge
              >`
            : nothing}
        </div>
        ${action.arguments && Object.keys(action.arguments).length > 0
          ? this.renderTruncatableJson(`${key}-args`, action.arguments)
          : nothing}
        ${action.error
          ? html`
              <div class="action-error" data-testid="atif-action-error">
                <sl-icon name="exclamation-triangle"></sl-icon>
                ${action.error.code ? `[${action.error.code}] ` : ''}${action.error.message ??
                'Action failed'}
              </div>
            `
          : nothing}
        ${action.output && action.output.length > 0
          ? html`
              <div class="action-output" data-testid="atif-action-output">
                ${this.renderNormalizedContentBlocks(`${key}-out`, action.output)}
              </div>
            `
          : nothing}
      </div>
    `;
  }

  private renderSubagentRef(
    traj: NormalizedAtifTrajectory,
    ref: AtifSubagentTrajectoryRef
  ): TemplateResult {
    const embedded = resolveEmbeddedSubagent(traj, ref) as NormalizedAtifTrajectory | null;
    if (embedded) {
      const label = ref.trajectory_id ?? 'embedded-subagent';
      return html`
        <sl-button
          size="small"
          variant="default"
          data-testid="atif-subagent-embedded-btn"
          @click=${(): void => this.pushEmbeddedSubagent(label, embedded)}
        >
          <sl-icon slot="prefix" name="diagram-3"></sl-icon>
          Open subagent ${label}
        </sl-button>
      `;
    }

    if (ref.session_id) {
      const sibling = this.siblingSessions.find(
        (s) => s.session_id === ref.session_id && s.has_atif
      );
      if (sibling) {
        return html`
          <sl-button
            size="small"
            variant="default"
            data-testid="atif-subagent-session-btn"
            @click=${(): void => {
              void this.openSession(this.agentId, this.runId, sibling, this.siblingSessions);
            }}
          >
            <sl-icon slot="prefix" name="box-arrow-up-right"></sl-icon>
            Open subagent session ${sibling.session_id}
          </sl-button>
        `;
      }
    }

    const parts: string[] = [];
    if (ref.trajectory_id) parts.push(`trajectory_id=${ref.trajectory_id}`);
    if (ref.session_id) parts.push(`session_id=${ref.session_id}`);
    if (ref.trajectory_path) parts.push(`path=${ref.trajectory_path}`);
    return html`
      <span class="media-part mono" data-testid="atif-subagent-ref-text">
        <sl-icon name="diagram-3"></sl-icon>
        Subagent ref: ${parts.join(' · ') || 'unspecified'}
      </span>
    `;
  }

  private sourceBadgeVariant(source: string): 'primary' | 'success' | 'neutral' | 'warning' {
    switch (source) {
      case 'user':
        return 'primary';
      case 'agent':
        return 'success';
      case 'system':
        return 'neutral';
      default:
        return 'warning';
    }
  }

  private renderStepMetrics(step: NormalizedAtifStep): TemplateResult | typeof nothing {
    const m = step.metrics;
    if (!m) return nothing;
    const parts: string[] = [];
    if (typeof m.inputTokens === 'number') {
      const cacheParts: string[] = [];
      if (typeof m.cacheReadTokens === 'number' && m.cacheReadTokens > 0) {
        cacheParts.push(`${formatNumber(m.cacheReadTokens)} cached`);
      }
      if (typeof m.cacheWriteTokens === 'number' && m.cacheWriteTokens > 0) {
        cacheParts.push(`${formatNumber(m.cacheWriteTokens)} cache write`);
      }
      const cacheSuffix = cacheParts.length > 0 ? ` (${cacheParts.join(', ')})` : '';
      parts.push(`in ${formatNumber(m.inputTokens)}${cacheSuffix}`);
    }
    if (typeof m.outputTokens === 'number') {
      const reasonSuffix =
        typeof m.reasoningTokens === 'number' && m.reasoningTokens > 0
          ? ` (${formatNumber(m.reasoningTokens)} reasoning)`
          : '';
      parts.push(`out ${formatNumber(m.outputTokens)}${reasonSuffix}`);
    }
    const cost = formatAtifCost(m.costUsd);
    if (cost) {
      parts.push(cost);
    }
    if (parts.length === 0) return nothing;
    return html`<span class="step-metrics" data-testid="atif-step-metrics"
      >${parts.join(' · ')}</span
    >`;
  }

  private renderStepCard(
    traj: NormalizedAtifTrajectory,
    step: NormalizedAtifStep,
    idx: number
  ): TemplateResult {
    const stepKey = `s-${step.step_id}-${idx}`;
    const unknownFields = step.unknownFields ?? null;
    const hasExtraSection =
      (step.extra && Object.keys(step.extra).length > 0) ||
      (step.extensions && Object.keys(step.extensions).length > 0) ||
      (step.metrics?.extra && Object.keys(step.metrics.extra).length > 0) ||
      unknownFields !== null;

    return html`
      <article class="step-card" data-testid="atif-step" data-step-id=${String(step.step_id)}>
        <div class="step-header">
          <div class="step-header-left">
            <span class="step-id">#${step.step_id}</span>
            <sl-badge variant=${this.sourceBadgeVariant(step.source)}>${step.source}</sl-badge>
            ${step.model_name
              ? html`<sl-badge variant="neutral">${step.model_name}</sl-badge>`
              : nothing}
            ${step.compaction
              ? html`<sl-badge variant="warning" data-testid="atif-step-compaction"
                  >compaction</sl-badge
                >`
              : nothing}
            ${step.is_copied_context
              ? html`<sl-badge variant="warning">copied context</sl-badge>`
              : nothing}
            ${typeof step.llm_call_count === 'number'
              ? html`<sl-badge variant="neutral">${step.llm_call_count} LLM calls</sl-badge>`
              : nothing}
            ${step.timestamp
              ? html`<span class="step-timestamp">${formatInstantWithZone(step.timestamp)}</span>`
              : nothing}
          </div>
          <div class="step-header-right">${this.renderStepMetrics(step)}</div>
        </div>

        <div data-testid="atif-step-message">
          ${step.message !== undefined
            ? this.renderMessageContent(`${stepKey}-msg`, step.message)
            : this.renderNormalizedContentBlocks(`${stepKey}-content`, step.content)}
        </div>

        <div class="step-details">
          ${step.compaction
            ? html`
                <sl-details
                  summary=${`Compaction${step.compaction.trigger ? ` (${step.compaction.trigger})` : ''}${typeof step.compaction.tokens_before === 'number' && typeof step.compaction.tokens_after === 'number' ? ` · ${formatNumber(step.compaction.tokens_before)} → ${formatNumber(step.compaction.tokens_after)} tokens` : ''}`}
                  data-testid="atif-step-compaction-details"
                >
                  ${step.compaction.summary
                    ? this.renderTruncatableText(
                        `${stepKey}-compaction-summary`,
                        step.compaction.summary,
                        'message-text'
                      )
                    : this.renderTruncatableJson(`${stepKey}-compaction-json`, step.compaction)}
                </sl-details>
              `
            : nothing}
          ${step.reasoning_content
            ? html`
                <sl-details
                  summary=${`Reasoning${step.reasoning_effort !== null && step.reasoning_effort !== undefined ? ` (effort: ${String(step.reasoning_effort)})` : ''} · ${formatNumber(step.reasoning_content.length)} chars`}
                  data-testid="atif-step-reasoning"
                >
                  ${this.renderTruncatableText(
                    `${stepKey}-reasoning`,
                    step.reasoning_content,
                    'text-block'
                  )}
                </sl-details>
              `
            : nothing}
          ${Array.isArray(step.actions) && step.actions.length > 0
            ? html`
                <sl-details
                  summary=${`Actions (${step.actions.length}): ${step.actions
                    .slice(0, 4)
                    .map((a) => String(a.name ?? ''))
                    .join(
                      ', '
                    )}${step.actions.length > 4 ? ` +${step.actions.length - 4} more` : ''}`}
                  data-testid="atif-step-actions"
                >
                  ${step.actions.map((action, aIdx) =>
                    this.renderV2Action(`${stepKey}-act-${aIdx}`, action)
                  )}
                </sl-details>
              `
            : nothing}
          ${Array.isArray(step.tool_calls) && step.tool_calls.length > 0
            ? html`
                <sl-details
                  summary=${`Tool calls (${step.tool_calls.length}): ${step.tool_calls
                    .slice(0, 4)
                    .map((c) => String(c.function_name ?? ''))
                    .join(
                      ', '
                    )}${step.tool_calls.length > 4 ? ` +${step.tool_calls.length - 4} more` : ''}`}
                  data-testid="atif-step-tool-calls"
                >
                  ${step.tool_calls.map(
                    (call, cIdx) => html`
                      <div class="tool-item">
                        <div class="item-meta">
                          <sl-icon name="terminal"></sl-icon>
                          <strong class="mono">${call.function_name}</strong>
                          <span class="mono">(${call.tool_call_id})</span>
                        </div>
                        ${this.renderTruncatableJson(`${stepKey}-tc-${cIdx}`, call.arguments)}
                        ${call.extra && Object.keys(call.extra).length > 0
                          ? html`
                              <div class="step-details">
                                <sl-details summary="Tool call extra">
                                  ${this.renderTruncatableJson(
                                    `${stepKey}-tc-extra-${cIdx}`,
                                    call.extra
                                  )}
                                </sl-details>
                              </div>
                            `
                          : nothing}
                      </div>
                    `
                  )}
                </sl-details>
              `
            : nothing}
          ${step.observation &&
          Array.isArray(step.observation.results) &&
          step.observation.results.length > 0
            ? html`
                <sl-details
                  summary=${`Observations (${step.observation.results.length})`}
                  data-testid="atif-step-observations"
                >
                  ${step.observation.results.map(
                    (res, rIdx) => html`
                      <div class="obs-item">
                        ${res.source_call_id
                          ? html`
                              <div class="item-meta">
                                <sl-icon name="code-slash"></sl-icon>
                                <span class="mono">call ${res.source_call_id}</span>
                              </div>
                            `
                          : nothing}
                        ${res.content !== null && res.content !== undefined
                          ? this.renderMessageContent(`${stepKey}-obs-${rIdx}`, res.content)
                          : html`<span class="step-timestamp">(no output)</span>`}
                        ${Array.isArray(res.subagent_trajectory_ref) &&
                        res.subagent_trajectory_ref.length > 0
                          ? html`
                              <div class="subagent-refs">
                                ${res.subagent_trajectory_ref.map((ref) =>
                                  this.renderSubagentRef(traj, ref)
                                )}
                              </div>
                            `
                          : nothing}
                        ${res.extra && Object.keys(res.extra).length > 0
                          ? html`
                              <div class="step-details">
                                <sl-details summary="Observation extra">
                                  ${this.renderTruncatableJson(
                                    `${stepKey}-obs-extra-${rIdx}`,
                                    res.extra
                                  )}
                                </sl-details>
                              </div>
                            `
                          : nothing}
                      </div>
                    `
                  )}
                </sl-details>
              `
            : nothing}
          ${hasExtraSection
            ? html`
                <sl-details summary="Extra / unknown fields" data-testid="atif-step-extra">
                  ${this.renderTruncatableJson(`${stepKey}-extra`, {
                    ...(step.extra ? { extra: step.extra } : {}),
                    ...(step.extensions ? { extensions: step.extensions } : {}),
                    ...(step.metrics?.extra ? { metrics_extra: step.metrics.extra } : {}),
                    ...(unknownFields ? { unknown_fields: unknownFields } : {}),
                  })}
                </sl-details>
              `
            : nothing}
        </div>
      </article>
    `;
  }

  private renderMetadataStrip(traj: NormalizedAtifTrajectory): TemplateResult {
    const fm = traj.finalMetrics;
    const unknownRoot = traj.unknownFields ?? null;
    const hasRootExtras =
      Boolean(traj.notes) ||
      Boolean(traj.extra && Object.keys(traj.extra).length > 0) ||
      Boolean(traj.extensions && Object.keys(traj.extensions).length > 0) ||
      Boolean(traj.agent?.extra && Object.keys(traj.agent.extra).length > 0) ||
      Boolean(traj.agent?.extensions && Object.keys(traj.agent.extensions).length > 0) ||
      Boolean(fm?.extra && Object.keys(fm.extra).length > 0) ||
      unknownRoot !== null;

    const totalCost = formatAtifCost(fm?.total_cost_usd);
    const attr = traj.scionAttribution;

    return html`
      <div class="meta-strip" data-testid="atif-meta-strip">
        <div class="meta-row">
          <span>
            <strong>Agent:</strong>
            ${traj.agent?.name ?? 'unknown'} ${traj.agent?.version ?? ''}
            ${traj.agent?.model_name ? `(${traj.agent.model_name})` : ''}
          </span>
          <span><strong>Schema:</strong> ${traj.schemaVersion}</span>
          ${this.session
            ? html`
                <span>
                  <strong>Release:</strong>
                  <span class="mono"
                    >${this.session.parser_version} · seq ${this.session.inventory_seq}</span
                  >
                </span>
              `
            : nothing}
          ${traj.continuedTrajectoryRef
            ? html`
                <span>
                  <strong>Continued ref:</strong>
                  <span class="mono">${traj.continuedTrajectoryRef}</span>
                </span>
              `
            : nothing}
        </div>

        <div class="meta-row" data-testid="atif-final-metrics">
          <span>
            <strong>Steps:</strong>
            ${formatNumber(fm?.total_steps ?? traj.steps.length)}
          </span>
          ${typeof fm?.total_prompt_tokens === 'number'
            ? html`
                <span>
                  <strong>Prompt tokens:</strong> ${formatNumber(fm.total_prompt_tokens)}
                  ${typeof fm.total_cached_tokens === 'number'
                    ? ` (${formatNumber(fm.total_cached_tokens)} cached)`
                    : ''}
                </span>
              `
            : nothing}
          ${typeof fm?.total_cache_write_tokens === 'number'
            ? html`
                <span>
                  <strong>Cache write tokens:</strong> ${formatNumber(fm.total_cache_write_tokens)}
                </span>
              `
            : nothing}
          ${typeof fm?.total_completion_tokens === 'number'
            ? html`
                <span>
                  <strong>Completion tokens:</strong> ${formatNumber(fm.total_completion_tokens)}
                </span>
              `
            : nothing}
          ${typeof fm?.total_reasoning_tokens === 'number'
            ? html`
                <span>
                  <strong>Reasoning tokens:</strong> ${formatNumber(fm.total_reasoning_tokens)}
                </span>
              `
            : nothing}
          ${totalCost ? html`<span><strong>Total cost:</strong> ${totalCost}</span>` : nothing}
        </div>

        ${attr
          ? html`
              <div class="meta-row" data-testid="atif-scion-attribution">
                <span><strong>Attribution:</strong></span>
                ${typeof attr.run_id === 'string'
                  ? html`<span>run <span class="mono">${attr.run_id}</span></span>`
                  : nothing}
                ${typeof attr.parser_version === 'string'
                  ? html`<span>parser <span class="mono">${attr.parser_version}</span></span>`
                  : nothing}
                ${typeof attr.template === 'string' && attr.template
                  ? html`<span>template <span class="mono">${attr.template}</span></span>`
                  : nothing}
                ${typeof attr.harness_config === 'string' && attr.harness_config
                  ? html`<span>config <span class="mono">${attr.harness_config}</span></span>`
                  : nothing}
              </div>
            `
          : nothing}
        ${this.session && this.subagentStack.length === 0
          ? html`
              <div class="meta-row" data-testid="atif-converter-stats">
                <span>
                  <strong>Converter:</strong>
                  <sl-badge
                    variant=${this.session.normalize_status === 'ok'
                      ? 'success'
                      : this.session.normalize_status === 'partial'
                        ? 'warning'
                        : 'danger'}
                    >${this.session.normalize_status}</sl-badge
                  >
                </span>
                <span>
                  <strong>Parse errors:</strong> ${formatNumber(this.session.parse_error_count)}
                </span>
                ${this.session.first_error
                  ? html`<span class="converter-error">${this.session.first_error}</span>`
                  : nothing}
              </div>
            `
          : nothing}
        ${hasRootExtras
          ? html`
              <sl-details summary="Notes & extra metadata" data-testid="atif-root-extras">
                ${traj.notes
                  ? this.renderTruncatableText('root-notes', traj.notes, 'message-text')
                  : nothing}
                ${traj.extra ||
                traj.extensions ||
                traj.agent?.extra ||
                traj.agent?.extensions ||
                fm?.extra ||
                unknownRoot
                  ? this.renderTruncatableJson('root-extra-json', {
                      ...(traj.extra ? { extra: traj.extra } : {}),
                      ...(traj.extensions ? { extensions: traj.extensions } : {}),
                      ...(traj.agent?.extra ? { agent_extra: traj.agent.extra } : {}),
                      ...(traj.agent?.extensions
                        ? { agent_extensions: traj.agent.extensions }
                        : {}),
                      ...(fm?.extra ? { final_metrics_extra: fm.extra } : {}),
                      ...(unknownRoot ? { unknown_fields: unknownRoot } : {}),
                    })
                  : nothing}
              </sl-details>
            `
          : nothing}
      </div>
    `;
  }

  private renderPaginationBar(
    page: number,
    totalPages: number,
    startIndex: number,
    endIndex: number,
    totalItems: number
  ): TemplateResult | typeof nothing {
    if (totalItems === 0) return nothing;
    return html`
      <div class="pagination-bar" data-testid="atif-pagination">
        <span>
          Showing ${formatNumber(startIndex + 1)}–${formatNumber(endIndex)} of
          ${formatNumber(totalItems)} steps (Page ${page} of ${totalPages})
        </span>
        ${totalPages > 1
          ? html`
              <div class="pagination-actions">
                <sl-button
                  size="small"
                  variant="default"
                  ?disabled=${page <= 1}
                  data-testid="atif-prev-page-btn"
                  @click=${(): void => {
                    this.currentPage = Math.max(1, page - 1);
                  }}
                >
                  <sl-icon slot="prefix" name="chevron-left"></sl-icon>
                  Prev
                </sl-button>
                <sl-button
                  size="small"
                  variant="default"
                  ?disabled=${page >= totalPages}
                  data-testid="atif-next-page-btn"
                  @click=${(): void => {
                    this.currentPage = Math.min(totalPages, page + 1);
                  }}
                >
                  Next
                  <sl-icon slot="suffix" name="chevron-right"></sl-icon>
                </sl-button>
              </div>
            `
          : nothing}
      </div>
    `;
  }

  private renderDownloadErrorBanner(): TemplateResult | typeof nothing {
    if (!this.downloadError) return nothing;
    return html`
      <div class="download-error-banner" data-testid="atif-viewer-download-error" role="alert">
        <span>${this.downloadError}</span>
        <sl-button
          size="small"
          variant="default"
          @click=${(): void => {
            this.downloadError = null;
          }}
        >
          Dismiss
        </sl-button>
      </div>
    `;
  }

  private renderBody(): TemplateResult {
    if (this.loading) {
      return html`
        <div class="loading-state" data-testid="atif-viewer-loading">
          <sl-spinner></sl-spinner>
          <span>Fetching and decoding ATIF trajectory…</span>
        </div>
      `;
    }

    if (this.error && this.errorKind === 'too_large') {
      return html`
        ${this.renderDownloadErrorBanner()}
        <div class="too-large-state" data-testid="atif-viewer-too-large" role="alert">
          <div>
            <strong>This ATIF trajectory is too large to view in the browser.</strong>
          </div>
          <div class="too-large-detail">${this.error}</div>
          <div class="too-large-detail">Download the ATIF file to inspect it locally instead.</div>
          ${this.session && this.session.has_atif
            ? html`
                <sl-button
                  size="small"
                  variant="primary"
                  ?loading=${this.downloading}
                  data-testid="atif-too-large-download-btn"
                  @click=${(): void => {
                    void this.handleDownloadCurrent();
                  }}
                >
                  <sl-icon slot="prefix" name="download"></sl-icon>
                  Download ATIF
                </sl-button>
              `
            : nothing}
        </div>
      `;
    }

    if (this.error) {
      return html`
        ${this.renderDownloadErrorBanner()}
        <div
          class="error-state"
          data-testid="atif-viewer-error"
          data-error-kind=${this.errorKind}
          role="alert"
        >
          ${this.error}
        </div>
      `;
    }

    const traj = this.activeTrajectory;
    if (!traj) {
      return html`<div class="empty-steps">Select a converted session to inspect.</div>`;
    }

    const allSteps = Array.isArray(traj.steps) ? traj.steps : [];
    const userCount = allSteps.filter((s) => s.source === 'user').length;
    const agentCount = allSteps.filter((s) => s.source === 'agent').length;
    const systemCount = allSteps.filter((s) => s.source === 'system').length;
    const filtered = filterAtifSteps(allSteps, this.sourceFilter);
    const paged = paginateAtifSteps(filtered, this.currentPage, this.pageSize);

    const filters: Array<{ id: string; label: string; count: number }> = [
      { id: 'all', label: 'All', count: allSteps.length },
      { id: 'user', label: 'User', count: userCount },
      { id: 'agent', label: 'Agent', count: agentCount },
      { id: 'system', label: 'System', count: systemCount },
    ];

    return html`
      ${this.renderDownloadErrorBanner()}
      ${this.subagentStack.length > 0
        ? html`
            <div class="subagent-breadcrumb" data-testid="atif-subagent-breadcrumb">
              <sl-button
                size="small"
                variant="default"
                data-testid="atif-subagent-back-btn"
                @click=${(): void => this.popSubagentTo(this.subagentStack.length - 1)}
              >
                <sl-icon slot="prefix" name="arrow-left"></sl-icon>
                Back to parent
              </sl-button>
              <span>
                Viewing embedded subagent:
                <strong class="mono"
                  >${this.subagentStack[this.subagentStack.length - 1].label}</strong
                >
              </span>
            </div>
          `
        : nothing}
      ${this.rootTrajectory &&
      Array.isArray(this.rootTrajectory.trajectories) &&
      this.rootTrajectory.trajectories.length > 1 &&
      this.subagentStack.length === 0
        ? html`
            <div class="trajectory-selector" data-testid="atif-trajectory-selector">
              <label for="atif-trajectory-select"><strong>Trajectory:</strong></label>
              <select
                id="atif-trajectory-select"
                class="trajectory-select"
                data-testid="atif-trajectory-select"
                .value=${this.selectedTrajectoryId ?? traj.trajectoryId ?? ''}
                @change=${this.handleSelectTrajectory}
              >
                ${this.rootTrajectory.trajectories.map(
                  (t) => html`
                    <option
                      value=${t.trajectoryId ?? ''}
                      ?selected=${(this.selectedTrajectoryId ?? traj.trajectoryId) ===
                      t.trajectoryId}
                    >
                      ${t.trajectoryId ?? 'trajectory'}${t.title
                        ? ` — ${t.title}`
                        : ''}${t.parentReason ? ` (${t.parentReason})` : ''}
                      (${formatNumber(t.steps.length)} steps)
                    </option>
                  `
                )}
              </select>
            </div>
          `
        : nothing}
      ${this.renderMetadataStrip(traj)}

      <div class="controls-bar">
        <div class="filter-pills" role="group" aria-label="Filter steps by source">
          ${filters.map(
            (f) => html`
              <button
                type="button"
                class="filter-pill"
                aria-pressed=${this.sourceFilter === f.id ? 'true' : 'false'}
                data-testid=${`atif-filter-${f.id}`}
                @click=${(): void => this.setSourceFilter(f.id)}
              >
                ${f.label} (${formatNumber(f.count)})
              </button>
            `
          )}
        </div>

        <form class="jump-form" @submit=${(e: Event): void => this.handleJumpToStep(e, filtered)}>
          <label for="atif-jump-step">Step #</label>
          <input
            id="atif-jump-step"
            class="jump-input"
            type="number"
            min="1"
            .value=${this.jumpStepInput}
            @input=${(e: Event): void => {
              this.jumpStepInput = (e.target as HTMLInputElement).value;
            }}
            placeholder="e.g. 42"
            data-testid="atif-jump-input"
          />
          <sl-button size="small" type="submit" variant="default" data-testid="atif-jump-btn">
            Jump
          </sl-button>
        </form>
      </div>

      ${this.renderPaginationBar(
        paged.page,
        paged.totalPages,
        paged.startIndex,
        paged.endIndex,
        paged.totalItems
      )}
      ${paged.items.length === 0
        ? html`
            <div class="empty-steps" data-testid="atif-steps-empty">
              No steps match the current filter.
            </div>
          `
        : html`
            <div class="step-list" data-testid="atif-step-list">
              ${paged.items.map((step, i) => this.renderStepCard(traj, step, paged.startIndex + i))}
            </div>
          `}
      ${paged.totalPages > 1
        ? this.renderPaginationBar(
            paged.page,
            paged.totalPages,
            paged.startIndex,
            paged.endIndex,
            paged.totalItems
          )
        : nothing}
    `;
  }

  override render(): TemplateResult {
    const title = this.session ? `ATIF Session: ${this.session.session_id}` : 'ATIF Session Viewer';

    return html`
      <sl-drawer
        label=${title}
        ?open=${this.open}
        data-testid="atif-viewer-drawer"
        @sl-request-close=${this.handleDrawerRequestClose}
        @sl-after-hide=${this.handleDrawerAfterHide}
      >
        ${this.session && this.session.has_atif
          ? html`
              <div slot="header-actions" class="drawer-header-actions">
                <sl-button
                  size="small"
                  variant="default"
                  ?loading=${this.downloading}
                  data-testid="atif-viewer-download-btn"
                  @click=${(): void => {
                    void this.handleDownloadCurrent();
                  }}
                >
                  <sl-icon slot="prefix" name="download"></sl-icon>
                  Download ATIF
                </sl-button>
              </div>
            `
          : nothing}
        ${this.open ? this.renderBody() : nothing}
      </sl-drawer>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-trajectory-atif-viewer': ScionTrajectoryAtifViewer;
  }
}
