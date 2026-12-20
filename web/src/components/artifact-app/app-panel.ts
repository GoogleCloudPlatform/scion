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
 * Trusted chrome panel for interactive artifact app status, plain-text answer
 * rendering, and explicit viewer-private history (ptone/scion#12159).
 *
 * Answers are rendered strictly as plain text in trusted Scion chrome — never
 * as HTML and never sent back to frame JavaScript.
 */

import { LitElement, html, css, nothing } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';
import {
  listArtifactAppRequests,
  safeAppErrorMessage,
  type AppActionContract,
  type AppViewerRequestProjection,
} from '../../client/artifacts-app.js';
import { formatRelative } from '../../utils/time.js';

@customElement('scion-app-panel')
export class ScionAppPanel extends LitElement {
  @property({ type: String }) artifactId = '';
  @property({ type: Number }) viewedSeq = 0;
  @property({ type: Boolean }) isCurrentVersion = true;
  @property({ type: String }) ownerDisplayName = '';
  @property({ attribute: false }) actions: AppActionContract[] = [];
  @property({ type: Boolean }) appEnabled = false;
  @property({ type: Boolean }) bridgeReady = false;
  @property({ type: Boolean }) bridgeTimedOut = false;
  @property({ type: Boolean }) bindingExpired = false;
  @property({ attribute: false }) activeRequest: AppViewerRequestProjection | null = null;
  @property({ type: Boolean }) polling = false;
  @property({ type: String }) statusError = '';

  @state() private historyOpen = false;
  @state() private historyLoading = false;
  @state() private historyError = '';
  @state() private historyItems: AppViewerRequestProjection[] = [];
  @state() private historyNextCursor = '';

  private historyAbort: AbortController | null = null;

  static override styles = css`
    :host {
      display: block;
    }
    .app-panel {
      margin-top: 0.75rem;
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      background: var(--scion-surface);
      padding: 0.75rem 1rem;
      display: flex;
      flex-direction: column;
      gap: 0.75rem;
    }
    .panel-header {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 0.5rem;
      flex-wrap: wrap;
    }
    .panel-title {
      display: flex;
      align-items: center;
      gap: 0.45rem;
      font-size: 0.875rem;
      font-weight: 600;
      color: var(--scion-text);
    }
    .panel-actions {
      display: flex;
      align-items: center;
      gap: 0.4rem;
    }
    .notice-bar {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      padding: 0.5rem 0.75rem;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-border);
      background: var(--scion-bg-subtle);
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
    }
    .notice-bar.warning {
      border-color: var(--scion-warning-500);
      background: var(--scion-warning-50);
      color: var(--scion-text);
    }
    .request-card {
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      padding: 0.75rem;
      background: var(--scion-bg-subtle);
      display: flex;
      flex-direction: column;
      gap: 0.5rem;
    }
    .request-meta {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 0.5rem;
      font-size: 0.8125rem;
    }
    .request-action {
      font-weight: 600;
      color: var(--scion-text);
    }
    .request-time {
      color: var(--scion-text-muted);
      font-size: 0.75rem;
    }
    .result-fields {
      margin: 0;
      display: flex;
      flex-direction: column;
      gap: 0.4rem;
    }
    .result-field-label {
      font-size: 0.75rem;
      font-weight: 600;
      color: var(--scion-text-muted);
      font-family: var(--scion-font-mono);
    }
    .result-plain-text {
      margin: 0;
      padding: 0.5rem 0.65rem;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-border);
      background: var(--scion-surface);
      color: var(--scion-text);
      font-size: 0.875rem;
      line-height: 1.5;
      white-space: pre-wrap;
      word-break: break-word;
    }
    .history-section {
      border-top: 1px solid var(--scion-border);
      padding-top: 0.65rem;
      display: flex;
      flex-direction: column;
      gap: 0.5rem;
    }
    .history-empty {
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
    }
  `;

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    this.abortHistory();
  }

  override updated(changed: Map<string, unknown>): void {
    // Remount or version change requires explicit reopening of viewer history.
    if (changed.has('artifactId') || changed.has('viewedSeq')) {
      this.resetHistory();
    }
  }

  /** Explicitly resets history state (e.g., on remount or version switch). */
  resetHistory(): void {
    this.abortHistory();
    this.historyOpen = false;
    this.historyLoading = false;
    this.historyError = '';
    this.historyItems = [];
    this.historyNextCursor = '';
  }

  private abortHistory(): void {
    if (this.historyAbort) {
      this.historyAbort.abort();
      this.historyAbort = null;
    }
  }

  private actionLabel(name: string): string {
    const match = this.actions.find((a) => a.name === name);
    return match?.label || name;
  }

  private async toggleHistory(): Promise<void> {
    if (this.historyOpen) {
      this.resetHistory();
      return;
    }
    this.historyOpen = true;
    await this.loadHistory(false);
  }

  private async loadHistory(append: boolean): Promise<void> {
    if (!this.artifactId || this.viewedSeq <= 0) return;
    this.abortHistory();
    const ctrl = new AbortController();
    this.historyAbort = ctrl;
    this.historyLoading = true;
    this.historyError = '';

    const expectedArtifact = this.artifactId;
    const expectedSeq = this.viewedSeq;

    try {
      const res = await listArtifactAppRequests(
        expectedArtifact,
        expectedSeq,
        {
          limit: 20,
          cursor: append && this.historyNextCursor ? this.historyNextCursor : undefined,
        },
        ctrl.signal
      );
      if (
        ctrl.signal.aborted ||
        this.artifactId !== expectedArtifact ||
        this.viewedSeq !== expectedSeq
      ) {
        return;
      }
      this.historyItems = append ? [...this.historyItems, ...res.requests] : res.requests;
      this.historyNextCursor = res.nextCursor ?? '';
    } catch (err) {
      if (ctrl.signal.aborted) return;
      this.historyError = err instanceof Error ? err.message : 'Could not load request history.';
    } finally {
      if (this.historyAbort === ctrl) {
        this.historyAbort = null;
      }
      this.historyLoading = false;
    }
  }

  private stateBadgeVariant(
    state: string
  ): 'primary' | 'success' | 'warning' | 'danger' | 'neutral' {
    switch (state) {
      case 'completed':
        return 'success';
      case 'queued':
      case 'claimed':
      case 'sent':
        return 'primary';
      case 'expired':
      case 'canceled':
        return 'warning';
      case 'failed':
        return 'danger';
      default:
        return 'neutral';
    }
  }

  private formatPlainValue(val: unknown): string {
    if (typeof val === 'string') return val;
    if (typeof val === 'number' || typeof val === 'boolean') return String(val);
    if (val === null || val === undefined) return '';
    return JSON.stringify(val);
  }

  private renderRequestCard(req: AppViewerRequestProjection, isHistory = false) {
    const resultEntries =
      req.state === 'completed' && req.result && typeof req.result === 'object'
        ? Object.entries(req.result).sort(([a], [b]) => a.localeCompare(b))
        : [];

    return html`
      <div class="request-card" data-app-request-card data-request-state=${req.state}>
        <div class="request-meta">
          <span class="request-action">${this.actionLabel(req.action)}</span>
          <span>
            <sl-badge variant=${this.stateBadgeVariant(req.state)} pill>${req.state}</sl-badge>
            ${req.createdAt
              ? html`<span class="request-time"> · ${formatRelative(req.createdAt)}</span>`
              : nothing}
          </span>
        </div>
        ${!isHistory &&
        this.polling &&
        (req.state === 'queued' || req.state === 'claimed' || req.state === 'sent')
          ? html`<div class="notice-bar">
              Waiting for ${this.ownerDisplayName || 'owning agent'}…
            </div>`
          : nothing}
        ${resultEntries.length > 0
          ? html`
              <div class="result-fields" data-app-result-plain-text>
                ${resultEntries.map(
                  ([key, val]) => html`
                    <div>
                      <div class="result-field-label">${key}</div>
                      <div class="result-plain-text">${this.formatPlainValue(val)}</div>
                    </div>
                  `
                )}
              </div>
            `
          : nothing}
        ${req.state === 'failed' || req.state === 'expired' || req.state === 'canceled'
          ? html`
              <div class="notice-bar warning" role="alert" data-app-request-error>
                <sl-icon name="exclamation-triangle"></sl-icon>
                <span>${safeAppErrorMessage(req.error || req.state)}</span>
              </div>
            `
          : nothing}
      </div>
    `;
  }

  private onCloseClick = (): void => {
    this.resetHistory();
    this.dispatchEvent(new CustomEvent('app-panel-close', { bubbles: true, composed: true }));
  };

  override render() {
    return html`
      <section class="app-panel" aria-label="Interactive app">
        <div class="panel-header">
          <div class="panel-title">
            <sl-icon name="lightning-charge"></sl-icon>
            <span>Interactive app</span>
            ${this.ownerDisplayName
              ? html`<sl-badge variant="neutral" pill>${this.ownerDisplayName}</sl-badge>`
              : nothing}
          </div>
          <div class="panel-actions">
            <sl-button
              size="small"
              data-app-history-toggle
              @click=${(): void => void this.toggleHistory()}
            >
              <sl-icon slot="prefix" name="clock-history"></sl-icon>
              ${this.historyOpen ? 'Hide history' : `History (v${this.viewedSeq})`}
            </sl-button>
            <sl-button size="small" data-app-panel-close @click=${this.onCloseClick}>
              <sl-icon slot="prefix" name="x-lg"></sl-icon>
              Close
            </sl-button>
          </div>
        </div>

        ${this.bridgeTimedOut
          ? html`
              <div class="notice-bar warning" data-app-timeout-notice>
                <sl-icon name="exclamation-triangle"></sl-icon>
                <span>
                  Interactive actions did not initialize within 5 seconds. Viewing and page review
                  remain available.
                </span>
              </div>
            `
          : nothing}
        ${!this.isCurrentVersion
          ? html`
              <div class="notice-bar" data-app-old-version-notice>
                <sl-icon name="shield-lock"></sl-icon>
                <span>
                  Viewing an older version (v${this.viewedSeq}). New actions are disabled here; you
                  can still reopen your previous answers in History.
                </span>
              </div>
            `
          : nothing}
        ${this.bindingExpired
          ? html`
              <div class="notice-bar warning" data-app-binding-expired>
                <sl-icon name="exclamation-triangle"></sl-icon>
                <span>App session expired. Reload the artifact to run new actions.</span>
              </div>
            `
          : nothing}
        ${this.statusError
          ? html`
              <div class="notice-bar warning" role="alert" data-app-status-error>
                <sl-icon name="exclamation-triangle"></sl-icon>
                <span>${this.statusError}</span>
              </div>
            `
          : nothing}
        ${this.activeRequest ? this.renderRequestCard(this.activeRequest, false) : nothing}
        ${this.historyOpen
          ? html`
              <div class="history-section" data-app-history-list>
                ${this.historyLoading && this.historyItems.length === 0
                  ? html`<div class="history-empty">Loading your private history…</div>`
                  : nothing}
                ${this.historyError
                  ? html`<div class="notice-bar warning" role="alert">${this.historyError}</div>`
                  : nothing}
                ${!this.historyLoading && this.historyItems.length === 0 && !this.historyError
                  ? html`<div class="history-empty">
                      No previous requests for v${this.viewedSeq}.
                    </div>`
                  : nothing}
                ${this.historyItems.map((item) => this.renderRequestCard(item, true))}
                ${this.historyNextCursor
                  ? html`
                      <sl-button
                        size="small"
                        ?loading=${this.historyLoading}
                        @click=${(): void => void this.loadHistory(true)}
                      >
                        Load more
                      </sl-button>
                    `
                  : nothing}
              </div>
            `
          : nothing}
      </section>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-app-panel': ScionAppPanel;
  }
}
